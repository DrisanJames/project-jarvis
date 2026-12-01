package worker

import (
	"container/list"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ContentSnapshot is one immutable, hash-addressed base creative shared by all
// queue rows of a wave. The body stored here is the campaign content AFTER
// sanitizeVariantURLsAtDispatch but BEFORE per-recipient fingerprint mutation —
// the mutation layer (mutateHTMLHash) is recomputed at
// send time from computeMutationSeed(subscriber_id, wave_id), which is
// deterministic, so the bytes on the wire are identical to the legacy
// copy-per-row path. See docs/CAMPAIGN_QUEUE_STORAGE_REDESIGN.md §5.
type ContentSnapshot struct {
	ID            uuid.UUID
	HTMLContent   string
	PlainContent  string
	ContentLocked bool
}

// computeContentHash addresses a snapshot by its full send-relevant identity.
// content_locked participates in the hash because it changes send-time
// behavior (mutation bypass): two campaigns with identical bodies but
// different lock flags must not collapse onto one snapshot row.
func computeContentHash(html, plain string, locked bool) string {
	h := sha256.New()
	h.Write([]byte(html))
	h.Write([]byte{0})
	h.Write([]byte(plain))
	h.Write([]byte{0})
	if locked {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ensureContentSnapshot returns the snapshot id for the given base content,
// inserting it if no row with the same content_hash exists yet.
//
// Runs on db (autocommit), NOT inside the wave-enqueue transaction, by design:
//   - the snapshot row is committed before any queue row referencing it,
//     preserving the crash-safety invariant even mid-wave;
//   - SELECT-first + ON CONFLICT DO NOTHING + re-SELECT never holds a row lock
//     on a shared snapshot, so concurrent waves reusing one creative don't
//     serialize on it (a DO UPDATE upsert would pin the row until commit).
//
// A snapshot orphaned by a wave-tx rollback is harmless: rows are immutable,
// deduped by hash, and reclaimed by future retention of unreferenced rows.
func ensureContentSnapshot(ctx context.Context, db *sql.DB, campaignID uuid.UUID, waveID string, html, plain string, locked bool) (uuid.UUID, error) {
	hash := computeContentHash(html, plain, locked)

	var id uuid.UUID
	err := db.QueryRowContext(ctx,
		`SELECT id FROM mailing_content_snapshots WHERE content_hash = $1`, hash,
	).Scan(&id)
	if err == nil {
		if touchContentSnapshot(ctx, db, id) {
			return id, nil
		}
		// The reused row was deleted by retention between the lookup and the
		// touch: fall through and re-insert it under a fresh id.
	} else if err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("snapshot lookup: %w", err)
	}

	var waveUUID interface{}
	if parsed, parseErr := uuid.Parse(waveID); parseErr == nil {
		waveUUID = parsed
	}
	err = db.QueryRowContext(ctx, `
		INSERT INTO mailing_content_snapshots
			(id, content_hash, campaign_id, wave_id, html_content, plain_content, content_locked)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (content_hash) DO NOTHING
		RETURNING id
	`, uuid.New(), hash, campaignID, waveUUID, html, plain, locked).Scan(&id)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return uuid.Nil, fmt.Errorf("snapshot insert: %w", err)
	}

	// Lost a concurrent-insert race: the other writer's row is committed by
	// the time the unique-index wait resolves, so this re-read must find it.
	if err := db.QueryRowContext(ctx,
		`SELECT id FROM mailing_content_snapshots WHERE content_hash = $1`, hash,
	).Scan(&id); err != nil {
		return uuid.Nil, fmt.Errorf("snapshot re-lookup after conflict: %w", err)
	}
	return id, nil
}

// touchContentSnapshot bumps last_used_at on hash reuse so the 30-day
// retention clock (DataCleanupWorker.cleanupContentSnapshots) restarts
// BEFORE the wave transaction inserts queue rows pointing at the snapshot —
// cleanup's NOT EXISTS cannot see those uncommitted rows. At most one write
// per snapshot per hour. Returns false only when the row is provably gone
// (deleted by retention after the caller's lookup); any other failure —
// e.g. the column not landed yet — returns true, i.e. today's behaviour.
func touchContentSnapshot(ctx context.Context, db *sql.DB, id uuid.UUID) bool {
	var got uuid.UUID
	err := db.QueryRowContext(ctx, `
		UPDATE mailing_content_snapshots SET last_used_at = NOW()
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '1 hour')
		RETURNING id
	`, id).Scan(&got)
	if err == nil {
		return true
	}
	if err != sql.ErrNoRows {
		log.Printf("[ContentSnapshot] reuse touch skipped snapshot=%s: %v", id, err)
		return true
	}
	// 0 rows: touched within the hour (fine) or deleted (must re-insert).
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM mailing_content_snapshots WHERE id = $1`, id).Scan(&one)
	if err == sql.ErrNoRows {
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Snapshot swap (redirect)
// ---------------------------------------------------------------------------

// snapshotRedirectDisabled is the kill switch for the snapshot swap. Set
// DISABLE_SNAPSHOT_REDIRECT=true to ignore superseded_by and cache snapshots
// for the life of the process (the pre-2026-12-01 behaviour, no extra reads).
func snapshotRedirectDisabled() bool {
	return os.Getenv("DISABLE_SNAPSHOT_REDIRECT") == "true"
}

// snapshotRedirectTTL is how often a cached snapshot re-checks superseded_by
// (one indexed PK read of a UUID column), i.e. the worst-case delay between
// an operator swap and the first corrected send on a task.
const snapshotRedirectTTL = 60 * time.Second

// maxSnapshotRedirectHops bounds a superseded_by chain (A→B→C…); deeper or
// cyclic chains fail the row rather than guess.
const maxSnapshotRedirectHops = 4

// errRedirectLookup marks a failure to READ the redirect of the snapshot the
// row itself points at (DB blip, or superseded_by not landed). Callers treat
// it as "no redirect known" and keep the original snapshot — exactly the
// pre-swap behaviour. Every other redirect error is a KNOWN redirect that
// cannot be honoured, and fails the row.
var errRedirectLookup = errors.New("snapshot redirect lookup failed")

// resolveSnapshotRedirect follows superseded_by from id to the snapshot that
// should actually be sent. Returns id itself when there is no redirect.
func resolveSnapshotRedirect(ctx context.Context, db *sql.DB, id uuid.UUID) (uuid.UUID, error) {
	cur := id
	seen := map[uuid.UUID]bool{id: true}
	for hop := 0; ; hop++ {
		var next uuid.NullUUID
		err := db.QueryRowContext(ctx,
			`SELECT superseded_by FROM mailing_content_snapshots WHERE id = $1`, cur,
		).Scan(&next)
		if err != nil {
			if hop == 0 {
				return id, fmt.Errorf("%w: %s: %v", errRedirectLookup, id, err)
			}
			return uuid.Nil, fmt.Errorf("snapshot %s redirects to %s which cannot be read: %w", id, cur, err)
		}
		if !next.Valid || next.UUID == uuid.Nil {
			return cur, nil
		}
		if seen[next.UUID] {
			return uuid.Nil, fmt.Errorf("snapshot %s redirect cycle at %s", id, next.UUID)
		}
		if hop+1 >= maxSnapshotRedirectHops {
			return uuid.Nil, fmt.Errorf("snapshot %s redirect chain longer than %d", id, maxSnapshotRedirectHops)
		}
		seen[next.UUID] = true
		cur = next.UUID
	}
}

// loadResolvedSnapshot loads the snapshot a queue row pointing at id must
// send: the body of id, or — when id has been superseded — the body of the
// end of its redirect chain. The returned snapshot's ID is the resolved one.
func loadResolvedSnapshot(ctx context.Context, db *sql.DB, id uuid.UUID) (*ContentSnapshot, error) {
	snap, err := loadContentSnapshot(ctx, db, id)
	if err != nil || snapshotRedirectDisabled() {
		return snap, err
	}
	final, rerr := resolveSnapshotRedirect(ctx, db, id)
	if rerr != nil {
		if errors.Is(rerr, errRedirectLookup) {
			log.Printf("[ContentSnapshot] %v — sending original", rerr)
			return snap, nil
		}
		return nil, rerr
	}
	if final == id {
		return snap, nil
	}
	return loadContentSnapshot(ctx, db, final)
}

// renderSnapshotBody reproduces, at send time, exactly what the legacy enqueue
// path stored per-row: the per-recipient hash mutation, with mutation bypassed
// for content-locked campaigns. Any change to this ordering breaks byte-for-byte
// equivalence with rows enqueued before the snapshot cutover.
func renderSnapshotBody(snap *ContentSnapshot, subscriberID uuid.UUID, waveID string) string {
	html := snap.HTMLContent
	if !snap.ContentLocked {
		html = mutateHTMLHash(html, computeMutationSeed(subscriberID, waveID))
	}
	return html
}

// ---------------------------------------------------------------------------
// In-process snapshot cache (LRU + singleflight)
// ---------------------------------------------------------------------------

type snapshotCall struct {
	done chan struct{}
	snap *ContentSnapshot
	err  error
}

type snapshotCacheEntry struct {
	id   uuid.UUID
	snap *ContentSnapshot
	// checkedAt is when superseded_by was last read for id (load or
	// revalidation). Only consulted while the snapshot redirect is enabled.
	checkedAt time.Time
}

// SnapshotCache caches loaded snapshots so N send workers claiming the same
// wave don't each fetch the (potentially large) body from Postgres. Loads are
// singleflighted per snapshot id: at wave start, the first claimer performs
// the one DB read and every concurrent claimer waits on it.
type SnapshotCache struct {
	mu       sync.Mutex
	max      int
	entries  map[uuid.UUID]*list.Element
	lru      *list.List // front = most recently used
	inflight map[uuid.UUID]*snapshotCall
	now      func() time.Time // injectable clock (tests)
}

// defaultSnapshotCacheSize bounds resident bodies. Snapshots are ~15KB-200KB;
// 128 entries ≈ a few MB worst case, far more distinct creatives than are
// ever in flight in one day.
const defaultSnapshotCacheSize = 128

func NewSnapshotCache(max int) *SnapshotCache {
	if max <= 0 {
		max = defaultSnapshotCacheSize
	}
	return &SnapshotCache{
		max:      max,
		entries:  map[uuid.UUID]*list.Element{},
		lru:      list.New(),
		inflight: map[uuid.UUID]*snapshotCall{},
		now:      time.Now,
	}
}

// Get returns the snapshot, loading it from the DB at most once concurrently.
// Errors are returned but never cached, so a transient DB failure doesn't
// poison the id.
func (c *SnapshotCache) Get(ctx context.Context, db *sql.DB, id uuid.UUID) (*ContentSnapshot, error) {
	c.mu.Lock()
	if el, ok := c.entries[id]; ok {
		c.lru.MoveToFront(el)
		e := el.Value.(*snapshotCacheEntry)
		snap := e.snap
		recheck := !snapshotRedirectDisabled() && c.now().Sub(e.checkedAt) >= snapshotRedirectTTL
		if recheck {
			// Claim this TTL window: concurrent callers keep serving the
			// cached snapshot while exactly one re-reads superseded_by.
			e.checkedAt = c.now()
		}
		c.mu.Unlock()
		if !recheck {
			return snap, nil
		}
		return c.revalidate(ctx, db, id, snap)
	}
	if call, ok := c.inflight[id]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.snap, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &snapshotCall{done: make(chan struct{})}
	c.inflight[id] = call
	c.mu.Unlock()

	loadedAt := c.now()
	snap, err := loadResolvedSnapshot(ctx, db, id)
	call.snap, call.err = snap, err
	close(call.done)

	c.mu.Lock()
	delete(c.inflight, id)
	if err == nil {
		c.storeLocked(id, snap, loadedAt)
	}
	c.mu.Unlock()
	return snap, err
}

// revalidate re-reads id's redirect after snapshotRedirectTTL. No redirect
// (or a soft lookup failure) keeps the cached snapshot; a new redirect target
// replaces it; a known redirect that cannot be honoured evicts the entry and
// fails the row, so no task keeps sending superseded content from its cache.
func (c *SnapshotCache) revalidate(ctx context.Context, db *sql.DB, id uuid.UUID, cached *ContentSnapshot) (*ContentSnapshot, error) {
	final, err := resolveSnapshotRedirect(ctx, db, id)
	if err != nil {
		if errors.Is(err, errRedirectLookup) {
			return cached, nil
		}
		c.evict(id)
		return nil, err
	}
	if final == cached.ID {
		return cached, nil
	}
	snap, err := loadContentSnapshot(ctx, db, final)
	if err != nil {
		c.evict(id)
		return nil, fmt.Errorf("snapshot %s superseded by %s: %w", id, final, err)
	}
	log.Printf("[ContentSnapshot] snapshot %s now sends %s (superseded_by)", id, final)
	c.mu.Lock()
	if el, ok := c.entries[id]; ok {
		el.Value.(*snapshotCacheEntry).snap = snap
	}
	c.mu.Unlock()
	return snap, nil
}

func (c *SnapshotCache) evict(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[id]; ok {
		c.lru.Remove(el)
		delete(c.entries, id)
	}
}

// storeLocked inserts (or replaces) id's entry and enforces the LRU bound.
// c.mu must be held.
func (c *SnapshotCache) storeLocked(id uuid.UUID, snap *ContentSnapshot, checkedAt time.Time) {
	if el, ok := c.entries[id]; ok {
		c.lru.Remove(el)
		delete(c.entries, id)
	}
	el := c.lru.PushFront(&snapshotCacheEntry{id: id, snap: snap, checkedAt: checkedAt})
	c.entries[id] = el
	for c.lru.Len() > c.max {
		oldest := c.lru.Back()
		c.lru.Remove(oldest)
		delete(c.entries, oldest.Value.(*snapshotCacheEntry).id)
	}
}

// put pre-populates the cache; used by tests and available for warm-on-enqueue.
func (c *SnapshotCache) put(id uuid.UUID, snap *ContentSnapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[id]; ok {
		return
	}
	c.storeLocked(id, snap, c.now())
}

func loadContentSnapshot(ctx context.Context, db *sql.DB, id uuid.UUID) (*ContentSnapshot, error) {
	snap := &ContentSnapshot{ID: id}
	err := db.QueryRowContext(ctx, `
		SELECT COALESCE(html_content, ''), COALESCE(plain_content, ''), COALESCE(content_locked, FALSE)
		FROM mailing_content_snapshots WHERE id = $1
	`, id).Scan(&snap.HTMLContent, &snap.PlainContent, &snap.ContentLocked)
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", id, err)
	}
	if strings.TrimSpace(snap.HTMLContent) == "" {
		return nil, fmt.Errorf("snapshot %s has empty html_content", id)
	}
	return snap, nil
}
