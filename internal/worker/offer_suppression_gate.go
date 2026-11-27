package worker

// Offer (advertiser) suppression — the ONE policy predicate, the ONE coverage
// verdict, and the send-time check (2026-11-26, reworked 2026-11-27 after the
// external review: "report-only permits a known opt-out to be mailed").
//
// Why this file: the planner (internal/api, which imports this package) and the
// send worker must apply the same policy and the same verdict; it has to live
// on the worker side of the import edge.
//
// WHAT EVERY MODE DOES
//
//	(a) an address with a row in mailing_offer_suppressions for the offer:
//	    BLOCKED IN EVERY MODE. Planner: offerSuppSet is loaded for every offer
//	    and denies (pmta_campaign_planner.go "offer_suppression"); send worker:
//	    offerSuppressedAtSend checks the row on every item before anything else.
//	    There is no switch — env, DB or otherwise — that turns this off.
//	    A Bloom hit (the advertiser file) also blocks in every mode.
//	(b) an offer whose suppression data is missing / stale / partial:
//	    report  = mails, counted (plan warning, /health.offer_suppression
//	              would_block_by_verdict) — nothing changes;
//	    enforce = the planner refuses the plan AND the send worker skips that
//	              offer's queue items ("offer_suppression_coverage_<verdict>").
//	    The advertiser DOMAIN list follows the same split (report counts,
//	    enforce denies).
//
// MODE, from the database only (operator 2026-11-27: no env, no deploy):
//   - mailing_offer_suppression_policy(offer_id).mode  report | enforce, plus
//     max_age_hours (NULL = age reported, never judged) — set with
//     PUT /api/mailing/agents/offer-suppression/policy/{offer_id} (X-Admin-Key);
//   - no row for the offer → the lane default agent_lane_modes
//     offer_suppression_gate: live = enforce, shadow/missing = report.
//   - any read error → report (never a silent enforce, never a silent off).
//
// VERDICTS (EvaluateOfferCoverage): no_data (0 advertiser rows and no Bloom;
// our own reason='converted' ledger is not the advertiser's file), partial (a
// sharded match started and has not completed — a checkpoint row in
// mailing_optizmo_match_progress — or the newest scrub job failed after the
// last successful refresh), stale (max_age_hours set and the last refresh is
// older or unknown), ok.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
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
	OfferGateReport OfferSuppressionGateMode = "report"
	OfferGateBlock  OfferSuppressionGateMode = "block" // stored as 'enforce' in the policy table

	// OfferSuppressionGateLane is the agent_lane_modes row that carries the
	// default for offers with no policy row.
	OfferSuppressionGateLane = "offer_suppression_gate"

	offerGateDefaultOrg = "00000000-0000-0000-0000-000000000001"
	offerGateModeTTL    = 30 * time.Second

	OfferCoverageOK      = "ok"
	OfferCoverageNoData  = "no_data"
	OfferCoverageStale   = "stale"
	OfferCoveragePartial = "partial"

	// offerCoverageTTL / offerCoverageLastGoodMax: the send worker re-reads an
	// offer's coverage at most once a minute; on a read error it keeps the last
	// verdict for up to 10 minutes, then (enforce only) fails closed.
	offerCoverageTTL         = 60 * time.Second
	offerCoverageLastGoodMax = 10 * time.Minute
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
	Source      string                   `json:"source"` // offer | lane_default | read_error
}

type cachedPolicy struct {
	p  OfferSuppressionPolicy
	at time.Time
}

var offerPolicyCache struct {
	mu sync.Mutex
	m  map[string]cachedPolicy
}

// ResetOfferSuppressionGateModeCache drops every cached policy and coverage
// read (tests, and a flip that must take effect before the TTL).
func ResetOfferSuppressionGateModeCache() {
	offerPolicyCache.mu.Lock()
	offerPolicyCache.m = nil
	offerPolicyCache.mu.Unlock()
	offerCoverageCache.mu.Lock()
	offerCoverageCache.m = nil
	offerCoverageCache.mu.Unlock()
}

// ResolveOfferSuppressionPolicy returns the offer's policy (see file comment),
// cached 30 s per (org, offer).
func ResolveOfferSuppressionPolicy(ctx context.Context, db offerGateRowQuerier, orgID, offerID string) OfferSuppressionPolicy {
	if orgID == "" {
		orgID = offerGateDefaultOrg
	}
	key := orgID + "/" + offerID
	offerPolicyCache.mu.Lock()
	if c, ok := offerPolicyCache.m[key]; ok && time.Since(c.at) < offerGateModeTTL {
		offerPolicyCache.mu.Unlock()
		return c.p
	}
	offerPolicyCache.mu.Unlock()

	pol := OfferSuppressionPolicy{Mode: OfferGateReport, Source: "lane_default"}
	if db != nil {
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
		case err == sql.ErrNoRows:
			var lane string
			lerr := db.QueryRowContext(ctx,
				`SELECT mode FROM agent_lane_modes WHERE org_id = $1::uuid AND lane = $2`,
				orgID, OfferSuppressionGateLane).Scan(&lane)
			if lerr == nil && strings.TrimSpace(lane) == "live" {
				pol.Mode = OfferGateBlock
			} else if lerr != nil && lerr != sql.ErrNoRows {
				atomic.AddInt64(&offerSendCounters.modeReadErrors, 1)
				pol.Source = "read_error"
			}
		default:
			atomic.AddInt64(&offerSendCounters.modeReadErrors, 1)
			pol.Source = "read_error"
		}
	}
	offerPolicyCache.mu.Lock()
	if offerPolicyCache.m == nil {
		offerPolicyCache.m = map[string]cachedPolicy{}
	}
	offerPolicyCache.m[key] = cachedPolicy{p: pol, at: time.Now()}
	offerPolicyCache.mu.Unlock()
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
	HasAdvertiserRows bool       `json:"has_advertiser_rows"`
	HasDomains        bool       `json:"has_domains"`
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
	       EXISTS(SELECT 1 FROM mailing_optizmo_match_progress p WHERE p.offer_id = $1::uuid),
	       EXISTS(SELECT 1 FROM mailing_offer_suppressions s WHERE s.offer_id = $1::uuid AND COALESCE(s.reason, '') <> 'converted'),
	       EXISTS(SELECT 1 FROM mailing_offer_suppression_domains d WHERE d.offer_id = $1::uuid)
	  FROM mailing_offers o WHERE o.id = $1::uuid`

// LoadOfferCoverageFacts reads the facts. sql.ErrNoRows = unknown offer.
func LoadOfferCoverageFacts(ctx context.Context, db offerGateRowQuerier, offerID string) (OfferCoverageFacts, error) {
	var f OfferCoverageFacts
	var last, failed sql.NullTime
	err := db.QueryRowContext(ctx, offerCoverageFactsSQL, offerID).Scan(&f.OfferName, &f.OptizmoLink, &f.SyncEnabled,
		&f.LastSyncError, &last, &failed, &f.MatchInProgress, &f.HasAdvertiserRows, &f.HasDomains)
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
	return f, nil
}

// EvaluateOfferCoverage is the ONE verdict (pure; planner + send worker + the
// policy read endpoint). advertiserData = advertiser rows exist OR a Bloom is
// loaded for the offer. Returns verdict, reason, age in hours (-1 = unknown).
func EvaluateOfferCoverage(f OfferCoverageFacts, advertiserData bool, maxAgeHours float64, now time.Time) (string, string, float64) {
	age := -1.0
	if f.LastRefreshedAt != nil {
		age = now.Sub(*f.LastRefreshedAt).Hours()
	}
	switch {
	case !advertiserData:
		return OfferCoverageNoData, "has NO advertiser suppression data (0 advertiser rows, no Bloom)", age
	case f.MatchInProgress:
		return OfferCoveragePartial, "advertiser file match started and has not completed (checkpoint row present) — only part of the file is applied", age
	case f.LastFailedAt != nil && (f.LastRefreshedAt == nil || f.LastFailedAt.After(*f.LastRefreshedAt)):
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

type cachedCoverage struct {
	verdict, reason string
	hasDomains      bool
	at              time.Time // last successful read
	tried           time.Time // last attempt
}

var offerCoverageCache struct {
	mu sync.Mutex
	m  map[string]cachedCoverage
}

// sendTimeCoverage returns the offer's verdict for the send worker (cached
// 60 s; on a read error the last verdict is kept up to 10 min). known=false =
// no successful read within 10 min. hasDomains = the offer has an advertiser
// domain list (so the per-item domain probe is skipped for the many offers
// that have none).
func (p *SendWorkerPool) sendTimeCoverage(ctx context.Context, offerID string, bloom bool, maxAge float64) (verdict string, hasDomains, known bool) {
	key := fmt.Sprintf("%s/%t/%g", offerID, bloom, maxAge)
	now := time.Now()
	offerCoverageCache.mu.Lock()
	c, have := offerCoverageCache.m[key]
	offerCoverageCache.mu.Unlock()
	if have && now.Sub(c.tried) < offerCoverageTTL {
		return c.verdict, c.hasDomains, now.Sub(c.at) < offerCoverageLastGoodMax && c.verdict != ""
	}
	f, err := LoadOfferCoverageFacts(ctx, p.db, offerID)
	c.tried = now
	if err != nil {
		atomic.AddInt64(&offerSendCounters.coverageReadErrors, 1)
	} else {
		c.verdict, c.reason, _ = EvaluateOfferCoverage(f, f.HasAdvertiserRows || bloom, maxAge, now)
		c.hasDomains = f.HasDomains
		c.at = now
	}
	offerCoverageCache.mu.Lock()
	if offerCoverageCache.m == nil {
		offerCoverageCache.m = map[string]cachedCoverage{}
	}
	offerCoverageCache.m[key] = c
	offerCoverageCache.mu.Unlock()
	known = c.verdict != "" && now.Sub(c.at) < offerCoverageLastGoodMax
	return c.verdict, c.hasDomains && known, known
}

var offerSendCounters struct {
	dbChecks           int64
	dbHits             int64
	dbCheckErrors      int64
	bloomOnlyHits      int64
	domainBlocked      int64
	domainWouldBlock   int64
	domainErrors       int64
	modeReadErrors     int64
	coverageReadErrors int64
	coverageBlocked    sync.Map // verdict → *int64
	coverageWouldBlock sync.Map // verdict → *int64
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

// OfferSuppressionSendStatus is the send-worker half of /health.offer_suppression.
func OfferSuppressionSendStatus() map[string]interface{} {
	return map[string]interface{}{
		"db_checks":            atomic.LoadInt64(&offerSendCounters.dbChecks),
		"db_hits":              atomic.LoadInt64(&offerSendCounters.dbHits),
		"db_check_errors":      atomic.LoadInt64(&offerSendCounters.dbCheckErrors),
		"bloom_only_hits":      atomic.LoadInt64(&offerSendCounters.bloomOnlyHits),
		"domain_blocked":       atomic.LoadInt64(&offerSendCounters.domainBlocked),
		"domain_would_block":   atomic.LoadInt64(&offerSendCounters.domainWouldBlock),
		"domain_errors":        atomic.LoadInt64(&offerSendCounters.domainErrors),
		"mode_read_errors":     atomic.LoadInt64(&offerSendCounters.modeReadErrors),
		"coverage_read_errors": atomic.LoadInt64(&offerSendCounters.coverageReadErrors),
		"coverage_blocked":     verdictCounts(&offerSendCounters.coverageBlocked),
		"coverage_would_block": verdictCounts(&offerSendCounters.coverageWouldBlock),
	}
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

// offerSuppressedAtSend decides the offer-level skip for one queue item.
// Returns (skip, markSkipped reason).
//
// Order: (1) the DB row — every mode; (2) a Bloom hit — every mode; then the
// offer's policy: (3) coverage verdict, (4) advertiser domain list — enforce
// skips, report counts. A row-check DB error is counted; report mails (the
// pre-2026-11-26 contract — a transient error must not terminally skip a
// recipient on an offer nobody asked to enforce), enforce skips
// ("offer_suppression_check_failed").
func (p *SendWorkerPool) offerSuppressedAtSend(ctx context.Context, offerID, subscriberID uuid.UUID, email string) (bool, string) {
	offerIDStr := offerID.String()
	const existsSQL = `SELECT EXISTS(SELECT 1 FROM mailing_offer_suppressions WHERE offer_id=$1 AND subscriber_id=$2)`

	atomic.AddInt64(&offerSendCounters.dbChecks, 1)
	var dbHit bool
	rowErr := p.db.QueryRowContext(ctx, existsSQL, offerID, subscriberID).Scan(&dbHit)
	if rowErr != nil {
		atomic.AddInt64(&offerSendCounters.dbCheckErrors, 1)
		dbHit = false
	}
	if dbHit {
		atomic.AddInt64(&offerSendCounters.dbHits, 1)
		return true, "offer_suppressed"
	}
	bloom := false
	if p.offerSuppChecker != nil {
		suppressed, avail := p.offerSuppChecker.IsSuppressed(offerIDStr, email)
		bloom = avail
		if avail && suppressed {
			atomic.AddInt64(&offerSendCounters.bloomOnlyHits, 1)
			return true, "offer_suppressed"
		}
	}

	pol := ResolveOfferSuppressionPolicy(ctx, p.db, "", offerIDStr)
	enforce := pol.Mode == OfferGateBlock
	if rowErr != nil && enforce {
		return true, "offer_suppression_check_failed"
	}

	verdict, hasDomains, known := p.sendTimeCoverage(ctx, offerIDStr, bloom, pol.MaxAgeHours)
	switch {
	case !known:
		if enforce {
			bumpVerdict(&offerSendCounters.coverageBlocked, "unknown")
			return true, "offer_suppression_coverage_unknown"
		}
		bumpVerdict(&offerSendCounters.coverageWouldBlock, "unknown")
	case verdict != OfferCoverageOK:
		if enforce {
			bumpVerdict(&offerSendCounters.coverageBlocked, verdict)
			return true, "offer_suppression_coverage_" + verdict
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
				return true, "offer_suppression_check_failed"
			}
		case domHit && enforce:
			atomic.AddInt64(&offerSendCounters.domainBlocked, 1)
			return true, "offer_domain_suppressed"
		case domHit:
			atomic.AddInt64(&offerSendCounters.domainWouldBlock, 1)
		}
	}
	return false, ""
}
