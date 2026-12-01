package worker

// QA review 2026-12-01 (perf/pg-io-cuts-1201): failing tests that pin the
// defects reported to the lead. They are expected to FAIL on the branch as
// written and pass once the fix lands.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// One side-effect table that rejects EVERY row (e.g. the 'sent' insert into a
// missing mailing_tracking_events month partition) must not stall sending.
// Legacy behaviour: log the tracking error and continue. Branch behaviour: no
// flush ever succeeds → the poison-row discard never fires (it needs another
// flush to succeed) → the queue fills to SEND_EFFECTS_MAX_PENDING → every
// send worker's Add blocks until its 30 s processItem context expires.
func TestQA_SendEffects_PersistentTableFailureMustNotStallSends(t *testing.T) {
	t.Setenv("SEND_EFFECTS_MAX_PENDING", "100")
	b, mock := effTestBatcher(t)
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 100; i++ {
		b.Add(context.Background(), effRow(uuid.New(), uuid.NewString()+"@aol.com"))
	}
	// 30 flush attempts, every one rejected by the tracking_events insert.
	for i := 0; i < 30; i++ {
		mock.ExpectBegin()
		mock.ExpectExec(reEffLog).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(reEffTrack).WillReturnError(errors.New(`no partition of relation "mailing_tracking_events" found for row`))
		mock.ExpectRollback()
		b.flushOnce(context.Background())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	b.Add(ctx, effRow(uuid.New(), "next-send@aol.com"))
	require.Less(t, time.Since(start), 250*time.Millisecond,
		"a send blocked %v on the write-behind because one side-effect table is failing", time.Since(start))
}
