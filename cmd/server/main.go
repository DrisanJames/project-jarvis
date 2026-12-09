package main

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/ignite/sparkpost-monitor/internal/agent"
	"github.com/ignite/sparkpost-monitor/internal/analytics"
	"github.com/ignite/sparkpost-monitor/internal/api"
	"github.com/ignite/sparkpost-monitor/internal/auth"
	"github.com/ignite/sparkpost-monitor/internal/azure"
	"github.com/ignite/sparkpost-monitor/internal/brain"
	"github.com/ignite/sparkpost-monitor/internal/buildinfo"
	"github.com/ignite/sparkpost-monitor/internal/config"
	"github.com/ignite/sparkpost-monitor/internal/datainjections"
	"github.com/ignite/sparkpost-monitor/internal/datanorm"
	"github.com/ignite/sparkpost-monitor/internal/domainagent"
	"github.com/ignite/sparkpost-monitor/internal/emailoversight"
	"github.com/ignite/sparkpost-monitor/internal/engine"
	"github.com/ignite/sparkpost-monitor/internal/everflow"
	"github.com/ignite/sparkpost-monitor/internal/financial"
	"github.com/ignite/sparkpost-monitor/internal/intelligence"
	"github.com/ignite/sparkpost-monitor/internal/kanban"
	"github.com/ignite/sparkpost-monitor/internal/mailgun"
	"github.com/ignite/sparkpost-monitor/internal/mailing"
	"github.com/ignite/sparkpost-monitor/internal/notify"
	"github.com/ignite/sparkpost-monitor/internal/ongage"
	"github.com/ignite/sparkpost-monitor/internal/pkg/brand"
	"github.com/ignite/sparkpost-monitor/internal/pkg/brandident"
	"github.com/ignite/sparkpost-monitor/internal/pkg/contractmeta"
	"github.com/ignite/sparkpost-monitor/internal/pkg/distlock"
	"github.com/ignite/sparkpost-monitor/internal/pkg/isp"
	"github.com/ignite/sparkpost-monitor/internal/preferences"
	"github.com/ignite/sparkpost-monitor/internal/segmentation"
	"github.com/ignite/sparkpost-monitor/internal/ses"
	"github.com/ignite/sparkpost-monitor/internal/snowflake"
	"github.com/ignite/sparkpost-monitor/internal/sparkpost"
	"github.com/ignite/sparkpost-monitor/internal/storage"
	"github.com/ignite/sparkpost-monitor/internal/tracking"
	"github.com/ignite/sparkpost-monitor/internal/worker"
	"github.com/ignite/sparkpost-monitor/internal/worker/dripsupply"

	"github.com/google/uuid"
	_ "github.com/lib/pq" // PostgreSQL driver
	"github.com/redis/go-redis/v9"
)

// checkPortAvailable verifies that the target port is not already in use.
// This prevents confusion from stale/stub processes occupying the port.
func checkPortAvailable(host string, port int) error {
	addr := fmt.Sprintf("%s:%d", host, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("port %d is already in use (addr %s): %v\n"+
			"  Hint: Run 'lsof -i :%d' to find the blocking process,\n"+
			"  or use 'scripts/kill-port.sh %d' to kill it", port, addr, err, port, port)
	}
	ln.Close()
	return nil
}

func extractHost(dsn string) string {
	at := strings.Index(dsn, "@")
	if at < 0 {
		return "(unknown)"
	}
	rest := dsn[at+1:]
	slash := strings.Index(rest, "/")
	if slash >= 0 {
		rest = rest[:slash]
	}
	return rest
}

//go:embed embed/suppress_besmed_bounces.sql
var besmedSuppressionSQL string

func main() {
	// mailingRoutesReady closes once SetMailingDB (run in a goroutine — route
	// registration takes ~100s) has constructed the mailing services,
	// server.GlobalHub included. Reading GlobalHub before this closes is a
	// race the synchronous boot path LOSES on every boot — the 2026-08-21
	// unsubscribe-enforcement outage. Nil until the mailing-DB path runs; a
	// receive from nil blocks forever, which the late-wiring pass converts to
	// a loud 20-minute timeout instead of wiring nothing silently.
	var mailingRoutesReady chan struct{}
	log.Println("╔════════════════════════════════════════════════════════════╗")
	log.Println("║  Project Jarvis Production Server (cmd/server/main.go)            ║")
	log.Println("║  Real database-backed API with full ESP integrations      ║")
	log.Println("╚════════════════════════════════════════════════════════════╝")
	bi := buildinfo.Current()
	log.Printf("Build info: version=%s git_sha=%s image_digest=%s build_time=%s", bi.Version, bi.GitSHA, bi.ImageDigest, bi.BuildTime)

	// Provider keys saved in Account > API Keys go into the environment before
	// the real config load below, so config and constructors see them. Reading
	// the config here is only for the database URL and the encryption key. Any
	// failure logs and boot continues on deployment settings.
	if bootCfg, err := config.LoadFromEnv("config/config.yaml"); err != nil {
		log.Printf("[Account] couldn't read config, saved provider keys not applied: %v", err)
	} else if bootCfg.Mailing.Enabled && bootCfg.Mailing.DatabaseURL != "" {
		api.ApplySavedProviderKeysAtBoot(bootCfg.Mailing.DatabaseURL,
			auth.NewAuthManager(&bootCfg.Auth, "").DerivedKey(api.ProviderKeyPurpose))
	}

	// Load configuration
	cfg, err := config.LoadFromEnv("config/config.yaml")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}
	if os.Getenv("DATABASE_URL") != "" {
		log.Println("[config] DATABASE_URL env override active")
	}

	// Pre-flight check: verify the target port is available
	host := cfg.Server.GetHost()
	port := cfg.Server.Port
	if port == 0 {
		port = 8080
	}
	if err := checkPortAvailable(host, port); err != nil {
		log.Fatalf("Pre-flight check FAILED: %v", err)
	}
	log.Printf("Pre-flight check passed: port %d is available", port)

	// Initialize storage
	store, err := storage.New(cfg.Storage)
	if err != nil {
		log.Fatalf("Failed to initialize storage: %v", err)
	}

	// Initialize SparkPost client
	spClient := sparkpost.NewClient(cfg.SparkPost)

	// Initialize learning agent
	learningAgent := agent.New(cfg.Agent, store)

	// Initialize SparkPost metrics collector
	spCollector := sparkpost.NewCollector(spClient, store, learningAgent, cfg.Polling)

	ctx, cancel := context.WithCancel(context.Background())

	// sendPathStopped is closed by the shutdown goroutine once the send worker
	// pool has stopped (workers finished, write-behind batchers drained). main
	// waits on it (bounded) before draining the engagement batchers and
	// exiting; nil when the mailing platform is not wired.
	var sendPathStopped chan struct{}

	// Initialize authentication manager if enabled
	var authManager *auth.AuthManager
	if cfg.Auth.Enabled && cfg.Auth.GoogleClientID != "" {
		// Determine base URL for OAuth callbacks
		baseURL := fmt.Sprintf("http://%s:%d", cfg.Server.GetHost(), cfg.Server.Port)
		// On ECS, use the production URL
		if os.Getenv("ECS_CONTAINER_METADATA_URI") != "" {
			baseURL = "https://projectjarvis.io"
		}
		// Allow override via environment variable
		if envURL := os.Getenv("AUTH_BASE_URL"); envURL != "" {
			baseURL = envURL
		}

		authManager = auth.NewAuthManager(&cfg.Auth, baseURL)

		// Pre-flight: validate OAuth credentials against Google before accepting traffic.
		// This prevents silent misconfiguration from surfacing only at user login time.
		log.Println("Validating Google OAuth credentials...")
		if err := authManager.ValidateCredentials(context.Background()); err != nil {
			log.Fatalf("OAuth pre-flight FAILED: %v", err)
		}
		log.Println("Google OAuth credentials validated successfully")

		authManager.CleanupExpiredSessions()
		log.Printf("Google OAuth enabled for domain: %s (callback: %s/auth/callback)", cfg.Auth.AllowedDomain, baseURL)
	} else {
		log.Println("Authentication disabled")
	}

	// Initialize and start API server
	var server *api.Server
	if authManager != nil {
		server = api.NewServerWithAuth(cfg.Server, spClient, store, learningAgent, spCollector, authManager)
	} else {
		server = api.NewServer(cfg.Server, spClient, store, learningAgent, spCollector)
	}

	// Set the full config on server for handlers that need it (e.g., IP pool types)
	server.SetConfig(cfg)

	// Start HTTP server IMMEDIATELY so ALB health checks pass while the
	// heavy platform init (AWS credential fetch via IMDS, Redis, S3) runs.
	// Chi v5 does NOT compile/lock the route tree — routes added later are
	// visible to subsequent requests, so mailing routes can be registered
	// after the listener is already accepting connections.
	server.RegisterHealthRoutes()
	log.Println("Health check routes registered: /health, /health/live, /health/ready")

	go func() {
		addr := fmt.Sprintf("%s:%d", cfg.Server.GetHost(), cfg.Server.Port)
		log.Printf("Starting server on %s (health routes ready, platform init continues)", addr)
		if err := server.ListenAndServe(addr); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()
	time.Sleep(100 * time.Millisecond)

	var mailingDB *sql.DB
	var redisClient *redis.Client
	dbReachable := false

	// REQ-118: the measured 14-day EO yield (§2.6). ONE instance, shared by the
	// WP6 planner (which sizes the provisional award with it) and the WP7 supply
	// controller (which sizes the order that backs that award). Two instances
	// would be two caches of the same query and could size the two halves of the
	// same decision differently. Declared here because the WP5 mediator block
	// and the WP7 worker live in sibling blocks below.
	supplyYield := dripsupply.NewMeasuredYield()

	if cfg.Mailing.Enabled && cfg.Mailing.DatabaseURL != "" {
		log.Println("Initializing Mailing Platform with PostgreSQL...")

		dbURL := cfg.Mailing.DatabaseURL
		sep := "?"
		if strings.Contains(dbURL, "?") {
			sep = "&"
		}
		if !strings.Contains(dbURL, "connect_timeout") {
			dbURL += sep + "connect_timeout=5"
			sep = "&"
		}
		dbURL += sep + "options=-c%20statement_timeout%3D30000%20-c%20idle_in_transaction_session_timeout%3D30000"
		log.Printf("DB URL host portion: ...@%s/...", extractHost(dbURL))
		var err error
		mailingDB, err = sql.Open("postgres", dbURL)
		if err != nil {
			log.Printf("Warning: Failed to connect to mailing database: %v", err)
			mailingDB = nil
		}
	}

	if mailingDB != nil {
		server.SetOpenAIConfig(cfg.OpenAI)

		{
			imgBucket := os.Getenv("JARVIS_S3_BUCKET")
			if imgBucket == "" && cfg.Storage.S3Bucket != "" {
				imgBucket = cfg.Storage.S3Bucket
			}
			if imgBucket != "" {
				imgRegion := os.Getenv("JARVIS_S3_REGION")
				if imgRegion == "" {
					imgRegion = cfg.Storage.AWSRegion
				}
				if imgRegion == "" {
					imgRegion = "us-west-2"
				}
				awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(imgRegion))
				if err != nil {
					log.Printf("WARNING: Failed to load AWS config for Image CDN: %v", err)
				} else {
					imgS3Client := s3.NewFromConfig(awsCfg)
					imgCDNDomain := os.Getenv("IMAGE_CDN_DOMAIN")
					server.SetImageCDNConfig(imgS3Client, imgBucket, imgCDNDomain, imgRegion)
					log.Printf("Image CDN initialized: bucket=%s, region=%s, cdn=%s", imgBucket, imgRegion, imgCDNDomain)
				}
			}
		}

		{
			suppRegion := "us-west-2"
			suppCfg, suppErr := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(suppRegion))
			if suppErr != nil {
				log.Printf("WARNING: Failed to load AWS config for suppression S3: %v", suppErr)
			} else {
				suppS3Client := s3.NewFromConfig(suppCfg)
				server.SetSuppressionS3Client(api.NewSuppressionS3Client(suppS3Client))
				log.Printf("Suppression S3 initialized: bucket=jarvis-offer-suppressions, region=%s", suppRegion)
			}
		}

		// Partner-Ingest S3 client. Uses PARTNER_INGEST_S3_BUCKET / REGION env
		// vars (defaults: jarvis-partner-ingest / us-west-2). Drives the data
		// partner ingestion pipeline (POST /api/partner-ingest/v1/records).
		{
			partnerRegion := os.Getenv("PARTNER_INGEST_S3_REGION")
			if partnerRegion == "" {
				partnerRegion = "us-west-2"
			}
			partnerCfg, partnerErr := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(partnerRegion))
			if partnerErr != nil {
				log.Printf("WARNING: Failed to load AWS config for partner-ingest S3: %v", partnerErr)
			} else {
				partnerS3Client := s3.NewFromConfig(partnerCfg)
				partnerIngestClient := api.NewPartnerIngestS3Client(partnerS3Client)
				server.SetPartnerIngestS3Client(partnerIngestClient)
				log.Printf("Partner-Ingest S3 initialized: bucket=%s, region=%s", partnerIngestClient.Bucket(), partnerIngestClient.Region())
			}
		}

		redisURL := os.Getenv("REDIS_URL")
		if redisURL == "" {
			redisURL = os.Getenv("REDIS_ADDR")
		}
		if redisURL != "" {
			opts, err := redis.ParseURL(redisURL)
			if err != nil {
				redisClient = redis.NewClient(&redis.Options{Addr: redisURL})
			} else {
				redisClient = redis.NewClient(opts)
			}
			pingCtx, pingCancel := context.WithTimeout(ctx, 3*time.Second)
			if err := redisClient.Ping(pingCtx).Err(); err != nil {
				log.Printf("Warning: Redis connection failed (%s): %v — falling back to PG advisory locks", redisURL, err)
				redisClient.Close()
				redisClient = nil
			} else {
				server.SetRedisClient(redisClient)
				if authManager != nil {
					authManager.SetRedisClient(redisClient)
				}
				log.Printf("Redis connected: %s (distributed locking + persistent sessions enabled)", redisURL)
			}
			pingCancel()
		} else {
			log.Println("Redis not configured (REDIS_URL not set) — using PG advisory locks for distributed locking")
		}

		// DB_MAX_OPEN_CONNS (default 40, clamped 10..150): 2026-11-10 the send workers
		// sat in database/sql.(*DB).conn waiting for one of 40 connections while RDS ran
		// 110 of 5,000 connections at 45-60% CPU — the app pool, not the DB, capped sends.
		mailingDB.SetMaxOpenConns(mailingDBMaxOpenConns())
		log.Printf("mailing DB pool: max_open=%d (DB_MAX_OPEN_CONNS)", mailingDBMaxOpenConns())
		mailingDB.SetMaxIdleConns(25)
		mailingDB.SetConnMaxLifetime(5 * time.Minute)
		mailingDB.SetConnMaxIdleTime(2 * time.Minute)

		server.SetShutdownContext(ctx)
		// Wire partner drip factory before SetMailingDB — route registration can
		// take >10 minutes; the orchestrator starts from SetMailingDB as soon as
		// PMTACampaignService exists (see startPartnerDripOrchestrator).
		if server.GetPartnerIngestS3Client() != nil {
			server.SetPartnerDripStarter(func(db *sql.DB, pmta *api.PMTACampaignService) interface{ Stop() } {
				pausedBrandFn := func(ctx context.Context, brand string) bool {
					brandDomain, ok := worker.BrandSendingDomain(brand)
					if !ok || brandDomain == "" {
						return true
					}
					var n int
					_ = db.QueryRowContext(ctx,
						`SELECT COUNT(*) FROM mailing_sending_profiles
						 WHERE sending_domain = $1 AND status = 'active' AND vendor_type = 'pmta'`,
						brandDomain).Scan(&n)
					return n == 0
				}
				followupDisabled := os.Getenv("PARTNER_DRIP_FOLLOWUP_DISABLED") == "1"
				followupMax := 5000
				if followupDisabled {
					followupMax = 0
				}
				throttleDeferralDisabled := false
				throttleThreshold := 50.0
				if v := strings.TrimSpace(os.Getenv("PARTNER_DRIP_THROTTLE_THRESHOLD")); v != "" {
					if f, err := strconv.ParseFloat(v, 64); err == nil {
						throttleThreshold = f
						if f <= 0 {
							throttleDeferralDisabled = true
						}
					}
				}
				creativesDir := strings.TrimSpace(os.Getenv("PARTNER_DRIP_CREATIVES_DIR"))
				if creativesDir == "" {
					creativesDir = "docs/emails"
				}
				yahooNewsletterOnly := os.Getenv("PARTNER_DRIP_YAHOO_NEWSLETTER_ONLY") == "1"
				// REQ-118 WP5: the capacity Mediator. DRIP_SUPPLY_CHAIN_MODE
				// defaults to off, in which case Grant returns before touching
				// the database and every cap decision stays on the pre-REQ-118
				// chain. An UNRECOGNISED mode is refused (not coerced): a typo
				// that silently resolved to `on` would enforce contracts
				// estate-wide on a deploy nobody reviewed for that.
				supplyMode, modeErr := dripsupply.ParseMode(os.Getenv("DRIP_SUPPLY_CHAIN_MODE"))
				if modeErr != nil {
					log.Printf("[DripSupply] %v — falling back to off", modeErr)
					supplyMode = dripsupply.ModeOff
				}
				supplyCanary, canaryErr := dripsupply.ParseCanary(os.Getenv("DRIP_SUPPLY_CANARY"))
				if canaryErr != nil {
					log.Printf("[DripSupply] %v — no cell is enforced", canaryErr)
					supplyCanary = nil
				}
				// The contract integrity key (§1.5), resolved ONCE here rather
				// than re-read from the environment by every subsystem. A
				// missing key is not fatal at boot: the mediator fails every
				// lane closed with reason no_contract_key while the mode
				// enforces, and is inert while it is off.
				supplyKey, supplyKeyErr := contractmeta.KeyFromEnv()
				if supplyKeyErr != nil && supplyMode != dripsupply.ModeOff {
					log.Printf("[DripSupply] %s: %v — every drip lane will fail closed", contractmeta.KeyEnvVar, supplyKeyErr)
				}
				// REQ-118 D3: the FULL governor stack. Until now this line
				// was `dripsupply.ThrottleGovernor{DB: db}` alone, so
				// GmailHoldGovernor and SESQuotaGovernor — both implemented and
				// unit-tested in dripsupply/bucket.go — were registered nowhere
				// and the reservation path had no SES daily-quota ceiling at
				// all. Roster + kill switch live in
				// internal/worker/dripsupply_governors.go
				// (DRIP_SUPPLY_GOVERNORS_OFF); HealthBandGovernor is
				// deliberately absent (it is not a GovernorReader — RefillDomain
				// applies the band from the contract it already holds).
				supplyGovernors := worker.DripSupplyGovernors(db, "", sesAccountQuotaReader(ctx, cfg.SES))
				log.Printf("[DripSupply] governors wired: %s", strings.Join(worker.DripSupplyGovernorNames(supplyGovernors), ", "))
				// WP6's daily planner, built once with its dependencies. The
				// stub dripsupply.RunDailyPlanner injects none of these, so the
				// plan would otherwise rank on operator tier alone and size
				// every provisional award at the SEED yield.
				supplyPlanner := dripsupply.NewPlanner(
					dripsupply.WithContractTokenKey(supplyKey),
					dripsupply.WithRankSource(dripsupply.EconomicsRankSource{}),
					dripsupply.WithYieldSource(supplyYield),
					dripsupply.WithPlannerGovernors(supplyGovernors),
				)
				plannerDisabled := os.Getenv("DRIP_PLANNER_DISABLED") == "1"
				supplyMediator := dripsupply.NewMediator(db,
					// WithPlanReader is what makes the plan BIND: without it
					// the plan_share term is unbounded and drip_daily_plan is
					// a report nothing enforces.
					dripsupply.NewService(db,
						dripsupply.WithGovernors(supplyGovernors),
						dripsupply.WithPlanReader(dripsupply.PlanStore{}),
					),
					dripsupply.MediatorConfig{
						Mode:             supplyMode,
						Canary:           supplyCanary,
						ContractKey:      supplyKey,
						Planner:          supplyPlanner,
						PlannerDisabled:  plannerDisabled,
						OutcomesDisabled: os.Getenv("DRIP_TICK_OUTCOMES_DISABLED") == "1",
						ReapEnabled:      os.Getenv("DRIP_SUPPLY_REAP_ENABLED") == "1",
						AlertsDisabled:   os.Getenv("DRIP_SUPPLY_ALERTS_DISABLED") == "1",
						Notifier:         notify.SlackChannelFromEnv("SLACK_DRIP_SUPPLY_CHANNEL", "#jarvis"),
					})
				orch := worker.NewPartnerDripOrchestrator(db, worker.PartnerDripOrchestratorConfig{
					OrganizationID:              "00000000-0000-0000-0000-000000000001",
					DeployFn:                    worker.WrapPMTACampaignDeploy(pmta.HandleDeployCampaign),
					PausedBrandPredicate:        pausedBrandFn,
					MaxFollowupClaimPerVertical: followupMax,
					FollowupDisabled:            followupDisabled,
					ThrottledISPRateThreshold:   throttleThreshold,
					ThrottleDeferralDisabled:    throttleDeferralDisabled,
					CreativesDir:                creativesDir,
					YahooNewsletterOnlyDrip:     yahooNewsletterOnly,
				})
				orch.SetCapacityMediator(supplyMediator) // REQ-118 WP5 — BEFORE Start()
				log.Printf("[DripSupply] capacity mediator attached: mode=%s canary_cells=%d outcomes_disabled=%v reap_enabled=%v key=%v",
					supplyMediator.Mode(), len(supplyCanary), os.Getenv("DRIP_TICK_OUTCOMES_DISABLED") == "1",
					os.Getenv("DRIP_SUPPLY_REAP_ENABLED") == "1", supplyKeyErr == nil)
				// The 00:05 MT scheduled plan (§2.5). Mediator.TickStart is the
				// safety net for the day this worker cannot serve (first boot, a
				// deploy at 09:00, an instance killed mid-pass); this is the
				// scheduled owner. Inert on MODE=off or DRIP_PLANNER_DISABLED=1.
				supplyPlannerWorker := dripsupply.NewPlannerWorker(db, redisClient,
					dripsupply.PlannerWorkerConfig{Mediator: supplyMediator})
				go supplyPlannerWorker.Start(ctx)
				log.Printf("[DripPlanner] daily planner worker started (00:05 MT; disabled=%v mode=%s)",
					supplyPlannerWorker.Disabled(), supplyMode)
				orch.Start()
				log.Printf("[PartnerDripOrchestrator] started (followup_disabled=%v followup_max=%d throttle_deferral_disabled=%v throttle_threshold=%.0f creatives_dir=%s yahoo_newsletter_only=%v supply_mode=%s supply_canary=%d)",
					followupDisabled, followupMax, throttleDeferralDisabled, throttleThreshold, creativesDir, yahooNewsletterOnly, supplyMode, len(supplyCanary))
				return orch
			})
		}
		// Route registration is heavy (many handlers + synchronous service
		// init). Do not block send-worker startup on it — workers only need
		// the *sql.DB handle, which is already open above.
		//
		// mailingRoutesReady closes when SetMailingDB returns. Anything that
		// needs objects CONSTRUCTED INSIDE route registration (server.GlobalHub
		// above all) must wait on this channel — reading those fields from the
		// synchronous boot path is a race the boot LOSES on every boot, because
		// registration takes ~100s. That race is how the suppression hub ran
		// unwired: unsubscribes skipped the enforced set for the life of every
		// process until 2026-08-21.
		mailingRoutesReady = make(chan struct{})
		go func() {
			server.SetMailingDB(mailingDB)
			log.Println("Mailing Platform routes registered")
			close(mailingRoutesReady)
		}()
	}

	// Read replica pool for analytical workloads (SegmentRefreshWorker).
	// Falls back to primary when READ_REPLICA_URL is not configured.
	var readDB *sql.DB
	replicaConfigured := strings.TrimSpace(cfg.Mailing.ReadReplicaURL) != ""
	if replicaConfigured {
		rURL := cfg.Mailing.ReadReplicaURL
		sep := "?"
		if strings.Contains(rURL, "?") {
			sep = "&"
		}
		if !strings.Contains(rURL, "connect_timeout") {
			rURL += sep + "connect_timeout=5"
			sep = "&"
		}
		rURL += sep + "options=-c%20statement_timeout%3D120000"
		var err error
		readDB, err = sql.Open("postgres", rURL)
		if err != nil {
			log.Printf("READ_REPLICA_URL set but unreachable — falling back to primary (open failed: %v)", err)
			readDB = nil
		} else {
			readDB.SetMaxOpenConns(15)
			readDB.SetMaxIdleConns(8)
			readDB.SetConnMaxLifetime(5 * time.Minute)
			readDB.SetConnMaxIdleTime(2 * time.Minute)
			pingCtx, pingCancel := context.WithTimeout(ctx, 5*time.Second)
			pingErr := readDB.PingContext(pingCtx)
			pingCancel()
			if pingErr != nil {
				log.Printf("READ_REPLICA_URL set but unreachable — falling back to primary (ping failed: %v)", pingErr)
				readDB.Close()
				readDB = nil
			} else {
				log.Println("Read replica pool initialized — replica healthy")
			}
		}
	}
	if readDB == nil {
		readDB = mailingDB
		if mailingDB != nil {
			if replicaConfigured {
				log.Println("READ_REPLICA_URL set but unreachable — falling back to primary")
			} else {
				log.Println("READ_REPLICA_URL not set — SegmentRefreshWorker using primary")
			}
		}
	}

	// Kafka event-backbone handle (SA-6). Stays nil/dark until wireEventBus runs
	// below; its Stop() is registered on the shutdown path. A nil handle Stops
	// safely, so the dark default (KAFKA_BROKERS unset) needs no special casing.
	var eventBus *eventBusHandle

	// ── Run migrations and start workers (server is already serving) ──
	if mailingDB != nil {
		pingCtx, pingCancel := context.WithTimeout(ctx, 3*time.Second)
		if err := mailingDB.PingContext(pingCtx); err != nil {
			pingCancel()
			log.Printf("Warning: Mailing database ping failed: %v — workers skipped", err)
		} else {
			pingCancel()
			dbReachable = true
			log.Println("Mailing Platform database connected successfully")
			// Migrations can include multi-minute CREATE INDEX CONCURRENTLY on
			// million-row tables. Run them in the background so worker startup
			// (send path, wave dispatcher) is not blocked during deploys.
			// Send-path-critical schema lands SYNCHRONOUSLY, before any
			// worker goroutine exists — the claim SQL references it
			// unconditionally, so the binary must never outrun it
			// (2026-06-10 AAR action item 4).
			ensureSendPathSchema(mailingDB)
			// Monthly event partitions land in the SAME synchronous slot and
			// for the same reason: mailing_tracking_events has no DEFAULT
			// partition, so a month with no partition makes every open/click/
			// bounce insert error out. Boot-time ensure + the daily ticker
			// below; see PartitionManager for the 2026-07-31 near-miss.
			{
				pctx, pcancel := context.WithTimeout(context.Background(), 60*time.Second)
				if created, err := worker.EnsurePartitions(pctx, mailingDB); err != nil {
					log.Printf("[Boot] CRITICAL: event partition ensure failed (created %d): %v — tracking inserts WILL fail once the current partition's range ends", created, err)
				} else if created > 0 {
					log.Printf("[Boot] event partitions provisioned: %d created", created)
				}
				pcancel()
			}
			go func() {
				runAdminMigrations()
				// Drift guard: compare the LIVE verdict-function bodies against
				// the committed source BEFORE runStartupMigrations CREATE OR
				// REPLACEs them, so a boot never silently reverts a hot-patch.
				checkVerdictFunctionDrift(mailingDB)
				runStartupMigrations(mailingDB)
				// Arm the brand×ISP ban registry (REQ-083) only AFTER the
				// migration that creates + seeds mailing_isp_bans: the
				// registry fails CLOSED on a read error, so arming it before
				// the table exists would refuse every deploy for the length
				// of the migration slice. Until this call the registry is
				// inert and deploys behave exactly as before.
				api.SetISPBanDB(mailingDB)
				seedProcessDefaultOrgID(mailingDB)
				// Long-running CONCURRENTLY builds live outside the
				// 5s-per-statement migration runner: they wait for a
				// calm-IO window and never block writes.
				ensureConcurrentIndexes(mailingDB)
				// Materialize click_verdict for historical clicked rows in
				// calm-IO-gated windows (never the 5s slice). Idempotent,
				// resumable, kill: DISABLE_CLICK_VERDICT_BACKFILL=1.
				backfillClickVerdict(ctx, mailingDB)
			}()
		}

		// Load offer suppression Bloom filters from S3 at startup.
		if server.OfferSuppMgr != nil {
			go func() {
				loadCtx, loadCancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer loadCancel()
				if err := server.OfferSuppMgr.LoadActiveOffers(loadCtx); err != nil {
					log.Printf("WARNING: Bloom filter startup load failed: %v — falling back to DB queries", err)
				}
			}()
		}

		if dbReachable {

			// Load the DB-backed owned-domains registry (union with the
			// hardcoded brand.OwnedDomains; failure keeps the compiled-in
			// list — no behavior change) and keep it refreshed so a newly
			// onboarded sending domain needs no Go redeploy (audit G6).
			if err := brand.RefreshFromDB(ctx, mailingDB); err != nil {
				log.Printf("Owned-domains registry load failed (using compiled-in list): %v", err)
			} else {
				log.Printf("Owned-domains registry loaded (%d domains, 5m refresh)", len(brand.Domains()))
			}
			brand.StartRefresher(ctx, mailingDB, 5*time.Minute)

			// Everflow conversions export pull on a 6h cadence — conversions
			// that miss the live postback (blank-sub1, dropped webhooks)
			// otherwise never land in mailing_everflow_conversions and lane
			// governors optimize on conversions=0 (Empire flooring F5).
			// Idempotent upserts; kill: EVERFLOW_CONVERSIONS_SYNC_DISABLED=1.
			api.StartEverflowConversionsSyncScheduler(mailingDB)

			// Start Backpressure Monitor
			backpressure := worker.NewBackpressureMonitor(mailingDB, 100000)
			go backpressure.Start(ctx)
			worker.SetPackageBackpressure(backpressure)
			log.Println("Backpressure Monitor started (threshold: 100,000, check every 30s)")

			// Start Campaign Scheduler Worker (polls for scheduled campaigns and enqueues them)
			campaignScheduler := worker.NewCampaignScheduler(mailingDB)
			campaignScheduler.SetBackpressure(backpressure)
			if redisClient != nil {
				campaignScheduler.SetRedisClient(redisClient)
			}
			if err := campaignScheduler.Start(); err != nil {
				log.Printf("Warning: Failed to start Campaign Scheduler: %v", err)
			} else {
				log.Println("Campaign Scheduler Worker started (polls every 30s for scheduled campaigns)")
			}

			// Start PMTA ISP wave scheduler / consumer.
			pmtaWaveQueueURL := os.Getenv("SQS_PMTA_WAVE_QUEUE_URL")
			var pmtaWaveSQSClient *sqs.Client
			// Hoisted outside the if-block so the cross-brand cap
			// wiring downstream can reach it via SetCapChecker.
			var pmtaWaveConsumer *worker.PMTAWaveConsumer
			if pmtaWaveQueueURL != "" {
				awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
				if err != nil {
					log.Printf("Warning: AWS config for PMTA wave SQS failed: %v", err)
				} else {
					pmtaWaveSQSClient = sqs.NewFromConfig(awsCfg)
					pmtaWaveConsumer = worker.NewPMTAWaveConsumer(pmtaWaveSQSClient, pmtaWaveQueueURL, mailingDB)
					pmtaWaveConsumer.Start(ctx)
					log.Printf("PMTA wave consumer started (queue=%s)", pmtaWaveQueueURL)
				}
			}
			pmtaWaveScheduler := worker.NewPMTAWaveScheduler(mailingDB, pmtaWaveSQSClient, pmtaWaveQueueURL)
			if redisClient != nil {
				pmtaWaveScheduler.SetRedisClient(redisClient)
			}
			// Yahoo-family daily ceiling on the board enqueue (family_governor.go).
			// FAMILY_GOVERNOR_MODE read ONCE here: ""/off → dead (no queries),
			// shadow → log + ledger only, on → trims waves. HOLD-CRITICAL.
			familyGovernor := worker.NewFamilyGovernor(mailingDB)
			pmtaWaveScheduler.SetFamilyGovernor(familyGovernor)
			api.SetSendGovernor(familyGovernor) // deploy-time clamp (planPMTAAudience)
			if pmtaWaveConsumer != nil {
				pmtaWaveConsumer.SetFamilyGovernor(familyGovernor)
			}
			log.Printf("SendGovernor mode=%s lanes=%v (env %s, fallback %s; lanes %s)", familyGovernor.Mode(), familyGovernor.Lanes(), worker.SendGovernorModeEnv, worker.FamilyGovernorModeEnv, worker.SendGovernorLanesEnv)
			if err := pmtaWaveScheduler.Start(); err != nil {
				log.Printf("Warning: Failed to start PMTA wave scheduler: %v", err)
			} else if pmtaWaveQueueURL != "" {
				log.Printf("PMTA wave scheduler started (queue=%s)", pmtaWaveQueueURL)
			} else {
				log.Println("PMTA wave scheduler started (direct DB enqueue fallback)")
			}

			// Start Send Worker Pool (processes the queue and sends emails)
			sendWorkerPool := worker.NewSendWorkerPool(mailingDB, 25)
			// Subscriber preferences hub (internal/preferences): loaded now and
			// reloaded every 2 min so the sibling task's page writes converge.
			// PREFERENCES_MODE=shadow (default) only counts would-skips on
			// /health.preferences; enforce makes the gates skip.
			prefsHub := preferences.NewHub(mailingDB, "00000000-0000-0000-0000-000000000001")
			prefsHub.Start(ctx, 2*time.Minute)
			preferences.SetCurrent(prefsHub)
			sendWorkerPool.SetPreferencesGate(prefsHub)
			profileSender := worker.NewProfileBasedSender(mailingDB)
			sendWorkerPool.SetESPSenders(profileSender, profileSender, profileSender, profileSender)
			sendWorkerPool.SetPMTASender(profileSender)

			trackURL := os.Getenv("TRACKING_URL")
			if trackURL == "" {
				trackURL = "http://localhost:8080"
			}
			trackSecret := os.Getenv("TRACKING_SECRET")
			if trackSecret == "" {
				trackSecret = "ignite-tracking-secret-dev"
			}
			sendWorkerPool.SetTrackingConfig(trackURL, trackSecret, "00000000-0000-0000-0000-000000000001")

			// Wave-2 tracking-layer offer minting (opt-in). When
			// SMARTLINK_HASH_EMIT=true, the send worker rewrites cratoolpro money
			// links that have a seeded hash into /o/<sub>/<hash>/<campaign>
			// tracking URLs instead of the /track/click wrap. Flag off/unset ->
			// disabled emitter (no goroutine, Lookup always misses) -> zero
			// behavior change. Same mailingDB as the pool.
			hashEmitOn := os.Getenv("SMARTLINK_HASH_EMIT") == "true"
			worker.SetOfferHashEmitter(worker.NewSmartLinkEmitter(mailingDB, 60*time.Second, hashEmitOn))
			if hashEmitOn {
				log.Println("SmartLink hash emission: ON (cratoolpro money links with a seeded hash -> /o/ tracking URLs)")
			} else {
				log.Println("SmartLink hash emission: OFF (offer links use the /track/click wrap as today)")
			}

			// Start SQS tracking event consumer
			var trackingConsumer *tracking.Consumer
			if sqsQueueURL := os.Getenv("SQS_TRACKING_QUEUE_URL"); sqsQueueURL != "" {
				awsCfg, err := awsconfig.LoadDefaultConfig(context.Background())
				if err != nil {
					log.Printf("Warning: AWS config for SQS consumer failed: %v", err)
				} else {
					sqsClient := sqs.NewFromConfig(awsCfg)
					trackingConsumer = tracking.NewConsumer(sqsClient, sqsQueueURL, mailingDB)
					// Per-event open/click counters go through the SES engagement
					// batcher instead of 3-4 autocommit statements per event
					// (kill switch TRACKING_ENGAGEMENT_BATCH_DISABLED=true).
					trackingConsumer.SetEngagementSink(api.TrackingEngagementSink{})
					// Wire the suppression hub's BRAND-SCOPED path BEFORE Start so
					// SQS-path unsubscribes reach mailing_domain_suppressions —
					// the email-level set the send path enforces per brand
					// (REQ-001; legacy mailing_suppressions is not read by the
					// PMTA send path). Brands are separate senders: unsubs are
					// scoped to the originating brand, never written globally.
					// The hub does not exist yet — SetMailingDB is still
					// running in its goroutine. Wiring happens in the late
					// pass below, gated on mailingRoutesReady. Asserting
					// server.GlobalHub here was the 2026-08-21 defect: nil on
					// every boot, so every SQS unsubscribe skipped the
					// enforced set for the life of the process.
					// Start is DEFERRED to the late-wiring pass below: every
					// unsubscribe consumed before SetBrandSuppressor lands is
					// deleted from SQS with the brand-scoped suppression
					// silently skipped (observed 8×/24h on 2026-08-25, all
					// clustered in the ~1–3 min post-boot window). SQS holds
					// the backlog while SetMailingDB finishes; nothing is lost.
					log.Printf("SQS tracking consumer constructed — start deferred until suppression hub wiring (late pass)")
				}
			}

			// LATE SUPPRESSION WIRING — the fix for the 2026-08-21 unsubscribe
			// outage. server.GlobalHub is constructed inside SetMailingDB,
			// which runs in a goroutine and takes ~100s; the synchronous
			// assertions that used to live here therefore saw nil on EVERY
			// boot. The consumer logged it; the two pool wirings were skipped
			// SILENTLY — so the send path ran with no brand-suppression check
			// and no hard-bounce suppression writer, process-lifetime long.
			// All three setters are now mutex-guarded and safe post-Start.
			// The channel close gives the happens-before edge on GlobalHub.
			go func() {
				select {
				case <-mailingRoutesReady:
				case <-time.After(20 * time.Minute):
					log.Printf("ERROR: suppression late-wiring TIMED OUT waiting for mailing route registration — unsubscribes and hard-bounce suppression remain UNENFORCED until next boot")
					if trackingConsumer != nil {
						// Opens/clicks must not stall for the process lifetime;
						// start unwired (the nil-suppressor guard in
						// processUnsubscribe now returns the message to SQS
						// instead of deleting it unenforced).
						trackingConsumer.Start(ctx)
						log.Printf("SQS Tracking Consumer started UNWIRED after late-wiring timeout (queue set at construction)")
					}
					return
				}
				if trackingConsumer != nil {
					if suppressor, ok := server.GlobalHub.(tracking.BrandSuppressor); ok {
						trackingConsumer.SetBrandSuppressor(suppressor)
						log.Printf("Brand-scoped suppression hub wired to SQS tracking consumer (late pass, post route registration)")
					} else {
						log.Printf("ERROR: suppression hub STILL not wired to SQS tracking consumer after route registration — SQS unsubscribes NOT enforced")
					}
					// Wired (or loudly not) — only now begin consuming, so no
					// unsubscribe can race the hub attachment.
					trackingConsumer.Start(ctx)
					log.Printf("SQS Tracking Consumer started (post-wiring)")
				}
				if hub, ok := server.GlobalHub.(worker.GlobalSuppressionChecker); ok {
					sendWorkerPool.SetGlobalSuppressionHub(hub)
					log.Printf("Global suppression hub wired to send worker pool (late pass)")
				} else {
					log.Printf("ERROR: global suppression hub NOT wired to send worker pool — brand suppression check OFF on send path")
				}
				if suppressor, ok := server.GlobalHub.(worker.GlobalSuppressionSuppressor); ok {
					sendWorkerPool.SetGlobalSuppressionWriter(suppressor)
					log.Printf("Global suppression writer wired to send worker pool (late pass)")
				} else {
					log.Printf("ERROR: global suppression writer NOT wired to send worker pool — hard bounces will not suppress")
				}
			}()

			if rr := server.GetRateRegistry(); rr != nil {
				sendWorkerPool.SetRateRegistry(rr)
				perIPEnabled := os.Getenv("ENABLE_PER_IP_RATE_LIMITING") == "true"
				sendWorkerPool.SetPerIPRateLimiting(perIPEnabled)
				disableRateLimiting := os.Getenv("DISABLE_ISP_RATE_LIMITING") == "true"
				sendWorkerPool.SetRateLimitingDisabled(disableRateLimiting)
				profileSender.SetIPChangeCallback(func(_ string, ispGroups map[string][]worker.VMTAInfo) {
					for poolSuffix, entries := range ispGroups {
						isp := engine.ISP(poolSuffix)
						ips := make([]engine.IPEntry, len(entries))
						for i, e := range entries {
							ips[i] = engine.IPEntry{
								Hostname:         e.Hostname,
								Status:           e.Status,
								WarmupDailyLimit: e.WarmupDailyLimit,
							}
						}
						rr.SetIPList(isp, ips)
					}
				})
				log.Printf("ISP rate registry wired to send worker pool (per-IP rate limiting: %v, rate limiting disabled: %v)", perIPEnabled, disableRateLimiting)
			}

			// Wire offer suppression Bloom checker to send worker
			if server.OfferSuppMgr != nil {
				sendWorkerPool.SetOfferSuppressionChecker(server.OfferSuppMgr)
				log.Println("Offer suppression Bloom filter wired to send worker pool")
			}

			// Cross-brand daily cap enforcer (P5a). Redis fast path +
			// Postgres fallback. Default cap=2; org settings override.
			// Disable entirely with DISABLE_CROSS_BRAND_CAP=true.
			//
			// The same CapChecker is also wired into the PMTA wave
			// scheduler (cap-aware reserve pool, Slice 4) so the
			// dispatcher can Peek the cap and substitute reserves
			// before the worker layer ever sees over-cap subscribers.
			if os.Getenv("DISABLE_CROSS_BRAND_CAP") != "true" {
				capChecker := mailing.NewCapChecker(mailingDB, redisClient, 2)
				sendWorkerPool.SetCapChecker(capChecker)
				pmtaWaveScheduler.SetCapChecker(capChecker)
				if pmtaWaveConsumer != nil {
					pmtaWaveConsumer.SetCapChecker(capChecker)
				}
				if redisClient != nil {
					log.Println("Cross-brand daily cap wired to send worker pool + PMTA wave dispatcher (Redis fast path + PG fallback)")
				} else {
					log.Println("Cross-brand daily cap wired to send worker pool + PMTA wave dispatcher (PG-only, not race-safe under high concurrency)")
				}
			} else {
				log.Println("Cross-brand daily cap DISABLED via DISABLE_CROSS_BRAND_CAP env var")
			}

			// Durable injection outbox state machine. Controlled by
			// mailing.outbox_mode in config.yaml (or OUTBOX_MODE env var).
			// "legacy" preserves historic pending->sending->sent flow;
			// "durable" activates queued->submitting->accepted with atomic
			// state guards and the X-Ignite-Idempotency-Key header. This
			// is the one-line rollback: flip the flag, restart, done.
			outboxMode := strings.ToLower(strings.TrimSpace(cfg.Mailing.OutboxMode))
			if outboxMode == "" {
				outboxMode = "legacy"
			}
			sendWorkerPool.SetOutboxMode(outboxMode)
			log.Printf("Send worker pool outbox mode: %s", outboxMode)

			sendWorkerPool.Start()

			// SA-7: pure observability — register the wave-processor
			// status endpoint AFTER the send worker pool exists so the
			// handler can read its in-memory throughput. Mounted on
			// the root router (bypasses /api auth) following the same
			// pattern as /api/outbox/summary so operators can curl it
			// during live incidents without auth dance.
			server.RegisterWaveProcessorStatusRoute(sendWorkerPool)
			log.Println("[wave_processor_status] GET /api/wave-processor/status registered")

			// Start Queue Recovery Worker (reclaims stuck items from crashed workers)
			queueRecovery := worker.NewQueueRecoveryWorker(mailingDB)
			go queueRecovery.Start(ctx)
			log.Println("Queue Recovery Worker started (scans every 2m for stuck items, max 5 retries)")

			// Durable-outbox reconciler. Only meaningful when OutboxMode=durable
			// because nothing ever writes 'submitting' in legacy mode. Starting
			// it unconditionally is cheap (single indexed SELECT, no writes if
			// no submitting rows exist) and leaves a safety net in place if
			// durable mode is flipped on without a restart.
			outboxReconciler := worker.NewOutboxReconciler(mailingDB)
			go outboxReconciler.Start(ctx)
			log.Println("Outbox Reconciler started (60s interval, 10m grace, commits crash-window sends + requeues stranded rows)")

			// Outbox summary refresher. Keeps /api/outbox/summary on a warm
			// in-memory cache so dashboard polls never block on the aggregate
			// scans that previously took ~15s against a 1M+ row queue table.
			api.StartOutboxSummaryRefresher(ctx, mailingDB, redisClient)
			log.Println("Outbox Summary Refresher started (30s cache, decouples dashboard from DB load)")

			// ── Kafka event backbone (SA-6) — DARK BY DEFAULT ──────────────
			// wireEventBus is a no-op unless KAFKA_BROKERS is set (and even
			// then each producer flow + consumer is independently flag-gated,
			// defaults OFF; the suppression projector runs in SHADOW mode and
			// does NOT mutate the live hub). It NEVER touches the send queue,
			// send worker, or schedulers. When KAFKA_BROKERS is unset (today's
			// prod) it logs one "disabled" line and returns a dark handle, and
			// the package-level Publish* taps stay nil — byte-identical
			// behavior. Wired here, after the DB + redis client exist.
			eventBus = wireEventBus(ctx, mailingDB, redisClient)

			// Operational-alert transport. Twilio SMS was retired 2026-06-07
			// (dead credentials → http 401); each operational pager now posts
			// to its OWN Slack channel via the shared SLACK_BOT_TOKEN. The
			// channel is overridable per-pager via env, defaulting to the
			// dedicated channels created 2026-06-07.
			outboxNotifier := notify.SlackChannelFromEnv("SLACK_OUTBOX_CHANNEL", "#outbox-self-check")
			storageNotifier := notify.SlackChannelFromEnv("SLACK_STORAGE_GUARD_CHANNEL", "#storage-guard")

			// Outbox self-check. Evaluates durable-outbox invariants every
			// 5 minutes and routes breaches to #outbox-self-check.
			outboxSelfCheck := worker.NewOutboxSelfCheck(mailingDB)
			if _, noop := outboxNotifier.(notify.NoopNotifier); !noop {
				outboxSelfCheck.SetAlerter(worker.NewSlackAlerterTiered(outboxNotifier, notify.ScopeSend, notify.TierAlert), []string{"slack"})
				log.Printf("Outbox Self-Check Slack alerts ENABLED (transport=%s)", outboxNotifier.Name())
			} else {
				log.Println("Outbox Self-Check Slack alerts DISABLED (no Slack transport configured)")
			}
			go outboxSelfCheck.Start(ctx)
			log.Println("Outbox Self-Check started (5m interval, 30m re-alert suppression)")

			// Queue planner-statistics guard (2026-11-18 stall root cause:
			// partial-index reltuples=0 after an autoanalyze on a drained queue).
			// Reads the self-check's queued depth; ANALYZE under a distlock.
			// QUEUE_STATS_GUARD=off|observe.
			queueStatsGuard := worker.NewQueueStatsGuard(mailingDB,
				distlock.NewLock(redisClient, mailingDB, worker.QueueStatsGuardLockKey, 10*time.Minute))
			if _, noop := outboxNotifier.(notify.NoopNotifier); !noop {
				queueStatsGuard.SetAlerter(worker.NewSlackAlerterTiered(outboxNotifier, notify.ScopeSend, notify.TierAlert), []string{"slack"})
			}
			go queueStatsGuard.Start(ctx)
			log.Printf("Queue stats guard started (mode=%s)", queueStatsGuard.Mode())

			// Storage guard — state-aware replication slot / WAL / queue / acct monitoring.
			storageGuard := worker.NewStorageGuard(mailingDB, replicaConfigured)
			if _, noop := storageNotifier.(notify.NoopNotifier); !noop {
				storageGuard.SetAlerter(worker.NewSlackAlerterTiered(storageNotifier, notify.ScopeDB, notify.TierAlert), []string{"slack"})
				log.Printf("Storage Guard Slack alerts ENABLED (transport=%s)", storageNotifier.Name())
			}
			go storageGuard.Start(ctx)
			server.SetStorageGuard(storageGuard)
			log.Println("Storage Guard started (5m interval, state-aware slot/WAL/queue/acct checks)")

			// Start Data Cleanup Worker (removes old queue items, tracking events, agent decisions)
			dataCleanup := worker.NewDataCleanupWorker(mailingDB)
			go dataCleanup.Start(ctx)
			log.Println("Data Cleanup Worker started (runs every 1h, batch deletes old data)")

			// Domain Agent scorecard worker — rebuilds the per-domain × ISP
			// daily scorecard (mailing_domain_agent_scorecard) for the trailing
			// 3 days, for every org with active sending profiles. Backs the
			// /api/mailing/domain-agent endpoints.
			domainAgentScorecard := domainagent.NewScorecardWorker(mailingDB, redisClient)
			domainAgentScorecard.Start(ctx)
			log.Println("Domain Agent Scorecard Worker started (first run in 60s, then every 6h, 3-day rollup window)")

			// Drip Observatory rollup (Vector B plan rev 4.2 §6, P1/P2) —
			// recomputes partner_drip_send_cohort_daily/_event_daily for the
			// lanes in DRIP_OBSERVATORY_LANES ('' = inert, 'all', or a UUID
			// list) under the run/scope/cursor/staged-swap protocol. Kill
			// switch: DRIP_OBSERVATORY_ROLLUP_DISABLED=1.
			dripObservatory := worker.NewDripObservatoryRollup(mailingDB)
			go dripObservatory.Start(ctx)
			log.Println("Drip Observatory rollup started (first run 120s, then every 6h)")

			// REQ-118 WP8 economics (docs/DRIP_SUPPLY_CHAIN_DESIGN.md §4) —
			// recomputes drip_lane_economics(day, lane, isp) nightly at 00:20
			// MT for yesterday plus the 7 prior days. The backfill is load
			// bearing, not defensive: `maturity` flips from 'incomplete' to
			// 'mature' when a cohort turns 7 days old, and late Everflow
			// postbacks land inside that same window, so a day is not final
			// on the night it is first written. RankInputs (the WP6 planner's
			// ranking input) reads only mature cohorts.
			// Kill switch: DRIP_ECONOMICS_DISABLED=1.
			dripEconomics := dripsupply.NewEconomicsWorker(mailingDB, redisClient)
			go dripEconomics.Start(ctx)
			log.Println("Drip economics worker started (nightly 00:20 MT: yesterday + 7 prior days)")

			// REQ-118 WP7 supply controller (docs/DRIP_SUPPLY_CHAIN_DESIGN.md
			// §2.6) — hourly, it makes the planner's PROVISIONAL awards real by
			// promoting held stock with a live verdict, resurrecting mailed
			// non-engagers, and only then buying EO verdicts for the remainder.
			//
			// It shares DRIP_SUPPLY_CHAIN_MODE with the WP5 mediator, so the
			// same dial rolls the whole subsystem back: `off` (the default)
			// makes RunOnce return before it reads anything, and the pre-REQ-118
			// Python supply jobs keep the queue exactly as they do today.
			// DRIP_SUPPLY_CONTROLLER_DISABLED=1 stops this worker alone.
			//
			// The ThrottleGovernor is passed deliberately: without a
			// GovernorReader the §5.5 gate is inert and the controller would buy
			// verdicts for a lane×ISP that is governed to zero.
			//
			// supplyYield is the measured 14-day EO yield. WP6's planner block
			// must be given THIS instance (dripsupply.WithYieldSource) so the
			// provisional award and the order that backs it size against the
			// same number.
			// supplyYield is constructed once at the top of main() and shared
			// with the WP6 planner (REQ-118 WP5 wiring) — see the comment there.
			// Parsed locally: the WP5 copies live inside the
			// SetPartnerDripStarter closure above and are not in scope here. An
			// unrecognised value falls back to `off` (never coerced to `on`).
			ctlMode, ctlModeErr := dripsupply.ParseMode(os.Getenv("DRIP_SUPPLY_CHAIN_MODE"))
			if ctlModeErr != nil {
				log.Printf("[DripSupply] %v — supply controller falling back to off", ctlModeErr)
				ctlMode = dripsupply.ModeOff
			}
			ctlCanary, ctlCanaryErr := dripsupply.ParseCanary(os.Getenv("DRIP_SUPPLY_CANARY"))
			if ctlCanaryErr != nil {
				log.Printf("[DripSupply] %v — supply controller enforces no cell", ctlCanaryErr)
				ctlCanary = nil
			}
			// REQ-118 D3 (QA 2026-09-04): the SECOND governor registration site.
			// The mediator's roster is built in the SetPartnerDripStarter closure
			// above and is not in scope here, so this one was left as
			// ThrottleGovernor alone — meaning the §5.5 gate that stops us BUYING
			// data for a lane governed to zero could not see a gmail hold or an
			// exhausted SES quota. Same roster as the mediator, same kill switch.
			ctlGovernors := worker.DripSupplyGovernors(mailingDB, "", sesAccountQuotaReader(ctx, cfg.SES))
			log.Printf("[DripSupply] supply-controller governors wired: %s", strings.Join(worker.DripSupplyGovernorNames(ctlGovernors), ", "))
			supplyWorker := dripsupply.NewSupplyWorker(mailingDB, redisClient, dripsupply.SupplyControllerConfig{
				Mode:           ctlMode,
				Canary:         ctlCanary,
				Yield:          supplyYield,
				Governors:      ctlGovernors,
				AlertsDisabled: os.Getenv("DRIP_SUPPLY_ALERTS_DISABLED") == "1",
				Notifier:       notify.SlackChannelFromEnv("SLACK_DRIP_SUPPLY_CHANNEL", "#jarvis"),
			})
			go supplyWorker.Start(ctx)
			log.Printf("Drip supply controller started (hourly; mode=%s disabled=%v)", supplyWorker.Mode(), supplyWorker.Disabled())

			// Start Engine Signals Archiver. Keeps mailing_engine_signals
			// at a 14-day hot window; everything older lands in
			// s3://$ENGINE_S3_BUCKET/engine-signals/dt=YYYY-MM-DD/isp=<isp>/
			// with a pointer row in mailing_engine_signals_archive_index.
			// Cold reads go through internal/engine/signal_archive.go.
			{
				engineBucket := os.Getenv("ENGINE_S3_BUCKET")
				if engineBucket == "" {
					engineBucket = "ignite-pmta-engine"
				}
				engineRegion := os.Getenv("ENGINE_S3_REGION")
				if engineRegion == "" {
					engineRegion = "us-west-2"
				}
				engAwsCfg, engErr := awsconfig.LoadDefaultConfig(
					context.Background(),
					awsconfig.WithRegion(engineRegion),
				)
				if engErr != nil {
					log.Printf("WARNING: Engine Signals Archiver disabled — AWS config failed: %v", engErr)
				} else {
					engS3 := s3.NewFromConfig(engAwsCfg)
					archiver := worker.NewEngineSignalsArchiver(mailingDB, engS3, engineBucket)
					go archiver.Start(ctx)
					log.Printf("Engine Signals Archiver started (hot=14d, interval=6h, bucket=%s, region=%s)",
						engineBucket, engineRegion)
				}
			}

			// Analytics event lake (Phase 1) — best-effort fan-out of
			// per-recipient delivery/engagement events to Firehose ->
			// s3://ignite-analytics-lake (JSON->Parquet, Glue+Athena).
			// DISABLED unless ANALYTICS_FIREHOSE_STREAM is set, so this
			// ships dark and is enabled later via env (no code change).
			// Never blocks the send/ingest hot path; lossy by design.
			{
				lakeStream := os.Getenv("ANALYTICS_FIREHOSE_STREAM")
				lakeRegion := os.Getenv("ANALYTICS_FIREHOSE_REGION")
				if lakeRegion == "" {
					lakeRegion = "us-west-2"
				}
				if err := analytics.Init(context.Background(), lakeStream, lakeRegion); err != nil {
					log.Printf("WARNING: analytics event lake init failed: %v", err)
				}

				// READ side of the same lake (Athena-backed). Disabled
				// unless ANALYTICS_ATHENA_OUTPUT is set, so this also ships
				// dark. Best-effort: never fail boot.
				if err := analytics.InitReader(context.Background(), os.Getenv("ANALYTICS_ATHENA_DATABASE"), os.Getenv("ANALYTICS_ATHENA_WORKGROUP"), os.Getenv("ANALYTICS_ATHENA_OUTPUT"), lakeRegion); err != nil {
					log.Printf("WARNING: analytics lake reader init failed: %v", err)
				}
			}

			// Start ISP Backfill Worker (classifies mailing_subscribers.isp
			// for rows with empty/NULL isp). The PMTA campaign planner's
			// per-ISP cold-fallback stripe relies on this column being
			// populated, so we eagerly backfill on startup and then hourly.
			// Uses the canonical isp.SQLCaseFromEmail classifier so the SQL
			// and Go classifiers never drift.
			ispBackfill := worker.NewISPBackfillWorker(mailingDB)
			go ispBackfill.Start(ctx)
			log.Println("ISP Backfill Worker started (classifies mailing_subscribers.isp hourly)")

			// Start Warmup Graduation Worker (P5b): nightly sweep that
			// promotes warming→engaged and demotes engaged→dormant on
			// the SDS table. First pass runs 2m after boot, then every
			// 24h aligned to 02:00 UTC.
			warmupGraduator := mailing.NewWarmupGraduator(mailingDB)
			warmupGraduator.Start(ctx)
			log.Println("Warmup Graduation Worker started (nightly sweep on mailing_subscriber_domain_state)")

			// Start Segment Refresh Worker (recalculates dynamic segment subscriber counts).
			// Reads heavy COUNT queries from readDB (replica when configured, primary otherwise).
			// Writes subscriber_count updates back to mailingDB (always the primary).
			segRefresh := worker.NewSegmentRefreshWorkerWithConcurrency(readDB, mailingDB, 30*time.Minute, 2)
			segRefresh.Start(ctx)
			log.Println("Segment Refresh Worker started (recalculates dynamic segments every 30m, concurrency=2)")

			// Start Segment Cleanup Worker. This was previously built but
			// never wired into main, which is why ~19.8k segments
			// accumulated. It hard-deletes single-use static snapshots
			// (segment + member rows, no FK cascade) 7d after last_used,
			// and runs the warn→grace→archive→delete lifecycle for unused
			// dynamic segments per mailing_segment_cleanup_settings.
			// emailSender is nil: warnings are recorded in-DB (and surfaced
			// in the UI) without sending email. Stops on ctx cancellation.
			segCleanup := worker.NewSegmentCleanupWorker(mailingDB, nil)
			segCleanup.Start()
			go func() {
				<-ctx.Done()
				segCleanup.Stop()
			}()
			log.Println("Segment Cleanup Worker started (static snapshots hard-deleted 7d after last_used; dynamic on warn/grace/archive)")

			// Daily monthly-partition maintenance. The boot-time
			// EnsurePartitions call above covers deploys; this covers the
			// long uptime between them — a server running for months without
			// a redeploy is exactly how the 2026-07-31 gap opened.
			partitionMgr := worker.NewPartitionManager(mailingDB)
			partitionMgr.Start()
			go func() {
				<-ctx.Done()
				partitionMgr.Stop()
			}()
			log.Printf("Partition Manager started (monthly event partitions kept %d months ahead)", 3)

			// Start Worker Health Monitor. Scans mailing_worker_heartbeats
			// and alerts (Slack if SLACK_BOT_TOKEN set, else logs) when any
			// instrumented worker misses 3× its declared cycle interval.
			// Surfaced in the UI via /api/worker-health.
			workerStallNotifier := notify.SlackChannelFromEnv("SLACK_WORKER_STALL_CHANNEL", "#worker-stall")
			workerHealthMonitor := worker.NewWorkerHealthMonitor(mailingDB, workerStallNotifier)
			go workerHealthMonitor.Start(ctx)
			log.Printf("Worker Health Monitor started (5m scan, transport=%s)", workerStallNotifier.Name())

			// Sam's Club internal drip digest. Posts a 6-hourly progress
			// snapshot (queue depth by ISP, sent last 24h, drain ETA, live
			// status) for the samsclub_internal vertical — the 1.4M
			// Yahoo/AOL net-new engaged load — to #yahoo-aol-sams-drip
			// (override: SLACK_SAMSCLUB_DRIP_CHANNEL). Posts via the shared
			// SLACK_BOT_TOKEN; logs only if no Slack transport is configured.
			samsDripNotifier := notify.SlackChannelFromEnv("SLACK_SAMSCLUB_DRIP_CHANNEL", "#yahoo-aol-sams-drip")
			samsDripDigest := worker.NewPartnerDripDigestMonitor(mailingDB, samsDripNotifier, "samsclub_internal", "Yahoo/AOL Engaged")
			go samsDripDigest.Start(ctx)
			log.Printf("Sam's Club drip digest started (vertical=samsclub_internal, 6h, transport=%s)", samsDripNotifier.Name())

			// Partner engagement marker — the missing WRITER for
			// partner_clean_queue.engaged_at. Stamps engaged_at when a
			// record's subscriber CLICKS one of that dataset's drip
			// campaigns (partner_dataset_id match, clicks-only). Fixes the
			// drip's engaged-exit (stop re-mailing proven clickers) AND the
			// Activation/Churn metrics that were stuck at 0/100% because the
			// column was read everywhere but written nowhere. Backfills all
			// history once on boot, then sweeps recent clicks every 3m.
			// Kill: DISABLE_PARTNER_ENGAGEMENT_MARKER=1.
			engagementMarker := worker.NewPartnerEngagementMarker(mailingDB)
			go engagementMarker.Start(ctx)
			log.Printf("Partner engagement marker started (clicks->engaged_at, 3m; kill: DISABLE_PARTNER_ENGAGEMENT_MARKER)")

			// Engagement-gated ladder progression (operator 2026-08-24): on the
			// internal feeds only openers/clickers earn the next touch. This
			// sweeper is the other half of the gate — it buckets non-engagers
			// into terminal_reason='cold_no_engagement' (sliceable for
			// retargeting/activation) and REVIVES a cold record that later
			// engages, so "positive engagement progresses you" holds from cold
			// too. Bounded SKIP LOCKED batches; idempotent, so double-firing
			// across the 2-instance service is a no-op.
			// Kill: PARTNER_DRIP_ENGAGEMENT_GATE_DISABLED=1 (whole gate),
			// PARTNER_DRIP_COLD_SWEEP_DISABLED=1 (bucketing only),
			// PARTNER_DRIP_COLD_REVIVE_DISABLED=1 (revive only).
			coldSweeper := worker.NewPartnerDripColdSweeper(mailingDB)
			go coldSweeper.Start(ctx)
			log.Printf("Partner drip cold sweeper started (engagement gate; kill: PARTNER_DRIP_ENGAGEMENT_GATE_DISABLED)")

			// Partner HUMAN rollup (REQ-035/038) — nightly per-dataset
			// verdict-filtered engagement rollup into
			// partner_dataset_human_rollup (the live verdict query is 40s+,
			// over the handler budget, so the Data Partners screen reads
			// this table via GET /data-partners/datasets/human-rollup).
			// Boot pass gap-fills the trailing 90 days (chunked, resumable),
			// then daily at 03:10 UTC recomputes the trailing 7 days +
			// yesterday's engaged-tier snapshot. Distlock via Redis when
			// available (PG advisory fallback).
			// Kill: DISABLE_PARTNER_HUMAN_ROLLUP=true.
			partnerHumanRollup := worker.NewPartnerHumanRollupWorker(mailingDB, redisClient)
			go partnerHumanRollup.Start(ctx)
			log.Printf("Partner human rollup started (nightly 03:10 UTC, 90d backfill on boot; kill: DISABLE_PARTNER_HUMAN_ROLLUP)")

			// Segment performance rollup — nightly per-(segment, Denver day)
			// member-scoped counters into mailing_segment_perf_daily, read by
			// GET /api/mailing/segmentation/health (Segmentation Command
			// performance columns + churn timeline). The live 47M-member ×
			// events join is unservable on the request path; the rollup makes
			// any 7d/30d window an indexed SUM. Daily 04:10 UTC, 35d gap-fill,
			// no boot pass (send-path safety; SEGMENT_PERF_BOOT_PASS=true
			// forces one). Kill: DISABLE_SEGMENT_PERF_ROLLUP=true.
			segmentPerfRollup := worker.NewSegmentPerfRollupWorker(mailingDB, redisClient)
			go segmentPerfRollup.Start(ctx)
			log.Printf("Segment perf rollup started (nightly 04:10 UTC, 35d gap-fill; kill: DISABLE_SEGMENT_PERF_ROLLUP)")

			// Segment grid worker — the daily in-platform build of the
			// per-sending-domain engagement grid ('<CODE> <N>D
			// (Openers|Clickers)') from the Athena lake, replacing the
			// Fargate sidecar (operator mandate: no cron, no sidecar —
			// baked into the software). Daily 05:30 UTC (23:30 Denver,
			// fresh before the ~06:30Z board build) + drains the UI's
			// mailing_segment_refresh_requests queue every tick.
			// Single-writer via distlock; directional delta guard; every
			// outcome (incl. skips) writes a build-ledger row; circuit
			// opens after consecutive failures instead of grinding a
			// browned-out primary. Kill: DISABLE_SEGMENT_GRID_WORKER=true.
			segmentGrid := worker.NewSegmentGridWorker(mailingDB, redisClient)
			// Held-shrink alert (a drop the guard holds 3 passes running).
			segmentGrid.SetNotifier(notify.SlackChannelFromEnv("SLACK_SEGMENT_ALERT_CHANNEL", "#worker-stall"))
			go segmentGrid.Start(ctx)
			log.Printf("Segment grid worker started (daily 05:30 UTC grid build + on-demand refresh queue; kill: DISABLE_SEGMENT_GRID_WORKER)")

			// Growth rollup — the daily (Denver day × sending domain × ISP)
			// fact table behind GET /api/mailing/growth/daily (Reporting →
			// Growth). Delivery half from the Athena lake, engagement half
			// from mailing_tracking_events; neither is servable live over a
			// multi-month range. Every 2h: always recompute the trailing 3
			// days (current day stays fresh), then gap-fill up to 2 older
			// 7-day chunks back to the lake epoch 2026-04-06. No boot pass
			// (send-path safety; GROWTH_ROLLUP_BOOT_PASS=true forces one).
			// Kill: DISABLE_GROWTH_ROLLUP=true.
			growthRollup := worker.NewGrowthRollupWorker(mailingDB, redisClient)
			go growthRollup.Start(ctx)
			log.Printf("Growth rollup started (every 2h, 3d trailing + chunked backfill to 2026-04-06; kill: DISABLE_GROWTH_ROLLUP)")

			// Verified Humans ledger (docs/JAOS/core.md §14) — nightly ACCRETIVE
			// maintainer of the per-brand "<brand> Verified Humans" segments (the
			// indefinite human core of the engaged-first anchor). Ledgers every
			// subscriber with >=1 verdict-human open/click EVER on the brand's
			// sends; ADD-ONLY (ON CONFLICT DO NOTHING, no DELETE) so a proven
			// human is retained forever even after their events age out of the
			// month-partitioned events table. Coverage is resumable via
			// mailing_verified_humans_ledger_progress; the historical backfill
			// spreads over several calm nights. Daily 03:40 UTC (calm window, no
			// send-hours boot pass). Distlock via Redis (PG advisory fallback).
			// Kill: DISABLE_VERIFIED_HUMANS_LEDGER=true.
			verifiedHumansLedger := worker.NewVerifiedHumansLedgerWorker(mailingDB, redisClient)
			go verifiedHumansLedger.Start(ctx)
			log.Printf("Verified Humans ledger started (nightly 03:40 UTC, resumable backfill; kill: DISABLE_VERIFIED_HUMANS_LEDGER)")

			// Engagement family builder (operator rulings 2026-07-26) —
			// nightly in-platform rebuild of two segment families:
			// GMAIL-ENG-<CODE>-OPEN30D/CLK60D per sending brand (replaces the
			// never-armed agents/jobs/gmail_openers_recalc.py cron; segment
			// logic ships IN-PLATFORM per the operator) and
			// KUMO-ALLTIME-<CODE>-ENG per kumo warmup brand (all-time
			// openers ∪ action-clickers — the 30D pools were 1-19 members).
			// Full DELETE+INSERT rebuild per segment per night (windowed
			// families must expel aged-out members); canonical action-click
			// predicate (asset fetches are NOT clicks). Registered in
			// mailing_segment_registry with sla_hours=30
			// (seed_segment_registry_families_jul26). Daily 05:00 UTC calm
			// window; distlock; kill: DISABLE_ENGAGEMENT_FAMILY_BUILDER=true.
			engagementFamilyBuilder := worker.NewEngagementFamilyBuilder(mailingDB, redisClient)
			go engagementFamilyBuilder.Start(ctx)
			log.Printf("Engagement family builder started (nightly 05:00 UTC, GMAIL-ENG-* 16 brands + KUMO-ALLTIME-* 9 brands; kill: DISABLE_ENGAGEMENT_FAMILY_BUILDER)")

			// Fresh Broadcast worker (operator 2026-07-27) — the "system
			// invokes it" leg of the fresh-data introduction runner. Nightly
			// 09:00 UTC (after the 08:15Z remint): DRY always (fill-vs-cap
			// summary → mailing_fresh_broadcast_runs), LIVE stage only for
			// streams with auto_stage=TRUE — campaigns still land as DRAFTS,
			// the Draft Board remains the approval gate. Runner logic lives
			// in internal/api (fresh_broadcast_runner.go) and is injected
			// here (worker→api imports would cycle — the
			// WrapPMTACampaignDeploy inversion). Distlock; heartbeat
			// 'fresh_broadcast'; no boot pass. Kill:
			// DISABLE_FRESH_BROADCAST_RUNNER=true.
			freshBroadcastRunner := api.NewFreshBroadcastRunner(mailingDB)
			freshBroadcastWorker := worker.NewFreshBroadcastWorker(mailingDB, redisClient, freshBroadcastRunner.RunForWorker)
			go freshBroadcastWorker.Start(ctx)
			log.Printf("Fresh Broadcast worker started (nightly 09:00 UTC; DRY always, LIVE for auto_stage streams; kill: DISABLE_FRESH_BROADCAST_RUNNER)")

			// Journey Segment Enroller — auto-enrolls subscribers from
			// segment-triggered journeys (Welcome Series Phase 2). Uses the
			// segmentation engine for saved segments, and the
			// "__preset_cleaned_never_mailed__" preset for the UI's
			// cleaned-never-mailed shortcut. Idempotent via UNIQUE
			// (journey_id, subscriber_email) ON CONFLICT DO NOTHING.
			journeySegmentEnroller := worker.NewJourneySegmentEnroller(mailingDB, segmentation.NewEngine(mailingDB))
			journeySegmentEnroller.Start(ctx)
			log.Println("Journey Segment Enroller started (auto-enrolls segment-triggered journeys every 5m)")

			// Click-Drip Journey workers (2026-06-01). These run IN-PROCESS in
			// the server because there is no separate worker deployment in
			// production (cmd/worker is not deployed; only cmd/server runs as
			// ignite-service). Safe to run here: the only active journey in the
			// system is the click-drip journey, so the executor never touches
			// Welcome-series sending (which goes through PMTA waves, not the
			// journey tables).
			//
			//  1. JourneyEventEnroller drains mailing_journey_event_triggers
			//     (queued by EverflowClickPostbackHandler) into
			//     mailing_journey_enrollments every 5s.
			//  2. JourneyExecutor advances enrollments through the delay/email
			//     nodes; click-drip email nodes dispatch via JourneyClickDripSender
			//     which reuses the in-process profileSender (PMTA HTTP bridge +
			//     per-ISP VMTA pool routing) so reminders go out on the exact
			//     brand profile the subscriber originally clicked from, with
			//     open/click tracking and a mailing_message_log row.
			journeyEventEnroller := worker.NewJourneyEventEnroller(mailingDB)
			journeyEventEnroller.Start(ctx)
			log.Println("Journey Event Enroller started (drains click-drip trigger queue every 5s)")

			// JourneyClickTrackingEnroller is the INTERNAL-click inlet: it
			// reads real click events from mailing_tracking_events, resolves
			// the offer from the money-URL slug (cratoolpro or affiliate PS####;
			// mailing_offer_slug_map), and writes them into the SAME
			// mailing_journey_event_triggers queue the Everflow path uses.
			// This is what actually feeds the drip, since Everflow's per-offer
			// click postbacks don't reliably reach us.
			journeyClickTrackingEnroller := worker.NewJourneyClickTrackingEnroller(mailingDB)
			journeyClickTrackingEnroller.Start(ctx)
			log.Println("Journey Click-Tracking Enroller started (enrolls internal money-URL clicks every 30s)")

			// JourneyLaneGovernor (2026-07-10) rolls up 30d per-offer lane
			// stats (enrollments/active/conversions/touches) into
			// mailing_offer_journey_map.lane_stats hourly and recommends
			// routing changes (dead CPA/CPL lane → redirect into the proven
			// target offer). Advise-only by default; only
			// CLICKDRIP_DYNAMIC_ROUTING=enforce lets it drive routing_state,
			// which the click-tracking enroller and event enroller honor.
			journeyLaneGovernor := worker.NewJourneyLaneGovernor(mailingDB)
			journeyLaneGovernor.Start(ctx)
			log.Println("Journey Lane Governor started (hourly click-funnel lane stats + routing recommendations)")

			// Property Ledger P4 (Vector A plan rev4, Steps 14/16/21).
			// PropertyIntroRollupWorker: 10-min leased counter pass over
			// partner_clean_queue (index-gated on idx_pcq_intro_rollup) +
			// pending-budget promotion at the Denver boundary (I-2).
			// Kill switch: PROPERTY_INTRO_ROLLUP_DISABLED.
			propertyIntroRollup := worker.NewPropertyIntroRollupWorker(mailingDB, redisClient)
			propertyIntroRollup.Start(ctx)
			// LaneStatsRollupWorker (2026-08-19): precomputes the Property Ledger
			// lane scoreboard per (org, vertical, brand, day, isp) so
			// GET /property-ledger/stats serves instantly instead of converging
			// over three 25s polls. Leased (distlock), upsert-only, never deletes.
			// The endpoint reads the table per day and falls back to the live
			// query for any day it lacks — so if this worker never runs, or the
			// table is missing entirely, /stats behaves exactly as it does today.
			// Kill switch: LANE_STATS_ROLLUP_DISABLED.
			laneStatsRollup := worker.NewLaneStatsRollupWorker(mailingDB, redisClient)
			laneStatsRollup.Start(ctx)
			// LaneSnapshotWorker (2026-08-19): every 5 min, ONE Athena query for
			// today's Denver day across the whole estate (measured 3.7s / 10.7 MB
			// / 2,379 campaigns), joined to a single small mailing_campaigns read
			// for campaign->lane, written as one JSON snapshot to S3. This is the
			// replacement for the PG rollup, which is switched off because its
			// backfill ran on the same RDS as the request path and starved it.
			// In-process on purpose: this repo has a history of cron jobs that
			// were documented and never armed. Kill switch: LANE_SNAPSHOT_DISABLED.
			laneSnapshot := worker.NewLaneSnapshotWorker(mailingDB, redisClient)
			laneSnapshot.Start(ctx)
			// ClickFunnelSnapshotWorker (2026-08-25): materializes the Click
			// Funnels read model to S3 so the screen queries NEITHER Postgres
			// nor Athena on the request path. Replaces ~4s of lane-list PG work
			// plus ~13s per lane click (4.9s execution-log flow + two live
			// Athena passes). Config/flow/state refresh every tick; the lake
			// pass is throttled to 15m with an hourly 7d reconciliation,
			// because open/click ingest lag has a ~6h floor regardless.
			// Kill switch: CLICK_FUNNEL_SNAPSHOT_DISABLED.
			clickFunnelSnapshot := worker.NewClickFunnelSnapshotWorker(mailingDB, redisClient)
			clickFunnelSnapshot.Start(ctx)
			// SESVDMSnapshotWorker: 6h leased UTC-day VDM identity telemetry
			// into ses_vdm_daily (default AWS credential chain; region
			// SES_REGION, default us-west-1). Kill switch:
			// SES_VDM_SNAPSHOT_DISABLED.
			sesVDMRegion := os.Getenv("SES_REGION")
			if sesVDMRegion == "" {
				sesVDMRegion = "us-west-1"
			}
			sesVDMSnapshot := worker.NewSESVDMSnapshotWorker(mailingDB, redisClient, sesVDMRegion)
			sesVDMSnapshot.Start(ctx)
			// BotIPNominator (2026-09-06): the bot-IP feedback loop, ported from
			// the laptop cron agents/jobs/bot_ip_nominate.py. Every 15 min it
			// nominates scanner IPs from BEHAVIOUR in the last 30 min of PG
			// click events (link-agnostic: the same subscriber fetched 2+
			// DISTINCT links within 5s; >=2 subscribers on the IP, >=80% of
			// them bursting; a single-subscriber IP is never nominated) and once a day at
			// ~03:10 MT over the last 30 days of the Athena lake. Nominees are
			// containment-checked with ignite_ip_class() and upserted into
			// ignite_ip_classification as class='scanner', which the offer
			// gateway (internal/tracking/gateway.go) reloads every 15 min.
			// Leased (distlock) so the two ECS instances never double-run.
			// Every step logs under "[BotNominate]". Code default OFF; the
			// deploy turns it on via env.manifest.json BOT_NOMINATE_ENABLED=1.
			botIPNominator := worker.NewBotIPNominator(mailingDB, redisClient)
			botIPNominator.Start(ctx)
			// ContentDeskWorker (2026-09-11): drafts brand-site articles under
			// full human review (internal/contentdesk) — queued article →
			// research/rederive/draft/package/code_checks/judgment → in_review.
			// Never publishes. Per-article distlock; stages idempotent per
			// (article, stage, input_hash); CONTENT_DESK_CONCURRENCY (default 2);
			// hard daily budget CONTENT_DESK_DAILY_USD (default 25, fails closed).
			// Kill switch: CONTENT_DESK_ENABLED, code default OFF.
			contentDeskWorker := worker.NewContentDeskWorker(mailingDB, redisClient)
			contentDeskWorker.Start(ctx)

			// BrainEvalWorker (2026-09-12): re-runs every active jarvis_brain_evals
			// row daily and records the run (retained-competence check for the
			// platform-hosted brain, internal/brain). Lake evals go through
			// analytics.RunSQL (fail-soft when the reader is disabled); http
			// evals call this server on BRAIN_HTTP_BASE with the admin key.
			// Kill switch: BRAIN_EVAL_DISABLED.
			brainHTTPBase := os.Getenv("BRAIN_HTTP_BASE")
			if brainHTTPBase == "" {
				brainHTTPBase = fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)
			}
			brainRunner := brain.NewRunner(mailingDB, brain.NewStore(mailingDB), analytics.RunSQL,
				brainHTTPBase, os.Getenv("ADMIN_API_KEY"), buildinfo.Current().GitSHA)
			brainEval := worker.NewBrainEvalWorker(mailingDB, redisClient, brainRunner).
				SetNotifier(notify.SlackChannelFromEnv("SLACK_BRAIN_CHANNEL", "#jarvis"))
			brainEval.Start(ctx)
			// BrainSnapshotWorker (governance 2026-09-13): nightly JSONL export of
			// every jarvis_brain_* table to S3 (default ENGINE_S3_BUCKET, versioned,
			// never deletes) — the brain owns its own durability independent of the
			// 3-day RDS retention. Kill switch: BRAIN_SNAPSHOT_DISABLED.
			brainSnapshot := worker.NewBrainSnapshotWorker(mailingDB, redisClient)
			brainSnapshot.Start(ctx)
			// SESDLQDrainWorker (2026-09-13): replays dead-lettered SES event
			// notifications (ses-events-prod-dlq, us-west-1) through the local
			// webhook every 5 min so lost opens/clicks/deliveries never linger
			// past the queue's 14-day expiry again. Deletes only on 2xx.
			// Kill switch: SES_DLQ_DRAIN_DISABLED.
			sesDLQDrain := worker.NewSESDLQDrainWorker(mailingDB, redisClient, cfg.Server.Port)
			sesDLQDrain.Start(ctx)

			journeyClickDripSender := worker.NewJourneyClickDripSender(mailingDB, profileSender, trackURL, trackSecret)
			// Send-time suppression for click-drip reminders (compliance fix
			// 2026-09-11): the sender reads the pool's late-wired hub per send,
			// so the check is live the moment the late pass attaches it and
			// defers (transient journey retry) until then. Kill switch:
			// DISABLE_CLICKDRIP_SUPPRESSION_CHECK=true.
			journeyClickDripSender.SetSuppressionSource(sendWorkerPool.GlobalSuppressionHub)
			journeyClickDripSender.SetPreferencesGate(prefsHub)
			journeyExecutor := worker.NewJourneyExecutor(mailingDB)
			journeyExecutor.SetClickDripSender(journeyClickDripSender)
			journeyExecutor.Start()
			log.Println("Journey Executor started (advances click-drip enrollments; reminders sent via PMTA on original profile)")

			// JourneyAbandonDetector (2026-07-27): sweeps the funnel event
			// bridge (mailing_journey_events) every 30 min and records
			// abandoned WCL funnel sessions once-per-session in
			// mailing_journey_abandon_state (threshold JOURNEY_ABANDON_HOURS,
			// default 4h; converted sessions retired, never touched). Detection
			// only — the abandon recovery sends are config-gated in
			// agents/journeys and DISABLED pending operator copy review.
			journeyAbandonDetector := worker.NewJourneyAbandonDetector(mailingDB)
			journeyAbandonDetector.Start(ctx)
			log.Println("Journey Abandon Detector started (sweeps funnel sessions every 30m)")

			ghostVisitorWorker := worker.NewGhostVisitorWorker(mailingDB, 4*time.Hour)
			ghostVisitorWorker.Start(ctx)
			log.Println("Ghost Visitor Worker started (tags ghost visitors every 4h)")

			// Start List Refresh Worker (updates subscriber_count and mailed_to on lists)
			listRefresh := worker.NewListRefreshWorker(mailingDB, 1*time.Hour)
			listRefresh.Start(ctx)
			log.Println("List Refresh Worker started (updates list counts every 1h)")

			suppressionListWorker := worker.NewSuppressionListWorker(mailingDB, 24*time.Hour)
			suppressionListWorker.Start(ctx)
			log.Println("Suppression List Worker started (brand-specific sunset suppression, runs daily)")

			healthMonitor := worker.NewCampaignHealthMonitor(mailingDB)

			// Wire the campaign-lateness pager to Slack (Twilio SMS retired
			// 2026-06-07). Feature is off by default; enable via
			// alerting.campaign_lateness.enabled (yaml) or
			// ALERT_CAMPAIGN_LATENESS_ENABLED=1 (env). Delivers to
			// #campaign-lateness-pager (override: SLACK_CAMPAIGN_LATENESS_CHANNEL).
			latenessNotifier := notify.SlackChannelFromEnv("SLACK_CAMPAIGN_LATENESS_CHANNEL", "#campaign-lateness-pager")
			if _, noop := latenessNotifier.(notify.NoopNotifier); cfg.Alerting.CampaignLateness.Enabled && !noop {
				threshold := time.Duration(cfg.Alerting.CampaignLateness.ThresholdMinutes) * time.Minute
				reAlert := time.Duration(cfg.Alerting.CampaignLateness.ReAlertAfterHours) * time.Hour
				healthMonitor.SetLatenessAlerter(
					worker.NewSlackAlerterTiered(latenessNotifier, notify.ScopeSend, notify.TierAlert),
					[]string{"slack"},
					threshold,
					reAlert,
				)
				log.Printf("Campaign lateness Slack alerts ENABLED: threshold=%s realert=%s transport=%s",
					threshold, reAlert, latenessNotifier.Name())
			} else {
				log.Println("Campaign lateness Slack alerts DISABLED (alerting.campaign_lateness.enabled=false or no Slack transport)")
			}

			healthMonitor.Start()
			defer healthMonitor.Stop()
			log.Println("Campaign Health Monitor started (per-ISP threshold auto-pause, checks every 60s)")

			// Start Content Refresh Worker (pre-generates wave email content nightly)
			contentRefresh := worker.NewContentRefreshWorker(mailingDB, 24*time.Hour)
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "discountblog", BlogDomain: "discountblog.com",
				SendingDomain: "em.discountblog.com", BrandName: "Discount Blog",
				CampaignType: "newsletter",
				Voice:        `You are writing as "Jamie" from Discount Blog — a relatable, practical person who genuinely loves saving money and sharing what works. First-person storytelling. You say things like "My wife and I tried this..." and "Here's what actually worked for our family." Pull specific numbers from the articles — dollar amounts, percentages, timeframes. Never generic. Every sentence should teach or reveal something useful. Tone: warm, honest, slightly conspiratorial (like sharing a secret with a friend). NOT salesy, NOT clickbaity, NOT corporate. Think: personal finance blog meets friendly text message.`,
				Audience:     `Budget-conscious families, young professionals figuring out adulting, and savvy deal hunters. They're busy, skeptical of hype, and want actionable advice — not listicles. They read Discount Blog because it feels real, not manufactured.`,
				HTMLTemplate: api.DiscountBlogHTMLTemplate,
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "quizfiesta", BlogDomain: "quizfiesta.com",
				SendingDomain: "em.quizfiesta.com", BrandName: "QuizFiesta",
				CampaignType: "trivia",
				Voice:        `You are the voice of QuizFiesta — a retro-arcade trivia platform. Write like an arcade machine that gained sentience and got really into hyping people up. Short punchy sentences. Direct challenges to the reader. Arcade/gaming lingo: "INSERT COIN", "GAME OVER", "player", "high score", "streak", "level up." Competitive but encouraging — you want them to play, not feel bad. Use ALL CAPS sparingly for emphasis on key words (one per paragraph max). Think: the text on an arcade cabinet's attract screen mixed with a friend trash-talking you at game night.`,
				Audience:     `Trivia lovers, casual gamers, friend groups who want game night content, and competitive players chasing leaderboard spots. They're on their phone, they have 2 minutes, and you need to get them excited enough to tap PLAY.`,
				HTMLTemplate: api.QuizFiestaHTMLTemplate,
				FallbackContent: []mailing.BlogExcerpt{
					{Title: "Classic Mode — Test Your Knowledge", Excerpt: "15 questions. 30 seconds each. Streak multipliers and adaptive difficulty. How high can you score?", URL: "https://quizfiesta.com/play"},
					{Title: "Survival Mode — One Wrong Answer and It's Over", Excerpt: "3 lives. Questions get harder the longer you last. Stack streak bonuses for massive multipliers. Current record: 47 questions.", URL: "https://quizfiesta.com/play"},
					{Title: "Speed Run — 30 Seconds. Go.", Excerpt: "The clock is ticking. Answer as many as you can before time runs out. Every second wasted is points lost.", URL: "https://quizfiesta.com/play"},
					{Title: "AI Challenge — A.P.E.X. Is Watching", Excerpt: "Race the machine through 20 levels. Our AI adapts to your skill in real-time. It studies your weaknesses.", URL: "https://quizfiesta.com/play"},
					{Title: "Multiplayer Duels — Settle It in Real-Time", Excerpt: "Share a room code. Go head-to-head. Real-time trivia battles where every millisecond matters.", URL: "https://quizfiesta.com/play"},
					{Title: "Party Mode — Up to 8 Players. Total Chaos.", Excerpt: "Create a room. Share the code. Jackbox-style trivia with friends. Perfect for game night.", URL: "https://quizfiesta.com/play"},
					{Title: "Weekly Leaderboard — The Arcade's Finest", Excerpt: "New leaderboard resets every Monday. Current top 3 average 94% accuracy. Where do you rank?", URL: "https://quizfiesta.com/leaderboard"},
				},
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "discountblog", BlogDomain: "discountblog.com",
				SendingDomain: "em.discountblog.com", BrandName: "Discount Blog",
				CampaignType: "welcome",
				Voice:        `You are writing as "Jamie" from Discount Blog — a relatable, practical person who genuinely loves saving money and sharing what works. This is a WELCOME email for brand-new subscribers. Your job is to prove — with real numbers and real examples — that this newsletter will save them money. First-person storytelling: "My wife and I tried this..." Pull specific dollar amounts, percentages, and store names from the articles. Feature 2-3 of the best current deals as proof of value. Include a clear CTA to browse deals. Tone: warm, honest, slightly conspiratorial (like sharing a secret with a friend). NOT salesy, NOT clickbaity, NOT corporate. The first impression must feel real, not manufactured.`,
				Audience:     `Brand-new subscribers who just signed up. Curious but uncommitted — this is the first impression. They're skeptical of yet another email list and need immediate proof this one is different. Show them a real deal they would have missed.`,
				HTMLTemplate: api.DiscountBlogWelcomeHTMLTemplate,
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "quizfiesta", BlogDomain: "quizfiesta.com",
				SendingDomain: "em.quizfiesta.com", BrandName: "QuizFiesta",
				CampaignType: "welcome",
				Voice:        `You are the voice of QuizFiesta — a retro-arcade trivia platform. This is a WELCOME email for brand-new players. Your job is to get them to tap PLAY within 60 seconds of opening. Short punchy sentences. Direct challenges: "Think you know science? Prove it." Arcade/gaming lingo: "INSERT COIN", "PLAYER ONE", "high score", "streak." Highlight 2-3 game modes with specific hooks — mention the leaderboard record, mention the AI opponent, mention multiplayer. Competitive but encouraging — trash-talk with a wink. Think: the attract screen on an arcade cabinet that makes you dig for quarters.`,
				Audience:     `Brand-new players who just signed up. They haven't played yet. They're one tap away from becoming addicted or unsubscribing. This email decides which. Hit them with the most exciting game mode, a challenge they can't ignore, and a CTA that feels like pressing START.`,
				HTMLTemplate: api.QuizFiestaWelcomeHTMLTemplate,
				FallbackContent: []mailing.BlogExcerpt{
					{Title: "Classic Mode — Test Your Knowledge", Excerpt: "15 questions. 30 seconds each. Streak multipliers and adaptive difficulty.", URL: "https://quizfiesta.com/play"},
					{Title: "Survival Mode — One Wrong Answer and It's Over", Excerpt: "3 lives. Questions get harder the longer you last.", URL: "https://quizfiesta.com/play"},
					{Title: "Speed Run — 30 Seconds. Go.", Excerpt: "The clock is ticking. Answer as many as you can before time runs out.", URL: "https://quizfiesta.com/play"},
					{Title: "Multiplayer Duels — Settle It in Real-Time", Excerpt: "Share a room code. Go head-to-head. Real-time trivia battles.", URL: "https://quizfiesta.com/play"},
				},
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "historythinking", BlogDomain: "historythinking.com",
				SendingDomain: "em.historythinking.com", BrandName: "History Thinking",
				CampaignType: "newsletter",
				Voice:        `You are the voice of History Thinking — a scholarly yet accessible history publication. Write like a brilliant professor who tells stories at dinner parties that leave everyone speechless. Every article must surprise: reveal hidden connections, debunk myths, or reframe well-known events. Use vivid period detail and primary sources. Tone: authoritative but never dry, passionate about making history feel alive and relevant. Think: a documentary narrator who can't help but lean in when the story gets good.`,
				Audience:     `History enthusiasts who want surprising, well-researched stories that go beyond textbook summaries. They're curious, educated, and love "I didn't know that" moments.`,
				HTMLTemplate: api.HistoryThinkingHTMLTemplate,
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "historythinking", BlogDomain: "historythinking.com",
				SendingDomain: "em.historythinking.com", BrandName: "History Thinking",
				CampaignType: "welcome",
				Voice:        `You are the voice of History Thinking — a scholarly yet accessible history publication. This is a WELCOME email for brand-new subscribers. Your job is to prove that this newsletter will consistently surprise and educate them. Write like a brilliant professor telling stories at a dinner party that leave everyone speechless. Lead with the most jaw-dropping historical fact you can find from the blog. Feature 2-3 articles with vivid period detail: dates, names, consequences. Every article summary should end on a hook that makes them want to click through. Tone: authoritative but never dry, passionate about making history feel alive and relevant.`,
				Audience:     `Brand-new subscribers who just signed up. They're curious about history but haven't committed — this is the email that proves History Thinking is different from boring history textbooks. They want "I didn't know that" moments they can share with friends.`,
				HTMLTemplate: api.HistoryThinkingWelcomeHTMLTemplate,
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "myownhealth", BlogDomain: "myownhealth.net",
				SendingDomain: "em.myownhealth.net", BrandName: "My Own Health",
				CampaignType: "newsletter",
				Voice:        `You are the voice of My Own Health — a no-nonsense, evidence-based health publication. Write like a sports medicine doctor who also lifts. Direct, actionable, zero fluff. Every claim needs a mechanism: don't just say "drink water," explain what dehydration does to cortisol and recovery. Use specific numbers: grams, reps, minutes, studies. Challenge bro-science and wellness hype with actual data. Tone: confident, slightly irreverent, respects the reader's intelligence. Think: a coach who reads PubMed for fun.`,
				Audience:     `Health-conscious adults who want actionable tips without fluff. They're tired of vague "eat clean, train hard" advice and want specific protocols backed by evidence.`,
				HTMLTemplate: api.MyOwnHealthHTMLTemplate,
			})
			contentRefresh.RegisterBrand(worker.ContentBrand{
				Key: "myownhealth", BlogDomain: "myownhealth.net",
				SendingDomain: "em.myownhealth.net", BrandName: "My Own Health",
				CampaignType: "welcome",
				Voice:        `You are the voice of My Own Health — a no-nonsense, evidence-based health publication. This is a WELCOME email for brand-new subscribers. Your job is to prove in 30 seconds of reading that this newsletter is different from every other wellness spam in their inbox. Lead with a specific, surprising health fact backed by a mechanism. Feature 2-3 articles with concrete numbers — grams, percentages, study sizes, timeframes. Challenge conventional wisdom: if a popular belief is wrong, say so and explain why. Mention the free tools (BMI, macro, calorie calculators) as proof of value. Tone: confident like a sports medicine doctor who also lifts, slightly irreverent, zero fluff, respects the reader's intelligence.`,
				Audience:     `Brand-new subscribers who just signed up. They're tired of vague "eat clean, train hard" wellness newsletters and want evidence-based content with specific protocols. This email must immediately prove we're different — hit them with the most counterintuitive, well-sourced health insight from the blog.`,
				HTMLTemplate: api.MyOwnHealthWelcomeHTMLTemplate,
			})
			contentRefresh.Start(ctx)
			log.Println("Content Refresh Worker started (generates fresh wave content every 24h)")

			// Start Offer Suppression Worker (fatigue suppression + performance rollups nightly)
			offerSuppWorker := worker.NewOfferSuppressionWorker(mailingDB, 24*time.Hour)
			offerSuppWorker.Start(ctx)
			log.Println("Offer Suppression Worker started (fatigue suppression + performance rollups every 24h)")

			// Start S3 Data Normalizer (imports from jvc-email-data bucket)
			datanormCfg := datanorm.Config{
				Bucket:     cfg.DataNorm.S3Bucket,
				Region:     cfg.DataNorm.S3Region,
				AWSProfile: cfg.DataNorm.AWSProfile,
				OrgID:      "00000000-0000-0000-0000-000000000001",
				ListID:     cfg.DataNorm.DefaultListID,
				Interval:   time.Duration(cfg.DataNorm.IntervalMinutes) * time.Minute,
			}
			var normalizer *datanorm.Normalizer
			if cfg.DataNorm.Enabled {
				var err error
				normalizer, err = datanorm.NewNormalizer(mailingDB, datanormCfg)
				if err != nil {
					log.Printf("Warning: Data normalizer init failed: %v", err)
				} else {
					normalizer.Start()
					server.SetNormalizer(normalizer)
					log.Printf("S3 Data Normalizer started (bucket: %s, interval: %dm)", cfg.DataNorm.S3Bucket, cfg.DataNorm.IntervalMinutes)
				}
			}

			// Initialize EventWriter for subscriber_events table
			eventWriter := datanorm.NewEventWriter(mailingDB)
			_ = eventWriter // will be wired to handlers in subsequent phases

			// Start Data Pipeline (nightly S3 ingestion, EO validation, list replenishment)
			var dataPipeline *worker.DataPipeline
			log.Printf("[DataPipeline] Config: enabled=%v bucket=%q prefix=%q eo_token_set=%v",
				cfg.DataPipeline.Enabled, cfg.DataPipeline.S3Bucket, cfg.DataPipeline.S3Prefix, cfg.DataPipeline.EOAPIToken != "")
			if cfg.DataPipeline.Enabled {
				var err error
				dataPipeline, err = worker.NewDataPipeline(mailingDB, cfg.DataPipeline, "00000000-0000-0000-0000-000000000001")
				if err != nil {
					log.Printf("Warning: Data Pipeline init failed: %v", err)
				} else {
					// Wire notifications via alerter with SES auth
					sesUser := os.Getenv("SES_SMTP_USER")
					sesSecret := os.Getenv("SES_SMTP_SECRET")
					sesRegion := os.Getenv("SES_REGION")
					if sesRegion == "" {
						sesRegion = "us-east-1"
					}
					if sesUser != "" && sesSecret != "" {
						pipelineAlerter := engine.NewAlerter(engine.AlerterConfig{
							SMTPHost: fmt.Sprintf("email-smtp.%s.amazonaws.com", sesRegion),
							SMTPPort: 587,
							SMTPUser: sesUser,
							SMTPPass: sesSecret,
							From:     "noreply@projectjarvis.io",
							To:       []string{cfg.DataPipeline.AdminEmail},
						})
						dataPipeline.Notifier = &pipelineAlerterAdapter{alerter: pipelineAlerter}
					}

					dataPipeline.Start()
					server.DataPipeline = dataPipeline
					log.Printf("Data Pipeline started (bucket: %s, prefix: %s, run_hour_utc: %d)",
						cfg.DataPipeline.S3Bucket, cfg.DataPipeline.S3Prefix, cfg.DataPipeline.RunHourUTC)
				}
			}

			// Data Partner Ingestion workers (slicer, validator, drip orchestrator).
			// Each is a polled goroutine — see internal/worker/partner_*.go.
			// They start AFTER server.GlobalHub has been wired by SetMailingDB.
			var partnerSlicer *worker.PartnerSlicer
			var partnerDeferredSweeper *worker.PartnerDeferredSweeper
			var partnerValidator *worker.PartnerValidator
			{
				partnerS3 := server.GetPartnerIngestS3Client()
				partnerEnabled := partnerS3 != nil
				if !partnerEnabled {
					log.Println("[PartnerIngest] disabled — no partner-ingest S3 client wired")
				} else {
					partnerRegion := partnerS3.Region()
					awsCfg, awsErr := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(partnerRegion))
					if awsErr != nil {
						log.Printf("[PartnerIngest] aws config: %v — workers skipped", awsErr)
					} else {
						s3RawClient := s3.NewFromConfig(awsCfg)

						// Slicer: drains S3 NDJSON into partner_clean_queue with global suppression check.
						// The hub is NOT ready here: server.GlobalHub is built inside SetMailingDB, which
						// runs in a goroutine (~100 s). Capturing it now saw nil on every boot (2026-10-28:
						// five boots, every one "slicer will operate without suppression check"; a 153k-row
						// file landed with 0 drops while ~10% was suppressed). The slicer is therefore
						// started in the deferred wiring below, after mailingRoutesReady — and NOT started
						// at all if the hub never appears (fail closed: batches wait in 'received').
						// Slicer cost is per BATCH, and partners may post one record
						// per call, so throughput is bound by API-call count rather
						// than data volume. Env-tunable so the pool can be dialed
						// back without a deploy.
						slicerWorkers := 6
						if v := strings.TrimSpace(os.Getenv("PARTNER_SLICER_CONCURRENCY")); v != "" {
							if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 32 {
								slicerWorkers = n
							} else {
								log.Printf("[PartnerSlicer] ignoring PARTNER_SLICER_CONCURRENCY=%q (want 1-32)", v)
							}
						}
						partnerSlicer = worker.NewPartnerSlicer(mailingDB, s3RawClient, partnerS3.Bucket(), nil, worker.PartnerSlicerConfig{
							Concurrency: slicerWorkers,
						})
						server.SetPartnerSlicer(partnerSlicer)

						// Deferred-batch sweeper (audit 2026-12-01 defect 1): a batch
						// whose S3 object landed but whose index row did not is
						// recorded as deferred/<batch_id>.json by the doors; this
						// indexes it (PARTNER_DEFERRED_SWEEP=on) or only counts and
						// alerts (report, the default). Independent of the suppression
						// hub — it writes batch rows, the slicer still does the slicing.
						partnerDeferredSweeper = worker.NewPartnerDeferredSweeper(mailingDB,
							worker.S3DeferredStore{Client: s3RawClient, Bucket: partnerS3.Bucket()},
							notify.SlackChannelFromEnv("SLACK_PARTNER_INGEST_CHANNEL", "C0BC4HAEEBW"))
						partnerDeferredSweeper.Start()
						go func(ps *worker.PartnerSlicer) {
							select {
							case <-mailingRoutesReady:
							case <-time.After(20 * time.Minute):
								log.Printf("ERROR: [PartnerSlicer] NOT STARTED — suppression hub wiring timed out waiting for mailing route registration; partner batches wait in 'received' until next boot")
								return
							}
							hub, ok := server.GlobalHub.(*engine.GlobalSuppressionHub)
							if !ok || hub == nil {
								log.Printf("ERROR: [PartnerSlicer] NOT STARTED — server.GlobalHub is not a *GlobalSuppressionHub after route registration; refusing to slice without the suppression check")
								return
							}
							ps.SetSuppressionHub(worker.AdaptGlobalHub(hub))
							ps.Start()
							log.Printf("[PartnerSlicer] suppression hub wired (late pass) — slicer started")
						}(partnerSlicer)

						// Validator: drains pending_eo with EmailOversight.
						eoToken := cfg.DataPipeline.EOAPIToken
						if eoToken == "" {
							eoToken = os.Getenv("EO_API_TOKEN")
						}
						if eoToken == "" {
							log.Println("[PartnerValidator] WARNING: no EO API token — partner records will queue indefinitely until configured")
						} else {
							eoListID := cfg.DataPipeline.EOListID
							if eoListID <= 0 {
								eoListID = 1
							}
							eoConcurrency, eoConcSrc := worker.ResolveEOConcurrency(cfg.DataPipeline.EOConcurrency, os.Getenv("PARTNER_EO_CONCURRENCY"))
							log.Printf("[PartnerValidator] EO concurrency %d (%s, max %d)", eoConcurrency, eoConcSrc, worker.EOConcurrencyMax)
							eoClient := emailoversight.New(eoToken, eoListID, eoConcurrency)
							partnerValidator = worker.NewPartnerValidator(mailingDB, eoClient, worker.PartnerValidatorConfig{
								BatchSize:      500,
								Concurrency:    eoConcurrency,
								OrganizationID: "00000000-0000-0000-0000-000000000001",
							})
							partnerValidator.Start()
							server.SetPartnerValidator(partnerValidator)
						}
					}
				}
			}

			// EO CLEANING SERVICE drain worker (operator ask 2026-07-26):
			// validates ad-hoc mailing_eo_clean_jobs items via the SAME EO
			// transport as the PartnerValidator (worker.callEOValidation) and
			// lands verdicts in mailing_eo_validation. Independent of the
			// partner-ingest S3 wiring above — the token config is shared but
			// this worker runs even when partner ingest is disabled. Cost
			// controls: per-job daily_cap + global EO_CLEAN_DAILY_BUDGET
			// (default 100000/day). No boot burst (first drain one poll after
			// boot); distlock; heartbeat 'eo_clean_jobs'.
			// Kill: DISABLE_EO_CLEAN_JOBS=true.
			{
				eoCleanToken := cfg.DataPipeline.EOAPIToken
				if eoCleanToken == "" {
					eoCleanToken = os.Getenv("EO_API_TOKEN")
				}
				if eoCleanToken == "" {
					log.Println("[EOCleanJobs] disabled — no EO API token (data_pipeline.eo_api_token / EO_API_TOKEN); clean jobs will queue until configured")
				} else {
					eoCleanListID := cfg.DataPipeline.EOListID
					if eoCleanListID <= 0 {
						eoCleanListID = 1
					}
					eoCleanConcurrency := cfg.DataPipeline.EOConcurrency
					if eoCleanConcurrency <= 0 {
						eoCleanConcurrency = 10
					}
					eoCleanWorker := worker.NewEOCleanJobWorker(mailingDB, redisClient,
						emailoversight.New(eoCleanToken, eoCleanListID, eoCleanConcurrency),
						worker.EOCleanJobConfig{Concurrency: eoCleanConcurrency})
					go eoCleanWorker.Start(ctx)
					log.Printf("EO Clean Job worker started (poll 30s, budget env EO_CLEAN_DAILY_BUDGET; kill: DISABLE_EO_CLEAN_JOBS)")
				}
			}

			// Ensure workers stop on shutdown (H12). Order: consumers first (no
			// new opens/clicks folded), then the send workers, whose Stop waits
			// for in-flight sends and then drains the write-behind batchers
			// (send counts, subscriber received, send effects incl.
			// last_mailed_at). main waits on sendPathStopped before exiting.
			sendPathStopped = make(chan struct{})
			go func() {
				<-ctx.Done()
				if trackingConsumer != nil {
					trackingConsumer.Stop()
				}
				campaignScheduler.Stop()
				sendWorkerPool.Stop()
				close(sendPathStopped)
				offerSuppWorker.Stop()
				server.StopDeltaSyncWorker()
				if normalizer != nil {
					normalizer.Stop()
				}
				if dataPipeline != nil {
					dataPipeline.Stop()
				}
				if partnerSlicer != nil {
					partnerSlicer.Stop()
				}
				if partnerDeferredSweeper != nil {
					partnerDeferredSweeper.Stop()
				}
				if partnerValidator != nil {
					partnerValidator.Stop()
				}
				if orch := server.GetPartnerDripOrchestrator(); orch != nil {
					orch.Stop()
				}
				if redisClient != nil {
					redisClient.Close()
				}
			}()
		}
	}
	if mailingDB == nil {
		log.Println("Mailing Platform not configured (disabled or missing database_url)")
	}

	// Initialize Mailgun - always run if API key is configured
	if cfg.Mailgun.APIKey != "" && len(cfg.Mailgun.Domains) > 0 {
		log.Println("Initializing Mailgun integration...")

		mgClient := mailgun.NewClient(cfg.Mailgun)
		mgCollector := mailgun.NewCollector(mgClient, store, learningAgent, cfg.Polling)

		// Set Mailgun collector on server
		server.SetMailgunCollector(mgCollector)

		// Start Mailgun collector in background
		go mgCollector.Start(ctx)

		log.Printf("Mailgun integration started with %d domains", len(cfg.Mailgun.Domains))
	} else {
		log.Println("Mailgun integration not configured (missing API key or domains)")
	}

	// Initialize SES - always run if credentials are configured
	if cfg.SES.AccessKey != "" && cfg.SES.SecretKey != "" {
		log.Println("Initializing AWS SES integration...")

		sesClient, err := ses.NewClient(ctx, cfg.SES)
		if err != nil {
			log.Printf("Warning: Failed to initialize SES client: %v", err)
		} else {
			sesCollector := ses.NewCollector(sesClient, store, learningAgent, cfg.Polling)

			// Set SES collector on server
			server.SetSESCollector(sesCollector)

			// Start SES collector in background
			go sesCollector.Start(ctx)

			log.Printf("SES integration started with %d ISPs configured", len(cfg.SES.DefaultISPs()))
		}
	} else {
		log.Println("SES integration not configured (missing AWS credentials)")
	}

	// Initialize Ongage - campaign management platform
	var ongageClient *ongage.Client
	if cfg.Ongage.Enabled && cfg.Ongage.BaseURL != "" && cfg.Ongage.Username != "" {
		log.Println("Initializing Ongage integration...")

		ongageConfig := ongage.Config{
			BaseURL:     cfg.Ongage.BaseURL,
			Username:    cfg.Ongage.Username,
			Password:    cfg.Ongage.Password,
			AccountCode: cfg.Ongage.AccountCode,
			ListID:      cfg.Ongage.ListID,
		}
		ongageClient = ongage.NewClient(ongageConfig)

		// Calculate fetch interval (use polling interval or default to 2 minutes)
		fetchInterval := time.Duration(cfg.Polling.IntervalSeconds) * time.Second
		if fetchInterval < 2*time.Minute {
			fetchInterval = 2 * time.Minute
		}

		ongageCollector := ongage.NewCollector(ongageClient, fetchInterval, cfg.Ongage.LookbackDays)

		// Configure S3-backed persistence for Contact Activity volume data.
		// The once-daily report takes 15-30 min; S3 ensures results survive restarts.
		ongageS3Bucket := os.Getenv("ONGAGE_S3_BUCKET")
		if ongageS3Bucket == "" {
			ongageS3Bucket = "ignite-ongage-reports"
		}
		s3Region := cfg.Storage.AWSRegion
		if s3Region == "" {
			s3Region = "us-east-1"
		}
		s3VolCache, s3Err := ongage.NewS3VolumeCache(ctx, ongageS3Bucket, s3Region)
		if s3Err != nil {
			log.Printf("Warning: S3 volume cache init failed (Contact Activity results won't persist across restarts): %v", s3Err)
		} else {
			ongageCollector.SetS3Cache(s3VolCache)
			log.Printf("S3 volume cache configured (bucket: %s, region: %s)", ongageS3Bucket, s3Region)
		}

		// Set Ongage collector on server
		server.SetOngageCollector(ongageCollector)

		// Start Ongage collector in background
		ongageCollector.Start()

		log.Printf("Ongage integration started with %d days lookback", cfg.Ongage.LookbackDays)
	} else {
		log.Println("Ongage integration not configured (missing credentials or disabled)")
	}

	// Initialize Everflow - revenue tracking integration
	var efCollector *everflow.Collector
	if cfg.Everflow.Enabled && cfg.Everflow.APIKey != "" && len(cfg.Everflow.AffiliateIDs) > 0 {
		log.Println("Initializing Everflow integration...")

		efConfig := everflow.Config{
			APIKey:       cfg.Everflow.APIKey,
			BaseURL:      cfg.Everflow.BaseURL,
			TimezoneID:   cfg.Everflow.TimezoneID,
			CurrencyID:   cfg.Everflow.CurrencyID,
			Enabled:      cfg.Everflow.Enabled,
			AffiliateIDs: cfg.Everflow.AffiliateIDs,
		}
		efClient := everflow.NewClient(efConfig)

		// Calculate fetch interval (use polling interval or default to 5 minutes)
		fetchInterval := time.Duration(cfg.Polling.IntervalSeconds) * time.Second
		if fetchInterval < 5*time.Minute {
			fetchInterval = 5 * time.Minute
		}

		efCollector = everflow.NewCollector(efClient, fetchInterval, cfg.Everflow.LookbackDays)

		// Set up campaign enricher if Ongage is configured
		if ongageClient != nil {
			campaignEnricher := everflow.NewCampaignEnricher(ongageClient)
			// Also set the Ongage collector to access pre-fetched stats
			if ongageCollector := server.GetOngageCollector(); ongageCollector != nil {
				campaignEnricher.SetOngageCollector(ongageCollector)
			}
			efCollector.SetCampaignEnricher(campaignEnricher)
			log.Println("Everflow campaign enricher configured with Ongage integration")
		}

		// Set up cost calculator if ESP contracts are configured
		log.Printf("DEBUG: ESP contracts in config: %d", len(cfg.ESPContracts))
		if len(cfg.ESPContracts) > 0 {
			contracts := make([]everflow.ESPContractInfo, 0, len(cfg.ESPContracts))
			for i, c := range cfg.ESPContracts {
				log.Printf("DEBUG: Contract %d: Name=%q, Enabled=%v, Monthly=%d, Fee=%.2f",
					i, c.ESPName, c.Enabled, c.MonthlyIncluded, c.MonthlyFee)
				if c.Enabled {
					contracts = append(contracts, everflow.ESPContractInfo{
						ESPName:            c.ESPName,
						MonthlyIncluded:    c.MonthlyIncluded,
						MonthlyFee:         c.MonthlyFee,
						OverageRatePer1000: c.OverageRatePer1000,
					})
					log.Printf("ESP Contract loaded: %s - %d emails/mo for $%.2f, overage $%.4f/1000",
						c.ESPName, c.MonthlyIncluded, c.MonthlyFee, c.OverageRatePer1000)
				}
			}
			if len(contracts) > 0 {
				costCalculator := everflow.NewCostCalculator(contracts)
				efCollector.SetCostCalculator(costCalculator)
				log.Printf("ESP cost calculator initialized with %d contract(s)", len(contracts))
			}
		} else {
			log.Println("DEBUG: No ESP contracts found in config")
		}

		// Set Everflow collector on server
		server.SetEverflowCollector(efCollector)

		// Start Everflow collector in background
		efCollector.Start()

		// Start Network Intelligence Collector (network-wide data, no affiliate filter)
		// This background worker continuously processes the entire Everflow network
		// to build audience profiles and AI recommendations for campaign creation
		networkIntelInterval := 15 * time.Minute
		if fetchInterval > networkIntelInterval {
			networkIntelInterval = fetchInterval
		}
		networkIntelCollector := everflow.NewNetworkIntelligenceCollector(efClient, networkIntelInterval)
		networkIntelCollector.Start()
		server.SetNetworkIntelligenceCollector(networkIntelCollector)
		log.Println("Network Intelligence Collector started (network-wide offer analytics + audience profiling)")

		log.Printf("Everflow integration started with %d affiliate(s) and %d days lookback",
			len(cfg.Everflow.AffiliateIDs), cfg.Everflow.LookbackDays)
	} else {
		log.Println("Everflow integration not configured (missing API key, affiliates, or disabled)")
	}

	// Create enrichment service if both Everflow and Ongage are configured
	if efCollector != nil {
		enrichmentService := everflow.NewEnrichmentService(efCollector, ongageClient)
		// Set Ongage collector for accessing cached campaign stats
		if ongageCollector := server.GetOngageCollector(); ongageCollector != nil {
			enrichmentService.SetOngageCollector(ongageCollector)
		}
		server.SetEnrichmentService(enrichmentService)
		log.Println("Everflow enrichment service initialized (Ongage linked:", ongageClient != nil, ")")
	}

	// Initialize Knowledge Base for the AI agent
	// Check for S3 storage configuration (preferred) or fall back to local
	var knowledgeBase *agent.KnowledgeBase

	s3Bucket := os.Getenv("JARVIS_S3_BUCKET")
	s3Prefix := os.Getenv("JARVIS_S3_PREFIX")
	s3EncKey := os.Getenv("JARVIS_S3_ENCRYPTION_KEY") // Base64-encoded 32-byte AES-256 key
	useAWSOnly := os.Getenv("JARVIS_USE_AWS_ONLY") == "true"

	// Use S3 bucket from config if available
	if s3Bucket == "" && cfg.Storage.S3Bucket != "" {
		s3Bucket = cfg.Storage.S3Bucket
	}

	if s3Bucket != "" {
		// Use S3 storage for knowledge base (keeps data on AWS)
		if s3Prefix == "" {
			s3Prefix = "ignite/knowledge/"
		}

		kbConfig := agent.KnowledgeBaseConfig{
			LocalPath:       "data/knowledge_base.json", // Fallback
			S3Bucket:        s3Bucket,
			S3Prefix:        s3Prefix,
			S3Region:        cfg.Storage.AWSRegion,
			S3EncryptionKey: s3EncKey,
			S3Compress:      true,
		}

		knowledgeBase = agent.NewKnowledgeBaseWithConfig(kbConfig)
		log.Printf("Knowledge Base initialized with S3 storage: s3://%s/%s", s3Bucket, s3Prefix)
	} else {
		// Fall back to local file storage
		knowledgeBasePath := "data/knowledge_base.json"
		knowledgeBase = agent.NewKnowledgeBase(knowledgeBasePath)
		log.Println("Knowledge Base initialized with local file storage")
	}

	// Determine which AI backend to use
	// Priority: IGNITE_USE_AWS_ONLY -> OpenAI (if configured)
	var openaiAgent *agent.OpenAIAgent
	var bedrockAgent *agent.BedrockAgent

	if useAWSOnly {
		// Use AWS Bedrock (data stays on AWS)
		log.Println("Initializing AWS Bedrock agent (AWS-only mode)...")
		var err error
		bedrockAgent, err = agent.NewBedrockAgent("", learningAgent, knowledgeBase)
		if err != nil {
			log.Printf("Warning: Failed to initialize Bedrock agent: %v", err)
		} else {
			log.Printf("AWS Bedrock agent initialized (model: %s, region: %s)",
				bedrockAgent.GetModelID(), bedrockAgent.GetRegion())
		}
	} else if cfg.OpenAI.Enabled && cfg.OpenAI.APIKey != "" {
		// Use OpenAI
		openaiAgent = agent.NewOpenAIAgent(cfg.OpenAI.APIKey, cfg.OpenAI.Model, learningAgent, knowledgeBase)
		server.SetOpenAIAgent(openaiAgent)
		log.Printf("OpenAI conversational agent initialized (model: %s)", cfg.OpenAI.Model)
	} else {
		log.Println("No AI agent configured - using keyword-based chat fallback")
	}

	// Start hourly learning cycle in background (if any AI agent is configured)
	if openaiAgent != nil || bedrockAgent != nil {
		go func() {
			// Wait for initial data collection
			time.Sleep(30 * time.Second)

			// Run initial learning cycle
			log.Println("Knowledge Base: Running initial learning cycle...")
			if err := knowledgeBase.RunLearningCycle(ctx, learningAgent); err != nil {
				log.Printf("Knowledge Base: Initial learning cycle error: %v", err)
			}
			if err := knowledgeBase.Save(); err != nil {
				log.Printf("Knowledge Base: Save error: %v", err)
			}

			// Run hourly learning cycles
			ticker := time.NewTicker(1 * time.Hour)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					// Save before shutdown
					knowledgeBase.Save()
					return
				case <-ticker.C:
					log.Println("Knowledge Base: Running hourly learning cycle...")
					if err := knowledgeBase.RunLearningCycle(ctx, learningAgent); err != nil {
						log.Printf("Knowledge Base: Learning cycle error: %v", err)
					}
					if err := knowledgeBase.Save(); err != nil {
						log.Printf("Knowledge Base: Save error: %v", err)
					}
				}
			}
		}()

		// Start the Agentic Self-Learning Loop
		if s3Bucket != "" && useAWSOnly {
			// Use full AWS configuration
			loopConfig := agent.AgenticLoopConfig{
				S3Bucket:            s3Bucket,
				S3Prefix:            s3Prefix,
				S3Region:            cfg.Storage.AWSRegion,
				S3EncryptionKey:     s3EncKey,
				S3Compress:          true,
				UseAWSOnly:          true,
				LearningInterval:    5 * time.Minute,
				OptimizationEnabled: true,
			}
			agenticLoop, err := agent.NewAgenticLoopWithConfig(server.GetMailingDB(), knowledgeBase, learningAgent, loopConfig)
			if err != nil {
				log.Printf("Warning: Failed to create agentic loop with full config: %v", err)
			} else {
				if bedrockAgent != nil {
					agenticLoop.SetBedrockAgent(bedrockAgent)
				}
				agenticLoop.Start()
				server.SetAgenticLoop(agenticLoop)
				log.Println("Agentic self-learning loop started (AWS-only mode, S3 storage)")
			}
		} else {
			// Use basic configuration with OpenAI
			agenticLoop := agent.NewAgenticLoop(server.GetMailingDB(), knowledgeBase, openaiAgent)
			agenticLoop.Start()
			server.SetAgenticLoop(agenticLoop)
			log.Println("Agentic self-learning loop started (5-minute intervals)")
		}
	}

	// Initialize Data Injections monitoring (Azure Table Storage + Snowflake + Ongage Imports)
	var azureCollector *azure.Collector
	var snowflakeCollector *snowflake.Collector

	// Initialize Azure Table Storage collector if configured
	if cfg.Azure.Enabled && cfg.Azure.ConnectionString != "" {
		log.Println("Initializing Azure Table Storage integration...")

		azureCfg := azure.Config{
			ConnectionString:  cfg.Azure.ConnectionString,
			TableName:         cfg.Azure.TableName,
			GapThresholdHours: cfg.Azure.GapThresholdHours,
			Enabled:           cfg.Azure.Enabled,
		}

		azureClient, err := azure.NewClient(azureCfg)
		if err != nil {
			log.Printf("Warning: Failed to initialize Azure client: %v", err)
		} else {
			azureCollector = azure.NewCollector(azureClient, azureCfg)
			go azureCollector.Start(ctx)
			log.Printf("Azure Table Storage integration started (table: %s)", cfg.Azure.TableName)

			// Wire volume providers into Everflow data-partner analytics.
			if efCollector != nil {
				oc := server.GetOngageCollector() // may be nil if Ongage not configured
				ac := azureCollector              // capture for closure

				// 1. Per-data-set volume provider (for direct lookup by code)
				efCollector.SetVolumeProvider(func() map[string]int64 {
					if oc != nil {
						if ongageSends := oc.GetListSendsByDataSetCode(); len(ongageSends) > 0 {
							return ongageSends
						}
					}
					// Fall back to Azure injection RecordCount
					metrics := ac.GetDataSetMetrics()
					result := make(map[string]int64, len(metrics))
					for _, m := range metrics {
						result[m.DataSetCode] = m.RecordCount
					}
					return result
				})

				// 2. Date-range-aware total sends (fresh Ongage query for the exact date window)
				if oc != nil {
					efCollector.SetTotalSendsForDateRange(func(ctx context.Context, from, to time.Time) int64 {
						return oc.GetTotalSendsForDateRange(ctx, from, to)
					})
				}

				// 3. Date-range-aware sub2 entity report (clicks by data partner)
				// The collector fetches this directly via its own client (c.client).
				efCollector.SetSub2ReportForDateRange(func(ctx context.Context, from, to time.Time) *everflow.EntityReportResponse {
					report, err := efCollector.FetchSub2ReportForRange(ctx, from, to)
					if err != nil {
						log.Printf("Everflow: Failed to fetch sub2 report for %s to %s: %v",
							from.Format("2006-01-02"), to.Format("2006-01-02"), err)
						return nil
					}
					return report
				})

				// 4. Date-range-aware per-DS volume provider
				if oc != nil {
					efCollector.SetVolumeProviderForDateRange(func(ctx context.Context, from, to time.Time) map[string]int64 {
						return oc.GetListSendsByDataSetCodeForDateRange(ctx, from, to)
					})
				}

				log.Println("Volume providers wired: per-DS + total sends + sub2 clicks + volume-for-date (all date-aware)")
			}
		}
	} else {
		log.Println("Azure Table Storage integration not configured (disabled or missing connection string)")
	}

	// Initialize Snowflake collector if configured
	if cfg.Snowflake.Enabled && (cfg.Snowflake.User != "" || cfg.Snowflake.ConnectionString != "") {
		log.Println("Initializing Snowflake integration...")

		snowflakeCfg := snowflake.Config{
			Account:   cfg.Snowflake.Account,
			User:      cfg.Snowflake.User,
			Password:  cfg.Snowflake.Password,
			Database:  cfg.Snowflake.Database,
			Schema:    cfg.Snowflake.Schema,
			Warehouse: cfg.Snowflake.Warehouse,
			Enabled:   cfg.Snowflake.Enabled,
		}

		// If using connection string, parse it
		if cfg.Snowflake.ConnectionString != "" {
			parsedCfg := snowflake.ParseConnectionString(cfg.Snowflake.ConnectionString)
			if snowflakeCfg.Account == "" {
				snowflakeCfg.Account = parsedCfg.Account
			}
			if snowflakeCfg.User == "" {
				snowflakeCfg.User = parsedCfg.User
			}
			if snowflakeCfg.Password == "" {
				snowflakeCfg.Password = parsedCfg.Password
			}
			if snowflakeCfg.Database == "" {
				snowflakeCfg.Database = parsedCfg.Database
			}
			if snowflakeCfg.Schema == "" {
				snowflakeCfg.Schema = parsedCfg.Schema
			}
		}

		snowflakeClient, err := snowflake.NewClient(snowflakeCfg)
		if err != nil {
			log.Printf("Warning: Failed to initialize Snowflake client: %v", err)
		} else {
			snowflakeCollector = snowflake.NewCollector(snowflakeClient, snowflakeCfg)
			go snowflakeCollector.Start(ctx)
			log.Printf("Snowflake integration started (database: %s.%s)", snowflakeCfg.Database, snowflakeCfg.Schema)
		}
	} else {
		log.Println("Snowflake integration not configured (disabled or missing credentials)")
	}

	// Initialize Data Injections service if any data source is available
	// This service monitors partner data flow: Ingestion (Azure) -> Validation (Snowflake) -> Import (Ongage)
	// Track data injections service for Kanban
	var dataInjectionsService *datainjections.Service
	if azureCollector != nil || snowflakeCollector != nil || ongageClient != nil {
		log.Println("Initializing Data Injections monitoring service...")

		dataInjectionsService = datainjections.NewService(azureCollector, snowflakeCollector, ongageClient)
		go dataInjectionsService.Start(ctx)
		server.SetDataInjectionsService(dataInjectionsService)

		log.Printf("Data Injections service started (Azure: %v, Snowflake: %v, Ongage: %v)",
			azureCollector != nil, snowflakeCollector != nil, ongageClient != nil)
	} else {
		log.Println("Data Injections service not initialized (no data sources configured)")
	}

	// Initialize Kanban task management
	if cfg.Kanban.Enabled || cfg.Storage.DynamoDBTable != "" {
		log.Println("Initializing Kanban task management...")

		// Use Kanban-specific table or fallback to storage table
		tableName := cfg.Kanban.DynamoDBTable
		if tableName == "" {
			tableName = cfg.Storage.DynamoDBTable
		}

		if tableName != "" {
			kanbanClient, err := kanban.NewClient(ctx, tableName, cfg.Storage.AWSRegion, cfg.Storage.AWSProfile)
			if err != nil {
				log.Printf("Warning: Failed to initialize Kanban client: %v", err)
			} else {
				// Create Kanban config
				kanbanConfig := kanban.Config{
					Enabled:           true,
					MaxActiveTasks:    cfg.Kanban.MaxActiveTasks,
					MaxNewTasksPerRun: cfg.Kanban.MaxNewTasksPerRun,
					AIRunInterval:     time.Duration(cfg.Kanban.AIRunIntervalMins) * time.Minute,
				}
				if kanbanConfig.MaxActiveTasks == 0 {
					kanbanConfig.MaxActiveTasks = 20
				}
				if kanbanConfig.MaxNewTasksPerRun == 0 {
					kanbanConfig.MaxNewTasksPerRun = 3
				}
				if kanbanConfig.AIRunInterval == 0 {
					kanbanConfig.AIRunInterval = 1 * time.Hour
				}

				// Create services
				kanbanService := kanban.NewService(kanbanClient, kanbanConfig)
				server.SetKanbanService(kanbanService)

				// Create AI analyzer with collectors
				collectors := &kanban.CollectorSet{
					SparkPost:      spCollector,
					Everflow:       efCollector,
					DataInjections: dataInjectionsService,
				}
				kanbanAIAnalyzer := kanban.NewAIAnalyzer(kanbanService, collectors, kanbanConfig)
				server.SetKanbanAIAnalyzer(kanbanAIAnalyzer)

				// Create archival service
				kanbanArchival := kanban.NewArchivalService(kanbanClient, kanbanService)
				server.SetKanbanArchival(kanbanArchival)

				// Start scheduler (AI analysis, weekly cleanup, monthly reports)
				kanbanScheduler := kanban.NewScheduler(kanbanAIAnalyzer, kanbanArchival, kanbanConfig)
				go kanbanScheduler.Start(ctx)

				// Start service
				go kanbanService.Start(ctx)

				log.Println("Kanban task management started")
			}
		} else {
			log.Println("Kanban not initialized (no DynamoDB table configured)")
		}
	}

	// Initialize Revenue Model Service for financial dashboard
	if cfg.RevenueModel.Enabled {
		revenueModelService := financial.NewRevenueModelService(&cfg.RevenueModel, cfg.ESPContracts)
		if efCollector != nil {
			revenueModelService.SetEverflowCollector(efCollector)
		}
		server.SetRevenueModelService(revenueModelService)
		log.Println("Revenue model service initialized for financial dashboard")
	}

	// Initialize Intelligence Service for AI-powered learning
	intelligenceService := intelligence.NewService(
		server.GetOngageCollector(),
		efCollector,
		store,
		cfg.Storage.S3Bucket,
		"intelligence",
	)
	intelligenceService.Start()
	server.SetIntelligenceService(intelligenceService)
	log.Println("Intelligence service initialized with continuous learning")

	// Setup graceful shutdown
	done := make(chan os.Signal, 1)
	signal.Notify(done, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	log.Println("All services initialized — server is ready")

	<-done
	log.Println("Shutting down...")

	// Cancel background tasks
	cancel()

	// Stop the Kafka event backbone (consumers, flag pollers, then flush+close
	// the producer taps). Safe no-op on a nil/dark handle.
	eventBus.Stop()

	// Wait for the send path to stop: workers finish their in-flight sends,
	// then the write-behind batchers drain. Without this wait main returned
	// while the drain was still running and the last ~1 s of side effects
	// (message_log, 'sent' events, last_mailed_at) died with the process.
	// Bounded so a wedged worker cannot hold the task past ECS stopTimeout
	// (120 s, deploy/prepare_task_definition.py).
	if sendPathStopped != nil {
		select {
		case <-sendPathStopped:
			log.Println("Send path stopped and drained")
		case <-time.After(85 * time.Second):
			log.Println("WARNING: send path did not stop within 85s — continuing shutdown")
		}
	}

	// Drain buffered SES webhook events before the task dies. SNS has already
	// been told 200 for these, and the subscription has no dead-letter queue,
	// so anything still in the buffer at exit is unrecoverable.
	api.ShutdownSESIngest()

	// Then flush pending counter deltas — ingest first so anything it persists
	// during the drain is folded in before the batcher stops.
	api.ShutdownSESEngagement()

	// Flush any buffered analytics events to the lake (no-op when disabled).
	analytics.Shutdown()

	// Graceful shutdown with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	log.Println("Server stopped")
}

// seedProcessDefaultOrgID configures the process-wide fallback organization id
// used by api.GetOrgIDFromRequest when no other source supplies one. This
// guards every read endpoint that scopes by organization_id from silently
// returning empty results when an auth context fails to hydrate transiently.
//
// Resolution order:
//  1. Explicit DEFAULT_ORG_ID environment variable, if set.
//  2. Auto-discovery: if exactly one organization exists in the `organizations`
//     table, use it. (Production is single-tenant — James Ventures Corp.)
//
// Logs every outcome so the operational team can confirm what was wired.
func seedProcessDefaultOrgID(db *sql.DB) {
	if envID := os.Getenv("DEFAULT_ORG_ID"); envID != "" {
		if id, err := uuid.Parse(envID); err == nil {
			api.SetProcessDefaultOrgID(id)
			log.Printf("[OrgContext] process default org_id set from DEFAULT_ORG_ID env: %s", id)
			return
		}
		log.Printf("[OrgContext] DEFAULT_ORG_ID env set but unparseable: %q", envID)
	}

	probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var count int
	if err := db.QueryRowContext(probeCtx, `SELECT COUNT(*) FROM organizations`).Scan(&count); err != nil {
		log.Printf("[OrgContext] could not probe organizations table for single-tenant default: %v", err)
		return
	}
	if count != 1 {
		log.Printf("[OrgContext] organizations table has %d rows; auto-default skipped (set DEFAULT_ORG_ID env to override)", count)
		return
	}

	var idStr string
	if err := db.QueryRowContext(probeCtx, `SELECT id::text FROM organizations LIMIT 1`).Scan(&idStr); err != nil {
		log.Printf("[OrgContext] failed to read single-tenant org id: %v", err)
		return
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		log.Printf("[OrgContext] single-tenant org id %q failed to parse: %v", idStr, err)
		return
	}
	api.SetProcessDefaultOrgID(id)
	log.Printf("[OrgContext] process default org_id auto-discovered (single tenant): %s", id)
}

// criticalSendPathDDL is schema the send path cannot run without: the send
// workers' claim SQL and the wave dispatcher reference these objects
// UNCONDITIONALLY (not behind any env kill switch), so the binary must never
// come up ahead of them. Applied synchronously at boot, BEFORE any worker
// starts, by ensureSendPathSchema — the deep fix for the 2026-06-10 outage,
// where the new binary went live while these two statements sat unexecuted
// at the back of the migration slice behind a lock storm (AAR action item 4).
// Statements must be idempotent; with the migrationSkipProbe fast path they
// cost ~1ms on every boot after the first.
var criticalSendPathDDL = []struct {
	name string
	sql  string
}{
	// Click-funnel node attribution (moved here 2026-08-02 after an incident).
	// JourneyClickDripSender.ensureShadowCampaign writes these columns on every
	// reminder, so they must exist before the journey executor starts. They were
	// originally in runStartupMigrations, whose 5s statement budget INCLUDES the
	// ACCESS EXCLUSIVE lock wait on mailing_campaigns — under active sending the
	// lock was contended, the ALTER logged "TIMEOUT (skipped — will retry next
	// boot)", and the new binary went live referencing a column that did not
	// exist, failing every click-drip touch. Here they get lock_timeout 8s /
	// statement_timeout 20s / 3 attempts with backoff, applied before any worker.
	// The sender ALSO degrades to an un-stamped INSERT if they are still absent,
	// so attribution can never again take the send path down.
	{"alter_campaigns_add_journey_key", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS journey_key TEXT`},
	{"alter_campaigns_add_journey_offer_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS journey_offer_id TEXT`},
	{"create_content_snapshots", `CREATE TABLE IF NOT EXISTS mailing_content_snapshots (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		content_hash TEXT NOT NULL UNIQUE,
		campaign_id UUID,
		wave_id UUID,
		html_content TEXT NOT NULL,
		plain_content TEXT NOT NULL DEFAULT '',
		content_locked BOOLEAN NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	{"add_queue_content_snapshot_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS content_snapshot_id UUID`},
	// Snapshot swap + reuse clock (2026-12-01, operator ruling item 16):
	// superseded_by redirects every queue row pointing at a snapshot to a
	// corrected one (worker/content_snapshot.go resolveSnapshotRedirect);
	// last_used_at is the retention clock bumped on hash reuse so the 30-day
	// cleanup can't delete a snapshot a just-enqueued wave points at. Both are
	// nullable/no-default on a ~7k-row table (catalog-only). The send path
	// DEGRADES if they are absent (redirect lookup soft-fails to the original
	// snapshot; reuse touch is skipped) — they are here so they land first.
	{"add_content_snapshots_superseded_by", `ALTER TABLE mailing_content_snapshots ADD COLUMN IF NOT EXISTS superseded_by UUID`},
	{"add_content_snapshots_last_used_at", `ALTER TABLE mailing_content_snapshots ADD COLUMN IF NOT EXISTS last_used_at TIMESTAMPTZ`},
	// Per-vertical partner-drip follow-up ladders (operator 2026-06-11):
	// NULL vertical = the shared/global fallback chain.
	{"add_followup_creatives_vertical", `ALTER TABLE partner_drip_followup_creatives ADD COLUMN IF NOT EXISTS vertical TEXT`},
	// Per-touch offer override (operator 2026-07-08): a nullable offer_id on each
	// follow-up touch row lets one vertical mail a DIFFERENT offer per touch. When
	// set, the orchestrator stamps THIS offer as the deploy payload's OfferID so
	// the per-touch offer's DNM/offer-suppression is scrubbed (a compliance
	// requirement — each touch must scrub its own offer, not the dataset's). The
	// orchestrator reads offer_id in resolveFollowupCreative UNCONDITIONALLY, so
	// the column must exist before the drip worker's first tick → criticalSendPathDDL.
	// NULL = fall back to the dataset's offer_id exactly as before (no change).
	{"add_followup_creatives_offer_id", `ALTER TABLE partner_drip_followup_creatives ADD COLUMN IF NOT EXISTS offer_id UUID`},
	// yahoo_family lane (operator 2026-09-07): a drip touch may point at an
	// APPROVED Creative Studio newsletter instead of a file on disk. Read
	// unconditionally by resolveCreative / resolveFollowupCreative → critical.
	{"sep07_drip_creatives_creative_id", `ALTER TABLE partner_drip_creatives ADD COLUMN IF NOT EXISTS creative_id UUID`},
	{"sep07_followup_creatives_creative_id", `ALTER TABLE partner_drip_followup_creatives ADD COLUMN IF NOT EXISTS creative_id UUID`},
	// The original PK (brand, touch_number) blocks per-vertical rows; replace
	// with a vertical-aware unique index ('' = the NULL/global chain).
	{"drop_followup_creatives_pk", `ALTER TABLE partner_drip_followup_creatives DROP CONSTRAINT IF EXISTS partner_drip_followup_creatives_pkey`},
	{"followup_creatives_vertical_uq", `CREATE UNIQUE INDEX IF NOT EXISTS partner_drip_followup_creatives_uq ON partner_drip_followup_creatives (brand, touch_number, COALESCE(vertical,''))`},
	// routing_mode distinguishes the KumoMTA HTTP injector from the PMTA HTTP
	// bridge for vendor_type='pmta' profiles. ProfileBasedSender reads it
	// UNCONDITIONALLY per send, so the column must exist before any worker starts.
	{"add_profile_routing_mode", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS routing_mode TEXT`},
	// ---- Funnel traffic source (affid), 2026-08-04 ----
	// JourneyEventsBridge's INSERT lists affid UNCONDITIONALLY, and the
	// JourneyAbandonDetector's sweep selects it — so the binary must not come
	// up ahead of these. Both tables are tiny (~4.4k / ~2.4k rows) and cold, so
	// the ALTER is instant; the reason they are HERE rather than in the 5s
	// migration slice is the failure MODE, not the size: if the ALTER were
	// skipped on a lock wait, every funnel beacon would 500 and we would lose
	// the entire journey feed silently — the same shape as the 2026-08-02
	// click-drip incident above.
	{"aug04_journey_events_affid", `ALTER TABLE mailing_journey_events ADD COLUMN IF NOT EXISTS affid VARCHAR(64) NOT NULL DEFAULT ''`},
	{"aug04_abandon_state_affid", `ALTER TABLE mailing_journey_abandon_state ADD COLUMN IF NOT EXISTS affid VARCHAR(64) NOT NULL DEFAULT ''`},
	// ---- Kafka send-queue ledger (migration 050, SK-4) ----
	// Additive: NEW table only — no existing table is altered. It sits on the
	// send path (the QueueWriterConsumer's optional ledger record + the
	// LedgerReconciler scan reference it), so per migration 050's note it lives
	// in criticalSendPathDDL: schema must land BEFORE the binary that references
	// it. All statements are idempotent (IF NOT EXISTS), ~1ms after first boot.
	// Ships DARK: nothing writes here unless KAFKA_SEND_QUEUE_* routing is on.
	{"create_send_ledger", `CREATE TABLE IF NOT EXISTS mailing_send_ledger (
		idempotency_key UUID PRIMARY KEY,
		campaign_id     UUID,
		subscriber_id   UUID,
		wave_id         UUID,
		status          TEXT NOT NULL DEFAULT 'claimed',
		message_id      TEXT,
		worker_id       TEXT,
		attempts        INT  NOT NULL DEFAULT 0,
		claimed_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
		sent_at         TIMESTAMPTZ
	)`},
	{"add_send_ledger_command", `ALTER TABLE mailing_send_ledger ADD COLUMN IF NOT EXISTS command JSONB`},
	{"idx_send_ledger_claimed", `CREATE INDEX IF NOT EXISTS idx_send_ledger_claimed ON mailing_send_ledger (status, claimed_at) WHERE status='claimed'`},
	{"idx_send_ledger_redrive", `CREATE INDEX IF NOT EXISTS idx_send_ledger_redrive ON mailing_send_ledger (status, claimed_at) WHERE status IN ('claimed','failed','requeued')`},
	// ---- end Kafka send-queue ledger ----
	// NOT send-path, but here for the SAME ordering guarantee: cpmDealSelect
	// references d.end_date UNCONDITIONALLY, so the column must exist before the
	// binary serves the CPM planner (in runStartupMigrations it applied in a
	// background goroutine AFTER serving began → deploy-window 500s). Tiny,
	// idempotent, NULL-tolerant read (sql.NullTime).
	{"add_cpm_deals_end_date", `ALTER TABLE mailing_cpm_deals ADD COLUMN IF NOT EXISTS end_date DATE`},
	// ---- Attribution stamping (Offer Alignment PART A, 2026-07-07) ----
	// The wave dispatcher's queue-enqueue INSERTs and the send worker's
	// sent-event INSERT reference mailing_campaigns.{offer_id,creative_id,
	// subject_line_id} via scalar subqueries UNCONDITIONALLY (not behind any
	// kill switch), so these columns must exist before any worker starts.
	// offer_key/attribution_source ride along: the deploy-time stamp
	// (stampCampaignAttribution) writes them as soon as the API serves.
	// The dim tables the stamp UPSERTs into live in runStartupMigrations —
	// the stamp is log-and-continue, so the background slice is safe there.
	{"add_campaigns_offer_key", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS offer_key TEXT`},
	{"add_campaigns_creative_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS creative_id UUID`},
	{"add_campaigns_subject_line_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS subject_line_id UUID`},
	{"add_campaigns_attribution_source", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS attribution_source TEXT`},
	// The columns below PRE-EXIST in prod (added long ago via
	// runStartupMigrations, main.go add_campaigns_offer_id / add_queue_* /
	// add_tracking_* entries) but are ALSO referenced unconditionally by the
	// same enqueue/sent-event SQL. Duplicating them here is a no-op on prod
	// (skip-probe sees them) and closes the fresh-DB/DR boot race where a
	// worker could enqueue before the background migration goroutine lands
	// them. Keep both copies — the background entries backfill older paths.
	{"add_campaigns_offer_id_critical", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS offer_id UUID`},
	{"add_queue_offer_id_critical", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS offer_id UUID`},
	{"add_queue_creative_id_critical", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS creative_id UUID`},
	{"add_queue_subject_line_id_critical", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS subject_line_id UUID`},
	{"add_tracking_offer_id_critical", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS offer_id UUID`},
	{"add_tracking_creative_id_critical", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS creative_id UUID`},
	{"add_tracking_subject_line_id_critical", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS subject_line_id UUID`},
	// ---- Message-level partner-dataset attribution (REQ-034, 2026-07-13) ----
	// markSent's message-log INSERT and 'sent'-event INSERT reference
	// partner_dataset_id UNCONDITIONALLY — the DISABLE_MESSAGE_DATASET_STAMP
	// kill switch nulls the stamped VALUE, not the column reference — so both
	// columns must exist before any send worker starts (the 2026-06-10 rule).
	// Nullable, no default → metadata-only ADD COLUMN on the ~13M-row message
	// log (no rewrite). mailing_tracking_events is a partitioned parent: same
	// brief parent+partition lock the offer_id stamp entries above already
	// take through this path (8s lock_timeout, 3 retries).
	{"add_message_log_partner_dataset_id", `ALTER TABLE mailing_message_log ADD COLUMN IF NOT EXISTS partner_dataset_id UUID`},
	{"add_tracking_partner_dataset_id_critical", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS partner_dataset_id UUID`},
	// The send workers' claim SELECT (claimISPForOne) reads
	// camp.partner_dataset_id UNCONDITIONALLY to seed the campaign-level
	// stamp. The column PRE-EXISTS in prod (dp_add_campaign_partner_dataset_id
	// in runStartupMigrations, which runs in a background goroutine AFTER
	// workers start) — duplicated here on the add_campaigns_offer_id_critical
	// precedent to close the fresh-DB/DR boot race where a claim would error
	// (and sending stall) until the background slice lands it. No-op on prod.
	{"add_campaigns_partner_dataset_id_critical", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS partner_dataset_id UUID`},
	// ---- bounce_type widen (Empire flooring diagnosis F6, 2026-08-06) ----
	// SES DeliveryDelay.DelayType values (e.g. TransientCommunicationFailure,
	// 29 chars) overflow varchar(20), erroring the tracking-events INSERT and
	// dropping the deferral event from BOTH PG and the lake (persistSESEvent
	// returns before the lake emit on error). Not send-path-critical, but the
	// widen needs an ACCESS EXCLUSIVE on the hot partitioned parent — only
	// this slice's 8s lock_timeout / 20s statement_timeout / 3 retries can
	// land it (the 5s runner budget cannot). The DO guard makes every
	// post-application boot a pure catalog read: no lock is ever re-taken.
	{"widen_tracking_bounce_type", `DO $$ BEGIN
		IF EXISTS (SELECT 1 FROM information_schema.columns
		           WHERE table_schema='public' AND table_name='mailing_tracking_events'
		             AND column_name='bounce_type' AND character_maximum_length < 64) THEN
			ALTER TABLE mailing_tracking_events ALTER COLUMN bounce_type TYPE varchar(64);
		END IF;
	END $$`},
	{"widen_bounces_bounce_type", `DO $$ BEGIN
		IF EXISTS (SELECT 1 FROM information_schema.columns
		           WHERE table_schema='public' AND table_name='mailing_bounces'
		             AND column_name='bounce_type' AND character_maximum_length < 64) THEN
			ALTER TABLE mailing_bounces ALTER COLUMN bounce_type TYPE varchar(64);
		END IF;
	END $$`},
	// ---- Send-liveness invariant support (REQ-087, 2026-09-01) ----
	// OutboxSelfCheck.checkWaveUnlanded scans completed waves newest-first inside
	// a 5min-6h window every 5 minutes. Without this index that candidate scan is
	// a parallel seq scan over all 9.3M waves: measured on prod 2026-09-01 at
	// 31.9s unbounded / 791ms with the query's own LIMIT 5000, of which 698ms was
	// the seq scan. The index turns it into a backward range read.
	//
	// Guarded by a pg_indexes catalog check (the idx_queue_active_by_campaign
	// precedent) AND by a size check, because the two are load-bearing for
	// different reasons: the catalog check keeps the prod skip path from taking a
	// SHARE lock on a constantly-written table, and the size check keeps a boot on
	// a large existing DB from ever attempting a blocking in-line build inside the
	// 8s lock_timeout / 20s statement_timeout budget. On prod that means this
	// entry is a pure catalog read and the index is built out-of-band with CREATE
	// INDEX CONCURRENTLY — an operator step, exactly as idx_queue_active_by_campaign
	// and idx_waves_active_by_campaign were. On a fresh/DR database the table is
	// small or empty and the build is instant.
	//
	// The invariant is correct without the index (791ms measured), so a DB that
	// never gets the out-of-band build degrades in cost, not in coverage.
	{"idx_waves_completed_at", `DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_waves_completed_at')
		   AND COALESCE((SELECT reltuples FROM pg_class WHERE relname = 'mailing_campaign_waves'), 0) < 1000000 THEN
			CREATE INDEX idx_waves_completed_at ON mailing_campaign_waves(status, completed_at)
				WHERE status = 'completed' AND enqueued_recipients > 0;
		END IF;
	END $$`},
	// ---- Wave produced-vs-landed state machine (REQ-089, 2026-09-01) ----
	// A Kafka-routed wave is no longer marked 'completed' at PRODUCE time; it
	// completes to 'produced' carrying produced_recipients, and the
	// QueueWriterConsumer increments landed_recipients as each row actually
	// reaches mailing_campaign_queue. Promotion 'produced' -> 'completed'
	// happens when landed >= produced.
	//
	// criticalSendPathDDL, not the 5s background slice: EnqueuePMTAWave writes
	// produced_recipients UNCONDITIONALLY on every routed wave and the consumer
	// writes landed_recipients on every landed row — both reference the columns
	// with no env guard, so a boot where these are absent fails every routed
	// wave enqueue (the 2026-06-10 schema-after-binary rule). Nullable-with-
	// default INTEGER, matching cap_skip_count / reserve_used_count: on PG 11+
	// ADD COLUMN ... DEFAULT is a catalog-only change, no table rewrite.
	{"add_waves_produced_recipients", `ALTER TABLE mailing_campaign_waves ADD COLUMN IF NOT EXISTS produced_recipients INTEGER NOT NULL DEFAULT 0`},
	{"add_waves_landed_recipients", `ALTER TABLE mailing_campaign_waves ADD COLUMN IF NOT EXISTS landed_recipients INTEGER NOT NULL DEFAULT 0`},
	// ---- Drip Supply Chain reservation binding (REQ-118 §1.3, 2026-09-03) ----
	// partner_clean_queue is the drip send path's claim table: nothing may
	// move a row to status='claimed' without a capacity allocation
	// (non-negotiable 1). The transition service writes both columns on every
	// claim UNCONDITIONALLY, so they must exist before the drip orchestrator's
	// first tick — the 2026-06-10 schema-before-binary rule, and the same
	// failure MODE as the click-drip incident above: a 5s-slice ALTER that
	// loses a lock race against the claim traffic logs "skipped" and the
	// binary comes up referencing a column that is not there.
	//
	// Both are NULLABLE with NO DEFAULT, which on PG 11+ is a catalog-only
	// change: no rewrite and no scan of the 13.7M-row / 14 GB queue, so the
	// statement is O(1) regardless of table size. What it still needs is the
	// brief ACCESS EXCLUSIVE lock against constant claim/UPDATE traffic —
	// which is exactly why it is here (8s lock_timeout, 20s statement_timeout,
	// 3 attempts) and not in the 5s slice.
	{"req118_pcq_capacity_allocation_id", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS capacity_allocation_id UUID`},
	{"req118_pcq_supply_reservation_id", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS supply_reservation_id UUID`},
	// The enforcement. NOT VALID so the ~1.41M legacy claimed rows are not
	// scanned at boot: PostgreSQL applies a NOT VALID CHECK to new and
	// updated rows immediately but skips the verification pass over existing
	// ones, so this is catalog-only too — the pre-cutover claimed_at escape
	// hatch is what makes the legacy rows legal rather than grandfathered by
	// a missing check. VALIDATE CONSTRAINT is an operator step after the §7
	// step-5 inventory migration, never a boot step.
	// ADD CONSTRAINT has no IF NOT EXISTS, so it is wrapped in the
	// pg_constraint DO guard (the widen_tracking_bounce_type idiom): every
	// post-application boot is a pure catalog read and no lock is re-taken.
	// The fence date is a Go constant (pcqAllocationFence) that ships FAR IN
	// THE FUTURE: a NOT VALID CHECK still applies to every NEW row, so a fence
	// in the past would reject the legacy claim path the moment this binary
	// boots with DRIP_SUPPLY_CHAIN_MODE=off. The §7 step-3 canary deploy
	// moves the constant to the cutover day; the guard below detects a
	// definition that no longer carries the current fence and re-adds it
	// (drop + add NOT VALID are both catalog-only).
	// SendGovernor ledger lane (2026-09-23): synchronous so the first minute
	// after a deploy is not ledger-dark (the 5s slice runs in the background).
	{"sep23_family_governor_decisions_lane_critical", `ALTER TABLE IF EXISTS family_governor_decisions ADD COLUMN IF NOT EXISTS lane TEXT NOT NULL DEFAULT ''`},
	{"req118_pcq_claim_requires_allocation", `DO $$ BEGIN
		IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'pcq_claim_requires_allocation')
		   AND pg_get_constraintdef((SELECT oid FROM pg_constraint WHERE conname = 'pcq_claim_requires_allocation')) NOT LIKE '%` + pcqAllocationFence + `%' THEN
			ALTER TABLE partner_clean_queue DROP CONSTRAINT pcq_claim_requires_allocation;
		END IF;
		IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'pcq_claim_requires_allocation') THEN
			ALTER TABLE partner_clean_queue ADD CONSTRAINT pcq_claim_requires_allocation
				CHECK (status <> 'claimed' OR capacity_allocation_id IS NOT NULL OR claimed_at < '` + pcqAllocationFence + `') NOT VALID;
		END IF;
	END $$`},
	// Data Ingest dashboard (REQ-2026-09-20): the partner slicer's batch-claim
	// SELECT reads b.supply_class / b.source_path unconditionally
	// (partner_slicer.go), and persistPartnerBatch INSERTs supply_class on
	// every partner API post, so the worker fleet must not start ahead of these
	// columns. Catalog-only ADD COLUMN (no default, no rewrite); the probe
	// skips them on every boot after the first. partner_inbound_batches is
	// written continuously by the partner API and the slicer, which is exactly
	// why the ALTER needs this slice's 8s lock_timeout + retries rather than
	// runStartupMigrations' unbounded lock wait.
	{"di_batches_supply_class", `ALTER TABLE partner_inbound_batches ADD COLUMN IF NOT EXISTS supply_class TEXT`},
	{"di_batches_object_sha256", `ALTER TABLE partner_inbound_batches ADD COLUMN IF NOT EXISTS object_sha256 TEXT`},
	{"di_batches_source_path", `ALTER TABLE partner_inbound_batches ADD COLUMN IF NOT EXISTS source_path TEXT`},
	// Intake pause (operator ruling, brain #3823): a SENDING pause
	// (paused_emergency) must never close partner intake. The partner-key
	// middleware (partner_api_key_middleware.go resolvePartnerKey), the CSV
	// ingest resolver (partner_csv_ingest.go) and the slicer's batch claim +
	// mid-batch re-check (partner_slicer.go) read d.intake_paused
	// UNCONDITIONALLY, so the column must exist before the API serves a
	// partner post or the worker fleet starts. Catalog-only ADD COLUMN with a
	// constant default (no rewrite); same lock-bounded slice as di_batches_*
	// because partner_datasets is read on every partner post.
	{"dp_datasets_intake_paused", `ALTER TABLE partner_datasets ADD COLUMN IF NOT EXISTS intake_paused BOOLEAN NOT NULL DEFAULT FALSE`},
	{"dp_datasets_intake_paused_reason", `ALTER TABLE partner_datasets ADD COLUMN IF NOT EXISTS intake_paused_reason TEXT`},
}

// pcqAllocationFence is the timestamptz literal (UTC) from which every
// partner_clean_queue row entering status='claimed' must carry a
// capacity_allocation_id (REQ-118 §1.3). It ships in the far future so the
// legacy claim path keeps working while DRIP_SUPPLY_CHAIN_MODE=off; the §7
// step-3 canary deploy sets it to the cutover day's Denver midnight expressed
// in UTC (e.g. '2026-09-10 06:00:00+00'). Changing it here is the ONLY way the
// constraint moves; the DO guard above re-creates the constraint when the
// stored definition no longer contains this literal.
const pcqAllocationFence = "2099-01-01 00:00:00+00"

// ensureSendPathSchema applies criticalSendPathDDL synchronously with bounded
// retries. Returns true when every statement is verified applied. On false,
// workers still start (matching the platform's boot-resilience posture) but
// the failure is logged at CRITICAL so the first triage glance explains any
// claim/enqueue errors that follow.
func ensureSendPathSchema(db *sql.DB) bool {
	const attempts = 3
	for attempt := 1; attempt <= attempts; attempt++ {
		allApplied := true
		for _, m := range criticalSendPathDDL {
			if migrationSkipProbe(db, m.sql) {
				continue
			}
			conn, err := db.Conn(context.Background())
			if err != nil {
				log.Printf("[SendPathSchema] %s: connection failed: %v", m.name, err)
				allApplied = false
				continue
			}
			// Bounded lock wait: long enough to slot between claim batches,
			// short enough not to wedge boot behind a saturated primary.
			if _, err := conn.ExecContext(context.Background(), `SET lock_timeout = '8s'; SET statement_timeout = '20s'`); err != nil {
				log.Printf("[SendPathSchema] %s: session setup failed: %v", m.name, err)
			}
			if _, err := conn.ExecContext(context.Background(), m.sql); err != nil {
				log.Printf("[SendPathSchema] %s: attempt %d/%d failed: %v", m.name, attempt, attempts, err)
				allApplied = false
			} else {
				log.Printf("[SendPathSchema] %s: applied", m.name)
			}
			conn.Close()
		}
		if allApplied {
			return true
		}
		time.Sleep(time.Duration(attempt) * 5 * time.Second)
	}
	log.Printf("[SendPathSchema] CRITICAL: send-path-critical schema could not be verified after %d attempts — claims/enqueues WILL fail until it lands (see CAMPAIGN_QUEUE_STORAGE_REDESIGN.md §9)", attempts)
	return false
}

// concurrentIndexSpecs are indexes too large to build inside the 5s-per-
// statement migration runner. Each is built with CREATE INDEX CONCURRENTLY
// (never blocks writes) on a dedicated connection with statement_timeout=0,
// only after the primary's IO-wait backend count drops below
// concurrentIndexIOWaitMax — the same gate the queue HTML slimmer uses
// (worker/data_cleanup.go), per CAMPAIGN_QUEUE_STORAGE_REDESIGN.md §4.1
// ("build in a calmer IO window").
var concurrentIndexSpecs = []struct {
	name string
	sql  string
}{
	// SendGovernor spend/planned subqueries start from isp_plans by
	// sending_domain and join campaigns by id; without this the planner scans
	// every campaign in the day window (prod 2026-09-23: 1.4 s per wave).
	{"idx_campaign_isp_plans_domain", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaign_isp_plans_domain ON mailing_campaign_isp_plans (sending_domain, campaign_id)`},
	// Event-ingestion lookups (engine/ingest.go) filter
	// mailing_message_log on LOWER(email) and order by sent_at DESC.
	// Without this expression index each lookup is a ~13M-row seq scan
	// (~17s under load) — the dominant read amplifier in the 2026-06-09
	// IO-saturation incident.
	// Property Ledger → cold-ingestion trend (operator ask 2026-08-20: "a report
	// that captures day over day our ingestion totals by sending domain", so a
	// feed already injecting 10k/day nets down the day's clean-ask). The handler
	// buckets partner_clean_queue by Denver ingest-day × dataset over a rolling
	// window; partner_clean_queue is ~11.2M rows / 10 GB with NO index on
	// ingested_at (only a partial one gated on status='pending_eo'), so the
	// grouping was a full heap scan on every screen load. Composite
	// (ingested_at, dataset_id) turns it into a bounded range scan that carries
	// the grouping key. Concurrent slice, not the 5s migration slice: the build
	// scans the whole 10 GB heap.
	{"idx_pcq_ingested_dataset", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_ingested_dataset ON partner_clean_queue (ingested_at, dataset_id)`},
	// Data Ingest dashboard (REQ 2026-09-20): /feeds asks "last batch per
	// dataset" and /loads asks "batches received on day D". partner_inbound_
	// batches is 10.6M rows / 7.75 GB (one row per partner API post) and its
	// only dataset index is (dataset_id, status, received_at), so both shapes
	// walked every batch of a dataset — 529k index entries + sort per feed row,
	// a 30s statement timeout on /loads (EXPLAIN 2026-09-20). (dataset_id,
	// received_at DESC) makes the first a LIMIT-1 index probe and the second
	// a bounded range per dataset. Concurrent slice: the build scans the heap.
	{"idx_pib_dataset_received", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pib_dataset_received ON partner_inbound_batches (dataset_id, received_at DESC)`},
	// Cold-bucket slicing + the cold sweep's own scan (operator 2026-08-24
	// engagement gate). The sweep and every retargeting/activation query filter
	// partner_clean_queue on terminal_reason='cold_no_engagement' and then slice
	// by lane and the touch the record died at. Partial on cold rows only, so it
	// stays small (it indexes the bucket, not the 11.2M-row queue) while making
	// "give me the cold pool for vertical X at touch N" a bounded range scan
	// instead of a heap scan. Concurrent slice: the initial build still reads
	// the whole heap once.
	{"idx_pcq_cold_bucket", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_cold_bucket ON partner_clean_queue (vertical, cold_touch, cold_at) WHERE terminal_reason = 'cold_no_engagement'`},
	// Segment-freshness member-stamp read (2026-08-21): GET
	// /api/mailing/segments/freshness cross-checks the build ledger with the
	// REAL max(materialized_at) per grid segment. Without this index that is
	// a per-segment scan of the ~47M-row members table on every screen load;
	// with it each segment resolves via one backward index probe.
	// Concurrent slice, never the 5s migration slice: the build scans the
	// full members heap.
	{"idx_segment_members_seg_stamp", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_segment_members_seg_stamp ON mailing_segment_members (segment_id, materialized_at DESC)`},
	// Campaign lookup BY NAME (2026-09-06). Every operator job that verifies a
	// deploy "by NAME" — the internal-auto sidecar (remail_auto_nonclickers,
	// auto_sidecar_daily), board_week_stage, promote, the send-day invariants —
	// filters mailing_campaigns on name = / name LIKE 'MMDDYYYY - %'. The table
	// is ~370k rows with NO index on name, so each lookup was a full seq scan:
	// ~4 s quiet, > 240 s in the post-deploy brownout on 2026-09-06, which
	// turned one tranche of the sidecar into a traceback. text_pattern_ops so
	// both equality and the day-prefix LIKE use it. Concurrent slice: the build
	// reads the whole heap once.
	{"idx_campaigns_name_pattern", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaigns_name_pattern ON mailing_campaigns (name text_pattern_ops)`},
	// Partner ingest work-queue selectivity (2026-08-21 incident). The original
	// idx_pib_status_received was partial over
	// ('received','slicing','slicing_complete','validating') — but
	// slicing_complete is a TERMINAL state that is never claimed and never aged
	// out, so it grew to 7,825,043 rows against 77,285 live 'received' rows.
	// A "partial" index covering 99% of the table gives the slicer's poll no
	// selectivity at all: every scan walks the full 5.3 GB / 7.9M-row heap.
	// Measured: RDS CPU pinned 99.1-99.4% (EBS healthy — IOBalance 71-78%,
	// sub-ms latency, so this is CPU, NOT the burst-exhaustion pattern), the
	// drip orchestrator's wave rate collapsing 98 -> 9 -> 1 per 30-min window,
	// and the welcome (touch-1) pass frozen estate-wide.
	//
	// Dropping the terminal state from the predicate takes the index from 7.9M
	// rows to ~77k (99% reduction). New NAME because the old entry in
	// runStartupMigrations is CREATE INDEX IF NOT EXISTS — editing that
	// predicate in place is a silent no-op once the name exists.
	// CONCURRENTLY + this slice (never the 5s migration slice): DDL on this hot
	// table without a lock_timeout is exactly the 2026-08-20 barricade that
	// queued 216s and lost 100% of SES events.
	// The old index is left in place; drop it only after this one is verified
	// live and the slicer's plan has flipped to it.
	{"idx_pib_active_status_received", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pib_active_status_received ON partner_inbound_batches (status, received_at) WHERE status IN ('received','slicing','validating')`},
	{"idx_message_log_lower_email_sent", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_message_log_lower_email_sent ON mailing_message_log (LOWER(email), sent_at DESC)`},
	// Partial index over snapshot-bearing queue rows: drives the snapshot
	// retention NOT EXISTS probe in data_cleanup.go without a queue scan.
	// Lives here (not the migrations slice) because even a partial-index
	// build scans the full multi-GB queue heap — far beyond the runner's
	// 5s statement budget.
	{"idx_queue_content_snapshot_id", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_queue_content_snapshot_id ON mailing_campaign_queue (content_snapshot_id) WHERE content_snapshot_id IS NOT NULL`},
	// Click-funnel per-node attribution (2026-08-01). The Click Funnels screen
	// groups engagement by (journey_offer_id, journey_node_id), and the lane
	// governor counts a lane's touches across all of its node campaigns. Same
	// reasoning as the snapshot index above: mailing_campaigns is ~4 GB because
	// html_content is stored inline, so even this partial build scans the full
	// heap and cannot fit the migration runner's 5s statement budget. Matching
	// rows stay few (only click-drip shadow campaigns are stamped), so the index
	// itself is tiny.
	{"idx_campaigns_journey_offer_node", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaigns_journey_offer_node ON mailing_campaigns (journey_offer_id, journey_node_id) WHERE journey_offer_id IS NOT NULL`},
	// Dashboard audience-growth card (dashboard_console_audience_growth.go v1.1):
	// acquisition = COUNT(created_at >= floor) per org, churn = COUNT(
	// unsubscribed_at >= floor). Without these the counts seq-scan the ~13M-row
	// subscriber table (~25s) and 500 on the 8s handler timeout. Composite
	// (org, ts) → range scan within the org; the churn index is partial (only
	// the small set of unsubscribed rows).
	{"idx_subscribers_org_created", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_org_created ON mailing_subscribers (organization_id, created_at)`},
	{"idx_subscribers_churn_updated", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_churn_updated ON mailing_subscribers (organization_id, updated_at) WHERE status IN ('bounced','complained','blacklisted','unsubscribed')`},
	// ISP backfill (worker/isp_backfill.go): the hourly pass proves "no
	// unclassified rows left" by scanning all of mailing_subscribers (114 s
	// mean, 1.13B blocks read in pg_stat_statements on 2026-12-01). This index
	// holds only rows with no ISP yet — a few thousand between imports — so
	// the same statement reads a handful of pages. The worker switches to the
	// indexed query shape only after it sees this index valid.
	{"idx_subscribers_isp_missing", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_isp_missing ON mailing_subscribers (id) WHERE isp IS NULL OR isp = ''`},
	// Dashboard Audience Growth "Activated" pool (2026-07-02): early-funnel
	// subscribers mailed ≤4 times who have opened or clicked. Partial index over
	// just that ~19k subset so the count is an index scan, not a 13M seq scan.
	{"idx_subscribers_activated", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_activated ON mailing_subscribers (organization_id) WHERE total_emails_received BETWEEN 1 AND 4 AND (total_opens > 0 OR total_clicks > 0)`},

	// ── Repairs for the five INVALID leftovers from interrupted ad-hoc
	// CONCURRENTLY builds (prod inventory 2026-06-10, AAR action item 5;
	// ~3 GB of dead weight maintained on every write, the largest being
	// idx_engine_signals_recorded_isp at 1.9 GB). Their original builders
	// use IF NOT EXISTS, which no-ops against an invalid index forever —
	// this path drops the invalid leftover and rebuilds. Ordered smallest
	// first to bank wins between calm-window waits; definitions are
	// byte-identical to the originals elsewhere in this file.
	{"idx_mcq_dead_letter_recent", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcq_dead_letter_recent ON mailing_campaign_queue (COALESCE(last_attempt_at, created_at) DESC) WHERE status IN ('dead_letter','dead_letter_strict')`},
	{"idx_sds_state_domain", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_sds_state_domain ON mailing_subscriber_domain_state (sending_domain, state)`},
	{"idx_mcq_accepted_html", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcq_accepted_html ON mailing_campaign_queue (id) WHERE status = 'accepted' AND html_content IS NOT NULL`},
	{"idx_pmta_acct_raw_unprocessed", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pmta_acct_raw_unprocessed ON pmta_acct_raw (processed, received_at, id) WHERE processed = FALSE`},
	{"idx_engine_signals_recorded_isp", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_engine_signals_recorded_isp ON mailing_engine_signals (recorded_at, isp)`},

	// Email→subscriber resolution for manual offer-suppression uploads
	// (offer_suppression_upload_handlers.go) and the various
	// LOWER(email)-keyed lookups (unsubscribe, automation enrolment).
	// Without it each lookup seq-scans the full subscriber heap and dies on
	// the 30s connection statement_timeout (observed 2026-06-10 on the
	// offer-suppression upload endpoint). Expression must stay byte-identical
	// to the handlers' LOWER(TRIM(email)) predicate.
	{"idx_subscribers_lower_email", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_lower_email ON mailing_subscribers (LOWER(TRIM(email)))`},

	// SAFEGUARD (b) — supporting index for the Kumo governed pass's per-
	// (property,vertical,ISP) daily count (governedDailyCount in
	// partner_drip_orchestrator.go). That COUNT runs once per positive-cap ISP
	// per governed wave on the >1M-row partner_clean_queue; without this it is a
	// full heap scan. Predicate: mailed_brand=$1 AND vertical=$2 AND isp_family
	// match AND mailed_at >= local-midnight. Partial on mailed_at IS NOT NULL
	// (only first-touched rows carry a mailed_at). Lives here (not the 5s
	// migration slice) because the build scans the full queue heap. Idempotent
	// (IF NOT EXISTS); additive — no existing query depends on it.
	{"idx_pcq_governed_daily_count", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_governed_daily_count ON partner_clean_queue (mailed_brand, vertical, isp_family, mailed_at) WHERE mailed_at IS NOT NULL`},

	// Offer Alignment stamped-set lookups (resolveOfferCampaignSet /
	// offerAlignmentOffers, handlers_offer_alignment.go): per-offer
	// `WHERE organization_id=$1 AND offer_key=$2 AND scheduled_at BETWEEN …`
	// plus the enumeration GROUP BY offer_key. offer_key landed 2026-07-07
	// with NO index, so every lookup seq-scans the campaigns heap — observed
	// `stamped campaign set … statement timeout` in the 2026-07-08 snapshot
	// refresh under concurrent-worker load. Partial: only stamped rows.
	// Lives here (not the 5s slice) because the build scans the full
	// campaigns heap. Additive, idempotent.
	{"idx_campaigns_org_offer_key", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaigns_org_offer_key ON mailing_campaigns (organization_id, offer_key, scheduled_at) WHERE offer_key IS NOT NULL`},

	// ---- Message-level partner-dataset attribution (REQ-034, 2026-07-13) ----
	// (1) Per-dataset rollup reads over the stamped minority of the ~13M-row
	// message log; partial so the unstamped majority costs nothing. (2) The
	// send worker's per-claim-batch subscriber→dataset resolution
	// (resolveDatasetStamps, internal/worker/send_worker.go) probes for
	// idx_pcq_subscriber_id BY NAME (pg_index indisvalid) and stays dormant
	// until it is valid, so the ANY(ids) lookup can never seq-scan the
	// >1M-row partner_clean_queue — renaming that index breaks the probe.
	// Both live here (not the 5s slice) because each build scans a large heap.
	{"idx_message_log_partner_dataset", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_message_log_partner_dataset ON mailing_message_log (partner_dataset_id, sent_at DESC) WHERE partner_dataset_id IS NOT NULL`},
	{"idx_pcq_subscriber_id", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_subscriber_id ON partner_clean_queue (subscriber_id) WHERE subscriber_id IS NOT NULL`},

	// ---- AUDIENCE UNIFICATION Phase 2 (docs/AUDIENCE_UNIFICATION.md) ----
	// Criteria-v2 segments compile to one SELECT over mailing_subscribers
	// keyed on (list_id, last_open_at/last_click_at) with the compiler's
	// verbatim `status IN ('active','confirmed')` predicate — these partial
	// indexes make those engagement-window scans index range reads instead
	// of 13M-row heap scans. Partial on the live statuses + NOT NULL clock
	// so the never-engaged majority costs nothing. Live here (not the 5s
	// slice) because each build scans the full subscriber heap.
	{"idx_subscribers_list_last_open", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_list_last_open ON mailing_subscribers (list_id, last_open_at DESC) WHERE status IN ('active','confirmed') AND last_open_at IS NOT NULL`},
	{"idx_subscribers_list_last_click", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_list_last_click ON mailing_subscribers (list_id, last_click_at DESC) WHERE status IN ('active','confirmed') AND last_click_at IS NOT NULL`},
	// Reverse membership lookups (subscriber → segments). The members
	// rollup (~47M rows) is only indexed by (segment_id, ...) today, so any
	// per-subscriber probe seq-scans the heap. Full build scans the 47M-row
	// heap — far beyond the migration runner's budget.
	{"idx_segment_members_subscriber", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_segment_members_subscriber ON mailing_segment_members (subscriber_id)`},

	// ---- Property Ledger (Vector A rev4, Step 8) ----
	// Serves the intro-rollup counter worker's un-branded whole-table
	// (mailed_at, mailed_brand, isp_family) group-by and the reconciler's
	// hold-interval intersection scans. idx_pcq_governed_daily_count leads
	// with mailed_brand so it cannot serve a brandless mailed_at range scan
	// (partial-index full scan — plan §0). The Step-14 counter worker probes
	// this index BY NAME (pg_index indisvalid) and refuses to run its heavy
	// query until it is valid — renaming it breaks that gate. Lives here (not
	// the 5s slice) because the build scans the >1M-row partner_clean_queue
	// heap. Partial: only first-touched rows carry a mailed_at.
	{"idx_pcq_intro_rollup", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_intro_rollup ON partner_clean_queue (mailed_at, mailed_brand, isp_family) WHERE mailed_at IS NOT NULL`},

	// ---- Drip revamp 2026-08-22: batched janitor/reconcile + deploy-name probe ----
	// releaseStaleClaims and reconcileShippedClaims now sweep in LIMITed
	// batches (claimSweepBatchSize, partner_drip_orchestrator.go); these two
	// partials make each batch's id-select an index range read instead of a
	// full scan of the 11M-row queue. Both are tiny (claimed rows are a
	// transient minority) but the builds still scan the full heap, so they
	// live here. idx_campaigns_org_name serves BOTH the per-deploy
	// by-(org,name) idempotency guard (reserveCampaignForDeploy) and the
	// orchestrator's post-deploy-error recovery probe (findDeployedCampaignByName).
	{"idx_pcq_claimed_reconcile", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_claimed_reconcile ON partner_clean_queue (last_touch_campaign_id) WHERE status = 'claimed' AND last_touch_campaign_id IS NOT NULL`},
	{"idx_pcq_claimed_janitor", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_claimed_janitor ON partner_clean_queue (claimed_at) WHERE status = 'claimed' AND subscriber_id IS NULL AND mailed_campaign_id IS NULL`},
	{"idx_campaigns_org_name", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaigns_org_name ON mailing_campaigns (organization_id, name)`},
	// Board grid (board_grid.go): the day-window read
	// (organization_id, scheduled_at range) had NO usable index — every prior
	// scheduled_at index is partial on predicates the grid query contradicts,
	// so each grid load full-scanned the multi-GB campaigns heap.
	{"idx_campaigns_org_sched", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaigns_org_sched ON mailing_campaigns (organization_id, scheduled_at)`},

	// ---- Drip Observatory D1 (Vector B rev4 §4) — supporting indexes ONLY ----
	// The rollup worker's discovery scans (plan §6.3/§6.5) and the hygiene/
	// inactivity queries (§6.7/§9.2) ride these five. Live here (not the 5s
	// slice) because each build scans the >1M-row partner_clean_queue heap or
	// the multi-GB mailing_campaigns heap. The worker (later phase) probes
	// them BY NAME (pg_index indisvalid) and refuses its heavy pass until all
	// five are valid — renaming any of them breaks that gate. Invalid-leftover
	// recovery: the validity probe above drops + rebuilds on the next boot
	// (plan §4 runbook).
	// Change-discovery over first-touch dispatches (§6.3: pcq mailed_at ∈
	// window) for the lanes=all form.
	{"idx_pcq_mailed_at", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_mailed_at ON partner_clean_queue (mailed_at) WHERE mailed_at IS NOT NULL`},
	// Per-lane dispatch/hygiene scans (§6.7: dataset_id = $1 AND mailed_at
	// range) and the §9.2 inactivity watch (bounded to trailing 48h).
	{"idx_pcq_dataset_mailed_at", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_dataset_mailed_at ON partner_clean_queue (dataset_id, mailed_at) WHERE mailed_at IS NOT NULL`},
	// Cohort t1 evidence: MIN(mailed_at) WHERE mailed_campaign_id = c (§3.1)
	// and per-campaign dispatch counts. Partial: only first-touched rows
	// carry a mailed_campaign_id.
	{"idx_pcq_mailed_campaign", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_mailed_campaign ON partner_clean_queue (mailed_campaign_id, mailed_at) WHERE mailed_campaign_id IS NOT NULL`},
	// Validation change-discovery (§6.3: validated_at ∈ window).
	{"idx_pcq_validated_at", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_validated_at ON partner_clean_queue (validated_at) WHERE validated_at IS NOT NULL`},
	// Campaign enumeration by schedule — served ONLY via per-dataset
	// iteration (partner_dataset_id = $1 AND scheduled_at range): IS NOT
	// NULL matches the partial predicate but pins no leading-column value,
	// so a global scheduled_at range CANNOT seek this index (plan §2
	// campaign-enum anchor / §6.5). Partial: only drip-stamped campaigns.
	{"idx_mc_partner_dataset_sched", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mc_partner_dataset_sched ON mailing_campaigns (partner_dataset_id, scheduled_at) WHERE partner_dataset_id IS NOT NULL`},
	// ---- Pipeline Cockpit P1 (property_lane_supply.go) ----
	// The supply strip's tranche-anatomy aggregate is a full dataset slice
	// over (status, mailed_at). Measured on prod 2026-08-17: without this,
	// the planner PARALLEL SEQ-SCANS the whole ~11.6M-row pcq heap (16.7s,
	// 509k pages read) for the largest live dataset (2.54M rows), and even
	// the forced index path via existing (dataset_id, …) indexes stays a
	// 3.9s heap-bound bitmap scan — the query references mailed_at, so a
	// bare (dataset_id, status) index cannot go index-only. Covering
	// (dataset_id, status, mailed_at) turns the whole aggregate into an
	// Index Only Scan (fixture-validated: chosen naturally by the planner,
	// Heap Fetches ≈ 0). Lives here because the build scans the full
	// multi-M-row pcq heap — far beyond the migration runner's 5s budget.
	{"idx_pcq_dataset_status_mailed", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_dataset_status_mailed ON partner_clean_queue (dataset_id, status, mailed_at)`},

	// ---- REQ-094 (2026-09-01): three indexes re-vehicled out of the 5s slice ----
	// All three were CREATE INDEX IF NOT EXISTS entries in runStartupMigrations
	// that were cancelled at the 5s budget on every boot for weeks, so none of
	// them exists in prod (`pg_indexes` → 0 rows for each, checked 2026-09-01).
	// Each build scans a heap far past that budget while holding a SHARE lock
	// that blocks writes; CONCURRENTLY in a calm-IO window is the vehicle they
	// always needed.
	//
	// idx_mte_click_verdict is the one with a live consequence: without it
	// backfillClickVerdict's pre-check (`… WHERE event_type='clicked' AND
	// click_verdict IS NULL LIMIT 1`, datacenter_classifier.go:340) hits
	// statement timeout on BOTH instances every boot, so the click-verdict
	// backfill has never run since the classifier shipped.
	// NOTE: mailing_tracking_events is PARTITIONED, and PostgreSQL 16 refuses
	// CREATE INDEX CONCURRENTLY on a partitioned table. ensureConcurrentIndexes
	// therefore runs this one through concurrentIndexPlan (migration_skip.go),
	// which expands it into per-partition CONCURRENTLY builds + an ON ONLY
	// parent index + ATTACH — the only non-blocking route PG supports.
	// Derived from the canonical DDL (datacenter_classifier.go:242) rather than
	// retyped, so the two can never drift apart.
	{"idx_mte_click_verdict", strings.Replace(clickVerdictIndexDDL,
		"CREATE INDEX IF NOT EXISTS", "CREATE INDEX CONCURRENTLY IF NOT EXISTS", 1)},
	// Audience enumeration over the 18.4M-row subscriber heap.
	{"idx_subscribers_audience_scan", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_subscribers_audience_scan ON mailing_subscribers (list_id, status, created_at, id) WHERE status IN ('active','confirmed')`},
	// idx_subscribers_source_metadata_gin was here (GIN over the JSONB column).
	// Removed 2026-12-01 with six other never-scanned indexes so boot no longer
	// rebuilds them once they are dropped; see TestBootDDLDoesNotRecreateRetiredIndexes.

	// ---- Drip Supply Chain reservation binding (REQ-118 §1.3, 2026-09-03) ----
	// Reverse lookup allocation -> claimed rows: the transition service's
	// commit/release path and the nightly "reserved older than 45 min = 0"
	// invariant (§8.3) both probe partner_clean_queue BY allocation. Partial
	// on the bound rows only, so the 13.7M-row unbound majority costs
	// nothing and the index stays small. Lives here, never the 5s slice:
	// even a partial build reads the full 14 GB queue heap, and a
	// lock-taking CREATE INDEX on this table is the 2026-08-20 barricade.
	{"idx_pcq_alloc", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_alloc ON partner_clean_queue (capacity_allocation_id) WHERE capacity_allocation_id IS NOT NULL`},
	// REQ-118 §2.4 Reap: the orphan-claim shape (subscriber_id SET, no campaign)
	// that releaseStaleClaims' partial index (subscriber_id IS NULL) cannot serve —
	// measured 2026-09-03 (WP12): parallel seq scan 1.3 s / 13.8M rows per sweep
	// without it. Partial on the shape, ordered by claimed_at for the cutoff.
	{"idx_pcq_reap_orphans", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_reap_orphans ON partner_clean_queue (claimed_at) WHERE status = 'claimed' AND last_touch_campaign_id IS NULL AND mailed_campaign_id IS NULL`},
	{
		// family_sidecar.py borrow() — the yahoo-family any-brand fallback tier.
		// Reads per MAILBOX DOMAIN: vertical='yahoo_family' AND
		// lower(split_part(email,'@',2)) = 'yahoo.com' AND subscriber_id IS NOT NULL
		// AND engaged_at IS NULL ... ORDER BY COALESCE(touch_count,0), mailed_at
		// NULLS FIRST LIMIT n. Without this it is a parallel seq scan of the
		// 16.4M-row / 8.4 GB queue heap per call (976 calls at a mean 44 s / 5.5 GB
		// over 09-13..10-07, brain #9310) and the nightly sidecar timed out. The
		// expression + sort keys make it an ordered index scan that stops at the
		// LIMIT; the predicate keeps it to the family rows only. Concurrent slice:
		// even a partial build reads the whole queue heap (2026-08-20 barricade).
		"idx_pcq_family_borrow",
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_family_borrow
		 ON partner_clean_queue (vertical, (lower(split_part(email,'@',2))), (COALESCE(touch_count,0)), mailed_at NULLS FIRST)
		 WHERE subscriber_id IS NOT NULL AND engaged_at IS NULL AND vertical = 'yahoo_family'`,
	},
}

const concurrentIndexIOWaitMax = 8

// ensureConcurrentIndexes builds the indexes above, skipping ones already
// valid and dropping invalid leftovers from interrupted CONCURRENTLY builds
// (an invalid index is both useless and write-amplifying). Failures are
// logged and retried on the next boot — never fatal.
func ensureConcurrentIndexes(db *sql.DB) {
	for _, spec := range concurrentIndexSpecs {
		var valid bool
		err := db.QueryRow(`
			SELECT i.indisvalid
			FROM pg_class c
			JOIN pg_index i ON i.indexrelid = c.oid
			WHERE c.relname = $1
		`, spec.name).Scan(&valid)
		switch {
		case err == nil && valid:
			continue // already built
		case err == nil && !valid:
			// An index is ALSO invalid while a sibling task's CONCURRENTLY
			// build is still running (2026-09-20 21:15 MT: task :1173 booted
			// while :1172's build of idx_pib_dataset_received sat in "waiting
			// for old snapshots"; the plain DROP INDEX below queued an ACCESS
			// EXCLUSIVE behind it for the full 30s statement timeout, twice —
			// once per task — which is the 2026-08-20 barricade shape). Skip
			// when a build for this name is in flight; it will be valid or
			// dropped by the time the next boot looks.
			var building int
			if perr := db.QueryRow(`
				SELECT COUNT(*)::int FROM pg_stat_activity
				WHERE state = 'active' AND pid <> pg_backend_pid()
				  AND query ILIKE 'CREATE INDEX CONCURRENTLY%' || $1 || '%'`, spec.name).Scan(&building); perr == nil && building > 0 {
				log.Printf("[ConcurrentIndex] %s is being built by another session — leaving it", spec.name)
				continue
			}
			log.Printf("[ConcurrentIndex] %s exists but is INVALID (interrupted build) — dropping for rebuild", spec.name)
			// DROP INDEX CONCURRENTLY never queues an ACCESS EXCLUSIVE ahead
			// of the table's readers, and lock_timeout fails it fast instead
			// of barricading; it cannot run inside a transaction, so it gets
			// its own connection like the build itself.
			dropConn, cerr := db.Conn(context.Background())
			if cerr != nil {
				log.Printf("[ConcurrentIndex] drop of invalid %s: connection failed: %v — skipping", spec.name, cerr)
				continue
			}
			if _, serr := dropConn.ExecContext(context.Background(), `SET lock_timeout = '5s'; SET statement_timeout = 0`); serr != nil {
				log.Printf("[ConcurrentIndex] drop of invalid %s: session setup failed: %v", spec.name, serr)
			}
			_, dropErr := dropConn.ExecContext(context.Background(), `DROP INDEX CONCURRENTLY IF EXISTS `+spec.name)
			dropConn.Close()
			if dropErr != nil {
				log.Printf("[ConcurrentIndex] drop of invalid %s failed: %v — skipping", spec.name, dropErr)
				continue
			}
		case err != sql.ErrNoRows:
			log.Printf("[ConcurrentIndex] validity probe for %s failed: %v — skipping", spec.name, err)
			continue
		}

		// Wait for a calm-IO window: the build itself is two full scans of
		// the table, and the whole point is not to pile onto saturation.
		// Bounded wait (~6h in 10-minute probes); give up until next boot.
		calm := false
		for attempt := 0; attempt < 36; attempt++ {
			var ioWait int
			probeErr := db.QueryRow(`
				SELECT COUNT(*)::int
				FROM pg_stat_activity
				WHERE datname = current_database()
				  AND state = 'active'
				  AND wait_event_type = 'IO'
				  AND pid <> pg_backend_pid()
			`).Scan(&ioWait)
			if probeErr == nil && ioWait < concurrentIndexIOWaitMax {
				calm = true
				break
			}
			log.Printf("[ConcurrentIndex] deferring %s — primary busy (io_wait_backends=%d, probe_err=%v); retry in 10m", spec.name, ioWait, probeErr)
			time.Sleep(10 * time.Minute)
		}
		if !calm {
			log.Printf("[ConcurrentIndex] %s: no calm IO window found — will retry next boot", spec.name)
			continue
		}

		conn, err := db.Conn(context.Background())
		if err != nil {
			log.Printf("[ConcurrentIndex] %s: dedicated connection failed: %v", spec.name, err)
			continue
		}
		if _, err := conn.ExecContext(context.Background(), `SET statement_timeout = 0`); err != nil {
			log.Printf("[ConcurrentIndex] %s: reset statement_timeout failed: %v", spec.name, err)
		}
		start := time.Now()
		log.Printf("[ConcurrentIndex] building %s (CONCURRENTLY — writes unblocked) ...", spec.name)
		// concurrentIndexPlan is the identity for an ordinary table and expands
		// to per-partition builds + ON ONLY parent + ATTACH for a partitioned
		// one (REQ-094): PostgreSQL 16 rejects CREATE INDEX CONCURRENTLY on a
		// partitioned table outright, so idx_mte_click_verdict would otherwise
		// just move its guaranteed failure to a new vehicle.
		var buildErr error
		for _, stmt := range concurrentIndexPlan(db, spec.sql) {
			if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
				buildErr = err
				break
			}
		}
		if buildErr != nil {
			// An interrupted CONCURRENTLY build leaves an INVALID index;
			// the validity probe above cleans it up on the next boot.
			log.Printf("[ConcurrentIndex] %s build FAILED after %s: %v", spec.name, time.Since(start).Round(time.Second), buildErr)
		} else {
			log.Printf("[ConcurrentIndex] %s built in %s", spec.name, time.Since(start).Round(time.Second))
		}
		conn.Close()
	}
}

// runStartupMigrations applies critical schema fixes that must run before
// the scheduler and send workers start. These are idempotent and safe to
// re-run on every boot. Uses a PostgreSQL advisory lock so only one ECS
// task runs migrations at a time during rolling deployments.
// ownedDomainsSeedSQL generates the mailing_owned_domains seed from the
// compile-time brand.OwnedDomains list — one source of truth (AS-2.1): the
// seed can never drift from the Go list because it IS the Go list.
func ownedDomainsSeedSQL() string {
	vals := make([]string, 0, len(brand.OwnedDomains))
	for _, d := range brand.OwnedDomains {
		vals = append(vals, fmt.Sprintf("('%s', 'seed')", strings.ReplaceAll(d, "'", "''")))
	}
	return "INSERT INTO mailing_owned_domains (domain, source) VALUES " +
		strings.Join(vals, ", ") + " ON CONFLICT (domain) DO NOTHING"
}

// observatoryISPVocabSQL generates the Drip Observatory fact tables' isp
// vocabulary CHECK — one source of truth, same pattern as
// ownedDomainsSeedSQL: the DDL can never drift from the platform ISP map
// because it IS the platform ISP map. Vocabulary (rev-4.1 §5.0 ruling,
// STOP-2 disposition): isp.AllGroups() UNION {isp.Other} on lane_isp rows,
// the empty-string sentinel on lane rows — GroupFromDomain returns "other"
// for the long tail while AllGroups() excludes it, so without 'other' the
// first long-tail row at P2 would violate the constraint. Shape matches the
// §5.0b widening entry exactly, so a fresh DB (this generator) and an
// already-shipped DB (dob_widen_isp_vocab_other) converge on the identical
// constraint. Parity pinned by TestObservatoryISPCheckMatchesAllGroups and
// the integration suite's pg_get_constraintdef comparison. Idempotent via
// the pg_constraint probe (the pdbb_* named-CHECK idiom above).
func observatoryISPVocabSQL(table, constraint string) string {
	groups := append(isp.AllGroups(), isp.Other)
	quoted := make([]string, 0, len(groups))
	for _, g := range groups {
		quoted = append(quoted, "'"+strings.ReplaceAll(g, "'", "''")+"'")
	}
	return `DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='` + constraint + `') THEN
			ALTER TABLE ` + table + ` ADD CONSTRAINT ` + constraint + ` CHECK (
				(dimension_scope = 'lane' AND isp = '') OR
				(dimension_scope = 'lane_isp' AND isp IN (` + strings.Join(quoted, ", ") + `)));
		END IF;
	END $$`
}

// dobWidenISPVocabOtherSQL is the §5.0b widening migration, pinned verbatim
// from plan rev 4.1: commit 580f313 shipped dob_cohort_isp_vocab /
// dob_event_isp_vocab at the narrow (no-'other') vocabulary; this entry is
// pg_constraint-guarded drop-if-narrow / add-if-missing (idempotent; the
// fact tables are near-empty so validation is instant). A package-level
// constant so the §5.0 parity test can parse the vocabulary from the
// migration constant itself.
const dobWidenISPVocabOtherSQL = `DO $mig$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'dob_cohort_isp_vocab'
                 AND pg_get_constraintdef(oid) NOT LIKE '%''other''%') THEN
        ALTER TABLE partner_drip_send_cohort_daily DROP CONSTRAINT dob_cohort_isp_vocab;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'dob_cohort_isp_vocab') THEN
        ALTER TABLE partner_drip_send_cohort_daily ADD CONSTRAINT dob_cohort_isp_vocab CHECK (
            (dimension_scope = 'lane' AND isp = '') OR
            (dimension_scope = 'lane_isp' AND isp IN
             ('gmail','yahoo','aol','microsoft','apple','comcast','charter','att',
              'sbcglobal','cox','verizon','protonmail','zoho','other')));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'dob_event_isp_vocab'
                 AND pg_get_constraintdef(oid) NOT LIKE '%''other''%') THEN
        ALTER TABLE partner_drip_event_daily DROP CONSTRAINT dob_event_isp_vocab;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'dob_event_isp_vocab') THEN
        ALTER TABLE partner_drip_event_daily ADD CONSTRAINT dob_event_isp_vocab CHECK (
            (dimension_scope = 'lane' AND isp = '') OR
            (dimension_scope = 'lane_isp' AND isp IN
             ('gmail','yahoo','aol','microsoft','apple','comcast','charter','att',
              'sbcglobal','cox','verizon','protonmail','zoho','other')));
    END IF;
END $mig$;`

// dripSupplyMigrations are the REQ-118 Drip Supply Chain schema entries
// (docs/DRIP_SUPPLY_CHAIN_DESIGN.md §1), appended to the 5s-budget slice in
// runStartupMigrations. They live at package level, rather than inline in
// that slice's literal, for the same reason dobWidenISPVocabOtherSQL and
// observatoryISPVocabSQL do: a unit test parses the entries themselves
// (TestDripSupplyMigrationsAreIdempotentInForm) to pin that every statement
// is idempotent and singly-classifiable, with no database in the loop.
//
// ONE STATEMENT PER ENTRY, ALWAYS: migrationSkipProbe classifies an entry by
// its LEADING keywords (migration_skip.go:41), so a single string holding
// CREATE TABLE then CREATE INDEX is probed as CREATE TABLE — and once the
// table exists the probe skips the whole entry, so the index would silently
// never land. Every index and every seed is therefore its own entry.
//
// All of this is NEW-TABLE DDL plus one five-row seed: no existing table is
// touched here (the two partner_clean_queue columns and their constraint are
// send-path-adjacent and live in criticalSendPathDDL; idx_pcq_alloc scans the
// 13.7M-row queue heap and lives in concurrentIndexSpecs). CREATE TABLE on a
// table that does not exist takes no lock anything else can contend for and
// is O(1) catalog work, so every entry here is far inside the 5s budget on a
// prod-sized database, and every post-application boot is a to_regclass /
// pg_class catalog read via the skip probe.
//
// Ships DARK: nothing reads or writes these tables until the WP2+ services
// land behind DRIP_SUPPLY_CHAIN_MODE (§7 cutover, default off).
var dripSupplyMigrations = []struct {
	name string
	sql  string
}{
	// ── §1.1 Static contracts (four tables, one shape) ─────────────────
	// Shared columns: id/version/status/effective_at/superseded_at/
	// created_by/created_at/approved_by/approved_at/change_ledger_id/notes.
	// effective_at carries NO default on purpose — §1.1's rule is "missing
	// is a save error, never a default"; the contract writer sets the
	// Denver-midnight boundary explicitly (§7 step 1).
	//
	// NOT org-scoped, matching §1's rule "organization_id is omitted where
	// the sibling table omits it": verified 2026-09-03 against prod —
	// neither partner_clean_queue nor partner_datasets carries an
	// organization_id column, and lane/source subjects are their keys.
	// Per-(sending domain × ISP) minimum gap between sends to the SAME
	// recipient. Read by loadISPTouchPolicy (internal/api/isp_touch_policy.go)
	// once per planPMTAAudience. sending_domain '*' is the estate default; an
	// exact-domain row overrides it for that ISP. No row = no cap.
	// Operator 2026-09-04: Gmail was taking ~5 sends/recipient/day from one
	// domain and answering with 550-5.7.1 unsolicited-mail rejections.
	// 20h ≈ 1/day · 11h ≈ 2/day · 7h ≈ 3/day · DELETE the row for no cap.
	{"gmail_touch_policy_table", `CREATE TABLE IF NOT EXISTS mailing_isp_touch_policy (
		sending_domain TEXT NOT NULL,
		isp            TEXT NOT NULL,
		min_gap_hours  INT  NOT NULL CHECK (min_gap_hours >= 0),
		notes          TEXT NOT NULL DEFAULT '',
		updated_by     TEXT NOT NULL DEFAULT '',
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (sending_domain, isp)
	)`},
	{"gmail_touch_policy_seed", `INSERT INTO mailing_isp_touch_policy
		(sending_domain, isp, min_gap_hours, notes, updated_by)
		SELECT '*', 'gmail', 20,
		       'operator 2026-09-04: one message per recipient per day for Gmail only. Measured 5.0 sends/recipient/day, 550-5.7.1 unsolicited-mail rejections (quizfiesta 10.2% delivery vs historythinking 100%).',
		       'req-gmail-touch-policy'
		WHERE NOT EXISTS (SELECT 1 FROM mailing_isp_touch_policy WHERE sending_domain='*' AND isp='gmail')`},

	{"req118_create_drip_domain_contracts", `CREATE TABLE IF NOT EXISTS drip_domain_contracts (
		id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		sending_domain      TEXT NOT NULL,                       -- subject, e.g. 'em.discountblog.com'
		brand_code          TEXT NOT NULL DEFAULT '',
		version             INT  NOT NULL DEFAULT 1,
		status              TEXT NOT NULL DEFAULT 'draft'
			CHECK (status IN ('draft','approved','scheduled','active','superseded')),
		effective_at        TIMESTAMPTZ NOT NULL,
		superseded_at       TIMESTAMPTZ,
		created_by          TEXT NOT NULL DEFAULT '',
		created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		approved_by         TEXT,
		approved_at         TIMESTAMPTZ,
		change_ledger_id    TEXT NOT NULL DEFAULT '',
		notes               TEXT NOT NULL DEFAULT '',
		metadata            JSONB NOT NULL DEFAULT '{}'::jsonb,   -- standard contract metadata block (REQ-118 §1.5): refs, mutation, token
		token               TEXT  NOT NULL DEFAULT '',            -- integrity token (HMAC over canonical body+version); mediator verifies before honouring
		daily_max_by_isp    JSONB NOT NULL,                      -- every ISP class present; validated in Go (WP2)
		active_window_start TIME NOT NULL DEFAULT '01:00',
		active_window_end   TIME NOT NULL DEFAULT '20:00',
		interval_minutes    INT  NOT NULL DEFAULT 15,
		max_burst_intervals INT  NOT NULL DEFAULT 2,
		ramp_source         TEXT,                                -- 'sending_domain_cards' | 'operator'
		health_band         TEXT NOT NULL DEFAULT 'green'
			CHECK (health_band IN ('green','amber','red')),      -- operator/ramp-set policy (ruled 2026-09-03): red ⇒ 0, amber ⇒ 50% of contracted
		ramp_stage          TEXT NOT NULL DEFAULT ''             -- free text from the ramp job / operator, displayed only
	)`},
	{"req118_create_drip_dispatch_contracts", `CREATE TABLE IF NOT EXISTS drip_dispatch_contracts (
		id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		lane                   TEXT NOT NULL,                    -- subject = partner_datasets.vertical
		version                INT  NOT NULL DEFAULT 1,
		status                 TEXT NOT NULL DEFAULT 'draft'
			CHECK (status IN ('draft','approved','scheduled','active','superseded')),
		effective_at           TIMESTAMPTZ NOT NULL,
		superseded_at          TIMESTAMPTZ,
		created_by             TEXT NOT NULL DEFAULT '',
		created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		approved_by            TEXT,
		approved_at            TIMESTAMPTZ,
		change_ledger_id       TEXT NOT NULL DEFAULT '',
		notes                  TEXT NOT NULL DEFAULT '',
		metadata            JSONB NOT NULL DEFAULT '{}'::jsonb,   -- standard contract metadata block (REQ-118 §1.5): refs, mutation, token
		token               TEXT  NOT NULL DEFAULT '',            -- integrity token (HMAC over canonical body+version); mediator verifies before honouring
		operator_priority_tier INT  NOT NULL DEFAULT 2,          -- 1 first, 3 last, 9 test/exploration
		desired_daily_intros   JSONB NOT NULL,                   -- absent ISP = 0 (not wanted)
		demand_mode            TEXT NOT NULL DEFAULT 'target'
			CHECK (demand_mode IN ('target','consume_available')),
		daily_ceiling          INT,
		allowed_domains        TEXT[] NOT NULL,
		isp_exclusions         TEXT[] NOT NULL DEFAULT '{}',
		ladder_touches         INT  NOT NULL DEFAULT 5,
		ladder_gap_hours       INT  NOT NULL DEFAULT 24,
		followups_committed    BOOLEAN NOT NULL DEFAULT TRUE,
		max_intro_share        NUMERIC NOT NULL DEFAULT 0.40,
		exploration_share      NUMERIC NOT NULL DEFAULT 0
	)`},
	{"req118_create_drip_inventory_contracts", `CREATE TABLE IF NOT EXISTS drip_inventory_contracts (
		id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		lane                   TEXT NOT NULL,                    -- subject; NO sending target (replenishes to awards)
		version                INT  NOT NULL DEFAULT 1,
		status                 TEXT NOT NULL DEFAULT 'draft'
			CHECK (status IN ('draft','approved','scheduled','active','superseded')),
		effective_at           TIMESTAMPTZ NOT NULL,
		superseded_at          TIMESTAMPTZ,
		created_by             TEXT NOT NULL DEFAULT '',
		created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		approved_by            TEXT,
		approved_at            TIMESTAMPTZ,
		change_ledger_id       TEXT NOT NULL DEFAULT '',
		notes                  TEXT NOT NULL DEFAULT '',
		metadata            JSONB NOT NULL DEFAULT '{}'::jsonb,   -- standard contract metadata block (REQ-118 §1.5): refs, mutation, token
		token               TEXT  NOT NULL DEFAULT '',            -- integrity token (HMAC over canonical body+version); mediator verifies before honouring
		accepted_sources       TEXT[] NOT NULL,                  -- partner_datasets.slug values
		verdict_valid_days     INT  NOT NULL DEFAULT 60,
		eo_enabled             BOOLEAN NOT NULL DEFAULT TRUE,
		max_daily_eo_spend_usd NUMERIC NOT NULL DEFAULT 50,
		min_eo_order           INT  NOT NULL DEFAULT 1000,
		min_coverage_hours     INT  NOT NULL DEFAULT 8,
		target_coverage_hours  INT  NOT NULL DEFAULT 16,
		max_coverage_hours     INT  NOT NULL DEFAULT 36,
		remail_enabled         BOOLEAN NOT NULL DEFAULT FALSE,
		remail_after_days      INT  NOT NULL DEFAULT 7,
		remail_mode            TEXT NOT NULL DEFAULT 'full_ladder'
			CHECK (remail_mode IN ('full_ladder','single_touch')),
		max_remail_share       NUMERIC NOT NULL DEFAULT 0.25
	)`},
	{"req118_create_drip_source_contracts", `CREATE TABLE IF NOT EXISTS drip_source_contracts (
		id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		source_slug           TEXT NOT NULL,                     -- subject = partner_datasets.slug
		version               INT  NOT NULL DEFAULT 1,
		status                TEXT NOT NULL DEFAULT 'draft'
			CHECK (status IN ('draft','approved','scheduled','active','superseded')),
		effective_at          TIMESTAMPTZ NOT NULL,
		superseded_at         TIMESTAMPTZ,
		created_by            TEXT NOT NULL DEFAULT '',
		created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		approved_by           TEXT,
		approved_at           TIMESTAMPTZ,
		change_ledger_id      TEXT NOT NULL DEFAULT '',
		notes                 TEXT NOT NULL DEFAULT '',
		metadata            JSONB NOT NULL DEFAULT '{}'::jsonb,   -- standard contract metadata block (REQ-118 §1.5): refs, mutation, token
		token               TEXT  NOT NULL DEFAULT '',            -- integrity token (HMAC over canonical body+version); mediator verifies before honouring
		record_class          TEXT NOT NULL,                     -- 'auto_insurance' | 'mortgage' | ...
		eligible_isps         TEXT[] NOT NULL,
		max_daily_intake      INT,
		arrival_cadence       TEXT NOT NULL DEFAULT 'continuous',
		validated_on_arrival  BOOLEAN NOT NULL DEFAULT FALSE,
		record_max_age_days   INT,
		unit_acquisition_cost NUMERIC NOT NULL DEFAULT 0
	)`},
	// "Exactly one row per subject may be active at a time" (§1.1). A PARTIAL
	// UNIQUE index is the enforcement — superseded/draft history stays.
	{"req118_uq_drip_domain_contracts_active", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_domain_contracts_active ON drip_domain_contracts (sending_domain) WHERE status = 'active'`},
	{"req118_uq_drip_dispatch_contracts_active", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_dispatch_contracts_active ON drip_dispatch_contracts (lane) WHERE status = 'active'`},
	{"req118_uq_drip_inventory_contracts_active", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_inventory_contracts_active ON drip_inventory_contracts (lane) WHERE status = 'active'`},
	{"req118_uq_drip_source_contracts_active", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_source_contracts_active ON drip_source_contracts (source_slug) WHERE status = 'active'`},

	// ── §1.2 Dynamic records ───────────────────────────────────────────
	// The capacity ledger is APPEND-ONLY and counts MESSAGES, one row per
	// wave-level allocation — never per subscriber. idempotency_key is the
	// UNIQUE that makes acceptance test 2 ("a duplicate key returns the
	// existing allocation and consumes nothing") a database fact rather
	// than an application convention.
	{"req118_create_drip_capacity_ledger", `CREATE TABLE IF NOT EXISTS drip_capacity_ledger (
		allocation_id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		idempotency_key           TEXT NOT NULL UNIQUE,          -- domain|isp|lane|wave_key|domain_ver|dispatch_ver
		day                       DATE NOT NULL,                 -- Denver
		tick                      TIMESTAMPTZ NOT NULL,
		sending_domain            TEXT NOT NULL,
		isp                       TEXT NOT NULL,
		lane                      TEXT NOT NULL,
		touch_class               TEXT NOT NULL
			CHECK (touch_class IN ('intro','followup','remail')),
		domain_contract_version   INT  NOT NULL,
		dispatch_contract_version INT  NOT NULL,
		requested                 INT  NOT NULL,
		reserved                  INT  NOT NULL,
		committed                 INT  NOT NULL DEFAULT 0,
		released                  INT  NOT NULL DEFAULT 0,
		status                    TEXT NOT NULL
			CHECK (status IN ('reserved','committed','released','expired')),
		campaign_id               UUID,
		binding_reason            TEXT NOT NULL,                 -- domain_tokens|lane_demand|supply|governor:<name>|plan_share|requested|reserve_timeout|outside_window|no_balance|no_lane_balance
		release_reason            TEXT,                          -- set by Release()/ExpireStale(); binding_reason stays the grant's record
		domain_balance_after      INT  NOT NULL,
		lane_unfilled_after       INT  NOT NULL,
		created_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at                TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	{"req118_idx_dcl_day_domain_isp", `CREATE INDEX IF NOT EXISTS idx_drip_capacity_ledger_day_domain_isp ON drip_capacity_ledger (day, sending_domain, isp)`},
	{"req118_idx_dcl_day_lane_isp", `CREATE INDEX IF NOT EXISTS idx_drip_capacity_ledger_day_lane_isp ON drip_capacity_ledger (day, lane, isp)`},
	{"req118_idx_dcl_campaign", `CREATE INDEX IF NOT EXISTS idx_drip_capacity_ledger_campaign ON drip_capacity_ledger (campaign_id)`},
	{"req118_idx_dcl_reserved", `CREATE INDEX IF NOT EXISTS idx_drip_capacity_ledger_reserved ON drip_capacity_ledger (created_at) WHERE status = 'reserved'`},
	// The lockable running balance. This table exists for exactly one
	// reason (§1.2): so reserve() can SELECT … FOR UPDATE ONE row. Lock
	// order is domain balance then lane balance, always (§1.2).
	{"req118_create_drip_capacity_balance", `CREATE TABLE IF NOT EXISTS drip_capacity_balance (
		day              DATE NOT NULL,
		sending_domain   TEXT NOT NULL,
		isp              TEXT NOT NULL,
		contracted       INT  NOT NULL DEFAULT 0,   -- from the active domain contract
		effective        INT  NOT NULL DEFAULT 0,   -- min(contracted, governors), recomputed each tick
		effective_reason TEXT NOT NULL DEFAULT '',  -- which governor bound effective (empty = none); persisted so every instance/API sees it
		tokens           NUMERIC NOT NULL DEFAULT 0,
		reserved         INT  NOT NULL DEFAULT 0,
		committed        INT  NOT NULL DEFAULT 0,
		released         INT  NOT NULL DEFAULT 0,
		last_refill_tick TIMESTAMPTZ,
		PRIMARY KEY (day, sending_domain, isp)
	)`},
	{"req118_create_drip_lane_balance", `CREATE TABLE IF NOT EXISTS drip_lane_balance (
		day                 DATE NOT NULL,
		lane                TEXT NOT NULL,
		isp                 TEXT NOT NULL,
		desired             INT NOT NULL DEFAULT 0,
		awarded_firm        INT NOT NULL DEFAULT 0,
		awarded_provisional INT NOT NULL DEFAULT 0,
		reserved            INT NOT NULL DEFAULT 0,
		committed           INT NOT NULL DEFAULT 0,
		unfilled            INT NOT NULL DEFAULT 0,
		PRIMARY KEY (day, lane, isp)
	)`},
	// Append-only, batch-grained, counts RECORDS (never messages — the two
	// ledgers are in different units and must never be added together).
	{"req118_create_drip_supply_ledger", `CREATE TABLE IF NOT EXISTS drip_supply_ledger (
		entry_id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		occurred_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		lane                       TEXT NOT NULL,
		source_slug                TEXT NOT NULL,
		isp                        TEXT NOT NULL,
		event                      TEXT NOT NULL CHECK (event IN (
			'RECEIVED','PRECHECK_PASSED','SUPPRESSED','INTERNAL_INVALID',
			'VALIDATION_ORDERED','VALIDATION_VALID','VALIDATION_INVALID','VALIDATION_NO_VERDICT',
			'MAILABLE','REMAIL_ELIGIBLE','RESERVED_FOR_INTRO','CONSUMED','EXPIRED','RELEASED')),
		quantity                   INT NOT NULL,
		unit_cost                  NUMERIC NOT NULL DEFAULT 0,
		total_cost                 NUMERIC NOT NULL DEFAULT 0,
		batch_id                   UUID,                          -- partner_inbound_batches.id or an EO order id
		reservation_id             UUID,
		reason                     TEXT,
		source_contract_version    INT,
		inventory_contract_version INT
	)`},
	// The planner's frozen output, one row per day×lane×ISP×domain.
	{"req118_create_drip_daily_plan", `CREATE TABLE IF NOT EXISTS drip_daily_plan (
		day                 DATE NOT NULL,
		lane                TEXT NOT NULL,
		isp                 TEXT NOT NULL,
		sending_domain      TEXT NOT NULL,
		award_firm          INT NOT NULL DEFAULT 0,
		award_provisional   INT NOT NULL DEFAULT 0,
		followups_reserved  INT NOT NULL DEFAULT 0,
		plan_share          NUMERIC NOT NULL DEFAULT 0,
		rank                INT NOT NULL DEFAULT 0,
		rank_reason         TEXT NOT NULL DEFAULT '',
		unserved            INT NOT NULL DEFAULT 0,       -- §2.5 step 7: desired − firm − provisional for this cell
		unserved_reason     TEXT NOT NULL DEFAULT '',     -- supply | domain_capacity | max_intro_share | followup_reserve | negative_contribution | governor | no_contract
		supply_released     INT NOT NULL DEFAULT 0,       -- capacity awarded in step 5 that supply could not back and step 6b re-offered
		frozen_at           TIMESTAMPTZ,
		PRIMARY KEY (day, lane, isp, sending_domain)
	)`},
	// "Nothing is silent" (§1.2 / non-negotiable 2): one row per
	// tick×lane×pass, for EVERY lane, on EVERY tick. The grain is the
	// primary key so a retried tick updates its row instead of doubling it.
	{"req118_create_drip_tick_outcomes", `CREATE TABLE IF NOT EXISTS drip_tick_outcomes (
		tick        TIMESTAMPTZ NOT NULL,
		lane        TEXT NOT NULL,
		pass        TEXT NOT NULL,
		outcome     TEXT NOT NULL CHECK (outcome IN ('fired','skipped','zero','failed')),
		reason      TEXT NOT NULL DEFAULT '',
		caps_seen   JSONB NOT NULL DEFAULT '{}'::jsonb,
		claimed     INT NOT NULL DEFAULT 0,
		campaign_id UUID,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (tick, lane, pass)
	)`},
	// Audited operator entries for lanes whose revenue lives outside
	// Everflow. revision_of points at the row this one supersedes; entries
	// are never edited in place, so the audit trail survives.
	{"req118_create_drip_manual_revenue", `CREATE TABLE IF NOT EXISTS drip_manual_revenue (
		id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		lane               TEXT NOT NULL,
		revenue_date       DATE NOT NULL,
		attribution_start  DATE NOT NULL,
		attribution_end    DATE NOT NULL,
		amount             NUMERIC NOT NULL,
		source             TEXT NOT NULL DEFAULT '',
		reference          TEXT NOT NULL DEFAULT '',
		entered_by         TEXT NOT NULL DEFAULT '',
		entered_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		revision_of        UUID
	)`},
	{"req118_create_drip_cost_rates", `CREATE TABLE IF NOT EXISTS drip_cost_rates (
		key        TEXT PRIMARY KEY,
		value      NUMERIC,                                       -- NULL = not yet allocated (infra_monthly_usd)
		unit       TEXT NOT NULL DEFAULT '',
		updated_by TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	// SEPARATE ENTRY from the CREATE above on purpose (the seed_gmail_bans
	// precedent): migrationSkipProbe classifies by leading keyword, so a
	// combined CREATE+INSERT is probed as a CREATE and the seed would
	// silently never land once the table exists. INSERT … WHERE NOT EXISTS,
	// never upsert: an operator-corrected rate must never be reverted by a
	// boot. 5 rows, O(1), far inside the 5s budget.
	{"req118_seed_drip_cost_rates", `INSERT INTO drip_cost_rates (key, value, unit, updated_by)
		SELECT s.key, s.value, s.unit, s.updated_by FROM (VALUES
			('eo_per_verdict',      0.000244::numeric, 'usd_per_verdict', 'REQ-118'),
			('eo_list_per_verdict', 0.0006::numeric,   'usd_per_verdict', 'REQ-118'),
			('ses_per_message',     0.0001::numeric,   'usd_per_message', 'REQ-118'),
			('pmta_per_message',    0::numeric,        'usd_per_message', 'REQ-118'),
			('infra_monthly_usd',   NULL::numeric,     'usd_per_month',   'REQ-118')
		) AS s(key, value, unit, updated_by)
		WHERE NOT EXISTS (SELECT 1 FROM drip_cost_rates d WHERE d.key = s.key)`},

	// ── §7 step 2 shadow twins ─────────────────────────────────────────
	// MODE=shadow computes plans and reservations into these instead of the
	// live ledger (no locks on partner_clean_queue) for 3 operating days.
	// LIKE … INCLUDING ALL rather than a retyped body: "same columns" is
	// then a database guarantee, not a copy-paste convention that drifts
	// the first time a live column is added. Dropped 30 days after cutover
	// (§7 step 7). Must stay AFTER their base tables in this slice.
	{"req118_create_drip_capacity_ledger_shadow", `CREATE TABLE IF NOT EXISTS drip_capacity_ledger_shadow (LIKE drip_capacity_ledger INCLUDING ALL)`},
	{"req118_create_drip_daily_plan_shadow", `CREATE TABLE IF NOT EXISTS drip_daily_plan_shadow (LIKE drip_daily_plan INCLUDING ALL)`},
	{"req118_create_drip_supply_ledger_shadow", `CREATE TABLE IF NOT EXISTS drip_supply_ledger_shadow (LIKE drip_supply_ledger INCLUDING ALL)`},

	// ── §4 Economics (WP8) ─────────────────────────────────────────────
	// One row per Denver day × lane × ISP, recomputed nightly at 00:20 MT
	// for yesterday plus the 7 prior days (dripsupply.EconomicsWorker) —
	// the re-compute exists because `maturity` MOVES: a day flips from
	// 'incomplete' to 'mature' once it is 7 days old (§4 attribution
	// window), and late Everflow postbacks land inside that same window.
	//
	// Every money column is NUMERIC, never float: eCPMs are multiplied by
	// 1000 and summed across ~13 ISP classes × ~20 lanes, and binary
	// float would make the estate total depend on row order.
	//
	// Three columns are NULLABLE ON PURPOSE — "unknown renders as unknown,
	// never zero" (§6). infra_share is NULL until the operator supplies
	// infra_monthly_usd (§9 decision 6, seeded NULL); fully_loaded_ecpm is
	// NULL exactly when infra_share is; cleaning_value is NULL when
	// sample_ok is false, because a cleaning value computed off a
	// sub-threshold trailing window is noise the supply controller would
	// spend real EO dollars on (§2.6).
	//
	// No secondary index: the PK's leading `day` serves both readers —
	// ComputeLaneEconomics' per-day upsert and RankInputs' trailing-window
	// scan — and an unused index on a nightly-written table is dead weight.
	{"req118_create_drip_lane_economics", `CREATE TABLE IF NOT EXISTS drip_lane_economics (
		day               DATE NOT NULL,                          -- Denver day of the campaign's scheduled_at
		lane              TEXT NOT NULL,                          -- split_part(campaign name, ' ', 2)
		isp               TEXT NOT NULL,
		messages          INT  NOT NULL DEFAULT 0,                -- intros + followups
		intros            INT  NOT NULL DEFAULT 0,
		followups         INT  NOT NULL DEFAULT 0,
		verdicts          INT  NOT NULL DEFAULT 0,                -- EO verdicts ordered for this lane x ISP that day
		conversions       INT  NOT NULL DEFAULT 0,
		revenue_everflow  NUMERIC NOT NULL DEFAULT 0,
		revenue_manual    NUMERIC NOT NULL DEFAULT 0,
		send_cost         NUMERIC NOT NULL DEFAULT 0,
		eo_cost           NUMERIC NOT NULL DEFAULT 0,
		acquisition_cost  NUMERIC NOT NULL DEFAULT 0,
		infra_share       NUMERIC,                                -- NULL until infra_monthly_usd is set (§9 decision 6)
		gross_ecpm        NUMERIC NOT NULL DEFAULT 0,             -- revenue / messages x 1000
		contribution_ecpm NUMERIC NOT NULL DEFAULT 0,             -- (revenue - send) / messages x 1000
		cleaning_value    NUMERIC,                                -- NULL when sample_ok is false
		fully_loaded_ecpm NUMERIC,                                -- NULL when infra_share is NULL
		maturity          TEXT NOT NULL DEFAULT 'incomplete'
			CHECK (maturity IN ('mature','incomplete')),
		sample_ok         BOOLEAN NOT NULL DEFAULT FALSE,
		computed_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (day, lane, isp)
	)`},
}

// contractFulfillmentMigrations is the schema for the 2026-09-09 contract-
// fulfillment work (tasks/eng-team/findings/2026-09-09-contract-fulfillment-
// brief.md). ONE entry: WP-D's per domain x ISP x day fulfillment verdict.
//
// That it is one entry is the finding, not an oversight. The brief's other
// four schema-shaped asks (WP-B) were each checked against the live database
// and the dripsupply package on 2026-09-09 and every one of them is already
// expressible — see the WP-B block below. The 16 GB partner_clean_queue and
// the 86 GB mailing_campaign_queue are NOT touched at all.
//
// APPENDED AFTER dripSupplyMigrations, never inlined into the `migrations`
// literal above it: the verdict is read alongside drip_domain_contracts and
// drip_capacity_ledger, and keeping the whole drip-supply schema contiguous
// and in dependency order is what makes a fresh-database boot deterministic.
// (The inline literal runs BEFORE both appended slices.)
//
// VEHICLE — the 5s slice (runStartupMigrations), matching every other REQ-118
// table:
//
//   - CREATE TABLE on a table that does not exist is O(1) catalog work and
//     takes no lock anything else can contend for. It is not remotely near the
//     5s budget on a prod-sized database, and every later boot is a to_regclass
//     read via migrationSkipProbe.
//   - It is NOT send-path-critical: nothing in the send or claim path reads it,
//     and its only writer is the window-close verdict job. A boot that somehow
//     skipped it degrades the VERDICT; it does not stop mail. criticalSendPathDDL
//     is for schema the send path cannot run without (the 2026-06-10 rule), and
//     widening it dilutes that meaning.
//   - It needs no index beyond its primary key, so concurrentIndexSpecs has
//     nothing to do here.
var contractFulfillmentMigrations = []struct {
	name string
	sql  string
}{
	// ── WP-B: no DDL. Verified against the package on 2026-09-09 ───────
	// The short-mint anomaly needs NOTHING here. WP-B routes it through the
	// columns drip_tick_outcomes already has: pass='mint' (its own pass, so it
	// cannot collide with a wave's (tick, lane, pass) row), reason='short_mint'
	// / 'mint_on_promise' (the column has no CHECK), and the shortfall number in
	// caps_seen JSONB. A widened `outcome` CHECK was drafted here and DELETED:
	// outcomePriority (executor.go:236) is a 4-arm switch whose default arm is
	// priority 0, so a fifth outcome value would have been silently masked by
	// any other outcome landing on the same grain — schema permitting a value
	// the code demotes is worse than no schema at all.
	//
	// Likewise nothing is needed for the other four WP-B rules (verified in
	// prod, 2026-09-09):
	//   - explicit-zero balance rows: drip_lane_balance / drip_capacity_balance
	//     already key on (day, lane|domain, isp) with every counter DEFAULT 0, so
	//     a deliberate zero IS a row and an absent key IS the absence of one.
	//   - the zero-grant's NAMED reason: drip_capacity_ledger.binding_reason is
	//     TEXT with no CHECK — a new reason is a Go constant, not a migration.
	//   - window-close expiry of a reservation: status='expired' is already in
	//     the drip_capacity_ledger CHECK and release_reason is free text.
	//   - expiring the rows themselves: partner_clean_queue.terminal_reason and
	//     mailing_campaign_queue.error_message are both free text, and neither
	//     table's status column carries a CHECK. ZERO DDL on the 16 GB claim
	//     table and the 86 GB queue is the whole point.

	// ── WP-D: the fulfillment verdict ──────────────────────────────────
	// One row per Denver day x sending domain x ISP x mode — the CONTRACT's
	// grain, deliberately NOT carrying `lane`. The contract is a promise made
	// by a sending domain to an ISP; adding lane would make "the sum of the
	// rows" mean something other than "what we promised", which is exactly
	// the confusion the brief's over-delivery leak is made of. Per-lane
	// attribution is a join to drip_capacity_ledger (day, lane, isp), which
	// idx_drip_capacity_ledger_day_lane_isp already serves.
	//
	// A TABLE, not a VIEW. Three reasons, any one of which is decisive:
	//   1. `delivered` comes from ATHENA (ignite_analytics.email_events), not
	//      Postgres — a PG view cannot reach it.
	//   2. The verdict is a point-in-time judgement AT WINDOW CLOSE. A view
	//      recomputed next week against a re-stated ledger would silently
	//      rewrite history, and the whole point of the record is that a broken
	//      promise stays on the record.
	//   3. tolerance_pct is stored WITH the verdict, so changing the tolerance
	//      later cannot silently reinterpret yesterday's `fulfilled`.
	//
	// `mode` is in the PK rather than the design's shadow-twin idiom
	// (drip_capacity_ledger_shadow et al). Those twins exist because the LIVE
	// executor WRITES them and must not pollute the live ledger under
	// DRIP_SUPPLY_CHAIN_MODE=shadow. The verdict is DERIVED — one writer, one
	// query, `WHERE mode = $1` — so a twin would buy a second code path and
	// a LIKE-drift hazard for nothing. drip_contract_watch reads mode='shadow'
	// while DRIP_SUPPLY_CHAIN_MODE=shadow (the brief's false-alarm fix).
	//
	// `delivered` AND `minted` are NULLABLE ON PURPOSE — the drip_lane_economics
	// rule, "unknown renders as unknown, never zero" (§6, METRIC_CONTRACT).
	//   - delivered: Microsoft's confirmation lags ~3h and an Athena read can
	//     simply fail; a 0 there reads as a total delivery failure and pages
	//     someone.
	//   - minted: under DRIP_SUPPLY_CHAIN_MODE=off, or for a domain x ISP with
	//     no ledger row at all (WP-D's 2026-09-08 run:
	//     em.learnpersonalloans.com x apple, reason `no_ledger_surface`), the
	//     mint count is genuinely UNKNOWN. NOT NULL DEFAULT 0 would collapse
	//     "we never looked" into "we minted nothing" — and since the verdict
	//     compares minted against promised, that manufactures a 100% `under`
	//     anomaly out of an absence of data. A NULL cannot be judged, which is
	//     the correct behaviour: status stays `pending` / `no_contract`.
	// `promised` and `sent` stay NOT NULL: promised is the contract itself (an
	// absent contract is the separate `no_contract` status, not a NULL), and
	// sent is a PG COUNT that is always answerable.
	//
	// No secondary index: ~27 domains x ~13 ISP classes x 2 modes = ~700 rows
	// a day, and the PK's leading `day` serves both readers (the window-close
	// upsert and the Supply tab's per-day / trailing-window scan). An unused
	// index on a once-a-day-written table is dead weight.
	{"reqcf_create_drip_fulfillment_verdict", `CREATE TABLE IF NOT EXISTS drip_fulfillment_verdict (
		day                     DATE NOT NULL,                     -- Denver day of the contract window
		sending_domain          TEXT NOT NULL,
		isp                     TEXT NOT NULL,
		mode                    TEXT NOT NULL DEFAULT 'live'
			CHECK (mode IN ('live','shadow')),                     -- which ledger the numbers were read from
		domain_contract_version INT  NOT NULL DEFAULT 0,           -- the drip_domain_contracts version that made the promise
		promised                INT  NOT NULL DEFAULT 0,           -- daily_max_by_isp[isp] of the active contract
		minted                  INT,                               -- rows minted (fresh + engaged pad); NULL = no ledger surface / mode=off, NEVER 0
		sent                    INT  NOT NULL DEFAULT 0,           -- PG: messages that actually left inside the window
		delivered               INT,                               -- LAKE (source IN ('pmta','ses','kumo')); NULL = not yet known, NEVER 0
		delivered_source        TEXT NOT NULL DEFAULT '',          -- 'lake' when delivered is populated, empty while unknown
		tolerance_pct           NUMERIC NOT NULL DEFAULT 0.05,     -- the tolerance THIS verdict was judged with (operator: +/-5%)
		status                  TEXT NOT NULL DEFAULT 'pending'
			CHECK (status IN ('pending','fulfilled','under','over','no_contract')),
		reason                  TEXT NOT NULL DEFAULT '',          -- under:<reason> / over:<producer>; empty when fulfilled
		window_closed_at        TIMESTAMPTZ,                       -- when the contract window for this cell closed
		computed_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (day, sending_domain, isp, mode)
	)`},
}

// nxPoolKeepTriggerSQL closes the boot window the final pass below only repairs.
// Between the in-place repoint and the final pass, 15 legacy migrations (the
// /25 generator phase6_seed_all_ips, the may08/may09 reassigns, phase12/14/19,
// aug26 …) move nx addresses back to '<brand>-<isp>-pool'. The send workers are
// already running, so every nx profile's vmtaPool read an EMPTY pool for that
// window, cached it, and failed its sends terminally with "no sending IPs
// configured" (571 at 02:49Z + 75 at 02:50Z on the :1247 boot, 12 nx profiles).
// While the startup-migration session is running (GUC jarvis.startup_migration=on,
// set by runStartupMigrations' execSQL), an UPDATE may not move an address OUT of
// an nx '<token>-general-pool' (regex == exactly the 223 repoint targets,
// verified 2026-11-11) into a non-nx pool. Any other session — admin handlers,
// pool isolation, agents — is untouched. BEFORE UPDATE OF pool_id: the per-send
// last_sent_at UPDATE never fires it.
const nxPoolKeepFnSQL = `
CREATE OR REPLACE FUNCTION mailing_ip_keep_nx_pool() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
    IF current_setting('jarvis.startup_migration', true) = 'on'
       AND OLD.pool_id IS NOT NULL
       AND NEW.pool_id IS DISTINCT FROM OLD.pool_id
       AND EXISTS (SELECT 1 FROM mailing_ip_pools p WHERE p.id = OLD.pool_id AND p.name ~ '^[a-z]{4,6}-general-pool$')
       AND NOT EXISTS (SELECT 1 FROM mailing_ip_pools p WHERE p.id = NEW.pool_id AND p.name ~ '^[a-z]{4,6}-general-pool$')
    THEN
        NEW.pool_id := OLD.pool_id;
    END IF;
    RETURN NEW;
END
$fn$`

const nxPoolKeepTriggerSQL = `
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_mailing_ip_keep_nx_pool'
                   AND tgrelid = 'mailing_ip_addresses'::regclass) THEN
        CREATE TRIGGER trg_mailing_ip_keep_nx_pool
            BEFORE UPDATE OF pool_id ON mailing_ip_addresses
            FOR EACH ROW EXECUTE FUNCTION mailing_ip_keep_nx_pool();
    END IF;
END $$`

// nxWaveIPRepointSQL points the nx wave-domain addresses at their
// '<brand><tok>-general-pool'. It runs TWICE per boot on purpose: once in
// place (nx_wave_ip_repoint_20260918, after the pools are created) and again
// as the LAST startup migration (nx_wave_ip_repoint_20260918_final_pass),
// because the legacy DO-blocks further down assign explicit 144.225.178.x
// addresses to '<brand>-{isp,general}-pool' by hard-coded lists on every boot
// and were undoing this repoint: six deploys on 2026-09-20/21 left 199 of 425
// nx addresses in an nx pool and 34,344 NX cold sends failed with "no sending
// IPs configured for profile" (brain #3702). Idempotent; the probe cannot
// classify it, so it costs one UPDATE per boot (rows already in place = 0).
const nxWaveIPRepointSQL = `
UPDATE mailing_ip_addresses a
SET pool_id = p.id, updated_at = NOW()
FROM (VALUES

    ('16.217.96.209', 'aadpg-general-pool'),
    ('16.217.96.216', 'aadpg-general-pool'),
    ('16.217.96.217', 'aadls-general-pool'),
    ('16.217.96.76', 'bccrp-general-pool'),
    ('16.217.96.77', 'bccrp-general-pool'),
    ('16.217.96.78', 'bccgk-general-pool'),
    ('16.217.96.79', 'bccgk-general-pool'),
    ('16.217.96.80', 'bccru-general-pool'),
    ('16.217.96.81', 'bccru-general-pool'),
    ('16.217.96.82', 'bccpz-general-pool'),
    ('16.217.96.83', 'bccpz-general-pool'),
    ('16.217.96.84', 'bccrk-general-pool'),
    ('16.217.96.85', 'bccrk-general-pool'),
    ('16.217.96.86', 'bccct-general-pool'),
    ('16.217.96.87', 'bccct-general-pool'),
    ('16.217.96.88', 'bccxa-general-pool'),
    ('16.217.96.89', 'bccxa-general-pool'),
    ('16.217.96.90', 'bccax-general-pool'),
    ('16.217.96.91', 'bccax-general-pool'),
    ('16.217.96.92', 'bccgp-general-pool'),
    ('16.217.96.93', 'bccgp-general-pool'),
    ('16.217.96.94', 'bccrs-general-pool'),
    ('16.217.96.95', 'bccrs-general-pool'),
    ('16.217.96.97', 'bccon-general-pool'),
    ('144.225.178.51', 'bwus-general-pool'),
    ('144.225.178.52', 'bwus-general-pool'),
    ('144.225.178.53', 'bwyr-general-pool'),
    ('144.225.178.90', 'cioj-general-pool'),
    ('144.225.178.96', 'cioj-general-pool'),
    ('144.225.178.114', 'cigu-general-pool'),
    ('144.225.178.54', 'cpur-general-pool'),
    ('144.225.178.118', 'cpur-general-pool'),
    ('144.225.178.119', 'cppp-general-pool'),
    ('144.225.178.0', 'dbpf-general-pool'),
    ('144.225.178.1', 'dbpf-general-pool'),
    ('144.225.178.2', 'dbgr-general-pool'),
    ('144.225.178.3', 'dbgr-general-pool'),
    ('144.225.178.4', 'dbil-general-pool'),
    ('144.225.178.5', 'dbil-general-pool'),
    ('144.225.178.6', 'dbal-general-pool'),
    ('144.225.178.7', 'dbal-general-pool'),
    ('144.225.178.8', 'dbae-general-pool'),
    ('144.225.178.9', 'dbae-general-pool'),
    ('144.225.178.10', 'dbam-general-pool'),
    ('144.225.178.11', 'dbam-general-pool'),
    ('144.225.178.12', 'dbqi-general-pool'),
    ('144.225.178.13', 'dbqi-general-pool'),
    ('144.225.178.14', 'dbiy-general-pool'),
    ('144.225.178.15', 'dbiy-general-pool'),
    ('144.225.178.16', 'dbaa-general-pool'),
    ('144.225.178.17', 'dbaa-general-pool'),
    ('144.225.178.18', 'dbjt-general-pool'),
    ('144.225.178.19', 'dbjt-general-pool'),
    ('144.225.178.20', 'dbdc-general-pool'),
    ('144.225.178.21', 'dbdc-general-pool'),
    ('144.225.178.22', 'dbwn-general-pool'),
    ('144.225.178.23', 'dbwn-general-pool'),
    ('144.225.178.24', 'dbnn-general-pool'),
    ('144.225.178.25', 'dbnn-general-pool'),
    ('144.225.178.27', 'dbdx-general-pool'),
    ('144.225.178.28', 'dbdx-general-pool'),
    ('144.225.178.29', 'dbmh-general-pool'),
    ('144.225.178.30', 'dbmh-general-pool'),
    ('144.225.178.31', 'dbkm-general-pool'),
    ('144.225.178.33', 'dbkm-general-pool'),
    ('144.225.178.34', 'dbhk-general-pool'),
    ('144.225.178.35', 'dbhk-general-pool'),
    ('144.225.178.36', 'dbez-general-pool'),
    ('144.225.178.37', 'dbez-general-pool'),
    ('144.225.178.38', 'dbjy-general-pool'),
    ('144.225.178.39', 'dbjy-general-pool'),
    ('144.225.178.40', 'dbsx-general-pool'),
    ('144.225.178.41', 'dbsx-general-pool'),
    ('144.225.178.42', 'dbcm-general-pool'),
    ('144.225.178.43', 'dbcm-general-pool'),
    ('144.225.178.44', 'dbsq-general-pool'),
    ('144.225.178.45', 'dbsq-general-pool'),
    ('144.225.178.46', 'dbfp-general-pool'),
    ('144.225.178.47', 'dbfp-general-pool'),
    ('144.225.178.48', 'dbwm-general-pool'),
    ('144.225.178.49', 'dbwm-general-pool'),
    ('144.225.178.55', 'dbgs-general-pool'),
    ('144.225.178.115', 'fcot-general-pool'),
    ('144.225.178.116', 'fcot-general-pool'),
    ('144.225.178.117', 'fcrc-general-pool'),
    ('16.217.96.164', 'fthuz-general-pool'),
    ('16.217.96.165', 'fthuz-general-pool'),
    ('16.217.96.166', 'fthho-general-pool'),
    ('16.217.96.167', 'fthho-general-pool'),
    ('16.217.96.168', 'fthag-general-pool'),
    ('16.217.96.169', 'fthag-general-pool'),
    ('16.217.96.170', 'fthnw-general-pool'),
    ('16.217.96.171', 'fthnw-general-pool'),
    ('16.217.96.172', 'fthnd-general-pool'),
    ('16.217.96.173', 'fthnd-general-pool'),
    ('16.217.96.174', 'fthto-general-pool'),
    ('16.217.96.175', 'fthto-general-pool'),
    ('16.217.96.176', 'fthpx-general-pool'),
    ('16.217.96.177', 'fthpx-general-pool'),
    ('16.217.96.178', 'fthmz-general-pool'),
    ('16.217.96.179', 'fthmz-general-pool'),
    ('16.217.96.180', 'fthgm-general-pool'),
    ('16.217.96.181', 'fthgm-general-pool'),
    ('16.217.96.182', 'fthma-general-pool'),
    ('16.217.96.183', 'fthma-general-pool'),
    ('16.217.96.185', 'fthvp-general-pool'),
    ('16.217.96.231', 'hfcbl-general-pool'),
    ('16.217.96.238', 'hfcbl-general-pool'),
    ('16.217.96.239', 'hfcox-general-pool'),
    ('16.217.96.142', 'hljzk-general-pool'),
    ('16.217.96.143', 'hljzk-general-pool'),
    ('16.217.96.144', 'hljfr-general-pool'),
    ('16.217.96.145', 'hljfr-general-pool'),
    ('16.217.96.146', 'hljyh-general-pool'),
    ('16.217.96.147', 'hljyh-general-pool'),
    ('16.217.96.148', 'hljhi-general-pool'),
    ('16.217.96.149', 'hljhi-general-pool'),
    ('16.217.96.150', 'hljww-general-pool'),
    ('16.217.96.151', 'hljww-general-pool'),
    ('16.217.96.152', 'hljdk-general-pool'),
    ('16.217.96.153', 'hljdk-general-pool'),
    ('16.217.96.154', 'hljfz-general-pool'),
    ('16.217.96.155', 'hljfz-general-pool'),
    ('16.217.96.156', 'hljvv-general-pool'),
    ('16.217.96.157', 'hljvv-general-pool'),
    ('16.217.96.158', 'hljzz-general-pool'),
    ('16.217.96.159', 'hljzz-general-pool'),
    ('16.217.96.160', 'hljfk-general-pool'),
    ('16.217.96.161', 'hljfk-general-pool'),
    ('16.217.96.162', 'hljqk-general-pool'),
    ('16.217.96.163', 'hljqk-general-pool'),
    ('144.225.178.128', 'htjk-general-pool'),
    ('144.225.178.129', 'htjk-general-pool'),
    ('144.225.178.130', 'htps-general-pool'),
    ('144.225.178.131', 'htps-general-pool'),
    ('144.225.178.132', 'htux-general-pool'),
    ('144.225.178.133', 'htux-general-pool'),
    ('144.225.178.134', 'htck-general-pool'),
    ('144.225.178.135', 'htck-general-pool'),
    ('144.225.178.136', 'htqn-general-pool'),
    ('144.225.178.137', 'htqn-general-pool'),
    ('144.225.178.138', 'htfi-general-pool'),
    ('144.225.178.139', 'htfi-general-pool'),
    ('144.225.178.140', 'htbb-general-pool'),
    ('144.225.178.142', 'htbb-general-pool'),
    ('144.225.178.143', 'htat-general-pool'),
    ('144.225.178.144', 'htat-general-pool'),
    ('144.225.178.145', 'htna-general-pool'),
    ('144.225.178.146', 'htna-general-pool'),
    ('144.225.178.147', 'htwe-general-pool'),
    ('144.225.178.148', 'htwe-general-pool'),
    ('144.225.178.149', 'hthw-general-pool'),
    ('144.225.178.150', 'hthw-general-pool'),
    ('144.225.178.151', 'htub-general-pool'),
    ('144.225.178.152', 'htub-general-pool'),
    ('144.225.178.153', 'htye-general-pool'),
    ('144.225.178.154', 'htye-general-pool'),
    ('144.225.178.155', 'htmu-general-pool'),
    ('144.225.178.156', 'htmu-general-pool'),
    ('144.225.178.157', 'htij-general-pool'),
    ('144.225.178.166', 'htij-general-pool'),
    ('144.225.178.167', 'htib-general-pool'),
    ('144.225.178.168', 'htib-general-pool'),
    ('144.225.178.169', 'htyu-general-pool'),
    ('144.225.178.170', 'htyu-general-pool'),
    ('144.225.178.171', 'htwc-general-pool'),
    ('144.225.178.172', 'htwc-general-pool'),
    ('144.225.178.173', 'htjj-general-pool'),
    ('144.225.178.174', 'htjj-general-pool'),
    ('144.225.178.175', 'htly-general-pool'),
    ('144.225.178.176', 'htly-general-pool'),
    ('144.225.178.177', 'htvr-general-pool'),
    ('144.225.178.178', 'htvr-general-pool'),
    ('144.225.178.179', 'htph-general-pool'),
    ('16.217.96.186', 'htmnz-general-pool'),
    ('16.217.96.187', 'htmnz-general-pool'),
    ('16.217.96.188', 'htmwb-general-pool'),
    ('16.217.96.189', 'htmwb-general-pool'),
    ('16.217.96.190', 'htmhj-general-pool'),
    ('16.217.96.191', 'htmhj-general-pool'),
    ('16.217.96.192', 'htmhh-general-pool'),
    ('16.217.96.193', 'htmhh-general-pool'),
    ('16.217.96.194', 'htmju-general-pool'),
    ('16.217.96.195', 'htmju-general-pool'),
    ('16.217.96.196', 'htmdv-general-pool'),
    ('16.217.96.197', 'htmdv-general-pool'),
    ('16.217.96.198', 'htmpq-general-pool'),
    ('16.217.96.199', 'htmpq-general-pool'),
    ('16.217.96.200', 'htmnq-general-pool'),
    ('16.217.96.201', 'htmnq-general-pool'),
    ('16.217.96.202', 'htmld-general-pool'),
    ('16.217.96.203', 'htmld-general-pool'),
    ('16.217.96.204', 'htmbw-general-pool'),
    ('16.217.96.205', 'htmbw-general-pool'),
    ('16.217.96.207', 'htmik-general-pool'),
    ('144.225.178.188', 'hwed-general-pool'),
    ('144.225.178.158', 'lpif-general-pool'),
    ('144.225.178.165', 'lpif-general-pool'),
    ('144.225.178.185', 'lpug-general-pool'),
    ('15.204.38.175', 'mhtu-general-pool'),
    ('144.225.178.192', 'mhtu-general-pool'),
    ('144.225.178.193', 'mhaw-general-pool'),
    ('144.225.178.194', 'mhaw-general-pool'),
    ('144.225.178.195', 'mhuv-general-pool'),
    ('144.225.178.196', 'mhuv-general-pool'),
    ('144.225.178.197', 'mhnl-general-pool'),
    ('144.225.178.198', 'mhnl-general-pool'),
    ('144.225.178.199', 'mhkx-general-pool'),
    ('144.225.178.200', 'mhkx-general-pool'),
    ('144.225.178.201', 'mhlr-general-pool'),
    ('144.225.178.204', 'mhlr-general-pool'),
    ('144.225.178.206', 'mhnk-general-pool'),
    ('144.225.178.207', 'mhnk-general-pool'),
    ('144.225.178.208', 'mhfe-general-pool'),
    ('144.225.178.209', 'mhfe-general-pool'),
    ('144.225.178.210', 'mhro-general-pool'),
    ('144.225.178.211', 'mhro-general-pool'),
    ('144.225.178.212', 'mhtc-general-pool'),
    ('144.225.178.213', 'mhtc-general-pool'),
    ('144.225.178.214', 'mhba-general-pool'),
    ('144.225.178.215', 'mhba-general-pool'),
    ('144.225.178.216', 'mhbr-general-pool'),
    ('144.225.178.217', 'mhbr-general-pool'),
    ('144.225.178.218', 'mhpd-general-pool'),
    ('144.225.178.219', 'mhpd-general-pool'),
    ('144.225.178.220', 'mhex-general-pool'),
    ('144.225.178.221', 'mhex-general-pool'),
    ('144.225.178.223', 'mhol-general-pool'),
    ('144.225.178.227', 'mhol-general-pool'),
    ('144.225.178.228', 'mhko-general-pool'),
    ('144.225.178.230', 'mhko-general-pool'),
    ('144.225.178.231', 'mhpc-general-pool'),
    ('144.225.178.232', 'mhpc-general-pool'),
    ('144.225.178.233', 'mhzu-general-pool'),
    ('144.225.178.234', 'mhzu-general-pool'),
    ('144.225.178.235', 'mhau-general-pool'),
    ('144.225.178.236', 'mhau-general-pool'),
    ('144.225.178.237', 'mhqt-general-pool'),
    ('144.225.178.238', 'mhqt-general-pool'),
    ('144.225.178.239', 'mhwg-general-pool'),
    ('144.225.178.240', 'mhwg-general-pool'),
    ('144.225.178.241', 'mhtr-general-pool'),
    ('144.225.178.242', 'mhtr-general-pool'),
    ('144.225.178.243', 'mhfw-general-pool'),
    ('144.225.178.244', 'mhfw-general-pool'),
    ('144.225.178.245', 'mhix-general-pool'),
    ('144.225.178.246', 'mhix-general-pool'),
    ('144.225.178.247', 'mhlg-general-pool'),
    ('144.225.178.248', 'mhlg-general-pool'),
    ('16.217.96.10', 'mpfwj-general-pool'),
    ('16.217.96.11', 'mpfwj-general-pool'),
    ('16.217.96.12', 'mpfjl-general-pool'),
    ('16.217.96.13', 'mpfjl-general-pool'),
    ('16.217.96.14', 'mpfee-general-pool'),
    ('16.217.96.15', 'mpfee-general-pool'),
    ('16.217.96.16', 'mpfws-general-pool'),
    ('16.217.96.17', 'mpfws-general-pool'),
    ('16.217.96.18', 'mpfkq-general-pool'),
    ('16.217.96.19', 'mpfkq-general-pool'),
    ('16.217.96.20', 'mpfxr-general-pool'),
    ('16.217.96.21', 'mpfxr-general-pool'),
    ('16.217.96.22', 'mpfwo-general-pool'),
    ('16.217.96.23', 'mpfwo-general-pool'),
    ('16.217.96.24', 'mpfep-general-pool'),
    ('16.217.96.25', 'mpfep-general-pool'),
    ('16.217.96.26', 'mpfou-general-pool'),
    ('16.217.96.27', 'mpfou-general-pool'),
    ('16.217.96.28', 'mpfyn-general-pool'),
    ('16.217.96.29', 'mpfyn-general-pool'),
    ('16.217.96.31', 'mpfec-general-pool'),
    ('144.225.178.26', 'mrvi-general-pool'),
    ('144.225.178.32', 'mrvi-general-pool'),
    ('144.225.178.50', 'mrdg-general-pool'),
    ('16.217.96.32', 'pdpy-general-pool'),
    ('16.217.96.33', 'pdpy-general-pool'),
    ('16.217.96.34', 'pdzv-general-pool'),
    ('16.217.96.35', 'pdzv-general-pool'),
    ('16.217.96.36', 'pdlh-general-pool'),
    ('16.217.96.37', 'pdlh-general-pool'),
    ('16.217.96.38', 'pdoh-general-pool'),
    ('16.217.96.39', 'pdoh-general-pool'),
    ('16.217.96.40', 'pdhm-general-pool'),
    ('16.217.96.41', 'pdhm-general-pool'),
    ('16.217.96.42', 'pdvj-general-pool'),
    ('16.217.96.43', 'pdvj-general-pool'),
    ('16.217.96.44', 'pdab-general-pool'),
    ('16.217.96.45', 'pdab-general-pool'),
    ('16.217.96.46', 'pdxn-general-pool'),
    ('16.217.96.47', 'pdxn-general-pool'),
    ('16.217.96.48', 'pdsh-general-pool'),
    ('16.217.96.49', 'pdsh-general-pool'),
    ('16.217.96.50', 'pdof-general-pool'),
    ('16.217.96.51', 'pdof-general-pool'),
    ('16.217.96.52', 'pdcv-general-pool'),
    ('16.217.96.53', 'pdcv-general-pool'),
    ('15.204.22.191', 'qfbe-general-pool'),
    ('144.225.178.64', 'qfbe-general-pool'),
    ('144.225.178.65', 'qfcs-general-pool'),
    ('144.225.178.66', 'qfcs-general-pool'),
    ('144.225.178.67', 'qfaf-general-pool'),
    ('144.225.178.68', 'qfaf-general-pool'),
    ('144.225.178.69', 'qfua-general-pool'),
    ('144.225.178.70', 'qfua-general-pool'),
    ('144.225.178.71', 'qfta-general-pool'),
    ('144.225.178.72', 'qfta-general-pool'),
    ('144.225.178.73', 'qfqj-general-pool'),
    ('144.225.178.74', 'qfqj-general-pool'),
    ('144.225.178.75', 'qfbs-general-pool'),
    ('144.225.178.76', 'qfbs-general-pool'),
    ('144.225.178.77', 'qfjw-general-pool'),
    ('144.225.178.78', 'qfjw-general-pool'),
    ('144.225.178.79', 'qfdl-general-pool'),
    ('144.225.178.80', 'qfdl-general-pool'),
    ('144.225.178.81', 'qfdm-general-pool'),
    ('144.225.178.82', 'qfdm-general-pool'),
    ('144.225.178.83', 'qfdt-general-pool'),
    ('144.225.178.84', 'qfdt-general-pool'),
    ('144.225.178.85', 'qfrv-general-pool'),
    ('144.225.178.86', 'qfrv-general-pool'),
    ('144.225.178.87', 'qfyp-general-pool'),
    ('144.225.178.88', 'qfyp-general-pool'),
    ('144.225.178.89', 'qfya-general-pool'),
    ('144.225.178.91', 'qfya-general-pool'),
    ('144.225.178.92', 'qfad-general-pool'),
    ('144.225.178.93', 'qfad-general-pool'),
    ('144.225.178.94', 'qfwt-general-pool'),
    ('144.225.178.95', 'qfwt-general-pool'),
    ('144.225.178.97', 'qfrm-general-pool'),
    ('144.225.178.98', 'qfrm-general-pool'),
    ('144.225.178.99', 'qfav-general-pool'),
    ('144.225.178.100', 'qfav-general-pool'),
    ('144.225.178.101', 'qfqg-general-pool'),
    ('144.225.178.102', 'qfqg-general-pool'),
    ('144.225.178.103', 'qflo-general-pool'),
    ('144.225.178.104', 'qflo-general-pool'),
    ('144.225.178.105', 'qfmb-general-pool'),
    ('144.225.178.106', 'qfmb-general-pool'),
    ('144.225.178.107', 'qfzt-general-pool'),
    ('144.225.178.108', 'qfzt-general-pool'),
    ('144.225.178.109', 'qfsi-general-pool'),
    ('144.225.178.110', 'qfsi-general-pool'),
    ('144.225.178.111', 'qfob-general-pool'),
    ('144.225.178.112', 'qfob-general-pool'),
    ('144.225.178.113', 'qfgd-general-pool'),
    ('144.225.178.120', 'qfgd-general-pool'),
    ('144.225.178.222', 'rbhp-general-pool'),
    ('144.225.178.229', 'rbhp-general-pool'),
    ('144.225.178.249', 'rbaz-general-pool'),
    ('144.225.178.189', 'rruc-general-pool'),
    ('144.225.178.190', 'rruc-general-pool'),
    ('144.225.178.191', 'rrgo-general-pool'),
    ('16.217.96.54', 'trgz-general-pool'),
    ('16.217.96.55', 'trgz-general-pool'),
    ('16.217.96.56', 'troi-general-pool'),
    ('16.217.96.57', 'troi-general-pool'),
    ('16.217.96.58', 'trvn-general-pool'),
    ('16.217.96.59', 'trvn-general-pool'),
    ('16.217.96.60', 'trks-general-pool'),
    ('16.217.96.61', 'trks-general-pool'),
    ('16.217.96.62', 'trkh-general-pool'),
    ('16.217.96.63', 'trkh-general-pool'),
    ('16.217.96.64', 'trlz-general-pool'),
    ('16.217.96.65', 'trlz-general-pool'),
    ('16.217.96.66', 'trhc-general-pool'),
    ('16.217.96.67', 'trhc-general-pool'),
    ('16.217.96.68', 'trow-general-pool'),
    ('16.217.96.69', 'trow-general-pool'),
    ('16.217.96.70', 'tryb-general-pool'),
    ('16.217.96.71', 'tryb-general-pool'),
    ('16.217.96.72', 'trdr-general-pool'),
    ('16.217.96.73', 'trdr-general-pool'),
    ('16.217.96.74', 'trdn-general-pool'),
    ('16.217.96.75', 'trdn-general-pool'),
    ('144.225.178.250', 'ttqb-general-pool'),
    ('144.225.178.251', 'ttqb-general-pool'),
    ('144.225.178.252', 'ttsr-general-pool'),
    ('16.217.96.98', 'usfxv-general-pool'),
    ('16.217.96.99', 'usfxv-general-pool'),
    ('16.217.96.100', 'usfge-general-pool'),
    ('16.217.96.101', 'usfge-general-pool'),
    ('16.217.96.102', 'usftx-general-pool'),
    ('16.217.96.103', 'usftx-general-pool'),
    ('16.217.96.104', 'usfzh-general-pool'),
    ('16.217.96.105', 'usfzh-general-pool'),
    ('16.217.96.106', 'usfis-general-pool'),
    ('16.217.96.107', 'usfis-general-pool'),
    ('16.217.96.108', 'usfen-general-pool'),
    ('16.217.96.109', 'usfen-general-pool'),
    ('16.217.96.110', 'usfvg-general-pool'),
    ('16.217.96.111', 'usfvg-general-pool'),
    ('16.217.96.112', 'usfrx-general-pool'),
    ('16.217.96.113', 'usfrx-general-pool'),
    ('16.217.96.114', 'usffq-general-pool'),
    ('16.217.96.115', 'usffq-general-pool'),
    ('16.217.96.116', 'usfcy-general-pool'),
    ('16.217.96.117', 'usfcy-general-pool'),
    ('16.217.96.118', 'usfhz-general-pool'),
    ('16.217.96.119', 'usfhz-general-pool'),
    ('144.225.178.202', 'wfay-general-pool'),
    ('144.225.178.203', 'wfay-general-pool'),
    ('144.225.178.205', 'wfef-general-pool'),
    ('16.217.96.120', 'yfbud-general-pool'),
    ('16.217.96.121', 'yfbud-general-pool'),
    ('16.217.96.122', 'yfbnm-general-pool'),
    ('16.217.96.123', 'yfbnm-general-pool'),
    ('16.217.96.124', 'yfbuw-general-pool'),
    ('16.217.96.125', 'yfbuw-general-pool'),
    ('16.217.96.126', 'yfbvs-general-pool'),
    ('16.217.96.127', 'yfbvs-general-pool'),
    ('16.217.96.128', 'yfbjn-general-pool'),
    ('16.217.96.129', 'yfbjn-general-pool'),
    ('16.217.96.130', 'yfbeb-general-pool'),
    ('16.217.96.131', 'yfbeb-general-pool'),
    ('16.217.96.132', 'yfbbx-general-pool'),
    ('16.217.96.133', 'yfbbx-general-pool'),
    ('16.217.96.134', 'yfbzw-general-pool'),
    ('16.217.96.135', 'yfbzw-general-pool'),
    ('16.217.96.136', 'yfbgb-general-pool'),
    ('16.217.96.137', 'yfbgb-general-pool'),
    ('16.217.96.138', 'yfbej-general-pool'),
    ('16.217.96.139', 'yfbej-general-pool'),
    ('16.217.96.141', 'yfbor-general-pool'),
    ('144.225.178.253', 'yipl-general-pool'),
    ('144.225.178.254', 'yipl-general-pool'),
    ('144.225.178.255', 'yiut-general-pool')
) AS v(ip, pool_name)
JOIN mailing_ip_pools p ON p.name = v.pool_name
                       AND p.organization_id = '00000000-0000-0000-0000-000000000001'::uuid
WHERE a.ip_address = v.ip::inet
  AND a.organization_id = '00000000-0000-0000-0000-000000000001'::uuid
  AND (a.pool_id IS DISTINCT FROM p.id);
`

func runStartupMigrations(db *sql.DB) {
	const migrationLockID = 8675309 // arbitrary but stable
	// Hold the advisory lock on a DEDICATED connection pinned for the entire
	// run. The previous implementation took the lock through the pool: the
	// lock bound to whichever backend session served that one query, and the
	// connection went straight back to the pool (and could be closed —
	// silently releasing the lock). That is how two ECS tasks ran this slice
	// concurrently during the 2026-06-10 deploy and compounded the boot lock
	// storm; the deferred unlock also ran on a different pooled session and
	// leaked the lock. (AAR action item 1.)
	lockConn, lockConnErr := db.Conn(context.Background())
	acquired := true
	if lockConnErr != nil {
		log.Printf("[StartupMigration] dedicated lock connection failed: %v — running migrations anyway", lockConnErr)
		lockConn = nil
	} else {
		defer lockConn.Close()
		if err := lockConn.QueryRowContext(context.Background(),
			"SELECT pg_try_advisory_lock($1)", migrationLockID).Scan(&acquired); err != nil {
			log.Printf("[StartupMigration] advisory lock query failed: %v — running migrations anyway", err)
			acquired = true
		}
	}
	if !acquired {
		log.Println("[StartupMigration] Another instance holds the migration lock — skipping")
		return
	}
	if lockConn != nil {
		defer lockConn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", migrationLockID)
	}
	// ADD COLUMNs whose target is a PARTITIONED parent cannot be won inside the
	// 5s slice — the parent ALTER needs ACCESS EXCLUSIVE on the parent AND all
	// 11 partitions at once, and a queued request barricades the table for the
	// whole wait (REQ-094, memory `startup-migration-lock-barricade`). They run
	// here instead: catalog-probed, lock_timeout-bounded, retried, and inside
	// the advisory lock so the two ECS tasks cannot race the same ALTER.
	ensurePartitionedColumns(db)
	migrations := []struct {
		name string
		sql  string
	}{
		// ── account screen (2026-11-02, internal/api/account_keys.go) ────────
		// New empty table, O(1). The app user holds REFERENCES on organizations
		// and INSERT/UPDATE on users (has_table_privilege, 2026-11-02).
		{"account_provider_keys", `CREATE TABLE IF NOT EXISTS account_provider_keys (
			organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
			key_name        TEXT NOT NULL,
			ciphertext      BYTEA NOT NULL,
			last4           TEXT NOT NULL,
			updated_by      TEXT NOT NULL,
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (organization_id, key_name)
		)`},
		// Seed the first owner. GET /account/me can run before this slice
		// finishes and create the row as a plain user, so the second entry
		// promotes it, but only while the organization has no active owner:
		// a later deliberate demotion always leaves another owner in place.
		{"seed_account_owner", `INSERT INTO users (organization_id, email, name, role, status)
			SELECT '00000000-0000-0000-0000-000000000001', 'drisan@jamesventurescorp.com', NULL, 'owner', 'active'
			 WHERE EXISTS (SELECT 1 FROM organizations WHERE id = '00000000-0000-0000-0000-000000000001')
			   AND NOT EXISTS (SELECT 1 FROM users
			                    WHERE organization_id = '00000000-0000-0000-0000-000000000001'
			                      AND email = 'drisan@jamesventurescorp.com')`},
		{"seed_account_owner_promote", `UPDATE users SET role = 'owner', status = 'active', updated_at = NOW()
			 WHERE organization_id = '00000000-0000-0000-0000-000000000001'
			   AND email = 'drisan@jamesventurescorp.com'
			   AND NOT EXISTS (SELECT 1 FROM users
			                    WHERE organization_id = '00000000-0000-0000-0000-000000000001'
			                      AND role = 'owner' AND status = 'active')`},

		// ── subscriber preferences (2026-09-11) ─────────────────────────────
		// Recipient pause / frequency / topic store behind the preference page
		// and the in-memory preferences hub (internal/preferences). A NEW,
		// empty table: CREATE TABLE and a unique index on it are O(1) and fit
		// the 5s slice. The unique index leads with (organization_id,
		// email_hash), so it is also the per-address lookup index.
		// brand_root NULL = all brands. email_hash = sha256(lower(trim(email))).
		// SQL verified on Postgres 16 (internal/preferences/store_pg_test.go).
		{"subscriber_preferences_table", `CREATE TABLE IF NOT EXISTS mailing_subscriber_preferences (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			email_hash      TEXT NOT NULL,
			brand_root      TEXT,
			paused_until    TIMESTAMPTZ,
			frequency       TEXT NOT NULL DEFAULT 'normal' CHECK (frequency IN ('normal','reduced','weekly')),
			topics          JSONB NOT NULL DEFAULT '{}'::jsonb,
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			source          TEXT
		)`},
		{"subscriber_preferences_uq", `CREATE UNIQUE INDEX IF NOT EXISTS uq_subscriber_prefs_org_hash_brand ON mailing_subscriber_preferences (organization_id, email_hash, (COALESCE(brand_root, '')))`},

		// ── site contract (2026-09-12, internal/api/site_contract.go) ───────
		// One key per brand site (hash only) and an idempotency/audit row per
		// pushed event. New, empty tables — each statement fits the 5s slice.
		{"site_contract_keys_table", `CREATE TABLE IF NOT EXISTS mailing_site_contract_keys (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			site_domain     TEXT NOT NULL,
			list_id         UUID NOT NULL,
			key_hash        TEXT NOT NULL UNIQUE,
			key_prefix      TEXT NOT NULL,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_used_at    TIMESTAMPTZ,
			revoked_at      TIMESTAMPTZ
		)`},
		{"site_contract_events_table", `CREATE TABLE IF NOT EXISTS mailing_site_contract_events (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			site_domain     TEXT NOT NULL,
			event_id        TEXT NOT NULL,
			event_type      TEXT NOT NULL,
			email_hash      TEXT NOT NULL,
			occurred_at     TIMESTAMPTZ,
			result          JSONB,
			received_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"site_contract_events_uq", `CREATE UNIQUE INDEX IF NOT EXISTS uq_site_contract_events_site_event ON mailing_site_contract_events (site_domain, event_id)`},

		// ── click-funnel retry hardening (2026-08-25) ──────────────────────
		// Attempt state for the journey retry policy (internal/worker/
		// journey_retry.go). Before this, a failing node retried on the claim
		// lease alone: three mailboxes on offer 420 produced 26,908 attempts
		// over 13 days. ADD COLUMN with a constant default is metadata-only in
		// PG11+, so this is O(1) on the 143k-row table and fits the 5s budget.
		// SEPARATE ENTRIES: migrationSkipProbe classifies by leading keywords,
		// so a combined ALTER would be probed once and later columns would
		// silently never land.
		{"journey_enrollments_retry_node", `ALTER TABLE mailing_journey_enrollments ADD COLUMN IF NOT EXISTS retry_node_id TEXT`},
		{"journey_enrollments_retry_attempts", `ALTER TABLE mailing_journey_enrollments ADD COLUMN IF NOT EXISTS retry_attempts INTEGER NOT NULL DEFAULT 0`},
		{"journey_enrollments_retry_first_at", `ALTER TABLE mailing_journey_enrollments ADD COLUMN IF NOT EXISTS retry_first_at TIMESTAMPTZ`},

		// Orphan shadow-campaign repair does NOT live here. It is a BACKFILL,
		// and this slice's 5s budget drops backfills silently — verified in
		// production 2026-08-25, where this exact statement logged
		// "TIMEOUT (skipped — will retry next boot)" on its first boot even
		// though the same scan runs in 1.4s standalone (the budget went to lock
		// wait against active sending on mailing_campaigns). It now runs in
		// ClickFunnelSnapshotWorker.repairOrphanNodeStamps, off the request
		// path with a 120s budget, retried every tick until it is a no-op.
		// Lane-stats daily rollup (2026-08-19). Precomputes the Property Ledger
		// lane scoreboard so the screen is instant instead of converging over
		// three 25s polls. REGISTERED AS TWO ENTRIES ON PURPOSE: migrationSkipProbe
		// classifies an entry by its LEADING keywords (reMigCreateTable,
		// migration_skip.go:41), so a single string holding CREATE TABLE then
		// CREATE INDEX is probed as CREATE TABLE — and once the table exists the
		// probe skips the whole entry, so the index would never land, silently,
		// forever. Small DDL only; the fill is the worker's job, never a migration
		// (the 5s statement budget would drop a backfill and log it as "skipped").
		// Kumo warm-up requests (2026-08-20): the Campaign Manager warm-up flow
		// records operator intent here; the PYTHON builder consumes it. The two
		// live on different machines, so this table IS the contract. THREE
		// SEPARATE ENTRIES: migrationSkipProbe classifies by leading keywords
		// (migration_skip.go:41), so a combined CREATE TABLE + CREATE INDEX is
		// probed as CREATE TABLE and the indexes silently never land.
		// Segment-grid on-demand refresh queue (2026-08-21) — written by
		// POST /api/mailing/segments/refresh, drained by
		// worker.SegmentGridWorker. SIX SEPARATE ENTRIES: migrationSkipProbe
		// classifies by LEADING keyword (migration_skip.go:41), so a combined
		// CREATE TABLE + CREATE INDEX string is probed as CREATE TABLE and
		// the indexes silently never land. lock_timeout is SET first and
		// RESET after the last entry — the runner holds ONE dedicated
		// connection, so an un-reset SET re-scopes every later migration
		// (2026-08-20 barricade lesson).
		{"aug21_seg_refresh_req_lock_timeout", worker.SegmentGridLockTimeoutDDL},
		{"aug21_seg_refresh_requests", worker.SegmentRefreshRequestsDDL},
		{"aug21_seg_refresh_req_pending_idx", worker.SegmentRefreshRequestsPendingIdxDDL},
		{"aug21_seg_refresh_req_open_slot", worker.SegmentRefreshRequestsOpenSlotDDL},
		{"aug21_seg_refresh_req_segment_idx", worker.SegmentRefreshRequestsDoneIdxDDL},
		{"aug21_seg_refresh_req_lock_timeout_reset", worker.SegmentGridLockTimeoutResetDDL},
		// Per-sending-domain × ISP global recovery governor (operator 2026-08-27,
		// gmail on db/ht/qf/mh). Two entries: table, then idempotent seed.
		{"aug27_domain_isp_governor", worker.PartnerDripDomainGovernorDDL},
		{"aug27_domain_isp_governor_seed", worker.PartnerDripDomainGovernorSeedDDL},
		// Governor DECISION LEDGER (2026-08-28) — makes the shadow-mode
		// decisions queryable so phase 2 (shadow→enforce) can be sized before
		// it is flipped. Bare CREATE TABLE, empty at creation, PK index only:
		// O(1), inside the 5s budget. ONE entry — migrationSkipProbe
		// classifies by LEADING keyword (migration_skip.go:41).
		{"aug28_domain_governor_decisions", worker.PartnerDripDomainGovernorDecisionsDDL},
		// Yahoo-family broadcast governor DECISION LEDGER (2026-09-06,
		// FAMILY_GOVERNOR_SPEC): one row per governed wave, written in shadow
		// AND on. Same shape/budget argument as the entry above — bare CREATE
		// TABLE, PK only, empty at creation, ONE statement.
		{"sep06_family_governor_decisions", worker.FamilyGovernorDecisionsDDL},
		{"sep23_family_governor_decisions_lane", worker.FamilyGovernorDecisionsLaneDDL},
		// Everflow sub4/sub5 (2026-09-23, brain #4405): the WCL lane carries a
		// DATA-SOURCE id in sub4 so a conversion maps back to the exact ingested
		// file. sub3 is the campaign id (money_link_validator required tag) and
		// must not be repurposed. Everflow returns sub4/sub5 on the export and
		// postback; we simply never persisted them.
		{"sep23_everflow_conversions_sub4", `ALTER TABLE mailing_everflow_conversions ADD COLUMN IF NOT EXISTS sub4 TEXT NOT NULL DEFAULT ''`},
		{"sep23_everflow_conversions_sub5", `ALTER TABLE mailing_everflow_conversions ADD COLUMN IF NOT EXISTS sub5 TEXT NOT NULL DEFAULT ''`},
		// Segment-grid DELTA write path (phase 2, 2026-08-21 — full member
		// swaps exhausted RDS EBSIOBalance; builds become snapshot-diff
		// merges). FOUR DDL entries in their own SET/RESET lock_timeout
		// bracket, one statement each (migrationSkipProbe classifies by
		// LEADING keyword). The UNLOGGED stage is intentionally WAL-free
		// (transient merge staging, truncated every use); the two ledger
		// ADD COLUMNs are nullable/no-default = instant. If any entry is
		// timeout-skipped, worker.SegmentGridWorker degrades to the phase-1
		// full-swap path by design — never a broken ledger write.
		{"aug21_seg_grid_delta_lock_timeout", worker.SegmentGridLockTimeoutDDL},
		{"aug21_seg_grid_stage", worker.SegmentGridStageDDL},
		{"aug21_seg_grid_snapshots", worker.SegmentGridSnapshotsDDL},
		{"aug21_seg_grid_ledger_full_built_at", worker.SegmentGridLedgerFullBuiltAtDDL},
		{"aug21_seg_grid_ledger_snapshot_dt", worker.SegmentGridLedgerSnapshotDtDDL},
		// Held-shrink streak (2026-11-26): nullable, no default = instant.
		// Absent → a held drop is still held (and its adds merged only when
		// lane segment_grid_hold_apply_adds is live); only the streak/alert
		// is off.
		{"nov26_seg_grid_ledger_hold_streak", worker.SegmentGridLedgerHoldStreakDDL},
		{"nov26_seg_grid_ledger_hold_projected", worker.SegmentGridLedgerHoldProjectedDDL},
		{"aug21_seg_grid_delta_lock_timeout_reset", worker.SegmentGridLockTimeoutResetDDL},
		{"aug20_kumo_warmup_requests", api.KumoWarmupRequestsDDL},
		{"aug20_kumo_warmup_requests_idx", api.KumoWarmupRequestsIndexDDL},
		// Newsletters mode (2026-08-20) — internal/api/newsletter_requests.go.
		// ORDER IS THE CONTRACT and these sit between the index entries on
		// purpose: `kind` must exist before the live-slot index below keys on
		// it, and the kind-BLIND slot must be dropped before the kind-aware
		// one is created (CREATE UNIQUE INDEX IF NOT EXISTS under a NEW name,
		// so the old one would otherwise survive forever).
		// lock_timeout is SET here and RESET immediately after: the runner
		// holds ONE dedicated connection for this whole slice, so an un-reset
		// SET would silently re-scope every later migration.
		{"aug20_campaign_requests_lock_timeout", api.CampaignRequestLockTimeoutDDL},
		{"aug20_campaign_requests_kind", api.CampaignRequestKindDDL},
		{"aug20_campaign_requests_creative_sha", api.CampaignRequestCreativeShaDDL},
		{"aug20_campaign_requests_drop_kindblind_slot", api.CampaignRequestDropKindBlindSlotDDL},
		{"aug20_kumo_warmup_requests_live_slot", api.KumoWarmupRequestsLiveSlotDDL},
		{"aug20_campaign_requests_lock_timeout_reset", api.CampaignRequestLockTimeoutResetDDL},
		{"aug19_mailing_lane_stats_daily", worker.LaneStatsRollupDDL},
		{"aug19_mailing_lane_stats_daily_idx", worker.LaneStatsRollupIndexDDL},
		// Worker heartbeat table — backs WorkerHealthMonitor stall detection
		// and the /api/worker-health UI. Placed first (new table, no deps,
		// fast) so heartbeats can land on the first cycle after boot.
		{"create_worker_heartbeats", `CREATE TABLE IF NOT EXISTS mailing_worker_heartbeats (
			worker_name               TEXT PRIMARY KEY,
			last_beat_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_status               TEXT NOT NULL DEFAULT 'ok',
			last_error                TEXT,
			cycle_count               BIGINT NOT NULL DEFAULT 0,
			expected_interval_seconds INTEGER NOT NULL DEFAULT 3600,
			stalled                   BOOLEAN NOT NULL DEFAULT FALSE,
			stalled_since             TIMESTAMPTZ,
			last_alerted_at           TIMESTAMPTZ,
			updated_at                TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Run-level worker observability — one row per completed worker cycle
		// (written by RecordWorkerRun, internal/worker/worker_health.go).
		// Complements the heartbeat upsert above: heartbeats answer "is it
		// alive?", runs answer "what did each cycle actually do?". Surfaced by
		// GET /api/mailing/v2/segments/workers. Placed near the top of this
		// slice (new table, no deps, fast) because end-of-slice entries can be
		// skipped when the migration runner exhausts its boot time budget;
		// ops also applies this DDL manually, so it must stay idempotent.
		{"create_worker_runs", `CREATE TABLE IF NOT EXISTS mailing_worker_runs (
			id BIGSERIAL PRIMARY KEY,
			worker_name TEXT NOT NULL,
			started_at TIMESTAMPTZ NOT NULL,
			finished_at TIMESTAMPTZ NOT NULL,
			duration_ms INTEGER NOT NULL,
			status TEXT NOT NULL,
			items_processed INTEGER NOT NULL DEFAULT 0,
			items_failed INTEGER NOT NULL DEFAULT 0,
			detail TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_worker_runs_name_time", `CREATE INDEX IF NOT EXISTS idx_worker_runs_name_time ON mailing_worker_runs (worker_name, started_at DESC)`},
		// Drop the per-row "AI send time" trigger from the open/click hot path
		// (2026-08-15). Shipped 2026-02-05 by migrations/010_send_time_optimization.sql,
		// update_subscriber_optimal_time_on_open() re-aggregates the subscriber's
		// ENTIRE mailing_send_time_history (22.7M rows, unbounded — its ON CONFLICT
		// DO NOTHING has no matching unique constraint) on EVERY open insert:
		// measured ~1s of random IO per row, ~646k fires/day across the Go tracking
		// path and the SES lake ingest (whose 500-row pages ran 7-9 minutes), plus
		// deadlocks via the history FK's FOR KEY SHARE on mailing_campaigns against
		// engagement-counter UPDATEs (2026-08-15 22:32Z). Its outputs are write-only:
		// every analytics index on mailing_subscriber_optimal_times /
		// mailing_audience_optimal_times has 0 lifetime scans and no portal/agent
		// path reads them. Function and tables stay in place (frozen), so rollback
		// is re-running the CREATE TRIGGER block from migrations/010 §283.
		// Placed early: the drop needs a brief ACCESS EXCLUSIVE on the hot
		// mailing_tracking_events parent within the 5s budget; verify post-deploy
		// with SELECT count(*) FROM pg_trigger WHERE tgname='trigger_update_optimal_time_on_open'
		// (expect 0; 12 = parent + 11 partition clones before the drop).
		{"drop_optimal_time_open_trigger", `DROP TRIGGER IF EXISTS trigger_update_optimal_time_on_open ON mailing_tracking_events`},
		// Scheduler command bridge — the Copilot (copilot_bridge_tools.go)
		// enqueues whitelisted scheduling commands here (status='queued');
		// the operator's LOCAL runner polls, executes the Python pipeline,
		// and writes status/output_tail/exit_code back. New table, no deps,
		// fast — placed near the top so the boot budget can't skip it.
		// Belt-and-braces for the 2026-07-29 warm-up counter defect: these two
		// columns are NOT NULL with no default, which made every
		// INSERT ... ON CONFLICT on mailing_ip_warmup_log fail 23502 (NOT NULL
		// is evaluated before the conflict arbiter) and left actual_sent at 0
		// for four months — disabling the warm-up auto-pause and the per-IP
		// daily cap. The writers now supply both columns; these defaults make
		// the trap unreachable for any future writer.
		{"warmup_log_planned_volume_default", `ALTER TABLE mailing_ip_warmup_log ALTER COLUMN planned_volume SET DEFAULT 0`},
		{"warmup_log_warmup_day_default", `ALTER TABLE mailing_ip_warmup_log ALTER COLUMN warmup_day SET DEFAULT 0`},
		{"create_scheduler_commands", `CREATE TABLE IF NOT EXISTS mailing_scheduler_commands (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			command         TEXT NOT NULL,
			args            JSONB NOT NULL DEFAULT '{}',
			status          TEXT NOT NULL DEFAULT 'queued',
			requested_by    TEXT NOT NULL DEFAULT '',
			output_tail     TEXT NOT NULL DEFAULT '',
			exit_code       INTEGER,
			created_at      TIMESTAMPTZ DEFAULT NOW(),
			updated_at      TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"idx_scheduler_commands_org_created", `CREATE INDEX IF NOT EXISTS idx_scheduler_commands_org_created ON mailing_scheduler_commands (organization_id, created_at DESC)`},
		// External-job heartbeat metrics (Platform Coalition WS2, REQ-C18/AS-4.2).
		// Scaffold-compliant Python jobs (worker_name prefix 'job:') upsert their
		// per-cycle metrics dict here alongside the same heartbeat columns the Go
		// workers use — one table, one WorkerHealthMonitor, one stall alarm for
		// both populations. Contract: tasks/eng-team/coalition/SCHEMA-CONTRACTS.md §3.
		{"add_worker_heartbeats_metrics", `ALTER TABLE mailing_worker_heartbeats ADD COLUMN IF NOT EXISTS metrics JSONB`},
		// Reactive stall alerting (operator 2026-08-09): a stall older than the
		// monitor's muteAfter gets one final notice, then alerts_muted silences
		// re-alerts until the worker beats again (EmitHeartbeat clears it).
		{"add_worker_heartbeats_alerts_muted", `ALTER TABLE mailing_worker_heartbeats ADD COLUMN IF NOT EXISTS alerts_muted BOOLEAN NOT NULL DEFAULT FALSE`},
		// ── Segment-family ownership registry (Platform Coalition WS2, REQ-C15) ──
		// Machine-readable owner/cadence/SLA/keep-policy per segment FAMILY
		// (name pattern). Root-cause fix for F2 (96% of segments unowned), F3
		// (SegmentCleanupWorker hard-deleted the doctrine-ring and 60D-Human
		// families because ownership existed nowhere it could consult) and F4
		// (frozen families with no SLA alarm). Consumers: SegmentCleanupWorker
		// consent gate (REQ-C16, closed-by-default), the segment-registry CRUD +
		// freshness API (segment_registry.go), invariant I9, and the WS3 ops
		// console. New table, no deps, fast — placed near the top of this slice
		// so the boot budget can't skip it. Contract: SCHEMA-CONTRACTS.md §1.
		{"create_segment_registry", `CREATE TABLE IF NOT EXISTS mailing_segment_registry (
			id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id   UUID NOT NULL,
			family_key        TEXT NOT NULL,
			family_pattern    TEXT NOT NULL,
			definition_source TEXT NOT NULL DEFAULT 'script',
			owner             TEXT NOT NULL,
			cadence           TEXT NOT NULL DEFAULT '',
			sla_hours         INTEGER NOT NULL DEFAULT 0,
			keep_policy       TEXT NOT NULL DEFAULT 'protect',
			heartbeat_worker  TEXT NOT NULL DEFAULT '',
			notes             TEXT NOT NULL DEFAULT '',
			active            BOOLEAN NOT NULL DEFAULT TRUE,
			created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, family_pattern)
		)`},
		{"idx_segment_registry_org", `CREATE INDEX IF NOT EXISTS idx_segment_registry_org ON mailing_segment_registry(organization_id, active)`},
		// Seed the known families per org (ownership map: CONSOLIDATION-PROPOSAL
		// Phase 4 + the 2026-07-24 zombie-cron ruling). Idempotent via the
		// NOT EXISTS guard on (organization_id, family_pattern) — operator edits
		// via the CRUD API are never overwritten by a redeploy. keep_policy is
		// 'protect' everywhere EXCEPT data-partner-wave snapshots: those are the
		// single-use per-wave audience statics purgeStaticSnapshots was built
		// for, and the one family that keeps purging under the REQ-C16
		// closed-by-default consent gate.
		{"seed_segment_registry_families", `
			INSERT INTO mailing_segment_registry (
				organization_id, family_key, family_pattern, definition_source,
				owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes
			)
			SELECT o.organization_id, f.family_key, f.family_pattern, f.definition_source,
			       f.owner, f.cadence, f.sla_hours, f.keep_policy, f.heartbeat_worker, f.notes
			FROM (SELECT DISTINCT organization_id FROM mailing_segments) o
			CROSS JOIN (VALUES
				('slot', 'SLOT-%', 'slot_ledger', 'board program / slot backfill', 'daily board build', 48, 'protect', '', '2,060 segments, 100 pct of the daily board audience (Lane 2 F2/F3)'),
				('fresh', 'FRESH-%', 'script', 'agents.scheduling hydrate-fresh (REQ-C04)', 'daily hydrator', 48, 'protect', '', 'dated dailies: FRESH-<tok>-PARTNER-* / FRESH-<tok>-INBASE-*'),
				('sidecar', 'SIDECAR-%', 'script', 'sidecar warming intake', 'daily', 0, 'protect', '', 'cold-warming sidecar lane segments'),
				('conduit', 'CONDUIT-%', 'script', 'family conduit pools', 'daily', 0, 'protect', '', 'CONDUIT-<ISP>-<BRAND> pools (see pmta_campaign_planner.go streamSegment rotation note)'),
				('excl', 'EXCL%', 'script', 'exclusion registry', '', 0, 'protect', '', 'covers EXCL em-dash/hyphen variants, EXCL-CONDUIT-DORMANT-*, EXCL Charter Family Domains'),
				('welcome_saturated', 'Welcome-Saturated%', 'conditions', 'welcome saturation refresh (CLAUDE.md section 6)', 'daily 06:30 (cron re-owning tracked in coalition backlog)', 48, 'protect', '', 'frozen-family F4; exclusion segment for welcome sends'),
				('verified_humans', '% Verified Humans', 'conditions', 'VerifiedHumansLedgerWorker', 'nightly 03:40 UTC', 48, 'protect', 'verified_humans_ledger', 'accretive human ledger; add-only, never rebuilt (core.md section 14)'),
				('rings', '%-MPP-LIVE-%', 'script', 'RETIRED (coalition ruling 2026-07-24)', '', 0, 'protect', '', 'doctrine rings purged by F3; do NOT rebuild — re-entry only as a registry-owned family'),
				('rings', '%-VIEWERS-%', 'script', 'RETIRED (coalition ruling 2026-07-24)', '', 0, 'protect', '', 'doctrine rings purged by F3; do NOT rebuild — re-entry only as a registry-owned family'),
				('rings', '%-CLICKERS-%', 'script', 'RETIRED (coalition ruling 2026-07-24)', '', 0, 'protect', '', 'doctrine rings purged by F3; do NOT rebuild — re-entry only as a registry-owned family'),
				('60d_human', '%60D Human%', 'script', 'RETIRED (coalition ruling 2026-07-24)', '', 0, 'protect', '', 'purged 07-22 to 07-23; do not rebuild from the stale jul14 UUID file'),
				('data_partner_wave', 'data-partner-wave-%', 'script', 'PartnerDripOrchestrator.createWaveSegment', 'per drip wave', 0, 'purgeable', '', 'single-use per-wave audience snapshots; the one family cleanup may purge (7d age rule)')
			) AS f(family_key, family_pattern, definition_source, owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes)
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segment_registry r
				WHERE r.organization_id = o.organization_id
				  AND r.family_pattern = f.family_pattern
			)
		`},
		// Registry SLA sweep (operator ruling 2026-07-26): "every segment
		// family gets registered with an SLA, or formally declared static."
		// Covers the families the audit found UNREGISTERED. Separate entry
		// (not appended to the jul24 VALUES list) so the minimal-diff seed
		// idiom holds; same per-row NOT EXISTS guard, so operator CRUD edits
		// are never overwritten by a redeploy. Notes:
		//   * brand-engagement ('<CODE> 7D Openers' / '<CODE> 30D Clickers')
		//     IS rebuilt daily ~06:35Z by the lake-standard build → sla 30h.
		//     The LIKE patterns also match the Global/vertical rows of the
		//     same suffix — all rebuilt by the same daily build, so the SLA
		//     statement stays true; the vertical rows below are the narrower,
		//     authoritative declaration for their family.
		//   * vertical-engagement ('{Vertical} ND Openers/Clickers',
		//     vertical_metadata.py labels) — STATIC/FROZEN pending the
		//     stream-router revival (tag wiring tracked separately) → sla 0.
		//   * GMAIL-ENG-% / KUMO-ALLTIME-% — the EngagementFamilyBuilder
		//     worker families (internal/worker/engagement_family_builder.go),
		//     nightly 05:00 UTC → sla 30h, heartbeat-owned.
		//   * WCL-% / CONSUMER-% — formally declared static snapshots.
		{"seed_segment_registry_families_jul26", `
			INSERT INTO mailing_segment_registry (
				organization_id, family_key, family_pattern, definition_source,
				owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes
			)
			SELECT o.organization_id, f.family_key, f.family_pattern, f.definition_source,
			       f.owner, f.cadence, f.sla_hours, f.keep_policy, f.heartbeat_worker, f.notes
			FROM (SELECT DISTINCT organization_id FROM mailing_segments) o
			CROSS JOIN (VALUES
				('brand_engagement', '% 7D Openers', 'conditions', 'lake-standard daily build (build_send_day)', 'daily ~06:35Z', 30, 'protect', '', 'per-brand engaged-tier anchor family (<CODE> 7D Openers); pattern also matches Global/vertical 7D rows built by the same daily build'),
				('brand_engagement', '% 30D Clickers', 'conditions', 'lake-standard daily build (build_send_day)', 'daily ~06:35Z', 30, 'protect', '', 'per-brand engaged-tier anchor family (<CODE> 30D Clickers); pattern also matches Global/vertical 30D rows built by the same daily build'),
				('vertical_engagement', 'Mortgage %D %', 'conditions', 'STATIC/FROZEN pending stream-router revival (operator 2026-07-26)', '', 0, 'protect', '', 'vertical (data-provenance) engagement rows; formally declared static — no SLA until the stream-router tags are wired'),
				('vertical_engagement', 'Finance %D %', 'conditions', 'STATIC/FROZEN pending stream-router revival (operator 2026-07-26)', '', 0, 'protect', '', 'vertical (data-provenance) engagement rows; formally declared static — no SLA until the stream-router tags are wired'),
				('vertical_engagement', 'Lawn Care %D %', 'conditions', 'STATIC/FROZEN pending stream-router revival (operator 2026-07-26)', '', 0, 'protect', '', 'vertical (data-provenance) engagement rows; formally declared static — no SLA until the stream-router tags are wired'),
				('vertical_engagement', 'Remodel %D %', 'conditions', 'STATIC/FROZEN pending stream-router revival (operator 2026-07-26)', '', 0, 'protect', '', 'vertical (data-provenance) engagement rows; formally declared static — no SLA until the stream-router tags are wired'),
				('vertical_engagement', 'Tax Relief %D %', 'conditions', 'STATIC/FROZEN pending stream-router revival (operator 2026-07-26)', '', 0, 'protect', '', 'vertical (data-provenance) engagement rows; formally declared static — no SLA until the stream-router tags are wired'),
				('gmail_per_domain', 'GMAIL-ENG-%', 'script', 'EngagementFamilyBuilder (internal/worker/engagement_family_builder.go)', 'nightly 05:00 UTC', 30, 'protect', 'engagement_family_builder', 'per-sending-brand gmail engagement: OPEN30D + CLK60D (operator 2026-07-26 — replaces the never-armed agents/jobs/gmail_openers_recalc.py cron)'),
				('kumo_alltime', 'KUMO-ALLTIME-%', 'script', 'EngagementFamilyBuilder (internal/worker/engagement_family_builder.go)', 'nightly 05:00 UTC', 30, 'protect', 'engagement_family_builder', 'all-time openers + action-clickers per kumo warmup brand (operator 2026-07-26 — the 30D pools were 1-19 members, too thin for the daily warm)'),
				('wcl_static', 'WCL-%', 'script', 'formally declared STATIC (operator ruling 2026-07-26)', '', 0, 'protect', '', 'WCL one-off audience snapshots; static by declaration — no SLA'),
				('consumer_stream_static', 'CONSUMER-%', 'script', 'formally declared STATIC — stream-router batches (operator ruling 2026-07-26)', '', 0, 'protect', '', 'CONSUMER-*/stream-router batch snapshots; frozen pending the stream-router revival — no SLA'),
				('mortgage_stream_static', 'MORTGAGE-%', 'script', 'formally declared STATIC — stream-router batches', '', 0, 'protect', '', 'MORTGAGE-* FRESH-BCAST batch snapshots — protect from static cleanup'),
				('termlife_stream_static', 'TERMLIFE-%', 'script', 'formally declared STATIC — stream-router batches', '', 0, 'protect', '', 'TERMLIFE-* FRESH-BCAST batch snapshots — protect from static cleanup'),
				('remodel_stream_static', 'REMODEL-%', 'script', 'formally declared STATIC — stream-router batches', '', 0, 'protect', '', 'REMODEL-* FRESH-BCAST batch snapshots — protect from static cleanup'),
				('wcm_stream_static', 'WCM-J%', 'script', 'formally declared STATIC — stream-router batches', '', 0, 'protect', '', 'WCM-<TOK>-* FRESH-BCAST batch snapshots (token-scoped pattern — must NOT swallow legacy WCM-Mortgage-Activated-* segments) — protect from static cleanup')
			) AS f(family_key, family_pattern, definition_source, owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes)
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segment_registry r
				WHERE r.organization_id = o.organization_id
				  AND r.family_pattern = f.family_pattern
			)
		`},
		// AUDIENCE UNIFICATION Phase 2 (docs/AUDIENCE_UNIFICATION.md §Phases):
		// ENGAGED GRID (operator 2026-08-20: "I would expect opener segments
		// from 7, 14, 30, 60D and the same for clickers"). The jul26 sweep
		// registered only '% 7D Openers' and '% 30D Clickers' (and a later
		// out-of-band '% 30D Openers' row), so the 14D/60D Openers and every
		// Clicker window other than 30D were protected by NOTHING. On
		// 2026-08-15/16 autoArchiveUnreferencedSegments duly archived the whole
		// 16-brand 14D/60D Openers family — 30d with no campaign reference,
		// keep_active=FALSE, no matching protect row. These five rows close
		// that hole so the grid cannot be pruned for want of a registration.
		// Same per-row NOT EXISTS guard, so operator CRUD edits survive.
		// NOTE: the rows were also inserted directly when the grid was
		// provisioned, so this seed is reproducibility for a fresh boot — it
		// does NOT need a deploy to take effect on the current estate.
		{"seed_segment_registry_engaged_grid_aug20", `
			INSERT INTO mailing_segment_registry (
				organization_id, family_key, family_pattern, definition_source,
				owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes
			)
			SELECT o.organization_id, 'brand_engagement', f.family_pattern, 'conditions',
			       'lake-standard daily build (refresh_engagement_segments_from_lake.py)',
			       'daily ~06:35Z', 30, 'protect', '',
			       'per-sending-domain engaged grid (<CODE> <N>D Openers/Clickers); registered 2026-08-20 after the unregistered 14D/60D Openers family was auto-archived on 2026-08-15/16 purely for want of a protect row'
			FROM (SELECT DISTINCT organization_id FROM mailing_segments) o
			CROSS JOIN (VALUES
				('% 7D Clickers'),
				('% 14D Openers'),
				('% 14D Clickers'),
				('% 60D Openers'),
				('% 60D Clickers')
			) AS f(family_pattern)
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segment_registry r
				WHERE r.organization_id = o.organization_id
				  AND r.family_pattern = f.family_pattern
			)
		`},
		// registry rows for the per-transid carve-out families the journey
		// engine will replace in Phase 4. keep_policy='purgeable' is the
		// REGISTRY CONSENT GROUNDWORK ONLY — today every row in these
		// families is minted keep_active=TRUE, which exempts it from both
		// the static purge and the Phase-2 auto-archive, so nothing deletes
		// yet; once Phase 4 stops minting them (and drops keep_active), the
		// existing static-cleanup can finally drain the ~7k mini-segments.
		// Same per-row NOT EXISTS guard as the seeds above.
		{"seed_segment_registry_carveouts_aug04", `
			INSERT INTO mailing_segment_registry (
				organization_id, family_key, family_pattern, definition_source,
				owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes
			)
			SELECT o.organization_id, f.family_key, f.family_pattern, f.definition_source,
			       f.owner, f.cadence, f.sla_hours, f.keep_policy, f.heartbeat_worker, f.notes
			FROM (SELECT DISTINCT organization_id FROM mailing_segments) o
			CROSS JOIN (VALUES
				('converter_thankyou', 'CONVERTER-THANKYOU-%', 'script', 'converter thank-you carve-out generator (agents/journeys) — Phase 4 replaces with journey enrollments', 'per-event', 0, 'purgeable', '', 'audience-unification P2: purge consent groundwork; rows are keep_active=TRUE until Phase 4 stops minting them, so nothing deletes yet'),
				('abandon_recovery', 'ABANDON-RECOVERY-%', 'script', 'abandon-recovery carve-out generator (agents/journeys) — Phase 4 replaces with journey enrollments', 'per-event', 0, 'purgeable', '', 'audience-unification P2: purge consent groundwork; rows are keep_active=TRUE until Phase 4 stops minting them, so nothing deletes yet'),
				('recert', 'RECERT-%', 'script', 'recert carve-out generator (agents/journeys) — Phase 4 replaces with journey enrollments', 'per-event', 0, 'purgeable', '', 'audience-unification P2: purge consent groundwork; rows are keep_active=TRUE until Phase 4 stops minting them, so nothing deletes yet')
			) AS f(family_key, family_pattern, definition_source, owner, cadence, sla_hours, keep_policy, heartbeat_worker, notes)
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segment_registry r
				WHERE r.organization_id = o.organization_id
				  AND r.family_pattern = f.family_pattern
			)
		`},
		// ── EO CLEANING SERVICE (operator ask 2026-07-26) ──────────────────
		// Ad-hoc EmailOversight cleaning jobs: intake via
		// /api/mailing/eo-clean/* (internal/api/eo_clean_handlers.go), drain
		// via EOCleanJobWorker (internal/worker/eo_clean_jobs.go). Verdicts
		// land in mailing_eo_validation — created here IF NOT EXISTS with the
		// exact prod shape (prod already has it, populated externally by the
		// jul21 import convention; this entry makes local dev + the worker's
		// upsert self-sufficient). New tables, no deps, fast — fit the 5s
		// budget; placed mid-slice with the other new-table entries.
		{"create_eo_validation", `CREATE TABLE IF NOT EXISTS mailing_eo_validation (
			email_lower  TEXT PRIMARY KEY,
			status       TEXT NOT NULL,
			validated_at TIMESTAMPTZ,
			source_file  TEXT,
			imported_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"create_eo_clean_jobs", `CREATE TABLE IF NOT EXISTS mailing_eo_clean_jobs (
			id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id     UUID NOT NULL,
			source_type         TEXT NOT NULL,
			source_ref          TEXT NOT NULL DEFAULT '',
			label               TEXT NOT NULL DEFAULT '',
			total_count         BIGINT NOT NULL DEFAULT 0,
			already_clean_count BIGINT NOT NULL DEFAULT 0,
			queued_count        BIGINT NOT NULL DEFAULT 0,
			validated_count     BIGINT NOT NULL DEFAULT 0,
			verified_count      BIGINT NOT NULL DEFAULT 0,
			complainer_count    BIGINT NOT NULL DEFAULT 0,
			undeliverable_count BIGINT NOT NULL DEFAULT 0,
			other_count         BIGINT NOT NULL DEFAULT 0,
			failed_count        BIGINT NOT NULL DEFAULT 0,
			status              TEXT NOT NULL DEFAULT 'queued',
			daily_cap           INTEGER NOT NULL DEFAULT 0,
			created_by          TEXT NOT NULL DEFAULT '',
			created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			finished_at         TIMESTAMPTZ
		)`},
		{"idx_eo_clean_jobs_org", `CREATE INDEX IF NOT EXISTS idx_eo_clean_jobs_org
			ON mailing_eo_clean_jobs (organization_id, created_at DESC)`},
		{"idx_eo_clean_jobs_drainable", `CREATE INDEX IF NOT EXISTS idx_eo_clean_jobs_drainable
			ON mailing_eo_clean_jobs (created_at) WHERE status IN ('queued', 'running')`},
		{"create_eo_clean_items", `CREATE TABLE IF NOT EXISTS mailing_eo_clean_items (
			job_id       UUID NOT NULL,
			email_lower  TEXT NOT NULL,
			status       TEXT NOT NULL DEFAULT 'pending',
			attempts     INTEGER NOT NULL DEFAULT 0,
			result       TEXT,
			validated_at TIMESTAMPTZ,
			PRIMARY KEY (job_id, email_lower)
		)`},
		{"idx_eo_clean_items_pending", `CREATE INDEX IF NOT EXISTS idx_eo_clean_items_pending
			ON mailing_eo_clean_items (job_id, email_lower) WHERE status = 'pending'`},
		{"idx_eo_clean_items_spend", `CREATE INDEX IF NOT EXISTS idx_eo_clean_items_spend
			ON mailing_eo_clean_items (validated_at) WHERE validated_at IS NOT NULL`},
		// ── Fresh-broadcast stream config (operator-editable, portal screen) ──
		// Single source of truth for the fresh-introduction broadcast program:
		// the operator edits it via PUT /api/mailing/stream-broadcast/config
		// (internal/api/stream_broadcast_config.go) and the Python build
		// pipeline reads the SAME table (JSON fallback on its side). Table and
		// column names are a cross-team CONTRACT — do not rename. Editable:
		// enabled/daily_cap/isp_caps/offer/throttle_hours. Read-only mirror of
		// agents/scheduling/data/stream_routing.json: label/seg_prefix/
		// vertical_tag/dataset_ids/primary_sites/secondary_sites/eo_mailable.
		// New table, no deps, fast — fits the 5s budget.
		{"create_stream_broadcast_config", `CREATE TABLE IF NOT EXISTS mailing_stream_broadcast_config (
			organization_id UUID NOT NULL,
			stream_key      TEXT NOT NULL,
			enabled         BOOLEAN NOT NULL DEFAULT TRUE,
			daily_cap       INTEGER NOT NULL DEFAULT 0,
			isp_caps        JSONB NOT NULL DEFAULT '{}',
			offer           TEXT NOT NULL DEFAULT '',
			throttle_hours  INTEGER NOT NULL DEFAULT 12,
			label           TEXT NOT NULL DEFAULT '',
			seg_prefix      TEXT NOT NULL DEFAULT '',
			vertical_tag    TEXT,
			dataset_ids     JSONB NOT NULL DEFAULT '[]',
			primary_sites   JSONB NOT NULL DEFAULT '[]',
			secondary_sites JSONB NOT NULL DEFAULT '[]',
			eo_mailable     JSONB NOT NULL DEFAULT '[]',
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_by      TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (organization_id, stream_key)
		)`},
		// Seed from stream_routing.json values (operator-approved 2026-07-26)
		// + the operator's fresh-broadcast caps/offers. Idempotent via NOT
		// EXISTS on (organization_id, stream_key) — operator edits through the
		// portal are never overwritten by a redeploy. auto_insurance seeds
		// DISABLED (both feeds dead, datasets paused_emergency). throttle 8h =
		// the standing fresh/cold window default.
		{"seed_stream_broadcast_config", `
			INSERT INTO mailing_stream_broadcast_config (
				organization_id, stream_key, enabled, daily_cap, isp_caps, offer,
				throttle_hours, label, seg_prefix, vertical_tag, dataset_ids,
				primary_sites, secondary_sites, eo_mailable, updated_by
			)
			SELECT o.organization_id, v.stream_key, v.enabled, v.daily_cap,
			       v.isp_caps::jsonb, v.offer, v.throttle_hours, v.label,
			       v.seg_prefix, NULLIF(v.vertical_tag, ''), v.dataset_ids::jsonb,
			       v.primary_sites::jsonb, v.secondary_sites::jsonb,
			       v.eo_mailable::jsonb, 'seed-migration'
			FROM (SELECT DISTINCT organization_id FROM mailing_segments) o
			CROSS JOIN (VALUES
				('consumer', TRUE, 60000, '{"gmail":0}', 'liberty-mutual', 12,
				 'Consumer (Attribits Spicy Clickers)', 'CONSUMER', '',
				 '["9502c7c4-68e7-4dcf-91f5-103a1480fe68","6cb7292a-0702-4497-b63f-e1fb5006227d"]',
				 '["DB","CP","QF","HT","TT"]', '["BW"]', '["Verified","Complainer"]'),
				-- PAUSED (operator 2026-07-27): mortgage stream holds at cap 0 until a
				-- mutual-of-omaha approved proof exists (creative+subject+from_name).
				('mortgage', FALSE, 0, '{"gmail":0}', 'mutual-of-omaha', 12,
				 'Mortgage (Attribits HELOC)', 'MORTGAGE', 'vertical:mortgage',
				 '["e36d529c-14f5-4875-b1a7-abfb7108d9f5"]',
				 '["RR","RB","FC"]', '[]', '["Verified","Complainer"]'),
				('term_life', TRUE, 10000, '{"apple":0,"gmail":0}', 'fidelity', 12,
				 'Term Life (Attribits Term Life)', 'TERMLIFE', '',
				 '["7045189d-7ece-4f0d-92c8-3caab990cf52"]',
				 '["YI"]', '["CI"]', '["Verified","Complainer"]'),
				('auto_insurance', FALSE, 0, '{"gmail":0}', 'liberty-mutual', 12,
				 'Auto Insurance (Attribits + Carshield)', 'AUTO', '',
				 '["20c2983b-49cb-4d27-a280-c67213dd22a1","d4ba293d-ebc4-4564-8f9a-5b3d8fdf6985"]',
				 '["CP","WF"]', '["CI","YI"]', '["Verified","Complainer"]'),
				('remodel', TRUE, 5000, '{"gmail":0}', '3-day-blinds', 12,
				 'Remodel / Home Improvement', 'REMODEL', 'vertical:remodel',
				 '["8a5c3cb3-1ff0-4750-b2dd-cb55673a6ede","76214a9d-0228-46aa-be35-f638d1a51249","4fdf1a6d-e375-4bc5-a739-ae1a425298d2"]',
				 '["MR","HW"]', '[]', '["Verified","Complainer"]')
			) AS v(stream_key, enabled, daily_cap, isp_caps, offer, throttle_hours,
			       label, seg_prefix, vertical_tag, dataset_ids, primary_sites,
			       secondary_sites, eo_mailable)
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_stream_broadcast_config c
				WHERE c.organization_id = o.organization_id
				  AND c.stream_key = v.stream_key
			)
		`},
		// Explicit-domain stream support (coordinator/operator 2026-07-26):
		// nullable sending_domain / sending_profile_id let a stream pin its
		// OWN sending lane (wcm → m.wcl-heloc.com) instead of the brand-code
		// router. Read by the Python builder + GET /stream-broadcast/config;
		// read-only in the portal UI for now.
		{"add_stream_broadcast_sending_domain", `ALTER TABLE mailing_stream_broadcast_config ADD COLUMN IF NOT EXISTS sending_domain TEXT`},
		{"add_stream_broadcast_sending_profile", `ALTER TABLE mailing_stream_broadcast_config ADD COLUMN IF NOT EXISTS sending_profile_id TEXT`},
		// Sixth stream (operator ruling 2026-07-26, amended same day: "WCM
		// offer follows WCM data across properties"): West Capital homeowner
		// data mails via BOTH its own explicit lane (sending_domain +
		// sending_profile_id) AND the mortgage brand-code pools — the Python
		// builder unions the destinations. isp_caps '{}' per the literal
		// operator spec (per-destination gmail masking is Python-side logic),
		// deliberately NOT gmail:0-stamped like the other five.
		// Same NOT EXISTS idempotency as the main seed.
		{"seed_stream_broadcast_wcm", `
			INSERT INTO mailing_stream_broadcast_config (
				organization_id, stream_key, enabled, daily_cap, isp_caps, offer,
				throttle_hours, label, seg_prefix, vertical_tag, dataset_ids,
				primary_sites, secondary_sites, eo_mailable, sending_domain,
				sending_profile_id, updated_by
			)
			SELECT o.organization_id, 'wcm', TRUE, 15000, '{}'::jsonb,
			       'west-capital-heloc', 12, 'West Capital (WCM homeowners)',
			       'WCM', 'vertical:mortgage', '[]'::jsonb,
			       '["RR","RB","FC"]'::jsonb, '[]'::jsonb,
			       '["Verified","Complainer"]'::jsonb,
			       'm.wcl-heloc.com', '4df6545a-d623-4c18-abe1-195b7b26e463',
			       'seed-migration'
			FROM (SELECT DISTINCT organization_id FROM mailing_segments) o
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_stream_broadcast_config c
				WHERE c.organization_id = o.organization_id
				  AND c.stream_key = 'wcm'
			)
		`},
		// ── Fresh Broadcast Runner (operator 2026-07-27: the fresh-data
		// introduction loop as native software). Three column/table adds on
		// the existing cross-team contract table + the runs ledger:
		//   source_tags — tag-source streams (the wcm shape: dataset_ids
		//     empty, records are mailing_subscribers scoped by batch tags);
		//     seeded for wcm from stream_routing.json's tag_any.
		//   auto_stage  — lets the nightly FreshBroadcastWorker run the LIVE
		//     stage step for that stream (campaigns still land as drafts —
		//     the Draft Board remains the approval gate). Default FALSE.
		//   mailing_fresh_broadcast_runs — one row per runner invocation
		//     (api|worker|screen), per-stream results as jsonb. Read by
		//     GET /api/mailing/fresh-broadcast/runs + the config screen's
		//     last-run panel. New table, no deps, fast — fits the 5s budget.
		{"add_stream_broadcast_source_tags", `ALTER TABLE mailing_stream_broadcast_config ADD COLUMN IF NOT EXISTS source_tags JSONB NOT NULL DEFAULT '[]'`},
		{"seed_stream_broadcast_wcm_source_tags", `
			UPDATE mailing_stream_broadcast_config
			SET source_tags = '["batch:wcm_heloc_001","batch:westcapital_jan2026"]'::jsonb
			WHERE stream_key = 'wcm' AND source_tags = '[]'::jsonb
		`},
		{"add_stream_broadcast_auto_stage", `ALTER TABLE mailing_stream_broadcast_config ADD COLUMN IF NOT EXISTS auto_stage BOOLEAN NOT NULL DEFAULT FALSE`},
		{"create_fresh_broadcast_runs", `CREATE TABLE IF NOT EXISTS mailing_fresh_broadcast_runs (
			id              UUID PRIMARY KEY,
			organization_id UUID NOT NULL,
			run_date        DATE NOT NULL,
			dry             BOOLEAN NOT NULL DEFAULT TRUE,
			trigger_source  TEXT NOT NULL DEFAULT 'api',
			results         JSONB NOT NULL DEFAULT '{}',
			status          TEXT NOT NULL DEFAULT 'running',
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_fresh_broadcast_runs_org", `CREATE INDEX IF NOT EXISTS idx_fresh_broadcast_runs_org ON mailing_fresh_broadcast_runs (organization_id, created_at DESC)`},
		// ── Per-segment daily performance rollup (Segmentation Command) ──
		// One row per (segment, Denver day), written nightly by
		// SegmentPerfRollupWorker (internal/worker/segment_perf_rollup.go)
		// and read by GET /api/mailing/segmentation/health. Member-scoped
		// counters (see the worker header for semantics); members/added are
		// the daily membership snapshot that makes removals derivable.
		// New table, no deps, fast.
		{"create_segment_perf_daily", `CREATE TABLE IF NOT EXISTS mailing_segment_perf_daily (
			segment_id    UUID NOT NULL,
			day           DATE NOT NULL,
			delivered     BIGINT NOT NULL DEFAULT 0,
			opens         BIGINT NOT NULL DEFAULT 0,
			clicks_action BIGINT NOT NULL DEFAULT 0,
			complaints    BIGINT NOT NULL DEFAULT 0,
			unsubs        BIGINT NOT NULL DEFAULT 0,
			hard          BIGINT NOT NULL DEFAULT 0,
			soft          BIGINT NOT NULL DEFAULT 0,
			members       BIGINT NOT NULL DEFAULT 0,
			added         BIGINT NOT NULL DEFAULT 0,
			computed_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (segment_id, day)
		)`},
		{"idx_segment_perf_daily_day", `CREATE INDEX IF NOT EXISTS idx_segment_perf_daily_day ON mailing_segment_perf_daily (day)`},
		// events_computed_at — the RESUME MARKER for SegmentPerfRollupWorker,
		// written ONLY by the event-aggregate statement (segmentPerfDaySQL).
		//
		// The bug it fixes (2026-08-20): daysNeedingCompute treated ROW PRESENCE
		// as "this day is done", but every pass unconditionally stamps TODAY's
		// membership snapshot (segmentPerfMembersSQL), which INSERTs a row whose
		// event columns default to 0. That marked the day covered before its
		// events had ever been computed, so a day whose heavy events join timed
		// out on both of its trailingDays=2 retries stayed at delivered=0
		// FOREVER. Measured: 08-12, 08-13, 08-16 and 08-18 all read 0 delivered
		// while the lake showed 1.2M–2.0M delivered on each of those days.
		// Nullable with no default so the ADD COLUMN is metadata-only (instant)
		// and every pre-existing row reads NULL = "events never computed" —
		// which is exactly right, and lets the worker self-heal the backlog.
		{"segment_perf_daily_events_computed_at", `ALTER TABLE mailing_segment_perf_daily
			ADD COLUMN IF NOT EXISTS events_computed_at TIMESTAMPTZ`},
		// ── Daily growth fact table (Reporting → Growth) ──────────────────
		// One row per (Denver day × sending-domain apex × ISP), written by
		// GrowthRollupWorker (internal/worker/growth_rollup.go) and read by
		// GET /api/mailing/growth/daily. Delivery columns come from the
		// Athena lake, engagement columns from mailing_tracking_events —
		// see the worker header for per-column semantics. RATES ARE NEVER
		// STORED; the API derives them so a denominator change cannot leave
		// stale percentages behind. sending_domain '' = unattributable lake
		// volume (pre-2026-07-02 brand gap), surfaced as "(unattributed)".
		// New table, no deps, fast.
		{"create_growth_daily", `CREATE TABLE IF NOT EXISTS mailing_growth_daily (
			day               DATE NOT NULL,
			sending_domain    TEXT NOT NULL,
			isp               TEXT NOT NULL,
			delivered         BIGINT NOT NULL DEFAULT 0,
			hard_bounce       BIGINT NOT NULL DEFAULT 0,
			soft_bounce       BIGINT NOT NULL DEFAULT 0,
			reputation_block  BIGINT NOT NULL DEFAULT 0,
			complaints        BIGINT NOT NULL DEFAULT 0,
			open_events       BIGINT NOT NULL DEFAULT 0,
			open_subs         BIGINT NOT NULL DEFAULT 0,
			click_events      BIGINT NOT NULL DEFAULT 0,
			click_subs        BIGINT NOT NULL DEFAULT 0,
			action_click_subs BIGINT NOT NULL DEFAULT 0,
			unsubs            BIGINT NOT NULL DEFAULT 0,
			computed_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (day, sending_domain, isp)
		)`},
		{"idx_growth_daily_day", `CREATE INDEX IF NOT EXISTS idx_growth_daily_day ON mailing_growth_daily (day)`},
		{"idx_growth_daily_isp_day", `CREATE INDEX IF NOT EXISTS idx_growth_daily_isp_day ON mailing_growth_daily (isp, day)`},
		// Dashboard Audience Growth by ISP, written by GrowthRollupWorker
		// (internal/worker/audience_growth_rollup.go). The live count took 45s
		// against an 8s budget. New table, no deps, fast.
		{"create_audience_growth_daily", `CREATE TABLE IF NOT EXISTS mailing_audience_growth_daily (
			organization_id UUID NOT NULL,
			day             DATE NOT NULL,
			isp             TEXT NOT NULL,
			acquired        BIGINT NOT NULL DEFAULT 0,
			churned         BIGINT NOT NULL DEFAULT 0,
			computed_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (organization_id, day, isp)
		)`},
		// Per-dataset HUMAN engagement rollup (REQ-035) — one row per
		// (dataset, UTC day), written nightly by PartnerHumanRollupWorker
		// (internal/worker/partner_human_rollup.go) because the live
		// verdict-filtered query is 40s+ (over the 30s handler budget).
		// human_openers/human_clickers are verdict-filtered daily uniques
		// scoped to the dataset's OWN subscribers × OWN drip campaigns;
		// engaged_tier_members is a point-in-time snapshot (pcq members ∩
		// 7D-openers/30D-clickers segment members) stamped only on the most
		// recent day. Read by GET /api/mailing/data-partners/datasets/
		// human-rollup. New table, no deps, fast — placed near the top so it
		// can't be dropped by the migration runner's boot time budget.
		{"create_partner_dataset_human_rollup", `CREATE TABLE IF NOT EXISTS partner_dataset_human_rollup (
			dataset_id           UUID NOT NULL,
			day                  DATE NOT NULL,
			msgs_sent            BIGINT NOT NULL DEFAULT 0,
			human_openers        INTEGER NOT NULL DEFAULT 0,
			human_clickers       INTEGER NOT NULL DEFAULT 0,
			engaged_tier_members INTEGER NOT NULL DEFAULT 0,
			computed_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (dataset_id, day)
		)`},
		// Consciousness hourly assessments — one row per scope (platform +
		// per-ISP family) per assessment interval, written by the engine's
		// assessment loop (internal/engine/consciousness_assessment.go) and
		// read by /api/mailing/consciousness/assessments|recommendations.
		// Replaces per-event thought persistence (Round-3 §3). Placed near the
		// top of this slice (new table, no deps, fast).
		{"create_consciousness_assessments", `CREATE TABLE IF NOT EXISTS mailing_consciousness_assessments (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			hour            TIMESTAMPTZ NOT NULL,
			scope           TEXT NOT NULL,
			posture         TEXT NOT NULL DEFAULT '',
			body            JSONB NOT NULL DEFAULT '{}',
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_consciousness_assessments_org_scope_time", `CREATE INDEX IF NOT EXISTS idx_consciousness_assessments_org_scope_time ON mailing_consciousness_assessments (organization_id, scope, created_at DESC)`},
		// CPM Planner manual conversions — operator-uploaded conversion ground
		// truth for deals whose offers have no Everflow postback wiring.
		// source='csv' rows come from Everflow conversion-report exports
		// (deduped on conversion_id via the partial unique index below);
		// source='manual' rows are quick-adds ("N conversions on date D",
		// conversion_id=''). Read by cpm_planner_handlers.go loadProgress /
		// loadDailySeries to blend with tracked (postback) conversions.
		// New table, no deps, fast.
		{"create_cpm_manual_conversions", `CREATE TABLE IF NOT EXISTS mailing_cpm_manual_conversions (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			deal_id         UUID NOT NULL,
			converted_at    TIMESTAMPTZ NOT NULL,
			count           INTEGER NOT NULL DEFAULT 1,
			revenue         NUMERIC(12,2) NOT NULL DEFAULT 0,
			sub1            TEXT NOT NULL DEFAULT '',
			sub2            TEXT NOT NULL DEFAULT '',
			conversion_id   TEXT NOT NULL DEFAULT '',
			source          TEXT NOT NULL DEFAULT 'manual',
			note            TEXT NOT NULL DEFAULT '',
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_cpm_manual_conversions_org_deal_time", `CREATE INDEX IF NOT EXISTS idx_cpm_manual_conversions_org_deal_time ON mailing_cpm_manual_conversions (organization_id, deal_id, converted_at)`},
		{"uniq_cpm_manual_conversions_dedupe", `CREATE UNIQUE INDEX IF NOT EXISTS uniq_cpm_manual_conversions_dedupe ON mailing_cpm_manual_conversions (deal_id, conversion_id) WHERE conversion_id <> ''`},
		// Durable per-conversion Everflow revenue ledger (REQ-037). Written by
		// both conversion postback entry points (source='postback', payout from
		// the &payout= macro, blank-sub1 rows KEPT) and by the admin
		// conversions-report pull (source='export', authoritative payout/status;
		// internal/api/everflow_conversions.go). sub1/2/3 stored raw — sub2
		// semantics differ per link vintage (brand domain vs creative UUID).
		// Per-dataset revenue = join subscriber_id → partner_clean_queue.
		// New table, no deps, fast — placed near the top of this slice.
		{"create_everflow_conversions", `CREATE TABLE IF NOT EXISTS mailing_everflow_conversions (
			id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id   UUID NOT NULL,
			conversion_id     TEXT NOT NULL DEFAULT '',
			transaction_id    TEXT NOT NULL DEFAULT '',
			everflow_offer_id TEXT NOT NULL DEFAULT '',
			subscriber_id     UUID,
			campaign_id       UUID,
			sub1              TEXT NOT NULL DEFAULT '',
			sub2              TEXT NOT NULL DEFAULT '',
			sub3              TEXT NOT NULL DEFAULT '',
			payout            NUMERIC(12,2) NOT NULL DEFAULT 0,
			status            TEXT NOT NULL DEFAULT '',
			event_name        TEXT NOT NULL DEFAULT '',
			source            TEXT NOT NULL DEFAULT 'postback',
			converted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Export dedupe: one row per Everflow conversion_id.
		{"uniq_everflow_conversions_convid", `CREATE UNIQUE INDEX IF NOT EXISTS uniq_everflow_conversions_convid ON mailing_everflow_conversions (conversion_id) WHERE conversion_id <> ''`},
		// Postback dedupe: one postback-shaped row (no conversion_id yet) per
		// transaction. Scoped to conversion_id='' so an export-enriched row
		// leaves this index's domain and a same-transaction second event can
		// insert under its own conversion_id without colliding.
		{"uniq_everflow_conversions_txn", `CREATE UNIQUE INDEX IF NOT EXISTS uniq_everflow_conversions_txn ON mailing_everflow_conversions (transaction_id) WHERE transaction_id <> '' AND conversion_id = ''`},
		{"idx_everflow_conversions_subscriber", `CREATE INDEX IF NOT EXISTS idx_everflow_conversions_subscriber ON mailing_everflow_conversions (subscriber_id, converted_at DESC) WHERE subscriber_id IS NOT NULL`},
		{"idx_everflow_conversions_offer_time", `CREATE INDEX IF NOT EXISTS idx_everflow_conversions_offer_time ON mailing_everflow_conversions (everflow_offer_id, converted_at DESC)`},
		// NOTE: mailing_cpm_deals.end_date (the deal DEADLINE / "finish sooner"
		// lever) is applied SYNCHRONOUSLY in criticalSendPathDDL — cpmDealSelect
		// reads it unconditionally, so it must land before the binary serves
		// (moved out of this async slice 2026-07-02 to close a deploy-window 500).
		// Creative registry — browse/preview surface for the send-day creative
		// archive (ReviewForge phase 2). Synced from operator tooling via
		// /api/admin/creatives-sync; read by the portal Creative Studio tab.
		{"create_mailing_creatives", `CREATE TABLE IF NOT EXISTS mailing_creatives (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			offer_key       TEXT NOT NULL DEFAULT '',
			brand_code      TEXT NOT NULL,
			filename        TEXT NOT NULL,
			subject         TEXT NOT NULL DEFAULT '',
			preheader       TEXT NOT NULL DEFAULT '',
			html_content    TEXT NOT NULL,
			money_urls      INTEGER NOT NULL DEFAULT 0,
			tagged          BOOLEAN NOT NULL DEFAULT FALSE,
			source          TEXT NOT NULL DEFAULT 'manual',
			forge_brand_key TEXT NOT NULL DEFAULT '',
			sha256          TEXT NOT NULL DEFAULT '',
			generated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, filename)
		)`},
		{"idx_mailing_creatives_offer", `CREATE INDEX IF NOT EXISTS idx_mailing_creatives_org_offer_brand ON mailing_creatives (organization_id, offer_key, brand_code, generated_at DESC)`},
		// Creative Studio v2: registry rows link to their Content Library
		// template so copy edits stay in sync; conversations for the embedded
		// creative agent live in their own tables (EDITH's list stays clean).
		{"add_mailing_creatives_template_id", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS template_id UUID`},
		// Creative Studio approval + money-link-test surface (creatives_registry.go
		// approve/reject/money-link-check endpoints). approval_status ∈
		// pending|approved|rejected; money_link_status ∈ untested|pass|warn|dead.
		// All idempotent ADD COLUMN IF NOT EXISTS — re-run-safe on every boot.
		{"add_mailing_creatives_approval_status", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS approval_status TEXT NOT NULL DEFAULT 'pending'`},
		{"add_mailing_creatives_approved_by", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS approved_by TEXT NOT NULL DEFAULT ''`},
		{"add_mailing_creatives_approved_at", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS approved_at TIMESTAMPTZ`},
		{"add_mailing_creatives_money_link_status", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS money_link_status TEXT NOT NULL DEFAULT 'untested'`},
		{"add_mailing_creatives_money_link_checked_at", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS money_link_checked_at TIMESTAMPTZ`},
		{"add_mailing_creatives_money_link_detail", `ALTER TABLE mailing_creatives ADD COLUMN IF NOT EXISTS money_link_detail TEXT NOT NULL DEFAULT ''`},
		// PMTA deployment audit ledger — created here so it exists at boot; a
		// separate builder (the deploy path) WRITES the row at deploy time. One
		// immutable row per deployed campaign (campaign_id UNIQUE) capturing the
		// exact html sha256 + money links + recipient count that shipped.
		{"create_mailing_pmta_deployment_audits", `CREATE TABLE IF NOT EXISTS mailing_pmta_deployment_audits (
			id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			campaign_id      UUID NOT NULL UNIQUE,
			organization_id  UUID NOT NULL,
			offer_key        TEXT NOT NULL DEFAULT '',
			html_sha256      TEXT NOT NULL DEFAULT '',
			money_links      JSONB NOT NULL DEFAULT '[]',
			sending_domain   TEXT NOT NULL DEFAULT '',
			total_recipients INT NOT NULL DEFAULT 0,
			deployed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_pmta_audit_campaign", `CREATE INDEX IF NOT EXISTS idx_pmta_audit_campaign ON mailing_pmta_deployment_audits(campaign_id)`},
		{"idx_pmta_audit_org", `CREATE INDEX IF NOT EXISTS idx_pmta_audit_org ON mailing_pmta_deployment_audits(organization_id, deployed_at DESC)`},
		{"create_creative_agent_conversations", `CREATE TABLE IF NOT EXISTS creative_agent_conversations (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			title           TEXT NOT NULL DEFAULT '',
			message_count   INTEGER NOT NULL DEFAULT 0,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"create_creative_agent_messages", `CREATE TABLE IF NOT EXISTS creative_agent_messages (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			conversation_id UUID NOT NULL,
			role            TEXT NOT NULL,
			content         TEXT,
			tool_calls      JSONB,
			tool_call_id    TEXT,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_creative_agent_messages_convo", `CREATE INDEX IF NOT EXISTS idx_creative_agent_messages_convo ON creative_agent_messages (conversation_id, created_at)`},
		// Offer Proofs — Creative Studio "Offers" sub-view. Operator uploads a
		// network-approved HTML creative; the server rehosts its images to our CDN
		// and injects our footer/unsub, then the proof carries a manual approval
		// lifecycle (pending|approved|rejected), an active/inactive flag, and the
		// approved sending domains / ISPs / subject+preheader variants / from-names
		// that the operator signs off on. v1 is a REGISTRY (the send-day reads it);
		// nothing here gates HandleDeployCampaign. All additive + idempotent; off
		// the critical send path, so it lives in the normal migration slice.
		{"create_mailing_offer_proofs", `CREATE TABLE IF NOT EXISTS mailing_offer_proofs (
			id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id  UUID NOT NULL,
			name             TEXT NOT NULL,
			offer_key        TEXT NOT NULL DEFAULT '',
			html_content     TEXT NOT NULL,
			html_raw         TEXT NOT NULL DEFAULT '',
			images_rehosted  INTEGER NOT NULL DEFAULT 0,
			approval_status  TEXT NOT NULL DEFAULT 'pending',
			is_active        BOOLEAN NOT NULL DEFAULT TRUE,
			approved_by      TEXT NOT NULL DEFAULT '',
			approved_at      TIMESTAMPTZ,
			variants         JSONB NOT NULL DEFAULT '[]',
			from_names       JSONB NOT NULL DEFAULT '[]',
			approved_domains JSONB NOT NULL DEFAULT '[]',
			approved_isps    JSONB NOT NULL DEFAULT '[]',
			created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, name)
		)`},
		{"idx_mailing_offer_proofs_org", `CREATE INDEX IF NOT EXISTS idx_mailing_offer_proofs_org ON mailing_offer_proofs (organization_id, created_at DESC)`},
		// Account-manager contacts a proof can be emailed to for review. External
		// reviewers (name + email), NOT platform logins — kept separate from users.
		{"create_mailing_proof_recipients", `CREATE TABLE IF NOT EXISTS mailing_proof_recipients (
			id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id  UUID NOT NULL,
			name             TEXT NOT NULL,
			email            TEXT NOT NULL,
			is_active        BOOLEAN NOT NULL DEFAULT TRUE,
			created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, email)
		)`},
		// Per-send audit of proof emails (which AM got which proof, when, status).
		{"create_mailing_proof_sends", `CREATE TABLE IF NOT EXISTS mailing_proof_sends (
			id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id  UUID NOT NULL,
			proof_id         UUID NOT NULL,
			sending_domain   TEXT NOT NULL DEFAULT '',
			recipient_email  TEXT NOT NULL DEFAULT '',
			recipient_name   TEXT NOT NULL DEFAULT '',
			subject          TEXT NOT NULL DEFAULT '',
			from_name        TEXT NOT NULL DEFAULT '',
			status           TEXT NOT NULL DEFAULT '',
			message_id       TEXT NOT NULL DEFAULT '',
			error            TEXT NOT NULL DEFAULT '',
			created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_mailing_proof_sends_proof", `CREATE INDEX IF NOT EXISTS idx_mailing_proof_sends_proof ON mailing_proof_sends (organization_id, proof_id, created_at DESC)`},
		// Ensure tracking events table has all required columns
		// Ensure partition exists for current month
		{"create_tracking_partition_mar26", `CREATE TABLE IF NOT EXISTS mailing_tracking_events_2026_03 PARTITION OF mailing_tracking_events FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')`},
		// RE-VEHICLED (REQ-094, 2026-09-01): ensure_tracking_email_col and
		// add_tracking_event_time_col now live in partitionedColumnSpecs
		// (migration_skip.go), applied by ensurePartitionedColumns() above with
		// an explicit lock_timeout and retries.
		// Why they could never work here: mailing_tracking_events is
		// PARTITION BY RANGE with 11 partitions; PostgreSQL rejects ADD COLUMN
		// on a partition ("cannot add column to a partition"), so the loop in
		// the old DO block was dead code and the only route — the parent ALTER
		// — needs ACCESS EXCLUSIVE on 12 relations at once. The 5s budget never
		// granted it: prod on 2026-09-01 had `email` on 0/12 relations after
		// weeks of "TIMEOUT (skipped — will retry next boot)", while the queued
		// lock barricaded the table for the full 5s on every boot.
		{"add_tracking_metadata_col", `DO $$ BEGIN ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS metadata JSONB DEFAULT '{}'; EXCEPTION WHEN OTHERS THEN NULL; END $$`},
		{"add_tracking_is_unique_col", `DO $$ BEGIN ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS is_unique BOOLEAN DEFAULT false; EXCEPTION WHEN OTHERS THEN NULL; END $$`},
		// Drop restrictive event_type constraint so hard_bounce, soft_bounce, delivered etc. can be stored
		{"drop_tracking_evt_chk", `ALTER TABLE mailing_tracking_events DROP CONSTRAINT IF EXISTS mailing_tracking_events_event_type_check`},
		// Ensure inbox profiles has email and last_bounce_at columns
		{"add_inbox_email_col", `ALTER TABLE mailing_inbox_profiles ADD COLUMN IF NOT EXISTS email TEXT`},
		{"add_inbox_last_bounce_col", `ALTER TABLE mailing_inbox_profiles ADD COLUMN IF NOT EXISTS last_bounce_at TIMESTAMPTZ`},
		{"drop_status_chk", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_status_check`},
		{"drop_type_chk", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_campaign_type_check`},
		{"drop_send_type_chk", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_send_type_check`},
		// PRUNED (REQ-094, 2026-09-01): widen_status_col.
		// `mailing_campaigns.status` is character varying in prod and every
		// reader treats it as text; the ALTER changed nothing but still took
		// ACCESS EXCLUSIVE on a 401k-row / multi-GB hot table and was cancelled
		// at the 5s budget on every boot.
		// readd_status_chk whitelist MUST include 'finalizing_audience' because
		// reserveCampaignForDeploy() inserts new campaigns with that status
		// (see handlers_pmta_campaign.go). Every boot this runs after
		// drop_status_chk, so the end state is always the whitelist coded
		// here. Later v2 migrations (drop_status_chk_v2, readd_status_chk_v2,
		// drop_status_check_constraint) live ~2000 lines deeper and during
		// the Apr 20 2026 deploy they were unreachable — intermediate
		// migrations hit 5s statement_timeout and the runner stalled before
		// ever reaching them. Result: prod was stuck on the old whitelist
		// and every PMTA campaign POST threw 23514. Adding 'finalizing_audience'
		// here makes the early-boot path self-sufficient regardless of how
		// far down the migration list the runner actually gets.
		//
		// PRUNED (REQ-094, 2026-09-01) — readd_status_chk, and its twin
		// readd_status_chk_v2 ~3600 lines below. The premise above is no longer
		// true: prod has NO `mailing_campaigns_status_check` at all
		// (`pg_constraint` → 0 rows, checked 2026-09-01), so there is no stale
		// whitelist to repair and no 23514 to prevent. ADD CONSTRAINT ... CHECK
		// validates every existing row under ACCESS EXCLUSIVE — 401k rows on a
		// multi-GB heap — so it can never finish inside 5s; it has been erroring
		// on every boot while the preceding drop_status_chk keeps the table
		// clean. Deleting it removes an ACCESS EXCLUSIVE attempt on a send-path
		// table per boot and changes nothing about the live schema. If the
		// constraint is ever wanted back it must be added NOT VALID, out of band.
		{"add_queued_count", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS queued_count INTEGER DEFAULT 0`},
		{"add_list_ids", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS list_ids JSONB DEFAULT '[]'`},
		{"add_suppression_list_ids", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS suppression_list_ids JSONB DEFAULT '[]'`},
		{"add_suppression_segment_ids", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS suppression_segment_ids JSONB DEFAULT '[]'`},
		{"add_isp_quotas", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS isp_quotas JSONB DEFAULT '{}'`},
		{"add_execution_mode", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS execution_mode TEXT DEFAULT 'standard'`},
		{"drop_execution_mode_chk", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_execution_mode_check`},
		// PRUNED (REQ-094): same shape and same evidence as readd_status_chk —
		// `mailing_campaigns_execution_mode_check` is absent in prod and the
		// validating ADD CONSTRAINT cannot complete in 5s. drop_execution_mode_chk
		// immediately above stays, so the end state is unchanged.
		{"add_hard_bounce_count", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS hard_bounce_count INTEGER DEFAULT 0`},
		{"add_soft_bounce_count", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS soft_bounce_count INTEGER DEFAULT 0`},
		{"create_automation_workflows", `CREATE TABLE IF NOT EXISTS mailing_automation_workflows (
			id UUID PRIMARY KEY,
			organization_id UUID NOT NULL,
			name TEXT NOT NULL,
			description TEXT DEFAULT '',
			trigger_type TEXT DEFAULT 'enrollment',
			trigger_config JSONB DEFAULT '{}',
			list_id UUID,
			status TEXT DEFAULT 'draft',
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"create_automation_steps", `CREATE TABLE IF NOT EXISTS mailing_automation_steps (
			id UUID PRIMARY KEY,
			workflow_id UUID NOT NULL REFERENCES mailing_automation_workflows(id) ON DELETE CASCADE,
			step_order INTEGER DEFAULT 0,
			step_type TEXT NOT NULL,
			template_id UUID,
			wait_duration INTEGER DEFAULT 0,
			config JSONB DEFAULT '{}',
			created_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"create_automation_enrollments", `CREATE TABLE IF NOT EXISTS mailing_automation_enrollments (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			workflow_id UUID NOT NULL REFERENCES mailing_automation_workflows(id) ON DELETE CASCADE,
			subscriber_id UUID,
			email TEXT,
			current_step_id UUID,
			current_step INTEGER DEFAULT 0,
			status TEXT DEFAULT 'active',
			enrolled_at TIMESTAMPTZ DEFAULT NOW(),
			next_step_at TIMESTAMPTZ,
			completed_at TIMESTAMPTZ,
			UNIQUE(workflow_id, subscriber_id)
		)`},
		{"add_automation_total_enrolled", `ALTER TABLE mailing_automation_workflows ADD COLUMN IF NOT EXISTS total_enrolled INTEGER DEFAULT 0`},
		{"add_automation_total_completed", `ALTER TABLE mailing_automation_workflows ADD COLUMN IF NOT EXISTS total_completed INTEGER DEFAULT 0`},
		{"add_enrollment_step_id", `ALTER TABLE mailing_automation_enrollments ADD COLUMN IF NOT EXISTS current_step_id UUID`},
		{"add_enrollment_unique", `CREATE UNIQUE INDEX IF NOT EXISTS idx_enrollment_workflow_sub ON mailing_automation_enrollments(workflow_id, subscriber_id)`},
		{"create_campaign_queue", `CREATE TABLE IF NOT EXISTS mailing_campaign_queue (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			campaign_id UUID NOT NULL REFERENCES mailing_campaigns(id) ON DELETE CASCADE,
			subscriber_id UUID NOT NULL REFERENCES mailing_subscribers(id) ON DELETE CASCADE,
			subject VARCHAR(500),
			html_content TEXT,
			plain_content TEXT,
			scheduled_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			priority INTEGER DEFAULT 5,
			predicted_open_prob DECIMAL(5,4),
			predicted_click_prob DECIMAL(5,4),
			predicted_revenue DECIMAL(10,4),
			status VARCHAR(20) DEFAULT 'queued',
			attempts INTEGER DEFAULT 0,
			last_attempt_at TIMESTAMPTZ,
			error_message TEXT,
			message_id VARCHAR(255),
			delivery_server_id UUID,
			sent_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			locked_at TIMESTAMPTZ,
			worker_id VARCHAR(100),
			isp_plan_id UUID,
			wave_id UUID,
			recipient_isp VARCHAR(50),
			selection_rank INTEGER,
			audience_source_type VARCHAR(30),
			audience_source_id UUID
		)`},
		{"create_campaign_queue_indexes", `
			CREATE INDEX IF NOT EXISTS idx_queue_campaign ON mailing_campaign_queue(campaign_id);
			CREATE INDEX IF NOT EXISTS idx_queue_status ON mailing_campaign_queue(status);
			CREATE INDEX IF NOT EXISTS idx_queue_scheduled ON mailing_campaign_queue(scheduled_at) WHERE status = 'queued';
			CREATE INDEX IF NOT EXISTS idx_queue_subscriber ON mailing_campaign_queue(subscriber_id)
		`},
		{"add_queue_locked_at", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS locked_at TIMESTAMPTZ`},
		{"add_queue_worker_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS worker_id VARCHAR(100)`},
		{"add_queue_isp_plan_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS isp_plan_id UUID`},
		{"add_queue_wave_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS wave_id UUID`},
		{"add_queue_recipient_isp", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS recipient_isp VARCHAR(50)`},
		{"add_queue_selection_rank", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS selection_rank INTEGER`},
		{"add_queue_audience_source_type", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS audience_source_type VARCHAR(30)`},
		{"add_queue_audience_source_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS audience_source_id UUID`},
		// Durable injection outbox columns (2026-04-23). Additive only.
		// idempotency_key is nullable on existing rows and gets a unique partial
		// index so new inserts with a populated key are de-duplicated while
		// legacy rows without a key are untouched.
		{"outbox_add_idempotency_key", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS idempotency_key UUID`},
		{"outbox_add_next_attempt_at", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ`},
		{"outbox_add_submitted_at", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS submitted_at TIMESTAMPTZ`},
		{"outbox_add_pmta_response", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS pmta_response TEXT`},
		{"outbox_idempotency_unique_idx", `CREATE UNIQUE INDEX IF NOT EXISTS uq_mcq_idempotency_key ON mailing_campaign_queue (idempotency_key) WHERE idempotency_key IS NOT NULL`},
		{"outbox_stuck_submitting_idx", `CREATE INDEX IF NOT EXISTS idx_mcq_stuck_submitting ON mailing_campaign_queue (locked_at) WHERE status = 'submitting'`},
		{"outbox_next_attempt_idx", `CREATE INDEX IF NOT EXISTS idx_mcq_next_attempt ON mailing_campaign_queue (priority, created_at) WHERE status = 'failed_retryable' AND next_attempt_at IS NOT NULL`},
		// Expand the status CHECK constraint to accept the durable-outbox
		// state-machine values (submitting, accepted, failed_retryable,
		// failed_permanent) alongside every value currently in production use.
		// This runs BEFORE any code writes these states — the state machine is
		// gated behind OutboxMode=durable which ships legacy by default — so
		// expanding the constraint now is harmless and unblocks the flip.
		{"outbox_drop_old_status_chk", `ALTER TABLE mailing_campaign_queue DROP CONSTRAINT IF EXISTS mailing_campaign_queue_status_check`},
		// PRUNED (REQ-094, 2026-09-01): outbox_add_expanded_status_chk.
		// `mailing_campaign_queue_status_check` is absent in prod
		// (`pg_constraint` → 0 rows), so the expansion this entry describes has
		// already been achieved by outbox_drop_old_status_chk above and nothing
		// blocks the durable-outbox flip. The ADD CONSTRAINT itself validates
		// the entire multi-million-row queue under ACCESS EXCLUSIVE — the
		// hottest table on the send path — and was cancelled at 5s on every
		// boot since it shipped.
		{"create_pmta_isp_plans", `CREATE TABLE IF NOT EXISTS mailing_campaign_isp_plans (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			campaign_id UUID NOT NULL REFERENCES mailing_campaigns(id) ON DELETE CASCADE,
			organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
			isp VARCHAR(50) NOT NULL,
			sending_domain VARCHAR(255) NOT NULL,
			sending_profile_id UUID REFERENCES mailing_sending_profiles(id) ON DELETE SET NULL,
			quota INTEGER DEFAULT 0,
			randomize_audience BOOLEAN DEFAULT FALSE,
			throttle_strategy VARCHAR(50) DEFAULT 'auto',
			selection_strategy VARCHAR(50) DEFAULT 'priority_first',
			priority_strategy VARCHAR(50) DEFAULT 'selection_rank',
			timezone VARCHAR(80) DEFAULT 'UTC',
			status VARCHAR(30) DEFAULT 'planned',
			audience_estimated_count INTEGER DEFAULT 0,
			audience_selected_count INTEGER DEFAULT 0,
			enqueued_count INTEGER DEFAULT 0,
			sent_count INTEGER DEFAULT 0,
			failed_count INTEGER DEFAULT 0,
			config_snapshot JSONB DEFAULT '{}',
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"create_pmta_isp_plan_indexes", `CREATE INDEX IF NOT EXISTS idx_campaign_isp_plans_campaign ON mailing_campaign_isp_plans(campaign_id); CREATE INDEX IF NOT EXISTS idx_campaign_isp_plans_status ON mailing_campaign_isp_plans(status, isp)`},
		{"create_pmta_isp_spans", `CREATE TABLE IF NOT EXISTS mailing_campaign_isp_time_spans (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			isp_plan_id UUID NOT NULL REFERENCES mailing_campaign_isp_plans(id) ON DELETE CASCADE,
			campaign_id UUID NOT NULL REFERENCES mailing_campaigns(id) ON DELETE CASCADE,
			span_type VARCHAR(20) DEFAULT 'absolute',
			day_of_week VARCHAR(20),
			start_hour INTEGER,
			end_hour INTEGER,
			start_at TIMESTAMPTZ NOT NULL,
			end_at TIMESTAMPTZ NOT NULL,
			timezone VARCHAR(80) DEFAULT 'UTC',
			source VARCHAR(50) DEFAULT 'manual',
			sort_order INTEGER DEFAULT 0,
			created_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"create_pmta_isp_spans_index", `CREATE INDEX IF NOT EXISTS idx_campaign_isp_time_spans_plan ON mailing_campaign_isp_time_spans(isp_plan_id, sort_order)`},
		{"create_pmta_waves", `CREATE TABLE IF NOT EXISTS mailing_campaign_waves (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			campaign_id UUID NOT NULL REFERENCES mailing_campaigns(id) ON DELETE CASCADE,
			isp_plan_id UUID NOT NULL REFERENCES mailing_campaign_isp_plans(id) ON DELETE CASCADE,
			wave_number INTEGER NOT NULL,
			scheduled_at TIMESTAMPTZ NOT NULL,
			window_start_at TIMESTAMPTZ NOT NULL,
			window_end_at TIMESTAMPTZ NOT NULL,
			cadence_minutes INTEGER DEFAULT 0,
			batch_size INTEGER DEFAULT 0,
			planned_recipients INTEGER DEFAULT 0,
			enqueued_recipients INTEGER DEFAULT 0,
			status VARCHAR(30) DEFAULT 'planned',
			idempotency_key VARCHAR(255) NOT NULL,
			sqs_message_id VARCHAR(255),
			started_at TIMESTAMPTZ,
			completed_at TIMESTAMPTZ,
			failed_at TIMESTAMPTZ,
			last_error TEXT,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW(),
			UNIQUE (isp_plan_id, wave_number),
			UNIQUE (idempotency_key)
		)`},
		{"create_pmta_waves_indexes", `CREATE INDEX IF NOT EXISTS idx_campaign_waves_due ON mailing_campaign_waves(status, scheduled_at); CREATE INDEX IF NOT EXISTS idx_campaign_waves_campaign ON mailing_campaign_waves(campaign_id, isp_plan_id)`},
		{"create_pmta_plan_recipients", `CREATE TABLE IF NOT EXISTS mailing_campaign_plan_recipients (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			campaign_id UUID NOT NULL REFERENCES mailing_campaigns(id) ON DELETE CASCADE,
			isp_plan_id UUID NOT NULL REFERENCES mailing_campaign_isp_plans(id) ON DELETE CASCADE,
			wave_id UUID REFERENCES mailing_campaign_waves(id) ON DELETE SET NULL,
			subscriber_id UUID NOT NULL REFERENCES mailing_subscribers(id) ON DELETE CASCADE,
			email VARCHAR(255) NOT NULL,
			recipient_isp VARCHAR(50) NOT NULL,
			selection_rank INTEGER NOT NULL,
			audience_source_type VARCHAR(30) NOT NULL,
			audience_source_id UUID,
			status VARCHAR(20) DEFAULT 'selected',
			queued_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			UNIQUE (isp_plan_id, subscriber_id)
		)`},
		{"create_pmta_plan_recipients_indexes", `CREATE INDEX IF NOT EXISTS idx_campaign_plan_recipients_plan ON mailing_campaign_plan_recipients(isp_plan_id, status, selection_rank); CREATE INDEX IF NOT EXISTS idx_campaign_plan_recipients_wave ON mailing_campaign_plan_recipients(wave_id)`},
		{"create_queue_wave_indexes", `CREATE INDEX IF NOT EXISTS idx_queue_wave_id ON mailing_campaign_queue(wave_id); CREATE INDEX IF NOT EXISTS idx_queue_campaign_wave_schedule ON mailing_campaign_queue(campaign_id, wave_id, scheduled_at)`},
		{"create_suppressions_table", `CREATE TABLE IF NOT EXISTS mailing_suppressions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			email VARCHAR(255) NOT NULL,
			reason TEXT,
			source VARCHAR(50),
			active BOOLEAN DEFAULT true,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW(),
			CONSTRAINT mailing_suppressions_email_key UNIQUE (email)
		)`},
		{"create_suppressions_index", `CREATE INDEX IF NOT EXISTS idx_suppressions_active_email ON mailing_suppressions(email) WHERE active = true`},
		// Brand-scoped suppression — subscribers who unsubscribe from the TOP
		// link of a brand's email (e.g. *.discountblog.com) stay mailable for
		// other brands. Keyed by (org, email_hash, brand_root) with the same
		// MD5 convention as mailing_global_suppressions for hub parity.
		{"create_domain_suppressions_table", `CREATE TABLE IF NOT EXISTS mailing_domain_suppressions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			email VARCHAR(255) NOT NULL,
			email_hash VARCHAR(64) NOT NULL,
			brand_root VARCHAR(253) NOT NULL,
			reason VARCHAR(50) NOT NULL,
			source VARCHAR(50),
			isp VARCHAR(50),
			source_ip INET,
			campaign_id UUID,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW(),
			CONSTRAINT mailing_domain_suppressions_unique UNIQUE (organization_id, email_hash, brand_root)
		)`},
		{"create_domain_suppressions_lookup_idx", `CREATE INDEX IF NOT EXISTS idx_domsupp_lookup ON mailing_domain_suppressions (brand_root, email_hash)`},
		{"create_domain_suppressions_org_idx", `CREATE INDEX IF NOT EXISTS idx_domsupp_org ON mailing_domain_suppressions (organization_id, created_at DESC)`},
		// Supporting partial indexes so complete_finished_campaigns' (and reset_orphaned_sending's)
		// anti-joins are tiny index probes instead of scanning every queue/wave row per campaign.
		// Without them the cleanup cost ~79k and timed out every boot (and on the old shared-conn
		// runner that silently blocked later migrations). Partial = only the ~78k active queue rows /
		// ~20k active wave rows out of 10.9M / 1.9M total. Built CONCURRENTLY on prod out-of-band.
		//
		// Guarded by a pg_indexes catalog check, NOT plain CREATE INDEX IF NOT EXISTS: the latter
		// grabs a SHARE lock on the table BEFORE checking existence, so on these constantly-written
		// tables even the no-op path blocked on the hot-table lock and got cancelled at 5s every boot.
		// The catalog check takes no table lock on the skip path (prod), and only CREATEs on a fresh
		// DB where the tables are empty and the brief lock is free.
		{"idx_queue_active_by_campaign", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_queue_active_by_campaign') THEN
				CREATE INDEX idx_queue_active_by_campaign ON mailing_campaign_queue(campaign_id) WHERE status IN ('queued','sending','claimed');
			END IF;
		END $$`},
		{"idx_waves_active_by_campaign", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_waves_active_by_campaign') THEN
				CREATE INDEX idx_waves_active_by_campaign ON mailing_campaign_waves(campaign_id) WHERE status IN ('planned','enqueuing','dispatched');
			END IF;
		END $$`},
		// Mark genuinely-finished 'sending' campaigns 'sent': no active queue rows, no active waves,
		// and >=1 completed wave. With the indexes above the plan is ~48ms. FOR UPDATE ... SKIP LOCKED
		// so we never block on a campaign row the live app is mutating — those are simply skipped and
		// caught on a later boot. Without it the UPDATE waited >5s on row locks and got cancelled
		// every boot (the "canceling statement due to user request" we saw); idempotent + eventually
		// consistent across boots.
		//
		// The last predicate is the produced-vs-landed gate (REQ-082, 2026-09-01) and
		// MUST stay in lockstep with campaignLandedGateClause in
		// internal/worker/campaign_scheduler.go — the runtime sweep and this boot sweep
		// are the two sites that flip a campaign 'sent', and gating only one of them
		// means the next ECS bounce re-does what the runtime refused. Absence of queue
		// rows is not proof of delivery once a wave can be marked 'completed' at Kafka
		// PRODUCE time: on 2026-09-01 that flipped 24 board campaigns terminal with
		// 0-40% of their audience still in the broker, and the self-check janitor
		// cancelled 80,514 recipients as they landed.
		//
		// 'produced' (REQ-089) is an ACTIVE wave status and must appear in the
		// active-wave list below: a Kafka-routed wave sits in 'produced' from the
		// moment its recipients are handed to the broker until the last one lands
		// in mailing_campaign_queue. Omitting it would re-open exactly the hole
		// REQ-082 closed — the campaign flips 'sent' while the wave is still
		// landing, and the self-check janitor cancels every row that arrives after.
		{"complete_finished_campaigns", `UPDATE mailing_campaigns SET status = 'sent', completed_at = COALESCE(completed_at, NOW()), updated_at = NOW()
			WHERE id IN (
				SELECT c.id FROM mailing_campaigns c
				WHERE c.status = 'sending'
				AND NOT EXISTS (SELECT 1 FROM mailing_campaign_queue q WHERE q.campaign_id = c.id AND q.status IN ('queued','sending','claimed'))
				AND NOT EXISTS (SELECT 1 FROM mailing_campaign_waves w WHERE w.campaign_id = c.id AND w.status IN ('planned','enqueuing','dispatched','produced'))
				AND EXISTS (SELECT 1 FROM mailing_campaign_waves w2 WHERE w2.campaign_id = c.id AND w2.status = 'completed')
				AND COALESCE((SELECT SUM(w3.enqueued_recipients) FROM mailing_campaign_waves w3 WHERE w3.campaign_id = c.id), 0)
				    <= (SELECT COUNT(*) FROM mailing_campaign_queue q2 WHERE q2.campaign_id = c.id)
				FOR UPDATE OF c SKIP LOCKED
			)`},
		// 'produced' is active here too (REQ-089): cancelling a campaign whose wave
		// is still landing would abandon every recipient still in the broker.
		{"reset_orphaned_sending_v3", `UPDATE mailing_campaigns SET status = 'cancelled', completed_at = NOW(), updated_at = NOW()
			WHERE status = 'sending'
			AND NOT EXISTS (SELECT 1 FROM mailing_campaign_queue q WHERE q.campaign_id = mailing_campaigns.id AND q.status IN ('queued','sending','claimed'))
			AND NOT EXISTS (SELECT 1 FROM mailing_campaign_waves w WHERE w.campaign_id = mailing_campaigns.id AND w.status IN ('planned','enqueuing','dispatched','produced'))
			AND started_at < NOW() - INTERVAL '24 hours'`},
		{"unstick_locked_queue_items", `UPDATE mailing_campaign_queue SET status = 'queued', worker_id = NULL, locked_at = NULL WHERE status = 'sending' AND locked_at < NOW() - INTERVAL '10 minutes'`},
		// Seed IP pools and warmup IPs (originally in migration 030, may not exist in production RDS)
		{"seed_warmup_pool", `INSERT INTO mailing_ip_pools (organization_id, name, description, pool_type, status)
			VALUES ('00000000-0000-0000-0000-000000000001', 'warmup-pool', '4 IPs for warmup rotation (.177-.180)', 'warmup', 'active')
			ON CONFLICT (organization_id, name) DO UPDATE SET description = '4 IPs for warmup rotation (.177-.180)', updated_at = NOW()`},
		{"seed_default_pool", `INSERT INTO mailing_ip_pools (organization_id, name, description, pool_type, status)
			VALUES ('00000000-0000-0000-0000-000000000001', 'default-pool', 'All 16 IPs — production sending', 'dedicated', 'active')
			ON CONFLICT (organization_id, name) DO NOTHING`},
		{"seed_warmup_ips", `DO $$
		DECLARE
			org_id UUID := '00000000-0000-0000-0000-000000000001';
			wp_id UUID;
		BEGIN
			SELECT id INTO wp_id FROM mailing_ip_pools WHERE organization_id = org_id AND name = 'warmup-pool';
			IF wp_id IS NOT NULL THEN
				INSERT INTO mailing_ip_addresses (organization_id, ip_address, hostname, pool_id, acquisition_type, hosting_provider, cidr_block, status, warmup_stage, warmup_day, warmup_daily_limit, rdns_verified, reputation_score)
				VALUES
					(org_id, '15.204.22.176', 'mta1.mail.projectjarvis.io', wp_id, 'purchased', 'OVH', '15.204.22.176/28', 'warmup', 'warming', 1, 200, true, 50.0),
					(org_id, '15.204.22.177', 'mta2.mail.projectjarvis.io', wp_id, 'purchased', 'OVH', '15.204.22.176/28', 'warmup', 'warming', 1, 200, true, 50.0),
					(org_id, '15.204.22.178', 'mta3.mail.projectjarvis.io', wp_id, 'purchased', 'OVH', '15.204.22.176/28', 'warmup', 'warming', 1, 200, true, 50.0),
					(org_id, '15.204.22.179', 'mta4.mail.projectjarvis.io', wp_id, 'purchased', 'OVH', '15.204.22.176/28', 'warmup', 'warming', 1, 200, true, 50.0)
				ON CONFLICT DO NOTHING;
			END IF;
		END $$`},
		// Ensure api_endpoint column exists before referencing it
		{"add_api_endpoint_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS api_endpoint VARCHAR(500)`},
		// One-time fix: profiles seeded with wrong host 178.128.215.13 → correct OVH PMTA server
		{"fix_pmta_host_178_to_ovh", `UPDATE mailing_sending_profiles SET smtp_host = '15.204.101.125', api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE vendor_type = 'pmta' AND smtp_host = '178.128.215.13'`},
		// Ensure PMTA profiles with correct host also have api_endpoint set
		{"set_api_endpoint_for_ovh", `UPDATE mailing_sending_profiles SET api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE vendor_type = 'pmta' AND smtp_host = '15.204.101.125' AND (api_endpoint IS NULL OR api_endpoint = '')`},
		{"fix_pmta_bridge_port_19099", `UPDATE mailing_sending_profiles SET api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE vendor_type = 'pmta' AND smtp_host = '15.204.101.125' AND api_endpoint != 'http://15.204.101.125:19099'`},
		// Marketing-site lead capture (internal/api/marketing_leads.go). Global,
		// pre-tenant: no organization_id, read only through the admin-key route.
		{"create_marketing_leads", `CREATE TABLE IF NOT EXISTS marketing_leads (id UUID PRIMARY KEY DEFAULT gen_random_uuid(), kind TEXT NOT NULL CHECK (kind IN ('early_access','demo','contact','api_access','onboarding')), email TEXT NOT NULL, name TEXT NOT NULL DEFAULT '', company TEXT NOT NULL DEFAULT '', role TEXT NOT NULL DEFAULT '', website_url TEXT NOT NULL DEFAULT '', volume TEXT NOT NULL DEFAULT '', use_case TEXT NOT NULL DEFAULT '', current_platform TEXT NOT NULL DEFAULT '', notes TEXT NOT NULL DEFAULT '', source_page TEXT NOT NULL DEFAULT '', marketing_opt_in BOOLEAN NOT NULL DEFAULT FALSE, google_subject TEXT NOT NULL DEFAULT '', ip_hash TEXT NOT NULL DEFAULT '', user_agent TEXT NOT NULL DEFAULT '', dedupe_key TEXT NOT NULL UNIQUE, notify_attempts INT NOT NULL DEFAULT 0, notify_claimed_at TIMESTAMPTZ, notified_at TIMESTAMPTZ, notify_error TEXT NOT NULL DEFAULT '', created_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`},
		{"create_marketing_leads_pending_idx", `CREATE INDEX IF NOT EXISTS idx_marketing_leads_pending ON marketing_leads (created_at) WHERE notified_at IS NULL`},
		{"create_marketing_lead_rate", `CREATE TABLE IF NOT EXISTS marketing_lead_rate (bucket TEXT NOT NULL, window_start TIMESTAMPTZ NOT NULL, hits INT NOT NULL DEFAULT 0, PRIMARY KEY (bucket, window_start))`},
		// Seed quizfiesta.com profile if not present
		{"seed_quizfiesta_profile", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'QuizFiesta PMTA', 'pmta', 'QuizFiesta', 'hello@em.quizfiesta.com', 'reply@em.quizfiesta.com', 'em.quizfiesta.com', '15.204.101.125', 587, 'http://15.204.101.125:19099', 'trk.em.quizfiesta.com', 3200, 25000, 'warmup-pool', 'active', false, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE sending_domain = 'em.quizfiesta.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		// === KumoMTA Colo1 (OVH 40.160.129.116) infrastructure + per-brand profiles ===
		// Server + per-brand single-IP pools + IPs + sending profiles. Profiles are
		// vendor_type='pmta' (so every deploy/preflight/wave gate accepts them) with
		// routing_mode='kumo' so ProfileBasedSender uses the KumoMTA injector
		// (X-Virtual-MTA content header). pool_prefix='<brand>' -> '<brand>-general-pool'
		// (one dedicated IP) -> vmtaShortName(hostname)=mtaN -> Kumo egress source mtaN.
		{"seed_kumo_server", `INSERT INTO mailing_pmta_servers (id, organization_id, name, host, smtp_port, mgmt_port, provider, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'KumoMTA Colo1 (OVH)', '40.160.129.116', 25, 19099, 'OVH-Kumo', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_pmta_servers WHERE host = '40.160.129.116' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_kumo_pool_mpf", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mpf-general-pool', 'KumoMTA em.mypersonalfinancial.com', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mpf-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_kumo_pool_pmd", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'pmd-general-pool', 'KumoMTA em.paymydebit.com', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'pmd-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_kumo_pool_trb", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'trb-general-pool', 'KumoMTA em.theretirementblog.com', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'trb-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_kumo_ip_mpf", `INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, acquisition_type, hosting_provider, pmta_server_id, pool_id, status, warmup_stage, warmup_daily_limit, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', '51.81.135.220'::inet, 'mta1.mail.em.mypersonalfinancial.com', 'leased', 'OVH', (SELECT id FROM mailing_pmta_servers WHERE host = '40.160.129.116' AND organization_id = '00000000-0000-0000-0000-000000000001' LIMIT 1), (SELECT id FROM mailing_ip_pools WHERE name = 'mpf-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001' LIMIT 1), 'warmup', 'warming', 200, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_addresses WHERE ip_address = '51.81.135.220'::inet)`},
		{"seed_kumo_ip_pmd", `INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, acquisition_type, hosting_provider, pmta_server_id, pool_id, status, warmup_stage, warmup_daily_limit, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', '51.81.135.221'::inet, 'mta2.mail.em.paymydebit.com', 'leased', 'OVH', (SELECT id FROM mailing_pmta_servers WHERE host = '40.160.129.116' AND organization_id = '00000000-0000-0000-0000-000000000001' LIMIT 1), (SELECT id FROM mailing_ip_pools WHERE name = 'pmd-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001' LIMIT 1), 'warmup', 'warming', 200, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_addresses WHERE ip_address = '51.81.135.221'::inet)`},
		{"seed_kumo_ip_trb", `INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, acquisition_type, hosting_provider, pmta_server_id, pool_id, status, warmup_stage, warmup_daily_limit, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', '51.81.135.222'::inet, 'mta3.mail.em.theretirementblog.com', 'leased', 'OVH', (SELECT id FROM mailing_pmta_servers WHERE host = '40.160.129.116' AND organization_id = '00000000-0000-0000-0000-000000000001' LIMIT 1), (SELECT id FROM mailing_ip_pools WHERE name = 'trb-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001' LIMIT 1), 'warmup', 'warming', 200, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_addresses WHERE ip_address = '51.81.135.222'::inet)`},
		{"seed_kumo_profile_mpf", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, pool_prefix, routing_mode, via_ses, status, is_default, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'MyPersonalFinancial (KumoMTA)', 'pmta', 'My Personal Financial', 'hello@em.mypersonalfinancial.com', 'reply@em.mypersonalfinancial.com', 'em.mypersonalfinancial.com', '40.160.129.116', 587, 'http://40.160.129.116:19099', 'projectjarvis.io', 3200, 25000, 'mpf', 'kumo', false, 'active', false, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE sending_domain = 'em.mypersonalfinancial.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_kumo_profile_pmd", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, pool_prefix, routing_mode, via_ses, status, is_default, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'PayMyDebit (KumoMTA)', 'pmta', 'PayMyDebit', 'hello@em.paymydebit.com', 'reply@em.paymydebit.com', 'em.paymydebit.com', '40.160.129.116', 587, 'http://40.160.129.116:19099', 'projectjarvis.io', 3200, 25000, 'pmd', 'kumo', false, 'active', false, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE sending_domain = 'em.paymydebit.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_kumo_profile_trb", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, pool_prefix, routing_mode, via_ses, status, is_default, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'TheRetirementBlog (KumoMTA)', 'pmta', 'The Retirement Blog', 'hello@em.theretirementblog.com', 'reply@em.theretirementblog.com', 'em.theretirementblog.com', '40.160.129.116', 587, 'http://40.160.129.116:19099', 'projectjarvis.io', 3200, 25000, 'trb', 'kumo', false, 'active', false, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE sending_domain = 'em.theretirementblog.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},

		// === nx wave (2026-09-18): 223 additive sending domains, 2 idle IPs each ===
		// Generated by agents/jobs/nx_profile_seed.py. ONE idempotent 223-row INSERT:
		// 223 separate statements would each burn a slot in the 5s-per-statement
		// budget, where a timeout logs "skipped, will retry next boot" forever.
		// status='draft' deliberately — the planner filters status='active', so a
		// draft profile cannot be picked up for a live send until its pool, its DKIM
		// key and its proof send are real.
		{"nx_wave_sending_profiles_20260918", `
INSERT INTO mailing_sending_profiles (
    id, organization_id, name, vendor_type, from_name, from_email, reply_email,
    sending_domain, smtp_host, smtp_port, tracking_domain, hourly_limit,
    daily_limit, pool_prefix, routing_mode, via_ses, status, is_default,
    created_at, updated_at)
SELECT gen_random_uuid(), v.org::uuid, v.name, v.vendor, v.from_name, v.from_email,
       v.reply_email, v.sending_domain, v.smtp_host, v.smtp_port, v.tracking_domain,
       v.hourly_limit, v.daily_limit, v.pool_prefix, v.routing_mode, v.via_ses,
       v.status, v.is_default, NOW(), NOW()
FROM (VALUES
    ('00000000-0000-0000-0000-000000000001', 'NX AAD pg', 'pmta', 'Dana @ American Auto & Driver', 'hello@pg.aadwd.com', 'reply@pg.aadwd.com', 'pg.aadwd.com', '40.160.129.116', 587, 'trk.em.aadwd.com', 1500, 12000, 'aadpg', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX AAD ls', 'pmta', 'Dana @ American Auto & Driver', 'hello@ls.aadwd.com', 'reply@ls.aadwd.com', 'ls.aadwd.com', '40.160.129.116', 587, 'trk.em.aadwd.com', 1500, 12000, 'aadls', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC rp', 'pmta', 'Grace @ Best Credit Care', 'hello@rp.bestcreditcare.com', 'reply@rp.bestcreditcare.com', 'rp.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccrp', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC gk', 'pmta', 'Grace @ Best Credit Care', 'hello@gk.bestcreditcare.com', 'reply@gk.bestcreditcare.com', 'gk.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccgk', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC ru', 'pmta', 'Grace @ Best Credit Care', 'hello@ru.bestcreditcare.com', 'reply@ru.bestcreditcare.com', 'ru.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccru', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC pz', 'pmta', 'Grace @ Best Credit Care', 'hello@pz.bestcreditcare.com', 'reply@pz.bestcreditcare.com', 'pz.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccpz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC rk', 'pmta', 'Grace @ Best Credit Care', 'hello@rk.bestcreditcare.com', 'reply@rk.bestcreditcare.com', 'rk.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccrk', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC ct', 'pmta', 'Grace @ Best Credit Care', 'hello@ct.bestcreditcare.com', 'reply@ct.bestcreditcare.com', 'ct.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccct', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC xa', 'pmta', 'Grace @ Best Credit Care', 'hello@xa.bestcreditcare.com', 'reply@xa.bestcreditcare.com', 'xa.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccxa', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC ax', 'pmta', 'Grace @ Best Credit Care', 'hello@ax.bestcreditcare.com', 'reply@ax.bestcreditcare.com', 'ax.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccax', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC gp', 'pmta', 'Grace @ Best Credit Care', 'hello@gp.bestcreditcare.com', 'reply@gp.bestcreditcare.com', 'gp.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccgp', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC rs', 'pmta', 'Grace @ Best Credit Care', 'hello@rs.bestcreditcare.com', 'reply@rs.bestcreditcare.com', 'rs.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccrs', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BCC on', 'pmta', 'Grace @ Best Credit Care', 'hello@on.bestcreditcare.com', 'reply@on.bestcreditcare.com', 'on.bestcreditcare.com', '40.160.129.116', 587, 'trk.em.bestcreditcare.com', 1500, 12000, 'bccon', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BW us', 'pmta', 'Marcus @ Business Weekly Pro', 'hello@us.businessweeklypro.com', 'reply@us.businessweeklypro.com', 'us.businessweeklypro.com', '15.204.101.125', 587, 't.em.businessweeklypro.com', 1500, 12000, 'bwus', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX BW yr', 'pmta', 'Marcus @ Business Weekly Pro', 'hello@yr.businessweeklypro.com', 'reply@yr.businessweeklypro.com', 'yr.businessweeklypro.com', '15.204.101.125', 587, 't.em.businessweeklypro.com', 1500, 12000, 'bwyr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX CI oj', 'pmta', 'Maria @ Casa Insure', 'hello@oj.casainsure.com', 'reply@oj.casainsure.com', 'oj.casainsure.com', '15.204.101.125', 587, 't.em.casainsure.com', 1500, 12000, 'cioj', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX CI gu', 'pmta', 'Maria @ Casa Insure', 'hello@gu.casainsure.com', 'reply@gu.casainsure.com', 'gu.casainsure.com', '15.204.101.125', 587, 't.em.casainsure.com', 1500, 12000, 'cigu', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX CP ur', 'pmta', 'Diane @ Consumer Pro', 'hello@ur.consumerpro.net', 'reply@ur.consumerpro.net', 'ur.consumerpro.net', '15.204.101.125', 587, 't.em.consumerpro.net', 1500, 12000, 'cpur', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX CP pp', 'pmta', 'Diane @ Consumer Pro', 'hello@pp.consumerpro.net', 'reply@pp.consumerpro.net', 'pp.consumerpro.net', '15.204.101.125', 587, 't.em.consumerpro.net', 1500, 12000, 'cppp', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB pf', 'pmta', 'Jamie @ Discount Blog', 'hello@pf.discountblog.com', 'reply@pf.discountblog.com', 'pf.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbpf', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB gr', 'pmta', 'Jamie @ Discount Blog', 'hello@gr.discountblog.com', 'reply@gr.discountblog.com', 'gr.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbgr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB il', 'pmta', 'Jamie @ Discount Blog', 'hello@il.discountblog.com', 'reply@il.discountblog.com', 'il.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbil', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB al', 'pmta', 'Jamie @ Discount Blog', 'hello@al.discountblog.com', 'reply@al.discountblog.com', 'al.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbal', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB ae', 'pmta', 'Jamie @ Discount Blog', 'hello@ae.discountblog.com', 'reply@ae.discountblog.com', 'ae.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbae', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB am', 'pmta', 'Jamie @ Discount Blog', 'hello@am.discountblog.com', 'reply@am.discountblog.com', 'am.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbam', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB qi', 'pmta', 'Jamie @ Discount Blog', 'hello@qi.discountblog.com', 'reply@qi.discountblog.com', 'qi.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbqi', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB iy', 'pmta', 'Jamie @ Discount Blog', 'hello@iy.discountblog.com', 'reply@iy.discountblog.com', 'iy.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbiy', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB aa', 'pmta', 'Jamie @ Discount Blog', 'hello@aa.discountblog.com', 'reply@aa.discountblog.com', 'aa.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbaa', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB jt', 'pmta', 'Jamie @ Discount Blog', 'hello@jt.discountblog.com', 'reply@jt.discountblog.com', 'jt.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbjt', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB dc', 'pmta', 'Jamie @ Discount Blog', 'hello@dc.discountblog.com', 'reply@dc.discountblog.com', 'dc.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbdc', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB wn', 'pmta', 'Jamie @ Discount Blog', 'hello@wn.discountblog.com', 'reply@wn.discountblog.com', 'wn.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbwn', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB nn', 'pmta', 'Jamie @ Discount Blog', 'hello@nn.discountblog.com', 'reply@nn.discountblog.com', 'nn.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbnn', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB dx', 'pmta', 'Jamie @ Discount Blog', 'hello@dx.discountblog.com', 'reply@dx.discountblog.com', 'dx.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbdx', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB mh', 'pmta', 'Jamie @ Discount Blog', 'hello@mh.discountblog.com', 'reply@mh.discountblog.com', 'mh.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbmh', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB km', 'pmta', 'Jamie @ Discount Blog', 'hello@km.discountblog.com', 'reply@km.discountblog.com', 'km.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbkm', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB hk', 'pmta', 'Jamie @ Discount Blog', 'hello@hk.discountblog.com', 'reply@hk.discountblog.com', 'hk.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbhk', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB ez', 'pmta', 'Jamie @ Discount Blog', 'hello@ez.discountblog.com', 'reply@ez.discountblog.com', 'ez.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbez', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB jy', 'pmta', 'Jamie @ Discount Blog', 'hello@jy.discountblog.com', 'reply@jy.discountblog.com', 'jy.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbjy', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB sx', 'pmta', 'Jamie @ Discount Blog', 'hello@sx.discountblog.com', 'reply@sx.discountblog.com', 'sx.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbsx', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB cm', 'pmta', 'Jamie @ Discount Blog', 'hello@cm.discountblog.com', 'reply@cm.discountblog.com', 'cm.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbcm', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB sq', 'pmta', 'Jamie @ Discount Blog', 'hello@sq.discountblog.com', 'reply@sq.discountblog.com', 'sq.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbsq', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB fp', 'pmta', 'Jamie @ Discount Blog', 'hello@fp.discountblog.com', 'reply@fp.discountblog.com', 'fp.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbfp', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB wm', 'pmta', 'Jamie @ Discount Blog', 'hello@wm.discountblog.com', 'reply@wm.discountblog.com', 'wm.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbwm', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX DB gs', 'pmta', 'Jamie @ Discount Blog', 'hello@gs.discountblog.com', 'reply@gs.discountblog.com', 'gs.discountblog.com', '15.204.101.125', 587, 't.em.discountblog.com', 1500, 12000, 'dbgs', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FC ot', 'pmta', 'Eleanor @ Financial Calculate', 'hello@ot.financialcalculate.com', 'reply@ot.financialcalculate.com', 'ot.financialcalculate.com', '15.204.101.125', 587, 't.em.financialcalculate.com', 1500, 12000, 'fcot', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FC rc', 'pmta', 'Eleanor @ Financial Calculate', 'hello@rc.financialcalculate.com', 'reply@rc.financialcalculate.com', 'rc.financialcalculate.com', '15.204.101.125', 587, 't.em.financialcalculate.com', 1500, 12000, 'fcrc', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH uz', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@uz.firsttimebuyerhomeloan.com', 'reply@uz.firsttimebuyerhomeloan.com', 'uz.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthuz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH ho', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@ho.firsttimebuyerhomeloan.com', 'reply@ho.firsttimebuyerhomeloan.com', 'ho.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthho', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH ag', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@ag.firsttimebuyerhomeloan.com', 'reply@ag.firsttimebuyerhomeloan.com', 'ag.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthag', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH nw', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@nw.firsttimebuyerhomeloan.com', 'reply@nw.firsttimebuyerhomeloan.com', 'nw.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthnw', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH nd', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@nd.firsttimebuyerhomeloan.com', 'reply@nd.firsttimebuyerhomeloan.com', 'nd.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthnd', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH to', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@to.firsttimebuyerhomeloan.com', 'reply@to.firsttimebuyerhomeloan.com', 'to.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthto', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH px', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@px.firsttimebuyerhomeloan.com', 'reply@px.firsttimebuyerhomeloan.com', 'px.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthpx', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH mz', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@mz.firsttimebuyerhomeloan.com', 'reply@mz.firsttimebuyerhomeloan.com', 'mz.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthmz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH gm', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@gm.firsttimebuyerhomeloan.com', 'reply@gm.firsttimebuyerhomeloan.com', 'gm.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthgm', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH ma', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@ma.firsttimebuyerhomeloan.com', 'reply@ma.firsttimebuyerhomeloan.com', 'ma.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthma', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX FTH vp', 'pmta', 'Ethan @ First Time Buyer Home Loan', 'hello@vp.firsttimebuyerhomeloan.com', 'reply@vp.firsttimebuyerhomeloan.com', 'vp.firsttimebuyerhomeloan.com', '40.160.129.116', 587, 'trk.em.firsttimebuyerhomeloan.com', 1500, 12000, 'fthvp', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HFC bl', 'pmta', 'Holly @ Home Finance & Credit Lines', 'hello@bl.hfcl.net', 'reply@bl.hfcl.net', 'bl.hfcl.net', '40.160.129.116', 587, 'trk.em.hfcl.net', 1500, 12000, 'hfcbl', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HFC ox', 'pmta', 'Holly @ Home Finance & Credit Lines', 'hello@ox.hfcl.net', 'reply@ox.hfcl.net', 'ox.hfcl.net', '40.160.129.116', 587, 'trk.em.hfcl.net', 1500, 12000, 'hfcox', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ zk', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@zk.homeloansbyjaime.com', 'reply@zk.homeloansbyjaime.com', 'zk.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljzk', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ fr', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@fr.homeloansbyjaime.com', 'reply@fr.homeloansbyjaime.com', 'fr.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljfr', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ yh', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@yh.homeloansbyjaime.com', 'reply@yh.homeloansbyjaime.com', 'yh.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljyh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ hi', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@hi.homeloansbyjaime.com', 'reply@hi.homeloansbyjaime.com', 'hi.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljhi', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ ww', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@ww.homeloansbyjaime.com', 'reply@ww.homeloansbyjaime.com', 'ww.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljww', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ dk', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@dk.homeloansbyjaime.com', 'reply@dk.homeloansbyjaime.com', 'dk.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljdk', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ fz', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@fz.homeloansbyjaime.com', 'reply@fz.homeloansbyjaime.com', 'fz.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljfz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ vv', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@vv.homeloansbyjaime.com', 'reply@vv.homeloansbyjaime.com', 'vv.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljvv', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ zz', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@zz.homeloansbyjaime.com', 'reply@zz.homeloansbyjaime.com', 'zz.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljzz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ fk', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@fk.homeloansbyjaime.com', 'reply@fk.homeloansbyjaime.com', 'fk.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljfk', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HLJ qk', 'pmta', 'Jaime @ Home Loans by Jaime', 'hello@qk.homeloansbyjaime.com', 'reply@qk.homeloansbyjaime.com', 'qk.homeloansbyjaime.com', '40.160.129.116', 587, 'trk.em.homeloansbyjaime.com', 1500, 12000, 'hljqk', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT jk', 'pmta', 'History Thinking', 'hello@jk.historythinking.com', 'reply@jk.historythinking.com', 'jk.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htjk', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ps', 'pmta', 'History Thinking', 'hello@ps.historythinking.com', 'reply@ps.historythinking.com', 'ps.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htps', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ux', 'pmta', 'History Thinking', 'hello@ux.historythinking.com', 'reply@ux.historythinking.com', 'ux.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htux', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ck', 'pmta', 'History Thinking', 'hello@ck.historythinking.com', 'reply@ck.historythinking.com', 'ck.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htck', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT qn', 'pmta', 'History Thinking', 'hello@qn.historythinking.com', 'reply@qn.historythinking.com', 'qn.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htqn', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT fi', 'pmta', 'History Thinking', 'hello@fi.historythinking.com', 'reply@fi.historythinking.com', 'fi.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htfi', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT bb', 'pmta', 'History Thinking', 'hello@bb.historythinking.com', 'reply@bb.historythinking.com', 'bb.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htbb', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT at', 'pmta', 'History Thinking', 'hello@at.historythinking.com', 'reply@at.historythinking.com', 'at.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htat', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT na', 'pmta', 'History Thinking', 'hello@na.historythinking.com', 'reply@na.historythinking.com', 'na.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htna', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT we', 'pmta', 'History Thinking', 'hello@we.historythinking.com', 'reply@we.historythinking.com', 'we.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htwe', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT hw', 'pmta', 'History Thinking', 'hello@hw.historythinking.com', 'reply@hw.historythinking.com', 'hw.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'hthw', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ub', 'pmta', 'History Thinking', 'hello@ub.historythinking.com', 'reply@ub.historythinking.com', 'ub.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htub', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ye', 'pmta', 'History Thinking', 'hello@ye.historythinking.com', 'reply@ye.historythinking.com', 'ye.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htye', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT mu', 'pmta', 'History Thinking', 'hello@mu.historythinking.com', 'reply@mu.historythinking.com', 'mu.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htmu', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ij', 'pmta', 'History Thinking', 'hello@ij.historythinking.com', 'reply@ij.historythinking.com', 'ij.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htij', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ib', 'pmta', 'History Thinking', 'hello@ib.historythinking.com', 'reply@ib.historythinking.com', 'ib.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htib', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT yu', 'pmta', 'History Thinking', 'hello@yu.historythinking.com', 'reply@yu.historythinking.com', 'yu.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htyu', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT wc', 'pmta', 'History Thinking', 'hello@wc.historythinking.com', 'reply@wc.historythinking.com', 'wc.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htwc', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT jj', 'pmta', 'History Thinking', 'hello@jj.historythinking.com', 'reply@jj.historythinking.com', 'jj.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htjj', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ly', 'pmta', 'History Thinking', 'hello@ly.historythinking.com', 'reply@ly.historythinking.com', 'ly.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htly', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT vr', 'pmta', 'History Thinking', 'hello@vr.historythinking.com', 'reply@vr.historythinking.com', 'vr.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htvr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HT ph', 'pmta', 'History Thinking', 'hello@ph.historythinking.com', 'reply@ph.historythinking.com', 'ph.historythinking.com', '15.204.107.107', 587, 'trk.em.historythinking.com', 1500, 12000, 'htph', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM nz', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@nz.hometracmortgage.com', 'reply@nz.hometracmortgage.com', 'nz.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmnz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM wb', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@wb.hometracmortgage.com', 'reply@wb.hometracmortgage.com', 'wb.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmwb', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM hj', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@hj.hometracmortgage.com', 'reply@hj.hometracmortgage.com', 'hj.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmhj', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM hh', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@hh.hometracmortgage.com', 'reply@hh.hometracmortgage.com', 'hh.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmhh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM ju', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@ju.hometracmortgage.com', 'reply@ju.hometracmortgage.com', 'ju.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmju', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM dv', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@dv.hometracmortgage.com', 'reply@dv.hometracmortgage.com', 'dv.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmdv', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM pq', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@pq.hometracmortgage.com', 'reply@pq.hometracmortgage.com', 'pq.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmpq', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM nq', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@nq.hometracmortgage.com', 'reply@nq.hometracmortgage.com', 'nq.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmnq', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM ld', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@ld.hometracmortgage.com', 'reply@ld.hometracmortgage.com', 'ld.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmld', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM bw', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@bw.hometracmortgage.com', 'reply@bw.hometracmortgage.com', 'bw.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmbw', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HTM ik', 'pmta', 'Henry @ HomeTrac Mortgage', 'hello@ik.hometracmortgage.com', 'reply@ik.hometracmortgage.com', 'ik.hometracmortgage.com', '40.160.129.116', 587, 'trk.em.hometracmortgage.com', 1500, 12000, 'htmik', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX HW ed', 'pmta', 'Hank @ Home Warranty Services', 'hello@ed.homewarrantyservices.org', 'reply@ed.homewarrantyservices.org', 'ed.homewarrantyservices.org', '15.204.107.107', 587, 't.em.homewarrantyservices.org', 1500, 12000, 'hwed', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX LP if', 'pmta', 'Linda @ Learn Personal Loans', 'hello@if.learnpersonalloans.com', 'reply@if.learnpersonalloans.com', 'if.learnpersonalloans.com', '15.204.107.107', 587, 't.em.learnpersonalloans.com', 1500, 12000, 'lpif', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX LP ug', 'pmta', 'Linda @ Learn Personal Loans', 'hello@ug.learnpersonalloans.com', 'reply@ug.learnpersonalloans.com', 'ug.learnpersonalloans.com', '15.204.107.107', 587, 't.em.learnpersonalloans.com', 1500, 12000, 'lpug', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH tu', 'pmta', 'Arnold @ My Own Health', 'hello@tu.myownhealth.net', 'reply@tu.myownhealth.net', 'tu.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhtu', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH aw', 'pmta', 'Arnold @ My Own Health', 'hello@aw.myownhealth.net', 'reply@aw.myownhealth.net', 'aw.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhaw', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH uv', 'pmta', 'Arnold @ My Own Health', 'hello@uv.myownhealth.net', 'reply@uv.myownhealth.net', 'uv.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhuv', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH nl', 'pmta', 'Arnold @ My Own Health', 'hello@nl.myownhealth.net', 'reply@nl.myownhealth.net', 'nl.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhnl', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH kx', 'pmta', 'Arnold @ My Own Health', 'hello@kx.myownhealth.net', 'reply@kx.myownhealth.net', 'kx.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhkx', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH lr', 'pmta', 'Arnold @ My Own Health', 'hello@lr.myownhealth.net', 'reply@lr.myownhealth.net', 'lr.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhlr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH nk', 'pmta', 'Arnold @ My Own Health', 'hello@nk.myownhealth.net', 'reply@nk.myownhealth.net', 'nk.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhnk', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH fe', 'pmta', 'Arnold @ My Own Health', 'hello@fe.myownhealth.net', 'reply@fe.myownhealth.net', 'fe.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhfe', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH ro', 'pmta', 'Arnold @ My Own Health', 'hello@ro.myownhealth.net', 'reply@ro.myownhealth.net', 'ro.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhro', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH tc', 'pmta', 'Arnold @ My Own Health', 'hello@tc.myownhealth.net', 'reply@tc.myownhealth.net', 'tc.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhtc', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH ba', 'pmta', 'Arnold @ My Own Health', 'hello@ba.myownhealth.net', 'reply@ba.myownhealth.net', 'ba.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhba', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH br', 'pmta', 'Arnold @ My Own Health', 'hello@br.myownhealth.net', 'reply@br.myownhealth.net', 'br.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhbr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH pd', 'pmta', 'Arnold @ My Own Health', 'hello@pd.myownhealth.net', 'reply@pd.myownhealth.net', 'pd.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhpd', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH ex', 'pmta', 'Arnold @ My Own Health', 'hello@ex.myownhealth.net', 'reply@ex.myownhealth.net', 'ex.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhex', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH ol', 'pmta', 'Arnold @ My Own Health', 'hello@ol.myownhealth.net', 'reply@ol.myownhealth.net', 'ol.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhol', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH ko', 'pmta', 'Arnold @ My Own Health', 'hello@ko.myownhealth.net', 'reply@ko.myownhealth.net', 'ko.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhko', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH pc', 'pmta', 'Arnold @ My Own Health', 'hello@pc.myownhealth.net', 'reply@pc.myownhealth.net', 'pc.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhpc', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH zu', 'pmta', 'Arnold @ My Own Health', 'hello@zu.myownhealth.net', 'reply@zu.myownhealth.net', 'zu.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhzu', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH au', 'pmta', 'Arnold @ My Own Health', 'hello@au.myownhealth.net', 'reply@au.myownhealth.net', 'au.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhau', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH qt', 'pmta', 'Arnold @ My Own Health', 'hello@qt.myownhealth.net', 'reply@qt.myownhealth.net', 'qt.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhqt', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH wg', 'pmta', 'Arnold @ My Own Health', 'hello@wg.myownhealth.net', 'reply@wg.myownhealth.net', 'wg.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhwg', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH tr', 'pmta', 'Arnold @ My Own Health', 'hello@tr.myownhealth.net', 'reply@tr.myownhealth.net', 'tr.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhtr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH fw', 'pmta', 'Arnold @ My Own Health', 'hello@fw.myownhealth.net', 'reply@fw.myownhealth.net', 'fw.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhfw', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH ix', 'pmta', 'Arnold @ My Own Health', 'hello@ix.myownhealth.net', 'reply@ix.myownhealth.net', 'ix.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhix', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MH lg', 'pmta', 'Arnold @ My Own Health', 'hello@lg.myownhealth.net', 'reply@lg.myownhealth.net', 'lg.myownhealth.net', '15.204.107.107', 587, 'trk.em.myownhealth.net', 1500, 12000, 'mhlg', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP wj', 'pmta', 'My Personal Financial', 'hello@wj.mypersonalfinancial.com', 'reply@wj.mypersonalfinancial.com', 'wj.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfwj', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP jl', 'pmta', 'My Personal Financial', 'hello@jl.mypersonalfinancial.com', 'reply@jl.mypersonalfinancial.com', 'jl.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfjl', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP ee', 'pmta', 'My Personal Financial', 'hello@ee.mypersonalfinancial.com', 'reply@ee.mypersonalfinancial.com', 'ee.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfee', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP ws', 'pmta', 'My Personal Financial', 'hello@ws.mypersonalfinancial.com', 'reply@ws.mypersonalfinancial.com', 'ws.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfws', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP kq', 'pmta', 'My Personal Financial', 'hello@kq.mypersonalfinancial.com', 'reply@kq.mypersonalfinancial.com', 'kq.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfkq', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP xr', 'pmta', 'My Personal Financial', 'hello@xr.mypersonalfinancial.com', 'reply@xr.mypersonalfinancial.com', 'xr.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfxr', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP wo', 'pmta', 'My Personal Financial', 'hello@wo.mypersonalfinancial.com', 'reply@wo.mypersonalfinancial.com', 'wo.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfwo', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP ep', 'pmta', 'My Personal Financial', 'hello@ep.mypersonalfinancial.com', 'reply@ep.mypersonalfinancial.com', 'ep.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfep', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP ou', 'pmta', 'My Personal Financial', 'hello@ou.mypersonalfinancial.com', 'reply@ou.mypersonalfinancial.com', 'ou.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfou', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP yn', 'pmta', 'My Personal Financial', 'hello@yn.mypersonalfinancial.com', 'reply@yn.mypersonalfinancial.com', 'yn.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfyn', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MP ec', 'pmta', 'My Personal Financial', 'hello@ec.mypersonalfinancial.com', 'reply@ec.mypersonalfinancial.com', 'ec.mypersonalfinancial.com', '40.160.129.116', 587, 'trk.em.mypersonalfinancial.com', 1500, 12000, 'mpfec', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MR vi', 'pmta', 'Bob @ My Repair DIY', 'hello@vi.myrepairdiy.com', 'reply@vi.myrepairdiy.com', 'vi.myrepairdiy.com', '15.204.101.125', 587, 't.em.myrepairdiy.com', 1500, 12000, 'mrvi', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX MR dg', 'pmta', 'Bob @ My Repair DIY', 'hello@dg.myrepairdiy.com', 'reply@dg.myrepairdiy.com', 'dg.myrepairdiy.com', '15.204.101.125', 587, 't.em.myrepairdiy.com', 1500, 12000, 'mrdg', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD py', 'pmta', 'PayMyDebit', 'hello@py.paymydebit.com', 'reply@py.paymydebit.com', 'py.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdpy', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD zv', 'pmta', 'PayMyDebit', 'hello@zv.paymydebit.com', 'reply@zv.paymydebit.com', 'zv.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdzv', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD lh', 'pmta', 'PayMyDebit', 'hello@lh.paymydebit.com', 'reply@lh.paymydebit.com', 'lh.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdlh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD oh', 'pmta', 'PayMyDebit', 'hello@oh.paymydebit.com', 'reply@oh.paymydebit.com', 'oh.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdoh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD hm', 'pmta', 'PayMyDebit', 'hello@hm.paymydebit.com', 'reply@hm.paymydebit.com', 'hm.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdhm', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD vj', 'pmta', 'PayMyDebit', 'hello@vj.paymydebit.com', 'reply@vj.paymydebit.com', 'vj.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdvj', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD ab', 'pmta', 'PayMyDebit', 'hello@ab.paymydebit.com', 'reply@ab.paymydebit.com', 'ab.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdab', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD xn', 'pmta', 'PayMyDebit', 'hello@xn.paymydebit.com', 'reply@xn.paymydebit.com', 'xn.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdxn', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD sh', 'pmta', 'PayMyDebit', 'hello@sh.paymydebit.com', 'reply@sh.paymydebit.com', 'sh.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdsh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD of', 'pmta', 'PayMyDebit', 'hello@of.paymydebit.com', 'reply@of.paymydebit.com', 'of.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdof', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX PD cv', 'pmta', 'PayMyDebit', 'hello@cv.paymydebit.com', 'reply@cv.paymydebit.com', 'cv.paymydebit.com', '40.160.129.116', 587, 'trk.em.paymydebit.com', 1500, 12000, 'pdcv', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF be', 'pmta', 'Quiz Master', 'hello@be.quizfiesta.com', 'reply@be.quizfiesta.com', 'be.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfbe', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF cs', 'pmta', 'Quiz Master', 'hello@cs.quizfiesta.com', 'reply@cs.quizfiesta.com', 'cs.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfcs', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF af', 'pmta', 'Quiz Master', 'hello@af.quizfiesta.com', 'reply@af.quizfiesta.com', 'af.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfaf', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF ua', 'pmta', 'Quiz Master', 'hello@ua.quizfiesta.com', 'reply@ua.quizfiesta.com', 'ua.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfua', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF ta', 'pmta', 'Quiz Master', 'hello@ta.quizfiesta.com', 'reply@ta.quizfiesta.com', 'ta.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfta', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF qj', 'pmta', 'Quiz Master', 'hello@qj.quizfiesta.com', 'reply@qj.quizfiesta.com', 'qj.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfqj', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF bs', 'pmta', 'Quiz Master', 'hello@bs.quizfiesta.com', 'reply@bs.quizfiesta.com', 'bs.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfbs', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF jw', 'pmta', 'Quiz Master', 'hello@jw.quizfiesta.com', 'reply@jw.quizfiesta.com', 'jw.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfjw', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF dl', 'pmta', 'Quiz Master', 'hello@dl.quizfiesta.com', 'reply@dl.quizfiesta.com', 'dl.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfdl', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF dm', 'pmta', 'Quiz Master', 'hello@dm.quizfiesta.com', 'reply@dm.quizfiesta.com', 'dm.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfdm', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF dt', 'pmta', 'Quiz Master', 'hello@dt.quizfiesta.com', 'reply@dt.quizfiesta.com', 'dt.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfdt', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF rv', 'pmta', 'Quiz Master', 'hello@rv.quizfiesta.com', 'reply@rv.quizfiesta.com', 'rv.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfrv', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF yp', 'pmta', 'Quiz Master', 'hello@yp.quizfiesta.com', 'reply@yp.quizfiesta.com', 'yp.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfyp', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF ya', 'pmta', 'Quiz Master', 'hello@ya.quizfiesta.com', 'reply@ya.quizfiesta.com', 'ya.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfya', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF ad', 'pmta', 'Quiz Master', 'hello@ad.quizfiesta.com', 'reply@ad.quizfiesta.com', 'ad.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfad', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF wt', 'pmta', 'Quiz Master', 'hello@wt.quizfiesta.com', 'reply@wt.quizfiesta.com', 'wt.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfwt', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF rm', 'pmta', 'Quiz Master', 'hello@rm.quizfiesta.com', 'reply@rm.quizfiesta.com', 'rm.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfrm', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF av', 'pmta', 'Quiz Master', 'hello@av.quizfiesta.com', 'reply@av.quizfiesta.com', 'av.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfav', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF qg', 'pmta', 'Quiz Master', 'hello@qg.quizfiesta.com', 'reply@qg.quizfiesta.com', 'qg.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfqg', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF lo', 'pmta', 'Quiz Master', 'hello@lo.quizfiesta.com', 'reply@lo.quizfiesta.com', 'lo.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qflo', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF mb', 'pmta', 'Quiz Master', 'hello@mb.quizfiesta.com', 'reply@mb.quizfiesta.com', 'mb.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfmb', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF zt', 'pmta', 'Quiz Master', 'hello@zt.quizfiesta.com', 'reply@zt.quizfiesta.com', 'zt.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfzt', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF si', 'pmta', 'Quiz Master', 'hello@si.quizfiesta.com', 'reply@si.quizfiesta.com', 'si.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfsi', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF ob', 'pmta', 'Quiz Master', 'hello@ob.quizfiesta.com', 'reply@ob.quizfiesta.com', 'ob.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfob', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX QF gd', 'pmta', 'Quiz Master', 'hello@gd.quizfiesta.com', 'reply@gd.quizfiesta.com', 'gd.quizfiesta.com', '15.204.101.125', 587, 't.em.quizfiesta.com', 1500, 12000, 'qfgd', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX RB hp', 'pmta', 'Sam @ Rates Bazar', 'hello@hp.ratesbazar.com', 'reply@hp.ratesbazar.com', 'hp.ratesbazar.com', '15.204.107.107', 587, 't.em.ratesbazar.com', 1500, 12000, 'rbhp', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX RB az', 'pmta', 'Sam @ Rates Bazar', 'hello@az.ratesbazar.com', 'reply@az.ratesbazar.com', 'az.ratesbazar.com', '15.204.107.107', 587, 't.em.ratesbazar.com', 1500, 12000, 'rbaz', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX RR uc', 'pmta', 'Frank @ Refinance Rates USA', 'hello@uc.refinanceratesusa.com', 'reply@uc.refinanceratesusa.com', 'uc.refinanceratesusa.com', '15.204.107.107', 587, 't.em.refinanceratesusa.com', 1500, 12000, 'rruc', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX RR go', 'pmta', 'Frank @ Refinance Rates USA', 'hello@go.refinanceratesusa.com', 'reply@go.refinanceratesusa.com', 'go.refinanceratesusa.com', '15.204.107.107', 587, 't.em.refinanceratesusa.com', 1500, 12000, 'rrgo', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR gz', 'pmta', 'The Retirement Blog', 'hello@gz.theretirementblog.com', 'reply@gz.theretirementblog.com', 'gz.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trgz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR oi', 'pmta', 'The Retirement Blog', 'hello@oi.theretirementblog.com', 'reply@oi.theretirementblog.com', 'oi.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'troi', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR vn', 'pmta', 'The Retirement Blog', 'hello@vn.theretirementblog.com', 'reply@vn.theretirementblog.com', 'vn.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trvn', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR ks', 'pmta', 'The Retirement Blog', 'hello@ks.theretirementblog.com', 'reply@ks.theretirementblog.com', 'ks.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trks', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR kh', 'pmta', 'The Retirement Blog', 'hello@kh.theretirementblog.com', 'reply@kh.theretirementblog.com', 'kh.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trkh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR lz', 'pmta', 'The Retirement Blog', 'hello@lz.theretirementblog.com', 'reply@lz.theretirementblog.com', 'lz.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trlz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR hc', 'pmta', 'The Retirement Blog', 'hello@hc.theretirementblog.com', 'reply@hc.theretirementblog.com', 'hc.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trhc', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR ow', 'pmta', 'The Retirement Blog', 'hello@ow.theretirementblog.com', 'reply@ow.theretirementblog.com', 'ow.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trow', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR yb', 'pmta', 'The Retirement Blog', 'hello@yb.theretirementblog.com', 'reply@yb.theretirementblog.com', 'yb.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'tryb', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR dr', 'pmta', 'The Retirement Blog', 'hello@dr.theretirementblog.com', 'reply@dr.theretirementblog.com', 'dr.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trdr', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TR dn', 'pmta', 'The Retirement Blog', 'hello@dn.theretirementblog.com', 'reply@dn.theretirementblog.com', 'dn.theretirementblog.com', '40.160.129.116', 587, 'trk.em.theretirementblog.com', 1500, 12000, 'trdn', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TT qb', 'pmta', 'Olivia @ Thing of the Day', 'hello@qb.thingoftheday.org', 'reply@qb.thingoftheday.org', 'qb.thingoftheday.org', '15.204.107.107', 587, 't.em.thingoftheday.org', 1500, 12000, 'ttqb', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX TT sr', 'pmta', 'Olivia @ Thing of the Day', 'hello@sr.thingoftheday.org', 'reply@sr.thingoftheday.org', 'sr.thingoftheday.org', '15.204.107.107', 587, 't.em.thingoftheday.org', 1500, 12000, 'ttsr', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF xv', 'pmta', 'Walter @ US Finance', 'hello@xv.us-finance.com', 'reply@xv.us-finance.com', 'xv.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfxv', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF ge', 'pmta', 'Walter @ US Finance', 'hello@ge.us-finance.com', 'reply@ge.us-finance.com', 'ge.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfge', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF tx', 'pmta', 'Walter @ US Finance', 'hello@tx.us-finance.com', 'reply@tx.us-finance.com', 'tx.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usftx', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF zh', 'pmta', 'Walter @ US Finance', 'hello@zh.us-finance.com', 'reply@zh.us-finance.com', 'zh.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfzh', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF is', 'pmta', 'Walter @ US Finance', 'hello@is.us-finance.com', 'reply@is.us-finance.com', 'is.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfis', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF en', 'pmta', 'Walter @ US Finance', 'hello@en.us-finance.com', 'reply@en.us-finance.com', 'en.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfen', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF vg', 'pmta', 'Walter @ US Finance', 'hello@vg.us-finance.com', 'reply@vg.us-finance.com', 'vg.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfvg', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF rx', 'pmta', 'Walter @ US Finance', 'hello@rx.us-finance.com', 'reply@rx.us-finance.com', 'rx.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfrx', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF fq', 'pmta', 'Walter @ US Finance', 'hello@fq.us-finance.com', 'reply@fq.us-finance.com', 'fq.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usffq', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF cy', 'pmta', 'Walter @ US Finance', 'hello@cy.us-finance.com', 'reply@cy.us-finance.com', 'cy.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfcy', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX USF hz', 'pmta', 'Walter @ US Finance', 'hello@hz.us-finance.com', 'reply@hz.us-finance.com', 'hz.us-finance.com', '40.160.129.116', 587, 'trk.em.us-finance.com', 1500, 12000, 'usfhz', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX WF ay', 'pmta', 'Greg @ Warranty For You', 'hello@ay.warrantyforyou.com', 'reply@ay.warrantyforyou.com', 'ay.warrantyforyou.com', '15.204.107.107', 587, 't.em.warrantyforyou.com', 1500, 12000, 'wfay', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX WF ef', 'pmta', 'Greg @ Warranty For You', 'hello@ef.warrantyforyou.com', 'reply@ef.warrantyforyou.com', 'ef.warrantyforyou.com', '15.204.107.107', 587, 't.em.warrantyforyou.com', 1500, 12000, 'wfef', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB ud', 'pmta', 'Claire @ Your Financial Blog', 'hello@ud.yourfinancialblog.com', 'reply@ud.yourfinancialblog.com', 'ud.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbud', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB nm', 'pmta', 'Claire @ Your Financial Blog', 'hello@nm.yourfinancialblog.com', 'reply@nm.yourfinancialblog.com', 'nm.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbnm', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB uw', 'pmta', 'Claire @ Your Financial Blog', 'hello@uw.yourfinancialblog.com', 'reply@uw.yourfinancialblog.com', 'uw.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbuw', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB vs', 'pmta', 'Claire @ Your Financial Blog', 'hello@vs.yourfinancialblog.com', 'reply@vs.yourfinancialblog.com', 'vs.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbvs', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB jn', 'pmta', 'Claire @ Your Financial Blog', 'hello@jn.yourfinancialblog.com', 'reply@jn.yourfinancialblog.com', 'jn.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbjn', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB eb', 'pmta', 'Claire @ Your Financial Blog', 'hello@eb.yourfinancialblog.com', 'reply@eb.yourfinancialblog.com', 'eb.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbeb', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB bx', 'pmta', 'Claire @ Your Financial Blog', 'hello@bx.yourfinancialblog.com', 'reply@bx.yourfinancialblog.com', 'bx.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbbx', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB zw', 'pmta', 'Claire @ Your Financial Blog', 'hello@zw.yourfinancialblog.com', 'reply@zw.yourfinancialblog.com', 'zw.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbzw', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB gb', 'pmta', 'Claire @ Your Financial Blog', 'hello@gb.yourfinancialblog.com', 'reply@gb.yourfinancialblog.com', 'gb.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbgb', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB ej', 'pmta', 'Claire @ Your Financial Blog', 'hello@ej.yourfinancialblog.com', 'reply@ej.yourfinancialblog.com', 'ej.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbej', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YFB or', 'pmta', 'Claire @ Your Financial Blog', 'hello@or.yourfinancialblog.com', 'reply@or.yourfinancialblog.com', 'or.yourfinancialblog.com', '40.160.129.116', 587, 'trk.em.yourfinancialblog.com', 1500, 12000, 'yfbor', 'kumo', false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YI pl', 'pmta', 'Carl @ Your Insurance Hub', 'hello@pl.yourinsurancehub.com', 'reply@pl.yourinsurancehub.com', 'pl.yourinsurancehub.com', '15.204.107.107', 587, 't.em.yourinsurancehub.com', 1500, 12000, 'yipl', NULL, false, 'draft', false),
    ('00000000-0000-0000-0000-000000000001', 'NX YI ut', 'pmta', 'Carl @ Your Insurance Hub', 'hello@ut.yourinsurancehub.com', 'reply@ut.yourinsurancehub.com', 'ut.yourinsurancehub.com', '15.204.107.107', 587, 't.em.yourinsurancehub.com', 1500, 12000, 'yiut', NULL, false, 'draft', false)
) AS v(org, name, vendor, from_name, from_email, reply_email, sending_domain,
       smtp_host, smtp_port, tracking_domain, hourly_limit, daily_limit,
       pool_prefix, routing_mode, via_ses, status, is_default)
WHERE NOT EXISTS (
    SELECT 1 FROM mailing_sending_profiles p
    WHERE p.sending_domain = v.sending_domain AND p.organization_id = v.org::uuid);
`},

		// nx wave pools + address repoint. Order matters: the pools are created
		// first, and the repoint UPDATE joins them by name. The repoint selects by
		// an EXPLICIT (ip, pool_name) list captured from the plan, never by the
		// value under change. None of the 425 addresses is one of the 60 the
		// aug26_yahoo_set_ip_reassert migration rewrites on every boot (asserted in
		// agents/jobs/nx_pool_seed.py, which refuses to emit on a collision).
		{"nx_wave_ip_pools_20260918", `
INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at)
SELECT gen_random_uuid(), v.org::uuid, v.name, 'nx wave ' || v.dom, 'general', 'active', NOW(), NOW()
FROM (VALUES

    ('00000000-0000-0000-0000-000000000001', 'aadpg-general-pool', 'pg.aadwd.com'),
    ('00000000-0000-0000-0000-000000000001', 'aadls-general-pool', 'ls.aadwd.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccrp-general-pool', 'rp.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccgk-general-pool', 'gk.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccru-general-pool', 'ru.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccpz-general-pool', 'pz.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccrk-general-pool', 'rk.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccct-general-pool', 'ct.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccxa-general-pool', 'xa.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccax-general-pool', 'ax.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccgp-general-pool', 'gp.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccrs-general-pool', 'rs.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bccon-general-pool', 'on.bestcreditcare.com'),
    ('00000000-0000-0000-0000-000000000001', 'bwus-general-pool', 'us.businessweeklypro.com'),
    ('00000000-0000-0000-0000-000000000001', 'bwyr-general-pool', 'yr.businessweeklypro.com'),
    ('00000000-0000-0000-0000-000000000001', 'cioj-general-pool', 'oj.casainsure.com'),
    ('00000000-0000-0000-0000-000000000001', 'cigu-general-pool', 'gu.casainsure.com'),
    ('00000000-0000-0000-0000-000000000001', 'cpur-general-pool', 'ur.consumerpro.net'),
    ('00000000-0000-0000-0000-000000000001', 'cppp-general-pool', 'pp.consumerpro.net'),
    ('00000000-0000-0000-0000-000000000001', 'dbpf-general-pool', 'pf.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbgr-general-pool', 'gr.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbil-general-pool', 'il.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbal-general-pool', 'al.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbae-general-pool', 'ae.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbam-general-pool', 'am.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbqi-general-pool', 'qi.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbiy-general-pool', 'iy.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbaa-general-pool', 'aa.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbjt-general-pool', 'jt.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbdc-general-pool', 'dc.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbwn-general-pool', 'wn.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbnn-general-pool', 'nn.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbdx-general-pool', 'dx.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbmh-general-pool', 'mh.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbkm-general-pool', 'km.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbhk-general-pool', 'hk.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbez-general-pool', 'ez.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbjy-general-pool', 'jy.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbsx-general-pool', 'sx.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbcm-general-pool', 'cm.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbsq-general-pool', 'sq.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbfp-general-pool', 'fp.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbwm-general-pool', 'wm.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'dbgs-general-pool', 'gs.discountblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'fcot-general-pool', 'ot.financialcalculate.com'),
    ('00000000-0000-0000-0000-000000000001', 'fcrc-general-pool', 'rc.financialcalculate.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthuz-general-pool', 'uz.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthho-general-pool', 'ho.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthag-general-pool', 'ag.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthnw-general-pool', 'nw.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthnd-general-pool', 'nd.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthto-general-pool', 'to.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthpx-general-pool', 'px.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthmz-general-pool', 'mz.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthgm-general-pool', 'gm.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthma-general-pool', 'ma.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'fthvp-general-pool', 'vp.firsttimebuyerhomeloan.com'),
    ('00000000-0000-0000-0000-000000000001', 'hfcbl-general-pool', 'bl.hfcl.net'),
    ('00000000-0000-0000-0000-000000000001', 'hfcox-general-pool', 'ox.hfcl.net'),
    ('00000000-0000-0000-0000-000000000001', 'hljzk-general-pool', 'zk.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljfr-general-pool', 'fr.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljyh-general-pool', 'yh.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljhi-general-pool', 'hi.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljww-general-pool', 'ww.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljdk-general-pool', 'dk.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljfz-general-pool', 'fz.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljvv-general-pool', 'vv.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljzz-general-pool', 'zz.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljfk-general-pool', 'fk.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'hljqk-general-pool', 'qk.homeloansbyjaime.com'),
    ('00000000-0000-0000-0000-000000000001', 'htjk-general-pool', 'jk.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htps-general-pool', 'ps.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htux-general-pool', 'ux.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htck-general-pool', 'ck.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htqn-general-pool', 'qn.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htfi-general-pool', 'fi.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htbb-general-pool', 'bb.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htat-general-pool', 'at.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htna-general-pool', 'na.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htwe-general-pool', 'we.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'hthw-general-pool', 'hw.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htub-general-pool', 'ub.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htye-general-pool', 'ye.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmu-general-pool', 'mu.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htij-general-pool', 'ij.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htib-general-pool', 'ib.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htyu-general-pool', 'yu.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htwc-general-pool', 'wc.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htjj-general-pool', 'jj.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htly-general-pool', 'ly.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htvr-general-pool', 'vr.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htph-general-pool', 'ph.historythinking.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmnz-general-pool', 'nz.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmwb-general-pool', 'wb.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmhj-general-pool', 'hj.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmhh-general-pool', 'hh.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmju-general-pool', 'ju.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmdv-general-pool', 'dv.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmpq-general-pool', 'pq.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmnq-general-pool', 'nq.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmld-general-pool', 'ld.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmbw-general-pool', 'bw.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'htmik-general-pool', 'ik.hometracmortgage.com'),
    ('00000000-0000-0000-0000-000000000001', 'hwed-general-pool', 'ed.homewarrantyservices.org'),
    ('00000000-0000-0000-0000-000000000001', 'lpif-general-pool', 'if.learnpersonalloans.com'),
    ('00000000-0000-0000-0000-000000000001', 'lpug-general-pool', 'ug.learnpersonalloans.com'),
    ('00000000-0000-0000-0000-000000000001', 'mhtu-general-pool', 'tu.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhaw-general-pool', 'aw.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhuv-general-pool', 'uv.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhnl-general-pool', 'nl.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhkx-general-pool', 'kx.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhlr-general-pool', 'lr.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhnk-general-pool', 'nk.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhfe-general-pool', 'fe.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhro-general-pool', 'ro.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhtc-general-pool', 'tc.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhba-general-pool', 'ba.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhbr-general-pool', 'br.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhpd-general-pool', 'pd.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhex-general-pool', 'ex.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhol-general-pool', 'ol.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhko-general-pool', 'ko.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhpc-general-pool', 'pc.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhzu-general-pool', 'zu.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhau-general-pool', 'au.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhqt-general-pool', 'qt.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhwg-general-pool', 'wg.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhtr-general-pool', 'tr.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhfw-general-pool', 'fw.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhix-general-pool', 'ix.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mhlg-general-pool', 'lg.myownhealth.net'),
    ('00000000-0000-0000-0000-000000000001', 'mpfwj-general-pool', 'wj.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfjl-general-pool', 'jl.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfee-general-pool', 'ee.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfws-general-pool', 'ws.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfkq-general-pool', 'kq.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfxr-general-pool', 'xr.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfwo-general-pool', 'wo.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfep-general-pool', 'ep.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfou-general-pool', 'ou.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfyn-general-pool', 'yn.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mpfec-general-pool', 'ec.mypersonalfinancial.com'),
    ('00000000-0000-0000-0000-000000000001', 'mrvi-general-pool', 'vi.myrepairdiy.com'),
    ('00000000-0000-0000-0000-000000000001', 'mrdg-general-pool', 'dg.myrepairdiy.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdpy-general-pool', 'py.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdzv-general-pool', 'zv.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdlh-general-pool', 'lh.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdoh-general-pool', 'oh.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdhm-general-pool', 'hm.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdvj-general-pool', 'vj.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdab-general-pool', 'ab.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdxn-general-pool', 'xn.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdsh-general-pool', 'sh.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdof-general-pool', 'of.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'pdcv-general-pool', 'cv.paymydebit.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfbe-general-pool', 'be.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfcs-general-pool', 'cs.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfaf-general-pool', 'af.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfua-general-pool', 'ua.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfta-general-pool', 'ta.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfqj-general-pool', 'qj.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfbs-general-pool', 'bs.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfjw-general-pool', 'jw.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfdl-general-pool', 'dl.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfdm-general-pool', 'dm.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfdt-general-pool', 'dt.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfrv-general-pool', 'rv.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfyp-general-pool', 'yp.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfya-general-pool', 'ya.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfad-general-pool', 'ad.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfwt-general-pool', 'wt.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfrm-general-pool', 'rm.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfav-general-pool', 'av.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfqg-general-pool', 'qg.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qflo-general-pool', 'lo.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfmb-general-pool', 'mb.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfzt-general-pool', 'zt.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfsi-general-pool', 'si.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfob-general-pool', 'ob.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'qfgd-general-pool', 'gd.quizfiesta.com'),
    ('00000000-0000-0000-0000-000000000001', 'rbhp-general-pool', 'hp.ratesbazar.com'),
    ('00000000-0000-0000-0000-000000000001', 'rbaz-general-pool', 'az.ratesbazar.com'),
    ('00000000-0000-0000-0000-000000000001', 'rruc-general-pool', 'uc.refinanceratesusa.com'),
    ('00000000-0000-0000-0000-000000000001', 'rrgo-general-pool', 'go.refinanceratesusa.com'),
    ('00000000-0000-0000-0000-000000000001', 'trgz-general-pool', 'gz.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'troi-general-pool', 'oi.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trvn-general-pool', 'vn.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trks-general-pool', 'ks.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trkh-general-pool', 'kh.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trlz-general-pool', 'lz.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trhc-general-pool', 'hc.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trow-general-pool', 'ow.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'tryb-general-pool', 'yb.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trdr-general-pool', 'dr.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'trdn-general-pool', 'dn.theretirementblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'ttqb-general-pool', 'qb.thingoftheday.org'),
    ('00000000-0000-0000-0000-000000000001', 'ttsr-general-pool', 'sr.thingoftheday.org'),
    ('00000000-0000-0000-0000-000000000001', 'usfxv-general-pool', 'xv.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfge-general-pool', 'ge.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usftx-general-pool', 'tx.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfzh-general-pool', 'zh.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfis-general-pool', 'is.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfen-general-pool', 'en.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfvg-general-pool', 'vg.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfrx-general-pool', 'rx.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usffq-general-pool', 'fq.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfcy-general-pool', 'cy.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'usfhz-general-pool', 'hz.us-finance.com'),
    ('00000000-0000-0000-0000-000000000001', 'wfay-general-pool', 'ay.warrantyforyou.com'),
    ('00000000-0000-0000-0000-000000000001', 'wfef-general-pool', 'ef.warrantyforyou.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbud-general-pool', 'ud.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbnm-general-pool', 'nm.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbuw-general-pool', 'uw.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbvs-general-pool', 'vs.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbjn-general-pool', 'jn.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbeb-general-pool', 'eb.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbbx-general-pool', 'bx.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbzw-general-pool', 'zw.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbgb-general-pool', 'gb.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbej-general-pool', 'ej.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yfbor-general-pool', 'or.yourfinancialblog.com'),
    ('00000000-0000-0000-0000-000000000001', 'yipl-general-pool', 'pl.yourinsurancehub.com'),
    ('00000000-0000-0000-0000-000000000001', 'yiut-general-pool', 'ut.yourinsurancehub.com')
) AS v(org, name, dom)
WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools p
                  WHERE p.name = v.name AND p.organization_id = v.org::uuid);
`},
		{"nx_wave_ip_repoint_20260918", nxWaveIPRepointSQL},
		// The guard that makes the final pass a no-op instead of a repair: see nxPoolKeepTriggerSQL.
		{"nx_pool_keep_fn_20261111", nxPoolKeepFnSQL},
		{"nx_pool_keep_trigger_20261111", nxPoolKeepTriggerSQL},

		// === Kumo property governor (partner-drip per-property volume governor) ===
		// The 9 Kumo properties subscribe to the 3 Sam's offer-backed verticals and
		// take a GOVERNED slice of each vertical's existing audience: 500 records per
		// ISP per vertical per day, gmail held (cap 0), paced over a 6h window via the
		// orchestrator's per-wave cap. Operator-settable WITHOUT a deploy (the
		// orchestrator reloads this table every tick): change per_isp_daily_cap,
		// window_hours, gmail_held, per_isp_overrides (JSONB isp->cap), or
		// subscribed_verticals (TEXT[]) per brand and it takes effect next tick.
		// App-user-owned table; idempotent INSERT...WHERE NOT EXISTS never clobbers
		// operator edits on re-run.
		{"create_partner_property_governor", `CREATE TABLE IF NOT EXISTS partner_property_governor (
			brand_code           TEXT PRIMARY KEY,
			per_isp_daily_cap    INTEGER NOT NULL DEFAULT 500,
			window_hours         INTEGER NOT NULL DEFAULT 6,
			gmail_held           BOOLEAN NOT NULL DEFAULT TRUE,
			per_isp_overrides    JSONB NOT NULL DEFAULT '{}'::jsonb,
			subscribed_verticals TEXT[] NOT NULL DEFAULT ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[],
			active               BOOLEAN NOT NULL DEFAULT TRUE,
			updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"seed_governor_mpf", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'mpf', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'mpf')`},
		{"seed_governor_pmd", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'pmd', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'pmd')`},
		{"seed_governor_trb", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'trb', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'trb')`},
		{"seed_governor_bcc", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'bcc', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'bcc')`},
		{"seed_governor_usf", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'usf', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'usf')`},
		{"seed_governor_yfb", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'yfb', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'yfb')`},
		{"seed_governor_hlj", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'hlj', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'hlj')`},
		{"seed_governor_fth", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'fth', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'fth')`},
		{"seed_governor_htm", `INSERT INTO partner_property_governor (brand_code, per_isp_daily_cap, window_hours, gmail_held, subscribed_verticals, active) SELECT 'htm', 500, 6, TRUE, ARRAY['samsclub_internal','direct_offer','clickers_samsclub']::text[], TRUE WHERE NOT EXISTS (SELECT 1 FROM partner_property_governor WHERE brand_code = 'htm')`},
		// Governed-pass rotation pointers (Option B): one '<vertical>:governed'
		// partner_drip_state row per governed-subscribed vertical, so the governed
		// brand round-robin starts deterministically at index 0 and is fully
		// independent of the bare-vertical (welcome) and 'followup' pointers.
		// Idempotent: ON CONFLICT (vertical) DO NOTHING never clobbers a live
		// pointer. (refreshGovernedVerticalState/updateDripState also create/advance
		// these rows defensively, so the seed is belt-and-suspenders.)
		{"seed_governed_state_samsclub_internal", `INSERT INTO partner_drip_state (vertical, next_brand_index) VALUES ('samsclub_internal:governed', 0) ON CONFLICT (vertical) DO NOTHING`},
		{"seed_governed_state_direct_offer", `INSERT INTO partner_drip_state (vertical, next_brand_index) VALUES ('direct_offer:governed', 0) ON CONFLICT (vertical) DO NOTHING`},
		{"seed_governed_state_clickers_samsclub", `INSERT INTO partner_drip_state (vertical, next_brand_index) VALUES ('clickers_samsclub:governed', 0) ON CONFLICT (vertical) DO NOTHING`},
		// Durable signal for a DROPPED partner-drip ladder stamp (2026-08-20:
		// campaign ff01ad90… mailed 314 people, markMailed timed out, the ladder
		// never advanced and the ONLY evidence was one log line). A row here with
		// recovered_at IS NULL means mail went out whose touch was never recorded —
		// those records stay claimable and WILL be re-mailed. DDL lives next to its
		// writer in internal/worker/partner_drip_stamp_recovery.go.
		{"create_partner_drip_stamp_failures", worker.PartnerDripStampFailuresDDL},
		// Per-(sending-domain × ISP) introduction-budget ledger (operator
		// 2026-08-15): the drip welcome pass clamps each wave's per-ISP caps to
		// daily_budget minus today's first-touch introductions (Denver day).
		// No rows = unconstrained (behavior identical to pre-ledger); rows are
		// operator/ramp-job managed. hold=TRUE zeroes the cell outright.
		{"create_partner_drip_brand_budgets", `CREATE TABLE IF NOT EXISTS partner_drip_brand_budgets (
			brand TEXT NOT NULL,
			isp TEXT NOT NULL,
			daily_budget INTEGER NOT NULL DEFAULT 0,
			hold BOOLEAN NOT NULL DEFAULT FALSE,
			notes TEXT,
			updated_by TEXT,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (brand, isp)
		)`},

		// ── Property Ledger (Vector A, plan rev4 P2 — schema only) ──────────
		// State-semantics contract: internal/worker/property_ledger_doc.go
		// (I-1…I-11). All entries additive + idempotent; the ledger table is
		// EMPTY in prod so every ALTER/CHECK here is trivially within the 5s
		// budget. The heavy partner_clean_queue rollup index lives in
		// concurrentIndexSpecs (idx_pcq_intro_rollup), NOT here.
		{"pdbb_add_approved_by", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS approved_by TEXT NOT NULL DEFAULT ''`},
		{"pdbb_add_approved_at", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS approved_at TIMESTAMPTZ`},
		{"pdbb_add_min_budget", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS min_budget INTEGER`},
		{"pdbb_add_max_budget", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS max_budget INTEGER`},
		// Optimistic concurrency (I-10): integer, not timestamp — timestamp round-tripping
		// through JSON causes false 409s. Every write path sets lock_version = lock_version + 1.
		{"pdbb_add_lock_version", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS lock_version BIGINT NOT NULL DEFAULT 0`},
		// Next-day budget effectiveness (I-2): edits stage here; the counter worker
		// promotes at the Denver boundary (Step 14).
		{"pdbb_add_pending_budget", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS pending_budget INTEGER`},
		{"pdbb_add_pending_day", `ALTER TABLE partner_drip_brand_budgets ADD COLUMN IF NOT EXISTS pending_effective_day DATE`},
		{"pdbb_budget_nonneg", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='pdbb_budget_nonneg') THEN
				ALTER TABLE partner_drip_brand_budgets ADD CONSTRAINT pdbb_budget_nonneg CHECK (daily_budget >= 0);
			END IF;
		END $$`},
		{"pdbb_brand_canonical", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='pdbb_brand_canonical') THEN
				ALTER TABLE partner_drip_brand_budgets ADD CONSTRAINT pdbb_brand_canonical CHECK (brand = lower(btrim(brand)) AND brand <> '');
			END IF;
		END $$`},
		{"pdbb_isp_canonical", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='pdbb_isp_canonical') THEN
				ALTER TABLE partner_drip_brand_budgets ADD CONSTRAINT pdbb_isp_canonical CHECK (isp = lower(btrim(isp)) AND isp <> '');
			END IF;
		END $$`},
		{"pdbb_minmax", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='pdbb_minmax') THEN
				ALTER TABLE partner_drip_brand_budgets ADD CONSTRAINT pdbb_minmax CHECK (min_budget IS NULL OR max_budget IS NULL OR min_budget <= max_budget);
			END IF;
		END $$`},
		{"pdbb_pending_pair", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='pdbb_pending_pair') THEN
				ALTER TABLE partner_drip_brand_budgets ADD CONSTRAINT pdbb_pending_pair CHECK ((pending_budget IS NULL) = (pending_effective_day IS NULL));
			END IF;
		END $$`},
		{"pdbb_pending_nonneg", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='pdbb_pending_nonneg') THEN
				ALTER TABLE partner_drip_brand_budgets ADD CONSTRAINT pdbb_pending_nonneg CHECK (pending_budget IS NULL OR pending_budget >= 0);
			END IF;
		END $$`},
		// Day-keyed budget version history (I-2). Selection contract for day D:
		// WHERE brand=$1 AND isp=$2 AND effective_day <= $3
		// ORDER BY effective_day DESC, version DESC LIMIT 1.
		{"create_property_budget_versions", `CREATE TABLE IF NOT EXISTS property_budget_versions (
			brand TEXT NOT NULL,
			isp TEXT NOT NULL,
			version INTEGER NOT NULL,               -- monotonic per cell
			budget INTEGER NOT NULL CHECK (budget >= 0),
			sending_domain TEXT NOT NULL DEFAULT '',-- stamped at write; historical judgments never use the live map
			effective_day DATE NOT NULL,            -- Denver day this budget governs FROM (I-2)
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			approved_by TEXT NOT NULL,
			source TEXT NOT NULL CHECK (source IN ('seed','portal-edit','proposal-approve')),
			PRIMARY KEY (brand, isp, version)
		)`},
		{"idx_pbv_day", `CREATE INDEX IF NOT EXISTS idx_pbv_day ON property_budget_versions (brand, isp, effective_day DESC, version DESC)`},
		// Hold intervals + global-flag versions (I-3/I-4): half-open [from, to),
		// one open interval per key enforced by partial unique indexes.
		{"create_property_hold_intervals", `CREATE TABLE IF NOT EXISTS property_hold_intervals (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			brand TEXT NOT NULL,
			isp TEXT NOT NULL,
			held_from TIMESTAMPTZ NOT NULL,
			held_to TIMESTAMPTZ,                    -- NULL = still held; [from, to)
			reason TEXT NOT NULL,
			changed_by TEXT NOT NULL,
			CHECK (held_to IS NULL OR held_to > held_from)
		)`},
		{"uq_phi_one_open", `CREATE UNIQUE INDEX IF NOT EXISTS uq_phi_one_open ON property_hold_intervals (brand, isp) WHERE held_to IS NULL`},
		{"create_property_ledger_flags", `CREATE TABLE IF NOT EXISTS property_ledger_flags (
			flag TEXT PRIMARY KEY, value BOOLEAN NOT NULL DEFAULT FALSE, reason TEXT,
			updated_by TEXT NOT NULL DEFAULT '', updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			lock_version BIGINT NOT NULL DEFAULT 0
		)`},
		{"seed_flag_global_hold", `INSERT INTO property_ledger_flags(flag, value) VALUES ('global_hold', FALSE) ON CONFLICT (flag) DO NOTHING`},
		{"create_property_ledger_flag_versions", `CREATE TABLE IF NOT EXISTS property_ledger_flag_versions (
			flag TEXT NOT NULL,
			version INTEGER NOT NULL,
			value BOOLEAN NOT NULL,
			reason TEXT,
			changed_by TEXT NOT NULL,
			effective_from TIMESTAMPTZ NOT NULL,
			effective_to TIMESTAMPTZ,               -- NULL = current; [from, to)
			PRIMARY KEY (flag, version),
			CHECK (effective_to IS NULL OR effective_to > effective_from)
		)`},
		{"uq_plfv_one_open", `CREATE UNIQUE INDEX IF NOT EXISTS uq_plfv_one_open ON property_ledger_flag_versions (flag) WHERE effective_to IS NULL`},
		// Grader proposals: immutable, base-versioned (staleness key =
		// base_lock_version), expiring; at most ONE unresolved per cell.
		{"create_property_budget_proposals", `CREATE TABLE IF NOT EXISTS property_budget_proposals (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			brand TEXT NOT NULL,
			isp TEXT NOT NULL,
			proposed_budget INTEGER NOT NULL CHECK (proposed_budget >= 0),
			base_budget INTEGER NOT NULL,           -- ledger daily_budget when proposed
			base_lock_version BIGINT NOT NULL,      -- ledger lock_version when proposed (staleness key)
			basis TEXT NOT NULL,
			metrics JSONB NOT NULL DEFAULT '{}',
			algorithm_version TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			expires_at TIMESTAMPTZ NOT NULL,        -- grader sets created_at + 48h
			resolved_at TIMESTAMPTZ,
			resolution TEXT CHECK (resolution IN ('approved','rejected','superseded','expired')),
			CHECK ((resolved_at IS NULL) = (resolution IS NULL))
		)`},
		{"uq_pbp_one_unresolved", `CREATE UNIQUE INDEX IF NOT EXISTS uq_pbp_one_unresolved ON property_budget_proposals (brand, isp) WHERE resolved_at IS NULL`},
		// Run-state tables (I-8): a day is served/judged only from a COMPLETED run.
		{"create_property_counter_runs", `CREATE TABLE IF NOT EXISTS property_counter_runs (
			run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			day DATE NOT NULL, expected_cells INTEGER NOT NULL, completed_cells INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL CHECK (status IN ('running','completed','failed')),
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), finished_at TIMESTAMPTZ, error TEXT
		)`},
		{"create_ses_vdm_snapshot_runs", `CREATE TABLE IF NOT EXISTS ses_vdm_snapshot_runs (
			run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			day DATE NOT NULL, region TEXT NOT NULL,
			expected_cells INTEGER NOT NULL, completed_cells INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL CHECK (status IN ('running','completed','failed')),
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), finished_at TIMESTAMPTZ, error TEXT
		)`},
		{"create_property_reconciliation_runs", `CREATE TABLE IF NOT EXISTS property_reconciliation_runs (
			run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			day DATE NOT NULL, expected_cells INTEGER NOT NULL, written_cells INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL CHECK (status IN ('running','completed','failed')),
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), finished_at TIMESTAMPTZ, error TEXT
		)`},
		// Alert outbox (I-9): at-least-once, deterministic alert_uid dedupe key.
		{"create_property_alert_outbox", `CREATE TABLE IF NOT EXISTS property_alert_outbox (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			alert_uid TEXT NOT NULL,                 -- deterministic: day|brand|isp|kind|to_status
			day DATE NOT NULL, brand TEXT NOT NULL, isp TEXT NOT NULL,
			status_kind TEXT NOT NULL CHECK (status_kind IN ('budget','telemetry','coverage')),
			from_status TEXT NOT NULL, to_status TEXT NOT NULL,
			message TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','sending','delivered','failed','suppressed')),
			attempts INTEGER NOT NULL DEFAULT 0, next_retry_at TIMESTAMPTZ, last_error TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), delivered_at TIMESTAMPTZ,
			UNIQUE (alert_uid)
		)`},
		{"create_property_coverage_daily", `CREATE TABLE IF NOT EXISTS property_coverage_daily (
			day DATE NOT NULL, brand TEXT NOT NULL, isp TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('COMPLETE','MISSING_CELL','UNKNOWN_BRAND','UNKNOWN_ISP','EXTRA_CELL')),
			observed_sends INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (day, brand, isp)
		)`},
		// SES VDM daily snapshots (UTC-day-native; I-7 immutable once finalized).
		{"create_ses_vdm_daily", `CREATE TABLE IF NOT EXISTS ses_vdm_daily (
			day DATE NOT NULL,                  -- UTC day (midnight-UTC buckets ONLY — SDK/API verified)
			identity TEXT NOT NULL, isp TEXT NOT NULL, region TEXT NOT NULL,
			raw_isps TEXT[] NOT NULL DEFAULT '{}',   -- ALL raw AWS ISP names summed into this canonical row (alias-collision fix)
			send BIGINT NOT NULL DEFAULT 0, delivery BIGINT NOT NULL DEFAULT 0,
			permanent_bounce BIGINT NOT NULL DEFAULT 0, transient_bounce BIGINT NOT NULL DEFAULT 0,
			complaint BIGINT NOT NULL DEFAULT 0, open BIGINT NOT NULL DEFAULT 0, click BIGINT NOT NULL DEFAULT 0,
			complete BOOLEAN NOT NULL DEFAULT FALSE, missing_metrics TEXT[] NOT NULL DEFAULT '{}',
			fetch_error TEXT,
			source_window_start TIMESTAMPTZ NOT NULL, source_window_end TIMESTAMPTZ NOT NULL,
			fetched_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			finalized_at TIMESTAMPTZ,           -- I-7: set when source_window_end <= now()-48h AND complete; then IMMUTABLE
			PRIMARY KEY (day, identity, isp, region)
		)`},
		// ── end Property Ledger P2 ──────────────────────────────────────────

		// ── JARVIS BRAIN (operator 2026-09-12) ──────────────────────────────
		// The platform-hosted operational memory: CLAIMS (typed, with authority,
		// validity and status), EVIDENCE (checker + the result it returned),
		// CAPABILITIES (task → maintained tool, versioned) and EVALS (known
		// answers a fresh session must reproduce; every run recorded). Owned by
		// internal/brain.Store; served by internal/api/brain_handlers.go; re-run
		// daily by internal/worker/brain_eval_worker.go. Org-scoped like every
		// other table. The trigram index needs pg_trgm (installed in prod,
		// verified 2026-09-12); it is its own entry so a dev DB without the
		// extension loses only the fuzzy-title fallback.
		{"create_jarvis_brain_claims", `CREATE TABLE IF NOT EXISTS jarvis_brain_claims (
			id BIGSERIAL PRIMARY KEY,
			org_id UUID NOT NULL,
			claim_type TEXT NOT NULL CHECK (claim_type IN ('policy','definition','system_fact','historical_finding','procedure','hypothesis')),
			authority TEXT NOT NULL CHECK (authority IN ('operator','contract','runtime','review')),
			title TEXT NOT NULL,
			body TEXT NOT NULL,
			scope TEXT[] NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'candidate' CHECK (status IN ('candidate','active','superseded','retracted')),
			effective_from DATE,
			effective_until DATE,
			supersedes BIGINT REFERENCES jarvis_brain_claims(id),
			superseded_by BIGINT REFERENCES jarvis_brain_claims(id),
			source TEXT NOT NULL,
			source_ref TEXT,
			created_by TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			verified_at TIMESTAMPTZ,
			verified_by TEXT,
			tsv TSVECTOR GENERATED ALWAYS AS (
				setweight(to_tsvector('english', coalesce(title,'')), 'A') ||
				setweight(to_tsvector('english', coalesce(body,'')), 'B')) STORED
		)`},
		{"idx_jarvis_brain_claims_source_ref", `CREATE UNIQUE INDEX IF NOT EXISTS idx_jarvis_brain_claims_source_ref
			ON jarvis_brain_claims (org_id, source, source_ref) WHERE source_ref IS NOT NULL`},
		{"idx_jarvis_brain_claims_tsv", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_claims_tsv ON jarvis_brain_claims USING gin (tsv)`},
		{"idx_jarvis_brain_claims_scope", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_claims_scope ON jarvis_brain_claims USING gin (scope)`},
		{"idx_jarvis_brain_claims_org_status", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_claims_org_status ON jarvis_brain_claims (org_id, status, claim_type)`},
		{"idx_jarvis_brain_claims_title_trgm", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_claims_title_trgm ON jarvis_brain_claims USING gin (title gin_trgm_ops)`},
		{"create_jarvis_brain_evidence", `CREATE TABLE IF NOT EXISTS jarvis_brain_evidence (
			id BIGSERIAL PRIMARY KEY,
			claim_id BIGINT NOT NULL REFERENCES jarvis_brain_claims(id) ON DELETE CASCADE,
			checker TEXT NOT NULL,
			result TEXT NOT NULL,
			observed_at TIMESTAMPTZ NOT NULL,
			environment TEXT NOT NULL,
			code_version TEXT NOT NULL DEFAULT '',
			verdict TEXT NOT NULL CHECK (verdict IN ('supports','refutes','inconclusive')),
			recorded_by TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_jarvis_brain_evidence_claim", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_evidence_claim ON jarvis_brain_evidence (claim_id, observed_at DESC)`},
		{"create_jarvis_brain_capabilities", `CREATE TABLE IF NOT EXISTS jarvis_brain_capabilities (
			id BIGSERIAL PRIMARY KEY,
			org_id UUID NOT NULL,
			name TEXT NOT NULL,
			version INTEGER NOT NULL,
			task TEXT NOT NULL,
			tool TEXT NOT NULL,
			inputs TEXT NOT NULL DEFAULT '',
			required_evidence TEXT NOT NULL DEFAULT '',
			completion_condition TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','retired')),
			created_by TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (org_id, name, version)
		)`},
		{"create_jarvis_brain_evals", `CREATE TABLE IF NOT EXISTS jarvis_brain_evals (
			id BIGSERIAL PRIMARY KEY,
			org_id UUID NOT NULL,
			name TEXT NOT NULL,
			question TEXT NOT NULL,
			checker TEXT NOT NULL CHECK (checker IN ('pg_sql','lake_sql','http')),
			spec JSONB NOT NULL DEFAULT '{}'::jsonb,
			expected JSONB NOT NULL,
			tolerance_pct NUMERIC NOT NULL DEFAULT 0,
			as_of DATE,
			claim_id BIGINT REFERENCES jarvis_brain_claims(id),
			capability_id BIGINT REFERENCES jarvis_brain_capabilities(id),
			status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','retired')),
			last_run_at TIMESTAMPTZ,
			last_pass BOOLEAN,
			last_result JSONB,
			last_code_version TEXT,
			created_by TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (org_id, name)
		)`},
		{"create_jarvis_brain_eval_runs", `CREATE TABLE IF NOT EXISTS jarvis_brain_eval_runs (
			id BIGSERIAL PRIMARY KEY,
			eval_id BIGINT NOT NULL REFERENCES jarvis_brain_evals(id) ON DELETE CASCADE,
			ran_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			pass BOOLEAN NOT NULL,
			result JSONB,
			error TEXT,
			code_version TEXT NOT NULL DEFAULT '',
			duration_ms BIGINT NOT NULL DEFAULT 0
		)`},
		{"idx_jarvis_brain_eval_runs_eval", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_eval_runs_eval ON jarvis_brain_eval_runs (eval_id, ran_at DESC)`},
		// Observations (2026-09-13): one measured number per metric × grain ×
		// Denver day, written daily by agents/brain/observer.py from the
		// platform's own capabilities (no LLM). Baselines/deviations and the
		// daily "state of the system" claim are derived from this series.
		{"create_jarvis_brain_observations", `CREATE TABLE IF NOT EXISTS jarvis_brain_observations (
			id BIGSERIAL PRIMARY KEY,
			org_id UUID NOT NULL,
			metric TEXT NOT NULL,
			grain TEXT NOT NULL DEFAULT 'all',
			day DATE NOT NULL,
			value DOUBLE PRECISION NOT NULL,
			unit TEXT NOT NULL DEFAULT 'count',
			source TEXT NOT NULL DEFAULT '',
			meta JSONB NOT NULL DEFAULT '{}'::jsonb,
			observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (org_id, metric, grain, day)
		)`},
		{"idx_jarvis_brain_observations_metric_day", `CREATE INDEX IF NOT EXISTS idx_jarvis_brain_observations_metric_day ON jarvis_brain_observations (org_id, metric, day DESC)`},
		// ── end JARVIS BRAIN ────────────────────────────────────────────────

		// ── Property Ledger P4 (Vector A plan rev4, Step 14) ────────────────
		// Daily intro-counter materialization: one row per (Denver day, brand,
		// isp) cell, ZERO cells included (absence of sends is a recorded 0).
		// Written only by PropertyIntroRollupWorker; read by the ledger list
		// endpoint (never live pcq aggregation) and later the reconciler.
		{"create_property_intro_counters", `CREATE TABLE IF NOT EXISTS property_intro_counters (
			day DATE NOT NULL, brand TEXT NOT NULL, isp TEXT NOT NULL,
			introduced INTEGER NOT NULL DEFAULT 0,
			window_start_utc TIMESTAMPTZ NOT NULL, window_end_utc TIMESTAMPTZ NOT NULL,
			run_id UUID, finalized_at TIMESTAMPTZ,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (day, brand, isp)
		)`},
		// ── end Property Ledger P4 ──────────────────────────────────────────

		// Weighted domain distribution for drip rosters: brand appears `weight`
		// times in the rotation slice (clamped 1..20 at load).
		{"drip_roster_add_weight", `ALTER TABLE partner_drip_vertical_roster ADD COLUMN IF NOT EXISTS weight INTEGER NOT NULL DEFAULT 1`},
		// Seed em.discountblog.com PMTA profile (mirrors em.quizfiesta.com setup)
		{"seed_pmta_discountblog_profile", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'DiscountBlog PMTA (em)', 'pmta', 'Jamie @ Discount Blog', 'hello@em.discountblog.com', 'reply@em.discountblog.com', 'em.discountblog.com', '15.204.101.125', 587, 'http://15.204.101.125:19099', 'trk.em.discountblog.com', 3200, 25000, 'warmup-pool', 'active', false, NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE sending_domain = 'em.discountblog.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},

		// === SES Tenant-Aware Routing (additive — Dedicated stays default) ===
		// Per the SES Config Sets + Tenants plan (jun 2026). These columns
		// are NULL on every existing row (default false / null) so all
		// current send paths are unchanged. Only profiles with
		// via_ses=true cause send_worker.go to inject X-SES-* headers
		// and strip internal /track/click + /track/open rewrites.
		{"add_via_ses_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS via_ses BOOLEAN NOT NULL DEFAULT FALSE`},
		{"add_ses_configuration_set_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS ses_configuration_set TEXT`},
		{"add_ses_tenant_name_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS ses_tenant_name TEXT`},

		// raw_creative (operator 2026-07-25, wcl-heloc): per-profile footer
		// bypass — the send worker and proof paths ship the creative AS-IS
		// (stored unsub-disclaimer block stripped, CAN-SPAM fallback skipped;
		// List-Unsubscribe HEADERS unaffected). Default FALSE everywhere; the
		// wcl-heloc SES profile is the first (only) seeded TRUE.
		{"add_raw_creative_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS raw_creative BOOLEAN NOT NULL DEFAULT FALSE`},
		{"seed_wclheloc_raw_creative", `UPDATE mailing_sending_profiles
			SET raw_creative = TRUE
			WHERE sending_domain = 'm.wcl-heloc.com' AND COALESCE(raw_creative, FALSE) = FALSE`},

		// Zero-width Subject steganography (subject_zw_encode.go). Per-profile,
		// Yahoo-only, OFF by default. subject_zw_encode gates the mechanism for a
		// sending domain; subject_zw_secret is the parameterized payload woven
		// invisibly into the Subject for Yahoo recipients. Metadata-only ADDs
		// (constant default) — well within the 5s startup-migration budget. The
		// send worker's resolver tolerates these columns being absent, so there
		// is no schema-before-binary hazard.
		{"add_subject_zw_encode_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS subject_zw_encode BOOLEAN NOT NULL DEFAULT FALSE`},
		{"add_subject_zw_secret_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS subject_zw_secret TEXT NOT NULL DEFAULT ''`},

		// Re-push = FRESH signal (operator 2026-07-26). A partner feed re-pushes
		// a record when that email goes ACTIVE in the partner network — the
		// single most valuable thing the feed tells us. The slicer's
		// `ON CONFLICT DO NOTHING` discarded it silently: measured jul07-jul25 on
		// the consumer feed, 1,212,368 received -> 605,635 landed, i.e. ~34k/day
		// of re-activation signal thrown away with no trace. These columns make
		// it observable; bulkInsertSurvivors now DO UPDATEs them (and returns an
		// EO-clean previously-mailed row to 'ready' so it re-stages as new data).
		// Both are metadata-only ALTERs (non-volatile default) — no table rewrite.
		{"add_pcq_repush_signal", `ALTER TABLE partner_clean_queue
			ADD COLUMN IF NOT EXISTS last_pushed_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS push_count INTEGER NOT NULL DEFAULT 1`},

		// Discount Blog (SES Tenant) — SECOND profile for em.discountblog.com
		// brand. Keyed off NAME (not sending_domain) so it coexists with
		// the legacy SES Relay profile at the same m.discountblog.com
		// sending_domain. is_default=false + sending_domain=m.* keeps it
		// out of the by-domain auto-resolve race per the 2026-05-30 hijack
		// fix; campaign deploys must pin sending_profile_id explicitly.
		{"seed_pmta_db_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Discount Blog (SES Tenant)', 'pmta', 'Jamie @ Discount Blog',
				'hello@em.discountblog.com', 'reply@em.discountblog.com',
				'm.discountblog.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.discountblog.com',
				1000, 25000, 'db-ses-pool', 'active', false,
				true, 'discountblog', 'discountblog',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Discount Blog (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// Refinance Rates USA (SES Tenant) — first SES-route profile for RR.
		// No legacy m.refinanceratesusa.com profile exists yet; this seed
		// also creates the m.* sending domain row.
		{"seed_pmta_rr_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Refinance Rates USA (SES Tenant)', 'pmta', 'Frank @ Refinance Rates USA',
				'hello@em.refinanceratesusa.com', 'reply@em.refinanceratesusa.com',
				'm.refinanceratesusa.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.refinanceratesusa.com',
				1000, 25000, 'rr-ses-pool', 'active', false,
				true, 'refinanceratesusa', 'refinanceratesusa',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Refinance Rates USA (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// Sending-domain rows for the SES tenant routes. These are needed
		// because the campaign builder validates sending_domain against
		// mailing_sending_domains. m.discountblog.com is already seeded
		// above (seed_ses_discountblog_domain) — only the RR row is new.
		{"seed_ses_rr_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.refinanceratesusa.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.refinanceratesusa.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// ── DB-backed owned-domains registry (sending-domain onboarding, G6) ──
		// Effective list in Go = union(brand.OwnedDomains hardcoded, this
		// table) via brand.RefreshFromDB — table unreadable ⇒ identical
		// behavior to the compiled-in list. Seed is GENERATED from
		// brand.OwnedDomains (single source of truth, no copy-paste drift);
		// the onboard endpoint appends rows with source='onboard'.
		{"create_owned_domains", `CREATE TABLE IF NOT EXISTS mailing_owned_domains (
			domain     TEXT PRIMARY KEY,
			source     TEXT NOT NULL DEFAULT 'seed',
			active     BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"seed_owned_domains", ownedDomainsSeedSQL()},

		// ── wcl-heloc.com first-party SES onboarding (jul 2026) ──
		// Cloned from seed_pmta_db_ses_tenant_profile. SES identity
		// em.wcl-heloc.com (runbook estate convention; DNS + config set +
		// tenant 'wcl-heloc' provisioned by the Cloudflare agent).
		// status='draft' — the operator verifies (+activates) via the portal;
		// a draft profile is invisible to the planner's by-domain resolver
		// (status='active' filter), so this seed cannot affect live sends.
		// from_name is a placeholder pending the operator's persona choice.
		{"seed_pmta_wclheloc_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'WCL HELOC (SES Tenant)', 'pmta', 'WCL HELOC',
				'hello@em.wcl-heloc.com', 'reply@em.wcl-heloc.com',
				'em.wcl-heloc.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.wcl-heloc.com',
				1000, 25000, 'wcl-heloc-ses-pool', 'draft', false,
				true, 'wcl-heloc', 'wcl-heloc',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'WCL HELOC (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_ses_wclheloc_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'em.wcl-heloc.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'em.wcl-heloc.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// History Thinking (SES Tenant) — SECOND profile for em.historythinking.com brand.
		// PMTA Server B (15.204.107.107). Keeps existing trk.em.* tracking host
		// for unsubscribe links; SES handles open/click via redirect domain
		// s.em.historythinking.com (set on the SES configuration set, not here).
		{"seed_pmta_ht_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'History Thinking (SES Tenant)', 'pmta', 'History Thinking',
				'hello@em.historythinking.com', 'reply@em.historythinking.com',
				'm.historythinking.com', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 'trk.em.historythinking.com',
				1000, 25000, 'ht-ses-pool', 'active', false,
				true, 'historythinking', 'historythinking',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'History Thinking (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// My Own Health (SES Tenant) — SECOND profile for em.myownhealth.net brand.
		// PMTA Server B (15.204.107.107). Keeps existing trk.em.* tracking host.
		{"seed_pmta_mh_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'My Own Health (SES Tenant)', 'pmta', 'Arnold @ My Own Health',
				'hello@em.myownhealth.net', 'reply@em.myownhealth.net',
				'm.myownhealth.net', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 'trk.em.myownhealth.net',
				1000, 25000, 'mh-ses-pool', 'active', false,
				true, 'myownhealth', 'myownhealth',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'My Own Health (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// Corrective re-pin: the HT/MH SES-Tenant profiles were created (Jun-03
		// cutover) with ip_pool='ses-relay-b', but PMTA Server B has NO virtual-mta
		// or virtual-mta-pool named 'ses-relay-b' — only the per-brand tenant pools
		// 'ht-ses-pool' / 'mh-ses-pool' (and a generic 'ses-relay-pool'). The send
		// worker's bare-pool path (esp_profile.go) passes ip_pool verbatim as the
		// PMTA VMTA, so every message was rejected with
		//   554 5.5.0 specified Virtual MTA 'ses-relay-b' does not exist
		// stranding ~23k recipients/day with zero delivery. The seed INSERTs above
		// can't fix an already-existing row (WHERE NOT EXISTS), so this UPDATE
		// corrects the live rows to the tenant pools that actually exist on Server B
		// (matching the 6 sibling Server-B brands that deliver fine). Idempotent.
		{"fix_ht_mh_ses_tenant_ip_pool", `UPDATE mailing_sending_profiles
			SET ip_pool = CASE sending_domain
				WHEN 'm.historythinking.com' THEN 'ht-ses-pool'
				WHEN 'm.myownhealth.net'     THEN 'mh-ses-pool'
			END, updated_at = NOW()
			WHERE sending_domain IN ('m.historythinking.com','m.myownhealth.net')
			  AND via_ses = TRUE
			  AND ip_pool = 'ses-relay-b'
			  AND organization_id = '00000000-0000-0000-0000-000000000001'`},

		// Quiz Fiesta (SES Tenant) — SECOND profile for em.quizfiesta.com brand.
		// PMTA Server A (15.204.101.125), same as DB.
		{"seed_pmta_qf_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Quiz Fiesta (SES Tenant)', 'pmta', 'Quiz Master',
				'hello@em.quizfiesta.com', 'reply@em.quizfiesta.com',
				'm.quizfiesta.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.quizfiesta.com',
				1000, 25000, 'qf-ses-pool', 'active', false,
				true, 'quizfiesta', 'quizfiesta',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Quiz Fiesta (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},

		// Business Weekly Pro / Financial Calculate / Consumer Pro (SES Tenant) — jun05 cutover.
		// SECOND profiles for the em.<brand> brands. PMTA Server A (15.204.101.125).
		// SES side (config-set <brand_root> + SNS event dest + tenant + identity/cs assoc)
		// provisioned jun05 via .scratch/jun05_ses_wire_brands.py. PMTA VMTA relay pools
		// <prefix>-ses-pool appended to Server A /etc/pmta/config in the same cutover.
		// is_default=false + sending_domain=m.* keeps these out of the by-domain auto-resolve
		// race; campaign deploys pin sending_profile_id explicitly.
		{"seed_pmta_bw_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Business Weekly Pro (SES Tenant)', 'pmta', 'Marcus @ Business Weekly Pro',
				'hello@em.businessweeklypro.com', 'reply@em.businessweeklypro.com',
				'm.businessweeklypro.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.businessweeklypro.com',
				1000, 25000, 'bw-ses-pool', 'active', false,
				true, 'businessweeklypro', 'businessweeklypro',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Business Weekly Pro (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_fc_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Financial Calculate (SES Tenant)', 'pmta', 'Eleanor @ Financial Calculate',
				'hello@em.financialcalculate.com', 'reply@em.financialcalculate.com',
				'm.financialcalculate.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.financialcalculate.com',
				1000, 25000, 'fc-ses-pool', 'active', false,
				true, 'financialcalculate', 'financialcalculate',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Financial Calculate (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_cp_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Consumer Pro (SES Tenant)', 'pmta', 'Diane @ Consumer Pro',
				'hello@em.consumerpro.net', 'reply@em.consumerpro.net',
				'm.consumerpro.net', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.consumerpro.net',
				1000, 25000, 'cp-ses-pool', 'active', false,
				true, 'consumerpro', 'consumerpro',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Consumer Pro (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// Sending-domain rows for the new SES tenant routes (campaign builder validates
		// sending_domain against mailing_sending_domains). m.<brand> need not be SES-verified
		// — SES authorizes against the From identity em.<brand> (verified jun03/earlier).
		{"seed_ses_bw_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.businessweeklypro.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.businessweeklypro.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_fc_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.financialcalculate.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.financialcalculate.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_cp_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.consumerpro.net', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.consumerpro.net' AND organization_id = '00000000-0000-0000-0000-000000000001')`},

		// ===== Warming brands SES Tenant cutover (jun05) — all 8 remaining brands =====
		// "Everything via SES" directive (2026-06-05 PM). SES side (config-set + SNS event
		// dest + tenant + identity/cs assoc) provisioned via .scratch/jun05_ses_wire_warming.py;
		// easyDKIM identities verified/reset jun05; PMTA VMTA relay pools <prefix>-ses-pool
		// appended to Server A (mr,ci) + Server B (hw,tt,yi,lp,rb,wf). m.<brand> need not be
		// SES-verified — SES authorizes against the From identity em.<brand>.
		{"seed_pmta_hw_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Home Warranty Services (SES Tenant)', 'pmta', 'Hank @ Home Warranty Services',
				'hello@em.homewarrantyservices.org', 'reply@em.homewarrantyservices.org',
				'm.homewarrantyservices.org', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 't.em.homewarrantyservices.org',
				1000, 25000, 'hw-ses-pool', 'active', false,
				true, 'homewarrantyservices', 'homewarrantyservices',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Home Warranty Services (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_tt_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Thing of the Day (SES Tenant)', 'pmta', 'Olivia @ Thing of the Day',
				'hello@em.thingoftheday.org', 'reply@em.thingoftheday.org',
				'm.thingoftheday.org', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 't.em.thingoftheday.org',
				1000, 25000, 'tt-ses-pool', 'active', false,
				true, 'thingoftheday', 'thingoftheday',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Thing of the Day (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_yi_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Your Insurance Hub (SES Tenant)', 'pmta', 'Carl @ Your Insurance Hub',
				'hello@em.yourinsurancehub.com', 'reply@em.yourinsurancehub.com',
				'm.yourinsurancehub.com', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 't.em.yourinsurancehub.com',
				1000, 25000, 'yi-ses-pool', 'active', false,
				true, 'yourinsurancehub', 'yourinsurancehub',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Your Insurance Hub (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_lp_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Learn Personal Loans (SES Tenant)', 'pmta', 'Linda @ Learn Personal Loans',
				'hello@em.learnpersonalloans.com', 'reply@em.learnpersonalloans.com',
				'm.learnpersonalloans.com', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 't.em.learnpersonalloans.com',
				1000, 25000, 'lp-ses-pool', 'active', false,
				true, 'learnpersonalloans', 'learnpersonalloans',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Learn Personal Loans (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_rb_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Rates Bazar (SES Tenant)', 'pmta', 'Sam @ Rates Bazar',
				'hello@em.ratesbazar.com', 'reply@em.ratesbazar.com',
				'm.ratesbazar.com', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 't.em.ratesbazar.com',
				1000, 25000, 'rb-ses-pool', 'active', false,
				true, 'ratesbazar', 'ratesbazar',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Rates Bazar (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_wf_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Warranty For You (SES Tenant)', 'pmta', 'Greg @ Warranty For You',
				'hello@em.warrantyforyou.com', 'reply@em.warrantyforyou.com',
				'm.warrantyforyou.com', '15.204.107.107', 587,
				'http://15.204.107.107:19099', 't.em.warrantyforyou.com',
				1000, 25000, 'wf-ses-pool', 'active', false,
				true, 'warrantyforyou', 'warrantyforyou',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Warranty For You (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_mr_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'My Repair DIY (SES Tenant)', 'pmta', 'Bob @ My Repair DIY',
				'hello@em.myrepairdiy.com', 'reply@em.myrepairdiy.com',
				'm.myrepairdiy.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.myrepairdiy.com',
				1000, 25000, 'mr-ses-pool', 'active', false,
				true, 'myrepairdiy', 'myrepairdiy',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'My Repair DIY (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_pmta_ci_ses_tenant_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default,
			 via_ses, ses_configuration_set, ses_tenant_name,
			 created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Casa Insure (SES Tenant)', 'pmta', 'Maria @ Casa Insure',
				'hello@em.casainsure.com', 'reply@em.casainsure.com',
				'm.casainsure.com', '15.204.101.125', 587,
				'http://15.204.101.125:19099', 't.em.casainsure.com',
				1000, 25000, 'ci-ses-pool', 'active', false,
				true, 'casainsure', 'casainsure',
				NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE name = 'Casa Insure (SES Tenant)'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_ses_hw_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.homewarrantyservices.org', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.homewarrantyservices.org' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_tt_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.thingoftheday.org', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.thingoftheday.org' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_yi_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.yourinsurancehub.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.yourinsurancehub.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_lp_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.learnpersonalloans.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.learnpersonalloans.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_rb_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.ratesbazar.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.ratesbazar.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_wf_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.warrantyforyou.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.warrantyforyou.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_mr_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.myrepairdiy.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.myrepairdiy.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_ses_ci_sending_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.casainsure.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.casainsure.com' AND organization_id = '00000000-0000-0000-0000-000000000001')`},

		// EVERYTHING-via-SES (jun05): QF/HT/MH SES tenant profiles were seeded
		// inactive during the jun03 cutover (only DB/RR went live then). The
		// all-SES directive needs them active so pinned-profile preflight passes.
		// Activated via API jun05; this UPDATE keeps them active across deploys.
		{"activate_qf_ht_mh_ses_tenant_profiles", `UPDATE mailing_sending_profiles
			SET status = 'active', updated_at = NOW()
			WHERE organization_id = '00000000-0000-0000-0000-000000000001'
			  AND name IN ('Quiz Fiesta (SES Tenant)', 'History Thinking (SES Tenant)', 'My Own Health (SES Tenant)')
			  AND status <> 'active'`},
		// PRUNED (REQ-094, 2026-09-01): set_test_subscriber_names. A cosmetic
		// seed for four personal test mailboxes, run as an unindexed predicate
		// (`email IN (...)`; the only email index on the 18.4M-row
		// mailing_subscribers is on lower(TRIM(email))), so it is a full heap
		// scan that has never finished inside 5s.
		// --- AWS SES via PMTA relay: m.discountblog.com ---
		// Required DNS records for m.discountblog.com:
		//   DKIM: 3 CNAMEs provided by SES (o2c4nzw6..., q25q7twp..., zq53za2a...)
		//   SPF:  m.discountblog.com TXT "v=spf1 include:amazonses.com ~all"
		//   DMARC: _dmarc.m.discountblog.com TXT "v=DMARC1; p=quarantine; rua=mailto:dmarc@discountblog.com"
		//   MX:   m.discountblog.com MX 10 feedback-smtp.us-west-1.amazonses.com
		{"seed_ses_discountblog_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint,
			 hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'DiscountBlog SES', 'pmta', 'DiscountBlog', 'hello@m.discountblog.com', 'reply@m.discountblog.com',
				'm.discountblog.com', '15.204.101.125', 587, 'http://15.204.101.125:19099',
				1000, 10000, 'warmup-pool', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE sending_domain = 'm.discountblog.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_ses_discountblog_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.discountblog.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.discountblog.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// --- AWS SES via PMTA relay: m.quizfiesta.com ---
		// DKIM: 3 CNAMEs configured in SES (already verified)
		// SPF:  m.quizfiesta.com TXT "v=spf1 include:amazonses.com ~all"
		// DMARC: _dmarc.m.quizfiesta.com TXT "v=DMARC1; p=reject; rua=mailto:dmarc@quizfiesta.com"
		// BIMI: default._bimi.m.quizfiesta.com TXT "v=BIMI1; l=https://d3j30mnhwt8cov.cloudfront.net/bimi/quizfiesta.svg; a=;"
		// Relay block on Server A (15.204.101.125) → email-smtp.us-west-1.amazonaws.com:587
		{"seed_ses_quizfiesta_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint,
			 hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'QuizFiesta SES', 'pmta', 'Quiz Fiesta', 'hello@m.quizfiesta.com', 'reply@m.quizfiesta.com',
				'm.quizfiesta.com', '15.204.101.125', 587, 'http://15.204.101.125:19099',
				1000, 10000, 'warmup-pool', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE sending_domain = 'm.quizfiesta.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_ses_quizfiesta_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.quizfiesta.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.quizfiesta.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// --- AWS SES via PMTA relay: m.historythinking.com ---
		// DKIM: 3 CNAMEs configured via GoDaddy API (54pbgywbl5..., trprauojv7..., heyfh5ayh...)
		// SPF:  m.historythinking.com TXT "v=spf1 include:amazonses.com ~all"
		// DMARC: _dmarc.m.historythinking.com TXT "v=DMARC1; p=reject; rua=mailto:dmarc@historythinking.com"
		// BIMI: default._bimi.m.historythinking.com TXT "v=BIMI1; l=https://d3j30mnhwt8cov.cloudfront.net/bimi/historythinking.svg; a=;"
		// Relay block on Server B (15.204.107.107) → email-smtp.us-west-1.amazonaws.com:587
		{"seed_ses_historythinking_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint,
			 hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'HistoryThinking SES', 'pmta', 'History Thinking', 'hello@m.historythinking.com', 'reply@m.historythinking.com',
				'm.historythinking.com', '15.204.107.107', 587, 'http://15.204.107.107:19099',
				1000, 10000, 'warmup-pool', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE sending_domain = 'm.historythinking.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_ses_historythinking_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.historythinking.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.historythinking.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// --- AWS SES via PMTA relay: m.myownhealth.net ---
		// DKIM: 3 CNAMEs configured via GoDaddy API (jw25zdlcq4..., zwdem6fdz..., 5xevi2nj5...)
		// SPF:  m.myownhealth.net TXT "v=spf1 include:amazonses.com ~all"
		// DMARC: _dmarc.m.myownhealth.net TXT "v=DMARC1; p=reject; rua=mailto:dmarc@myownhealth.net"
		// BIMI: default._bimi.m.myownhealth.net TXT "v=BIMI1; l=https://d3j30mnhwt8cov.cloudfront.net/bimi/myownhealth.svg; a=;"
		// Relay block on Server B (15.204.107.107) → email-smtp.us-west-1.amazonaws.com:587
		{"seed_ses_myownhealth_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint,
			 hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'MyOwnHealth SES', 'pmta', 'My Own Health', 'hello@m.myownhealth.net', 'reply@m.myownhealth.net',
				'm.myownhealth.net', '15.204.107.107', 587, 'http://15.204.107.107:19099',
				1000, 10000, 'warmup-pool', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE sending_domain = 'm.myownhealth.net'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_ses_myownhealth_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'm.myownhealth.net', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'm.myownhealth.net'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// --- em.historythinking.com (PMTA direct) ---
		// DNS records configured via GoDaddy API 2026-03-16:
		//   A:     em.historythinking.com → 15.204.101.125
		//   SPF:   em.historythinking.com TXT "v=spf1 ip4:15.204.22.176/28 -all"
		//   DKIM:  dkim._domainkey.em.historythinking.com TXT "v=DKIM1; k=rsa; p=..."
		//   DMARC: _dmarc.em.historythinking.com TXT "v=DMARC1; p=quarantine; adkim=r; aspf=r; pct=100"
		//   MX:    em.historythinking.com MX 10 em.historythinking.com
		{"seed_pmta_historythinking_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'HistoryThinking PMTA', 'pmta', 'History Thinking', 'hello@em.historythinking.com', 'reply@em.historythinking.com',
				'em.historythinking.com', '15.204.101.125', 587, 'http://15.204.101.125:19099', 'trk.em.historythinking.com',
				3200, 25000, 'warmup-pool', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE sending_domain = 'em.historythinking.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_historythinking_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'em.historythinking.com', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'em.historythinking.com'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// --- em.myownhealth.net (PMTA direct) ---
		// DNS records configured via GoDaddy API 2026-03-16:
		//   A:     em.myownhealth.net → 15.204.101.125
		//   SPF:   em.myownhealth.net TXT "v=spf1 ip4:15.204.22.176/28 -all"
		//   DKIM:  dkim._domainkey.em.myownhealth.net TXT "v=DKIM1; k=rsa; p=..."
		//   DMARC: _dmarc.em.myownhealth.net TXT "v=DMARC1; p=quarantine; adkim=r; aspf=r; pct=100"
		//   MX:    em.myownhealth.net MX 10 em.myownhealth.net
		{"seed_pmta_myownhealth_profile", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'MyOwnHealth PMTA', 'pmta', 'My Own Health', 'hello@em.myownhealth.net', 'reply@em.myownhealth.net',
				'em.myownhealth.net', '15.204.101.125', 587, 'http://15.204.101.125:19099', 'trk.em.myownhealth.net',
				3200, 25000, 'warmup-pool', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_profiles
				WHERE sending_domain = 'em.myownhealth.net'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		{"seed_myownhealth_domain", `INSERT INTO mailing_sending_domains
			(id, organization_id, domain, dkim_verified, spf_verified, dmarc_verified, status, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'em.myownhealth.net', true, true, true, 'verified', NOW(), NOW()
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_sending_domains
				WHERE domain = 'em.myownhealth.net'
				  AND organization_id = '00000000-0000-0000-0000-000000000001'
			)`},
		// PRUNED (REQ-094, 2026-09-01): fix_list_ids_names_to_uuids — a one-time
		// repair that CANNOT succeed. Boot log 2026-09-01 18:52:43Z:
		// `ERROR pq: cannot get array length of a scalar`. The
		// jsonb_typeof(...)='array' guard sits in the WHERE clause while
		// jsonb_array_length()/jsonb_array_elements_text() are evaluated on rows
		// the planner has not yet filtered, so a single scalar list_ids row
		// aborts the statement — every boot, since it shipped.
		{"reset_emergency_agents", `UPDATE mailing_engine_agent_state SET status = 'active', updated_at = NOW() WHERE agent_type = 'emergency' AND status = 'firing'`},
		{"add_tracking_sending_domain", `DO $$ BEGIN ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS sending_domain VARCHAR(255); EXCEPTION WHEN OTHERS THEN NULL; END $$`},
		{"add_tracking_sending_ip", `DO $$ BEGIN ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS sending_ip VARCHAR(45); EXCEPTION WHEN OTHERS THEN NULL; END $$`},
		{"idx_tracking_sending_domain", `CREATE INDEX IF NOT EXISTS idx_tracking_sending_domain ON mailing_tracking_events(sending_domain)`},
		{"idx_tracking_sending_ip", `CREATE INDEX IF NOT EXISTS idx_tracking_sending_ip ON mailing_tracking_events(sending_ip)`},
		{"backfill_sending_domain_startup", `
			UPDATE mailing_tracking_events t
			SET sending_domain = LOWER(SPLIT_PART(c.from_email, '@', 2))
			FROM mailing_campaigns c
			WHERE t.campaign_id = c.id
			  AND (t.sending_domain IS NULL OR t.sending_domain = '')
			  AND c.from_email IS NOT NULL
			  AND c.from_email LIKE '%@%'
		`},
		{"create_auto_fill_sending_domain_fn_startup", `DO $$ BEGIN
			CREATE OR REPLACE FUNCTION auto_fill_sending_domain()
			RETURNS TRIGGER AS $fn$
			BEGIN
			  IF NEW.sending_domain IS NULL OR NEW.sending_domain = '' THEN
			    SELECT LOWER(SPLIT_PART(c.from_email, '@', 2)) INTO NEW.sending_domain
			    FROM mailing_campaigns c
			    WHERE c.id = NEW.campaign_id
			      AND c.from_email IS NOT NULL AND c.from_email LIKE '%@%';
			  END IF;
			  RETURN NEW;
			END;
			$fn$ LANGUAGE plpgsql;
		EXCEPTION WHEN OTHERS THEN NULL; END $$
		`},
		{"create_auto_fill_trigger_startup", `
			DO $$ BEGIN
			  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_auto_fill_sending_domain') THEN
			    CREATE TRIGGER trg_auto_fill_sending_domain
			    BEFORE INSERT ON mailing_tracking_events
			    FOR EACH ROW EXECUTE FUNCTION auto_fill_sending_domain();
			  END IF;
			END $$
		`},
		{"consolidate_suppression_entries", `DO $$ BEGIN
			INSERT INTO mailing_global_suppressions (id, organization_id, email, md5_hash, reason, source, created_at)
			SELECT gen_random_uuid(),
				COALESCE(
					(SELECT organization_id FROM mailing_suppression_lists WHERE id = e.list_id LIMIT 1),
					(SELECT id FROM organizations LIMIT 1)
				),
				LOWER(TRIM(e.email)), e.md5_hash,
				COALESCE(e.reason, e.category, 'manual'),
				COALESCE(e.source, 'legacy_migration'),
				COALESCE(e.created_at, NOW())
			FROM mailing_suppression_entries e
			WHERE e.is_global = TRUE AND e.md5_hash IS NOT NULL AND e.md5_hash != ''
			AND NOT EXISTS (SELECT 1 FROM mailing_global_suppressions g WHERE g.md5_hash = e.md5_hash)
			ON CONFLICT DO NOTHING;
		EXCEPTION WHEN OTHERS THEN NULL; END $$
		`},
		// PRUNED (REQ-094, 2026-09-01): consolidate_suppression_legacy. A
		// one-time legacy consolidation whose anti-join computes
		// MD5(LOWER(TRIM(email))) per row over the whole mailing_suppressions
		// table against the multi-million-row global hub — no index can serve
		// it, and it has been cancelled at 5s every boot. A backfill of this
		// size belongs behind the suppression worker's own budget, never the
		// migration slice (memory `startup-migration-footguns` §4).
		{"cleanup_global_entries_from_legacy", `DELETE FROM mailing_suppression_entries WHERE is_global = TRUE`},
		// System segments: companion table (owned by ignite) to avoid ALTER on apex_admin-owned mailing_segments
		{"create_system_segments_table", `CREATE TABLE IF NOT EXISTS mailing_system_segments (
			segment_id UUID PRIMARY KEY,
			system_query TEXT NOT NULL,
			created_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		// Seed bot detection segment: first create in mailing_segments, then link in companion table
		{"seed_bot_segment_row", `
			INSERT INTO mailing_segments (
				id, organization_id, name, description, segment_type, conditions,
				calculation_mode, include_suppressed, status, created_at, updated_at
			)
			SELECT gen_random_uuid(), id,
				'Bot Clickers (System)',
				'Auto-detected bot clickers: high click frequency (5+/campaign), clicks without opens, inhuman click speed (<2s).',
				'dynamic', '{"logic_operator":"OR","conditions":[]}'::jsonb,
				'batch', false, 'active', NOW(), NOW()
			FROM organizations
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segments WHERE name = 'Bot Clickers (System)' AND organization_id = organizations.id
			)
		`},
		{"seed_bot_segment_query", `
			INSERT INTO mailing_system_segments (segment_id, system_query)
			SELECT ms.id,
				'SELECT COUNT(DISTINCT s.id) FROM mailing_subscribers s WHERE s.organization_id = $1 AND s.status = ''confirmed'' AND (
					EXISTS (
						SELECT 1 FROM mailing_tracking_events e
						WHERE e.subscriber_id = s.id AND e.event_type = ''clicked''
						AND e.event_at > NOW() - INTERVAL ''30 days''
						GROUP BY e.campaign_id HAVING COUNT(*) >= 5
					)
					OR (
						EXISTS (SELECT 1 FROM mailing_tracking_events e WHERE e.subscriber_id = s.id AND e.event_type = ''clicked'' AND e.event_at > NOW() - INTERVAL ''30 days'')
						AND NOT EXISTS (SELECT 1 FROM mailing_tracking_events e WHERE e.subscriber_id = s.id AND e.event_type = ''opened'' AND e.event_at > NOW() - INTERVAL ''30 days'')
					)
					OR EXISTS (
						SELECT 1 FROM mailing_tracking_events click
						JOIN mailing_tracking_events deliver ON deliver.subscriber_id = click.subscriber_id
							AND deliver.campaign_id = click.campaign_id AND deliver.event_type = ''delivered''
						WHERE click.subscriber_id = s.id AND click.event_type = ''clicked''
						AND click.event_at > NOW() - INTERVAL ''30 days''
						AND click.event_at - deliver.event_at < INTERVAL ''2 seconds''
					)
				)'
			FROM mailing_segments ms
			WHERE ms.name = 'Bot Clickers (System)'
			AND NOT EXISTS (SELECT 1 FROM mailing_system_segments WHERE segment_id = ms.id)
		`},
		{"backfill_sent_from_queue_v2", `
			INSERT INTO mailing_tracking_events (id, organization_id, campaign_id, subscriber_id, event_type, event_at, sending_domain)
			SELECT gen_random_uuid(), c.organization_id, q.campaign_id, q.subscriber_id,
			       'sent', q.sent_at,
			       COALESCE(LOWER(SPLIT_PART(c.from_email, '@', 2)), '')
			FROM mailing_campaign_queue q
			JOIN mailing_campaigns c ON c.id = q.campaign_id
			WHERE q.status = 'sent'
			  AND q.sent_at IS NOT NULL
			  AND q.sent_at >= NOW() - INTERVAL '14 days'
			  AND NOT EXISTS (
			      SELECT 1 FROM mailing_tracking_events te
			      WHERE te.campaign_id = q.campaign_id
			        AND te.subscriber_id = q.subscriber_id
			        AND te.event_type = 'sent'
			  )
			ON CONFLICT DO NOTHING
		`},
		{"add_is_machine_open_col", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS is_machine_open BOOLEAN DEFAULT FALSE`},
		{"add_idx_mte_machine_open", `CREATE INDEX IF NOT EXISTS idx_mte_machine_open ON mailing_tracking_events (campaign_id, is_machine_open) WHERE event_type = 'opened' AND is_machine_open = TRUE`},
		// PRUNED (REQ-094, 2026-09-01): backfill_mpp_opens_sent_v3 — an
		// unbounded self-join of mailing_tracking_events against itself across
		// all 11 partitions, with no time bound at all. It cannot complete in
		// 5s at any point in this table's life, and every attempt writes to the
		// hottest table on the platform. Forward classification is already done
		// at ingest (`is_machine_open` is set by the tracking path); a
		// historical fill, if still wanted, belongs in a calm-IO worker pass
		// like backfillClickVerdict.

		{"create_wave_content_cache", `CREATE TABLE IF NOT EXISTS mailing_wave_content_cache (
			id            SERIAL PRIMARY KEY,
			brand_key     TEXT NOT NULL,
			wave_index    INT NOT NULL,
			subject       TEXT NOT NULL,
			preview_text  TEXT NOT NULL DEFAULT '',
			from_name     TEXT NOT NULL DEFAULT '',
			html_content  TEXT NOT NULL,
			diagnostics   JSONB,
			generated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			used_at       TIMESTAMPTZ,
			version       TEXT NOT NULL DEFAULT ''
		)`},
		{"idx_wave_cache_brand_unused", `CREATE INDEX IF NOT EXISTS idx_wave_cache_brand_unused ON mailing_wave_content_cache (brand_key, generated_at DESC) WHERE used_at IS NULL`},
		{"add_cache_campaign_type", `ALTER TABLE mailing_wave_content_cache ADD COLUMN IF NOT EXISTS campaign_type TEXT NOT NULL DEFAULT 'newsletter'`},
		{"add_cache_editorial_json", `ALTER TABLE mailing_wave_content_cache ADD COLUMN IF NOT EXISTS editorial_json JSONB`},
		{"idx_wave_cache_brand_type_unused", `CREATE INDEX IF NOT EXISTS idx_wave_cache_brand_type_unused ON mailing_wave_content_cache (brand_key, campaign_type, generated_at DESC) WHERE used_at IS NULL`},

		{"create_isp_throttle_state", `CREATE TABLE IF NOT EXISTS mailing_isp_throttle_state (
			isp          TEXT PRIMARY KEY,
			msgs_per_hour DOUBLE PRECISION NOT NULL,
			updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},

		{"create_engine_convictions", `CREATE TABLE IF NOT EXISTS mailing_engine_convictions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			isp VARCHAR(50) NOT NULL,
			agent_type VARCHAR(30) NOT NULL,
			agent_id VARCHAR(100) NOT NULL,
			verdict VARCHAR(10) NOT NULL,
			statement TEXT NOT NULL,
			effective_rate DOUBLE PRECISION,
			micro_context JSONB NOT NULL DEFAULT '{}',
			outcome JSONB,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"idx_engine_convictions_isp_agent", `CREATE INDEX IF NOT EXISTS idx_engine_convictions_isp_agent ON mailing_engine_convictions(isp, agent_type, created_at DESC)`},
		{"idx_engine_convictions_created", `CREATE INDEX IF NOT EXISTS idx_engine_convictions_created ON mailing_engine_convictions(created_at DESC)`},

		{"add_list_subscriber_count", `ALTER TABLE mailing_lists ADD COLUMN IF NOT EXISTS subscriber_count INT DEFAULT 0`},
		{"add_list_active_count", `ALTER TABLE mailing_lists ADD COLUMN IF NOT EXISTS active_count INT DEFAULT 0`},
		{"add_list_mailed_to", `ALTER TABLE mailing_lists ADD COLUMN IF NOT EXISTS mailed_to INT DEFAULT 0`},
		{"add_list_last_refreshed_at", `ALTER TABLE mailing_lists ADD COLUMN IF NOT EXISTS last_refreshed_at TIMESTAMPTZ`},
		{"add_list_is_visible", `ALTER TABLE mailing_lists ADD COLUMN IF NOT EXISTS is_visible BOOLEAN DEFAULT true`},
		// PRUNED (REQ-094, 2026-09-01): hide_duplicate_lists — a one-time
		// cosmetic hide of 8 named lists, already applied: prod has 0 of those
		// 8 rows with is_visible = true. The UPDATE re-runs unconditionally
		// (no WHERE is_visible), so it takes row locks on mailing_lists and
		// fires trigger_update_list_counts on every boot, and was cancelled at
		// 5s on 2026-09-01.

		// Fast O(1) subscriber count trigger — replaces the old O(n) COUNT(*) trigger.
		// Moved here from the runtime goroutine in NewMailingService so schema
		// mutations go through the startup migration system, not background DDL.
		{"create_fast_list_counts_fn", `
			CREATE OR REPLACE FUNCTION update_list_counts_fast() RETURNS TRIGGER AS $$
			BEGIN
				IF TG_OP = 'INSERT' THEN
					UPDATE mailing_lists SET subscriber_count = subscriber_count + 1,
						active_count = CASE WHEN NEW.status = 'confirmed' THEN active_count + 1 ELSE active_count END,
						updated_at = NOW() WHERE id = NEW.list_id;
				ELSIF TG_OP = 'DELETE' THEN
					UPDATE mailing_lists SET subscriber_count = GREATEST(subscriber_count - 1, 0),
						active_count = CASE WHEN OLD.status = 'confirmed' THEN GREATEST(active_count - 1, 0) ELSE active_count END,
						updated_at = NOW() WHERE id = OLD.list_id;
				ELSIF TG_OP = 'UPDATE' AND OLD.status != NEW.status THEN
					UPDATE mailing_lists SET
						active_count = active_count
							+ CASE WHEN NEW.status = 'confirmed' THEN 1 ELSE 0 END
							- CASE WHEN OLD.status = 'confirmed' THEN 1 ELSE 0 END,
						updated_at = NOW() WHERE id = NEW.list_id;
				END IF;
				RETURN NULL;
			END;
			$$ LANGUAGE plpgsql`},
		{"create_fast_list_counts_trigger", `
			DO $$ BEGIN
				IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trigger_update_list_counts') THEN
					CREATE TRIGGER trigger_update_list_counts
						AFTER INSERT OR UPDATE OR DELETE ON mailing_subscribers
						FOR EACH ROW EXECUTE FUNCTION update_list_counts_fast();
				END IF;
			END $$`},
		// PRUNED (REQ-094, 2026-09-01): drop_old_list_counts_fn — impossible for
		// this connection. `update_list_counts()` is owned by `apex_admin`, the
		// app connects as `ignite`, and DROP FUNCTION requires ownership: boot
		// log `ERROR pq: must be owner of function update_list_counts`. It is
		// also inert — trigger_update_list_counts already executes
		// update_list_counts_fast() (pg_get_triggerdef, 2026-09-01) — so the old
		// function is an orphan, not a live O(n) trigger. Dropping it is an
		// apex_admin task (runAdminMigrations, which no-ops in prod).

		{"add_subscriber_isp_col", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS isp VARCHAR(20) DEFAULT ''`},
		{"idx_subscriber_isp", `CREATE INDEX IF NOT EXISTS idx_subscribers_isp ON mailing_subscribers(isp) WHERE isp != ''`},
		{"add_subscriber_bot_cols", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS is_bot BOOLEAN NOT NULL DEFAULT false; ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS bot_detected_at TIMESTAMPTZ`},
		{"idx_subscriber_is_bot", `CREATE INDEX IF NOT EXISTS idx_subscribers_is_bot ON mailing_subscribers(is_bot) WHERE is_bot = true`},

		// Bot-backstop migrations (Apr 2026): every audience-selection query
		// now carries AND is_bot = false (pmta_campaign_planner.go,
		// campaign_builder_send_async.go, mailing_sending.go,
		// handlers_pmta_campaign.go, worker/campaign_processor.go,
		// segmentation/query_builder.go, mailing_segments.BuildSegmentWhereClause).
		// These three migrations clean up state that was populated before
		// the filters were in place. All three are idempotent and bounded
		// by the partial index idx_subscribers_is_bot so they stay inside
		// the 5s startup statement_timeout.
		//
		// 1) Unsubscribe honeypot-flagged bots as a final backstop even if
		//    some new selection site is added later without the filter.
		{"bot_backstop_unsubscribe", `
			UPDATE mailing_subscribers
			SET status = 'unsubscribed', updated_at = NOW()
			WHERE is_bot = true
			  AND status IN ('active','confirmed')
		`},
		// 2) Purge bots from already-materialised segment members. Segments
		//    re-materialise nightly via segment_materializer.go which now
		//    excludes bots at the BuildSegmentWhereClause layer, so this
		//    is just a one-time cleanup of state accumulated before the
		//    filter existed.
		// PRUNED (REQ-094, 2026-09-01): bot_backstop_purge_segment_members —
		// a DELETE joining the ~47M-row mailing_segment_members to the 18.4M-row
		// mailing_subscribers with no bounding predicate. Cancelled at 5s every
		// boot since it shipped, so the "one-time cleanup" has never run once
		// (prod still has matching rows). The comment above is the disposition:
		// BuildSegmentWhereClause already excludes bots at materialisation, so
		// the residue drains as segments rebuild. A bounded sweep, if wanted,
		// belongs in segment_cleanup.go with that worker's own budget.
		// 3) Zero out lingering inflated score_local values on SDS rows for
		//    bots. RecomputeSDSScoreLocal will continue to write 0 for bots
		//    on every future engagement event, but historical scores need
		//    to be explicitly cleared or the planner's ORDER BY
		//    sds.score_local DESC will keep picking them until something
		//    else triggers a recompute on that (subscriber, domain) pair.
		// PRUNED (REQ-094, 2026-09-01): bot_backstop_reset_score_local — same
		// shape, same evidence: an unbounded join across mailing_subscriber_
		// domain_state and the 18.4M-row subscriber heap, cancelled at 5s on
		// every boot. RecomputeSDSScoreLocal (the comment above) is the live
		// mechanism; this fill never ran.

		{"add_subscriber_eo_validated_at", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS eo_validated_at TIMESTAMPTZ`},

		{"sync_bounced_to_global_supp", `
			INSERT INTO mailing_global_suppressions (id, organization_id, email, md5_hash, reason, source, created_at)
			SELECT gen_random_uuid(), s.organization_id, s.email, MD5(LOWER(TRIM(s.email))), 'hard_bounce', 'status_sync', NOW()
			FROM mailing_subscribers s
			WHERE s.status = 'bounced'
			AND NOT EXISTS (
				SELECT 1 FROM mailing_global_suppressions g
				WHERE g.organization_id = s.organization_id AND g.md5_hash = MD5(LOWER(TRIM(s.email)))
			)
			ON CONFLICT (organization_id, md5_hash) DO NOTHING
		`},
		{"sync_complained_to_global_supp", `
			INSERT INTO mailing_global_suppressions (id, organization_id, email, md5_hash, reason, source, created_at)
			SELECT gen_random_uuid(), s.organization_id, s.email, MD5(LOWER(TRIM(s.email))), 'complaint', 'status_sync', NOW()
			FROM mailing_subscribers s
			WHERE s.status = 'complained'
			AND NOT EXISTS (
				SELECT 1 FROM mailing_global_suppressions g
				WHERE g.organization_id = s.organization_id AND g.md5_hash = MD5(LOWER(TRIM(s.email)))
			)
			ON CONFLICT (organization_id, md5_hash) DO NOTHING
		`},
		// PRUNED (REQ-094, 2026-09-01): sync_bot_clickers_to_global_supp — three
		// correlated subqueries against the partitioned mailing_tracking_events
		// for every one of the 18.4M subscriber rows. Cancelled at 5s on every
		// boot, so it has never suppressed anyone. Keeping it is also a
		// correctness hazard, not just a cost: it writes GLOBAL suppressions
		// from a machine-open heuristic, and the standing doctrine is that the
		// scanner verdict never defines or gates an audience (CLAUDE.md §6).
		// Any revival needs an explicit operator decision and a bounded worker.

		{"startup_warmup_limits_10k", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 10000 WHERE warmup_daily_limit < 10000 AND status IN ('active', 'warmup')`},
		{"drop_ip_status_check", `ALTER TABLE mailing_ip_addresses DROP CONSTRAINT IF EXISTS mailing_ip_addresses_status_check`},
		{"startup_mta1_cold", `UPDATE mailing_ip_addresses SET status = 'cold', warmup_stage = 'paused' WHERE (hostname LIKE 'mta1%.mail.projectjarvis.io' OR ip_address::text LIKE '15.204.22.176%') AND status != 'cold'`},

		{"create_offer_verticals", `CREATE TABLE IF NOT EXISTS mailing_offer_verticals (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			name VARCHAR(255) NOT NULL,
			description TEXT DEFAULT '',
			sort_order INT DEFAULT 0,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"idx_offer_verticals_org_name", `CREATE UNIQUE INDEX IF NOT EXISTS idx_offer_verticals_org_name ON mailing_offer_verticals(organization_id, name)`},

		{"create_offers", `CREATE TABLE IF NOT EXISTS mailing_offers (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			vertical_id UUID REFERENCES mailing_offer_verticals(id) ON DELETE SET NULL,
			brand_name VARCHAR(255) DEFAULT '',
			name VARCHAR(255) NOT NULL,
			description TEXT DEFAULT '',
			everflow_offer_id VARCHAR(50) DEFAULT '',
			everflow_creative_id VARCHAR(50) DEFAULT '',
			tracking_link_template TEXT DEFAULT '',
			optizmo_link TEXT DEFAULT '',
			web_property VARCHAR(50) DEFAULT '',
			landing_page_slug VARCHAR(255) DEFAULT '',
			landing_page_url TEXT DEFAULT '',
			landing_page_html TEXT DEFAULT '',
			original_html_creative TEXT DEFAULT '',
			payout DECIMAL(10,2) DEFAULT 0,
			payout_type VARCHAR(20) DEFAULT '',
			optizmo_status VARCHAR(20) DEFAULT 'not_scrubbed',
			optizmo_last_scrubbed_at TIMESTAMPTZ,
			status VARCHAR(20) DEFAULT 'draft',
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"ensure_offers_vertical_id", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS vertical_id UUID`},
		{"ensure_offers_brand_name", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS brand_name VARCHAR(255) DEFAULT ''`},
		{"ensure_offers_description", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS description TEXT DEFAULT ''`},
		{"ensure_offers_ef_offer_id", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS everflow_offer_id VARCHAR(50) DEFAULT ''`},
		{"ensure_offers_ef_creative_id", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS everflow_creative_id VARCHAR(50) DEFAULT ''`},
		{"ensure_offers_tracking_link", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS tracking_link_template TEXT DEFAULT ''`},
		{"ensure_offers_optizmo_link", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS optizmo_link TEXT DEFAULT ''`},
		{"ensure_offers_web_property", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS web_property VARCHAR(50) DEFAULT ''`},
		{"ensure_offers_lp_slug", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS landing_page_slug VARCHAR(255) DEFAULT ''`},
		{"ensure_offers_lp_url", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS landing_page_url TEXT DEFAULT ''`},
		{"ensure_offers_lp_html", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS landing_page_html TEXT DEFAULT ''`},
		{"ensure_offers_orig_html", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS original_html_creative TEXT DEFAULT ''`},
		{"ensure_offers_payout", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS payout DECIMAL(10,2) DEFAULT 0`},
		{"ensure_offers_payout_type", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS payout_type VARCHAR(20) DEFAULT ''`},
		{"ensure_offers_optizmo_status", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS optizmo_status VARCHAR(20) DEFAULT 'not_scrubbed'`},
		{"ensure_offers_optizmo_scrubbed", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS optizmo_last_scrubbed_at TIMESTAMPTZ`},
		{"ensure_offers_status", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS status VARCHAR(20) DEFAULT 'draft'`},
		{"idx_offers_org", `CREATE INDEX IF NOT EXISTS idx_offers_org ON mailing_offers(organization_id)`},
		{"idx_offers_vertical", `CREATE INDEX IF NOT EXISTS idx_offers_vertical ON mailing_offers(vertical_id)`},
		{"idx_offers_status", `CREATE INDEX IF NOT EXISTS idx_offers_status ON mailing_offers(status)`},

		{"create_offer_subject_lines", `CREATE TABLE IF NOT EXISTS mailing_offer_subject_lines (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			subject_line TEXT NOT NULL,
			status VARCHAR(20) DEFAULT 'draft',
			performance_score DECIMAL(5,2) DEFAULT 0,
			total_sends INT DEFAULT 0,
			total_opens INT DEFAULT 0,
			open_rate DECIMAL(5,4) DEFAULT 0,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"idx_offer_subjects_offer", `CREATE INDEX IF NOT EXISTS idx_offer_subjects_offer ON mailing_offer_subject_lines(offer_id)`},

		{"create_offer_from_names", `CREATE TABLE IF NOT EXISTS mailing_offer_from_names (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			from_name VARCHAR(255) NOT NULL,
			status VARCHAR(20) DEFAULT 'draft',
			performance_score DECIMAL(5,2) DEFAULT 0,
			total_sends INT DEFAULT 0,
			total_opens INT DEFAULT 0,
			complaint_rate DECIMAL(5,4) DEFAULT 0,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"idx_offer_from_names_offer", `CREATE INDEX IF NOT EXISTS idx_offer_from_names_offer ON mailing_offer_from_names(offer_id)`},

		{"create_offer_creatives", `CREATE TABLE IF NOT EXISTS mailing_offer_creatives (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			version INT DEFAULT 1,
			html_content TEXT NOT NULL DEFAULT '',
			subject_line_id UUID REFERENCES mailing_offer_subject_lines(id) ON DELETE SET NULL,
			from_name_id UUID REFERENCES mailing_offer_from_names(id) ON DELETE SET NULL,
			status VARCHAR(20) DEFAULT 'generated',
			approval_notes TEXT DEFAULT '',
			total_sends INT DEFAULT 0,
			total_clicks INT DEFAULT 0,
			total_opens INT DEFAULT 0,
			total_conversions INT DEFAULT 0,
			click_rate DECIMAL(5,4) DEFAULT 0,
			open_rate DECIMAL(5,4) DEFAULT 0,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"idx_offer_creatives_offer", `CREATE INDEX IF NOT EXISTS idx_offer_creatives_offer ON mailing_offer_creatives(offer_id)`},

		{"create_offer_suppressions", `CREATE TABLE IF NOT EXISTS mailing_offer_suppressions (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			subscriber_id UUID NOT NULL,
			email_hash VARCHAR(32) DEFAULT '',
			reason VARCHAR(50) DEFAULT '',
			source VARCHAR(50) DEFAULT '',
			everflow_conversion_id VARCHAR(255) DEFAULT '',
			suppressed_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"idx_offer_suppressions_offer_sub", `CREATE UNIQUE INDEX IF NOT EXISTS idx_offer_suppressions_offer_sub ON mailing_offer_suppressions(offer_id, subscriber_id)`},
		{"idx_offer_suppressions_hash", `CREATE INDEX IF NOT EXISTS idx_offer_suppressions_hash ON mailing_offer_suppressions(offer_id, email_hash)`},

		{"create_offer_deployments", `CREATE TABLE IF NOT EXISTS mailing_offer_deployments (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			campaign_id UUID,
			creative_id UUID,
			subject_line_id UUID,
			from_name_id UUID,
			audience_list_ids JSONB DEFAULT '[]',
			deployed_at TIMESTAMPTZ DEFAULT NOW(),
			total_sent INT DEFAULT 0,
			total_conversions INT DEFAULT 0,
			revenue DECIMAL(12,2) DEFAULT 0
		)`},
		{"idx_offer_deployments_offer", `CREATE INDEX IF NOT EXISTS idx_offer_deployments_offer ON mailing_offer_deployments(offer_id)`},

		{"create_optizmo_scrub_jobs", `CREATE TABLE IF NOT EXISTS mailing_optizmo_scrub_jobs (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			audience_file_path TEXT DEFAULT '',
			audience_count INT DEFAULT 0,
			result_file_path TEXT DEFAULT '',
			suppressed_count INT DEFAULT 0,
			status VARCHAR(20) DEFAULT 'pending',
			error_message TEXT DEFAULT '',
			requested_at TIMESTAMPTZ DEFAULT NOW(),
			started_at TIMESTAMPTZ,
			completed_at TIMESTAMPTZ
		)`},
		{"idx_optizmo_scrub_jobs_offer", `CREATE INDEX IF NOT EXISTS idx_optizmo_scrub_jobs_offer ON mailing_optizmo_scrub_jobs(offer_id)`},
		{"add_scrub_jobs_file_count", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS file_count INT DEFAULT 0`},
		{"add_scrub_jobs_valid_md5_count", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS valid_md5_count INT DEFAULT 0`},
		{"add_scrub_jobs_non_md5_count", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS non_md5_count INT DEFAULT 0`},
		{"add_scrub_jobs_scrub_type", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS scrub_type VARCHAR(20) DEFAULT 'manual'`},
		{"add_scrub_jobs_progress", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS progress_pct INT DEFAULT 0`},
		{"add_scrub_jobs_progress_msg", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS progress_message TEXT DEFAULT ''`},
		{"add_scrub_jobs_s3_hash_key", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS s3_hash_key TEXT DEFAULT ''`},
		{"add_scrub_jobs_s3_bloom_key", `ALTER TABLE mailing_optizmo_scrub_jobs ADD COLUMN IF NOT EXISTS s3_bloom_key TEXT DEFAULT ''`},

		{"add_offers_suppression_sync_enabled", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS suppression_sync_enabled BOOLEAN DEFAULT FALSE`},
		{"add_offers_last_sync_at", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS last_suppression_sync_at TIMESTAMPTZ`},
		{"add_offers_last_sync_error", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS last_suppression_sync_error TEXT DEFAULT ''`},
		{"idx_offers_sync_enabled", `CREATE INDEX IF NOT EXISTS idx_offers_sync_enabled ON mailing_offers(suppression_sync_enabled) WHERE suppression_sync_enabled = TRUE`},

		{"add_campaign_queue_offer_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS offer_id UUID`},
		{"add_campaign_queue_creative_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS creative_id UUID`},
		{"add_campaign_queue_subject_line_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS subject_line_id UUID`},
		{"add_campaign_queue_from_name_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS from_name_id UUID`},

		{"add_tracking_events_offer_id", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS offer_id UUID`},
		{"add_tracking_events_creative_id", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS creative_id UUID`},
		{"add_tracking_events_subject_line_id", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS subject_line_id UUID`},
		{"add_tracking_events_from_name_id", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS from_name_id UUID`},

		{"add_campaigns_offer_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS offer_id UUID`},

		// Attribution-stamping dim tables (Offer Alignment PART A, 2026-07-07).
		// The companion mailing_campaigns columns (offer_key/creative_id/
		// subject_line_id/attribution_source) live in criticalSendPathDDL —
		// enqueue + sent-event SQL references them before workers start. These
		// dims are only written by the deploy-time stampCampaignAttribution,
		// which is log-and-continue, so the background slice is safe for them.
		// Deliberately NOT reusing mailing_offer_subject_lines/_creatives:
		// their offer_id is a NOT NULL FK, which breaks when the offer is
		// unresolvable, and they are the offer-center authoring pool with a
		// different lifecycle.
		{"create_creative_identities", `CREATE TABLE IF NOT EXISTS mailing_creative_identities (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			content_md5 TEXT NOT NULL,
			offer_key TEXT,
			subject TEXT,
			from_name TEXT,
			first_seen_at TIMESTAMPTZ DEFAULT NOW(),
			last_used_at TIMESTAMPTZ DEFAULT NOW(),
			campaign_count INT DEFAULT 1,
			sample_campaign_id UUID
		)`},
		{"uq_creative_identities_org_md5", `CREATE UNIQUE INDEX IF NOT EXISTS uq_creative_identities_org_md5 ON mailing_creative_identities(organization_id, content_md5)`},
		{"create_subject_identities", `CREATE TABLE IF NOT EXISTS mailing_subject_identities (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			subject_md5 TEXT NOT NULL,
			subject TEXT NOT NULL,
			first_seen_at TIMESTAMPTZ DEFAULT NOW(),
			last_used_at TIMESTAMPTZ DEFAULT NOW(),
			campaign_count INT DEFAULT 1
		)`},
		{"uq_subject_identities_org_md5", `CREATE UNIQUE INDEX IF NOT EXISTS uq_subject_identities_org_md5 ON mailing_subject_identities(organization_id, subject_md5)`},

		// Audience unification Phase 1 (2026-08-04) — app-owned companion
		// tables (apex_admin owns mailing_campaigns; never ALTER it). Both are
		// written log-and-continue OUTSIDE the deploy TX (campaign_audience_links.go,
		// campaign_tags.go), so the background slice is safe: a boot where the
		// DDL hasn't landed yet only logs failed link/tag inserts, never blocks
		// a stage or deploy. Tiny DDL — comfortably inside the 5s budget.
		{"create_campaign_audiences", `CREATE TABLE IF NOT EXISTS mailing_campaign_audiences (
			campaign_id UUID NOT NULL,
			segment_id UUID NOT NULL,
			role TEXT NOT NULL CHECK (role IN ('include','exclude')),
			created_at TIMESTAMPTZ DEFAULT NOW(),
			PRIMARY KEY (campaign_id, segment_id, role)
		)`},
		{"idx_campaign_audiences_segment", `CREATE INDEX IF NOT EXISTS idx_campaign_audiences_segment ON mailing_campaign_audiences(segment_id)`},
		{"create_campaign_tags", `CREATE TABLE IF NOT EXISTS mailing_campaign_tags (
			campaign_id UUID NOT NULL,
			tag TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'auto',
			created_at TIMESTAMPTZ DEFAULT NOW(),
			PRIMARY KEY (campaign_id, tag)
		)`},
		{"idx_campaign_tags_tag", `CREATE INDEX IF NOT EXISTS idx_campaign_tags_tag ON mailing_campaign_tags(tag)`},

		// Offer Alignment matrix snapshot (PART B, 2026-07-07). READ-path
		// materialisation refreshed by RefreshOfferAlignmentSnapshot
		// (internal/api/offer_alignment_snapshot.go) — deliberately in the
		// background slice, NOT criticalSendPathDDL: no send-path code
		// references it, and the worker's first refresh only starts 90s after
		// boot. Raw counters only; every rate derives at read time.
		{"create_offer_alignment_snapshot", `CREATE TABLE IF NOT EXISTS mailing_offer_alignment_snapshot (
			organization_id UUID NOT NULL,
			window_days INT NOT NULL,
			offer_key TEXT NOT NULL,
			offer_name TEXT NOT NULL DEFAULT '',
			isp TEXT NOT NULL,
			delivered BIGINT NOT NULL DEFAULT 0,
			hard BIGINT NOT NULL DEFAULT 0,
			soft BIGINT NOT NULL DEFAULT 0,
			reputation_block BIGINT NOT NULL DEFAULT 0,
			deferred BIGINT NOT NULL DEFAULT 0,
			human_clicks BIGINT NOT NULL DEFAULT 0,
			clickers BIGINT NOT NULL DEFAULT 0,
			pg_sent BIGINT NOT NULL DEFAULT 0,
			conversions BIGINT NOT NULL DEFAULT 0,
			revenue NUMERIC NOT NULL DEFAULT 0,
			stamped_campaigns INT NOT NULL DEFAULT 0,
			inferred_campaigns INT NOT NULL DEFAULT 0,
			badge TEXT NOT NULL DEFAULT '',
			badge_reason TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL DEFAULT '',
			sample_ok BOOLEAN NOT NULL DEFAULT FALSE,
			refreshed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (organization_id, window_days, offer_key, isp)
		)`},
		// Lake-sourced navigational click metrics (operator 2026-08-01, non-CPM
		// performance funnel). Separate from clickers/human_clicks above, which
		// are PG-sourced and verdict-gated — see offerAlignmentSnapRow. Cheap
		// ADD COLUMN with a constant default (PG 11+ rewrites no rows), so it
		// fits the 5s startup-migration budget on a table of a few hundred rows.
		{"add_offer_alignment_lake_clickers", `ALTER TABLE mailing_offer_alignment_snapshot
			ADD COLUMN IF NOT EXISTS lake_clickers BIGINT NOT NULL DEFAULT 0`},
		{"add_offer_alignment_lake_clicks", `ALTER TABLE mailing_offer_alignment_snapshot
			ADD COLUMN IF NOT EXISTS lake_clicks BIGINT NOT NULL DEFAULT 0`},
		// revenue_known: false ⇒ the Conversions tab shows — for an offer with
		// no posted payout and no rate on file, never $0.00.
		{"add_offer_alignment_revenue_known", `ALTER TABLE mailing_offer_alignment_snapshot
			ADD COLUMN IF NOT EXISTS revenue_known BOOLEAN NOT NULL DEFAULT TRUE`},
		// Human money clicks per campaign × subscriber × ISP × Denver day: the
		// rollup behind the Conversions tab (refreshOfferAlignmentClicks). The
		// primary key's campaign prefix serves its reads.
		{"create_offer_alignment_clicks", `CREATE TABLE IF NOT EXISTS mailing_offer_alignment_clicks (
			organization_id UUID NOT NULL,
			campaign_id UUID NOT NULL,
			subscriber_id UUID NOT NULL,
			isp TEXT NOT NULL,
			local_dt DATE NOT NULL,
			clicks BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (organization_id, campaign_id, subscriber_id, isp, local_dt)
		)`},

		// =====================================================================
		// Phase 6: Two-PMTA Multi-Server Infrastructure
		// =====================================================================

		// Step 6.1: Add pool_prefix column for ISP-aware pool routing
		{"add_pool_prefix_col", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS pool_prefix TEXT DEFAULT ''`},

		// Step 6.2: Seed PMTA servers
		{"seed_pmta_server_a", `INSERT INTO mailing_pmta_servers (id, organization_id, name, host, smtp_port, mgmt_port, mgmt_api_key, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'PMTA Server A (OVH Original)', '15.204.101.125', 587, 19000, '', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_pmta_servers WHERE host = '15.204.101.125')`},
		{"seed_pmta_server_b", `INSERT INTO mailing_pmta_servers (id, organization_id, name, host, smtp_port, mgmt_port, mgmt_api_key, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'PMTA Server B (OVH New)', '15.204.107.107', 587, 19000, '', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_pmta_servers WHERE host = '15.204.107.107')`},

		// Step 6.3: Seed ISP sub-pools (10 ISPs x 4 brands = 40 pools).
		// AOL is a separate pool from Yahoo — see internal/pkg/isp/isp.go for rationale.
		{"seed_pool_db_gmail", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-gmail-pool', 'DiscountBlog Gmail ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-gmail-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_yahoo", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-yahoo-pool', 'DiscountBlog Yahoo ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_aol", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-aol-pool', 'DiscountBlog AOL ISP pool — separate from Yahoo for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-aol-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_msft", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-msft-pool', 'DiscountBlog Microsoft ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-msft-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_apple", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-apple-pool', 'DiscountBlog Apple ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-apple-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_comcast", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-comcast-pool', 'DiscountBlog Comcast ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-comcast-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_att", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-att-pool', 'DiscountBlog ATT ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-att-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_sbcglobal", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-sbcglobal-pool', 'DiscountBlog SBC Global/BellSouth ISP pool — separate from ATT for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-sbcglobal-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_cox", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-cox-pool', 'DiscountBlog Cox ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-cox-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_charter", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-charter-pool', 'DiscountBlog Charter ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-charter-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_db_general", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'db-general-pool', 'DiscountBlog General ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'db-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_gmail", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-gmail-pool', 'QuizFiesta Gmail ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-gmail-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_yahoo", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-yahoo-pool', 'QuizFiesta Yahoo ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_aol", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-aol-pool', 'QuizFiesta AOL ISP pool — separate from Yahoo for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-aol-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_msft", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-msft-pool', 'QuizFiesta Microsoft ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-msft-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_apple", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-apple-pool', 'QuizFiesta Apple ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-apple-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_comcast", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-comcast-pool', 'QuizFiesta Comcast ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-comcast-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_att", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-att-pool', 'QuizFiesta ATT ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-att-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_sbcglobal", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-sbcglobal-pool', 'QuizFiesta SBC Global/BellSouth ISP pool — separate from ATT for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-sbcglobal-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_cox", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-cox-pool', 'QuizFiesta Cox ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-cox-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_charter", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-charter-pool', 'QuizFiesta Charter ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-charter-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_qf_general", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'qf-general-pool', 'QuizFiesta General ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'qf-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_gmail", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-gmail-pool', 'HistoryThinking Gmail ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-gmail-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_yahoo", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-yahoo-pool', 'HistoryThinking Yahoo ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_aol", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-aol-pool', 'HistoryThinking AOL ISP pool — separate from Yahoo for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-aol-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_msft", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-msft-pool', 'HistoryThinking Microsoft ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-msft-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_apple", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-apple-pool', 'HistoryThinking Apple ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-apple-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_comcast", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-comcast-pool', 'HistoryThinking Comcast ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-comcast-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_att", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-att-pool', 'HistoryThinking ATT ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-att-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_sbcglobal", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-sbcglobal-pool', 'HistoryThinking SBC Global/BellSouth ISP pool — separate from ATT for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-sbcglobal-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_cox", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-cox-pool', 'HistoryThinking Cox ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-cox-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_charter", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-charter-pool', 'HistoryThinking Charter ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-charter-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_ht_general", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'ht-general-pool', 'HistoryThinking General ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ht-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_gmail", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-gmail-pool', 'MyOwnHealth Gmail ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-gmail-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_yahoo", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-yahoo-pool', 'MyOwnHealth Yahoo ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_aol", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-aol-pool', 'MyOwnHealth AOL ISP pool — separate from Yahoo for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-aol-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_msft", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-msft-pool', 'MyOwnHealth Microsoft ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-msft-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_apple", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-apple-pool', 'MyOwnHealth Apple ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-apple-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_comcast", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-comcast-pool', 'MyOwnHealth Comcast ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-comcast-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_att", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-att-pool', 'MyOwnHealth ATT ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-att-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_sbcglobal", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-sbcglobal-pool', 'MyOwnHealth SBC Global/BellSouth ISP pool — separate from ATT for independent reputation tracking', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-sbcglobal-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_cox", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-cox-pool', 'MyOwnHealth Cox ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-cox-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_charter", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-charter-pool', 'MyOwnHealth Charter ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-charter-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"seed_pool_mh_general", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at) SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'mh-general-pool', 'MyOwnHealth General ISP pool', 'dedicated', 'active', NOW(), NOW() WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'mh-general-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},

		// Step 6.4: Pause mta1 (.176) which is SBL-listed
		{"phase6_pause_mta1", `UPDATE mailing_ip_addresses SET status = 'paused', updated_at = NOW() WHERE ip_address = '15.204.22.176'::inet AND status NOT IN ('paused', 'cold')`},

		// Step 6.4b: Seed /28 warm IPs into ISP sub-pools and all /25 IPs
		{"phase6_seed_all_ips", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
    server_id_val UUID;
    vmta_num INT;
    ip_octet INT;
    ip_text TEXT;
    full_hostname TEXT;
    i INT;
BEGIN
    -- /28 warm IPs: reassign from warmup-pool to ISP sub-pools
    FOR rec IN
        SELECT * FROM (VALUES
            ('15.204.22.177', 'mta-a-shrd1.mail.em.discountblog.com', 'db-gmail-pool', '15.204.101.125'),
            ('15.204.22.178', 'mta-a-shrd2.mail.em.discountblog.com', 'db-yahoo-pool', '15.204.101.125'),
            ('15.204.22.179', 'mta-a-shrd3.mail.em.discountblog.com', 'qf-gmail-pool', '15.204.101.125'),
            ('15.204.22.180', 'mta-a-shrd4.mail.em.discountblog.com', 'qf-yahoo-pool', '15.204.101.125'),
            ('15.204.22.181', 'mta-a-shrd5.mail.em.discountblog.com', 'db-msft-pool', '15.204.101.125'),
            ('15.204.22.182', 'mta-a-shrd6.mail.em.discountblog.com', 'qf-msft-pool', '15.204.101.125'),
            ('15.204.22.183', 'mta-a-shrd7.mail.em.discountblog.com', 'db-apple-pool', '15.204.101.125'),
            ('15.204.22.184', 'mta-a-shrd8.mail.em.discountblog.com', 'qf-apple-pool', '15.204.101.125'),
            ('15.204.22.185', 'mta-a-shrd9.mail.em.quizfiesta.com', 'db-comcast-pool', '15.204.101.125'),
            ('15.204.22.186', 'mta-a-shrd10.mail.em.quizfiesta.com', 'qf-comcast-pool', '15.204.101.125'),
            ('15.204.22.187', 'mta-a-shrd11.mail.em.quizfiesta.com', 'db-att-pool', '15.204.101.125'),
            ('15.204.22.188', 'mta-a-shrd12.mail.em.quizfiesta.com', 'qf-att-pool', '15.204.101.125'),
            ('15.204.22.189', 'mta-a-shrd13.mail.em.quizfiesta.com', 'db-cox-pool', '15.204.101.125'),
            ('15.204.22.190', 'mta-a-shrd14.mail.em.quizfiesta.com', 'qf-charter-pool', '15.204.101.125'),
            ('15.204.22.191', 'mta-a-shrd15.mail.em.quizfiesta.com', 'db-general-pool', '15.204.101.125')
        ) AS t(ip_addr, hostname, pool_name, server_host)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        SELECT id INTO server_id_val FROM mailing_pmta_servers WHERE host = rec.server_host;
        INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, status, pool_id, pmta_server_id,
            warmup_stage, warmup_day, warmup_daily_limit, warmup_started_at, hosting_provider, acquisition_type,
            cidr_block, rdns_verified, reputation_score, created_at, updated_at)
        VALUES (gen_random_uuid(), org_id, rec.ip_addr::inet, rec.hostname, 'warmup', pool_id_val, server_id_val,
            'warming', 1, 10000, NOW(), 'OVH', 'purchased', '15.204.22.176/28', true, 50.0, NOW(), NOW())
        ON CONFLICT (ip_address) DO UPDATE SET
            pool_id = pool_id_val, pmta_server_id = server_id_val, hostname = rec.hostname,
            status = CASE WHEN mailing_ip_addresses.status = 'paused' THEN 'paused' ELSE 'warmup' END,
            warmup_started_at = COALESCE(mailing_ip_addresses.warmup_started_at, NOW()), updated_at = NOW();
    END LOOP;

    -- /25 IPs: algorithmically generated from canonical block definitions
    -- (start_octet, count, prefix, isp_code, pool_suffix, mail_domain, server_host, cidr, vmta_start_num)
    FOR rec IN
        SELECT * FROM (VALUES
            (0,7,'db','gm','gmail','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (7,7,'db','yh','yahoo','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (14,7,'db','ms','msft','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (21,6,'db','ap','apple','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (27,6,'db','cc','comcast','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (33,6,'db','at','att','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (39,6,'db','cx','cox','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (45,6,'db','ch','charter','em.discountblog.com','15.204.101.125','144.225.178.0/25',1),
            (51,5,'db','gn','general','em.discountblog.com','15.204.101.125','144.225.178.0/25',2),
            (64,7,'qf','gm','gmail','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (71,7,'qf','yh','yahoo','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (78,7,'qf','ms','msft','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (85,6,'qf','ap','apple','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (91,6,'qf','cc','comcast','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (97,6,'qf','at','att','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (103,7,'qf','cx','cox','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',1),
            (110,5,'qf','ch','charter','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',2),
            (115,6,'qf','gn','general','em.quizfiesta.com','15.204.101.125','144.225.178.0/25',1),
            (128,8,'ht','gm','gmail','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (136,8,'ht','yh','yahoo','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (144,8,'ht','ms','msft','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (152,7,'ht','ap','apple','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (159,7,'ht','cc','comcast','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (166,7,'ht','at','att','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (173,7,'ht','cx','cox','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (180,6,'ht','ch','charter','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (186,6,'ht','gn','general','em.historythinking.com','15.204.107.107','144.225.178.128/25',1),
            (192,8,'mh','gm','gmail','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (200,8,'mh','yh','yahoo','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (208,8,'mh','ms','msft','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (216,7,'mh','ap','apple','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (223,7,'mh','cc','comcast','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (230,7,'mh','at','att','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (237,7,'mh','cx','cox','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (244,6,'mh','ch','charter','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1),
            (250,6,'mh','gn','general','em.myownhealth.net','15.204.107.107','144.225.178.128/25',1)
        ) AS t(start_octet, ip_count, prefix, isp_code, pool_suffix, mail_domain, server_host, cidr, vmta_start)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools
            WHERE name = rec.prefix || '-' || rec.pool_suffix || '-pool' AND organization_id = org_id;
        SELECT id INTO server_id_val FROM mailing_pmta_servers WHERE host = rec.server_host;
        vmta_num := rec.vmta_start;
        FOR i IN 0..rec.ip_count-1 LOOP
            ip_octet := rec.start_octet + i;
            ip_text := '144.225.178.' || ip_octet;
            full_hostname := 'mta-' || rec.prefix || '-' || rec.isp_code || vmta_num || '.mail.' || rec.mail_domain;
            INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, status, pool_id, pmta_server_id,
                warmup_stage, warmup_day, warmup_daily_limit, warmup_started_at, hosting_provider, acquisition_type,
                cidr_block, rdns_verified, created_at, updated_at)
            VALUES (gen_random_uuid(), org_id, ip_text::inet, full_hostname, 'warmup', pool_id_val, server_id_val,
                'warming', 1, 50, NOW(), 'ovh', 'leased', rec.cidr, false, NOW(), NOW())
            ON CONFLICT (ip_address) DO UPDATE SET
                pool_id = pool_id_val, pmta_server_id = server_id_val, hostname = full_hostname,
                warmup_started_at = COALESCE(mailing_ip_addresses.warmup_started_at, NOW()), updated_at = NOW();
            vmta_num := vmta_num + 1;
        END LOOP;
    END LOOP;
END $$`},

		// Step 6.5: Update sending profiles for multi-PMTA
		{"phase6_ht_mh_to_server_b", `UPDATE mailing_sending_profiles SET smtp_host = '15.204.107.107', api_endpoint = 'http://15.204.107.107:19099', updated_at = NOW() WHERE sending_domain IN ('em.historythinking.com', 'em.myownhealth.net') AND vendor_type = 'pmta' AND smtp_host = '15.204.101.125'`},
		// 2026-05-30: added NOT LIKE 'ses-relay%' guard. The original
		// `NOT LIKE 'shared-%'` clause was intended to skip already-routed
		// warm profiles (ip_pool=shared-a) but had the side effect of
		// catching the SES-relay profile (ip_pool=ses-relay-a) and
		// clobbering its pool_prefix='' back to 'db' on every boot. With
		// pool_prefix='db' the SES profile builds db-<isp>-pool VMTAs
		// and routes via OVH warm IPs instead of the <virtual-mta-pool
		// ses-relay-a> block — silently bypassing the SES relay.
		{"phase6_pool_prefix_db", `UPDATE mailing_sending_profiles SET pool_prefix = 'db' WHERE sending_domain = 'em.discountblog.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix = '') AND COALESCE(ip_pool,'') NOT LIKE 'shared-%' AND COALESCE(ip_pool,'') NOT LIKE 'ses-relay%'`},
		{"phase6_pool_prefix_qf", `UPDATE mailing_sending_profiles SET pool_prefix = 'qf' WHERE sending_domain = 'em.quizfiesta.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix = '') AND COALESCE(ip_pool,'') NOT LIKE 'shared-%'`},
		{"phase6_pool_prefix_ht", `UPDATE mailing_sending_profiles SET pool_prefix = 'ht' WHERE sending_domain = 'em.historythinking.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix = '') AND COALESCE(ip_pool,'') NOT LIKE 'shared-%'`},
		{"phase6_pool_prefix_mh", `UPDATE mailing_sending_profiles SET pool_prefix = 'mh' WHERE sending_domain = 'em.myownhealth.net' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix = '') AND COALESCE(ip_pool,'') NOT LIKE 'shared-%'`},
		{"phase6_ip_pool_db", `UPDATE mailing_sending_profiles SET ip_pool = 'db-gmail-pool' WHERE sending_domain = 'em.discountblog.com' AND vendor_type = 'pmta' AND ip_pool = 'warmup-pool'`},
		{"phase6_ip_pool_qf", `UPDATE mailing_sending_profiles SET ip_pool = 'qf-gmail-pool' WHERE sending_domain = 'em.quizfiesta.com' AND vendor_type = 'pmta' AND ip_pool = 'warmup-pool'`},
		{"phase6_ip_pool_ht", `UPDATE mailing_sending_profiles SET ip_pool = 'ht-gmail-pool' WHERE sending_domain = 'em.historythinking.com' AND vendor_type = 'pmta' AND ip_pool = 'warmup-pool'`},
		{"phase6_ip_pool_mh", `UPDATE mailing_sending_profiles SET ip_pool = 'mh-gmail-pool' WHERE sending_domain = 'em.myownhealth.net' AND vendor_type = 'pmta' AND ip_pool = 'warmup-pool'`},

		// Step 6.6: Seed AOL pools with IPs.
		//
		// For each brand, move the highest-numbered IP from the Yahoo pool into the
		// AOL pool. This is safe because:
		//   1. AOL and Yahoo share MX infrastructure — the IP's reputation carries over.
		//   2. Yahoo pools have 7-8 IPs; losing 1 still leaves ample capacity.
		//   3. AOL volume is much smaller than Yahoo proper.
		//   4. This is idempotent: the WHERE clause only matches IPs still in the Yahoo pool.
		//
		// The query picks MAX(ip_address) from the brand's yahoo pool so it's deterministic
		// across restarts and doesn't depend on a specific IP being present.
		{"seed_aol_ip_db", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    yahoo_pool_id UUID;
    aol_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO yahoo_pool_id FROM mailing_ip_pools WHERE name = 'db-yahoo-pool' AND organization_id = org_id;
    SELECT id INTO aol_pool_id FROM mailing_ip_pools WHERE name = 'db-aol-pool' AND organization_id = org_id;
    IF yahoo_pool_id IS NOT NULL AND aol_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = yahoo_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = aol_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = yahoo_pool_id;
        END IF;
    END IF;
END $$`},
		{"seed_aol_ip_qf", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    yahoo_pool_id UUID;
    aol_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO yahoo_pool_id FROM mailing_ip_pools WHERE name = 'qf-yahoo-pool' AND organization_id = org_id;
    SELECT id INTO aol_pool_id FROM mailing_ip_pools WHERE name = 'qf-aol-pool' AND organization_id = org_id;
    IF yahoo_pool_id IS NOT NULL AND aol_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = yahoo_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = aol_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = yahoo_pool_id;
        END IF;
    END IF;
END $$`},
		{"seed_aol_ip_ht", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    yahoo_pool_id UUID;
    aol_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO yahoo_pool_id FROM mailing_ip_pools WHERE name = 'ht-yahoo-pool' AND organization_id = org_id;
    SELECT id INTO aol_pool_id FROM mailing_ip_pools WHERE name = 'ht-aol-pool' AND organization_id = org_id;
    IF yahoo_pool_id IS NOT NULL AND aol_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = yahoo_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = aol_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = yahoo_pool_id;
        END IF;
    END IF;
END $$`},
		{"seed_aol_ip_mh", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    yahoo_pool_id UUID;
    aol_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO yahoo_pool_id FROM mailing_ip_pools WHERE name = 'mh-yahoo-pool' AND organization_id = org_id;
    SELECT id INTO aol_pool_id FROM mailing_ip_pools WHERE name = 'mh-aol-pool' AND organization_id = org_id;
    IF yahoo_pool_id IS NOT NULL AND aol_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = yahoo_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = aol_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = yahoo_pool_id;
        END IF;
    END IF;
END $$`},

		// Step 6.7: Seed SBC Global/BellSouth pools with IPs.
		//
		// Same pattern as AOL: for each brand, move the highest-numbered IP from the
		// ATT pool into the SBC Global pool. SBC Global/BellSouth shares ATT MX
		// infrastructure, so the IP's reputation carries over.
		{"seed_sbcglobal_ip_db", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    att_pool_id UUID;
    sbc_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO att_pool_id FROM mailing_ip_pools WHERE name = 'db-att-pool' AND organization_id = org_id;
    SELECT id INTO sbc_pool_id FROM mailing_ip_pools WHERE name = 'db-sbcglobal-pool' AND organization_id = org_id;
    IF att_pool_id IS NOT NULL AND sbc_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = att_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = sbc_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = att_pool_id;
        END IF;
    END IF;
END $$`},
		{"seed_sbcglobal_ip_qf", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    att_pool_id UUID;
    sbc_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO att_pool_id FROM mailing_ip_pools WHERE name = 'qf-att-pool' AND organization_id = org_id;
    SELECT id INTO sbc_pool_id FROM mailing_ip_pools WHERE name = 'qf-sbcglobal-pool' AND organization_id = org_id;
    IF att_pool_id IS NOT NULL AND sbc_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = att_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = sbc_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = att_pool_id;
        END IF;
    END IF;
END $$`},
		{"seed_sbcglobal_ip_ht", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    att_pool_id UUID;
    sbc_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO att_pool_id FROM mailing_ip_pools WHERE name = 'ht-att-pool' AND organization_id = org_id;
    SELECT id INTO sbc_pool_id FROM mailing_ip_pools WHERE name = 'ht-sbcglobal-pool' AND organization_id = org_id;
    IF att_pool_id IS NOT NULL AND sbc_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = att_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = sbc_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = att_pool_id;
        END IF;
    END IF;
END $$`},
		{"seed_sbcglobal_ip_mh", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    att_pool_id UUID;
    sbc_pool_id UUID;
    target_ip_id UUID;
BEGIN
    SELECT id INTO att_pool_id FROM mailing_ip_pools WHERE name = 'mh-att-pool' AND organization_id = org_id;
    SELECT id INTO sbc_pool_id FROM mailing_ip_pools WHERE name = 'mh-sbcglobal-pool' AND organization_id = org_id;
    IF att_pool_id IS NOT NULL AND sbc_pool_id IS NOT NULL THEN
        SELECT id INTO target_ip_id FROM mailing_ip_addresses
            WHERE pool_id = att_pool_id AND organization_id = org_id
            ORDER BY ip_address DESC LIMIT 1;
        IF target_ip_id IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = sbc_pool_id, updated_at = NOW()
                WHERE id = target_ip_id AND pool_id = att_pool_id;
        END IF;
    END IF;
END $$`},

		{"drop_subscriber_events_if_stale", `DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'subscriber_events' AND column_name = 'subscriber_id'
			) AND EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_name = 'subscriber_events'
			) THEN
				DROP TABLE subscriber_events CASCADE;
			END IF;
		END $$`},
		{"create_subscriber_events_v2", `CREATE TABLE IF NOT EXISTS subscriber_events (
			id BIGSERIAL PRIMARY KEY,
			email_hash VARCHAR(64) NOT NULL,
			event_type VARCHAR(50) NOT NULL DEFAULT 'page_view',
			campaign_id UUID,
			variant_id UUID,
			source VARCHAR(50) DEFAULT 'site',
			metadata JSONB DEFAULT '{}',
			event_at TIMESTAMPTZ DEFAULT NOW(),
			subscriber_id UUID,
			subscriber_email VARCHAR(255),
			ip_address VARCHAR(45),
			user_agent TEXT
		)`},
		{"idx_sub_events_hash_v2", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_hash ON subscriber_events(email_hash)`},
		{"idx_sub_events_type_v2", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_type ON subscriber_events(event_type)`},
		{"idx_sub_events_at_v2", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_at ON subscriber_events(event_at)`},
		{"idx_sub_events_source_v2", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_source ON subscriber_events(source)`},
		{"idx_sub_events_domain_v2", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_domain ON subscriber_events((metadata->>'domain'))`},
		{"idx_sub_events_subscriber_v2", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_subscriber ON subscriber_events(subscriber_id)`},
		{"grant_subscriber_events_v2", `DO $$
		BEGIN
			GRANT ALL ON TABLE subscriber_events TO ignite;
			GRANT ALL ON SEQUENCE subscriber_events_id_seq TO ignite;
		EXCEPTION WHEN OTHERS THEN NULL;
		END $$`},

		// PRUNED (REQ-094, 2026-09-01): purge_besmed_tracking_events. The three
		// sibling purges below are cheap and stay; this one is an unindexed
		// LOWER(...) LIKE scan across all 11 partitions of the platform's
		// largest table, cancelled at 5s on every boot since the 2026-03-12
		// open-relay cleanup. It has therefore never deleted a row, and the
		// campaigns/profiles it was cleaning up after are already gone.
		{"purge_besmed_queue", `DELETE FROM mailing_campaign_queue WHERE campaign_id IN (SELECT id FROM mailing_campaigns WHERE LOWER(from_email) LIKE '%besmed%')`},
		{"purge_besmed_campaigns", `DELETE FROM mailing_campaigns WHERE LOWER(from_email) LIKE '%besmed%'`},
		{"purge_besmed_sending_profiles", `DELETE FROM mailing_sending_profiles WHERE LOWER(sending_domain) LIKE '%besmed%'`},

		// PRUNED (REQ-094, 2026-09-01): ensure_pgcrypto. Boot log
		// `ERROR pq: permission denied to create extension "pgcrypto"` — the
		// app role is not superuser and never will be. It is also unnecessary:
		// prod is PostgreSQL 16.13, where gen_random_uuid() is a core builtin
		// (verified by calling it on prod as `ignite` with pg_extension showing
		// only pg_trgm / plpgsql / uuid-ossp). Every gen_random_uuid() in this
		// file already works without the extension.

		// PRUNED (REQ-094, 2026-09-01): backfill_inbox_profile_counts_v1 and
		// backfill_inbox_profile_engagement_v1. The first aggregates the ENTIRE
		// partitioned mailing_tracking_events joined to the 18.4M-row subscriber
		// heap and groups by LOWER(email); the second is a whole-table UPDATE
		// that depends on the first having landed. Both were cancelled at 5s on
		// every boot, so neither has ever produced a number — and the second
		// would write the 0–1 `mailing_inbox_profiles.engagement_score` scale,
		// which nothing may compute from the 0–100 subscriber scale (CLAUDE.md
		// §9). A rebuild of these counters belongs in the rollup worker family.

		// Image CDN: hosted images storage
		{"create_mailing_hosted_images", `CREATE TABLE IF NOT EXISTS mailing_hosted_images (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			org_id TEXT NOT NULL,
			filename TEXT NOT NULL DEFAULT '',
			original_filename TEXT NOT NULL DEFAULT '',
			content_type TEXT NOT NULL DEFAULT '',
			size BIGINT DEFAULT 0,
			width INT DEFAULT 0,
			height INT DEFAULT 0,
			s3_key TEXT NOT NULL DEFAULT '',
			s3_key_thumbnail TEXT DEFAULT '',
			s3_key_medium TEXT DEFAULT '',
			s3_key_large TEXT DEFAULT '',
			cdn_url TEXT NOT NULL DEFAULT '',
			cdn_url_thumbnail TEXT DEFAULT '',
			cdn_url_medium TEXT DEFAULT '',
			cdn_url_large TEXT DEFAULT '',
			checksum TEXT DEFAULT '',
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},

		// Image CDN: per-domain CloudFront distributions
		{"create_mailing_image_domains", `CREATE TABLE IF NOT EXISTS mailing_image_domains (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			org_id TEXT NOT NULL,
			domain TEXT NOT NULL,
			verified BOOLEAN DEFAULT false,
			verification_token TEXT DEFAULT '',
			verification_method TEXT DEFAULT 'dns_txt',
			ssl_status TEXT DEFAULT 'pending',
			s3_bucket TEXT DEFAULT '',
			cloudfront_distribution_id TEXT DEFAULT '',
			cloudfront_domain TEXT DEFAULT '',
			acm_cert_arn TEXT DEFAULT '',
			last_verified_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			updated_at TIMESTAMPTZ DEFAULT NOW()
		)`},

		// Offer creative assets: links hosted images to offers with placement metadata
		{"create_mailing_offer_creative_assets", `CREATE TABLE IF NOT EXISTS mailing_offer_creative_assets (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			offer_id UUID NOT NULL REFERENCES mailing_offers(id) ON DELETE CASCADE,
			hosted_image_id UUID NOT NULL REFERENCES mailing_hosted_images(id) ON DELETE CASCADE,
			asset_role VARCHAR(50) NOT NULL DEFAULT 'content',
			label TEXT NOT NULL DEFAULT '',
			width INT NOT NULL DEFAULT 0,
			height INT NOT NULL DEFAULT 0,
			cdn_url TEXT NOT NULL DEFAULT '',
			cdn_url_medium TEXT DEFAULT '',
			cdn_url_thumbnail TEXT DEFAULT '',
			original_filename TEXT NOT NULL DEFAULT '',
			file_size BIGINT DEFAULT 0,
			mime_type VARCHAR(50) DEFAULT '',
			sort_order INT DEFAULT 0,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			UNIQUE(offer_id, hosted_image_id)
		)`},
		{"idx_offer_creative_assets_offer", `CREATE INDEX IF NOT EXISTS idx_offer_creative_assets_offer ON mailing_offer_creative_assets(offer_id)`},

		// Approved ad copy and taglines storage for offers
		{"add_offers_approved_ad_copy", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS approved_ad_copy TEXT DEFAULT ''`},
		{"add_offers_approved_taglines", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS approved_taglines TEXT DEFAULT ''`},

		// Offer-level opt-out link (advertiser unsub, distinct from Optizmo suppression link)
		{"add_offers_optout_link", `ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS offer_optout_link TEXT DEFAULT ''`},

		// Seed image domains for each sending domain (idempotent via ON CONFLICT)
		{"seed_img_domain_projectjarvis", `INSERT INTO mailing_image_domains (id, org_id, domain, verified, ssl_status, s3_bucket, created_at, updated_at)
			VALUES ('d0000000-0000-0000-0001-000000000001', '00000000-0000-0000-0000-000000000001', 'img.projectjarvis.io', true, 'issued', 'jarvis-image-cdn', NOW(), NOW())
			ON CONFLICT (id) DO NOTHING`},
		{"seed_img_domain_quizfiesta", `INSERT INTO mailing_image_domains (id, org_id, domain, verified, ssl_status, s3_bucket, created_at, updated_at)
			VALUES ('d0000000-0000-0000-0001-000000000002', '00000000-0000-0000-0000-000000000001', 'img.quizfiesta.com', true, 'issued', 'jarvis-image-cdn', NOW(), NOW())
			ON CONFLICT (id) DO NOTHING`},
		{"seed_img_domain_discountblog", `INSERT INTO mailing_image_domains (id, org_id, domain, verified, ssl_status, s3_bucket, created_at, updated_at)
			VALUES ('d0000000-0000-0000-0001-000000000003', '00000000-0000-0000-0000-000000000001', 'img.discountblog.com', true, 'issued', 'jarvis-image-cdn', NOW(), NOW())
			ON CONFLICT (id) DO NOTHING`},
		{"seed_img_domain_historythinking", `INSERT INTO mailing_image_domains (id, org_id, domain, verified, ssl_status, s3_bucket, created_at, updated_at)
			VALUES ('d0000000-0000-0000-0001-000000000004', '00000000-0000-0000-0000-000000000001', 'img.historythinking.com', true, 'issued', 'jarvis-image-cdn', NOW(), NOW())
			ON CONFLICT (id) DO NOTHING`},
		{"seed_img_domain_myownhealth", `INSERT INTO mailing_image_domains (id, org_id, domain, verified, ssl_status, s3_bucket, created_at, updated_at)
			VALUES ('d0000000-0000-0000-0001-000000000005', '00000000-0000-0000-0000-000000000001', 'img.myownhealth.net', true, 'issued', 'jarvis-image-cdn', NOW(), NOW())
			ON CONFLICT (id) DO NOTHING`},

		// Mark all image domains as verified with CloudFront details (deployed 2026-03-19)
		{"verify_img_projectjarvis", `UPDATE mailing_image_domains
			SET verified = true, ssl_status = 'issued',
			    cloudfront_distribution_id = 'E1Q4ZUVTMC8135', cloudfront_domain = 'd3j30mnhwt8cov.cloudfront.net',
			    acm_cert_arn = 'arn:aws:acm:us-east-1:146361001621:certificate/14f19cd1-9f0b-40ee-be9e-185b329ecd79',
			    last_verified_at = NOW(), updated_at = NOW()
			WHERE domain = 'img.projectjarvis.io' AND verified = false`},
		{"verify_img_discountblog", `UPDATE mailing_image_domains
			SET verified = true, ssl_status = 'issued',
			    cloudfront_distribution_id = 'EIRUDR4162AFE', cloudfront_domain = 'd1gsmudv691ro6.cloudfront.net',
			    acm_cert_arn = 'arn:aws:acm:us-east-1:146361001621:certificate/4a690e09-e3d5-4e62-a677-72e0bab3062d',
			    last_verified_at = NOW(), updated_at = NOW()
			WHERE domain = 'img.discountblog.com' AND verified = false`},
		{"verify_img_quizfiesta", `UPDATE mailing_image_domains
			SET verified = true, ssl_status = 'issued',
			    cloudfront_distribution_id = 'EX9UHM32M77QA', cloudfront_domain = 'd253b1ujl076fp.cloudfront.net',
			    acm_cert_arn = 'arn:aws:acm:us-east-1:146361001621:certificate/1212bd64-5673-4395-bb55-fad8b6486f36',
			    last_verified_at = NOW(), updated_at = NOW()
			WHERE domain = 'img.quizfiesta.com' AND verified = false`},
		{"verify_img_historythinking", `UPDATE mailing_image_domains
			SET verified = true, ssl_status = 'issued',
			    cloudfront_distribution_id = 'E1MIZEFJJJYE48', cloudfront_domain = 'd31ok8yi8usnbc.cloudfront.net',
			    acm_cert_arn = 'arn:aws:acm:us-east-1:146361001621:certificate/e327f18d-0960-4e25-81f6-c7bbdba53ed5',
			    last_verified_at = NOW(), updated_at = NOW()
			WHERE domain = 'img.historythinking.com' AND verified = false`},
		{"verify_img_myownhealth", `UPDATE mailing_image_domains
			SET verified = true, ssl_status = 'issued',
			    cloudfront_distribution_id = 'E2JKJ1EU6CA650', cloudfront_domain = 'd6x9gyfp63ht8.cloudfront.net',
			    acm_cert_arn = 'arn:aws:acm:us-east-1:146361001621:certificate/11a43487-2731-40fc-91f7-ce6e159b18de',
			    last_verified_at = NOW(), updated_at = NOW()
			WHERE domain = 'img.myownhealth.net' AND verified = false`},

		// =====================================================================
		// Phase 7: Shared OVH pools (must run AFTER Phase 6 IP seeding)
		// =====================================================================

		// 7.1: Create shared pools
		{"phase7_startup_create_shared_a", `INSERT INTO mailing_ip_pools (organization_id, name, description, pool_type, status, created_at, updated_at)
			VALUES ('00000000-0000-0000-0000-000000000001', 'shared-a', 'Shared /28 OVH IPs on Server A (15.204.22.177-.191)', 'shared', 'active', NOW(), NOW())
			ON CONFLICT (organization_id, name) DO NOTHING`},
		{"phase7_startup_create_shared_b", `INSERT INTO mailing_ip_pools (organization_id, name, description, pool_type, status, created_at, updated_at)
			VALUES ('00000000-0000-0000-0000-000000000001', 'shared-b', 'Shared /28 OVH IPs on Server B (15.204.38.160-.175)', 'shared', 'active', NOW(), NOW())
			ON CONFLICT (organization_id, name) DO NOTHING`},

		// 7.2: Move Server A /28 OVH IPs to shared-a pool
		{"phase7_startup_move_ips_shared_a", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
    rec RECORD;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'shared-a' AND organization_id = org_id;
    IF pool_id_val IS NULL THEN RAISE NOTICE 'shared-a pool not found'; RETURN; END IF;
    FOR rec IN
        SELECT * FROM (VALUES
            ('15.204.22.177','mta-a-shrd1.mail.em.discountblog.com'),('15.204.22.178','mta-a-shrd2.mail.em.discountblog.com'),
            ('15.204.22.179','mta-a-shrd3.mail.em.discountblog.com'),('15.204.22.180','mta-a-shrd4.mail.em.discountblog.com'),
            ('15.204.22.181','mta-a-shrd5.mail.em.discountblog.com'),('15.204.22.182','mta-a-shrd6.mail.em.discountblog.com'),
            ('15.204.22.183','mta-a-shrd7.mail.em.discountblog.com'),('15.204.22.184','mta-a-shrd8.mail.em.discountblog.com'),
            ('15.204.22.185','mta-a-shrd9.mail.em.quizfiesta.com'),('15.204.22.186','mta-a-shrd10.mail.em.quizfiesta.com'),
            ('15.204.22.187','mta-a-shrd11.mail.em.quizfiesta.com'),('15.204.22.188','mta-a-shrd12.mail.em.quizfiesta.com'),
            ('15.204.22.189','mta-a-shrd13.mail.em.quizfiesta.com'),('15.204.22.190','mta-a-shrd14.mail.em.quizfiesta.com'),
            ('15.204.22.191','mta-a-shrd15.mail.em.quizfiesta.com')
        ) AS t(ip_addr, new_hostname)
    LOOP
        UPDATE mailing_ip_addresses SET pool_id = pool_id_val, hostname = rec.new_hostname, updated_at = NOW()
        WHERE ip_address = rec.ip_addr::inet;
    END LOOP;
END $$`},

		// 7.3: Seed Server B /28 OVH IPs into shared-b pool
		{"phase7_startup_seed_shared_b", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
    server_id_val UUID;
    i INT;
    ip_text TEXT;
    hostname_val TEXT;
    shrd_num INT;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'shared-b' AND organization_id = org_id;
    SELECT id INTO server_id_val FROM mailing_pmta_servers WHERE host = '15.204.107.107';
    IF pool_id_val IS NULL OR server_id_val IS NULL THEN RAISE NOTICE 'shared-b pool or server B not found'; RETURN; END IF;
    FOR i IN 0..15 LOOP
        ip_text := '15.204.38.' || (160 + i);
        shrd_num := i + 1;
        IF shrd_num <= 8 THEN
            hostname_val := 'mta-b-shrd' || shrd_num || '.mail.em.historythinking.com';
        ELSE
            hostname_val := 'mta-b-shrd' || shrd_num || '.mail.em.myownhealth.net';
        END IF;
        INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, status, pool_id, pmta_server_id,
            warmup_stage, warmup_day, warmup_daily_limit, warmup_started_at, hosting_provider, acquisition_type,
            cidr_block, rdns_verified, reputation_score, created_at, updated_at)
        VALUES (gen_random_uuid(), org_id, ip_text::inet, hostname_val, 'warmup', pool_id_val, server_id_val,
            'warming', 1, 10000, NOW(), 'OVH', 'purchased', '15.204.38.160/28', false, 50.0, NOW(), NOW())
        ON CONFLICT (ip_address) DO UPDATE SET
            pool_id = pool_id_val, pmta_server_id = server_id_val, hostname = hostname_val,
            warmup_started_at = COALESCE(mailing_ip_addresses.warmup_started_at, NOW()), updated_at = NOW();
    END LOOP;
END $$`},

		// 7.4: (superseded by phase 8 below — kept as no-ops for history)

		// 7.5: Force-correct shared-a pool assignment (plain SQL, no PL/pgSQL)
		{"phase7_force_shared_a", `UPDATE mailing_ip_addresses
SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'shared-a' AND organization_id = '00000000-0000-0000-0000-000000000001'),
    updated_at = NOW()
WHERE ip_address IN ('15.204.22.177'::inet,'15.204.22.178'::inet,'15.204.22.179'::inet,'15.204.22.180'::inet,
    '15.204.22.181'::inet,'15.204.22.182'::inet,'15.204.22.183'::inet,'15.204.22.184'::inet,
    '15.204.22.185'::inet,'15.204.22.186'::inet,'15.204.22.187'::inet,'15.204.22.188'::inet,
    '15.204.22.189'::inet,'15.204.22.190'::inet,'15.204.22.191'::inet)
AND (pool_id IS NULL OR pool_id != (SELECT id FROM mailing_ip_pools WHERE name = 'shared-a' AND organization_id = '00000000-0000-0000-0000-000000000001'))`},

		// 7.6: Force-correct shared-b pool assignment (plain SQL, no PL/pgSQL)
		{"phase7_force_shared_b", `UPDATE mailing_ip_addresses
SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'shared-b' AND organization_id = '00000000-0000-0000-0000-000000000001'),
    updated_at = NOW()
WHERE ip_address IN ('15.204.38.160'::inet,'15.204.38.161'::inet,'15.204.38.162'::inet,'15.204.38.163'::inet,
    '15.204.38.164'::inet,'15.204.38.165'::inet,'15.204.38.166'::inet,'15.204.38.167'::inet,
    '15.204.38.168'::inet,'15.204.38.169'::inet,'15.204.38.170'::inet,'15.204.38.171'::inet,
    '15.204.38.172'::inet,'15.204.38.173'::inet,'15.204.38.174'::inet,'15.204.38.175'::inet)
AND (pool_id IS NULL OR pool_id != (SELECT id FROM mailing_ip_pools WHERE name = 'shared-b' AND organization_id = '00000000-0000-0000-0000-000000000001'))`},

		// =====================================================================
		// Phase 8: Switch to ISP-dedicated pools (IPXO IPs)
		// Runs in startup migrations (guaranteed to execute on every boot).
		// =====================================================================
		// 2026-05-30: added NOT LIKE 'ses-relay%' guard so this catch-all
		// reseed (no pool_prefix-state filter) does not clobber the SES
		// relay profile. Same root cause as phase6 — see comment there.
		{"phase8_startup_route_db", `UPDATE mailing_sending_profiles SET pool_prefix = 'db', smtp_host = '15.204.101.125', api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE sending_domain = 'em.discountblog.com' AND vendor_type = 'pmta' AND status = 'active' AND COALESCE(ip_pool,'') NOT LIKE 'ses-relay%'`},
		{"phase8_startup_route_qf", `UPDATE mailing_sending_profiles SET pool_prefix = 'qf', smtp_host = '15.204.101.125', api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE sending_domain = 'em.quizfiesta.com' AND vendor_type = 'pmta' AND status = 'active'`},
		{"phase8_startup_route_ht", `UPDATE mailing_sending_profiles SET pool_prefix = 'ht', smtp_host = '15.204.107.107', api_endpoint = 'http://15.204.107.107:19099', updated_at = NOW() WHERE sending_domain = 'em.historythinking.com' AND vendor_type = 'pmta' AND status = 'active'`},
		{"phase8_startup_route_mh", `UPDATE mailing_sending_profiles SET pool_prefix = 'mh', smtp_host = '15.204.107.107', api_endpoint = 'http://15.204.107.107:19099', updated_at = NOW() WHERE sending_domain = 'em.myownhealth.net' AND vendor_type = 'pmta' AND status = 'active'`},
		{"phase8_startup_ipxo_warmup", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 1000, updated_at = NOW() WHERE cidr_block IN ('144.225.178.0/25', '144.225.178.128/25') AND warmup_daily_limit < 1000`},

		// =====================================================================
		// May 8 2026: Seven new sending domains.
		// Harvest 21 IPs from existing brand general pools (db, qf, ht, mh)
		// and assign them to new <prefix>-general-pool per new domain.
		// IPs themselves are kept on the same physical PMTA server; only
		// pool_id, hostname, and the corresponding sending profile change.
		// PMTA config on Server A and Server B is updated separately and
		// the new VMTAs (mta-bw-gn1..3, etc.) already exist in PMTA.
		// =====================================================================
		{"may08_create_new_general_pools", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', t.pool_name, t.descr, 'dedicated', 'active', NOW(), NOW()
FROM (VALUES
    ('bw-general-pool', 'BusinessWeeklyPro general ISP pool'),
    ('fc-general-pool', 'FinancialCalculate general ISP pool'),
    ('cp-general-pool', 'ConsumerPro general ISP pool'),
    ('hw-general-pool', 'HomeWarrantyServices general ISP pool'),
    ('rr-general-pool', 'RefinanceRatesUSA general ISP pool'),
    ('tt-general-pool', 'ThingOfTheDay general ISP pool'),
    ('yi-general-pool', 'YourInsuranceHub general ISP pool')
) AS t(pool_name, descr)
WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools p WHERE p.name = t.pool_name AND p.organization_id = '00000000-0000-0000-0000-000000000001')`},

		{"may08_reassign_harvested_ips", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            -- Server A harvests
            ('144.225.178.51',  'mta-bw-gn1.mail.em.businessweeklypro.com',     'bw-general-pool'),
            ('144.225.178.52',  'mta-bw-gn2.mail.em.businessweeklypro.com',     'bw-general-pool'),
            ('144.225.178.53',  'mta-bw-gn3.mail.em.businessweeklypro.com',     'bw-general-pool'),
            ('144.225.178.115', 'mta-fc-gn1.mail.em.financialcalculate.com',    'fc-general-pool'),
            ('144.225.178.116', 'mta-fc-gn2.mail.em.financialcalculate.com',    'fc-general-pool'),
            ('144.225.178.117', 'mta-fc-gn3.mail.em.financialcalculate.com',    'fc-general-pool'),
            ('144.225.178.54',  'mta-cp-gn1.mail.em.consumerpro.net',           'cp-general-pool'),
            ('144.225.178.118', 'mta-cp-gn2.mail.em.consumerpro.net',           'cp-general-pool'),
            ('144.225.178.119', 'mta-cp-gn3.mail.em.consumerpro.net',           'cp-general-pool'),
            -- Server B harvests
            ('144.225.178.186', 'mta-hw-gn1.mail.em.homewarrantyservices.org',  'hw-general-pool'),
            ('144.225.178.187', 'mta-hw-gn2.mail.em.homewarrantyservices.org',  'hw-general-pool'),
            ('144.225.178.188', 'mta-hw-gn3.mail.em.homewarrantyservices.org',  'hw-general-pool'),
            ('144.225.178.189', 'mta-rr-gn1.mail.em.refinanceratesusa.com',     'rr-general-pool'),
            ('144.225.178.190', 'mta-rr-gn2.mail.em.refinanceratesusa.com',     'rr-general-pool'),
            ('144.225.178.191', 'mta-rr-gn3.mail.em.refinanceratesusa.com',     'rr-general-pool'),
            ('144.225.178.250', 'mta-tt-gn1.mail.em.thingoftheday.org',         'tt-general-pool'),
            ('144.225.178.251', 'mta-tt-gn2.mail.em.thingoftheday.org',         'tt-general-pool'),
            ('144.225.178.252', 'mta-tt-gn3.mail.em.thingoftheday.org',         'tt-general-pool'),
            ('144.225.178.253', 'mta-yi-gn1.mail.em.yourinsurancehub.com',      'yi-general-pool'),
            ('144.225.178.254', 'mta-yi-gn2.mail.em.yourinsurancehub.com',      'yi-general-pool'),
            ('144.225.178.255', 'mta-yi-gn3.mail.em.yourinsurancehub.com',      'yi-general-pool')
        ) AS t(ip_addr, hostname, pool_name)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses
               SET pool_id = pool_id_val,
                   hostname = rec.hostname,
                   status = 'active',
                   warmup_stage = COALESCE(NULLIF(warmup_stage, ''), 'early'),
                   updated_at = NOW()
             WHERE ip_address = rec.ip_addr::inet;
        END IF;
    END LOOP;
END $$`},

		{"may08_seed_sending_profiles", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', t.name, 'pmta', t.from_name, t.from_email, t.reply_email, t.sending_domain, t.smtp_host, 587, t.api_endpoint, t.tracking_domain, 1500, 12000, t.ip_pool, t.prefix, 'active', false, NOW(), NOW()
FROM (VALUES
    ('BusinessWeeklyPro PMTA',  'Business Weekly Pro',     'hello@em.businessweeklypro.com',     'reply@em.businessweeklypro.com',     'em.businessweeklypro.com',     '15.204.101.125', 'http://15.204.101.125:19099', 't.em.businessweeklypro.com',     'bw-general-pool', 'bw'),
    ('FinancialCalculate PMTA', 'Financial Calculate',     'hello@em.financialcalculate.com',    'reply@em.financialcalculate.com',    'em.financialcalculate.com',    '15.204.101.125', 'http://15.204.101.125:19099', 't.em.financialcalculate.com',    'fc-general-pool', 'fc'),
    ('ConsumerPro PMTA',        'Consumer Pro',            'hello@em.consumerpro.net',           'reply@em.consumerpro.net',           'em.consumerpro.net',           '15.204.101.125', 'http://15.204.101.125:19099', 't.em.consumerpro.net',           'cp-general-pool', 'cp'),
    ('HomeWarrantyServices PMTA','Home Warranty Services', 'hello@em.homewarrantyservices.org',  'reply@em.homewarrantyservices.org',  'em.homewarrantyservices.org',  '15.204.107.107', 'http://15.204.107.107:19099', 't.em.homewarrantyservices.org',  'hw-general-pool', 'hw'),
    ('RefinanceRatesUSA PMTA',  'Refinance Rates USA',     'hello@em.refinanceratesusa.com',     'reply@em.refinanceratesusa.com',     'em.refinanceratesusa.com',     '15.204.107.107', 'http://15.204.107.107:19099', 't.em.refinanceratesusa.com',     'rr-general-pool', 'rr'),
    ('ThingOfTheDay PMTA',      'Thing of the Day',        'hello@em.thingoftheday.org',         'reply@em.thingoftheday.org',         'em.thingoftheday.org',         '15.204.107.107', 'http://15.204.107.107:19099', 't.em.thingoftheday.org',         'tt-general-pool', 'tt'),
    ('YourInsuranceHub PMTA',   'Your Insurance Hub',      'hello@em.yourinsurancehub.com',      'reply@em.yourinsurancehub.com',      'em.yourinsurancehub.com',      '15.204.107.107', 'http://15.204.107.107:19099', 't.em.yourinsurancehub.com',      'yi-general-pool', 'yi')
) AS t(name, from_name, from_email, reply_email, sending_domain, smtp_host, api_endpoint, tracking_domain, ip_pool, prefix)
WHERE NOT EXISTS (
    SELECT 1 FROM mailing_sending_profiles p
    WHERE p.sending_domain = t.sending_domain
      AND p.organization_id = '00000000-0000-0000-0000-000000000001'
)`},

		// Idempotent re-anchor: if profiles existed but pointing at wrong server / missing pool_prefix, fix them.
		{"may08_reassert_pool_prefix", `UPDATE mailing_sending_profiles SET pool_prefix = sub.prefix, smtp_host = sub.smtp_host, api_endpoint = sub.api_endpoint, ip_pool = sub.ip_pool, tracking_domain = sub.tracking_domain, updated_at = NOW()
FROM (VALUES
    ('em.businessweeklypro.com',  'bw', '15.204.101.125', 'http://15.204.101.125:19099', 'bw-general-pool', 't.em.businessweeklypro.com'),
    ('em.financialcalculate.com', 'fc', '15.204.101.125', 'http://15.204.101.125:19099', 'fc-general-pool', 't.em.financialcalculate.com'),
    ('em.consumerpro.net',        'cp', '15.204.101.125', 'http://15.204.101.125:19099', 'cp-general-pool', 't.em.consumerpro.net'),
    ('em.homewarrantyservices.org','hw','15.204.107.107', 'http://15.204.107.107:19099', 'hw-general-pool', 't.em.homewarrantyservices.org'),
    ('em.refinanceratesusa.com',  'rr', '15.204.107.107', 'http://15.204.107.107:19099', 'rr-general-pool', 't.em.refinanceratesusa.com'),
    ('em.thingoftheday.org',      'tt', '15.204.107.107', 'http://15.204.107.107:19099', 'tt-general-pool', 't.em.thingoftheday.org'),
    ('em.yourinsurancehub.com',   'yi', '15.204.107.107', 'http://15.204.107.107:19099', 'yi-general-pool', 't.em.yourinsurancehub.com')
) AS sub(sending_domain, prefix, smtp_host, api_endpoint, ip_pool, tracking_domain)
WHERE mailing_sending_profiles.sending_domain = sub.sending_domain
  AND mailing_sending_profiles.vendor_type = 'pmta'
  AND mailing_sending_profiles.organization_id = '00000000-0000-0000-0000-000000000001'
  AND (
        COALESCE(mailing_sending_profiles.pool_prefix, '') != sub.prefix
        OR COALESCE(mailing_sending_profiles.smtp_host, '') != sub.smtp_host
        OR COALESCE(mailing_sending_profiles.api_endpoint, '') != sub.api_endpoint
        OR COALESCE(mailing_sending_profiles.ip_pool, '') != sub.ip_pool
        OR COALESCE(mailing_sending_profiles.tracking_domain, '') != sub.tracking_domain
  )`},

		// Persona aliases for the May 2026 seven-brand expansion.
		// Mirrors the existing convention ("Jamie @ Discount Blog",
		// "Arnold @ My Own Health"). Idempotent: only updates rows that
		// are still on the bare brand name (the original seed value).
		{"may08_seed_brand_persona_from_names", `UPDATE mailing_sending_profiles
SET from_name = sub.persona, updated_at = NOW()
FROM (VALUES
    ('em.businessweeklypro.com',     'Marcus @ Business Weekly Pro',     'Business Weekly Pro'),
    ('em.financialcalculate.com',    'Eleanor @ Financial Calculate',    'Financial Calculate'),
    ('em.consumerpro.net',           'Diane @ Consumer Pro',             'Consumer Pro'),
    ('em.homewarrantyservices.org',  'Hank @ Home Warranty Services',    'Home Warranty Services'),
    ('em.refinanceratesusa.com',     'Frank @ Refinance Rates USA',      'Refinance Rates USA'),
    ('em.thingoftheday.org',         'Olivia @ Thing of the Day',        'Thing of the Day'),
    ('em.yourinsurancehub.com',      'Carl @ Your Insurance Hub',        'Your Insurance Hub')
) AS sub(sending_domain, persona, bare_name)
WHERE mailing_sending_profiles.sending_domain = sub.sending_domain
  AND mailing_sending_profiles.vendor_type = 'pmta'
  AND mailing_sending_profiles.organization_id = '00000000-0000-0000-0000-000000000001'
  AND COALESCE(mailing_sending_profiles.from_name, '') = sub.bare_name`},

		// Image-CDN seeds for the seven new brands. Each row creates an
		// idempotent mailing_image_domains entry that initially POINTS AT
		// the shared org-default CloudFront (img.projectjarvis.io). Once a
		// dedicated img.<brand> CloudFront is provisioned, the seed-row
		// can be UPDATEd to point at the brand-specific distribution
		// without touching application code.
		// Seed values reflect the dedicated per-brand CloudFront distros provisioned 2026-05-08.
		// All 7 share OAC E1SXZG33G45K6R, S3 origin jarvis-image-cdn.s3.us-west-2, Managed-CachingOptimized
		// cache policy 658327ea-f89d-4fab-a63d-7e88639e58f6, ACM certs in us-east-1.
		// Production rows already have these values; INSERT is a no-op via ON CONFLICT (id).
		// If the table is ever re-seeded from scratch, these values are correct as of 2026-05-08.
		{"may08_seed_img_domains_new_brands", `INSERT INTO mailing_image_domains
(id, org_id, domain, verified, ssl_status, s3_bucket, cloudfront_distribution_id, cloudfront_domain, acm_cert_arn, last_verified_at, created_at, updated_at)
VALUES
    ('d0000000-0000-0000-0001-000000000010', '00000000-0000-0000-0000-000000000001', 'img.businessweeklypro.com',    true, 'active', 'jarvis-image-cdn', 'E1MBWGFE62ND38', 'd7z6gova229dh.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/083c1055-25a5-49c8-af67-8a9d897be278', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000011', '00000000-0000-0000-0000-000000000001', 'img.financialcalculate.com',   true, 'active', 'jarvis-image-cdn', 'E2ON5XDX85OJ3',  'd3wzevxq8a765.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/75ebddb7-7589-4382-a7b2-e10f501c8e16', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000012', '00000000-0000-0000-0000-000000000001', 'img.consumerpro.net',          true, 'active', 'jarvis-image-cdn', 'E2AR0753VUOS08', 'd2iwzeqyecpo3h.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/3cb8db0b-5ce8-41fb-9dea-e7cefaf8e32d', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000013', '00000000-0000-0000-0000-000000000001', 'img.homewarrantyservices.org', true, 'active', 'jarvis-image-cdn', 'E12VZ45O0AJ082', 'drinizukkgd9n.cloudfront.net',  'arn:aws:acm:us-east-1:146361001621:certificate/c3d7dff8-ca7b-4a74-8e3c-32d51eac4555', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000014', '00000000-0000-0000-0000-000000000001', 'img.refinanceratesusa.com',    true, 'active', 'jarvis-image-cdn', 'E2HVU91OSSZUNV', 'd5h8617hpxs2x.cloudfront.net',  'arn:aws:acm:us-east-1:146361001621:certificate/db03ebd3-2113-4e17-9cf1-e9ca113f55c9', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000015', '00000000-0000-0000-0000-000000000001', 'img.thingoftheday.org',        true, 'active', 'jarvis-image-cdn', 'E1TNTZWMK4SNBK', 'd16geycs7mna9k.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/0fc97356-88da-4eb6-8161-0f3ca1904aec', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000016', '00000000-0000-0000-0000-000000000001', 'img.yourinsurancehub.com',     true, 'active', 'jarvis-image-cdn', 'E2CLOW0KBLMBE1', 'd138yhttpn3r8q.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/236ec74a-a26a-4069-840c-85b007145e2b', NOW(), NOW(), NOW())
ON CONFLICT (id) DO NOTHING`},

		// Brand metadata table — single source of truth for footer/SES/persona
		// substitutions across deploy scripts. Replaces the per-deploy-script
		// BRANDS / publisher_name / physical_address dictionaries. Deploy
		// scripts can SELECT from this table at runtime to derive footer
		// values without hardcoding.
		{"may08_create_brand_metadata", `CREATE TABLE IF NOT EXISTS mailing_brand_metadata (
			brand_root        TEXT PRIMARY KEY,
			brand_code        TEXT NOT NULL UNIQUE,
			brand_label       TEXT NOT NULL,
			sending_domain    TEXT NOT NULL,
			tracking_domain   TEXT NOT NULL,
			image_domain      TEXT NOT NULL,
			from_name         TEXT NOT NULL,
			from_email        TEXT NOT NULL,
			reply_email       TEXT NOT NULL,
			physical_address  TEXT NOT NULL,
			organization_id   UUID NOT NULL DEFAULT '00000000-0000-0000-0000-000000000001'::uuid,
			status            TEXT NOT NULL DEFAULT 'active',
			notes             TEXT,
			created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},

		// Seed all 11 brands (4 existing + 7 new). Idempotent — re-run is a no-op.
		{"may08_seed_brand_metadata", `INSERT INTO mailing_brand_metadata
(brand_root, brand_code, brand_label, sending_domain, tracking_domain, image_domain, from_name, from_email, reply_email, physical_address, notes)
VALUES
    ('discountblog.com',         'DB',  'Discount Blog',           'em.discountblog.com',          't.em.discountblog.com',          'img.discountblog.com',          'Jamie @ Discount Blog',            'hello@em.discountblog.com',          'reply@em.discountblog.com',          '784 S. Clearwater Loop, Ste. R, Post Falls, ID 83854', 'Existing brand; verified persona pattern'),
    ('historythinking.com',      'HT',  'History Thinking',        'em.historythinking.com',       'trk.em.historythinking.com',     'img.historythinking.com',       'History Thinking',                 'hello@em.historythinking.com',       'reply@em.historythinking.com',       '1309 Coffeen Ave STE 1200, Sheridan, WY 82801',        'Existing brand; brand-name from-name (no persona)'),
    ('myownhealth.net',          'MH',  'My Own Health',           'em.myownhealth.net',           'trk.em.myownhealth.net',         'img.myownhealth.net',           'Arnold @ My Own Health',           'hello@em.myownhealth.net',           'reply@em.myownhealth.net',           '784 S. Clearwater Loop, Ste. R, Post Falls, ID 83854', 'Existing brand; verified persona pattern'),
    ('quizfiesta.com',           'QF',  'Quiz Fiesta',             'em.quizfiesta.com',            't.em.quizfiesta.com',            'img.quizfiesta.com',            'Quiz Master',                      'hello@em.quizfiesta.com',            'reply@em.quizfiesta.com',            '1309 Coffeen Avenue STE 1200, Sheridan, WY 82801',     'Existing brand; non-personal from-name'),
    ('businessweeklypro.com',    'BW',  'Business Weekly Pro',     'em.businessweeklypro.com',     't.em.businessweeklypro.com',     'img.businessweeklypro.com',     'Marcus @ Business Weekly Pro',     'hello@em.businessweeklypro.com',     'reply@em.businessweeklypro.com',     '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion; img CDN shared with org default until dedicated CloudFront provisioned'),
    ('financialcalculate.com',   'FC',  'Financial Calculate',     'em.financialcalculate.com',    't.em.financialcalculate.com',    'img.financialcalculate.com',    'Eleanor @ Financial Calculate',    'hello@em.financialcalculate.com',    'reply@em.financialcalculate.com',    '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion'),
    ('consumerpro.net',          'CP',  'Consumer Pro',            'em.consumerpro.net',           't.em.consumerpro.net',           'img.consumerpro.net',           'Diane @ Consumer Pro',             'hello@em.consumerpro.net',           'reply@em.consumerpro.net',           '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion'),
    ('homewarrantyservices.org', 'HW',  'Home Warranty Services',  'em.homewarrantyservices.org',  't.em.homewarrantyservices.org',  'img.homewarrantyservices.org',  'Hank @ Home Warranty Services',    'hello@em.homewarrantyservices.org',  'reply@em.homewarrantyservices.org',  '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion'),
    ('refinanceratesusa.com',    'RR',  'Refinance Rates USA',     'em.refinanceratesusa.com',     't.em.refinanceratesusa.com',     'img.refinanceratesusa.com',     'Frank @ Refinance Rates USA',      'hello@em.refinanceratesusa.com',     'reply@em.refinanceratesusa.com',     '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion'),
    ('thingoftheday.org',        'TT',  'Thing of the Day',        'em.thingoftheday.org',         't.em.thingoftheday.org',         'img.thingoftheday.org',         'Olivia @ Thing of the Day',        'hello@em.thingoftheday.org',         'reply@em.thingoftheday.org',         '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion'),
    ('yourinsurancehub.com',     'YI',  'Your Insurance Hub',      'em.yourinsurancehub.com',      't.em.yourinsurancehub.com',      'img.yourinsurancehub.com',      'Carl @ Your Insurance Hub',        'hello@em.yourinsurancehub.com',      'reply@em.yourinsurancehub.com',      '30 N Gould St Ste R, Sheridan, WY 82801',              'May 2026 expansion')
ON CONFLICT (brand_root) DO NOTHING`},

		// =====================================================================
		// May 9 2026: Four additional sending domains.
		// Same pattern as may08 batch — harvest 12 IPs from existing legacy
		// brand ISP-tier pools (db/qf apple+comcast+charter on Server A,
		// ht/mh apple+comcast+charter on Server B) and assign to new
		// <prefix>-general-pool per new domain. Donor pools each shed 1 IP
		// (apple/comcast/charter pools drop from 7-8 IPs each to 6-7);
		// donor brands keep majority warmup capacity intact.
		// PMTA config on Server A and Server B already updated.
		// =====================================================================
		{"may09_create_new_general_pools", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', t.pool_name, t.descr, 'dedicated', 'active', NOW(), NOW()
FROM (VALUES
    ('mr-general-pool', 'MyRepairDIY general ISP pool'),
    ('ci-general-pool', 'CasaInsure general ISP pool'),
    ('lp-general-pool', 'LearnPersonalLoans general ISP pool'),
    ('rb-general-pool', 'RatesBazar general ISP pool')
) AS t(pool_name, descr)
WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools p WHERE p.name = t.pool_name AND p.organization_id = '00000000-0000-0000-0000-000000000001')`},

		{"may09_reassign_harvested_ips", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            -- Server A harvests (donor: db/qf apple+comcast+charter)
            ('144.225.178.26',  'mta-mr-gn1.mail.em.myrepairdiy.com',        'mr-general-pool'),
            ('144.225.178.32',  'mta-mr-gn2.mail.em.myrepairdiy.com',        'mr-general-pool'),
            ('144.225.178.50',  'mta-mr-gn3.mail.em.myrepairdiy.com',        'mr-general-pool'),
            ('144.225.178.90',  'mta-ci-gn1.mail.em.casainsure.com',         'ci-general-pool'),
            ('144.225.178.96',  'mta-ci-gn2.mail.em.casainsure.com',         'ci-general-pool'),
            ('144.225.178.114', 'mta-ci-gn3.mail.em.casainsure.com',         'ci-general-pool'),
            -- Server B harvests (donor: ht/mh apple+comcast+charter)
            ('144.225.178.158', 'mta-lp-gn1.mail.em.learnpersonalloans.com', 'lp-general-pool'),
            ('144.225.178.165', 'mta-lp-gn2.mail.em.learnpersonalloans.com', 'lp-general-pool'),
            ('144.225.178.185', 'mta-lp-gn3.mail.em.learnpersonalloans.com', 'lp-general-pool'),
            ('144.225.178.222', 'mta-rb-gn1.mail.em.ratesbazar.com',         'rb-general-pool'),
            ('144.225.178.229', 'mta-rb-gn2.mail.em.ratesbazar.com',         'rb-general-pool'),
            ('144.225.178.249', 'mta-rb-gn3.mail.em.ratesbazar.com',         'rb-general-pool')
        ) AS t(ip_addr, hostname, pool_name)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses
               SET pool_id = pool_id_val,
                   hostname = rec.hostname,
                   status = 'active',
                   warmup_stage = COALESCE(NULLIF(warmup_stage, ''), 'early'),
                   updated_at = NOW()
             WHERE ip_address = rec.ip_addr::inet;
        END IF;
    END LOOP;
END $$`},

		{"may09_seed_sending_profiles", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', t.name, 'pmta', t.from_name, t.from_email, t.reply_email, t.sending_domain, t.smtp_host, 587, t.api_endpoint, t.tracking_domain, 1500, 12000, t.ip_pool, t.prefix, 'active', false, NOW(), NOW()
FROM (VALUES
    ('MyRepairDIY PMTA',         'My Repair DIY',          'hello@em.myrepairdiy.com',        'reply@em.myrepairdiy.com',        'em.myrepairdiy.com',        '15.204.101.125', 'http://15.204.101.125:19099', 't.em.myrepairdiy.com',        'mr-general-pool', 'mr'),
    ('CasaInsure PMTA',          'Casa Insure',            'hello@em.casainsure.com',         'reply@em.casainsure.com',         'em.casainsure.com',         '15.204.101.125', 'http://15.204.101.125:19099', 't.em.casainsure.com',         'ci-general-pool', 'ci'),
    ('LearnPersonalLoans PMTA',  'Learn Personal Loans',   'hello@em.learnpersonalloans.com', 'reply@em.learnpersonalloans.com', 'em.learnpersonalloans.com', '15.204.107.107', 'http://15.204.107.107:19099', 't.em.learnpersonalloans.com', 'lp-general-pool', 'lp'),
    ('RatesBazar PMTA',          'Rates Bazar',            'hello@em.ratesbazar.com',         'reply@em.ratesbazar.com',         'em.ratesbazar.com',         '15.204.107.107', 'http://15.204.107.107:19099', 't.em.ratesbazar.com',         'rb-general-pool', 'rb')
) AS t(name, from_name, from_email, reply_email, sending_domain, smtp_host, api_endpoint, tracking_domain, ip_pool, prefix)
WHERE NOT EXISTS (
    SELECT 1 FROM mailing_sending_profiles p
    WHERE p.sending_domain = t.sending_domain
      AND p.organization_id = '00000000-0000-0000-0000-000000000001'
)`},

		// Idempotent re-anchor (mirrors may08_reassert_pool_prefix).
		{"may09_reassert_pool_prefix", `UPDATE mailing_sending_profiles SET pool_prefix = sub.prefix, smtp_host = sub.smtp_host, api_endpoint = sub.api_endpoint, ip_pool = sub.ip_pool, tracking_domain = sub.tracking_domain, updated_at = NOW()
FROM (VALUES
    ('em.myrepairdiy.com',        'mr', '15.204.101.125', 'http://15.204.101.125:19099', 'mr-general-pool', 't.em.myrepairdiy.com'),
    ('em.casainsure.com',         'ci', '15.204.101.125', 'http://15.204.101.125:19099', 'ci-general-pool', 't.em.casainsure.com'),
    ('em.learnpersonalloans.com', 'lp', '15.204.107.107', 'http://15.204.107.107:19099', 'lp-general-pool', 't.em.learnpersonalloans.com'),
    ('em.ratesbazar.com',         'rb', '15.204.107.107', 'http://15.204.107.107:19099', 'rb-general-pool', 't.em.ratesbazar.com')
) AS sub(sending_domain, prefix, smtp_host, api_endpoint, ip_pool, tracking_domain)
WHERE mailing_sending_profiles.sending_domain = sub.sending_domain
  AND mailing_sending_profiles.vendor_type = 'pmta'
  AND mailing_sending_profiles.organization_id = '00000000-0000-0000-0000-000000000001'
  AND (
        COALESCE(mailing_sending_profiles.pool_prefix, '') != sub.prefix
        OR COALESCE(mailing_sending_profiles.smtp_host, '') != sub.smtp_host
        OR COALESCE(mailing_sending_profiles.api_endpoint, '') != sub.api_endpoint
        OR COALESCE(mailing_sending_profiles.ip_pool, '') != sub.ip_pool
        OR COALESCE(mailing_sending_profiles.tracking_domain, '') != sub.tracking_domain
  )`},

		// Persona aliases for the May 9 2026 four-brand expansion (mirrors may08 pattern).
		{"may09_seed_brand_persona_from_names", `UPDATE mailing_sending_profiles
SET from_name = sub.persona, updated_at = NOW()
FROM (VALUES
    ('em.myrepairdiy.com',        'Bob @ My Repair DIY',          'My Repair DIY'),
    ('em.casainsure.com',         'Maria @ Casa Insure',          'Casa Insure'),
    ('em.learnpersonalloans.com', 'Linda @ Learn Personal Loans', 'Learn Personal Loans'),
    ('em.ratesbazar.com',         'Sam @ Rates Bazar',            'Rates Bazar')
) AS sub(sending_domain, persona, bare_name)
WHERE mailing_sending_profiles.sending_domain = sub.sending_domain
  AND mailing_sending_profiles.vendor_type = 'pmta'
  AND mailing_sending_profiles.organization_id = '00000000-0000-0000-0000-000000000001'
  AND COALESCE(mailing_sending_profiles.from_name, '') = sub.bare_name`},

		// Image-CDN seeds for the four new brands. Each brand now has its OWN
		// dedicated CloudFront distribution + ACM cert in us-east-1 (provisioned
		// 2026-05-09 via .scratch/may09_new_domains/provision_img_distros.py).
		// CNAMEs img.<apex> -> <distro>.cloudfront.net are live in GoDaddy.
		// Distros are S3-OAC backed (jarvis-image-cdn bucket) — same storage
		// surface as established brands; per-brand distro avoids cross-brand
		// image fingerprinting at the CDN edge.
		{"may09_seed_img_domains_new_brands", `INSERT INTO mailing_image_domains
(id, org_id, domain, verified, ssl_status, s3_bucket, cloudfront_distribution_id, cloudfront_domain, acm_cert_arn, last_verified_at, created_at, updated_at)
VALUES
    ('d0000000-0000-0000-0001-000000000020', '00000000-0000-0000-0000-000000000001', 'img.myrepairdiy.com',        true, 'active', 'jarvis-image-cdn', 'E33V9NXEKUQBCV', 'dv7yu72awfglb.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/cc285053-7ef9-4bde-8932-4688f5bd83ca', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000021', '00000000-0000-0000-0000-000000000001', 'img.casainsure.com',         true, 'active', 'jarvis-image-cdn', 'E24SJM35AP27KP', 'dbq2ggpb746yz.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/5d843dc4-c778-4c01-b24b-a98ea72b83cc', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000022', '00000000-0000-0000-0000-000000000001', 'img.learnpersonalloans.com', true, 'active', 'jarvis-image-cdn', 'E3AMI6B4PQ744B', 'd2c66sxkzm772s.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/a569f75a-7fda-4010-99dc-5495d7576743', NOW(), NOW(), NOW()),
    ('d0000000-0000-0000-0001-000000000023', '00000000-0000-0000-0000-000000000001', 'img.ratesbazar.com',         true, 'active', 'jarvis-image-cdn', 'E3V9MOBIFGXHYV', 'd1zq3wbfdoaz7a.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/86d7c095-8df0-4905-9666-f8c52914867a', NOW(), NOW(), NOW())
ON CONFLICT (id) DO NOTHING`},

		// Idempotent re-anchor for image_domains. If the prior placeholder rows
		// (which pointed at the shared org-default CloudFront) had already been
		// seeded by an earlier server boot, this UPDATE migrates them to the
		// per-brand dedicated distros. Also sets verified=true / ssl_status='active'.
		{"may09_reassert_img_domains_dedicated", `UPDATE mailing_image_domains
SET cloudfront_distribution_id = sub.distro,
    cloudfront_domain          = sub.cf_domain,
    acm_cert_arn               = sub.acm_arn,
    verified                   = true,
    ssl_status                 = 'active',
    last_verified_at           = NOW(),
    updated_at                 = NOW()
FROM (VALUES
    ('img.myrepairdiy.com',        'E33V9NXEKUQBCV', 'dv7yu72awfglb.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/cc285053-7ef9-4bde-8932-4688f5bd83ca'),
    ('img.casainsure.com',         'E24SJM35AP27KP', 'dbq2ggpb746yz.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/5d843dc4-c778-4c01-b24b-a98ea72b83cc'),
    ('img.learnpersonalloans.com', 'E3AMI6B4PQ744B', 'd2c66sxkzm772s.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/a569f75a-7fda-4010-99dc-5495d7576743'),
    ('img.ratesbazar.com',         'E3V9MOBIFGXHYV', 'd1zq3wbfdoaz7a.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/86d7c095-8df0-4905-9666-f8c52914867a')
) AS sub(domain, distro, cf_domain, acm_arn)
WHERE mailing_image_domains.domain = sub.domain
  AND (
        COALESCE(mailing_image_domains.cloudfront_distribution_id, '') != sub.distro
     OR COALESCE(mailing_image_domains.cloudfront_domain, '')          != sub.cf_domain
     OR COALESCE(mailing_image_domains.acm_cert_arn, '')               != sub.acm_arn
     OR COALESCE(mailing_image_domains.verified, false)                != true
     OR COALESCE(mailing_image_domains.ssl_status, '')                 != 'active'
  )`},

		// Seed the 4 new brands into mailing_brand_metadata. Idempotent.
		{"may09_seed_brand_metadata", `INSERT INTO mailing_brand_metadata
(brand_root, brand_code, brand_label, sending_domain, tracking_domain, image_domain, from_name, from_email, reply_email, physical_address, notes)
VALUES
    ('myrepairdiy.com',        'MR', 'My Repair DIY',          'em.myrepairdiy.com',        't.em.myrepairdiy.com',        'img.myrepairdiy.com',        'Bob @ My Repair DIY',          'hello@em.myrepairdiy.com',        'reply@em.myrepairdiy.com',        '30 N Gould St Ste R, Sheridan, WY 82801', 'May 9 2026 expansion; img CDN initially shares org-default CloudFront until dedicated provisioned'),
    ('casainsure.com',         'CI', 'Casa Insure',            'em.casainsure.com',         't.em.casainsure.com',         'img.casainsure.com',         'Maria @ Casa Insure',          'hello@em.casainsure.com',         'reply@em.casainsure.com',         '30 N Gould St Ste R, Sheridan, WY 82801', 'May 9 2026 expansion'),
    ('learnpersonalloans.com', 'LP', 'Learn Personal Loans',   'em.learnpersonalloans.com', 't.em.learnpersonalloans.com', 'img.learnpersonalloans.com', 'Linda @ Learn Personal Loans', 'hello@em.learnpersonalloans.com', 'reply@em.learnpersonalloans.com', '30 N Gould St Ste R, Sheridan, WY 82801', 'May 9 2026 expansion'),
    ('ratesbazar.com',         'RB', 'Rates Bazar',            'em.ratesbazar.com',         't.em.ratesbazar.com',         'img.ratesbazar.com',         'Sam @ Rates Bazar',            'hello@em.ratesbazar.com',         'reply@em.ratesbazar.com',         '30 N Gould St Ste R, Sheridan, WY 82801', 'May 9 2026 expansion')
ON CONFLICT (brand_root) DO NOTHING`},

		// =====================================================================
		// May 9 2026 (B): warrantyforyou.com (single-brand follow-up to may09).
		// Same surgical pattern: 3 IPs harvested from over-provisioned mh-* ISP-tier
		// pools (Server B donor: mh apple/comcast/charter), renamed to
		// mta-wf-gn[1-3], placed in wf-general-pool. PMTA config on Server B
		// already updated (DKIM key + VMTA renames + new pool + reload).
		// Tracking + img CDN dedicated CloudFront distros provisioned in
		// us-east-1 (E19T9Q3SSOV4ET tracking, E3KPT8YQNLASCR img). SES inbound
		// MX swap + SES identity + receipt-rule recipient already live.
		// =====================================================================
		{"may09b_create_wf_general_pool", `INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'wf-general-pool', 'WarrantyForYou general ISP pool', 'dedicated', 'active', NOW(), NOW()
WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools p WHERE p.name = 'wf-general-pool' AND p.organization_id = '00000000-0000-0000-0000-000000000001')`},

		{"may09b_reassign_wf_harvested_ips", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.202', 'mta-wf-gn1.mail.em.warrantyforyou.com', 'wf-general-pool'),
            ('144.225.178.203', 'mta-wf-gn2.mail.em.warrantyforyou.com', 'wf-general-pool'),
            ('144.225.178.205', 'mta-wf-gn3.mail.em.warrantyforyou.com', 'wf-general-pool')
        ) AS t(ip_addr, hostname, pool_name)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses
               SET pool_id = pool_id_val,
                   hostname = rec.hostname,
                   status = 'active',
                   warmup_stage = COALESCE(NULLIF(warmup_stage, ''), 'early'),
                   updated_at = NOW()
             WHERE ip_address = rec.ip_addr::inet;
        END IF;
    END LOOP;
END $$`},

		{"may09b_seed_wf_sending_profile", `INSERT INTO mailing_sending_profiles (id, organization_id, name, vendor_type, from_name, from_email, reply_email, sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain, hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'WarrantyForYou PMTA', 'pmta', 'Warranty For You', 'hello@em.warrantyforyou.com', 'reply@em.warrantyforyou.com', 'em.warrantyforyou.com', '15.204.107.107', 587, 'http://15.204.107.107:19099', 't.em.warrantyforyou.com', 1500, 12000, 'wf-general-pool', 'wf', 'active', false, NOW(), NOW()
WHERE NOT EXISTS (
    SELECT 1 FROM mailing_sending_profiles p
    WHERE p.sending_domain = 'em.warrantyforyou.com'
      AND p.organization_id = '00000000-0000-0000-0000-000000000001'
)`},

		// Idempotent re-anchor (mirrors may09_reassert_pool_prefix).
		{"may09b_reassert_wf_pool_prefix", `UPDATE mailing_sending_profiles SET pool_prefix = 'wf', smtp_host = '15.204.107.107', api_endpoint = 'http://15.204.107.107:19099', ip_pool = 'wf-general-pool', tracking_domain = 't.em.warrantyforyou.com', updated_at = NOW()
WHERE sending_domain = 'em.warrantyforyou.com'
  AND vendor_type = 'pmta'
  AND organization_id = '00000000-0000-0000-0000-000000000001'
  AND (
        COALESCE(pool_prefix, '') != 'wf'
        OR COALESCE(smtp_host, '') != '15.204.107.107'
        OR COALESCE(api_endpoint, '') != 'http://15.204.107.107:19099'
        OR COALESCE(ip_pool, '') != 'wf-general-pool'
        OR COALESCE(tracking_domain, '') != 't.em.warrantyforyou.com'
  )`},

		// Persona alias for WF.
		{"may09b_seed_wf_persona_from_name", `UPDATE mailing_sending_profiles
SET from_name = 'Greg @ Warranty For You', updated_at = NOW()
WHERE sending_domain = 'em.warrantyforyou.com'
  AND vendor_type = 'pmta'
  AND organization_id = '00000000-0000-0000-0000-000000000001'
  AND COALESCE(from_name, '') = 'Warranty For You'`},

		// Image-CDN seed for WF — dedicated CloudFront distro from day one.
		{"may09b_seed_wf_img_domain", `INSERT INTO mailing_image_domains
(id, org_id, domain, verified, ssl_status, s3_bucket, cloudfront_distribution_id, cloudfront_domain, acm_cert_arn, last_verified_at, created_at, updated_at)
VALUES
    ('d0000000-0000-0000-0001-000000000024', '00000000-0000-0000-0000-000000000001', 'img.warrantyforyou.com', true, 'active', 'jarvis-image-cdn', 'E3KPT8YQNLASCR', 'dfe0srr0ch1xd.cloudfront.net', 'arn:aws:acm:us-east-1:146361001621:certificate/9b7aca67-9866-480e-82b5-c0ec40a3ca33', NOW(), NOW(), NOW())
ON CONFLICT (id) DO NOTHING`},

		// Idempotent re-anchor for WF image_domains row.
		{"may09b_reassert_wf_img_domain_dedicated", `UPDATE mailing_image_domains
SET cloudfront_distribution_id = 'E3KPT8YQNLASCR',
    cloudfront_domain          = 'dfe0srr0ch1xd.cloudfront.net',
    acm_cert_arn               = 'arn:aws:acm:us-east-1:146361001621:certificate/9b7aca67-9866-480e-82b5-c0ec40a3ca33',
    verified                   = true,
    ssl_status                 = 'active',
    last_verified_at           = NOW(),
    updated_at                 = NOW()
WHERE domain = 'img.warrantyforyou.com'
  AND (
        COALESCE(cloudfront_distribution_id, '') != 'E3KPT8YQNLASCR'
     OR COALESCE(cloudfront_domain, '')          != 'dfe0srr0ch1xd.cloudfront.net'
     OR COALESCE(acm_cert_arn, '')               != 'arn:aws:acm:us-east-1:146361001621:certificate/9b7aca67-9866-480e-82b5-c0ec40a3ca33'
     OR COALESCE(verified, false)                != true
     OR COALESCE(ssl_status, '')                 != 'active'
  )`},

		// Seed WF brand metadata.
		{"may09b_seed_wf_brand_metadata", `INSERT INTO mailing_brand_metadata
(brand_root, brand_code, brand_label, sending_domain, tracking_domain, image_domain, from_name, from_email, reply_email, physical_address, notes)
VALUES
    ('warrantyforyou.com', 'WF', 'Warranty For You', 'em.warrantyforyou.com', 't.em.warrantyforyou.com', 'img.warrantyforyou.com', 'Greg @ Warranty For You', 'hello@em.warrantyforyou.com', 'reply@em.warrantyforyou.com', '30 N Gould St Ste R, Sheridan, WY 82801', 'May 9 2026 (B) follow-up expansion to may09 batch')
ON CONFLICT (brand_root) DO NOTHING`},

		// Phase 9: ThrottleAgent state persistence
		{"create_throttle_agent_state", `CREATE TABLE IF NOT EXISTS mailing_engine_throttle_agent_state (
			isp TEXT PRIMARY KEY,
			current_rate_adj DOUBLE PRECISION NOT NULL DEFAULT 1.0,
			original_rate INT NOT NULL DEFAULT 0,
			last_stable_rate DOUBLE PRECISION NOT NULL DEFAULT 1.0,
			backoff_count INT NOT NULL DEFAULT 0,
			in_recovery BOOLEAN NOT NULL DEFAULT FALSE,
			recovery_started TIMESTAMPTZ,
			last_backoff_at TIMESTAMPTZ,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"add_escalation_cols_throttle_state", `DO $$ BEGIN
			ALTER TABLE mailing_engine_throttle_agent_state ADD COLUMN IF NOT EXISTS escalation_adj DOUBLE PRECISION NOT NULL DEFAULT 1.0;
			ALTER TABLE mailing_engine_throttle_agent_state ADD COLUMN IF NOT EXISTS escalation_cooldown_until TIMESTAMPTZ;
			ALTER TABLE mailing_engine_throttle_agent_state ADD COLUMN IF NOT EXISTS last_escalation_at TIMESTAMPTZ;
		END $$`},
		{"add_max_escalation_multiplier_isp_config", `ALTER TABLE mailing_engine_isp_config ADD COLUMN IF NOT EXISTS max_escalation_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1.5`},
		{"create_ip_throttle_state", `CREATE TABLE IF NOT EXISTS mailing_isp_ip_throttle_state (
			isp TEXT NOT NULL,
			ip_hostname TEXT NOT NULL,
			msgs_per_hour DOUBLE PRECISION NOT NULL,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (isp, ip_hostname)
		)`},
		{"create_data_pipeline_runs", `CREATE TABLE IF NOT EXISTS data_pipeline_runs (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			completed_at TIMESTAMPTZ,
			status TEXT NOT NULL DEFAULT 'running',
			files_processed INT DEFAULT 0,
			emails_total INT DEFAULT 0,
			emails_verified INT DEFAULT 0,
			emails_suppressed INT DEFAULT 0,
			emails_deduped INT DEFAULT 0,
			details JSONB DEFAULT '{}',
			error_message TEXT,
			notification_sent BOOLEAN DEFAULT false
		)`},
		{"create_data_pipeline_files", `CREATE TABLE IF NOT EXISTS data_pipeline_files (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			s3_key TEXT NOT NULL UNIQUE,
			isp_folder TEXT NOT NULL,
			isp_normalized TEXT NOT NULL,
			row_count INT,
			status TEXT NOT NULL DEFAULT 'available',
			run_id UUID,
			sending_domain TEXT,
			target_list_id UUID,
			verified_count INT DEFAULT 0,
			suppressed_count INT DEFAULT 0,
			deduped_count INT DEFAULT 0,
			processed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ DEFAULT NOW()
		)`},
		{"create_data_pipeline_domain_lists", `CREATE TABLE IF NOT EXISTS data_pipeline_domain_lists (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			sending_domain TEXT NOT NULL,
			isp TEXT NOT NULL,
			list_id UUID NOT NULL,
			created_at TIMESTAMPTZ DEFAULT NOW(),
			UNIQUE(sending_domain, isp)
		)`},
		// PRUNED (REQ-094, 2026-09-01): seed_pipeline_domain_lists. It has never
		// landed a row (prod `data_pipeline_domain_lists` has 25 rows, ZERO for
		// em.discountblog.com) and it cannot land as written: 6 of the 8 list
		// names it joins on are DUPLICATED in mailing_lists (e.g. two
		// 'Apple - Active - 1 03052026'), so the join yields two rows per
		// (sending_domain, isp) against this table's UNIQUE(sending_domain, isp)
		// with no ON CONFLICT clause. The sibling seed below
		// (seed_pipeline_domain_lists_mh_ht) works only because its names are
		// unique. Reviving this needs a deterministic list pick (id, not name)
		// plus ON CONFLICT DO NOTHING — an operator data decision, not a
		// migration edit.
		{"seed_pipeline_domain_lists_mh_ht", `
			INSERT INTO data_pipeline_domain_lists (sending_domain, isp, list_id)
			SELECT v.sending_domain, v.isp, l.id
			FROM (VALUES
				('em.ownmyhealth.net', 'yahoo', 'MH Yahoo'),
				('em.ownmyhealth.net', 'gmail', 'MH Gmail'),
				('em.ownmyhealth.net', 'microsoft', 'MH Msft'),
				('em.ownmyhealth.net', 'apple', 'MH Apple'),
				('em.ownmyhealth.net', 'comcast', 'MH Comcast'),
				('em.ownmyhealth.net', 'charter', 'MH Charter'),
				('em.ownmyhealth.net', 'att', 'MH Att'),
				('em.ownmyhealth.net', 'cox', 'MH Cox'),
				('em.ownmyhealth.net', 'other', 'MH Other'),
				('em.historythinking.com', 'yahoo', 'HT Yahoo'),
				('em.historythinking.com', 'gmail', 'HT Gmail'),
				('em.historythinking.com', 'microsoft', 'HT Msft'),
				('em.historythinking.com', 'apple', 'HT Apple'),
				('em.historythinking.com', 'comcast', 'HT Comcast'),
				('em.historythinking.com', 'charter', 'HT Charter'),
				('em.historythinking.com', 'att', 'HT Att'),
				('em.historythinking.com', 'cox', 'HT Cox'),
				('em.historythinking.com', 'other', 'HT Other'),
				('em.quizfiesta.com', 'yahoo', 'QF Yahoo - Active - 2 03092026'),
				('em.quizfiesta.com', 'gmail', 'QF Google - Active - 2 03092026'),
				('em.quizfiesta.com', 'microsoft', 'QF Microsoft - Active - 2 03092026'),
				('em.quizfiesta.com', 'apple', 'QF Apple - Active - 2 03092026'),
				('em.quizfiesta.com', 'comcast', 'QF Comcast - Active - 2 03092026'),
				('em.quizfiesta.com', 'charter', 'QF Charter - Active - 2 03092026'),
				('em.quizfiesta.com', 'cox', 'QF Cox - Active - 2 03092026')
			) AS v(sending_domain, isp, list_name)
			JOIN mailing_lists l ON l.name = v.list_name
			WHERE NOT EXISTS (
				SELECT 1 FROM data_pipeline_domain_lists dl
				WHERE dl.sending_domain = v.sending_domain AND dl.isp = v.isp
			)
		`},
		{"mark_used_charter_s3_files", `
			INSERT INTO data_pipeline_files (id, s3_key, isp_folder, isp_normalized, status, row_count, processed_at, created_at)
			VALUES
				(gen_random_uuid(), 'warmup-data/2026/Charter/Charter_001.csv', 'Charter', 'charter', 'processed', 10000, NOW(), NOW()),
				(gen_random_uuid(), 'warmup-data/2026/Charter/Charter_002.csv', 'Charter', 'charter', 'processed', 10000, NOW(), NOW())
			ON CONFLICT (s3_key) DO UPDATE SET status = 'processed', processed_at = NOW()
		`},
		{"update_isp_rates_8h_window_v2", `
			UPDATE mailing_engine_isp_config SET max_msg_rate = 2659 WHERE isp = 'microsoft' AND max_msg_rate < 2659;
			UPDATE mailing_engine_isp_config SET max_msg_rate = 1980 WHERE isp = 'yahoo'     AND max_msg_rate < 1980;
			UPDATE mailing_engine_isp_config SET max_msg_rate = 1610 WHERE isp = 'gmail'     AND max_msg_rate < 1610;
			UPDATE mailing_engine_isp_config SET max_msg_rate = 1040 WHERE isp = 'apple'     AND max_msg_rate < 1040;
		`},
		{"set_isp_rates_6h_spread_v1", `
			UPDATE mailing_engine_isp_config SET max_msg_rate = 870  WHERE isp = 'microsoft';
			UPDATE mailing_engine_isp_config SET max_msg_rate = 650  WHERE isp = 'yahoo';
			UPDATE mailing_engine_isp_config SET max_msg_rate = 525  WHERE isp = 'gmail';
			UPDATE mailing_engine_isp_config SET max_msg_rate = 340  WHERE isp = 'apple';
		`},
		{"fix_all_isp_pool_ips_warmup_v2", `
			UPDATE mailing_ip_addresses
			SET status = 'warmup',
			    warmup_daily_limit = GREATEST(COALESCE(warmup_daily_limit, 0), 10000),
			    warmup_stage = COALESCE(NULLIF(warmup_stage, ''), 'warming'),
			    updated_at = NOW()
			WHERE pool_id IN (
				SELECT id FROM mailing_ip_pools
				WHERE (name LIKE 'ht-%' OR name LIKE 'mh-%' OR name LIKE 'db-%' OR name LIKE 'qf-%')
				AND status = 'active'
			)
			AND status NOT IN ('active', 'warmup')
		`},

		// List dashboard performance indexes
		{"idx_subscribers_list_status", `CREATE INDEX IF NOT EXISTS idx_subscribers_list_status ON mailing_subscribers (list_id, status)`},
		{"idx_lists_visible_created", `CREATE INDEX IF NOT EXISTS idx_lists_visible_created ON mailing_lists (created_at DESC) WHERE COALESCE(is_visible, true) = true`},
		// RE-VEHICLED (REQ-094, 2026-09-01): idx_subscribers_audience_scan now
		// lives in concurrentIndexSpecs. It is a 4-column partial index over the
		// 18.4M-row mailing_subscribers heap — absent in prod (`pg_indexes` → 0)
		// because the in-line build was cancelled at 5s on every boot while
		// holding a SHARE lock that blocks writes to the subscriber table.

		{"create_audience_metrics_table", `
			CREATE TABLE IF NOT EXISTS mailing_audience_metrics (
				id                   INTEGER PRIMARY KEY DEFAULT 1,
				active_audience_60d  INTEGER NOT NULL DEFAULT 0,
				global_churn_pct     NUMERIC(6,3) NOT NULL DEFAULT 0,
				global_intro_pct     NUMERIC(6,3) NOT NULL DEFAULT 0,
				computed_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				CHECK (id = 1)
			)`},
		{"seed_audience_metrics_row", `
			INSERT INTO mailing_audience_metrics (id) VALUES (1) ON CONFLICT DO NOTHING`},

		// Per-cell audience cadence snapshot (2026-05-05). Materialised by
		// AdvancedMailingService.RefreshAudienceCadenceSnapshot every 15min.
		// Backs the /api/mailing/analytics/audience-cadence-by-cell endpoint
		// and the Audience Cadence frontend tab. See SCHEDULING_INTEGRITY_PLAYBOOK §15.
		{"create_audience_cadence_snapshot_table", `
			CREATE TABLE IF NOT EXISTS mailing_audience_cadence_snapshot (
				brand                   TEXT NOT NULL,
				sending_domain          TEXT NOT NULL,
				isp                     TEXT NOT NULL,
				touched_total           INTEGER NOT NULL DEFAULT 0,
				welcome_eligible_1_3    INTEGER NOT NULL DEFAULT 0,
				welcome_eligible_4_7    INTEGER NOT NULL DEFAULT 0,
				saturated               INTEGER NOT NULL DEFAULT 0,
				opener_pool             INTEGER NOT NULL DEFAULT 0,
				cold_never_opened       INTEGER NOT NULL DEFAULT 0,
				unsubscribed_30d        INTEGER NOT NULL DEFAULT 0,
				hard_bounced_30d        INTEGER NOT NULL DEFAULT 0,
				complained_30d          INTEGER NOT NULL DEFAULT 0,
				daily_unique_burn_7d    INTEGER NOT NULL DEFAULT 0,
				refreshed_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				PRIMARY KEY (sending_domain, isp)
			)`},
		{"idx_audience_cadence_snapshot_brand", `CREATE INDEX IF NOT EXISTS idx_audience_cadence_snapshot_brand ON mailing_audience_cadence_snapshot (brand)`},
		{"idx_audience_cadence_snapshot_refreshed", `CREATE INDEX IF NOT EXISTS idx_audience_cadence_snapshot_refreshed ON mailing_audience_cadence_snapshot (refreshed_at DESC)`},

		// =====================================================================
		// 2026-05-05 v2: Global per-ISP audience cadence snapshot.
		// =====================================================================
		// Replaces the per-(brand × ISP) snapshot above. Operator clarified that
		// the welcome pool is a SINGLE shared bucket across all four brands —
		// the deploy scripts hand the same six inclusion segments to every
		// brand and the planner shuffles by ISP across brands as it picks
		// recipients. The per-cell snapshot above double-counted subscribers
		// touched by multiple brands (one row per subscriber × sending_domain
		// in mailing_subscriber_domain_state). Real exhaustion question is
		// global per ISP. New table groups directly on subscriber → ISP and
		// pulls prior_sends from mailing_message_log (same source the planner
		// uses to enforce welcomeSaturationThreshold). Drop the old table to
		// prevent confusion — the new one is the only source of truth.
		{"drop_legacy_audience_cadence_snapshot", `DROP TABLE IF EXISTS mailing_audience_cadence_snapshot`},
		{"create_audience_cadence_isp_snapshot", `
			CREATE TABLE IF NOT EXISTS mailing_audience_cadence_isp_snapshot (
				isp                     TEXT PRIMARY KEY,
				pool_total              INTEGER NOT NULL DEFAULT 0,
				exempt_opened           INTEGER NOT NULL DEFAULT 0,
				retired_saturated       INTEGER NOT NULL DEFAULT 0,
				never_mailed            INTEGER NOT NULL DEFAULT 0,
				one_send_away           INTEGER NOT NULL DEFAULT 0,
				two_to_three_away       INTEGER NOT NULL DEFAULT 0,
				four_to_five_away       INTEGER NOT NULL DEFAULT 0,
				six_to_eight_away       INTEGER NOT NULL DEFAULT 0,
				daily_unique_burn_7d    INTEGER NOT NULL DEFAULT 0,
				unsubscribed_30d        INTEGER NOT NULL DEFAULT 0,
				hard_bounced_30d        INTEGER NOT NULL DEFAULT 0,
				complained_30d          INTEGER NOT NULL DEFAULT 0,
				refreshed_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
			)`},
		{"idx_audience_cadence_isp_snapshot_refreshed", `CREATE INDEX IF NOT EXISTS idx_audience_cadence_isp_snapshot_refreshed ON mailing_audience_cadence_isp_snapshot (refreshed_at DESC)`},

		// =====================================================================
		// Phase 12: Force-correct OVH→Yahoo and IPXO→non-Yahoo pool assignments.
		// Phase 10 migrations didn't take effect because of ordering issues.
		// =====================================================================
		{"phase12_force_ovh_to_db_yahoo", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'db-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.22.177'::inet, '15.204.22.178'::inet, '15.204.22.179'::inet, '15.204.22.180'::inet,
			                     '15.204.22.181'::inet, '15.204.22.182'::inet, '15.204.22.183'::inet, '15.204.22.184'::inet)`},
		{"phase12_force_ovh_to_qf_yahoo", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'qf-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.22.185'::inet, '15.204.22.186'::inet, '15.204.22.187'::inet, '15.204.22.188'::inet,
			                     '15.204.22.189'::inet, '15.204.22.190'::inet, '15.204.22.191'::inet)`},
		{"phase12_force_ovh_to_ht_yahoo", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'ht-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.38.160'::inet, '15.204.38.161'::inet, '15.204.38.162'::inet, '15.204.38.163'::inet,
			                     '15.204.38.164'::inet, '15.204.38.165'::inet, '15.204.38.166'::inet, '15.204.38.167'::inet)`},
		{"phase12_force_ovh_to_mh_yahoo", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'mh-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.38.168'::inet, '15.204.38.169'::inet, '15.204.38.170'::inet, '15.204.38.171'::inet,
			                     '15.204.38.172'::inet, '15.204.38.173'::inet, '15.204.38.174'::inet, '15.204.38.175'::inet)`},
		{"phase12_ipxo_out_of_yahoo", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.7',   'db-gmail-pool'),
            ('144.225.178.8',   'db-msft-pool'),
            ('144.225.178.9',   'db-apple-pool'),
            ('144.225.178.10',  'db-comcast-pool'),
            ('144.225.178.11',  'db-general-pool'),
            ('144.225.178.12',  'db-charter-pool'),
            -- .13 reserved for db-yahoo-pool (Phase 14)
            ('144.225.178.71',  'qf-gmail-pool'),
            ('144.225.178.72',  'qf-msft-pool'),
            ('144.225.178.73',  'qf-apple-pool'),
            ('144.225.178.74',  'qf-comcast-pool'),
            ('144.225.178.75',  'qf-general-pool'),
            ('144.225.178.76',  'qf-charter-pool'),
            -- .77 reserved for qf-yahoo-pool (Phase 14)
            ('144.225.178.136', 'ht-gmail-pool'),
            ('144.225.178.137', 'ht-msft-pool'),
            ('144.225.178.138', 'ht-apple-pool'),
            ('144.225.178.139', 'ht-comcast-pool'),
            ('144.225.178.140', 'ht-general-pool'),
            ('144.225.178.141', 'ht-charter-pool'),
            ('144.225.178.142', 'ht-general-pool'),
            -- .143 reserved for ht-yahoo-pool (Phase 14)
            ('144.225.178.200', 'mh-gmail-pool'),
            ('144.225.178.201', 'mh-msft-pool'),
            ('144.225.178.202', 'mh-apple-pool'),
            ('144.225.178.203', 'mh-comcast-pool'),
            ('144.225.178.204', 'mh-general-pool'),
            ('144.225.178.205', 'mh-charter-pool'),
            ('144.225.178.206', 'mh-general-pool')
            -- .207 reserved for mh-yahoo-pool (Phase 14)
        ) AS t(ip_addr, pool_name)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
            WHERE ip_address = rec.ip_addr::inet;
        END IF;
    END LOOP;
END $$`},

		// Phase 13: Pause all OVH IPs — all production sending now uses IPXO only.
		{"phase13_pause_all_ovh_ips", `UPDATE mailing_ip_addresses
			SET status = 'paused', updated_at = NOW()
			WHERE ip_address <<= '15.204.22.176/28'::inet
			  AND status NOT IN ('paused', 'cold')`},
		{"phase13_pause_all_ovh_ips_block2", `UPDATE mailing_ip_addresses
			SET status = 'paused', updated_at = NOW()
			WHERE ip_address <<= '15.204.38.160/28'::inet
			  AND status NOT IN ('paused', 'cold')`},

		// Phase 14: Assign 1 IPXO IP per brand to each Yahoo pool.
		// Phase 12 moved all IPXO Yahoo IPs to non-Yahoo pools; Phase 13 paused the
		// OVH IPs that replaced them. Net result: Yahoo pools had 0 active IPs.
		// This restores 1 dedicated Yahoo IP per brand from the general pool.
		{"phase14_yahoo_ip_db", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'db-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    updated_at = NOW()
			WHERE ip_address = '144.225.178.13'::inet
			  AND pool_id != (SELECT id FROM mailing_ip_pools WHERE name = 'db-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"phase14_yahoo_ip_qf", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'qf-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    updated_at = NOW()
			WHERE ip_address = '144.225.178.77'::inet
			  AND pool_id != (SELECT id FROM mailing_ip_pools WHERE name = 'qf-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"phase14_yahoo_ip_ht", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'ht-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    updated_at = NOW()
			WHERE ip_address = '144.225.178.143'::inet
			  AND pool_id != (SELECT id FROM mailing_ip_pools WHERE name = 'ht-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},
		{"phase14_yahoo_ip_mh", `UPDATE mailing_ip_addresses
			SET pool_id = (SELECT id FROM mailing_ip_pools WHERE name = 'mh-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'),
			    updated_at = NOW()
			WHERE ip_address = '144.225.178.207'::inet
			  AND pool_id != (SELECT id FROM mailing_ip_pools WHERE name = 'mh-yahoo-pool' AND organization_id = '00000000-0000-0000-0000-000000000001')`},

		// Phase 15: Raise Yahoo pool IP warmup limits to 5000/day for seed campaigns.
		{"phase15_yahoo_warmup_db", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000, updated_at = NOW() WHERE ip_address = '144.225.178.13'::inet AND warmup_daily_limit < 5000`},
		{"phase15_yahoo_warmup_qf", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000, updated_at = NOW() WHERE ip_address = '144.225.178.77'::inet AND warmup_daily_limit < 5000`},
		{"phase15_yahoo_warmup_ht", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000, updated_at = NOW() WHERE ip_address = '144.225.178.143'::inet AND warmup_daily_limit < 5000`},
		{"phase15_yahoo_warmup_mh", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000, updated_at = NOW() WHERE ip_address = '144.225.178.207'::inet AND warmup_daily_limit < 5000`},

		// Phase 16: Fix welcome campaigns missing ISP quotas.
		// Welcome campaigns created dynamically lack the isp_quotas key in esp_quotas,
		// making them invisible to the ISP dispatch loop (send_worker.go:550-556).
		// After 10 min idle, the orphan check marks them 'failed'.
		// Fix: add proper ISP quotas (8 ISPs, no Gmail/Yahoo — 3rd party warming),
		// reset failed → scheduled for immediate pickup.

		// Apr 10 (Day 3, factor 1.331): all failed Welcome campaigns → reset & send now
		{"phase16_welcome_quotas_apr10", `UPDATE mailing_campaigns
			SET esp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":2660},{"isp":"Apple","volume":2200},{"isp":"Comcast","volume":870},{"isp":"Charter","volume":700},{"isp":"ATT","volume":470},{"isp":"AOL","volume":470},{"isp":"Cox","volume":470},{"isp":"Other","volume":700}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    isp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":2660},{"isp":"Apple","volume":2200},{"isp":"Comcast","volume":870},{"isp":"Charter","volume":700},{"isp":"ATT","volume":470},{"isp":"AOL","volume":470},{"isp":"Cox","volume":470},{"isp":"Other","volume":700}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    status = 'scheduled',
			    scheduled_at = NOW(),
			    started_at = NULL,
			    completed_at = NULL,
			    updated_at = NOW()
			WHERE name ILIKE '%Welcome%'
			  AND status = 'failed'
			  AND (esp_quotas IS NULL OR NOT (esp_quotas ? 'isp_quotas'))`},

		// Phase 16b: Re-schedule welcome campaigns stuck with scheduled_at in the past.
		// markCampaignsAsPreparing requires scheduled_at > NOW(). Phase 16 set NOW()
		// which is already past by the time the scheduler polls.
		{"phase16b_welcome_reschedule", `UPDATE mailing_campaigns
			SET scheduled_at = NOW() + INTERVAL '2 minutes',
			    updated_at = NOW()
			WHERE name ILIKE '%Welcome%'
			  AND status = 'scheduled'
			  AND scheduled_at <= NOW()
			  AND esp_quotas ? 'isp_quotas'`},

		// Apr 11 (Day 4, factor 1.464): scheduled Welcome campaigns for Apr 11
		{"phase16_welcome_quotas_apr11", `UPDATE mailing_campaigns
			SET esp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":2930},{"isp":"Apple","volume":2420},{"isp":"Comcast","volume":950},{"isp":"Charter","volume":770},{"isp":"ATT","volume":510},{"isp":"AOL","volume":510},{"isp":"Cox","volume":510},{"isp":"Other","volume":770}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    isp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":2930},{"isp":"Apple","volume":2420},{"isp":"Comcast","volume":950},{"isp":"Charter","volume":770},{"isp":"ATT","volume":510},{"isp":"AOL","volume":510},{"isp":"Cox","volume":510},{"isp":"Other","volume":770}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    updated_at = NOW()
			WHERE name ILIKE '%Welcome%'
			  AND status IN ('scheduled', 'failed')
			  AND scheduled_at::date = '2026-04-11'
			  AND (esp_quotas IS NULL OR NOT (esp_quotas ? 'isp_quotas'))`},

		// Apr 12 (Day 5, factor 1.611): scheduled Welcome campaigns for Apr 12
		{"phase16_welcome_quotas_apr12", `UPDATE mailing_campaigns
			SET esp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":3220},{"isp":"Apple","volume":2660},{"isp":"Comcast","volume":1050},{"isp":"Charter","volume":850},{"isp":"ATT","volume":560},{"isp":"AOL","volume":560},{"isp":"Cox","volume":560},{"isp":"Other","volume":850}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    isp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":3220},{"isp":"Apple","volume":2660},{"isp":"Comcast","volume":1050},{"isp":"Charter","volume":850},{"isp":"ATT","volume":560},{"isp":"AOL","volume":560},{"isp":"Cox","volume":560},{"isp":"Other","volume":850}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    updated_at = NOW()
			WHERE name ILIKE '%Welcome%'
			  AND status IN ('scheduled', 'failed')
			  AND scheduled_at::date = '2026-04-12'
			  AND (esp_quotas IS NULL OR NOT (esp_quotas ? 'isp_quotas'))`},

		// Apr 13 (Day 6, factor 1.772): scheduled Welcome campaigns for Apr 13
		{"phase16_welcome_quotas_apr13", `UPDATE mailing_campaigns
			SET esp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":3540},{"isp":"Apple","volume":2920},{"isp":"Comcast","volume":1150},{"isp":"Charter","volume":930},{"isp":"ATT","volume":620},{"isp":"AOL","volume":620},{"isp":"Cox","volume":620},{"isp":"Other","volume":930}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    isp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":3540},{"isp":"Apple","volume":2920},{"isp":"Comcast","volume":1150},{"isp":"Charter","volume":930},{"isp":"ATT","volume":620},{"isp":"AOL","volume":620},{"isp":"Cox","volume":620},{"isp":"Other","volume":930}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    updated_at = NOW()
			WHERE name ILIKE '%Welcome%'
			  AND status IN ('scheduled', 'failed')
			  AND scheduled_at::date = '2026-04-13'
			  AND (esp_quotas IS NULL OR NOT (esp_quotas ? 'isp_quotas'))`},

		// Apr 14 (Day 7, factor 1.949): scheduled Welcome campaigns for Apr 14
		{"phase16_welcome_quotas_apr14", `UPDATE mailing_campaigns
			SET esp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":3900},{"isp":"Apple","volume":3220},{"isp":"Comcast","volume":1270},{"isp":"Charter","volume":1020},{"isp":"ATT","volume":680},{"isp":"AOL","volume":680},{"isp":"Cox","volume":680},{"isp":"Other","volume":1020}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    isp_quotas = '{"isp_quotas":[{"isp":"Microsoft","volume":3900},{"isp":"Apple","volume":3220},{"isp":"Comcast","volume":1270},{"isp":"Charter","volume":1020},{"isp":"ATT","volume":680},{"isp":"AOL","volume":680},{"isp":"Cox","volume":680},{"isp":"Other","volume":1020}],"target_isps":["microsoft","apple","comcast","charter","att","aol","cox","other"],"execution_mode":"wave"}'::jsonb,
			    updated_at = NOW()
			WHERE name ILIKE '%Welcome%'
			  AND status IN ('scheduled', 'failed')
			  AND scheduled_at::date = '2026-04-14'
			  AND (esp_quotas IS NULL OR NOT (esp_quotas ? 'isp_quotas'))`},

		// === GHOST VISITOR TRACKING INFRASTRUCTURE ===
		{"create_mailing_subscriber_tags", `CREATE TABLE IF NOT EXISTS mailing_subscriber_tags (
			subscriber_id UUID NOT NULL REFERENCES mailing_subscribers(id) ON DELETE CASCADE,
			tag TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (subscriber_id, tag)
		)`},
		{"idx_subscriber_tags_tag", `CREATE INDEX IF NOT EXISTS idx_subscriber_tags_tag ON mailing_subscriber_tags (tag)`},

		{"idx_subscriber_events_recon", `CREATE INDEX IF NOT EXISTS idx_subscriber_events_recon ON subscriber_events (subscriber_id, source, event_at) WHERE source IN ('site','site_beacon')`},
		{"idx_tracking_events_recon", `CREATE INDEX IF NOT EXISTS idx_tracking_events_recon ON mailing_tracking_events (subscriber_id, event_type, event_at)`},

		// PRUNED (REQ-094, 2026-09-01): seed_ghost_visitor_segment_row — it can
		// never succeed. It inserts segment_type 'system', but
		// `mailing_segments_segment_type_check` allows only ('dynamic','static')
		// (pg_get_constraintdef, prod 2026-09-01), so every boot logs
		// `ERROR pq: new row for relation "mailing_segments" violates check
		// constraint "mailing_segments_segment_type_check"` and prod has 0 rows
		// named 'Ghost Visitors (System)'. The companion entry below is
		// therefore also inert (it selects that segment by name). Fixing the
		// feature means widening the CHECK — and mailing_segments is owned by
		// apex_admin, so that is not this connection's to do (CLAUDE.md §4
		// companion-table pattern).
		{"seed_ghost_visitor_segment_query", `
			INSERT INTO mailing_system_segments (segment_id, system_query)
			SELECT ms.id,
				'SELECT COUNT(DISTINCT s.id) FROM mailing_subscribers s WHERE s.organization_id = $1 AND s.status = ''confirmed'' AND EXISTS (SELECT 1 FROM subscriber_events se WHERE se.subscriber_id = s.id AND se.source IN (''site'',''site_beacon'') AND se.event_type = ''page_view'' AND se.event_at > NOW() - INTERVAL ''30 days'') AND NOT EXISTS (SELECT 1 FROM mailing_tracking_events te WHERE te.subscriber_id = s.id AND te.event_type = ''clicked'' AND te.event_at > NOW() - INTERVAL ''45 days'')'
			FROM mailing_segments ms
			WHERE ms.name = 'Ghost Visitors (System)'
				AND NOT EXISTS (SELECT 1 FROM mailing_system_segments WHERE segment_id = ms.id)
		`},

		// Deliverability remediation: add revision numbering and compliance metadata to mailing_templates
		{"add_template_version_col", `ALTER TABLE mailing_templates ADD COLUMN IF NOT EXISTS version INTEGER DEFAULT 1`},
		{"add_template_compliance_status_col", `ALTER TABLE mailing_templates ADD COLUMN IF NOT EXISTS compliance_status TEXT DEFAULT 'unchecked'`},
		{"add_template_compliance_warnings_col", `ALTER TABLE mailing_templates ADD COLUMN IF NOT EXISTS compliance_warnings JSONB DEFAULT '[]'`},

		// Brand-aligned tracking domains: replace projectjarvis.io with per-brand subdomains
		{"tracking_domain_discountblog", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.discountblog.com', updated_at = NOW() WHERE sending_domain = 'em.discountblog.com' AND tracking_domain = 'projectjarvis.io'`},
		{"tracking_domain_historythinking", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.historythinking.com', updated_at = NOW() WHERE sending_domain = 'em.historythinking.com' AND tracking_domain = 'projectjarvis.io'`},
		{"tracking_domain_myownhealth", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.myownhealth.net', updated_at = NOW() WHERE sending_domain = 'em.myownhealth.net' AND tracking_domain = 'projectjarvis.io'`},
		{"tracking_domain_quizfiesta", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.quizfiesta.com', updated_at = NOW() WHERE sending_domain = 'em.quizfiesta.com' AND tracking_domain = 'projectjarvis.io'`},

		// Hardened: enforce correct tracking_domain for ALL profiles regardless of current value
		{"tracking_domain_enforce_db", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.discountblog.com', updated_at = NOW() WHERE sending_domain = 'em.discountblog.com' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 'trk.em.discountblog.com')`},
		{"tracking_domain_enforce_qf", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.quizfiesta.com', updated_at = NOW() WHERE sending_domain = 'em.quizfiesta.com' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 'trk.em.quizfiesta.com')`},
		{"tracking_domain_enforce_ht", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.historythinking.com', updated_at = NOW() WHERE sending_domain = 'em.historythinking.com' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 'trk.em.historythinking.com')`},
		{"tracking_domain_enforce_mh", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.em.myownhealth.net', updated_at = NOW() WHERE sending_domain = 'em.myownhealth.net' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 'trk.em.myownhealth.net')`},
		{"tracking_domain_enforce_m_db", `UPDATE mailing_sending_profiles SET tracking_domain = 'trk.m.discountblog.com', updated_at = NOW() WHERE sending_domain = 'm.discountblog.com' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 'trk.m.discountblog.com')`},

		// Migrate DB/QF tracking domains from trk.em.* (unknown CloudFront account)
		// to t.em.* (jamesventure CloudFront account). Runs after old enforce entries.
		{"tracking_domain_migrate_db_v2", `UPDATE mailing_sending_profiles SET tracking_domain = 't.em.discountblog.com', updated_at = NOW() WHERE sending_domain = 'em.discountblog.com' AND tracking_domain != 't.em.discountblog.com'`},
		{"tracking_domain_migrate_qf_v2", `UPDATE mailing_sending_profiles SET tracking_domain = 't.em.quizfiesta.com', updated_at = NOW() WHERE sending_domain = 'em.quizfiesta.com' AND tracking_domain != 't.em.quizfiesta.com'`},
		{"tracking_domain_migrate_m_db_v2", `UPDATE mailing_sending_profiles SET tracking_domain = 't.m.discountblog.com', updated_at = NOW() WHERE sending_domain = 'm.discountblog.com' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 't.m.discountblog.com')`},
		{"tracking_domain_migrate_m_qf_v2", `UPDATE mailing_sending_profiles SET tracking_domain = 't.m.quizfiesta.com', updated_at = NOW() WHERE sending_domain = 'm.quizfiesta.com' AND (tracking_domain IS NULL OR tracking_domain = '' OR tracking_domain != 't.m.quizfiesta.com')`},

		// m.* SES relay profiles route through the same PMTA server and
		// ISP pool infrastructure as their em.* counterparts. These must
		// be in runStartupMigrations (not runAdminMigrations) because
		// DB_ADMIN_URL is not set in production ECS.
		// SES relay: Create the ses-relay-pool and virtual IP entries so the
		// send worker can resolve VMTA "ses-relay" for m.* profiles.
		// The actual relay routing happens in PMTA config (smtp-hosts → SES).
		{"ses_relay_pool_create_v2", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_a_id UUID;
    pool_b_id UUID;
BEGIN
    -- Create ses-relay pool for Server A (DB/QF brands)
    INSERT INTO mailing_ip_pools (id, organization_id, name, status, created_at, updated_at)
    SELECT gen_random_uuid(), org_id, 'ses-relay-a', 'active', NOW(), NOW()
    WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ses-relay-a' AND organization_id = org_id);
    SELECT id INTO pool_a_id FROM mailing_ip_pools WHERE name = 'ses-relay-a' AND organization_id = org_id;

    -- Create ses-relay pool for Server B (HT/MH brands)
    INSERT INTO mailing_ip_pools (id, organization_id, name, status, created_at, updated_at)
    SELECT gen_random_uuid(), org_id, 'ses-relay-b', 'active', NOW(), NOW()
    WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools WHERE name = 'ses-relay-b' AND organization_id = org_id);
    SELECT id INTO pool_b_id FROM mailing_ip_pools WHERE name = 'ses-relay-b' AND organization_id = org_id;

    -- Virtual IP for Server A relay VMTA (hostname drives VMTA selection)
    INSERT INTO mailing_ip_addresses (id, organization_id, pool_id, ip_address, hostname, status,
        warmup_daily_limit, warmup_stage, warmup_day, hosting_provider, acquisition_type,
        rdns_verified, reputation_score, created_at, updated_at)
    SELECT gen_random_uuid(), org_id, pool_a_id, '15.204.101.125'::inet,
           'ses-relay.mail.projectjarvis.io', 'active',
           50000, 'mature', 999, 'OVH', 'purchased', true, 100.0, NOW(), NOW()
    WHERE pool_a_id IS NOT NULL
      AND NOT EXISTS (SELECT 1 FROM mailing_ip_addresses WHERE hostname = 'ses-relay.mail.projectjarvis.io' AND pool_id = pool_a_id);

    -- Virtual IP for Server B relay VMTA
    INSERT INTO mailing_ip_addresses (id, organization_id, pool_id, ip_address, hostname, status,
        warmup_daily_limit, warmup_stage, warmup_day, hosting_provider, acquisition_type,
        rdns_verified, reputation_score, created_at, updated_at)
    SELECT gen_random_uuid(), org_id, pool_b_id, '15.204.107.107'::inet,
           'ses-relay.mail.projectjarvis.io', 'active',
           50000, 'mature', 999, 'OVH', 'purchased', true, 100.0, NOW(), NOW()
    WHERE pool_b_id IS NOT NULL
      AND NOT EXISTS (SELECT 1 FROM mailing_ip_addresses WHERE hostname = 'ses-relay.mail.projectjarvis.io' AND pool_id = pool_b_id);
END $$`},
		// Route m.* profiles through SES relay pools (empty pool_prefix = direct pool join)
		{"ses_relay_m_profiles", `DO $$
BEGIN
    UPDATE mailing_sending_profiles SET ip_pool = 'ses-relay-a', pool_prefix = ''
    WHERE sending_domain = 'm.discountblog.com' AND vendor_type = 'pmta'
      AND (ip_pool != 'ses-relay-a' OR pool_prefix != '' OR pool_prefix IS NULL);
    UPDATE mailing_sending_profiles SET ip_pool = 'ses-relay-a', pool_prefix = ''
    WHERE sending_domain = 'm.quizfiesta.com' AND vendor_type = 'pmta'
      AND (ip_pool != 'ses-relay-a' OR pool_prefix != '' OR pool_prefix IS NULL);
    -- HT/MH route through their per-brand tenant pools, NOT ses-relay-b.
    -- PMTA Server B has NO virtual-mta named ses-relay-b (only ht-ses-pool
    -- and mh-ses-pool); pinning these to ses-relay-b makes every send fail
    -- with a 554 "specified Virtual MTA ses-relay-b does not exist" reject.
    -- This MUST match fix_ht_mh_ses_tenant_ip_pool — otherwise whichever of the
    -- two migrations runs last on boot wins, and the bug silently returns.
    UPDATE mailing_sending_profiles SET ip_pool = 'ht-ses-pool', pool_prefix = ''
    WHERE sending_domain = 'm.historythinking.com' AND vendor_type = 'pmta'
      AND (ip_pool != 'ht-ses-pool' OR pool_prefix != '' OR pool_prefix IS NULL);
    UPDATE mailing_sending_profiles SET ip_pool = 'mh-ses-pool', pool_prefix = ''
    WHERE sending_domain = 'm.myownhealth.net' AND vendor_type = 'pmta'
      AND (ip_pool != 'mh-ses-pool' OR pool_prefix != '' OR pool_prefix IS NULL);
END $$`},

		// ── Audience architecture refactor: add finalizing_audience status ──
		{"drop_status_chk_v2", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_status_check`},
		// PRUNED (REQ-094, 2026-09-01): readd_status_chk_v2 — the v2 twin of
		// readd_status_chk (~3600 lines above); identical statement, identical
		// evidence (constraint absent in prod, validating ADD CONSTRAINT on a
		// 401k-row hot table cancelled at 5s every boot). drop_status_chk_v2
		// immediately above stays, so the end state is unchanged.

		// ── Segment pre-materialization table ──
		{"create_segment_members", `CREATE TABLE IF NOT EXISTS mailing_segment_members (
			segment_id UUID NOT NULL,
			subscriber_id UUID NOT NULL,
			email TEXT NOT NULL,
			materialized_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (segment_id, subscriber_id)
		)`},
		{"idx_segment_members_lookup", `CREATE INDEX IF NOT EXISTS idx_segment_members_lookup ON mailing_segment_members(segment_id, email)`},
		{"idx_tracking_events_segment", `CREATE INDEX IF NOT EXISTS idx_tracking_events_segment ON mailing_tracking_events (subscriber_id, event_type, sending_domain, event_at)`},
		{"idx_tracking_events_segment_v2", `CREATE INDEX IF NOT EXISTS idx_tracking_events_segment_v2 ON mailing_tracking_events (event_type, event_at, sending_domain, subscriber_id)`},

		// ── Verified Humans human-ledger (docs/JAOS/core.md §14, operator 2026-07-16) ──
		// The indefinite (no-window) third dimension of the engaged-first anchor:
		// recency-openers ∪ recency-clickers ∪ VERIFIED-HUMANS-EVER. One
		// "<brand> Verified Humans" segment per brand, whose MEMBERS are written
		// (add-only, never removed) by VerifiedHumansLedgerWorker — NOT by the
		// SegmentMaterializer, whose DELETE+INSERT rebuild cannot express the
		// verdict-human-ever predicate and would drop humans whose events aged out
		// of the month-partitioned events table.
		//
		// The segments are seeded segment_type='static' + keep_active=TRUE: the two
		// flags that keep them out of BOTH the nightly SegmentMaterializer
		// (segment_type='dynamic' only) AND SegmentCleanupWorker.purgeStaticSnapshots
		// (which hard-deletes static snapshots UNLESS keep_active — segment_cleanup.go
		// :506). keep_active also exempts them from the staleness-inactivation path
		// (:272). The planner streams members straight from mailing_segment_members
		// (pmta_campaign_planner.go ~1100), so segment_type is irrelevant to
		// consumption and 'static' works end-to-end.
		//
		// Coverage/resume high-water mark for the worker. App-user-owned companion
		// table (mailing_segments is apex_admin-owned; this avoids any ALTER).
		{"create_verified_humans_ledger_progress", `CREATE TABLE IF NOT EXISTS mailing_verified_humans_ledger_progress (
			segment_id UUID PRIMARY KEY,
			sending_domain TEXT NOT NULL,
			scanned_through TIMESTAMPTZ,
			last_added INTEGER NOT NULL DEFAULT 0,
			total_members BIGINT NOT NULL DEFAULT 0,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Seed one "<brand> Verified Humans" per brand, DERIVED from the existing
		// "<brand> 7D Openers" segments so the brand token matches EXACTLY what the
		// board resolves via audience.match (same token → same name family) and the
		// per-brand sending_domain is copied from the opener's own condition (the
		// worker reads it back to scope its verdict scan). Global openers (no
		// sending_domain condition) are excluded — the ledger is per-brand only.
		// Idempotent via the NOT EXISTS guard; DISTINCT dedupes duplicate openers.
		{"seed_verified_humans_segments", `
			INSERT INTO mailing_segments (
				id, organization_id, name, description, segment_type, conditions,
				status, keep_active, category, subscriber_count, created_at, updated_at
			)
			SELECT gen_random_uuid(), t.organization_id,
				t.prefix || ' Verified Humans',
				'Permanent human ledger: every subscriber with >=1 verdict-human open/click EVER on ' || t.domain || ' sends. Accretive (add-only, never removed); maintained by VerifiedHumansLedgerWorker. The indefinite third dimension of the engaged-first anchor.',
				'static',
				jsonb_build_array(jsonb_build_object('group', 0, 'field', 'sending_domain', 'operator', 'equals', 'value', t.domain)),
				'active', TRUE, 'cohort_static', 0, NOW(), NOW()
			FROM (
				SELECT DISTINCT op.organization_id,
					regexp_replace(op.name, ' 7D Openers$', '') AS prefix,
					(SELECT e.value->>'value'
					   FROM jsonb_array_elements(op.conditions) e
					  WHERE e.value->>'field' = 'sending_domain'
					  LIMIT 1) AS domain
				FROM mailing_segments op
				WHERE op.name ~ ' 7D Openers$'
				  AND op.status = 'active'
			) t
			WHERE t.domain IS NOT NULL AND t.domain <> ''
			  AND NOT EXISTS (
				SELECT 1 FROM mailing_segments m
				WHERE m.organization_id = t.organization_id
				  AND m.name = t.prefix || ' Verified Humans'
			)
		`},

		// Reset campaigns orphaned in 'preparing' by a previous crash/deploy.
		{"reset_stale_preparing_v1", `UPDATE mailing_campaigns SET status = 'finalizing_audience', updated_at = NOW() WHERE status = 'preparing' AND updated_at < NOW() - INTERVAL '45 minutes'`},

		// ── Suppression worker infrastructure (Phase: sunset suppression) ──

		// Tracking event partitions (monthly range on event_at)
		{"create_tracking_partition_apr26", `CREATE TABLE IF NOT EXISTS mailing_tracking_events_2026_04 PARTITION OF mailing_tracking_events FOR VALUES FROM ('2026-04-01') TO ('2026-05-01')`},
		{"create_tracking_partition_may26", `CREATE TABLE IF NOT EXISTS mailing_tracking_events_2026_05 PARTITION OF mailing_tracking_events FOR VALUES FROM ('2026-05-01') TO ('2026-06-01')`},
		{"create_tracking_partition_jun26", `CREATE TABLE IF NOT EXISTS mailing_tracking_events_2026_06 PARTITION OF mailing_tracking_events FOR VALUES FROM ('2026-06-01') TO ('2026-07-01')`},
		{"create_tracking_partition_jul26", `CREATE TABLE IF NOT EXISTS mailing_tracking_events_2026_07 PARTITION OF mailing_tracking_events FOR VALUES FROM ('2026-07-01') TO ('2026-08-01')`},

		// base_domain column on sending profiles for reliable brand discovery
		{"add_sending_profile_base_domain", `ALTER TABLE mailing_sending_profiles ADD COLUMN IF NOT EXISTS base_domain TEXT`},
		{"backfill_sending_profile_base_domain", `UPDATE mailing_sending_profiles SET base_domain = REGEXP_REPLACE(sending_domain, '^(em\.|m\.)','') WHERE base_domain IS NULL AND sending_domain IS NOT NULL`},

		// Run-tracking table for suppression list worker (prevents duplicate runs)
		{"create_suppression_list_runs", `CREATE TABLE IF NOT EXISTS suppression_list_runs (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			brand TEXT NOT NULL,
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			completed_at TIMESTAMPTZ,
			suppressed_count INTEGER DEFAULT 0,
			status TEXT DEFAULT 'running',
			error_message TEXT
		)`},
		{"idx_suppression_list_runs_brand", `CREATE INDEX IF NOT EXISTS idx_suppression_list_runs_brand ON suppression_list_runs(brand, started_at DESC)`},

		// One-off: requeue two failed campaigns for audience finalization after pipeline hardening.
		{"drop_status_check_constraint", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_status_check`},
		{"requeue_failed_campaigns_apr03_v2", `UPDATE mailing_campaigns SET status = 'finalizing_audience', updated_at = NOW() WHERE id IN ('9f4ed554-9c55-4995-add9-b6481e8798b9','bfb79e54-ff6b-409b-861b-d54889199039') AND status IN ('draft','scheduled','failed')`},
		{"requeue_failed_campaigns_apr03_v3", `UPDATE mailing_campaigns SET status = 'finalizing_audience', updated_at = NOW() WHERE id IN ('9f4ed554-9c55-4995-add9-b6481e8798b9','bfb79e54-ff6b-409b-861b-d54889199039') AND status = 'failed'`},
		{"requeue_failed_campaigns_apr03_v4", `UPDATE mailing_campaigns SET status = 'finalizing_audience', updated_at = NOW() WHERE id IN ('9f4ed554-9c55-4995-add9-b6481e8798b9','bfb79e54-ff6b-409b-861b-d54889199039') AND status = 'failed'`},

		// One-off: fix f5f8f4e5 that was marked failed due to race between 2 AudienceWorkers.
		{"fix_f5f8f4e5_to_scheduled", `UPDATE mailing_campaigns SET status = 'scheduled', updated_at = NOW() WHERE id = 'f5f8f4e5-e3b3-43f1-ac77-137fe8a41539' AND status = 'failed'`},

		// One-off: requeue all 8 cancelled April-4 campaigns for audience finalization.
		{"requeue_apr04_cancelled_campaigns", `UPDATE mailing_campaigns SET status = 'finalizing_audience', updated_at = NOW() WHERE id IN (
			'95d75b85-2712-456b-9d9a-1e8c2053633a',
			'bf294b87-26e7-4906-9fe1-d95c7ff1eb09',
			'50213f15-451b-479f-acdd-8fd0a414298f',
			'9c20495e-28f5-438c-a01d-c8c804e05453',
			'9f4ed554-9c55-4995-add9-b6481e8798b9',
			'bfb79e54-ff6b-409b-861b-d54889199039',
			'365a6ca0-1e74-4ac5-b3d5-3c25f56ed715',
			'f5f8f4e5-e3b3-43f1-ac77-137fe8a41539'
		) AND status = 'cancelled'`},

		// Source-level quality tracking: stores per-list quality metrics after campaigns complete.
		{"create_list_quality_metrics", `CREATE TABLE IF NOT EXISTS mailing_list_quality_metrics (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			list_id UUID NOT NULL,
			campaign_id UUID,
			evaluated_at TIMESTAMPTZ DEFAULT NOW(),
			total_sent INTEGER DEFAULT 0,
			delivered INTEGER DEFAULT 0,
			bounced INTEGER DEFAULT 0,
			complained INTEGER DEFAULT 0,
			acceptance_rate NUMERIC(5,4) DEFAULT 0,
			complaint_rate NUMERIC(7,6) DEFAULT 0,
			bounce_rate NUMERIC(5,4) DEFAULT 0
		)`},
		{"idx_list_quality_metrics_list", `CREATE INDEX IF NOT EXISTS idx_list_quality_metrics_list ON mailing_list_quality_metrics(list_id, evaluated_at DESC)`},

		{"create_pmta_acct_raw", `CREATE TABLE IF NOT EXISTS pmta_acct_raw (
			id BIGSERIAL PRIMARY KEY,
			received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			record_type TEXT NOT NULL,
			recipient TEXT NOT NULL,
			sender TEXT,
			source_ip TEXT,
			vmta TEXT,
			pool TEXT,
			recipient_domain TEXT,
			bounce_cat TEXT,
			dsn_status TEXT,
			dsn_diag TEXT,
			job_id TEXT,
			time_logged TEXT,
			processed BOOLEAN NOT NULL DEFAULT FALSE,
			campaign_id UUID,
			recipient_isp TEXT
		)`},
		{"idx_acct_raw_unprocessed", `CREATE INDEX IF NOT EXISTS idx_acct_raw_unprocessed ON pmta_acct_raw (processed, id) WHERE processed = FALSE`},
		{"idx_acct_raw_received", `CREATE INDEX IF NOT EXISTS idx_acct_raw_received ON pmta_acct_raw (received_at)`},

		{"create_pmta_acct_daily_summary", `CREATE TABLE IF NOT EXISTS pmta_acct_daily_summary (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			summary_date DATE NOT NULL,
			campaign_id UUID,
			recipient_isp TEXT NOT NULL DEFAULT 'other',
			delivered INT NOT NULL DEFAULT 0,
			relayed_to_ses INT NOT NULL DEFAULT 0,
			hard_bounced INT NOT NULL DEFAULT 0,
			soft_bounced INT NOT NULL DEFAULT 0,
			complained INT NOT NULL DEFAULT 0,
			deferred INT NOT NULL DEFAULT 0,
			total_records INT NOT NULL DEFAULT 0,
			last_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// relayed_to_ses: PMTA "d" records on SES relay VMTAs/pools are SES
		// handoffs, not recipient deliveries. Tracked separately so campaign
		// delivery rates reflect SES DELIVERY truth, not PMTA relay success.
		{"add_acct_summary_relayed_to_ses", `ALTER TABLE pmta_acct_daily_summary ADD COLUMN IF NOT EXISTS relayed_to_ses INT NOT NULL DEFAULT 0`},

		// ses_delivered: SES-confirmed DELIVERY events written back into the
		// rollup by the SES events webhook at the SAME (date, campaign, isp)
		// grain the summary builder uses. For via_ses brands PMTA "d" lands in
		// relayed_to_ses (handoff, not delivery), so the authoritative delivered
		// count is the SES DELIVERY event. Accounting-driven consumers read
		// (delivered + ses_delivered) as true delivered while delivered stays
		// pure PMTA-direct facts and relayed_to_ses stays the labeled handoff.
		{"add_acct_summary_ses_delivered", `ALTER TABLE pmta_acct_daily_summary ADD COLUMN IF NOT EXISTS ses_delivered INT NOT NULL DEFAULT 0`},

		// reputation_blocked: provider blocks of valid recipients, split out of
		// hard bounces (bounce taxonomy, METRIC_CONTRACT §3). This entry
		// originally shipped ONLY in runAdminMigrations — which no-ops in prod
		// (DB_ADMIN_URL unset, CLAUDE.md §4) — so the AcctSummary writer
		// errored on every upsert (verified live 2026-07-07). The table is
		// created by THIS function, so the app user owns it and the ALTER
		// belongs here; the admin-side copy stays harmless (IF NOT EXISTS).
		{"add_acct_summary_reputation_blocked", `ALTER TABLE pmta_acct_daily_summary ADD COLUMN IF NOT EXISTS reputation_blocked INT NOT NULL DEFAULT 0`},

		// Audience funnel: one aggregate row per campaign capturing targeted vs
		// suppressed-by-reason at finalize time (Phase 0 analytics rebuild).
		// Hot-DB-safe aggregate form of the recipient_targeted/recipient_suppressed
		// signal; per-recipient events ride the Phase 1 S3 event lake.
		{"create_campaign_audience_funnel", `CREATE TABLE IF NOT EXISTS mailing_campaign_audience_funnel (
			campaign_id UUID PRIMARY KEY,
			organization_id UUID,
			total_seen INTEGER NOT NULL DEFAULT 0,
			targeted INTEGER NOT NULL DEFAULT 0,
			reserve INTEGER NOT NULL DEFAULT 0,
			suppressed_total INTEGER NOT NULL DEFAULT 0,
			reason_breakdown JSONB NOT NULL DEFAULT '{}'::jsonb,
			computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// REQ-043: structured planner warnings (e.g. "segment X contributed
		// 0 members — never built") ride the campaign's funnel row so the
		// Draft Board / QA sweeps see them. App-owned table, one row per
		// campaign — the ALTER is a metadata-only ADD COLUMN with a
		// non-volatile default (no rewrite), safely inside the 5s budget.
		{"add_funnel_plan_warnings", `ALTER TABLE mailing_campaign_audience_funnel ADD COLUMN IF NOT EXISTS plan_warnings JSONB NOT NULL DEFAULT '[]'::jsonb`},
		{"idx_acct_summary_campaign", `CREATE INDEX IF NOT EXISTS idx_acct_summary_campaign ON pmta_acct_daily_summary (campaign_id)`},
		{"idx_acct_summary_date", `CREATE INDEX IF NOT EXISTS idx_acct_summary_date ON pmta_acct_daily_summary (summary_date)`},
		{"uq_acct_summary_key", `CREATE UNIQUE INDEX IF NOT EXISTS uq_acct_summary_key ON pmta_acct_daily_summary (summary_date, COALESCE(campaign_id, '00000000-0000-0000-0000-000000000000'::uuid), recipient_isp)`},

		// Phase 19: Delete decommissioned OVH IPs and fix IPXO yh hostname renames.
		// OVH IPs (15.204.22.x and 15.204.38.x) were permanently removed from service.
		// 26 IPXO IPs originally assigned to yahoo pools were redistributed to other ISP
		// pools (Phase 10) but their hostnames were never updated in earlier migrations.
		// This migration corrects hostnames to match the live PMTA config and DNS records.
		// Runs last so it wins over phase6_seed_all_ips ON CONFLICT DO UPDATE.
		{"phase19_delete_ovh_ips", `DELETE FROM mailing_ip_addresses WHERE ip_address << '15.204.22.0/24'::inet OR ip_address << '15.204.38.0/24'::inet`},
		{"phase19_fix_ipxo_yh_hostnames", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.7',   'mta-db-gm9.mail.em.discountblog.com',    'db-gmail-pool'),
            ('144.225.178.8',   'mta-db-ms9.mail.em.discountblog.com',    'db-msft-pool'),
            ('144.225.178.9',   'mta-db-ap8.mail.em.discountblog.com',    'db-apple-pool'),
            ('144.225.178.10',  'mta-db-cc8.mail.em.discountblog.com',    'db-comcast-pool'),
            ('144.225.178.11',  'mta-db-gn7.mail.em.discountblog.com',    'db-general-pool'),
            ('144.225.178.12',  'mta-db-ch7.mail.em.discountblog.com',    'db-charter-pool'),
            ('144.225.178.71',  'mta-qf-gm9.mail.em.quizfiesta.com',     'qf-gmail-pool'),
            ('144.225.178.72',  'mta-qf-ms9.mail.em.quizfiesta.com',     'qf-msft-pool'),
            ('144.225.178.73',  'mta-qf-ap8.mail.em.quizfiesta.com',     'qf-apple-pool'),
            ('144.225.178.74',  'mta-qf-cc8.mail.em.quizfiesta.com',     'qf-comcast-pool'),
            ('144.225.178.75',  'mta-qf-gn7.mail.em.quizfiesta.com',     'qf-general-pool'),
            ('144.225.178.76',  'mta-qf-ch7.mail.em.quizfiesta.com',     'qf-charter-pool'),
            ('144.225.178.136', 'mta-ht-gm9.mail.em.historythinking.com', 'ht-gmail-pool'),
            ('144.225.178.137', 'mta-ht-ms9.mail.em.historythinking.com', 'ht-msft-pool'),
            ('144.225.178.138', 'mta-ht-ap8.mail.em.historythinking.com', 'ht-apple-pool'),
            ('144.225.178.139', 'mta-ht-cc8.mail.em.historythinking.com', 'ht-comcast-pool'),
            ('144.225.178.140', 'mta-ht-gn7.mail.em.historythinking.com', 'ht-general-pool'),
            ('144.225.178.141', 'mta-ht-ch7.mail.em.historythinking.com', 'ht-charter-pool'),
            ('144.225.178.142', 'mta-ht-gn8.mail.em.historythinking.com', 'ht-general-pool'),
            ('144.225.178.200', 'mta-mh-gm9.mail.em.myownhealth.net',    'mh-gmail-pool'),
            ('144.225.178.201', 'mta-mh-ms9.mail.em.myownhealth.net',    'mh-msft-pool'),
            ('144.225.178.202', 'mta-mh-ap8.mail.em.myownhealth.net',    'mh-apple-pool'),
            ('144.225.178.203', 'mta-mh-cc8.mail.em.myownhealth.net',    'mh-comcast-pool'),
            ('144.225.178.204', 'mta-mh-gn7.mail.em.myownhealth.net',    'mh-general-pool'),
            ('144.225.178.205', 'mta-mh-ch7.mail.em.myownhealth.net',    'mh-charter-pool'),
            ('144.225.178.206', 'mta-mh-gn8.mail.em.myownhealth.net',    'mh-general-pool')
        ) AS t(ip_addr, correct_hostname, correct_pool)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools
            WHERE name = rec.correct_pool AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses
                SET hostname = rec.correct_hostname, pool_id = pool_id_val, updated_at = NOW()
                WHERE ip_address = rec.ip_addr::inet;
        END IF;
    END LOOP;
END $$`},

		// Phase 20: Deactivate m.* SES relay profiles that lack A/MX DNS records.
		// m.historythinking.com, m.quizfiesta.com, m.myownhealth.net all have SPF
		// but no A or MX record, causing "Domain not found" rejections from Apple
		// and other strict MTAs. m.discountblog.com is excluded (has valid MX).
		//
		// 2026-06-06 guard (via_ses=false): under the all-SES tenant cutover the
		// via_ses=true tenant profiles (Quiz Fiesta / History Thinking / My Own
		// Health (SES Tenant)) deliver through their SES tenant — the missing
		// m.* A/MX record is irrelevant on that path (proven by the 6 sibling
		// Server-B tenant brands hw/lp/rb/tt/wf/yi, which are active and deliver
		// fine with the identical no-A/MX posture). Without this guard, phase20
		// runs AFTER activate_qf_ht_mh_ses_tenant_profiles every boot (migrations
		// re-run in slice order, no applied-tracking) and silently re-deactivated
		// the tenant profiles, blocking all future HT/MH/QF partner-drip deploys
		// at preflight (which requires status='active'). The guard keeps phase20
		// deactivating only the legacy via_ses=false relay duplicates.
		{"phase20_deactivate_broken_ses_profiles", `UPDATE mailing_sending_profiles
			SET status = 'inactive', updated_at = NOW()
			WHERE sending_domain IN ('m.historythinking.com', 'm.quizfiesta.com', 'm.myownhealth.net')
			  AND status = 'active'
			  AND COALESCE(via_ses, false) = false`},

		// ---------------------------------------------------------------------
		// Phase 21: Master List Migration — additive schema (P1)
		//
		// Moves audience selection off the 40+ brand×ISP list duplication model
		// and onto a single master subscriber pool with per-domain operational
		// state. This block is ADDITIVE ONLY — no writes, no reads, no behavior
		// change until P2/P3. Reversible by dropping the new table + columns.
		//
		// Design (agreed, not speculative):
		//   - One row per unique email in mailing_subscribers (dedupe in P4).
		//   - Per-domain state in mailing_subscriber_domain_state keyed on
		//     (subscriber_id, sending_domain).
		//   - Hard bounce + complaint stay global on mailing_subscribers.
		//   - Unsubscribe is domain-scoped (lives in the SDS side table).
		//   - brand_affinity TEXT[] and engagement_score are reporting-only,
		//     never selection drivers. Selection always joins SDS.
		//   - cross_brand_daily_cap is configurable per org; initial default 2.
		// ---------------------------------------------------------------------
		{"phase21_add_brand_affinity", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS brand_affinity TEXT[] DEFAULT '{}'`},
		{"phase21_add_hard_bounced_at", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS hard_bounced_at TIMESTAMPTZ`},
		{"phase21_add_complained_at", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS complained_at TIMESTAMPTZ`},
		{"phase21_create_subscriber_domain_state", `CREATE TABLE IF NOT EXISTS mailing_subscriber_domain_state (
			subscriber_id UUID NOT NULL REFERENCES mailing_subscribers(id) ON DELETE CASCADE,
			sending_domain TEXT NOT NULL,
			last_mailed_at TIMESTAMPTZ,
			total_sent BIGINT NOT NULL DEFAULT 0,
			total_opens BIGINT NOT NULL DEFAULT 0,
			total_clicks BIGINT NOT NULL DEFAULT 0,
			last_open_at TIMESTAMPTZ,
			last_click_at TIMESTAMPTZ,
			score_local NUMERIC(5,4) NOT NULL DEFAULT 0,
			warmup_status TEXT NOT NULL DEFAULT 'cold',
			warmup_status_changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			unsubscribed_at TIMESTAMPTZ,
			hard_bounced_at TIMESTAMPTZ,
			complained_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (subscriber_id, sending_domain),
			CONSTRAINT mailing_sds_warmup_chk CHECK (warmup_status IN ('cold','warming','engaged','dormant'))
		)`},
		{"phase21_sds_idx_domain_last_mailed", `CREATE INDEX IF NOT EXISTS idx_sds_domain_last_mailed ON mailing_subscriber_domain_state (sending_domain, last_mailed_at)`},
		{"phase21_sds_idx_domain_warmup", `CREATE INDEX IF NOT EXISTS idx_sds_domain_warmup ON mailing_subscriber_domain_state (sending_domain, warmup_status)`},
		{"phase21_sds_idx_subscriber", `CREATE INDEX IF NOT EXISTS idx_sds_subscriber ON mailing_subscriber_domain_state (subscriber_id)`},

		// === SDS state machine extension (per-domain engagement engine, 2026-05-09) ===
		//
		// Adds a per-(subscriber, sending_domain) lifecycle state on top of the
		// existing SDS counters. Every subscriber is in one of:
		//   probe       — not yet classified (default; total_sent < 4 and no engagement)
		//   engaged     — has opened or clicked at least once on this sending domain
		//   cold        — received >= 4 sends with zero opens and zero clicks
		//   suppressed  — per-domain suppression (unsub / hard bounce / complaint)
		//
		// `state` is distinct from `warmup_status`: warmup_status describes
		// whether a subscriber should be considered for sends from a still-
		// warming SENDER, while `state` describes whether the subscriber is
		// engaged with that sender domain. Keep both — they answer different
		// questions.
		//
		// Subscriber-level companion column `cross_engaged` is set by the
		// nightly graduation job in internal/worker/sds_graduation_job.go for
		// any subscriber engaged on >= 2 distinct sending_domains. The audience
		// finalizer (SA-2) prioritizes cross_engaged subscribers across all
		// brand sends because they have proven inbox-placement signal across
		// the portfolio.
		//
		// All statements are idempotent (IF NOT EXISTS) and safe to re-run.
		{"sds_state_add_state_col", `ALTER TABLE mailing_subscriber_domain_state
			ADD COLUMN IF NOT EXISTS state TEXT NOT NULL DEFAULT 'probe'
			CHECK (state IN ('probe','engaged','cold','suppressed'))`},
		{"sds_state_add_state_updated_at", `ALTER TABLE mailing_subscriber_domain_state
			ADD COLUMN IF NOT EXISTS state_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`},
		{"sds_state_idx_domain", `CREATE INDEX IF NOT EXISTS idx_sds_state_domain
			ON mailing_subscriber_domain_state (sending_domain, state)`},
		{"sds_state_idx_subscriber_engaged", `CREATE INDEX IF NOT EXISTS idx_sds_state_subscriber
			ON mailing_subscriber_domain_state (subscriber_id) WHERE state = 'engaged'`},
		{"sds_state_add_cross_engaged_col", `ALTER TABLE mailing_subscribers
			ADD COLUMN IF NOT EXISTS cross_engaged BOOLEAN NOT NULL DEFAULT FALSE`},
		// FROZEN-RETIRED (operator ruling 2026-07-26): cross_engaged_at is
		// retired along with the human-detection program ("we moved away from
		// human detection"). The column stays in place (idempotent ADD; no
		// DROP — historical rows keep their stamps) but no new writer should
		// be built against it and no consumer should treat it as live signal.
		{"sds_state_add_cross_engaged_at_col", `ALTER TABLE mailing_subscribers
			ADD COLUMN IF NOT EXISTS cross_engaged_at TIMESTAMPTZ`},
		{"sds_state_idx_subscribers_cross_engaged", `CREATE INDEX IF NOT EXISTS idx_subscribers_cross_engaged
			ON mailing_subscribers (cross_engaged) WHERE cross_engaged = true`},
		// Idempotent backfill: only fires when every row is still at the
		// schema defaults (state='probe' AND state_updated_at = created_at).
		// On re-run after a successful first pass the WHERE check returns
		// non-zero rows and the UPDATE is skipped. This pattern avoids the
		// need for a separate _migration_log row.
		// PRUNED (REQ-094, 2026-09-01): sds_state_backfill_from_history. The
		// sentinel above is already satisfied in prod — rows exist with
		// state <> 'probe' (EXISTS probe, 2026-09-01) — so the UPDATE is a
		// permanent no-op. What still runs is the sentinel itself: an
		// unbounded COUNT(*) over the whole mailing_subscriber_domain_state
		// table, which is what gets cancelled at 5s on every boot. A "guard"
		// that costs more than the work it guards is the anti-pattern; the
		// correct shape (if ever revived) is EXISTS ... LIMIT 1.

		// === Machine-click classifier (per-domain engagement engine, 2026-05-09) ===
		//
		// Mirrors the existing `is_machine_open` column added in
		// `add_is_machine_open_col` (see line ~2110). Populated at ingest
		// time by tracking.ClassifyClickAsMachine using a conservative
		// rule set (known scanner UAs, bare Mozilla/5.0 + cloud ASN, sub-
		// 30-second click-after-send heuristic). Defaults to FALSE so
		// existing rows and any future writer that omits the column do
		// not get accidentally flagged as machine traffic.
		//
		// INFORMATIONAL ONLY in this release: segment definitions,
		// engagement state, and the audience finalizer continue to treat
		// every click row as engagement signal regardless of the
		// classifier's output. We are populating the column now so the
		// next operator decision can be made off real production data.
		//
		// The partial index covers the dominant analytics access pattern
		// — "last hour of clicks split by classifier verdict" — without
		// bloating the (much larger) full event_at index.
		{"add_is_machine_click_col", `ALTER TABLE mailing_tracking_events
			ADD COLUMN IF NOT EXISTS is_machine_click BOOLEAN DEFAULT FALSE`},
		{"add_idx_mte_machine_click", `CREATE INDEX IF NOT EXISTS idx_tracking_events_machine_click
			ON mailing_tracking_events (event_at, is_machine_click)
			WHERE event_type = 'clicked'`},

		// === AWS's own automated-interaction label (2026-09-04) ===
		// SES added `isBotEvent` ("Likely"/"Unlikely") to Open and Click event
		// notifications on 2026-08-07. We persist it VERBATIM rather than
		// folding it into is_machine_open, because is_machine_open is read by
		// ~15 opt-in ExcludeMPP filters that are inert today only because
		// nothing writes the column — populating it would silently switch those
		// screens from inclusive to filtered counting. This column is a LABEL:
		// METRIC_CONTRACT.md §12 binds the operating/audience path to the
		// inclusive count and confines the label to the VDM-comparable
		// reconciliation lens. NULL = UNKNOWN (no label sent), never "human".
		// No backfill: the label only exists going forward, and a DEFAULT-less
		// nullable ADD COLUMN is a catalog-only rewrite that fits the 5s
		// runStartupMigrations budget on this partitioned table.
		{"add_ses_bot_event_col", `ALTER TABLE mailing_tracking_events
			ADD COLUMN IF NOT EXISTS ses_bot_event TEXT`},

		// === Table-driven Microsoft/Azure datacenter click classifier (2026-07-06) ===
		// See cmd/server/datacenter_classifier.go for the full rationale and the
		// canonical DDL. Ordering is load-bearing: the containment table exists
		// before the helper that scans it, the helper before the verdict fn that
		// calls it, the verdict fn before the trigger fn that calls it, and the
		// click_verdict column before the trigger that writes it. All idempotent;
		// CREATE OR REPLACE FUNCTION + the seed + the guarded trigger DO-block are
		// not recognized by the skip-probe and so re-apply every boot (cheap), which
		// is exactly how a boot re-asserts the committed function body over any
		// drift (checkVerdictFunctionDrift logs a WARNING first — see boot goroutine).
		{"create_ignite_datacenter_ranges", igniteDatacenterRangesDDL},
		{"idx_ignite_datacenter_ranges_gist", igniteDatacenterRangesGistDDL},
		{"seed_ignite_datacenter_ranges", igniteDatacenterSeedDDL},
		{"create_ignite_ip_is_datacenter_fn", igniteIPIsDatacenterDDL},

		// === IP CLASSIFICATION — behaviour, not ownership (2026-09-05) ===
		// See cmd/server/ip_classification.go for the full rationale and the
		// canonical DDL. ignite_datacenter_ranges says who OWNS a range;
		// ignite_ip_classification says what it DOES, address-granular, resolved
		// narrowest-match-wins so an observed /32 carves a real verdict out of a
		// blanket /16 without editing the ownership table.
		//
		// DELIBERATELY INERT ON THE VERDICT PATH: nothing below touches
		// ignite_ip_is_datacenter (above) or igniteEventVerdictBody (below), so
		// trg_set_click_verdict keeps stamping mailing_tracking_events
		// .click_verdict exactly as it does today. Repointing the verdict at
		// this table is a separate, operator-gated unit.
		//
		// Ordering is load-bearing, same as the block above: the table before
		// the index that covers it, both before the seed that fills it, and all
		// three before the function that scans it. FOUR SEPARATE ENTRIES —
		// migrationSkipProbe classifies by leading keyword (migration_skip.go:41),
		// so a combined CREATE TABLE + CREATE INDEX would be probed as CREATE
		// TABLE and the GiST index would silently never land.
		{"create_ignite_ip_classification", igniteIPClassificationDDL},
		// 2026-09-07: behaviour detection is SHADOW — candidates and the
		// sessions that produced them live here, never in the classification
		// table (agents/jobs/bot_session_detect.py owns the writes).
		{"create_ignite_ip_nominations", igniteIPNominationsDDL},
		{"create_ignite_bot_sessions", igniteBotSessionsDDL},
		{"idx_ignite_ip_classification_gist", igniteIPClassificationGistDDL},
		{"seed_ignite_ip_classification_from_dc_ranges", igniteIPClassificationSeedDDL},
		{"create_ignite_ip_class_fn", igniteIPClassFnDDL},

		{"create_ignite_event_verdict_fn", igniteEventVerdictDDL},
		{"create_ignite_verdict_is_human_fn", igniteVerdictIsHumanDDL},
		{"create_ignite_verdict_version_fn", igniteVerdictVersionDDL},
		{"add_click_verdict_col", clickVerdictColumnDDL},
		// RE-VEHICLED (REQ-094, 2026-09-01): add_idx_mte_click_verdict now lives
		// in concurrentIndexSpecs (clickVerdictConcurrentIndexDDL). It is a
		// partial index over every 'clicked' row of the partitioned
		// mailing_tracking_events; the in-line build was cancelled at 5s on
		// every boot, so `pg_indexes ~ 'click_verdict'` returned 0 rows on
		// 2026-09-01 and backfillClickVerdict's pre-check has timed out on both
		// instances ever since the classifier shipped. Ordering is preserved:
		// the column (add_click_verdict_col, above) still lands here, before the
		// trigger that writes it — only the INDEX moved.
		{"create_ignite_set_click_verdict_fn", igniteSetClickVerdictFnDDL},
		{"create_trg_set_click_verdict", igniteSetClickVerdictTriggerDDL},

		// === Wave processor health view (per-domain engagement engine, 2026-05-09) ===
		//
		// Companion to SA-7's /api/wave-processor/status HTTP handler.
		// Surfaces the same per-sending-domain wave queue depth, overdue
		// counts, and recent throughput as a SQL-only view so operators
		// can run ad-hoc psql diagnostics without standing up a request:
		//
		//   SELECT * FROM v_wave_processor_health;
		//
		// CREATE OR REPLACE so re-runs (every server boot) are no-ops.
		// View definition mirrors the handler's consolidated query plus
		// the dispatched_last_5m and completed_last_1h windows that are
		// useful for psql ad-hoc but not surfaced in the JSON struct.
		{"create_v_wave_processor_health", `CREATE OR REPLACE VIEW v_wave_processor_health AS
			SELECT
				sp.sending_domain,
				COUNT(*) FILTER (WHERE w.status='planned' AND w.scheduled_at <= NOW())                                       AS waves_due,
				COUNT(*) FILTER (WHERE w.status='planned' AND w.scheduled_at < NOW() - INTERVAL '5 minutes')                 AS waves_overdue_5m,
				COUNT(*) FILTER (WHERE w.status='completed' AND w.completed_at > NOW() - INTERVAL '5 minutes')               AS dispatched_last_5m,
				COUNT(*) FILTER (WHERE w.status='completed' AND w.completed_at > NOW() - INTERVAL '1 hour')                  AS completed_last_1h,
				MAX(EXTRACT(EPOCH FROM (NOW() - w.scheduled_at))) FILTER (WHERE w.status='planned' AND w.scheduled_at <= NOW()) AS max_due_age_seconds,
				MAX(w.completed_at) FILTER (WHERE w.status='completed')                                                      AS last_completed_at
			FROM mailing_campaign_waves w
			JOIN mailing_campaigns c ON c.id = w.campaign_id
			JOIN mailing_sending_profiles sp ON sp.id = c.sending_profile_id
			GROUP BY sp.sending_domain
			ORDER BY max_due_age_seconds DESC NULLS LAST`},

		// Campaign pilot flag. False = legacy list_ids path; true = master-selection path.
		{"phase21_add_use_master_selection", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS use_master_selection BOOLEAN NOT NULL DEFAULT false`},
		// P5c: flip the default to true for all future campaigns. Legacy
		// branches in pmta_campaign_planner.go and campaign_builder_send_async.go
		// stay in place for one release as a kill switch. After the release
		// that ships this migration we expect zero campaigns to run with the
		// flag off; the follow-up deploy deletes the legacy code.
		// PRUNED (REQ-094, 2026-09-01): phase21_default_use_master_selection_true
		// — already applied. prod `information_schema.columns` reports
		// mailing_campaigns.use_master_selection column_default = 'true'. The
		// re-run is a pure no-op that still takes ACCESS EXCLUSIVE on a
		// send-path table and was cancelled at 5s on every boot.
		// P6: hide the 40+ brand×ISP lists from the UI. They are no longer
		// the selection driver — SDS is. Lists remain in the DB for
		// historical queries and as ingestion targets, but the campaign
		// builder should default to segments going forward.
		// Name pattern: '<Brand> - <ISP>' where ISP is one of the nine
		// classifiers this workspace uses. Safe: no non-brand×ISP list
		// ever matches this regex.
		{"phase21_hide_brand_isp_lists", `
			UPDATE mailing_lists
			SET is_visible = false
			WHERE name ~ '^.+ - (AOL|ATT|Apple|Charter|Comcast|Cox|Microsoft|Other|SBCGlobal|Yahoo|Gmail)$'
			  AND is_visible = true`},
		// Org-level settings JSONB. Seeded with cross_brand_daily_cap=2 per the
		// agreed initial cap. Ceiling at scale is 4/sub/day; ramp is an ops
		// decision, not a code deploy.
		{"phase21_add_org_settings", `ALTER TABLE organizations ADD COLUMN IF NOT EXISTS settings JSONB NOT NULL DEFAULT '{}'`},
		{"phase21_seed_cross_brand_cap", `UPDATE organizations
			SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{cross_brand_daily_cap}', '2'::jsonb, true)
			WHERE settings->>'cross_brand_daily_cap' IS NULL`},
		// Rebrand: rename single-tenant org Ignite Media Group -> James Ventures Corp (idempotent).
		{"rebrand_org_to_james_ventures", `UPDATE organizations SET name='James Ventures Corp' WHERE name='Ignite Media Group'`},
		// ---------------------------------------------------------------------
		// Master List Migration P7 — subscriber provenance metadata.
		//
		// The legacy schema only carries two provenance hints on
		// mailing_subscribers:
		//   - source VARCHAR(50)   — often "acquisition_<date>" or empty
		//   - data_source          — added ad-hoc by import scripts
		//
		// Neither scales: they can't distinguish two imports from the same
		// partner on the same day, they can't carry UTM / referrer / file-
		// name context, and they can't be queried structurally (source is
		// pure freetext).
		//
		// This migration adds structured provenance that every future
		// ingest path MUST populate:
		//   source_system   — canonical bucket:
		//                     'acquisition_import' | 'web_signup' |
		//                     'api' | 'automation' | 'manual'
		//   source_detail   — human-readable provenance string
		//                     (e.g. "acquisition_04102026",
		//                      "quiz_fiesta_signup:/landing/history",
		//                      "everflow_api:offer=42")
		//   source_metadata — arbitrary JSONB (filename, row offset,
		//                     UTM params, referrer URL, partner batch id)
		//   imported_at     — when record was added to master list
		//                     (distinct from subscribed_at, which is when
		//                      the subscriber confirmed or opted in)
		//   imported_from_list_id — the list they came in through. Useful
		//                     for audit after the dedupe step since a row
		//                     may be re-pointed to a canonical list_id.
		//
		// Backfill rules:
		//   - source_system defaults to 'legacy_import' for existing rows
		//     that have any value in source or data_source, else
		//     'unknown'.
		//   - source_detail is populated from source for existing rows.
		//   - imported_at is set to created_at.
		//   - imported_from_list_id is set to list_id.
		// ---------------------------------------------------------------------
		{"phase21_add_source_system", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS source_system VARCHAR(50)`},
		{"phase21_add_source_detail", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS source_detail VARCHAR(200)`},
		{"phase21_add_source_metadata", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS source_metadata JSONB NOT NULL DEFAULT '{}'::jsonb`},
		{"phase21_add_imported_at", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS imported_at TIMESTAMPTZ`},
		{"phase21_add_imported_from_list_id", `ALTER TABLE mailing_subscribers ADD COLUMN IF NOT EXISTS imported_from_list_id UUID`},
		{"phase21_idx_source_system", `CREATE INDEX IF NOT EXISTS idx_subscribers_source_system ON mailing_subscribers (source_system) WHERE source_system IS NOT NULL`},
		{"phase21_idx_source_detail", `CREATE INDEX IF NOT EXISTS idx_subscribers_source_detail ON mailing_subscribers (source_detail) WHERE source_detail IS NOT NULL`},
		{"phase21_idx_imported_at", `CREATE INDEX IF NOT EXISTS idx_subscribers_imported_at ON mailing_subscribers (imported_at DESC) WHERE imported_at IS NOT NULL`},
		// RE-VEHICLED (REQ-094, 2026-09-01): phase21_idx_source_metadata_gin now
		// lives in concurrentIndexSpecs. A GIN index over an 18.4M-row JSONB
		// column is one of the most expensive builds in this schema; it is
		// absent in prod (`pg_indexes` → 0) because the in-line build was
		// cancelled at 5s on every boot.
		//
		// PRUNED (REQ-094, 2026-09-01): the four phase21_backfill_* entries
		// (source_system, source_detail, imported_at, imported_from_list_id).
		// The "capped by NOT EXISTS so it is idempotent" note above is true but
		// beside the point: each is an unbounded UPDATE over the 18.4M-row
		// mailing_subscribers heap and each was cancelled at 5s on every boot —
		// verified still-unfilled in prod on 2026-09-01 (rows remain with
		// source_system / source_detail / imported_at / imported_from_list_id
		// NULL), so none has ever committed a row. Per memory
		// `startup-migration-footguns` §4 a backfill does not belong in this
		// slice at all; a resumable, batched pass belongs in a worker with its
		// own budget (the ClickFunnelSnapshotWorker.repairOrphanNodeStamps
		// precedent).
		// ---------------------------------------------------------------------
		// Master List Migration P8 — canonical segments.
		//
		// Seeds three first-class, user-visible segments per organization
		// so the UI has named handles that express how the master-list
		// architecture is intended to be used:
		//
		//   1. Master List — every eligible subscriber (confirmed, not
		//      hard-bounced, not complained, not suppressed). This is the
		//      literal answer to "all subscribers should be associated to
		//      this list" — one named segment that spans the entire
		//      mailable pool regardless of which legacy brand×ISP list
		//      the row was originally imported through.
		//
		//   2. Engaged Openers (30d) — last_open_at within 30 days. Pre-
		//      built so operators don't have to reconstruct it every time.
		//
		//   3. Engaged Clickers (30d) — last_click_at within 30 days.
		//
		// Implementation notes:
		//   - These are dynamic V2 segments with conditions expressed as
		//     ConditionGroupBuilder JSON. The empty-conditions group on
		//     "Master List" is intentional: buildSegmentQuery's V2 branch
		//     falls through to the baseline WHERE clause (status +
		//     suppressions), which is exactly the master-mailable pool.
		//   - list_id = NULL so segments span the full subscriber table
		//     rather than a single legacy brand×ISP list.
		//   - Seed is idempotent via WHERE NOT EXISTS on (name, org_id).
		//   - Initial member rows are populated on boot by
		//     SegmentMaterializer.MaterializeCanonicalSegments, then
		//     refreshed nightly alongside every other dynamic segment.
		//   - When use_master_selection=true (campaign default), the
		//     planner sources candidates directly from SDS and honours
		//     MinRemailHours to exclude recently-mailed subscribers.
		//     These segments are the surface the UI/operators use to
		//     pick a cohort; the unmailed guarantee comes from SDS.
		// ---------------------------------------------------------------------
		{"seed_master_list_segment_row", `
			INSERT INTO mailing_segments (
				id, organization_id, list_id, name, description, segment_type, conditions,
				status, subscriber_count, created_at, updated_at
			)
			SELECT gen_random_uuid(), id, NULL,
				'Master List',
				'All eligible subscribers across every source: confirmed status, not hard-bounced, not complained, not suppressed. Use this as the default audience when you want the widest reachable pool; per-domain remail gaps and ISP quotas still apply via master-selection.',
				'dynamic',
				'{"logic_operator":"AND","conditions":[]}'::jsonb,
				'active', 0, NOW(), NOW()
			FROM organizations
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segments
				WHERE name = 'Master List' AND organization_id = organizations.id
			)
		`},
		{"seed_engaged_openers_segment_row", `
			INSERT INTO mailing_segments (
				id, organization_id, list_id, name, description, segment_type, conditions,
				status, subscriber_count, created_at, updated_at
			)
			SELECT gen_random_uuid(), id, NULL,
				'Engaged Openers (30d)',
				'Subscribers whose most recent open was within the last 30 days. High-signal cohort for re-engagement sends and deliverability warmup.',
				'dynamic',
				'{"logic_operator":"AND","conditions":[{"condition_type":"profile","field":"last_open_at","field_type":"datetime","operator":"in_last_days","value":"30"}]}'::jsonb,
				'active', 0, NOW(), NOW()
			FROM organizations
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segments
				WHERE name = 'Engaged Openers (30d)' AND organization_id = organizations.id
			)
		`},
		{"seed_engaged_clickers_segment_row", `
			INSERT INTO mailing_segments (
				id, organization_id, list_id, name, description, segment_type, conditions,
				status, subscriber_count, created_at, updated_at
			)
			SELECT gen_random_uuid(), id, NULL,
				'Engaged Clickers (30d)',
				'Subscribers whose most recent click was within the last 30 days. The tightest deliverability cohort — use for warmup and reputation recovery.',
				'dynamic',
				'{"logic_operator":"AND","conditions":[{"condition_type":"profile","field":"last_click_at","field_type":"datetime","operator":"in_last_days","value":"30"}]}'::jsonb,
				'active', 0, NOW(), NOW()
			FROM organizations
			WHERE NOT EXISTS (
				SELECT 1 FROM mailing_segments
				WHERE name = 'Engaged Clickers (30d)' AND organization_id = organizations.id
			)
		`},
		// ---------------------------------------------------------------------
		// Apr 20 2026 campaign flight — raise cross_brand_daily_cap from 2 to 3.
		//
		// The three-engager-per-day schedule (north-star-loans 3:01 AM,
		// totalhomeauto 11:01 AM, the-capital-wallet 2:01 PM MDT) requires
		// each subscriber in a brand's 30D opener/clicker segment to be
		// able to receive 3 mails from that brand in one day. The original
		// phase21 seed defaulted to 2, which would cause CapChecker.Reserve
		// to deny the third send with 'cross_brand_cap_exceeded'.
		//
		// Idempotent on value: only raises caps that are currently below 3.
		// If an operator manually sets a higher cap (6, 12) this migration
		// is a no-op and will not stomp the larger value. Safe to re-run on
		// every boot.
		//
		// Ceiling design note: at scale the agreed ceiling is 4/sub/day. 3
		// sits inside that envelope and reserves one slot for cross-brand
		// overlap on subscribers present in multiple brand segments.
		// ---------------------------------------------------------------------
		{"apr20_bump_cross_brand_cap_to_3", `UPDATE organizations
			SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{cross_brand_daily_cap}', '3'::jsonb, true)
			WHERE COALESCE((settings->>'cross_brand_daily_cap')::int, 0) < 3`},
		// Apr 20 2026 — terminal drop of the legacy mailing_campaigns_status_check
		// CHECK constraint.
		//
		// Context: prior migrations (readd_status_chk at line 1314,
		// readd_status_chk_v2 at 3348, drop_status_check_constraint at 3390)
		// together should leave the table with no status CHECK constraint, so
		// that reserveCampaignForDeploy() can INSERT status='finalizing_audience'
		// on new campaigns. Production reality: the Apr 20 deploy surfaced
		// '23514 new row ... violates check constraint "mailing_campaigns_status_check"'
		// on every INSERT, proving the constraint is live on prod with a
		// whitelist that does NOT include 'finalizing_audience'. Root cause is
		// ambiguous — either a migration landed partially during an earlier
		// rolling deploy, or the 5s statement_timeout clipped an ADD/DROP step.
		// Either way, the fix is deterministic: DROP IF EXISTS at the end of
		// the migration sequence guarantees a clean end state regardless of
		// which of the earlier variants re-added the constraint.
		//
		// DROP IF EXISTS is idempotent — safe to re-run forever. If a future
		// migration intentionally adds back a status check, it must run AFTER
		// this one.
		{"apr20_final_drop_status_check", `ALTER TABLE mailing_campaigns DROP CONSTRAINT IF EXISTS mailing_campaigns_status_check`},

		// =====================================================================
		// ENGINE SIGNALS ARCHIVE INDEX (Phase 1 storage maintenance, Apr 2026)
		// =====================================================================
		// Hot window: mailing_engine_signals retains the last 14 days only.
		// Cold store: s3://$ENGINE_S3_BUCKET/engine-signals/dt=YYYY-MM-DD/isp=<isp>/*.jsonl.gz
		// This index table keeps the DB pointer so the cold-read helper
		// (internal/engine/signal_archive.go) can look up which S3 objects
		// cover a given (isp, time-range) query.
		// Written by internal/worker/engine_signals_archiver.go.
		{"create_engine_signals_archive_index", `CREATE TABLE IF NOT EXISTS mailing_engine_signals_archive_index (
			id                BIGSERIAL PRIMARY KEY,
			date_bucket       DATE NOT NULL,
			isp               VARCHAR(32) NOT NULL,
			s3_bucket         TEXT NOT NULL,
			s3_key            TEXT NOT NULL,
			row_count         BIGINT NOT NULL,
			min_recorded_at   TIMESTAMPTZ NOT NULL,
			max_recorded_at   TIMESTAMPTZ NOT NULL,
			compressed_bytes  BIGINT NOT NULL DEFAULT 0,
			format            VARCHAR(16) NOT NULL DEFAULT 'jsonl.gz',
			archived_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CONSTRAINT mailing_engine_signals_archive_index_s3_key_unique UNIQUE (s3_key)
		)`},
		{"idx_signals_archive_bucket_isp", `CREATE INDEX IF NOT EXISTS idx_signals_archive_bucket_isp
			ON mailing_engine_signals_archive_index(date_bucket, isp)`},
		{"idx_signals_archive_range", `CREATE INDEX IF NOT EXISTS idx_signals_archive_range
			ON mailing_engine_signals_archive_index(min_recorded_at, max_recorded_at)`},
		{"idx_signals_archive_isp_range", `CREATE INDEX IF NOT EXISTS idx_signals_archive_isp_range
			ON mailing_engine_signals_archive_index(isp, min_recorded_at, max_recorded_at)`},

		// =====================================================================
		// Phase 0 (Welcome Series plan): Journey analytics view
		// =====================================================================
		// The journey executor (internal/worker/journey_executor.go logExecution)
		// writes one row per node execution to mailing_journey_execution_log
		// with action in ('continue', 'wait', 'exit', 'error', 'convert').
		// However the analytics handlers (internal/api/journey_center_analytics.go
		// HandleJourneyMetrics / HandleJourneyFunnel / HandleJourneyTrends /
		// HandleJourneyPerformanceComparison) read from mailing_journey_executions
		// expecting one row per (entered, completed, exited, failed) outcome plus
		// a details JSONB column with sent/opens/clicks/etc. That table doesn't
		// exist, so every journey analytics endpoint silently returns zeros.
		// This view bridges the two:
		//   - 'entered' rows: one per log entry (every node touch counts as an entry)
		//   - outcome rows ('completed', 'exited', 'failed'): emitted for log
		//     entries with action != 'wait', mapping continue/convert -> completed,
		//     exit -> exited, error/failed -> failed
		//   - details: empty for now; Phase 3 will replace this view to pull
		//     real send/open/click counts from shadow campaigns + tracking events
		// =====================================================================
		// Phase 2 (Welcome Series) — extend mailing_journeys with the
		// engagement-exit policy, hourly per-ISP quotas, and a default
		// sending profile referenced when an email node leaves its own
		// sendingProfileId blank. All four columns are idempotent and
		// have sane defaults so existing journey rows keep working.
		// =====================================================================
		{"alter_journeys_add_exit_on_open", `ALTER TABLE mailing_journeys ADD COLUMN IF NOT EXISTS exit_on_open BOOLEAN NOT NULL DEFAULT false`},
		{"alter_journeys_add_exit_on_click", `ALTER TABLE mailing_journeys ADD COLUMN IF NOT EXISTS exit_on_click BOOLEAN NOT NULL DEFAULT false`},
		{"alter_journeys_add_isp_quotas", `ALTER TABLE mailing_journeys ADD COLUMN IF NOT EXISTS isp_quotas JSONB NOT NULL DEFAULT '{}'::jsonb`},
		// sending_profile_id is intentionally nullable (no FK) because the
		// referenced row may not exist yet during cold-start migrations and
		// because the journey-level default is optional. We resolve it at
		// activation time, not insert time.
		{"alter_journeys_add_sending_profile_id", `ALTER TABLE mailing_journeys ADD COLUMN IF NOT EXISTS sending_profile_id UUID`},

		// Phase 3 (Welcome Series wave-native send) — tag mailing_campaigns
		// rows that originate from a journey email node. journey_id +
		// journey_node_id let /api/mailing/journeys/{id}/node-stats group
		// every shadow campaign produced for a node. journey_wave_index is
		// the per-node generation counter so re-running a node creates a
		// distinct row instead of overwriting the prior one. The partial
		// index keeps the regular-campaign path index-free since the column
		// is NULL for non-journey rows.
		{"alter_campaigns_add_journey_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS journey_id UUID`},
		{"alter_campaigns_add_journey_node_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS journey_node_id TEXT`},
		{"alter_campaigns_add_journey_wave_index", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS journey_wave_index INTEGER`},
		{"idx_campaigns_journey_node", `CREATE INDEX IF NOT EXISTS idx_campaigns_journey_node ON mailing_campaigns(journey_id, journey_node_id) WHERE journey_id IS NOT NULL`},

		// Click-funnel node attribution (2026-08-01). journey_id above is UUID,
		// but mailing_journeys.id is VARCHAR ('click-drip-4touch-72h'), so the
		// click-drip journey can NEVER be stored there — node-stats 500'd with
		// `invalid input syntax for type uuid` for the only journey that exists.
		// journey_key carries the varchar journey id instead.
		//
		// journey_offer_id is the scope that actually matters for click funnels:
		// all offer lanes share ONE journey, so per-node metrics must be grouped
		// per (offer lane, node), not per journey. mailing_campaigns.offer_id is
		// NOT usable for this — it resolves for only 16 of 24 enabled lanes
		// (mailing_offers has no row for the rest), which would silently drop a
		// third of the lanes off the screen. Text everflow id, always present.
		// journey_key / journey_offer_id are NOT here — they moved to
		// criticalSendPathDDL after the 2026-08-02 incident. ADD COLUMN is
		// catalog-only, but it needs an ACCESS EXCLUSIVE lock on
		// mailing_campaigns, and this runner's 5s statement budget INCLUDES the
		// lock wait. Under active sending that lock is contended, the ALTER was
		// skipped, and the binary went live referencing a column that did not
		// exist. criticalSendPathDDL gives it lock_timeout 8s / statement_timeout
		// 20s / 3 attempts and runs BEFORE any worker starts.

		{"create_journey_executions_view", `CREATE OR REPLACE VIEW mailing_journey_executions AS
			SELECT
				enrollment_id,
				journey_id,
				node_id,
				node_type,
				'entered'::text AS action,
				result,
				error_message,
				'{}'::jsonb AS details,
				executed_at AS entered_at,
				NULL::timestamptz AS completed_at,
				executed_at
			FROM mailing_journey_execution_log
			UNION ALL
			SELECT
				enrollment_id,
				journey_id,
				node_id,
				node_type,
				CASE
					WHEN action IN ('continue', 'convert') THEN 'completed'
					WHEN action = 'exit' THEN 'exited'
					WHEN action IN ('error', 'failed') THEN 'failed'
					ELSE action
				END AS action,
				result,
				error_message,
				'{}'::jsonb AS details,
				executed_at AS entered_at,
				CASE
					WHEN action IN ('continue', 'convert', 'exit', 'error', 'failed') THEN executed_at
					ELSE NULL::timestamptz
				END AS completed_at,
				executed_at
			FROM mailing_journey_execution_log
			WHERE action <> 'wait'`},

		// Open dedupe table — gates side effects in HandleTrackOpen and
		// processOpen so the dual-pixel rollout (top + bottom) doesn't
		// double-count, and so the long-standing (id, event_at) PK quirk
		// (which lets multiple opens of the same message create distinct
		// rows because event_at differs by microseconds) stops inflating
		// counters. One row per (campaign_id, subscriber_id) means
		// "this subscriber opened this campaign at least once".
		{"create_mailing_open_dedupe", `CREATE TABLE IF NOT EXISTS mailing_open_dedupe (
			campaign_id UUID NOT NULL,
			subscriber_id UUID NOT NULL,
			email_id UUID,
			first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (campaign_id, subscriber_id)
		)`},

		// ---------------------------------------------------------------------
		// May 11 2026: Re-assert AOL carve from May 8.
		//
		// Operator carved 4 highest-numbered general-pool IPs into per-brand
		// AOL pools on 2026-05-08 to isolate AOL reputation. The carve set:
		//   - mailing_ip_addresses.pool_id  -> {brand}-aol-pool
		//   - mailing_ip_pool_preferences.isolation_mode = 'strict' (with preferred_ip_id)
		//
		// The pool_preferences row survives across boots (no migration touches
		// that table). But mailing_ip_addresses.pool_id was being reverted on
		// every boot by phase12_ipxo_out_of_yahoo and phase19_fix_ipxo_yh_hostnames,
		// both of which slam these IPs back into *-general-pool. Result:
		// *-aol-pool ended up empty AND flagged strict, so all AOL queue items
		// dead-letter with `strict_pool_exhausted: no available IP in
		// strict-isolation pool *-aol-pool`.
		//
		// This migration runs AFTER phase19 (slice order) and explicitly moves
		// the 4 carved IPs into their respective *-aol-pool. Hostname is left
		// as gn7/gn8 because the original carve preserved it and PMTA
		// virtual-mta blocks resolve by hostname (not pool prefix).
		// ---------------------------------------------------------------------
		{"may11_aol_carve_reassert", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.11'::inet,  'db-aol-pool'),
            ('144.225.178.75'::inet,  'qf-aol-pool'),
            ('144.225.178.142'::inet, 'ht-aol-pool'),
            ('144.225.178.206'::inet, 'mh-aol-pool')
        ) AS t(ip_addr, target_pool)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools
            WHERE name = rec.target_pool AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses
                SET pool_id = pool_id_val, updated_at = NOW()
                WHERE ip_address = rec.ip_addr AND organization_id = org_id;
        END IF;
    END LOOP;
END $$`},

		// ---------------------------------------------------------------------
		// May 11 2026: Cloudmark CSI cold-storage trim for Comcast / Charter.
		//
		// All 25 *-comcast-pool IPs and 22 *-charter-pool IPs are listed on
		// Cloudmark's CSI BL000010, producing 100% bounce on inbound delivery
		// to comcast.net / charter.net / spectrum.net.
		//
		// MAY 11 PM UPDATE — operator-prioritized 4-IP cohort.
		// The 4 IPs NOT trimmed are the curated cohort the operator submitted
		// to Cloudmark CSI portal in the first batch:
		//   .10  → mta-db-cc8.mail.em.discountblog.com    (db-comcast-pool)
		//   .93  → mta-qf-cc4.mail.em.quizfiesta.com      (qf-comcast-pool)
		//   .139 → mta-ht-cc8.mail.em.historythinking.com (ht-comcast-pool)
		//   .223 → mta-mh-cc1.mail.em.myownhealth.net     (mh-comcast-pool)
		//
		// All 4 retained IPs sit in *-comcast-pool. *-charter-pool is fully
		// cold for all 4 brands. Combined with the strict-isolation flag set
		// by phase19 (no fallback to general-pool), this means:
		//   - comcast deliveries route through the 4 mitigated IPs (1/brand)
		//   - charter deliveries dead-letter (strict_pool_exhausted) until
		//     the operator submits charter IPs and we move them back active.
		//
		// This is the explicit operator-chosen "honest minimum-intervention"
		// path: rather than route charter traffic to compromised IPs (more
		// CSI hits) or burn general-pool reputation, we pause charter cleanly
		// while the first batch goes through Cloudmark delisting.
		//
		// status='cold' is honoured by SendWorkerPool / vmtaPool.next() — cold
		// IPs are excluded from rotation. Reversible by setting status='active'
		// once additional IPs come back from Cloudmark delisting.
		//
		// Operator action in parallel: submit additional IPs to
		// https://csi.cloudmark.com/en/reset/ as time permits, and register
		// Comcast Postmaster at https://postmaster.comcastnet.email/.
		// Charter delisting flows through the same Cloudmark portal
		// (Spectrum has no public Postmaster dashboard).
		// ---------------------------------------------------------------------
		// NOTE: must use host(ip_address) here, not ip_address::text. The inet
		// type renders as '144.225.178.27/32' when cast directly to text, so
		// an IN ('144.225.178.27', ...) check would match zero rows. host()
		// strips the /32 mask. Verified the hard way during the May 11 deploy.
		{"may11_cloudmark_cold_trim", `UPDATE mailing_ip_addresses
    SET status = 'cold', updated_at = NOW()
    WHERE organization_id = '00000000-0000-0000-0000-000000000001'
      AND status != 'cold'
      AND host(ip_address) IN (
        -- *-comcast-pool cold (22 IPs; 4 retained active: .10, .93, .139, .223)
        '144.225.178.27','144.225.178.28','144.225.178.29','144.225.178.30','144.225.178.31',
        '144.225.178.74','144.225.178.91','144.225.178.92','144.225.178.94','144.225.178.95',
        '144.225.178.159','144.225.178.160','144.225.178.161','144.225.178.162','144.225.178.163','144.225.178.164',
        '144.225.178.203','144.225.178.224','144.225.178.225','144.225.178.226','144.225.178.227','144.225.178.228',
        -- *-charter-pool fully cold (23 IPs; 0 retained active)
        '144.225.178.12','144.225.178.45','144.225.178.46','144.225.178.47','144.225.178.48','144.225.178.49',
        '144.225.178.76','144.225.178.110','144.225.178.111','144.225.178.112','144.225.178.113',
        '144.225.178.141','144.225.178.180','144.225.178.181','144.225.178.182','144.225.178.183','144.225.178.184',
        '144.225.178.205','144.225.178.244','144.225.178.245','144.225.178.246','144.225.178.247','144.225.178.248'
      )`},

		// ---------------------------------------------------------------------
		// May 11 2026 PM: Charter pools → general-pool fallback.
		//
		// All 4 *-charter-pool pools are fully cold (no submitted/mitigated
		// charter IPs in the first Cloudmark batch). Without this change,
		// charter recipients would dead-letter on `strict_pool_exhausted` per
		// the May 8 strict-isolation flag (vmtaPool.next() short-circuits on
		// strict before the Tier-2 general fallback).
		//
		// Operator decision (2026-05-11 PM): switch the 4 *-charter-pool
		// preferences from 'strict' to 'normal' so that charter recipients
		// fall back to *-general-pool (1 IP per brand) instead of dead-
		// lettering. Comcast pools remain 'strict' — comcast traffic stays
		// pinned to the 4 mitigated IPs (.10, .93, .139, .223) only.
		//
		// vmtaPool.next() routing under this state:
		//   recipient_isp=charter → ispGroups['charter'] empty (all cold)
		//                        → strictPools['charter'] = false
		//                        → Tier-2 fallback to ispGroups['general']
		//                        → 1 active general-pool IP per brand
		//   recipient_isp=comcast → ispGroups['comcast'] = [4 mitigated IPs]
		//                        → 1 IP per brand (strict, no fallback)
		//
		// Risk acknowledged: charter volume (~25k/day) lands on per-brand
		// general-pool IPs that are mid-warmup and already sit at or above
		// daily warmup limits. Adding charter accelerates load and any
		// charter-side spam-rate signal contaminates the general IP. This
		// is preferred over dead-letter at the operator's discretion.
		//
		// Reverts to 'strict' once charter IPs come back from Cloudmark
		// delisting (cohort-trim migration above re-activates them).
		//
		// Idempotent: NOT WHERE clause limits update to current 'strict'
		// rows on charter pools; re-runs are no-ops.
		// ---------------------------------------------------------------------
		{"may11_charter_general_fallback", `UPDATE mailing_ip_pool_preferences pref
    SET isolation_mode = 'normal',
        reason = 'cloudmark-trim 2026-05-11 PM: charter pools fully cold (0 active IPs); intentional fallback to *-general-pool while charter IPs await Cloudmark CSI delisting. Operator decision: route charter to general rather than dead-letter. Reverts to ''strict'' once charter IPs come back active.',
        set_by = 'operator-2026-05-11-pm',
        set_at = NOW()
    FROM mailing_ip_pools p
    WHERE p.id = pref.pool_id
      AND p.name LIKE '%-charter-pool'
      AND pref.isolation_mode = 'strict'`},

		// =====================================================================
		// Send-Day Planner support tables (2026-05-12)
		// Single source of truth for banned creatives + Gate-A attestations
		// surfaced by the new /api/mailing/send-day/* endpoints.
		// =====================================================================
		{"create_banned_creatives_tbl", `CREATE TABLE IF NOT EXISTS mailing_banned_creatives (
			filename TEXT PRIMARY KEY,
			reason TEXT NOT NULL DEFAULT '',
			paused_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Seed today's known-banned creative. This MUST stay in sync with
		// eng_w2_rotation.py BANNED_CREATIVES — the Python set is a backup
		// guard only; the canvas + future deploy scripts read from this
		// table. ON CONFLICT DO NOTHING keeps us idempotent across boots.
		{"seed_banned_creative_trugreen_6w", `INSERT INTO mailing_banned_creatives (filename, reason, paused_at)
		VALUES (
			'trugreen-6weeks-free.html',
			'May 2 ISP content-block; identical body across all 4 brands amplified the fingerprint. Replaced by warby-parker family. See .cursor/rules/sending-throttle.mdc.',
			'2026-05-02 00:00:00+00'
		) ON CONFLICT (filename) DO NOTHING`},

		// Gate-A attestation table — operator-attested host health for v1.
		// Real OVH telemetry will be S3-pushed in a follow-up.
		{"create_gate_attestations_tbl", `CREATE TABLE IF NOT EXISTS mailing_send_day_gate_attestations (
			gate TEXT NOT NULL,
			server_key TEXT NOT NULL,
			state TEXT NOT NULL DEFAULT 'unknown',
			message TEXT NOT NULL DEFAULT '',
			last_checked_at TIMESTAMPTZ,
			updated_by TEXT,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (gate, server_key)
		)`},
		// Seed initial unknown rows so the canvas always has both server slots
		// to render even when no operator has checked off yet.
		{"seed_gate_a_server_a", `INSERT INTO mailing_send_day_gate_attestations (gate, server_key, state, message)
		VALUES ('A', 'server_a', 'unknown', 'Awaiting first operator attestation')
		ON CONFLICT (gate, server_key) DO NOTHING`},
		{"seed_gate_a_server_b", `INSERT INTO mailing_send_day_gate_attestations (gate, server_key, state, message)
		VALUES ('A', 'server_b', 'unknown', 'Awaiting first operator attestation')
		ON CONFLICT (gate, server_key) DO NOTHING`},

		// =====================================================================
		// Cap-Aware Reserve Pool (Slice 1 — schema only, additive)
		// =====================================================================
		// Background: cross_brand_daily_cap=10 today causes a deterministic
		// cap-skip cascade across the 12-brand 15-minute stagger. Late-stagger
		// brands (WF idx=11) see 100% cross_brand_cap_exceeded because earlier
		// brands have consumed every subscriber's cap slot before WF's wave
		// runs. See plan: .cursor/plans/cap-aware_reserve_pool_*.plan.md.
		//
		// This migration is ADDITIVE ONLY — adds three columns + one partial
		// index. No code path uses them until Slice 2/4 ship. Safe to deploy
		// independently as Phase 1 of the rollout.
		//
		// Status values 'reserve' and 'cap_skipped' are NOT constrained by
		// any CHECK (the column is plain varchar), so no constraint changes
		// are required.
		{"reserve_pool_isp_plans_col", `ALTER TABLE mailing_campaign_isp_plans
			ADD COLUMN IF NOT EXISTS audience_reserve_count INTEGER NOT NULL DEFAULT 0`},
		{"reserve_pool_waves_cap_skip_col", `ALTER TABLE mailing_campaign_waves
			ADD COLUMN IF NOT EXISTS cap_skip_count INTEGER NOT NULL DEFAULT 0`},
		{"reserve_pool_waves_reserve_used_col", `ALTER TABLE mailing_campaign_waves
			ADD COLUMN IF NOT EXISTS reserve_used_count INTEGER NOT NULL DEFAULT 0`},
		// Partial index supports the dispatcher's cap-aware claim query
		// (SELECT ... WHERE isp_plan_id=$1 AND status IN ('selected','reserve')
		// ORDER BY (status='selected' DESC), selection_rank ASC). Filtering on
		// status keeps the index narrow (only rows that COULD be claimed) while
		// the (isp_plan_id, status, selection_rank) column order matches the
		// query's most-selective leading predicate.
		{"reserve_pool_claim_lookup_idx", `CREATE INDEX IF NOT EXISTS idx_plan_recipients_claim_lookup
			ON mailing_campaign_plan_recipients (isp_plan_id, status, selection_rank)
			WHERE status IN ('selected', 'reserve')`},

		// =========================================================================
		// Data Partner Ingestion System (May 2026)
		// =========================================================================
		// Forward-facing API for trusted data partners (e.g. Attribits) to inject
		// fresh subscriber records into our sending pipeline. Each partner has one
		// or more datasets (e.g. "Attribits HOME", "Attribits PERSONAL LOAN") that
		// each map to a single vertical. Records flow:
		//   inbound API -> S3 storage -> slicer (suppression check) ->
		//   validator (EmailOversight) -> ready_queue -> drip orchestrator
		//   (15-min mini-campaigns round-robin across DB/HT/MH/QF brands).
		// All tables idempotent. See docs in plan: data-partner-ingestion-system.
		// -------------------------------------------------------------------------
		{"dp_create_data_partners", `CREATE TABLE IF NOT EXISTS data_partners (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL DEFAULT '00000000-0000-0000-0000-000000000001'::uuid,
			name TEXT NOT NULL UNIQUE,
			slug TEXT NOT NULL UNIQUE,
			contact_email TEXT,
			status TEXT NOT NULL DEFAULT 'active',
			notes TEXT,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"dp_create_partner_datasets", `CREATE TABLE IF NOT EXISTS partner_datasets (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			partner_id UUID NOT NULL REFERENCES data_partners(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			slug TEXT NOT NULL,
			vertical TEXT NOT NULL CHECK (vertical IN ('refi_heloc','personal_loans','tax_relief','remodel')),
			flush_window_hours INTEGER NOT NULL DEFAULT 24,
			min_wave_size INTEGER NOT NULL DEFAULT 25,
			max_wave_size INTEGER NOT NULL DEFAULT 5000,
			paused_emergency BOOLEAN NOT NULL DEFAULT false,
			paused_reason TEXT,
			paused_at TIMESTAMPTZ,
			status TEXT NOT NULL DEFAULT 'active',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (partner_id, slug)
		)`},
		// Per-lane daily NEW-RECORD budget (operator 2026-08-05). The drip
		// orchestrator caps per (brand x ISP); this is the per-dataset daily
		// ceiling the Drip Lanes screen edits and drip_lane_release.py meters
		// against (NULL/0 = uncapped). Instant ADD COLUMN on a small table.
		{"dp_datasets_daily_cap",
			`ALTER TABLE partner_datasets ADD COLUMN IF NOT EXISTS daily_cap INTEGER`},
		{"dp_create_partner_api_keys", `CREATE TABLE IF NOT EXISTS partner_api_keys (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			partner_id UUID NOT NULL REFERENCES data_partners(id) ON DELETE CASCADE,
			dataset_id UUID NOT NULL REFERENCES partner_datasets(id) ON DELETE CASCADE,
			key_hash VARCHAR(64) NOT NULL UNIQUE,
			key_prefix VARCHAR(16) NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			last_used_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			revoked_at TIMESTAMPTZ
		)`},
		{"dp_idx_partner_api_keys_hash", `CREATE INDEX IF NOT EXISTS idx_partner_api_keys_hash ON partner_api_keys(key_hash) WHERE status = 'active'`},
		{"dp_create_partner_inbound_batches", `CREATE TABLE IF NOT EXISTS partner_inbound_batches (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			dataset_id UUID NOT NULL REFERENCES partner_datasets(id) ON DELETE CASCADE,
			partner_id UUID NOT NULL REFERENCES data_partners(id) ON DELETE CASCADE,
			s3_bucket TEXT NOT NULL,
			s3_key TEXT NOT NULL,
			record_count INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'received',
			emergency_stopped BOOLEAN NOT NULL DEFAULT false,
			next_record_offset INTEGER NOT NULL DEFAULT 0,
			received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			slicing_started_at TIMESTAMPTZ,
			slicing_completed_at TIMESTAMPTZ,
			completed_at TIMESTAMPTZ,
			last_error TEXT,
			ingest_metadata JSONB NOT NULL DEFAULT '{}'::jsonb
		)`},
		{"dp_idx_pib_dataset_status", `CREATE INDEX IF NOT EXISTS idx_pib_dataset_status ON partner_inbound_batches(dataset_id, status, received_at)`},
		// NOTE: slicing_complete is deliberately NOT in this predicate. It is a
		// terminal state that is never claimed and grows without bound (7.8M rows
		// by 2026-08-21), which destroys the index's selectivity for the slicer's
		// poll. Existing installs are migrated by idx_pib_active_status_received
		// in concurrentIndexSpecs — this entry is IF NOT EXISTS, so editing the
		// predicate here only affects FRESH installs.
		{"dp_idx_pib_status_received", `CREATE INDEX IF NOT EXISTS idx_pib_status_received ON partner_inbound_batches(status, received_at) WHERE status IN ('received','slicing','validating')`},
		{"dp_create_partner_clean_queue", `CREATE TABLE IF NOT EXISTS partner_clean_queue (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			batch_id UUID NOT NULL REFERENCES partner_inbound_batches(id) ON DELETE CASCADE,
			dataset_id UUID NOT NULL REFERENCES partner_datasets(id) ON DELETE CASCADE,
			partner_id UUID NOT NULL REFERENCES data_partners(id) ON DELETE CASCADE,
			vertical TEXT NOT NULL,
			email TEXT NOT NULL,
			email_md5 VARCHAR(32) NOT NULL,
			isp_family TEXT NOT NULL DEFAULT 'other',
			status TEXT NOT NULL DEFAULT 'pending_eo',
			eo_result_code INTEGER,
			eo_result TEXT,
			eo_attempts INTEGER NOT NULL DEFAULT 0,
			mailed_campaign_id UUID,
			mailed_brand TEXT,
			ingested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			validated_at TIMESTAMPTZ,
			claimed_at TIMESTAMPTZ,
			mailed_at TIMESTAMPTZ,
			extra_metadata JSONB NOT NULL DEFAULT '{}'::jsonb
		)`},
		{"dp_idx_pcq_batch", `CREATE INDEX IF NOT EXISTS idx_pcq_batch ON partner_clean_queue(batch_id)`},
		{"dp_idx_pcq_dataset_status_ingested", `CREATE INDEX IF NOT EXISTS idx_pcq_dataset_status_ingested ON partner_clean_queue(dataset_id, status, ingested_at)`},
		{"dp_idx_pcq_status_ready", `CREATE INDEX IF NOT EXISTS idx_pcq_status_ready ON partner_clean_queue(vertical, status, ingested_at) WHERE status = 'ready'`},
		{"dp_idx_pcq_status_pending_eo", `CREATE INDEX IF NOT EXISTS idx_pcq_status_pending_eo ON partner_clean_queue(ingested_at) WHERE status = 'pending_eo'`},
		{"dp_idx_pcq_isp_family", `CREATE INDEX IF NOT EXISTS idx_pcq_isp_family ON partner_clean_queue(dataset_id, isp_family, status)`},
		{"dp_idx_pcq_email_md5", `CREATE INDEX IF NOT EXISTS idx_pcq_email_md5 ON partner_clean_queue(email_md5)`},
		{"dp_create_partner_drip_state", `CREATE TABLE IF NOT EXISTS partner_drip_state (
			vertical TEXT PRIMARY KEY,
			next_brand_index INTEGER NOT NULL DEFAULT 0,
			last_wave_at TIMESTAMPTZ,
			last_wave_campaign_id UUID,
			last_wave_brand TEXT,
			last_wave_size INTEGER,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"dp_seed_partner_drip_state", `INSERT INTO partner_drip_state (vertical, next_brand_index)
			VALUES ('refi_heloc', 0), ('personal_loans', 1), ('tax_relief', 2), ('remodel', 3)
			ON CONFLICT (vertical) DO NOTHING`},
		{"dp_create_partner_drip_creatives", `CREATE TABLE IF NOT EXISTS partner_drip_creatives (
			vertical TEXT NOT NULL,
			brand TEXT NOT NULL,
			creative_filename TEXT NOT NULL,
			subject_line TEXT NOT NULL,
			preheader TEXT NOT NULL DEFAULT '',
			from_name TEXT NOT NULL,
			offer_id UUID,
			active BOOLEAN NOT NULL DEFAULT true,
			effective_from TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_by TEXT,
			PRIMARY KEY (vertical, brand)
		)`},
		// Per-touch offer override (operator 2026-07-08): a nullable offer_id on
		// the touch-1 creative row lets a single vertical run a ladder of DIFFERENT
		// offers per touch. When set, the orchestrator uses THIS offer for the
		// creative fallback AND stamps it as the deploy payload's OfferID so the
		// per-touch offer's DNM/offer-suppression is scrubbed (compliance). NULL =
		// fall back to the dataset's offer_id exactly as before (no behavior change).
		{"dp_add_creatives_offer_id", `ALTER TABLE partner_drip_creatives ADD COLUMN IF NOT EXISTS offer_id UUID`},
		{"dp_create_partner_drip_copy_lines", `CREATE TABLE IF NOT EXISTS partner_drip_copy_lines (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			vertical TEXT NOT NULL,
			line_kind TEXT NOT NULL CHECK (line_kind IN ('subject', 'preheader')),
			copy_text TEXT NOT NULL,
			sort_order INTEGER NOT NULL DEFAULT 0,
			active BOOLEAN NOT NULL DEFAULT true,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"dp_idx_partner_drip_copy_lines", `CREATE INDEX IF NOT EXISTS idx_partner_drip_copy_lines_vertical_kind
			ON partner_drip_copy_lines(vertical, line_kind) WHERE active = true`},
		{"dp_copy_lines_from_name_kind", `
			DO $$ BEGIN
				ALTER TABLE partner_drip_copy_lines
					DROP CONSTRAINT IF EXISTS partner_drip_copy_lines_line_kind_check;
			EXCEPTION WHEN undefined_object THEN NULL;
			END $$;
			ALTER TABLE partner_drip_copy_lines
				ADD CONSTRAINT partner_drip_copy_lines_line_kind_check
				CHECK (line_kind IN ('subject', 'preheader', 'from_name'))`},
		// Seed all 16 (vertical, brand) creative rows. The 05132026 dated files
		// exist in docs/emails/ — verified during plan phase. Brand short codes:
		// db = Discount Blog, ht = History Thinking, mh = My Own Health, qf = Quiz Fiesta.
		// From-names match the brand voices used in deploy_may12_mature.py.
		{"dp_seed_creative_refi_db", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('refi_heloc', 'db', 'amerisave-db-newsletter-05132026.html',
				'Lock in todays HELOC rate before the next Fed move',
				'Tap your home equity at rates that are still historically low — see your personalized offer.',
				'Jamie @ Discount Blog')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_refi_ht", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('refi_heloc', 'ht', 'amerisave-ht-newsletter-05132026.html',
				'A history of low rates — and what it means for you',
				'Homeowners who refinance now could save thousands. See what AmeriSave can do.',
				'History Thinking')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_refi_mh", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('refi_heloc', 'mh', 'amerisave-mh-newsletter-05132026.html',
				'Your home equity could be working harder for you',
				'Homeowners are unlocking cash for repairs, healthcare bills, and family. See your offer.',
				'Arnold @ My Own Health')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_refi_qf", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('refi_heloc', 'qf', 'amerisave-qf-newsletter-05132026.html',
				'Did you know your home equity could fund this?',
				'Most homeowners do not realize how much they can borrow. AmeriSave will show you in 60 seconds.',
				'Quiz Master')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_pl_db", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('personal_loans', 'db', 'personal-loans-db-newsletter-05132026.html',
				'A personal loan from $1,000 to $100,000 — see your rate',
				'No collateral. No prepayment penalties. Pre-qualified offers in under 2 minutes.',
				'Jamie @ Discount Blog')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_pl_ht", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('personal_loans', 'ht', 'personal-loans-ht-newsletter-05132026.html',
				'Pay down high-interest debt the smart way',
				'A personal loan can consolidate credit cards into one fixed monthly payment.',
				'History Thinking')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_pl_mh", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('personal_loans', 'mh', 'personal-loans-mh-newsletter-05132026.html',
				'Cover the bills that life keeps stacking up',
				'A personal loan can consolidate medical bills, dental work, and emergency expenses.',
				'Arnold @ My Own Health')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_pl_qf", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('personal_loans', 'qf', 'personal-loans-qf-newsletter-05132026.html',
				'How much could you borrow? Take the 60-second quiz',
				'Most folks do not know the rate they qualify for. Find out without a hard pull.',
				'Quiz Master')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_tax_db", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('tax_relief', 'db', 'optima-tax-relief-db-newsletter-05132026.html',
				'Owe the IRS more than $10K? You may qualify for relief',
				'Optima Tax Relief has resolved over $1 billion in tax debt. See if you qualify.',
				'Jamie @ Discount Blog')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_tax_ht", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('tax_relief', 'ht', 'optima-tax-relief-ht-newsletter-05132026.html',
				'A short history of IRS amnesty programs',
				'You may qualify for an Offer in Compromise — see how Optima Tax Relief can help.',
				'History Thinking')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_tax_mh", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('tax_relief', 'mh', 'optima-tax-relief-mh-newsletter-05132026.html',
				'Tax debt stress affects your health — here is the way out',
				'Optima Tax Relief negotiates with the IRS so you can sleep at night.',
				'Arnold @ My Own Health')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_tax_qf", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('tax_relief', 'qf', 'optima-tax-relief-qf-newsletter-05132026.html',
				'IRS Quiz: how much could Optima reduce your tax debt?',
				'Take the 60-second qualification quiz from Optima Tax Relief. No commitment.',
				'Quiz Master')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_remodel_db", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('remodel', 'db', 'renewal-by-andersen-db-newsletter-05132026.html',
				'New windows that pay you back month after month',
				'Renewal by Andersen windows can cut energy bills and refresh your home.',
				'Jamie @ Discount Blog')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_remodel_ht", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('remodel', 'ht', 'renewal-by-andersen-ht-newsletter-05132026.html',
				'Window technology has come a long way — see what is new',
				'Renewal by Andersen offers a free in-home consultation. No obligation.',
				'History Thinking')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_remodel_mh", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('remodel', 'mh', 'renewal-by-andersen-mh-newsletter-05132026.html',
				'Drafty old windows are making your home work harder',
				'Renewal by Andersen energy-efficient windows can lower your bills and improve comfort.',
				'Arnold @ My Own Health')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_seed_creative_remodel_qf", `INSERT INTO partner_drip_creatives (vertical, brand, creative_filename, subject_line, preheader, from_name)
			VALUES ('remodel', 'qf', 'renewal-by-andersen-qf-newsletter-05132026.html',
				'Quiz: how much could new windows save you each year?',
				'Take the 60-second quiz from Renewal by Andersen and find out.',
				'Quiz Master')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"dp_create_partner_isp_distribution_overrides", `CREATE TABLE IF NOT EXISTS partner_isp_distribution_overrides (
			dataset_id UUID NOT NULL REFERENCES partner_datasets(id) ON DELETE CASCADE,
			isp TEXT NOT NULL,
			pct_override DECIMAL(5,4) NOT NULL,
			max_per_wave INTEGER,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_by TEXT,
			PRIMARY KEY (dataset_id, isp)
		)`},
		// Per-drip DAILY ISP budget (drip-specific caps doctrine, core.md §14
		// 2026-08-06). A row's daily_cap gives its dataset a lane-owned daily
		// new-record budget for that ISP, counted per (dataset, ISP) across ALL
		// brands — replacing the shared per-brand PARTNER_DRIP_DAILY_ISP_CAPS
		// env value for that lane. NULL = lane stays on the global default.
		{"dp_add_isp_overrides_daily_cap", `ALTER TABLE partner_isp_distribution_overrides ADD COLUMN IF NOT EXISTS daily_cap INTEGER`},
		{"dp_create_partner_admin_audit_log", `CREATE TABLE IF NOT EXISTS partner_admin_audit_log (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			actor TEXT NOT NULL,
			action TEXT NOT NULL,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			before_state JSONB,
			after_state JSONB,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"dp_idx_audit_target", `CREATE INDEX IF NOT EXISTS idx_dp_audit_target ON partner_admin_audit_log(target_type, target_id, created_at DESC)`},
		// Partner-drip campaign tag column on mailing_campaigns so we can find / archive
		// the mini-campaigns later. NULL for non-partner campaigns; "data_partner_<slug>"
		// for partner-drip waves. Cheap, indexed, no FK so we can keep the column even
		// after a partner is deleted.
		{"dp_add_campaign_partner_tag", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS partner_drip_tag TEXT`},
		{"dp_idx_campaign_partner_tag", `CREATE INDEX IF NOT EXISTS idx_mc_partner_drip_tag ON mailing_campaigns(partner_drip_tag, scheduled_at) WHERE partner_drip_tag IS NOT NULL`},
		// partner_dataset_id: the dataset FK stamped alongside partner_drip_tag by
		// stampPartnerAttributionOnCampaign (orchestrator). It already exists in
		// production (added out-of-band) but was never codified — without it the
		// orchestrator's combined UPDATE (sets BOTH columns) errors and writes
		// NEITHER tag, breaking the Campaign Center partner-drip rollup. Codified
		// idempotently so fresh / local environments match prod.
		{"dp_add_campaign_partner_dataset_id", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS partner_dataset_id UUID`},

		// Data Partners Master List — every record promoted from partner_clean_queue
		// becomes a mailing_subscribers row attached to this list. Per-vertical
		// segmentation happens via per-wave static segments built by the drip
		// orchestrator. Fixed UUID so the orchestrator can reference it without
		// a separate lookup. Idempotent: already exists rows are left alone.
		{"dp_seed_master_list", `INSERT INTO mailing_lists (id, organization_id, name, description, status)
			SELECT '00000000-0000-0000-0000-0000d4ada4a7'::uuid,
			       '00000000-0000-0000-0000-000000000001'::uuid,
			       'Data Partners Master',
			       'Auto-managed list for inbound data partner records. Subscribers populated by partner_drip_orchestrator. Do not edit manually.',
			       'active'
			WHERE NOT EXISTS (SELECT 1 FROM mailing_lists WHERE id = '00000000-0000-0000-0000-0000d4ada4a7'::uuid)`},

		// =====================================================================
		// May 12 2026: WF pool reassert — final-position migration that runs
		// after every downstream mh-* revert (phase10_ipxo_yh_redistribute,
		// phase12_ipxo_out_of_yahoo, phase19_fix_ipxo_yh_hostnames).
		//
		// MUST live at the END of this slice (runStartupMigrations) because
		// production ECS does not set DB_ADMIN_URL → runAdminMigrations is
		// a silent no-op there. Original placement in runAdminMigrations
		// (commit 4e11010) silently failed against production; hot-fixed
		// 2026-05-12 evening to move into runStartupMigrations after the
		// initial deploy verification caught the .202/.203/.205 IPs still
		// routed to mh-* pools.
		//
		// The original may09b_reassign_wf_harvested_ips (line ~3541) is
		// silently reverted on every boot because phase10/12/19 re-anchor
		// 144.225.178.{202,203,205} back to mh-apple/mh-comcast/mh-charter.
		// This migration runs last so it wins the revert race and keeps
		// DB state aligned with PMTA reality (Server B has the IPs renamed
		// to mta-wf-gn[1-3] since 2026-05-09). Donor-pool impact: mh-apple
		// retains 6 active IPs after .202 leaves; .203/.205 already cold
		// in mh-comcast/mh-charter from May 8 Cloudmark trim.
		// =====================================================================
		{"may12_wf_pool_reassert", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    wf_pool_id UUID;
    rec RECORD;
BEGIN
    SELECT id INTO wf_pool_id
      FROM mailing_ip_pools
     WHERE name = 'wf-general-pool' AND organization_id = org_id;

    IF wf_pool_id IS NULL THEN
        RETURN;
    END IF;

    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.202', 'mta-wf-gn1.mail.em.warrantyforyou.com'),
            ('144.225.178.203', 'mta-wf-gn2.mail.em.warrantyforyou.com'),
            ('144.225.178.205', 'mta-wf-gn3.mail.em.warrantyforyou.com')
        ) AS t(ip_addr, hostname)
    LOOP
        UPDATE mailing_ip_addresses
           SET pool_id = wf_pool_id,
               hostname = rec.hostname,
               status = 'active',
               warmup_stage = COALESCE(NULLIF(warmup_stage, ''), 'engaged'),
               updated_at = NOW()
         WHERE ip_address = rec.ip_addr::inet;
    END LOOP;
END $$`},

		// =====================================================================
		// May 29 2026: segment catalog cleanup — Phase A (schema)
		//
		// Adds a `category` column to mailing_segments so the wizard and
		// dashboard can filter the catalog by semantic type instead of
		// scrolling 11k+ unstructured rows. Companion frontend work in
		// PMTACampaignWizard.tsx and ListPortal.tsx surfaces filters and
		// badges off this field. Backfill is name-pattern driven and
		// idempotent — only touches rows still flagged 'uncategorized'.
		//
		// Source-of-truth enum (keep in sync with seg_category_metadata.ts
		// in upside-down/web): engagement_brand, engagement_global,
		// engagement_isp, framework, funnel, cohort_static,
		// suppression_exclusion, partner_wave_static, legacy_snapshot,
		// uncategorized. Pre-deploy direct API build of 102 engagement
		// segments lives in .scratch/may29_seed_engagement_segments.py.
		// =====================================================================
		{"may29_seg_add_category_col", `ALTER TABLE mailing_segments
			ADD COLUMN IF NOT EXISTS category TEXT NOT NULL DEFAULT 'uncategorized'`},
		{"may29_seg_backfill_engagement_brand", `UPDATE mailing_segments
			SET category = 'engagement_brand'
			WHERE category = 'uncategorized'
			  AND name ~ '^[A-Z]{2,3} (7|14|30|60)D (Openers|Clickers)$'`},
		{"may29_seg_backfill_engagement_global", `UPDATE mailing_segments
			SET category = 'engagement_global'
			WHERE category = 'uncategorized'
			  AND name ~ '^Global (7|14|30|60)D (Openers|Clickers)$'`},
		{"may29_seg_backfill_engagement_isp", `UPDATE mailing_segments
			SET category = 'engagement_isp'
			WHERE category = 'uncategorized'
			  AND name ~ '^(Discount Blog|Quiz Fiesta|History Thinking|My Own Health|Business Weekly Pro|Financial Calculate|Consumer Pro|Home Warranty Services|Refinance Rates USA|Thing of the Day|Your Insurance Hub|My Repair DIY|Casa Insure|Learn Personal Loans|Rates Bazar|Warranty For You) - .* - (Openers|Clickers)$'`},
		// Jun 4 2026: vertical (data-provenance) engagement segments. These are
		// named "{Vertical Label} {N}D {Openers|Clickers}" and are created by
		// seed_vertical_engagement_segments.py with category set explicitly;
		// this backfill is an idempotent safety net for any that arrive
		// uncategorized. Vertical labels come from vertical_metadata.py. The
		// 2-3 uppercase-letter brand rule above cannot match these (vertical
		// labels are mixed-case words), so there is no collision.
		{"jun04_seg_backfill_engagement_vertical", `UPDATE mailing_segments
			SET category = 'engagement_vertical'
			WHERE category = 'uncategorized'
			  AND name ~ '^(Mortgage|Finance|Lawn Care|Remodel|Tax Relief) (7|14|30|60)D (Openers|Clickers)$'`},
		{"may29_seg_backfill_framework", `UPDATE mailing_segments
			SET category = 'framework'
			WHERE category = 'uncategorized'
			  AND name LIKE 'Framework-%'`},
		{"may29_seg_backfill_funnel", `UPDATE mailing_segments
			SET category = 'funnel'
			WHERE category = 'uncategorized'
			  AND name ~ ' W\d - .*funnel'`},
		{"may29_seg_backfill_cohort_static", `UPDATE mailing_segments
			SET category = 'cohort_static'
			WHERE category = 'uncategorized'
			  AND (name LIKE 'Converters-%'
			    OR name LIKE 'WCM-%'
			    OR name LIKE 'List-WCM-%'
			    OR name LIKE 'Vertical-%'
			    OR name LIKE 'Master%'
			    OR name LIKE 'Mailgun-Engaged-%')`},
		{"may29_seg_backfill_suppression_exclusion", `UPDATE mailing_segments
			SET category = 'suppression_exclusion'
			WHERE category = 'uncategorized'
			  AND (name LIKE 'Welcome-Saturated%'
			    OR name LIKE '% Cold Remail Guard%'
			    OR name ~ '^[A-Z]{2,3} Sent \d+D ')`},
		{"may29_seg_backfill_partner_wave", `UPDATE mailing_segments
			SET category = 'partner_wave_static'
			WHERE category = 'uncategorized'
			  AND name LIKE 'data-partner-wave-%'`},
		{"may29_seg_backfill_legacy_snapshot", `UPDATE mailing_segments
			SET category = 'legacy_snapshot'
			WHERE category = 'uncategorized'
			  AND (name ~ '^Global ISP-Targeted Engaged .* \(\d{4}-\d{2}-\d{2}\)$'
			    OR name ~ '^[A-Z]{2,3} ISP-Targeted Engaged '
			    OR name ~ '^(Apr|May)\d')`},
		{"may29_seg_category_index", `CREATE INDEX IF NOT EXISTS idx_segments_org_category_status
			ON mailing_segments(organization_id, category, status)`},

		// =====================================================================
		// May 29 2026: segment catalog cleanup — Phase D (archive stale)
		//
		// Archives partner_wave_static and legacy_snapshot segments older than
		// 7 days that have no non-terminal referencing campaigns. The
		// partner_drip_orchestrator (worker/partner_drip_orchestrator.go:1174)
		// creates one-shot static segments per wave but never cleans them up,
		// which is why production has 11k+ segments. We archive (status='archived'),
		// never delete, so the catalog stays manageable and rows remain available
		// for historical audit.
		//
		// Safety: we only archive if no non-terminal campaign references the
		// segment as its primary target (mailing_campaigns.segment_id) or in
		// its pmta_config->'campaign_input' JSONB inclusion_segments /
		// exclusion_segments arrays. Terminal statuses ('sent','cancelled',
		// 'failed') don't matter for future scheduling.
		// =====================================================================
		// PRUNED (REQ-094, 2026-09-01): may29_seg_archive_stale_partner_waves.
		// This is recurring hygiene, not a migration, and it has never run: the
		// anti-join evaluates two JSONB `@>` containment tests against
		// mailing_campaigns for every candidate segment with no index able to
		// serve them, so it was cancelled at 5s on every boot — which is why the
		// 11k+ segment backlog described above still exists. Its live owner is
		// SegmentCleanupWorker (internal/worker/segment_cleanup.go), whose
		// Phase-2 self-pruning archives unreferenced segments on an hourly
		// ticker with a real budget. The cheaper legacy_snapshot sibling below
		// stays.
		{"may29_seg_archive_stale_legacy_snapshots", `UPDATE mailing_segments s
			SET status = 'archived', updated_at = NOW()
			WHERE s.status NOT IN ('archived','inactive')
			  AND s.category = 'legacy_snapshot'
			  AND s.created_at < NOW() - INTERVAL '7 days'
			  AND NOT EXISTS (
			    SELECT 1 FROM mailing_campaigns c
			    WHERE c.status IN ('scheduled','sending','preparing','finalizing_audience','paused')
			      AND (
			        c.segment_id = s.id
			        OR c.pmta_config->'campaign_input'->'inclusion_segments' @> to_jsonb(s.id::text)
			        OR c.pmta_config->'campaign_input'->'exclusion_segments' @> to_jsonb(s.id::text)
			      )
			  )`},

		// ────────────────────────────────────────────────────────────────────
		// Click-Drip Journey infrastructure (Phase 1, 2026-06-01)
		// Backs the Everflow click-postback → journey enrollment pipeline.
		// All inert until Phase 3 wires the email-node metadata override and
		// seeds journey records. Safe to deploy at any time.
		// ────────────────────────────────────────────────────────────────────
		{"jun01_click_drip_offer_journey_map", `CREATE TABLE IF NOT EXISTS mailing_offer_journey_map (
			everflow_offer_id VARCHAR(64) PRIMARY KEY,
			click_journey_id  VARCHAR(64),
			payout_type       VARCHAR(16) NOT NULL DEFAULT 'UNKNOWN',
			enabled           BOOLEAN NOT NULL DEFAULT FALSE,
			notes             TEXT DEFAULT '',
			created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"jun01_click_drip_offer_journey_map_payout_chk", `DO $$ BEGIN
			ALTER TABLE mailing_offer_journey_map
				ADD CONSTRAINT mailing_offer_journey_map_payout_type_check
				CHECK (payout_type IN ('CPM','eCPM','CPA','CPL','CPC','IO','PRV','UNKNOWN'));
		EXCEPTION WHEN duplicate_object THEN NULL; WHEN OTHERS THEN NULL; END $$`},

		{"jun01_click_drip_event_triggers", `CREATE TABLE IF NOT EXISTS mailing_journey_event_triggers (
			id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			source               VARCHAR(64) NOT NULL,
			everflow_offer_id    VARCHAR(64) NOT NULL,
			subscriber_id        UUID NOT NULL,
			subscriber_email     VARCHAR(255),
			sub2_brand           VARCHAR(128) DEFAULT '',
			sub3_campaign_id     VARCHAR(64) DEFAULT '',
			click_id             VARCHAR(128) DEFAULT '',
			sending_profile_id   UUID,
			sending_domain       VARCHAR(128) DEFAULT '',
			click_url            TEXT DEFAULT '',
			status               VARCHAR(32) NOT NULL DEFAULT 'pending',
			skip_reason          TEXT DEFAULT '',
			received_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			processed_at         TIMESTAMPTZ
		)`},
		{"jun01_click_drip_event_triggers_pending_idx", `CREATE INDEX IF NOT EXISTS idx_mjet_pending_received
			ON mailing_journey_event_triggers(status, received_at)
			WHERE status = 'pending'`},
		{"jun01_click_drip_event_triggers_idem_idx", `CREATE INDEX IF NOT EXISTS idx_mjet_idempotency
			ON mailing_journey_event_triggers(subscriber_id, everflow_offer_id, received_at DESC)`},

		{"jun01_click_drip_reminder_subjects", `CREATE TABLE IF NOT EXISTS mailing_offer_reminder_subjects (
			everflow_offer_id  VARCHAR(64) NOT NULL,
			sequence_index     SMALLINT NOT NULL,
			subject            TEXT NOT NULL DEFAULT '',
			preheader          TEXT DEFAULT '',
			from_name_override VARCHAR(128) DEFAULT '',
			enabled            BOOLEAN NOT NULL DEFAULT TRUE,
			notes              TEXT DEFAULT '',
			updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (everflow_offer_id, sequence_index)
		)`},

		// Per-touch BODY override (2026-08-02). Without it a reminder's body is
		// whatever campaign the subscriber happened to click, so an August
		// creative can ship under a June subject — offer 420 was pairing a
		// "Ends 7/5" subject with Aug-1 partner-drip bodies. When body_html is
		// set the sender uses it for that touch instead, making the touch a
		// coherent, reviewable unit. Safe ALTER: 64 rows, 72 kB, no inbound FKs,
		// no steady lock holders (unlike mailing_campaigns).
		{"aug02_click_drip_touch_body", `ALTER TABLE mailing_offer_reminder_subjects
			ADD COLUMN IF NOT EXISTS body_html TEXT`},

		// The touch's creative is a REFERENCE into Creative Studio's OFFERS
		// sub-view — mailing_offer_proofs, the approved advertiser proofs
		// (operator correction 2026-08-02). NOT mailing_creatives: that is
		// Studio's LIBRARY (generate saves), and it is the wrong pool for an
		// offer lane. The proofs registry is where approval actually lives —
		// 63 of 87 proofs are approved AND active, versus 2 of 121 in the
		// library — and it additionally carries approved_domains, approved_isps
		// and the offer's from_names, none of which the library has.
		//
		// creative_id below is the superseded library reference, kept because it
		// already shipped; nothing reads it. proof_id is the live pointer.
		{"aug02_click_drip_touch_creative_ref", `ALTER TABLE mailing_offer_reminder_subjects
			ADD COLUMN IF NOT EXISTS creative_id UUID`},
		{"aug02_click_drip_touch_proof_ref", `ALTER TABLE mailing_offer_reminder_subjects
			ADD COLUMN IF NOT EXISTS proof_id UUID`},

		// Creative-version registry (2026-08-02). Operator rule: a touch's
		// metrics are the LIFETIME value of that creative + subject combination,
		// and changing ANY part of it sunsets the old numbers into a historical
		// aggregate rather than blending them into the new copy's stats.
		//
		// content_hash is taken over (subject, preheader, from_name_override,
		// body_html). The sender folds it into the shadow-campaign id, so each
		// version already owns a distinct campaign_id and its metrics separate
		// themselves through the existing lake path — no per-version counters to
		// maintain and nothing to backfill. This table is the human-readable
		// side: what each version actually SAID, and when it was live.
		//
		// CREATE TABLE takes no lock on any hot table, which is why the version
		// key lives here rather than as another column on mailing_campaigns.
		{"aug02_clickdrip_touch_versions", `CREATE TABLE IF NOT EXISTS mailing_clickdrip_touch_versions (
			everflow_offer_id  VARCHAR(64) NOT NULL,
			node_id            TEXT NOT NULL,
			content_hash       TEXT NOT NULL,
			sequence_index     SMALLINT NOT NULL DEFAULT 0,
			subject            TEXT DEFAULT '',
			preheader          TEXT DEFAULT '',
			from_name_override TEXT DEFAULT '',
			body_html          TEXT,
			-- The shadow campaign this version's sends are attributed to. Stored
			-- at registration so the API can pull per-version metrics with a
			-- plain campaign_id lookup instead of re-deriving the UUIDv5 across
			-- package boundaries.
			shadow_campaign_id UUID,
			first_seen_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_seen_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			superseded_at      TIMESTAMPTZ,
			PRIMARY KEY (everflow_offer_id, node_id, content_hash)
		)`},
		{"aug02_clickdrip_touch_versions_idx", `CREATE INDEX IF NOT EXISTS idx_clickdrip_touch_versions_lane
			ON mailing_clickdrip_touch_versions (everflow_offer_id, node_id, last_seen_at DESC)`},

		{"jun01_click_drip_enrollment_exit_cols", `ALTER TABLE mailing_journey_enrollments
			ADD COLUMN IF NOT EXISTS exited_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS exit_reason TEXT,
			ADD COLUMN IF NOT EXISTS converted_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS enrolled_via VARCHAR(64) DEFAULT '',
			ADD COLUMN IF NOT EXISTS enrollment_offer_id VARCHAR(64) DEFAULT ''`},
		{"jun01_click_drip_enrollment_offer_idx", `CREATE INDEX IF NOT EXISTS idx_journey_enrollments_active_by_offer
			ON mailing_journey_enrollments(enrollment_offer_id, status)
			WHERE status = 'active' AND enrollment_offer_id <> ''`},

		// ────────────────────────────────────────────────────────────────────
		// Click-Drip Journey seed data (Phase 3, 2026-06-01)
		//
		// One shared journey graph (4 emails at +1h, +6h, +24h, +72h after
		// click) + two offer→journey map rows + 8 starter subject lines.
		//
		// Metal Roofing (9539) ships enabled=TRUE (operator-approved go-live
		// per send-day brief). NDR (7667) ships enabled=FALSE so operator
		// can flip it after Metal Roofing soaks 24h:
		//   UPDATE mailing_offer_journey_map SET enabled=true WHERE everflow_offer_id='7667';
		// ────────────────────────────────────────────────────────────────────
		{"jun01_click_drip_journey_4touch_72h", `INSERT INTO mailing_journeys (id, name, description, status, nodes, connections, created_at, updated_at)
			VALUES (
				'click-drip-4touch-72h',
				'Click-Drip 4-Touch (+1h, +6h, +24h, +72h)',
				'Standard click-drip journey: subscriber clicks an offer, 4 reminder emails fire over 72 hours, all from the original brand domain reusing the original creative. Subjects per-offer in mailing_offer_reminder_subjects.',
				'active',
				'[
					{"id":"trig","type":"trigger","config":{"triggerType":"event","eventType":"click_postback"},"connections":["delay-1h"]},
					{"id":"delay-1h","type":"delay","config":{"delayValue":1,"delayUnit":"hours"},"connections":["email-0"]},
					{"id":"email-0","type":"email","config":{"reminder_sequence_index":0,"subject":"","html_content":""},"connections":["delay-5h"]},
					{"id":"delay-5h","type":"delay","config":{"delayValue":5,"delayUnit":"hours"},"connections":["email-1"]},
					{"id":"email-1","type":"email","config":{"reminder_sequence_index":1,"subject":"","html_content":""},"connections":["delay-18h"]},
					{"id":"delay-18h","type":"delay","config":{"delayValue":18,"delayUnit":"hours"},"connections":["email-2"]},
					{"id":"email-2","type":"email","config":{"reminder_sequence_index":2,"subject":"","html_content":""},"connections":["delay-48h"]},
					{"id":"delay-48h","type":"delay","config":{"delayValue":48,"delayUnit":"hours"},"connections":["email-3"]},
					{"id":"email-3","type":"email","config":{"reminder_sequence_index":3,"subject":"","html_content":""},"connections":["goal"]},
					{"id":"goal","type":"goal","config":{},"connections":[]}
				]'::jsonb,
				'[
					{"from":"trig","to":"delay-1h"},
					{"from":"delay-1h","to":"email-0"},
					{"from":"email-0","to":"delay-5h"},
					{"from":"delay-5h","to":"email-1"},
					{"from":"email-1","to":"delay-18h"},
					{"from":"delay-18h","to":"email-2"},
					{"from":"email-2","to":"delay-48h"},
					{"from":"delay-48h","to":"email-3"},
					{"from":"email-3","to":"goal"}
				]'::jsonb,
				NOW(), NOW()
			) ON CONFLICT (id) DO NOTHING`},

		{"jun01_click_drip_map_metalroofing", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('9539', 'click-drip-4touch-72h', 'CPM', TRUE, 'Metal Roofing - first click-drip live offer (2026-06-01)')
			ON CONFLICT (everflow_offer_id) DO NOTHING`},

		{"jun01_click_drip_map_ndr", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('7667', 'click-drip-4touch-72h', 'eCPM', FALSE, 'National Debt Relief - paused at launch; operator flips enabled=true after Metal Roofing 24h soak')
			ON CONFLICT (everflow_offer_id) DO NOTHING`},

		// ────────────────────────────────────────────────────────────────────
		// Click-Drip internal-click trigger: cratoolpro slug → everflow offer id
		// (2026-06-02).
		//
		// Everflow's per-offer click postbacks don't reliably reach us (they
		// fire on conversion + macro substitution is flaky), so real clicks never
		// entered the drip. The JourneyClickTrackingEnroller worker instead reads
		// internal click events (mailing_tracking_events) and resolves the offer
		// from the cratoolpro money-URL's trailing slug
		// (https://www.cratoolpro.com/BJB4Q5BF/<SLUG>/). This table is that
		// slug → everflow_offer_id dictionary.
		//
		// Slugs verified 2026-06-02 from deploy scripts, live review-forge
		// creatives, and the operator's authoritative map. NDR uses GK847MZ
		// (shared with the 7412 partner-drip link); we point it at the journey's
		// 7667 entry per operator direction ("keep true to the dictionary").
		// Operator can correct any row with a single UPDATE — no redeploy.
		// ────────────────────────────────────────────────────────────────────
		{"jun02_click_drip_offer_slug_map", `CREATE TABLE IF NOT EXISTS mailing_offer_slug_map (
			cratoolpro_slug   VARCHAR(64) PRIMARY KEY,
			everflow_offer_id VARCHAR(64) NOT NULL,
			offer_name        TEXT DEFAULT '',
			enabled           BOOLEAN NOT NULL DEFAULT TRUE,
			notes             TEXT DEFAULT '',
			created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"jun02_click_drip_offer_slug_map_offer_idx", `CREATE INDEX IF NOT EXISTS idx_offer_slug_map_everflow
			ON mailing_offer_slug_map(everflow_offer_id)`},
		{"jun02_click_drip_offer_slug_seed", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('KW3Q1DJ', '9539', 'Get Metal Roofing',     TRUE,  'creative_id 643104; operator-confirmed 2026-06-02'),
			('K62P438', '9135', 'Affordable Windows USA', TRUE,  'creative_id 153833; operator-confirmed 2026-06-02'),
			('CL38PFR', '5990', 'CarShield Auto Warranty',TRUE,  'deploy script map 2026-06-02'),
			('J876SLX', '8614', 'AmeriSave HELOC',        TRUE,  'deploy script + Go offers catalog'),
			('J345SSD', '8511', 'Optima Tax Relief',      TRUE,  'deploy script map 2026-06-02'),
			('93W8N2N', '4575', 'Quicken Loans',          TRUE,  'deploy script + Go offers catalog'),
			('GK847MZ', '7667', 'National Debt Relief',   TRUE,  'NDR creatives use GK847MZ (also 7412 partner-drip); mapped to journey 7667 per operator 2026-06-02'),
			('7N8NS1K', '3776', 'Renewal by Andersen',    TRUE,  'Apr-29 operator map; appears as Quicken cross-sell; low volume')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun02_click_drip_enroller_cursor", `CREATE TABLE IF NOT EXISTS mailing_clickdrip_enroller_cursor (
			id             SMALLINT PRIMARY KEY DEFAULT 1,
			last_event_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CHECK (id = 1)
		)`},

		// Metal Roofing reminder subjects (4 steps, sequence_index 0..3)
		{"jun01_click_drip_subjects_9539_0", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9539', 0, 'You looked at metal roofing — quick reminder', 'Your luxury roofing quote is just one click away.', TRUE, '+1h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun01_click_drip_subjects_9539_1", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9539', 1, 'Did you forget about your roofing quote?', 'A few neighbors locked theirs in this week.', TRUE, '+6h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun01_click_drip_subjects_9539_2", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9539', 2, 'Last chance for free roofing inspection', 'Same offer, one-day window left.', TRUE, '+24h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun01_click_drip_subjects_9539_3", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9539', 3, 'Final reminder: your roofing quote is waiting', 'Closing this out — last touch before we move on.', TRUE, '+72h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},

		// NDR reminder subjects (4 steps; rows seeded but offer_journey_map is enabled=FALSE)
		{"jun01_click_drip_subjects_7667_0", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('7667', 0, 'Quick follow-up on your debt relief inquiry', 'A specialist can call you back today.', TRUE, '+1h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun01_click_drip_subjects_7667_1", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('7667', 1, 'Did you finish reviewing your debt options?', 'No-pressure 5-minute review of what you saw earlier.', TRUE, '+6h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun01_click_drip_subjects_7667_2", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('7667', 2, 'Your debt relief consultation is still available', 'Pre-qualification takes about 90 seconds.', TRUE, '+24h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun01_click_drip_subjects_7667_3", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('7667', 3, 'Final note about your debt relief application', 'Closing this out — last touch before we move on.', TRUE, '+72h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},

		// Sam's Club click-drip (2026-06-05): partner drip uses eos57ytf affiliate
		// links (https://www.eos57ytf.com/K4C5ZLC/PS8241/) instead of cratoolpro.
		// PS8241 is the affiliate URL slug; Everflow network offer id is 420 (operator-confirmed).
		// Internal offer cc108c5b-14ba-56c8-ad03-64d97a440f14.
		{"jun05_click_drip_slug_samsclub", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('PS8241', '420', 'Sam''s Club Membership', TRUE, 'eos57ytf.com/K4C5ZLC/PS8241; Everflow offer 420 (not 8241 — that is the URL slug)')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun05_click_drip_map_samsclub", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('420', 'click-drip-4touch-72h', 'CPA', TRUE, 'Sam''s Club Membership - partner drip; Everflow offer 420')
			ON CONFLICT (everflow_offer_id) DO NOTHING`},
		{"jun05_click_drip_subjects_420_0", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('420', 0, 'You looked at Sam''s Club membership — quick reminder', 'Member savings on fuel, groceries, and more are one click away.', TRUE, '+1h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun05_click_drip_subjects_420_1", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('420', 1, 'Did you finish signing up for Sam''s Club?', 'Your membership offer is still waiting — no pressure.', TRUE, '+6h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun05_click_drip_subjects_420_2", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('420', 2, 'Your Sam''s Club membership offer is still available', 'Join today and start saving at select locations.', TRUE, '+24h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun05_click_drip_subjects_420_3", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('420', 3, 'Final reminder: your Sam''s Club membership', 'Closing this out — last touch before we move on.', TRUE, '+72h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},

		// Correct the 8241 mis-map (inferred from PS8241 URL slug, not Everflow offer id).
		{"jun05_fix_samsclub_ef_offer_id_slug", `UPDATE mailing_offer_slug_map
			SET everflow_offer_id='420', notes='eos57ytf.com/K4C5ZLC/PS8241; Everflow offer 420 (PS8241 is URL slug only)', updated_at=NOW()
			WHERE cratoolpro_slug='PS8241' AND everflow_offer_id='8241'`},
		{"jun05_fix_samsclub_ef_offer_id_offers", `UPDATE mailing_offers
			SET everflow_offer_id='420', updated_at=NOW()
			WHERE id='cc108c5b-14ba-56c8-ad03-64d97a440f14' AND everflow_offer_id='8241'`},
		{"jun05_fix_samsclub_ef_offer_id_journey_del", `DELETE FROM mailing_offer_journey_map WHERE everflow_offer_id='8241'`},
		{"jun05_fix_samsclub_ef_offer_id_journey_ins", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('420', 'click-drip-4touch-72h', 'CPA', TRUE, 'Sam''s Club Membership - partner drip; Everflow offer 420')
			ON CONFLICT (everflow_offer_id) DO UPDATE SET
				click_journey_id=EXCLUDED.click_journey_id,
				payout_type=EXCLUDED.payout_type,
				enabled=EXCLUDED.enabled,
				notes=EXCLUDED.notes,
				updated_at=NOW()`},
		{"jun05_fix_samsclub_ef_offer_id_subjects_upd", `UPDATE mailing_offer_reminder_subjects
			SET everflow_offer_id='420', updated_at=NOW()
			WHERE everflow_offer_id='8241'`},

		// Consumer-signal redirect (2026-06-06): a click on a "consumer signal"
		// offer (Warby Parker / TruGreen) marks the subscriber as a buyer and
		// funnels them into a DIFFERENT offer's click-drip. Operator directive:
		// Warby Parker (slug K5C8PQQ) and TruGreen (slug BXPFT55) clickers enter
		// the Sam's Club (Everflow offer 420) drip.
		//
		// Why a separate table (not just a mailing_offer_slug_map row): a plain
		// slug→420 map row would tag the trigger as offer 420 but leave
		// sub3_campaign_id pointing at the WARBY/TRUGREEN campaign, so the
		// reminder body (journey_event_enroller reads body_html from sub3) would
		// be the Warby creative under a Sam's Club subject — wrong offer pitched,
		// wrong money link. The redirect therefore needs BOTH the target offer id
		// AND a way to resolve the clicker's brand Sam's Club creative.
		// target_campaign_name_ilike is the name pattern used to find that brand's
		// most recent target-offer campaign (Sam's Club campaigns are NOT
		// offer_id-linked in prod, so name match is the only signal).
		{"jun06_consumer_signal_slugs_table", `CREATE TABLE IF NOT EXISTS mailing_consumer_signal_slugs (
			slug                       VARCHAR(64) PRIMARY KEY,
			target_everflow_offer_id   VARCHAR(64) NOT NULL,
			target_campaign_name_ilike TEXT NOT NULL,
			label                      TEXT DEFAULT '',
			enabled                    BOOLEAN NOT NULL DEFAULT TRUE,
			notes                      TEXT DEFAULT '',
			created_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at                 TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"jun06_consumer_signal_slugs_seed", `INSERT INTO mailing_consumer_signal_slugs
			(slug, target_everflow_offer_id, target_campaign_name_ilike, label, enabled, notes) VALUES
			('K5C8PQQ', '420', '%sam%', 'Warby Parker', TRUE, 'cratoolpro slug K5C8PQQ (may23 redeploy); consumer signal → Sam''s Club offer 420 drip'),
			('BXPFT55', '420', '%sam%', 'TruGreen',     TRUE, 'cratoolpro slug BXPFT55 (trugreen newsletter creatives); consumer signal → Sam''s Club offer 420 drip')
			ON CONFLICT (slug) DO NOTHING`},

		// Click-drip lane updates (2026-06-11, operator brief):
		//   - NDR migrated to the eos57ytf network (K4C5ZLC/2HH43PB) and becomes
		//     CPA $85.00. The legacy cratoolpro GK847MZ row stays enabled so
		//     clicks on in-flight mail still drip.
		//   - Metal Roofing moves to a new cratoolpro slug (J78S2MD); legacy
		//     KW3Q1DJ stays enabled for in-flight mail.
		//   - New drip lanes: SBLI Quick Quote (9178, cratoolpro K86F3PC) and
		//     Empire Today Flooring (417791, xnonu TQ5MX18J/XF1SR2CS — first
		//     xnonu-network drip; journey_clicktracking_enroller learns the
		//     xnonu host + eos57ytf alphanumeric slugs in this same build).
		{"jun11_click_drip_slug_ndr_eos", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('2HH43PB', '7667', 'National Debt Relief', TRUE, 'eos57ytf.com/K4C5ZLC/2HH43PB — NDR migrated off cratoolpro GK847MZ 2026-06-11; CPA $85.00')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun11_click_drip_slug_metalroofing_new", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('J78S2MD', '9539', 'Get Metal Roofing', TRUE, 'new cratoolpro slug 2026-06-11; replaces KW3Q1DJ (legacy row kept enabled for in-flight mail)')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun11_click_drip_ndr_payout_cpa", `UPDATE mailing_offer_journey_map
			SET payout_type='CPA',
			    notes='National Debt Relief — eos57ytf K4C5ZLC/2HH43PB; CPA $85.00 (operator 2026-06-11)',
			    updated_at=NOW()
			WHERE everflow_offer_id='7667' AND payout_type<>'CPA'`},
		{"jun11_click_drip_ndr_offer_payout", `UPDATE mailing_offers
			SET payout=85.00, payout_type='CPA', updated_at=NOW()
			WHERE everflow_offer_id='7667'
			  AND (payout IS DISTINCT FROM 85.00 OR payout_type IS DISTINCT FROM 'CPA')`},
		{"jun11_click_drip_slug_sbli", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('K86F3PC', '9178', 'SBLI Quick Quote', TRUE, 'cratoolpro.com/BJB4Q5BF/K86F3PC; term life lead-gen (provisioned 2026-06-09, drip lane 2026-06-11)')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun11_click_drip_slug_empire", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('XF1SR2CS', '417791', 'Empire Today Flooring', TRUE, 'xnonu.com/TQ5MX18J/XF1SR2CS; 60% off sale ends 6/29 (drip lane 2026-06-11)')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun11_click_drip_map_sbli", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('9178', 'click-drip-4touch-72h', 'CPL', TRUE, 'SBLI Quick Quote — term life lead-gen; drip lane added 2026-06-11')
			ON CONFLICT (everflow_offer_id) DO NOTHING`},
		{"jun11_click_drip_map_empire", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('417791', 'click-drip-4touch-72h', 'CPA', TRUE, 'Empire Today Flooring — xnonu network; CPA $180.00 (operator 2026-06-11); 60% off ends 6/29')
			ON CONFLICT (everflow_offer_id) DO NOTHING`},
		{"jun11_click_drip_subjects_9178_0", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9178', 0, 'Your term life quote is ready to finish', 'Seeing your SBLI rate takes about 60 seconds.', TRUE, '+1h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_9178_1", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9178', 1, 'Did you finish your life insurance quote?', 'Your SBLI quick quote is still waiting — no pressure.', TRUE, '+6h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_9178_2", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9178', 2, 'Your SBLI rate is still available', 'Lock in your term life rate today.', TRUE, '+24h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_9178_3", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('9178', 3, 'Final reminder: your term life quote', 'Closing this out — last touch before we move on.', TRUE, '+72h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_417791_0", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('417791', 0, 'Your 60% off flooring estimate is reserved', 'Carpet, hardwood, laminate, and vinyl — free in-home estimate.', TRUE, '+1h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_417791_1", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('417791', 1, 'Did you schedule your free flooring estimate?', '60% off select styles ends June 29.', TRUE, '+6h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_417791_2", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('417791', 2, 'Last chance: 60% off Empire Today flooring', 'Sale pricing ends June 29 — book your free estimate.', TRUE, '+24h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11_click_drip_subjects_417791_3", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('417791', 3, 'Final reminder: your flooring estimate', 'Closing this out — last touch before we move on.', TRUE, '+72h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},

		// Click-drip lane updates round 2 (2026-06-11, operator brief):
		//   - Empire Today payout confirmed CPA $180.00 (guarded UPDATEs bring
		//     the prod rows in line; the jun11 seed above carries the same
		//     values for fresh DBs).
		//   - New drip lane: Home Repairly Roofing (421060, muqes network
		//     TQ5MX18J/XLRZDZ8K — the enroller learns the muqes host in this
		//     same build). Payout amount TBC.
		{"jun11b_click_drip_empire_payout_cpa", `UPDATE mailing_offer_journey_map
			SET payout_type='CPA',
			    notes='Empire Today Flooring — xnonu network; CPA $180.00 (operator 2026-06-11); 60% off ends 6/29',
			    updated_at=NOW()
			WHERE everflow_offer_id='417791' AND payout_type<>'CPA'`},
		{"jun11b_click_drip_empire_offer_payout", `UPDATE mailing_offers
			SET payout=180.00, payout_type='CPA', updated_at=NOW()
			WHERE everflow_offer_id='417791'
			  AND (payout IS DISTINCT FROM 180.00 OR payout_type IS DISTINCT FROM 'CPA')`},
		{"jun11b_click_drip_slug_homerepairly", `INSERT INTO mailing_offer_slug_map
			(cratoolpro_slug, everflow_offer_id, offer_name, enabled, notes) VALUES
			('XLRZDZ8K', '421060', 'Home Repairly Roofing', TRUE, 'muqes.com/TQ5MX18J/XLRZDZ8K; roofing-quotes lead-gen (drip lane 2026-06-11)')
			ON CONFLICT (cratoolpro_slug) DO NOTHING`},
		{"jun11b_click_drip_map_homerepairly", `INSERT INTO mailing_offer_journey_map
			(everflow_offer_id, click_journey_id, payout_type, enabled, notes)
			VALUES ('421060', 'click-drip-4touch-72h', 'CPL', TRUE, 'Home Repairly Roofing — muqes network (TQ5MX18J/XLRZDZ8K); roofing-quotes lead-gen; payout amount TBC; drip lane added 2026-06-11')
			ON CONFLICT (everflow_offer_id) DO NOTHING`},
		{"jun11b_click_drip_subjects_421060_0", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('421060', 0, 'Your local roofing quotes are ready', 'Compare up to 3 local roofers — free, no obligation.', TRUE, '+1h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11b_click_drip_subjects_421060_1", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('421060', 1, 'Did you finish requesting your roofing quotes?', 'Storm season is here — local pros can quote this week.', TRUE, '+6h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11b_click_drip_subjects_421060_2", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('421060', 2, 'Your 3 free roofing quotes are still waiting', 'Compare local prices before scheduling repairs.', TRUE, '+24h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},
		{"jun11b_click_drip_subjects_421060_3", `INSERT INTO mailing_offer_reminder_subjects (everflow_offer_id, sequence_index, subject, preheader, enabled, notes)
			VALUES ('421060', 3, 'Final reminder: your roofing quotes', 'Closing this out — last touch before we move on.', TRUE, '+72h reminder; operator-editable')
			ON CONFLICT (everflow_offer_id, sequence_index) DO NOTHING`},

		// ────────────────────────────────────────────────────────────────────
		// Dynamic click funnel — lane governor columns (2026-07-10, Unit D).
		// JourneyLaneGovernor (internal/worker/journey_lane_governor.go) writes
		// hourly 30d lane stats + a routing recommendation per offer lane;
		// with CLICKDRIP_DYNAMIC_ROUTING=enforce it also drives routing_state
		// (active | paused_auto | redirect), which the click-tracking scanner
		// and the event enroller honor. mailing_offer_journey_map is ~20 rows,
		// so these ADD COLUMNs are trivially inside the 5s budget.
		// ────────────────────────────────────────────────────────────────────
		{"jul10_lane_governor_routing_state", `ALTER TABLE mailing_offer_journey_map
			ADD COLUMN IF NOT EXISTS routing_state TEXT NOT NULL DEFAULT 'active'`},
		{"jul10_lane_governor_redirect_offer", `ALTER TABLE mailing_offer_journey_map
			ADD COLUMN IF NOT EXISTS redirect_offer_id TEXT NOT NULL DEFAULT ''`},
		{"jul10_lane_governor_recommendation", `ALTER TABLE mailing_offer_journey_map
			ADD COLUMN IF NOT EXISTS routing_recommendation TEXT NOT NULL DEFAULT ''`},
		{"jul10_lane_governor_lane_stats", `ALTER TABLE mailing_offer_journey_map
			ADD COLUMN IF NOT EXISTS lane_stats JSONB`},
		{"jul10_lane_governor_lane_stats_updated_at", `ALTER TABLE mailing_offer_journey_map
			ADD COLUMN IF NOT EXISTS lane_stats_updated_at TIMESTAMPTZ`},

		// ────────────────────────────────────────────────────────────────────
		// CONVERTER JOURNEY event bridge + abandon state (2026-07-27).
		// mailing_journey_events is the inlet POST /api/mailing/journey/events
		// writes (fed by the WCL leadgen funnel: lead_accepted on a West
		// Capital accept, session_progress on step transitions). Idempotency =
		// the unique (event_type, transid, step) index — step '' for
		// lead_accepted (once per transid), the funnel step for progress.
		// mailing_journey_abandon_state is the JourneyAbandonDetector's
		// once-per-session durable record (never touched for sessions whose
		// transid converted). Both tiny; well inside the 5s budget.
		// ────────────────────────────────────────────────────────────────────
		{"jul27_journey_events_bridge", `CREATE TABLE IF NOT EXISTS mailing_journey_events (
			id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			event_type  VARCHAR(32) NOT NULL,
			transid     VARCHAR(128) NOT NULL,
			session_id  VARCHAR(128) NOT NULL DEFAULT '',
			sub1        VARCHAR(64) NOT NULL DEFAULT '',
			email       VARCHAR(255) NOT NULL DEFAULT '',
			step        VARCHAR(64) NOT NULL DEFAULT '',
			form_data   JSONB NOT NULL DEFAULT '{}'::jsonb,
			event_ts    TIMESTAMPTZ,
			received_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"jul27_journey_events_idem_uidx", `CREATE UNIQUE INDEX IF NOT EXISTS uidx_mje_type_transid_step
			ON mailing_journey_events(event_type, transid, step)`},
		{"jul27_journey_events_session_idx", `CREATE INDEX IF NOT EXISTS idx_mje_session
			ON mailing_journey_events(session_id) WHERE session_id <> ''`},
		// affid columns themselves live in criticalSendPathDDL — the bridge
		// INSERT and the abandon detector's sweep reference them
		// UNCONDITIONALLY, so they must land before the binary. Only the
		// (optional, read-side) index belongs here.
		{"aug04_journey_events_affid_idx", `CREATE INDEX IF NOT EXISTS idx_mje_affid
			ON mailing_journey_events(affid) WHERE affid <> ''`},
		{"jul31_partner_datasets_vertical_consumer", `DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'partner_datasets_vertical_check'
				  AND pg_get_constraintdef(oid) LIKE '%consumer%'
			) THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel',
						'direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal',
						'flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple',
						'consumer']));
			END IF;
		END $$`},
		{"jul30_partner_drip_vertical_roster", `CREATE TABLE IF NOT EXISTS partner_drip_vertical_roster (
			vertical    TEXT NOT NULL,
			brand       TEXT NOT NULL,
			sort_order  INTEGER NOT NULL DEFAULT 0,
			active      BOOLEAN NOT NULL DEFAULT TRUE,
			updated_by  TEXT NOT NULL DEFAULT '',
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (vertical, brand)
		)`},
		{"jul30_partner_drip_isp_caps", `CREATE TABLE IF NOT EXISTS partner_drip_isp_caps (
			isp           TEXT PRIMARY KEY,
			per_wave_cap  INTEGER NOT NULL CHECK (per_wave_cap >= 0),
			active        BOOLEAN NOT NULL DEFAULT TRUE,
			updated_by    TEXT NOT NULL DEFAULT '',
			updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Seed with the EXACT compiled PerISPCapPerWave values so the first boot
		// after this change is behaviour-identical; the table is an overlay, not a
		// replacement. Operator raises a cap by UPDATEing a row — no deploy.
		{"jul30_partner_drip_isp_caps_seed", `INSERT INTO partner_drip_isp_caps (isp, per_wave_cap, updated_by)
			VALUES ('gmail',0,'seed'),('yahoo',32,'seed'),('aol',60,'seed'),('microsoft',100000,'seed'),
			       ('apple',100000,'seed'),('comcast',30,'seed'),('charter',30,'seed'),('att',100,'seed'),
			       ('sbcglobal',40,'seed'),('cox',20,'seed'),('verizon',40,'seed'),('other',40,'seed')
			ON CONFLICT (isp) DO NOTHING`},
		{"jul27_journey_abandon_state", `CREATE TABLE IF NOT EXISTS mailing_journey_abandon_state (
			session_id     VARCHAR(128) PRIMARY KEY,
			transid        VARCHAR(128) NOT NULL,
			email          VARCHAR(255) NOT NULL DEFAULT '',
			sub1           VARCHAR(64) NOT NULL DEFAULT '',
			loan_purpose   VARCHAR(64) NOT NULL DEFAULT '',
			first_event_at TIMESTAMPTZ NOT NULL,
			detected_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			status         VARCHAR(32) NOT NULL DEFAULT 'pending'
		)`},

		// Partner-drip multi-touch state columns (2026-06-11). The orchestrator's
		// follow-up path and the idx_pcq_followup_isp concurrent index already
		// reference these in production, but the ADD COLUMN DDL was never
		// captured in startup migrations (schema drift — applied manually).
		// Recorded here so fresh DBs and the drip-performance endpoint have
		// them; IF NOT EXISTS makes this a no-op in prod.
		{"jun11c_pcq_touch_count", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS touch_count INTEGER NOT NULL DEFAULT 0`},
		{"jun11c_pcq_last_touch_brand", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS last_touch_brand TEXT`},
		{"jun11c_pcq_last_touch_campaign_id", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS last_touch_campaign_id UUID`},
		{"jun11c_pcq_next_touch_at", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS next_touch_at TIMESTAMPTZ`},
		{"jun11c_pcq_engaged_at", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS engaged_at TIMESTAMPTZ`},
		{"jun11c_pcq_terminal_reason", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS terminal_reason TEXT`},
		{"jun11c_pcq_subscriber_id", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS subscriber_id UUID`},

		// Domain Agent (2026-06-09): per-domain × ISP daily scorecard rolled up
		// by domainagent.ScorecardWorker, plus the plan lifecycle table backing
		// /api/mailing/domain-agent/plans (draft → compiled → approved →
		// deployed/failed). See internal/domainagent/.
		{"create_domain_agent_scorecard", `CREATE TABLE IF NOT EXISTS mailing_domain_agent_scorecard (
			organization_id UUID NOT NULL, day DATE NOT NULL,
			sending_domain VARCHAR(255) NOT NULL, isp VARCHAR(50) NOT NULL,
			sends INTEGER NOT NULL DEFAULT 0, delivered INTEGER NOT NULL DEFAULT 0,
			human_opens INTEGER NOT NULL DEFAULT 0, machine_opens INTEGER NOT NULL DEFAULT 0,
			human_clicks INTEGER NOT NULL DEFAULT 0, machine_clicks INTEGER NOT NULL DEFAULT 0,
			hard_bounces INTEGER NOT NULL DEFAULT 0, soft_bounces INTEGER NOT NULL DEFAULT 0,
			other_bounces INTEGER NOT NULL DEFAULT 0, complaints INTEGER NOT NULL DEFAULT 0,
			unsubscribes INTEGER NOT NULL DEFAULT 0, updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (organization_id, day, sending_domain, isp))`},
		{"create_domain_agent_plans", `CREATE TABLE IF NOT EXISTS mailing_domain_agent_plans (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(), organization_id UUID NOT NULL,
			sending_domain VARCHAR(255) NOT NULL, plan_date DATE NOT NULL,
			status VARCHAR(20) NOT NULL DEFAULT 'draft',
			briefing JSONB NOT NULL DEFAULT '{}'::jsonb, slots JSONB NOT NULL DEFAULT '[]'::jsonb,
			payloads JSONB NOT NULL DEFAULT '[]'::jsonb, deploy_results JSONB NOT NULL DEFAULT '[]'::jsonb,
			approved_by VARCHAR(255), approved_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, sending_domain, plan_date))`},
		{"create_domain_agent_plans_status_idx", `CREATE INDEX IF NOT EXISTS idx_domain_agent_plans_org_status ON mailing_domain_agent_plans(organization_id, status)`},

		// Content snapshots (2026-06-09): hash-addressed base creatives for
		// the set-based wave enqueue. One row per distinct (html, plain,
		// content_locked) creative; queue rows reference it via
		// content_snapshot_id instead of carrying a per-recipient body copy.
		// See docs/CAMPAIGN_QUEUE_STORAGE_REDESIGN.md §5 and
		// worker/content_snapshot.go.
		{"create_content_snapshots", `CREATE TABLE IF NOT EXISTS mailing_content_snapshots (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			content_hash TEXT NOT NULL UNIQUE,
			campaign_id UUID,
			wave_id UUID,
			html_content TEXT NOT NULL,
			plain_content TEXT NOT NULL DEFAULT '',
			content_locked BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"add_queue_content_snapshot_id", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS content_snapshot_id UUID`},

		// Inbox Score (2026-10-21): per-ISP spam-filter profiles trained on this
		// estate's own outcomes, their scores per campaign, and real seed-mailbox
		// placements. Written by the off-box scanner/trainer/seed reader through
		// /api/admin/inbox-score/*, read by the Inbox Score portal tab
		// (internal/api/inbox_score.go). Small tables; idempotent.
		{"create_inbox_score_profiles", `CREATE TABLE IF NOT EXISTS mailing_inbox_score_profiles (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			isp TEXT NOT NULL,
			version INT NOT NULL,
			status TEXT NOT NULL DEFAULT 'candidate',
			trained_at TIMESTAMPTZ,
			n_ham INT NOT NULL DEFAULT 0,
			n_spam INT NOT NULL DEFAULT 0,
			auc NUMERIC(5,4),
			calibration JSONB NOT NULL DEFAULT '{}'::jsonb,
			notes TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, isp, version)
		)`},
		{"inbox_score_profiles_finding", `ALTER TABLE mailing_inbox_score_profiles ADD COLUMN IF NOT EXISTS finding TEXT NOT NULL DEFAULT ''`},
		{"create_inbox_scores", `CREATE TABLE IF NOT EXISTS mailing_inbox_scores (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			campaign_id UUID NOT NULL,
			content_hash TEXT NOT NULL DEFAULT '',
			isp TEXT NOT NULL,
			profile_version INT NOT NULL DEFAULT 0,
			sa_score NUMERIC(8,3),
			p_inbox NUMERIC(5,4),
			rules JSONB NOT NULL DEFAULT '[]'::jsonb,
			reasons JSONB NOT NULL DEFAULT '[]'::jsonb,
			source TEXT NOT NULL DEFAULT 'render',
			scored_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, campaign_id, isp, source)
		)`},
		{"create_inbox_scores_campaign_idx", `CREATE INDEX IF NOT EXISTS idx_inbox_scores_org_campaign ON mailing_inbox_scores(organization_id, campaign_id)`},
		{"create_seed_placements", `CREATE TABLE IF NOT EXISTS mailing_seed_placements (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			campaign_id UUID,
			seed_email TEXT NOT NULL,
			isp TEXT NOT NULL,
			folder TEXT NOT NULL,
			message_id TEXT NOT NULL DEFAULT '',
			x_message_id TEXT NOT NULL DEFAULT '',
			auth_results JSONB NOT NULL DEFAULT '{}'::jsonb,
			headers JSONB NOT NULL DEFAULT '{}'::jsonb,
			observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, seed_email, message_id)
		)`},
		{"create_seed_placements_campaign_idx", `CREATE INDEX IF NOT EXISTS idx_seed_placements_org_campaign ON mailing_seed_placements(organization_id, campaign_id)`},
		// 2026-10-22: the mailcow defender's verdict rides with each seed observation.
		{"seed_placements_defender_score", `ALTER TABLE mailing_seed_placements ADD COLUMN IF NOT EXISTS defender_score NUMERIC(8,3)`},
		{"seed_placements_defender_action", `ALTER TABLE mailing_seed_placements ADD COLUMN IF NOT EXISTS defender_action TEXT NOT NULL DEFAULT ''`},
		{"seed_placements_defender_symbols", `ALTER TABLE mailing_seed_placements ADD COLUMN IF NOT EXISTS defender_symbols JSONB NOT NULL DEFAULT '[]'::jsonb`},
		// Inbox Score seeds: one mailcow mailbox per provider, appended to every lane a campaign mails (inbox_score_seeds.go).
		{"create_inbox_score_seeds", `CREATE TABLE IF NOT EXISTS mailing_inbox_score_seeds (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			email TEXT NOT NULL,
			isp TEXT NOT NULL,
			subscriber_id UUID NOT NULL,
			active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, email)
		)`},
		// Inbox Score catalog (operator 2026-10-22): one row per Creative Studio proof x subject/preheader
		// variant x provider lane, written by the content gate from the bytes the defender received.
		// Content only — the sending domain a run used is recorded, never keyed (inbox_score_catalog.go).
		{"create_inbox_score_catalog", `CREATE TABLE IF NOT EXISTS mailing_inbox_score_catalog (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			proof_id UUID NOT NULL,
			variant_index INT NOT NULL DEFAULT 0,
			subject TEXT NOT NULL DEFAULT '',
			preheader TEXT NOT NULL DEFAULT '',
			isp TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'gate',
			sa_score NUMERIC(8,3),
			sa_rules JSONB NOT NULL DEFAULT '[]'::jsonb,
			defender_score NUMERIC(8,3),
			defender_symbols JSONB NOT NULL DEFAULT '[]'::jsonb,
			folder TEXT NOT NULL DEFAULT '',
			auth JSONB NOT NULL DEFAULT '{}'::jsonb,
			reasons JSONB NOT NULL DEFAULT '[]'::jsonb,
			verdict TEXT NOT NULL DEFAULT '',
			sending_domain_used TEXT NOT NULL DEFAULT '',
			scored_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (organization_id, proof_id, variant_index, isp, source)
		)`},
		// Inbox Score catalog, QA pass 2026-10-25: the link pass result + its health, and
		// the previous score kept on re-score (direction of a copy change).
		{"inbox_score_catalog_links_prev", `ALTER TABLE mailing_inbox_score_catalog
			ADD COLUMN IF NOT EXISTS links JSONB NOT NULL DEFAULT '{}'::jsonb,
			ADD COLUMN IF NOT EXISTS link_check TEXT NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS prev_defender_score NUMERIC(8,3),
			ADD COLUMN IF NOT EXISTS prev_sa_score NUMERIC(8,3),
			ADD COLUMN IF NOT EXISTS prev_scored_at TIMESTAMPTZ`},
		// Rows for proofs that do not exist never reach a card (the writer now refuses them;
		// one test row landed 2026-10-25 before it did). Sweep orphans each boot — tiny table.
		{"inbox_score_catalog_orphan_sweep", `DELETE FROM mailing_inbox_score_catalog c
			WHERE NOT EXISTS (SELECT 1 FROM mailing_offer_proofs p WHERE p.id = c.proof_id)`},

		// PMTACollector (internal/pmta/collector.go persistMetrics) has been
		// INSERTing status/ip/domain snapshots into this table since the
		// SparkPost-era schema was retired — every write failed with
		// "relation does not exist" (log spam confirmed back ≥24h on
		// 2026-06-10, AAR action item 5). Creating it both silences the
		// errors and starts retaining PMTA metric history. Retention:
		// data_cleanup.go cleanupESPMetricSnapshots (30 days).
		{"create_esp_metric_snapshots", `CREATE TABLE IF NOT EXISTS esp_metric_snapshots (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID,
			esp VARCHAR(50) NOT NULL,
			snapshot_type VARCHAR(50) NOT NULL,
			collected_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			period_start TIMESTAMPTZ,
			period_end TIMESTAMPTZ,
			metrics JSONB NOT NULL DEFAULT '{}'::jsonb,
			source_hash TEXT NOT NULL DEFAULT ''
		)`},
		{"idx_esp_metric_snapshots_collected", `CREATE INDEX IF NOT EXISTS idx_esp_metric_snapshots_collected ON esp_metric_snapshots (collected_at)`},

		// Segment build ledger (2026-06-09): app-owned, one-row-per-segment
		// summary table behind the v2 segments list. Replaces the per-page-load
		// COUNT(*) GROUP BY over mailing_segment_members (huge) with a tiny
		// indexed read. Every member-writing path (materializer, recalculate,
		// lake builders) upserts its row via internal/api/segment_ledger.go.
		// This is a COMPANION table by design: mailing_segments is owned by
		// apex_admin and the app user cannot ALTER it (CLAUDE.md §4), so the
		// summary columns live here under app ownership instead.
		// One-time backfill from mailing_segment_members runs AFTER this slice
		// behind a Go-side emptiness probe — see segment_build_ledger_backfill
		// below; do NOT add the backfill INSERT..SELECT to this slice.
		{"create_segment_build_ledger", `CREATE TABLE IF NOT EXISTS mailing_segment_build_ledger (
			segment_id UUID PRIMARY KEY,
			subscriber_count BIGINT NOT NULL DEFAULT 0,
			last_built_at TIMESTAMPTZ,
			build_source TEXT,
			last_build_status TEXT NOT NULL DEFAULT 'unknown',
			last_build_ms INTEGER,
			last_delta_pct REAL,
			last_error TEXT,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},

		// =====================================================================
		// Migration 049: Kafka event-backbone SHADOW tables (ships DARK).
		// ADDITIVE ONLY — new tables, no ALTER of any existing table. Nothing
		// writes to these until the Wave-2 shadow consumers are wired behind
		// their flags (which require KAFKA_BROKERS set AND a flag ON). Schema
		// lands before/with the binary, so the consumers can never reference a
		// missing table. The exact snippet is carried in the header of
		// migrations/049_kafka_shadow_tables.sql. Each statement is its own
		// idempotent CREATE ... IF NOT EXISTS entry so it fits the per-statement
		// 5s budget of this runner.
		// =====================================================================
		{"create_ingest_events_shadow", `CREATE TABLE IF NOT EXISTS ingest_events_shadow (
			id                 UUID        NOT NULL,
			campaign_id        UUID,
			subscriber_id      UUID,
			recipient          TEXT,
			event_type         VARCHAR(20) NOT NULL,
			isp                VARCHAR(50),
			event_at           TIMESTAMPTZ NOT NULL,
			kafka_event_uid    TEXT,
			kafka_offset       BIGINT,
			kafka_partition    INT,
			shadow_ingested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT uq_ingest_events_shadow_id_event_at UNIQUE (id, event_at)
		)`},
		{"idx_ies_kafka_uid", `CREATE INDEX IF NOT EXISTS idx_ies_kafka_uid ON ingest_events_shadow (kafka_event_uid)`},
		{"idx_ies_event_at", `CREATE INDEX IF NOT EXISTS idx_ies_event_at ON ingest_events_shadow (event_at)`},
		{"idx_ies_campaign", `CREATE INDEX IF NOT EXISTS idx_ies_campaign ON ingest_events_shadow (campaign_id, event_at DESC)`},
		{"create_suppression_shadow", `CREATE TABLE IF NOT EXISTS suppression_shadow (
			email           TEXT NOT NULL,
			reason          TEXT,
			brand_root      TEXT NOT NULL DEFAULT '',
			source          TEXT,
			kafka_event_uid TEXT,
			applied_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT uq_suppression_shadow_email_brand UNIQUE (email, brand_root)
		)`},
		{"idx_supp_shadow_email", `CREATE INDEX IF NOT EXISTS idx_supp_shadow_email ON suppression_shadow (email)`},
		{"idx_supp_shadow_applied_at", `CREATE INDEX IF NOT EXISTS idx_supp_shadow_applied_at ON suppression_shadow (applied_at DESC)`},
		{"idx_supp_shadow_kafka_uid", `CREATE INDEX IF NOT EXISTS idx_supp_shadow_kafka_uid ON suppression_shadow (kafka_event_uid)`},
		// ---------------------------------------------------------------------
		// Compliance fix (2026-06-25): remove the "James Ventures Corp" HEADER block.
		//
		// A prior top-injecting disclaimer (injectUnsubDisclaimer, removed in this
		// change) baked a do-not-reply + corporate-identity block into the HEADER
		// of stored creatives at store time. It reached production via the offer
		// path (ratesbazar / Optima Tax, 2026-06-25). Strip that block from every
		// creative that can still send (mailing_campaigns, excluding terminal
		// statuses) and from all offer-creative sources. The fixed code now appends
		// a "{{ brand.domain }} · <postal>" footer at the BOTTOM — dynamic per
		// sending brand (send_worker resolves brand.domain = item.BrandRoot), never
		// the corporate identity.
		//
		// Guarded by a one-time sentinel in organizations.settings so it runs
		// exactly once (the position-agnostic strip would otherwise also match the
		// new bottom footer on later boots). Campaigns keep their own footer
		// (verified: 0 lose unsubscribe after strip). The 3 bare offer-creative
		// sources (no own footer) get the corrected brand footer re-appended so
		// they stay CAN-SPAM compliant. Atomic: a timeout rolls back and retries
		// next boot.
		// The block has TWO stored variants: (A) two paragraphs — do-not-reply +
		// address (the buildUnsubDisclaimerHTML form, may carry "James Ventures
		// Corp"); (B) one paragraph — do-not-reply only (the older may19 setup-script
		// form, no address). The strip is two NESTED regexp_replace passes using
		// NEGATED character classes ([^<]/[^>]) — NOT '.*?' — because PostgreSQL ARE
		// sets the WHOLE expression's greediness from its FIRST quantifier, so a
		// mixed '.*?</p>' silently over-matches into creative content. Pass 1 removes
		// the style-unique address paragraph (padding:4px 20px 8px + font-size:10px —
		// emitted only by our footer, never creative content). Pass 2 removes the
		// marker + do-not-reply paragraph. Validated on all 343 sendable campaigns +
		// 36 offer creatives: 0 retain the marker/JVC, 0 lose their own unsubscribe,
		// removal bounded 332–525 chars (exactly the block, no content touched).
		{"strip_jvc_header_disclaimer_jun25", `
			DO $$
			BEGIN
			IF NOT EXISTS (SELECT 1 FROM organizations WHERE settings ? 'jvc_header_stripped_jun25') THEN
				-- status IN (...) FIRST so idx_campaigns_status narrows the 103k-row /
				-- 2GB table to ~2.5k sendable rows before the html regex runs; a
				-- NOT IN / unscoped scan times out the 5s startup-migration budget.
				UPDATE mailing_campaigns
				SET html_content = regexp_replace(
					regexp_replace(html_content, '<p[^>]*padding:4px 20px 8px[^>]*font-size:10px[^>]*>[^<]*</p>', ''),
					'<!-- unsub-disclaimer --><p[^>]*>[^<]*box is not monitored[^<]*<a[^>]*>[^<]*</a>[^<]*</p>', '')
				WHERE status IN ('scheduled','draft','sending','finalizing_audience','preparing','paused','failed')
				  AND html_content ~ 'unsub-disclaimer';

				UPDATE mailing_offer_creatives
				SET html_content = CASE
					WHEN regexp_replace(regexp_replace(html_content, '<p[^>]*padding:4px 20px 8px[^>]*font-size:10px[^>]*>[^<]*</p>', ''), '<!-- unsub-disclaimer --><p[^>]*>[^<]*box is not monitored[^<]*<a[^>]*>[^<]*</a>[^<]*</p>', '')
						 ~* 'unsubscribe|opt-?out|/unsub'
					THEN regexp_replace(regexp_replace(html_content, '<p[^>]*padding:4px 20px 8px[^>]*font-size:10px[^>]*>[^<]*</p>', ''), '<!-- unsub-disclaimer --><p[^>]*>[^<]*box is not monitored[^<]*<a[^>]*>[^<]*</a>[^<]*</p>', '')
					ELSE regexp_replace(regexp_replace(html_content, '<p[^>]*padding:4px 20px 8px[^>]*font-size:10px[^>]*>[^<]*</p>', ''), '<!-- unsub-disclaimer --><p[^>]*>[^<]*box is not monitored[^<]*<a[^>]*>[^<]*</a>[^<]*</p>', '')
						|| '<!-- unsub-disclaimer --><p style="margin:0;padding:8px 20px;font-family:Arial,Helvetica,sans-serif;font-size:11px;color:#999999;text-align:center;">Please do not reply, this email box is not monitored. To stop email subscriptions at any time please <a href="{{ system.unsubscribe_url }}" style="color:#999999;">unsubscribe</a>.</p><p style="margin:0;padding:4px 20px 8px;font-family:Arial,Helvetica,sans-serif;font-size:10px;color:#bbbbbb;text-align:center;">{{ brand.domain }} · 30 N Gould St, Ste R, Sheridan, WY 82801</p>'
				END
				WHERE html_content ~ 'unsub-disclaimer';

				UPDATE organizations
				SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{jvc_header_stripped_jun25}', 'true'::jsonb, true);
			END IF;
			END $$;`},

		// May 27 2026: Smart Link Gateway (Phase 1) — brand-domain bot/human
		// routing layer. /<slug> on a brand site classifies the requester
		// server-side and either SSRs the review article (bot) or redirects
		// to the existing tracked-click endpoint (human) so attribution and
		// SDS state writes keep firing through the unchanged downstream path.
		// mailing_smart_links: explicit per-slug mapping, operator-managed via
		// admin UI, allows A/B offer variants without touching review CMS.
		// mailing_smart_link_hits: append-only telemetry for the passthrough
		// metric that gates the Phase 2 JS-interstitial ship decision.
		{"create_mailing_smart_links", `CREATE TABLE IF NOT EXISTS mailing_smart_links (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			brand_root TEXT NOT NULL,
			slug TEXT NOT NULL,
			review_slug TEXT NOT NULL,
			offer_url_template TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			notes TEXT DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE(brand_root, slug)
		)`},
		{"idx_smart_links_brand_slug_active", `CREATE INDEX IF NOT EXISTS idx_mailing_smart_links_brand_slug_active
			ON mailing_smart_links(brand_root, slug)
			WHERE status = 'active'`},
		{"create_mailing_smart_link_hits", `CREATE TABLE IF NOT EXISTS mailing_smart_link_hits (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			brand_root TEXT NOT NULL,
			slug TEXT NOT NULL,
			branch TEXT NOT NULL,
			ua TEXT DEFAULT '',
			ip TEXT DEFAULT '',
			subscriber_id UUID,
			campaign_id UUID,
			requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// 2026-05-27 evening: pilot-test additions for the bot-only verification
		// campaign. rule_fired/matched_scanner/matched_cidr let us answer
		// "which classifier rule caught this scanner" at SQL time. request_id
		// lets us correlate the Go-side log line with the TS-side log line
		// for any one request. Added as separate ALTER COLUMNs so the
		// migration is safe on a table that may already exist from an
		// earlier boot.
		{"add_smart_link_hits_rule", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS rule_fired TEXT DEFAULT ''`},
		{"add_smart_link_hits_matched_scanner", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS matched_scanner TEXT DEFAULT ''`},
		{"add_smart_link_hits_matched_cidr", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS matched_cidr TEXT DEFAULT ''`},
		{"add_smart_link_hits_request_id", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS request_id TEXT DEFAULT ''`},
		{"add_smart_link_hits_host", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS host TEXT DEFAULT ''`},
		{"add_smart_link_hits_referer", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS referer TEXT DEFAULT ''`},
		{"idx_smart_link_hits_slug_time", `CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_slug_time
			ON mailing_smart_link_hits(brand_root, slug, requested_at DESC)`},
		{"idx_smart_link_hits_subscriber", `CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_subscriber
			ON mailing_smart_link_hits(subscriber_id, requested_at DESC)
			WHERE subscriber_id IS NOT NULL`},
		{"idx_smart_link_hits_rule_branch", `CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_rule_branch
			ON mailing_smart_link_hits(branch, rule_fired, requested_at DESC)`},

		// Jul 22 2026: risk_profile on smart links — drives the brand site's
		// 302-vs-bridge decision on the human branch. 'low' = straight 302 to
		// the offer; 'high' = interstitial bridge page. Hits carry a
		// point-in-time stamp of the experience actually served (empty for
		// legacy rows / posters that predate the field).
		{"add_smart_links_risk_profile", `ALTER TABLE mailing_smart_links ADD COLUMN IF NOT EXISTS risk_profile TEXT NOT NULL DEFAULT 'low'`},
		{"drop_smart_links_risk_chk", `ALTER TABLE mailing_smart_links DROP CONSTRAINT IF EXISTS mailing_smart_links_risk_profile_check`},
		{"readd_smart_links_risk_chk", `ALTER TABLE mailing_smart_links ADD CONSTRAINT mailing_smart_links_risk_profile_check CHECK (risk_profile IN ('low','high'))`},
		{"add_smart_link_hits_risk", `ALTER TABLE mailing_smart_link_hits ADD COLUMN IF NOT EXISTS risk_profile TEXT DEFAULT ''`},
		// Time-leading index for the diagnostics endpoint's all-brands
		// time-window queries (the slug_time index can't serve a WHERE that
		// has no brand_root/slug prefix).
		{"idx_smart_link_hits_time", `CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_time ON mailing_smart_link_hits (requested_at DESC)`},

		// Jul 22 2026: convert mailing_smart_link_hits to a monthly-range
		// partitioned table (same shape as mailing_tracking_events) while the
		// table is still tiny (~292 rows in prod). The whole DO block is one
		// transaction: either the table ends up fully converted (relkind='p',
		// which short-circuits every later boot) or nothing changed. Index /
		// constraint name collisions are avoided by creating the canonical
		// names only AFTER the old table is dropped inside the same tx.
		{"partition_smart_link_hits", `DO $$
		BEGIN
			IF to_regclass('public.mailing_smart_link_hits') IS NOT NULL
			   AND (SELECT relkind FROM pg_class WHERE oid = 'public.mailing_smart_link_hits'::regclass) <> 'p' THEN

				ALTER TABLE mailing_smart_link_hits RENAME TO mailing_smart_link_hits_old;

				CREATE TABLE mailing_smart_link_hits (
					id UUID NOT NULL DEFAULT gen_random_uuid(),
					brand_root TEXT NOT NULL,
					slug TEXT NOT NULL,
					branch TEXT NOT NULL,
					ua TEXT DEFAULT '',
					ip TEXT DEFAULT '',
					subscriber_id UUID,
					campaign_id UUID,
					rule_fired TEXT DEFAULT '',
					matched_scanner TEXT DEFAULT '',
					matched_cidr TEXT DEFAULT '',
					request_id TEXT DEFAULT '',
					host TEXT DEFAULT '',
					referer TEXT DEFAULT '',
					risk_profile TEXT DEFAULT '',
					requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
				) PARTITION BY RANGE (requested_at);

				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_2026_05 PARTITION OF mailing_smart_link_hits FOR VALUES FROM ('2026-05-01') TO ('2026-06-01');
				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_2026_06 PARTITION OF mailing_smart_link_hits FOR VALUES FROM ('2026-06-01') TO ('2026-07-01');
				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_2026_07 PARTITION OF mailing_smart_link_hits FOR VALUES FROM ('2026-07-01') TO ('2026-08-01');
				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_2026_08 PARTITION OF mailing_smart_link_hits FOR VALUES FROM ('2026-08-01') TO ('2026-09-01');
				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_2026_09 PARTITION OF mailing_smart_link_hits FOR VALUES FROM ('2026-09-01') TO ('2026-10-01');
				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_2026_10 PARTITION OF mailing_smart_link_hits FOR VALUES FROM ('2026-10-01') TO ('2026-11-01');
				CREATE TABLE IF NOT EXISTS mailing_smart_link_hits_default PARTITION OF mailing_smart_link_hits DEFAULT;

				INSERT INTO mailing_smart_link_hits (
					id, brand_root, slug, branch, ua, ip,
					subscriber_id, campaign_id,
					rule_fired, matched_scanner, matched_cidr,
					request_id, host, referer, risk_profile,
					requested_at
				)
				SELECT id, brand_root, slug, branch, ua, ip,
					subscriber_id, campaign_id,
					rule_fired, matched_scanner, matched_cidr,
					request_id, host, referer, risk_profile,
					requested_at
				FROM mailing_smart_link_hits_old;

				-- Dropping the old table first frees the canonical index and
				-- constraint names (mailing_smart_link_hits_pkey and the four
				-- idx_mailing_smart_link_hits_* created earlier this boot) so
				-- the partitioned parent can claim them.
				DROP TABLE mailing_smart_link_hits_old;

				ALTER TABLE mailing_smart_link_hits
					ADD CONSTRAINT mailing_smart_link_hits_pkey PRIMARY KEY (id, requested_at);
				CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_slug_time
					ON mailing_smart_link_hits(brand_root, slug, requested_at DESC);
				CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_subscriber
					ON mailing_smart_link_hits(subscriber_id, requested_at DESC)
					WHERE subscriber_id IS NOT NULL;
				CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_rule_branch
					ON mailing_smart_link_hits(branch, rule_fired, requested_at DESC);
				CREATE INDEX IF NOT EXISTS idx_mailing_smart_link_hits_time
					ON mailing_smart_link_hits(requested_at DESC);
			END IF;
		END $$`},

		// Jul 22 2026 (Wave 1 — offer links move to the tracking layer): give
		// mailing_smart_links a stable, short, URL-safe `hash` that is the
		// dictionary key in the new offer-link contract
		// https://t.em.<brand>/o/<subscriber_id>/<hash>/<campaign_id>. The
		// tracking service resolves <hash> -> smart-link row; the Creative
		// Studio proof retarget (this binary) mints one on create and reads it
		// on the proof path. The backfill derives a deterministic 10-char token
		// from id so a re-run is a no-op (only WHERE hash IS NULL), and the
		// unique partial index enforces one row per hash while tolerating the
		// (transient) NULL state between the ALTER and the backfill. ~21 rows —
		// well inside the 5s budget.
		{"add_smart_links_hash", `ALTER TABLE mailing_smart_links ADD COLUMN IF NOT EXISTS hash TEXT`},
		{"backfill_smart_links_hash", `UPDATE mailing_smart_links
			SET hash = lower(left(replace(md5(id::text),'-',''),10))
			WHERE hash IS NULL`},
		{"idx_smart_links_hash", `CREATE UNIQUE INDEX IF NOT EXISTS idx_mailing_smart_links_hash
			ON mailing_smart_links(hash) WHERE hash IS NOT NULL`},

		// S0-HOT RESERVOIR (operator 2026-07-23: "S0 = the hot reservoir, nothing more,
		// not a sidecar effort"; yahoo-family). Provenance tag distinguishing api-feed vs
		// operator flat-file partner data — the authoritative signal that status='ready' is
		// NOT (976k EO-null Sam's Club rows sit 'ready'). partner_datasets is 16 rows so
		// every statement here is trivially inside the 5s budget. See _db.PG_S0_HOT and
		// tasks/s0-hot-reservoir/001_source_channel.sql.
		{"add_partner_datasets_source_channel", `ALTER TABLE partner_datasets ADD COLUMN IF NOT EXISTS source_channel TEXT`},
		{"chk_partner_datasets_source_channel", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='partner_datasets_source_channel_chk') THEN
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_source_channel_chk
					CHECK (source_channel IS NULL OR source_channel IN ('api_feed','flat_file','internal'));
			END IF;
		END $$`},
		// Backfill the existing 13 populated datasets by batch-cardinality classification
		// (per-record streaming batches/rows >= 0.9 => api_feed, else flat_file). Sam's Club
		// (c4400fab) is 'internal' — house data hard-excluded from S0-hot by CHANNEL, so a
		// future EO validation pass can never pull it into the reservoir. Keyed by id (the
		// two 'attribits-spicy-clickers' slugs collide across partners). Idempotent via
		// source_channel IS NULL. New datasets are tagged at ingest (HandleCreateDataset).
		{"backfill_partner_datasets_source_channel", `UPDATE partner_datasets d
			SET source_channel = v.ch
			FROM (VALUES
				('c4400fab-64dd-41ed-aed3-aa3f7d35c3da'::uuid,'internal'),
				('9502c7c4-68e7-4dcf-91f5-103a1480fe68'::uuid,'api_feed'),
				('e36d529c-14f5-4875-b1a7-abfb7108d9f5'::uuid,'api_feed'),
				('20c2983b-49cb-4d27-a280-c67213dd22a1'::uuid,'api_feed'),
				('6cb7292a-0702-4497-b63f-e1fb5006227d'::uuid,'flat_file'),
				('8a5c3cb3-1ff0-4750-b2dd-cb55673a6ede'::uuid,'api_feed'),
				('7045189d-7ece-4f0d-92c8-3caab990cf52'::uuid,'api_feed'),
				('d4ba293d-ebc4-4564-8f9a-5b3d8fdf6985'::uuid,'api_feed'),
				('64facbd5-ddac-429a-ad36-740816a5d80f'::uuid,'flat_file'),
				('4fdf1a6d-e375-4bc5-a739-ae1a425298d2'::uuid,'flat_file'),
				('2d40437b-3715-42af-8b8e-425563e47ce7'::uuid,'flat_file'),
				('76214a9d-0228-46aa-be35-f638d1a51249'::uuid,'flat_file'),
				('520140c2-7920-4198-9e76-72e314ce2601'::uuid,'flat_file')
			) AS v(id, ch)
			WHERE d.id = v.id AND d.source_channel IS NULL`},
		// The canonical drawable reservoir — the ONLY sanctioned read of S0. Mirrors
		// _db.PG_S0_HOT. ISP-family filter applied by consumers (draw/gate) via _isp_case;
		// this view is the clean channel+EO+ready superset. EO-null Sam's Club excluded here.
		// REQ-094 (2026-09-01): existence-guarded, was CREATE OR REPLACE.
		// CREATE OR REPLACE VIEW cannot renumber or rename an existing view's
		// columns, and `q.*` expands to whatever partner_clean_queue happens to
		// have: once that table gained columns, the replace tried to rename
		// position 25 and every boot logged
		// `ERROR pq: cannot change name of view column "source_channel" to
		// "last_pushed_at"`. The view is present and correct in prod (29
		// columns, source_channel/dataset_slug/dataset_vertical at 27-29), so
		// the only thing this entry still needs to do is create it on a fresh
		// or DR database. Changing the definition later requires an explicit
		// DROP VIEW + CREATE VIEW, out of band — `q.*` makes in-place REPLACE
		// structurally unreliable.
		{"create_partner_fresh_drawable_view", `DO $$ BEGIN
			IF to_regclass('public.partner_fresh_drawable') IS NULL THEN
				EXECUTE $v$CREATE VIEW partner_fresh_drawable AS
					SELECT q.*, d.source_channel, d.slug AS dataset_slug, d.vertical AS dataset_vertical
					FROM partner_clean_queue q
					JOIN partner_datasets d ON d.id = q.dataset_id
					WHERE d.source_channel IN ('api_feed','flat_file')
					  AND q.eo_result IN ('Verified','Complainer')
					  AND q.status = 'ready'$v$;
			END IF;
		END $$`},
		// ---- auto_coverage feed → its own vertical (operator 2026-08-08,
		// renamed to the operator's wording 2026-08-09) ----
		// "Attribits - Internal Car Insurance" (the auto_coverage feed) was
		// onboarded under 'personal_loans', which would have mailed personal-loan
		// drip creatives to car-insurance leads.
		//
		// Authored 2026-08-08 as 'auto_coverage_internal' — but this block only
		// takes effect at BOOT, the build never deployed, and prod therefore
		// still read 'personal_loans' a day later, so the operator flagged the
		// same misconfiguration twice. The four statements below are now also
		// applied LIVE (identical SQL); they stay here so a rebuilt task can
		// never regress the vertical. Writing a startup migration is not the
		// same as changing production.
		//
		// It stays SEPARATE from the shared
		// 'auto_insurance' lane (Carshield / GlobUSA / Jarvis-ATT Liberty Mutual)
		// because it is an internal mail opportunity — same reasoning as
		// samsclub_internal / jarvis_att / jarvis_apple.
		//
		// These four run in ORDER and the order is load-bearing: the CHECK must
		// widen before the dataset UPDATE, and both seeds must exist before the
		// drip orchestrator's first tick on the new vertical. resolveCreative
		// (partner_drip_orchestrator.go:1589) is an exact (vertical,brand) match
		// with NO fallback row, and the welcome pass INNER JOINs
		// partner_drip_state (:966) — either one missing means the vertical never
		// mails and never errors loudly.
		//
		// The guard literal MUST name the NEWEST vertical. Reusing an older one
		// (this block's predecessor guards on '%consumer%') silently no-ops the
		// whole DO block and the constraint never widens.
		{"aug08_partner_datasets_vertical_internal_auto_insurance", `DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'partner_datasets_vertical_check'
				  AND pg_get_constraintdef(oid) LIKE '%internal_auto_insurance%'
			) THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel',
						'direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal',
						'flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple',
						'consumer','internal_auto_insurance']));
			END IF;
		END $$`},
		// Clone the 16-brand creative set from auto_insurance so the new vertical
		// has a complete (vertical,brand) row for every brand on the roster.
		{"aug08_seed_internal_auto_insurance_creatives", `INSERT INTO partner_drip_creatives
			(vertical, brand, creative_filename, subject_line, preheader, from_name, offer_id, active, updated_by)
			SELECT 'internal_auto_insurance', brand, creative_filename, subject_line, preheader,
			       from_name, offer_id, active, 'aug08_auto_coverage_seed'
			FROM partner_drip_creatives
			WHERE vertical = 'auto_insurance'
			ON CONFLICT (vertical, brand) DO NOTHING`},
		{"aug08_seed_internal_auto_insurance_drip_state", `INSERT INTO partner_drip_state (vertical, next_brand_index)
			VALUES ('internal_auto_insurance', 0)
			ON CONFLICT (vertical) DO NOTHING`},
		// Scoped by id AND current vertical: re-running is a no-op, and a later
		// operator re-assignment is never stomped by a redeploy.
		{"aug08_attribits_internal_car_insurance_vertical", `UPDATE partner_datasets
			SET vertical = 'internal_auto_insurance'
			WHERE id = '99137b10-969c-4c9b-84a6-28042b779a07'::uuid
			  AND vertical = 'personal_loans'`},
		// ---- express dispatch: mail on arrival (operator 2026-08-09) ----
		// Fresh, partner-validated form fills must mail immediately, not queue
		// behind bulk intake. Partners post ONE record per call, so the slicer's
		// FIFO backlog is tens of thousands of single-record batches (measured
		// 37,958 draining at 328/min = ~1.9h). claimNextBatch orders express
		// datasets first so an arriving record is claimed on the next poll.
		// Defaults FALSE: every existing dataset keeps pure FIFO behavior.
		{"aug09_partner_datasets_express_dispatch", `ALTER TABLE partner_datasets
			ADD COLUMN IF NOT EXISTS express_dispatch BOOLEAN NOT NULL DEFAULT FALSE`},
		{"aug09_attribits_internal_car_insurance_express", `UPDATE partner_datasets
			SET express_dispatch = TRUE
			WHERE id = '99137b10-969c-4c9b-84a6-28042b779a07'::uuid`},
		// ---- Auto Insurance Remarketing feeds 2-6 (operator 2026-08-14) ----
		// Datasets internal-auto-insurance-v3..v7 each get their OWN vertical on
		// the v1 (internal_auto_insurance) model: per-feed creatives require
		// per-feed verticals because resolveCreative/roster/state key by vertical.
		// Structural wiring only lives here (CHECK + state + roster + dataset
		// vertical); the offers/creatives/pools are content, seeded by
		// agents/jobs/seed_remarketing_feeds.py, which also applies this same SQL
		// LIVE — a startup migration is not a prod change until a deploy boots.
		// The guard literal MUST name the NEWEST vertical (see aug08 note above).
		{"aug14_partner_datasets_vertical_internal_auto_v3_v7", `DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'partner_datasets_vertical_check'
				  AND pg_get_constraintdef(oid) LIKE '%internal_auto_insurance_v7%'
			) THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel',
						'direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal',
						'flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple',
						'consumer','internal_auto_insurance',
						'internal_auto_insurance_v3','internal_auto_insurance_v4',
						'internal_auto_insurance_v5','internal_auto_insurance_v6',
						'internal_auto_insurance_v7']));
			END IF;
		END $$`},
		{"aug14_seed_internal_auto_v3_v7_drip_state", `INSERT INTO partner_drip_state (vertical, next_brand_index)
			VALUES ('internal_auto_insurance_v3', 0), ('internal_auto_insurance_v4', 0),
			       ('internal_auto_insurance_v5', 0), ('internal_auto_insurance_v6', 0),
			       ('internal_auto_insurance_v7', 0)
			ON CONFLICT (vertical) DO NOTHING`},
		{"aug14_seed_internal_auto_v3_v7_rosters", `INSERT INTO partner_drip_vertical_roster
			(vertical, brand, sort_order, active, updated_by)
			VALUES ('internal_auto_insurance_v3', 'wfy', 0, true, 'aug14_remarketing_feeds'),
			       ('internal_auto_insurance_v4', 'rb',  0, true, 'aug14_remarketing_feeds'),
			       ('internal_auto_insurance_v5', 'fc',  0, true, 'aug14_remarketing_feeds'),
			       ('internal_auto_insurance_v6', 'yih', 0, true, 'aug14_remarketing_feeds'),
			       ('internal_auto_insurance_v7', 'cp',  0, true, 'aug14_remarketing_feeds')
			ON CONFLICT (vertical, brand) DO NOTHING`},
		// Scoped by slug AND vertical='refi_heloc' (the mistaken creation-form
		// default): re-running is a no-op and a later operator re-assignment is
		// never stomped by a redeploy. offer_id binding stays in the seed job —
		// it must not race the offers' own INSERTs.
		{"aug14_internal_auto_v3_v7_dataset_verticals", `UPDATE partner_datasets
			SET vertical = 'internal_auto_insurance_' || RIGHT(slug, 2)
			WHERE slug IN ('internal-auto-insurance-v3','internal-auto-insurance-v4',
			               'internal-auto-insurance-v5','internal-auto-insurance-v6',
			               'internal-auto-insurance-v7')
			  AND vertical = 'refi_heloc'`},

		// aug22 drip revamp: operator-assigned friendly names for drip lanes
		// (keyed on the lane's vertical slug). Read by the property-ledger
		// /overview + /roster surfaces; written via PUT /property-ledger/lane-label.
		{"aug22_partner_drip_lane_labels", `CREATE TABLE IF NOT EXISTS partner_drip_lane_labels (
			vertical TEXT PRIMARY KEY,
			display_name TEXT NOT NULL,
			updated_by TEXT,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},

		// ── Drip Observatory (Vector B, plan rev4 P1 — schema ONLY) ─────────
		// Identity + grain contracts: plan §3 (P0). Placed per plan §5 after
		// aug09_partner_datasets_express_dispatch. All entries additive +
		// idempotent; every table is NEW and EMPTY so each statement is
		// trivially within the 5s budget. The five heavy pcq/campaign indexes
		// live in concurrentIndexSpecs (D1), NOT here. No worker reads or
		// writes these tables yet (rollup lands in a later phase, shipped
		// inert behind DRIP_OBSERVATORY_ROLLUP_DISABLED / _LANES). The four
		// tables this block originally deferred (link_audit, hygiene,
		// cap_decisions, cap_xray) ship in the rev-4.1 completion-increment
		// block below, DDL restored in plan §5.6-§5.8b.
		{"dob_create_observatory_runs", `CREATE TABLE IF NOT EXISTS partner_drip_observatory_runs (
			run_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			operational_day DATE NOT NULL,
			source_pass TEXT NOT NULL CHECK (source_pass IN ('rollup','link_audit','xray_daily','xray_maintenance')),
			started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			completed_at TIMESTAMPTZ,
			status TEXT NOT NULL DEFAULT 'running'
				CHECK (status IN ('running','complete','complete_with_errors','failed')),
			expected_units INT NOT NULL DEFAULT 0,
			processed_units INT NOT NULL DEFAULT 0,
			quarantined_units INT NOT NULL DEFAULT 0,
			error TEXT
		)`},
		{"dob_idx_runs_pass_status", `CREATE INDEX IF NOT EXISTS idx_dob_runs_pass_status
			ON partner_drip_observatory_runs (source_pass, status, started_at DESC)`},
		// Scope = EXACT logical keys, recorded SEPARATELY per fact kind —
		// never a Cartesian product; each pass swaps ONLY its own fact kinds
		// via a USING join on matching-kind rows (plan §5.2/§6.4).
		{"dob_create_run_scope", `CREATE TABLE IF NOT EXISTS partner_drip_observatory_run_scope (
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id) ON DELETE CASCADE,
			fact_kind TEXT NOT NULL CHECK (fact_kind IN ('cohort','event','hygiene','link_audit','xray_daily')),
			organization_id UUID NOT NULL,
			day DATE NOT NULL,
			dataset_id UUID NOT NULL,
			PRIMARY KEY (run_id, fact_kind, organization_id, day, dataset_id)
		)`},
		// Per-(source_pass × dataset) watermarks: no cursor row ⇒ the lane
		// gets its own FULL historical backfill before incremental
		// watermarking begins (plan §5.3/§6.2).
		{"dob_create_cursor", `CREATE TABLE IF NOT EXISTS partner_drip_observatory_cursor (
			source_pass TEXT NOT NULL,
			dataset_id UUID NOT NULL,
			organization_id UUID NOT NULL,
			bootstrapped_at TIMESTAMPTZ,           -- NULL until the lane's initial FULL backfill completes
			watermark_to TIMESTAMPTZ NOT NULL,
			PRIMARY KEY (source_pass, dataset_id)
		)`},
		// Cohort fact table (§5.4) — the ONLY table rates come from. Cohort
		// day = the campaign's FIRST-dispatch Denver day (§3.1).
		{"dob_create_send_cohort_daily", `CREATE TABLE IF NOT EXISTS partner_drip_send_cohort_daily (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id),
			organization_id UUID NOT NULL,
			cohort_day DATE NOT NULL,                -- FIRST-dispatch Denver day (§3.1)
			dataset_id UUID NOT NULL,
			vertical TEXT NOT NULL,
			touch_number INT NOT NULL CHECK (touch_number >= 0),
			brand_code TEXT NOT NULL,                -- via brandident (§5.9); '' only for quarantine-exempt lane rows
			sending_apex TEXT NOT NULL,
			dimension_scope TEXT NOT NULL CHECK (dimension_scope IN ('lane_isp','lane')),
			isp TEXT NOT NULL,                       -- §5.0 generated CHECK (dob_cohort_isp_vocab)
			recipients_planned INT CHECK (recipients_planned IS NULL OR recipients_planned >= 0),
			messages_dispatched_actual INT CHECK (messages_dispatched_actual IS NULL OR messages_dispatched_actual >= 0),
			dispatch_basis TEXT NOT NULL CHECK (dispatch_basis IN ('pcq','message_log','acct_terminal','unavailable')),
			delivered INT CHECK (delivered IS NULL OR delivered >= 0),
			hard_bounced INT, soft_bounced INT, reputation_blocked INT,   -- three DISTINCT classes (§2 acct writer), never summed
			validation_blocked INT, complained INT,
			opens INT, clicks_wrapper INT, clicks_money INT,
			click_actions_wrapper_basis INT NOT NULL DEFAULT 0 CHECK (click_actions_wrapper_basis >= 0),
			click_actions_resolved_basis INT NOT NULL DEFAULT 0 CHECK (click_actions_resolved_basis >= 0),
			click_actions_total INT NOT NULL DEFAULT 0,
			human_clicks INT NOT NULL DEFAULT 0,
			click_basis TEXT NOT NULL CHECK (click_basis IN ('none','wrapper','resolved-only','mixed')),
			unsubs INT, conversions INT, revenue NUMERIC(12,2),
			dispatch_status   TEXT NOT NULL CHECK (dispatch_status   IN ('available','unavailable','partial','failed')),
			delivery_status   TEXT NOT NULL CHECK (delivery_status   IN ('available','unavailable','partial','failed')),
			bounce_status     TEXT NOT NULL CHECK (bounce_status     IN ('available','unavailable','partial','failed')),
			engagement_status TEXT NOT NULL CHECK (engagement_status IN ('available','unavailable','partial','failed')),
			conversion_status TEXT NOT NULL CHECK (conversion_status IN ('available','unavailable','partial','failed')),
			computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CHECK (recipients_planned IS NULL OR dimension_scope = 'lane'),
			CHECK (click_actions_total = click_actions_wrapper_basis + click_actions_resolved_basis),
			CHECK ((click_basis = 'none') = (click_actions_total = 0)),
			CHECK (click_basis <> 'wrapper' OR click_actions_resolved_basis = 0),
			CHECK (click_basis <> 'resolved-only' OR click_actions_wrapper_basis = 0),
			CHECK (human_clicks <= click_actions_total),
			CHECK ((dimension_scope = 'lane' AND isp = '') OR (dimension_scope = 'lane_isp' AND isp <> ''))
		)`},
		{"dob_uq_drip_cohort_daily", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_cohort_daily ON partner_drip_send_cohort_daily
			(organization_id, cohort_day, dataset_id, touch_number, brand_code, isp, run_id)`},
		{"dob_idx_drip_cohort_dataset", `CREATE INDEX IF NOT EXISTS idx_drip_cohort_dataset ON partner_drip_send_cohort_daily (dataset_id, cohort_day DESC)`},
		{"dob_idx_drip_cohort_run", `CREATE INDEX IF NOT EXISTS idx_drip_cohort_run ON partner_drip_send_cohort_daily (run_id)`},
		{"dob_cohort_isp_vocab", observatoryISPVocabSQL("partner_drip_send_cohort_daily", "dob_cohort_isp_vocab")},
		// §5.0 "nonnegativity on every count" — the counts §5.4's inline
		// CHECKs do not already cover, as one named additive constraint.
		{"dob_cohort_counts_nonneg", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='dob_cohort_counts_nonneg') THEN
				ALTER TABLE partner_drip_send_cohort_daily ADD CONSTRAINT dob_cohort_counts_nonneg CHECK (
					(hard_bounced IS NULL OR hard_bounced >= 0) AND (soft_bounced IS NULL OR soft_bounced >= 0)
					AND (reputation_blocked IS NULL OR reputation_blocked >= 0)
					AND (validation_blocked IS NULL OR validation_blocked >= 0)
					AND (complained IS NULL OR complained >= 0) AND (opens IS NULL OR opens >= 0)
					AND (clicks_wrapper IS NULL OR clicks_wrapper >= 0) AND (clicks_money IS NULL OR clicks_money >= 0)
					AND (unsubs IS NULL OR unsubs >= 0) AND (conversions IS NULL OR conversions >= 0)
					AND click_actions_total >= 0 AND human_clicks >= 0);
			END IF;
		END $$`},
		// Event fact table (§5.5) — every measure on its own actual event
		// day; volumes + DoD deltas only. No recipients_planned here:
		// planning is cohort-table-only (§3.2).
		{"dob_create_event_daily", `CREATE TABLE IF NOT EXISTS partner_drip_event_daily (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id),
			organization_id UUID NOT NULL,
			event_day DATE NOT NULL,                 -- basis varies BY COLUMN and is COMMENT-documented:
			                                         -- engagement/unsub/validation = event_at Denver day;
			                                         -- conversions = converted_at Denver day;
			                                         -- delivery/bounce/complaint = summary_date (UTC receipt day, §3.5);
			                                         -- dispatch = dispatch Denver day
			dataset_id UUID NOT NULL,
			vertical TEXT NOT NULL,
			touch_number INT NOT NULL CHECK (touch_number >= 0),
			brand_code TEXT NOT NULL,
			sending_apex TEXT NOT NULL,
			dimension_scope TEXT NOT NULL CHECK (dimension_scope IN ('lane_isp','lane')),
			isp TEXT NOT NULL,
			messages_dispatched_actual INT CHECK (messages_dispatched_actual IS NULL OR messages_dispatched_actual >= 0),
			dispatch_basis TEXT NOT NULL CHECK (dispatch_basis IN ('pcq','message_log','acct_terminal','unavailable')),
			delivered INT CHECK (delivered IS NULL OR delivered >= 0),
			hard_bounced INT, soft_bounced INT, reputation_blocked INT,
			validation_blocked INT, complained INT,
			opens INT, clicks_wrapper INT, clicks_money INT,
			click_actions_wrapper_basis INT NOT NULL DEFAULT 0 CHECK (click_actions_wrapper_basis >= 0),
			click_actions_resolved_basis INT NOT NULL DEFAULT 0 CHECK (click_actions_resolved_basis >= 0),
			click_actions_total INT NOT NULL DEFAULT 0,
			human_clicks INT NOT NULL DEFAULT 0,
			click_basis TEXT NOT NULL CHECK (click_basis IN ('none','wrapper','resolved-only','mixed')),
			unsubs INT, conversions INT, revenue NUMERIC(12,2),
			dispatch_status   TEXT NOT NULL CHECK (dispatch_status   IN ('available','unavailable','partial','failed')),
			delivery_status   TEXT NOT NULL CHECK (delivery_status   IN ('available','unavailable','partial','failed')),
			bounce_status     TEXT NOT NULL CHECK (bounce_status     IN ('available','unavailable','partial','failed')),
			engagement_status TEXT NOT NULL CHECK (engagement_status IN ('available','unavailable','partial','failed')),
			conversion_status TEXT NOT NULL CHECK (conversion_status IN ('available','unavailable','partial','failed')),
			computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CHECK (click_actions_total = click_actions_wrapper_basis + click_actions_resolved_basis),
			CHECK ((click_basis = 'none') = (click_actions_total = 0)),
			CHECK (click_basis <> 'wrapper' OR click_actions_resolved_basis = 0),
			CHECK (click_basis <> 'resolved-only' OR click_actions_wrapper_basis = 0),
			CHECK (human_clicks <= click_actions_total),
			CHECK ((dimension_scope = 'lane' AND isp = '') OR (dimension_scope = 'lane_isp' AND isp <> ''))
		)`},
		{"dob_uq_drip_event_daily", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_event_daily ON partner_drip_event_daily
			(organization_id, event_day, dataset_id, touch_number, brand_code, isp, run_id)`},
		{"dob_idx_drip_event_dataset", `CREATE INDEX IF NOT EXISTS idx_drip_event_dataset ON partner_drip_event_daily (dataset_id, event_day DESC)`},
		{"dob_idx_drip_event_run", `CREATE INDEX IF NOT EXISTS idx_drip_event_run ON partner_drip_event_daily (run_id)`},
		{"dob_event_isp_vocab", observatoryISPVocabSQL("partner_drip_event_daily", "dob_event_isp_vocab")},
		{"dob_event_counts_nonneg", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='dob_event_counts_nonneg') THEN
				ALTER TABLE partner_drip_event_daily ADD CONSTRAINT dob_event_counts_nonneg CHECK (
					(hard_bounced IS NULL OR hard_bounced >= 0) AND (soft_bounced IS NULL OR soft_bounced >= 0)
					AND (reputation_blocked IS NULL OR reputation_blocked >= 0)
					AND (validation_blocked IS NULL OR validation_blocked >= 0)
					AND (complained IS NULL OR complained >= 0) AND (opens IS NULL OR opens >= 0)
					AND (clicks_wrapper IS NULL OR clicks_wrapper >= 0) AND (clicks_money IS NULL OR clicks_money >= 0)
					AND (unsubs IS NULL OR unsubs >= 0) AND (conversions IS NULL OR conversions >= 0)
					AND click_actions_total >= 0 AND human_clicks >= 0);
			END IF;
		END $$`},
		// Normalized quarantine (§5.8): <=100 sample rows per (run, reason);
		// overflow increments runs.quarantined_units only. Read via the §8.4
		// admin surface (later phase).
		{"dob_create_quarantine", `CREATE TABLE IF NOT EXISTS partner_drip_observatory_quarantine (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id),
			source_pass TEXT NOT NULL,
			reason TEXT NOT NULL,                    -- 'name_parse_error' | 'mapping_error' | 'brand_unknown' | ...
			quarantine_key TEXT NOT NULL,            -- campaign id / wave_attempt id / dataset id
			sample TEXT NOT NULL DEFAULT '',         -- REDACTED, truncated to 500 chars
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		{"dob_idx_quarantine_run", `CREATE INDEX IF NOT EXISTS idx_dob_quarantine_run ON partner_drip_observatory_quarantine (run_id, reason)`},
		// brand_code↔apex normalizer table (§5.9), seeded from the
		// internal/pkg/brandident compile-time literal (27-brand registry) —
		// same one-source-of-truth pattern as ownedDomainsSeedSQL. Parity:
		// brandident unit tests now; P2 shadow vs the Python registry via
		// the audience-knowledge MCP.
		{"dob_create_brand_codes", `CREATE TABLE IF NOT EXISTS mailing_brand_codes (
			brand_code TEXT PRIMARY KEY,
			apex TEXT NOT NULL UNIQUE,
			source TEXT NOT NULL DEFAULT 'seed'
		)`},
		{"dob_seed_brand_codes", brandident.SeedSQL()},
		// Alert condition state + at-least-once delivery queue (§5.10; state
		// machine semantics §9.3). Tables only — the alert worker is a later
		// phase (P5) and nothing writes these yet.
		{"dob_create_alert_state", `CREATE TABLE IF NOT EXISTS partner_drip_alert_state (
			alert_key TEXT PRIMARY KEY,              -- '<check>:<dataset_id>:<isp>' (isp='' for lane-level checks)
			state TEXT NOT NULL CHECK (state IN ('pending','active','resolved')),
			severity TEXT NOT NULL DEFAULT 'warn',
			first_observed_at TIMESTAMPTZ NOT NULL,
			last_observed_at TIMESTAMPTZ NOT NULL,
			last_value JSONB NOT NULL,               -- most recent observation
			last_notified_value JSONB,               -- observation as of the last SUCCESSFUL delivery (worsening baseline)
			resolved_at TIMESTAMPTZ,
			payload JSONB NOT NULL DEFAULT '{}'::jsonb
		)`},
		{"dob_create_alert_deliveries", `CREATE TABLE IF NOT EXISTS partner_drip_alert_deliveries (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			alert_key TEXT NOT NULL REFERENCES partner_drip_alert_state(alert_key),
			notification_kind TEXT NOT NULL CHECK (notification_kind IN ('firing','reminder','resolution')),
			delivery_state TEXT NOT NULL DEFAULT 'pending'
				CHECK (delivery_state IN ('pending','sending','delivered','failed')),
			payload JSONB NOT NULL,
			attempt_count INT NOT NULL DEFAULT 0,
			claimed_by TEXT, claim_expires_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			delivered_at TIMESTAMPTZ
		)`},
		{"dob_idx_alert_deliveries_pending", `CREATE INDEX IF NOT EXISTS idx_dob_alert_deliveries_pending
			ON partner_drip_alert_deliveries (delivery_state, created_at) WHERE delivery_state IN ('pending','failed')`},
		// ── Contract COMMENTs (plan §5 head: "every column gets its contract
		// COMMENT", content from §3 — the P0 identity/grain contracts). The
		// rev-3 §3.5 matrix is not on disk; comments below are derived from
		// rev-4 §3 + the §5 inline annotations. COMMENT is catalog-only and
		// idempotent; batched per table (simple-protocol multi-statement).
		{"dob_comments_runs", `COMMENT ON TABLE partner_drip_observatory_runs IS 'Drip Observatory run ledger — one row per pass cycle (plan §5.1). Readers accept complete AND complete_with_errors: row-level metric statuses tell the truth per metric.';
			COMMENT ON COLUMN partner_drip_observatory_runs.source_pass IS 'Owning pass. Each pass swaps ONLY its own fact kinds (rollup: cohort/event/hygiene; link_audit: link_audit; xray_daily: xray_daily) — §5.2/§6.4.';
			COMMENT ON COLUMN partner_drip_observatory_runs.status IS 'complete_with_errors = the swap ran but some slices carry failed metric statuses or quarantined units.';
			COMMENT ON COLUMN partner_drip_observatory_runs.quarantined_units IS 'Total quarantined units incl. overflow beyond the 100-per-(run,reason) sample cap in partner_drip_observatory_quarantine (§5.8).'`},
		{"dob_comments_run_scope", `COMMENT ON TABLE partner_drip_observatory_run_scope IS 'EXACT logical keys recomputed by a run, recorded SEPARATELY per fact kind (a late open adds an event key for today AND a cohort key for the dispatch day) — never a Cartesian product. The swap deletes via USING join on scope rows of the matching kind ONLY (§5.2/§6.4).';
			COMMENT ON COLUMN partner_drip_observatory_run_scope.fact_kind IS 'Fact kind this key belongs to; scope sets are per-kind so one pass can never delete another pass''s facts.';
			COMMENT ON COLUMN partner_drip_observatory_run_scope.organization_id IS 'Org is part of every logical fact key and every swap scope (§3.6). Never NULL; no fallback literal.';
			COMMENT ON COLUMN partner_drip_observatory_run_scope.day IS 'The fact''s own day for its kind: cohort keys carry the FIRST-dispatch Denver day, event keys the event day (§3.1).'`},
		{"dob_comments_cursor", `COMMENT ON TABLE partner_drip_observatory_cursor IS 'Per (source_pass x dataset) watermarks (§5.3). A dataset with no cursor row (first seen, re-enabled, or created late) gets its own FULL historical backfill [dataset.created_at, now), day-chunked, before incremental watermarking.';
			COMMENT ON COLUMN partner_drip_observatory_cursor.bootstrapped_at IS 'NULL until the lane''s initial FULL backfill completes.';
			COMMENT ON COLUMN partner_drip_observatory_cursor.watermark_to IS 'Discovery watermark; advances only when the run completes. The window finds WHAT changed, never what to count (§6.3 two-stage recompute).'`},
		{"dob_comments_cohort", `COMMENT ON TABLE partner_drip_send_cohort_daily IS 'Cohort fact table — the ONLY table rates come from (§3.1). Cohort day is DEFINED as the campaign''s FIRST-dispatch Denver day (a chosen, documented semantic, not a claimed invariant): campaigns CAN span Denver midnight and ALL outcomes attribute to the first-dispatch day. Evidence precedence: t1 MIN(pcq.mailed_at); t0 MIN(message_log.sent_at); t>=2 MIN(summary_date) — a UTC receipt day carrying a disclosed <=1-day skew (§3.5); none => no cohort row.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.cohort_day IS 'FIRST-dispatch Denver day (§3.1). For t>=2 campaigns resolved from acct summary_date = UTC receipt day, so it carries a disclosed <=1-day skew — state this in any UI tooltip.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.organization_id IS 'Org ownership (§3.6): part of the logical key and unique index. Unmappable org => quarantine, never a fallback literal, never NULL; no read may include OR organization_id IS NULL.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.brand_code IS 'Vector A ground truth, via internal/pkg/brandident ONLY (§3.7/§5.9); lookup miss => brand_unknown quarantine, no fact row. Empty '''' only for quarantine-exempt lane rows.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.sending_apex IS 'Drip-side ground truth (pcq mailed_brand / campaign-name token), stored alongside brand_code on every row (§3.7). sub2 validation compares against THIS field.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.isp IS 'Generated vocabulary CHECK dob_cohort_isp_vocab from isp.AllGroups() + '''' for lane rows (§5.0) — never a new ISP CASE.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.recipients_planned IS 'mailing_campaigns.total_recipients — NEVER a denominator (§3.2). Stored ONLY on dimension_scope=lane rows (CHECK); the API returns it in a planning sub-object only.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.dispatch_basis IS 'pcq (t1) | message_log (t0) | acct_terminal (t>=2: delivered+relayed_to_ses+hard+reputation_blocked+soft+complained, terminal outcomes only — total_records counts RECORDS not messages and is never a basis) | unavailable (§6.6).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.delivered IS 'Acct SUM(delivered)+SUM(ses_delivered) ("true delivered"). Cohort delivery attribution is by campaign_id (day-independent), so summary_date''s UTC-receipt-day skew does not affect cohort outcomes (§3.5).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.hard_bounced IS 'One of THREE distinct bounce classes (hard/soft/reputation_blocked, acct writer classifyBounce three-way) — NEVER summed with the others (METRIC_CONTRACT).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.reputation_blocked IS 'Third bounce class — neither hard nor soft; never folded into either (rev-4 letter-level correction, §15.3).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.clicks_wrapper IS 'Raw wrapper-row count (SES webhook, link_url = the emailed t.em/o href). Raw counts are stored and never summed with clicks_money (§3.3).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.clicks_money IS 'Raw money-host resolved-row count — attribution diagnostics only, never summed with clicks_wrapper (§3.3).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.click_actions_wrapper_basis IS 'Canonical click actions from wrapper-basis campaigns: per (campaign, day), actions = wrapper count if wrapper > 0 else money count, aggregated to this grain (§3.3).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.click_actions_resolved_basis IS 'Canonical click actions from resolved-only campaigns (no wrapper rows) — §3.3.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.click_actions_total IS 'wrapper_basis + resolved_basis (hard CHECK). The API''s click rate is labeled "click events per delivered message" (§8).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.click_basis IS 'none iff total=0 (never a default) | wrapper | resolved-only | mixed (both bases contribute) — §3.3; writer must establish explicitly (§3.4).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.human_clicks IS 'Verdict-split clicks over the same row population as each campaign''s chosen basis (§3.3); <= click_actions_total (CHECK).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.unsubs IS 'An unsubscribe is a click — human action, healthy signal (signal-grading doctrine).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.dispatch_status IS 'Per-metric availability (§3.4): available|unavailable|partial|failed, NO default — the writer establishes it on every row. Rates only when numerator AND denominator statuses are available.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.delivery_status IS 'Per-metric availability (§3.4). Standing: governed/kumo brands => unavailable until the Vector A VDM path lands.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.bounce_status IS 'Per-metric availability (§3.4). Standing: SES-routed lanes => partial (acct hard/soft/reputation_blocked are PMTA-direct facts).';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.engagement_status IS 'Per-metric availability (§3.4); a failed source query for a slice => failed for that metric family.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.conversion_status IS 'Per-metric availability (§3.4); a failed source query for a slice => failed for that metric family.';
			COMMENT ON COLUMN partner_drip_send_cohort_daily.run_id IS 'Generation lineage: rows are staged under their run_id and become visible after the per-kind swap; every API row carries run_id + computed_at (§6.4/§8).'`},
		{"dob_comments_event", `COMMENT ON TABLE partner_drip_event_daily IS 'Event fact table (§3.1/§5.5) — every measure on its own actual event day. Volumes + DoD deltas only; the API refuses rates here except same-row same-basis ratios. No recipients_planned: planning is cohort-table-only (§3.2). Column contracts mirror partner_drip_send_cohort_daily except the day basis.';
			COMMENT ON COLUMN partner_drip_event_daily.event_day IS 'Basis varies BY COLUMN: engagement/unsub/validation = event_at Denver day; conversions = converted_at Denver day; delivery/bounce/complaint = summary_date = UTC receipt day (§3.5 — never converted by guesswork; label "date basis: UTC receipt day"); dispatch = dispatch Denver day.';
			COMMENT ON COLUMN partner_drip_event_daily.organization_id IS 'Org ownership (§3.6): part of the logical key and unique index; unmappable => quarantine, never NULL.';
			COMMENT ON COLUMN partner_drip_event_daily.brand_code IS 'Via internal/pkg/brandident ONLY (§3.7/§5.9); miss => brand_unknown quarantine.';
			COMMENT ON COLUMN partner_drip_event_daily.sending_apex IS 'Drip-side ground truth stored alongside brand_code (§3.7).';
			COMMENT ON COLUMN partner_drip_event_daily.isp IS 'Generated vocabulary CHECK dob_event_isp_vocab from isp.AllGroups() + '''' for lane rows (§5.0).';
			COMMENT ON COLUMN partner_drip_event_daily.dispatch_basis IS 'pcq | message_log | acct_terminal (terminal outcomes, never total_records) | unavailable (§6.6).';
			COMMENT ON COLUMN partner_drip_event_daily.click_basis IS 'none iff total=0 (never a default) | wrapper | resolved-only | mixed (§3.3); writer must establish explicitly (§3.4).';
			COMMENT ON COLUMN partner_drip_event_daily.dispatch_status IS 'Per-metric availability (§3.4): NO default; writer-established on every row. Same vocabulary and standing assignments as the cohort table.'`},
		{"dob_comments_quarantine", `COMMENT ON TABLE partner_drip_observatory_quarantine IS 'Normalized quarantine (§5.8), replaces the runs-JSONB array. Cap: <=100 rows per (run, reason); overflow increments runs.quarantined_units only. Read via the §8.4 admin surface (X-Admin-Key idiom). A quarantined unit produces NO fact row — never a guessed brand/org, never silent.';
			COMMENT ON COLUMN partner_drip_observatory_quarantine.sample IS 'REDACTED, truncated to 500 chars.'`},
		{"dob_comments_brand_codes", `COMMENT ON TABLE mailing_brand_codes IS 'brand_code<->apex identity registry (§5.9), the ONE shared normalizer''s backing table — seeded from the internal/pkg/brandident Go literal mirroring the 27-brand Python registry (agents/registry/brand_metadata.py). Parity gates: brandident unit tests; P2 shadow vs the registry via the audience-knowledge MCP quarantines on drift. Neither vector hand-maps.'`},
		{"dob_comments_alerts", `COMMENT ON TABLE partner_drip_alert_state IS 'Alert condition state (§5.10/§9.3). Observation NEVER touches last_notified_value — that is the worsening baseline, updated only on successful delivery.';
			COMMENT ON COLUMN partner_drip_alert_state.last_notified_value IS 'Observation as of the last SUCCESSFUL delivery (worsening baseline for "materially worse" re-fires) — §9.3.';
			COMMENT ON TABLE partner_drip_alert_deliveries IS 'At-least-once alert delivery queue (§5.10/§9.3): Slack duplicates are acceptable, lost alerts are not. Claim via FOR UPDATE SKIP LOCKED; a crashed claimant''s row re-qualifies at claim_expires_at.'`},

		// ── Drip Observatory — rev-4.1 completion increment (plan §1) ───────
		// Restores the four STOP-1 tables with the plan's now-pinned DDL
		// (§5.6–§5.8b), ships the §5.11 campaign-meta TABLE (schema-before-
		// binary — the orchestrator WRITER remains HOLD-CRITICAL at D3b and is
		// NOT touched here), and widens the two already-shipped isp vocab
		// constraints per the rev-4.1 STOP-2 ruling (§5.0b). All entries
		// additive + idempotent; every table NEW and EMPTY (sub-5s).
		{"dob_widen_isp_vocab_other", dobWidenISPVocabOtherSQL},
		// Link-attribution audit facts (§5.6). status/row_kind have NO
		// defaults — rev-4.1 letter correction: the rev-3 'GREEN' default was
		// GREEN-by-default; writers must earn GREEN explicitly.
		{"dob_create_link_audit", `CREATE TABLE IF NOT EXISTS partner_drip_link_audit (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id),
			organization_id UUID NOT NULL,
			event_day DATE NOT NULL,                 -- basis: the clicks' event_at Denver day
			dataset_id UUID,
			campaign_id UUID NOT NULL,
			brand_code TEXT NOT NULL DEFAULT '',     -- '' when identity quarantined (row still audited)
			sending_apex TEXT NOT NULL DEFAULT '',
			url_host TEXT NOT NULL DEFAULT '',       -- '' on the coverage row
			row_kind TEXT NOT NULL CONSTRAINT dob_linkaudit_rowkind_vocab
				CHECK (row_kind IN ('host','coverage')),                       -- no default (§5.0)
			clicks INT NOT NULL DEFAULT 0 CHECK (clicks >= 0),                 -- host: audited money rows; coverage: total click rows
			red_clicks INT NOT NULL DEFAULT 0 CHECK (red_clicks >= 0),
			status TEXT NOT NULL CONSTRAINT dob_linkaudit_status_vocab
				CHECK (status IN ('GREEN','RED','NO_COVERAGE')),               -- no default: GREEN must be earned
			fail_reasons JSONB NOT NULL DEFAULT '{}'::jsonb,
			wrapper_rows INT NOT NULL DEFAULT 0 CHECK (wrapper_rows >= 0),     -- coverage accounting:
			resolved_rows INT NOT NULL DEFAULT 0 CHECK (resolved_rows >= 0),
			money_host_rows INT NOT NULL DEFAULT 0 CHECK (money_host_rows >= 0),
			audited_rows INT NOT NULL DEFAULT 0 CHECK (audited_rows >= 0),
			skipped_rows INT NOT NULL DEFAULT 0 CHECK (skipped_rows >= 0),
			parse_error_rows INT NOT NULL DEFAULT 0 CHECK (parse_error_rows >= 0),
			sub2_present INT NOT NULL DEFAULT 0 CHECK (sub2_present >= 0),
			sub2_invalid INT NOT NULL DEFAULT 0,
			sample_url_redacted TEXT NOT NULL DEFAULT '',                      -- §7.2 redacted form ONLY
			computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CHECK (red_clicks <= clicks),
			CHECK (sub2_invalid >= 0 AND sub2_invalid <= sub2_present)
		)`},
		{"dob_uq_link_audit", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_link_audit
			ON partner_drip_link_audit (organization_id, event_day, campaign_id, url_host, row_kind, run_id)`},
		{"dob_idx_link_audit_day_status", `CREATE INDEX IF NOT EXISTS idx_drip_link_audit_day_status
			ON partner_drip_link_audit (event_day DESC, status)`},
		{"dob_idx_link_audit_run", `CREATE INDEX IF NOT EXISTS idx_drip_link_audit_run ON partner_drip_link_audit (run_id)`},
		// Hygiene facts (§5.7): dataset×day×population grain — NO brand
		// columns (rev-4.1 letter correction: the rev-4 "both gain
		// brand_code/sending_apex" over-reached for this table).
		{"dob_create_hygiene_daily", `CREATE TABLE IF NOT EXISTS partner_drip_hygiene_daily (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id),
			organization_id UUID NOT NULL,
			cohort_day DATE NOT NULL,
			dataset_id UUID NOT NULL,
			population TEXT NOT NULL CONSTRAINT dob_hygiene_population_vocab
				CHECK (population IN ('first_touch_dispatch','all_touch_events')),   -- no default
			dispatched_total INT NOT NULL DEFAULT 0 CHECK (dispatched_total >= 0),
			pcq_validated INT NOT NULL DEFAULT 0 CHECK (pcq_validated >= 0),
			eo_result_breakdown JSONB NOT NULL DEFAULT '{}'::jsonb,   -- {"<eo_result>|<status>": n}
			subs_matched INT NOT NULL DEFAULT 0 CHECK (subs_matched >= 0),
			subs_unmatched INT NOT NULL DEFAULT 0 CHECK (subs_unmatched >= 0),
			subs_verification_status JSONB NOT NULL DEFAULT '{}'::jsonb,
			subs_eo_validated INT NOT NULL DEFAULT 0 CHECK (subs_eo_validated >= 0),
			bounce_anatomy JSONB NOT NULL DEFAULT '{}'::jsonb,        -- hard/soft/reputation/'validation' separate keys, never summed
			complaints INT NOT NULL DEFAULT 0 CHECK (complaints >= 0),
			computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CONSTRAINT dob_hygiene_match_identity CHECK (
				population <> 'first_touch_dispatch' OR subs_matched + subs_unmatched = dispatched_total)
		)`},
		{"dob_uq_hygiene_daily", `CREATE UNIQUE INDEX IF NOT EXISTS uq_drip_hygiene_daily
			ON partner_drip_hygiene_daily (organization_id, cohort_day, dataset_id, population, run_id)`},
		{"dob_idx_hygiene_run", `CREATE INDEX IF NOT EXISTS idx_drip_hygiene_run ON partner_drip_hygiene_daily (run_id)`},
		// ENGAGEMENT-GATED LADDER PROGRESSION (operator 2026-08-24, standing rule
		// for the internal feeds): only openers and clickers earn the next touch;
		// everyone else is bucketed cold for retargeting/activation. Four ADD
		// COLUMN IF NOT EXISTS on partner_clean_queue — metadata-only in PG 11+
		// (all nullable, no default), so they hold no table lock long enough to
		// matter against the ~11.2M-row queue and fit the 5s slice comfortably.
		// last_open_at/last_click_at are the PROGRESSION signal, written by
		// PartnerEngagementMarker.markProgressionSignals; they are deliberately
		// separate from engaged_at, whose EXIT meaning feeds every data-partner
		// Activation/Churn metric. cold_at/cold_touch make the cold bucket
		// sliceable by the touch a record died at.
		// See internal/worker/partner_drip_engagement_gate.go.
		{"drip_gate_last_open_at", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS last_open_at TIMESTAMPTZ`},
		{"drip_gate_last_click_at", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS last_click_at TIMESTAMPTZ`},
		{"drip_gate_cold_at", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS cold_at TIMESTAMPTZ`},
		{"drip_gate_cold_touch", `ALTER TABLE partner_clean_queue ADD COLUMN IF NOT EXISTS cold_touch INTEGER`},
		// wcl_remail vertical (operator 2026-08-25): the burned wcl domain's
		// 617k mailed-but-wasted records resurrected as a fenced lane on a
		// full 16-domain rotation. The CHECK was extended directly in prod the
		// same night; this keeps fresh installs coherent.
		{"wcl_remail_vertical_check", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='partner_datasets_vertical_check'
				AND pg_get_constraintdef(oid) LIKE '%wcl_remail%') THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
			END IF;
		END $$`},
		// internal_auto_insurance_v8..v12 (operator 2026-08-26): five new
		// internal-auto feed lanes, created PARKED (dataset + key only, no
		// roster/creatives/budgets) so a data partner can post while nothing
		// mails. Extended directly in prod the same night; this keeps fresh
		// installs coherent — and unlike its drop-only predecessor
		// (wcl_remail_vertical_check) it RE-ADDS the constraint with the full
		// current vocabulary, so a fresh install ends up constrained rather
		// than silently unconstrained.
		//
		// ⚠️ The guard literal MUST name the NEWEST vertical (v12). Reusing an
		// older one silently no-ops the whole DO block and the list never widens.
		// yahoo_family (operator 2026-09-07): the ONLY drip lane that mails the
		// yahoo family. Same widen-once shape as the entry below it; the guard
		// literal names THIS vertical (the newest) so the block cannot no-op.
		// SFTP Plus vertical feeds (operator 2026-12-05): auto_insurance_web and
		// consumer_cellular, each its own dataset and vertical. Same widen-once shape;
		// the guard literal names the NEWEST vertical (consumer_cellular). The list is
		// the live constraint read from prod on 2026-12-05 plus the two new names.
		{"dec05_partner_datasets_vertical_sftp_verticals", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='partner_datasets_vertical_check'
				AND pg_get_constraintdef(oid) LIKE '%consumer_cellular%') THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel','direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal','flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple','consumer','internal_auto_insurance','internal_auto_insurance_v2','internal_auto_insurance_v3','internal_auto_insurance_v4','internal_auto_insurance_v5','internal_auto_insurance_v6','internal_auto_insurance_v7','internal_auto_insurance_v8','internal_auto_insurance_v9','internal_auto_insurance_v10','internal_auto_insurance_v11','internal_auto_insurance_v12','internal_auto_insurance_gmail_v1','internal_auto_insurance_gmail_v2','wcl_remail','converters_sams','converters_loans','converters_heloc','converters_auto','converters_roofing','converters_life','chw_choice','globe_choice','sams_choice','yahoo_family','auto_insurance_web','consumer_cellular'])) NOT VALID;
			END IF;
		END $$`},
		// Legacy pre-MPP source-arm verticals (operator 2026-12-08): legacy_gp_<code> x11,
		// one dataset per code (agents/pipeline/legacy_gp.py). Same widen-once shape; the
		// guard literal names the NEWEST vertical (legacy_gp_other). The list is the live
		// constraint read from prod on 2026-12-08 (= the dec05 list above, 42 names) plus
		// the eleven new names. NOT VALID: existing rows are not re-validated.
		{"dec08_partner_datasets_vertical_legacy_gp", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='partner_datasets_vertical_check'
				AND pg_get_constraintdef(oid) LIKE '%legacy_gp_other%') THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel','direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal','flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple','consumer','internal_auto_insurance','internal_auto_insurance_v2','internal_auto_insurance_v3','internal_auto_insurance_v4','internal_auto_insurance_v5','internal_auto_insurance_v6','internal_auto_insurance_v7','internal_auto_insurance_v8','internal_auto_insurance_v9','internal_auto_insurance_v10','internal_auto_insurance_v11','internal_auto_insurance_v12','internal_auto_insurance_gmail_v1','internal_auto_insurance_gmail_v2','wcl_remail','converters_sams','converters_loans','converters_heloc','converters_auto','converters_roofing','converters_life','chw_choice','globe_choice','sams_choice','yahoo_family','auto_insurance_web','consumer_cellular','legacy_gp_gusa','legacy_gp_c3','legacy_gp_2tm','legacy_gp_sc','legacy_gp_pgp','legacy_gp_twc','legacy_gp_dms','legacy_gp_dm','legacy_gp_lp','legacy_gp_lo','legacy_gp_other'])) NOT VALID;
			END IF;
		END $$`},
		{"sep07_partner_datasets_vertical_yahoo_family", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='partner_datasets_vertical_check'
				AND pg_get_constraintdef(oid) LIKE '%yahoo_family%') THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				-- NOT VALID: the list is the union of every vertical present on 2026-09-07 plus
				-- yahoo_family; existing rows are not re-validated (the aug26 re-add failed at
				-- boot on rows outside its list and the block rolled back every boot).
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel','direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal','flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple','consumer','internal_auto_insurance','internal_auto_insurance_v2','internal_auto_insurance_v3','internal_auto_insurance_v4','internal_auto_insurance_v5','internal_auto_insurance_v6','internal_auto_insurance_v7','internal_auto_insurance_v8','internal_auto_insurance_v9','internal_auto_insurance_v10','internal_auto_insurance_v11','internal_auto_insurance_v12','internal_auto_insurance_gmail_v1','internal_auto_insurance_gmail_v2','wcl_remail','converters_sams','converters_loans','converters_heloc','converters_auto','converters_roofing','converters_life','chw_choice','globe_choice','sams_choice','yahoo_family'])) NOT VALID;
			END IF;
		END $$`},
		{"aug26_partner_datasets_vertical_internal_auto_v8_v12", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname='partner_datasets_vertical_check'
				AND pg_get_constraintdef(oid) LIKE '%internal_auto_insurance_v12%') THEN
				ALTER TABLE partner_datasets DROP CONSTRAINT IF EXISTS partner_datasets_vertical_check;
				ALTER TABLE partner_datasets ADD CONSTRAINT partner_datasets_vertical_check
					CHECK (vertical = ANY (ARRAY['refi_heloc','personal_loans','tax_relief','remodel',
						'direct_offer','clickers_samsclub','metal_roofing_signal','samsclub_internal',
						'flooring','term_life','senior_care','auto_insurance','jarvis_att','jarvis_apple',
						'consumer','internal_auto_insurance',
						'internal_auto_insurance_v2','internal_auto_insurance_v3','internal_auto_insurance_v4',
						'internal_auto_insurance_v5','internal_auto_insurance_v6','internal_auto_insurance_v7',
						'internal_auto_insurance_v8','internal_auto_insurance_v9','internal_auto_insurance_v10',
						'internal_auto_insurance_v11','internal_auto_insurance_v12',
						'internal_auto_insurance_gmail_v1','internal_auto_insurance_gmail_v2',
						'wcl_remail','converters_sams','converters_loans','converters_heloc',
						'converters_auto','converters_roofing','converters_life']));
			END IF;
		END $$`},
		// ── from-name template guard (production incident 2026-08-25) ─────
		// The drip send path renders subject_line and the body through Liquid
		// but NOT from_name. 38 campaigns shipped
		//   From: "{{ custom.postal_code | default: \"Local\" }} - Insurance Savings Pro"
		// to real inboxes across six lanes before a seed mailbox caught it. The
		// `| default:` guard is inert — nothing evaluates the expression.
		//
		// This is the structural half of the fix (the other is
		// validateFromNameNoTemplate in property_lane_content.go): it catches
		// every writer, including scripts and direct SQL, which is how these
		// rows were authored in the first place.
		//
		// ⚠️ from_name ONLY. subject_line and preheader ARE rendered and 36
		// production rows legitimately carry Liquid — constraining those would
		// break working copy. Verified 2026-08-25: zero rows in either table
		// (active or not) violate this, so it validates without a backfill.
		{"aug26_drip_creatives_fromname_no_template", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint
				WHERE conname='partner_drip_creatives_fromname_no_template') THEN
				ALTER TABLE partner_drip_creatives
					ADD CONSTRAINT partner_drip_creatives_fromname_no_template
					CHECK (from_name !~ '[{][{]|[{][%]');
			END IF;
		END $$`},
		{"aug26_drip_followup_creatives_fromname_no_template", `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint
				WHERE conname='partner_drip_followup_creatives_fromname_no_template') THEN
				ALTER TABLE partner_drip_followup_creatives
					ADD CONSTRAINT partner_drip_followup_creatives_fromname_no_template
					CHECK (from_name !~ '[{][{]|[{][%]');
			END IF;
		END $$`},
		// Cap-decision trace (§5.8): parent + DEFAULT partition ONLY — month
		// partitions are the §10.6 xray_maintenance op's job, deployment-date-
		// relative, never hardcoded here. Nothing emits rows until P6 (D6,
		// HOLD-CRITICAL); the table is inert schema.
		{"capdec_create_cap_decisions", `CREATE TABLE IF NOT EXISTS partner_drip_cap_decisions (
			id UUID NOT NULL DEFAULT gen_random_uuid(),
			wave_attempt_id UUID NOT NULL,           -- minted once per pass iteration (§10.1)
			decided_at TIMESTAMPTZ NOT NULL,         -- frozen ONCE at trace creation; shared by the attempt's rows
			pass TEXT NOT NULL CONSTRAINT capdec_pass_vocab CHECK (pass IN ('welcome','followup')),
			vertical TEXT NOT NULL,
			dataset_id UUID NOT NULL,                -- verified: both passes carry v.datasetID (§2)
			brand_code TEXT NOT NULL,
			sending_apex TEXT NOT NULL,
			touch_number INT NOT NULL CHECK (touch_number >= 0),
			isp TEXT NOT NULL CONSTRAINT capdec_isp_vocab CHECK (isp IN
				('gmail','yahoo','aol','microsoft','apple','comcast','charter','att',
				 'sbcglobal','cox','verizon','protonmail','zoho','other')),
			base_cap INT NOT NULL CHECK (base_cap >= 0),
			preclaim_cap INT NOT NULL CHECK (preclaim_cap >= 0),      -- cap entering claimRecordsByISPCaps
			post_throughput_cap INT NOT NULL CHECK (post_throughput_cap >= 0),
			final_cap INT NOT NULL CHECK (final_cap >= 0),
			eligible_inventory INT CHECK (eligible_inventory IS NULL OR eligible_inventory >= 0),
			claimed INT NOT NULL DEFAULT 0 CHECK (claimed >= 0),
			deferred INT NOT NULL DEFAULT 0 CHECK (deferred >= 0),
			stage_vector JSONB NOT NULL,             -- full ordered vector [{"stage":"base","cap":100},...]; deleted key -> cap -1
			binding_stage TEXT NOT NULL CONSTRAINT capdec_stage_vocab CHECK (binding_stage IN
				('none','base','governed_floor','property_governor','warmup_keeponly','daily_budget',
				 'brand_routing','intro_budget','apple_ban','yahoo_newsletter','followup_daily_budget',
				 'claim','throughput_safety')),      -- DERIVED convenience; stage_vector is authoritative
			binding_value INT NOT NULL,
			campaign_id UUID,                        -- NULL legitimate on no-campaign exits (§10.1)
			organization_id UUID NOT NULL,           -- stamped at emission from po.cfg.OrganizationID
			PRIMARY KEY (id, decided_at),
			CONSTRAINT capdec_attempt_isp_uniq UNIQUE (wave_attempt_id, isp, decided_at)
				-- decided_at required by the PG partitioned-unique rule; dedup preserved because
				-- decided_at is frozen once per attempt and carried through every retry
		) PARTITION BY RANGE (decided_at)`},
		{"capdec_create_default_partition", `CREATE TABLE IF NOT EXISTS partner_drip_cap_decisions_default
			PARTITION OF partner_drip_cap_decisions DEFAULT`},
		{"capdec_idx_decided", `CREATE INDEX IF NOT EXISTS idx_drip_capdec_decided ON partner_drip_cap_decisions (decided_at DESC)`},
		{"capdec_idx_dataset", `CREATE INDEX IF NOT EXISTS idx_drip_capdec_dataset ON partner_drip_cap_decisions (dataset_id, decided_at DESC)`},
		// Daily cap X-ray aggregate (§5.8b): written by the 'xray_daily' pass
		// from partner_drip_cap_decisions; the portal reads THIS by default,
		// raw decisions only on drill-down.
		{"dob_create_cap_xray_daily", `CREATE TABLE IF NOT EXISTS partner_drip_cap_xray_daily (
			run_id UUID NOT NULL REFERENCES partner_drip_observatory_runs(run_id),
			organization_id UUID NOT NULL,
			day DATE NOT NULL,
			dataset_id UUID NOT NULL,
			pass TEXT NOT NULL CONSTRAINT xrayd_pass_vocab CHECK (pass IN ('welcome','followup')),
			brand_code TEXT NOT NULL,
			sending_apex TEXT NOT NULL,
			isp TEXT NOT NULL CONSTRAINT xrayd_isp_vocab CHECK (isp IN
				('gmail','yahoo','aol','microsoft','apple','comcast','charter','att',
				 'sbcglobal','cox','verizon','protonmail','zoho','other')),
			attempts INT NOT NULL CHECK (attempts >= 0),
			claimed INT NOT NULL CHECK (claimed >= 0),
			deferred INT NOT NULL CHECK (deferred >= 0),
			min_final_cap INT NOT NULL CHECK (min_final_cap >= 0),
			max_final_cap INT NOT NULL CHECK (max_final_cap >= 0),
			binding_stage_counts JSONB NOT NULL DEFAULT '{}'::jsonb,
			computed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (organization_id, day, dataset_id, pass, brand_code, isp, run_id)
		)`},
		// Typed campaign-meta companion (§5.11): the TABLE ships now (schema-
		// before-binary); the stampPartnerAttributionOnCampaign WRITER is the
		// HOLD-CRITICAL D3b change (§7.0) and does NOT ship here.
		{"dob_create_campaign_meta", `CREATE TABLE IF NOT EXISTS partner_drip_campaign_meta (
			campaign_id UUID PRIMARY KEY,
			dataset_id UUID NOT NULL,
			brand_code TEXT NOT NULL,
			sending_apex TEXT NOT NULL,
			touch_number INT NOT NULL CHECK (touch_number >= 0),
			organization_id UUID NOT NULL,
			stamped_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Contract COMMENTs for the increment's tables (§3.8 discipline).
		{"dob_comments_link_audit", `COMMENT ON TABLE partner_drip_link_audit IS 'Semantic link-attribution audit facts (§5.6/§7.2), one generation per link_audit run — swapped ONLY by the link_audit pass, never the rollup. row_kind=host rows audit money-host clicks per (campaign, day, host); the row_kind=coverage row accounts for every click row so audited+skipped+parse_error reconcile against total coverage. NO_COVERAGE and query-parse errors are RED, never silently green.';
			COMMENT ON COLUMN partner_drip_link_audit.event_day IS 'The clicks'' event_at Denver day.';
			COMMENT ON COLUMN partner_drip_link_audit.status IS 'GREEN | RED | NO_COVERAGE — no default: GREEN must be earned explicitly by the audit pass (rev-4.1 letter correction of the rev-3 GREEN-by-default).';
			COMMENT ON COLUMN partner_drip_link_audit.row_kind IS 'host = one audited money host; coverage = the campaign-day coverage-accounting row (url_host empty). No default (§5.0).';
			COMMENT ON COLUMN partner_drip_link_audit.brand_code IS 'Via brandident; empty string when identity is quarantined — the row is still audited (sub2 checks skip, §7.2).';
			COMMENT ON COLUMN partner_drip_link_audit.sub2_invalid IS 'sub2 present but not equal to the campaign''s sending_apex (§0 audit rule: sub2 absence never REDs; mismatch does). <= sub2_present (CHECK).';
			COMMENT ON COLUMN partner_drip_link_audit.sample_url_redacted IS 'Redacted sample form ONLY (§7.2) — never a raw subscriber-identifying URL.'`},
		{"dob_comments_hygiene", `COMMENT ON TABLE partner_drip_hygiene_daily IS 'Hygiene facts (§5.7/§6.7) at dataset x cohort_day x population grain — NO brand columns (rev-4.1 correction). Two labeled populations with their OWN denominators, never merged: first_touch_dispatch (validation coverage + subscriber verification over the pcq dispatched cohort) and all_touch_events (bounce anatomy + complaints across ALL touches; subs_*/pcq_* stay 0).';
			COMMENT ON COLUMN partner_drip_hygiene_daily.population IS 'first_touch_dispatch | all_touch_events — the §7.1 split-population key, part of the unique index. No default.';
			COMMENT ON COLUMN partner_drip_hygiene_daily.subs_matched IS 'LATERAL-join canonical subscriber match (validated-first, oldest-import, id — §6.7). Hard identity: matched + unmatched = dispatched_total on first_touch_dispatch rows (dob_hygiene_match_identity).';
			COMMENT ON COLUMN partner_drip_hygiene_daily.bounce_anatomy IS 'hard/soft/reputation/validation as SEPARATE keys — never summed (METRIC_CONTRACT).'`},
		{"dob_comments_cap_decisions", `COMMENT ON TABLE partner_drip_cap_decisions IS 'Per-(wave_attempt x ISP) cap-decision trace (§5.8/§10) — RANGE-partitioned on decided_at; the migration ships parent + DEFAULT only, month partitions are created by the xray_maintenance op relative to the deployment date (§10.6). INERT until the P6 emission (HOLD-CRITICAL D6): nothing writes here yet. Single writer = the orchestrator emission; no column renames without cross-vector sign-off (§0).';
			COMMENT ON COLUMN partner_drip_cap_decisions.decided_at IS 'Partition key; frozen ONCE at trace creation and shared by every row of the attempt, so capdec_attempt_isp_uniq still dedupes duplicate batches (§10.1).';
			COMMENT ON COLUMN partner_drip_cap_decisions.stage_vector IS 'Full ordered stage vector [{"stage":...,"cap":...}] — the authoritative record; a stage that deleted the ISP key records cap -1. JSON-serialized only in the writer goroutine (§10.3).';
			COMMENT ON COLUMN partner_drip_cap_decisions.binding_stage IS 'DERIVED convenience (first stage that set the final value); stage_vector is authoritative. Vocabulary = the §10.2 canonical stage list.';
			COMMENT ON COLUMN partner_drip_cap_decisions.campaign_id IS 'NULL is legitimate on no-campaign exits (intro-budget-exhausted, zero-claimed) — §10.1.';
			COMMENT ON COLUMN partner_drip_cap_decisions.organization_id IS 'Stamped at emission from po.cfg.OrganizationID; empty org or dataset at emission => the row is dropped + quarantine-counted, never NULL (§10.4).'`},
		{"dob_comments_cap_xray", `COMMENT ON TABLE partner_drip_cap_xray_daily IS 'Daily cap X-ray aggregate (§5.8b), written by the xray_daily pass from partner_drip_cap_decisions under its own run generation and scope kind. The portal reads THIS by default; raw decisions only on drill-down. dataset_id NOT NULL — dataset-less rows cannot exist (NOT NULL upstream at emission).'`},
		{"dob_comments_campaign_meta", `COMMENT ON TABLE partner_drip_campaign_meta IS 'Typed campaign-meta companion (§5.11/§7.0): dataset/brand/touch/org identity stamped per drip campaign. TABLE ships in the D2 schema wave (schema-before-binary); the stampPartnerAttributionOnCampaign WRITER is HOLD-CRITICAL (D3b, operator-gated). Until the writer ships every row is absent and the rollup uses the name-parse fallback + quarantine path; a missed stamp degrades to name-parse, never blocks the wave.'`},

		// =====================================================================
		// Aug 18 2026: partner-ingest raw-sample capture. HandlePostRecords
		// re-marshals every batch through the CLOSED ingestRecord struct
		// before S3, silently destroying unknown fields (the 2026-08-09
		// city/postal_code loss). This table keeps the FIRST record of a
		// batch as the partner's ORIGINAL bytes (capped 16 KiB) so contract
		// review can diff the actual payload against the struct. Writer:
		// captureRawSample (internal/api/partner_ingest_handlers.go),
		// best-effort + throttled to one row per dataset per 10 minutes.
		// New empty table + one index: trivially inside the 5s budget.
		// =====================================================================
		{"pi_create_raw_samples", `CREATE TABLE IF NOT EXISTS partner_ingest_raw_samples (
			batch_id UUID PRIMARY KEY,
			dataset_id UUID NOT NULL,
			sample TEXT NOT NULL,
			content_type TEXT,
			captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Backs the throttle's NOT EXISTS probe (dataset_id + captured_at
		// window) so the guard stays index-fast as samples accumulate.
		{"pi_idx_raw_samples_dataset_time", `CREATE INDEX IF NOT EXISTS idx_pi_raw_samples_dataset_time
			ON partner_ingest_raw_samples (dataset_id, captured_at DESC)`},
		// 2026-10-02 mk lanes (operator): trb/pmd/aad/hfc restart on mk.<apex> from
		// 3 addresses each of the clean 15.204.22/38 sets (their own 144.225.178 /
		// 16.217.96 blocks deliver 13-25% to yahoo). The pools MUST exist before
		// aug26_yahoo_set_ip_reassert below re-inserts the deleted 15.204.22/38 rows,
		// or those 12 rows are skipped (pool_id_val NULL) and vanish. pool_type is
		// CHECK-constrained (dedicated|shared|warmup). agents/jobs/mk_lanes.py.
		{"mk_lanes_ip_pools_20261002", `
INSERT INTO mailing_ip_pools (id, organization_id, name, description, pool_type, status, created_at, updated_at)
SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001'::uuid, v.name, 'mk lane ' || v.dom, 'dedicated', 'active', NOW(), NOW()
FROM (VALUES ('trbmk-yahoo-pool', 'mk.theretirementblog.com'), ('aadmk-yahoo-pool', 'mk.aadwd.com'),
             ('pmdmk-yahoo-pool', 'mk.paymydebit.com'), ('hfcmk-yahoo-pool', 'mk.hfcl.net'),
             ('hljmk-yahoo-pool', 'mk.homeloansbyjaime.com'), ('usfmk-yahoo-pool', 'mk.us-finance.com')) AS v(name, dom)
WHERE NOT EXISTS (SELECT 1 FROM mailing_ip_pools p WHERE p.name = v.name
                  AND p.organization_id = '00000000-0000-0000-0000-000000000001'::uuid)`},
		// 2026-08-26 PMTA yahoo-set migration (operator): 8 estate domains moved
		// off KumoMTA onto PMTA A/B. 2026-08-31 (operator): ONE domain per 15-IP
		// set — survivors trb/hlj/usf/pmd own all 15; bcc/htm/fth/yfb SIT. MUST run
		// LAST: phase19_delete_ovh_ips deletes the 15.204.22/38 ranges and the
		// phase12/charter-trim migrations revert the re-homed 144.225.178 rows
		// to ht/mh cold pools EVERY boot — this block re-asserts the yahoo-set
		// truth after them. Deliberate pauses survive (only cold/retired/
		// pending flip back to warmup); warmup_daily_limit is never clobbered
		// on existing rows so ladder cap raises stick. 2026-10-02: the 15.204.22/38
		// rows are deleted every boot, so their INSERT carries the operator's static
		// state (active, 10,000/IP, NO warmup_started_at): 'warmup' + a start date
		// put them back on the WarmupScheduler at 150/IP on every deploy.
		{"aug26_yahoo_set_ip_reassert", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
    server_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.121', 'mta-trb-yh1.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.122', 'mta-trb-yh2.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.123', 'mta-trb-yh3.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.124', 'mta-trb-yh4.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.125', 'mta-trb-yh5.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.126', 'mta-trb-yh6.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.127', 'mta-trb-yh7.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.56', 'mta-trb-yh8.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.57', 'mta-trb-yh9.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.58', 'mta-trb-yh10.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.59', 'mta-trb-yh11.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.60', 'mta-trb-yh12.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.61', 'mta-trb-yh13.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.62', 'mta-trb-yh14.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.63', 'mta-trb-yh15.mail.em.theretirementblog.com', 'trb-yahoo-pool', '15.204.101.125', '144.225.178.0/25'),
            ('15.204.22.176', 'mta-hljmk-yh1.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.177', 'mta-hljmk-yh2.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.178', 'mta-hljmk-yh3.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.179', 'mta-hljmk-yh4.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.180', 'mta-hljmk-yh5.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.181', 'mta-hljmk-yh6.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.182', 'mta-hljmk-yh7.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.183', 'mta-hljmk-yh8.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.184', 'mta-hljmk-yh9.mail.mk.homeloansbyjaime.com', 'hljmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.185', 'mta-aadmk-yh1.mail.mk.aadwd.com', 'aadmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.186', 'mta-aadmk-yh2.mail.mk.aadwd.com', 'aadmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.187', 'mta-aadmk-yh3.mail.mk.aadwd.com', 'aadmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.188', 'mta-trbmk-yh1.mail.mk.theretirementblog.com', 'trbmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.189', 'mta-trbmk-yh2.mail.mk.theretirementblog.com', 'trbmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.22.190', 'mta-trbmk-yh3.mail.mk.theretirementblog.com', 'trbmk-yahoo-pool', '15.204.101.125', '15.204.22.176/28'),
            ('15.204.38.168', 'mta-usfmk-yh9.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.169', 'mta-hfcmk-yh1.mail.mk.hfcl.net', 'hfcmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.170', 'mta-hfcmk-yh2.mail.mk.hfcl.net', 'hfcmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.171', 'mta-hfcmk-yh3.mail.mk.hfcl.net', 'hfcmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.172', 'mta-pmdmk-yh1.mail.mk.paymydebit.com', 'pmdmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.173', 'mta-pmdmk-yh2.mail.mk.paymydebit.com', 'pmdmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.174', 'mta-pmdmk-yh3.mail.mk.paymydebit.com', 'pmdmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.160', 'mta-usfmk-yh1.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.161', 'mta-usfmk-yh2.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.162', 'mta-usfmk-yh3.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.163', 'mta-usfmk-yh4.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.164', 'mta-usfmk-yh5.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.165', 'mta-usfmk-yh6.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.166', 'mta-usfmk-yh7.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('15.204.38.167', 'mta-usfmk-yh8.mail.mk.us-finance.com', 'usfmk-yahoo-pool', '15.204.107.107', '15.204.38.160/28'),
            ('144.225.178.181', 'mta-pmd-yh1.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.182', 'mta-pmd-yh2.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.183', 'mta-pmd-yh3.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.184', 'mta-pmd-yh4.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.224', 'mta-pmd-yh5.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.225', 'mta-pmd-yh6.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.226', 'mta-pmd-yh7.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.141', 'mta-pmd-yh8.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.159', 'mta-pmd-yh9.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.160', 'mta-pmd-yh10.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.161', 'mta-pmd-yh11.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.162', 'mta-pmd-yh12.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.163', 'mta-pmd-yh13.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.164', 'mta-pmd-yh14.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.180', 'mta-pmd-yh15.mail.em.paymydebit.com', 'pmd-yahoo-pool', '15.204.107.107', '144.225.178.128/25')
        ) AS t(ip_addr, hostname, pool_name, server_host, cidr)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name;
        SELECT id INTO server_id_val FROM mailing_pmta_servers WHERE host = rec.server_host;
        IF pool_id_val IS NOT NULL AND server_id_val IS NOT NULL THEN
            INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, status, pool_id, pmta_server_id,
                warmup_stage, warmup_day, warmup_daily_limit, warmup_started_at, hosting_provider, acquisition_type,
                cidr_block, rdns_verified, reputation_score, created_at, updated_at)
            VALUES (gen_random_uuid(), org_id, rec.ip_addr::inet, rec.hostname, 'active', pool_id_val, server_id_val,
                'warming', 1, 10000, NULL, 'ovh', 'provider', rec.cidr, false, 0.00, NOW(), NOW())
            ON CONFLICT (ip_address) DO UPDATE SET
                hostname = EXCLUDED.hostname,
                pool_id = EXCLUDED.pool_id,
                pmta_server_id = EXCLUDED.pmta_server_id,
                cidr_block = EXCLUDED.cidr_block,
                status = CASE WHEN mailing_ip_addresses.status IN ('cold','retired','pending')
                              THEN 'warmup' ELSE mailing_ip_addresses.status END,
                updated_at = NOW();
        END IF;
    END LOOP;
END $$`},

		// ── brand × ISP ban registry (REQ-083, 2026-09-01) ────────────────
		// Operator ruling 2026-08-30: WFY/RB/RRU/TOT/CP/LPL/YIH/CI must never
		// mail gmail (uniform 5.7.1 domain blocks). Enforcement moved out of
		// the nightly Python wave-cancel — which the PreDispatch rebind undid
		// every day, 3,416 gmail sends on 09-01 alone — and into
		// normalizePMTACampaignInput via internal/api/isp_bans.go.
		// brand_code values are the canonical internal/pkg/brandident codes
		// (warrantyforyou.com = 'wf', refinanceratesusa.com = 'rr', …), NOT
		// the board-name tokens (WFY/RRU): the planner resolves the code from
		// the sending domain through brand.Root + brandident.CodeForApex.
		// TWO ENTRIES ON PURPOSE — migrationSkipProbe classifies by leading
		// keyword, so a combined CREATE+INSERT would be probed as a CREATE and
		// the seed would silently never land. Both are O(1) inside the 5s
		// budget (8 rows). Rollback = DELETE the rows; the gate is data.
		{"create_mailing_isp_bans", `CREATE TABLE IF NOT EXISTS mailing_isp_bans (
			organization_id UUID NOT NULL,
			brand_code      TEXT NOT NULL,
			isp             TEXT NOT NULL,
			reason          TEXT NOT NULL DEFAULT '',
			banned_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			banned_by       TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (organization_id, brand_code, isp)
		)`},
		{"seed_gmail_bans_2026_08_30", `INSERT INTO mailing_isp_bans (organization_id, brand_code, isp, reason, banned_by)
			SELECT '00000000-0000-0000-0000-000000000001'::uuid, code, 'gmail', 'operator 2026-08-30 gmail ban', 'REQ-083'
			FROM unnest(ARRAY['wf','rb','rr','tt','cp','lp','yi','ci']) AS code
			ON CONFLICT (organization_id, brand_code, isp) DO NOTHING`},
	}

	// Lane agent modes (operator 2026-11-25: "It should be a database flag we can
	// set"): one editable shadow|live row per lane agent, GET/PUT
	// /api/mailing/agents/modes (internal/api/agent_modes.go). A brand-new tiny
	// table + an idempotent seed — O(1), fits the 5s slice (agent_mode_migrations.go).
	migrations = append(migrations, agentModeMigrations...)

	// Advertiser suppression (2026-11-26): the offer_suppression_gate mode row,
	// after the lane-mode table it needs. Its three tables are in
	// criticalSendPathDDL since 2026-11-27 (offer_suppression_migrations.go).
	migrations = append(migrations, offerSuppressionMigrations...)

	// REQ-118 Drip Supply Chain schema (§1). Appended rather than inlined so
	// the entries stay a package-level value a unit test can parse without a
	// database; ordering is unchanged (they run last, exactly as if they had
	// been typed at the end of the literal above).
	migrations = append(migrations, dripSupplyMigrations...)

	// Contract fulfillment (2026-09-09). Kept after dripSupplyMigrations so the
	// whole drip-supply schema stays contiguous and in dependency order.
	migrations = append(migrations, contractFulfillmentMigrations...)

	// Content Desk (2026-09-11): editorial pipeline schema — new content_*
	// tables only, nothing on the send path (content_desk_migrations.go).
	migrations = append(migrations, contentDeskMigrations...)

	// Agent policy revisions + decision record (2026-11-27, review D5/D6): new agent_policy_* / agent_decision* tables,
	// the plpgsql guard, the key registry seeded from api.AgentPolicyRegistry() — all O(1) (agent_policy_migrations.go).
	migrations = append(migrations, agentPolicyMigrations...)

	// ── Data Ingest dashboard (REQ 2026-09-20, U1) ──────────────────────────
	// Three ADD COLUMN IF NOT EXISTS on a SMALL table (partner_inbound_batches,
	// not partitioned, thousands of rows) + two brand-new empty tables. Every
	// statement is catalog-idempotent and O(1): nothing here rewrites a row, so
	// all five fit the 5s slice with room to spare. There is deliberately NO
	// backfill UPDATE — stamping supply_class on existing batches is the
	// Python job's work (agents/jobs/data_ingest_backfill.py), chunked and
	// ledgered, because a 5s migration slice is the wrong place for it and a
	// timeout there is silently absent forever.
	migrations = append(migrations, []struct {
		name string
		sql  string
	}{
		// The three supply-class columns on partner_inbound_batches live in
		// criticalSendPathDDL (di_batches_* there): the partner slicer's claim
		// SELECT reads them UNCONDITIONALLY (partner_slicer.go), so the worker
		// must never come up ahead of them, and that slice bounds the lock wait
		// (8s lock_timeout, 3 retries) — this slice has no lock_timeout of its
		// own, which is the 2026-08-20 barricade. The CHECK below is wrapped in
		// SET/RESET lock_timeout for the same reason (the aug20 idiom above):
		// ADD CONSTRAINT takes SHARE ROW EXCLUSIVE on a table the slicer and
		// the partner API write continuously.
		{"di_batches_lock_timeout", api.CampaignRequestLockTimeoutDDL},
		// partner_datasets.intake_paused(+_reason) live in criticalSendPathDDL
		// (dp_datasets_intake_paused* there) for the same reason; mirrored here
		// as a no-op safety so a boot that skipped the critical slice still
		// converges. IF NOT EXISTS => no-op after the first boot.
		{"dp_datasets_intake_paused_mirror", `ALTER TABLE partner_datasets ADD COLUMN IF NOT EXISTS intake_paused BOOLEAN NOT NULL DEFAULT FALSE`},
		{"dp_datasets_intake_paused_reason_mirror", `ALTER TABLE partner_datasets ADD COLUMN IF NOT EXISTS intake_paused_reason TEXT`},
		// The CHECK goes in via a DO block because ADD CONSTRAINT has no IF NOT
		// EXISTS: a bare ADD would fail on every boot after the first and burn a
		// permanent error line in the migration report. NOT VALID so the ALTER
		// takes no full-table scan — existing NULL/unstamped rows stay legal
		// until the backfill job stamps them, and NULL passes a CHECK anyway.
		{"di_batches_supply_class_check", `DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'partner_inbound_batches_supply_class_chk'
				  AND conrelid = 'partner_inbound_batches'::regclass
			) THEN
				ALTER TABLE partner_inbound_batches
					ADD CONSTRAINT partner_inbound_batches_supply_class_chk
					CHECK (supply_class IS NULL OR supply_class IN ('at_rest','dynamic','internal_transfer'))
					NOT VALID;
			END IF;
		END $$`},
		{"di_batches_lock_timeout_reset", api.CampaignRequestLockTimeoutResetDDL},
		// data_ingest_rollup is the SETTLED truth the dashboard's 30-day series
		// reads: one row per (day, class, dataset, transition, isp, source).
		// source = counters | reconcile | backfill, and the readers prefer them
		// in that order (reconcile > counters > backfill) — three sources can
		// coexist for one day, which is why source is in the primary key.
		// dataset_id NULL is the residual bucket (events with no dataset), so a
		// plain SUM(n) over a day is exact and the per-feed breakdown is the
		// same rows filtered to dataset_id IS NOT NULL.
		{"di_create_data_ingest_rollup", `CREATE TABLE IF NOT EXISTS data_ingest_rollup (
			day          DATE NOT NULL,
			supply_class TEXT NOT NULL,
			dataset_id   UUID,
			lane         TEXT,
			transition   TEXT NOT NULL,
			isp          TEXT NOT NULL,
			n            BIGINT NOT NULL,
			source       TEXT NOT NULL DEFAULT 'counters',
			computed_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`},
		// Uniqueness is an EXPRESSION UNIQUE INDEX, not a PRIMARY KEY:
		// Postgres rejects an expression inside a PK (a PK's columns must be
		// plain columns), and dataset_id is nullable — NULLs are distinct in a
		// unique index, so the COALESCE is what makes the residual row (no
		// dataset) collapse to ONE row per (day, class, transition, isp,
		// source) instead of one per re-run. POST /rollup's ON CONFLICT
		// repeats this expression verbatim so inference matches this index.
		{"di_uq_data_ingest_rollup", `CREATE UNIQUE INDEX IF NOT EXISTS uq_data_ingest_rollup
			ON data_ingest_rollup (day, supply_class, (COALESCE(dataset_id, '00000000-0000-0000-0000-000000000000'::uuid)), transition, isp, source)`},
		{"di_idx_data_ingest_rollup_day", `CREATE INDEX IF NOT EXISTS idx_data_ingest_rollup_day ON data_ingest_rollup (day, supply_class)`},
		{"di_idx_data_ingest_rollup_dataset", `CREATE INDEX IF NOT EXISTS idx_data_ingest_rollup_dataset ON data_ingest_rollup (dataset_id, day)`},
		// data_ingest_static_objects is the upload door's ledger: one row per
		// object from presign to loaded. s3_key is UNIQUE so a re-register of
		// the same object cannot mint a second batch. status:
		// uploading|object|registered|loaded|failed.
		{"di_create_data_ingest_static_objects", `CREATE TABLE IF NOT EXISTS data_ingest_static_objects (
			id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			organization_id UUID NOT NULL,
			s3_bucket       TEXT NOT NULL,
			s3_key          TEXT NOT NULL UNIQUE,
			sha256          TEXT,
			bytes           BIGINT,
			content_type    TEXT,
			source          TEXT NOT NULL,
			dataset_id      UUID,
			declared        JSONB NOT NULL DEFAULT '{}'::jsonb,
			uploaded_by     TEXT,
			uploaded_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			registered_at   TIMESTAMPTZ,
			batch_id        UUID,
			status          TEXT NOT NULL DEFAULT 'uploading'
		)`},
		{"di_idx_static_objects_org_status", `CREATE INDEX IF NOT EXISTS idx_di_static_objects_org_status ON data_ingest_static_objects (organization_id, status, uploaded_at DESC)`},
		// data_pipeline_daily is the New Data Pipeline screen's storage (Data
		// Center → Pipeline; POST/GET /api/mailing/data-pipeline/*,
		// internal/api/data_pipeline_daily_handlers.go). One row per (org, Denver
		// day, lane, isp, stage, source, sending_domain); '' = not broken out.
		// Not data_ingest_rollup: that table has no org or sending-domain column.
		// The PK (org_id, day, …) is the only index the summary read needs.
		{"dp_create_data_pipeline_daily", `CREATE TABLE IF NOT EXISTS data_pipeline_daily (
			org_id         UUID NOT NULL,
			day            DATE NOT NULL,
			lane           TEXT NOT NULL,
			isp            TEXT NOT NULL,
			stage          TEXT NOT NULL,
			source         TEXT NOT NULL DEFAULT '',
			sending_domain TEXT NOT NULL DEFAULT '',
			n              BIGINT NOT NULL,
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (org_id, day, lane, isp, stage, source, sending_domain)
		)`},
		// data_pipeline_agent_log: the pipeline agent's append-only log
		// (POST/GET /api/mailing/data-pipeline/agent,
		// internal/api/data_pipeline_agent.go). kind = check|decision|repair|
		// learned|alert|report, status = ok|warn|fail (validated in Go). The
		// index is built on an empty table here, so it fits the 5s budget.
		{"dp_create_data_pipeline_agent_log", `CREATE TABLE IF NOT EXISTS data_pipeline_agent_log (
			id     BIGSERIAL PRIMARY KEY,
			org_id UUID NOT NULL,
			at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			kind   TEXT NOT NULL,
			status TEXT NOT NULL,
			isp    TEXT NOT NULL DEFAULT '',
			title  TEXT NOT NULL,
			body   JSONB NOT NULL DEFAULT '{}'::jsonb
		)`},
		{"dp_idx_data_pipeline_agent_log_org_at", `CREATE INDEX IF NOT EXISTS idx_dp_agent_log_org_at ON data_pipeline_agent_log (org_id, at DESC)`},
		// LAST on purpose — see nxWaveIPRepointSQL.
		{"nx_wave_ip_repoint_20260918_final_pass", nxWaveIPRepointSQL},
	}...)

	// Use a dedicated connection with a short statement timeout so heavy
	// backfills fail fast (~5s) instead of holding up startup for 30s each.
	conn, connErr := db.Conn(context.Background())
	if connErr != nil {
		log.Printf("[StartupMigration] failed to get dedicated connection: %v — using pool", connErr)
	}
	execSQL := func(sql string) error {
		if conn != nil {
			_, err := conn.ExecContext(context.Background(), sql)
			if err != nil {
				// A timed-out/cancelled statement can leave the dedicated connection in a
				// failed state, silently erroring every LATER migration on the same boot
				// (this is what blocked the org-rename migration). Drop it; subsequent
				// statements fall back to the pool below with a per-statement timeout.
				conn.Close()
				conn = nil
			}
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Pool fallback: carry the startup-migration marker (nxPoolKeepFnSQL) in a tx —
		// except statements that cannot run inside one.
		if u := strings.ToUpper(sql); strings.Contains(u, "CONCURRENTLY") || strings.Contains(u, "VACUUM") {
			_, err := db.ExecContext(ctx, sql)
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, startupMigrationMarkerLocal); err == nil {
			_, err = tx.ExecContext(ctx, sql)
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		return tx.Commit()
	}
	if conn != nil {
		defer conn.Close()
		execSQL("SET statement_timeout = '5s'")
		execSQL(startupMigrationMarker)
	}

	var ok, fail, skip, alreadyApplied int
	// REQ-092: the outcome of this slice is published on /health.migrations.
	// Before that it lived only in CloudWatch, which is how 41 entries failed
	// on every boot for weeks unnoticed.
	migStart := time.Now()
	failedNames := []string{}
	noteFailure := func(name string) {
		if len(failedNames) < 60 { // migrationsFailedNamesCap in internal/api
			failedNames = append(failedNames, name)
		}
	}
	for _, m := range migrations {
		// Catalog probe: skip recognized idempotent DDL whose effect already
		// exists, so a boot does not replay hundreds of lock-taking no-ops
		// against hot tables (the 2026-06-10 brownout mechanism). Probe
		// errors fail open into normal execution. See migration_skip.go.
		if migrationSkipProbe(db, m.sql) {
			alreadyApplied++
			continue
		}
		if err := execSQL(m.sql); err != nil {
			errStr := err.Error()
			if strings.Contains(errStr, "statement timeout") {
				log.Printf("[StartupMigration] %s: TIMEOUT (skipped — will retry next boot)", m.name)
				skip++
				noteFailure(m.name + " (timeout)")
			} else {
				log.Printf("[StartupMigration] %s: ERROR %v", m.name, err)
				fail++
				noteFailure(m.name)
			}
		} else {
			ok++
		}
	}
	log.Printf("[StartupMigration] Complete: %d OK, %d errors, %d timeouts, %d skipped (already applied)", ok, fail, skip, alreadyApplied)
	publishMigrationsStatus(api.MigrationsStatus{
		Ran:         true,
		OK:          ok,
		Skipped:     alreadyApplied,
		Timeout:     skip,
		Failed:      fail,
		FailedNames: failedNames,
		DurationMS:  time.Since(migStart).Milliseconds(),
	})

	// Diagnostic: check for invalid indexes (can happen if CREATE INDEX CONCURRENTLY fails mid-way)
	var invalidCount int
	db.QueryRow(`SELECT COUNT(*) FROM pg_class c JOIN pg_index i ON c.oid = i.indexrelid WHERE NOT i.indisvalid`).Scan(&invalidCount)
	if invalidCount > 0 {
		log.Printf("[StartupMigration] WARNING: %d invalid indexes detected — run REINDEX on affected tables", invalidCount)
	}

	// Diagnostic: log pool assignments for OVH IPs to verify routing
	poolRows, poolErr := db.Query(`
		SELECT ip.ip_address::text, ip.hostname, pool.name as pool_name, ip.status, COALESCE(ip.warmup_daily_limit, 0)
		FROM mailing_ip_addresses ip
		JOIN mailing_ip_pools pool ON pool.id = ip.pool_id
		WHERE ip.ip_address::text LIKE '15.204.22.%' OR ip.ip_address::text LIKE '15.204.38.%' OR ip.ip_address::text LIKE '144.225.178.%'
		ORDER BY ip.ip_address`)
	if poolErr == nil {
		defer poolRows.Close()
		log.Println("[PoolDiag] === OVH IP Pool Assignments ===")
		for poolRows.Next() {
			var ipAddr, hostname, poolName, status string
			var warmupLimit int
			if err := poolRows.Scan(&ipAddr, &hostname, &poolName, &status, &warmupLimit); err == nil {
				log.Printf("[PoolDiag] %s → pool=%s vmta=%s status=%s limit=%d", ipAddr, poolName, vmtaShort(hostname), status, warmupLimit)
			}
		}
	}
	// Also log sending profile routing
	profRows, profErr := db.Query(`
		SELECT name, sending_domain, COALESCE(ip_pool, ''), COALESCE(pool_prefix, ''), status
		FROM mailing_sending_profiles WHERE vendor_type = 'pmta' AND status = 'active'
		ORDER BY sending_domain`)
	if profErr == nil {
		defer profRows.Close()
		log.Println("[PoolDiag] === PMTA Sending Profile Routing ===")
		for profRows.Next() {
			var name, domain, ipPool, poolPrefix, status string
			if err := profRows.Scan(&name, &domain, &ipPool, &poolPrefix, &status); err == nil {
				log.Printf("[PoolDiag] profile=%s domain=%s ip_pool=%s pool_prefix='%s' status=%s", name, domain, ipPool, poolPrefix, status)
			}
		}
	}

	// One-time bulk suppression import: besmed attacker bounces (59,155 emails)
	var besmedCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM mailing_global_suppressions WHERE source = 'pmta_attack_besmed_20260312'`).Scan(&besmedCount); err == nil && besmedCount == 0 {
		log.Println("[StartupMigration] Importing besmed attacker bounce suppressions (59,155 emails)...")
		if _, err := db.Exec(besmedSuppressionSQL); err != nil {
			log.Printf("[StartupMigration] besmed_suppression_import: ERROR %v", err)
		} else {
			log.Println("[StartupMigration] besmed_suppression_import: OK")
		}
	} else if besmedCount > 0 {
		log.Printf("[StartupMigration] besmed_suppression_import: already loaded (%d entries)", besmedCount)
	}

	// One-time segment-build-ledger backfill (companion to the
	// create_segment_build_ledger migration in the slice above).
	//
	// CRITICAL ordering: the Go-side emptiness probe runs FIRST, and the
	// INSERT..SELECT only executes when the ledger has ZERO rows.
	// mailing_segment_members is enormous, and the GROUP BY aggregate is a
	// full scan — ON CONFLICT DO NOTHING alone would still PAY that scan on
	// every boot of every ECS task before discarding the rows. The EXISTS
	// probe is an index-only point read, so all routine boots skip the scan
	// entirely; only the very first boot after this table ships (or a manual
	// TRUNCATE for a re-seed) runs the aggregate once.
	var ledgerSeeded bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM mailing_segment_build_ledger LIMIT 1)`).Scan(&ledgerSeeded); err != nil {
		log.Printf("[StartupMigration] segment_build_ledger_backfill: probe error %v (skipping backfill)", err)
	} else if ledgerSeeded {
		log.Println("[StartupMigration] segment_build_ledger_backfill: already seeded")
	} else {
		// The one-time GROUP BY scan will exceed the 5s migration timeout —
		// run it on a dedicated connection with a 10-minute statement_timeout
		// (same pattern as idx_mcq_dead_letter_recent below).
		ledgerCtx, ledgerCancel := context.WithTimeout(context.Background(), 15*time.Minute)
		if ledgerConn, ledgerConnErr := db.Conn(ledgerCtx); ledgerConnErr == nil {
			if _, err := ledgerConn.ExecContext(ledgerCtx, "SET statement_timeout = '600000'"); err != nil {
				log.Printf("[StartupMigration] segment_build_ledger_backfill: SET timeout failed: %v", err)
			}
			if _, err := ledgerConn.ExecContext(ledgerCtx, `INSERT INTO mailing_segment_build_ledger
					(segment_id, subscriber_count, last_built_at, build_source, last_build_status)
				SELECT segment_id, COUNT(*), NOW(), 'backfill', 'ok'
				FROM mailing_segment_members
				GROUP BY segment_id
				ON CONFLICT (segment_id) DO NOTHING`); err != nil {
				log.Printf("[StartupMigration] segment_build_ledger_backfill: ERROR %v (ledger still empty — will retry next boot)", err)
			} else {
				log.Println("[StartupMigration] segment_build_ledger_backfill: OK")
			}
			ledgerConn.Close()
		} else {
			log.Printf("[StartupMigration] segment_build_ledger_backfill: db.Conn failed: %v", ledgerConnErr)
		}
		ledgerCancel()
	}

	// Outbox dead-letter listing index. mailing_campaign_queue is
	// partitioned and >>1M rows; CREATE INDEX timed out at the pool
	// default (~30s), so we run it on a dedicated connection with a
	// 10-minute statement_timeout AND use CONCURRENTLY so we don't
	// take an AccessExclusiveLock on every partition during the build.
	// CONCURRENTLY cannot run inside a transaction (sql.DB autocommit
	// each Exec is one statement, so this is fine — but it does need
	// a fresh Conn so the SET applies). IF NOT EXISTS makes it a fast
	// no-op on subsequent boots once built.
	//
	// Index shape matches HandleOutboxDeadLetter exactly: ORDER BY
	// COALESCE(last_attempt_at, created_at) DESC, WHERE status IN
	// ('dead_letter','dead_letter_strict'). Query becomes index-only
	// scan with LIMIT pushed down.
	idxCtx, idxCancel := context.WithTimeout(context.Background(), 15*time.Minute)
	if idxConn, idxConnErr := db.Conn(idxCtx); idxConnErr == nil {
		defer idxConn.Close()
		if _, err := idxConn.ExecContext(idxCtx, "SET statement_timeout = '600000'"); err != nil {
			log.Printf("[StartupMigration] idx_mcq_dead_letter_recent: SET timeout failed: %v", err)
		}
		if _, err := idxConn.ExecContext(idxCtx, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcq_dead_letter_recent ON mailing_campaign_queue (COALESCE(last_attempt_at, created_at) DESC) WHERE status IN ('dead_letter','dead_letter_strict')`); err != nil {
			log.Printf("[StartupMigration] idx_mcq_dead_letter_recent: ERROR %v", err)
		} else {
			log.Println("[StartupMigration] idx_mcq_dead_letter_recent: OK")
		}
	} else {
		log.Printf("[StartupMigration] idx_mcq_dead_letter_recent: db.Conn failed: %v", idxConnErr)
	}
	idxCancel()

	// Cleanup indexes for terminal queue purge and pmta_acct_raw retention/backfill.
	cleanupIdxCtx, cleanupIdxCancel := context.WithTimeout(context.Background(), 15*time.Minute)
	if cleanupConn, cleanupConnErr := db.Conn(cleanupIdxCtx); cleanupConnErr == nil {
		defer cleanupConn.Close()
		cleanupIndexes := []struct {
			name string
			sql  string
		}{
			{
				"idx_mcq_terminal_cleanup",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcq_terminal_cleanup
				 ON mailing_campaign_queue (status, (COALESCE(updated_at, created_at)), id)
				 WHERE status IN ('accepted', 'cancelled', 'failed', 'dead_letter', 'dead_letter_strict')`,
			},
			{
				"idx_pmta_acct_raw_processed_retention",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pmta_acct_raw_processed_retention
				 ON pmta_acct_raw (processed, received_at, id)
				 WHERE processed = TRUE`,
			},
			{
				"idx_pmta_acct_raw_unprocessed",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pmta_acct_raw_unprocessed
				 ON pmta_acct_raw (processed, received_at, id)
				 WHERE processed = FALSE`,
			},
			{
				// Covering index for EngineSignalsArchiver.findUnarchivedBuckets:
				// makes the per-day `SELECT DISTINCT isp WHERE recorded_at IN [day)`
				// an index-only scan (isp was previously heap-fetched, which
				// timed out under load and wedged the archiver for ~2 months).
				// Also accelerates the bucket DELETE's inner id lookup.
				"idx_engine_signals_recorded_isp",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_engine_signals_recorded_isp
				 ON mailing_engine_signals (recorded_at, isp)`,
			},
			{
				// PartnerDripOrchestrator welcome path. resolvePerISPCaps
				// (GROUP BY isp_family) and claimRecordsByISPCaps
				// (PARTITION BY isp_family ORDER BY ingested_at) both filter
				// (vertical, status='ready') but rank/group by isp_family.
				// The existing idx_pcq_status_ready (vertical, status,
				// ingested_at) does NOT carry isp_family, so these queries
				// heap-fetch isp_family for every ready row — which times out
				// under RDS IO pressure and silently zeroes every tick
				// (the "partner drip behind schedule" incident, 2026-06-07).
				// Including isp_family in the partial index makes both
				// index-only. ingested_at last preserves the oldest-first ORDER.
				"idx_pcq_ready_isp",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_ready_isp
				 ON partner_clean_queue (vertical, isp_family, ingested_at)
				 WHERE status = 'ready'`,
			},
			{
				// PartnerDripOrchestrator follow-up path. Mirrors the welcome
				// index for claimFollowupRecordsByISPCaps, which partitions the
				// due 'mailed' set by isp_family ORDER BY next_touch_at and
				// filters (vertical, touch_count, next_touch_at<=NOW(),
				// engaged_at IS NULL, terminal_reason IS NULL). Keeps the
				// isp-partitioned follow-up claim index-only under the same load.
				"idx_pcq_followup_isp",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pcq_followup_isp
				 ON partner_clean_queue (vertical, touch_count, isp_family, next_touch_at)
				 WHERE status = 'mailed' AND engaged_at IS NULL AND terminal_reason IS NULL`,
			},
			{
				// Per-ISP queue breakdown for the dispatcher / wave planner.
				// mailing_campaign_queue is partitioned and >>1M rows, so a
				// plain CREATE INDEX takes an AccessExclusiveLock on every
				// partition and blocks ALL sends for the duration of the build
				// (this happened during the 2026-06-07 outbox-zombie incident:
				// the non-concurrent build wedged behind an orphaned UPDATE and
				// froze the send path). Built CONCURRENTLY here on the dedicated
				// 10-min-timeout connection so a rebuild (new env, dropped index)
				// never freezes sending again. IF NOT EXISTS makes it a no-op
				// once present.
				"idx_campaign_queue_recipient_isp",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaign_queue_recipient_isp
				 ON mailing_campaign_queue (campaign_id, recipient_isp, status)
				 WHERE recipient_isp IS NOT NULL`,
			},
			{
				// Supports DataCleanupWorker.slimAcceptedQueueHTML's victim
				// SELECT and StorageGuard.checkQueueHTML's count. Partial on the
				// exact predicate (accepted rows that still carry HTML), so it
				// points straight at un-slimmed rows and shrinks to empty once
				// the backlog (5.5M rows flagged 2026-06-07) is drained —
				// keeping both the slim batches and the 5-min monitor count
				// index-only/instant instead of scanning the full accepted set.
				"idx_mcq_accepted_html",
				`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_mcq_accepted_html
				 ON mailing_campaign_queue (id)
				 WHERE status = 'accepted' AND html_content IS NOT NULL`,
			},
		}
		if _, err := cleanupConn.ExecContext(cleanupIdxCtx, "SET statement_timeout = '600000'"); err != nil {
			log.Printf("[StartupMigration] cleanup indexes: SET timeout failed: %v", err)
		}
		for _, idx := range cleanupIndexes {
			if _, err := cleanupConn.ExecContext(cleanupIdxCtx, idx.sql); err != nil {
				log.Printf("[StartupMigration] %s: ERROR %v", idx.name, err)
			} else {
				log.Printf("[StartupMigration] %s: OK", idx.name)
			}
		}
	} else {
		log.Printf("[StartupMigration] cleanup indexes: db.Conn failed: %v", cleanupConnErr)
	}
	cleanupIdxCancel()

	// ---------------------------------------------------------------------
	// partner_clean_queue uniqueness — dedup + UNIQUE(vertical, email_md5).
	//
	// partner_clean_queue had NO uniqueness guarantee (only the PK on id).
	// The slicer's `INSERT ... ON CONFLICT DO NOTHING` (partner_slicer.go)
	// has no arbiter index, so it never actually deduped: re-uploads of the
	// same address AND slice-reprocessing after a bulk-insert statement
	// timeout (the 2026-06-09 RDS-IO-saturation incident) both produced
	// duplicate rows. Duplicate 'ready' rows get claimed independently by
	// the orchestrator → the same person is mailed twice in a lane.
	//
	// A UNIQUE index on (vertical, email_md5) — the orchestrator's natural
	// processing grain (one send per person per lane) — fixes this two ways:
	//   1. It becomes the arbiter for the slicer's existing ON CONFLICT DO
	//      NOTHING, so re-uploads and slice retries are silently deduped.
	//   2. It hard-prevents double-mailing the same address within a vertical.
	//
	// Build sequence (one-time; guarded so it's a no-op once the VALID index
	// exists):
	//   a. If a VALID unique index already exists → skip everything.
	//   b. Drop any INVALID leftover from a prior failed CONCURRENTLY build.
	//   c. Table-wide dedup keeping the most-progressed status per
	//      (vertical, email_md5): mailed > claimed > ready > eo_in_flight >
	//      pending_eo > suppressed_eo, then oldest ingested_at, then id.
	//      Keeping 'mailed' first guarantees we never delete an already-sent
	//      row (so nothing re-mails) and collapses double-'ready' to one.
	//   d. CREATE UNIQUE INDEX CONCURRENTLY (cannot run in a txn; the
	//      dedicated autocommit Conn handles that). If a live slicer insert
	//      races a new dup into the gap between (c) and (d) the build fails
	//      and leaves an invalid index — step (b) drops it and the next boot
	//      retries. Once the slicer's ON CONFLICT has this arbiter, no new
	//      dups can form and the build succeeds for good.
	//
	// Dedicated connection, 25-min statement_timeout (the table-wide dedup
	// DELETE can be heavy on the first boot; it shrinks to zero work after).
	// ---------------------------------------------------------------------
	pcqUniqCtx, pcqUniqCancel := context.WithTimeout(context.Background(), 30*time.Minute)
	if pcqConn, pcqConnErr := db.Conn(pcqUniqCtx); pcqConnErr == nil {
		var validUniq bool
		_ = pcqConn.QueryRowContext(pcqUniqCtx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_class c
				JOIN pg_index i ON i.indexrelid = c.oid
				WHERE c.relname = 'uq_pcq_vertical_email_md5'
				  AND i.indisvalid AND i.indisunique
			)`).Scan(&validUniq)
		if validUniq {
			log.Println("[StartupMigration] uq_pcq_vertical_email_md5: valid index present — skipping dedup")
		} else {
			if _, err := pcqConn.ExecContext(pcqUniqCtx, "SET statement_timeout = '1500000'"); err != nil { // 25 min
				log.Printf("[StartupMigration] uq_pcq_vertical_email_md5: SET timeout failed: %v", err)
			}
			// (b) drop any invalid leftover from a prior failed CONCURRENTLY build.
			if _, err := pcqConn.ExecContext(pcqUniqCtx, `DROP INDEX IF EXISTS uq_pcq_vertical_email_md5`); err != nil {
				log.Printf("[StartupMigration] uq_pcq_vertical_email_md5: drop-invalid failed: %v", err)
			}
			// (c) table-wide dedup, keeping the most-progressed row per (vertical, email_md5).
			dedupStart := time.Now()
			res, derr := pcqConn.ExecContext(pcqUniqCtx, `
				DELETE FROM partner_clean_queue q
				USING (
					SELECT id, row_number() OVER (
						PARTITION BY vertical, email_md5
						ORDER BY CASE status
							WHEN 'mailed'        THEN 1
							WHEN 'claimed'       THEN 2
							WHEN 'ready'         THEN 3
							WHEN 'eo_in_flight'  THEN 4
							WHEN 'pending_eo'    THEN 5
							WHEN 'suppressed_eo' THEN 6
							ELSE 7 END,
							ingested_at ASC, id ASC
					) AS rn
					FROM partner_clean_queue
				) d
				WHERE q.id = d.id AND d.rn > 1`)
			if derr != nil {
				log.Printf("[StartupMigration] pcq_dedup_vertical_email_md5: ERROR %v (took %s) — deferring unique index to next boot", derr, time.Since(dedupStart))
			} else {
				n, _ := res.RowsAffected()
				log.Printf("[StartupMigration] pcq_dedup_vertical_email_md5: removed %d duplicate rows (took %s)", n, time.Since(dedupStart))
				// (d) build the unique index CONCURRENTLY.
				idxStart := time.Now()
				if _, ierr := pcqConn.ExecContext(pcqUniqCtx, `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_pcq_vertical_email_md5 ON partner_clean_queue (vertical, email_md5)`); ierr != nil {
					log.Printf("[StartupMigration] uq_pcq_vertical_email_md5: ERROR %v (took %s) — will retry next boot", ierr, time.Since(idxStart))
				} else {
					log.Printf("[StartupMigration] uq_pcq_vertical_email_md5: OK (took %s)", time.Since(idxStart))
				}
			}
		}
		pcqConn.Close()
	} else {
		log.Printf("[StartupMigration] uq_pcq_vertical_email_md5: db.Conn failed: %v", pcqConnErr)
	}
	pcqUniqCancel()

	// ---------------------------------------------------------------------
	// P2a — backfill recipient_domain on the last 7 days of 'opened' and
	// 'clicked' rows. Before tracking/consumer.go was fixed (commit
	// 7dfa4c3 / 2026-04-28), the SQS consumer wrote these rows without
	// populating recipient_domain, forcing per-ISP analytics to
	// reconstruct the bucket via a join-back to mailing_subscribers and
	// silently bucketing orphaned rows into 'other'. This pass reconciles
	// the recent history so the post-fix diagnostic (P4) operates on
	// clean data.
	//
	// Sized in production at ~403k rows over 7 days. The main migration
	// loop runs at statement_timeout=5s so we use a dedicated connection
	// here with a 15-minute timeout, mirroring idx_mcq_dead_letter_recent
	// above. The UPDATE is idempotent (recipient_domain IS NULL) so
	// subsequent boots do effectively zero work.
	//
	// The 30-day extension (backfill_open_recipient_domain_v1_w2) only
	// ships once P4 confirms the fix solves the issue.
	// ---------------------------------------------------------------------
	bfCtx, bfCancel := context.WithTimeout(context.Background(), 15*time.Minute)
	if bfConn, bfConnErr := db.Conn(bfCtx); bfConnErr == nil {
		if _, err := bfConn.ExecContext(bfCtx, "SET statement_timeout = '600000'"); err != nil {
			log.Printf("[StartupMigration] backfill_open_recipient_domain_v1_w1: SET timeout failed: %v", err)
		}
		bfStart := time.Now()
		res, err := bfConn.ExecContext(bfCtx, `
			UPDATE mailing_tracking_events te
			SET recipient_domain = LOWER(SPLIT_PART(s.email, '@', 2))
			FROM mailing_subscribers s
			WHERE te.subscriber_id = s.id
			  AND te.event_type IN ('opened', 'clicked')
			  AND te.recipient_domain IS NULL
			  AND te.event_at >= NOW() - INTERVAL '7 days'
		`)
		if err != nil {
			log.Printf("[StartupMigration] backfill_open_recipient_domain_v1_w1: ERROR %v (took %s)", err, time.Since(bfStart))
		} else {
			n, _ := res.RowsAffected()
			log.Printf("[StartupMigration] backfill_open_recipient_domain_v1_w1: OK rows=%d (took %s)", n, time.Since(bfStart))
		}
		bfConn.Close()
	} else {
		log.Printf("[StartupMigration] backfill_open_recipient_domain_v1_w1: db.Conn failed: %v", bfConnErr)
	}
	bfCancel()

	// idx_campaign_queue_recipient_isp is now built CONCURRENTLY in the
	// cleanupIndexes block above (dedicated connection, 10-min timeout). It
	// previously ran here as a plain non-concurrent CREATE INDEX, which takes
	// an AccessExclusiveLock on every mailing_campaign_queue partition and
	// blocks all sends for the build duration — a latent send-blocking hazard
	// (see the 2026-06-07 outbox-zombie incident). Do not reintroduce a
	// non-concurrent build of this index here.

	// IP pool preferences for ops-controlled isolation (must be in startup migrations
	// because DB_ADMIN_URL is not set in production ECS so runAdminMigrations is skipped)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS mailing_ip_pool_preferences (
		pool_id UUID REFERENCES mailing_ip_pools(id),
		preferred_ip_id UUID REFERENCES mailing_ip_addresses(id),
		standby_ip_id UUID REFERENCES mailing_ip_addresses(id),
		isolation_mode VARCHAR(20) DEFAULT 'normal' CHECK (isolation_mode IN ('normal', 'strict')),
		reason TEXT,
		set_by TEXT DEFAULT 'manual',
		set_at TIMESTAMPTZ DEFAULT NOW(),
		PRIMARY KEY (pool_id)
	)`); err != nil {
		log.Printf("[StartupMigration] create_ip_pool_preferences: ERROR %v", err)
	} else {
		log.Println("[StartupMigration] create_ip_pool_preferences: OK")
	}

	// Add isolation_mode column to mailing_ip_pools
	if _, err := db.Exec(`ALTER TABLE mailing_ip_pools ADD COLUMN IF NOT EXISTS isolation_mode VARCHAR(20) DEFAULT 'normal'`); err != nil {
		log.Printf("[StartupMigration] add_pool_isolation_mode: ERROR %v", err)
	}

	// Add retry_after column to queue tables for strict-pool backoff scheduling.
	// Guarded: a bare ADD COLUMN IF NOT EXISTS on a hot table still queues for
	// ACCESS EXCLUSIVE even when the column exists, and a queued AE blocks every
	// later lock request on that table (08-20, 09-05, 09-06, 09-09 barricades).
	addColumnIfMissing(db, "mailing_campaign_queue", "retry_after",
		`ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS retry_after TIMESTAMPTZ`)
	addColumnIfMissing(db, "mailing_campaign_queue_v2", "retry_after",
		`ALTER TABLE IF EXISTS mailing_campaign_queue_v2 ADD COLUMN IF NOT EXISTS retry_after TIMESTAMPTZ`)

	// ---------------------------------------------------------------------
	// content_locked: gate fingerprint-diversification mutations for strict
	// advertisers who require the approved creative go out byte-faithful.
	// When true on a campaign row, EnqueuePMTAWave skips mutateSubjectLine
	// and mutateHTMLHash (honeypot injection remains on).
	// Offer-level flag seeds campaign default; TruGreen is seeded = TRUE.
	// ---------------------------------------------------------------------
	// Guarded (see addColumnIfMissing): on 2026-09-09 this exact statement — a
	// guaranteed no-op, the column has existed since 2026-08-20 — queued 2m28s
	// behind a CPM-planner query and barricaded 147 sessions, 122 of them
	// tracking-event inserts, at deploy time. Fourth occurrence.
	addColumnIfMissing(db, "mailing_campaigns", "content_locked",
		`ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS content_locked BOOLEAN NOT NULL DEFAULT FALSE`)
	addColumnIfMissing(db, "mailing_offers", "content_locked",
		`ALTER TABLE mailing_offers ADD COLUMN IF NOT EXISTS content_locked BOOLEAN NOT NULL DEFAULT FALSE`)

	// ---------------------------------------------------------------------
	// late_alert_sent_at: dedup column for the CampaignHealthMonitor's
	// lateness-SMS pager (internal/worker/campaign_health_monitor.go →
	// checkLateCampaigns). Stamped only after a successful SMS; suppresses
	// repeat alerts within alerting.campaign_lateness.realert_after_hours.
	// ---------------------------------------------------------------------
	// REQ-094 (2026-09-01): probe-guarded. This statement lives OUTSIDE the
	// migration slice, so it never got the catalog fast path — and on a hot
	// mailing_campaigns a no-op ADD COLUMN still queues for ACCESS EXCLUSIVE
	// and dies at the statement timeout. It was the last surviving
	// "[StartupMigration] … ERROR" line of the Sep 1 boot
	// (19:00:18Z, `canceling statement due to statement timeout`) even though
	// the column has been present in prod all along.
	const lateAlertSentAtDDL = `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS late_alert_sent_at TIMESTAMPTZ`
	if migrationSkipProbe(db, lateAlertSentAtDDL) {
		log.Println("[StartupMigration] add_campaigns_late_alert_sent_at: skipped (already applied)")
	} else if _, err := db.Exec(lateAlertSentAtDDL); err != nil {
		log.Printf("[StartupMigration] add_campaigns_late_alert_sent_at: ERROR %v", err)
	} else {
		log.Println("[StartupMigration] add_campaigns_late_alert_sent_at: OK")
	}
	// Seed TruGreen offer(s) as content_locked. Idempotent: sets flag only
	// when not already true. Matches on brand_name or name containing "trugreen".
	if res, err := db.Exec(`UPDATE mailing_offers
		SET content_locked = TRUE, updated_at = NOW()
		WHERE content_locked = FALSE
		  AND (brand_name ILIKE '%trugreen%' OR name ILIKE '%trugreen%')`); err != nil {
		log.Printf("[StartupMigration] seed_trugreen_content_locked: ERROR %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[StartupMigration] seed_trugreen_content_locked: OK (%d offers locked)", n)
	} else {
		log.Println("[StartupMigration] seed_trugreen_content_locked: OK (no change)")
	}

	// ---------------------------------------------------------------------
	// Vendor-batch import framework (durable, multi-vendor).
	//
	// Every external-vendor subscriber batch (WestCapital Jan 2026, future
	// LendingTree / SoFi / etc.) lands on a single org-wide master list
	// "Verified External Imports - Master". Per-batch separation is via
	// tags (batch:<vendor>_<batch>), source_detail, and custom_fields.
	// The vendor_batch_audit table is the append-only ledger keyed on
	// (organization_id, vendor, batch_key); load/suppress/rollback scripts
	// all read and stamp it so any batch is reversible.
	//
	// Docs: docs/VENDOR_BATCH_IMPORT.md
	// Framework scripts: scripts/import/prepare_vendor_verified.py,
	//                    load_vendor_verified.py,
	//                    suppress_vendor_unverified.py,
	//                    rollback_vendor_batch.py
	// Planner integration: pmta_campaign_planner.go hybrid path honours
	//                      send_priority+inclusion_segments BEFORE SDS when
	//                      use_master_selection=true, so a batch's segment
	//                      is drained first then master-list fills any
	//                      remaining ISP quota.
	// ---------------------------------------------------------------------
	// 2026-09-11: these ran as raw db.Exec on every boot — no catalog probe, no
	// lock_timeout. The no-op ALTER queued ACCESS EXCLUSIVE behind one long
	// reader for 6+ minutes and barricaded 100+ sessions incl. SES ingest (the
	// 2026-08-20 mechanism). Skip when applied; otherwise fail fast on the lock.
	for _, st := range subscribersTagsDDL {
		if migrationSkipProbe(db, st.sql) {
			continue
		}
		if err := execHotTableDDL(db, st.sql); err != nil {
			log.Printf("[StartupMigration] %s: DEFERRED (%v) — retried next boot", st.name, err)
		} else {
			log.Printf("[StartupMigration] %s: OK", st.name)
		}
	}

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS mailing_vendor_batch_audit (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
		organization_id UUID NOT NULL,
		vendor TEXT NOT NULL,
		batch_key TEXT NOT NULL,
		datatype TEXT,
		config_snapshot JSONB NOT NULL DEFAULT '{}'::jsonb,
		verified_count INTEGER NOT NULL DEFAULT 0,
		merged_count INTEGER NOT NULL DEFAULT 0,
		inserted_count INTEGER NOT NULL DEFAULT 0,
		suppressed_count INTEGER NOT NULL DEFAULT 0,
		segment_id UUID,
		list_id UUID,
		imported_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		rolled_back_at TIMESTAMPTZ,
		rollback_reason TEXT,
		notes TEXT,
		CONSTRAINT uq_vendor_batch_audit UNIQUE (organization_id, vendor, batch_key)
	)`); err != nil {
		log.Printf("[StartupMigration] create_vendor_batch_audit: ERROR %v", err)
	} else {
		log.Println("[StartupMigration] create_vendor_batch_audit: OK")
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_vendor_batch_audit_vendor ON mailing_vendor_batch_audit (vendor, batch_key)`); err != nil {
		log.Printf("[StartupMigration] idx_vendor_batch_audit_vendor: ERROR %v", err)
	} else {
		log.Println("[StartupMigration] idx_vendor_batch_audit_vendor: OK")
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_vendor_batch_audit_live ON mailing_vendor_batch_audit (organization_id, imported_at DESC) WHERE rolled_back_at IS NULL`); err != nil {
		log.Printf("[StartupMigration] idx_vendor_batch_audit_live: ERROR %v", err)
	} else {
		log.Println("[StartupMigration] idx_vendor_batch_audit_live: OK")
	}

	// Seed the single org-wide master list row. All vendor batches accumulate
	// into this list. Per-batch separation happens via tags. Idempotent across
	// boots; never duplicates per organization.
	if res, err := db.Exec(`
		INSERT INTO mailing_lists (organization_id, name, description, status, opt_in_type, created_at, updated_at)
		SELECT id, 'Verified External Imports - Master',
			'Org-wide master list for Email Oversight-verified external-vendor imports. All vendor batches accumulate into this list; per-batch separation is via tags (batch:<vendor>_<batch>), source_detail, and custom_fields.provenance. Segments targeting tag batch:<vendor>_<batch> surface each cohort. See docs/VENDOR_BATCH_IMPORT.md.',
			'active', 'single', NOW(), NOW()
		FROM organizations
		WHERE NOT EXISTS (
			SELECT 1 FROM mailing_lists
			WHERE name = 'Verified External Imports - Master' AND organization_id = organizations.id
		)
	`); err != nil {
		log.Printf("[StartupMigration] seed_verified_imports_master_list: ERROR %v", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[StartupMigration] seed_verified_imports_master_list: OK (%d lists created)", n)
	} else {
		log.Println("[StartupMigration] seed_verified_imports_master_list: OK (no change)")
	}

	// Warn about active PMTA profiles missing an api_endpoint — these
	// will fall through to SMTP-only mode, which risks DMARC rejection.
	rows, err := db.Query(`
		SELECT name, smtp_host, api_endpoint FROM mailing_sending_profiles
		WHERE vendor_type = 'pmta' AND status = 'active'
		  AND (api_endpoint IS NULL OR api_endpoint = '')
	`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var pName string
			var pHost, pAPI sql.NullString
			if err := rows.Scan(&pName, &pHost, &pAPI); err == nil {
				log.Printf("[StartupMigration] WARNING: active PMTA profile '%s' (smtp_host=%s) has no api_endpoint — SMTP-only mode is a DMARC risk",
					pName, pHost.String)
			}
		}
	}
}

// runAdminMigrations connects with the RDS master user to run DDL that the
// regular ignite user cannot (table ownership issues). Uses DB_ADMIN_URL env
// var; skips silently if not set.
func runAdminMigrations() {
	adminURL := os.Getenv("DB_ADMIN_URL")
	if adminURL == "" {
		return
	}

	if !strings.Contains(adminURL, "connect_timeout") {
		sep := "?"
		if strings.Contains(adminURL, "?") {
			sep = "&"
		}
		adminURL += sep + "connect_timeout=10"
	}

	adminDB, err := sql.Open("postgres", adminURL)
	if err != nil {
		log.Printf("[AdminMigration] connect error: %v", err)
		return
	}
	defer adminDB.Close()

	adminDB.SetMaxOpenConns(2)
	adminDB.SetConnMaxLifetime(30 * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := adminDB.PingContext(ctx); err != nil {
		log.Printf("[AdminMigration] ping error (skipping): %v", err)
		return
	}

	ddlStatements := []struct {
		name string
		sql  string
	}{
		{"add_sending_domain", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS sending_domain VARCHAR(255)`},
		{"add_sending_ip", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS sending_ip VARCHAR(45)`},
		{"idx_sending_domain", `CREATE INDEX IF NOT EXISTS idx_tracking_sending_domain ON mailing_tracking_events(sending_domain)`},
		{"idx_sending_ip", `CREATE INDEX IF NOT EXISTS idx_tracking_sending_ip ON mailing_tracking_events(sending_ip)`},
		{"grant_tracking_to_ignite", `GRANT ALL ON TABLE mailing_tracking_events TO ignite`},
		{"grant_campaigns_to_ignite", `GRANT ALL ON TABLE mailing_campaigns TO ignite`},
		{"add_pmta_config", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS pmta_config JSONB DEFAULT '{}'::jsonb`},
		{"add_isp_quotas_admin", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS isp_quotas JSONB DEFAULT '{}'`},
		{"add_execution_mode_admin", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS execution_mode TEXT DEFAULT 'standard'`},
		{"add_queued_count_admin", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS queued_count INTEGER DEFAULT 0`},
		{"add_hard_bounce_count_admin", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS hard_bounce_count INTEGER DEFAULT 0`},
		{"add_soft_bounce_count_admin", `ALTER TABLE mailing_campaigns ADD COLUMN IF NOT EXISTS soft_bounce_count INTEGER DEFAULT 0`},
		{"create_pmta_draft_index", `CREATE INDEX IF NOT EXISTS idx_mailing_campaigns_pmta_drafts ON mailing_campaigns (organization_id, updated_at DESC) WHERE status = 'draft' AND execution_mode = 'pmta_isp_wave'`},
		{"backfill_sending_domain", `
			UPDATE mailing_tracking_events t
			SET sending_domain = LOWER(SPLIT_PART(c.from_email, '@', 2))
			FROM mailing_campaigns c
			WHERE t.campaign_id = c.id
			  AND (t.sending_domain IS NULL OR t.sending_domain = '')
			  AND c.from_email IS NOT NULL
			  AND c.from_email LIKE '%@%'
		`},
		{"create_auto_fill_sending_domain_fn", `
			CREATE OR REPLACE FUNCTION auto_fill_sending_domain()
			RETURNS TRIGGER AS $$
			BEGIN
			  IF (NEW.sending_domain IS NULL OR NEW.sending_domain = '') AND NEW.campaign_id IS NOT NULL THEN
			    SELECT LOWER(SPLIT_PART(c.from_email, '@', 2))
			    INTO NEW.sending_domain
			    FROM mailing_campaigns c
			    WHERE c.id = NEW.campaign_id
			      AND c.from_email IS NOT NULL AND c.from_email LIKE '%@%';
			  END IF;
			  RETURN NEW;
			END;
			$$ LANGUAGE plpgsql
		`},
		{"create_auto_fill_trigger", `
			DO $$ BEGIN
			  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_auto_fill_sending_domain') THEN
			    CREATE TRIGGER trg_auto_fill_sending_domain
			    BEFORE INSERT ON mailing_tracking_events
			    FOR EACH ROW EXECUTE FUNCTION auto_fill_sending_domain();
			  END IF;
			END $$
		`},
		{"add_recipient_domain", `ALTER TABLE mailing_tracking_events ADD COLUMN IF NOT EXISTS recipient_domain VARCHAR(255)`},
		{"idx_recipient_domain", `CREATE INDEX IF NOT EXISTS idx_tracking_recipient_domain ON mailing_tracking_events(recipient_domain)`},
		{"backfill_recipient_domain_from_subscribers", `
			UPDATE mailing_tracking_events t
			SET recipient_domain = LOWER(SPLIT_PART(s.email, '@', 2))
			FROM mailing_subscribers s
			WHERE t.subscriber_id = s.id
			  AND (t.recipient_domain IS NULL OR t.recipient_domain = '')
			  AND s.email LIKE '%@%'
		`},
		{"enable_pg_trgm", `CREATE EXTENSION IF NOT EXISTS pg_trgm`},
		{"idx_tracking_link_url_trgm_noop", `SELECT 1`},
		{"grant_tracking_events_all", `GRANT ALL ON TABLE mailing_tracking_events TO ignite`},
		{"grant_all_mailing_tables", `
			DO $$ DECLARE r record;
			BEGIN
				FOR r IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'mailing_%'
				LOOP
					EXECUTE format('ALTER TABLE %I OWNER TO ignite', r.tablename);
					EXECUTE format('GRANT ALL ON TABLE %I TO ignite', r.tablename);
				END LOOP;
				FOR r IN SELECT sequence_name FROM information_schema.sequences WHERE sequence_schema = 'public' AND sequence_name LIKE 'mailing_%'
				LOOP
					EXECUTE format('ALTER SEQUENCE %I OWNER TO ignite', r.sequence_name);
					EXECUTE format('GRANT ALL ON SEQUENCE %I TO ignite', r.sequence_name);
				END LOOP;
			END $$
		`},
		{"add_queue_updated_at", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ DEFAULT NOW()`},
		{"add_queue_locked_at_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS locked_at TIMESTAMPTZ`},
		{"add_queue_worker_id_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS worker_id VARCHAR(100)`},
		{"add_queue_isp_plan_id_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS isp_plan_id UUID`},
		{"add_queue_wave_id_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS wave_id UUID`},
		{"add_queue_recipient_isp_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS recipient_isp VARCHAR(50)`},
		{"add_queue_selection_rank_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS selection_rank INTEGER`},
		{"add_queue_audience_source_type_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS audience_source_type VARCHAR(30)`},
		{"add_queue_audience_source_id_admin", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS audience_source_id UUID`},
		{"create_queue_wave_indexes_admin", `
			CREATE INDEX IF NOT EXISTS idx_queue_wave_id ON mailing_campaign_queue(wave_id);
			CREATE INDEX IF NOT EXISTS idx_queue_campaign_wave_schedule ON mailing_campaign_queue(campaign_id, wave_id, scheduled_at)
		`},
		{"cold_storage_176", `UPDATE mailing_ip_addresses SET status = 'cold', warmup_stage = 'paused', reputation_score = 0, updated_at = NOW() WHERE ip_address = '15.204.22.176'`},
		{"seed_warmup_ip_180", `DO $$
		DECLARE
			org_id UUID := '00000000-0000-0000-0000-000000000001';
			wp_id UUID;
		BEGIN
			SELECT id INTO wp_id FROM mailing_ip_pools WHERE organization_id = org_id AND name = 'warmup-pool';
			IF wp_id IS NOT NULL THEN
				INSERT INTO mailing_ip_addresses (organization_id, ip_address, hostname, pool_id, acquisition_type, hosting_provider, cidr_block, status, warmup_stage, warmup_day, warmup_daily_limit, rdns_verified, reputation_score)
				VALUES (org_id, '15.204.22.180', 'mta5.mail.projectjarvis.io', wp_id, 'purchased', 'OVH', '15.204.22.176/28', 'warmup', 'warming', 1, 200, true, 50.0)
				ON CONFLICT DO NOTHING;
			END IF;
		END $$`},

		{"fix_profiles_to_warmup_pool", `UPDATE mailing_sending_profiles SET ip_pool = 'warmup-pool', updated_at = NOW() WHERE vendor_type = 'pmta' AND ip_pool != 'warmup-pool' AND organization_id = '00000000-0000-0000-0000-000000000001'`},

		{"fix_cold_176_ensure", `UPDATE mailing_ip_addresses SET status = 'cold', warmup_stage = 'paused', reputation_score = 0, updated_at = NOW() WHERE ip_address = '15.204.22.176' AND status != 'cold'`},
		{"bump_warmup_limits_day4", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 1500 WHERE ip_address IN ('15.204.22.177','15.204.22.178','15.204.22.179','15.204.22.180') AND warmup_daily_limit < 1500`},
		{"bump_warmup_limits_day4b", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000 WHERE status IN ('active','warmup') AND warmup_daily_limit < 5000`},
		{"bump_warmup_limits_null", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000 WHERE status IN ('active','warmup') AND warmup_daily_limit IS NULL`},
		{"force_warmup_5000_all", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 5000 WHERE warmup_daily_limit != 5000 OR warmup_daily_limit IS NULL`},
		{"nuke_warmup_limits_v2", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 10000`},
		{"nuke_warmup_log_today", `DELETE FROM mailing_ip_warmup_log WHERE date = CURRENT_DATE`},
		{"nuke_mta1_cold", `UPDATE mailing_ip_addresses SET status = 'cold' WHERE hostname LIKE 'mta1%.mail.projectjarvis.io' OR ip_address::text LIKE '15.204.22.176%'`},

		{"idx_queue_recipient_isp", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_campaign_queue_recipient_isp ON mailing_campaign_queue (campaign_id, recipient_isp, status) WHERE recipient_isp IS NOT NULL`},
		{"idx_queue_campaign_status_queued", `CREATE INDEX IF NOT EXISTS idx_queue_campaign_status_scheduled ON mailing_campaign_queue (campaign_id, status, scheduled_at) WHERE status = 'queued'`},

		{"fix_warmup_ips_177_179_pool", `DO $$
		DECLARE
			org_id UUID := '00000000-0000-0000-0000-000000000001';
			wp_id UUID;
		BEGIN
			SELECT id INTO wp_id FROM mailing_ip_pools WHERE organization_id = org_id AND name = 'warmup-pool';
			IF wp_id IS NOT NULL THEN
				UPDATE mailing_ip_addresses SET pool_id = wp_id, updated_at = NOW()
				WHERE ip_address IN ('15.204.22.177', '15.204.22.178', '15.204.22.179', '15.204.22.180')
				  AND organization_id = org_id
				  AND pool_id != wp_id;
			END IF;
		END $$`},

		// =====================================================================
		// Phase 6 Overrides: Re-establish ISP-aware state after legacy fixes
		// The migrations above (fix_profiles_to_warmup_pool, nuke_warmup_limits_v2,
		// fix_warmup_ips_177_179_pool) predate Phase 6 and undo its changes.
		// These overrides run last to ensure Phase 6 state is authoritative.
		// =====================================================================

		// 2026-05-30: added NOT LIKE 'ses-relay%' guard on the em.discountblog.com
		// branch. Without this, the SES-relay profile's ip_pool='ses-relay-a' was
		// being clobbered to 'db-gmail-pool' on every boot, which broke the bare-pool
		// routing path (see internal/api/mailing_sending.go "bare VMTA pool" branch).
		// The other em.* domains do not yet have SES-relay profiles, so left as-is.
		{"phase6_final_ip_pool_profiles", `DO $$
BEGIN
    UPDATE mailing_sending_profiles SET ip_pool = 'db-gmail-pool' WHERE sending_domain = 'em.discountblog.com' AND vendor_type = 'pmta' AND ip_pool != 'db-gmail-pool' AND COALESCE(ip_pool,'') NOT LIKE 'ses-relay%';
    UPDATE mailing_sending_profiles SET ip_pool = 'qf-gmail-pool' WHERE sending_domain = 'em.quizfiesta.com' AND vendor_type = 'pmta' AND ip_pool != 'qf-gmail-pool';
    UPDATE mailing_sending_profiles SET ip_pool = 'ht-gmail-pool' WHERE sending_domain = 'em.historythinking.com' AND vendor_type = 'pmta' AND ip_pool != 'ht-gmail-pool';
    UPDATE mailing_sending_profiles SET ip_pool = 'mh-gmail-pool' WHERE sending_domain = 'em.myownhealth.net' AND vendor_type = 'pmta' AND ip_pool != 'mh-gmail-pool';
END $$`},

		// 2026-05-30: added NOT LIKE 'ses-relay%' guard on the em.discountblog.com
		// branch. This was THE smoking-gun reseed that clobbered the SES-relay
		// profile's pool_prefix='' back to 'db' on every boot — silently flipping
		// 50k-recipient SES-relay campaigns onto the warm OVH pool.
		{"phase6_final_pool_prefix", `DO $$
BEGIN
    UPDATE mailing_sending_profiles SET pool_prefix = 'db' WHERE sending_domain = 'em.discountblog.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'db') AND COALESCE(ip_pool,'') NOT LIKE 'ses-relay%';
    UPDATE mailing_sending_profiles SET pool_prefix = 'qf' WHERE sending_domain = 'em.quizfiesta.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'qf');
    UPDATE mailing_sending_profiles SET pool_prefix = 'ht' WHERE sending_domain = 'em.historythinking.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'ht');
    UPDATE mailing_sending_profiles SET pool_prefix = 'mh' WHERE sending_domain = 'em.myownhealth.net' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'mh');
END $$`},

		// m.* SES relay profiles share the same PMTA server and pool
		// infrastructure as their em.* counterparts but were missed by
		// the original Phase 6 overrides — they still had ip_pool =
		// 'warmup-pool' (now empty) and no pool_prefix.
		{"phase6_final_ip_pool_m_profiles", `DO $$
BEGIN
    UPDATE mailing_sending_profiles SET ip_pool = 'db-gmail-pool' WHERE sending_domain = 'm.discountblog.com' AND vendor_type = 'pmta' AND ip_pool != 'db-gmail-pool';
    UPDATE mailing_sending_profiles SET ip_pool = 'qf-gmail-pool' WHERE sending_domain = 'm.quizfiesta.com' AND vendor_type = 'pmta' AND ip_pool != 'qf-gmail-pool';
    UPDATE mailing_sending_profiles SET ip_pool = 'ht-gmail-pool' WHERE sending_domain = 'm.historythinking.com' AND vendor_type = 'pmta' AND ip_pool != 'ht-gmail-pool';
    UPDATE mailing_sending_profiles SET ip_pool = 'mh-gmail-pool' WHERE sending_domain = 'm.myownhealth.net' AND vendor_type = 'pmta' AND ip_pool != 'mh-gmail-pool';
END $$`},

		{"phase6_final_pool_prefix_m", `DO $$
BEGIN
    UPDATE mailing_sending_profiles SET pool_prefix = 'db' WHERE sending_domain = 'm.discountblog.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'db');
    UPDATE mailing_sending_profiles SET pool_prefix = 'qf' WHERE sending_domain = 'm.quizfiesta.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'qf');
    UPDATE mailing_sending_profiles SET pool_prefix = 'ht' WHERE sending_domain = 'm.historythinking.com' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'ht');
    UPDATE mailing_sending_profiles SET pool_prefix = 'mh' WHERE sending_domain = 'm.myownhealth.net' AND vendor_type = 'pmta' AND (pool_prefix IS NULL OR pool_prefix != 'mh');
END $$`},

		{"phase6_final_25_warmup_limits", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 50 WHERE cidr_block IN ('144.225.178.0/25', '144.225.178.128/25') AND status = 'warmup' AND warmup_daily_limit != 50`},

		{"phase6_final_28_reassign", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('15.204.22.177', 'db-gmail-pool'),
            ('15.204.22.178', 'db-yahoo-pool'),
            ('15.204.22.179', 'qf-gmail-pool'),
            ('15.204.22.180', 'qf-yahoo-pool'),
            ('15.204.22.181', 'db-msft-pool'),
            ('15.204.22.182', 'qf-msft-pool'),
            ('15.204.22.183', 'db-apple-pool'),
            ('15.204.22.184', 'qf-apple-pool'),
            ('15.204.22.185', 'db-comcast-pool'),
            ('15.204.22.186', 'qf-comcast-pool'),
            ('15.204.22.187', 'db-att-pool'),
            ('15.204.22.188', 'qf-att-pool'),
            ('15.204.22.189', 'db-cox-pool'),
            ('15.204.22.190', 'qf-charter-pool'),
            ('15.204.22.191', 'db-general-pool')
        ) AS t(ip_addr, pool_name)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
            WHERE ip_address = rec.ip_addr::inet AND pool_id != pool_id_val;
        END IF;
    END LOOP;
END $$`},

		{"phase6_final_176_paused", `UPDATE mailing_ip_addresses SET status = 'paused', updated_at = NOW() WHERE ip_address = '15.204.22.176'::inet AND status NOT IN ('paused')`},

		// ========================================================================
		// Phase 7: Shared pools for test campaigns
		// ========================================================================

		// 7.1: Create shared-a pool on Server A (15 /28 OVH IPs)
		{"phase7_pool_shared_a", `INSERT INTO mailing_ip_pools (organization_id, name, description, pool_type, status, created_at, updated_at)
			VALUES ('00000000-0000-0000-0000-000000000001', 'shared-a', 'Shared /28 OVH IPs on Server A (15.204.22.177-.191)', 'shared', 'active', NOW(), NOW())
			ON CONFLICT (organization_id, name) DO NOTHING`},

		// 7.2: Create shared-b pool on Server B (16 new OVH IPs)
		{"phase7_pool_shared_b", `INSERT INTO mailing_ip_pools (organization_id, name, description, pool_type, status, created_at, updated_at)
			VALUES ('00000000-0000-0000-0000-000000000001', 'shared-b', 'Shared /28 OVH IPs on Server B (15.204.38.160-.175)', 'shared', 'active', NOW(), NOW())
			ON CONFLICT (organization_id, name) DO NOTHING`},

		// 7.3: Move Server A /28 IPs to shared-a pool and update hostnames to mta-a-shrd naming
		{"phase7_move_ips_to_shared_a", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
    rec RECORD;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'shared-a' AND organization_id = org_id;
    IF pool_id_val IS NULL THEN RAISE NOTICE 'shared-a pool not found'; RETURN; END IF;

    FOR rec IN
        SELECT * FROM (VALUES
            ('15.204.22.177', 'mta-a-shrd1.mail.em.discountblog.com'),
            ('15.204.22.178', 'mta-a-shrd2.mail.em.discountblog.com'),
            ('15.204.22.179', 'mta-a-shrd3.mail.em.discountblog.com'),
            ('15.204.22.180', 'mta-a-shrd4.mail.em.discountblog.com'),
            ('15.204.22.181', 'mta-a-shrd5.mail.em.discountblog.com'),
            ('15.204.22.182', 'mta-a-shrd6.mail.em.discountblog.com'),
            ('15.204.22.183', 'mta-a-shrd7.mail.em.discountblog.com'),
            ('15.204.22.184', 'mta-a-shrd8.mail.em.discountblog.com'),
            ('15.204.22.185', 'mta-a-shrd9.mail.em.quizfiesta.com'),
            ('15.204.22.186', 'mta-a-shrd10.mail.em.quizfiesta.com'),
            ('15.204.22.187', 'mta-a-shrd11.mail.em.quizfiesta.com'),
            ('15.204.22.188', 'mta-a-shrd12.mail.em.quizfiesta.com'),
            ('15.204.22.189', 'mta-a-shrd13.mail.em.quizfiesta.com'),
            ('15.204.22.190', 'mta-a-shrd14.mail.em.quizfiesta.com'),
            ('15.204.22.191', 'mta-a-shrd15.mail.em.quizfiesta.com')
        ) AS t(ip_addr, new_hostname)
    LOOP
        UPDATE mailing_ip_addresses
        SET pool_id = pool_id_val, hostname = rec.new_hostname, updated_at = NOW()
        WHERE ip_address = rec.ip_addr::inet;
    END LOOP;
END $$`},

		// 7.4: Seed Server B /28 IPs into shared-b pool
		{"phase7_seed_shared_b_ips", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
    server_id_val UUID;
    i INT;
    ip_text TEXT;
    hostname_val TEXT;
    shrd_num INT;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'shared-b' AND organization_id = org_id;
    SELECT id INTO server_id_val FROM mailing_pmta_servers WHERE host = '15.204.107.107';
    IF pool_id_val IS NULL OR server_id_val IS NULL THEN RAISE NOTICE 'shared-b pool or server B not found'; RETURN; END IF;

    FOR i IN 0..15 LOOP
        ip_text := '15.204.38.' || (160 + i);
        shrd_num := i + 1;
        IF shrd_num <= 8 THEN
            hostname_val := 'mta-b-shrd' || shrd_num || '.mail.em.historythinking.com';
        ELSE
            hostname_val := 'mta-b-shrd' || shrd_num || '.mail.em.myownhealth.net';
        END IF;

        INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, status, pool_id, pmta_server_id,
            warmup_stage, warmup_day, warmup_daily_limit, warmup_started_at, hosting_provider, acquisition_type,
            cidr_block, rdns_verified, reputation_score, created_at, updated_at)
        VALUES (gen_random_uuid(), org_id, ip_text::inet, hostname_val, 'warmup', pool_id_val, server_id_val,
            'warming', 1, 10000, NOW(), 'OVH', 'purchased', '15.204.38.160/28', false, 50.0, NOW(), NOW())
        ON CONFLICT (ip_address) DO UPDATE SET
            pool_id = pool_id_val, pmta_server_id = server_id_val, hostname = hostname_val,
            warmup_started_at = COALESCE(mailing_ip_addresses.warmup_started_at, NOW()), updated_at = NOW();
    END LOOP;
END $$`},

		// 7.5: Create test sending profiles for shared pools
		{"phase7_profile_test_db_shared", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Test DB Shared', 'pmta', 'DiscountBlog', 'hello@em.discountblog.com', 'reply@em.discountblog.com',
				'em.discountblog.com', '15.204.101.125', 587, 'http://15.204.101.125:19099', 'trk.em.discountblog.com',
				3200, 25000, 'shared-a', '', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE name = 'Test DB Shared')`},

		{"phase7_profile_test_qf_shared", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Test QF Shared', 'pmta', 'QuizFiesta', 'hello@em.quizfiesta.com', 'reply@em.quizfiesta.com',
				'em.quizfiesta.com', '15.204.101.125', 587, 'http://15.204.101.125:19099', 'trk.em.quizfiesta.com',
				3200, 25000, 'shared-a', '', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE name = 'Test QF Shared')`},

		{"phase7_profile_test_ht_shared", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Test HT Shared', 'pmta', 'History Thinking', 'hello@em.historythinking.com', 'reply@em.historythinking.com',
				'em.historythinking.com', '15.204.107.107', 587, 'http://15.204.107.107:19099', 'trk.em.historythinking.com',
				3200, 25000, 'shared-b', '', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE name = 'Test HT Shared')`},

		{"phase7_profile_test_mh_shared", `INSERT INTO mailing_sending_profiles
			(id, organization_id, name, vendor_type, from_name, from_email, reply_email,
			 sending_domain, smtp_host, smtp_port, api_endpoint, tracking_domain,
			 hourly_limit, daily_limit, ip_pool, pool_prefix, status, is_default, created_at, updated_at)
			SELECT gen_random_uuid(), '00000000-0000-0000-0000-000000000001',
				'Test MH Shared', 'pmta', 'My Own Health', 'hello@em.myownhealth.net', 'reply@em.myownhealth.net',
				'em.myownhealth.net', '15.204.107.107', 587, 'http://15.204.107.107:19099', 'trk.em.myownhealth.net',
				3200, 25000, 'shared-b', '', 'active', false, NOW(), NOW()
			WHERE NOT EXISTS (SELECT 1 FROM mailing_sending_profiles WHERE name = 'Test MH Shared')`},

		// 7.6: (superseded by phase 8 in runStartupMigrations — kept as no-ops)

		// =====================================================================
		// Phase 8: Switch to ISP-dedicated pools (IPXO IPs)
		// IPXO PTR/FCrDNS now fully working. Route each domain through its
		// own ISP-specific pools on the correct PMTA server.
		// =====================================================================
		// 2026-05-30: added NOT LIKE 'ses-relay%' guard (duplicate of
		// phase8_startup_route_db — both reseed the same fields). Same
		// root cause as phase6 — see comment there.
		{"phase8_route_db_dedicated", `UPDATE mailing_sending_profiles SET pool_prefix = 'db', smtp_host = '15.204.101.125', api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE sending_domain = 'em.discountblog.com' AND vendor_type = 'pmta' AND status = 'active' AND COALESCE(ip_pool,'') NOT LIKE 'ses-relay%'`},
		{"phase8_route_qf_dedicated", `UPDATE mailing_sending_profiles SET pool_prefix = 'qf', smtp_host = '15.204.101.125', api_endpoint = 'http://15.204.101.125:19099', updated_at = NOW() WHERE sending_domain = 'em.quizfiesta.com' AND vendor_type = 'pmta' AND status = 'active'`},
		{"phase8_route_ht_dedicated", `UPDATE mailing_sending_profiles SET pool_prefix = 'ht', smtp_host = '15.204.107.107', api_endpoint = 'http://15.204.107.107:19099', updated_at = NOW() WHERE sending_domain = 'em.historythinking.com' AND vendor_type = 'pmta' AND status = 'active'`},
		{"phase8_route_mh_dedicated", `UPDATE mailing_sending_profiles SET pool_prefix = 'mh', smtp_host = '15.204.107.107', api_endpoint = 'http://15.204.107.107:19099', updated_at = NOW() WHERE sending_domain = 'em.myownhealth.net' AND vendor_type = 'pmta' AND status = 'active'`},
		// 2026-05-30 — Defense in depth: force pool_prefix = '' on every
		// SES-relay profile, regardless of migration order or future
		// regressions. The SaaS routing layer treats pool_prefix='' +
		// ip_pool='ses-relay-a' as the trigger to stamp
		// X-Virtual-MTA: ses-relay-a on PMTA injects (see
		// internal/api/mailing_sending.go and internal/worker/esp_profile.go,
		// "bare-pool fallback"). If pool_prefix is non-empty the SaaS builds
		// per-ISP VMTA pool names like db-gmail-pool and routes via the warm
		// OVH IPs, silently bypassing the SES relay <virtual-mta-pool>.
		// This idempotent reseed runs every boot and is a no-op once the
		// state is correct (the `pool_prefix IS DISTINCT FROM ''` guard
		// prevents row-touch churn).
		{"phase8_ses_relay_clear_pool_prefix", `UPDATE mailing_sending_profiles SET pool_prefix = '', updated_at = NOW() WHERE vendor_type = 'pmta' AND status = 'active' AND COALESCE(ip_pool,'') LIKE 'ses-relay%' AND COALESCE(pool_prefix,'') IS DISTINCT FROM ''`},
		{"phase8_ipxo_warmup_1000", `UPDATE mailing_ip_addresses SET warmup_daily_limit = 1000, updated_at = NOW() WHERE cidr_block IN ('144.225.178.0/25', '144.225.178.128/25') AND warmup_daily_limit < 1000`},

		// =====================================================================
		// Phase 10: Yahoo pool swap — OVH IPs become Yahoo-dedicated,
		// IPXO Yahoo IPs redistribute to other ISP pools, shared pools retired.
		// Rationale: OVH IPs have better Yahoo reputation (TSS04 only),
		// while IPXO IPs hit permanent TSS09 blocks on Yahoo.
		// =====================================================================

		{"phase10_deactivate_shared_pools", `UPDATE mailing_ip_pools SET status = 'inactive', updated_at = NOW() WHERE name IN ('shared-a', 'shared-b') AND status = 'active'`},

		{"phase10_ovh_to_db_yahoo", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'db-yahoo-pool' AND organization_id = org_id;
    IF pool_id_val IS NOT NULL THEN
        UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
        WHERE ip_address IN ('15.204.22.177'::inet, '15.204.22.178'::inet, '15.204.22.179'::inet, '15.204.22.180'::inet,
                             '15.204.22.181'::inet, '15.204.22.182'::inet, '15.204.22.183'::inet, '15.204.22.184'::inet)
          AND pool_id != pool_id_val;
    END IF;
END $$`},

		{"phase10_ovh_to_qf_yahoo", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'qf-yahoo-pool' AND organization_id = org_id;
    IF pool_id_val IS NOT NULL THEN
        UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
        WHERE ip_address IN ('15.204.22.185'::inet, '15.204.22.186'::inet, '15.204.22.187'::inet, '15.204.22.188'::inet,
                             '15.204.22.189'::inet, '15.204.22.190'::inet, '15.204.22.191'::inet)
          AND pool_id != pool_id_val;
    END IF;
END $$`},

		{"phase10_ovh_to_ht_yahoo", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'ht-yahoo-pool' AND organization_id = org_id;
    IF pool_id_val IS NOT NULL THEN
        UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
        WHERE ip_address IN ('15.204.38.160'::inet, '15.204.38.161'::inet, '15.204.38.162'::inet, '15.204.38.163'::inet,
                             '15.204.38.164'::inet, '15.204.38.165'::inet, '15.204.38.166'::inet, '15.204.38.167'::inet)
          AND pool_id != pool_id_val;
    END IF;
END $$`},

		{"phase10_ovh_to_mh_yahoo", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    pool_id_val UUID;
BEGIN
    SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = 'mh-yahoo-pool' AND organization_id = org_id;
    IF pool_id_val IS NOT NULL THEN
        UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
        WHERE ip_address IN ('15.204.38.168'::inet, '15.204.38.169'::inet, '15.204.38.170'::inet, '15.204.38.171'::inet,
                             '15.204.38.172'::inet, '15.204.38.173'::inet, '15.204.38.174'::inet, '15.204.38.175'::inet)
          AND pool_id != pool_id_val;
    END IF;
END $$`},

		{"phase10_ipxo_yh_redistribute", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            -- Server A: DB IPXO Yahoo IPs → other ISP pools
            ('144.225.178.7',   'db-gmail-pool'),
            ('144.225.178.8',   'db-msft-pool'),
            ('144.225.178.9',   'db-apple-pool'),
            ('144.225.178.10',  'db-comcast-pool'),
            ('144.225.178.11',  'db-att-pool'),
            ('144.225.178.12',  'db-cox-pool'),
            -- .13 reserved for db-yahoo-pool (Phase 14)
            -- Server A: QF IPXO Yahoo IPs → other ISP pools
            ('144.225.178.71',  'qf-gmail-pool'),
            ('144.225.178.72',  'qf-msft-pool'),
            ('144.225.178.73',  'qf-apple-pool'),
            ('144.225.178.74',  'qf-comcast-pool'),
            ('144.225.178.75',  'qf-att-pool'),
            ('144.225.178.76',  'qf-cox-pool'),
            -- .77 reserved for qf-yahoo-pool (Phase 14)
            -- Server B: HT IPXO Yahoo IPs → other ISP pools
            ('144.225.178.136', 'ht-gmail-pool'),
            ('144.225.178.137', 'ht-msft-pool'),
            ('144.225.178.138', 'ht-apple-pool'),
            ('144.225.178.139', 'ht-comcast-pool'),
            ('144.225.178.140', 'ht-att-pool'),
            ('144.225.178.141', 'ht-cox-pool'),
            ('144.225.178.142', 'ht-charter-pool'),
            -- .143 reserved for ht-yahoo-pool (Phase 14)
            -- Server B: MH IPXO Yahoo IPs → other ISP pools
            ('144.225.178.200', 'mh-gmail-pool'),
            ('144.225.178.201', 'mh-msft-pool'),
            ('144.225.178.202', 'mh-apple-pool'),
            ('144.225.178.203', 'mh-comcast-pool'),
            ('144.225.178.204', 'mh-att-pool'),
            ('144.225.178.205', 'mh-cox-pool'),
            ('144.225.178.206', 'mh-charter-pool')
            -- .207 reserved for mh-yahoo-pool (Phase 14)
        ) AS t(ip_addr, pool_name)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        IF pool_id_val IS NOT NULL THEN
            UPDATE mailing_ip_addresses SET pool_id = pool_id_val, updated_at = NOW()
            WHERE ip_address = rec.ip_addr::inet AND pool_id != pool_id_val;
        END IF;
    END LOOP;
END $$`},

		{"phase10_deactivate_test_shared_profiles", `UPDATE mailing_sending_profiles SET status = 'draft', updated_at = NOW() WHERE name IN ('Test DB Shared', 'Test QF Shared', 'Test HT Shared', 'Test MH Shared') AND status = 'active'`},

		// Phase 11: Promote all OVH Yahoo IPs to active (both servers).
		// These IPs are announced to Yahoo and have good reputation.
		// Active status bypasses warmup daily limits in vmtaPool.next(),
		// ensuring Yahoo mail always routes through OVH IPs. PMTA's own
		// per-domain rate limits (50/h for yahoo.com) handle queuing.
		// Server A: db-yahoo-pool (15.204.22.177-184), qf-yahoo-pool (15.204.22.185-191)
		// Server B: ht-yahoo-pool (15.204.38.160-167), mh-yahoo-pool (15.204.38.168-175)
		{"phase11_promote_db_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.22.177'::inet, '15.204.22.178'::inet, '15.204.22.179'::inet, '15.204.22.180'::inet,
			                     '15.204.22.181'::inet, '15.204.22.182'::inet, '15.204.22.183'::inet, '15.204.22.184'::inet)
			  AND status = 'warmup'`},
		{"phase11_promote_qf_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.22.185'::inet, '15.204.22.186'::inet, '15.204.22.187'::inet, '15.204.22.188'::inet,
			                     '15.204.22.189'::inet, '15.204.22.190'::inet, '15.204.22.191'::inet)
			  AND status = 'warmup'`},
		{"phase11_promote_ht_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.38.160'::inet, '15.204.38.161'::inet, '15.204.38.162'::inet, '15.204.38.163'::inet,
			                     '15.204.38.164'::inet, '15.204.38.165'::inet, '15.204.38.166'::inet, '15.204.38.167'::inet)
			  AND status = 'warmup'`},
		{"phase11_promote_mh_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.38.168'::inet, '15.204.38.169'::inet, '15.204.38.170'::inet, '15.204.38.171'::inet,
			                     '15.204.38.172'::inet, '15.204.38.173'::inet, '15.204.38.174'::inet, '15.204.38.175'::inet)
			  AND status = 'warmup'`},
		{"phase11_force_promote_db_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.22.177'::inet, '15.204.22.178'::inet, '15.204.22.179'::inet, '15.204.22.180'::inet,
			                     '15.204.22.181'::inet, '15.204.22.182'::inet, '15.204.22.183'::inet, '15.204.22.184'::inet)
			  AND status != 'active'`},
		{"phase11_force_promote_qf_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.22.185'::inet, '15.204.22.186'::inet, '15.204.22.187'::inet, '15.204.22.188'::inet,
			                     '15.204.22.189'::inet, '15.204.22.190'::inet, '15.204.22.191'::inet)
			  AND status != 'active'`},
		{"phase11_force_promote_ht_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.38.160'::inet, '15.204.38.161'::inet, '15.204.38.162'::inet, '15.204.38.163'::inet,
			                     '15.204.38.164'::inet, '15.204.38.165'::inet, '15.204.38.166'::inet, '15.204.38.167'::inet)
			  AND status != 'active'`},
		{"phase11_force_promote_mh_yahoo_ips", `UPDATE mailing_ip_addresses SET status = 'active', updated_at = NOW()
			WHERE ip_address IN ('15.204.38.168'::inet, '15.204.38.169'::inet, '15.204.38.170'::inet, '15.204.38.171'::inet,
			                     '15.204.38.172'::inet, '15.204.38.173'::inet, '15.204.38.174'::inet, '15.204.38.175'::inet)
			  AND status != 'active'`},

		{"phase11_reset_all_quarantined_ips", `UPDATE mailing_ip_addresses ip
			SET status = 'active', updated_at = NOW()
			FROM mailing_ip_pools pool
			WHERE ip.pool_id = pool.id
			  AND pool.status = 'active'
			  AND ip.status NOT IN ('active', 'paused', 'cold')
			  AND ip.ip_address != '15.204.22.176'::inet`},

		{"idx_plan_recipients_campaign", `CREATE INDEX IF NOT EXISTS idx_campaign_plan_recipients_campaign ON mailing_campaign_plan_recipients(campaign_id)`},
		{"idx_isp_time_spans_campaign", `CREATE INDEX IF NOT EXISTS idx_campaign_isp_time_spans_campaign ON mailing_campaign_isp_time_spans(campaign_id)`},

		// Bounce classification: add reputation_blocked column to separate provider blocks from true hard bounces
		{"add_reputation_blocked_col", `ALTER TABLE pmta_acct_daily_summary ADD COLUMN IF NOT EXISTS reputation_blocked INT NOT NULL DEFAULT 0`},

		// MH Gmail Recovery: pause 5 blocked MH Gmail IPs, keeping only .192 (mta-mh-gm1) and .193 (mta-mh-gm2)
		{"mh_gmail_recovery_pause_blocked_ips", `UPDATE mailing_ip_addresses
			SET status = 'paused', updated_at = NOW()
			WHERE ip_address IN (
				'144.225.178.194'::inet,
				'144.225.178.195'::inet,
				'144.225.178.196'::inet,
				'144.225.178.198'::inet,
				'144.225.178.199'::inet
			) AND status NOT IN ('paused', 'cold')`},

		// IP pool preferences for ops-controlled isolation
		{"create_ip_pool_preferences", `CREATE TABLE IF NOT EXISTS mailing_ip_pool_preferences (
			pool_id UUID REFERENCES mailing_ip_pools(id),
			preferred_ip_id UUID REFERENCES mailing_ip_addresses(id),
			standby_ip_id UUID REFERENCES mailing_ip_addresses(id),
			isolation_mode VARCHAR(20) DEFAULT 'normal' CHECK (isolation_mode IN ('normal', 'strict')),
			reason TEXT,
			set_by TEXT DEFAULT 'manual',
			set_at TIMESTAMPTZ DEFAULT NOW(),
			PRIMARY KEY (pool_id)
		)`},

		// Add isolation_mode column to mailing_ip_pools
		{"add_pool_isolation_mode", `ALTER TABLE mailing_ip_pools ADD COLUMN IF NOT EXISTS isolation_mode VARCHAR(20) DEFAULT 'normal'`},

		// Add retry_after column to queue tables for strict-pool backoff scheduling
		{"add_queue_retry_after", `ALTER TABLE mailing_campaign_queue ADD COLUMN IF NOT EXISTS retry_after TIMESTAMPTZ`},
		{"add_queue_v2_retry_after", `ALTER TABLE IF EXISTS mailing_campaign_queue_v2 ADD COLUMN IF NOT EXISTS retry_after TIMESTAMPTZ`},

		// Phase 20: Insert the 4 missing Yahoo IPXO IPs that were "reserved" but never inserted.
		// Phases 12-15 only had UPDATE statements for these IPs, which silently affected 0 rows.
		// Phase 19 deleted the OVH IPs that previously filled Yahoo pools, leaving them empty.
		// Without these rows, vmtaPool.next("yahoo") falls through to non-Yahoo VMTAs.
		{"phase20_insert_yahoo_ips", `DO $$
DECLARE
    org_id UUID := '00000000-0000-0000-0000-000000000001';
    rec RECORD;
    pool_id_val UUID;
    server_id_val UUID;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('144.225.178.13',  'mta-db-yh8.mail.em.discountblog.com',    'db-yahoo-pool',  '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.77',  'mta-qf-yh8.mail.em.quizfiesta.com',     'qf-yahoo-pool',  '15.204.101.125', '144.225.178.0/25'),
            ('144.225.178.143', 'mta-ht-yh8.mail.em.historythinking.com', 'ht-yahoo-pool',  '15.204.107.107', '144.225.178.128/25'),
            ('144.225.178.207', 'mta-mh-yh8.mail.em.myownhealth.net',    'mh-yahoo-pool',  '15.204.107.107', '144.225.178.128/25')
        ) AS t(ip_addr, hostname, pool_name, server_host, cidr)
    LOOP
        SELECT id INTO pool_id_val FROM mailing_ip_pools WHERE name = rec.pool_name AND organization_id = org_id;
        SELECT id INTO server_id_val FROM mailing_pmta_servers WHERE host = rec.server_host;
        IF pool_id_val IS NOT NULL AND server_id_val IS NOT NULL THEN
            INSERT INTO mailing_ip_addresses (id, organization_id, ip_address, hostname, status, pool_id, pmta_server_id,
                warmup_stage, warmup_day, warmup_daily_limit, warmup_started_at, hosting_provider, acquisition_type,
                cidr_block, rdns_verified, created_at, updated_at)
            VALUES (gen_random_uuid(), org_id, rec.ip_addr::inet, rec.hostname, 'warmup', pool_id_val, server_id_val,
                'warming', 1, 5000, NOW(), 'ovh', 'leased', rec.cidr, false, NOW(), NOW())
            ON CONFLICT (ip_address) DO UPDATE SET
                hostname = EXCLUDED.hostname,
                pool_id = EXCLUDED.pool_id,
                pmta_server_id = EXCLUDED.pmta_server_id,
                warmup_daily_limit = GREATEST(mailing_ip_addresses.warmup_daily_limit, 5000),
                updated_at = NOW();
        END IF;
    END LOOP;
END $$`},

		// NOTE: may12_wf_pool_reassert lived here in commit 4e11010 but was
		// hot-fixed 2026-05-12 evening into runStartupMigrations() because
		// production ECS does not set DB_ADMIN_URL → this entire function
		// is a silent no-op there. See the new entry at the end of the
		// runStartupMigrations slice.
	}

	var ok, fail int
	for _, s := range ddlStatements {
		if _, err := adminDB.ExecContext(ctx, s.sql); err != nil {
			log.Printf("[AdminMigration] %s: ERROR %v", s.name, err)
			fail++
		} else {
			ok++
		}
	}
	log.Printf("[AdminMigration] Complete: %d OK, %d errors", ok, fail)
}

func vmtaShort(hostname string) string {
	if idx := strings.Index(hostname, "."); idx > 0 {
		return hostname[:idx]
	}
	return hostname
}

// pipelineAlerterAdapter bridges worker.PipelineNotifier to engine.Alerter.
type pipelineAlerterAdapter struct {
	alerter *engine.Alerter
}

func (a *pipelineAlerterAdapter) SendPipelineReport(report worker.PipelineReport) error {
	ar := engine.PipelineRunReport{
		RunID:            report.RunID,
		StartedAt:        report.StartedAt,
		CompletedAt:      report.CompletedAt,
		FilesProcessed:   report.FilesProcessed,
		EmailsTotal:      report.EmailsTotal,
		EmailsVerified:   report.EmailsVerified,
		EmailsSuppressed: report.EmailsSuppressed,
		EmailsDeduped:    report.EmailsDeduped,
		Errors:           report.Errors,
	}
	for _, d := range report.DomainBreakdown {
		ar.DomainBreakdown = append(ar.DomainBreakdown, engine.PipelineDomainStat{
			SendingDomain: d.SendingDomain,
			ISP:           d.ISP,
			ListName:      d.ListName,
			Added:         d.Added,
			Suppressed:    d.Suppressed,
			Deduped:       d.Deduped,
		})
	}
	return a.alerter.SendPipelineReport(ar)
}

// addColumnIfMissing runs an ADD COLUMN only when information_schema says the
// column is absent, and then only under a short lock_timeout on a dedicated
// connection. `ADD COLUMN IF NOT EXISTS` is NOT a free no-op: it still requests
// ACCESS EXCLUSIVE on the table, and a QUEUED AE blocks every later lock
// request behind it — which is how a no-op statement destroyed ~10 min of SES
// events on 2026-08-20 and barricaded 147 sessions on 2026-09-09. A lock
// timeout here fails fast and logs "will retry next boot" instead.
func addColumnIfMissing(db *sql.DB, table, column, ddl string) {
	name := fmt.Sprintf("add_%s_%s", table, column)
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_name = $1 AND column_name = $2`, table, column).Scan(&n); err != nil {
		log.Printf("[StartupMigration] %s: probe failed (%v) — skipping, will retry next boot", name, err)
		return
	}
	if n > 0 {
		log.Printf("[StartupMigration] %s: already present, skipped (no lock taken)", name)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		log.Printf("[StartupMigration] %s: conn failed (%v) — will retry next boot", name, err)
		return
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET lock_timeout = '3s'"); err != nil {
		log.Printf("[StartupMigration] %s: SET lock_timeout failed (%v) — skipping", name, err)
		return
	}
	if _, err := conn.ExecContext(ctx, ddl); err != nil {
		log.Printf("[StartupMigration] %s: ERROR %v — skipped, will retry next boot", name, err)
		return
	}
	log.Printf("[StartupMigration] %s: OK", name)
}

// mailingDBMaxOpenConns reads DB_MAX_OPEN_CONNS for the primary mailing pool.
func mailingDBMaxOpenConns() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DB_MAX_OPEN_CONNS")))
	if err != nil || n <= 0 {
		return 40
	}
	if n < 10 {
		return 10
	}
	if n > 150 {
		return 150
	}
	return n
}

// startupMigrationMarker tags the startup-migration session; mailing_ip_keep_nx_pool reads it.
const (
	startupMigrationMarker      = "SET jarvis.startup_migration = 'on'"
	startupMigrationMarkerLocal = "SET LOCAL jarvis.startup_migration = 'on'"
)
