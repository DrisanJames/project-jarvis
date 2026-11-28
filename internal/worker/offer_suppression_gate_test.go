package worker

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

type fakeOfferBloom struct{ suppressed, avail bool }

func (f fakeOfferBloom) IsSuppressed(string, string) (bool, bool) { return f.suppressed, f.avail }

func newGatePool(t *testing.T, checker OfferSuppressionChecker) (*SendWorkerPool, sqlmock.Sqlmock) {
	t.Helper()
	ResetOfferSuppressionGateModeCache()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &SendWorkerPool{db: db, offerSuppChecker: checker}, mock
}

var (
	gateOffer = uuid.MustParse("9344a2b0-5c97-4e4e-9b71-cb04d219232e")
	gateSub   = uuid.MustParse("11111111-2222-3333-4444-555555555555")
)

// pinPolicy puts a resolved policy in the cache so a test names the mode
// without mocking the policy read.
func pinPolicy(offer uuid.UUID, mode OfferSuppressionGateMode, maxAge float64) {
	pinPolicyAt(offer, mode, maxAge, time.Now())
}

// pinPolicyAt records a successful read made at `at` (in the past = the TTL
// has expired and the next resolve re-reads in the background).
func pinPolicyAt(offer uuid.UUID, mode OfferSuppressionGateMode, maxAge float64, at time.Time) {
	offerPolicyCache.mu.Lock()
	if offerPolicyCache.m == nil {
		offerPolicyCache.m = map[string]*policyEntry{}
	}
	offerPolicyCache.m[offerGateDefaultOrg+"/"+offer.String()] = &policyEntry{
		p: OfferSuppressionPolicy{Mode: mode, MaxAgeHours: maxAge, Source: "offer"}, known: true, at: at}
	offerPolicyCache.mu.Unlock()
}

// coverageRow returns the facts row: name, link, sync, err, last good, last
// failed, match in progress, advertiser rows, domains.
func coverageRow(last, failed interface{}, inProgress, advRows, domains bool) *sqlmock.Rows {
	return coverageRowFull("", false, last, failed, inProgress, nil, advRows, domains)
}

// coverageRowFull adds the Optizmo link / sync flag and the reconciled-match
// completion time (11 columns, offerCoverageFactsSQL order).
func coverageRowFull(link string, sync bool, last, failed interface{}, running bool, reconciled interface{}, advRows, domains bool) *sqlmock.Rows {
	snap := ""
	if reconciled != nil {
		snap = "sha256:abc"
	}
	return sqlmock.NewRows([]string{"name", "link", "sync", "err", "last", "failed", "running", "recon", "snap", "adv", "dom"}).
		AddRow("Ethos CPM", link, sync, "", last, failed, running, reconciled, snap, advRows, domains)
}

const existsRE = `SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`
const factsRE = `FROM mailing_offers o WHERE o.id = \$1::uuid`

// REGRESSION (brain #39180): a Bloom miss used to skip the DB. The row wins.
func TestOfferSuppressedAtSend_BloomMissButDBRowSkips(t *testing.T) {
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: false, avail: true})
	mock.ExpectQuery(existsRE).WithArgs(gateOffer, gateSub).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
	act, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com")
	if act != OfferSkip || why != "offer_suppressed" {
		t.Fatalf("DB row must suppress even when the Bloom misses: act=%v why=%q", act, why)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// No env var can bring back the "Bloom loaded → skip the DB" shortcut.
func TestOfferSuppressedAtSend_NoEnvSkipsTheRowCheck(t *testing.T) {
	t.Setenv("OFFER_SUPPRESSION_LEGACY_BLOOM", "1")
	t.Setenv("OFFER_SUPPRESSION_GATE", "off")
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: false, avail: true})
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
	if act, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); act != OfferSkip {
		t.Fatal("the row check has no env off switch any more")
	}
}

// An advertiser-file hit with no matched row is not mailed.
func TestOfferSuppressedAtSend_BloomHitWithoutRowSkips(t *testing.T) {
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: true, avail: true})
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	if act, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); act != OfferSkip {
		t.Fatal("Bloom hit must suppress")
	}
}

// Report + ok coverage + no domain list: mails, no domain probe.
func TestOfferSuppressedAtSend_ReportOKMails(t *testing.T) {
	p, mock := newGatePool(t, nil)
	pinPolicy(gateOffer, OfferGateReport, 0)
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(time.Now().Add(-time.Hour), nil, false, true, false))
	if act, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@fbi.gov"); act != OfferMail {
		t.Fatal("report + ok must mail")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("an offer with no domain list must not be probed per item: %v", err)
	}
}

// Enforce: a recipient on the advertiser's domain list is skipped; report
// counts the same recipient and mails.
func TestOfferSuppressedAtSend_DomainListEnforceVsReport(t *testing.T) {
	for _, tc := range []struct {
		mode     OfferSuppressionGateMode
		wantSkip bool
	}{{OfferGateBlock, true}, {OfferGateReport, false}} {
		p, mock := newGatePool(t, nil)
		pinPolicy(gateOffer, tc.mode, 0)
		mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
		mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(time.Now().Add(-time.Hour), nil, false, true, true))
		mock.ExpectQuery(`FROM mailing_offer_suppression_domains WHERE offer_id=\$1 AND domain = ANY`).
			WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
		act, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "agent@field.fbi.gov")
		if (act == OfferSkip) != tc.wantSkip || (tc.wantSkip && why != "offer_domain_suppressed") {
			t.Fatalf("mode %s: act=%v why=%q", tc.mode, act, why)
		}
	}
}

// Policy resolution: offer row wins; no row → lane default; read error on a fresh task → unknown.
func TestResolveOfferSuppressionPolicy(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	const polRE = `FROM mailing_offer_suppression_policy WHERE org_id = \$1::uuid AND offer_id = \$2::uuid`
	ctx, off := context.Background(), gateOffer.String()

	ResetOfferSuppressionGateModeCache()
	mock.ExpectQuery(polRE).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("enforce", 24.0))
	if p := ResolveOfferSuppressionPolicy(ctx, db, "", off); p.Mode != OfferGateBlock || p.MaxAgeHours != 24 || p.Source != "offer" {
		t.Fatalf("offer row enforce/24: %+v", p)
	}
	if p := ResolveOfferSuppressionPolicy(ctx, db, "", off); p.Mode != OfferGateBlock {
		t.Fatalf("cached: %+v", p)
	}
	ResetOfferSuppressionGateModeCache()
	mock.ExpectQuery(polRE).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("live"))
	if p := ResolveOfferSuppressionPolicy(ctx, db, "", off); p.Mode != OfferGateBlock || p.Source != "lane_default" {
		t.Fatalf("no row + lane live → enforce: %+v", p)
	}
	ResetOfferSuppressionGateModeCache()
	mock.ExpectQuery(polRE).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnError(sql.ErrNoRows)
	if p := ResolveOfferSuppressionPolicy(ctx, db, "", off); p.Mode != OfferGateReport {
		t.Fatalf("no rows → report: %+v", p)
	}
	ResetOfferSuppressionGateModeCache()
	mock.ExpectQuery(polRE).WillReturnError(errors.New(`relation "mailing_offer_suppression_policy" does not exist`))
	if p := ResolveOfferSuppressionPolicy(ctx, db, "", off); p.Mode != OfferGateUnknown || p.Known() {
		t.Fatalf("missing table on a fresh task → unknown (HOLD), never report: %+v", p)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEvaluateOfferCoverage(t *testing.T) {
	now := time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC)
	old, recent := now.Add(-72*time.Hour), now.Add(-2*time.Hour)
	cases := []struct {
		name string
		f    OfferCoverageFacts
		adv  bool
		max  float64
		want string
	}{
		{"conversion-only ledger", OfferCoverageFacts{}, false, 0, OfferCoverageNoData},
		{"old, no max age", OfferCoverageFacts{LastRefreshedAt: &old}, true, 0, OfferCoverageOK},
		{"old > 24h", OfferCoverageFacts{LastRefreshedAt: &old}, true, 24, OfferCoverageStale},
		{"never refreshed + max", OfferCoverageFacts{}, true, 24, OfferCoverageStale},
		{"recent", OfferCoverageFacts{LastRefreshedAt: &recent}, true, 24, OfferCoverageOK},
		{"checkpoint row", OfferCoverageFacts{LastRefreshedAt: &recent, MatchInProgress: true}, true, 0, OfferCoveragePartial},
		{"failed after good", OfferCoverageFacts{LastRefreshedAt: &old, LastFailedAt: &recent}, true, 0, OfferCoveragePartial},
		{"failed before good", OfferCoverageFacts{LastRefreshedAt: &recent, LastFailedAt: &old}, true, 0, OfferCoverageOK},
		// Review item 4: an Optizmo-synced offer is covered only by a RECONCILED
		// complete match; the legacy refresh stamps do not count for it.
		{"optizmo, never reconciled", OfferCoverageFacts{OptizmoLink: "https://x", SyncEnabled: true, LastRefreshedAt: &recent}, true, 0, OfferCoveragePartial},
		{"optizmo, reconciled", OfferCoverageFacts{OptizmoLink: "https://x", SyncEnabled: true, LastRefreshedAt: &old, LastReconciledAt: &recent}, true, 24, OfferCoverageOK},
		{"optizmo, reconciled long ago", OfferCoverageFacts{OptizmoLink: "https://x", SyncEnabled: true, LastRefreshedAt: &recent, LastReconciledAt: &old}, true, 24, OfferCoverageStale},
		{"re-match running over a reconciled snapshot", OfferCoverageFacts{OptizmoLink: "https://x", SyncEnabled: true, MatchInProgress: true, LastReconciledAt: &recent}, true, 24, OfferCoverageOK},
		{"link but sync off = legacy", OfferCoverageFacts{OptizmoLink: "https://x", LastRefreshedAt: &recent}, true, 24, OfferCoverageOK},
	}
	for _, tc := range cases {
		if got, _, _ := EvaluateOfferCoverage(tc.f, tc.adv, tc.max, now); got != tc.want {
			t.Errorf("%s: got %s want %s", tc.name, got, tc.want)
		}
	}
}

func TestOfferDomainSuffixes(t *testing.T) {
	got := OfferDomainSuffixes("X@Mail.Field.FBI.gov")
	want := []string{"mail.field.fbi.gov", "field.fbi.gov", "fbi.gov"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if OfferDomainSuffixes("nobody") != nil {
		t.Fatal("no @ → nil")
	}
}

// Row-check DB error: HOLD in every mode (cannot prove the address is clear;
// never mail on a guess, never drop the recipient).
func TestOfferSuppressedAtSend_DBError(t *testing.T) {
	for _, mode := range []OfferSuppressionGateMode{OfferGateReport, OfferGateBlock} {
		p, mock := newGatePool(t, nil)
		pinPolicy(gateOffer, mode, 0)
		before := atomic.LoadInt64(&offerSendCounters.dbCheckErrors)
		mock.ExpectQuery(existsRE).WillReturnError(errors.New("canceling statement due to statement timeout"))
		if act, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); act != OfferHold || why != "offer_suppression_check_failed" {
			t.Fatalf("%s: a row-check error must HOLD, got %v %q", mode, act, why)
		}
		if got := atomic.LoadInt64(&offerSendCounters.dbCheckErrors) - before; got != 1 {
			t.Fatalf("db_check_errors delta = %d, want 1", got)
		}
	}
}

// ---------------------------------------------------------------------------
// DISPATCH-LEVEL: drive the real processItem (external review D7, 2026-11-27).
// The pool has NO senders, so an item that clears every gate ends at
// markFailed("no sender configured for pmta") — that write is the proof the
// item would have been TRANSMITTED. A gated item ends at markSkipped with the
// gate's reason. Every other query is unregistered and errors, which the
// pre-offer steps tolerate (campaign status, suppression lists, ownership
// re-check all fail open).
// ---------------------------------------------------------------------------

type queueReason struct{ want string }

func (q queueReason) Match(v driver.Value) bool {
	s, ok := v.(string)
	return ok && strings.Contains(s, q.want)
}

const transmitted = "no sender configured for pmta"

func dispatchPool(t *testing.T) (*SendWorkerPool, sqlmock.Sqlmock) {
	t.Helper()
	ResetOfferSuppressionGateModeCache()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mock.MatchExpectationsInOrder(false)
	return &SendWorkerPool{
		db: db, ctx: context.Background(),
		profileTrackingDomainCache: map[string]string{}, profileImageHostCache: map[string]string{},
		profileSESCache: map[string]profileSESInfo{}, subjectZWCache: map[string]subjectZWConfig{},
	}, mock
}

func dispatchItem() QueueItem {
	return QueueItem{
		ID: uuid.New(), CampaignID: uuid.New(), SubscriberID: gateSub, OfferID: gateOffer,
		Email: "suppressed.person@example.com", FromName: "Diane @ Consumer Pro", FromEmail: "diane@em.consumerpro.net",
		Subject: "Your weekly deals", HTMLContent: "<html><body><p>Hello</p></body></html>", ESPType: "pmta",
	}
}

func runDispatch(t *testing.T, p *SendWorkerPool, mock sqlmock.Sqlmock, item QueueItem, wantReason string) {
	t.Helper()
	mock.ExpectExec(`UPDATE mailing_campaign_queue`).WithArgs(item.ID, queueReason{wantReason}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := p.processItem(item); err != nil {
		t.Fatalf("processItem: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("want terminal reason %q: %v", wantReason, err)
	}
}

// runDispatchHold expects the HOLD requeue (status back to queued, +5 min).
func runDispatchHold(t *testing.T, p *SendWorkerPool, mock sqlmock.Sqlmock, item QueueItem, wantReason string) {
	t.Helper()
	mock.ExpectExec(`UPDATE mailing_campaign_queue\s+SET status = 'queued'`).
		WithArgs(item.ID, queueReason{"held: " + wantReason}, "5").WillReturnResult(sqlmock.NewResult(0, 1))
	if err := p.processItem(item); err != nil {
		t.Fatalf("processItem: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("want HOLD %q: %v", wantReason, err)
	}
}

// (a) An address WITH a suppression row is never transmitted — in report, in
// enforce, and with no policy row at all (lane default).
func TestDispatch_SuppressedRowNeverSentInAnyMode(t *testing.T) {
	for _, mode := range []string{"report", "enforce", "no_policy_row"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OFFER_SUPPRESSION_GATE", "off") // no env turns the row check off
			t.Setenv("OFFER_SUPPRESSION_LEGACY_BLOOM", "1")
			p, mock := dispatchPool(t)
			switch mode {
			case "report":
				pinPolicy(gateOffer, OfferGateReport, 0)
			case "enforce":
				pinPolicy(gateOffer, OfferGateBlock, 0)
			}
			item := dispatchItem()
			mock.ExpectQuery(existsRE).WithArgs(gateOffer, gateSub).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
			runDispatch(t, p, mock, item, "offer_suppressed")
		})
	}
}

// Negative control for the harness: the same item with NO row, report mode,
// good coverage reaches the transport step.
func TestDispatch_NoRowReachesTransport(t *testing.T) {
	p, mock := dispatchPool(t)
	pinPolicy(gateOffer, OfferGateReport, 0)
	item := dispatchItem()
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(time.Now().Add(-time.Hour), nil, false, true, false))
	runDispatch(t, p, mock, item, transmitted)
}

// (b) Missing / stale / partial data: enforce blocks the offer's send, report
// sends and counts it.
func TestDispatch_CoverageMissingStalePartial(t *testing.T) {
	now := time.Now()
	cases := []struct {
		verdict string
		maxAge  float64
		row     func() *sqlmock.Rows
	}{
		{OfferCoverageNoData, 0, func() *sqlmock.Rows { return coverageRow(nil, nil, false, false, false) }},
		{OfferCoverageStale, 24, func() *sqlmock.Rows { return coverageRow(now.Add(-72*time.Hour), nil, false, true, false) }},
		{OfferCoveragePartial, 0, func() *sqlmock.Rows { return coverageRow(now.Add(-time.Hour), nil, true, true, false) }},
		{OfferCoveragePartial, 0, func() *sqlmock.Rows {
			return coverageRow(now.Add(-48*time.Hour), now.Add(-time.Hour), false, true, false)
		}},
	}
	for _, tc := range cases {
		for _, mode := range []OfferSuppressionGateMode{OfferGateBlock, OfferGateReport} {
			t.Run(tc.verdict+"/"+string(mode), func(t *testing.T) {
				p, mock := dispatchPool(t)
				pinPolicy(gateOffer, mode, tc.maxAge)
				item := dispatchItem()
				mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
				mock.ExpectQuery(factsRE).WillReturnRows(tc.row())
				before := verdictCounts(&offerSendCounters.coverageWouldBlock)[tc.verdict]
				if mode == OfferGateBlock {
					runDispatch(t, p, mock, item, "offer_suppression_coverage_"+tc.verdict)
					return
				}
				runDispatch(t, p, mock, item, transmitted)
				if after := verdictCounts(&offerSendCounters.coverageWouldBlock)[tc.verdict]; after != before+1 {
					t.Fatalf("report must count would_block[%s]: %d → %d", tc.verdict, before, after)
				}
			})
		}
	}
}

// Enforce with an unreadable coverage row (no good read in 10 min) HOLDS (not
// terminal); report sends.
func TestDispatch_CoverageUnreadable(t *testing.T) {
	for _, mode := range []OfferSuppressionGateMode{OfferGateBlock, OfferGateReport} {
		t.Run(string(mode), func(t *testing.T) {
			p, mock := dispatchPool(t)
			pinPolicy(gateOffer, mode, 0)
			item := dispatchItem()
			mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
			mock.ExpectQuery(factsRE).WillReturnError(errors.New("timeout"))
			if mode == OfferGateBlock {
				runDispatchHold(t, p, mock, item, "offer_suppression_coverage_unknown")
				return
			}
			runDispatch(t, p, mock, item, transmitted)
		})
	}
}

// ---------------------------------------------------------------------------
// FAIL-CLOSED TRUTH TABLE (review 2026-11-27 item 1). Every row of the table in
// offer_suppression_gate.go's file comment, driven through the real dispatch.
// ---------------------------------------------------------------------------

const polRE = `FROM mailing_offer_suppression_policy WHERE org_id = \$1::uuid AND offer_id = \$2::uuid`

func noRow() *sqlmock.Rows { return sqlmock.NewRows([]string{"e"}).AddRow(false) }

func fallbackCount() int64 { return atomic.LoadInt64(&offerSendCounters.enforceFallbackToReport) }

// Row: cache expired, re-read FAILS → enforce is held (the stale-cache path
// serves memory and re-reads in the background; the failure never downgrades).
func TestTruth_ExpiryWithFailingReadKeepsEnforce(t *testing.T) {
	p, mock := dispatchPool(t)
	f0 := fallbackCount()
	pinPolicyAt(gateOffer, OfferGateBlock, 0, time.Now().Add(-5*time.Minute))
	mock.ExpectQuery(polRE).WillReturnError(errors.New(`relation "mailing_offer_suppression_policy" does not exist`))
	for i := 0; i < 3; i++ { // three dispatches across the failing re-read
		item := dispatchItem()
		mock.ExpectQuery(existsRE).WillReturnRows(noRow())
		if i == 0 {
			mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(nil, nil, false, false, false)) // no_data
		}
		runDispatch(t, p, mock, item, "offer_suppression_coverage_no_data")
		WaitOfferGateRefreshes()
	}
	pol := ResolveOfferSuppressionPolicy(context.Background(), p.db, "", gateOffer.String())
	if pol.Mode != OfferGateBlock || pol.Source != "held_last_known" {
		t.Fatalf("after a failed re-read the mode must stay enforce (held_last_known), got %+v", pol)
	}
	if d := fallbackCount() - f0; d != 0 {
		t.Fatalf("enforce_fallback_to_report moved by %d", d)
	}
}

// Negative control for the expiry row: a SUCCESSFUL re-read saying report is
// the only way enforce becomes report.
func TestTruth_ExpiryWithSuccessfulReadAppliesIt(t *testing.T) {
	p, mock := dispatchPool(t)
	pinPolicyAt(gateOffer, OfferGateBlock, 0, time.Now().Add(-5*time.Minute))
	mock.ExpectQuery(polRE).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("report", nil))
	_ = ResolveOfferSuppressionPolicy(context.Background(), p.db, "", gateOffer.String()) // serves enforce, launches re-read
	WaitOfferGateRefreshes()
	if pol := ResolveOfferSuppressionPolicy(context.Background(), p.db, "", gateOffer.String()); pol.Mode != OfferGateReport || pol.Source != "offer" {
		t.Fatalf("a successful read of report must apply: %+v", pol)
	}
}

// Rows: fresh task (nothing in memory) × {unreadable mode, missing table, lane
// read error} → HOLD, never mail.
func TestTruth_FreshTaskUnreadableModeHolds(t *testing.T) {
	for name, setup := range map[string]func(sqlmock.Sqlmock){
		"policy read timeout": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(polRE).WillReturnError(errors.New("canceling statement due to statement timeout"))
		},
		"missing policy table": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(polRE).WillReturnError(errors.New(`pq: relation "mailing_offer_suppression_policy" does not exist`))
		},
		"no offer row, lane read error": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(polRE).WillReturnError(sql.ErrNoRows)
			m.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnError(errors.New("connection reset"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, mock := dispatchPool(t)
			item := dispatchItem()
			mock.ExpectQuery(existsRE).WillReturnRows(noRow())
			setup(mock)
			runDispatchHold(t, p, mock, item, "offer_suppression_mode_unknown")
		})
	}
}

// Row: fresh task, table readable, offer row enforce → enforce on the FIRST
// item (the policy table is the persistence; criticalSendPathDDL creates it
// before any worker starts).
func TestTruth_FreshTaskReadsPersistedEnforce(t *testing.T) {
	p, mock := dispatchPool(t)
	item := dispatchItem()
	mock.ExpectQuery(existsRE).WillReturnRows(noRow())
	mock.ExpectQuery(polRE).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("enforce", 24.0))
	mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(time.Now().Add(-72*time.Hour), nil, false, true, false))
	runDispatch(t, p, mock, item, "offer_suppression_coverage_stale")
}

// Row: known enforce + coverage unreadable → HOLD (fresh) and HOLD after the
// last good read is older than 10 min; known report + same → mails.
func TestTruth_CoverageUnreadableAfterLastGoodExpires(t *testing.T) {
	for _, mode := range []OfferSuppressionGateMode{OfferGateBlock, OfferGateReport} {
		t.Run(string(mode), func(t *testing.T) {
			p, mock := dispatchPool(t)
			pinPolicy(gateOffer, mode, 0)
			key := coverageKey(gateOffer.String(), false, 0)
			offerCoverageCache.mu.Lock()
			offerCoverageCache.m = map[string]*coverageEntry{key: {verdict: OfferCoverageOK, at: time.Now().Add(-11 * time.Minute)}}
			offerCoverageCache.mu.Unlock()
			mock.ExpectQuery(factsRE).WillReturnError(errors.New("timeout")) // background re-read
			item := dispatchItem()
			mock.ExpectQuery(existsRE).WillReturnRows(noRow())
			if mode == OfferGateBlock {
				runDispatchHold(t, p, mock, item, "offer_suppression_coverage_unknown")
			} else {
				runDispatch(t, p, mock, item, transmitted)
			}
			WaitOfferGateRefreshes()
		})
	}
}

// Row: last good coverage within 10 min and the re-read failing → the last
// verdict is served (no HOLD storm on a blip).
func TestTruth_CoverageLastGoodServedOnError(t *testing.T) {
	p, mock := dispatchPool(t)
	pinPolicy(gateOffer, OfferGateBlock, 0)
	key := coverageKey(gateOffer.String(), false, 0)
	offerCoverageCache.mu.Lock()
	offerCoverageCache.m = map[string]*coverageEntry{key: {verdict: OfferCoverageOK, at: time.Now().Add(-3 * time.Minute)}}
	offerCoverageCache.mu.Unlock()
	mock.ExpectQuery(factsRE).WillReturnError(errors.New("timeout"))
	item := dispatchItem()
	mock.ExpectQuery(existsRE).WillReturnRows(noRow())
	runDispatch(t, p, mock, item, transmitted)
	WaitOfferGateRefreshes()
}

// Tripwire: storePolicy refuses to turn a known enforce into report from a
// non-authoritative source, and counts it.
func TestTruth_FallbackTripwire(t *testing.T) {
	ResetOfferSuppressionGateModeCache()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	key := offerGateDefaultOrg + "/" + gateOffer.String()
	f0 := fallbackCount()
	storePolicy(key, OfferSuppressionPolicy{Mode: OfferGateBlock, Source: "offer"})
	storePolicy(key, OfferSuppressionPolicy{Mode: OfferGateReport, Source: "read_error"})
	if d := fallbackCount() - f0; d != 1 {
		t.Fatalf("tripwire must count, delta %d", d)
	}
	if pol := ResolveOfferSuppressionPolicy(context.Background(), nil, "", gateOffer.String()); pol.Mode != OfferGateBlock {
		t.Fatalf("mode must stay enforce: %+v", pol)
	}
	if _, ok := OfferSuppressionSendStatus()["enforce_fallback_to_report"]; !ok {
		t.Fatal("/health must expose enforce_fallback_to_report")
	}
}

// ---------------------------------------------------------------------------
// COVERAGE / POLICY READ UNDER STRESS (review item 6)
// ---------------------------------------------------------------------------

// Known entries past their TTL + a DB that takes 3 s: dispatch is served from
// memory and returns in well under the read time; the re-read runs off the
// dispatch goroutine.
func TestStress_ExpiredCacheSlowDBDoesNotStallDispatch(t *testing.T) {
	p, mock := dispatchPool(t)
	pinPolicyAt(gateOffer, OfferGateReport, 0, time.Now().Add(-time.Minute))
	key := coverageKey(gateOffer.String(), false, 0)
	offerCoverageCache.mu.Lock()
	offerCoverageCache.m = map[string]*coverageEntry{key: {verdict: OfferCoverageOK, at: time.Now().Add(-2 * time.Minute)}}
	offerCoverageCache.mu.Unlock()
	mock.ExpectQuery(polRE).WillDelayFor(3 * time.Second).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("report", nil))
	mock.ExpectQuery(factsRE).WillDelayFor(3 * time.Second).WillReturnRows(coverageRow(time.Now(), nil, false, true, false))
	var worst time.Duration
	for i := 0; i < 20; i++ {
		item := dispatchItem()
		mock.ExpectQuery(existsRE).WillReturnRows(noRow())
		mock.ExpectExec(`UPDATE mailing_campaign_queue`).WithArgs(item.ID, queueReason{transmitted}).WillReturnResult(sqlmock.NewResult(0, 1))
		t0 := time.Now()
		if err := p.processItem(item); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(t0); d > worst {
			worst = d
		}
	}
	t.Logf("20 dispatches during a 3 s policy+coverage read: worst dispatch %v", worst)
	if worst > 250*time.Millisecond {
		t.Fatalf("dispatch stalled on the background read: worst %v", worst)
	}
	WaitOfferGateRefreshes()
}

// First use on a fresh task with a DB that never answers: bounded by the 2 s
// sync timeout, then HOLD; the next items within the 5 s backoff HOLD at once.
func TestStress_FirstUseDBTimeoutBoundedThenFastHold(t *testing.T) {
	p, mock := dispatchPool(t)
	mock.ExpectQuery(polRE).WillDelayFor(30 * time.Second).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("report", nil))
	item := dispatchItem()
	mock.ExpectQuery(existsRE).WillReturnRows(noRow())
	t0 := time.Now()
	runDispatchHold(t, p, mock, item, "offer_suppression_mode_unknown")
	first := time.Since(t0)
	item2 := dispatchItem()
	mock.ExpectQuery(existsRE).WillReturnRows(noRow())
	t1 := time.Now()
	runDispatchHold(t, p, mock, item2, "offer_suppression_mode_unknown")
	second := time.Since(t1)
	t.Logf("first use (DB hung): %v · next item inside backoff: %v", first, second)
	if first > offerGateSyncReadTimeout+500*time.Millisecond {
		t.Fatalf("first use not bounded by the sync timeout: %v", first)
	}
	if second > 100*time.Millisecond {
		t.Fatalf("backoff must answer from memory: %v", second)
	}
}

// ---------------------------------------------------------------------------
// OBSERVABILITY (review item 5): per offer × reason, bounded.
// ---------------------------------------------------------------------------

func TestObservability_PerOfferReasons(t *testing.T) {
	ResetOfferSuppressionStats()
	t.Cleanup(ResetOfferSuppressionStats)
	p, mock := newGatePool(t, nil)
	pinPolicy(gateOffer, OfferGateBlock, 0)
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
	p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com")
	mock.ExpectQuery(existsRE).WillReturnRows(noRow())
	mock.ExpectQuery(factsRE).WillReturnRows(coverageRowFull("https://optizmo", true, time.Now(), nil, false, time.Now().Add(-2*time.Hour), true, false))
	p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "b@example.com")
	st := OfferSuppressionOfferStats()[gateOffer.String()]
	if st.Checked != 2 || st.Skipped != 1 || st.Mailed != 1 || st.Reasons["offer_suppressed"] != 1 || st.Mode != string(OfferGateBlock) {
		t.Fatalf("per-offer stats: %+v", st)
	}
	if !st.SyncEnabled || st.MatchCompletionAgeH < 1.9 || st.MatchCompletionAgeH > 2.1 {
		t.Fatalf("match completion age for a sync-enabled offer: %+v", st)
	}
	// Bound: offers past offerStatsMax fold into _other.
	for i := 0; i < offerStatsMax+50; i++ {
		recordOfferOutcome(uuid.New().String(), OfferGateReport, OfferMail, "")
	}
	all := OfferSuppressionOfferStats()
	if len(all) > offerStatsMax+1 || all["_other"].Checked < 50 {
		t.Fatalf("per-offer map unbounded: %d entries, _other=%d", len(all), all["_other"].Checked)
	}
}

// A low-volume offer losing 100% of its sends sorts FIRST on /health, above a
// high-volume offer losing a few; clean non-synced offers are left out.
func TestObservability_HealthRowsSurfaceTotalLoss(t *testing.T) {
	all := map[string]offerStat{
		"big":   {Checked: 100000, Mailed: 99000, Skipped: 1000, MatchCompletionAgeH: -1},
		"tiny":  {Checked: 40, Held: 40, Reasons: map[string]int64{"offer_suppression_coverage_unknown": 40}, MatchCompletionAgeH: -1},
		"clean": {Checked: 5000, Mailed: 5000, MatchCompletionAgeH: -1},
		"sync":  {Checked: 10, Mailed: 10, SyncEnabled: true, MatchCompletionAgeH: 30},
	}
	rows, omitted := offerStatsHealthRows(all, 60)
	if len(rows) != 3 || omitted != 0 || rows[0].OfferID != "tiny" || rows[0].LossShare != 1 {
		t.Fatalf("rows: %+v", rows)
	}
	for _, r := range rows {
		if r.OfferID == "clean" {
			t.Fatal("a clean non-synced offer must not take a /health slot")
		}
	}
	if rows, omitted = offerStatsHealthRows(all, 1); len(rows) != 1 || omitted != 2 {
		t.Fatalf("cap: %d rows, %d omitted", len(rows), omitted)
	}
}

// Regression 2026-11-27 (25 campaign plans failed "connection is already
// closed"): a caller holding ONE connection (the audience planner's *sql.Conn)
// must get its stale-policy re-read INLINE, never on a background goroutine
// that races the caller's next statement on the same connection.
func TestResolveOfferSuppressionPolicy_SingleConnRereadsInline(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	ResetOfferSuppressionGateModeCache()
	ctx, off := context.Background(), gateOffer.String()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const polRE = `FROM mailing_offer_suppression_policy WHERE org_id = \$1::uuid AND offer_id = \$2::uuid`
	mock.ExpectQuery(polRE).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("report", nil))
	if p := ResolveOfferSuppressionPolicy(ctx, conn, "", off); p.Mode != OfferGateReport {
		t.Fatalf("first read: %+v", p)
	}
	// Age the entry past the TTL.
	offerPolicyCache.mu.Lock()
	for _, e := range offerPolicyCache.m {
		e.at = time.Now().Add(-2 * offerGateModeTTL)
	}
	offerPolicyCache.mu.Unlock()
	mock.ExpectQuery(polRE).WillReturnRows(sqlmock.NewRows([]string{"mode", "max"}).AddRow("enforce", 24.0))
	p := ResolveOfferSuppressionPolicy(ctx, conn, "", off)
	// Inline: the re-read is complete, and its result returned, before Resolve returns.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("stale re-read on a single connection must be done before return: %v", err)
	}
	if p.Mode != OfferGateBlock || p.MaxAgeHours != 24 {
		t.Fatalf("inline re-read result must be returned: %+v", p)
	}
	// A failed inline re-read keeps the last known policy.
	offerPolicyCache.mu.Lock()
	for _, e := range offerPolicyCache.m {
		e.at = time.Now().Add(-2 * offerGateModeTTL)
	}
	offerPolicyCache.mu.Unlock()
	mock.ExpectQuery(polRE).WillReturnError(errors.New("boom"))
	if p := ResolveOfferSuppressionPolicy(ctx, conn, "", off); p.Mode != OfferGateBlock || p.Source != "held_last_known" {
		t.Fatalf("failed re-read keeps last known: %+v", p)
	}
}
