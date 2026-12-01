package worker

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reTrackingParts = `FROM pg_inherits i`

func trackingPartRows() *sqlmock.Rows {
	now := time.Now().UTC()
	old := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -6, 0)
	cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	b := func(from time.Time) string {
		return "FOR VALUES FROM ('" + from.Format("2006-01-02") + " 00:00:00+00') TO ('" + from.AddDate(0, 1, 0).Format("2006-01-02") + " 00:00:00+00')"
	}
	return sqlmock.NewRows([]string{"relname", "bound", "size"}).
		AddRow("mailing_tracking_events_old", b(old), int64(40<<30)).
		AddRow("mailing_tracking_events_cur", b(cur), int64(90<<30)).
		AddRow("mailing_tracking_events_default", "DEFAULT", int64(1<<20))
}

// Default (flag unset): the row DELETE runs exactly as before; no catalog read.
func TestTrackingRetention_DefaultIsRowDelete(t *testing.T) {
	t.Setenv("TRACKING_RETENTION_MODE", "")
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectExec(`DELETE FROM mailing_tracking_events`).WillReturnResult(sqlmock.NewResult(0, 0))
	dc := &DataCleanupWorker{db: db}
	dc.cleanupTrackingEvents(context.Background())
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, "rows", CurrentTrackingRetentionStatus().Mode)
}

// Partition mode: no DELETE, no DDL — only the catalog read; expired months
// are reported, the current month and the DEFAULT partition never are.
func TestTrackingRetention_PartitionModeReportsAndRemovesNothing(t *testing.T) {
	t.Setenv("TRACKING_RETENTION_MODE", "partition")
	t.Setenv("TRACKING_RETENTION_DETACH_PARTITIONS", "")
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery(reTrackingParts).WithArgs("mailing_tracking_events").WillReturnRows(trackingPartRows())

	dc := &DataCleanupWorker{db: db}
	dc.cleanupTrackingEvents(context.Background())
	assert.NoError(t, mock.ExpectationsWereMet(), "any DELETE / ALTER would be an unexpected call")

	st := CurrentTrackingRetentionStatus()
	assert.Equal(t, "partition", st.Mode)
	require.Len(t, st.Expired, 1)
	assert.Equal(t, "mailing_tracking_events_old", st.Expired[0].Name)
	assert.EqualValues(t, int64(40<<30), st.ExpiredBytes)
}

// Detach happens only for a partition the operator named AND that is wholly
// past retention. The live month, an unknown name and an injection attempt are
// all refused.
func TestTrackingRetention_DetachOnlyNamedAndExpired(t *testing.T) {
	t.Setenv("TRACKING_RETENTION_MODE", "partition")
	t.Setenv("TRACKING_RETENTION_DETACH_PARTITIONS",
		"mailing_tracking_events_cur, mailing_tracking_events_nope, mailing_tracking_events_old; DROP TABLE x, mailing_tracking_events_old")
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery(reTrackingParts).WillReturnRows(trackingPartRows())
	mock.ExpectExec(`SET lock_timeout = '5s'`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`ALTER TABLE mailing_tracking_events DETACH PARTITION mailing_tracking_events_old CONCURRENTLY`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`RESET lock_timeout`).WillReturnResult(sqlmock.NewResult(0, 0))

	dc := &DataCleanupWorker{db: db}
	dc.cleanupTrackingEvents(context.Background())
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Contains(t, CurrentTrackingRetentionStatus().Detached, "mailing_tracking_events_old")
}

// A partition whose range ends inside the retention window is not expired.
func TestTrackingRetention_BoundaryMonthIsKept(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) // cutoff = 2026-09-02
	mock.ExpectQuery(reTrackingParts).WillReturnRows(sqlmock.NewRows([]string{"relname", "bound", "size"}).
		AddRow("mailing_tracking_events_2026_08", "FOR VALUES FROM ('2026-08-01 00:00:00+00') TO ('2026-09-01 00:00:00+00')", int64(1)).
		AddRow("mailing_tracking_events_2026_09", "FOR VALUES FROM ('2026-09-01 00:00:00+00') TO ('2026-10-01 00:00:00+00')", int64(1)))
	parts, err := listTrackingPartitions(context.Background(), db, now, 90)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	assert.True(t, parts[0].Expired, "August ends before the cutoff")
	assert.False(t, parts[1].Expired, "September still holds rows inside 90 days")
}
