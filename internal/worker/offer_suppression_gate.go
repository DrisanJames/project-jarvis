package worker

// Offer (advertiser) suppression — the ONE policy predicate, the ONE coverage
// verdict, and the send-time check (2026-11-26; per-offer DB policy 2026-11-27;
// fail-closed + off-dispatch reads + per-offer observability after the second
// external review 2026-11-27).
//
// Why this file: the planner (internal/api, which imports this package) and the
// send worker must apply the same policy and the same verdict; it has to live
// on the worker side of the import edge.
//
// THREE ACTIONS at send: MAIL, SKIP (terminal, queue row 'skipped' with the
// reason) and HOLD (not terminal: the row goes back to 'queued' +5 min, attempts
// unchanged — used when the gate cannot KNOW, never to drop a recipient).
//
//	(a) a row in mailing_offer_suppressions for (offer, subscriber), or a Bloom
//	    hit: SKIP in every mode. No switch turns this off.
//	(b) the row check itself errors: HOLD in every mode.
//	(c) policy mode (below) unknown: HOLD.
//	(d) mode enforce: coverage no_data / partial / stale → SKIP; coverage
//	    unknown (no good read in 10 min) → HOLD; advertiser domain hit → SKIP;
//	    domain read error → HOLD.
//	(e) mode report: coverage / domain findings are COUNTED and the item mails.
//
// MODE TRUTH TABLE (ResolveOfferSuppressionPolicy). The policy row is the
// persistence: mailing_offer_suppression_policy is created in
// criticalSendPathDDL, i.e. synchronously before any worker starts, so a fresh
// task always reads it before its first decision.
//
//	read result                                   memory (this task)   → mode
//	row enforce                                   any                  → enforce
//	row report                                    any                  → report
//	no row, lane offer_suppression_gate = live    any                  → enforce
//	no row, lane shadow / no lane row             any                  → report
//	row read error | missing table | lane error   last known X         → X (held; never downgraded)
//	row read error | missing table | lane error   none (fresh task)    → unknown → HOLD
//	cache younger than 30 s                       —                    → cached (no read)
//	cache older than 30 s, known                  —                    → cached now, ONE async re-read
//
// enforce_fallback_to_report on /health counts any resolution that turned a
// known enforce into report without a successful read saying so. By
// construction it stays 0 (the error paths never write the cache); the counter
// is the tripwire if that ever changes.
//
// DISPATCH LATENCY: policy and coverage reads never block a dispatch beyond
// offerGateSyncReadTimeout (2 s), and only on an offer's FIRST use on this task
// (or after a failed first use). A known entry past its TTL is served from
// memory while one background goroutine per offer re-reads it.
//
// VERDICTS (EvaluateOfferCoverage): no_data (0 advertiser rows and no Bloom),
// partial (a match is running and no earlier snapshot ever reconciled, or the
// offer syncs from an Optizmo link and has no reconciled complete match on
// record, or the newest scrub job failed after the last good refresh), stale
// (max_age_hours set and the last refresh older or unknown), ok.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// OfferSuppressionGateMode is the coverage/domain gate mode.
type OfferSuppressionGateMode string

const (
	OfferGateReport  OfferSuppressionGateMode = "report"
	OfferGateBlock   OfferSuppressionGateMode = "block"   // stored as 'enforce' in the policy table
	OfferGateUnknown OfferSuppressionGateMode = "unknown" // no successful read on this task → HOLD / refuse

	// OfferSuppressionGateLane is the agent_lane_modes row that carries the
	// default for offers with no policy row.
	OfferSuppressionGateLane = "offer_suppression_gate"

	offerGateDefaultOrg = "00000000-0000-0000-0000-000000000001"
	offerGateModeTTL    = 30 * time.Second

	OfferCoverageOK      = "ok"
	OfferCoverageNoData  = "no_data"
	OfferCoverageStale   = "stale"
	OfferCoveragePartial = "partial"

	// offerCoverageTTL / offerCoverageLastGoodMax: coverage is re-read at most
	// once a minute per offer; on read errors the last verdict is served for up
	// to 10 minutes, after which it is unknown (enforce HOLDs, report counts).
	offerCoverageTTL         = 60 * time.Second
	offerCoverageLastGoodMax = 10 * time.Minute

	// offerGateSyncReadTimeout bounds the only synchronous reads (an offer's
	// first use on this task); offerGateAsyncReadTimeout bounds a background
	// re-read; offerGateErrBackoff spaces first-use retries after an error.
	offerGateSyncReadTimeout  = 2 * time.Second
	offerGateAsyncReadTimeout = 10 * time.Second
	offerGateErrBackoff       = 5 * time.Second

	// OfferHoldMinutes is how far a HOLD pushes the queue row out.
	OfferHoldMinutes = 5
)

// OfferAction is what the send worker does with one queue item.
type OfferAction int

const (
	OfferMail OfferAction = iota
	OfferSkip
	OfferHold
)

// offerGateRowQuerier is the one method the reads need (*sql.DB, *sql.Conn,
// *sql.Tx all satisfy it).
type offerGateRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

// OfferSuppressionPolicy is the resolved per-offer policy.
type OfferSuppressionPolicy struct {
	Mode        OfferSuppressionGateMode `json:"mode"`
	MaxAgeHours float64                  `json:"max_age_hours"`
	// Source: offer | lane_default | held_last_known (read failing, memory
	// served) | unknown (no successful read on this task).
	Source string `json:"source"`
}

// Known reports whether the mode came from a successful read (now or earlier).
func (p OfferSuppressionPolicy) Known() bool { return p.Mode != OfferGateUnknown }

type policyEntry struct {
	p          OfferSuppressionPolicy
	known      bool
	at         time.Time // last successful read
	lastErrAt  time.Time
	refreshing bool
}

var offerPolicyCache struct {
	mu sync.Mutex
	m  map[string]*policyEntry
}

// offerGateRefreshWG tracks background re-reads (tests wait on it).
var offerGateRefreshWG sync.WaitGroup

// WaitOfferGateRefreshes blocks until in-flight background re-reads finish
// (tests only).
func WaitOfferGateRefreshes() { offerGateRefreshWG.Wait() }

// ResetOfferSuppressionGateModeCache drops every cached policy and coverage
// read and the per-offer counters (tests, and a flip that must take effect on
// this task before the TTL).
func ResetOfferSuppressionGateModeCache() {
	WaitOfferGateRefreshes()
	offerPolicyCache.mu.Lock()
	offerPolicyCache.m = nil
	offerPolicyCache.mu.Unlock()
	offerCoverageCache.mu.Lock()
	offerCoverageCache.m = nil
	offerCoverageCache.mu.Unlock()
}

// readOfferPolicy is one authoritative read: the offer row, else the lane row.
func readOfferPolicy(ctx context.Context, db offerGateRowQuerier, orgID, offerID string) (OfferSuppressionPolicy, error) {
	pol := OfferSuppressionPolicy{Mode: OfferGateReport, Source: "lane_default"}
	var mode string
	var maxAge sql.NullFloat64
	err := db.QueryRowContext(ctx,
		`SELECT mode, max_age_hours FROM mailing_offer_suppression_policy WHERE org_id = $1::uuid AND offer_id = $2::uuid`,
		orgID, offerID).Scan(&mode, &maxAge)
	switch {
	case err == nil:
		pol.Source = "offer"
		if strings.TrimSpace(mode) == "enforce" {
			pol.Mode = OfferGateBlock
		}
		if maxAge.Valid && maxAge.Float64 > 0 {
			pol.MaxAgeHours = maxAge.Float64
		}
		return pol, nil
	case err == sql.ErrNoRows:
		var lane string
		lerr := db.QueryRowContext(ctx,
			`SELECT mode FROM agent_lane_modes WHERE org_id = $1::uuid AND lane = $2`,
			orgID, OfferSuppressionGateLane).Scan(&lane)
		switch {
		case lerr == nil:
			if strings.TrimSpace(lane) == "live" {
				pol.Mode = OfferGateBlock
			}
			return pol, nil
		case lerr == sql.ErrNoRows:
			return pol, nil
		default:
			return pol, fmt.Errorf("lane default read: %w", lerr)
		}
	default:
		return pol, err
	}
}

// storePolicy records a SUCCESSFUL read. It is the only writer of a known mode.
func storePolicy(key string, pol OfferSuppressionPolicy) {
	offerPolicyCache.mu.Lock()
	defer offerPolicyCache.mu.Unlock()
	if offerPolicyCache.m == nil {
		offerPolicyCache.m = map[string]*policyEntry{}
	}
	e := offerPolicyCache.m[key]
	if e == nil {
		e = &policyEntry{}
		offerPolicyCache.m[key] = e
	}
	if e.known && e.p.Mode == OfferGateBlock && pol.Mode != OfferGateBlock && pol.Source != "offer" && pol.Source != "lane_default" {
		// Never reached: only successful reads land here. The tripwire.
		atomic.AddInt64(&offerSendCounters.enforceFallbackToReport, 1)
		return
	}
	e.p, e.known, e.at, e.refreshing = pol, true, time.Now(), false
}

func notePolicyError(key string, err error) {
	atomic.AddInt64(&offerSendCounters.modeReadErrors, 1)
	offerPolicyCache.mu.Lock()
	defer offerPolicyCache.mu.Unlock()
	if offerPolicyCache.m == nil {
		offerPolicyCache.m = map[string]*policyEntry{}
	}
	e := offerPolicyCache.m[key]
	if e == nil {
		e = &policyEntry{}
		offerPolicyCache.m[key] = e
	}
	e.lastErrAt, e.refreshing = time.Now(), false
	if e.known && e.p.Mode == OfferGateBlock {
		atomic.AddInt64(&offerSendCounters.enforceHeldOnError, 1)
	}
	if n := atomic.AddInt64(&offerSendCounters.modeReadErrorLogs, 1); n <= 5 || n%100 == 0 {
		log.Printf("[OfferSuppressionGate] policy read failed for %s (memory kept; fresh offers HOLD): %v", key, err)
	}
}

// ResolveOfferSuppressionPolicy returns the offer's policy per the truth table
// in the file comment.
func ResolveOfferSuppressionPolicy(ctx context.Context, db offerGateRowQuerier, orgID, offerID string) OfferSuppressionPolicy {
	if orgID == "" {
		orgID = offerGateDefaultOrg
	}
	key := orgID + "/" + offerID
	now := time.Now()
	offerPolicyCache.mu.Lock()
	e := offerPolicyCache.m[key]
	if e != nil && e.known {
		p := e.p
		stale := now.Sub(e.at) >= offerGateModeTTL
		launch := stale && !e.refreshing && db != nil && now.Sub(e.lastErrAt) >= offerGateErrBackoff
		if launch {
			e.refreshing = true
		}
		failing := e.lastErrAt.After(e.at)
		offerPolicyCache.mu.Unlock()
		if launch {
			if _, pool := db.(*sql.DB); pool {
				offerGateRefreshWG.Add(1)
				go func() {
					defer offerGateRefreshWG.Done()
					rctx, cancel := context.WithTimeout(context.Background(), offerGateAsyncReadTimeout)
					defer cancel()
					if pol, err := readOfferPolicy(rctx, db, orgID, offerID); err != nil {
						notePolicyError(key, err)
					} else {
						storePolicy(key, pol)
					}
				}()
			} else {
				// The caller holds ONE connection (the audience planner's pinned
				// *sql.Conn / *sql.Tx). A background read on it races the caller's
				// next statement and kills the connection (2026-11-27: 25 campaign
				// plans failed "connection is already closed"). Re-read inline, on
				// the caller's goroutine; an error keeps the last known policy.
				rctx, cancel := context.WithTimeout(ctx, offerGateSyncReadTimeout)
				pol, err := readOfferPolicy(rctx, db, orgID, offerID)
				cancel()
				if err != nil {
					notePolicyError(key, err)
					p.Source = "held_last_known"
					return p
				}
				storePolicy(key, pol)
				return pol
			}
		}
		if failing {
			p.Source = "held_last_known"
		}
		return p
	}
	recentErr := e != nil && now.Sub(e.lastErrAt) < offerGateErrBackoff
	offerPolicyCache.mu.Unlock()
	if db == nil || recentErr {
		atomic.AddInt64(&offerSendCounters.modeUnknown, 1)
		return OfferSuppressionPolicy{Mode: OfferGateUnknown, Source: "unknown"}
	}
	rctx, cancel := context.WithTimeout(ctx, offerGateSyncReadTimeout)
	defer cancel()
	pol, err := readOfferPolicy(rctx, db, orgID, offerID)
	if err != nil {
		notePolicyError(key, err)
		atomic.AddInt64(&offerSendCounters.modeUnknown, 1)
		return OfferSuppressionPolicy{Mode: OfferGateUnknown, Source: "unknown"}
	}
	storePolicy(key, pol)
	return pol
}

// OfferCoverageFacts are the offer's refresh facts, one indexed row read.
type OfferCoverageFacts struct {
	OfferName         string     `json:"offer_name"`
	OptizmoLink       string     `json:"-"`
	SyncEnabled       bool       `json:"sync_enabled"`
	LastSyncError     string     `json:"last_sync_error,omitempty"`
	LastRefreshedAt   *time.Time `json:"last_refreshed_at"`
	LastFailedAt      *time.Time `json:"last_failed_at"`
	MatchInProgress   bool       `json:"match_in_progress"`
	LastReconciledAt  *time.Time `json:"last_reconciled_at"` // a full match of ONE snapshot, every file + shard
	ReconciledSnap    string     `json:"reconciled_snapshot,omitempty"`
	HasAdvertiserRows bool       `json:"has_advertiser_rows"`
	HasDomains        bool       `json:"has_domains"`
}

// RequiresReconciledMatch: an offer that syncs from an Optizmo link counts as
// covered only by a reconciled complete match (optizmo_handlers.go
// suppressShardsResumable). Others (manual uploads, imports) keep the legacy
// refresh timestamps.
func (f OfferCoverageFacts) RequiresReconciledMatch() bool {
	return f.SyncEnabled && strings.TrimSpace(f.OptizmoLink) != ""
}

// offerCoverageFactsSQL — every subselect takes $1 directly (NOT correlated on
// o.id: measured 2026-11-27, the correlated form ran 9.4–9.8 s on two offers,
// the parts 0.06–18 ms each) and is served by an index on offer_id
// (idx_optizmo_scrub_jobs_offer, mailing_optizmo_match_progress PK,
// idx_offer_suppressions_offer_sub).
const offerCoverageFactsSQL = `
	SELECT COALESCE(o.name, ''), COALESCE(o.optizmo_link, ''), COALESCE(o.suppression_sync_enabled, FALSE),
	       COALESCE(o.last_suppression_sync_error, ''),
	       GREATEST(o.last_suppression_sync_at, o.optizmo_last_scrubbed_at,
	                (SELECT MAX(j.completed_at) FROM mailing_optizmo_scrub_jobs j
	                  WHERE j.offer_id = $1::uuid AND j.status = 'completed')),
	       (SELECT MAX(j.completed_at) FROM mailing_optizmo_scrub_jobs j
	         WHERE j.offer_id = $1::uuid AND j.status = 'failed'),
	       COALESCE((SELECT p.state = 'running' FROM mailing_optizmo_match_progress p WHERE p.offer_id = $1::uuid), FALSE),
	       (SELECT p.completed_at FROM mailing_optizmo_match_progress p WHERE p.offer_id = $1::uuid),
	       COALESCE((SELECT p.completed_snapshot_id FROM mailing_optizmo_match_progress p WHERE p.offer_id = $1::uuid), ''),
	       EXISTS(SELECT 1 FROM mailing_offer_suppressions s WHERE s.offer_id = $1::uuid AND COALESCE(s.reason, '') <> 'converted'),
	       EXISTS(SELECT 1 FROM mailing_offer_suppression_domains d WHERE d.offer_id = $1::uuid)
	  FROM mailing_offers o WHERE o.id = $1::uuid`

// LoadOfferCoverageFacts reads the facts. sql.ErrNoRows = unknown offer.
func LoadOfferCoverageFacts(ctx context.Context, db offerGateRowQuerier, offerID string) (OfferCoverageFacts, error) {
	var f OfferCoverageFacts
	var last, failed, recon sql.NullTime
	err := db.QueryRowContext(ctx, offerCoverageFactsSQL, offerID).Scan(&f.OfferName, &f.OptizmoLink, &f.SyncEnabled,
		&f.LastSyncError, &last, &failed, &f.MatchInProgress, &recon, &f.ReconciledSnap, &f.HasAdvertiserRows, &f.HasDomains)
	if err != nil {
		return f, err
	}
	if last.Valid {
		t := last.Time
		f.LastRefreshedAt = &t
	}
	if failed.Valid {
		t := failed.Time
		f.LastFailedAt = &t
	}
	if recon.Valid {
		t := recon.Time
		f.LastReconciledAt = &t
	}
	return f, nil
}

// EvaluateOfferCoverage is the ONE verdict (pure; planner + send worker + the
// policy read endpoint). advertiserData = advertiser rows exist OR a Bloom is
// loaded for the offer. Returns verdict, reason, age in hours (-1 = unknown).
func EvaluateOfferCoverage(f OfferCoverageFacts, advertiserData bool, maxAgeHours float64, now time.Time) (string, string, float64) {
	refreshed := f.LastRefreshedAt
	if f.RequiresReconciledMatch() {
		refreshed = f.LastReconciledAt
	}
	age := -1.0
	if refreshed != nil {
		age = now.Sub(*refreshed).Hours()
	}
	switch {
	case !advertiserData:
		return OfferCoverageNoData, "has NO advertiser suppression data (0 advertiser rows, no Bloom)", age
	case f.MatchInProgress && f.LastReconciledAt == nil:
		// A re-match on top of an earlier reconciled snapshot is NOT partial:
		// matched rows are additive, so the earlier snapshot stays applied.
		return OfferCoveragePartial, "advertiser file match is running and no earlier snapshot ever reconciled — only part of the file is applied", age
	case f.RequiresReconciledMatch() && f.LastReconciledAt == nil:
		return OfferCoveragePartial, "no reconciled complete match of an advertiser file snapshot on record (every file + every shard of one snapshot)", age
	case f.LastFailedAt != nil && (refreshed == nil || f.LastFailedAt.After(*refreshed)):
		return OfferCoveragePartial, fmt.Sprintf("the newest suppression refresh FAILED (%s) after the last good one", f.LastFailedAt.UTC().Format(time.RFC3339)), age
	case maxAgeHours > 0 && (age < 0 || age > maxAgeHours):
		if age < 0 {
			return OfferCoverageStale, fmt.Sprintf("advertiser suppression was never refreshed (limit %.0f h)", maxAgeHours), age
		}
		return OfferCoverageStale, fmt.Sprintf("advertiser suppression is %.1f h old (limit %.0f h)", age, maxAgeHours), age
	default:
		return OfferCoverageOK, fmt.Sprintf("advertiser data present, age %.1f h", age), age
	}
}

type coverageEntry struct {
	verdict    string
	hasDomains bool
	facts      OfferCoverageFacts
	at         time.Time // last successful read
	lastErrAt  time.Time
	refreshing bool
}

var offerCoverageCache struct {
	mu sync.Mutex
	m  map[string]*coverageEntry
}

func coverageKey(offerID string, bloom bool, maxAge float64) string {
	return fmt.Sprintf("%s/%t/%g", offerID, bloom, maxAge)
}

func (p *SendWorkerPool) readCoverage(ctx context.Context, key, offerID string, bloom bool, maxAge float64) {
	f, err := LoadOfferCoverageFacts(ctx, p.db, offerID)
	offerCoverageCache.mu.Lock()
	defer offerCoverageCache.mu.Unlock()
	if offerCoverageCache.m == nil {
		offerCoverageCache.m = map[string]*coverageEntry{}
	}
	e := offerCoverageCache.m[key]
	if e == nil {
		e = &coverageEntry{}
		offerCoverageCache.m[key] = e
	}
	e.refreshing = false
	if err != nil {
		atomic.AddInt64(&offerSendCounters.coverageReadErrors, 1)
		e.lastErrAt = time.Now()
		return
	}
	e.verdict, _, _ = EvaluateOfferCoverage(f, f.HasAdvertiserRows || bloom, maxAge, time.Now())
	e.hasDomains, e.facts, e.at = f.HasDomains, f, time.Now()
	recordOfferFacts(offerID, f, e.verdict)
}

// sendTimeCoverage returns the offer's verdict for the send worker. known =
// a successful read within offerCoverageLastGoodMax. Never blocks longer than
// offerGateSyncReadTimeout, and only when no good read exists yet.
func (p *SendWorkerPool) sendTimeCoverage(ctx context.Context, offerID string, bloom bool, maxAge float64) (verdict string, hasDomains, known bool) {
	key := coverageKey(offerID, bloom, maxAge)
	now := time.Now()
	offerCoverageCache.mu.Lock()
	e := offerCoverageCache.m[key]
	if e != nil && !e.at.IsZero() {
		stale := now.Sub(e.at) >= offerCoverageTTL
		launch := stale && !e.refreshing && now.Sub(e.lastErrAt) >= offerGateErrBackoff
		if launch {
			e.refreshing = true
		}
		v, d, good := e.verdict, e.hasDomains, now.Sub(e.at) < offerCoverageLastGoodMax
		offerCoverageCache.mu.Unlock()
		if launch {
			offerGateRefreshWG.Add(1)
			go func() {
				defer offerGateRefreshWG.Done()
				rctx, cancel := context.WithTimeout(context.Background(), offerGateAsyncReadTimeout)
				defer cancel()
				p.readCoverage(rctx, key, offerID, bloom, maxAge)
			}()
		}
		if !good {
			return "", false, false
		}
		return v, d, true
	}
	recentErr := e != nil && now.Sub(e.lastErrAt) < offerGateErrBackoff
	offerCoverageCache.mu.Unlock()
	if recentErr {
		return "", false, false
	}
	rctx, cancel := context.WithTimeout(ctx, offerGateSyncReadTimeout)
	defer cancel()
	p.readCoverage(rctx, key, offerID, bloom, maxAge)
	offerCoverageCache.mu.Lock()
	defer offerCoverageCache.mu.Unlock()
	if e2 := offerCoverageCache.m[key]; e2 != nil && !e2.at.IsZero() {
		return e2.verdict, e2.hasDomains, true
	}
	return "", false, false
}

// ---------------------------------------------------------------------------
// Counters + per-offer breakdown (/health.offer_suppression.send_worker)
// ---------------------------------------------------------------------------

var offerSendCounters struct {
	dbChecks                int64
	dbHits                  int64
	dbCheckErrors           int64
	bloomOnlyHits           int64
	domainBlocked           int64
	domainWouldBlock        int64
	domainErrors            int64
	modeReadErrors          int64
	modeReadErrorLogs       int64
	modeUnknown             int64
	enforceHeldOnError      int64
	enforceFallbackToReport int64
	coverageReadErrors      int64
	held                    int64
	coverageBlocked         sync.Map // verdict → *int64
	coverageWouldBlock      sync.Map // verdict → *int64
}

func bumpVerdict(m *sync.Map, verdict string) {
	v, _ := m.LoadOrStore(verdict, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

func verdictCounts(m *sync.Map) map[string]int64 {
	out := map[string]int64{}
	m.Range(func(k, v interface{}) bool {
		out[k.(string)] = atomic.LoadInt64(v.(*int64))
		return true
	})
	return out
}

// offerStatsMax bounds the per-offer map; further offers fold into "_other".
const offerStatsMax = 300

type offerStat struct {
	Checked     int64            `json:"checked"`
	Mailed      int64            `json:"mailed"`
	Skipped     int64            `json:"skipped"`
	Held        int64            `json:"held"`
	Reasons     map[string]int64 `json:"reasons"` // skip/hold reason (and report would_block_*) → count
	LastAt      time.Time        `json:"last_at"`
	Mode        string           `json:"mode"`
	Verdict     string           `json:"verdict,omitempty"`
	SyncEnabled bool             `json:"sync_enabled"`
	// MatchCompletionAgeH: hours since the last reconciled complete match
	// (-1 = none on record); only for offers that sync from Optizmo.
	MatchCompletionAgeH float64 `json:"match_completion_age_hours"`
	reconciledAt        *time.Time
}

var offerStats struct {
	mu sync.Mutex
	m  map[string]*offerStat
}

func offerStatFor(offerID string) *offerStat {
	if offerStats.m == nil {
		offerStats.m = map[string]*offerStat{}
	}
	s := offerStats.m[offerID]
	if s == nil {
		if len(offerStats.m) >= offerStatsMax {
			offerID = "_other"
			if s = offerStats.m[offerID]; s != nil {
				return s
			}
		}
		s = &offerStat{Reasons: map[string]int64{}, MatchCompletionAgeH: -1}
		offerStats.m[offerID] = s
	}
	return s
}

func recordOfferOutcome(offerID string, mode OfferSuppressionGateMode, action OfferAction, reason string) {
	offerStats.mu.Lock()
	defer offerStats.mu.Unlock()
	s := offerStatFor(offerID)
	s.Checked++
	s.LastAt = time.Now().UTC()
	s.Mode = string(mode)
	switch action {
	case OfferMail:
		s.Mailed++
	case OfferSkip:
		s.Skipped++
	case OfferHold:
		s.Held++
	}
	if reason != "" && len(s.Reasons) < 32 {
		s.Reasons[reason]++
	} else if reason != "" {
		s.Reasons["_other"]++
	}
}

func recordOfferFacts(offerID string, f OfferCoverageFacts, verdict string) {
	offerStats.mu.Lock()
	defer offerStats.mu.Unlock()
	s := offerStatFor(offerID)
	s.Verdict, s.SyncEnabled, s.reconciledAt = verdict, f.RequiresReconciledMatch(), f.LastReconciledAt
}

// ResetOfferSuppressionStats clears the per-offer breakdown (tests).
func ResetOfferSuppressionStats() {
	offerStats.mu.Lock()
	offerStats.m = nil
	offerStats.mu.Unlock()
}

// OfferSuppressionOfferStats returns a copy of the per-offer breakdown.
func OfferSuppressionOfferStats() map[string]offerStat {
	offerStats.mu.Lock()
	defer offerStats.mu.Unlock()
	out := make(map[string]offerStat, len(offerStats.m))
	now := time.Now()
	for k, v := range offerStats.m {
		c := *v
		c.Reasons = make(map[string]int64, len(v.Reasons))
		for r, n := range v.Reasons {
			c.Reasons[r] = n
		}
		c.MatchCompletionAgeH = -1
		if v.reconciledAt != nil {
			c.MatchCompletionAgeH = now.Sub(*v.reconciledAt).Hours()
		}
		out[k] = c
	}
	return out
}

// OfferSuppressionSendStatus is the send-worker half of /health.offer_suppression.
func OfferSuppressionSendStatus() map[string]interface{} {
	out := map[string]interface{}{
		"db_checks":                  atomic.LoadInt64(&offerSendCounters.dbChecks),
		"db_hits":                    atomic.LoadInt64(&offerSendCounters.dbHits),
		"db_check_errors":            atomic.LoadInt64(&offerSendCounters.dbCheckErrors),
		"bloom_only_hits":            atomic.LoadInt64(&offerSendCounters.bloomOnlyHits),
		"domain_blocked":             atomic.LoadInt64(&offerSendCounters.domainBlocked),
		"domain_would_block":         atomic.LoadInt64(&offerSendCounters.domainWouldBlock),
		"domain_errors":              atomic.LoadInt64(&offerSendCounters.domainErrors),
		"mode_read_errors":           atomic.LoadInt64(&offerSendCounters.modeReadErrors),
		"mode_unknown":               atomic.LoadInt64(&offerSendCounters.modeUnknown),
		"enforce_held_on_error":      atomic.LoadInt64(&offerSendCounters.enforceHeldOnError),
		"enforce_fallback_to_report": atomic.LoadInt64(&offerSendCounters.enforceFallbackToReport),
		"coverage_read_errors":       atomic.LoadInt64(&offerSendCounters.coverageReadErrors),
		"held":                       atomic.LoadInt64(&offerSendCounters.held),
		"coverage_blocked":           verdictCounts(&offerSendCounters.coverageBlocked),
		"coverage_would_block":       verdictCounts(&offerSendCounters.coverageWouldBlock),
	}
	rows, omitted := offerStatsHealthRows(OfferSuppressionOfferStats(), offerStatsHealthMax)
	out["by_offer"] = rows
	out["by_offer_omitted"] = omitted
	return out
}

// offerStatsHealthMax caps by_offer on /health (the ALB probe).
const offerStatsHealthMax = 60

// OfferStatRow is one /health by_offer entry.
type OfferStatRow struct {
	OfferID string `json:"offer_id"`
	offerStat
	// LossShare = (skipped + held) / checked on this task since boot: 1.0 = the
	// offer is losing every send, however small its volume.
	LossShare float64 `json:"loss_share"`
}

// offerStatsHealthRows keeps offers that lost any send or sync from Optizmo
// (their match completion age matters), worst loss share first, capped.
func offerStatsHealthRows(all map[string]offerStat, max int) ([]OfferStatRow, int) {
	rows := make([]OfferStatRow, 0, len(all))
	omitted := 0
	for id, st := range all {
		if st.Skipped+st.Held == 0 && !st.SyncEnabled {
			continue
		}
		r := OfferStatRow{OfferID: id, offerStat: st}
		if st.Checked > 0 {
			r.LossShare = float64(st.Skipped+st.Held) / float64(st.Checked)
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].LossShare != rows[j].LossShare {
			return rows[i].LossShare > rows[j].LossShare
		}
		return rows[i].OfferID < rows[j].OfferID
	})
	if len(rows) > max {
		omitted = len(rows) - max
		rows = rows[:max]
	}
	return rows, omitted
}

// OfferDomainSuffixes returns the recipient domain and each parent domain
// ("a.b.example.com" → a.b.example.com, b.example.com, example.com), the keys an
// advertiser domain list is matched on. Bare TLDs are never returned.
func OfferDomainSuffixes(email string) []string {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(e, "@")
	if at < 0 || at == len(e)-1 {
		return nil
	}
	d := strings.Trim(e[at+1:], ".")
	var out []string
	for strings.Contains(d, ".") {
		out = append(out, d)
		d = d[strings.Index(d, ".")+1:]
	}
	return out
}

// offerSuppressedAtSend decides the offer-level action for one queue item
// (see the file comment for the full table) and records it per offer.
func (p *SendWorkerPool) offerSuppressedAtSend(ctx context.Context, offerID, subscriberID uuid.UUID, email string) (OfferAction, string) {
	offerIDStr := offerID.String()
	pol := OfferSuppressionPolicy{Mode: OfferGateUnknown}
	act, why := p.offerDecide(ctx, offerID, subscriberID, email, &pol)
	if act == OfferHold {
		atomic.AddInt64(&offerSendCounters.held, 1)
	}
	recordOfferOutcome(offerIDStr, pol.Mode, act, why)
	return act, why
}

func (p *SendWorkerPool) offerDecide(ctx context.Context, offerID, subscriberID uuid.UUID, email string, pol *OfferSuppressionPolicy) (OfferAction, string) {
	offerIDStr := offerID.String()
	const existsSQL = `SELECT EXISTS(SELECT 1 FROM mailing_offer_suppressions WHERE offer_id=$1 AND subscriber_id=$2)`

	atomic.AddInt64(&offerSendCounters.dbChecks, 1)
	var dbHit bool
	if err := p.db.QueryRowContext(ctx, existsSQL, offerID, subscriberID).Scan(&dbHit); err != nil {
		// Cannot prove the address is not suppressed: never mail on a guess,
		// never drop the recipient either.
		atomic.AddInt64(&offerSendCounters.dbCheckErrors, 1)
		return OfferHold, "offer_suppression_check_failed"
	}
	if dbHit {
		atomic.AddInt64(&offerSendCounters.dbHits, 1)
		return OfferSkip, "offer_suppressed"
	}
	bloom := false
	if p.offerSuppChecker != nil {
		suppressed, avail := p.offerSuppChecker.IsSuppressed(offerIDStr, email)
		bloom = avail
		if avail && suppressed {
			atomic.AddInt64(&offerSendCounters.bloomOnlyHits, 1)
			return OfferSkip, "offer_suppressed"
		}
	}

	*pol = ResolveOfferSuppressionPolicy(ctx, p.db, "", offerIDStr)
	if !pol.Known() {
		return OfferHold, "offer_suppression_mode_unknown"
	}
	enforce := pol.Mode == OfferGateBlock

	verdict, hasDomains, known := p.sendTimeCoverage(ctx, offerIDStr, bloom, pol.MaxAgeHours)
	switch {
	case !known:
		if enforce {
			bumpVerdict(&offerSendCounters.coverageBlocked, "unknown")
			return OfferHold, "offer_suppression_coverage_unknown"
		}
		bumpVerdict(&offerSendCounters.coverageWouldBlock, "unknown")
	case verdict != OfferCoverageOK:
		if enforce {
			bumpVerdict(&offerSendCounters.coverageBlocked, verdict)
			return OfferSkip, "offer_suppression_coverage_" + verdict
		}
		bumpVerdict(&offerSendCounters.coverageWouldBlock, verdict)
	}

	// Advertiser DOMAIN list (only probed for offers that have one).
	if sfx := OfferDomainSuffixes(email); hasDomains && len(sfx) > 0 {
		var domHit bool
		err := p.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM mailing_offer_suppression_domains WHERE offer_id=$1 AND domain = ANY($2))`,
			offerID, pq.Array(sfx)).Scan(&domHit)
		switch {
		case err != nil:
			if atomic.AddInt64(&offerSendCounters.domainErrors, 1) == 1 {
				log.Printf("[SendWorker] offer domain suppression check failed (counted): %v", err)
			}
			if enforce {
				return OfferHold, "offer_domain_check_failed"
			}
		case domHit && enforce:
			atomic.AddInt64(&offerSendCounters.domainBlocked, 1)
			return OfferSkip, "offer_domain_suppressed"
		case domHit:
			atomic.AddInt64(&offerSendCounters.domainWouldBlock, 1)
		}
	}
	return OfferMail, ""
}

// holdOfferItem puts a queue row back to 'queued' OfferHoldMinutes out,
// attempts unchanged (same shape as markFailed's PMTA-transient requeue).
func (p *SendWorkerPool) holdOfferItem(ctx context.Context, itemID uuid.UUID, reason string) error {
	_, err := p.db.ExecContext(ctx, `
		UPDATE mailing_campaign_queue
		SET status = 'queued',
		    error_message = $2,
		    last_attempt_at = NOW(),
		    scheduled_at = GREATEST(scheduled_at, NOW() + ($3 || ' minutes')::interval),
		    worker_id = NULL,
		    locked_at = NULL
		WHERE id = $1
	`, itemID, "held: "+reason, fmt.Sprintf("%d", OfferHoldMinutes))
	return err
}
