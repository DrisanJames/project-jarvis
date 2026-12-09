package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ignite/sparkpost-monitor/internal/mailing"
	"github.com/ignite/sparkpost-monitor/internal/pkg/brand"
	"github.com/ignite/sparkpost-monitor/internal/worker"
)

// HandleSendTestEmail sends a test email through the selected ESP profile
func (svc *MailingService) HandleSendTestEmail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var input struct {
		To               string  `json:"to"`
		Subject          string  `json:"subject"`
		FromName         string  `json:"from_name"`
		FromEmail        string  `json:"from_email"`
		ReplyEmail       string  `json:"reply_email"`
		HTMLContent      string  `json:"html_content"`
		TextContent      string  `json:"text_content"`
		SendingProfileID *string `json:"sending_profile_id"` // Optional: route through specific ESP
		SendingDomain    string  `json:"sending_domain"`     // Optional: resolve profile by domain
	}
	json.NewDecoder(r.Body).Decode(&input)

	// Validate
	if input.To == "" || input.Subject == "" {
		http.Error(w, `{"error":"to and subject required"}`, http.StatusBadRequest)
		return
	}

	// Check suppression
	var suppressed bool
	svc.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM mailing_suppressions WHERE email = $1 AND active = true)",
		strings.ToLower(input.To)).Scan(&suppressed)

	if suppressed {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false, "suppressed": true, "reason": "Email is on suppression list",
		})
		return
	}

	// Atomic throttle check — reserves the send slot if allowed
	if !svc.throttler.TryAcquire() {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false, "throttled": true, "reason": "Rate limit exceeded",
		})
		return
	}

	// Get sending profile (either specified or default)
	var profile struct {
		ID          string
		VendorType  string
		FromName    string
		FromEmail   string
		ReplyEmail  *string
		APIKey      *string
		APIEndpoint *string
		SMTPHost    *string
		SMTPPort    int
		SMTPUser    *string
		SMTPPass    *string
		PoolPrefix  *string
		IPPool      *string
		RoutingMode string
	}

	profileQuery := `
		SELECT id, vendor_type, from_name, from_email, reply_email,
			   api_key, api_endpoint, smtp_host, smtp_port, smtp_username, smtp_password,
			   pool_prefix, ip_pool, COALESCE(routing_mode, '')
		FROM mailing_sending_profiles
		WHERE status = 'active'
	`

	scanProfile := func(row *sql.Row) error {
		return row.Scan(
			&profile.ID, &profile.VendorType, &profile.FromName, &profile.FromEmail, &profile.ReplyEmail,
			&profile.APIKey, &profile.APIEndpoint, &profile.SMTPHost, &profile.SMTPPort, &profile.SMTPUser, &profile.SMTPPass,
			&profile.PoolPrefix, &profile.IPPool, &profile.RoutingMode,
		)
	}

	if input.SendingProfileID != nil && *input.SendingProfileID != "" {
		err := scanProfile(svc.db.QueryRowContext(ctx, profileQuery+" AND id = $1", *input.SendingProfileID))
		if err != nil {
			http.Error(w, `{"error":"sending profile not found or inactive"}`, http.StatusBadRequest)
			return
		}
	} else if input.SendingDomain != "" {
		// Resolver order: is_default profiles ALWAYS win the by-domain lookup
		// regardless of when other profiles for the same sending_domain are
		// created. This prevents a newly-added explicit-route profile (e.g.
		// SES relay, IP-warming pool) from silently hijacking daily traffic
		// when an operator forgets to pin sending_profile_id. Diagnosed
		// 2026-05-30: a SES Relay profile created for em.discountblog.com
		// won the by-domain race against the established OVH PMTA profile
		// because both share vendor_type='pmta' and the prior CASE-only
		// ordering was a coin-flip on Postgres heap order. The is_default
		// column is the single source of truth for "this is the canonical
		// profile for this domain".
		err := scanProfile(svc.db.QueryRowContext(ctx, profileQuery+" AND sending_domain = $1 ORDER BY is_default DESC, CASE vendor_type WHEN 'pmta' THEN 0 WHEN 'smtp' THEN 1 ELSE 2 END LIMIT 1", input.SendingDomain))
		if err != nil {
			http.Error(w, `{"error":"no active sending profile found for domain `+input.SendingDomain+`"}`, http.StatusBadRequest)
			return
		}
	} else {
		err := scanProfile(svc.db.QueryRowContext(ctx, profileQuery+" AND is_default = true LIMIT 1"))
		if err != nil {
			err = scanProfile(svc.db.QueryRowContext(ctx, profileQuery+" ORDER BY is_default DESC, CASE vendor_type WHEN 'pmta' THEN 0 WHEN 'smtp' THEN 1 ELSE 2 END LIMIT 1"))
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   "No sending profiles configured. Create one in Domain Center → Sending Profiles.",
				})
				return
			}
		}
	}

	// Override from profile if not specified in request
	fromName := input.FromName
	if fromName == "" {
		fromName = profile.FromName
	}
	fromEmail := input.FromEmail
	if fromEmail == "" {
		fromEmail = profile.FromEmail
	}
	replyEmail := input.ReplyEmail
	if replyEmail == "" && profile.ReplyEmail != nil {
		replyEmail = *profile.ReplyEmail
	}

	// Set content defaults
	if input.HTMLContent == "" {
		input.HTMLContent = fmt.Sprintf("<html><body><h1>%s</h1><p>This is a test email.</p></body></html>", input.Subject)
	}
	if input.TextContent == "" {
		input.TextContent = fmt.Sprintf("%s\n\nThis is a test email.", input.Subject)
	}

	// ── Resolve per-profile tracking domain (matches production send worker) ──
	trackBase := svc.trackingURL
	{
		var td, sd sql.NullString
		svc.db.QueryRowContext(ctx,
			`SELECT COALESCE(tracking_domain,''), COALESCE(sending_domain,'') FROM mailing_sending_profiles WHERE id = $1`,
			profile.ID).Scan(&td, &sd)
		if td.Valid && td.String != "" {
			if !strings.HasPrefix(td.String, "http") {
				trackBase = "https://" + td.String
			} else {
				trackBase = td.String
			}
		} else if sd.Valid && sd.String != "" {
			trackBase = "https://trk." + sd.String
		}
	}

	// ── Liquid template rendering (so test sends match live pipeline) ──
	now := time.Now()
	emailLocal := input.To
	emailDomain := ""
	if at := strings.LastIndex(input.To, "@"); at >= 0 {
		emailLocal = input.To[:at]
		emailDomain = input.To[at+1:]
	}

	system := map[string]interface{}{
		"current_date":    now.Format("January 2, 2006"),
		"current_year":    now.Year(),
		"current_month":   now.Month().String(),
		"current_day":     now.Day(),
		"current_weekday": now.Weekday().String(),
	}

	testCampaignID := uuid.New().String()
	testSubID := uuid.New().String()
	var unsubURL, brandUnsubURL string
	if trackBase != "" && svc.signingKey != "" {
		orgID := "00000000-0000-0000-0000-000000000001"
		unsubURL = worker.GenerateUnsubscribeURL(orgID, testCampaignID, testSubID, trackBase, svc.signingKey)
		br := brand.RootFromEmail(fromEmail)
		brandUnsubURL = worker.GenerateBrandUnsubscribeURL(orgID, testCampaignID, testSubID, br, trackBase, svc.signingKey)
		system["unsubscribe_url"] = unsubURL
		system["brand_unsubscribe_url"] = brandUnsubURL
		// Proof/test send: the subscriber id is random, so there is no one to
		// sign a preference token for — token-less link, neutral page.
		system["preferences_url"] = trackBase + "/track/preferences"
	}

	rc := mailing.RenderContext{
		"first_name":   "",
		"last_name":    "",
		"email":        input.To,
		"full_name":    "",
		"email_local":  emailLocal,
		"email_domain": emailDomain,
		"system":       system,
		"now":          now,
		"today":        now.Format("January 2, 2006"),
		"year":         now.Year(),
		"campaign": map[string]interface{}{
			"name":      input.Subject,
			"subject":   input.Subject,
			"from_name": fromName,
		},
	}
	templateSvc := mailing.NewTemplateService()
	if rendered, err := templateSvc.Render("test-subj:"+input.To, input.Subject, rc); err == nil {
		input.Subject = rendered
	}
	if rendered, err := templateSvc.Render("test-html:"+input.To, input.HTMLContent, rc); err == nil {
		input.HTMLContent = rendered
	}
	if rendered, err := templateSvc.Render("test-text:"+input.To, input.TextContent, rc); err == nil {
		input.TextContent = rendered
	}

	// Safety net: replace any unresolved system tokens in both HTML and text
	if unsubURL != "" {
		input.HTMLContent = strings.ReplaceAll(input.HTMLContent, "{{ system.unsubscribe_url }}", unsubURL)
		input.HTMLContent = strings.ReplaceAll(input.HTMLContent, "{{system.unsubscribe_url}}", unsubURL)
		input.TextContent = strings.ReplaceAll(input.TextContent, "{{ system.unsubscribe_url }}", unsubURL)
		input.TextContent = strings.ReplaceAll(input.TextContent, "{{system.unsubscribe_url}}", unsubURL)
	}
	if brandUnsubURL != "" {
		input.HTMLContent = strings.ReplaceAll(input.HTMLContent, "{{ system.brand_unsubscribe_url }}", brandUnsubURL)
		input.HTMLContent = strings.ReplaceAll(input.HTMLContent, "{{system.brand_unsubscribe_url}}", brandUnsubURL)
		input.TextContent = strings.ReplaceAll(input.TextContent, "{{ system.brand_unsubscribe_url }}", brandUnsubURL)
		input.TextContent = strings.ReplaceAll(input.TextContent, "{{system.brand_unsubscribe_url}}", brandUnsubURL)
	}
	if prefsURL, ok := system["preferences_url"].(string); ok && prefsURL != "" {
		input.HTMLContent = strings.ReplaceAll(input.HTMLContent, "{{ system.preferences_url }}", prefsURL)
		input.HTMLContent = strings.ReplaceAll(input.HTMLContent, "{{system.preferences_url}}", prefsURL)
		input.TextContent = strings.ReplaceAll(input.TextContent, "{{ system.preferences_url }}", prefsURL)
		input.TextContent = strings.ReplaceAll(input.TextContent, "{{system.preferences_url}}", prefsURL)
	}

	// Route to appropriate ESP based on vendor type
	var result map[string]interface{}
	var err error

	switch profile.VendorType {
	case "sparkpost":
		apiKey := svc.sparkpostKey
		if profile.APIKey != nil && *profile.APIKey != "" {
			apiKey = *profile.APIKey
		}
		result, err = svc.sendViaSparkPostWithKey(ctx, apiKey, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent)

	case "ses":
		result, err = svc.sendViaSES(ctx, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent)

	case "mailgun":
		apiKey := ""
		if profile.APIKey != nil {
			apiKey = *profile.APIKey
		}
		domain := ""
		if parts := strings.Split(fromEmail, "@"); len(parts) == 2 {
			domain = parts[1]
		}
		result, err = svc.sendViaMailgun(ctx, apiKey, domain, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent)

	case "sendgrid":
		apiKey := ""
		if profile.APIKey != nil {
			apiKey = *profile.APIKey
		}
		result, err = svc.sendViaSendGrid(ctx, apiKey, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent)

	case "pmta":
		// Determine ISP-aware VMTA pool from profile's pool_prefix + recipient ISP.
		// New brands ship with only <prefix>-general-pool — no per-ISP pools — so
		// fall back to the general pool when the ISP-specific pool has zero
		// active/warmup IPs in the database. This mirrors the production worker's
		// vmtaPool.SelectIP() Tier-1→Tier-2 fallback (esp_pmta.go:253-286) and
		// prevents PMTA "5.5.0 specified Virtual MTA does not exist" rejects.
		var pmtaExtraHeaders map[string]string
		if profile.PoolPrefix != nil && *profile.PoolPrefix != "" {
			recipientISP := worker.ClassifySubscriberISP(input.To)
			ispSuffix := worker.ISPPoolSuffix(recipientISP)
			vmtaPool := fmt.Sprintf("%s-%s-pool", *profile.PoolPrefix, ispSuffix)
			if ispSuffix != "general" {
				var ipCount int
				err := svc.db.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM mailing_ip_addresses ia
					JOIN mailing_ip_pools p ON p.id = ia.pool_id
					WHERE p.name = $1 AND ia.status IN ('active','warmup')`, vmtaPool).Scan(&ipCount)
				if err != nil || ipCount == 0 {
					generalPool := fmt.Sprintf("%s-general-pool", *profile.PoolPrefix)
					log.Printf("[SendTest] Pool %s has %d active IPs (err=%v) — falling back to %s", vmtaPool, ipCount, err, generalPool)
					vmtaPool = generalPool
				}
			}
			pmtaExtraHeaders = map[string]string{"X-Virtual-MTA": vmtaPool}
			log.Printf("[SendTest] Routing via VMTA pool %s (recipient ISP: %s)", vmtaPool, recipientISP)
		} else if profile.IPPool != nil && *profile.IPPool != "" {
			// Bare-pool profile: no pool_prefix, just a single named pool
			// (e.g. SES-relay where ip_pool="ses-relay-a"). Use the pool
			// name directly as the X-Virtual-MTA hint so PMTA routes the
			// message into that pool. PMTA owns the downstream fanout.
			pmtaExtraHeaders = map[string]string{"X-Virtual-MTA": *profile.IPPool}
			log.Printf("[SendTest] Routing via bare VMTA pool %s (profile has no pool_prefix)", *profile.IPPool)
		}
		txnSpec, isTxn := ctx.Value(txnListUnsubKey{}).(txnListUnsub)
		if isTxn {
			// Transactional send (HandleSendTransactional / fresh-link mail):
			// the caller built the header for the REAL subscriber, or none
			// when there is no subscriber row — never the fake test ids,
			// whose https leg names no campaign and cannot be enforced.
			if txnSpec.Header != "" {
				if pmtaExtraHeaders == nil {
					pmtaExtraHeaders = make(map[string]string)
				}
				pmtaExtraHeaders["List-Unsubscribe"] = txnSpec.Header
				pmtaExtraHeaders["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
			}
		} else if unsubURL != "" {
			if pmtaExtraHeaders == nil {
				pmtaExtraHeaders = make(map[string]string)
			}
			fromDomain := fromEmail
			if atIdx := strings.LastIndex(fromEmail, "@"); atIdx >= 0 {
				fromDomain = fromEmail[atIdx+1:]
			}
			unsubData := fmt.Sprintf("%s|%s|%s", "00000000-0000-0000-0000-000000000001", testCampaignID, testSubID)
			unsubEncoded := base64.URLEncoding.EncodeToString([]byte(unsubData))
			mailtoAddr := fmt.Sprintf("unsub+%s@%s", worker.SignedMailtoToken(unsubEncoded, svc.signingKey), fromDomain)
			// HTTPS leg uses the brand-scoped URL so ISP one-click POSTs land
			// on the brand suppression path (consistent with send_worker). The
			// mailto leg is signed and handled by HandleInboundMailtoUnsubscribe.
			httpsLeg := unsubURL
			if brandUnsubURL != "" {
				httpsLeg = brandUnsubURL
			}
			pmtaExtraHeaders["List-Unsubscribe"] = fmt.Sprintf("<mailto:%s?subject=unsubscribe>, <%s>", mailtoAddr, httpsLeg)
			pmtaExtraHeaders["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
		}

		if profile.APIEndpoint != nil && *profile.APIEndpoint != "" {
			// routing_mode='kumo': KumoMTA rejects the PMTA bridge's JSON `vmta`
			// field — it routes off the X-Virtual-MTA content header instead
			// (mirrors NewKumoAPISender in the send worker).
			if profile.RoutingMode == "kumo" {
				if pmtaExtraHeaders == nil {
					pmtaExtraHeaders = make(map[string]string)
				}
				pmtaExtraHeaders[injectionRoutingHeader] = "kumo"
				// Route like production: Kumo boxes resolve per-IP egress names (mta-<pfx>-NN), and not every
				// box's policy resolves "<pfx>-<isp>-pool" (Colo 2 refuses it: "resolving egress pool
				// 'hty-general-pool': deserialize error" — 2026-12-08, every test send to Colo 2 dead-lettered).
				if pool := pmtaExtraHeaders["X-Virtual-MTA"]; pool != "" {
					if v := svc.kumoTestVMTA(ctx, pool); v != "" {
						log.Printf("[SendTest] kumo: pool %s -> egress %s", pool, v)
						pmtaExtraHeaders["X-Virtual-MTA"] = v
					}
				}
			}
			result, err = svc.sendViaPMTAAPI(ctx, *profile.APIEndpoint, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent, pmtaExtraHeaders)
		} else {
			host := ""
			if profile.SMTPHost != nil {
				host = *profile.SMTPHost
			}
			user := ""
			if profile.SMTPUser != nil {
				user = *profile.SMTPUser
			}
			pass := ""
			if profile.SMTPPass != nil {
				pass = *profile.SMTPPass
			}
			result, err = svc.sendViaSMTP(ctx, host, profile.SMTPPort, user, pass, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent)
		}

	case "smtp":
		host := ""
		if profile.SMTPHost != nil {
			host = *profile.SMTPHost
		}
		user := ""
		if profile.SMTPUser != nil {
			user = *profile.SMTPUser
		}
		pass := ""
		if profile.SMTPPass != nil {
			pass = *profile.SMTPPass
		}
		result, err = svc.sendViaSMTP(ctx, host, profile.SMTPPort, user, pass, input.To, fromEmail, fromName, replyEmail, input.Subject, input.HTMLContent, input.TextContent)

	default:
		http.Error(w, fmt.Sprintf(`{"error":"unsupported vendor type: %s"}`, profile.VendorType), http.StatusBadRequest)
		return
	}

	if err != nil {
		log.Printf("%s send error: %v", profile.VendorType, err)
		http.Error(w, fmt.Sprintf(`{"error":"send failed: %v"}`, err), http.StatusInternalServerError)
		return
	}

	// Add profile info to result
	result["profile_id"] = profile.ID
	result["vendor"] = profile.VendorType
	result["from_name"] = fromName
	result["from_email"] = fromEmail

	// Update profile usage
	if profile.ID != "" {
		svc.db.ExecContext(ctx, `
			INSERT INTO mailing_profile_usage (id, profile_id, sent_count, used_at)
			VALUES ($1, $2, 1, NOW())
		`, uuid.New(), profile.ID)

		svc.db.ExecContext(ctx, `
			UPDATE mailing_sending_profiles 
			SET current_hourly_count = current_hourly_count + 1, 
				current_daily_count = current_daily_count + 1 
			WHERE id = $1
		`, profile.ID)
	}

	// Update inbox profile
	domain := ""
	if parts := strings.Split(input.To, "@"); len(parts) == 2 {
		domain = parts[1]
	}
	svc.db.ExecContext(ctx, `
		INSERT INTO mailing_inbox_profiles (id, email, domain, total_sent, last_sent_at, created_at, updated_at)
		VALUES ($1, $2, $3, 1, NOW(), NOW(), NOW())
		ON CONFLICT (email) DO UPDATE SET total_sent = mailing_inbox_profiles.total_sent + 1, last_sent_at = NOW(), updated_at = NOW()
	`, uuid.New(), strings.ToLower(input.To), domain)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// HandleSendTransactional sends a single transactional email through the full
// Liquid rendering pipeline — personalization, tracking pixel injection, link
// rewriting, unsubscribe URL generation, and preheader injection. Unlike
// send-test (raw passthrough), this endpoint produces campaign-grade emails
// suitable for verification, deal notifications, and other triggered sends.
func (svc *MailingService) HandleSendTransactional(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var input struct {
		To               string                 `json:"to"`
		Subject          string                 `json:"subject"`
		PreviewText      string                 `json:"preview_text"`
		FromName         string                 `json:"from_name"`
		FromEmail        string                 `json:"from_email"`
		ReplyEmail       string                 `json:"reply_email"`
		HTMLContent      string                 `json:"html_content"`
		TextContent      string                 `json:"text_content"`
		SendingProfileID *string                `json:"sending_profile_id"`
		SendingDomain    string                 `json:"sending_domain"` // resolve profile by domain (is_default wins), e.g. a kumo em.<apex>
		ListID           *string                `json:"list_id"`
		Tags             []string               `json:"tags"`
		MergeData        map[string]interface{} `json:"merge_data"`
	}
	json.NewDecoder(r.Body).Decode(&input)

	if input.To == "" || input.Subject == "" {
		http.Error(w, `{"error":"to and subject required"}`, http.StatusBadRequest)
		return
	}

	email := strings.ToLower(strings.TrimSpace(input.To))
	orgID, _ := GetOrgIDFromRequest(r)

	// ── Build Liquid render context ──
	rc := make(map[string]interface{})

	// Look up subscriber data if they exist in the system
	// realSubID carries the subscriber into the unsubscribe links (2026-09-11).
	// lower(TRIM(email)) is the ONLY expression the subscriber email index
	// matches; the previous LOWER(email) seq-scanned the table.
	var realSubID, firstName, lastName, customFieldsJSON string
	svc.db.QueryRowContext(ctx, `
		SELECT id::text, COALESCE(first_name,''), COALESCE(last_name,''), COALESCE(custom_fields::text,'{}')
		FROM mailing_subscribers WHERE lower(TRIM(email)) = $1 AND organization_id = $2 LIMIT 1
	`, email, orgID).Scan(&realSubID, &firstName, &lastName, &customFieldsJSON)

	rc["first_name"] = firstName
	rc["last_name"] = lastName
	rc["email"] = email
	rc["full_name"] = strings.TrimSpace(firstName + " " + lastName)
	if parts := strings.SplitN(email, "@", 2); len(parts) == 2 {
		rc["email_local"] = parts[0]
		rc["email_domain"] = parts[1]
	}

	// Custom fields from subscriber record
	var customFields map[string]interface{}
	json.Unmarshal([]byte(customFieldsJSON), &customFields)
	if customFields == nil {
		customFields = make(map[string]interface{})
	}
	rc["custom"] = customFields

	// Merge data from the request (caller-provided overrides)
	if input.MergeData != nil {
		for k, v := range input.MergeData {
			rc[k] = v
		}
	}

	// System fields
	now := time.Now()
	system := map[string]interface{}{
		"current_date":    now.Format("January 2, 2006"),
		"current_year":    now.Year(),
		"current_month":   now.Month().String(),
		"current_day":     now.Day(),
		"current_weekday": now.Weekday().String(),
	}

	// Resolve tracking domain from sending profile (by id, or by sending
	// domain with the same is_default-first order the send-test resolver
	// uses, so pixel/unsub URLs match the profile that will actually send).
	trackBase := svc.trackingURL
	profileID := ""
	if input.SendingProfileID != nil && *input.SendingProfileID != "" {
		profileID = *input.SendingProfileID
		var td, sd sql.NullString
		svc.db.QueryRowContext(ctx, `SELECT COALESCE(tracking_domain,''), COALESCE(sending_domain,'') FROM mailing_sending_profiles WHERE id = $1`, profileID).Scan(&td, &sd)
		if td.Valid && td.String != "" {
			trackBase = "https://" + td.String
		} else if sd.Valid && sd.String != "" {
			trackBase = "https://trk." + sd.String
		}
	} else if input.SendingDomain != "" {
		var td, sd sql.NullString
		svc.db.QueryRowContext(ctx, `
			SELECT COALESCE(tracking_domain,''), COALESCE(sending_domain,'')
			FROM mailing_sending_profiles
			WHERE status = 'active' AND sending_domain = $1
			ORDER BY is_default DESC, CASE vendor_type WHEN 'pmta' THEN 0 WHEN 'smtp' THEN 1 ELSE 2 END
			LIMIT 1`, input.SendingDomain).Scan(&td, &sd)
		if td.Valid && td.String != "" {
			trackBase = "https://" + td.String
		} else if sd.Valid && sd.String != "" {
			trackBase = "https://trk." + sd.String
		}
	}

	// Generate transactional IDs for tracking. The txn id stands in as the
	// pixel's subscriber slot (unchanged); it is NEVER an unsubscribe target.
	txnID := uuid.New().String()
	subID := txnID

	// Unsubscribe + preferences links for the REAL subscriber (2026-09-11).
	// They used to mint the txn id as the "subscriber" — a link that resolved
	// to no one. No subscriber row -> no link and no List-Unsubscribe
	// (transactional mail to a non-subscriber has nothing to unsubscribe from).
	fromForBrand := input.FromEmail
	if fromForBrand == "" && input.SendingDomain != "" {
		fromForBrand = "noreply@" + input.SendingDomain
	}
	txnLinks := buildTxnUnsubLinks(orgID.String(), txnID, realSubID, fromForBrand, trackBase, svc.signingKey, time.Now())
	if txnLinks.PrefsURL != "" {
		system["unsubscribe_url"] = txnLinks.PrefsURL + "&intent=unsubscribe"
		system["brand_unsubscribe_url"] = txnLinks.PrefsURL + "&intent=unsubscribe"
		system["preferences_url"] = txnLinks.PrefsURL
	}
	rc["system"] = system

	// ── Render through Liquid engine ──
	templateSvc := mailing.NewTemplateService()
	subject, _ := templateSvc.Render("txn-subj:"+txnID, input.Subject, rc)
	htmlContent, _ := templateSvc.Render("txn-html:"+txnID, input.HTMLContent, rc)
	textContent, _ := templateSvc.Render("txn-text:"+txnID, input.TextContent, rc)

	// Preview text
	if input.PreviewText != "" {
		previewText, _ := templateSvc.Render("txn-pv:"+txnID, input.PreviewText, rc)
		htmlContent = injectPreviewTextTransactional(htmlContent, previewText)
	}

	// Replace any remaining {{ system.unsubscribe_url }} literals
	if unsub, ok := system["unsubscribe_url"].(string); ok && unsub != "" {
		htmlContent = strings.ReplaceAll(htmlContent, "{{ system.unsubscribe_url }}", unsub)
		htmlContent = strings.ReplaceAll(htmlContent, "{{system.unsubscribe_url}}", unsub)
	}
	if bunsub, ok := system["brand_unsubscribe_url"].(string); ok && bunsub != "" {
		htmlContent = strings.ReplaceAll(htmlContent, "{{ system.brand_unsubscribe_url }}", bunsub)
		htmlContent = strings.ReplaceAll(htmlContent, "{{system.brand_unsubscribe_url}}", bunsub)
	}
	if prefs, ok := system["preferences_url"].(string); ok && prefs != "" {
		htmlContent = strings.ReplaceAll(htmlContent, "{{ system.preferences_url }}", prefs)
		htmlContent = strings.ReplaceAll(htmlContent, "{{system.preferences_url}}", prefs)
	}

	// ── Tracking pixel + link rewriting ──
	// Same top (?p=t) + bottom (?p=b) wrapped pixel as the send worker
	// (worker.InjectOpenPixel, 2026-09-29). Signature is now the "enc" form
	// (HMAC over the base64 token) that api.verifySig and the tracking
	// service both accept; the previous "raw" form (HMAC over the pipe
	// string) failed api.verifySig, so opens landing on the API's own
	// /track/open route were served a pixel and never counted.
	if trackBase != "" && svc.signingKey != "" {
		htmlContent = worker.InjectOpenPixel(htmlContent, txnID, subID, txnID, trackBase, orgID.String(), svc.signingKey)
	}

	// ── CAN-SPAM: inject bottom unsub if not present ──
	if unsub, ok := system["unsubscribe_url"].(string); ok && unsub != "" {
		// The link is now the preference page (/track/preferences); a body
		// that already carries it must not get a second, duplicate block.
		if lower := strings.ToLower(htmlContent); !strings.Contains(lower, "/track/unsubscribe/") && !strings.Contains(lower, "/track/preferences") {
			unsubBlock := fmt.Sprintf(
				`<div style="text-align:center;padding:16px;font-size:12px;color:#999;font-family:Arial,sans-serif;">`+
					`<a href="%s" style="color:#999;text-decoration:underline;">Unsubscribe</a></div>`, unsub)
			if idx := strings.LastIndex(strings.ToLower(htmlContent), "</body>"); idx >= 0 {
				htmlContent = htmlContent[:idx] + unsubBlock + htmlContent[idx:]
			} else {
				htmlContent += unsubBlock
			}
		}
	}

	// text/plain fallback (send_worker.go parity): generated from the FINAL
	// html — after system-URL replacement, pixel, and unsub injection — so the
	// text part carries real URLs. Must be non-empty before dispatch, or
	// HandleSendTestEmail's "This is a test email." stub becomes the text part.
	if strings.TrimSpace(textContent) == "" && strings.TrimSpace(htmlContent) != "" {
		textContent = worker.GenerateTextFromHTML(htmlContent)
	}

	// ── Send via HandleSendTestEmail (routing + ESP selection) ──
	testBody, _ := json.Marshal(map[string]interface{}{
		"to": email, "subject": subject,
		"from_name": input.FromName, "from_email": input.FromEmail,
		"reply_email":  input.ReplyEmail,
		"html_content": htmlContent, "text_content": textContent,
		"sending_profile_id": input.SendingProfileID,
		"sending_domain":     input.SendingDomain,
	})
	rec := &responseRecorder{header: http.Header{}, code: 200}
	// The transport builds List-Unsubscribe from this (real subscriber, or
	// none) instead of its fake test ids — see txnListUnsubKey.
	syntheticReq, _ := http.NewRequestWithContext(context.WithValue(ctx, txnListUnsubKey{}, txnLinks.Header), "POST", "/api/mailing/send-test", strings.NewReader(string(testBody)))
	syntheticReq.Header = r.Header
	svc.HandleSendTestEmail(rec, syntheticReq)

	// Record tracking event.
	//
	// REQ-094 (2026-09-01): the error used to be discarded. It was not
	// hypothetical — `mailing_tracking_events.email` was absent on the parent
	// and all 11 partitions in prod (its migration entry timed out on every
	// boot for weeks), so every transactional send here recorded NOTHING and
	// the failure was invisible. The column now lands via
	// ensurePartitionedColumns (cmd/server/migration_skip.go); this log is the
	// guard that keeps a schema gap from being silent again. Not fatal: the
	// message has already been handed to the ESP above, so failing the request
	// would misreport a send that did happen.
	eventID := uuid.New()
	tagsJSON, _ := json.Marshal(input.Tags)
	if _, err := svc.db.ExecContext(ctx, `
		INSERT INTO mailing_tracking_events (id, organization_id, email, event_type, metadata, event_at)
		VALUES ($1, $2, $3, 'sent', $4, NOW())
	`, eventID, orgID, email, string(tagsJSON)); err != nil {
		log.Printf("ERROR HandleSendTransactional: tracking 'sent' row NOT recorded for %s (org %s, event %s): %v",
			email, orgID, eventID, err)
	}

	for k, v := range rec.header {
		for _, val := range v {
			w.Header().Set(k, val)
		}
	}
	w.WriteHeader(rec.code)
	w.Write(rec.body)
}

func injectPreviewTextTransactional(html, previewText string) string {
	if previewText == "" || html == "" {
		return html
	}
	preheaderHTML := fmt.Sprintf(
		`<div style="display:none;font-size:1px;color:#ffffff;line-height:1px;max-height:0px;max-width:0px;opacity:0;overflow:hidden;">%s</div>`,
		previewText)
	bodyIdx := strings.Index(strings.ToLower(html), "<body")
	if bodyIdx >= 0 {
		closeIdx := strings.Index(html[bodyIdx:], ">")
		if closeIdx >= 0 {
			insertAt := bodyIdx + closeIdx + 1
			return html[:insertAt] + preheaderHTML + html[insertAt:]
		}
	}
	return preheaderHTML + html
}

type responseRecorder struct {
	header http.Header
	code   int
	body   []byte
}

func (r *responseRecorder) Header() http.Header { return r.header }
func (r *responseRecorder) Write(b []byte) (int, error) {
	r.body = append(r.body, b...)
	return len(b), nil
}
func (r *responseRecorder) WriteHeader(code int) { r.code = code }

func (svc *MailingService) sendViaSparkPost(ctx context.Context, to, fromEmail, fromName, subject, htmlContent, textContent string) (map[string]interface{}, error) {
	return svc.sendViaSparkPostWithKey(ctx, svc.sparkpostKey, to, fromEmail, fromName, "", subject, htmlContent, textContent)
}

func (svc *MailingService) sendViaSparkPostWithKey(ctx context.Context, apiKey, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent string) (map[string]interface{}, error) {
	content := map[string]interface{}{
		"from":    map[string]string{"email": fromEmail, "name": fromName},
		"subject": subject,
		"html":    htmlContent,
		"text":    textContent,
	}

	if replyEmail != "" {
		content["reply_to"] = replyEmail
	}

	transmission := map[string]interface{}{
		"recipients": []map[string]interface{}{
			{"address": map[string]string{"email": to}},
		},
		"content": content,
		"options": map[string]interface{}{
			"open_tracking":  true,
			"click_tracking": true,
		},
	}

	body, _ := json.Marshal(transmission)
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.sparkpost.com/api/v1/transmissions", bytes.NewReader(body))
	req.Header.Set("Authorization", apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var spResp struct {
		Results struct {
			TotalAcceptedRecipients int    `json:"total_accepted_recipients"`
			ID                      string `json:"id"`
		} `json:"results"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	json.NewDecoder(resp.Body).Decode(&spResp)

	if resp.StatusCode != 200 || len(spResp.Errors) > 0 {
		errMsg := fmt.Sprintf("SparkPost error (status %d)", resp.StatusCode)
		if len(spResp.Errors) > 0 {
			errMsg = spResp.Errors[0].Message
		}
		return map[string]interface{}{"success": false, "error": errMsg}, nil
	}

	// Log send
	svc.db.ExecContext(ctx, `
		INSERT INTO mailing_send_log (id, subscriber_email, sparkpost_id, status, sent_at, created_at)
		VALUES ($1, $2, $3, 'sent', NOW(), NOW())
	`, uuid.New(), strings.ToLower(to), spResp.Results.ID)

	return map[string]interface{}{
		"success":    true,
		"message_id": spResp.Results.ID,
		"to":         to,
		"sent_at":    time.Now().Format(time.RFC3339),
	}, nil
}

// sendViaSES sends email through AWS SES using the default AWS profile
func (svc *MailingService) sendViaSES(ctx context.Context, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent string) (map[string]interface{}, error) {
	sesUser := os.Getenv("SES_SMTP_USER")
	sesSecret := os.Getenv("SES_SMTP_SECRET")
	sesRegion := os.Getenv("SES_REGION")
	if sesRegion == "" {
		sesRegion = "us-east-1"
	}
	sesHost := fmt.Sprintf("email-smtp.%s.amazonaws.com", sesRegion)

	if sesUser == "" || sesSecret == "" {
		return nil, fmt.Errorf("SES SMTP credentials not configured (SES_SMTP_USER / SES_SMTP_SECRET)")
	}

	log.Printf("SES: Sending to %s via SMTP %s:587", to, sesHost)
	return svc.sendViaSMTP(ctx, sesHost, 587, sesUser, sesSecret, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent)
}

// sendViaMailgun sends email through Mailgun API
func (svc *MailingService) sendViaMailgun(ctx context.Context, apiKey, domain, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent string) (map[string]interface{}, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("Mailgun API key not configured")
	}
	if domain == "" {
		return nil, fmt.Errorf("Mailgun domain not configured")
	}

	from := fromEmail
	if fromName != "" {
		from = fmt.Sprintf("%s <%s>", fromName, fromEmail)
	}

	// Build form data
	formData := fmt.Sprintf("from=%s&to=%s&subject=%s&html=%s&text=%s",
		from, to, subject, htmlContent, textContent)

	if replyEmail != "" {
		formData += "&h:Reply-To=" + replyEmail
	}

	// Mailgun API endpoint
	url := fmt.Sprintf("https://api.mailgun.net/v3/%s/messages", domain)

	req, _ := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(formData))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("api", apiKey)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var mgResp struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	}
	json.NewDecoder(resp.Body).Decode(&mgResp)

	if resp.StatusCode != 200 {
		return map[string]interface{}{"success": false, "error": fmt.Sprintf("Mailgun error: %s", mgResp.Message)}, nil
	}

	return map[string]interface{}{
		"success":    true,
		"message_id": mgResp.ID,
		"to":         to,
		"sent_at":    time.Now().Format(time.RFC3339),
	}, nil
}

// sendViaSendGrid sends email through SendGrid API
func (svc *MailingService) sendViaSendGrid(ctx context.Context, apiKey, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent string) (map[string]interface{}, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("SendGrid API key not configured")
	}

	payload := map[string]interface{}{
		"personalizations": []map[string]interface{}{
			{
				"to": []map[string]string{
					{"email": to},
				},
			},
		},
		"from": map[string]string{
			"email": fromEmail,
			"name":  fromName,
		},
		"subject": subject,
		"content": []map[string]string{
			{"type": "text/plain", "value": textContent},
			{"type": "text/html", "value": htmlContent},
		},
	}

	if replyEmail != "" {
		payload["reply_to"] = map[string]string{"email": replyEmail}
	}

	body, _ := json.Marshal(payload)
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.sendgrid.com/v3/mail/send", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return map[string]interface{}{"success": false, "error": fmt.Sprintf("SendGrid error: %s", string(bodyBytes))}, nil
	}

	// SendGrid returns message ID in header
	messageID := resp.Header.Get("X-Message-Id")
	if messageID == "" {
		messageID = uuid.New().String()
	}

	return map[string]interface{}{
		"success":    true,
		"message_id": messageID,
		"to":         to,
		"sent_at":    time.Now().Format(time.RFC3339),
	}, nil
}

// sendViaSMTP sends email through an SMTP relay (PMTA or generic).
func (svc *MailingService) sendViaSMTP(ctx context.Context, host string, port int, username, password, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent string, extraHeaders ...map[string]string) (map[string]interface{}, error) {
	if host == "" {
		return nil, fmt.Errorf("SMTP host not configured")
	}

	messageID := fmt.Sprintf("%s@%s", uuid.New().String(), host)

	// Build MIME message
	boundary := fmt.Sprintf("=_%s", uuid.New().String()[:16])
	var msg bytes.Buffer
	msg.WriteString(worker.BuildFromHeader(fromName, fromEmail))
	msg.WriteString(fmt.Sprintf("To: %s\r\n", to))
	msg.WriteString(worker.BuildSubjectHeader(subject))
	msg.WriteString(fmt.Sprintf("Message-ID: <%s>\r\n", messageID))
	msg.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n") // RFC 5322 §3.6: required
	msg.WriteString("MIME-Version: 1.0\r\n")
	if replyEmail != "" {
		msg.WriteString(fmt.Sprintf("Reply-To: %s\r\n", replyEmail))
	}
	for _, hdrs := range extraHeaders {
		for k, v := range hdrs {
			msg.WriteString(fmt.Sprintf("%s: %s\r\n", k, v))
		}
	}
	msg.WriteString(fmt.Sprintf("Content-Type: multipart/alternative; boundary=\"%s\"\r\n", boundary))
	msg.WriteString("\r\n")

	if textContent != "" {
		msg.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		msg.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
		msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		msg.WriteString(qpEncode(textContent))
		msg.WriteString("\r\n")
	}
	msg.WriteString(fmt.Sprintf("--%s\r\n", boundary))
	msg.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
	msg.WriteString(qpEncode(htmlContent))
	msg.WriteString("\r\n")
	msg.WriteString(fmt.Sprintf("--%s--\r\n", boundary))

	addr := fmt.Sprintf("%s:%d", host, port)
	dialer := &net.Dialer{Timeout: 30 * time.Second}

	dialAndSetup := func(tryAuth bool) (*smtp.Client, error) {
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("SMTP connect to %s: %w", addr, err)
		}
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("SMTP client init: %w", err)
		}
		if ok, _ := c.Extension("STARTTLS"); ok {
			tlsCfg := &tls.Config{ServerName: host, InsecureSkipVerify: true}
			if tlsErr := c.StartTLS(tlsCfg); tlsErr != nil {
				log.Printf("[SMTP] STARTTLS failed (continuing without TLS): %v", tlsErr)
			}
		}
		if tryAuth && username != "" && password != "" {
			auth := &smtpPlainAuth{user: username, pass: password}
			if authErr := c.Auth(auth); authErr != nil {
				log.Printf("[SMTP] AUTH failed: %v", authErr)
				c.Close()
				return nil, authErr
			}
		}
		return c, nil
	}

	// Try with AUTH first; if it kills the connection, reconnect without AUTH
	// (PMTA with open relay rejects AUTH when no inbound TLS is configured)
	client, err := dialAndSetup(username != "" && password != "")
	if err != nil && username != "" && password != "" {
		log.Printf("[SMTP] Retrying without AUTH (server may be open relay)")
		client, err = dialAndSetup(false)
	}
	if err != nil {
		return nil, fmt.Errorf("SMTP setup: %w", err)
	}
	defer client.Close()

	if err := client.Mail(fromEmail); err != nil {
		return nil, fmt.Errorf("MAIL FROM: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return nil, fmt.Errorf("RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return nil, fmt.Errorf("DATA: %w", err)
	}
	if _, err := w.Write(msg.Bytes()); err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("DATA close: %w", err)
	}
	client.Quit()

	log.Printf("[SMTP] Sent to %s via %s (id: %s)", to, addr, messageID)

	return map[string]interface{}{
		"success":    true,
		"message_id": fmt.Sprintf("<%s>", messageID),
		"to":         to,
		"sent_at":    time.Now().Format(time.RFC3339),
		"note":       fmt.Sprintf("Sent via SMTP %s:%d", host, port),
	}, nil
}

// smtpPlainAuth implements smtp.Auth without the TLS requirement that
// Go's stdlib PlainAuth enforces. PMTA on private networks doesn't use TLS.
type smtpPlainAuth struct {
	user, pass string
}

func (a *smtpPlainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	resp := []byte("\x00" + a.user + "\x00" + a.pass)
	return "PLAIN", resp, nil
}

func (a *smtpPlainAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	return nil, nil
}

// injectionRoutingHeader is an internal sentinel (never emitted into RFC822):
// value "kumo" makes sendViaPMTAAPI keep X-Virtual-MTA as a content header and
// omit the JSON `vmta` field, which KumoMTA's inject API rejects as unknown.
const injectionRoutingHeader = "X-Injection-Routing"

// sendViaPMTAAPI sends email through PMTA's HTTP injection API (port 19000).
// This avoids SMTP port blocking issues between AWS and OVH.
// Endpoint: POST {api_endpoint}/api/inject/v1
// Optional extraHeaders inject additional RFC822 headers (e.g. X-Job for campaign tracking).
// kumoTestVMTA picks one live IP of the pool and returns its per-IP egress name (the hostname's first label,
// worker.vmtaShortName's rule), which is what the send worker injects on Kumo. "" keeps the pool name.
func (svc *MailingService) kumoTestVMTA(ctx context.Context, pool string) string {
	if svc.db == nil {
		return ""
	}
	var host string
	err := svc.db.QueryRowContext(ctx, `
		SELECT ia.hostname FROM mailing_ip_addresses ia
		JOIN mailing_ip_pools p ON p.id = ia.pool_id
		WHERE p.name = $1 AND ia.status IN ('active','warmup') AND COALESCE(ia.hostname,'') <> ''
		ORDER BY random() LIMIT 1`, pool).Scan(&host)
	if err != nil {
		return ""
	}
	if i := strings.Index(host, "."); i > 0 {
		host = host[:i]
	}
	if !strings.HasPrefix(host, "mta-") {
		return "" // reused (nx) addresses inject by pool name, as production does (vmtaPool.routeFor)
	}
	return host
}

func (svc *MailingService) sendViaPMTAAPI(ctx context.Context, apiEndpoint, to, fromEmail, fromName, replyEmail, subject, htmlContent, textContent string, extraHeaders ...map[string]string) (map[string]interface{}, error) {
	if apiEndpoint == "" {
		return nil, fmt.Errorf("PMTA API endpoint not configured")
	}

	injectURL := strings.TrimRight(apiEndpoint, "/") + "/api/inject/v1"

	// Build the RFC822 message content for PMTA injection
	msgDomain := "mail.projectjarvis.io"
	if parts := strings.SplitN(fromEmail, "@", 2); len(parts) == 2 && parts[1] != "" {
		msgDomain = parts[1]
	}
	messageID := fmt.Sprintf("%s@%s", uuid.New().String(), msgDomain)
	boundary := fmt.Sprintf("=_%s", uuid.New().String()[:16])

	// One builder for test and production bytes (worker.BuildRFC822, rfc822.go): the hand-rolled copy that
	// lived here shipped no Date header, which aboutmy.email reported as "required header Date is missing"
	// on every PMTA test send (2026-12-08) while production mail — built by BuildRFC822 — carried it.
	kumoRouting := false
	hdrs := map[string]string{}
	for _, h := range extraHeaders {
		for k, v := range h {
			if k == injectionRoutingHeader {
				kumoRouting = v == "kumo"
				continue
			}
			hdrs[k] = v
		}
	}
	rfc822 := worker.BuildRFC822(&worker.EmailMessage{
		Email: to, FromName: fromName, FromEmail: fromEmail, ReplyTo: replyEmail, Subject: subject,
		HTMLContent: htmlContent, TextContent: textContent, Headers: hdrs,
	}, messageID, boundary)
	// Pass vmta in the JSON payload so PMTA routes to the correct pool.
	// KumoMTA rejects the field — it routes off the X-Virtual-MTA content
	// header already written above (kumoRouting).
	vmta := ""
	if !kumoRouting {
		for _, hdrs := range extraHeaders {
			if v, ok := hdrs["X-Virtual-MTA"]; ok && v != "" {
				vmta = v
				break
			}
		}
		// Kumo re-renders after injection; the box signs instead. SES-relayed routes stay unsigned — the
		// production rule (worker.AppDKIMSignRouted, esp_pmta_api.go), so a test send carries the same bytes.
		rfc822 = worker.AppDKIMSignRouted(ctx, rfc822, fromEmail, vmta)
	}

	// PMTA injection API payload
	payload := map[string]interface{}{
		"envelope_sender": fromEmail,
		"recipients":      []map[string]string{{"email": to}},
		"content":         rfc822,
	}
	if vmta != "" {
		payload["vmta"] = vmta
	}

	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, fmt.Errorf("marshal PMTA payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", injectURL, &body)
	if err != nil {
		return nil, fmt.Errorf("create PMTA request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("PMTA API request to %s: %w", injectURL, err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("PMTA API error (HTTP %d): %s", resp.StatusCode, string(respBody))
	}

	var pmtaResp map[string]interface{}
	json.Unmarshal(respBody, &pmtaResp)

	log.Printf("[PMTA-API] Sent to %s via %s (id: %s, status: %d)", to, injectURL, messageID, resp.StatusCode)

	return map[string]interface{}{
		"success":       true,
		"message_id":    fmt.Sprintf("<%s>", messageID),
		"to":            to,
		"sent_at":       time.Now().Format(time.RFC3339),
		"note":          fmt.Sprintf("Sent via PMTA HTTP API %s", apiEndpoint),
		"pmta_response": pmtaResp,
	}, nil
}

// HandleSendEmail sends an email (full version)
func (svc *MailingService) HandleSendEmail(w http.ResponseWriter, r *http.Request) {
	svc.HandleSendTestEmail(w, r) // Same logic for now
}

// HandleSendCampaign starts sending a campaign (supports list or segment targeting)
func (svc *MailingService) HandleSendCampaign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	campaignID := chi.URLParam(r, "campaignId")

	// Get campaign details including segment_id
	var subject, fromName, fromEmail, htmlContent, listID, segmentID string
	err := svc.db.QueryRowContext(ctx, `
		SELECT subject, from_name, from_email, COALESCE(html_content, ''), 
			   COALESCE(list_id::text, ''), COALESCE(segment_id::text, '')
		FROM mailing_campaigns WHERE id = $1
	`, campaignID).Scan(&subject, &fromName, &fromEmail, &htmlContent, &listID, &segmentID)

	if err != nil {
		http.Error(w, `{"error":"campaign not found"}`, http.StatusNotFound)
		return
	}

	if listID == "" && segmentID == "" {
		http.Error(w, `{"error":"no list or segment assigned to campaign"}`, http.StatusBadRequest)
		return
	}

	// Get subscribers - either from segment or list
	var subscriberQuery string
	var queryArgs []interface{}

	if segmentID != "" {
		// Get segment conditions and build dynamic query
		subscriberQuery, queryArgs = svc.buildSegmentQuery(ctx, segmentID)
		if subscriberQuery == "" {
			http.Error(w, `{"error":"invalid segment"}`, http.StatusBadRequest)
			return
		}
	} else {
		subscriberQuery = `SELECT id, email FROM mailing_subscribers WHERE list_id = $1 AND status = 'confirmed' AND is_bot = false`
		queryArgs = []interface{}{listID}
	}

	rows, err := svc.db.QueryContext(ctx, subscriberQuery, queryArgs...)
	if err != nil {
		log.Printf("Error fetching subscribers: %v", err)
		http.Error(w, `{"error":"failed to fetch subscribers"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var sent, suppressed, throttled int
	var results []map[string]interface{}
	orgID, err := GetOrgIDFromRequest(r)
	if err != nil {
		http.Error(w, `{"error":"organization context required"}`, http.StatusUnauthorized)
		return
	}
	campUUID, _ := uuid.Parse(campaignID)

	// Derive the campaign's brand root once. mailing_domain_suppressions
	// now stores brand-scoped (NOT recipient-domain-scoped) entries; the
	// legacy recipient-domain concept has been deprecated in favor of the
	// unified in-memory hub, which checks both global + brand under a
	// single read lock per candidate.
	var campFromEmail string
	svc.db.QueryRowContext(ctx,
		`SELECT COALESCE(from_email,'') FROM mailing_campaigns WHERE id = $1`, campUUID).Scan(&campFromEmail)
	sendBrandRoot := brand.RootFromEmail(campFromEmail)

	for rows.Next() {
		var subscriberID uuid.UUID
		var email string
		rows.Scan(&subscriberID, &email)

		// Check legacy email-list suppression (kept for backward compat
		// with the old mailing_suppressions table — deprecated but not
		// yet removed because some historical seed scripts still target
		// it directly). Domain-based legacy check removed; brand scope
		// is now handled uniformly via globalHub below.
		var isSuppressed bool
		svc.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM mailing_suppressions WHERE LOWER(email) = LOWER($1) AND active = true)`,
			email).Scan(&isSuppressed)
		if isSuppressed {
			suppressed++
			svc.db.ExecContext(ctx, `
				INSERT INTO mailing_tracking_events (id, campaign_id, subscriber_id, email, event_type, event_time)
				VALUES ($1, $2, $3, $4, 'suppressed', NOW())
			`, uuid.New(), campUUID, subscriberID, email)
			continue
		}

		// Global + brand-scoped suppression check — single source of
		// truth, O(1) in-memory, covers both axes under one read lock.
		if svc.globalHub != nil && svc.globalHub.IsSuppressedForBrand(email, sendBrandRoot) {
			suppressed++
			svc.db.ExecContext(ctx, `
				INSERT INTO mailing_tracking_events (id, campaign_id, subscriber_id, email, event_type, event_time)
				VALUES ($1, $2, $3, $4, 'suppressed', NOW())
			`, uuid.New(), campUUID, subscriberID, email)
			continue
		}

		// Atomic throttle check — reserves the slot upfront so failed sends
		// still count against capacity (they consumed an SMTP connection attempt)
		if !svc.throttler.TryAcquire() {
			throttled++
			continue
		}

		// Inject tracking into HTML
		emailID := uuid.New()
		trackedHTML := svc.injectTracking(htmlContent, orgID, campUUID, subscriberID, emailID)

		// Send via SparkPost
		result, err := svc.sendViaSparkPost(ctx, email, fromEmail, fromName, subject, trackedHTML, "")
		if err == nil && result["success"] == true {
			sent++

			// Record sent event
			svc.db.ExecContext(ctx, `
				INSERT INTO mailing_tracking_events (id, campaign_id, subscriber_id, email, event_type, event_time, metadata)
				VALUES ($1, $2, $3, $4, 'sent', NOW(), $5)
			`, emailID, campUUID, subscriberID, email, fmt.Sprintf(`{"message_id": "%v"}`, result["message_id"]))

			// Master List Migration P2 — shadow write to subscriber_domain_state.
			mailing.UpsertSDSSend(ctx, svc.db, subscriberID, mailing.NormalizeSendingDomain(
				func() string {
					at := strings.LastIndex(fromEmail, "@")
					if at < 0 {
						return ""
					}
					return fromEmail[at+1:]
				}(),
			))

			// Update inbox profile
			svc.db.ExecContext(ctx, `
				UPDATE mailing_inbox_profiles SET total_sent = total_sent + 1, last_sent_at = NOW(), updated_at = NOW()
				WHERE email = $1
			`, email)
		}
		results = append(results, result)
	}

	// Update campaign status and counts
	svc.db.ExecContext(ctx, `
		UPDATE mailing_campaigns 
		SET status = 'sent', sent_count = $2, started_at = NOW(), completed_at = NOW(), updated_at = NOW()
		WHERE id = $1
	`, campaignID, sent)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"campaign_id": campaignID,
		"sent":        sent,
		"suppressed":  suppressed,
		"throttled":   throttled,
		"segment_id":  segmentID,
		"list_id":     listID,
	})
}

// buildSegmentQuery builds a SQL query from segment conditions.
//
// Master List Migration P7: segments are now first-class citizens over the
// entire master list. A segment's list_id is treated as an OPTIONAL scope
// hint — if present we still honour it for backward compatibility, but
// master-list segments (list_id IS NULL) resolve to a query over every
// subscriber in the org with a baseline suppression filter applied. This
// matches how the package-level buildSegmentQuery in handlers_pmta_campaign.go
// behaves during materialization; keeping both paths aligned prevents drift
// between the materialized set and live queries.
func (svc *MailingService) buildSegmentQuery(ctx context.Context, segmentID string) (string, []interface{}) {
	var listID string
	if err := svc.db.QueryRowContext(ctx, `SELECT COALESCE(list_id::text, '') FROM mailing_segments WHERE id = $1`, segmentID).Scan(&listID); err != nil {
		return "", nil
	}

	rows, err := svc.db.QueryContext(ctx, `
		SELECT field, operator, value FROM mailing_segment_conditions WHERE segment_id = $1 ORDER BY condition_group, id
	`, segmentID)
	if err != nil {
		return "", nil
	}
	defer rows.Close()

	var query string
	var args []interface{}
	argNum := 1
	if listID != "" {
		query = `SELECT id, email FROM mailing_subscribers WHERE list_id = $1 AND status = 'confirmed' AND is_bot = false`
		args = append(args, listID)
		argNum = 2
	} else {
		// Master-list segment: filter global suppressions up front so every
		// downstream AND clause narrows from a mailable starting set.
		// is_bot = false blocks honeypot-detected scanners from landing
		// in any segment-driven audience.
		query = `SELECT id, email FROM mailing_subscribers
		         WHERE status IN ('active','confirmed')
		           AND hard_bounced_at IS NULL
		           AND complained_at IS NULL
		           AND is_bot = false`
	}

	for rows.Next() {
		var field, operator, value string
		rows.Scan(&field, &operator, &value)

		// SDS-scoped atoms (Master List Migration P6):
		//   sending_domain: domain-level match on mailing_subscriber_domain_state
		//   warmup_status:  'cold' | 'warming' | 'engaged' | 'dormant'
		// Expressed as EXISTS subqueries so multiple SDS atoms compose
		// naturally without forcing a specific JOIN order.
		if field == "sending_domain" {
			op := "="
			if operator == "not_equals" {
				op = "<>"
			}
			query += fmt.Sprintf(
				" AND EXISTS (SELECT 1 FROM mailing_subscriber_domain_state sds "+
					"WHERE sds.subscriber_id = mailing_subscribers.id "+
					"AND LOWER(sds.sending_domain) %s LOWER($%d))", op, argNum)
			args = append(args, value)
			argNum++
			continue
		}
		if field == "warmup_status" {
			op := "="
			if operator == "not_equals" {
				op = "<>"
			}
			query += fmt.Sprintf(
				" AND EXISTS (SELECT 1 FROM mailing_subscriber_domain_state sds "+
					"WHERE sds.subscriber_id = mailing_subscribers.id "+
					"AND sds.warmup_status %s $%d)", op, argNum)
			args = append(args, value)
			argNum++
			continue
		}

		switch operator {
		case "equals":
			query += fmt.Sprintf(" AND %s = $%d", field, argNum)
			args = append(args, value)
		case "not_equals":
			query += fmt.Sprintf(" AND %s != $%d", field, argNum)
			args = append(args, value)
		case "contains":
			query += fmt.Sprintf(" AND %s ILIKE $%d", field, argNum)
			args = append(args, "%"+value+"%")
		case "starts_with":
			query += fmt.Sprintf(" AND %s ILIKE $%d", field, argNum)
			args = append(args, value+"%")
		case "gt":
			query += fmt.Sprintf(" AND %s > $%d", field, argNum)
			args = append(args, value)
		case "gte":
			query += fmt.Sprintf(" AND %s >= $%d", field, argNum)
			args = append(args, value)
		case "lt":
			query += fmt.Sprintf(" AND %s < $%d", field, argNum)
			args = append(args, value)
		case "lte":
			query += fmt.Sprintf(" AND %s <= $%d", field, argNum)
			args = append(args, value)
		default:
			continue
		}
		argNum++
	}

	return query, args
}

// injectTracking adds tracking pixel and click tracking using the global TRACKING_URL.
func (svc *MailingService) injectTracking(html string, orgID, campaignID, subscriberID, emailID uuid.UUID) string {
	return svc.injectTrackingWithURL(html, orgID, campaignID, subscriberID, emailID, svc.trackingURL)
}

// injectTrackingWithURL adds tracking pixel and click tracking using a specific base URL.
// This allows per-campaign tracking domains so links match the sending domain.
func (svc *MailingService) injectTrackingWithURL(html string, orgID, campaignID, subscriberID, emailID uuid.UUID, baseURL string) string {
	trackingData := fmt.Sprintf("%s|%s|%s|%s", orgID, campaignID, subscriberID, emailID)

	// Open pixel: the send worker's top (?p=t) + bottom (?p=b) wrapped pixel
	// (2026-09-29; previously a single bottom <img style="display:none">).
	// worker.TrackSign(encoded, key) == signData(encoded, key)[:16], so the
	// URL verifies under svc.verifySig exactly as before
	// (TestInjectTrackingWithURL_PixelSigVerifies).
	html = worker.InjectOpenPixel(html, campaignID.String(), subscriberID.String(), emailID.String(), baseURL, orgID.String(), svc.signingKey)

	// Clickable tags only (<a>/<area>/VML) — a <link rel=stylesheet> href
	// wrapped into /track/click records a click on render (2026-09-11).
	linkRegex := regexp.MustCompile(`(?i)href=["'](https?://[^"']+)["']`)
	html = worker.RewriteInClickableTags(html, linkRegex, func(match string) string {
		urlMatch := linkRegex.FindStringSubmatch(match)
		if len(urlMatch) < 2 {
			return match
		}
		originalURL := urlMatch[1]
		if strings.Contains(originalURL, "/track/") {
			return match
		}

		linkData := fmt.Sprintf("%s|%s", trackingData, originalURL)
		linkEncoded := base64.URLEncoding.EncodeToString([]byte(linkData))
		linkSig := signData(linkEncoded, svc.signingKey)[:16]
		return fmt.Sprintf(`href="%s/track/click/%s/%s"`, baseURL, linkEncoded, linkSig)
	})

	return html
}

// HandleThrottleStatus returns throttle status
func (svc *MailingService) HandleThrottleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(svc.throttler.GetStatus())
}

// HandleThrottleConfig updates throttle config
func (svc *MailingService) HandleThrottleConfig(w http.ResponseWriter, r *http.Request) {
	var input struct {
		MinuteLimit int `json:"minute_limit"`
		HourLimit   int `json:"hour_limit"`
	}
	json.NewDecoder(r.Body).Decode(&input)

	if input.MinuteLimit > 0 {
		svc.throttler.SetLimits(input.MinuteLimit, input.HourLimit)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(svc.throttler.GetStatus())
}

func qpEncode(s string) string {
	var buf bytes.Buffer
	w := quotedprintable.NewWriter(&buf)
	w.Write([]byte(s))
	w.Close()
	return buf.String()
}
