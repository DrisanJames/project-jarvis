package api

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

func cloneDoc(t *testing.T, d map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPolicyRegistry_WellFormed(t *testing.T) {
	keyRE := regexp.MustCompile(`^[a-z0-9_]+(\.[a-z0-9_]+)*$`)
	types := map[string]bool{PolicyInt: true, PolicyNumber: true, PolicyBool: true, PolicyString: true, PolicyEnum: true, PolicyDate: true,
		PolicyHHMM: true, PolicyStringList: true, PolicyMapInt: true, PolicyMapDate: true, PolicyJSON: true}
	seen := map[string]bool{}
	reg := AgentPolicyRegistry()
	for _, k := range reg {
		id := k.Scope + "|" + k.Key
		if seen[id] {
			t.Errorf("duplicate %s", id)
		}
		seen[id] = true
		if !policyScopeRE.MatchString(k.Scope) || !keyRE.MatchString(k.Key) {
			t.Errorf("bad name %s", id)
		}
		if !types[k.Type] {
			t.Errorf("%s: unknown type %s", id, k.Type)
		}
		if k.Type == PolicyEnum && len(k.Enum) == 0 {
			t.Errorf("%s: enum without values", id)
		}
		if k.Description == "" || k.Reader == "" {
			t.Errorf("%s: description and reader are required (the form shows both)", id)
		}
		for _, o := range reg {
			if o.Scope == k.Scope && strings.HasPrefix(o.Key, k.Key+".") {
				t.Errorf("%s is a leaf and a prefix of %s", id, o.Key)
			}
		}
	}
	if got := PolicyScopes(); len(got) != 2 || got[0] != "global" || got[1] != "pipeline" {
		t.Fatalf("scopes %v", got)
	}
}

func TestPolicyGlobalSeed_ValidAndEqualToConstants(t *testing.T) {
	seed := GlobalPolicySeed()
	if probs := ValidatePolicyDocument("global", seed, nil); len(probs) > 0 {
		t.Fatalf("seed invalid: %v", probs)
	}
	// agents/seslane/policy.py MAX_TOUCHES = 5, GMAIL_MAX_TOUCHES = 2 (2026-11-27); null max age = env decides.
	if seed["touch_cap_per_person_per_day"] != float64(5) || seed["touch_cap_gmail"] != float64(2) || seed["offer_suppression_max_age_hours"] != nil {
		t.Fatalf("seed drifted from the constants in force: %v", seed)
	}
}

func TestPolicyVectors_Go(t *testing.T) {
	for _, v := range PolicyValidationVectors() {
		doc := cloneDoc(t, GlobalPolicySeed())
		v.Mutate(doc)
		probs := ValidatePolicyDocument("global", doc, nil)
		if (len(probs) == 0) != v.Valid {
			t.Errorf("%s: valid=%v want %v (%v)", v.Name, len(probs) == 0, v.Valid, probs)
		}
	}
}

// The in-force pipeline mandate (agents/pipeline/data/pipeline_mandate.json, copied 2026-11-27) must validate — the
// seed tool posts it as revision 1 byte-equal. PIPELINE_MANDATE_PATH points the test at the live file instead.
func loadMandateFixture(t *testing.T) map[string]any {
	t.Helper()
	p := os.Getenv("PIPELINE_MANDATE_PATH")
	if p == "" {
		p = "testdata/pipeline_mandate_20261127.json"
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestPolicyPipelineMandate_Validates(t *testing.T) {
	doc := loadMandateFixture(t)
	if probs := ValidatePolicyDocument("pipeline", doc, nil); len(probs) > 0 {
		t.Fatalf("the in-force mandate does not validate: %v", probs)
	}
	// negative controls on the real document
	bad := cloneDoc(t, doc)
	bad["ladder"].(map[string]any)["step_of_baseline"] = 1.5
	bad["agent"].(map[string]any)["anchor"] = "25:00"
	bad["ses_caps"].(map[string]any)["gmail"] = map[string]any{"isps": []any{"gmail"}, "cap": float64(1)}
	delete(bad, "repairs")
	probs := ValidatePolicyDocument("pipeline", bad, nil)
	want := []string{"ladder.step_of_baseline", "agent.anchor", "ses_caps.gmail: unknown key", "repairs: required"}
	joined := strings.Join(probs, " | ")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("missing problem %q in %s", w, joined)
		}
	}
}

func TestPolicyLockedKey(t *testing.T) {
	doc := loadMandateFixture(t)
	child := cloneDoc(t, doc)
	child["repairs"].(map[string]any)["produce"].(map[string]any)["module"] = "agents.evil"
	probs := ValidatePolicyDocument("pipeline", child, doc)
	if len(probs) != 1 || !strings.Contains(probs[0], "repairs: locked") {
		t.Fatalf("locked change not refused: %v", probs)
	}
	same := cloneDoc(t, doc)
	same["low_supply_days"] = float64(4)
	if probs := ValidatePolicyDocument("pipeline", same, doc); len(probs) > 0 {
		t.Fatalf("an unlocked change was refused: %v", probs)
	}
	if probs := ValidatePolicyDocument("pipeline", child, nil); len(probs) > 0 { // first revision: nothing to compare to
		t.Fatalf("first revision refused: %v", probs)
	}
}

// Shared with agents/policy/tests/test_policy.py::test_canonical_vectors — the same literals, the same bytes.
func TestCanonicalPolicyJSON_Vectors(t *testing.T) {
	cases := []struct{ in, canon, sha string }{
		{`{"b":1,"a":[0.20,2.0,"x<&>"],"c":{"z":null,"y":true}}`, `{"a":[0.2,2,"x<&>"],"b":1,"c":{"y":true,"z":null}}`,
			"971c10b8f8a0861cb54e0b5447c30c5285bc91cbfb628da38bd83395534d1e24"},
		{`{"k":"—em dash","n":185096,"f":0.05}`, `{"f":0.05,"k":"—em dash","n":185096}`,
			"c362e52708fe68f8e69a628d482b4b95d7545724bca4339c8a3b0271a8767f67"},
	}
	for _, c := range cases {
		var v any
		if err := json.Unmarshal([]byte(c.in), &v); err != nil {
			t.Fatal(err)
		}
		if got := CanonicalPolicyJSON(v); got != c.canon {
			t.Errorf("canonical %s\n got %s\nwant %s", c.in, got, c.canon)
		}
		if got := PolicyDocSHA256(v); got != c.sha {
			t.Errorf("sha256(%s) = %s want %s", c.canon, got, c.sha)
		}
	}
}
