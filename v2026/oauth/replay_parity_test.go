package oauth

// The record keys, seal keys, bindings and ciphers of the code and refresh
// replays, compared with a composition here from crypto/sha256, crypto/hmac,
// crypto/aes and crypto/cipher (owner rule, 2026-12-18: every crypto
// implementation has a full parity test with a vetted one). Every code and
// token is made here. The _db tests cover the answers' way through Redis.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newReplayParityRand(t testing.TB) *rand.Rand {
	t.Helper()
	seed := rand.Uint64()
	if value := os.Getenv("URNETWORK_TEST_PARITY_SEED"); value != "" {
		var err error
		if seed, err = strconv.ParseUint(value, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("URNETWORK_TEST_PARITY_SEED=%d", seed)
	// seeded so that a failure can be run again
	return rand.New(rand.NewPCG(seed, 0))
}

func replayParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

// Gives the process an address pepper when it has not read the vault's yet.
func setReplayParityAddressPepper(t testing.TB) {
	t.Helper()
	t.Cleanup(server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-address-pepper\n")))
}

func replayParityMac(key string, data string) []byte {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func replayParityAead(t testing.TB, key []byte) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aead
}

// The cipher of each side opens what the other sealed, and neither opens a
// changed one.
func checkReplayCipherParity(t testing.TB, rng *rand.Rand, aead cipher.AEAD, key []byte, data []byte) {
	t.Helper()
	reference := replayParityAead(t, key)
	if aead.NonceSize() != 12 || aead.Overhead() != 16 {
		t.Fatalf("the cipher takes a %d-byte nonce and adds %d bytes", aead.NonceSize(), aead.Overhead())
	}
	for _, size := range []int{0, 1, 16, 33, 3000} {
		plain, nonce := replayParityBytes(rng, size), replayParityBytes(rng, 12)
		sealed := aead.Seal(nil, nonce, plain, data)
		if want := reference.Seal(nil, nonce, plain, data); !bytes.Equal(sealed, want) {
			t.Fatalf("%d bytes seal to %x, the reference gives %x", size, sealed, want)
		}
		for range 20 {
			changed := slices.Clone(sealed)
			changed[rng.IntN(len(changed))] ^= 1 << rng.IntN(8)
			opened, err := aead.Open(nil, nonce, changed, data)
			if _, wantErr := reference.Open(nil, nonce, changed, data); err == nil || wantErr == nil {
				t.Errorf("a changed answer opens as %x, %v, %v", opened, err, wantErr)
			}
		}
		if _, err := aead.Open(nil, nonce, sealed, append(slices.Clone(data), 0)); err == nil {
			t.Error("an answer opens with another binding")
		}
	}
}

// Addresses and the network each is kept as: the /29 of an ipv4 address, also
// when it is written in ipv6, and the /56 of an ipv6 one. Nil for an address
// that is none.
var replayParityNetworks = map[string]*netip.Addr{
	"192.0.2.15:443":                   replayParityAddr("192.0.2.8"),
	"192.0.2.8:1":                      replayParityAddr("192.0.2.8"),
	"192.0.2.16:443":                   replayParityAddr("192.0.2.16"),
	"[::ffff:192.0.2.15]:443":          replayParityAddr("192.0.2.8"),
	"[2001:db8:0:12ff::1]:443":         replayParityAddr("2001:db8:0:1200::"),
	"[2001:db8:0:1300::1]:443":         replayParityAddr("2001:db8:0:1300::"),
	"":                                 nil,
	"192.0.2.15":                       nil,
	"host.example:443":                 nil,
	"[2001:db8::1":                     nil,
	"2001:db8:0:12ff:0:0:0:1":          nil,
	"[2001:db8:0:12ff:0:0:0:1:2]:4431": nil,
}

func replayParityAddr(address string) *netip.Addr {
	addr := netip.MustParseAddr(address)
	return &addr
}

// The network's hash: the masked address's, so this checks the masking, and
// the server package's TestClientIpHashParity checks the hash.
func replayParityNetwork(clientAddress string) []byte {
	addr := replayParityNetworks[clientAddress]
	if addr == nil {
		return nil
	}
	network := server.ClientIpHashForAddr(*addr)
	return network[:]
}

// A code's record key and seal key, the binding of its answer, and the cipher,
// over codes and verifiers of every edge.
func TestCodeReplayParity(t *testing.T) {
	setReplayParityAddressPepper(t)
	rng := newReplayParityRand(t)
	args := []*ExchangeCodeArgs{
		{},
		{Code: "c"},
		{Code: "c", CodeVerifier: "v"},
		// the same bytes joined otherwise
		{Code: "cv"},
		{Code: strings.Repeat("c", 64), CodeVerifier: strings.Repeat("v", 128)},
		{Code: strings.Repeat("c", 65), CodeVerifier: strings.Repeat("v", 43)},
		// characters json escapes
		{Code: "c", CodeVerifier: "v", ClientId: "<a&\"b\\\u2028\x01>", RedirectUri: "https://client.example/cb?a=1&b=<2>", Resource: "\u00e9"},
	}
	for range 30 {
		args = append(args, &ExchangeCodeArgs{
			Code:                hex.EncodeToString(replayParityBytes(rng, 32)),
			CodeVerifier:        base64.RawURLEncoding.EncodeToString(replayParityBytes(rng, 32)),
			ClientId:            fmt.Sprintf("client-%d", rng.IntN(1000)),
			RedirectUri:         fmt.Sprintf("https://client.example/%d", rng.IntN(1000)),
			Resource:            []string{"", "https://api.example/"}[rng.IntN(2)],
			ClientAuthenticated: rng.IntN(2) == 0,
		})
	}
	for _, baseArgs := range args {
		for clientAddress := range replayParityNetworks {
			exchange := *baseArgs
			exchange.ClientAddress = clientAddress
			replay := newCodeReplay(context.Background(), &exchange)

			recordKey := sha256.Sum256([]byte("urnetwork oauth code replay record v1\x00" + exchange.Code))
			sealKey := replayParityMac(exchange.Code, "urnetwork oauth code replay seal v1\x00"+exchange.CodeVerifier)
			if replay.recordKey != recordKey || !bytes.Equal(replay.sealKey[:], sealKey) {
				t.Fatalf("%+v has the keys %x and %x, the reference gives %x and %x", exchange, replay.recordKey, replay.sealKey, recordKey, sealKey)
			}
			if redisKey := fmt.Sprintf("oauth_code_replay:{%x}", recordKey); replay.redisKey() != redisKey {
				t.Errorf("the answer is kept under %q, want %q", replay.redisKey(), redisKey)
			}

			network := replayParityNetwork(clientAddress)
			if exchange.CodeVerifier == "" || network == nil {
				if replay.binding != nil || replay.on() {
					t.Errorf("%+v has a binding", exchange)
				}
				continue
			}
			// every field, in the order it is declared
			want := "{"
			for i, field := range []struct {
				name  string
				value any
			}{
				{name: "record_key", value: base64.StdEncoding.EncodeToString(recordKey[:])},
				{name: "client_id", value: exchange.ClientId},
				{name: "client_authenticated", value: exchange.ClientAuthenticated},
				{name: "redirect_uri", value: exchange.RedirectUri},
				{name: "resource", value: exchange.Resource},
				{name: "client_network", value: base64.StdEncoding.EncodeToString(network)},
			} {
				value, err := json.Marshal(field.value)
				if err != nil {
					t.Fatal(err)
				}
				if 0 < i {
					want += ","
				}
				want += fmt.Sprintf("%q:%s", field.name, value)
			}
			want += "}"
			if string(replay.binding) != want || !replay.on() {
				t.Errorf("the binding of %+v is %s, want %s", exchange, replay.binding, want)
			}
		}
	}
	replay := newCodeReplay(context.Background(), &ExchangeCodeArgs{Code: "c", CodeVerifier: "v", ClientAddress: "192.0.2.15:443"})
	checkReplayCipherParity(t, rng, replay.aead(), replay.sealKey[:], replay.binding)
}

// A refresh token's record key, seal key, network and cipher.
func TestRefreshReplayParity(t *testing.T) {
	setReplayParityAddressPepper(t)
	rng := newReplayParityRand(t)
	tokens := []string{"", "t", strings.Repeat("t", 64), strings.Repeat("t", 65), "\x00", "\u00e9"}
	for range 30 {
		tokens = append(tokens, base64.RawURLEncoding.EncodeToString(replayParityBytes(rng, 32)))
	}
	for _, token := range tokens {
		for clientAddress := range replayParityNetworks {
			replay := newRefreshReplay(context.Background(), &RefreshArgs{RefreshToken: token, ClientAddress: clientAddress})
			recordKey := sha256.Sum256([]byte("urnetwork oauth refresh replay record v1\x00" + token))
			sealKey := replayParityMac(token, "urnetwork oauth refresh replay seal v1")
			if replay.recordKey != recordKey || !bytes.Equal(replay.sealKey[:], sealKey) {
				t.Fatalf("%q has the keys %x and %x, the reference gives %x and %x", token, replay.recordKey, replay.sealKey, recordKey, sealKey)
			}
			if redisKey := fmt.Sprintf("oauth_refresh_replay:{%x}", recordKey); replay.redisKey() != redisKey {
				t.Errorf("the answer is kept under %q, want %q", replay.redisKey(), redisKey)
			}
			network := replayParityNetwork(clientAddress)
			if !bytes.Equal(replay.clientNetwork, network) || replay.on() != (network != nil) {
				t.Errorf("%q is the network %x, want %x", clientAddress, replay.clientNetwork, network)
			}
		}
	}
	replay := newRefreshReplay(context.Background(), &RefreshArgs{RefreshToken: "t", ClientAddress: "192.0.2.15:443"})
	checkReplayCipherParity(t, rng, replay.aead(), replay.sealKey[:], replay.recordKey[:])
}
