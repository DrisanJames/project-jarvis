package contentdesk

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// Operator 2026-12-09: the desk's spend controls. Each test pins behaviour,
// not wiring.

func TestPriceForExactIDBeatsPrefix(t *testing.T) {
	if got := PriceFor("claude-opus-5-5"); got.InPerMTok != 4 || got.OutPerMTok != 20 {
		t.Fatalf("claude-opus-5-5 priced %+v, want $4/$20 (not claude-opus-5 by prefix)", got)
	}
	if got := PriceFor("claude-haiku-5-5"); got.OutPerMTok > PriceFor("claude-haiku-4-5").OutPerMTok {
		t.Fatalf("claude-haiku-5-5 priced %+v above haiku 4.5 — unknown-model fallback leaked", got)
	}
	// unknown model still prices at the most expensive known rate
	if got := PriceFor("claude-unknown-9"); got.OutPerMTok != 25 {
		t.Fatalf("unknown model priced %+v, want the max ($25 out)", got)
	}
}

func TestDefaultModelsAreCurrentGeneration(t *testing.T) {
	t.Setenv(EnvModelJudge, "")
	t.Setenv(EnvModelLight, "")
	m := ModelsFromEnv()
	if m.Judge != "claude-opus-5-5" || m.Light != "claude-haiku-5-5" {
		t.Fatalf("defaults %+v", m)
	}
	if m.Write != "claude-sonnet-5" {
		t.Fatalf("write tier %q: draft/revise send thinking disabled, which Sonnet 5.5 rejects", m.Write)
	}
}

func TestAdvisoryPassOffUnlessOptedIn(t *testing.T) {
	t.Setenv(EnvAdvisoryPass, "")
	if AdvisoryPassEnabled() {
		t.Fatal("advisory pass must be off by default")
	}
	t.Setenv(EnvAdvisoryPass, "1")
	if !AdvisoryPassEnabled() {
		t.Fatal("CONTENT_DESK_ADVISORY_PASS=1 must enable it")
	}
}

func TestArticleJudgmentsPerDayEnv(t *testing.T) {
	for raw, want := range map[string]int{"": 4, "0": 0, "6": 6, "-1": 4, "x": 4} {
		t.Setenv(EnvArticleJudgmentsPerDay, raw)
		if got := ArticleJudgmentsPerDay(); got != want {
			t.Fatalf("%q -> %d, want %d", raw, got, want)
		}
	}
}

func TestStageRunsSince(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	since := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(q("FROM content_pipeline_runs")).WithArgs("a1", StageJudgment, since).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(5))
	n, err := NewStore(db).StageRunsSince(context.Background(), "a1", StageJudgment, since)
	if err != nil || n != 5 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
