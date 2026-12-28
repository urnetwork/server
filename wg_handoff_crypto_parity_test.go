package server

// The wg handoff seal, compared with AES-256-GCM composed here from
// crypto/sha256, crypto/aes and crypto/cipher (owner rule, 2026-12-18: every
// crypto implementation has a full parity test with a vetted one). Every key
// is made here.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A generator for one test's inputs. The seed is new on each run and logged;
// URNETWORK_TEST_PARITY_SEED runs a logged one again.
func newWgHandoffParityRand(t testing.TB) *rand.Rand {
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

func wgHandoffParityBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}
	return out
}

func wgHandoffParityAead(t testing.TB, key []byte) cipher.AEAD {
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

// The sealed form of plain under key and nonce.
func wgHandoffParitySeal(t testing.TB, key []byte, nonce []byte, plain []byte) string {
	t.Helper()
	ciphertext := wgHandoffParityAead(t, key).Seal(nil, nonce, plain, nil)
	return "enc1:" + base64.StdEncoding.EncodeToString(slices.Concat(nonce, ciphertext))
}

// What the reference makes of value under key: whether it has the sealed form,
// and its plaintext when it opens.
func wgHandoffParityOpen(t testing.TB, key []byte, value string) (plain []byte, sealed bool, ok bool) {
	t.Helper()
	encoded, sealed := strings.CutPrefix(value, "enc1:")
	if !sealed {
		return nil, false, false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) < 12 {
		return nil, true, false
	}
	plain, err = wgHandoffParityAead(t, key).Open(nil, raw[:12], raw[12:], nil)
	return plain, true, err == nil
}

// Compares WgHandoffOpen with the reference for value. Returns whether it
// opens.
func checkWgHandoffParity(t testing.TB, key []byte, value string) bool {
	t.Helper()
	plain, sealed, err := WgHandoffOpen(value)
	want, wantSealed, ok := wgHandoffParityOpen(t, key, value)
	// a value that is not sealed is neither an error nor a plaintext
	if sealed != wantSealed || (err == nil) != (ok || !sealed) || !bytes.Equal(plain, want) {
		t.Errorf("WgHandoffOpen(%q) = %x, %t, %v; the reference gives %x, %t, %t", value, plain, sealed, err, want, wantSealed, ok)
	}
	return ok
}

// Key materials and blobs of many sizes, sealed by each side and opened by the
// other, then changed: each byte and each cut of a sealed value, its base64's
// spellings, its prefix, and another key.
func TestWgHandoffParity(t *testing.T) {
	rng := newWgHandoffParityRand(t)
	materials := []string{
		"k",
		" a key with spaces around it ",
		"synthetic \u00e9\u4e16 key",
		strings.Repeat("long", 100),
		hex.EncodeToString(wgHandoffParityBytes(rng, 32)),
	}
	nonces := map[string]bool{}
	for _, material := range materials {
		setWgHandoffKeyForTest(t, "handoff_encryption_key: "+strconv.Quote(material)+"\n")
		key := sha256.Sum256([]byte(material))
		otherKey := sha256.Sum256([]byte(strings.TrimSpace(material) + "x"))
		for _, size := range []int{0, 1, 11, 12, 15, 16, 17, 31, 32, 33, 255, 4096, 70000} {
			plain := wgHandoffParityBytes(rng, size)
			value, err := WgHandoffSeal(plain)
			if err != nil {
				t.Fatal(err)
			}
			if opened, sealed, ok := wgHandoffParityOpen(t, key[:], value); !sealed || !ok || !bytes.Equal(opened, plain) {
				t.Fatalf("the reference does not open what was sealed over %d bytes: %t, %t", size, sealed, ok)
			}
			raw, err := base64.StdEncoding.DecodeString(value[len("enc1:"):])
			if err != nil || len(raw) != 12+size+16 {
				t.Fatalf("%d bytes sealed to %d, %v", size, len(raw), err)
			}
			if nonces[string(raw[:12])] {
				t.Fatal("a nonce was used twice")
			}
			nonces[string(raw[:12])] = true
			// the same nonce gives the same bytes
			if again := wgHandoffParitySeal(t, key[:], raw[:12], plain); again != value {
				t.Errorf("sealed %q, the reference seals %q", value, again)
			}
			sealedByReference := wgHandoffParitySeal(t, key[:], wgHandoffParityBytes(rng, 12), plain)
			if !checkWgHandoffParity(t, key[:], sealedByReference) {
				t.Errorf("the reference does not open its own %d bytes", size)
			}
			if opened, _, err := WgHandoffOpen(sealedByReference); err != nil || !bytes.Equal(opened, plain) {
				t.Errorf("a blob the reference sealed over %d bytes does not open: %v", size, err)
			}
			if checkWgHandoffParity(t, key[:], wgHandoffParitySeal(t, otherKey[:], raw[:12], plain)) {
				t.Error("a blob under another key opens")
			}
			if 64 < size {
				continue
			}
			for i := range raw {
				changed := slices.Clone(raw)
				changed[i] ^= 1 << rng.IntN(8)
				for _, changedRaw := range [][]byte{changed, raw[:i], append(slices.Clone(raw), raw[:i+1]...)} {
					if checkWgHandoffParity(t, key[:], "enc1:"+base64.StdEncoding.EncodeToString(changedRaw)) {
						t.Errorf("a changed blob of %d bytes opens", size)
					}
				}
			}
			encoded := value[len("enc1:"):]
			for _, changed := range []string{
				"", "enc1", "enc1:", "ENC1:" + encoded, "enc2:" + encoded, " " + value, encoded, "enc1:enc1:" + encoded,
				value + "\n", value[:9] + "\r\n" + value[9:], value + " ", value + "=", strings.TrimRight(value, "="), value + "AAAA",
				"enc1:" + base64.RawURLEncoding.EncodeToString(raw), "enc1:" + hex.EncodeToString(raw), `{"legacy":"plain json"}`,
			} {
				checkWgHandoffParity(t, key[:], changed)
			}
		}
	}
}

// The AES-256-GCM test cases of McGrew and Viega's GCM submission with a
// 96-bit nonce and no associated data (13 to 15), as sealed blobs.
func TestWgHandoffParityPublishedVectors(t *testing.T) {
	previous := wgHandoffKey
	defer func() { wgHandoffKey = previous }()
	for _, c := range []struct {
		key        string
		nonce      string
		plain      string
		ciphertext string
		tag        string
	}{
		{
			key:   strings.Repeat("00", 32),
			nonce: strings.Repeat("00", 12),
			tag:   "530f8afbc74536b9a963b4f1c4cb738b",
		},
		{
			key:        strings.Repeat("00", 32),
			nonce:      strings.Repeat("00", 12),
			plain:      strings.Repeat("00", 16),
			ciphertext: "cea7403d4d606b6e074ec5d3baf39d18",
			tag:        "d0d1c8a799996bf0265b98b5d48ab919",
		},
		{
			key:        "feffe9928665731c6d6a8f9467308308feffe9928665731c6d6a8f9467308308",
			nonce:      "cafebabefacedbaddecaf888",
			plain:      "d9313225f88406e5a55909c5aff5269a86a7a9531534f7da2e4c303d8a318a721c3c0c95956809532fcf0e2449a6b525b16aedf5aa0de657ba637b391aafd255",
			ciphertext: "522dc1f099567d07f47f37a32a84427d643a8cdcbfe5c0c97598a2bd2555d1aa8cb08e48590dbb3da7b08b1056828838c5f61e6393ba7a0abcc9f662898015ad",
			tag:        "b094dac5d93471bdec1a502270e3cc6c",
		},
	} {
		unhex := func(s string) []byte {
			raw, err := hex.DecodeString(s)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		key, nonce, plain := unhex(c.key), unhex(c.nonce), unhex(c.plain)
		wgHandoffKey = func() ([]byte, error) { return key, nil }
		value := "enc1:" + base64.StdEncoding.EncodeToString(slices.Concat(nonce, unhex(c.ciphertext), unhex(c.tag)))
		if opened, sealed, err := WgHandoffOpen(value); err != nil || !sealed || !bytes.Equal(opened, plain) {
			t.Errorf("the published case with tag %s opens as %x, %t, %v", c.tag, opened, sealed, err)
		}
		if again := wgHandoffParitySeal(t, key, nonce, plain); again != value {
			t.Errorf("the reference seals the published case with tag %s as %q", c.tag, again)
		}
	}
}
