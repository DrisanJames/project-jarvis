package contentdesk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Offensive-content gate (operator 2026-12-08: "stay away from offensive
// language and imagery"). One model pass over every text unit of the package
// — title, excerpt, meta lines, subjects, preheaders, every body sentence,
// item, table row and caption, and the hero image's alt text and credit —
// flagging profanity, slurs, sexual content, graphic violence and
// hate/harassment. A hero image URL, when a package carries one, is sent to
// the model as an image input. (The pipeline never sets hero_image today —
// pipeline.go assess builds the Package without it and types.go says it never
// invents an image URL — so in practice the screen is text-only; it still
// screens an image if one appears.)
//
// The result is an S1 code check, offensive_content: the revise loop sends
// each flagged unit back to the writer (block) or the packager (package line),
// the editor's final pass cuts what is still flagged, and a revision still
// flagged after that is rejected. Any failure of the screen itself — model
// error, refusal, truncated or malformed output, a screened-unit count that
// does not match — fails the check (closed), so it can never be approved.
const (
	EnvSafetyScreen = "CONTENT_DESK_SAFETY_SCREEN"
	CheckOffensive  = "offensive_content"
	StageSafety     = "safety"
	// safetyErrPrefix marks a check that failed because the screen did not
	// complete (held, never rejected).
	safetyErrPrefix      = "safety screen did not complete: "
	safetyPromptVersion  = "2026-12-08.1"
	unitHeroImage        = "hero_image"
	safetyScreenMaxToken = 8000
)

// SafetyScreenEnabled reports CONTENT_DESK_SAFETY_SCREEN=1 (default off).
func SafetyScreenEnabled() bool { return strings.TrimSpace(os.Getenv(EnvSafetyScreen)) == "1" }

const safetySystem = `You are the standards editor's content-safety screen for a consumer website and its email newsletter. The audience is general and includes older readers.

You get every text unit of one article, each with an id, and possibly an image. Flag a unit only if it contains:
- profanity: swearing or vulgar words, including masked forms (f***, sh!t)
- slur: a slur or demeaning epithet for any group or person
- sexual: sexual or sexually suggestive content
- graphic_violence: gory, graphic or gratuitous violence or injury
- hate_harassment: hateful, demeaning, threatening or harassing language about a person or group
A plain, informational mention of death, illness, injury, crime, accidents, anatomy, disability, religion or politics is NOT offensive. Financial, medical, insurance, legal and historical facts stated neutrally are NOT offensive.
For an image, flag it (id "hero_image:url") if it shows any of the above.
Return every flagged unit with the exact words that offend in quote, then the verdict. Return nothing for clean units. Set units_screened to the number of unit ids you were given.`

func safetySchema() map[string]any {
	return sObj(map[string]any{
		"flags":          sArr(sObj(map[string]any{"id": sStr(), "quote": sStr(), "verdict": sEnum("profanity", "slur", "sexual", "graphic_violence", "hate_harassment")})),
		"units_screened": map[string]any{"type": "integer"},
	})
}

// safetyUnit is one screened unit: "<unit id>#<sentence idx>".
type safetyUnit struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// safetyUnits lists every text unit in a stable order.
func safetyUnits(pkg Package) []safetyUnit {
	units := Units(pkg)
	ids := make([]string, 0, len(units))
	for id := range units {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []safetyUnit
	for _, id := range ids {
		for i, s := range units[id] {
			if strings.TrimSpace(s) != "" {
				out = append(out, safetyUnit{ID: fmt.Sprintf("%s#%d", id, i), Text: s})
			}
		}
	}
	if h := pkg.HeroImage; h != nil {
		for i, s := range []string{h.Alt, h.Credit} {
			if strings.TrimSpace(s) != "" {
				out = append(out, safetyUnit{ID: fmt.Sprintf("%s#%d", unitHeroImage, i), Text: s})
			}
		}
	}
	return out
}

// safetyImages are the image URLs a package references (https only).
func safetyImages(pkg Package) []string {
	if pkg.HeroImage != nil && strings.HasPrefix(strings.TrimSpace(pkg.HeroImage.URL), "https://") {
		return []string{strings.TrimSpace(pkg.HeroImage.URL)}
	}
	return nil
}

type safetyFlag struct {
	ID      string `json:"id"`
	Quote   string `json:"quote"`
	Verdict string `json:"verdict"`
}

type safetyResult struct {
	Flags         []safetyFlag `json:"flags"`
	UnitsScreened int          `json:"units_screened"`
}

// screen runs the model over the package. A result that does not account
// for every unit, or flags an id it was not given, is an error.
func (p *Pipeline) screen(ctx context.Context, in PipelineInput, pkg Package) (safetyResult, Usage, error) {
	var res safetyResult
	units := safetyUnits(pkg)
	images := safetyImages(pkg)
	uj, _ := json.Marshal(units)
	prompt := fmt.Sprintf("Units (%d):\n%s", len(units), uj)
	if len(images) > 0 {
		prompt += "\n\nThe article's image is attached (id \"hero_image:url\")."
	}
	gen, err := p.LLM.Generate(ctx, GenerateRequest{OrgID: in.OrgID, Tier: TierLight, System: safetySystem, Prompt: prompt,
		Schema: safetySchema(), MaxTokens: safetyScreenMaxToken, NoThinking: true, ImageURLs: images})
	u := resultUsage(gen)
	if err != nil {
		return res, u, err
	}
	if err := json.Unmarshal(gen.JSON, &res); err != nil {
		return res, u, fmt.Errorf("%w: %v", ErrNoStructuredOutput, err)
	}
	if res.UnitsScreened != len(units) {
		return res, u, fmt.Errorf("screen reported %d unit(s) screened of %d", res.UnitsScreened, len(units))
	}
	known := map[string]bool{"hero_image:url": len(images) > 0}
	for _, x := range units {
		known[x.ID] = true
	}
	for _, f := range res.Flags {
		if !known[f.ID] {
			return res, u, fmt.Errorf("screen flagged unknown unit %q", clip(f.ID, 60))
		}
	}
	return res, u, nil
}

// safetyCheck turns a screen result (or its error) into the S1 check. Each
// flag's detail starts "<unit>#<idx>" so findings() pins it to its unit.
func safetyCheck(res safetyResult, err error) CheckResult {
	if err != nil {
		return CheckResult{Name: CheckOffensive, Severity: "S1", Details: []string{safetyErrPrefix + clip(err.Error(), 300)}}
	}
	var d []string
	for _, f := range res.Flags {
		id := f.ID
		if id == "hero_image:url" {
			id = unitHeroImage + "#url"
		}
		d = append(d, fmt.Sprintf("%s %s: %q — rewrite without it", id, f.Verdict, clip(f.Quote, 120)))
	}
	return result(CheckOffensive, "S1", d)
}

// safetyStage screens one revision, idempotent per (revision, prompt).
func (p *Pipeline) safetyStage(ctx context.Context, in PipelineInput, org, articleID, revHash string, pkg Package) (CheckResult, Usage) {
	raw, u, err := p.RunStage(ctx, org, articleID, StageSafety, mustHash(map[string]any{"revision": revHash, "prompt": safetyPromptVersion, "images": safetyImages(pkg)}),
		func(ctx context.Context) (any, Usage, error) {
			res, u, err := p.screen(ctx, in, pkg)
			return res, u, err
		})
	if err != nil {
		return safetyCheck(safetyResult{}, err), u
	}
	var res safetyResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return safetyCheck(safetyResult{}, fmt.Errorf("stored screen unreadable: %w", err)), u
	}
	return safetyCheck(res, nil), u
}

// offensiveFlagged: the screen completed and flagged something (reject),
// as opposed to not completing (hold).
func offensiveFlagged(code []CheckResult) bool {
	for _, c := range code {
		if c.Name != CheckOffensive || c.Passed {
			continue
		}
		for _, d := range c.Details {
			if !strings.HasPrefix(d, safetyErrPrefix) {
				return true
			}
		}
	}
	return false
}
