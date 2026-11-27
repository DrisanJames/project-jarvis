package worker

// Offer (advertiser) suppression — the ONE mode predicate and the send-time
// check (2026-11-26).
//
// Why a new file: the mode is read by BOTH the planner (internal/api, which
// imports this package) and the send worker; it has to live on the worker side
// of the import edge, and no existing worker file owns offer suppression at
// send time (offer_suppression_worker.go is the fatigue/rollup worker).
//
// Mode (off | report | block), one predicate for planner + worker:
//   - env OFFER_SUPPRESSION_GATE=off      → off (kill switch; no DB read)
//   - agent_lane_modes lane 'offer_suppression_gate' = 'live'   → block
//   - agent_lane_modes lane 'offer_suppression_gate' = 'shadow' → report
//   - row missing / read error                                  → report
// The row is seeded 'shadow' (cmd/server/agent_mode_migrations.go) and flipped
// with PUT /api/mailing/agents/modes/offer_suppression_gate (X-Admin-Key) — a
// database flag, no deploy. report NEVER changes a send.
//
// Send-time offer check (fixes the Bloom staleness gap, brain #39180): the DB
// row is ALWAYS consulted (index-only lookup on idx_offer_suppressions_offer_sub,
// measured 0.054 ms / 4 buffers in prod 2026-11-26) and a Bloom hit ALSO
// suppresses, so a row written after the Bloom was built (cleanse imports,
// uploads, conversions) applies on the next send, and an advertiser-file hit
// with no matched DB row is no longer mailed. Kill switch
// OFFER_SUPPRESSION_LEGACY_BLOOM=1 restores the pre-2026-11-26 logic exactly
// (Bloom miss → no DB check; Bloom hit → suppress only with a DB row).

import (
	"context"
	"database/sql"
	"log"
	"os"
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
	OfferGateOff    OfferSuppressionGateMode = "off"
	OfferGateReport OfferSuppressionGateMode = "report"
	OfferGateBlock  OfferSuppressionGateMode = "block"

	// OfferSuppressionGateLane is the agent_lane_modes row that carries the mode.
	OfferSuppressionGateLane = "offer_suppression_gate"

	offerGateDefaultOrg = "00000000-0000-0000-0000-000000000001"
	offerGateModeTTL    = 30 * time.Second
)

// offerGateRowQuerier is the one method the mode read needs (*sql.DB, *sql.Conn,
// *sql.Tx all satisfy it).
type offerGateRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

var offerGateModeCache struct {
	mu   sync.Mutex
	org  string
	mode OfferSuppressionGateMode
	at   time.Time
}

// ResetOfferSuppressionGateModeCache drops the cached mode (tests, and a flip
// that must take effect before the TTL).
func ResetOfferSuppressionGateModeCache() {
	offerGateModeCache.mu.Lock()
	offerGateModeCache.at = time.Time{}
	offerGateModeCache.mu.Unlock()
}

// CurrentOfferSuppressionGateMode resolves the mode (see file comment). Cached
// 30 s so the send worker can ask per send without a DB round-trip per item.
func CurrentOfferSuppressionGateMode(ctx context.Context, db offerGateRowQuerier, orgID string) OfferSuppressionGateMode {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OFFER_SUPPRESSION_GATE")), string(OfferGateOff)) {
		return OfferGateOff
	}
	if orgID == "" {
		orgID = offerGateDefaultOrg
	}
	offerGateModeCache.mu.Lock()
	if offerGateModeCache.org == orgID && !offerGateModeCache.at.IsZero() && time.Since(offerGateModeCache.at) < offerGateModeTTL {
		m := offerGateModeCache.mode
		offerGateModeCache.mu.Unlock()
		return m
	}
	offerGateModeCache.mu.Unlock()

	mode := OfferGateReport
	if db != nil {
		var raw string
		err := db.QueryRowContext(ctx,
			`SELECT mode FROM agent_lane_modes WHERE org_id = $1::uuid AND lane = $2`,
			orgID, OfferSuppressionGateLane).Scan(&raw)
		if err == nil && strings.TrimSpace(raw) == "live" {
			mode = OfferGateBlock
		} else if err != nil && err != sql.ErrNoRows {
			atomic.AddInt64(&offerSendCounters.modeReadErrors, 1)
		}
	}
	offerGateModeCache.mu.Lock()
	offerGateModeCache.org, offerGateModeCache.mode, offerGateModeCache.at = orgID, mode, time.Now()
	offerGateModeCache.mu.Unlock()
	return mode
}

// OfferSuppressionLegacyBloom is the kill switch for the 2026-11-26 Bloom
// staleness fix (planner + worker). "1" = pre-fix behaviour.
func OfferSuppressionLegacyBloom() bool {
	return strings.TrimSpace(os.Getenv("OFFER_SUPPRESSION_LEGACY_BLOOM")) == "1"
}

var offerSendCounters struct {
	dbChecks         int64
	dbHits           int64
	dbCheckErrors    int64
	bloomOnlyHits    int64
	domainBlocked    int64
	domainErrors     int64
	modeReadErrors   int64
	legacyBloomSends int64
}

// OfferSuppressionSendStatus is the send-worker half of /health.offer_suppression.
func OfferSuppressionSendStatus() map[string]interface{} {
	return map[string]interface{}{
		"legacy_bloom":     OfferSuppressionLegacyBloom(),
		"db_checks":        atomic.LoadInt64(&offerSendCounters.dbChecks),
		"db_hits":          atomic.LoadInt64(&offerSendCounters.dbHits),
		"db_check_errors":  atomic.LoadInt64(&offerSendCounters.dbCheckErrors),
		"bloom_only_hits":  atomic.LoadInt64(&offerSendCounters.bloomOnlyHits),
		"domain_blocked":   atomic.LoadInt64(&offerSendCounters.domainBlocked),
		"domain_errors":    atomic.LoadInt64(&offerSendCounters.domainErrors),
		"mode_read_errors": atomic.LoadInt64(&offerSendCounters.modeReadErrors),
		"legacy_checks":    atomic.LoadInt64(&offerSendCounters.legacyBloomSends),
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
// Returns (skip, markSkipped reason). A DB read error is counted and treated as
// not suppressed — the pre-existing contract (the old code ignored the error);
// changing that to fail-closed would terminally skip recipients on a transient
// error and is a separate decision.
func (p *SendWorkerPool) offerSuppressedAtSend(ctx context.Context, offerID, subscriberID uuid.UUID, email string) (bool, string) {
	offerIDStr := offerID.String()
	const existsSQL = `SELECT EXISTS(SELECT 1 FROM mailing_offer_suppressions WHERE offer_id=$1 AND subscriber_id=$2)`

	if OfferSuppressionLegacyBloom() {
		atomic.AddInt64(&offerSendCounters.legacyBloomSends, 1)
		skip := false
		if p.offerSuppChecker != nil {
			if suppressed, avail := p.offerSuppChecker.IsSuppressed(offerIDStr, email); avail {
				if suppressed {
					var dbConfirmed bool
					p.db.QueryRowContext(ctx, existsSQL, offerID, subscriberID).Scan(&dbConfirmed)
					skip = dbConfirmed
				}
				return skip, "offer_suppressed"
			}
		}
		p.db.QueryRowContext(ctx, existsSQL, offerID, subscriberID).Scan(&skip)
		return skip, "offer_suppressed"
	}

	atomic.AddInt64(&offerSendCounters.dbChecks, 1)
	var dbHit bool
	if err := p.db.QueryRowContext(ctx, existsSQL, offerID, subscriberID).Scan(&dbHit); err != nil {
		atomic.AddInt64(&offerSendCounters.dbCheckErrors, 1)
		dbHit = false
	}
	if dbHit {
		atomic.AddInt64(&offerSendCounters.dbHits, 1)
		return true, "offer_suppressed"
	}
	if p.offerSuppChecker != nil {
		if suppressed, avail := p.offerSuppChecker.IsSuppressed(offerIDStr, email); avail && suppressed {
			atomic.AddInt64(&offerSendCounters.bloomOnlyHits, 1)
			return true, "offer_suppressed"
		}
	}

	// Advertiser DOMAIN list — enforced at send time only in block mode (report
	// mode counts would-deny at plan time and never changes a send).
	if CurrentOfferSuppressionGateMode(ctx, p.db, "") == OfferGateBlock {
		if sfx := OfferDomainSuffixes(email); len(sfx) > 0 {
			var domHit bool
			err := p.db.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM mailing_offer_suppression_domains WHERE offer_id=$1 AND domain = ANY($2))`,
				offerID, pq.Array(sfx)).Scan(&domHit)
			if err != nil {
				if atomic.AddInt64(&offerSendCounters.domainErrors, 1) == 1 {
					log.Printf("[SendWorker] offer domain suppression check failed (counted; send not blocked): %v", err)
				}
			} else if domHit {
				atomic.AddInt64(&offerSendCounters.domainBlocked, 1)
				return true, "offer_domain_suppressed"
			}
		}
	}
	return false, ""
}
