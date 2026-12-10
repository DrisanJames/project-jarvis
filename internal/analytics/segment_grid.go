// ENGAGEMENT-GRID BUCKET QUERY (read side). One Athena query per
// (event, window) returning the DISTINCT (subscriber_id, brand) pairs with
// that engagement in the window — the exact shape the nightly Fargate job's
// unload_window() UNLOADs (.scratch/analytics_lake/
// refresh_engagement_segments_from_lake.py), consumed in-platform by
// worker.SegmentGridWorker, which buckets the pairs per brand and rebuilds
// the per-sending-domain '<CODE> <N>D (Openers|Clickers)' grid from them.
//
// Why a bucket query and not per-segment BuildSegmentMembers: the grid is
// 27 brands × 8 cells; per-segment queries would rescan the same window
// partitions ~27×. One query per (event, window) — at most 8 per pass —
// keeps Athena spend identical to the Fargate job it replaces (this
// platform got burned on Athena/NAT cost).
//
// Python-parity notes (the sidecar script is the spec):
//   - source IN ('app','ses') — PMTA accounting rows carry no opens/clicks.
//   - dt-pruned AND event_at-pruned, both to [now-window, now] UTC.
//   - subscriber_id <> '' — identity is the subscriber id; email resolution
//     happens against Postgres in the worker (the Python job's DB resolve
//     path), NOT against the lake audience snapshot, because the grid's
//     exclude_never_clickers predicate needs mailing_subscribers columns the
//     snapshot does not carry.
//
// Same contract as the rest of this package: DISABLED BY DEFAULT
// (errDisabled when InitReader was never configured), READ ONLY, and every
// interpolated value is whitelist/format validated before rendering via
// sqlStr.
package analytics

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// gridBucketMaxPairs caps how many (subscriber_id, brand) pairs one bucket
// QUERY may page back through GetQueryResults. The cap is per query, and a
// query is scoped to the grid's apexes (see BuildEngagementGridBucket): an
// over-cap read with more than one apex is split in half and re-read, so the
// cap only fails a pass when ONE apex alone exceeds it — the brand-column
// fan-out regression it exists to catch (the largest single apex measured
// 2026-12-09 is 186,714 pairs, open/60d).
//
// Measured 2026-12-09 (Athena, open/60d, apex-folded): 2,210,674 pairs over
// 40 apexes — 1,719,386 of them on the 27 grid apexes (1,567,580 on the 16 legacy), 491,288 on non-grid
// apexes (wcl-online 144,916 · mdeitz 114,073 · ttinc 94,020 · ufotv 81,801
// · getmecoupons 33,349 · …). The unscoped all-apex read crossed 2M after
// the 11-27 apex fold and failed every full-path '<CODE> 60D Openers' cell.
const gridBucketMaxPairs = 2_000_000

// GridPair is one distinct (subscriber, brand-apex) engagement pair.
type GridPair struct {
	SubscriberID string
	BrandApex    string
}

// buildGridBucketSQL renders the bucket query for one (event, window).
// fromDt/toDt bound the dt partition prune; fromEpochMs is the precise
// timestamp prune within the edge partition (event_epoch_ms is the
// canonical numeric time column the other readers use — format-proof where
// a string compare on event_at is not). All three are computed by
// BuildEngagementGridBucket and re-validated here so the SQL shape is
// unit-testable without an Athena client or a clock.
//
// apexes scopes the read to the grid cells that need it. Empty = every brand
// (the pre-2026-12-09 shape). Each apex is dottedRe-validated and the filter
// is on the SAME brand expression the SELECT emits (the apex fold, or raw
// brand under the fold's kill switch), so a pair is kept iff its emitted
// brand is one of the apexes.
func buildGridBucketSQL(event, fromDt, toDt string, fromEpochMs int64, apexes []string) (string, error) {
	sel, err := buildGridPairsSelect(event, fromDt, toDt, fromEpochMs)
	if err != nil {
		return "", err
	}
	if len(apexes) > 0 {
		lits := make([]string, 0, len(apexes))
		for _, a := range apexes {
			a = strings.ToLower(strings.TrimSpace(a))
			if !dottedRe.MatchString(a) {
				return "", fmt.Errorf("invalid apex %q", a)
			}
			lits = append(lits, sqlStr(a))
		}
		brandExpr := gridApexExpr
		if gridApexBrandDisabled() {
			brandExpr = "brand"
		}
		filter := " AND " + brandExpr + " IN (" + strings.Join(lits, ",") + ")"
		const groupBy = " GROUP BY "
		i := strings.LastIndex(sel, groupBy)
		if i < 0 {
			return "", fmt.Errorf("grid pairs select has no GROUP BY")
		}
		sel = sel[:i] + filter + sel[i:]
	}
	return sel + " LIMIT " + strconv.Itoa(gridBucketMaxPairs+1), nil
}

// buildGridPairsSelect renders the LIMIT-less distinct-pairs SELECT shared by
// the bucket read (which caps it) and the snapshot UNLOAD in
// segment_grid_delta.go (UNLOAD wants the full set — the cap is enforced when
// the diff/read pages results back).
func buildGridPairsSelect(event, fromDt, toDt string, fromEpochMs int64) (string, error) {
	switch event {
	case SegmentEventOpen, SegmentEventClick:
	default:
		return "", fmt.Errorf("invalid event %q: must be %q or %q", event, SegmentEventOpen, SegmentEventClick)
	}
	for _, p := range []struct{ name, v string }{{"from", fromDt}, {"to", toDt}} {
		if !dtRe.MatchString(p.v) {
			return "", fmt.Errorf("invalid %s dt: must be YYYY-MM-DD", p.name)
		}
	}
	if fromDt > toDt {
		return "", fmt.Errorf("invalid range: from %s is after to %s", fromDt, toDt)
	}
	if fromEpochMs <= 0 {
		return "", fmt.Errorf("invalid fromEpochMs %d", fromEpochMs)
	}
	if gridApexBrandDisabled() {
		return "SELECT subscriber_id, brand FROM " + lakeTable +
			" WHERE event_type = " + sqlStr(event) +
			" AND source IN ('app','ses')" +
			" AND dt BETWEEN " + sqlStr(fromDt) + " AND " + sqlStr(toDt) +
			" AND event_epoch_ms >= " + strconv.FormatInt(fromEpochMs, 10) +
			" AND subscriber_id <> ''" +
			" GROUP BY subscriber_id, brand", nil
	}
	// brand is folded to its apex. The app (pixel) rows for subdomain lanes
	// carry the FULL sending host as brand ('pg.aadwd.com', 'gm.aadwd.com',
	// 'aa.discountblog.com'), while SES rows and the grid key on the apex —
	// so every nx / gm. / mk. lane opener was invisible to the grid. Measured
	// 2026-11-26, 30D openers, lake exact-brand → apex-folded vs an
	// independent Postgres count: AAD 544 → 3,058 (PG 2,966), HFC 790 →
	// 3,116 (PG 3,061); estate-wide DB 82,733 → 129,939, QF 41,060 → 88,343.
	// All 27 apexes are two labels, so the last two labels ARE the apex.
	return "SELECT subscriber_id, " + gridApexExpr + " AS brand FROM " + lakeTable +
		" WHERE event_type = " + sqlStr(event) +
		" AND source IN ('app','ses')" +
		" AND dt BETWEEN " + sqlStr(fromDt) + " AND " + sqlStr(toDt) +
		" AND event_epoch_ms >= " + strconv.FormatInt(fromEpochMs, 10) +
		" AND subscriber_id <> ''" +
		" AND " + gridApexExpr + " <> ''" +
		" GROUP BY 1, 2", nil
}

// gridApexExpr folds a lake brand ('pg.aadwd.com', 'aadwd.com') to its apex.
const gridApexExpr = `COALESCE(regexp_extract(lower(brand), '[a-z0-9-]+\.[a-z0-9-]+$'), '')`

// gridApexBrandDisabled is the kill switch for the apex fold
// (DISABLE_SEGMENT_GRID_APEX_BRAND=true restores the exact-brand read).
func gridApexBrandDisabled() bool {
	return os.Getenv("DISABLE_SEGMENT_GRID_APEX_BRAND") == "true"
}

// errGridBucketOverCap marks a bucket query that hit gridBucketMaxPairs.
var errGridBucketOverCap = errors.New("grid bucket over cap")

// BuildEngagementGridBucket returns the distinct (subscriber_id, brand)
// pairs for one engagement event over the trailing window, restricted to
// apexes (empty = every brand). WindowDays is clamped to [1,120] like every
// other window in this package.
//
// Over-cap handling: a read that exceeds gridBucketMaxPairs with more than
// one apex is split into two halves and each half re-read (recursively), so
// a bucket larger than the cap is paged as disjoint apex partitions instead
// of failing. A single apex over the cap still fails — that is the fan-out
// regression the cap guards. The common case (under cap) costs exactly one
// Athena scan, as before.
func (r *Reader) BuildEngagementGridBucket(ctx context.Context, event string, windowDays int, apexes []string) ([]GridPair, error) {
	windowDays = ClampSegmentWindowDays(windowDays)
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -windowDays)
	toDt := now.Format("2006-01-02")
	fromDt := from.Format("2006-01-02")
	run := func(ctx context.Context, sql string) ([][]string, error) {
		_, rows, err := r.runQuery(ctx, sql)
		return rows, err
	}
	return buildGridBucketPartitioned(ctx, run, event, windowDays, fromDt, toDt, from.UnixMilli(), apexes)
}

// buildGridBucketPartitioned is the clock- and client-free core of
// BuildEngagementGridBucket (unit-testable with a fake run).
func buildGridBucketPartitioned(ctx context.Context, run func(context.Context, string) ([][]string, error),
	event string, windowDays int, fromDt, toDt string, fromEpochMs int64, apexes []string) ([]GridPair, error) {
	sql, err := buildGridBucketSQL(event, fromDt, toDt, fromEpochMs, apexes)
	if err != nil {
		return nil, err
	}
	rows, err := run(ctx, sql)
	if err != nil {
		return nil, err
	}
	if len(rows) > gridBucketMaxPairs {
		if len(apexes) > 1 {
			mid := len(apexes) / 2
			left, err := buildGridBucketPartitioned(ctx, run, event, windowDays, fromDt, toDt, fromEpochMs, apexes[:mid])
			if err != nil {
				return nil, err
			}
			right, err := buildGridBucketPartitioned(ctx, run, event, windowDays, fromDt, toDt, fromEpochMs, apexes[mid:])
			if err != nil {
				return nil, err
			}
			return append(left, right...), nil
		}
		return nil, fmt.Errorf("grid bucket %s/%dd %v exceeds %d pairs — refusing to page an unbounded result: %w",
			event, windowDays, apexes, gridBucketMaxPairs, errGridBucketOverCap)
	}
	out := make([]GridPair, 0, len(rows))
	for _, row := range rows {
		if len(row) < 2 || row[0] == "" {
			continue
		}
		out = append(out, GridPair{SubscriberID: row[0], BrandApex: row[1]})
	}
	return out, nil
}

// BuildEngagementGridBucket runs against the global reader. Returns
// errDisabled when the reader is not configured.
func BuildEngagementGridBucket(ctx context.Context, event string, windowDays int, apexes []string) ([]GridPair, error) {
	r := getReader()
	if r == nil {
		return nil, errDisabled
	}
	return r.BuildEngagementGridBucket(ctx, event, windowDays, apexes)
}
