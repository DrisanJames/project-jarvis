package worker

// Cross-brand touch cap — the ATOMIC admission backstop at enqueue (operator 2026-12-11/12: "Deploy the fix" ...
// "Get it correct and in place"; review 2026-11-27 item 2).
//
// The agent (agents/seslane/shadow.py) DECIDES who keeps which touches (1 newsletter + the best offers, CPM first)
// and marks the rest touch_capped every 15 minutes (POST /api/mailing/agents/touch-cap/apply). That tick is not
// atomic with admission: a cell refreshed after the tick (predispatch sibling, a late producer) can admit a person
// the tick never saw, and two such cells enqueued at the same moment can both admit them. This gate closes that:
// every row EnqueuePMTAWave is about to queue first claims one of the person's touches for the Denver day of the
// wave, in ONE atomic Redis script per batch:
//
//	key   tcap:{org}:{YYYY-MM-DD}:{subscriber}   (a SET of campaign ids, TTL 50h)
//	claim if the campaign is already a member -> admit (idempotent retry of the same campaign/wave)
//	      elif SCARD < cap                    -> SADD campaign, admit
//	      else                                -> deny (the plan row becomes touch_capped, never queued)
//
// Redis executes a script atomically, so two waves enqueuing the same person concurrently are serialised on the key:
// at cap-1, exactly one of them is admitted. Membership by campaign id (not a counter) makes a retried enqueue of the
// same campaign free, so a rolled-back enqueue transaction never double-counts on retry (the same reason
// CapChecker.ClaimWaveSlot uses an owner token). A claim left by a transaction that rolled back and is never retried
// stays counted: the error is toward FEWER touches, never more.
//
// ON only when ALL hold, else the enqueue path is byte-identical to before:
//   - agent_lane_modes touch_cap = 'live' for the wave's org (cached 30s);
//   - the setting s3://ignite-pmta-engine/jarvis-agents/control/touch_cap.json has been read at least once
//     (cached 60s; the last good read is kept on error) and the wave's Denver day >= its enforce_from;
//   - Redis is reachable. A Redis error FAILS OPEN for that batch (logged, counted on touchCapGateStats) — the agent
//     tick still caps; the gate never stops the send pool.
// The cap is setting.days[day] else setting.default (1..12); anything else = the gate is off for that day.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	touchCapGateLane    = "touch_cap"
	touchCapGateKeyTTL  = 50 * time.Hour
	touchCapGateModeTTL = 30 * time.Second
	touchCapGateConfTTL = 60 * time.Second
	touchCapGateMaxCap  = 12
	touchCapGateBatch   = 500
	// touchCapGateStatus is DISTINCT from the agent's touch_capped/touch_capped_rsv: the agent never restores it
	// (it is not one of its own marks), never counts it as a touch, and carries it to the next day from its daily
	// carry job (agents.seslane.shadow gate_denials) — review 2026-12-12 findings 4 and 6.
	touchCapGateStatus  = "touch_capped_gate"
	touchCapGateFetchTO = 2 * time.Second
)

var touchCapDenver = func() *time.Location {
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		return time.FixedZone("MST", -7*3600)
	}
	return loc
}()

// touchCapClaimScript: KEYS[1] = the org-day epoch key, KEYS[2..] = one key per subscriber; ARGV = owner (campaign id),
// cap, ttl seconds, a fresh epoch token. Returns {epoch, 1/0 per subscriber}. The epoch key is created once per
// org-day (SET NX): a process that later reads a DIFFERENT epoch knows the day's sets were lost (Redis restart or
// failover) and reports it (EpochResets, /health) — the sets restart empty, so the day under-counts from then on.
var touchCapClaimScript = redis.NewScript(`
local owner = ARGV[1]
local cap = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])
redis.call('SET', KEYS[1], ARGV[4], 'NX', 'EX', ttl)
local out = {redis.call('GET', KEYS[1])}
for i = 2, #KEYS do
  local k = KEYS[i]
  if redis.call('SISMEMBER', k, owner) == 1 then
    out[i] = 1
  elseif redis.call('SCARD', k) < cap then
    redis.call('SADD', k, owner)
    redis.call('EXPIRE', k, ttl)
    out[i] = 1
  else
    out[i] = 0
  end
end
return out`)

// TouchCapSetting is the agent's runtime setting document (agents.seslane.shadow touch_cap_setting).
type TouchCapSetting struct {
	Default     any            `json:"default"`
	Days        map[string]any `json:"days"`
	EnforceFrom string         `json:"enforce_from"`
}

// capFor: the day's cap, or 0 = gate off for that day. Pure.
func (s *TouchCapSetting) capFor(day string) int {
	if s == nil || s.EnforceFrom == "" || day < s.EnforceFrom {
		return 0 // no enforce_from = never armed from the server side
	}
	for _, v := range []any{s.Days[day], s.Default} {
		if n, ok := touchCapInt(v); ok {
			return n
		}
	}
	return 0
}

func touchCapInt(v any) (int, bool) {
	f, ok := v.(float64) // encoding/json numbers; bools/strings are refused like the agent refuses them
	if !ok || f != float64(int(f)) || f < 1 || f > touchCapGateMaxCap {
		return 0, false
	}
	return int(f), true
}

// TouchCapGate is wired once at boot (SetTouchCapGate); nil = off.
type TouchCapGate struct {
	db    *sql.DB
	rdb   redis.Scripter
	fetch func(ctx context.Context) ([]byte, error)
	now   func() time.Time

	mu       sync.Mutex
	modes    map[uuid.UUID]touchCapModeEntry
	conf     *TouchCapSetting
	confAt   time.Time
	confRead bool
	fetching bool
	confErr  string
	epochs   map[string]string // org:day -> the epoch token this process first saw (Redis-loss detection)

	Admitted, Denied, FailOpen, EpochResets atomic.Int64
}

type touchCapModeEntry struct {
	live bool
	at   time.Time
}

// NewTouchCapGate: fetch returns the setting document's bytes (S3 GetObject in production).
func NewTouchCapGate(db *sql.DB, rdb redis.Scripter, fetch func(ctx context.Context) ([]byte, error)) *TouchCapGate {
	return &TouchCapGate{db: db, rdb: rdb, fetch: fetch, now: time.Now, modes: map[uuid.UUID]touchCapModeEntry{},
		epochs: map[string]string{}}
}

// TouchCapS3Bucket / TouchCapS3Key: the agent's setting object (written by agents.seslane.shadow --touch-cap-set).
const (
	TouchCapS3Bucket = "ignite-pmta-engine"
	TouchCapS3Key    = "jarvis-agents/control/touch_cap.json"
)

// TouchCapS3Fetch reads the setting object (64 KiB limit).
func TouchCapS3Fetch(c *s3.Client) func(ctx context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		b, k := TouchCapS3Bucket, TouchCapS3Key
		out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: &b, Key: &k})
		if err != nil {
			return nil, err
		}
		defer out.Body.Close()
		return io.ReadAll(io.LimitReader(out.Body, 1<<16))
	}
}

var touchCapGatePtr atomic.Pointer[TouchCapGate]

// SetTouchCapGate installs the gate for every EnqueuePMTAWave caller (scheduler, SQS consumer). nil uninstalls.
func SetTouchCapGate(g *TouchCapGate) { touchCapGatePtr.Store(g) }

func currentTouchCapGate() *TouchCapGate { return touchCapGatePtr.Load() }

// TouchCapGateArmed: the installed gate's Armed (false when no gate is installed).
func TouchCapGateArmed(ctx context.Context) (bool, string) { return touchCapGatePtr.Load().Armed(ctx) }

func (g *TouchCapGate) live(ctx context.Context, org uuid.UUID) bool {
	now := g.now()
	g.mu.Lock()
	e, ok := g.modes[org]
	g.mu.Unlock()
	if ok && now.Sub(e.at) < touchCapGateModeTTL {
		return e.live
	}
	var mode string
	err := g.db.QueryRowContext(ctx, `SELECT mode FROM agent_lane_modes WHERE org_id = $1 AND lane = $2`, org, touchCapGateLane).Scan(&mode)
	live := err == nil && mode == "live"
	if err != nil && err != sql.ErrNoRows && ok {
		live = e.live // keep the last answer through a transient DB error
	}
	g.mu.Lock()
	g.modes[org] = touchCapModeEntry{live: live, at: now}
	g.mu.Unlock()
	return live
}

func (g *TouchCapGate) setting(ctx context.Context) *TouchCapSetting {
	now := g.now()
	g.mu.Lock()
	// Fresh, or another wave is already re-reading it (single flight): use what we have. The S3 read runs inside a
	// wave transaction, so it is bounded (touchCapGateFetchTO) and done by one caller at a time.
	if (g.confRead && now.Sub(g.confAt) < touchCapGateConfTTL) || g.fetching {
		c := g.conf
		g.mu.Unlock()
		return c
	}
	g.fetching = true
	g.mu.Unlock()
	fctx, cancel := context.WithTimeout(ctx, touchCapGateFetchTO)
	defer cancel()
	var next *TouchCapSetting
	raw, err := g.fetch(fctx)
	if err == nil {
		var s TouchCapSetting
		if jerr := json.Unmarshal(raw, &s); jerr == nil {
			next = &s
		} else {
			err = jerr
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fetching = false
	if err != nil {
		log.Printf("[TouchCapGate] setting unreadable (%v) — keeping the last good read (have=%v)", err, g.conf != nil)
		g.confAt, g.confRead, g.confErr = now, true, err.Error() // retry after the TTL, not on every wave
		return g.conf
	}
	g.conf, g.confAt, g.confRead, g.confErr = next, now, true, ""
	return next
}

// Prime reads the setting once at boot so the first waves never see "not read yet" (bounded by the fetch timeout).
func (g *TouchCapGate) Prime(ctx context.Context) { g.setting(ctx) }

// Armed: the gate is installed and the setting it last read arms some day (has enforce_from). The touch_cap lane may
// only be set live when this holds (agent_modes.go) — "installed" alone is not "armed" (review 2026-12-12 finding 3).
func (g *TouchCapGate) Armed(ctx context.Context) (bool, string) {
	if g == nil || g.rdb == nil || g.db == nil {
		return false, "gate not installed (no Redis at boot)"
	}
	g.mu.Lock()
	g.confAt = time.Time{} // force a fresh read for the decision
	g.mu.Unlock()
	s := g.setting(ctx)
	if s == nil || s.EnforceFrom == "" {
		return false, "touch cap setting " + TouchCapS3Key + " unreadable or has no enforce_from"
	}
	return true, "armed from " + s.EnforceFrom
}

// Status is the /health touch_cap_gate block: counters since boot + the setting this process holds.
func (g *TouchCapGate) Status() map[string]any {
	if g == nil {
		return map[string]any{"installed": false}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]any{"installed": g.rdb != nil && g.db != nil, "admitted": g.Admitted.Load(), "denied": g.Denied.Load(),
		"fail_open": g.FailOpen.Load(), "epoch_resets": g.EpochResets.Load(), "setting_error": g.confErr}
	if g.conf != nil {
		out["enforce_from"], out["default"], out["days"] = g.conf.EnforceFrom, g.conf.Default, g.conf.Days
	}
	if !g.confAt.IsZero() {
		out["setting_read_at"] = g.confAt.UTC().Format(time.RFC3339)
	}
	return out
}

// CurrentTouchCapGateStatus for /health.
func CurrentTouchCapGateStatus() map[string]any { return currentTouchCapGate().Status() }

// touchCapWave is the gate resolved for one wave: cap > 0 = claim before queueing.
type touchCapWave struct {
	g     *TouchCapGate
	org   uuid.UUID
	day   string
	owner string
	cap   int
	// decided: plan-row id -> admitted, filled one batch ahead of the enqueue loop.
	decided map[uuid.UUID]bool
}

// forWave resolves the gate for a wave; nil = off (the enqueue path is unchanged).
func (g *TouchCapGate) forWave(ctx context.Context, org, campaign uuid.UUID, waveAt time.Time) *touchCapWave {
	if g == nil || g.rdb == nil || g.db == nil {
		return nil
	}
	day := waveAt.In(touchCapDenver).Format("2006-01-02")
	if !g.live(ctx, org) {
		return nil
	}
	c := g.setting(ctx).capFor(day)
	if c <= 0 {
		return nil
	}
	return &touchCapWave{g: g, org: org, day: day, owner: campaign.String(), cap: c, decided: map[uuid.UUID]bool{}}
}

func (w *touchCapWave) key(sub uuid.UUID) string {
	return fmt.Sprintf("tcap:%s:%s:%s", w.org, w.day, sub)
}

// claim decides a batch of (plan-row id, subscriber) atomically and records the verdicts. Redis error = admit all.
func (w *touchCapWave) claim(ctx context.Context, planIDs, subs []uuid.UUID) {
	if len(planIDs) == 0 {
		return
	}
	keys := make([]string, len(subs)+1)
	keys[0] = fmt.Sprintf("tcap:%s:%s:epoch", w.org, w.day)
	for i, s := range subs {
		keys[i+1] = w.key(s)
	}
	raw, err := touchCapClaimScript.Run(ctx, w.g.rdb, keys, w.owner, w.cap, int(touchCapGateKeyTTL.Seconds()), uuid.NewString()).Slice()
	var res []int64
	if err == nil && len(raw) == len(planIDs)+1 {
		w.g.epochCheck(w.org.String()+":"+w.day, fmt.Sprint(raw[0]))
		for _, v := range raw[1:] {
			n, _ := v.(int64)
			res = append(res, n)
		}
	}
	if err != nil || len(res) != len(planIDs) {
		log.Printf("[TouchCapGate] claim failed for %d rows (campaign %s day %s): %v — admitting (fail open)", len(planIDs), w.owner, w.day, err)
		w.g.FailOpen.Add(int64(len(planIDs)))
		for _, id := range planIDs {
			w.decided[id] = true
		}
		return
	}
	for i, id := range planIDs {
		ok := res[i] == 1
		w.decided[id] = ok
		if ok {
			w.g.Admitted.Add(1)
		} else {
			w.g.Denied.Add(1)
		}
	}
}

// epochCheck remembers the first epoch this process saw for an org-day; a different one later = the day's sets were
// lost in Redis (restart/failover). Logged and counted on /health; the gate keeps working from the new, emptier sets.
func (g *TouchCapGate) epochCheck(orgDay, epoch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	prev, seen := g.epochs[orgDay]
	if !seen {
		g.epochs[orgDay] = epoch
		return
	}
	if prev != epoch {
		g.epochs[orgDay] = epoch
		g.EpochResets.Add(1)
		log.Printf("[TouchCapGate] EPOCH RESET %s: the day's touch sets were lost in Redis (restart/failover?) — admissions under-count from here; the agent tick still caps", orgDay)
	}
}

// admit: is plan row `id` (person `sub`) admitted? When undecided, claims it together with up to batch-1 of `ahead`
// (the next rows the loop will reach that already passed every PURE filter), so one script call covers a batch.
func (w *touchCapWave) admit(ctx context.Context, id, sub uuid.UUID, ahead func(max int) (ids, subs []uuid.UUID)) bool {
	if v, ok := w.decided[id]; ok {
		return v
	}
	ids, subs := []uuid.UUID{id}, []uuid.UUID{sub}
	if ahead != nil {
		more, moreSubs := ahead(touchCapGateBatch - 1)
		for i := range more {
			if _, done := w.decided[more[i]]; !done && more[i] != id {
				ids, subs = append(ids, more[i]), append(subs, moreSubs[i])
			}
		}
	}
	w.claim(ctx, ids, subs)
	return w.decided[id]
}
