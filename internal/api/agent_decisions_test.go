package api

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

var decisionColNames = []string{"id", "idempotency_key", "agent", "scope", "kind", "decision_date", "status", "proposed", "alternatives",
	"input_snapshot", "input_ref", "input_sha256", "policy_revision_id", "global_revision_id", "policy_source", "lane_mode", "model",
	"actor", "actor_name", "override_of", "overridden_by", "why", "check_date", "outcome", "outcome_at", "outcome_by", "created_at",
	"updated_at", "attempts"}

func decisionRow(id, status string, attempts int) *sqlmock.Rows {
	now := time.Now()
	return sqlmock.NewRows(decisionColNames).AddRow(id, "k1", "pipeline_agent", "pipeline", "repair", "2026-11-27", status,
		`{"step":"produce"}`, nil, nil, "", "", 2, 1, "api", "live", nil, "agent", "", "", "", "why", "", nil, nil, "", now, now, attempts)
}

const decisionBody = `{"idempotency_key":"k1","agent":"pipeline_agent","scope":"pipeline","kind":"repair","decision_date":"2026-11-27",
	"proposed":{"step":"produce"},"policy_revision_id":2,"global_revision_id":1,"policy_source":"api","lane_mode":"live","why":"why"}`

func TestDecisionID_Deterministic(t *testing.T) {
	org := uuid.MustParse(agentModeTestOrg)
	a, b := DecisionID(org, "k1"), DecisionID(org, "k1")
	if a != b || !decisionIDRE.MatchString(a) || a == DecisionID(org, "k2") {
		t.Fatalf("%s %s", a, b)
	}
}

func TestDecisionCreate_IdempotentRetry(t *testing.T) {
	r, mock := policyRouter(t)
	id := DecisionID(uuid.MustParse(agentModeTestOrg), "k1")
	for i, affected := range []int64{1, 0} { // first call inserts; the retry after a kill hits ON CONFLICT DO NOTHING
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO agent_decisions .* ON CONFLICT \(org_id, idempotency_key\) DO NOTHING`).
			WithArgs(append([]driver.Value{id}, anyArgs(22)...)...).WillReturnResult(sqlmock.NewResult(0, affected))
		mock.ExpectQuery(`FROM agent_decisions d WHERE d.org_id = \$1 AND d.id = \$2`).WillReturnRows(decisionRow(id, "proposed", 0))
		mock.ExpectCommit()
		rr := policyReq(r, http.MethodPost, "/agent-decisions", decisionBody)
		want := []int{http.StatusCreated, http.StatusOK}[i]
		if rr.Code != want {
			t.Fatalf("call %d HTTP %d %s", i, rr.Code, rr.Body)
		}
		var out struct {
			Decision agentDecision `json:"decision"`
			Created  bool          `json:"created"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out.Decision.ID != id || out.Created != (i == 0) {
			t.Fatalf("call %d %+v", i, out)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func anyArgs(n int) []driver.Value {
	out := make([]driver.Value, n)
	for i := range out {
		out[i] = sqlmock.AnyArg()
	}
	return out
}

func TestDecisionCreate_Validation(t *testing.T) {
	r, _ := policyRouter(t)
	for name, body := range map[string]string{
		"no key":             strings.Replace(decisionBody, `"k1"`, `""`, 1),
		"bad date":           strings.Replace(decisionBody, `2026-11-27`, `11/27`, 1),
		"no proposal":        strings.Replace(decisionBody, `"proposed":{"step":"produce"},`, ``, 1),
		"operator anonymous": strings.Replace(decisionBody, `"why":"why"`, `"actor":"operator"`, 1),
		"executed at create": strings.Replace(decisionBody, `"why":"why"`, `"why":"w","status":"executed"`, 1),
		"unknown field":      strings.Replace(decisionBody, `"why":"why"`, `"why":"w","extra":1`, 1),
	} {
		if rr := policyReq(r, http.MethodPost, "/agent-decisions", body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d %s", name, rr.Code, rr.Body)
		}
	}
}

func TestDecisionAttempt_HeldNeverActuates(t *testing.T) {
	r, mock := policyRouter(t)
	id := DecisionID(uuid.MustParse(agentModeTestOrg), "k1")
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT status FROM agent_decisions WHERE org_id = \$1 AND id = \$2 FOR UPDATE`).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("held"))
	mock.ExpectRollback()
	if rr := policyReq(r, http.MethodPost, "/agent-decisions/"+id+"/attempts", ""); rr.Code != http.StatusConflict {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionAttempt_StartThenFinish(t *testing.T) {
	r, mock := policyRouter(t)
	id := DecisionID(uuid.MustParse(agentModeTestOrg), "k1")
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("proposed"))
	mock.ExpectQuery(`INSERT INTO agent_decision_receipts .* COALESCE\(MAX\(attempt\), 0\) \+ 1`).WillReturnRows(sqlmock.NewRows([]string{"attempt"}).AddRow(2))
	mock.ExpectCommit()
	rr := policyReq(r, http.MethodPost, "/agent-decisions/"+id+"/attempts", "")
	if rr.Code != http.StatusCreated || !strings.Contains(rr.Body.String(), `"attempt":2`) {
		t.Fatalf("start HTTP %d %s", rr.Code, rr.Body)
	}
	// finishing an attempt that is not open (already finished / unknown) is refused
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE agent_decision_receipts x SET status`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	rr = policyReq(r, http.MethodPost, "/agent-decisions/"+id+"/attempts/1/finish", `{"status":"succeeded","ledger_id":"cl-1"}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("finish closed HTTP %d %s", rr.Code, rr.Body)
	}
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE agent_decision_receipts x SET status`).WithArgs(sqlmock.AnyArg(), id, 2, "succeeded", `{"task":"t1"}`, "cl-1", "").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE agent_decisions SET status = \$3`).WithArgs(sqlmock.AnyArg(), id, "executed").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	rr = policyReq(r, http.MethodPost, "/agent-decisions/"+id+"/attempts/2/finish", `{"status":"succeeded","changed":{"task":"t1"},"ledger_id":"cl-1"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("finish HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionOutcome_OnceThenConflict(t *testing.T) {
	r, mock := policyRouter(t)
	id := DecisionID(uuid.MustParse(agentModeTestOrg), "k1")
	mock.ExpectExec(`UPDATE agent_decisions SET outcome = .* AND outcome IS NULL`).WillReturnResult(sqlmock.NewResult(0, 1))
	if rr := policyReq(r, http.MethodPut, "/agent-decisions/"+id+"/outcome", `{"outcome":{"delivered":1},"by":"rollup"}`); rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	mock.ExpectExec(`AND outcome IS NULL`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	if rr := policyReq(r, http.MethodPut, "/agent-decisions/"+id+"/outcome", `{"outcome":{"delivered":2},"by":"rollup"}`); rr.Code != http.StatusConflict {
		t.Fatalf("second outcome HTTP %d %s", rr.Code, rr.Body)
	}
	if rr := policyReq(r, http.MethodPut, "/agent-decisions/"+id+"/outcome", `{"outcome":[1],"by":"rollup"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("non-object outcome HTTP %d", rr.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDecisionList_FiltersAreBound(t *testing.T) {
	r, mock := policyRouter(t)
	mock.ExpectQuery(`WHERE d.org_id = \$1 AND d.agent = \$2 AND d.decision_date = \$3::date ORDER BY d.created_at DESC LIMIT \$4`).
		WithArgs(sqlmock.AnyArg(), "pipeline_agent", "2026-11-27", 100).WillReturnRows(decisionRow("dec_000000000000000000000000", "executed", 1))
	rr := policyReq(r, http.MethodGet, "/agent-decisions?agent=pipeline_agent&date=2026-11-27", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if rr := policyReq(r, http.MethodGet, "/agent-decisions?agent=BAD%27OR%201", ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad filter HTTP %d", rr.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
