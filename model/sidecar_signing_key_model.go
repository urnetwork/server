package model

// §5.15's GET /sidecar/signing-key/<hex hash> (owner decision 821; D-TEAM-44): the whole signing key some
// admission, binding or base of the caller's network names, found by its hash (§6.9's
// bridge.SigningKeyHash). Metadata v79 adds no table, column or Redis family, so nothing stores the hash:
// the look-up computes it over the network's own rows (question sig-plan-key-lookup-scope, option 1),
//
//	identity  the network's sidecar_identity rows, which every binding's identity key equals (POST
//	          /sidecar/bind refuses another), never reaped, so a key a retired base named stays found
//	state     the verified state at the log's tip: the Genesis owner's key, each admission's (SidecarRow),
//	          each Delegation's and each registered key's
//
// and a per-process cache keeps the keys it found, by network and hash, since a key's bytes never change.
// Only found keys are cached: an unknown hash is asked again, so a key admitted later is found then. Keys
// of another network are never looked at, and the answer is untrusted: the caller checks the hash itself.

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The cache's bound: past it the cache starts over, which costs only look-ups again.
const sidecarSigningKeyCacheLimit = 65536

type sidecarSigningKeyCacheKey struct {
	networkId server.Id
	hash      [bridge.SigningKeyHashSize]byte
}

var sidecarSigningKeyCache = struct {
	lock sync.Mutex
	keys map[sidecarSigningKeyCacheKey][]byte
}{keys: map[sidecarSigningKeyCacheKey][]byte{}}

// The verified state a look-up reads past the identity rows; a seam for tests.
var sidecarSigningKeyState = configTipState

// Swaps the state source, and empties the cache, for a test; the returned function restores both.
func Testing_SetSidecarSigningKeyState(state func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error)) func() {
	previous := sidecarSigningKeyState
	sidecarSigningKeyState = state
	Testing_ResetSidecarSigningKeyCache()
	return func() {
		sidecarSigningKeyState = previous
		Testing_ResetSidecarSigningKeyCache()
	}
}

// Empties the per-process cache.
func Testing_ResetSidecarSigningKeyCache() {
	sidecarSigningKeyCache.lock.Lock()
	defer sidecarSigningKeyCache.lock.Unlock()
	sidecarSigningKeyCache.keys = map[sidecarSigningKeyCacheKey][]byte{}
}

func sidecarSigningKeyCached(cacheKey sidecarSigningKeyCacheKey) []byte {
	sidecarSigningKeyCache.lock.Lock()
	defer sidecarSigningKeyCache.lock.Unlock()
	return bytes.Clone(sidecarSigningKeyCache.keys[cacheKey])
}

func sidecarSigningKeyKeep(cacheKey sidecarSigningKeyCacheKey, publicKey []byte) {
	sidecarSigningKeyCache.lock.Lock()
	defer sidecarSigningKeyCache.lock.Unlock()
	if sidecarSigningKeyCache.keys[cacheKey] != nil {
		return
	}
	if len(sidecarSigningKeyCache.keys) >= sidecarSigningKeyCacheLimit {
		sidecarSigningKeyCache.keys = map[sidecarSigningKeyCacheKey][]byte{}
	}
	sidecarSigningKeyCache.keys[cacheKey] = bytes.Clone(publicKey)
}

// The first of candidates whose hash is hash, nil for none.
func sidecarSigningKeyMatch(hash [bridge.SigningKeyHashSize]byte, candidates [][]byte) []byte {
	for _, candidate := range candidates {
		if len(candidate) != 0 && bridge.SigningKeyHash(candidate) == hash {
			return candidate
		}
	}
	return nil
}

// The identity keys of networkId's sidecar_identity rows.
func sidecarSigningKeyIdentityRows(ctx context.Context, networkId server.Id) [][]byte {
	keys := [][]byte{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT identity_public_key
				FROM sidecar_identity
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var publicKey []byte
				server.Raise(result.Scan(&publicKey))
				keys = append(keys, publicKey)
			}
		})
	})
	return keys
}

// The signing keys the verified state names: the Genesis owner's, each admission's, each Delegation's and
// each registered key's.
func sidecarSigningKeyStateKeys(state *sidecar.ConfigState) [][]byte {
	keys := [][]byte{}
	if state == nil {
		return keys
	}
	if genesis := state.Genesis(); genesis != nil {
		keys = append(keys, genesis.GetOwnerIdentityPublicKey())
	}
	// admission and Delegation rows hold the key's hash (D-TEAM-44, QD-1729), which the state resolves
	rows := state.Rows()
	for _, row := range rows.GetSidecars() {
		if sidecarId, err := sidecar.IdFromBytes(row.GetSidecarId()); err == nil {
			keys = append(keys, state.IdentityKey(sidecarId))
		}
	}
	for _, row := range rows.GetDelegations() {
		keys = append(keys, state.DelegationKey(row.GetDelegationId()))
	}
	for _, row := range rows.GetRegisteredKeys() {
		keys = append(keys, row.GetPublicKey())
	}
	return keys
}

// The signing key of networkId whose hash is hash, nil when the network names none. An unreadable state
// answers its error, so the route says 503 rather than a 404 a client might keep.
func GetSidecarSigningKey(ctx context.Context, networkId server.Id, hash [bridge.SigningKeyHashSize]byte) ([]byte, error) {
	cacheKey := sidecarSigningKeyCacheKey{networkId: networkId, hash: hash}
	if publicKey := sidecarSigningKeyCached(cacheKey); publicKey != nil {
		return publicKey, nil
	}
	publicKey := sidecarSigningKeyMatch(hash, sidecarSigningKeyIdentityRows(ctx, networkId))
	if publicKey == nil {
		state, err := sidecarSigningKeyState(ctx, networkId)
		if err != nil {
			return nil, err
		}
		publicKey = sidecarSigningKeyMatch(hash, sidecarSigningKeyStateKeys(state))
	}
	if publicKey == nil {
		return nil, nil
	}
	sidecarSigningKeyKeep(cacheKey, publicKey)
	return bytes.Clone(publicKey), nil
}

// api's look-up for its own verifiers (sidecar.ConfigSequencerSettings.SigningKeyFetcher; D-TEAM-44): a key of
// networkId's sidecar_identity rows by its hash. A verifier the sequencer loads from a base's rows, once retention
// took the entries before it, holds only the hashes the rows name, and the identity rows, never reaped, hold every
// bound sidecar's key, so it finds those keys again here. It reads no verified state, since the sequencer asks it
// while it holds the network, and a read keeps every key of the rows in the per-process cache, so a verifier's
// load reads them once rather than once a key.
type sidecarSigningKeyIdentityFetcher struct {
	networkId server.Id
}

func (self sidecarSigningKeyIdentityFetcher) GetSigningKey(ctx context.Context, hash [bridge.SigningKeyHashSize]byte) ([]byte, error) {
	cacheKey := sidecarSigningKeyCacheKey{networkId: self.networkId, hash: hash}
	if publicKey := sidecarSigningKeyCached(cacheKey); publicKey != nil {
		return publicKey, nil
	}
	var identityKeys [][]byte
	if r := server.HandleError(func() {
		identityKeys = sidecarSigningKeyIdentityRows(ctx, self.networkId)
	}); r != nil {
		return nil, fmt.Errorf("the identity rows of %s: %v", self.networkId, r)
	}
	var found []byte
	for _, publicKey := range identityKeys {
		if len(publicKey) == 0 {
			continue
		}
		keyHash := bridge.SigningKeyHash(publicKey)
		sidecarSigningKeyKeep(sidecarSigningKeyCacheKey{networkId: self.networkId, hash: keyHash}, publicKey)
		if keyHash == hash {
			found = publicKey
		}
	}
	if found == nil {
		return nil, sidecar.ErrSigningKeyUnknown
	}
	return bytes.Clone(found), nil
}
