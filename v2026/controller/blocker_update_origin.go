package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The api's answer at `GET /blocker/update`: the signed list of the apps'
// blocker network updates (connect ip_blocker_update.go and blocker/README.md,
// "Network updates").
//
// The block-list release, which the owner runs by hand and which is not part of
// the nightly, publishes the signed list at one fixed URL on apt.ur.io, under
// blocker/v1/. apt never reads that path, and no updater does. Each api
// process downloads the list from there at most once every ReadInterval and
// keeps the newest copy that verifies under the key compiled into connect. The
// apps fetch the list here, through the transport and fallbacks of every api
// call, and never from the storage host. A download that fails, does not
// verify, is stamped too far ahead or is not newer keeps the copy at hand.
// Until connect has the production key the route answers 404 and nothing is
// downloaded.
//
// The download belongs to the process, not to the request that found it due:
// a caller that goes away does not cancel it, it has its own bound, and no
// lock is held across it, so every other request is answered at once from the
// copy at hand. The copy is public and the same for every caller; a request
// names no account and no host.

type blockerUpdateOriginSettings struct {
	// the latest signed list, as the block-list release publishes it
	SourceUrl string
	// How long one process serves its copy before downloading again. Apps
	// check daily, so a quarter hour keeps a new list close behind its
	// release.
	ReadInterval time.Duration
	// The bound of one download; the copy at hand is served meanwhile.
	ReadTimeout time.Duration
	// How long a caller or a cache may keep an answer.
	CacheMaxAge time.Duration
	// The largest file accepted, as the apps accept it.
	MaxFileBytes int
	// A copy stamped further than this past the server clock is refused, as
	// the apps refuse it, so it cannot become a copy no later one replaces.
	MaxFutureSkew time.Duration
}

// Where the block-list release publishes the latest signed list: the
// apt.ur.io storage, beside the apt repository. The release refuses to
// publish anywhere else, and never to a release that an updater reads.
const blockerUpdateSourceUrl = "https://apt.ur.io/blocker/v1/urnetwork-blocker-update.bin"

func defaultBlockerUpdateOriginSettings() *blockerUpdateOriginSettings {
	clientSettings := connect.DefaultBlockerUpdateSettings()
	return &blockerUpdateOriginSettings{
		SourceUrl:     blockerUpdateSourceUrl,
		ReadInterval:  15 * time.Minute,
		ReadTimeout:   30 * time.Second,
		CacheMaxAge:   5 * time.Minute,
		MaxFileBytes:  clientSettings.MaxFileBytes,
		MaxFutureSkew: clientSettings.MaxFutureSkew,
	}
}

// The answers, the fixed label set of the counter.
const (
	blockerUpdateOriginServed      = "served"
	blockerUpdateOriginNotModified = "not_modified"
	blockerUpdateOriginDisabled    = "disabled"
	blockerUpdateOriginAbsent      = "absent"
)

var blockerUpdateOriginResponsesCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "blocker_update",
	Name:      "origin_responses_total",
	Help:      "Answers at the blocker's signed list path by outcome",
}, []string{"outcome"})

func init() {
	prometheus.MustRegister(blockerUpdateOriginResponsesCounter)
}

var errBlockerUpdateOriginNotPublished = errors.New("no signed blocker list is published")

// One verified copy of the signed list.
type blockerUpdateOriginCopy struct {
	file    []byte
	version int64
	etag    string
}

type blockerUpdateOriginCache struct {
	settings *blockerUpdateOriginSettings
	// the keys a copy must verify under; empty answers 404 and downloads
	// nothing
	publicKeys []ed25519.PublicKey
	download   func(ctx context.Context, sourceUrl string, maxBytes int) ([]byte, error)

	stateLock sync.Mutex
	copy      *blockerUpdateOriginCopy
	// when a download last started, whatever it answered
	readAt time.Time
}

var blockerUpdateOrigin = &blockerUpdateOriginCache{
	settings:   defaultBlockerUpdateOriginSettings(),
	publicKeys: connect.BlockerUpdatePublicKeys(),
	download:   downloadBlockerUpdate,
}

// Answers `GET /blocker/update`: the newest verified copy of the signed list,
// 304 when it is not newer than the caller's `version` or its `If-None-Match`
// names it, and 404 while there is none.
func ServeBlockerUpdate(w http.ResponseWriter, r *http.Request) {
	outcome := blockerUpdateOrigin.serve(w, r, server.NowUtc())
	blockerUpdateOriginResponsesCounter.WithLabelValues(outcome).Inc()
}

func (self *blockerUpdateOriginCache) serve(w http.ResponseWriter, r *http.Request, now time.Time) string {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if len(self.publicKeys) == 0 {
		http.NotFound(w, r)
		return blockerUpdateOriginDisabled
	}
	if self.claimRead(now) {
		self.read(r.Context(), now)
	}
	held := self.current()
	if held == nil {
		http.NotFound(w, r)
		return blockerUpdateOriginAbsent
	}
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(self.settings.CacheMaxAge/time.Second)))
	w.Header().Set("ETag", held.etag)
	// the caller already holds this version or a newer one
	if version, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64); err == nil && held.version <= version {
		w.WriteHeader(http.StatusNotModified)
		return blockerUpdateOriginNotModified
	}
	if blockerUpdateEtagMatches(r.Header.Get("If-None-Match"), held.etag) {
		w.WriteHeader(http.StatusNotModified)
		return blockerUpdateOriginNotModified
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(held.file)))
	w.WriteHeader(http.StatusOK)
	w.Write(held.file)
	return blockerUpdateOriginServed
}

// Whether a download is due at now; the caller that gets true does it.
func (self *blockerUpdateOriginCache) claimRead(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.readAt.IsZero() && now.Sub(self.readAt) < self.settings.ReadInterval {
		return false
	}
	self.readAt = now
	return true
}

// One download, with no lock held. Only a newer copy that verifies replaces
// the copy at hand.
func (self *blockerUpdateOriginCache) read(ctx context.Context, now time.Time) {
	readCtx, readCancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.ReadTimeout)
	defer readCancel()
	file, err := self.download(readCtx, self.settings.SourceUrl, self.settings.MaxFileBytes)
	if err != nil {
		if !errors.Is(err, errBlockerUpdateOriginNotPublished) {
			glog.Infof("[blocker]origin download: %s\n", err)
		}
		return
	}
	update, err := connect.ParseBlockerUpdate(file, self.publicKeys, self.settings.MaxFileBytes)
	if err != nil {
		glog.Infof("[blocker]origin refused the published list: %s\n", err)
		return
	}
	if limit := now.Add(self.settings.MaxFutureSkew).Unix(); limit < update.Version() {
		glog.Infof("[blocker]origin refused the published list: version %d is past %d\n", update.Version(), limit)
		return
	}
	digest := sha256.Sum256(file)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.copy != nil && update.Version() <= self.copy.version {
		return
	}
	self.copy = &blockerUpdateOriginCopy{
		file:    file,
		version: update.Version(),
		etag:    `"` + hex.EncodeToString(digest[:]) + `"`,
	}
}

func (self *blockerUpdateOriginCache) current() *blockerUpdateOriginCopy {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.copy
}

// Whether an If-None-Match header names the etag (a list, or "*").
func blockerUpdateEtagMatches(header string, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}

// Reads the published list, following any redirect, and never reads past
// maxBytes.
func downloadBlockerUpdate(ctx context.Context, sourceUrl string, maxBytes int) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceUrl, nil)
	if err != nil {
		return nil, err
	}
	response, err := (&http.Client{}).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, errBlockerUpdateOriginNotPublished
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("published list status %s", response.Status)
	}
	if int64(maxBytes) < response.ContentLength {
		return nil, fmt.Errorf("published list of %d bytes is over the limit %d", response.ContentLength, maxBytes)
	}
	file, err := io.ReadAll(io.LimitReader(response.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if maxBytes < len(file) {
		return nil, fmt.Errorf("published list is over the limit %d", maxBytes)
	}
	return file, nil
}
