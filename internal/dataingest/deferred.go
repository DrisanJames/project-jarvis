package dataingest

// deferred.go — the durable hand-off for a partner batch whose S3 object was
// written but whose partner_inbound_batches row was not (audit 2026-12-01
// defect 1).
//
// BEFORE: persistPartnerBatch swallowed the INSERT error, the door answered 202
// "batch_indexing_deferred … will be picked up automatically", and NOTHING
// picked it up — the slicer only reads partner_inbound_batches, and the
// "S3-discovery fallback" the comments promised never existed (the only S3
// lister, worker.DataPipeline.discoverS3Files, reads a different prefix of a
// different bucket for .csv files). The records sat in S3 forever, unlogged.
//
// NOW: the door writes a MARKER object deferred/<batch_id>.json carrying the
// exact row it failed to insert. worker.PartnerDeferredSweeper lists that one
// small prefix, inserts the row with the SAME statement (InsertPartnerBatchSQL,
// ON CONFLICT (id) DO NOTHING — so a door insert that actually committed before
// its error surfaced is never duplicated), and deletes the marker. The marker
// prefix holds only stranded batches, so listing it is cheap and its size IS
// the stranded count shown on /health.

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// DeferredPrefix is the S3 prefix (in the partner-ingest bucket) holding one
// marker per batch whose index row is missing.
const DeferredPrefix = "deferred/"

// DeferredKey is the marker key for one batch.
func DeferredKey(batchID string) string { return DeferredPrefix + strings.TrimSpace(batchID) + ".json" }

// DeferredBatch is the marker body: every column the door writes on the batch
// row, plus why it was deferred. It never carries a record or an address.
type DeferredBatch struct {
	BatchID        string                 `json:"batch_id"`
	DatasetID      string                 `json:"dataset_id"`
	PartnerID      string                 `json:"partner_id"`
	S3Bucket       string                 `json:"s3_bucket"`
	S3Key          string                 `json:"s3_key"`
	RecordCount    int                    `json:"record_count"`
	ReceivedAt     time.Time              `json:"received_at"`
	IngestMetadata map[string]interface{} `json:"ingest_metadata,omitempty"`
	SupplyClass    string                 `json:"supply_class,omitempty"`
	SourcePath     string                 `json:"source_path,omitempty"`
	DeferredAt     time.Time              `json:"deferred_at"`
	DeferredBy     string                 `json:"deferred_by"` // "door" | "recovery"
	Reason         string                 `json:"reason,omitempty"`
}

// Validate refuses a marker the sweeper cannot turn into a correct row.
func (d DeferredBatch) Validate() error {
	switch {
	case strings.TrimSpace(d.BatchID) == "":
		return errors.New("marker has no batch_id")
	case strings.TrimSpace(d.DatasetID) == "":
		return errors.New("marker has no dataset_id")
	case strings.TrimSpace(d.PartnerID) == "":
		return errors.New("marker has no partner_id")
	case strings.TrimSpace(d.S3Key) == "":
		return errors.New("marker has no s3_key")
	case d.RecordCount <= 0:
		return errors.New("marker has record_count <= 0")
	case d.ReceivedAt.IsZero():
		return errors.New("marker has no received_at")
	}
	return nil
}

// MetadataJSON is the ingest_metadata column value ("{}" when empty).
func (d DeferredBatch) MetadataJSON() string {
	if len(d.IngestMetadata) == 0 {
		return "{}"
	}
	b, err := json.Marshal(d.IngestMetadata)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// InsertPartnerBatchSQL is THE batch-row insert, shared by the doors
// (persistPartnerBatch) and the deferred sweeper so a re-indexed batch is
// byte-identical to one indexed at arrival. ON CONFLICT (id) DO NOTHING makes
// the sweeper safe on double-fire (two server tasks) and on a door insert that
// committed before its error surfaced. Args:
//
//	$1 id  $2 dataset_id  $3 partner_id  $4 s3_bucket  $5 s3_key  $6 record_count
//	$7 received_at  $8 ingest_metadata(json text)  $9 supply_class  $10 source_path
const InsertPartnerBatchSQL = `
		INSERT INTO partner_inbound_batches
		    (id, dataset_id, partner_id, s3_bucket, s3_key, record_count, status,
		     emergency_stopped, next_record_offset, received_at, ingest_metadata,
		     supply_class, source_path)
		VALUES ($1, $2, $3, $4, $5, $6, 'received', false, 0, $7, $8::jsonb,
		        NULLIF($9,''), NULLIF($10,''))
		ON CONFLICT (id) DO NOTHING
	`
