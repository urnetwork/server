// A POST that carries an idempotency key, on a route that opts in
// (Idempotent), runs at most once per caller, route and key while its record
// lives, and every repeat of it is answered with its first answer. A client
// keeps one key for one operation: the transport resends a written request
// with the same bytes and headers when its answer is lost, and the client
// retries an operation whose outcome is unknown with the same key until the
// operation's deadline. Before the key, every copy ran: a resend of
// /network/auth-client minted a second client, of /auth/verify-send mailed a
// second code and voided the first, and of /subscription/redeem-balance-code
// answered that the code it had just redeemed was unknown.
//
// The key arrives in Idempotency-Key (the IETF httpapi draft's header, the
// header third-party clients of the API send) or in X-UR-Idempotency-Key (the
// header the URnetwork clients send: Go's net/http treats a POST with either
// standard name as replayable, and connect keeps such a POST off its verified
// route, so the clients use a header of their own until every server
// deduplicates). Both name one key; a request that sends two different values
// is refused. A request without a key runs as before the key.
//
// One record per key, in the route's store (Redis, or Postgres for money):
//   - The request claims the key before its handler runs, with a claim of its
//     own that holds the key for ClaimTimeout. A claimed request runs its
//     handler and records its answer (status, headers and body) when the
//     answer is final (idempotencyAnswerFinal), for RecordTimeout, or for
//     RefusalRecordTimeout when it is a refusal. An answer that is not final
//     (a refused credential, a rate limit, a payment quote, a server error)
//     gives the claim back, so a repeat runs again, as before the key. So does
//     a handler that panics.
//   - A repeat whose key holds an answer is answered with it, with
//     Idempotent-Replayed: true, after its credential is checked again. Its
//     handler does not run.
//   - A repeat whose key another copy holds reads the record again until the
//     holder records or gives it back, for PendingWaitTimeout, and is then
//     answered 409 idempotency_in_progress with Retry-After, which asks for it
//     again with the same key. A record this release cannot read (another
//     format, or an answer that does not open) is answered the same way: a
//     request with the key ran or runs, so this one does not.
//   - A repeat whose key names a different request (method, route, path,
//     query, the headers that change what the handler does, and the body) is
//     refused 422 idempotency_key_reused, and runs nothing. A route whose body
//     holds a secret folds the request into its record key instead
//     (FingerprintInRecordKey): a different body under the key is a different
//     operation, which runs and meets the handler's own limits, so neither a
//     422 nor a replay tells a caller who holds a key anything about a body it
//     guesses.
//
// The key's scope is the caller: the verified claims of its token (its
// network and the principal and roles of a network token, or its client for a
// client token, so a refreshed token of the same caller finds the same
// record), or the digest of an API key that the store of API keys knows. A
// route that reads no credential (verify-send, password-reset) scopes its keys
// by the route alone, and a route whose credential is optional scopes a
// request without one by the route and a request with a valid one by its
// caller. The client address is never part of the scope: a resend can leave
// from another route and another address.
//
// The record holds no key and no request. Every secret of a record comes from
// the key, its scope and route, and a server pepper (a vault secret): a
// keyed digest names the record, the request's fingerprint is a keyed digest,
// and the answer is sealed (AES-GCM, over the record's key, state and
// fingerprint), each under its own subkey. So neither a copy of the store
// nor the client's key alone reads an answer, such as a minted client's
// token, or finds the record of a guessed key.
//
// When the store is unavailable, a Redis route runs its handler without a
// record (availability over deduplication, as the contract request id does)
// and a Postgres route refuses with 503 (a money route needs Postgres to run
// at all, so refusing costs it nothing). A Redis claim whose reply was lost
// may still have landed, so the request records under it after it runs; a
// Postgres one is given back. A Redis claim ends with ClaimTimeout, so a
// handler that runs longer can run twice, and its answer is still recorded
// while no other copy holds the key. A Postgres claim whose holder ended
// without an answer is never taken over: it may have committed, so repeats
// are answered 409 idempotency_outcome_unknown until the record's time ends.
// A route whose handler records its answer in its own transaction
// (RecordsInTransaction, IdempotencyRecordInTx) is the exception: its holder
// commits its answer with its effect or neither, so a repeat takes the claim
// over once ClaimTimeout ends. Such a handler whose COMMIT result is lost
// reads the record to learn whether its answer committed
// (IdempotencyAnswerCommitted), and when it cannot, answers outcome unknown
// itself and leaves its claim (IdempotencyOutcomeUnknown). A handler that
// commits and then fails with a 5xx gives its claim back, and a repeat runs
// it again: a money handler keeps its own deduplication (a unique key, a
// compare-and-set, the provider idempotency key IdempotencyProviderKey
// derives, or its answer recorded in its transaction) for that window.
package router

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/apikey"
	"github.com/urnetwork/server/session"
)

// The IETF httpapi draft's request header.
const IdempotencyKeyHeader = "Idempotency-Key"

// The URnetwork clients' request header (see the file comment).
const UrIdempotencyKeyHeader = "X-UR-Idempotency-Key"

// The answer header of a replayed answer, as Stripe names it.
const IdempotentReplayedHeader = "Idempotent-Replayed"

// The answer header in which a server says that it runs a request once for
// each idempotency key, and the value that says so. Every answer of a router
// that serves keyed routes carries it while the process can name records
// (stateIdempotency), so a client learns it from any answer. A client may
// then send a second copy of a keyed request that waits on a silent
// connection; it sends none to a server that does not say so.
const (
	UrIdempotencyHeader      = "X-UR-Idempotency"
	urIdempotencyHeaderValue = "1"
)

// The JSON error codes of the answers the record gives itself.
const (
	IdempotencyErrorCodeInvalidKey  = "idempotency_key_invalid"
	IdempotencyErrorCodeInProgress  = "idempotency_in_progress"
	IdempotencyErrorCodeKeyReused   = "idempotency_key_reused"
	IdempotencyErrorCodeUnavailable = "idempotency_unavailable"
	IdempotencyErrorCodeNotRetained = "idempotency_answer_not_retained"
	// a Postgres claim whose holder ended without an answer: the request may
	// have run, and does not run again under the key
	IdempotencyErrorCodeOutcomeUnknown = "idempotency_outcome_unknown"
)

// Who a route's keys belong to.
type IdempotencyScope int

const (
	// The route authenticates its caller: a key belongs to the verified caller.
	// A request whose credential does not verify reaches the handler without a
	// record, and the handler refuses it.
	IdempotencyScopeCaller IdempotencyScope = iota + 1
	// The route reads no credential: a key belongs to the route alone, and its
	// request content must match.
	IdempotencyScopeRoute
	// The route's credential is optional: a request without an Authorization
	// header is scoped by the route, one with a credential that verifies by its
	// caller, and one whose credential does not verify reaches the handler
	// without a record, which answers it as it answers a bad credential.
	IdempotencyScopeCallerOrRoute
)

// Tunables of a route's record. See the file comment.
type IdempotencySettings struct {
	// How long a final answer that is not a refusal (2xx, 3xx) answers a
	// repeat of its key, from the record's write. It outlasts the clients'
	// operations (connect IdempotencyKeySettings.KeyTimeout, the deadline of
	// an operation's retries) with margin. On Postgres a claim's row is kept
	// this long too, so a claim whose holder ended is never taken for an
	// absent record. Non-positive turns the record off: every request runs.
	RecordTimeout time.Duration
	// How long a final refusal (a recorded 4xx) answers a repeat. Non-positive
	// uses RecordTimeout.
	RefusalRecordTimeout time.Duration
	// How long a request holds its key while its handler runs. It exceeds the
	// route's longest handler. On Redis a handler that runs longer can run
	// twice; on Postgres its repeats are then answered outcome unknown, unless
	// the route records in its transaction (RecordsInTransaction) and a repeat
	// takes the claim over. Non-positive turns the record off.
	ClaimTimeout time.Duration
	// How long a repeat waits for the holder of its key before it is answered
	// in progress. Short against the clients' request budget, which a resend
	// after a lost answer has mostly spent. Non-positive answers at once.
	PendingWaitTimeout time.Duration
	// The first wait between a waiting repeat's reads of the record. It
	// doubles per read up to PendingPollMaxInterval. Non-positive reads once
	// more, when the wait ends.
	PendingPollInterval    time.Duration
	PendingPollMaxInterval time.Duration
	// Bounds each call to the store.
	StoreTimeout time.Duration
	// How many times a Postgres claim is tried when the record it met ends
	// between its insert and its read. Non-positive tries once.
	ClaimAttemptCount int
	// The wait an in-progress or unavailable answer asks for in its
	// Retry-After, in whole seconds, rounded up. Non-positive sends none.
	RetryAfter time.Duration
	// The largest keyed request body. A larger one is refused with 413: it is
	// either recorded or refused, never run unrecorded.
	MaxRequestBodyByteCount int64
	// The largest answer body the record keeps. A final answer that is larger
	// is recorded without its body, and a repeat is answered 409
	// idempotency_answer_not_retained: it ran, and does not run again.
	MaxAnswerBodyByteCount int
	// The longest key accepted, in bytes.
	MaxKeyLength int
	// The shortest key accepted, in bytes. The key is the only secret of a
	// route scoped by the route alone, so a short one is refused.
	MinKeyLength int
}

// The settings of a route whose record is in Redis. A new instance on every
// call.
func DefaultIdempotencySettings() *IdempotencySettings {
	return &IdempotencySettings{
		// the clients end an operation within a minute (connect
		// IdempotencyKeySettings.KeyTimeout); a record is about 0.1-2 KiB
		RecordTimeout:        10 * time.Minute,
		RefusalRecordTimeout: 10 * time.Minute,
		ClaimTimeout:         1 * time.Minute,
		// as the contract request id's wait (2 s), against a 15 s request budget
		PendingWaitTimeout:      2 * time.Second,
		PendingPollInterval:     10 * time.Millisecond,
		PendingPollMaxInterval:  200 * time.Millisecond,
		StoreTimeout:            1 * time.Second,
		ClaimAttemptCount:       3,
		RetryAfter:              1 * time.Second,
		MaxRequestBodyByteCount: 1024 * 1024,
		MaxAnswerBodyByteCount:  64 * 1024,
		MaxKeyLength:            255,
		MinKeyLength:            16,
	}
}

// The settings of a route whose body holds a secret and whose answer is a
// credential (a sign-in, a verification, a password set, a network create,
// an adopted device), in Redis: its answer is kept only while the clients'
// operation can still ask for it again. A new instance on every call.
func DefaultCredentialIdempotencySettings() *IdempotencySettings {
	settings := DefaultIdempotencySettings()
	// five times the clients' one minute operation, and no longer: the record
	// holds a minted token
	settings.RecordTimeout = 5 * time.Minute
	settings.RefusalRecordTimeout = 5 * time.Minute
	return settings
}

// The settings of a mint whose answer is a credential and whose record is in
// Postgres, a route's option for a mint that destroys a secret (a seedphrase
// regenerated, a WireGuard key replaced, a code voided by its successor): it
// fails closed instead of running unrecorded when the store is unavailable,
// and a record Redis could lose in a failover cannot let a repeat destroy the
// secret its first answer handed out. Its answer is kept as briefly as the
// credential settings keep one. A new instance on every call.
func DefaultDurableCredentialIdempotencySettings() *IdempotencySettings {
	settings := DefaultCredentialIdempotencySettings()
	settings.StoreTimeout = DefaultDurableIdempotencySettings().StoreTimeout
	return settings
}

// The settings of a route whose record is in Postgres: a money route, whose
// clients may retry after a restart. A new instance on every call.
func DefaultDurableIdempotencySettings() *IdempotencySettings {
	settings := DefaultIdempotencySettings()
	// as long as Stripe keeps a key, so a repeat a day later still finds the
	// record, and the provider key derived from it still finds Stripe's
	settings.RecordTimeout = 24 * time.Hour
	// a refusal (an unknown code, too little balance) answers its operation's
	// retries, and no later attempt
	settings.RefusalRecordTimeout = 10 * time.Minute
	// a money handler calls providers that answer within seconds; a holder
	// that died leaves its key's outcome unknown
	settings.ClaimTimeout = 2 * time.Minute
	// a refusal when Postgres is slow is a 503 the client retries, so allow
	// a connection the time a busy pool takes to hand one out
	settings.StoreTimeout = 5 * time.Second
	return settings
}

// How long a final answer of status is kept.
func (self *IdempotencySettings) recordTimeoutFor(status int) time.Duration {
	if 400 <= status && 0 < self.RefusalRecordTimeout {
		return self.RefusalRecordTimeout
	}
	return self.RecordTimeout
}

// How long a claim's record is kept in a store that keeps a claim past its
// end (Postgres): as long as any answer of the key.
func (self *IdempotencySettings) claimLifetime() time.Duration {
	return max(self.RecordTimeout, self.RefusalRecordTimeout, self.ClaimTimeout)
}

// Where a route's records live. Implementations are safe for concurrent use.
type IdempotencyStore interface {
	// Writes claimValue unless a record whose time has not ended holds the key,
	// and returns that record's value when one does. Redis keeps the claim for
	// ClaimTimeout; Postgres keeps it for claimLifetime.
	claim(ctx context.Context, recordKey [32]byte, claimValue []byte, settings *IdempotencySettings) (previous []byte, claimed bool, err error)
	// Replaces the claim claimValue with value, kept for lifetime. False when
	// another value holds the key. Redis also writes value when the key holds
	// nothing: a claim that ended, or one whose reply was lost and that never
	// landed, and no copy holds the key since.
	record(ctx context.Context, recordKey [32]byte, claimValue []byte, value []byte, lifetime time.Duration) (bool, error)
	// Removes the claim claimValue. Nothing when it no longer holds the key.
	release(ctx context.Context, recordKey [32]byte, claimValue []byte) error
	// The value of the record whose time has not ended, nil when there is none.
	read(ctx context.Context, recordKey [32]byte) ([]byte, error)
	// What a request gets when the store cannot claim its key: true runs the
	// handler without a record, false refuses with 503.
	runsUnrecorded() bool
	// For logs and metrics.
	name() string
}

// A route's use of idempotency keys.
type IdempotencyPolicy struct {
	Store IdempotencyStore
	Scope IdempotencyScope
	// A person's action inside a Team is scoped to their sign-in, including
	// the current membership. Other routes keep their network identity.
	BindMembership bool
	// The request headers that change what the handler does, part of a
	// request's fingerprint. Credentials never are: the scope covers them.
	FingerprintHeaders []string
	// Folds the request's fingerprint into its record key: a different request
	// under a key is its own operation, run and recorded apart, instead of a
	// 422. Required of a route whose body holds a secret and whose answer is a
	// credential (routeidempotency Entry.SecretBody), where a 422 or a replay
	// would tell whoever holds a key whether a guessed body is the one it ran.
	FingerprintInRecordKey bool
	// The handler records its final answer in its own transaction
	// (IdempotencyRecordInTx), so a holder that ended without an answer
	// committed nothing, and a repeat takes over its claim once ClaimTimeout
	// ends. Postgres only.
	RecordsInTransaction bool
	// Nil uses DefaultIdempotencySettings.
	Settings *IdempotencySettings
	// The answer's body as the record keeps it, for a route whose answer
	// holds a value that must not be kept beside its caller (a payment's
	// refund code): the first request gets the whole answer, and a repeat the
	// recorded one. Nil keeps the answer whole. The gate's own record only:
	// not for a route that records in its transaction.
	RecordedBody func(body []byte) []byte
}

// The request headers that change what an x402-aware handler does
// (controller/x402_controller.go): a quote asked for, or a payment presented.
func X402FingerprintHeaders() []string {
	return []string{"X-UR-X402", "PAYMENT-SIGNATURE", "X-PAYMENT"}
}

// The route with the record of its idempotency keys in front of its handler.
// Apply it before the credential gates (api.applyRouteAccess), so a request
// they refuse never claims a key.
func Idempotent(route *Route, policy *IdempotencyPolicy) *Route {
	policy.check(route.id)
	idempotent := *route
	idempotent.idempotency = policy
	idempotent.handler = idempotencyGate(policy, route.id, route.handler)
	idempotencyCountRoute(policy.Store, route.id)
	return &idempotent
}

// The route's handler with the record of its idempotency keys in front, for
// a caller that dispatches the route's requests in process instead of through
// a Router: a hosted device's local api (server/localclient), whose keyed
// request arrives without HTTP. A request it builds for the handler shares
// the record, the scope (the bearer token's verified caller) and the answers
// of the route's HTTP requests, so a repeat of its key is answered as
// Idempotent answers one. The caller authenticates the request first, as the
// credential gates do for a route.
func IdempotentHandler(route *Route, policy *IdempotencyPolicy) http.HandlerFunc {
	policy.check(route.id)
	idempotencyCountRoute(policy.Store, route.id)
	return idempotencyGate(policy, route.id, route.handler)
}

// Panics for a policy no route can serve: none at all, one without a store or
// scope, or one that records in the handler's transaction on a store that has
// none.
func (self *IdempotencyPolicy) check(routeId string) {
	if self == nil || self.Store == nil || self.Scope < IdempotencyScopeCaller || IdempotencyScopeCallerOrRoute < self.Scope {
		panic(fmt.Errorf("%s: an idempotency policy without a store or a scope", routeId))
	}
	if self.RecordsInTransaction && self.Store.runsUnrecorded() {
		panic(fmt.Errorf("%s: RecordsInTransaction on the %s store, which has no transaction", routeId, self.Store.name()))
	}
}

// The route's idempotency policy, nil when it takes no keys.
func (self *Route) IdempotencyPolicy() *IdempotencyPolicy {
	return self.idempotency
}

type idempotencyTestKey struct{}

// The settings, hook and clock a test gives the keyed requests of one context.
type idempotencyTestOptions struct {
	settings *IdempotencySettings
	// runs once when a repeat finds its key held by another copy, before it
	// waits
	onPending func()
	// the time a claim's end is set from and compared with; nil is time.Now
	now func() time.Time
	// the server pepper in place of the vault's, for a test that runs without
	// a vault; nil reads the vault
	pepper []byte
}

// The real clock unless a test set one.
func (self idempotencyTestOptions) clock() func() time.Time {
	if self.now == nil {
		return time.Now
	}
	return self.now
}

// The time by the clock of the keyed requests of ctx. The router asks for the
// pepper by it too (stateIdempotency), so one clock says how old a failed read
// is.
func idempotencyNow(ctx context.Context) time.Time {
	return idempotencyTestOptionsOf(ctx).clock()()
}

// The test options set on ctx, none outside tests.
func idempotencyTestOptionsOf(ctx context.Context) idempotencyTestOptions {
	if options, ok := ctx.Value(idempotencyTestKey{}).(*idempotencyTestOptions); ok {
		return *options
	}
	return idempotencyTestOptions{}
}

// Returns ctx whose keyed requests use settings in place of their route's
// (when non-nil), and run onPending (when non-nil) once a copy finds its key
// held by another copy, before it waits. A clock set on ctx is kept.
func Testing_WithIdempotencySettings(ctx context.Context, settings *IdempotencySettings, onPending func()) context.Context {
	options := idempotencyTestOptionsOf(ctx)
	options.settings = settings
	options.onPending = onPending
	return context.WithValue(ctx, idempotencyTestKey{}, &options)
}

// Returns ctx whose keyed requests read the time from now to set and compare
// their claims' ends, so a test moves a claim past its end without waiting.
// Settings and a hook set on ctx are kept.
func Testing_WithIdempotencyNow(ctx context.Context, now func() time.Time) context.Context {
	options := idempotencyTestOptionsOf(ctx)
	options.now = now
	return context.WithValue(ctx, idempotencyTestKey{}, &options)
}

// Returns ctx whose keyed requests derive their records' secrets with pepper
// in place of the vault's server pepper, for a test that runs without a
// vault. Settings, a hook and a clock set on ctx are kept.
func Testing_WithIdempotencyPepper(ctx context.Context, pepper []byte) context.Context {
	options := idempotencyTestOptionsOf(ctx)
	options.pepper = pepper
	return context.WithValue(ctx, idempotencyTestKey{}, &options)
}

// The settings a keyed request of the route runs with, and the test options
// of its ctx, with the real clock unless a test set one.
func (self *IdempotencyPolicy) settingsFor(ctx context.Context) (*IdempotencySettings, idempotencyTestOptions) {
	options := idempotencyTestOptionsOf(ctx)
	options.now = options.clock()
	if options.settings != nil {
		return options.settings, options
	}
	if self.Settings != nil {
		return self.Settings, options
	}
	return DefaultIdempotencySettings(), options
}

type idempotencyProviderKey struct{}

// The idempotency key a handler passes to a provider that takes one (Stripe's
// IdempotencyKey, Circle's idempotencyKey) for the keyed request it serves:
// the same for every copy of the request, so a provider deduplicates what a
// repeat that runs again (after a 5xx, or with its record lost) asks of it. A
// UUID, 36 characters, which every provider takes. False for a request
// without a key.
func IdempotencyProviderKey(ctx context.Context) (string, bool) {
	key, ok := ctx.Value(idempotencyProviderKey{}).(string)
	return key, ok
}

var idempotencyResults = []string{
	"claimed", "replayed", "in_progress", "key_reused", "unrecorded", "unavailable",
	"recorded", "record_failed", "released", "release_failed", "not_retained",
	"invalid_key", "uncredentialed", "outcome_unknown",
}

// The route label is the Route id, as urnetwork_http_requests_total's, so the
// two join; the routes are the opted-in table's, so the label set is bounded.
var idempotencyCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_http_idempotency_requests_total",
	Help: "Keyed requests on idempotent routes, by route and by what the key's record did: claimed (ran under the key), replayed (answered with the key's answer), in_progress (answered 409 while another copy held the key, or its record could not be read), key_reused (the key named another request, 422), unrecorded (the store was unavailable, so it ran without a record), unavailable (the store was unavailable, 503), recorded and record_failed (the write of a final answer), released and release_failed (a claim given back without a final answer), not_retained (a final answer recorded without its body), invalid_key (400), uncredentialed (a credential that did not verify, left to the handler), outcome_unknown (a Postgres claim whose holder ended without an answer, or a handler that could not tell whether its effect committed, 409).",
}, []string{"store", "route", "result"})

func init() {
	prometheus.MustRegister(idempotencyCounter)
}

// Creates every result's series of an opted-in route at zero, so a rate over
// any window is defined from the route's first keyed request.
func idempotencyCountRoute(store IdempotencyStore, routeId string) {
	for _, result := range idempotencyResults {
		idempotencyCounter.WithLabelValues(store.name(), routeId, result)
	}
}

// Counts one keyed request's result on the route.
func idempotencyCount(store IdempotencyStore, routeId string, result string) {
	idempotencyCounter.WithLabelValues(store.name(), routeId, result).Inc()
}

// The request's key, with one pair of surrounding quotes removed (the draft
// sends it as a structured-field string). Present is false without a key.
func idempotencyKeyOf(r *http.Request, settings *IdempotencySettings) (key string, present bool, err error) {
	values := append(r.Header.Values(IdempotencyKeyHeader), r.Header.Values(UrIdempotencyKeyHeader)...)
	if len(values) == 0 {
		return "", false, nil
	}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if 2 <= len(value) && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		if key != "" && value != key {
			return "", true, errors.New("Two different idempotency keys.")
		}
		key = value
	}
	if len(key) < settings.MinKeyLength || settings.MaxKeyLength < len(key) {
		return "", true, fmt.Errorf("An idempotency key has %d to %d characters.", settings.MinKeyLength, settings.MaxKeyLength)
	}
	for i := 0; i < len(key); i += 1 {
		if c := key[i]; c < 0x21 || 0x7e < c {
			return "", true, errors.New("An idempotency key has printable ASCII characters only.")
		}
	}
	return key, true, nil
}

// What the request's credential is to the record.
type idempotencyCallerOutcome int

const (
	// the credential verified: the caller is its scope
	idempotencyCallerVerified idempotencyCallerOutcome = iota
	// no credential, or one that does not verify: the handler refuses it
	idempotencyCallerRefused
	// an API key that could not be looked up: the store's unavailable answer
	idempotencyCallerUnavailable
)

// An API key bearer: "urn_" and 52 base32hex characters (apikey's generated
// keys, session's apiKeyTokenLength).
const idempotencyApiKeyPrefix = "urn_"
const idempotencyApiKeyLength = 56

// Looks up an API key's network; a seam for tests.
var idempotencyApiKeyLookup = func(ctx context.Context, apiKey string) *apikey.NetworkByApiKey {
	return apikey.GetNetworkByApiKey(apiKey, ctx)
}

// The caller a key belongs to: the verified claims of its token, or the
// digest of an API key the store of keys knows. A network token is its
// network and the principal and roles it carries (an auth code's session
// carries an app user's), so two sessions of one network with different
// principals or roles are different callers; a client token is its client.
// A bearer that is not a well formed API key is never looked up, so a junk
// bearer costs no store write.
func idempotencyCaller(r *http.Request, bindMembership bool) (string, idempotencyCallerOutcome) {
	const bearerPrefix = "Bearer "
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, bearerPrefix) {
		return "", idempotencyCallerRefused
	}
	token := authorization[len(bearerPrefix):]
	if strings.HasPrefix(token, idempotencyApiKeyPrefix) {
		if len(token) != idempotencyApiKeyLength {
			return "", idempotencyCallerRefused
		}
		for i := len(idempotencyApiKeyPrefix); i < len(token); i += 1 {
			if c := token[i]; !('0' <= c && c <= '9' || 'A' <= c && c <= 'V') {
				return "", idempotencyCallerRefused
			}
		}
		var network *apikey.NetworkByApiKey
		var lookupErr error
		server.HandleError(func() {
			network = idempotencyApiKeyLookup(r.Context(), token)
		}, func(err error) {
			lookupErr = err
		})
		if lookupErr != nil {
			return "", idempotencyCallerUnavailable
		}
		if network == nil {
			return "", idempotencyCallerRefused
		}
		digest := sha256.Sum256([]byte(token))
		return "key:" + hex.EncodeToString(digest[:]), idempotencyCallerVerified
	}
	byJwt, err := session.ParseByJwtForAudience(r.Context(), token, session.ByJwtAudienceApi)
	if err != nil {
		return "", idempotencyCallerRefused
	}
	if byJwt.ClientId != nil {
		return fmt.Sprintf("network:%s:client:%s", byJwt.NetworkId, *byJwt.ClientId), idempotencyCallerVerified
	}
	roles := slices.Clone(byJwt.Roles)
	slices.Sort(roles)
	identity := sha256.New()
	for _, part := range append([]string{byJwt.Principal}, roles...) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		identity.Write(length[:])
		identity.Write([]byte(part))
	}
	if bindMembership {
		// A converted network's earlier credential is adopted as the
		// first Owner, whose member id equals the user id. A later rejoin
		// gets its own id and cannot replay the earlier member's answer.
		memberId := byJwt.UserId
		if byJwt.MemberId != nil {
			memberId = *byJwt.MemberId
		}
		return fmt.Sprintf("network:%s:user:%s:member:%s:key:%v:identity:%x",
			byJwt.NetworkId, byJwt.UserId, memberId, byJwt.ApiKeyId, identity.Sum(nil)), idempotencyCallerVerified
	}
	return fmt.Sprintf("network:%s:identity:%x", byJwt.NetworkId, identity.Sum(nil)), idempotencyCallerVerified
}

// The vault resource and field of the server pepper.
const (
	idempotencyPepperResource = "idempotency.yml"
	idempotencyPepperField    = "idempotency_pepper"
)

// The server pepper of every record: a vault secret of its own,
// idempotency.yml's idempotency_pepper, through its own label, so knowing a
// client's key and reading the store finds and opens nothing. It is no other
// secret's derivative, so rotating another pepper, such as client.yml's
// client_ip_hash_pepper of client addresses, changes no record key and no
// provider key derived from one (owner decision, 2026-12-11). Every server
// that serves a keyed route reads it: the api, and the proxy's local
// authority. A missing or blank one is refused: the records' secrets would
// then be computable from the key alone, and a keyed request is answered as
// when its store is unavailable (idempotencyStoreUnavailable).
func loadIdempotencyPepper() ([]byte, error) {
	resource, err := server.Vault.SimpleResource(idempotencyPepperResource)
	if err != nil {
		glog.Errorf("[h][idempotency]no server pepper: %s\n", err)
		return nil, err
	}
	values := resource.String(idempotencyPepperField)
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		err := fmt.Errorf("%s %s is missing or blank", idempotencyPepperResource, idempotencyPepperField)
		glog.Errorf("[h][idempotency]no server pepper: %s\n", err)
		return nil, err
	}
	return hkdf.Key(sha256.New, []byte(values[0]), nil, "urnetwork http idempotency pepper v2", sha256.Size)
}

// Tunables of the process's reads of the server pepper
// (idempotencyPepperState).
type IdempotencyPepperSettings struct {
	// How long a read of the pepper that failed (idempotency.yml missing,
	// unreadable or blank) answers for it. The first request after it
	// reads the vault again, so a server whose vault gets the pepper after it
	// started serves keyed requests with it within this long, without a
	// restart. Non-positive reads again for every request.
	RetryInterval time.Duration
}

// A new instance on every call.
func DefaultIdempotencyPepperSettings() *IdempotencyPepperSettings {
	return &IdempotencyPepperSettings{
		// while the pepper is missing, one vault read and one log line a
		// minute, against a minute of keyed requests answered without a
		// record after it is put in place
		RetryInterval: 1 * time.Minute,
	}
}

// The server pepper as a process holds it: read from the vault
// (loadIdempotencyPepper) by the first request of a router that serves keyed
// routes, whose answer says whether it is in place (stateIdempotency), and kept
// for the process once a read finds it. A read that fails is kept only for
// RetryInterval; until then keyed requests are answered as without a pepper
// (idempotencyStoreUnavailable: 503 on Postgres, unrecorded on Redis) without
// reading the vault, so a missing pepper is read and logged once per
// RetryInterval. Safe for concurrent use: a read holds the lock, so requests
// that need the pepper while it is missing wait for one read rather than each
// making their own.
type idempotencyPepperState struct {
	settings *IdempotencyPepperSettings
	load     func() ([]byte, error)

	// set once a read finds the pepper
	pepper atomic.Pointer[[]byte]

	stateLock sync.Mutex
	// the last read's failure and its time, nil before one fails
	readErr  error
	readTime time.Time
}

func newIdempotencyPepperState(settings *IdempotencyPepperSettings, load func() ([]byte, error)) *idempotencyPepperState {
	return &idempotencyPepperState{
		settings: settings,
		load:     load,
	}
}

// The pepper, or the last read's failure while it is younger than
// RetryInterval. now is the request's clock (idempotencyNow).
func (self *idempotencyPepperState) get(now time.Time) ([]byte, error) {
	if pepper := self.pepper.Load(); pepper != nil {
		return *pepper, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if pepper := self.pepper.Load(); pepper != nil {
		// read by the request this one waited for
		return *pepper, nil
	}
	if self.readErr != nil && now.Sub(self.readTime) < self.settings.RetryInterval {
		return nil, self.readErr
	}
	pepper, err := self.load()
	if err != nil {
		self.readErr = err
		self.readTime = now
		return nil, err
	}
	self.pepper.Store(&pepper)
	self.readErr = nil
	return pepper, nil
}

// The process's server pepper. Replaceable only by tests.
var idempotencyPepper = newIdempotencyPepperState(DefaultIdempotencyPepperSettings(), loadIdempotencyPepper)

// Says on an answer that the process runs a request once for each idempotency
// key (UrIdempotencyHeader), or nothing while it has no pepper to name records
// with: a Redis route then runs every copy.
func stateIdempotency(header http.Header, pepper *idempotencyPepperState, now time.Time) {
	if _, err := pepper.get(now); err != nil {
		return
	}
	header.Set(UrIdempotencyHeader, urIdempotencyHeaderValue)
}

// The secrets of one key in one scope and route: where its record is, what
// fingerprints its request, what seals its answer, and its provider key. Each
// is its own subkey of the key's secret.
type idempotencyKeySecrets struct {
	// names the record, with the fingerprint when the route folds it in
	recordKeySecret [32]byte
	// the keyed digest of a request (fingerprint)
	fingerprintKey [32]byte
	// seals the answer (AES-256-GCM)
	sealKey [32]byte
	// derives the provider key from the record key
	providerKeySecret [32]byte
}

// The key's secret is HMAC-SHA-256 keyed by the server pepper (HKDF-Extract)
// over the scope, the method, the route and the key; each subkey is
// HKDF-Expand of it under its own label.
func newIdempotencyKeySecrets(pepper []byte, scope string, method string, routeId string, key string) *idempotencyKeySecrets {
	var material bytes.Buffer
	for _, part := range []string{"urnetwork http idempotency key v2", scope, method, routeId, key} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		material.Write(length[:])
		material.WriteString(part)
	}
	secret, err := hkdf.Extract(sha256.New, material.Bytes(), pepper)
	if err != nil {
		panic(err)
	}
	subkey := func(label string) [32]byte {
		value, err := hkdf.Expand(sha256.New, secret, label, 32)
		if err != nil {
			panic(err)
		}
		return [32]byte(value)
	}
	return &idempotencyKeySecrets{
		recordKeySecret:   subkey("urnetwork http idempotency record key v2"),
		fingerprintKey:    subkey("urnetwork http idempotency fingerprint v2"),
		sealKey:           subkey("urnetwork http idempotency seal v2"),
		providerKeySecret: subkey("urnetwork http idempotency provider key v2"),
	}
}

// The record's key in the store: a keyed digest that names neither the scope
// nor the key, and the request's fingerprint when folded in.
func (self *idempotencyKeySecrets) recordKey(fingerprint [32]byte, foldFingerprint bool) [32]byte {
	mac := hmac.New(sha256.New, self.recordKeySecret[:])
	if foldFingerprint {
		mac.Write([]byte{1})
		mac.Write(fingerprint[:])
	} else {
		mac.Write([]byte{0})
	}
	return [32]byte(mac.Sum(nil))
}

// A UUID from the record key (see IdempotencyProviderKey).
func (self *idempotencyKeySecrets) providerKey(recordKey [32]byte) string {
	mac := hmac.New(sha256.New, self.providerKeySecret[:])
	mac.Write(recordKey[:])
	digest := mac.Sum(nil)
	digest[6] = (digest[6] & 0x0f) | 0x40
	digest[8] = (digest[8] & 0x3f) | 0x80
	h := hex.EncodeToString(digest[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// The request a key names, as a keyed digest: the method, the route and path,
// the query, the fingerprint headers, and the body.
func (self *idempotencyKeySecrets) fingerprint(r *http.Request, routeId string, headers []string, body []byte) [32]byte {
	mac := hmac.New(sha256.New, self.fingerprintKey[:])
	field := func(value []byte) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		mac.Write(length[:])
		mac.Write(value)
	}
	field([]byte("urnetwork http idempotency fingerprint v2"))
	field([]byte(r.Method))
	field([]byte(routeId))
	field([]byte(r.URL.Path))
	field([]byte(r.URL.RawQuery))
	for _, header := range headers {
		field([]byte(http.CanonicalHeaderKey(header)))
		field([]byte(strings.Join(r.Header.Values(header), "\x00")))
	}
	field(body)
	return [32]byte(mac.Sum(nil))
}

// A stored answer.
type idempotencyAnswer struct {
	status int
	header http.Header
	body   []byte
	// false when the body was larger than the record keeps
	retained bool
}

// The associated data of a sealed answer: the record's key and the record's
// version, state and fingerprint, so a sealed answer opens only in its own
// record, for its own request.
func idempotencySealData(recordKey [32]byte, state byte, fingerprint [32]byte) []byte {
	data := make([]byte, 0, 32+2+32)
	data = append(data, recordKey[:]...)
	data = append(data, idempotencyRecordVersion, state)
	data = append(data, fingerprint[:]...)
	return data
}

// The AES-256-GCM of the seal key.
func (self *idempotencyKeySecrets) aead() cipher.AEAD {
	block, err := aes.NewCipher(self.sealKey[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}

// Seals plaintext with a random nonce, bound to data (idempotencySealData).
func (self *idempotencyKeySecrets) seal(plaintext []byte, data []byte) []byte {
	aead := self.aead()
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return aead.Seal(nonce, nonce, plaintext, data)
}

// Opens what seal sealed with the same data; an error for anything else.
func (self *idempotencyKeySecrets) open(sealed []byte, data []byte) ([]byte, error) {
	aead := self.aead()
	if len(sealed) < aead.NonceSize() {
		return nil, errors.New("idempotency answer is truncated")
	}
	return aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], data)
}

// The record format. A record of another version is one this release cannot
// read, which a repeat answers as in progress.
const idempotencyRecordVersion = 2

const (
	idempotencyRecordClaimed  = 1
	idempotencyRecordAnswered = 2
)

// version, state and fingerprint; then a claim's token and end (unix
// milliseconds), or the sealed answer
const idempotencyRecordHeaderLength = 2 + 32
const idempotencyRecordClaimedLength = idempotencyRecordHeaderLength + 16 + 8

// The value of a final answer's record.
func (self *idempotencyKeySecrets) answerValue(recordKey [32]byte, fingerprint [32]byte, answer *idempotencyAnswer) []byte {
	value := make([]byte, 0, idempotencyRecordHeaderLength+64+len(answer.body))
	value = append(value, idempotencyRecordVersion, idempotencyRecordAnswered)
	value = append(value, fingerprint[:]...)
	return append(value, self.seal(encodeIdempotencyAnswer(answer), idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint))...)
}

// UrIdempotencyHeader as a header map holds it.
var canonicalUrIdempotencyHeader = http.CanonicalHeaderKey(UrIdempotencyHeader)

// The headers an answer keeps: what the handler set, without what the
// transport sets for each response, and without what the process says of
// itself (UrIdempotencyHeader), which the process that replays the answer says
// anew.
func idempotencyAnswerHeader(header http.Header) http.Header {
	kept := http.Header{}
	for name, values := range header {
		switch http.CanonicalHeaderKey(name) {
		case "Date", "Content-Length", "Connection", "Transfer-Encoding", "Trailer", "Set-Cookie", IdempotentReplayedHeader, canonicalUrIdempotencyHeader:
			continue
		}
		kept[name] = append([]string{}, values...)
	}
	return kept
}

// The answer as the record seals it: status, retained, the header pairs in
// name order, then the body.
func encodeIdempotencyAnswer(answer *idempotencyAnswer) []byte {
	var b bytes.Buffer
	b.Grow(16 + len(answer.body))
	var u16 [2]byte
	putU16 := func(value int) {
		binary.BigEndian.PutUint16(u16[:], uint16(value))
		b.Write(u16[:])
	}
	putU16(answer.status)
	if answer.retained {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
	names := make([]string, 0, len(answer.header))
	for name := range answer.header {
		names = append(names, name)
	}
	sort.Strings(names)
	pairCount := 0
	for _, name := range names {
		pairCount += len(answer.header[name])
	}
	putU16(pairCount)
	for _, name := range names {
		for _, value := range answer.header[name] {
			putU16(len(name))
			b.WriteString(name)
			putU16(len(value))
			b.WriteString(value)
		}
	}
	b.Write(answer.body)
	return b.Bytes()
}

// The answer encodeIdempotencyAnswer encoded; an error for a malformed one.
func decodeIdempotencyAnswer(encoded []byte) (*idempotencyAnswer, error) {
	malformed := errors.New("idempotency answer is malformed")
	u16 := func() (int, bool) {
		if len(encoded) < 2 {
			return 0, false
		}
		value := int(binary.BigEndian.Uint16(encoded))
		encoded = encoded[2:]
		return value, true
	}
	text := func() (string, bool) {
		n, ok := u16()
		if !ok || len(encoded) < n {
			return "", false
		}
		value := string(encoded[:n])
		encoded = encoded[n:]
		return value, true
	}
	status, ok := u16()
	if !ok || len(encoded) < 1 {
		return nil, malformed
	}
	answer := &idempotencyAnswer{status: status, retained: encoded[0] == 1, header: http.Header{}}
	encoded = encoded[1:]
	pairCount, ok := u16()
	if !ok {
		return nil, malformed
	}
	for range pairCount {
		name, ok := text()
		if !ok {
			return nil, malformed
		}
		value, ok := text()
		if !ok {
			return nil, malformed
		}
		answer.header[name] = append(answer.header[name], value)
	}
	answer.body = encoded
	return answer, nil
}

// Whether an answer is the request's final answer, recorded for its repeats.
// A request that got any other answer ran nothing that a repeat must not run
// again: its credential or its rate limit refused it, it was asked to pay, it
// met another copy, or the server failed and may not have run it.
func idempotencyAnswerFinal(status int) bool {
	switch {
	case status < 200:
		return false
	case status < 400:
		return true
	}
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
		http.StatusRequestTimeout, http.StatusConflict, http.StatusPreconditionFailed,
		http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status < 500
}

// Writes an answer the record gives itself, as RaiseHttpError's JSON
// refusals are written, with its length (WriteResponse) and a Retry-After of
// retryAfter when it is positive.
func writeIdempotencyRefusal(w http.ResponseWriter, status int, code string, message string, retryAfter time.Duration) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if 0 < retryAfter {
		seconds := (retryAfter + time.Second - 1) / time.Second
		w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
	}
	WriteResponse(w, status, fmt.Appendf(nil, "{\"error\":%s,\"code\":%s}\n", strconv.Quote(message), strconv.Quote(code)))
}

// Tees what the handler writes, up to the record's body bound.
type idempotencyRecorder struct {
	writer   http.ResponseWriter
	maxBody  int
	status   int
	body     bytes.Buffer
	overflow bool
}

// Exposes the next writer to http.ResponseController.
func (self *idempotencyRecorder) Unwrap() http.ResponseWriter {
	return self.writer
}

func (self *idempotencyRecorder) Header() http.Header {
	return self.writer.Header()
}

func (self *idempotencyRecorder) WriteHeader(status int) {
	if self.status == 0 && 200 <= status {
		self.status = status
	}
	self.writer.WriteHeader(status)
}

func (self *idempotencyRecorder) Write(b []byte) (int, error) {
	if self.status == 0 {
		self.status = http.StatusOK
	}
	if !self.overflow {
		if self.body.Len()+len(b) <= self.maxBody {
			self.body.Write(b)
		} else {
			self.overflow = true
			self.body = bytes.Buffer{}
		}
	}
	return self.writer.Write(b)
}

// What a keyed request found for its key.
type idempotencyOutcome int

const (
	// the store was unavailable: run without a record, or refuse
	idempotencyUnrecorded idempotencyOutcome = iota
	idempotencyUnavailable
	// this request holds the key: run, then record
	idempotencyClaimed
	// the key holds an answer: replay it
	idempotencyReplay
	// another copy holds the key, or its record cannot be read: ask again
	idempotencyInProgress
	// the key names another request: refuse
	idempotencyKeyReused
	// a Postgres claim whose holder ended without an answer: it may have run
	idempotencyOutcomeUnknown
)

type idempotencyClaimContextKey struct{}

// One keyed request's use of its key. Owned by that request's goroutine, but
// for recordedInTx and outcomeUnknown, which the handler sets.
type idempotencyClaim struct {
	store IdempotencyStore
	// the Route id, for metrics
	routeId     string
	settings    *IdempotencySettings
	secrets     *idempotencyKeySecrets
	recordKey   [32]byte
	fingerprint [32]byte
	// the claim, which only this request can replace or remove; nil once it
	// was recorded or given back
	claimValue []byte
	// the handler's headers, including its cache policy, at the time it
	// records a transactional answer
	responseHeader http.Header
	// the value the handler's own transaction last wrote in place of the
	// claim (IdempotencyRecordInTx), nil for none; it is the record's once
	// that transaction commits
	recordedInTx atomic.Pointer[[]byte]
	// the handler cannot tell whether its effect committed
	// (IdempotencyOutcomeUnknown): the claim stays
	outcomeUnknown atomic.Bool
}

// A new claim's value: the fingerprint, a token of this request's own for the
// compare-and-set, and the claim's end.
func newIdempotencyClaimValue(fingerprint [32]byte, claimEnd time.Time) []byte {
	value := make([]byte, 0, idempotencyRecordClaimedLength)
	value = append(value, idempotencyRecordVersion, idempotencyRecordClaimed)
	value = append(value, fingerprint[:]...)
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		panic(err)
	}
	value = append(value, token...)
	return binary.BigEndian.AppendUint64(value, uint64(claimEnd.UnixMilli()))
}

// A claim's end, false when the value is not a claim this release reads.
func idempotencyClaimEnd(value []byte) (time.Time, bool) {
	if len(value) != idempotencyRecordClaimedLength {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(binary.BigEndian.Uint64(value[idempotencyRecordClaimedLength-8:]))), true
}

// Claims the request's key, or reads what holds it: waits for another copy's
// answer up to PendingWaitTimeout, reading the record without claiming until
// it is free.
func beginIdempotentRequest(
	ctx context.Context,
	policy *IdempotencyPolicy,
	routeId string,
	settings *IdempotencySettings,
	options idempotencyTestOptions,
	secrets *idempotencyKeySecrets,
	recordKey [32]byte,
	fingerprint [32]byte,
) (claim *idempotencyClaim, outcome idempotencyOutcome, answer *idempotencyAnswer) {
	store := policy.Store
	newClaim := func() *idempotencyClaim {
		return &idempotencyClaim{
			store:       store,
			routeId:     routeId,
			settings:    settings,
			secrets:     secrets,
			recordKey:   recordKey,
			fingerprint: fingerprint,
			claimValue:  newIdempotencyClaimValue(fingerprint, options.now().Add(settings.ClaimTimeout)),
		}
	}
	// a claim whose write failed may still have landed: Redis runs the
	// request and records under it (a write that succeeds only where it
	// landed, or where nothing holds the key); otherwise it is given back
	failed := func(claim *idempotencyClaim, pendingObserved bool) (*idempotencyClaim, idempotencyOutcome, *idempotencyAnswer) {
		if ctx.Err() != nil {
			claim.release(ctx)
			return nil, idempotencyUnavailable, nil
		}
		if pendingObserved {
			// another copy held the key: running now could run twice
			claim.release(ctx)
			idempotencyCount(store, routeId, "in_progress")
			return nil, idempotencyInProgress, nil
		}
		if store.runsUnrecorded() {
			idempotencyCount(store, routeId, "unrecorded")
			return claim, idempotencyUnrecorded, nil
		}
		claim.release(ctx)
		idempotencyCount(store, routeId, "unavailable")
		return nil, idempotencyUnavailable, nil
	}
	inProgress := func() (*idempotencyClaim, idempotencyOutcome, *idempotencyAnswer) {
		idempotencyCount(store, routeId, "in_progress")
		return nil, idempotencyInProgress, nil
	}

	// the wait is real time, whatever clock a test gives the claims
	waitEnd := time.Now().Add(settings.PendingWaitTimeout)
	pollInterval := settings.PendingPollInterval
	pendingObserved := false
	// read, not claim, while another copy holds the key: a waiting copy writes
	// nothing until the key is free
	claiming := true
	for {
		var previous []byte
		if claiming {
			claim := newClaim()
			storeCtx, cancel := context.WithTimeout(ctx, settings.StoreTimeout)
			value, claimed, err := store.claim(storeCtx, recordKey, claim.claimValue, settings)
			cancel()
			if err != nil {
				if glog.V(1) {
					glog.Infof("[h][idempotency]%s claim failed = %v\n", store.name(), err)
				}
				return failed(claim, pendingObserved)
			}
			if claimed {
				idempotencyCount(store, routeId, "claimed")
				return claim, idempotencyClaimed, nil
			}
			previous = value
		} else {
			storeCtx, cancel := context.WithTimeout(ctx, settings.StoreTimeout)
			value, err := store.read(storeCtx, recordKey)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil, idempotencyUnavailable, nil
				}
				// another copy held the key: running now could run twice
				return inProgress()
			}
			if value == nil {
				// the holder gave the key back, or its record's time ended
				claiming = true
				continue
			}
			previous = value
		}

		if len(previous) < idempotencyRecordHeaderLength || previous[0] != idempotencyRecordVersion {
			// a value this release cannot read: a request with the key ran or
			// runs, so this one does not
			return inProgress()
		}
		if !hmac.Equal(previous[2:idempotencyRecordHeaderLength], fingerprint[:]) {
			idempotencyCount(store, routeId, "key_reused")
			return nil, idempotencyKeyReused, nil
		}
		switch previous[1] {
		case idempotencyRecordAnswered:
			plaintext, err := secrets.open(previous[idempotencyRecordHeaderLength:], idempotencySealData(recordKey, idempotencyRecordAnswered, fingerprint))
			if err == nil {
				answer, err = decodeIdempotencyAnswer(plaintext)
			}
			if err != nil {
				return inProgress()
			}
			idempotencyCount(store, routeId, "replayed")
			return nil, idempotencyReplay, answer
		case idempotencyRecordClaimed:
		default:
			return inProgress()
		}

		claimEnd, ok := idempotencyClaimEnd(previous)
		if !ok {
			return inProgress()
		}
		if !options.now().Before(claimEnd) && !store.runsUnrecorded() {
			// a Postgres claim whose holder ended without an answer
			if !policy.RecordsInTransaction {
				// it may have committed: never run again under the key
				idempotencyCount(store, routeId, "outcome_unknown")
				return nil, idempotencyOutcomeUnknown, nil
			}
			// the holder records in its transaction, so it committed nothing,
			// or it commits nothing once its claim is replaced
			claim := newClaim()
			storeCtx, cancel := context.WithTimeout(ctx, settings.StoreTimeout)
			replaced, err := store.record(storeCtx, recordKey, previous, claim.claimValue, settings.claimLifetime())
			cancel()
			if err != nil {
				return failed(claim, pendingObserved)
			}
			if replaced {
				idempotencyCount(store, routeId, "claimed")
				return claim, idempotencyClaimed, nil
			}
			// another copy took it first, or its holder answered
			claiming = false
			continue
		}

		// another copy holds the key
		if !pendingObserved {
			pendingObserved = true
			if options.onPending != nil {
				options.onPending()
			}
		}
		remaining := time.Until(waitEnd)
		if remaining <= 0 {
			return inProgress()
		}
		wait := remaining
		if 0 < pollInterval {
			wait = min(pollInterval, remaining)
			pollInterval = min(2*pollInterval, max(pollInterval, settings.PendingPollMaxInterval))
		}
		select {
		case <-ctx.Done():
			return nil, idempotencyUnavailable, nil
		case <-time.After(wait):
		}
		claiming = false
	}
}

// Replaces the claim with the final answer, for repeats of the key. Runs even
// when the request has ended since its handler returned.
func (self *idempotencyClaim) record(ctx context.Context, answer *idempotencyAnswer) {
	if self.claimValue == nil {
		return
	}
	claimValue := self.claimValue
	self.claimValue = nil
	value := self.secrets.answerValue(self.recordKey, self.fingerprint, answer)
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.StoreTimeout)
	defer cancel()
	replaced, err := self.store.record(storeCtx, self.recordKey, claimValue, value, self.settings.recordTimeoutFor(answer.status))
	if err != nil || !replaced {
		if self.recordedInTx.Load() != nil {
			// the handler's transaction recorded the answer
			idempotencyCount(self.store, self.routeId, "recorded")
			return
		}
		// Another copy holds the key, or the claim stays until its end. A
		// repeat then runs again (Redis) or is answered outcome unknown
		// (Postgres).
		if glog.V(1) {
			glog.Infof("[h][idempotency]%s record failed (replaced=%t) = %v\n", self.store.name(), replaced, err)
		}
		idempotencyCount(self.store, self.routeId, "record_failed")
		return
	}
	idempotencyCount(self.store, self.routeId, "recorded")
	if !answer.retained {
		idempotencyCount(self.store, self.routeId, "not_retained")
	}
}

// Gives back a claim without a final answer, so the key's next request runs
// again. A recorded claim stays.
func (self *idempotencyClaim) release(ctx context.Context) {
	if self.claimValue == nil {
		return
	}
	claimValue := self.claimValue
	self.claimValue = nil
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.StoreTimeout)
	defer cancel()
	if err := self.store.release(storeCtx, self.recordKey, claimValue); err != nil {
		// the claim ends at ClaimTimeout
		idempotencyCount(self.store, self.routeId, "release_failed")
		return
	}
	idempotencyCount(self.store, self.routeId, "released")
}

// Answers a keyed request the store could not take: the handler runs without
// a record (Redis), or 503 (Postgres).
func idempotencyStoreUnavailable(
	w http.ResponseWriter,
	r *http.Request,
	policy *IdempotencyPolicy,
	routeId string,
	settings *IdempotencySettings,
	handler http.HandlerFunc,
) {
	if policy.Store.runsUnrecorded() {
		idempotencyCount(policy.Store, routeId, "unrecorded")
		handler(w, r)
		return
	}
	idempotencyCount(policy.Store, routeId, "unavailable")
	writeIdempotencyRefusal(w, http.StatusServiceUnavailable, IdempotencyErrorCodeUnavailable, "Temporarily unavailable. Retry shortly with the same idempotency key.", settings.RetryAfter)
}

// The record of a route's keys in front of its handler. See the file comment.
func idempotencyGate(policy *IdempotencyPolicy, routeId string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		settings, options := policy.settingsFor(r.Context())
		key, present, err := idempotencyKeyOf(r, settings)
		if !present || settings.RecordTimeout <= 0 || settings.ClaimTimeout <= 0 {
			handler(w, r)
			return
		}
		if err != nil {
			idempotencyCount(policy.Store, routeId, "invalid_key")
			writeIdempotencyRefusal(w, http.StatusBadRequest, IdempotencyErrorCodeInvalidKey, err.Error(), 0)
			return
		}

		scope := "route"
		credentialed := false
		if policy.Scope == IdempotencyScopeCaller || policy.Scope == IdempotencyScopeCallerOrRoute && r.Header.Get("Authorization") != "" {
			caller, callerOutcome := idempotencyCaller(r, policy.BindMembership)
			switch callerOutcome {
			case idempotencyCallerRefused:
				// the handler refuses the credential, and runs nothing, or
				// serves the request as it serves a bad credential
				idempotencyCount(policy.Store, routeId, "uncredentialed")
				handler(w, r)
				return
			case idempotencyCallerUnavailable:
				idempotencyStoreUnavailable(w, r, policy, routeId, settings, handler)
				return
			}
			scope = caller
			credentialed = true
		}

		// the body is read once, bounded, and given to the handler as read
		var body []byte
		if r.Body != nil {
			if settings.MaxRequestBodyByteCount < r.ContentLength {
				writeHttpError(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			body, err = io.ReadAll(io.LimitReader(r.Body, settings.MaxRequestBodyByteCount+1))
			r.Body.Close()
			if err != nil {
				writeHttpError(w, UnreadableRequestBodyMessage, http.StatusBadRequest)
				return
			}
			if settings.MaxRequestBodyByteCount < int64(len(body)) {
				writeHttpError(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}

		pepper := options.pepper
		if pepper == nil {
			pepper, err = idempotencyPepper.get(options.now())
			if err != nil {
				idempotencyStoreUnavailable(w, r, policy, routeId, settings, handler)
				return
			}
		}
		secrets := newIdempotencyKeySecrets(pepper, scope, r.Method, routeId, key)
		fingerprint := secrets.fingerprint(r, routeId, policy.FingerprintHeaders, body)
		recordKey := secrets.recordKey(fingerprint, policy.FingerprintInRecordKey)
		claim, outcome, answer := beginIdempotentRequest(r.Context(), policy, routeId, settings, options, secrets, recordKey, fingerprint)
		// every run under the key gives a provider the same key, recorded or
		// not, so a provider deduplicates what the record could not
		providerCtx := context.WithValue(r.Context(), idempotencyProviderKey{}, secrets.providerKey(recordKey))
		if claim != nil {
			providerCtx = context.WithValue(providerCtx, idempotencyClaimContextKey{}, claim)
		}
		providerRequest := r.WithContext(providerCtx)
		switch outcome {
		case idempotencyUnrecorded:
			if claim == nil {
				handler(w, providerRequest)
				return
			}
			// a claim whose reply was lost: run, then record under it
		case idempotencyUnavailable:
			writeIdempotencyRefusal(w, http.StatusServiceUnavailable, IdempotencyErrorCodeUnavailable, "Temporarily unavailable. Retry shortly with the same idempotency key.", settings.RetryAfter)
			return
		case idempotencyInProgress:
			writeIdempotencyRefusal(w, http.StatusConflict, IdempotencyErrorCodeInProgress, "A request with this idempotency key is in progress. Retry shortly with the same key.", settings.RetryAfter)
			return
		case idempotencyOutcomeUnknown:
			writeIdempotencyRefusal(w, http.StatusConflict, IdempotencyErrorCodeOutcomeUnknown, idempotencyOutcomeUnknownMessage, 0)
			return
		case idempotencyKeyReused:
			writeIdempotencyRefusal(w, http.StatusUnprocessableEntity, IdempotencyErrorCodeKeyReused, "This idempotency key was used for a different request.", 0)
			return
		case idempotencyReplay:
			if credentialed {
				// the answer goes only to a credential that is still valid
				clientSession, err := session.NewClientSessionFromRequest(r)
				if err != nil {
					writeHttpError(w, UnexpectedErrorMessage, http.StatusInternalServerError)
					return
				}
				err = clientSession.Auth(r)
				clientSession.Cancel()
				if err != nil {
					RaiseHttpError(authenticationHttpError(err), w)
					return
				}
			}
			if !answer.retained {
				writeIdempotencyRefusal(w, http.StatusConflict, IdempotencyErrorCodeNotRetained, "The request with this idempotency key ran, and its answer was too large to keep.", 0)
				return
			}
			// the record keeps no Content-Length (idempotencyAnswerHeader):
			// the replay declares the length of the body it sends, which a
			// RecordedBody may have changed from the first answer's
			for name, values := range answer.header {
				w.Header()[name] = values
			}
			w.Header().Set(IdempotentReplayedHeader, "true")
			WriteResponse(w, answer.status, answer.body)
			return
		}

		// claimed: run, then record a final answer or give the claim back
		recorder := &idempotencyRecorder{writer: w, maxBody: settings.MaxAnswerBodyByteCount}
		claim.responseHeader = w.Header()
		completed := false
		defer func() {
			if !completed {
				// a panic: the router answers it, and a repeat runs again
				claim.release(r.Context())
			}
		}()
		handler(recorder, providerRequest)
		completed = true
		if claim.outcomeUnknown.Load() {
			// the handler cannot tell whether its effect committed: the claim
			// stays, as a holder's that ended without an answer
			idempotencyCount(policy.Store, routeId, "outcome_unknown")
			return
		}
		if recorder.status == 0 {
			// a handler that wrote nothing is answered 200 by net/http
			recorder.status = http.StatusOK
		}
		if !idempotencyAnswerFinal(recorder.status) {
			claim.release(r.Context())
			return
		}
		finalAnswer := &idempotencyAnswer{
			status:   recorder.status,
			header:   idempotencyAnswerHeader(recorder.Header()),
			retained: !recorder.overflow,
		}
		if finalAnswer.retained {
			finalAnswer.body = recorder.body.Bytes()
			if policy.RecordedBody != nil {
				finalAnswer.body = policy.RecordedBody(finalAnswer.body)
			}
		}
		claim.record(r.Context(), finalAnswer)
	}
}

// Records the final answer of the keyed request ctx serves in tx, the
// handler's own transaction, by comparing and setting the request's claim:
// the answer commits with the handler's effect, or neither does. For a
// Postgres route whose policy sets RecordsInTransaction; the gate's own
// record after the handler then finds the answer in place. The answer is
// status and body as the route answers them, as JSON. False when the claim no
// longer holds the key, because the request outlived ClaimTimeout and another
// copy took the key over: the handler must roll tx back and fail the request
// (a 5xx), and the copy that holds the key answers its repeats. True, with
// nothing written, for a request that holds no Postgres claim: a request
// without a key, or one that runs without a record.
func IdempotencyRecordInTx(ctx context.Context, tx server.PgTx, status int, body []byte) bool {
	claim, ok := ctx.Value(idempotencyClaimContextKey{}).(*idempotencyClaim)
	if !ok || claim.claimValue == nil {
		return true
	}
	if claim.store.runsUnrecorded() {
		// not Postgres: there is no transaction to record in
		return true
	}
	header := idempotencyAnswerHeader(claim.responseHeader)
	header.Set("Content-Type", "application/json")
	answer := &idempotencyAnswer{
		status:   status,
		header:   header,
		body:     body,
		retained: len(body) <= claim.settings.MaxAnswerBodyByteCount,
	}
	if !answer.retained {
		answer.body = nil
	}
	value := claim.secrets.answerValue(claim.recordKey, claim.fingerprint, answer)
	if !pgIdempotencyRecordInTx(ctx, tx, claim.recordKey, claim.claimValue, value, claim.settings.recordTimeoutFor(status)) {
		return false
	}
	claim.recordedInTx.Store(&value)
	return true
}

// Reports whether the answer IdempotencyRecordInTx last wrote for the keyed
// request ctx serves committed, for a handler whose transaction's COMMIT
// result was lost (the connection dropped during COMMIT, or its reply timed
// out), so that the transaction may or may not have committed. The record is
// read on a connection of its own, detached from the request's end and
// bounded by StoreTimeout, under a row lock: a transaction that wrote the
// record and still commits is waited for, so the read sees what it left.
// Committed when the record holds that answer, which commits only with the
// handler's effect; the request's claim (the transaction rolled back), or
// another copy's value (the claim was taken over), is not committed. recorded
// is false when the request wrote no answer in a transaction: no key, or no
// Postgres claim. An error when the record could not be read: the outcome is
// unknown, and the handler answers IdempotencyOutcomeUnknown.
func IdempotencyAnswerCommitted(ctx context.Context) (committed bool, recorded bool, err error) {
	claim, ok := ctx.Value(idempotencyClaimContextKey{}).(*idempotencyClaim)
	if !ok {
		return false, false, nil
	}
	written := claim.recordedInTx.Load()
	if written == nil {
		return false, false, nil
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claim.settings.StoreTimeout)
	defer cancel()
	value, err := pgIdempotencyReadSettled(storeCtx, claim.recordKey)
	if err != nil {
		return false, true, err
	}
	return bytes.Equal(value, *written), true, nil
}

// What a request gets whose handler cannot tell whether its effect committed:
// its transaction's COMMIT result was lost, and what it wrote could not be
// read (IdempotencyAnswerCommitted). The record's own 409
// idempotency_outcome_unknown, as a repeat of a Postgres claim whose holder
// ended without an answer gets it: the URnetwork clients end the operation as
// failed with its outcome unknown, and a user who tries again starts a new
// operation under a new key. The keyed request's claim stays, as that
// holder's does, and is counted outcome_unknown: a repeat is answered in
// progress until ClaimTimeout ends, and then as the record answers a claim
// whose holder ended (on a route that records in its transaction, the
// committed answer, or a takeover when nothing committed). A request without
// a key gets the same refusal, without the key in its message. The handler
// returns the error, and RaiseHttpError answers it.
func IdempotencyOutcomeUnknown(ctx context.Context) error {
	claim, ok := ctx.Value(idempotencyClaimContextKey{}).(*idempotencyClaim)
	if !ok {
		return &idempotencyOutcomeUnknownError{message: idempotencyUnkeyedOutcomeUnknownMessage}
	}
	claim.outcomeUnknown.Store(true)
	return &idempotencyOutcomeUnknownError{message: idempotencyOutcomeUnknownMessage}
}

// The message of the record's outcome unknown answer.
const idempotencyOutcomeUnknownMessage = "A request with this idempotency key ended without an answer, and may have completed. Check before trying again with a new key."

// The message of the same answer to a request without a key
// (IdempotencyOutcomeUnknown).
const idempotencyUnkeyedOutcomeUnknownMessage = "The request ended without an answer, and may have completed. Check before trying again."

// IdempotencyOutcomeUnknown's error: "409 message" for RaiseHttpError, which
// answers it with the JSON body writeIdempotencyRefusal writes.
type idempotencyOutcomeUnknownError struct {
	message string
}

func (self *idempotencyOutcomeUnknownError) Error() string {
	return fmt.Sprintf("%d %s", http.StatusConflict, self.message)
}

// The refusal's JSON body (RaiseHttpError): its fields in
// writeIdempotencyRefusal's order.
func (self *idempotencyOutcomeUnknownError) HttpErrorResultBody() any {
	return &struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}{
		Error: self.message,
		Code:  IdempotencyErrorCodeOutcomeUnknown,
	}
}
