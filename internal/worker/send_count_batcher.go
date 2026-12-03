package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
)

// send_count_batcher.go takes mailing_campaigns.sent_count off the per-message
// send path.
//
// THE PROBLEM (measured in production 2026-12-01 11:51 MT)
// Every successful send ran
//
//	UPDATE mailing_campaigns SET sent_count = sent_count + 1 WHERE id = $1
//
// synchronously inside the worker. With the day's volume concentrated in a few
// large campaigns, all 50 send workers (25 per task x 2) serialize on the same
// few campaign rows; the SES engagement batcher's multi-row flush
// (api/ses_engagement_batcher.go) then waits on those rows while holding
// others, and the two form a convoy. Eight pg_stat_activity samples over 30 s:
// 37-50 of the 50 workers were in Lock waits on this one statement; waits up
// to 28 s. sent_last_15m fell from ~70k to ~42k while the queue grew.
//
// THE FIX — same shape as the SES engagement batcher: fold increments in
// memory and flush every interval as ONE statement over all campaigns, rows in
// a stable order (no deadlocks with the engagement flush, which sorts the same
// way). sent_count becomes eventually consistent within one interval; it is a
// reporting rollup (mailing_message_log is the per-message record).
//
// Kill switch: SEND_COUNT_BATCH_DISABLED=true restores the synchronous
// per-message UPDATE without a code change. SEND_COUNT_FLUSH_MS sets the
// interval (default 2000, clamped 200..30000).

//
// The same batcher also carries the per-send subscriber counter
// (newSubscriberReceivedBatcher): UPDATE mailing_subscribers SET
// total_emails_received = ... ran once per accepted message as its own
// autocommit transaction (one WAL flush each). Subscriber ids rarely repeat
// inside one interval, so the saving there is statements/commits, not folds.
// Kill switch SUBSCRIBER_RECEIVED_BATCH_DISABLED=true; interval
// SUBSCRIBER_RECEIVED_FLUSH_MS.

type sendCountBatcher struct {
	db       *sql.DB
	disabled bool
	interval time.Duration

	// label names the batcher in logs. syncSQL is the legacy per-message
	// statement (kill-switch path, $1 = id). flushHead/flushTail wrap the
	// VALUES list of the multi-row flush, which is aliased v(id, n).
	label     string
	syncSQL   string
	flushHead string
	flushTail string

	mu      sync.Mutex
	pending map[string]int64

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

const sendCountFlushChunk = 500

// counterBatcherMaxPending caps the rows kept for retry after failed flushes.
var counterBatcherMaxPending = 500000

func newSendCountBatcher(db *sql.DB) *sendCountBatcher {
	return newCounterBatcher(db, "SendCountBatcher", "SEND_COUNT_BATCH_DISABLED", "SEND_COUNT_FLUSH_MS",
		`UPDATE mailing_campaigns SET sent_count = COALESCE(sent_count, 0) + 1, updated_at = NOW() WHERE id = $1`,
		`
		UPDATE mailing_campaigns c SET
			sent_count = COALESCE(c.sent_count, 0) + v.n,
			updated_at = NOW()
		FROM (VALUES `, `) AS v(id, n)
		WHERE c.id = v.id`)
}

// newSubscriberReceivedBatcher batches mailing_subscribers.total_emails_received.
//
// The batched statement does NOT bump updated_at. Verified 2026-12-01: no
// reader depends on a send moving mailing_subscribers.updated_at — its only
// consumers are the churn rollup (audience_growth_rollup.go, terminal statuses
// only, where a send-time bump would mis-date the churn day) and
// IntelligenceBuilder, which is not started at boot. The kill-switch path keeps
// the legacy statement byte-for-byte.
func newSubscriberReceivedBatcher(db *sql.DB) *sendCountBatcher {
	return newCounterBatcher(db, "SubscriberReceivedBatcher", "SUBSCRIBER_RECEIVED_BATCH_DISABLED", "SUBSCRIBER_RECEIVED_FLUSH_MS",
		`UPDATE mailing_subscribers SET total_emails_received = COALESCE(total_emails_received, 0) + 1, updated_at = NOW() WHERE id = $1`,
		`
		UPDATE mailing_subscribers s SET
			total_emails_received = COALESCE(s.total_emails_received, 0) + v.n
		FROM (VALUES `, `) AS v(id, n)
		WHERE s.id = v.id`)
}

func newCounterBatcher(db *sql.DB, label, disableEnv, intervalEnv, syncSQL, flushHead, flushTail string) *sendCountBatcher {
	b := &sendCountBatcher{
		db:        db,
		disabled:  strings.EqualFold(strings.TrimSpace(os.Getenv(disableEnv)), "true"),
		interval:  2 * time.Second,
		label:     label,
		syncSQL:   syncSQL,
		flushHead: flushHead,
		flushTail: flushTail,
		pending:   make(map[string]int64),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	if raw := strings.TrimSpace(os.Getenv(intervalEnv)); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil {
			if ms < 200 {
				ms = 200
			}
			if ms > 30000 {
				ms = 30000
			}
			b.interval = time.Duration(ms) * time.Millisecond
		}
	}
	return b
}

// Add records one sent message for the row id (campaign or subscriber). In
// disabled mode it runs the legacy synchronous UPDATE.
func (b *sendCountBatcher) Add(ctx context.Context, campaignID string) {
	if campaignID == "" || campaignID == "00000000-0000-0000-0000-000000000000" {
		return
	}
	if b.disabled {
		b.db.ExecContext(ctx, b.syncSQL, campaignID)
		return
	}
	b.mu.Lock()
	b.pending[campaignID]++
	b.mu.Unlock()
}

// Start runs the flush loop until Stop. Stop drains a final flush.
func (b *sendCountBatcher) Start() {
	go func() {
		defer close(b.doneCh)
		t := time.NewTicker(b.interval)
		defer t.Stop()
		for {
			select {
			case <-b.stopCh:
				b.Flush(context.Background())
				return
			case <-t.C:
				b.Flush(context.Background())
			}
		}
	}()
}

// Stop drains pending counts and waits (bounded) for the loop to exit.
func (b *sendCountBatcher) Stop() {
	b.stopOnce.Do(func() { close(b.stopCh) })
	select {
	case <-b.doneCh:
	case <-time.After(30 * time.Second):
		log.Printf("[%s] stop timed out waiting for final flush", b.label)
	}
}

// Flush writes every pending delta. On a failed chunk the unwritten deltas are
// merged back so the next tick retries them.
func (b *sendCountBatcher) Flush(ctx context.Context) {
	b.mu.Lock()
	if len(b.pending) == 0 {
		b.mu.Unlock()
		return
	}
	snap := b.pending
	b.pending = make(map[string]int64, len(snap))
	b.mu.Unlock()

	ids := make([]string, 0, len(snap))
	for id, n := range snap {
		if n > 0 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	for start := 0; start < len(ids); start += sendCountFlushChunk {
		end := start + sendCountFlushChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		if err := b.flushChunk(ctx, chunk, snap); err != nil {
			log.Printf("[%s] flush of %d rows failed, retrying next tick: %v", b.label, len(ids)-start, err)
			b.mu.Lock()
			// Bound the retry set: with the database down for a long time the
			// subscriber batcher would otherwise grow by one entry per send.
			// The counters are rollups (mailing_message_log is the record).
			if len(b.pending)+len(ids)-start > counterBatcherMaxPending {
				var lost int64
				for _, id := range ids[start:] {
					lost += snap[id]
				}
				b.mu.Unlock()
				log.Printf("[%s] retry set over %d rows; dropped %d increments", b.label, counterBatcherMaxPending, lost)
				return
			}
			for _, id := range ids[start:] {
				b.pending[id] += snap[id]
			}
			b.mu.Unlock()
			return
		}
	}
}

func (b *sendCountBatcher) flushChunk(ctx context.Context, ids []string, snap map[string]int64) error {
	tuples := make([]string, 0, len(ids))
	args := make([]interface{}, 0, len(ids)*2)
	for i, id := range ids {
		if i == 0 {
			tuples = append(tuples, "($1::uuid,$2::bigint)")
		} else {
			tuples = append(tuples, fmt.Sprintf("($%d,$%d)", i*2+1, i*2+2))
		}
		args = append(args, id, snap[id])
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	q := b.flushHead + strings.Join(tuples, ",") + b.flushTail
	_, err := b.db.ExecContext(cctx, q, args...)
	if isDeadlockErr(err) && counterFlushDeadlockRetryEnabled() && cctx.Err() == nil {
		// The deadlock victim's statement was rolled back whole (autocommit), so
		// re-running it cannot double-apply a delta. One immediate retry; a
		// second failure falls back to the merge-back + next-tick retry.
		log.Printf("[%s] flush chunk of %d rows hit deadlock_detected (40P01), retrying once", b.label, len(ids))
		_, err = b.db.ExecContext(cctx, q, args...)
	}
	return err
}

// isDeadlockErr reports SQLSTATE 40P01 (deadlock_detected).
func isDeadlockErr(err error) bool {
	var pe *pq.Error
	return err != nil && errors.As(err, &pe) && pe.Code == "40P01"
}

// counterFlushDeadlockRetryEnabled: COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED=true
// restores the previous behaviour (no in-place retry; deltas merge back and the
// next tick retries). Default ON.
func counterFlushDeadlockRetryEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("COUNTER_FLUSH_DEADLOCK_RETRY_DISABLED")), "true")
}
