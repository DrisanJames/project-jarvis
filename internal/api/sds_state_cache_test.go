package api

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	sdsFullSQL  = "WHERE sending_domain = \\$1\\s*$"
	sdsDeltaSQL = "WHERE sending_domain = \\$1 AND last_mailed_at > \\$2"
	sdsU1       = "11111111-1111-1111-1111-111111111111"
	sdsU2       = "22222222-2222-2222-2222-222222222222"
	sdsU3       = "33333333-3333-3333-3333-333333333333"
)

var sdsCols = []string{"subscriber_id", "state", "last_mailed_at", "last_open_at", "last_click_at"}

func newSDSCacheTest(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	t.Setenv("DISABLE_SDS_FREQUENCY_CAP", "")
	t.Setenv("SDS_STATE_CACHE_DISABLED", "")
	t.Setenv("SDS_STATE_CACHE_TTL_SEC", "")
	t.Setenv("SDS_STATE_CACHE_MAX_ROWS", "")
	sdsStateCache.reset()
	sdsStateCache.now = time.Now
	t.Cleanup(func() { sdsStateCache.reset(); sdsStateCache.now = time.Now })
	return db, mock
}

// Second finalize of a domain inside the TTL: NO full reload, only the delta;
// rows mailed since the snapshot override it, so the frequency rules see the
// same last_mailed_at an uncached load would.
func TestSDSCache_SecondFinalizeUsesSnapshotPlusDelta(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	old := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Microsecond)
	opened := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Microsecond)

	mock.ExpectQuery(sdsFullSQL).WithArgs("em.x.com").WillReturnRows(sqlmock.NewRows(sdsCols).
		AddRow(sdsU2, "engaged", old, opened, nil).
		AddRow(sdsU1, "probe", old, nil, nil).
		AddRow(sdsU3, nil, nil, nil, nil))
	v1 := loadSDSStateView(context.Background(), db, "EM.X.com ", false)
	if v1.size() != 3 {
		t.Fatalf("size = %d", v1.size())
	}
	r, ok := v1.get(sdsU2)
	if !ok || r.state != "engaged" || !r.lastMailedAt.Time.Equal(old) || !r.lastOpenAt.Time.Equal(opened) || r.lastClickAt.Valid {
		t.Fatalf("u2 = %+v ok=%v", r, ok)
	}
	if r, ok := v1.get(sdsU3); !ok || r.state != "probe" || r.lastMailedAt.Valid {
		t.Fatalf("NULL state must read as probe with NULL times: %+v ok=%v", r, ok)
	}
	if _, ok := v1.get("99999999-9999-9999-9999-999999999999"); ok {
		t.Fatal("unknown id found")
	}

	// u1 was mailed a minute ago by another campaign; u-new got its first send.
	justNow := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	newID := "44444444-4444-4444-4444-444444444444"
	mock.ExpectQuery(sdsDeltaSQL).WithArgs("em.x.com", sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows(sdsCols).
		AddRow(sdsU1, "probe", justNow, nil, nil).
		AddRow(newID, "probe", justNow, nil, nil))
	v2 := loadSDSStateView(context.Background(), db, "em.x.com", false)
	if r, _ := v2.get(sdsU1); !r.lastMailedAt.Time.Equal(justNow) {
		t.Fatalf("cached view served a stale last_mailed_at: %v", r.lastMailedAt)
	}
	if _, ok := v2.get(newID); !ok {
		t.Fatal("row created after the snapshot missing from the view")
	}
	if r, _ := v2.get(sdsU2); !r.lastMailedAt.Time.Equal(old) {
		t.Fatal("untouched row changed")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if st := CurrentSDSStateCacheStatus(); st.Hits != 1 || st.Misses != 1 || st.Rows != 3 || st.Domains != 1 {
		t.Fatalf("status = %+v", st)
	}
}

// After the TTL the snapshot is gone and the next finalize reloads.
func TestSDSCache_ExpiresAfterTTL(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	now := time.Now()
	sdsStateCache.now = func() time.Time { return now }

	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow(sdsU1, "probe", nil, nil, nil))
	loadSDSStateView(context.Background(), db, "em.x.com", false)

	now = now.Add(11 * time.Minute)
	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow(sdsU1, "cold", nil, nil, nil))
	v := loadSDSStateView(context.Background(), db, "em.x.com", false)
	if r, _ := v.get(sdsU1); r.state != "cold" {
		t.Fatalf("expired snapshot served: %+v", r)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Concurrent finalizes of one domain share ONE full load.
func TestSDSCache_ConcurrentFinalizesShareOneLoad(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(sdsFullSQL).WillDelayFor(300 * time.Millisecond).
		WillReturnRows(sqlmock.NewRows(sdsCols).AddRow(sdsU1, "engaged", nil, nil, nil))

	var wg sync.WaitGroup
	got := make([]bool, 6)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v := loadSDSStateView(context.Background(), db, "em.x.com", false)
			_, got[i] = v.get(sdsU1)
		}(i)
	}
	wg.Wait()
	for i, ok := range got {
		if !ok {
			t.Fatalf("finalize %d did not see the shared load", i)
		}
	}
	// Exactly one full query was expected; a second would have failed the mock
	// (and that caller's view would be empty, caught above).
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Delta failure → full uncached load for that finalize (never a stale answer).
func TestSDSCache_DeltaFailureFallsBackToFullLoad(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow(sdsU1, "probe", nil, nil, nil))
	loadSDSStateView(context.Background(), db, "em.x.com", false)

	recent := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	mock.ExpectQuery(sdsDeltaSQL).WillReturnError(errors.New("statement timeout"))
	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow(sdsU1, "probe", recent, nil, nil))
	v := loadSDSStateView(context.Background(), db, "em.x.com", false)
	if r, _ := v.get(sdsU1); !r.lastMailedAt.Time.Equal(recent) {
		t.Fatalf("fallback did not return live data: %+v", r)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A failed or truncated full load is used for that finalize only, never cached.
func TestSDSCache_FailedLoadIsNotCached(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	mock.ExpectQuery(sdsFullSQL).WillReturnError(errors.New("canceling statement"))
	if v := loadSDSStateView(context.Background(), db, "em.x.com", false); v.size() != 0 {
		t.Fatal("failed load must yield an empty view (legacy soft-fail)")
	}
	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).
		AddRow(sdsU1, "probe", nil, nil, nil).AddRow(sdsU2, "probe", nil, nil, nil).RowError(1, errors.New("timeout")))
	loadSDSStateView(context.Background(), db, "em.x.com", false)
	if st := CurrentSDSStateCacheStatus(); st.Domains != 0 {
		t.Fatalf("incomplete load was cached: %+v", st)
	}
	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow(sdsU1, "probe", nil, nil, nil))
	loadSDSStateView(context.Background(), db, "em.x.com", false)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Memory bound: oldest domain evicted over the row cap; a domain bigger than
// the cap is served but not retained.
func TestSDSCache_RowCapEvictsOldestAndRefusesOversize(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	t.Setenv("SDS_STATE_CACHE_MAX_ROWS", "3")
	now := time.Now()
	sdsStateCache.now = func() time.Time { return now }

	two := func() *sqlmock.Rows {
		return sqlmock.NewRows(sdsCols).AddRow(sdsU1, "probe", nil, nil, nil).AddRow(sdsU2, "probe", nil, nil, nil)
	}
	mock.ExpectQuery(sdsFullSQL).WithArgs("em.a.com").WillReturnRows(two())
	loadSDSStateView(context.Background(), db, "em.a.com", false)
	now = now.Add(time.Second)
	mock.ExpectQuery(sdsFullSQL).WithArgs("em.b.com").WillReturnRows(two())
	loadSDSStateView(context.Background(), db, "em.b.com", false)
	if st := CurrentSDSStateCacheStatus(); st.Domains != 1 || st.Rows != 2 || st.Evictions != 1 {
		t.Fatalf("after cap: %+v", st)
	}
	// em.a.com was evicted → full reload, not a delta.
	mock.ExpectQuery(sdsFullSQL).WithArgs("em.a.com").WillReturnRows(two())
	loadSDSStateView(context.Background(), db, "em.a.com", false)

	big := sqlmock.NewRows(sdsCols).AddRow(sdsU1, "probe", nil, nil, nil).AddRow(sdsU2, "probe", nil, nil, nil).
		AddRow(sdsU3, "probe", nil, nil, nil).AddRow("44444444-4444-4444-4444-444444444444", "probe", nil, nil, nil)
	mock.ExpectQuery(sdsFullSQL).WithArgs("em.big.com").WillReturnRows(big)
	if v := loadSDSStateView(context.Background(), db, "em.big.com", false); v.size() != 4 {
		t.Fatal("oversize domain must still be served")
	}
	sdsStateCache.mu.Lock()
	_, kept := sdsStateCache.entries["em.big.com"]
	sdsStateCache.mu.Unlock()
	if kept {
		t.Fatal("oversize domain retained")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Kill switch: the legacy loader runs on every finalize; nothing is retained.
func TestSDSCache_KillSwitchLoadsEveryTime(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	t.Setenv("SDS_STATE_CACHE_DISABLED", "true")
	for i := 0; i < 2; i++ {
		mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow("g-recent", "probe", nil, nil, nil))
		v := loadSDSStateView(context.Background(), db, "em.x.com", false)
		if _, ok := v.get("g-recent"); !ok {
			t.Fatal("legacy map not served")
		}
	}
	if st := CurrentSDSStateCacheStatus(); st.Domains != 0 || st.Enabled {
		t.Fatalf("kill switch on: %+v", st)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Gating is unchanged: SA-2 switch off and no touch policy → no query at all;
// with a policy (forced) the state loads.
func TestSDSCache_GatingMatchesLegacy(t *testing.T) {
	db, mock := newSDSCacheTest(t)
	t.Setenv("DISABLE_SDS_FREQUENCY_CAP", "true")
	if v := loadSDSStateView(context.Background(), db, "em.x.com", false); v.size() != 0 {
		t.Fatal("unforced load with the SA-2 switch on must be empty")
	}
	if v := loadSDSStateView(context.Background(), db, "", true); v.size() != 0 {
		t.Fatal("empty domain must be empty")
	}
	mock.ExpectQuery(sdsFullSQL).WillReturnRows(sqlmock.NewRows(sdsCols).AddRow("not-a-uuid", "probe", nil, nil, nil))
	v := loadSDSStateView(context.Background(), db, "em.x.com", true)
	if _, ok := v.get("not-a-uuid"); !ok {
		t.Fatal("forced load must populate (non-uuid ids kept exactly)")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
