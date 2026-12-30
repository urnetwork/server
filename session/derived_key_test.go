// Which keys sign the tokens that are no sign-in tokens (derived_key.go):
// validator class tokens, onboarding links and unsubscribe links. The token key
// signs, a replaced one verifies through each purpose's grace period, and the
// tokens and links that are out keep working. Driven by an explicit clock and a
// synthetic vault: a token key of its own first, then two versions of a web
// certificate's key, a legacy rsa key and a shared secret that signs the
// sign-in tokens.
package session

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"math/big"
	"path/filepath"
	"slices"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

const (
	derivedKeyTestTokenKeyPath    = "jwt/by_jwt.key"
	derivedKeyTestWebKeyPath      = "tls/2001.1.16/test.example/test.example.key"
	derivedKeyTestOlderWebKeyPath = "tls/2001.1.12/test.example/test.example.key"
)

type derivedKeyTestVault struct {
	*byJwtTestVault
	clock    *byJwtTestClock
	keyPaths []string
	secrets  []byJwtSecretKeySource

	tokenKey    *ecdsa.PrivateKey
	webKey      *ecdsa.PrivateKey
	olderWebKey *ecdsa.PrivateKey
	rsaKey      *rsa.PrivateKey
}

// The vault with every key written long enough ago to have settled, at a time
// before the web key's last links end.
func newDerivedKeyTestVault(t *testing.T) *derivedKeyTestVault {
	t.Helper()
	clock := newByJwtTestClock()
	clock.time = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	vault := &derivedKeyTestVault{
		byJwtTestVault: newByJwtTestVault(t),
		clock:          clock,
		keyPaths:       []string{derivedKeyTestTokenKeyPath, derivedKeyTestWebKeyPath, derivedKeyTestOlderWebKeyPath, byJwtTestRsaKeyVersionPath},
	}
	vault.tokenKey = vault.writeTokenKey(t, "2001.2.6", clock.time.Add(-18*24*time.Hour))
	vault.webKey = writeByJwtTestKey(t, vault.byJwtTestVault, "2001.1.16", clock.time.Add(-67*24*time.Hour))
	vault.olderWebKey = writeByJwtTestKey(t, vault.byJwtTestVault, "2001.1.12", clock.time.Add(-72*24*time.Hour))
	vault.rsaKey = writeByJwtTestRsaKey(t, vault.byJwtTestVault, clock.time.Add(-400*24*time.Hour))
	return vault
}

// Writes a new P-384 key as a version of the token key.
func (self *derivedKeyTestVault) writeTokenKey(t *testing.T, version string, modifyTime time.Time) *ecdsa.PrivateKey {
	t.Helper()
	key := newByJwtTestEcdsaKey(t, elliptic.P384())
	path := filepath.Join(self.root, "all", "jwt", version, "by_jwt.key")
	writeByJwtKeyFile(t, path, key)
	setModifyTime(t, path, modifyTime)
	return key
}

// A process that reads the vault: its keys are what the vault holds at its
// first use, and at each reread.
func (self *derivedKeyTestVault) newProcess() *byJwtKeyring {
	keyring := newByJwtTestSecretKeyring(self.byJwtTestVault, self.clock, &self.keyPaths, &self.secrets)
	keyring.heldKeys()
	return keyring
}

// Whether keyring accepts a token of purpose signed with derivedKeyBytes.
func derivedKeyTestVerifies(keyring *byJwtKeyring, purpose *DerivedKeyPurpose, derivedKeyBytes []byte) bool {
	return keyring.verifyDerived(purpose, func(key []byte) bool { return hmac.Equal(key, derivedKeyBytes) })
}

// The key that a process signs purpose's tokens with.
func derivedKeyTestSigningKey(t testing.TB, keyring *byJwtKeyring, purpose *DerivedKeyPurpose) []byte {
	t.Helper()
	key, err := keyring.derivedSigningKey(purpose)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// The keys of a process of the release before: one of each key file, the
// signing key first.
func derivedKeyTestReplacedRule(keyring *byJwtKeyring, label string) [][]byte {
	keys := keyring.heldKeys()
	signingKey := keys.classicalSigningKey(keyring.settings.now(), keyring.settings.signingDelay)
	privateKeys := []crypto.PrivateKey{signingKey.privateKey}
	for _, key := range keys.keys {
		if key != signingKey && key.privateKey != nil {
			privateKeys = append(privateKeys, key.privateKey)
		}
	}
	derived := [][]byte{}
	for _, privateKey := range privateKeys {
		der, err := x509.MarshalPKCS8PrivateKey(privateKey)
		if err != nil {
			panic(err)
		}
		mac := hmac.New(sha256.New, der)
		mac.Write([]byte(label))
		derived = append(derived, mac.Sum(nil))
	}
	return derived
}

// The key a private key derives for each purpose never changes: every link and
// every token that is out would stop verifying. The expected keys come from the
// code before this rule, and from OpenSSL's encoding of the same private key.
func TestDerivedKeysOfAPrivateKeyNeverChange(t *testing.T) {
	sum := sha512.Sum512([]byte("urnetwork synthetic test key: golden"))
	scalar := new(big.Int).Mod(new(big.Int).SetBytes(sum[:]), elliptic.P384().Params().N)
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P384(), scalar.FillBytes(make([]byte, 48)))
	if err != nil {
		t.Fatal(err)
	}
	for purpose, want := range map[*DerivedKeyPurpose]string{
		DerivedKeyValidatorClass:   "c8a710bac86ec0e5e2c2724b587f40cd783f164367fad123440b2b4f07f6abf2",
		DerivedKeyOnboarding:       "bccebbc9a05d3a6394ffa2af929d48be3985b193bd304b89eb47de09ced7369f",
		DerivedKeyEmailUnsubscribe: "6606142008352df9becd932425847507ba79df59b2ee60a534c04c3be2e1b301",
	} {
		if got := hex.EncodeToString(Testing_DeriveKey(purpose, key)); got != want {
			t.Errorf("%s: derived key %s, want %s", purpose.name, got, want)
		}
	}
}

// A web certificate's key signs no validator class token and no unsubscribe
// link. It signed onboarding links before jwt.yml listed a token key, and only
// the web key that did, the first listed, verifies those until they have
// ended.
func TestWebKeySignsNoDerivedToken(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	keyring := vault.newProcess()
	for _, purpose := range derivedKeyPurposes() {
		if !derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, vault.tokenKey)) {
			t.Errorf("%s: a token of the token key was refused", purpose.name)
		}
		if derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, vault.olderWebKey)) {
			t.Errorf("%s: a token of an older web key was accepted", purpose.name)
		}
		if derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, vault.rsaKey)) {
			t.Errorf("%s: a token of the legacy rsa key was accepted", purpose.name)
		}
		accepted := derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, vault.webKey))
		if want := purpose == DerivedKeyOnboarding; accepted != want {
			t.Errorf("%s: a token of the web key accepted %t, want %t", purpose.name, accepted, want)
		}
	}

	webKey := Testing_DeriveKey(DerivedKeyOnboarding, vault.webKey)
	vault.clock.time = DerivedKeyOnboarding.webKeyEndTime.Add(-time.Second)
	if !derivedKeyTestVerifies(keyring, DerivedKeyOnboarding, webKey) {
		t.Error("an onboarding link of the web key was refused before the last of them ended")
	}
	vault.clock.time = DerivedKeyOnboarding.webKeyEndTime
	if derivedKeyTestVerifies(keyring, DerivedKeyOnboarding, webKey) {
		t.Error("an onboarding link of the web key was accepted after the last of them ended")
	}
}

// Without a token key of its own a deployment signs with its web key, as
// before, and a renewed certificate's key takes over by the same rule.
func TestWebKeysSignDerivedTokensWithoutATokenKey(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	vault.keyPaths = []string{byJwtRotationKeyPath}
	keyring := vault.newProcess()
	for _, purpose := range derivedKeyPurposes() {
		webKey := Testing_DeriveKey(purpose, vault.webKey)
		if signingKey := derivedKeyTestSigningKey(t, keyring, purpose); !hmac.Equal(signingKey, webKey) {
			t.Errorf("%s: the only listed kind of key does not sign", purpose.name)
		}
		if !derivedKeyTestVerifies(keyring, purpose, webKey) {
			t.Errorf("%s: the signing web key's token was refused", purpose.name)
		}
	}
	// the version before it stopped signing 67 days ago, and the process has
	// run past the rollout period
	vault.clock.time = vault.clock.time.Add(keyring.settings.derivedKeyRolloutPeriod)
	for _, purpose := range derivedKeyPurposes() {
		accepted := derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, vault.olderWebKey))
		if want := purpose == DerivedKeyEmailUnsubscribe || purpose == DerivedKeyNetworkNameCase; accepted != want {
			t.Errorf("%s: the replaced web key's token accepted %t, want %t", purpose.name, accepted, want)
		}
	}
}

// A key taken out of jwt.yml derives nothing from the next read on.
func TestKeyTakenOutDerivesNothingFromTheNextRead(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	const otherTokenKeyPath = "jwt/2001.2.1/other.key"
	otherKey := newByJwtTestEcdsaKey(t, elliptic.P384())
	path := filepath.Join(vault.root, "all", otherTokenKeyPath)
	writeByJwtKeyFile(t, path, otherKey)
	setModifyTime(t, path, vault.clock.time.Add(-20*24*time.Hour))
	keyPaths := vault.keyPaths
	// listed first, it signs
	vault.keyPaths = append([]string{otherTokenKeyPath}, keyPaths...)
	keyring := vault.newProcess()
	signInToken := signByJwtTestToken(t, newByJwtTestClaims(), gojwt.SigningMethodES384, otherKey, byJwtTestPublicKid(t, otherKey.Public()))
	for _, purpose := range derivedKeyPurposes() {
		if !derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, otherKey)) {
			t.Fatalf("%s: a listed token key's token was refused", purpose.name)
		}
	}

	vault.keyPaths = keyPaths
	vault.clock.time = vault.clock.time.Add(keyring.settings.derivedKeyRefreshInterval)
	for _, purpose := range derivedKeyPurposes() {
		if derivedKeyTestVerifies(keyring, purpose, Testing_DeriveKey(purpose, otherKey)) {
			t.Errorf("%s: a running process accepted a token of a key jwt.yml no longer lists", purpose.name)
		}
		if signingKey := derivedKeyTestSigningKey(t, keyring, purpose); !hmac.Equal(signingKey, Testing_DeriveKey(purpose, vault.tokenKey)) {
			t.Errorf("%s: the listed token key does not sign", purpose.name)
		}
	}
	if _, err := parseByJwtSigned(keyring, signInToken); err != nil {
		t.Errorf("a running process refused the dropped key's sign-in token: %s", err)
	}
}

// A replaced key's tokens verify through the purpose's grace period, counted
// from when the key that replaced it settled, and not a second longer. Before
// that the new key's tokens verify already.
func TestReplacedKeyVerifiesThroughItsGracePeriod(t *testing.T) {
	for _, purpose := range derivedKeyPurposes() {
		t.Run(purpose.name, func(t *testing.T) {
			vault := newDerivedKeyTestVault(t)
			keyring := vault.newProcess()
			replacedKey := Testing_DeriveKey(purpose, vault.tokenKey)
			writeTime := vault.clock.time.Add(time.Minute)
			newKey := Testing_DeriveKey(purpose, vault.writeTokenKey(t, "2001.2.23", writeTime))
			settleTime := writeTime.Add(byJwtTestSigningDelay)
			for _, step := range []struct {
				name        string
				time        time.Time
				signingKey  []byte
				replacedKey bool
			}{
				{name: "as the new key arrives", time: writeTime, signingKey: replacedKey, replacedKey: true},
				{name: "a second before the new key settles", time: settleTime.Add(-time.Second), signingKey: replacedKey, replacedKey: true},
				{name: "as the new key settles", time: settleTime, signingKey: newKey, replacedKey: true},
				{name: "a second before the grace period ends", time: settleTime.Add(purpose.gracePeriod - time.Second), signingKey: newKey, replacedKey: true},
				{name: "as the grace period ends", time: settleTime.Add(purpose.gracePeriod), signingKey: newKey},
			} {
				vault.clock.time = step.time
				if signingKey := derivedKeyTestSigningKey(t, keyring, purpose); !hmac.Equal(signingKey, step.signingKey) {
					t.Errorf("%s: another key signs", step.name)
				}
				if accepted := derivedKeyTestVerifies(keyring, purpose, replacedKey); accepted != step.replacedKey {
					t.Errorf("%s: a token of the replaced key accepted %t, want %t", step.name, accepted, step.replacedKey)
				}
				if !derivedKeyTestVerifies(keyring, purpose, newKey) {
					t.Errorf("%s: a token of the new key was refused", step.name)
				}
			}
		})
	}
	if DerivedKeyValidatorClass.gracePeriod != time.Hour {
		t.Errorf("a replaced key signs validator classes for %s, want 1h", DerivedKeyValidatorClass.gracePeriod)
	}
	if DerivedKeyOnboarding.gracePeriod < 30*24*time.Hour {
		t.Errorf("onboarding links end after 30 days, their replaced key after %s", DerivedKeyOnboarding.gracePeriod)
	}
	if DerivedKeyEmailUnsubscribe.gracePeriod < 365*24*time.Hour {
		t.Errorf("a replaced key's unsubscribe links work for %s, want a year", DerivedKeyEmailUnsubscribe.gracePeriod)
	}
	if DerivedKeyNetworkNameCase.gracePeriod < (183+395)*24*time.Hour {
		t.Errorf("a name's case is kept 13 months past an appeal of 6, its replaced key works for %s", DerivedKeyNetworkNameCase.gracePeriod)
	}
	if DerivedKeyNetworkNameTake.gracePeriod < 30*24*time.Hour {
		t.Errorf("a name waits 30 days for its claimant, its replaced key works for %s", DerivedKeyNetworkNameTake.gracePeriod)
	}
}

// A key made days before it is delivered has settled when it arrives, so it
// signs at once. The key it replaces still verifies for the rollout period,
// counted from when the process first read the new one: other hosts sign with
// the old key until they get theirs.
func TestReplacedKeyVerifiesWhileASettledKeyRollsOut(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	keyring := vault.newProcess()
	purpose := DerivedKeyValidatorClass
	replacedKey := Testing_DeriveKey(purpose, vault.tokenKey)
	newKey := Testing_DeriveKey(purpose, vault.writeTokenKey(t, "2001.2.23", vault.clock.time.Add(-5*24*time.Hour)))

	// this process learns of the key from a token another host signed with it
	if !derivedKeyTestVerifies(keyring, purpose, newKey) {
		t.Fatal("a token of a key version added after the first use was refused")
	}
	readTime := vault.clock.time
	if signingKey := derivedKeyTestSigningKey(t, keyring, purpose); !hmac.Equal(signingKey, newKey) {
		t.Fatal("a key that has settled does not sign")
	}
	vault.clock.time = readTime.Add(59 * time.Minute)
	if !derivedKeyTestVerifies(keyring, purpose, replacedKey) {
		t.Error("the replaced key's token was refused 59 minutes after the new key arrived")
	}
	vault.clock.time = readTime.Add(61 * time.Minute)
	if derivedKeyTestVerifies(keyring, purpose, replacedKey) {
		t.Error("the replaced key's token was accepted 61 minutes after the new key arrived")
	}
}

// A process learns of a new key within the refresh interval, though every
// sign-in token it sees names a key it holds: it signs with the key every other
// process signs with. A refused token makes it look at once.
func TestDerivedKeysFollowTheVaultWithoutAnUnknownSignInKey(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	signer, verifier := vault.newProcess(), vault.newProcess()
	purpose := DerivedKeyValidatorClass
	derivedKeyTestSigningKey(t, signer, purpose)
	newKey := Testing_DeriveKey(purpose, vault.writeTokenKey(t, "2001.2.23", vault.clock.time.Add(-24*time.Hour)))
	vault.clock.time = vault.clock.time.Add(signer.settings.derivedKeyRefreshInterval)
	signingKey := derivedKeyTestSigningKey(t, signer, purpose)
	if !hmac.Equal(signingKey, newKey) {
		t.Error("a signer kept the replaced key past the refresh interval")
	}
	if !derivedKeyTestVerifies(verifier, purpose, signingKey) {
		t.Error("a verifier refused the new key's token")
	}

	// refused tokens and frequent uses read the vault no more than they may
	vault.readCount = 0
	junk := make([]byte, sha256.Size)
	for range 30 {
		for range 50 {
			derivedKeyTestVerifies(verifier, purpose, signingKey)
		}
		vault.clock.time = vault.clock.time.Add(time.Second)
	}
	if vault.readCount != 0 {
		t.Errorf("accepted tokens read the vault %d times in 30 seconds, want 0", vault.readCount)
	}
	for range 30 {
		for range 50 {
			derivedKeyTestVerifies(verifier, purpose, junk)
		}
		vault.clock.time = vault.clock.time.Add(time.Second)
	}
	if want := 3; vault.readCount != want {
		t.Errorf("refused tokens read the vault %d times in 30 seconds, want %d", vault.readCount, want)
	}
}

// Tokens signed with a shared secret's derived key verify while the secret
// signs sign-in tokens, before it does, and through the grace period after.
// Nothing signs with one yet: every process must accept them first. A secret
// that only verifies sign-in tokens signs none.
func TestSharedSecretsDerivedKeysAreAcceptedAndDoNotSign(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	first, second, verifyOnly := byJwtTestSecret("derived first"), byJwtTestSecret("derived second"), byJwtTestSecret("derived verify only")
	secondSignFrom := vault.clock.time.Add(2 * time.Hour)
	vault.secrets = []byJwtSecretKeySource{
		byJwtTestSecretSource(first, vault.clock.time.Add(-8*24*time.Hour)),
		byJwtTestSecretSource(second, secondSignFrom),
		byJwtTestSecretSource(verifyOnly, time.Time{}),
	}
	keyring := vault.newProcess()
	purpose := DerivedKeyValidatorClass
	derive := func(secret []byte) []byte { return (&byJwtKey{secret: secret}).derive(purpose) }
	for _, step := range []struct {
		time  time.Time
		first bool
	}{
		{time: vault.clock.time, first: true},
		{time: secondSignFrom.Add(59 * time.Minute), first: true},
		{time: secondSignFrom.Add(61 * time.Minute)},
	} {
		vault.clock.time = step.time
		if signingKey := derivedKeyTestSigningKey(t, keyring, purpose); !hmac.Equal(signingKey, Testing_DeriveKey(purpose, vault.tokenKey)) {
			t.Errorf("%s: the token key does not sign", step.time)
		}
		if accepted := derivedKeyTestVerifies(keyring, purpose, derive(first)); accepted != step.first {
			t.Errorf("%s: the first secret's token accepted %t, want %t", step.time, accepted, step.first)
		}
		if !derivedKeyTestVerifies(keyring, purpose, derive(second)) {
			t.Errorf("%s: the second secret's token was refused", step.time)
		}
		if derivedKeyTestVerifies(keyring, purpose, derive(verifyOnly)) {
			t.Errorf("%s: a verify-only secret's token was accepted", step.time)
		}
	}
	// a secret's bytes are no key of a purpose, and its purposes differ
	if hmac.Equal(derive(first), (&byJwtKey{secret: first}).derive(DerivedKeyOnboarding)) {
		t.Error("two purposes share a secret's derived key")
	}
}

// What is out when this rule arrives keeps working: tokens the code before it
// signed verify under it, and tokens it signs verify in processes that still
// run the code before it. Then the token key is replaced, and what the old key
// signed keeps working through each grace period. The validator class is
// followed minute by minute as a validator uses it: a token minted by either
// api process is presented to either front until it ends.
func TestTokensOfTheRuleBeforeKeepVerifying(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	vault.secrets = []byJwtSecretKeySource{byJwtTestSecretSource(byJwtTestSecret("signs sign-in tokens"), vault.clock.time.Add(-8*24*time.Hour))}
	replacedApi, api := vault.newProcess(), vault.newProcess()
	replacedFrontKeyring, frontKeyring := vault.newProcess(), vault.newProcess()
	label := DerivedKeyValidatorClass.label
	replacedFront := func(matches func(key []byte) bool) bool {
		return slices.ContainsFunc(derivedKeyTestReplacedRule(replacedFrontKeyring, label), matches)
	}
	front := func(matches func(key []byte) bool) bool {
		return frontKeyring.verifyDerived(DerivedKeyValidatorClass, matches)
	}

	clientId := server.NewId()
	type classToken struct {
		mint  string
		token string
		end   time.Time
	}
	classTokens := []classToken{}
	// one minute of the validator: it mints with each api, then presents every
	// token it still holds to each front. A front's verifier is new every
	// minute, so none answers from what it remembers
	minute := func(mints map[string]func() []byte, fronts map[string]func(matches func(key []byte) bool) bool) {
		now := vault.clock.time
		for mint, key := range mints {
			end := now.Add(ValidatorClassMaximumLifetime)
			token, err := signValidatorClass(key(), ValidatorClassClaims{ClientId: clientId, NetworkId: server.NewId(), Hotkey: "aa", Activation: "bb", IssuedAt: now.Unix(), ExpiresAt: end.Unix()})
			if err != nil {
				t.Fatal(err)
			}
			classTokens = append(classTokens, classToken{mint: mint, token: token, end: end})
		}
		for _, held := range classTokens {
			for name, front := range fronts {
				if _, ok := newValidatorClassVerifier(front, 16, 16).Verify(held.token, clientId, now); ok != now.Before(held.end) {
					t.Fatalf("%s: a validator class token of %s, ending %s, verified %t at %s", now, held.mint, held.end, ok, name)
				}
			}
		}
		classTokens = slices.DeleteFunc(classTokens, func(held classToken) bool { return !now.Before(held.end) })
		vault.clock.time = now.Add(time.Minute)
	}
	bothApis := map[string]func() []byte{
		"the api before": func() []byte { return derivedKeyTestReplacedRule(replacedApi, label)[0] },
		"this api":       func() []byte { return derivedKeyTestSigningKey(t, api, DerivedKeyValidatorClass) },
	}
	bothFronts := map[string]func(matches func(key []byte) bool) bool{"the front before": replacedFront, "this front": front}
	for range 120 {
		minute(bothApis, bothFronts)
	}

	// links mailed by the code before
	mailedLinks := map[*DerivedKeyPurpose][]byte{}
	for _, purpose := range []*DerivedKeyPurpose{DerivedKeyOnboarding, DerivedKeyEmailUnsubscribe} {
		mailedLinks[purpose] = derivedKeyTestReplacedRule(replacedApi, purpose.label)[0]
		if !derivedKeyTestVerifies(api, purpose, mailedLinks[purpose]) {
			t.Fatalf("%s: a mailed link was refused", purpose.name)
		}
		if signingKey := derivedKeyTestSigningKey(t, api, purpose); !slices.ContainsFunc(derivedKeyTestReplacedRule(replacedApi, purpose.label), func(key []byte) bool { return hmac.Equal(key, signingKey) }) {
			t.Fatalf("%s: a new link is refused by the code before", purpose.name)
		}
	}

	// every process runs this code now, and a new token key arrives
	thisApi := map[string]func() []byte{"this api": bothApis["this api"]}
	thisFront := map[string]func(matches func(key []byte) bool) bool{"this front": front}
	rotationTime := vault.clock.time
	vault.writeTokenKey(t, "2001.2.23", rotationTime)
	for range 240 {
		minute(thisApi, thisFront)
	}
	if signingKey := derivedKeyTestSigningKey(t, api, DerivedKeyValidatorClass); hmac.Equal(signingKey, Testing_DeriveKey(DerivedKeyValidatorClass, vault.tokenKey)) {
		t.Fatal("the new token key did not take over")
	}
	for _, step := range []struct {
		purpose *DerivedKeyPurpose
		after   time.Duration
		works   bool
	}{
		{purpose: DerivedKeyOnboarding, after: 31 * 24 * time.Hour, works: true},
		{purpose: DerivedKeyEmailUnsubscribe, after: 31 * 24 * time.Hour, works: true},
		{purpose: DerivedKeyOnboarding, after: 46 * 24 * time.Hour},
		{purpose: DerivedKeyEmailUnsubscribe, after: 364 * 24 * time.Hour, works: true},
		{purpose: DerivedKeyEmailUnsubscribe, after: 367 * 24 * time.Hour},
	} {
		vault.clock.time = rotationTime.Add(step.after)
		if works := derivedKeyTestVerifies(api, step.purpose, mailedLinks[step.purpose]); works != step.works {
			t.Errorf("%s: a link mailed before the token key was replaced works %t after %s, want %t", step.purpose.name, works, step.after, step.works)
		}
	}
}

// Every check counts once under what the key that decided it is, and under
// that key's kid when a held key signed the token. Refused tokens are told
// apart a few times a second only.
func TestDerivedTokenChecksNameTheirKey(t *testing.T) {
	vault := newDerivedKeyTestVault(t)
	keyring := vault.newProcess()
	purpose := DerivedKeyValidatorClass
	tokenKid := byJwtTestPublicKid(t, vault.tokenKey.Public())
	webKid := byJwtTestPublicKid(t, vault.webKey.Public())
	type counts struct{ signing, notAllowed, none, limited, tokenKey, webKey float64 }
	read := func() counts {
		checks := func(state derivedKeyState) float64 {
			return testutil.ToFloat64(authDerivedTokenCheckCounter.WithLabelValues(purpose.name, string(state)))
		}
		return counts{
			signing:    checks(derivedKeySigning),
			notAllowed: checks(derivedKeyNotAllowed),
			none:       checks(derivedKeyNone),
			limited:    checks(derivedKeyLimited),
			tokenKey:   testutil.ToFloat64(authDerivedTokenKeyCounter.WithLabelValues(purpose.name, string(derivedKeySigning), tokenKid)),
			webKey:     testutil.ToFloat64(authDerivedTokenKeyCounter.WithLabelValues(purpose.name, string(derivedKeyNotAllowed), webKid)),
		}
	}
	junk := make([]byte, sha256.Size)
	for _, step := range []struct {
		name  string
		key   []byte
		count int
		want  counts
	}{
		{name: "the token key", key: Testing_DeriveKey(purpose, vault.tokenKey), count: 7, want: counts{signing: 7, tokenKey: 7}},
		{name: "the web key", key: Testing_DeriveKey(purpose, vault.webKey), count: 1, want: counts{notAllowed: 1, webKey: 1}},
		{name: "no held key", key: junk, count: 1, want: counts{none: 1}},
		{name: "more than a second's checks", key: Testing_DeriveKey(purpose, vault.webKey), count: 20, want: counts{notAllowed: 5, webKey: 5, limited: 15}},
	} {
		vault.clock.time = vault.clock.time.Add(time.Second)
		before := read()
		for range step.count {
			derivedKeyTestVerifies(keyring, purpose, step.key)
		}
		after := read()
		got := counts{
			signing:    after.signing - before.signing,
			notAllowed: after.notAllowed - before.notAllowed,
			none:       after.none - before.none,
			limited:    after.limited - before.limited,
			tokenKey:   after.tokenKey - before.tokenKey,
			webKey:     after.webKey - before.webKey,
		}
		if got != step.want {
			t.Errorf("%s: counted %+v, want %+v", step.name, got, step.want)
		}
	}
	// every state starts at zero, so an alert sees its first count
	if want := len(derivedKeyPurposes()) * len(derivedKeyStates()); testutil.CollectAndCount(newAuthDerivedTokenCheckCounter()) != want {
		t.Errorf("a new counter holds %d series, want %d", testutil.CollectAndCount(newAuthDerivedTokenCheckCounter()), want)
	}
}

// The cost of an accepted and of a refused class token, with many held keys.
func BenchmarkVerifyDerived(b *testing.B) {
	keys := &byJwtKeys{}
	now := time.Now()
	for i := range 64 {
		curve := elliptic.P256()
		if i == 0 {
			curve = elliptic.P384()
		}
		privateKey := newByJwtTestEcdsaKey(b, curve)
		keys.keys = append(keys.keys, &byJwtKey{privateKey: privateKey, webKey: 0 < i, modifyTime: now.Add(-24 * time.Hour)})
	}
	keyring := newByJwtKeyring(&byJwtKeyringSettings{now: func() time.Time { return now }, rereadInterval: time.Hour, derivedKeyRefreshInterval: time.Hour, derivedKeyMaxRefusedChecksPerSecond: 1024 * 1024 * 1024})
	keyring.keys, keyring.readTime, keyring.rereadTime = keys, now, now
	for name, key := range map[string][]byte{
		"accepted": keys.keys[0].derive(DerivedKeyValidatorClass),
		"refused":  make([]byte, sha256.Size),
	} {
		b.Run(name, func(b *testing.B) {
			for range b.N {
				derivedKeyTestVerifies(keyring, DerivedKeyValidatorClass, key)
			}
		})
	}
}
