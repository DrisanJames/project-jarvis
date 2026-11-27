package main

// Advertiser (offer) suppression schema, 2026-11-26 (internal/api/offer_gate.go,
// optizmo_handlers.go, internal/worker/offer_suppression_gate.go).
//
// New file because no existing migration slice owns offer suppression; the
// pattern is agent_mode_migrations.go. Every entry is ONE statement and O(1)
// inside runStartupMigrations' 5 s budget: brand-new tiny tables and one seed
// row. Not criticalSendPathDDL: every reader treats a missing table as a read
// error — the policy read falls back to report, the coverage read counts
// coverage_read_errors (report mails; enforce needs a policy row, which needs
// this schema), the matcher degrades to per-shard commits without resume.
// Appended AFTER agentModeMigrations (the seed
// needs agent_lane_modes).
//
// 2026-11-27: + mailing_offer_suppression_policy, the PER-OFFER mode
// (report | enforce) and max age, set from the API, never env or deploy. A
// missing table or row reads as the lane default (report unless the lane row
// is live), so the binary is safe on a boot where this migration is late.
//
// Rollback = DROP TABLE mailing_offer_suppression_policy,
// mailing_offer_suppression_domains, mailing_optizmo_match_progress; DELETE
// FROM agent_lane_modes WHERE lane = 'offer_suppression_gate' (the code reads a
// missing row as report).

var offerSuppressionMigrations = []struct {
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
	// Per-offer resume checkpoint for the sharded Optizmo match: next_shard is
	// the first shard not yet committed; the row is deleted when a match
	// completes. One row per offer at most.
	{"optizmo_match_progress_create", `CREATE TABLE IF NOT EXISTS mailing_optizmo_match_progress (
		offer_id   UUID PRIMARY KEY,
		shard_step BIGINT NOT NULL CHECK (shard_step > 0),
		next_shard BIGINT NOT NULL DEFAULT 0 CHECK (next_shard >= 0),
		started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	// The gate's mode row: shadow = report (default), live = block. Flipped with
	// PUT /api/mailing/agents/modes/offer_suppression_gate (X-Admin-Key). ON
	// CONFLICT DO NOTHING — a re-boot never resets an operator's flip.
	{"offer_suppression_gate_mode_seed_20261126", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'offer_suppression_gate', 'shadow',
			'advertiser suppression coverage + domain gate (planPMTAAudience + send worker): shadow = report (log, count, plan warning, mails), live = block (offer with no/stale data refuses its plan, domain list denies) — READ by code',
			'seed', 'seeded 2026-11-26')
		ON CONFLICT (org_id, lane) DO NOTHING`},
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
