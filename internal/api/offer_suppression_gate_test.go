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
		WillReturnRows(sqlmock.NewRows([]string{"name", "link", "sync", "err", "last", "failed", "running", "recon", "snap", "adv", "dom"}).
			AddRow("West Capital HELOC (iwchelocv2)", "", false, "", nil, nil, false, nil, "", advertiser, false))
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

// Review 2026-11-27 item 1: a policy that cannot be read on this task refuses
// the plan (the offer may be enforce) — it never plans as report.
func TestPlanAudience_UnreadablePolicyRefuses(t *testing.T) {
	worker.ResetOfferSuppressionGateModeCache()
	t.Cleanup(worker.ResetOfferSuppressionGateModeCache)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`FROM mailing_offer_suppressions WHERE offer_id = \$1`).WillReturnRows(sqlmock.NewRows([]string{"sid", "adv"}))
	mock.ExpectQuery(`FROM mailing_offer_suppression_policy WHERE org_id`).
		WillReturnError(errors.New(`pq: relation "mailing_offer_suppression_policy" does not exist`))
	_, planErr := planPMTAAudience(context.Background(), db, fcOrgID, offerGateTestInput(), pmtaNormalizedCampaign{}, NewSuppressionMatcher(), nil)
	if planErr == nil || !strings.Contains(planErr.Error(), "mode unknown") {
		t.Fatalf("unreadable policy must refuse the plan, got %v", planErr)
	}
	if sha, ok := OfferSuppressionStatus()["build_sha"].(string); !ok || sha == "" {
		t.Fatal("/health.offer_suppression must carry the task's build sha")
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

// --- matcher snapshot reconciliation (review 2026-11-27 item 4) ---

var snapA = optizmoSnapshot{ID: "sha256:aaaa", FilesExpected: 3, FilesRead: 3}

func progressRow(step, next int64, fresh bool, snap, state string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"step", "next", "fresh", "snap", "state"}).AddRow(step, next, fresh, snap, state)
}

func shardOK(mock sqlmock.Sqlmock, lo, hi string) {
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WithArgs(defaultOrgID, gateTestOffer, lo, hi).
		WillReturnRows(sqlmock.NewRows([]string{"id", "email", "hash", "inserted"}).AddRow("s1", "a@b.com", "h", 1))
}

func checkpoint(mock sqlmock.Sqlmock, next int64) {
	mock.ExpectExec(`UPDATE mailing_optizmo_match_progress SET next_shard`).WithArgs(gateTestOffer, next).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

const reconcileRE = `SET state = 'complete', completed_at = NOW\(\), completed_snapshot_id = snapshot_id`

func matcherConn(t *testing.T) (*sql.Conn, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, mock
}

// Kill mid-shards, restart TWICE on the same snapshot: run 1 commits shard 0
// and dies; run 2 resumes at 1, commits it and dies; run 3 resumes at 2,
// finishes and reconciles. Only run 3 marks the match complete.
func TestMatcher_KillMidShardsRestartTwiceReconcilesOnce(t *testing.T) {
	// 250 pages, stored step 100 → shards 0,1,2 (shards_total 3).
	conn, mock := matcherConn(t)
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(250))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnRows(progressRow(100, 0, true, snapA.ID, "running"))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).
		WithArgs(gateTestOffer, int64(100), int64(0), snapA.ID, 3, 3, int64(3)).WillReturnResult(sqlmock.NewResult(0, 1))
	shardOK(mock, "(0,0)", "(100,0)")
	checkpoint(mock, 1)
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WillReturnError(errors.New("pq: canceling statement due to user request"))
	if _, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, snapA, false); err == nil || errors.Is(err, errMatchNotReconciled) {
		t.Fatalf("run 1 must fail on shard 1 (not a reconcile verdict): %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	conn, mock = matcherConn(t)
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(250))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnRows(progressRow(100, 1, true, snapA.ID, "running"))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).
		WithArgs(gateTestOffer, int64(100), int64(1), snapA.ID, 3, 3, int64(3)).WillReturnResult(sqlmock.NewResult(0, 1))
	shardOK(mock, "(100,0)", "(200,0)")
	checkpoint(mock, 2)
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WillReturnError(errors.New("pq: canceling statement due to user request"))
	if _, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, snapA, false); err == nil {
		t.Fatal("run 2 must fail on shard 2")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("run 2 must resume at shard 1: %v", err)
	}

	conn, mock = matcherConn(t)
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(250))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnRows(progressRow(100, 2, true, snapA.ID, "running"))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).
		WithArgs(gateTestOffer, int64(100), int64(2), snapA.ID, 3, 3, int64(3)).WillReturnResult(sqlmock.NewResult(0, 1))
	shardOK(mock, "(200,0)", "(300,0)")
	checkpoint(mock, 3)
	mock.ExpectExec(reconcileRE).WithArgs(gateTestOffer, snapA.ID).WillReturnResult(sqlmock.NewResult(0, 1))
	n, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, snapA, false)
	if err != nil || n != 1 {
		t.Fatalf("run 3 must finish and reconcile: n=%d err=%v", n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("run 3 must resume at shard 2 and reconcile: %v", err)
	}
}

// A checkpoint for a DIFFERENT zip restarts at shard 0 (with this snapshot).
func TestMatcher_DifferentSnapshotRestartsAtZero(t *testing.T) {
	conn, mock := matcherConn(t)
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(250))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnRows(progressRow(100, 2, true, "sha256:OLD", "running"))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).
		WithArgs(gateTestOffer, int64(250/suppressShardCount+1), int64(0), snapA.ID, 3, 3, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`INSERT INTO mailing_offer_suppressions`).WithArgs(defaultOrgID, gateTestOffer, "(0,0)", "(1,0)").
		WillReturnError(errors.New("pq: canceling statement due to user request"))
	if _, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, snapA, false); err == nil || !strings.Contains(err.Error(), "shard 0") {
		t.Fatalf("want the run to start at shard 0, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a different snapshot must restart at shard 0: %v", err)
	}
}

// The guarded reconcile UPDATE matching no row (snapshot changed under us,
// files_read != files_expected, shards short) = NOT complete.
func TestMatcher_ReconcileGuardRefusesIncomplete(t *testing.T) {
	short := optizmoSnapshot{ID: snapA.ID, FilesExpected: 3, FilesRead: 2} // one file failed mid-zip
	conn, mock := matcherConn(t)
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(250))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnRows(progressRow(100, 2, true, snapA.ID, "running"))
	mock.ExpectExec(`INSERT INTO mailing_optizmo_match_progress`).WillReturnResult(sqlmock.NewResult(0, 1))
	shardOK(mock, "(200,0)", "(300,0)")
	checkpoint(mock, 3)
	mock.ExpectExec(reconcileRE).WithArgs(gateTestOffer, snapA.ID).WillReturnResult(sqlmock.NewResult(0, 0))
	if _, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, short, false); !errors.Is(err, errMatchNotReconciled) {
		t.Fatalf("want errMatchNotReconciled, got %v", err)
	}
	// Checkpoint unreadable (table missing): shards still commit, never "complete".
	conn, mock = matcherConn(t)
	mock.ExpectQuery(`pg_relation_size`).WillReturnRows(sqlmock.NewRows([]string{"p"}).AddRow(1))
	mock.ExpectQuery(`FROM mailing_optizmo_match_progress WHERE offer_id`).WillReturnError(errors.New(`relation "mailing_optizmo_match_progress" does not exist`))
	shardOK(mock, "(0,0)", "(1,0)")
	shardOK(mock, "(1,0)", "(2,0)")
	if _, _, err := suppressShardsResumable(context.Background(), conn, gateTestOffer, snapA, false); !errors.Is(err, errMatchNotReconciled) {
		t.Fatalf("no checkpoint table must never reconcile: %v", err)
	}
}

// The reconcile SQL itself carries every guard (pinned: removing one is a
// visible diff, and this test names them).
func TestMatcher_ReconcileSQLGuards(t *testing.T) {
	src, err := os.ReadFile("optizmo_handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"state = 'running'", "snapshot_id = $2", "next_shard >= shards_total", "files_expected > 0", "files_read = files_expected"} {
		if !strings.Contains(string(src), g) {
			t.Errorf("reconcile guard missing: %s", g)
		}
	}
}

// Kill mid-zip: an entry that fails to read leaves FilesRead < FilesExpected
// and the parse errors, so no match (and no completion) starts.
func TestParseOptizmoZip_CorruptEntryNotCounted(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range []string{"a_md5.txt", "b_md5.txt"} {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store})
		w.Write([]byte(strings.Repeat("d41d8cd98f00b204e9800998ecf8427e\n", 50)))
	}
	zw.Close()
	raw := buf.Bytes()
	// Corrupt the SECOND entry's payload → CRC mismatch on read.
	idx := bytes.LastIndex(raw, []byte("d41d8cd98f00b204e9800998ecf8427e"))
	raw[idx] = 'x'
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	res := &optizmoDownloadResult{}
	var out bytes.Buffer
	perr := parseOptizmoZip(zr.File, bufio.NewWriter(&out), res, "test")
	if perr == nil || res.FilesExpected != 2 || len(res.FilesRead) != 1 {
		t.Fatalf("want error with 1 of 2 files read, got err=%v expected=%d read=%v", perr, res.FilesExpected, res.FilesRead)
	}
	if err := recordEmptySnapshotComplete(context.Background(), nil, gateTestOffer, res.snapshot()); !errors.Is(err, errMatchNotReconciled) {
		t.Fatalf("an incompletely read zip must never record completion: %v", err)
	}
}

// Overlapping run: the second caller does not get the advisory lock and writes
// NOTHING (no checkpoint, no shard).
func TestMatcher_OverlappingRunRefusedByLock(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`pg_try_advisory_lock`).WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(false))
	_, _, _, merr := matchAndSuppressFromHashFile(context.Background(), db, gateTestOffer, "/nonexistent", snapA)
	if !errors.Is(merr, errOfferMatchBusy) {
		t.Fatalf("want errOfferMatchBusy, got %v", merr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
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
