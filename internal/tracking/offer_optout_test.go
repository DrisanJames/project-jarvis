package tracking

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	optoutKey     = "test-tracking-key"
	testOfferID   = "708038b7-7ec9-4cc6-bfd3-0b1615c80be0"
	optoutScanIP  = "135.232.20.148" // 'scanner' in seededClassifier
	optoutHumanIP = "203.0.113.9"
)

func optoutToken(parts ...string) (string, string) {
	enc := base64.URLEncoding.EncodeToString([]byte(strings.Join(parts, "|")))
	return enc, SignTrackingMsg([]byte(optoutKey), []byte(enc))
}

func optoutHandler(t *testing.T, pub eventPublisher, ipc *IPClassifier) *Handler {
	t.Helper()
	h := NewHandlerWithClassifier(pub, nil, ipc)
	h.sigKeys = ParseSigKeys(optoutKey)
	return h
}

func doOptout(h *Handler, method, enc, sig, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/track/optout/"+enc+"/"+sig, nil)
	if ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}
	rr := httptest.NewRecorder()
	h.Routes().ServeHTTP(rr, req)
	return rr
}

// GET (what scanners and prefetchers issue) renders the confirm page and
// publishes NOTHING — no one is opted out by a GET.
func TestOfferOptout_GET_ShowsConfirmAndDoesNotOptOut(t *testing.T) {
	pub := &capturePublisher{}
	h := optoutHandler(t, pub, nil)
	enc, sig := optoutToken(testOrgID, testCampaignID, testSubscriberID, testOfferID)

	rr := doOptout(h, http.MethodGet, enc, sig, optoutHumanIP)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Contains(t, rr.Body.String(), `<form method="post"`)
	require.Contains(t, rr.Header().Get("Cache-Control"), "no-store")
	_, got := pub.last()
	require.False(t, got, "GET must not publish an opt-out")
}

func TestOfferOptout_POST_RecordsOfferEvent(t *testing.T) {
	pub := &capturePublisher{}
	h := optoutHandler(t, pub, seededClassifier(t))
	enc, sig := optoutToken(testOrgID, testCampaignID, testSubscriberID, testOfferID)

	rr := doOptout(h, http.MethodPost, enc, sig, optoutHumanIP)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Contains(t, rr.Body.String(), "opted out of this offer")
	evt, ok := pub.last()
	require.True(t, ok)
	require.Equal(t, EventOfferOptout, evt.EventType)
	require.Equal(t, testOfferID, evt.OfferID)
	require.Equal(t, testSubscriberID, evt.SubscriberID)
	require.Equal(t, testCampaignID, evt.CampaignID)
	require.Equal(t, "", evt.IPClass)
}

func TestOfferOptout_POST_FromScannerIP_IsFlagged(t *testing.T) {
	pub := &capturePublisher{}
	h := optoutHandler(t, pub, seededClassifier(t))
	enc, sig := optoutToken(testOrgID, testCampaignID, testSubscriberID, testOfferID)

	rr := doOptout(h, http.MethodPost, enc, sig, optoutScanIP)
	require.Equal(t, http.StatusOK, rr.Code)
	evt, ok := pub.last()
	require.True(t, ok, "a scanner POST is still honoured in our suppression")
	require.Equal(t, ClassScanner, evt.IPClass)
}

// Signature is enforced in EVERY mode (unlike /track/unsubscribe's count-only).
func TestOfferOptout_BadSignature_Rejected(t *testing.T) {
	for _, mode := range []string{"", "off", "shadow", "enforce"} {
		t.Run("mode="+mode, func(t *testing.T) {
			t.Setenv(SigModeEnv, mode)
			pub := &capturePublisher{}
			h := optoutHandler(t, pub, nil)
			enc, _ := optoutToken(testOrgID, testCampaignID, testSubscriberID, testOfferID)
			for _, sig := range []string{"0000000000000000", "short", ""} {
				for _, m := range []string{http.MethodGet, http.MethodPost} {
					path := enc + "/" + sig
					req := httptest.NewRequest(m, "/track/optout/"+path, nil)
					rr := httptest.NewRecorder()
					h.Routes().ServeHTTP(rr, req)
					require.NotEqual(t, http.StatusOK, rr.Code, "sig=%q method=%s", sig, m)
				}
			}
			_, got := pub.last()
			require.False(t, got)
		})
	}
}

// A token signed for a different offer cannot be replayed with an edited offer.
func TestOfferOptout_TamperedOffer_Rejected(t *testing.T) {
	pub := &capturePublisher{}
	h := optoutHandler(t, pub, nil)
	_, sig := optoutToken(testOrgID, testCampaignID, testSubscriberID, testOfferID)
	tampered, _ := optoutToken(testOrgID, testCampaignID, testSubscriberID, uuid.NewString())
	rr := doOptout(h, http.MethodPost, tampered, sig, optoutHumanIP)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	_, got := pub.last()
	require.False(t, got)
}

func TestOfferOptout_KeylessProcess_Rejected(t *testing.T) {
	pub := &capturePublisher{}
	h := NewHandlerWithClassifier(pub, nil, nil)
	h.sigKeys = nil
	enc, sig := optoutToken(testOrgID, testCampaignID, testSubscriberID, testOfferID)
	rr := doOptout(h, http.MethodPost, enc, sig, optoutHumanIP)
	require.Equal(t, http.StatusBadRequest, rr.Code)
	_, got := pub.last()
	require.False(t, got)
}

func TestOfferOptout_BadShape_Rejected(t *testing.T) {
	pub := &capturePublisher{}
	h := optoutHandler(t, pub, nil)
	cases := [][]string{
		{testOrgID, testCampaignID, testSubscriberID},                                    // unsubscribe shape
		{testOrgID, testCampaignID, testSubscriberID, uuid.Nil.String()},                 // nil offer
		{testOrgID, testCampaignID, "not-a-uuid", testOfferID},                           // bad subscriber
		{testOrgID, testCampaignID, testSubscriberID, testOfferID, "https://evil.test/"}, // extra part
	}
	for _, c := range cases {
		enc, sig := optoutToken(c...)
		rr := doOptout(h, http.MethodPost, enc, sig, optoutHumanIP)
		require.Equal(t, http.StatusBadRequest, rr.Code, "%v", c)
	}
	_, got := pub.last()
	require.False(t, got)
}

// ---- consumer ---------------------------------------------------------------

type stubBloom struct {
	offer  string
	hashes []string
}

func (s *stubBloom) AddHashesToBloom(offerID string, h []string) bool {
	s.offer, s.hashes = offerID, h
	return true
}

func optoutEvent(ipClass string) TrackingEvent {
	return TrackingEvent{
		EventType: EventOfferOptout, OrgID: testOrgID, CampaignID: testCampaignID,
		SubscriberID: testSubscriberID, OfferID: testOfferID, IPAddress: optoutHumanIP,
		IPClass: ipClass, Timestamp: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
	}
}

func expectOptoutLookups(mock sqlmock.Sqlmock, email string, offerExists bool) {
	mock.ExpectQuery(`(?is)SELECT\s+email\s+FROM\s+mailing_subscribers`).
		WithArgs(uuid.MustParse(testSubscriberID)).
		WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow(email))
	mock.ExpectQuery(`(?is)SELECT\s+EXISTS\s*\(SELECT\s+1\s+FROM\s+mailing_offers`).
		WithArgs(uuid.MustParse(testOfferID)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(offerExists))
}

const testEmailMD5 = "b58996c504c5638798eb6b511e6f49af" // md5("user@example.com")

func TestConsumerOfferOptout_WritesSuppressionOutboxAndBloom(t *testing.T) {
	c, mock := newConsumer(t)
	b := &stubBloom{}
	c.SetOfferBloomAdder(b)
	expectOptoutLookups(mock, " User@Example.com ", true)
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_suppressions.*ON\s+CONFLICT\s*\(offer_id,\s*subscriber_id\)\s+DO\s+NOTHING`).
		WithArgs(uuid.MustParse(testOrgID), uuid.MustParse(testOfferID), uuid.MustParse(testSubscriberID),
			testEmailMD5, "advertiser_optout", "offer_optout_link").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_optout_outbox.*ON\s+CONFLICT\s*\(offer_id,\s*subscriber_id\)\s+DO\s+UPDATE`).
		WithArgs(uuid.MustParse(testOrgID), uuid.MustParse(testOfferID), uuid.MustParse(testSubscriberID),
			testEmailMD5, testCampaignID, optoutHumanIP, "", true, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	require.NoError(t, c.processEvent(context.Background(), optoutEvent("")))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, testOfferID, b.offer)
	require.Equal(t, []string{testEmailMD5}, b.hashes)
}

func TestConsumerOfferOptout_ScannerIsSuppressedButNotPushEligible(t *testing.T) {
	c, mock := newConsumer(t)
	expectOptoutLookups(mock, "user@example.com", true)
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_suppressions`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_optout_outbox`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), testEmailMD5, testCampaignID,
			optoutHumanIP, "scanner", false, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, c.processEvent(context.Background(), optoutEvent("scanner")))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Idempotent: a repeat opt-out runs the same conflict-guarded statements
// (DO NOTHING on the suppression; hits+1 on the outbox) and succeeds.
func TestConsumerOfferOptout_RepeatIsIdempotent(t *testing.T) {
	c, mock := newConsumer(t)
	for i := 0; i < 2; i++ {
		expectOptoutLookups(mock, "user@example.com", true)
		mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_suppressions.*DO\s+NOTHING`).WillReturnResult(sqlmock.NewResult(0, int64(1-i)))
		mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_optout_outbox.*hits\s*=\s*mailing_offer_optout_outbox\.hits\s*\+\s*1`).WillReturnResult(sqlmock.NewResult(0, 1))
		require.NoError(t, c.processEvent(context.Background(), optoutEvent("")))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

// Never a brand/global unsubscribe: no other table is written.
func TestConsumerOfferOptout_NeverWritesBrandOrSubscriberStatus(t *testing.T) {
	c, mock := newConsumer(t)
	sup := &stubBrandSuppressor{}
	c.SetBrandSuppressor(sup)
	expectOptoutLookups(mock, "user@example.com", true)
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_suppressions`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_optout_outbox`).WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, c.processEvent(context.Background(), optoutEvent("")))
	require.NoError(t, mock.ExpectationsWereMet()) // any extra statement would fail here
	require.Equal(t, 0, sup.calls)
}

func TestConsumerOfferOptout_UnknownSubscriberOrOfferDropped(t *testing.T) {
	c, mock := newConsumer(t)
	mock.ExpectQuery(`(?is)SELECT\s+email\s+FROM\s+mailing_subscribers`).WillReturnError(sql.ErrNoRows)
	require.NoError(t, c.processEvent(context.Background(), optoutEvent("")))

	expectOptoutLookups(mock, "user@example.com", false)
	require.NoError(t, c.processEvent(context.Background(), optoutEvent("")))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A DB failure returns the error so SQS redelivers the opt-out.
func TestConsumerOfferOptout_DBErrorIsRetried(t *testing.T) {
	c, mock := newConsumer(t)
	expectOptoutLookups(mock, "user@example.com", true)
	mock.ExpectExec(`(?is)INSERT\s+INTO\s+mailing_offer_suppressions`).WillReturnError(errors.New("conn reset"))
	require.Error(t, c.processEvent(context.Background(), optoutEvent("")))
	require.NoError(t, mock.ExpectationsWereMet())
}
