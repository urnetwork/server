// Decoded score pages are shared by every provider search in the process. A
// page is found by the sha256 of its bytes, which the reader has verified or
// computed for the bytes it read, so a hit is the decode of exactly those
// bytes: a republished page is new bytes and a new decode.
//
// A native page whose manifest checksum the cache holds is not read again:
// the reader reads only its slot's generation and answers the decode while
// that generation is the manifest's (clientScoreCursor.readWithClient). The
// decode is trusted for the page's bytes within that generation, which no
// writer changes once it is published: a slot's pages are written only while
// it is staged under its generation, behind the pointer it does not yet hold
// (clientScoreNativePagesScript), a commit freezes them, and the next staging
// of the slot first deletes it and writes a new generation
// (clientScoreNativeBeginScript). So a reused, restaged or expired slot fails
// the generation read, and a manifest that names another checksum is a page
// the cache does not hold, read and verified in full. Bytes written into a
// published generation out of protocol are refused by every reader that reads
// them, and never reach a reader that holds the page's verified decode.
package model

import (
	"container/list"
	"crypto/sha256"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// The bound on the decoded pages one process retains, by their estimated heap,
// until ResizeClientScorePageCache: mcp's and the taskworker's, which search
// seldom, and that of the proxies whose memory limit is small.
const clientScorePageCacheMaxBytes = 64 * 1024 * 1024

// The bound of a process that searches all the time and has the memory: the
// api's (cli/api) and the lb edges' proxies' (proxy.ApplyHostScorePageCache).
//
// On 2026-12-22 the 64 MiB cache was full in every one of them, 250-370 pages,
// and evicted a page for every miss: an edge proxy process missed 47 lookups a
// second, so a page stayed about 5 s. Page decodes were 1.8-2.4% of the api's
// CPU and 0.6-1.1% of an edge proxy's (recordings of 2026-12-17). Four times
// the pages stay about four times as long (server CPUOPT21.md, do now 4).
const ServiceClientScorePageCacheMaxBytes = 256 * 1024 * 1024

// A decoded gob page retains about 5.3 to 5.8 times its bytes (scores with one
// to four lookbacks, measured), mostly in small maps. The estimate rounds up.
// A typed page's decode estimates its own heap
// (network_client_score_page_codec.go).
const clientScorePageDecodedBytesPerByte = 6

var clientScorePageCacheLookups = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_score_page_cache_lookups_total",
	Help: "Decoded client score page cache lookups by result; each miss decodes its page",
}, []string{"result"})

var clientScorePageCacheEvictions = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_client_score_page_cache_evictions_total",
	Help: "Decoded client score pages evicted to keep the cache within its byte bound",
})

var clientScorePageCacheHits = clientScorePageCacheLookups.WithLabelValues("hit")
var clientScorePageCacheMisses = clientScorePageCacheLookups.WithLabelValues("miss")

type clientScorePageCacheItem struct {
	checksum [sha256.Size]byte
	sample   []*ClientScore
	size     int64
}

// A bounded LRU of decoded pages by checksum. Cached scores, their maps and
// their lookback scores are never modified: decodeClientScorePage gives each
// reader its own copy of every score, and a cursor read copies each score it
// keeps (mergeClientScorePage). A typed page's equal maps are one map shared
// by its scores (network_client_score_page_codec.go), which this rule keeps
// safe.
type clientScorePageCache struct {
	lock     sync.Mutex
	maxBytes int64
	bytes    int64
	entries  map[[sha256.Size]byte]*list.Element
	recency  list.List
}

func newClientScorePageCache(maxBytes int64) *clientScorePageCache {
	return &clientScorePageCache{
		maxBytes: maxBytes,
		entries:  map[[sha256.Size]byte]*list.Element{},
	}
}

var clientScorePages = newClientScorePageCache(clientScorePageCacheMaxBytes)

// Bounds the process's decoded pages to maxBytes, by their estimated heap. A
// service's main calls it once at start; a lower bound evicts at once.
func ResizeClientScorePageCache(maxBytes int64) {
	clientScorePages.resize(maxBytes)
}

func (self *clientScorePageCache) get(checksum [sha256.Size]byte) ([]*ClientScore, bool) {
	self.lock.Lock()
	defer self.lock.Unlock()
	element := self.entries[checksum]
	if element == nil {
		return nil, false
	}
	self.recency.MoveToFront(element)
	return element.Value.(*clientScorePageCacheItem).sample, true
}

// Retains a decoded page, evicting the least recently used past the bound. A
// page another reader decoded first is kept, and one larger than the bound is
// not retained.
func (self *clientScorePageCache) put(checksum [sha256.Size]byte, sample []*ClientScore, size int64) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if element := self.entries[checksum]; element != nil {
		self.recency.MoveToFront(element)
		return
	}
	if self.maxBytes < size {
		return
	}
	self.entries[checksum] = self.recency.PushFront(&clientScorePageCacheItem{checksum: checksum, sample: sample, size: size})
	self.bytes += size
	self.evictPastBound()
}

// Changes the bound, evicting the least recently used pages past a lower one.
func (self *clientScorePageCache) resize(maxBytes int64) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.maxBytes = maxBytes
	self.evictPastBound()
}

// Evicts the least recently used pages until the rest are within the bound.
// Called with the lock.
func (self *clientScorePageCache) evictPastBound() {
	for self.maxBytes < self.bytes {
		self.remove(self.recency.Back())
		clientScorePageCacheEvictions.Inc()
	}
}

func (self *clientScorePageCache) remove(element *list.Element) {
	item := element.Value.(*clientScorePageCacheItem)
	delete(self.entries, item.checksum)
	self.recency.Remove(element)
	self.bytes -= item.size
}

func (self *clientScorePageCache) clear() {
	self.lock.Lock()
	defer self.lock.Unlock()
	clear(self.entries)
	self.recency.Init()
	self.bytes = 0
}

func (self *clientScorePageCache) size() (pages int, bytes int64) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return len(self.entries), self.bytes
}

// The scores of a page whose bytes hash to checksum, decoded once per process
// and copied for this reader. A reader may set any field of its copies, but
// the maps and pointers are the cached page's, and a typed page's equal maps
// are shared by its scores: a reader that changes a map replaces it with a
// changed clone (filterPool).
func decodeClientScorePage(data []byte, checksum [sha256.Size]byte) ([]*ClientScore, error) {
	sample, err := decodeClientScorePageShared(data, checksum)
	if err != nil {
		return nil, err
	}
	return copyClientScorePage(sample), nil
}

// The scores of a page whose bytes hash to checksum, decoded once per process
// and shared with every other reader of the page, not copied: the caller
// reads them and copies each one it keeps (mergeClientScorePage).
func decodeClientScorePageShared(data []byte, checksum [sha256.Size]byte) ([]*ClientScore, error) {
	sample, ok := clientScorePages.get(checksum)
	if ok {
		clientScorePageCacheHits.Inc()
		return sample, nil
	}
	clientScorePageCacheMisses.Inc()
	sample, size, err := decodeClientScorePageBytes(data)
	if err != nil {
		return nil, err
	}
	clientScorePages.put(checksum, sample, size)
	return sample, nil
}

// A reader's own copies of a cached page's scores (decodeClientScorePage).
func copyClientScorePage(sample []*ClientScore) []*ClientScore {
	copies := make([]ClientScore, len(sample))
	scores := make([]*ClientScore, len(sample))
	for i, score := range sample {
		copies[i] = *score
		scores[i] = &copies[i]
	}
	return scores
}

func init() {
	prometheus.MustRegister(
		clientScorePageCacheLookups,
		clientScorePageCacheEvictions,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "urnetwork_client_score_page_cache_pages",
			Help: "Decoded client score pages the cache retains",
		}, func() float64 {
			pages, _ := clientScorePages.size()
			return float64(pages)
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "urnetwork_client_score_page_cache_bytes",
			Help: "Estimated heap of the decoded client score pages the cache retains",
		}, func() float64 {
			_, bytes := clientScorePages.size()
			return float64(bytes)
		}),
	)
	server.OnReset(clientScorePages.clear)
}
