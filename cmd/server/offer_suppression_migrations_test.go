package main

import (
	"os"
	"strings"
	"testing"
)

// One statement per entry, both tables classified by the skip probe, the mode
// seed shadow + never overwriting a flip, and the slice wired AFTER the lane-mode
// table it seeds into.
func TestOfferSuppressionMigrations_ShapeAndWiring(t *testing.T) {
	if len(offerSuppressionSendPathDDL) != 3 || len(offerSuppressionMigrations) != 1 {
		t.Fatalf("want 3 send-path tables + 1 seed, got %d + %d", len(offerSuppressionSendPathDDL), len(offerSuppressionMigrations))
	}
	// Review 2026-11-27: the tables are in criticalSendPathDDL (before any worker).
	crit := map[string]string{}
	for _, m := range criticalSendPathDDL {
		crit[m.name] = m.sql
	}
	for i, want := range []string{"mailing_offer_suppression_domains", "mailing_optizmo_match_progress", "mailing_offer_suppression_policy"} {
		m := offerSuppressionSendPathDDL[i]
		if crit[m.name] != m.sql {
			t.Errorf("%s must be in criticalSendPathDDL", m.name)
		}
		if kind, ident, _ := classifyMigrationStatement(m.sql); kind != migStmtCreateTable || ident != want {
			t.Errorf("skip probe must classify CREATE TABLE %s, got %v %q", want, kind, ident)
		}
		if strings.Contains(m.sql, ";") {
			t.Errorf("%s: one statement per entry", m.name)
		}
	}
	pol := offerSuppressionSendPathDDL[2].sql
	for _, want := range []string{"DEFAULT 'report' CHECK (mode IN ('report','enforce'))", "PRIMARY KEY (org_id, offer_id)", "max_age_hours > 0"} {
		if !strings.Contains(pol, want) {
			t.Errorf("policy table lacks %q", want)
		}
	}
	prog := offerSuppressionSendPathDDL[1].sql
	for _, want := range []string{"snapshot_id", "files_expected", "files_read", "shards_total", "state IN ('running','complete')", "completed_at", "completed_snapshot_id"} {
		if !strings.Contains(prog, want) {
			t.Errorf("progress table lacks %q", want)
		}
	}
	seed := offerSuppressionMigrations[0].sql
	if !strings.Contains(seed, "'offer_suppression_gate', 'shadow'") || !strings.Contains(seed, "ON CONFLICT (org_id, lane) DO NOTHING") {
		t.Error("gate row must seed shadow (report) and never overwrite a flip")
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	a := strings.Index(string(src), "migrations = append(migrations, agentModeMigrations...)")
	b := strings.Index(string(src), "migrations = append(migrations, offerSuppressionMigrations...)")
	if a < 0 || b < 0 || b < a {
		t.Errorf("offerSuppressionMigrations must be appended after agentModeMigrations (a=%d b=%d)", a, b)
	}
}
