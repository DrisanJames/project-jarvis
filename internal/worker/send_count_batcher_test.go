package worker

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	cA = "00000000-0000-0000-0000-00000000000a"
	cB = "00000000-0000-0000-0000-00000000000b"
)

// Many sends to two campaigns fold into ONE statement, rows sorted, deltas summed.
func TestSendCountBatcher_FoldsIntoOneSortedStatement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
	b := newSendCountBatcher(db)

	for i := 0; i < 3; i++ {
		b.Add(context.Background(), cB)
	}
	for i := 0; i < 5; i++ {
		b.Add(context.Background(), cA)
	}
	// No statement may run on Add — any per-message query fails the mock.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(cA, int64(5), cB, int64(3)).
		WillReturnResult(sqlmock.NewResult(0, 2))
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	// Nothing pending → no statement.
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A failed flush keeps the deltas and the next flush writes them (plus new ones).
func TestSendCountBatcher_FailedFlushRetainsDeltas(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
	b := newSendCountBatcher(db)

	b.Add(context.Background(), cA)
	b.Add(context.Background(), cA)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(cA, int64(2)).
		WillReturnError(errors.New("lock timeout"))
	b.Flush(context.Background())

	b.Add(context.Background(), cA)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(cA, int64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Kill switch: SEND_COUNT_BATCH_DISABLED=true runs the legacy per-message UPDATE.
func TestSendCountBatcher_KillSwitchRestoresSyncUpdate(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "true")
	b := newSendCountBatcher(db)

	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns SET sent_count = COALESCE(sent_count, 0) + 1")).
		WithArgs(cA).
		WillReturnResult(sqlmock.NewResult(0, 1))
	b.Add(context.Background(), cA)
	b.Flush(context.Background()) // nothing pending in disabled mode
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Stop drains whatever is pending.
func TestSendCountBatcher_StopDrains(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
	t.Setenv("SEND_COUNT_FLUSH_MS", "30000")
	b := newSendCountBatcher(db)
	b.Start()
	b.Add(context.Background(), cB)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(cB, int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	b.Stop()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

const (
	sA = "10000000-0000-0000-0000-00000000000a"
	sB = "10000000-0000-0000-0000-00000000000b"
)

// Per-send subscriber counters: no statement on Add, one sorted multi-row
// UPDATE on flush, and the batched statement must not touch updated_at.
func TestSubscriberReceivedBatcher_OneStatementNoUpdatedAt(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SUBSCRIBER_RECEIVED_BATCH_DISABLED", "")
	b := newSubscriberReceivedBatcher(db)

	b.Add(context.Background(), sB)
	b.Add(context.Background(), sA)
	b.Add(context.Background(), sA)
	b.Add(context.Background(), "00000000-0000-0000-0000-000000000000") // nil id is ignored
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.flushHead+b.flushTail, "updated_at") {
		t.Fatal("batched subscriber statement must not bump updated_at")
	}
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers s SET")).
		WithArgs(sA, int64(2), sB, int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 2))
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Failed flush retains the counts; the next flush carries old + new.
func TestSubscriberReceivedBatcher_FailedFlushRetains(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SUBSCRIBER_RECEIVED_BATCH_DISABLED", "")
	b := newSubscriberReceivedBatcher(db)
	b.Add(context.Background(), sA)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers s SET")).
		WithArgs(sA, int64(1)).WillReturnError(errors.New("statement timeout"))
	b.Flush(context.Background())
	b.Add(context.Background(), sA)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers s SET")).
		WithArgs(sA, int64(2)).WillReturnResult(sqlmock.NewResult(0, 1))
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Kill switch: the legacy per-message statement runs synchronously, unchanged.
func TestSubscriberReceivedBatcher_KillSwitchRunsLegacyStatement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SUBSCRIBER_RECEIVED_BATCH_DISABLED", "true")
	b := newSubscriberReceivedBatcher(db)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers SET total_emails_received = COALESCE(total_emails_received, 0) + 1, updated_at = NOW() WHERE id = $1")).
		WithArgs(sA).WillReturnResult(sqlmock.NewResult(0, 1))
	b.Add(context.Background(), sA)
	b.Flush(context.Background()) // nothing pending
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Stop drains what is pending.
func TestSubscriberReceivedBatcher_StopDrains(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SUBSCRIBER_RECEIVED_BATCH_DISABLED", "")
	t.Setenv("SUBSCRIBER_RECEIVED_FLUSH_MS", "30000")
	b := newSubscriberReceivedBatcher(db)
	b.Start()
	b.Add(context.Background(), sA)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers s SET")).
		WithArgs(sA, int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	b.Stop()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A long outage cannot grow the retry set without bound.
func TestCounterBatcher_RetrySetIsBounded(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := counterBatcherMaxPending
	counterBatcherMaxPending = 1
	defer func() { counterBatcherMaxPending = old }()
	t.Setenv("SUBSCRIBER_RECEIVED_BATCH_DISABLED", "")
	b := newSubscriberReceivedBatcher(db)
	b.Add(context.Background(), sA)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers s SET")).WillReturnError(errors.New("down"))
	b.Flush(context.Background())
	if len(b.pending) != 1 {
		t.Fatalf("within the cap the failed delta must be retained, got %d", len(b.pending))
	}
	b.Add(context.Background(), sB)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_subscribers s SET")).WillReturnError(errors.New("down"))
	b.Flush(context.Background())
	if len(b.pending) != 0 {
		t.Fatalf("over the cap the retry set must be dropped, got %d", len(b.pending))
	}
}
