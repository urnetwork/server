package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// The api's answer at GET /blocker/update (blocker_update_origin.go): only a
// downloaded copy that verifies under a trusted key is served, an older one
// never replaces it, and without the production key nothing is downloaded.
// Downloads are injected; keys come from fixed test seeds, never production.

var blockerUpdateOriginTestNow = time.Unix(1_800_000_000, 0).UTC()

func blockerUpdateOriginTestKey(seed byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
}

func blockerUpdateOriginTestFile(t *testing.T, privateKey ed25519.PrivateKey, version int64) []byte {
	t.Helper()
	payload, err := connect.EncodeBlockerUpdatePayload(&connect.BlockerUpdateTables{
		Version:     version,
		Pepper:      strings.Repeat("o", 32),
		HostBuckets: strings.Repeat("\x00", 257*4),
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err := connect.SignBlockerUpdate(payload, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

type blockerUpdateOriginTestDownloads struct {
	files [][]byte
	errs  []error
	count int
}

func (self *blockerUpdateOriginTestDownloads) download(ctx context.Context, sourceUrl string, maxBytes int) ([]byte, error) {
	i := min(self.count, len(self.files)-1)
	self.count += 1
	return self.files[i], self.errs[i]
}

func newBlockerUpdateOriginTestCache(publicKeys []ed25519.PublicKey, downloads *blockerUpdateOriginTestDownloads) *blockerUpdateOriginCache {
	return &blockerUpdateOriginCache{
		settings:   defaultBlockerUpdateOriginSettings(),
		publicKeys: publicKeys,
		download:   downloads.download,
	}
}

func blockerUpdateOriginTestGet(cache *blockerUpdateOriginCache, now time.Time, query string, ifNoneMatch string) (*httptest.ResponseRecorder, string) {
	r := httptest.NewRequest(http.MethodGet, "/blocker/update"+query, nil)
	if ifNoneMatch != "" {
		r.Header.Set("If-None-Match", ifNoneMatch)
	}
	w := httptest.NewRecorder()
	outcome := cache.serve(w, r, now)
	return w, outcome
}

// Without the production key compiled into connect the route answers 404 and
// downloads nothing.
func TestBlockerUpdateOriginInertWithoutKey(t *testing.T) {
	downloads := &blockerUpdateOriginTestDownloads{files: [][]byte{nil}, errs: []error{errors.New("unused")}}
	cache := newBlockerUpdateOriginTestCache(nil, downloads)
	w, outcome := blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow, "", "")
	connect.AssertEqual(t, http.StatusNotFound, w.Code)
	connect.AssertEqual(t, blockerUpdateOriginDisabled, outcome)
	connect.AssertEqual(t, 0, downloads.count)

	if len(connect.BlockerUpdatePublicKeys()) == 0 {
		w := httptest.NewRecorder()
		ServeBlockerUpdate(w, httptest.NewRequest(http.MethodGet, "/blocker/update", nil))
		connect.AssertEqual(t, http.StatusNotFound, w.Code)
	}
}

// A verified copy is served as is, with its etag; a caller that holds its
// version, or names its etag, gets 304.
func TestBlockerUpdateOriginServesVerifiedCopy(t *testing.T) {
	privateKey := blockerUpdateOriginTestKey(1)
	file := blockerUpdateOriginTestFile(t, privateKey, 200)
	downloads := &blockerUpdateOriginTestDownloads{files: [][]byte{file}, errs: []error{nil}}
	cache := newBlockerUpdateOriginTestCache([]ed25519.PublicKey{privateKey.Public().(ed25519.PublicKey)}, downloads)

	w, outcome := blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow, "", "")
	connect.AssertEqual(t, http.StatusOK, w.Code)
	connect.AssertEqual(t, blockerUpdateOriginServed, outcome)
	connect.AssertEqual(t, true, bytes.Equal(file, w.Body.Bytes()))
	digest := sha256.Sum256(file)
	etag := `"` + hex.EncodeToString(digest[:]) + `"`
	connect.AssertEqual(t, etag, w.Header().Get("ETag"))
	connect.AssertEqual(t, "application/octet-stream", w.Header().Get("Content-Type"))
	connect.AssertEqual(t, "public, max-age=300", w.Header().Get("Cache-Control"))
	connect.AssertEqual(t, strconv.Itoa(len(file)), w.Header().Get("Content-Length"))

	for query, want := range map[string]int{
		"?version=200":     http.StatusNotModified,
		"?version=900":     http.StatusNotModified,
		"?version=199":     http.StatusOK,
		"?version=0":       http.StatusOK,
		"?version=garbage": http.StatusOK,
	} {
		w, _ := blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow, query, "")
		if w.Code != want {
			t.Errorf("%s: %d, want %d", query, w.Code, want)
		}
		if want == http.StatusNotModified && w.Body.Len() != 0 {
			t.Errorf("%s: a 304 with a body", query)
		}
	}
	w, outcome = blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow, "", etag)
	connect.AssertEqual(t, http.StatusNotModified, w.Code)
	connect.AssertEqual(t, blockerUpdateOriginNotModified, outcome)
	// one download serves every request within the interval
	connect.AssertEqual(t, 1, downloads.count)
}

// The process keeps the newest copy that verifies: a bad signature, an older
// or a far-future version, a failed download or nothing published keep the
// copy at hand, and a newer verified copy replaces it.
func TestBlockerUpdateOriginKeepsNewestVerifiedCopy(t *testing.T) {
	privateKey := blockerUpdateOriginTestKey(1)
	otherKey := blockerUpdateOriginTestKey(2)
	v200 := blockerUpdateOriginTestFile(t, privateKey, 200)
	badSignature := bytes.Clone(v200)
	badSignature[len(badSignature)-1] ^= 0x01
	// read on the fifth request, four intervals on
	settings := defaultBlockerUpdateOriginSettings()
	future := blockerUpdateOriginTestNow.Add(4*settings.ReadInterval+settings.MaxFutureSkew).Unix() + 1
	v300 := blockerUpdateOriginTestFile(t, privateKey, 300)
	downloads := &blockerUpdateOriginTestDownloads{
		files: [][]byte{
			v200,
			badSignature,
			blockerUpdateOriginTestFile(t, otherKey, 400),
			blockerUpdateOriginTestFile(t, privateKey, 150),
			blockerUpdateOriginTestFile(t, privateKey, future),
			nil,
			nil,
			v300,
		},
		errs: []error{nil, nil, nil, nil, nil, errors.New("unreachable"), errBlockerUpdateOriginNotPublished, nil},
	}
	cache := newBlockerUpdateOriginTestCache([]ed25519.PublicKey{privateKey.Public().(ed25519.PublicKey)}, downloads)
	now := blockerUpdateOriginTestNow
	for i, want := range [][]byte{v200, v200, v200, v200, v200, v200, v200, v300} {
		w, _ := blockerUpdateOriginTestGet(cache, now, "", "")
		if w.Code != http.StatusOK || !bytes.Equal(want, w.Body.Bytes()) {
			t.Fatalf("download %d: served %d with the wrong copy", i, w.Code)
		}
		now = now.Add(cache.settings.ReadInterval)
	}
	connect.AssertEqual(t, 8, downloads.count)
}

// With no verified copy yet the answer is 404, and the next download is an
// interval away.
func TestBlockerUpdateOriginAbsentUntilVerified(t *testing.T) {
	privateKey := blockerUpdateOriginTestKey(1)
	downloads := &blockerUpdateOriginTestDownloads{
		files: [][]byte{nil, blockerUpdateOriginTestFile(t, privateKey, 200)},
		errs:  []error{errBlockerUpdateOriginNotPublished, nil},
	}
	cache := newBlockerUpdateOriginTestCache([]ed25519.PublicKey{privateKey.Public().(ed25519.PublicKey)}, downloads)
	w, outcome := blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow, "", "")
	connect.AssertEqual(t, http.StatusNotFound, w.Code)
	connect.AssertEqual(t, blockerUpdateOriginAbsent, outcome)
	w, _ = blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow.Add(cache.settings.ReadInterval-time.Second), "", "")
	connect.AssertEqual(t, http.StatusNotFound, w.Code)
	connect.AssertEqual(t, 1, downloads.count)
	w, _ = blockerUpdateOriginTestGet(cache, blockerUpdateOriginTestNow.Add(cache.settings.ReadInterval), "", "")
	connect.AssertEqual(t, http.StatusOK, w.Code)
	connect.AssertEqual(t, 2, downloads.count)
}

// The download follows a redirect, reports a missing list as not published,
// and never reads past the size limit.
func TestDownloadBlockerUpdate(t *testing.T) {
	asset := []byte("signed list bytes")
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/asset", http.StatusFound)
	})
	mux.HandleFunc("/asset", func(w http.ResponseWriter, r *http.Request) {
		w.Write(asset)
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/error", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/streamed", func(w http.ResponseWriter, r *http.Request) {
		// no Content-Length: the limit holds while reading
		w.(http.Flusher).Flush()
		w.Write(bytes.Repeat([]byte{1}, 64))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx := context.Background()

	file, err := downloadBlockerUpdate(ctx, server.URL+"/latest", 1024)
	if err != nil || !bytes.Equal(asset, file) {
		t.Fatalf("download through the redirect: %q, %v", file, err)
	}
	if _, err := downloadBlockerUpdate(ctx, server.URL+"/missing", 1024); !errors.Is(err, errBlockerUpdateOriginNotPublished) {
		t.Fatalf("missing asset: %v", err)
	}
	if _, err := downloadBlockerUpdate(ctx, server.URL+"/error", 1024); err == nil {
		t.Fatal("a 503 downloaded")
	}
	if _, err := downloadBlockerUpdate(ctx, server.URL+"/asset", len(asset)-1); err == nil {
		t.Fatal("an asset over the limit downloaded")
	}
	if _, err := downloadBlockerUpdate(ctx, server.URL+"/streamed", 63); err == nil {
		t.Fatal("a streamed asset over the limit downloaded")
	}
	if file, err := downloadBlockerUpdate(ctx, server.URL+"/streamed", 64); err != nil || len(file) != 64 {
		t.Fatalf("a streamed asset at the limit: %d bytes, %v", len(file), err)
	}
}

// The api reads the list where the block-list release publishes it: https on
// apt.ur.io under blocker/v1/, beside the apt repository, which apt never
// reads. It is never a GitHub release, since the provider updater reads the
// latest urnetwork/build release.
func TestBlockerUpdateOriginSource(t *testing.T) {
	sourceUrl, err := url.Parse(defaultBlockerUpdateOriginSettings().SourceUrl)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, "https", sourceUrl.Scheme)
	connect.AssertEqual(t, "apt.ur.io", sourceUrl.Host)
	connect.AssertEqual(t, "/blocker/v1/urnetwork-blocker-update.bin", sourceUrl.Path)
	connect.AssertEqual(t, "", sourceUrl.RawQuery)
}
