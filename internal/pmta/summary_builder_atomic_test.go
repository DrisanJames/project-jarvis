package pmta

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	campA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	campB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
)

var (
	reLock   = regexp.QuoteMeta(`SELECT pg_try_advisory_xact_lock($1)`)
	reSelect = regexp.QuoteMeta(acctSummarySelectSQL)
	reUpsert = regexp.QuoteMeta(acctSummaryUpsertSQL)
	reMark   = regexp.QuoteMeta(acctSummaryMarkSQL)
)

func newAtomicBuilder(t *testing.T, batch int) (*AcctSummaryBuilder, sqlmock.Sqlmock, *sql.DB) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	b := NewAcctSummaryBuilderWithConfig(db, batch, 15*time.Second)
	b.ctx = context.Background()
	return b, mock, db
}

func rawRows() *sqlmock.Rows {
	day := time.Date(2026, 11, 20, 13, 48, 0, 0, time.UTC)
	return sqlmock.NewRows([]string{"id", "record_type", "recipient", "dom", "bc", "job", "vmta", "pool", "received_at"}).
		AddRow(int64(11), "d", "x@gmail.com", "gmail.com", "", campB, "v1", "p1", day).
		AddRow(int64(12), "b", "y@gmail.com", "gmail.com", "bad-mailbox", campA, "v1", "p1", day).
		AddRow(int64(13), "d", "z@gmail.com", "gmail.com", "", campA, "v1", "p1", day)
}

// One batch = one transaction: lock, select, upserts in sorted key order
// (campA before campB), ONE set-based mark of exactly the selected ids, commit.
func TestAcctSummaryAtomic_OneTransactionSortedUpsertsSetBasedMark(t *testing.T) {
	t.Setenv("ACCT_SUMMARY_ATOMIC_DISABLED", "")
	b, mock, db := newAtomicBuilder(t, 10)
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(reLock).WithArgs(acctSummaryLockID()).WillReturnRows(sqlmock.NewRows([]string{"l"}).AddRow(true))
	mock.ExpectQuery(reSelect).WithArgs(10).WillReturnRows(rawRows())
	// campA: 1 delivered + 1 hard bounce, total 2; campB: 1 delivered.
	mock.ExpectExec(reUpsert).WithArgs("2026-11-20", campA, "gmail", 1, 0, 1, 0, 0, 0, 0, 2).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reUpsert).WithArgs("2026-11-20", campB, "gmail", 1, 0, 0, 0, 0, 0, 0, 1).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reMark).WithArgs("{11,12,13}", `{"`+campB+`","`+campA+`","`+campA+`"}`, `{"gmail","gmail","gmail"}`).
		WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectCommit()

	n, err := b.processBatchAtomic()
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// Double-fire: the other replica holds the lock -> nothing is read or written.
func TestAcctSummaryAtomic_LockHeldSkips(t *testing.T) {
	t.Setenv("ACCT_SUMMARY_ATOMIC_DISABLED", "")
	b, mock, db := newAtomicBuilder(t, 10)
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(reLock).WillReturnRows(sqlmock.NewRows([]string{"l"}).AddRow(false))
	mock.ExpectRollback()

	b.processTickAtomic()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// A failing upsert rolls the whole batch back: no mark, no commit (the legacy
// path kept the committed upserts and left the rows unprocessed).
func TestAcctSummaryAtomic_UpsertErrorRollsBack(t *testing.T) {
	t.Setenv("ACCT_SUMMARY_ATOMIC_DISABLED", "")
	b, mock, db := newAtomicBuilder(t, 10)
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(reLock).WillReturnRows(sqlmock.NewRows([]string{"l"}).AddRow(true))
	mock.ExpectQuery(reSelect).WillReturnRows(rawRows())
	mock.ExpectExec(reUpsert).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reUpsert).WillReturnError(context.DeadlineExceeded)
	mock.ExpectRollback()

	if _, err := b.processBatchAtomic(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// If the guarded mark touches fewer rows than selected (someone else processed
// part of the batch), the deltas are NOT committed.
func TestAcctSummaryAtomic_PartialMarkRollsBack(t *testing.T) {
	t.Setenv("ACCT_SUMMARY_ATOMIC_DISABLED", "")
	b, mock, db := newAtomicBuilder(t, 10)
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(reLock).WillReturnRows(sqlmock.NewRows([]string{"l"}).AddRow(true))
	mock.ExpectQuery(reSelect).WillReturnRows(rawRows())
	mock.ExpectExec(reUpsert).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reUpsert).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reMark).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectRollback()

	if _, err := b.processBatchAtomic(); err == nil {
		t.Fatal("want error on partial mark")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// A full batch is followed by another in the same tick; a short batch ends it.
func TestAcctSummaryAtomic_LoopsWhileFull(t *testing.T) {
	t.Setenv("ACCT_SUMMARY_ATOMIC_DISABLED", "")
	t.Setenv("ACCT_SUMMARY_MAX_BATCHES_PER_TICK", "")
	b, mock, db := newAtomicBuilder(t, 3)
	defer db.Close()

	for i := 0; i < 2; i++ {
		mock.ExpectBegin()
		mock.ExpectQuery(reLock).WillReturnRows(sqlmock.NewRows([]string{"l"}).AddRow(true))
		if i == 0 {
			mock.ExpectQuery(reSelect).WithArgs(3).WillReturnRows(rawRows())
			mock.ExpectExec(reUpsert).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(reUpsert).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(reMark).WillReturnResult(sqlmock.NewResult(0, 3))
			mock.ExpectCommit()
		} else {
			mock.ExpectQuery(reSelect).WithArgs(3).WillReturnRows(
				sqlmock.NewRows([]string{"id", "record_type", "recipient", "dom", "bc", "job", "vmta", "pool", "received_at"}))
			mock.ExpectRollback()
		}
	}
	b.processTickAtomic()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// Negative control: the kill switch runs the legacy batch — no transaction,
// no lock, per-row UPDATE.
func TestAcctSummaryAtomic_KillSwitchRestoresLegacy(t *testing.T) {
	t.Setenv("ACCT_SUMMARY_ATOMIC_DISABLED", "1")
	b, mock, db := newAtomicBuilder(t, 10)
	defer db.Close()

	mock.ExpectQuery(reSelect).WithArgs(10).WillReturnRows(
		sqlmock.NewRows([]string{"id", "record_type", "recipient", "dom", "bc", "job", "vmta", "pool", "received_at"}).
			AddRow(int64(11), "d", "x@gmail.com", "gmail.com", "", campA, "v1", "p1", time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)))
	mock.ExpectExec(reUpsert).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE pmta_acct_raw SET processed = TRUE, campaign_id = $2::uuid, recipient_isp = $3
			WHERE id = $1`)).WithArgs(int64(11), campA, "gmail").WillReturnResult(sqlmock.NewResult(0, 1))

	b.processBatch()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
