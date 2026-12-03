package worker

import (
	"os"
	"strings"
)

// send_mark_guard.go — B1 (DB optimisation programme 2026-12-02): the access
// path of markSent's state-guarded UPDATE.
//
// THE DEFECT (plain EXPLAIN on prod, generic AND custom plans, 2026-12-02):
//
//	UPDATE mailing_campaign_queue ... WHERE id = $1 AND status = 'submitting'
//	  -> Index Scan using idx_queue_status   Index Cond: status = 'submitting'
//	                                         Filter: id = $1
//
// pg_stats' status MCV has no 'submitting' entry (it is transient), so the
// planner estimates ~1 row for status='submitting' and prefers that index over
// the primary key. During a send there are thousands of in-flight rows in
// 'submitting', and every markSent walks all of them to find its one id
// (pg_stat_statements: 368M calls, 15.27 ms / 6,977 blocks per call).
//
// THE FIX: wrap the guard in a CASE so it is no longer an indexable qual. The
// same rows qualify — CASE WHEN status = 'submitting' THEN 1 ELSE 0 END = 1 is
// true exactly when status = 'submitting' is true (NULL status -> ELSE 0 -> no
// match, same as before) — but the only indexable predicate left is id = $1,
// so the plan becomes a primary-key Index Scan with the guard as a Filter.
//
// The status IN (...) guards on markFailed / quarantineUnrenderable already
// plan on mailing_campaign_queue_pkey (verified by the same EXPLAIN), so they
// are left untouched.
//
// Kill switch: SEND_MARK_PK_GUARD=0 (or false/off) restores the original
// statement byte-for-byte. Default ON.

// markSentDurableSQL is the original durable-mode markSent statement,
// byte-for-byte as it shipped in bce1679 (send_worker.go:2446).
const markSentDurableSQL = `
			UPDATE mailing_campaign_queue
			SET status = 'accepted',
			    message_id = $2,
			    sent_at = NOW(),
			    submitted_at = NOW(),
			    pmta_response = $3,
			    html_content = NULL,
			    plain_content = NULL
			WHERE id = $1
			  AND status = 'submitting'
		`

// markSentDurablePKGuardSQL differs from markSentDurableSQL ONLY in the guard
// line, so the planner is left with id = $1 as the sole index condition.
var markSentDurablePKGuardSQL = strings.Replace(markSentDurableSQL,
	"AND status = 'submitting'",
	"AND CASE WHEN status = 'submitting' THEN 1 ELSE 0 END = 1", 1)

// markPKGuardEnabled reports whether the PK-forcing guard is on (default ON).
func markPKGuardEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SEND_MARK_PK_GUARD"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// markSentDurableQuery returns the durable-mode markSent statement for the
// current kill-switch state.
func markSentDurableQuery() string {
	if markPKGuardEnabled() {
		return markSentDurablePKGuardSQL
	}
	return markSentDurableSQL
}
