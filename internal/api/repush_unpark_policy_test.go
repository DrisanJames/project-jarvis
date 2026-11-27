package api

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestRepushUnpark_SetWritesAndAudits(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT daily_max FROM partner_repush_unpark_policy WHERE org_id = \$1::uuid FOR UPDATE`).
		WillReturnRows(sqlmock.NewRows([]string{"m"}).AddRow(1000))
	mock.ExpectExec(`INSERT INTO partner_repush_unpark_policy`).WithArgs(sqlmock.AnyArg(), int64(250), "operator", "slow release").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "decision", "ok", "", "repush un-park daily_max: 1000 -> 250 (operator)", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	rr := agentModeReq(r, http.MethodPut, "/agents/repush-unpark/policy", `{"daily_max":250,"by":"operator","reason":"slow release"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative controls: no key 403; missing / negative / huge max, no who-why,
// unknown field 400; none touch the DB.
func TestRepushUnpark_SetRefusals(t *testing.T) {
	r, mock := agentModeRouter(t)
	if rr := agentModeReqKey(r, http.MethodPut, "/agents/repush-unpark/policy", `{"daily_max":5,"by":"o","reason":"x"}`, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("no key: want 403, got %d", rr.Code)
	}
	for _, b := range []string{`{"by":"o","reason":"x"}`, `{"daily_max":-1,"by":"o","reason":"x"}`,
		`{"daily_max":2000000,"by":"o","reason":"x"}`, `{"daily_max":5,"by":"","reason":"x"}`, `{"daily_max":5,"by":"o","reason":"x","z":1}`} {
		if rr := agentModeReq(r, http.MethodPut, "/agents/repush-unpark/policy", b); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d", b, rr.Code)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRepushUnpark_Get(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectQuery(`FROM partner_repush_unpark_policy`).
		WillReturnRows(sqlmock.NewRows([]string{"max", "by", "why", "rel", "mode"}).AddRow(1000, "seed", "x", 37, "shadow"))
	rr := agentModeReq(r, http.MethodGet, "/agents/repush-unpark/policy", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"daily_max":1000`) || !strings.Contains(rr.Body.String(), `"released_today":37`) {
		t.Fatalf("GET: %d %s", rr.Code, rr.Body)
	}
	_ = sql.ErrNoRows
}
