package engine

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ignite/sparkpost-monitor/internal/pkg/distlock"
	"github.com/redis/go-redis/v9"
)

// global_suppression_filesync.go decides WHETHER the 5-minute tick rebuilds
// global_suppression.txt.
//
// Before: every task, every 5 minutes, unconditionally ran
//
//	SELECT email FROM mailing_global_suppressions WHERE organization_id=$1 ORDER BY email
//
// (2.3M rows; pg_stat_statements: 83k calls, 11.7 s mean, 1.1 billion blocks
// read) and copied the result to the PMTA host — whether or not a single row
// had changed, and once per ECS task.
//
// Now a tick rebuilds only when ALL hold:
//
//  1. this task holds the Redis lease (one task per fleet; with no Redis
//     wired, or Redis erroring, every task is its own leader — today's
//     behaviour, never "nobody builds");
//  2. the table's change marker differs from the marker of the last build
//     (kept in Redis so a freshly booted task does not rebuild a file its
//     predecessor already pushed; expires after the max age, which forces a
//     periodic full rebuild as a safety net);
//  3. the optional minimum interval since this task's last build has passed.
//
// The change marker is catalog-only: the table's cumulative insert/update/
// delete counters from pg_stat_user_tables. No table or index pages are read.
// Any failure to read it means "changed" (rebuild).
//
// Switches:
//
//	GLOBAL_SUPPRESSION_FILE_SYNC=true            turn the file path on at all (default OFF)
//	GLOBAL_SUPPRESSION_FILE_LEGACY=true          old behaviour, byte-for-byte query
//	GLOBAL_SUPPRESSION_FILE_MAX_AGE_MIN (360)    forced rebuild at least this often
//	GLOBAL_SUPPRESSION_FILE_MIN_INTERVAL_SEC (0) floor between rebuilds; 0 = every changed tick

const (
	globalFileLeaseKey = "global-suppression-file"
	globalFileBuiltKey = "global-suppression-file:built"
	globalFileLeaseTTL = 12 * time.Minute // > 2 ticks: a dead leader is replaced within ~12 min
)

// globalFileSyncEnabled gates the whole global-file path (5-minute rebuild,
// copy to PMTA, per-suppression append). Default OFF since 2026-12-01: the
// copy to PMTA A (/etc/pmta/suppressions/global_suppression.txt) exited 1 on
// every attempt because that directory does not exist on the host, and the
// PMTA config references no suppression file — so the 2.3M-row rebuild every
// 5 minutes fed nothing. Send-time suppression is the in-memory hub
// (worker/send_worker.go IsSuppressedForBrand). GLOBAL_SUPPRESSION_FILE_SYNC=true
// (or the legacy switch) restores it.
func globalFileSyncEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("GLOBAL_SUPPRESSION_FILE_SYNC")), "true") || globalFileSyncLegacy()
}

func globalFileSyncLegacy() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("GLOBAL_SUPPRESSION_FILE_LEGACY")), "true")
}

func globalFileEnvInt(name string, def, min, max int) int {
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

// SetFileSyncRedis wires the Redis client used for the one-task lease and the
// shared "last built" marker. Optional; call before StartFileSync.
func (h *GlobalSuppressionHub) SetFileSyncRedis(rc *redis.Client) {
	h.fileRedis = rc
	if rc != nil {
		h.fileLease = distlock.NewRedisLock(rc, globalFileLeaseKey, globalFileLeaseTTL)
	}
}

// globalFileChangeMarker returns a string that changes whenever a row of
// mailing_global_suppressions is inserted, updated or deleted. "" = unknown.
func (h *GlobalSuppressionHub) globalFileChangeMarker(ctx context.Context) string {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ins, upd, del int64
	err := h.db.QueryRowContext(cctx, `
		SELECT COALESCE(n_tup_ins,0), COALESCE(n_tup_upd,0), COALESCE(n_tup_del,0)
		FROM pg_stat_user_tables
		WHERE schemaname = 'public' AND relname = 'mailing_global_suppressions'`).Scan(&ins, &upd, &del)
	if err != nil {
		log.Printf("[global-suppression] change marker unavailable, rebuilding: %v", err)
		return ""
	}
	return fmt.Sprintf("%s:%d:%d:%d", h.orgID, ins, upd, del)
}

// shouldRebuildGlobalFile returns the marker read before the decision and
// whether this tick should rebuild.
func (h *GlobalSuppressionHub) shouldRebuildGlobalFile(ctx context.Context, now time.Time) (string, bool) {
	// 1. One task only.
	if h.fileLease != nil {
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		leader, err := h.fileLease.Acquire(lctx)
		if err == nil && !leader {
			leader, err = h.fileLease.Refresh(lctx)
		}
		cancel()
		if err != nil {
			log.Printf("[global-suppression] file lease check failed, building anyway: %v", err)
		} else if !leader {
			h.noteGlobalFileSkip("another task holds the file lease")
			return "", false
		}
	}

	// 2. Only when the table changed since the last build.
	marker := h.globalFileChangeMarker(ctx)
	if marker != "" {
		built := h.fileBuilt
		maxAge := time.Duration(globalFileEnvInt("GLOBAL_SUPPRESSION_FILE_MAX_AGE_MIN", 360, 5, 7*24*60)) * time.Minute
		if h.fileRedis != nil {
			gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			v, err := h.fileRedis.Get(gctx, globalFileBuiltKey).Result()
			cancel()
			if err == nil {
				built = v // expires after maxAge → forced rebuild
			} else {
				built = "" // missing/expired/unreadable → rebuild
			}
		} else if !h.fileBuiltAt.IsZero() && now.Sub(h.fileBuiltAt) >= maxAge {
			built = ""
		}
		if built == marker {
			h.noteGlobalFileSkip("table unchanged since last build")
			return marker, false
		}
	}

	// 3. Optional floor between rebuilds.
	if minGap := time.Duration(globalFileEnvInt("GLOBAL_SUPPRESSION_FILE_MIN_INTERVAL_SEC", 0, 0, 24*3600)) * time.Second; minGap > 0 &&
		!h.fileBuiltAt.IsZero() && now.Sub(h.fileBuiltAt) < minGap {
		h.noteGlobalFileSkip("minimum interval not reached")
		return marker, false
	}
	return marker, true
}

func (h *GlobalSuppressionHub) recordGlobalFileBuilt(ctx context.Context, marker string, now time.Time) {
	h.fileBuilt = marker
	h.fileBuiltAt = now
	h.fileSkipCount = 0
	if h.fileRedis != nil && marker != "" {
		maxAge := time.Duration(globalFileEnvInt("GLOBAL_SUPPRESSION_FILE_MAX_AGE_MIN", 360, 5, 7*24*60)) * time.Minute
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if err := h.fileRedis.Set(sctx, globalFileBuiltKey, marker, maxAge).Err(); err != nil {
			log.Printf("[global-suppression] could not record built marker: %v", err)
		}
		cancel()
	}
}

// noteGlobalFileSkip logs the first skip and then one line per hour, so an
// operator can tell "idle because nothing changed" from "wedged".
func (h *GlobalSuppressionHub) noteGlobalFileSkip(reason string) {
	if h.fileSkipCount%12 == 0 {
		log.Printf("[global-suppression] file rebuild skipped (%s); %d skips since last build", reason, h.fileSkipCount)
	}
	h.fileSkipCount++
}
