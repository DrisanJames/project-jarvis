package tracking

// Per-offer opt-out link (operator GO 2026-12-09).
//
//	GET  /track/optout/{data}/{sig}  -> one confirmation page, NO state change
//	POST /track/optout/{data}/{sig}  -> records the opt-out (EventOfferOptout)
//
// {data} = base64url("org|campaign|subscriber|offer"), {sig} = the standard
// /track/* "enc" HMAC (worker.GenerateOfferOptoutURL). Unlike /track/unsubscribe
// the signature is ENFORCED in every mode: a forged token must never reach our
// offer suppression or, later, an advertiser's Optizmo list.
//
// Scope is OFFER-LEVEL ONLY: the consumer writes mailing_offer_suppressions for
// (offer, subscriber) — never a brand or global unsubscribe.
//
// Scanner safety: mail-client prefetchers and link scanners issue GETs; a GET
// renders a page with a POST button and publishes nothing. A POST from an IP
// the offer gateway classifies 'scanner' is still honoured (fail toward the
// person) but carries IPClass so the consumer holds it from the Optizmo push.
// Not a List-Unsubscribe target, so RFC 8058 one-click does not apply.

import (
	"encoding/base64"
	"html"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// offerOptoutToken is the decoded, validated {data} of an opt-out link.
type offerOptoutToken struct {
	OrgID, CampaignID, SubscriberID, OfferID string
}

// parseOfferOptoutToken verifies the signature (always enforced) and decodes
// the 4-part token. ok=false means "bad link" — nothing may be recorded.
func (h *Handler) parseOfferOptoutToken(encoded, sig string) (offerOptoutToken, string, bool) {
	res := VerifyTrackingToken(encoded, sig, h.sigKeys, sigFormatsEncOnly)
	if res.Class != SigValid {
		return offerOptoutToken{}, res.Class, false
	}
	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		return offerOptoutToken{}, SigUndecodable, false
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 4 {
		return offerOptoutToken{}, "bad_shape", false
	}
	if _, err := uuid.Parse(parts[2]); err != nil {
		return offerOptoutToken{}, "bad_subscriber", false
	}
	if id, err := uuid.Parse(parts[3]); err != nil || id == uuid.Nil {
		return offerOptoutToken{}, "bad_offer", false
	}
	return offerOptoutToken{OrgID: parts[0], CampaignID: parts[1], SubscriberID: parts[2], OfferID: parts[3]}, SigValid, true
}

// HandleOfferOptout serves GET (confirm page) and POST (record) for
// /track/optout/{data}/{sig}.
func (h *Handler) HandleOfferOptout(w http.ResponseWriter, r *http.Request) {
	writeNoStore(w)
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")

	encoded := chi.URLParam(r, "data")
	tok, why, ok := h.parseOfferOptoutToken(encoded, chi.URLParam(r, "sig"))
	if !ok {
		log.Printf("OFFER_OPTOUT rejected reason=%s method=%s token=%s", why, r.Method, tokenHashPrefix(encoded))
		http.Error(w, "bad link", http.StatusBadRequest)
		return
	}

	if r.Method != http.MethodPost {
		// GET/HEAD: confirmation page only. Nothing is published.
		writeOfferOptoutPage(w, false)
		return
	}

	ip := realIP(r)
	ipClass := ""
	if h.ipc != nil {
		ipClass = h.ipc.Classify(ip)
	}
	h.pub.Publish(r.Context(), TrackingEvent{
		EventType:    EventOfferOptout,
		OrgID:        tok.OrgID,
		CampaignID:   tok.CampaignID,
		SubscriberID: tok.SubscriberID,
		OfferID:      tok.OfferID,
		IPAddress:    ip,
		UserAgent:    r.UserAgent(),
		IPClass:      ipClass,
		Timestamp:    time.Now().UTC(),
	})
	log.Printf("OFFER_OPTOUT recorded campaign=%s subscriber=%s offer=%s ip_class=%q", tok.CampaignID, tok.SubscriberID, tok.OfferID, ipClass)
	writeOfferOptoutPage(w, true)
}

// writeOfferOptoutPage renders the single CAN-SPAM-style page (16 CFR 316.5:
// no login, no fee, nothing beyond one page). done=false shows the confirm
// button; the form POSTs to the same URL (empty action).
func writeOfferOptoutPage(w http.ResponseWriter, done bool) {
	title := "Stop emails about this offer"
	body := `<p>Confirm below and you will no longer receive emails about this particular offer.</p>
<form method="post" action=""><button type="submit" style="font-size:16px;padding:12px 28px;border:0;border-radius:6px;background:#1f2937;color:#fff;cursor:pointer">Confirm opt-out</button></form>
<p style="color:#6b7280;font-size:13px;margin-top:28px">To stop all emails from the sender, use the unsubscribe link at the bottom of the email.</p>`
	if done {
		title = "You're opted out of this offer"
		body = `<p>You will no longer receive emails about this offer. It can take up to a few days for mail already scheduled to stop.</p>
<p style="color:#6b7280;font-size:13px;margin-top:28px">To stop all emails from the sender, use the unsubscribe link at the bottom of the email.</p>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex,nofollow"><title>` +
		html.EscapeString(title) + `</title></head><body style="font-family:Arial,Helvetica,sans-serif;max-width:520px;margin:48px auto;padding:0 16px;text-align:center;color:#111827"><h1 style="font-size:22px">` +
		html.EscapeString(title) + `</h1>` + body + `</body></html>`))
}
