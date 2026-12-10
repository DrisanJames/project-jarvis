package contentdesk

import (
	"context"
	"math"
	"testing"
)

// Operator 2026-12-09 ("Optimize… That is insane"): the 12-10 spend cut.
// Each test pins behaviour, not wiring.

func TestRejudgeModelDefaultsToJudge(t *testing.T) {
	t.Setenv(EnvModelJudge, "")
	t.Setenv(EnvModelRejudge, "")
	m := ModelsFromEnv()
	if m.For(TierRejudge) != m.Judge {
		t.Fatalf("unset rejudge must fall back to the judge model: %+v", m)
	}
	t.Setenv(EnvModelJudge, "judge-x")
	if got := ModelsFromEnv().For(TierRejudge); got != "judge-x" {
		t.Fatalf("unset rejudge follows CONTENT_DESK_MODEL_JUDGE, got %q", got)
	}
	t.Setenv(EnvModelRejudge, "claude-sonnet-5-5")
	m = ModelsFromEnv()
	if m.For(TierRejudge) != "claude-sonnet-5-5" || m.For(TierJudge) != "judge-x" {
		t.Fatalf("rejudge must not move the judge tier: %+v", m)
	}
	if (ModelConfig{Judge: "j"}).For(TierRejudge) != "j" {
		t.Fatal("zero-value Rejudge must fall back to Judge")
	}
}

const oneRefJudgment = `{"items":[{"ref_index":0,"verdict":"supported","lost_qualifier":"","note":""},{"ref_index":1,"verdict":"supported","lost_qualifier":"","note":""}],"flags":[]}`

// The first judgment of a draft runs on the judge tier; a re-judgment after
// a revise / trim / editor round runs on the rejudge tier. The second pass
// stays on the judge tier.
func TestJudgeTierFirstVsRejudge(t *testing.T) {
	prev, refs := incrementalFixture()
	cur := changedB2(prev)

	first := &seqLLM{outs: []string{`{"items":[{"ref_index":0,"verdict":"supported","lost_qualifier":"","note":""},{"ref_index":1,"verdict":"supported","lost_qualifier":"","note":""},{"ref_index":2,"verdict":"supported","lost_qualifier":"","note":""},{"ref_index":3,"verdict":"supported","lost_qualifier":"","note":""}],"flags":[]}`}}
	if _, _, err := (&Pipeline{LLM: first}).judgeIncremental(context.Background(), PipelineInput{OrgID: "o"}, cur, refs, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(first.reqs) != 1 || first.reqs[0].Tier != TierJudge {
		t.Fatalf("first judgment tier %+v, want judge", first.reqs)
	}

	re := &seqLLM{outs: []string{oneRefJudgment}}
	if _, _, err := (&Pipeline{LLM: re}).judgeIncremental(context.Background(), PipelineInput{OrgID: "o"}, cur, refs, nil, carriedVerdicts(prev, cur, refs), &prev); err != nil {
		t.Fatal(err)
	}
	if len(re.reqs) != 1 || re.reqs[0].Tier != TierRejudge {
		t.Fatalf("re-judgment tier %+v, want rejudge", re.reqs)
	}

	sp := &seqLLM{outs: []string{oneRefJudgment}}
	if _, _, err := (&Pipeline{LLM: sp}).judgeCall(context.Background(), PipelineInput{OrgID: "o"}, secondReviewSystem, cur, refs[:2], nil, nil); err != nil {
		t.Fatal(err)
	}
	if sp.reqs[0].Tier != TierJudge {
		t.Fatalf("second pass tier %q, want judge", sp.reqs[0].Tier)
	}
}

// Haiku 5.5 is billed $0.10/$0.50 up to a 100K-token prompt (input + cache
// write + cache read) and $0.50/$2.50 above it; the ledger must not charge
// the small calls the large rate.
func TestCostUSDHaiku55PromptTiers(t *testing.T) {
	small := CostUSD("claude-haiku-5-5", 4712, 0, 0, 16, 0)
	if want := 4712*0.10/1e6 + 16*0.50/1e6; math.Abs(small-want) > 1e-12 {
		t.Fatalf("small prompt %v, want %v", small, want)
	}
	big := CostUSD("claude-haiku-5-5", 60_000, 0, 50_000, 1000, 0)
	if want := (60_000+0.1*50_000)*0.50/1e6 + 1000*2.50/1e6; math.Abs(big-want) > 1e-12 {
		t.Fatalf("over-100K prompt %v, want %v (cache reads count toward the threshold)", big, want)
	}
	if edge := CostUSD("claude-haiku-5-5", 100_000, 0, 0, 0, 0); math.Abs(edge-0.01) > 1e-12 {
		t.Fatalf("exactly 100K is the small tier: %v", edge)
	}
}

func TestCostUSDCacheReadMultiplier(t *testing.T) {
	if v := CostUSD("claude-opus-5-5", 0, 0, 1_000_000, 0, 0); math.Abs(v-0.20) > 1e-12 {
		t.Fatalf("opus 5.5 cache hit %v, want $0.20/MTok (0.05x)", v)
	}
	if v := CostUSD("claude-sonnet-5", 0, 0, 1_000_000, 0, 0); math.Abs(v-0.20) > 1e-12 {
		t.Fatalf("sonnet 5 cache hit %v, want $0.20/MTok (0.1x)", v)
	}
}

// The package runs without thinking and with room for its JSON (12-10: 9
// package runs truncated at max_tokens 4000 with thinking on).
func TestPackageStageNoThinking(t *testing.T) {
	llm := &seqLLM{outs: []string{`{"title":"t","excerpt":"e","meta_title":"m","meta_description":"d","subjects":["s"],"preheaders":["p"]}`}}
	p := &Pipeline{LLM: llm}
	_, _, _ = p.packageStage(context.Background(), PipelineInput{OrgID: "o"}, draftResult{Blocks: []Block{{ID: "b1", Type: "lede", Text: "A sentence."}}}, nil, Package{}, nil)
	if len(llm.reqs) != 1 {
		t.Fatalf("want one package call, got %d", len(llm.reqs))
	}
	r := llm.reqs[0]
	if r.Tier != TierLight || !r.NoThinking || r.MaxTokens < 8000 {
		t.Fatalf("package request tier=%s no_thinking=%v max_tokens=%d", r.Tier, r.NoThinking, r.MaxTokens)
	}
}

func TestReviseRoundsEnv(t *testing.T) {
	for raw, want := range map[string]int{"": 5, "3": 3, "1": 1, "5": 5, "0": 5, "6": 5, "x": 5} {
		t.Setenv(EnvReviseRounds, raw)
		if got := (&Pipeline{}).maxReviseRounds(); got != want {
			t.Fatalf("%q -> %d, want %d", raw, got, want)
		}
	}
	t.Setenv(EnvReviseRounds, "2")
	if got := (&Pipeline{MaxReviseRounds: 4}).maxReviseRounds(); got != 4 {
		t.Fatalf("an explicit Pipeline.MaxReviseRounds wins over the env, got %d", got)
	}
}
