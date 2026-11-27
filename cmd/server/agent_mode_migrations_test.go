package main

import (
	"os"
	"strings"
	"testing"
)

// The lane-mode slice: one statement per entry, a CHECK that refuses anything but shadow|live, every seed shadow,
// a re-boot never resets a flip (ON CONFLICT DO NOTHING), and the slice is wired into runStartupMigrations.
func TestAgentModeMigrations_ShapeSeedAndWiring(t *testing.T) {
	if len(agentModeMigrations) != 9 {
		t.Fatalf("want create + seed + touch_cap + seslane_subject_ab + repush_unpark seeds + un-park policy/seed/day + grid adds lane, got %d", len(agentModeMigrations))
	}
	if g := agentModeMigrations[8].sql; !strings.Contains(g, "'segment_grid_hold_apply_adds', 'shadow'") ||
		!strings.Contains(g, "ON CONFLICT (org_id, lane) DO NOTHING") || strings.Contains(g, "'live'") {
		t.Error("segment_grid_hold_apply_adds must be seeded shadow, never overwriting a flip")
	}
	for i, want := range map[int]string{5: "partner_repush_unpark_policy", 7: "partner_repush_unpark_daily"} {
		if kind, ident, _ := classifyMigrationStatement(agentModeMigrations[i].sql); kind != migStmtCreateTable || ident != want {
			t.Errorf("skip probe must classify CREATE TABLE %s, got %v %q", want, kind, ident)
		}
	}
	if sd := agentModeMigrations[6].sql; !strings.Contains(sd, "1000") || !strings.Contains(sd, "ON CONFLICT (org_id) DO NOTHING") {
		t.Error("un-park bound must seed 1000/day and never overwrite an operator's value")
	}
	if ru := agentModeMigrations[4].sql; !strings.Contains(ru, "'repush_unpark', 'shadow'") ||
		!strings.Contains(ru, "ON CONFLICT (org_id, lane) DO NOTHING") || strings.Contains(ru, "'live'") {
		t.Error("repush_unpark must be seeded shadow, never overwriting a flip")
	}
	if ab := agentModeMigrations[3].sql; !strings.Contains(ab, "'seslane_subject_ab', 'shadow'") ||
		!strings.Contains(ab, "ON CONFLICT (org_id, lane) DO NOTHING") || strings.Contains(ab, "'live'") {
		t.Error("seslane_subject_ab must be seeded shadow, never overwriting a flip")
	}
	create, seed := agentModeMigrations[0].sql, agentModeMigrations[1].sql
	if tc := agentModeMigrations[2].sql; !strings.Contains(tc, "'touch_cap', 'shadow'") ||
		!strings.Contains(tc, "ON CONFLICT (org_id, lane) DO NOTHING") || strings.Contains(tc, "'live'") {
		t.Error("touch_cap must be seeded shadow, never overwriting a flip")
	}
	for _, m := range agentModeMigrations {
		if strings.Contains(m.sql, ";") {
			t.Errorf("%s: one statement per entry", m.name)
		}
	}
	if kind, ident, _ := classifyMigrationStatement(create); kind != migStmtCreateTable || ident != "agent_lane_modes" {
		t.Errorf("skip probe must classify CREATE TABLE agent_lane_modes, got %v %q", kind, ident)
	}
	for _, want := range []string{"org_id      UUID NOT NULL", "DEFAULT 'shadow' CHECK (mode IN ('shadow','live'))", "PRIMARY KEY (org_id, lane)", "updated_by", "reason", "updated_at"} {
		if !strings.Contains(create, want) {
			t.Errorf("create lacks %q", want)
		}
	}
	if !strings.Contains(seed, "ON CONFLICT (org_id, lane) DO NOTHING") {
		t.Error("seed must never overwrite an operator's flip")
	}
	// Only the two warm-up boxes the operator made live on 2026-11-25 are seeded live; every other lane is shadow.
	if strings.Count(seed, "'live'") != 2 || !strings.Contains(seed, "('warmup_colo2',          'live'") || !strings.Contains(seed, "('warmup_colo3',          'live'") {
		t.Error("only warmup_colo2 and warmup_colo3 may be seeded live")
	}
	for _, lane := range []string{"seslane", "warmup_colo2", "warmup_colo3", "gmail_desk", "scheduling_agent",
		"scheduling_supervisor", "nx_cold_pmta", "nx_cold_colo1", "mk_lanes", "kumo_warm", "warmup_pmta_a", "warmup_pmta_b", "warmup_colo1"} {
		if !strings.Contains(seed, "('"+lane+"',") {
			t.Errorf("seed lacks %s", lane)
		}
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "migrations = append(migrations, agentModeMigrations...)") {
		t.Error("agentModeMigrations is not appended in runStartupMigrations")
	}
}
