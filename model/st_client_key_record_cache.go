// Checked client-key records: what decodeStClientKeyHistoryRecord returned for
// exactly the bytes it was given, so a row read again returns without its
// JSON decodes and its two signature recoveries (CPUOPT10 api 4). The decode
// was 4.5% of an api process, two thirds of it recovering public keys, most
// of it in contract creation and key lookups, which read the same clients'
// rows again and again. The lookups counter says how often a row was read
// again.
//
// The decode is a pure function of its three inputs, the row's registration
// hash, evidence bytes and evidence hash: it reads no clock, setting or other
// state. So the record remembered for some inputs is the record those inputs
// decode to. The rules:
//   - Successes only. A refusal is never remembered, so a malformed or
//     tampered row is decoded, and refused, on every read.
//   - An entry is found by the evidence hash, the row's name for its evidence,
//     but answers only when all three inputs equal the remembered ones byte for
//     byte. A row that differs in any byte under the same name is decoded in
//     full, so a good copy never answers for a changed row.
//   - Every answer is a copy, as a decode is: its byte slices are its own, and
//     the registration holds only values.
//   - The row itself is still read from the database every time. Only its
//     decode is skipped, so nothing remembered can be stale.
//   - Bounds: the entries' bytes. Storing past the bound drops the least
//     recently used entries.
//
// Safe for concurrent use.
package model

import (
	"bytes"
	"container/list"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

type stClientKeyRecordCacheSettings struct {
	// The most bytes the remembered records take, each counted as its byte
	// slices, its hashes and stClientKeyRecordCacheEntryOverheadByteCount. A
	// usual record counts about 3.6 KiB (1.8 KiB of evidence, 1.2 KiB of
	// registration), so the default keeps about 9,000 of them. Non-positive
	// remembers nothing. ResizeStClientKeyRecordCache changes it.
	MaxByteCount int64
}

// The bound of the services that read the most clients' rows, the api and the
// taskworker, about 36,000 records. The other processes keep the default: the
// proxies' lookups already hit 95%, and the proxy hosts' processes must not
// grow.
//
// On 2026-12-22 the default's 32 MiB was full in every api and taskworker
// process, 8,100 records, and each miss evicted one: the api decoded 248
// records a second again of 845 lookups, 1.4-2.1% of its CPU (recordings of
// 2026-12-17), two thirds of it recovering public keys (server CPUOPT21.md, do
// now 6).
const ServiceStClientKeyRecordCacheMaxByteCount = 128 * 1024 * 1024

func defaultStClientKeyRecordCacheSettings() *stClientKeyRecordCacheSettings {
	return &stClientKeyRecordCacheSettings{
		MaxByteCount: 32 * 1024 * 1024,
	}
}

// The fixed heap of one entry besides its byte slices and hashes: the entry,
// its list element and its map slot, rounded up.
const stClientKeyRecordCacheEntryOverheadByteCount = 512

// One remembered decode. Never changed after it is stored; every answer is a
// copy.
type stClientKeyRecordCacheEntry struct {
	registrationHash []byte
	record           StClientKeyHistoryRecord
	byteCount        int64
}

type stClientKeyRecordCache struct {
	// changed with the lock (resize), read without it
	maxByteCount atomic.Int64
	// the full decode, decodeStClientKeyHistoryRecordBytes outside tests
	decode func(registrationHash []byte, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error)

	stateLock sync.Mutex
	byteCount int64
	// most recently used first; each value is a *stClientKeyRecordCacheEntry
	entries             list.List
	evidenceHashEntries map[string]*list.Element

	hitCount   atomic.Uint64
	missCount  atomic.Uint64
	evictCount atomic.Uint64
}

func newStClientKeyRecordCache(
	settings *stClientKeyRecordCacheSettings,
	decode func(registrationHash []byte, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error),
) *stClientKeyRecordCache {
	cache := &stClientKeyRecordCache{
		decode:              decode,
		evidenceHashEntries: map[string]*list.Element{},
	}
	cache.maxByteCount.Store(settings.MaxByteCount)
	return cache
}

// The process's checked records, read by decodeStClientKeyHistoryRecord.
var stClientKeyRecords = newStClientKeyRecordCache(defaultStClientKeyRecordCacheSettings(), decodeStClientKeyHistoryRecordBytes)

// Bounds the process's remembered records to maxByteCount, each counted as
// stClientKeyRecordCacheSettings.MaxByteCount says. A service's main calls it
// once at start; a lower bound drops the least recently used at once.
func ResizeStClientKeyRecordCache(maxByteCount int64) {
	stClientKeyRecords.resize(maxByteCount)
}

// The record of a row's three stored values: a copy of the remembered decode
// when one of exactly these inputs is held, else the full decode, remembered
// when it succeeds.
func (self *stClientKeyRecordCache) decodeRecord(registrationHash []byte, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error) {
	if record, ok := self.lookup(registrationHash, evidenceBytes, evidenceHash); ok {
		self.hitCount.Add(1)
		return record, nil
	}
	self.missCount.Add(1)
	record, err := self.decode(registrationHash, evidenceBytes, evidenceHash)
	if err != nil {
		return StClientKeyHistoryRecord{}, err
	}
	self.store(registrationHash, evidenceBytes, evidenceHash, record)
	return record, nil
}

func (self *stClientKeyRecordCache) lookup(registrationHash []byte, evidenceBytes []byte, evidenceHash string) (record StClientKeyHistoryRecord, ok bool) {
	var entry *stClientKeyRecordCacheEntry
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		element := self.evidenceHashEntries[evidenceHash]
		if element == nil {
			return
		}
		entry = element.Value.(*stClientKeyRecordCacheEntry)
		if !bytes.Equal(entry.registrationHash, registrationHash) || !bytes.Equal(entry.record.EvidenceBytes, evidenceBytes) {
			entry = nil
			return
		}
		self.entries.MoveToFront(element)
	}()
	if entry == nil {
		return StClientKeyHistoryRecord{}, false
	}
	// the entry never changes, so it is copied outside the lock
	return copyStClientKeyHistoryRecord(entry.record), true
}

// Remembers the record that the three inputs decoded to. The record carries
// its evidence bytes and hash, so the entry keeps them once, and a record
// that does not carry its inputs is not remembered. The cache keeps copies.
func (self *stClientKeyRecordCache) store(registrationHash []byte, evidenceBytes []byte, evidenceHash string, record StClientKeyHistoryRecord) {
	if self.maxByteCount.Load() <= 0 || record.EvidenceHash != evidenceHash || !bytes.Equal(record.EvidenceBytes, evidenceBytes) {
		return
	}
	entry := &stClientKeyRecordCacheEntry{
		registrationHash: bytes.Clone(registrationHash),
		record:           copyStClientKeyHistoryRecord(record),
	}
	entry.byteCount = int64(len(entry.registrationHash)+len(entry.record.RegistrationBytes)+len(entry.record.EvidenceBytes)+len(entry.record.EvidenceHash)) + stClientKeyRecordCacheEntryOverheadByteCount
	if self.maxByteCount.Load() < entry.byteCount {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if element := self.evidenceHashEntries[entry.record.EvidenceHash]; element != nil {
			// a row with the same name and other bytes decoded too: the latest
			// decode answers for its own bytes from now on
			self.byteCount -= element.Value.(*stClientKeyRecordCacheEntry).byteCount
			element.Value = entry
			self.entries.MoveToFront(element)
		} else {
			self.evidenceHashEntries[entry.record.EvidenceHash] = self.entries.PushFront(entry)
		}
		self.byteCount += entry.byteCount
		self.evictPastBound()
	}()
}

// Changes the bound, dropping the least recently used records past a lower
// one. Non-positive drops them all.
func (self *stClientKeyRecordCache) resize(maxByteCount int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.maxByteCount.Store(maxByteCount)
	self.evictPastBound()
}

// Drops the least recently used records until the rest are within the bound.
// Called with the lock.
func (self *stClientKeyRecordCache) evictPastBound() {
	maxByteCount := max(0, self.maxByteCount.Load())
	for maxByteCount < self.byteCount {
		oldest := self.entries.Back()
		oldestEntry := oldest.Value.(*stClientKeyRecordCacheEntry)
		self.entries.Remove(oldest)
		delete(self.evidenceHashEntries, oldestEntry.record.EvidenceHash)
		self.byteCount -= oldestEntry.byteCount
		self.evictCount.Add(1)
	}
}

// The remembered records and the bytes they count.
func (self *stClientKeyRecordCache) size() (entryCount int, byteCount int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.entries.Len(), self.byteCount
}

// A record whose byte slices are its own.
func copyStClientKeyHistoryRecord(record StClientKeyHistoryRecord) StClientKeyHistoryRecord {
	return StClientKeyHistoryRecord{
		Registration:      record.Registration,
		RegistrationBytes: bytes.Clone(record.RegistrationBytes),
		EvidenceHash:      record.EvidenceHash,
		EvidenceBytes:     bytes.Clone(record.EvidenceBytes),
	}
}

func init() {
	prometheus.MustRegister(
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name:        "urnetwork_client_key_record_cache_lookups_total",
			Help:        "Client-key record decodes by whether a remembered decode of the same row bytes answered (hit) or the row was decoded in full (miss)",
			ConstLabels: prometheus.Labels{"result": "hit"},
		}, func() float64 {
			return float64(stClientKeyRecords.hitCount.Load())
		}),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name:        "urnetwork_client_key_record_cache_lookups_total",
			Help:        "Client-key record decodes by whether a remembered decode of the same row bytes answered (hit) or the row was decoded in full (miss)",
			ConstLabels: prometheus.Labels{"result": "miss"},
		}, func() float64 {
			return float64(stClientKeyRecords.missCount.Load())
		}),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "urnetwork_client_key_record_cache_evictions_total",
			Help: "Remembered client-key record decodes dropped to stay within the byte bound",
		}, func() float64 {
			return float64(stClientKeyRecords.evictCount.Load())
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "urnetwork_client_key_record_cache_entries",
			Help: "Remembered client-key record decodes held now",
		}, func() float64 {
			entryCount, _ := stClientKeyRecords.size()
			return float64(entryCount)
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "urnetwork_client_key_record_cache_bytes",
			Help: "Bytes the remembered client-key record decodes count against the bound",
		}, func() float64 {
			_, byteCount := stClientKeyRecords.size()
			return float64(byteCount)
		}),
	)
}
