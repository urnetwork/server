// The MinIO store's reaper capability (ReapableBlobStore): listing pages carry
// the write times MinIO lists, and a removal is one multi-object delete of
// keys inside the store's namespace, refused whole before any request when a
// key lies outside it. The peer is a synthetic S3 endpoint; all names and
// keys are synthetic.
package server

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// A store in bucket "uploads" with namespace "logs", through a client that
// sends each request once, against handler.
func newBlobReapTestStore(t *testing.T, handler http.HandlerFunc) *minioBlobStore {
	t.Helper()
	peer := httptest.NewServer(handler)
	t.Cleanup(peer.Close)
	endpoint, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := minio.New(endpoint.Host, &minio.Options{
		Creds:        credentials.NewStaticV4("access", "secret", ""),
		Secure:       false,
		Region:       "us-east-1",
		BucketLookup: minio.BucketLookupPath,
		MaxRetries:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &minioBlobStore{client: client, bucket: "uploads", prefix: "logs", authority: endpoint.Host}
}

func TestMinIOBlobStoreIsReapable(t *testing.T) {
	var store BlobStore = &minioBlobStore{}
	if _, ok := store.(ReapableBlobStore); !ok {
		t.Fatal("the MinIO store does not offer the reaper capability")
	}
}

// Only keys below the namespace, by plain non-empty segments, and at most one
// request's worth of them, may be removed.
func TestCheckBlobRemoveKeysRefusesKeysOutsideTheNamespace(t *testing.T) {
	for _, keys := range [][]string{
		nil,
		{"logs/network_a/feedback_b.zip"},
		{"logs/a", "logs/b/c.json"},
	} {
		if err := checkBlobRemoveKeys("logs", keys); err != nil {
			t.Errorf("keys %q refused: %v", keys, err)
		}
	}
	for _, key := range []string{
		"logs",
		"logs/",
		"logsarchive/a",
		"blob/logs/a",
		"/logs/a",
		"crash/2026-12-01/ios/a.json",
		"logs/../blob/main/x",
		"logs/./a",
		"logs//a",
		"logs/a/",
	} {
		if err := checkBlobRemoveKeys("logs", []string{"logs/ok", key}); err == nil {
			t.Errorf("key %q was admitted", key)
		}
	}
	if err := checkBlobRemoveKeys("", []string{"a/b"}); err == nil {
		t.Error("a store without a namespace may remove")
	}
	tooMany := make([]string, MaximumBlobRemoveObjects+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("logs/%d", i)
	}
	if err := checkBlobRemoveKeys("logs", tooMany); err == nil {
		t.Error("more keys than one request takes were admitted")
	}
	if err := checkBlobRemoveKeys("logs", tooMany[:MaximumBlobRemoveObjects]); err != nil {
		t.Errorf("one full request was refused: %v", err)
	}
}

// The page carries each object's LastModified, in UTC, and the request is the
// same bounded listing as ListPage's.
func TestMinIOBlobStoreListModifiedPageCarriesWriteTimes(t *testing.T) {
	var requestLock sync.Mutex
	queries := []url.Values{}
	store := newBlobReapTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		requestLock.Lock()
		queries = append(queries, r.URL.Query())
		requestLock.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>uploads</Name><Prefix>logs/</Prefix><KeyCount>3</KeyCount><MaxKeys>3</MaxKeys><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>
  <Contents><Key>logs/a.zip</Key><Size>10</Size><LastModified>2026-11-10T08:52:59.000Z</LastModified></Contents>
  <Contents><Key>logs/b.zip</Key><Size>20</Size><LastModified>2026-12-08T23:00:00.000Z</LastModified></Contents>
  <Contents><Key>logs/c.zip</Key><Size>30</Size><LastModified>2026-12-09T00:00:00.000Z</LastModified></Contents>
</ListBucketResult>`)
	})
	objects, more, err := store.ListModifiedPage(context.Background(), "logs/", "logs/0.zip", 2)
	if err != nil || !more || len(objects) != 2 {
		t.Fatalf("page = %+v more=%v err=%v", objects, more, err)
	}
	want := []BlobObjectModified{
		{Key: "logs/a.zip", Size: 10, LastModified: time.Date(2026, 11, 10, 8, 52, 59, 0, time.UTC)},
		{Key: "logs/b.zip", Size: 20, LastModified: time.Date(2026, 12, 8, 23, 0, 0, 0, time.UTC)},
	}
	for i := range want {
		if objects[i].Key != want[i].Key || objects[i].Size != want[i].Size || !objects[i].LastModified.Equal(want[i].LastModified) || objects[i].LastModified.Location() != time.UTC {
			t.Errorf("object %d = %+v, want %+v", i, objects[i], want[i])
		}
	}
	requestLock.Lock()
	defer requestLock.Unlock()
	if len(queries) != 1 || queries[0].Get("prefix") != "logs/" || queries[0].Get("start-after") != "logs/0.zip" || queries[0].Get("max-keys") != "3" || queries[0].Get("list-type") != "2" {
		t.Fatalf("list requests = %v", queries)
	}
	if _, _, err := store.ListModifiedPage(context.Background(), "logs/", "", 0); err == nil {
		t.Fatal("an empty page limit was accepted")
	}
}

// The multi-object delete document the peer received.
type blobReapDeleteRequest struct {
	XMLName xml.Name `xml:"Delete"`
	Objects []struct {
		Key string `xml:"Key"`
	} `xml:"Object"`
}

// One request names every key; removed holds the confirmed ones (a confirmed
// key the call did not name is ignored), and the error counts the refused one
// and carries its code, but names no key.
func TestMinIOBlobStoreRemoveObjectsSendsOneMultiDelete(t *testing.T) {
	var requestLock sync.Mutex
	requests := []blobReapDeleteRequest{}
	store := newBlobReapTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.URL.Query().Has("delete") || strings.Trim(r.URL.Path, "/") != "uploads" {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var request blobReapDeleteRequest
		if err := xml.Unmarshal(body, &request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requestLock.Lock()
		requests = append(requests, request)
		requestLock.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Deleted><Key>logs/a.zip</Key></Deleted>
  <Deleted><Key>logs/gone.zip</Key></Deleted>
  <Deleted><Key>blob/main/never-asked</Key></Deleted>
  <Error><Key>logs/b.zip</Key><Code>AccessDenied</Code><Message>synthetic refusal</Message></Error>
</DeleteResult>`)
	})
	removed, err := store.RemoveObjects(context.Background(), []string{"logs/a.zip", "logs/b.zip", "logs/gone.zip"})
	slices.Sort(removed)
	if !slices.Equal(removed, []string{"logs/a.zip", "logs/gone.zip"}) {
		t.Fatalf("removed = %q", removed)
	}
	var response minio.ErrorResponse
	if err == nil || !strings.Contains(err.Error(), "1 of 3 objects were not removed") || strings.Contains(err.Error(), "logs/") || !errors.As(err, &response) || response.Code != "AccessDenied" {
		t.Fatalf("err = %v", err)
	}
	requestLock.Lock()
	defer requestLock.Unlock()
	if len(requests) != 1 || len(requests[0].Objects) != 3 {
		t.Fatalf("delete requests = %+v", requests)
	}
	for i, key := range []string{"logs/a.zip", "logs/b.zip", "logs/gone.zip"} {
		if requests[0].Objects[i].Key != key {
			t.Errorf("request object %d = %q, want %q", i, requests[0].Objects[i].Key, key)
		}
	}
}

// A key outside the namespace refuses the whole call, and nothing is sent.
func TestMinIOBlobStoreRemoveObjectsRefusesForeignKeysWithoutARequest(t *testing.T) {
	var requestLock sync.Mutex
	requestCount := 0
	store := newBlobReapTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		requestLock.Lock()
		requestCount += 1
		requestLock.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, keys := range [][]string{
		{"logs/a.zip", "blob/main/stream/x"},
		{"crash/2026-12-01/ios/a.json"},
		{"logs/../st/v1/evidence/x"},
	} {
		removed, err := store.RemoveObjects(context.Background(), keys)
		if err == nil || len(removed) != 0 {
			t.Errorf("keys %q: removed %q err=%v", keys, removed, err)
		}
	}
	if removed, err := store.RemoveObjects(context.Background(), nil); err != nil || len(removed) != 0 {
		t.Errorf("an empty removal = %q %v", removed, err)
	}
	requestLock.Lock()
	defer requestLock.Unlock()
	if requestCount != 0 {
		t.Fatalf("%d requests were sent for refused removals", requestCount)
	}
}
