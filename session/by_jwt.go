package session

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// see https://github.com/golang-jwt/jwt
// see https://golang-jwt.github.io/jwt/usage/create/
// the keys that sign and verify are held by the keyring (by_jwt_keyring.go)

// Successful key discovery is operational context, not an error signal.
// Keep every supported private-key encoding on the same severity path.
func logLoadedPrivateKey(keyType string, path string) {
	glog.Infof("[jwt]loaded %s key %q\n", keyType, path)
}

// How long a by_jwt lasts.
type ByJwtSettings struct {
	// The exp of every token but a strict_exp one, from its mint.
	//
	// Reverted from 24h to 30 days by team decision.
	//
	// The one-day value bounded stale authorization for a client that stays
	// online indefinitely, which is a real thing to want. It rested on
	// "conforming clients rotate by half-life" -- and that is true of the sdk
	// only since its lifetime-derived refresh landed on 2026-08-06 (at the
	// half-life then; between 40% and 50% of the lifetime since 2026-11-01). It
	// is not true of anything else holding a token: an app build older than
	// that, or any client issued a token it does not refresh.
	//
	// Those clients do not fail loudly at the deadline. They stay connected and
	// keep accepting connections while carrying nothing, so they look healthy
	// from every angle except an egress probe. Measured on beta: 95% probe
	// success under 12h of client age, 14% at 20-24h, and 0% past 24h across 270
	// attempts -- a fleet-wide blackhole on a 24h clock, invisible to everything
	// that was not probing egress.
	//
	// 30 days does not fix the non-refreshing client, it only makes the deadline
	// rare enough to notice. The durable protections are elsewhere and stay in
	// place: the sdk's rotation by half-life (between 40% and 50% of the
	// lifetime), and the server refusing to advertise a provider whose egress
	// health has aged out (ProviderEgressHealthMaxAge).
	// Shortening this again should wait until a client that ignores the deadline
	// is the exception rather than the rule.
	Expiry time.Duration
	// The exp of a strict_exp token, a sidecar's, from its mint: a copied token
	// outlives its theft by at most this (D-TEAM-14; owner decisions 103, 131).
	StrictExpiry time.Duration
	// The skew between clocks a token's exp, nbf and iat are read with, and that
	// a tagged credential's terminal horizon adds (AcceptUntil): 30 s. A
	// strict_exp token's exp takes none (validateStrictExp).
	ClockLeeway time.Duration
	// How long a network id repaired from a credential's user or client is kept
	// in Redis for the next repair (fixByJwt): 15 min.
	NetworkIdCacheTtl time.Duration
}

// The lifetimes every token is minted with.
func DefaultByJwtSettings() *ByJwtSettings {
	return &ByJwtSettings{
		Expiry:            30 * 24 * time.Hour,
		StrictExpiry:      7 * 24 * time.Hour,
		ClockLeeway:       30 * time.Second,
		NetworkIdCacheTtl: 15 * time.Minute,
	}
}

const (
	ByJwtIssuer          = "urnetwork:byjwt"
	ByJwtAudienceApi     = "urnetwork:api"
	ByJwtAudienceConnect = "urnetwork:connect"
)

// DerivedKeys returns one 32-byte HMAC key per held key file, bound to a
// purpose label, for signed tokens that must not need a vault secret of their
// own (the onboarding landing/feedback tokens). The classical signing key's
// (byJwtKeys.classicalSigningKey) comes first: sign with it, verify against
// each, so a token outlives a key rotation exactly as a jwt does, and a
// verifier that fails every key retries after RereadKeys. The derivation is
// HMAC-SHA256 over the purpose keyed by the private key's PKCS#8 encoding, so
// the private key itself never leaves this package. A shared secret derives
// none: these keys stay what they were before jwt.yml listed one (PQ plan G3
// moves only the sign-in tokens).
func DerivedKeys(purpose string) [][]byte {
	return derivedKeys(defaultByJwtKeyring, purpose)
}

// DerivedKeys of keyring.
func derivedKeys(keyring *byJwtKeyring, purpose string) [][]byte {
	keys := keyring.heldKeys()
	privateKeys := keys.privateKeysSigningFirst(keys.classicalSigningKey(keyring.settings.now(), keyring.settings.signingDelay))
	derived := make([][]byte, 0, len(privateKeys))
	for _, key := range privateKeys {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			continue
		}
		mac := hmac.New(sha256.New, der)
		mac.Write([]byte(purpose))
		derived = append(derived, mac.Sum(nil))
	}
	return derived
}

// RereadKeys reads the vault keys again, at most once per reread interval, and
// waits for a reread in progress (see byJwtKeyring); DerivedKeys then includes
// any key gained. A verifier of tokens signed with DerivedKeys calls it when no
// key verifies a token, so a key version the vault gained after this process
// read its keys verifies without a restart.
func RereadKeys() {
	keyring := defaultByJwtKeyring
	keyring.reread(keyring.heldKeys())
}

// jwtKid is a stable key id for a public key: the base64url (no padding) SHA-256
// of its PKIX DER encoding. The signer and verifier derive the same id from the
// same key, so it is used as the JOSE `kid` header to select the exact
// verification key instead of trying every key.
func jwtKid(publicKey crypto.PublicKey) (string, error) {
	if pairPublicKey, ok := publicKey.(*byJwtPairPublicKey); ok {
		return pairPublicKey.kid()
	}
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// publicKey returns the public key for a loaded private key.
func publicKey(byPrivateKey crypto.PrivateKey) crypto.PublicKey {
	return byPrivateKey.(interface{ Public() crypto.PublicKey }).Public()
}

// the bringyour authorization model is:
// Network
//
//	User
//	  Client
//
// Trust verification happens at the user level.
// A client is always tied to a user.
var ErrByJwtInactive = errors.New("Signed token is no longer active.")

type ByJwt struct {
	NetworkId    server.Id  `json:"network_id,omitempty"`
	NetworkName  string     `json:"network_name,omitempty"`
	UserId       server.Id  `json:"user_id,omitempty"`
	CreateTime   time.Time  `json:"create_time,omitempty"`
	DeviceId     *server.Id `json:"device_id,omitempty"`
	ClientId     *server.Id `json:"client_id,omitempty"`
	SessionId    *server.Id `json:"session_id,omitempty"`
	RootClientId *server.Id `json:"root_client_id,omitempty"`
	// Deprecated: always false for new tokens. Field kept for backward compat with existing guest JWTs.
	GuestMode bool `json:"guest_mode,omitempty"`
	Pro       bool `json:"pro,omitempty"`
	// identity roles and principal, assigned at client or auth code creation.
	// The values have no meaning to the network.
	Roles     []string `json:"roles,omitempty"`
	Principal string   `json:"principal,omitempty"`
	// a lag.dev guest's credential (lag.dev/PLAN.md A1). The api accepts it
	// only on the lag routes the guest needs and refuses it on every other
	// route, and the connect transport refuses it, so a guest is never a vpn
	// client (session/AUTH.md §1). Set when the guest is created; renewal and
	// every credential derived from it keep it.
	LagGuest bool `json:"lag_guest,omitempty"`
	// a sidecar-held credential (§7.4, D-TEAM-14). It lasts
	// ByJwtSettings.StrictExpiry and ends at its exp whatever reject_expired or
	// AcceptUntil say, it reaches only the routes api.strictExpRoutes names, and
	// it renews and mints only with a proof of its ClientKey. Set from the
	// client's owner row at mint; renewal and every credential derived from it
	// keep it.
	StrictExp bool `json:"strict_exp,omitempty"`
	// the client's owner row marks it admin_refused (§7.4; owner decision 291):
	// it administers nothing in its network. Set from the owner row at mint, as
	// strict_exp and declares_no_egress are; renewal, bind's re-mint and every
	// credential derived from it keep it. Additive: api's admin gate reads the
	// row (model.ClientRefusesAdmin), never this claim, and what reads it is a
	// holder of a token it did not mint, a daemon's Pair, which requires it
	// beside strict_exp before it sends anything (D-CORE-7). A client with no
	// mark carries no claim.
	AdminRefused bool `json:"admin_refused,omitempty"`
	// the client declares it provides no egress (§20.8): connect reads it here,
	// so it needs no query to keep the client out of the concurrent and create
	// caps and refuse it Public contracts. Set from the client's owner row at
	// mint; renewal and every credential derived from it, window clients
	// included, keep it.
	DeclaresNoEgress bool `json:"declares_no_egress,omitempty"`
	// the client is an egress window a sidecar minted for its compute tools
	// (QD-1421, owner decision 797; DESIGN.md 20.8): a child of the sidecar's
	// own client whose owner row carries no no-egress declaration, so its
	// Public contracts pass where the sidecar's own client and its other windows
	// are refused. Set at mint from the request the owner row confirms;
	// renewal and every credential derived from it keep it.
	EgressWindow bool `json:"egress_window,omitempty"`
	// the API key this credential descends from through an auth code. The
	// credential ends when the key is removed (ValidateByJwtState). A credential
	// minted by the key itself, a client token of an embed backend, has none:
	// that client outlives a rotation of the backend's key, as it always has.
	// Set at /auth/code-login; renewal and every credential derived from it keep
	// it.
	ApiKeyId *server.Id `json:"api_key_id,omitempty"`
	// a team member's credential (§7.5, TEAM-M6-02): the member_id of
	// UserId's membership in NetworkId, new per join, so a removal and a
	// re-invite never revive a credential of the earlier membership. The state
	// check reads network_member's row for it, never network.admin_user_id,
	// which in a team is a synthetic owner of record (D-TEAM-2). Nil in a
	// personal network, whose one member is its owner's user. Set when the
	// credential is minted for the membership; renewal and every credential
	// derived from it keep it.
	MemberId *server.Id `json:"member_id,omitempty"`
	// The original Team sign-in completed its own IdP callback. Renewal preserves
	// this signed claim even when session tracking is disabled.
	TeamSso bool `json:"team_sso,omitempty"`
	// a limited sign-in's credential (limited_sign_in.go): refused the acts that
	// ask for a recent sign-in. Set at POST /auth/network-refresh when the caller
	// asks for it; a sign-in code, a switch to another network, a renewal and
	// every credential derived from it keep it. A sidecar's credential carries
	// none.
	Limited bool `json:"limited,omitempty"`
	// a terminal's sign-in, which ends at its exp and makes no other credential
	// but the one for another network (terminal_sign_in.go)
	Terminal bool `json:"terminal,omitempty"`
	// whether UR Pro raises the network's concurrent client limit: true for a
	// network on the free plan without an Embed allowance, false for a Pro
	// network or an Embed allowance (model.ClientLimitUpgradeClaim). Set on
	// the client tokens auth-client mints and on every client token renewal;
	// nil on a token minted before it. The apps' sdk offers the upgrade for a
	// client limit hold only when it is true (sdk client_limit_status.go). The
	// server never reads it: admission reads the plan live.
	ClientLimitUpgrade *bool `json:"client_limit_upgrade,omitempty"`
	gojwt.RegisteredClaims
	// the session this mint starts, when the mint chose SessionId itself
	// (session_mint.go). Never signed or serialized, and not carried by a
	// renewal or a copy.
	mintStart *sessionMintStart
	// the session a renewal carries from its presented credential, with the
	// earliest expiry along the way: a horizon the session's registration
	// already covers (session_mint_unextended.go). Never signed or
	// serialized; kept by a copy.
	carried *carriedSession
	// RootClientId was resolved from the client's rows in this mint's
	// transaction (AssociateSessionClientInTx), so the mint may project the
	// client into its revocation record (projectMintedRevocationRecordInTx).
	// Never signed or serialized, and not carried by a renewal or a copy.
	mintRootResolved bool
	// the algorithm the token's signature verified under (byJwtAlgorithm*), set
	// when the keyring verifies it, for the classical stop. Never signed or
	// serialized; kept by a copy, not carried by a renewal. Empty on a token
	// that was minted or read without verification.
	verifiedAlgorithm string
}

func newRegisteredClaims(userId server.Id, strictExp bool) gojwt.RegisteredClaims {
	settings := DefaultByJwtSettings()
	expiry := settings.Expiry
	if strictExp {
		expiry = settings.StrictExpiry
	}
	now := server.NowUtc()
	return gojwt.RegisteredClaims{
		Issuer:    ByJwtIssuer,
		Subject:   userId.String(),
		Audience:  gojwt.ClaimStrings{ByJwtAudienceApi, ByJwtAudienceConnect},
		ExpiresAt: gojwt.NewNumericDate(now.Add(expiry)),
		NotBefore: gojwt.NewNumericDate(now),
		IssuedAt:  gojwt.NewNumericDate(now),
		ID:        server.NewId().String(),
	}
}

func NewByJwt(
	networkId server.Id,
	userId server.Id,
	networkName string,
	guestMode bool,
	pro bool,
) *ByJwt {
	if networkId == (server.Id{}) {
		panic(fmt.Errorf("network_id must be set"))
	}
	if userId == (server.Id{}) {
		panic(fmt.Errorf("user_id must be set"))
	}

	// glog.Infof("Creating ByJwt for network_id=%s, user_id=%s, guest_mode=%v, pro=%v", networkId, userId, guestMode, pro)

	return NewByJwtWithCreateTime(
		networkId,
		userId,
		networkName,
		server.NowUtc(),
		guestMode,
		pro,
	)
}

func NewByJwtWithCreateTime(
	networkId server.Id,
	userId server.Id,
	networkName string,
	createTime time.Time,
	guestMode bool,
	pro bool,
) *ByJwt {
	if networkId == (server.Id{}) {
		panic(fmt.Errorf("network_id must be set"))
	}
	if userId == (server.Id{}) {
		panic(fmt.Errorf("user_id must be set"))
	}

	return &ByJwt{
		NetworkId:   networkId,
		UserId:      userId,
		NetworkName: networkName,
		GuestMode:   guestMode,
		Pro:         pro,
		// round here so that the string representation in the jwt does not lose information
		CreateTime:       server.CodecTime(createTime),
		RegisteredClaims: newRegisteredClaims(userId, false),
	}
}

// rejectMissingExpiration gates the registered-claims hardening. Tokens
// minted before the hardening carry none of the registered claims
// (exp/iss/aud/sub/jti/nbf/iat), so rejecting on absence cuts off every
// credential issued before the cutover at once. Until vault auth.yml sets
// reject_missing_expiration: true, absent claims are tolerated and only the
// claims present on a token are validated, giving the fleet time to
// re-issue credentials through normal refresh. The vault value is read once
// per process; changing it requires a restart.
var rejectMissingExpirationOverride atomic.Pointer[bool]

var vaultRejectMissingExpiration = sync.OnceValue(loadRejectMissingExpiration)

func loadRejectMissingExpiration() bool {
	return loadAuthSettingBool("reject_missing_expiration")
}

func rejectMissingExpiration() bool {
	if value := rejectMissingExpirationOverride.Load(); value != nil {
		return *value
	}
	return vaultRejectMissingExpiration()
}

// Testing_SetRejectMissingExpiration forces the gate for tests, bypassing the
// vault setting. The returned pop restores the previous override.
func Testing_SetRejectMissingExpiration(value bool) func() {
	previous := rejectMissingExpirationOverride.Swap(&value)
	return func() {
		rejectMissingExpirationOverride.Store(previous)
	}
}

// rejectExpired gates enforcement of a token's expiration when one is
// present. Pre-hardening deploys never checked expiry, so clients hold
// credentials whose exp passed long ago and refresh on their own schedule.
// Until vault auth.yml sets reject_expired: true, a passed exp is tolerated
// and logged, giving those clients time to refresh. Independent of
// reject_missing_expiration: that gate decides whether exp must be present,
// this one decides whether a passed exp is fatal.
var rejectExpiredOverride atomic.Pointer[bool]

var vaultRejectExpired = sync.OnceValue(loadRejectExpired)

func loadRejectExpired() bool {
	return loadAuthSettingBool("reject_expired")
}

func rejectExpired() bool {
	if value := rejectExpiredOverride.Load(); value != nil {
		return *value
	}
	return vaultRejectExpired()
}

// Testing_SetRejectExpired forces the reject_expired gate for tests,
// bypassing the vault setting. The returned pop restores the previous
// override.
func Testing_SetRejectExpired(value bool) func() {
	previous := rejectExpiredOverride.Swap(&value)
	return func() {
		rejectExpiredOverride.Store(previous)
	}
}

// loadAuthSettingBool reads a bool key from vault auth.yml. A missing file or
// key means false.
func loadAuthSettingBool(key string) bool {
	authResource, err := server.Vault.SimpleResource("auth.yml")
	if err != nil {
		return false
	}
	if values := authResource.Bool(key); len(values) == 1 {
		return values[0]
	}
	return false
}

// AuthRejectionCause is the bounded reason a credential was refused. A
// rejection is driven entirely by client-supplied input, so it is counted
// rather than logged: a per-occurrence log line at default verbosity hands
// any client — or any retry loop — a way to spam the logs. The counter is
// the lossless rate signal; the matching detail line is emitted at V(1) for
// diagnosis, where the operator opts into the volume.
type AuthRejectionCause string

const (
	AuthRejectionSignature          AuthRejectionCause = "signature"
	AuthRejectionExpired            AuthRejectionCause = "expired"
	AuthRejectionNotYetValid        AuthRejectionCause = "not_yet_valid"
	AuthRejectionUsedBeforeIssued   AuthRejectionCause = "used_before_issued"
	AuthRejectionMissingClaims      AuthRejectionCause = "missing_claims"
	AuthRejectionInvalidClaims      AuthRejectionCause = "invalid_claims"
	AuthRejectionUnresolvedIdentity AuthRejectionCause = "unresolved_identity"
	AuthRejectionMissingToken       AuthRejectionCause = "missing_token"
	AuthRejectionClientRequired     AuthRejectionCause = "client_required"
	AuthRejectionNoActiveRow        AuthRejectionCause = "no_active_row"
	AuthRejectionCredentialRotated  AuthRejectionCause = "credential_rotated"
	// a token signed with an ECDSA or RSA key after the classical stop
	// (byJwtKeyringSettings.classicalKeyStopTime)
	AuthRejectionClassicalKey AuthRejectionCause = "classical_key"
)

// AuthLegacyAcceptCause is the bounded reason a credential was accepted only
// because a migration gate is off. Each counter going to zero is the signal
// that the matching auth.yml gate can be flipped on.
type AuthLegacyAcceptCause string

const (
	AuthLegacyMissingExpiration AuthLegacyAcceptCause = "missing_expiration"
	AuthLegacyExpired           AuthLegacyAcceptCause = "expired"
	// M0's log-only days of D-TEAM-14 counted a strict_exp token past its exp
	// as "strict_expired". Since M1 validateStrictExp refuses one before any
	// gate is read, so no strict_exp token is a legacy accept.
)

// AuthCredentialKind is the bounded kind of a credential a migration gate let
// through: a network token (the network's sign-in token, with no client) or a
// client token. A client token refreshes between 40% and 50% of its lifetime,
// so its legacy accepts fade on their own; a network token renews only at
// POST /auth/network-refresh, so its count is the one that decides when
// reject_expired can be flipped on.
type AuthCredentialKind string

const (
	AuthCredentialNetwork AuthCredentialKind = "network"
	AuthCredentialClient  AuthCredentialKind = "client"
)

func authCredentialKind(byJwt *ByJwt) AuthCredentialKind {
	if byJwt.ClientId != nil {
		return AuthCredentialClient
	}
	return AuthCredentialNetwork
}

// AuthKeyState is what the key that verified a token is to this process.
type AuthKeyState string

const (
	// the key this process signs with now
	AuthKeySigning AuthKeyState = "signing"
	// another key jwt.yml lists
	AuthKeyListed AuthKeyState = "listed"
	// a key jwt.yml no longer lists, which verifies until this process restarts
	AuthKeyRetired AuthKeyState = "retired"
	// the token names no held key, and one of them verified it
	AuthKeyUnnamed AuthKeyState = "unnamed"
)

var authRejectionCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "jwt_rejections_total",
		Help:      "Credential rejections partitioned by a bounded cause class",
	},
	[]string{"cause"},
)

var authLegacyAcceptCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "jwt_legacy_accepts_total",
		Help:      "Credentials accepted only because an auth.yml migration gate is off, by cause and credential kind (network or client)",
	},
	[]string{"cause", "kind"},
)

// Counts each token verified in full, by the key that verified it: its
// algorithm, what it is to the process, and its kid, a public key's hash or a
// shared secret's one-way kid (jwtSecretKid), which the token names unless key
// is unnamed. A token answered from the verified claims cache is not counted
// again: a process counts a token it sees often about once per cache age. A
// key other than the signing one can be taken out of jwt.yml once its counts
// fall to what may be signed out. The count is of signatures, before the claims
// and state checks, so tokens of removed clients are in it. The kids are the
// held keys', so the label is bounded by them.
var authKeyVerificationCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "jwt_key_verifications_total",
		Help:      "Tokens whose signature was verified in full, by signing algorithm, by what the verifying key is to the process (signing, listed, retired or unnamed: the token names no held key), by credential kind and by the verifying key's kid",
	},
	[]string{"algorithm", "key", "kind", "kid"},
)

func init() {
	prometheus.MustRegister(authRejectionCounter, authLegacyAcceptCounter, authKeyVerificationCounter)
}

// A definitive credential refusal with its caller-facing message, distinct from
// an unavailable dependency so an authorization lease can tell an answer from
// a failed check.
type byJwtRejection struct {
	message string
	// why, for a reader inside the server; the message never says
	cause AuthRejectionCause
}

func (self *byJwtRejection) Error() string {
	return self.message
}

// rejectByJwt counts a rejection, emits its detail at V(1), and returns the
// opaque caller-facing error. The detail never reaches the default log level:
// see AuthRejectionCause.
func rejectByJwt(cause AuthRejectionCause, detailFormat string, args ...any) error {
	authRejectionCounter.WithLabelValues(string(cause)).Inc()
	if glog.V(1) {
		glog.Infof("[jwt]reject %s: %s\n", cause, fmt.Sprintf(detailFormat, args...))
	}
	return &byJwtRejection{message: "Could not verify signed token.", cause: cause}
}

// rejectByJwtClaims is rejectByJwt for the claims-shape failures, which
// return a distinct caller-facing message.
func rejectByJwtClaims(cause AuthRejectionCause, detailFormat string, args ...any) error {
	authRejectionCounter.WithLabelValues(string(cause)).Inc()
	if glog.V(1) {
		glog.Infof("[jwt]reject %s: %s\n", cause, fmt.Sprintf(detailFormat, args...))
	}
	return &byJwtRejection{message: "Invalid signed token claims.", cause: cause}
}

func ParseByJwt(ctx context.Context, jwtSigned string) (*ByJwt, error) {
	return ParseByJwtForAudience(ctx, jwtSigned, ByJwtAudienceApi)
}

// Decodes a token and verifies its signature and signing method with the
// keyring, without validating claims. The token's `kid` selects the
// verification key when the keyring holds it, and that key verifies only a
// token of its own algorithm (byJwtKey.algorithm): a token whose algorithm is
// not its key's is refused, so an HS512 token never verifies against a public
// key, and an ECDSA or RSA token never against a shared secret. A token that
// names no held key is tried against every held key file of its algorithm, so
// an absent or unknown kid never changes which classical tokens verify; an
// HS512 token verifies only under the shared secret it names. When the token
// names a kid the keyring does not hold, or names none and no held key of its
// algorithm verifies it, the keyring rereads the vault (at most once per
// reread interval) and the token is verified once more if a key was gained: it
// may be signed with a key the vault gained after this process read its keys.
// The token is parsed directly into the ByJwt struct (a gojwt.Claims via its
// embedded RegisteredClaims) to avoid a MapClaims map plus a json
// marshal/unmarshal round-trip on every request.
//
// A token this keyring verified before answers from its verified claims cache
// (by_jwt_verified_cache.go) with a copy of the claims it decoded to, and a
// token verified now is remembered. The result is the caller's to change.
func parseByJwtSigned(keyring *byJwtKeyring, jwtSigned string) (*ByJwt, error) {
	byJwt, _, err := parseByJwtSignedVerification(keyring, jwtSigned)
	return byJwt, err
}

// parseByJwtSigned, with the verification when the token was verified in full
// now; nil when the verified claims cache answered.
func parseByJwtSignedVerification(keyring *byJwtKeyring, jwtSigned string) (*ByJwt, *byJwtVerification, error) {
	keys := keyring.heldKeys()
	if byJwt := keyring.verifiedCache.lookup(jwtSigned, keys.removalGeneration); byJwt != nil {
		return byJwt.clone(), nil, nil
	}
	byJwt, verification, err := verifyByJwtSigned(keyring, keys, jwtSigned)
	if err != nil {
		return nil, nil, err
	}
	byJwt.verifiedAlgorithm = verification.key.algorithm
	authKeyVerificationCounter.WithLabelValues(
		verification.key.algorithm,
		string(keyring.keyState(verification.keys, verification.key, verification.named)),
		string(authCredentialKind(byJwt)),
		verification.key.kid,
	).Inc()
	keyring.verifiedCache.store(jwtSigned, byJwt, verification.keys.removalGeneration)
	return byJwt, verification, nil
}

// The algorithms a token may be signed with: each held key's.
var byJwtValidMethods = []string{
	byJwtAlgorithmHs512,
	byJwtAlgorithmEs256,
	byJwtAlgorithmEs384,
	byJwtAlgorithmEs512,
	byJwtAlgorithmRs512,
}

// A token's key named by a kid under another algorithm.
var errByJwtKeyAlgorithm = errors.New("the key the kid names verifies another algorithm")

// A token no held key verifies.
var errByJwtNoKey = errors.New("no held key verifies the token")

// How a token verified: the key, the key set holding it, and whether the
// token's kid named the key.
type byJwtVerification struct {
	key   *byJwtKey
	keys  *byJwtKeys
	named bool
}

// The verification of parseByJwtSigned against keys, rereading once as it
// describes. The admin_refused claim and the signing algorithm must agree
// (§7.8): a pair token verifies only under a held pair and only with
// admin_refused set (verifyByJwtPair), and a token of any other algorithm
// (verifyByJwtSingle) never carries it.
func verifyByJwtSigned(keyring *byJwtKeyring, keys *byJwtKeys, jwtSigned string) (*ByJwt, *byJwtVerification, error) {
	if byJwtSignedAlg(jwtSigned) == byJwtAlgPair {
		byJwt, verification, kidMissed, err := verifyByJwtPair(keys, jwtSigned)
		if err != nil && kidMissed && errors.Is(err, gojwt.ErrTokenSignatureInvalid) && keyring.reread(keys) {
			byJwt, verification, _, err = verifyByJwtPair(keyring.heldKeys(), jwtSigned)
		}
		if err != nil {
			return nil, nil, err
		}
		return byJwt, verification, nil
	}
	byJwt, verification, err := verifyByJwtSingle(keyring, keys, jwtSigned)
	if err != nil {
		return nil, nil, err
	}
	if byJwt.AdminRefused {
		return nil, nil, fmt.Errorf("%w: an admin_refused token signed with a single key", gojwt.ErrTokenSignatureInvalid)
	}
	return byJwt, verification, nil
}

// The protected header's alg, "" when the token does not decode that far.
func byJwtSignedAlg(jwtSigned string) string {
	headerSegment, _, ok := strings.Cut(jwtSigned, ".")
	if !ok {
		return ""
	}
	headerBytes, err := gojwt.NewParser().DecodeSegment(headerSegment)
	if err != nil {
		return ""
	}
	var header map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return ""
	}
	alg, _ := header[gojwt.HeaderAlgorithm].(string)
	return alg
}

// Verifies a pair token under keys' pairs: the one its kid names, else each.
// A kid that names a held key of another algorithm (a single key or a shared
// secret) refuses the token. kidMissed when the kid named no held pair.
func verifyByJwtPair(keys *byJwtKeys, jwtSigned string) (*ByJwt, *byJwtVerification, bool, error) {
	byJwt := &ByJwt{}
	token, parts, err := gojwt.NewParser().ParseUnverified(jwtSigned, byJwt)
	if err != nil {
		return nil, nil, false, err
	}
	if token.Header[gojwt.HeaderAlgorithm] != byJwtAlgPair || !byJwt.AdminRefused {
		return nil, nil, false, gojwt.ErrTokenSignatureInvalid
	}
	kid, ok := token.Header["kid"].(string)
	if !ok && token.Header["kid"] != nil {
		return nil, nil, false, fmt.Errorf("%w: kid is not a string", gojwt.ErrTokenMalformed)
	}

	signingString := parts[0] + "." + parts[1]
	candidates := keys.algorithmKeys[byJwtAlgPair]
	named := false
	if key, ok := keys.kidKeys[kid]; ok && kid != "" {
		if key.algorithm != byJwtAlgPair {
			// a single key's or a shared secret's kid on a pair token
			return nil, nil, false, gojwt.ErrTokenSignatureInvalid
		}
		candidates = []*byJwtKey{key}
		named = true
	}
	for _, key := range candidates {
		// Use the session verifier even when OAuth registered its method for the same alg.
		if byJwtPairMethod.Verify(signingString, token.Signature, key.publicKey) == nil {
			return byJwt, &byJwtVerification{key: key, keys: keys, named: named}, false, nil
		}
	}
	return nil, nil, !named, gojwt.ErrTokenSignatureInvalid
}

// The single-key verification: verifyByJwtSigned's for any alg but the pair's.
func verifyByJwtSingle(keyring *byJwtKeyring, keys *byJwtKeys, jwtSigned string) (*ByJwt, *byJwtVerification, error) {
	parserOptions := []gojwt.ParserOption{
		gojwt.WithValidMethods(byJwtValidMethods),
		gojwt.WithoutClaimsValidation(),
	}
	// missed: a key the vault gained since keys were read may verify the token
	parse := func(keys *byJwtKeys) (byJwt *ByJwt, verification *byJwtVerification, missed bool, err error) {
		// the parser calls this only for a token that decodes and whose
		// algorithm is a valid method
		keyFunc := func(token *gojwt.Token) (any, error) {
			algorithm := token.Method.Alg()
			kid, hasKid := token.Header["kid"].(string)
			if hasKid {
				if key, ok := keys.kidKeys[kid]; ok {
					// a kid names one exact key, which verifies its own
					// algorithm only; a mismatch is no rotation, so no reread
					if key.algorithm != algorithm {
						return nil, errByJwtKeyAlgorithm
					}
					verification = &byJwtVerification{key: key, keys: keys, named: true}
					return key.verificationKey(), nil
				}
			}
			if algorithm == byJwtAlgorithmHs512 {
				// a shared secret verifies only a token that names it; a kid
				// it does not hold may be a secret the vault gained
				missed = hasKid
				return nil, errByJwtNoKey
			}
			missed = true
			// the key file of the token's algorithm that verifies it, so its
			// count names the key
			signingString := token.Raw[:strings.LastIndexByte(token.Raw, '.')]
			for _, key := range keys.algorithmKeys[algorithm] {
				if token.Method.Verify(signingString, token.Signature, key.verificationKey()) == nil {
					verification = &byJwtVerification{key: key, keys: keys, named: false}
					return key.verificationKey(), nil
				}
			}
			return nil, errByJwtNoKey
		}
		byJwt = &ByJwt{}
		_, err = gojwt.ParseWithClaims(jwtSigned, byJwt, keyFunc, parserOptions...)
		return
	}

	byJwt, verification, missed, err := parse(keys)
	if err != nil && missed && keyring.reread(keys) {
		byJwt, verification, _, err = parse(keyring.heldKeys())
	}
	if err != nil {
		return nil, nil, err
	}
	return byJwt, verification, nil
}

// The classical stop (PQ plan G3): refuses only while this process signs with
// a shared secret, so it never refuses what this process would sign. A pair's
// token (admin_refused, §7.8) carries an ML-DSA-65 signature and is no
// classical token.
func (self *byJwtKeyring) refusesClassical(byJwt *ByJwt, now time.Time) bool {
	stopTime := self.settings.classicalKeyStopTime
	return !stopTime.IsZero() && !now.Before(stopTime) &&
		byJwt.verifiedAlgorithm != byJwtAlgorithmHs512 && byJwt.verifiedAlgorithm != byJwtAlgPair && self.signsWithSecret()
}

// ParseByJwtForAudience verifies the signature and the registered lifetime
// and identity claims. API and connect use distinct expected audiences even
// though current client credentials are deliberately minted for both.
//
// Tokens minted before the claims hardening carry no registered claims.
// While the auth.yml reject_missing_expiration gate is off, absent claims
// are tolerated and only the claims present on a token are validated; while
// the reject_expired gate is off, a present-but-passed expiration is
// tolerated too. A wrong claim value (issuer, audience, subject, not-before)
// is rejected in every mode, and the signature is always enforced. A strict_exp
// token answers to neither gate: see validateStrictExp.
//
// The claims policy is enforced manually below rather than with parser
// options because gojwt validates exp whenever it is present, with no option
// to tolerate it; the parser layer checks decoding, the signature, and the
// signing method only.
func ParseByJwtForAudience(ctx context.Context, jwtSigned string, audience string) (*ByJwt, error) {
	return parseByJwtForAudience(ctx, defaultByJwtKeyring, jwtSigned, audience)
}

// ParseByJwtForAudience, verifying with keyring.
func parseByJwtForAudience(ctx context.Context, keyring *byJwtKeyring, jwtSigned string, audience string) (*ByJwt, error) {
	if audience == "" {
		return nil, errors.New("Missing JWT audience.")
	}
	rejectMissing := rejectMissingExpiration()

	byJwt, verification, err := parseByJwtSignedVerification(keyring, jwtSigned)
	if err != nil {
		// the caller-facing error stays opaque; the reason (malformed token
		// vs bad signature) is only visible server-side
		return nil, rejectByJwt(AuthRejectionSignature, "parse err = %v", err)
	}
	keyringNow := keyring.settings.now()
	if verification != nil {
		keyring.appVerificationCounts.count(
			verification.key.algorithm,
			byJwtAge(byJwt, keyringNow),
			authCredentialKind(byJwt),
			verificationClientInfo(ctx),
			keyringNow,
		)
	}
	if keyring.refusesClassical(byJwt, keyringNow) {
		return nil, rejectByJwt(AuthRejectionClassicalKey, "%s token after the classical stop", byJwt.verifiedAlgorithm)
	}

	// lifetime claims, validated whenever present with gojwt's comparison and
	// leeway semantics. The gates decide whether an absent exp
	// (reject_missing_expiration) or a passed exp (reject_expired) is fatal;
	// not-before and issued-at violations are fatal in every mode.
	now := server.NowUtc()
	clockLeeway := DefaultByJwtSettings().ClockLeeway
	if err := validateSessionHorizon(byJwt, now); err != nil {
		return nil, err
	}
	if byJwt.ExpiresAt == nil {
		if rejectMissing {
			return nil, rejectByJwtClaims(AuthRejectionMissingClaims, "missing expiration")
		}
		// gauge of remaining legacy-credential traffic, for deciding when to
		// flip reject_missing_expiration on
		authLegacyAcceptCounter.WithLabelValues(string(AuthLegacyMissingExpiration), string(authCredentialKind(byJwt))).Inc()
	} else if now.After(byJwt.ExpiresAt.Time.Add(clockLeeway)) {
		if rejectExpired() {
			return nil, rejectByJwt(AuthRejectionExpired, "token is expired")
		}
		// gauge of stale-credential traffic, for deciding when to flip
		// reject_expired on
		authLegacyAcceptCounter.WithLabelValues(string(AuthLegacyExpired), string(authCredentialKind(byJwt))).Inc()
	}
	if byJwt.NotBefore != nil && now.Before(byJwt.NotBefore.Time.Add(-clockLeeway)) {
		return nil, rejectByJwt(AuthRejectionNotYetValid, "token is not valid yet")
	}
	if byJwt.IssuedAt != nil && now.Before(byJwt.IssuedAt.Time.Add(-clockLeeway)) {
		return nil, rejectByJwt(AuthRejectionUsedBeforeIssued, "token used before issued")
	}

	// identity claims
	if rejectMissing {
		if byJwt.Issuer != ByJwtIssuer ||
			!slices.Contains(byJwt.Audience, audience) ||
			byJwt.Subject == "" || byJwt.Subject != byJwt.UserId.String() ||
			byJwt.IssuedAt == nil || byJwt.NotBefore == nil ||
			byJwt.ID == "" || byJwt.CreateTime.IsZero() {
			return nil, rejectByJwtClaims(AuthRejectionMissingClaims, "incomplete registered claims")
		}
	} else {
		// legacy tokens predate all identity claims, so each is validated
		// only when present
		if byJwt.Issuer != "" && byJwt.Issuer != ByJwtIssuer {
			return nil, rejectByJwtClaims(AuthRejectionInvalidClaims, "issuer mismatch")
		}
		if 0 < len(byJwt.Audience) && !slices.Contains(byJwt.Audience, audience) {
			return nil, rejectByJwtClaims(AuthRejectionInvalidClaims, "audience mismatch")
		}
		if byJwt.Subject != "" && byJwt.Subject != byJwt.UserId.String() {
			return nil, rejectByJwtClaims(AuthRejectionInvalidClaims, "subject mismatch")
		}
	}

	err = fixByJwt(ctx, byJwt)
	if err != nil {
		authRejectionCounter.WithLabelValues(string(AuthRejectionUnresolvedIdentity)).Inc()
		return nil, err
	}

	return byJwt, nil
}

// ValidateByJwtState binds a cryptographically valid token to current account
// and client state. Password resets invalidate older credentials through
// credential_change_time, and removed clients stop working immediately. A
// client credential the state query already found without an active row is
// refused from memory (state_refusal_cache.go). A tagged credential is
// answered by its Redis revocation record once that is enabled
// (revocation_record.go); the SQL state query answers what the record cannot.
// A credential minted before its network converted into a team in place, which
// names no member, passes as its first Owner's membership, and byJwt names
// that member on return (convertedOwnerMemberSql).
func ValidateByJwtState(ctx context.Context, byJwt *ByJwt, requireClient bool) error {
	if err := validateByJwtStateIdentity(byJwt, requireClient); err != nil {
		return err
	}
	if usesRevocationRecord(byJwt) {
		if err := validateSessionHorizon(byJwt, server.NowUtc()); err != nil {
			return err
		}
		return validateByJwtStateRecord(ctx, byJwt, nil)
	}
	markerUnchecked, err := validateSessionAuthority(ctx, byJwt, revocationCheckBudget(ctx))
	if err != nil {
		return err
	}
	if err := validateByJwtStateRemembered(ctx, byJwt, nil); err != nil {
		return err
	}
	acceptedMarkerUnchecked(ctx, byJwt, markerUnchecked, revocationCheckPathFromContext(ctx))
	return nil
}

// Every check ValidateByJwtState makes before its state query: the identity
// shape, the session horizon, the session revocation marker and this
// process's remembered refusals. A nil result is not authorization, only the
// absence of a refusal that needs no query. A credential answered by its
// revocation record reads its session there, in validateByJwtStateAfterBeforeQuery.
// markerUnchecked, for validateByJwtStateAfterBeforeQuery, is whether Redis
// left the marker unanswered (decision 3).
func validateByJwtStateBeforeQuery(ctx context.Context, byJwt *ByJwt, requireClient bool) (markerUnchecked bool, err error) {
	if err := validateByJwtStateIdentity(byJwt, requireClient); err != nil {
		return false, err
	}
	if usesRevocationRecord(byJwt) {
		if err := validateSessionHorizon(byJwt, server.NowUtc()); err != nil {
			return false, err
		}
	} else if markerUnchecked, err = validateSessionAuthority(ctx, byJwt, revocationCheckBudget(ctx)); err != nil {
		return false, err
	}
	return markerUnchecked, refuseRememberedByJwtState(ctx, byJwt, nil)
}

// The state check that completes validateByJwtStateBeforeQuery, with the
// marker answer it returned.
func validateByJwtStateAfterBeforeQuery(ctx context.Context, byJwt *ByJwt, markerUnchecked bool) error {
	if usesRevocationRecord(byJwt) {
		return validateByJwtStateRecord(ctx, byJwt, nil)
	}
	if err := validateByJwtStateRemembered(ctx, byJwt, nil); err != nil {
		return err
	}
	acceptedMarkerUnchecked(ctx, byJwt, markerUnchecked, revocationCheckPathFromContext(ctx))
	return nil
}

// Checks durable child ownership and live credentials in one primary-key read.
// The caller still authenticates the token and binds its owning account first.
func ValidateByJwtStateForParent(ctx context.Context, byJwt *ByJwt, parentClientId server.Id) error {
	if err := validateByJwtStateIdentity(byJwt, true); err != nil {
		return err
	}
	if usesRevocationRecord(byJwt) {
		if err := validateSessionHorizon(byJwt, server.NowUtc()); err != nil {
			return err
		}
		return validateByJwtStateRecord(ctx, byJwt, &parentClientId)
	}
	markerUnchecked, err := validateSessionAuthority(ctx, byJwt, revocationCheckBudget(ctx))
	if err != nil {
		return err
	}
	if err := validateByJwtStateRemembered(ctx, byJwt, &parentClientId); err != nil {
		return err
	}
	acceptedMarkerUnchecked(ctx, byJwt, markerUnchecked, revocationCheckPathFromContext(ctx))
	return nil
}

// Checks the same live state through the caller's already-owned transaction.
// This grants no cached authority: each transaction attempt runs the query.
// The session marker waits the transaction's Redis budget
// (SessionMintRedisBudgetFor), never the hosted path's longer check budget: a
// hosted child's mint holds a registration slot for its transaction.
func ValidateByJwtStateInTx(ctx context.Context, tx server.PgTx, byJwt *ByJwt, requireClient bool) error {
	if err := validateByJwtStateIdentity(byJwt, requireClient); err != nil {
		return err
	}
	markerUnchecked, err := validateSessionAuthority(ctx, byJwt, SessionMintRedisBudgetFor(ctx))
	if err != nil {
		return err
	}
	if _, err := validateByJwtStateQuery(ctx, tx, byJwt, nil); err != nil {
		return err
	}
	acceptedMarkerUnchecked(ctx, byJwt, markerUnchecked, revocationCheckPathTransaction)
	return nil
}

// The horizon, then the session's revocation marker, read within budget.
// markerUnchecked is true when Redis did not answer the marker while the
// caller still waits: the credential's other checks decide, and an acceptance
// is counted (decision 3, revocation_check.go).
func validateSessionAuthority(ctx context.Context, byJwt *ByJwt, budget time.Duration) (markerUnchecked bool, err error) {
	if err := validateSessionHorizon(byJwt, server.NowUtc()); err != nil {
		return false, err
	}
	if byJwt.SessionId != nil {
		return checkSessionWithinBudget(ctx, byJwt, budget)
	}
	return false, nil
}

// Counts a credential every other check accepted after its marker went
// unanswered.
func acceptedMarkerUnchecked(ctx context.Context, byJwt *ByJwt, markerUnchecked bool, path string) {
	if markerUnchecked {
		noteUncheckedAcceptance(ctx, byJwt, path)
	}
}

// Refuses incomplete identities before a standalone caller acquires a pool slot.
func validateByJwtStateIdentity(byJwt *ByJwt, requireClient bool) error {
	if byJwt == nil {
		authRejectionCounter.WithLabelValues(string(AuthRejectionMissingToken)).Inc()
		return &byJwtRejection{message: "Missing signed token."}
	}
	if requireClient && byJwt.ClientId == nil || byJwt.ClientId != nil && byJwt.DeviceId == nil {
		authRejectionCounter.WithLabelValues(string(AuthRejectionClientRequired)).Inc()
		return &byJwtRejection{message: "Client credential required."}
	}
	return nil
}

// QD-1194's exception (owner decision 83, D-TEAM-2). A team's tagged client is
// the network's, not a member's, so its enrollment mints it on the team's own
// identity, its owner of record, which no person signs in as and whose
// credential_change_time lies past every token's creation. The state check
// takes a credential naming the owner of record only as a client credential
// of a tagged lineage of that team: sidecar-held (strict_exp), descended from
// no API key, naming no member, its root claim naming an active client of the
// network whose owner row is tagged, the client the sidecar enrolled, from
// which its window and forwarding clients descend. Such a credential takes no
// rotation, since the owner of record's change time refuses every token by
// design: the client's removal ends it. Every other credential naming the
// owner of record stays refused by that change time.
//
// The exception is keyed by client. Each fact it reads is the root client's,
// and none comes back once gone: a client is never reactivated, its tagged
// mark and lineage are written once, and network_team lasts the network's
// life. So a refusal stays permanent for the credential, and the refusal cache
// stays sound (state_refusal_cache.go). A credential the exception does not
// take is refused as rotated, which is never remembered.
func ownerOfRecordTaggedEligible(byJwt *ByJwt) bool {
	return byJwt.ClientId != nil && byJwt.RootClientId != nil && byJwt.StrictExp && byJwt.ApiKeyId == nil && byJwt.MemberId == nil
}

// The SQL condition that rootParam names an active tagged client of
// networkParam and that networkParam is a team (ownerOfRecordTaggedEligible).
// False in a binary that does not link MG6, which has no teams; it names both
// parameters still, so a query takes the same arguments in every binary.
func ownerOfRecordTaggedRootSql(networkParam string, rootParam string) string {
	if !server.SidecarMg6Linked() {
		return `(false AND ` + networkParam + `::uuid IS NOT NULL AND ` + rootParam + `::uuid IS NOT NULL)`
	}
	return `(
		EXISTS (SELECT 1 FROM network_team WHERE network_team.network_id = ` + networkParam + `) AND
		EXISTS (
			SELECT 1
			FROM network_client_owner tagged_root_owner
			INNER JOIN network_client tagged_root ON tagged_root.client_id = tagged_root_owner.client_id
			WHERE
				tagged_root_owner.client_id = ` + rootParam + `::uuid AND
				tagged_root_owner.tagged AND
				tagged_root.network_id = ` + networkParam + ` AND
				tagged_root.active
		)
	)`
}

// §7.5's conversion of a personal network into a team in place (owner
// decision 854; team-create-in-place): the network's admin_user_id moved to a
// synthetic owner of record, and its owner became the team's first Owner,
// whose membership keeps the user's id as its member_id, the member that the
// personal network's config, its clients' owner rows, its edge logins and its
// admin tokens already named (§7.8). A credential minted before the
// conversion names that user and no member, so the owner's row no longer
// matches it, and it is that membership's credential: the owner's state query
// reads the membership in the same statement (convertedOwnerMemberSql), takes
// the credential while the membership is admitted, no JIT pending member and
// inside its reauth_deadline, as a member's credential is taken
// (validateMemberByJwtStateQuery), and names the member in byJwt from then on,
// so every session and token renewed or derived from it is re-minted as the
// Owner's and no check downstream takes it for a personal network's owner. It
// ends with the membership, as at a removal, and a re-invite's new member_id
// revives none.
//
// The SQL reading the membership whose member_id is the credential's user, in
// its network, beside the owner's row: a LEFT JOIN on the query's network_user
// and network, whether the membership is held, and whether it is admitted at
// nowParam. A binary that does not link MG6 joins nothing and reads false for
// both, naming nowParam still, so a query takes the same arguments in every
// binary.
func convertedOwnerMemberSql(nowParam string) (join string, held string, admitted string) {
	if !server.SidecarMg6Linked() {
		return "", "false", "(false AND " + nowParam + "::timestamp IS NOT NULL)"
	}
	return `LEFT JOIN network_member converted_member ON
			converted_member.member_id = network_user.user_id AND
			converted_member.network_id = network.network_id AND
			converted_member.user_id = network_user.user_id`,
		"converted_member.member_id IS NOT NULL",
		"COALESCE(NOT converted_member.pending AND (converted_member.reauth_deadline IS NULL OR " + nowParam + " < converted_member.reauth_deadline), false)"
}

// One entered SQL query owns one observation, through a connection or a
// transaction. Operational failures still unwind to the owning DB boundary.
// noActiveRow is the completed query's definitive verdict that no active row
// matched; a rotated credential is refused without it. A client credential of
// a team's tagged lineage, naming its owner of record, takes no rotation
// (ownerOfRecordTaggedEligible). A credential of a network that converted into
// a team after its mint is adopted, in the same query, as its first Owner's
// membership, byJwt naming that member from then on (convertedOwnerMemberSql);
// a membership pending or past its reauth_deadline refuses it, but not for
// good, as validateMemberByJwtStateQuery refuses a member's.
func validateByJwtStateQuery(ctx context.Context, conn server.PgCanQuery, byJwt *ByJwt, parentClientId *server.Id) (noActiveRow bool, err error) {
	if byJwt.MemberId != nil {
		return validateMemberByJwtStateQuery(ctx, conn, byJwt, parentClientId)
	}
	valid := false
	owner := false
	admitted := false
	var credentialChangeTime time.Time
	now := server.NowUtc()
	convertedJoin, convertedHeld, convertedAdmitted := convertedOwnerMemberSql("$4")
	func() {
		query := beginStateQuery(ctx, byJwt.ClientId != nil)
		defer query.finish(ctx)
		queryFound := false
		if byJwt.ClientId == nil {
			result, err := conn.Query(ctx, `
				SELECT
					network_user.credential_change_time,
					COALESCE(network.admin_user_id = network_user.user_id, false),
					`+convertedAdmitted+`
				FROM network_user
				INNER JOIN network ON network.network_id = $2
				`+convertedJoin+`
				WHERE
					network_user.user_id = $1 AND
					(network.admin_user_id = network_user.user_id OR `+convertedHeld+`) AND
					($3::uuid IS NULL OR EXISTS (SELECT 1 FROM account_api_key WHERE api_key_id=$3 AND network_id=$2))
			`, byJwt.UserId, byJwt.NetworkId, byJwt.ApiKeyId, now)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&credentialChangeTime, &owner, &admitted))
					valid = true
					queryFound = true
				}
			})
			query.complete(queryFound && (owner || admitted), byJwt.CreateTime, credentialChangeTime)
			return
		}

		convertedJoin, convertedHeld, convertedAdmitted := convertedOwnerMemberSql("$10")
		result, err := conn.Query(ctx, `
			WITH RECURSIVE ancestors AS (
			 SELECT client_id, source_client_id, network_id, active, 1 AS depth FROM network_client WHERE client_id=$3 AND $6::uuid IS NULL AND $7::uuid IS NULL
			 UNION ALL SELECT c.client_id,c.source_client_id,c.network_id,c.active,a.depth+1 FROM network_client c JOIN ancestors a ON c.client_id=a.source_client_id WHERE a.depth < 1024
			)
			SELECT
				network_user.credential_change_time,
				$9::boolean AND `+ownerOfRecordTaggedRootSql("$2", "$7")+`,
				COALESCE(network.admin_user_id = network_user.user_id, false),
				`+convertedAdmitted+`
			FROM network_user
			INNER JOIN network ON network.network_id = $2
			`+convertedJoin+`
			INNER JOIN network_client ON
				network_client.client_id = $3 AND
				network_client.network_id = network.network_id AND
				network_client.active = true
			WHERE
				network_user.user_id = $1 AND
				(network.admin_user_id = network_user.user_id OR `+convertedHeld+`) AND
				($4::uuid IS NULL OR network_client.device_id = $4) AND
				($5::uuid IS NULL OR network_client.source_client_id = $5) AND
				($8::uuid IS NULL OR EXISTS (SELECT 1 FROM account_api_key WHERE api_key_id=$8 AND network_id=$2)) AND
				($6::uuid IS NOT NULL OR CASE WHEN $7::uuid IS NOT NULL THEN
				 EXISTS (SELECT 1 FROM network_client root WHERE root.client_id=$7 AND root.network_id=$2 AND root.active)
				 ELSE NOT EXISTS (SELECT 1 FROM ancestors WHERE NOT active OR network_id<>$2) AND
				 EXISTS (SELECT 1 FROM ancestors WHERE source_client_id IS NULL) END)
		`, byJwt.UserId, byJwt.NetworkId, *byJwt.ClientId, byJwt.DeviceId, parentClientId, byJwt.SessionId, byJwt.RootClientId, byJwt.ApiKeyId, ownerOfRecordTaggedEligible(byJwt), now)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				ownerOfRecordTagged := false
				server.Raise(result.Scan(&credentialChangeTime, &ownerOfRecordTagged, &owner, &admitted))
				if owner && ownerOfRecordTagged {
					// a team's tagged lineage on its owner of record takes no
					// rotation (ownerOfRecordTaggedEligible)
					credentialChangeTime = time.Time{}
				}
				valid = true
				queryFound = true
			}
		})
		query.complete(queryFound && (owner || admitted), byJwt.CreateTime, credentialChangeTime)
	}()

	// the caller-facing message stays the same for both branches; the split
	// (row gone/inactive vs credential rotation) is visible in the counter,
	// and with ids at V(1)
	if !valid {
		return true, rejectNoActiveRow(byJwt)
	}
	if !owner {
		// a converted network's first Owner's membership, the credential's user
		if !admitted {
			// refused, but not for good, as a member's is
			return false, rejectNoActiveRow(byJwt)
		}
		memberId := byJwt.UserId
		byJwt.MemberId = &memberId
	}
	if byJwt.CreateTime.Before(credentialChangeTime) {
		return false, rejectRotated(byJwt, credentialChangeTime)
	}
	return false, nil
}

// validateByJwtStateQuery for a team member's credential (TEAM-M6-02): the
// member's row, not network.admin_user_id, names who it is. The row must hold
// the credential's member, network and user, be no JIT pending member (§7.6),
// whose membership reaches nothing until an admin's device admits it, and be
// inside its reauth_deadline; a client credential's client must be active in
// the network, with the same lineage checks as the owner's. A binary that does
// not link MG6 has no members, so it refuses every member credential.
//
// noActiveRow reports only a refusal that is permanent for the credential, so
// that state_refusal_cache.go may remember it: no membership of its member_id,
// network and user (a member_id names one membership and is never reused), or
// a client refused. A pending membership or one past its reauth_deadline is
// refused without it, since an admission or the member's next IdP sign-in
// changes that answer for the same credential.
func validateMemberByJwtStateQuery(ctx context.Context, conn server.PgCanQuery, byJwt *ByJwt, parentClientId *server.Id) (noActiveRow bool, err error) {
	if !server.SidecarMg6Linked() {
		return true, rejectNoActiveRow(byJwt)
	}
	found := false
	admitted := false
	var credentialChangeTime time.Time
	now := server.NowUtc()
	func() {
		query := beginStateQuery(ctx, byJwt.ClientId != nil)
		defer query.finish(ctx)
		if byJwt.ClientId == nil {
			result, err := conn.Query(ctx, `
				SELECT
					network_user.credential_change_time,
					NOT network_member.pending AND
					(network_member.reauth_deadline IS NULL OR $5 < network_member.reauth_deadline)
				FROM network_user
				INNER JOIN network_member ON
					network_member.member_id = $3 AND
					network_member.network_id = $2 AND
					network_member.user_id = network_user.user_id
				WHERE
					network_user.user_id = $1 AND
					($4::uuid IS NULL OR EXISTS (SELECT 1 FROM account_api_key WHERE api_key_id=$4 AND network_id=$2))
			`, byJwt.UserId, byJwt.NetworkId, *byJwt.MemberId, byJwt.ApiKeyId, now)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&credentialChangeTime, &admitted))
					found = true
				}
			})
			query.complete(found && admitted, byJwt.CreateTime, credentialChangeTime)
			return
		}

		result, err := conn.Query(ctx, `
			WITH RECURSIVE ancestors AS (
			 SELECT client_id, source_client_id, network_id, active, 1 AS depth FROM network_client WHERE client_id=$3 AND $6::uuid IS NULL AND $7::uuid IS NULL
			 UNION ALL SELECT c.client_id,c.source_client_id,c.network_id,c.active,a.depth+1 FROM network_client c JOIN ancestors a ON c.client_id=a.source_client_id WHERE a.depth < 1024
			)
			SELECT
				network_user.credential_change_time,
				NOT network_member.pending AND
				(network_member.reauth_deadline IS NULL OR $10 < network_member.reauth_deadline)
			FROM network_user
			INNER JOIN network_member ON
				network_member.member_id = $9 AND
				network_member.network_id = $2 AND
				network_member.user_id = network_user.user_id
			INNER JOIN network_client ON
				network_client.client_id = $3 AND
				network_client.network_id = $2 AND
				network_client.active = true
			WHERE
				network_user.user_id = $1 AND
				($4::uuid IS NULL OR network_client.device_id = $4) AND
				($5::uuid IS NULL OR network_client.source_client_id = $5) AND
				($8::uuid IS NULL OR EXISTS (SELECT 1 FROM account_api_key WHERE api_key_id=$8 AND network_id=$2)) AND
				($6::uuid IS NOT NULL OR CASE WHEN $7::uuid IS NOT NULL THEN
				 EXISTS (SELECT 1 FROM network_client root WHERE root.client_id=$7 AND root.network_id=$2 AND root.active)
				 ELSE NOT EXISTS (SELECT 1 FROM ancestors WHERE NOT active OR network_id<>$2) AND
				 EXISTS (SELECT 1 FROM ancestors WHERE source_client_id IS NULL) END)
		`, byJwt.UserId, byJwt.NetworkId, *byJwt.ClientId, byJwt.DeviceId, parentClientId, byJwt.SessionId, byJwt.RootClientId, byJwt.ApiKeyId, *byJwt.MemberId, now)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&credentialChangeTime, &admitted))
				found = true
			}
		})
		query.complete(found && admitted, byJwt.CreateTime, credentialChangeTime)
	}()
	if !found {
		return true, rejectNoActiveRow(byJwt)
	}
	if !admitted {
		// refused, but not for good: see the doc comment
		return false, rejectNoActiveRow(byJwt)
	}
	if byJwt.CreateTime.Before(credentialChangeTime) {
		return false, rejectRotated(byJwt, credentialChangeTime)
	}
	return false, nil
}

// Counts a credential created before its account's credential rotation, emits
// its detail at V(1), and returns the caller-facing error.
func rejectRotated(byJwt *ByJwt, credentialChangeTime time.Time) error {
	authRejectionCounter.WithLabelValues(string(AuthRejectionCredentialRotated)).Inc()
	if glog.V(1) {
		glog.Infof("[jwt]reject %s: rotated at %s, token created %s (user=%s)\n",
			AuthRejectionCredentialRotated, credentialChangeTime, byJwt.CreateTime, byJwt.UserId)
	}
	return ErrByJwtInactive
}

// Counts a no-active-row rejection, emits its detail at V(1), and returns the
// caller-facing error, for a query verdict and a remembered one alike.
func rejectNoActiveRow(byJwt *ByJwt) error {
	authRejectionCounter.WithLabelValues(string(AuthRejectionNoActiveRow)).Inc()
	if glog.V(1) {
		glog.Infof("[jwt]reject %s: network=%s user=%s client=%v\n",
			AuthRejectionNoActiveRow, byJwt.NetworkId, byJwt.UserId, byJwt.ClientId)
	}
	return ErrByJwtInactive
}

func ParseByJwtUnverified(ctx context.Context, jwtStr string) (*ByJwt, error) {
	// parse claims straight into the ByJwt struct, same as ParseByJwt
	byJwt := &ByJwt{}
	_, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt)
	if err != nil {
		return nil, err
	}

	err = fixByJwt(ctx, byJwt)
	if err != nil {
		return nil, err
	}

	return byJwt, nil
}

// ByJwtLagGuestUnverified reports whether the token's claims, read without
// verifying it, say it is a lag.dev guest's. A token that says so is verified
// before anything is refused on its word; one that does not cannot be a
// guest's, since removing the claim breaks its signature.
func ByJwtLagGuestUnverified(jwtStr string) bool {
	return byJwtLagGuestUnverified(defaultByJwtKeyring, jwtStr)
}

// ByJwtLagGuestUnverified, reading keyring's verified claims of the token when
// it holds them (by_jwt_verified_cache.go): the claims the token decodes to.
//
// Most tokens are not a guest's, and their claims do not spell the claim's
// name. Such a token answers false without decoding its claims, the answer the
// decode gives: the claim is false, or the token is one the decode refuses
// (CPUOPT10.md, api item 8).
func byJwtLagGuestUnverified(keyring *byJwtKeyring, jwtStr string) bool {
	if byJwt := keyring.verifiedClaims(jwtStr); byJwt != nil {
		return byJwt.LagGuest
	}
	if !byJwtTokenMayClaimLagGuest(jwtStr) {
		return false
	}
	byJwt := &ByJwt{}
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt); err != nil {
		return false
	}
	return byJwt.LagGuest
}

// Reads a token's segments the way ParseUnverified does. A parser holds only
// its options, so one serves every call.
var byJwtUnverifiedParser = gojwt.NewParser()

// Whether decoding the token's claims can set the lag guest claim. False when
// ParseUnverified would refuse the token at its segments (not exactly three, or
// claims that are not base64), or when the decoded claims hold no spelling of
// the claim's name that the json package could match to the field.
func byJwtTokenMayClaimLagGuest(jwtStr string) bool {
	_, remain, ok := strings.Cut(jwtStr, ".")
	if !ok {
		return false
	}
	claimSegment, remain, ok := strings.Cut(remain, ".")
	if !ok || strings.Contains(remain, ".") {
		return false
	}
	claimBytes, err := byJwtUnverifiedParser.DecodeSegment(claimSegment)
	if err != nil {
		return false
	}
	return byJwtClaimsMayNameLagGuest(claimBytes)
}

// Whether claims, a token's decoded claims, can name the lag guest claim
// ("lag_guest"). The json package matches a name ignoring case, also through
// letters outside ASCII that fold to ASCII ones (the Kelvin sign is a k), and
// one of its modes also ignores '-' and '_'. A name can also be spelled with
// escapes. So any backslash or byte outside ASCII counts as a possible name,
// as does the letters "lagguest" in any case with any '-' and '_' among them.
func byJwtClaimsMayNameLagGuest(claims []byte) bool {
	const letters = "lagguest"
	for i, b := range claims {
		if b == '\\' || utf8.RuneSelf <= b {
			return true
		}
		if b|0x20 != letters[0] {
			continue
		}
		// every letter of the name is lower case, so b|0x20 matches its two cases
		k := 0
		for j := i; j < len(claims) && k < len(letters); j += 1 {
			c := claims[j]
			if c == '-' || c == '_' {
				continue
			}
			if c|0x20 != letters[k] {
				break
			}
			k += 1
		}
		if k == len(letters) {
			return true
		}
	}
	return false
}

// ByJwtNamesClientUnverified reports whether the token's claims, read without
// verifying the signature and without any lookup, name a client. It never
// authenticates: a caller verifies the token before relying on its claims.
func ByJwtNamesClientUnverified(jwtStr string) bool {
	return byJwtNamesClientUnverified(defaultByJwtKeyring, jwtStr)
}

// ByJwtNamesClientUnverified, reading keyring's verified claims of the token
// when it holds them (by_jwt_verified_cache.go): the claims the token decodes
// to.
func byJwtNamesClientUnverified(keyring *byJwtKeyring, jwtStr string) bool {
	if byJwt := keyring.verifiedClaims(jwtStr); byJwt != nil {
		return byJwt.ClientId != nil
	}
	byJwt := &ByJwt{}
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt); err != nil {
		return false
	}
	return byJwt.ClientId != nil
}

// Whether the token's claims, read without verifying it, say it is a strict_exp
// token. As with a guest's, a token that says so is verified before anything is
// refused on its word, and one that does not cannot be one, since removing the
// claim breaks its signature.
func ByJwtStrictExpUnverified(jwtStr string) bool {
	byJwt := &ByJwt{}
	if _, _, err := gojwt.NewParser().ParseUnverified(jwtStr, byJwt); err != nil {
		return false
	}
	return byJwt.StrictExp
}

// The claims the keyring verified jwtStr to, when it remembers them, without
// verifying or decoding anything; nil otherwise, and before the keyring read
// its keys. The claims are shared: the caller only reads them.
func (self *byJwtKeyring) verifiedClaims(jwtStr string) *ByJwt {
	keys := self.loadedKeys()
	if keys == nil {
		return nil
	}
	return self.verifiedCache.peek(jwtStr, keys.removalGeneration)
}

// Testing_Sign constructs signed malformed/legacy fixtures. Production mints
// must use registration helpers in session_mint.go.
func (self *ByJwt) Testing_Sign() string {
	return sign(self)
}

// the client jwt inherits the session roles and principal by default;
// callers that assign client-specific values set them on the returned jwt
// before signing
func (self *ByJwt) Client(deviceId server.Id, clientId server.Id) *ByJwt {
	return &ByJwt{
		NetworkId:        self.NetworkId,
		UserId:           self.UserId,
		NetworkName:      self.NetworkName,
		CreateTime:       self.CreateTime,
		GuestMode:        self.GuestMode,
		Pro:              self.Pro,
		Roles:            self.Roles,
		Principal:        self.Principal,
		LagGuest:         self.LagGuest,
		StrictExp:        self.StrictExp,
		AdminRefused:     self.AdminRefused,
		DeclaresNoEgress: self.DeclaresNoEgress,
		EgressWindow:     self.EgressWindow,
		ApiKeyId:         self.ApiKeyId,
		MemberId:         self.MemberId,
		Limited:          self.Limited,
		// a terminal's sign-in makes no client, and one made anyway is refused
		Terminal:           self.Terminal,
		ClientLimitUpgrade: cloneClientLimitUpgrade(self.ClientLimitUpgrade),
		DeviceId:           &deviceId,
		ClientId:           &clientId,
		SessionId:          self.SessionId,
		RootClientId:       self.clientRoot(clientId),
		RegisteredClaims:   newRegisteredClaims(self.UserId, self.StrictExp),
	}
}

func (self *ByJwt) clientRoot(clientId server.Id) *server.Id {
	if self.RootClientId != nil {
		root := *self.RootClientId
		return &root
	}
	if self.ClientId != nil {
		return nil
	}
	return &clientId
}

// A deep copy that shares no pointer, slice or map with self, so either may be
// changed without the other seeing it.
func (self *ByJwt) clone() *ByJwt {
	copy := *self
	cloneId := func(id *server.Id) *server.Id {
		if id == nil {
			return nil
		}
		value := *id
		return &value
	}
	cloneNumericDate := func(numericDate *gojwt.NumericDate) *gojwt.NumericDate {
		if numericDate == nil {
			return nil
		}
		value := *numericDate
		return &value
	}
	copy.DeviceId = cloneId(self.DeviceId)
	copy.ClientId = cloneId(self.ClientId)
	copy.SessionId = cloneId(self.SessionId)
	copy.RootClientId = cloneId(self.RootClientId)
	copy.ApiKeyId = cloneId(self.ApiKeyId)
	copy.MemberId = cloneId(self.MemberId)
	copy.Roles = slices.Clone(self.Roles)
	copy.ClientLimitUpgrade = cloneClientLimitUpgrade(self.ClientLimitUpgrade)
	copy.Audience = slices.Clone(self.Audience)
	copy.ExpiresAt = cloneNumericDate(self.ExpiresAt)
	copy.NotBefore = cloneNumericDate(self.NotBefore)
	copy.IssuedAt = cloneNumericDate(self.IssuedAt)
	copy.mintStart = nil
	copy.mintRootResolved = false
	if self.carried != nil {
		carried := *self.carried
		copy.carried = &carried
	}
	return &copy
}

// Copies lineage and identity while refreshing only registered claims. The
// renewal carries the session; it does not start it.
func (self *ByJwt) Renew() *ByJwt {
	copy := *self
	copy.RegisteredClaims = newRegisteredClaims(self.UserId, self.StrictExp)
	if end := self.TerminalEnd(); end != nil {
		// nothing made from a terminal's sign-in lasts longer than it
		copy.ExpiresAt = gojwt.NewNumericDate(*end)
	}
	copy.Roles = slices.Clone(self.Roles)
	copy.ClientLimitUpgrade = cloneClientLimitUpgrade(self.ClientLimitUpgrade)
	copy.mintStart = nil
	copy.mintRootResolved = false
	copy.verifiedAlgorithm = ""
	copy.carried = self.carriedByRenewal()
	return &copy
}

// Sets whether a credential about to be signed is a strict_exp one, with the
// registered claims that go with it. The mint knows this only once it has read
// the client's owner row.
func (self *ByJwt) SetStrictExp(strictExp bool) {
	if self.StrictExp == strictExp {
		return
	}
	self.StrictExp = strictExp
	self.RegisteredClaims = newRegisteredClaims(self.UserId, strictExp)
}

func cloneClientLimitUpgrade(clientLimitUpgrade *bool) *bool {
	if clientLimitUpgrade == nil {
		return nil
	}
	value := *clientLimitUpgrade
	return &value
}

// in some cases, the byJwt might be corrupt
// in some of those cases, we can still recover it
func fixByJwt(ctx context.Context, byJwt *ByJwt) error {
	if byJwt.NetworkId == (server.Id{}) && byJwt.MemberId != nil {
		// a member credential names its network when minted; the user's own
		// network, which the repair below finds, is another network
		return fmt.Errorf("Missing network_id")
	}
	if byJwt.NetworkId == (server.Id{}) {
		// the NetworkId is missing (FIXME why?)
		// it can be recovered from the client id or the user id

		if byJwt.UserId != (server.Id{}) {
			var cachedValue string
			key := jwtNetworkIdByUserIdKey(byJwt.UserId)
			server.Redis(ctx, func(r server.RedisClient) {
				cachedValue, _ = r.Get(ctx, key).Result()
			})
			if cachedValue != "" {
				networkId, err := server.ParseId(cachedValue)
				if err == nil {
					byJwt.NetworkId = networkId
					glog.V(1).Infof("[jwt]fixed network_id with user_id (cached)\n")
				}
			} else {
				networkId, err := getNetworkIdForUser(ctx, byJwt.UserId)
				if err == nil {
					byJwt.NetworkId = networkId
					glog.V(1).Infof("[jwt]fixed network_id with user_id\n")
					storeCtx := context.Background()
					ttl := DefaultByJwtSettings().NetworkIdCacheTtl
					go server.HandleError(func() {
						server.Redis(storeCtx, func(r server.RedisClient) {
							// ignore the error
							r.SetNX(storeCtx, key, networkId.String(), ttl).Err()
						})
					})
				}
			}
		} else if byJwt.ClientId != nil {
			var cachedValue string
			key := jwtNetworkIdByClientIdKey(*byJwt.ClientId)
			server.Redis(ctx, func(r server.RedisClient) {
				cachedValue, _ = r.Get(ctx, key).Result()
			})
			if cachedValue != "" {
				networkId, err := server.ParseId(cachedValue)
				if err == nil {
					byJwt.NetworkId = networkId
					glog.V(1).Infof("[jwt]fixed network_id with client_id (cached)\n")
				}
			} else {
				networkId, err := getNetworkIdForClient(ctx, *byJwt.ClientId)
				if err == nil {
					byJwt.NetworkId = networkId
					glog.V(1).Infof("[jwt]fixed network_id with client_id\n")
					storeCtx := context.Background()
					ttl := DefaultByJwtSettings().NetworkIdCacheTtl
					go server.HandleError(func() {
						server.Redis(storeCtx, func(r server.RedisClient) {
							// ignore the error
							r.SetNX(storeCtx, key, networkId.String(), ttl).Err()
						})
					})
				}
			}
		}

		if byJwt.NetworkId == (server.Id{}) {
			return fmt.Errorf("Missing network_id")
		}
	}

	if byJwt.UserId == (server.Id{}) {
		return fmt.Errorf("Missing user_id")
	}

	return nil
}

func jwtNetworkIdByUserIdKey(userId server.Id) string {
	return fmt.Sprintf("jwt_network_id_u_%s", userId)
}

// The network the user owns, its personal network: a team's admin_user_id is a
// synthetic owner of record that never signs in (D-TEAM-2), so a user that
// signs in owns one network at most. Repairs only a legacy credential with no
// network_id; a member credential is never repaired (fixByJwt).
func getNetworkIdForUser(ctx context.Context, userId server.Id) (networkId server.Id, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
			    network_id
			FROM network
			WHERE admin_user_id = $1
			`,
			userId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			} else {
				returnErr = fmt.Errorf("network_id not found for user_id=%s", userId)
			}
		})
	})
	return
}

func jwtNetworkIdByClientIdKey(clientId server.Id) string {
	return fmt.Sprintf("jwt_network_id_c_%s", clientId)
}

func getNetworkIdForClient(ctx context.Context, clientId server.Id) (networkId server.Id, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
			    network_id
			FROM network_client
			WHERE client_id = $1
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
			} else {
				returnErr = fmt.Errorf("network_id not found for client_id=%s", clientId)
			}
		})
	})
	return
}

// Refused: a team's client whose owner row names nobody who opened it, a tagged
// client among them, which is the team's. There is no person to load it for,
// and the owner of record never stands in.
var errTeamClientNamesNobody = errors.New("A team's client that names nobody who opened it has no credential.")

// Refused for now: who opened the team's client is in the team and is not
// admitted, suspended, waiting for an admission or a seat, or past their
// reauth_deadline. An admission lets the client load again, so this is not
// ErrByJwtInactive, which says that the client is gone.
var errTeamClientOpenerNotAdmitted = errors.New("The person who opened this client has no access to the team now.")

// The credential of a client whose owner presents none, a hosted proxy's: a
// personal network's client is its owner's. A team's is whoever opened it, as
// the membership they have now (teamClientOpenerWithQuery), never its
// admin_user_id, a synthetic owner of record that nobody signs in as
// (D-TEAM-2). So the client may do what that person's role may, and nothing
// once they are out of the team.
func LoadByJwtFromClientId(ctx context.Context, clientId server.Id) (byJwt *ByJwt, returnErr error) {
	teamColumn := "false"
	if server.SidecarMg6Linked() {
		teamColumn = "EXISTS (SELECT 1 FROM network_team WHERE network_team.network_id = network.network_id)"
	}
	server.Db(ctx, func(conn server.PgConn) {
		byJwt, returnErr = nil, nil
		team := false
		result, err := conn.Query(
			ctx,
			`
			SELECT
			    network.network_id,
			    network.admin_user_id,
			    network.network_name,
			    network_client.device_id,
			    network_client.principal,
			    EXISTS (
			        SELECT 1 FROM transfer_balance
			        WHERE transfer_balance.network_id = network.network_id
			            AND transfer_balance.pro = true
			            AND transfer_balance.start_time <= $2
			            AND $2 < transfer_balance.end_time
			    ) AS pro,
			    `+teamColumn+` AS team

			FROM network_client

			INNER JOIN network ON network.network_id = network_client.network_id

			WHERE
			    network_client.client_id = $1
		    `,
			clientId,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var networkId server.Id
				var userId server.Id
				var networkName string
				var deviceId server.Id
				var principal string
				var pro bool
				server.Raise(result.Scan(
					&networkId,
					&userId,
					&networkName,
					&deviceId,
					&principal,
					&pro,
					&team,
				))
				guestMode := false

				byJwt = NewByJwt(
					networkId,
					userId,
					networkName,
					guestMode,
					pro,
				).Client(deviceId, clientId)
				byJwt.Principal = principal
			} else {
				returnErr = fmt.Errorf("Client not found.")
			}
		})

		if byJwt == nil {
			return
		}
		if team {
			userId, memberId, err := teamClientOpenerWithQuery(ctx, conn, byJwt.NetworkId, clientId)
			if err != nil {
				byJwt, returnErr = nil, err
				return
			}
			// the subject names the user too, and a token whose two differ is refused
			byJwt.UserId, byJwt.Subject = userId, userId.String()
			byJwt.MemberId = &memberId
		}

		result, err = conn.Query(
			ctx,
			`
			SELECT role FROM network_client_role
			WHERE client_id = $1
			ORDER BY role
		    `,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var role string
				server.Raise(result.Scan(&role))
				byJwt.Roles = append(byJwt.Roles, role)
			}
		})
	})
	return
}

// Who opened the team's client, by its owner row, and the membership they have
// of the team now: a client of a membership that ended is not the next one's.
// ErrByJwtInactive once they have none.
func teamClientOpenerWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, clientId server.Id) (userId server.Id, memberId server.Id, err error) {
	if !server.SidecarMg0Linked() {
		// no owner rows
		return userId, memberId, errTeamClientNamesNobody
	}
	var openerMemberId *server.Id
	var admitted bool
	err = errTeamClientNamesNobody
	result, queryErr := query.Query(
		ctx,
		`
			SELECT
				network_client_owner.owner_user_id,
				network_member.member_id,
				COALESCE(
					NOT network_member.pending AND
					(network_member.reauth_deadline IS NULL OR $3 < network_member.reauth_deadline),
					false
				)
			FROM network_client_owner
			LEFT JOIN network_member ON
				network_member.network_id = $2 AND
				network_member.user_id = network_client_owner.owner_user_id AND
				(network_client_owner.member_id IS NULL OR network_client_owner.member_id = network_member.member_id)
			WHERE
				network_client_owner.client_id = $1 AND
				network_client_owner.owner_user_id IS NOT NULL AND
				NOT network_client_owner.tagged
		`,
		clientId,
		networkId,
		server.NowUtc(),
	)
	server.WithPgResult(result, queryErr, func() {
		if !result.Next() {
			return
		}
		server.Raise(result.Scan(&userId, &openerMemberId, &admitted))
		switch {
		case openerMemberId == nil:
			err = ErrByJwtInactive
		case !admitted:
			err = errTeamClientOpenerNotAdmitted
		default:
			memberId = *openerMemberId
			err = nil
		}
	})
	return userId, memberId, err
}

// Signs with the keyring's signing key (see byJwtKeyring).
func sign(claims gojwt.Claims) string {
	return signWithKeyring(defaultByJwtKeyring, claims)
}

// The token of a client minted admin_refused, network or client token alike,
// is signed by the keyring's pair, both signatures (§7.8; owner decision
// 821); every other token by its single signing key, which the other apps
// verify until their releases carry the longer form.
func signWithKeyring(keyring *byJwtKeyring, claims gojwt.Claims) string {
	if byJwt, ok := claims.(*ByJwt); ok && byJwt.AdminRefused {
		pairKey := keyring.pairSigningKey()
		token := gojwt.NewWithClaims(byJwtPairMethod, claims)
		token.Header["kid"] = pairKey.kid
		jwtSigned, err := token.SignedString(pairKey.privateKey)
		if err != nil {
			panic(err)
		}
		return jwtSigned
	}
	signingKey := keyring.signingKey()

	// the method is the key's one algorithm (byJwtKey.algorithm)
	var signingMethod gojwt.SigningMethod
	var key any
	switch signingKey.algorithm {
	case byJwtAlgorithmHs512:
		signingMethod = gojwt.SigningMethodHS512
		key = signingKey.secret
	case byJwtAlgorithmEs256:
		signingMethod = gojwt.SigningMethodES256
		key = signingKey.privateKey
	case byJwtAlgorithmEs384:
		signingMethod = gojwt.SigningMethodES384
		key = signingKey.privateKey
	case byJwtAlgorithmEs512:
		signingMethod = gojwt.SigningMethodES512
		key = signingKey.privateKey
	case byJwtAlgorithmRs512:
		if bitLen := signingKey.privateKey.(*rsa.PrivateKey).N.BitLen(); bitLen < 2048 {
			panic(fmt.Errorf("Unsupported RSA bit len %d", bitLen))
		}
		signingMethod = gojwt.SigningMethodRS512
		key = signingKey.privateKey
	default:
		if v, ok := signingKey.privateKey.(*ecdsa.PrivateKey); ok {
			panic(fmt.Errorf("Unsupported ECDSA bit len %d", v.Curve.Params().N.BitLen()))
		}
		panic(fmt.Errorf("No signing key found"))
	}
	token := gojwt.NewWithClaims(signingMethod, claims)
	// tag the token with the signing key's kid so the verifier can select the
	// exact key instead of trying all of them; a shared secret's token is
	// verified only under the secret its kid names
	if signingKey.kid != "" {
		token.Header["kid"] = signingKey.kid
	}
	jwtSigned, err := token.SignedString(key)
	if err != nil {
		panic(err)
	}
	return jwtSigned
}

// Testing_NormalizeClaims fills the registered claims and CreateTime of a
// hand-built ByJwt fixture, leaving explicitly set fields as-is. Tests
// commonly construct sessions from a bare &ByJwt{NetworkId, UserId} literal;
// tokens minted or derived from such a fixture (AuthNetworkClient derives
// by-client jwts via Client, which copies CreateTime) must survive
// ParseByJwt's full claims validation and ValidateByJwtState's
// credential_change_time comparison, both of which reject a zero CreateTime.
// Production mint paths go through NewByJwt and never need this.
func Testing_NormalizeClaims(byJwt *ByJwt) {
	if byJwt.CreateTime.IsZero() {
		byJwt.CreateTime = server.CodecTime(server.NowUtc())
	}
	if byJwt.Subject == "" {
		byJwt.RegisteredClaims = newRegisteredClaims(byJwt.UserId, byJwt.StrictExp)
	}
}
