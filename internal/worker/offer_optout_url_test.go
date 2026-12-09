package worker

import (
	"context"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ignite/sparkpost-monitor/internal/tracking"
)

const optoutTestOffer = "708038b7-7ec9-4cc6-bfd3-0b1615c80be0"

// The minted link verifies with the tracking service's enforced check, carries
// org|campaign|subscriber|offer and no email.
func TestGenerateOfferOptoutURL_VerifiesOnTrackingService(t *testing.T) {
	u := GenerateOfferOptoutURL("org-1", "camp-1", "33333333-3333-3333-3333-333333333333", optoutTestOffer, "https://t.m.discountblog.com", "k1")
	pu, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	segs := strings.Split(strings.Trim(pu.EscapedPath(), "/"), "/")
	if len(segs) != 4 || segs[0] != "track" || segs[1] != "optout" {
		t.Fatalf("path = %q", pu.Path)
	}
	res := tracking.VerifyTrackingToken(segs[2], segs[3], tracking.ParseSigKeys("k1"), []string{tracking.SigFormatEncoded})
	if res.Class != tracking.SigValid {
		t.Fatalf("sig class = %s", res.Class)
	}
	raw, _ := base64.URLEncoding.DecodeString(segs[2])
	if string(raw) != "org-1|camp-1|33333333-3333-3333-3333-333333333333|"+optoutTestOffer {
		t.Fatalf("token = %q", raw)
	}
	if strings.Contains(u, "@") {
		t.Fatal("email-like content in URL")
	}
	if GenerateOfferOptoutURL("o", "c", "s", "", "https://x", "k") != "" ||
		GenerateOfferOptoutURL("o", "c", "s", uuid.Nil.String(), "https://x", "k") != "" {
		t.Fatal("no offer must yield empty (caller falls back to brand unsubscribe)")
	}
}

const optoutTokenHTML = `<html><body><p>Hi</p><a href="https://www.codefortwo.com/o">Offer</a>
<a href="{{ system.offer_optout_url }}">Opt out of this offer</a> <a href="{{system.offer_optout_url}}">again</a></body></html>`

// Live compose resolves the token to the per-offer link on the profile host
// (not click-wrapped), in HTML and text.
func TestComposeMessage_ResolvesOfferOptoutToken(t *testing.T) {
	for _, ses := range []bool{true, false} {
		p, _ := newComposeTestPool(t, ses)
		item := composeTestItem(optoutTokenHTML)
		item.OfferID = uuid.MustParse(optoutTestOffer)
		msg, cf := p.composeMessage(context.Background(), item)
		if cf != nil {
			t.Fatalf("compose failure: %s: %v", cf.field, cf.err)
		}
		if strings.Contains(msg.HTMLContent, "offer_optout_url") || strings.Contains(msg.TextContent, "offer_optout_url") {
			t.Fatalf("token survived (ses=%v)", ses)
		}
		if n := strings.Count(msg.HTMLContent, "/track/optout/"); n != 2 {
			t.Fatalf("ses=%v: %d /track/optout links in HTML, want 2", ses, n)
		}
		if strings.Contains(msg.HTMLContent, `href=""`) {
			t.Fatalf("empty href (ses=%v)", ses)
		}
	}
}

// No offer on the item: the token falls back to the brand unsubscribe, never a dead link.
func TestComposeMessage_OfferOptoutFallsBackWithoutOffer(t *testing.T) {
	p, _ := newComposeTestPool(t, true)
	msg, cf := p.composeMessage(context.Background(), composeTestItem(optoutTokenHTML))
	if cf != nil {
		t.Fatalf("compose failure: %s: %v", cf.field, cf.err)
	}
	if strings.Contains(msg.HTMLContent, "/track/optout/") {
		t.Fatal("offer link minted without an offer")
	}
	if strings.Contains(msg.HTMLContent, `href=""`) || strings.Contains(msg.HTMLContent, "offer_optout_url") {
		t.Fatal("dead or unresolved opt-out link")
	}
}
