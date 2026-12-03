package worker

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	gateCombinedRe  = "^" + regexp.QuoteMeta(campaignGateCombinedSQL) + "$"
	gateStatusRe    = "^" + regexp.QuoteMeta("SELECT status FROM mailing_campaigns WHERE id=$1") + "$"
	gateSuppListRe  = `^SELECT suppression_list_ids::text FROM mailing_campaigns WHERE id = \$1$`
	suppExistsRe    = `SELECT EXISTS\( SELECT 1 FROM mailing_suppression_entries`
	markSkippedRe   = `UPDATE mailing_campaign_queue SET status = 'skipped', error_message = \$2 WHERE id = \$1`
	gateTestItemCID = uuid.MustParse("aaaaaaaa-0000-0000-0000-000000000001")
)

func newGateTestPool(t *testing.T) (*SendWorkerPool, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	pool := NewSendWorkerPool(db, 1)
	pool.ctx = context.Background()
	return pool, mock
}

func gateItem() QueueItem {
	return QueueItem{ID: uuid.New(), CampaignID: gateTestItemCID, SubscriberID: uuid.New(), Email: "a@example.com"}
}

func TestCampaignGateCombined_DefaultOff(t *testing.T) {
	t.Setenv("SEND_CAMPAIGN_GATE_COMBINED", "")
	assert.False(t, campaignGateCombinedEnabled())
	t.Setenv("SEND_CAMPAIGN_GATE_COMBINED", "1")
	assert.True(t, campaignGateCombinedEnabled())
}

// ON: a cancelled campaign is skipped after ONE campaign read.
func TestProcessItem_CombinedGate_CancelledSkipsAfterOneRead(t *testing.T) {
	t.Setenv("SEND_CAMPAIGN_GATE_COMBINED", "1")
	pool, mock := newGateTestPool(t)
	it := gateItem()
	mock.ExpectQuery(gateCombinedRe).WithArgs(it.CampaignID).
		WillReturnRows(sqlmock.NewRows([]string{"status", "suppression_list_ids"}).AddRow("cancelled", `["L1"]`))
	mock.ExpectExec(markSkippedRe).WithArgs(it.ID, "campaign_cancelled").WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, pool.processItem(it))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// ON: a sending campaign's suppression list comes from the same read; a hit skips.
func TestProcessItem_CombinedGate_SuppressionFromSameRead(t *testing.T) {
	t.Setenv("SEND_CAMPAIGN_GATE_COMBINED", "1")
	pool, mock := newGateTestPool(t)
	it := gateItem()
	mock.ExpectQuery(gateCombinedRe).WithArgs(it.CampaignID).
		WillReturnRows(sqlmock.NewRows([]string{"status", "suppression_list_ids"}).AddRow("sending", `["L1","L2"]`))
	mock.ExpectQuery(suppExistsRe).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec(markSkippedRe).WithArgs(it.ID, "suppressed").WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, pool.processItem(it))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Negative control, OFF: the two original statements run, byte-for-byte.
func TestProcessItem_LegacyGate_TwoReads(t *testing.T) {
	t.Setenv("SEND_CAMPAIGN_GATE_COMBINED", "")
	pool, mock := newGateTestPool(t)
	it := gateItem()
	mock.ExpectQuery(gateStatusRe).WithArgs(it.CampaignID).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("sending"))
	mock.ExpectQuery(gateSuppListRe).WithArgs(it.CampaignID).
		WillReturnRows(sqlmock.NewRows([]string{"suppression_list_ids"}).AddRow(`["L1"]`))
	mock.ExpectQuery(suppExistsRe).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec(markSkippedRe).WithArgs(it.ID, "suppressed").WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, pool.processItem(it))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Negative control, OFF: paused skips after the status read only (as before).
func TestProcessItem_LegacyGate_PausedSkips(t *testing.T) {
	t.Setenv("SEND_CAMPAIGN_GATE_COMBINED", "0")
	pool, mock := newGateTestPool(t)
	it := gateItem()
	mock.ExpectQuery(gateStatusRe).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("paused"))
	mock.ExpectExec(markSkippedRe).WithArgs(it.ID, "campaign_paused").WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, pool.processItem(it))
	assert.NoError(t, mock.ExpectationsWereMet())
}

// loadCampaignGate edge semantics, matched against the legacy pair.
func TestLoadCampaignGate_Semantics(t *testing.T) {
	cid := uuid.New()
	cases := []struct {
		name       string
		row        []driver.Value // nil = query error
		qerr       error
		wantStatus string
		wantIDs    []string
		wantErr    bool
	}{
		{"paused + list", []driver.Value{"paused", `["a"]`}, nil, "paused", []string{"a"}, false},
		{"NULL status never skips, list still read", []driver.Value{nil, `["a","b"]`}, nil, "", []string{"a", "b"}, false},
		{"NULL list", []driver.Value{"sending", nil}, nil, "sending", nil, false},
		{"empty array", []driver.Value{"sending", "[]"}, nil, "sending", nil, false},
		{"json null", []driver.Value{"sending", "null"}, nil, "sending", nil, false},
		{"bad json: status kept, parse error surfaced", []driver.Value{"cancelled", "{oops"}, nil, "cancelled", nil, true},
		{"no row: no skip, error", nil, sql.ErrNoRows, "", nil, true},
		{"db error: no skip, error", nil, errors.New("boom"), "", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, mock := newGateTestPool(t)
			e := mock.ExpectQuery(gateCombinedRe).WithArgs(cid)
			if tc.row == nil {
				e.WillReturnError(tc.qerr)
			} else {
				e.WillReturnRows(sqlmock.NewRows([]string{"status", "suppression_list_ids"}).AddRow(tc.row...))
			}
			st, ids, err := pool.loadCampaignGate(context.Background(), cid)
			assert.Equal(t, tc.wantStatus, st)
			assert.Equal(t, tc.wantIDs, ids)
			if tc.wantErr {
				assert.Error(t, err)
				if tc.row == nil {
					assert.Contains(t, err.Error(), "load campaign suppression lists:")
				}
			} else {
				assert.NoError(t, err)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
