package tracking

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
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
		a, ok := c.pick(adSlot, campUUID, adSub(i), 1, 5)
		b, _ := c.pick(adSlot, campUUID, adSub(i), 1, 5)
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
		if a, _ := c.pick(adSlot, campUUID, adSub(i), 2, 5); a.ID != "ign-adap-a" {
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
		if cc := img.Header().Get("Cache-Control"); cc != adImageCacheControl {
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
		if a, _ := sat.pick(adSlot, campUUID, adSub(i), 1, isoWeekdayMT(adSaturday)); a.ID == "ign-adap-a" {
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
