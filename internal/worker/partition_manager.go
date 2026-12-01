package worker

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"
)

// PartitionManager keeps monthly RANGE partitions provisioned AHEAD of now for
// the time-partitioned event tables.
//
// Why this exists (2026-07-31 near-miss): mailing_tracking_events is
// PARTITION BY RANGE (event_at) with NO default partition, and its newest
// partition ended at 2026-08-01. Postgres rejects an insert with no matching
// partition ("no partition of relation found for row"), so at 2026-08-01
// 00:00 UTC every open, click, delivery, bounce, unsub and complaint insert
// would have failed estate-wide. It was caught with ~7h to spare, and only
// because an unrelated investigation happened to list the partitions.
//
// The previous version of this file called create_subscriber_events_partition()
// — a function for a DIFFERENT table — and, more importantly, was NEVER
// STARTED: there were zero callers outside this file. It was dead code
// impersonating a safety net, which is worse than no safety net.
//
// Design notes:
//   - Explicit table list, not "every partitioned parent". The other
//     partitioned tables here (mailing_smart_link_hits,
//     mailing_campaign_plan_recipients_p) carry DEFAULT partitions and cannot
//     suffer this failure; auto-discovery would invent DDL for tables whose
//     conventions have not been verified.
//   - Existence is checked by NAME against the established convention
//     <parent>_YYYY_MM, which every partition already in prod follows.
//   - Runs at boot (synchronously, before workers) AND daily, because a
//     boot-only ensure silently decays on a server that is not redeployed for
//     a few months — the exact way the original gap opened.
type PartitionManager struct {
	db        *sql.DB
	ctx       context.Context
	cancel    context.CancelFunc
	lastRunAt time.Time
	healthy   bool
}

// partitionedEventTables are the RANGE-partitioned parents with no DEFAULT
// partition, where a missing partition is an outage rather than a nuisance.
var partitionedEventTables = []string{
	"mailing_tracking_events",
	"mailing_custom_events",
}

// monthsAhead is how many future months to keep provisioned beyond the
// current one. Three gives 90+ days of runway, so a missed daily tick plus a
// long deploy freeze still cannot reach the edge.
const monthsAhead = 3

// partitionRetryBackoff is the wait before attempt n+1 (× n). A var for tests.
var partitionRetryBackoff = 2 * time.Second

func NewPartitionManager(db *sql.DB) *PartitionManager {
	return &PartitionManager{db: db, healthy: true}
}

func (pm *PartitionManager) Start() {
	pm.ctx, pm.cancel = context.WithCancel(context.Background())
	go func() {
		log.Println("[PartitionManager] Starting partition maintenance worker")
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-pm.ctx.Done():
				log.Println("[PartitionManager] Stopped")
				return
			case <-ticker.C:
				pm.runOnce(pm.ctx)
			}
		}
	}()
}

func (pm *PartitionManager) Stop() {
	if pm.cancel != nil {
		pm.cancel()
	}
}

func (pm *PartitionManager) IsHealthy() bool      { return pm.healthy }
func (pm *PartitionManager) LastRunAt() time.Time { return pm.lastRunAt }

// partitionMonths is the UTC month starts EnsurePartitions keeps provisioned:
// the current month and the next monthsAhead. Anchored on the 1st, so the
// month arithmetic cannot skip a month from a 29th–31st (pinned for every day
// of a leap and a non-leap year by TestPartitionMonths_EveryDayContiguous).
func partitionMonths(now time.Time) []time.Time {
	base := now.UTC()
	first := time.Date(base.Year(), base.Month(), 1, 0, 0, 0, 0, time.UTC)
	out := make([]time.Time, 0, monthsAhead+1)
	for i := 0; i <= monthsAhead; i++ {
		out = append(out, first.AddDate(0, i, 0))
	}
	return out
}

func partitionChildName(table string, start time.Time) string {
	return fmt.Sprintf("%s_%04d_%02d", table, start.Year(), int(start.Month()))
}

// partitionDDL creates the month WITHOUT taking ACCESS EXCLUSIVE on the parent.
//
// Root cause of the missing mailing_tracking_events_2027_02 (2026-12-01):
// `CREATE TABLE … PARTITION OF parent` takes ACCESS EXCLUSIVE on the parent.
// mailing_tracking_events is never idle (inserts every millisecond, analytic
// reads of tens of seconds), so the CREATE queued behind a long reader, held
// every insert behind it in the lock queue, and was cancelled by the 30 s
// connection statement_timeout — on every attempt for that month, while the
// idle mailing_custom_events got its 2027_02 in the same loop. Month
// arithmetic was never the cause.
//
// Now: build the empty child on its own (LIKE parent — columns, defaults,
// CHECKs; no indexes, which ATTACH clones from the parent's partitioned
// indexes exactly as PARTITION OF does), then ATTACH PARTITION, which takes
// only SHARE UPDATE EXCLUSIVE on the parent and does not block inserts or
// reads. lock_timeout keeps any wait short and the attempt is retried.
func partitionDDL(table, child string, start, end time.Time) []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (LIKE %s INCLUDING ALL EXCLUDING INDEXES EXCLUDING STATISTICS)`, child, table),
		fmt.Sprintf(`ALTER TABLE %s ATTACH PARTITION %s FOR VALUES FROM ('%s') TO ('%s')`,
			table, child, start.Format("2006-01-02 15:04:05-07"), end.Format("2006-01-02 15:04:05-07")),
	}
}

// createPartition runs partitionDDL on one dedicated connection under a short
// lock_timeout, retrying. Re-runnable: an unattached child left by a failed
// ATTACH is picked up by CREATE … IF NOT EXISTS and attached next attempt.
func createPartition(ctx context.Context, db *sql.DB, table, child string, start, end time.Time) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		err = func() error {
			conn, cerr := db.Conn(ctx)
			if cerr != nil {
				return cerr
			}
			defer conn.Close()
			if _, e := conn.ExecContext(ctx, `SET lock_timeout = '5s'`); e != nil {
				return e
			}
			defer conn.ExecContext(context.Background(), `RESET lock_timeout`)
			for _, stmt := range partitionDDL(table, child, start, end) {
				if _, e := conn.ExecContext(ctx, stmt); e != nil {
					return e
				}
			}
			return nil
		}()
		if err == nil || ctx.Err() != nil {
			return err
		}
		log.Printf("[PartitionManager] %s: attempt %d failed: %v", child, attempt, err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * partitionRetryBackoff):
		}
	}
	return err
}

// EnsurePartitions provisions the current month plus monthsAhead for every
// table in partitionedEventTables, then re-checks and publishes any month
// still missing (/health event_partitions; boot logs it CRITICAL).
// Idempotent: months that already have a partition are skipped, so a
// steady-state run is a handful of catalog reads and no DDL at all.
//
// Returns the number of partitions actually created and the first error, if
// any. A partial failure does not stop the remaining tables — one table's
// problem must not deny another table its partition.
func EnsurePartitions(ctx context.Context, db *sql.DB) (int, error) {
	created := 0
	var firstErr error
	months := partitionMonths(time.Now())

	for _, table := range partitionedEventTables {
		for _, start := range months {
			end := start.AddDate(0, 1, 0)
			child := partitionChildName(table, start)

			exists, err := partitionExists(ctx, db, table, child)
			if err != nil {
				log.Printf("[PartitionManager] %s: existence check failed: %v", child, err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if exists {
				continue
			}
			// Identifiers come from a compile-time table list and integer date
			// parts, so there is no injectable surface.
			if err := createPartition(ctx, db, table, child, start, end); err != nil {
				log.Printf("[PartitionManager] CRITICAL: could not create %s: %v", child, err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			created++
			log.Printf("[PartitionManager] created %s [%s, %s)", child,
				start.Format("2006-01-02"), end.Format("2006-01-02"))
		}
	}

	missing, gerr := PartitionGaps(ctx, db, months)
	publishPartitionStatus(missing, gerr)
	if gerr == nil && len(missing) > 0 {
		log.Printf("[PartitionManager] CRITICAL: event partitions MISSING within the next %d months: %v — inserts for those months will fail", monthsAhead, missing)
		if firstErr == nil {
			firstErr = fmt.Errorf("missing partitions: %v", missing)
		}
	}
	return created, firstErr
}

// PartitionGaps lists the partitions missing for the given months.
func PartitionGaps(ctx context.Context, db *sql.DB, months []time.Time) ([]string, error) {
	var missing []string
	for _, table := range partitionedEventTables {
		for _, start := range months {
			child := partitionChildName(table, start)
			ok, err := partitionExists(ctx, db, table, child)
			if err != nil {
				return nil, err
			}
			if !ok {
				missing = append(missing, child)
			}
		}
	}
	return missing, nil
}

// PartitionStatus is the /health "event_partitions" block.
type PartitionStatus struct {
	CheckedAt   time.Time `json:"checked_at"`
	MonthsAhead int       `json:"months_ahead"`
	Missing     []string  `json:"missing"`
	CheckError  string    `json:"check_error,omitempty"`
}

var (
	partitionStatusMu sync.RWMutex
	partitionStatus   PartitionStatus
)

func publishPartitionStatus(missing []string, err error) {
	st := PartitionStatus{CheckedAt: time.Now().UTC(), MonthsAhead: monthsAhead, Missing: missing}
	if st.Missing == nil {
		st.Missing = []string{}
	}
	if err != nil {
		st.CheckError = err.Error()
	}
	partitionStatusMu.Lock()
	partitionStatus = st
	partitionStatusMu.Unlock()
}

// CurrentPartitionStatus is the last ensure's gap check (in-memory).
func CurrentPartitionStatus() PartitionStatus {
	partitionStatusMu.RLock()
	defer partitionStatusMu.RUnlock()
	return partitionStatus
}

// partitionExists reports whether child is already attached to parent. The
// lookup is scoped through pg_inherits so an unrelated table that merely
// shares the name cannot mask a genuinely missing partition.
func partitionExists(ctx context.Context, db *sql.DB, parent, child string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
		SELECT count(*)
		  FROM pg_inherits i
		  JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = $1::regclass
		   AND c.relname = $2`, parent, child).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (pm *PartitionManager) runOnce(ctx context.Context) {
	pm.lastRunAt = time.Now()
	created, err := EnsurePartitions(ctx, pm.db)
	if err != nil {
		pm.healthy = false
		log.Printf("[PartitionManager] maintenance completed WITH ERRORS (created %d): %v", created, err)
		return
	}
	pm.healthy = true
	log.Printf("[PartitionManager] maintenance completed (created %d)", created)
}
