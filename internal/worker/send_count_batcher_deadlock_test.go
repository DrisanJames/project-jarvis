package worker

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"sort"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

var deadlockErr = &pq.Error{Code: "40P01", Message: "deadlock detected"}

func pendingLen(b *sendCountBatcher) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// One VALUES row per id, ids ascending in uuid byte order (the order the SES
// engagement batcher uses for the same rows), across many ids.
func TestSendCountBatcher_OneRowPerIDAscending(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
	b := newSendCountBatcher(db)

	ids := make([]uuid.UUID, 40)
	for i := range ids {
		ids[i] = uuid.New()
		for k := 0; k <= i%3; k++ { // 1..3 sends each
			b.Add(context.Background(), ids[i].String())
		}
	}
	idx := make([]int, len(ids))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, c int) bool {
		x, y := ids[idx[a]], ids[idx[c]]
		for k := 0; k < 16; k++ {
			if x[k] != y[k] {
				return x[k] < y[k]
			}
		}
		return false
	})
	var want []driver.Value
	for _, i := range idx {
		want = append(want, ids[i].String(), int64(i%3+1))
	}
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(want...).WillReturnResult(sqlmock.NewResult(0, 40))
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// 40P01 once → same statement retried immediately, deltas written, nothing pending.
func TestSendCountBatcher_DeadlockRetriedOnce(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
	t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", "")
	b := newSendCountBatcher(db)
	b.Add(context.Background(), cA)
	b.Add(context.Background(), cB)

	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(cA, int64(1), cB, int64(1)).WillReturnError(deadlockErr)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).
		WithArgs(cA, int64(1), cB, int64(1)).WillReturnResult(sqlmock.NewResult(0, 2))
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if n := pendingLen(b); n != 0 {
		t.Fatalf("pending=%d after successful retry, want 0", n)
	}
}

// Two deadlocks in a row → no third attempt; deltas merge back for the next tick.
func TestSendCountBatcher_DeadlockRetryIsBoundedToOne(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
	t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", "")
	b := newSendCountBatcher(db)
	b.Add(context.Background(), cA)

	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).WillReturnError(deadlockErr)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).WillReturnError(deadlockErr)
	b.Flush(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if n := pendingLen(b); n != 1 {
		t.Fatalf("pending=%d, want the delta merged back", n)
	}
}

// Negative controls: a non-deadlock error is not retried in place, and the
// kill switch disables the retry for 40P01 too.
func TestSendCountBatcher_NoRetryForOtherErrorsOrWhenDisabled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		failure error
	}{
		{"lock timeout not retried", "", errors.New("pq: canceling statement due to lock timeout")},
		{"serialization failure not retried", "", &pq.Error{Code: "40001"}},
		{"kill switch", "true", deadlockErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			t.Setenv("SEND_COUNT_BATCH_DISABLED", "")
			t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", tc.env)
			b := newSendCountBatcher(db)
			b.Add(context.Background(), cA)
			mock.ExpectExec(regexp.QuoteMeta("UPDATE mailing_campaigns c SET")).WillReturnError(tc.failure)
			b.Flush(context.Background()) // a second Exec would be unexpected → error, but pending check below catches it too
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if n := pendingLen(b); n != 1 {
				t.Fatalf("pending=%d, want 1 (merged back, not retried in place)", n)
			}
		})
	}
}
