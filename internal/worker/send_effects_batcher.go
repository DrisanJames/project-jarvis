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
// BEFORE (per accepted message, each its own autocommit statement):
//
//	1. UPDATE mailing_campaign_queue          (mark sent — the outbox record)
//	2. INSERT mailing_message_log
//	3. INSERT mailing_tracking_events 'sent'
//	4. UPSERT mailing_subscriber_domain_state
//	5. UPSERT mailing_inbox_profiles
//
// AFTER: 1 stays synchronous — it is the send's durability and idempotency
// record. 2–5 are queued here and written once per flush as ONE multi-row
// statement PER TABLE (rows for the same conflict key folded, keys sorted).
//
// FAILURE MODE = TODAY'S. The batch is the same operation done more
// efficiently, so it fails the way the per-message path fails:
//   - Each table is its own autocommit statement; one table failing never
//     holds back the other three.
//   - When a table's batch statement fails, that batch's rows for that table
//     are written immediately with the per-message statements the send worker
//     has always used (writeSendEffectPerMessage), each error logged exactly as
//     before, and the batch is dropped. No retry queue, no poison-row state.
//   - Add never waits. When the buffer is at its cap the caller writes per
//     message inline, as before.
//   - Stop() drains.
//
// last_mailed_at is written as the statement's NOW() (as the per-message
// upsert always has), not as the send time: a row is visible within the
// statement timeout (25 s) of the value it carries, which keeps the SDS
// state cache's delta query (last_mailed_at > snapshot − 2 min,
// api/sds_state_cache.go) complete.
//
// CRASH WINDOW. If the process is killed (OOM, SIGKILL, host loss) the sends
// whose side effects are still in memory — about one flush interval of this
// task's sends — keep their queue row but have no message_log row, no 'sent'
// event, no SDS bump and no inbox-profile count. A graceful stop drains.
//
// Switches (default: all batched):
//
//	SEND_EFFECTS_BATCH_DISABLED=true            everything per message; the
//	                                            flusher goroutine is not started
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

const effAll = effLog | effTrack | effSDS | effInbox

// effTables lists the tables in write order with their /health names.
var effTables = []struct {
	bit  uint8
	name string
}{
	{effLog, "message_log"},
	{effTrack, "tracking_sent"},
	{effSDS, "subscriber_domain_state"},
	{effInbox, "inbox_profiles"},
}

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
	tables           uint8 // which tables the batcher took for this row
}

type effTableCounters struct {
	batchOK, batchFailed, fallbackRows atomic.Uint64
}

type sendEffectsBatcher struct {
	db       *sql.DB
	tables   uint8 // tables this batcher takes; 0 = disabled
	interval time.Duration
	chunk    int
	maxRows  int

	mu      sync.Mutex
	pending []sendEffect
	held    int // rows in pending + the batch being written

	started  atomic.Bool
	launched atomic.Bool
	kick     chan struct{}
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}

	flushes, rowsWritten, blockedAdds atomic.Uint64
	perTable                          [4]effTableCounters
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
// caller writes every other table per message, as before. Never waits: when
// the buffer is at its cap it takes nothing and the caller writes inline.
func (b *sendEffectsBatcher) Add(ctx context.Context, e sendEffect) uint8 {
	// Not started (kill switch, or already stopped and drained) = nobody will
	// flush, so the caller keeps writing per message.
	if b == nil || b.tables == 0 || !b.started.Load() {
		return 0
	}
	e.tables = b.tables
	b.mu.Lock()
	if b.held >= b.maxRows {
		b.mu.Unlock()
		b.blockedAdds.Add(1)
		return 0
	}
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

// Start launches the flusher. With every table switched off (the
// SEND_EFFECTS_BATCH_DISABLED kill switch) nothing starts: Add returns 0 and
// the send worker runs the per-message path unchanged.
func (b *sendEffectsBatcher) Start() {
	registerSendEffectsBatcher(b)
	if b.tables == 0 {
		log.Printf("[SendEffects] write-behind disabled; per-message side-effect writes")
		return
	}
	b.started.Store(true)
	b.launched.Store(true)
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
			for b.flushOnce(context.Background()) {
				b.mu.Lock()
				more := len(b.pending) >= b.chunk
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
	if b == nil || !b.launched.Load() {
		return // never started (kill switch): nothing queued, nothing to drain
	}
	b.stopOnce.Do(func() { close(b.stopCh) })
	select {
	case <-b.doneCh:
	case <-time.After(40 * time.Second):
		log.Printf("[SendEffects] stop timed out waiting for the final drain")
	}
}

func (b *sendEffectsBatcher) drain(budget time.Duration) {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) && b.flushOnce(context.Background()) {
	}
	b.mu.Lock()
	left := b.held
	b.mu.Unlock()
	if left > 0 {
		log.Printf("[SendEffects] SHUTDOWN with %d sends' side effects unwritten (queue rows are intact)", left)
	}
}

// flushOnce writes the next chunk of pending. Each table is its own statement;
// a table whose statement fails has this chunk's rows written per message.
// The chunk is always released. Returns false when there was nothing to do.
func (b *sendEffectsBatcher) flushOnce(ctx context.Context) bool {
	b.mu.Lock()
	n := len(b.pending)
	if n > b.chunk {
		n = b.chunk
	}
	if n == 0 {
		b.mu.Unlock()
		return false
	}
	rows := append([]sendEffect(nil), b.pending[:n]...)
	b.pending = append(b.pending[:0], b.pending[n:]...)
	b.mu.Unlock()

	builders := map[uint8]func([]sendEffect) (string, []interface{}){
		effLog: buildMessageLogInsert, effTrack: buildSentEventInsert,
		effSDS: buildSDSSendUpsert, effInbox: buildInboxSendUpsert,
	}
	for i, t := range effTables {
		q, args := builders[t.bit](rows)
		if q == "" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		_, err := b.db.ExecContext(cctx, q, args...)
		cancel()
		if err == nil {
			b.perTable[i].batchOK.Add(1)
			continue
		}
		b.perTable[i].batchFailed.Add(1)
		log.Printf("[SendEffects] %s batch of %d sends failed, writing them per message: %v", t.name, len(rows), err)
		for _, r := range rows {
			if r.tables&t.bit == 0 {
				continue
			}
			rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
			writeSendEffectPerMessage(rctx, b.db, r, t.bit)
			rcancel()
			b.perTable[i].fallbackRows.Add(1)
		}
	}
	b.flushes.Add(1)
	b.rowsWritten.Add(uint64(len(rows)))
	b.mu.Lock()
	b.held -= len(rows)
	b.mu.Unlock()
	return true
}

// writeSendEffectPerMessage is the per-message side-effect path, statement for
// statement what markSent has always run (and still runs for every table the
// batcher did not take). Errors are handled exactly as before: the tracking
// insert logs, UpsertSDSSend logs, the other two are ignored.
func writeSendEffectPerMessage(ctx context.Context, db *sql.DB, e sendEffect, tables uint8) {
	var partnerDatasetID interface{}
	if e.partnerDatasetID != uuid.Nil {
		partnerDatasetID = e.partnerDatasetID
	}

	if tables&effLog != 0 {
		// Log message for webhook correlation
		if e.stampCols {
			db.ExecContext(ctx, `
				INSERT INTO mailing_message_log (id, message_id, organization_id, campaign_id, subscriber_id, email, esp_type, partner_dataset_id, sent_at)
				SELECT gen_random_uuid(), $1, camp.organization_id, $2, $3, $4, $5, $6::uuid, NOW()
				FROM mailing_campaigns camp WHERE camp.id = $2
			`, e.messageID, e.campaignID, e.subscriberID, e.email, e.espType, partnerDatasetID)
		} else {
			db.ExecContext(ctx, `
				INSERT INTO mailing_message_log (id, message_id, organization_id, campaign_id, subscriber_id, email, esp_type, sent_at)
				SELECT gen_random_uuid(), $1, camp.organization_id, $2, $3, $4, $5, NOW()
				FROM mailing_campaigns camp WHERE camp.id = $2
			`, e.messageID, e.campaignID, e.subscriberID, e.email, e.espType)
		}
	}

	// THIS IS THE CANONICAL `sent` WRITER (METRIC_CONTRACT.md §2.1, REQ-086).
	// One row per message, at submission, for EVERY transport. Nothing else
	// may write event_type='sent' on this path — the SES `Send` notification
	// used to, and gave SES-relayed mail two rows per message; it now records
	// 'ses_accepted' (handlers_ses_events.go).
	//
	// offer_id/creative_id/subject_line_id carry the campaign's deploy-time
	// attribution stamp onto the sent event; NULL for unstamped campaigns.
	// partner_dataset_id mirrors the message-log stamp (REQ-034 parity).
	if tables&effTrack != 0 {
		trackSQL := `
		INSERT INTO mailing_tracking_events (id, organization_id, campaign_id, subscriber_id, event_type, event_at, sending_domain, recipient_domain, metadata, offer_id, creative_id, subject_line_id, partner_dataset_id)
		SELECT gen_random_uuid(), camp.organization_id, $1, $2, 'sent', NOW(), $3, $4, $5::jsonb, camp.offer_id, camp.creative_id, camp.subject_line_id, $6::uuid
		FROM mailing_campaigns camp WHERE camp.id = $1`
		trackArgs := []interface{}{e.campaignID, e.subscriberID, e.sendingDomain, e.recipientDomain, e.meta, partnerDatasetID}
		if !e.stampCols {
			trackSQL = `
		INSERT INTO mailing_tracking_events (id, organization_id, campaign_id, subscriber_id, event_type, event_at, sending_domain, recipient_domain, metadata, offer_id, creative_id, subject_line_id)
		SELECT gen_random_uuid(), camp.organization_id, $1, $2, 'sent', NOW(), $3, $4, $5::jsonb, camp.offer_id, camp.creative_id, camp.subject_line_id
		FROM mailing_campaigns camp WHERE camp.id = $1`
			trackArgs = trackArgs[:5]
		}
		if _, trackErr := db.ExecContext(ctx, trackSQL, trackArgs...); trackErr != nil {
			log.Printf("[send_worker] tracking event INSERT failed for campaign=%s sub=%s: %v", e.campaignID, e.subscriberID, trackErr)
		}
	}

	// Master List Migration P2 — shadow write to subscriber_domain_state.
	if tables&effSDS != 0 {
		mailing.UpsertSDSSend(ctx, db, e.subscriberID, e.sendingDomain)
	}

	// Upsert inbox profile for this recipient
	if tables&effInbox != 0 && e.recipientDomain != "" {
		eHash := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(e.email))))
		db.ExecContext(ctx, `
			INSERT INTO mailing_inbox_profiles (id, email_hash, email, domain, total_sends, last_send_at, first_seen_at, updated_at)
			VALUES (gen_random_uuid(), $1, $2, $3, 1, NOW(), NOW(), NOW())
			ON CONFLICT (email_hash) DO UPDATE SET
				total_sends = COALESCE(mailing_inbox_profiles.total_sends, 0) + 1,
				last_send_at = NOW(), updated_at = NOW()
		`, eHash, strings.ToLower(e.email), e.recipientDomain)
	}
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
// applies mailing.UpsertSDSSend's rules with +n in place of +1. last_mailed_at
// is the statement's NOW(), exactly as the per-message upsert writes it.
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
		SELECT v.sub, v.dom, v.n, NOW(), 'warming', v.at, 'probe', v.at, v.at, v.at
		FROM (VALUES ` + valuesList(len(keys), 4, []string{"uuid", "text", "bigint", "timestamptz"}) + `) AS v(sub, dom, n, at)
		ON CONFLICT (subscriber_id, sending_domain) DO UPDATE SET
			total_sent = mailing_subscriber_domain_state.total_sent + EXCLUDED.total_sent,
			last_mailed_at = NOW(), -- statement time, as UpsertSDSSend: keeps the SDS cache delta complete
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

// SendEffectsTableStatus is one table's write-behind counters.
type SendEffectsTableStatus struct {
	BatchesOK     uint64 `json:"batches_ok"`
	BatchesFailed uint64 `json:"batches_failed"`
	// FallbackWrites = rows written per message because their batch failed.
	FallbackWrites uint64 `json:"fallback_writes"`
}

// SendEffectsStatus is the /health "send_effects" block. blocked_adds counts
// sends that found the buffer at its cap and wrote per message inline (they
// never wait); batches_failed/fallback_writes per table show a table whose
// batch statement is failing and is being written the per-message way.
type SendEffectsStatus struct {
	Tables       []string                          `json:"batched_tables"`
	Running      bool                              `json:"running"`
	IntervalMs   int64                             `json:"interval_ms"`
	PendingSends int                               `json:"pending_sends"`
	Flushes      uint64                            `json:"flushes"`
	SendsWritten uint64                            `json:"sends_written"`
	BlockedAdds  uint64                            `json:"blocked_adds"`
	PerTable     map[string]SendEffectsTableStatus `json:"per_table"`
}

// CurrentSendEffectsStatus is an in-memory snapshot for this task.
func CurrentSendEffectsStatus() SendEffectsStatus {
	sendEffectsRegMu.RLock()
	b := sendEffectsReg
	sendEffectsRegMu.RUnlock()
	st := SendEffectsStatus{Tables: []string{}, PerTable: map[string]SendEffectsTableStatus{}}
	if b == nil {
		return st
	}
	for i, t := range effTables {
		if b.tables&t.bit != 0 {
			st.Tables = append(st.Tables, t.name)
		}
		st.PerTable[t.name] = SendEffectsTableStatus{
			BatchesOK:      b.perTable[i].batchOK.Load(),
			BatchesFailed:  b.perTable[i].batchFailed.Load(),
			FallbackWrites: b.perTable[i].fallbackRows.Load(),
		}
	}
	sort.Strings(st.Tables)
	b.mu.Lock()
	st.PendingSends = b.held
	b.mu.Unlock()
	st.Running = b.started.Load()
	st.IntervalMs = b.interval.Milliseconds()
	st.Flushes = b.flushes.Load()
	st.SendsWritten = b.rowsWritten.Load()
	st.BlockedAdds = b.blockedAdds.Load()
	return st
}
