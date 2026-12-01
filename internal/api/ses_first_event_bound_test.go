package api

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

func resetCampaignCreatedCache() {
	campaignCreatedMu.Lock()
	campaignCreatedCache = map[uuid.UUID]time.Time{}
	campaignCreatedMu.Unlock()
}

// timeNear matches a time.Time bind argument within a second of want.
type timeNear struct{ want time.Time }

func (m timeNear) Match(v driver.Value) bool {
	t, ok := v.(time.Time)
	if !ok {
		return false
	}
	d := t.Sub(m.want)
	return d > -time.Second && d < time.Second
}

// A recent campaign: the probe's floor is created_at - 1 day (1–2 partitions),
// and the creation time is read once, then served from memory.
func TestFirstEventBound_RecentCampaignUsesCreationFloor(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resetCampaignCreatedCache()
	t.Setenv("SES_FIRST_EVENT_CAMPAIGN_BOUND_DISABLED", "")
	h := &SESEventsHandler{db: db}
	camp, sub := uuid.New(), uuid.New()
	created := time.Now().Add(-3 * 24 * time.Hour).UTC()

	mock.ExpectQuery("SELECT created_at FROM mailing_campaigns WHERE id").WithArgs(camp).
		WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(created))
	mock.ExpectQuery("event_at >= \\$4 LIMIT 2").
		WithArgs(camp, sub, "opened", timeNear{created.Add(-24 * time.Hour)}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	if !h.isFirstEventForCampaign(context.Background(), camp, sub, "opened", false) {
		t.Fatal("count 1 must read as first")
	}

	// Second event of the same campaign: no campaign lookup; click variant
	// keeps its human-only predicate; count 2 = not first.
	mock.ExpectQuery("event_at >= \\$4 AND NOT COALESCE\\(is_machine_click, false\\) LIMIT 2").
		WithArgs(camp, sub, "clicked", timeNear{created.Add(-24 * time.Hour)}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	if h.isFirstEventForCampaign(context.Background(), camp, sub, "clicked", true) {
		t.Fatal("count 2 must not read as first")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Old campaign, unknown campaign, lookup error, kill switch → the unchanged
// 180-day floor. The floor is never LATER than creation - 1 day.
func TestFirstEventBound_FallsBackTo180Days(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	floor := now.Add(-180 * 24 * time.Hour)

	resetCampaignCreatedCache()
	t.Setenv("SES_FIRST_EVENT_CAMPAIGN_BOUND_DISABLED", "")
	old := uuid.New()
	mock.ExpectQuery("SELECT created_at FROM mailing_campaigns").
		WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(now.Add(-400 * 24 * time.Hour)))
	if got := firstEventLowerBound(context.Background(), db, old, now); !got.Equal(floor) {
		t.Fatalf("old campaign: got %v want %v", got, floor)
	}

	missing := uuid.New()
	mock.ExpectQuery("SELECT created_at FROM mailing_campaigns").
		WillReturnRows(sqlmock.NewRows([]string{"created_at"}))
	if got := firstEventLowerBound(context.Background(), db, missing, now); !got.Equal(floor) {
		t.Fatalf("missing campaign: got %v", got)
	}
	mock.ExpectQuery("SELECT created_at FROM mailing_campaigns").WillReturnError(errors.New("timeout"))
	if got := firstEventLowerBound(context.Background(), db, missing, now); !got.Equal(floor) {
		t.Fatalf("lookup error: got %v", got)
	}
	campaignCreatedMu.RLock()
	_, cached := campaignCreatedCache[missing]
	campaignCreatedMu.RUnlock()
	if cached {
		t.Fatal("a failed lookup must not be cached")
	}

	// Kill switch: no campaign lookup at all, even for a recent campaign.
	t.Setenv("SES_FIRST_EVENT_CAMPAIGN_BOUND_DISABLED", "true")
	if got := firstEventLowerBound(context.Background(), db, uuid.New(), now); !got.Equal(floor) {
		t.Fatalf("kill switch: got %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
