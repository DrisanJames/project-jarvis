package main

import (
	"os"
	"strings"
	"testing"
)

// Shutdown order (perf/pg-io-cuts-1201 review item 2): main must not return
// while the send worker pool is still stopping — its Stop drains the
// write-behind batchers (message_log, 'sent', last_mailed_at). Pinned on the
// source because main() cannot be driven from a test.
func TestShutdownWaitsForSendPathBeforeExit(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	at := func(s string) int {
		t.Helper()
		i := strings.Index(src, s)
		if i < 0 {
			t.Fatalf("main.go no longer contains %q", s)
		}
		return i
	}
	// Shutdown goroutine: consumers → workers (+ batcher drain) → signal.
	goStart := at("sendPathStopped = make(chan struct{})")
	consumer := goStart + strings.Index(src[goStart:], "trackingConsumer.Stop()")
	pool := goStart + strings.Index(src[goStart:], "sendWorkerPool.Stop()")
	closed := goStart + strings.Index(src[goStart:], "close(sendPathStopped)")
	if !(consumer > goStart && consumer < pool && pool < closed) {
		t.Fatalf("shutdown goroutine order wrong: consumer@%d pool@%d close@%d", consumer, pool, closed)
	}
	// main: waits for the send path, bounded, before draining engagement and exiting.
	wait := at("case <-sendPathStopped:")
	if engage := at("api.ShutdownSESEngagement()"); wait > engage {
		t.Fatal("main drains the SES engagement batcher before the send path has stopped")
	}
	if srv := at("server.Shutdown(shutdownCtx)"); wait > srv {
		t.Fatal("main shuts the server down before the send path has stopped")
	}
	if !strings.Contains(src[wait:wait+300], "time.After(85 * time.Second)") {
		t.Fatal("the send-path wait must stay bounded (85 s, inside the 120 s ECS stopTimeout)")
	}
}
