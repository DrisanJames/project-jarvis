package api

// SHADOW classification of inbound mail that is NOT a mailto unsubscribe
// (operator 2026-12-12: "how do we decide if SES Autonomous Replies is
// advantageous?"). Replies to reply@em.<apex> reach the same SES receipt rule
// (us-east-1 unsub-forward → SNS ignite-mailto-unsub) as the mailto leg and
// were discarded unread — 276,043 in the 7 days to 2026-12-12 (brain #51893).
//
// This file only COUNTS: one log line per message with a class, the brand
// domain it was sent to, and the sender's mailbox-provider family. It never
// logs an address, a subject or body text, never stores the message, and
// never answers, forwards or unsubscribes anyone. A separate file (rather
// than more code inside HandleInboundMailtoUnsubscribe) because it is pure
// parsing with its own tests and nothing in mailing_tracking.go reuses it.
//
// Read the counts with CloudWatch Logs Insights on /ecs/ignite-upside-down:
//   filter @message like /INBOUND REPLY/
//   | parse @message /class=(?<class>\S+) .*sender=(?<sender>\S+)/
//   | stats count() by class, sender

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strings"
)

// Inbound reply classes, in decision order.
const (
	replyClassNoContent     = "no_content"     // SNS carried no raw message (over SES's 150 KB limit, or encoding off)
	replyClassUnparseable   = "unparseable"    // raw message present but not valid MIME
	replyClassSpam          = "spam"           // SES receipt spam or virus verdict FAIL
	replyClassBounce        = "bounce_dsn"     // delivery status notification / mailer-daemon
	replyClassAutoReply     = "auto_reply"     // out-of-office, autoresponder, ticket acknowledgement
	replyClassProseOptOut   = "prose_optout"   // a person asking, in words, to stop or be removed
	replyClassHumanQuestion = "human_question" // a person's new text contains a question
	replyClassHumanOther    = "human_other"    // a person's new text, no question, no opt-out
	replyClassEmpty         = "empty"          // a reply with no new text of its own
)

var (
	autoSubjectRe   = regexp.MustCompile(`(?i)^\s*(automatic reply|auto(matic)?[- ]?(reply|response)|autoreply|out of (the )?office|ooo\b|away from|i am (currently )?out|i'm (currently )?out|thank you for (your|contacting)|we have received your|ticket|\[?case|request received|vacation|abwesenheit|r[ée]ponse automatique|respuesta autom[aá]tica)`)
	bounceSubjectRe = regexp.MustCompile(`(?i)(undeliver|delivery status|delivery (has )?failed|mail delivery|returned mail|failure notice|non[- ]?delivery|could not be delivered)`)
	optOutRe        = regexp.MustCompile(`(?i)\b(unsubscribe|unsuscribe|un-subscribe|remove me|take me off|opt[ -]?out|stop (sending|emailing|e-mailing|mailing|contacting)|stop it|no more (e-?mails?|mail)|do not (e-?mail|contact)|don'?t (e-?mail|contact)|leave me alone|delete my (e-?mail|address)|^\s*stop\s*[.!]*\s*$)`)
	quoteHeaderRe   = regexp.MustCompile(`(?i)^\s*(on .{3,200} wrote:|-{2,}\s*original message|_{5,}|from:\s|sent from my|get outlook for|de:\s|von:\s)`)
	tagRe           = regexp.MustCompile(`(?s)<[^>]*>`)
)

// classifyInboundReply returns the class and the sender's provider family for
// one SES inbound notification (the SNS Message string).
func classifyInboundReply(sesMessageJSON string) (class, sender string) {
	var n struct {
		Receipt struct {
			SpamVerdict  struct{ Status string } `json:"spamVerdict"`
			VirusVerdict struct{ Status string } `json:"virusVerdict"`
		} `json:"receipt"`
		Mail struct {
			Source string `json:"source"`
		} `json:"mail"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(sesMessageJSON), &n); err != nil {
		return replyClassUnparseable, "unknown"
	}
	sender = senderFamily(n.Mail.Source)
	if strings.EqualFold(n.Receipt.SpamVerdict.Status, "FAIL") || strings.EqualFold(n.Receipt.VirusVerdict.Status, "FAIL") {
		return replyClassSpam, sender
	}
	if strings.TrimSpace(n.Content) == "" {
		return replyClassNoContent, sender
	}
	msg, err := mail.ReadMessage(strings.NewReader(n.Content))
	if err != nil {
		return replyClassUnparseable, sender
	}
	if from, err := mail.ParseAddress(msg.Header.Get("From")); err == nil && from.Address != "" {
		sender = senderFamily(from.Address)
	}
	return classifyParsedReply(msg, n.Mail.Source), sender
}

func classifyParsedReply(msg *mail.Message, envelopeFrom string) string {
	h := msg.Header
	subject := decodeHeader(h.Get("Subject"))
	ct := strings.ToLower(h.Get("Content-Type"))
	fromLower := strings.ToLower(h.Get("From") + " " + envelopeFrom)

	if strings.Contains(ct, "multipart/report") || strings.Contains(fromLower, "mailer-daemon") ||
		strings.Contains(fromLower, "postmaster@") || bounceSubjectRe.MatchString(subject) {
		return replyClassBounce
	}
	if as := strings.ToLower(strings.TrimSpace(h.Get("Auto-Submitted"))); as != "" && as != "no" {
		return replyClassAutoReply
	}
	if h.Get("X-Autoreply") != "" || h.Get("X-Autorespond") != "" || h.Get("X-Autogenerated") != "" {
		return replyClassAutoReply
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("Precedence"))) {
	case "auto_reply", "bulk", "junk", "list":
		return replyClassAutoReply
	}
	if autoSubjectRe.MatchString(subject) {
		return replyClassAutoReply
	}

	text := newText(firstText(msg))
	if optOutRe.MatchString(subject) || optOutRe.MatchString(text) {
		return replyClassProseOptOut
	}
	if strings.TrimSpace(text) == "" {
		return replyClassEmpty
	}
	if strings.Contains(text, "?") {
		return replyClassHumanQuestion
	}
	return replyClassHumanOther
}

// firstText returns the first text/plain part, falling back to tag-stripped
// text/html. Bounded: at most 64 KB of body is read.
func firstText(msg *mail.Message) string {
	return partText(msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), msg.Body, 0)
}

func partText(contentType, cte string, body io.Reader, depth int) string {
	if depth > 4 {
		return ""
	}
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt == "" {
		mt = "text/plain"
	}
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		var htmlFallback string
		for i := 0; i < 20; i++ {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			pt := p.Header.Get("Content-Type")
			// multipart.Reader already decodes quoted-printable; pass "" then.
			enc := p.Header.Get("Content-Transfer-Encoding")
			if strings.EqualFold(enc, "quoted-printable") {
				enc = ""
			}
			s := partText(pt, enc, p, depth+1)
			if s == "" {
				continue
			}
			if strings.HasPrefix(strings.ToLower(pt), "text/html") {
				if htmlFallback == "" {
					htmlFallback = s
				}
				continue
			}
			return s
		}
		return htmlFallback
	}
	if !strings.HasPrefix(mt, "text/") {
		return ""
	}
	r := io.LimitReader(decodeCTE(cte, body), 64*1024)
	b, _ := io.ReadAll(r)
	s := string(b)
	if mt == "text/html" {
		s = tagRe.ReplaceAllString(s, "\n")
	}
	return s
}

func decodeCTE(cte string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r) // decoder skips \r\n
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// newText keeps only what the sender wrote: lines before the first quote
// header, minus ">" quoted lines.
func newText(s string) string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024)
	for sc.Scan() {
		line := sc.Text()
		if quoteHeaderRe.MatchString(line) {
			break
		}
		if strings.HasPrefix(strings.TrimSpace(line), ">") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func decodeHeader(s string) string {
	if d, err := new(mime.WordDecoder).DecodeHeader(s); err == nil {
		return d
	}
	return s
}

// senderFamily maps a sender address to a provider family; never the address.
func senderFamily(addr string) string {
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return "unknown"
	}
	d := strings.ToLower(strings.Trim(addr[at+1:], "> "))
	switch {
	case d == "gmail.com" || d == "googlemail.com":
		return "gmail"
	case strings.HasPrefix(d, "yahoo.") || d == "ymail.com" || d == "rocketmail.com" || d == "aol.com" ||
		d == "att.net" || d == "sbcglobal.net" || d == "bellsouth.net" || d == "verizon.net" || d == "frontier.com":
		return "yahoo_family"
	case strings.HasPrefix(d, "hotmail.") || strings.HasPrefix(d, "outlook.") || strings.HasPrefix(d, "live.") ||
		d == "msn.com" || d == "windowslive.com" || d == "passport.com":
		return "microsoft"
	case d == "icloud.com" || d == "me.com" || d == "mac.com":
		return "apple"
	case d == "comcast.net" || d == "xfinity.com":
		return "comcast"
	case d == "cox.net":
		return "cox"
	case strings.Contains(d, "charter.net") || strings.Contains(d, "spectrum.net") || d == "roadrunner.com" || strings.HasSuffix(d, ".rr.com"):
		return "charter"
	}
	return "other"
}

// logInboundReplyShadow writes the one counting line. recipient is our own
// address (reply@em.<apex>); only its domain and a known/other local-part
// marker are logged.
func logInboundReplyShadow(sesMessageJSON, recipient string) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("INBOUND REPLY class=panic to=unknown brand=unknown sender=unknown")
		}
	}()
	class, sender := classifyInboundReply(sesMessageJSON)
	to, brand := "other", "unknown"
	if at := strings.LastIndex(recipient, "@"); at >= 0 {
		if strings.EqualFold(recipient[:at], "reply") {
			to = "reply"
		}
		brand = strings.ToLower(recipient[at+1:])
	}
	log.Printf("INBOUND REPLY class=%s to=%s brand=%s sender=%s", class, to, brand, sender)
}
