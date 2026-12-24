package platformauth

// The wrap of a front's server key seed, compared with AES-256-GCM composed
// here from golang.org/x/crypto/hkdf, crypto/aes and crypto/cipher (owner
// rule, 2026-12-18: every crypto implementation has a full parity test with a
// vetted one). Every key is made here.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/hkdf"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newWrapParityRand(t testing.TB) *rand.Rand {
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

func wrapParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

func wrapParityAead(t testing.TB, secret []byte, host string) cipher.AEAD {
	t.Helper()
	key := make([]byte, 32)
	info := []byte("urnetwork-platform-auth-server-key-wrap-v1\x00" + host)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, nil, info), key); err != nil {
		t.Fatal(err)
	}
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

func wrapParityWrap(t testing.TB, secret []byte, host string, hash []byte, nonce []byte, seed []byte) []byte {
	t.Helper()
	return slices.Concat([]byte{1}, nonce, wrapParityAead(t, secret, host).Seal(nil, nonce, seed, hash))
}

// The seed the reference opens, and whether it does.
func wrapParityUnwrap(t testing.TB, secret []byte, host string, hash []byte, wrapped []byte) ([]byte, bool) {
	t.Helper()
	// the version, the nonce and the tag
	if len(secret) != 32 || host == "" || len(wrapped) < 1+12+16 || wrapped[0] != 1 {
		return nil, false
	}
	seed, err := wrapParityAead(t, secret, host).Open(nil, wrapped[1:13], wrapped[13:], hash)
	return seed, err == nil
}

// Hosts, hashes and seeds of every edge: what each side wraps the other
// unwraps, and each changed byte, cut, version, host, hash and secret has the
// reference's answer.
func TestServerKeyWrapParity(t *testing.T) {
	rng := newWrapParityRand(t)
	check := func(secret []byte, host string, hash [protocol.PlatformCertificateHashSize]byte, wrapped []byte) bool {
		t.Helper()
		seed, err := UnwrapServerKeySeed(secret, host, hash, wrapped)
		want, ok := wrapParityUnwrap(t, secret, host, hash[:], wrapped)
		if (err == nil) != ok || !bytes.Equal(seed, want) {
			t.Errorf("UnwrapServerKeySeed(%x, %q, %x, %x) = %x, %v; the reference gives %x, %t", secret, host, hash, wrapped, seed, err, want, ok)
		}
		return ok
	}
	for _, secret := range [][]byte{make([]byte, 32), bytes.Repeat([]byte{0xff}, 32), wrapParityBytes(rng, 32)} {
		for _, host := range []string{"h", "test-edge-1", "test-edge-1.example", "a\x00b", strings.Repeat("host", 64)} {
			for _, size := range []int{0, 1, 31, 32, 33, 64, 4896} {
				var hash [protocol.PlatformCertificateHashSize]byte
				copy(hash[:], wrapParityBytes(rng, len(hash)))
				seed := wrapParityBytes(rng, size)
				wrapped, err := WrapServerKeySeed(secret, host, hash, seed)
				if err != nil {
					t.Fatal(err)
				}
				if opened, ok := wrapParityUnwrap(t, secret, host, hash[:], wrapped); !ok || !bytes.Equal(opened, seed) {
					t.Fatalf("the reference does not unwrap a %d-byte seed for %q", size, host)
				}
				if again := wrapParityWrap(t, secret, host, hash[:], wrapped[1:13], seed); !bytes.Equal(again, wrapped) {
					t.Errorf("wrapped %x, the reference wraps %x", wrapped, again)
				}
				if !check(secret, host, hash, wrapParityWrap(t, secret, host, hash[:], wrapParityBytes(rng, 12), seed)) {
					t.Error("what the reference wrapped does not open")
				}

				otherHash := hash
				otherHash[rng.IntN(len(hash))] ^= 1
				otherSecret := slices.Clone(secret)
				otherSecret[rng.IntN(32)] ^= 1
				if check(secret, host+"x", hash, wrapped) || check(secret, strings.ToUpper(host), hash, wrapped) ||
					check(secret, host, otherHash, wrapped) || check(otherSecret, host, hash, wrapped) {
					t.Error("a wrapped seed opens for another host, certificate or secret")
				}
				check(secret, "", hash, wrapped)
				if 64 < size {
					continue
				}
				for i := range wrapped {
					changed := slices.Clone(wrapped)
					changed[i] ^= 1 << rng.IntN(8)
					for _, changedWrapped := range [][]byte{changed, wrapped[:i], append(slices.Clone(wrapped), byte(i))} {
						if check(secret, host, hash, changedWrapped) {
							t.Error("a changed wrapped seed opens")
						}
					}
				}
				for version := range 256 {
					changed := slices.Clone(wrapped)
					changed[0] = byte(version)
					if check(secret, host, hash, changed) != (version == 1) {
						t.Errorf("version %d opens", version)
					}
				}
			}
		}
	}

	// secrets of every size but 32 bytes, and no host
	var hash [protocol.PlatformCertificateHashSize]byte
	for size := range 70 {
		secret := wrapParityBytes(rng, size)
		wrapped, err := WrapServerKeySeed(secret, "test-edge-1", hash, []byte("seed"))
		if (err == nil) != (size == 32) {
			t.Errorf("a %d-byte secret wraps as %x, %v", size, wrapped, err)
		}
		check(secret, "test-edge-1", hash, wrapParityWrap(t, secret, "test-edge-1", hash[:], make([]byte, 12), []byte("seed")))
		parsed, err := parseWrapSecret(fmt.Appendf(nil, "server_key_wrap_secret_hex: \"%x\"\n", secret))
		if (err == nil) != (size == 32) || (err == nil && !bytes.Equal(parsed, secret)) {
			t.Errorf("a %d-byte secret file reads as %x, %v", size, parsed, err)
		}
	}
	if _, err := WrapServerKeySeed(testWrapSecret, "", hash, []byte("seed")); err == nil {
		t.Error("a seed was wrapped for no host")
	}
}
