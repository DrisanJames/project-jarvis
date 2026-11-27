package worker

// PartnerSlicer drains the partner_inbound_batches FIFO, streams the S3
// NDJSON for each batch in slice-sized chunks, applies global-suppression
// dropping, and inserts survivors into partner_clean_queue with status
// 'pending_eo' so the validator worker can pick them up.
//
// Key design rules (per plan + sending-throttle.mdc):
//   1. FIFO at the BATCH boundary — oldest received_at first.
//   2. Pointer-based offset so a crashed slicer resumes where it left off.
//   3. Emergency-stop respected at the SLICE boundary, never mid-slice.
//   4. Partner sourcing — never reach into mailing_subscribers here. We
//      only populate partner_clean_queue. The drip orchestrator promotes
//      survivors to subscribers at wave-creation time.

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lib/pq"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"github.com/ignite/sparkpost-monitor/internal/dataingest"
	"github.com/ignite/sparkpost-monitor/internal/engine"
	"github.com/ignite/sparkpost-monitor/internal/pkg/isp"
)

// batchLeaseTTL is how long a claimed batch stays off-limits to other workers.
// A worker renews it on every slice, so this bounds how long an ABANDONED
// batch (crashed or hung worker) waits before another worker recovers it —
// not how long a batch may legitimately take.
const batchLeaseTTL = "15 minutes"

// SuppressionHub is the minimal interface PartnerSlicer needs from the
// engine.GlobalSuppressionHub. Pulled out so the worker is unit-testable
// without spinning up the real hub.
type SuppressionHub interface {
	IsSuppressed(email string) bool
	IsSuppressedByHash(md5Hash string) bool
}

// PartnerSlicerConfig knobs.
type PartnerSlicerConfig struct {
	SliceSize    int           // records per slice (default 1000)
	PollInterval time.Duration // how often to look for new batches (default 30s)
	Concurrency  int           // batches processed concurrently (default 1)
	S3Region     string
}

// PartnerSlicer drains S3 partner batches into partner_clean_queue.
type PartnerSlicer struct {
	db       *sql.DB
	s3Client *s3.Client
	bucket   string
	hub      SuppressionHub
	cfg      PartnerSlicerConfig

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	startOnce sync.Once
	stopOnce  sync.Once
}

// NewPartnerSlicer constructs the worker. db, s3Client, and hub must be
// non-nil. Pass an explicit cfg or zero-values to take defaults.
func NewPartnerSlicer(db *sql.DB, s3Client *s3.Client, bucket string, hub SuppressionHub, cfg PartnerSlicerConfig) *PartnerSlicer {
	if cfg.SliceSize <= 0 {
		cfg.SliceSize = 1000
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &PartnerSlicer{
		db:       db,
		s3Client: s3Client,
		bucket:   bucket,
		hub:      hub,
		cfg:      cfg,
		ctx:      ctx,
		cancel:   cancel,
	}
}

// SetSuppressionHub attaches the global-suppression hub. Call it BEFORE Start:
// the hub is read by every slicing worker without a lock. It exists because
// server.GlobalHub is constructed inside SetMailingDB, which runs in a goroutine
// and finishes ~100 s after the slicer is constructed — capturing the hub at
// construction saw nil on EVERY boot (2026-10-28: "GlobalHub not yet ready —
// slicer will operate without suppression check" on all five boots of the day;
// a 153,463-row Attribits file landed with 0 drops while ~10% was globally
// suppressed). Same class as the 2026-08-21 unsubscribe outage.
func (ps *PartnerSlicer) SetSuppressionHub(h SuppressionHub) {
	ps.hub = h
}

// HasSuppressionHub reports whether a hub is attached (boot wiring check).
func (ps *PartnerSlicer) HasSuppressionHub() bool {
	return ps.hub != nil
}

func (ps *PartnerSlicer) Start() {
	ps.startOnce.Do(func() {
		// Start cfg.Concurrency workers. Cost is per BATCH (one S3 GetObject
		// plus a claim/complete transaction), and partners may post a single
		// record per call, so throughput is bound by API-call count rather
		// than data volume — one worker cannot keep up with a real-time feed.
		// Workers claim disjoint rows via SKIP LOCKED and hold a renewed lease
		// (batchLeaseTTL) for the duration of processing.
		for i := 0; i < ps.cfg.Concurrency; i++ {
			ps.wg.Add(1)
			go func(worker int) {
				// Stagger so N workers don't hit S3/PG in lockstep on boot.
				select {
				case <-ps.ctx.Done():
					ps.wg.Done()
					return
				case <-time.After(time.Duration(worker) * 250 * time.Millisecond):
				}
				ps.run()
			}(i)
		}
		log.Printf("[PartnerSlicer] started — slice_size=%d poll_interval=%s workers=%d",
			ps.cfg.SliceSize, ps.cfg.PollInterval, ps.cfg.Concurrency)
	})
}

func (ps *PartnerSlicer) Stop() {
	ps.stopOnce.Do(func() {
		ps.cancel()
		ps.wg.Wait()
		log.Println("[PartnerSlicer] stopped")
	})
}

func (ps *PartnerSlicer) run() {
	defer ps.wg.Done()
	t := time.NewTicker(ps.cfg.PollInterval)
	defer t.Stop()

	// Try once on boot so an existing backlog isn't blocked behind the first tick.
	ps.processOnce()
	for {
		select {
		case <-ps.ctx.Done():
			return
		case <-t.C:
			ps.processOnce()
		}
	}
}

// processOnce claims the next FIFO batch (skipping emergency-stopped ones)
// and runs slices until the batch is fully drained or interrupted.
func (ps *PartnerSlicer) processOnce() {
	for {
		if ps.ctx.Err() != nil {
			return
		}
		batch, err := ps.claimNextBatch(ps.ctx)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				log.Printf("[PartnerSlicer] claim_next_batch: %v", err)
			}
			return
		}
		if batch == nil {
			return
		}
		if err := ps.processBatch(ps.ctx, batch); err != nil {
			log.Printf("[PartnerSlicer] batch %s: %v", batch.id, err)
			// Mark batch in-error but recoverable on next tick.
			ps.markBatchError(batch.id, err.Error())
		}
	}
}

type partnerBatch struct {
	id          string
	datasetID   string
	partnerID   string
	vertical    string
	s3Bucket    string
	s3Key       string
	recordCount int
	nextOffset  int
	// landingStatus is the door's DECLARED partner_clean_queue status for this
	// batch's rows (ingest_metadata.landing_status: held | pending_eo | ready).
	// Empty = the table default (pending_eo). This is what makes the static
	// upload door's "held" declaration real: before it, an operator drop
	// declared held still landed pending_eo and walked straight into EO.
	landingStatus string
	// supplyClass / sourcePath are the dashboard classification stamped on the
	// batch row at the door (REQ 2026-09-20). Empty on pre-REQ rows, which is
	// why every read of them falls back to the source path's implied class.
	supplyClass string
	sourcePath  string
}

// pcqLandingStatuses is the CLOSED set of declared landing statuses the slicer
// will write. Anything else (including a typo in a declaration) falls through
// to the column default rather than inventing a status the router cannot read.
var pcqLandingStatuses = map[string]bool{
	"held": true, "ready": true, "pending_eo": true,
}

// landingStatusFor returns the status column value to write for this batch, or
// "" when the INSERT must omit the column entirely and let the default apply.
func landingStatusFor(b *partnerBatch) string {
	if b == nil {
		return ""
	}
	s := strings.ToLower(strings.TrimSpace(b.landingStatus))
	if pcqLandingStatuses[s] {
		return s
	}
	return ""
}

// ingestSupplyClass is the supply class to stamp on this batch's data-ingest
// events: the batch row's own stamp when the door wrote one, else the class
// implied by its source path, else dynamic (the partner API door, which is
// where every unstamped batch came from).
func (b *partnerBatch) ingestSupplyClass() string {
	if c := strings.TrimSpace(b.supplyClass); dataingest.ValidSupplyClass(c) {
		return c
	}
	if c := dataingest.SupplyClassFor(b.sourcePath); c != "" {
		return c
	}
	return dataingest.SupplyClassFor(dataingest.SourcePartnerAPI)
}

// claimNextBatch takes the next eligible batch — express datasets first, then
// oldest received_at — and atomically flips it to 'slicing' under a lease, so
// concurrent workers never process the same batch. Returns nil when no batch
// is eligible.
func (ps *PartnerSlicer) claimNextBatch(ctx context.Context) (*partnerBatch, error) {
	tx, err := ps.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Express datasets are claimed ahead of bulk intake so a record that must
	// mail on arrival is not queued behind unrelated backlog. Ordering only:
	// nothing is skipped, and non-express batches keep their received_at FIFO
	// order relative to each other.
	//
	// A 'slicing' row is claimable only once its LEASE has expired. The row
	// lock taken here is released when this short transaction commits — long
	// before the S3 fetch and insert work finishes — so with more than one
	// worker, matching 'slicing' unconditionally would let a second worker
	// claim a batch the first is still actively processing, racing its
	// next_record_offset writes. The lease keeps crash recovery (a worker that
	// dies stops renewing, and the batch is picked up after the timeout)
	// without allowing concurrent processing of the same batch.
	row := tx.QueryRowContext(ctx, `
		SELECT b.id, b.dataset_id, b.partner_id, d.vertical,
		       b.s3_bucket, b.s3_key, b.record_count, b.next_record_offset,
		       COALESCE(b.ingest_metadata->>'landing_status',''),
		       COALESCE(b.supply_class,''), COALESCE(b.source_path,'')
		FROM partner_inbound_batches b
		JOIN partner_datasets d ON d.id = b.dataset_id
		WHERE b.emergency_stopped = false
		  AND (
		        b.status = 'received'
		     OR (b.status = 'slicing'
		         AND COALESCE(b.slicing_started_at, 'epoch'::timestamptz) < NOW() - $1::interval)
		      )
		  AND d.intake_paused = false
		  AND d.status = 'active'
		ORDER BY COALESCE(d.express_dispatch, false) DESC, b.received_at ASC
		FOR UPDATE OF b SKIP LOCKED
		LIMIT 1
	`, batchLeaseTTL)
	var b partnerBatch
	if err := row.Scan(&b.id, &b.datasetID, &b.partnerID, &b.vertical,
		&b.s3Bucket, &b.s3Key, &b.recordCount, &b.nextOffset,
		&b.landingStatus, &b.supplyClass, &b.sourcePath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	// NOW(), not COALESCE(slicing_started_at, NOW()): this column is the lease
	// clock. Preserving the first-claim time would leave a stale-recovered
	// batch permanently past its lease, so every worker would consider it
	// claimable and the guard above would protect nothing.
	if _, err := tx.ExecContext(ctx, `
		UPDATE partner_inbound_batches
		SET status = 'slicing',
		    slicing_started_at = NOW()
		WHERE id = $1
	`, b.id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &b, nil
}

// processBatch streams the S3 NDJSON, skipping the first nextOffset records,
// processing in slice-sized chunks. After each chunk we update next_record_offset
// and check ctx + emergency-stopped so a Stop() or operator pause is respected
// at the slice boundary (per sending-throttle.mdc).
func (ps *PartnerSlicer) processBatch(ctx context.Context, b *partnerBatch) error {
	out, err := ps.s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(b.s3Bucket),
		Key:    aws.String(b.s3Key),
	})
	if err != nil {
		return fmt.Errorf("s3 GetObject %s/%s: %w", b.s3Bucket, b.s3Key, err)
	}
	defer out.Body.Close()

	gzr, err := gzipReaderFromS3(out.Body)
	if err != nil {
		return fmt.Errorf("gzip reader: %w", err)
	}
	defer gzr.Close()

	scanner := bufio.NewScanner(gzr)
	scanner.Buffer(make([]byte, 256*1024), 1024*1024)

	// Skip records we've already processed (resume after crash).
	for i := 0; i < b.nextOffset; i++ {
		if !scanner.Scan() {
			break
		}
	}

	totalSliced := 0
	totalSurvived := 0
	totalGlobalDropped := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Re-check emergency stop at every slice boundary so the operator's
		// pause is felt within at most slice_size records.
		if paused, _ := ps.isDatasetPaused(ctx, b.datasetID); paused {
			log.Printf("[PartnerSlicer] dataset %s paused mid-batch %s — leaving for next cycle", b.datasetID, b.id)
			return nil
		}

		records, sliceCount := ps.readSlice(scanner, ps.cfg.SliceSize)
		if sliceCount == 0 {
			break
		}

		survivors, dropped := ps.classifyAndFilter(records)
		totalGlobalDropped += dropped

		if len(survivors) > 0 {
			written, err := ps.bulkInsertSurvivors(ctx, b, survivors)
			if err != nil {
				return fmt.Errorf("bulk insert: %w", err)
			}
			// ONE aggregate event per slice, after the INSERT returned (the
			// statement is autocommit — there is no transaction to outlive).
			// Dark-safe: a no-op with the flag off or the bus unwired.
			ps.emitSliceEvent(ctx, b, dataingest.TransitionLanded, written)
		}
		// Always record dropped records so operators can audit the gap
		// between recordCount and ready_total.
		if dropped > 0 {
			// These rows land 'suppressed_global' — a verdict, not a landing.
			ps.emitSliceEvent(ctx, b, dataingest.TransitionVerdictSuppressed,
				ps.bulkInsertSuppressed(ctx, b, records, survivors))
		}

		totalSliced += sliceCount
		totalSurvived += len(survivors)
		// Renew the lease with each slice. A 50k-record batch can legitimately
		// run longer than batchLeaseTTL; without renewal another worker would
		// treat it as abandoned and process it concurrently. Progress itself is
		// the liveness signal, so a worker that hangs or dies stops renewing and
		// the batch is correctly recovered.
		newOffset := b.nextOffset + totalSliced
		if _, err := ps.db.ExecContext(ctx, `
			UPDATE partner_inbound_batches
			SET next_record_offset = $1,
			    slicing_started_at = NOW()
			WHERE id = $2
		`, newOffset, b.id); err != nil {
			return fmt.Errorf("update offset: %w", err)
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		return fmt.Errorf("scan: %w", scanErr)
	}

	finalOffset := b.nextOffset + totalSliced
	_, _ = ps.db.ExecContext(ctx, `
		UPDATE partner_inbound_batches
		SET status = 'slicing_complete',
		    slicing_completed_at = NOW(),
		    next_record_offset = $1
		WHERE id = $2
	`, finalOffset, b.id)
	log.Printf("[PartnerSlicer] batch %s done — sliced=%d survived=%d global_dropped=%d", b.id, totalSliced, totalSurvived, totalGlobalDropped)
	return nil
}

// readSlice pulls up to sliceSize records from the scanner. Returns the
// parsed records plus the count actually read (so the caller can detect EOF).
func (ps *PartnerSlicer) readSlice(scanner *bufio.Scanner, sliceSize int) ([]partnerRawRecord, int) {
	out := make([]partnerRawRecord, 0, sliceSize)
	count := 0
	for count < sliceSize && scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec partnerRawRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			count++
			continue
		}
		rec.Email = strings.ToLower(strings.TrimSpace(rec.Email))
		if rec.Email == "" || !strings.Contains(rec.Email, "@") {
			count++
			continue
		}
		rec.MD5 = md5HashLower(rec.Email)
		domain := domainOf(rec.Email)
		rec.ISPFamily = isp.GroupFromDomain(domain)
		out = append(out, rec)
		count++
	}
	return out, count
}

// extraMetadataJSON builds the partner_clean_queue.extra_metadata payload.
//
// THIRD and final place a partner field can be destroyed on this path. It is a
// hand-written field list, NOT a marshal of partnerRawRecord — so adding a
// struct field does NOTHING unless it is also named here. That is exactly how
// `city` survived two consecutive fixes (the api door, then partnerRawRecord)
// and still arrived empty across three live sends: door -> struct -> THIS
// FUNCTION, and only the first two were extended (2026-08-10).
//
// Extracted from bulkInsertSurvivors so a test can bind to the REAL field list.
// Inline, the only way to test it was to copy the map into the test, which
// yields a test that passes even when production drops a field.
func extraMetadataJSON(rec partnerRawRecord) []byte {
	out, _ := json.Marshal(map[string]interface{}{
		"first_name":  rec.FirstName,
		"last_name":   rec.LastName,
		"city":        rec.City,
		"zip":         rec.Zip,
		"state":       rec.State,
		"address_1":   rec.Address1,
		"ip_address":  rec.IPAddress,
		"opt_in_date": rec.OptInDate,
		"signup_url":  rec.SignupURL,
		"signup_date": rec.SignupAt,
		"source":      rec.Source,
		"metadata":    rec.Metadata,
	})
	return out
}

// partnerRawRecord is the SECOND closed struct on the ingest path, and it has
// the same destroy-on-omission property as api.ingestRecord: the S3 NDJSON is
// decoded into this and re-marshaled into partner_clean_queue.extra_metadata,
// so a field missing here is dropped even when the door preserved it.
//
// 2026-08-10: the door was fixed to keep `city`, and city STILL vanished —
// because this struct had no City field. Both structs must be extended
// together; fixing one and testing the other's output looks like the fix
// failed. Keep the field list in lockstep with api.ingestRecord.
type partnerRawRecord struct {
	Email     string                 `json:"email"`
	FirstName string                 `json:"first_name,omitempty"`
	LastName  string                 `json:"last_name,omitempty"`
	City      string                 `json:"city,omitempty"`
	Zip       string                 `json:"zip,omitempty"`
	State     string                 `json:"state,omitempty"`
	Address1  string                 `json:"address_1,omitempty"`
	IPAddress string                 `json:"ip_address,omitempty"`
	OptInDate string                 `json:"opt_in_date,omitempty"`
	SignupURL string                 `json:"signup_url,omitempty"`
	SignupAt  string                 `json:"signup_date,omitempty"`
	Source    string                 `json:"source,omitempty"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
	MD5       string                 `json:"-"`
	ISPFamily string                 `json:"-"`
}

// classifyAndFilter splits records into survivors and globally-suppressed.
// Returns (survivors, dropped_count).
func (ps *PartnerSlicer) classifyAndFilter(records []partnerRawRecord) ([]partnerRawRecord, int) {
	if ps.hub == nil {
		return records, 0
	}
	survivors := make([]partnerRawRecord, 0, len(records))
	dropped := 0
	for _, rec := range records {
		if rec.Email == "" {
			dropped++
			continue
		}
		if ps.hub.IsSuppressedByHash(rec.MD5) || ps.hub.IsSuppressed(rec.Email) {
			dropped++
			continue
		}
		survivors = append(survivors, rec)
	}
	return survivors, dropped
}

// bulkInsertSurvivors inserts records into partner_clean_queue with
// status='pending_eo'. Uses a single multi-row INSERT for efficiency.
//
// A record we have already seen is NOT a no-op: the partner re-pushes an email
// when it goes active in their network, so the repeat IS the freshness signal
// (operator 2026-07-26). We record it on the existing row (last_pushed_at /
// push_count) and, when the row is an EO-clean record we have already mailed,
// return it to 'ready' so the router stages it again as new data. Rows that are
// suppressed, dead-lettered, in-flight ('claimed') or still awaiting EO are
// left exactly as they are — a re-push never revives an unmailable record.
//
// LANDING STATUS (REQ 2026-09-20): when the batch's door declared one of
// held | ready | pending_eo, the INSERT carries an explicit `status`; with no
// declaration the column is OMITTED so the table default applies and the
// statement is byte-identical to its pre-REQ form. pcqRepushUpsertClause is
// untouched either way — a declaration governs the LANDING, never a re-push.
//
// Returns the records the statement actually carried (post-dedupe), so the
// caller's data-ingest event counts what was written rather than what was read.
func (ps *PartnerSlicer) bulkInsertSurvivors(ctx context.Context, b *partnerBatch, recs []partnerRawRecord) ([]partnerRawRecord, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	// ON CONFLICT DO UPDATE cannot touch the same row twice in one statement,
	// and a single slice can legitimately carry the same email more than once.
	// Collapse duplicates here (first wins) or the whole slice errors out.
	recs = dedupeByMD5(recs)

	landing := landingStatusFor(b)
	cols := 9
	colList := "(id, batch_id, dataset_id, partner_id, vertical, email, email_md5, isp_family, extra_metadata)"
	rowFmt := "($%d::uuid, $%d::uuid, $%d::uuid, $%d::uuid, $%d, $%d, $%d, $%d, $%d::jsonb)"
	if landing != "" {
		cols = 10
		colList = "(id, batch_id, dataset_id, partner_id, vertical, email, email_md5, isp_family, extra_metadata, status)"
		rowFmt = "($%d::uuid, $%d::uuid, $%d::uuid, $%d::uuid, $%d, $%d, $%d, $%d, $%d::jsonb, $%d)"
	}
	args := make([]interface{}, 0, len(recs)*cols)
	placeholders := make([]string, 0, len(recs))
	for i, rec := range recs {
		offset := i * cols
		if landing != "" {
			placeholders = append(placeholders, fmt.Sprintf(rowFmt,
				offset+1, offset+2, offset+3, offset+4, offset+5, offset+6, offset+7, offset+8, offset+9, offset+10,
			))
		} else {
			placeholders = append(placeholders, fmt.Sprintf(rowFmt,
				offset+1, offset+2, offset+3, offset+4, offset+5, offset+6, offset+7, offset+8, offset+9,
			))
		}
		extra := extraMetadataJSON(rec)
		args = append(args,
			uuid.New().String(),
			b.id, b.datasetID, b.partnerID,
			b.vertical,
			rec.Email, rec.MD5, rec.ISPFamily,
			string(extra),
		)
		if landing != "" {
			args = append(args, landing)
		}
	}

	q := fmt.Sprintf(`
		INSERT INTO partner_clean_queue
		    %s
		VALUES %s`+pcqRepushUpsertClause, colList, strings.Join(placeholders, ","))
	if _, err := ps.db.ExecContext(ctx, q, args...); err != nil {
		return nil, err
	}
	if landing == "pending_eo" && LaneModeLive(ctx, ps.db, "", RepushUnparkLane) {
		md5s := make([]string, len(recs))
		for i, rec := range recs {
			md5s[i] = rec.MD5
		}
		// Best effort AFTER the insert: a failure leaves the held rows held
		// (their state before this batch) and the next re-push retries.
		if n, err := ps.releaseHeldRepushes(ctx, b.vertical, md5s); err != nil {
			log.Printf("[PartnerSlicer] batch %s: re-push un-park skipped: %v", b.id, err)
		} else if n > 0 {
			log.Printf("[PartnerSlicer] batch %s: re-push un-park released %d held rows to pending_eo", b.id, n)
		}
	}
	return recs, nil
}

// releaseHeldRepushes moves re-pushed HELD rows of a pending_eo-declared batch
// to pending_eo, BOUNDED per Denver day (review 2026-11-27 item 3). One
// transaction: lock today's counter row, read the operator's daily_max
// (partner_repush_unpark_policy — no row or unreadable = release nothing),
// release at most daily_max - released rows (oldest id first, SKIP LOCKED),
// add what moved to the counter, commit. Re-running the same file releases
// nothing twice: a released row is pending_eo, no longer held.
func (ps *PartnerSlicer) releaseHeldRepushes(ctx context.Context, vertical string, md5s []string) (int, error) {
	if len(md5s) == 0 {
		return 0, nil
	}
	tx, err := ps.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below
	if _, err := tx.ExecContext(ctx, pcqUnparkDayUpsert); err != nil {
		return 0, fmt.Errorf("day counter: %w", err)
	}
	var released, dailyMax int
	if err := tx.QueryRowContext(ctx, pcqUnparkBudgetSQL).Scan(&released, &dailyMax); err != nil {
		return 0, fmt.Errorf("budget read (nothing released): %w", err)
	}
	room := dailyMax - released
	if room <= 0 {
		return 0, tx.Commit()
	}
	res, err := tx.ExecContext(ctx, pcqUnparkReleaseSQL, vertical, pq.Array(md5s), room)
	if err != nil {
		return 0, fmt.Errorf("release: %w", err)
	}
	n64, _ := res.RowsAffected()
	n := int(n64)
	if n > 0 {
		if _, err := tx.ExecContext(ctx, pcqUnparkCountSQL, n); err != nil {
			return 0, fmt.Errorf("count: %w", err)
		}
	}
	return n, tx.Commit()
}

const pcqUnparkDayUpsert = `
	INSERT INTO partner_repush_unpark_daily (day, released) VALUES ((now() AT TIME ZONE 'America/Denver')::date, 0)
	ON CONFLICT (day) DO NOTHING`

const pcqUnparkBudgetSQL = `
	SELECT d.released, p.daily_max
	  FROM partner_repush_unpark_daily d
	  JOIN partner_repush_unpark_policy p ON p.org_id = '00000000-0000-0000-0000-000000000001'::uuid
	 WHERE d.day = (now() AT TIME ZONE 'America/Denver')::date
	   FOR UPDATE OF d`

// pcqUnparkReleaseSQL is the pending_eo un-park leg (formerly a CASE leg of the
// upsert, unbounded): held + no EO result, never a Gmail address (stored family
// and address domain), only rows of THIS batch, at most $3. MATERIALIZED CTE,
// not "id IN (SELECT … LIMIT n)": the planner may rescan an IN-subquery and
// update more than n rows (measured on local PG 2026-11-27: limit 4 moved 6).
const pcqUnparkReleaseSQL = `
	WITH pick AS MATERIALIZED (
	        SELECT c.id FROM partner_clean_queue c
	         WHERE c.vertical = $1 AND c.email_md5 = ANY($2)
	           AND c.status = 'held' AND c.eo_result IS NULL
	           AND COALESCE(c.isp_family, '') <> 'gmail'
	           AND lower(split_part(c.email, '@', 2)) NOT IN ('gmail.com','googlemail.com')
	         ORDER BY c.id
	         LIMIT $3
	           FOR UPDATE SKIP LOCKED)
	UPDATE partner_clean_queue q SET status = 'pending_eo'
	  FROM pick WHERE q.id = pick.id AND q.status = 'held'`

const pcqUnparkCountSQL = `
	UPDATE partner_repush_unpark_daily SET released = released + $1, updated_at = now()
	 WHERE day = (now() AT TIME ZONE 'America/Denver')::date`

// pcqRepushUpsertClause is the re-push signal capture (operator 2026-07-26):
// a repeat push stamps last_pushed_at/push_count on the existing row, and
// revives ONLY a previously-mailed, EO-clean record back to 'ready' so the
// stream router re-stages it as fresh signal. Every other status — suppressed_*,
// dead_letter, claimed, pending_eo, eo_in_flight — falls through the CASE's
// ELSE untouched: a re-push must never resurrect an unmailable record.
// Package-level const so the semantics are pinned by tests (QA SEV-3).
const pcqRepushUpsertClause = `
		ON CONFLICT (vertical, email_md5) DO UPDATE
		SET last_pushed_at = now(),
		    push_count     = partner_clean_queue.push_count + 1,
		    status         = CASE
		        WHEN partner_clean_queue.status = 'mailed'
		         AND partner_clean_queue.eo_result IN ('Verified','Complainer')
		        THEN 'ready'
		        ELSE partner_clean_queue.status
		    END
	`

// RepushUnparkLane is the agent_lane_modes row that turns the pending_eo
// re-push un-park on (live) or leaves it off (shadow / missing row).
const RepushUnparkLane = "repush_unpark"

// The pending_eo UN-PARK (operator 2026-11-17 "SFTP Plus mails on arrival,
// only Gmail parked"; brain #39343: 4,714 non-Gmail rows held under the
// superseded 10-29 quota rule stayed held through every re-push): a re-pushed
// address in a batch whose door DECLARED landing_status=pending_eo, still
// 'held' with no EO result, moves to 'pending_eo' — never a Gmail address.
// Since review 2026-11-27 it is a separate bounded step (releaseHeldRepushes),
// not a CASE leg of the upsert: the upsert is pcqRepushUpsertClause for every
// batch, byte for byte.
//
// SWITCH: agent_lane_modes lane RepushUnparkLane ('repush_unpark'), seeded
// shadow. Shadow (or no row) = no release query at all. Live = release up to
// partner_repush_unpark_policy.daily_max per Denver day (seeded 1000; PUT
// /api/mailing/agents/repush-unpark/policy, X-Admin-Key, audited).

// dedupeByMD5 collapses repeat emails inside a single slice, keeping the first
// occurrence. Required by the ON CONFLICT DO UPDATE in bulkInsertSurvivors:
// Postgres rejects a statement that would update the same conflicting row more
// than once ("cannot affect row a second time").
func dedupeByMD5(recs []partnerRawRecord) []partnerRawRecord {
	seen := make(map[string]bool, len(recs))
	out := recs[:0:0]
	for _, rec := range recs {
		if seen[rec.MD5] {
			continue
		}
		seen[rec.MD5] = true
		out = append(out, rec)
	}
	return out
}

// bulkInsertSuppressed records the dropped (globally-suppressed) entries so
// the audit / dashboard can show them. Status='suppressed_global'.
// Returns the dropped records it wrote (nil when there were none), so the
// caller can emit the matching verdict_suppressed data-ingest event.
func (ps *PartnerSlicer) bulkInsertSuppressed(ctx context.Context, b *partnerBatch, all []partnerRawRecord, survivors []partnerRawRecord) []partnerRawRecord {
	survivorSet := make(map[string]bool, len(survivors))
	for _, s := range survivors {
		survivorSet[s.MD5] = true
	}
	dropped := make([]partnerRawRecord, 0, len(all)-len(survivors))
	for _, rec := range all {
		if !survivorSet[rec.MD5] {
			dropped = append(dropped, rec)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	const cols = 9
	args := make([]interface{}, 0, len(dropped)*cols)
	placeholders := make([]string, 0, len(dropped))
	for i, rec := range dropped {
		offset := i * cols
		placeholders = append(placeholders, fmt.Sprintf(
			"($%d::uuid, $%d::uuid, $%d::uuid, $%d::uuid, $%d, $%d, $%d, $%d, 'suppressed_global')",
			offset+1, offset+2, offset+3, offset+4, offset+5, offset+6, offset+7, offset+8,
		))
		args = append(args,
			uuid.New().String(),
			b.id, b.datasetID, b.partnerID,
			b.vertical,
			rec.Email, rec.MD5, rec.ISPFamily,
		)
	}
	q := fmt.Sprintf(`
		INSERT INTO partner_clean_queue
		    (id, batch_id, dataset_id, partner_id, vertical, email, email_md5, isp_family, status)
		VALUES %s
		ON CONFLICT DO NOTHING
	`, strings.Join(placeholders, ","))
	if _, err := ps.db.ExecContext(ctx, q, args...); err != nil {
		log.Printf("[PartnerSlicer] insert suppressed: %v", err)
		return nil
	}
	return dropped
}

// emitSliceEvent reports ONE slice's write to the Data Ingest dashboard.
// by_isp is computed from the EMAILS (dataingest.ClassifyISP), never from the
// stored isp_family text: isp_family is populated from PMTA-shaped values in
// places and the dashboard's composition must agree with the send path's
// classifier, not with whatever a door wrote.
func (ps *PartnerSlicer) emitSliceEvent(ctx context.Context, b *partnerBatch, transition string, recs []partnerRawRecord) {
	if b == nil || len(recs) == 0 {
		return
	}
	emails := make([]string, 0, len(recs))
	for _, r := range recs {
		emails = append(emails, r.Email)
	}
	dataingest.Emit(ctx, dataingest.Event{
		Class:      b.ingestSupplyClass(),
		Source:     dataingest.SourceSlicer,
		PartnerID:  b.partnerID,
		DatasetID:  b.datasetID,
		BatchID:    b.id,
		Lane:       b.vertical,
		Transition: transition,
		ByISP:      dataingest.CountByISP(emails),
		N:          int64(len(emails)),
	})
}

// isDatasetPaused is the INTAKE gate (intake_paused). paused_emergency is the
// SENDING pause and is deliberately not consulted here: a dataset paused for
// sending keeps slicing into partner_clean_queue as 'ready' (operator ruling,
// brain #3823).
func (ps *PartnerSlicer) isDatasetPaused(ctx context.Context, datasetID string) (bool, error) {
	var paused bool
	err := ps.db.QueryRowContext(ctx,
		`SELECT intake_paused FROM partner_datasets WHERE id = $1`, datasetID).Scan(&paused)
	if err != nil {
		return false, err
	}
	return paused, nil
}

func (ps *PartnerSlicer) markBatchError(batchID, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = ps.db.ExecContext(ctx, `
		UPDATE partner_inbound_batches
		SET last_error = $2,
		    status = 'received'
		WHERE id = $1
	`, batchID, truncateError(msg))
}

func truncateError(s string) string {
	const max = 1000
	if len(s) > max {
		return s[:max]
	}
	return s
}

// gzipReaderFromS3 wraps the S3 body in a gzip reader. Caller is responsible
// for closing the returned reader (which transitively closes nothing — the
// caller separately closes out.Body).
func gzipReaderFromS3(body io.Reader) (io.ReadCloser, error) {
	gzr, err := gzip.NewReader(body)
	if err != nil {
		return nil, fmt.Errorf("gzip.NewReader: %w", err)
	}
	return gzr, nil
}

// md5HashLower returns the lowercase hex MD5 of the input.
func md5HashLower(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// domainOf returns the substring after the last '@' of an email, lowercased.
func domainOf(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return ""
	}
	return strings.ToLower(email[at+1:])
}

// AdaptGlobalHub turns *engine.GlobalSuppressionHub into the SuppressionHub
// interface, so wiring code in main.go can pass the hub directly without
// importing engine into the worker package.
func AdaptGlobalHub(hub *engine.GlobalSuppressionHub) SuppressionHub {
	if hub == nil {
		return nil
	}
	return &globalHubAdapter{hub: hub}
}

type globalHubAdapter struct {
	hub *engine.GlobalSuppressionHub
}

func (g *globalHubAdapter) IsSuppressed(email string) bool {
	return g.hub.IsSuppressed(email)
}

func (g *globalHubAdapter) IsSuppressedByHash(md5Hash string) bool {
	return g.hub.IsSuppressedByHash(md5Hash)
}
