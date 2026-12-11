// The removal's rules against an in-memory store: only verified client-key
// registrations created before the cutoff are removed, at both layouts;
// anything else, or any item with an object that fails a check, keeps every
// object; the cutoff can be no younger than the minimum age; a dry run
// changes nothing; a retried item counts every layout it removed; the journal
// samples removed items; the load gates close above their thresholds; and a
// removed registration whose row PostgreSQL holds is published again and
// read back. Every key, signer and identity is synthetic.
package evidencemove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

// Registrations in these tests are created in 2023; the cutoff is in 2024.
var testRemoveCutoff = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

// One genuine operator-signed client-key registration wrapper for a
// synthetic client, created at createdAt.
func newTestRegistration(t testing.TB, client byte, createdAt time.Time) testEvidence {
	t.Helper()
	rootKey, err := crypto.HexToECDSA(strings.Repeat("21", 32))
	if err != nil {
		t.Fatal(err)
	}
	artifactKey, err := crypto.HexToECDSA(strings.Repeat("22", 32))
	if err != nil {
		t.Fatal(err)
	}
	deployment := "synthetic-removal"
	domain := protocol.ClientKeyHistoryDomain{ChainID: 31337, GenesisHash: [32]byte{1}, Netuid: 77, Coordinator: common.Address{2}, SettlementVault: common.Address{3}, DeploymentIDHash: sha256.Sum256([]byte(deployment)), PolicyHash: [32]byte{4}, NoID: 1}
	registration := protocol.ClientKeyRegistration{Domain: domain, ClientID: [16]byte{client}, NetworkID: [16]byte{7}, Generation: 1, Present: true, PublicKey: [32]byte{client, 8}, EffectiveBoundary: protocol.ClientKeyEffectiveBoundary{Block: 70, Hash: [32]byte{9}}}
	if err := protocol.SignClientKeyRegistration(&registration, rootKey); err != nil {
		t.Fatal(err)
	}
	encoded, contentHash, err := startifact.SealClientKeyRegistrationEvidence(deployment, registration, artifactKey, createdAt)
	if err != nil {
		t.Fatal(err)
	}
	return testEvidence{hash: strings.TrimPrefix(contentHash, "sha256:"), bytes: encoded}
}

// A signed envelope of another kind, with a payload of its own.
func newTestEvidenceOfKind(t testing.TB, kind string) testEvidence {
	t.Helper()
	key, err := crypto.HexToECDSA(strings.Repeat("23", 32))
	if err != nil {
		t.Fatal(err)
	}
	envelope := &startifact.EvidenceEnvelope{
		DeploymentID: "synthetic-removal",
		ChainID:      31337,
		GenesisHash:  "0x" + strings.Repeat("01", 32),
		Netuid:       77,
		Kind:         kind,
		CreatedAt:    time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		Payload:      json.RawMessage(`{"synthetic":true}`),
	}
	if err := startifact.SignEvidence(envelope, key); err != nil {
		t.Fatal(err)
	}
	encoded, err := startifact.EvidenceBytes(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return testEvidence{hash: strings.TrimPrefix(envelope.ContentHash, "sha256:"), bytes: encoded}
}

func testRemover(t testing.TB, store ObjectStore, items []Item, checkpointPath string) *Mover {
	t.Helper()
	mover := testMover(t, store, items, checkpointPath)
	mover.Settings.RemoveCreatedBefore = testRemoveCutoff
	return mover
}

func requireStored(t testing.TB, store *memoryStore, key string, want []byte) {
	t.Helper()
	data, ok := store.get(key)
	if !ok || string(data) != string(want) {
		t.Fatalf("%s: the object is missing or altered", key)
	}
}

// Old registrations stored flat only, sharded only and at both keys are
// removed at every key they occupy, and each layout is counted.
func TestRemoveTakesVerifiedOldRegistrationsAtEveryKey(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	flatOnly, shardedOnly, both := newTestRegistration(t, 1, createdAt), newTestRegistration(t, 2, createdAt), newTestRegistration(t, 3, createdAt)
	store := newMemoryStore()
	store.put(testKeys(t, flatOnly.hash).Flat, flatOnly.bytes)
	store.put(testKeys(t, shardedOnly.hash).Sharded, shardedOnly.bytes)
	store.put(testKeys(t, both.hash).Flat, both.bytes)
	store.put(testKeys(t, both.hash).Sharded, both.bytes)
	evidence := []testEvidence{flatOnly, shardedOnly, both}
	directory := t.TempDir()
	mover := testRemover(t, store, testItems(evidence), filepath.Join(directory, "checkpoint.json"))
	journal, err := OpenJSONL(filepath.Join(directory, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	mover.Journal = journal
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	journal.Close()
	if !report.Finished {
		t.Fatalf("the run did not finish: %s", report.Stopped)
	}
	counts := report.Counts
	if counts.RemovedItems != 3 || counts.RemovedFlat != 2 || counts.RemovedSharded != 2 || counts.Kept != 0 || counts.Refused != 0 {
		t.Fatalf("counts %+v, want 3 items removed: 2 flat and 2 sharded objects", counts)
	}
	wantBytes := int64(len(flatOnly.bytes) + len(shardedOnly.bytes) + 2*len(both.bytes))
	if counts.RemovedBytes != wantBytes {
		t.Fatalf("removed %d bytes, want %d", counts.RemovedBytes, wantBytes)
	}
	for _, entry := range evidence {
		keys := testKeys(t, entry.hash)
		for _, key := range []string{keys.Flat, keys.Sharded} {
			if _, ok := store.get(key); ok {
				t.Fatalf("%s is still stored", key)
			}
		}
	}
	if mover.Checkpoint.State.Counts.RemovedItems != 3 {
		t.Fatalf("the checkpoint counts %d removed items, want 3", mover.Checkpoint.State.Counts.RemovedItems)
	}
	removed, err := ReadJournalRemovedItems(filepath.Join(directory, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 3 {
		t.Fatalf("the journal records %d removed items, want 3", len(removed))
	}
	for _, item := range removed {
		if item.Cursor == (Cursor{}) || item.Size == 0 {
			t.Fatalf("the journal's removed item %+v lacks its cursor or size", item)
		}
	}
}

// A registration created at or after the cutoff keeps every object, and one
// before it on the same run is removed.
func TestRemoveKeepsRegistrationsCreatedAtOrAfterTheCutoff(t *testing.T) {
	old := newTestRegistration(t, 1, testRemoveCutoff.Add(-time.Nanosecond))
	atCutoff := newTestRegistration(t, 2, testRemoveCutoff)
	store := newMemoryStore()
	store.put(testKeys(t, old.hash).Flat, old.bytes)
	store.put(testKeys(t, atCutoff.hash).Flat, atCutoff.bytes)
	store.put(testKeys(t, atCutoff.hash).Sharded, atCutoff.bytes)
	mover := testRemover(t, store, testItems([]testEvidence{old, atCutoff}), filepath.Join(t.TempDir(), "checkpoint.json"))
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Counts.RemovedItems != 1 || report.Counts.Kept != 1 {
		t.Fatalf("counts %+v, want one removed and one kept", report.Counts)
	}
	if _, ok := store.get(testKeys(t, old.hash).Flat); ok {
		t.Fatal("the old registration is still stored")
	}
	requireStored(t, store, testKeys(t, atCutoff.hash).Flat, atCutoff.bytes)
	requireStored(t, store, testKeys(t, atCutoff.hash).Sharded, atCutoff.bytes)
}

// Evidence of another kind, an observation, a registration-kind envelope
// whose payload is not a typed registration, and bytes that are not the
// key's content are each refused with every object kept.
func TestRemoveRefusesAnythingButAVerifiedClientKeyRegistration(t *testing.T) {
	otherKind := newTestEvidenceOfKind(t, "epoch-usage-v1")
	observation := newTestEvidenceOfKind(t, startifact.ClientKeyObservationEvidenceKind)
	untyped := newTestEvidence(t, 1)
	misplaced := newTestRegistration(t, 4, time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC))
	other := newTestRegistration(t, 5, time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC))
	store := newMemoryStore()
	store.put(testKeys(t, otherKind.hash).Flat, otherKind.bytes)
	store.put(testKeys(t, observation.hash).Sharded, observation.bytes)
	store.put(testKeys(t, untyped.hash).Flat, untyped.bytes)
	// another registration's bytes at misplaced's key
	store.put(testKeys(t, misplaced.hash).Flat, other.bytes)
	evidence := []testEvidence{otherKind, observation, untyped, misplaced}
	items := testItems(evidence)
	// the source's size check would refuse the misplaced bytes first; this
	// item has none, so the content checks decide
	items[3].Size = 0
	directory := t.TempDir()
	mover := testRemover(t, store, items, filepath.Join(directory, "checkpoint.json"))
	refusals, err := OpenJSONL(mover.Checkpoint.RefusalsPath())
	if err != nil {
		t.Fatal(err)
	}
	mover.Refusals = refusals
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	refusals.Close()
	if report.Counts.Refused != 4 || report.Counts.RemovedItems != 0 {
		t.Fatalf("counts %+v, want 4 refused and none removed", report.Counts)
	}
	requireStored(t, store, testKeys(t, otherKind.hash).Flat, otherKind.bytes)
	requireStored(t, store, testKeys(t, observation.hash).Sharded, observation.bytes)
	requireStored(t, store, testKeys(t, untyped.hash).Flat, untyped.bytes)
	requireStored(t, store, testKeys(t, misplaced.hash).Flat, other.bytes)
	if slices.ContainsFunc(store.requests(), func(request string) bool { return strings.HasPrefix(request, "remove ") }) {
		t.Fatal("a refused item sent a remove")
	}
	data, err := os.ReadFile(mover.Checkpoint.RefusalsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`is \"epoch-usage-v1\" evidence`, `is \"client-key-observation-v1\" evidence`, "not a canonical client-key registration wrapper", "names content hash"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("the refusals do not record %q:\n%s", want, data)
		}
	}
}

// An item whose sharded object holds other bytes than its verified flat
// object keeps both.
func TestRemoveRefusesAnItemWhenOneLayoutFailsItsCheck(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	entry, other := newTestRegistration(t, 1, createdAt), newTestRegistration(t, 2, createdAt)
	keys := testKeys(t, entry.hash)
	store := newMemoryStore()
	store.put(keys.Flat, entry.bytes)
	store.put(keys.Sharded, other.bytes)
	items := testItems([]testEvidence{entry})
	items[0].Size = 0
	mover := testRemover(t, store, items, filepath.Join(t.TempDir(), "checkpoint.json"))
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Counts.Refused != 1 || report.Counts.RemovedItems != 0 {
		t.Fatalf("counts %+v, want the item refused", report.Counts)
	}
	requireStored(t, store, keys.Flat, entry.bytes)
	requireStored(t, store, keys.Sharded, other.bytes)
}

// A dry run reads and classifies but sends no remove and writes no
// checkpoint progress.
func TestRemoveDryRunChangesNothing(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	entry := newTestRegistration(t, 1, createdAt)
	keys := testKeys(t, entry.hash)
	store := newMemoryStore()
	store.put(keys.Flat, entry.bytes)
	store.put(keys.Sharded, entry.bytes)
	mover := testRemover(t, store, testItems([]testEvidence{entry}), "")
	mover.Settings.DryRun = true
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Counts.WouldRemove != 1 || report.Counts.RemovedFlat != 1 || report.Counts.RemovedSharded != 1 || report.Counts.RemovedItems != 0 {
		t.Fatalf("counts %+v, want one item that would remove both layouts", report.Counts)
	}
	requireStored(t, store, keys.Flat, entry.bytes)
	requireStored(t, store, keys.Sharded, entry.bytes)
	if slices.ContainsFunc(store.requests(), func(request string) bool { return strings.HasPrefix(request, "remove ") }) {
		t.Fatal("a dry run sent a remove")
	}
}

// A cutoff younger than the minimum age is refused before anything runs.
func TestRemoveRefusesACutoffYoungerThanItsMinimumAge(t *testing.T) {
	settings := DefaultSettings()
	settings.RemoveCreatedBefore = time.Now().Add(-settings.RemoveMinimumAge + time.Hour)
	if err := settings.Validate(); err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("a cutoff an hour inside the minimum age validated: %v", err)
	}
	settings.RemoveCreatedBefore = time.Now().Add(-settings.RemoveMinimumAge - time.Hour)
	if err := settings.Validate(); err != nil {
		t.Fatalf("a cutoff past the minimum age was refused: %v", err)
	}
	if settings.RemoveMinimumAge != 22*24*time.Hour {
		t.Fatalf("the default minimum age is %s, not the owner's 22 days", settings.RemoveMinimumAge)
	}
}

// When the sharded remove fails after the flat object was removed, the retry
// removes the sharded object and the result counts both layouts.
func TestRemoveRetryCountsEveryLayoutRemoved(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	entry := newTestRegistration(t, 1, createdAt)
	keys := testKeys(t, entry.hash)
	store := newMemoryStore()
	store.put(keys.Flat, entry.bytes)
	store.put(keys.Sharded, entry.bytes)
	var failed atomic.Bool
	store.fault = func(operation string, key string) error {
		if operation == "remove" && key == keys.Sharded && failed.CompareAndSwap(false, true) {
			return errors.New("synthetic transient failure")
		}
		return nil
	}
	mover := testRemover(t, store, testItems([]testEvidence{entry}), filepath.Join(t.TempDir(), "checkpoint.json"))
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Counts.RemovedItems != 1 || report.Counts.RemovedFlat != 1 || report.Counts.RemovedSharded != 1 {
		t.Fatalf("counts %+v, want one item with both layouts removed", report.Counts)
	}
	if report.Failures["transient"] != 1 {
		t.Fatalf("failures %v, want the one transient failure", report.Failures)
	}
	for _, key := range []string{keys.Flat, keys.Sharded} {
		if _, ok := store.get(key); ok {
			t.Fatalf("%s is still stored", key)
		}
	}
}

// The journal keeps the first and then every third removed item.
func TestRemoveJournalSamplesRemovedItems(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	evidence := []testEvidence{}
	store := newMemoryStore()
	for client := range byte(7) {
		entry := newTestRegistration(t, client+1, createdAt)
		evidence = append(evidence, entry)
		store.put(testKeys(t, entry.hash).Flat, entry.bytes)
	}
	directory := t.TempDir()
	mover := testRemover(t, store, testItems(evidence), filepath.Join(directory, "checkpoint.json"))
	mover.Settings.JournalRemovedEvery = 3
	journal, err := OpenJSONL(filepath.Join(directory, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	mover.Journal = journal
	report, err := mover.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	journal.Close()
	if report.Counts.RemovedItems != 7 {
		t.Fatalf("removed %d items, want 7", report.Counts.RemovedItems)
	}
	removed, err := ReadJournalRemovedItems(filepath.Join(directory, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 3 {
		t.Fatalf("the journal keeps %d removed items, want 3 (the 1st, 4th and 7th)", len(removed))
	}
}

// Each load gate closes when its query answers above its threshold, and
// opens at or below it.
func TestMinioLoadGatesCloseAboveTheirThresholds(t *testing.T) {
	settings := DefaultMinioLoadGateSettings()
	var answers atomic.Value
	answers.Store(map[string]float64{})
	mimir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		value := 0.0
		for fragment, answer := range answers.Load().(map[string]float64) {
			if strings.Contains(query, fragment) {
				value = answer
			}
		}
		fmt.Fprintf(w, `{"status":"success","data":{"result":[{"value":[0,"%g"]}]}}`, value)
	}))
	defer mimir.Close()
	gates := MinioLoadGates(mimir.URL, settings)
	if len(gates) != 4 {
		t.Fatalf("%d gates, want 4", len(gates))
	}
	fragments := []string{"minio_api_requests_5xx_errors_total", "minio_api_requests_ttfb_seconds_distribution", `mode=~"user`, `mode="iowait"`}
	maxima := []float64{settings.Max5xxPerSecond, settings.MaxSlowShare, settings.MaxHostBusy, settings.MaxHostIowait}
	for index, gate := range gates {
		answers.Store(map[string]float64{fragments[index]: maxima[index]})
		if state := gate.Check(context.Background()); !state.Open {
			t.Fatalf("%s closed at its threshold: %s", gate.Name(), state.Reason)
		}
		answers.Store(map[string]float64{fragments[index]: 2 * maxima[index]})
		if state := gate.Check(context.Background()); state.Open {
			t.Fatalf("%s stayed open at twice its threshold", gate.Name())
		}
	}
}

// A removed registration whose row PostgreSQL holds is published again from
// that row and reads back; one whose row is gone is counted as such.
func TestVerifyRemovedRecreatesFromHistory(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	inHistory, gone := newTestRegistration(t, 1, createdAt), newTestRegistration(t, 2, createdAt)
	items := testItems([]testEvidence{inHistory, gone})
	load := func(ctx context.Context, cursors []Cursor) (map[Cursor]HistoryEvidence, error) {
		return map[Cursor]HistoryEvidence{
			items[0].Cursor: {Hash: "sha256:" + inHistory.hash, Evidence: inHistory.bytes},
		}, nil
	}
	publisher := server.NewLocalBlobStore(t.TempDir(), testPrefix)
	keeper := NewGateKeeper(t.Logf, newTestGate(true))
	keeper.CheckNow(context.Background())
	report, err := VerifyRemoved(context.Background(), newMemoryStore(), publisher, testPrefix, items, load, keeper, NewPacer(5000), 1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	if report.Sampled != 2 || report.Gone != 2 || report.InHistory != 1 || report.Recreated != 1 || report.HistoryGone != 1 || len(report.Failures) != 0 {
		t.Fatalf("report %+v, want both gone, one recreated from its row and one with its row gone", report)
	}
	if err := ReadThroughReaders(context.Background(), publisher, inHistory.hash, 1024*1024); err != nil {
		t.Fatalf("the recreated registration does not read through the readers: %v", err)
	}
}

// Only records whose row PostgreSQL still holds, with the record's hash, are
// kept for a canary remove-verify can publish again.
func TestSnapshotRecordsInHistoryKeepsRowsWithTheirHash(t *testing.T) {
	createdAt := time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC)
	live, changed, gone := newTestRegistration(t, 1, createdAt), newTestRegistration(t, 2, createdAt), newTestRegistration(t, 3, createdAt)
	record := func(entry testEvidence) SnapshotRecord {
		hash, err := hex.DecodeString(entry.hash)
		if err != nil {
			t.Fatal(err)
		}
		snapshotRecord := SnapshotRecord{ClientId: server.NewId(), Generation: 1, Size: uint32(len(entry.bytes))}
		copy(snapshotRecord.Hash[:], hash)
		return snapshotRecord
	}
	records := []SnapshotRecord{record(live), record(changed), record(gone)}
	load := func(ctx context.Context, cursors []Cursor) (map[Cursor]HistoryEvidence, error) {
		return map[Cursor]HistoryEvidence{
			records[0].Cursor(): {Hash: "sha256:" + live.hash, Evidence: live.bytes},
			// the row now names other evidence
			records[1].Cursor(): {Hash: "sha256:" + gone.hash, Evidence: gone.bytes},
		}, nil
	}
	inHistory, err := SnapshotRecordsInHistory(context.Background(), records, load)
	if err != nil {
		t.Fatal(err)
	}
	if len(inHistory) != 1 || inHistory[0] != records[0] {
		t.Fatalf("kept %v, want only the record whose row still holds its hash", inHistory)
	}
}
