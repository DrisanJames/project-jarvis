package tracking

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ignite/sparkpost-monitor/internal/analytics"
)

// adEventNS namespaces the deterministic lake event_uid of ad events, so an
// SQS redelivery of the same message collapses under COUNT(DISTINCT event_uid).
var adEventNS = uuid.MustParse("6f1d3c52-4a9e-4b7e-9d1a-ad0000000001")

// adLakeEvent maps an ad_impression / ad_click tracking event onto one row of
// ignite_analytics.email_events (source='app'). No Glue change: the ad fields
// ride existing columns —
//
//	variant          "ad:<slot>:<creative>:v<allocation version>"  (creative "" = fallback served)
//	link_url         impression: the image served · click: the final destination (sub-tags included)
//	brand            the placement's brand domain
//	is_machine_click impression: the prefetch flag (GoogleImageProxy, first fetch) · click: machine label
//	dsn_diag         "outcome=<served|fallback_*>;gateway=<action>"
//
// agents/ads/optimize.py parses variant; keep the two in step.
func adLakeEvent(evt TrackingEvent) analytics.Event {
	ts := evt.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	uid := uuid.NewSHA1(adEventNS, []byte(strings.Join([]string{
		string(evt.EventType), evt.CampaignID, evt.SubscriberID, evt.AdSlot, evt.AdCreative,
		ts.UTC().Format(time.RFC3339Nano), evt.IPAddress,
	}, "|")))
	var machine *bool
	if evt.EventType == EventAdImpression {
		machine = evt.AdPrefetch
	} else {
		m := evt.Actor == "machine"
		machine = &m
	}
	return analytics.Event{
		EventUID:       "ad:" + uid.String(),
		CampaignID:     evt.CampaignID,
		SubscriberID:   evt.SubscriberID,
		Brand:          evt.AdBrand,
		EventType:      string(evt.EventType),
		DSNDiag:        fmt.Sprintf("outcome=%s;gateway=%s", evt.AdOutcome, evt.GatewayAction),
		LinkURL:        evt.LinkURL,
		SourceIP:       evt.IPAddress,
		Variant:        fmt.Sprintf("ad:%s:%s:v%d", evt.AdSlot, evt.AdCreative, evt.AdAllocVersion),
		EventAt:        ts.UTC().Format(time.RFC3339),
		IsMachineClick: machine,
		Source:         "app",
	}
}

// adLakeEmit is the lake sink seam (tests replace it).
var adLakeEmit = analytics.Emit

// processAd sends an ad event to the lake ONLY — no Postgres write, no
// engagement counters (the hot primary is at its IOPS ceiling; the optimizer
// reads the lake). The SES click wrap already records the human click on the
// newsletter itself.
func (c *Consumer) processAd(_ context.Context, evt TrackingEvent) error {
	adLakeEmit(adLakeEvent(evt))
	return nil
}
