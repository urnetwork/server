package model

import (
	"context"
	"errors"
	"maps"
	mathrand "math/rand/v2"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A write removes only the stale minutes since its owner's last applied write
// to the provider (CPUOPT10.md, data item 8). These tests hold the hashes to
// the ones the whole stale range leaves, with many writers.

// A store that fails the writes decide says, applying a failed write first
// when decide says so: an EXEC that ran and whose answer was lost.
type narrowingTestStore struct {
	*testingProviderAppearanceStore
	decide func(write *providerAppearanceWrite) (apply bool, err error)
	// the names the writes removed
	staleFieldCount int
}

func (self *narrowingTestStore) writeAll(ctx context.Context, writes []*providerAppearanceWrite, parallel int) []error {
	errs := make([]error, len(writes))
	for i, write := range writes {
		apply, err := self.decide(write)
		if apply {
			self.apply(write)
			self.staleFieldCount += len(write.staleFields)
		}
		errs[i] = err
	}
	return errs
}

// One writer process in both worlds: its owner, which narrows its writes, and
// the counts the owner holds, which the same flush writes with the whole range
// in the other world.
type narrowingTestWriter struct {
	appearances *ProviderAppearances
	offset      time.Duration
	// client -> minute -> count, pending in the whole range world
	clientMinuteCounts map[server.Id]map[int64]int64
}

// Writers on clocks a few minutes apart (and some jumps of those clocks,
// back and forth) record and flush for many providers, with gaps from seconds
// to past the expiry, failures applied and not, and restarts. After every
// flush every provider's hash is the same in both worlds. A fixed seed keeps
// the run the same every time.
func TestProviderAppearanceNarrowedWritesLeaveTheSameHashes(t *testing.T) {
	random := mathrand.New(mathrand.NewPCG(1204, 5))
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	nowFunc := func() time.Time {
		return now
	}

	step := 0
	failedStep := func(clientId server.Id) (bool, bool) {
		// a fixed function of the step and the provider, so both worlds fail
		// the same writes the same way
		code := (uint64(step)*2654435761 + uint64(clientId[15]) + 31*uint64(clientId[14])) % 17
		return code == 0, code == 1
	}
	wholeStore := &narrowingTestStore{testingProviderAppearanceStore: newTestingProviderAppearanceStore(nowFunc)}
	narrowStore := &narrowingTestStore{testingProviderAppearanceStore: newTestingProviderAppearanceStore(nowFunc)}
	for _, store := range []*narrowingTestStore{wholeStore, narrowStore} {
		store.decide = func(write *providerAppearanceWrite) (bool, error) {
			failApplied, failNotApplied := failedStep(write.clientId)
			switch {
			case failApplied:
				return true, errors.New("the answer was lost")
			case failNotApplied:
				return false, errors.New("redis: connection refused")
			default:
				return true, nil
			}
		}
	}

	clientIds := []server.Id{}
	for range 12 {
		clientIds = append(clientIds, server.NewId())
	}
	newWriter := func() *narrowingTestWriter {
		writer := &narrowingTestWriter{
			offset:             time.Duration(random.IntN(11*60)-5*60) * time.Second,
			clientMinuteCounts: map[server.Id]map[int64]int64{},
		}
		settings := testingProviderAppearanceSettings()
		writer.appearances = newProviderAppearancesWithoutRun(context.Background(), settings, narrowStore, func() time.Time {
			return now.Add(writer.offset)
		})
		writer.appearances.logFunc = func(string, ...any) {}
		return writer
	}
	writers := []*narrowingTestWriter{}
	for range 5 {
		writers = append(writers, newWriter())
	}

	flush := func(writer *narrowingTestWriter) {
		step += 1
		writer.appearances.flush(context.Background())
		nowMinute := providerAppearanceMinute(now.Add(writer.offset))
		writes := []*providerAppearanceWrite{}
		for clientId, minuteCounts := range writer.clientMinuteCounts {
			write, _ := newProviderAppearanceWrite(clientId, minuteCounts, nowMinute)
			if 0 < len(write.fieldIncrements) {
				writes = append(writes, write)
			}
		}
		writer.clientMinuteCounts = map[server.Id]map[int64]int64{}
		wholeStore.writeAll(context.Background(), writes, 1)

		for _, clientId := range clientIds {
			key := providerAppearanceKey(clientId)
			wholeHash := wholeStore.hash(key)
			narrowHash := narrowStore.hash(key)
			if !maps.Equal(wholeHash, narrowHash) {
				t.Fatalf("step %d: provider hashes differ\nwhole range: %v\nnarrowed:    %v", step, wholeHash, narrowHash)
			}
		}
	}

	writeCount := 0
	for round := 0; round < 400; round += 1 {
		// an active stretch: flushes every few seconds by every writer
		activeEnd := now.Add(time.Duration(random.IntN(40*60)) * time.Second)
		for now.Before(activeEnd) {
			now = now.Add(time.Duration(1+random.IntN(6)) * time.Second)
			writer := writers[random.IntN(len(writers))]
			for range 1 + random.IntN(4) {
				clientId := clientIds[random.IntN(len(clientIds))]
				recordTime := now.Add(writer.offset)
				writer.appearances.Record([]server.Id{clientId}, recordTime)
				minute := providerAppearanceMinute(recordTime)
				minuteCounts, ok := writer.clientMinuteCounts[clientId]
				if !ok {
					minuteCounts = map[int64]int64{}
					writer.clientMinuteCounts[clientId] = minuteCounts
				}
				minuteCounts[minute] += 1
			}
			if random.IntN(3) == 0 {
				flush(writer)
				writeCount += 1
			}
		}
		for _, writer := range writers {
			flush(writer)
		}
		switch random.IntN(8) {
		case 0:
			// a restart: the pending counts are lost in both worlds
			i := random.IntN(len(writers))
			writers[i] = newWriter()
		case 1:
			// a clock jump, back or forward
			writer := writers[random.IntN(len(writers))]
			writer.offset += time.Duration(random.IntN(5*60)-150) * time.Second
			writer.offset = max(-5*time.Minute, min(5*time.Minute, writer.offset))
		}
		// idle, from a moment to past the expiry
		now = now.Add(time.Duration(random.IntN(80*60)) * time.Second)
	}
	if writeCount < 10000 {
		t.Fatalf("only %d flushes", writeCount)
	}
	// one write in eight fails here, and the next write of its provider
	// removes the whole range again, so the names fall by about a factor of 5
	if narrowStore.staleFieldCount*3 > wholeStore.staleFieldCount {
		t.Fatalf("the narrowed writes removed %d names, the whole range %d: not narrowed", narrowStore.staleFieldCount, wholeStore.staleFieldCount)
	}
	t.Logf("%d flushes; names removed: whole range %d, narrowed %d", writeCount, wholeStore.staleFieldCount, narrowStore.staleFieldCount)
}

// A provider offered every few seconds by one api process: its writes remove
// one name a minute instead of 70 a write, which is the saving.
func TestProviderAppearanceWritesRemoveOnlyNewlyStaleMinutes(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	nowFunc := func() time.Time {
		return now
	}
	store := &narrowingTestStore{
		testingProviderAppearanceStore: newTestingProviderAppearanceStore(nowFunc),
		decide: func(*providerAppearanceWrite) (bool, error) {
			return true, nil
		},
	}
	appearances := newProviderAppearancesWithoutRun(context.Background(), testingProviderAppearanceSettings(), store, nowFunc)
	clientId := server.NewId()

	writeCount := 0
	for range 2 * 60 * 12 {
		now = now.Add(5 * time.Second)
		appearances.Record([]server.Id{clientId}, now)
		appearances.flush(context.Background())
		writeCount += 1
	}
	// the first write removes the whole range, then one name a minute
	if expect := int(providerAppearanceStaleBuckets) + 2*60; store.staleFieldCount != expect {
		t.Fatalf("%d writes removed %d names, want %d", writeCount, store.staleFieldCount, expect)
	}
	t.Logf("%d writes over two hours removed %d names; the whole range removes %d", writeCount, store.staleFieldCount, writeCount*int(providerAppearanceStaleBuckets))

	// a failed write may have been applied or not: the next write removes the
	// whole range again
	store.decide = func(*providerAppearanceWrite) (bool, error) {
		return false, errors.New("redis: connection refused")
	}
	now = now.Add(5 * time.Second)
	appearances.Record([]server.Id{clientId}, now)
	appearances.flush(context.Background())
	store.decide = func(*providerAppearanceWrite) (bool, error) {
		return true, nil
	}
	before := store.staleFieldCount
	now = now.Add(5 * time.Second)
	appearances.Record([]server.Id{clientId}, now)
	appearances.flush(context.Background())
	if removed := store.staleFieldCount - before; removed != int(providerAppearanceStaleBuckets) {
		t.Fatalf("the write after a failure removed %d names, want the whole range", removed)
	}
}

// The owner keeps at most MaxLastWrites providers; the rest remove the whole
// range, and minutes too old to narrow a write are dropped.
func TestProviderAppearanceLastWritesAreBounded(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	nowFunc := func() time.Time {
		return now
	}
	store := &narrowingTestStore{
		testingProviderAppearanceStore: newTestingProviderAppearanceStore(nowFunc),
		decide: func(*providerAppearanceWrite) (bool, error) {
			return true, nil
		},
	}
	settings := testingProviderAppearanceSettings()
	settings.MaxLastWrites = 10
	appearances := newProviderAppearancesWithoutRun(context.Background(), settings, store, nowFunc)
	clientIds := []server.Id{}
	for range 25 {
		clientIds = append(clientIds, server.NewId())
	}
	appearances.Record(clientIds, now)
	appearances.flush(context.Background())
	if count := len(appearances.clientLastWriteMinutes); count != 10 {
		t.Fatalf("%d last writes kept, want 10", count)
	}
	now = now.Add(time.Duration(providerAppearanceStaleBuckets+2) * time.Minute)
	appearances.Record(clientIds[:1], now)
	appearances.flush(context.Background())
	if count := len(appearances.clientLastWriteMinutes); count != 1 {
		t.Fatalf("%d last writes kept after the others aged out, want 1", count)
	}
}

func BenchmarkProviderAppearanceWriteWholeRange(b *testing.B) {
	clientId := server.NewId()
	nowMinute := providerAppearanceMinute(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	minuteCounts := map[int64]int64{nowMinute: 3}
	b.ReportAllocs()
	for b.Loop() {
		newProviderAppearanceWrite(clientId, minuteCounts, nowMinute)
	}
}

func BenchmarkProviderAppearanceWriteSameMinute(b *testing.B) {
	clientId := server.NewId()
	nowMinute := providerAppearanceMinute(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	minuteCounts := map[int64]int64{nowMinute: 3}
	b.ReportAllocs()
	for b.Loop() {
		newProviderAppearanceWriteSince(clientId, minuteCounts, nowMinute, nowMinute, true)
	}
}
