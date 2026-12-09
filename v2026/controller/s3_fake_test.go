// A synthetic S3 endpoint and the legacy flat content key, shared by tests
// that run the actual MinIO client against a fake bucket (provider work,
// ledger v2 recovery, client-key evidence retention). They lived beside the
// client-key evidence writer, which registrations no longer use (2026-12-08).
package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

// A synthetic S3 endpoint with MinIO's admission: a fixed request pool, and
// 429 TooManyRequests at once for a request that finds it full.
type stClientKeyEvidenceS3Test struct {
	server *httptest.Server

	stateLock sync.Mutex
	objects   map[string][]byte
	pool      int
	admitted  int
	latency   time.Duration
	// admitted creates wait for it to close; nil passes
	gate chan struct{}
	// creates waiting for the gate
	held     int
	arrivals int
	// the most requests the endpoint held at once, refused ones included
	maxArrivals int
	requests    []stClientKeyEvidenceS3RequestTest
	locations   int
}

type stClientKeyEvidenceS3RequestTest struct {
	method string
	status int
	start  time.Time
	end    time.Time
}

func newStClientKeyEvidenceS3Test(t testing.TB, pool int, latency time.Duration) *stClientKeyEvidenceS3Test {
	t.Helper()
	fake := &stClientKeyEvidenceS3Test{objects: map[string][]byte{}, pool: pool, latency: latency}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (self *stClientKeyEvidenceS3Test) authority() string {
	return strings.TrimPrefix(self.server.URL, "http://")
}

func (self *stClientKeyEvidenceS3Test) store(t testing.TB) server.BlobStore {
	t.Helper()
	store, err := server.NewBlobStore(&server.BlobStoreConfig{Authority: self.authority(), Bucket: "synthetic", Prefix: "blob", AccessKey: "synthetic-access", SecretKey: "synthetic-secret", Region: server.DefaultBlobRegion})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func (self *stClientKeyEvidenceS3Test) serve(w http.ResponseWriter, r *http.Request) {
	request := stClientKeyEvidenceS3RequestTest{method: r.Method, start: time.Now()}
	refuse := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.arrivals++
		self.maxArrivals = max(self.maxArrivals, self.arrivals)
		if r.URL.Query().Has("location") {
			self.locations++
		}
		if 0 < self.pool && self.pool <= self.admitted {
			return true
		}
		self.admitted++
		return false
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.arrivals--
		if !refuse {
			self.admitted--
		}
		request.end = time.Now()
		self.requests = append(self.requests, request)
	}()
	var reader io.Reader = r.Body
	if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		reader = httputil.NewChunkedReader(r.Body)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		request.status = http.StatusBadRequest
		http.Error(w, "synthetic body read failed", request.status)
		return
	}
	writeXml := func(status int, content string) {
		request.status = status
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, content)
	}
	if refuse {
		writeXml(http.StatusTooManyRequests, `<Error><Code>TooManyRequests</Code><Message>Please reduce your request rate</Message></Error>`)
		return
	}
	time.Sleep(self.latency)
	path := strings.TrimPrefix(r.URL.Path, "/")
	switch r.Method {
	case http.MethodPut:
		gate := func() chan struct{} {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.gate != nil {
				self.held++
			}
			return self.gate
		}()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
			}
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.held--
			}()
		}
		created := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if _, ok := self.objects[path]; ok && r.Header.Get("If-None-Match") == "*" {
				return false
			}
			self.objects[path] = body
			return true
		}()
		if !created {
			writeXml(http.StatusPreconditionFailed, `<Error><Code>PreconditionFailed</Code><Message>exists</Message></Error>`)
			return
		}
		request.status = http.StatusOK
		w.Header().Set("ETag", `"synthetic"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		content, ok := func() ([]byte, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			content, ok := self.objects[path]
			return content, ok
		}()
		if !ok {
			writeXml(http.StatusNotFound, `<Error><Code>NoSuchKey</Code><Message>none</Message></Error>`)
			return
		}
		request.status = http.StatusOK
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"synthetic"`)
		_, _ = w.Write(content)
	default:
		writeXml(http.StatusBadRequest, `<Error><Code>InvalidRequest</Code><Message>unexpected</Message></Error>`)
	}
}

// Holds every admitted create until gate closes.
func (self *stClientKeyEvidenceS3Test) holdCreates(gate chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.gate = gate
}

// Waits until n creates are held at the gate, failing at the deadline.
func (self *stClientKeyEvidenceS3Test) awaitHeld(t testing.TB, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		held := func() int {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.held
		}()
		if n <= held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the endpoint never held %d creates", n)
		}
		time.Sleep(time.Millisecond)
	}
}

// Requests by method.
func (self *stClientKeyEvidenceS3Test) methods() (puts int, gets int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, request := range self.requests {
		switch request.method {
		case http.MethodPut:
			puts++
		case http.MethodGet:
			gets++
		}
	}
	return puts, gets
}

func (self *stClientKeyEvidenceS3Test) object(path string) ([]byte, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	content, ok := self.objects[path]
	return content, ok
}

func (self *stClientKeyEvidenceS3Test) census() (requests []stClientKeyEvidenceS3RequestTest, maxArrivals int, locations int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]stClientKeyEvidenceS3RequestTest(nil), self.requests...), self.maxArrivals, self.locations
}

// The legacy flat key of content written before the sharded layout under
// store: the last of the content's store-relative keys, in read order.
func stLegacyEvidenceContentKeyTest(t testing.TB, store server.BlobStore, contentHash string) string {
	t.Helper()
	suffixes, err := startifact.EvidenceContentKeySuffixes(contentHash)
	if err != nil {
		t.Fatal(err)
	}
	return path.Join(store.Prefix(), suffixes[len(suffixes)-1])
}
