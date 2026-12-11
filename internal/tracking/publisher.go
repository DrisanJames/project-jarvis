package tracking

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

type EventType string

const (
	EventOpen        EventType = "opened"
	EventClick       EventType = "clicked"
	EventUnsubscribe EventType = "unsubscribed"
	// EventOfferOptout is a recipient's confirmed (POST) opt-out from ONE
	// offer via /track/optout — offer-level only, never a brand unsubscribe
	// (2026-12-09). The consumer writes mailing_offer_suppressions + the
	// Optizmo push outbox.
	EventOfferOptout EventType = "offer_optout"
)

type TrackingEvent struct {
	EventType    EventType `json:"event_type"`
	OrgID        string    `json:"org_id"`
	CampaignID   string    `json:"campaign_id"`
	SubscriberID string    `json:"subscriber_id"`
	EmailID      string    `json:"email_id,omitempty"`
	LinkURL      string    `json:"link_url,omitempty"`
	IPAddress    string    `json:"ip_address"`
	UserAgent    string    `json:"user_agent"`
	// Actor is a TELEMETRY-ONLY label ("human" | "machine") set by the offer
	// redirect path from ClassifyClickAsMachine. It NEVER changes what is
	// served — no cloaking — and is purely a hint for downstream analytics.
	// omitempty keeps every existing open/click/unsub event byte-identical on
	// the wire, so the SQS consumer (which ignores this field) is unaffected.
	Actor string `json:"actor,omitempty"`
	// GatewayAction records the OFFER GATEWAY's decision for this request:
	// "" (forwarded normally), "shadow_withheld" (classified 'scanner' but
	// forwarded because GATEWAY_ENFORCE is unset), or "withheld" (the
	// advertiser hop was actually suppressed). See gateway.go invariant 4: a
	// withheld click is still published, because we suppress the ADVERTISER's
	// visibility, never our own.
	//
	// omitempty, exactly like Actor above, so every forwarded open/click/unsub
	// event stays byte-identical on the wire and the SQS consumer — which
	// ignores unknown fields — is unaffected.
	GatewayAction string `json:"gateway_action,omitempty"`
	// CFRequestID is the CloudFront request id (X-Amz-Cf-Id) of the click
	// request, the join key between this event, the tracking service's
	// GATEWAY line and the WAF logs (2026-09-13 WAF Bot Control REQ §2.2).
	// Empty for requests that did not pass CloudFront (direct-origin hosts).
	CFRequestID string `json:"cf_request_id,omitempty"`
	// WAFTokenPresent records whether the request carried an aws-waf-token
	// cookie — PRESENCE ONLY, never the value. nil when the request carried
	// neither the CloudFront request id nor the cookie, so an event from a
	// request that never touched the edge stays byte-identical on the wire
	// (same omitempty contract as Actor and GatewayAction above).
	WAFTokenPresent *bool `json:"waf_token_present,omitempty"`
	// PixelPos is the open pixel's position marker ("t" top, "b" bottom, ""
	// unmarked — pixelpos.go). Opens only. omitempty, same contract as Actor /
	// GatewayAction: an unmarked open is byte-identical on the wire.
	PixelPos string `json:"pixel_pos,omitempty"`
	// OfferID is the mailing_offers id an offer opt-out applies to. Offer
	// opt-out events only; omitempty keeps every other event byte-identical.
	OfferID string `json:"offer_id,omitempty"`
	// IPClass is the tracking service's ignite_ip_classification class for
	// the request IP at the time of an offer opt-out ("scanner", "hosting",
	// ...; "" = unclassified). A 'scanner' opt-out is honoured in OUR
	// suppression but held from the Optizmo push. Offer opt-outs only.
	IPClass string `json:"ip_class,omitempty"`
	// Display-ad slot fields (ads.go, REQ 2026-12-11). ad_impression /
	// ad_click events only; omitempty keeps every other event byte-identical.
	AdSlot         string `json:"ad_slot,omitempty"`
	AdCreative     string `json:"ad_creative,omitempty"`
	AdAllocVersion int    `json:"ad_alloc_version,omitempty"`
	// AdPrefetch: impression fetched by GoogleImageProxy on this process's
	// first sight of (campaign, slot, subscriber). Impressions only.
	AdPrefetch *bool  `json:"ad_prefetch,omitempty"`
	AdBrand    string `json:"ad_brand,omitempty"`
	// AdOutcome: served | fallback_none_eligible | fallback_off_day.
	AdOutcome string    `json:"ad_outcome,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

type Publisher struct {
	client   *sqs.Client
	queueURL string
}

func NewPublisher(client *sqs.Client, queueURL string) *Publisher {
	return &Publisher{client: client, queueURL: queueURL}
}

func (p *Publisher) Publish(ctx context.Context, evt TrackingEvent) {
	body, err := json.Marshal(evt)
	if err != nil {
		log.Printf("ERROR marshal tracking event: %v", err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := p.client.SendMessage(ctx, &sqs.SendMessageInput{
			QueueUrl:    aws.String(p.queueURL),
			MessageBody: aws.String(string(body)),
		})
		if err != nil {
			log.Printf("ERROR publishing to SQS: %v", err)
		}
	}()
}
