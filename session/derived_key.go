// Derived keys: the HMAC keys of the signed tokens that are no sign-in tokens
// and need no vault secret of their own. Each is made from one of the
// keyring's keys for one purpose (DerivedKeyPurpose), so a token of one
// purpose never verifies as another's, and the key it comes from never leaves
// this package.
//
// Which keys count. Derived tokens are signed with the key file that signs
// sign-in tokens when no shared secret does, chosen among the token keys alone.
// A key file under `tls/` is a web certificate's key: it derives no key while
// jwt.yml lists a token key of its own. A deployment that lists none signs with
// its web keys, and their derived keys follow the same rule among themselves.
//
// A token verifies with
//
//   - the key that signs, and a listed key that will sign once it settles: the
//     hosts read a new key version at slightly different times;
//   - a key that stopped signing, for the purpose's grace period after the key
//     that replaced it settled, and in any case for the rollout period
//     (byJwtKeyringSettings.derivedKeyRolloutPeriod) after the process first
//     read that one: a key made days before it is delivered has settled when it
//     arrives. The two cover the tokens that are out, and the hosts that sign
//     with the replaced key until they read the new one;
//   - the web key that signed before jwt.yml listed a token key, until the
//     purpose's webKeyEndTime;
//   - a shared secret that signs sign-in tokens, or will: nothing signs derived
//     tokens with one yet. Every process must accept them before any process
//     signs with them (TOKEN-HS512.md §4).
//
// A pair (jwt.yml pair_key_paths) derives no key: it signs only the tokens of a
// client minted admin_refused, and is no token key here.
//
// A key that jwt.yml no longer lists derives nothing from the next read on.
//
// The keyring is read again before a derived key is used, at most once per
// refresh interval (byJwtKeyringSettings.derivedKeyRefreshInterval), and once
// more when no key verifies a token, so a process that never sees an unknown
// sign-in key still learns of a new one.
//
// Versions side by side. Tokens and links pass between a process of this
// release and one of the release before it in both directions, so services roll
// in any order. The rules hold once every api and connect process runs them, and
// the token key is replaced only after that.
//
// Metrics. Every check counts under the state of the key that decided it, and
// a key that verified a token, or signed one it may not, counts under its kid:
// the id that sign-in tokens name in the open, never the key.
package session

import (
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// The key path prefix of the web certificates' keys in jwt.yml.
const webKeyPathPrefix = "tls/"

// The domain of the keys derived from a shared secret, which also signs HS512
// tokens and derives its own kid.
const derivedKeySecretDomain = "urnetwork-derived-key-v1:"

// What a derived token is for, and how long a key's tokens outlive its use.
type DerivedKeyPurpose struct {
	// the purpose's name in the metrics
	name string
	// what the key is derived over. It never changes: every token that is out
	// would stop verifying.
	label string
	// how long tokens verify with a key after another key took over signing
	gracePeriod time.Duration
	// until when the web key that signed before jwt.yml listed a token key
	// verifies; zero: it does not
	webKeyEndTime time.Time
}

var (
	// The SN25 validator rate class tokens (validator_class.go), at most 5
	// minutes old. The hour leaves room for a host that gets a key push late.
	DerivedKeyValidatorClass = &DerivedKeyPurpose{
		name:        "validator_class",
		label:       "urnetwork:sn25-validator-class:v1",
		gracePeriod: time.Hour,
	}
	// The onboarding and re-engagement emails' landing and feedback links
	// (onboarding/token.go), which end 30 days after they are minted. The 15
	// days more are for a key made that long before it is delivered. Links
	// minted before 2026-12-08 were signed with the web key.
	DerivedKeyOnboarding = &DerivedKeyPurpose{
		name:          "onboarding",
		label:         "urnetwork-onboarding-token-v1",
		gracePeriod:   45 * 24 * time.Hour,
		webKeyEndTime: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC),
	}
	// The one-click unsubscribe links (controller/email_unsubscribe.go), which
	// name no end: people open old emails, and an unsubscribe must keep working.
	// The first was minted after jwt.yml listed a token key.
	DerivedKeyEmailUnsubscribe = &DerivedKeyPurpose{
		name:        "email_unsubscribe",
		label:       "urnetwork-email-unsubscribe-v1",
		gracePeriod: 365 * 24 * time.Hour,
	}
	// The links in the mails about a case of a network name
	// (model/network_name_case_model.go), which are the only way in for a
	// claimant without an account. They work as long as the case is kept: 13
	// months after it closed, and an appeal can come up to 6 months after the
	// decision.
	DerivedKeyNetworkNameCase = &DerivedKeyPurpose{
		name:        "network_name_case",
		label:       "network-name-case",
		gracePeriod: 2 * 365 * 24 * time.Hour,
	}
	// The key in the mail that says a name waits for its claimant, for 30 days.
	// The 15 days more are for a key made that long before it is delivered.
	DerivedKeyNetworkNameTake = &DerivedKeyPurpose{
		name:        "network_name_take",
		label:       "network-name-take",
		gracePeriod: 45 * 24 * time.Hour,
	}
	// The hash that a caller of a network name's forms is counted under
	// (controller/network_name_controller.go). It is only made, never checked:
	// after another key takes over the counts begin again.
	DerivedKeyNetworkNameForm = &DerivedKeyPurpose{
		name:        "network_name_form",
		label:       "network-name-form",
		gracePeriod: time.Hour,
	}
)

func derivedKeyPurposes() []*DerivedKeyPurpose {
	return []*DerivedKeyPurpose{
		DerivedKeyValidatorClass,
		DerivedKeyOnboarding,
		DerivedKeyEmailUnsubscribe,
		DerivedKeyNetworkNameCase,
		DerivedKeyNetworkNameTake,
		DerivedKeyNetworkNameForm,
	}
}

// What the key that decided a check of a derived token is to its purpose.
type derivedKeyState string

const (
	// the key that signs now
	derivedKeySigning derivedKeyState = "signing"
	// a key that does not sign yet
	derivedKeyNext derivedKeyState = "next"
	// a key that stopped signing, within its grace period
	derivedKeyPrevious derivedKeyState = "previous"
	// refused: a key this process holds signed the token, and may not
	derivedKeyNotAllowed derivedKeyState = "not_allowed"
	// refused: signed with no key this process holds
	derivedKeyNone derivedKeyState = "none"
	// refused, and not checked against the keys that may not sign: the
	// second's checks were used up
	derivedKeyLimited derivedKeyState = "limited"
)

func derivedKeyStates() []derivedKeyState {
	return []derivedKeyState{derivedKeySigning, derivedKeyNext, derivedKeyPrevious, derivedKeyNotAllowed, derivedKeyNone, derivedKeyLimited}
}

var authDerivedTokenCheckCounter = newAuthDerivedTokenCheckCounter()

// Every series starts at zero, so its first count is an increase.
func newAuthDerivedTokenCheckCounter() *prometheus.CounterVec {
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "urnetwork",
			Subsystem: "auth",
			Name:      "derived_token_checks_total",
			Help:      "Checks of tokens signed with a derived key, by purpose and by what the key that decided is: signing, next or previous verified it; not_allowed is a held key that may not sign it, none no held key, limited not told apart (all three refused)",
		},
		[]string{"purpose", "key"},
	)
	for _, purpose := range derivedKeyPurposes() {
		for _, state := range derivedKeyStates() {
			counter.WithLabelValues(purpose.name, string(state))
		}
	}
	return counter
}

var authDerivedTokenKeyCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "derived_token_key_checks_total",
		Help:      "Checks of tokens signed with a derived key that a held key signed, by purpose, what the key is (signing, next, previous, not_allowed) and its kid",
	},
	[]string{"purpose", "key", "kid"},
)

func init() {
	prometheus.MustRegister(authDerivedTokenCheckCounter, authDerivedTokenKeyCounter)
}

// A key of one purpose.
type derivedKey struct {
	bytes []byte
	state derivedKeyState
	kid   string
}

// The key that signs purpose's tokens now.
func DerivedSigningKey(purpose *DerivedKeyPurpose) ([]byte, error) {
	return defaultByJwtKeyring.derivedSigningKey(purpose)
}

// Whether a key that may sign purpose's tokens signed one: matches is asked
// with each such key in turn, the signing key first, and says whether the
// token's MAC is that key's. matches must compare in constant time, and is also
// asked with keys whose tokens are refused, only to count them.
func VerifyDerived(purpose *DerivedKeyPurpose, matches func(key []byte) bool) bool {
	return defaultByJwtKeyring.verifyDerived(purpose, matches)
}

func (self *byJwtKeyring) derivedSigningKey(purpose *DerivedKeyPurpose) ([]byte, error) {
	for _, key := range self.freshKeys(self.settings.derivedKeyRefreshInterval).derivedKeys(purpose, self.settings) {
		if key.state == derivedKeySigning {
			return key.bytes, nil
		}
	}
	return nil, errors.New("no signing key")
}

func (self *byJwtKeyring) verifyDerived(purpose *DerivedKeyPurpose, matches func(key []byte) bool) bool {
	count := func(state derivedKeyState, kid string) {
		authDerivedTokenCheckCounter.WithLabelValues(purpose.name, string(state)).Inc()
		if kid != "" {
			authDerivedTokenKeyCounter.WithLabelValues(purpose.name, string(state), kid).Inc()
		}
	}
	verified := func(keys *byJwtKeys) bool {
		for _, key := range keys.derivedKeys(purpose, self.settings) {
			if matches(key.bytes) {
				count(key.state, key.kid)
				return true
			}
		}
		return false
	}
	keys := self.freshKeys(self.settings.derivedKeyRefreshInterval)
	if verified(keys) {
		return true
	}
	// a key version the vault gained since the last read
	self.reread(keys)
	if rereadKeys := self.heldKeys(); rereadKeys != keys {
		keys = rereadKeys
		if verified(keys) {
			return true
		}
	}

	if !self.derivedKeyRefusedChecks.take(self.settings.now()) {
		count(derivedKeyLimited, "")
		return false
	}
	for _, key := range keys.keys {
		// a key that verified nothing above: the keys that count, asked again,
		// refuse again
		if bytes := key.derive(purpose); bytes != nil && matches(bytes) {
			count(derivedKeyNotAllowed, key.kid)
			return false
		}
	}
	count(derivedKeyNone, "")
	return false
}

// The key derived for purpose; nil for a key none can be derived from. A key
// file's is the HMAC-SHA-256 of the purpose's label keyed by the private key's
// PKCS #8 encoding, a shared secret's that of the label in its own domain keyed
// by the secret.
func (self *byJwtKey) derive(purpose *DerivedKeyPurpose) []byte {
	if self.secret != nil {
		mac := hmac.New(sha256.New, self.secret)
		mac.Write([]byte(derivedKeySecretDomain + purpose.label))
		return mac.Sum(nil)
	}
	if self.privateKey == nil {
		return nil
	}
	der, err := x509.MarshalPKCS8PrivateKey(self.privateKey)
	if err != nil {
		return nil
	}
	mac := hmac.New(sha256.New, der)
	mac.Write([]byte(purpose.label))
	return mac.Sum(nil)
}

// The keys that may sign purpose's tokens now, the signing key first.
func (self *byJwtKeys) derivedKeys(purpose *DerivedKeyPurpose, settings *byJwtKeyringSettings) []*derivedKey {
	now, signingDelay := settings.now(), settings.signingDelay
	derivedKeys := []*derivedKey{}
	add := func(key *byJwtKey, state derivedKeyState) {
		if bytes := key.derive(purpose); bytes != nil {
			derivedKeys = append(derivedKeys, &derivedKey{bytes: bytes, state: state, kid: key.kid})
		}
	}

	tokenKeys, webKeys, secretKeys := []*byJwtKey{}, []*byJwtKey{}, []*byJwtKey{}
	for _, key := range self.keys {
		switch {
		case key.retired:
		case key.secret != nil:
			if !key.signFrom.IsZero() {
				secretKeys = append(secretKeys, key)
			}
		case isPairKey(key):
			// it derives no key and replaces none
		case key.webKey:
			webKeys = append(webKeys, key)
		default:
			tokenKeys = append(tokenKeys, key)
		}
	}
	if len(tokenKeys) == 0 {
		tokenKeys, webKeys = webKeys, nil
	}

	signingKey := classicalSigningKeyOf(tokenKeys, now, signingDelay)
	if signingKey != nil {
		add(signingKey, derivedKeySigning)
	}
	for i, key := range tokenKeys {
		if key == signingKey {
			continue
		}
		takeovers := []derivedKeyTakeover{}
		for j, otherKey := range tokenKeys {
			// ecdsa before rsa, then vault order (classicalSigningKeyOf)
			if otherRsa := isRsaKey(otherKey); otherRsa != isRsaKey(key) && !otherRsa || otherRsa == isRsaKey(key) && j < i {
				takeovers = append(takeovers, derivedKeyTakeover{
					time:          otherKey.modifyTime.Add(signingDelay),
					firstReadTime: otherKey.firstReadTime,
				})
			}
		}
		if state, ok := purpose.replacedKeyState(takeovers, now, settings.derivedKeyRolloutPeriod); ok {
			add(key, state)
		}
	}
	if webKey := classicalSigningKeyOf(webKeys, now, signingDelay); webKey != nil && now.Before(purpose.webKeyEndTime) {
		add(webKey, derivedKeyPrevious)
	}
	for _, key := range secretKeys {
		takeovers := []derivedKeyTakeover{}
		for _, otherKey := range secretKeys {
			if key.signFrom.Before(otherKey.signFrom) {
				takeovers = append(takeovers, derivedKeyTakeover{
					time:          otherKey.signFrom,
					firstReadTime: otherKey.firstReadTime,
				})
			}
		}
		if state, ok := purpose.replacedKeyState(takeovers, now, settings.derivedKeyRolloutPeriod); ok {
			add(key, state)
		}
	}
	return derivedKeys
}

// Another key that signs instead of a key from time on.
type derivedKeyTakeover struct {
	time time.Time
	// when this process first held the other key
	firstReadTime time.Time
}

// What a key that does not sign now is to the purpose, given every key that
// signs instead of it; false when its tokens are refused.
func (self *DerivedKeyPurpose) replacedKeyState(takeovers []derivedKeyTakeover, now time.Time, rolloutPeriod time.Duration) (derivedKeyState, bool) {
	state := derivedKeyNext
	for _, takeover := range takeovers {
		if now.Before(takeover.time) {
			continue
		}
		if !now.Before(takeover.time.Add(self.gracePeriod)) && !now.Before(takeover.firstReadTime.Add(rolloutPeriod)) {
			return "", false
		}
		state = derivedKeyPrevious
	}
	return state, true
}

func isRsaKey(key *byJwtKey) bool {
	_, ok := key.privateKey.(*rsa.PrivateKey)
	return ok
}

func isPairKey(key *byJwtKey) bool {
	_, ok := key.privateKey.(*byJwtPairPrivateKey)
	return ok
}

// Whether a key path of jwt.yml names a web certificate's key.
func isWebKeyPath(keyPath string) bool {
	return strings.HasPrefix(strings.TrimLeft(keyPath, "/"), webKeyPathPrefix)
}

// Bounds the checks of one kind a process makes a second. Safe for concurrent
// use.
type secondLimit struct {
	stateLock sync.Mutex
	// Non-positive allows none.
	maxPerSecond int
	// the unix second that count counts
	second int64
	count  int
}

// Takes one of the second's checks, and reports whether one was left.
func (self *secondLimit) take(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if second := now.Unix(); second != self.second {
		self.second = second
		self.count = 0
	}
	if self.maxPerSecond <= self.count {
		return false
	}
	self.count += 1
	return true
}

// Testing_DeriveKey derives the key of purpose that a process signing with
// privateKey uses, for tests outside this package.
func Testing_DeriveKey(purpose *DerivedKeyPurpose, privateKey crypto.PrivateKey) []byte {
	key := &byJwtKey{privateKey: privateKey}
	return key.derive(purpose)
}
