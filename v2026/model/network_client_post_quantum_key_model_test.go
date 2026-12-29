package model

import (
	"bytes"
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
)

func clientPostQuantumKeyTestRecord(fill byte) ClientPostQuantumKeyRecord {
	var record ClientPostQuantumKeyRecord
	copy(record.Ed25519PublicKey[:], bytes.Repeat([]byte{fill}, 32))
	record.Kind = protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	copy(record.Hash[:], bytes.Repeat([]byte{fill + 1}, 32))
	return record
}

func TestClientPostQuantumKeyRecordRoundTrip(t *testing.T) {
	record := clientPostQuantumKeyTestRecord(3)
	data, err := record.encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != clientPostQuantumKeyRecordBytes || data[0] != clientPostQuantumKeyRecordVersion || data[33] != 1 {
		t.Fatalf("record encoding changed: %x", data)
	}
	decoded, err := decodeClientPostQuantumKeyRecord(data)
	if err != nil {
		t.Fatal(err)
	}
	if decoded != record {
		t.Fatal("record changed on its way through the store encoding")
	}
}

// A record is only read back when it names something a reader can check.
func TestClientPostQuantumKeyRecordRefusesWhatItCannotRead(t *testing.T) {
	good, err := clientPostQuantumKeyTestRecord(3).encode()
	if err != nil {
		t.Fatal(err)
	}
	change := func(index int, value byte) []byte {
		changed := bytes.Clone(good)
		changed[index] = value
		return changed
	}
	cases := [][]byte{
		nil,
		good[:len(good)-1],
		append(bytes.Clone(good), 0),
		// another version
		change(0, 0),
		change(0, 2),
		// kind none, and a kind this build does not know
		change(33, 0),
		change(33, 2),
		// no Ed25519 key, no hash
		append(append([]byte{clientPostQuantumKeyRecordVersion}, make([]byte, 32)...), good[33:]...),
		append(bytes.Clone(good[:34]), make([]byte, 32)...),
	}
	for i, data := range cases {
		if _, err := decodeClientPostQuantumKeyRecord(data); err == nil {
			t.Errorf("case %d: decoded %x", i, data)
		}
	}

	unknownKind := clientPostQuantumKeyTestRecord(3)
	unknownKind.Kind = protocol.ClientPostQuantumKeyKind(2)
	noEd25519Key := clientPostQuantumKeyTestRecord(3)
	noEd25519Key.Ed25519PublicKey = [32]byte{}
	noHash := clientPostQuantumKeyTestRecord(3)
	noHash.Hash = [32]byte{}
	for i, record := range []ClientPostQuantumKeyRecord{unknownKind, noEd25519Key, noHash, {}} {
		if _, err := record.encode(); err == nil {
			t.Errorf("record %d encoded", i)
		}
	}
}

// Set, get, remove, and every path that removes a client's Ed25519 key removes
// its post-quantum key's hash too.
func TestClientPostQuantumKeyStoreFollowsTheClientKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId := server.NewId()

		if _, found, err := GetClientPostQuantumKey(ctx, clientId); err != nil || found {
			t.Fatalf("a new client has a post-quantum key: found=%t err=%v", found, err)
		}
		if removed, err := RemoveClientPostQuantumKey(ctx, clientId); err != nil || removed {
			t.Fatalf("removed a key that was not there: removed=%t err=%v", removed, err)
		}
		record := clientPostQuantumKeyTestRecord(5)
		if err := SetClientPostQuantumKey(ctx, clientId, record); err != nil {
			t.Fatal(err)
		}
		got, found, err := GetClientPostQuantumKey(ctx, clientId)
		if err != nil || !found || got != record {
			t.Fatalf("stored record reads back as found=%t err=%v", found, err)
		}
		replacement := clientPostQuantumKeyTestRecord(9)
		if err := SetClientPostQuantumKey(ctx, clientId, replacement); err != nil {
			t.Fatal(err)
		}
		if got, found, err := GetClientPostQuantumKey(ctx, clientId); err != nil || !found || got != replacement {
			t.Fatalf("a second record did not replace the first: found=%t err=%v", found, err)
		}
		if removed, err := RemoveClientPostQuantumKey(ctx, clientId); err != nil || !removed {
			t.Fatalf("remove: removed=%t err=%v", removed, err)
		}
		if _, found, err := GetClientPostQuantumKey(ctx, clientId); err != nil || found {
			t.Fatalf("a removed record reads back: found=%t err=%v", found, err)
		}

		// a record this build cannot read is an error, not a missing key
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, clientPostQuantumKeyRedisKey(clientId), []byte{2, 3}, 0).Err())
		})
		if _, found, err := GetClientPostQuantumKey(ctx, clientId); err == nil || found {
			t.Fatalf("an unreadable record read back: found=%t err=%v", found, err)
		}

		removals := map[string]func(server.Id){
			"RemoveClientPublicKey": func(clientId server.Id) {
				RemoveClientPublicKey(ctx, clientId)
			},
			"removeReapedClientRedisState": func(clientId server.Id) {
				removeReapedClientRedisState(ctx, []server.Id{clientId})
			},
			"removeGoneClientPublicKeys": func(clientId server.Id) {
				removeGoneClientPublicKeys(ctx, []server.Id{clientId})
			},
		}
		for name, remove := range removals {
			clientId := server.NewId()
			survivorId := server.NewId()
			for _, id := range []server.Id{clientId, survivorId} {
				if err := SetClientPostQuantumKey(ctx, id, record); err != nil {
					t.Fatal(err)
				}
			}
			remove(clientId)
			if _, found, err := GetClientPostQuantumKey(ctx, clientId); err != nil || found {
				t.Fatalf("%s left the post-quantum key: found=%t err=%v", name, found, err)
			}
			if _, found, err := GetClientPostQuantumKey(ctx, survivorId); err != nil || !found {
				t.Fatalf("%s removed another client's post-quantum key: found=%t err=%v", name, found, err)
			}
			if removed, err := RemoveClientPostQuantumKey(ctx, survivorId); err != nil || !removed {
				t.Fatalf("cleanup: removed=%t err=%v", removed, err)
			}
		}
	})
}
