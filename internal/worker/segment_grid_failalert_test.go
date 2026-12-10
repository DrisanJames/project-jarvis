package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/ignite/sparkpost-monitor/internal/analytics"
)

// 2026-12-09: 16 '<CODE> 60D Openers' failed every grid pass for 3-9 days
// while the heartbeat read "ok". A pass with ANY failed build (below the
// circuit limit) must degrade the heartbeat, mark the run failed, and page
// once with the failing segment names.
func TestRunDailyPass_FailedBuildsDegradeHeartbeatAndPage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failSwap bool
	}{{"failures page", true}, {"clean pass stays ok", false}} {
		t.Run(tc.name, func(t *testing.T) {
			resetGridState()
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()
			const n = segmentGridCircuitLimit - 1 // below the circuit: the pass completes
			segRows := sqlmock.NewRows([]string{"id", "name", "conditions", "organization_id"})
			for i := 0; i < n; i++ {
				conds := fmt.Sprintf(`[{"field":"email_opened","operator":"in_last_days","value":"60"},{"field":"sending_domain","operator":"equals","value":"em.brand%d.com"}]`, i)
				segRows.AddRow(uuid.New().String(), fmt.Sprintf("B%c 60D Openers", 'A'+i), conds, uuid.New().String())
			}
			mock.ExpectQuery(`FROM mailing_segments`).WillReturnRows(segRows)
			mock.ExpectQuery(`FROM mailing_segment_build_ledger`).
				WillReturnRows(sqlmock.NewRows([]string{"segment_id", "count", "built", "status", "updated"}))
			status, run := "ok", "ok"
			if tc.failSwap {
				status, run = "degraded", "failed"
				for i := 0; i < n; i++ {
					mock.ExpectExec(`VALUES \(\$1::uuid, \$2, 'running'`).WillReturnResult(sqlmock.NewResult(0, 1))
					mock.ExpectExec(`CASE WHEN \$4::text = 'ok'`).
						WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), segmentGridLedgerSourceFull, "error",
							sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
						WillReturnResult(sqlmock.NewResult(0, 1))
				}
			} else {
				mock.MatchExpectationsInOrder(false)
				for i := 0; i < n; i++ {
					mock.ExpectExec(`VALUES \(\$1::uuid, \$2, 'running'`).WillReturnResult(sqlmock.NewResult(0, 1))
					mock.ExpectExec(`CASE WHEN \$4::text = 'ok'`).
						WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), segmentGridLedgerSourceFull, "ok",
							sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
						WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			mock.ExpectExec(`INSERT INTO mailing_worker_heartbeats`).
				WithArgs("segment_grid", status, sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(`INSERT INTO mailing_worker_runs`).
				WithArgs("segment_grid", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
					run, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec(`DELETE FROM mailing_worker_runs`).WillReturnResult(sqlmock.NewResult(0, 0))

			w := NewSegmentGridWorker(db, nil)
			cap := &captureNotifier{}
			w.SetNotifier(cap)
			w.readerEnabledFn = func() bool { return true }
			w.bucketFn = func(ctx context.Context, event string, windowDays int, apexes []string) ([]analytics.GridPair, error) {
				var pairs []analytics.GridPair
				for i := 0; i < n; i++ {
					pairs = append(pairs, analytics.GridPair{SubscriberID: uuid.New().String(), BrandApex: fmt.Sprintf("brand%d.com", i)})
				}
				return pairs, nil
			}
			w.resolveFn = func(ctx context.Context, ids []string, seed []string) (map[string]gridSubscriber, error) {
				out := map[string]gridSubscriber{}
				for _, id := range ids {
					out[id] = gridSubscriber{Email: id + "@example.com"}
				}
				return out, nil
			}
			w.swapFn = func(ctx context.Context, segmentID string, members []gridMember) error {
				if tc.failSwap {
					return errors.New("[lake-grid-full] exceeds 2000000 pairs")
				}
				return nil
			}

			w.runDailyPass(context.Background())

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unexpected DB flow: %v", err)
			}
			if !tc.failSwap {
				if len(cap.titles) != 0 {
					t.Fatalf("a clean pass must not page: %v", cap.titles)
				}
				return
			}
			if len(cap.titles) != 1 {
				t.Fatalf("want exactly one page for the pass, got %d", len(cap.titles))
			}
			all := cap.titles[0] + "\n" + cap.bodies[0]
			for _, want := range []string{"BA 60D Openers", "BB 60D Openers", "lake-grid-full", fmt.Sprintf("%d segment(s)", n)} {
				if !strings.Contains(all, want) {
					t.Fatalf("page missing %q:\n%s", want, all)
				}
			}
		})
	}
}
