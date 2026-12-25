// The sign-in token key on its own file: the steps that move token signing off
// the web certificate's key, the pin that keeps new web certificates out of the
// token keys, and the count of tokens by the key that verified them.
package session

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// the token key's path, and the file of its version
const byJwtTestTokenKeyPath = "jwt/by_jwt.key"

// the web key's exact file in the vault, as jwt.yml names it to hold one version
const byJwtTestWebKeyVersionPath = "tls/1.0.0/test.example/test.example.key"

func byJwtTestTokenKeyFile(vaultRoot string) string {
	return filepath.Join(vaultRoot, "all", "jwt", "2026.12.5", "by_jwt.key")
}

// paths as the keyring's single-key paths (byJwtKeyPath), none a pair.
func byJwtTestSingleKeyPaths(paths []string) []byJwtKeyPath {
	keyPaths := make([]byJwtKeyPath, 0, len(paths))
	for _, path := range paths {
		keyPaths = append(keyPaths, byJwtKeyPath{name: path})
	}
	return keyPaths
}

// A keyring over vault that reads the paths keyPaths holds at each read.
func newByJwtTestKeyringWithPaths(vault *byJwtTestVault, clock *byJwtTestClock, keyPaths *[]string) *byJwtKeyring {
	return newByJwtKeyring(&byJwtKeyringSettings{
		keyPaths: func() ([]byJwtKeyPath, error) {
			return byJwtTestSingleKeyPaths(*keyPaths), nil
		},
		resourcePaths: func(keyPath string) ([]string, error) {
			return server.ResolveResourcePaths(vault.root, byJwtRotationEnv, keyPath)
		},
		now:            clock.now,
		rereadInterval: byJwtTestRereadInterval,
		signingDelay:   byJwtTestSigningDelay,
	})
}

// Dates a key file, as a vault push does.
func setModifyTime(t testing.TB, path string, modifyTime time.Time) {
	t.Helper()
	if err := os.Chtimes(path, modifyTime, modifyTime); err != nil {
		t.Fatal(err)
	}
}

// Signs claims with key under its own curve's method, with its kid.
func signByJwtWithCurve(t testing.TB, claims gojwt.Claims, key *ecdsa.PrivateKey) string {
	t.Helper()
	method := gojwt.SigningMethodES256
	switch key.Curve.Params().BitSize {
	case 384:
		method = gojwt.SigningMethodES384
	case 521:
		method = gojwt.SigningMethodES512
	}
	token := gojwt.NewWithClaims(method, claims)
	token.Header["kid"] = byJwtTestKid(t, key)
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// The algorithm header of a signed token.
func byJwtTokenAlgorithm(t testing.TB, signed string) string {
	t.Helper()
	token, _, err := gojwt.NewParser().ParseUnverified(signed, gojwt.MapClaims{})
	if err != nil {
		t.Fatal(err)
	}
	return token.Method.Alg()
}

// The switch to a token key, step by step: accept the new key, sign with it,
// then stop accepting the web key. Removing the web key's path does not refuse
// its tokens until a process restarts, which is the step that stops a forger
// who has broken the web key.
func TestByJwtKeyringTokenKeySwitch(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	settledTime := clock.time.Add(-3 * time.Hour)
	webKey := writeByJwtTestKey(t, vault, "1.0.0", settledTime)
	tokenKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeByJwtKeyFile(t, byJwtTestTokenKeyFile(vault.root), tokenKey)
	setModifyTime(t, byJwtTestTokenKeyFile(vault.root), settledTime)

	keyPaths := []string{byJwtTestWebKeyVersionPath}
	keyring := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	oldToken := signByJwtWithCurve(t, newByJwtTestClaims(), webKey)
	newToken := signByJwtWithCurve(t, newByJwtTestClaims(), tokenKey)
	if _, err := parseByJwtSigned(keyring, oldToken); err != nil {
		t.Fatalf("before the switch, a web key token: %s", err)
	}
	if _, err := parseByJwtSigned(keyring, newToken); err == nil {
		t.Fatal("before the switch, a token of a key no path lists verified")
	}

	// accept: listed second, the token key verifies and the web key signs
	keyPaths = []string{byJwtTestWebKeyVersionPath, byJwtTestTokenKeyPath}
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	for name, token := range map[string]string{"old": oldToken, "new": newToken} {
		if _, err := parseByJwtSigned(keyring, token); err != nil {
			t.Fatalf("accept step, %s token: %s", name, err)
		}
	}
	if kid := byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims())); kid != byJwtTestKid(t, webKey) {
		t.Fatalf("accept step signs with %q, want the web key", kid)
	}

	// sign: listed first, the token key signs ES384, and both verify
	keyPaths = []string{byJwtTestTokenKeyPath, byJwtTestWebKeyVersionPath}
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	keyring.reread(keyring.heldKeys())
	signed := signWithKeyring(keyring, newByJwtTestClaims())
	if kid := byJwtTokenKid(t, signed); kid != byJwtTestKid(t, tokenKey) {
		t.Fatalf("sign step signs with %q, want the token key", kid)
	}
	if algorithm := byJwtTokenAlgorithm(t, signed); algorithm != "ES384" {
		t.Fatalf("sign step signs with %s, want ES384", algorithm)
	}
	for name, token := range map[string]string{"old": oldToken, "new": newToken, "signed": signed} {
		if _, err := parseByJwtSigned(keyring, token); err != nil {
			t.Fatalf("sign step, %s token: %s", name, err)
		}
	}

	// remove: a running process keeps the web key, a restarted one refuses it
	keyPaths = []string{byJwtTestTokenKeyPath}
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	keyring.reread(keyring.heldKeys())
	if _, err := parseByJwtSigned(keyring, oldToken); err != nil {
		t.Fatalf("remove step, a running process, web key token: %s", err)
	}
	restarted := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	if _, err := parseByJwtSigned(restarted, oldToken); err == nil {
		t.Fatal("remove step, a restarted process accepted a web key token")
	}
	for name, token := range map[string]string{"new": newToken, "signed": signed} {
		if _, err := parseByJwtSigned(restarted, token); err != nil {
			t.Fatalf("remove step, a restarted process, %s token: %s", name, err)
		}
	}
}

// A key path that names one version's file holds that version alone: a newer
// web certificate enters the token keys only through a path without a version.
func TestByJwtKeyringVersionPathIgnoresNewerVersions(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	settledTime := clock.time.Add(-3 * time.Hour)
	pinnedKey := writeByJwtTestKey(t, vault, "1.0.0", settledTime)
	newerKey := writeByJwtTestKey(t, vault, "2.0.0", settledTime)

	keyPaths := []string{byJwtTestWebKeyVersionPath}
	keyring := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	if _, err := parseByJwtSigned(keyring, signByJwtWithCurve(t, newByJwtTestClaims(), newerKey)); err == nil {
		t.Fatal("a newer version verified under a path that names an older one")
	}
	if kid := byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims())); kid != byJwtTestKid(t, pinnedKey) {
		t.Fatalf("signed with %q, want the named version", kid)
	}

	// the path without a version takes the newer one
	keyPaths = []string{byJwtRotationKeyPath}
	unpinned := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	if kid := byJwtTokenKid(t, signWithKeyring(unpinned, newByJwtTestClaims())); kid != byJwtTestKid(t, newerKey) {
		t.Fatalf("signed with %q without a version in the path, want the newer version", kid)
	}
}

// Each ECDSA curve the verifier's methods allow signs and verifies. P-521's
// order is 521 bits, so a check for 512 left a P-521 key unable to sign.
func TestByJwtSignsWithEveryCurve(t *testing.T) {
	for _, c := range []struct {
		curve     elliptic.Curve
		algorithm string
	}{
		{elliptic.P256(), "ES256"},
		{elliptic.P384(), "ES384"},
		{elliptic.P521(), "ES512"},
	} {
		t.Run(c.algorithm, func(t *testing.T) {
			vault := newByJwtTestVault(t)
			clock := newByJwtTestClock()
			key, err := ecdsa.GenerateKey(c.curve, rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			writeByJwtKeyFile(t, byJwtTestTokenKeyFile(vault.root), key)
			keyPaths := []string{byJwtTestTokenKeyPath}
			keyring := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)

			signed := signWithKeyring(keyring, newByJwtTestClaims())
			if algorithm := byJwtTokenAlgorithm(t, signed); algorithm != c.algorithm {
				t.Fatalf("signed with %s, want %s", algorithm, c.algorithm)
			}
			if _, err := parseByJwtSigned(keyring, signed); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Every full verification is counted by its algorithm, by what the verifying
// key is to the process, and by credential kind.
func TestByJwtKeyVerificationsCounted(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	settledTime := clock.time.Add(-3 * time.Hour)
	webKey := writeByJwtTestKey(t, vault, "1.0.0", settledTime)
	tokenKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeByJwtKeyFile(t, byJwtTestTokenKeyFile(vault.root), tokenKey)
	setModifyTime(t, byJwtTestTokenKeyFile(vault.root), settledTime)

	keyPaths := []string{byJwtTestTokenKeyPath, byJwtTestWebKeyVersionPath}
	keyring := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	clientClaims := newByJwtTestClaims().Client(server.NewId(), server.NewId())

	tokenKid := byJwtTestKid(t, tokenKey)
	webKid := byJwtTestKid(t, webKey)
	count := func(algorithm string, key AuthKeyState, kind AuthCredentialKind, kid string) float64 {
		return testutil.ToFloat64(authKeyVerificationCounter.WithLabelValues(algorithm, string(key), string(kind), kid))
	}
	expect := func(name string, signed string, algorithm string, key AuthKeyState, kind AuthCredentialKind, kid string) {
		t.Helper()
		before := count(algorithm, key, kind, kid)
		if _, err := parseByJwtSigned(keyring, signed); err != nil {
			t.Fatalf("%s: %s", name, err)
		}
		if counted := count(algorithm, key, kind, kid) - before; counted != 1 {
			t.Fatalf("%s counted %v times as %s", name, counted, fmt.Sprintf("%s %s %s %s", algorithm, key, kind, kid))
		}
	}
	expect("signing key", signWithKeyring(keyring, newByJwtTestClaims()), "ES384", AuthKeySigning, AuthCredentialNetwork, tokenKid)
	expect("signing key, client", signWithKeyring(keyring, clientClaims), "ES384", AuthKeySigning, AuthCredentialClient, tokenKid)
	expect("listed key", signByJwtWithCurve(t, newByJwtTestClaims(), webKey), "ES256", AuthKeyListed, AuthCredentialNetwork, webKid)
	// a token that names no key counts under the key that verified it
	expect("no kid", signByJwtWithKey(t, newByJwtTestClaims(), webKey, false), "ES256", AuthKeyUnnamed, AuthCredentialNetwork, webKid)

	keyPaths = []string{byJwtTestTokenKeyPath}
	keyring.reread(keyring.heldKeys())
	expect("retired key", signByJwtWithCurve(t, newByJwtTestClaims(), webKey), "ES256", AuthKeyRetired, AuthCredentialNetwork, webKid)

	// a refused token is not counted
	before := count("ES256", AuthKeyUnnamed, AuthCredentialNetwork, webKid)
	foreignKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseByJwtSigned(keyring, signByJwtWithKey(t, newByJwtTestClaims(), foreignKey, false)); err == nil {
		t.Fatal("a foreign token verified")
	}
	if counted := count("ES256", AuthKeyUnnamed, AuthCredentialNetwork, webKid) - before; counted != 0 {
		t.Fatalf("a refused token counted %v times", counted)
	}
}

// A token answered from the verified claims cache is not counted again.
func TestByJwtKeyVerificationsCountedOncePerCacheAge(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	key := writeByJwtTestKey(t, vault, "1.0.0", clock.time.Add(-3*time.Hour))
	keyring := newByJwtKeyring(&byJwtKeyringSettings{
		keyPaths: func() ([]byJwtKeyPath, error) {
			return []byJwtKeyPath{{name: byJwtRotationKeyPath}}, nil
		},
		resourcePaths: func(keyPath string) ([]string, error) {
			return server.ResolveResourcePaths(vault.root, byJwtRotationEnv, keyPath)
		},
		now:                        clock.now,
		rereadInterval:             byJwtTestRereadInterval,
		signingDelay:               byJwtTestSigningDelay,
		verifiedCacheMaxEntryCount: 16,
		verifiedCacheMaxEntryAge:   10 * time.Minute,
		verifiedCacheShardCount:    1,
	})
	// the clock is in the past of the token's lifetime only for the cache, which
	// reads it: move it to now so the token is remembered
	clock.time = server.NowUtc()
	signed := signWithKeyring(keyring, newByJwtTestClaims())
	counter := authKeyVerificationCounter.WithLabelValues("ES256", string(AuthKeySigning), string(AuthCredentialNetwork), byJwtTestKid(t, key))
	before := testutil.ToFloat64(counter)
	for range 5 {
		if _, err := parseByJwtSigned(keyring, signed); err != nil {
			t.Fatal(err)
		}
	}
	if counted := testutil.ToFloat64(counter) - before; counted != 1 {
		t.Fatalf("counted %v times, want once", counted)
	}
	clock.time = clock.time.Add(11 * time.Minute)
	if _, err := parseByJwtSigned(keyring, signed); err != nil {
		t.Fatal(err)
	}
	if counted := testutil.ToFloat64(counter) - before; counted != 2 {
		t.Fatalf("counted %v times after the cache age, want twice", counted)
	}
}

// The exact path of one web key version, as a pinned jwt.yml lists it.
func byJwtTestWebKeyVersionPathOf(version string) string {
	return fmt.Sprintf("tls/%s/test.example/test.example.key", version)
}

// Writes a new key on curve as a version of the synthetic web key path,
// modified at modifyTime.
func writeByJwtTestWebKeyOnCurve(t *testing.T, vault *byJwtTestVault, version string, curve elliptic.Curve, modifyTime time.Time) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeByJwtKeyFile(t, byJwtRotationKeyFile(vault.root, version), key)
	setModifyTime(t, byJwtRotationKeyFile(vault.root, version), modifyTime)
	return key
}

// Writes a new P-384 token key as a version of jwt/by_jwt.key, modified at
// modifyTime.
func writeByJwtTestTokenKeyVersion(t *testing.T, vault *byJwtTestVault, version string, modifyTime time.Time) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(vault.root, "all", "jwt", version, "by_jwt.key")
	writeByJwtKeyFile(t, path, key)
	setModifyTime(t, path, modifyTime)
	return key
}

// The kids keys holds, and whether each is retired.
func byJwtTestHeldKids(keys *byJwtKeys) map[string]bool {
	kids := map[string]bool{}
	for _, key := range keys.keys {
		kids[key.kid] = key.retired
	}
	return kids
}

// A pinned jwt.yml names web key versions by their exact paths, and a version
// that a delivery left on some hosts only is listed for the hosts that hold
// it. On a host that lacks it, every reread failed on that path and kept the
// held keys, so the host gained no key until its processes restarted: a token
// key version (or shared secret) the other hosts sign with was refused here.
func TestByJwtKeyringRereadGainsKeysPastAPinnedVersionTheHostLacks(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	settledTime := clock.time.Add(-3 * time.Hour)
	tokenKey := writeByJwtTestTokenKeyVersion(t, vault, "2026.12.5", settledTime)
	webKey := writeByJwtTestKey(t, vault, "1.0.0", settledTime)

	// 0.9.0: a version other hosts hold and this one lacks
	keyPaths := []string{
		byJwtTestTokenKeyPath,
		byJwtTestWebKeyVersionPathOf("1.0.0"),
		byJwtTestWebKeyVersionPathOf("0.9.0"),
	}
	keyring := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	webToken := signByJwtWithCurve(t, newByJwtTestClaims(), webKey)
	if _, err := parseByJwtSigned(keyring, webToken); err != nil {
		t.Fatalf("a pinned version's token: %s", err)
	}

	// the vault gains a token key version, which reaches every host
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	gainedKey := writeByJwtTestTokenKeyVersion(t, vault, "2026.12.20", clock.time)
	if _, err := parseByJwtSigned(keyring, signByJwtWithCurve(t, newByJwtTestClaims(), gainedKey)); err != nil {
		t.Fatalf("a token of the token key version the vault gained: %s", err)
	}

	for kid, retired := range byJwtTestHeldKids(keyring.heldKeys()) {
		if retired {
			t.Fatalf("held key %s retired", kid)
		}
	}
	if _, err := parseByJwtSigned(keyring, webToken); err != nil {
		t.Fatalf("a pinned version's token after the reread: %s", err)
	}
	// the gained version has not settled: the settled token key signs
	if kid := byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims())); kid != byJwtTestKid(t, tokenKey) {
		t.Fatalf("signed with %q, want the settled token key", kid)
	}
}

// The pin before a web certificate renewal: jwt.yml lists each web key
// version by its exact path, newest first, in place of the directory path. A
// running process that rereads the pinned list and a restarted one hold the
// keys they held before, each file once, sign with the same key and verify
// every token they verified before. A renewed certificate's key then verifies
// no token, where under the directory path it did.
func TestByJwtKeyringPinHoldsTheTokenKeysThroughAWebKeyRenewal(t *testing.T) {
	vault := newByJwtTestVault(t)
	clock := newByJwtTestClock()
	settledTime := clock.time.Add(-3 * time.Hour)
	tokenKey := writeByJwtTestTokenKeyVersion(t, vault, "2026.12.5", settledTime)
	olderWebKey := writeByJwtTestKey(t, vault, "1.0.0", settledTime)
	webKey := writeByJwtTestKey(t, vault, "2.0.0", settledTime)

	directoryKeyPaths := []string{byJwtTestTokenKeyPath, byJwtRotationKeyPath}
	keyPaths := directoryKeyPaths
	running := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	tokens := map[string]string{
		"signed":                signWithKeyring(running, newByJwtTestClaims()),
		"web":                   signByJwtWithCurve(t, newByJwtTestClaims(), webKey),
		"older web":             signByJwtWithCurve(t, newByJwtTestClaims(), olderWebKey),
		"web without kid":       signByJwtWithKey(t, newByJwtTestClaims(), webKey, false),
		"older web without kid": signByJwtWithKey(t, newByJwtTestClaims(), olderWebKey, false),
	}
	for name, token := range tokens {
		if _, err := parseByJwtSigned(running, token); err != nil {
			t.Fatalf("before the pin, %s token: %s", name, err)
		}
	}
	heldKids := byJwtTestHeldKids(running.heldKeys())

	// the pin; 0.5.0 is a version only other hosts hold
	keyPaths = []string{
		byJwtTestTokenKeyPath,
		byJwtTestWebKeyVersionPathOf("2.0.0"),
		byJwtTestWebKeyVersionPathOf("1.0.0"),
		byJwtTestWebKeyVersionPathOf("0.5.0"),
	}
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	running.reread(running.heldKeys())
	restarted := newByJwtTestKeyringWithPaths(vault, clock, &keyPaths)
	pinned := map[string]*byJwtKeyring{"running": running, "restarted": restarted}
	for name, keyring := range pinned {
		keys := keyring.heldKeys()
		if len(keys.keys) != len(heldKids) {
			t.Fatalf("pinned, %s: holds %d keys, want each of the %d files once", name, len(keys.keys), len(heldKids))
		}
		if kids := byJwtTestHeldKids(keys); !maps.Equal(kids, heldKids) {
			t.Fatalf("pinned, %s: holds %v, want %v", name, kids, heldKids)
		}
		if kid := byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims())); kid != byJwtTestKid(t, tokenKey) {
			t.Fatalf("pinned, %s: signed with %q, want the token key", name, kid)
		}
		for tokenName, token := range tokens {
			if _, err := parseByJwtSigned(keyring, token); err != nil {
				t.Fatalf("pinned, %s, %s token: %s", name, tokenName, err)
			}
		}
	}

	// the renewal: a P-384 web key under the directory, settled
	renewedKey := writeByJwtTestWebKeyOnCurve(t, vault, "3.0.0", elliptic.P384(), settledTime)
	renewedToken := signByJwtWithCurve(t, newByJwtTestClaims(), renewedKey)
	clock.time = clock.time.Add(byJwtTestRereadInterval)
	for name, keyring := range pinned {
		if _, err := parseByJwtSigned(keyring, renewedToken); err == nil {
			t.Fatalf("pinned, %s: the renewed web key verified a token", name)
		}
		if kid := byJwtTokenKid(t, signWithKeyring(keyring, newByJwtTestClaims())); kid != byJwtTestKid(t, tokenKey) {
			t.Fatalf("pinned, %s, after the renewal: signed with %q, want the token key", name, kid)
		}
		for tokenName, token := range tokens {
			if _, err := parseByJwtSigned(keyring, token); err != nil {
				t.Fatalf("pinned, %s, after the renewal, %s token: %s", name, tokenName, err)
			}
		}
	}

	// what the pin prevents: the directory path takes the renewed key in
	unpinned := newByJwtTestKeyringWithPaths(vault, clock, &directoryKeyPaths)
	if _, err := parseByJwtSigned(unpinned, renewedToken); err != nil {
		t.Fatalf("under the directory path, the renewed web key's token: %s", err)
	}
}
