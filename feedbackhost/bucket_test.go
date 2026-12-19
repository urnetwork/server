// The feedback bucket against the shared in-memory cluster.
package main

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// An upload can never replace an existing object. A retry of a successful removal is harmless.
func TestFeedbackBucketPreservesCommittedBytes(t *testing.T) {
	store := sidecartest.NewFakeBlobs(nil, nil, nil, nil)
	cluster, err := store.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	bucket := &hostBucket{cluster: cluster}
	key := "feedback/100001/attempt"
	data := []byte("synthetic attachment")
	if err := bucket.Put(t.Context(), key, data, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := bucket.Put(t.Context(), key, []byte("different"), "text/plain"); !errors.Is(err, sidecar.ErrBlobPrecondition) {
		t.Fatalf("duplicate upload returned %v", err)
	}
	object, err := cluster.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := io.ReadAll(object.Body)
	object.Body.Close()
	if err != nil || !bytes.Equal(stored, data) {
		t.Fatal("stored bytes changed")
	}
	for range 2 {
		if err := bucket.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cluster.Head(t.Context(), key); !errors.Is(err, sidecar.ErrBlobNotFound) {
		t.Fatalf("removed object returned %v", err)
	}
}
