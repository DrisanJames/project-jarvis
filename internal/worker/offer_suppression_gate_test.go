package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

type fakeOfferBloom struct{ suppressed, avail bool }

func (f fakeOfferBloom) IsSuppressed(string, string) (bool, bool) { return f.suppressed, f.avail }

func newGatePool(t *testing.T, checker OfferSuppressionChecker) (*SendWorkerPool, sqlmock.Sqlmock) {
	t.Helper()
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

// REGRESSION (brain #39180): a Bloom that says "not suppressed" used to skip the
// DB entirely, so a row written after the Bloom was built (cleanse import,
// upload, conversion) was mailed. The DB row must now win.
func TestOfferSuppressedAtSend_BloomMissButDBRowSkips(t *testing.T) {
	t.Setenv("OFFER_SUPPRESSION_GATE", "off")
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: false, avail: true})
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`).
		WithArgs(gateOffer, gateSub).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
	skip, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com")
	if !skip || why != "offer_suppressed" {
		t.Fatalf("DB row must suppress even when the Bloom misses: skip=%v why=%q", skip, why)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Negative control: the kill switch restores the old shortcut exactly (no DB
// read on a Bloom miss → mailed).
func TestOfferSuppressedAtSend_LegacyKillSwitch(t *testing.T) {
	t.Setenv("OFFER_SUPPRESSION_LEGACY_BLOOM", "1")
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: false, avail: true})
	skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com")
	if skip {
		t.Fatal("legacy mode: Bloom miss must not suppress")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("legacy mode must not query the DB on a Bloom miss: %v", err)
	}
}

// An advertiser-file hit with no matched row (Ethos: matches never committed
// 11-07..11-27) is no longer mailed.
func TestOfferSuppressedAtSend_BloomHitWithoutRowSkips(t *testing.T) {
	t.Setenv("OFFER_SUPPRESSION_GATE", "off")
	p, mock := newGatePool(t, fakeOfferBloom{suppressed: true, avail: true})
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`).
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); !skip {
		t.Fatal("Bloom hit must suppress")
	}
}

func TestOfferSuppressedAtSend_NoBloomNoRowMails(t *testing.T) {
	ResetOfferSuppressionGateModeCache()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	p, mock := newGatePool(t, nil)
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`).
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).
		WithArgs(offerGateDefaultOrg, OfferSuppressionGateLane).
		WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("shadow"))
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@fbi.gov"); skip {
		t.Fatal("report mode never changes a send")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("report mode must not read the domain table: %v", err)
	}
}

// Block mode: a recipient on the advertiser's domain list is skipped at send.
func TestOfferSuppressedAtSend_BlockModeDomainList(t *testing.T) {
	ResetOfferSuppressionGateModeCache()
	t.Cleanup(ResetOfferSuppressionGateModeCache)
	p, mock := newGatePool(t, nil)
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`).
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).
		WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("live"))
	mock.ExpectQuery(`FROM mailing_offer_suppression_domains WHERE offer_id=\$1 AND domain = ANY`).
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
	skip, why := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "agent@field.fbi.gov")
	if !skip || why != "offer_domain_suppressed" {
		t.Fatalf("block mode must skip a listed domain: skip=%v why=%q", skip, why)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestOfferSuppressionGateMode_Resolution(t *testing.T) {
	db, mock, _ := sqlmock.New()
	defer db.Close()
	t.Cleanup(ResetOfferSuppressionGateModeCache)

	t.Setenv("OFFER_SUPPRESSION_GATE", "off")
	ResetOfferSuppressionGateModeCache()
	if m := CurrentOfferSuppressionGateMode(context.Background(), db, ""); m != OfferGateOff {
		t.Fatalf("env off → off, got %s", m)
	}
	t.Setenv("OFFER_SUPPRESSION_GATE", "")
	ResetOfferSuppressionGateModeCache()
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnRows(sqlmock.NewRows([]string{"mode"}))
	if m := CurrentOfferSuppressionGateMode(context.Background(), db, ""); m != OfferGateReport {
		t.Fatalf("missing row → report, got %s", m)
	}
	ResetOfferSuppressionGateModeCache()
	mock.ExpectQuery(`SELECT mode FROM agent_lane_modes`).WillReturnRows(sqlmock.NewRows([]string{"mode"}).AddRow("live"))
	if m := CurrentOfferSuppressionGateMode(context.Background(), db, ""); m != OfferGateBlock {
		t.Fatalf("live → block, got %s", m)
	}
	// cached: no further query
	if m := CurrentOfferSuppressionGateMode(context.Background(), db, ""); m != OfferGateBlock {
		t.Fatalf("cached block, got %s", m)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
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

// A DB error on the row check keeps the pre-2026-11-26 contract (the old code
// ignored the Scan error → mailed) but is now COUNTED, so /health shows it.
func TestOfferSuppressedAtSend_DBErrorMailsAndIsCounted(t *testing.T) {
	t.Setenv("OFFER_SUPPRESSION_GATE", "off")
	p, mock := newGatePool(t, nil)
	before := atomic.LoadInt64(&offerSendCounters.dbCheckErrors)
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM mailing_offer_suppressions`).
		WillReturnError(errors.New("canceling statement due to statement timeout"))
	if skip, _ := p.offerSuppressedAtSend(context.Background(), gateOffer, gateSub, "a@example.com"); skip {
		t.Fatal("a DB error must not terminally skip the recipient (unchanged contract)")
	}
	if got := atomic.LoadInt64(&offerSendCounters.dbCheckErrors) - before; got != 1 {
		t.Fatalf("db_check_errors delta = %d, want 1", got)
	}
}
