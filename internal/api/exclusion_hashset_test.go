package api

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// Membership must behave exactly like the old map[string]bool for members and
// non-members, including normalisation (case + surrounding space) and dupes.
func TestEmailHashSet_Membership(t *testing.T) {
	s := &emailHashSet{}
	for _, e := range []string{"a@x.com", "B@Y.com", "a@x.com", "c@z.com"} {
		s.add(normaliseExclusionEmail(e))
	}
	s.freeze()
	if s.Len() != 3 {
		t.Fatalf("Len = %d, want 3 (duplicates collapse)", s.Len())
	}
	for _, e := range []string{"a@x.com", "b@y.com", "c@z.com"} {
		if !s.Has(e) {
			t.Errorf("member %q not found", e)
		}
	}
	for _, e := range []string{"", "d@w.com", "a@x.co", "b@y.comm"} {
		if s.Has(e) {
			t.Errorf("non-member %q reported as member", e)
		}
	}
	var nilSet *emailHashSet
	if nilSet.Has("a@x.com") || nilSet.Len() != 0 {
		t.Error("nil set must be empty")
	}
}

// The planner-facing loader must exclude the members it read (normalised) and
// keep its fail-closed semantics (covered by the REQ-002/043 tests).
func TestLoadExclusionSegmentEmails_UsesHashSet(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows := sqlmock.NewRows([]string{"email"}).
		AddRow("  First@Gmail.com ").
		AddRow("second@yahoo.com")
	mock.ExpectQuery(`SELECT email FROM mailing_segment_members WHERE segment_id = \$1`).
		WithArgs("seg-1").WillReturnRows(rows)

	set, warns, err := loadExclusionSegmentEmails(context.Background(), db, []string{"seg-1"})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	if !set.Has("first@gmail.com") || !set.Has("second@yahoo.com") {
		t.Error("loaded members must be excluded")
	}
	if set.Has("third@aol.com") {
		t.Error("non-member must not be excluded")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Regression guard for the 2026-12-01 OOM: one million members must stay
// far below the ~150 MB the string map needed for the same load.
func TestEmailHashSet_MemoryBound(t *testing.T) {
	if testing.Short() {
		t.Skip("memory bound test")
	}
	const n = 1_000_000
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	s := &emailHashSet{}
	for i := 0; i < n; i++ {
		s.add(fmt.Sprintf("user%09d@example-domain.com", i))
	}
	s.freeze()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if s.Len() != n {
		t.Fatalf("Len = %d, want %d", s.Len(), n)
	}
	// 8 bytes per member; allow 2x for slack.
	if held > 16*n {
		t.Fatalf("set holds %d bytes for %d members (> %d) — exclusion memory regression", held, n, 16*n)
	}
	if !s.Has("user000000042@example-domain.com") || s.Has("user999999999@example-domain.com") {
		t.Fatal("membership wrong after bulk load")
	}
}
