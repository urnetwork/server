package controller

// st_ledger_v2_recovery_record_test.go — a recovery source epoch's record read
// through an object store that reports a missing key at the first read, as
// MinIO's GetObject does: an in-memory store whose reader fails with
// NoSuchKey, and the actual MinIO client against a synthetic S3 endpoint.
// Every key and endpoint is synthetic.

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"

	"github.com/urnetwork/server/v2026"
)

// MinIO's answer to a GET of a key that holds no object.
var blobNoSuchKeyTest = minio.ErrorResponse{StatusCode: http.StatusNotFound, Code: minio.NoSuchKey, Message: "The specified key does not exist."}

// A store over another whose Get opens every key and leaves the failure to the
// first read, as MinIO's GetObject does: a key the other store has no object
// for fails with NoSuchKey, and with readErr set every key fails with it.
type lazyReadBlobStore struct {
	server.BlobStore
	readErr error
}

func (self *lazyReadBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if self.readErr != nil {
		return io.NopCloser(failingBlobReaderTest{err: self.readErr}), nil
	}
	reader, err := self.BlobStore.Get(ctx, key)
	if server.IsBlobNotFound(err) {
		return io.NopCloser(failingBlobReaderTest{err: blobNoSuchKeyTest}), nil
	}
	return reader, err
}

// A reader whose every read fails with err.
type failingBlobReaderTest struct {
	err error
}

func (self failingBlobReaderTest) Read([]byte) (int, error) {
	return 0, self.err
}

// A source epoch that is not recorded yet has no record, whether the store
// reports the missing key at the open or at the first read; then the record
// written reads back. A first read that fails otherwise is still an error.
func TestStLedgerV2RecoveryRecordMissingBehindLazyNotFound(t *testing.T) {
	cfg := ledgerV2TestConfig()
	chunks := []string{"sha256:" + strings.Repeat("ab", 32)}
	t.Cleanup(func() { SetStLedgerV2ObjectStore(nil) })
	stores := []struct {
		name  string
		store func(t *testing.T) server.BlobStore
	}{
		{"missing at the open", func(t *testing.T) server.BlobStore {
			return server.NewLocalBlobStore(t.TempDir(), "test")
		}},
		{"missing at the first read", func(t *testing.T) server.BlobStore {
			return &lazyReadBlobStore{BlobStore: server.NewLocalBlobStore(t.TempDir(), "test")}
		}},
		{"the actual MinIO client", func(t *testing.T) server.BlobStore {
			return newStClientKeyEvidenceS3Test(t, 0, 0).store(t)
		}},
	}
	for _, c := range stores {
		t.Run(c.name, func(t *testing.T) {
			SetStLedgerV2ObjectStore(c.store(t))
			record, err := stLedgerV2ReadRecoveryRecord(t.Context(), cfg, 3)
			if err != nil || record != nil {
				t.Fatalf("epoch 3, not recorded yet, read as %+v: %v", record, err)
			}
			if err := stLedgerV2WriteRecoveryRecord(t.Context(), cfg, 3, chunks); err != nil {
				t.Fatal(err)
			}
			record, err = stLedgerV2ReadRecoveryRecord(t.Context(), cfg, 3)
			if err != nil || record == nil || !slices.Equal(record.ProviderChunks, chunks) {
				t.Fatalf("epoch 3's record read back as %+v: %v", record, err)
			}
		})
	}

	refused := minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "synthetic refusal"}
	SetStLedgerV2ObjectStore(&lazyReadBlobStore{BlobStore: server.NewLocalBlobStore(t.TempDir(), "test"), readErr: refused})
	if record, err := stLedgerV2ReadRecoveryRecord(t.Context(), cfg, 3); record != nil || minio.ToErrorResponse(err).Code != "AccessDenied" {
		t.Fatalf("a refused first read read as %+v: %v", record, err)
	}
}
