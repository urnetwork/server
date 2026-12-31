// The revoked sign-in token keys: public keys whose tokens are refused under a
// cause of their own. The vault jwt.yml names them, public halves only:
//
//	revoked_public_keys:
//	  - |
//	    -----BEGIN PUBLIC KEY-----
//	    ...
//	    -----END PUBLIC KEY-----
//
// A token that no key of the keyring verifies is refused under the cause
// signature. One that a key of this list signed is refused under revoked_key
// instead (urnetwork_auth_jwt_rejections_total{cause="revoked_key"}).
//
// The list never makes a token acceptable. It is read only for a token that
// every key the keyring holds has refused already, and its answer only chooses
// the cause of that refusal: the caller gets the same error either way. A key
// that jwt.yml lists as a token key and here is a token key: it verifies.
//
// The cost of a refusal stays bounded. A refused token is checked against one
// revoked key at most, and a process makes at most revokedKeyMaxChecksPerSecond
// checks a second; past that, a refused token counts as signature, and in
// urnetwork_auth_jwt_revoked_key_checks_total{result="limited"}. The one key is
// the revoked key the token names by kid, else one of the token's algorithm,
// each in turn when several share it.
//
// A shared secret (`hs512_keys`) has no public half, so it cannot be listed.
package session

import (
	"crypto"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
)

// The results of checking a refused token against the revoked keys.
const (
	// a revoked key signed it
	byJwtRevokedKeyMatch = "match"
	// the revoked key it was checked against did not sign it
	byJwtRevokedKeyNoMatch = "no_match"
	// not checked: the second's checks were used up
	byJwtRevokedKeyLimited = "limited"
)

var authRevokedKeyCheckCounter = newAuthRevokedKeyCheckCounter()

// Every result starts at zero, so its first count is an increase.
func newAuthRevokedKeyCheckCounter() *prometheus.CounterVec {
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "urnetwork",
			Subsystem: "auth",
			Name:      "jwt_revoked_key_checks_total",
			Help:      "Refused tokens that could have been signed with a revoked key, by the result of the one check: match, no_match, or limited (not checked, the second's checks were used up)",
		},
		[]string{"result"},
	)
	for _, result := range []string{byJwtRevokedKeyMatch, byJwtRevokedKeyNoMatch, byJwtRevokedKeyLimited} {
		counter.WithLabelValues(result)
	}
	return counter
}

func init() {
	prometheus.MustRegister(authRevokedKeyCheckCounter)
}

// A public key whose tokens are refused.
type byJwtRevokedKey struct {
	publicKey crypto.PublicKey
	// the one JOSE algorithm the key verified (byJwtAlgorithm*)
	algorithm string
	kid       string
}

// The revoked keys as jwt.yml listed them.
type byJwtRevokedKeys struct {
	// the entries read, so an unchanged list is not parsed again
	sources []string
	keys    []*byJwtRevokedKey
}

// The revoked keys of settings, or previous when the list is unchanged or
// cannot be read. An entry that is no usable public key is skipped, and the log
// names its position and what is wrong, never its text: a private key pasted
// here by mistake must not reach the log.
func readByJwtRevokedKeys(settings *byJwtKeyringSettings, previous *byJwtRevokedKeys) *byJwtRevokedKeys {
	if settings.revokedPublicKeys == nil {
		return previous
	}
	sources, err := settings.revokedPublicKeys()
	if err != nil {
		glog.Errorf("[jwt]could not read revoked_public_keys. err = %s\n", err)
		return previous
	}
	if previous != nil && slices.Equal(previous.sources, sources) {
		return previous
	}
	revokedKeys := &byJwtRevokedKeys{
		sources: sources,
	}
	for i, source := range sources {
		key, err := parseByJwtRevokedKey(source)
		if err != nil {
			glog.Errorf("[jwt]could not load revoked_public_keys[%d]. err = %s\n", i, err)
			continue
		}
		if slices.ContainsFunc(revokedKeys.keys, func(listedKey *byJwtRevokedKey) bool { return listedKey.kid == key.kid }) {
			// listed twice: held once
			continue
		}
		glog.Infof("[jwt]loaded revoked key %s\n", key.kid)
		revokedKeys.keys = append(revokedKeys.keys, key)
	}
	return revokedKeys
}

// A pem PUBLIC KEY (pkix) of a kind that signs tokens. The error says what is
// wrong, never what the entry holds.
func parseByJwtRevokedKey(source string) (*byJwtRevokedKey, error) {
	block, _ := pem.Decode([]byte(source))
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("not a pem PUBLIC KEY")
	}
	publicKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errors.New("not a pkix public key")
	}
	return newByJwtRevokedKey(publicKey)
}

func newByJwtRevokedKey(publicKey crypto.PublicKey) (*byJwtRevokedKey, error) {
	algorithm := byJwtPublicKeyAlgorithm(publicKey)
	if algorithm == "" {
		return nil, errors.New("not a key of a token algorithm")
	}
	kid, err := jwtKid(publicKey)
	if err != nil {
		return nil, errors.New("its kid cannot be computed")
	}
	return &byJwtRevokedKey{
		publicKey: publicKey,
		algorithm: algorithm,
		kid:       kid,
	}, nil
}

// Decides which refused tokens are checked against a revoked key, and against
// which one. Safe for concurrent use.
type byJwtRevokedKeyChecks struct {
	stateLock sync.Mutex
	// Non-positive checks none.
	maxChecksPerSecond int
	// the unix second that checkCount counts
	second     int64
	checkCount int
	// how many checks picked their key in turn
	turnCount uint64
}

// Takes one of the second's checks, and the turn among candidateCount keys.
func (self *byJwtRevokedKeyChecks) take(candidateCount int, now time.Time) (turn int, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if second := now.Unix(); second != self.second {
		self.second = second
		self.checkCount = 0
	}
	if self.maxChecksPerSecond <= self.checkCount {
		return 0, false
	}
	self.checkCount += 1
	if 1 < candidateCount {
		turn = int(self.turnCount % uint64(candidateCount))
		self.turnCount += 1
	}
	return turn, true
}

// Sets the bound and returns the one before.
func (self *byJwtRevokedKeyChecks) setMaxChecksPerSecond(maxChecksPerSecond int) (previous int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	previous = self.maxChecksPerSecond
	self.maxChecksPerSecond = maxChecksPerSecond
	return previous
}

// The parts of a token's header that choose its key. kid is any JSON value: one
// that is no string names no key.
type byJwtRevokedKeyHeader struct {
	Algorithm string `json:"alg"`
	Kid       any    `json:"kid"`
}

// Whether a revoked key signed jwtSigned, a token the held keys have refused.
// It verifies one signature at most, and reads the header alone, so a token
// whose claims do not decode is recognized too.
func (self *byJwtKeyring) signedWithRevokedKey(jwtSigned string) bool {
	revokedKeys := self.heldKeys().revokedKeys
	if revokedKeys == nil || len(revokedKeys.keys) == 0 {
		return false
	}
	parts := strings.Split(jwtSigned, ".")
	if len(parts) != 3 {
		return false
	}
	headerBytes, err := byJwtUnverifiedParser.DecodeSegment(parts[0])
	if err != nil {
		return false
	}
	var header byJwtRevokedKeyHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return false
	}
	candidates := []*byJwtRevokedKey{}
	for _, key := range revokedKeys.keys {
		if key.algorithm != header.Algorithm {
			// a key verifies its own algorithm only
			continue
		}
		if kid, ok := header.Kid.(string); ok && kid == key.kid {
			candidates = []*byJwtRevokedKey{key}
			break
		}
		candidates = append(candidates, key)
	}
	if len(candidates) == 0 {
		return false
	}
	signature, err := byJwtUnverifiedParser.DecodeSegment(parts[2])
	if err != nil {
		return false
	}

	turn, ok := self.revokedKeyChecks.take(len(candidates), self.settings.now())
	if !ok {
		authRevokedKeyCheckCounter.WithLabelValues(byJwtRevokedKeyLimited).Inc()
		return false
	}
	key := candidates[turn]
	signingString := jwtSigned[:strings.LastIndexByte(jwtSigned, '.')]
	if err := gojwt.GetSigningMethod(key.algorithm).Verify(signingString, signature, key.publicKey); err != nil {
		authRevokedKeyCheckCounter.WithLabelValues(byJwtRevokedKeyNoMatch).Inc()
		return false
	}
	authRevokedKeyCheckCounter.WithLabelValues(byJwtRevokedKeyMatch).Inc()
	return true
}

// Testing_RevokeByJwtPublicKey makes the process keyring hold publicKey as a
// revoked key, as if jwt.yml listed it, with maxChecksPerSecond in place of the
// process's own bound, and returns the function that restores both. For tests
// of the refusals through a service; a process reads its revoked keys from
// jwt.yml.
func Testing_RevokeByJwtPublicKey(publicKey crypto.PublicKey, maxChecksPerSecond int) func() {
	revokedKey, err := newByJwtRevokedKey(publicKey)
	if err != nil {
		panic(err)
	}
	keyring := defaultByJwtKeyring
	held := keyring.heldKeys()
	keys := held.withKeys()
	keys.revokedKeys = &byJwtRevokedKeys{
		keys: []*byJwtRevokedKey{revokedKey},
	}
	keyring.setKeys(keys)
	previousMaxChecksPerSecond := keyring.revokedKeyChecks.setMaxChecksPerSecond(maxChecksPerSecond)
	return func() {
		keyring.revokedKeyChecks.setMaxChecksPerSecond(previousMaxChecksPerSecond)
		// a copy: setKeys stamps the set it installs
		keyring.setKeys(held.withKeys())
	}
}
