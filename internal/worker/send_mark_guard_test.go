package worker

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The exact guard lines. If either drifts, the plan proof in the B1 report no
// longer describes the statement that ships.
const (
	legacyGuardLine  = "\t\t\t  AND status = 'submitting'\n"
	pkGuardGuardLine = "\t\t\t  AND CASE WHEN status = 'submitting' THEN 1 ELSE 0 END = 1\n"
)

func TestMarkSentDurableQuery_DefaultIsPKGuard(t *testing.T) {
	t.Setenv("SEND_MARK_PK_GUARD", "")
	q := markSentDurableQuery()
	assert.Equal(t, markSentDurablePKGuardSQL, q)
	assert.Contains(t, q, pkGuardGuardLine)
	assert.NotContains(t, q, legacyGuardLine, "the indexable status qual must be gone")
	// Everything except the guard line is the legacy statement verbatim.
	assert.Equal(t, markSentDurableSQL, strings.Replace(q, pkGuardGuardLine, legacyGuardLine, 1))
}

// Negative control: the kill switch restores the original statement
// byte-for-byte.
func TestMarkSentDurableQuery_KillSwitchRestoresLegacy(t *testing.T) {
	for _, v := range []string{"0", "false", "OFF", " no "} {
		t.Setenv("SEND_MARK_PK_GUARD", v)
		q := markSentDurableQuery()
		assert.Equal(t, markSentDurableSQL, q, "value %q", v)
		assert.Contains(t, q, legacyGuardLine)
		assert.NotContains(t, q, "CASE WHEN")
	}
	for _, v := range []string{"1", "true", "on", "garbage"} {
		t.Setenv("SEND_MARK_PK_GUARD", v)
		assert.Equal(t, markSentDurablePKGuardSQL, markSentDurableQuery(), "value %q", v)
	}
}

// The original statement as shipped in bce1679 — pinned so the kill-switch
// path is provably byte-for-byte.
func TestMarkSentDurableSQL_LegacyPinned(t *testing.T) {
	want := "\n\t\t\tUPDATE mailing_campaign_queue\n" +
		"\t\t\tSET status = 'accepted',\n" +
		"\t\t\t    message_id = $2,\n" +
		"\t\t\t    sent_at = NOW(),\n" +
		"\t\t\t    submitted_at = NOW(),\n" +
		"\t\t\t    pmta_response = $3,\n" +
		"\t\t\t    html_content = NULL,\n" +
		"\t\t\t    plain_content = NULL\n" +
		"\t\t\tWHERE id = $1\n" +
		"\t\t\t  AND status = 'submitting'\n" +
		"\t\t"
	assert.Equal(t, want, markSentDurableSQL)
}

func runDurableMarkSent(t *testing.T, wantSQL string) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	pool := NewSendWorkerPool(db, 1)
	pool.ctx = context.Background()
	pool.SetOutboxMode("durable")
	pool.datasetColsReady = true

	item := QueueItem{
		ID: uuid.New(), CampaignID: uuid.New(), SubscriberID: uuid.New(),
		Email: "user@example.com", FromEmail: "news@em.example.com", ESPType: "pmta",
	}
	mock.ExpectExec("^"+regexp.QuoteMeta(strings.TrimSpace(wantSQL))+"$").
		WithArgs(item.ID, "msg-1", "vmta-a").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO mailing_message_log`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO mailing_tracking_events`).WillReturnResult(sqlmock.NewResult(0, 1))
	expectMarkSentTail(mock)

	require.NoError(t, pool.markSent(context.Background(), item, "msg-1", "vmta-a"))
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestMarkSent_DurableIssuesPKGuardStatement(t *testing.T) {
	t.Setenv("SEND_MARK_PK_GUARD", "")
	runDurableMarkSent(t, markSentDurablePKGuardSQL)
}

func TestMarkSent_DurableKillSwitchIssuesLegacyStatement(t *testing.T) {
	t.Setenv("SEND_MARK_PK_GUARD", "0")
	runDurableMarkSent(t, markSentDurableSQL)
}
