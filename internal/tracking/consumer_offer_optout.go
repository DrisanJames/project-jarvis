package tracking

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"strings"

	"github.com/google/uuid"
)

// Offer opt-out consumer (2026-12-09). Writes, idempotently:
//
//  1. mailing_offer_suppressions (offer_id, subscriber_id) reason
//     'advertiser_optout', source 'offer_optout_link' — the set the planner
//     (pmta_campaign_planner) and the send worker already enforce per offer.
//     OFFER-LEVEL ONLY: no brand, global or subscriber-status write.
//  2. mailing_offer_optout_outbox — one row per (offer, subscriber), the
//     ledger a later Optizmo push reads. push_eligible=false when the POST
//     came from a 'scanner'-class IP: honoured in OUR suppression, never pushed
//     to the advertiser's list. A later non-scanner POST upgrades it.
//  3. The task's in-memory per-offer Bloom (when wired).
//
// A DB error returns the error so the SQS message is redelivered; an unknown
// subscriber or offer (proof sends carry placeholder ids) is logged and dropped.

const (
	offerOptoutReason = "advertiser_optout"
	offerOptoutSource = "offer_optout_link"
)

func offerOptoutPushEligible(ipClass string) bool {
	return strings.ToLower(strings.TrimSpace(ipClass)) != ClassScanner
}

func emailMD5(email string) string {
	h := md5.Sum([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(h[:])
}

func (c *Consumer) processOfferOptout(ctx context.Context, evt TrackingEvent) error {
	orgID := resolveOrgID(evt.OrgID, EventOfferOptout)
	subscriberID, serr := uuid.Parse(evt.SubscriberID)
	offerID, oerr := uuid.Parse(evt.OfferID)
	if serr != nil || oerr != nil || offerID == uuid.Nil {
		log.Printf("OFFER_OPTOUT dropped: unparseable ids subscriber=%q offer=%q", evt.SubscriberID, evt.OfferID)
		return nil
	}

	var email string
	err := c.db.QueryRowContext(ctx, `SELECT email FROM mailing_subscribers WHERE id = $1`, subscriberID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && strings.TrimSpace(email) == "") {
		log.Printf("OFFER_OPTOUT dropped: unknown subscriber=%s offer=%s", subscriberID, offerID)
		return nil
	}
	if err != nil {
		return err
	}

	var offerExists bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mailing_offers WHERE id = $1)`, offerID).Scan(&offerExists); err != nil {
		return err
	}
	if !offerExists {
		log.Printf("OFFER_OPTOUT dropped: unknown offer=%s subscriber=%s", offerID, subscriberID)
		return nil
	}

	md5Hex := emailMD5(email)
	if _, err := c.db.ExecContext(ctx, `
		INSERT INTO mailing_offer_suppressions (organization_id, offer_id, subscriber_id, email_hash, reason, source)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (offer_id, subscriber_id) DO NOTHING
	`, orgID, offerID, subscriberID, md5Hex, offerOptoutReason, offerOptoutSource); err != nil {
		return err
	}

	eligible := offerOptoutPushEligible(evt.IPClass)
	if _, err := c.db.ExecContext(ctx, `
		INSERT INTO mailing_offer_optout_outbox
			(organization_id, offer_id, subscriber_id, email_md5, campaign_id, ip_address, ip_class, push_eligible, first_seen_at, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		ON CONFLICT (offer_id, subscriber_id) DO UPDATE SET
			push_eligible = mailing_offer_optout_outbox.push_eligible OR EXCLUDED.push_eligible,
			ip_class      = CASE WHEN EXCLUDED.push_eligible AND NOT mailing_offer_optout_outbox.push_eligible
			                     THEN EXCLUDED.ip_class ELSE mailing_offer_optout_outbox.ip_class END,
			hits          = mailing_offer_optout_outbox.hits + 1,
			last_seen_at  = EXCLUDED.last_seen_at
	`, orgID, offerID, subscriberID, md5Hex, evt.CampaignID, evt.IPAddress, evt.IPClass, eligible, evt.Timestamp); err != nil {
		return err
	}

	bloom := false
	if b := c.getOfferBloom(); b != nil {
		bloom = b.AddHashesToBloom(offerID.String(), []string{md5Hex})
	}
	log.Printf("PROCESSED OFFER_OPTOUT: offer=%s subscriber=%s push_eligible=%t ip_class=%q bloom=%t",
		offerID, subscriberID, eligible, evt.IPClass, bloom)
	return nil
}
