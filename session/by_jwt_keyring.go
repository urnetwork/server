// The by jwt keyring: the private keys the vault's jwt.yml lists under
// `tls_key_paths` and `pair_key_paths`, as this process has read them.
//
// Verification accepts every key the keyring holds. The vault is read at first
// use, and read again when a token names a kid the keyring does not hold, or
// names none and no held key verifies it, at most once per reread interval. A
// key version the vault gains while the process runs (a certificate rotation
// adds a version under a tls key path) therefore verifies without a restart.
// Before rereads, a process verified with only the keys it read at first use:
// on 2026-10-12 a certificate rotation reached the vault, the api restarted and
// signed with the new version, and every connect process started before the
// rotation refused those tokens until it was restarted. A token whose kid the
// keyring holds causes no reread: a kid names the exact key, so a signature
// that fails it is a forgery, not a rotation.
//
// Keys are only added while the process runs. A key the vault no longer lists
// keeps verifying until restart and no longer signs.
//
// The keyring remembers the claims of the tokens it verified
// (by_jwt_verified_cache.go). Installing a key set that no longer holds a key
// the previous set held raises the removal generation, which ends every
// remembered verification at once; gaining keys ends none.
//
// Signing uses the newest key version that has settled: its key file was
// modified at least the signing delay ago. A new version directory keeps the
// modification time it had in the vault checkout through the vault push, so
// every host dates the version alike, by when it was written to the vault
// (a push that rewrites a file in place dates it by the push). The delay lets
// the push reach every host, whose verifiers then reread, before any host signs
// with the version. When no held key has settled, the newest signs, as it
// always did. Ecdsa keys sign in preference to rsa keys.
//
// A file under pair_key_paths contains two PKCS #8 "PRIVATE KEY" PEM blocks,
// an RSA-3072 key then an ML-DSA-65 key (§7.8; owner decision 821). These paths
// keep their keys separate from tls_key_paths and auth.yml's OAuth key sets.
// A pair signs only the tokens of a client minted admin_refused, as alg
// PS256+ML-DSA-65 with both signatures (by_jwt.go's signWithKeyring), and
// verifies only that alg; the single keys sign and verify every other token,
// as before, until the other apps' releases carry the longer form. The newest
// settled pair signs, else the newest pair, with the same signing delay.
//
// Safe for concurrent use.
package session

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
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

// A configured vault path or a version it resolves to, with its expected key kind.
type byJwtKeyPath struct {
	name string
	pair bool
}

type byJwtKeyringSettings struct {
	// the vault key paths (jwt.yml `tls_key_paths` and `pair_key_paths`)
	keyPaths func() ([]byJwtKeyPath, error)
	// the vault files of a key path, newest version first
	resourcePaths  func(keyPath string) ([]string, error)
	now            func() time.Time
	rereadInterval time.Duration
	signingDelay   time.Duration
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
			singlePaths := resource.StringList("tls_key_paths")
			if len(singlePaths) == 0 {
				return nil, errors.New("jwt.yml lists no tls_key_paths")
			}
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
		resourcePaths:              server.Vault.ResourcePaths,
		now:                        time.Now,
		rereadInterval:             byJwtKeyRereadInterval,
		signingDelay:               byJwtKeySigningDelay,
		verifiedCacheMaxEntryCount: 64 * 1024,
		verifiedCacheMaxEntryAge:   10 * time.Minute,
		verifiedCacheShardCount:    16,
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

	// the verified tokens' claims; nil when the settings remember none
	verifiedCache *byJwtVerifiedCache
}

func newByJwtKeyring(settings *byJwtKeyringSettings) *byJwtKeyring {
	return &byJwtKeyring{
		settings:      settings,
		verifiedCache: newByJwtVerifiedCache(settings),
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
	self.setKeys(keys)
	return keys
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
// that cannot resolve a key path, or finds no key, keeps the held keys.
func (self *byJwtKeyring) reread(seenKeys *byJwtKeys) bool {
	self.readLock.Lock()
	defer self.readLock.Unlock()

	keys := self.loadedKeys()
	now := self.settings.now()
	if self.rereadTime.IsZero() || !now.Before(self.rereadTime.Add(self.settings.rereadInterval)) {
		self.rereadTime = now
		readKeys, err := readByJwtKeys(self.settings, keys)
		if err != nil {
			glog.Infof("[jwt]reread kept the held keys. err = %s\n", err)
		} else {
			gainedCount := 0
			for kid := range readKeys.kidPublicKeys {
				if _, ok := keys.kidPublicKeys[kid]; !ok {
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
	for kid := range keys.kidPublicKeys {
		if _, ok := seenKeys.kidPublicKeys[kid]; !ok {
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

// One key file as read.
type byJwtKey struct {
	path       string
	modifyTime time.Time
	privateKey crypto.PrivateKey
	publicKey  crypto.PublicKey
	// empty when the public key cannot be encoded
	kid string
	// the vault no longer lists it: it verifies and does not sign
	retired bool
}

// An immutable view of the keyring.
type byJwtKeys struct {
	// the listed keys in vault order (jwt.yml path order, each path's versions
	// newest first), then the retired keys
	keys             []*byJwtKey
	kidPublicKeys    map[string]crypto.PublicKey
	verificationKeys []gojwt.VerificationKey
	// the pairs' public keys, in the order of keys; a pair is in neither
	// verificationKeys nor any single-key method's reach
	pairVerificationKeys []*byJwtPairPublicKey
	// the listed key of each file, and the modification time of each file that
	// did not parse, so a reread reads only new and rewritten files
	pathKeys              map[byJwtKeyPath]*byJwtKey
	pathFailedModifyTimes map[byJwtKeyPath]time.Time
	// raised whenever an installed set drops a key the set before it verified
	// with (`byJwtKeyring.setKeys`); a verification remembered under an older
	// generation no longer answers
	removalGeneration uint64
}

// Whether the set verifies with key's public key.
func (self *byJwtKeys) verifiesWith(key *byJwtKey) bool {
	if key.kid != "" {
		_, ok := self.kidPublicKeys[key.kid]
		return ok
	}
	// a key whose kid could not be computed is matched by its public key
	for _, heldKey := range self.keys {
		if equal, ok := heldKey.publicKey.(interface{ Equal(crypto.PublicKey) bool }); ok && equal.Equal(key.publicKey) {
			return true
		}
	}
	return false
}

// The key that signs at now: the newest settled ecdsa key, else the newest
// settled rsa key; with none settled, the newest ecdsa key, else the newest rsa
// key. Retired keys never sign. Nil when no listed key can sign.
func (self *byJwtKeys) signingKey(now time.Time, signingDelay time.Duration) *byJwtKey {
	settleTime := now.Add(-signingDelay)
	var settledEcdsaKey, settledRsaKey, newestEcdsaKey, newestRsaKey *byJwtKey
	for _, key := range self.keys {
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

// The single private keys in order, the signing key first. With no signing
// key, in order. Pairs are left out.
func (self *byJwtKeys) privateKeysSigningFirst(signingKey *byJwtKey) []crypto.PrivateKey {
	privateKeys := []crypto.PrivateKey{}
	if signingKey != nil {
		privateKeys = append(privateKeys, signingKey.privateKey)
	}
	for _, key := range self.keys {
		if _, ok := key.privateKey.(*byJwtPairPrivateKey); ok {
			continue
		}
		if key != signingKey {
			privateKeys = append(privateKeys, key.privateKey)
		}
	}
	return privateKeys
}

// Reads the keys the vault lists, reusing every file that previous holds and
// that was not modified since. Every listed file is read, and one that cannot
// be read or parsed is skipped. The first read (previous nil) skips a key
// path that cannot be resolved; a reread fails instead, so a path that failed
// to resolve does not retire its keys. Fails when no key is listed.
func readByJwtKeys(settings *byJwtKeyringSettings, previous *byJwtKeys) (*byJwtKeys, error) {
	keyPaths, err := settings.keyPaths()
	if err != nil {
		return nil, err
	}
	if previous == nil {
		glog.Infof("[jwt]configured %d key path(s)", len(keyPaths))
	}

	keys := &byJwtKeys{
		kidPublicKeys:         map[string]crypto.PublicKey{},
		pathKeys:              map[byJwtKeyPath]*byJwtKey{},
		pathFailedModifyTimes: map[byJwtKeyPath]time.Time{},
	}
	listedKeys := map[*byJwtKey]bool{}
	errs := []error{}
	for _, keyPath := range keyPaths {
		paths, err := settings.resourcePaths(keyPath.name)
		if err != nil {
			if previous != nil {
				return nil, err
			}
			errs = append(errs, err)
			continue
		}
		for _, path := range paths {
			keyFile := byJwtKeyPath{name: path, pair: keyPath.pair}
			info, err := os.Stat(path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			modifyTime := info.ModTime()
			if previous != nil {
				if key, ok := previous.pathKeys[keyFile]; ok && key.modifyTime.Equal(modifyTime) {
					keys.keys = append(keys.keys, key)
					keys.pathKeys[keyFile] = key
					listedKeys[key] = true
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
				path:       path,
				modifyTime: modifyTime,
				privateKey: privateKey,
				publicKey:  publicKey(privateKey),
			}
			if kid, err := jwtKid(key.publicKey); err == nil {
				key.kid = kid
			} else {
				glog.Errorf("[jwt]could not compute kid: %s\n", err)
			}
			keys.keys = append(keys.keys, key)
			keys.pathKeys[keyFile] = key
			listedKeys[key] = true
		}
	}
	if len(keys.keys) == 0 {
		errs = append(errs, errors.New("no jwt key found"))
		return nil, errors.Join(errs...)
	}

	for _, key := range keys.keys {
		if key.kid != "" {
			if _, ok := keys.kidPublicKeys[key.kid]; !ok {
				keys.kidPublicKeys[key.kid] = key.publicKey
			}
		}
	}
	if previous != nil {
		// a held key the vault no longer lists retires, unless a listed file
		// holds the same key
		for _, key := range previous.keys {
			if listedKeys[key] {
				continue
			}
			if _, ok := keys.kidPublicKeys[key.kid]; ok && key.kid != "" {
				continue
			}
			if !key.retired {
				retiredKey := *key
				retiredKey.retired = true
				key = &retiredKey
			}
			keys.keys = append(keys.keys, key)
			if key.kid != "" {
				keys.kidPublicKeys[key.kid] = key.publicKey
			}
		}
	}
	for _, key := range keys.keys {
		if pairPublicKey, ok := key.publicKey.(*byJwtPairPublicKey); ok {
			keys.pairVerificationKeys = append(keys.pairVerificationKeys, pairPublicKey)
			continue
		}
		keys.verificationKeys = append(keys.verificationKeys, key.publicKey)
	}
	return keys, nil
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
