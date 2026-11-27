package main

// Lane agent modes (operator 2026-11-25: "It should be a database flag we can set. That way when we want to turn it
// on, we do not need a deployment"). ONE editable row per lane agent, mode shadow|live (CHECK, default shadow), read
// by the agents through GET /api/mailing/agents/modes/{lane} and set through PUT on the same path
// (internal/api/agent_modes.go), every change audited into data_pipeline_agent_log.
//
// Every entry is ONE statement (migrationSkipProbe classifies by leading keyword) and O(1) inside the 5s budget: the
// table is new and tiny, the seed is thirteen rows (ON CONFLICT DO NOTHING — a re-boot never resets an operator's flip).
// Every seed is 'shadow' except warmup_colo2 / warmup_colo3 (live by operator ruling 2026-11-25). A row is inert until its agent's code reads it: on 2026-11-25 only `seslane`
// (agents/seslane shadow + swap) reads its row; the other nine agents already act live and do not read the table yet.
// Rollback = DROP TABLE agent_lane_modes; nothing references it.

var agentModeMigrations = []struct {
	name string
	sql  string
}{
	{"agent_lane_modes_create", `CREATE TABLE IF NOT EXISTS agent_lane_modes (
		org_id      UUID NOT NULL,
		lane        TEXT NOT NULL CHECK (lane ~ '^[a-z0-9_]{1,64}$'),
		mode        TEXT NOT NULL DEFAULT 'shadow' CHECK (mode IN ('shadow','live')),
		description TEXT NOT NULL DEFAULT '',
		updated_by  TEXT NOT NULL DEFAULT 'seed',
		reason      TEXT NOT NULL DEFAULT '',
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (org_id, lane)
	)`},
	{"agent_lane_modes_seed_20261125", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		SELECT '00000000-0000-0000-0000-000000000001'::uuid, l, m, d, 'seed', 'seeded 2026-11-26'
		FROM (VALUES
			('seslane',               'shadow', 'SES board agent (agents/seslane): per brand x provider step + in-day content swap — READ by code'),
			('warmup_colo2',          'live', 'warm-up agent colo2 (agents/warmup) — LIVE by operator 2026-11-25'),
			('warmup_colo3',          'live', 'warm-up agent colo3 (agents/warmup) — LIVE by operator 2026-11-25'),
			('gmail_desk',            'shadow', 'Gmail desk (agents/jobs/gmail_daily.py) — acts live today, row not read yet'),
			('scheduling_agent',      'shadow', 'scheduling agent (agents/jobs/scheduling_agent.py) — acts live today, row not read yet'),
			('scheduling_supervisor', 'shadow', 'scheduling supervisor (agents/jobs/scheduling_supervisor.py) — acts live today, row not read yet'),
			('nx_cold_pmta',          'shadow', 'nx cold, PMTA lanes (agents/jobs/nx_cold_cohort.py) — acts live today, row not read yet'),
			('nx_cold_colo1',         'shadow', 'nx cold, Colo 1 Kumo lanes (agents/jobs/nx_cold_cohort.py) — acts live today, row not read yet'),
			('mk_lanes',              'shadow', 'mk yahoo lanes (agents/jobs/mk_lanes.py) — acts live today, row not read yet'),
			('warmup_pmta_a',         'shadow', 'warm-up agent watch-only on PMTA A (agents/warmup) — records what it would decide, changes nothing'),
			('warmup_pmta_b',         'shadow', 'warm-up agent watch-only on PMTA B (agents/warmup) — records what it would decide, changes nothing'),
			('warmup_colo1',          'shadow', 'warm-up agent watch-only on Colo 1 Kumo (agents/warmup) — records what it would decide, changes nothing'),
			('kumo_warm',             'shadow', 'Kumo warm / em.* (agents/scheduling/kumo_warm.py) — acts live today, row not read yet')
		) AS s(l, m, d)
		ON CONFLICT (org_id, lane) DO NOTHING`},
	// Cross-brand 5-touch cap (operator 2026-11-26 "Yes cap"): the row POST /agents/touch-cap/apply requires 'live'
	// (internal/api/agent_touch_cap.go) and agents.seslane.shadow --touch-cap-apply reads. Seeded shadow: a deploy
	// turns nothing on; the operator's PUT does.
	{"agent_lane_modes_seed_touch_cap_20261126", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'touch_cap', 'shadow',
		        'cross-brand touch cap, 1 NL + 4 offers per person per Denver day (agents/seslane/shadow.py) — READ by code',
		        'seed', 'seeded 2026-11-26, shadow by default')
		ON CONFLICT (org_id, lane) DO NOTHING`},
	// SES subject A/B (operator 2026-11-26 subject A/B ruling): agents/stats/subject_ab.py + agents/seslane/stage.py read
	// lane seslane_subject_ab through agents.jobs.lane_pause; a missing row already reads as shadow, the seed makes the
	// switch visible and flippable from GET/PUT /api/mailing/agents/modes. Seeded shadow — the deploy turns nothing on.
	{"agent_lane_modes_seed_seslane_subject_ab_20261127", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'seslane_subject_ab', 'shadow',
		        'SES subject A/B split + hourly tilt (agents/stats/subject_ab.py, agents/seslane/stage.py): shadow = variant A only — READ by code',
		        'seed', 'seeded 2026-11-27, shadow by default')
		ON CONFLICT (org_id, lane) DO NOTHING`},
	// Partner re-push un-park (brain #39343): live = a re-push in a batch declared pending_eo moves a still-held,
	// never-EO'd, non-Gmail address to pending_eo (internal/worker/partner_slicer.go releaseHeldRepushes), at most
	// partner_repush_unpark_policy.daily_max per Denver day.
	// Seeded shadow: the held backlog is released only when the operator flips it.
	{"agent_lane_modes_seed_repush_unpark_20261127", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'repush_unpark', 'shadow',
		        'partner re-push un-park: held + no EO result + not Gmail -> pending_eo when re-pushed in a pending_eo batch (internal/worker/partner_slicer.go) — READ by code',
		        'seed', 'seeded 2026-11-27, shadow by default')
		ON CONFLICT (org_id, lane) DO NOTHING`},
	// Un-park BOUND (review 2026-11-27 item 3): the operator's per-Denver-day maximum of rows the un-park may release
	// (no row = release nothing), and the day counter it is charged against in the same transaction. New tiny tables;
	// the seed is 1000/day and never overwrites an operator's value. Set with PUT
	// /api/mailing/agents/repush-unpark/policy (X-Admin-Key, audited).
	{"partner_repush_unpark_policy_create_20261127", `CREATE TABLE IF NOT EXISTS partner_repush_unpark_policy (
		org_id     UUID PRIMARY KEY,
		daily_max  INT NOT NULL CHECK (daily_max >= 0 AND daily_max <= 1000000),
		updated_by TEXT NOT NULL DEFAULT 'seed',
		reason     TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	{"partner_repush_unpark_policy_seed_20261127", `INSERT INTO partner_repush_unpark_policy (org_id, daily_max, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 1000, 'seed', 'seeded 2026-11-27: 1000 released rows per Denver day')
		ON CONFLICT (org_id) DO NOTHING`},
	{"partner_repush_unpark_daily_create_20261127", `CREATE TABLE IF NOT EXISTS partner_repush_unpark_daily (
		day        DATE PRIMARY KEY,
		released   INT NOT NULL DEFAULT 0 CHECK (released >= 0),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	// Segment grid held shrink (review 2026-11-27 item 7): live = a refused drop still merges its ADDS; shadow (seed) =
	// the segment stays frozen at its current membership until the operator flips this or runs the explicit catch-up
	// (force refresh, source ui-force). Read by internal/worker/segment_grid_worker.go holdShrink.
	{"agent_lane_modes_seed_segment_grid_hold_apply_adds_20261127", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'segment_grid_hold_apply_adds', 'shadow',
		        'segment grid held shrink: live = merge the adds of a refused drop, shadow = frozen list keeps its membership until an operator force refresh (internal/worker/segment_grid_worker.go) — READ by code',
		        'seed', 'seeded 2026-11-27, shadow by default')
		ON CONFLICT (org_id, lane) DO NOTHING`},
}
