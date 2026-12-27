package model

// The shared secret of a hosted proxy's WireGuard peer, WireGuard's preshared
// key: 32 random bytes that the proxy host and the customer's config both hold.
// A handshake needs it besides the keys, so recorded traffic stays closed even
// to someone who breaks Curve25519 later.
//
// The secret leaves the api once, in the answer that makes it, inside the
// config. At rest it is sealed with AES-256-GCM, bound to its proxy and its
// public key, so a sealed secret moved to another row does not open. A host
// opens it to add the peer. It is never logged: WgSecret prints as a fixed word.
//
// The sealing keys are derived from proxy.yml's signing secrets (HKDF-SHA256
// under a label of their own), in their order: the first seals and any one
// opens. A signing secret can already not be dropped while proxies it signed
// are in use, since their ids would no longer verify, so sealing under it adds
// no new way to lose a proxy, and no new vault entry.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/urnetwork/server/v2026"
)

// A secret in base64, as a wg config writes it. It encodes as a plain string in
// json, and prints as a fixed word everywhere else, so no log line that prints a
// struct holding one can carry it.
type WgSecret string

const wgSecretRedacted = "[redacted]"

// See fmt.Stringer.
func (self WgSecret) String() string {
	if self == "" {
		return ""
	}
	return wgSecretRedacted
}

// See fmt.GoStringer.
func (self WgSecret) GoString() string {
	return self.String()
}

// The secret itself, for the config and the device.
func (self WgSecret) Reveal() string {
	return string(self)
}

const (
	// the sealed form: the prefix, then base64(nonce || ciphertext)
	proxyWgSecretSealedPrefix = "psk1:"
	// the derivation label. A change makes every sealed secret unreadable.
	proxyWgSecretKeyInfo = "urnetwork hosted proxy wireguard preshared key v1"
)

var errProxyWgSecretUnreadable = errors.New("the sealed wireguard secret does not open")

// The sealing keys, one per proxy.yml signing secret, in their order.
func loadProxyWgSecretKeys() ([][]byte, error) {
	signingSecrets := proxySigningSecrets()
	if len(signingSecrets) == 0 {
		return nil, errors.New("proxy.yml has no non-blank secret to seal wireguard secrets with")
	}
	keys := make([][]byte, 0, len(signingSecrets))
	for _, signingSecret := range signingSecrets {
		key, err := hkdf.Key(sha256.New, signingSecret, nil, proxyWgSecretKeyInfo, 32)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

var proxyWgSecretKeys = sync.OnceValues(loadProxyWgSecretKeys)

func proxyWgSecretAead(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// What a sealed secret is bound to: the proxy and the public key of its peer.
func proxyWgSecretAdditionalData(proxyId server.Id, clientPublicKey string) []byte {
	return append(proxyId.Bytes(), []byte(clientPublicKey)...)
}

// sealProxyWgSecret encrypts the secret of one peer for its row, or refuses
// without a key.
func sealProxyWgSecret(proxyId server.Id, clientPublicKey string, secret WgSecret) (string, error) {
	if secret == "" {
		return "", errors.New("no wireguard secret to seal")
	}
	keys, err := proxyWgSecretKeys()
	if err != nil {
		return "", err
	}
	aead, err := proxyWgSecretAead(keys[0])
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(secret.Reveal()), proxyWgSecretAdditionalData(proxyId, clientPublicKey))
	return proxyWgSecretSealedPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// openProxyWgSecret decrypts the sealed secret of one peer. Its error names
// neither the sealed value nor the secret.
func openProxyWgSecret(proxyId server.Id, clientPublicKey string, sealed string) (WgSecret, error) {
	encoded, ok := strings.CutPrefix(sealed, proxyWgSecretSealedPrefix)
	if !ok {
		return "", fmt.Errorf("%w: unknown form", errProxyWgSecretUnreadable)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("%w: not base64", errProxyWgSecretUnreadable)
	}
	keys, err := proxyWgSecretKeys()
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		aead, err := proxyWgSecretAead(key)
		if err != nil {
			return "", err
		}
		if len(raw) < aead.NonceSize() {
			break
		}
		plain, err := aead.Open(
			nil,
			raw[:aead.NonceSize()],
			raw[aead.NonceSize():],
			proxyWgSecretAdditionalData(proxyId, clientPublicKey),
		)
		if err == nil && 0 < len(plain) {
			return WgSecret(plain), nil
		}
	}
	return "", errProxyWgSecretUnreadable
}

// Names a sealing key without giving it away, so a host can say which keys it
// holds.
func proxyWgSecretKeyFingerprint(key []byte) string {
	h := sha256.New()
	h.Write([]byte("urnetwork hosted proxy wireguard key fingerprint v1"))
	h.Write(key)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// The fingerprints of the sealing keys this process holds, the one it seals
// with first.
func proxyWgSecretKeyFingerprints() ([]string, error) {
	keys, err := proxyWgSecretKeys()
	if err != nil {
		return nil, err
	}
	fingerprints := make([]string, 0, len(keys))
	for _, key := range keys {
		fingerprints = append(fingerprints, proxyWgSecretKeyFingerprint(key))
	}
	return fingerprints, nil
}
