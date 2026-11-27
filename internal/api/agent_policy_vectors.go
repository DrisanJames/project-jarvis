package api

// Conformance vectors for the two policy validators — api.ValidatePolicyDocument (Go) and agent_policy_validate()
// (plpgsql, cmd/server/agent_policy_migrations.go). Both must accept exactly the Valid cases and reject the others;
// internal/api/agent_policy_registry_test.go runs them through Go and cmd/server/agent_policy_integration_test.go
// through Postgres. Each case mutates the seed `global` document.

// PolicyVector is one accept/reject case against the global scope.
type PolicyVector struct {
	Name   string
	Mutate func(doc map[string]any)
	Valid  bool
}

// PolicyValidationVectors returns the shared cases.
func PolicyValidationVectors() []PolicyVector {
	return []PolicyVector{
		{"seed as is", func(map[string]any) {}, true},
		{"doc key is ignored", func(d map[string]any) { d["_doc"] = map[string]any{"any": []any{1, "x"}} }, true},
		{"touch cap raised inside range", func(d map[string]any) { d["touch_cap_per_person_per_day"] = float64(6) }, true},
		{"max age set", func(d map[string]any) { d["offer_suppression_max_age_hours"] = 36.5 }, true},
		{"precedence reordered", func(d map[string]any) {
			d["conflict_precedence"] = []any{"suppression", "emergency_stop", "cpm_commitment", "touch_cap", "lane_hold", "revenue"}
		}, true},
		{"unknown key", func(d map[string]any) { d["touch_cap_yahoo"] = float64(3) }, false},
		{"int given a fraction", func(d map[string]any) { d["touch_cap_per_person_per_day"] = 5.5 }, false},
		{"int given text", func(d map[string]any) { d["touch_cap_per_person_per_day"] = "5" }, false},
		{"int above max", func(d map[string]any) { d["touch_cap_per_person_per_day"] = float64(21) }, false},
		{"int below min", func(d map[string]any) { d["touch_cap_gmail"] = float64(0) }, false},
		{"number below min", func(d map[string]any) { d["offer_suppression_max_age_hours"] = float64(-1) }, false},
		{"null on a non-nullable key", func(d map[string]any) { d["touch_cap_gmail"] = nil }, false},
		{"list value outside its enum", func(d map[string]any) { d["conflict_precedence"] = []any{"suppression", "whatever"} }, false},
		{"list given a string", func(d map[string]any) { d["conflict_precedence"] = "suppression" }, false},
		{"string given a number", func(d map[string]any) { d["conflict_owner"] = float64(1) }, false},
		{"required key missing", func(d map[string]any) { delete(d, "conflict_owner") }, false},
	}
}
