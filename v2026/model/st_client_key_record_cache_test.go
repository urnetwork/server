package model

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

// One row's three stored values.
type stClientKeyRecordCacheTestRow struct {
	registrationHash []byte
	evidenceBytes    []byte
	evidenceHash     string
}

// Rows of several clients, each with a rotation and a tombstone, sealed the
// way the writer seals them. The ids are fixed, so every run decodes the same
// bytes.
func newStClientKeyRecordCacheTestRows(t testing.TB, clientCount int) []stClientKeyRecordCacheTestRow {
	t.Helper()
	rows := []stClientKeyRecordCacheTestRow{}
	for i := range clientCount {
		clientId := server.Id{0x01, byte(i), 0xc1}
		networkId := server.Id{0x02, byte(i), 0xc2}
		input := newStClientKeyHistoryUnitTestInput(t, clientId)
		var prior *startifact.ClientKeyRegistration
		for generation := range 3 {
			next := input
			next.Boundary.Block += uint64(generation)
			next.Boundary.Hash = [32]byte{byte(generation + 5)}
			switch generation {
			case 1:
				next.PublicKey = bytes.Repeat([]byte{byte(10 + i)}, 32)
			case 2:
				// a tombstone
				next.PublicKey = nil
			}
			record, registrationHash := sealStClientKeyHistoryTestRecord(t, next, networkId, prior)
			rows = append(rows, stClientKeyRecordCacheTestRow{
				registrationHash: registrationHash[:],
				evidenceBytes:    record.EvidenceBytes,
				evidenceHash:     record.EvidenceHash,
			})
			prior = &record.Registration
		}
	}
	return rows
}

// Rows that differ from a good row in one input: every row's registration
// hash and evidence hash under another row's evidence, and a byte changed in
// each input.
func stClientKeyRecordCacheTestChangedRows(rows []stClientKeyRecordCacheTestRow) []stClientKeyRecordCacheTestRow {
	changed := []stClientKeyRecordCacheTestRow{}
	for i, row := range rows {
		other := rows[(i+1)%len(rows)]
		changed = append(changed,
			stClientKeyRecordCacheTestRow{registrationHash: other.registrationHash, evidenceBytes: row.evidenceBytes, evidenceHash: row.evidenceHash},
			stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: other.evidenceBytes, evidenceHash: row.evidenceHash},
			stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: row.evidenceBytes, evidenceHash: other.evidenceHash},
		)
		registrationHash := bytes.Clone(row.registrationHash)
		registrationHash[i%len(registrationHash)] ^= 0x01
		evidenceBytes := bytes.Clone(row.evidenceBytes)
		evidenceBytes[(i*131)%len(evidenceBytes)] ^= 0x20
		evidenceHash := []byte(row.evidenceHash)
		evidenceHash[len(evidenceHash)-1-i%8] ^= 0x01
		changed = append(changed,
			stClientKeyRecordCacheTestRow{registrationHash: registrationHash, evidenceBytes: row.evidenceBytes, evidenceHash: row.evidenceHash},
			stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: evidenceBytes, evidenceHash: row.evidenceHash},
			stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: row.evidenceBytes, evidenceHash: string(evidenceHash)},
			stClientKeyRecordCacheTestRow{registrationHash: nil, evidenceBytes: row.evidenceBytes, evidenceHash: row.evidenceHash},
			stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: nil, evidenceHash: row.evidenceHash},
			stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: row.evidenceBytes[:len(row.evidenceBytes)-1], evidenceHash: row.evidenceHash},
		)
	}
	return changed
}

// A cache that counts its full decodes.
func newStClientKeyRecordCacheCounting(maxByteCount int64) (*stClientKeyRecordCache, *atomic.Int64) {
	var decodeCount atomic.Int64
	cache := newStClientKeyRecordCache(&stClientKeyRecordCacheSettings{MaxByteCount: maxByteCount}, func(registrationHash []byte, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error) {
		decodeCount.Add(1)
		return decodeStClientKeyHistoryRecordBytes(registrationHash, evidenceBytes, evidenceHash)
	})
	return cache, &decodeCount
}

// The cache's answer is the full decode's, record for record and refusal for
// refusal, on the first read of a row and on every later one, for good rows
// and for rows changed in one input, read in any order.
func TestStClientKeyRecordCacheAnswersTheFullDecode(t *testing.T) {
	rows := newStClientKeyRecordCacheTestRows(t, 6)
	changedRows := stClientKeyRecordCacheTestChangedRows(rows)
	cache, _ := newStClientKeyRecordCacheCounting(defaultStClientKeyRecordCacheSettings().MaxByteCount)
	reads := append(append(append([]stClientKeyRecordCacheTestRow{}, rows...), changedRows...), rows...)
	reads = append(reads, changedRows...)
	refusedCount := 0
	for i, read := range reads {
		want, wantErr := decodeStClientKeyHistoryRecordBytes(read.registrationHash, read.evidenceBytes, read.evidenceHash)
		got, gotErr := cache.decodeRecord(read.registrationHash, read.evidenceBytes, read.evidenceHash)
		if (gotErr == nil) != (wantErr == nil) || gotErr != nil && gotErr.Error() != wantErr.Error() {
			t.Fatalf("read %d: refusal %v, the full decode's %v", i, gotErr, wantErr)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("read %d: record differs from the full decode's", i)
		}
		if wantErr != nil {
			refusedCount += 1
		}
	}
	if refusedCount != 2*len(changedRows) {
		t.Fatalf("%d of %d changed reads were refused", refusedCount, 2*len(changedRows))
	}
}

// The saving: a row read again is not decoded again. Removing the cache from
// the decode fails this.
func TestStClientKeyRecordCacheDecodesARowOnce(t *testing.T) {
	rows := newStClientKeyRecordCacheTestRows(t, 2)
	cache, decodeCount := newStClientKeyRecordCacheCounting(defaultStClientKeyRecordCacheSettings().MaxByteCount)
	for range 100 {
		for _, row := range rows {
			if _, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash); err != nil {
				t.Fatal(err)
			}
		}
	}
	if decodeCount.Load() != int64(len(rows)) {
		t.Fatalf("%d full decodes for %d rows read 100 times each", decodeCount.Load(), len(rows))
	}
	if cache.hitCount.Load() != uint64(99*len(rows)) || cache.missCount.Load() != uint64(len(rows)) {
		t.Fatalf("hits %d, misses %d", cache.hitCount.Load(), cache.missCount.Load())
	}
	// the package's decode goes through the process's cache
	row := newStClientKeyRecordCacheTestRows(t, 1)[0]
	if _, err := decodeStClientKeyHistoryRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash); err != nil {
		t.Fatal(err)
	}
	if _, ok := stClientKeyRecords.lookup(row.registrationHash, row.evidenceBytes, row.evidenceHash); !ok {
		t.Fatal("the package's decode did not remember the row")
	}
}

// With a good copy of a row held, every row that differs from it in a single
// byte of any input, or in its length, is decoded in full and refused, and
// the good row still answers.
func TestStClientKeyRecordCacheRefusesAChangedRowWhileAGoodCopyIsHeld(t *testing.T) {
	row := newStClientKeyRecordCacheTestRows(t, 1)[1]
	cache, decodeCount := newStClientKeyRecordCacheCounting(defaultStClientKeyRecordCacheSettings().MaxByteCount)
	good, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash)
	if err != nil {
		t.Fatal(err)
	}
	refuse := func(changed stClientKeyRecordCacheTestRow, what string) {
		t.Helper()
		before := decodeCount.Load()
		if _, err := cache.decodeRecord(changed.registrationHash, changed.evidenceBytes, changed.evidenceHash); err == nil {
			t.Fatalf("%s was admitted", what)
		}
		if decodeCount.Load() != before+1 {
			t.Fatalf("%s was not decoded in full", what)
		}
	}
	for i := range row.registrationHash {
		registrationHash := bytes.Clone(row.registrationHash)
		registrationHash[i] ^= 0x80
		refuse(stClientKeyRecordCacheTestRow{registrationHash: registrationHash, evidenceBytes: row.evidenceBytes, evidenceHash: row.evidenceHash}, "a changed registration hash")
	}
	for i := range row.evidenceBytes {
		evidenceBytes := bytes.Clone(row.evidenceBytes)
		evidenceBytes[i] ^= 0x01
		refuse(stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: evidenceBytes, evidenceHash: row.evidenceHash}, "changed evidence")
	}
	for i := range len(row.evidenceHash) {
		evidenceHash := []byte(row.evidenceHash)
		evidenceHash[i] ^= 0x01
		refuse(stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: row.evidenceBytes, evidenceHash: string(evidenceHash)}, "a changed evidence hash")
	}
	refuse(stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash[:len(row.registrationHash)-1], evidenceBytes: row.evidenceBytes, evidenceHash: row.evidenceHash}, "a short registration hash")
	refuse(stClientKeyRecordCacheTestRow{registrationHash: row.registrationHash, evidenceBytes: append(bytes.Clone(row.evidenceBytes), ' '), evidenceHash: row.evidenceHash}, "longer evidence")
	before := decodeCount.Load()
	again, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash)
	if err != nil || !reflect.DeepEqual(again, good) || decodeCount.Load() != before {
		t.Fatalf("the good row no longer answers from its copy: %v", err)
	}
}

// Every answer is the caller's own: changing one changes no later answer.
func TestStClientKeyRecordCacheAnswersAreCopies(t *testing.T) {
	row := newStClientKeyRecordCacheTestRows(t, 1)[0]
	cache, _ := newStClientKeyRecordCacheCounting(defaultStClientKeyRecordCacheSettings().MaxByteCount)
	first, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash)
	if err != nil {
		t.Fatal(err)
	}
	want, err := decodeStClientKeyHistoryRecordBytes(row.registrationHash, row.evidenceBytes, row.evidenceHash)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		answer, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash)
		if err != nil || !reflect.DeepEqual(answer, want) {
			t.Fatalf("an answer changed after a caller changed its copy: %v", err)
		}
		for i := range answer.RegistrationBytes {
			answer.RegistrationBytes[i] = 0
		}
		for i := range answer.EvidenceBytes {
			answer.EvidenceBytes[i] = 0
		}
		answer.Registration.PublicKey = [32]byte{}
	}
	for i := range first.EvidenceBytes {
		first.EvidenceBytes[i] = 0
	}
	// the caller's own input stays the caller's too
	input := bytes.Clone(row.evidenceBytes)
	if _, err := cache.decodeRecord(row.registrationHash, input, row.evidenceHash); err != nil {
		t.Fatal(err)
	}
	input[0] ^= 0xff
	if answer, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash); err != nil || !reflect.DeepEqual(answer, want) {
		t.Fatalf("changing a read's input changed the remembered record: %v", err)
	}
}

// The entries' bytes stay within the bound; the least recently used go first,
// and nothing is remembered without a bound.
func TestStClientKeyRecordCacheStaysWithinItsByteBound(t *testing.T) {
	rows := newStClientKeyRecordCacheTestRows(t, 3)
	record, err := decodeStClientKeyHistoryRecordBytes(rows[0].registrationHash, rows[0].evidenceBytes, rows[0].evidenceHash)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("a record: %d evidence bytes, %d registration bytes", len(record.EvidenceBytes), len(record.RegistrationBytes))
	entryByteCount := int64(len(rows[0].registrationHash)+len(record.RegistrationBytes)+len(record.EvidenceBytes)+len(record.EvidenceHash)) + stClientKeyRecordCacheEntryOverheadByteCount
	// room for three entries of about this size, not four
	maxByteCount := 3*entryByteCount + entryByteCount/2
	cache, decodeCount := newStClientKeyRecordCacheCounting(maxByteCount)
	for _, row := range rows {
		if _, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash); err != nil {
			t.Fatal(err)
		}
		// the first row stays the most recently used
		if _, err := cache.decodeRecord(rows[0].registrationHash, rows[0].evidenceBytes, rows[0].evidenceHash); err != nil {
			t.Fatal(err)
		}
		entryCount, byteCount := cache.size()
		if maxByteCount < byteCount || 3 < entryCount {
			t.Fatalf("%d entries take %d bytes, over the bound %d", entryCount, byteCount, maxByteCount)
		}
	}
	if cache.evictCount.Load() != uint64(len(rows)-3) {
		t.Fatalf("%d evictions for %d rows in room for 3", cache.evictCount.Load(), len(rows))
	}
	before := decodeCount.Load()
	if _, err := cache.decodeRecord(rows[0].registrationHash, rows[0].evidenceBytes, rows[0].evidenceHash); err != nil || decodeCount.Load() != before {
		t.Fatalf("the most recently used row was evicted: %v", err)
	}
	last := rows[len(rows)-1]
	if _, err := cache.decodeRecord(last.registrationHash, last.evidenceBytes, last.evidenceHash); err != nil || decodeCount.Load() != before {
		t.Fatalf("the last row stored was evicted: %v", err)
	}
	if _, err := cache.decodeRecord(rows[1].registrationHash, rows[1].evidenceBytes, rows[1].evidenceHash); err != nil || decodeCount.Load() != before+1 {
		t.Fatalf("the least recently used row still answered: %v", err)
	}

	none, noneDecodeCount := newStClientKeyRecordCacheCounting(0)
	for range 3 {
		if _, err := none.decodeRecord(rows[0].registrationHash, rows[0].evidenceBytes, rows[0].evidenceHash); err != nil {
			t.Fatal(err)
		}
	}
	if entryCount, _ := none.size(); entryCount != 0 || noneDecodeCount.Load() != 3 {
		t.Fatalf("a cache without a bound kept %d entries and decoded %d times", entryCount, noneDecodeCount.Load())
	}
}

// A service's bound keeps 20,000 records of a usual size, so a second read of
// each is answered without a decode. The 32 MiB every process had before
// 2026-12-22 kept about 9,000 of them, and a second round over more rows than
// that found none (server CPUOPT21.md, do now 6).
func TestResizeStClientKeyRecordCacheKeepsAServiceWorkingSet(t *testing.T) {
	const recordCount = 20000
	registrationHash := bytes.Repeat([]byte{1}, 32)
	registrationBytes := bytes.Repeat([]byte{2}, 1228)
	// a decode of the usual size, whose cost is its count
	decodeCount := 0
	cache := newStClientKeyRecordCache(defaultStClientKeyRecordCacheSettings(), func(registrationHash []byte, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error) {
		decodeCount += 1
		return StClientKeyHistoryRecord{
			RegistrationBytes: registrationBytes,
			EvidenceHash:      evidenceHash,
			EvidenceBytes:     evidenceBytes,
		}, nil
	})
	previous := stClientKeyRecords
	stClientKeyRecords = cache
	t.Cleanup(func() {
		stClientKeyRecords = previous
	})
	// the records of the second round that had to be decoded again
	secondRoundDecodes := func() int {
		for round := range 2 {
			if round == 1 {
				decodeCount = 0
			}
			for i := range recordCount {
				evidenceBytes := bytes.Repeat([]byte{byte(i), byte(i >> 8)}, 921)
				if _, err := cache.decodeRecord(registrationHash, evidenceBytes, fmt.Sprintf("%064x", i)); err != nil {
					t.Fatal(err)
				}
			}
		}
		return decodeCount
	}

	if decodes := secondRoundDecodes(); decodes != recordCount {
		t.Fatalf("the default bound decoded %d of %d records again, want all", decodes, recordCount)
	}

	ResizeStClientKeyRecordCache(ServiceStClientKeyRecordCacheMaxByteCount)
	if decodes := secondRoundDecodes(); decodes != 0 {
		t.Fatalf("a service's bound decoded %d of %d records again", decodes, recordCount)
	}
	if entryCount, byteCount := cache.size(); entryCount != recordCount || ServiceStClientKeyRecordCacheMaxByteCount < byteCount {
		t.Fatalf("a service's bound holds %d records, %d bytes", entryCount, byteCount)
	}

	// a lower bound holds at once, and none remembers nothing
	ResizeStClientKeyRecordCache(1024 * 1024)
	if entryCount, byteCount := cache.size(); entryCount == 0 || 1024*1024 < byteCount {
		t.Fatalf("a bound of 1 MiB holds %d records, %d bytes", entryCount, byteCount)
	}
	ResizeStClientKeyRecordCache(0)
	if entryCount, byteCount := cache.size(); entryCount != 0 || byteCount != 0 {
		t.Fatalf("no bound holds %d records, %d bytes", entryCount, byteCount)
	}
}

// Readers at once, of good and changed rows, each get the full decode's
// answer (run with the race detector).
func TestStClientKeyRecordCacheConcurrentReadersGetTheFullDecode(t *testing.T) {
	rows := newStClientKeyRecordCacheTestRows(t, 3)
	reads := append(append([]stClientKeyRecordCacheTestRow{}, rows...), stClientKeyRecordCacheTestChangedRows(rows)...)
	type answer struct {
		record StClientKeyHistoryRecord
		err    error
	}
	wants := make([]answer, len(reads))
	for i, read := range reads {
		wants[i].record, wants[i].err = decodeStClientKeyHistoryRecordBytes(read.registrationHash, read.evidenceBytes, read.evidenceHash)
	}
	// room for about two rows, so readers also evict each other's
	cache, _ := newStClientKeyRecordCacheCounting(2 * (int64(len(rows[0].evidenceBytes))*2 + stClientKeyRecordCacheEntryOverheadByteCount))
	var wait sync.WaitGroup
	errs := make(chan error, 8)
	for reader := range 8 {
		wait.Go(func() {
			for round := range 20 {
				i := (reader*7 + round*5) % len(reads)
				read := reads[i]
				record, err := cache.decodeRecord(read.registrationHash, read.evidenceBytes, read.evidenceHash)
				if (err == nil) != (wants[i].err == nil) || !reflect.DeepEqual(record, wants[i].record) {
					errs <- err
					return
				}
			}
		})
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a concurrent read differs from the full decode: %v", err)
	}
}

// A good row read again, with and without the checked records.
func BenchmarkStClientKeyRecordDecodeFull(b *testing.B) {
	row := newStClientKeyRecordCacheTestRows(b, 1)[1]
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeStClientKeyHistoryRecordBytes(row.registrationHash, row.evidenceBytes, row.evidenceHash); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStClientKeyRecordDecodeRemembered(b *testing.B) {
	row := newStClientKeyRecordCacheTestRows(b, 1)[1]
	cache, _ := newStClientKeyRecordCacheCounting(defaultStClientKeyRecordCacheSettings().MaxByteCount)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := cache.decodeRecord(row.registrationHash, row.evidenceBytes, row.evidenceHash); err != nil {
			b.Fatal(err)
		}
	}
}

// The registration hash a sealed row stores is the hash of its payload, which
// the test rows rely on.
func TestStClientKeyRecordCacheTestRowsAreStoredRows(t *testing.T) {
	for _, row := range newStClientKeyRecordCacheTestRows(t, 2) {
		record, err := decodeStClientKeyHistoryRecordBytes(row.registrationHash, row.evidenceBytes, row.evidenceHash)
		if err != nil {
			t.Fatal(err)
		}
		if hash := sha256.Sum256(record.RegistrationBytes); !bytes.Equal(hash[:], row.registrationHash) {
			t.Fatal("a test row's registration hash is not its payload's")
		}
	}
}
