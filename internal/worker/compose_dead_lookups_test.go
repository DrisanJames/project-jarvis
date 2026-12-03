package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
)

const (
	offerCreativeLookupRe = `^SELECT html_content FROM mailing_offer_creatives WHERE id=\$1$`
	offerSubjectLookupRe  = `^SELECT subject_line FROM mailing_offer_subject_lines WHERE id=\$1$`
)

func deadLookupItem() QueueItem {
	it := composeTestItem(composeTestHTML)
	it.CreativeID = uuid.MustParse("44444444-4444-4444-4444-444444444444")
	it.SubjectLineID = uuid.MustParse("55555555-5555-5555-5555-555555555555")
	return it
}

// Negative control (flag unset): both lookups are issued with their original
// SQL, and a hit still overrides body + subject exactly as before.
func TestComposeMessage_OfferOverrideLookups_DefaultIssued(t *testing.T) {
	t.Setenv("SEND_SKIP_DEAD_OFFER_LOOKUPS", "")
	p, mock := newComposeTestPool(t, true)
	it := deadLookupItem()
	mock.ExpectQuery(offerCreativeLookupRe).WithArgs(it.CreativeID).
		WillReturnRows(sqlmock.NewRows([]string{"html_content"}).AddRow("<html><body>OFFER BODY</body></html>"))
	mock.ExpectQuery(offerSubjectLookupRe).WithArgs(it.SubjectLineID).
		WillReturnRows(sqlmock.NewRows([]string{"subject_line"}).AddRow("Offer subject"))

	msg, cf := p.composeMessage(context.Background(), it)
	if cf != nil {
		t.Fatalf("compose failure: %s: %v", cf.field, cf.err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("lookups not issued with the flag unset: %v", err)
	}
	if !strings.Contains(msg.HTMLContent, "OFFER BODY") {
		t.Errorf("creative override not applied with flag unset")
	}
	if msg.Subject != "Offer subject" {
		t.Errorf("subject = %q, want override", msg.Subject)
	}
}

// Flag on: neither lookup is issued (the expectations stay unmet) and the
// queue row's own body/subject ship — which is what happens today, since the
// lookups return 0 rows on every call.
func TestComposeMessage_OfferOverrideLookups_SkippedWhenFlagOn(t *testing.T) {
	t.Setenv("SEND_SKIP_DEAD_OFFER_LOOKUPS", "1")
	p, mock := newComposeTestPool(t, true)
	it := deadLookupItem()
	mock.ExpectQuery(offerCreativeLookupRe).
		WillReturnRows(sqlmock.NewRows([]string{"html_content"}).AddRow("<html><body>OFFER BODY</body></html>"))

	msg, cf := p.composeMessage(context.Background(), it)
	if cf != nil {
		t.Fatalf("compose failure: %s: %v", cf.field, cf.err)
	}
	if err := mock.ExpectationsWereMet(); err == nil {
		t.Fatalf("offer creative lookup was issued with SEND_SKIP_DEAD_OFFER_LOOKUPS=1")
	}
	if strings.Contains(msg.HTMLContent, "OFFER BODY") {
		t.Errorf("override applied although lookups are skipped")
	}
	if msg.Subject != "Hello Drisan" {
		t.Errorf("subject = %q, want the queue row's rendered subject", msg.Subject)
	}
}
