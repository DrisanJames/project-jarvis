package worker

import (
	"os"
	"strings"
)

// compose_dead_lookups.go — DB optimisation programme 2026-12-02, item 4.
//
// composeMessage looks up, per message,
//
//	SELECT html_content FROM mailing_offer_creatives WHERE id=$1     (item.CreativeID)
//	SELECT subject_line FROM mailing_offer_subject_lines WHERE id=$1 (item.SubjectLineID)
//
// and overrides the body / subject on a hit. Neither has ever hit:
//
//   - pg_stat_statements since 2026-05-29: 371.8M calls / 0 rows and
//     369.3M calls / 0 rows.
//   - Source: queue.creative_id / subject_line_id are written only by the
//     set-based enqueue (pmta_wave_dispatcher.go, eventbus/sendqueue/queuewrite.go)
//     from mailing_campaigns.creative_id / subject_line_id, or the A/B
//     variant id. The campaign columns are written only by the attribution
//     stamp (api/campaign_attribution.go stampAttributionUpdate) with ids
//     from mailing_creative_identities / mailing_subject_identities — a
//     different id space from mailing_offer_creatives / _subject_lines.
//   - Prod join 2026-12-02: 0 of 346,025 stamped campaigns' creative_id is a
//     mailing_offer_creatives id, 0 subject_line_id is a
//     mailing_offer_subject_lines id, 0 mailing_ab_variants ids are offer
//     creative ids.
//
// SEND_SKIP_DEAD_OFFER_LOOKUPS=1 skips both lookups. Default OFF (unset keeps
// both statements). The from-name lookup is untouched (from_name_id is never
// set, so it already issues no query). If a future enqueue path stamps real
// offer-creative ids into the queue, this flag must be turned off.

func deadOfferOverrideLookupsSkipped() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SEND_SKIP_DEAD_OFFER_LOOKUPS"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}
