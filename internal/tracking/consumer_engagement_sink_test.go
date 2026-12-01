package tracking

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type fakeSink struct {
	accept        bool
	opens, clicks int
	camp, sub     uuid.UUID
}

func (f *fakeSink) FoldOpen(c, s uuid.UUID, _ time.Time) bool {
	if !f.accept {
		return false
	}
	f.opens++
	f.camp, f.sub = c, s
	return true
}

func (f *fakeSink) FoldClick(c, s uuid.UUID, _ time.Time) bool {
	if !f.accept {
		return false
	}
	f.clicks++
	f.camp, f.sub = c, s
	return true
}

// expectOpenPrefix sets up everything processOpen runs before the counters.
func expectOpenPrefix(mock sqlmock.Sqlmock, now time.Time) {
	mock.ExpectQuery(`(?is)SELECT\s+EXISTS.*event_type\s*=\s*'opened'`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery(`(?is)INSERT\s+INTO\s+mailing_open_dedupe`).
		WillReturnRows(sqlmock.NewRows([]string{"true"}).AddRow(true))
	mock.ExpectQuery(`(?is)SELECT\s+email\s+FROM\s+mailing_subscribers`).
		WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow("foo@gmail.com"))
	mock.ExpectQuery(`(?is)SELECT\s+event_at.*event_type\s*=\s*'sent'`).
		WillReturnRows(sqlmock.NewRows([]string{"event_at"}))
	mock.ExpectExec(openInsertRegex.String()).WillReturnResult(sqlmock.NewResult(0, 1))
}

func sinkOpenEvt(now time.Time) TrackingEvent {
	return TrackingEvent{EventType: EventOpen, OrgID: testOrgID, CampaignID: testCampaignID,
		SubscriberID: testSubscriberID, EmailID: testEmailID, IPAddress: "1.2.3.4",
		UserAgent: "Mozilla/5.0 (X11; Linux x86_64)", Timestamp: now}
}

// With an accepting sink, an open runs NONE of the per-event counter
// statements (campaign open_count, subscriber total_opens, the engagement
// SELECT+UPDATE). sqlmock fails on any unexpected statement.
func TestProcessOpen_SinkAccepts_NoPerEventCounterSQL(t *testing.T) {
	c, mock := newConsumer(t)
	sink := &fakeSink{accept: true}
	c.SetEngagementSink(sink)
	now := time.Now().UTC()

	expectOpenPrefix(mock, now)
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_inbox_profiles`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?is)SELECT\s+COALESCE\(from_email.*FROM\s+mailing_campaigns`).
		WillReturnRows(sqlmock.NewRows([]string{"from_email"}).AddRow(""))

	require.NoError(t, c.processOpen(context.Background(), sinkOpenEvt(now)))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, 1, sink.opens)
	require.Equal(t, uuid.MustParse(testCampaignID), sink.camp)
	require.Equal(t, uuid.MustParse(testSubscriberID), sink.sub)
}

// Negative path: a sink that declines (kill switch / batcher absent) leaves
// the legacy synchronous statements in place, in the legacy order.
func TestProcessOpen_SinkDeclines_LegacyStatementsRun(t *testing.T) {
	c, mock := newConsumer(t)
	sink := &fakeSink{accept: false}
	c.SetEngagementSink(sink)
	now := time.Now().UTC()

	expectOpenPrefix(mock, now)
	mock.ExpectExec(`UPDATE\s+mailing_campaigns\s+SET\s+open_count`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE\s+mailing_subscribers\s+SET\s+total_opens`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_inbox_profiles`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?is)SELECT\s+COALESCE\(total_opens,0\)`).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(10, 1, 50, nil))
	mock.ExpectExec(`UPDATE\s+mailing_subscribers\s+SET\s+engagement_score`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?is)SELECT\s+COALESCE\(from_email.*FROM\s+mailing_campaigns`).
		WillReturnRows(sqlmock.NewRows([]string{"from_email"}).AddRow(""))

	require.NoError(t, c.processOpen(context.Background(), sinkOpenEvt(now)))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, 0, sink.opens)
}

// A duplicate SQS delivery (dedupe row already present) must not reach the sink.
func TestProcessOpen_Duplicate_NotFolded(t *testing.T) {
	c, mock := newConsumer(t)
	sink := &fakeSink{accept: true}
	c.SetEngagementSink(sink)
	now := time.Now().UTC()

	mock.ExpectQuery(`(?is)SELECT\s+EXISTS.*event_type\s*=\s*'opened'`).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery(`(?is)INSERT\s+INTO\s+mailing_open_dedupe`).
		WillReturnRows(sqlmock.NewRows([]string{"true"})) // ON CONFLICT DO NOTHING → no row

	require.NoError(t, c.processOpen(context.Background(), sinkOpenEvt(now)))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, 0, sink.opens)
}
