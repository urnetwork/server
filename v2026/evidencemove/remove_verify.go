// The check of a removal against its journal, for a sample of the items it
// removed: neither key holds an object any more (or a reader published it
// again since, as it should), and for each item whose st_client_key_history
// row PostgreSQL still holds, the observation routes' own publication
// (startifact.PublishClientKeyEvidence, as SnClientKeyObservation calls it)
// creates the object again from that row, and it then reads through
// GET /sn/evidence's path (ReadThroughReaders). An item whose row is gone is
// counted: no observation can name it. The only writes are those
// publications, of exact bytes PostgreSQL holds.
package evidencemove

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

// The items a removal's journal records as removed, with their source
// cursors.
func ReadJournalRemovedItems(path string) ([]Item, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	items := []Item{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var result Result
		if err := json.Unmarshal(scanner.Bytes(), &result); err != nil {
			return nil, fmt.Errorf("journal %s: %w", path, err)
		}
		if result.Outcome == OutcomeRemoved && result.Cursor != nil {
			items = append(items, Item{Cursor: *result.Cursor, Hash: "sha256:" + result.Hash, Size: result.Size})
		}
	}
	return items, scanner.Err()
}

// Up to count items drawn uniformly without replacement.
func SampleItems(items []Item, count int) []Item {
	sampled := slices.Clone(items)
	rand.Shuffle(len(sampled), func(a int, b int) { sampled[a], sampled[b] = sampled[b], sampled[a] })
	return sampled[:min(count, len(sampled))]
}

// One st_client_key_history row's evidence: its "sha256:<hex>" hash and its
// exact wrapper bytes.
type HistoryEvidence struct {
	Hash     string
	Evidence []byte
}

// The rows at cursors, by primary key, in batches of short read-only
// statements. A cursor with no row is absent from the map.
func LoadClientKeyHistoryEvidence(ctx context.Context, cursors []Cursor) (map[Cursor]HistoryEvidence, error) {
	rows := map[Cursor]HistoryEvidence{}
	for start := 0; start < len(cursors); start += 500 {
		batch := cursors[start:min(len(cursors), start+500)]
		clientIds := make([]server.Id, len(batch))
		generations := make([]int64, len(batch))
		for index, cursor := range batch {
			clientIds[index], generations[index] = cursor.ClientId, cursor.Generation
		}
		err := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "SET LOCAL statement_timeout = 30000"))
				result, err := tx.Query(ctx, `
					SELECT h.client_id, h.generation, h.evidence_hash, h.evidence
					FROM unnest($1::uuid[], $2::bigint[]) AS k(client_id, generation)
					JOIN st_client_key_history h ON h.client_id = k.client_id AND h.generation = k.generation
				`, clientIds, generations)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var cursor Cursor
						var row HistoryEvidence
						server.Raise(result.Scan(&cursor.ClientId, &cursor.Generation, &row.Hash, &row.Evidence))
						rows[cursor] = row
					}
				})
			}, server.OptReadOnly())
		})
		if err != nil {
			return nil, raisedError(err)
		}
	}
	return rows, nil
}

// The records whose st_client_key_history row PostgreSQL still holds with the
// record's hash: rows an observation can name, so a validator that observes
// the client publishes the removed object again. A canary of these gives
// RemoveVerify rows to publish again.
func SnapshotRecordsInHistory(ctx context.Context, records []SnapshotRecord, load HistoryEvidenceLoader) ([]SnapshotRecord, error) {
	cursors := make([]Cursor, len(records))
	for index, record := range records {
		cursors[index] = record.Cursor()
	}
	rows, err := load(ctx, cursors)
	if err != nil {
		return nil, err
	}
	inHistory := []SnapshotRecord{}
	for _, record := range records {
		if row, ok := rows[record.Cursor()]; ok && row.Hash == "sha256:"+hex.EncodeToString(record.Hash[:]) {
			inHistory = append(inHistory, record)
		}
	}
	return inHistory, nil
}

// What a check of a removal found. Failures holds the first few failures.
type RemoveVerifyReport struct {
	Sampled int `json:"sampled"`
	// neither key holds an object, as the removal left them
	Gone int `json:"gone"`
	// a key holds the object again: an observation or a registration
	// published it after the removal
	StoredAgain int `json:"stored_again"`
	// the row is still in st_client_key_history, so an observation can name it
	InHistory int `json:"in_history"`
	// of those, created again by the observation routes' publication and read
	// back through GET /sn/evidence's path
	Recreated int `json:"recreated"`
	// the row is gone from st_client_key_history: no observation can name it
	HistoryGone int      `json:"history_gone"`
	Failures    []string `json:"failures,omitempty"`
}

// Reads st_client_key_history rows by cursor (LoadClientKeyHistoryEvidence).
type HistoryEvidenceLoader func(ctx context.Context, cursors []Cursor) (map[Cursor]HistoryEvidence, error)

// Checks each item in turn, gated and paced like the removal. publisher is
// the blob store the server's readers and writers use; load reads the rows.
func VerifyRemoved(ctx context.Context, store ObjectStore, publisher server.BlobStore, prefix string, items []Item, load HistoryEvidenceLoader, gates *GateKeeper, pacer *Pacer, maxBytes int64) (*RemoveVerifyReport, error) {
	report := &RemoveVerifyReport{Sampled: len(items)}
	fail := func(format string, args ...any) {
		if len(report.Failures) < 50 {
			report.Failures = append(report.Failures, fmt.Sprintf(format, args...))
		}
	}
	cursors := make([]Cursor, len(items))
	for index, item := range items {
		cursors[index] = item.Cursor
	}
	rows, err := load(ctx, cursors)
	if err != nil {
		return report, err
	}
	for _, item := range items {
		if err := gates.Wait(ctx); err != nil {
			return report, err
		}
		if err := pacer.Wait(ctx); err != nil {
			return report, err
		}
		keys, err := KeysFor(prefix, item.Hash)
		if err != nil {
			fail("%s: %v", item.Hash, err)
			continue
		}
		stored := false
		for _, key := range []string{keys.Flat, keys.Sharded} {
			_, err := store.Stat(ctx, key)
			switch {
			case err == nil:
				stored = true
			case !server.IsBlobNotFound(err):
				return report, fmt.Errorf("%s: HEAD %s: %w", keys.Hash, key, err)
			}
		}
		if stored {
			report.StoredAgain += 1
		} else {
			report.Gone += 1
		}
		row, ok := rows[item.Cursor]
		if !ok {
			report.HistoryGone += 1
			continue
		}
		if row.Hash != "sha256:"+keys.Hash {
			fail("%s: the row at %s holds evidence %s", keys.Hash, item.Cursor, row.Hash)
			continue
		}
		report.InHistory += 1
		if _, err := startifact.PublishClientKeyEvidence(ctx, publisher, row.Evidence, row.Hash); err != nil {
			fail("%s: publication from its row: %v", keys.Hash, err)
			continue
		}
		if err := ReadThroughReaders(ctx, publisher, keys.Hash, maxBytes); err != nil {
			fail("%s: after its publication: %v", keys.Hash, err)
			continue
		}
		report.Recreated += 1
	}
	return report, nil
}
