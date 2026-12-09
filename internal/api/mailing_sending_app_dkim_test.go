package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ignite/sparkpost-monitor/internal/worker"
)

// The test-send path (sendViaPMTAAPI) applies production's rule: no app DKIM on SES-relayed routes, jv1 on
// direct PMTA lanes (2026-12-09, brain #48957/#48958).
func TestSendViaPMTAAPI_AppDKIMFollowsRoute(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	j, _ := json.Marshal(map[string]string{"selector": "jv1", "private_key": p})
	t.Cleanup(worker.SetAppDKIMSecretsForTest(map[string]string{"jarvis/dkim/em.example.com": string(j)}))

	send := func(vmta string) (string, interface{}) {
		var payload map[string]interface{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &payload)
			w.Write([]byte(`{"status":"ok"}`))
		}))
		defer srv.Close()
		svc := &MailingService{}
		if _, err := svc.sendViaPMTAAPI(context.Background(), srv.URL, "x@yahoo.com", "hello@em.example.com", "B", "",
			"[PROOF] S", "<p>hi</p>", "hi", map[string]string{"X-Virtual-MTA": vmta}); err != nil {
			t.Fatalf("send %s: %v", vmta, err)
		}
		c, _ := payload["content"].(string)
		return c, payload["vmta"]
	}

	if c, v := send("ses-relay-a"); strings.Contains(c, "DKIM-Signature:") || v != "ses-relay-a" {
		t.Errorf("SES relay: signed=%v vmta=%v", strings.Contains(c, "DKIM-Signature:"), v)
	}
	if c, v := send("mta-pmdmk-yh1"); !strings.Contains(c, "s=jv1") || v != "mta-pmdmk-yh1" {
		t.Errorf("direct lane: jv1=%v vmta=%v", strings.Contains(c, "s=jv1"), v)
	}
}
