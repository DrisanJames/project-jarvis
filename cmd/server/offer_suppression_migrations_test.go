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
	if len(offerSuppressionMigrations) != 4 {
		t.Fatalf("want 2 tables + 1 seed + policy table, got %d", len(offerSuppressionMigrations))
	}
	pol := offerSuppressionMigrations[3].sql
	if kind, ident, _ := classifyMigrationStatement(pol); kind != migStmtCreateTable || ident != "mailing_offer_suppression_policy" {
		t.Errorf("skip probe must classify the policy table, got %v %q", kind, ident)
	}
	for _, want := range []string{"DEFAULT 'report' CHECK (mode IN ('report','enforce'))", "PRIMARY KEY (org_id, offer_id)", "max_age_hours > 0"} {
		if !strings.Contains(pol, want) {
			t.Errorf("policy table lacks %q", want)
		}
	}
	for _, m := range offerSuppressionMigrations {
		if strings.Contains(m.sql, ";") {
			t.Errorf("%s: one statement per entry", m.name)
		}
	}
	for i, want := range []string{"mailing_offer_suppression_domains", "mailing_optizmo_match_progress"} {
		if kind, ident, _ := classifyMigrationStatement(offerSuppressionMigrations[i].sql); kind != migStmtCreateTable || ident != want {
			t.Errorf("skip probe must classify CREATE TABLE %s, got %v %q", want, kind, ident)
		}
	}
	seed := offerSuppressionMigrations[2].sql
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
