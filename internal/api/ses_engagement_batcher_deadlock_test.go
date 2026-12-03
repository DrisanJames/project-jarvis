package api

import (
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

var sesTestTime = time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)

var sesDeadlockErr = &pq.Error{Code: "40P01", Message: "deadlock detected"}

// 40P01 on the campaign flush → retried once in place; nothing merged back.
func TestBatcher_CampaignFlushDeadlockRetriedOnce(t *testing.T) {
	t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", "")
	b, mock := newBatcherForTest(t)
	id := uuid.New()
	b.addCampaign(id, func(d *campaignDelta) { d.opens += 3 })

	mock.ExpectExec("UPDATE mailing_campaigns").WillReturnError(sesDeadlockErr)
	mock.ExpectExec("UPDATE mailing_campaigns").WillReturnResult(sqlmock.NewResult(0, 1))
	b.flush()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if c, _ := b.pending(); c != 0 {
		t.Fatalf("pending campaigns=%d after successful retry, want 0", c)
	}
}

// 40P01 on the subscriber flush → retried once in place.
func TestBatcher_SubscriberFlushDeadlockRetriedOnce(t *testing.T) {
	t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", "")
	b, mock := newBatcherForTest(t)
	b.addSubscriber(uuid.New(), 1, 0, sesTestTime)

	mock.ExpectExec("UPDATE mailing_subscribers").WillReturnError(sesDeadlockErr)
	mock.ExpectExec("UPDATE mailing_subscribers").WillReturnResult(sqlmock.NewResult(0, 1))
	b.flush()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if _, s := b.pending(); s != 0 {
		t.Fatalf("pending subscribers=%d, want 0", s)
	}
}

// Bounded: two deadlocks → no third attempt, deltas merged back.
func TestBatcher_DeadlockRetryBoundedToOne(t *testing.T) {
	t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", "")
	b, mock := newBatcherForTest(t)
	b.addCampaign(uuid.New(), func(d *campaignDelta) { d.opens++ })

	mock.ExpectExec("UPDATE mailing_campaigns").WillReturnError(sesDeadlockErr)
	mock.ExpectExec("UPDATE mailing_campaigns").WillReturnError(sesDeadlockErr)
	b.flush()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if c, _ := b.pending(); c != 1 {
		t.Fatalf("pending campaigns=%d, want 1 (merged back)", c)
	}
}

// Negative controls: other errors and the kill switch → single attempt, merge back.
func TestBatcher_NoInPlaceRetryForOtherErrorsOrWhenDisabled(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		failure   error
	}{
		{"generic error", "", errors.New("boom")},
		{"lock_not_available", "", &pq.Error{Code: "55P03"}},
		{"kill switch", "true", sesDeadlockErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED", tc.env)
			b, mock := newBatcherForTest(t)
			b.addCampaign(uuid.New(), func(d *campaignDelta) { d.opens++ })
			mock.ExpectExec("UPDATE mailing_campaigns").WillReturnError(tc.failure)
			b.flush()
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if c, _ := b.pending(); c != 1 {
				t.Fatalf("pending campaigns=%d, want 1", c)
			}
		})
	}
}
