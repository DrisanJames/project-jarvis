package api

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ignite/sparkpost-monitor/internal/engine"
	"github.com/ignite/sparkpost-monitor/internal/worker"
)

const gateTestOffer = "33333333-0000-0000-0000-000000000001"

// --- coverage record (planner side; the verdict itself is tested in worker) ---

func TestOfferSuppressionCoverage_Refuses(t *testing.T) {
	for _, v := range []string{offerCoverageNoData, offerCoverageStale, offerCoveragePartial, "unknown"} {
		if (offerSuppressionCoverage{Mode: worker.OfferGateReport, Verdict: v}).refuses() {
			t.Fatalf("report never refuses (%s)", v)
		}
		if !(offerSuppressionCoverage{Mode: worker.OfferGateBlock, Verdict: v}).refuses() {
			t.Fatalf("enforce refuses %s", v)
		}
	}
	if (offerSuppressionCoverage{Mode: worker.OfferGateBlock, Verdict: offerCoverageOK}).refuses() {
		t.Fatal("enforce + ok mails")
	}
}

// --- planner wiring ---

// expectOfferGateReads queues the planner's offer-suppression reads: DB set →
// per-offer policy (policyMode "" = no row, then the lane row laneMode) →
// coverage facts → domain list.
func expectOfferGateReads(mock sqlmock.Sqlmock, policyMode, laneMode string, dbRows *sqlmock.Rows, advertiser bool, domains *sqlmock.Rows) {
	mock.ExpectQuery(`SELECT subscriber_id::text, COALESCE\(reason, ''\) <> 'converted' FROM mailing_offer_suppressions WHERE offer_id = \$1`).
		WithArgs(gateTestOffer).WillReturnRows(dbRows)
	pq := mock.ExpectQuery(`FROM mailing_offer_suppression_policy WHERE org_id`)
	if policyMode == "" {
		pq.WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).
			WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow(laneMode))
	} else {
		pq.WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow(policyMode, nil))
	}
	mock.ExpectQuery(`FROM mailing_offers o WHERE o.id = \$1::uuid`).WithArgs(gateTestOffer).
		WillReturnRows(sqlmock.NewRows([]string{"name", "link", "sync", "err", "last", "failed", "prog", "adv", "dom"}).
			AddRow("West Capital HELOC (iwchelocv2)", "", false, "", nil, nil, false, advertiser, false))
	mock.ExpectQuery(`SELECT domain FROM mailing_offer_suppression_domains WHERE offer_id = \$1`).
		WithArgs(gateTestOffer).WillReturnRows(domains)
}

func offerGateTestInput() engine.PMTACampaignInput {
	return engine.PMTACampaignInput{CampaignID: "cccccccc-1111-0000-0000-000000000001", OfferID: gateTestOffer}
}

// Enforce (per-offer row) + an offer with NO advertiser data (West Capital
// HELOC shape: only our own conversion rows): the plan is refused with a reason
// that names the offer and the way out.
func TestPlanAudience_OfferEnforceRefusesNoData(t *testing.T) {
	for _, tc := range []struct{ policy, lane string }{{"enforce", "shadow"}, {"", "live"}} {
		worker.ResetOfferSuppressionGateModeCache()
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		mock.MatchExpectationsInOrder(false)
		expectOfferGateReads(mock, tc.policy, tc.lane,
			sqlmock.NewRows([]string{"sid", "adv"}).AddRow("aaaaaaaa-0000-0000-0000-000000000001", false), false,
			sqlmock.NewRows([]string{"domain"}))
		_, planErr := planPMTAAudience(context.Background(), db, fcOrgID, offerGateTestInput(), pmtaNormalizedCampaign{}, NewSuppressionMatcher(), nil)
		if planErr == nil || !strings.Contains(planErr.Error(), "offer suppression gate (block)") ||
			!strings.Contains(planErr.Error(), "NO advertiser suppression data") || !strings.Contains(planErr.Error(), gateTestOffer) ||
			!strings.Contains(planErr.Error(), "/api/mailing/agents/offer-suppression/policy/") {
			t.Fatalf("policy=%q lane=%q: enforce must refuse a no-data offer with a clear reason, got: %v", tc.policy, tc.lane, planErr)
		}
		if OfferSuppressionStatus()["refused"].(int64) < 1 {
			t.Fatal("refusal must be counted on /health")
		}
		db.Close()
	}
	worker.ResetOfferSuppressionGateModeCache()
}

// Negative control: the SAME offer with a per-offer report row — even with the
// lane default live — is NOT refused; it is recorded (no_data, mailed).
func TestPlanAudience_OfferReportRowOverridesLaneAndMails(t *testing.T) {
	worker.ResetOfferSuppressionGateModeCache()
	t.Cleanup(worker.ResetOfferSuppressionGateModeCache)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	expectOfferGateReads(mock, "report", "", sqlmock.NewRows([]string{"sid", "adv"}), false, sqlmock.NewRows([]string{"domain"}))

	_, planErr := planPMTAAudience(context.Background(), db, fcOrgID, offerGateTestInput(), pmtaNormalizedCampaign{}, NewSuppressionMatcher(), nil)
	if planErr != nil && strings.Contains(planErr.Error(), "offer suppression gate") {
		t.Fatalf("report must never refuse: %v", planErr)
	}
	offerCoverageStatus.mu.Lock()
	got := offerCoverageStatus.recent[gateTestOffer]
	offerCoverageStatus.mu.Unlock()
	if got.Verdict != offerCoverageNoData || got.Action != "mailed" || got.Mode != worker.OfferGateReport || got.PolicySource != "offer" {
		t.Fatalf("report must record no_data/mailed from the offer row, got %+v", got)
	}
}

// REGRESSION (brain #39180): with a Bloom loaded the planner used to skip the
// DB set entirely. It must read it — and no env var brings the shortcut back.
func TestPlanAudience_BloomOfferStillLoadsDBSet(t *testing.T) {
	t.Setenv("OFFER_SUPPRESSION_LEGACY_BLOOM", "1")
	t.Setenv("OFFER_SUPPRESSION_GATE", "off")
	worker.ResetOfferSuppressionGateModeCache()
	t.Cleanup(worker.ResetOfferSuppressionGateModeCache)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mgr := NewOfferSuppressionManager(nil, nil)
	bf := NewBloomFilter(10, 0.001)
	bf.AddMD5(md5Hash("x@example.com"))
	mgr.filters[gateTestOffer] = bf
	mock.ExpectQuery(`FROM mailing_offer_suppressions WHERE offer_id = \$1`).WithArgs(gateTestOffer).
		WillReturnRows(sqlmock.NewRows([]string{"sid", "adv"}).AddRow("aaaaaaaa-0000-0000-0000-000000000009", true))
	planPMTAAudience(context.Background(), db, fcOrgID, offerGateTestInput(), pmtaNormalizedCampaign{}, NewSuppressionMatcher(), nil, mgr)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a Bloom offer must still load its DB set: %v", err)
	}
}

func TestOfferDomainSuppressed(t *testing.T) {
	d := map[string]bool{"fbi.gov": true}
	if !offerDomainSuppressed(d, "field.fbi.gov") || !offerDomainSuppressed(d, "fbi.gov") || offerDomainSuppressed(d, "notfbi.gov") {
		t.Fatal("exact + parent-domain match only")
	}
}

// --- matcher ---

// The matcher must cover every status the send path can mail.
func TestOptizmoMatcherUsesSendPathStatuses(t *testing.T) {
	if !strings.Contains(optizmoShardSQL, "s.status IN ('active','confirmed')") {
		t.Fatalf("shard SQL must use the send path predicate: %s", optizmoShardSQL)
	}
	src, err := os.ReadFile("pmta_campaign_planner.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "sub.status IN ('active','confirmed')") {
		t.Fatal("planner predicate changed — update optizmoMailableStatusSQL to match")
	}
}

// Every file in a multi-file zip is read; domains are separated by content.
func TestParseOptizmoZip_ReadsEveryFile(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, body string) {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	add("list_a_md5.txt", "md5\nd41d8cd98f00b204e9800998ecf8427e\n0cc175b9c0f1b6a831c399e269772661\n")
	add("list_b.txt", "Person@Example.com\n")
	add("domains.txt", "FBI.gov\nftc.gov\nfbi.gov\n")
	add("__MACOSX/._domains.txt", "junk")
	zw.Close()
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	bw := bufio.NewWriter(&out)
	res := &optizmoDownloadResult{}
	if err := parseOptizmoZip(zr.File, bw, res, "test"); err != nil {
		t.Fatal(err)
	}
	bw.Flush()
	if len(res.FilesRead) != 3 || res.ValidMD5Count != 2 || res.NonMD5Count != 1 || res.FileLineCount != 3 {
		t.Fatalf("all three files must be read: %+v", res)
	}
	if len(res.Domains) != 2 || res.DomainLines != 3 || res.Unparsed != 1 {
		t.Fatalf("domains distinct + header unparsed: %+v", res)
	}
	if !strings.Contains(out.String(), md5Hash("person@example.com")) {
		t.Fatal("plaintext email must be hashed into the hash file")
	}
}

// Resume: a fresh checkpoint restarts at next_shard with the stored step.
func TestSuppressShardsResumable_ResumesFromCheckpoint(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(250))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).
		WillReturnRows(sqlmock.NewRows([]string{"step", "next", "fresh"}).AddRow(100, 2, true))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).WithArgs(gateTestOffer, int64(100), int64(2)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WithArgs(defaultOrgID, gateTestOffer, "(200,0)", "(300,0)").
		WillReturnRows(sqlmock.NewRows([]string{"id", "email", "hash", "inserted"}).AddRow("s1", "a@b.com", "h", 1))
	mock.ExpectExec(`UPDATE mailing_optizmo_match_progress SET next_shard`).WithArgs(gateTestOffer, int64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`DELETE FROM mailing_optizmo_match_progress`).WillReturnResult(sqlmock.NewResult(0, 1))

	n, matches, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, false)
	if err != nil || n != 1 || matches != nil {
		t.Fatalf("resume run: n=%d matches=%v err=%v", n, matches, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("must resume at shard 2 with step 100 and only run shard 2: %v", err)
	}
}

// A run cut short after shard 0 (the 2 h cycle deadline cancelling the
// statement — Ethos every night 11-21..11-26) keeps shard 0 committed and its
// checkpoint at next_shard=1: the DELETE never runs.
func TestSuppressShardsResumable_CutShortKeepsCheckpoint(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	conn, _ := db.Conn(context.Background())
	defer conn.Close()
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(25500))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnRows(sqlmock.NewRows([]string{"step", "next", "fresh"}))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).WithArgs(gateTestOffer, int64(25500/suppressShardCount+1), int64(0)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WithArgs(defaultOrgID, gateTestOffer, "(0,0)", "(100,0)").
		WillReturnRows(sqlmock.NewRows([]string{"id", "email", "hash", "inserted"}).AddRow("s1", "a@b.com", "h", 1))
	mock.ExpectExec(`UPDATE mailing_optizmo_match_progress SET next_shard`).WithArgs(gateTestOffer, int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WithArgs(defaultOrgID, gateTestOffer, "(100,0)", "(200,0)").
		WillReturnError(errors.New("pq: canceling statement due to user request"))
	mock.ExpectExec(`DELETE FROM mailing_optizmo_match_progress`).WillReturnResult(sqlmock.NewResult(0, 1))

	n, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, false)
	if err == nil || !strings.Contains(err.Error(), "bulk suppress shard 1") || n != 1 {
		t.Fatalf("want shard-1 error with shard 0 counted, got n=%d err=%v", n, err)
	}
	if err := mock.ExpectationsWereMet(); err == nil || !strings.Contains(err.Error(), "DELETE FROM mailing_optizmo_match_progress") {
		t.Fatalf("checkpoint must survive a cut-short run (DELETE must not run), got: %v", err)
	}
}

// --- nightly scheduler ---

// An offer whose link has no Mailer Access Key creates NO job row (AARP 'manual'
// produced 50,995 failed jobs) — it records the error once and moves on.
func TestRunSyncCycle_NoMAKCreatesNoJob(t *testing.T) {
	w, mock := newTestDeltaSyncWorker(t)
	mock.ExpectQuery(`AND \(o.last_suppression_sync_at IS NULL OR o.last_suppression_sync_at < NOW\(\) - interval '20 hours'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "link"}).AddRow("a2e09c09-12da-4e2e-8123-0084762bdd1a", "AARP", "manual"))
	mock.ExpectExec(`UPDATE mailing_offers SET last_suppression_sync_error = \$1, updated_at = NOW\(\)\s+WHERE id = \$2 AND last_suppression_sync_error IS DISTINCT FROM \$1`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := w.runSyncCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Double fire (two ECS tasks): the task that loses the per-offer lock creates
// no job row and touches nothing.
func TestSyncOffer_LockHeldIsNoOp(t *testing.T) {
	w, mock := newTestDeltaSyncWorker(t)
	mock.ExpectQuery(`SELECT pg_try_advisory_lock\(hashtextextended\('optizmo_match:' \|\| \$1, 0\)\)`).
		WithArgs("9344a2b0-5c97-4e4e-9b71-cb04d219232e").
		WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(false))
	w.syncOffer(context.Background(), syncOfferRow{ID: "9344a2b0-5c97-4e4e-9b71-cb04d219232e", Name: "Ethos", OptizmoLink: "https://www.affiliateaccesskey.com/m-x"}, false)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Re-fire after the sibling task finished the offer: under the lock the offer
// reads as synced within 20 h → no job, no download.
func TestSyncOffer_AlreadySyncedUnderLockIsNoOp(t *testing.T) {
	w, mock := newTestDeltaSyncWorker(t)
	mock.ExpectQuery(`pg_try_advisory_lock`).WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(true))
	mock.ExpectQuery(`last_suppression_sync_at > NOW\(\) - interval '20 hours'`).
		WillReturnRows(sqlmock.NewRows([]string{"recent"}).AddRow(true))
	mock.ExpectExec(`pg_advisory_unlock`).WillReturnResult(sqlmock.NewResult(0, 0))
	w.syncOffer(context.Background(), syncOfferRow{ID: "9344a2b0-5c97-4e4e-9b71-cb04d219232e", Name: "Ethos", OptizmoLink: "https://www.affiliateaccesskey.com/m-x"}, false)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A failed advisory unlock must NOT return the session (still holding the
// offer's lock) to the pool — it is discarded, so the lock dies with it.
// Negative control: a successful unlock keeps the session pooled.
func TestUnlockOfferMatch_FailedUnlockDiscardsSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unlockErr error
		wantOpen  int
	}{
		{"unlock ok keeps session pooled", nil, 1},
		{"unlock error discards session", errors.New("conn reset"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			e := mock.ExpectExec(`pg_advisory_unlock`)
			if tc.unlockErr != nil {
				e.WillReturnError(tc.unlockErr)
			} else {
				e.WillReturnResult(sqlmock.NewResult(0, 0))
			}
			unlockOfferMatch(conn, gateTestOffer)
			conn.Close()
			if got := db.Stats().OpenConnections; got != tc.wantOpen {
				t.Fatalf("open connections after unlock = %d, want %d", got, tc.wantOpen)
			}
		})
	}
}
