package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Neither the MAK (path) nor the API token (query) may reach an error or log.
func TestOptizmoErrorsNeverCarryMAKOrToken(t *testing.T) {
	const mak = "m-SECRETMAKVALUE123"
	const tok = "TOKENVALUE987"
	link := "https://mailer-api.optizmo.net/accesskey/download/" + mak + "?token=" + tok
	if h := optizmoLinkHost(link); h != "mailer-api.optizmo.net" {
		t.Fatalf("host = %q", h)
	}
	if h := optizmoLinkHost("::not a url"); h != "unparseable" {
		t.Fatalf("host = %q", h)
	}

	// A real transport error from net/http embeds the full URL.
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/accesskey/download/"+mak+"?token="+tok, nil)
	_, err := http.DefaultClient.Do(req)
	var ue *url.Error
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), tok) {
		t.Fatalf("precondition: expected a url.Error carrying the token, got %v", err)
	}
	red := redactURLError(err).Error()
	if strings.Contains(red, tok) || strings.Contains(red, mak) {
		t.Fatalf("redacted error still carries a secret: %s", red)
	}

	// The MAK-extraction failure names the host only.
	_, err = downloadOptizmoHashesPkg(context.Background(), "x", "t", "https://example.optizmo.test/nothing-here?token="+tok)
	if err == nil || strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), "nothing-here") {
		t.Fatalf("error leaks link: %v", err)
	}
}
