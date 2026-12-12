package api

// Cross-brand touch cap — the write side (operator 2026-11-26: "five touches per person per day across all brands";
// "Yes cap. I believe this will help with deliverability").
//
// The DECISION is the agent's (agents/seslane/shadow.py cap_person: 1 newsletter + 4 offers, CPM first, then $/1k for
// the person's provider; Gmail 2). This file only applies it to a FINALISED plan, so it holds for every program that
// mails through mailing_campaign_plan_recipients:
//
//	POST /api/mailing/agents/touch-cap/apply   {"campaign_id","subscriber_ids":[...],"by","reason"}
//	     selected -> touch_capped, reserve -> touch_capped_rsv, for those people in that campaign only. The wave
//	     enqueue claims status IN ('selected','reserve') only (pmta_wave_dispatcher.go), so a capped row is never
//	     queued; a wave whose rows ran out completes short exactly as it does for rows skipped at enqueue.
//	     REFUSED (409) unless agent_lane_modes touch_cap = 'live' for the org — the database flag is the switch.
//	POST /api/mailing/agents/touch-cap/revert  {"campaign_ids":[...],"subscriber_ids":[...]?,"by","reason"}
//	     touch_capped -> selected, touch_capped_rsv -> reserve (all of those campaigns, or only the given people).
//	     Always allowed: turning the lane off must be able to undo.
//
// X-Admin-Key only (agentModeAdminOnly), org-scoped through mailing_campaigns.organization_id, one audit line per call
// to data_pipeline_agent_log. Rows already queued/sent are never touched (status filter). A pre-dispatch rebind carries
// the caps to the sibling (predispatch_refresh.go predispatchSwap), so a refreshed cell keeps them.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	touchCapLane       = "touch_cap"
	touchCapMaxIDs     = 50_000
	touchCapStatus     = "touch_capped"
	touchCapStatusRsv  = "touch_capped_rsv"
	touchCapAuditAgent = "touch-cap"
)

type touchCapApplyRequest struct {
	CampaignID    string   `json:"campaign_id"`
	SubscriberIDs []string `json:"subscriber_ids"`
	By            string   `json:"by"`
	Reason        string   `json:"reason"`
}

type touchCapRevertRequest struct {
	CampaignIDs   []string `json:"campaign_ids"`
	SubscriberIDs []string `json:"subscriber_ids"`
	By            string   `json:"by"`
	Reason        string   `json:"reason"`
}

func (s *AgentModeService) touchCapRoutes(r chi.Router) {
	r.With(agentModeAdminOnly).Post("/touch-cap/apply", s.handleTouchCapApply)
	r.With(agentModeAdminOnly).Post("/touch-cap/revert", s.handleTouchCapRevert)
	r.With(agentModeAdminOnly).Post("/touch-cap/selftest", s.handleTouchCapSelfTest)
}

// handleTouchCapSelfTest: POST /touch-cap/selftest {"n":7,"cap":5} — runs the production claim script on the live Redis
// under a throw-away namespace (one synthetic person, n synthetic campaigns), deletes the keys, returns the verdicts.
// Touches no subscriber, plan row or real key. The prod proof of the gate (operator 2026-12-12).
func (s *AgentModeService) handleTouchCapSelfTest(w http.ResponseWriter, r *http.Request) {
	var body struct{ N, Cap int }
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body)
	if body.N < 1 || body.N > 20 || body.Cap < 1 || body.Cap > 12 {
		respondJSON(w, http.StatusBadRequest, map[string]any{"error": "n must be 1..20 and cap 1..12"})
		return
	}
	got, err := touchCapSelfTest(r.Context(), body.N, body.Cap)
	admitted := 0
	for _, ok := range got {
		if ok {
			admitted++
		}
	}
	out := map[string]any{"n": body.N, "cap": body.Cap, "verdicts": got, "admitted": admitted, "denied": len(got) - admitted}
	if err != nil {
		out["error"] = err.Error()
		respondJSON(w, http.StatusServiceUnavailable, out)
		return
	}
	respondJSON(w, http.StatusOK, out)
}

// touchCapUUIDs validates every id; returns the first bad one.
func touchCapUUIDs(ids []string) ([]string, string) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		u, err := uuid.Parse(strings.TrimSpace(id))
		if err != nil {
			return nil, id
		}
		out = append(out, u.String())
	}
	return out, ""
}

func touchCapDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		respondError(w, http.StatusBadRequest, "unreadable body: "+err.Error())
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		respondError(w, http.StatusBadRequest, "bad body: "+err.Error())
		return false
	}
	return true
}

func touchCapWho(by, reason string) (string, string, string) {
	by, reason = strings.TrimSpace(by), strings.TrimSpace(reason)
	if by == "" || reason == "" || len(by) > 64 || len(reason) > agentModeMaxText {
		return "", "", fmt.Sprintf("by (<=64) and reason (<=%d) are required", agentModeMaxText)
	}
	return by, reason, ""
}

func (s *AgentModeService) handleTouchCapApply(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return
	}
	var req touchCapApplyRequest
	if !touchCapDecode(w, r, &req) {
		return
	}
	by, reason, msg := touchCapWho(req.By, req.Reason)
	if msg != "" {
		respondError(w, http.StatusBadRequest, msg)
		return
	}
	cid, err := uuid.Parse(strings.TrimSpace(req.CampaignID))
	if err != nil {
		respondError(w, http.StatusBadRequest, "campaign_id must be a uuid")
		return
	}
	if len(req.SubscriberIDs) == 0 || len(req.SubscriberIDs) > touchCapMaxIDs {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("subscriber_ids: 1..%d required", touchCapMaxIDs))
		return
	}
	subs, bad := touchCapUUIDs(req.SubscriberIDs)
	if bad != "" {
		respondError(w, http.StatusBadRequest, "subscriber_ids: not a uuid: "+bad)
		return
	}
	// Without the atomic admission gate the live cap is refused (agentModeLiveRefused): a row set live by
	// hand-written SQL must not reach the apply either.
	if why, refused := agentModeLiveRefused(r.Context(), touchCapLane); refused {
		respondError(w, http.StatusConflict, why+" — nothing applied")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below on success
	var mode string
	err = tx.QueryRowContext(ctx, `SELECT mode FROM agent_lane_modes WHERE org_id = $1 AND lane = $2`, org, touchCapLane).Scan(&mode)
	if err != nil || mode != "live" {
		if err == nil {
			err = fmt.Errorf("mode %s", mode)
		}
		respondError(w, http.StatusConflict, "touch_cap lane is not live ("+err.Error()+") — nothing applied")
		return
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE mailing_campaign_plan_recipients pr
		   SET status = CASE pr.status WHEN 'reserve' THEN '`+touchCapStatusRsv+`' ELSE '`+touchCapStatus+`' END
		  FROM mailing_campaigns c
		 WHERE c.id = pr.campaign_id AND c.organization_id = $1 AND pr.campaign_id = $2
		   AND pr.subscriber_id = ANY($3::uuid[]) AND pr.status IN ('selected','reserve')`, org, cid, pq.Array(subs))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_apply_failed: "+err.Error())
		return
	}
	n, _ := res.RowsAffected()
	if !s.touchCapAudit(ctx, w, tx, org, "apply", fmt.Sprintf("touch cap %s: %d of %d people capped (%s)", cid, n, len(subs), by),
		map[string]any{"campaign_id": cid.String(), "requested": len(subs), "capped": n, "by": by, "why": reason}) {
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_commit_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"campaign_id": cid.String(), "requested": len(subs), "capped": n})
}

func (s *AgentModeService) handleTouchCapRevert(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return
	}
	var req touchCapRevertRequest
	if !touchCapDecode(w, r, &req) {
		return
	}
	by, reason, msg := touchCapWho(req.By, req.Reason)
	if msg != "" {
		respondError(w, http.StatusBadRequest, msg)
		return
	}
	if len(req.CampaignIDs) == 0 || len(req.CampaignIDs) > 5000 || len(req.SubscriberIDs) > touchCapMaxIDs {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("campaign_ids: 1..5000; subscriber_ids: <= %d", touchCapMaxIDs))
		return
	}
	cids, bad := touchCapUUIDs(req.CampaignIDs)
	if bad == "" && len(req.SubscriberIDs) > 0 && len(req.CampaignIDs) != 1 {
		respondError(w, http.StatusBadRequest, "subscriber_ids need exactly one campaign_id")
		return
	}
	subs, bad2 := touchCapUUIDs(req.SubscriberIDs)
	if bad != "" || bad2 != "" {
		respondError(w, http.StatusBadRequest, "not a uuid: "+bad+bad2)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below on success
	q := `
		UPDATE mailing_campaign_plan_recipients pr
		   SET status = CASE pr.status WHEN '` + touchCapStatusRsv + `' THEN 'reserve' ELSE 'selected' END
		  FROM mailing_campaigns c
		 WHERE c.id = pr.campaign_id AND c.organization_id = $1 AND pr.campaign_id = ANY($2::uuid[])
		   AND pr.status IN ('` + touchCapStatus + `','` + touchCapStatusRsv + `')`
	args := []any{org, pq.Array(cids)}
	if len(subs) > 0 {
		q += ` AND pr.subscriber_id = ANY($3::uuid[])`
		args = append(args, pq.Array(subs))
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_revert_failed: "+err.Error())
		return
	}
	n, _ := res.RowsAffected()
	if !s.touchCapAudit(ctx, w, tx, org, "revert", fmt.Sprintf("touch cap revert: %d rows on %d campaigns (%s)", n, len(cids), by),
		map[string]any{"campaign_ids": len(cids), "subscriber_ids": len(subs), "restored": n, "by": by, "why": reason}) {
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_commit_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"campaigns": len(cids), "restored": n})
}

// touchCapAudit writes the one audit line inside the caller's transaction; false = the response was written.
func (s *AgentModeService) touchCapAudit(ctx context.Context, w http.ResponseWriter, tx *sql.Tx, org uuid.UUID,
	verb, title string, body map[string]any) bool {
	now := s.now().UTC()
	body["agent"], body["action"], body["at"] = touchCapAuditAgent, verb, now.Format(time.RFC3339)
	raw, _ := json.Marshal(body)
	if _, err := tx.ExecContext(ctx, dataPipelineAgentInsert, org, now.Format(time.RFC3339), "decision", "ok", "",
		title, string(raw)); err != nil {
		respondError(w, http.StatusInternalServerError, "touch_cap_audit_failed: "+err.Error())
		return false
	}
	return true
}
