package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSendViaPMTAAPI_WithVMTA(t *testing.T) {
	var capturedPayload map[string]interface{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &capturedPayload)
		w.WriteHeader(200)
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()

	svc := &MailingService{}
	headers := map[string]string{
		"X-Virtual-MTA": "yahoo-pool",
		"X-Job":         "test-campaign",
	}

	_, err := svc.sendViaPMTAAPI(context.Background(), server.URL, "user@yahoo.com", "from@example.com", "Sender", "", "Test Subject", "<p>Hello</p>", "Hello", headers)
	if err != nil {
		t.Fatalf("sendViaPMTAAPI failed: %v", err)
	}

	vmta, ok := capturedPayload["vmta"]
	if !ok {
		t.Fatal("vmta field missing from payload")
	}
	if vmta != "yahoo-pool" {
		t.Errorf("vmta: want yahoo-pool, got %v", vmta)
	}
}

func TestSendViaPMTAAPI_WithoutVMTA(t *testing.T) {
	var capturedPayload map[string]interface{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &capturedPayload)
		w.WriteHeader(200)
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()

	svc := &MailingService{}
	headers := map[string]string{
		"X-Job": "test-campaign",
	}

	_, err := svc.sendViaPMTAAPI(context.Background(), server.URL, "user@yahoo.com", "from@example.com", "Sender", "", "Test Subject", "<p>Hello</p>", "Hello", headers)
	if err != nil {
		t.Fatalf("sendViaPMTAAPI failed: %v", err)
	}

	if _, ok := capturedPayload["vmta"]; ok {
		t.Error("vmta field should not be present when no X-Virtual-MTA header is set")
	}
}

// Regression 2026-12-08: aboutmy.email reported "required header Date is missing" on every PMTA test send — the
// test path hand-built its message without Date while production (worker.BuildRFC822) stamps it.
func TestSendViaPMTAAPI_ContentCarriesDateAndOneClickHeaders(t *testing.T) {
	var p map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &p)
		w.Write([]byte(`{"success_count":1}`))
	}))
	defer server.Close()

	svc := &MailingService{}
	h := map[string]string{
		"X-Virtual-MTA":         "scd-general-pool",
		"List-Unsubscribe":      "<mailto:u@em.example.com?subject=unsubscribe>, <https://trk.em.example.com/u/1>",
		"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		injectionRoutingHeader:  "kumo",
	}
	if _, err := svc.sendViaPMTAAPI(context.Background(), server.URL, "x@aboutmy.email", "hello@em.example.com", "Brand", "reply@em.example.com", "S", "<p>h</p>", "h", h); err != nil {
		t.Fatal(err)
	}
	content, _ := p["content"].(string)
	head := content[:strings.Index(content, "\r\n\r\n")]
	for _, want := range []string{"\r\nDate: ", "\r\nList-Unsubscribe: <mailto:", "\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click", "\r\nX-Virtual-MTA: scd-general-pool", "\r\nReply-To: reply@em.example.com"} {
		if !strings.Contains("\r\n"+head, want) {
			t.Errorf("header block missing %q:\n%s", want, head)
		}
	}
	if strings.Contains(head, injectionRoutingHeader) {
		t.Errorf("internal routing marker %q leaked into the message", injectionRoutingHeader)
	}
	if _, ok := p["vmta"]; ok {
		t.Error("kumo routing must not send the JSON vmta field")
	}
}
