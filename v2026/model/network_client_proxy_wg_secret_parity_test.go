package model

// The sealing of hosted proxies' WireGuard preshared keys, compared with
// AES-256-GCM composed here from golang.org/x/crypto/hkdf, crypto/aes and
// crypto/cipher (owner rule, 2026-12-18: every crypto implementation has a
// full parity test with a vetted one). Every key is made here.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/hkdf"

	"github.com/urnetwork/server/v2026"
)

// The sealing key of one signing secret.
func proxyWgSecretParityKey(t testing.TB, signingSecret string) []byte {
	t.Helper()
	key := make([]byte, 32)
	reader := hkdf.New(sha256.New, []byte(signingSecret), nil, []byte("urnetwork hosted proxy wireguard preshared key v1"))
	if _, err := io.ReadFull(reader, key); err != nil {
		t.Fatal(err)
	}
	return key
}

func proxyWgSecretParityAead(t testing.TB, key []byte) cipher.AEAD {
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

// What a secret is sealed to: the id's sixteen bytes, as its UUID text gives
// them, then the public key's text.
func proxyWgSecretParityData(t testing.TB, proxyId server.Id, clientPublicKey string) []byte {
	t.Helper()
	id, err := uuid.Parse(proxyId.String())
	if err != nil {
		t.Fatal(err)
	}
	return append(id[:], clientPublicKey...)
}

func proxyWgSecretParitySeal(t testing.TB, key []byte, nonce []byte, proxyId server.Id, clientPublicKey string, secret string) string {
	t.Helper()
	ciphertext := proxyWgSecretParityAead(t, key).Seal(nil, nonce, []byte(secret), proxyWgSecretParityData(t, proxyId, clientPublicKey))
	return "psk1:" + base64.StdEncoding.EncodeToString(slices.Concat(nonce, ciphertext))
}

// The secret the first of keys to open sealed gives. An empty secret is none.
func proxyWgSecretParityOpen(t testing.TB, keys [][]byte, proxyId server.Id, clientPublicKey string, sealed string) (string, bool) {
	t.Helper()
	encoded, ok := strings.CutPrefix(sealed, "psk1:")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || len(raw) < 12 {
		return "", false
	}
	for _, key := range keys {
		plain, err := proxyWgSecretParityAead(t, key).Open(nil, raw[:12], raw[12:], proxyWgSecretParityData(t, proxyId, clientPublicKey))
		if err == nil && 0 < len(plain) {
			return string(plain), true
		}
	}
	return "", false
}

// Signing secrets of many forms, alone and in lists: what each side seals the
// other opens, and each change to a sealed secret, its row or its spelling has
// the reference's answer.
func TestProxyWgSecretParity(t *testing.T) {
	rng := newWalletParityRand(t)
	for _, signingSecrets := range [][]string{
		{"k"},
		{"synthetic-first", "synthetic-second", "synthetic-third"},
		{strings.Repeat("longer than a sha256 block ", 10), " spaced "},
		{string(walletParityBytes(rng, 32)), "\x00"},
	} {
		setTestProxyWgSecretKeys(t, signingSecrets...)
		keys := [][]byte{}
		fingerprints := []string{}
		for _, signingSecret := range signingSecrets {
			key := proxyWgSecretParityKey(t, signingSecret)
			keys = append(keys, key)
			sum := sha256.Sum256(append([]byte("urnetwork hosted proxy wireguard key fingerprint v1"), key...))
			fingerprints = append(fingerprints, hex.EncodeToString(sum[:8]))
		}
		if loaded, err := proxyWgSecretKeyFingerprints(); err != nil || !slices.Equal(loaded, fingerprints) {
			t.Errorf("the keys' fingerprints are %v, %v, the reference gives %v", loaded, err, fingerprints)
		}
		check := func(proxyId server.Id, clientPublicKey string, sealed string) bool {
			t.Helper()
			opened, err := openProxyWgSecret(proxyId, clientPublicKey, sealed)
			want, ok := proxyWgSecretParityOpen(t, keys, proxyId, clientPublicKey, sealed)
			if (err == nil) != ok || opened.Reveal() != want {
				t.Errorf("openProxyWgSecret(%q) = %q, %v; the reference gives %q, %t", sealed, opened.Reveal(), err, want, ok)
			}
			return ok
		}

		for _, clientPublicKey := range []string{"", "k", base64.StdEncoding.EncodeToString(walletParityBytes(rng, 32))} {
			for _, secret := range []string{
				base64.StdEncoding.EncodeToString(walletParityBytes(rng, 32)),
				"x",
				string(walletParityBytes(rng, 16)),
				string(walletParityBytes(rng, 1000)),
			} {
				proxyId := server.Id(walletParityBytes(rng, 16))
				otherProxyId := server.Id(walletParityBytes(rng, 16))
				sealed, err := sealProxyWgSecret(proxyId, clientPublicKey, WgSecret(secret))
				if err != nil {
					t.Fatal(err)
				}
				// the first key seals
				if opened, ok := proxyWgSecretParityOpen(t, keys[:1], proxyId, clientPublicKey, sealed); !ok || opened != secret {
					t.Fatalf("the reference opens what was sealed as %q, %t", opened, ok)
				}
				raw, err := base64.StdEncoding.DecodeString(sealed[len("psk1:"):])
				if err != nil {
					t.Fatal(err)
				}
				if again := proxyWgSecretParitySeal(t, keys[0], raw[:12], proxyId, clientPublicKey, secret); again != sealed {
					t.Errorf("sealed %q, the reference seals %q", sealed, again)
				}
				// any key opens
				for i, key := range keys {
					if !check(proxyId, clientPublicKey, proxyWgSecretParitySeal(t, key, walletParityBytes(rng, 12), proxyId, clientPublicKey, secret)) {
						t.Errorf("what the reference sealed under key %d does not open", i)
					}
				}
				if check(otherProxyId, clientPublicKey, sealed) || check(proxyId, clientPublicKey+"=", sealed) {
					t.Error("a sealed secret opens in another row")
				}
				// the id's bytes and the key's text are joined with no length,
				// but the id's width is fixed, so a moved boundary is another row
				if check(proxyId, clientPublicKey, proxyWgSecretParitySeal(t, proxyWgSecretParityKey(t, "other"), raw[:12], proxyId, clientPublicKey, secret)) {
					t.Error("a secret sealed under another key opens")
				}
				// an empty secret is refused both ways
				if check(proxyId, clientPublicKey, proxyWgSecretParitySeal(t, keys[0], raw[:12], proxyId, clientPublicKey, "")) {
					t.Error("an empty secret opens")
				}
				if 64 < len(secret) {
					continue
				}
				for i := range raw {
					changed := slices.Clone(raw)
					changed[i] ^= 1 << rng.IntN(8)
					for _, changedRaw := range [][]byte{changed, raw[:i], append(slices.Clone(raw), raw[:i+1]...)} {
						if check(proxyId, clientPublicKey, "psk1:"+base64.StdEncoding.EncodeToString(changedRaw)) {
							t.Error("a changed secret opens")
						}
					}
				}
				encoded := sealed[len("psk1:"):]
				for _, changed := range []string{"", "psk1", "psk1:", "PSK1:" + encoded, "psk2:" + encoded, encoded, " " + sealed, sealed + "\n", sealed + "=", "psk1:" + hex.EncodeToString(raw)} {
					check(proxyId, clientPublicKey, changed)
				}
			}
		}
		if sealed, err := sealProxyWgSecret(server.Id{}, "", ""); err == nil {
			t.Errorf("an empty secret was sealed: %q", sealed)
		}
	}
}

// McGrew and Viega's AES-256-GCM test case 16, with associated data, whose
// bytes are read here as a proxy id and the start of a public key.
func TestProxyWgSecretParityPublishedVector(t *testing.T) {
	previous := proxyWgSecretKeys
	defer func() { proxyWgSecretKeys = previous }()
	key := walletParityUnhex(t, "feffe9928665731c6d6a8f9467308308feffe9928665731c6d6a8f9467308308")
	proxyWgSecretKeys = func() ([][]byte, error) { return [][]byte{key}, nil }
	data := walletParityUnhex(t, "feedfacedeadbeeffeedfacedeadbeefabaddad2")
	plain := walletParityUnhex(t, "d9313225f88406e5a55909c5aff5269a86a7a9531534f7da2e4c303d8a318a721c3c0c95956809532fcf0e2449a6b525b16aedf5aa0de657ba637b39")
	sealed := "psk1:" + base64.StdEncoding.EncodeToString(slices.Concat(
		walletParityUnhex(t, "cafebabefacedbaddecaf888"),
		walletParityUnhex(t, "522dc1f099567d07f47f37a32a84427d643a8cdcbfe5c0c97598a2bd2555d1aa8cb08e48590dbb3da7b08b1056828838c5f61e6393ba7a0abcc9f662"),
		walletParityUnhex(t, "76fc6ece0f4e1768cddf8853bb2d551b"),
	))
	opened, err := openProxyWgSecret(server.Id(data[:16]), string(data[16:]), sealed)
	if err != nil || opened.Reveal() != string(plain) {
		t.Errorf("the published case opens as %x, %v", opened.Reveal(), err)
	}
}
