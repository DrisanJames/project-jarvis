package worker

// Generic read of an agent_lane_modes row from worker code (2026-11-27). New
// file because the existing readers are lane-specific (offer_suppression_gate.go
// keeps its own cache for its off|report|block mapping); this one answers only
// "is lane X live?" for switches that must flip from the database, never from
// env or a deploy (operator 2026-11-27). Missing row, read error or no DB =
// NOT live (the switch is off), cached 30 s per lane.

import (
	"context"
	"strings"
	"sync"
	"time"
)

const laneModeTTL = 30 * time.Second

var laneModeCache struct {
	mu sync.Mutex
	at map[string]time.Time
	on map[string]bool
}

// ResetLaneModeCache drops every cached lane read (tests; a flip that must
// apply before the TTL).
func ResetLaneModeCache() {
	laneModeCache.mu.Lock()
	laneModeCache.at, laneModeCache.on = nil, nil
	laneModeCache.mu.Unlock()
}

// LaneModeLive reports whether agent_lane_modes(org, lane).mode = 'live'.
func LaneModeLive(ctx context.Context, db offerGateRowQuerier, orgID, lane string) bool {
	if orgID == "" {
		orgID = offerGateDefaultOrg
	}
	key := orgID + "/" + lane
	laneModeCache.mu.Lock()
	if t, ok := laneModeCache.at[key]; ok && time.Since(t) < laneModeTTL {
		v := laneModeCache.on[key]
		laneModeCache.mu.Unlock()
		return v
	}
	laneModeCache.mu.Unlock()
	live := false
	if db != nil {
		var mode string
		if err := db.QueryRowContext(ctx, `SELECT mode FROM agent_lane_modes WHERE org_id = $1::uuid AND lane = $2`,
			orgID, lane).Scan(&mode); err == nil {
			live = strings.TrimSpace(mode) == "live"
		}
	}
	laneModeCache.mu.Lock()
	if laneModeCache.at == nil {
		laneModeCache.at, laneModeCache.on = map[string]time.Time{}, map[string]bool{}
	}
	laneModeCache.at[key], laneModeCache.on[key] = time.Now(), live
	laneModeCache.mu.Unlock()
	return live
}
