package main

// Advertiser (offer) suppression schema, 2026-11-26 (internal/api/offer_gate.go,
// optizmo_handlers.go, internal/worker/offer_suppression_gate.go).
//
// New file because no existing migration slice owns offer suppression; the
// pattern is agent_mode_migrations.go. Every entry is ONE statement and O(1)
// on its vehicle.
//
// 2026-11-27 (second review, fail-closed): the THREE TABLES are in
// criticalSendPathDDL (appended by init below), applied synchronously with
// 8 s lock / 20 s statement budget and 3 retries BEFORE any worker starts. The
// policy table is the persistence of an offer's enforce mode: a fresh task
// reads it before its first decision, and an unreadable policy HOLDS the queue
// item (worker/offer_suppression_gate.go truth table) — so the tables must not
// depend on the 5 s background slice. Brand-new tiny tables: CREATE TABLE IF
// NOT EXISTS takes no lock on an existing table, and the skip probe skips them
// on every later boot. The lane seed row stays in runStartupMigrations, AFTER
// agentModeMigrations (it needs agent_lane_modes; a missing row reads as the
// report default).
//
// mailing_offer_suppression_policy = the PER-OFFER mode (report | enforce)
// and max age, set from the API, never env or deploy. No row = the lane
// default; an UNREADABLE table = mode unknown (HOLD at send, refuse at plan).
//
// Rollback of the binary needs NO schema change: the previous build never
// references these three tables or the lane row. Dropping them is optional
// and only safe once no task of this build is running.

var offerSuppressionSendPathDDL = []struct {
	name string
	sql  string
}{
	// The advertiser's do-not-mail DOMAIN list (the domain file in an Optizmo
	// zip). Written by the nightly sync / inline scrub, read by the planner
	// (report: count, block: deny) and the send worker (block only).
	{"offer_suppression_domains_create", `CREATE TABLE IF NOT EXISTS mailing_offer_suppression_domains (
		offer_id   UUID NOT NULL,
		domain     TEXT NOT NULL CHECK (domain = lower(domain) AND domain <> ''),
		source     TEXT NOT NULL DEFAULT 'optizmo',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (offer_id, domain)
	)`},
	// Per-offer checkpoint + reconciliation record for the sharded Optizmo
	// match (one row per offer): next_shard = first shard not yet committed;
	// snapshot_id = sha256 of the advertiser zip being matched; state flips to
	// 'complete' (completed_at, completed_snapshot_id) only when every file and
	// every shard of that snapshot was processed. Kept after completion.
	{"optizmo_match_progress_create", `CREATE TABLE IF NOT EXISTS mailing_optizmo_match_progress (
		offer_id              UUID PRIMARY KEY,
		shard_step            BIGINT NOT NULL CHECK (shard_step > 0),
		next_shard            BIGINT NOT NULL DEFAULT 0 CHECK (next_shard >= 0),
		shards_total          BIGINT NOT NULL DEFAULT 0 CHECK (shards_total >= 0),
		snapshot_id           TEXT NOT NULL DEFAULT '',
		files_expected        INT NOT NULL DEFAULT 0,
		files_read            INT NOT NULL DEFAULT 0,
		state                 TEXT NOT NULL DEFAULT 'running' CHECK (state IN ('running','complete')),
		started_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		completed_at          TIMESTAMPTZ,
		completed_snapshot_id TEXT
	)`},

	// Per-offer policy (2026-11-27 review). mode report = a no_data / partial /
	// stale offer mails and is counted; enforce = it is refused at plan and
	// skipped at send. max_age_hours NULL = age reported, never judged. No row =
	// the lane default above. Written only by
	// PUT /api/mailing/agents/offer-suppression/policy/{offer_id} (X-Admin-Key, audited).
	{"offer_suppression_policy_create_20261127", `CREATE TABLE IF NOT EXISTS mailing_offer_suppression_policy (
		org_id        UUID NOT NULL,
		offer_id      UUID NOT NULL,
		mode          TEXT NOT NULL DEFAULT 'report' CHECK (mode IN ('report','enforce')),
		max_age_hours NUMERIC CHECK (max_age_hours IS NULL OR max_age_hours > 0),
		updated_by    TEXT NOT NULL DEFAULT '',
		reason        TEXT NOT NULL DEFAULT '',
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (org_id, offer_id)
	)`},
}

func init() {
	criticalSendPathDDL = append(criticalSendPathDDL, offerSuppressionSendPathDDL...)
}

var offerSuppressionMigrations = []struct {
	name string
	sql  string
}{
	// The gate's mode row: shadow = report (default), live = block. Flipped with
	// PUT /api/mailing/agents/modes/offer_suppression_gate (X-Admin-Key). ON
	// CONFLICT DO NOTHING — a re-boot never resets an operator's flip.
	{"offer_suppression_gate_mode_seed_20261126", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'offer_suppression_gate', 'shadow',
			'advertiser suppression coverage + domain gate (planPMTAAudience + send worker): shadow = report (log, count, plan warning, mails), live = block (offer with no/stale data refuses its plan, domain list denies) — READ by code',
			'seed', 'seeded 2026-11-26')
		ON CONFLICT (org_id, lane) DO NOTHING`},
}
