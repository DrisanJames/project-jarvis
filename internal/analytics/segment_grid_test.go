package analytics

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
)

func TestBuildGridBucketSQL_Shape(t *testing.T) {
	t.Setenv("DISABLE_SEGMENT_GRID_APEX_BRAND", "true") // kill switch = the pre-fold shape, byte for byte
	sql, err := buildGridBucketSQL(SegmentEventOpen, "2026-07-22", "2026-08-21", 1753164000000, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "SELECT subscriber_id, brand FROM email_events" +
		" WHERE event_type = 'open'" +
		" AND source IN ('app','ses')" +
		" AND dt BETWEEN '2026-07-22' AND '2026-08-21'" +
		" AND event_epoch_ms >= 1753164000000" +
		" AND subscriber_id <> ''" +
		" GROUP BY subscriber_id, brand" +
		" LIMIT 2000001"
	if sql != want {
		t.Fatalf("SQL mismatch:\n got: %s\nwant: %s", sql, want)
	}
}

func TestBuildGridBucketSQL_RejectsBadInput(t *testing.T) {
	cases := []struct {
		name    string
		event   string
		from    string
		to      string
		epochMs int64
	}{
		{"bad event", "delivered", "2026-07-22", "2026-08-21", 1},
		{"injection event", "open' OR '1'='1", "2026-07-22", "2026-08-21", 1},
		{"bad from", SegmentEventClick, "22-07-2026", "2026-08-21", 1},
		{"bad to", SegmentEventClick, "2026-07-22", "not-a-date", 1},
		{"inverted range", SegmentEventClick, "2026-08-22", "2026-08-21", 1},
		{"zero epoch", SegmentEventClick, "2026-07-22", "2026-08-21", 0},
	}
	for _, c := range cases {
		if _, err := buildGridBucketSQL(c.event, c.from, c.to, c.epochMs, nil); err == nil {
			t.Errorf("%s: expected error, got none", c.name)
		}
	}
}

func TestBuildGridBucketSQL_ClickEvent(t *testing.T) {
	sql, err := buildGridBucketSQL(SegmentEventClick, "2026-08-14", "2026-08-21", 42, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(sql, "event_type = 'click'") {
		t.Fatalf("click SQL missing event filter: %s", sql)
	}
}

// The default read folds brand to its apex so subdomain lanes ('pg.aadwd.com',
// 'gm.aadwd.com', 'aa.discountblog.com') land in the apex's grid cell.
func TestBuildGridBucketSQL_FoldsBrandToApex(t *testing.T) {
	sql, err := buildGridBucketSQL(SegmentEventOpen, "2026-10-27", "2026-11-26", 1793154000000, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "SELECT subscriber_id, " + gridApexExpr + " AS brand FROM email_events" +
		" WHERE event_type = 'open'" +
		" AND source IN ('app','ses')" +
		" AND dt BETWEEN '2026-10-27' AND '2026-11-26'" +
		" AND event_epoch_ms >= 1793154000000" +
		" AND subscriber_id <> ''" +
		" AND " + gridApexExpr + " <> ''" +
		" GROUP BY 1, 2" +
		" LIMIT 2000001"
	if sql != want {
		t.Fatalf("SQL mismatch:\n got: %s\nwant: %s", sql, want)
	}
}

// The fold regex itself, applied the way Athena applies regexp_extract.
func TestGridApexExpr_FoldsLaneHosts(t *testing.T) {
	re := regexp.MustCompile(`[a-z0-9-]+\.[a-z0-9-]+$`)
	cases := map[string]string{
		"pg.aadwd.com":        "aadwd.com",
		"gm.aadwd.com":        "aadwd.com",
		"aadwd.com":           "aadwd.com",
		"aa.discountblog.com": "discountblog.com",
		"em.us-finance.com":   "us-finance.com",
		"hfcl.net":            "hfcl.net",
	}
	for in, want := range cases {
		if got := re.FindString(strings.ToLower(in)); got != want {
			t.Errorf("%s -> %q, want %q", in, got, want)
		}
	}
	if !strings.Contains(gridApexExpr, `'[a-z0-9-]+\.[a-z0-9-]+$'`) {
		t.Fatalf("gridApexExpr drifted from the tested regex: %s", gridApexExpr)
	}
}

// The bucket read is scoped to the grid apexes that need it, filtered on the
// SAME brand expression the SELECT emits (2026-12-09: the unscoped open/60d
// read measured 2.21M pairs, 491k on non-grid apexes, and tripped the cap).
func TestBuildGridBucketSQL_ApexScope(t *testing.T) {
	sql, err := buildGridBucketSQL(SegmentEventOpen, "2026-10-10", "2026-12-09", 1, []string{"discountblog.com", "QuizFiesta.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantFilter := " AND " + gridApexExpr + " IN ('discountblog.com','quizfiesta.com') GROUP BY 1, 2 LIMIT 2000001"
	if !strings.HasSuffix(sql, wantFilter) {
		t.Fatalf("apex filter missing/misplaced:\n got: %s\nwant suffix: %s", sql, wantFilter)
	}

	t.Setenv("DISABLE_SEGMENT_GRID_APEX_BRAND", "true")
	sql, err = buildGridBucketSQL(SegmentEventOpen, "2026-10-10", "2026-12-09", 1, []string{"discountblog.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasSuffix(sql, " AND brand IN ('discountblog.com') GROUP BY subscriber_id, brand LIMIT 2000001") {
		t.Fatalf("kill-switch shape must filter raw brand: %s", sql)
	}
}

func TestBuildGridBucketSQL_RejectsBadApex(t *testing.T) {
	if _, err := buildGridBucketSQL(SegmentEventOpen, "2026-10-10", "2026-12-09", 1, []string{"x') OR ('1'='1"}); err == nil {
		t.Fatal("expected error for injection apex")
	}
}

// An over-cap multi-apex read is split into disjoint apex halves and every
// pair comes back exactly once; a single apex over the cap still fails.
func TestBuildGridBucketPartitioned_SplitsOverCap(t *testing.T) {
	// fake lake: 3 apexes; any query naming more than one apex "overflows".
	var queries []string
	run := func(_ context.Context, sql string) ([][]string, error) {
		queries = append(queries, sql)
		var named []string
		for _, a := range []string{"a.com", "b.com", "c.com"} {
			if strings.Contains(sql, "'"+a+"'") {
				named = append(named, a)
			}
		}
		if len(named) > 1 {
			return make([][]string, gridBucketMaxPairs+1), nil
		}
		return [][]string{{"sub-" + named[0], named[0]}}, nil
	}
	got, err := buildGridBucketPartitioned(context.Background(), run, SegmentEventOpen, 60,
		"2026-10-10", "2026-12-09", 1, []string{"a.com", "b.com", "c.com"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	seen := map[string]int{}
	for _, p := range got {
		seen[p.BrandApex]++
	}
	if len(got) != 3 || seen["a.com"] != 1 || seen["b.com"] != 1 || seen["c.com"] != 1 {
		t.Fatalf("want one pair per apex, got %+v (queries=%d)", got, len(queries))
	}

	// single apex over cap: the fan-out regression guard still fires.
	over := func(_ context.Context, _ string) ([][]string, error) {
		return make([][]string, gridBucketMaxPairs+1), nil
	}
	_, err = buildGridBucketPartitioned(context.Background(), over, SegmentEventOpen, 60,
		"2026-10-10", "2026-12-09", 1, []string{"a.com"})
	if !errors.Is(err, errGridBucketOverCap) {
		t.Fatalf("single apex over cap must fail with errGridBucketOverCap, got %v", err)
	}
	// unscoped over cap (kill switch path) also fails, never splits.
	_, err = buildGridBucketPartitioned(context.Background(), over, SegmentEventOpen, 60,
		"2026-10-10", "2026-12-09", 1, nil)
	if !errors.Is(err, errGridBucketOverCap) {
		t.Fatalf("unscoped over cap must fail, got %v", err)
	}
}
