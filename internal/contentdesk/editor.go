package contentdesk

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

// Editor finalize (operator 2026-12-08: "Why not have the editor make those
// adjustments? The role is editor."). Measured 12-08: 164 articles sat in
// in_review because agentReview holds on hardBlockerList (S1 code checks and
// claim findings) and the trim (trim.go) is deliberately timid — it never
// cuts a block's last sentence, item, FAQ pair, a heading or a table row,
// abandons the whole pass when one cut makes things worse, repairs no schema
// defect but a calc-less worked_example, and never touches a failed
// calculation. The finalize pass is the editor doing the rest, deterministically:
//
//   - cut every unit that still carries a hard finding (unreferenced or not
//     supported claim, a reference that does not resolve / is stale / cites
//     an unsupported claim or a calculation claim that does not recompute, a
//     fabricated trust phrase, an offensive-content flag) — including a
//     block's last sentence, a heading or a table row; a block left with no
//     content is dropped;
//   - repair the schema defects an editor can fix without writing a fact:
//     caption-only blocks get their caption as text, a table typed as
//     something else becomes a comparison_table, a calc-only block becomes a
//     worked_example, ragged table rows are padded, an odd FAQ keeps only real
//     question/answer pairs, empty or duplicate ids are renamed;
//   - recompute a failed block calculation when its stated result is quoted
//     nowhere in the block, otherwise drop the calculation.
//
// It never adds a fact and never invents a source. The result is re-assessed
// (code checks + judgment on what changed) and kept under trimAcceptable. An
// article the pass hollowed out (degenerateRevision — the existing collapse
// rule) or that still has a blocker no agent may accept goes back to the desk
// for a fresh draft instead of waiting for a person.
const EnvEditorFinalize = "CONTENT_DESK_EDITOR_FINALIZE"

// EditorFinalizeEnabled reports CONTENT_DESK_EDITOR_FINALIZE=1 (default off).
func EditorFinalizeEnabled() bool { return strings.TrimSpace(os.Getenv(EnvEditorFinalize)) == "1" }

const (
	// AgentEditor files the "changes" review that sends an article back to
	// the desk for a fresh draft; its count keys the redraft (draft stage hash).
	AgentEditor = "content-desk-editor"
	// AgentEditorRequeue files the "changes" review the admin requeue uses to
	// push an in_review article back through the editor. It does NOT count as
	// a redraft: the cached draft replays and only the new passes run.
	AgentEditorRequeue = "content-desk-editor-requeue"
	// maxEditorRedrafts bounds fresh drafts per article. A cost bound on a
	// loop, not a quality threshold: after it the article stays in review.
	maxEditorRedrafts = 2
)

// unitPos locates one BlockSentences unit inside its block.
type unitPos struct {
	kind string // heading | text | item | row | caption
	n    int    // item index / row index / sentence index within text or caption
}

func blockUnitLayout(b Block) []unitPos {
	var out []unitPos
	if strings.TrimSpace(b.Heading) != "" {
		out = append(out, unitPos{kind: "heading"})
	}
	for i := range SplitSentences(b.Text) {
		out = append(out, unitPos{kind: "text", n: i})
	}
	for k, it := range b.Items {
		for range SplitSentences(it) {
			out = append(out, unitPos{kind: "item", n: k})
		}
	}
	for r := range b.Rows {
		out = append(out, unitPos{kind: "row", n: r})
	}
	for i := range SplitSentences(b.Caption) {
		out = append(out, unitPos{kind: "caption", n: i})
	}
	return out
}

// cutBlockUnits removes the given unit indices from a block. A cut inside a
// list item removes the item; inside an FAQ it removes the question/answer
// pair. Unlike trimWhere it may remove the last sentence, the heading or a
// row: the editor's final pass. remap maps every surviving old unit index to
// its new one. If the rebuilt block does not re-split to the expected units
// the block is returned unchanged (ok=false).
func cutBlockUnits(b Block, drop map[int]bool) (Block, map[int]int, int, bool) {
	layout := blockUnitLayout(b)
	ident := map[int]int{}
	for i := range layout {
		ident[i] = i
	}
	if len(drop) == 0 {
		return b, ident, 0, true
	}
	dropItem, dropRow, dropText, dropCap := map[int]bool{}, map[int]bool{}, map[int]bool{}, map[int]bool{}
	dropHeading := false
	for i, u := range layout {
		if !drop[i] {
			continue
		}
		switch u.kind {
		case "heading":
			dropHeading = true
		case "text":
			dropText[u.n] = true
		case "item":
			dropItem[u.n] = true
			if b.Type == "faq" {
				dropItem[u.n^1] = true // the pair: 0↔1, 2↔3 …
			}
		case "row":
			dropRow[u.n] = true
		case "caption":
			dropCap[u.n] = true
		}
	}
	nb := b
	if dropHeading {
		nb.Heading = ""
	}
	keepSents := func(s string, dropped map[int]bool) string {
		var kept []string
		for i, x := range SplitSentences(s) {
			if !dropped[i] {
				kept = append(kept, x)
			}
		}
		return strings.Join(kept, " ")
	}
	nb.Text = keepSents(b.Text, dropText)
	nb.Caption = keepSents(b.Caption, dropCap)
	nb.Items = nil
	for k, it := range b.Items {
		if !dropItem[k] && k < len(b.Items) {
			nb.Items = append(nb.Items, it)
		}
	}
	nb.Rows = nil
	for r, row := range b.Rows {
		if !dropRow[r] {
			nb.Rows = append(nb.Rows, row)
		}
	}
	remap := map[int]int{}
	removed, next := 0, 0
	for i, u := range layout {
		gone := false
		switch u.kind {
		case "heading":
			gone = dropHeading
		case "text":
			gone = dropText[u.n]
		case "item":
			gone = dropItem[u.n]
		case "row":
			gone = dropRow[u.n]
		case "caption":
			gone = dropCap[u.n]
		}
		if gone {
			removed++
			continue
		}
		remap[i] = next
		next++
	}
	if len(BlockSentences(nb)) != next {
		return b, ident, 0, false
	}
	return nb, remap, removed, true
}

// blockHasContent: anything a reader gets beyond a heading.
func blockHasContent(b Block) bool {
	return strings.TrimSpace(b.Text) != "" || len(b.Items) > 0 || len(b.Rows) > 0 || b.Calc != nil || strings.TrimSpace(b.Caption) != ""
}

// editorCutUnits are the units the finalize pass cuts: every hard claim
// finding, every reference that cannot stand, fabricated trust phrases and
// offensive-content flags. dropRef marks references removed outright.
func editorCutUnits(a assessment, claims map[string]Claim, latest map[string]int) (map[string]map[int]bool, map[int]bool) {
	cut := map[string]map[int]bool{}
	mark := func(id string, i int) {
		if cut[id] == nil {
			cut[id] = map[int]bool{}
		}
		cut[id][i] = true
	}
	for _, j := range a.judgment {
		if j.Kind == "unreferenced_claim" || (j.Kind == "claim" && j.Verdict != "supported") {
			mark(j.BlockID, j.SentenceIdx)
		}
	}
	units := Units(a.pkg)
	dropRef := map[int]bool{}
	for i, r := range a.refs {
		sents, ok := units[r.BlockID]
		if !ok || r.SentenceIdx < 0 || r.SentenceIdx >= len(sents) {
			dropRef[i] = true // points at nothing: the reference goes, no sentence to cut
			continue
		}
		c, ok := claims[ClaimVersionKey(r.ClaimID, r.Version)]
		bad := !ok || c.Status != ClaimSupported || latest[r.ClaimID] > r.Version
		if ok && !bad && c.Type == ClaimCalculation {
			if c.Calc == nil {
				bad = true
			} else if _, match, err := CalcMatches(*c.Calc); err != nil || !match {
				bad = true
			}
		}
		if bad {
			dropRef[i] = true
			mark(r.BlockID, r.SentenceIdx)
		}
	}
	for id, sents := range units {
		for i, s := range sents {
			if trustTextRE.MatchString(s) {
				mark(id, i)
			}
		}
	}
	for _, c := range a.code {
		if c.Passed || c.Name != CheckOffensive {
			continue
		}
		for _, d := range c.Details {
			if m := checkDetailUnitRE.FindStringSubmatch(d); m != nil {
				idx, _ := strconv.Atoi(m[2])
				mark(m[1], idx)
			}
		}
	}
	return cut, dropRef
}

// repairSchema makes each block conform to checkSchema where that needs no
// new wording. Unit indices are preserved except where units are removed
// (FAQ orphans, header-only tables), which go through cutBlockUnits.
// Returns the blocks, the remapped refs and what it did.
func repairSchema(blocks []Block, refs []ClaimRef) ([]Block, []ClaimRef, []string) {
	var notes []string
	// ids first: refs resolve to the LAST block of a duplicated id (Units).
	lastOf := map[string]int{}
	for i, b := range blocks {
		lastOf[strings.TrimSpace(b.ID)] = i
	}
	used := map[string]bool{}
	for _, b := range blocks {
		used[b.ID] = true
	}
	fresh := func(base string, i int) string {
		for n := i; ; n++ {
			id := fmt.Sprintf("%s-%d", base, n)
			if !used[id] && !IsReservedUnitID(id) {
				used[id] = true
				return id
			}
		}
	}
	renamed := map[string]string{} // ref block id → new id (for the block refs resolve to)
	out := make([]Block, len(blocks))
	copy(out, blocks)
	for i := range out {
		id := strings.TrimSpace(out[i].ID)
		switch {
		case id == "" || IsReservedUnitID(id):
			nid := fresh("block", i+1)
			if lastOf[id] == i && id == "" {
				renamed[out[i].ID] = nid
			}
			notes = append(notes, fmt.Sprintf("block[%d]: id %q renamed %s", i, out[i].ID, nid))
			out[i].ID = nid
		case lastOf[id] != i:
			nid := fresh(id, i+1)
			notes = append(notes, fmt.Sprintf("block[%d]: duplicate id %q renamed %s", i, id, nid))
			out[i].ID = nid
		}
	}
	var nrefs []ClaimRef
	for _, r := range refs {
		if nid, ok := renamed[r.BlockID]; ok {
			r.BlockID = nid
		}
		nrefs = append(nrefs, r)
	}
	refs = nrefs

	remapRefs := func(id string, remap map[int]int) {
		var keep []ClaimRef
		for _, r := range refs {
			if r.BlockID == id {
				ni, ok := remap[r.SentenceIdx]
				if !ok {
					continue
				}
				r.SentenceIdx = ni
			}
			keep = append(keep, r)
		}
		refs = keep
	}
	var final []Block
	for _, b := range out {
		// An FAQ is question/answer pairs: keep an item ending in "?" only
		// when an answer follows it; every orphan goes.
		if b.Type == "faq" && len(b.Items)%2 == 1 {
			layout := blockUnitLayout(b)
			orphan := map[int]bool{}
			for k := 0; k < len(b.Items); {
				q := strings.HasSuffix(strings.TrimSpace(b.Items[k]), "?")
				if q && k+1 < len(b.Items) && !strings.HasSuffix(strings.TrimSpace(b.Items[k+1]), "?") {
					k += 2
					continue
				}
				orphan[k] = true
				k++
			}
			// cutBlockUnits drops FAQ items in pairs, so drop orphans by
			// rebuilding the items directly, then remap.
			drop := map[int]bool{}
			for i, u := range layout {
				if u.kind == "item" && orphan[u.n] {
					drop[i] = true
				}
			}
			nb := b
			nb.Type = "section" // cut as a plain list so a pair partner is not taken with it
			if cb, remap, n, ok := cutBlockUnits(nb, drop); ok && n > 0 {
				cb.Type = "faq"
				b = cb
				remapRefs(b.ID, remap)
				notes = append(notes, fmt.Sprintf("block %s: faq kept %d question/answer item(s), dropped %d orphan(s)", b.ID, len(b.Items), len(orphan)))
			}
			if len(b.Items)%2 == 1 || len(b.Items) == 0 {
				b.Type = "section"
				notes = append(notes, fmt.Sprintf("block %s: faq without complete pairs kept as a section", b.ID))
			}
		}
		if (b.Type == "steps" || b.Type == "key_takeaways" || b.Type == "faq") && len(b.Items) == 0 {
			b.Type = "section"
			notes = append(notes, fmt.Sprintf("block %s: list without items kept as a section", b.ID))
		}
		if b.Type == "worked_example" && b.Calc == nil {
			b.Type = "section"
			notes = append(notes, fmt.Sprintf("block %s: worked_example without calc kept as a section", b.ID))
		}
		if len(b.Rows) == 1 { // a header with no data row says nothing
			layout := blockUnitLayout(b)
			drop := map[int]bool{}
			for i, u := range layout {
				if u.kind == "row" {
					drop[i] = true
				}
			}
			if cb, remap, _, ok := cutBlockUnits(b, drop); ok {
				b = cb
				remapRefs(b.ID, remap)
				notes = append(notes, fmt.Sprintf("block %s: header-only table row dropped", b.ID))
			}
		}
		if len(b.Rows) >= 2 { // ragged rows: pad to the widest (≥2) with empty cells
			w := 2
			for _, r := range b.Rows {
				if len(r) > w {
					w = len(r)
				}
			}
			padded := false
			rows := make([][]string, len(b.Rows))
			for i, r := range b.Rows {
				rows[i] = append([]string(nil), r...)
				for len(rows[i]) < w {
					rows[i] = append(rows[i], "")
					padded = true
				}
			}
			if padded {
				b.Rows = rows
				notes = append(notes, fmt.Sprintf("block %s: table rows padded to %d cells", b.ID, w))
			}
		}
		if b.Type == "comparison_table" && len(b.Rows) < 2 {
			b.Type = "section"
			notes = append(notes, fmt.Sprintf("block %s: table without data rows kept as a section", b.ID))
		}
		switch b.Type {
		case "comparison_table", "steps", "key_takeaways", "faq", "worked_example":
		default:
			if strings.TrimSpace(b.Text) == "" && len(b.Items) == 0 {
				switch {
				case strings.TrimSpace(b.Caption) != "" && len(b.Rows) == 0:
					// heading?, caption sentences → heading?, text sentences:
					// same unit indices (no items, no rows between them).
					b.Text, b.Caption = b.Caption, ""
					notes = append(notes, fmt.Sprintf("block %s: caption-only block carries its caption as text", b.ID))
				case len(b.Rows) >= 2:
					b.Type = "comparison_table"
					notes = append(notes, fmt.Sprintf("block %s: table block typed comparison_table", b.ID))
				case b.Calc != nil:
					b.Type = "worked_example"
					notes = append(notes, fmt.Sprintf("block %s: calc-only block typed worked_example", b.ID))
				}
			}
		}
		if !blockHasContent(b) {
			remapRefs(b.ID, map[int]int{})
			notes = append(notes, fmt.Sprintf("block %s: empty block dropped", b.ID))
			continue
		}
		final = append(final, b)
	}
	return final, refs, notes
}

// numberQuoted reports whether v appears as a number in the block's text.
func numberQuoted(b Block, v float64) bool {
	want := map[string]bool{strconv.FormatFloat(v, 'f', -1, 64): true, strconv.FormatFloat(v, 'f', 2, 64): true, strconv.FormatFloat(v, 'f', 0, 64): true}
	for _, s := range BlockSentences(b) {
		for _, t := range numTokenRE.FindAllString(s, -1) {
			t = strings.TrimRight(strings.ReplaceAll(t, ",", ""), ".")
			if want[t] {
				return true
			}
		}
	}
	return false
}

// repairCalcs recomputes a block calculation whose stated result is quoted
// nowhere in the block, and drops one that cannot be evaluated or whose
// wrong result the prose repeats. A worked_example that loses its calc is
// kept as a section; a block left with nothing is dropped.
func repairCalcs(blocks []Block, refs []ClaimRef) ([]Block, []ClaimRef, []string) {
	var notes []string
	var out []Block
	for _, b := range blocks {
		if b.Calc != nil {
			got, ok, err := CalcMatches(*b.Calc)
			switch {
			case err == nil && ok:
			case err == nil && !numberQuoted(b, b.Calc.Result):
				c := *b.Calc
				notes = append(notes, fmt.Sprintf("block %s: calc result recomputed %v → %v", b.ID, c.Result, got))
				c.Result = got
				b.Calc = &c
			default:
				notes = append(notes, fmt.Sprintf("block %s: calc %q dropped (does not recompute)", b.ID, b.Calc.Formula))
				b.Calc = nil
				if b.Type == "worked_example" {
					b.Type = "section"
				}
			}
		}
		if !blockHasContent(b) {
			var keep []ClaimRef
			for _, r := range refs {
				if r.BlockID != b.ID {
					keep = append(keep, r)
				}
			}
			refs = keep
			notes = append(notes, fmt.Sprintf("block %s: dropped (nothing left)", b.ID))
			continue
		}
		out = append(out, b)
	}
	return out, refs, notes
}

// editorFinalizePlan is the deterministic editor pass: cut, then repair.
// Returns the body, the package lines and refs, how many changes it made,
// and a note per change.
func editorFinalizePlan(a assessment, claims map[string]Claim, latest map[string]int) (draftResult, packageResult, int, []string) {
	cut, dropRef := editorCutUnits(a, claims, latest)
	var refs []ClaimRef
	for i, r := range a.refs {
		if !dropRef[i] {
			refs = append(refs, r)
		}
	}
	n := len(dropRef)
	var notes []string
	if len(dropRef) > 0 {
		notes = append(notes, fmt.Sprintf("%d reference(s) that do not resolve to a supported, current claim removed", len(dropRef)))
	}
	// Body cuts.
	var blocks []Block
	var bodyRefs []ClaimRef
	inBody := map[string]bool{}
	for _, b := range a.pkg.Blocks {
		inBody[b.ID] = true
	}
	for _, b := range a.pkg.Blocks {
		nb, remap, removed, ok := cutBlockUnits(b, cut[b.ID])
		if !ok {
			notes = append(notes, fmt.Sprintf("block %s: cut skipped (units did not re-split cleanly)", b.ID))
		}
		n += removed
		if removed > 0 {
			notes = append(notes, fmt.Sprintf("block %s: cut %d unit(s) carrying a hard finding", b.ID, removed))
		}
		if !blockHasContent(nb) {
			if removed > 0 {
				notes = append(notes, fmt.Sprintf("block %s: dropped (nothing left after the cut)", b.ID))
			}
			continue
		}
		blocks = append(blocks, nb)
		for _, r := range refs {
			if r.BlockID != b.ID {
				continue
			}
			if ni, ok := remap[r.SentenceIdx]; ok {
				r.SentenceIdx = ni
				bodyRefs = append(bodyRefs, r)
			}
		}
	}
	// Package lines: trimWhere's rules (excerpt/meta description by sentence,
	// alternates dropped, title and meta title never). Its body is discarded.
	var items []JudgmentItem
	for id, idx := range cut {
		if inBody[id] {
			continue
		}
		for i := range idx {
			items = append(items, JudgmentItem{ID: "edit", Kind: "editor_cut", BlockID: id, SentenceIdx: i})
		}
	}
	var pkgRefs []ClaimRef
	for _, r := range refs {
		if !inBody[r.BlockID] {
			pkgRefs = append(pkgRefs, r)
		}
	}
	_, pk, pn := trimWhere(assessment{pkg: a.pkg, refs: pkgRefs, judgment: items}, func(JudgmentItem) bool { return true })
	// trimWhere's own body changes (a worked_example retype) count in pn but
	// were discarded; count only the package lines it removed.
	_, _, bodyOnly := trimWhere(assessment{pkg: a.pkg}, func(JudgmentItem) bool { return false })
	if pn-bodyOnly > 0 {
		n += pn - bodyOnly
		notes = append(notes, fmt.Sprintf("%d package line(s) carrying a hard finding cut", pn-bodyOnly))
	}
	// Schema and calculation repairs.
	blocks, bodyRefs, sn := repairSchema(blocks, bodyRefs)
	blocks, bodyRefs, cn := repairCalcs(blocks, bodyRefs)
	n += len(sn) + len(cn)
	notes = append(append(notes, sn...), cn...)
	return draftResult{Blocks: blocks, ClaimRefs: bodyRefs}, pk, n, notes
}

// finalizeAcceptable keeps a finalize pass unless it makes things worse: no
// S1 or non-heuristic check newly fails and there are no more hard blockers.
// Unlike trimAcceptable a newly failing HEURISTIC check is allowed — it is
// adjudicable (the managing editor rules on it with a written reason).
func finalizeAcceptable(prev, cand assessment) bool {
	failedBefore := map[string]bool{}
	for _, c := range prev.code {
		if !c.Passed {
			failedBefore[c.Name] = true
		}
	}
	for _, c := range cand.code {
		if !c.Passed && !failedBefore[c.Name] && !(c.Severity == "S2" && c.Heuristic) {
			return false
		}
	}
	return cand.hardBlockers() <= prev.hardBlockers()
}

// finalizeOutcome is what the editor's final pass concluded.
type finalizeOutcome struct {
	// redraft names why the article goes back to the desk ("" = it does not).
	redraft string
	notes   []string
}

// editorFinalize runs the deterministic editor pass until no hard blocker
// remains, the pass changes nothing, or a pass makes things worse; at most
// maxTrimPasses. It updates *a in place with each kept pass.
func (p *Pipeline) editorFinalize(ctx context.Context, articleID string, a *assessment, claims map[string]Claim, latest map[string]int,
	assess func(json.RawMessage, draftResult, *assessment, *packageResult) (assessment, error)) (finalizeOutcome, error) {
	var out finalizeOutcome
	start := *a
	for pass := 1; pass <= maxTrimPasses && a.hardBlockers() > 0; pass++ {
		next, pk, n, notes := editorFinalizePlan(*a, claims, latest)
		if n == 0 {
			break
		}
		if why := degenerateRevision(start, next); why != "" || len(next.Blocks) == 0 {
			if why == "" {
				why = "no blocks left"
			}
			out.redraft = "too thin after the editor's cuts: " + why
			log.Printf("[ContentDesk] editor-finalize article=%s pass=%d: %s — back to the desk", articleID, pass, out.redraft)
			return out, nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return out, err
		}
		prev := *a
		cand, err := assess(raw, next, &prev, &pk)
		if err != nil {
			return out, err
		}
		if !finalizeAcceptable(prev, cand) {
			log.Printf("[ContentDesk] editor-finalize article=%s pass=%d: %d change(s) made it worse (%d hard vs %d) — keeping the revision: %s",
				articleID, pass, n, cand.hardBlockers(), prev.hardBlockers(), clip(strings.Join(cand.hardBlockerList(), "; "), 400))
			break
		}
		log.Printf("[ContentDesk] editor-finalize article=%s pass=%d: %d change(s) — %d hard blocker(s), was %d: %s",
			articleID, pass, n, cand.hardBlockers(), prev.hardBlockers(), clip(strings.Join(notes, "; "), 600))
		out.notes = append(out.notes, notes...)
		*a = cand
	}
	if hard := a.hardBlockerList(); len(hard) > 0 {
		out.redraft = fmt.Sprintf("%d blocker(s) the editor could not clear: %s", len(hard), clip(strings.Join(hard, "; "), 300))
	}
	return out, nil
}

// returnToDesk files the editor's "changes" review on the saved revision and
// re-queues the article; the next run drafts fresh (the redraft count is in
// the draft stage hash). After maxEditorRedrafts the article stays in review.
func (p *Pipeline) returnToDesk(ctx context.Context, org, articleID, revHash, why string, redrafts int) error {
	if redrafts >= maxEditorRedrafts {
		log.Printf("[ContentDesk] editor-finalize article=%s: %s — %d fresh draft(s) already tried, held in review", articleID, why, redrafts)
		return nil
	}
	if _, _, err := p.Store.SubmitReview(ctx, org, articleID, ReviewInput{RevisionHash: revHash, Reviewer: AgentEditor, Role: "primary",
		Decision: "changes", Findings: []Finding{{Severity: "S2", CaughtBy: "judgment", Text: clip("editor: back to the desk for a fresh draft — "+why, 500)}}}); err != nil {
		return fmt.Errorf("editor return to desk: %w", err)
	}
	if err := p.Store.EnqueueRun(ctx, org, articleID); err != nil {
		return fmt.Errorf("editor re-queue: %w", err)
	}
	log.Printf("[ContentDesk] editor-finalize article=%s: back to the desk for fresh draft %d — %s", articleID, redrafts+1, why)
	return nil
}
