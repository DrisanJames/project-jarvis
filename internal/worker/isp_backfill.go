package worker

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/ignite/sparkpost-monitor/internal/pkg/isp"
)

// =============================================================================
// ISP BACKFILL WORKER — Populates mailing_subscribers.isp for the entire table
// =============================================================================
// The PMTA campaign planner's cold-fallback selector stripes per-ISP when
// filling quotas for a new brand. It relies on mailing_subscribers.isp being
// accurate — previously this column was only populated lazily (async, after
// a subscriber was selected for the first time), which left the cold pool
// largely unclassified on the fast path.
//
// This worker eagerly classifies every subscriber whose isp column is empty
// or NULL, using the canonical isp.SQLCaseFromEmail expression so the SQL
// classifier cannot drift from the Go GroupFromDomain classifier. It runs
// once on startup, then hourly so that newly imported subscribers are
// classified within one cycle.
//
// Design notes:
//   - Batch size 50 000 keeps each UPDATE's lock footprint small. On a
//     10 M row table, the initial full backfill completes in ~200 batches.
//   - SKIP LOCKED is not available on UPDATE; instead we use a CTE that
//     selects a bounded set of IDs first, so concurrent writers on other
//     subscribers are not blocked by the backfill.
//   - Idempotent by construction: WHERE isp IS NULL OR isp = '' means a
//     second pass over already-classified rows is a 0-row update.
//   - The backfill is SAFE to run while the planner is selecting audiences.
//     UPDATE sets isp atomically; a concurrent SELECT on the same row will
//     see either the old empty value or the new classification, never a
//     torn read.

const (
	// ispBackfillBatchSize caps each UPDATE's row count. Keeps the lock
	// footprint small enough that concurrent writes to mailing_subscribers
	// (new imports, engagement-score updates) are not blocked for long.
	// Initial value 50k hit the platform-wide Postgres statement_timeout
	// (30s) on first run against a ~M-row unclassified backlog; 10k fits
	// comfortably even when the WHERE isp IS NULL predicate forces a
	// partial-index scan on cold rows.
	ispBackfillBatchSize = 10000

	// ispBackfillInterval is how often the worker re-scans for unclassified
	// rows. Hourly is enough to absorb list imports within one cycle; more
	// frequent would add noise to the query log with no functional benefit.
	ispBackfillInterval = 1 * time.Hour

	// ispBackfillBatchTimeout bounds a single batch UPDATE at the Go layer.
	// The per-statement Postgres timeout is also raised inside runBatch
	// (see SET statement_timeout below) so this context timeout is the
	// outer safety net — if the DB somehow hangs past 5 minutes, the Go
	// context forces the connection closed.
	ispBackfillBatchTimeout = 5 * time.Minute

	// ispBackfillStatementTimeout overrides the platform-wide Postgres
	// statement_timeout (typically 30s for analytics queries) for the
	// scope of the UPDATE only. Set per-connection so no other query is
	// affected. 4 minutes leaves comfortable headroom against the 10k
	// batch typical runtime of a few seconds.
	ispBackfillStatementTimeout = "4min"
)

// ISPBackfillWorker eagerly classifies mailing_subscribers.isp for rows
// that have an empty or NULL isp column, using the canonical SQL CASE
// expression generated from the Go classifier.
type ISPBackfillWorker struct {
	db       *sql.DB
	interval time.Duration
}

// NewISPBackfillWorker constructs the worker with production defaults.
func NewISPBackfillWorker(db *sql.DB) *ISPBackfillWorker {
	return &ISPBackfillWorker{
		db:       db,
		interval: ispBackfillInterval,
	}
}

// Start runs the backfill once immediately, then on a fixed interval until
// ctx is cancelled. Designed to be invoked as a background goroutine from
// server startup.
func (w *ISPBackfillWorker) Start(ctx context.Context) {
	log.Printf("[ISPBackfill] starting (interval=%s, batch=%d)", w.interval, ispBackfillBatchSize)
	if err := w.RunOnce(ctx); err != nil {
		log.Printf("[ISPBackfill] initial pass error: %v", err)
	}
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("[ISPBackfill] context cancelled, stopping")
			return
		case <-ticker.C:
			if err := w.RunOnce(ctx); err != nil {
				log.Printf("[ISPBackfill] pass error: %v", err)
			}
		}
	}
}

// RunOnce executes a complete backfill pass: repeatedly applies one batch
// UPDATE until no more rows are affected, then returns. Exposed for tests
// and for manual invocation during admin/ops work.
//
// Returns the total number of rows updated in this pass.
func (w *ISPBackfillWorker) RunOnce(ctx context.Context) error {
	totalUpdated := 0
	passStart := time.Now()
	batches := 0
	useIndex := w.missingISPIndexReady(ctx)
	for {
		if ctx.Err() != nil {
			log.Printf("[ISPBackfill] pass cancelled after %d batches / %d rows", batches, totalUpdated)
			return ctx.Err()
		}
		n, err := w.runBatch(ctx, useIndex)
		if err != nil {
			return fmt.Errorf("isp backfill batch %d: %w", batches, err)
		}
		batches++
		if n == 0 {
			break
		}
		totalUpdated += n
	}
	if totalUpdated > 0 {
		log.Printf("[ISPBackfill] pass complete: %d rows classified in %d batches (%s)",
			totalUpdated, batches, time.Since(passStart))
	}
	return nil
}

// ispMissingIndexName is the partial index over unclassified rows
// (concurrentIndexSpecs in cmd/server/main.go):
//
//	CREATE INDEX ... ON mailing_subscribers (id) WHERE isp IS NULL OR isp = ''
//
// Why: the batch below ends every pass with a statement that finds fewer than
// a full batch — and to prove that, it had to read the whole table. One full
// sequential scan of mailing_subscribers (26M rows) per hour per task at best
// (pg_stat_statements 2026-12-01: 1,644 calls, 114.6 s mean, 1.13 billion
// blocks read). The index holds only the unclassified rows, so the same
// statement reads a handful of pages when there is nothing to do.
const ispMissingIndexName = "idx_subscribers_isp_missing"

// missingISPIndexReady reports whether the partial index exists and is valid.
// The index is built by the calm-window CONCURRENTLY builder, possibly days
// after this binary ships, so the indexed query shape is used only once the
// index is really there. Any error = not ready (legacy shape).
// Kill switch: ISP_BACKFILL_USE_PARTIAL_INDEX=false.
func (w *ISPBackfillWorker) missingISPIndexReady(ctx context.Context) bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ISP_BACKFILL_USE_PARTIAL_INDEX")), "false") {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ready bool
	err := w.db.QueryRowContext(cctx, `
		SELECT COALESCE((
			SELECT i.indisvalid AND i.indisready
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = $1
			LIMIT 1), false)`, ispMissingIndexName).Scan(&ready)
	return err == nil && ready
}

// ispBackfillBatchSQL returns the batch statement. With the partial index
// ready the candidate CTE is ordered by id — the index's own order — which
// makes the index the only cheap way to produce the first rows, so the planner
// reads it instead of scanning the heap. Without the index that ORDER BY would
// force a full scan plus sort on every batch, hence the two shapes.
func ispBackfillBatchSQL(caseExpr string, useIndex bool) string {
	order := ""
	if useIndex {
		order = "ORDER BY id\n\t\t\t"
	}
	return fmt.Sprintf(`
		WITH batch AS (
			SELECT id FROM mailing_subscribers
			WHERE isp IS NULL OR isp = ''
			%sLIMIT %d
			FOR UPDATE SKIP LOCKED
		)
		UPDATE mailing_subscribers s
		SET isp = %s,
		    updated_at = NOW()
		FROM batch
		WHERE s.id = batch.id
		  AND (s.isp IS NULL OR s.isp = '')
	`, order, ispBackfillBatchSize, caseExpr)
}

// runBatch classifies up to ispBackfillBatchSize subscribers whose isp
// column is empty or NULL. Returns the number of rows affected so the
// caller knows whether another batch is needed.
//
// The UPDATE uses a CTE that selects a bounded set of IDs first, then
// updates only those rows. This keeps the row lock count bounded and lets
// concurrent writes to other mailing_subscribers rows proceed without
// waiting on the backfill.
func (w *ISPBackfillWorker) runBatch(parentCtx context.Context, useIndex bool) (int, error) {
	ctx, cancel := context.WithTimeout(parentCtx, ispBackfillBatchTimeout)
	defer cancel()

	// isp.SQLCaseFromEmail("email") emits the canonical CASE expression
	// keyed on the mailing_subscribers.email column. It is trusted SQL
	// generated from the Go classifier — never user input.
	caseExpr := isp.SQLCaseFromEmail("email")

	query := ispBackfillBatchSQL(caseExpr, useIndex)

	// Pin a dedicated connection so the statement_timeout override lives
	// only for this UPDATE. The platform-wide default (typically 30s for
	// analytics queries) is too tight for the cold-start case where the
	// CTE has to scan many rows to find batchsize candidates.
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET statement_timeout = '%s'", ispBackfillStatementTimeout)); err != nil {
		return 0, fmt.Errorf("set statement_timeout: %w", err)
	}

	res, err := conn.ExecContext(ctx, query)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}
