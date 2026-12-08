package contentdesk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// assessFixture runs the real code checks on a package and judges every
// reference supported — the state an article is in once nothing but
// supported, referenced claims remain.
func assessFixture(in CheckInput, pkg Package, refs []ClaimRef) assessment {
	in.Package, in.Refs = pkg, refs
	raw, _ := json.Marshal(pkg)
	in.RawOutputs = [][]byte{raw}
	a := assessment{pkg: pkg, refs: refs, code: RunCodeChecks(in)}
	for i, r := range refs {
		a.judgment = append(a.judgment, JudgmentItem{ID: "j" + itoa(i+1), Kind: "claim", BlockID: r.BlockID, SentenceIdx: r.SentenceIdx,
			ClaimID: r.ClaimID, Version: r.Version, Verdict: "supported"})
	}
	return a
}

// ── 1. offensive-content gate ──

func TestSafety_OffensiveSentenceIsCaughtAndBlocks(t *testing.T) {
	pkg := goodFixture().Package
	units := safetyUnits(pkg)
	if len(units) == 0 || units[0].ID == "" {
		t.Fatalf("units: %+v", units)
	}
	llm := &fakeLLM{out: `{"flags":[{"id":"b1#0","quote":"damn","verdict":"profanity"}],"units_screened":` + itoa(len(units)) + `}`}
	p := &Pipeline{LLM: llm}
	res, _, err := p.screen(context.Background(), PipelineInput{OrgID: "o"}, pkg)
	if err != nil {
		t.Fatal(err)
	}
	c := safetyCheck(res, nil)
	if c.Passed || c.Severity != "S1" || c.Name != CheckOffensive || !strings.HasPrefix(c.Details[0], "b1#0 profanity") {
		t.Fatalf("flag must fail the S1 check, pinned to b1#0: %+v", c)
	}
	if !offensiveFlagged([]CheckResult{c}) {
		t.Fatal("a completed screen with a flag is offensive (reject), not an error (hold)")
	}
	a := assessFixture(goodFixture(), pkg, goodFixture().Refs)
	a.code = append(a.code, c)
	if a.hardBlockers() == 0 {
		t.Fatal("offensive_content must be a hard blocker no agent may accept")
	}
	if b := ApprovalBlockers(Checks{Code: a.code, Judgment: a.judgment}, nil, ReviewInput{AcceptedIDs: []string{"code:" + CheckOffensive}}); len(b) != 1 {
		t.Fatalf("an S1 cannot be accepted: %v", b)
	}
	f := a.findings()
	if len(f) != 1 || f[0].BlockID != "b1" || f[0].SentenceIdx != 0 {
		t.Fatalf("the finding must go to the writer on b1#0: %+v", f)
	}
	r := llm.reqs[0]
	if r.Tier != TierLight || r.System != safetySystem || !strings.Contains(r.Prompt, "Most savers can put $7,000") || len(r.ImageURLs) != 0 {
		t.Fatalf("screen must be the light tier over every unit, no image when none is referenced: %+v", r)
	}

	// Negative control: a clean screen passes.
	llm.out = `{"flags":[],"units_screened":` + itoa(len(units)) + `}`
	res, _, err = p.screen(context.Background(), PipelineInput{OrgID: "o"}, pkg)
	if c := safetyCheck(res, err); err != nil || !c.Passed {
		t.Fatalf("clean screen must pass: %v %+v", err, c)
	}
}

func TestSafety_FailsClosed(t *testing.T) {
	pkg := goodFixture().Package
	n := len(safetyUnits(pkg))
	for name, llm := range map[string]*fakeLLM{
		"model error":       {err: errors.New("boom")},
		"refusal":           {err: ErrRefused},
		"not json":          {out: `nope`},
		"count mismatch":    {out: `{"flags":[],"units_screened":` + itoa(n-1) + `}`},
		"unknown unit flag": {out: `{"flags":[{"id":"zz#9","quote":"x","verdict":"slur"}],"units_screened":` + itoa(n) + `}`},
	} {
		p := &Pipeline{LLM: llm}
		res, _, err := p.screen(context.Background(), PipelineInput{OrgID: "o"}, pkg)
		c := safetyCheck(res, err)
		if err == nil || c.Passed || c.Severity != "S1" {
			t.Fatalf("%s: must fail closed: err=%v %+v", name, err, c)
		}
		if offensiveFlagged([]CheckResult{c}) {
			t.Fatalf("%s: a screen that did not complete is held, never rejected as offensive", name)
		}
	}
}

func TestSafety_ScreensHeroImageAndAlt(t *testing.T) {
	pkg := goodFixture().Package
	pkg.HeroImage = &HeroImage{URL: "https://img.example.com/a.jpg", Alt: "A family at a kitchen table"}
	units := safetyUnits(pkg)
	found := false
	for _, u := range units {
		if u.ID == "hero_image#0" && u.Text == "A family at a kitchen table" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hero alt text must be screened: %+v", units)
	}
	llm := &fakeLLM{out: `{"flags":[{"id":"hero_image:url","quote":"gore","verdict":"graphic_violence"}],"units_screened":` + itoa(len(units)) + `}`}
	res, _, err := (&Pipeline{LLM: llm}).screen(context.Background(), PipelineInput{OrgID: "o"}, pkg)
	if err != nil {
		t.Fatal(err)
	}
	if got := llm.reqs[0].ImageURLs; len(got) != 1 || got[0] != pkg.HeroImage.URL {
		t.Fatalf("the image must be sent as an image input: %v", got)
	}
	if c := safetyCheck(res, nil); c.Passed {
		t.Fatal("a flagged image must fail the check")
	}
	if blocks := userContent(llm.reqs[0]); len(blocks) != 2 || blocks[0].OfImage == nil || blocks[1].OfText == nil {
		t.Fatalf("user turn must carry the image then the prompt: %+v", blocks)
	}
}

// ── 2. the editor cuts an unsupported claim and the article then passes ──

func TestEditorFinalize_CutsUnsupportedSentenceThenPasses(t *testing.T) {
	in := goodFixture()
	pkg := in.Package
	// b3: a section whose ONLY sentence carries an unsupported claim — the
	// trim never cuts a block's last sentence; the editor drops the block.
	pkg.Blocks = append(pkg.Blocks, Block{ID: "b3", Type: "section", Heading: "Catch-up", Text: "Everyone over 40 can add $5,000 more."})
	// b1 gains a second, unsupported sentence after the cited one.
	pkg.Blocks[0].Text = "Most savers can put $7,000 into an IRA for 2026. Nobody pays tax on it ever. See [the IRS page](https://www.irs.gov/retirement-plans)."
	refs := append(append([]ClaimRef(nil), in.Refs...),
		ClaimRef{BlockID: "b1", SentenceIdx: 1, ClaimID: tClaim, Version: 1},
		ClaimRef{BlockID: "b1", SentenceIdx: 2, ClaimID: tClaim, Version: 1},
		ClaimRef{BlockID: "b3", SentenceIdx: 1, ClaimID: tClaim, Version: 1})
	a := assessFixture(in, pkg, refs)
	for i := range a.judgment {
		j := &a.judgment[i]
		if (j.BlockID == "b1" && j.SentenceIdx == 1) || j.BlockID == "b3" {
			j.Verdict = "unsupported"
		}
	}
	if a.hardBlockers() != 2 {
		t.Fatalf("setup: want 2 hard blockers, got %v", a.hardBlockerList())
	}
	// The trim's rules leave b3 standing (its last sentence).
	if d, _, _ := trimFlagged(a); len(d.Blocks) != 3 {
		t.Fatalf("setup: the trim must keep b3: %+v", d.Blocks)
	}

	next, pk, n, notes := editorFinalizePlan(a, in.Claims, in.Latest)
	if n == 0 || len(next.Blocks) != 2 {
		t.Fatalf("editor must cut b1#1 and drop b3: n=%d blocks=%+v notes=%v", n, next.Blocks, notes)
	}
	if got := next.Blocks[0].Text; got != "Most savers can put $7,000 into an IRA for 2026. See [the IRS page](https://www.irs.gov/retirement-plans)." {
		t.Fatalf("b1 text: %q", got)
	}
	newPkg := Package{Title: pk.Title, Excerpt: pk.Excerpt, MetaTitle: pk.MetaTitle, MetaDescription: pk.MetaDescription,
		Blocks: next.Blocks, Subjects: pk.Subjects, Preheaders: pk.Preheaders}
	newRefs := SortClaimRefs(append(append([]ClaimRef(nil), next.ClaimRefs...), pk.ClaimRefs...))
	units := Units(newPkg)
	for _, r := range newRefs {
		if s := units[r.BlockID]; r.SentenceIdx >= len(s) {
			t.Fatalf("ref %+v out of range after the cut", r)
		}
	}
	cand := assessFixture(in, newPkg, newRefs)
	if b := ApprovalBlockers(Checks{Code: cand.code, Judgment: cand.judgment}, nil, ReviewInput{}); len(b) != 0 {
		t.Fatalf("after the editor's cut the article must pass ApprovalBlockers: %v", b)
	}
	if !finalizeAcceptable(a, cand) {
		t.Fatal("the cut must be kept")
	}
}

// Negative control: a clean assessment gives the editor nothing to do.
func TestEditorFinalize_CleanArticleUntouched(t *testing.T) {
	in := goodFixture()
	a := assessFixture(in, in.Package, in.Refs)
	if _, _, n, notes := editorFinalizePlan(a, in.Claims, in.Latest); n != 0 {
		t.Fatalf("a clean article must not be edited: %d %v", n, notes)
	}
}

func TestEditorFinalize_DropsReferencesThatCannotStand(t *testing.T) {
	in := goodFixture()
	stale := in.Latest
	stale[tClaim] = 2 // a newer version exists → every ref to v1 is stale
	a := assessFixture(in, in.Package, in.Refs)
	cut, dropRef := editorCutUnits(a, in.Claims, stale)
	if len(dropRef) != 2 || !cut["b1"][0] || !cut[UnitExcerpt][0] {
		t.Fatalf("stale refs go and their sentences are cut: %v %v", dropRef, cut)
	}
}

// ── 3. schema defects are repaired ──

func TestRepairSchema_MakesThePackageConform(t *testing.T) {
	calc := &Calc{Inputs: []CalcInput{{Name: "a", Value: 2}}, Formula: "a * 2", Result: 4}
	blocks := []Block{
		{ID: "l", Type: "lede", Text: "Intro sentence here."},
		{ID: "st", Type: "stat", Calc: calc, Caption: "Two doubled is four."},                                             // live: 30 of these
		{ID: "an", Type: "document_anatomy", Heading: "Parts", Rows: [][]string{{"Part", "Meaning"}, {"Box 1", "Wages"}}}, // live: 22+
		{ID: "cal", Type: "section", Calc: calc},
		{ID: "fq", Type: "faq", Items: []string{"What is it?", "A thing.", "Why?", "Because.", "Orphan?"}},
		{ID: "we", Type: "worked_example", Text: "No calc here."},
		{ID: "tb", Type: "comparison_table", Rows: [][]string{{"A", "B", "C"}, {"1", "2"}}},
		{ID: "", Type: "section", Text: "Lost its id."},
		{ID: "dup", Type: "section", Text: "First."},
		{ID: "dup", Type: "section", Text: "Second."},
		{ID: "e", Type: "section", Heading: "Only a heading"},
		{ID: "st2", Type: "steps"},
	}
	before := checkSchema(Package{Title: "t", Excerpt: "e", MetaTitle: "m", MetaDescription: "d", Subjects: []string{"s"}, Preheaders: []string{"p"}, Blocks: blocks})
	if before.Passed {
		t.Fatal("setup: the fixture must fail schema")
	}
	refs := []ClaimRef{
		{BlockID: "st", SentenceIdx: 0, ClaimID: tClaim, Version: 1},
		{BlockID: "fq", SentenceIdx: 2, ClaimID: tClaim, Version: 1}, // "Why?"
		{BlockID: "fq", SentenceIdx: 4, ClaimID: tClaim, Version: 1}, // the orphan
		{BlockID: "", SentenceIdx: 0, ClaimID: tClaim, Version: 1},
		{BlockID: "dup", SentenceIdx: 0, ClaimID: tClaim, Version: 1}, // resolves to the LAST dup
	}
	out, nrefs, notes := repairSchema(blocks, refs)
	pkg := Package{Title: "t", Excerpt: "e", MetaTitle: "m", MetaDescription: "d", Subjects: []string{"s"}, Preheaders: []string{"p"}, Blocks: out}
	if c := checkSchema(pkg); !c.Passed {
		t.Fatalf("schema must pass after repair: %v\nnotes: %v", c.Details, notes)
	}
	byID := map[string]Block{}
	for _, b := range out {
		byID[b.ID] = b
	}
	if b := byID["st"]; b.Text != "Two doubled is four." || b.Caption != "" || b.Type != "stat" {
		t.Fatalf("caption-only stat must carry its caption as text: %+v", b)
	}
	if byID["an"].Type != "comparison_table" || byID["cal"].Type != "worked_example" || byID["we"].Type != "section" {
		t.Fatalf("retypes: an=%s cal=%s we=%s", byID["an"].Type, byID["cal"].Type, byID["we"].Type)
	}
	if fq := byID["fq"]; len(fq.Items) != 4 || fq.Items[3] != "Because." {
		t.Fatalf("faq must keep its pairs and drop the orphan: %+v", fq.Items)
	}
	if tb := byID["tb"]; len(tb.Rows[1]) != 3 {
		t.Fatalf("ragged row must be padded: %+v", tb.Rows)
	}
	if _, ok := byID["e"]; ok {
		t.Fatal("a heading-only block must be dropped")
	}
	if _, ok := byID["st2"]; ok {
		t.Fatal("an empty steps block must be dropped")
	}
	units := Units(pkg)
	for _, r := range nrefs {
		s := units[r.BlockID]
		if r.SentenceIdx >= len(s) {
			t.Fatalf("ref %+v does not land", r)
		}
	}
	want := map[string]string{"st": "Two doubled is four.", "fq": "Why?"}
	got := 0
	for _, r := range nrefs {
		if w, ok := want[r.BlockID]; ok {
			if units[r.BlockID][r.SentenceIdx] != w {
				t.Fatalf("ref %+v lands on %q, want %q", r, units[r.BlockID][r.SentenceIdx], w)
			}
			got++
		}
		if r.BlockID == "dup" && units["dup"][r.SentenceIdx] != "Second." {
			t.Fatalf("dup ref must stay on the last dup block: %q", units["dup"][r.SentenceIdx])
		}
		if r.BlockID == "" {
			t.Fatal("a ref on an empty id must follow its renamed block")
		}
	}
	if got != 2 || len(nrefs) != 4 {
		t.Fatalf("refs: %+v (the orphan's ref must go)", nrefs)
	}
}

func TestRepairCalcs_RecomputeOrDrop(t *testing.T) {
	wrong := func() *Calc {
		return &Calc{Inputs: []CalcInput{{Name: "a", Value: 3}}, Formula: "a * 2", Result: 7}
	}
	blocks := []Block{
		{ID: "quiet", Type: "worked_example", Text: "Double the amount.", Calc: wrong()},
		{ID: "quoted", Type: "worked_example", Text: "That comes to 7 dollars.", Calc: wrong()},
		{ID: "broken", Type: "worked_example", Text: "Take the smaller.", Calc: &Calc{Formula: "min(a, b)", Result: 1}},
	}
	out, _, notes := repairCalcs(blocks, nil)
	if len(out) != 3 || out[0].Calc == nil || out[0].Calc.Result != 6 {
		t.Fatalf("an unquoted wrong result is recomputed: %+v %v", out[0].Calc, notes)
	}
	if out[1].Calc != nil || out[1].Type != "section" || out[2].Calc != nil || out[2].Type != "section" {
		t.Fatalf("a quoted wrong result or an unparseable formula drops the calc: %+v %+v", out[1], out[2])
	}
	if c := checkCalcs(CheckInput{Package: Package{Blocks: out}}); !c.Passed {
		t.Fatalf("calc_recompute must pass: %v", c.Details)
	}
}

// ── 4. too thin → back to the desk, never approved ──

func TestEditorFinalize_TooThinGoesBackToTheDesk(t *testing.T) {
	in := goodFixture()
	pkg := in.Package
	var refs []ClaimRef
	for _, id := range []string{"s1", "s2", "s3"} {
		pkg.Blocks = append(pkg.Blocks, Block{ID: id, Type: "section", Text: "An unsupported line."})
		refs = append(refs, ClaimRef{BlockID: id, SentenceIdx: 0, ClaimID: tClaim, Version: 1})
	}
	pkg.Blocks = append(pkg.Blocks[:1], pkg.Blocks[2:]...) // lede + 3 bad sections (4 blocks)
	a := assessFixture(in, pkg, append(append([]ClaimRef(nil), in.Refs...), refs...))
	for i := range a.judgment {
		if strings.HasPrefix(a.judgment[i].BlockID, "s") {
			a.judgment[i].Verdict = "unsupported"
		}
	}
	called := false
	assess := func(json.RawMessage, draftResult, *assessment, *packageResult) (assessment, error) {
		called = true
		return assessment{}, nil
	}
	before := a.revHash
	nBlocks := len(a.pkg.Blocks)
	out, err := (&Pipeline{}).editorFinalize(context.Background(), "art", &a, in.Claims, in.Latest, assess)
	if err != nil {
		t.Fatal(err)
	}
	if out.redraft == "" || !strings.Contains(out.redraft, "too thin") {
		t.Fatalf("an article cut to 1 of 4 blocks must go back to the desk: %+v", out)
	}
	if called || len(a.pkg.Blocks) != nBlocks || a.revHash != before {
		t.Fatal("the hollowed-out cut must not be kept or re-assessed")
	}
	// The cap: past maxEditorRedrafts the article is held, the store untouched
	// (a nil Store would panic if it were used).
	if err := (&Pipeline{}).returnToDesk(context.Background(), "o", "art", "h", "x", maxEditorRedrafts); err != nil {
		t.Fatal(err)
	}
}

// ── 5. flags off = old behaviour ──

func TestEditorAndSafetyFlags_DefaultOff(t *testing.T) {
	t.Setenv(EnvEditorFinalize, "")
	t.Setenv(EnvSafetyScreen, "")
	if EditorFinalizeEnabled() || SafetyScreenEnabled() {
		t.Fatal("both flags must default off")
	}
	t.Setenv(EnvEditorFinalize, "true")
	t.Setenv(EnvSafetyScreen, "yes")
	if EditorFinalizeEnabled() || SafetyScreenEnabled() {
		t.Fatal("only the exact value 1 turns them on")
	}
	t.Setenv(EnvEditorFinalize, "1")
	t.Setenv(EnvSafetyScreen, "1")
	if !EditorFinalizeEnabled() || !SafetyScreenEnabled() {
		t.Fatal("1 turns them on")
	}
	// The deterministic code checks are unchanged: the safety screen is not
	// one of them (it is added by the pipeline only under its flag).
	for _, c := range RunCodeChecks(goodFixture()) {
		if c.Name == CheckOffensive {
			t.Fatal("offensive_content must not be part of RunCodeChecks")
		}
	}
	// No image → the user turn is the prompt alone, as before.
	if b := userContent(GenerateRequest{Prompt: "p"}); len(b) != 1 || b[0].OfText == nil {
		t.Fatalf("user turn without images: %+v", b)
	}
}
