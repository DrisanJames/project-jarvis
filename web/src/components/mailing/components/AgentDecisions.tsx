// AgentDecisions.tsx — what the agents decided and under which rules, and where two commitments collide.
//
// PAGE_VERSION 1 (2026-11-27) — operator: "We should have an interface that captures the decisions and processes"
// and "ensure everything built is software that can be adjusted from ui or database versus deployments".
//
// Three views, one tab (Brain group):
//   Decisions — /api/mailing/agent-decisions: every decision an agent recorded (proposed, held, executed, failed),
//               expanded to what was proposed · what happened (one receipt per attempt) · how it turned out.
//   Rules     — /api/mailing/agent-policy: the current rule set per scope, edited through a form generated from the
//               server's key registry (the same registry the server and the database validate against), with the
//               change shown before it is saved, the history, and roll back (a new revision copying an old one).
//   Conflicts — computed here from /api/mailing/cpm-planner/deals and the `global` rule set: which commitment wins
//               (the precedence order is a rule value, editable under Rules), which is pushed aside, who owns it and
//               by when it must be recovered.

import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { faCodeCompare, faGavel, faListCheck, faRotate, faScaleBalanced } from '@fortawesome/free-solid-svg-icons';
import { apiFetch } from '../shared/apiFetch';
import { colors, alpha, tdStyle, thStyle, numTd, numTh, tableStyle, btnStyle } from '../shared/theme';
import { Panel, SectionHeader, Stat, SectionError, EmptyState, Pill } from '../shared/ui';
import { SubNav } from '../shared/SubNav';

// ───────────────────────────── API shapes (internal/api/agent_decisions.go · agent_policy.go · agent_policy_registry.go)

type Receipt = { attempt: number; status: string; started_at: string; finished_at: string | null; changed: unknown; ledger_id: string; error: string };
type Decision = {
  id: string; idempotency_key: string; agent: string; scope: string; kind: string; decision_date: string; status: string;
  proposed: unknown; alternatives: unknown; input_snapshot: unknown; input_ref: string; input_sha256: string;
  policy_revision_id: number | null; global_revision_id: number | null; policy_source: string; lane_mode: string;
  model: unknown; actor: string; actor_name: string; override_of: string; overridden_by: string; why: string; check_date: string;
  outcome: unknown; outcome_at: string | null; outcome_by: string; created_at: string; attempts: number; receipts?: Receipt[];
};
type PolicyKey = {
  scope: string; key: string; type: string; min?: number; max?: number; enum?: string[]; nullable: boolean; required: boolean;
  locked: boolean; default: unknown; description: string; reader: string;
};
type Revision = {
  revision_id: number; scope: string; document: Record<string, unknown>; doc_sha256: string; effective_at: string;
  editor: string; reason: string; parent_revision_id: number | null; created_at: string;
};
type Deal = {
  id: string; name: string; offer_id: string; offer_name: string; status: string; end_date: string;
  progress?: { on_pace: boolean; actual_daily: number; required_daily: number; days_to_deadline: number | null; required_daily_to_deadline: number | null };
};

const fmtInt = (n: number | null | undefined) => (n == null || !isFinite(n) ? '—' : Math.round(n).toLocaleString());
const fmtTime = (s: string | null | undefined) => (s ? new Date(s).toLocaleString('en-US', { timeZone: 'America/Denver', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' }) + ' MT' : '—');
const denverToday = () => new Date().toLocaleDateString('en-CA', { timeZone: 'America/Denver' });

const STATUS_LABEL: Record<string, string> = {
  proposed: 'Decided, not yet run', held: 'Held — not run', skipped: 'Skipped', executed: 'Ran', failed: 'Failed',
  started: 'Started, never finished', succeeded: 'Succeeded',
};
const statusColor = (s: string) =>
  s === 'executed' || s === 'succeeded' ? colors.success : s === 'failed' ? colors.danger : s === 'held' || s === 'started' ? colors.warning : colors.idle;

async function getJSON<T>(url: string): Promise<T> {
  const r = await apiFetch(url);
  const body = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error((body as { error?: string }).error || `HTTP ${r.status}`);
  return body as T;
}

const Json: React.FC<{ v: unknown }> = ({ v }) =>
  v == null ? <span style={{ color: colors.textFaint }}>none</span> : (
    <pre style={{ margin: 0, fontSize: 11, whiteSpace: 'pre-wrap', wordBreak: 'break-word', color: colors.text, maxHeight: 260, overflow: 'auto' }}>
      {JSON.stringify(v, null, 2)}
    </pre>
  );

const label: React.CSSProperties = { fontSize: 10, color: colors.textMuted, textTransform: 'uppercase', letterSpacing: 0.5, marginBottom: 4 };
const input: React.CSSProperties = {
  background: colors.panelBgSolid, color: colors.text, border: `1px solid ${colors.panelBorder}`, borderRadius: 6, padding: '5px 8px', fontSize: 12,
};

// ───────────────────────────── Decisions

const DecisionRow: React.FC<{ d: Decision }> = ({ d }) => {
  const [open, setOpen] = useState(false);
  const [full, setFull] = useState<Decision | null>(null);
  const [err, setErr] = useState('');
  const toggle = async () => {
    setOpen(o => !o);
    if (!full) {
      try { setFull(await getJSON<Decision>(`/api/mailing/agent-decisions/${encodeURIComponent(d.id)}`)); }
      catch (e) { setErr(String((e as Error).message)); }
    }
  };
  const x = full || d;
  return (
    <>
      <tr onClick={toggle} style={{ cursor: 'pointer' }}>
        <td style={tdStyle}>{d.decision_date}</td>
        <td style={tdStyle}>{d.agent}</td>
        <td style={tdStyle}>{d.kind}{d.actor === 'operator' && <Pill color={colors.pink} style={{ marginLeft: 6 }}>operator</Pill>}</td>
        <td style={tdStyle}><Pill color={statusColor(d.status)}>{STATUS_LABEL[d.status] || d.status}</Pill>{d.overridden_by && <Pill color={colors.pink} style={{ marginLeft: 6 }}>overridden</Pill>}</td>
        <td style={numTd}>{d.attempts}</td>
        <td style={tdStyle}>{d.policy_revision_id != null ? `rules #${d.policy_revision_id}` : <span style={{ color: colors.textFaint }}>file ({d.policy_source || 'no store'})</span>}</td>
        <td style={{ ...tdStyle, maxWidth: 420 }}>{d.why}</td>
        <td style={tdStyle}>{d.outcome != null ? 'yes' : '—'}</td>
      </tr>
      {open && (
        <tr>
          <td colSpan={8} style={{ ...tdStyle, background: alpha(colors.indigo400, '0d') }}>
            {err && <SectionError label="Decision" error={err} />}
            <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(280px, 1fr))', gap: 16 }}>
              <div>
                <div style={label}>What it proposed</div>
                <Json v={x.proposed} />
                <div style={{ ...label, marginTop: 10 }}>What else it considered</div>
                <Json v={x.alternatives} />
                <div style={{ ...label, marginTop: 10 }}>Under which rules</div>
                <div style={{ fontSize: 12 }}>
                  Scope rules {x.policy_revision_id != null ? `#${x.policy_revision_id}` : 'not from the store'} · shared rules {x.global_revision_id != null ? `#${x.global_revision_id}` : '—'} · read from {x.policy_source || '—'} · lane switch {x.lane_mode || '—'}
                </div>
                <div style={{ ...label, marginTop: 10 }}>What it looked at</div>
                <Json v={x.input_snapshot} />
              </div>
              <div>
                <div style={label}>What happened ({x.attempts} attempt{x.attempts === 1 ? '' : 's'})</div>
                {!x.receipts?.length ? <div style={{ fontSize: 12, color: colors.textFaint }}>{d.status === 'held' ? 'Held — nothing was run.' : 'Nothing has run yet.'}</div> : (
                  <table style={tableStyle}><thead><tr><th style={numTh}>Attempt</th><th style={thStyle}>Result</th><th style={thStyle}>Started</th><th style={thStyle}>Finished</th><th style={thStyle}>Change ledger</th></tr></thead>
                    <tbody>{x.receipts.map(rc => (
                      <tr key={rc.attempt}>
                        <td style={numTd}>{rc.attempt}</td>
                        <td style={tdStyle}><Pill color={statusColor(rc.status)}>{STATUS_LABEL[rc.status] || rc.status}</Pill>{rc.error && <div style={{ fontSize: 11, color: colors.dangerText }}>{rc.error}</div>}</td>
                        <td style={tdStyle}>{fmtTime(rc.started_at)}</td>
                        <td style={tdStyle}>{fmtTime(rc.finished_at)}</td>
                        <td style={tdStyle}>{rc.ledger_id || '—'}</td>
                      </tr>))}</tbody></table>
                )}
                {x.receipts?.some(rc => rc.changed != null) && <><div style={{ ...label, marginTop: 10 }}>What it changed (last attempt)</div><Json v={[...(x.receipts || [])].reverse().find(rc => rc.changed != null)?.changed} /></>}
              </div>
              <div>
                <div style={label}>How it turned out</div>
                {x.outcome == null
                  ? <div style={{ fontSize: 12, color: colors.textFaint }}>Not measured yet{x.check_date ? ` — due ${x.check_date}` : ''}.</div>
                  : <><Json v={x.outcome} /><div style={{ fontSize: 11, color: colors.textMuted, marginTop: 4 }}>recorded {fmtTime(x.outcome_at)} by {x.outcome_by}</div></>}
                {x.override_of && <div style={{ fontSize: 12, marginTop: 10 }}>Overrides decision {x.override_of} ({x.actor_name}).</div>}
                {x.overridden_by && <div style={{ fontSize: 12, marginTop: 10 }}>Overridden by decision {x.overridden_by}.</div>}
                <div style={{ fontSize: 11, color: colors.textFaint, marginTop: 10 }}>id {x.id} · key {x.idempotency_key}</div>
              </div>
            </div>
          </td>
        </tr>
      )}
    </>
  );
};

const DecisionsView: React.FC = () => {
  const [date, setDate] = useState(denverToday());
  const [agent, setAgent] = useState('');
  const [status, setStatus] = useState('');
  const [rows, setRows] = useState<Decision[] | null>(null);
  const [err, setErr] = useState('');
  const load = useCallback(async () => {
    setErr('');
    const q = new URLSearchParams({ limit: '500' });
    if (date) q.set('date', date);
    if (agent) q.set('agent', agent);
    if (status) q.set('status', status);
    try { setRows((await getJSON<{ decisions: Decision[] }>(`/api/mailing/agent-decisions?${q}`)).decisions || []); }
    catch (e) { setErr(String((e as Error).message)); setRows([]); }
  }, [date, agent, status]);
  useEffect(() => { load(); }, [load]);
  const counts = useMemo(() => {
    const c: Record<string, number> = {};
    (rows || []).forEach(r => { c[r.status] = (c[r.status] || 0) + 1; });
    return c;
  }, [rows]);
  const agents = useMemo(() => Array.from(new Set((rows || []).map(r => r.agent))).sort(), [rows]);
  return (
    <Panel>
      <SectionHeader title="Decisions" icon={faGavel} right={
        <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
          <input type="date" value={date} onChange={e => setDate(e.target.value)} style={input} aria-label="Day" />
          <select value={agent} onChange={e => setAgent(e.target.value)} style={input} aria-label="Agent">
            <option value="">every agent</option>{agents.map(a => <option key={a} value={a}>{a}</option>)}
          </select>
          <select value={status} onChange={e => setStatus(e.target.value)} style={input} aria-label="Result">
            <option value="">every result</option>{['proposed', 'held', 'skipped', 'executed', 'failed'].map(s => <option key={s} value={s}>{STATUS_LABEL[s]}</option>)}
          </select>
          <button style={btnStyle} onClick={load}>Reload</button>
        </div>} />
      {err && <SectionError label="Decisions" error={err} onRetry={load} />}
      <div style={{ display: 'flex', gap: 20, marginBottom: 12 }}>
        <Stat label="Decisions" value={fmtInt(rows?.length ?? 0)} />
        {['executed', 'held', 'failed', 'proposed'].map(s => <Stat key={s} label={STATUS_LABEL[s]} value={fmtInt(counts[s] || 0)} color={statusColor(s)} />)}
      </div>
      {rows && rows.length === 0 && !err ? <EmptyState icon={faListCheck} title="No decisions recorded for this day" hint="The pipeline agent records each repair it runs or holds. Other agents are not wired yet." /> : (
        <table style={tableStyle}>
          <thead><tr><th style={thStyle}>Day</th><th style={thStyle}>Agent</th><th style={thStyle}>Kind</th><th style={thStyle}>Result</th><th style={numTh}>Attempts</th><th style={thStyle}>Rules</th><th style={thStyle}>Why</th><th style={thStyle}>Outcome</th></tr></thead>
          <tbody>{(rows || []).map(d => <DecisionRow key={d.id} d={d} />)}</tbody>
        </table>
      )}
    </Panel>
  );
};

// ───────────────────────────── Rules (policy)

const getPath = (doc: Record<string, unknown> | undefined, path: string): unknown =>
  path.split('.').reduce<unknown>((o, k) => (o && typeof o === 'object' ? (o as Record<string, unknown>)[k] : undefined), doc);
const setPath = (doc: Record<string, unknown>, path: string, v: unknown) => {
  const ks = path.split('.');
  let o = doc;
  ks.slice(0, -1).forEach(k => { if (!o[k] || typeof o[k] !== 'object') o[k] = {}; o = o[k] as Record<string, unknown>; });
  o[ks[ks.length - 1]] = v;
};
const show = (v: unknown) => (v === undefined ? '(absent)' : JSON.stringify(v));
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);
const isStructured = (t: string) => t === 'map_int' || t === 'map_date' || t === 'json';

// One editor value per registry key, as text; parsed back to the key's type when saving.
const toText = (k: PolicyKey, v: unknown): string => {
  if (v === null || v === undefined) return '';
  if (k.type === 'string_list') return (v as unknown[]).join(', ');
  if (isStructured(k.type)) return JSON.stringify(v, null, 2);
  return String(v);
};
const fromText = (k: PolicyKey, s: string): { v?: unknown; err?: string; absent?: boolean } => {
  const t = s.trim();
  if (t === '') return k.nullable ? { v: null } : k.required ? { err: 'required' } : { absent: true };
  switch (k.type) {
    case 'int': case 'number': {
      const n = Number(t);
      if (!isFinite(n)) return { err: 'not a number' };
      if (k.type === 'int' && !Number.isInteger(n)) return { err: 'whole number only' };
      if (k.min != null && n < k.min) return { err: `at least ${k.min}` };
      if (k.max != null && n > k.max) return { err: `at most ${k.max}` };
      return { v: n };
    }
    case 'bool': return t === 'true' || t === 'false' ? { v: t === 'true' } : { err: 'true or false' };
    case 'enum': return k.enum?.includes(t) ? { v: t } : { err: `one of ${k.enum?.join(', ')}` };
    case 'date': return /^\d{4}-\d{2}-\d{2}$/.test(t) ? { v: t } : { err: 'YYYY-MM-DD' };
    case 'hhmm': return /^([01]\d|2[0-3]):[0-5]\d$/.test(t) ? { v: t } : { err: 'HH:MM (24h)' };
    case 'string_list': {
      const l = t.split(',').map(x => x.trim()).filter(Boolean);
      const bad = k.enum ? l.filter(x => !k.enum!.includes(x)) : [];
      return bad.length ? { err: `not allowed: ${bad.join(', ')}` } : { v: l };
    }
    case 'map_int': case 'map_date': case 'json':
      try { return { v: JSON.parse(t) }; } catch { return { err: 'not valid JSON' }; }
    default: return { v: t };
  }
};

const PolicyView: React.FC = () => {
  const [scopes, setScopes] = useState<string[]>([]);
  const [scope, setScope] = useState('global');
  const [keys, setKeys] = useState<PolicyKey[]>([]);
  const [cur, setCur] = useState<Revision | null>(null);
  const [hist, setHist] = useState<Revision[]>([]);
  const [text, setText] = useState<Record<string, string>>({});
  const [editor, setEditor] = useState('');
  const [reason, setReason] = useState('');
  const [compare, setCompare] = useState<number | null>(null);
  const [err, setErr] = useState('');
  const [msg, setMsg] = useState('');
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    setErr(''); setMsg('');
    try {
      const reg = await getJSON<{ scopes: string[]; keys: PolicyKey[] }>(`/api/mailing/agent-policy/registry?scope=${encodeURIComponent(scope)}`);
      setScopes(reg.scopes || []);
      setKeys(reg.keys || []);
      const r = await apiFetch(`/api/mailing/agent-policy/${encodeURIComponent(scope)}`);
      const c = r.status === 404 ? null : r.ok ? (await r.json()) as Revision : null;
      if (!r.ok && r.status !== 404) throw new Error(`current rules: HTTP ${r.status}`);
      setCur(c);
      setText(Object.fromEntries((reg.keys || []).map(k => [k.key, toText(k, getPath(c?.document, k.key))])));
      const h = await getJSON<{ revisions: Revision[] }>(`/api/mailing/agent-policy/${encodeURIComponent(scope)}/history`);
      setHist(h.revisions || []);
      setCompare(null);
    } catch (e) { setErr(String((e as Error).message)); }
  }, [scope]);
  useEffect(() => { load(); }, [load]);

  const parsed = useMemo(() => {
    const doc: Record<string, unknown> = JSON.parse(JSON.stringify(cur?.document || {}));
    const problems: Record<string, string> = {};
    keys.forEach(k => {
      if (k.locked) return;
      const p = fromText(k, text[k.key] ?? '');
      if (p.err) problems[k.key] = p.err;
      else if (p.absent) { const parent = k.key.includes('.') ? getPath(doc, k.key.slice(0, k.key.lastIndexOf('.'))) as Record<string, unknown> | undefined : doc; if (parent) delete parent[k.key.split('.').pop()!]; }
      else setPath(doc, k.key, p.v);
    });
    return { doc, problems };
  }, [cur, keys, text]);
  const changes = useMemo(() => keys.filter(k => !k.locked && !parsed.problems[k.key] && !same(getPath(cur?.document, k.key), getPath(parsed.doc, k.key))), [keys, cur, parsed]);
  const cmpRev = hist.find(h => h.revision_id === compare) || null;
  const cmpChanges = useMemo(() => (cmpRev ? keys.filter(k => !same(getPath(cmpRev.document, k.key), getPath(cur?.document, k.key))) : []), [cmpRev, keys, cur]);

  const post = async (path: string, body: Record<string, unknown>) => {
    setBusy(true); setErr(''); setMsg('');
    try {
      const r = await apiFetch(path, { method: 'POST', body: JSON.stringify(body) });
      const out = await r.json().catch(() => ({}));
      if (r.status === 409) throw new Error(`Someone saved a newer version (#${(out as { current_revision_id?: number }).current_revision_id}) while you were editing. Reload, re-apply your change, and save again.`);
      if (r.status === 400 && (out as { problems?: string[] }).problems) throw new Error(`The server refused it: ${(out as { problems: string[] }).problems.join('; ')}`);
      if (!r.ok) throw new Error((out as { error?: string }).error || `HTTP ${r.status}`);
      await load();
      setMsg(`Saved as version #${(out as Revision).revision_id}. Agents pick it up at their next run; a run already going keeps the version it started with.`);
    } catch (e) { setErr(String((e as Error).message)); }
    setBusy(false);
  };
  const save = () => post(`/api/mailing/agent-policy/${encodeURIComponent(scope)}`, { document: parsed.doc, parent_revision_id: cur?.revision_id ?? null, editor, reason });
  const rollback = (to: number) => post(`/api/mailing/agent-policy/${encodeURIComponent(scope)}/rollback`, { to_revision_id: to, parent_revision_id: cur?.revision_id ?? null, editor, reason });
  const canSave = !busy && changes.length > 0 && Object.keys(parsed.problems).length === 0 && editor.trim() !== '' && reason.trim() !== '';

  return (
    <>
      <Panel>
        <SectionHeader title="Rules the agents run under" icon={faScaleBalanced} right={
          <div style={{ display: 'flex', gap: 8 }}>
            <select value={scope} onChange={e => setScope(e.target.value)} style={input} aria-label="Rule set">
              {(scopes.length ? scopes : ['global', 'pipeline']).map(s => <option key={s} value={s}>{s === 'global' ? 'shared (every agent)' : `${s} agent`}</option>)}
            </select>
            <button style={btnStyle} onClick={load}><span>Reload</span></button>
          </div>} />
        {err && <SectionError label="Rules" error={err} />}
        {msg && <div style={{ fontSize: 12, color: colors.successText, marginBottom: 8 }}>{msg}</div>}
        <div style={{ display: 'flex', gap: 20, marginBottom: 12 }}>
          <Stat label="Current version" value={cur ? `#${cur.revision_id}` : 'none'} sub={cur ? `${fmtTime(cur.created_at)} by ${cur.editor}` : 'the agent reads its file until a version is saved'} />
          <Stat label="Rules" value={keys.length} sub={`${keys.filter(k => k.locked).length} locked (change only with a code release)`} />
        </div>
        {cur && <div style={{ fontSize: 12, color: colors.textMuted, marginBottom: 10 }}>Why the current version: {cur.reason}</div>}
        <table style={tableStyle}>
          <thead><tr><th style={thStyle}>Rule</th><th style={thStyle}>Value</th><th style={thStyle}>Allowed</th><th style={thStyle}>What it does · who reads it</th></tr></thead>
          <tbody>{keys.map(k => {
            const changed = changes.includes(k);
            return (
              <tr key={k.key} style={changed ? { background: alpha(colors.warning, '14') } : undefined}>
                <td style={{ ...tdStyle, fontFamily: 'monospace', whiteSpace: 'nowrap' }}>{k.key}</td>
                <td style={tdStyle}>
                  {k.locked ? <span style={{ fontSize: 12, color: colors.textMuted }} title="locked">{toText(k, getPath(cur?.document, k.key)).slice(0, 120) || '—'}{toText(k, getPath(cur?.document, k.key)).length > 120 ? '…' : ''}</span>
                    : k.type === 'enum' || k.type === 'bool'
                      ? <select style={input} value={text[k.key] ?? ''} onChange={e => setText(t => ({ ...t, [k.key]: e.target.value }))}>
                          {(k.nullable || !k.required) && <option value="">{k.nullable ? 'none' : '(absent)'}</option>}
                          {(k.type === 'bool' ? ['true', 'false'] : k.enum || []).map(o => <option key={o} value={o}>{o}</option>)}
                        </select>
                      : isStructured(k.type)
                        ? <textarea style={{ ...input, width: 320, minHeight: 70, fontFamily: 'monospace' }} value={text[k.key] ?? ''} onChange={e => setText(t => ({ ...t, [k.key]: e.target.value }))} />
                        : <input style={{ ...input, width: k.type === 'string_list' ? 320 : 140 }} value={text[k.key] ?? ''} onChange={e => setText(t => ({ ...t, [k.key]: e.target.value }))} />}
                  {parsed.problems[k.key] && <div style={{ fontSize: 11, color: colors.dangerText }}>{parsed.problems[k.key]}</div>}
                </td>
                <td style={{ ...tdStyle, fontSize: 11, color: colors.textMuted }}>
                  {k.type}{k.min != null || k.max != null ? ` ${k.min ?? ''}–${k.max ?? ''}` : ''}{k.enum && k.type !== 'enum' ? ` of ${k.enum.join(', ')}` : ''}{k.nullable ? ' · may be empty' : ''}{k.required ? '' : ' · optional'}{k.locked ? ' · locked' : ''}
                </td>
                <td style={{ ...tdStyle, fontSize: 12 }}>{k.description}<div style={{ fontSize: 11, color: colors.textFaint }}>{k.reader}</div></td>
              </tr>);
          })}</tbody>
        </table>
      </Panel>

      <Panel>
        <SectionHeader title={`Your change (${changes.length})`} icon={faCodeCompare} />
        {changes.length === 0 ? <div style={{ fontSize: 12, color: colors.textFaint }}>Edit a value above to see it here before saving.</div> : (
          <table style={tableStyle}><thead><tr><th style={thStyle}>Rule</th><th style={thStyle}>Now</th><th style={thStyle}>After saving</th></tr></thead>
            <tbody>{changes.map(k => <tr key={k.key}><td style={{ ...tdStyle, fontFamily: 'monospace' }}>{k.key}</td><td style={tdStyle}>{show(getPath(cur?.document, k.key))}</td><td style={tdStyle}>{show(getPath(parsed.doc, k.key))}</td></tr>)}</tbody></table>
        )}
        <div style={{ display: 'flex', gap: 8, marginTop: 10, alignItems: 'center', flexWrap: 'wrap' }}>
          <input style={{ ...input, width: 160 }} placeholder="Your name" value={editor} onChange={e => setEditor(e.target.value)} aria-label="Your name" />
          <input style={{ ...input, width: 360 }} placeholder="Why (kept with the version)" value={reason} onChange={e => setReason(e.target.value)} aria-label="Why" />
          <button style={{ ...btnStyle, opacity: canSave ? 1 : 0.5 }} disabled={!canSave} onClick={save}>Save as a new version</button>
          <span style={{ fontSize: 11, color: colors.textMuted }}>Saving never edits an old version. The database refuses a value outside the allowed range, whoever sends it.</span>
        </div>
      </Panel>

      <Panel>
        <SectionHeader title="History" icon={faRotate} />
        {hist.length === 0 ? <div style={{ fontSize: 12, color: colors.textFaint }}>No versions saved for this rule set yet.</div> : (
          <table style={tableStyle}><thead><tr><th style={numTh}>Version</th><th style={thStyle}>Saved</th><th style={thStyle}>By</th><th style={thStyle}>Why</th><th style={thStyle}></th></tr></thead>
            <tbody>{hist.map(h => (
              <tr key={h.revision_id}>
                <td style={numTd}>#{h.revision_id}{h.revision_id === cur?.revision_id && <Pill color={colors.success} style={{ marginLeft: 6 }}>current</Pill>}</td>
                <td style={tdStyle}>{fmtTime(h.created_at)}</td>
                <td style={tdStyle}>{h.editor}</td>
                <td style={{ ...tdStyle, maxWidth: 420 }}>{h.reason}</td>
                <td style={tdStyle}>{h.revision_id !== cur?.revision_id && <>
                  <button style={btnStyle} onClick={() => setCompare(compare === h.revision_id ? null : h.revision_id)}>{compare === h.revision_id ? 'Hide' : 'Compare with current'}</button>{' '}
                  <button style={{ ...btnStyle, opacity: editor && reason && !busy ? 1 : 0.5 }} disabled={!editor || !reason || busy} title="Needs your name and a why above" onClick={() => rollback(h.revision_id)}>Go back to this version</button>
                </>}</td>
              </tr>))}</tbody></table>
        )}
        {cmpRev && (
          <div style={{ marginTop: 10 }}>
            <div style={label}>Version #{cmpRev.revision_id} compared with current #{cur?.revision_id}: {cmpChanges.length} rule{cmpChanges.length === 1 ? '' : 's'} differ</div>
            <table style={tableStyle}><thead><tr><th style={thStyle}>Rule</th><th style={thStyle}>In #{cmpRev.revision_id}</th><th style={thStyle}>Current</th></tr></thead>
              <tbody>{cmpChanges.map(k => <tr key={k.key}><td style={{ ...tdStyle, fontFamily: 'monospace' }}>{k.key}</td><td style={tdStyle}>{show(getPath(cmpRev.document, k.key))}</td><td style={tdStyle}>{show(getPath(cur?.document, k.key))}</td></tr>)}</tbody></table>
          </div>
        )}
      </Panel>
    </>
  );
};

// ───────────────────────────── Conflicts

type Conflict = { kind: string; title: string; winner: string; displaced: string; owner: string; recoverBy: string; detail: string };

const ConflictsView: React.FC = () => {
  const [deals, setDeals] = useState<Deal[] | null>(null);
  const [glob, setGlob] = useState<Revision | null>(null);
  const [err, setErr] = useState('');
  const load = useCallback(async () => {
    setErr('');
    try {
      const [d, g] = await Promise.all([
        getJSON<{ deals: Deal[] }>('/api/mailing/cpm-planner/deals'),
        apiFetch('/api/mailing/agent-policy/global').then(async r => (r.ok ? (await r.json()) as Revision : null)),
      ]);
      setDeals(d.deals || []); setGlob(g);
    } catch (e) { setErr(String((e as Error).message)); setDeals([]); }
  }, []);
  useEffect(() => { load(); }, [load]);

  const precedence = (glob?.document?.conflict_precedence as string[] | undefined) || [];
  const owner = (glob?.document?.conflict_owner as string | undefined) || 'operator';
  const rank = (k: string) => { const i = precedence.indexOf(k); return i < 0 ? 99 : i; };

  const conflicts = useMemo<Conflict[]>(() => {
    const out: Conflict[] = [];
    const active = (deals || []).filter(d => d.status === 'active');
    // 1 — a CPM deal that cannot finish by its end date at the pace it is getting. It collides with whatever limits
    //     its volume (touch cap, lane levels): the earlier kind in the precedence order keeps its limit.
    const capWins = rank('touch_cap') < rank('cpm_commitment');
    active.forEach(d => {
      const p = d.progress;
      if (!p || !d.end_date || p.required_daily_to_deadline == null) return;
      if (p.required_daily_to_deadline <= p.actual_daily) return;
      out.push({
        kind: 'CPM deadline at risk', title: d.name,
        winner: capWins ? 'touch cap and lane levels' : 'the CPM deal',
        displaced: capWins ? `the CPM deal (needs ${fmtInt(p.required_daily_to_deadline)}/day, getting ${fmtInt(p.actual_daily)}/day)` : 'touch cap and lane levels',
        owner, recoverBy: d.end_date,
        detail: `${p.days_to_deadline ?? '—'} day(s) left · short by ${fmtInt(p.required_daily_to_deadline - p.actual_daily)}/day`,
      });
    });
    // 2 — two active deals on the same offer compete for the same people and the same sends; precedence cannot rank
    //     two commitments of the same kind, so the owner decides. Recovery date = the earlier end date.
    const byOffer = new Map<string, Deal[]>();
    active.filter(d => d.offer_id).forEach(d => byOffer.set(d.offer_id, [...(byOffer.get(d.offer_id) || []), d]));
    byOffer.forEach(ds => {
      if (ds.length < 2) return;
      const ends = ds.map(d => d.end_date).filter(Boolean).sort();
      out.push({
        kind: 'Two deals on one offer', title: ds[0].offer_name || ds[0].offer_id,
        winner: 'not decided by the rules (same kind)', displaced: ds.map(d => d.name).join(' vs '),
        owner, recoverBy: ends[0] || 'no end date set',
        detail: `${ds.length} active deals; their sends and conversions are counted against each other`,
      });
    });
    return out;
  }, [deals, owner, precedence.join('|')]); // eslint-disable-line react-hooks/exhaustive-deps

  return (
    <>
      <Panel>
        <SectionHeader title="Where commitments collide" icon={faScaleBalanced} right={<button style={btnStyle} onClick={load}>Reload</button>} />
        {err && <SectionError label="Conflicts" error={err} onRetry={load} />}
        <div style={{ fontSize: 12, color: colors.textMuted, marginBottom: 10 }}>
          Which wins: {precedence.length ? precedence.map((k, i) => <span key={k}>{i > 0 && ' › '}{k.replace(/_/g, ' ')}</span>) : <span>no shared rules saved</span>}.
          {' '}Earlier wins; the later one is pushed aside. Change the order under Rules (shared). Owner when the rules cannot decide: {owner}.
        </div>
        {deals && conflicts.length === 0 && !err ? <EmptyState icon={faListCheck} title="No collisions of the two kinds checked here" /> : (
          <table style={tableStyle}>
            <thead><tr><th style={thStyle}>Kind</th><th style={thStyle}>Commitment</th><th style={thStyle}>Wins</th><th style={thStyle}>Pushed aside</th><th style={thStyle}>Owner</th><th style={thStyle}>Recover by</th><th style={thStyle}>Detail</th></tr></thead>
            <tbody>{conflicts.map((c, i) => (
              <tr key={i}><td style={tdStyle}><Pill color={colors.warning}>{c.kind}</Pill></td><td style={tdStyle}>{c.title}</td><td style={tdStyle}>{c.winner}</td>
                <td style={tdStyle}>{c.displaced}</td><td style={tdStyle}>{c.owner}</td><td style={tdStyle}>{c.recoverBy}</td><td style={{ ...tdStyle, fontSize: 12 }}>{c.detail}</td></tr>))}</tbody>
          </table>
        )}
      </Panel>
      <Panel>
        <SectionHeader title="Collisions not checked yet" icon={faListCheck} />
        <ul style={{ fontSize: 12, color: colors.textMuted, margin: 0, paddingLeft: 18 }}>
          <li>One person planned for more touches across brands than the touch cap allows — needs a scan of the day's planned recipients, not built.</li>
          <li>A lane on hold while a CPM deal needs that lane's volume — there is no lane-to-deal mapping to compute it from.</li>
          <li>An offer mailing with missing or old advertiser suppression while its deal is behind — the per-offer suppression rules live on the offer suppression screen (release branch); join here once merged.</li>
        </ul>
      </Panel>
    </>
  );
};

// ───────────────────────────── page

const VIEWS = [{ key: 'decisions', label: 'Decisions' }, { key: 'rules', label: 'Rules' }, { key: 'conflicts', label: 'Conflicts' }];

const AgentDecisions: React.FC = () => {
  const [view, setView] = useState('decisions');
  return (
    <div>
      <SubNav items={VIEWS} active={view} onChange={setView} ariaLabel="Agent decisions views" />
      {view === 'decisions' && <DecisionsView />}
      {view === 'rules' && <PolicyView />}
      {view === 'conflicts' && <ConflictsView />}
    </div>
  );
};

export default AgentDecisions;
