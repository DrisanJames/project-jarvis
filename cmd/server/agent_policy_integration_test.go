//go:build integration

// Agent policy + decision record against a REAL Postgres (local apex-postgres ONLY — never prod):
//
//	docker exec apex-postgres psql -U apex_user -d postgres -c "DROP DATABASE IF EXISTS policy_e2e" -c "CREATE DATABASE policy_e2e"
//	go test -tags integration -run AgentPolicyIntegration ./cmd/server/ -v
//
// Applies agentModeMigrations + agentPolicyMigrations with prod's 5 s statement budget (twice — idempotency), then
// proves the DB guard (vectors, immutability, locked keys, head pointing), the CAS race, rollback, pin, and the
// decision kill/retry/receipt/outcome flow through the real handlers. POLICY_PIN_GOLDEN=<path> writes the pin
// response the Python client test reads (agents/policy/tests/fixtures/pin_pipeline.json).
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ignite/sparkpost-monitor/internal/api"
	_ "github.com/lib/pq"
)

const policyE2EDefaultDSN = "postgres://apex_user:apex_password@localhost:5432/policy_e2e?sslmode=disable"
const policyE2EOrg = "00000000-0000-0000-0000-000000000001"

func policyE2EDB(t *testing.T) *sql.DB {
	dsn := os.Getenv("POLICY_E2E_DSN")
	if dsn == "" {
		dsn = policyE2EDefaultDSN
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("scratch db unreachable (%v) — create policy_e2e first (see the file header)", err)
	}
	return db
}

func applyPolicyMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "SET statement_timeout = '5s'"); err != nil {
		t.Fatal(err)
	}
	all := append(append([]struct{ name, sql string }{}, toPairs(agentModeMigrations)...), toPairs(agentPolicyMigrations)...)
	for _, m := range all {
		start := time.Now()
		if _, err := conn.ExecContext(context.Background(), m.sql); err != nil {
			t.Fatalf("%s: %v", m.name, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s took %s — too close to the 5 s budget", m.name, d)
		}
	}
}

func toPairs(in []struct {
	name string
	sql  string
}) []struct{ name, sql string } {
	out := make([]struct{ name, sql string }, len(in))
	for i, m := range in {
		out[i] = struct{ name, sql string }{m.name, m.sql}
	}
	return out
}

func e2eReq(r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Organization-ID", policyE2EOrg)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestAgentPolicyIntegration(t *testing.T) {
	db := policyE2EDB(t)
	defer db.Close()
	for _, stmt := range []string{`DROP TABLE IF EXISTS agent_decision_receipts, agent_decisions, agent_policy_heads, agent_policy_revisions, agent_policy_keys, agent_lane_modes CASCADE`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	applyPolicyMigrations(t, db)
	applyPolicyMigrations(t, db) // a second boot: idempotent, no error, no second seed
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM agent_policy_revisions WHERE scope = 'global'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("global seed revisions = %d (%v), want 1", n, err)
	}
	var mode string
	if err := db.QueryRow(`SELECT mode FROM agent_lane_modes WHERE lane = 'pipeline_agent'`).Scan(&mode); err != nil || mode != "live" {
		t.Fatalf("pipeline_agent mode %q (%v)", mode, err)
	}
	var regRows int
	if err := db.QueryRow(`SELECT count(*) FROM agent_policy_keys`).Scan(&regRows); err != nil || regRows != len(api.AgentPolicyRegistry()) {
		t.Fatalf("registry rows %d want %d (%v)", regRows, len(api.AgentPolicyRegistry()), err)
	}

	r := chi.NewRouter()
	api.NewAgentPolicyService(db).RegisterRoutes(r)
	api.NewAgentDecisionService(db).RegisterRoutes(r)

	t.Run("vectors through the DB guard agree with Go", func(t *testing.T) {
		for _, v := range api.PolicyValidationVectors() {
			doc := api.GlobalPolicySeed()
			v.Mutate(doc)
			tx, _ := db.Begin()
			_, err := tx.Exec(`INSERT INTO agent_policy_revisions (org_id, scope, document, editor, reason) VALUES ($1, 'global', $2::jsonb, 'sql', 'vector')`,
				policyE2EOrg, api.CanonicalPolicyJSON(doc))
			tx.Rollback() //nolint:errcheck
			if (err == nil) != v.Valid {
				t.Errorf("%s: DB accepted=%v want %v (%v)", v.Name, err == nil, v.Valid, err)
			}
			if goValid := len(api.ValidatePolicyDocument("global", doc, nil)) == 0; goValid != (err == nil) {
				t.Errorf("%s: Go and Postgres disagree (go=%v db=%v)", v.Name, goValid, err == nil)
			}
		}
	})

	mandate := func() map[string]any {
		b, err := os.ReadFile("../../internal/api/testdata/pipeline_mandate_20261127.json")
		if err != nil {
			t.Fatal(err)
		}
		var d map[string]any
		_ = json.Unmarshal(b, &d)
		return d
	}
	body := func(doc map[string]any, parent any, editor string) string {
		b, _ := json.Marshal(map[string]any{"document": doc, "parent_revision_id": parent, "editor": editor, "reason": "e2e"})
		return string(b)
	}

	var rev1 int64
	t.Run("seed pipeline revision 1", func(t *testing.T) {
		rr := e2eReq(r, "POST", "/agent-policy/pipeline", body(mandate(), nil, "seed"))
		if rr.Code != 201 {
			t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
		}
		var p api.PolicyRevision
		_ = json.Unmarshal(rr.Body.Bytes(), &p)
		rev1 = p.ID
		if p.DocSHA256 != api.PolicyDocSHA256(mandate()) {
			t.Fatalf("stored document is not byte-equal to the mandate: %s vs %s", p.DocSHA256, api.PolicyDocSHA256(mandate()))
		}
	})

	t.Run("two editors race from the same parent: one wins, one 409", func(t *testing.T) {
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				d := mandate()
				d["low_supply_days"] = float64(3 + i + 1)
				codes[i] = e2eReq(r, "POST", "/agent-policy/pipeline", body(d, rev1, fmt.Sprintf("editor-%d", i))).Code
			}(i)
		}
		wg.Wait()
		if !((codes[0] == 201 && codes[1] == 409) || (codes[0] == 409 && codes[1] == 201)) {
			t.Fatalf("codes %v", codes)
		}
	})

	t.Run("direct SQL cannot produce an invalid current revision", func(t *testing.T) {
		bad := []string{
			`UPDATE agent_policy_revisions SET document = jsonb_set(document, '{low_supply_days}', '"many"') WHERE scope = 'pipeline'`,
			`DELETE FROM agent_policy_revisions WHERE scope = 'pipeline'`,
			`INSERT INTO agent_policy_revisions (org_id, scope, document, editor, reason) SELECT org_id, scope, document || '{"ladder":{"days":"five"}}', 'sql', 'x' FROM agent_policy_revisions WHERE id = ` + fmt.Sprint(rev1),
			`INSERT INTO agent_policy_revisions (org_id, scope, document, editor, reason) SELECT org_id, scope, jsonb_set(document, '{repairs,produce,module}', '"agents.evil"'), 'sql', 'x' FROM agent_policy_revisions WHERE id = ` + fmt.Sprint(rev1),
			`UPDATE agent_policy_heads SET revision_id = (SELECT id FROM agent_policy_revisions WHERE scope = 'global' LIMIT 1) WHERE scope = 'pipeline'`,
			`DELETE FROM agent_policy_heads WHERE scope = 'pipeline'`,
		}
		for _, q := range bad {
			if _, err := db.Exec(q); err == nil {
				t.Errorf("accepted: %s", q)
			} else if !strings.Contains(err.Error(), "agent_policy") {
				t.Errorf("rejected for the wrong reason (%v): %s", err, q)
			}
		}
		// the documented code-release path for a locked key
		tx, _ := db.Begin()
		if _, err := tx.Exec(`SET LOCAL agent_policy.allow_locked = 'on'`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO agent_policy_revisions (org_id, scope, document, editor, reason) SELECT org_id, scope, jsonb_set(document, '{repairs,produce,max_s}', '1'), 'release', 'x' FROM agent_policy_revisions WHERE id = ` + fmt.Sprint(rev1)); err != nil {
			t.Errorf("allow_locked path refused: %v", err)
		}
		tx.Rollback() //nolint:errcheck
	})

	t.Run("rollback = a new revision copying the old one", func(t *testing.T) {
		cur := e2eReq(r, "GET", "/agent-policy/pipeline", "")
		var c api.PolicyRevision
		_ = json.Unmarshal(cur.Body.Bytes(), &c)
		rr := e2eReq(r, "POST", "/agent-policy/pipeline/rollback", fmt.Sprintf(`{"to_revision_id":%d,"parent_revision_id":%d,"editor":"lead","reason":"e2e"}`, rev1, c.ID))
		if rr.Code != 201 {
			t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
		}
		var p api.PolicyRevision
		_ = json.Unmarshal(rr.Body.Bytes(), &p)
		if p.ID <= c.ID || p.DocSHA256 != api.PolicyDocSHA256(mandate()) || p.ParentID == nil || *p.ParentID != c.ID {
			t.Fatalf("rollback revision %+v", p)
		}
		h := e2eReq(r, "GET", "/agent-policy/pipeline/history", "")
		var hist struct {
			Revisions []api.PolicyRevision `json:"revisions"`
		}
		_ = json.Unmarshal(h.Body.Bytes(), &hist)
		if len(hist.Revisions) != 3 {
			t.Fatalf("history %d revisions, want 3 (seed, race winner, rollback)", len(hist.Revisions))
		}
	})

	t.Run("pin", func(t *testing.T) {
		rr := e2eReq(r, "GET", "/agent-policy/pipeline/pin?lane=pipeline_agent", "")
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"mode":"live"`) {
			t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
		}
		if p := os.Getenv("POLICY_PIN_GOLDEN"); p != "" {
			if err := os.WriteFile(p, rr.Body.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("decision: kill before and after actuation, retry, late outcome", func(t *testing.T) {
		create := `{"idempotency_key":"pipeline_agent:repair:produce@2026-11-28:2026-11-27","agent":"pipeline_agent","scope":"pipeline",
			"kind":"repair","decision_date":"2026-11-27","proposed":{"step":"produce","date":"2026-11-28"},
			"alternatives":[{"action":"ask the operator"}],"policy_revision_id":1,"policy_source":"api","lane_mode":"live","why":"e2e"}`
		a := e2eReq(r, "POST", "/agent-decisions", create)
		if a.Code != 201 {
			t.Fatalf("create HTTP %d %s", a.Code, a.Body)
		}
		// killed before actuation → the retry creates nothing new
		b := e2eReq(r, "POST", "/agent-decisions", create)
		var ra, rb struct {
			Decision struct{ ID string } `json:"decision"`
			Created  bool                `json:"created"`
		}
		_ = json.Unmarshal(a.Body.Bytes(), &ra)
		_ = json.Unmarshal(b.Body.Bytes(), &rb)
		if b.Code != 200 || rb.Created || ra.Decision.ID != rb.Decision.ID {
			t.Fatalf("retry: HTTP %d %+v vs %+v", b.Code, rb, ra)
		}
		id := ra.Decision.ID
		// attempt 1 started, then killed after actuation (never finished); the retry starts attempt 2 and finishes it
		if s := e2eReq(r, "POST", "/agent-decisions/"+id+"/attempts", ""); s.Code != 201 || !strings.Contains(s.Body.String(), `"attempt":1`) {
			t.Fatalf("start 1: %d %s", s.Code, s.Body)
		}
		if s := e2eReq(r, "POST", "/agent-decisions/"+id+"/attempts", ""); s.Code != 201 || !strings.Contains(s.Body.String(), `"attempt":2`) {
			t.Fatalf("start 2: %d %s", s.Code, s.Body)
		}
		if f := e2eReq(r, "POST", "/agent-decisions/"+id+"/attempts/2/finish", `{"status":"succeeded","changed":{"task":"abc"},"ledger_id":"cl-e2e"}`); f.Code != 200 {
			t.Fatalf("finish: %d %s", f.Code, f.Body)
		}
		if f := e2eReq(r, "POST", "/agent-decisions/"+id+"/attempts/2/finish", `{"status":"failed"}`); f.Code != 409 {
			t.Fatalf("second finish: %d", f.Code)
		}
		// a late outcome attaches once
		if o := e2eReq(r, "PUT", "/agent-decisions/"+id+"/outcome", `{"outcome":{"built":true,"cells":12},"by":"rollup"}`); o.Code != 200 {
			t.Fatalf("outcome: %d %s", o.Code, o.Body)
		}
		if o := e2eReq(r, "PUT", "/agent-decisions/"+id+"/outcome", `{"outcome":{"built":false},"by":"rollup"}`); o.Code != 409 {
			t.Fatalf("second outcome: %d", o.Code)
		}
		g := e2eReq(r, "GET", "/agent-decisions/"+id, "")
		var d struct {
			Status   string `json:"status"`
			Attempts int    `json:"attempts"`
			Receipts []struct {
				Attempt  int    `json:"attempt"`
				Status   string `json:"status"`
				LedgerID string `json:"ledger_id"`
			} `json:"receipts"`
			Outcome map[string]any `json:"outcome"`
		}
		_ = json.Unmarshal(g.Body.Bytes(), &d)
		if d.Status != "executed" || d.Attempts != 2 || len(d.Receipts) != 2 || d.Receipts[0].Status != "started" ||
			d.Receipts[1].Status != "succeeded" || d.Receipts[1].LedgerID != "cl-e2e" || d.Outcome["cells"] != float64(12) {
			t.Fatalf("decision %s", g.Body)
		}
		// a hold is recorded and never actuates
		hold := strings.Replace(strings.Replace(create, `produce@2026-11-28`, `contracts@2026-11-28`, 1), `"why":"e2e"`, `"why":"lane in shadow","status":"held"`, 1)
		h := e2eReq(r, "POST", "/agent-decisions", hold)
		var rh struct {
			Decision struct{ ID string } `json:"decision"`
		}
		_ = json.Unmarshal(h.Body.Bytes(), &rh)
		if s := e2eReq(r, "POST", "/agent-decisions/"+rh.Decision.ID+"/attempts", ""); s.Code != 409 {
			t.Fatalf("held decision actuated: %d", s.Code)
		}
		// an operator override is its own decision and marks the original
		ov := fmt.Sprintf(`{"idempotency_key":"op-1","agent":"pipeline_agent","scope":"pipeline","kind":"override","decision_date":"2026-11-27",
			"proposed":{"step":"produce","run":true},"actor":"operator","actor_name":"operator","override_of":"%s","why":"run it anyway"}`, rh.Decision.ID)
		if o := e2eReq(r, "POST", "/agent-decisions", ov); o.Code != 201 {
			t.Fatalf("override: %d %s", o.Code, o.Body)
		}
		var by string
		_ = db.QueryRow(`SELECT overridden_by FROM agent_decisions WHERE id = $1`, rh.Decision.ID).Scan(&by)
		if by == "" {
			t.Fatal("original not marked overridden")
		}
		l := e2eReq(r, "GET", "/agent-decisions?agent=pipeline_agent&date=2026-11-27", "")
		if l.Code != 200 || strings.Count(l.Body.String(), `"id":"dec_`) != 3 {
			t.Fatalf("list %d %s", l.Code, l.Body)
		}
	})
}
