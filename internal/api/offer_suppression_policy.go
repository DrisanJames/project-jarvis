package api

// Per-offer advertiser-suppression policy, read and set without SQL
// (2026-11-27 external review D7: "settable per offer from the database, no env,
// no deploy; a SQL-free set path; a read listing every offer on the next send
// date"). New file: agent_modes.go owns lane rows (shadow|live), this owns the
// per-offer row (report|enforce + max age) that worker.ResolveOfferSuppressionPolicy
// reads. Mounted on the same /agents route and the same X-Admin-Key write gate.
//
//	GET /api/mailing/agents/offer-suppression/policy[?date=YYYY-MM-DD]
//	    every offer with a campaign scheduled on that Denver date (default
//	    tomorrow): campaigns, recipients, has advertiser rows, last full
//	    refresh + age, mode + where it came from, verdict, and what enforce
//	    would block (campaigns + recipients).
//	PUT /api/mailing/agents/offer-suppression/policy/{offer_id}   (X-Admin-Key)
//	    {"mode":"report|enforce","max_age_hours":24|null,"by":"...","reason":"..."}
//	    upsert + audit row in data_pipeline_agent_log, one TX.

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
	"github.com/google/uuid"
	"github.com/ignite/sparkpost-monitor/internal/worker"
)

const offerPolicyOnDateSQL = `
	SELECT c.offer_id::text, count(*), COALESCE(sum(COALESCE(c.total_recipients, 0)), 0)
	  FROM mailing_campaigns c
	 WHERE c.organization_id = $1::uuid AND c.offer_id IS NOT NULL
	   AND c.scheduled_at >= $2 AND c.scheduled_at < $3
	   AND c.status IN ('draft','finalizing_audience','scheduled','preparing','sending')
	 GROUP BY 1 ORDER BY 3 DESC`

type offerPolicyRow struct {
	OfferID             string     `json:"offer_id"`
	OfferName           string     `json:"offer_name"`
	Campaigns           int        `json:"campaigns"`
	Recipients          int64      `json:"recipients"`
	HasAdvertiserRows   bool       `json:"has_advertiser_rows"`
	HasDomainList       bool       `json:"has_domain_list"`
	SyncEnabled         bool       `json:"sync_enabled"`
	LastFullRefreshAt   *time.Time `json:"last_full_refresh_at"`
	RefreshAgeHours     float64    `json:"refresh_age_hours"` // -1 = never / unknown
	MatchInProgress     bool       `json:"match_in_progress"`
	Mode                string     `json:"mode"` // report | enforce
	ModeSource          string     `json:"mode_source"`
	MaxAgeHours         float64    `json:"max_age_hours"`
	Verdict             string     `json:"verdict"`
	Reason              string     `json:"reason"`
	EnforceWouldBlock   bool       `json:"enforce_would_block"`
	WouldBlockCampaigns int        `json:"would_block_campaigns"`
	WouldBlockRecips    int64      `json:"would_block_recipients"`
	Blocking            bool       `json:"blocking_now"` // mode enforce AND verdict not ok
}

func policyModeName(m worker.OfferSuppressionGateMode) string {
	switch m {
	case worker.OfferGateBlock:
		return "enforce"
	case worker.OfferGateUnknown:
		return "unknown"
	}
	return "report"
}

func (s *AgentModeService) offerPolicyRoutes(r chi.Router) {
	r.Get("/offer-suppression/policy", s.handleOfferPolicyList)
	r.With(agentModeAdminOnly).Put("/offer-suppression/policy/{offer_id}", s.handleOfferPolicySet)
}

func (s *AgentModeService) handleOfferPolicyList(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return
	}
	loc, _ := time.LoadLocation("America/Denver")
	if loc == nil {
		loc = time.UTC
	}
	now := s.now()
	day := now.In(loc).AddDate(0, 0, 1)
	if q := strings.TrimSpace(r.URL.Query().Get("date")); q != "" {
		d, perr := time.ParseInLocation("2006-01-02", q, loc)
		if perr != nil {
			respondError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
			return
		}
		day = d
	}
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 1)
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, offerPolicyOnDateSQL, org, start, end)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "offer_policy_list_failed: "+err.Error())
		return
	}
	var out []offerPolicyRow
	for rows.Next() {
		var o offerPolicyRow
		if err := rows.Scan(&o.OfferID, &o.Campaigns, &o.Recipients); err != nil {
			rows.Close()
			respondError(w, http.StatusInternalServerError, "offer_policy_scan_failed: "+err.Error())
			return
		}
		out = append(out, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		respondError(w, http.StatusInternalServerError, "offer_policy_list_failed: "+err.Error())
		return
	}
	mgr := currentOfferSuppMgr.Load()
	summary := map[string]int{}
	for i := range out {
		o := &out[i]
		pol := worker.ResolveOfferSuppressionPolicy(ctx, s.db, org.String(), o.OfferID)
		o.Mode, o.ModeSource, o.MaxAgeHours = policyModeName(pol.Mode), pol.Source, pol.MaxAgeHours
		f, ferr := worker.LoadOfferCoverageFacts(ctx, s.db, o.OfferID)
		if ferr != nil {
			o.Verdict, o.Reason, o.RefreshAgeHours = "unknown", "coverage read failed: "+ferr.Error(), -1
		} else {
			bloom := mgr != nil && mgr.HasBloom(o.OfferID)
			o.OfferName, o.HasAdvertiserRows, o.HasDomainList, o.SyncEnabled = f.OfferName, f.HasAdvertiserRows, f.HasDomains, f.SyncEnabled
			o.LastFullRefreshAt, o.MatchInProgress = f.LastRefreshedAt, f.MatchInProgress
			o.Verdict, o.Reason, o.RefreshAgeHours = worker.EvaluateOfferCoverage(f, f.HasAdvertiserRows || bloom, pol.MaxAgeHours, now)
		}
		o.EnforceWouldBlock = o.Verdict != offerCoverageOK
		if o.EnforceWouldBlock {
			o.WouldBlockCampaigns, o.WouldBlockRecips = o.Campaigns, o.Recipients
		}
		o.Blocking = o.EnforceWouldBlock && o.Mode == "enforce"
		summary[o.Verdict]++
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"date": start.Format("2006-01-02"), "timezone": "America/Denver", "offers": out, "by_verdict": summary,
		"note": "an address with a suppression row is blocked in every mode; mode only decides what a no_data / partial / stale offer does (report = mails + counted, enforce = refused at plan, skipped at send). recipients = total_recipients on the campaign rows (0 until finalized).",
	})
}

type offerPolicySetRequest struct {
	Mode        string   `json:"mode"`
	MaxAgeHours *float64 `json:"max_age_hours"`
	By          string   `json:"by"`
	Reason      string   `json:"reason"`
}

func (s *AgentModeService) handleOfferPolicySet(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	offerID := chi.URLParam(r, "offer_id")
	if _, err := uuid.Parse(offerID); err != nil {
		respondError(w, http.StatusBadRequest, "offer_id must be a uuid")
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
	var req offerPolicySetRequest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, `body must be {"mode","max_age_hours","by","reason"}: `+err.Error())
		return
	}
	req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
	req.By, req.Reason = strings.TrimSpace(req.By), strings.TrimSpace(req.Reason)
	if req.Mode != "report" && req.Mode != "enforce" {
		respondError(w, http.StatusBadRequest, "mode must be report or enforce")
		return
	}
	if req.MaxAgeHours != nil && (*req.MaxAgeHours <= 0 || *req.MaxAgeHours > 24*90) {
		respondError(w, http.StatusBadRequest, "max_age_hours must be > 0 and <= 2160, or null (age reported, never judged)")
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
		respondError(w, http.StatusInternalServerError, "offer_policy_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below on success
	var name string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(name, '') FROM mailing_offers WHERE id = $1::uuid`, offerID).Scan(&name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			respondError(w, http.StatusNotFound, "no such offer: "+offerID)
			return
		}
		respondError(w, http.StatusInternalServerError, "offer_policy_read_failed: "+err.Error())
		return
	}
	var fromMode sql.NullString
	var fromAge sql.NullFloat64
	err = tx.QueryRowContext(ctx, `SELECT mode, max_age_hours FROM mailing_offer_suppression_policy
		WHERE org_id = $1::uuid AND offer_id = $2::uuid FOR UPDATE`, org, offerID).Scan(&fromMode, &fromAge)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusInternalServerError, "offer_policy_read_failed: "+err.Error())
		return
	}
	var maxAge interface{}
	if req.MaxAgeHours != nil {
		maxAge = *req.MaxAgeHours
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mailing_offer_suppression_policy (org_id, offer_id, mode, max_age_hours, updated_by, reason, updated_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, NOW())
		ON CONFLICT (org_id, offer_id) DO UPDATE SET mode = EXCLUDED.mode, max_age_hours = EXCLUDED.max_age_hours,
			updated_by = EXCLUDED.updated_by, reason = EXCLUDED.reason, updated_at = NOW()`,
		org, offerID, req.Mode, maxAge, req.By, req.Reason); err != nil {
		respondError(w, http.StatusInternalServerError, "offer_policy_write_failed: "+err.Error())
		return
	}
	from := "lane_default"
	if fromMode.Valid {
		from = fromMode.String
	}
	now := s.now().UTC()
	body, _ := json.Marshal(map[string]any{"agent": agentModeAuditAgent, "lane": worker.OfferSuppressionGateLane, "offer_id": offerID,
		"offer_name": name, "from": from, "from_max_age_hours": nullFloat(fromAge), "to": req.Mode, "max_age_hours": req.MaxAgeHours,
		"by": req.By, "why": req.Reason, "at": now.Format(time.RFC3339)})
	if _, err := tx.ExecContext(ctx, dataPipelineAgentInsert, org, now.Format(time.RFC3339), "decision", "ok", "",
		fmt.Sprintf("offer suppression policy %s: %s -> %s (%s)", name, from, req.Mode, req.By), string(body)); err != nil {
		respondError(w, http.StatusInternalServerError, "offer_policy_audit_failed: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "offer_policy_commit_failed: "+err.Error())
		return
	}
	worker.ResetOfferSuppressionGateModeCache() // this task applies it now; other tasks within 30 s
	respondJSON(w, http.StatusOK, map[string]any{"offer_id": offerID, "offer_name": name, "from": from, "mode": req.Mode,
		"max_age_hours": req.MaxAgeHours, "audited": true, "applies": "this task now, every other task within 30 s"})
}

func nullFloat(v sql.NullFloat64) interface{} {
	if v.Valid {
		return v.Float64
	}
	return nil
}
