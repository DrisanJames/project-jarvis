package api

import (
	"testing"
	"time"

	"github.com/ignite/sparkpost-monitor/internal/engine"
)

// 2026-12-09 legacy GP: a 42-minute window at 15-minute cadence fits 3 slots, but
// minWavesPerISP sizes 4 waves — the 4th wave's people were never waved or mailed.
func TestBuildPMTAWaveSpecs_ShortWindowWavesEveryRecipient(t *testing.T) {
	start := time.Date(2026, 12, 9, 18, 30, 0, 0, time.UTC)
	plan := pmtaNormalizedPlan{
		ISP:       "yahoo",
		Cadence:   engine.PMTACadenceInput{Mode: "interval", EveryMinutes: 15},
		TimeSpans: []pmtaNormalizedTimeSpan{{StartAt: start, EndAt: start.Add(42 * time.Minute)}},
	}
	waves := buildPMTAWaveSpecs("c-short", plan, 248)
	total := 0
	for _, w := range waves {
		total += w.PlannedRecipients
		if w.ScheduledAt.After(start.Add(42 * time.Minute)) {
			t.Fatalf("wave %d at %s is past the window end", w.WaveNumber, w.ScheduledAt)
		}
	}
	if total != 248 {
		t.Fatalf("waved %d of 248 (the 12-09 defect waved 186)", total)
	}
	if len(waves) != 3 {
		t.Fatalf("want the 3 slots that fit, got %d", len(waves))
	}
}

// Negative control: a window that holds the 4 slots is planned exactly as before.
func TestBuildPMTAWaveSpecs_WindowThatFitsIsUnchanged(t *testing.T) {
	start := time.Date(2026, 12, 10, 9, 1, 0, 0, time.UTC)
	plan := pmtaNormalizedPlan{
		ISP:       "yahoo",
		Cadence:   engine.PMTACadenceInput{Mode: "interval", EveryMinutes: 15},
		TimeSpans: []pmtaNormalizedTimeSpan{{StartAt: start, EndAt: start.Add(606 * time.Minute)}},
	}
	waves := buildPMTAWaveSpecs("c-ok", plan, 410)
	total := 0
	for _, w := range waves {
		total += w.PlannedRecipients
		if w.PlannedRecipients > 46 {
			t.Fatalf("wave %d planned %d; origin/main plans at most 46 here", w.WaveNumber, w.PlannedRecipients)
		}
	}
	// origin/main output for this input (measured): 9 waves of <=46 at 75-min spacing.
	if total != 410 || len(waves) != 9 {
		t.Fatalf("got %d waves / %d recipients, want 9 / 410", len(waves), total)
	}
}
