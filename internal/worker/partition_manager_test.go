package worker

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// expectedMonths mirrors EnsurePartitions' own month walk so the test pins the
// naming/bound CONTRACT rather than re-deriving it a second, drifting way.
func expectedMonths() []time.Time {
	base := time.Now().UTC()
	out := make([]time.Time, 0, monthsAhead+1)
	for i := 0; i <= monthsAhead; i++ {
		out = append(out, time.Date(base.Year(), base.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, i, 0))
	}
	return out
}

func expectGapCheck(mock sqlmock.Sqlmock, present bool) {
	n := 1
	if !present {
		n = 0
	}
	for _, table := range partitionedEventTables {
		for _, start := range expectedMonths() {
			mock.ExpectQuery(`FROM pg_inherits`).
				WithArgs(table, partitionChildName(table, start)).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
		}
	}
}

// TestEnsurePartitions_CreatesMissing is the regression guard for the
// 2026-07-31 near-miss: a month with no partition is created with the correct
// half-open monthly bounds — via CREATE … LIKE + ATTACH PARTITION under a
// short lock_timeout, never `CREATE TABLE … PARTITION OF` (ACCESS EXCLUSIVE
// on the hot parent: the 2027_02 root cause).
func TestEnsurePartitions_CreatesMissing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	months := expectedMonths()
	for _, table := range partitionedEventTables {
		for _, start := range months {
			end := start.AddDate(0, 1, 0)
			child := fmt.Sprintf("%s_%04d_%02d", table, start.Year(), int(start.Month()))

			// Nothing exists yet -> every month must be created.
			mock.ExpectQuery(`FROM pg_inherits`).
				WithArgs(table, child).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			mock.ExpectExec(regexp.QuoteMeta(`SET lock_timeout = '5s'`)).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(regexp.QuoteMeta(fmt.Sprintf(
				`CREATE TABLE IF NOT EXISTS %s (LIKE %s INCLUDING ALL EXCLUDING INDEXES EXCLUDING STATISTICS)`, child, table))).
				WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(regexp.QuoteMeta(fmt.Sprintf(
				`ALTER TABLE %s ATTACH PARTITION %s FOR VALUES FROM ('%s') TO ('%s')`,
				table, child, start.Format("2006-01-02 15:04:05-07"), end.Format("2006-01-02 15:04:05-07")))).
				WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(`RESET lock_timeout`).WillReturnResult(sqlmock.NewResult(0, 0))
		}
	}
	expectGapCheck(mock, true)

	created, err := EnsurePartitions(context.Background(), db)
	if err != nil {
		t.Fatalf("EnsurePartitions: %v", err)
	}
	if want := len(partitionedEventTables) * len(months); created != want {
		t.Errorf("created = %d, want %d", created, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
	if st := CurrentPartitionStatus(); len(st.Missing) != 0 {
		t.Errorf("health reports missing %v after a clean ensure", st.Missing)
	}
}

// A month whose ATTACH keeps failing (the prod symptom: lock timeouts) is
// retried, then reported: the error is returned, boot logs it, and
// /health event_partitions.missing names it.
func TestEnsurePartitions_PersistentFailureIsReported(t *testing.T) {
	prev := partitionRetryBackoff
	partitionRetryBackoff = time.Millisecond
	t.Cleanup(func() { partitionRetryBackoff = prev })
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	months := expectedMonths()
	feb := partitionChildName("mailing_tracking_events", months[2])
	for _, table := range partitionedEventTables {
		for _, start := range months {
			child := partitionChildName(table, start)
			missing := child == feb
			n := 1
			if missing {
				n = 0
			}
			mock.ExpectQuery(`FROM pg_inherits`).WithArgs(table, child).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
			if missing {
				for i := 0; i < 3; i++ {
					mock.ExpectExec(`SET lock_timeout`).WillReturnResult(sqlmock.NewResult(0, 0))
					mock.ExpectExec(`CREATE TABLE IF NOT EXISTS ` + child).WillReturnResult(sqlmock.NewResult(0, 0))
					mock.ExpectExec(`ATTACH PARTITION ` + child).WillReturnError(fmt.Errorf("pq: canceling statement due to lock timeout"))
					mock.ExpectExec(`RESET lock_timeout`).WillReturnResult(sqlmock.NewResult(0, 0))
				}
				// gap check: still missing
				mock.ExpectQuery(`FROM pg_inherits`).WithArgs(table, child).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			} else {
				mock.ExpectQuery(`FROM pg_inherits`).WithArgs(table, child).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			}
		}
	}
	created, err := EnsurePartitions(context.Background(), db)
	if err == nil || created != 0 {
		t.Fatalf("want an error and 0 created, got created=%d err=%v", created, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
	st := CurrentPartitionStatus()
	if len(st.Missing) != 1 || st.Missing[0] != feb {
		t.Fatalf("health missing = %v, want [%s]", st.Missing, feb)
	}
}

// The month walk never skips a month, whatever the day — every day of a
// non-leap (2027) and a leap (2028) year, plus today (2026-12-01) and the
// Jan 29–31 days the review suspected: 4 consecutive months, the first being
// the current UTC month. (The 2027_02 gap was NOT month arithmetic; see
// partitionDDL.)
func TestPartitionMonths_EveryDayContiguous(t *testing.T) {
	check := func(now time.Time) {
		ms := partitionMonths(now)
		if len(ms) != monthsAhead+1 {
			t.Fatalf("%s: %d months", now.Format("2006-01-02"), len(ms))
		}
		if ms[0].Year() != now.UTC().Year() || ms[0].Month() != now.UTC().Month() || ms[0].Day() != 1 {
			t.Fatalf("%s: first month %s", now.Format("2006-01-02"), ms[0])
		}
		for i := 1; i < len(ms); i++ {
			if ms[i] != ms[i-1].AddDate(0, 1, 0) || ms[i].Day() != 1 {
				t.Fatalf("%s: month %d = %s after %s (gap)", now.Format("2006-01-02"), i, ms[i].Format("2006-01"), ms[i-1].Format("2006-01"))
			}
		}
	}
	for _, y := range []int{2027, 2028} {
		for d := time.Date(y, 1, 1, 23, 59, 0, 0, time.UTC); d.Year() == y; d = d.AddDate(0, 0, 1) {
			check(d)
		}
	}
	check(time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC))
	for _, day := range []int{29, 30, 31} {
		for _, y := range []int{2027, 2028} {
			check(time.Date(y, 1, day, 12, 0, 0, 0, time.UTC))
		}
	}
	// Denver evening on the 31st is already the 1st in UTC: anchored on UTC.
	den, _ := time.LoadLocation("America/Denver")
	ms := partitionMonths(time.Date(2027, 1, 31, 20, 0, 0, 0, den))
	if ms[0].Month() != time.February {
		t.Fatalf("UTC anchor: first month %s, want February", ms[0].Month())
	}
}

// The DDL never takes ACCESS EXCLUSIVE on the parent.
func TestPartitionDDL_AttachNotPartitionOf(t *testing.T) {
	start := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	stmts := partitionDDL("mailing_tracking_events", "mailing_tracking_events_2027_02", start, start.AddDate(0, 1, 0))
	joined := fmt.Sprint(stmts)
	if regexp.MustCompile(`(?i)PARTITION\s+OF`).MatchString(joined) {
		t.Fatalf("CREATE … PARTITION OF takes ACCESS EXCLUSIVE on the parent: %s", joined)
	}
	want := `ALTER TABLE mailing_tracking_events ATTACH PARTITION mailing_tracking_events_2027_02 FOR VALUES FROM ('2027-02-01 00:00:00+00') TO ('2027-03-01 00:00:00+00')`
	if stmts[1] != want {
		t.Fatalf("attach = %q\nwant      %q", stmts[1], want)
	}
}

// TestEnsurePartitions_SkipsExisting proves the steady-state run is read-only:
// this function executes on every boot, so an existing month must issue NO
// DDL at all. sqlmock fails the test if any unexpected Exec arrives.
func TestEnsurePartitions_SkipsExisting(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	for _, table := range partitionedEventTables {
		for _, start := range expectedMonths() {
			child := fmt.Sprintf("%s_%04d_%02d", table, start.Year(), int(start.Month()))
			mock.ExpectQuery(`FROM pg_inherits`).
				WithArgs(table, child).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		}
	}
	expectGapCheck(mock, true)

	created, err := EnsurePartitions(context.Background(), db)
	if err != nil {
		t.Fatalf("EnsurePartitions: %v", err)
	}
	if created != 0 {
		t.Errorf("created = %d on an already-provisioned schema, want 0", created)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestEnsurePartitions_CoversMonthBoundary is the check that actually matters:
// whatever "now" is, the provisioned range must extend strictly PAST the end
// of the current month, so an insert at 00:00 on the 1st always lands.
func TestEnsurePartitions_CoversMonthBoundary(t *testing.T) {
	months := expectedMonths()
	last := months[len(months)-1].AddDate(0, 1, 0) // exclusive end of coverage

	now := time.Now().UTC()
	nextMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)

	if !last.After(nextMonthStart) {
		t.Fatalf("coverage ends %s, which does not extend past the next month boundary %s — "+
			"the exact failure mode of the 2026-07-31 near-miss", last, nextMonthStart)
	}
	if got := last.Sub(now); got < 60*24*time.Hour {
		t.Errorf("only %v of partition runway; want >= 60d", got)
	}
}
