package handlers

// sn_evidence_missing_object_test.go — evidence read through an object store
// that reports a missing key at the first read, as MinIO's GetObject does.
// Every key and endpoint is synthetic.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/minio/minio-go/v7"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

// A store over another whose Get opens every key and leaves the failure to the
// first read, as MinIO's GetObject does: a key the other store has no object
// for fails with NoSuchKey, and with readErr set every key fails with it.
type lazyReadEvidenceStore struct {
	server.BlobStore
	readErr error
}

func (self *lazyReadEvidenceStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if self.readErr != nil {
		return io.NopCloser(iotest.ErrReader(self.readErr)), nil
	}
	reader, err := self.BlobStore.Get(ctx, key)
	if server.IsBlobNotFound(err) {
		missing := minio.ErrorResponse{StatusCode: http.StatusNotFound, Code: minio.NoSuchKey, Message: "The specified key does not exist."}
		return io.NopCloser(iotest.ErrReader(missing)), nil
	}
	return reader, err
}

// The actual MinIO client against an endpoint that holds no object.
func newEmptyMinioEvidenceStore(t *testing.T) server.BlobStore {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
	}))
	t.Cleanup(endpoint.Close)
	store, err := server.NewBlobStore(&server.BlobStoreConfig{
		Authority: strings.TrimPrefix(endpoint.URL, "http://"), Bucket: "synthetic", Prefix: "blob",
		AccessKey: "synthetic-access", SecretKey: "synthetic-secret", Region: server.DefaultBlobRegion,
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// An evidence hash the store holds no object for is 404 at both evidence
// routes, whether the store reports the missing key at the open or at the first
// read, through the actual MinIO client too: the validator and the claim readers
// treat a 5xx as a store that may answer later, and wait for it. A first read
// that fails otherwise is still a 502.
func TestSnEvidenceMissingObjectIsNotFoundBehindALazyStore(t *testing.T) {
	configureSnEvidenceHandler(t)
	hash := "sha256:" + strings.Repeat("ff", 32)
	evidence := "/sn/evidence?hash=" + hash
	history := "/sn/evidence/history?deployment_id=test-deployment&netuid=7&kind=scenario-result&run_id=run-1&hash=" + url.QueryEscape(hash)
	statuses := func(store server.BlobStore) (int, int) {
		previousLoad := loadSnEvidenceBlobStore
		loadSnEvidenceBlobStore = func() (server.BlobStore, bool) { return store, true }
		defer func() { loadSnEvidenceBlobStore = previousLoad }()
		return serveSnEvidence(http.MethodGet, evidence, nil).Code, serveSnEvidenceHistory(history).Code
	}
	for _, c := range []struct {
		name  string
		store server.BlobStore
	}{
		{"missing at the open", server.NewLocalBlobStore(t.TempDir(), "blob")},
		{"missing at the first read", &lazyReadEvidenceStore{BlobStore: server.NewLocalBlobStore(t.TempDir(), "blob")}},
		{"the actual MinIO client", newEmptyMinioEvidenceStore(t)},
	} {
		if one, run := statuses(c.store); one != http.StatusNotFound || run != http.StatusNotFound {
			t.Errorf("%s: evidence %d and history %d, want 404 and 404", c.name, one, run)
		}
	}
	refused := minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "synthetic refusal"}
	if one, run := statuses(&lazyReadEvidenceStore{BlobStore: server.NewLocalBlobStore(t.TempDir(), "blob"), readErr: refused}); one != http.StatusBadGateway || run != http.StatusBadGateway {
		t.Errorf("a refused first read: evidence %d and history %d, want 502 and 502", one, run)
	}
}

// Evidence that is stored reads back through the lazy store.
func TestSnEvidenceStoredObjectReadsThroughALazyStore(t *testing.T) {
	config, artifactKey := configureSnEvidenceHandler(t)
	published := serveSnEvidence(http.MethodPost, "/sn/evidence", mustEncodeSnEvidence(t, signedSnEvidence(t, config, artifactKey)))
	if published.Code != http.StatusOK {
		t.Fatalf("publish status = %d, body = %s", published.Code, published.Body.String())
	}
	hash := mustSnEvidenceHash(t, published)
	store, ok := server.LoadBlobStore()
	if !ok {
		t.Fatal("configured test blob store is unavailable")
	}
	previousLoad := loadSnEvidenceBlobStore
	loadSnEvidenceBlobStore = func() (server.BlobStore, bool) { return &lazyReadEvidenceStore{BlobStore: store}, true }
	t.Cleanup(func() { loadSnEvidenceBlobStore = previousLoad })
	if response := serveSnEvidence(http.MethodGet, "/sn/evidence?hash="+url.QueryEscape(hash), nil); response.Code != http.StatusOK {
		t.Fatalf("stored evidence status = %d, body = %s", response.Code, response.Body.String())
	}
}

func mustEncodeSnEvidence(t *testing.T, evidence *startifact.EvidenceEnvelope) []byte {
	t.Helper()
	encoded, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func mustSnEvidenceHash(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var published startifact.Published
	if err := json.Unmarshal(response.Body.Bytes(), &published); err != nil {
		t.Fatal(err)
	}
	return published.ContentHash
}
