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

func expectEffBatch(mock sqlmock.Sqlmock) {
	mock.ExpectExec(reEffLog).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffTrack).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffSDS).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffInbox).WillReturnResult(sqlmock.NewResult(0, 1))
}

// 100 sends → four statements (one per table), not 400.
func TestSendEffects_HundredSendsFourStatements(t *testing.T) {
	b, mock := effTestBatcher(t)
	for i := 0; i < 100; i++ {
		got := b.Add(context.Background(), effRow(uuid.New(), uuid.NewString()+"@aol.com"))
		require.Equal(t, effAll, got)
	}
	expectEffBatch(mock)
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
		rows[i].tables = effAll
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

// One table's batch fails → THAT table's rows are written with the
// per-message statement right away, the other three tables are batched as
// normal, and nothing is kept for retry.
func TestSendEffects_FailedTableFallsBackPerMessage(t *testing.T) {
	b, mock := effTestBatcher(t)
	b.Add(context.Background(), effRow(uuid.New(), "x@aol.com"))
	b.Add(context.Background(), effRow(uuid.New(), "y@aol.com"))

	mock.ExpectExec(reEffLog).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(reEffTrack + ` .+FROM \(VALUES`).WillReturnError(errors.New("canceling statement due to statement timeout"))
	// per-message 'sent' inserts — the legacy statement (gen_random_uuid, NOW())
	mock.ExpectExec(reEffTrack + ` .+gen_random_uuid\(\), camp.organization_id, \$1, \$2, 'sent', NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffTrack + ` .+gen_random_uuid\(\), camp.organization_id, \$1, \$2, 'sent', NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(reEffSDS).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(reEffInbox).WillReturnResult(sqlmock.NewResult(0, 2))

	require.True(t, b.flushOnce(context.Background()))
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, 0, b.held, "batch dropped after the per-message write, no retry state")
	st := &b.perTable[1]
	assert.EqualValues(t, 1, st.batchFailed.Load())
	assert.EqualValues(t, 2, st.fallbackRows.Load())
	assert.EqualValues(t, 1, b.perTable[0].batchOK.Load())
	assert.EqualValues(t, 0, b.perTable[2].fallbackRows.Load())
}

// The lead's acceptance test: the 'sent' table rejects EVERY row, forever.
// Sends keep flowing at full speed (Add never waits) and the other three
// tables keep landing as batches every flush.
func TestSendEffects_PermanentSentFailureLeavesSendsAndOtherTablesUnaffected(t *testing.T) {
	t.Setenv("SEND_EFFECTS_MAX_PENDING", "100")
	t.Setenv("SEND_EFFECTS_FLUSH_ROWS", "50")
	b, mock := effTestBatcher(t)
	partErr := errors.New(`no partition of relation "mailing_tracking_events" found for row`)
	const flushes = 40
	for f := 0; f < flushes; f++ {
		start := time.Now()
		for i := 0; i < 50; i++ {
			require.Equal(t, effAll, b.Add(context.Background(), effRow(uuid.New(), uuid.NewString()+"@aol.com")),
				"flush %d: the batcher must keep taking every table", f)
		}
		require.Less(t, time.Since(start), 50*time.Millisecond, "50 Adds must not wait")
		mock.ExpectExec(reEffLog).WillReturnResult(sqlmock.NewResult(0, 50))
		mock.ExpectExec(reEffTrack).WillReturnError(partErr)
		for i := 0; i < 50; i++ {
			mock.ExpectExec(reEffTrack).WillReturnError(partErr) // legacy: logged, dropped
		}
		mock.ExpectExec(reEffSDS).WillReturnResult(sqlmock.NewResult(0, 50))
		mock.ExpectExec(reEffInbox).WillReturnResult(sqlmock.NewResult(0, 50))
		require.True(t, b.flushOnce(context.Background()))
		require.Equal(t, 0, b.held, "flush %d left rows behind", f)
	}
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.EqualValues(t, 0, b.blockedAdds.Load(), "no send was ever turned away or held")
	for _, i := range []int{0, 2, 3} {
		assert.EqualValues(t, flushes, b.perTable[i].batchOK.Load(), "table %s", effTables[i].name)
		assert.EqualValues(t, 0, b.perTable[i].batchFailed.Load(), "table %s", effTables[i].name)
	}
	assert.EqualValues(t, flushes, b.perTable[1].batchFailed.Load())
	assert.EqualValues(t, flushes*50, b.perTable[1].fallbackRows.Load())
}

// Buffer at its cap: Add returns immediately with nothing taken, so the
// caller writes per message inline. Negative control: below the cap it takes.
func TestSendEffects_FullBufferNeverWaits(t *testing.T) {
	t.Setenv("SEND_EFFECTS_MAX_PENDING", "100")
	b, _ := effTestBatcher(t)
	for i := 0; i < 100; i++ {
		require.Equal(t, effAll, b.Add(context.Background(), effRow(uuid.New(), uuid.NewString()+"@aol.com")))
	}
	start := time.Now()
	got := b.Add(context.Background(), effRow(uuid.New(), "late@aol.com"))
	assert.Less(t, time.Since(start), 5*time.Millisecond)
	assert.Equal(t, uint8(0), got, "full → caller writes per message")
	assert.EqualValues(t, 1, b.blockedAdds.Load())
	b.mu.Lock()
	assert.Equal(t, 100, b.held, "the late row is the caller's, not queued")
	b.mu.Unlock()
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
	expectEffBatch(mock)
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
		b.Start()
		assert.False(t, b.launched.Load(), "kill switch: no flusher goroutine")
		assert.False(t, b.started.Load())
		assert.Equal(t, uint8(0), b.Add(context.Background(), effRow(uuid.New(), "x@aol.com")), "every table per message")
		done := make(chan struct{})
		go func() { b.Stop(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Stop waited on a batcher that never started")
		}
		assert.Equal(t, 0, b.held)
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
		"last_mailed_at = NOW()",
	} {
		assert.True(t, strings.Contains(q, want), "missing: %s", want)
	}
}
