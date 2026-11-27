package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-chi/chi/v5"
)

func policyRouter(t *testing.T) (*chi.Mux, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := NewAgentPolicyService(db)
	svc.now = func() time.Time { return time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	svc.RegisterRoutes(r)
	NewAgentDecisionService(db).RegisterRoutes(r)
	return r, mock
}

func policyReq(r http.Handler, method, path, body string, ctx ...context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if len(ctx) > 0 {
		req = req.WithContext(ctx[0])
	}
	req.Header.Set("X-Organization-ID", agentModeTestOrg)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

var policyRevColNames = []string{"id", "scope", "schema_version", "document", "effective_at", "editor", "reason", "parent_id", "created_at"}

func globalSeedJSON() string { return CanonicalPolicyJSON(GlobalPolicySeed()) }

func writeBody(t *testing.T, doc map[string]any, parent *int64, editor string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"document": doc, "parent_revision_id": parent, "editor": editor, "reason": "test"})
	return string(b)
}

func pi64(v int64) *int64 { return &v }

func TestPolicyWrite_CompareAndSwapConflict(t *testing.T) {
	r, mock := policyRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM agent_policy_heads h JOIN agent_policy_revisions r .* FOR UPDATE OF h`).
		WillReturnRows(sqlmock.NewRows([]string{"revision_id", "document"}).AddRow(7, globalSeedJSON()))
	mock.ExpectRollback()
	doc := GlobalPolicySeed()
	doc["touch_cap_per_person_per_day"] = float64(4)
	rr := policyReq(r, http.MethodPost, "/agent-policy/global", writeBody(t, doc, pi64(6), "editor-b"))
	if rr.Code != http.StatusConflict {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if out["current_revision_id"] != float64(7) {
		t.Fatalf("409 must name the winning revision: %v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyWrite_FirstRevisionRaceLoses(t *testing.T) {
	r, mock := policyRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE OF h`).WillReturnRows(sqlmock.NewRows([]string{"revision_id", "document"}))
	mock.ExpectQuery(`INSERT INTO agent_policy_revisions`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	mock.ExpectExec(`INSERT INTO agent_policy_heads .* ON CONFLICT \(org_id, scope\) DO NOTHING`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	rr := policyReq(r, http.MethodPost, "/agent-policy/global", writeBody(t, GlobalPolicySeed(), nil, "editor-a"))
	if rr.Code != http.StatusConflict {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyWrite_InvalidNeverInserts(t *testing.T) {
	r, mock := policyRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE OF h`).WillReturnRows(sqlmock.NewRows([]string{"revision_id", "document"}).AddRow(7, globalSeedJSON()))
	mock.ExpectRollback() // no INSERT expected: sqlmock fails the test if one is issued
	doc := GlobalPolicySeed()
	doc["touch_cap_gmail"] = 2.5
	doc["typo_key"] = true
	rr := policyReq(r, http.MethodPost, "/agent-policy/global", writeBody(t, doc, pi64(7), "editor-a"))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "typo_key: unknown key") ||
		!strings.Contains(rr.Body.String(), "touch_cap_gmail: must be an integer") {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyWrite_OKAndSessionIsTheEditor(t *testing.T) {
	r, mock := policyRouter(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	doc := GlobalPolicySeed()
	doc["touch_cap_per_person_per_day"] = float64(4)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE OF h`).WillReturnRows(sqlmock.NewRows([]string{"revision_id", "document"}).AddRow(7, globalSeedJSON()))
	mock.ExpectQuery(`INSERT INTO agent_policy_revisions`).
		WithArgs(sqlmock.AnyArg(), "global", PolicySchemaVersion, CanonicalPolicyJSON(doc), "op@example.com", "test", int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(8))
	mock.ExpectExec(`UPDATE agent_policy_heads SET revision_id = \$3`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM agent_policy_revisions r WHERE r.id = \$1`).WillReturnRows(sqlmock.NewRows(policyRevColNames).
		AddRow(8, "global", 1, CanonicalPolicyJSON(doc), now, "op@example.com", "test", 7, now))
	mock.ExpectCommit()
	ctx := context.WithValue(context.Background(), UserContextKey{}, &UserContext{Email: "op@example.com"})
	rr := policyReq(r, http.MethodPost, "/agent-policy/global", writeBody(t, doc, pi64(7), "someone-else"), ctx)
	if rr.Code != http.StatusCreated {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	var p PolicyRevision
	_ = json.Unmarshal(rr.Body.Bytes(), &p)
	if p.ID != 8 || p.DocSHA256 != PolicyDocSHA256(doc) || p.Editor != "op@example.com" {
		t.Fatalf("revision %+v", p)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyRollback_WritesANewRevisionCopyingTheOld(t *testing.T) {
	r, mock := policyRouter(t)
	now := time.Now()
	old := GlobalPolicySeed()
	cur := GlobalPolicySeed()
	cur["touch_cap_per_person_per_day"] = float64(4)
	mock.ExpectQuery(`FROM agent_policy_revisions r WHERE r.org_id = \$1 AND r.scope = \$2 AND r.id = \$3`).
		WillReturnRows(sqlmock.NewRows(policyRevColNames).AddRow(3, "global", 1, CanonicalPolicyJSON(old), now, "seed", "seed", nil, now))
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE OF h`).WillReturnRows(sqlmock.NewRows([]string{"revision_id", "document"}).AddRow(9, CanonicalPolicyJSON(cur)))
	mock.ExpectQuery(`INSERT INTO agent_policy_revisions`).
		WithArgs(sqlmock.AnyArg(), "global", PolicySchemaVersion, CanonicalPolicyJSON(old), "lead", "rollback to revision 3: test", int64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(10))
	mock.ExpectExec(`UPDATE agent_policy_heads`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`WHERE r.id = \$1`).WillReturnRows(sqlmock.NewRows(policyRevColNames).
		AddRow(10, "global", 1, CanonicalPolicyJSON(old), now, "lead", "rollback to revision 3: test", 9, now))
	mock.ExpectCommit()
	rr := policyReq(r, http.MethodPost, "/agent-policy/global/rollback",
		`{"to_revision_id":3,"parent_revision_id":9,"editor":"lead","reason":"test"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyPin_RevisionGlobalAndLaneMode(t *testing.T) {
	r, mock := policyRouter(t)
	now := time.Now()
	doc := loadMandateFixture(t)
	mock.ExpectQuery(`FROM agent_policy_heads h JOIN agent_policy_revisions r`).WithArgs(sqlmock.AnyArg(), "pipeline").
		WillReturnRows(sqlmock.NewRows(policyRevColNames).AddRow(2, "pipeline", 1, CanonicalPolicyJSON(doc), now, "seed", "seed", nil, now))
	mock.ExpectQuery(`FROM agent_policy_heads h JOIN agent_policy_revisions r`).WithArgs(sqlmock.AnyArg(), "global").
		WillReturnRows(sqlmock.NewRows(policyRevColNames).AddRow(1, "global", 1, globalSeedJSON(), now, "seed", "seed", nil, now))
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).WithArgs(sqlmock.AnyArg(), "pipeline_agent").
		WillReturnRows(sqlmock.NewRows([]string{"lane", "mode", "updated_by", "reason", "updated_at"}).AddRow("pipeline_agent", "live", "seed", "seed", "2026-11-27T00:00:00Z"))
	rr := policyReq(r, http.MethodGet, "/agent-policy/pipeline/pin?lane=pipeline_agent", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	var out struct {
		Revision PolicyRevision  `json:"revision"`
		Global   PolicyRevision  `json:"global"`
		LaneMode *policyLaneMode `json:"lane_mode"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if out.Revision.ID != 2 || out.Global.ID != 1 || out.LaneMode == nil || out.LaneMode.Mode != "live" || out.Revision.DocSHA256 != PolicyDocSHA256(doc) {
		t.Fatalf("pin %+v", out)
	}
}

func TestPolicy_UnknownScopeAndNoRevision(t *testing.T) {
	r, mock := policyRouter(t)
	if rr := policyReq(r, http.MethodGet, "/agent-policy/nope", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown scope HTTP %d", rr.Code)
	}
	mock.ExpectQuery(`FROM agent_policy_heads`).WillReturnRows(sqlmock.NewRows(policyRevColNames))
	if rr := policyReq(r, http.MethodGet, "/agent-policy/pipeline", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("no revision HTTP %d", rr.Code)
	}
	rr := policyReq(r, http.MethodGet, "/agent-policy/registry?scope=global", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "touch_cap_per_person_per_day") || strings.Contains(rr.Body.String(), "ladder.days") {
		t.Fatalf("registry %d %s", rr.Code, rr.Body)
	}
}

func TestPolicyWrite_EditorAndReasonRequired(t *testing.T) {
	r, _ := policyRouter(t)
	rr := policyReq(r, http.MethodPost, "/agent-policy/global", `{"document":{},"editor":"","reason":""}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("HTTP %d", rr.Code)
	}
	rr = policyReq(r, http.MethodPost, "/agent-policy/global", `{"document":{},"editor":"a","reason":"b","sneaky":1}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown body field accepted: HTTP %d", rr.Code)
	}
}
