package api

import (
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// tracking_engagement_sink.go routes the pixel/redirect handlers' and the SQS
// tracking consumer's per-event counter writes through the SES engagement
// batcher (ses_engagement_batcher.go).
//
// Before: every tracked open ran, as separate autocommit statements,
//
//	UPDATE mailing_campaigns   SET open_count = open_count + 1 ...
//	UPDATE mailing_subscribers SET total_opens = total_opens + 1, last_open_at ...
//	SELECT ... FROM mailing_subscribers            (updateEngagementScore)
//	UPDATE mailing_subscribers SET engagement_score = ...
//
// (clicks likewise). The batcher already writes exactly these columns for SES
// events: counters folded per id, one sorted multi-row UPDATE per flush,
// engagement_score recomputed inline with the same formula, drained on
// shutdown, deltas retained when a flush fails.
//
// Kill switch: TRACKING_ENGAGEMENT_BATCH_DISABLED=true (or the batcher not
// running, e.g. SES_ENGAGEMENT_BATCH=false) → Fold* returns false and the
// callers run the legacy synchronous statements.

// TrackingEngagementSink satisfies tracking.EngagementSink. The zero value is
// ready to use; it resolves the process-wide batcher on every call, so it can
// be wired before the SES handler (which owns the batcher) is constructed.
type TrackingEngagementSink struct{}

func trackingEngagementDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TRACKING_ENGAGEMENT_BATCH_DISABLED")), "true")
}

// foldTracking runs fold against the registered batcher while holding the
// registry read lock, so ShutdownSESEngagement (which unregisters under the
// write lock before draining) can never drain while a fold is half-applied,
// and no fold can land in a batcher after its final drain. Returns false
// (caller writes per event) when there is no batcher.
func foldTracking(fold func(b *sesEngagementBatcher)) bool {
	if trackingEngagementDisabled() {
		return false
	}
	sesBatcherMu.RLock()
	defer sesBatcherMu.RUnlock()
	if globalSESBatcher == nil {
		return false
	}
	fold(globalSESBatcher)
	return true
}

// FoldOpen folds one open: campaign open_count +1, subscriber total_opens +1,
// last_open_at, engagement_score. Returns false when nothing was folded.
func (TrackingEngagementSink) FoldOpen(campaignID, subscriberID uuid.UUID, at time.Time) bool {
	return foldTracking(func(b *sesEngagementBatcher) {
		b.addCampaign(campaignID, func(d *campaignDelta) { d.opens++ })
		b.addSubscriber(subscriberID, 1, 0, at)
	})
}

// FoldClick folds one click: campaign click_count +1, subscriber total_clicks
// +1, last_click_at, engagement_score. Returns false when nothing was folded.
func (TrackingEngagementSink) FoldClick(campaignID, subscriberID uuid.UUID, at time.Time) bool {
	return foldTracking(func(b *sesEngagementBatcher) {
		b.addCampaign(campaignID, func(d *campaignDelta) { d.clicks++ })
		b.addSubscriber(subscriberID, 0, 1, at)
	})
}
