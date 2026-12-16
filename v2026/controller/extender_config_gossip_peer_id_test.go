package controller

import (
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/gossip"
)

// Hello serves the gossip peer id on every call. The id is derived once per
// key text and kept on the config (CPUOPT10.md, api item 8).

// The derivation as it was before it was kept, run on every call.
func gossipPeerIdBeforeMemo(config *ExtenderConfig) (string, error) {
	if strings.TrimSpace(config.GossipIdentityKeyHex) == "" {
		return "", fmt.Errorf("the extender network has no gossip_identity_key_hex")
	}
	seed, err := connect.ParseExtenderKeySeedHex(config.GossipIdentityKeyHex)
	if err != nil {
		return "", fmt.Errorf("the extender gossip_identity_key_hex is not readable: %w", err)
	}
	publicKey, err := connect.ExtenderPublicKeyFromSeed(seed)
	if err != nil {
		return "", err
	}
	peerId, err := gossip.PeerIdForExtenderPublicKey(publicKey)
	if err != nil {
		return "", err
	}
	return peerId.String(), nil
}

// Key texts of every shape: valid seeds, with case and space variations, and
// malformed ones. A fixed seed keeps the set the same on every run.
func generatedGossipIdentityKeyHexes(n int) []string {
	r := rand.New(rand.NewPCG(1204, 16))
	gossipIdentityKeyHexes := []string{
		"",
		"   ",
		"\t\n",
		"zz",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		hex.EncodeToString(make([]byte, 16)),
		hex.EncodeToString(make([]byte, 32)),
		hex.EncodeToString(make([]byte, 33)),
	}
	for i := 0; i < n; i += 1 {
		seed := make([]byte, 32)
		for j := range seed {
			seed[j] = byte(r.IntN(256))
		}
		seedHex := hex.EncodeToString(seed)
		switch i % 6 {
		case 0:
			gossipIdentityKeyHexes = append(gossipIdentityKeyHexes, seedHex)
		case 1:
			gossipIdentityKeyHexes = append(gossipIdentityKeyHexes, strings.ToUpper(seedHex))
		case 2:
			gossipIdentityKeyHexes = append(gossipIdentityKeyHexes, " "+seedHex+"\n")
		case 3:
			// one character is not hex
			k := r.IntN(len(seedHex))
			gossipIdentityKeyHexes = append(gossipIdentityKeyHexes, seedHex[:k]+"g"+seedHex[k+1:])
		case 4:
			// one byte short
			gossipIdentityKeyHexes = append(gossipIdentityKeyHexes, seedHex[:len(seedHex)-2])
		case 5:
			// a space inside is not trimmed
			k := 1 + r.IntN(len(seedHex)-2)
			gossipIdentityKeyHexes = append(gossipIdentityKeyHexes, seedHex[:k]+" "+seedHex[k:])
		}
	}
	return gossipIdentityKeyHexes
}

func sameGossipPeerIdAnswer(t *testing.T, gossipIdentityKeyHex string, gossipPeerId string, err error, expectGossipPeerId string, expectErr error) {
	t.Helper()
	if gossipPeerId != expectGossipPeerId {
		t.Errorf("%q: gossip peer id = %q, want %q", gossipIdentityKeyHex, gossipPeerId, expectGossipPeerId)
	}
	if (err == nil) != (expectErr == nil) {
		t.Errorf("%q: error = %v, want %v", gossipIdentityKeyHex, err, expectErr)
	} else if err != nil && err.Error() != expectErr.Error() {
		t.Errorf("%q: error = %q, want %q", gossipIdentityKeyHex, err.Error(), expectErr.Error())
	}
}

// Every key text gives the answer of the old derivation, on the first call and
// on the calls that read the kept one, and on a config whose text changes.
func TestExtenderConfigGossipPeerIdMatchesTheDerivationOfEveryCall(t *testing.T) {
	gossipIdentityKeyHexes := generatedGossipIdentityKeyHexes(600)
	validCount := 0
	shared := &ExtenderConfig{}
	for _, gossipIdentityKeyHex := range gossipIdentityKeyHexes {
		config := &ExtenderConfig{GossipIdentityKeyHex: gossipIdentityKeyHex}
		expectGossipPeerId, expectErr := gossipPeerIdBeforeMemo(config)
		if expectErr == nil {
			validCount += 1
		}
		for range 3 {
			gossipPeerId, err := config.GossipPeerId()
			sameGossipPeerIdAnswer(t, gossipIdentityKeyHex, gossipPeerId, err, expectGossipPeerId, expectErr)
		}

		// one config whose text changes every time derives again every time
		shared.GossipIdentityKeyHex = gossipIdentityKeyHex
		gossipPeerId, err := shared.GossipPeerId()
		sameGossipPeerIdAnswer(t, gossipIdentityKeyHex, gossipPeerId, err, expectGossipPeerId, expectErr)
	}
	if validCount < 200 {
		t.Fatalf("only %d valid key texts were generated", validCount)
	}
}

// A kept answer costs no derivation, which is the saving: the derivation
// allocates, a kept answer does not.
func TestExtenderConfigGossipPeerIdDerivesOncePerKey(t *testing.T) {
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	config := &ExtenderConfig{GossipIdentityKeyHex: connect.ExtenderKeySeedHex(seed)}
	expectGossipPeerId, err := config.GossipPeerId()
	if err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		gossipPeerId, err := config.GossipPeerId()
		if err != nil || gossipPeerId != expectGossipPeerId {
			t.Fatalf("gossip peer id = %q, %v", gossipPeerId, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("a kept gossip peer id allocated %.1f times a call; it was derived again", allocs)
	}
	oldAllocs := testing.AllocsPerRun(100, func() {
		gossipPeerIdBeforeMemo(config)
	})
	if oldAllocs == 0 {
		t.Fatal("the derivation does not allocate, so this test cannot tell a kept answer from a derived one")
	}
}

// Hello calls from many requests at once all get the same id.
func TestExtenderConfigGossipPeerIdConcurrentCalls(t *testing.T) {
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	config := &ExtenderConfig{GossipIdentityKeyHex: connect.ExtenderKeySeedHex(seed)}
	expectGossipPeerId, err := gossipPeerIdBeforeMemo(config)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				gossipPeerId, err := config.GossipPeerId()
				if err != nil || gossipPeerId != expectGossipPeerId {
					t.Errorf("gossip peer id = %q, %v, want %q", gossipPeerId, err, expectGossipPeerId)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkExtenderConfigGossipPeerIdEveryCall(b *testing.B) {
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		b.Fatal(err)
	}
	config := &ExtenderConfig{GossipIdentityKeyHex: connect.ExtenderKeySeedHex(seed)}
	b.ReportAllocs()
	for b.Loop() {
		gossipPeerIdBeforeMemo(config)
	}
}

func BenchmarkExtenderConfigGossipPeerIdKept(b *testing.B) {
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		b.Fatal(err)
	}
	config := &ExtenderConfig{GossipIdentityKeyHex: connect.ExtenderKeySeedHex(seed)}
	b.ReportAllocs()
	for b.Loop() {
		config.GossipPeerId()
	}
}
