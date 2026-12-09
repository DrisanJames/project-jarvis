package api

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// OptizmoHandlers provides HTTP handlers for Optizmo list scrub management.
type OptizmoHandlers struct {
	db           *sql.DB
	optizmoToken string
	s3Client     *SuppressionS3Client
	suppMgr      *OfferSuppressionManager
}

// NewOptizmoHandlers creates handlers with the Optizmo Mailer API token.
func NewOptizmoHandlers(db *sql.DB) *OptizmoHandlers {
	token := os.Getenv("OPTIZMO_API_TOKEN")
	if token == "" {
		token = "nOC0do1yMRfevcVXdikjTQOhOpyGPlx5"
	}
	return &OptizmoHandlers{db: db, optizmoToken: token}
}

// SetS3Client sets the S3 client for suppression file storage.
func (h *OptizmoHandlers) SetS3Client(s3Client *SuppressionS3Client) {
	h.s3Client = s3Client
}

// SetSuppressionManager sets the offer suppression manager for Bloom updates.
func (h *OptizmoHandlers) SetSuppressionManager(mgr *OfferSuppressionManager) {
	h.suppMgr = mgr
}

// updateProgress writes a progress percentage and message to the scrub job.
func (h *OptizmoHandlers) updateProgress(jobID string, pct int, msg string) {
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dbCancel()
	h.db.ExecContext(dbCtx,
		`UPDATE mailing_optizmo_scrub_jobs SET progress_pct = $1, progress_message = $2 WHERE id = $3`,
		pct, msg, jobID)
}

type optizmoMatch struct {
	ID    string
	Email string
	Hash  string
}

// ---------------------------------------------------------------------------
// Response types
// ---------------------------------------------------------------------------

type ScrubJobResponse struct {
	ID              string     `json:"id"`
	FileCount       int        `json:"file_count"`
	ValidMD5Count   int        `json:"valid_md5_count"`
	NonMD5Count     int        `json:"non_md5_count"`
	AudienceCount   int        `json:"audience_count"`
	SuppressedCount int        `json:"suppressed_count"`
	Status          string     `json:"status"`
	ErrorMessage    string     `json:"error_message,omitempty"`
	ScrubType       string     `json:"scrub_type"`
	ProgressPct     int        `json:"progress_pct"`
	ProgressMessage string     `json:"progress_message,omitempty"`
	S3HashKey       string     `json:"s3_hash_key,omitempty"`
	S3BloomKey      string     `json:"s3_bloom_key,omitempty"`
	RequestedAt     time.Time  `json:"requested_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

type ScrubStatusResponse struct {
	OptizmoStatus         *string            `json:"optizmo_status"`
	OptizmoLastScrubbedAt *time.Time         `json:"optizmo_last_scrubbed_at"`
	Jobs                  []ScrubJobResponse `json:"jobs"`
}

// ---------------------------------------------------------------------------
// HandleRequestScrub — POST /offer-center/offers/{id}/optizmo/request-scrub
//
// Downloads the Optizmo suppression list from the offer's optizmo_link,
// matches subscriber MD5 hashes against it, inserts suppressions, and
// marks the job complete — all inline (async goroutine for the heavy work).
// ---------------------------------------------------------------------------

func (h *OptizmoHandlers) HandleRequestScrub(w http.ResponseWriter, r *http.Request) {
	offerID := chi.URLParam(r, "id")
	if offerID == "" {
		respondError(w, http.StatusBadRequest, "offer id is required")
		return
	}

	ctx := r.Context()

	var offerExists bool
	var optizmoLink sql.NullString
	var offerName string
	err := h.db.QueryRowContext(ctx,
		`SELECT TRUE, optizmo_link, COALESCE(name,'') FROM mailing_offers WHERE id = $1`, offerID,
	).Scan(&offerExists, &optizmoLink, &offerName)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "offer not found")
		return
	}
	if err != nil {
		log.Printf("[Optizmo] error checking offer %s: %v", offerID, err)
		respondError(w, http.StatusInternalServerError, "failed to verify offer")
		return
	}

	link := ""
	if optizmoLink.Valid {
		link = strings.TrimSpace(optizmoLink.String)
	}
	if link == "" {
		respondError(w, http.StatusBadRequest, "offer has no Optizmo link configured")
		return
	}

	jobID := uuid.New().String()
	now := time.Now()
	_, err = h.db.ExecContext(ctx,
		`INSERT INTO mailing_optizmo_scrub_jobs
			(id, offer_id, audience_file_path, audience_count, status, requested_at)
		 VALUES ($1, $2, '', 0, 'pending', $3)`,
		jobID, offerID, now)
	if err != nil {
		log.Printf("[Optizmo] error creating scrub job: %v", err)
		respondError(w, http.StatusInternalServerError, "failed to create scrub job")
		return
	}

	_, _ = h.db.ExecContext(ctx,
		`UPDATE mailing_offers SET optizmo_status = 'scrub_pending', updated_at = NOW() WHERE id = $1`,
		offerID)

	log.Printf("[Optizmo] scrub requested for offer %s (%s) — job %s, downloading from host %s", offerID, offerName, jobID, optizmoLinkHost(link))

	go h.runInlineScrub(jobID, offerID, offerName, link)

	respondJSON(w, http.StatusCreated, map[string]interface{}{
		"job_id": jobID,
		"status": "pending",
	})
}

// runInlineScrub downloads the Optizmo suppression list, matches against
// subscribers, inserts suppressions, creates a named suppression list, and
// finalizes the job+offer status.
func (h *OptizmoHandlers) runInlineScrub(jobID, offerID, offerName, optizmoLink string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	// markFailed uses a fresh context so it succeeds even when the main ctx
	// has expired (the exact scenario that was causing silent "Timed out" failures).
	markFailed := func(msg string) {
		log.Printf("[Optizmo] scrub job %s FAILED: %s", jobID, msg)
		dbCtx, dbCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer dbCancel()
		h.db.ExecContext(dbCtx,
			`UPDATE mailing_optizmo_scrub_jobs
			 SET status = 'failed', error_message = $1, completed_at = NOW()
			 WHERE id = $2`, msg, jobID)
		h.db.ExecContext(dbCtx,
			`UPDATE mailing_offers SET optizmo_status = 'scrub_failed', updated_at = NOW()
			 WHERE id = $1`, offerID)
	}

	defer func() {
		if r := recover(); r != nil {
			markFailed(fmt.Sprintf("goroutine panic: %v", r))
		}
	}()

	fail := markFailed

	_, err := h.db.ExecContext(ctx,
		`UPDATE mailing_optizmo_scrub_jobs SET status = 'processing', started_at = NOW() WHERE id = $1`, jobID)
	if err != nil {
		log.Printf("[Optizmo] error setting job %s to processing: %v", jobID, err)
	}

	h.updateProgress(jobID, 5, "Downloading suppression file from Optizmo…")

	dlResult, dlErr := h.downloadOptizmoHashes(ctx, jobID, optizmoLink)
	if dlErr != nil {
		fail(fmt.Sprintf("download failed: %v", dlErr))
		return
	}
	defer os.Remove(dlResult.HashFilePath)

	h.updateProgress(jobID, 30, fmt.Sprintf("Downloaded %d entries, uploading to S3…", dlResult.FileLineCount))

	h.db.ExecContext(ctx,
		`UPDATE mailing_optizmo_scrub_jobs SET file_count = $1, valid_md5_count = $2, non_md5_count = $3 WHERE id = $4`,
		dlResult.FileLineCount, dlResult.ValidMD5Count, dlResult.NonMD5Count, jobID)

	// Upload hashes to S3 for persistent storage + Bloom rebuild
	var s3HashKey string
	if h.s3Client != nil {
		hashFile, openErr := os.Open(dlResult.HashFilePath)
		if openErr == nil {
			key, _, uploadErr := h.s3Client.UploadHashFile(ctx, offerID, hashFile)
			hashFile.Close()
			if uploadErr != nil {
				log.Printf("[Optizmo] job %s: S3 hash upload failed (non-fatal): %v", jobID, uploadErr)
			} else {
				s3HashKey = key
				h.db.ExecContext(ctx,
					`UPDATE mailing_optizmo_scrub_jobs SET s3_hash_key = $1 WHERE id = $2`, s3HashKey, jobID)
			}
		}
	}

	storeOfferSuppressionDomains(ctx, h.db, offerID, dlResult, "job "+jobID)

	if dlResult.FileLineCount == 0 {
		h.db.ExecContext(ctx,
			`UPDATE mailing_optizmo_scrub_jobs
			 SET status = 'completed', audience_count = 0, suppressed_count = 0, completed_at = NOW(), progress_pct = 100, progress_message = 'Complete — empty list'
			 WHERE id = $1`, jobID)
		h.db.ExecContext(ctx,
			`UPDATE mailing_offers SET optizmo_status = 'scrubbed', optizmo_last_scrubbed_at = NOW(), updated_at = NOW()
			 WHERE id = $1`, offerID)
		if err := recordEmptySnapshotComplete(ctx, h.db, offerID, dlResult.snapshot()); err != nil {
			log.Printf("[Optizmo] job %s: empty list completion not recorded (coverage stays partial): %v", jobID, err)
		}
		log.Printf("[Optizmo] job %s: Optizmo list was empty — offer marked scrubbed (no suppressions needed)", jobID)
		return
	}

	h.updateProgress(jobID, 50, "Matching subscribers against suppression hashes…")

	audienceCount, suppressedCount, matches, matchErr := matchAndSuppressFromHashFile(ctx, h.db, offerID, dlResult.HashFilePath, dlResult.snapshot())
	if matchErr != nil {
		fail(fmt.Sprintf("subscriber matching failed: %v", matchErr))
		return
	}

	h.updateProgress(jobID, 80, fmt.Sprintf("Matched %d suppressions, building Bloom filter…", suppressedCount))

	h.db.ExecContext(ctx,
		`UPDATE mailing_optizmo_scrub_jobs SET audience_count = $1 WHERE id = $2`,
		audienceCount, jobID)

	// Rebuild Bloom filter — prefer local file (avoids S3 round-trip), fall back to S3 hashes
	var s3BloomKey string
	if h.suppMgr != nil {
		var bloomErr error
		bloomErr = h.suppMgr.RebuildBloomFromLocalFile(ctx, offerID, dlResult.HashFilePath)
		if bloomErr != nil && s3HashKey != "" {
			log.Printf("[Optizmo] job %s: local Bloom build failed, trying S3: %v", jobID, bloomErr)
			bloomErr = h.suppMgr.RebuildBloomFromS3Hashes(ctx, offerID)
		}
		if bloomErr != nil {
			log.Printf("[Optizmo] job %s: Bloom rebuild failed (non-fatal): %v", jobID, bloomErr)
		} else {
			if h.s3Client != nil {
				s3BloomKey = h.s3Client.bloomKey(offerID)
			}
			h.db.ExecContext(ctx,
				`UPDATE mailing_optizmo_scrub_jobs SET s3_bloom_key = $1 WHERE id = $2`, s3BloomKey, jobID)
		}
	}

	now := time.Now()
	// Use a fresh context for the final status updates so they succeed even
	// if the main goroutine context is near its deadline.
	finalCtx, finalCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer finalCancel()

	if _, err := h.db.ExecContext(finalCtx,
		`UPDATE mailing_optizmo_scrub_jobs
		 SET status = 'completed', suppressed_count = $1, completed_at = $2,
		     progress_pct = 100, progress_message = 'Complete'
		 WHERE id = $3`, suppressedCount, now, jobID); err != nil {
		log.Printf("[Optizmo] job %s: CRITICAL — failed to mark job completed: %v", jobID, err)
	}
	if _, err := h.db.ExecContext(finalCtx,
		`UPDATE mailing_offers
		 SET optizmo_status = 'scrubbed', optizmo_last_scrubbed_at = $1, updated_at = NOW()
		 WHERE id = $2`, now, offerID); err != nil {
		log.Printf("[Optizmo] job %s: CRITICAL — failed to mark offer scrubbed: %v", jobID, err)
	}

	h.createSuppressionListFromScrub(finalCtx, offerID, offerName, matches)

	log.Printf("[Optizmo] job %s COMPLETED: %d audience, %d suppressed, s3_hash=%s, s3_bloom=%s",
		jobID, audienceCount, suppressedCount, s3HashKey, s3BloomKey)
}

// createSuppressionListFromScrub creates/updates a named suppression list
// "[offer name] - suppression" populated with the scrub delta.
func (h *OptizmoHandlers) createSuppressionListFromScrub(ctx context.Context, offerID, offerName string, matches []optizmoMatch) {
	listName := offerName + " - suppression"
	listID := "optizmo-" + offerID

	_, err := h.db.ExecContext(ctx,
		`INSERT INTO mailing_suppression_lists (id, name, description, source, entry_count, created_at, updated_at)
		 VALUES ($1, $2, $3, 'optizmo', 0, NOW(), NOW())
		 ON CONFLICT (id) DO UPDATE SET name = $2, updated_at = NOW()`,
		listID, listName, fmt.Sprintf("Optizmo scrub delta for offer: %s", offerName))
	if err != nil {
		log.Printf("[Optizmo] error creating suppression list %q: %v", listName, err)
		return
	}

	inserted := 0
	for _, m := range matches {
		entryID := uuid.New().String()
		_, err := h.db.ExecContext(ctx,
			`INSERT INTO mailing_suppression_entries (id, list_id, email, md5_hash, reason, source, created_at)
			 VALUES ($1, $2, $3, $4, 'optizmo', 'optizmo_scrub', NOW())
			 ON CONFLICT (list_id, md5_hash) DO NOTHING`,
			entryID, listID, m.Email, m.Hash)
		if err != nil {
			log.Printf("[Optizmo] error inserting suppression entry: %v", err)
			continue
		}
		inserted++
	}

	h.db.ExecContext(ctx,
		`UPDATE mailing_suppression_lists
		 SET entry_count = (SELECT COUNT(*) FROM mailing_suppression_entries WHERE list_id = $1), updated_at = NOW()
		 WHERE id = $1`, listID)

	log.Printf("[Optizmo] suppression list %q created/updated with %d entries", listName, inserted)
}

// ---------------------------------------------------------------------------
// HandleCancelScrub — POST /offer-center/offers/{id}/optizmo/cancel-scrub
// Resets a stuck scrub_pending state back to not_scrubbed and marks pending
// jobs as cancelled.
// ---------------------------------------------------------------------------

func (h *OptizmoHandlers) HandleCancelScrub(w http.ResponseWriter, r *http.Request) {
	offerID := chi.URLParam(r, "id")
	if offerID == "" {
		respondError(w, http.StatusBadRequest, "offer id is required")
		return
	}

	ctx := r.Context()

	var currentStatus sql.NullString
	err := h.db.QueryRowContext(ctx,
		`SELECT optizmo_status FROM mailing_offers WHERE id = $1`, offerID,
	).Scan(&currentStatus)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "offer not found")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to query offer")
		return
	}

	status := ""
	if currentStatus.Valid {
		status = currentStatus.String
	}
	if status != "scrub_pending" && status != "scrub_failed" {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("cannot cancel scrub in state '%s'", status))
		return
	}

	h.db.ExecContext(ctx,
		`UPDATE mailing_optizmo_scrub_jobs SET status = 'cancelled', completed_at = NOW()
		 WHERE offer_id = $1 AND status IN ('pending', 'processing')`, offerID)
	h.db.ExecContext(ctx,
		`UPDATE mailing_offers SET optizmo_status = 'not_scrubbed', updated_at = NOW() WHERE id = $1`, offerID)

	log.Printf("[Optizmo] scrub cancelled for offer %s", offerID)
	respondJSON(w, http.StatusOK, map[string]string{"status": "not_scrubbed"})
}

// ---------------------------------------------------------------------------
// HandleResetScrub — POST /offer-center/offers/{id}/optizmo/reset-scrub
// Resets the offer back to not_scrubbed from ANY state (including scrubbed)
// so the scrub can be re-run. Does NOT delete offer suppressions — those
// remain in mailing_offer_suppressions until the next scrub overwrites them.
// ---------------------------------------------------------------------------

func (h *OptizmoHandlers) HandleResetScrub(w http.ResponseWriter, r *http.Request) {
	offerID := chi.URLParam(r, "id")
	if offerID == "" {
		respondError(w, http.StatusBadRequest, "offer id is required")
		return
	}

	ctx := r.Context()

	var exists bool
	err := h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailing_offers WHERE id = $1)`, offerID).Scan(&exists)
	if err != nil || !exists {
		respondError(w, http.StatusNotFound, "offer not found")
		return
	}

	h.db.ExecContext(ctx,
		`UPDATE mailing_optizmo_scrub_jobs SET status = 'cancelled', completed_at = NOW()
		 WHERE offer_id = $1 AND status IN ('pending', 'processing')`, offerID)
	h.db.ExecContext(ctx,
		`UPDATE mailing_offers SET optizmo_status = 'not_scrubbed', optizmo_last_scrubbed_at = NULL, updated_at = NOW()
		 WHERE id = $1`, offerID)

	log.Printf("[Optizmo] scrub reset for offer %s — status returned to not_scrubbed", offerID)
	respondJSON(w, http.StatusOK, map[string]string{"status": "not_scrubbed"})
}

// ---------------------------------------------------------------------------
// HandleImportScrubResult — POST /offer-center/offers/{id}/optizmo/import-result
// ---------------------------------------------------------------------------

func (h *OptizmoHandlers) HandleImportScrubResult(w http.ResponseWriter, r *http.Request) {
	offerID := chi.URLParam(r, "id")
	if offerID == "" {
		respondError(w, http.StatusBadRequest, "offer id is required")
		return
	}

	ctx := r.Context()

	var offerName string
	h.db.QueryRowContext(ctx, `SELECT COALESCE(name,'') FROM mailing_offers WHERE id = $1`, offerID).Scan(&offerName)

	if err := r.ParseMultipartForm(64 << 20); err != nil {
		respondError(w, http.StatusBadRequest, "failed to parse multipart form: "+err.Error())
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		respondError(w, http.StatusBadRequest, "file field is required")
		return
	}
	defer file.Close()

	suppressedHashes := make(map[string]bool)
	var fileLineCount, validMD5Count, nonMD5Count int
	var rawSamples []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		fileLineCount++
		if isHexMD5(lower) {
			validMD5Count++
			suppressedHashes[lower] = true
		} else {
			nonMD5Count++
			cleaned := extractEmail(lower)
			suppressedHashes[md5Hash(cleaned)] = true
		}
		if len(rawSamples) < 3 {
			rawSamples = append(rawSamples, fmt.Sprintf("%q", line))
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("[Optizmo] error reading suppression file: %v", err)
		respondError(w, http.StatusBadRequest, "error reading uploaded file")
		return
	}

	if len(suppressedHashes) == 0 {
		respondError(w, http.StatusBadRequest, "uploaded file contains no hashes")
		return
	}

	log.Printf("[Optizmo] import for offer %s: %d file entries (%d unique hashes, %d valid MD5, %d non-MD5 — plaintext hashed to MD5)",
		offerID, fileLineCount, len(suppressedHashes), validMD5Count, nonMD5Count)
	log.Printf("[Optizmo] import RAW first entries: %s", strings.Join(rawSamples, " | "))

	audienceCount, suppressedCount, _, matchErr := matchAndSuppressSubscribers(ctx, h.db, offerID, suppressedHashes)
	if matchErr != nil {
		log.Printf("[Optizmo] error during subscriber matching: %v", matchErr)
		respondError(w, http.StatusInternalServerError, "failed to match subscribers")
		return
	}

	now := time.Now()

	var jobID string
	err = h.db.QueryRowContext(ctx,
		`SELECT id FROM mailing_optizmo_scrub_jobs
		 WHERE offer_id = $1 AND status IN ('pending', 'processing')
		 ORDER BY requested_at DESC LIMIT 1`, offerID,
	).Scan(&jobID)

	if err == nil && jobID != "" {
		_, err = h.db.ExecContext(ctx,
			`UPDATE mailing_optizmo_scrub_jobs
			 SET status = 'completed', file_count = $1, audience_count = $2, suppressed_count = $3,
			     valid_md5_count = $4, non_md5_count = $5, completed_at = $6
			 WHERE id = $7`,
			fileLineCount, audienceCount, suppressedCount, validMD5Count, nonMD5Count, now, jobID)
		if err != nil {
			log.Printf("[Optizmo] error updating scrub job %s: %v", jobID, err)
		}
	}

	_, err = h.db.ExecContext(ctx,
		`UPDATE mailing_offers
		 SET optizmo_status = 'scrubbed', optizmo_last_scrubbed_at = $1, updated_at = NOW()
		 WHERE id = $2`, now, offerID)
	if err != nil {
		log.Printf("[Optizmo] error updating offer optizmo status: %v", err)
	}

	log.Printf("[Optizmo] import complete for offer %s — %d file entries, %d audience, %d suppressed",
		offerID, fileLineCount, audienceCount, suppressedCount)

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"offer_id":         offerID,
		"file_count":       fileLineCount,
		"audience_scanned": audienceCount,
		"suppressed_count": suppressedCount,
		"status":           "completed",
	})
}

// ---------------------------------------------------------------------------
// HandleGetScrubStatus — GET /offer-center/offers/{id}/optizmo/status
// ---------------------------------------------------------------------------

func (h *OptizmoHandlers) HandleGetScrubStatus(w http.ResponseWriter, r *http.Request) {
	offerID := chi.URLParam(r, "id")
	if offerID == "" {
		respondError(w, http.StatusBadRequest, "offer id is required")
		return
	}

	ctx := r.Context()

	// Auto-recover stuck jobs: any job pending/processing for >30min is dead.
	// The scrub goroutine has a 20-minute context timeout, so 30 min is a safe
	// upper bound that avoids prematurely marking active jobs as failed.
	h.db.ExecContext(ctx,
		`UPDATE mailing_optizmo_scrub_jobs
		 SET status = 'failed', error_message = 'Timed out — goroutine likely crashed or server restarted', completed_at = NOW()
		 WHERE offer_id = $1 AND status IN ('pending','processing')
		   AND requested_at < NOW() - INTERVAL '30 minutes'`, offerID)
	// If all jobs for this offer are failed/cancelled and status is still scrub_pending, reset
	var stuckPending bool
	h.db.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM mailing_offers WHERE id = $1 AND optizmo_status = 'scrub_pending'
			AND NOT EXISTS(
				SELECT 1 FROM mailing_optizmo_scrub_jobs
				WHERE offer_id = $1 AND status IN ('pending','processing')
			)
		)`, offerID).Scan(&stuckPending)
	if stuckPending {
		h.db.ExecContext(ctx,
			`UPDATE mailing_offers SET optizmo_status = 'scrub_failed', updated_at = NOW() WHERE id = $1`, offerID)
		log.Printf("[Optizmo] auto-recovered stuck scrub_pending for offer %s", offerID)
	}

	var optizmoStatus sql.NullString
	var optizmoLastScrubbedAt sql.NullTime
	err := h.db.QueryRowContext(ctx,
		`SELECT optizmo_status, optizmo_last_scrubbed_at FROM mailing_offers WHERE id = $1`,
		offerID,
	).Scan(&optizmoStatus, &optizmoLastScrubbedAt)
	if err == sql.ErrNoRows {
		respondError(w, http.StatusNotFound, "offer not found")
		return
	}
	if err != nil {
		log.Printf("[Optizmo] error querying offer status: %v", err)
		respondError(w, http.StatusInternalServerError, "failed to query offer")
		return
	}

	resp := ScrubStatusResponse{}
	if optizmoStatus.Valid {
		resp.OptizmoStatus = &optizmoStatus.String
	}
	if optizmoLastScrubbedAt.Valid {
		resp.OptizmoLastScrubbedAt = &optizmoLastScrubbedAt.Time
	}

	rows, err := h.db.QueryContext(ctx,
		`SELECT id, COALESCE(file_count,0), COALESCE(valid_md5_count,0), COALESCE(non_md5_count,0),
		        audience_count, suppressed_count, status,
		        COALESCE(error_message,''), COALESCE(scrub_type,'manual'),
		        COALESCE(progress_pct,0), COALESCE(progress_message,''),
		        COALESCE(s3_hash_key,''), COALESCE(s3_bloom_key,''),
		        requested_at, started_at, completed_at
		 FROM mailing_optizmo_scrub_jobs
		 WHERE offer_id = $1
		 ORDER BY requested_at DESC
		 LIMIT 20`, offerID)
	if err != nil {
		log.Printf("[Optizmo] error querying scrub jobs: %v", err)
		resp.Jobs = []ScrubJobResponse{}
		respondJSON(w, http.StatusOK, resp)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var j ScrubJobResponse
		var startedAt, completedAt sql.NullTime
		if err := rows.Scan(&j.ID, &j.FileCount, &j.ValidMD5Count, &j.NonMD5Count,
			&j.AudienceCount, &j.SuppressedCount, &j.Status,
			&j.ErrorMessage, &j.ScrubType,
			&j.ProgressPct, &j.ProgressMessage,
			&j.S3HashKey, &j.S3BloomKey,
			&j.RequestedAt, &startedAt, &completedAt); err != nil {
			log.Printf("[Optizmo] error scanning scrub job row: %v", err)
			continue
		}
		if startedAt.Valid {
			j.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			j.CompletedAt = &completedAt.Time
		}
		resp.Jobs = append(resp.Jobs, j)
	}
	if resp.Jobs == nil {
		resp.Jobs = []ScrubJobResponse{}
	}

	respondJSON(w, http.StatusOK, resp)
}

// CheckOfferCompliance (optizmo_status-based deploy gate) was removed
// 2026-11-26: it had no caller. Plan-time enforcement is the advertiser
// suppression coverage gate (offer_gate.go, planPMTAAudience).

// ---------------------------------------------------------------------------
// Optizmo Mailer API Download (package-level, shared by handlers and workers)
// ---------------------------------------------------------------------------

// optizmoDownloadResult holds the results of downloading and parsing an
// Optizmo suppression file. Hashes are written to a temp file on disk
// (one MD5 per line) to avoid loading 10M+ entries into Go memory.
type optizmoDownloadResult struct {
	HashFilePath  string // temp file with one MD5 hash per line
	FileLineCount int    // hash lines written (MD5 + hashed emails)
	ValidMD5Count int
	NonMD5Count   int // plaintext emails, hashed
	// Every zip entry is read (2026-11-26): before, only one file was parsed
	// and a second list or the domain file was dropped. Lines are classified
	// by CONTENT: 32-hex = MD5, contains '@' = email, otherwise a bare domain
	// goes to Domains (the advertiser's do-not-mail domain list).
	FilesRead []string
	// FilesExpected = regular entries in the archive; SnapshotID = sha256 of
	// the downloaded zip bytes. Both go on the match checkpoint (review
	// 2026-11-27 item 4): coverage reads complete only after every file and
	// every shard of ONE snapshot was processed.
	FilesExpected int
	SnapshotID    string
	Domains       []string
	DomainLines   int
	Unparsed      int
}

// optizmoMaxDomains bounds the in-memory domain list (Ignite lists carried 243
// on 2026-11-26).
const optizmoMaxDomains = 100_000

// classifyOptizmoLine returns ("md5"|"email"|"domain"|"", normalized value).
func classifyOptizmoLine(lower string) (string, string) {
	if isHexMD5(lower) {
		return "md5", lower
	}
	if strings.Contains(lower, "@") {
		if e := extractEmail(lower); strings.Contains(e, "@") {
			return "email", e
		}
		return "", ""
	}
	d := strings.Trim(strings.Trim(lower, "\"'"), ".")
	if isLikelyDomain(d) {
		return "domain", d
	}
	return "", ""
}

func isLikelyDomain(d string) bool {
	if len(d) < 4 || len(d) > 253 || !strings.Contains(d, ".") {
		return false
	}
	for _, c := range d {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
			return false
		}
	}
	tld := d[strings.LastIndex(d, ".")+1:]
	if len(tld) < 2 {
		return false
	}
	for _, c := range tld {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// parseOptizmoZip reads EVERY regular file in the archive into the hash file
// (and the domain list). Pure over the zip reader — unit-tested.
func parseOptizmoZip(files []*zip.File, hashWriter *bufio.Writer, result *optizmoDownloadResult, logPrefix string) error {
	seenDomain := map[string]bool{}
	var rawSamples []string
	skip := func(f *zip.File) bool {
		return f.FileInfo().IsDir() || strings.HasPrefix(f.Name, "__MACOSX/") || strings.HasPrefix(baseName(f.Name), "._")
	}
	for _, f := range files {
		if !skip(f) {
			result.FilesExpected++
		}
	}
	for _, f := range files {
		name := f.Name
		if skip(f) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %s: %w", name, err)
		}
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			kind, val := classifyOptizmoLine(strings.ToLower(line))
			switch kind {
			case "md5":
				result.ValidMD5Count++
				result.FileLineCount++
				hashWriter.WriteString(val)
				hashWriter.WriteByte('\n')
			case "email":
				result.NonMD5Count++
				result.FileLineCount++
				hashWriter.WriteString(md5Hash(val))
				hashWriter.WriteByte('\n')
			case "domain":
				result.DomainLines++
				if !seenDomain[val] && len(result.Domains) < optizmoMaxDomains {
					seenDomain[val] = true
					result.Domains = append(result.Domains, val)
				}
			default:
				result.Unparsed++
			}
			if len(rawSamples) < 3 {
				rawSamples = append(rawSamples, fmt.Sprintf("%q", line))
			}
		}
		scanErr := scanner.Err()
		rc.Close()
		if scanErr != nil {
			return fmt.Errorf("read zip entry %s: %w", name, scanErr)
		}
		// Counted only once the entry was read to EOF without error.
		result.FilesRead = append(result.FilesRead, name)
	}
	log.Printf("[Optizmo] %s: RAW first entries: %s", logPrefix, strings.Join(rawSamples, " | "))
	return nil
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// downloadOptizmoHashesPkg uses the Optizmo Mailer API (2-step flow) to download
// suppression hashes. Extracts the MAK, calls prepare-download, downloads the
// ZIP, extracts, and writes MD5 hashes to a temp file on disk. The caller is
// responsible for removing the temp file via os.Remove(result.HashFilePath).
// Peak Go memory: ~32 KB (scanner buffer + batch buffer) regardless of file size.
func downloadOptizmoHashesPkg(ctx context.Context, token, logPrefix, optizmoLink string) (*optizmoDownloadResult, error) {
	mak := extractScrubMAK(optizmoLink)
	if mak == "" {
		return nil, fmt.Errorf("could not extract MAK from Optizmo link (host %s)", optizmoLinkHost(optizmoLink))
	}

	if token == "" {
		return nil, fmt.Errorf("no Optizmo API token configured")
	}

	log.Printf("[Optizmo] %s: using Mailer API flow (mak len=%d)", logPrefix, len(mak))

	prepareURL := fmt.Sprintf("%s/accesskey/download/%s?token=%s&format=md5",
		optizmoMailerAPIBase,
		url.PathEscape(mak),
		url.QueryEscape(token),
	)

	client := &http.Client{Timeout: 3 * time.Minute}
	prepReq, err := http.NewRequestWithContext(ctx, http.MethodGet, prepareURL, nil)
	if err != nil {
		return nil, fmt.Errorf("prepare request: %v", redactURLError(err))
	}
	prepReq.Header.Set("User-Agent", "IgnitePlatform/1.0 OptizmoScrub")
	prepReq.Header.Set("Accept", "application/json")

	prepResp, err := client.Do(prepReq)
	if err != nil {
		return nil, fmt.Errorf("prepare-download request: %v", redactURLError(err))
	}
	defer prepResp.Body.Close()

	prepBody, err := io.ReadAll(prepResp.Body)
	if err != nil {
		return nil, fmt.Errorf("read prepare response: %w", err)
	}

	if prepResp.StatusCode != http.StatusOK && prepResp.StatusCode != http.StatusAccepted {
		return nil, fmt.Errorf("prepare-download HTTP %d: %s", prepResp.StatusCode, string(prepBody[:min(512, len(prepBody))]))
	}

	var prepResult struct {
		Result       string `json:"result"`
		DownloadLink string `json:"download_link"`
		CampaignName string `json:"campaign_name"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(prepBody, &prepResult); err != nil {
		return nil, fmt.Errorf("parse prepare response: %w (body: %s)", err, string(prepBody[:min(256, len(prepBody))]))
	}

	if prepResult.Result == "error" {
		return nil, fmt.Errorf("Optizmo API error: %s", prepResult.Error)
	}
	if prepResult.DownloadLink == "" {
		return nil, fmt.Errorf("prepare-download returned empty download_link")
	}

	log.Printf("[Optizmo] %s: prepare OK [%s], downloading ZIP...", logPrefix, prepResult.CampaignName)

	tmpFile, err := os.CreateTemp("", "optizmo-scrub-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	var downloadSuccess bool
	maxAttempts := 20
	pollInterval := 5 * time.Second

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-time.After(pollInterval):
			case <-ctx.Done():
				tmpFile.Close()
				return nil, fmt.Errorf("context cancelled during download polling: %w", ctx.Err())
			}
			if pollInterval < 30*time.Second {
				pollInterval += 5 * time.Second
			}
		}

		dlClient := &http.Client{Timeout: 15 * time.Minute}
		dlReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, prepResult.DownloadLink, nil)
		dlReq.Header.Set("User-Agent", "IgnitePlatform/1.0 OptizmoScrub")

		dlResp, dlErr := dlClient.Do(dlReq)
		if dlErr != nil {
			log.Printf("[Optizmo] %s: download attempt %d/%d failed: %v", logPrefix, attempt, maxAttempts, redactURLError(dlErr))
			continue
		}

		if dlResp.StatusCode == http.StatusNotFound {
			dlResp.Body.Close()
			log.Printf("[Optizmo] %s: download attempt %d/%d: 404 (file not ready)", logPrefix, attempt, maxAttempts)
			continue
		}

		if dlResp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(dlResp.Body, 512))
			dlResp.Body.Close()
			return nil, fmt.Errorf("download HTTP %d: %s", dlResp.StatusCode, string(body))
		}

		tmpFile.Seek(0, 0)
		tmpFile.Truncate(0)
		written, copyErr := io.Copy(tmpFile, dlResp.Body)
		dlResp.Body.Close()
		if copyErr != nil {
			log.Printf("[Optizmo] %s: download stream error: %v (got %d bytes)", logPrefix, copyErr, written)
			continue
		}

		log.Printf("[Optizmo] %s: downloaded %d bytes (%.1f MB)", logPrefix, written, float64(written)/1024/1024)
		downloadSuccess = true
		break
	}

	tmpFile.Close()

	if !downloadSuccess {
		return nil, fmt.Errorf("download failed after %d attempts", maxAttempts)
	}

	snapshotID, err := fileSHA256(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("snapshot id: %w", err)
	}
	zipReader, err := zip.OpenReader(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer zipReader.Close()

	if len(zipReader.File) == 0 {
		return nil, fmt.Errorf("zip archive is empty")
	}

	// Write hashes to a temp file on disk instead of a Go map.
	// For a 10M-entry file this uses ~330 MB on disk but only ~32 KB in RAM.
	hashFile, err := os.CreateTemp("", "optizmo-hashes-*.txt")
	if err != nil {
		return nil, fmt.Errorf("create hash temp file: %w", err)
	}
	hashWriter := bufio.NewWriterSize(hashFile, 256*1024)
	result := &optizmoDownloadResult{HashFilePath: hashFile.Name(), SnapshotID: snapshotID}

	if err := parseOptizmoZip(zipReader.File, hashWriter, result, logPrefix); err != nil {
		hashFile.Close()
		os.Remove(hashFile.Name())
		return nil, err
	}
	if err := hashWriter.Flush(); err != nil {
		hashFile.Close()
		os.Remove(hashFile.Name())
		return nil, fmt.Errorf("flush hash file: %w", err)
	}
	hashFile.Close()

	log.Printf("[Optizmo] %s: parsed %d files %v: %d hash entries (%d MD5, %d emails), %d domain lines (%d distinct), %d unparsed → %s",
		logPrefix, len(result.FilesRead), result.FilesRead, result.FileLineCount, result.ValidMD5Count, result.NonMD5Count,
		result.DomainLines, len(result.Domains), result.Unparsed, result.HashFilePath)

	return result, nil
}

// fileSHA256 returns "sha256:<hex>" of a file's bytes.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// optizmoSnapshot identifies one advertiser file for the match checkpoint.
type optizmoSnapshot struct {
	ID            string
	FilesExpected int
	FilesRead     int
}

func (r *optizmoDownloadResult) snapshot() optizmoSnapshot {
	return optizmoSnapshot{ID: r.SnapshotID, FilesExpected: r.FilesExpected, FilesRead: len(r.FilesRead)}
}

// errMatchNotReconciled: the shard loop ended but the checkpoint could not
// prove every file and every shard of this snapshot was processed — coverage
// stays partial and the job is failed (visible), never "complete".
var errMatchNotReconciled = errors.New("advertiser file match did not reconcile (files read != expected, shards incomplete, snapshot changed, or checkpoint unavailable) — coverage stays partial")

// recordEmptySnapshotComplete records a reconciled completion for an advertiser
// file that carried no hash lines (nothing to match; every file was read).
func recordEmptySnapshotComplete(ctx context.Context, db *sql.DB, offerID string, snap optizmoSnapshot) error {
	if snap.ID == "" || snap.FilesExpected == 0 || snap.FilesRead != snap.FilesExpected {
		return errMatchNotReconciled
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO mailing_optizmo_match_progress (offer_id, shard_step, next_shard, shards_total, snapshot_id,
			files_expected, files_read, state, started_at, updated_at, completed_at, completed_snapshot_id)
		VALUES ($1::uuid, 1, 0, 0, $2, $3, $4, 'complete', NOW(), NOW(), NOW(), $2)
		ON CONFLICT (offer_id) DO UPDATE SET shard_step = 1, next_shard = 0, shards_total = 0,
			snapshot_id = EXCLUDED.snapshot_id, files_expected = EXCLUDED.files_expected, files_read = EXCLUDED.files_read,
			state = 'complete', updated_at = NOW(), completed_at = NOW(), completed_snapshot_id = EXCLUDED.snapshot_id`,
		offerID, snap.ID, snap.FilesExpected, snap.FilesRead)
	return err
}

// downloadOptizmoHashes delegates to the package-level function.
func (h *OptizmoHandlers) downloadOptizmoHashes(ctx context.Context, jobID, optizmoLink string) (*optizmoDownloadResult, error) {
	return downloadOptizmoHashesPkg(ctx, h.optizmoToken, "job "+jobID, optizmoLink)
}

// matchAndSuppressSubscribers loads suppression hashes into a Postgres temp
// table, then uses a single INSERT ... SELECT ... JOIN to match subscribers
// by MD5(email) and insert suppressions. This pushes all heavy lifting
// (hashing 600K+ emails, set intersection, bulk insert) to the database engine
// instead of pulling everything into Go memory.
//
// Returns (audienceCount, suppressedCount, matches, error).
func matchAndSuppressSubscribers(ctx context.Context, db *sql.DB, offerID string, hashes map[string]bool) (int, int, []optizmoMatch, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return 0, 0, nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// Step 1: Create an unlogged temp table for the suppression hashes.
	// ON COMMIT DROP ensures cleanup even if we forget.
	_, err = tx.ExecContext(ctx,
		`CREATE TEMP TABLE _optizmo_hashes (hash VARCHAR(32) NOT NULL) ON COMMIT DROP`)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("create temp table: %w", err)
	}

	// Step 2: Bulk-load hashes using batched INSERT VALUES.
	// ~500K hashes at 1000 per batch = ~500 round-trips (vs 600K+ before).
	const batchSize = 1000
	batch := make([]string, 0, batchSize)
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		query := "INSERT INTO _optizmo_hashes (hash) VALUES "
		args := make([]interface{}, len(batch))
		for i, h := range batch {
			if i > 0 {
				query += ","
			}
			query += fmt.Sprintf("($%d)", i+1)
			args[i] = h
		}
		_, err := tx.ExecContext(ctx, query, args...)
		batch = batch[:0]
		return err
	}

	for h := range hashes {
		batch = append(batch, h)
		if len(batch) >= batchSize {
			if err := flushBatch(); err != nil {
				return 0, 0, nil, fmt.Errorf("bulk insert hashes: %w", err)
			}
		}
	}
	if err := flushBatch(); err != nil {
		return 0, 0, nil, fmt.Errorf("bulk insert hashes (final): %w", err)
	}

	// Index the temp table for the join.
	_, err = tx.ExecContext(ctx, `CREATE INDEX ON _optizmo_hashes (hash)`)
	if err != nil {
		log.Printf("[Optizmo] warning: could not index temp table: %v", err)
	}

	// Step 3: Get audience count (fast COUNT).
	var audienceCount int
	err = tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mailing_subscribers
		 WHERE organization_id = $1 AND `+optizmoMailableStatusSQL, defaultOrgID,
	).Scan(&audienceCount)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("count audience: %w", err)
	}

	// Step 4: Match and suppress one id range at a time (suppressMatchedShards).
	suppressedCount, matches, err := suppressMatchedShards(ctx, tx, offerID)
	if err != nil {
		return audienceCount, 0, nil, err
	}

	if err := tx.Commit(); err != nil {
		return audienceCount, 0, nil, fmt.Errorf("commit tx: %w", err)
	}

	log.Printf("[Optizmo] DB-side matching: %d audience, %d suppressed (temp table with %d hashes)",
		audienceCount, suppressedCount, len(hashes))

	return audienceCount, suppressedCount, matches, nil
}

// storeOfferSuppressionDomains replaces the offer's Optizmo-sourced domain list
// (mailing_offer_suppression_domains, source 'optizmo') with the one parsed
// from this download — only when the zip actually carried domain lines, so a
// list without a domain file never wipes an existing one. Non-fatal: a failure
// (e.g. table not yet migrated) is logged and the hash match proceeds.
func storeOfferSuppressionDomains(ctx context.Context, db *sql.DB, offerID string, dl *optizmoDownloadResult, logPrefix string) {
	if dl == nil || dl.DomainLines == 0 {
		return
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("[Optizmo] %s: domain list not stored (begin: %v)", logPrefix, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM mailing_offer_suppression_domains WHERE offer_id = $1::uuid AND source = 'optizmo'`, offerID); err != nil {
		log.Printf("[Optizmo] %s: domain list not stored (delete: %v)", logPrefix, err)
		return
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO mailing_offer_suppression_domains (offer_id, domain, source)
		 SELECT $1::uuid, d, 'optizmo' FROM unnest($2::text[]) AS d
		 ON CONFLICT (offer_id, domain) DO NOTHING`, offerID, pq.Array(dl.Domains)); err != nil {
		log.Printf("[Optizmo] %s: domain list not stored (insert: %v)", logPrefix, err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[Optizmo] %s: domain list not stored (commit: %v)", logPrefix, err)
		return
	}
	log.Printf("[Optizmo] %s: stored %d advertiser suppression domains", logPrefix, len(dl.Domains))
}

// optizmoMailableStatusSQL is the send path's own subscriber eligibility
// predicate — planPMTAAudience selects `sub.status IN ('active','confirmed')`
// (pmta_campaign_planner.go, list + SDS paths) and segments build on the same
// predicate (segmentation/criteria_v2.go). Before 2026-11-26 the matcher used
// status = 'confirmed' only, so an 'active' subscriber on the advertiser file
// could be mailed unmatched. Pinned by TestOptizmoMatcherUsesSendPathStatuses.
const optizmoMailableStatusSQL = `status IN ('active','confirmed')`

// errOfferMatchBusy: another task/goroutine holds this offer's match lock.
var errOfferMatchBusy = errors.New("offer suppression match already running for this offer on another task (advisory lock held)")

// tryOfferMatchLock takes the per-offer session advisory lock on a DEDICATED
// connection — it lives exactly as long as that session, so a crashed or
// bounced task releases it with its connection. Both ECS tasks run the nightly
// sync; before 2026-11-26 nothing stopped them matching the same offer at the
// same time (Ethos: one run hit the 600 s statement timeout on shard 0 waiting
// on the other's uncommitted rows every night 11-21..11-27; Autosaver 11-27:
// "could not serialize access").
func tryOfferMatchLock(ctx context.Context, conn *sql.Conn, offerID string) (bool, error) {
	var ok bool
	err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended('optizmo_match:' || $1, 0))`, offerID).Scan(&ok)
	return ok, err
}

func unlockOfferMatch(conn *sql.Conn, offerID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_unlock(hashtextextended('optizmo_match:' || $1, 0))`, offerID); err != nil {
		// conn.Close() would hand this session back to the pool with the lock
		// still held, and every later attempt on both tasks would skip the
		// offer as "busy" until the pooled session happened to be recycled.
		// Returning driver.ErrBadConn from Raw discards the session instead,
		// which is what releases the lock.
		_ = conn.Raw(func(interface{}) error { return driver.ErrBadConn })
		log.Printf("[Optizmo] offer %s: advisory unlock failed — session discarded to release the lock: %v", offerID, err)
	}
}

// matchAndSuppressFromHashFile is the streaming variant of matchAndSuppressSubscribers
// for callers that do not already hold the offer's match lock (the inline scrub
// handler). It takes a dedicated connection + the lock, then runs
// matchAndSuppressOnConn. errOfferMatchBusy when another run holds it.
func matchAndSuppressFromHashFile(ctx context.Context, db *sql.DB, offerID, hashFilePath string, snap optizmoSnapshot) (int, int, []optizmoMatch, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("dedicated connection: %w", err)
	}
	defer conn.Close()
	ok, err := tryOfferMatchLock(ctx, conn, offerID)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("offer match lock: %w", err)
	}
	if !ok {
		return 0, 0, nil, errOfferMatchBusy
	}
	defer unlockOfferMatch(conn, offerID)
	return matchAndSuppressOnConn(ctx, conn, offerID, hashFilePath, snap, true)
}

// matchAndSuppressOnConn streams the hash file into a SESSION temp table on the
// caller's dedicated connection (caller holds the offer lock) and matches it
// shard by shard, each shard committed on its own (autocommit) with a
// checkpoint in mailing_optizmo_match_progress — see suppressShardsResumable.
// Peak Go memory ~32 KB plus the matches slice when collect=true.
//
// Before 2026-11-26 the whole offer was ONE REPEATABLE READ transaction: the
// 7.88M-hash Ethos list needed ~2 h of shards, the nightly cycle's 2 h context
// cancelled it at shard 157-174 every night (11-21..11-26, "canceling statement
// due to user request") and the rollback threw every shard away — Ethos has had
// no new matched row since 2026-11-07.
func matchAndSuppressOnConn(ctx context.Context, conn *sql.Conn, offerID, hashFilePath string, snap optizmoSnapshot, collect bool) (int, int, []optizmoMatch, error) {
	f, err := os.Open(hashFilePath)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("open hash file: %w", err)
	}
	defer f.Close()

	// Session state must not leak back into the pool with this connection.
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn.ExecContext(cctx, `DROP TABLE IF EXISTS _optizmo_hashes`)
		conn.ExecContext(cctx, `RESET statement_timeout`)
	}()

	// Per-statement budget for the temp-table work and each shard.
	if _, err := conn.ExecContext(ctx, `SET statement_timeout = '600s'`); err != nil {
		return 0, 0, nil, fmt.Errorf("set statement_timeout: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS _optizmo_hashes`); err != nil {
		return 0, 0, nil, fmt.Errorf("drop stale temp table: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE _optizmo_hashes (hash VARCHAR(32) NOT NULL)`); err != nil {
		return 0, 0, nil, fmt.Errorf("create temp table: %w", err)
	}

	// Stream from file into temp table, 1000 hashes per batch INSERT.
	const batchSize = 1000
	batch := make([]string, 0, batchSize)
	var hashCount int
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		var qb strings.Builder
		qb.WriteString("INSERT INTO _optizmo_hashes (hash) VALUES ")
		args := make([]interface{}, len(batch))
		for i, h := range batch {
			if i > 0 {
				qb.WriteByte(',')
			}
			fmt.Fprintf(&qb, "($%d)", i+1)
			args[i] = h
		}
		_, err := conn.ExecContext(ctx, qb.String(), args...)
		batch = batch[:0]
		return err
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		h := strings.TrimSpace(scanner.Text())
		if h == "" {
			continue
		}
		batch = append(batch, h)
		hashCount++
		if len(batch) >= batchSize {
			if err := flushBatch(); err != nil {
				return 0, 0, nil, fmt.Errorf("bulk insert hashes: %w", err)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, nil, fmt.Errorf("read hash file: %w", err)
	}
	if err := flushBatch(); err != nil {
		return 0, 0, nil, fmt.Errorf("bulk insert hashes (final): %w", err)
	}
	log.Printf("[Optizmo] streamed %d hashes into temp table from %s", hashCount, hashFilePath)

	if _, err := conn.ExecContext(ctx, `CREATE INDEX ON _optizmo_hashes (hash)`); err != nil {
		log.Printf("[Optizmo] warning: could not index temp table: %v", err)
	}
	// Temp tables are never auto-analyzed; without stats the per-shard join
	// plans blind against a multi-million-row table.
	if _, err := conn.ExecContext(ctx, `ANALYZE _optizmo_hashes`); err != nil {
		log.Printf("[Optizmo] warning: could not analyze temp table: %v", err)
	}

	var audienceCount int
	if err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM mailing_subscribers WHERE organization_id = $1 AND `+optizmoMailableStatusSQL, defaultOrgID,
	).Scan(&audienceCount); err != nil {
		return 0, 0, nil, fmt.Errorf("count audience: %w", err)
	}

	suppressedCount, matches, err := suppressShardsResumable(ctx, conn, offerID, snap, collect)
	if err != nil {
		return audienceCount, suppressedCount, nil, err
	}
	log.Printf("[Optizmo] DB-side matching (streamed, per-shard commit): %d audience, %d newly suppressed (%d hashes from file)",
		audienceCount, suppressedCount, hashCount)
	return audienceCount, suppressedCount, matches, nil
}

// optizmoShardSQL matches one physical block range of mailing_subscribers
// against _optizmo_hashes and inserts the suppressions. Idempotent: ON CONFLICT
// (offer_id, subscriber_id) DO NOTHING, so a re-run of a shard (crash between
// the shard and its checkpoint) inserts nothing twice.
const optizmoShardSQL = `
			WITH m AS (
				SELECT s.id, LOWER(TRIM(s.email)) AS email, MD5(LOWER(TRIM(s.email))) AS hash
				FROM mailing_subscribers s
				INNER JOIN _optizmo_hashes h ON h.hash = MD5(LOWER(TRIM(s.email)))
				WHERE s.ctid >= $3::tid AND s.ctid < $4::tid
				  AND s.organization_id = $1::uuid AND s.` + optizmoMailableStatusSQL + `
			), ins AS (
				INSERT INTO mailing_offer_suppressions
					(organization_id, offer_id, subscriber_id, email_hash, reason, source, suppressed_at)
				SELECT $1::uuid, $2::uuid, m.id, m.hash, 'optizmo', 'optizmo_scrub', NOW() FROM m
				ON CONFLICT (offer_id, subscriber_id) DO NOTHING
				RETURNING 1
			)
			SELECT m.id, m.email, m.hash, (SELECT COUNT(*) FROM ins) FROM m`

// optizmoCheckpointFreshness: a checkpoint younger than this is resumed; older
// = tonight's run starts from block 0 again. Same 20 h the nightly scheduler
// uses to call an offer "synced today".
const optizmoCheckpointFreshness = "20 hours"

// suppressShardsResumable runs the shard loop on a dedicated connection, each
// shard in autocommit, recording next_shard in mailing_optizmo_match_progress
// after every shard. A bounce, a cancel or a deadline leaves the committed
// shards in place; the next attempt within 20 h on the SAME snapshot (sha256 of
// the advertiser zip) resumes at next_shard with the same block step (stored).
// A different snapshot restarts at shard 0. Overlapping runs are refused before
// this point by the per-offer advisory lock (errOfferMatchBusy).
//
// RECONCILIATION (review 2026-11-27 item 4): when the loop ends, ONE guarded
// UPDATE flips the row to state 'complete' (completed_at, completed_snapshot_id)
// only if it is still this snapshot, next_shard reached shards_total and
// files_read = files_expected > 0. Anything else = errMatchNotReconciled, and
// coverage for an Optizmo-synced offer stays partial. The row is kept (it
// carries the last completion); the previous completion survives a later
// partial run.
//
// Trade-offs: shards_total is fixed at the start, so subscribers that land in
// blocks appended during the run are caught by the next pass; a row whose ctid
// moves into an already-processed range mid-run likewise.
func suppressShardsResumable(ctx context.Context, conn *sql.Conn, offerID string, snap optizmoSnapshot, collect bool) (int, []optizmoMatch, error) {
	var pages int64
	if err := conn.QueryRowContext(ctx,
		`SELECT pg_relation_size('mailing_subscribers') / current_setting('block_size')::bigint`,
	).Scan(&pages); err != nil {
		return 0, nil, fmt.Errorf("bulk suppress table size: %w", err)
	}
	step := pages/suppressShardCount + 1
	start := int64(0)
	var storedStep, storedNext int64
	var fresh bool
	var storedSnap, storedState string
	err := conn.QueryRowContext(ctx,
		`SELECT shard_step, next_shard, updated_at > NOW() - interval '`+optizmoCheckpointFreshness+`', snapshot_id, state
		   FROM mailing_optizmo_match_progress WHERE offer_id = $1::uuid`, offerID).Scan(&storedStep, &storedNext, &fresh, &storedSnap, &storedState)
	progressOK := err == nil || errors.Is(err, sql.ErrNoRows)
	switch {
	case err == nil && fresh && storedStep > 0 && storedState == "running" && storedSnap == snap.ID && snap.ID != "":
		step, start = storedStep, storedNext
		log.Printf("[Optizmo] offer %s: RESUMING match of %s at shard %d (step %d blocks)", offerID, snap.ID, start, step)
	case err == nil && storedState == "running" && storedSnap != snap.ID:
		log.Printf("[Optizmo] offer %s: checkpoint is for snapshot %s, this file is %s — restarting at shard 0", offerID, storedSnap, snap.ID)
	case !progressOK:
		log.Printf("[Optizmo] offer %s: checkpoint unreadable (%v) — per-shard commits, no resume, cannot reconcile", offerID, err)
	}
	shardsTotal := pages/step + 1 // the loop below runs shard = 0 .. pages/step
	if progressOK {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO mailing_optizmo_match_progress (offer_id, shard_step, next_shard, started_at, updated_at,
				snapshot_id, files_expected, files_read, shards_total, state)
			VALUES ($1::uuid, $2, $3, NOW(), NOW(), $4, $5, $6, $7, 'running')
			ON CONFLICT (offer_id) DO UPDATE SET shard_step = EXCLUDED.shard_step, next_shard = EXCLUDED.next_shard,
				started_at = CASE WHEN EXCLUDED.next_shard = 0 THEN NOW() ELSE mailing_optizmo_match_progress.started_at END,
				updated_at = NOW(), snapshot_id = EXCLUDED.snapshot_id, files_expected = EXCLUDED.files_expected,
				files_read = EXCLUDED.files_read, shards_total = EXCLUDED.shards_total, state = 'running'`,
			offerID, step, start, snap.ID, snap.FilesExpected, snap.FilesRead, shardsTotal); err != nil {
			log.Printf("[Optizmo] offer %s: checkpoint write failed (continuing without resume, cannot reconcile): %v", offerID, err)
			progressOK = false
		}
	}

	suppressed := 0
	var matches []optizmoMatch
	for shard := start; shard < shardsTotal; shard++ {
		if err := ctx.Err(); err != nil {
			return suppressed, nil, fmt.Errorf("bulk suppress shard %d: %w (checkpoint kept; next attempt resumes)", shard, err)
		}
		lo := fmt.Sprintf("(%d,0)", shard*step)
		hi := fmt.Sprintf("(%d,0)", (shard+1)*step)
		rows, err := conn.QueryContext(ctx, optizmoShardSQL, defaultOrgID, offerID, lo, hi)
		if err != nil {
			return suppressed, nil, fmt.Errorf("bulk suppress shard %d: %w", shard, err)
		}
		first := true
		for rows.Next() {
			var m optizmoMatch
			var inserted int
			if err := rows.Scan(&m.ID, &m.Email, &m.Hash, &inserted); err != nil {
				rows.Close()
				return suppressed, nil, fmt.Errorf("bulk suppress shard %d scan: %w", shard, err)
			}
			if first {
				suppressed += inserted
				first = false
			}
			if collect {
				matches = append(matches, m)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return suppressed, nil, fmt.Errorf("bulk suppress shard %d: %w", shard, err)
		}
		if progressOK {
			if _, err := conn.ExecContext(ctx,
				`UPDATE mailing_optizmo_match_progress SET next_shard = $2, updated_at = NOW() WHERE offer_id = $1::uuid`,
				offerID, shard+1); err != nil {
				log.Printf("[Optizmo] offer %s: checkpoint update after shard %d failed: %v", offerID, shard, err)
			}
		}
	}
	if !progressOK {
		return suppressed, matches, errMatchNotReconciled
	}
	res, err := conn.ExecContext(ctx, `
		UPDATE mailing_optizmo_match_progress
		   SET state = 'complete', completed_at = NOW(), completed_snapshot_id = snapshot_id, updated_at = NOW()
		 WHERE offer_id = $1::uuid AND state = 'running' AND snapshot_id = $2 AND snapshot_id <> ''
		   AND next_shard >= shards_total AND files_expected > 0 AND files_read = files_expected`, offerID, snap.ID)
	if err != nil {
		return suppressed, matches, fmt.Errorf("%w: %v", errMatchNotReconciled, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return suppressed, matches, errMatchNotReconciled
	}
	log.Printf("[Optizmo] offer %s: match of %s RECONCILED complete (%d files, %d shards)", offerID, snap.ID, snap.FilesRead, shardsTotal)
	return suppressed, matches, nil
}

// suppressShardCount splits mailing_subscribers into physical block ranges. The join key,
// MD5(LOWER(TRIM(email))), is unindexed (email_hash mixes MD5 and SHA-256), so one
// statement hashes the whole table: 24.9M rows outran the 600s budget on 2026-10-30 and
// left a 7.7M-hash offer with 0 suppressions. A ctid range reads its blocks in order
// (0.8s per range, measured); a primary-key range takes 22s because ids are scattered.
const suppressShardCount = 256

// suppressMatchedShards matches the temp table _optizmo_hashes against mailable
// (active/confirmed) subscribers one block range at a time — the in-transaction
// variant used by the result-import path (matchAndSuppressSubscribers). The caller's transaction must be REPEATABLE
// READ: one snapshot keeps a row from moving between ranges mid-run. The whole offer
// still commits or rolls back as one unit. It returns the newly suppressed count and
// every match, including people already suppressed.
func suppressMatchedShards(ctx context.Context, tx *sql.Tx, offerID string) (int, []optizmoMatch, error) {
	var pages int64
	if err := tx.QueryRowContext(ctx,
		`SELECT pg_relation_size('mailing_subscribers') / current_setting('block_size')::bigint`,
	).Scan(&pages); err != nil {
		return 0, nil, fmt.Errorf("bulk suppress table size: %w", err)
	}
	step := pages/suppressShardCount + 1
	suppressed := 0
	var matches []optizmoMatch
	for shard := int64(0); shard < suppressShardCount; shard++ {
		lo := fmt.Sprintf("(%d,0)", shard*step)
		hi := fmt.Sprintf("(%d,0)", (shard+1)*step)
		rows, err := tx.QueryContext(ctx, optizmoShardSQL,
			defaultOrgID, offerID, lo, hi)
		if err != nil {
			return suppressed, nil, fmt.Errorf("bulk suppress shard %d: %w", shard, err)
		}
		first := true
		for rows.Next() {
			var m optizmoMatch
			var inserted int
			if err := rows.Scan(&m.ID, &m.Email, &m.Hash, &inserted); err != nil {
				rows.Close()
				return suppressed, nil, fmt.Errorf("bulk suppress shard %d scan: %w", shard, err)
			}
			if first {
				suppressed += inserted
				first = false
			}
			matches = append(matches, m)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return suppressed, nil, fmt.Errorf("bulk suppress shard %d: %w", shard, err)
		}
	}
	return suppressed, matches, nil
}

// extractScrubMAK extracts the MAK from various Optizmo URL formats:
//   - https://app.optizmo.com/access/campaigns?mak=m-xxx-yyy-zzz
//   - https://www.affiliateaccesskey.com/m-xxx-yyy-zzz
//   - https://www.affiliateaccesskey.com/sm-xxx-yyy (sm- prefix variant)
func extractScrubMAK(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if mak := parsed.Query().Get("mak"); mak != "" {
		return mak
	}
	if idx := strings.Index(rawURL, "mak="); idx >= 0 {
		rest := rawURL[idx+4:]
		if amp := strings.IndexByte(rest, '&'); amp >= 0 {
			return rest[:amp]
		}
		return rest
	}
	path := strings.TrimRight(parsed.Path, "/")
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		segment := path[idx+1:]
		if strings.HasPrefix(segment, "m-") || strings.HasPrefix(segment, "sm-") {
			return segment
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func md5Hash(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func isHexMD5(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// extractEmail extracts the email address from a line that may contain
// CSV columns, quotes, or other formatting. Handles common Optizmo formats:
//   - plain email: user@example.com
//   - quoted: "user@example.com"
//   - CSV with email as first column: user@example.com,other,data
//   - CSV with header-style: email,user@example.com
//   - tab-delimited: user@example.com\tother
func extractEmail(line string) string {
	line = strings.Trim(line, "\"'")

	for _, sep := range []string{",", "\t", "|", ";"} {
		parts := strings.Split(line, sep)
		for _, p := range parts {
			p = strings.TrimSpace(strings.Trim(p, "\"'"))
			if strings.Contains(p, "@") && strings.Contains(p, ".") {
				return strings.ToLower(p)
			}
		}
	}

	return strings.ToLower(strings.TrimSpace(line))
}

// optizmoLinkHost returns ONLY the host of an Optizmo link for logs and errors.
// The path carries the Mailer Access Key and the query the API token; neither
// may reach a log line or an error string (2026-12-09 security fix).
func optizmoLinkHost(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Host == "" {
		return "unparseable"
	}
	return u.Hostname()
}

// redactURLError strips the request URL from a *url.Error (net/http embeds the
// full URL — MAK path and token query included — in every transport error) and
// keeps the host plus the underlying cause.
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s %s: %v", ue.Op, optizmoLinkHost(ue.URL), ue.Err)
	}
	return err
}
