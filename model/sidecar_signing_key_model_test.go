package model

import (
	"bytes"
	"testing"

	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

func testSidecarSigningKey(t *testing.T, seedByte byte) []byte {
	t.Helper()
	key, err := bridge.NewSigningKey(bytes.Repeat([]byte{seedByte}, bridge.SigningKeySeedSize))
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey()
}

// The match hashes each candidate under §6.9's domain and passes over empty ones.
func TestSidecarSigningKeyMatchHashesEachCandidate(t *testing.T) {
	a := testSidecarSigningKey(t, 1)
	b := testSidecarSigningKey(t, 2)
	if len(a) != bridge.SigningPublicKeySize {
		t.Fatalf("key of %d bytes", len(a))
	}
	if got := sidecarSigningKeyMatch(bridge.SigningKeyHash(b), [][]byte{nil, a, b}); !bytes.Equal(got, b) {
		t.Errorf("b not found")
	}
	if got := sidecarSigningKeyMatch(bridge.SigningKeyHash(nil), [][]byte{nil, {}}); got != nil {
		t.Errorf("an empty candidate matched")
	}
	if got := sidecarSigningKeyMatch(bridge.SigningKeyHash(a), [][]byte{b}); got != nil {
		t.Errorf("a found among b")
	}
	if keys := sidecarSigningKeyStateKeys(nil); len(keys) != 0 {
		t.Errorf("nil state: %d keys", len(keys))
	}
}

// The cache is per network, keeps copies, and starts over past its bound.
func TestSidecarSigningKeyCacheIsPerNetwork(t *testing.T) {
	Testing_ResetSidecarSigningKeyCache()
	defer Testing_ResetSidecarSigningKeyCache()
	publicKey := testSidecarSigningKey(t, 3)
	hash := bridge.SigningKeyHash(publicKey)
	networkId := server.NewId()
	sidecarSigningKeyKeep(sidecarSigningKeyCacheKey{networkId: networkId, hash: hash}, publicKey)
	publicKey[0] ^= 0xff
	got := sidecarSigningKeyCached(sidecarSigningKeyCacheKey{networkId: networkId, hash: hash})
	if got == nil || bridge.SigningKeyHash(got) != hash {
		t.Fatalf("cached key changed or missing")
	}
	got[0] ^= 0xff
	if again := sidecarSigningKeyCached(sidecarSigningKeyCacheKey{networkId: networkId, hash: hash}); bridge.SigningKeyHash(again) != hash {
		t.Errorf("a reader changed the cache")
	}
	if other := sidecarSigningKeyCached(sidecarSigningKeyCacheKey{networkId: server.NewId(), hash: hash}); other != nil {
		t.Errorf("another network read the key")
	}
	for i := 0; i < sidecarSigningKeyCacheLimit; i += 1 {
		var filler [bridge.SigningKeyHashSize]byte
		filler[0], filler[1], filler[2] = byte(i), byte(i>>8), 0xee
		sidecarSigningKeyKeep(sidecarSigningKeyCacheKey{networkId: networkId, hash: filler}, []byte{1})
	}
	sidecarSigningKeyCache.lock.Lock()
	size := len(sidecarSigningKeyCache.keys)
	sidecarSigningKeyCache.lock.Unlock()
	if size > sidecarSigningKeyCacheLimit {
		t.Errorf("cache of %d", size)
	}
}
