package worker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/ignite/sparkpost-monitor/internal/dataingest"
	"github.com/ignite/sparkpost-monitor/internal/notify"
)

type fakeDeferredStore struct {
	mu      sync.Mutex
	objs    map[string][]byte
	mod     map[string]time.Time
	present map[string]bool // batch object keys that exist
	deleted []string
	listErr error
}

func newFakeStore() *fakeDeferredStore {
	return &fakeDeferredStore{objs: map[string][]byte{}, mod: map[string]time.Time{}, present: map[string]bool{}}
}

func (f *fakeDeferredStore) put(t *testing.T, m dataingest.DeferredBatch, at time.Time, objectExists bool) {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	k := dataingest.DeferredKey(m.BatchID)
	f.objs[k], f.mod[k] = b, at
	f.present[m.S3Key] = objectExists
}

func (f *fakeDeferredStore) ListDeferred(_ context.Context, max int) ([]DeferredObject, bool, error) {
	if f.listErr != nil {
		return nil, false, f.listErr
	}
	var out []DeferredObject
	for k := range f.objs {
		if len(out) >= max {
			return out, true, nil
		}
		out = append(out, DeferredObject{Key: k, LastModified: f.mod[k]})
	}
	return out, false, nil
}
func (f *fakeDeferredStore) GetDeferred(_ context.Context, key string) ([]byte, error) {
	b, ok := f.objs[key]
	if !ok {
		return nil, errors.New("NoSuchKey")
	}
	return b, nil
}
func (f *fakeDeferredStore) DeleteDeferred(_ context.Context, key string) error {
	delete(f.objs, key)
	f.deleted = append(f.deleted, key)
	return nil
}
func (f *fakeDeferredStore) ObjectExists(_ context.Context, _, key string) (bool, error) {
	return f.present[key], nil
}

type deferredCountNotifier struct{ n int }

func (c *deferredCountNotifier) Notify(string, string) error { c.n++; return nil }
func (c *deferredCountNotifier) Name() string                { return "capture" }

func marker(id string, received time.Time) dataingest.DeferredBatch {
	return dataingest.DeferredBatch{
		BatchID: id, DatasetID: "d-1", PartnerID: "p-1", S3Bucket: "b",
		S3Key: "partners/p/d/2026/12/01/" + id + ".ndjson.gz", RecordCount: 7,
		ReceivedAt: received, DeferredBy: "door",
	}
}

func newSweeper(t *testing.T, mode string, store DeferredStore, n notify.Notifier, now time.Time) (*PartnerDeferredSweeper, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := NewPartnerDeferredSweeper(db, store, n)
	s.mode = mode
	s.alertAfter = time.Hour
	s.alertEvery = 6 * time.Hour
	s.now = func() time.Time { return now }
	return s, mock
}

// mode on: the marker becomes the batch row (same statement as the door,
// ON CONFLICT DO NOTHING) and is deleted.
func TestDeferredSweeper_OnIndexesAndDeletes(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	st := newFakeStore()
	m := marker("11111111-1111-1111-1111-111111111111", now.Add(-10*time.Minute))
	st.put(t, m, now.Add(-10*time.Minute), true)
	s, mock := newSweeper(t, DeferredSweepOn, st, nil, now)
	mock.ExpectExec(`INSERT INTO partner_inbound_batches[\s\S]*ON CONFLICT \(id\) DO NOTHING`).
		WithArgs(m.BatchID, "d-1", "p-1", "b", m.S3Key, 7, sqlmock.AnyArg(), "{}", "", "").
		WillReturnResult(sqlmock.NewResult(0, 1))

	got := s.SweepOnce(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if got.Pending != 0 || got.IndexedTotal != 1 || len(st.deleted) != 1 {
		t.Fatalf("want indexed+deleted, got %+v deleted=%v", got, st.deleted)
	}
	if got.LastSweepAt == nil {
		t.Fatal("last_sweep_at must be set after a sweep")
	}
}

// NEGATIVE CONTROL: report mode (the default) must never write — no INSERT,
// no delete — but must count the stranded batch, its records and its age.
func TestDeferredSweeper_ReportNeverWrites(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	st := newFakeStore()
	st.put(t, marker("22222222-2222-2222-2222-222222222222", now.Add(-3*time.Hour)), now.Add(-3*time.Hour), true)
	n := &deferredCountNotifier{}
	s, mock := newSweeper(t, DeferredSweepReport, st, n, now)
	got := s.SweepOnce(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil { // no Exec expected
		t.Fatal(err)
	}
	if got.Pending != 1 || got.PendingRecords != 7 || len(st.deleted) != 0 || got.IndexedTotal != 0 {
		t.Fatalf("report mode wrote or miscounted: %+v deleted=%v", got, st.deleted)
	}
	if got.OldestAgeHours != 3 || !got.Alerting || n.n != 1 {
		t.Fatalf("want 3h old + alert once, got age=%v alerting=%v alerts=%d", got.OldestAgeHours, got.Alerting, n.n)
	}
	// Second cycle inside alertEvery: still alerting, no second Slack post.
	s.SweepOnce(context.Background())
	if n.n != 1 {
		t.Fatalf("alert must be rate-limited, posted %d", n.n)
	}
}

// The default mode when the env is unset is report, not on.
func TestDeferredSweepMode_DefaultIsReport(t *testing.T) {
	for in, want := range map[string]string{"": "report", "garbage": "report", "on": "on", "OFF": "off", "1": "on"} {
		if got := DeferredSweepMode(in); got != want {
			t.Fatalf("DeferredSweepMode(%q)=%q want %q", in, got, want)
		}
	}
}

// A marker younger than alertAfter does not alert.
func TestDeferredSweeper_NoAlertWhenFresh(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	st := newFakeStore()
	st.put(t, marker("33333333-3333-3333-3333-333333333333", now.Add(-5*time.Minute)), now.Add(-5*time.Minute), true)
	n := &deferredCountNotifier{}
	s, _ := newSweeper(t, DeferredSweepReport, st, n, now)
	got := s.SweepOnce(context.Background())
	if got.Alerting || n.n != 0 {
		t.Fatalf("fresh marker must not alert: %+v alerts=%d", got, n.n)
	}
}

// mode on, batch object gone: never insert a row pointing at nothing; keep
// the marker and count it.
func TestDeferredSweeper_MissingObjectNotIndexed(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	st := newFakeStore()
	st.put(t, marker("44444444-4444-4444-4444-444444444444", now.Add(-time.Minute)), now.Add(-time.Minute), false)
	s, mock := newSweeper(t, DeferredSweepOn, st, nil, now)
	got := s.SweepOnce(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if got.MissingObject != 1 || got.Pending != 1 || len(st.deleted) != 0 {
		t.Fatalf("missing object must stay pending, got %+v", got)
	}
}

// mode on, insert fails: the marker stays for the next cycle.
func TestDeferredSweeper_InsertFailureKeepsMarker(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	st := newFakeStore()
	m := marker("55555555-5555-5555-5555-555555555555", now.Add(-time.Minute))
	st.put(t, m, now.Add(-time.Minute), true)
	s, mock := newSweeper(t, DeferredSweepOn, st, nil, now)
	mock.ExpectExec(`INSERT INTO partner_inbound_batches`).WillReturnError(errors.New("canceling statement due to statement timeout"))
	got := s.SweepOnce(context.Background())
	if got.Pending != 1 || got.FailedLastCycle != 1 || len(st.deleted) != 0 || got.IndexedTotal != 0 {
		t.Fatalf("failed insert must keep the marker: %+v", got)
	}
}

// An invalid marker is never inserted.
func TestDeferredSweeper_InvalidMarkerRefused(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	st := newFakeStore()
	bad := marker("66666666-6666-6666-6666-666666666666", now)
	bad.RecordCount = 0
	st.put(t, bad, now, true)
	s, mock := newSweeper(t, DeferredSweepOn, st, nil, now)
	got := s.SweepOnce(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if got.FailedLastCycle != 1 || got.Pending != 1 {
		t.Fatalf("invalid marker must be refused and kept: %+v", got)
	}
}
