package tracking

// Email display ads (LiveIntent-style hosted slot) — REQ 2026-12-11
// tasks/eng-team/requirements/2026-12-11-email-display-ads.md.
//
// A newsletter carries one fixed-size slot:
//
//	<a href="{{ system.tracking_base }}/track/ad/c/<slot>/{{ campaign.id }}/{{ subscriber.id }}">
//	  <img src="{{ system.tracking_base }}/track/ad/i/<slot>/{{ campaign.id }}/{{ subscriber.id }}" width height alt></a>
//
// WHY /track/ad/ AND NOT /ad/: apex-alb sends only /o/* and /track/* to the
// tracking target group (listener rules 1, 2 and 6, verified 2026-12-11);
// any other path on a tracking host falls through to the API server. Under
// /track/ the send worker's RewriteClickLinks also leaves the href alone
// (it skips anything containing "/track/"), so the ad click is never wrapped
// into /track/click.
//
// DECISION AT IMAGE FETCH. The image request picks one creative from the
// placement's catalog by a deterministic weighted hash of (slot, campaign,
// subscriber) against the allocation PINNED to (campaign, slot) on first
// fetch — one pin row per campaign×slot, never per recipient. The click
// recomputes exactly the same pick, so the click always lands on the ad the
// recipient saw. Day-of-week eligibility is evaluated on the PIN's Denver
// weekday (so image and click agree forever); a click on a day the picked ad
// may not run (American Dream is M-F only) goes to the placement fallback.
//
// FAIL-SAFE. No DB / failed load / unknown slot / nothing eligible: the image
// serves the placement's fallback image (or a 1x1 for an unknown slot) and the
// click the placement's fallback URL (or the brand root). Nothing here can 500.
// The only write is the pin (INSERT ... ON CONFLICT DO NOTHING), bounded by a
// 500 ms timeout and a per-process rate limit.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // America/Denver must resolve in a container without tzdata

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// Event types for the ad slot. Published through the same SQS publisher as
// every tracking event; the server's consumer emits them to the lake.
const (
	EventAdImpression EventType = "ad_impression"
	EventAdClick      EventType = "ad_click"
)

// Creative statuses. Only placeholder and approved are ever served.
const (
	AdStatusPlaceholder     = "placeholder"
	AdStatusPendingApproval = "pending_approval"
	AdStatusApproved        = "approved"
	AdStatusPaused          = "paused"
)

// AdCreative is one row of mailing_ad_creatives.
type AdCreative struct {
	ID              string
	OfferKey        string
	Name            string
	Status          string
	ImageURL        string
	Width, Height   int
	Alt             string
	DestURL         string
	EverflowOfferID string
	// DaysMT are ISO weekdays in America/Denver (1=Mon .. 7=Sun) the creative
	// may run; nil/empty = every day.
	DaysMT   []int
	ISPScope []string
}

// AdPlacement is one row of mailing_ad_placements.
type AdPlacement struct {
	SlotID           string
	BrandCode        string
	BrandDomain      string
	ISP              string
	Width, Height    int
	FallbackURL      string
	FallbackImageURL string
	CreativeIDs      []string
	Active           bool
}

// defaultAdPlacements is the compiled-in fallback for the seeded slot, used
// when the tracking service runs with no DB (or before the first load). It
// mirrors the runStartupMigrations seed: no creatives, so every request serves
// the fallback house ad and the fallback article.
var defaultAdPlacements = map[string]AdPlacement{
	"ht-nl-gm-1": {
		SlotID:           "ht-nl-gm-1",
		BrandCode:        "HT",
		BrandDomain:      "historythinking.com",
		ISP:              "gmail",
		Width:            600,
		Height:           380,
		FallbackURL:      "https://www.historythinking.com/blog/heinrich-schliemann-and-the-hunt-for-homers-troy",
		FallbackImageURL: "https://img.historythinking.com/ads/ht-nl-gm-1/ht-house-schliemann-600x380.png",
		Active:           true,
	},
	"ht-nl-gm-2": {
		SlotID:           "ht-nl-gm-2",
		BrandCode:        "HT",
		BrandDomain:      "historythinking.com",
		ISP:              "gmail",
		Width:            600,
		Height:           380,
		FallbackURL:      "https://www.historythinking.com/blog/the-bessemer-process-and-the-age-of-cheap-steel",
		FallbackImageURL: "https://img.historythinking.com/ads/ht-nl-gm-1/ht-house-bessemer-600x380.png",
		Active:           true,
	},
	"ht-nl-gm-3": {
		SlotID:           "ht-nl-gm-3",
		BrandCode:        "HT",
		BrandDomain:      "historythinking.com",
		ISP:              "gmail",
		Width:            600,
		Height:           380,
		FallbackURL:      "https://www.historythinking.com/blog/ibn-battuta-the-medieval-worlds-greatest-traveler",
		FallbackImageURL: "https://img.historythinking.com/ads/ht-nl-gm-1/ht-house-ibnbattuta-600x380.png",
		Active:           true,
	},
}

type adPinKey struct{ campaign, slot string }

type adPin struct {
	version  int
	pinnedAt time.Time
}

// AdCatalog is the in-memory catalog + allocations, refreshed from Postgres
// every refresh interval (default 60 s). db may be nil: the catalog then holds
// only defaultAdPlacements and never writes a pin.
type AdCatalog struct {
	db      *sql.DB
	refresh time.Duration

	mu         sync.RWMutex
	creatives  map[string]AdCreative
	placements map[string]AdPlacement
	allocs     map[string]map[int]map[string]float64 // slot -> version -> creative -> weight
	current    map[string]int                        // slot -> newest version
	loaded     bool

	pinMu sync.Mutex
	pins  map[adPinKey]adPin
	// pin write budget: at most pinBudget new pin writes per minute per
	// process, so a flood of hostile random campaign ids cannot turn into a
	// flood of rows. Over budget = serve the current allocation, unpinned.
	pinWindowStart time.Time
	pinWrites      int

	seenMu sync.Mutex
	seen   map[string]struct{} // (camp|slot|sub) seen by this process — prefetch flag

	now    func() time.Time
	cancel context.CancelFunc
}

const (
	adPinBudgetPerMinute = 600
	adPinCacheMax        = 50000
	adSeenMax            = 200000
	adPinTimeout         = 500 * time.Millisecond
)

var denverLoc = func() *time.Location {
	if l, err := time.LoadLocation("America/Denver"); err == nil {
		return l
	}
	return time.UTC
}()

// NewAdCatalog builds the catalog. A nil db is the graceful default.
func NewAdCatalog(db *sql.DB, refresh time.Duration) *AdCatalog {
	if refresh <= 0 {
		refresh = 60 * time.Second
	}
	c := newEmptyAdCatalog()
	c.db = db
	c.refresh = refresh
	if db == nil {
		log.Printf("ad catalog: no DB handle — every /track/ad/ request serves the placement fallback")
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := c.reload(ctx); err != nil {
		log.Printf("ad catalog: initial load failed (serving fallbacks until next refresh): %v", err)
	}
	cancel()
	bg, bgCancel := context.WithCancel(context.Background())
	c.cancel = bgCancel
	go c.loop(bg)
	return c
}

func newEmptyAdCatalog() *AdCatalog {
	pl := make(map[string]AdPlacement, len(defaultAdPlacements))
	for k, v := range defaultAdPlacements {
		pl[k] = v
	}
	return &AdCatalog{
		creatives:  map[string]AdCreative{},
		placements: pl,
		allocs:     map[string]map[int]map[string]float64{},
		current:    map[string]int{},
		pins:       map[adPinKey]adPin{},
		seen:       map[string]struct{}{},
		now:        time.Now,
	}
}

// Close stops the refresh goroutine.
func (c *AdCatalog) Close() {
	if c != nil && c.cancel != nil {
		c.cancel()
	}
}

func (c *AdCatalog) loop(ctx context.Context) {
	t := time.NewTicker(c.refresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := c.reload(rctx); err != nil {
				log.Printf("ad catalog: reload failed (keeping prior catalog): %v", err)
			}
			cancel()
		}
	}
}

// reload reads the three catalog tables. All three are tiny (tens of rows).
// A failure keeps the prior catalog in full.
func (c *AdCatalog) reload(ctx context.Context) error {
	creatives := map[string]AdCreative{}
	rows, err := c.db.QueryContext(ctx, `
		SELECT id, offer_key, name, status, COALESCE(image_url,''), width, height, alt,
		       COALESCE(dest_url,''), everflow_offer_id, days_mt, isp_scope
		FROM mailing_ad_creatives`)
	if err != nil {
		return fmt.Errorf("creatives: %w", err)
	}
	for rows.Next() {
		var cr AdCreative
		var days pq.Int64Array
		var scope pq.StringArray
		if err := rows.Scan(&cr.ID, &cr.OfferKey, &cr.Name, &cr.Status, &cr.ImageURL, &cr.Width, &cr.Height,
			&cr.Alt, &cr.DestURL, &cr.EverflowOfferID, &days, &scope); err != nil {
			rows.Close()
			return fmt.Errorf("creatives scan: %w", err)
		}
		for _, d := range days {
			cr.DaysMT = append(cr.DaysMT, int(d))
		}
		cr.ISPScope = []string(scope)
		creatives[cr.ID] = cr
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	placements := map[string]AdPlacement{}
	for k, v := range defaultAdPlacements {
		placements[k] = v
	}
	rows, err = c.db.QueryContext(ctx, `
		SELECT slot_id, brand_code, brand_domain, isp, width, height, fallback_url,
		       COALESCE(fallback_image_url,''), creative_ids, active
		FROM mailing_ad_placements`)
	if err != nil {
		return fmt.Errorf("placements: %w", err)
	}
	for rows.Next() {
		var p AdPlacement
		var ids pq.StringArray
		if err := rows.Scan(&p.SlotID, &p.BrandCode, &p.BrandDomain, &p.ISP, &p.Width, &p.Height,
			&p.FallbackURL, &p.FallbackImageURL, &ids, &p.Active); err != nil {
			rows.Close()
			return fmt.Errorf("placements scan: %w", err)
		}
		p.CreativeIDs = []string(ids)
		placements[p.SlotID] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	allocs := map[string]map[int]map[string]float64{}
	current := map[string]int{}
	rows, err = c.db.QueryContext(ctx, `SELECT slot_id, version, weights FROM mailing_ad_allocations`)
	if err != nil {
		return fmt.Errorf("allocations: %w", err)
	}
	for rows.Next() {
		var slot string
		var ver int
		var raw []byte
		if err := rows.Scan(&slot, &ver, &raw); err != nil {
			rows.Close()
			return fmt.Errorf("allocations scan: %w", err)
		}
		w := map[string]float64{}
		if err := json.Unmarshal(raw, &w); err != nil {
			log.Printf("ad catalog: allocation %s v%d has unreadable weights (ignored): %v", slot, ver, err)
			continue
		}
		if allocs[slot] == nil {
			allocs[slot] = map[int]map[string]float64{}
		}
		allocs[slot][ver] = w
		if ver > current[slot] {
			current[slot] = ver
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	c.creatives, c.placements, c.allocs, c.current, c.loaded = creatives, placements, allocs, current, true
	c.mu.Unlock()
	return nil
}

// placement returns the slot's placement and whether it exists and is active.
func (c *AdCatalog) placement(slot string) (AdPlacement, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.placements[slot]
	return p, ok && p.Active
}

func (c *AdCatalog) currentVersion(slot string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.current[slot]
}

// resolvePin returns the allocation version pinned to (campaign, slot),
// pinning the current one on first sight. pinned=false means the request
// is served from the current allocation without a durable pin (no DB,
// malformed campaign id, write budget spent, DB error).
func (c *AdCatalog) resolvePin(ctx context.Context, campaign, slot string) (int, time.Time, bool) {
	now := c.now()
	key := adPinKey{campaign, slot}
	c.pinMu.Lock()
	if p, ok := c.pins[key]; ok {
		c.pinMu.Unlock()
		return p.version, p.pinnedAt, true
	}
	c.pinMu.Unlock()

	cur := c.currentVersion(slot)
	if c.db == nil {
		return cur, now, false
	}
	if _, err := uuid.Parse(campaign); err != nil {
		return cur, now, false
	}
	if !c.takePinBudget(now) {
		return cur, now, false
	}

	pctx, cancel := context.WithTimeout(ctx, adPinTimeout)
	defer cancel()
	var ver int
	var at time.Time
	err := c.db.QueryRowContext(pctx, `
		WITH ins AS (
			INSERT INTO mailing_ad_pins (campaign_id, slot_id, allocation_version, pinned_at)
			VALUES ($1, $2, $3, NOW())
			ON CONFLICT (campaign_id, slot_id) DO NOTHING
			RETURNING allocation_version, pinned_at
		)
		SELECT allocation_version, pinned_at FROM ins
		UNION ALL
		SELECT allocation_version, pinned_at FROM mailing_ad_pins WHERE campaign_id = $1 AND slot_id = $2
		LIMIT 1`, campaign, slot, cur).Scan(&ver, &at)
	if err != nil {
		log.Printf("ad catalog: pin %s/%s failed (serving current v%d unpinned): %v", campaign, slot, cur, err)
		return cur, now, false
	}
	c.pinMu.Lock()
	if len(c.pins) >= adPinCacheMax {
		c.pins = map[adPinKey]adPin{}
	}
	c.pins[key] = adPin{version: ver, pinnedAt: at}
	c.pinMu.Unlock()
	return ver, at, true
}

func (c *AdCatalog) takePinBudget(now time.Time) bool {
	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	if now.Sub(c.pinWindowStart) >= time.Minute {
		c.pinWindowStart = now
		c.pinWrites = 0
	}
	if c.pinWrites >= adPinBudgetPerMinute {
		return false
	}
	c.pinWrites++
	return true
}

// firstSeen reports whether this process has not served (campaign, slot,
// subscriber) before. Best-effort (per process, bounded); the lake keeps
// event_at so the true first fetch is recomputable downstream.
func (c *AdCatalog) firstSeen(campaign, slot, subscriber string) bool {
	k := campaign + "|" + slot + "|" + subscriber
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	if _, ok := c.seen[k]; ok {
		return false
	}
	if len(c.seen) >= adSeenMax {
		c.seen = map[string]struct{}{}
	}
	c.seen[k] = struct{}{}
	return true
}

// isoWeekdayMT is the ISO weekday (1=Mon .. 7=Sun) of t in America/Denver.
func isoWeekdayMT(t time.Time) int {
	wd := int(t.In(denverLoc).Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

// servable: status/link/image/ISP — everything but the day of week.
func adServable(cr AdCreative, p AdPlacement) bool {
	if cr.Status != AdStatusPlaceholder && cr.Status != AdStatusApproved {
		return false
	}
	if strings.TrimSpace(cr.DestURL) == "" || strings.TrimSpace(cr.ImageURL) == "" {
		return false
	}
	if len(cr.ISPScope) > 0 && p.ISP != "" {
		in := false
		for _, s := range cr.ISPScope {
			if strings.EqualFold(strings.TrimSpace(s), p.ISP) {
				in = true
				break
			}
		}
		if !in {
			return false
		}
	}
	return true
}

func adRunsOn(cr AdCreative, isoDay int) bool {
	if len(cr.DaysMT) == 0 {
		return true
	}
	for _, d := range cr.DaysMT {
		if d == isoDay {
			return true
		}
	}
	return false
}

// adHashUnit maps (slot, campaign, subscriber) to a uniform value in [0, 1).
func adHashUnit(slot, campaign, subscriber string) float64 {
	sum := sha256.Sum256([]byte(slot + "|" + campaign + "|" + subscriber))
	return float64(binary.BigEndian.Uint64(sum[:8])>>11) / float64(uint64(1)<<53)
}

// pick is the deterministic weighted choice. eligible = servable on isoDay,
// in id order; weights from the allocation version (missing = 0); if every
// eligible weight is 0 the eligible set is weighted equally. ok=false when
// nothing is eligible.
func (c *AdCatalog) pick(slot, campaign, subscriber string, version, isoDay int, exclude map[string]bool) (AdCreative, bool) {
	c.mu.RLock()
	p, ok := c.placements[slot]
	if !ok {
		c.mu.RUnlock()
		return AdCreative{}, false
	}
	weights := c.allocs[slot][version]
	var elig []AdCreative
	for _, id := range p.CreativeIDs {
		cr, ok := c.creatives[id]
		if ok && adServable(cr, p) && adRunsOn(cr, isoDay) && !exclude[adOfferKey(cr)] {
			elig = append(elig, cr)
		}
	}
	c.mu.RUnlock()
	if len(elig) == 0 {
		return AdCreative{}, false
	}
	sort.Slice(elig, func(i, j int) bool { return elig[i].ID < elig[j].ID })
	ws := make([]float64, len(elig))
	total := 0.0
	for i, cr := range elig {
		if w := weights[cr.ID]; w > 0 {
			ws[i] = w
			total += w
		}
	}
	if total <= 0 {
		for i := range ws {
			ws[i] = 1
		}
		total = float64(len(ws))
	}
	u := adHashUnit(slot, campaign, subscriber) * total
	acc := 0.0
	for i, w := range ws {
		acc += w
		if u < acc {
			return elig[i], true
		}
	}
	return elig[len(elig)-1], true
}

// adDecision is one resolved request: the placement, the pinned version, the
// pick (if any) and the pin's Denver weekday.
type adDecision struct {
	placement AdPlacement
	known     bool
	version   int
	pinned    bool
	pinDay    int
	creative  AdCreative
	picked    bool
}

func (c *AdCatalog) decide(ctx context.Context, slot, campaign, subscriber string) adDecision {
	p, known := c.placement(slot)
	d := adDecision{placement: p, known: known}
	if !known {
		return d
	}
	exclude := c.lowerSlotOffers(ctx, slot, campaign, subscriber)
	ver, at, pinned := c.resolvePin(ctx, campaign, slot)
	d.version, d.pinned, d.pinDay = ver, pinned, isoWeekdayMT(at)
	d.creative, d.picked = c.pick(slot, campaign, subscriber, ver, d.pinDay, exclude)
	return d
}

// adOfferKey is what "the same offer" means across the slots of one email:
// the offer_key (both variants of an offer share it); a house ad (or a row
// with no offer_key) is its own key, so two different articles may show.
func adOfferKey(cr AdCreative) string {
	if cr.Status == AdStatusPlaceholder || strings.TrimSpace(cr.OfferKey) == "" {
		return "id:" + cr.ID
	}
	return "offer:" + cr.OfferKey
}

// adSlotOrder splits "<group>-<n>" (ht-nl-gm-3 -> "ht-nl-gm", 3).
func adSlotOrder(slot string) (string, int, bool) {
	i := strings.LastIndex(slot, "-")
	if i <= 0 || i == len(slot)-1 {
		return "", 0, false
	}
	n := 0
	for _, ch := range slot[i+1:] {
		if ch < '0' || ch > '9' {
			return "", 0, false
		}
		n = n*10 + int(ch-'0')
		if n > 99 {
			return "", 0, false
		}
	}
	return slot[:i], n, n > 0
}

// lowerSlotOffers replays the picks of the lower-numbered slots of the same
// group for this (campaign, subscriber), in order, each excluding the ones
// before it, and returns their offer keys. One email therefore never shows
// the same offer twice, and because every input is pinned (version + pin
// day per campaign x slot) the image and the click recompute the same set.
func (c *AdCatalog) lowerSlotOffers(ctx context.Context, slot, campaign, subscriber string) map[string]bool {
	group, n, ok := adSlotOrder(slot)
	if !ok || n <= 1 {
		return nil
	}
	ex := map[string]bool{}
	for k := 1; k < n; k++ {
		lower := fmt.Sprintf("%s-%d", group, k)
		if _, known := c.placement(lower); !known {
			continue
		}
		ver, at, _ := c.resolvePin(ctx, campaign, lower)
		if cr, picked := c.pick(lower, campaign, subscriber, ver, isoWeekdayMT(at), ex); picked {
			ex[adOfferKey(cr)] = true
		}
	}
	return ex
}

// withAdAttribution appends the Everflow sub-tags in the postback contract
// (internal/api/everflow_postback_handler.go): sub1 = subscriber UUID,
// sub2 = ad creative id, sub3 = campaign UUID. sub4 (data source) and sub5
// (reserved) are left exactly as the advertiser link carries them. A
// malformed subscriber/campaign id is omitted rather than passed through.
func withAdAttribution(dest, subscriber, creativeID, campaign string) string {
	u, err := url.Parse(dest)
	if err != nil || u.Host == "" {
		return dest
	}
	q := u.Query()
	if _, err := uuid.Parse(subscriber); err == nil {
		q.Set("sub1", subscriber)
	}
	if creativeID != "" {
		q.Set("sub2", creativeID)
	}
	if _, err := uuid.Parse(campaign); err == nil {
		q.Set("sub3", campaign)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// defaultAds is used when the handler was built without SetAdCatalog: the
// compiled-in placements only, never a DB touch.
var defaultAds = newEmptyAdCatalog()

// SetAdCatalog wires the ad catalog (nil = compiled-in fallbacks only).
func (h *Handler) SetAdCatalog(c *AdCatalog) { h.ads = c }

func (h *Handler) adCatalog() *AdCatalog {
	if h.ads != nil {
		return h.ads
	}
	return defaultAds
}

// adParams reads the path; a trailing image extension on the subscriber is
// tolerated (some clients prefer an image-looking URL).
func adParams(r *http.Request) (slot, campaign, subscriber string) {
	slot = strings.ToLower(strings.TrimSpace(chi.URLParam(r, "slot")))
	campaign = strings.TrimSpace(chi.URLParam(r, "campaign"))
	subscriber = strings.TrimSpace(chi.URLParam(r, "subscriber"))
	for _, ext := range []string{".png", ".gif", ".jpg"} {
		subscriber = strings.TrimSuffix(subscriber, ext)
	}
	return
}

// adBrandRoot is brandRootFromHost plus the SES tracking prefix (t.m.<apex>),
// which the /o/ helper predates. Only the unknown-slot click uses it.
func adBrandRoot(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if strings.HasPrefix(h, "t.m.") {
		h = strings.TrimPrefix(h, "t.m.")
	}
	return brandRootFromHost(h)
}

func isGoogleImageProxy(ua string) bool {
	return strings.Contains(ua, "GoogleImageProxy")
}

// HandleAdImage — GET /track/ad/i/{slot}/{campaign}/{subscriber}: pick, record
// the impression, 302 to the CDN image.
func (h *Handler) HandleAdImage(w http.ResponseWriter, r *http.Request) {
	// no-store on every exit: the URL is unique per (slot, campaign, subscriber),
	// so Gmail's proxy must come back to us on each open instead of replaying a
	// cached 302 — that request IS the impression/open signal. The pick is
	// deterministic, so a re-fetch always resolves to the same creative.
	writeNoStore(w)
	slot, campaign, subscriber := adParams(r)
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("PANIC in HandleAdImage (recovered): %v", rec)
			h.servePixel(w)
		}
	}()
	cat := h.adCatalog()
	d := cat.decide(r.Context(), slot, campaign, subscriber)
	if !d.known {
		h.servePixel(w)
		return
	}
	img, creativeID, outcome := d.placement.FallbackImageURL, "", "fallback_none_eligible"
	if d.picked {
		img, creativeID, outcome = d.creative.ImageURL, d.creative.ID, "served"
	}
	if img == "" {
		h.servePixel(w)
		return
	}
	ua := r.UserAgent()
	prefetch := isGoogleImageProxy(ua) && cat.firstSeen(campaign, slot, subscriber)
	cfid, wafToken := edgeCorrelation(r)
	h.pub.Publish(r.Context(), TrackingEvent{
		EventType:       EventAdImpression,
		OrgID:           defaultOrgID.String(),
		CampaignID:      campaign,
		SubscriberID:    subscriber,
		LinkURL:         img,
		IPAddress:       realIP(r),
		UserAgent:       ua,
		CFRequestID:     cfid,
		WAFTokenPresent: wafToken,
		AdSlot:          slot,
		AdCreative:      creativeID,
		AdAllocVersion:  d.version,
		AdPrefetch:      &prefetch,
		AdBrand:         d.placement.BrandDomain,
		AdOutcome:       outcome,
		Timestamp:       time.Now().UTC(),
	})
	log.Printf("AD IMP slot=%s campaign=%s subscriber=%s creative=%s v=%d pinned=%t outcome=%s prefetch=%t",
		slot, campaign, subscriber, creativeID, d.version, d.pinned, outcome, prefetch)
	http.Redirect(w, r, img, http.StatusFound)
}

// HandleAdClick — GET /track/ad/c/{slot}/{campaign}/{subscriber}: the same
// pick as the image, the gateway decision exactly as /o/, an ad_click event,
// then 302 to the creative's destination with the Everflow sub-tags (or the
// placement fallback when nothing is eligible / the ad may not run today).
func (h *Handler) HandleAdClick(w http.ResponseWriter, r *http.Request) {
	writeNoStore(w)
	slot, campaign, subscriber := adParams(r)
	brandFallback := "https://" + adBrandRoot(r.Host) + "/"
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("PANIC in HandleAdClick (recovered): %v", rec)
			http.Redirect(w, r, brandFallback, http.StatusFound)
		}
	}()
	cat := h.adCatalog()
	d := cat.decide(r.Context(), slot, campaign, subscriber)
	if !d.known {
		log.Printf("AD CLICK unknown slot=%q -> brand root", slot)
		http.Redirect(w, r, brandFallback, http.StatusFound)
		return
	}
	dest, creativeID, outcome := d.placement.FallbackURL, "", "fallback_none_eligible"
	if d.picked {
		creativeID = d.creative.ID
		if adRunsOn(d.creative, isoWeekdayMT(cat.now())) {
			dest, outcome = withAdAttribution(d.creative.DestURL, subscriber, d.creative.ID, campaign), "served"
		} else {
			outcome = "fallback_off_day"
		}
	}
	if dest == "" {
		dest = brandFallback
	}

	decision := h.ipc.DecideSession(realIP(r), dest, subscriber, campaign)
	cfid, wafToken := edgeCorrelation(r)
	label := "human"
	if ClassifyClickAsMachine(r.UserAgent(), realIP(r), 0) {
		label = "machine"
	}
	h.pub.Publish(r.Context(), TrackingEvent{
		EventType:       EventAdClick,
		OrgID:           defaultOrgID.String(),
		CampaignID:      campaign,
		SubscriberID:    subscriber,
		LinkURL:         dest,
		IPAddress:       realIP(r),
		UserAgent:       r.UserAgent(),
		Actor:           label,
		GatewayAction:   decision.Action,
		CFRequestID:     cfid,
		WAFTokenPresent: wafToken,
		AdSlot:          slot,
		AdCreative:      creativeID,
		AdAllocVersion:  d.version,
		AdBrand:         d.placement.BrandDomain,
		AdOutcome:       outcome,
		Timestamp:       time.Now().UTC(),
	})
	gatewayCounters.count(decision)
	log.Printf("AD CLICK slot=%s campaign=%s subscriber=%s creative=%s v=%d pinned=%t outcome=%s gateway=%s actor=%s dest_host=%s cfid=%q",
		slot, campaign, subscriber, creativeID, d.version, d.pinned, outcome, gatewayActionLabel(decision), label, destHost(dest), cfid)
	if decision.Withhold {
		writeWithheld(w)
		return
	}
	http.Redirect(w, r, dest, http.StatusFound)
}
