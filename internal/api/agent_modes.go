package api

// Lane agent modes — the database flag each lane agent reads at the start of every run (operator 2026-11-25: "It
// should be a database flag we can set. That way when we want to turn it on, we do not need a deployment").
//
//	GET  /api/mailing/agents/modes          every lane's row for the org
//	GET  /api/mailing/agents/modes/{lane}   one row (404 = no such lane)
//	PUT  /api/mailing/agents/modes/{lane}   {"mode":"shadow"|"live","by":"...","reason":"..."} — sets the row and
//	                                         writes one audit line (who, from, to, why, when) to data_pipeline_agent_log
//
// Table agent_lane_modes (cmd/server/agent_mode_migrations.go): one row per (org, lane), mode CHECK shadow|live,
// default shadow. Rows exist only for seeded lanes — PUT never creates a lane. Mounted inside the /agents route of
// WarmupAgentService (chi allows one Route per prefix). GET = the /api group's auth (session or X-Admin-Key). PUT =
// X-Admin-Key ONLY (operator 2026-11-25 "I will instruct you here": a flip happens when the operator instructs the lead
// session, never from a portal click) — a session alone gets 403, and an unset ADMIN_API_KEY authorizes nobody.

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ignite/sparkpost-monitor/internal/worker"
)

// AgentModeService serves agent_lane_modes.
type AgentModeService struct {
	db  *sql.DB
	now func() time.Time
}

func NewAgentModeService(db *sql.DB) *AgentModeService {
	return &AgentModeService{db: db, now: time.Now}
}

var agentLaneRE = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

const (
	agentModeAuditAgent = "mode-flags"
	agentModeMaxText    = 500
)

type agentLaneMode struct {
	Lane        string `json:"lane"`
	Mode        string `json:"mode"`
	Description string `json:"description"`
	UpdatedBy   string `json:"updated_by"`
	Reason      string `json:"reason"`
	UpdatedAt   string `json:"updated_at"`
}

// agentModeLiveRefused: lanes that may not be set live in this process (409, the reason). touch_cap (review
// 2026-11-27): the cap was applied only by a periodic tick, so two cells enqueued at the same time could both admit
// one person. Since 2026-12-12 every wave enqueue claims each person's touch atomically (worker/touch_cap_gate.go);
// the refusal now stands only when that gate is not ARMED (not installed — no Redis at boot — or its setting has no
// enforce_from), because "live" could not keep its promise without it.
var touchCapGateArmed = worker.TouchCapGateArmed

// touchCapSelfTest: the installed gate's SelfTest (test seam).
var touchCapSelfTest = worker.TouchCapGateSelfTest

func agentModeLiveRefused(ctx context.Context, lane string) (string, bool) {
	if lane != "touch_cap" {
		return "", false
	}
	if ok, why := touchCapGateArmed(ctx); !ok {
		return "touch_cap cannot be set live: the atomic admission gate is not armed (" + why + "; worker/touch_cap_gate.go). Shadow only.", true
	}
	return "", false
}

type agentModeSetRequest struct {
	Mode   string `json:"mode"`
	By     string `json:"by"`
	Reason string `json:"reason"`
}

const agentModeSelect = `SELECT lane, mode, description, updated_by, reason,
	to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM agent_lane_modes WHERE org_id = $1`

func (s *AgentModeService) routes(r chi.Router) {
	r.Get("/modes", s.handleList)
	r.Get("/modes/{lane}", s.handleGet)
	r.With(agentModeAdminOnly).Put("/modes/{lane}", s.handleSet)
	s.touchCapRoutes(r)     // POST /agents/touch-cap/apply|revert (agent_touch_cap.go), gated on the touch_cap lane row
	s.offerPolicyRoutes(r)  // GET/PUT /agents/offer-suppression/policy (offer_suppression_policy.go), per-offer report|enforce
	s.repushUnparkRoutes(r) // GET/PUT /agents/repush-unpark/policy (repush_unpark_policy.go), the un-park daily bound
}

// agentModeAdminOnly: the flag write needs X-Admin-Key; closed by default (no ADMIN_API_KEY = nobody), 403 otherwise —
// the request is authenticated (session or a wrong key) but not allowed to flip a lane.
func agentModeAdminOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := os.Getenv("ADMIN_API_KEY")
		if key == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Key")), []byte(key)) != 1 {
			respondError(w, http.StatusForbidden, "forbidden: a lane mode is set with X-Admin-Key only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func scanAgentMode(sc interface{ Scan(...any) error }) (agentLaneMode, error) {
	var m agentLaneMode
	err := sc.Scan(&m.Lane, &m.Mode, &m.Description, &m.UpdatedBy, &m.Reason, &m.UpdatedAt)
	return m, err
}

func (s *AgentModeService) handleList(w http.ResponseWriter, r *http.Request) {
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
	rows, err := s.db.QueryContext(ctx, agentModeSelect+` ORDER BY lane`, org)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_modes_read_failed: "+err.Error())
		return
	}
	defer rows.Close()
	out := []agentLaneMode{}
	for rows.Next() {
		m, err := scanAgentMode(rows)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "agent_modes_scan_failed: "+err.Error())
			return
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		respondError(w, http.StatusInternalServerError, "agent_modes_read_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"org_id": org.String(), "modes": out})
}

func (s *AgentModeService) handleGet(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	lane := chi.URLParam(r, "lane")
	if !agentLaneRE.MatchString(lane) {
		respondError(w, http.StatusBadRequest, "lane must match ^[a-z0-9_]{1,64}$")
		return
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	m, err := scanAgentMode(s.db.QueryRowContext(ctx, agentModeSelect+` AND lane = $2`, org, lane))
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "no such lane: "+lane)
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_read_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, m)
}

func (s *AgentModeService) handleSet(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	lane := chi.URLParam(r, "lane")
	if !agentLaneRE.MatchString(lane) {
		respondError(w, http.StatusBadRequest, "lane must match ^[a-z0-9_]{1,64}$")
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
	var req agentModeSetRequest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, `body must be {"mode","by","reason"}: `+err.Error())
		return
	}
	req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
	req.By, req.Reason = strings.TrimSpace(req.By), strings.TrimSpace(req.Reason)
	if req.Mode != "shadow" && req.Mode != "live" {
		respondError(w, http.StatusBadRequest, "mode must be shadow or live")
		return
	}
	if req.By == "" || req.Reason == "" || len(req.By) > 64 || len(req.Reason) > agentModeMaxText {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("by (<=64) and reason (<=%d) are required", agentModeMaxText))
		return
	}
	if why, refused := agentModeLiveRefused(r.Context(), lane); refused && req.Mode == "live" {
		respondError(w, http.StatusConflict, why)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below on success
	var from string
	err = tx.QueryRowContext(ctx, `SELECT mode FROM agent_lane_modes WHERE org_id = $1 AND lane = $2 FOR UPDATE`, org, lane).Scan(&from)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "no such lane: "+lane+" (lanes are seeded by migration; PUT never creates one)")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_read_failed: "+err.Error())
		return
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_lane_modes SET mode = $3, updated_by = $4, reason = $5, updated_at = NOW()
		WHERE org_id = $1 AND lane = $2`, org, lane, req.Mode, req.By, req.Reason); err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_write_failed: "+err.Error())
		return
	}
	now := s.now().UTC()
	body, _ := json.Marshal(map[string]string{"agent": agentModeAuditAgent, "lane": lane, "from": from, "to": req.Mode,
		"by": req.By, "why": req.Reason, "at": now.Format(time.RFC3339)})
	if _, err := tx.ExecContext(ctx, dataPipelineAgentInsert, org, now.Format(time.RFC3339), "decision", "ok", "",
		fmt.Sprintf("mode %s: %s -> %s (%s)", lane, from, req.Mode, req.By), string(body)); err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_audit_failed: "+err.Error())
		return
	}
	m, err := scanAgentMode(tx.QueryRowContext(ctx, agentModeSelect+` AND lane = $2`, org, lane))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_read_failed: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "agent_mode_commit_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"mode": m, "from": from, "audited": true})
}
