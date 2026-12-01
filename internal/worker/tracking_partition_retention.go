package worker

import (
	"context"
	"database/sql"
	"log"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tracking_partition_retention.go — tracking-event retention by whole monthly
// partition instead of row DELETE.
//
// The row DELETE (data_cleanup.go cleanupTrackingEvents) filters on created_at,
// which is not the partition key, so every batch visits every monthly
// partition, and each deleted row costs heap + index + WAL writes and leaves
// bloat behind. A month that is entirely past retention can instead leave as
// one object.
//
// DEFAULT OFF. Nothing here drops data, ever:
//
//	TRACKING_RETENTION_MODE=partition
//	    Stop the row DELETE. Each cleanup pass reads the catalog (no table
//	    scan), lists the partitions whose whole range is older than the
//	    retention window, and publishes them (log + /health
//	    "tracking_retention") as ready for the operator.
//	TRACKING_RETENTION_DAYS (default 90)
//	TRACKING_RETENTION_DETACH_PARTITIONS=name1,name2
//	    Operator's explicit list. A named partition is DETACHED (not dropped)
//	    only if it is also on the expired list. A detached partition stays on
//	    disk as an ordinary table — exportable to the lake — but is no longer
//	    read through mailing_tracking_events. Dropping it is a manual step.

const trackingEventsParent = "mailing_tracking_events"

func trackingRetentionPartitionMode() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TRACKING_RETENTION_MODE")), "partition")
}

func trackingRetentionDays() int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("TRACKING_RETENTION_DAYS"))); err == nil && n >= 30 {
		return n
	}
	return 90
}

// TrackingPartition is one monthly partition as the catalog describes it.
type TrackingPartition struct {
	Name      string    `json:"name"`
	UpperEnd  time.Time `json:"range_end"`
	SizeBytes int64     `json:"size_bytes"`
	Expired   bool      `json:"past_retention"`
}

// TrackingRetentionStatus is the /health "tracking_retention" block.
type TrackingRetentionStatus struct {
	Mode          string              `json:"mode"` // "rows" | "partition"
	RetentionDays int                 `json:"retention_days"`
	CheckedAt     *time.Time          `json:"checked_at,omitempty"`
	Expired       []TrackingPartition `json:"partitions_past_retention"`
	ExpiredBytes  int64               `json:"past_retention_bytes"`
	Detached      []string            `json:"detached_this_process"`
	LastError     string              `json:"last_error,omitempty"`
}

var (
	trackingRetentionMu     sync.RWMutex
	trackingRetentionStatus = TrackingRetentionStatus{Expired: []TrackingPartition{}, Detached: []string{}}
)

// CurrentTrackingRetentionStatus is an in-memory snapshot (no DB).
func CurrentTrackingRetentionStatus() TrackingRetentionStatus {
	trackingRetentionMu.RLock()
	defer trackingRetentionMu.RUnlock()
	st := trackingRetentionStatus
	st.Mode = "rows"
	if trackingRetentionPartitionMode() {
		st.Mode = "partition"
	}
	st.RetentionDays = trackingRetentionDays()
	return st
}

var (
	rePartitionUpper = regexp.MustCompile(`TO \('(\d{4}-\d{2}-\d{2})`)
	rePartitionName  = regexp.MustCompile(`^mailing_tracking_events_[a-z0-9_]+$`)
)

// listTrackingPartitions reads the partition list and bounds from the catalog.
func listTrackingPartitions(ctx context.Context, db *sql.DB, now time.Time, retentionDays int) ([]TrackingPartition, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT c.relname, pg_get_expr(c.relpartbound, c.oid), pg_total_relation_size(c.oid)
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = $1`, trackingEventsParent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cutoff := now.UTC().AddDate(0, 0, -retentionDays)
	var out []TrackingPartition
	for rows.Next() {
		var name, bound string
		var size int64
		if err := rows.Scan(&name, &bound, &size); err != nil {
			return nil, err
		}
		m := rePartitionUpper.FindStringSubmatch(bound)
		if m == nil {
			continue // DEFAULT partition or an unreadable bound: never a candidate
		}
		end, perr := time.Parse("2006-01-02", m[1])
		if perr != nil {
			continue
		}
		// The range end is exclusive: every row is strictly older than it.
		out = append(out, TrackingPartition{Name: name, UpperEnd: end, SizeBytes: size, Expired: !end.After(cutoff)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpperEnd.Before(out[j].UpperEnd) })
	return out, nil
}

// trackingPartitionRetention is the partition-mode cleanup pass.
func (dc *DataCleanupWorker) trackingPartitionRetention(ctx context.Context) {
	now := time.Now()
	days := trackingRetentionDays()
	st := TrackingRetentionStatus{Expired: []TrackingPartition{}, CheckedAt: &now}

	parts, err := listTrackingPartitions(ctx, dc.db, now, days)
	if err != nil {
		log.Printf("[DataCleanup] tracking retention (partition mode): catalog read failed: %v", err)
		st.LastError = err.Error()
	}
	expired := map[string]bool{}
	for _, p := range parts {
		if p.Expired {
			st.Expired = append(st.Expired, p)
			st.ExpiredBytes += p.SizeBytes
			expired[p.Name] = true
		}
	}
	if len(st.Expired) > 0 {
		names := make([]string, 0, len(st.Expired))
		for _, p := range st.Expired {
			names = append(names, p.Name)
		}
		log.Printf("[DataCleanup] tracking retention (partition mode): %d partition(s) wholly older than %d days, %.1f GB — NOT removed, awaiting operator: %s",
			len(names), days, float64(st.ExpiredBytes)/(1<<30), strings.Join(names, ", "))
	}

	var detached []string
	for _, name := range strings.Split(os.Getenv("TRACKING_RETENTION_DETACH_PARTITIONS"), ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !rePartitionName.MatchString(name) || !expired[name] {
			log.Printf("[DataCleanup] tracking retention: %q is named for detach but is not an attached partition wholly past %d days — skipped", name, days)
			continue
		}
		if err := dc.detachTrackingPartition(ctx, name); err != nil {
			log.Printf("[DataCleanup] tracking retention: detach %s failed (nothing changed): %v", name, err)
			st.LastError = err.Error()
			continue
		}
		log.Printf("[DataCleanup] tracking retention: DETACHED %s — it remains on disk as a standalone table; export, then drop by hand", name)
		detached = append(detached, name)
	}

	trackingRetentionMu.Lock()
	st.Detached = append(append([]string{}, trackingRetentionStatus.Detached...), detached...)
	trackingRetentionStatus = st
	trackingRetentionMu.Unlock()
}

// detachTrackingPartition detaches one partition on a dedicated connection with
// a short lock wait, so a busy table makes it give up rather than queue behind
// (and block) the send path. name is validated by the caller against both a
// strict pattern and the catalog.
func (dc *DataCleanupWorker) detachTrackingPartition(ctx context.Context, name string) error {
	conn, err := dc.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '5s'`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `RESET lock_timeout`)
	_, err = conn.ExecContext(ctx, `ALTER TABLE `+trackingEventsParent+` DETACH PARTITION `+name+` CONCURRENTLY`)
	return err
}
