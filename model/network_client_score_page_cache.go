// FindProviders2 reads its candidates as whole score pages: one Redis value
// per target, mode, family facet and page index, of up to
// ClientScoreSampleCount gob-encoded scores (UpdateClientScores). Every call
// for a target reads the same pages until the next export replaces them, and
// decoding costs far more than reading: a page of 200 scores is about 120 KB
// of gob and some 20,000 allocations, a new decoder compiling its type
// descriptions first. That was most of FindProviders2's CPU and a large share
// of the API process's allocation and garbage collection.
//
// The cache keeps the decoded scores of recently read pages with the exact
// bytes each was decoded from, keyed by where the page was read, and reuses
// one only for identical bytes, compared in full: a reused page is exactly
// what decoding the read gives. Nothing is assumed about when exports run or
// what they write: other bytes (a newer export, a damaged page) are decoded or
// rejected as before and replace the entry.
//
// The load FindProviders2 times (loadStartTime to loadEndTime, observed as
// urnetwork_findproviders2_load_seconds) includes these decodes, so a reused
// page also shortens it. Which candidates a call loads, and their order, are
// unchanged.
//
// Ownership. The cached scores are never handed out: a read returns private
// shallow copies, made in one allocation. A request owns its copies' top-level
// fields and may set them (filterPool, validateQualityPool); the maps,
// lookback scores and pointers they hold are shared with the cache and every
// other reader, so they are replaced, never written in place
// (ClientScore.setScaledWeight; PassesMinimums is cloned before a mode is
// removed).
package model

import (
	"bytes"
	"container/list"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

// The bounds of the process's decoded page cache.
type ClientScorePageCacheSettings struct {
	// The most pages held. Non-positive holds none, and every read decodes its
	// page as before the cache.
	MaxPages int `yaml:"max_pages"`
	// The most bytes held: each page's encoded bytes plus an estimate of its
	// decoded scores (clientScorePageRetainedBytes), 5.4 to 6 times an exported
	// page's encoded size where its decoded heap measures under 5, so the
	// estimate errs on the safe side. A page larger than this alone is decoded
	// for its read and not held. Non-positive holds none.
	MaxBytes int64 `yaml:"max_bytes"`
}

// About 150 exported pages of 200 providers (0.8-0.9 MB each, held), the
// pages of a few dozen busy targets; the least recently read leave first.
func DefaultClientScorePageCacheSettings() *ClientScorePageCacheSettings {
	return &ClientScorePageCacheSettings{
		MaxPages: 512,
		MaxBytes: 128 * 1024 * 1024,
	}
}

// One decoded page and the bytes it was decoded from.
type clientScorePageCacheEntry struct {
	key string
	// compared with every later read of the key
	encoded []byte
	// decoded from encoded; never handed out and never written
	scores        []*ClientScore
	retainedBytes int64
	// the entry's place in the cache's recency list
	element *list.Element
}

type clientScorePageCache struct {
	settings ClientScorePageCacheSettings

	stateLock sync.Mutex
	entries   map[string]*clientScorePageCacheEntry
	// the most recently read entry first
	recency       *list.List
	retainedBytes int64
}

func newClientScorePageCache(settings *ClientScorePageCacheSettings) *clientScorePageCache {
	return &clientScorePageCache{
		settings: *settings,
		entries:  map[string]*clientScorePageCacheEntry{},
		recency:  list.New(),
	}
}

// provider.yml's client_score_page_cache bounds over the defaults; a block
// that cannot be read keeps the defaults and is logged.
func clientScorePageCacheSettings() *ClientScorePageCacheSettings {
	settings := DefaultClientScorePageCacheSettings()
	resource, err := server.Config.SimpleResource(providerConfigResourceName)
	if err != nil || resource == nil {
		return settings
	}
	document := struct {
		Bounds *ClientScorePageCacheSettings `yaml:"client_score_page_cache"`
	}{Bounds: settings}
	if err := resource.UnmarshalYamlE(&document); err != nil {
		glog.Errorf("[fp2]provider config client_score_page_cache is unreadable (%s); kept the defaults\n", err)
		return DefaultClientScorePageCacheSettings()
	}
	return settings
}

// Every request of the API process reads the same exported pages, so the
// process owns one cache for all its FindProviders2 calls, bounded by
// provider.yml as of its first page read.
var clientScorePages = sync.OnceValue(func() *clientScorePageCache {
	return newClientScorePageCache(clientScorePageCacheSettings())
})

// Tests set this to check on every reuse that the held scores still equal a
// fresh decode of their bytes: no request wrote into a shared map.
var clientScorePageCacheVerifyReuse = false

var clientScorePageCacheReads = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_score_page_cache_reads_total",
	Help: "Client score pages FindProviders2 read: reused from the decoded page cache, or decoded",
}, []string{"result"})

var (
	clientScorePageCacheReused  = clientScorePageCacheReads.WithLabelValues("reused")
	clientScorePageCacheDecoded = clientScorePageCacheReads.WithLabelValues("decoded")
)

func init() {
	prometheus.MustRegister(clientScorePageCacheReads)
}

// The scores of the page read from key as data, as private copies (see the
// ownership rule above). The cache may retain data, which the caller must not
// modify (Redis replies are fresh allocations). A page that does not decode or
// holds a nil score is an error, as from decodeClientScoreSample.
func (self *clientScorePageCache) read(key string, data []byte) ([]*ClientScore, error) {
	if entry := self.entry(key); entry != nil && bytes.Equal(entry.encoded, data) {
		if clientScorePageCacheVerifyReuse {
			entry.verify()
		}
		clientScorePageCacheReused.Inc()
		return copyClientScorePage(entry.scores), nil
	}
	scores, err := decodeClientScoreSample(data)
	if err != nil {
		return nil, err
	}
	clientScorePageCacheDecoded.Inc()
	self.add(key, data, scores)
	return copyClientScorePage(scores), nil
}

// The entry held for key, now the most recently read, or nil.
func (self *clientScorePageCache) entry(key string) *clientScorePageCacheEntry {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry := self.entries[key]
	if entry != nil {
		self.recency.MoveToFront(entry.element)
	}
	return entry
}

// Holds the scores decoded from encoded as the page of key, replacing what it
// held, then lets the least recently read pages go until within the bounds.
func (self *clientScorePageCache) add(key string, encoded []byte, scores []*ClientScore) {
	retainedBytes := clientScorePageRetainedBytes(encoded, scores)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if previous := self.entries[key]; previous != nil {
		self.removeWithLock(previous)
	}
	if self.settings.MaxPages <= 0 || self.settings.MaxBytes < retainedBytes {
		return
	}
	entry := &clientScorePageCacheEntry{
		key:           key,
		encoded:       encoded,
		scores:        scores,
		retainedBytes: retainedBytes,
	}
	entry.element = self.recency.PushFront(entry)
	self.entries[key] = entry
	self.retainedBytes += retainedBytes
	for self.settings.MaxPages < len(self.entries) || self.settings.MaxBytes < self.retainedBytes {
		self.removeWithLock(self.recency.Back().Value.(*clientScorePageCacheEntry))
	}
}

// must be called with stateLock
func (self *clientScorePageCache) removeWithLock(entry *clientScorePageCacheEntry) {
	self.recency.Remove(entry.element)
	delete(self.entries, entry.key)
	self.retainedBytes -= entry.retainedBytes
}

// Panics unless the held scores equal a fresh decode of the held bytes.
func (self *clientScorePageCacheEntry) verify() {
	fresh, err := decodeClientScoreSample(self.encoded)
	if err != nil || !reflect.DeepEqual(fresh, self.scores) {
		panic(fmt.Errorf("client score page %s was written after it was decoded", self.key))
	}
}

// Private copies of a page's scores, in one allocation: each copy's top-level
// fields are its reader's own, what they point to is shared.
func copyClientScorePage(scores []*ClientScore) []*ClientScore {
	values := make([]ClientScore, len(scores))
	copies := make([]*ClientScore, len(scores))
	for i, score := range scores {
		values[i] = *score
		copies[i] = &values[i]
	}
	return copies
}

// The heap of one decoded small map: its header and one group of eight slots,
// sized for the largest key and value these scores hold (a string key and an
// 8-byte value). Go maps of up to eight entries take one group.
const clientScorePageMapBytes = 48 + 8 + 8*(16+8)

// What a held page keeps alive: its encoded bytes and an estimate of its
// decoded scores, counting every struct, map (a group of slots per eight
// entries, at least one) and pointer and string value, recursively through
// the lookback scores.
func clientScorePageRetainedBytes(encoded []byte, scores []*ClientScore) int64 {
	retainedBytes := int64(cap(encoded))
	for _, score := range scores {
		retainedBytes += clientScoreRetainedBytes(score)
	}
	return retainedBytes
}

func clientScoreRetainedBytes(score *ClientScore) int64 {
	mapBytes := func(n int) int64 {
		return int64(max(1, (n+7)/8)) * clientScorePageMapBytes
	}
	retainedBytes := int64(reflect.TypeFor[ClientScore]().Size()) + int64(len(score.ReputationFailedNames))
	if score.EgressValidUntil != nil {
		retainedBytes += int64(reflect.TypeFor[time.Time]().Size())
	}
	for _, locationId := range []*server.Id{score.CityLocationId, score.RegionLocationId, score.CountryLocationId} {
		if locationId != nil {
			retainedBytes += int64(reflect.TypeFor[server.Id]().Size())
		}
	}
	if score.Scores != nil {
		retainedBytes += mapBytes(len(score.Scores))
	}
	if score.Tiers != nil {
		retainedBytes += mapBytes(len(score.Tiers))
	}
	if score.ScaledWeights != nil {
		retainedBytes += mapBytes(len(score.ScaledWeights))
	}
	if score.PassesMinimums != nil {
		retainedBytes += mapBytes(len(score.PassesMinimums))
	}
	if score.LookbackClientScores != nil {
		retainedBytes += mapBytes(len(score.LookbackClientScores))
		for _, lookbackClientScore := range score.LookbackClientScores {
			if lookbackClientScore != nil {
				retainedBytes += clientScoreRetainedBytes(lookbackClientScore)
			}
		}
	}
	return retainedBytes
}

// Sets the score's weight in mode for this request, in a copy of the map: the
// map a pool score was read with is shared (clientScorePageCache).
func (self *ClientScore) setScaledWeight(mode RankMode, weight float32) {
	scaledWeights := make(map[string]float32, len(self.ScaledWeights)+1)
	maps.Copy(scaledWeights, self.ScaledWeights)
	scaledWeights[mode] = weight
	self.ScaledWeights = scaledWeights
}
