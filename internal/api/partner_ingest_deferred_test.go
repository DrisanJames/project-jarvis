package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/ignite/sparkpost-monitor/internal/dataingest"
)

// recordingS3 200s every PUT except, when failDeferred is set, PUTs under
// deferred/ — and records each PUT path + body.
type recordingS3 struct {
	mu           sync.Mutex
	paths        []string
	bodies       map[string][]byte
	failDeferred bool
}

func newRecordingS3(t *testing.T, failDeferred bool) (*PartnerIngestS3Client, *recordingS3) {
	t.Helper()
	rec := &recordingS3{bodies: map[string][]byte{}, failDeferred: failDeferred}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.paths = append(rec.paths, r.URL.Path)
		rec.bodies[r.URL.Path] = b
		rec.mu.Unlock()
		if rec.failDeferred && strings.Contains(r.URL.Path, "/deferred/") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("ETag", `"x"`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(ts.URL), Region: "us-west-2", UsePathStyle: true,
		Credentials:      aws.AnonymousCredentials{},
		RetryMaxAttempts: 1,
	})
	return &PartnerIngestS3Client{client: client, bucket: "test-bucket", region: "us-west-2"}, rec
}

func (r *recordingS3) deferredPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, p := range r.paths {
		if strings.Contains(p, "/deferred/") {
			out = append(out, p)
		}
	}
	return out
}

// Defect 1 regression: the index INSERT fails → a deferred marker carrying the
// exact row is written, and the partner gets 202 batch_indexing_deferred.
func TestPartnerAPIDoor_IndexFailureWritesDeferredMarker(t *testing.T) {
	db, mock := newPartnerMockDB(t)
	mock.ExpectExec(rawSampleInsertRe).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO partner_inbound_batches`).WillReturnError(errors.New("canceling statement due to statement timeout"))

	s3c, rec := newRecordingS3(t, false)
	h := NewPartnerIngestHandler(db, s3c)
	w := httptest.NewRecorder()
	h.HandlePostRecords(w, newRawSampleAuthedRequest(`{"records":[{"email":"a@b.com"}]}`, "application/json"))

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "batch_indexing_deferred")
	dp := rec.deferredPaths()
	require.Len(t, dp, 1, "exactly one deferred marker must be written")
	require.True(t, strings.HasPrefix(dp[0], "/test-bucket/deferred/") && strings.HasSuffix(dp[0], ".json"), dp[0])

	var m dataingest.DeferredBatch
	require.NoError(t, json.Unmarshal(rec.bodies[dp[0]], &m))
	require.NoError(t, m.Validate())
	require.Equal(t, "d-id", m.DatasetID)
	require.Equal(t, "p-id", m.PartnerID)
	require.Equal(t, 1, m.RecordCount)
	require.Equal(t, "door", m.DeferredBy)
	require.True(t, strings.HasPrefix(m.S3Key, "partners/attribits/attribits-heloc/"), m.S3Key)
	require.Equal(t, dataingest.DeferredKey(m.BatchID), strings.TrimPrefix(dp[0], "/test-bucket/"))
	require.NotContains(t, string(rec.bodies[dp[0]]), "a@b.com", "a marker never carries an address")
}

// NEGATIVE CONTROL: index INSERT fails AND the marker cannot be written →
// nothing would ever read the object, so the door must NOT answer 202.
func TestPartnerAPIDoor_IndexAndMarkerFailureIsNot202(t *testing.T) {
	db, mock := newPartnerMockDB(t)
	mock.ExpectExec(rawSampleInsertRe).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO partner_inbound_batches`).WillReturnError(errors.New("connection refused"))

	s3c, _ := newRecordingS3(t, true)
	h := NewPartnerIngestHandler(db, s3c)
	w := httptest.NewRecorder()
	h.HandlePostRecords(w, newRawSampleAuthedRequest(`{"records":[{"email":"a@b.com"}]}`, "application/json"))
	require.NotEqual(t, http.StatusAccepted, w.Code, "a batch nothing can pick up must not be acknowledged: %s", w.Body.String())
	require.Equal(t, http.StatusBadGateway, w.Code)
}

// Happy path: insert succeeds → no marker.
func TestPartnerAPIDoor_IndexSuccessWritesNoMarker(t *testing.T) {
	db, mock := newPartnerMockDB(t)
	mock.ExpectExec(rawSampleInsertRe).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO partner_inbound_batches[\s\S]*ON CONFLICT \(id\) DO NOTHING`).WillReturnResult(sqlmock.NewResult(0, 1))
	s3c, rec := newRecordingS3(t, false)
	h := NewPartnerIngestHandler(db, s3c)
	w := httptest.NewRecorder()
	h.HandlePostRecords(w, newRawSampleAuthedRequest(`{"records":[{"email":"a@b.com"}]}`, "application/json"))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"accepted":true`)
	require.Empty(t, rec.deferredPaths())
}
