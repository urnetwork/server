// The by jwt keyring: the keys the vault jwt.yml lists, as this process has
// read them. A key is a private key file under `tls_key_paths` (ECDSA or RSA),
// or a shared secret under `hs512_keys` (HS512, PQ plan G3):
//
//	hs512_keys:
//	  - secret: <unpadded base64url of at least 64 random bytes>
//	    sign_from: 2026-12-10T20:00:00Z
//
// Every key verifies under one algorithm, which its kind fixes: a P-256 key
// ES256, P-384 ES384, P-521 ES512, an RSA key RS512 and a shared secret HS512.
// A token's kid names the one key that may verify it, and that key refuses a
// token whose algorithm is not its own. So an HS512 token is never checked
// against a public key's bytes, and an ECDSA or RSA token never against a
// shared secret, under any kid or none: the classic confusion of the two kinds
// of key. A token that names no held key is tried against the held key files of
// its algorithm. A shared secret verifies only a token that names it, by a kid
// derived from the secret (jwtSecretKid) that does not reveal it.
//
// Verification accepts every key the keyring holds. The vault is read at first
// use, and read again when a token names a kid the keyring does not hold, or
// names none and no held key of its algorithm verifies it, at most once per
// reread interval. A key the vault gains while the process runs (a certificate
// rotation adds a version under a tls key path, or jwt.yml gains a shared
// secret) therefore verifies without a restart. Before rereads, a process
// verified with only the keys it read at first use: on 2026-10-12 a
// certificate rotation reached the vault, the api restarted and signed with the
// new version, and every connect process started before the rotation refused
// those tokens until it was restarted. A token whose kid the keyring holds
// causes no reread: a kid names the exact key, so a signature that fails it is
// a forgery, not a rotation.
//
// Keys are only added while the process runs. A key the vault no longer lists
// keeps verifying until restart and no longer signs. The signed tokens that are
// no sign-in tokens follow their own rules (derived_key.go), and the vault is
// read again before their keys are used, at most once a minute.
//
// Pinning. A key path names every version of its file (`tls/<domain>/<domain>.key`
// holds each `tls/<version>/<domain>/<domain>.key`, newest first), so a renewed
// web certificate under it becomes a token key. A path that names one version
// (`tls/<version>/<domain>/<domain>.key`) holds that version alone: listing
// the versions that verify this way pins the token keys, and a later certificate
// is a web key only. A file is held once however many listed paths resolve to it.
// A pinned version a host lacks holds nothing there, at first use and at every
// reread, and never stops the host gaining keys under the other paths: a
// reread that cannot resolve a path keeps the keys the read before held under
// it, so what fails to resolve neither retires its keys nor blocks a gain.
//
// The keyring remembers the claims of the tokens it verified
// (by_jwt_verified_cache.go). Installing a key set that no longer holds a key
// the previous set held raises the removal generation, which ends every
// remembered verification at once; gaining keys ends none.
//
// Revoked keys. jwt.yml may also name public keys whose tokens must never be
// accepted again (`revoked_public_keys`, by_jwt_revoked_key.go). They verify
// nothing: they only give the refusal of a token one of them signed a cause of
// its own.
//
// Signing. A shared secret signs from its `sign_from`; of several, the one
// whose `sign_from` is latest at or before now. A shared secret without one only
// verifies. Without a signing shared secret, the classical order: the first
// listed key file that has settled (the key paths in jwt.yml order, each path's
// versions newest first): its key file was modified at least the signing delay
// ago. A key listed after another settled one is accepted and does not sign. A
// new version directory keeps the modification time it had in the vault
// checkout through the vault push, so every host dates the version alike, by
// when it was written to the vault (a push that rewrites a file in place dates
// it by the push). The delay lets the push reach every host, whose verifiers
// then reread, before any host signs with the version. When no held key has
// settled, the newest signs, as it always did. Ecdsa keys sign in preference to
// rsa keys. A shared secret's `sign_from` does the delay's work: jwt.yml is
// rewritten in place, so its modification time dates every later edit, not the
// secret.
//
// A file under pair_key_paths contains two PKCS #8 "PRIVATE KEY" PEM blocks,
// an RSA-3072 key then an ML-DSA-65 key (§7.8; owner decision 821). These paths
// keep their keys separate from tls_key_paths, hs512_keys and auth.yml's OAuth
// key sets. A pair signs only the tokens of a client minted admin_refused, as
// alg PS256+ML-DSA-65 with both signatures (by_jwt.go's signWithKeyring), and
// verifies only that alg, its one algorithm (byJwtAlgPair); the other keys sign
// and verify every other token, as above, until the other apps' releases carry
// the longer form. The newest settled pair signs, else the newest pair, with
// the same signing delay. A pair is no classical key: the classical stop never
// refuses its tokens.
//
// Safe for concurrent use.
package session

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// spaces rereads, bounding the vault reads that tokens naming unknown kids
// can cause
const byJwtKeyRereadInterval = 10 * time.Second

// a new key version signs only this long after it was written to the vault,
// long enough for a vault push to reach every host
const byJwtKeySigningDelay = 2 * time.Hour

// The JOSE algorithms of the keys (byJwtKey.algorithm), each the only one its
// key verifies.
const (
	byJwtAlgorithmHs512 = "HS512"
	byJwtAlgorithmEs256 = "ES256"
	byJwtAlgorithmEs384 = "ES384"
	byJwtAlgorithmEs512 = "ES512"
	byJwtAlgorithmRs512 = "RS512"
)

// The fewest bytes a shared secret holds: 512 bits, HS512's output size.
const byJwtSecretMinByteCount = 64

// The label a shared secret's kid is derived under (jwtSecretKid).
const byJwtSecretKidLabel = "urnetwork-jwt-kid-v1"

// The bytes of HMAC-SHA-256 a shared secret's kid keeps: 128 bits, which encode
// to 22 characters, never the 43 of a public key's kid.
const byJwtSecretKidByteCount = 16

// A shared secret as jwt.yml lists it under `hs512_keys`.
type byJwtSecretKeySource struct {
	// unpadded base64url of at least byJwtSecretMinByteCount random bytes
	Secret string `yaml:"secret"`
	// RFC 3339: the secret signs from this time. Empty: it only verifies.
	SignFrom string `yaml:"sign_from"`
}

// A configured vault path or a version it resolves to, with its expected key kind.
type byJwtKeyPath struct {
	name string
	pair bool
}

type byJwtKeyringSettings struct {
	// the vault key paths (jwt.yml `tls_key_paths` and `pair_key_paths`)
	keyPaths func() ([]byJwtKeyPath, error)
	// the vault shared secrets (jwt.yml `hs512_keys`); nil reads none
	secretKeys func() ([]byJwtSecretKeySource, error)
	// the pem public keys whose tokens are never accepted again (jwt.yml
	// `revoked_public_keys`); nil reads none
	revokedPublicKeys func() ([]string, error)
	// the vault files of a key path, newest version first
	resourcePaths  func(keyPath string) ([]string, error)
	now            func() time.Time
	rereadInterval time.Duration
	signingDelay   time.Duration
	// From this time, while the keyring signs with a shared secret, a token
	// signed with a classical key (ECDSA or RSA) is refused: the ECDSA and RSA
	// stop date of the PQ plan's G3, which the owner sets after counting the
	// apps that cannot swap their tokens
	// (urnetwork_auth_jwt_app_verifications_total). Zero: no stop.
	classicalKeyStopTime time.Time
	// the label sets urnetwork_auth_jwt_app_verifications_total holds in one
	// process; past it, a new set is counted under version and platform other.
	// 400: room for every algorithm and age a process sees by the app versions
	// and platforms in use, as the key exchange count allows. Non-positive
	// folds every set.
	appVerificationMaxSeries int
	// the most verified tokens the keyring remembers
	// (by_jwt_verified_cache.go). 64Ki: well above the distinct tokens a busy
	// api process sees within the maximum age (1.6-1.9k distinct networks per
	// 5 minutes, CPUOPT3 D4), at about 700 bytes an entry for a client token,
	// so at most about 45 MiB. Non-positive remembers none, and every token
	// verifies in full.
	verifiedCacheMaxEntryCount int
	// how long a remembered verification answers after it was made, at most;
	// the token's expiration ends it sooner. 10m (CPUOPT3 D4 Q2): a client
	// presents its token many times in that window, and no verification is
	// reused for longer. Non-positive remembers none.
	verifiedCacheMaxEntryAge time.Duration
	// the independently locked parts of the remembered verifications, each
	// bounded by its share of the entry count. 16: twice the api's 8 threads,
	// so lookups rarely wait on one another.
	verifiedCacheShardCount int
	// the most refused tokens a second a process checks against a revoked key,
	// each one signature verification (by_jwt_revoked_key.go). 20: far above
	// the refusals a process sees in ordinary use, and a small part of one core
	// (BenchmarkRevokedKeyCheck). Non-positive checks none.
	revokedKeyMaxChecksPerSecond int
	// how old a process's view of the vault keys may be when it signs or
	// verifies a derived token (derived_key.go). 1m: far below every grace
	// period, and one read of jwt.yml and its key files' times a minute costs
	// nothing measurable. Non-positive reads them at every use, as often as the
	// reread interval allows.
	derivedKeyRefreshInterval time.Duration
	// how long a process keeps verifying derived tokens with a replaced key
	// after it first read the key that replaced it, however long ago that one
	// settled. 1h: a key push reaches every host within it, and each process
	// reads the vault at least every refresh interval while it signs or
	// verifies. Non-positive leaves the purposes' grace periods alone.
	derivedKeyRolloutPeriod time.Duration
	// the most refused derived tokens a second a process checks against the
	// held keys that may not sign them. 5: anybody can send a junk token, each
	// check is an HMAC per held key, and one hit is enough to be seen.
	// Non-positive checks none.
	derivedKeyMaxRefusedChecksPerSecond int
}

func defaultByJwtKeyringSettings() *byJwtKeyringSettings {
	return &byJwtKeyringSettings{
		keyPaths: func() ([]byJwtKeyPath, error) {
			resource, err := server.Vault.SimpleResource("jwt.yml")
			if err != nil {
				return nil, err
			}
			if _, err := resource.ParseE(); err != nil {
				return nil, err
			}
			// none when jwt.yml lists only shared secrets; a keyring without
			// any key fails its read (readByJwtKeys)
			singlePaths := resource.StringList("tls_key_paths")
			pairPaths := resource.StringList("pair_key_paths")
			keyPaths := make([]byJwtKeyPath, 0, len(singlePaths)+len(pairPaths))
			for _, path := range singlePaths {
				if slices.Contains(pairPaths, path) {
					return nil, fmt.Errorf("jwt.yml lists %q under tls_key_paths and pair_key_paths", path)
				}
				keyPaths = append(keyPaths, byJwtKeyPath{name: path})
			}
			for _, path := range pairPaths {
				keyPaths = append(keyPaths, byJwtKeyPath{name: path, pair: true})
			}
			return keyPaths, nil
		},
		secretKeys: func() ([]byJwtSecretKeySource, error) {
			resource, err := server.Vault.SimpleResource("jwt.yml")
			if err != nil {
				return nil, err
			}
			var jwtYml struct {
				Hs512Keys []byJwtSecretKeySource `yaml:"hs512_keys"`
			}
			if err := resource.UnmarshalYamlE(&jwtYml); err != nil {
				// the decoder's error can quote a value, and a value here may
				// be a secret
				return nil, errors.New("jwt.yml hs512_keys is not a list of secret and sign_from")
			}
			return jwtYml.Hs512Keys, nil
		},
		revokedPublicKeys: func() ([]string, error) {
			resource, err := server.Vault.SimpleResource("jwt.yml")
			if err != nil {
				return nil, err
			}
			var jwtYml struct {
				RevokedPublicKeys []string `yaml:"revoked_public_keys"`
			}
			if err := resource.UnmarshalYamlE(&jwtYml); err != nil {
				// the decoder's error can quote a value of jwt.yml
				return nil, errors.New("jwt.yml revoked_public_keys is not a list of pem public keys")
			}
			return jwtYml.RevokedPublicKeys, nil
		},
		resourcePaths:  server.Vault.ResourcePaths,
		now:            time.Now,
		rereadInterval: byJwtKeyRereadInterval,
		signingDelay:   byJwtKeySigningDelay,
		// not set yet: the owner sets it after counting the apps that cannot
		// swap (PQ plan G3)
		classicalKeyStopTime:                time.Time{},
		appVerificationMaxSeries:            400,
		verifiedCacheMaxEntryCount:          64 * 1024,
		verifiedCacheMaxEntryAge:            10 * time.Minute,
		verifiedCacheShardCount:             16,
		revokedKeyMaxChecksPerSecond:        20,
		derivedKeyRefreshInterval:           time.Minute,
		derivedKeyRolloutPeriod:             time.Hour,
		derivedKeyMaxRefusedChecksPerSecond: 5,
	}
}

// the process keyring: verifies and signs every by jwt
var defaultByJwtKeyring = newByJwtKeyring(defaultByJwtKeyringSettings())

type byJwtKeyring struct {
	settings *byJwtKeyringSettings

	// serializes vault reads. Readers of the held keys never take it.
	readLock sync.Mutex
	// the last reread, zero before the first. Guarded by readLock.
	rereadTime time.Time

	stateLock sync.Mutex
	// nil until the first read
	keys *byJwtKeys
	// the last time the vault was read, the first use included, or tried
	readTime time.Time

	// the verified tokens' claims; nil when the settings remember none
	verifiedCache *byJwtVerifiedCache
	// the label sets of urnetwork_auth_jwt_app_verifications_total
	appVerificationCounts *byJwtAppVerificationCounts
	// which refused tokens are checked against a revoked key
	revokedKeyChecks *byJwtRevokedKeyChecks
	// which refused derived tokens are checked against the held keys that may
	// not sign them
	derivedKeyRefusedChecks *secondLimit
}

func newByJwtKeyring(settings *byJwtKeyringSettings) *byJwtKeyring {
	return &byJwtKeyring{
		settings:              settings,
		verifiedCache:         newByJwtVerifiedCache(settings),
		appVerificationCounts: newByJwtAppVerificationCounts(authAppVerificationCounter, settings.appVerificationMaxSeries),
		revokedKeyChecks: &byJwtRevokedKeyChecks{
			maxChecksPerSecond: settings.revokedKeyMaxChecksPerSecond,
		},
		derivedKeyRefusedChecks: &secondLimit{
			maxPerSecond: settings.derivedKeyMaxRefusedChecksPerSecond,
		},
	}
}

// The held keys, read from the vault at first use. A process that finds no key
// can neither sign nor verify, so the first read panics without one.
func (self *byJwtKeyring) heldKeys() *byJwtKeys {
	if keys := self.loadedKeys(); keys != nil {
		return keys
	}
	self.readLock.Lock()
	defer self.readLock.Unlock()
	if keys := self.loadedKeys(); keys != nil {
		return keys
	}
	keys, err := readByJwtKeys(self.settings, nil)
	if err != nil {
		panic(err)
	}
	self.setReadTime(self.settings.now())
	self.setKeys(keys)
	return keys
}

func (self *byJwtKeyring) setReadTime(readTime time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.readTime = readTime
}

// The held keys, read again first when this process last read the vault maxAge
// ago or longer. A read that fails keeps the held keys, and the next one waits
// as after any read.
func (self *byJwtKeyring) freshKeys(maxAge time.Duration) *byJwtKeys {
	keys := self.heldKeys()
	due := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return !self.settings.now().Before(self.readTime.Add(maxAge))
	}()
	if !due {
		return keys
	}
	self.reread(keys)
	return self.heldKeys()
}

func (self *byJwtKeyring) loadedKeys() *byJwtKeys {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.keys
}

// Installs keys, a set no reader holds yet, and stamps its removal generation:
// the held set's, raised by one when keys lacks a key the held set verifies
// with.
func (self *byJwtKeyring) setKeys(keys *byJwtKeys) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.keys != nil {
		keys.removalGeneration = self.keys.removalGeneration
		for _, key := range self.keys.keys {
			if !keys.verifiesWith(key) {
				keys.removalGeneration += 1
				break
			}
		}
	}
	self.keys = keys
}

// Reads the vault again unless the last reread was less than the reread
// interval ago, and reports whether the keyring now holds a kid that seenKeys,
// the caller's view, lacks. Rereads are serialized, so a caller refused by the
// interval still sees the keys an earlier or concurrent reread gained. A reread
// that cannot read the key paths or the shared secrets, or finds no key, keeps
// the held keys; one that cannot resolve a key path keeps the keys held under
// that path and reads the others (readByJwtKeys).
func (self *byJwtKeyring) reread(seenKeys *byJwtKeys) bool {
	self.readLock.Lock()
	defer self.readLock.Unlock()

	keys := self.loadedKeys()
	now := self.settings.now()
	if self.rereadTime.IsZero() || !now.Before(self.rereadTime.Add(self.settings.rereadInterval)) {
		self.rereadTime = now
		self.setReadTime(now)
		readKeys, err := readByJwtKeys(self.settings, keys)
		if err != nil {
			glog.Infof("[jwt]reread kept the held keys. err = %s\n", err)
		} else {
			gainedCount := 0
			for kid := range readKeys.kidKeys {
				if _, ok := keys.kidKeys[kid]; !ok {
					gainedCount += 1
				}
			}
			if 0 < gainedCount {
				glog.Infof("[jwt]reread gained %d key(s)\n", gainedCount)
			}
			self.setKeys(readKeys)
			keys = readKeys
		}
	}
	for kid := range keys.kidKeys {
		if _, ok := seenKeys.kidKeys[kid]; !ok {
			return true
		}
	}
	return false
}

// The held key that signs now (see byJwtKeys.signingKey).
func (self *byJwtKeyring) signingKey() *byJwtKey {
	key := self.heldKeys().signingKey(self.settings.now(), self.settings.signingDelay)
	if key == nil {
		panic(fmt.Errorf("No signing key found"))
	}
	return key
}

// The held pair that signs now (see byJwtKeys.pairSigningKey). Panics when
// the keyring holds no pair: an admin_refused token is never signed with a
// single key.
func (self *byJwtKeyring) pairSigningKey() *byJwtKey {
	key := self.heldKeys().pairSigningKey(self.settings.now(), self.settings.signingDelay)
	if key == nil {
		panic(fmt.Errorf("No %s signing key found under jwt.yml pair_key_paths", byJwtAlgPair))
	}
	return key
}

// Whether the key that signs now is a shared secret.
func (self *byJwtKeyring) signsWithSecret() bool {
	key := self.heldKeys().signingKey(self.settings.now(), self.settings.signingDelay)
	return key != nil && key.secret != nil
}

// What key, the key among keys that verified a token, is to the process. named
// is whether the token's kid named it.
func (self *byJwtKeyring) keyState(keys *byJwtKeys, key *byJwtKey, named bool) AuthKeyState {
	if !named {
		return AuthKeyUnnamed
	}
	signingKey := keys.signingKey(self.settings.now(), self.settings.signingDelay)
	if key.algorithm == byJwtAlgPair {
		// a pair signs only admin_refused tokens, beside the signing key
		signingKey = keys.pairSigningKey(self.settings.now(), self.settings.signingDelay)
	}
	if signingKey == key || signingKey != nil && signingKey.kid == key.kid {
		return AuthKeySigning
	}
	if !key.retired {
		return AuthKeyListed
	}
	return AuthKeyRetired
}

// One key as read: a private key file, or a shared secret.
type byJwtKey struct {
	// the key file; empty for a shared secret
	path       string
	modifyTime time.Time
	// a key file's private key and its public key (a *byJwtPairPrivateKey and
	// *byJwtPairPublicKey for a pair); nil for a shared secret
	privateKey crypto.PrivateKey
	publicKey  crypto.PublicKey
	// a shared secret's bytes; nil for a key file. Never logged.
	secret []byte
	// a shared secret signs from this time; zero: it only verifies
	signFrom time.Time
	// the one JOSE algorithm the key signs and verifies with (byJwtAlgorithm*);
	// empty for a key that does neither
	algorithm string
	// empty when the public key cannot be encoded
	kid string
	// the vault no longer lists it: it verifies and does not sign
	retired bool
	// a web certificate's key, by the key path that lists it: it derives no key
	// while the vault lists a token key of its own (derived_key.go)
	webKey bool
	// when this process first held the key
	firstReadTime time.Time
}

// What the token's signature is checked against: a shared secret's bytes, or a
// key file's public key.
func (self *byJwtKey) verificationKey() any {
	if self.secret != nil {
		return self.secret
	}
	return self.publicKey
}

// The algorithm a private key signs and verifies with: its public key's, the
// pair alg for a pair, and none for any other key.
func byJwtKeyAlgorithm(privateKey crypto.PrivateKey) string {
	switch v := privateKey.(type) {
	case *byJwtPairPrivateKey:
		return byJwtAlgPair
	case *ecdsa.PrivateKey:
		return byJwtPublicKeyAlgorithm(&v.PublicKey)
	case *rsa.PrivateKey:
		return byJwtPublicKeyAlgorithm(&v.PublicKey)
	}
	return ""
}

// The algorithm a public key verifies: its curve's ES algorithm for an ECDSA
// key, RS512 for an RSA key, and none for any other key.
func byJwtPublicKeyAlgorithm(publicKey crypto.PublicKey) string {
	switch v := publicKey.(type) {
	case *ecdsa.PublicKey:
		switch v.Curve.Params().N.BitLen() {
		case 256:
			return byJwtAlgorithmEs256
		case 384:
			return byJwtAlgorithmEs384
		case 521:
			return byJwtAlgorithmEs512
		}
	case *rsa.PublicKey:
		return byJwtAlgorithmRs512
	}
	return ""
}

// A shared secret's kid: the base64url (no padding) of the first
// byJwtSecretKidByteCount bytes of HMAC-SHA-256 keyed by the secret over
// byJwtSecretKidLabel. A one-way function of the secret names it without
// revealing it.
func jwtSecretKid(secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(byJwtSecretKidLabel))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:byJwtSecretKidByteCount])
}

// The key of a shared secret as jwt.yml lists it. The error names what is
// wrong, never the value.
func newByJwtSecretKey(source byJwtSecretKeySource) (*byJwtKey, error) {
	secret, err := base64.RawURLEncoding.DecodeString(source.Secret)
	if err != nil {
		return nil, errors.New("secret is not unpadded base64url")
	}
	if len(secret) < byJwtSecretMinByteCount {
		return nil, fmt.Errorf("secret holds %d bytes, fewer than %d", len(secret), byJwtSecretMinByteCount)
	}
	var signFrom time.Time
	if source.SignFrom != "" {
		signFrom, err = time.Parse(time.RFC3339, source.SignFrom)
		if err != nil {
			return nil, errors.New("sign_from is not an RFC 3339 time")
		}
	}
	return &byJwtKey{
		secret:    secret,
		signFrom:  signFrom,
		algorithm: byJwtAlgorithmHs512,
		kid:       jwtSecretKid(secret),
	}, nil
}

// An immutable view of the keyring.
type byJwtKeys struct {
	// the listed keys in vault order (the key files in jwt.yml path order, each
	// path's versions newest first, then the shared secrets in jwt.yml order),
	// then the retired keys
	keys []*byJwtKey
	// every held key that has a kid, shared secrets among them; the first of
	// keys when two hold one kid
	kidKeys map[string]*byJwtKey
	// the held key files of each algorithm, in keys order: what a token that
	// names no held key is tried against. Never a shared secret. A pair is held
	// under its own algorithm (byJwtAlgPair), out of every single key's reach.
	algorithmKeys map[string][]*byJwtKey
	// the listed key of each file, and the modification time of each file that
	// did not parse, so a reread reads only new and rewritten files
	pathKeys              map[byJwtKeyPath]*byJwtKey
	pathFailedModifyTimes map[byJwtKeyPath]time.Time
	// the listed key files held under each key path, so a reread that cannot
	// resolve the path keeps them
	keyPathKeys map[byJwtKeyPath][]*byJwtKey
	// what jwt.yml lists as revoked; nil when it was never read. None of them
	// is in the fields above, so none verifies a token.
	revokedKeys *byJwtRevokedKeys
	// raised whenever an installed set drops a key the set before it verified
	// with (`byJwtKeyring.setKeys`); a verification remembered under an older
	// generation no longer answers
	removalGeneration uint64
}

// Whether the set verifies with key: holds its kid, or for a key whose kid
// could not be computed, its public key.
func (self *byJwtKeys) verifiesWith(key *byJwtKey) bool {
	if key.kid != "" {
		_, ok := self.kidKeys[key.kid]
		return ok
	}
	for _, heldKey := range self.keys {
		if equal, ok := heldKey.publicKey.(interface{ Equal(crypto.PublicKey) bool }); ok && equal.Equal(key.publicKey) {
			return true
		}
	}
	return false
}

// The key that signs at now: the listed shared secret whose sign_from is the
// latest at or before now; else the classical signing key
// (classicalSigningKey). Nil when no listed key can sign.
func (self *byJwtKeys) signingKey(now time.Time, signingDelay time.Duration) *byJwtKey {
	var secretKey *byJwtKey
	for _, key := range self.keys {
		if key.retired || key.secret == nil || key.signFrom.IsZero() || now.Before(key.signFrom) {
			continue
		}
		if secretKey == nil || secretKey.signFrom.Before(key.signFrom) {
			secretKey = key
		}
	}
	if secretKey != nil {
		return secretKey
	}
	return self.classicalSigningKey(now, signingDelay)
}

// The key file that signs at now when no shared secret does: the newest
// settled ecdsa key, else the newest settled rsa key; with none settled, the
// newest ecdsa key, else the newest rsa key. Retired keys never sign. Nil when
// no listed key file can sign.
func (self *byJwtKeys) classicalSigningKey(now time.Time, signingDelay time.Duration) *byJwtKey {
	return classicalSigningKeyOf(self.keys, now, signingDelay)
}

// classicalSigningKey among keys, in vault order.
func classicalSigningKeyOf(keys []*byJwtKey, now time.Time, signingDelay time.Duration) *byJwtKey {
	settleTime := now.Add(-signingDelay)
	var settledEcdsaKey, settledRsaKey, newestEcdsaKey, newestRsaKey *byJwtKey
	for _, key := range keys {
		if key.retired {
			continue
		}
		settled := !key.modifyTime.After(settleTime)
		switch key.privateKey.(type) {
		case *ecdsa.PrivateKey:
			if newestEcdsaKey == nil {
				newestEcdsaKey = key
			}
			if settled && settledEcdsaKey == nil {
				settledEcdsaKey = key
			}
		case *rsa.PrivateKey:
			if newestRsaKey == nil {
				newestRsaKey = key
			}
			if settled && settledRsaKey == nil {
				settledRsaKey = key
			}
		}
	}
	for _, key := range []*byJwtKey{settledEcdsaKey, settledRsaKey, newestEcdsaKey, newestRsaKey} {
		if key != nil {
			return key
		}
	}
	return nil
}

// The pair that signs at now: the newest settled pair, else the newest pair.
// Retired pairs never sign. Nil when no listed pair can sign.
func (self *byJwtKeys) pairSigningKey(now time.Time, signingDelay time.Duration) *byJwtKey {
	settleTime := now.Add(-signingDelay)
	var newestKey *byJwtKey
	for _, key := range self.keys {
		if key.retired {
			continue
		}
		if _, ok := key.privateKey.(*byJwtPairPrivateKey); !ok {
			continue
		}
		if !key.modifyTime.After(settleTime) {
			return key
		}
		if newestKey == nil {
			newestKey = key
		}
	}
	return newestKey
}

// Reads the keys the vault lists, reusing every file that previous holds and
// that was not modified since, and every shared secret it holds unchanged.
// Every listed file is read once, however many key paths resolve to it, and
// one that cannot be read or parsed is skipped, as is a shared secret that
// does not decode. A key path that cannot be resolved holds what previous held
// under it: nothing at the first read (previous nil), and on a reread the keys
// the read before held, so what failed to resolve does not retire its keys,
// and a pinned version this host lacks does not stop it gaining keys under
// the other paths. The first read skips shared secrets that cannot be read; a
// reread fails instead. Fails when no key is listed.
func readByJwtKeys(settings *byJwtKeyringSettings, previous *byJwtKeys) (*byJwtKeys, error) {
	keyPaths, err := settings.keyPaths()
	if err != nil {
		return nil, err
	}
	if previous == nil {
		glog.Infof("[jwt]configured %d key path(s)", len(keyPaths))
	}

	keys := &byJwtKeys{
		kidKeys:               map[string]*byJwtKey{},
		algorithmKeys:         map[string][]*byJwtKey{},
		pathKeys:              map[byJwtKeyPath]*byJwtKey{},
		pathFailedModifyTimes: map[byJwtKeyPath]time.Time{},
		keyPathKeys:           map[byJwtKeyPath][]*byJwtKey{},
	}
	listedKeys := map[*byJwtKey]bool{}
	// adds a listed key file under keyPath
	listKey := func(keyPath byJwtKeyPath, key *byJwtKey) {
		keys.keys = append(keys.keys, key)
		keys.pathKeys[byJwtKeyPath{name: key.path, pair: keyPath.pair}] = key
		keys.keyPathKeys[keyPath] = append(keys.keyPathKeys[keyPath], key)
		listedKeys[key] = true
	}
	errs := []error{}
	for _, keyPath := range keyPaths {
		paths, err := settings.resourcePaths(keyPath.name)
		if err != nil {
			if previous == nil {
				glog.Infof("[jwt]key path %s holds no key here. err = %s\n", keyPath.name, err)
				errs = append(errs, err)
				continue
			}
			// a version this host never held stays silent: rereads are frequent
			if heldKeys := previous.keyPathKeys[keyPath]; 0 < len(heldKeys) {
				glog.Infof("[jwt]key path %s did not resolve; kept its %d held key(s). err = %s\n", keyPath.name, len(heldKeys), err)
				for _, key := range heldKeys {
					if _, ok := keys.pathKeys[byJwtKeyPath{name: key.path, pair: keyPath.pair}]; !ok {
						listKey(keyPath, key)
					}
				}
			}
			continue
		}
		for _, path := range paths {
			keyFile := byJwtKeyPath{name: path, pair: keyPath.pair}
			if _, ok := keys.pathKeys[keyFile]; ok {
				// an exact version path resolves to its file twice (as itself
				// and as a version under its parent), and two listed paths can
				// name one file
				continue
			}
			if _, ok := keys.pathFailedModifyTimes[keyFile]; ok {
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			modifyTime := info.ModTime()
			if previous != nil {
				if key, ok := previous.pathKeys[keyFile]; ok && key.modifyTime.Equal(modifyTime) {
					listKey(keyPath, key)
					continue
				}
				if failedModifyTime, ok := previous.pathFailedModifyTimes[keyFile]; ok && failedModifyTime.Equal(modifyTime) {
					keys.pathFailedModifyTimes[keyFile] = failedModifyTime
					continue
				}
			}
			// a file that cannot be read is retried by the next read
			bytes, err := os.ReadFile(path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			privateKey, keyType, err := parseByJwtPrivateKey(bytes, keyPath.pair)
			if err != nil {
				glog.Errorf("[jwt]could not load key \"%s\". err = %s\n", path, err)
				keys.pathFailedModifyTimes[keyFile] = modifyTime
				errs = append(errs, err)
				continue
			}
			logLoadedPrivateKey(keyType, path)
			key := &byJwtKey{
				path:          path,
				modifyTime:    modifyTime,
				privateKey:    privateKey,
				publicKey:     publicKey(privateKey),
				algorithm:     byJwtKeyAlgorithm(privateKey),
				webKey:        !keyPath.pair && isWebKeyPath(keyPath.name),
				firstReadTime: settings.now(),
			}
			if kid, err := jwtKid(key.publicKey); err == nil {
				key.kid = kid
			} else {
				glog.Errorf("[jwt]could not compute kid: %s\n", err)
			}
			listKey(keyPath, key)
		}
	}

	var secretSources []byJwtSecretKeySource
	if settings.secretKeys != nil {
		secretSources, err = settings.secretKeys()
		if err != nil {
			if previous != nil {
				return nil, err
			}
			errs = append(errs, err)
		}
	}
	secretKids := map[string]bool{}
	for i, source := range secretSources {
		key, err := newByJwtSecretKey(source)
		if err != nil {
			// the position and the reason, never the value
			glog.Errorf("[jwt]could not load hs512_keys[%d]. err = %s\n", i, err)
			errs = append(errs, err)
			continue
		}
		if secretKids[key.kid] {
			// listed twice: held once
			continue
		}
		secretKids[key.kid] = true
		key.firstReadTime = settings.now()
		if previous != nil {
			if heldKey := previous.kidKeys[key.kid]; heldKey != nil && heldKey.secret != nil && !heldKey.retired && heldKey.signFrom.Equal(key.signFrom) {
				key = heldKey
			}
		}
		if previous == nil || previous.kidKeys[key.kid] == nil {
			glog.Infof("[jwt]loaded hs512 key %s\n", key.kid)
		}
		keys.keys = append(keys.keys, key)
		listedKeys[key] = true
	}
	if len(keys.keys) == 0 {
		errs = append(errs, errors.New("no jwt key found"))
		return nil, errors.Join(errs...)
	}

	for _, key := range keys.keys {
		if key.kid != "" {
			if _, ok := keys.kidKeys[key.kid]; !ok {
				keys.kidKeys[key.kid] = key
			}
		}
	}
	if previous != nil {
		// a held key the vault no longer lists retires, unless a listed file
		// or secret holds the same key
		for _, key := range previous.keys {
			if listedKeys[key] {
				continue
			}
			if _, ok := keys.kidKeys[key.kid]; ok && key.kid != "" {
				continue
			}
			if !key.retired {
				retiredKey := *key
				retiredKey.retired = true
				key = &retiredKey
			}
			keys.keys = append(keys.keys, key)
			if key.kid != "" {
				keys.kidKeys[key.kid] = key
			}
		}
	}
	for _, key := range keys.keys {
		if key.secret == nil && key.algorithm != "" {
			keys.algorithmKeys[key.algorithm] = append(keys.algorithmKeys[key.algorithm], key)
		}
	}

	var previousRevokedKeys *byJwtRevokedKeys
	if previous != nil {
		previousRevokedKeys = previous.revokedKeys
	}
	keys.revokedKeys = readByJwtRevokedKeys(settings, previousRevokedKeys)
	return keys, nil
}

// Testing_AddByJwtSharedSecret makes the process keyring hold secret as a
// shared secret that signs from signFrom, as if jwt.yml listed it, and returns
// the function that restores the keys held before. For tests of the swap
// through the api; a process reads its secrets from jwt.yml.
func Testing_AddByJwtSharedSecret(secret []byte, signFrom time.Time) func() {
	keyring := defaultByJwtKeyring
	held := keyring.heldKeys()
	keyring.setKeys(held.withKeys(&byJwtKey{
		secret:    slices.Clone(secret),
		signFrom:  signFrom,
		algorithm: byJwtAlgorithmHs512,
		kid:       jwtSecretKid(secret),
	}))
	return func() {
		// a copy: setKeys stamps the set it installs
		keyring.setKeys(held.withKeys())
	}
}

// Testing_AddByJwtPair makes the process keyring hold a pair made here, as if a
// pair path of jwt.yml listed it, and returns the function that restores the
// keys held before. An admin_refused token is signed by a pair alone (§7.8), so
// a test that keeps to a secret of its own (Testing_UseByJwtSharedSecret) signs
// one with this.
func Testing_AddByJwtPair() func() {
	rsaKey, err := rsa.GenerateKey(rand.Reader, byJwtPairRsaBitCount)
	if err != nil {
		panic(err)
	}
	mlDsaKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		panic(err)
	}
	privateKey := &byJwtPairPrivateKey{rsa: rsaKey, mlDsa: mlDsaKey}
	pairPublicKey := publicKey(privateKey)
	kid, err := jwtKid(pairPublicKey)
	if err != nil {
		panic(err)
	}
	keyring := defaultByJwtKeyring
	held := keyring.heldKeys()
	keyring.setKeys(held.withKeys(&byJwtKey{
		privateKey: privateKey,
		publicKey:  pairPublicKey,
		algorithm:  byJwtKeyAlgorithm(privateKey),
		kid:        kid,
	}))
	return func() {
		// a copy: setKeys stamps the set it installs
		keyring.setKeys(held.withKeys())
	}
}

// Testing_UseByJwtSharedSecret replaces the process keyring by one that holds
// secret alone, which signs and verifies every token but an admin_refused one,
// and returns the function that restores the one before. The vault is never
// read, so a test of what follows a token's verification runs on a machine
// whose vault holds no signing key.
func Testing_UseByJwtSharedSecret(secret []byte) func() {
	settings := defaultByJwtKeyringSettings()
	settings.keyPaths = func() ([]byJwtKeyPath, error) {
		return nil, nil
	}
	settings.revokedPublicKeys = nil
	settings.secretKeys = func() ([]byJwtSecretKeySource, error) {
		return []byJwtSecretKeySource{
			{
				Secret:   base64.RawURLEncoding.EncodeToString(secret),
				SignFrom: time.Unix(0, 0).UTC().Format(time.RFC3339),
			},
		}, nil
	}
	previous := defaultByJwtKeyring
	defaultByJwtKeyring = newByJwtKeyring(settings)
	return func() {
		defaultByJwtKeyring = previous
	}
}

// Testing_UseByJwtVault makes the process read its key files from the vault
// directory vaultRoot, as if its jwt.yml listed keyPaths and nothing else, and
// returns the function that restores the process keyring. For tests of which
// keys count through a service. It replaces the keyring, so no goroutine that
// signs or verifies may run while it is called.
func Testing_UseByJwtVault(vaultRoot string, keyPaths ...string) func() {
	previous := defaultByJwtKeyring
	settings := defaultByJwtKeyringSettings()
	settings.keyPaths = func() ([]byJwtKeyPath, error) {
		paths := make([]byJwtKeyPath, 0, len(keyPaths))
		for _, keyPath := range keyPaths {
			paths = append(paths, byJwtKeyPath{name: keyPath})
		}
		return paths, nil
	}
	settings.secretKeys = nil
	settings.revokedPublicKeys = nil
	settings.resourcePaths = func(keyPath string) ([]string, error) {
		return server.ResolveResourcePaths(vaultRoot, "test", keyPath)
	}
	defaultByJwtKeyring = newByJwtKeyring(settings)
	return func() {
		defaultByJwtKeyring = previous
	}
}

// A copy of the set that also holds addedKeys, listed after its own.
func (self *byJwtKeys) withKeys(addedKeys ...*byJwtKey) *byJwtKeys {
	keys := &byJwtKeys{
		keys:                  append(slices.Clone(self.keys), addedKeys...),
		kidKeys:               maps.Clone(self.kidKeys),
		algorithmKeys:         maps.Clone(self.algorithmKeys),
		pathKeys:              self.pathKeys,
		pathFailedModifyTimes: self.pathFailedModifyTimes,
		keyPathKeys:           self.keyPathKeys,
		revokedKeys:           self.revokedKeys,
	}
	for _, key := range addedKeys {
		if _, ok := keys.kidKeys[key.kid]; !ok && key.kid != "" {
			keys.kidKeys[key.kid] = key
		}
		if key.secret == nil && key.algorithm != "" {
			keys.algorithmKeys[key.algorithm] = append(slices.Clone(keys.algorithmKeys[key.algorithm]), key)
		}
	}
	return keys
}

// A pair is read only from its own path. A legacy path uses the first PEM
// block, which can be followed by certificates or other legacy material.
func parseByJwtPrivateKey(keyPem []byte, pair bool) (crypto.PrivateKey, string, error) {
	if pair {
		key, err := parseByJwtPairPrivateKey(keyPem)
		if err != nil {
			return nil, "", err
		}
		return key, "pair", nil
	}
	block, _ := pem.Decode(keyPem)
	if block == nil {
		return nil, "", errors.New("no pem block")
	}
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return key, "ec", nil
	}
	keyErrs := []error{}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		return key, "pkcs8", nil
	} else {
		keyErrs = append(keyErrs, err)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, "pkcs1", nil
	} else {
		keyErrs = append(keyErrs, err)
	}
	return nil, "", errors.Join(keyErrs...)
}

// The pair alg (§7.8): an RSA-PSS SHA-256 signature, then an ML-DSA-65
// signature, each over the JWS signing input. The verifier needs both.
const byJwtAlgPair = sidecar.TokenPairAlg

const (
	byJwtPairRsaBitCount = 3072
	byJwtPairKidPrefix   = "pair-"
)

// A pair's private keys: RSA-3072 and ML-DSA-65.
type byJwtPairPrivateKey struct {
	rsa   *rsa.PrivateKey
	mlDsa *mldsa.PrivateKey
}

// A pair's public keys.
type byJwtPairPublicKey struct {
	rsa   *rsa.PublicKey
	mlDsa *mldsa.PublicKey
}

func (self *byJwtPairPrivateKey) Public() crypto.PublicKey {
	return &byJwtPairPublicKey{rsa: &self.rsa.PublicKey, mlDsa: self.mlDsa.PublicKey()}
}

func (self *byJwtPairPublicKey) Equal(other crypto.PublicKey) bool {
	o, ok := other.(*byJwtPairPublicKey)
	return ok && self.rsa.Equal(o.rsa) && self.mlDsa.Equal(o.mlDsa)
}

// The pair's kid: "pair-" and the base64url sha256 of the RSA key's PKIX DER
// followed by the ML-DSA-65 public key's encoding.
func (self *byJwtPairPublicKey) kid() (string, error) {
	der, err := x509.MarshalPKIXPublicKey(self.rsa)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(der, self.mlDsa.Bytes()...))
	return byJwtPairKidPrefix + base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// Exactly two PKCS #8 blocks, an RSA-3072 key with exponent 65537 then an ML-DSA-65 key.
func parseByJwtPairPrivateKey(keyPem []byte) (*byJwtPairPrivateKey, error) {
	rsaBlock, rest := pem.Decode(keyPem)
	mlDsaBlock, rest := pem.Decode(rest)
	if rsaBlock == nil || mlDsaBlock == nil || rsaBlock.Type != "PRIVATE KEY" ||
		mlDsaBlock.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("a pair requires exactly two PRIVATE KEY PEM blocks")
	}
	parsedRsa, err := x509.ParsePKCS8PrivateKey(rsaBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("the pair's first block: %w", err)
	}
	rsaKey, ok := parsedRsa.(*rsa.PrivateKey)
	if !ok || rsaKey.N.BitLen() != byJwtPairRsaBitCount || rsaKey.E != 65537 {
		return nil, fmt.Errorf("the pair's first block is not an RSA-%d key", byJwtPairRsaBitCount)
	}
	parsedMlDsa, err := x509.ParsePKCS8PrivateKey(mlDsaBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("the pair's second block: %w", err)
	}
	mlDsaKey, ok := parsedMlDsa.(*mldsa.PrivateKey)
	if !ok || mlDsaKey.PublicKey().Parameters() != mldsa.MLDSA65() {
		return nil, errors.New("the pair's second block is not an ML-DSA-65 key")
	}
	return &byJwtPairPrivateKey{rsa: rsaKey, mlDsa: mlDsaKey}, nil
}

// The pair's JWS method. It signs with a *byJwtPairPrivateKey and verifies
// with a *byJwtPairPublicKey, both halves required. Registered under the alg
// so a holder's unverified read of a pair token decodes in a process that
// does not import oauth, whose own method for the same alg (oauth/keys.go)
// replaces it where it does; session verifies pair tokens itself
// (verifyByJwtPair), never through the registry.
type byJwtSigningMethodPair struct{}

var byJwtPairMethod = &byJwtSigningMethodPair{}

func init() {
	gojwt.RegisterSigningMethod(byJwtAlgPair, func() gojwt.SigningMethod {
		return byJwtPairMethod
	})
}

func (self *byJwtSigningMethodPair) Alg() string {
	return byJwtAlgPair
}

func (self *byJwtSigningMethodPair) Sign(signingString string, key any) ([]byte, error) {
	pairKey, ok := key.(*byJwtPairPrivateKey)
	if !ok || pairKey == nil {
		return nil, gojwt.ErrInvalidKeyType
	}
	return sidecar.SignTokenPair(&sidecar.TokenPairPrivateKey{Rsa: pairKey.rsa, MlDsa: pairKey.mlDsa}, []byte(signingString))
}

// Both halves must verify, and the signature must be the two exactly.
func (self *byJwtSigningMethodPair) Verify(signingString string, sig []byte, key any) error {
	publicKey, ok := key.(*byJwtPairPublicKey)
	if !ok || publicKey == nil {
		return gojwt.ErrInvalidKeyType
	}
	if err := sidecar.VerifyTokenPair(&sidecar.TokenPairPublicKey{Rsa: publicKey.rsa, MlDsa: publicKey.mlDsa}, []byte(signingString), sig); err != nil {
		return gojwt.ErrSignatureInvalid
	}
	return nil
}
