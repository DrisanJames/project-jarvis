package api

// Proof ↔ live parity for the partner disclosure (operator 2026-12-09: "Please
// ensure the proofs contain 'Partner offer sent by History Thinking. You
// subscribed to History Thinking partner promotions.' — this is something we
// do for all mail dispatched through SES"). The live send injects it in
// compose_message.go (brand = the SENDING brand); sendProofMessage now injects
// the same block, so proofs and the seed gate score the body that ships.

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func expectProfileRaw(mock sqlmock.Sqlmock, domain, profileID string, raw bool) {
	mock.ExpectQuery(`SELECT id::text, COALESCE\(from_email,''\), tracking_domain, sending_domain`).
		WithArgs(domain).
		WillReturnRows(sqlmock.NewRows([]string{"id", "from_email", "tracking_domain", "sending_domain",
			"via_ses", "ses_configuration_set", "ses_tenant_name", "raw_creative"}).
			AddRow(profileID, "offers@"+domain, nil, domain, true, "yourinsurancehub", "", raw))
}

const yihDisclosure = "Partner offer sent by Your Insurance Hub. You subscribed to Your Insurance Hub partner promotions."

func TestProofSend_CarriesPartnerDisclosure_SendingBrand(t *testing.T) {
	h, mock, sender := newGatewayProofHandler(t, "", "")
	expectOfferWebProperty(mock, "offer-1", "discountblog")
	expectProfileRaw(mock, "m.yourinsurancehub.com", "profile-yih", false)
	expectOfferProofPieces(mock)

	rec := offerProofPOST(t, h, "offer-1", offerProofBody+`,"sending_domain":"m.yourinsurancehub.com"}`)
	if rec.Code != 200 || len(sender.messages) != 1 {
		t.Fatalf("code=%d sends=%d body=%s", rec.Code, len(sender.messages), rec.Body.String())
	}
	m := sender.messages[0]
	if n := strings.Count(m.HTMLContent, "jv-partner-disclosure"); n != 1 {
		t.Fatalf("disclosure blocks in html = %d, want 1\n%s", n, m.HTMLContent)
	}
	if !strings.Contains(m.HTMLContent, `Partner offer sent by <span style="color:#6b6b6b;">Your Insurance Hub</span>. You subscribed to Your Insurance Hub partner promotions.`) {
		t.Errorf("html lacks the sending-brand disclosure:\n%s", m.HTMLContent)
	}
	body := strings.Index(strings.ToLower(m.HTMLContent), "<body>")
	if body < 0 || !strings.HasPrefix(m.HTMLContent[body+len("<body>"):], "<!-- jv-partner-disclosure -->") {
		t.Errorf("disclosure is not the first thing after <body>")
	}
	if !strings.Contains(strings.Join(strings.Fields(m.TextContent), " "), yihDisclosure) {
		t.Errorf("text part lacks %q:\n%s", yihDisclosure, m.TextContent)
	}
	if strings.Contains(m.HTMLContent, "Discount Blog") {
		t.Errorf("disclosure must name the sending brand, not the offer's web_property")
	}
}

// NEGATIVE CONTROL — raw_creative profiles (first-party) ship AS-IS, as live.
func TestProofSend_RawCreativeProfile_NoDisclosure(t *testing.T) {
	h, mock, sender := newGatewayProofHandler(t, "", "")
	expectOfferWebProperty(mock, "offer-1", "discountblog")
	expectProfileRaw(mock, "em.wcl-heloc.com", "profile-wcl", true)
	expectOfferProofPieces(mock)

	rec := offerProofPOST(t, h, "offer-1", offerProofBody+`,"sending_domain":"em.wcl-heloc.com"}`)
	if rec.Code != 200 || len(sender.messages) != 1 {
		t.Fatalf("code=%d sends=%d body=%s", rec.Code, len(sender.messages), rec.Body.String())
	}
	if strings.Contains(strings.ToLower(sender.messages[0].HTMLContent), "partner offer sent by") {
		t.Errorf("raw_creative proof must not carry the disclosure")
	}
}

func TestProofDisclosureLabel(t *testing.T) {
	cases := []struct{ from, domain, want string }{
		{"offers@m.yourinsurancehub.com", "m.yourinsurancehub.com", "Your Insurance Hub"},
		{"news@em.historythinking.com", "em.historythinking.com", "History Thinking"},
		{"", "em.historythinking.com", "History Thinking"},
	}
	for _, c := range cases {
		if got := proofDisclosureLabel(c.from, c.domain); got != c.want {
			t.Errorf("proofDisclosureLabel(%q,%q) = %q, want %q", c.from, c.domain, got, c.want)
		}
	}
}

// The Creative Studio offer-proof endpoint (POST /api/mailing/offer-proofs/{id}/send,
// OfferProofsService.HandleSend) and the creative proof both send through
// sendProofMessage — exercise it directly.
func TestSendProofMessage_CarriesPartnerDisclosure(t *testing.T) {
	h, mock, sender := newGatewayProofHandler(t, "", "")
	expectProfileRaw(mock, "m.yourinsurancehub.com", "profile-yih", false)
	_, _, _, err := h.sendProofMessage(context.Background(), gwTestOrgID, "m.yourinsurancehub.com", "pmta",
		"[PROOF] Get a quote in minutes", "GEICO Offers", "", `<html><body><p>creative</p></body></html>`,
		"op@gmail.com", "proof-1", nil, nil, "")
	if err != nil || len(sender.messages) != 1 {
		t.Fatalf("err=%v sends=%d", err, len(sender.messages))
	}
	m := sender.messages[0]
	if strings.Count(m.HTMLContent, "jv-partner-disclosure") != 1 ||
		!strings.Contains(strings.Join(strings.Fields(m.TextContent), " "), yihDisclosure) {
		t.Errorf("offer-proof path lacks the disclosure:\n%s\n---\n%s", m.HTMLContent, m.TextContent)
	}
	if !strings.Contains(m.HTMLContent, "<p>creative</p>") {
		t.Errorf("creative body must be untouched")
	}
}

// A creative that still carries a baked-in disclosure keeps exactly one (live rule).
func TestSendProofMessage_LegacyBakedDisclosure_NotDoubled(t *testing.T) {
	h, mock, sender := newGatewayProofHandler(t, "", "")
	expectProfileRaw(mock, "m.yourinsurancehub.com", "profile-yih", false)
	html := `<html><body><p>Partner offer sent by Your Insurance Hub. You subscribed to Your Insurance Hub partner promotions.</p></body></html>`
	if _, _, _, err := h.sendProofMessage(context.Background(), gwTestOrgID, "m.yourinsurancehub.com", "pmta",
		"s", "f", "", html, "op@gmail.com", "proof-1", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.ToLower(sender.messages[0].HTMLContent), "partner offer sent by"); n != 1 {
		t.Errorf("disclosure count = %d, want 1", n)
	}
}
