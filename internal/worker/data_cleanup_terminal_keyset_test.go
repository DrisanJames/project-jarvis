package worker

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// capture records every value it is matched against.
type capture struct{ vals []driver.Value }

func (c *capture) Match(v driver.Value) bool { c.vals = append(c.vals, v); return true }

func keysetBatchRe(status string) string {
	return `(?s)WITH doomed AS \(\s+SELECT id, COALESCE\(updated_at, created_at\) AS age\s+FROM mailing_campaign_queue\s+WHERE status = '` +
		regexp.QuoteMeta(status) + `'\s+AND COALESCE\(updated_at, created_at\) < \$1\s+AND \(COALESCE\(updated_at, created_at\), id\) > \(\$2::timestamptz, \$3::uuid\)\s+ORDER BY COALESCE\(updated_at, created_at\), id\s+LIMIT \$4.*DELETE FROM mailing_campaign_queue q\s+USING doomed\s+WHERE q.id = doomed.id`
}

func keysetRow(del, sel int64, age interface{}, id interface{}) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"del", "sel", "age", "id"}).AddRow(del, sel, age, id)
}

// expectEmptyStatuses: every status in the list returns an empty batch.
func expectEmptyStatuses(mock sqlmock.Sqlmock, statuses ...string) {
	for _, s := range statuses {
		mock.ExpectQuery(keysetBatchRe(s)).WillReturnRows(keysetRow(0, 0, nil, nil))
	}
}

func gateOpen(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`pg_stat_activity`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
}

// The keyset purge is the default: one statement per status, status as a SQL
// literal (never the 5-status IN list whose only Index Cond is the age), small
// statuses before 'accepted', the cutoff fixed for the whole run, and the
// cursor advanced to the last (age, id) of the previous batch.
func TestTerminalPurgeKeyset_PerStatusLiteralCursorAdvancesFixedCutoff(t *testing.T) {
	t.Setenv("DATA_CLEANUP_TERMINAL_KEYSET_DISABLED", "")
	t.Setenv("DATA_CLEANUP_ADAPTIVE_BATCH_DISABLED", "")
	dc, mock, done := newCleanupMock(t)
	defer done()
	buf := captureCleanupLog(t)

	gateOpen(mock)
	expectEmptyStatuses(mock, "cancelled", "failed", "dead_letter", "dead_letter_strict")

	age1 := time.Date(2026, 11, 14, 9, 19, 25, 0, time.UTC)
	cut1, cur1a, cur1b, lim1 := &capture{}, &capture{}, &capture{}, &capture{}
	mock.ExpectQuery(keysetBatchRe("accepted")).WithArgs(cut1, cur1a, cur1b, lim1).
		WillReturnRows(keysetRow(10000, 10000, age1, "11111111-1111-1111-1111-111111111111"))
	cut2, cur2a, cur2b, lim2 := &capture{}, &capture{}, &capture{}, &capture{}
	mock.ExpectQuery(keysetBatchRe("accepted")).WithArgs(cut2, cur2a, cur2b, lim2).
		WillReturnRows(keysetRow(42, 42, age1.Add(time.Hour), "22222222-2222-2222-2222-222222222222"))

	dc.cleanupTerminalQueueItems(context.Background())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	if !cut1.vals[0].(time.Time).Equal(cut2.vals[0].(time.Time)) {
		t.Fatalf("cutoff must be fixed per run: %v vs %v", cut1.vals[0], cut2.vals[0])
	}
	if d := time.Since(cut1.vals[0].(time.Time)); d < 14*24*time.Hour-time.Minute || d > 14*24*time.Hour+time.Minute {
		t.Fatalf("cutoff not ~14d ago: %v", d)
	}
	if !cur1a.vals[0].(time.Time).Equal(terminalPurgeCursorStart.age) || cur1b.vals[0] != terminalPurgeCursorStart.id {
		t.Fatalf("first batch must start at the head: %v %v", cur1a.vals[0], cur1b.vals[0])
	}
	if !cur2a.vals[0].(time.Time).Equal(age1) || cur2b.vals[0] != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("second batch must resume after the last row of the first: %v %v", cur2a.vals[0], cur2b.vals[0])
	}
	if lim1.vals[0] != int64(cleanupBatchSize) {
		t.Fatalf("first LIMIT = %v, want %d", lim1.vals[0], cleanupBatchSize)
	}
	out := buf.String()
	for _, want := range []string{
		"terminal purge progress: status=accepted deleted=10042 batches=2",
		"caught_up=true",
		"Purged 10042 operationally-terminal queue rows",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in log:\n%s", want, out)
		}
	}
	// Negative: the legacy all-status statement and the timing-out COUNT are gone.
	if strings.Contains(out, "Queue stats: terminal_aged_14d") {
		t.Fatalf("keyset path must not run the full COUNT")
	}
}

// Negative control: the kill switch restores the legacy statement verbatim and
// issues no keyset statement.
func TestTerminalPurgeKeyset_KillSwitchRestoresLegacy(t *testing.T) {
	t.Setenv("DATA_CLEANUP_TERMINAL_KEYSET_DISABLED", "1")
	dc, mock, done := newCleanupMock(t)
	defer done()

	gateOpen(mock)
	mock.ExpectExec(regexp.QuoteMeta(`WITH doomed AS (
				SELECT id FROM mailing_campaign_queue
				WHERE status IN ('accepted','cancelled','failed','dead_letter','dead_letter_strict')
				  AND COALESCE(updated_at, created_at) < NOW() - INTERVAL '14 days'
				ORDER BY status, COALESCE(updated_at, created_at)
				LIMIT $1
			)
			DELETE FROM mailing_campaign_queue q
			USING doomed
			WHERE q.id = doomed.id`)).WithArgs(cleanupBatchSize).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`(?s)COUNT\(\*\).*status IN \('accepted', 'cancelled'`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`(?s)COUNT\(\*\).*html_content IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	dc.cleanupTerminalQueueItems(context.Background())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// The cursor survives into the next cycle (no re-walk of the rows deleted
// last hour) and is dropped after terminalPurgeCursorTTL.
func TestTerminalPurgeKeyset_CursorPersistsThenExpires(t *testing.T) {
	t.Setenv("DATA_CLEANUP_TERMINAL_KEYSET_DISABLED", "")
	dc, mock, done := newCleanupMock(t)
	defer done()
	captureCleanupLog(t)

	age := time.Date(2026, 11, 20, 1, 2, 3, 0, time.UTC)
	gateOpen(mock)
	mock.ExpectQuery(keysetBatchRe("cancelled")).
		WillReturnRows(keysetRow(7, 7, age, "33333333-3333-3333-3333-333333333333"))
	expectEmptyStatuses(mock, "failed", "dead_letter", "dead_letter_strict", "accepted")
	dc.cleanupTerminalQueueItems(context.Background())

	// Cycle 2: resumes after the remembered row.
	gateOpen(mock)
	mock.ExpectQuery(keysetBatchRe("cancelled")).
		WithArgs(sqlmock.AnyArg(), age, "33333333-3333-3333-3333-333333333333", sqlmock.AnyArg()).
		WillReturnRows(keysetRow(0, 0, nil, nil))
	expectEmptyStatuses(mock, "failed", "dead_letter", "dead_letter_strict", "accepted")
	dc.cleanupTerminalQueueItems(context.Background())

	// Cycle 3, after the TTL: back to the head of the range.
	dc.purgeCursorsSetAt = time.Now().Add(-terminalPurgeCursorTTL - time.Minute)
	gateOpen(mock)
	mock.ExpectQuery(keysetBatchRe("cancelled")).
		WithArgs(sqlmock.AnyArg(), terminalPurgeCursorStart.age, terminalPurgeCursorStart.id, sqlmock.AnyArg()).
		WillReturnRows(keysetRow(0, 0, nil, nil))
	expectEmptyStatuses(mock, "failed", "dead_letter", "dead_letter_strict", "accepted")
	dc.cleanupTerminalQueueItems(context.Background())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// A statement timeout halves the LIMIT, the batch is retried at the new size,
// and the bounded retry budget still ends the cycle.
func TestTerminalPurgeKeyset_TimeoutHalvesAndRetryBudget(t *testing.T) {
	t.Setenv("DATA_CLEANUP_TERMINAL_KEYSET_DISABLED", "")
	t.Setenv("DATA_CLEANUP_ADAPTIVE_BATCH_DISABLED", "")
	dc, mock, done := newCleanupMock(t)
	defer done()
	buf := captureCleanupLog(t)

	gateOpen(mock)
	to := errors.New("pq: canceling statement due to statement timeout")
	mock.ExpectQuery(keysetBatchRe("cancelled")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), cleanupBatchSize).WillReturnError(to)
	mock.ExpectQuery(keysetBatchRe("cancelled")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), cleanupBatchSize/2).WillReturnError(to)
	mock.ExpectQuery(keysetBatchRe("cancelled")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), cleanupBatchSize/4).WillReturnError(to)
	// Give-up: progress probe after the (start) cursor.
	mock.ExpectQuery(`(?s)SELECT COALESCE\(updated_at, created_at\)\s+FROM mailing_campaign_queue\s+WHERE status = 'cancelled'`).
		WillReturnRows(sqlmock.NewRows([]string{"age"}).AddRow(time.Now().Add(-30 * 24 * time.Hour)))

	dc.cleanupTerminalQueueItems(context.Background())

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"batch size 10000 -> 5000 after statement timeout on mailing_campaign_queue (terminal purge)",
		"giving up this cycle after 3 consecutive batch errors (status=cancelled)",
		"status=cancelled deleted=0 batches=0",
		"caught_up=false oldest_remaining=",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if dc.batchSizeFor(terminalPurgeKey) != cleanupBatchSize/8 {
		t.Fatalf("size = %d, want %d", dc.batchSizeFor(terminalPurgeKey), cleanupBatchSize/8)
	}
}

// The gate still defers the whole purge; the keyset path issues nothing else
// (no legacy COUNT(*) on deferral).
func TestTerminalPurgeKeyset_DefersWhenBusy(t *testing.T) {
	t.Setenv("DATA_CLEANUP_TERMINAL_KEYSET_DISABLED", "")
	dc, mock, done := newCleanupMock(t)
	defer done()
	for i := 0; i < purgeGateSamples; i++ {
		mock.ExpectQuery(`pg_stat_activity`).WillReturnRows(
			sqlmock.NewRows([]string{"count"}).AddRow(terminalPurgeMaxIOWaitBackends + 1))
	}
	dc.cleanupTerminalQueueItems(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestTerminalPurgeNextBatch(t *testing.T) {
	cases := []struct {
		cur  int
		took time.Duration
		want int
	}{
		{10000, 6 * time.Second, 5000},  // slow -> halve
		{1000, 30 * time.Second, 1000},  // floor holds
		{1500, 6 * time.Second, 1000},   // halve clamps at floor
		{5000, 1 * time.Second, 10000},  // fast -> double
		{10000, 1 * time.Second, 10000}, // ceiling holds
		{8000, 1 * time.Second, 10000},  // double clamps at ceiling
		{5000, 4 * time.Second, 5000},   // inside the band -> unchanged
	}
	for _, c := range cases {
		if got := terminalPurgeNextBatch(c.cur, c.took); got != c.want {
			t.Errorf("next(%d,%s) = %d, want %d", c.cur, c.took, got, c.want)
		}
	}
}
