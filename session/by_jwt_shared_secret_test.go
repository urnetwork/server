// Shared-secret sign-in tokens (HS512, PQ plan G3; session/TOKEN-HS512.md):
// the secret signs once jwt.yml lists it with a sign_from that has come, every
// key verifies only its own algorithm under the kid that names it, the
// classical tokens already issued keep verifying, a renewal swaps them, the
// classical stop refuses them only while the keyring signs with a secret, and
// the count of who has not swapped. Driven by an explicit clock and a
// synthetic vault (by_jwt_keyring_test.go); the scenarios that read jwt.yml
// through the process vault run in a child test binary (by_jwt_rotation_test.go).
package session

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// the legacy rsa key's exact file in the synthetic vault, as jwt.yml would name
// one version of a web certificate's key
const byJwtTestRsaKeyVersionPath = "tls/0.9.0/legacy.example/legacy.example.key"

// A synthetic secret: 64 bytes that are a function of label, so every run uses
// the same ones and none is a real secret.
func byJwtTestSecret(label string) []byte {
	sum := sha512.Sum512([]byte("urnetwork synthetic test secret: " + label))
	return sum[:]
}

// secret as jwt.yml lists it, signing from signFrom (zero: verify only).
func byJwtTestSecretSource(secret []byte, signFrom time.Time) byJwtSecretKeySource {
	source := byJwtSecretKeySource{
		Secret: base64.RawURLEncoding.EncodeToString(secret),
	}
	if !signFrom.IsZero() {
		source.SignFrom = signFrom.UTC().Format(time.RFC3339)
	}
	return source
}

// A keyring over vault that reads the key paths and shared secrets keyPaths and
// secrets hold at each read, and counts its reads in vault.readCount.
func newByJwtTestSecretKeyring(vault *byJwtTestVault, clock *byJwtTestClock, keyPaths *[]string, secrets *[]byJwtSecretKeySource) *byJwtKeyring {
	defaultSettings := defaultByJwtKeyringSettings()
	return newByJwtKeyring(&byJwtKeyringSettings{
		keyPaths: func() ([]byJwtKeyPath, error) {
			vault.readCount += 1
			return byJwtTestSingleKeyPaths(*keyPaths), nil
		},
		secretKeys: func() ([]byJwtSecretKeySource, error) {
			return *secrets, nil
		},
		resourcePaths: func(keyPath string) ([]string, error) {
			return server.ResolveResourcePaths(vault.root, byJwtRotationEnv, keyPath)
		},
		now:                      clock.now,
		rereadInterval:           byJwtTestRereadInterval,
		signingDelay:             byJwtTestSigningDelay,
		appVerificationMaxSeries: 400,
		// the derived tokens' own bounds are the process's
		derivedKeyRefreshInterval:           defaultSettings.derivedKeyRefreshInterval,
		derivedKeyRolloutPeriod:             defaultSettings.derivedKeyRolloutPeriod,
		derivedKeyMaxRefusedChecksPerSecond: defaultSettings.derivedKeyMaxRefusedChecksPerSecond,
	})
}

// The key files of a synthetic vault: the token key (P-384, jwt/by_jwt.key),
// a web certificate's key (P-256, tls/1.0.0/...) and a legacy rsa key
// (tls/0.9.0/...), each written long enough ago to have settled.
type byJwtTestKeyFiles struct {
	tokenKey *ecdsa.PrivateKey
	webKey   *ecdsa.PrivateKey
	rsaKey   *rsa.PrivateKey
}

func writeByJwtTestKeyFiles(t *testing.T, vault *byJwtTestVault, clock *byJwtTestClock) *byJwtTestKeyFiles {
	t.Helper()
	settledTime := clock.time.Add(-3 * time.Hour)
	tokenKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeByJwtKeyFile(t, byJwtTestTokenKeyFile(vault.root), tokenKey)
	setModifyTime(t, byJwtTestTokenKeyFile(vault.root), settledTime)
	webKey := writeByJwtTestKey(t, vault, "1.0.0", settledTime)
	rsaKey := writeByJwtTestRsaKey(t, vault, settledTime)
	return &byJwtTestKeyFiles{
		tokenKey: tokenKey,
		webKey:   webKey,
		rsaKey:   rsaKey,
	}
}

// Writes a new legacy rsa key modified at modifyTime.
func writeByJwtTestRsaKey(t *testing.T, vault *byJwtTestVault, modifyTime time.Time) *rsa.PrivateKey {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPath := filepath.Join(vault.root, "all", byJwtTestRsaKeyVersionPath)
	if err := os.MkdirAll(filepath.Dir(rsaPath), 0o700); err != nil {
		t.Fatal(err)
	}
	rsaPem := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})
	if err := os.WriteFile(rsaPath, rsaPem, 0o600); err != nil {
		t.Fatal(err)
	}
	setModifyTime(t, rsaPath, modifyTime)
	return rsaKey
}

// The key paths of every key file, the token key first, as jwt.yml lists them.
func byJwtTestAllKeyPaths() []string {
	return []string{byJwtTestTokenKeyPath, byJwtTestWebKeyVersionPath, byJwtTestRsaKeyVersionPath}
}

// A kid of a public key, as a signer holding its private key names it.
func byJwtTestPublicKid(t testing.TB, publicKey crypto.PublicKey) string {
	t.Helper()
	kid, err := jwtKid(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	return kid
}

// Signs claims with method and key, naming kid when it is not empty.
func signByJwtTestToken(t testing.TB, claims gojwt.Claims, method gojwt.SigningMethod, key any, kid string) string {
	t.Helper()
	token := gojwt.NewWithClaims(method, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Signs claims as an HS512 token with secret, naming kid when it is not empty.
func signByJwtTestHs512(t testing.TB, claims gojwt.Claims, secret []byte, kid string) string {
	t.Helper()
	return signByJwtTestToken(t, claims, gojwt.SigningMethodHS512, secret, kid)
}

// The header and claims of a token with alg and kid, and an arbitrary
// signature: a token of an algorithm no signer here can make.
func byJwtTestTokenWithAlgorithm(t testing.TB, claims gojwt.Claims, alg string, kid string) string {
	t.Helper()
	token := gojwt.NewWithClaims(gojwt.SigningMethodHS512, claims)
	token.Header["alg"] = alg
	if kid != "" {
		token.Header["kid"] = kid
	}
	signingString, err := token.SigningString()
	if err != nil {
		t.Fatal(err)
	}
	return signingString + "." + base64.RawURLEncoding.EncodeToString(byJwtTestSecret("arbitrary signature"))
}

// The shared secret signs HS512 under its own kid once its sign_from has come,
// and its token verifies, as do the classical tokens the key files signed.
func TestByJwtSharedSecretSignsAndVerifies(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("signs")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(-time.Minute))}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)

	signed := signWithKeyring(keyring, newByJwtTestClaims())
	if algorithm := byJwtTokenAlgorithm(t, signed); algorithm != "HS512" {
		t.Fatalf("signed with %s, want HS512", algorithm)
	}
	if kid := byJwtTokenKid(t, signed); kid != jwtSecretKid(secret) {
		t.Fatalf("signed with kid %q, want the secret's %q", kid, jwtSecretKid(secret))
	}
	counter := authKeyVerificationCounter.WithLabelValues("HS512", string(AuthKeySigning), string(AuthCredentialNetwork), jwtSecretKid(secret))
	before := testutil.ToFloat64(counter)
	byJwt, err := parseByJwtSigned(keyring, signed)
	if err != nil {
		t.Fatalf("an HS512 token: %s", err)
	}
	if byJwt.verifiedAlgorithm != "HS512" {
		t.Fatalf("verified under %q, want HS512", byJwt.verifiedAlgorithm)
	}
	if counted := testutil.ToFloat64(counter) - before; counted != 1 {
		t.Fatalf("an HS512 token counted %v times under the secret's kid", counted)
	}

	// the classical tokens already issued keep verifying
	for name, token := range map[string]string{
		"ES384 named":   signByJwtWithCurve(t, newByJwtTestClaims(), keyFiles.tokenKey),
		"ES256 named":   signByJwtWithCurve(t, newByJwtTestClaims(), keyFiles.webKey),
		"ES256 no kid":  signByJwtWithKey(t, newByJwtTestClaims(), keyFiles.webKey, false),
		"RS512 named":   signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, byJwtTestPublicKid(t, &keyFiles.rsaKey.PublicKey)),
		"RS512 no kid":  signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, ""),
		"ES384 unnamed": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES384, keyFiles.tokenKey, "a kid no key has"),
	} {
		if _, err := parseByJwtSigned(keyring, token); err != nil {
			t.Fatalf("%s beside a signing secret: %s", name, err)
		}
	}
}

// A shared secret's kid is a one-way function of the secret: HMAC-SHA-256
// keyed by the secret over the kid label, 16 bytes kept. It is stable for one
// secret, differs between secrets, and is shorter than any public key's kid.
func TestByJwtSharedSecretKidRevealsNothing(t *testing.T) {
	secret := byJwtTestSecret("kid")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("urnetwork-jwt-kid-v1"))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
	if kid := jwtSecretKid(secret); kid != want {
		t.Fatalf("kid %q, want %q", kid, want)
	}
	if kid := jwtSecretKid(secret); len(kid) != 22 {
		t.Fatalf("kid %q has %d characters, want 22", kid, len(kid))
	}
	if jwtSecretKid(byJwtTestSecret("kid")) != jwtSecretKid(secret) {
		t.Fatal("one secret has two kids")
	}
	if jwtSecretKid(byJwtTestSecret("another")) == jwtSecretKid(secret) {
		t.Fatal("two secrets share a kid")
	}
	encodedSecret := base64.RawURLEncoding.EncodeToString(secret)
	if kid := jwtSecretKid(secret); strings.Contains(encodedSecret, kid) || strings.Contains(string(secret), kid) {
		t.Fatalf("kid %q is part of the secret", kid)
	}
	publicKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if kid := byJwtTestPublicKid(t, &publicKey.PublicKey); len(kid) == len(jwtSecretKid(secret)) {
		t.Fatalf("a public key's kid %q has a secret kid's length", kid)
	}
}

// The classic confusion of the two kinds of key: an HS512 token whose HMAC key
// is a public key's bytes, which anyone can read. It is refused under the
// public key's kid, under the secret's kid, under an unknown kid and under
// none, for every encoding of each held public key, and so is the same forgery
// under HS256 and HS384.
func TestByJwtHs512NeverVerifiesAgainstAPublicKey(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("confusion")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(-time.Minute))}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	keyring.heldKeys()

	publicKeyBytes := map[string][]byte{}
	for name, publicKey := range map[string]crypto.PublicKey{
		"token key": &keyFiles.tokenKey.PublicKey,
		"web key":   &keyFiles.webKey.PublicKey,
		"rsa key":   &keyFiles.rsaKey.PublicKey,
	} {
		der, err := x509.MarshalPKIXPublicKey(publicKey)
		if err != nil {
			t.Fatal(err)
		}
		publicKeyBytes[name+" pkix der"] = der
		publicKeyBytes[name+" pkix pem"] = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
		switch v := publicKey.(type) {
		case *ecdsa.PublicKey:
			ecdhKey, err := v.ECDH()
			if err != nil {
				t.Fatal(err)
			}
			publicKeyBytes[name+" point"] = ecdhKey.Bytes()
		case *rsa.PublicKey:
			pkcs1 := x509.MarshalPKCS1PublicKey(v)
			publicKeyBytes[name+" pkcs1 der"] = pkcs1
			publicKeyBytes[name+" pkcs1 pem"] = pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: pkcs1})
		}
	}
	kids := map[string]string{
		"token key kid": byJwtTestKid(t, keyFiles.tokenKey),
		"web key kid":   byJwtTestKid(t, keyFiles.webKey),
		"rsa key kid":   byJwtTestPublicKid(t, &keyFiles.rsaKey.PublicKey),
		"secret kid":    jwtSecretKid(secret),
		"unknown kid":   "a kid no key has",
		"no kid":        "",
	}
	for bytesName, keyBytes := range publicKeyBytes {
		for kidName, kid := range kids {
			for _, method := range []gojwt.SigningMethod{gojwt.SigningMethodHS512, gojwt.SigningMethodHS384, gojwt.SigningMethodHS256} {
				forged := signByJwtTestToken(t, newByJwtTestClaims(), method, keyBytes, kid)
				if _, err := parseByJwtSigned(keyring, forged); err == nil {
					t.Fatalf("%s over the %s under the %s verified", method.Alg(), bytesName, kidName)
				}
				if _, err := parseByJwtForAudience(context.Background(), keyring, forged, ByJwtAudienceApi); err == nil {
					t.Fatalf("%s over the %s under the %s authenticated", method.Alg(), bytesName, kidName)
				}
			}
		}
	}
}

// A kid names one key, which verifies its own algorithm only: a valid
// signature under another algorithm is refused, whichever way the confusion
// runs. A shared secret verifies only a token that names it.
func TestByJwtKidVerifiesOnlyItsKeysAlgorithm(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("binding")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(-time.Minute))}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	keyring.heldKeys()
	secretKid := jwtSecretKid(secret)
	tokenKid := byJwtTestKid(t, keyFiles.tokenKey)
	webKid := byJwtTestKid(t, keyFiles.webKey)
	rsaKid := byJwtTestPublicKid(t, &keyFiles.rsaKey.PublicKey)

	// an ES384 header signed by the P-256 key, over SHA-384 with its r and s
	// in 48 bytes each: an ES384 verifier that takes the P-256 key accepts it
	es384WithWebKey := func(kid string) string {
		token := gojwt.NewWithClaims(gojwt.SigningMethodES384, newByJwtTestClaims())
		token.Header["kid"] = kid
		signingString, err := token.SigningString()
		if err != nil {
			t.Fatal(err)
		}
		digest := sha512.Sum384([]byte(signingString))
		r, s, err := ecdsa.Sign(rand.Reader, keyFiles.webKey, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		signature := make([]byte, 96)
		r.FillBytes(signature[:48])
		s.FillBytes(signature[48:])
		return signingString + "." + base64.RawURLEncoding.EncodeToString(signature)
	}

	for name, token := range map[string]string{
		"ES384 under the secret's kid":          signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES384, keyFiles.tokenKey, secretKid),
		"ES256 under the secret's kid":          signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES256, keyFiles.webKey, secretKid),
		"RS512 under the secret's kid":          signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, secretKid),
		"HS512 by the secret, the P-384 kid":    signByJwtTestHs512(t, newByJwtTestClaims(), secret, tokenKid),
		"HS512 by the secret, the P-256 kid":    signByJwtTestHs512(t, newByJwtTestClaims(), secret, webKid),
		"HS512 by the secret, the rsa kid":      signByJwtTestHs512(t, newByJwtTestClaims(), secret, rsaKid),
		"HS512 by the secret, no kid":           signByJwtTestHs512(t, newByJwtTestClaims(), secret, ""),
		"HS512 by the secret, an unknown kid":   signByJwtTestHs512(t, newByJwtTestClaims(), secret, "a kid no key has"),
		"ES384 by the P-256 key, its kid":       es384WithWebKey(webKid),
		"ES384 by the P-256 key, the P-384 kid": es384WithWebKey(tokenKid),
		"ES256 by the P-256 key, the P-384 kid": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES256, keyFiles.webKey, tokenKid),
		"RS512 by the rsa key, the P-256 kid":   signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, webKid),
	} {
		if _, err := parseByJwtSigned(keyring, token); err == nil {
			t.Fatalf("%s verified", name)
		}
	}
	// the same keys under their own algorithms verify
	for name, token := range map[string]string{
		"HS512 by the secret, its kid":    signByJwtTestHs512(t, newByJwtTestClaims(), secret, secretKid),
		"ES384 by the P-384 key, its kid": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES384, keyFiles.tokenKey, tokenKid),
		"ES256 by the P-256 key, its kid": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES256, keyFiles.webKey, webKid),
		"RS512 by the rsa key, its kid":   signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, rsaKid),
	} {
		if _, err := parseByJwtSigned(keyring, token); err != nil {
			t.Fatalf("%s: %s", name, err)
		}
	}
}

// "none" and every algorithm no held key signs with are refused, whatever key
// signed and whichever kid the token names.
func TestByJwtRefusesNoneAndUnexpectedAlgorithms(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("algorithms")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(-time.Minute))}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	keyring.heldKeys()
	secretKid := jwtSecretKid(secret)
	tokenKid := byJwtTestKid(t, keyFiles.tokenKey)
	rsaKid := byJwtTestPublicKid(t, &keyFiles.rsaKey.PublicKey)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tokens := map[string]string{
		"HS256 by the secret":  signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodHS256, secret, secretKid),
		"HS384 by the secret":  signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodHS384, secret, secretKid),
		"RS256 by the rsa key": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS256, keyFiles.rsaKey, rsaKid),
		"RS384 by the rsa key": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS384, keyFiles.rsaKey, rsaKid),
		"PS256 by the rsa key": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodPS256, keyFiles.rsaKey, rsaKid),
		"PS512 by the rsa key": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodPS512, keyFiles.rsaKey, ""),
		"EdDSA":                signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodEdDSA, edKey, ""),
		"ES256K":               byJwtTestTokenWithAlgorithm(t, newByJwtTestClaims(), "ES256K", tokenKid),
		"HS1024":               byJwtTestTokenWithAlgorithm(t, newByJwtTestClaims(), "HS1024", secretKid),
		"empty alg":            byJwtTestTokenWithAlgorithm(t, newByJwtTestClaims(), "", secretKid),
		"lower case hs512":     byJwtTestTokenWithAlgorithm(t, newByJwtTestClaims(), "hs512", secretKid),
	}
	for _, kid := range []string{secretKid, tokenKid, rsaKid, ""} {
		token := gojwt.NewWithClaims(gojwt.SigningMethodNone, newByJwtTestClaims())
		if kid != "" {
			token.Header["kid"] = kid
		}
		signed, err := token.SignedString(gojwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatal(err)
		}
		tokens[fmt.Sprintf("none under kid %q", kid)] = signed
	}
	for name, token := range tokens {
		if _, err := parseByJwtSigned(keyring, token); err == nil {
			t.Fatalf("%s verified", name)
		}
		if _, err := parseByJwtForAudience(context.Background(), keyring, token, ByJwtAudienceApi); err == nil {
			t.Fatalf("%s authenticated", name)
		}
	}
}

// Signing picks the shared secret whose sign_from is latest at or before now,
// and the classical key while none has come. A secret without sign_from, or
// that the vault no longer lists, never signs; its tokens verify until the
// process restarts.
func TestByJwtSigningPicksTheSharedSecretFromItsSignFrom(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	tokenKid := byJwtTestKid(t, keyFiles.tokenKey)
	firstSecret := byJwtTestSecret("first")
	secondSecret := byJwtTestSecret("second")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	signingKid := func() string {
		return byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims()))
	}
	reread := func() {
		clock.time = clock.time.Add(byJwtTestRereadInterval)
		keyring.reread(keyring.heldKeys())
	}

	if kid := signingKid(); kid != tokenKid {
		t.Fatalf("without a secret signed with %q, want the token key", kid)
	}

	// listed to verify only
	secrets = []byJwtSecretKeySource{byJwtTestSecretSource(firstSecret, time.Time{})}
	reread()
	if kid := signingKid(); kid != tokenKid {
		t.Fatalf("a secret without sign_from signs (%q)", kid)
	}
	if _, err := parseByJwtSigned(keyring, signByJwtTestHs512(t, newByJwtTestClaims(), firstSecret, jwtSecretKid(firstSecret))); err != nil {
		t.Fatalf("a secret without sign_from does not verify: %s", err)
	}

	// signs from its sign_from, not a moment before
	firstSignFrom := clock.time.Add(time.Hour)
	secrets = []byJwtSecretKeySource{byJwtTestSecretSource(firstSecret, firstSignFrom)}
	reread()
	if kid := signingKid(); kid != tokenKid {
		t.Fatalf("a secret signs before its sign_from (%q)", kid)
	}
	clock.time = firstSignFrom.Add(-time.Second)
	if kid := signingKid(); kid != tokenKid {
		t.Fatalf("a secret signs a second before its sign_from (%q)", kid)
	}
	clock.time = firstSignFrom
	if kid := signingKid(); kid != jwtSecretKid(firstSecret) {
		t.Fatalf("at its sign_from signed with %q, want the secret", kid)
	}
	// the derived keys stay on the key files
	noSecrets := []byJwtSecretKeySource{}
	want := derivedKeyTestSigningKey(t, newByJwtTestSecretKeyring(vault, clock, &keyPaths, &noSecrets), DerivedKeyOnboarding)
	if derived := derivedKeyTestSigningKey(t, keyring, DerivedKeyOnboarding); !hmac.Equal(derived, want) {
		t.Fatalf("a signing secret changed the key derived tokens are signed with")
	}

	// a later secret takes over at its own sign_from
	secondSignFrom := clock.time.Add(time.Hour)
	secrets = []byJwtSecretKeySource{
		byJwtTestSecretSource(firstSecret, firstSignFrom),
		byJwtTestSecretSource(secondSecret, secondSignFrom),
	}
	reread()
	if kid := signingKid(); kid != jwtSecretKid(firstSecret) {
		t.Fatalf("before the second sign_from signed with %q, want the first secret", kid)
	}
	clock.time = secondSignFrom
	if kid := signingKid(); kid != jwtSecretKid(secondSecret) {
		t.Fatalf("at the second sign_from signed with %q, want the second secret", kid)
	}
	firstToken := signByJwtTestHs512(t, newByJwtTestClaims(), firstSecret, jwtSecretKid(firstSecret))

	// undo: without sign_from the second only verifies, and the first signs
	secrets = []byJwtSecretKeySource{
		byJwtTestSecretSource(firstSecret, firstSignFrom),
		byJwtTestSecretSource(secondSecret, time.Time{}),
	}
	reread()
	if kid := signingKid(); kid != jwtSecretKid(firstSecret) {
		t.Fatalf("after the undo signed with %q, want the first secret", kid)
	}

	// dropped from jwt.yml: a running process verifies its tokens and does not
	// sign with it, a restarted one refuses them
	secrets = []byJwtSecretKeySource{byJwtTestSecretSource(secondSecret, time.Time{})}
	reread()
	if kid := signingKid(); kid != tokenKid {
		t.Fatalf("after the first secret was dropped signed with %q, want the token key", kid)
	}
	if _, err := parseByJwtSigned(keyring, firstToken); err != nil {
		t.Fatalf("a running process refused a dropped secret's token: %s", err)
	}
	restarted := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	if _, err := parseByJwtSigned(restarted, firstToken); err == nil {
		t.Fatal("a restarted process accepted a dropped secret's token")
	}
}

// The keys that onboarding links, unsubscribe links and validator class tokens
// are signed with are the same with a signing secret listed as without one.
func TestByJwtDerivedKeysIgnoreSharedSecrets(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtTestKeyFiles(t, vault, clock)
	keyPaths := byJwtTestAllKeyPaths()
	noSecrets := []byJwtSecretKeySource{}
	withSecret := []byJwtSecretKeySource{byJwtTestSecretSource(byJwtTestSecret("derived"), clock.time.Add(-time.Minute))}
	without := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &noSecrets)
	with := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &withSecret)
	for _, purpose := range derivedKeyPurposes() {
		if !hmac.Equal(derivedKeyTestSigningKey(t, with, purpose), derivedKeyTestSigningKey(t, without, purpose)) {
			t.Fatalf("%s: the signing key changed when a secret was listed", purpose.name)
		}
	}
}

// A secret jwt.yml lists wrongly is skipped by its position, and the reason
// never quotes the value; the rest are held.
func TestByJwtSharedSecretSourcesAreChecked(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtTestKeyFiles(t, vault, clock)
	good := byJwtTestSecret("good")
	short := byJwtTestSecret("short")[:63]
	keyPaths := byJwtTestAllKeyPaths()
	malformed := []byJwtSecretKeySource{
		{Secret: base64.RawURLEncoding.EncodeToString(short)},
		{Secret: base64.URLEncoding.EncodeToString(byJwtTestSecret("padded"))},
		{Secret: base64.StdEncoding.EncodeToString(byJwtTestSecret("standard alphabet")) + "+/"},
		{Secret: base64.RawURLEncoding.EncodeToString(byJwtTestSecret("bad time")), SignFrom: "tomorrow"},
		{Secret: ""},
	}
	for i, source := range malformed {
		_, err := newByJwtSecretKey(source)
		if err == nil {
			t.Fatalf("malformed secret %d was accepted", i)
		}
		if source.Secret != "" && strings.Contains(err.Error(), source.Secret[:16]) {
			t.Fatalf("the reason for secret %d quotes its value: %s", i, err)
		}
	}
	secrets := append(slices.Clone(malformed), byJwtTestSecretSource(good, clock.time.Add(-time.Minute)))
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	secretCount := 0
	for _, key := range keyring.heldKeys().keys {
		if key.secret != nil {
			secretCount += 1
		}
	}
	if secretCount != 1 {
		t.Fatalf("held %d secrets, want only the good one", secretCount)
	}
	if kid := byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims())); kid != jwtSecretKid(good) {
		t.Fatalf("signed with %q, want the good secret", kid)
	}
}

// The process reader of jwt.yml reads hs512_keys, and a jwt.yml whose
// hs512_keys is no list is refused with a reason that quotes nothing.
func TestByJwtSecretKeysReadFromJwtYml(t *testing.T) {
	secret := base64.RawURLEncoding.EncodeToString(byJwtTestSecret("yml"))
	pop := server.Vault.PushSimpleResource("jwt.yml", []byte(
		"tls_key_paths:\n  - jwt/by_jwt.key\nhs512_keys:\n  - secret: "+secret+"\n    sign_from: 2026-12-10T20:00:00Z\n  - secret: \""+secret+"\"\n",
	))
	sources, err := defaultByJwtKeyringSettings().secretKeys()
	pop()
	if err != nil {
		t.Fatal(err)
	}
	want := []byJwtSecretKeySource{
		{Secret: secret, SignFrom: "2026-12-10T20:00:00Z"},
		{Secret: secret},
	}
	if !slices.Equal(sources, want) {
		t.Fatalf("read %d sources, want %d", len(sources), len(want))
	}

	pop = server.Vault.PushSimpleResource("jwt.yml", []byte("tls_key_paths:\n  - jwt/by_jwt.key\nhs512_keys: "+secret+"\n"))
	_, err = defaultByJwtKeyringSettings().secretKeys()
	pop()
	if err == nil {
		t.Fatal("hs512_keys that is no list was read")
	}
	if strings.Contains(err.Error(), secret[:16]) {
		t.Fatalf("the reason quotes the value: %s", err)
	}
}

// A process that read its keys before jwt.yml listed the secret verifies the
// secret's tokens: the unknown kid rereads the vault, as for a rotated key
// file. An HS512 token that names no kid causes no reread.
func TestByJwtVerifierGainsSharedSecretOnUnknownKid(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("gained")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	keyring.heldKeys()

	secrets = []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(time.Hour))}
	if _, err := parseByJwtSigned(keyring, signByJwtTestHs512(t, newByJwtTestClaims(), secret, "")); err == nil {
		t.Fatal("an HS512 token without a kid verified")
	}
	if vault.readCount != 1 {
		t.Fatalf("an HS512 token without a kid reread the vault (%d reads)", vault.readCount)
	}
	if _, err := parseByJwtSigned(keyring, signByJwtTestHs512(t, newByJwtTestClaims(), secret, jwtSecretKid(secret))); err != nil {
		t.Fatalf("the gained secret's token: %s", err)
	}
	if vault.readCount != 2 {
		t.Fatalf("reads = %d, want 2", vault.readCount)
	}
	// held now: its next token causes no reread
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	if _, err := parseByJwtSigned(keyring, signByJwtTestHs512(t, newByJwtTestClaims(), secret, jwtSecretKid(secret))); err != nil {
		t.Fatalf("the held secret's token: %s", err)
	}
	if vault.readCount != 2 {
		t.Fatalf("a held secret's token reread the vault (%d reads)", vault.readCount)
	}
}

// A renewal of a classical token signs the same identity with the shared
// secret: the swap an app's refresh makes (GET /auth/refresh and POST
// /auth/network-refresh renew with ByJwt.Renew and sign with the keyring).
func TestByJwtRenewalOfAClassicalTokenSignsHs512(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("renewal")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(-time.Minute))}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)

	sessionId := server.NewId()
	original := newByJwtTestClaims().Client(server.NewId(), server.NewId())
	original.SessionId = &sessionId
	original.Roles = []string{"test-role"}
	for name, presented := range map[string]string{
		"ES384": signByJwtWithCurve(t, original, keyFiles.tokenKey),
		"ES256": signByJwtWithKey(t, original, keyFiles.webKey, false),
		"RS512": signByJwtTestToken(t, original, gojwt.SigningMethodRS512, keyFiles.rsaKey, ""),
	} {
		presentedByJwt, err := parseByJwtSigned(keyring, presented)
		if err != nil {
			t.Fatalf("%s presented: %s", name, err)
		}
		if presentedByJwt.verifiedAlgorithm != name {
			t.Fatalf("%s presented verified under %q", name, presentedByJwt.verifiedAlgorithm)
		}
		renewal := presentedByJwt.Renew()
		if renewal.verifiedAlgorithm != "" {
			t.Fatalf("%s renewal carries the presented token's algorithm", name)
		}
		renewed := signWithKeyring(keyring, renewal)
		if algorithm := byJwtTokenAlgorithm(t, renewed); algorithm != "HS512" {
			t.Fatalf("%s renewed as %s, want HS512", name, algorithm)
		}
		renewedByJwt, err := parseByJwtSigned(keyring, renewed)
		if err != nil {
			t.Fatalf("%s renewal: %s", name, err)
		}
		if renewedByJwt.NetworkId != original.NetworkId || renewedByJwt.UserId != original.UserId ||
			*renewedByJwt.ClientId != *original.ClientId || *renewedByJwt.DeviceId != *original.DeviceId ||
			*renewedByJwt.SessionId != sessionId || !renewedByJwt.CreateTime.Equal(original.CreateTime) ||
			!slices.Equal(renewedByJwt.Roles, original.Roles) {
			t.Fatalf("%s renewal changed the identity: %+v", name, renewedByJwt)
		}
		if renewedByJwt.ID == original.ID || renewedByJwt.ExpiresAt == nil {
			t.Fatalf("%s renewal kept the registered claims", name)
		}
	}
}

// From the classical stop, a classical token is refused, from the verified
// claims cache too, while an HS512 token verifies; before it, both verify. A
// process that does not sign with a shared secret refuses nothing by the stop.
func TestByJwtClassicalStop(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	clock.time = server.NowUtc()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	secret := byJwtTestSecret("stop")
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{byJwtTestSecretSource(secret, clock.time.Add(-time.Minute))}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	defaults := defaultByJwtKeyringSettings()
	keyring.settings.verifiedCacheMaxEntryCount = defaults.verifiedCacheMaxEntryCount
	keyring.settings.verifiedCacheMaxEntryAge = defaults.verifiedCacheMaxEntryAge
	keyring.settings.verifiedCacheShardCount = defaults.verifiedCacheShardCount
	keyring.verifiedCache = newByJwtVerifiedCache(keyring.settings)
	stopTime := clock.time.Add(time.Minute)
	keyring.settings.classicalKeyStopTime = stopTime

	classical := map[string]string{
		"ES384": signByJwtWithCurve(t, newByJwtTestClaims(), keyFiles.tokenKey),
		"ES256": signByJwtWithKey(t, newByJwtTestClaims(), keyFiles.webKey, false),
		"RS512": signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, ""),
	}
	hs512 := signWithKeyring(keyring, newByJwtTestClaims())
	for name, token := range classical {
		if _, err := parseByJwtForAudience(context.Background(), keyring, token, ByJwtAudienceApi); err != nil {
			t.Fatalf("%s before the stop: %s", name, err)
		}
	}
	rejections := authRejectionCounter.WithLabelValues(string(AuthRejectionClassicalKey))
	before := testutil.ToFloat64(rejections)
	clock.time = stopTime
	for name, token := range classical {
		if _, err := parseByJwtForAudience(context.Background(), keyring, token, ByJwtAudienceApi); err == nil {
			t.Fatalf("%s at the stop verified", name)
		}
	}
	if refused := testutil.ToFloat64(rejections) - before; refused != float64(len(classical)) {
		t.Fatalf("%v refusals counted as classical_key, want %d", refused, len(classical))
	}
	if _, err := parseByJwtForAudience(context.Background(), keyring, hs512, ByJwtAudienceApi); err != nil {
		t.Fatalf("HS512 at the stop: %s", err)
	}

	// a process whose secret does not sign refuses nothing by the stop
	verifyOnly := []byJwtSecretKeySource{byJwtTestSecretSource(secret, time.Time{})}
	unsigned := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &verifyOnly)
	unsigned.settings.classicalKeyStopTime = stopTime
	for name, token := range classical {
		if _, err := parseByJwtForAudience(context.Background(), unsigned, token, ByJwtAudienceApi); err != nil {
			t.Fatalf("%s at the stop without a signing secret: %s", name, err)
		}
	}
	// and the default has no stop
	if !defaultByJwtKeyringSettings().classicalKeyStopTime.IsZero() {
		t.Fatal("the classical stop is set before the owner set its date")
	}
}

// Each token verified in full is counted by its algorithm, its age, its kind
// and the app that presented it, from the verification context or else the
// request's ClientSession; a remembered verification is not counted again.
func TestByJwtAppVerificationsCounted(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	clock.time = server.NowUtc()
	keyFiles := writeByJwtTestKeyFiles(t, vault, clock)
	keyPaths := byJwtTestAllKeyPaths()
	secrets := []byJwtSecretKeySource{}
	keyring := newByJwtTestSecretKeyring(vault, clock, &keyPaths, &secrets)
	// expired tokens and tokens without an expiration are accepted, as in
	// production while both gates are off
	defer Testing_SetRejectExpired(false)()
	defer Testing_SetRejectMissingExpiration(false)()
	appVersion := fmt.Sprintf("%d.%d.%d-1", clock.time.Year(), int(clock.time.Month()), clock.time.Day())
	versionLabel := server.AppVersionLabel(appVersion, clock.time)
	appCtx := WithVerificationClientInfo(context.Background(), func() ClientInfo {
		return ClientInfo{Version: 1, DeviceType: "android", AppVersion: appVersion}
	})
	count := func(algorithm string, age AuthTokenAge, kind AuthCredentialKind, version string, platform string) float64 {
		return testutil.ToFloat64(authAppVerificationCounter.WithLabelValues(algorithm, string(age), string(kind), version, platform))
	}
	withLifetime := func(issueTime time.Time, expireTime *time.Time) *ByJwt {
		claims := newByJwtTestClaims()
		claims.IssuedAt = gojwt.NewNumericDate(issueTime)
		claims.NotBefore = gojwt.NewNumericDate(issueTime)
		claims.ExpiresAt = nil
		if expireTime != nil {
			claims.ExpiresAt = gojwt.NewNumericDate(*expireTime)
		}
		return claims
	}
	instant := func(value time.Time) *time.Time {
		return &value
	}
	lifetime := 30 * 24 * time.Hour
	for _, c := range []struct {
		name   string
		claims *ByJwt
		age    AuthTokenAge
	}{
		{"fresh", withLifetime(clock.time.Add(-time.Hour), instant(clock.time.Add(lifetime-time.Hour))), AuthTokenAgeFresh},
		{"past half", withLifetime(clock.time.Add(-16*24*time.Hour), instant(clock.time.Add(lifetime-16*24*time.Hour))), AuthTokenAgePastHalf},
		{"expired", withLifetime(clock.time.Add(-31*24*time.Hour), instant(clock.time.Add(-24*time.Hour))), AuthTokenAgeExpired},
		{"no expiry", withLifetime(clock.time.Add(-400*24*time.Hour), nil), AuthTokenAgeNoExpiry},
	} {
		signed := signByJwtWithCurve(t, c.claims, keyFiles.tokenKey)
		before := count("ES384", c.age, AuthCredentialNetwork, versionLabel, "android")
		if _, err := parseByJwtForAudience(appCtx, keyring, signed, ByJwtAudienceApi); err != nil {
			t.Fatalf("%s: %s", c.name, err)
		}
		if counted := count("ES384", c.age, AuthCredentialNetwork, versionLabel, "android") - before; counted != 1 {
			t.Fatalf("%s counted %v times as %s", c.name, counted, c.age)
		}
	}

	// a request's ClientSession declares the app when the context names none
	clientSession := &ClientSession{ClientInfo: ClientInfo{Version: 1, DeviceType: "ios", AppVersion: appVersion}}
	sessionCtx := context.WithValue(context.Background(), clientObservationContextKey{}, clientSession)
	before := count("RS512", AuthTokenAgeFresh, AuthCredentialNetwork, versionLabel, "ios")
	if _, err := parseByJwtForAudience(sessionCtx, keyring, signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodRS512, keyFiles.rsaKey, ""), ByJwtAudienceApi); err != nil {
		t.Fatal(err)
	}
	if counted := count("RS512", AuthTokenAgeFresh, AuthCredentialNetwork, versionLabel, "ios") - before; counted != 1 {
		t.Fatalf("a ClientSession's app counted %v times", counted)
	}

	// none declared
	before = count("ES256", AuthTokenAgeFresh, AuthCredentialNetwork, server.AppVersionLabelUnknown, "unknown")
	if _, err := parseByJwtForAudience(context.Background(), keyring, signByJwtWithKey(t, newByJwtTestClaims(), keyFiles.webKey, false), ByJwtAudienceApi); err != nil {
		t.Fatal(err)
	}
	if counted := count("ES256", AuthTokenAgeFresh, AuthCredentialNetwork, server.AppVersionLabelUnknown, "unknown") - before; counted != 1 {
		t.Fatalf("an undeclared app counted %v times", counted)
	}
}

// Past a process's label set limit, a new set is counted under version and
// platform other; a set already held keeps its labels.
func TestByJwtAppVerificationsFoldPastTheLimit(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	counts := newByJwtAppVerificationCounts(authAppVerificationCounter, 1)
	held := ClientInfo{Version: 1, DeviceType: "windows", AppVersion: "2026.12.8"}
	counter := func(version string, platform string) float64 {
		return testutil.ToFloat64(authAppVerificationCounter.WithLabelValues("ES512", string(AuthTokenAgeFresh), string(AuthCredentialClient), version, platform))
	}
	heldBefore := counter("2026.12.8", "windows")
	otherBefore := counter(server.AppVersionLabelOther, "other")
	counts.count("ES512", AuthTokenAgeFresh, AuthCredentialClient, held, now)
	counts.count("ES512", AuthTokenAgeFresh, AuthCredentialClient, ClientInfo{Version: 1, DeviceType: "linux", AppVersion: "2026.12.7"}, now)
	counts.count("ES512", AuthTokenAgeFresh, AuthCredentialClient, held, now)
	if counted := counter("2026.12.8", "windows") - heldBefore; counted != 2 {
		t.Fatalf("the held set counted %v times, want 2", counted)
	}
	if counted := counter(server.AppVersionLabelOther, "other") - otherBefore; counted != 1 {
		t.Fatalf("the set past the limit counted %v times under other, want 1", counted)
	}
}

// The age of a token: its expiration, else none; past it with the leeway,
// expired; past the half of its lifetime from its issue time, or a full
// lifetime before its expiration when it has none.
func TestByJwtAge(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	date := func(t time.Time) *gojwt.NumericDate {
		return gojwt.NewNumericDate(t)
	}
	for _, c := range []struct {
		name      string
		issuedAt  *gojwt.NumericDate
		expiresAt *gojwt.NumericDate
		want      AuthTokenAge
	}{
		{"no expiration", date(now.Add(-time.Hour)), nil, AuthTokenAgeNoExpiry},
		{"within the leeway", date(now.Add(-30 * 24 * time.Hour)), date(now.Add(-DefaultByJwtSettings().ClockLeeway)), AuthTokenAgePastHalf},
		{"past the leeway", date(now.Add(-30 * 24 * time.Hour)), date(now.Add(-DefaultByJwtSettings().ClockLeeway - time.Second)), AuthTokenAgeExpired},
		{"a second before half", date(now.Add(-15*24*time.Hour + time.Second)), date(now.Add(15*24*time.Hour + time.Second)), AuthTokenAgeFresh},
		{"at half", date(now.Add(-15 * 24 * time.Hour)), date(now.Add(15 * 24 * time.Hour)), AuthTokenAgePastHalf},
		{"a 7 day token past half", date(now.Add(-4 * 24 * time.Hour)), date(now.Add(3 * 24 * time.Hour)), AuthTokenAgePastHalf},
		{"no issue time, fresh", nil, date(now.Add(20 * 24 * time.Hour)), AuthTokenAgeFresh},
		{"no issue time, past half", nil, date(now.Add(10 * 24 * time.Hour)), AuthTokenAgePastHalf},
	} {
		byJwt := &ByJwt{}
		byJwt.IssuedAt = c.issuedAt
		byJwt.ExpiresAt = c.expiresAt
		if age := byJwtAge(byJwt, now); age != c.want {
			t.Errorf("%s: %s, want %s", c.name, age, c.want)
		}
	}
}

// jwt.yml as the vault holds it, in a child test binary: a process signs HS512
// with the secret hs512_keys lists once its sign_from has come, and its tokens
// verify.
func TestByJwtSharedSecretFromJwtYmlSigns(t *testing.T) {
	if os.Getenv(byJwtRotationChildEnv) == t.Name() {
		vaultRoot := os.Getenv("WARP_VAULT_HOME")
		secret := byJwtTestSecret("process")
		signed := NewByJwt(server.NewId(), server.NewId(), "test", false, false).Testing_Sign()
		if algorithm := byJwtTokenAlgorithm(t, signed); algorithm != "HS512" {
			t.Fatalf("the process signed with %s, want HS512", algorithm)
		}
		if kid := byJwtTokenKid(t, signed); kid != jwtSecretKid(secret) {
			t.Fatalf("the process signed with kid %q, want the secret's", kid)
		}
		if _, err := ParseByJwt(context.Background(), signed); err != nil {
			t.Fatalf("the process's HS512 token: %s", err)
		}
		tokenKey := readByJwtP384KeyFile(t, byJwtTestTokenKeyFile(vaultRoot))
		if _, err := ParseByJwt(context.Background(), signByJwtWithCurve(t, newByJwtTestClaims(), tokenKey)); err != nil {
			t.Fatalf("an ES384 token beside the secret: %s", err)
		}
		return
	}

	vaultRoot := newByJwtTokenKeyVault(t, []byJwtSecretKeySource{
		byJwtTestSecretSource(byJwtTestSecret("process"), time.Now().Add(-time.Minute)),
	})
	runByJwtRotationChild(t, t.Name(), vaultRoot)
}

// A test's own secret signs and verifies with no vault read, on a machine whose
// vault holds no key; a token of the keyring before it does not verify, and
// that keyring is back after it.
func TestTestingUseByJwtSharedSecretReadsNoVault(t *testing.T) {
	keyringBefore := defaultByJwtKeyring
	restoreFirst := Testing_UseByJwtSharedSecret(byJwtTestSecret("the first test's"))
	firstSigned := newByJwtTestClaims().Testing_Sign()
	restore := Testing_UseByJwtSharedSecret(byJwtTestSecret("the second test's"))
	claims := newByJwtTestClaims()
	signed := claims.Testing_Sign()
	parsed, err := ParseByJwtForAudience(t.Context(), signed, ByJwtAudienceApi)
	if err != nil || parsed.NetworkId != claims.NetworkId {
		t.Fatalf("the secret's own token: %v", err)
	}
	if _, err := ParseByJwtForAudience(t.Context(), firstSigned, ByJwtAudienceApi); err == nil {
		t.Fatal("a token of another secret verified")
	}
	restore()
	if _, err := ParseByJwtForAudience(t.Context(), firstSigned, ByJwtAudienceApi); err != nil {
		t.Fatalf("the keyring before it is not back: %v", err)
	}
	restoreFirst()
	if defaultByJwtKeyring != keyringBefore {
		t.Fatal("the process keyring is not back")
	}
}

// A verifier that read its keys before the vault delivery added the secret to
// jwt.yml accepts the secret's tokens, as signers that start after the delivery
// sign them. Until then it signed with the token key.
func TestByJwtVerifierStartedBeforeTheSecretAcceptsIt(t *testing.T) {
	if os.Getenv(byJwtRotationChildEnv) == t.Name() {
		vaultRoot := os.Getenv("WARP_VAULT_HOME")
		secret := byJwtTestSecret("delivered")
		signed := NewByJwt(server.NewId(), server.NewId(), "test", false, false).Testing_Sign()
		if algorithm := byJwtTokenAlgorithm(t, signed); algorithm != "ES384" {
			t.Fatalf("before the delivery the process signed with %s, want ES384", algorithm)
		}

		// the delivery rewrites jwt.yml in place
		writeByJwtTokenKeyJwtYml(t, vaultRoot, []byJwtSecretKeySource{
			byJwtTestSecretSource(secret, time.Now().Add(-time.Minute)),
		})
		token := signByJwtTestHs512(t, newByJwtTestClaims(), secret, jwtSecretKid(secret))
		if _, err := ParseByJwt(context.Background(), token); err != nil {
			t.Fatalf("a secret delivered after first use: %s", err)
		}
		// held now, the process signs with it too
		if algorithm := byJwtTokenAlgorithm(t, NewByJwt(server.NewId(), server.NewId(), "test", false, false).Testing_Sign()); algorithm != "HS512" {
			t.Fatalf("after the reread the process signed with %s, want HS512", algorithm)
		}
		return
	}

	vaultRoot := newByJwtTokenKeyVault(t, nil)
	runByJwtRotationChild(t, t.Name(), vaultRoot)
}

// A vault root whose jwt.yml lists the token key (P-384, settled) and secrets.
func newByJwtTokenKeyVault(t *testing.T, secrets []byJwtSecretKeySource) string {
	t.Helper()
	vaultRoot := t.TempDir()
	tokenKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeByJwtKeyFile(t, byJwtTestTokenKeyFile(vaultRoot), tokenKey)
	setModifyTime(t, byJwtTestTokenKeyFile(vaultRoot), time.Now().Add(-30*24*time.Hour))
	writeByJwtTokenKeyJwtYml(t, vaultRoot, secrets)
	return vaultRoot
}

// Writes jwt.yml listing the token key path and secrets, as the vault writes
// it: in place.
func writeByJwtTokenKeyJwtYml(t testing.TB, vaultRoot string, secrets []byJwtSecretKeySource) {
	t.Helper()
	var jwtYml strings.Builder
	jwtYml.WriteString("tls_key_paths:\n  - " + byJwtTestTokenKeyPath + "\n")
	if 0 < len(secrets) {
		jwtYml.WriteString("hs512_keys:\n")
		for _, source := range secrets {
			jwtYml.WriteString("  - secret: " + source.Secret + "\n")
			if source.SignFrom != "" {
				jwtYml.WriteString("    sign_from: " + source.SignFrom + "\n")
			}
		}
	}
	path := filepath.Join(vaultRoot, byJwtRotationEnv, "jwt.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(jwtYml.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Reads the P-384 key writeByJwtKeyFile wrote.
func readByJwtP384KeyFile(t testing.TB, path string) *ecdsa.PrivateKey {
	t.Helper()
	return readByJwtKeyFile(t, path)
}
