package tracking

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"

	"github.com/ignite/sparkpost-monitor/internal/analytics"
)

const adSlot = "ht-nl-gm-1"

// Fixed instants in America/Denver.
var (
	adFriday   = time.Date(2026, 12, 11, 10, 0, 0, 0, denverLoc) // Fri
	adSaturday = time.Date(2026, 12, 12, 10, 0, 0, 0, denverLoc) // Sat
)

func testAdCatalog(now time.Time) *AdCatalog {
	c := newEmptyAdCatalog()
	c.now = func() time.Time { return now }
	p := defaultAdPlacements[adSlot]
	p.CreativeIDs = []string{"house-a", "house-b", "ign-adap-a", "ign-pending", "ign-paused"}
	c.placements[adSlot] = p
	c.creatives = map[string]AdCreative{
		"house-a":     {ID: "house-a", Status: AdStatusPlaceholder, ImageURL: "https://img.example/house-a.png", DestURL: "https://www.historythinking.com/blog/a", ISPScope: []string{"gmail"}},
		"house-b":     {ID: "house-b", Status: AdStatusPlaceholder, ImageURL: "https://img.example/house-b.png", DestURL: "https://www.historythinking.com/blog/b", ISPScope: []string{"gmail"}},
		"ign-adap-a":  {ID: "ign-adap-a", Status: AdStatusApproved, ImageURL: "https://img.example/adap.png", DestURL: "https://adv.example/X/Y/?source_id=email", DaysMT: []int{1, 2, 3, 4, 5}, ISPScope: []string{"gmail"}},
		"ign-pending": {ID: "ign-pending", Status: AdStatusPendingApproval, ImageURL: "https://img.example/p.png", DestURL: "https://adv.example/p"},
		"ign-paused":  {ID: "ign-paused", Status: AdStatusPaused, ImageURL: "https://img.example/q.png", DestURL: "https://adv.example/q"},
	}
	c.allocs = map[string]map[int]map[string]float64{adSlot: {
		1: {"house-a": 1, "house-b": 1, "ign-adap-a": 1, "ign-pending": 5, "ign-paused": 5},
		2: {"house-a": 0, "house-b": 0, "ign-adap-a": 1},
	}}
	c.current = map[string]int{adSlot: 1}
	return c
}

func adSub(i int) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprint("sub", i))).String()
}

func doAd(h *Handler, kind, slot, camp, sub, ua string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/track/ad/"+kind+"/"+slot+"/"+camp+"/"+sub, nil)
	req.Host = "t.m.historythinking.com"
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	return rec
}

func TestAdPick_DeterministicAndWeighted(t *testing.T) {
	c := testAdCatalog(adFriday)
	counts := map[string]int{}
	for i := 0; i < 3000; i++ {
		a, ok := c.pick(adSlot, campUUID, adSub(i), 1, 5, nil)
		b, _ := c.pick(adSlot, campUUID, adSub(i), 1, 5, nil)
		if !ok || a.ID != b.ID {
			t.Fatalf("pick not deterministic for sub %d: %q vs %q", i, a.ID, b.ID)
		}
		counts[a.ID]++
	}
	if counts["ign-pending"]+counts["ign-paused"] != 0 {
		t.Fatalf("pending/paused creatives served: %v", counts)
	}
	for _, id := range []string{"house-a", "house-b", "ign-adap-a"} {
		if counts[id] < 850 || counts[id] > 1150 { // 1/3 each of 3000, generous band
			t.Fatalf("weights not honoured: %v", counts)
		}
	}
	// version 2 puts all weight on ign-adap-a
	for i := 0; i < 200; i++ {
		if a, _ := c.pick(adSlot, campUUID, adSub(i), 2, 5, nil); a.ID != "ign-adap-a" {
			t.Fatalf("v2 pick = %s", a.ID)
		}
	}
}

func TestAdClickMatchesImpressionPick(t *testing.T) {
	pub := &capturePublisher{}
	h := NewHandler(pub, nil)
	cat := testAdCatalog(adFriday)
	h.SetAdCatalog(cat)
	for i := 0; i < 300; i++ {
		sub := adSub(i)
		img := doAd(h, "i", adSlot, campUUID, sub, "Mozilla/5.0 (Windows NT 5.1; rv:11.0) Gecko Firefox/11.0 (via ggpht.com GoogleImageProxy)")
		if img.Code != http.StatusFound {
			t.Fatalf("image status %d", img.Code)
		}
		if cc := img.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") || strings.Contains(cc, "max-age=86400") {
			t.Fatalf("image Cache-Control %q", cc)
		}
		imp, _ := pub.last()
		clk := doAd(h, "c", adSlot, campUUID, sub, uaBrowser)
		ev, _ := pub.last()
		if imp.AdCreative == "" || imp.AdCreative != ev.AdCreative {
			t.Fatalf("sub %d: impression creative %q != click creative %q", i, imp.AdCreative, ev.AdCreative)
		}
		want := cat.creatives[imp.AdCreative]
		if img.Header().Get("Location") != want.ImageURL {
			t.Fatalf("image Location %q, want %q", img.Header().Get("Location"), want.ImageURL)
		}
		loc, _ := url.Parse(clk.Header().Get("Location"))
		if loc.Host != adHost(want.DestURL) {
			t.Fatalf("click went to %s, want host of %s", loc, want.DestURL)
		}
		if imp.EventType != EventAdImpression || ev.EventType != EventAdClick || ev.AdOutcome != "served" {
			t.Fatalf("events: %+v / %+v", imp, ev)
		}
		if imp.AdPrefetch == nil || !*imp.AdPrefetch {
			t.Fatalf("first GoogleImageProxy fetch not flagged prefetch")
		}
	}
	// a second proxy fetch of the same key is not a prefetch
	doAd(h, "i", adSlot, campUUID, adSub(0), "GoogleImageProxy")
	if ev, _ := pub.last(); ev.AdPrefetch == nil || *ev.AdPrefetch {
		t.Fatalf("repeat fetch flagged prefetch")
	}
}

func adHost(s string) string { u, _ := url.Parse(s); return u.Host }

func TestAdClickAttributionParams(t *testing.T) {
	// postback contract: sub1 = subscriber, sub2 = ad creative id, sub3 = campaign;
	// sub4 (data source) and sub5 (reserved) pass through untouched.
	got := withAdAttribution("https://adv.example/X/Y/?source_id=email&sub4=ds-7&sub5=keep", subUUID, "ign-adap-a", campUUID)
	u, _ := url.Parse(got)
	q := u.Query()
	for k, v := range map[string]string{"source_id": "email", "sub1": subUUID, "sub2": "ign-adap-a", "sub3": campUUID, "sub4": "ds-7", "sub5": "keep"} {
		if q.Get(k) != v {
			t.Fatalf("%s = %q want %q (url %s)", k, q.Get(k), v, got)
		}
	}
	if got := withAdAttribution("https://adv.example/X", subUUID, "c1", campUUID); adRawQuery(got) != "sub1="+subUUID+"&sub2=c1&sub3="+campUUID {
		t.Fatalf("must not add sub4/sub5: %s", got)
	}
	// malformed ids (an unrendered merge tag) are dropped, never passed through
	got = withAdAttribution("https://adv.example/X", "{{subscriber.id}}", "c1", "not-a-uuid")
	q, _ = url.ParseQuery(adRawQuery(got))
	if q.Has("sub1") || q.Has("sub3") || q.Get("sub2") != "c1" {
		t.Fatalf("malformed ids leaked: %s", got)
	}
}

func adRawQuery(s string) string { u, _ := url.Parse(s); return u.RawQuery }

func TestAdWeekendEligibility(t *testing.T) {
	// Pinned on Saturday: American Dream (M-F) is never picked.
	sat := testAdCatalog(adSaturday)
	for i := 0; i < 1000; i++ {
		if a, _ := sat.pick(adSlot, campUUID, adSub(i), 1, isoWeekdayMT(adSaturday), nil); a.ID == "ign-adap-a" {
			t.Fatalf("M-F creative picked on a Saturday pin")
		}
	}
	// Pinned Friday (pin cache), clicked Saturday: the pick is still American
	// Dream (image/click agree) but the click goes to the placement fallback.
	pub := &capturePublisher{}
	h := NewHandler(pub, nil)
	c := testAdCatalog(adSaturday)
	c.pins[adPinKey{campUUID, adSlot}] = adPin{version: 2, pinnedAt: adFriday} // v2 = all weight on adap
	h.SetAdCatalog(c)
	img := doAd(h, "i", adSlot, campUUID, subUUID, "")
	if img.Header().Get("Location") != "https://img.example/adap.png" {
		t.Fatalf("Friday-pinned image = %s", img.Header().Get("Location"))
	}
	clk := doAd(h, "c", adSlot, campUUID, subUUID, uaBrowser)
	if got := clk.Header().Get("Location"); got != defaultAdPlacements[adSlot].FallbackURL {
		t.Fatalf("Saturday click went to %s, want fallback", got)
	}
	if ev, _ := pub.last(); ev.AdOutcome != "fallback_off_day" || ev.AdCreative != "ign-adap-a" {
		t.Fatalf("event %+v", ev)
	}
	// Same pin, clicked Friday: the advertiser.
	c.now = func() time.Time { return adFriday }
	clk = doAd(h, "c", adSlot, campUUID, subUUID, uaBrowser)
	if adHost(clk.Header().Get("Location")) != "adv.example" {
		t.Fatalf("Friday click went to %s", clk.Header().Get("Location"))
	}
}

func TestAdNoDBFallback(t *testing.T) {
	pub := &capturePublisher{}
	h := NewHandler(pub, nil)
	h.SetAdCatalog(NewAdCatalog(nil, time.Minute))
	img := doAd(h, "i", adSlot, campUUID, subUUID, "")
	if img.Code != http.StatusFound || img.Header().Get("Location") != defaultAdPlacements[adSlot].FallbackImageURL {
		t.Fatalf("no-DB image: %d %s", img.Code, img.Header().Get("Location"))
	}
	clk := doAd(h, "c", adSlot, campUUID, subUUID, uaBrowser)
	if clk.Code != http.StatusFound || clk.Header().Get("Location") != defaultAdPlacements[adSlot].FallbackURL {
		t.Fatalf("no-DB click: %d %s", clk.Code, clk.Header().Get("Location"))
	}
	if ev, _ := pub.last(); ev.AdOutcome != "fallback_none_eligible" {
		t.Fatalf("outcome %q", ev.AdOutcome)
	}
	// A handler that never had SetAdCatalog behaves the same way.
	h2 := NewHandler(pub, nil)
	if r := doAd(h2, "c", adSlot, campUUID, subUUID, ""); r.Header().Get("Location") != defaultAdPlacements[adSlot].FallbackURL {
		t.Fatalf("unset catalog click: %s", r.Header().Get("Location"))
	}
	// Unknown slot: 1x1 gif, brand-root click, never a 5xx.
	if r := doAd(h, "i", "nope", campUUID, subUUID, ""); r.Code != http.StatusOK || r.Header().Get("Content-Type") != "image/gif" {
		t.Fatalf("unknown slot image: %d %s", r.Code, r.Header().Get("Content-Type"))
	}
	if r := doAd(h, "c", "nope", campUUID, subUUID, ""); r.Header().Get("Location") != "https://historythinking.com/" {
		t.Fatalf("unknown slot click: %s", r.Header().Get("Location"))
	}
}

func TestAdPinWrittenOnceAndHonoured(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := testAdCatalog(adFriday)
	c.db = db
	// current is v1, but the campaign was pinned earlier at v2 (all weight adap).
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO mailing_ad_pins")).
		WithArgs(campUUID, adSlot, 1).
		WillReturnRows(sqlmock.NewRows([]string{"allocation_version", "pinned_at"}).AddRow(2, adFriday))
	pub := &capturePublisher{}
	h := NewHandler(pub, nil)
	h.SetAdCatalog(c)
	for i := 0; i < 20; i++ { // one DB round-trip, then the in-memory pin
		r := doAd(h, "i", adSlot, campUUID, adSub(i), "")
		if r.Header().Get("Location") != "https://img.example/adap.png" {
			t.Fatalf("pinned v2 not honoured: %s", r.Header().Get("Location"))
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if ev, _ := pub.last(); ev.AdAllocVersion != 2 {
		t.Fatalf("event version %d", ev.AdAllocVersion)
	}
	// A malformed campaign id never reaches the DB (no expectation set).
	doAd(h, "i", adSlot, "{{campaign.id}}", subUUID, "")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdPinBudget(t *testing.T) {
	c := testAdCatalog(adFriday)
	n := 0
	for i := 0; i < adPinBudgetPerMinute+50; i++ {
		if c.takePinBudget(adFriday) {
			n++
		}
	}
	if n != adPinBudgetPerMinute {
		t.Fatalf("budget allowed %d", n)
	}
	if !c.takePinBudget(adFriday.Add(time.Minute)) {
		t.Fatalf("budget did not reset")
	}
}

func TestAdLakeEvent(t *testing.T) {
	pf := true
	ts := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC)
	imp := TrackingEvent{EventType: EventAdImpression, CampaignID: campUUID, SubscriberID: subUUID, AdSlot: adSlot,
		AdCreative: "ign-adap-a", AdAllocVersion: 3, AdPrefetch: &pf, AdBrand: "historythinking.com", AdOutcome: "served",
		LinkURL: "https://img.example/adap.png", Timestamp: ts}
	ev := adLakeEvent(imp)
	if ev.EventType != "ad_impression" || ev.Variant != "ad:ht-nl-gm-1:ign-adap-a:v3" || ev.Source != "app" ||
		ev.IsMachineClick == nil || !*ev.IsMachineClick || ev.Brand != "historythinking.com" {
		t.Fatalf("impression row %+v", ev)
	}
	if again := adLakeEvent(imp); again.EventUID != ev.EventUID {
		t.Fatalf("event_uid not deterministic")
	}
	clk := imp
	clk.EventType, clk.Actor, clk.AdPrefetch, clk.GatewayAction = EventAdClick, "human", nil, "shadow_withheld"
	ce := adLakeEvent(clk)
	if ce.EventType != "ad_click" || ce.IsMachineClick == nil || *ce.IsMachineClick || ce.EventUID == ev.EventUID ||
		ce.DSNDiag != "outcome=served;gateway=shadow_withheld" {
		t.Fatalf("click row %+v", ce)
	}
	// processAd emits exactly one lake row and never touches the DB (nil db).
	var got []analytics.Event
	prev := adLakeEmit
	adLakeEmit = func(e analytics.Event) { got = append(got, e) }
	defer func() { adLakeEmit = prev }()
	c := &Consumer{}
	if err := c.processEvent(nil, clk); err != nil || len(got) != 1 || got[0].EventType != "ad_click" {
		t.Fatalf("processEvent: err=%v rows=%d", err, len(got))
	}
}

// threeSlotCatalog: slots -1/-2/-3 sharing one catalog of 4 offers (offer
// "adap" has two variants) plus a house ad.
func threeSlotCatalog(now time.Time) *AdCatalog {
	c := newEmptyAdCatalog()
	c.now = func() time.Time { return now }
	ids := []string{"house-a", "adap-a", "adap-b", "oir-a", "pg-a", "fid-a"}
	c.creatives = map[string]AdCreative{
		"house-a": {ID: "house-a", OfferKey: "ht-house", Status: AdStatusPlaceholder, ImageURL: "https://img.example/h.png", DestURL: "https://www.historythinking.com/blog/a"},
		"adap-a":  {ID: "adap-a", OfferKey: "adap", Status: AdStatusApproved, ImageURL: "https://img.example/aa.png", DestURL: "https://adv.example/adap"},
		"adap-b":  {ID: "adap-b", OfferKey: "adap", Status: AdStatusApproved, ImageURL: "https://img.example/ab.png", DestURL: "https://adv.example/adap"},
		"oir-a":   {ID: "oir-a", OfferKey: "oir", Status: AdStatusApproved, ImageURL: "https://img.example/o.png", DestURL: "https://adv.example/oir"},
		"pg-a":    {ID: "pg-a", OfferKey: "pg", Status: AdStatusApproved, ImageURL: "https://img.example/p.png", DestURL: "https://adv.example/pg", DaysMT: []int{1, 2, 3, 4, 5}},
		"fid-a":   {ID: "fid-a", OfferKey: "fid", Status: AdStatusApproved, ImageURL: "https://img.example/f.png", DestURL: "https://adv.example/fid"},
	}
	c.allocs = map[string]map[int]map[string]float64{}
	for _, s := range []string{"ht-nl-gm-1", "ht-nl-gm-2", "ht-nl-gm-3"} {
		p := defaultAdPlacements[s]
		p.CreativeIDs = ids
		c.placements[s] = p
		c.allocs[s] = map[int]map[string]float64{1: {"house-a": 1, "adap-a": 3, "adap-b": 3, "oir-a": 1, "pg-a": 1, "fid-a": 1}}
		c.current[s] = 1
	}
	return c
}

func TestAdThreeSlots_NeverTheSameOfferTwice(t *testing.T) {
	for _, now := range []time.Time{adFriday, adSaturday} {
		c := threeSlotCatalog(now)
		for i := 0; i < 2000; i++ {
			seen := map[string]bool{}
			for _, s := range []string{"ht-nl-gm-1", "ht-nl-gm-2", "ht-nl-gm-3"} {
				d := c.decide(t.Context(), s, campUUID, adSub(i))
				if !d.picked {
					t.Fatalf("%s sub %d: nothing picked", s, i)
				}
				k := adOfferKey(d.creative)
				if seen[k] {
					t.Fatalf("sub %d: offer %s shown twice (%s)", i, k, s)
				}
				seen[k] = true
				if now.Equal(adSaturday) && d.creative.ID == "pg-a" {
					t.Fatalf("pg-a is Mon-Fri only")
				}
			}
		}
	}
}

func TestAdThreeSlots_ClickMatchesImagePerSlot(t *testing.T) {
	c := threeSlotCatalog(adFriday)
	h := NewHandler(&capturePublisher{}, nil)
	h.SetAdCatalog(c)
	for i := 0; i < 50; i++ {
		// out of order on purpose: slot 3 first, then 1, then 2
		for _, s := range []string{"ht-nl-gm-3", "ht-nl-gm-1", "ht-nl-gm-2"} {
			img := doAd(h, "i", s, campUUID, adSub(i), "")
			clk := doAd(h, "c", s, campUUID, adSub(i), "")
			want := c.decide(t.Context(), s, campUUID, adSub(i)).creative
			if img.Header().Get("Location") != want.ImageURL {
				t.Fatalf("%s sub %d: image %s want %s", s, i, img.Header().Get("Location"), want.ImageURL)
			}
			if got := clk.Header().Get("Location"); adHost(got) != adHost(want.DestURL) || adRawQuery(got) == "" ||
				!regexp.MustCompile(`sub2=`+regexp.QuoteMeta(want.ID)+`(&|$)`).MatchString(adRawQuery(got)) {
				t.Fatalf("%s sub %d: click %s does not match the image's creative %s", s, i, got, want.ID)
			}
		}
	}
}

func TestAdThreeSlots_FallbackWhenOffersRunOut(t *testing.T) {
	c := threeSlotCatalog(adFriday)
	for _, s := range []string{"ht-nl-gm-1", "ht-nl-gm-2", "ht-nl-gm-3"} {
		p := c.placements[s]
		p.CreativeIDs = []string{"adap-a", "adap-b"} // a single offer for three slots
		c.placements[s] = p
	}
	if d := c.decide(t.Context(), "ht-nl-gm-1", campUUID, adSub(1)); !d.picked {
		t.Fatal("slot 1 must pick the one offer")
	}
	for _, s := range []string{"ht-nl-gm-2", "ht-nl-gm-3"} {
		if d := c.decide(t.Context(), s, campUUID, adSub(1)); d.picked {
			t.Fatalf("%s must fall back (offer already shown), picked %s", s, d.creative.ID)
		}
	}
}

func TestAdSlotOrder(t *testing.T) {
	for in, want := range map[string]int{"ht-nl-gm-1": 1, "ht-nl-gm-3": 3, "x-12": 12} {
		if g, n, ok := adSlotOrder(in); !ok || n != want || g == "" {
			t.Fatalf("%s -> %q %d %t", in, g, n, ok)
		}
	}
	for _, bad := range []string{"ht", "ht-", "ht-x", "-3", "ht-100"} {
		if _, _, ok := adSlotOrder(bad); ok {
			t.Fatalf("%q must not parse", bad)
		}
	}
}
