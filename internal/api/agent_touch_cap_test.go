package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	tcCampaign = "11111111-1111-1111-1111-111111111111"
	tcSub1     = "22222222-2222-2222-2222-222222222222"
	tcSub2     = "33333333-3333-3333-3333-333333333333"
)

func tcApplyBody() string {
	return `{"campaign_id":"` + tcCampaign + `","subscriber_ids":["` + tcSub1 + `","` + tcSub2 + `"],"by":"seslane.shadow","reason":"5/day"}`
}

func TestTouchCapApply_LiveCapsSelectedAndReserveOnly(t *testing.T) {
	allowTouchCapLiveForTest(t)
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes WHERE org_id = \$1 AND lane = \$2`).
		WithArgs(sqlmock.AnyArg(), "touch_cap").WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("live"))
	mock.ExpectExec(`UPDATE mailing_campaign_plan_recipients pr\s+SET status = CASE pr.status WHEN 'reserve' THEN 'touch_capped_rsv' ELSE 'touch_capped' END.*c.organization_id = \$1 AND pr.campaign_id = \$2.*pr.status IN \('selected','reserve'\)`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	rr := agentModeReq(r, http.MethodPost, "/agents/touch-cap/apply", tcApplyBody())
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"capped":2`) {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative control: the database flag is the switch — a shadow lane (or a missing row) applies NOTHING.
func TestTouchCapApply_ShadowRefusesAndWritesNothing(t *testing.T) {
	allowTouchCapLiveForTest(t) // exercise the lane-row check behind this build's refusal
	for name, rows := range map[string]*sqlmock.Rows{
		"shadow": sqlmock.NewRows([]string{"mode"}).AddRow("shadow"),
		"no row": sqlmock.NewRows([]string{"mode"}),
	} {
		t.Run(name, func(t *testing.T) {
			r, mock := agentModeRouter(t)
			mock.ExpectBegin()
			mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnRows(rows)
			mock.ExpectRollback()
			rr := agentModeReq(r, http.MethodPost, "/agents/touch-cap/apply", tcApplyBody())
			if rr.Code != http.StatusConflict {
				t.Fatalf("want 409, got %d %s", rr.Code, rr.Body)
			}
			if err := mock.ExpectationsWereMet(); err != nil { // no UPDATE was issued
				t.Fatal(err)
			}
		})
	}
}

func TestTouchCapApply_AdminKeyAndValidation(t *testing.T) {
	r, mock := agentModeRouter(t)
	if rr := agentModeReqKey(r, http.MethodPost, "/agents/touch-cap/apply", tcApplyBody(), ""); rr.Code != http.StatusForbidden {
		t.Fatalf("no key: want 403, got %d", rr.Code)
	}
	for _, body := range []string{
		`{"campaign_id":"x","subscriber_ids":["` + tcSub1 + `"],"by":"a","reason":"b"}`,
		`{"campaign_id":"` + tcCampaign + `","subscriber_ids":[],"by":"a","reason":"b"}`,
		`{"campaign_id":"` + tcCampaign + `","subscriber_ids":["nope"],"by":"a","reason":"b"}`,
		`{"campaign_id":"` + tcCampaign + `","subscriber_ids":["` + tcSub1 + `"],"by":"","reason":"b"}`,
		`{"campaign_id":"` + tcCampaign + `","subscriber_ids":["` + tcSub1 + `"],"by":"a","reason":"b","extra":1}`,
	} {
		if rr := agentModeReq(r, http.MethodPost, "/agents/touch-cap/apply", body); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d %s", body, rr.Code, rr.Body)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil { // validation never reaches the database
		t.Fatal(err)
	}
}

func TestTouchCapRevert_RestoresRegardlessOfMode(t *testing.T) {
	r, mock := agentModeRouter(t)
	mock.ExpectBegin()
	mock.ExpectExec(`SET status = CASE pr.status WHEN 'touch_capped_rsv' THEN 'reserve' ELSE 'selected' END.*pr.campaign_id = ANY\(\$2::uuid\[\]\)\s+AND pr.status IN \('touch_capped','touch_capped_rsv'\) AND pr.subscriber_id = ANY\(\$3::uuid\[\]\)`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO data_pipeline_agent_log`).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	rr := agentModeReq(r, http.MethodPost, "/agents/touch-cap/revert",
		`{"campaign_ids":["`+tcCampaign+`"],"subscriber_ids":["`+tcSub1+`"],"by":"operator","reason":"off"}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"restored":1`) {
		t.Fatalf("HTTP %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	// people without exactly one campaign is ambiguous -> 400, nothing touched
	rr = agentModeReq(r, http.MethodPost, "/agents/touch-cap/revert",
		`{"campaign_ids":["`+tcCampaign+`","`+tcSub2+`"],"subscriber_ids":["`+tcSub1+`"],"by":"operator","reason":"off"}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

// The pre-dispatch rebind must carry the caps to the sibling, inside the swap transaction, and a carry failure must
// abort the swap (the original, which carries the caps, mails).
func TestPredispatchSwapCarriesTouchCap(t *testing.T) {
	orig, sib := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	for _, fail := range []bool{false, true} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		s := &PMTACampaignService{db: db}
		d := predispatchDeps{now: func() time.Time { return time.Date(2026, 11, 27, 7, 0, 0, 0, time.UTC) }}
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT count\(\*\) FROM mailing_campaign_queue WHERE campaign_id = \$1`).WithArgs(orig).
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
		mock.ExpectExec(`UPDATE mailing_campaigns SET status = 'cancelled'`).WithArgs(orig).WillReturnResult(sqlmock.NewResult(0, 1))
		// o.isp_plan_id IN (...isp_plans...) is pinned: it is what lets the (isp_plan_id, status) index answer
		// "no capped rows" in shadow without heap-reading the whole cell (10.1 s -> 96 ms measured 2026-11-27).
		carry := mock.ExpectExec(`UPDATE mailing_campaign_plan_recipients sib.*o.isp_plan_id IN \(SELECT ip.id FROM mailing_campaign_isp_plans ip WHERE ip.campaign_id = \$1::uuid\)\s+AND o.campaign_id = \$1::uuid AND o.status IN \('touch_capped','touch_capped_rsv'\).*sib.campaign_id = \$2::uuid`).
			WithArgs(orig, sib)
		if fail {
			carry.WillReturnError(errors.New("boom"))
			mock.ExpectExec(`UPDATE mailing_campaigns SET status = 'cancelled'`).WithArgs(sib).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(`UPDATE mailing_campaign_queue SET status = 'cancelled'`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectRollback()
		} else {
			carry.WillReturnResult(sqlmock.NewResult(0, 7))
			mock.ExpectExec(`UPDATE mailing_campaigns\s+SET name = \$2::text`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			mock.ExpectExec(`INSERT INTO partner_admin_audit_log`).WillReturnResult(sqlmock.NewResult(1, 1))
		}
		err = s.predispatchSwap(context.Background(), d, predispatchCell{ID: orig, Name: "11272026 - HT - NYL"}, sib, 10, nil)
		if fail != (err != nil) {
			t.Fatalf("fail=%v err=%v", fail, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("fail=%v: %v", fail, err)
		}
		db.Close()
	}
}

// allowTouchCapLiveForTest lifts this build's refusal for one test, so the
// apply logic stays covered for the build that adds atomic admission.
func allowTouchCapLiveForTest(t *testing.T) {
	why := agentModeLiveRefused[touchCapLane]
	delete(agentModeLiveRefused, touchCapLane)
	t.Cleanup(func() { agentModeLiveRefused[touchCapLane] = why })
}

// This build: apply refuses even when the lane row reads live (hand-set by SQL).
func TestTouchCapApply_RefusedInThisBuildEvenIfRowLive(t *testing.T) {
	r, mock := agentModeRouter(t)
	rr := agentModeReq(r, http.MethodPost, "/agents/touch-cap/apply",
		`{"campaign_id":"aaaaaaaa-0000-0000-0000-000000000001","subscriber_ids":["bbbbbbbb-0000-0000-0000-000000000001"],"by":"op","reason":"x"}`)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "not atomic") {
		t.Fatalf("want 409 not atomic, got %d %s", rr.Code, rr.Body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
