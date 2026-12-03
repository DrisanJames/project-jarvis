package worker

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
)

// campaign_gate_read.go — B2 step 1 (DB optimisation programme 2026-12-02).
//
// processItem read the campaign row twice per message:
//
//	SELECT status FROM mailing_campaigns WHERE id=$1                        (391.8M calls, 4.80 ms)
//	SELECT suppression_list_ids::text FROM mailing_campaigns WHERE id = $1  (391.8M calls, 4.41 ms)
//
// Both are primary-key reads of the same row; the cost is the campaign row's
// version churn (hundreds of blocks per call), paid twice. This folds them
// into one statement. No caching: every message still reads the row, so the
// cancel/pause bound is unchanged (per message).
//
// Semantics preserved exactly:
//   - status is scanned as NullString: a NULL status never skips (the old
//     Scan into string failed and the gate was ignored) and, unlike a failed
//     string Scan, does not lose the suppression list read in the same row.
//   - a query error (incl. no row) never skips, and is logged with the same
//     "load campaign suppression lists: ..." error the old second read returned.
//   - the suppression list parse is parseSuppressionListIDs, shared with
//     getCampaignSuppressionListIDs.
//   - order: the cancelled/paused skip is decided before the parse error is
//     logged, as before (the old path returned before the second read).
//
// Kill switch / enable: SEND_CAMPAIGN_GATE_COMBINED=1 turns the combined read
// on. Default OFF — unset keeps the two original statements byte-for-byte.

const campaignGateCombinedSQL = `SELECT status, suppression_list_ids::text FROM mailing_campaigns WHERE id = $1`

func campaignGateCombinedEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SEND_CAMPAIGN_GATE_COMBINED"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// loadCampaignGate returns the campaign status ("" when unreadable or NULL)
// and its suppression list ids in one primary-key read.
func (p *SendWorkerPool) loadCampaignGate(ctx context.Context, campaignID uuid.UUID) (string, []string, error) {
	var status, raw sql.NullString
	if err := p.db.QueryRowContext(ctx, campaignGateCombinedSQL, campaignID).Scan(&status, &raw); err != nil {
		return "", nil, fmt.Errorf("load campaign suppression lists: %w", err)
	}
	ids, err := parseSuppressionListIDs(raw)
	return status.String, ids, err
}
