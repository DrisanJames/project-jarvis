package worker

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// =============================================================================
// Terminal queue purge — per-status KEYSET shape (2026-12-02, dbopt T4/E1)
// =============================================================================
// Root cause of "[DataCleanup] terminal queue purge batch failed ... statement
// timeout" (measured on prod 2026-12-03, plain EXPLAIN + pg_stat_statements):
//
//  1. The legacy statement lists all five terminal statuses. They are exactly
//     idx_mcq_terminal_cleanup's predicate, so the planner drops the status
//     filter and the Index Cond is ONLY the age bound on the index's SECOND
//     column. PG16 btree cannot start or stop a scan on a non-leading column,
//     so every batch walks the index from its very first entry: 'accepted'
//     (97% of 88M rows) first, then the other statuses. Rows of 'cancelled'
//     etc. are only reachable after the scan has crossed every young
//     'accepted' entry (~60M) — oldest cancelled row was 41 days old on
//     2026-12-03, i.e. the 14-day retention never reached it.
//  2. Each batch restarts at the head of the range, where the rows deleted by
//     the earlier batches of the same cycle still sit as index entries
//     (vacuum has not run; they are younger than the xmin horizon, so they
//     cannot be marked LP_DEAD). Batch k re-visits the heap for the (k-1)
//     batches before it: 177,777 buffers per 9,070-row batch measured vs
//     ~60k for the delete itself. The first batch of a cycle re-walks the
//     previous cycle's 500k deletes. Under IO load that crosses the pool's
//     30 s statement_timeout (cmd/server/main.go:244) — the exact log line.
//
// Fix: one status at a time (status as a SQL literal so the partial-index
// predicate is provable and the Index Cond bounds BOTH ends of the range),
// keyset-ordered on (age, id) starting strictly after the last row this
// worker deleted, a fixed cutoff per run, autocommit per batch, a batch size
// steered by measured batch duration, and one progress line per status.
//
// Kill switch: DATA_CLEANUP_TERMINAL_KEYSET_DISABLED=1 restores the legacy
// statement byte-for-byte (cleanupTerminalQueueItems below the switch).
//
// Double-fire: the cycle runs under acquireCycleLease (one replica). If the
// lease fails open and both replicas run, both DELETEs lock rows in the same
// (age, id) order through the ordered `doomed` CTE, the loser's EvalPlanQual
// recheck finds the row already gone and skips it: no duplicate effect, no
// lock-order inversion. Cursors are per-process memory only; a replica that
// never ran starts at the head of the range.

// terminalPurgeKeysetStatuses is the order statuses are purged in. The small
// statuses go first so the per-cycle cap (terminalPurgeMaxRowsPerCycle) can
// never starve them behind the 'accepted' backlog. Values are interpolated as
// SQL literals: they MUST stay a fixed whitelist of constants.
var terminalPurgeKeysetStatuses = []string{
	"cancelled", "failed", "dead_letter", "dead_letter_strict", "accepted",
}

const (
	// terminalPurgeTargetBatch is the batch duration the keyset purge steers
	// toward: halve the LIMIT when a batch takes longer, double it (up to
	// cleanupBatchSize) when it takes less than half. Well under the pool's
	// 30 s statement_timeout.
	terminalPurgeTargetBatch = 5 * time.Second

	// terminalPurgeCursorTTL: cursors are dropped after this long so a full
	// pass from the head of each status range runs at least daily. Rows that
	// became terminal WITHOUT bumping updated_at can have an age behind the
	// cursor; the daily pass (and every process restart) sweeps them.
	terminalPurgeCursorTTL = 24 * time.Hour

	terminalPurgeRetention = 14 * 24 * time.Hour
)

// terminalPurgeKeysetDisabled is the kill switch for the keyset purge.
func terminalPurgeKeysetDisabled() bool {
	v := strings.TrimSpace(os.Getenv("DATA_CLEANUP_TERMINAL_KEYSET_DISABLED"))
	return v == "1" || strings.EqualFold(v, "true")
}

type terminalPurgeCursor struct {
	age time.Time
	id  string
}

// zero cursor: strictly before every real (age, id).
var terminalPurgeCursorStart = terminalPurgeCursor{
	age: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
	id:  "00000000-0000-0000-0000-000000000000",
}

// terminalPurgeKeysetSQL is the per-status batch. $1 cutoff, $2/$3 cursor
// (exclusive), $4 LIMIT. Returns rows deleted, rows selected, and the last
// selected (age, id) — the next batch's cursor.
func terminalPurgeKeysetSQL(status string) string {
	return fmt.Sprintf(`
		WITH doomed AS (
			SELECT id, COALESCE(updated_at, created_at) AS age
			FROM mailing_campaign_queue
			WHERE status = '%s'
			  AND COALESCE(updated_at, created_at) < $1
			  AND (COALESCE(updated_at, created_at), id) > ($2::timestamptz, $3::uuid)
			ORDER BY COALESCE(updated_at, created_at), id
			LIMIT $4
		), del AS (
			DELETE FROM mailing_campaign_queue q
			USING doomed
			WHERE q.id = doomed.id
			RETURNING 1
		)
		SELECT (SELECT COUNT(*) FROM del)::bigint,
		       (SELECT COUNT(*) FROM doomed)::bigint,
		       (SELECT age FROM doomed ORDER BY age DESC, id DESC LIMIT 1),
		       (SELECT id::text FROM doomed ORDER BY age DESC, id DESC LIMIT 1)
	`, status)
}

// terminalPurgeNextSQL reads the oldest row still waiting after the cursor
// (for the progress line). Index-bounded the same way as the batch.
func terminalPurgeNextSQL(status string) string {
	return fmt.Sprintf(`
		SELECT COALESCE(updated_at, created_at)
		FROM mailing_campaign_queue
		WHERE status = '%s'
		  AND (COALESCE(updated_at, created_at), id) > ($1::timestamptz, $2::uuid)
		ORDER BY COALESCE(updated_at, created_at), id
		LIMIT 1
	`, status)
}

// terminalPurgeNextBatch steers the LIMIT from the measured batch duration.
func terminalPurgeNextBatch(cur int, took time.Duration) int {
	switch {
	case took > terminalPurgeTargetBatch && cur > cleanupBatchFloor:
		cur /= 2
		if cur < cleanupBatchFloor {
			cur = cleanupBatchFloor
		}
	case took < terminalPurgeTargetBatch/2 && cur < cleanupBatchSize:
		cur *= 2
		if cur > cleanupBatchSize {
			cur = cleanupBatchSize
		}
	}
	return cur
}

func (dc *DataCleanupWorker) setTerminalPurgeBatch(n int) {
	if dc.batchByTable == nil {
		dc.batchByTable = map[string]int{}
	}
	dc.batchByTable[terminalPurgeKey] = n
}

// cleanupTerminalQueueItemsKeyset is the keyset purge (see file header).
func (dc *DataCleanupWorker) cleanupTerminalQueueItemsKeyset(ctx context.Context) {
	if dc.purgeGateBusy(ctx) {
		log.Printf("[DataCleanup] terminal queue purge deferred — primary under sustained heavy IO load (>=%d backends in IO wait across %d samples)", terminalPurgeMaxIOWaitBackends, purgeGateSamples)
		return
	}

	runStart := time.Now()
	cutoff := runStart.Add(-terminalPurgeRetention).UTC() // fixed for the whole run
	if dc.purgeCursors == nil || runStart.Sub(dc.purgeCursorsSetAt) > terminalPurgeCursorTTL {
		dc.purgeCursors = map[string]terminalPurgeCursor{}
		dc.purgeCursorsSetAt = runStart
	}

	var total int64
	batchErrs := 0
	for _, status := range terminalPurgeKeysetStatuses {
		if ctx.Err() != nil || total >= terminalPurgeMaxRowsPerCycle {
			log.Printf("[DataCleanup] terminal purge progress: status=%s not reached this cycle (cap %d rows/cycle used)", status, terminalPurgeMaxRowsPerCycle)
			continue
		}
		cur, ok := dc.purgeCursors[status]
		if !ok {
			cur = terminalPurgeCursorStart
		}
		query := terminalPurgeKeysetSQL(status)
		var deleted, batches int64
		caughtUp := false
		for total < terminalPurgeMaxRowsPerCycle {
			if ctx.Err() != nil {
				break
			}
			batch := dc.batchSizeFor(terminalPurgeKey)
			queryCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			t0 := time.Now()
			var nDel, nSel int64
			var lastAge sql.NullTime
			var lastID sql.NullString
			err := dc.db.QueryRowContext(queryCtx, query, cutoff, cur.age, cur.id, batch).
				Scan(&nDel, &nSel, &lastAge, &lastID)
			took := time.Since(t0)
			cancel()
			if err != nil {
				if isTableNotExistsError(err) {
					return
				}
				batchErrs++
				if isBatchTimeoutError(err) && !adaptiveBatchDisabled() && batch > cleanupBatchFloor {
					next := batch / 2
					if next < cleanupBatchFloor {
						next = cleanupBatchFloor
					}
					dc.setTerminalPurgeBatch(next)
					log.Printf("[DataCleanup] batch size %d -> %d after statement timeout on %s", batch, next, terminalPurgeKey)
				}
				if batchErrs >= terminalPurgeMaxBatchRetries {
					log.Printf("[DataCleanup] terminal queue purge giving up this cycle after %d consecutive batch errors (status=%s): %v", batchErrs, status, err)
					dc.logTerminalPurgeProgress(ctx, status, deleted, batches, false, cur, cutoff)
					return
				}
				log.Printf("[DataCleanup] terminal queue purge batch failed (attempt %d/%d, status=%s, retrying): %v", batchErrs, terminalPurgeMaxBatchRetries, status, err)
				time.Sleep(dc.purgeRetryDelay)
				continue
			}
			batchErrs = 0
			batches++
			deleted += nDel
			total += nDel
			if nSel > 0 && lastAge.Valid && lastID.Valid {
				cur = terminalPurgeCursor{age: lastAge.Time, id: lastID.String}
				dc.purgeCursors[status] = cur
			}
			if !adaptiveBatchDisabled() {
				if next := terminalPurgeNextBatch(batch, took); next != batch {
					dc.setTerminalPurgeBatch(next)
					log.Printf("[DataCleanup] batch size %d -> %d on %s (batch took %s, target %s)", batch, next, terminalPurgeKey, took.Round(time.Millisecond), terminalPurgeTargetBatch)
				}
			}
			if nSel < int64(batch) {
				caughtUp = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		dc.logTerminalPurgeProgress(ctx, status, deleted, batches, caughtUp, cur, cutoff)
	}
	if total > 0 {
		log.Printf("[DataCleanup] Purged %d operationally-terminal queue rows older than 14 days (row-age driven, cap %d/cycle) in %s", total, terminalPurgeMaxRowsPerCycle, time.Since(runStart).Round(time.Millisecond))
	}
}

// logTerminalPurgeProgress prints one line per status so the drain rate is
// visible: rows deleted this cycle, batches, and the oldest row still older
// than the cutoff (read with one index-bounded LIMIT 1 after the cursor —
// never a COUNT over the queue).
func (dc *DataCleanupWorker) logTerminalPurgeProgress(ctx context.Context, status string, deleted, batches int64, caughtUp bool, cur terminalPurgeCursor, cutoff time.Time) {
	oldest := "none older than cutoff"
	if !caughtUp {
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		var next sql.NullTime
		err := dc.db.QueryRowContext(qctx, terminalPurgeNextSQL(status), cur.age, cur.id).Scan(&next)
		cancel()
		switch {
		case err == sql.ErrNoRows || (err == nil && !next.Valid):
			oldest = "none"
		case err != nil:
			oldest = "unknown (" + err.Error() + ")"
		case !next.Time.Before(cutoff):
			oldest = "none older than cutoff"
		default:
			oldest = fmt.Sprintf("%s (age %.1fd)", next.Time.UTC().Format(time.RFC3339), time.Since(next.Time).Hours()/24)
		}
	}
	log.Printf("[DataCleanup] terminal purge progress: status=%s deleted=%d batches=%d batch_size=%d caught_up=%v oldest_remaining=%s cutoff=%s",
		status, deleted, batches, dc.batchSizeFor(terminalPurgeKey), caughtUp, oldest, cutoff.Format(time.RFC3339))
}
