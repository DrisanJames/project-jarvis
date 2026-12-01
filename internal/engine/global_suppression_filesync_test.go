package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const (
	fsMarkerSQL = "FROM pg_stat_user_tables"
	fsNewSQL    = "SELECT email FROM mailing_global_suppressions WHERE organization_id = $1"
	fsLegacySQL = "SELECT email FROM mailing_global_suppressions WHERE organization_id = $1 ORDER BY email"
)

func newFileSyncHub(t *testing.T, rc *redis.Client) (*GlobalSuppressionHub, sqlmock.Sqlmock, string) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	h := NewGlobalSuppressionHub(db, "org-1", dir)
	h.SetFileSyncRedis(rc)
	t.Setenv("GLOBAL_SUPPRESSION_FILE_SYNC", "true") // the gated path under test; default OFF is pinned below
	t.Setenv("GLOBAL_SUPPRESSION_FILE_LEGACY", "")
	t.Setenv("GLOBAL_SUPPRESSION_FILE_MIN_INTERVAL_SEC", "")
	t.Setenv("GLOBAL_SUPPRESSION_FILE_MAX_AGE_MIN", "")
	return h, mock, filepath.Join(dir, "global_suppression.txt")
}

func expectMarker(mock sqlmock.Sqlmock, ins, upd, del int64) {
	mock.ExpectQuery(`
		SELECT COALESCE(n_tup_ins,0), COALESCE(n_tup_upd,0), COALESCE(n_tup_del,0)
		FROM pg_stat_user_tables
		WHERE schemaname = 'public' AND relname = 'mailing_global_suppressions'`).
		WillReturnRows(sqlmock.NewRows([]string{"i", "u", "d"}).AddRow(ins, upd, del))
}

func expectScan(mock sqlmock.Sqlmock, q string, emails ...string) {
	rows := sqlmock.NewRows([]string{"email"})
	for _, e := range emails {
		rows.AddRow(e)
	}
	mock.ExpectQuery(q).WithArgs("org-1").WillReturnRows(rows)
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Unchanged table → the second tick reads only the catalog marker; a changed
// marker → rebuild, with no ORDER BY.
func TestGlobalFileSync_RebuildsOnlyWhenTableChanged(t *testing.T) {
	h, mock, path := newFileSyncHub(t, nil)

	expectMarker(mock, 10, 0, 0)
	expectScan(mock, fsNewSQL, "a@x.com", "b@x.com")
	h.rebuildGlobalFile()
	if got := readFile(t, path); got != "a@x.com\nb@x.com\n" {
		t.Fatalf("file = %q", got)
	}

	expectMarker(mock, 10, 0, 0) // unchanged → NO scan (sqlmock fails on one)
	h.rebuildGlobalFile()

	expectMarker(mock, 10, 0, 1) // a delete
	expectScan(mock, fsNewSQL, "a@x.com")
	h.rebuildGlobalFile()
	if got := readFile(t, path); got != "a@x.com\n" {
		t.Fatalf("file after delete = %q", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Marker unreadable → rebuild (never "skip because we could not tell").
func TestGlobalFileSync_MarkerErrorRebuilds(t *testing.T) {
	h, mock, path := newFileSyncHub(t, nil)
	for i := 0; i < 2; i++ {
		mock.ExpectQuery(`
		SELECT COALESCE(n_tup_ins,0), COALESCE(n_tup_upd,0), COALESCE(n_tup_del,0)
		FROM pg_stat_user_tables
		WHERE schemaname = 'public' AND relname = 'mailing_global_suppressions'`).
			WillReturnError(errors.New("permission denied"))
		expectScan(mock, fsNewSQL, "a@x.com")
		h.rebuildGlobalFile()
	}
	if readFile(t, path) != "a@x.com\n" {
		t.Fatal("file not built")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A scan that dies part-way must not replace the file, and must not be
// recorded as built (the next tick rebuilds).
func TestGlobalFileSync_TruncatedScanKeepsPreviousFile(t *testing.T) {
	h, mock, path := newFileSyncHub(t, nil)
	expectMarker(mock, 1, 0, 0)
	expectScan(mock, fsNewSQL, "a@x.com", "b@x.com")
	h.rebuildGlobalFile()

	expectMarker(mock, 2, 0, 0)
	mock.ExpectQuery(fsNewSQL).WithArgs("org-1").WillReturnRows(
		sqlmock.NewRows([]string{"email"}).AddRow("a@x.com").AddRow("zzz").RowError(1, errors.New("statement timeout")))
	h.rebuildGlobalFile()
	if got := readFile(t, path); got != "a@x.com\nb@x.com\n" {
		t.Fatalf("truncated result replaced the file: %q", got)
	}

	expectMarker(mock, 2, 0, 0) // same marker, but the failed build was not recorded
	expectScan(mock, fsNewSQL, "a@x.com", "b@x.com", "c@x.com")
	h.rebuildGlobalFile()
	if !strings.Contains(readFile(t, path), "c@x.com") {
		t.Fatal("retry did not rebuild")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Two tasks, one Redis: only the lease holder ever touches Postgres. When the
// holder's lease lapses the other task takes over, and skips the scan because
// the shared marker says the file is already current.
func TestGlobalFileSync_OneTaskOnly(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()

	a, mockA, _ := newFileSyncHub(t, rc)
	b, mockB, _ := newFileSyncHub(t, rc)

	expectMarker(mockA, 5, 0, 0)
	expectScan(mockA, fsNewSQL, "a@x.com")
	a.rebuildGlobalFile()

	b.rebuildGlobalFile() // not the leader: zero statements on B
	if err := mockB.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	expectMarker(mockA, 5, 0, 0) // A refreshes its lease, table unchanged
	a.rebuildGlobalFile()
	if err := mockA.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	mr.FastForward(globalFileLeaseTTL + time.Second) // A dies; lease lapses
	expectMarker(mockB, 5, 0, 0)                     // B leads; shared marker says current → no scan
	b.rebuildGlobalFile()
	expectMarker(mockB, 6, 0, 0)
	expectScan(mockB, fsNewSQL, "a@x.com", "n@x.com")
	b.rebuildGlobalFile()
	if err := mockB.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Redis down → build anyway (legacy behaviour), never "nobody builds".
func TestGlobalFileSync_RedisDownStillBuilds(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	defer rc.Close()
	h, mock, path := newFileSyncHub(t, rc)
	mr.Close()

	expectMarker(mock, 5, 0, 0)
	expectScan(mock, fsNewSQL, "a@x.com")
	h.rebuildGlobalFile()
	if readFile(t, path) != "a@x.com\n" {
		t.Fatal("file not built with Redis down")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The built marker expires after the max age → forced rebuild although the
// table did not change.
func TestGlobalFileSync_MaxAgeForcesRebuild(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	h, mock, _ := newFileSyncHub(t, rc)
	t.Setenv("GLOBAL_SUPPRESSION_FILE_MAX_AGE_MIN", "10")

	expectMarker(mock, 5, 0, 0)
	expectScan(mock, fsNewSQL, "a@x.com")
	h.rebuildGlobalFile()

	mr.FastForward(9 * time.Minute)
	expectMarker(mock, 5, 0, 0)
	h.rebuildGlobalFile() // lease refreshed, marker still valid → no scan

	mr.FastForward(2 * time.Minute)
	expectMarker(mock, 5, 0, 0)
	expectScan(mock, fsNewSQL, "a@x.com")
	h.rebuildGlobalFile()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Kill switch: the original query, every tick, no marker read.
func TestGlobalFileSync_LegacySwitch(t *testing.T) {
	h, mock, _ := newFileSyncHub(t, nil)
	t.Setenv("GLOBAL_SUPPRESSION_FILE_LEGACY", "true")
	expectScan(mock, fsLegacySQL, "a@x.com")
	h.rebuildGlobalFile()
	expectScan(mock, fsLegacySQL, "a@x.com")
	h.rebuildGlobalFile()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type countingRepo struct {
	SuppressionRepository
	listCalls atomic.Int64 // incremented by the file-sync goroutine, read by the test
}

func (r *countingRepo) ListEmails(ctx context.Context, orgID string, isp ISP) ([]string, error) {
	r.listCalls.Add(1)
	return []string{"a@x.com"}, nil
}

// Per-ISP files: off by default (no ListEmails, no file); the flag restores them.
func TestISPSuppressionFiles_DefaultOffFlagRestores(t *testing.T) {
	dir := t.TempDir()
	repo := &countingRepo{}
	t.Setenv("ENGINE_ISP_SUPPRESSION_FILES", "")
	ss := NewSuppressionStore(repo, "org-1", dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ss.StartFileSync(ctx)
	ss.appendToFile(ISPGmail, "x@gmail.com")
	time.Sleep(50 * time.Millisecond)
	if n := repo.listCalls.Load(); n != 0 {
		t.Fatalf("default must not query: %d ListEmails calls", n)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("default must not write files, found %d", len(entries))
	}

	t.Setenv("ENGINE_ISP_SUPPRESSION_FILES", "true")
	ss2 := NewSuppressionStore(repo, "org-1", dir)
	ss2.StartFileSync(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for repo.listCalls.Load() < int64(len(AllISPs())) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := repo.listCalls.Load(); n < int64(len(AllISPs())) {
		t.Fatalf("flag on: want %d ListEmails calls, got %d", len(AllISPs()), n)
	}
}

// Default OFF (2026-12-01): no rebuild query, no file, no per-suppression
// append, no copy to PMTA. Negative control: the flag turns the tick back on.
func TestGlobalFileSync_DefaultOffFlagRestores(t *testing.T) {
	h, mock, path := newFileSyncHub(t, nil)
	t.Setenv("GLOBAL_SUPPRESSION_FILE_SYNC", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.StartFileSync(ctx)
	h.appendToGlobalFile("x@y.com")
	time.Sleep(50 * time.Millisecond)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("default must not write %s (stat err %v)", path, err)
	}

	t.Setenv("GLOBAL_SUPPRESSION_FILE_SYNC", "true")
	expectMarker(mock, 1, 0, 0)
	expectScan(mock, fsNewSQL, "a@x.com")
	h2ctx, h2cancel := context.WithCancel(context.Background())
	defer h2cancel()
	h.StartFileSync(h2ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("flag on: file not built: %v", err)
	}
}
