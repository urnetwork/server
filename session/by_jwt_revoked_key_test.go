package session

// Tests of the revoked keys (by_jwt_revoked_key.go): their tokens are refused
// under a cause of their own, the list accepts nothing, and a refusal costs one
// signature check at most, of a bounded number a second. Pure: synthetic keys
// and clocks, no database.

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

const byJwtTestMaxRevokedKeyChecks = 1000

func newByJwtTestEcdsaKey(t testing.TB, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func byJwtTestPublicPem(t testing.TB, publicKey crypto.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// A keyring over a vault with one token key, whose jwt.yml lists sources as
// revoked.
func newByJwtRevokedTestKeyring(t *testing.T, sources *[]string, maxChecksPerSecond int) (*byJwtKeyring, *ecdsa.PrivateKey, *byJwtTestClock) {
	t.Helper()
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	heldKey := writeByJwtTestKey(t, vault, "2026.1.1", clock.time.Add(-24*time.Hour))
	keyring := newByJwtTestKeyring(vault, clock)
	keyring.settings.revokedPublicKeys = func() ([]string, error) {
		return *sources, nil
	}
	keyring.revokedKeyChecks.setMaxChecksPerSecond(maxChecksPerSecond)
	return keyring, heldKey, clock
}

// A token that key signs. A nil kid leaves the header without one.
func signByJwtRevokedTest(t testing.TB, method gojwt.SigningMethod, key crypto.PrivateKey, kid any) string {
	t.Helper()
	token := gojwt.NewWithClaims(method, newByJwtTestClaims())
	if kid != nil {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

type byJwtRevokedTestCounts struct {
	revoked, signature, match, noMatch, limited float64
}

func byJwtRevokedTestCountsNow() byJwtRevokedTestCounts {
	check := func(result string) float64 {
		return testutil.ToFloat64(authRevokedKeyCheckCounter.WithLabelValues(result))
	}
	return byJwtRevokedTestCounts{
		revoked:   rejectionCount(AuthRejectionRevokedKey),
		signature: rejectionCount(AuthRejectionSignature),
		match:     check(byJwtRevokedKeyMatch),
		noMatch:   check(byJwtRevokedKeyNoMatch),
		limited:   check(byJwtRevokedKeyLimited),
	}
}

// Presents token and requires its refusal, with the error every other refusal
// has, and exactly the counts of want.
func assertByJwtRevokedTestRefusal(t testing.TB, name string, keyring *byJwtKeyring, token string, want byJwtRevokedTestCounts) {
	t.Helper()
	before := byJwtRevokedTestCountsNow()
	byJwt, err := parseByJwtForAudience(context.Background(), keyring, token, ByJwtAudienceApi)
	if err == nil || byJwt != nil {
		t.Fatalf("%s: the token was accepted", name)
	}
	if err.Error() != "Could not verify signed token." {
		t.Errorf("%s: refused with %q, which tells the caller more than any other refusal", name, err)
	}
	after := byJwtRevokedTestCountsNow()
	got := byJwtRevokedTestCounts{
		revoked:   after.revoked - before.revoked,
		signature: after.signature - before.signature,
		match:     after.match - before.match,
		noMatch:   after.noMatch - before.noMatch,
		limited:   after.limited - before.limited,
	}
	if got != want {
		t.Errorf("%s: counted %+v, want %+v", name, got, want)
	}
}

// A token that a revoked key signed is refused under revoked_key, for every
// kind of key and whatever its header says of the key: no kid, the key's own,
// one nobody holds, a held key's, or no string. Any other forgery stays a
// signature refusal, and the held key's tokens are accepted as ever.
func TestRevokedKeyTokenIsRefusedUnderItsOwnCause(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p256Key := newByJwtTestEcdsaKey(t, elliptic.P256())
	p384Key := newByJwtTestEcdsaKey(t, elliptic.P384())
	p521Key := newByJwtTestEcdsaKey(t, elliptic.P521())
	sources := []string{
		byJwtTestPublicPem(t, &rsaKey.PublicKey),
		byJwtTestPublicPem(t, &p256Key.PublicKey),
		byJwtTestPublicPem(t, &p384Key.PublicKey),
		byJwtTestPublicPem(t, &p521Key.PublicKey),
	}
	keyring, heldKey, _ := newByJwtRevokedTestKeyring(t, &sources, byJwtTestMaxRevokedKeyChecks)

	match := byJwtRevokedTestCounts{revoked: 1, match: 1}
	for _, c := range []struct {
		name   string
		method gojwt.SigningMethod
		key    crypto.PrivateKey
		public crypto.PublicKey
	}{
		{"rsa", gojwt.SigningMethodRS512, rsaKey, &rsaKey.PublicKey},
		{"p256", gojwt.SigningMethodES256, p256Key, &p256Key.PublicKey},
		{"p384", gojwt.SigningMethodES384, p384Key, &p384Key.PublicKey},
		{"p521", gojwt.SigningMethodES512, p521Key, &p521Key.PublicKey},
	} {
		kid, err := jwtKid(c.public)
		if err != nil {
			t.Fatal(err)
		}
		for name, tokenKid := range map[string]any{
			"no kid":             nil,
			"its own kid":        kid,
			"an unknown kid":     "unknown",
			"the held key's kid": byJwtTestKid(t, heldKey),
			"a kid of no string": 7,
		} {
			assertByJwtRevokedTestRefusal(t, c.name+", "+name, keyring, signByJwtRevokedTest(t, c.method, c.key, tokenKid), match)
		}
	}

	// claims that decode to no sign-in token: the signature still tells
	odd := gojwt.NewWithClaims(gojwt.SigningMethodES256, gojwt.MapClaims{"network_id": 7})
	oddToken, err := odd.SignedString(p256Key)
	if err != nil {
		t.Fatal(err)
	}
	assertByJwtRevokedTestRefusal(t, "undecodable claims", keyring, oddToken, match)

	foreignKey := newByJwtTestEcdsaKey(t, elliptic.P256())
	assertByJwtRevokedTestRefusal(t, "a foreign key", keyring, signByJwtRevokedTest(t, gojwt.SigningMethodES256, foreignKey, nil), byJwtRevokedTestCounts{signature: 1, noMatch: 1})
	revokedKid, err := jwtKid(&p256Key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	assertByJwtRevokedTestRefusal(t, "a foreign key naming the revoked one", keyring, signByJwtRevokedTest(t, gojwt.SigningMethodES256, foreignKey, revokedKid), byJwtRevokedTestCounts{signature: 1, noMatch: 1})
	// what no revoked key can have signed costs no check
	for name, token := range map[string]string{
		"empty":                 "",
		"no token":              "not.a.token",
		"two parts":             "a.b",
		"a shared secret's":     signByJwtRevokedTest(t, gojwt.SigningMethodHS512, byJwtTestSecret("revoked"), nil),
		"the algorithm none":    base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + ".e30.",
		"an unlisted alg":       signByJwtRevokedTest(t, gojwt.SigningMethodRS256, rsaKey, nil),
		"a header of no object": base64.RawURLEncoding.EncodeToString([]byte(`7`)) + ".e30.AA",
	} {
		assertByJwtRevokedTestRefusal(t, name, keyring, token, byJwtRevokedTestCounts{signature: 1})
	}

	before := byJwtRevokedTestCountsNow()
	if _, err := parseByJwtForAudience(context.Background(), keyring, signWithKeyring(keyring, newByJwtTestClaims()), ByJwtAudienceApi); err != nil {
		t.Fatalf("the held key's token was refused: %v", err)
	}
	if after := byJwtRevokedTestCountsNow(); after != before {
		t.Errorf("an accepted token was checked against the revoked keys: %+v, then %+v", before, after)
	}
}

// A refused token is checked against one revoked key at most, however many are
// listed. Those that share its algorithm take turns, so a key's repeated tokens
// are recognized.
func TestRefusedTokenIsCheckedAgainstOneRevokedKey(t *testing.T) {
	const keyCount = 3
	keys := []*ecdsa.PrivateKey{}
	sources := []string{}
	for range keyCount {
		key := newByJwtTestEcdsaKey(t, elliptic.P256())
		keys = append(keys, key)
		sources = append(sources, byJwtTestPublicPem(t, &key.PublicKey))
	}
	keyring, _, _ := newByJwtRevokedTestKeyring(t, &sources, byJwtTestMaxRevokedKeyChecks)

	for i, key := range keys {
		token := signByJwtRevokedTest(t, gojwt.SigningMethodES256, key, nil)
		before := byJwtRevokedTestCountsNow()
		for range keyCount {
			if _, err := parseByJwtForAudience(context.Background(), keyring, token, ByJwtAudienceApi); err == nil {
				t.Fatalf("key %d: the token was accepted", i)
			}
		}
		after := byJwtRevokedTestCountsNow()
		if checks := after.match + after.noMatch - before.match - before.noMatch; checks != keyCount {
			t.Errorf("key %d: %d refusals made %.0f signature checks, want one each", i, keyCount, checks)
		}
		if revoked := after.revoked - before.revoked; revoked != 1 {
			t.Errorf("key %d: recognized %.0f times in one round of turns, want 1", i, revoked)
		}
		// named, the key is found at once
		kid := byJwtTestKid(t, key)
		assertByJwtRevokedTestRefusal(t, "by its kid", keyring, signByJwtRevokedTest(t, gojwt.SigningMethodES256, key, kid), byJwtRevokedTestCounts{revoked: 1, match: 1})
	}
}

// Past the second's checks a refused token costs no signature check, stays
// refused under signature, and is counted as unchecked. The next second checks
// again.
func TestRevokedKeyChecksAreBoundedBySecond(t *testing.T) {
	key := newByJwtTestEcdsaKey(t, elliptic.P256())
	sources := []string{byJwtTestPublicPem(t, &key.PublicKey)}
	const maxChecksPerSecond = 2
	keyring, _, clock := newByJwtRevokedTestKeyring(t, &sources, maxChecksPerSecond)
	token := signByJwtRevokedTest(t, gojwt.SigningMethodES256, key, nil)
	for range 2 {
		for range maxChecksPerSecond {
			assertByJwtRevokedTestRefusal(t, "within the bound", keyring, token, byJwtRevokedTestCounts{revoked: 1, match: 1})
		}
		for range 3 {
			assertByJwtRevokedTestRefusal(t, "past the bound", keyring, token, byJwtRevokedTestCounts{signature: 1, limited: 1})
		}
		clock.time = clock.time.Add(time.Second)
	}

	keyring.revokedKeyChecks.setMaxChecksPerSecond(0)
	assertByJwtRevokedTestRefusal(t, "without checks", keyring, token, byJwtRevokedTestCounts{signature: 1, limited: 1})
}

// The list changes nothing about the keys a process holds: a key it holds and
// reads in the list too verifies, and a process that reads the key in the list
// alone refuses its tokens under revoked_key.
func TestRevokedKeyListChangesNoHeldKey(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	removedKey := writeByJwtTestKey(t, vault, "2026.1.1", clock.time.Add(-48*time.Hour))
	writeByJwtTestKey(t, vault, "2026.1.2", clock.time.Add(-24*time.Hour))
	sources := []string{}
	start := func() *byJwtKeyring {
		keyring := newByJwtTestKeyring(vault, clock)
		keyring.settings.revokedPublicKeys = func() ([]string, error) { return sources, nil }
		keyring.revokedKeyChecks.setMaxChecksPerSecond(byJwtTestMaxRevokedKeyChecks)
		return keyring
	}
	running := start()
	token := signByJwtRevokedTest(t, gojwt.SigningMethodES256, removedKey, nil)
	if _, err := parseByJwtForAudience(context.Background(), running, token, ByJwtAudienceApi); err != nil {
		t.Fatalf("the listed key's token was refused: %v", err)
	}

	if err := os.Remove(byJwtRotationKeyFile(vault.root, "2026.1.1")); err != nil {
		t.Fatal(err)
	}
	sources = []string{byJwtTestPublicPem(t, &removedKey.PublicKey)}
	clock.time = clock.time.Add(2 * byJwtTestRereadInterval)
	foreignKey := newByJwtTestEcdsaKey(t, elliptic.P256())
	// the foreign token makes the running process read jwt.yml again
	assertByJwtRevokedTestRefusal(t, "a foreign key", running, signByJwtRevokedTest(t, gojwt.SigningMethodES256, foreignKey, nil), byJwtRevokedTestCounts{signature: 1, noMatch: 1})
	fresh := signByJwtRevokedTest(t, gojwt.SigningMethodES256, removedKey, nil)
	if _, err := parseByJwtForAudience(context.Background(), running, fresh, ByJwtAudienceApi); err != nil {
		t.Errorf("the revoked list ended a key the process still holds: %v", err)
	}
	assertByJwtRevokedTestRefusal(t, "after the restart", start(), fresh, byJwtRevokedTestCounts{revoked: 1, match: 1})
}

// The list is read again with the keys. An entry that is no public key is
// skipped, a private key among them, and a list that cannot be read keeps the
// one before; neither stops a sign-in.
func TestRevokedKeyListIsReadWithTheKeys(t *testing.T) {
	key := newByJwtTestEcdsaKey(t, elliptic.P256())
	privateDer, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sources := []string{}
	keyring, _, clock := newByJwtRevokedTestKeyring(t, &sources, byJwtTestMaxRevokedKeyChecks)
	token := signByJwtRevokedTest(t, gojwt.SigningMethodES256, key, nil)
	assertByJwtRevokedTestRefusal(t, "an empty list", keyring, token, byJwtRevokedTestCounts{signature: 1})

	publicPem := byJwtTestPublicPem(t, &key.PublicKey)
	sources = []string{
		"no pem",
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDer})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("no key")})),
		publicPem,
		publicPem,
	}
	clock.time = clock.time.Add(2 * byJwtTestRereadInterval)
	assertByJwtRevokedTestRefusal(t, "the list gained the key", keyring, token, byJwtRevokedTestCounts{revoked: 1, match: 1})
	if held := len(keyring.heldKeys().revokedKeys.keys); held != 1 {
		t.Errorf("holds %d revoked keys, want the one usable entry once", held)
	}

	keyring.settings.revokedPublicKeys = func() ([]string, error) { return nil, errors.New("synthetic read failure") }
	clock.time = clock.time.Add(2 * byJwtTestRereadInterval)
	assertByJwtRevokedTestRefusal(t, "an unreadable list", keyring, token, byJwtRevokedTestCounts{revoked: 1, match: 1})
	if _, err := parseByJwtForAudience(context.Background(), keyring, signWithKeyring(keyring, newByJwtTestClaims()), ByJwtAudienceApi); err != nil {
		t.Errorf("an unreadable list stopped a sign-in: %v", err)
	}
}

// What is wrong with an entry is said without its text.
func TestRevokedKeyErrorsQuoteNothing(t *testing.T) {
	const marker = "synthetic-entry-text"
	for _, source := range []string{
		marker,
		"-----BEGIN PRIVATE KEY-----\n" + base64.StdEncoding.EncodeToString([]byte(marker)) + "\n-----END PRIVATE KEY-----\n",
		"-----BEGIN PUBLIC KEY-----\n" + base64.StdEncoding.EncodeToString([]byte(marker)) + "\n-----END PUBLIC KEY-----\n",
	} {
		_, err := parseByJwtRevokedKey(source)
		if err == nil {
			t.Fatal("an entry that is no public key was read")
		}
		if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte(marker))) {
			t.Errorf("the reason quotes the entry: %s", err)
		}
	}
}

// The process reader of jwt.yml reads revoked_public_keys beside the token
// keys, reads none from a jwt.yml without the list, and refuses one that is no
// list with a reason that quotes nothing.
func TestRevokedPublicKeysReadFromJwtYml(t *testing.T) {
	key := newByJwtTestEcdsaKey(t, elliptic.P256())
	publicPem := byJwtTestPublicPem(t, &key.PublicKey)
	read := func(jwtYml string) ([]string, []string, error) {
		defer server.Vault.PushSimpleResource("jwt.yml", []byte(jwtYml))()
		settings := defaultByJwtKeyringSettings()
		keyPaths, err := settings.keyPaths()
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, keyPath := range keyPaths {
			names = append(names, keyPath.name)
		}
		sources, err := settings.revokedPublicKeys()
		return names, sources, err
	}
	const tokenKeys = "tls_key_paths:\n  - jwt/by_jwt.key\n"
	keyPaths, sources, err := read(tokenKeys + "revoked_public_keys:\n  - |\n    " + strings.ReplaceAll(strings.TrimSpace(publicPem), "\n", "\n    ") + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keyPaths, []string{"jwt/by_jwt.key"}) {
		t.Errorf("the list changed the token keys: %v", keyPaths)
	}
	if !slices.Equal(sources, []string{publicPem}) {
		t.Errorf("read %d entries, want the one listed", len(sources))
	}
	if _, sources, err := read(tokenKeys); err != nil || len(sources) != 0 {
		t.Errorf("without the list: %d entries, err = %v", len(sources), err)
	}
	if _, _, err := read(tokenKeys + "revoked_public_keys:\n  entry: synthetic-entry-text\n"); err == nil || strings.Contains(err.Error(), "synthetic-entry-text") {
		t.Errorf("a list that is no list: err = %v", err)
	}
	if maxChecks := defaultByJwtKeyringSettings().revokedKeyMaxChecksPerSecond; maxChecks <= 0 {
		t.Errorf("the process checks %d refused tokens a second", maxChecks)
	}
}

// The alert reads an increase, so revoked_key and every check result exist at
// zero before their first count.
func TestRevokedKeyCountersStartAtZero(t *testing.T) {
	if count := testutil.CollectAndCount(newAuthRejectionCounter()); count != 1 {
		t.Errorf("a new process has %d rejection causes, want revoked_key alone", count)
	}
	if value := testutil.ToFloat64(newAuthRejectionCounter()); value != 0 {
		t.Errorf("revoked_key starts at %v", value)
	}
	if count := testutil.CollectAndCount(newAuthRevokedKeyCheckCounter()); count != 3 {
		t.Errorf("a new process has %d check results, want 3", count)
	}
}

// What one check costs, by algorithm: revokedKeyMaxChecksPerSecond of them is
// the most a second of refused tokens adds to a process.
func BenchmarkRevokedKeyCheck(b *testing.B) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		b.Fatal(err)
	}
	p256Key := newByJwtTestEcdsaKey(b, elliptic.P256())
	p384Key := newByJwtTestEcdsaKey(b, elliptic.P384())
	p521Key := newByJwtTestEcdsaKey(b, elliptic.P521())
	for _, c := range []struct {
		name   string
		method gojwt.SigningMethod
		key    crypto.PrivateKey
		public crypto.PublicKey
	}{
		{"RS512", gojwt.SigningMethodRS512, rsaKey, &rsaKey.PublicKey},
		{"ES256", gojwt.SigningMethodES256, p256Key, &p256Key.PublicKey},
		{"ES384", gojwt.SigningMethodES384, p384Key, &p384Key.PublicKey},
		{"ES512", gojwt.SigningMethodES512, p521Key, &p521Key.PublicKey},
	} {
		b.Run(c.name, func(b *testing.B) {
			keyring := newByJwtKeyring(&byJwtKeyringSettings{now: time.Now, revokedKeyMaxChecksPerSecond: 1 << 30})
			revokedKey, err := newByJwtRevokedKey(c.public)
			if err != nil {
				b.Fatal(err)
			}
			keyring.setKeys(&byJwtKeys{revokedKeys: &byJwtRevokedKeys{keys: []*byJwtRevokedKey{revokedKey}}})
			token := signByJwtRevokedTest(b, c.method, c.key, nil)
			for b.Loop() {
				if !keyring.signedWithRevokedKey(token) {
					b.Fatal("the revoked key's token wasn't recognized")
				}
			}
		})
	}
}
