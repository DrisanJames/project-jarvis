package api

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

// sds_state_cache.go shares one per-sending-domain subscriber-state load
// between the finalizes of that domain.
//
// THE PROBLEM. Every finalize ran loadSDSStateForDomain:
//
//	SELECT subscriber_id::text, state, last_mailed_at, last_open_at, last_click_at
//	FROM mailing_subscriber_domain_state WHERE sending_domain = $1
//
// 1.6M–3.5M rows per legacy domain, 17.7 s mean (pg_stat_statements,
// 2026-12-01: 172k calls, 1.07 billion blocks read), re-read by every cell of
// the same domain — a board builds 3–6 cells per domain within minutes, and
// the pre-dispatch refresher re-finalizes each of them again. Each load also
// built a map[string]sdsRow of ~250 bytes per row.
//
// THE FIX. One load per domain per TTL (default 10 min), held as a sorted
// slice of 48-byte rows (binary search by subscriber uuid), shared by
// concurrent finalizes through singleflight.
//
// WHAT STALENESS MEANS — and what is done about it:
//
//   - last_mailed_at feeds the 20 h SA-2 gap and the per-ISP touch policy. A
//     stale value could admit a person mailed minutes ago, so it is NOT served
//     stale: on every cache hit a delta query re-reads the rows of this domain
//     whose last_mailed_at moved since shortly before the snapshot was taken
//     (index idx_sds_domain_last_mailed, a few thousand rows) and those rows
//     override the snapshot. If the delta fails the caller falls back to a
//     full uncached load. So the frequency rules see what an uncached load
//     would see. This relies on every writer stamping last_mailed_at with
//     the writing statement's NOW() (UpsertSDSSend, and the send-effects
//     write-behind's batched upsert — worker/send_effects_batcher.go, pinned
//     by TestSendEffects_SDSRulesMatchPerMessageStatement): a row is then
//     committed within its statement timeout (25 s) of the value it carries,
//     inside sdsDeltaMargin. Stamping the earlier SEND time instead would let
//     a late-landing row fall below the delta's lower bound.
//   - state (engaged/probe/cold/suppressed) and last_open_at/last_click_at can
//     be up to one TTL old for rows that were not mailed in between. Effects:
//     a recipient who became cold/suppressed in the last ≤10 min may still be
//     planned (unsubscribes, hard bounces and complaints are enforced
//     independently by the suppression hub at plan and at send time, so this
//     is ordering/eligibility for the SDS state machine only); a recipient who
//     opened in the last ≤10 min sorts by their previous engagement time.
//
// BOUNDS. At most SDS_STATE_CACHE_MAX_ROWS rows (default 6,000,000 ≈ 290 MB)
// are held across all domains; the least recently loaded snapshots are evicted
// first and a domain larger than the cap is served but never retained.
// Expired snapshots are released by a timer, not only on next access.
//
// Switches: SDS_STATE_CACHE_DISABLED=true (legacy per-finalize map),
// SDS_STATE_CACHE_TTL_SEC (600), SDS_STATE_CACHE_MAX_ROWS (6000000).

// sdsCompactRow is one subscriber's state. Times are Unix microseconds (the
// precision Postgres stores), 0 = NULL.
type sdsCompactRow struct {
	id         [16]byte
	lm, lo, lc int64
	state      uint8 // index into sdsSnapshot.states
}

// sdsSnapshot is an immutable, sorted load of one domain.
type sdsSnapshot struct {
	rows   []sdsCompactRow
	odd    map[string]sdsRow // rows whose id is not a uuid (never in prod)
	states []string
	// loadedAt is taken BEFORE the query started; the delta reads from
	// loadedAt - sdsDeltaMargin.
	loadedAt time.Time
	complete bool // false when the result set was cut short → never cached
}

func (s *sdsSnapshot) size() int { return len(s.rows) + len(s.odd) }

func microsOf(t sql.NullTime) int64 {
	if !t.Valid {
		return 0
	}
	return t.Time.UnixMicro()
}

func nullTimeOf(us int64) sql.NullTime {
	if us == 0 {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: time.UnixMicro(us), Valid: true}
}

func (s *sdsSnapshot) get(id string) (sdsRow, bool) {
	if s == nil {
		return sdsRow{}, false
	}
	u, err := uuid.Parse(id)
	if err != nil {
		r, ok := s.odd[id]
		return r, ok
	}
	i := sort.Search(len(s.rows), func(i int) bool { return bytes.Compare(s.rows[i].id[:], u[:]) >= 0 })
	if i >= len(s.rows) || s.rows[i].id != u {
		return sdsRow{}, false
	}
	c := s.rows[i]
	return sdsRow{state: s.states[c.state], lastMailedAt: nullTimeOf(c.lm), lastOpenAt: nullTimeOf(c.lo), lastClickAt: nullTimeOf(c.lc)}, true
}

// sdsStateView is what the planner reads. Exactly one of legacy / snap is the
// base; fresh (rows mailed since the snapshot) overrides snap.
type sdsStateView struct {
	legacy map[string]sdsRow
	snap   *sdsSnapshot
	fresh  map[string]sdsRow
}

func (v sdsStateView) get(id string) (sdsRow, bool) {
	if v.legacy != nil {
		r, ok := v.legacy[id]
		return r, ok
	}
	if r, ok := v.fresh[id]; ok {
		return r, true
	}
	return v.snap.get(id)
}

// size is the number of base rows (log line only).
func (v sdsStateView) size() int {
	if v.legacy != nil {
		return len(v.legacy)
	}
	if v.snap == nil {
		return len(v.fresh)
	}
	return v.snap.size()
}

const sdsDeltaMargin = 2 * time.Minute // covers app/DB clock skew and in-flight commits

type sdsCacheEntry struct {
	snap *sdsSnapshot
}

type sdsStateCacheT struct {
	mu      sync.Mutex
	entries map[string]*sdsCacheEntry
	sf      singleflight.Group

	hits, misses, deltaFallbacks, evictions int64
	now                                     func() time.Time
}

var sdsStateCache = &sdsStateCacheT{entries: make(map[string]*sdsCacheEntry), now: time.Now}

func sdsCacheDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("SDS_STATE_CACHE_DISABLED")), "true")
}

func sdsCacheEnvInt(name string, def, min, max int) int {
	if raw := strings.TrimSpace(os.Getenv(name)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n < min {
				n = min
			}
			if n > max {
				n = max
			}
			return n
		}
	}
	return def
}

func sdsCacheTTL() time.Duration {
	return time.Duration(sdsCacheEnvInt("SDS_STATE_CACHE_TTL_SEC", 600, 5, 3600)) * time.Second
}

func sdsCacheMaxRows() int {
	return sdsCacheEnvInt("SDS_STATE_CACHE_MAX_ROWS", 6000000, 0, 60000000)
}

// loadSDSStateView is the planner's entry point. Same gating and soft-fail
// contract as loadSDSStateForDomain; the cache only changes where the rows
// come from.
func loadSDSStateView(ctx context.Context, db dbQuerier, sendingDomain string, forced bool) sdsStateView {
	if sdsCacheDisabled() {
		return sdsStateView{legacy: loadSDSStateForDomain(ctx, db, sendingDomain, forced)}
	}
	if !sdsFilterEnabled() && !forced {
		return sdsStateView{legacy: map[string]sdsRow{}}
	}
	d := strings.ToLower(strings.TrimSpace(sendingDomain))
	if d == "" {
		return sdsStateView{legacy: map[string]sdsRow{}}
	}
	return sdsStateCache.view(ctx, db, d)
}

func (c *sdsStateCacheT) view(ctx context.Context, db dbQuerier, d string) sdsStateView {
	ttl := sdsCacheTTL()
	c.mu.Lock()
	c.purgeExpiredLocked(ttl)
	e := c.entries[d]
	c.mu.Unlock()

	if e != nil {
		// Cache hit: bring last_mailed_at up to date.
		fresh, err := loadSDSDelta(ctx, db, d, e.snap.loadedAt.Add(-sdsDeltaMargin))
		if err == nil {
			c.mu.Lock()
			c.hits++
			c.mu.Unlock()
			return sdsStateView{snap: e.snap, fresh: fresh}
		}
		log.Printf("[finalizer/sds] WARNING: delta read for domain=%q failed (%v) — falling back to a full uncached load", d, err)
		c.mu.Lock()
		c.deltaFallbacks++
		c.mu.Unlock()
		return sdsStateView{legacy: loadSDSStateForDomain(ctx, db, d, true)}
	}

	// Miss: concurrent finalizes of the same domain share ONE load. The load
	// is detached from the first caller's cancellation so a cancelled finalize
	// cannot fail its siblings.
	v, _, _ := c.sf.Do(d, func() (interface{}, error) {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
		defer cancel()
		snap := loadSDSSnapshot(lctx, db, d, c.now())
		if snap.complete {
			c.store(d, snap, ttl)
		}
		return snap, nil
	})
	c.mu.Lock()
	c.misses++
	c.mu.Unlock()
	snap, _ := v.(*sdsSnapshot)
	if snap == nil {
		snap = &sdsSnapshot{}
	}
	return sdsStateView{snap: snap}
}

func (c *sdsStateCacheT) store(d string, snap *sdsSnapshot, ttl time.Duration) {
	maxRows := sdsCacheMaxRows()
	if snap.size() > maxRows {
		return // larger than the whole budget: serve, never retain
	}
	c.mu.Lock()
	c.entries[d] = &sdsCacheEntry{snap: snap}
	total := 0
	for _, e := range c.entries {
		total += e.snap.size()
	}
	for total > maxRows {
		oldest := ""
		for k, e := range c.entries {
			if k == d {
				continue
			}
			if oldest == "" || e.snap.loadedAt.Before(c.entries[oldest].snap.loadedAt) {
				oldest = k
			}
		}
		if oldest == "" {
			break
		}
		total -= c.entries[oldest].snap.size()
		delete(c.entries, oldest)
		c.evictions++
	}
	c.mu.Unlock()
	// Release the memory when the snapshot expires even if no finalize ever
	// touches the cache again.
	time.AfterFunc(ttl+time.Second, func() {
		c.mu.Lock()
		c.purgeExpiredLocked(sdsCacheTTL())
		c.mu.Unlock()
	})
}

func (c *sdsStateCacheT) purgeExpiredLocked(ttl time.Duration) {
	now := c.now()
	for k, e := range c.entries {
		if now.Sub(e.snap.loadedAt) >= ttl {
			delete(c.entries, k)
		}
	}
}

// reset drops everything (tests).
func (c *sdsStateCacheT) reset() {
	c.mu.Lock()
	c.entries = make(map[string]*sdsCacheEntry)
	c.hits, c.misses, c.deltaFallbacks, c.evictions = 0, 0, 0, 0
	c.mu.Unlock()
}

// loadSDSSnapshot runs the full per-domain read into the compact form. A query
// error yields an empty, incomplete snapshot (the legacy soft-fail: the planner
// proceeds without the in-memory state filter); a result set cut short yields
// what was read, marked incomplete so it is never cached.
func loadSDSSnapshot(ctx context.Context, db dbQuerier, d string, startedAt time.Time) *sdsSnapshot {
	snap := &sdsSnapshot{loadedAt: startedAt}
	rows, err := db.QueryContext(ctx, `
		SELECT subscriber_id::text, state, last_mailed_at, last_open_at, last_click_at
		FROM mailing_subscriber_domain_state
		WHERE sending_domain = $1
	`, d)
	if err != nil {
		log.Printf("[finalizer/sds] WARNING: bulk SDS load for domain=%q failed: %v — proceeding without in-memory state filter", d, err)
		return snap
	}
	defer rows.Close()
	stateIdx := map[string]uint8{}
	for rows.Next() {
		var id string
		var state sql.NullString
		var lm, lo, lc sql.NullTime
		if err := rows.Scan(&id, &state, &lm, &lo, &lc); err != nil {
			continue
		}
		s := "probe"
		if state.Valid && state.String != "" {
			s = state.String
		}
		u, perr := uuid.Parse(id)
		if perr != nil {
			if snap.odd == nil {
				snap.odd = make(map[string]sdsRow)
			}
			snap.odd[id] = sdsRow{state: s, lastMailedAt: lm, lastOpenAt: lo, lastClickAt: lc}
			continue
		}
		si, ok := stateIdx[s]
		if !ok {
			if len(snap.states) >= 255 {
				// Not a real state vocabulary; keep the row exact off to the side.
				if snap.odd == nil {
					snap.odd = make(map[string]sdsRow)
				}
				snap.odd[id] = sdsRow{state: s, lastMailedAt: lm, lastOpenAt: lo, lastClickAt: lc}
				continue
			}
			si = uint8(len(snap.states))
			snap.states = append(snap.states, s)
			stateIdx[s] = si
		}
		snap.rows = append(snap.rows, sdsCompactRow{id: u, lm: microsOf(lm), lo: microsOf(lo), lc: microsOf(lc), state: si})
	}
	if err := rows.Err(); err != nil {
		log.Printf("[finalizer/sds] WARNING: SDS load for domain=%q cut short after %d rows (%v) — used for this finalize, not cached", d, len(snap.rows), err)
	} else {
		snap.complete = true
	}
	sort.Slice(snap.rows, func(i, j int) bool { return bytes.Compare(snap.rows[i].id[:], snap.rows[j].id[:]) < 0 })
	// odd rows whose uuid twin also exists cannot happen (one id, one form).
	return snap
}

// loadSDSDelta returns this domain's rows whose last_mailed_at moved after
// `since` — the rows a cached snapshot could be wrong about for the frequency
// rules. Served by idx_sds_domain_last_mailed (sending_domain, last_mailed_at).
func loadSDSDelta(ctx context.Context, db dbQuerier, d string, since time.Time) (map[string]sdsRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT subscriber_id::text, state, last_mailed_at, last_open_at, last_click_at
		FROM mailing_subscriber_domain_state
		WHERE sending_domain = $1 AND last_mailed_at > $2
	`, d, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]sdsRow)
	for rows.Next() {
		var id string
		var state sql.NullString
		var lm, lo, lc sql.NullTime
		if err := rows.Scan(&id, &state, &lm, &lo, &lc); err != nil {
			return nil, err
		}
		s := "probe"
		if state.Valid && state.String != "" {
			s = state.String
		}
		out[id] = sdsRow{state: s, lastMailedAt: lm, lastOpenAt: lo, lastClickAt: lc}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SDSStateCacheStatus is the /health view of the cache.
type SDSStateCacheStatus struct {
	Enabled        bool  `json:"enabled"`
	Domains        int   `json:"domains"`
	Rows           int   `json:"rows"`
	Hits           int64 `json:"hits"`
	Misses         int64 `json:"misses"`
	DeltaFallbacks int64 `json:"delta_fallbacks"`
	Evictions      int64 `json:"evictions"`
}

// CurrentSDSStateCacheStatus is a cheap in-memory snapshot.
func CurrentSDSStateCacheStatus() SDSStateCacheStatus {
	c := sdsStateCache
	c.mu.Lock()
	defer c.mu.Unlock()
	st := SDSStateCacheStatus{Enabled: !sdsCacheDisabled(), Domains: len(c.entries), Hits: c.hits, Misses: c.misses, DeltaFallbacks: c.deltaFallbacks, Evictions: c.evictions}
	for _, e := range c.entries {
		st.Rows += e.snap.size()
	}
	return st
}
