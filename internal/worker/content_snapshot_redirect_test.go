package worker

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

// Snapshot swap (superseded_by) + retention touch — operator ruling
// 2026-12-01 item 16. A queued row carries only content_snapshot_id; a
// content correction is one superseded_by write on the snapshot, honoured by
// every send worker within snapshotRedirectTTL.

const (
	bodyQ     = `SELECT COALESCE\(html_content, ''\), COALESCE\(plain_content, ''\), COALESCE\(content_locked, FALSE\)\s+FROM mailing_content_snapshots WHERE id`
	redirectQ = `SELECT superseded_by FROM mailing_content_snapshots WHERE id`
)

const correctedHTML = `<html><body><table><tr><td style="color: red; padding: 4px;">save big deals</td></tr></table><p>hello <a href="https://good.example/unsub">unsubscribe</a></p></body></html>`

func bodyRows(html string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"html_content", "plain_content", "content_locked"}).AddRow(html, "plain", false)
}

func redirectRows(to *uuid.UUID) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"superseded_by"})
	if to == nil {
		return r.AddRow(nil)
	}
	return r.AddRow(to.String())
}

type fakeClock struct{ t time.Time }

func (f *fakeClock) now() time.Time { return f.t }

// Golden: a pointer row sends exactly the bytes the legacy body-per-row
// enqueue stored for the same recipient (mutation seeded by subscriber+wave),
// and both rows survive one hydrate pass together (mixed old/new batch).
func TestSnapshotPointer_GoldenBytesMatchInlineRow(t *testing.T) {
	pool, mock := newHydrateTestPool(t)
	snapID, sub, wave := uuid.New(), uuid.New(), uuid.New()
	pool.snapshotCache.put(snapID, &ContentSnapshot{ID: snapID, HTMLContent: snapTestHTML, PlainContent: "plain"})

	legacyStored := mutateHTMLHash(snapTestHTML, computeMutationSeed(sub, wave.String()))
	items := []QueueItem{
		{ID: uuid.New(), SubscriberID: sub, WaveID: wave, HTMLContent: legacyStored, TextContent: "plain"},
		{ID: uuid.New(), SubscriberID: sub, WaveID: wave, ContentSnapshotID: snapID},
	}
	out := pool.hydrateSnapshots(context.Background(), items)
	if len(out) != 2 {
		t.Fatalf("want 2 rows, got %d", len(out))
	}
	if out[0].HTMLContent != out[1].HTMLContent || out[0].TextContent != out[1].TextContent {
		t.Fatal("pointer row and inline row diverge for the same recipient")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Cache miss on a superseded snapshot: follows old→new and sends the
// corrected body, mutated with the row's own seed.
func TestSnapshotRedirect_MissSendsCorrectedBody(t *testing.T) {
	pool, mock := newHydrateTestPool(t)
	oldID, newID, sub, wave := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	mock.ExpectQuery(bodyQ).WithArgs(oldID).WillReturnRows(bodyRows(snapTestHTML))
	mock.ExpectQuery(redirectQ).WithArgs(oldID).WillReturnRows(redirectRows(&newID))
	mock.ExpectQuery(redirectQ).WithArgs(newID).WillReturnRows(redirectRows(nil))
	mock.ExpectQuery(bodyQ).WithArgs(newID).WillReturnRows(bodyRows(correctedHTML))

	out := pool.hydrateSnapshots(context.Background(), []QueueItem{
		{ID: uuid.New(), SubscriberID: sub, WaveID: wave, ContentSnapshotID: oldID},
	})
	if len(out) != 1 {
		t.Fatalf("want 1 row, got %d", len(out))
	}
	want := mutateHTMLHash(correctedHTML, computeMutationSeed(sub, wave.String()))
	if out[0].HTMLContent != want {
		t.Fatal("redirected row did not send the corrected body")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Cached snapshot: no reads inside the TTL; after it, one redirect read picks
// up the swap and the cache serves the corrected body from then on.
func TestSnapshotRedirect_HitRevalidatesAfterTTL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	c := NewSnapshotCache(8)
	c.now = clk.now
	oldID, newID := uuid.New(), uuid.New()
	c.put(oldID, &ContentSnapshot{ID: oldID, HTMLContent: snapTestHTML})

	clk.t = clk.t.Add(snapshotRedirectTTL / 2)
	if s, err := c.Get(context.Background(), db, oldID); err != nil || s.ID != oldID {
		t.Fatalf("inside TTL: want cached old, got %v %v", s, err)
	}

	clk.t = clk.t.Add(snapshotRedirectTTL)
	mock.ExpectQuery(redirectQ).WithArgs(oldID).WillReturnRows(redirectRows(&newID))
	mock.ExpectQuery(redirectQ).WithArgs(newID).WillReturnRows(redirectRows(nil))
	mock.ExpectQuery(bodyQ).WithArgs(newID).WillReturnRows(bodyRows(correctedHTML))
	s, err := c.Get(context.Background(), db, oldID)
	if err != nil || s.ID != newID || s.HTMLContent != correctedHTML {
		t.Fatalf("after TTL: want corrected snapshot, got %+v %v", s, err)
	}

	// Served from cache now, no further reads.
	s, err = c.Get(context.Background(), db, oldID)
	if err != nil || s.ID != newID {
		t.Fatalf("want cached corrected snapshot, got %+v %v", s, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Kill switch OFF (DISABLE_SNAPSHOT_REDIRECT=true) = pre-change behaviour:
// one body read on miss, no redirect reads ever, cache never revalidates.
func TestSnapshotRedirect_KillSwitchReproducesPriorBehaviour(t *testing.T) {
	t.Setenv("DISABLE_SNAPSHOT_REDIRECT", "true")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	c := NewSnapshotCache(8)
	c.now = clk.now
	oldID := uuid.New()

	mock.ExpectQuery(bodyQ).WithArgs(oldID).WillReturnRows(bodyRows(snapTestHTML))
	if s, err := c.Get(context.Background(), db, oldID); err != nil || s.HTMLContent != snapTestHTML {
		t.Fatalf("miss: %+v %v", s, err)
	}
	clk.t = clk.t.Add(10 * snapshotRedirectTTL)
	if s, err := c.Get(context.Background(), db, oldID); err != nil || s.ID != oldID {
		t.Fatalf("hit: %+v %v", s, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative: a KNOWN redirect whose target is gone fails the row loudly
// (marked failed, dropped) — never the superseded body, never an empty one.
func TestSnapshotRedirect_MissingTargetFailsRow(t *testing.T) {
	pool, mock := newHydrateTestPool(t)
	oldID, newID, itemID := uuid.New(), uuid.New(), uuid.New()

	mock.ExpectQuery(bodyQ).WithArgs(oldID).WillReturnRows(bodyRows(snapTestHTML))
	mock.ExpectQuery(redirectQ).WithArgs(oldID).WillReturnRows(redirectRows(&newID))
	mock.ExpectQuery(redirectQ).WithArgs(newID).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT COALESCE\(attempts, 0\) FROM mailing_campaign_queue`).
		WillReturnRows(sqlmock.NewRows([]string{"attempts"}).AddRow(0))
	mock.ExpectExec(`UPDATE mailing_campaign_queue`).WillReturnResult(sqlmock.NewResult(0, 1))

	out := pool.hydrateSnapshots(context.Background(), []QueueItem{
		{ID: itemID, SubscriberID: uuid.New(), WaveID: uuid.New(), ContentSnapshotID: oldID},
		{ID: uuid.New(), HTMLContent: "<html>inline survivor</html>"},
	})
	if len(out) != 1 || out[0].HTMLContent != "<html>inline survivor</html>" {
		t.Fatalf("redirect-broken row must be dropped, inline row kept; got %+v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative: a swap to an unusable (empty-body) snapshot seen on revalidation
// evicts the cache entry and fails — the task stops sending superseded content.
func TestSnapshotRedirect_RevalidateBadTargetEvictsAndFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	c := NewSnapshotCache(8)
	c.now = clk.now
	oldID, newID := uuid.New(), uuid.New()
	c.put(oldID, &ContentSnapshot{ID: oldID, HTMLContent: snapTestHTML})

	clk.t = clk.t.Add(snapshotRedirectTTL)
	mock.ExpectQuery(redirectQ).WithArgs(oldID).WillReturnRows(redirectRows(&newID))
	mock.ExpectQuery(redirectQ).WithArgs(newID).WillReturnRows(redirectRows(nil))
	mock.ExpectQuery(bodyQ).WithArgs(newID).WillReturnRows(bodyRows("   "))
	if s, err := c.Get(context.Background(), db, oldID); err == nil {
		t.Fatalf("want error on empty redirect target, got %+v", s)
	}
	c.mu.Lock()
	_, still := c.entries[oldID]
	c.mu.Unlock()
	if still {
		t.Fatal("superseded entry must be evicted when its redirect can't be honoured")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestResolveSnapshotRedirect_CycleRefused(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, b := uuid.New(), uuid.New()
	mock.ExpectQuery(redirectQ).WithArgs(a).WillReturnRows(redirectRows(&b))
	mock.ExpectQuery(redirectQ).WithArgs(b).WillReturnRows(redirectRows(&a))
	if _, err := resolveSnapshotRedirect(context.Background(), db, a); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("want cycle error, got %v", err)
	}
}

func TestResolveSnapshotRedirect_ChainTooLongRefused(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ids := make([]uuid.UUID, maxSnapshotRedirectHops+1)
	for i := range ids {
		ids[i] = uuid.New()
	}
	for i := 0; i < maxSnapshotRedirectHops; i++ {
		mock.ExpectQuery(redirectQ).WithArgs(ids[i]).WillReturnRows(redirectRows(&ids[i+1]))
	}
	if _, err := resolveSnapshotRedirect(context.Background(), db, ids[0]); err == nil || errors.Is(err, errRedirectLookup) {
		t.Fatalf("want hard chain-length error, got %v", err)
	}
}

// Soft path: superseded_by unreadable (column not landed / DB blip) on the
// row's own snapshot = no redirect known → send the original (prior behaviour).
func TestSnapshotRedirect_LookupFailureSendsOriginal(t *testing.T) {
	pool, mock := newHydrateTestPool(t)
	oldID, sub, wave := uuid.New(), uuid.New(), uuid.New()
	mock.ExpectQuery(bodyQ).WithArgs(oldID).WillReturnRows(bodyRows(snapTestHTML))
	mock.ExpectQuery(redirectQ).WithArgs(oldID).WillReturnError(errors.New(`pq: column "superseded_by" does not exist`))

	out := pool.hydrateSnapshots(context.Background(), []QueueItem{
		{ID: uuid.New(), SubscriberID: sub, WaveID: wave, ContentSnapshotID: oldID},
	})
	if len(out) != 1 || out[0].HTMLContent != mutateHTMLHash(snapTestHTML, computeMutationSeed(sub, wave.String())) {
		t.Fatal("lookup failure must fall back to the original snapshot body")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Mixed batch: legacy inline row + cached pointer row + redirected pointer
// row, all in one claimed batch.
func TestHydrateSnapshots_MixedBatch(t *testing.T) {
	pool, mock := newHydrateTestPool(t)
	cachedID, oldID, newID := uuid.New(), uuid.New(), uuid.New()
	sub, wave := uuid.New(), uuid.New()
	pool.snapshotCache.put(cachedID, &ContentSnapshot{ID: cachedID, HTMLContent: snapTestHTML})
	mock.ExpectQuery(bodyQ).WithArgs(oldID).WillReturnRows(bodyRows(snapTestHTML))
	mock.ExpectQuery(redirectQ).WithArgs(oldID).WillReturnRows(redirectRows(&newID))
	mock.ExpectQuery(redirectQ).WithArgs(newID).WillReturnRows(redirectRows(nil))
	mock.ExpectQuery(bodyQ).WithArgs(newID).WillReturnRows(bodyRows(correctedHTML))

	seed := computeMutationSeed(sub, wave.String())
	out := pool.hydrateSnapshots(context.Background(), []QueueItem{
		{ID: uuid.New(), HTMLContent: "<html>inline</html>"},
		{ID: uuid.New(), SubscriberID: sub, WaveID: wave, ContentSnapshotID: cachedID},
		{ID: uuid.New(), SubscriberID: sub, WaveID: wave, ContentSnapshotID: oldID},
	})
	if len(out) != 3 {
		t.Fatalf("want 3 rows, got %d", len(out))
	}
	if out[0].HTMLContent != "<html>inline</html>" ||
		out[1].HTMLContent != mutateHTMLHash(snapTestHTML, seed) ||
		out[2].HTMLContent != mutateHTMLHash(correctedHTML, seed) {
		t.Fatal("mixed batch rendered the wrong body on at least one row")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// ---- retention: reuse touch ---------------------------------------------

const (
	hashQ  = `SELECT id FROM mailing_content_snapshots WHERE content_hash`
	touchQ = `UPDATE mailing_content_snapshots SET last_used_at = NOW\(\)`
	probeQ = `SELECT 1 FROM mailing_content_snapshots WHERE id`
	insQ   = `INSERT INTO mailing_content_snapshots`
)

func TestEnsureContentSnapshot_ReuseTouchesRetentionClock(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	existing := uuid.New()
	mock.ExpectQuery(hashQ).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existing.String()))
	mock.ExpectQuery(touchQ).WithArgs(existing).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existing.String()))
	id, err := ensureContentSnapshot(context.Background(), db, uuid.New(), uuid.New().String(), snapTestHTML, "", false)
	if err != nil || id != existing {
		t.Fatalf("got %s %v", id, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureContentSnapshot_RecentlyTouchedIsReused(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	existing := uuid.New()
	mock.ExpectQuery(hashQ).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existing.String()))
	mock.ExpectQuery(touchQ).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(probeQ).WithArgs(existing).WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(1))
	id, err := ensureContentSnapshot(context.Background(), db, uuid.New(), uuid.New().String(), snapTestHTML, "", false)
	if err != nil || id != existing {
		t.Fatalf("got %s %v", id, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative: retention deleted the snapshot between lookup and touch — the
// wave must NOT point its rows at the deleted id; it re-inserts.
func TestEnsureContentSnapshot_DeletedBetweenLookupAndTouchReinserts(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	existing, fresh := uuid.New(), uuid.New()
	mock.ExpectQuery(hashQ).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existing.String()))
	mock.ExpectQuery(touchQ).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(probeQ).WithArgs(existing).WillReturnRows(sqlmock.NewRows([]string{"?column?"}))
	mock.ExpectQuery(insQ).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(fresh.String()))
	id, err := ensureContentSnapshot(context.Background(), db, uuid.New(), uuid.New().String(), snapTestHTML, "", false)
	if err != nil || id != fresh {
		t.Fatalf("want re-inserted %s, got %s %v", fresh, id, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Column not landed: the touch error must not break the enqueue.
func TestEnsureContentSnapshot_TouchErrorKeepsReuse(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	existing := uuid.New()
	mock.ExpectQuery(hashQ).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(existing.String()))
	mock.ExpectQuery(touchQ).WillReturnError(errors.New(`pq: column "last_used_at" does not exist`))
	id, err := ensureContentSnapshot(context.Background(), db, uuid.New(), uuid.New().String(), snapTestHTML, "", false)
	if err != nil || id != existing {
		t.Fatalf("got %s %v", id, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Retention statement pins: queue refs, redirect refs, reuse clock, and the
// age re-check on the locked row.
func TestCleanupContentSnapshots_RetentionRule(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectExec(`(?s)COALESCE\(s\.last_used_at, s\.created_at\) < NOW\(\) - INTERVAL '30 days'.*` +
		`q\.content_snapshot_id = s\.id.*r\.superseded_by = s\.id.*DELETE FROM mailing_content_snapshots s.*` +
		`WHERE s\.id = doomed\.id.*AND COALESCE\(s\.last_used_at, s\.created_at\) < NOW\(\) - INTERVAL '30 days'`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	dc := &DataCleanupWorker{db: db, interval: time.Hour}
	dc.cleanupContentSnapshots(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
