package pmta

import (
	"context"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ignite/sparkpost-monitor/internal/pkg/isp"
	"github.com/lib/pq"
)

// =============================================================================
// AcctSummary — atomic, single-runner batches (2026-12-02, dbopt T4/E2)
// =============================================================================
// Measured 2026-12-03: oldest unprocessed pmta_acct_raw row 2026-11-20 13:48Z
// (12.7 days behind), ~60.5M unprocessed (id 421,8xx,xxx..482,3xx,xxx),
// inflow ~4.5M rows/day. The builder is TICK-BOUND, not DB-bound: prod runs
// ACCT_SUMMARY_BATCH_SIZE=1000 with one batch per 15 s tick on each of the 2
// replicas = 2 x 1000/15 s = 11.5M rows/day ceiling, and the measured id
// progress (16,000 ids in ~2 min) sits exactly on it. Any slow period (12-01:
// 6.8M/day logged) or restart (8 in 48 h) leaves inflow above throughput.
//
// The legacy batch is also not atomic and not single-writer:
//   - both replicas SELECT the same "processed = FALSE ORDER BY id LIMIT n"
//     with no lock, so overlapping ticks add the same rows' deltas twice;
//   - every upsert and the 1000 per-row "UPDATE ... SET processed = TRUE"
//     share one 30 s context; when it expires mid-batch (1,039 "upsert error
//     ... context deadline exceeded" lines on 12-01 18:00-24:00 UTC) the
//     upserts that DID commit stay applied while their rows stay unprocessed,
//     so the next tick adds them again; rows whose upsert failed but whose
//     UPDATE succeeded are lost.
//
// New shape, per batch, one transaction:
//   pg_try_advisory_xact_lock (one replica per batch; the other skips) ->
//   SELECT the batch -> resolve campaigns -> upserts in sorted key order ->
//   ONE set-based UPDATE of the batch guarded by processed = FALSE, which must
//   touch exactly the selected rows or the batch rolls back -> COMMIT.
// A failure anywhere rolls back everything: no partial deltas, no lost rows.
// While full batches keep coming, up to ACCT_SUMMARY_MAX_BATCHES_PER_TICK
// (default 4) run per tick within 2/3 of the tick.
//
// Kill switch: ACCT_SUMMARY_ATOMIC_DISABLED=1 restores the legacy batch
// (same SQL text, one batch per tick, both replicas).

const (
	acctSummaryLockKey               = "acct-summary-builder"
	defaultAcctSummaryBatchesPerTick = 4
)

func acctSummaryAtomicDisabled() bool {
	v := strings.TrimSpace(os.Getenv("ACCT_SUMMARY_ATOMIC_DISABLED"))
	return v == "1" || strings.EqualFold(v, "true")
}

func acctSummaryLockID() int64 {
	h := fnv.New64a()
	h.Write([]byte(acctSummaryLockKey))
	return int64(h.Sum64())
}

func acctSummaryBatchesPerTick() int {
	if v := strings.TrimSpace(os.Getenv("ACCT_SUMMARY_MAX_BATCHES_PER_TICK")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultAcctSummaryBatchesPerTick
}

const acctSummarySelectSQL = `
		SELECT id, record_type, recipient, COALESCE(recipient_domain, ''),
		       COALESCE(bounce_cat, ''), COALESCE(job_id, ''),
		       COALESCE(vmta, ''), COALESCE(pool, ''), received_at
		FROM pmta_acct_raw
		WHERE processed = FALSE
		ORDER BY id ASC
		LIMIT $1
	`

const acctSummaryMarkSQL = `
		UPDATE pmta_acct_raw r
		SET processed = TRUE,
		    campaign_id = NULLIF(v.campaign_id, '')::uuid,
		    recipient_isp = v.recipient_isp
		FROM unnest($1::bigint[], $2::text[], $3::text[]) AS v(id, campaign_id, recipient_isp)
		WHERE r.id = v.id
		  AND r.processed = FALSE
	`

// errAcctSummaryLockHeld: the other replica holds this batch's lock.
var errAcctSummaryLockHeld = fmt.Errorf("acct summary lock held by another instance")

// processTickAtomic runs up to acctSummaryBatchesPerTick() atomic batches,
// stopping early on a short batch, an error, the lock being held elsewhere,
// or 2/3 of the tick elapsing.
func (b *AcctSummaryBuilder) processTickAtomic() {
	budget := b.tick * 2 / 3
	start := time.Now()
	maxBatches := acctSummaryBatchesPerTick()
	var total, batches int
	for i := 0; i < maxBatches; i++ {
		n, err := b.processBatchAtomic()
		if err == errAcctSummaryLockHeld {
			break
		}
		if err != nil {
			log.Printf("[AcctSummary] batch rolled back (rows stay unprocessed, nothing added): %v", err)
			break
		}
		total += n
		batches++
		if n < b.batchSize || b.ctx.Err() != nil || time.Since(start) > budget {
			break
		}
	}
	if total > 0 {
		log.Printf("[AcctSummary] Processed %d raw records in %d atomic batches (%s)", total, batches, time.Since(start).Round(time.Millisecond))
	}
}

// processBatchAtomic processes one batch in one transaction. Returns the
// number of raw rows processed.
func (b *AcctSummaryBuilder) processBatchAtomic() (int, error) {
	ctx, cancel := context.WithTimeout(b.ctx, summaryQueryTimeout)
	defer cancel()

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, acctSummaryLockID()).Scan(&locked); err != nil {
		return 0, fmt.Errorf("lock: %w", err)
	}
	if !locked {
		return 0, errAcctSummaryLockHeld
	}

	rows, err := tx.QueryContext(ctx, acctSummarySelectSQL, b.batchSize)
	if err != nil {
		return 0, fmt.Errorf("select: %w", err)
	}
	var batch []rawAcctRow
	for rows.Next() {
		var r rawAcctRow
		if err := rows.Scan(&r.id, &r.recordType, &r.recipient, &r.recipientDomain,
			&r.bounceCat, &r.jobID, &r.vmta, &r.pool, &r.receivedAt); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan: %w", err)
		}
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("rows: %w", err)
	}
	rows.Close()
	if len(batch) == 0 {
		return 0, nil
	}

	deltas := make(map[summaryKey]*summaryDelta)
	ids := make([]int64, 0, len(batch))
	camps := make([]string, 0, len(batch))
	isps := make([]string, 0, len(batch))
	resolved := map[string]string{} // per-batch memo of the message_log fallback
	for _, r := range batch {
		campaignID := b.resolveCampaignMemo(ctx, r.jobID, r.recipient, resolved)
		recipientISP := isp.GroupFromDomain(r.recipientDomain)
		key := summaryKey{date: r.receivedAt.UTC().Format("2006-01-02"), campaignID: campaignID, recipientISP: recipientISP}
		d, ok := deltas[key]
		if !ok {
			d = &summaryDelta{}
			deltas[key] = d
		}
		d.add(r)
		ids = append(ids, r.id)
		camps = append(camps, campaignID)
		isps = append(isps, recipientISP)
	}

	// Sorted key order: two writers can never lock summary rows in opposite
	// orders (the SES ses_delivered upsert locks one row per statement).
	keys := make([]summaryKey, 0, len(deltas))
	for k := range deltas {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].date != keys[j].date {
			return keys[i].date < keys[j].date
		}
		if keys[i].campaignID != keys[j].campaignID {
			return keys[i].campaignID < keys[j].campaignID
		}
		return keys[i].recipientISP < keys[j].recipientISP
	})
	for _, key := range keys {
		d := deltas[key]
		var campIDParam interface{}
		if key.campaignID != "" {
			campIDParam = key.campaignID
		}
		if _, err := tx.ExecContext(ctx, acctSummaryUpsertSQL, key.date, campIDParam, key.recipientISP, d.delivered, d.relayedToSES, d.hardBounce,
			d.softBounce, d.reputationBlocked, d.complained, d.deferred, d.total); err != nil {
			return 0, fmt.Errorf("upsert %s/%s/%s: %w", key.date, key.campaignID, key.recipientISP, err)
		}
	}

	res, err := tx.ExecContext(ctx, acctSummaryMarkSQL, pq.Array(ids), pq.Array(camps), pq.Array(isps))
	if err != nil {
		return 0, fmt.Errorf("mark processed: %w", err)
	}
	if n, _ := res.RowsAffected(); n != int64(len(ids)) {
		// Someone else processed part of this batch (e.g. a legacy-binary
		// replica during a rolling deploy): adding our deltas would double
		// count them. Roll back; the next tick re-reads.
		return 0, fmt.Errorf("mark processed touched %d of %d rows", n, len(ids))
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return len(batch), nil
}

// resolveCampaignMemo is resolveCampaign (same lookup, same "no campaign on
// any lookup failure" semantics, on the pool, never the batch transaction, so a
// slow lookup cannot abort the batch) with a per-batch memo.
func (b *AcctSummaryBuilder) resolveCampaignMemo(ctx context.Context, jobID, recipient string, memo map[string]string) string {
	if _, err := uuid.Parse(jobID); err == nil {
		return jobID
	}
	k := strings.ToLower(strings.TrimSpace(recipient))
	if c, ok := memo[k]; ok {
		return c
	}
	c := b.resolveCampaign(ctx, jobID, recipient)
	memo[k] = c
	return c
}
