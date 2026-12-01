package api

import (
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

func withGlobalBatcher(t *testing.T, b *sesEngagementBatcher) {
	t.Helper()
	sesBatcherMu.RLock()
	prev := globalSESBatcher
	sesBatcherMu.RUnlock()
	registerSESBatcher(b)
	t.Cleanup(func() { registerSESBatcher(prev) })
}

// Tracked opens and clicks fold into the batcher: no statement per event, one
// campaign statement and one subscriber statement per flush.
func TestTrackingEngagementSink_FoldsIntoBatcher(t *testing.T) {
	b, mock := newBatcherForTest(t)
	withGlobalBatcher(t, b)
	t.Setenv("TRACKING_ENGAGEMENT_BATCH_DISABLED", "")
	camp, sub := uuid.New(), uuid.New()
	at := time.Now().UTC()

	for i := 0; i < 40; i++ {
		if !(TrackingEngagementSink{}).FoldOpen(camp, sub, at) {
			t.Fatal("open not folded")
		}
	}
	if !(TrackingEngagementSink{}).FoldClick(camp, sub, at) {
		t.Fatal("click not folded")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a statement ran before flush: %v", err)
	}
	b.mu.Lock()
	cd, sd := b.campaigns[camp], b.subscribers[sub]
	b.mu.Unlock()
	if cd == nil || cd.opens != 40 || cd.clicks != 1 || cd.uniqueOpens != 0 {
		t.Fatalf("campaign delta = %+v", cd)
	}
	if sd == nil || sd.opens != 40 || sd.clicks != 1 || !sd.lastOpen.Equal(at) || !sd.lastClick.Equal(at) {
		t.Fatalf("subscriber delta = %+v", sd)
	}

	mock.ExpectExec("UPDATE mailing_campaigns c SET").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE mailing_subscribers s SET").WillReturnResult(sqlmock.NewResult(0, 1))
	b.flush()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative paths: kill switch on, or no batcher running → Fold* declines and
// nothing is queued, so the callers run their legacy statements.
func TestTrackingEngagementSink_DeclinesWhenOffOrAbsent(t *testing.T) {
	b, _ := newBatcherForTest(t)
	withGlobalBatcher(t, b)
	camp, sub := uuid.New(), uuid.New()

	t.Setenv("TRACKING_ENGAGEMENT_BATCH_DISABLED", "true")
	if (TrackingEngagementSink{}).FoldOpen(camp, sub, time.Now()) || (TrackingEngagementSink{}).FoldClick(camp, sub, time.Now()) {
		t.Fatal("folded with the kill switch on")
	}
	if c, s := b.pending(); c != 0 || s != 0 {
		t.Fatalf("kill switch on but %d/%d queued", c, s)
	}

	t.Setenv("TRACKING_ENGAGEMENT_BATCH_DISABLED", "")
	registerSESBatcher(nil)
	if (TrackingEngagementSink{}).FoldOpen(camp, sub, time.Now()) {
		t.Fatal("folded with no batcher running")
	}
}

// B1 shutdown: ShutdownSESEngagement unregisters the batcher before its final
// drain, so a tracked open arriving afterwards (the SQS consumer's last batch,
// a pixel hit while HTTP is still up) declines and is written per event —
// it is never folded into a batcher that has stopped flushing.
func TestTrackingEngagementSink_DeclinesAfterShutdown(t *testing.T) {
	b, mock := newBatcherForTest(t)
	go b.run() // interval 1h: only the shutdown drain flushes
	withGlobalBatcher(t, b)
	t.Setenv("TRACKING_ENGAGEMENT_BATCH_DISABLED", "")
	camp, sub := uuid.New(), uuid.New()

	// Negative control: while registered, the open folds.
	if !(TrackingEngagementSink{}).FoldOpen(camp, sub, time.Now()) {
		t.Fatal("open not folded while the batcher is registered")
	}
	mock.ExpectExec("UPDATE mailing_campaigns c SET").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE mailing_subscribers s SET").WillReturnResult(sqlmock.NewResult(0, 1))
	ShutdownSESEngagement()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("final drain did not write the folded open: %v", err)
	}

	if (TrackingEngagementSink{}).FoldOpen(camp, sub, time.Now()) || (TrackingEngagementSink{}).FoldClick(camp, sub, time.Now()) {
		t.Fatal("folded into a batcher that was already shut down — that open/click would be lost")
	}
	if c, s := b.pending(); c != 0 || s != 0 {
		t.Fatalf("%d/%d deltas stranded in the stopped batcher", c, s)
	}
}
