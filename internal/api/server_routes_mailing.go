package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/ignite/sparkpost-monitor/internal/dataingest"
	"io"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ignite/sparkpost-monitor/internal/analytics"
	"github.com/ignite/sparkpost-monitor/internal/brain"
	"github.com/ignite/sparkpost-monitor/internal/buildinfo"
	"github.com/ignite/sparkpost-monitor/internal/datanorm"
	"github.com/ignite/sparkpost-monitor/internal/engine"
	"github.com/ignite/sparkpost-monitor/internal/ipxo"
	"github.com/ignite/sparkpost-monitor/internal/mailing"
	"github.com/ignite/sparkpost-monitor/internal/notify"
	"github.com/ignite/sparkpost-monitor/internal/ovh"
	"github.com/ignite/sparkpost-monitor/internal/pmta"
	"github.com/ignite/sparkpost-monitor/internal/vultr"
	"github.com/ignite/sparkpost-monitor/internal/worker"
)

// SetMailingDB sets the PostgreSQL database for mailing platform and registers routes
func (s *Server) SetMailingDB(db *sql.DB) {
	s.mailingDB = db
	leads.bindDB(db)
	if s.OfferSuppMgr != nil && db != nil {
		s.OfferSuppMgr.db = db
	}
	if s.apiRouter != nil && db != nil {
		// Account screen. The access gate and key refresh arm first: route
		// registration below takes ~100s and neither depends on it.
		accountSvc := NewAccountService(db, s.authManager)
		if s.authManager != nil {
			s.authManager.SetAccessGate(accountSvc.AccessAllowed)
		}
		accountSvc.StartKeyRefresher(context.Background())

		// Register mailing routes INSIDE the /api sub-router so they
		// automatically inherit the auth middleware from SetupRoutes.
		// Path is /mailing (relative to /api), so final URL is /api/mailing/*.
		sparkpostKey := os.Getenv("SPARKPOST_API_KEY")
		if sparkpostKey == "" {
			sparkpostKey = "3150faa70a8b75b57a2ce5277a8c5fc7dc401d1c"
		}
		svc := NewMailingService(db, sparkpostKey)
		s.mailingSvc = svc
		advSvc := NewAdvancedMailingService(db)
		// Start the audience-cadence snapshot refresher (read-only background
		// worker that materialises mailing_audience_cadence_snapshot every
		// audienceCadenceRefreshInterval). Read SCHEDULING_INTEGRITY_PLAYBOOK
		// §15 for context. Cancellation tied to process lifetime.
		advSvc.StartAudienceCadenceWorker(context.Background())
		// Start the offer-alignment snapshot refresher (read-only background
		// worker that materialises mailing_offer_alignment_snapshot every
		// offerAlignmentRefreshInterval; no-ops while the lake reader is
		// disabled). See offer_alignment_snapshot.go. Cancellation tied to
		// process lifetime, same as the audience-cadence worker above.
		s.StartOfferAlignmentWorker(context.Background())

		// Injection Analytics — public (no auth required)
		injectionAnalytics := NewInjectionAnalyticsHandler(db)
		s.router.Get("/api/mailing/injection-analytics", injectionAnalytics.HandleGetInjectionAnalytics)

		// Durable injection outbox observability (2026-04-23). These handlers
		// read mailing_campaign_queue directly — the outbox table is its own
		// source of truth, no metrics pipeline involved. Register on the root
		// router so operators can curl them during incidents without going
		// through the /api auth middleware dance when diagnosing a live send.
		s.router.Get("/api/outbox/summary", HandleOutboxSummary(db))
		s.router.Get("/api/outbox/dead-letter", HandleOutboxDeadLetter(db))

		// Wave processor pipeline observability (SA-7, 2026-05-09). Same
		// reason as outbox/summary — register on root router BEFORE the
		// /api auth Route block so chi matches it directly. The throughput
		// provider is wired late by main.go after sendWorkerPool boots;
		// until then the handler returns DB-only data with empty
		// per-domain throughput, which is always correct.
		s.router.Get("/api/wave-processor/status", func(w http.ResponseWriter, req *http.Request) {
			handler := &WaveProcessorStatusHandler{
				DB:                 db,
				ThroughputProvider: s.getWaveProcessorProvider(),
			}
			handler.ServeHTTP(w, req)
		})

		// Background-worker health (heartbeats + stall status). Root router,
		// no auth — operators curl it during incidents; UI polls it.
		s.router.Get("/api/worker-health", HandleWorkerHealth(db))

		// Go runtime profiles behind the admin key (2026-11-05 CPU audit). The
		// net/http/pprof import registers on http.DefaultServeMux, which this
		// binary never serves directly (no http.Handle / ListenAndServe(nil)),
		// so the ONLY path to a profile is this gated route. An unset
		// ADMIN_API_KEY authorizes nobody.
		//   curl -H "X-Admin-Key: $ADMIN_API_KEY" "$BASE/debug/pprof/profile?seconds=30" > cpu.pprof
		//   go tool pprof -top cpu.pprof
		s.router.Handle("/debug/pprof/*", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			http.DefaultServeMux.ServeHTTP(w, req)
		}))

		// Pool isolation admin endpoints — on root router to avoid chi late-registration race
		poolIsolationSvc := &PMTACampaignService{db: db}
		s.router.Get("/api/admin/pool-isolation-status", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			poolIsolationSvc.HandlePoolIsolationStatus(w, req)
		})
		s.router.Post("/api/admin/pool-isolation-activate", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			poolIsolationSvc.HandlePoolIsolationActivate(w, req)
		})

		// Content Desk admin (2026-09-11): releases (manifest / create /
		// status) and the Mac-side ops-report ingest. Root router +
		// X-Admin-Key, closed by default (content_desk_handlers.go). The
		// session routes register in the /mailing group below.
		contentDeskSvc := NewContentDeskService(db)
		contentDeskSvc.RegisterAdminRoutes(s.router)
		// Inbox Score (2026-10-21): per-ISP spam-filter scores + seed placements
		// (internal/api/inbox_score.go). Session routes join the /mailing group below.
		inboxScoreSvc := NewInboxScoreService(db)
		inboxScoreSvc.RegisterAdminRoutes(s.router)

		// Admin: creative-registry sync (ReviewForge phase 2). The operator's
		// laptop tooling (agents/scheduling/forge.py sync) POSTs pipeline-built
		// creatives here; same X-Admin-Key gate as the other admin endpoints.
		creativesSyncSvc := NewCreativesRegistry(db)
		s.router.Post("/api/admin/creatives-sync", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			creativesSyncSvc.HandleSync(w, req)
		})

		// Admin: retroactive campaign→offer attribution backfill (Offer
		// Alignment PART B). Dry-run by default; dry_run=0 stamps. Same
		// X-Admin-Key gate as the other admin endpoints.
		attributionBackfill := HandleAttributionBackfill(db)
		s.router.Post("/api/admin/attribution-backfill", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			attributionBackfill(w, req)
		})

		// Admin: Everflow conversions-report pull → durable per-conversion
		// revenue rows in mailing_everflow_conversions (REQ-037). Enriches
		// postback-written rows with payout/status and backfills missed or
		// blank-sub1 conversions. Same X-Admin-Key gate as the other admin
		// endpoints. Params: days=N (default 7) or from/to (YYYY-MM-DD).
		everflowConversionsSync := HandleEverflowConversionsSync(db)
		s.router.Post("/api/admin/everflow-conversions-sync", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			everflowConversionsSync(w, req)
		})

		// Admin: single transactional send for the operator's outside/desktop
		// services (operator request 2026-08-16, "I want it to go through
		// kumo"). Delegates to the existing HandleSendTransactional pipeline —
		// Liquid rendering, tracking pixel, link rewriting, unsub/CAN-SPAM
		// injection, suppression check, and ESP routing via the sending
		// profile — gated by X-Admin-Key instead of a session (same pattern as
		// /api/admin/creatives-sync, which the operator's laptop tooling
		// uses). KUMO-ONLY by operator directive: the resolved sending profile
		// must carry routing_mode='kumo' (the 11 KumoMTA warmup domains), so a
		// missing/typo'd sending_domain can never silently fall back to the
		// platform default profile and leak API traffic onto a legacy lane.
		s.router.Post("/api/admin/send-transactional", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			bodyBytes, err := io.ReadAll(io.LimitReader(req.Body, 4<<20))
			if err != nil {
				http.Error(w, `{"error":"unreadable body"}`, http.StatusBadRequest)
				return
			}
			var probe struct {
				SendingProfileID *string `json:"sending_profile_id"`
				SendingDomain    string  `json:"sending_domain"`
			}
			json.Unmarshal(bodyBytes, &probe)

			var routingMode sql.NullString
			switch {
			case probe.SendingProfileID != nil && *probe.SendingProfileID != "":
				db.QueryRowContext(req.Context(),
					`SELECT routing_mode FROM mailing_sending_profiles WHERE id = $1 AND status = 'active'`,
					*probe.SendingProfileID).Scan(&routingMode)
			case probe.SendingDomain != "":
				db.QueryRowContext(req.Context(), `
					SELECT routing_mode FROM mailing_sending_profiles
					WHERE status = 'active' AND sending_domain = $1
					ORDER BY is_default DESC, CASE vendor_type WHEN 'pmta' THEN 0 WHEN 'smtp' THEN 1 ELSE 2 END
					LIMIT 1`, probe.SendingDomain).Scan(&routingMode)
			default:
				http.Error(w, `{"error":"sending_domain (or sending_profile_id) is required; this endpoint routes via KumoMTA only — use one of the kumo em.<apex> sending domains"}`, http.StatusBadRequest)
				return
			}
			if !routingMode.Valid || routingMode.String != "kumo" {
				http.Error(w, `{"error":"resolved sending profile is not routing_mode='kumo'; this endpoint sends via KumoMTA only (operator directive 2026-08-16)"}`, http.StatusBadRequest)
				return
			}
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			svc.HandleSendTransactional(w, req)
		})

		// Admin: audience unification Phase 1 backfills (W4c). Both are
		// batched (500 ids per loop, id cursor) so they never run one
		// statement over the whole campaigns table, idempotent
		// (ON CONFLICT DO NOTHING), and safe to re-run. Same X-Admin-Key
		// gate, closed by default. Params: days=N (default 30, max 365).
		audienceLinksBackfill := HandleAudienceLinksBackfill(db)
		s.router.Post("/api/admin/audience-links/backfill", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			audienceLinksBackfill(w, req)
		})
		campaignTagsBackfill := HandleCampaignTagsBackfill(db)
		s.router.Post("/api/admin/campaign-tags/backfill", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			campaignTagsBackfill(w, req)
		})

		// Admin: offer registry sync (audience unification Phase 3). The
		// operator-side registry (mailing-saas agents/scheduling/offers_sync.py)
		// POSTs the Python REGISTRY here; mailing_offers is the canonical
		// store (upsert by landing_page_slug, never deletes). GET returns the
		// key→id map for the drift report. Same X-Admin-Key gate as the
		// other admin endpoints, closed by default.
		offersSyncPost := HandleOffersSyncPost(db)
		s.router.Post("/api/admin/offers/sync", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			offersSyncPost(w, req)
		})
		offersSyncGet := HandleOffersSyncGet(db)
		s.router.Get("/api/admin/offers/sync", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			offersSyncGet(w, req)
		})

		// Admin: bulk-tag canonical CSV loader. Mirrors the local
		// Python loader (scripts/import/load_eo_harvest_keepers.py and
		// .scratch/apr29_load_trugreen_attribits.py) so vendor batches
		// can be imported from a laptop that can reach projectjarvis.io
		// over HTTPS without needing direct RDS connectivity. See
		// upside-down/internal/api/mailing_admin_bulk_tag.go for the
		// full wire-format documentation.
		s.router.Post("/api/admin/bulk-tag-canonical", HandleBulkTagCanonical(db))

		// Admin: retry a PMTA campaign (moves draft/failed → finalizing_audience)
		s.router.Post("/api/admin/campaign-retry/{id}", func(w http.ResponseWriter, req *http.Request) {
			adminKey := os.Getenv("ADMIN_API_KEY")
			if adminKey == "" || req.Header.Get("X-Admin-Key") != adminKey {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			campaignID := chi.URLParam(req, "id")
			var name, status string
			var configJSON sql.NullString
			err := db.QueryRowContext(req.Context(), `SELECT COALESCE(name,''), status, pmta_config::text FROM mailing_campaigns WHERE id = $1`, campaignID).Scan(&name, &status, &configJSON)
			if err != nil {
				respondJSON(w, 404, map[string]string{"error": "campaign not found"})
				return
			}
			allowedRetryStatuses := map[string]bool{"draft": true, "failed": true, "scheduled": true, "preparing": true, "cancelled": true}
			if !allowedRetryStatuses[status] {
				respondJSON(w, 409, map[string]string{"error": "cannot retry campaigns in this status", "status": status})
				return
			}
			if !configJSON.Valid || configJSON.String == "" || configJSON.String == "{}" {
				respondJSON(w, 400, map[string]string{"error": "campaign has no pmta_config"})
				return
			}
			_, err = db.ExecContext(req.Context(), `UPDATE mailing_campaigns SET status = 'finalizing_audience', updated_at = NOW() WHERE id = $1`, campaignID)
			if err != nil {
				respondJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			log.Printf("[Admin-Retry] campaign %s (%s) requeued for audience finalization", campaignID, name)
			respondJSON(w, 200, map[string]interface{}{"id": campaignID, "name": name, "status": "finalizing_audience", "message": "Requeued for audience finalization"})
		})

		// Site engagement events — public (called from coupon-site beacons)
		eventWriter := datanorm.NewEventWriter(db)
		siteEventsHandler := NewSiteEventsHandler(db, eventWriter)
		s.router.Post("/api/v1/site-events", siteEventsHandler.HandleSiteEvent)
		s.router.Options("/api/v1/site-events", siteEventsHandler.HandleSiteEvent)
		s.router.Get("/api/v1/site-events/beacon", siteEventsHandler.HandleSiteEventBeacon)

		// SSE real-time event stream (uses pg_notify)
		dbConnStr := os.Getenv("DATABASE_URL")
		if dbConnStr != "" {
			wsHub := NewWebSocketHub(dbConnStr)
			wsHub.Start()
			s.router.Get("/ws/events", wsHub.HandleSSE)
		}

		// Subscriber 360 view
		sub360 := NewSubscriber360Handler(db, eventWriter)
		s.router.Get("/api/v1/subscribers/{email}/360", sub360.HandleGet360)

		// Content insights (learnings from A/B tests)
		contentInsights := NewContentInsightsHandler(db)
		s.router.Get("/api/v1/content-learnings", contentInsights.HandleGetLearnings)
		s.router.Get("/api/v1/content-learnings/recommend", contentInsights.HandleGetRecommendation)

		// PMTA webhook — public, called by the accounting pipe forwarder on the PMTA server.
		s.router.Post("/engine/webhook", func(w http.ResponseWriter, r *http.Request) {
			if s.pmtaAccountingWebhook != nil {
				s.pmtaAccountingWebhook(w, r)
				return
			}
			http.Error(w, "engine not ready", http.StatusServiceUnavailable)
		})

		// KumoMTA log-hook events — public, called by the Kumo box log_hook.
		// Translates Kumo log records into the same accounting pipeline as PMTA.
		s.router.Post("/engine/kumo", func(w http.ResponseWriter, r *http.Request) {
			if s.kumoEventsWebhook != nil {
				s.kumoEventsWebhook(w, r)
				return
			}
			http.Error(w, "engine not ready", http.StatusServiceUnavailable)
		})

		// Tracking endpoints — public (called from email clients, no auth)
		s.router.Get("/track/open/{data}", svc.HandleTrackOpen)
		s.router.Get("/track/open/{data}/{sig}", svc.HandleTrackOpen)
		s.router.Get("/track/click/{data}", svc.HandleTrackClick)
		s.router.Get("/track/click/{data}/{sig}", svc.HandleTrackClick)
		s.router.Get("/track/unsubscribe/{data}", svc.HandleTrackUnsubscribe)
		s.router.Get("/track/unsubscribe/{data}/{sig}", svc.HandleTrackUnsubscribe)
		// RFC 8058: mail clients POST to the List-Unsubscribe URL with List-Unsubscribe=One-Click
		s.router.Post("/track/unsubscribe/{data}", svc.HandleTrackUnsubscribe)
		s.router.Post("/track/unsubscribe/{data}/{sig}", svc.HandleTrackUnsubscribe)

		// Conversion alerts → operator's #conversions Slack channel. Selected
		// from env (SLACK_CONVERSIONS_WEBHOOK_URL > SLACK_BOT_TOKEN +
		// SLACK_CONVERSIONS_CHANNEL > noop). Shared by both Everflow conversion
		// entry points below.
		conversionNotifier := notify.ConversionsFromEnv()
		// CPC payouts (mailing_offers.payout_type='cpc') → #click-revenue, never
		// #conversions (operator 2026-10-26).
		clickRevenueNotifier := notify.ClickRevenueFromEnv()

		// Everflow conversion postback — public (called by Everflow servers)
		efPostback := NewEverflowPostbackHandler(db).WithConversionNotifier(conversionNotifier).WithClickRevenueNotifier(clickRevenueNotifier)
		s.router.Post("/api/mailing/everflow/postback", efPostback.HandlePostback)
		s.router.Get("/api/mailing/everflow/postback", efPostback.HandlePostback)

		// Everflow click postback — public (called by Everflow on every click).
		// Phase 1 (2026-06-01): records to mailing_journey_event_triggers; the
		// JourneyEventEnroller worker (Phase 2) consumes the queue and creates
		// journey enrollments. Mounted on s.router so Everflow can call it
		// without auth headers, same as the conversion postback.
		efClickPostback := NewEverflowClickPostbackHandler(db).WithConversionNotifier(conversionNotifier).WithClickRevenueNotifier(clickRevenueNotifier)
		s.router.Post("/api/mailing/everflow/click-postback", efClickPostback.HandleClickPostback)
		s.router.Get("/api/mailing/everflow/click-postback", efClickPostback.HandleClickPostback)

		// Converter-journey event bridge (2026-07-27) — public server-to-server
		// inlet for OUR funnel apps (WCL leadgen-form): lead_accepted +
		// session_progress events → mailing_journey_events (swept by the
		// JourneyAbandonDetector worker). Optional shared secret via env
		// JOURNEY_EVENTS_KEY. Same posture as the Everflow postbacks above.
		// The prefill GET is gated by JOURNEY_PREFILL_ENABLED — default ON
		// since the 2026-07-27 provider approval ("false" disarms → 404);
		// compliant shape + per-field provenance live funnel-side — see
		// journey_events_bridge.go.
		journeyBridge := NewJourneyEventsBridge(db)
		s.router.Post("/api/mailing/journey/events", journeyBridge.HandleJourneyEvent)
		s.router.Get("/api/mailing/journey/prefill", journeyBridge.HandlePrefill)

		// Smart Link Gateway — public endpoints on the root router:
		//   GET  /api/smartlinks/public/:brand_root/:slug  — brand site resolves a slug
		//   POST /api/smartlinks/hit                       — brand site logs a bot/human verdict
		// Registered on s.router (NOT inside the /api auth Route block) because
		// these are server-to-server calls from the brand sites' Next.js
		// backends, made without an operator session cookie — CORS does not
		// gate them (it only constrains browsers). The public-resolve payload
		// contains no secrets, only the review slug + offer URL the brand
		// site needs to render the gateway. Same posture as the Everflow
		// postbacks above. smartLinks is also used by the admin CRUD group
		// under /api/mailing/smartlinks below.
		smartLinks := NewSmartLinkService(db)
		s.router.Get("/api/smartlinks/public/{brand_root}/{slug}", smartLinks.HandlePublicResolve)
		s.router.Post("/api/smartlinks/hit", smartLinks.HandleHit)

		// Inbound mailto: unsubscribe webhook — public (called by AWS SNS, no auth headers).
		// SNS does not authenticate; handler verifies the SNS envelope shape and the
		// base64-encoded orgID|campaignID|subscriberID token in the recipient localpart.
		// Registered on s.router (not inside apiRouter) so SNS POSTs aren't 401'd by the
		// auth middleware. Mirrors the pattern already used for /engine/webhook (PMTA
		// accounting forwarder) and /api/mailing/everflow/postback (Everflow servers).
		s.router.Post("/api/mailing/webhooks/unsub-inbound", svc.HandleInboundMailtoUnsubscribe)

		// Data Partner Ingestion public API — authenticated by X-Partner-Key
		// header inside the chi.Group, NOT by the session/admin-key auth that
		// /api/* routes inherit. Registered on s.router for the same reason
		// the SNS webhook is — partners hit this directly from their backend.
		// See PartnerKeyAuth middleware in partner_api_key_middleware.go.
		partnerIngest := NewPartnerIngestHandler(db, s.partnerIngestS3)
		s.router.Get("/api/partner-ingest/v1/schema", partnerIngest.HandleGetSchema)
		s.router.Group(func(pg chi.Router) {
			pg.Use(PartnerKeyAuth(db))
			pg.Post("/api/partner-ingest/v1/records", partnerIngest.HandlePostRecords)
			pg.Get("/api/partner-ingest/v1/batches/{id}", partnerIngest.HandleGetBatch)
		})

		// Site contract (site_contract.go) — the ONE server-to-server
		// contract brand sites use to push subscribe / preferences /
		// unsubscribe events. Public routes: the X-Site-Key is checked in the
		// handler (same posture as partner ingest above). Until the
		// suppression hub is built the events route answers 503.
		s.router.Get("/api/sites/v1/schema", HandleSiteContractSchema)
		s.router.Post("/api/sites/v1/events", func(w http.ResponseWriter, r *http.Request) {
			if h := siteContractHandler.Load(); h != nil {
				h.HandleEvent(w, r)
				return
			}
			siteErr(w, http.StatusServiceUnavailable, "unavailable", "the platform is starting; retry with the same event_id")
		})

		// Recipient preference page + token unsubscribe (preferences_page.go).
		// Public: recipients arrive from email links with no session. The
		// page needs the suppression hub, which is built later in this
		// goroutine; until preferencesHandler is published it answers 503.
		// (Replaces the 2026-09-11 stub: static page, reflected XSS via sid,
		// and a GET /unsubscribe that ignored its token and globally
		// unsubscribed any subscriber UUID.)
		s.router.Get("/preferences", func(w http.ResponseWriter, r *http.Request) {
			if h := preferencesHandler.Load(); h != nil {
				h.HandleGet(w, r)
				return
			}
			renderPrefsNeutral(w, http.StatusServiceUnavailable, neutralUnavailable, "", "")
		})
		s.router.Post("/preferences", func(w http.ResponseWriter, r *http.Request) {
			if h := preferencesHandler.Load(); h != nil {
				h.HandlePost(w, r)
				return
			}
			renderPrefsNeutral(w, http.StatusServiceUnavailable, neutralUnavailable, "", "")
		})
		s.router.Post("/preferences/fresh-link", func(w http.ResponseWriter, r *http.Request) {
			if h := preferencesHandler.Load(); h != nil {
				h.HandleFreshLink(w, r)
				return
			}
			renderPrefsNeutral(w, http.StatusServiceUnavailable, neutralUnavailable, "", "")
		})

		// GET /unsubscribe: a v1 token goes to the preference page; the legacy
		// ?sid=&cid=&token=<md5> links (context_builder) authorize nothing.
		s.router.Get("/unsubscribe", handleUnsubscribeLanding)

		// One-click unsubscribe — public (RFC 8058, email clients POST directly)
		var oneClickHandler http.HandlerFunc
		s.router.Post("/unsubscribe/one-click", func(w http.ResponseWriter, r *http.Request) {
			if oneClickHandler != nil {
				oneClickHandler(w, r)
				return
			}
			http.Error(w, "not ready", http.StatusServiceUnavailable)
		})

		s.apiRouter.Route("/mailing", func(r chi.Router) {
			// Smart Link Gateway admin CRUD — mounted first in this group
			// because it's cheap (no init cost) and we want the admin UI's
			// CRUD path live before the engine init below blocks for
			// several seconds.
			r.Route("/smartlinks", func(sl chi.Router) {
				sl.Get("/", smartLinks.HandleAdminList)
				sl.Post("/", smartLinks.HandleAdminCreate)
				// Diagnostics MUST be registered before the {id} routes so
				// chi routes /diagnostics to its handler instead of matching
				// the wildcard.
				sl.Get("/diagnostics", smartLinks.HandleAdminDiagnostics)
				sl.Patch("/{id}", smartLinks.HandleAdminUpdate)
				sl.Delete("/{id}", smartLinks.HandleAdminDelete)
			})

			// Creative registry reads (ReviewForge phase 2) — cheap, mounted
			// early like data-partners. Writes go through the admin-gated
			// /api/admin/creatives-sync on the root router below.
			creativesRegistry := NewCreativesRegistry(db)
			r.Route("/creatives", func(c chi.Router) {
				c.Get("/", creativesRegistry.HandleList)
				c.Get("/{id}/preview", creativesRegistry.HandlePreview)
				// Approval + money-link-test surface (creatives_registry.go).
				c.Post("/{id}/approve", creativesRegistry.HandleApprove)
				c.Post("/{id}/reject", creativesRegistry.HandleReject)
				c.Post("/{id}/money-link-check", creativesRegistry.HandleMoneyLinkCheck)
				// Send a single proof of a registry creative (creative_proof_send.go),
				// reusing the offer proof-send machinery (PMTA + tracking injection).
				creativeProofSvc := NewProofSendHandler(db)
				c.Post("/{id}/send-proof", creativeProofSvc.HandleCreativeProof)
				// Report which of a creative's money links are already mapped to
				// a tracking-layer /o/ hash (creative_offer_links.go). Uses the
				// SAME moneylink.Normalize the send worker mints with, so the UI
				// never disagrees with the send path. Read-only; the create
				// action is the existing POST /api/mailing/smartlinks.
				c.Get("/{id}/offer-links", creativeProofSvc.HandleCreativeOfferLinks)
			})

			// Creative Studio v2 — ReviewForge engine sidecar orchestration +
			// embedded creative agent (see creative_studio.go / creative_agent.go).
			creativeStudio := NewCreativeStudioService(db)
			creativeAgent := NewCreativeAgent(db, s.openAIConfig, creativeStudio)
			r.Route("/creative-studio", func(c chi.Router) {
				c.Get("/status", creativeStudio.HandleStatus)
				c.Get("/brands", creativeStudio.HandleBrands)
				c.Get("/subject-lines", creativeStudio.HandleSubjectLines)
				c.Post("/generate", creativeStudio.HandleGenerate)
				c.Post("/agent/chat", creativeAgent.HandleChat)
				c.Get("/agent/conversations", creativeAgent.HandleListConversations)
				c.Get("/agent/conversations/{id}", creativeAgent.HandleGetConversation)
			})

			// Offer Proofs — Creative Studio "Offers" sub-view (offer_proofs.go).
			// Upload a network creative → rehost images + inject footer/unsub →
			// email to account managers → manual approve (domains/ISPs/variants) →
			// registry of active/inactive approved proofs. imageCDN is shared so
			// the create path rehosts server-side via the same S3/CDN pipeline.
			offerProofs := NewOfferProofsService(db,
				NewImageCDNHandlers(db, s.s3Client, s.imageBucket, s.cdnDomain, s.awsRegion))
			r.Route("/offer-proofs", func(c chi.Router) {
				c.Get("/", offerProofs.HandleList)
				c.Post("/", offerProofs.HandleCreate)
				c.Get("/isps", offerProofs.HandleISPs)
				c.Post("/bulk", offerProofs.HandleBulk)
				c.Get("/{id}", offerProofs.HandleGet)
				c.Get("/{id}/preview", offerProofs.HandlePreview)
				c.Patch("/{id}", offerProofs.HandleUpdate)
				c.Post("/{id}/approve", offerProofs.HandleApprove)
				c.Post("/{id}/reject", offerProofs.HandleReject)
				c.Post("/{id}/rehost", offerProofs.HandleRehostProof)
				c.Post("/{id}/send", offerProofs.HandleSend)
			})
			r.Route("/proof-recipients", func(c chi.Router) {
				c.Get("/", offerProofs.HandleListRecipients)
				c.Post("/", offerProofs.HandleCreateRecipient)
				c.Patch("/{id}", offerProofs.HandleUpdateRecipient)
				c.Delete("/{id}", offerProofs.HandleDeleteRecipient)
			})

			// Data Partner Ingestion admin endpoints — authenticated via the
			// session / X-Admin-Key auth that wraps the /api router. Mounted
			// FIRST in this group because they're cheap and we want them up
			// before the engine init below blocks for several seconds.
			partnerAdmin := NewPartnerAdminHandler(db)
			r.Route("/data-partners", func(dp chi.Router) {
				dp.Get("/dashboard", partnerAdmin.HandleGetDashboard)
				dp.Get("/drip-performance", partnerAdmin.HandleGetDripPerformance)
				dp.Get("/feed-funnel", partnerAdmin.HandleGetFeedFunnel)
				dp.Get("/previous-activations", partnerAdmin.HandleGetPreviousActivations)
				dp.Get("/warmup-progress", partnerAdmin.HandleGetWarmupProgress)
				dp.Get("/", partnerAdmin.HandleListPartners)
				dp.Post("/", partnerAdmin.HandleCreatePartner)
				dp.Get("/datasets", partnerAdmin.HandleListDatasets)
				dp.Get("/datasets/human-rollup", partnerAdmin.HandleGetDatasetHumanRollup)
				dp.Post("/{id}/datasets", partnerAdmin.HandleCreateDataset)
				dp.Get("/datasets/{id}/throughput", partnerAdmin.HandleGetDatasetThroughput)
				dp.Get("/datasets/{id}/offer-performance", partnerAdmin.HandleGetDatasetOfferPerformance)
				dp.Get("/datasets/{id}/quality-report", partnerAdmin.HandleDatasetQualityReport)
				dp.Put("/datasets/{id}/isp-distribution", partnerAdmin.HandleUpdateISPDistribution)
				dp.Get("/lanes/{vertical}/health", partnerAdmin.HandleGetLaneHealth)
				dp.Post("/datasets/{id}/emergency-stop", partnerAdmin.HandleEmergencyStopDataset)
				dp.Post("/datasets/{id}/resume", partnerAdmin.HandleResumeDataset)
				// Intake pause/resume (intake_paused) — independent of the
				// sending pause above (operator ruling, brain #3823).
				dp.Post("/datasets/{id}/intake-pause", partnerAdmin.HandleIntakePauseDataset)
				dp.Post("/datasets/{id}/intake-resume", partnerAdmin.HandleIntakeResumeDataset)
				// express_dispatch toggle (mail-on-arrival). The orchestrator
				// reads the flag live per wave — next-tick effect, no deploy.
				dp.Post("/datasets/{id}/express", partnerAdmin.HandleSetDatasetExpress)
				dp.Get("/creatives", partnerAdmin.HandleListCreatives)
				dp.Put("/creatives/{vertical}/{brand}", partnerAdmin.HandleUpdateCreative)
				dp.Get("/audit-log", partnerAdmin.HandleListAuditLog)
				// API key lifecycle (partner_key_handlers.go): list / rotate /
				// revoke — the raw key is returned ONCE at rotate, only the
				// prefix is ever listed.
				dp.Get("/datasets/{id}/keys", partnerAdmin.HandleListDatasetKeys)
				dp.Post("/datasets/{id}/rotate-key", partnerAdmin.HandleRotateDatasetKey)
				dp.Post("/keys/{keyId}/revoke", partnerAdmin.HandleRevokeKey)
				// Allowed verticals — sourced from api.PartnerVerticals (the
				// ONE Go source; the DB CHECK constraint enforces it).
				dp.Get("/verticals", partnerAdmin.HandleListVerticals)
				// Reservoir totals (partner_reservoir_handlers.go) — one
				// grouped scan of partner_clean_queue behind a 60s cache;
				// ?refresh=1 forces it. Read-only.
				dp.Get("/reservoir", NewPartnerReservoirHandler(db).HandleGetReservoir)
			})

			// Data Ingest dashboard (REQ 2026-09-20). Counters live in Redis
			// (s.redisClient is set at main.go:312, BEFORE this function runs,
			// and may be nil — the service then renders every live field
			// not_measured rather than a confident zero). Sibling routes under
			// /data-ingest/static (the S3 upload door) mount separately.
			diSvc := NewDataIngestService(db, s.redisClient)
			// The reservoir scan (partner_clean_queue GROUP BY, 30–70s under
			// send load) runs in the background from here on; no request
			// path ever executes it (operator: "doesn't load the database").
			diSvc.StartQueueStateRefresher(context.Background())
			partnerAdmin.queueCounts = diSvc.queueCountsSnapshot
			// Cross-task SSE fan-out: deltas applied by the other task reach
			// this task's /stream subscribers via Redis pub/sub.
			dataingest.StartDeltaRelay(context.Background(), s.redisClient, dataingest.DefaultHub())
			r.Route("/data-ingest", diSvc.RegisterRoutes)
			// The S3 static upload door (data_ingest_static.go): presign →
			// complete → register; refuses a key that is not in the bucket.
			r.Route("/data-ingest/static", NewDataIngestStaticService(db, s.partnerIngestS3).RegisterRoutes)
			// New Data Pipeline screen (Data Center → Pipeline,
			// data_pipeline_daily_handlers.go): POST /rollup is X-Admin-Key
			// only; GET /summary takes the Data Center session gate.
			r.Route("/data-pipeline", NewDataPipelineService(db).RegisterRoutes)

			// Operator CSV ingestion for partner datasets
			// (partner_csv_ingest.go): preview + commit reuse the EXACT batch
			// persistence path the partner API door uses. Session/admin auth
			// via the /api router — never partner-key auth.
			partnerCSVIngest := NewPartnerCSVIngestService(db, s.partnerIngestS3)
			partnerCSVIngest.RegisterRoutes(r)

			// Engine ingestor + PMTA accounting webhook first — the rest of this group registers
			// hundreds of routes; main is blocked for that whole time while ListenAndServe is live.
			// === PMTA MULTI-AGENT GOVERNANCE ENGINE ===
			engineOrgID := "00000000-0000-0000-0000-000000000001"
			ispClassifier := engine.NewISPRegistry()
			signalStore := &engine.DBSignalStore{DB: db}
			signalProcessor := engine.NewSignalProcessor(signalStore, engineOrgID, ispClassifier)

			// Alerter + ingestor + accounting webhook before suppression/agent DB restores — those can
			// take minutes; ListenAndServe runs concurrently and PMTA accounting must not 503 that long.
			alertSMTPPort := 587
			if p := os.Getenv("ALERT_SMTP_PORT"); p != "" {
				if parsed, err := strconv.Atoi(p); err == nil {
					alertSMTPPort = parsed
				}
			}
			alertFrom := os.Getenv("ALERT_FROM")
			if alertFrom == "" {
				alertFrom = "alerts@projectjarvis.io"
			}
			alertTo := os.Getenv("ALERT_TO")
			if alertTo == "" {
				alertTo = "drisan@jamesventurescorp.com"
			}
			alerterCfg := engine.AlerterConfig{
				SMTPHost: os.Getenv("ALERT_SMTP_HOST"),
				SMTPPort: alertSMTPPort,
				From:     alertFrom,
				To:       []string{alertTo},
			}
			alerter := engine.NewAlerter(alerterCfg)

			pmtaMgmtHost := os.Getenv("PMTA_MGMT_HOST")
			pmtaMgmtPort := 19000
			pmtaMgmtUser := os.Getenv("PMTA_MGMT_USER")
			pmtaMgmtPass := os.Getenv("PMTA_MGMT_PASSWORD")
			ingestorCfg := engine.IngestorConfig{
				PMTAHost:     pmtaMgmtHost,
				PMTAPort:     pmtaMgmtPort,
				PMTAUser:     pmtaMgmtUser,
				PMTAPassword: pmtaMgmtPass,
			}
			if pmtaMgmtHost == "" {
				log.Println("[WARNING] PMTA_MGMT_HOST not set — engine signal polling DISABLED. Agents will not receive live data.")
			} else {
				log.Printf("[engine] PMTA polling configured: host=%s port=%d", pmtaMgmtHost, pmtaMgmtPort)
			}
			ingestor := engine.NewIngestor(ispClassifier, signalProcessor, ingestorCfg)
			ingestor.SetDB(db)
			ingestor.SetAlerter(alerter)

			if s.redisClient != nil {
				signalProcessor.SetRedisClient(s.redisClient)
				ingestor.SetRedisClient(s.redisClient)
				svc.SetRedisClient(s.redisClient)
				log.Println("[engine] Engagement telemetry bridge enabled (Redis-backed)")
			}

			acctCtx := context.Background()
			if s.shutdownCtx != nil {
				acctCtx = s.shutdownCtx
			}
			ingestor.StartAccountingWebhookWorkers(acctCtx)
			r.Post("/engine/webhook", ingestor.HandleWebhook)
			s.pmtaAccountingWebhook = ingestor.HandleWebhook
			s.kumoEventsWebhook = ingestor.HandleKumoWebhook
			log.Println("[engine] PMTA accounting webhook ready (public /engine/webhook)")
			log.Println("[engine] Kumo events webhook ready (public /engine/kumo)")

			// Site pixel management and real-time traffic
			r.Get("/site-pixel/snippet", siteEventsHandler.HandleGetPixelSnippet)
			r.Get("/site-pixel/traffic", siteEventsHandler.HandleGetSiteTraffic)
			r.Get("/site-pixel/traffic/stream", siteEventsHandler.HandleSiteTrafficStream)
			r.Get("/site-pixel/domains", siteEventsHandler.HandleGetTrackedDomains)
			r.Get("/site-pixel/visitors", siteEventsHandler.HandleGetIdentifiedVisitors)
			r.Get("/site-pixel/isp-reconciliation", siteEventsHandler.HandleISPReconciliation)
			r.Get("/site-pixel/ghost-visitors", siteEventsHandler.HandleGhostVisitors)

			// Platform info
			r.Get("/version", s.HandleVersion)

			// Attribution review — upload Everflow click + conversion CSVs
			// and resolve them back to subscriber profiles via IP+time
			// correlation against mailing_tracking_events. Lives under
			// /api/mailing/* so it inherits the same auth as the rest of
			// the dashboard.
			attributionHandler := NewAttributionHandler(svc)
			r.Post("/attribution/match-csv", attributionHandler.HandleMatchCSV)

			// Core CRUD
			r.Get("/dashboard", svc.HandleDashboard)
			r.Get("/lists", svc.HandleGetLists)
			r.Get("/lists/activity", svc.HandleListActivity)
			r.Post("/lists", svc.HandleCreateList)
			r.Get("/lists/{listId}/subscribers", svc.HandleGetSubscribers)
			r.Post("/lists/{listId}/subscribers", svc.HandleAddSubscriber)
			r.Patch("/lists/{listId}/subscribers/{email}", svc.HandlePatchSubscriber)
			r.Delete("/lists/{listId}/subscribers/{email}", svc.HandleDeleteSubscriber)
			r.Get("/lists/{listId}/recommendations", svc.HandleListRecommendations)

			// Suppressions
			r.Get("/suppressions", svc.HandleGetSuppressions)
			r.Post("/suppressions", svc.HandleAddSuppression)
			r.Delete("/suppressions/{email}", svc.HandleRemoveSuppression)

			// Campaigns - Now handled by Modern Campaign Builder (registered below)
			// Legacy routes kept for tracking events only
			r.Get("/campaigns/{campaignId}/events", svc.HandleGetTrackingEvents)

			// Email Sending
			r.Post("/send", svc.HandleSendEmail)
			r.Post("/send-test", svc.HandleSendTestEmail)
			r.Post("/send-transactional", svc.HandleSendTransactional)

			// Real-time Tracking (open, click, unsubscribe)
			r.Get("/track/open/{data}", svc.HandleTrackOpen)
			r.Get("/track/click/{data}", svc.HandleTrackClick)
			r.Get("/track/unsubscribe/{data}", svc.HandleTrackUnsubscribe)

			// Throttling
			r.Get("/throttle/status", svc.HandleThrottleStatus)
			r.Post("/throttle/config", svc.HandleThrottleConfig)

			// Inbox Profiles
			r.Get("/profiles", svc.HandleGetProfiles)
			r.Get("/profiles/stats", svc.HandleGetProfileStats)
			r.Get("/profiles/{email}", svc.HandleGetProfile)

			// Analytics & Decisions
			r.Get("/analytics/campaign/{campaignId}", svc.HandleCampaignAnalytics)
			r.Get("/analytics/optimal-send", svc.HandleOptimalSendTime)
			r.Get("/analytics/decision/{email}", svc.HandleSendDecision)

			// Suggestions
			r.Get("/suggestions", svc.HandleGetSuggestions)
			r.Post("/suggestions", svc.HandleAddSuggestion)
			r.Patch("/suggestions/{id}", svc.HandleUpdateSuggestion)

			// Sending Plans
			r.Get("/sending-plans", svc.HandleGetSendingPlans)
			r.Get("/delivery-servers", svc.HandleGetDeliveryServers)

			// Infrastructure preflight check
			r.Get("/preflight", s.HandlePreflightCheck)

			// ISP Agent Intelligence
			r.Get("/isp-agents", svc.HandleGetISPAgents)

			// === ADVANCED FEATURES ===

			// Bounce/Complaint Webhooks (auto-suppression)
			r.Post("/webhooks/sparkpost", advSvc.HandleSparkPostWebhook)
			r.Post("/webhooks/ses", advSvc.HandleSESWebhook)

			// A/B Testing
			r.Get("/ab-tests", advSvc.HandleGetABTests)
			r.Post("/ab-tests", advSvc.HandleCreateABTest)
			r.Get("/ab-tests/{testId}", advSvc.HandleGetABTest)
			r.Post("/ab-tests/{testId}/start", advSvc.HandleStartABTest)
			r.Post("/ab-tests/{testId}/pick-winner", advSvc.HandlePickWinner)

			// Campaign Management (Extended) - Note: PUT/DELETE handled by CampaignBuilder below
			r.Post("/campaigns/{campaignId}/clone", advSvc.HandleCloneCampaign)
			r.Post("/campaigns/{campaignId}/schedule", advSvc.HandleScheduleCampaign)
			// r.Put and r.Delete moved to CampaignBuilder for full field support

			// Subscriber Import
			r.Post("/lists/{listId}/import", advSvc.HandleImportSubscribers)
			r.Get("/imports", advSvc.HandleGetImportJobs)
			r.Get("/imports/{jobId}", advSvc.HandleGetImportJob)
			r.Get("/import-jobs/{jobId}", advSvc.HandleGetImportJob) // Alias for frontend

			// Segments
			r.Get("/segments", advSvc.HandleGetSegments)
			r.Post("/segments", advSvc.HandleCreateSegment)
			r.Post("/segments/refresh-all", advSvc.HandleRefreshAllSegments)
			r.Get("/segments/{segmentId}", advSvc.HandleGetSegment)
			r.Put("/segments/{segmentId}", advSvc.HandleUpdateSegment)
			r.Get("/segments/{segmentId}/preview", advSvc.HandlePreviewSegment)
			r.Delete("/segments/{segmentId}", advSvc.HandleDeleteSegment)

			// Automation Workflows (Journeys)
			r.Get("/automations", advSvc.HandleGetAutomations)
			r.Post("/automations", advSvc.HandleCreateAutomation)
			r.Get("/automations/{workflowId}", advSvc.HandleGetAutomation)
			r.Put("/automations/{workflowId}", advSvc.HandleUpdateAutomation)
			r.Post("/automations/{workflowId}/activate", advSvc.HandleActivateAutomation)
			r.Post("/automations/{workflowId}/pause", advSvc.HandlePauseAutomation)
			r.Get("/automations/{workflowId}/enrollments", advSvc.HandleGetEnrollments)

			// Journey Visualization & Analytics
			r.Get("/journeys/{workflowId}/visualization", advSvc.HandleGetJourneyVisualization)
			r.Get("/journeys/{workflowId}/analytics", advSvc.HandleGetJourneyAnalytics)
			r.Get("/journeys/subscriber/{email}", advSvc.HandleGetSubscriberJourney)
			r.Post("/journeys/{workflowId}/enroll", advSvc.HandleEnrollSubscriberInJourney)
			r.Post("/journey-center/journeys/{workflowId}/enrollments", advSvc.HandleEnrollSubscriberInJourney)

			// Templates
			r.Get("/templates", advSvc.HandleGetTemplates)
			r.Post("/templates", advSvc.HandleCreateTemplate)
			r.Get("/templates/{templateId}", advSvc.HandleGetTemplate)
			r.Put("/templates/{templateId}", advSvc.HandleUpdateTemplate)
			r.Post("/templates/{templateId}/clone", advSvc.HandleCloneTemplate)
			r.Delete("/templates/{templateId}", advSvc.HandleDeleteTemplate)

			// Tags
			r.Get("/tags", advSvc.HandleGetTags)
			r.Post("/tags", advSvc.HandleCreateTag)
			r.Post("/subscribers/{subscriberId}/tags", advSvc.HandleAssignTags)

			// Enhanced Analytics
			r.Get("/analytics/campaigns/{campaignId}/timeline", advSvc.HandleCampaignTimeline)
			r.Get("/analytics/campaigns/{campaignId}/domains", advSvc.HandleCampaignByDomain)
			r.Get("/analytics/campaigns/{campaignId}/devices", advSvc.HandleCampaignByDevice)
			r.Get("/analytics/overview", advSvc.HandleAnalyticsOverview)
			r.Get("/analytics/isp-performance", advSvc.HandleISPPerformance)
			r.Get("/analytics/isp-sending-insights", advSvc.HandleISPSendingInsights)
			r.Get("/analytics/active-sends", advSvc.HandleActiveSends)
			r.Get("/analytics/bounce-reasons", advSvc.HandleBounceReasons)
			r.Get("/analytics/cross-brand-cap", advSvc.HandleCrossBrandCapMetrics)
			r.Get("/analytics/sds-audience-health", advSvc.HandleSDSAudienceHealth)
			r.Get("/analytics/welcome-cohort-audit", advSvc.HandleWelcomeCohortAudit)
			r.Get("/analytics/welcome-audience-health", advSvc.HandleWelcomeAudienceHealth)
			r.Get("/analytics/audience-cadence-by-isp", advSvc.HandleAudienceCadenceByISP)
			r.Post("/analytics/audience-cadence-by-isp/refresh", advSvc.HandleAudienceCadenceRefresh)
			r.Get("/analytics/harvest-performance", advSvc.HandleHarvestPerformance)

			// Promoted analytics handlers (Phase D — Metrics Consistency &
			// Analytics Restructure). Handlers live in
			// mailing_analytics_promoted.go but were never wired — frontend
			// (AnalyticsTabs.tsx wave-scheduler-health call, etc.) was 404ing.
			r.Get("/analytics/wave-scheduler-health", advSvc.HandleWaveSchedulerHealth)
			r.Get("/analytics/queue-status-histogram", advSvc.HandleQueueStatusHistogram)
			r.Get("/analytics/dispatch-timeline", advSvc.HandleDispatchTimeline)
			r.Get("/analytics/terminal-state-matrix", advSvc.HandleTerminalStateMatrix)

			// Campaign Summary (Phase 0 analytics rebuild) — fast, accurate
			// Campaign Center read-path. List reads pre-aggregated counters
			// (no html_content); detail uses the terminal-state grain;
			// reconcile explains PMTA-relay vs SES-delivery divergence.
			r.Get("/analytics/campaign-summary", advSvc.HandleCampaignSummaryList)
			r.Get("/analytics/campaign-summary/{id}", advSvc.HandleCampaignSummaryByID)
			r.Get("/analytics/campaign-summary/{id}/reconcile", advSvc.HandleCampaignSummaryReconcile)

			// Campaign Center inline analytics (Round-3 §1) — tracking-event
			// derived (campaign counters never used). timeseries/detail are
			// fetched lazily on row expand; list-metrics is ONE grouped event
			// scan per visible list page (≤50 ids) plus per-drip-tag rollups
			// for the drip-visibility toggle. See campaign_timeseries.go.
			r.Get("/campaigns/{id}/timeseries", advSvc.HandleCampaignTimeseries)
			r.Get("/campaigns/{id}/detail", advSvc.HandleCampaignInlineDetail)
			r.Get("/campaigns/list-metrics", advSvc.HandleCampaignListMetrics)

			// Current-day (Denver/MT) performance snapshot — read-only
			// operator dashboard aggregated by sending domain or by offer
			// (group_by=domain|offer). Domain view mirrors the
			// #customer-acquisition Slack digest; offer view adds
			// slug-anchored EXACT clicks + best-effort campaign→offer
			// volume. See performance_snapshot.go.
			r.Get("/performance/snapshot", advSvc.HandlePerformanceSnapshot)

			// Analytics event lake READ layer (Athena-backed) — read-only
			// query surface over s3://ignite-analytics-lake. Disabled by
			// default (ANALYTICS_ATHENA_OUTPUT unset); status always works,
			// summary/events/breakdown degrade gracefully. breakdown is the
			// generic GROUP BY surface (1..3 whitelisted dims + eq filters).
			// See handlers_analytics_lake.go.
			r.Get("/analytics/lake/status", s.HandleLakeStatus)
			r.Get("/analytics/lake/summary", s.HandleLakeSummary)
			r.Get("/analytics/lake/events", s.HandleLakeEvents)
			r.Get("/analytics/lake/breakdown", s.HandleLakeBreakdown)
			r.Get("/analytics/lake/lanes", s.HandleLakeLanes) // sending environments + their lake scope (lake_lanes.go)
			r.Get("/analytics/lake/cube", s.HandleLakeCube)   // one-scan Reporting data, sliced in the browser
			r.Get("/analytics/campaign-tree", s.HandleCampaignTree)
			r.Get("/analytics/campaign-tree/campaigns", s.HandleCampaignTreeCampaigns)
			r.Get("/analytics/deferral-funnel", s.HandleDeferralFunnel)

			// Engagement KPIs (READ ONLY) — HUMAN opens/clicks from Postgres
			// mailing_tracking_events via the ignite_event_verdict() function.
			// The lake only carries SES-webhook engagement and its is_machine_*
			// columns are inert, so the Range Overview KPI strip sources its
			// open/click tiles here. See handlers_analytics_engagement.go.
			r.Get("/analytics/engagement", s.HandleEngagementSummary)

			// Creatives reporting (READ ONLY) — which creative × subject ×
			// sending-domain combos drive money-link clicks & conversions for
			// a chosen offer. Identity FK columns are inert; keys are the
			// cratoolpro money-slug in link_url + campaign_id, creative identity
			// = md5(html_content). /offers lists offers that actually ran (by
			// money_clicks); the base route is the per-creative|subject
			// breakdown. Org-scoped on every table. See
			// handlers_analytics_creatives.go.
			r.Get("/analytics/creatives/offers", s.HandleAnalyticsCreativeOffers)
			r.Get("/analytics/creatives", s.HandleAnalyticsCreatives)
			r.Get("/analytics/creatives/preview", s.HandleAnalyticsCreativePreview)

			// Offer Alignment (READ ONLY) — the decision surface offer × ISP
			// × data-source × creative × subject. matrix reads the snapshot
			// table (worker above); offer/evidence are live (2 Athena calls +
			// campaign-set-scoped PG). Delivery = lake pmta+ses truth;
			// engagement = PG verdict-human money clicks; badges/actions from
			// classifyAlignmentCell (single threshold source). See
			// handlers_offer_alignment.go + METRIC_CONTRACT.md "Offer
			// Alignment".
			r.Get("/offer-alignment/matrix", s.HandleOfferAlignmentMatrix)
			r.Get("/offer-alignment/offer", s.HandleOfferAlignmentOffer)
			r.Get("/offer-alignment/evidence", s.HandleOfferAlignmentEvidence)
			r.Post("/offer-alignment/refresh", s.HandleOfferAlignmentRefresh)

			// AUDIENCE LAKE read layer — Athena queries over the
			// ignite_analytics.audience table (daily full-replace snapshot
			// of mailing_subscribers, dt-partitioned). Same degradation
			// contract as the event-lake routes above. breakdown slices one
			// snapshot; source-performance joins a snapshot against
			// email_events; first-touch counts first-in-lake recipients per
			// day; member is a single-address profile + 90d event history.
			// See handlers_analytics_audience.go.
			r.Get("/analytics/lake/audience/status", audienceCached(s.HandleAudienceLakeStatus))
			r.Get("/analytics/lake/audience/breakdown", audienceCached(s.HandleAudienceLakeBreakdown))
			r.Get("/analytics/lake/audience/source-performance", audienceCached(s.HandleAudienceLakeSourcePerformance))
			r.Get("/analytics/lake/audience/first-touch", audienceCached(s.HandleAudienceLakeFirstTouch))
			r.Get("/analytics/lake/audience/member", s.HandleAudienceLakeMember)

			// Cross-Campaign Reporting
			r.Get("/reports/campaigns", advSvc.HandleCampaignComparison)
			r.Get("/reports/top-performers", advSvc.HandleTopPerformers)
			r.Get("/reports/lists", advSvc.HandleListPerformance)
			r.Get("/reports/engagement", advSvc.HandleEngagementReport)
			r.Get("/reports/deliverability", advSvc.HandleDeliverabilityReport)
			r.Get("/reports/infrastructure", advSvc.HandleInfrastructureBreakdown)
			r.Get("/reports/revenue", advSvc.HandleRevenueReport)

			// Historical Metrics & LLM Learning
			r.Get("/learning/historical-metrics", advSvc.HandleGetHistoricalMetrics)
			r.Get("/learning/llm-data", advSvc.HandleGetLLMLearningData)
			r.Post("/learning/campaigns/{campaignId}/store", advSvc.HandleStoreCampaignLearning)

			// === ENTERPRISE SUPPRESSION MANAGEMENT ===
			suppSvc := NewSuppressionService(db, "") // Optizmo API key from config
			oneClickHandler = suppSvc.HandleOneClickUnsubscribe

			// Suppression Dashboard
			r.Get("/suppressions/dashboard", suppSvc.HandleSuppressionDashboard)

			// Global Suppression List (Industry Standard)
			r.Get("/suppressions/global", suppSvc.HandleGetGlobalSuppression)
			r.Post("/suppressions/global", suppSvc.HandleAddToGlobalSuppression)
			r.Post("/suppressions/global/bulk", suppSvc.HandleBulkAddToGlobalSuppression)
			r.Delete("/suppressions/global/{email}", suppSvc.HandleRemoveFromGlobalSuppression)
			r.Get("/suppressions/global/entries", suppSvc.HandleGetGlobalSuppressionEntries)
			r.Get("/suppressions/global/check/{email}", suppSvc.HandleCheckGlobalSuppression)

			// Webhook handlers for automatic suppression
			r.Post("/suppressions/webhooks/bounce", suppSvc.HandleProcessBounce)
			r.Post("/suppressions/webhooks/complaint", suppSvc.HandleProcessComplaint)

			// Core suppression
			r.Get("/v2/suppressions", suppSvc.HandleGetSuppressions)
			r.Post("/v2/suppressions", suppSvc.HandleAddSuppression)
			r.Post("/v2/suppressions/bulk", suppSvc.HandleBulkAddSuppressions)
			r.Delete("/v2/suppressions/{email}", suppSvc.HandleRemoveSuppression)
			r.Get("/v2/suppressions/check/{email}", suppSvc.HandleCheckSuppression)
			r.Get("/v2/suppressions/export", suppSvc.HandleExportSuppressions)
			r.Post("/v2/suppressions/import", suppSvc.HandleImportSuppressions)

			// Suppression lists (like Ongage)
			r.Get("/suppression-lists", suppSvc.HandleGetSuppressionLists)
			r.Post("/suppression-lists", suppSvc.HandleCreateSuppressionList)
			r.Get("/suppression-lists/{listId}", suppSvc.HandleGetSuppressionList)
			r.Put("/suppression-lists/{listId}", suppSvc.HandleUpdateSuppressionList)
			r.Delete("/suppression-lists/{listId}", suppSvc.HandleDeleteSuppressionList)

			// Suppression list entries
			r.Get("/suppression-lists/{listId}/entries", suppSvc.HandleGetSuppressionListEntries)
			r.Post("/suppression-lists/{listId}/entries", suppSvc.HandleAddSuppressionListEntry)
			r.Delete("/suppression-lists/{listId}/entries/{entryId}", suppSvc.HandleRemoveSuppressionListEntry)
			r.Post("/suppression-lists/{listId}/import", suppSvc.HandleImportSuppressionListEntries)

			// === BULK SUPPRESSION IMPORT (handles multi-GB files) ===
			// Works with or without Redis; falls back to in-memory progress tracking
			suppImportSvc := NewSuppressionImportAPI(db, s.redisClient)
			r.Post("/suppression-import/init", suppImportSvc.HandleInitUpload)
			r.Post("/suppression-import/{jobId}/chunk", suppImportSvc.HandleUploadChunk)
			r.Post("/suppression-import/{jobId}/process", suppImportSvc.HandleStartProcessing)
			r.Get("/suppression-import/{jobId}/progress", suppImportSvc.HandleGetProgress)
			// Direct upload (small files, single request)
			r.Post("/suppression-import/direct", suppImportSvc.HandleDirectUpload)

			// Domain suppressions
			r.Get("/domain-suppressions", suppSvc.HandleGetDomainSuppressions)
			r.Post("/domain-suppressions", suppSvc.HandleAddDomainSuppression)
			r.Delete("/domain-suppressions/{domain}", suppSvc.HandleRemoveDomainSuppression)

			// Soft bounce management
			r.Get("/soft-bounces", suppSvc.HandleGetSoftBounces)
			r.Post("/soft-bounces/promote", suppSvc.HandlePromoteSoftBounces)

			// Preference center
			r.Get("/preferences/{email}", suppSvc.HandleGetPreferences)
			r.Put("/preferences/{email}", suppSvc.HandleUpdatePreferences)
			r.Post("/preferences/unsubscribe", suppSvc.HandleUnsubscribeAll)

			// Site contract keys (site_contract.go): mint / list / revoke the
			// per-site X-Site-Key. Admin-only (inherits this group's auth).
			siteKeys := NewSiteKeyAdmin(db)
			r.Get("/site-keys", siteKeys.HandleList)
			r.Post("/site-keys", siteKeys.HandleMint)
			r.Post("/site-keys/{id}/revoke", siteKeys.HandleRevoke)

			// Optizmo Integration (Enhanced)
			r.Post("/optizmo/sync", suppSvc.HandleOptizmoSync)
			r.Get("/optizmo/status", suppSvc.HandleOptizmoStatus)
			r.Get("/optizmo/sync-log", suppSvc.HandleOptizmoSyncLog)
			r.Get("/optizmo/config", suppSvc.HandleGetOptizmoConfig)
			r.Put("/optizmo/config", suppSvc.HandleUpdateOptizmoConfig)
			r.Get("/optizmo/lists", suppSvc.HandleGetOptizmoLists)
			r.Post("/optizmo/lists/{listId}/sync", suppSvc.HandleOptizmoListSync)

			// Fast Suppression Matching (Bloom Filter based)
			r.Post("/suppressions/check-batch", suppSvc.HandleBatchSuppressionCheck)
			r.Get("/suppressions/matcher-stats", suppSvc.HandleMatcherStats)

			// Analytics
			r.Get("/v2/suppressions/analytics", suppSvc.HandleSuppressionAnalytics)
			r.Get("/v2/suppressions/audit", suppSvc.HandleSuppressionAudit)

			// === SENDING PROFILES (like Ongage Vendor Connections) ===
			profileSvc := NewSendingProfileService(db)
			profileSvc.RegisterRoutes(r)

			// === MODERN CAMPAIGN BUILDER ===
			campaignBuilder := NewCampaignBuilder(db, svc)
			if s.redisClient != nil {
				campaignBuilder.SetRedisClient(s.redisClient)
			}
			// Global suppression hub wired below after engine init
			campaignBuilder.RegisterRoutes(r)

			// === EVERFLOW CREATIVE INTEGRATION ===
			efAPIKey := os.Getenv("EVERFLOW_API_KEY")
			if efAPIKey == "" {
				efAPIKey = "Pn9S4t76TWezyTJ5iwtQbQ" // Default from config
			}
			RegisterEverflowCreativeRoutes(r, db, efAPIKey)

			// === OFFER CENTER (Network Intelligence, Creative Library, AI Suggestions) ===
			s.deltaSyncWorker = RegisterOfferCenterRoutes(r, db, s.handlers, s.suppressionS3, s.OfferSuppMgr)
			RegisterOfferCreativeAssetRoutes(r, db, s.s3Client, s.imageBucket, s.cdnDomain, s.awsRegion)

			// === AGENT CONFIGURATION WIZARD (AI-Driven Campaign Setup) ===
			RegisterAgentWizardRoutes(r, db, s.handlers)

			// === ISP AGENT MANAGER (Persistent Agent CRUD, Learning, Decisions) ===
			RegisterISPAgentRoutes(r, db)

			// === ISP AGENT LEARNING ENGINE (Hourly Web Research & LTM) ===
			ispLearner := NewISPAgentLearner(db)
			r.Get("/isp-agents/research/sessions", ispLearner.HandleGetResearchSessions)
			r.Get("/isp-agents/research/facts", ispLearner.HandleGetLTMFacts)
			r.Get("/isp-agents/research/sources", ispLearner.HandleGetSourceScores)
			r.Get("/isp-agents/research/status", ispLearner.HandleLearnerStatus)
			r.Post("/isp-agents/research/trigger", ispLearner.HandleTriggerLearn)
			ispLearner.Start() // Begin hourly learning scheduler

			// === AUTOMATED SUPPRESSION REFRESH ENGINE (Daily Provider Downloads) ===
			suppressionRefreshEngine := NewSuppressionRefreshEngine(db)
			suppressionRefreshAPI := NewSuppressionRefreshAPI(db, suppressionRefreshEngine)
			r.Route("/suppression-refresh", suppressionRefreshAPI.RegisterRoutes)
			suppressionRefreshEngine.Start() // Begin daily refresh scheduler

			// === CREATIVE AI OPTIMIZER (HTML→Text, Differentiation, Scoring) ===
			RegisterCreativeOptimizerRoutes(r, db)

			// === JARVIS — AI-Driven Autonomous Campaign Orchestrator ===
			RegisterJarvisRoutes(r, db, svc)

			// === LIVE CAMPAIGN MONITORING (for Mission Control) ===
			RegisterLiveCampaignRoutes(r, db)

			// === PERSONALIZATION ENGINE (Template Variables & Preview) ===
			personalizationSvc := NewPersonalizationService(db)
			r.Route("/personalization", personalizationSvc.RegisterRoutes)

			// === AI CONTENT SUGGESTIONS & ADVANCED AI CONTENT SERVICE ===
			aiSuggestionSvc := NewAISubjectSuggestionService(db, s.openAIConfig)
			aiContentHandlers := NewAIContentHandlers(db)
			r.Route("/ai", func(aiRouter chi.Router) {
				aiSuggestionSvc.RegisterRoutes(aiRouter)
				aiContentHandlers.RegisterRoutes(aiRouter)
				aiRouter.Post("/suggest-subject-preheader", HandleSuggestSubjectPreheader(db))
			})

			// === A/B SPLIT TESTING (Integrated with Campaigns) ===
			abTestingSvc := NewABTestingService(db, svc)
			abTestingSvc.RegisterRoutes(r)

			// === VISUAL JOURNEY BUILDER ===
			journeyBuilder := NewJourneyBuilder(db, svc)
			journeyBuilder.RegisterRoutes(r)

			// === JOURNEY CENTER (Analytics & Management Dashboard) ===
			journeyCenter := NewJourneyCenter(db, svc)
			journeyCenter.RegisterRoutes(r)

			// === ENTERPRISE SEGMENTATION ENGINE ===
			segmentationAPI := NewSegmentationAPI(db)
			segmentationAPI.RegisterRoutes(r)
			r.Get("/v2/segments/engagement-growth", segmentationAPI.HandleEngagementGrowth) // brand-grouped engagement growth board (read-only)

			// === SEGMENT CLEANUP & HYGIENE ===
			segmentCleanupAPI := NewSegmentCleanupAPI(db)
			segmentCleanupAPI.RegisterRoutes(r)

			// === SEGMENT-FAMILY OWNERSHIP REGISTRY (Coalition WS2, REQ-C15) ===
			// CRUD + freshness over mailing_segment_registry; consumed by the
			// SegmentCleanupWorker consent gate (REQ-C16) and the WS3 ops
			// console. Contract: tasks/eng-team/coalition/SCHEMA-CONTRACTS.md §1.
			segmentRegistrySvc := NewSegmentRegistryService(db)
			segmentRegistrySvc.RegisterRoutes(r)

			// === SEGMENTATION COMMAND (membership-build truth vs SLA) ===
			// One read-only aggregation (registry + build ledger + segments +
			// worker heartbeats/runs + bounded churn/refs) behind the
			// Segmentation Command screen: GET /api/mailing/segmentation/health.
			segmentationHealthSvc := NewSegmentationHealthService(db)
			segmentationHealthSvc.RegisterRoutes(r)

			// === SEGMENT GRID FRESHNESS + ON-DEMAND REFRESH ===
			// GET /segments/freshness (grid + ledger truth + worker liveness)
			// and POST /segments/refresh (queue rows drained by
			// worker.SegmentGridWorker). See segment_freshness_handlers.go.
			segmentFreshnessSvc := NewSegmentFreshnessService(db)
			segmentFreshnessSvc.RegisterRoutes(r)

			// === GROWTH (Reporting → Growth: the daily growth series) ===
			// Reads mailing_growth_daily (worker.GrowthRollupWorker) — one
			// row per Denver day for a (sending domain × ISP) slice, with
			// day-over-day deltas. GET /api/mailing/growth/daily|filters.
			growthSvc := NewGrowthService(db)
			growthSvc.RegisterRoutes(r)

			// === ACCOUNT (profile, company, subscription, users, provider keys) ===
			// GET /api/mailing/account/me and siblings. See account_handlers.go.
			accountSvc.RegisterRoutes(r)

			// === DRIP LANE ONBOARDING (operator ask 2026-08-21) ===
			// Turn an INGESTED lead file into a lane that actually mails:
			// GET /api/mailing/drip-lane/options|verify and POST /onboard.
			//
			// Obeys cold-data-drip-pipeline-only-LAW — it configures the drip
			// ORCHESTRATOR's tables (roster, welcome/follow-up creatives, budget
			// cells) and never creates a campaign, writes partner_clean_queue, or
			// touches a segment. The write path ships INERT behind
			// DRIP_LANE_ONBOARD_ENABLED and additionally refuses to bypass the
			// existing PROPERTY_LEDGER_ROSTER_WRITE_ENABLED gate. See
			// internal/api/drip_lane_onboarding.go for the seven gates.
			dripLaneOnboardSvc := NewDripLaneOnboardingService(db)
			dripLaneOnboardSvc.RegisterRoutes(r)

			// === BOARD GRID (operator ask 2026-08-21; stage 2026-08-23) ===
			// The send-day as a PROPERTY x SLOT grid: clone yesterday, edit only
			// the offer in each cell, and see the gates before deploying rather
			// than after. Reads are read-only; POST /board-grid/stage
			// (board_grid_stage.go) turns a gated proposal into campaigns by
			// deploying each cell through pmtaCampaignAPI.deployFromInput —
			// wired below once the campaign service exists.
			boardGridSvc := NewBoardGridService(db)
			boardGridSvc.RegisterRoutes(r)

			// === EO CLEANING SERVICE (operator ask 2026-07-26) ===
			// Ad-hoc EmailOversight cleaning jobs — upload / segment / list
			// sources; already-Verified emails skipped at enqueue (never pay
			// twice). Drained by worker.EOCleanJobWorker into
			// mailing_eo_validation. POST/GET /api/mailing/eo-clean/jobs,
			// GET /{id}, POST /{id}/pause|resume (eo_clean_handlers.go).
			eoCleanSvc := NewEOCleanService(db)
			eoCleanSvc.RegisterRoutes(r)

			// === DRIP SUPPLY CHAIN (REQ-118 WP9) ===
			// The projection + contract surface for the supply chain
			// (docs/DRIP_SUPPLY_CHAIN_DESIGN.md §3): GET /api/mailing/supply/
			// {health,ecosystem,lanes/{lane},domains,domains/{domain},
			// ledger/capacity,ledger/supply,plan,contracts/{kind}/{subject}},
			// POST /supply/contracts/{kind}/{subject}[/{version}/approve] and
			// POST /supply/manual-revenue. Reads are read-only and bounded at
			// 20s; the only writes are contract drafts, the approve→schedule
			// token issue, and audited manual revenue. Contract-projecting
			// endpoints fail closed with 503 when CONTRACT_TOKEN_KEY is unset
			// (§1.5). See internal/api/drip_supply_handlers.go.
			dripSupplySvc := NewDripSupplyService(db)
			dripSupplySvc.RegisterRoutes(r)

			// === JARVIS BRAIN (operator 2026-09-12) ===
			// Platform-hosted operational memory: claims / evidence /
			// capabilities / evals. Session path here (/api/mailing/brain/*);
			// the X-Admin-Key path for the console client is registered on
			// the root router below (/api/admin/brain/*). See
			// internal/api/brain_handlers.go and internal/brain.
			brainHTTPBase := os.Getenv("BRAIN_HTTP_BASE")
			if brainHTTPBase == "" {
				brainHTTPBase = "http://127.0.0.1:8080"
			}
			brainStore := brain.NewStore(db)
			brainSvc := NewBrainService(brainStore, brain.NewRunner(db, brainStore, analytics.RunSQL,
				brainHTTPBase, os.Getenv("ADMIN_API_KEY"), buildinfo.Current().GitSHA))
			brainSvc.RegisterRoutes(r)
			brainSvc.RegisterAdminRoutes(s.router)

			// campaign_performance — the brain's first MAINTAINED capability
			// (METRIC_CONTRACT §1/§2/§2.1/§12): lake delivery + PG engagement
			// (inclusive AND human) + disclosed denominators + maturity.
			// GET /api/mailing/campaign-performance (internal/api/campaign_performance.go).
			NewCampaignPerformanceService(db).RegisterRoutes(r)
			inboxScoreSvc.RegisterRoutes(r)

			// === WARMUP AGENT (operator 2026-10-27: "a dashboard I can review
			// within the software") === read-only window onto the AgentCore
			// warmup agent's S3 state. GET /api/mailing/warmup-agent/overview
			// (internal/api/warmup_agent_handlers.go).
			// + the lane agent mode flag (operator 2026-11-25), GET/PUT
			// /api/mailing/agents/modes[/{lane}] (internal/api/agent_modes.go).
			NewWarmupAgentService().WithModes(NewAgentModeService(db)).RegisterRoutes(r)
			// Agent policy revisions + decision record (review D5/D6, 2026-11-27): /api/mailing/agent-policy/*
			// (agent_policy.go) and /api/mailing/agent-decisions/* (agent_decisions.go).
			NewAgentPolicyService(db).RegisterRoutes(r)
			NewAgentDecisionService(db).RegisterRoutes(r)

			// === SEND-DAY AUDIENCE EXPORT + SUPPRESSION SCRUB (operator 2026-07-27) ===
			// The Optizmo compliance loop as software: GET
			// /api/mailing/send-day/{date}/audience-md5[/summary] streams the
			// day's planned audience (union of the "<tok> - " campaigns'
			// inclusion segments) as MD5s; POST .../scrub-suppressions lands
			// the returned opt-out MD5s in mailing_global_suppressions
			// (resolved back to subscriber emails — the send worker's global
			// check is email-keyed). Hub wired below in the engine block so
			// the in-memory cache reloads after import
			// (send_day_scrub_handlers.go).
			sendDayScrubSvc := NewSendDayScrubService(db)
			sendDayScrubSvc.RegisterRoutes(r)

			// === FRESH BROADCAST CONFIG (operator-editable stream knobs) ===
			// GET/PUT /api/mailing/stream-broadcast/config over
			// mailing_stream_broadcast_config — the single source of truth the
			// Python build pipeline also reads (cross-team table contract; see
			// stream_broadcast_config.go).
			streamBroadcastSvc := NewStreamBroadcastService(db)
			streamBroadcastSvc.RegisterRoutes(r)

			// === CONTENT DESK (2026-09-11) === editorial pipeline under full
			// human review: /api/mailing/content-desk/{sites, briefs, articles,
			// articles/{id}/{run,reviews,withdraw}, claims/{id}/versions,
			// ops-status}. Releases + ops-report are admin routes (above).
			contentDeskSvc.RegisterRoutes(r)

			// === FRESH BROADCAST RUNNER (operator 2026-07-27) ===
			// The fresh-data introduction loop as software: POST/GET
			// /api/mailing/fresh-broadcast/runs (+ runs/{id}, status,
			// auto-stage) over FreshBroadcastRunner — draw → dated uuid5
			// segments → queue claims → one DRAFT per stream×destination via
			// the same stage flow the Draft Board promotes. DRY by default;
			// drafts only, never deploys (fresh_broadcast_runner.go /
			// fresh_broadcast_handlers.go).
			freshBroadcastRunSvc := NewFreshBroadcastRunService(db)
			freshBroadcastRunSvc.RegisterRoutes(r)

			// === OPS CONSOLE JOB-RUN HISTORY (Coalition WS3, REQ-C19 slice) ===
			// Read-only history over mailing_worker_runs for the Operations
			// screen (invariant-suite + cohort-growth run records; SCHEMA-
			// CONTRACTS.md §6). Platform-global like /api/worker-health.
			opsConsoleSvc := NewOpsConsoleService(db)
			opsConsoleSvc.RegisterRoutes(r)

			// === IMPORT TEMPLATES & FIELD MAPPING ===
			importTemplateSvc := NewImportTemplateService(db)
			importTemplateSvc.RegisterRoutes(r)

			// === RSS FEED CAMPAIGNS ===
			rssCampaignSvc := mailing.NewRSSCampaignService(db, mailing.NewStore(db))
			rssHandler := NewRSSCampaignHandler(db, rssCampaignSvc, nil) // Poller set separately
			rssHandler.RegisterRoutes(r)

			// === CUSTOM TRACKING DOMAINS ===
			// Platform domain is where CNAME should point, default tracking URL is fallback
			platformDomain := "tracking.projectjarvis.io"
			defaultTrackingURL := "https://tracking.projectjarvis.io"
			RegisterTrackingDomainRoutes(r, db, platformDomain, defaultTrackingURL)

			// === AWS INFRASTRUCTURE (for custom domain provisioning) ===
			// Note: AWS infrastructure is optional - if AWS credentials aren't available, this will be nil
			awsInfraCfg := mailing.AWSInfraConfig{
				Region:       "us-east-1", // Default region
				HostedZoneID: "",          // Set from config if Route53 management is needed
			}
			awsInfraService, err := mailing.NewAWSInfrastructureService(context.Background(), db, awsInfraCfg)
			if err == nil && awsInfraService != nil {
				awsInfraHandlers := NewAWSInfrastructureHandlers(db, awsInfraService)
				awsInfraHandlers.RegisterRoutes(r)
			}

			// One-click unsubscribe (RFC 8058)
			r.Post("/unsubscribe/one-click", suppSvc.HandleOneClickUnsubscribe)
			r.Get("/unsubscribe/list-header", suppSvc.HandleListUnsubscribeHeader)

			// NOTE: /webhooks/unsub-inbound is registered on s.router (public, line ~170)
			// so AWS SNS POSTs aren't blocked by the apiRouter auth middleware.

			// === AI SEND TIME OPTIMIZATION ===
			aiSendTimeHandlers := NewAISendTimeHandlers(db)
			aiSendTimeHandlers.RegisterRoutes(r)

			// === ADVANCED THROTTLING (Per-Domain/Per-ISP Rate Limiting) ===
			if s.redisClient != nil {
				advancedThrottleAPI := NewAdvancedThrottleAPI(db, s.redisClient)
				advancedThrottleAPI.RegisterRoutes(r)
			}

			// === IMAGE CDN & HOSTING ===
			// Always register routes; handlers gracefully degrade without S3
			RegisterImageCDNRoutes(r, db, s.s3Client, s.imageBucket, s.cdnDomain, s.awsRegion)

			// === INBOX PLACEMENT & DELIVERABILITY ===
			RegisterInboxPlacementRoutes(r, db)

			// === EDATASOURCE INBOX MONITORING ===
			// API key: configured via env or hardcoded
			// dryRun=false: LIVE mode — real eDataSource API calls for Yahoo inbox monitoring
			edsKey := os.Getenv("EDATASOURCE_API_KEY")
			if edsKey == "" {
				edsKey = "399e2dcd399940b69681dd43674d40fd"
			}
			edsDryRun := os.Getenv("EDATASOURCE_DRY_RUN") == "true"
			RegisterEDataSourceRoutes(r, edsKey, edsDryRun)

			// === YAHOO DATA ACTIVATION AGENT ===
			RegisterYahooActivationRoutes(r)

			// === CAMPAIGN SIMULATION (dry-run mission control) ===
			RegisterCampaignSimulationRoutes(r)

			// === TEMPLATE FOLDERS & TEMPLATES WITH FOLDER SUPPORT ===
			templateFolderAPI := NewTemplateFolderAPI(db)
			templateFolderAPI.RegisterRoutes(r)

			// === CUSTOM FIELDS (for CSV import field mapping) ===
			customFieldsAPI := NewCustomFieldsAPI(db)
			customFieldsAPI.RegisterRoutes(r)

			// === PMTA / IP MANAGEMENT ===
			pmtaCollector := pmta.NewCollector(db, 60*time.Second)
			_ = pmtaCollector.LoadServersFromDB()
			pmtaCollector.Start()
			pmtaSvc := NewPMTAService(db, pmtaCollector)
			pmtaSvc.RegisterRoutes(r)

			// PMTA accounting summary builder — processes pmta_acct_raw into
			// pmta_acct_daily_summary. Throughput tunable via env.
			acctBatch := 10000
			if v := os.Getenv("ACCT_SUMMARY_BATCH_SIZE"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					acctBatch = n
				}
			}
			acctTick := 15 * time.Second
			if v := os.Getenv("ACCT_SUMMARY_TICK_SECONDS"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					acctTick = time.Duration(n) * time.Second
				}
			}
			acctSummary := pmta.NewAcctSummaryBuilderWithConfig(db, acctBatch, acctTick)
			acctSummary.Start()
			log.Printf("[AcctSummary] configured batch=%d tick=%s", acctBatch, acctTick)

			// IP warmup scheduler (checks every 15 minutes)
			warmupScheduler := pmta.NewWarmupScheduler(db, 15*time.Minute)
			warmupScheduler.SetMailingDB(db)
			warmupScheduler.Start()

			// Blacklist monitoring (checks every 24 hours)
			blMonitor := pmta.NewBlacklistMonitor(db, 24*time.Hour)
			blMonitor.Start()

			// === IPXO IP BROKER INTEGRATION ===
			ipxoCfg := ipxo.Config{
				ClientID:    os.Getenv("IPXO_CLIENT_ID"),
				SecretKey:   os.Getenv("IPXO_SECRET_KEY"),
				CompanyUUID: os.Getenv("IPXO_COMPANY_UUID"),
			}
			ipxoClient := ipxo.NewClient(ipxoCfg)
			ipxoService := ipxo.NewService(ipxoClient, db)
			ipxoAPI := NewIPXOService(ipxoClient, ipxoService)
			ipxoAPI.RegisterRoutes(r)
			if ipxoClient.IsConfigured() {
				ipxoService.SchedulePeriodicSync("00000000-0000-0000-0000-000000000001", 6*time.Hour)
			}

			// === VULTR BARE METAL INTEGRATION ===
			vultrClient := vultr.NewClient(os.Getenv("VULTR_API_KEY"))
			vultrAPI := NewVultrService(vultrClient)
			vultrAPI.RegisterRoutes(r)

			// === OVHCLOUD DEDICATED SERVER INTEGRATION ===
			ovhEndpoint := os.Getenv("OVH_ENDPOINT")
			if ovhEndpoint == "" {
				ovhEndpoint = "ovh-us"
			}
			ovhClient := ovh.NewClient(
				ovhEndpoint,
				os.Getenv("OVH_APP_KEY"),
				os.Getenv("OVH_APP_SECRET"),
				os.Getenv("OVH_CONSUMER_KEY"),
			)
			ovhAPI := NewOVHService(ovhClient)
			ovhAPI.RegisterRoutes(r)

			suppressionDir := os.Getenv("PMTA_SUPPRESSION_DIR")
			if suppressionDir == "" {
				suppressionDir = os.TempDir() + "/pmta-suppressions"
			}
			suppressionRepo := &engine.DBSuppressionRepo{DB: db}
			suppressionStore := engine.NewSuppressionStore(suppressionRepo, engineOrgID, suppressionDir)
			suppLoadCtx, suppLoadCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = suppressionStore.LoadFromDB(suppLoadCtx)
			suppLoadCancel()

			var engineMemory *engine.MemoryStore
			if s.s3Client != nil {
				engineBucket := os.Getenv("ENGINE_S3_BUCKET")
				if engineBucket == "" {
					engineBucket = "ignite-pmta-engine"
				}
				engineMemory = engine.NewMemoryStore(s.s3Client, engineBucket)
			}

			// ENGINE_DECISION_PERSIST_DISABLED decommissions the DB-side of the
			// convictions/decisions engine: it stops INSERTs into the two large
			// append-only logs (mailing_engine_convictions ~37 GB,
			// mailing_engine_decisions ~19 GB) that were the dominant RDS write-IO
			// source and were never read by the send path (only by display/analytics
			// surfaces). In-memory agents, S3 archival of convictions, the throttle
			// rate registry, and mailing_engine_throttle_agent_state are all
			// unaffected. Fully reversible: unset the env var and redeploy.
			enginePersistDisabled := strings.EqualFold(os.Getenv("ENGINE_DECISION_PERSIST_DISABLED"), "true")

			convictionStore := engine.NewConvictionStore(engineMemory)
			convictionStore.SetDB(db)
			if enginePersistDisabled {
				convictionStore.DisableDBPersist()
				log.Printf("[engine] DB persistence DISABLED for convictions/decisions (ENGINE_DECISION_PERSIST_DISABLED=true) — RDS write-IO relieved; S3 conviction/decision streams are separately gated by ENGINE_MEMORY_STREAMS_S3_ENABLED=true (engine/memory.go memoryStreamsS3Enabled, default off)")
			}
			// Restore convictions from S3 + DB in the background. This work
			// can take 10–20 minutes under DB load (60 ISP × agent-type
			// combinations × ~10–60s per query). Blocking SetMailingDB on
			// it means /api/mailing/* routes stay 404 for the entire window
			// — which makes every deploy a Sev-2 incident for daily ops.
			//
			// Convictions are an OPTIMIZATION: they short-circuit redundant
			// reputation/throttle decisions. Engine agents tolerate an
			// empty conviction ring on startup — they refill as decisions
			// happen. So async-loading is correct.
			//
			// 2026-05-30: bundled with the SES-relay routing fix as the
			// "make boot survivable" change after the SetMailingDB hang
			// during the sending_profile_id deploy.
			go func() {
				start := time.Now()
				log.Printf("[conviction] async LoadAll starting (S3 + DB restore for 10 ISPs × 6 agent types)")
				convictionStore.LoadAll(context.Background())
				log.Printf("[conviction] async LoadAll completed in %s", time.Since(start).Round(time.Second))
			}()

			agentFactory := engine.NewAgentFactory(db, engineOrgID, engineMemory, suppressionStore, convictionStore)
			_ = agentFactory.Initialize(context.Background())

			rateRegistry := engine.NewISPRateRegistry()
			configRates := make(map[engine.ISP]float64)
			for isp, cfg := range agentFactory.GetConfigs() {
				rateRegistry.SetRate(isp, float64(cfg.MaxMsgRate))
				configRates[isp] = float64(cfg.MaxMsgRate)
			}
			rateRegistry.SetDB(db)
			if s.shutdownCtx != nil {
				rateRegistry.SetShutdownContext(s.shutdownCtx)
			}
			restored := rateRegistry.RestoreFromDB(configRates)
			restoredIP := rateRegistry.RestoreIPRatesFromDB()
			agentFactory.SetRateRegistry(rateRegistry)
			if s.shutdownCtx != nil {
				agentFactory.SetShutdownContext(s.shutdownCtx)
			}
			throttleRestored := agentFactory.RestoreThrottleState()
			s.rateRegistry = rateRegistry
			s.ispConfigs = agentFactory.GetConfigs()
			s.convictionStore = convictionStore
			s.agentFactory = agentFactory
			log.Printf("[engine] ISPRateRegistry initialized with %d ISP rates (%d restored from DB, %d per-IP rates, %d throttle states restored)",
				len(agentFactory.GetConfigs()), restored, restoredIP, throttleRestored)

			pmtaHost := os.Getenv("PMTA_SSH_HOST")
			pmtaSSHPort := 22
			pmtaSSHUser := os.Getenv("PMTA_SSH_USER")
			if pmtaSSHUser == "" {
				pmtaSSHUser = "rocky"
			}
			pmtaSSHKey := os.Getenv("PMTA_SSH_KEY")
			if pmtaSSHKey == "" {
				if home, _ := os.UserHomeDir(); home != "" {
					pmtaSSHKey = home + "/.ssh/ovh_pmta"
				}
			}
			executor := engine.NewExecutor(pmtaHost, pmtaSSHPort, pmtaSSHUser, pmtaSSHKey)
			executor.SetDB(db)

			decisionStore := &engine.DBDecisionStore{DB: db, PersistDisabled: enginePersistDisabled}
			orchestrator := engine.NewOrchestrator(
				decisionStore, engineOrgID, agentFactory, signalProcessor,
				ingestor, executor, alerter, engineMemory, suppressionStore,
			)

			ruleStore := engine.NewRuleStore(db, engineOrgID)

			engineAPI := NewEngineService(db, orchestrator, suppressionStore, convictionStore, signalProcessor, ruleStore, engineOrgID)
			engineAPI.RegisterRoutes(r)

			r.Get("/engine/throttle-analytics", (&throttleAnalyticsHandler{
				registry:        s.rateRegistry,
				configs:         s.ispConfigs,
				db:              db,
				convictionStore: convictionStore,
				factory:         s.agentFactory,
				orgID:           engineOrgID,
			}).ServeHTTP)

			r.Get("/engine/audience-analytics", (&throttleAnalyticsHandler{
				registry:        s.rateRegistry,
				configs:         s.ispConfigs,
				db:              db,
				convictionStore: convictionStore,
				factory:         s.agentFactory,
				orgID:           engineOrgID,
			}).handleAudienceAnalytics)

			// === ENGINE-TO-UI BRIDGE (managed agent ↔ engine data) ===
			bridge := &ISPAgentEngineBridge{
				db:              db,
				rateRegistry:    s.rateRegistry,
				ispConfigs:      s.ispConfigs,
				convictionStore: convictionStore,
				agentFactory:    s.agentFactory,
				signalProcessor: signalProcessor,
			}
			r.Get("/isp-agents/managed/{id}/engine", bridge.HandleAgentEngine)
			r.Get("/isp-agents/engine/bridge-summary", bridge.HandleEngineSummary)

			// === DELIVERABILITY CONTROL (ISP config CRUD + hot-reload) ===
			delivH := &deliverabilityHandler{
				db:           db,
				rateRegistry: rateRegistry,
				agentFactory: agentFactory,
				ispConfigs:   s.ispConfigs,
			}
			r.Get("/deliverability/config", delivH.HandleGetConfig)
			r.Patch("/deliverability/config/{isp}", delivH.HandlePatchConfig)
			r.Post("/deliverability/config/{isp}/reset-throttle", delivH.HandleResetThrottle)
			r.Get("/deliverability/throughput", delivH.HandleGetThroughput)

			// === ISP HEALTH CENTER (v2.0) — read-only views over pmta_acct_raw ===
			r.Get("/deliverability/timeseries", delivH.HandleGetTimeSeries)
			r.Get("/deliverability/matrix", delivH.HandleGetMatrix)
			r.Get("/deliverability/deferrals", delivH.HandleGetDeferrals)
			r.Get("/deliverability/bounces", delivH.HandleGetBounces)
			r.Get("/deliverability/fbl", delivH.HandleGetFBL)
			r.Get("/deliverability/ip-activity", delivH.HandleGetIPActivity)

			// === DASHBOARD CONSOLE (v1.0) — read-only cards for the dashboard
			// rebuild. Each handler lives in dashboard_console_*.go, carries a
			// Version const + doc header, and follows METRIC_CONTRACT.md. ===
			r.Get("/dashboard/deferring-isps", s.HandleDashboardDeferringISPs)
			r.Get("/dashboard/trending-offers", s.HandleDashboardTrendingOffers)
			r.Get("/dashboard/click-funnels", s.HandleDashboardClickFunnels)
			r.Get("/dashboard/audience-growth", s.HandleDashboardAudienceGrowth)

			// Send-Day Schedule (day-clock) — read-only lane timeline for a
			// send day (schedule_day.go). Backs the portal "Schedule" tab.
			r.Get("/schedule/day", s.HandleScheduleDay)

			// === CAMPAIGN TAGS (audience unification Phase 1, W4b) ===
			// Read side of mailing_campaign_tags: per-tag family rollups over
			// the denormalized campaign counters, and one campaign's tags.
			// Report MUST register before the {campaignID} wildcard.
			r.Get("/campaign-tags/report", HandleCampaignTagsReport(db))
			r.Get("/campaign-tags/{campaignID}", HandleCampaignTagsForCampaign(db))

			// === OFFER ROLLUP + PICKER (audience unification Phase 3) ===
			// Live per-offer aggregation over campaigns by offer_id (replaces
			// the dead mailing_offer_deployments performance path) and the
			// lean offer catalog the Campaign Manager wizard's selector reads.
			r.Get("/offers/rollup", HandleOffersRollup(db))
			r.Get("/offers/list", HandleOffersList(db))

			// === PMTA CAMPAIGN WIZARD (ISP-native campaign creation) ===
			pmtaCampaignAPI := NewPMTACampaignService(db, orchestrator, convictionStore, signalProcessor, engineOrgID)
			if s.OfferSuppMgr != nil {
				pmtaCampaignAPI.SetOfferSuppressionManager(s.OfferSuppMgr)
			}
			pmtaCampaignAPI.RegisterRoutes(r)
			// Board-grid staging deploys through the SAME gated path
			// (board_grid_stage.go); without this the stage endpoint 503s.
			boardGridSvc.SetCampaignService(pmtaCampaignAPI)
			// Estate-wide drip overview + operator lane labels
			// (property_ledger_overview.go). Registered as static siblings of
			// the mounted /pmta-campaign subrouter — chi matches the static
			// path first and backtracks to the mount for everything else.
			pmtaCampaignAPI.RegisterPropertyLedgerOverviewRoutes(r)
			// Expose the campaign service so the data partner drip orchestrator
			// can invoke HandleDeployCampaign in-process at wave time.
			s.SetPMTACampaignService(pmtaCampaignAPI)
			// Start partner drip as soon as deploy hook exists — do not wait for
			// the rest of route registration (consciousness, pipeline, etc.).
			s.startPartnerDripOrchestrator(db, pmtaCampaignAPI)

			// === SEND-DAY PLANNER (canvas) — Phase 1 endpoints ===
			// Each endpoint backs one of the six pre-deploy gates from
			// .cursor/rules/send-day-process.mdc or the canvas's
			// per-cell creative drawer. Implementations live in
			// send_day_handlers.go + send_day_creative_resolve.go.
			r.Get("/send-day/volume-reconciliation", advSvc.HandleSendDayVolumeReconciliation)
			r.Get("/send-day/banned-creatives", advSvc.HandleSendDayBannedCreatives)
			r.Post("/send-day/preflight-batch", pmtaCampaignAPI.HandleSendDayPreflightBatch)
			r.Post("/send-day/creative-resolve", advSvc.HandleSendDayCreativeResolve)
			r.Get("/send-day/host-health", advSvc.HandleSendDayHostHealth)
			r.Post("/send-day/host-health/attest", advSvc.HandleSendDayHostHealthAttest)

			// === DOMAIN AGENT (per-domain scorecard → briefing → plan → deploy) ===
			// Scorecard rollups are maintained by domainagent.ScorecardWorker
			// (wired in cmd/server/main.go); plan approval deploys each compiled
			// payload in-process via pmtaCampaignAPI.DeployFromInput. Routes live
			// under /api/mailing/domain-agent/*; see domain_agent_handlers.go.
			domainAgentAPI := NewDomainAgentAPI(db, pmtaCampaignAPI)
			domainAgentAPI.RegisterRoutes(r)

			// === SEND BASELINES & SCORECARDS (volume governance per domain × ISP) ===
			// GET /api/mailing/send-baselines, /send-baselines/today, /send-scorecards.
			// Baselines read mailing_domain_agent_scorecard; see send_baselines.go.
			sendBaselinesAPI := NewSendBaselinesAPI(db)
			sendBaselinesAPI.RegisterRoutes(r)

			// Sending-engine live status (queue depth, wave manager, throughput,
			// deferral storms, worker heartbeats). Cached snapshot — safe to poll
			// every 10s. Authed: the payload carries campaign names + worker
			// errors (QA finding H2).
			r.Get("/outbox/engine-status", HandleOutboxEngineStatus(db, s.redisClient))
			r.Get("/outbox/isp-pipes", HandleOutboxISPPipes(db))

			// === AUDIENCE CADENCE v3 — messages-to-engage/convert KPIs per ISP +
			// the ISP doctrine registry (audience_cadence_kpis.go).
			cadenceKPISvc := NewAudienceCadenceKPIService(db)
			r.Get("/audience-cadence/kpis", cadenceKPISvc.HandleAudienceCadenceKPIs)
			r.Get("/audience-cadence/doctrines", cadenceKPISvc.HandleListISPDoctrines)
			r.Put("/audience-cadence/doctrines/{isp}", cadenceKPISvc.HandleUpsertISPDoctrine)

			// === DOMAIN CENTER: DNS / REPUTATION HEALTH (live SPF/DKIM/DMARC/NS/Spamhaus) ===
			r.Get("/domain-center/dns-health", NewDomainDNSHealthHandler(db).Handle)

			// === AUDIENCE ARCHITECTURE: Background workers ===
			workerCtx := context.Background()
			segMaterializer := NewSegmentMaterializer(db, "04:00")
			// Single-writer gate (2026-08-21 SEV-2: both ECS instances ran the
			// nightly cycle + boot hydrators in lockstep, doubling rebuild IO
			// during a brownout). Redis preferred; nil falls back to a PG
			// advisory lock inside the materializer.
			segMaterializer.SetRedisClient(s.redisClient)
			segMaterializer.Start(workerCtx)
			// Populate the canonical master-list segments (Master List,
			// Engaged Openers, Engaged Clickers) right away so the UI
			// shows non-zero counts on first boot after the phase21 seed
			// migrations run, instead of waiting up to 24h for the
			// nightly cycle. Runs in its own goroutine — large subscriber
			// tables can take minutes to scan and we don't want to block
			// HTTP server startup.
			go segMaterializer.MaterializeCanonicalSegments(workerCtx)
			// Hydrate any engagement_brand/engagement_global segment that
			// currently has zero rows in mailing_segment_members. Targets
			// the 10 stragglers from the May 29 direct-API build (5 Tier 1
			// reactivated Clickers + 4 globals + HWS 30D Openers) plus any
			// new engagement segment a future operator creates where the
			// inline POST goroutine times out before MaterializeSegment
			// completes. Idempotent — segments with members are skipped.
			go segMaterializer.MaterializeEngagementCatalog(workerCtx)
			pmtaCampaignAPI.StartAudienceWorker(workerCtx)
			// Pre-dispatch audience refresh (operator 2026-08-27: "rebuild an
			// hour before campaign dispatch"). See predispatch_refresh.go.
			pmtaCampaignAPI.StartPreDispatchRefresher(workerCtx, s.redisClient)

			// SDS Graduation Job (per-domain engagement engine, SA-1).
			// Nightly cleanup at 02:00 UTC: cold pass on
			// mailing_subscriber_domain_state + cross-engaged graduation
			// on mailing_subscribers. See
			// internal/worker/sds_graduation_job.go for the design notes
			// and the explicit omission of any cold-decay re-probe pass.
			sdsGraduationJob := worker.NewSDSGraduationJob(db)
			if err := sdsGraduationJob.Start(); err != nil {
				log.Printf("SDS Graduation Job failed to start: %v", err)
			} else {
				log.Println("SDS Graduation Job started (daily cold + cross-engaged passes at 02:00 UTC)")
			}

			// === BLOG CAMPAIGN INGEST (minimal JSON → full engaged campaign) ===
			r.Post("/blog-campaign", pmtaCampaignAPI.HandleBlogCampaign)

			// === CLICK-DRIP ADMIN CRUD (operator UI for Phase 4) ===
			// Reminder subjects + offer→journey map. Lives under the
			// authenticated /api/mailing prefix so the operator dashboard
			// can edit them; the click-postback handler reads the journey
			// map on every postback (no cache) so enabled=false here halts
			// new enrollments immediately. See click_drip_admin_handlers.go.
			RegisterClickDripAdminRoutes(r, db)

			// === CLICK FUNNELS (operator screen: lanes, per-node metrics,
			// per-touch copy, bulk sub1 upload). Reads the same tables the
			// admin CRUD above writes; the upload inlet queues into
			// mailing_journey_event_triggers so JourneyEventEnroller applies
			// the identical gating an organic click gets. See click_funnels.go.
			NewClickFunnelsService(db).RegisterRoutes(r)

			// === CAMPAIGN COPILOT — AI Campaign Management Chatbot ===
			campaignCopilot := NewCampaignCopilot(db, s.openAIConfig, pmtaCampaignAPI, segmentationAPI)
			r.Post("/copilot/chat", campaignCopilot.HandleChat)
			// Scheduler-bridge command status (mailing_scheduler_commands) —
			// backs the copilot UI's command-status strip.
			r.Get("/copilot/commands", campaignCopilot.HandleListCommands)

			// === DOMAIN AGENT CHAT — conversational scheduling copilot ===
			// Full-power chat over the Domain Agent lifecycle (scorecard →
			// briefing → plan → approve-to-deploy) + the Copilot toolset
			// (clone/deploy/stop). See domain_agent_chat.go.
			domainAgentChat := NewDomainAgentChat(db, s.openAIConfig, domainAgentAPI, campaignCopilot)
			domainAgentChat.RegisterRoutes(r)

			// === CPM PLANNER — deal pricing, pacing & capacity (cpm_planner_handlers.go) ===
			cpmPlanner := NewCpmPlannerHandlers(db)
			cpmPlanner.SetRedisClient(s.redisClient)
			r.Route("/cpm-planner", func(cp chi.Router) {
				cp.Get("/deals", cpmPlanner.HandleListDeals)
				cp.Post("/deals", cpmPlanner.HandleCreateDeal)
				cp.Put("/deals/{id}", cpmPlanner.HandleUpdateDeal)
				cp.Delete("/deals/{id}", cpmPlanner.HandleDeleteDeal)
				cp.Get("/deals/{id}/insights", cpmPlanner.HandleDealInsights)
				cp.Get("/deals/{id}/offer-performance", cpmPlanner.HandleDealOfferPerformance)
				// Manual conversions — operator-uploaded conversion ground truth
				// (Everflow CSV exports / quick-adds) blended into deal pacing.
				cp.Post("/deals/{id}/conversions", cpmPlanner.HandleAddDealConversions)
				cp.Get("/deals/{id}/conversions", cpmPlanner.HandleListDealConversions)
				cp.Delete("/deals/{id}/conversions/{convID}", cpmPlanner.HandleDeleteDealConversion)
				// Campaign→deal association (volume-to-goal planning, 2026-06-13).
				cp.Get("/deals/{id}/campaigns", cpmPlanner.HandleListDealCampaigns)
				cp.Post("/deals/{id}/campaigns", cpmPlanner.HandleAssociateDealCampaigns)
				cp.Delete("/deals/{id}/campaigns/{campaignID}", cpmPlanner.HandleRemoveDealCampaign)
				cp.Get("/deals/{id}/campaign-candidates", cpmPlanner.HandleDealCampaignCandidates)
				cp.Get("/capacity", cpmPlanner.HandleCapacity)
				cp.Get("/attribution-gap", cpmPlanner.HandleAttributionGap)
				cp.Get("/offers-lite", cpmPlanner.HandleOffersLite)
				// Monthly historics & planning (operator 2026-06-30): per calendar
				// month portfolio + per-deal TARGET vs LIVE actuals; set monthly targets.
				cp.Get("/months", cpmPlanner.HandleMonths)
				cp.Put("/deals/{id}/monthly/{month}", cpmPlanner.HandleUpsertMonthlyTarget)
				cp.Delete("/deals/{id}/monthly/{month}", cpmPlanner.HandleDeleteMonthlyTarget)
				// Current-month pacing (operator 2026-07-01): MTD vs target with a
				// trailing-3-day rate + month-end projection. On-demand only (QA C4).
				cp.Get("/pacing", cpmPlanner.HandleCurrentMonthPacing)
				// Non-CPM performance funnel (volume → clickers → conversions).
				// Lake-backed via the offer-alignment snapshot; see
				// cpm_non_cpm_performance.go for why it never calls Athena itself.
				cp.Get("/non-cpm", cpmPlanner.HandleNonCpmPerformance)
				cp.Put("/offer-groups/{identity}", cpmPlanner.HandleUpsertOfferGroup)
				// Revenue plan per offer group-month: budget, payout model, dated rates.
				cp.Put("/revenue-config", cpmPlanner.HandleUpsertRevenueConfig)
			})

			// === EMAIL MARKETING AGENT — Standalone AI strategist ===
			ensureAgentTables(db)
			marketingAgent := NewEmailMarketingAgent(db, s.openAIConfig, pmtaCampaignAPI, segmentationAPI)
			r.Route("/agent", func(ar chi.Router) {
				ar.Post("/chat", marketingAgent.HandleChat)
				ar.Get("/conversations", marketingAgent.HandleListConversations)
				ar.Get("/conversations/{id}", marketingAgent.HandleGetConversation)
				ar.Delete("/conversations/{id}", marketingAgent.HandleDeleteConversation)
				ar.Get("/memory", marketingAgent.HandleListMemory)
				ar.Delete("/memory/{id}", marketingAgent.HandleDeleteMemory)
				ar.Get("/strategies", marketingAgent.HandleListStrategies)
				ar.Post("/strategies", marketingAgent.HandleSaveStrategy)
				ar.Put("/strategies/{id}", marketingAgent.HandleUpdateStrategy)
				ar.Delete("/strategies/{id}", marketingAgent.HandleDeleteStrategy)
				ar.Get("/calendar/forecast", marketingAgent.HandleGetForecast)
				ar.Get("/calendar/recommendations", marketingAgent.HandleListRecommendations)
				ar.Post("/calendar/recommendations", marketingAgent.HandleCreateRecommendation)
				ar.Get("/calendar/recommendations/{id}", marketingAgent.HandleGetRecommendation)
				ar.Patch("/calendar/recommendations/{id}", marketingAgent.HandleUpdateRecommendation)
				ar.Post("/calendar/recommendations/{id}/approve", marketingAgent.HandleApproveRecommendation)
				ar.Post("/calendar/recommendations/{id}/unapprove", marketingAgent.HandleUnapproveRecommendation)
				ar.Post("/calendar/recommendations/{id}/reject", marketingAgent.HandleRejectRecommendation)
				ar.Delete("/calendar/recommendations/{id}", marketingAgent.HandleDeleteRecommendation)
				ar.Delete("/calendar/recommendations", marketingAgent.HandleBulkDeleteRecommendations)
				ar.Get("/calendar/compute-quotas", marketingAgent.HandleComputeQuotas)
				ar.Post("/calendar/generate", marketingAgent.HandleGenerateForecast)
				ar.Post("/calendar/clear-forecasts", marketingAgent.HandleClearForecasts)
				ar.Post("/calendar/cancel-tomorrow", marketingAgent.HandleCancelTomorrowCampaigns)
				ar.Post("/calendar/clone-day", marketingAgent.HandleCloneDay)
				ar.Post("/calendar/campaigns/{campaignId}/generate-variants", marketingAgent.HandleGenerateVariants)
				ar.Get("/calendar/day/{date}/variants", marketingAgent.HandleGetDayVariants)
			})

			// === PMTA SEND-TIME RECOMMENDATIONS ===
			sendTimeHandler := NewPMTASendTimeHandler(db)
			sendTimeHandler.RegisterRoutes(r)

			// === GLOBAL SUPPRESSION HUB — Single Source of Truth ===
			globalHub := engine.NewGlobalSuppressionHub(db, engineOrgID, suppressionDir)
			loadCtx, loadCancel := context.WithTimeout(context.Background(), 20*time.Second)
			if err := globalHub.LoadFromDB(loadCtx); err != nil {
				// REQ-003: never accept an empty historical suppression set
				// silently. Boot itself does NOT block (a hard block here
				// would take the whole API down during an RDS blip and the
				// hub's real-time feed keeps new suppressions flowing) —
				// instead a bounded background retry re-attempts the load,
				// and the periodic reconcile below is the standing safety
				// net + divergence alarm. Design decision recorded in the
				// REQ-003 build report.
				log.Printf("[global-suppression] ERROR: boot LoadFromDB failed: %v — retrying in background (bounded)", err)
				go func() {
					retryCtx, retryCancel := context.WithTimeout(context.Background(), 15*time.Minute)
					defer retryCancel()
					if rerr := globalHub.LoadFromDBWithRetry(retryCtx, 5, 30*time.Second, 2*time.Minute); rerr != nil {
						log.Printf("[global-suppression] ERROR: boot retry exhausted (%v) — periodic reconcile will keep re-attempting the load", rerr)
					}
				}()
			}
			loadCancel()
			globalHub.SetExecutor(executor, "/etc/pmta/suppressions")
			// One task rebuilds the file, and only when the table changed
			// (engine/global_suppression_filesync.go).
			globalHub.SetFileSyncRedis(s.redisClient)
			globalHub.StartFileSync(context.Background())
			// Periodic hub-vs-DB reconcile: detects (and repairs) an
			// in-memory set that diverged from mailing_global_suppressions,
			// independent of bulk-import completion. Divergence logs at
			// error level and degrades the dashboard via ReconcileStatus.
			globalHub.StartReconcile(context.Background(), 15*time.Minute)

			// FBL webhook — public (receives ARF reports from ISPs)
			fblHandler := NewFBLHandler(db, globalHub)
			s.router.Post("/fbl/report", fblHandler.HandleARFReport)

			// SES events webhook — public (receives SNS-wrapped SES event-publishing
			// notifications: Bounce/Complaint -> globalHub.Suppress; Open/Click/Send/
			// Delivery/Reject/DeliveryDelay -> log only). Registered on s.router (not
			// inside the apiRouter auth-protected Route block) so SNS HTTPS POSTs
			// aren't 401'd. Mirrors the pattern used for unsub-inbound and FBL.
			// The ROUTE is registered at construction (routes.go) so it never
			// 401s during the async wiring window; this only publishes the
			// live handler behind it.
			sesEventsHandler := NewSESEventsHandler(db, globalHub, engineOrgID)
			registerSESHandler(sesEventsHandler)

			// Bridge: every agent-level suppression also feeds the global hub
			suppressionStore.SetGlobalSuppressionCallback(func(ctx context.Context, email, reason, source, isp, dsnCode, dsnDiag, sourceIP, campaign string) {
				globalHub.Suppress(ctx, email, reason, source, isp, dsnCode, dsnDiag, sourceIP, campaign)
			})

			// Bridge: ingestor feeds ALL negative PMTA signals to global hub
			ingestor.SetGlobalSuppressionHub(globalHub)

			// Wire global hub to SuppressionService (consolidates all global suppression)
			suppSvc.SetGlobalSuppressionHub(globalHub)

			// Wire global hub to all send pipelines
			if s.mailingSvc != nil {
				s.mailingSvc.SetGlobalSuppressionHub(globalHub)
			}
			campaignBuilder.SetGlobalSuppressionHub(globalHub)
			pmtaCampaignAPI.SetGlobalSuppressionHub(globalHub)
			pmtaCampaignAPI.SetExecutor(executor)

			// Wire global hub to bulk import service for in-memory cache reload after global imports
			suppImportSvc.svc.SetGlobalSuppressionReloader(globalHub)

			// Wire global hub to the send-day scrub import (same reload-after-
			// bulk-import contract as SuppressionImportService above)
			sendDayScrubSvc.SetGlobalSuppressionHub(globalHub)

			// Export for main.go to wire to the send worker pool
			s.GlobalHub = globalHub
			// Make the wiring observable on /health (suppression_hub.wired).
			MarkSuppressionHubWired()

			// Preference page + fresh-link mail: publish the live handler now
			// that the hub exists (the public routes answer 503 until here).
			var prefsFreshSender freshLinkSender
			if s.mailingSvc != nil {
				prefsFreshSender = s.mailingSvc.sendPreferenceLinkEmail
			}
			preferencesHandler.Store(NewPreferencesHandler(db, globalHub, prefsFreshSender))
			// Site contract events need the same hub (unsubscribe → suppression).
			siteContractHandler.Store(NewSiteContractHandler(db, globalHub))

			// Global Suppression API
			globalSuppAPI := NewGlobalSuppressionAPI(globalHub, engineOrgID)
			globalSuppAPI.RegisterRoutes(r)

			// === CONSCIOUSNESS + CAMPAIGN EVENT TRACKING ===
			campaignTracker := engine.NewCampaignEventTracker(s.s3Client, func() string {
				b := os.Getenv("ENGINE_S3_BUCKET")
				if b == "" {
					return "ignite-pmta-engine"
				}
				return b
			}())
			consciousness := engine.NewConsciousness(
				convictionStore, signalProcessor, engineMemory,
				s.s3Client, func() string {
					b := os.Getenv("ENGINE_S3_BUCKET")
					if b == "" {
						return "ignite-pmta-engine"
					}
					return b
				}(),
			)

			// Wire campaign tracker to ingestor for delivery/bounce/complaint events
			ingestor.SetCampaignTracker(campaignTracker)

			// Wire inactive email detection to global suppression hub
			campaignTracker.SetInactiveCallback(func(email, campaignID string) {
				globalHub.Suppress(context.Background(), email, "inactive", "campaign_tracker", "", "", "", "", campaignID)
			})

			// Wire campaign tracker to mailing tracking handlers for opens/clicks/unsubscribes
			if s.mailingSvc != nil {
				s.mailingSvc.SetTrackingEventCallback(func(campaignID, eventType, recipient, isp string) {
					campaignTracker.RecordEvent(engine.CampaignEvent{
						CampaignID: campaignID,
						EventType:  eventType,
						Recipient:  recipient,
						ISP:        isp,
					})

					// Unsubscribes and hard bounces go to global suppression
					switch eventType {
					case "unsubscribe":
						globalHub.Suppress(context.Background(), recipient, "unsubscribe", "tracking_pixel", isp, "", "", "", campaignID)
					case "bounced":
						globalHub.Suppress(context.Background(), recipient, "hard_bounce", "sync_send", isp, "", "", "", campaignID)
					}
				})
			}

			// Wire campaign tracker to consciousness for campaign-aware thoughts
			consciousness.SetCampaignTracker(campaignTracker)

			consciousnessAPI := NewConsciousnessService(consciousness, campaignTracker, convictionStore, signalProcessor, engineOrgID)
			SetConsciousnessDB(db) // campaign-name enrichment + hourly assessment (handlers_consciousness.go)
			consciousnessAPI.RegisterRoutes(r)

			// Start the orchestrator (launches all 48 agents)
			orchestrator.Start(context.Background())

			// Start consciousness layer
			consciousness.Start(context.Background())

			// Injection Analytics registered above (public, no auth)

			// Data Pipeline dashboard endpoints — registered unconditionally;
			// handlers check for nil pipeline at request time. s.DataPipeline
			// is set in main.go after SetMailingDB returns.
			pipelineH := NewDataPipelineHandlers(db, nil)
			pipelineH.server = s
			r.Get("/pipeline/stats", pipelineH.HandleGetPipelineStats)
			r.Get("/pipeline/runs", pipelineH.HandleGetPipelineRuns)
			r.Get("/pipeline/health", pipelineH.HandleGetDomainHealth)
			r.Get("/pipeline/chart", pipelineH.HandleGetPipelineChart)
			r.Post("/pipeline/trigger", pipelineH.HandleTriggerPipeline)
			r.Post("/pipeline/validate-existing", pipelineH.HandleValidateExisting)
		})
	}

	// Route tree is now live. Until this point every /api/mailing/* request
	// hit chi's default 404; unmatched /api/* now answers 503 instead
	// (mailing_routes_readiness.go, incident 2026-08-06).
	MarkMailingRoutesReady()
}
