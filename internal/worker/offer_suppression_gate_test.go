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
	offerPolicyCache.mu.Lock()
	if offerPolicyCache.m == nil {
		offerPolicyCache.m = map[string]cachedPolicy{}
	}
	offerPolicyCache.m[offerGateDefaultOrg+"/"+offer.String()] = cachedPolicy{
		p: OfferSuppressionPolicy{Mode: mode, MaxAgeHours: maxAge, Source: "offer"}, at: time.Now()}
	offerPolicyCache.mu.Unlock()
}

// coverageRow returns the facts row: name, link, sync, err, last good, last
// failed, match in progress, advertiser rows, domains.
func coverageRow(last, failed interface{}, inProgress, advRows, domains bool) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"name", "link", "sync", "err", "last", "failed", "prog", "adv", "dom"}).
		AddRow("Ethos CPM", "", true, "", last, failed, inProgress, advRows, domains)
}

const existsRE = `SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`
const factsRE = `FROM mailing_offers o WHERE o.id = \$1::uuid`

// REGRESSION (brain #39180): a Bloom miss used to skip the DB. The row wins.
func TestOfferSuppressedAtSend_BloomMissButDBRowSkips(t *testing.T) {
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: false, avail: true})
	mock.ExpectQuery(existsRE).WithArgs(gateOffer, gateSub).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
	skip, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com")
	if !skip || why != "offer_suppressed" {
		t.Fatalf("DB row must suppress even when the Bloom misses: skip=%v why=%q", skip, why)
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
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); !skip {
		t.Fatal("the row check has no env off switch any more")
	}
}

// An advertiser-file hit with no matched row is not mailed.
func TestOfferSuppressedAtSend_BloomHitWithoutRowSkips(t *testing.T) {
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: true, avail: true})
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); !skip {
		t.Fatal("Bloom hit must suppress")
	}
}

// Report + ok coverage + no domain list: mails, no domain probe.
func TestOfferSuppressedAtSend_ReportOKMails(t *testing.T) {
	p, mock := newGatePool(t, nil)
	pinPolicy(gateOffer, OfferGateReport, 0)
	mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(time.Now().Add(-time.Hour), nil, false, true, false))
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@fbi.gov"); skip {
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
		skip, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "agent@field.fbi.gov")
		if skip != tc.wantSkip || (skip && why != "offer_domain_suppressed") {
			t.Fatalf("mode %s: skip=%v why=%q", tc.mode, skip, why)
		}
	}
}

// Policy resolution: offer row wins; no row → lane default; read error → report.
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
	if p := ResolveOfferSuppressionPolicy(ctx, db, "", off); p.Mode != OfferGateReport || p.Source != "read_error" {
		t.Fatalf("missing table → report: %+v", p)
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

// Row-check DB error: report keeps the old contract (mails, counted); enforce
// skips.
func TestOfferSuppressedAtSend_DBError(t *testing.T) {
	p, mock := newGatePool(t, nil)
	pinPolicy(gateOffer, OfferGateReport, 0)
	before := atomic.LoadInt64(&offerSendCounters.dbCheckErrors)
	mock.ExpectQuery(existsRE).WillReturnError(errors.New("canceling statement due to statement timeout"))
	mock.ExpectQuery(factsRE).WillReturnRows(coverageRow(time.Now(), nil, false, true, false))
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); skip {
		t.Fatal("report: a DB error must not terminally skip the recipient")
	}
	if got := atomic.LoadInt64(&offerSendCounters.dbCheckErrors) - before; got != 1 {
		t.Fatalf("db_check_errors delta = %d, want 1", got)
	}
	p2, mock2 := newGatePool(t, nil)
	pinPolicy(gateOffer, OfferGateBlock, 0)
	mock2.ExpectQuery(existsRE).WillReturnError(errors.New("timeout"))
	if skip, why := p2.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); !skip || why != "offer_suppression_check_failed" {
		t.Fatalf("enforce: a DB error must skip, got %v %q", skip, why)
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

// Enforce with an unreadable coverage row (no good read in 10 min) fails
// closed; report sends.
func TestDispatch_CoverageUnreadable(t *testing.T) {
	for _, mode := range []OfferSuppressionGateMode{OfferGateBlock, OfferGateReport} {
		t.Run(string(mode), func(t *testing.T) {
			p, mock := dispatchPool(t)
			pinPolicy(gateOffer, mode, 0)
			item := dispatchItem()
			mock.ExpectQuery(existsRE).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
			mock.ExpectQuery(factsRE).WillReturnError(errors.New("timeout"))
			want := transmitted
			if mode == OfferGateBlock {
				want = "offer_suppression_coverage_unknown"
			}
			runDispatch(t, p, mock, item, want)
		})
	}
}
