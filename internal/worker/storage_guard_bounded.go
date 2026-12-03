package worker

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// =============================================================================
// StorageGuard — bounded counts (2026-12-02, dbopt T4/C4)
// =============================================================================
// Root cause of the two errors logged on EVERY 5-minute run (prod 48 h:
// 452 + 451 lines):
//   - "queue terminal aged query failed: canceling statement due to user
//     request": the exact COUNT(*) over the 5-status IN list plans as a
//     Parallel Index Scan of ALL of idx_mcq_terminal_cleanup (the IN list is
//     the index predicate, so only the age on column 2 is an Index Cond;
//     cost 6.2M) and never finishes inside the shared 25 s context, which
//     then cancels it ("user request" = client-side cancel).
//   - "acct_raw backlog query failed: context deadline exceeded": the next
//     check runs on the SAME 25 s context, already spent by the first; its
//     own COUNT is a Parallel Index Only Scan of ~61M unprocessed entries.
//
// Fix: each check gets its own budget, and both counts stop at threshold+1
// (the alert fires on count > threshold, so threshold+1 is the smallest cap
// that keeps the comparison exact). The queue count is one LIMITed branch per
// status, each a literal so its Index Cond bounds (status, age) on
// idx_mcq_terminal_cleanup; the acct count is an Index Only Scan of
// idx_acct_raw_unprocessed with a LIMIT. A capped result is flagged in the
// snapshot and the alert text says "more than N".
//
// Kill switch: STORAGE_GUARD_BOUNDED_COUNTS_DISABLED=1 restores the legacy
// runOnce (shared 25 s context, exact COUNTs) byte-for-byte.

// storageGuardCheckTimeout is per check (var for tests).
var storageGuardCheckTimeout = 20 * time.Second

func storageGuardBoundedCountsDisabled() bool {
	v := strings.TrimSpace(os.Getenv("STORAGE_GUARD_BOUNDED_COUNTS_DISABLED"))
	return v == "1" || strings.EqualFold(v, "true")
}

// queueTerminalAgedBoundedSQL: cap = queueTerminalAgedWarn+1 in every branch
// and overall. Status literals must stay this fixed list (same set as the
// legacy query and as the purge).
func queueTerminalAgedBoundedSQL() string {
	cap := queueTerminalAgedWarn + 1
	var b strings.Builder
	b.WriteString("SELECT COUNT(*)::bigint FROM (\n")
	for i, st := range []string{"accepted", "cancelled", "failed", "dead_letter", "dead_letter_strict"} {
		if i > 0 {
			b.WriteString("\tUNION ALL\n")
		}
		fmt.Fprintf(&b, "\t(SELECT 1 FROM mailing_campaign_queue WHERE status = '%s' AND COALESCE(updated_at, created_at) < NOW() - INTERVAL '14 days 2 hours' LIMIT %d)\n", st, cap)
	}
	fmt.Fprintf(&b, "\tLIMIT %d\n) s", cap)
	return b.String()
}

func acctRawBacklogBoundedSQL() string {
	return fmt.Sprintf(`SELECT COUNT(*)::bigint FROM (SELECT 1 FROM pmta_acct_raw WHERE processed = FALSE LIMIT %d) s`, acctRawBacklogWarn+1)
}

// boundedCountText renders a capped count as "more than <threshold>".
func boundedCountText(count, threshold int64) string {
	if count > threshold {
		return "more than " + comma(int(threshold))
	}
	return comma(int(count))
}

func (g *StorageGuard) runOnceBounded(ctx context.Context) {
	snap := StorageSnapshot{
		CheckedAt:         time.Now().UTC(),
		ReplicaConfigured: g.replicaConfigured,
	}
	for _, check := range []func(context.Context, *StorageSnapshot){
		g.checkReplicationSlots,
		g.checkQueueHTML,
		g.checkQueueTerminalAgedBounded,
		g.checkAcctRawBacklogBounded,
	} {
		cctx, cancel := context.WithTimeout(ctx, storageGuardCheckTimeout)
		check(cctx, &snap)
		cancel()
	}
	g.mu.Lock()
	g.snapshot = snap
	g.mu.Unlock()
}

func (g *StorageGuard) checkQueueTerminalAgedBounded(ctx context.Context, snap *StorageSnapshot) {
	var count int64
	if err := g.db.QueryRowContext(ctx, queueTerminalAgedBoundedSQL()).Scan(&count); err != nil {
		log.Printf("[StorageGuard] queue terminal aged query failed: %v", err)
		return
	}
	snap.QueueTerminalAged = count
	snap.QueueTerminalAgedCapped = count > queueTerminalAgedWarn
	if count <= queueTerminalAgedWarn {
		return
	}
	msg := fmt.Sprintf(
		"terminal queue rows older than 14d · *%s* rows\nThreshold: %s\nRun: terminal purge",
		boundedCountText(count, queueTerminalAgedWarn), comma(int(queueTerminalAgedWarn)),
	)
	snap.Alerts = append(snap.Alerts, msg)
	g.maybeAlert(ctx, sgInvQueueTerminalAged, msg)
}

func (g *StorageGuard) checkAcctRawBacklogBounded(ctx context.Context, snap *StorageSnapshot) {
	var count int64
	if err := g.db.QueryRowContext(ctx, acctRawBacklogBoundedSQL()).Scan(&count); err != nil {
		if isTableNotExistsError(err) {
			return
		}
		log.Printf("[StorageGuard] acct_raw backlog query failed: %v", err)
		return
	}
	snap.AcctRawUnprocessed = count
	snap.AcctRawUnprocessedCapped = count > acctRawBacklogWarn
	if count <= acctRawBacklogWarn {
		return
	}
	msg := fmt.Sprintf(
		"unprocessed pmta_acct_raw rows · *%s* rows\nThreshold: %s",
		boundedCountText(count, acctRawBacklogWarn), comma(int(acctRawBacklogWarn)),
	)
	snap.Alerts = append(snap.Alerts, msg)
	g.maybeAlert(ctx, sgInvAcctRawBacklog, msg)
}
