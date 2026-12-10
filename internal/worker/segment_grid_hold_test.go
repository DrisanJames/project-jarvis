package worker

// Held-shrink tests (2026-11-26, operator: "this process may be clipping my
// openers and growth"). Pinned:
//   - a refused DROP on the FULL path merges the new members in and removes
//     nobody (AAD 30D Openers shape: 45,341 held → 544 projected)
//   - the growth arm is unchanged: a gross-inflation trip applies NOTHING
//   - an empty result holds without a merge (nothing to add)
//   - the streak advances only while the projection repeats; the alert fires
//     exactly at the threshold and on the re-alert cadence, never before
//   - an 'ok' build clears the streak
//   - absent streak columns never block the hold-removes/apply-adds behavior

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/ignite/sparkpost-monitor/internal/analytics"
)

// gridAlertCapture records every alert delivered through notify.Deliver.
type gridAlertCapture struct {
	mu    sync.Mutex
	sent  []string
	title []string
}

func (c *gridAlertCapture) Notify(title, body string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.title = append(c.title, title)
	c.sent = append(c.sent, title+"\n"+body)
	return nil
}
func (c *gridAlertCapture) Name() string { return "capture" }

// newFullHoldWorker routes the worker's segment down the FULL path (delta
// unsupported) over a bucket of n pairs for apex.
func newFullHoldWorker(t *testing.T, mock sqlmock.Sqlmock, w *SegmentGridWorker, apex string, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.New().String()
	}
	w.readerEnabledFn = func() bool { return true }
	w.deltaSupportedFn = func() bool { return false } // full path
	w.bucketFn = func(ctx context.Context, event string, windowDays int, _ []string) ([]analytics.GridPair, error) {
		out := make([]analytics.GridPair, len(ids))
		for i, id := range ids {
			out[i] = analytics.GridPair{SubscriberID: id, BrandApex: apex}
		}
		return out, nil
	}
	w.resolveFn = func(ctx context.Context, rids []string, seedListIDs []string) (map[string]gridSubscriber, error) {
		out := make(map[string]gridSubscriber, len(rids))
		for _, id := range rids {
			out[id] = gridSubscriber{Email: id + "@example.com"}
		}
		return out, nil
	}
	w.swapFn = func(ctx context.Context, segmentID string, members []gridMember) error {
		t.Fatal("a held shrink must never full-swap")
		return nil
	}
	return ids
}

func TestBuildSegments_FullPathHeldDropMergesAddsRemovesNothing(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "AAD 30D Openers", "open", 30, "aadwd.com")
	w := NewSegmentGridWorker(db, nil)
	w.applyHeldAddsFn = func(context.Context) bool { return true } // lane segment_grid_hold_apply_adds live
	ids := newFullHoldWorker(t, mock, w, "aadwd.com", 544)
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{}, true
	}
	var gotAdds []gridMember
	var gotRemoves []string
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		gotAdds, gotRemoves = adds, removes
		return 45341 + 300, nil // 300 of the 544 are new engagers
	}

	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET subscriber_count = \$2`).WithArgs(segID, int64(45641)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 1, int64(544)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 45341, builtAt: nullTimeSQL(time.Now().Add(-57 * 24 * time.Hour)), status: "skipped_delta"}}
	trip, built, skipped, failed := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if trip || built != 0 || skipped != 1 || failed != 0 {
		t.Fatalf("held drop must count as skipped (trip=%v built=%d skipped=%d failed=%d)", trip, built, skipped, failed)
	}
	if len(gotAdds) != len(ids) {
		t.Fatalf("all %d new-set members must be merged (ON CONFLICT keeps the held ones), got %d", len(ids), len(gotAdds))
	}
	if len(gotRemoves) != 0 {
		t.Fatalf("a held drop must remove nobody, got %d removes", len(gotRemoves))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ledger flow: %v", err)
	}
}

// Negative control: the GROWTH arm still refuses the whole build — no merge.
func TestBuildSegments_GrowthTripAppliesNothing(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "DB 30D Clickers", "click", 30, "discountblog.com")
	w := NewSegmentGridWorker(db, nil)
	newFullHoldWorker(t, mock, w, "discountblog.com", 7000) // 1,000 → 7,000 = +600%
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{}, true
	}
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		t.Fatal("a gross-inflation trip must never merge")
		return 0, nil
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)

	ledger := map[string]gridLedgerRow{segID: {count: 1000, builtAt: nullTimeSQL(time.Now().Add(-30 * time.Hour)), status: "ok"}}
	_, built, skipped, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if built != 0 || skipped != 1 {
		t.Fatalf("growth trip must skip (built=%d skipped=%d)", built, skipped)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ledger flow: %v", err)
	}
}

// The third same-size held pass alerts the operator exactly once.
func TestBuildSegments_HoldStreakAlertsAtThreshold(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "HFC 30D Openers", "open", 30, "hfcl.net")
	w := NewSegmentGridWorker(db, nil)
	w.applyHeldAddsFn = func(context.Context) bool { return true } // lane segment_grid_hold_apply_adds live
	newFullHoldWorker(t, mock, w, "hfcl.net", 790)
	// Two prior held passes projecting 780 (within 10% of 790).
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{segID: {streak: 2, projected: 780}}, true
	}
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		return 29247, nil // nothing new
	}
	cap := &gridAlertCapture{}
	w.SetNotifier(cap)

	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 3, int64(790)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 29247, builtAt: nullTimeSQL(time.Date(2026, 10, 1, 5, 37, 0, 0, time.UTC)), status: "skipped_delta"}}
	w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)

	if len(cap.sent) != 1 {
		t.Fatalf("exactly one alert at streak 3, got %d", len(cap.sent))
	}
	got := cap.sent[0]
	for _, want := range []string{"HFC 30D Openers", "29247", "790", "2026-10-01", "Segment"} {
		if !strings.Contains(got, want) {
			t.Fatalf("alert must carry %q, got:\n%s", want, got)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ledger flow: %v", err)
	}
}

// Negative control: a projection that MOVED restarts the streak — no alert.
func TestBuildSegments_HoldStreakResetsWhenProjectionMoves(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "HFC 30D Openers", "open", 30, "hfcl.net")
	w := NewSegmentGridWorker(db, nil)
	w.applyHeldAddsFn = func(context.Context) bool { return true } // lane segment_grid_hold_apply_adds live
	newFullHoldWorker(t, mock, w, "hfcl.net", 790)
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{segID: {streak: 2, projected: 3000}}, true // gap-shaped: moved
	}
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		return 29247, nil
	}
	cap := &gridAlertCapture{}
	w.SetNotifier(cap)
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 1, int64(790)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 29247, builtAt: nullTimeSQL(time.Now().Add(-48 * time.Hour)), status: "skipped_delta"}}
	w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if len(cap.sent) != 0 {
		t.Fatalf("a moving projection must not alert, got %d", len(cap.sent))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ledger flow: %v", err)
	}
}

// An 'ok' build clears a standing streak.
func TestBuildSegments_OkBuildClearsHoldStreak(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "MPF 7D Openers", "open", 7, "mypersonalfinancial.com")
	w := NewSegmentGridWorker(db, nil)
	newFullHoldWorker(t, mock, w, "mypersonalfinancial.com", 400)
	w.swapFn = func(ctx context.Context, segmentID string, members []gridMember) error { return nil }
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{segID: {streak: 4, projected: 201}}, true
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "ok", true)
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 0, int64(0)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 408, builtAt: nullTimeSQL(time.Now().Add(-30 * time.Hour)), status: "skipped_delta"}}
	_, built, _, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if built != 1 {
		t.Fatalf("408 → 400 must build ok, built=%d", built)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ok build must clear the streak: %v", err)
	}
}

// Empty result: hold, no merge, but the streak still counts (an all-empty
// cell is exactly the kind of freeze that must not stay silent).
func TestBuildSegments_EmptyResultHoldsWithoutMerge(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "FTH 7D Openers", "open", 7, "firsttimebuyerhomeloan.com")
	w := NewSegmentGridWorker(db, nil)
	w.applyHeldAddsFn = func(context.Context) bool { return true } // lane segment_grid_hold_apply_adds live
	newFullHoldWorker(t, mock, w, "otherbrand.com", 50)            // nothing for this brand
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{}, true
	}
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		t.Fatal("nothing to add — no merge")
		return 0, nil
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 1, int64(0)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 281, builtAt: nullTimeSQL(time.Now().Add(-30 * time.Hour)), status: "ok"}}
	_, _, skipped, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if skipped != 1 {
		t.Fatalf("empty result must hold, skipped=%d", skipped)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ledger flow: %v", err)
	}
}

// Absent streak columns: adds still land, no alert, no streak write.
func TestBuildSegments_HoldWithoutStreakColumnsStillAppliesAdds(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "YIH 30D Clickers", "click", 30, "yourinsurancehub.com")
	w := NewSegmentGridWorker(db, nil)
	w.applyHeldAddsFn = func(context.Context) bool { return true } // lane segment_grid_hold_apply_adds live
	newFullHoldWorker(t, mock, w, "yourinsurancehub.com", 3865)
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) { return nil, false }
	merged := 0
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		merged = len(adds)
		return 21559 + 2000, nil
	}
	cap := &gridAlertCapture{}
	w.SetNotifier(cap)
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET subscriber_count = \$2`).WithArgs(segID, int64(23559)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 21559, builtAt: nullTimeSQL(time.Now().Add(-49 * 24 * time.Hour)), status: "skipped_delta"}}
	w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if merged != 3865 {
		t.Fatalf("adds must land without streak columns, merged=%d", merged)
	}
	if len(cap.sent) != 0 {
		t.Fatalf("no streak → no alert, got %d", len(cap.sent))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ledger flow: %v", err)
	}
}

func TestGridHoldStreakAndAlertCadence(t *testing.T) {
	if got := gridNextHoldStreak(gridHoldState{}, 544); got != 1 {
		t.Fatalf("first hold = streak 1, got %d", got)
	}
	if got := gridNextHoldStreak(gridHoldState{streak: 5, projected: 544}, 560); got != 6 {
		t.Fatalf("544 → 560 is the same projection, got %d", got)
	}
	if got := gridNextHoldStreak(gridHoldState{streak: 5, projected: 544}, 900); got != 1 {
		t.Fatalf("544 → 900 moved, streak must restart, got %d", got)
	}
	if got := gridNextHoldStreak(gridHoldState{streak: 2, projected: 0}, 10); got != 3 {
		t.Fatalf("tiny cells use the absolute band, got %d", got)
	}
	due := map[int]bool{}
	for s := 1; s <= 25; s++ {
		due[s] = gridHoldAlertDue(s)
	}
	for s, want := range map[int]bool{1: false, 2: false, 3: true, 4: false, 9: false, 10: true, 17: true, 18: false} {
		if due[s] != want {
			t.Fatalf("alert due at streak %d = %v, want %v", s, due[s], want)
		}
	}
	if gridDropTrips(1000, 7000, segmentGridMaxDropPct, segmentGridMinGuardSize) {
		t.Fatal("growth is not a drop")
	}
	if !gridDropTrips(45341, 544, segmentGridMaxDropPct, segmentGridMinGuardSize) {
		t.Fatal("45,341 → 544 is a drop")
	}
	if gridDropTrips(150, 10, segmentGridMaxDropPct, segmentGridMinGuardSize) {
		t.Fatal("under the guard size is exempt")
	}
}

// Operator-approved catch-up: a forced row FULL-swaps through a drop the
// guard would hold (AAD 45,341 → 3,058), and clears the streak.
func TestBuildSegments_ForceSwapsThroughDropGuard(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "AAD 30D Openers", "open", 30, "aadwd.com")
	seg.force = true
	w := NewSegmentGridWorker(db, nil)
	newFullHoldWorker(t, mock, w, "aadwd.com", 3058)
	swapped := -1
	w.swapFn = func(ctx context.Context, segmentID string, members []gridMember) error {
		swapped = len(members)
		return nil
	}
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		t.Fatal("a forced catch-up is a swap, never a held merge")
		return 0, nil
	}
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{segID: {streak: 9, projected: 544}}, true
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "ok", true)
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 0, int64(0)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 45341, builtAt: nullTimeSQL(time.Now().Add(-57 * 24 * time.Hour)), status: "skipped_delta"}}
	_, built, skipped, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if built != 1 || skipped != 0 || swapped != 3058 {
		t.Fatalf("forced catch-up must swap 3058 (built=%d skipped=%d swapped=%d)", built, skipped, swapped)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("force flow: %v", err)
	}
}

// Force also lifts the growth arm (FTH 7D 281 → 7,665 once the fold lands).
func TestBuildSegments_ForceSwapsThroughGrowthGuard(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "FTH 7D Openers", "open", 7, "firsttimebuyerhomeloan.com")
	seg.force = true
	w := NewSegmentGridWorker(db, nil)
	newFullHoldWorker(t, mock, w, "firsttimebuyerhomeloan.com", 7665)
	swapped := -1
	w.swapFn = func(ctx context.Context, segmentID string, members []gridMember) error {
		swapped = len(members)
		return nil
	}
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{}, true
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "ok", true)

	ledger := map[string]gridLedgerRow{segID: {count: 281, builtAt: nullTimeSQL(time.Now().Add(-30 * time.Hour)), status: "skipped_delta"}}
	_, built, _, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if built != 1 || swapped != 7665 {
		t.Fatalf("forced growth must swap 7665 (built=%d swapped=%d)", built, swapped)
	}
}

// Negative control: force NEVER wipes a segment to zero (empty rail holds).
func TestBuildSegments_ForceStillRefusesEmptyWipe(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "HFC 30D Openers", "open", 30, "hfcl.net")
	seg.force = true
	w := NewSegmentGridWorker(db, nil)
	newFullHoldWorker(t, mock, w, "otherbrand.com", 50) // nothing for hfcl.net
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		t.Fatal("empty result must not merge")
		return 0, nil
	}
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{}, true
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 1, int64(0)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 29247, builtAt: nullTimeSQL(time.Now().Add(-57 * 24 * time.Hour)), status: "skipped_delta"}}
	_, built, skipped, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if built != 0 || skipped != 1 {
		t.Fatalf("forced empty must hold (built=%d skipped=%d)", built, skipped)
	}
}

// Negative control: an UNforced row with the same drop still holds (force is
// per request, never ambient).
func TestBuildSegments_UnforcedSiblingStillHeld(t *testing.T) {
	resetGridState()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	segID := uuid.New().String()
	seg := mkGridSeg(segID, "AAD 30D Openers", "open", 30, "aadwd.com")
	w := NewSegmentGridWorker(db, nil)
	w.applyHeldAddsFn = func(context.Context) bool { return true } // lane segment_grid_hold_apply_adds live
	newFullHoldWorker(t, mock, w, "aadwd.com", 3058)               // swapFn fatals
	w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
		if len(removes) != 0 {
			t.Fatalf("unforced hold removed %d", len(removes))
		}
		return 45341 + 2729, nil
	}
	w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
		return map[string]gridHoldState{}, true
	}
	expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
	mock.ExpectExec(`SET subscriber_count = \$2`).WithArgs(segID, int64(48070)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 1, int64(3058)).WillReturnResult(sqlmock.NewResult(0, 1))

	ledger := map[string]gridLedgerRow{segID: {count: 45341, builtAt: nullTimeSQL(time.Now().Add(-57 * 24 * time.Hour)), status: "skipped_delta"}}
	_, built, skipped, _ := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
	if built != 0 || skipped != 1 {
		t.Fatalf("unforced drop must hold (built=%d skipped=%d)", built, skipped)
	}
}

// Review 2026-11-27 item 7: with lane segment_grid_hold_apply_adds shadow (the
// seeded default) a frozen list keeps its EXACT membership on a scheduled
// refresh — no merge, no remove, no swap, no count change — and the held
// pass is still ledgered, streaked and (at threshold) alerted.
func TestBuildSegments_FrozenListUnchangedWhenAddsLaneShadow(t *testing.T) {
	for _, lane := range []string{"shadow", "no row"} {
		t.Run(lane, func(t *testing.T) {
			resetGridState()
			ResetLaneModeCache()
			t.Cleanup(ResetLaneModeCache)
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()
			mock.MatchExpectationsInOrder(false)
			lq := mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`)
			if lane == "no row" {
				lq.WillReturnError(sql.ErrNoRows)
			} else {
				lq.WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("shadow"))
			}
			segID := uuid.New().String()
			seg := mkGridSeg(segID, "AAD 30D Openers", "open", 30, "aadwd.com")
			w := NewSegmentGridWorker(db, nil) // default applyHeldAddsFn reads the lane row
			newFullHoldWorker(t, mock, w, "aadwd.com", 544)
			w.loadHoldStateFn = func(ctx context.Context, x []string) (map[string]gridHoldState, bool) {
				return map[string]gridHoldState{segID: {streak: 2, projected: 544}}, true
			}
			w.mergeFn = func(ctx context.Context, segmentID string, adds []gridMember, removes []string) (int64, error) {
				t.Fatal("a frozen list must not be merged while the adds lane is shadow")
				return 0, nil
			}
			cap := &gridAlertCapture{}
			w.SetNotifier(cap)
			expectLedgerTriple(mock, segmentGridLedgerSourceFull, "skipped_delta", false)
			mock.ExpectExec(`SET guard_hold_streak = \$2`).WithArgs(segID, 3, int64(544)).WillReturnResult(sqlmock.NewResult(0, 1))
			ledger := map[string]gridLedgerRow{segID: {count: 45341, builtAt: nullTimeSQL(time.Now().Add(-57 * 24 * time.Hour)), status: "skipped_delta"}}
			trip, built, skipped, failed := w.buildSegments(context.Background(), []gridSegmentRow{seg}, ledger)
			if trip || built != 0 || skipped != 1 || failed != 0 {
				t.Fatalf("trip=%v built=%d skipped=%d failed=%d", trip, built, skipped, failed)
			}
			if ledger[segID].count != 45341 {
				t.Fatalf("membership count must stay 45341, got %d", ledger[segID].count)
			}
			if len(cap.sent) != 1 {
				t.Fatalf("held pass 3 must alert the operator once, got %d", len(cap.sent))
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("no SET subscriber_count may be written: %v", err)
			}
		})
	}
}
