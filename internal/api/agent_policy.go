package api

// Agent policy revisions (review D5; operator 2026-11-27 "ensure everything built is software that can be adjusted from
// ui or database versus deployments").
//
//	GET  /api/mailing/agent-policy/registry[?scope=]        key definitions (agent_policy_registry.go) — the form source
//	GET  /api/mailing/agent-policy/scopes                   every registry scope + its current revision (null = none yet)
//	GET  /api/mailing/agent-policy/{scope}                  the current revision (404 = none yet — agents use their file)
//	GET  /api/mailing/agent-policy/{scope}/pin?lane=L       what a run pins once: the scope's current revision + the
//	                                                        global revision + lane L's agent_lane_modes row, one read
//	GET  /api/mailing/agent-policy/{scope}/history?limit=   revisions, newest first
//	GET  /api/mailing/agent-policy/{scope}/revisions/{id}
//	POST /api/mailing/agent-policy/{scope}                  {"document", "parent_revision_id", "editor", "reason"}
//	POST /api/mailing/agent-policy/{scope}/rollback         {"to_revision_id", "parent_revision_id", "editor", "reason"}
//
// A write is compare-and-swap: parent_revision_id must equal the current revision (null for the first one), checked under
// FOR UPDATE on the head row, so two editors racing from the same parent produce one new revision and one 409 that names
// the revision that won. Validation runs here (every problem listed, 400) and again in Postgres (trigger on
// agent_policy_revisions / agent_policy_heads — cmd/server/agent_policy_migrations.go), so plain SQL cannot create an
// invalid current revision either. Revisions are immutable (UPDATE/DELETE raise); rollback writes a NEW revision that
// copies an old document. Auth = the /api group's (session or X-Admin-Key). A session user's email is the editor; an
// X-Admin-Key caller (agents, the lead session) must name one.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// PolicyRevision is one immutable revision.
type PolicyRevision struct {
	ID            int64          `json:"revision_id"`
	Scope         string         `json:"scope"`
	SchemaVersion int            `json:"schema_version"`
	Document      map[string]any `json:"document"`
	DocSHA256     string         `json:"doc_sha256"`
	EffectiveAt   time.Time      `json:"effective_at"`
	Editor        string         `json:"editor"`
	Reason        string         `json:"reason"`
	ParentID      *int64         `json:"parent_revision_id"`
	CreatedAt     time.Time      `json:"created_at"`
}

// AgentPolicyStore reads and writes agent_policy_revisions / agent_policy_heads.
type AgentPolicyStore struct{ db *sql.DB }

func NewAgentPolicyStore(db *sql.DB) *AgentPolicyStore { return &AgentPolicyStore{db: db} }

// ErrPolicyConflict: the parent revision is not the current one.
type ErrPolicyConflict struct{ Current *int64 }

func (e ErrPolicyConflict) Error() string {
	if e.Current == nil {
		return "conflict: the scope has no current revision"
	}
	return fmt.Sprintf("conflict: the current revision is %d", *e.Current)
}

// ErrPolicyInvalid carries every validation problem.
type ErrPolicyInvalid struct{ Problems []string }

func (e ErrPolicyInvalid) Error() string { return "invalid policy: " + strings.Join(e.Problems, "; ") }

const policyRevCols = `r.id, r.scope, r.schema_version, r.document::text, r.effective_at, r.editor, r.reason, r.parent_id, r.created_at`

func scanPolicyRevision(sc interface{ Scan(...any) error }) (*PolicyRevision, error) {
	var p PolicyRevision
	var doc string
	var parent sql.NullInt64
	if err := sc.Scan(&p.ID, &p.Scope, &p.SchemaVersion, &doc, &p.EffectiveAt, &p.Editor, &p.Reason, &parent, &p.CreatedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(doc), &p.Document); err != nil {
		return nil, fmt.Errorf("revision %d document: %w", p.ID, err)
	}
	if parent.Valid {
		v := parent.Int64
		p.ParentID = &v
	}
	p.DocSHA256 = PolicyDocSHA256(p.Document)
	return &p, nil
}

// Current returns the scope's current revision, nil when it has none.
func (s *AgentPolicyStore) Current(ctx context.Context, org uuid.UUID, scope string) (*PolicyRevision, error) {
	p, err := scanPolicyRevision(s.db.QueryRowContext(ctx, `SELECT `+policyRevCols+`
		FROM agent_policy_heads h JOIN agent_policy_revisions r ON r.id = h.revision_id
		WHERE h.org_id = $1 AND h.scope = $2`, org, scope))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// Get returns one revision of the scope.
func (s *AgentPolicyStore) Get(ctx context.Context, org uuid.UUID, scope string, id int64) (*PolicyRevision, error) {
	p, err := scanPolicyRevision(s.db.QueryRowContext(ctx, `SELECT `+policyRevCols+`
		FROM agent_policy_revisions r WHERE r.org_id = $1 AND r.scope = $2 AND r.id = $3`, org, scope, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// History returns the scope's revisions, newest first.
func (s *AgentPolicyStore) History(ctx context.Context, org uuid.UUID, scope string, limit int) ([]*PolicyRevision, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+policyRevCols+`
		FROM agent_policy_revisions r WHERE r.org_id = $1 AND r.scope = $2 ORDER BY r.id DESC LIMIT $3`, org, scope, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PolicyRevision{}
	for rows.Next() {
		p, err := scanPolicyRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Write appends a revision and makes it current, compare-and-swap on parent.
func (s *AgentPolicyStore) Write(ctx context.Context, org uuid.UUID, scope string, doc map[string]any, parent *int64,
	editor, reason string) (*PolicyRevision, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below on success
	var cur sql.NullInt64
	var curDoc sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT h.revision_id, r.document::text
		FROM agent_policy_heads h JOIN agent_policy_revisions r ON r.id = h.revision_id
		WHERE h.org_id = $1 AND h.scope = $2 FOR UPDATE OF h`, org, scope).Scan(&cur, &curDoc)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var curPtr *int64
	if cur.Valid {
		v := cur.Int64
		curPtr = &v
	}
	if (parent == nil) != (curPtr == nil) || (parent != nil && *parent != *curPtr) {
		return nil, ErrPolicyConflict{Current: curPtr}
	}
	var parentDoc map[string]any
	if curDoc.Valid {
		if err := json.Unmarshal([]byte(curDoc.String), &parentDoc); err != nil {
			return nil, err
		}
	}
	if probs := ValidatePolicyDocument(scope, doc, parentDoc); len(probs) > 0 {
		return nil, ErrPolicyInvalid{Problems: probs}
	}
	raw := CanonicalPolicyJSON(doc)
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO agent_policy_revisions (org_id, scope, schema_version, document, editor, reason, parent_id)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7) RETURNING id`, org, scope, PolicySchemaVersion, raw, editor, reason, nullInt64(parent)).Scan(&id); err != nil {
		return nil, pgPolicyErr(err)
	}
	if curPtr == nil {
		res, err := tx.ExecContext(ctx, `INSERT INTO agent_policy_heads (org_id, scope, revision_id) VALUES ($1, $2, $3)
			ON CONFLICT (org_id, scope) DO NOTHING`, org, scope, id)
		if err != nil {
			return nil, pgPolicyErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 { // another editor wrote the first revision between our read and insert
			return nil, ErrPolicyConflict{}
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE agent_policy_heads SET revision_id = $3 WHERE org_id = $1 AND scope = $2`, org, scope, id); err != nil {
		return nil, pgPolicyErr(err)
	}
	p, err := scanPolicyRevision(tx.QueryRowContext(ctx, `SELECT `+policyRevCols+` FROM agent_policy_revisions r WHERE r.id = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return p, nil
}

func nullInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// pgPolicyErr: the DB guard raises check_violation (23514) — surface it as a validation error.
func pgPolicyErr(err error) error {
	var pe *pq.Error
	if errors.As(err, &pe) && pe.Code == "23514" {
		return ErrPolicyInvalid{Problems: []string{pe.Message}}
	}
	return err
}

// ---------------------------------------------------------------- HTTP

// AgentPolicyService serves /api/mailing/agent-policy.
type AgentPolicyService struct {
	store *AgentPolicyStore
	db    *sql.DB
	now   func() time.Time
}

func NewAgentPolicyService(db *sql.DB) *AgentPolicyService {
	return &AgentPolicyService{store: NewAgentPolicyStore(db), db: db, now: time.Now}
}

func (s *AgentPolicyService) RegisterRoutes(r chi.Router) {
	r.Route("/agent-policy", func(r chi.Router) {
		r.Get("/registry", s.handleRegistry)
		r.Get("/scopes", s.handleScopes)
		r.Get("/{scope}", s.handleCurrent)
		r.Get("/{scope}/pin", s.handlePin)
		r.Get("/{scope}/history", s.handleHistory)
		r.Get("/{scope}/revisions/{id}", s.handleRevision)
		r.Post("/{scope}", s.handleWrite)
		r.Post("/{scope}/rollback", s.handleRollback)
	})
}

func (s *AgentPolicyService) scopeOrg(w http.ResponseWriter, r *http.Request) (uuid.UUID, string, bool) {
	if s.db == nil {
		respondError(w, http.StatusServiceUnavailable, "database unavailable")
		return uuid.Nil, "", false
	}
	scope := chi.URLParam(r, "scope")
	if !policyScopeRE.MatchString(scope) || len(policyRegistryFor(scope)) == 0 {
		respondError(w, http.StatusNotFound, "unknown policy scope "+scope+" (scopes: "+strings.Join(PolicyScopes(), ", ")+")")
		return uuid.Nil, "", false
	}
	org, err := GetOrgIDFromRequest(r)
	if err != nil {
		respondError(w, http.StatusBadRequest, "organization: "+err.Error())
		return uuid.Nil, "", false
	}
	return org, scope, true
}

func (s *AgentPolicyService) handleRegistry(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	out := []PolicyKey{}
	for _, k := range AgentPolicyRegistry() {
		if scope == "" || k.Scope == scope {
			out = append(out, k)
		}
	}
	respondJSON(w, http.StatusOK, map[string]any{"schema_version": PolicySchemaVersion, "scopes": PolicyScopes(), "keys": out})
}

func (s *AgentPolicyService) handleScopes(w http.ResponseWriter, r *http.Request) {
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
	out := []map[string]any{}
	for _, sc := range PolicyScopes() {
		cur, err := s.store.Current(ctx, org, sc)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
			return
		}
		out = append(out, map[string]any{"scope": sc, "keys": len(policyRegistryFor(sc)), "current": cur})
	}
	respondJSON(w, http.StatusOK, map[string]any{"scopes": out})
}

func (s *AgentPolicyService) handleCurrent(w http.ResponseWriter, r *http.Request) {
	org, scope, ok := s.scopeOrg(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	cur, err := s.store.Current(ctx, org, scope)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
		return
	}
	if cur == nil {
		respondError(w, http.StatusNotFound, "no revision yet for "+scope)
		return
	}
	respondJSON(w, http.StatusOK, cur)
}

type policyLaneMode struct {
	Lane      string `json:"lane"`
	Mode      string `json:"mode"`
	UpdatedBy string `json:"updated_by"`
	Reason    string `json:"reason"`
	UpdatedAt string `json:"updated_at"`
}

// handlePin: one read a run keeps for its whole life. The lane mode is returned for the run record; the emergency stop
// is NOT this value — agents re-read GET /agents/modes/{lane} at the moment they actuate.
func (s *AgentPolicyService) handlePin(w http.ResponseWriter, r *http.Request) {
	org, scope, ok := s.scopeOrg(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	cur, err := s.store.Current(ctx, org, scope)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
		return
	}
	var glob *PolicyRevision
	if scope != policyScopeGlobal {
		if glob, err = s.store.Current(ctx, org, policyScopeGlobal); err != nil {
			respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
			return
		}
	}
	var lm *policyLaneMode
	if lane := r.URL.Query().Get("lane"); lane != "" {
		if !agentLaneRE.MatchString(lane) {
			respondError(w, http.StatusBadRequest, "lane must match ^[a-z0-9_]{1,64}$")
			return
		}
		var m policyLaneMode
		err := s.db.QueryRowContext(ctx, `SELECT lane, mode, updated_by, reason,
			to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM agent_lane_modes WHERE org_id = $1 AND lane = $2`,
			org, lane).Scan(&m.Lane, &m.Mode, &m.UpdatedBy, &m.Reason, &m.UpdatedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			respondError(w, http.StatusInternalServerError, "agent_mode_read_failed: "+err.Error())
			return
		}
		if err == nil {
			lm = &m
		}
	}
	respondJSON(w, http.StatusOK, map[string]any{"scope": scope, "revision": cur, "global": glob, "lane_mode": lm,
		"pinned_at": s.now().UTC().Format(time.RFC3339)})
}

func (s *AgentPolicyService) handleHistory(w http.ResponseWriter, r *http.Request) {
	org, scope, ok := s.scopeOrg(w, r)
	if !ok {
		return
	}
	limit := 50
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 500 {
		limit = v
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	revs, err := s.store.History(ctx, org, scope, limit)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"scope": scope, "revisions": revs})
}

func (s *AgentPolicyService) handleRevision(w http.ResponseWriter, r *http.Request) {
	org, scope, ok := s.scopeOrg(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "revision id must be an integer")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	p, err := s.store.Get(ctx, org, scope, id)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
		return
	}
	if p == nil {
		respondError(w, http.StatusNotFound, fmt.Sprintf("no revision %d in %s", id, scope))
		return
	}
	respondJSON(w, http.StatusOK, p)
}

type policyWriteRequest struct {
	Document     map[string]any `json:"document"`
	ToRevisionID *int64         `json:"to_revision_id"`
	ParentID     *int64         `json:"parent_revision_id"`
	Editor       string         `json:"editor"`
	Reason       string         `json:"reason"`
}

func policyDecode(w http.ResponseWriter, r *http.Request) (*policyWriteRequest, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		respondError(w, http.StatusBadRequest, "unreadable body: "+err.Error())
		return nil, false
	}
	var req policyWriteRequest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "body: "+err.Error())
		return nil, false
	}
	if u := GetUserFromContext(r.Context()); u != nil && u.Email != "" {
		req.Editor = u.Email // a portal session is the editor; the body cannot claim someone else
	}
	req.Editor, req.Reason = strings.TrimSpace(req.Editor), strings.TrimSpace(req.Reason)
	if req.Editor == "" || req.Reason == "" || len(req.Editor) > 128 || len(req.Reason) > 1000 {
		respondError(w, http.StatusBadRequest, "editor (<=128) and reason (<=1000) are required")
		return nil, false
	}
	return &req, true
}

func (s *AgentPolicyService) respondWrite(w http.ResponseWriter, p *PolicyRevision, err error) {
	var conflict ErrPolicyConflict
	var invalid ErrPolicyInvalid
	switch {
	case errors.As(err, &conflict):
		respondJSON(w, http.StatusConflict, map[string]any{"error": conflict.Error() + " — reload, re-apply your change, and send it with that parent",
			"current_revision_id": conflict.Current})
	case errors.As(err, &invalid):
		respondJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid policy", "problems": invalid.Problems})
	case err != nil:
		respondError(w, http.StatusInternalServerError, "agent_policy_write_failed: "+err.Error())
	default:
		respondJSON(w, http.StatusCreated, p)
	}
}

func (s *AgentPolicyService) handleWrite(w http.ResponseWriter, r *http.Request) {
	org, scope, ok := s.scopeOrg(w, r)
	if !ok {
		return
	}
	req, ok := policyDecode(w, r)
	if !ok {
		return
	}
	if req.Document == nil || req.ToRevisionID != nil {
		respondError(w, http.StatusBadRequest, "document is required (to_revision_id belongs to /rollback)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	p, err := s.store.Write(ctx, org, scope, req.Document, req.ParentID, req.Editor, req.Reason)
	s.respondWrite(w, p, err)
}

// handleRollback writes a NEW revision whose document is an old revision's — history is never rewritten.
func (s *AgentPolicyService) handleRollback(w http.ResponseWriter, r *http.Request) {
	org, scope, ok := s.scopeOrg(w, r)
	if !ok {
		return
	}
	req, ok := policyDecode(w, r)
	if !ok {
		return
	}
	if req.ToRevisionID == nil || req.Document != nil {
		respondError(w, http.StatusBadRequest, "to_revision_id is required (and no document)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	old, err := s.store.Get(ctx, org, scope, *req.ToRevisionID)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "agent_policy_read_failed: "+err.Error())
		return
	}
	if old == nil {
		respondError(w, http.StatusNotFound, fmt.Sprintf("no revision %d in %s", *req.ToRevisionID, scope))
		return
	}
	p, err := s.store.Write(ctx, org, scope, old.Document, req.ParentID, req.Editor,
		fmt.Sprintf("rollback to revision %d: %s", old.ID, req.Reason))
	s.respondWrite(w, p, err)
}
