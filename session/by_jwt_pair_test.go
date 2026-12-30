// The pair (§7.8; owner decision 821): a client minted admin_refused has its
// network and client tokens signed PS256+ML-DSA-65 by a pair under jwt.yml's
// paths, both signatures required; other apps' tokens keep the single key.
// Driven by a synthetic vault and an explicit clock.
package session

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// one RSA-3072 key per process: making one takes a large part of a second
var byJwtPairTestRsaKeys [2]func() *rsa.PrivateKey

func init() {
	for i := range byJwtPairTestRsaKeys {
		byJwtPairTestRsaKeys[i] = sync.OnceValue(func() *rsa.PrivateKey {
			key, err := rsa.GenerateKey(rand.Reader, byJwtPairRsaBitCount)
			if err != nil {
				panic(err)
			}
			return key
		})
	}
}

// A synthetic vault of two key paths, "single" and "pair", each a list of
// files newest first.
type byJwtPairTestVault struct {
	root  string
	files map[string][]string
}

func newByJwtPairTestKeyring(t *testing.T, vault *byJwtPairTestVault, clock *byJwtTestClock) *byJwtKeyring {
	t.Helper()
	return newByJwtKeyring(&byJwtKeyringSettings{
		keyPaths: func() ([]byJwtKeyPath, error) {
			return []byJwtKeyPath{{name: "single"}, {name: "pair", pair: true}}, nil
		},
		resourcePaths: func(keyPath string) ([]string, error) {
			return vault.files[keyPath], nil
		},
		now:            clock.now,
		rereadInterval: byJwtTestRereadInterval,
		signingDelay:   byJwtTestSigningDelay,
	})
}

func writeByJwtPairTestSingle(t *testing.T, vault *byJwtPairTestVault, name string) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(vault.root, name)
	writeByJwtKeyFile(t, path, key)
	vault.files["single"] = append([]string{path}, vault.files["single"]...)
	return key
}

func writeByJwtPairTestPair(t *testing.T, vault *byJwtPairTestVault, name string, rsaIndex int) *byJwtPairPrivateKey {
	t.Helper()
	mlDsaKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	pair := &byJwtPairPrivateKey{rsa: byJwtPairTestRsaKeys[rsaIndex](), mlDsa: mlDsaKey}
	rsaDer, err := x509.MarshalPKCS8PrivateKey(pair.rsa)
	if err != nil {
		t.Fatal(err)
	}
	mlDsaDer, err := x509.MarshalPKCS8PrivateKey(pair.mlDsa)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := append(
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaDer}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mlDsaDer})...,
	)
	path := filepath.Join(vault.root, name)
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	vault.files["pair"] = append([]string{path}, vault.files["pair"]...)
	return pair
}

func newByJwtPairTestVault(t *testing.T) *byJwtPairTestVault {
	return &byJwtPairTestVault{root: t.TempDir(), files: map[string][]string{}}
}

func byJwtPairTestHeaderAlg(t *testing.T, signed string) string {
	t.Helper()
	return byJwtSignedAlg(signed)
}

func newByJwtPairTestAdminRefused() *ByJwt {
	network := NewByJwt(server.NewId(), server.NewId(), "pair-test", false, false)
	client := network.Client(server.NewId(), server.NewId())
	client.AdminRefused = true
	return client
}

// An app's token, with no mark, is signed and verified by the single key as
// before, beside a pair; an admin_refused token is the pair's and verifies.
func TestByJwtPairSignsOnlyAdminRefused(t *testing.T) {
	vault := newByJwtPairTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtPairTestSingle(t, vault, "single.key")
	writeByJwtPairTestPair(t, vault, "pair.key", 0)
	keyring := newByJwtPairTestKeyring(t, vault, clock)

	appSigned := signWithKeyring(keyring, newByJwtTestClaims())
	if alg := byJwtPairTestHeaderAlg(t, appSigned); alg != "ES256" {
		t.Fatalf("an app token's alg %q, want ES256", alg)
	}
	if _, err := parseByJwtSigned(keyring, appSigned); err != nil {
		t.Fatalf("an app token with the single key: %v", err)
	}

	claims := newByJwtPairTestAdminRefused()
	signed := signWithKeyring(keyring, claims)
	if alg := byJwtPairTestHeaderAlg(t, signed); alg != byJwtAlgPair {
		t.Fatalf("an admin_refused token's alg %q, want %s", alg, byJwtAlgPair)
	}
	parsed, err := parseByJwtSigned(keyring, signed)
	if err != nil {
		t.Fatalf("an admin_refused pair token: %v", err)
	}
	if !parsed.AdminRefused || parsed.ClientId == nil || *parsed.ClientId != *claims.ClientId {
		t.Fatalf("parsed claims %+v", parsed)
	}

	// the network token of such a client takes the pair too
	network := NewByJwt(server.NewId(), server.NewId(), "pair-test", false, false)
	network.AdminRefused = true
	if alg := byJwtPairTestHeaderAlg(t, signWithKeyring(keyring, network)); alg != byJwtAlgPair {
		t.Fatalf("an admin_refused network token's alg %q", alg)
	}

	// a holder that did not mint it reads its marks unverified
	if !byJwtNamesClientUnverified(newByJwtKeyring(defaultByJwtKeyringSettings()), signed) {
		t.Fatal("the unverified read of a pair token names no client")
	}
}

// An admin_refused token needs both signatures: either half altered, the pair
// signature cut to one, or the token signed by the single key, is refused.
func TestByJwtPairAdminRefusedNeedsBoth(t *testing.T) {
	vault := newByJwtPairTestVault(t)
	clock := newByJwtTestClock()
	singleKey := writeByJwtPairTestSingle(t, vault, "single.key")
	writeByJwtPairTestPair(t, vault, "pair.key", 0)
	keyring := newByJwtPairTestKeyring(t, vault, clock)

	signed := signWithKeyring(keyring, newByJwtPairTestAdminRefused())
	parts := strings.Split(signed, ".")
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if len(signature) != sidecar.TokenPairSignatureByteCount {
		t.Fatalf("a pair signature of %d bytes", len(signature))
	}
	rsaSignatureByteCount := byJwtPairRsaBitCount / 8
	withSignature := func(signature []byte) string {
		return parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	flipped := func(i int) []byte {
		altered := append([]byte{}, signature...)
		altered[i] ^= 1
		return altered
	}
	refused := map[string]string{
		"rsa half altered":    withSignature(flipped(10)),
		"ml-dsa half altered": withSignature(flipped(rsaSignatureByteCount + 10)),
		"rsa half alone":      withSignature(signature[:rsaSignatureByteCount]),
		"ml-dsa half alone":   withSignature(signature[rsaSignatureByteCount:]),
	}
	// the single key signing an admin_refused claim, as the old form did
	single := gojwt.NewWithClaims(gojwt.SigningMethodES256, newByJwtPairTestAdminRefused())
	singleSigned, err := single.SignedString(singleKey)
	if err != nil {
		t.Fatal(err)
	}
	refused["single key"] = singleSigned
	pairKey := keyring.pairSigningKey()
	unmarked := gojwt.NewWithClaims(byJwtPairMethod, newByJwtTestClaims())
	unmarked.Header["kid"] = pairKey.kid
	unmarkedSigned, err := unmarked.SignedString(pairKey.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	refused["pair key without admin_refused"] = unmarkedSigned

	for name, token := range refused {
		if _, err := parseByJwtSigned(keyring, token); !errors.Is(err, gojwt.ErrTokenSignatureInvalid) {
			t.Fatalf("%s: err %v, want a signature refusal", name, err)
		}
	}
	// and the full path refuses it with the signature cause
	if _, err := parseByJwtForAudience(context.Background(), keyring, singleSigned, ByJwtAudienceApi); err == nil {
		t.Fatal("a single-key admin_refused token passed")
	}
	brokenEncoding := signed[:len(signed)-1] + "\n" + signed[len(signed)-1:]
	if _, err := parseByJwtSigned(keyring, brokenEncoding); !errors.Is(err, gojwt.ErrTokenMalformed) {
		t.Fatalf("line break in signature encoding: %v", err)
	}
}

// The path determines the expected key kind. A partial pair stays out of the
// legacy keyring, and trailing certificate material on a legacy key is accepted.
func TestByJwtPairKeyPathsKeepKeyKinds(t *testing.T) {
	vault := newByJwtPairTestVault(t)
	clock := newByJwtTestClock()
	singleKey := writeByJwtPairTestSingle(t, vault, "single.key")
	singlePath := vault.files["single"][0]
	singlePem, err := os.ReadFile(singlePath)
	if err != nil {
		t.Fatal(err)
	}
	trailingCertificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("synthetic trailing block")})
	if err := os.WriteFile(singlePath, append(singlePem, trailingCertificate...), 0o600); err != nil {
		t.Fatal(err)
	}
	writeByJwtPairTestPair(t, vault, "pair.key", 0)
	pairPath := vault.files["pair"][0]
	pairPem, err := os.ReadFile(pairPath)
	if err != nil {
		t.Fatal(err)
	}
	rsaBlock, _ := pem.Decode(pairPem)
	if rsaBlock == nil {
		t.Fatal("synthetic pair has no RSA block")
	}
	rsaPem := pem.EncodeToMemory(rsaBlock)
	cases := []struct {
		name string
		data []byte
	}{
		{name: "only RSA", data: rsaPem},
		{name: "extra key", data: append(pairPem, rsaPem...)},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(pairPath, test.data, 0o600); err != nil {
				t.Fatal(err)
			}
			keyring := newByJwtPairTestKeyring(t, vault, clock)
			keys := keyring.heldKeys()
			if len(keys.keys) != 1 || !singleKey.Equal(keys.keys[0].privateKey) {
				t.Fatalf("held %d keys, want only the legacy key", len(keys.keys))
			}
			signed := signWithKeyring(keyring, newByJwtTestClaims())
			if _, err := parseByJwtSigned(keyring, signed); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The longer token fits the lb's 16 KiB header line (sig-token-lb), with a
// client's full claims and the bearer prefix.
func TestByJwtPairTokenFitsHeaderLine(t *testing.T) {
	vault := newByJwtPairTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtPairTestSingle(t, vault, "single.key")
	writeByJwtPairTestPair(t, vault, "pair.key", 0)
	keyring := newByJwtPairTestKeyring(t, vault, clock)

	claims := newByJwtPairTestAdminRefused()
	claims.SetStrictExp(true)
	claims.DeclaresNoEgress = true
	memberId := server.NewId()
	claims.MemberId = &memberId
	claims.Roles = []string{"sidecar"}
	signed := signWithKeyring(keyring, claims)
	line := "Authorization: Bearer " + signed + "\r\n"
	if 16*1024 < len(line) {
		t.Fatalf("a header line of %d bytes", len(line))
	}
	// the growth is about 4.8 KB over an ES256 token of the same claims
	claims.AdminRefused = false
	growth := len(signed) - len(signWithKeyring(keyring, claims))
	if growth < 4400 || 5200 < growth {
		t.Fatalf("a pair token grows by %d bytes", growth)
	}
	if _, err := parseByJwtSigned(keyring, signed); err != nil {
		t.Fatal(err)
	}
}

// With no pair held an admin_refused token is not signed at all.
func TestByJwtPairMissingRefusesToSign(t *testing.T) {
	vault := newByJwtPairTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtPairTestSingle(t, vault, "single.key")
	keyring := newByJwtPairTestKeyring(t, vault, clock)

	defer func() {
		if recover() == nil {
			t.Fatal("an admin_refused token was signed with no pair")
		}
	}()
	signWithKeyring(keyring, newByJwtPairTestAdminRefused())
}

// A test's own pair signs and verifies an admin_refused token beside the test's
// own secret, with no vault read, and is gone after it.
func TestTestingAddByJwtPairSignsAdminRefused(t *testing.T) {
	restoreSecret := Testing_UseByJwtSharedSecret(byJwtTestSecret("the pair's test's"))
	defer restoreSecret()
	restorePair := Testing_AddByJwtPair()
	claims := newByJwtPairTestAdminRefused()
	signed := claims.Testing_Sign()
	if alg := byJwtPairTestHeaderAlg(t, signed); alg != byJwtAlgPair {
		t.Fatalf("alg = %s, want the pair's", alg)
	}
	parsed, err := ParseByJwtForAudience(t.Context(), signed, ByJwtAudienceApi)
	if err != nil || !parsed.AdminRefused || parsed.NetworkId != claims.NetworkId {
		t.Fatalf("the pair's own token: %v", err)
	}
	restorePair()
	if _, err := ParseByJwtForAudience(t.Context(), signed, ByJwtAudienceApi); err == nil {
		t.Fatal("a token of a pair that is gone verified")
	}
}

// The tokens that are no sign-in tokens keep the key they had before jwt.yml
// listed a pair (derived_key.go): a pair derives no key, replaces none, and is
// no token key of a deployment that lists web certificates' keys alone.
func TestByJwtPairDerivesNoKey(t *testing.T) {
	now := newByJwtTestClock().time
	mlDsaKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	settledTime := now.Add(-2 * byJwtTestSigningDelay)
	pairKey := &byJwtKey{privateKey: &byJwtPairPrivateKey{rsa: byJwtPairTestRsaKeys[0](), mlDsa: mlDsaKey}, modifyTime: settledTime}
	settings := &byJwtKeyringSettings{now: func() time.Time { return now }, signingDelay: byJwtTestSigningDelay}
	for name, heldKeys := range map[string][]*byJwtKey{
		"a token key":     {{privateKey: newByJwtTestEcdsaKey(t, elliptic.P384()), modifyTime: settledTime}},
		"an rsa key":      {{privateKey: byJwtPairTestRsaKeys[1](), modifyTime: settledTime}},
		"a web key alone": {{privateKey: newByJwtTestEcdsaKey(t, elliptic.P256()), modifyTime: settledTime, webKey: true}},
	} {
		without := &byJwtKeys{keys: heldKeys}
		with := &byJwtKeys{keys: append([]*byJwtKey{pairKey}, heldKeys...)}
		for _, purpose := range derivedKeyPurposes() {
			want, got := without.derivedKeys(purpose, settings), with.derivedKeys(purpose, settings)
			if len(want) != 1 || want[0].state != derivedKeySigning {
				t.Fatalf("%s: %s: %d keys without a pair, want the one that signs", name, purpose.name, len(want))
			}
			if len(got) != 1 || got[0].state != derivedKeySigning || !hmac.Equal(got[0].bytes, want[0].bytes) {
				t.Errorf("%s: %s: %d keys with a pair listed, want the one that signs without it", name, purpose.name, len(got))
			}
		}
	}
}

// A pair the vault gains while a verifier runs verifies on a reread, and
// signs only once settled.
func TestByJwtPairRotation(t *testing.T) {
	vault := newByJwtPairTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtPairTestSingle(t, vault, "single.key")
	first := writeByJwtPairTestPair(t, vault, "pair-1.key", 0)
	past := clock.time.Add(-2 * byJwtTestSigningDelay)
	if err := os.Chtimes(vault.files["pair"][0], past, past); err != nil {
		t.Fatal(err)
	}
	verifier := newByJwtPairTestKeyring(t, vault, clock)
	verifier.heldKeys()
	if keys := verifier.heldKeys().keys; len(keys) != 2 || isPairKey(keys[0]) || !isPairKey(keys[1]) {
		t.Fatalf("%d keys held, want the single key and the pair", len(keys))
	}

	second := writeByJwtPairTestPair(t, vault, "pair-2.key", 1)
	if err := os.Chtimes(vault.files["pair"][0], clock.time, clock.time); err != nil {
		t.Fatal(err)
	}
	signer := newByJwtPairTestKeyring(t, vault, clock)
	// the new pair has not settled: the first still signs
	if key := signer.pairSigningKey(); !key.privateKey.(*byJwtPairPrivateKey).mlDsa.Equal(first.mlDsa) {
		t.Fatal("an unsettled pair signs")
	}
	clock.time = clock.time.Add(byJwtTestSigningDelay)
	if key := signer.pairSigningKey(); !key.privateKey.(*byJwtPairPrivateKey).mlDsa.Equal(second.mlDsa) {
		t.Fatal("the settled new pair does not sign")
	}
	signed := signWithKeyring(signer, newByJwtPairTestAdminRefused())
	if _, err := parseByJwtSigned(verifier, signed); err != nil {
		t.Fatalf("a verifier that read its keys before the new pair: %v", err)
	}
}
