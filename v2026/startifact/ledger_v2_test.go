package startifact

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/minio/minio-go/v7"

	"github.com/urnetwork/server/v2026"
)

func ledgerObjectTestStore(t *testing.T) server.BlobStore {
	t.Helper()
	return server.NewLocalBlobStore(t.TempDir(), "test")
}

// Ledger objects are written once under their sha256 and read back verified.
// SV-3 (object immutability)
func TestLedgerObjectPutIfAbsentRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := ledgerObjectTestStore(t)
	object := []byte("account chunk")
	ref, err := PutLedgerObject(ctx, store, object)
	if err != nil {
		t.Fatal(err)
	}
	if ref != LedgerObjectRef(object) || !strings.HasPrefix(ref, "sha256:") || len(ref) != len("sha256:")+64 {
		t.Fatalf("reference %q", ref)
	}
	again, err := PutLedgerObject(ctx, store, object)
	if err != nil || again != ref {
		t.Fatalf("repeated put = %q, %v", again, err)
	}
	read, err := GetLedgerObject(ctx, store, ref)
	if err != nil || string(read) != string(object) {
		t.Fatalf("read %q, %v", read, err)
	}
	digest, err := ParseLedgerObjectRef(ref)
	if err != nil || LedgerObjectRef(object) != "sha256:"+strings.TrimPrefix(ref, "sha256:") || ledgerObjectKey(store, digest) != "test/st/v2/ledger/sha256/"+strings.TrimPrefix(ref, "sha256:") {
		t.Fatalf("parsed reference %x, %v", digest, err)
	}
}

// Every refusal of the object store, each triggered alone.
// SV-3 (object immutability)
func TestLedgerObjectRefusals(t *testing.T) {
	ctx := context.Background()
	store := ledgerObjectTestStore(t)
	object := []byte("provider chunk")
	ref := LedgerObjectRef(object)

	if _, err := PutLedgerObject(ctx, nil, object); err == nil || err.Error() != "server/blob store is unavailable" {
		t.Fatalf("nil store put: %v", err)
	}
	if _, err := GetLedgerObject(ctx, nil, ref); err == nil || err.Error() != "server/blob store is unavailable" {
		t.Fatalf("nil store get: %v", err)
	}
	if _, err := PutLedgerObject(ctx, store, make([]byte, MaximumLedgerObjectBytes+1)); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversize put: %v", err)
	}
	if _, err := GetLedgerObject(ctx, store, ref); !errors.Is(err, ErrLedgerObjectNotFound) {
		t.Fatalf("missing object: %v", err)
	}
	for _, malformed := range []string{
		strings.TrimPrefix(ref, "sha256:"),
		"sha512:" + strings.TrimPrefix(ref, "sha256:"),
		strings.ToUpper(ref[:7]) + ref[7:],
		"sha256:" + strings.ToUpper(strings.TrimPrefix(ref, "sha256:")),
		ref[:len(ref)-1],
		ref + "0",
		"sha256:" + strings.Repeat("g", 64),
	} {
		if _, err := GetLedgerObject(ctx, store, malformed); err == nil || errors.Is(err, ErrLedgerObjectNotFound) || !strings.Contains(err.Error(), "64 lowercase hex digits") {
			t.Fatalf("malformed reference %q: %v", malformed, err)
		}
	}

	// A key that already holds other bytes is never accepted or replaced.
	digest, _ := ParseLedgerObjectRef(ref)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("different bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, ledgerObjectKey(store, digest), other, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	if _, err := PutLedgerObject(ctx, store, object); err == nil || !strings.Contains(err.Error(), "already holds different bytes") {
		t.Fatalf("conflicting put: %v", err)
	}
	if _, err := GetLedgerObject(ctx, store, ref); err == nil || !strings.Contains(err.Error(), "does not match its reference") {
		t.Fatalf("corrupted object read: %v", err)
	}
}

// A store over another whose Get opens every key and leaves the failure to the
// first read, as MinIO's GetObject does: a missing key fails with NoSuchKey,
// and with readErr set every key fails with it.
type lazyReadLedgerStoreTest struct {
	server.BlobStore
	readErr error
}

func (self *lazyReadLedgerStoreTest) Get(ctx context.Context, key string) (io.ReadCloser, error) {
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

// A missing object is ErrLedgerObjectNotFound whether the store reports the
// missing key at the open or, as MinIO's GetObject does, at the first read,
// through the actual MinIO client too. A first read that fails otherwise is
// the read's error.
// SV-3 (object immutability)
func TestGetLedgerObjectMissingBehindLazyNotFound(t *testing.T) {
	object := []byte("a chunk")
	ref := LedgerObjectRef(object)
	stores := []struct {
		name  string
		store func(t *testing.T) server.BlobStore
	}{
		{"missing at the open", func(t *testing.T) server.BlobStore { return ledgerObjectTestStore(t) }},
		{"missing at the first read", func(t *testing.T) server.BlobStore {
			return &lazyReadLedgerStoreTest{BlobStore: ledgerObjectTestStore(t)}
		}},
		{"the actual MinIO client", func(t *testing.T) server.BlobStore { return newEvidenceContentS3Test(t).store(t) }},
	}
	for _, c := range stores {
		t.Run(c.name, func(t *testing.T) {
			store := c.store(t)
			if _, err := GetLedgerObject(t.Context(), store, ref); !errors.Is(err, ErrLedgerObjectNotFound) {
				t.Fatalf("a missing object read as %v", err)
			}
			if _, err := PutLedgerObject(t.Context(), store, object); err != nil {
				t.Fatal(err)
			}
			if read, err := GetLedgerObject(t.Context(), store, ref); err != nil || string(read) != string(object) {
				t.Fatalf("the object read back as %q: %v", read, err)
			}
		})
	}

	refused := minio.ErrorResponse{StatusCode: http.StatusForbidden, Code: "AccessDenied", Message: "synthetic refusal"}
	store := &lazyReadLedgerStoreTest{BlobStore: ledgerObjectTestStore(t), readErr: refused}
	if _, err := GetLedgerObject(t.Context(), store, ref); err == nil || errors.Is(err, ErrLedgerObjectNotFound) || !strings.Contains(err.Error(), "synthetic refusal") {
		t.Fatalf("a refused first read: %v", err)
	}
}
