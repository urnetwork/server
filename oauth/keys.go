package oauth

// Signer key loading and the published jwks.
//
// Keys are listed newest first in vault auth.yml. The first of a set signs that
// set's new tokens; every listed key of the set verifies, so tokens signed before
// a rotation keep working until they expire. Because access tokens live an hour,
// a rotated key can be dropped from the list the day after it is replaced.
//
// §7.8 keeps five disjoint sets, named by the kid's prefix: today's mcp access
// and id tokens (no prefix), admin tokens (adm-), service tokens and the rev/
// objects (svc-), edge login's id tokens (id-), and the visitors' charge grants
// (chg-; owner decision 812). A key belongs to the set its kid names, and a
// token verifies only under the set its type expects, so a key of one set
// verifies nothing another set signs.
//
// Each kid names a pair (owner decision 821's answer 3; D-TEAM-43): an RSA-3072
// key and an ML-DSA-65 key. A token is a compact JWS whose protected alg is
// PS256+ML-DSA-65 and whose signature is the RSA-PSS signature (384 bytes)
// followed by the ML-DSA-65 one (3,309 bytes), both over the JWS signing input;
// a verifier takes that alg alone and needs both. An id token for a relying
// party outside URnetwork (the mcp set's) is RS256 by its kid's RSA key alone,
// which is what a standard library checks. The pair's file holds both keys as
// two PKCS #8 "PRIVATE KEY" pem blocks, RSA first, as `warpctl oauth keygen`
// writes it.
//
// The old ES256 form stays readable for what sidecar's own readers still check
// in it until sig-token-verify converts them and deletes it: the chg- set's
// grants (sidecar.SignTlsChargeGrant) and the svc- set's rev/ objects, whose
// reader holds them to 2 KiB (sidecar.RevocationObjectMaxByteCount). An ES256
// key signs and verifies nothing else, and a pair signs neither of those, so no
// statement is checked in two forms.
//
// The kid is the set's prefix and a thumbprint of the public key, so it is
// derived from the key rather than assigned: rfc 7638's for an ES256 key, and
// for a pair SignerPairKid's. `warpctl oauth keygen` writes the key file under
// that name and `warpctl oauth promote` inserts the matching auth.yml entry,
// which keeps the three in agreement; `--set` names the set.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
)

const (
	// the old form, for the chg- set's grants and the svc- set's rev/ objects
	// alone until sig-token-verify
	signerAlgEs256 = "ES256"
	// every token of a pair (§7.8)
	SignerAlgPair = "PS256+ML-DSA-65"
	// an mcp id token, for a relying party outside URnetwork: the pair's RSA key
	// alone
	signerAlgRs256 = "RS256"
	// the jwk alg of a pair's ML-DSA-65 key (draft-ietf-cose-dilithium)
	signerAlgMlDsa65 = "ML-DSA-65"
)

const (
	// the pair's RSA modulus
	SignerRsaBitCount = 3072
	// an RSA-3072 PSS signature
	SignerRsaSignatureByteCount = SignerRsaBitCount / 8
	// an ML-DSA-65 signature (FIPS 204)
	SignerMlDsaSignatureByteCount = 3309
	// an ML-DSA-65 public key (FIPS 204)
	SignerMlDsaPublicKeyByteCount = 1952
	// a pair's JWS signature: the RSA one, then the ML-DSA one
	SignerPairSignatureByteCount = SignerRsaSignatureByteCount + SignerMlDsaSignatureByteCount
)

// One of §7.8's disjoint key sets, named by its kids' prefix.
type SignerKeySet string

const (
	// today's mcp access tokens and their openid connect id tokens: kids with no
	// set prefix
	SignerKeySetMcp SignerKeySet = ""
	// admin tokens, aud api, for ur admin and the console (§7.8)
	SignerKeySetAdmin SignerKeySet = "adm"
	// service tokens, aud evs, gkm, dns, certs, mail or sockets, and the rev/ objects
	SignerKeySetService SignerKeySet = "svc"
	// edge login's id tokens, every audience that signs visitors in (§7.8's edge
	// login)
	SignerKeySetId SignerKeySet = "id"
	// the visitors' charge grants (charge_grant.go; owner decision 812), which
	// tlsedge verifies with the public keys of oauth-jwks-chg.json
	SignerKeySetCharge SignerKeySet = "chg"
)

// The sets with a prefix, which `warpctl oauth --set` names.
var prefixedSignerKeySets = []SignerKeySet{SignerKeySetAdmin, SignerKeySetService, SignerKeySetId, SignerKeySetCharge}

// The prefix a kid of this set starts with, "" for the mcp set.
func (self SignerKeySet) KidPrefix() string {
	if self == SignerKeySetMcp {
		return ""
	}
	return string(self) + "-"
}

// The alg the set's tokens are signed in: a pair's, but for the chg- set,
// whose grants sidecar's format still signs ES256 until sig-token-verify.
func (self SignerKeySet) TokenAlg() string {
	if self == SignerKeySetCharge {
		return signerAlgEs256
	}
	return SignerAlgPair
}

// Whether a key of alg may be listed in the set: the set's token alg, and ES256
// in the svc- set for its rev/ objects until sig-token-verify.
func (self SignerKeySet) allowsAlg(alg string) bool {
	return alg == self.TokenAlg() || self == SignerKeySetService && alg == signerAlgEs256
}

// The set a kid names: the one whose prefix it starts with, else the mcp set.
func SignerKeySetOfKid(kid string) SignerKeySet {
	for _, set := range prefixedSignerKeySets {
		if strings.HasPrefix(kid, set.KidPrefix()) {
			return set
		}
	}
	return SignerKeySetMcp
}

// A signer key: a pair (Alg SignerAlgPair, RsaKey and MlDsaKey) or an old ES256
// key (PrivateKey).
type SignerKey struct {
	Kid string
	Alg string
	Set SignerKeySet
	// ES256 alone
	PrivateKey *ecdsa.PrivateKey
	// a pair alone
	RsaKey   *rsa.PrivateKey
	MlDsaKey *mldsa.PrivateKey
}

// The public half of a pair, as a verifier holds it.
type SignerPublicKey struct {
	Kid   string
	Rsa   *rsa.PublicKey
	MlDsa *mldsa.PublicKey
}

// The public half of a pair key; nil for an ES256 key.
func (self *SignerKey) PairPublicKey() *SignerPublicKey {
	if self.Alg != SignerAlgPair || self.RsaKey == nil || self.MlDsaKey == nil {
		return nil
	}
	return &SignerPublicKey{Kid: self.Kid, Rsa: &self.RsaKey.PublicKey, MlDsa: self.MlDsaKey.PublicKey()}
}

// The key's form and set agree, and its kid is its set's prefix and its
// thumbprint.
func (self *SignerKey) validate() error {
	if SignerKeySetOfKid(self.Kid) != self.Set {
		return fmt.Errorf("oauth signer key %s is not of the %q set", self.Kid, self.Set)
	}
	if !self.Set.allowsAlg(self.Alg) {
		return fmt.Errorf("oauth signer key %s: the %q set takes no %s key", self.Kid, self.Set, self.Alg)
	}
	thumbprint, err := self.thumbprint()
	if err != nil {
		return fmt.Errorf("oauth signer key %s: %w", self.Kid, err)
	}
	if kid := self.Set.KidPrefix() + thumbprint; kid != self.Kid {
		return fmt.Errorf("oauth signer key %s: the key has thumbprint %s, so its kid is %s", self.Kid, thumbprint, kid)
	}
	return nil
}

func (self *SignerKey) thumbprint() (string, error) {
	switch self.Alg {
	case signerAlgEs256:
		if self.PrivateKey == nil || self.RsaKey != nil || self.MlDsaKey != nil {
			return "", errors.New("an ES256 key holds one P-256 key")
		}
		return SignerKid(&self.PrivateKey.PublicKey)
	case SignerAlgPair:
		if self.PrivateKey != nil || self.RsaKey == nil || self.MlDsaKey == nil {
			return "", errors.New("a pair holds an RSA and an ML-DSA-65 key")
		}
		return SignerPairKid(&self.RsaKey.PublicKey, self.MlDsaKey.PublicKey())
	default:
		return "", fmt.Errorf("unsupported alg %s", self.Alg)
	}
}

// The keys of every set, newest first. Tests install their own
// (Testing_SetSignerKeys).
var signerKeysOverride atomic.Pointer[[]*SignerKey]

// Newest first, every set. The first of a set signs that set.
func signerKeys() []*SignerKey {
	if keys := signerKeysOverride.Load(); keys != nil {
		return *keys
	}
	return configSignerKeys()
}

// The keys auth.yml lists, read once.
var configSignerKeys = sync.OnceValue(func() []*SignerKey {
	keys := []*SignerKey{}

	for _, keyConfig := range vaultConfig().SignerKeys {
		path, err := server.Vault.ResourcePath(keyConfig.Path)
		if err != nil {
			panic(fmt.Errorf("oauth signer key %s: %w", keyConfig.Kid, err))
		}

		keyPem, err := os.ReadFile(path)
		if err != nil {
			panic(fmt.Errorf("oauth signer key %s: %w", keyConfig.Kid, err))
		}

		key, err := parseSignerKey(keyConfig, keyPem)
		if err != nil {
			panic(err)
		}
		keys = append(keys, key)
	}

	if err := validateSignerKeySets(keys); err != nil {
		panic(err)
	}
	return keys
})

// The key of an auth.yml entry from its file. The kid must be the set's prefix
// and the thumbprint of the key: a mismatch means the config and the file have
// drifted, which would publish a jwks that cannot verify the tokens actually
// being signed.
func parseSignerKey(keyConfig *signerKeyConfig, keyPem []byte) (*SignerKey, error) {
	key := &SignerKey{
		Kid: keyConfig.Kid,
		Alg: keyConfig.Alg,
		Set: SignerKeySetOfKid(keyConfig.Kid),
	}
	refuse := func(format string, a ...any) (*SignerKey, error) {
		return nil, fmt.Errorf("oauth signer key %s: %s", keyConfig.Kid, fmt.Sprintf(format, a...))
	}

	blocks := []*pem.Block{}
	for rest := keyPem; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		blocks = append(blocks, block)
	}

	switch keyConfig.Alg {
	case signerAlgEs256:
		if len(blocks) != 1 {
			return refuse("not one pem block")
		}
		if parsed, err := x509.ParsePKCS8PrivateKey(blocks[0].Bytes); err == nil {
			ecKey, ok := parsed.(*ecdsa.PrivateKey)
			if !ok {
				return refuse("not an ec key")
			}
			key.PrivateKey = ecKey
		} else if ecKey, err := x509.ParseECPrivateKey(blocks[0].Bytes); err == nil {
			key.PrivateKey = ecKey
		} else {
			return refuse("could not parse")
		}
	case SignerAlgPair:
		if len(blocks) != 2 || blocks[0].Type != "PRIVATE KEY" || blocks[1].Type != "PRIVATE KEY" {
			return refuse("not two PRIVATE KEY pem blocks")
		}
		parsedRsa, err := x509.ParsePKCS8PrivateKey(blocks[0].Bytes)
		if err != nil {
			return refuse("the first block does not parse")
		}
		rsaKey, ok := parsedRsa.(*rsa.PrivateKey)
		if !ok || rsaKey.N.BitLen() != SignerRsaBitCount || rsaKey.E != 65537 {
			return refuse("the first block is not an RSA-%d key", SignerRsaBitCount)
		}
		parsedMlDsa, err := x509.ParsePKCS8PrivateKey(blocks[1].Bytes)
		if err != nil {
			return refuse("the second block does not parse")
		}
		mlDsaKey, ok := parsedMlDsa.(*mldsa.PrivateKey)
		if !ok || mlDsaKey.PublicKey().Parameters() != mldsa.MLDSA65() {
			return refuse("the second block is not an ML-DSA-65 key")
		}
		key.RsaKey = rsaKey
		key.MlDsaKey = mlDsaKey
	default:
		return refuse("unsupported alg %s", keyConfig.Alg)
	}

	if err := key.validate(); err != nil {
		return nil, fmt.Errorf("%w (the file %s)", err, keyConfig.Path)
	}
	return key, nil
}

// Checks that a verified key thumbprint belongs to only one set, even if it has several prefixed kids.
func validateSignerKeySets(keys []*SignerKey) error {
	thumbprintSets := map[string]SignerKeySet{}
	for _, key := range keys {
		thumbprint := strings.TrimPrefix(key.Kid, key.Set.KidPrefix())
		if previousSet, found := thumbprintSets[thumbprint]; found && previousSet != key.Set {
			return fmt.Errorf("oauth signer key material is shared by the %q and %q sets", previousSet, key.Set)
		}
		thumbprintSets[thumbprint] = key.Set
	}
	return nil
}

// The keys of one set, newest first, every alg.
func signerKeysOf(set SignerKeySet) []*SignerKey {
	keys := []*SignerKey{}
	for _, key := range signerKeys() {
		if key.Set == set {
			keys = append(keys, key)
		}
	}
	return keys
}

// The keys of one set and alg, newest first.
func signerKeysOfAlg(set SignerKeySet, alg string) []*SignerKey {
	keys := []*SignerKey{}
	for _, key := range signerKeysOf(set) {
		if key.Alg == alg {
			keys = append(keys, key)
		}
	}
	return keys
}

// The key new mcp access and id tokens are signed with.
func SigningKey() *SignerKey {
	return signerKeysOfAlg(SignerKeySetMcp, SignerAlgPair)[0]
}

// The key new tokens of the set are signed with, in the set's TokenAlg, or an
// error when auth.yml lists none, so nothing of that set is minted.
func SigningKeyOf(set SignerKeySet) (*SignerKey, error) {
	return signingKeyOfAlg(set, set.TokenAlg())
}

func signingKeyOfAlg(set SignerKeySet, alg string) (*SignerKey, error) {
	keys := signerKeysOfAlg(set, alg)
	if len(keys) == 0 {
		return nil, fmt.Errorf("auth.yml lists no %q signer key of %s; run `warpctl oauth keygen --set=%s`", set, alg, set)
	}
	return keys[0], nil
}

// Every key an mcp access or id token may have been signed with, for
// verification and the jwks.
func VerificationKeys() []*SignerKey {
	return signerKeysOfAlg(SignerKeySetMcp, SignerAlgPair)
}

// The mcp set's key of kid, or nil: a kid of another set is none of its.
func VerificationKey(kid string) *SignerKey {
	return verificationKeyOf(SignerKeySetMcp, kid)
}

// The set's key of kid in the set's TokenAlg, or nil.
func verificationKeyOf(set SignerKeySet, kid string) *SignerKey {
	return verificationKeyOfAlg(set, set.TokenAlg(), kid)
}

func verificationKeyOfAlg(set SignerKeySet, alg string, kid string) *SignerKey {
	if SignerKeySetOfKid(kid) != set {
		return nil
	}
	for _, key := range signerKeysOfAlg(set, alg) {
		if key.Kid == kid {
			return key
		}
	}
	return nil
}

// The set's pair public key of kid, for a pair verifier's key function, or an
// error naming why there is none.
func pairVerificationKey(set SignerKeySet, token *gojwt.Token) (*SignerPublicKey, error) {
	kid, ok := token.Header["kid"].(string)
	if !ok {
		return nil, errors.New("no kid")
	}
	key := verificationKeyOfAlg(set, SignerAlgPair, kid)
	if key == nil {
		return nil, fmt.Errorf("no %q key %s", set, kid)
	}
	return key.PairPublicKey(), nil
}

// Installs keys, newest first, in place of auth.yml's until the returned pop.
// Each must be a key its set takes, under its thumbprint's kid.
func Testing_SetSignerKeys(keys ...*SignerKey) func() {
	for _, key := range keys {
		if err := key.validate(); err != nil {
			panic(err)
		}
	}
	previous := signerKeysOverride.Load()
	signerKeysOverride.Store(&keys)
	return func() {
		signerKeysOverride.Store(previous)
	}
}

// Test RSA-3072 keys, made once each and handed out in turn: making one takes
// a large part of a second, and a test needs a few distinct ones at a time.
var testingRsaKeys [16]func() *rsa.PrivateKey
var testingRsaKeyNext atomic.Uint32

func init() {
	for i := range testingRsaKeys {
		testingRsaKeys[i] = sync.OnceValue(func() *rsa.PrivateKey {
			key, err := rsa.GenerateKey(rand.Reader, SignerRsaBitCount)
			if err != nil {
				panic(err)
			}
			return key
		})
	}
}

// A test pair of the set, under its thumbprint's kid. Its RSA half is one of
// sixteen the process makes once and hands out in turn, so sixteen in a row are
// distinct; its ML-DSA-65 half is always new.
func Testing_NewSignerKeyPair(set SignerKeySet) *SignerKey {
	rsaKey := testingRsaKeys[int(testingRsaKeyNext.Add(1))%len(testingRsaKeys)]()
	mlDsaKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		panic(err)
	}
	return Testing_SignerKeyPairOf(set, rsaKey, mlDsaKey)
}

// The pair of these keys in the set, under its thumbprint's kid.
func Testing_SignerKeyPairOf(set SignerKeySet, rsaKey *rsa.PrivateKey, mlDsaKey *mldsa.PrivateKey) *SignerKey {
	thumbprint, err := SignerPairKid(&rsaKey.PublicKey, mlDsaKey.PublicKey())
	if err != nil {
		panic(err)
	}
	return &SignerKey{Kid: set.KidPrefix() + thumbprint, Alg: SignerAlgPair, Set: set, RsaKey: rsaKey, MlDsaKey: mlDsaKey}
}

// A test ES256 key of the set, under its thumbprint's kid: the chg- set's, or
// the svc- set's for rev/ objects.
func Testing_NewSignerKeyEs256(set SignerKeySet) *SignerKey {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	thumbprint, err := SignerKid(&privateKey.PublicKey)
	if err != nil {
		panic(err)
	}
	return &SignerKey{Kid: set.KidPrefix() + thumbprint, Alg: signerAlgEs256, Set: set, PrivateKey: privateKey}
}

// The JWS method of a pair (§7.8): RSA-PSS with SHA-256 (PS256) and ML-DSA-65,
// each over the signing input, the signature the two joined. It signs with a
// pair *SignerKey and verifies with a *SignerPublicKey, and both must pass.
type signingMethodPair struct{}

var SigningMethodPair gojwt.SigningMethod = &signingMethodPair{}

func init() {
	gojwt.RegisterSigningMethod(SignerAlgPair, func() gojwt.SigningMethod {
		return SigningMethodPair
	})
}

func (self *signingMethodPair) Alg() string {
	return SignerAlgPair
}

func (self *signingMethodPair) Sign(signingString string, key any) ([]byte, error) {
	signerKey, ok := key.(*SignerKey)
	if !ok || signerKey.PairPublicKey() == nil {
		return nil, gojwt.ErrInvalidKeyType
	}
	rsaSignature, err := gojwt.SigningMethodPS256.Sign(signingString, signerKey.RsaKey)
	if err != nil {
		return nil, err
	}
	mlDsaSignature, err := signerKey.MlDsaKey.Sign(nil, []byte(signingString), nil)
	if err != nil {
		return nil, err
	}
	if len(rsaSignature) != SignerRsaSignatureByteCount || len(mlDsaSignature) != SignerMlDsaSignatureByteCount {
		return nil, errors.New("a signature of the wrong length")
	}
	return append(rsaSignature, mlDsaSignature...), nil
}

// Both halves must verify; the length must be the two exactly.
func (self *signingMethodPair) Verify(signingString string, sig []byte, key any) error {
	publicKey, ok := key.(*SignerPublicKey)
	if !ok || publicKey == nil || publicKey.Rsa == nil || publicKey.MlDsa == nil {
		return gojwt.ErrInvalidKeyType
	}
	if len(sig) != SignerPairSignatureByteCount {
		return gojwt.ErrSignatureInvalid
	}
	rsaErr := gojwt.SigningMethodPS256.Verify(signingString, sig[:SignerRsaSignatureByteCount], publicKey.Rsa)
	mlDsaErr := mldsa.Verify(publicKey.MlDsa, []byte(signingString), sig[SignerRsaSignatureByteCount:], nil)
	if rsaErr != nil || mlDsaErr != nil {
		return gojwt.ErrSignatureInvalid
	}
	return nil
}

type Jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv,omitempty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	// an EC key's point
	X string `json:"x,omitempty"`
	Y string `json:"y,omitempty"`
	// an RSA key's modulus and exponent
	N string `json:"n,omitempty"`
	E string `json:"e,omitempty"`
	// a pair's ML-DSA-65 public key, as draft-ietf-cose-dilithium's AKP key
	// names it
	Pub string `json:"pub,omitempty"`
}

type JwkSet struct {
	Keys []*Jwk `json:"keys"`
}

// The public half of every mcp signer key, for the jwks endpoint: the RSA key
// alone, RS256, which is what a relying party outside URnetwork checks an id
// token with.
func Jwks() *JwkSet {
	jwks := &JwkSet{Keys: []*Jwk{}}
	for _, key := range VerificationKeys() {
		jwk := newRsaJwk(key.Kid, signerAlgRs256, &key.RsaKey.PublicKey)
		jwks.Keys = append(jwks.Keys, jwk)
	}
	return jwks
}

// The public half of every key of the set, newest first: what a verifier of
// that set's tokens holds. A pair is one jwk: its RSA key, alg
// PS256+ML-DSA-65, with its ML-DSA-65 key beside it in pub.
func PublicJwks(set SignerKeySet) *JwkSet {
	jwks := &JwkSet{Keys: []*Jwk{}}

	for _, key := range signerKeysOf(set) {
		switch key.Alg {
		case SignerAlgPair:
			jwks.Keys = append(jwks.Keys, NewSignerPairJwk(key.PairPublicKey()))
		case signerAlgEs256:
			jwks.Keys = append(jwks.Keys, NewSignerJwk(key.Kid, key.Alg, &key.PrivateKey.PublicKey))
		}
	}

	return jwks
}

func newRsaJwk(kid string, alg string, publicKey *rsa.PublicKey) *Jwk {
	return &Jwk{
		Kty: "RSA",
		Kid: kid,
		Alg: alg,
		Use: "sig",
		N:   base64.RawURLEncoding.EncodeToString(publicKey.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(publicKey.E)).Bytes()),
	}
}

// The public jwk of a pair.
func NewSignerPairJwk(publicKey *SignerPublicKey) *Jwk {
	jwk := newRsaJwk(publicKey.Kid, SignerAlgPair, publicKey.Rsa)
	jwk.Pub = base64.RawURLEncoding.EncodeToString(publicKey.MlDsa.Bytes())
	return jwk
}

// The public jwk of an ES256 signer key.
func NewSignerJwk(kid string, alg string, publicKey *ecdsa.PublicKey) *Jwk {
	x, y := ecPublicCoordinates(publicKey)
	return &Jwk{
		Kty: "EC",
		Crv: publicKey.Curve.Params().Name,
		Kid: kid,
		Alg: alg,
		Use: "sig",
		X:   x,
		Y:   y,
	}
}

// A jwk's ES256 public key: P-256 only, its point on the curve.
func (self *Jwk) PublicKey() (*ecdsa.PublicKey, error) {
	if self.Kty != "EC" || self.Crv != "P-256" {
		return nil, fmt.Errorf("jwk %s is not a P-256 key", self.Kid)
	}
	x, err := base64.RawURLEncoding.DecodeString(self.X)
	if err != nil || len(x) != 32 {
		return nil, fmt.Errorf("jwk %s has no x", self.Kid)
	}
	y, err := base64.RawURLEncoding.DecodeString(self.Y)
	if err != nil || len(y) != 32 {
		return nil, fmt.Errorf("jwk %s has no y", self.Kid)
	}
	// the uncompressed point, which ParseUncompressedPublicKey checks is on the
	// curve
	point := append(append([]byte{4}, x...), y...)
	publicKey, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	if err != nil {
		return nil, fmt.Errorf("jwk %s is not a point on P-256", self.Kid)
	}
	return publicKey, nil
}

// A pair jwk's public keys, its kid unchecked: an RSA-3072 key with exponent
// 65537 and a 1,952-byte ML-DSA-65 key.
func (self *Jwk) PairPublicKey() (*SignerPublicKey, error) {
	if self.Kty != "RSA" || self.Alg != SignerAlgPair || self.Crv != "" || self.X != "" || self.Y != "" {
		return nil, fmt.Errorf("jwk %s is not a %s pair", self.Kid, SignerAlgPair)
	}
	n, err := base64.RawURLEncoding.DecodeString(self.N)
	if err != nil || len(n) != SignerRsaBitCount/8 || n[0] == 0 {
		return nil, fmt.Errorf("jwk %s has no RSA-%d modulus", self.Kid, SignerRsaBitCount)
	}
	e, err := base64.RawURLEncoding.DecodeString(self.E)
	if err != nil || new(big.Int).SetBytes(e).Cmp(big.NewInt(65537)) != 0 || e[0] == 0 {
		return nil, fmt.Errorf("jwk %s has not the exponent 65537", self.Kid)
	}
	pub, err := base64.RawURLEncoding.DecodeString(self.Pub)
	if err != nil || len(pub) != SignerMlDsaPublicKeyByteCount {
		return nil, fmt.Errorf("jwk %s has no ML-DSA-65 key", self.Kid)
	}
	mlDsaKey, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pub)
	if err != nil {
		return nil, fmt.Errorf("jwk %s has no ML-DSA-65 key", self.Kid)
	}
	return &SignerPublicKey{
		Kid:   self.Kid,
		Rsa:   &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537},
		MlDsa: mlDsaKey,
	}, nil
}

// The rfc 7638 jwk thumbprint: base64url(sha256) over canonical json with
// lexicographically ordered members and no whitespace. Mirrors the derivation
// in `warpctl oauth keygen`, which is what names the key file.
func SignerKid(publicKey *ecdsa.PublicKey) (string, error) {
	if publicKey.Curve.Params().Name != "P-256" {
		return "", fmt.Errorf("unsupported curve %s", publicKey.Curve.Params().Name)
	}

	x, y := ecPublicCoordinates(publicKey)

	// the member order here is normative, not stylistic
	canonical := fmt.Sprintf(`{"crv":"P-256","kty":"EC","x":"%s","y":"%s"}`, x, y)

	return base64RawUrlSha256(canonical), nil
}

// A pair's thumbprint: base64url(sha256(a || b)), where a is the rfc 7638
// thumbprint of the RSA key ({"e","kty":"RSA","n"}) and b the thumbprint of the
// ML-DSA-65 key as an AKP jwk ({"alg":"ML-DSA-65","kty":"AKP","pub"},
// draft-ietf-cose-dilithium), each the raw sha256 of its canonical json with
// its members in order and no whitespace. Mirrors `warpctl oauth keygen`
// (warp's oauthSignerKid), which names the pair's file by it.
func SignerPairKid(rsaKey *rsa.PublicKey, mlDsaKey *mldsa.PublicKey) (string, error) {
	if rsaKey.N.BitLen() != SignerRsaBitCount || rsaKey.E != 65537 {
		return "", fmt.Errorf("not an RSA-%d key with exponent 65537", SignerRsaBitCount)
	}
	if mlDsaKey.Parameters() != mldsa.MLDSA65() {
		return "", errors.New("not an ML-DSA-65 key")
	}
	jwk := NewSignerPairJwk(&SignerPublicKey{Rsa: rsaKey, MlDsa: mlDsaKey})
	// the member order here is normative, not stylistic
	rsaThumbprint := sha256.Sum256([]byte(fmt.Sprintf(`{"e":"%s","kty":"RSA","n":"%s"}`, jwk.E, jwk.N)))
	mlDsaThumbprint := sha256.Sum256([]byte(fmt.Sprintf(`{"alg":"%s","kty":"AKP","pub":"%s"}`, signerAlgMlDsa65, jwk.Pub)))
	sum := sha256.Sum256(append(rsaThumbprint[:], mlDsaThumbprint[:]...))
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// Fixed width base64url coordinates, as jwk requires: the leading zero bytes
// are significant, so the big.Int bytes must be left padded to the curve size.
func ecPublicCoordinates(publicKey *ecdsa.PublicKey) (string, string) {
	byteLen := (publicKey.Curve.Params().BitSize + 7) / 8

	pad := func(i *big.Int) string {
		b := i.Bytes()
		if len(b) < byteLen {
			padded := make([]byte, byteLen)
			copy(padded[byteLen-len(b):], b)
			b = padded
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}

	return pad(publicKey.X), pad(publicKey.Y)
}
