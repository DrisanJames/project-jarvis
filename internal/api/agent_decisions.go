package api

// Agent decision record (review D6): one row per decision, carrying what the agent proposed, what it considered, what
// it saw, which policy revision and model it used, who acted (agent or an operator override), and the EXECUTION
// RECEIPTS — what actually changed on each attempt, with the change-ledger id — plus the mature outcome when it lands.
// Holds and overrides are decisions too. Python helper: agents/policy/decisions.py.
//
//	GET  /api/mailing/agent-decisions?agent=&scope=&kind=&status=&date=YYYY-MM-DD&limit=   newest first
//	GET  /api/mailing/agent-decisions/{id}                       the decision + every receipt
//	POST /api/mailing/agent-decisions                            create, IDEMPOTENT on idempotency_key: a retry after a
//	                                                             kill returns the existing row (201 created / 200 existing)
//	POST /api/mailing/agent-decisions/{id}/attempts              start attempt n+1 (receipt status started); 409 on a
//	                                                             hold/skip — a held decision never actuates
//	POST /api/mailing/agent-decisions/{id}/attempts/{n}/finish   {"status":"succeeded"|"failed","changed",
//	                                                             "ledger_id","error"} — only from started (409 otherwise)
//	PUT  /api/mailing/agent-decisions/{id}/outcome               {"outcome":{...},"by"} — set once (409 after)
//
// A kill BEFORE actuation leaves a decision with no receipt; the retry POSTs the same idempotency key (same decision)
// and starts attempt 1. A kill AFTER actuation leaves attempt n `started`; the retry starts n+1, so the receipts show
// how many times the step ran (the steps the agents launch are idempotent by name). Tables:
// cmd/server/agent_policy_migrations.go. Auth = the /api group's; org-scoped on every query.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

var (
	decisionStatuses           = []string{"proposed", "held", "skipped", "executed", "failed"}
	decisionCreateStatus       = []string{"proposed", "held", "skipped"}
	decisionActors             = []string{"agent", "operator"}
	decisionFinishStatus       = []string{"succeeded", "failed"}
	decisionNameRE             = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)
	decisionIDRE               = regexp.MustCompile(`^dec_[0-9a-f]{24}$`)
	decisionMaxBody      int64 = 1 << 20
)

// DecisionID is deterministic from (org, idempotency key): a retry computes the same id.
func DecisionID(org uuid.UUID, key string) string {
	h := sha256.Sum256([]byte(org.String() + "|" + key))
	return "dec_" + hex.EncodeToString(h[:])[:24]
}

type decisionCreate struct {
	IdempotencyKey   string          `json:"idempotency_key"`
	Agent            string          `json:"agent"`
	Scope            string          `json:"scope"`
	Kind             string          `json:"kind"`
	DecisionDate     string          `json:"decision_date"`
	Status           string          `json:"status"`
	Proposed         json.RawMessage `json:"proposed"`
	Alternatives     json.RawMessage `json:"alternatives"`
	InputSnapshot    json.RawMessage `json:"input_snapshot"`
	InputRef         string          `json:"input_ref"`
	InputSHA256      string          `json:"input_sha256"`
	PolicyRevisionID *int64          `json:"policy_revision_id"`
	GlobalRevisionID *int64          `json:"global_revision_id"`
	PolicySource     string          `json:"policy_source"`
	LaneMode         string          `json:"lane_mode"`
	Model            json.RawMessage `json:"model"`
	Actor            string          `json:"actor"`
	ActorName        string          `json:"actor_name"`
	OverrideOf       string          `json:"override_of"`
	Why              string          `json:"why"`
	CheckDate        string          `json:"check_date"`
}

type decisionReceipt struct {
	Attempt    int             `json:"attempt"`
	Status     string          `json:"status"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
	Changed    json.RawMessage `json:"changed"`
	LedgerID   string          `json:"ledger_id"`
	Error      string          `json:"error"`
}

type agentDecision struct {
	ID               string            `json:"id"`
	IdempotencyKey   string            `json:"idempotency_key"`
	Agent            string            `json:"agent"`
	Scope            string            `json:"scope"`
	Kind             string            `json:"kind"`
	DecisionDate     string            `json:"decision_date"`
	Status           string            `json:"status"`
	Proposed         json.RawMessage   `json:"proposed"`
	Alternatives     json.RawMessage   `json:"alternatives"`
	InputSnapshot    json.RawMessage   `json:"input_snapshot"`
	InputRef         string            `json:"input_ref"`
	InputSHA256      string            `json:"input_sha256"`
	PolicyRevisionID *int64            `json:"policy_revision_id"`
	GlobalRevisionID *int64            `json:"global_revision_id"`
	PolicySource     string            `json:"policy_source"`
	LaneMode         string            `json:"lane_mode"`
	Model            json.RawMessage   `json:"model"`
	Actor            string            `json:"actor"`
	ActorName        string            `json:"actor_name"`
	OverrideOf       string            `json:"override_of"`
	OverriddenBy     string            `json:"overridden_by"`
	Why              string            `json:"why"`
	CheckDate        string            `json:"check_date"`
	Outcome          json.RawMessage   `json:"outcome"`
	OutcomeAt        *time.Time        `json:"outcome_at"`
	OutcomeBy        string            `json:"outcome_by"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	Attempts         int               `json:"attempts"`
	Receipts         []decisionReceipt `json:"receipts,omitempty"`
}

const decisionCols = `id, idempotency_key, agent, scope, kind, to_char(decision_date, 'YYYY-MM-DD'), status,
	proposed::text, alternatives::text, input_snapshot::text, input_ref, input_sha256, policy_revision_id, global_revision_id,
	policy_source, lane_mode, model::text, actor, actor_name, override_of, overridden_by, why,
	COALESCE(to_char(check_date, 'YYYY-MM-DD'), ''), outcome::text, outcome_at, outcome_by, created_at, updated_at,
	(SELECT count(*) FROM agent_decision_receipts x WHERE x.decision_id = d.id)`

func rawOrNull(s sql.NullString) json.RawMessage {
	if !s.Valid || s.String == "" {
		return json.RawMessage("null")
	}
	return json.RawMessage(s.String)
}

func scanDecision(sc interface{ Scan(...any) error }) (*agentDecision, error) {
	var d agentDecision
	var prop, alt, inp, model, outcome sql.NullString
	var pol, glob sql.NullInt64
	var outAt sql.NullTime
	if err := sc.Scan(&d.ID, &d.IdempotencyKey, &d.Agent, &d.Scope, &d.Kind, &d.DecisionDate, &d.Status, &prop, &alt, &inp,
		&d.InputRef, &d.InputSHA256, &pol, &glob, &d.PolicySource, &d.LaneMode, &model, &d.Actor, &d.ActorName, &d.OverrideOf,
		&d.OverriddenBy, &d.Why, &d.CheckDate, &outcome, &outAt, &d.OutcomeBy, &d.CreatedAt, &d.UpdatedAt, &d.Attempts); err != nil {
		return nil, err
	}
	d.Proposed, d.Alternatives, d.InputSnapshot, d.Model, d.Outcome = rawOrNull(prop), rawOrNull(alt), rawOrNull(inp), rawOrNull(model), rawOrNull(outcome)
	if pol.Valid {
		v := pol.Int64
		d.PolicyRevisionID = &v
	}
	if glob.Valid {
		v := glob.Int64
		d.GlobalRevisionID = &v
	}
	if outAt.Valid {
		t := outAt.Time
		d.OutcomeAt = &t
	}
	return &d, nil
}

// AgentDecisionService serves /api/mailing/agent-decisions.
type AgentDecisionService struct{ db *sql.DB }

func NewAgentDecisionService(db *sql.DB) *AgentDecisionService { return &AgentDecisionService{db: db} }

func (s *AgentDecisionService) RegisterRoutes(r chi.Router) {
	r.Route("/agent-decisions", func(r chi.Router) {
		r.Get("/", s.handleList)
		r.Post("/", s.handleCreate)
		r.Get("/{id}", s.handleGet)
		r.Post("/{id}/attempts", s.handleStart)
		r.Post("/{id}/attempts/{n}/finish", s.handleFinish)
		r.Put("/{id}/outcome", s.handleOutcome)
	})
}

func (s *AgentDecisionService) org(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return uuid.Nil, false
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return uuid.Nil, false
	}
	return org, true
}

func decisionIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := chi.URLParam(r, "id")
	if !decisionIDRE.MatchString(id) {
		respondError(w, http.StatusBadRequest, "decision id must look like dec_<24 hex>")
		return "", false
	}
	return id, true
}

func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, decisionMaxBody))
	if err != nil {
		respondError(w, http.StatusBadRequest, "unreadable body: "+err.Error())
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		respondError(w, http.StatusBadRequest, "body: "+err.Error())
		return false
	}
	return true
}

func jsonOrNull(m json.RawMessage) any {
	if len(m) == 0 || string(m) == "null" {
		return nil
	}
	return string(m)
}

func validDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func (c *decisionCreate) validate() string {
	switch {
	case c.IdempotencyKey == "" || len(c.IdempotencyKey) > 256:
		return "idempotency_key is required (<=256)"
	case !decisionNameRE.MatchString(c.Agent):
		return "agent must match ^[a-z0-9_.:-]{1,64}$"
	case !decisionNameRE.MatchString(c.Scope):
		return "scope must match ^[a-z0-9_.:-]{1,64}$"
	case !decisionNameRE.MatchString(c.Kind):
		return "kind must match ^[a-z0-9_.:-]{1,64}$"
	case !validDate(c.DecisionDate):
		return "decision_date must be YYYY-MM-DD (Denver day)"
	case c.CheckDate != "" && !validDate(c.CheckDate):
		return "check_date must be YYYY-MM-DD"
	case !policyContains(decisionCreateStatus, c.Status):
		return fmt.Sprintf("status must be one of %v", decisionCreateStatus)
	case !policyContains(decisionActors, c.Actor):
		return fmt.Sprintf("actor must be one of %v", decisionActors)
	case c.Actor == "operator" && (c.ActorName == "" || c.Why == ""):
		return "an operator decision names the operator (actor_name) and why"
	case c.OverrideOf != "" && !decisionIDRE.MatchString(c.OverrideOf):
		return "override_of must be a decision id"
	case len(c.Proposed) == 0 || string(c.Proposed) == "null":
		return "proposed is required"
	case len(c.Why) > 2000 || len(c.ActorName) > 128 || len(c.InputRef) > 1000 || len(c.InputSHA256) > 64 || len(c.PolicySource) > 64 || len(c.LaneMode) > 16:
		return "a text field is too long"
	}
	return ""
}

func (s *AgentDecisionService) handleCreate(w http.ResponseWriter, r *http.Request) {
	org, ok := s.org(w, r)
	if !ok {
		return
	}
	var c decisionCreate
	if !decodeStrict(w, r, &c) {
		return
	}
	if c.Actor == "" {
		c.Actor = "agent"
	}
	if c.Status == "" {
		c.Status = "proposed"
	}
	if msg := c.validate(); msg != "" {
		respondError(w, http.StatusBadRequest, msg)
		return
	}
	id := DecisionID(org, c.IdempotencyKey)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "decision_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below
	var check any
	if c.CheckDate != "" {
		check = c.CheckDate
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_decisions (id, org_id, idempotency_key, agent, scope, kind, decision_date, status,
		proposed, alternatives, input_snapshot, input_ref, input_sha256, policy_revision_id, global_revision_id, policy_source,
		lane_mode, model, actor, actor_name, override_of, why, check_date)
		VALUES ($1,$2,$3,$4,$5,$6,$7::date,$8,$9::jsonb,$10::jsonb,$11::jsonb,$12,$13,$14,$15,$16,$17,$18::jsonb,$19,$20,$21,$22,$23::date)
		ON CONFLICT (org_id, idempotency_key) DO NOTHING`,
		id, org, c.IdempotencyKey, c.Agent, c.Scope, c.Kind, c.DecisionDate, c.Status, string(c.Proposed), jsonOrNull(c.Alternatives),
		jsonOrNull(c.InputSnapshot), c.InputRef, c.InputSHA256, nullInt64(c.PolicyRevisionID), nullInt64(c.GlobalRevisionID),
		c.PolicySource, c.LaneMode, jsonOrNull(c.Model), c.Actor, c.ActorName, c.OverrideOf, c.Why, check)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "decision_write_failed: "+err.Error())
		return
	}
	n, _ := res.RowsAffected()
	created := n == 1
	if created && c.OverrideOf != "" {
		ov, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET overridden_by = $3, updated_at = NOW() WHERE org_id = $1 AND id = $2`, org, c.OverrideOf, id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "decision_override_failed: "+err.Error())
			return
		}
		if k, _ := ov.RowsAffected(); k == 0 {
			respondError(w, http.StatusNotFound, "override_of: no such decision "+c.OverrideOf)
			return
		}
	}
	d, err := scanDecision(tx.QueryRowContext(ctx, `SELECT `+decisionCols+` FROM agent_decisions d WHERE d.org_id = $1 AND d.id = $2`, org, id))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "decision_read_failed: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "decision_commit_failed: "+err.Error())
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	respondJSON(w, status, map[string]any{"decision": d, "created": created})
}

func (s *AgentDecisionService) loadReceipts(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id string) ([]decisionReceipt, error) {
	rows, err := q.QueryContext(ctx, `SELECT attempt, status, started_at, finished_at, changed::text, ledger_id, error
		FROM agent_decision_receipts WHERE decision_id = $1 ORDER BY attempt`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []decisionReceipt{}
	for rows.Next() {
		var rc decisionReceipt
		var fin sql.NullTime
		var ch sql.NullString
		if err := rows.Scan(&rc.Attempt, &rc.Status, &rc.StartedAt, &fin, &ch, &rc.LedgerID, &rc.Error); err != nil {
			return nil, err
		}
		if fin.Valid {
			t := fin.Time
			rc.FinishedAt = &t
		}
		rc.Changed = rawOrNull(ch)
		out = append(out, rc)
	}
	return out, rows.Err()
}

func (s *AgentDecisionService) handleGet(w http.ResponseWriter, r *http.Request) {
	org, ok := s.org(w, r)
	if !ok {
		return
	}
	id, ok := decisionIDParam(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	d, err := scanDecision(s.db.QueryRowContext(ctx, `SELECT `+decisionCols+` FROM agent_decisions d WHERE d.org_id = $1 AND d.id = $2`, org, id))
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "no such decision "+id)
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "decision_read_failed: "+err.Error())
		return
	}
	if d.Receipts, err = s.loadReceipts(ctx, s.db, id); err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_read_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, d)
}

func (s *AgentDecisionService) handleList(w http.ResponseWriter, r *http.Request) {
	org, ok := s.org(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	where := []string{"d.org_id = $1"}
	args := []any{org}
	for _, f := range []string{"agent", "scope", "kind", "status"} {
		if v := q.Get(f); v != "" {
			if !decisionNameRE.MatchString(v) {
				respondError(w, http.StatusBadRequest, f+" filter must match ^[a-z0-9_.:-]{1,64}$")
				return
			}
			args = append(args, v)
			where = append(where, fmt.Sprintf("d.%s = $%d", f, len(args)))
		}
	}
	if v := q.Get("date"); v != "" {
		if !validDate(v) {
			respondError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
			return
		}
		args = append(args, v)
		where = append(where, fmt.Sprintf("d.decision_date = $%d::date", len(args)))
	}
	limit := 100
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 && v <= 500 {
		limit = v
	}
	args = append(args, limit)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT `+decisionCols+` FROM agent_decisions d WHERE `+strings.Join(where, " AND ")+
		fmt.Sprintf(` ORDER BY d.created_at DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "decision_list_failed: "+err.Error())
		return
	}
	defer rows.Close()
	out := []*agentDecision{}
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "decision_scan_failed: "+err.Error())
			return
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		respondError(w, http.StatusInternalServerError, "decision_list_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"decisions": out, "limit": limit})
}

func (s *AgentDecisionService) handleStart(w http.ResponseWriter, r *http.Request) {
	org, ok := s.org(w, r)
	if !ok {
		return
	}
	id, ok := decisionIDParam(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM agent_decisions WHERE org_id = $1 AND id = $2 FOR UPDATE`, org, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "no such decision "+id)
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "decision_read_failed: "+err.Error())
		return
	}
	if status == "held" || status == "skipped" {
		respondError(w, http.StatusConflict, "decision "+id+" is "+status+" — a held or skipped decision never actuates")
		return
	}
	var n int
	if err := tx.QueryRowContext(ctx, `INSERT INTO agent_decision_receipts (decision_id, attempt, status)
		SELECT $1, COALESCE(MAX(attempt), 0) + 1, 'started' FROM agent_decision_receipts WHERE decision_id = $1
		RETURNING attempt`, id).Scan(&n); err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_write_failed: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_commit_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusCreated, map[string]any{"decision_id": id, "attempt": n})
}

type receiptFinish struct {
	Status   string          `json:"status"`
	Changed  json.RawMessage `json:"changed"`
	LedgerID string          `json:"ledger_id"`
	Error    string          `json:"error"`
}

func (s *AgentDecisionService) handleFinish(w http.ResponseWriter, r *http.Request) {
	org, ok := s.org(w, r)
	if !ok {
		return
	}
	id, ok := decisionIDParam(w, r)
	if !ok {
		return
	}
	n, err := strconv.Atoi(chi.URLParam(r, "n"))
	if err != nil || n < 1 {
		respondError(w, http.StatusBadRequest, "attempt must be a positive integer")
		return
	}
	var f receiptFinish
	if !decodeStrict(w, r, &f) {
		return
	}
	if !policyContains(decisionFinishStatus, f.Status) {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("status must be one of %v", decisionFinishStatus))
		return
	}
	if len(f.LedgerID) > 64 || len(f.Error) > 2000 {
		respondError(w, http.StatusBadRequest, "ledger_id (<=64) / error (<=2000) too long")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_tx_failed: "+err.Error())
		return
	}
	defer tx.Rollback() //nolint:errcheck // committed below
	res, err := tx.ExecContext(ctx, `UPDATE agent_decision_receipts x SET status = $4, finished_at = NOW(), changed = $5::jsonb,
		ledger_id = $6, error = $7
		FROM agent_decisions d WHERE d.id = x.decision_id AND d.org_id = $1 AND x.decision_id = $2 AND x.attempt = $3 AND x.status = 'started'`,
		org, id, n, f.Status, jsonOrNull(f.Changed), f.LedgerID, f.Error)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_write_failed: "+err.Error())
		return
	}
	if k, _ := res.RowsAffected(); k == 0 {
		respondError(w, http.StatusConflict, fmt.Sprintf("attempt %d of %s is not open (unknown, or already finished)", n, id))
		return
	}
	final := "executed"
	if f.Status == "failed" {
		final = "failed"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_decisions SET status = $3, updated_at = NOW() WHERE org_id = $1 AND id = $2`, org, id, final); err != nil {
		respondError(w, http.StatusInternalServerError, "decision_write_failed: "+err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		respondError(w, http.StatusInternalServerError, "receipt_commit_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"decision_id": id, "attempt": n, "status": f.Status, "decision_status": final})
}

type outcomeRequest struct {
	Outcome json.RawMessage `json:"outcome"`
	By      string          `json:"by"`
}

// handleOutcome attaches the mature outcome once (a late outcome lands days after the decision; a second write is a 409
// so a re-run of the outcome job never overwrites a recorded result).
func (s *AgentDecisionService) handleOutcome(w http.ResponseWriter, r *http.Request) {
	org, ok := s.org(w, r)
	if !ok {
		return
	}
	id, ok := decisionIDParam(w, r)
	if !ok {
		return
	}
	var o outcomeRequest
	if !decodeStrict(w, r, &o) {
		return
	}
	var probe map[string]any
	if json.Unmarshal(o.Outcome, &probe) != nil || probe == nil || strings.TrimSpace(o.By) == "" || len(o.By) > 128 {
		respondError(w, http.StatusBadRequest, `body must be {"outcome": {...}, "by": "..."}`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := s.db.ExecContext(ctx, `UPDATE agent_decisions SET outcome = $3::jsonb, outcome_at = NOW(), outcome_by = $4, updated_at = NOW()
		WHERE org_id = $1 AND id = $2 AND outcome IS NULL`, org, id, string(o.Outcome), strings.TrimSpace(o.By))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "outcome_write_failed: "+err.Error())
		return
	}
	if k, _ := res.RowsAffected(); k == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_decisions WHERE org_id = $1 AND id = $2)`, org, id).Scan(&exists); err != nil {
			respondError(w, http.StatusInternalServerError, "decision_read_failed: "+err.Error())
			return
		}
		if !exists {
			respondError(w, http.StatusNotFound, "no such decision "+id)
			return
		}
		respondError(w, http.StatusConflict, "decision "+id+" already has an outcome")
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"decision_id": id, "outcome_attached": true})
}
