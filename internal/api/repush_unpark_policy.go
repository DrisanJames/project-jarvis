package api

// Partner re-push un-park BOUND (review 2026-11-27 item 3). The worker
// (internal/worker/partner_slicer.go releaseHeldRepushes) releases at most
// partner_repush_unpark_policy.daily_max held rows per Denver day while lane
// repush_unpark is live. GET reads the bound, today's released count and the
// lane mode; PUT sets daily_max (X-Admin-Key, audited, one transaction).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ignite/sparkpost-monitor/internal/worker"
)

const repushUnparkMaxDaily = 1_000_000

func (s *AgentModeService) repushUnparkRoutes(r chi.Router) {
	r.Get("/repush-unpark/policy", s.handleRepushUnparkGet)
	r.With(agentModeAdminOnly).Put("/repush-unpark/policy", s.handleRepushUnparkSet)
}

func (s *AgentModeService) handleRepushUnparkGet(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var max sql.NullInt64
	var by, why sql.NullString
	var released int64
	var mode sql.NullString
	err = s.db.QueryRowContext(ctx, `
		SELECT (SELECT daily_max FROM partner_repush_unpark_policy WHERE org_id = $1::uuid),
		       (SELECT updated_by FROM partner_repush_unpark_policy WHERE org_id = $1::uuid),
		       (SELECT reason FROM partner_repush_unpark_policy WHERE org_id = $1::uuid),
		       COALESCE((SELECT released FROM partner_repush_unpark_daily WHERE day = (now() AT TIME ZONE 'America/Denver')::date), 0),
		       (SELECT mode FROM agent_lane_modes WHERE org_id = $1::uuid AND lane = $2)`, org, worker.RepushUnparkLane).
		Scan(&max, &by, &why, &released, &mode)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "repush_unpark_read_failed: "+err.Error())
		return
	}
	out := map[string]any{"lane": worker.RepushUnparkLane, "mode": "shadow", "released_today": released,
		"timezone": "America/Denver",
		"note":     "live releases at most daily_max held rows per Denver day; no policy row = nothing released; shadow writes nothing"}
	if mode.Valid {
		out["mode"] = mode.String
	}
	if max.Valid {
		out["daily_max"], out["updated_by"], out["reason"] = max.Int64, by.String, why.String
	} else {
		out["daily_max"] = nil
	}
	respondJSON(w, http.StatusOK, out)
}

type repushUnparkSetRequest struct {
	DailyMax *int64 `json:"daily_max"`
	By       string `json:"by"`
	Reason   string `json:"reason"`
}

func (s *AgentModeService) handleRepushUnparkSet(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		respondError(w, http.StatusBadRequest, "unreadable body: "+err.Error())
		return
	}
	var req repushUnparkSetRequest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, `body must be {"daily_max","by","reason"}: `+err.Error())
		return
	}
	req.By, req.Reason = strings.TrimSpace(req.By), strings.TrimSpace(req.Reason)
	if req.DailyMax == nil || *req.DailyMax < 0 || *req.DailyMax > repushUnparkMaxDaily {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("daily_max must be 0..%d", repushUnparkMaxDaily))
		return
	}
	if req.By == "" || req.Reason == "" || len(req.By) > 64 || len(req.Reason) > agentModeMaxText {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("by (<=64) and reason (<=%d) are required", agentModeMaxText))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "repush_unpark_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below on success
	var from sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT daily_max FROM partner_repush_unpark_policy WHERE org_id = $1::uuid FOR UPDATE`, org).Scan(&from)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusInternalServerError, "repush_unpark_read_failed: "+err.Error())
		return
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO partner_repush_unpark_policy (org_id, daily_max, updated_by, reason, updated_at)
		VALUES ($1::uuid, $2, $3, $4, NOW())
		ON CONFLICT (org_id) DO UPDATE SET daily_max = EXCLUDED.daily_max, updated_by = EXCLUDED.updated_by,
			reason = EXCLUDED.reason, updated_at = NOW()`, org, *req.DailyMax, req.By, req.Reason); err != nil {
		respondError(w, http.StatusInternalServerError, "repush_unpark_write_failed: "+err.Error())
		return
	}
	fromTxt := "none"
	if from.Valid {
		fromTxt = fmt.Sprintf("%d", from.Int64)
	}
	now := s.now().UTC()
	body, _ := json.Marshal(map[string]any{"agent": agentModeAuditAgent, "lane": worker.RepushUnparkLane, "field": "daily_max",
		"from": fromTxt, "to": *req.DailyMax, "by": req.By, "why": req.Reason, "at": now.Format(time.RFC3339)})
	if _, err := tx.ExecContext(ctx, dataPipelineAgentInsert, org, now.Format(time.RFC3339), "decision", "ok", "",
		fmt.Sprintf("repush un-park daily_max: %s -> %d (%s)", fromTxt, *req.DailyMax, req.By), string(body)); err != nil {
		respondError(w, http.StatusInternalServerError, "repush_unpark_audit_failed: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "repush_unpark_commit_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"lane": worker.RepushUnparkLane, "from": fromTxt, "daily_max": *req.DailyMax,
		"audited": true, "applies": "the next re-push transaction on every task"})
}
