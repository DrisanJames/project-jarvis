package worker

// partner_deferred_sweeper.go — picks up partner batches whose S3 object landed
// but whose partner_inbound_batches row did not (audit 2026-12-01 defect 1).
//
// The doors (persistPartnerBatch) write deferred/<batch_id>.json when the
// index INSERT fails; the slicer only reads the table, so without this sweeper
// such a batch is never read. Every PARTNER_DEFERRED_SWEEP_EVERY (default 5m)
// the sweeper lists that one prefix and, per marker:
//
//	mode report (DEFAULT) — count + age only, never writes. /health shows the
//	                        count and the oldest age; the alert fires.
//	mode on               — confirm the batch object still exists, INSERT the
//	                        row with dataingest.InsertPartnerBatchSQL (ON
//	                        CONFLICT (id) DO NOTHING), then delete the marker.
//	                        The slicer then slices it like any other batch.
//	mode off              — not started.
//
// Env PARTNER_DEFERRED_SWEEP=off|report|on (default report — new automation
// lands switched off; flip to on to index). An alert (Slack, Ingest scope)
// fires when the oldest marker is older than PARTNER_DEFERRED_ALERT_AFTER
// (default 1h = 12 sweep cycles: in mode on a marker that old means indexing
// is failing; in mode report it means a stranded batch exists at all), at most
// once per PARTNER_DEFERRED_ALERT_EVERY (default 6h) while the condition holds.
//
// Re-run safety: two server tasks may sweep the same marker. The INSERT is ON
// CONFLICT DO NOTHING and S3 DeleteObject of a missing key succeeds, so the
// worst case is one redundant no-op insert. A marker whose row insert fails
// stays and is retried next cycle; one whose batch object is gone stays and is
// counted as missing_object (alerted, never inserted — a row pointing at a
// missing object would fail in the slicer instead).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/ignite/sparkpost-monitor/internal/dataingest"
	"github.com/ignite/sparkpost-monitor/internal/notify"
)

// Sweep modes.
const (
	DeferredSweepOff    = "off"
	DeferredSweepReport = "report"
	DeferredSweepOn     = "on"
)

// deferredSweepMaxPerCycle bounds one cycle's work (and S3 GETs).
const deferredSweepMaxPerCycle = 1000

// DeferredObject is one marker as listed.
type DeferredObject struct {
	Key          string
	LastModified time.Time
}

// DeferredStore is the S3 surface the sweeper needs (an interface so tests run
// without S3).
type DeferredStore interface {
	ListDeferred(ctx context.Context, max int) ([]DeferredObject, bool, error)
	GetDeferred(ctx context.Context, key string) ([]byte, error)
	DeleteDeferred(ctx context.Context, key string) error
	ObjectExists(ctx context.Context, bucket, key string) (bool, error)
}

// DeferredExecer is the DB surface (*sql.DB / *sql.Tx satisfy it).
type DeferredExecer interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

// DeferredSweepStatus is the /health block.
type DeferredSweepStatus struct {
	Mode            string     `json:"mode"`
	Pending         int        `json:"pending"`          // markers present after the last sweep
	PendingCapped   bool       `json:"pending_capped"`   // list hit the per-cycle cap; pending is a floor
	OldestAgeHours  float64    `json:"oldest_age_hours"` // 0 when none
	OldestAt        *time.Time `json:"oldest_at,omitempty"`
	PendingRecords  int        `json:"pending_records"` // record_count summed over markers read this cycle
	IndexedTotal    int64      `json:"indexed_total"`   // rows inserted by this task since boot
	MissingObject   int        `json:"missing_object"`  // markers whose batch object is gone
	FailedLastCycle int        `json:"failed_last_cycle"`
	LastError       string     `json:"last_error,omitempty"`
	LastSweepAt     *time.Time `json:"last_sweep_at,omitempty"` // null = no sweep has completed yet: NOT healthy, unmeasured
	AlertAfterHours float64    `json:"alert_after_hours"`
	Alerting        bool       `json:"alerting"`
}

var (
	deferredStatusMu sync.RWMutex
	deferredStatus   = DeferredSweepStatus{Mode: DeferredSweepOff}
)

// CurrentDeferredBatchStatus is read lock-free-ish by /health (no DB, no S3).
func CurrentDeferredBatchStatus() DeferredSweepStatus {
	deferredStatusMu.RLock()
	defer deferredStatusMu.RUnlock()
	return deferredStatus
}

func setDeferredStatus(s DeferredSweepStatus) {
	deferredStatusMu.Lock()
	deferredStatus = s
	deferredStatusMu.Unlock()
}

// DeferredSweepMode reads PARTNER_DEFERRED_SWEEP (default report).
func DeferredSweepMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case DeferredSweepOff, "0", "false":
		return DeferredSweepOff
	case DeferredSweepOn, "1", "true":
		return DeferredSweepOn
	default:
		return DeferredSweepReport
	}
}

// PartnerDeferredSweeper indexes deferred partner batches.
type PartnerDeferredSweeper struct {
	db         DeferredExecer
	store      DeferredStore
	mode       string
	every      time.Duration
	alertAfter time.Duration
	alertEvery time.Duration
	notifier   notify.Notifier
	now        func() time.Time

	indexedTotal int64
	lastAlertAt  time.Time

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewPartnerDeferredSweeper builds the sweeper from env. notifier may be nil
// (alerts are then only logged).
func NewPartnerDeferredSweeper(db DeferredExecer, store DeferredStore, n notify.Notifier) *PartnerDeferredSweeper {
	ctx, cancel := context.WithCancel(context.Background())
	return &PartnerDeferredSweeper{
		db:         db,
		store:      store,
		mode:       DeferredSweepMode(os.Getenv("PARTNER_DEFERRED_SWEEP")),
		every:      envDuration("PARTNER_DEFERRED_SWEEP_EVERY", 5*time.Minute),
		alertAfter: envDuration("PARTNER_DEFERRED_ALERT_AFTER", time.Hour),
		alertEvery: envDuration("PARTNER_DEFERRED_ALERT_EVERY", 6*time.Hour),
		notifier:   n,
		now:        func() time.Time { return time.Now().UTC() },
		ctx:        ctx,
		cancel:     cancel,
	}
}

func envDuration(name string, def time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		log.Printf("[PartnerDeferredSweeper] ignoring %s=%q (want a Go duration > 0)", name, v)
	}
	return def
}

// Mode is the effective mode.
func (s *PartnerDeferredSweeper) Mode() string { return s.mode }

// Start runs the loop unless the mode is off.
func (s *PartnerDeferredSweeper) Start() {
	s.startOnce.Do(func() {
		setDeferredStatus(DeferredSweepStatus{Mode: s.mode, AlertAfterHours: s.alertAfter.Hours()})
		if s.mode == DeferredSweepOff {
			log.Printf("[PartnerDeferredSweeper] mode off — not started (PARTNER_DEFERRED_SWEEP)")
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			// First sweep shortly after boot, then on the interval.
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			t := time.NewTicker(s.every)
			defer t.Stop()
			for {
				s.SweepOnce(s.ctx)
				select {
				case <-s.ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
		log.Printf("[PartnerDeferredSweeper] started — mode=%s every=%s alert_after=%s", s.mode, s.every, s.alertAfter)
	})
}

// Stop cancels the loop and waits for it.
func (s *PartnerDeferredSweeper) Stop() {
	s.stopOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
	})
}

// SweepOnce runs one cycle and publishes the status. Returns the status.
func (s *PartnerDeferredSweeper) SweepOnce(ctx context.Context) DeferredSweepStatus {
	now := s.now()
	st := DeferredSweepStatus{Mode: s.mode, AlertAfterHours: s.alertAfter.Hours()}
	objs, capped, err := s.store.ListDeferred(ctx, deferredSweepMaxPerCycle)
	if err != nil {
		st.LastError = "list: " + err.Error()
		prev := CurrentDeferredBatchStatus()
		st.Pending, st.OldestAgeHours, st.OldestAt, st.IndexedTotal = prev.Pending, prev.OldestAgeHours, prev.OldestAt, s.indexedTotal
		st.LastSweepAt = prev.LastSweepAt
		setDeferredStatus(st)
		log.Printf("[PartnerDeferredSweeper] list failed: %v", err)
		return st
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].LastModified.Before(objs[j].LastModified) })

	var remaining []DeferredObject
	for _, o := range objs {
		if ctx.Err() != nil {
			remaining = append(remaining, o)
			continue
		}
		body, gErr := s.store.GetDeferred(ctx, o.Key)
		if gErr != nil {
			st.FailedLastCycle++
			st.LastError = "get " + o.Key + ": " + gErr.Error()
			remaining = append(remaining, o)
			continue
		}
		var m dataingest.DeferredBatch
		if uErr := json.Unmarshal(body, &m); uErr != nil {
			st.FailedLastCycle++
			st.LastError = "decode " + o.Key + ": " + uErr.Error()
			remaining = append(remaining, o)
			continue
		}
		if vErr := m.Validate(); vErr != nil {
			st.FailedLastCycle++
			st.LastError = o.Key + ": " + vErr.Error()
			remaining = append(remaining, o)
			continue
		}
		st.PendingRecords += m.RecordCount
		if s.mode != DeferredSweepOn {
			remaining = append(remaining, o)
			continue
		}
		if done := s.indexOne(ctx, o, m, &st); !done {
			remaining = append(remaining, o)
		} else {
			st.PendingRecords -= m.RecordCount
		}
	}

	st.Pending = len(remaining)
	st.PendingCapped = capped
	if len(remaining) > 0 {
		oldest := remaining[0].LastModified
		for _, o := range remaining[1:] {
			if o.LastModified.Before(oldest) {
				oldest = o.LastModified
			}
		}
		oa := oldest.UTC()
		st.OldestAt = &oa
		st.OldestAgeHours = roundHours(now.Sub(oldest))
	}
	st.IndexedTotal = s.indexedTotal
	at := now
	st.LastSweepAt = &at
	st.Alerting = len(remaining) > 0 && now.Sub(*st.OldestAt) >= s.alertAfter
	setDeferredStatus(st)

	if len(objs) > 0 || st.FailedLastCycle > 0 {
		log.Printf("[PartnerDeferredSweeper] mode=%s markers=%d indexed_this_cycle=%d pending=%d pending_records=%d missing_object=%d failed=%d oldest_age_h=%.1f",
			s.mode, len(objs), len(objs)-len(remaining), st.Pending, st.PendingRecords, st.MissingObject, st.FailedLastCycle, st.OldestAgeHours)
	}
	if st.Alerting {
		s.maybeAlert(st, now)
	}
	return st
}

// indexOne inserts one marker's row and deletes the marker. true = done.
func (s *PartnerDeferredSweeper) indexOne(ctx context.Context, o DeferredObject, m dataingest.DeferredBatch, st *DeferredSweepStatus) bool {
	bucket := m.S3Bucket
	exists, hErr := s.store.ObjectExists(ctx, bucket, m.S3Key)
	if hErr != nil {
		st.FailedLastCycle++
		st.LastError = "head " + m.S3Key + ": " + hErr.Error()
		return false
	}
	if !exists {
		st.MissingObject++
		st.LastError = "batch object missing for " + o.Key
		return false
	}
	if _, err := s.db.ExecContext(ctx, dataingest.InsertPartnerBatchSQL,
		m.BatchID, m.DatasetID, m.PartnerID, bucket, m.S3Key, m.RecordCount,
		m.ReceivedAt, m.MetadataJSON(), m.SupplyClass, m.SourcePath,
	); err != nil {
		st.FailedLastCycle++
		st.LastError = "insert " + m.BatchID + ": " + err.Error()
		return false
	}
	s.indexedTotal++
	if err := s.store.DeleteDeferred(ctx, o.Key); err != nil {
		// The row exists now (ON CONFLICT keeps the next attempt a no-op);
		// the marker is retried and deleted next cycle.
		st.FailedLastCycle++
		st.LastError = "delete " + o.Key + ": " + err.Error()
		return false
	}
	return true
}

func (s *PartnerDeferredSweeper) maybeAlert(st DeferredSweepStatus, now time.Time) {
	if !s.lastAlertAt.IsZero() && now.Sub(s.lastAlertAt) < s.alertEvery {
		return
	}
	s.lastAlertAt = now
	headline := fmt.Sprintf("Partner batches stranded · %d", st.Pending)
	body := fmt.Sprintf("Oldest: %.1f h (since %s)\nRecords: %d · mode: %s\nMissing object: %d · failed last cycle: %d\nNext: PARTNER_DEFERRED_SWEEP=on indexes them (see /health partner_ingest_deferred)",
		st.OldestAgeHours, st.OldestAt.Format(time.RFC3339), st.PendingRecords, st.Mode, st.MissingObject, st.FailedLastCycle)
	log.Printf("[PartnerDeferredSweeper] ALERT %s — %s", headline, strings.ReplaceAll(body, "\n", " · "))
	if s.notifier == nil {
		return
	}
	if err := notify.Deliver(s.notifier, notify.Message{Tier: notify.TierAlert, Scope: notify.ScopeIngest, Headline: headline, Body: body}); err != nil {
		log.Printf("[PartnerDeferredSweeper] alert delivery failed: %v", err)
	}
}

func roundHours(d time.Duration) float64 {
	return float64(int64(d.Hours()*10+0.5)) / 10
}

// ---------------------------------------------------------------- S3 + DB adapters

// S3DeferredStore lists/reads/deletes markers in the partner-ingest bucket.
type S3DeferredStore struct {
	Client *s3.Client
	Bucket string
}

func (s S3DeferredStore) ListDeferred(ctx context.Context, max int) ([]DeferredObject, bool, error) {
	var out []DeferredObject
	p := s3.NewListObjectsV2Paginator(s.Client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.Bucket),
		Prefix: aws.String(dataingest.DeferredPrefix),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return out, false, err
		}
		for _, o := range page.Contents {
			k := aws.ToString(o.Key)
			if !strings.HasSuffix(k, ".json") {
				continue
			}
			if len(out) >= max {
				return out, true, nil
			}
			out = append(out, DeferredObject{Key: k, LastModified: aws.ToTime(o.LastModified)})
		}
	}
	return out, false, nil
}

func (s S3DeferredStore) GetDeferred(ctx context.Context, key string) ([]byte, error) {
	o, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer o.Body.Close()
	return io.ReadAll(io.LimitReader(o.Body, 1<<20))
}

func (s S3DeferredStore) DeleteDeferred(ctx context.Context, key string) error {
	_, err := s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	return err
}

func (s S3DeferredStore) ObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if bucket == "" {
		bucket = s.Bucket
	}
	_, err := s.Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err == nil {
		return true, nil
	}
	msg := err.Error()
	if strings.Contains(msg, "NotFound") || strings.Contains(msg, "StatusCode: 404") {
		return false, nil
	}
	return false, err
}
