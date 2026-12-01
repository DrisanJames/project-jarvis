package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/ignite/sparkpost-monitor/internal/mailing"
)

// send_effects_batcher.go is the write-behind for the per-send side effects.
//
// BEFORE (per accepted message, each its own autocommit transaction = its own
// WAL flush):
//
//	1. UPDATE mailing_campaign_queue          (mark sent — the outbox record)
//	2. INSERT mailing_message_log
//	3. INSERT mailing_tracking_events 'sent'
//	4. UPSERT mailing_subscriber_domain_state
//	5. UPSERT mailing_inbox_profiles
//	6. UPDATE mailing_campaigns sent_count        (batched in 3a14b5f)
//	7. UPDATE mailing_subscribers total_emails_received (batched in B1)
//
// AFTER: 1 stays synchronous — it is the send's durability and idempotency
// record (submitting → accepted with the message id), and the reconciler and
// the claim guard read it. 2–5 are queued here and written as ONE transaction
// per flush: one multi-row INSERT per table, rows for the same conflict key
// folded inside the flush (ON CONFLICT cannot touch one row twice in a
// statement), keys in a fixed order.
//
// GUARANTEES
//   - Never dropped under pressure: the queue is bounded and Add BLOCKS the
//     send worker when it is full (back-pressure), it does not discard.
//   - A failed flush is retried with the same rows. message_log and the 'sent'
//     event carry ids minted when the send happened and insert ON CONFLICT DO
//     NOTHING, so a retry cannot duplicate them. If COMMIT itself returns an
//     error (outcome unknown) the next attempt first asks the database whether
//     the batch landed, so the +n counters are not applied twice.
//   - A batch that keeps failing is split in half until the failing row is
//     alone. One row the database rejects 20 times while other flushes are
//     succeeding is logged and discarded (the legacy path discarded it on the
//     first error).
//   - Stop() drains.
//
// CRASH WINDOW. If the process is killed (OOM, SIGKILL, host loss) the sends
// whose side effects were still in memory — at most one flush interval plus a
// flush in flight, i.e. about 1–2 s of this task's sends — keep their queue row
// ('accepted', message_id, sent_at) but have no message_log row, no 'sent'
// event, no SDS last_mailed_at/total_sent bump and no inbox-profile send count.
// A graceful stop (deploy, scale-in) loses nothing.
//
// Switches (default: all batched):
//
//	SEND_EFFECTS_BATCH_DISABLED=true            everything back to per-message
//	SEND_EFFECTS_BATCH_MESSAGE_LOG=false        that table back to per-message
//	SEND_EFFECTS_BATCH_TRACKING_SENT=false
//	SEND_EFFECTS_BATCH_SDS=false
//	SEND_EFFECTS_BATCH_INBOX_PROFILE=false
//	SEND_EFFECTS_FLUSH_MS (1000, 100..10000)    SEND_EFFECTS_FLUSH_ROWS (500, 1..2000)
//	SEND_EFFECTS_MAX_PENDING (20000)

const (
	effLog uint8 = 1 << iota
	effTrack
	effSDS
	effInbox
)

// sendEffect is one accepted message's deferred side effects.
type sendEffect struct {
	logID, trackID   uuid.UUID
	messageID        string
	campaignID       uuid.UUID
	subscriberID     uuid.UUID
	email            string
	espType          string
	partnerDatasetID uuid.UUID // uuid.Nil = NULL
	sendingDomain    string
	recipientDomain  string
	meta             string
	sentAt           time.Time
	stampCols        bool
	tables           uint8 // which tables this row still owes
}

type sendEffectBatch struct {
	rows          []sendEffect
	fails         int
	okAtFirstFail uint64
	commitUnknown bool
}

type sendEffectsBatcher struct {
	db       *sql.DB
	tables   uint8 // tables this batcher takes; 0 = disabled
	interval time.Duration
	chunk    int
	maxRows  int

	mu      sync.Mutex
	pending []sendEffect
	retryQ  []*sendEffectBatch
	held    int // rows in pending + retryQ + the batch being written
	space   chan struct{}

	started  atomic.Bool
	kick     chan struct{}
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}

	okFlushes, failedFlushes, rowsWritten, rowsDiscarded, blockedAdds atomic.Uint64
}

func sendEffectsEnvInt(name string, def, min, max int) int {
	if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n < min {
				n = min
			}
			if n > max {
				n = max
			}
			return n
		}
	}
	return def
}

func newSendEffectsBatcher(db *sql.DB) *sendEffectsBatcher {
	b := &sendEffectsBatcher{
		db:       db,
		interval: time.Duration(sendEffectsEnvInt("SEND_EFFECTS_FLUSH_MS", 1000, 100, 10000)) * time.Millisecond,
		chunk:    sendEffectsEnvInt("SEND_EFFECTS_FLUSH_ROWS", 500, 1, 2000),
		maxRows:  sendEffectsEnvInt("SEND_EFFECTS_MAX_PENDING", 20000, 100, 1000000),
		space:    make(chan struct{}),
		kick:     make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	off := func(name string) bool {
		return strings.EqualFold(strings.TrimSpace(os.Getenv(name)), "false")
	}
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("SEND_EFFECTS_BATCH_DISABLED")), "true") {
		if !off("SEND_EFFECTS_BATCH_MESSAGE_LOG") {
			b.tables |= effLog
		}
		if !off("SEND_EFFECTS_BATCH_TRACKING_SENT") {
			b.tables |= effTrack
		}
		if !off("SEND_EFFECTS_BATCH_SDS") {
			b.tables |= effSDS
		}
		if !off("SEND_EFFECTS_BATCH_INBOX_PROFILE") {
			b.tables |= effInbox
		}
	}
	return b
}

// Add queues e and returns the tables the batcher took responsibility for; the
// caller writes every other table synchronously, as before. Blocks while the
// queue is full (back-pressure). A cancelled ctx stops the waiting, never the
// enqueue: an accepted send's effects are not discarded.
func (b *sendEffectsBatcher) Add(ctx context.Context, e sendEffect) uint8 {
	// Not started (or already stopped and drained) = nobody will flush, so the
	// caller keeps writing per message.
	if b == nil || b.tables == 0 || !b.started.Load() {
		return 0
	}
	e.tables = b.tables
	blocked := false
	for {
		b.mu.Lock()
		if b.held < b.maxRows || ctx.Err() != nil {
			b.pending = append(b.pending, e)
			b.held++
			full := len(b.pending) >= b.chunk
			b.mu.Unlock()
			if full {
				select {
				case b.kick <- struct{}{}:
				default:
				}
			}
			return e.tables
		}
		space := b.space
		b.mu.Unlock()
		if !blocked {
			blocked = true
			b.blockedAdds.Add(1)
		}
		select {
		case <-space:
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (b *sendEffectsBatcher) Start() {
	registerSendEffectsBatcher(b)
	b.started.Store(true)
	go func() {
		defer close(b.doneCh)
		t := time.NewTicker(b.interval)
		defer t.Stop()
		for {
			select {
			case <-b.stopCh:
				b.drain(30 * time.Second)
				// Anything a straggling worker hands over after this point is
				// written per message by the caller; one last pass picks up
				// rows that raced the switch.
				b.started.Store(false)
				b.drain(5 * time.Second)
				return
			case <-t.C:
			case <-b.kick:
			}
			// Write until less than a full chunk is waiting; stop at the first
			// failure so a database that is down is retried once per tick, not
			// in a hot loop.
			for b.flushOnce(context.Background()) {
				b.mu.Lock()
				more := len(b.pending) >= b.chunk || len(b.retryQ) > 0
				b.mu.Unlock()
				if !more {
					break
				}
			}
		}
	}()
}

// Stop drains everything queued and waits (bounded) for it.
func (b *sendEffectsBatcher) Stop() {
	b.stopOnce.Do(func() { close(b.stopCh) })
	select {
	case <-b.doneCh:
	case <-time.After(40 * time.Second):
		log.Printf("[SendEffects] stop timed out waiting for the final drain")
	}
}

func (b *sendEffectsBatcher) drain(budget time.Duration) {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		left := b.held
		b.mu.Unlock()
		if left == 0 {
			return
		}
		if !b.flushOnce(context.Background()) {
			time.Sleep(200 * time.Millisecond)
		}
	}
	b.mu.Lock()
	left := b.held
	b.mu.Unlock()
	if left > 0 {
		log.Printf("[SendEffects] SHUTDOWN with %d sends' side effects unwritten (queue rows are intact)", left)
	}
}

// flushOnce writes one batch (a retry first, else the next chunk of pending).
// Returns true when a batch was written; false when there was nothing to do or
// the write failed.
func (b *sendEffectsBatcher) flushOnce(ctx context.Context) bool {
	b.mu.Lock()
	var batch *sendEffectBatch
	if len(b.retryQ) > 0 {
		batch = b.retryQ[0]
		b.retryQ = b.retryQ[1:]
	} else if len(b.pending) > 0 {
		n := len(b.pending)
		if n > b.chunk {
			n = b.chunk
		}
		batch = &sendEffectBatch{rows: append([]sendEffect(nil), b.pending[:n]...)}
		b.pending = append(b.pending[:0], b.pending[n:]...)
	}
	b.mu.Unlock()
	if batch == nil {
		return false
	}

	err := b.apply(ctx, batch)
	if err == nil {
		b.okFlushes.Add(1)
		b.rowsWritten.Add(uint64(len(batch.rows)))
		b.release(len(batch.rows))
		return true
	}

	b.failedFlushes.Add(1)
	if batch.fails == 0 {
		batch.okAtFirstFail = b.okFlushes.Load()
	}
	batch.fails++
	log.Printf("[SendEffects] flush of %d sends failed (attempt %d), retrying: %v", len(batch.rows), batch.fails, err)

	switch {
	case len(batch.rows) > 1 && batch.fails >= 3 && !batch.commitUnknown:
		// Isolate a row the database refuses: halve and retry each half.
		mid := len(batch.rows) / 2
		b.mu.Lock()
		b.retryQ = append(b.retryQ, &sendEffectBatch{rows: batch.rows[:mid]}, &sendEffectBatch{rows: batch.rows[mid:]})
		b.mu.Unlock()
	case len(batch.rows) == 1 && batch.fails >= 20 && b.okFlushes.Load() > batch.okAtFirstFail:
		// Other flushes succeed, this row never does: it is the row, not the
		// database. The legacy path dropped it on its first error.
		r := batch.rows[0]
		log.Printf("[SendEffects] DISCARDING side effects of one send after %d failed attempts campaign=%s subscriber=%s message_id=%s: %v",
			batch.fails, r.campaignID, r.subscriberID, r.messageID, err)
		b.rowsDiscarded.Add(1)
		b.release(1)
	default:
		b.mu.Lock()
		b.retryQ = append(b.retryQ, batch)
		b.mu.Unlock()
	}
	return false
}

func (b *sendEffectsBatcher) release(n int) {
	b.mu.Lock()
	b.held -= n
	close(b.space)
	b.space = make(chan struct{})
	b.mu.Unlock()
}

// apply writes the batch in one transaction.
func (b *sendEffectsBatcher) apply(ctx context.Context, batch *sendEffectBatch) error {
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	if batch.commitUnknown {
		landed, err := b.batchLanded(cctx, batch)
		if err != nil {
			return fmt.Errorf("commit outcome still unknown: %w", err)
		}
		if landed {
			return nil
		}
		batch.commitUnknown = false
	}

	tx, err := b.db.BeginTx(cctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows := batch.rows
	if q, args := buildMessageLogInsert(rows); q != "" {
		if _, err := tx.ExecContext(cctx, q, args...); err != nil {
			return fmt.Errorf("message_log: %w", err)
		}
	}
	if q, args := buildSentEventInsert(rows); q != "" {
		if _, err := tx.ExecContext(cctx, q, args...); err != nil {
			return fmt.Errorf("tracking_events: %w", err)
		}
	}
	if q, args := buildSDSSendUpsert(rows); q != "" {
		if _, err := tx.ExecContext(cctx, q, args...); err != nil {
			return fmt.Errorf("subscriber_domain_state: %w", err)
		}
	}
	if q, args := buildInboxSendUpsert(rows); q != "" {
		if _, err := tx.ExecContext(cctx, q, args...); err != nil {
			return fmt.Errorf("inbox_profiles: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		// The transaction may or may not be durable. Do not blindly re-apply
		// the +n counters: find out first (see batchLanded).
		batch.commitUnknown = true
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// batchLanded answers "did the transaction whose COMMIT errored actually
// commit?" by looking for one of its id-keyed rows. With neither id-keyed table
// batched there is nothing to look for and the batch is re-applied.
func (b *sendEffectsBatcher) batchLanded(ctx context.Context, batch *sendEffectBatch) (bool, error) {
	for _, r := range batch.rows {
		var exists bool
		switch {
		case r.tables&effTrack != 0:
			err := b.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mailing_tracking_events WHERE id = $1 AND event_at = $2)`, r.trackID, r.sentAt).Scan(&exists)
			return exists, err
		case r.tables&effLog != 0:
			err := b.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mailing_message_log WHERE id = $1)`, r.logID).Scan(&exists)
			return exists, err
		}
	}
	return false, nil
}

func nullableUUID(u uuid.UUID) interface{} {
	if u == uuid.Nil {
		return nil
	}
	return u
}

func batchStampCols(rows []sendEffect) bool {
	for _, r := range rows {
		if !r.stampCols {
			return false
		}
	}
	return true
}

// valuesList renders n tuples of `width` placeholders; the first tuple carries
// the casts so Postgres types the whole VALUES list.
func valuesList(n, width int, casts []string) string {
	var sb strings.Builder
	p := 1
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('(')
		for j := 0; j < width; j++ {
			if j > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(p))
			if i == 0 {
				sb.WriteString("::")
				sb.WriteString(casts[j])
			}
			p++
		}
		sb.WriteByte(')')
	}
	return sb.String()
}

// buildMessageLogInsert: one row per send, same columns and the same
// "organization from the campaign row" rule as the per-message statement.
func buildMessageLogInsert(rows []sendEffect) (string, []interface{}) {
	var args []interface{}
	n := 0
	for _, r := range rows {
		if r.tables&effLog == 0 {
			continue
		}
		args = append(args, r.logID, r.messageID, r.campaignID, r.subscriberID, r.email, r.espType, nullableUUID(r.partnerDatasetID), r.sentAt)
		n++
	}
	if n == 0 {
		return "", nil
	}
	cols, sel := ", partner_dataset_id", ", v.pd"
	if !batchStampCols(rows) {
		cols, sel = "", ""
	}
	return `
		INSERT INTO mailing_message_log (id, message_id, organization_id, campaign_id, subscriber_id, email, esp_type, sent_at` + cols + `)
		SELECT v.id, v.message_id, camp.organization_id, v.campaign_id, v.subscriber_id, v.email, v.esp_type, v.sent_at` + sel + `
		FROM (VALUES ` + valuesList(n, 8, []string{"uuid", "text", "uuid", "uuid", "text", "text", "uuid", "timestamptz"}) + `)
			AS v(id, message_id, campaign_id, subscriber_id, email, esp_type, pd, sent_at)
		JOIN mailing_campaigns camp ON camp.id = v.campaign_id
		ON CONFLICT DO NOTHING`, args
}

// buildSentEventInsert: the canonical 'sent' event (METRIC_CONTRACT §2.1),
// one row per message, attribution stamped from the campaign row.
func buildSentEventInsert(rows []sendEffect) (string, []interface{}) {
	var args []interface{}
	n := 0
	for _, r := range rows {
		if r.tables&effTrack == 0 {
			continue
		}
		args = append(args, r.trackID, r.campaignID, r.subscriberID, r.sentAt, r.sendingDomain, r.recipientDomain, r.meta, nullableUUID(r.partnerDatasetID))
		n++
	}
	if n == 0 {
		return "", nil
	}
	cols, sel := ", partner_dataset_id", ", v.pd"
	if !batchStampCols(rows) {
		cols, sel = "", ""
	}
	return `
		INSERT INTO mailing_tracking_events (id, organization_id, campaign_id, subscriber_id, event_type, event_at, sending_domain, recipient_domain, metadata, offer_id, creative_id, subject_line_id` + cols + `)
		SELECT v.id, camp.organization_id, v.campaign_id, v.subscriber_id, 'sent', v.sent_at, v.sd, v.rd, v.meta::jsonb, camp.offer_id, camp.creative_id, camp.subject_line_id` + sel + `
		FROM (VALUES ` + valuesList(n, 8, []string{"uuid", "uuid", "uuid", "timestamptz", "text", "text", "text", "uuid"}) + `)
			AS v(id, campaign_id, subscriber_id, sent_at, sd, rd, meta, pd)
		JOIN mailing_campaigns camp ON camp.id = v.campaign_id
		ON CONFLICT DO NOTHING`, args
}

// buildSDSSendUpsert folds the batch per (subscriber, sending domain) and
// applies mailing.UpsertSDSSend's rules with +n in place of +1.
func buildSDSSendUpsert(rows []sendEffect) (string, []interface{}) {
	type key struct {
		sub uuid.UUID
		dom string
	}
	type agg struct {
		n  int64
		at time.Time
	}
	m := map[key]*agg{}
	for _, r := range rows {
		if r.tables&effSDS == 0 || r.subscriberID == uuid.Nil {
			continue
		}
		d := mailing.NormalizeSendingDomain(r.sendingDomain)
		if d == "" {
			continue
		}
		k := key{r.subscriberID, d}
		a := m[k]
		if a == nil {
			a = &agg{}
			m[k] = a
		}
		a.n++
		if r.sentAt.After(a.at) {
			a.at = r.sentAt
		}
	}
	if len(m) == 0 {
		return "", nil
	}
	keys := make([]key, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if a, b := keys[i].sub.String(), keys[j].sub.String(); a != b {
			return a < b
		}
		return keys[i].dom < keys[j].dom
	})
	args := make([]interface{}, 0, len(keys)*4)
	for _, k := range keys {
		args = append(args, k.sub, k.dom, m[k].n, m[k].at)
	}
	return `
		INSERT INTO mailing_subscriber_domain_state
			(subscriber_id, sending_domain, total_sent, last_mailed_at, warmup_status, warmup_status_changed_at, state, state_updated_at, created_at, updated_at)
		SELECT v.sub, v.dom, v.n, v.at, 'warming', v.at, 'probe', v.at, v.at, v.at
		FROM (VALUES ` + valuesList(len(keys), 4, []string{"uuid", "text", "bigint", "timestamptz"}) + `) AS v(sub, dom, n, at)
		ON CONFLICT (subscriber_id, sending_domain) DO UPDATE SET
			total_sent = mailing_subscriber_domain_state.total_sent + EXCLUDED.total_sent,
			last_mailed_at = GREATEST(COALESCE(mailing_subscriber_domain_state.last_mailed_at, EXCLUDED.last_mailed_at), EXCLUDED.last_mailed_at),
			warmup_status = CASE
				WHEN mailing_subscriber_domain_state.warmup_status = 'cold' THEN 'warming'
				ELSE mailing_subscriber_domain_state.warmup_status
			END,
			warmup_status_changed_at = CASE
				WHEN mailing_subscriber_domain_state.warmup_status = 'cold' THEN NOW()
				ELSE mailing_subscriber_domain_state.warmup_status_changed_at
			END,
			state = CASE
				WHEN mailing_subscriber_domain_state.state IN ('engaged','suppressed') THEN mailing_subscriber_domain_state.state
				WHEN (mailing_subscriber_domain_state.total_sent + EXCLUDED.total_sent) >= 4
					AND mailing_subscriber_domain_state.total_opens = 0
					AND mailing_subscriber_domain_state.total_clicks = 0 THEN 'cold'
				ELSE mailing_subscriber_domain_state.state
			END,
			state_updated_at = CASE
				WHEN mailing_subscriber_domain_state.state IN ('engaged','suppressed') THEN mailing_subscriber_domain_state.state_updated_at
				WHEN (mailing_subscriber_domain_state.total_sent + EXCLUDED.total_sent) >= 4
					AND mailing_subscriber_domain_state.total_opens = 0
					AND mailing_subscriber_domain_state.total_clicks = 0
					AND mailing_subscriber_domain_state.state != 'cold' THEN NOW()
				ELSE mailing_subscriber_domain_state.state_updated_at
			END,
			updated_at = NOW()`, args
}

// buildInboxSendUpsert folds the batch per email hash.
func buildInboxSendUpsert(rows []sendEffect) (string, []interface{}) {
	type agg struct {
		email, dom string
		n          int64
		at         time.Time
	}
	m := map[string]*agg{}
	for _, r := range rows {
		if r.tables&effInbox == 0 || r.recipientDomain == "" {
			continue
		}
		lower := strings.ToLower(r.email)
		h := fmt.Sprintf("%x", sha256.Sum256([]byte(lower)))
		a := m[h]
		if a == nil {
			a = &agg{email: lower, dom: r.recipientDomain}
			m[h] = a
		}
		a.n++
		if r.sentAt.After(a.at) {
			a.at = r.sentAt
		}
	}
	if len(m) == 0 {
		return "", nil
	}
	hashes := make([]string, 0, len(m))
	for h := range m {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	args := make([]interface{}, 0, len(hashes)*5)
	for _, h := range hashes {
		a := m[h]
		args = append(args, h, a.email, a.dom, a.n, a.at)
	}
	return `
		INSERT INTO mailing_inbox_profiles (id, email_hash, email, domain, total_sends, last_send_at, first_seen_at, updated_at)
		SELECT gen_random_uuid(), v.h, v.email, v.dom, v.n, v.at, v.at, NOW()
		FROM (VALUES ` + valuesList(len(hashes), 5, []string{"text", "text", "text", "bigint", "timestamptz"}) + `) AS v(h, email, dom, n, at)
		ON CONFLICT (email_hash) DO UPDATE SET
			total_sends = COALESCE(mailing_inbox_profiles.total_sends, 0) + EXCLUDED.total_sends,
			last_send_at = GREATEST(COALESCE(mailing_inbox_profiles.last_send_at, EXCLUDED.last_send_at), EXCLUDED.last_send_at),
			updated_at = NOW()`, args
}

// ---------------------------------------------------------------------------
// /health
// ---------------------------------------------------------------------------

var (
	sendEffectsRegMu sync.RWMutex
	sendEffectsReg   *sendEffectsBatcher
)

func registerSendEffectsBatcher(b *sendEffectsBatcher) {
	sendEffectsRegMu.Lock()
	sendEffectsReg = b
	sendEffectsRegMu.Unlock()
}

// SendEffectsStatus is the /health "send_effects" block. pending_sends that
// keeps growing, or blocked_adds climbing, means the write-behind cannot keep
// up and send workers are being held back by it.
type SendEffectsStatus struct {
	Tables        []string `json:"batched_tables"`
	IntervalMs    int64    `json:"interval_ms"`
	PendingSends  int      `json:"pending_sends"`
	RetryBatches  int      `json:"retry_batches"`
	Flushes       uint64   `json:"flushes"`
	FlushesFailed uint64   `json:"flushes_failed"`
	SendsWritten  uint64   `json:"sends_written"`
	Discarded     uint64   `json:"sends_discarded"`
	BlockedAdds   uint64   `json:"blocked_adds"`
}

// CurrentSendEffectsStatus is an in-memory snapshot for this task.
func CurrentSendEffectsStatus() SendEffectsStatus {
	sendEffectsRegMu.RLock()
	b := sendEffectsReg
	sendEffectsRegMu.RUnlock()
	st := SendEffectsStatus{Tables: []string{}}
	if b == nil {
		return st
	}
	for bit, name := range map[uint8]string{effLog: "message_log", effTrack: "tracking_sent", effSDS: "subscriber_domain_state", effInbox: "inbox_profiles"} {
		if b.tables&bit != 0 {
			st.Tables = append(st.Tables, name)
		}
	}
	sort.Strings(st.Tables)
	b.mu.Lock()
	st.PendingSends = b.held
	st.RetryBatches = len(b.retryQ)
	b.mu.Unlock()
	st.IntervalMs = b.interval.Milliseconds()
	st.Flushes = b.okFlushes.Load()
	st.FlushesFailed = b.failedFlushes.Load()
	st.SendsWritten = b.rowsWritten.Load()
	st.Discarded = b.rowsDiscarded.Load()
	st.BlockedAdds = b.blockedAdds.Load()
	return st
}
