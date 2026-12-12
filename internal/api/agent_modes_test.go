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

const agentModeTestOrg = "00000000-0000-0000-0000-000000000001"

func agentModeRouter(t *testing.T) (*chi.Mux, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	t.Setenv("ADMIN_API_KEY", agentModeTestKey)
	svc := NewAgentModeService(db)
	svc.now = func() time.Time { return time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	NewWarmupAgentService().WithModes(svc).RegisterRoutes(r) // the production mount: /agents/modes
	return r, mock
}

const agentModeTestKey = "test-admin-key"

// agentModeReq sends the request with the admin key (the only way a PUT is allowed); agentModeReqKey picks the key.
func agentModeReq(r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	return agentModeReqKey(r, method, path, body, agentModeTestKey)
}

func agentModeReqKey(r http.Handler, method, path, body, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Organization-ID", agentModeTestOrg)
	if key != "" {
		req.Header.Set("X-Admin-Key", key)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

var agentModeCols = []string{"lane", "mode", "description", "updated_by", "reason", "updated_at"}

func TestAgentModes_GetOne(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).WithArgs(sqlmock.AnyArg(), "seslane").
		WillReturnRows(sqlmock.NewRows(agentModeCols).AddRow("seslane", "shadow", "SES", "seed", "seeded", "2026-11-25T00:00:00Z"))
	rr := agentModeReq(r, http.MethodGet, "/agents/modes/seslane", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	var m agentLaneMode
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	if m.Mode != "shadow" || m.Lane != "seslane" {
		t.Fatalf("got %+v", m)
	}
}

func TestAgentModes_UnknownLaneIs404(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectQuery(`FROM agent_lane_modes`).WillReturnRows(sqlmock.NewRows(agentModeCols))
	if rr := agentModeReq(r, http.MethodGet, "/agents/modes/nope", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rr.Code)
	}
}

func TestAgentModes_List(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 ORDER BY lane`).
		WillReturnRows(sqlmock.NewRows(agentModeCols).
			AddRow("mk_lanes", "shadow", "", "seed", "", "x").AddRow("seslane", "live", "", "op", "go", "y"))
	rr := agentModeReq(r, http.MethodGet, "/agents/modes", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"seslane"`) {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
}

// The set writes the row AND one audit line (who, from, to, why, when) in ONE transaction.
func TestAgentModes_SetWritesRowAndAudit(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2 FOR UPDATE`).
		WithArgs(sqlmock.AnyArg(), "seslane").WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("shadow"))
	mock.ExpectExec(`UPDATE agent_lane_modes SET mode = \$3`).WithArgs(sqlmock.AnyArg(), "seslane", "live", "operator", "go 11-27").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).
		WithArgs(sqlmock.AnyArg(), "2026-11-26T07:00:00Z", "decision", "ok", "", "mode seslane: shadow -> live (operator)",
			sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).
		WillReturnRows(sqlmock.NewRows(agentModeCols).AddRow("seslane", "live", "", "operator", "go 11-27", "z"))
	mock.ExpectCommit()
	rr := agentModeReq(r, http.MethodPut, "/agents/modes/seslane", `{"mode":"live","by":"operator","reason":"go 11-27"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative controls: a bad mode, a missing who/why, an unknown field, a bad lane and an unseeded lane never write.
func TestAgentModes_SetRefusals(t *testing.T) {
	for _, c := range []struct{ path, body string }{
		{"/agents/modes/seslane", `{"mode":"on","by":"op","reason":"x"}`},
		{"/agents/modes/seslane", `{"mode":"live","by":"","reason":"x"}`},
		{"/agents/modes/seslane", `{"mode":"live","by":"op","reason":""}`},
		{"/agents/modes/seslane", `{"mode":"live","by":"op","reason":"x","extra":1}`},
		{"/agents/modes/BAD-LANE", `{"mode":"live","by":"op","reason":"x"}`},
	} {
		r, mock := agentModeRouter(t)
		if rr := agentModeReq(r, http.MethodPut, c.path, c.body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s %s: want 400, got %d", c.path, c.body, rr.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WillReturnRows(sqlmock.NewRows([]string{"mode"}))
	mock.ExpectRollback()
	if rr := agentModeReq(r, http.MethodPut, "/agents/modes/new_lane", `{"mode":"live","by":"op","reason":"x"}`); rr.Code != http.StatusNotFound {
		t.Errorf("unseeded lane: want 404, got %d", rr.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Ruling 2026-11-25: PUT is X-Admin-Key only. A session (no key), a wrong key, and an unset ADMIN_API_KEY all get 403
// and never touch the database; GET still works without the key.
func TestAgentModes_SetNeedsAdminKey(t *testing.T) {
	body := `{"mode":"live","by":"op","reason":"x"}`
	for _, key := range []string{"", "wrong-key"} {
		r, mock := agentModeRouter(t)
		if rr := agentModeReqKey(r, http.MethodPut, "/agents/modes/seslane", body, key); rr.Code != http.StatusForbidden {
			t.Errorf("key %q: want 403, got %d %s", key, rr.Code, rr.Body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
	r, mock := agentModeRouter(t)
	t.Setenv("ADMIN_API_KEY", "") // closed by default: no server key authorizes nobody, even a request carrying one
	if rr := agentModeReqKey(r, http.MethodPut, "/agents/modes/seslane", body, agentModeTestKey); rr.Code != http.StatusForbidden {
		t.Errorf("unset ADMIN_API_KEY: want 403, got %d", rr.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestAgentModes_GetNeedsNoAdminKey(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).
		WillReturnRows(sqlmock.NewRows(agentModeCols).AddRow("seslane", "shadow", "", "seed", "", "z"))
	if rr := agentModeReqKey(r, http.MethodGet, "/agents/modes/seslane", "", ""); rr.Code != http.StatusOK {
		t.Fatalf("GET without key: want 200, got %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Without the admission gate installed (no Redis at boot), touch_cap → live is refused (409) and never touches the
// database; touch_cap → shadow and other lanes → live still go through.
func TestAgentModes_TouchCapLiveRefused(t *testing.T) {
	gateInstalledForTest(t, false)
	r, mock := agentModeRouter(t)
	rr := agentModeReq(r, http.MethodPut, "/agents/modes/touch_cap", `{"mode":"live","by":"op","reason":"x"}`)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "admission gate is not armed") {
		t.Fatalf("touch_cap live: want 409 with the reason, got %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a refused flip must not touch the database: %v", err)
	}
	// Negative control: shadow is accepted and written.
	r, mock = agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("shadow"))
	mock.ExpectExec(`UPDATE agent_lane_modes SET mode = \$3`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).
		WillReturnRows(sqlmock.NewRows(agentModeCols).AddRow("touch_cap", "shadow", "", "op", "x", "z"))
	mock.ExpectCommit()
	if rr := agentModeReq(r, http.MethodPut, "/agents/modes/touch_cap", `{"mode":"shadow","by":"op","reason":"x"}`); rr.Code != http.StatusOK {
		t.Fatalf("touch_cap shadow: want 200, got %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// With the gate installed, touch_cap → live is written like any other lane.
func TestAgentModes_TouchCapLiveAcceptedWithGate(t *testing.T) {
	gateInstalledForTest(t, true)
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("shadow"))
	mock.ExpectExec(`UPDATE agent_lane_modes SET mode = \$3`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(`FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).
		WillReturnRows(sqlmock.NewRows(agentModeCols).AddRow("touch_cap", "live", "", "op", "x", "z"))
	mock.ExpectCommit()
	if rr := agentModeReq(r, http.MethodPut, "/agents/modes/touch_cap", `{"mode":"live","by":"op","reason":"x"}`); rr.Code != http.StatusOK {
		t.Fatalf("touch_cap live with gate: want 200, got %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func gateInstalledForTest(t *testing.T, on bool) {
	prev := touchCapGateArmed
	touchCapGateArmed = func(context.Context) (bool, string) { return on, "test" }
	t.Cleanup(func() { touchCapGateArmed = prev })
}

func TestTouchCapSelfTestEndpointValidatesAndReports(t *testing.T) {
	old := touchCapSelfTest
	defer func() { touchCapSelfTest = old }()
	touchCapSelfTest = func(_ context.Context, n, c int) ([]bool, error) {
		out := make([]bool, n)
		for i := range out {
			out[i] = i < c
		}
		return out, nil
	}
	s := &AgentModeService{}
	for body, want := range map[string]int{`{"n":7,"cap":5}`: 200, `{"n":0,"cap":5}`: 400, `{"n":7,"cap":40}`: 400} {
		rr := httptest.NewRecorder()
		s.handleTouchCapSelfTest(rr, httptest.NewRequest("POST", "/touch-cap/selftest", strings.NewReader(body)))
		if rr.Code != want {
			t.Fatalf("%s: got %d want %d", body, rr.Code, want)
		}
		if want == 200 && !strings.Contains(rr.Body.String(), `"admitted":5`) {
			t.Fatalf("body %s", rr.Body.String())
		}
	}
}
