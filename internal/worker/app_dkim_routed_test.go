package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// jv1 must not ride on SES-relayed mail: SES rewrites Message-ID (in h=) and declines open/click tracking on
// pre-signed mail (2026-12-09, brain #48957/#48958). Direct PMTA lanes keep it.

func installTestDKIM(t *testing.T) {
	t.Helper()
	_, p := testKey(t)
	j, _ := json.Marshal(map[string]string{"selector": "jv1", "private_key": p})
	restore := SetAppDKIMSecretsForTest(map[string]string{"jarvis/dkim/em.example.com": string(j)})
	t.Cleanup(restore)
}

func TestAppDKIMSignRouted_SkipsSESRelayRoutes(t *testing.T) {
	installTestDKIM(t)
	msg := testMessage()
	for _, vmta := range []string{"yi-ses-pool", "vmta-db-ses", "ses-relay", "ses-relay-a", "SES-RELAY-B"} {
		if got := AppDKIMSignRouted(context.Background(), msg, "hello@em.example.com", vmta); got != msg {
			t.Errorf("%s: SES-relayed route was signed", vmta)
		}
	}
}

func TestAppDKIMSignRouted_SignsDirectLanes(t *testing.T) {
	installTestDKIM(t)
	msg := testMessage()
	for _, vmta := range []string{"mta-pmdmk-yh1", "nxa-general-pool", "dbcm-general-pool", ""} {
		got := AppDKIMSignRouted(context.Background(), msg, "hello@em.example.com", vmta)
		if !strings.HasPrefix(got, "DKIM-Signature:") || !strings.Contains(got, "s=jv1") {
			t.Errorf("%q: direct lane not signed with jv1", vmta)
		}
	}
}

func sendCapture(t *testing.T, vmta string) string {
	t.Helper()
	var payload map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &payload)
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	_, err := NewPMTAAPISender(srv.URL, nil, "").Send(context.Background(), &EmailMessage{
		Email: "x@yahoo.com", FromName: "B", FromEmail: "hello@em.example.com", Subject: "S",
		HTMLContent: "<p>hi</p>", AssignedVMTA: vmta,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if payload["vmta"] != vmta {
		t.Fatalf("vmta = %v, want %s", payload["vmta"], vmta)
	}
	c, _ := payload["content"].(string)
	return c
}

func TestPMTAAPISender_SESRelayUnsignedDirectSigned(t *testing.T) {
	installTestDKIM(t)
	if c := sendCapture(t, "yi-ses-pool"); strings.Contains(c, "DKIM-Signature:") {
		t.Error("SES-relayed injection carries an app DKIM signature")
	}
	if c := sendCapture(t, "mta-pmdmk-yh1"); !strings.HasPrefix(c, "DKIM-Signature:") || !strings.Contains(c, "s=jv1") {
		t.Error("direct-lane injection lost its jv1 signature")
	}
}
