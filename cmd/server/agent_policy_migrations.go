package main

// Agent policy revisions + decision record schema (review D5/D6, operator 2026-11-27: "We should have an interface that
// captures the decisions and processes" / "adjusted from ui or database versus deployments").
// Served by internal/api/agent_policy.go and internal/api/agent_decisions.go; the key registry is
// internal/api/agent_policy_registry.go (api.AgentPolicyRegistry) — agent_policy_keys is seeded FROM it every boot.
//
// Vehicle: runStartupMigrations (5 s per statement). Every entry is ONE statement and O(1): brand-new tables, plpgsql
// function definitions, triggers created once (DO block guarded by pg_trigger), a registry upsert of ~60 rows, and one
// seed revision. Not criticalSendPathDDL — nothing on the send path reads these tables. Appended after
// agentModeMigrations (the pipeline_agent seed row needs agent_lane_modes).
//
// THE DB GUARD (so plain SQL cannot produce an invalid current revision):
//   - agent_policy_revisions BEFORE INSERT: agent_policy_validate(scope, document) — types, ranges, enum, unknown keys,
//     required keys, from agent_policy_keys — and locked keys must equal the current head's (bypass only with
//     SET LOCAL agent_policy.allow_locked = 'on', for a code release that changes a locked key).
//   - agent_policy_revisions BEFORE UPDATE OR DELETE: raise — revisions are immutable.
//   - agent_policy_heads BEFORE INSERT OR UPDATE: the revision exists, belongs to the same org + scope, and still
//     validates against today's registry. BEFORE DELETE: raise — a scope keeps exactly one current revision.
//   The validator mirrors api.ValidatePolicyDocument; the shared accept/reject vectors are run against both
//   (internal/api/agent_policy_registry_test.go, cmd/server/agent_policy_integration_test.go).
//
// Rollback = DROP TABLE agent_decision_receipts, agent_decisions, agent_policy_heads, agent_policy_revisions,
// agent_policy_keys; DROP FUNCTION agent_policy_*; DELETE FROM agent_lane_modes WHERE lane = 'pipeline_agent'
// (the agent reads a missing row as "no stop switch" = its behaviour before this change).

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ignite/sparkpost-monitor/internal/api"
)

func sqlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func sqlNum(p *float64) string {
	if p == nil {
		return "NULL"
	}
	return fmt.Sprintf("%v", *p)
}

// agentPolicyKeysSeedSQL upserts every registry row (one statement).
func agentPolicyKeysSeedSQL() string {
	var vals []string
	for _, k := range api.AgentPolicyRegistry() {
		enum := "NULL"
		if len(k.Enum) > 0 {
			q := make([]string, len(k.Enum))
			for i, e := range k.Enum {
				q[i] = sqlQuote(e)
			}
			enum = "ARRAY[" + strings.Join(q, ",") + "]::text[]"
		}
		def, _ := json.Marshal(k.Default)
		vals = append(vals, fmt.Sprintf("(%s,%s,%s,%s,%s,%s,%t,%t,%t,%s::jsonb,%s,%s)", sqlQuote(k.Scope), sqlQuote(k.Key), sqlQuote(k.Type),
			sqlNum(k.Min), sqlNum(k.Max), enum, k.Nullable, k.Required, k.Locked, sqlQuote(string(def)), sqlQuote(k.Description), sqlQuote(k.Reader)))
	}
	return `INSERT INTO agent_policy_keys (scope, key, value_type, min_value, max_value, enum_values, nullable, required, locked,
		default_value, description, reader) VALUES ` + strings.Join(vals, ",\n") + `
		ON CONFLICT (scope, key) DO UPDATE SET value_type = EXCLUDED.value_type, min_value = EXCLUDED.min_value,
		max_value = EXCLUDED.max_value, enum_values = EXCLUDED.enum_values, nullable = EXCLUDED.nullable,
		required = EXCLUDED.required, locked = EXCLUDED.locked, default_value = EXCLUDED.default_value,
		description = EXCLUDED.description, reader = EXCLUDED.reader, updated_at = NOW()`
}

// agentPolicyKeysPruneSQL removes registry rows the code no longer defines (one statement).
func agentPolicyKeysPruneSQL() string {
	var ids []string
	for _, k := range api.AgentPolicyRegistry() {
		ids = append(ids, sqlQuote(k.Scope+"|"+k.Key))
	}
	return `DELETE FROM agent_policy_keys WHERE scope || '|' || key <> ALL (ARRAY[` + strings.Join(ids, ",") + `]::text[])`
}

func agentPolicyGlobalSeedSQL() string {
	doc := api.CanonicalPolicyJSON(api.GlobalPolicySeed())
	return `INSERT INTO agent_policy_revisions (org_id, scope, schema_version, document, editor, reason)
		SELECT '00000000-0000-0000-0000-000000000001'::uuid, 'global', ` + fmt.Sprint(api.PolicySchemaVersion) + `, ` + sqlQuote(doc) + `::jsonb, 'seed',
			'seeded 2026-11-27 from the constants in force (agents/seslane/policy.py MAX_TOUCHES=5, GMAIL_MAX_TOUCHES=2; offer suppression age null = env decides)'
		WHERE NOT EXISTS (SELECT 1 FROM agent_policy_revisions WHERE org_id = '00000000-0000-0000-0000-000000000001'::uuid AND scope = 'global')`
}

const policyCheckValueFn = `CREATE OR REPLACE FUNCTION agent_policy_check_value(p_type text, p_min numeric, p_max numeric,
	p_enum text[], p_nullable boolean, v jsonb) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $fn$
DECLARE
	t text := jsonb_typeof(v);
	n numeric;
	e jsonb;
	k text;
BEGIN
	IF t = 'null' THEN
		IF p_nullable OR p_type = 'json' THEN RETURN NULL; END IF;
		RETURN 'may not be null';
	END IF;
	IF p_type = 'json' THEN RETURN NULL; END IF;
	IF p_type IN ('int', 'number') THEN
		IF t <> 'number' THEN RETURN CASE p_type WHEN 'int' THEN 'must be an integer' ELSE 'must be a number' END; END IF;
		n := (v #>> '{}')::numeric;
		IF p_type = 'int' AND n <> trunc(n) THEN RETURN 'must be an integer'; END IF;
		IF p_min IS NOT NULL AND n < p_min THEN RETURN n || ' is below the minimum ' || p_min; END IF;
		IF p_max IS NOT NULL AND n > p_max THEN RETURN n || ' is above the maximum ' || p_max; END IF;
		RETURN NULL;
	ELSIF p_type = 'bool' THEN
		IF t <> 'boolean' THEN RETURN 'must be true or false'; END IF;
		RETURN NULL;
	ELSIF p_type = 'string' THEN
		IF t <> 'string' THEN RETURN 'must be text'; END IF;
		RETURN NULL;
	ELSIF p_type = 'enum' THEN
		IF t <> 'string' OR NOT ((v #>> '{}') = ANY (p_enum)) THEN RETURN 'must be one of ' || array_to_string(p_enum, ', '); END IF;
		RETURN NULL;
	ELSIF p_type = 'date' THEN
		IF t <> 'string' OR (v #>> '{}') !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' THEN RETURN 'must be a date YYYY-MM-DD'; END IF;
		RETURN NULL;
	ELSIF p_type = 'hhmm' THEN
		IF t <> 'string' OR (v #>> '{}') !~ '^([01][0-9]|2[0-3]):[0-5][0-9]$' THEN RETURN 'must be a time HH:MM'; END IF;
		RETURN NULL;
	ELSIF p_type = 'string_list' THEN
		IF t <> 'array' THEN RETURN 'must be a list of text'; END IF;
		FOR e IN SELECT value FROM jsonb_array_elements(v) LOOP
			IF jsonb_typeof(e) <> 'string' THEN RETURN 'must be a list of text'; END IF;
			IF p_enum IS NOT NULL AND cardinality(p_enum) > 0 AND NOT ((e #>> '{}') = ANY (p_enum)) THEN
				RETURN (e #>> '{}') || ' is not one of ' || array_to_string(p_enum, ', ');
			END IF;
		END LOOP;
		RETURN NULL;
	ELSIF p_type IN ('map_int', 'map_date') THEN
		IF t <> 'object' THEN RETURN 'must be an object'; END IF;
		FOR k, e IN SELECT key, value FROM jsonb_each(v) LOOP
			IF p_type = 'map_int' THEN
				IF jsonb_typeof(e) <> 'number' THEN RETURN k || ' must be an integer'; END IF;
				n := (e #>> '{}')::numeric;
				IF n <> trunc(n) THEN RETURN k || ' must be an integer'; END IF;
				IF p_min IS NOT NULL AND n < p_min THEN RETURN k || ': ' || n || ' is below the minimum ' || p_min; END IF;
				IF p_max IS NOT NULL AND n > p_max THEN RETURN k || ': ' || n || ' is above the maximum ' || p_max; END IF;
			ELSIF jsonb_typeof(e) <> 'string' OR (e #>> '{}') !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' THEN
				RETURN k || ' must be a date YYYY-MM-DD';
			END IF;
		END LOOP;
		RETURN NULL;
	END IF;
	RETURN 'registry type ' || p_type || ' unknown';
END
$fn$`

const policyValidateAtFn = `CREATE OR REPLACE FUNCTION agent_policy_validate_at(p_scope text, p_prefix text, p_obj jsonb)
	RETURNS text LANGUAGE plpgsql STABLE AS $fn$
DECLARE
	k text;
	v jsonb;
	path text;
	r agent_policy_keys%ROWTYPE;
	err text;
BEGIN
	FOR k, v IN SELECT key, value FROM jsonb_each(p_obj) ORDER BY key LOOP
		IF left(k, 1) = '_' THEN CONTINUE; END IF;
		path := CASE WHEN p_prefix = '' THEN k ELSE p_prefix || '.' || k END;
		SELECT * INTO r FROM agent_policy_keys WHERE scope = p_scope AND key = path;
		IF FOUND THEN
			err := agent_policy_check_value(r.value_type, r.min_value, r.max_value, r.enum_values, r.nullable, v);
			IF err IS NOT NULL THEN RETURN path || ': ' || err; END IF;
		ELSIF EXISTS (SELECT 1 FROM agent_policy_keys WHERE scope = p_scope AND left(key, length(path) + 1) = path || '.') THEN
			IF jsonb_typeof(v) <> 'object' THEN RETURN path || ': must be an object'; END IF;
			err := agent_policy_validate_at(p_scope, path, v);
			IF err IS NOT NULL THEN RETURN err; END IF;
		ELSE
			RETURN path || ': unknown key';
		END IF;
	END LOOP;
	RETURN NULL;
END
$fn$`

const policyValidateFn = `CREATE OR REPLACE FUNCTION agent_policy_validate(p_scope text, p_doc jsonb)
	RETURNS text LANGUAGE plpgsql STABLE AS $fn$
DECLARE
	err text;
	missing text;
BEGIN
	IF p_doc IS NULL OR jsonb_typeof(p_doc) <> 'object' THEN RETURN 'document must be an object'; END IF;
	IF NOT EXISTS (SELECT 1 FROM agent_policy_keys WHERE scope = p_scope) THEN RETURN 'unknown scope ' || p_scope; END IF;
	err := agent_policy_validate_at(p_scope, '', p_doc);
	IF err IS NOT NULL THEN RETURN err; END IF;
	SELECT key INTO missing FROM agent_policy_keys
	 WHERE scope = p_scope AND required AND (p_doc #> string_to_array(key, '.')) IS NULL ORDER BY key LIMIT 1;
	IF missing IS NOT NULL THEN RETURN missing || ': required'; END IF;
	RETURN NULL;
END
$fn$`

const policyRevisionGuardFn = `CREATE OR REPLACE FUNCTION agent_policy_revision_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE
	err text;
	head_doc jsonb;
	lk text;
BEGIN
	IF TG_OP <> 'INSERT' THEN
		RAISE EXCEPTION 'agent_policy_revisions are immutable — write a new revision (rollback = copy an old one)'
			USING ERRCODE = 'check_violation';
	END IF;
	err := agent_policy_validate(NEW.scope, NEW.document);
	IF err IS NOT NULL THEN
		RAISE EXCEPTION 'agent_policy_invalid: %', err USING ERRCODE = 'check_violation';
	END IF;
	IF coalesce(current_setting('agent_policy.allow_locked', true), '') <> 'on' THEN
		SELECT r.document INTO head_doc FROM agent_policy_heads h JOIN agent_policy_revisions r ON r.id = h.revision_id
		 WHERE h.org_id = NEW.org_id AND h.scope = NEW.scope;
		IF head_doc IS NOT NULL THEN
			SELECT key INTO lk FROM agent_policy_keys
			 WHERE scope = NEW.scope AND locked
			   AND (NEW.document #> string_to_array(key, '.')) IS DISTINCT FROM (head_doc #> string_to_array(key, '.'))
			 ORDER BY key LIMIT 1;
			IF lk IS NOT NULL THEN
				RAISE EXCEPTION 'agent_policy_invalid: % is locked — changed only by a code release', lk USING ERRCODE = 'check_violation';
			END IF;
		END IF;
	END IF;
	RETURN NEW;
END
$fn$`

const policyHeadGuardFn = `CREATE OR REPLACE FUNCTION agent_policy_head_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE
	r agent_policy_revisions%ROWTYPE;
	err text;
BEGIN
	IF TG_OP = 'DELETE' THEN
		RAISE EXCEPTION 'agent_policy_heads: a scope keeps exactly one current revision — write a new revision instead'
			USING ERRCODE = 'check_violation';
	END IF;
	SELECT * INTO r FROM agent_policy_revisions WHERE id = NEW.revision_id;
	IF NOT FOUND THEN
		RAISE EXCEPTION 'agent_policy_invalid: no revision %', NEW.revision_id USING ERRCODE = 'check_violation';
	END IF;
	IF r.org_id <> NEW.org_id OR r.scope <> NEW.scope THEN
		RAISE EXCEPTION 'agent_policy_invalid: revision % belongs to scope %, not %', r.id, r.scope, NEW.scope USING ERRCODE = 'check_violation';
	END IF;
	err := agent_policy_validate(NEW.scope, r.document);
	IF err IS NOT NULL THEN
		RAISE EXCEPTION 'agent_policy_invalid: revision % no longer validates: %', r.id, err USING ERRCODE = 'check_violation';
	END IF;
	NEW.updated_at := NOW();
	RETURN NEW;
END
$fn$`

var agentPolicyMigrations = []struct {
	name string
	sql  string
}{
	{"agent_policy_keys_create", `CREATE TABLE IF NOT EXISTS agent_policy_keys (
		scope         TEXT NOT NULL CHECK (scope ~ '^[a-z0-9_]{1,64}$'),
		key           TEXT NOT NULL CHECK (key ~ '^[a-z0-9_]+(\.[a-z0-9_]+)*$'),
		value_type    TEXT NOT NULL CHECK (value_type IN ('int','number','bool','string','enum','date','hhmm','string_list','map_int','map_date','json')),
		min_value     NUMERIC,
		max_value     NUMERIC,
		enum_values   TEXT[],
		nullable      BOOLEAN NOT NULL DEFAULT FALSE,
		required      BOOLEAN NOT NULL DEFAULT FALSE,
		locked        BOOLEAN NOT NULL DEFAULT FALSE,
		default_value JSONB,
		description   TEXT NOT NULL DEFAULT '',
		reader        TEXT NOT NULL DEFAULT '',
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (scope, key)
	)`},
	{"agent_policy_revisions_create", `CREATE TABLE IF NOT EXISTS agent_policy_revisions (
		id             BIGSERIAL PRIMARY KEY,
		org_id         UUID NOT NULL,
		scope          TEXT NOT NULL CHECK (scope ~ '^[a-z0-9_]{1,64}$'),
		schema_version INTEGER NOT NULL DEFAULT 1,
		document       JSONB NOT NULL,
		effective_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		editor         TEXT NOT NULL CHECK (editor <> ''),
		reason         TEXT NOT NULL CHECK (reason <> ''),
		parent_id      BIGINT REFERENCES agent_policy_revisions(id),
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`},
	{"agent_policy_revisions_scope_idx", `CREATE INDEX IF NOT EXISTS idx_agent_policy_revisions_scope ON agent_policy_revisions (org_id, scope, id DESC)`},
	{"agent_policy_heads_create", `CREATE TABLE IF NOT EXISTS agent_policy_heads (
		org_id      UUID NOT NULL,
		scope       TEXT NOT NULL,
		revision_id BIGINT NOT NULL REFERENCES agent_policy_revisions(id),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (org_id, scope)
	)`},
	{"agent_policy_check_value_fn", policyCheckValueFn},
	{"agent_policy_validate_at_fn", policyValidateAtFn},
	{"agent_policy_validate_fn", policyValidateFn},
	{"agent_policy_revision_guard_fn", policyRevisionGuardFn},
	{"agent_policy_head_guard_fn", policyHeadGuardFn},
	{"agent_policy_revision_triggers", `DO $do$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_agent_policy_revision_insert') THEN
			CREATE TRIGGER trg_agent_policy_revision_insert BEFORE INSERT ON agent_policy_revisions
				FOR EACH ROW EXECUTE FUNCTION agent_policy_revision_guard();
		END IF;
		IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_agent_policy_revision_immutable') THEN
			CREATE TRIGGER trg_agent_policy_revision_immutable BEFORE UPDATE OR DELETE ON agent_policy_revisions
				FOR EACH ROW EXECUTE FUNCTION agent_policy_revision_guard();
		END IF;
		IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_agent_policy_head_guard') THEN
			CREATE TRIGGER trg_agent_policy_head_guard BEFORE INSERT OR UPDATE OR DELETE ON agent_policy_heads
				FOR EACH ROW EXECUTE FUNCTION agent_policy_head_guard();
		END IF;
	END $do$`},
	{"agent_policy_keys_seed", agentPolicyKeysSeedSQL()},
	{"agent_policy_keys_prune", agentPolicyKeysPruneSQL()},
	{"agent_policy_global_seed_20261127", agentPolicyGlobalSeedSQL()},
	{"agent_policy_global_head_20261127", `INSERT INTO agent_policy_heads (org_id, scope, revision_id)
		SELECT org_id, scope, MIN(id) FROM agent_policy_revisions
		 WHERE org_id = '00000000-0000-0000-0000-000000000001'::uuid AND scope = 'global' GROUP BY org_id, scope
		ON CONFLICT (org_id, scope) DO NOTHING`},

	{"agent_decisions_create", `CREATE TABLE IF NOT EXISTS agent_decisions (
		id                 TEXT PRIMARY KEY CHECK (id ~ '^dec_[0-9a-f]{24}$'),
		org_id             UUID NOT NULL,
		idempotency_key    TEXT NOT NULL,
		agent              TEXT NOT NULL,
		scope              TEXT NOT NULL,
		kind               TEXT NOT NULL,
		decision_date      DATE NOT NULL,
		status             TEXT NOT NULL CHECK (status IN ('proposed','held','skipped','executed','failed')),
		proposed           JSONB NOT NULL,
		alternatives       JSONB,
		input_snapshot     JSONB,
		input_ref          TEXT NOT NULL DEFAULT '',
		input_sha256       TEXT NOT NULL DEFAULT '',
		policy_revision_id BIGINT,
		global_revision_id BIGINT,
		policy_source      TEXT NOT NULL DEFAULT '',
		lane_mode          TEXT NOT NULL DEFAULT '',
		model              JSONB,
		actor              TEXT NOT NULL CHECK (actor IN ('agent','operator')),
		actor_name         TEXT NOT NULL DEFAULT '',
		override_of        TEXT NOT NULL DEFAULT '',
		overridden_by      TEXT NOT NULL DEFAULT '',
		why                TEXT NOT NULL DEFAULT '',
		check_date         DATE,
		outcome            JSONB,
		outcome_at         TIMESTAMPTZ,
		outcome_by         TEXT NOT NULL DEFAULT '',
		created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (org_id, idempotency_key)
	)`},
	{"agent_decisions_list_idx", `CREATE INDEX IF NOT EXISTS idx_agent_decisions_org_created ON agent_decisions (org_id, created_at DESC)`},
	{"agent_decisions_agent_day_idx", `CREATE INDEX IF NOT EXISTS idx_agent_decisions_agent_day ON agent_decisions (org_id, agent, decision_date)`},
	{"agent_decision_receipts_create", `CREATE TABLE IF NOT EXISTS agent_decision_receipts (
		decision_id TEXT NOT NULL REFERENCES agent_decisions(id),
		attempt     INTEGER NOT NULL CHECK (attempt >= 1),
		status      TEXT NOT NULL CHECK (status IN ('started','succeeded','failed')),
		started_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		finished_at TIMESTAMPTZ,
		changed     JSONB,
		ledger_id   TEXT NOT NULL DEFAULT '',
		error       TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (decision_id, attempt)
	)`},

	// The pipeline agent's emergency stop row: 'live' = what it does today (its schedule runs --confirm-live). The agent
	// re-reads it at every actuation (agents/policy stop_check); PUT .../agents/modes/pipeline_agent {"mode":"shadow"}
	// stops its repairs on the next actuation without a deploy. ON CONFLICT DO NOTHING — a re-boot never resets a flip.
	{"agent_lane_modes_seed_pipeline_agent_20261127", `INSERT INTO agent_lane_modes (org_id, lane, mode, description, updated_by, reason)
		VALUES ('00000000-0000-0000-0000-000000000001'::uuid, 'pipeline_agent', 'live',
			'SES New Data Pipeline agent (agents/pipeline/agent.py) repairs — READ at every actuation; shadow = stop (journal + held decision, nothing launched)',
			'seed', 'seeded 2026-11-27 live = behaviour before the switch existed')
		ON CONFLICT (org_id, lane) DO NOTHING`},
}
