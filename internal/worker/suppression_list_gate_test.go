package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// Default: the worker never schedules a run and issues no SQL.
func TestSuppressionListWorker_DisabledByDefault(t *testing.T) {
	t.Setenv("SUPPRESSION_LIST_WORKER_ENABLED", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	buf := captureCleanupLog(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	NewSuppressionListWorker(db, time.Hour).Start(ctx)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	if !strings.Contains(buf.String(), "[suppression-list] disabled") {
		t.Fatalf("missing disabled line:\n%s", buf.String())
	}
}

// Negative control: with the flag set, Start schedules the run loop as before
// (no "disabled" line; the goroutine stops cleanly on ctx cancel before its
// 90 s start delay issues any SQL).
func TestSuppressionListWorker_FlagRestoresRunLoop(t *testing.T) {
	t.Setenv("SUPPRESSION_LIST_WORKER_ENABLED", "1")
	if !suppressionListWorkerEnabled() {
		t.Fatal("flag not honoured")
	}
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	buf := captureCleanupLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	NewSuppressionListWorker(db, time.Hour).Start(ctx)
	cancel()
	if strings.Contains(buf.String(), "disabled") {
		t.Fatalf("flag set but worker reported disabled:\n%s", buf.String())
	}
}
