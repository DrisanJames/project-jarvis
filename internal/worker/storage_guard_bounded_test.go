package worker

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func sgExpectSlotsAndHTML(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`FROM pg_replication_slots`).WillReturnRows(
		sqlmock.NewRows([]string{"slot_name", "active", "retained_bytes"}))
	mock.ExpectQuery(`status = 'accepted'\s+AND html_content IS NOT NULL`).WillReturnRows(
		sqlmock.NewRows([]string{"count"}).AddRow(0))
}

// The bounded SQL is pinned: one literal-status branch per terminal status,
// every LIMIT = threshold+1 (the alert is count > threshold).
func TestStorageGuardBounded_SQLPinned(t *testing.T) {
	q := queueTerminalAgedBoundedSQL()
	for _, st := range []string{"accepted", "cancelled", "failed", "dead_letter", "dead_letter_strict"} {
		want := "(SELECT 1 FROM mailing_campaign_queue WHERE status = '" + st + "' AND COALESCE(updated_at, created_at) < NOW() - INTERVAL '14 days 2 hours' LIMIT 100001)"
		if !strings.Contains(q, want) {
			t.Fatalf("missing branch %q in\n%s", want, q)
		}
	}
	if strings.Count(q, "LIMIT 100001") != 6 || strings.Contains(q, "status IN") {
		t.Fatalf("bad terminal SQL:\n%s", q)
	}
	if got := acctRawBacklogBoundedSQL(); got != `SELECT COUNT(*)::bigint FROM (SELECT 1 FROM pmta_acct_raw WHERE processed = FALSE LIMIT 5000001) s` {
		t.Fatalf("acct SQL = %s", got)
	}
}

// Capped counts alert with "more than N" and are flagged capped; a count at the
// threshold does not alert (count > threshold, same as before).
func TestStorageGuardBounded_CappedAlertsMoreThan(t *testing.T) {
	t.Setenv("STORAGE_GUARD_BOUNDED_COUNTS_DISABLED", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sgExpectSlotsAndHTML(mock)
	mock.ExpectQuery(regexp.QuoteMeta(queueTerminalAgedBoundedSQL())).WillReturnRows(
		sqlmock.NewRows([]string{"count"}).AddRow(queueTerminalAgedWarn + 1))
	mock.ExpectQuery(regexp.QuoteMeta(acctRawBacklogBoundedSQL())).WillReturnRows(
		sqlmock.NewRows([]string{"count"}).AddRow(acctRawBacklogWarn))

	g := NewStorageGuard(db, false)
	g.runOnce(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	snap := g.Snapshot()
	if !snap.QueueTerminalAgedCapped || snap.AcctRawUnprocessedCapped {
		t.Fatalf("capped flags wrong: %+v", snap)
	}
	if len(snap.Alerts) != 1 || !strings.Contains(snap.Alerts[0], "*more than 100,000* rows") {
		t.Fatalf("alerts = %q", snap.Alerts)
	}
}

// Each check has its own budget: a terminal-count timeout no longer starves
// the acct_raw check (the legacy shared 25 s context did — "context deadline
// exceeded" on every run).
func TestStorageGuardBounded_SlowCheckDoesNotStarveNext(t *testing.T) {
	t.Setenv("STORAGE_GUARD_BOUNDED_COUNTS_DISABLED", "")
	old := storageGuardCheckTimeout
	storageGuardCheckTimeout = 50 * time.Millisecond
	defer func() { storageGuardCheckTimeout = old }()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sgExpectSlotsAndHTML(mock)
	mock.ExpectQuery(regexp.QuoteMeta(queueTerminalAgedBoundedSQL())).WillDelayFor(200 * time.Millisecond).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta(acctRawBacklogBoundedSQL())).WillReturnRows(
		sqlmock.NewRows([]string{"count"}).AddRow(acctRawBacklogWarn + 1))

	g := NewStorageGuard(db, false)
	g.runOnce(context.Background())
	snap := g.Snapshot()
	if snap.AcctRawUnprocessed != acctRawBacklogWarn+1 || !snap.AcctRawUnprocessedCapped {
		t.Fatalf("acct check starved: %+v", snap)
	}
	if len(snap.Alerts) != 1 || !strings.Contains(snap.Alerts[0], "*more than 5,000,000* rows") {
		t.Fatalf("alerts = %q", snap.Alerts)
	}
}

// Negative control: the kill switch restores the exact legacy COUNTs.
func TestStorageGuardBounded_KillSwitchRestoresLegacy(t *testing.T) {
	t.Setenv("STORAGE_GUARD_BOUNDED_COUNTS_DISABLED", "1")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sgExpectSlotsAndHTML(mock)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COUNT(*)::bigint
		FROM mailing_campaign_queue
		WHERE status IN ('accepted','cancelled','failed','dead_letter','dead_letter_strict')
		  AND COALESCE(updated_at, created_at) < NOW() - INTERVAL '14 days 2 hours'`)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(200000)))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT COUNT(*)::bigint FROM pmta_acct_raw WHERE processed = FALSE`)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	g := NewStorageGuard(db, false)
	g.runOnce(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	snap := g.Snapshot()
	if snap.QueueTerminalAgedCapped || len(snap.Alerts) != 1 || !strings.Contains(snap.Alerts[0], "*200,000* rows") {
		t.Fatalf("legacy snapshot = %+v", snap)
	}
}
