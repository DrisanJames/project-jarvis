package api

// Agent policy — the KEY REGISTRY and the validator (review D5, operator 2026-11-27: "ensure everything built is
// software that can be adjusted from ui or database versus deployments").
//
// A policy is ONE JSON document per scope (an agent/lane — `pipeline` — or `global`), stored as immutable revisions
// (agent_policy.go, cmd/server/agent_policy_migrations.go). This file is the single definition of what a document may
// contain: every key's type, range, default, description and which code reads it. It feeds three consumers:
//
//  1. the server-side validator below (POST /api/mailing/agent-policy/{scope}),
//  2. the agent_policy_keys table the DB trigger validates against (seeded from AgentPolicyRegistry() at boot, so a
//     direct SQL INSERT of an invalid revision or a head pointed at one is rejected by Postgres itself),
//  3. the portal Policy form (GET /api/mailing/agent-policy/registry) — the form is generated from these rows.
//
// Keys are dotted paths. A path that is a registry entry is a LEAF (validated by type, not descended); a path that is a
// prefix of entries must be an object and is descended. Keys starting with "_" are documentation (any JSON, ignored).
// Anything else is an unknown key and the document is rejected. `locked` keys cannot change from the parent revision
// through the API or plain SQL (they carry commands the agent launches — a code release changes them).
//
// Ranges are sanity bounds on what a value can physically be (a share is 0..1, a minute count is 0..1440), not
// operating thresholds — no threshold here was fitted, and none is chosen here: the seeded VALUES come from the
// mandate file / constants in force, byte-equal (agents/policy seed).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// Policy value types. Keep in lockstep with agent_policy_check_value() in cmd/server/agent_policy_migrations.go.
const (
	PolicyInt        = "int"
	PolicyNumber     = "number"
	PolicyBool       = "bool"
	PolicyString     = "string"
	PolicyEnum       = "enum"
	PolicyDate       = "date" // YYYY-MM-DD
	PolicyHHMM       = "hhmm" // HH:MM, 24h
	PolicyStringList = "string_list"
	PolicyMapInt     = "map_int"  // object of integers
	PolicyMapDate    = "map_date" // object of YYYY-MM-DD
	PolicyJSON       = "json"     // any JSON (structure documented, not typed)
)

// PolicyKey is one registry row.
type PolicyKey struct {
	Scope       string   `json:"scope"`
	Key         string   `json:"key"`
	Type        string   `json:"type"`
	Min         *float64 `json:"min,omitempty"`
	Max         *float64 `json:"max,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Nullable    bool     `json:"nullable"`
	Required    bool     `json:"required"`
	Locked      bool     `json:"locked"`
	Default     any      `json:"default"`
	Description string   `json:"description"`
	Reader      string   `json:"reader"`
}

const (
	policyScopePipeline = "pipeline"
	policyScopeGlobal   = "global"
	// PolicySchemaVersion is the registry generation a revision was validated against.
	PolicySchemaVersion = 1
)

var (
	policyScopeRE = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	policyDateRE  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	policyHHMMRE  = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

func pf(v float64) *float64 { return &v }

// Reader labels — honest about what is consumed by code and what is declarative.
const (
	rdPipeline    = "agents/pipeline/agent.py"
	rdPipeLoader  = "agents/pipeline/loader.py (stop lines; default applies when absent)"
	rdDeclarative = "declarative — no code reads the value; the pipeline agent requires the key to exist"
	rdDocOnly     = "declarative — shown on the screen, no code reads it"
)

var conflictKinds = []string{"emergency_stop", "suppression", "touch_cap", "cpm_commitment", "lane_hold", "revenue"}

// AgentPolicyRegistry returns every key definition, sorted by scope then key. It is the ONLY definition: the
// migration seeds agent_policy_keys from it and the portal form renders it.
func AgentPolicyRegistry() []PolicyKey {
	p := policyScopePipeline
	g := policyScopeGlobal
	keys := []PolicyKey{
		// ---- pipeline (agents/pipeline/data/pipeline_mandate.json — the SES New Data Pipeline agent's confinements)
		{Scope: p, Key: "version", Type: PolicyInt, Min: pf(1), Max: pf(1e6), Description: "mandate version, logged on every pass", Reader: rdPipeline},
		{Scope: p, Key: "effective", Type: PolicyDate, Description: "date the mandate took effect", Reader: rdDocOnly},
		{Scope: p, Key: "authority", Type: PolicyStringList, Description: "brain claim ids of the operator rulings behind it", Reader: rdDocOnly},
		{Scope: p, Key: "lane", Type: PolicyEnum, Enum: []string{"ses"}, Required: true, Description: "the transport this agent oversees", Reader: rdDeclarative},
		{Scope: p, Key: "gmail", Type: PolicyEnum, Enum: []string{"out", "in"}, Required: true, Description: "whether Gmail is part of the pipeline", Reader: rdDeclarative},
		{Scope: p, Key: "new_data", Type: PolicyEnum, Enum: []string{"never_mailed_only"}, Required: true, Description: "which people count as new data", Reader: rdDeclarative},
		{Scope: p, Key: "never_draw", Type: PolicyStringList, Required: true, Description: "data sources the pipeline never draws", Reader: rdDeclarative},
		{Scope: p, Key: "one_send_per_person_per_day", Type: PolicyBool, Description: "one send per person per day", Reader: rdDocOnly},
		{Scope: p, Key: "never_cut", Type: PolicyBool, Description: "levels are held or raised, never cut", Reader: rdDocOnly},
		{Scope: p, Key: "steps_from", Type: PolicyEnum, Enum: []string{"operator"}, Description: "who may raise a level", Reader: rdDocOnly},
		{Scope: p, Key: "max_touch", Type: PolicyInt, Min: pf(1), Max: pf(10), Description: "touches in the pipeline ladder (content plan 1..max_touch)", Reader: rdPipeline},
		{Scope: p, Key: "microsoft.share_of_unique_mailed", Type: PolicyNumber, Min: pf(0), Max: pf(1), Required: true, Description: "new data as a share of unique people mailed on SES (Microsoft)", Reader: rdDocOnly},
		{Scope: p, Key: "microsoft.posture", Type: PolicyEnum, Enum: []string{"hold", "step"}, Description: "Microsoft level posture", Reader: rdDocOnly},
		{Scope: p, Key: "ladder.baseline_day", Type: PolicyDate, Required: true, Description: "the day the SES baselines were measured", Reader: rdDocOnly},
		{Scope: p, Key: "ladder.baselines", Type: PolicyMapInt, Min: pf(0), Max: pf(1e8), Required: true, Description: "per ISP: SES volume on the baseline day", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ladder.start", Type: PolicyMapDate, Required: true, Description: "per ISP: ladder day 1", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ladder.step_of_baseline", Type: PolicyNumber, Min: pf(0), Max: pf(1), Required: true, Description: "daily step as a share of the baseline", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ladder.days", Type: PolicyInt, Min: pf(0), Max: pf(365), Required: true, Description: "ladder length in days", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ladder.to_multiple", Type: PolicyNumber, Min: pf(1), Max: pf(100), Required: true, Description: "ceiling as a multiple of the baseline", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ladder.after", Type: PolicyEnum, Enum: []string{"hold"}, Description: "what happens after the last ladder day", Reader: rdDocOnly},
		{Scope: p, Key: "ses_caps.apple.isps", Type: PolicyStringList, Required: true, Description: "ISPs in the Apple SES cap group", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ses_caps.apple.cap", Type: PolicyInt, Min: pf(0), Max: pf(1e8), Required: true, Description: "Apple SES daily cap", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ses_caps.yahoo_family.isps", Type: PolicyStringList, Required: true, Description: "ISPs in the Yahoo-family SES cap group", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "ses_caps.yahoo_family.cap", Type: PolicyInt, Min: pf(0), Max: pf(1e8), Required: true, Description: "Yahoo-family SES daily cap", Reader: rdPipeline + " ladder_levels"},
		{Scope: p, Key: "comcast.never_stop", Type: PolicyBool, Description: "Comcast is never stopped", Reader: rdDocOnly},
		{Scope: p, Key: "comcast.never_cut", Type: PolicyBool, Description: "Comcast is never cut", Reader: rdDocOnly},
		{Scope: p, Key: "content", Type: PolicyJSON, Required: true, Description: "content by ISP x touch: {isp: {\"1\": [labels], ...}} or \"newsletters_only\"; compared with pipeline_content.json, never edited by the agent", Reader: rdPipeline + " content check"},
		{Scope: p, Key: "cleaning.order", Type: PolicyEnum, Enum: []string{"system_sized"}, Required: true, Description: "how the cleaning order is sized", Reader: rdPipeline},
		{Scope: p, Key: "cleaning.cover_days", Type: PolicyInt, Min: pf(0), Max: pf(60), Required: true, Description: "days of supply a cleaning order covers", Reader: rdPipeline + " check_supply"},
		{Scope: p, Key: "cleaning.ceiling", Type: PolicyInt, Min: pf(0), Max: pf(1e8), Nullable: true, Description: "largest cleaning order (null = none)", Reader: rdDocOnly},
		{Scope: p, Key: "cleaning.operator_stop_at", Type: PolicyInt, Min: pf(0), Max: pf(1e8), Nullable: true, Description: "operator stop for cleaning (null = none)", Reader: rdDocOnly},
		{Scope: p, Key: "cleaning.order_by", Type: PolicyHHMM, Description: "order deadline, Denver time", Reader: rdPipeline},
		{Scope: p, Key: "low_supply_days", Type: PolicyNumber, Min: pf(0), Max: pf(60), Required: true, Description: "a reservoir under this many days of supply is low", Reader: rdPipeline + " check_supply"},
		{Scope: p, Key: "agent.cadence_minutes", Type: PolicyInt, Min: pf(1), Max: pf(1440), Description: "how often the agent passes (the schedule decides; shown here)", Reader: rdDocOnly},
		{Scope: p, Key: "agent.report_hour_mt", Type: PolicyInt, Min: pf(0), Max: pf(23), Description: "report hour, Denver", Reader: rdDocOnly},
		{Scope: p, Key: "agent.max_repairs_per_step_per_day", Type: PolicyInt, Min: pf(0), Max: pf(10), Required: true, Description: "re-runs the agent may launch per repair step per day", Reader: rdPipeline + " repair"},
		{Scope: p, Key: "agent.contracts_by", Type: PolicyHHMM, Required: true, Description: "contracts filed by, Denver", Reader: rdPipeline},
		{Scope: p, Key: "agent.produce_by", Type: PolicyHHMM, Required: true, Description: "producer built by, Denver", Reader: rdPipeline},
		{Scope: p, Key: "agent.anchor", Type: PolicyHHMM, Required: true, Description: "send anchor, Denver", Reader: rdPipeline},
		{Scope: p, Key: "agent.build_lead_minutes", Type: PolicyInt, Min: pf(0), Max: pf(1440), Required: true, Description: "minutes before the anchor the build must be done", Reader: rdPipeline},
		{Scope: p, Key: "agent.rollup_by", Type: PolicyHHMM, Required: true, Description: "rollup done by, Denver", Reader: rdPipeline},
		{Scope: p, Key: "agent.cache_minutes", Type: PolicyMapInt, Min: pf(0), Max: pf(10080), Description: "per check: minutes a measured value is reused", Reader: rdPipeline + " cached"},
		{Scope: p, Key: "agent.activation_soft_pct", Type: PolicyNumber, Min: pf(0), Max: pf(100), Description: "activation below this % of target is a warning", Reader: rdPipeline},
		{Scope: p, Key: "agent.deferred_warn_pct", Type: PolicyNumber, Min: pf(0), Max: pf(100), Description: "deferrals above this % colour the journal (report only)", Reader: rdPipeline},
		{Scope: p, Key: "agent.complaint_warn_pct", Type: PolicyNumber, Min: pf(0), Max: pf(100), Description: "complaints above this % colour the journal; also the loader's complaint stop line", Reader: rdPipeline + "; " + rdPipeLoader},
		{Scope: p, Key: "agent.block57_warn_pct", Type: PolicyNumber, Min: pf(0), Max: pf(100), Description: "5.7.x blocks above this % colour the journal (report only)", Reader: rdPipeline},
		{Scope: p, Key: "agent.hard_stop_pct", Type: PolicyNumber, Min: pf(0), Max: pf(100), Description: "hard-bounce stop line for the loader (absent = the loader default)", Reader: rdPipeLoader},
		{Scope: p, Key: "repairs", Type: PolicyJSON, Required: true, Locked: true, Description: "the ONLY steps the agent may re-run, each {module, args, max_s} — commands, so locked: a code release changes them", Reader: rdPipeline + " repair"},
		{Scope: p, Key: "report.channel", Type: PolicyString, Required: true, Description: "Slack channel for the 07:00 report", Reader: rdPipeline},
		{Scope: p, Key: "report.needs_you_channel", Type: PolicyString, Required: true, Description: "Slack channel for operator asks", Reader: rdPipeline},
		{Scope: p, Key: "report.alerts_channel", Type: PolicyString, Required: true, Description: "Slack channel for alerts", Reader: rdPipeline},
		{Scope: p, Key: "report.scope", Type: PolicyString, Required: true, Description: "Slack message scope label", Reader: rdPipeline},

		// ---- global (read by every agent and by the portal Conflicts view)
		{Scope: g, Key: "version", Type: PolicyInt, Min: pf(1), Max: pf(1e6), Required: true, Default: 1, Description: "global policy version", Reader: rdDocOnly},
		{Scope: g, Key: "conflict_precedence", Type: PolicyStringList, Enum: conflictKinds, Required: true,
			Default:     []any{"emergency_stop", "suppression", "touch_cap", "cpm_commitment", "lane_hold", "revenue"},
			Description: "when two commitments collide, the earlier kind wins; the later one is the displaced commitment (seed order — operator to confirm)",
			Reader:      "portal Conflicts view (AgentDecisions.tsx)"},
		{Scope: g, Key: "conflict_owner", Type: PolicyString, Required: true, Default: "operator", Description: "who resolves a conflict the precedence rule cannot", Reader: "portal Conflicts view (AgentDecisions.tsx)"},
		{Scope: g, Key: "offer_suppression_max_age_hours", Type: PolicyNumber, Min: pf(0), Max: pf(8760), Nullable: true, Default: nil,
			Description: "advertiser suppression older than this many hours is stale; null = not judged (no fitted model — an advertiser-contract number the operator sets)",
			Reader:      "portal Conflicts view; offer gate on the release branch (null = env OFFER_SUPPRESSION_MAX_AGE_HOURS)"},
		{Scope: g, Key: "touch_cap_per_person_per_day", Type: PolicyInt, Min: pf(1), Max: pf(20), Required: true, Default: 5,
			Description: "touches per person per Denver day across brands (operator 2026-11-26, brain #39166)",
			Reader:      "Go touch-cap apply checks a plan's pinned revision (release branch); the planner still reads agents/seslane/policy.py MAX_TOUCHES"},
		{Scope: g, Key: "touch_cap_gmail", Type: PolicyInt, Min: pf(1), Max: pf(20), Required: true, Default: 2,
			Description: "touches per Gmail person per Denver day",
			Reader:      "Go touch-cap apply checks a plan's pinned revision (release branch); the planner still reads agents/seslane/policy.py GMAIL_MAX_TOUCHES"},
	}
	sort.SliceStable(keys, func(i, j int) bool {
		if keys[i].Scope != keys[j].Scope {
			return keys[i].Scope < keys[j].Scope
		}
		return keys[i].Key < keys[j].Key
	})
	return keys
}

// GlobalPolicySeed is the first `global` revision (migration agent_policy_global_seed): the registry defaults, which
// equal the constants in force on 2026-11-27 (agents/seslane/policy.py MAX_TOUCHES=5, GMAIL_MAX_TOUCHES=2; env
// OFFER_SUPPRESSION_MAX_AGE_HOURS still decides while the key is null).
func GlobalPolicySeed() map[string]any {
	out := map[string]any{}
	for _, k := range AgentPolicyRegistry() {
		if k.Scope == policyScopeGlobal {
			out[k.Key] = k.Default
		}
	}
	// JSON round trip: the document is what a reader decodes (numbers float64), so the validator sees the same shape.
	b, _ := json.Marshal(out)
	var norm map[string]any
	if err := json.Unmarshal(b, &norm); err != nil {
		return out
	}
	return norm
}

func policyRegistryFor(scope string) map[string]PolicyKey {
	out := map[string]PolicyKey{}
	for _, k := range AgentPolicyRegistry() {
		if k.Scope == scope {
			out[k.Key] = k
		}
	}
	return out
}

// PolicyScopes lists the scopes the registry defines.
func PolicyScopes() []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range AgentPolicyRegistry() {
		if !seen[k.Scope] {
			seen[k.Scope] = true
			out = append(out, k.Scope)
		}
	}
	return out
}

// ValidatePolicyDocument returns every problem in doc for scope (empty = valid). parent is the current revision's
// document (nil for the first revision) — used for locked keys.
func ValidatePolicyDocument(scope string, doc map[string]any, parent map[string]any) []string {
	reg := policyRegistryFor(scope)
	if len(reg) == 0 {
		return []string{"unknown scope " + scope}
	}
	var errs []string
	policyWalk(reg, "", doc, &errs)
	for _, k := range sortedKeys(reg) {
		def := reg[k]
		if def.Required {
			if _, ok := policyLookup(doc, k); !ok {
				errs = append(errs, k+": required")
			}
		}
		if def.Locked && parent != nil {
			a, _ := policyLookup(doc, k)
			b, _ := policyLookup(parent, k)
			if CanonicalPolicyJSON(a) != CanonicalPolicyJSON(b) {
				errs = append(errs, k+": locked — changed only by a code release")
			}
		}
	}
	return errs
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func policyWalk(reg map[string]PolicyKey, prefix string, obj map[string]any, errs *[]string) {
	for _, k := range sortedKeys(obj) {
		if strings.HasPrefix(k, "_") {
			continue
		}
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		v := obj[k]
		if def, ok := reg[path]; ok {
			if msg := checkPolicyValue(def, v); msg != "" {
				*errs = append(*errs, path+": "+msg)
			}
			continue
		}
		isPrefix := false
		for rk := range reg {
			if strings.HasPrefix(rk, path+".") {
				isPrefix = true
				break
			}
		}
		if !isPrefix {
			*errs = append(*errs, path+": unknown key")
			continue
		}
		sub, ok := v.(map[string]any)
		if !ok {
			*errs = append(*errs, path+": must be an object")
			continue
		}
		policyWalk(reg, path, sub, errs)
	}
}

func policyLookup(doc map[string]any, path string) (any, bool) {
	var cur any = doc
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func inRange(def PolicyKey, f float64) string {
	if def.Min != nil && f < *def.Min {
		return fmt.Sprintf("%v is below the minimum %v", f, *def.Min)
	}
	if def.Max != nil && f > *def.Max {
		return fmt.Sprintf("%v is above the maximum %v", f, *def.Max)
	}
	return ""
}

func isInt(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok && f == math.Trunc(f) && !math.IsInf(f, 0)
}

func policyContains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func checkPolicyValue(def PolicyKey, v any) string {
	if v == nil {
		if def.Nullable || def.Type == PolicyJSON {
			return ""
		}
		return "may not be null"
	}
	switch def.Type {
	case PolicyInt:
		f, ok := isInt(v)
		if !ok {
			return "must be an integer"
		}
		return inRange(def, f)
	case PolicyNumber:
		f, ok := v.(float64)
		if !ok {
			return "must be a number"
		}
		return inRange(def, f)
	case PolicyBool:
		if _, ok := v.(bool); !ok {
			return "must be true or false"
		}
	case PolicyString:
		if _, ok := v.(string); !ok {
			return "must be text"
		}
	case PolicyEnum:
		s, ok := v.(string)
		if !ok || !policyContains(def.Enum, s) {
			return fmt.Sprintf("must be one of %v", def.Enum)
		}
	case PolicyDate:
		s, ok := v.(string)
		if !ok || !policyDateRE.MatchString(s) {
			return "must be a date YYYY-MM-DD"
		}
	case PolicyHHMM:
		s, ok := v.(string)
		if !ok || !policyHHMMRE.MatchString(s) {
			return "must be a time HH:MM"
		}
	case PolicyStringList:
		xs, ok := v.([]any)
		if !ok {
			return "must be a list of text"
		}
		for _, x := range xs {
			s, ok := x.(string)
			if !ok {
				return "must be a list of text"
			}
			if len(def.Enum) > 0 && !policyContains(def.Enum, s) {
				return fmt.Sprintf("%q is not one of %v", s, def.Enum)
			}
		}
	case PolicyMapInt:
		m, ok := v.(map[string]any)
		if !ok {
			return "must be an object of integers"
		}
		for _, k := range sortedKeys(m) {
			f, ok := isInt(m[k])
			if !ok {
				return k + " must be an integer"
			}
			if msg := inRange(def, f); msg != "" {
				return k + ": " + msg
			}
		}
	case PolicyMapDate:
		m, ok := v.(map[string]any)
		if !ok {
			return "must be an object of dates"
		}
		for _, k := range sortedKeys(m) {
			s, ok := m[k].(string)
			if !ok || !policyDateRE.MatchString(s) {
				return k + " must be a date YYYY-MM-DD"
			}
		}
	case PolicyJSON:
	default:
		return "registry type " + def.Type + " unknown"
	}
	return ""
}

// CanonicalPolicyJSON is the byte form both Go and agents/policy (Python) hash: keys sorted, no whitespace, no HTML
// escaping, numbers in shortest form (integral values without a fraction). Python twin: agents/policy/client.py
// canonical(). The shared vectors are in agent_policy_registry_test.go and agents/policy/tests/test_policy.py.
func CanonicalPolicyJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

// PolicyDocSHA256 is the hex sha256 of the canonical form.
func PolicyDocSHA256(v any) string {
	h := sha256.Sum256([]byte(CanonicalPolicyJSON(v)))
	return hex.EncodeToString(h[:])
}
