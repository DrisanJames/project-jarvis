package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	reEffLog   = `INSERT INTO mailing_message_log`
	reEffTrack = `INSERT INTO mailing_tracking_events`
	reEffSDS   = `INSERT INTO mailing_subscriber_domain_state`
	reEffInbox = `INSERT INTO mailing_inbox_profiles`
)

func effTestBatcher(t *testing.T) (*sendEffectsBatcher, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	b := newSendEffectsBatcher(db)
	b.started.Store(true) // tests drive flushOnce by hand; no ticker goroutine
	return b, mock
}

func effRow(sub uuid.UUID, email string) sendEffect {
	return sendEffect{
		logID: uuid.New(), trackID: uuid.New(), messageID: "m-" + email,
		campaignID: uuid.MustParse("11111111-1111-1111-1111-111111111111"), subscriberID: sub,
		email: email, espType: "pmta", sendingDomain: "em.example.com", recipientDomain: "aol.com",
		meta: "{}", sentAt: time.Now().UTC(), stampCols: true,
	}
}

func expectEffTx(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec(reEffLog).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffTrack).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffSDS).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffInbox).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
}

// 100 sends → ONE transaction with four statements, not 400 autocommits.
func TestSendEffects_HundredSendsOneTransaction(t *testing.T) {
	b, mock := effTestBatcher(t)
	for i := 0; i < 100; i++ {
		got := b.Add(context.Background(), effRow(uuid.New(), uuid.NewString()+"@aol.com"))
		require.Equal(t, effLog|effTrack|effSDS|effInbox, got)
	}
	expectEffTx(mock)
	require.True(t, b.flushOnce(context.Background()))
	require.False(t, b.flushOnce(context.Background()), "nothing left")
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, 0, b.held)
	assert.EqualValues(t, 100, b.rowsWritten.Load())
}

// The same subscriber×domain / mailbox twice in one flush must be folded to
// one VALUES row (+2), or Postgres rejects the statement ("ON CONFLICT DO
// UPDATE command cannot affect row a second time"). Keys are sorted.
func TestSendEffects_FoldsDuplicateKeysAndSorts(t *testing.T) {
	subA := uuid.MustParse("aaaaaaaa-0000-0000-0000-000000000000")
	subB := uuid.MustParse("bbbbbbbb-0000-0000-0000-000000000000")
	rows := []sendEffect{effRow(subB, "b@aol.com"), effRow(subA, "A@aol.com"), effRow(subA, "a@aol.com")}
	for i := range rows {
		rows[i].tables = effLog | effTrack | effSDS | effInbox
	}

	_, sdsArgs := buildSDSSendUpsert(rows)
	require.Len(t, sdsArgs, 2*4, "two keys, not three")
	assert.Equal(t, subA, sdsArgs[0])
	assert.EqualValues(t, 2, sdsArgs[2])
	assert.Equal(t, subB, sdsArgs[4])
	assert.EqualValues(t, 1, sdsArgs[6])

	q, inboxArgs := buildInboxSendUpsert(rows)
	require.Len(t, inboxArgs, 2*5, "A@ and a@ are one mailbox")
	assert.True(t, inboxArgs[0].(string) < inboxArgs[5].(string), "hash order")
	assert.Contains(t, q, "total_sends, 0) + EXCLUDED.total_sends")

	// message_log / sent event are per message: never folded.
	_, logArgs := buildMessageLogInsert(rows)
	assert.Len(t, logArgs, 3*8)
	_, trArgs := buildSentEventInsert(rows)
	assert.Len(t, trArgs, 3*8)
}

// Flush failure: nothing is lost, the SAME rows (same ids) go again.
func TestSendEffects_FailedFlushRetriesSameRows(t *testing.T) {
	b, mock := effTestBatcher(t)
	e := effRow(uuid.New(), "x@aol.com")
	b.Add(context.Background(), e)

	mock.ExpectBegin()
	mock.ExpectExec(reEffLog).WillReturnError(errors.New("canceling statement due to statement timeout"))
	mock.ExpectRollback()
	require.False(t, b.flushOnce(context.Background()))
	assert.Equal(t, 1, b.held, "still owed")
	require.Len(t, b.retryQ, 1)
	assert.Equal(t, e.logID, b.retryQ[0].rows[0].logID, "retry keeps the id minted at send time")

	expectEffTx(mock)
	require.True(t, b.flushOnce(context.Background()))
	assert.Equal(t, 0, b.held)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// COMMIT errors (outcome unknown). The retry asks the database first; when the
// batch is there it is NOT applied again — the +n counters stay single.
func TestSendEffects_UnknownCommitIsNotAppliedTwice(t *testing.T) {
	b, mock := effTestBatcher(t)
	b.Add(context.Background(), effRow(uuid.New(), "x@aol.com"))

	mock.ExpectBegin()
	mock.ExpectExec(reEffLog).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffTrack).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffSDS).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffInbox).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit().WillReturnError(errors.New("driver: bad connection"))
	require.False(t, b.flushOnce(context.Background()))

	mock.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM mailing_tracking_events WHERE id = \$1 AND event_at = \$2\)`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	require.True(t, b.flushOnce(context.Background()), "landed → done, no second apply")
	assert.Equal(t, 0, b.held)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// ...and when the database says it did NOT land, the batch is applied.
func TestSendEffects_UnknownCommitNotLandedIsReapplied(t *testing.T) {
	b, mock := effTestBatcher(t)
	b.Add(context.Background(), effRow(uuid.New(), "x@aol.com"))
	b.pending = nil
	batch := &sendEffectBatch{rows: []sendEffect{effRow(uuid.New(), "y@aol.com")}, commitUnknown: true}
	batch.rows[0].tables = b.tables
	b.retryQ = append(b.retryQ, batch)

	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	expectEffTx(mock)
	require.True(t, b.flushOnce(context.Background()))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Back-pressure: a full queue BLOCKS the sender; it never drops. Space freed
// by a flush lets it through.
func TestSendEffects_FullQueueBlocksNeverDrops(t *testing.T) {
	t.Setenv("SEND_EFFECTS_MAX_PENDING", "100")
	b, mock := effTestBatcher(t)
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 100; i++ {
		b.Add(context.Background(), effRow(uuid.New(), uuid.NewString()+"@aol.com"))
	}
	done := make(chan struct{})
	go func() {
		b.Add(context.Background(), effRow(uuid.New(), "late@aol.com"))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Add returned while the queue was full")
	case <-time.After(150 * time.Millisecond):
	}
	assert.EqualValues(t, 1, b.blockedAdds.Load())

	expectEffTx(mock)
	require.True(t, b.flushOnce(context.Background()))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Add still blocked after a flush freed space")
	}
	b.mu.Lock()
	assert.Equal(t, 1, b.held, "the late row is queued, not dropped")
	b.mu.Unlock()
}

// A row the database refuses is isolated by halving; the rest of its batch
// is written.
func TestSendEffects_PoisonRowIsIsolated(t *testing.T) {
	b, mock := effTestBatcher(t)
	b.Add(context.Background(), effRow(uuid.New(), "ok@aol.com"))
	b.Add(context.Background(), effRow(uuid.New(), "bad@aol.com"))
	for i := 0; i < 3; i++ {
		mock.ExpectBegin()
		mock.ExpectExec(reEffLog).WillReturnError(errors.New("invalid input syntax"))
		mock.ExpectRollback()
		require.False(t, b.flushOnce(context.Background()))
	}
	require.Len(t, b.retryQ, 2, "split in two")
	assert.Len(t, b.retryQ[0].rows, 1)
	expectEffTx(mock) // first half lands
	require.True(t, b.flushOnce(context.Background()))
	assert.Equal(t, 1, b.held)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Stop drains what is queued.
func TestSendEffects_StopDrains(t *testing.T) {
	t.Setenv("SEND_EFFECTS_FLUSH_MS", "10000") // ticker will not fire in this test
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	b := newSendEffectsBatcher(db)
	b.Start()
	b.Add(context.Background(), effRow(uuid.New(), "x@aol.com"))
	expectEffTx(mock)
	b.Stop()
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, uint8(0), b.Add(context.Background(), effRow(uuid.New(), "after@aol.com")), "after stop the caller writes per message")
}

// Negative paths: master switch, per-table switch, not started.
func TestSendEffects_KillSwitches(t *testing.T) {
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	t.Run("not started takes nothing", func(t *testing.T) {
		assert.Equal(t, uint8(0), newSendEffectsBatcher(db).Add(context.Background(), effRow(uuid.New(), "x@aol.com")))
	})
	t.Run("master switch", func(t *testing.T) {
		t.Setenv("SEND_EFFECTS_BATCH_DISABLED", "true")
		b := newSendEffectsBatcher(db)
		b.started.Store(true)
		assert.Equal(t, uint8(0), b.Add(context.Background(), effRow(uuid.New(), "x@aol.com")))
	})
	t.Run("one table off", func(t *testing.T) {
		t.Setenv("SEND_EFFECTS_BATCH_SDS", "false")
		b := newSendEffectsBatcher(db)
		b.started.Store(true)
		got := b.Add(context.Background(), effRow(uuid.New(), "x@aol.com"))
		assert.Equal(t, effLog|effTrack|effInbox, got, "SDS stays with the caller")
		q, _ := buildSDSSendUpsert(b.pending)
		assert.Equal(t, "", q, "and the batcher writes no SDS statement")
	})
	var nilB *sendEffectsBatcher
	assert.Equal(t, uint8(0), nilB.Add(context.Background(), sendEffect{}))
}

// The folded SDS statement keeps UpsertSDSSend's rules.
func TestSendEffects_SDSRulesMatchPerMessageStatement(t *testing.T) {
	r := effRow(uuid.New(), "x@aol.com")
	r.tables = effSDS
	q, _ := buildSDSSendUpsert([]sendEffect{r})
	for _, want := range []string{
		"total_sent = mailing_subscriber_domain_state.total_sent + EXCLUDED.total_sent",
		"WHEN mailing_subscriber_domain_state.warmup_status = 'cold' THEN 'warming'",
		"WHEN mailing_subscriber_domain_state.state IN ('engaged','suppressed') THEN mailing_subscriber_domain_state.state",
		"(mailing_subscriber_domain_state.total_sent + EXCLUDED.total_sent) >= 4",
		"'warming', v.at, 'probe'",
	} {
		assert.True(t, strings.Contains(q, want), "missing: %s", want)
	}
}
