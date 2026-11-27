package analytics

import (
	"regexp"
	"strings"
	"testing"
)

func TestBuildGridBucketSQL_Shape(t *testing.T) {
	t.Setenv("DISABLE_SEGMENT_GRID_APEX_BRAND", "true") // kill switch = the pre-fold shape, byte for byte
	sql, err := buildGridBucketSQL(SegmentEventOpen, "2026-07-22", "2026-08-21", 1753164000000)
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
		if _, err := buildGridBucketSQL(c.event, c.from, c.to, c.epochMs); err == nil {
			t.Errorf("%s: expected error, got none", c.name)
		}
	}
}

func TestBuildGridBucketSQL_ClickEvent(t *testing.T) {
	sql, err := buildGridBucketSQL(SegmentEventClick, "2026-08-14", "2026-08-21", 42)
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
	sql, err := buildGridBucketSQL(SegmentEventOpen, "2026-10-27", "2026-11-26", 1793154000000)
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
