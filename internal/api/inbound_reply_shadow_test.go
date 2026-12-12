package api

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func sesNote(t *testing.T, raw, spam string) string {
	t.Helper()
	n := map[string]any{
		"notificationType": "Received",
		"receipt":          map[string]any{"recipients": []string{"reply@em.historythinking.com"}, "spamVerdict": map[string]string{"status": spam}, "virusVerdict": map[string]string{"status": "PASS"}},
		"mail":             map[string]any{"source": "jane.doe@gmail.com", "destination": []string{"reply@em.historythinking.com"}},
		"content":          raw,
	}
	b, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func rawMsg(headers, body string) string {
	return "From: Jane <jane.doe@gmail.com>\r\nTo: reply@em.historythinking.com\r\n" + headers + "\r\n" + body
}

func TestClassifyInboundReply(t *testing.T) {
	quoted := "\r\n\r\nOn Thu, Dec 11, 2026 at 9:00 AM History Thinking <reply@em.historythinking.com> wrote:\r\n> Did you know? Unsubscribe here.\r\n"
	cases := []struct {
		name, raw, spam, want string
	}{
		{"question", rawMsg("Subject: Re: The Bill of Rights\r\n", "Where can I read the full article?"+quoted), "PASS", replyClassHumanQuestion},
		{"prose optout", rawMsg("Subject: Re: The Bill of Rights\r\n", "Please remove me from this list."+quoted), "PASS", replyClassProseOptOut},
		{"bare stop", rawMsg("Subject: Re: news\r\n", "STOP"+quoted), "PASS", replyClassProseOptOut},
		{"optout in subject", rawMsg("Subject: unsubscribe\r\n", "thanks"), "PASS", replyClassProseOptOut},
		{"human other", rawMsg("Subject: Re: news\r\n", "Loved this one, thank you."+quoted), "PASS", replyClassHumanOther},
		// negative control: the quoted newsletter contains "?" and "Unsubscribe" — only new text counts.
		{"empty reply", rawMsg("Subject: Re: news\r\n", "   "+quoted), "PASS", replyClassEmpty},
		// negative control: an out-of-office with a question mark is still an auto-reply.
		{"ooo header", rawMsg("Subject: Automatic reply: news\r\nAuto-Submitted: auto-replied\r\n", "I am out until Monday. Need help? Call me."), "PASS", replyClassAutoReply},
		{"ooo subject only", rawMsg("Subject: Out of Office: news\r\n", "Back Monday?"), "PASS", replyClassAutoReply},
		{"precedence", rawMsg("Subject: Re: news\r\nPrecedence: auto_reply\r\n", "Got it?"), "PASS", replyClassAutoReply},
		{"dsn", rawMsg("Subject: Undeliverable: news\r\nContent-Type: multipart/report; report-type=delivery-status; boundary=x\r\n", "--x\r\nContent-Type: text/plain\r\n\r\nfailed\r\n--x--\r\n"), "PASS", replyClassBounce},
		{"spam verdict", rawMsg("Subject: Re: news\r\n", "where?"), "FAIL", replyClassSpam},
		{"no content", "", "PASS", replyClassNoContent},
		{"multipart alt", rawMsg("Subject: Re: news\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=b\r\n",
			"--b\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nHow do I get the=\r\n book?\r\n--b\r\nContent-Type: text/html\r\n\r\n<p>How do I get the book?</p>\r\n--b--\r\n"), "PASS", replyClassHumanQuestion},
		{"html only base64", rawMsg("Subject: Re: news\r\nContent-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n",
			"PHA+UGxlYXNlIHN0b3Agc2VuZGluZyB0aGVzZS48L3A+\r\n"), "PASS", replyClassProseOptOut}, // "<p>Please stop sending these.</p>"
	}
	for _, c := range cases {
		got, sender := classifyInboundReply(sesNote(t, c.raw, c.spam))
		if got != c.want {
			t.Errorf("%s: class=%s want %s", c.name, got, c.want)
		}
		if sender != "gmail" {
			t.Errorf("%s: sender=%s want gmail", c.name, sender)
		}
	}
	if got, _ := classifyInboundReply("{not json"); got != replyClassUnparseable {
		t.Errorf("bad json: %s", got)
	}
}

func TestSenderFamily(t *testing.T) {
	for in, want := range map[string]string{"a@yahoo.com": "yahoo_family", "a@att.net": "yahoo_family", "a@outlook.com": "microsoft",
		"a@icloud.com": "apple", "a@comcast.net": "comcast", "a@foo.org": "other", "nope": "unknown"} {
		if got := senderFamily(in); got != want {
			t.Errorf("%s: %s want %s", in, got, want)
		}
	}
}

// The handler logs one class line for a non-unsub address, never the sender
// address or body text, and still returns 200 without touching the DB.
func TestInboundHandlerShadowLogsCountsOnly(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	msg := sesNote(t, rawMsg("Subject: Re: news\r\n", "Where can I read the full article?"), "PASS")
	env, _ := json.Marshal(map[string]string{"Type": "Notification", "Message": msg})
	svc := &MailingService{}
	rec := httptest.NewRecorder()
	svc.HandleInboundMailtoUnsubscribe(rec, httptest.NewRequest(http.MethodPost, "/api/mailing/webhooks/unsub-inbound", bytes.NewReader(env)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	out := buf.String()
	if !strings.Contains(out, "INBOUND REPLY class=human_question to=reply brand=em.historythinking.com sender=gmail") {
		t.Fatalf("missing shadow line:\n%s", out)
	}
	var shadow string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "INBOUND REPLY") {
			shadow = l
		}
	}
	if strings.Contains(shadow, "jane") || strings.Contains(shadow, "article") {
		t.Fatalf("shadow line leaks address or body: %s", shadow)
	}
}
