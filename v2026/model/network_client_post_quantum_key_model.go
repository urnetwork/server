package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
)

// Client post-quantum identity keys (H6, first step): for each client, the hash
// of the post-quantum key it published beside its Ed25519 key, together with
// that Ed25519 key. The platform keeps the hash, not the key. Peers get the key
// from the client itself and compare its hash with this one (connect
// protocol/client_post_quantum_key.go).
//
// A record names the Ed25519 key it was published with. Readers serve the hash
// only while that is the client's current Ed25519 key, so a record left behind
// by an older identity is never attached to a newer one.
//
// Redis keeps the records with no expiry, like the legacy Ed25519 keys
// (network_client_key_model.go), and they are removed with them. Every client
// publishes its key again at each start, so a lost record comes back by itself.
//
// The functions return their errors rather than raise them: the callers keep
// the Ed25519 key's behavior exactly as it was, whatever happens here.

// The record's encoding: version, Ed25519 public key, kind, hash.
const clientPostQuantumKeyRecordVersion = 1
const clientPostQuantumKeyRecordBytes = 1 + 32 + 1 + 32

// What the platform keeps of one client's post-quantum key.
type ClientPostQuantumKeyRecord struct {
	// the Ed25519 public key the post-quantum key was published with
	Ed25519PublicKey [32]byte
	Kind             protocol.ClientPostQuantumKeyKind
	// protocol.ClientPostQuantumKeyHash of the key
	Hash [32]byte
}

func clientPostQuantumKeyRedisKey(clientId server.Id) string {
	return fmt.Sprintf("ckeypq_%s", clientId)
}

// A kind this build does not name is refused, and so is an empty Ed25519 key
// or hash: a record must name something a reader can check.
func (self ClientPostQuantumKeyRecord) encode() ([]byte, error) {
	if protocol.ClientPostQuantumKeyKindName(self.Kind) == "" {
		return nil, fmt.Errorf("client post-quantum key record has an unknown kind %d", self.Kind)
	}
	if self.Ed25519PublicKey == ([32]byte{}) || self.Hash == ([32]byte{}) {
		return nil, errors.New("client post-quantum key record is incomplete")
	}
	data := make([]byte, 0, clientPostQuantumKeyRecordBytes)
	data = append(data, clientPostQuantumKeyRecordVersion)
	data = append(data, self.Ed25519PublicKey[:]...)
	// every known kind is below 256
	data = append(data, byte(self.Kind))
	data = append(data, self.Hash[:]...)
	return data, nil
}

func decodeClientPostQuantumKeyRecord(data []byte) (ClientPostQuantumKeyRecord, error) {
	var record ClientPostQuantumKeyRecord
	if len(data) != clientPostQuantumKeyRecordBytes || data[0] != clientPostQuantumKeyRecordVersion {
		return ClientPostQuantumKeyRecord{}, errors.New("client post-quantum key record version or width differs")
	}
	copy(record.Ed25519PublicKey[:], data[1:33])
	record.Kind = protocol.ClientPostQuantumKeyKind(data[33])
	copy(record.Hash[:], data[34:])
	if protocol.ClientPostQuantumKeyKindName(record.Kind) == "" || record.Ed25519PublicKey == ([32]byte{}) || record.Hash == ([32]byte{}) {
		return ClientPostQuantumKeyRecord{}, errors.New("client post-quantum key record is not one this build reads")
	}
	return record, nil
}

// Stores the record of one client, in place of any other.
func SetClientPostQuantumKey(ctx context.Context, clientId server.Id, record ClientPostQuantumKeyRecord) (returnErr error) {
	data, err := record.encode()
	if err != nil {
		return err
	}
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// no expiration, like the Ed25519 key beside it
			returnErr = r.Set(ctx, clientPostQuantumKeyRedisKey(clientId), data, 0).Err()
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

// Removes the record of one client, reporting whether there was one.
func RemoveClientPostQuantumKey(ctx context.Context, clientId server.Id) (removed bool, returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			count, err := r.Del(ctx, clientPostQuantumKeyRedisKey(clientId)).Result()
			removed = 0 < count
			returnErr = err
		})
	}, func(err error) {
		removed = false
		returnErr = err
	})
	return
}

// The record of one client. found is false when there is none. A record this
// build cannot read is an error, not a missing record.
func GetClientPostQuantumKey(ctx context.Context, clientId server.Id) (record ClientPostQuantumKeyRecord, found bool, returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			data, err := r.Get(ctx, clientPostQuantumKeyRedisKey(clientId)).Bytes()
			if errors.Is(err, redis.Nil) {
				return
			}
			if err != nil {
				returnErr = err
				return
			}
			record, returnErr = decodeClientPostQuantumKeyRecord(data)
			found = returnErr == nil
		})
	}, func(err error) {
		record = ClientPostQuantumKeyRecord{}
		found = false
		returnErr = err
	})
	return
}
