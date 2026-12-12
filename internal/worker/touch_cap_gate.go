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
//	key   tc:{org first 8 hex}:{yymmdd}:{subscriber}  (a string of 8-byte campaign ids; EXAT end of Denver day + 2h)
//	claim if the campaign already holds a touch -> admit (idempotent retry of the same campaign/wave)
//	      elif held touches < cap               -> append the campaign, admit
//	      else                                  -> deny (the plan row becomes touch_capped_gate, never queued)
//	Staged arm: setting.brands (apex allow-list; empty = every brand) and setting.control_hex (subscriber-id first hex):
//	rows outside them are COUNTED, never denied.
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	touchCapGateLane = "touch_cap"
	// touchCapGateExpiryMargin: a person key expires at the END of its Denver day + this margin (absolute EXAT), not on a
	// sliding TTL — review 2026-12-12 #1: a 50h sliding TTL kept ~2.5 days of keys alive.
	touchCapGateExpiryMargin = 2 * time.Hour
	// touchCapGateCountOnly is the per-key cap passed for rows the gate must COUNT but never deny (out-of-scope brand
	// in a staged arm, canary control person).
	touchCapGateCountOnly = 1000
	touchCapGateModeTTL   = 30 * time.Second
	touchCapGateConfTTL   = 60 * time.Second
	touchCapGateMaxCap    = 12
	touchCapGateBatch     = 500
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

// touchCapClaimScript: KEYS[1] = the org-day epoch key, KEYS[2..] = one key per subscriber.
// ARGV[1] = owner (8 raw bytes of the campaign id), ARGV[2] = absolute expiry (unix s), ARGV[3] = a fresh epoch token,
// ARGV[4..] = the cap for each subscriber key (touchCapGateCountOnly = count, never deny).
// A person key's value is the concatenation of the 8-byte ids of the campaigns holding one of their touches (compact:
// <= 40 bytes at cap 5, an embstr — review 2026-12-12 #2). Returns {epoch, 1/0 per subscriber}. The epoch key is
// created once per org-day (SET NX): a process that later reads a DIFFERENT epoch knows the day's keys were lost
// (Redis restart or failover) and reports it (EpochResets, /health).
var touchCapClaimScript = redis.NewScript(`
local owner = ARGV[1]
local exat = ARGV[2]
redis.call('SET', KEYS[1], ARGV[3], 'NX', 'EXAT', exat)
local out = {redis.call('GET', KEYS[1])}
for i = 2, #KEYS do
  local k = KEYS[i]
  local cap = tonumber(ARGV[i + 2])
  local v = redis.call('GET', k)
  if not v then v = '' end
  local held = false
  for j = 1, #v, 8 do
    if string.sub(v, j, j + 7) == owner then held = true break end
  end
  if held then
    out[i] = 1
  elseif #v / 8 < cap then
    redis.call('SET', k, v .. owner, 'EXAT', exat)
    out[i] = 1
  else
    out[i] = 0
  end
end
return out`)

// touchCapExpiry: the end of Denver day `day` (DST-correct) + the margin, as unix seconds.
func touchCapExpiry(day string) int64 {
	d, err := time.ParseInLocation("2006-01-02", day, touchCapDenver)
	if err != nil {
		return time.Now().Add(26 * time.Hour).Unix()
	}
	return time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, touchCapDenver).Add(touchCapGateExpiryMargin).Unix()
}

// TouchCapSetting is the agent's runtime setting document (agents.seslane.shadow touch_cap_setting).
type TouchCapSetting struct {
	Default     any            `json:"default"`
	Days        map[string]any `json:"days"`
	EnforceFrom string         `json:"enforce_from"`
	// Brands (staged arm): the apex domains whose waves the gate may DENY on; absent/empty = every brand. Waves of
	// other brands are still COUNTED, so a person's touches everywhere count toward the cap.
	Brands []string `json:"brands"`
	// ControlHex (canary control): subscriber ids starting with one of these hex characters are counted, never denied.
	ControlHex []string `json:"control_hex"`
}

// inScope: may the gate deny on a wave from this sending domain? Pure.
func (s *TouchCapSetting) inScope(sendingDomain string) bool {
	if s == nil || len(s.Brands) == 0 {
		return true
	}
	parts := strings.Split(strings.Trim(strings.ToLower(sendingDomain), "."), ".")
	apex := strings.Join(parts[max(0, len(parts)-2):], ".")
	for _, b := range s.Brands {
		if strings.ToLower(strings.TrimSpace(b)) == apex {
			return true
		}
	}
	return false
}

// control: is this person in the canary control (counted, never denied)? Pure.
func (s *TouchCapSetting) control(sub uuid.UUID) bool {
	if s == nil {
		return false
	}
	first := sub.String()[:1]
	for _, h := range s.ControlHex {
		if strings.ToLower(strings.TrimSpace(h)) == first {
			return true
		}
	}
	return false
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

// TouchCapRedis is what the gate needs from Redis (*redis.Client satisfies it).
type TouchCapRedis interface {
	redis.Scripter
	Ping(ctx context.Context) *redis.StatusCmd
	Info(ctx context.Context, section ...string) *redis.StringCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
}

// TouchCapGate is wired once at boot (SetTouchCapGate); nil = off.
type TouchCapGate struct {
	db    *sql.DB
	rdb   TouchCapRedis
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

	Admitted, Denied, Counted, FailOpen, EpochResets atomic.Int64
	// evicted_keys from INFO stats (sampled every 60s by Watch): first sample and latest. Any growth = Redis is
	// evicting, and an evicted person key silently under-counts (review 2026-12-12 #3).
	evictedFirst, evictedLast atomic.Int64
	evictedSampled            atomic.Bool
}

type touchCapModeEntry struct {
	live bool
	at   time.Time
}

// NewTouchCapGate: fetch returns the setting document's bytes (S3 GetObject in production).
func NewTouchCapGate(db *sql.DB, rdb TouchCapRedis, fetch func(ctx context.Context) ([]byte, error)) *TouchCapGate {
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
	// Armed for today or the next Denver day (arming the evening before is the normal path: the day's counters
	// must start empty at midnight, never mid-day) — review 2026-12-12 #4.
	today := g.now().In(touchCapDenver)
	d0, d1 := today.Format("2006-01-02"), today.AddDate(0, 0, 1).Format("2006-01-02")
	if s.capFor(d0) <= 0 && s.capFor(d1) <= 0 {
		return false, fmt.Sprintf("setting gives no valid cap for %s or %s (enforce_from %s)", d0, d1, s.EnforceFrom)
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := g.rdb.Ping(pctx).Err(); err != nil { // reachable, not just configured — review #5
		return false, "redis unreachable: " + err.Error()
	}
	return true, "armed from " + s.EnforceFrom
}

// Watch samples INFO stats evicted_keys every interval until ctx ends (boot goroutine).
func (g *TouchCapGate) Watch(ctx context.Context, every time.Duration) {
	if g == nil || g.rdb == nil {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		g.sampleEvictions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (g *TouchCapGate) sampleEvictions(ctx context.Context) {
	ictx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := g.rdb.Info(ictx, "stats").Result()
	if err != nil {
		return
	}
	for _, line := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "evicted_keys:"); ok {
			n, perr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if perr != nil {
				return
			}
			if !g.evictedSampled.Load() {
				g.evictedFirst.Store(n)
				g.evictedSampled.Store(true)
			} else if n < g.evictedLast.Load() { // Redis counter reset (resize/restart): rebase, keep detecting growth
				g.evictedFirst.Store(n - (g.evictedLast.Load() - g.evictedFirst.Load()))
			} else if n > g.evictedLast.Load() {
				log.Printf("[TouchCapGate] REDIS EVICTING: evicted_keys %d -> %d — gate person keys may be under-counting", g.evictedLast.Load(), n)
			}
			g.evictedLast.Store(n)
			return
		}
	}
}

// SelfTest runs the production claim script on THIS Redis under a throw-away namespace: one synthetic person, `n`
// distinct campaigns, cap `cap`. Returns the per-campaign verdicts; the keys are deleted before returning. Touches no
// subscriber, no plan row, no real key.
func (g *TouchCapGate) SelfTest(ctx context.Context, n, cap int) ([]bool, error) {
	if g == nil || g.rdb == nil {
		return nil, fmt.Errorf("gate not installed")
	}
	ns := "tc:selftest:" + uuid.NewString()
	keys := []string{ns + ":epoch", ns + ":person"}
	defer g.rdb.Del(context.Background(), keys...)
	exp := time.Now().Add(10 * time.Minute).Unix()
	out := make([]bool, 0, n)
	for i := 0; i < n; i++ {
		owner := uuid.New()
		raw, err := touchCapClaimScript.Run(ctx, g.rdb, keys, string(owner[:8]), exp, uuid.NewString(), cap).Slice()
		if err != nil || len(raw) != 2 {
			return out, fmt.Errorf("claim %d: %v", i+1, err)
		}
		v, _ := raw[1].(int64)
		out = append(out, v == 1)
	}
	return out, nil
}

// Status is the /health touch_cap_gate block: counters since boot + the setting this process holds.
func (g *TouchCapGate) Status() map[string]any {
	if g == nil {
		return map[string]any{"installed": false}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]any{"installed": g.rdb != nil && g.db != nil, "admitted": g.Admitted.Load(), "denied": g.Denied.Load(),
		"counted_only": g.Counted.Load(), "fail_open": g.FailOpen.Load(), "epoch_resets": g.EpochResets.Load(),
		"setting_error": g.confErr}
	if g.evictedSampled.Load() {
		out["redis_evicted_keys"], out["redis_evicted_since_boot"] = g.evictedLast.Load(), g.evictedLast.Load()-g.evictedFirst.Load()
	}
	if g.conf != nil {
		out["enforce_from"], out["default"], out["days"] = g.conf.EnforceFrom, g.conf.Default, g.conf.Days
		out["brands"], out["control_hex"] = g.conf.Brands, g.conf.ControlHex
	}
	if !g.confAt.IsZero() {
		out["setting_read_at"] = g.confAt.UTC().Format(time.RFC3339)
	}
	return out
}

// TouchCapGateSelfTest: the installed gate's SelfTest (error when no gate is installed).
func TouchCapGateSelfTest(ctx context.Context, n, cap int) ([]bool, error) {
	return touchCapGatePtr.Load().SelfTest(ctx, n, cap)
}

// CurrentTouchCapGateStatus for /health.
func CurrentTouchCapGateStatus() map[string]any { return currentTouchCapGate().Status() }

// touchCapWave is the gate resolved for one wave: cap > 0 = claim before queueing.
type touchCapWave struct {
	g       *TouchCapGate
	org     uuid.UUID
	day     string
	owner   string // 8 raw bytes of the campaign id
	cap     int
	inScope bool             // false = staged arm, brand not armed yet: count only
	conf    *TouchCapSetting // for the canary control
	exat    int64
	// decided: plan-row id -> admitted, filled one batch ahead of the enqueue loop.
	decided map[uuid.UUID]bool
}

// forWave resolves the gate for a wave; nil = off (the enqueue path is unchanged).
func (g *TouchCapGate) forWave(ctx context.Context, org, campaign uuid.UUID, waveAt time.Time, sendingDomain string) *touchCapWave {
	if g == nil || g.rdb == nil || g.db == nil {
		return nil
	}
	day := waveAt.In(touchCapDenver).Format("2006-01-02")
	if !g.live(ctx, org) {
		return nil
	}
	conf := g.setting(ctx)
	c := conf.capFor(day)
	if c <= 0 {
		return nil
	}
	return &touchCapWave{g: g, org: org, day: day, owner: string(campaign[:8]), cap: c, inScope: conf.inScope(sendingDomain),
		conf: conf, exat: touchCapExpiry(day), decided: map[uuid.UUID]bool{}}
}

// prefix: tc:{first 8 hex of org}:{yymmdd}: — compact keys (review #2).
func (w *touchCapWave) prefix() string {
	return "tc:" + w.org.String()[:8] + ":" + strings.ReplaceAll(w.day[2:], "-", "") + ":"
}

func (w *touchCapWave) key(sub uuid.UUID) string { return w.prefix() + sub.String() }

// claim decides a batch of (plan-row id, subscriber) atomically and records the verdicts. Redis error = admit all.
func (w *touchCapWave) claim(ctx context.Context, planIDs, subs []uuid.UUID) {
	if len(planIDs) == 0 {
		return
	}
	keys := make([]string, len(subs)+1)
	args := make([]any, 0, len(subs)+3)
	args = append(args, w.owner, w.exat, uuid.NewString())
	keys[0] = w.prefix() + "epoch"
	countOnly := make([]bool, len(subs))
	for i, s := range subs {
		keys[i+1] = w.key(s)
		c := w.cap
		if !w.inScope || w.conf.control(s) {
			c, countOnly[i] = touchCapGateCountOnly, true
		}
		args = append(args, c)
	}
	raw, err := touchCapClaimScript.Run(ctx, w.g.rdb, keys, args...).Slice()
	var res []int64
	if err == nil && len(raw) == len(planIDs)+1 {
		w.g.epochCheck(w.org.String()+":"+w.day, fmt.Sprint(raw[0]))
		for _, v := range raw[1:] {
			n, _ := v.(int64)
			res = append(res, n)
		}
	}
	if err != nil || len(res) != len(planIDs) {
		log.Printf("[TouchCapGate] claim failed for %d rows (campaign %x day %s): %v — admitting (fail open)", len(planIDs), w.owner, w.day, err)
		w.g.FailOpen.Add(int64(len(planIDs)))
		for _, id := range planIDs {
			w.decided[id] = true
		}
		return
	}
	for i, id := range planIDs {
		ok := res[i] == 1
		w.decided[id] = ok
		switch {
		case !ok:
			w.g.Denied.Add(1)
		case countOnly[i]:
			w.g.Counted.Add(1)
		default:
			w.g.Admitted.Add(1)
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
