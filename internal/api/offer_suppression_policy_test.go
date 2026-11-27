package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ignite/sparkpost-monitor/internal/worker"
)

const policyTestOffer = "44444444-0000-0000-0000-000000000001"

// PUT writes the row and the audit line in one TX, and the next resolve sees it.
func TestOfferPolicy_SetUpsertsAndAudits(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(name, ''\) FROM mailing_offers WHERE id = \$1::uuid`).WithArgs(policyTestOffer).
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("Ethos CPM"))
	mock.ExpectQuery(`FROM mailing_offer_suppression_policy\s+WHERE org_id = \$1::uuid AND offer_id = \$2::uuid FOR UPDATE`).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(`INSERT INTO mailing_offer_suppression_policy`).
		WithArgs(sqlmock.AnyArg(), policyTestOffer, "enforce", 24.0, "operator", "review D7").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).
		WithArgs(sqlmock.AnyArg(), "2026-11-26T07:00:00Z", "decision", "ok", "",
			"offer suppression policy Ethos CPM: lane_default -> enforce (operator)", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	rr := agentModeReq(r, http.MethodPut, "/agents/offer-suppression/policy/"+policyTestOffer,
		`{"mode":"enforce","max_age_hours":24,"by":"operator","reason":"review D7"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative controls: no key → 403; bad mode / bad age / no who-why / unknown
// field / bad id → 400; none touch the DB.
func TestOfferPolicy_SetRefusals(t *testing.T) {
	path := "/agents/offer-suppression/policy/" + policyTestOffer
	r, mock := agentModeRouter(t)
	if rr := agentModeReqKey(r, http.MethodPut, path, `{"mode":"enforce","by":"o","reason":"x"}`, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("no key: want 403, got %d", rr.Code)
	}
	for _, c := range []struct{ path, body string }{
		{path, `{"mode":"block","by":"o","reason":"x"}`},
		{path, `{"mode":"enforce","max_age_hours":0,"by":"o","reason":"x"}`},
		{path, `{"mode":"enforce","max_age_hours":-3,"by":"o","reason":"x"}`},
		{path, `{"mode":"enforce","by":"","reason":"x"}`},
		{path, `{"mode":"enforce","by":"o","reason":"x","extra":1}`},
		{"/agents/offer-suppression/policy/not-a-uuid", `{"mode":"enforce","by":"o","reason":"x"}`},
	} {
		if rr := agentModeReq(r, http.MethodPut, c.path, c.body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s %s: want 400, got %d", c.path, c.body, rr.Code)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// GET lists every offer on the Denver date with mode, verdict and what enforce
// would block. Offer A: no advertiser data under a report row → would block
// (not blocking now). Offer B: fresh data, lane default → ok.
func TestOfferPolicy_ListNextSendDate(t *testing.T) {
	worker.ResetOfferSuppressionGateModeCache()
	t.Cleanup(worker.ResetOfferSuppressionGateModeCache)
	r, mock := agentModeRouter(t)
	mock.MatchExpectationsInOrder(false)
	const a, b = "aaaaaaaa-0000-0000-0000-00000000000a", "bbbbbbbb-0000-0000-0000-00000000000b"
	den, _ := time.LoadLocation("America/Denver")
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, den)
	mock.ExpectQuery(`FROM mailing_campaigns c`).WithArgs(sqlmock.AnyArg(), start, start.AddDate(0, 0, 1)).
		WillReturnRows(sqlmock.NewRows([]string{"o", "n", "r"}).AddRow(a, 4, int64(120000)).AddRow(b, 2, int64(5000)))
	mock.ExpectQuery(`FROM mailing_offer_suppression_policy WHERE`).WithArgs(sqlmock.AnyArg(), a).
		WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("report", nil))
	mock.ExpectQuery(`FROM mailing_offer_suppression_policy WHERE`).WithArgs(sqlmock.AnyArg(), b).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("shadow"))
	cols := []string{"name", "link", "sync", "err", "last", "failed", "running", "recon", "snap", "adv", "dom"}
	mock.ExpectQuery(`FROM mailing_offers o WHERE o.id = \$1::uuid`).WithArgs(a).
		WillReturnRows(sqlmock.NewRows(cols).AddRow("West Capital HELOC", "", false, "", nil, nil, false, nil, "", false, false))
	mock.ExpectQuery(`FROM mailing_offers o WHERE o.id = \$1::uuid`).WithArgs(b).
		WillReturnRows(sqlmock.NewRows(cols).AddRow("Ethos CPM", "", true, "", time.Date(2026, 11, 26, 5, 0, 0, 0, time.UTC), nil, false, nil, "", true, true))

	rr := agentModeReq(r, http.MethodGet, "/agents/offer-suppression/policy?date=2026-11-28", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	var got struct {
		Date   string           `json:"date"`
		Offers []offerPolicyRow `json:"offers"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Date != "2026-11-28" || len(got.Offers) != 2 {
		t.Fatalf("got %+v", got)
	}
	A, B := got.Offers[0], got.Offers[1]
	if A.Verdict != offerCoverageNoData || !A.EnforceWouldBlock || A.WouldBlockRecips != 120000 || A.Blocking || A.Mode != "report" || A.ModeSource != "offer" {
		t.Fatalf("offer A: %+v", A)
	}
	if B.Verdict != offerCoverageOK || B.EnforceWouldBlock || B.WouldBlockCampaigns != 0 || !B.HasAdvertiserRows || !B.HasDomainList || B.ModeSource != "lane_default" {
		t.Fatalf("offer B: %+v", B)
	}
}
