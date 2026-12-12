package worker

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const tcDay = "2026-12-13"

// 2026-12-13 09:01 MT — a board slot on the Denver day under test.
var tcWaveAt = time.Date(2026, 12, 13, 16, 1, 0, 0, time.UTC)

func tcSetting(json string) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return []byte(json), nil }
}

// tcGate: a gate on miniredis whose lane reads `mode` (any number of times).
func tcGate(t *testing.T, mode string, setting string) (*TouchCapGate, *miniredis.Miniredis, sqlmock.Sqlmock) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 4; i++ {
		mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow(mode))
	}
	return NewTouchCapGate(db, rdb, tcSetting(setting)), mr, mock
}

const tcArmed = `{"default":5,"days":{"2026-12-12":6},"enforce_from":"2026-12-13"}`

// THE concurrency property: a person already holding cap-1 touches, then N different campaigns enqueue them at the
// same moment -> exactly one is admitted.
func TestTouchCapGate_ConcurrentAdmissionsAtCapMinusOneAdmitExactlyOne(t *testing.T) {
	g, mr, _ := tcGate(t, "live", tcArmed)
	org, sub := uuid.New(), uuid.New()
	ctx := context.Background()
	for i := 0; i < 4; i++ { // 4 earlier campaigns = cap-1 touches
		w := g.forWave(ctx, org, uuid.New(), tcWaveAt)
		if w == nil || !w.admit(ctx, uuid.New(), sub, nil) {
			t.Fatalf("touch %d should be admitted", i+1)
		}
	}
	const n = 32
	waves := make([]*touchCapWave, n)
	for i := range waves {
		waves[i] = g.forWave(ctx, org, uuid.New(), tcWaveAt)
	}
	var wg sync.WaitGroup
	results := make([]bool, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = waves[i].admit(ctx, uuid.New(), sub, nil)
		}(i)
	}
	close(start)
	wg.Wait()
	admitted := 0
	for _, ok := range results {
		if ok {
			admitted++
		}
	}
	if admitted != 1 {
		t.Fatalf("concurrent admissions at cap-1: want exactly 1 admitted, got %d", admitted)
	}
	key := "tcap:" + org.String() + ":" + tcDay + ":" + sub.String()
	if m, _ := mr.SMembers(key); len(m) != 5 {
		t.Fatalf("want 5 campaigns holding the person's touches, got %d", len(m))
	}
}

// Two waves of the SAME campaign (a retry after a rolled-back enqueue, or sub-waves) never count twice.
func TestTouchCapGate_SameCampaignRetryIsIdempotent(t *testing.T) {
	g, _, _ := tcGate(t, "live", `{"default":1,"enforce_from":"2026-12-13"}`)
	ctx, org, camp, sub := context.Background(), uuid.New(), uuid.New(), uuid.New()
	if !g.forWave(ctx, org, camp, tcWaveAt).admit(ctx, uuid.New(), sub, nil) {
		t.Fatal("first touch must be admitted")
	}
	if !g.forWave(ctx, org, camp, tcWaveAt).admit(ctx, uuid.New(), sub, nil) {
		t.Fatal("a retry of the same campaign must be admitted again (idempotent), not counted as a second touch")
	}
	if g.forWave(ctx, org, uuid.New(), tcWaveAt).admit(ctx, uuid.New(), sub, nil) {
		t.Fatal("a different campaign at cap 1 must be denied")
	}
}

// NEGATIVE CONTROL: lane shadow -> no gate for the wave, nothing written to Redis.
func TestTouchCapGate_ShadowLaneWritesNothing(t *testing.T) {
	g, mr, _ := tcGate(t, "shadow", tcArmed)
	if w := g.forWave(context.Background(), uuid.New(), uuid.New(), tcWaveAt); w != nil {
		t.Fatal("lane shadow must leave the enqueue path ungated")
	}
	if keys := mr.Keys(); len(keys) != 0 {
		t.Fatalf("lane shadow wrote Redis keys: %v", keys)
	}
}

// NEGATIVE CONTROL: a day before enforce_from (12-12, sized at 6) stays ungated with the lane live.
func TestTouchCapGate_DayBeforeEnforceFromIsUngated(t *testing.T) {
	g, mr, _ := tcGate(t, "live", tcArmed)
	at := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC) // 2026-12-12 22:00 MT
	if w := g.forWave(context.Background(), uuid.New(), uuid.New(), at); w != nil {
		t.Fatal("12-12 (before enforce_from) must stay ungated")
	}
	if len(mr.Keys()) != 0 {
		t.Fatal("wrote Redis keys for an ungated day")
	}
}

func TestTouchCapSetting_CapFor(t *testing.T) {
	cases := []struct {
		json, day string
		want      int
	}{
		{tcArmed, "2026-12-13", 5},
		{tcArmed, "2026-12-12", 0}, // before enforce_from
		{`{"default":5,"days":{"2026-12-14":4},"enforce_from":"2026-12-13"}`, "2026-12-14", 4}, // day override
		{`{"default":5}`, "2026-12-13", 0},                                                     // never armed from the server side
		{`{"default":"9","enforce_from":"2026-12-13"}`, "2026-12-13", 0},                       // a string is refused
		{`{"default":true,"enforce_from":"2026-12-13"}`, "2026-12-13", 0},                      // a bool is refused
		{`{"default":5,"days":{"2026-12-13":0},"enforce_from":"2026-12-13"}`, "2026-12-13", 5}, // bad override falls through
		{`{"default":99,"enforce_from":"2026-12-13"}`, "2026-12-13", 0},                        // out of range
	}
	for _, c := range cases {
		g, _, _ := tcGate(t, "live", c.json)
		if got := g.setting(context.Background()).capFor(c.day); got != c.want {
			t.Errorf("%s day %s: want %d, got %d", c.json, c.day, c.want, got)
		}
	}
}

// An unreadable setting before any good read = gate off; after a good read the last good value is kept.
func TestTouchCapGate_SettingUnreadable(t *testing.T) {
	g, _, _ := tcGate(t, "live", tcArmed)
	g.fetch = func(context.Context) ([]byte, error) { return nil, errors.New("AccessDenied") }
	if w := g.forWave(context.Background(), uuid.New(), uuid.New(), tcWaveAt); w != nil {
		t.Fatal("never-read setting must leave the gate off")
	}
	g2, _, _ := tcGate(t, "live", tcArmed)
	if g2.forWave(context.Background(), uuid.New(), uuid.New(), tcWaveAt) == nil {
		t.Fatal("armed setting must gate")
	}
	g2.fetch = func(context.Context) ([]byte, error) { return nil, errors.New("AccessDenied") }
	g2.confAt = time.Time{} // force a re-read
	if g2.forWave(context.Background(), uuid.New(), uuid.New(), tcWaveAt) == nil {
		t.Fatal("a failed re-read must keep the last good setting")
	}
}

// Redis down = fail open (the agent tick still caps); counted.
func TestTouchCapGate_RedisDownFailsOpen(t *testing.T) {
	g, mr, _ := tcGate(t, "live", tcArmed)
	w := g.forWave(context.Background(), uuid.New(), uuid.New(), tcWaveAt)
	mr.Close()
	if !w.admit(context.Background(), uuid.New(), uuid.New(), nil) {
		t.Fatal("Redis down must admit")
	}
	if g.FailOpen.Load() != 1 {
		t.Fatalf("fail-open not counted: %d", g.FailOpen.Load())
	}
}

// The batched look-ahead claims only rows that pass the pure filters, never more than the limit.
func TestSetBasedTouchCapAhead(t *testing.T) {
	c := func(st string, supp bool) setBasedCandidate {
		return setBasedCandidate{recordID: uuid.New(), subscriberID: uuid.New(), subscriberStatus: st, suppressed: supp}
	}
	cands := []setBasedCandidate{c("active", false), c("unsubscribed", false), c("active", true), c("confirmed", false), c("active", false)}
	ids, _ := setBasedTouchCapAhead(cands, 1, 1)(499)
	if len(ids) != 1 || ids[0] != cands[3].recordID {
		t.Fatalf("limit 1 from index 1: want only the confirmed row, got %v", ids)
	}
	ids, _ = setBasedTouchCapAhead(cands, 1, 10)(499)
	if len(ids) != 2 {
		t.Fatalf("want the 2 compliant rows, got %d", len(ids))
	}
	if ids, _ := setBasedTouchCapAhead(cands, 1, 0)(499); len(ids) != 0 {
		t.Fatal("limit 0 must claim nothing ahead")
	}
}

// Enqueue level: with the gate armed, a person over the cap is marked touch_capped and never queued; the others are.
func TestEnqueueWaveSetBased_TouchCapDeniesOverCapPerson(t *testing.T) {
	g, _, _ := tcGate(t, "live", `{"default":1,"enforce_from":"2026-12-13"}`)
	ctx := context.Background()
	p := setBasedTestParams()
	p.remaining = 3
	over, ok1, ok2 := uuid.New(), uuid.New(), uuid.New()
	// `over` already holds today's one touch from another campaign.
	if !g.forWave(ctx, p.orgID, uuid.New(), tcWaveAt).admit(ctx, uuid.New(), over, nil) {
		t.Fatal("setup")
	}
	p.touchCap = g.forWave(ctx, p.orgID, p.campaignID, tcWaveAt)
	if p.touchCap == nil {
		t.Fatal("gate must be on")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	expectSnapshotEnsured(mock, uuid.New())
	mock.ExpectQuery(`FROM mailing_campaign_plan_recipients pr`).
		WithArgs(p.ispPlanID, p.remaining).
		WillReturnRows(sqlmock.NewRows(claimColumns).
			AddRow(uuid.New().String(), ok1.String(), "a@x.com", "yahoo", 1, "segment", nil, "selected", "active", false).
			AddRow(uuid.New().String(), over.String(), "b@x.com", "yahoo", 2, "segment", nil, "selected", "active", false).
			AddRow(uuid.New().String(), ok2.String(), "c@x.com", "yahoo", 3, "segment", nil, "selected", "active", false))
	mock.ExpectExec(`SET status = 'touch_capped_gate' WHERE id = ANY`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)INSERT INTO mailing_campaign_queue`).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`SET status = 'queued', queued_at = NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 2))
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	queued, skipped, _, _, err := enqueueWaveSetBased(ctx, tx, db, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	if queued != 2 || skipped != 0 {
		t.Fatalf("want 2 queued, 0 skipped; got %d, %d", queued, skipped)
	}
	if g.Denied.Load() != 1 {
		t.Fatalf("want 1 denied, got %d", g.Denied.Load())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// NEGATIVE CONTROL at enqueue: no gate (lane shadow) -> exactly the pre-gate statements, no touch_capped write.
func TestEnqueueWaveSetBased_NoGateUnchanged(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := setBasedTestParams()
	p.remaining = 1
	mock.ExpectBegin()
	expectSnapshotEnsured(mock, uuid.New())
	mock.ExpectQuery(`FROM mailing_campaign_plan_recipients pr`).
		WithArgs(p.ispPlanID, p.remaining).
		WillReturnRows(sqlmock.NewRows(claimColumns).
			AddRow(uuid.New().String(), uuid.New().String(), "a@x.com", "yahoo", 1, "segment", nil, "selected", "active", false))
	mock.ExpectExec(`(?s)INSERT INTO mailing_campaign_queue`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`SET status = 'queued', queued_at = NOW\(\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	tx, _ := db.Begin()
	if q, _, _, _, err := enqueueWaveSetBased(context.Background(), tx, db, nil, p); err != nil || q != 1 {
		t.Fatalf("q=%d err=%v", q, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

var _ = sql.ErrNoRows

// NEGATIVE CONTROL for the race: the same rule done as two round trips (SCARD, then SADD) — the shape the script
// replaces — admits every concurrent campaign once they all read before any writes. The script above admits one.
func TestTouchCapGate_NonAtomicCheckThenSetOverAdmits(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	ctx, key := context.Background(), "tcap:negctl"
	for i := 0; i < 4; i++ {
		rdb.SAdd(ctx, key, uuid.NewString())
	}
	const n = 8
	var read, wg sync.WaitGroup
	read.Add(n)
	admitted := make([]bool, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := rdb.SCard(ctx, key).Val()
			read.Done()
			read.Wait() // every campaign has read 4 before any writes
			if c < 5 {
				rdb.SAdd(ctx, key, uuid.NewString())
				admitted[i] = true
			}
		}(i)
	}
	wg.Wait()
	got := 0
	for _, a := range admitted {
		if a {
			got++
		}
	}
	if got != n {
		t.Fatalf("negative control: the non-atomic check-then-set should over-admit all %d, got %d", n, got)
	}
	if m := rdb.SCard(ctx, key).Val(); m != 4+n {
		t.Fatalf("negative control: want %d members (cap 5 broken), got %d", 4+n, m)
	}
}

// A Redis restart mid-day (the day's sets lost) is detected and counted.
func TestTouchCapGate_EpochResetDetected(t *testing.T) {
	g, mr, _ := tcGate(t, "live", tcArmed)
	ctx, org := context.Background(), uuid.New()
	g.forWave(ctx, org, uuid.New(), tcWaveAt).admit(ctx, uuid.New(), uuid.New(), nil)
	g.forWave(ctx, org, uuid.New(), tcWaveAt).admit(ctx, uuid.New(), uuid.New(), nil)
	if g.EpochResets.Load() != 0 {
		t.Fatal("no reset yet")
	}
	mr.FlushAll()
	g.forWave(ctx, org, uuid.New(), tcWaveAt).admit(ctx, uuid.New(), uuid.New(), nil)
	if g.EpochResets.Load() != 1 {
		t.Fatalf("want 1 epoch reset after the sets were lost, got %d", g.EpochResets.Load())
	}
	if st := g.Status(); st["epoch_resets"].(int64) != 1 || st["enforce_from"] != "2026-12-13" {
		t.Fatalf("status: %v", st)
	}
}

// Installed is not armed: no enforce_from (or unreadable) = the lane may not go live.
func TestTouchCapGate_Armed(t *testing.T) {
	g, _, _ := tcGate(t, "live", `{"default":5}`)
	if ok, _ := g.Armed(context.Background()); ok {
		t.Fatal("a setting without enforce_from must not arm")
	}
	g2, _, _ := tcGate(t, "live", tcArmed)
	if ok, why := g2.Armed(context.Background()); !ok {
		t.Fatalf("armed setting: %s", why)
	}
	var none *TouchCapGate
	if ok, _ := none.Armed(context.Background()); ok {
		t.Fatal("no gate must not arm")
	}
}

// The S3 read is bounded and single-flight: a slow fetch never runs twice at once.
func TestTouchCapGate_SettingFetchBoundedSingleFlight(t *testing.T) {
	g, _, _ := tcGate(t, "live", tcArmed)
	var calls int32
	var mu sync.Mutex
	g.fetch = func(ctx context.Context) ([]byte, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		<-ctx.Done() // never answers: only the timeout ends it
		return nil, ctx.Err()
	}
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); g.setting(context.Background()) }()
	}
	wg.Wait()
	if el := time.Since(start); el > touchCapGateFetchTO+time.Second {
		t.Fatalf("fetch not bounded: %v", el)
	}
	if calls != 1 {
		t.Fatalf("want 1 fetch in flight, got %d", calls)
	}
}
