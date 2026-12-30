// Shared caller-ip rate limiting and infrastructure exclusions.
package server

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"
)

const rateLimitExcludeSubnetsEnv = "WARP_LIMIT_EXCLUDE_SUBNETS"

var defaultRateLimitExcludePrefixes = sync.OnceValue(loadRateLimitExcludePrefixes)

// Describes the normalized identity used by every caller-ip limiter.
//
// Construction parses the source address, checks the deployment exclusions,
// and computes the privacy-preserving address hash only for callers that will
// actually be counted. Methods in this file check excluded before invoking
// their storage operation, so infrastructure traffic never consumes a budget.
type RateLimitClient struct {
	clientAddr      netip.Addr
	clientIpHash    [32]byte
	clientIpHashHex string
	excluded        bool
}

// Defines one fixed, non-overlapping Redis rate window.
type RateLimitWindowSettings struct {
	Namespace string
	Name      string
	Duration  time.Duration
	Limit     int64
}

// Reports the decision and counter value for one caller.
type RateLimitResult struct {
	Allowed  bool
	Excluded bool
	Count    int64
}

// Configures a sliding caller-address history and an optional global identity
// history. Exclusions remove only the address history.
type IpRateLimitAttemptSettings struct {
	KeyPrefix string
	// names the global history in place of KeyPrefix when set, so that attempts
	// whose address histories are apart can share one global history
	GlobalKeyPrefix string
	AddressLookback time.Duration
	AddressLimit    int
	GlobalLookback  time.Duration
	GlobalLimit     int
}

// Identifies the histories changed by an attempt without retaining raw caller
// or account identifiers.
type IpRateLimitAttemptId struct {
	AddressRedisKey string
	GlobalRedisKey  string
}

// Configures a sliding history of the distinct identities one caller looks
// up, such as the emails and phones an unauthenticated route reads an account
// by (CheckIpRateLimitLookup).
//
// It differs from IpRateLimitAttemptSettings in two ways. It counts by the
// caller's own network at the prefix lengths below, not by the subnet bucket
// of ClientIpHashForAddr. And it counts each identity once per window: a
// repeat of an identity already counted refreshes it and spends nothing more,
// so a caller's budget is the number of different identities it may look up.
type IpRateLimitLookupSettings struct {
	KeyPrefix string
	// How long an identity stays counted after the caller last looked it up.
	// At least a millisecond.
	Lookback time.Duration
	// The distinct identities one caller may look up within Lookback. A
	// lookup of one more is refused, and so is every lookup while the window
	// holds more than this. Positive.
	Limit int
	// The network one caller is counted by, as a prefix length in bits, 1 to
	// 32 and 1 to 128: 32 counts each IPv4 address on its own, 64 each IPv6
	// /64.
	Ipv4PrefixBits int
	Ipv6PrefixBits int
}

// Configures a sliding history of the distinct identities looked up under one
// key that the caller owns and names (CheckRateLimitLookup), such as the
// addresses one account names. It counts as IpRateLimitLookupSettings does,
// each identity once per window, but by its key rather than by a caller's
// network.
type RateLimitLookupSettings struct {
	// How long an identity stays counted after it was last looked up. At
	// least a millisecond.
	Lookback time.Duration
	// The distinct identities the key may look up within Lookback. A lookup
	// of one more is refused, and so is every lookup while the window holds
	// more than this. Positive.
	Limit int
}

// Reports the database state of a seedphrase account-creation check.
type NetworkCreateIpRateLimitResult struct {
	Count             int
	RetryAfterSeconds int
	// the attempt the check recorded; zero when it recorded none (an excluded
	// caller, or one over the limit)
	AttemptId Id
}

// Configures Connect's burst and concurrent-connection budgets. Both count by
// the caller's network (ClientIpHashForAddr). An address over either is refused
// at once, with the wait until its budget frees (ConnectionRateLimitError).
type ConnectionRateLimitSettings struct {
	// The new connections a network may open in one fixed window of
	// BurstDuration, the windows counted from the Unix epoch in whole seconds.
	// A refusal of the burst asks its client to wait until its window ends,
	// when the network's burst is whole again. At least one second.
	BurstDuration        time.Duration
	BurstConnectionCount int

	// Concurrent connections allowed for one network and handler.
	MaxTotalConnectionCount int

	// Whether an address is a known extender's: one of our own directory that
	// our probes reached lately, never one the client claims. It is asked once
	// for each admission and must not wait. Nil knows none.
	KnownExtender func(addr netip.Addr) bool
	// How many times BurstConnectionCount and MaxTotalConnectionCount a
	// network's known extenders are allowed (ExtenderLimitFanOut, the
	// function). The connections from the known extenders of one network are
	// counted together, apart from the network's others: neither spends the
	// other's budget, and a network that runs many extenders still has one
	// ceiling. At most one leaves extenders at the ordinary limits, in the
	// ordinary counters.
	ExtenderLimitFanOut int

	// The wait a refusal of the total asks for: TotalConnectionRetryAfter and a
	// draw uniform in [0, TotalConnectionRetryAfterJitter). A slot frees when
	// one of the network's connections to the handler ends, which no counter
	// tells, so the draw spreads the clients behind one address that the
	// total refused together. 5 s and 25 s are the wait a client takes after
	// the front's QUIC connection cap (connect transport_retry_after.go), so
	// H1 and H3 refusals of the total pace alike. Non-positive jitter draws
	// nothing.
	TotalConnectionRetryAfter       time.Duration
	TotalConnectionRetryAfterJitter time.Duration
	// The concurrent counter's expiry, re-armed at each admission. The release
	// of its last connection deletes the counter, so the expiry only ends a
	// counter whose connections outlived it without a new admission, or one a
	// connect process left when it ended without releasing.
	TotalExpiration time.Duration

	// How long an admission waits for its counters. One whose store fails or
	// takes longer is admitted uncounted (ConnectionRateLimit.OpenErr). Well
	// within the 5 s a client waits for its auth answer. Non-positive waits for
	// as long as the store does.
	StoreTimeout time.Duration
}

// Owns the counters for one Connect admission attempt.
type ConnectionRateLimit struct {
	ctx       context.Context
	client    *RateLimitClient
	handlerId Id
	settings  *ConnectionRateLimitSettings
	// the client's address is a known extender's, counted and limited as one
	extender bool
	// set by Admit when it admits uncounted
	openErr error
	// set by Admit when it admits a known extender's connection past the
	// ordinary limits
	aboveOrdinaryLimit bool
}

// The counters' store answered within no StoreTimeout.
var ErrConnectionRateLimitStoreTimeout = errors.New("the connection rate limit store timed out")

// One admission's charge of the counters, or why there is none.
type connectionRateLimitCharge struct {
	burstCount int64
	totalCount int64
	err        error
	// what the Redis wrapper raised, for the admission's own goroutine
	raised any
}

type rateLimitWindowCounter func(
	ctx context.Context,
	key string,
	// the time left in the key's window: the key expires then
	ttl time.Duration,
) (int64, error)

// Atomically records one sliding-window attempt. Key position is conditional:
// excluded callers omit the address key but still use the global key when the
// route supplied an identity scope.
var ipRateLimitAttemptScript = redis.NewScript(`
local has_address = tonumber(ARGV[1])
local has_global = tonumber(ARGV[2])
local now_ms = tonumber(ARGV[3])
local address_expiry_ms = tonumber(ARGV[4])
local global_expiry_ms = tonumber(ARGV[5])
local member = ARGV[6]
local address_limit = tonumber(ARGV[7])
local global_limit = tonumber(ARGV[8])
local address_ttl_ms = tonumber(ARGV[9])
local global_ttl_ms = tonumber(ARGV[10])

local key_index = 1
local address_count = 0
if has_address == 1 then
    local address_key = KEYS[key_index]
    key_index = key_index + 1
    redis.call('ZREMRANGEBYSCORE', address_key, '-inf', now_ms)
    redis.call('ZADD', address_key, address_expiry_ms, member)
    address_count = redis.call('ZCARD', address_key)
    if address_limit < address_count then
        redis.call('ZREMRANGEBYRANK', address_key, 0, address_count - address_limit - 1)
        address_count = address_limit
    end
    redis.call('PEXPIRE', address_key, address_ttl_ms)
end

local global_count = 0
if has_global == 1 then
    local global_key = KEYS[key_index]
    redis.call('ZREMRANGEBYSCORE', global_key, '-inf', now_ms)
    redis.call('ZADD', global_key, global_expiry_ms, member)
    global_count = redis.call('ZCARD', global_key)
    if global_limit < global_count then
        redis.call('ZREMRANGEBYRANK', global_key, 0, global_count - global_limit - 1)
        global_count = global_limit
    end
    redis.call('PEXPIRE', global_key, global_ttl_ms)
end

if (has_address == 0 or address_count < address_limit) and (has_global == 0 or global_count < global_limit) then
    return 1
end
return 0
`)

// Releases one connection from its address's concurrent counter
// ({connect_<hash>}total_<handler>, or {connect_extender_<hash>}total_<handler>
// for a known extender's) and returns the count left. The release of
// the last connection deletes the counter, so the address hash in its name is
// kept only while the address has a connection counted (owner, 2026-12-10).
// A decrement can recreate an expired counter: one that falls to zero or below
// is deleted, and a counter otherwise without an expiry gets ARGV[1] ms,
// without extending a live counter's expiry.
var connectionTotalReleaseScript = redis.NewScript(`
local count = redis.call('DECR', KEYS[1])
if count <= 0 then
    redis.call('DEL', KEYS[1])
elseif redis.call('PTTL', KEYS[1]) == -1 then
    redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return count
`)

// Removes histories after a successful authenticated operation.
var ipRateLimitAttemptSuccessScript = redis.NewScript(`
for _, key in ipairs(KEYS) do
    redis.call('DEL', key)
end
return 1
`)

// Returns the production Connect admission limits.
func DefaultConnectionRateLimitSettings() *ConnectionRateLimitSettings {
	return &ConnectionRateLimitSettings{
		BurstDuration:                   60 * time.Second,
		BurstConnectionCount:            200,
		MaxTotalConnectionCount:         200,
		TotalConnectionRetryAfter:       5 * time.Second,
		TotalConnectionRetryAfterJitter: 25 * time.Second,
		ExtenderLimitFanOut:             DefaultExtenderLimitFanOut,
		// the counter is deleted at the release of its last connection; this
		// bounds one a connect process left when it ended without releasing
		// (owner, 2026-12-10: the hash in its name is kept no longer than its
		// connections need; it was 7 days)
		TotalExpiration: 24 * time.Hour,
		StoreTimeout:    2 * time.Second,
	}
}

// Parses the semicolon-separated deployment setting without consulting global
// process state. Keeping parsing separate makes both address families and bad
// configuration deterministic to test.
func parseRateLimitExcludePrefixes(value string) ([]netip.Prefix, error) {
	prefixes := []netip.Prefix{}
	for _, subnet := range strings.Split(value, ";") {
		subnet = strings.TrimSpace(subnet)
		if subnet == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(subnet)
		if err != nil {
			return nil, fmt.Errorf("invalid rate-limit exclusion %q: %w", subnet, err)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

// Loads exclusions once because Warp supplies them as immutable process
// configuration. Invalid infrastructure configuration fails process startup.
func loadRateLimitExcludePrefixes() []netip.Prefix {
	prefixes, err := parseRateLimitExcludePrefixes(os.Getenv(rateLimitExcludeSubnetsEnv))
	if err != nil {
		panic(err)
	}
	glog.Infof("[ratelimit]found exclude prefixes=%s\n", prefixes)
	return prefixes
}

// Returns a copy of the configured exclusions for diagnostics and tests.
func RateLimitExcludePrefixes() []netip.Prefix {
	return append([]netip.Prefix{}, defaultRateLimitExcludePrefixes()...)
}

// Reports whether an address belongs to infrastructure excluded from caller
// rate limits. IPv4-mapped IPv6 is normalized before matching.
func IsRateLimitExcluded(addr netip.Addr) bool {
	return isRateLimitExcluded(addr, defaultRateLimitExcludePrefixes())
}

// Reports membership against an explicit exclusion set without loading
// process configuration or computing the caller's keyed address hash.
func isRateLimitExcluded(addr netip.Addr, prefixes []netip.Prefix) bool {
	addr = addr.Unmap()
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// Classifies one client address using the process-wide exclusion setting.
func NewRateLimitClient(clientAddress string) (*RateLimitClient, error) {
	return newRateLimitClient(clientAddress, defaultRateLimitExcludePrefixes())
}

// Classifies a raw ip when no source port is available.
func NewRateLimitClientIp(clientIp string) (*RateLimitClient, error) {
	return newRateLimitClientIp(clientIp, defaultRateLimitExcludePrefixes())
}

// Reconstructs non-excluded ownership from a persisted privacy-preserving
// hash. Exclusion cannot be inferred after the raw address has been discarded.
func NewStoredRateLimitClient(clientIpHash [32]byte) *RateLimitClient {
	return &RateLimitClient{
		clientIpHash:    clientIpHash,
		clientIpHashHex: hex.EncodeToString(clientIpHash[:]),
	}
}

// Classifies one client address against an explicit prefix set.
func newRateLimitClient(
	clientAddress string,
	excludePrefixes []netip.Prefix,
) (*RateLimitClient, error) {
	clientIp, _, err := SplitClientAddress(clientAddress)
	if err != nil {
		return nil, err
	}
	return newRateLimitClientIp(clientIp, excludePrefixes)
}

func newRateLimitClientIp(
	clientIp string,
	excludePrefixes []netip.Prefix,
) (*RateLimitClient, error) {
	clientAddr, err := netip.ParseAddr(clientIp)
	if err != nil {
		return nil, err
	}
	clientAddr = clientAddr.Unmap()
	if isRateLimitExcluded(clientAddr, excludePrefixes) {
		return &RateLimitClient{
			clientAddr: clientAddr,
			excluded:   true,
		}, nil
	}

	clientIpHash := ClientIpHashForAddr(clientAddr)
	return &RateLimitClient{
		clientAddr:      clientAddr,
		clientIpHash:    clientIpHash,
		clientIpHashHex: hex.EncodeToString(clientIpHash[:]),
	}, nil
}

// Reports whether this caller bypasses all caller-ip limits.
func (self *RateLimitClient) Excluded() bool {
	return self.excluded
}

// Returns the normalized source address for attribution and diagnostics.
func (self *RateLimitClient) Addr() netip.Addr {
	return self.clientAddr
}

// Returns the privacy-preserving subnet hash used for counter ownership.
func (self *RateLimitClient) IpHash() [32]byte {
	return self.clientIpHash
}

// Returns the encoded subnet hash used in Redis keys and safe logs.
func (self *RateLimitClient) IpHashHex() string {
	return self.clientIpHashHex
}

// Builds cluster-safe keys for one address and optional global identity.
func IpRateLimitAttemptRedisKeys(
	keyPrefix string,
	globalHashTag string,
	clientIpHashHex string,
) (addressRedisKey string, globalRedisKey string) {
	if globalHashTag == "" {
		addressRedisKey = fmt.Sprintf(
			"%s{address_%s}.address",
			keyPrefix,
			clientIpHashHex,
		)
		return
	}

	addressRedisKey = fmt.Sprintf(
		"%s{%s}.address.%s",
		keyPrefix,
		globalHashTag,
		clientIpHashHex,
	)
	globalRedisKey = fmt.Sprintf(
		"%s{%s}.global",
		keyPrefix,
		globalHashTag,
	)
	return
}

// Records one attempt after applying the canonical infrastructure exclusion.
// A success may later clear the returned histories with
// ClearIpRateLimitAttempt.
func CheckIpRateLimitAttempt(
	ctx context.Context,
	client *RateLimitClient,
	globalHashTag string,
	now time.Time,
	settings IpRateLimitAttemptSettings,
) (attemptId IpRateLimitAttemptId, allowed bool, returnErr error) {
	if settings.KeyPrefix == "" || settings.AddressLookback < time.Millisecond ||
		settings.AddressLimit <= 0 || settings.GlobalLookback < time.Millisecond ||
		settings.GlobalLimit <= 0 {
		return attemptId, false, fmt.Errorf("invalid ip rate-limit attempt settings")
	}

	addressRedisKey, globalRedisKey := IpRateLimitAttemptRedisKeys(
		settings.KeyPrefix,
		globalHashTag,
		client.clientIpHashHex,
	)
	if settings.GlobalKeyPrefix != "" {
		_, globalRedisKey = IpRateLimitAttemptRedisKeys(
			settings.GlobalKeyPrefix,
			globalHashTag,
			client.clientIpHashHex,
		)
	}
	if client.excluded {
		addressRedisKey = ""
	}
	attemptId = IpRateLimitAttemptId{
		AddressRedisKey: addressRedisKey,
		GlobalRedisKey:  globalRedisKey,
	}

	hasAddress := 0
	keys := []string{}
	if addressRedisKey != "" {
		hasAddress = 1
		keys = append(keys, addressRedisKey)
	}
	hasGlobal := 0
	if globalRedisKey != "" {
		hasGlobal = 1
		keys = append(keys, globalRedisKey)
	}
	if len(keys) == 0 {
		return attemptId, true, nil
	}

	var allowedInt int64
	Redis(ctx, func(r RedisClient) {
		allowedInt, returnErr = ipRateLimitAttemptScript.Run(
			ctx,
			r,
			keys,
			hasAddress,
			hasGlobal,
			now.UnixMilli(),
			now.Add(settings.AddressLookback).UnixMilli(),
			now.Add(settings.GlobalLookback).UnixMilli(),
			NewId().String(),
			settings.AddressLimit,
			settings.GlobalLimit,
			settings.AddressLookback.Milliseconds(),
			settings.GlobalLookback.Milliseconds(),
		).Int64()
	})
	return attemptId, allowedInt == 1, returnErr
}

// Clears histories owned by a successful attempt. Empty ids are no-ops.
func ClearIpRateLimitAttempt(
	ctx context.Context,
	attemptId IpRateLimitAttemptId,
) error {
	keys := []string{}
	if attemptId.AddressRedisKey != "" {
		keys = append(keys, attemptId.AddressRedisKey)
	}
	if attemptId.GlobalRedisKey != "" {
		keys = append(keys, attemptId.GlobalRedisKey)
	}
	if len(keys) == 0 {
		return nil
	}
	var returnErr error
	Redis(ctx, func(r RedisClient) {
		_, returnErr = ipRateLimitAttemptSuccessScript.Run(ctx, r, keys).Result()
	})
	return returnErr
}

// The key of this caller's lookup history (CheckIpRateLimitLookup): its own
// network at the settings' prefix lengths. A caller known only by a stored
// subnet hash (a deferred session) is counted by that bucket, in a key of its
// own, since a bucket's hash is also the hash of its first address alone.
func (self *RateLimitClient) lookupRedisKey(settings IpRateLimitLookupSettings) string {
	if !self.clientAddr.IsValid() {
		return fmt.Sprintf("%s{lookup_%s}.bucket", settings.KeyPrefix, self.clientIpHashHex)
	}
	ipHash := ClientIpHashForAddrPrefix(self.clientAddr, settings.Ipv4PrefixBits, settings.Ipv6PrefixBits)
	return fmt.Sprintf("%s{lookup_%s}.ip", settings.KeyPrefix, hex.EncodeToString(ipHash[:]))
}

// Records one caller's lookup of an identity, after the canonical
// infrastructure exclusion, and reports whether it is within the caller's
// budget (IpRateLimitLookupSettings).
//
// identity must be a stable keyed hash of what was looked up, never the raw
// value: it is the history's member, and a repeat of it is how the history
// knows a lookup it has already counted. A refused lookup is recorded too, so
// a caller that keeps going stays refused until it stops for a lookback.
// Nothing clears the history early. The returned key names the history; it is
// empty for an excluded caller, which is not counted.
func CheckIpRateLimitLookup(
	ctx context.Context,
	client *RateLimitClient,
	identity string,
	now time.Time,
	settings IpRateLimitLookupSettings,
) (redisKey string, allowed bool, returnErr error) {
	if settings.KeyPrefix == "" || settings.Lookback < time.Millisecond || settings.Limit <= 0 ||
		settings.Ipv4PrefixBits <= 0 || 32 < settings.Ipv4PrefixBits ||
		settings.Ipv6PrefixBits <= 0 || 128 < settings.Ipv6PrefixBits {
		return "", false, fmt.Errorf("invalid ip rate-limit lookup settings")
	}
	if identity == "" {
		return "", false, fmt.Errorf("an ip rate-limit lookup needs an identity")
	}
	if client.excluded {
		return "", true, nil
	}
	redisKey = client.lookupRedisKey(settings)
	allowed, returnErr = runRateLimitLookup(ctx, redisKey, identity, now, settings.Lookback, settings.Limit)
	return redisKey, allowed, returnErr
}

// Records one lookup of an identity in the history at redisKey, a key the
// caller owns and names, and reports whether it is within the history's budget
// (RateLimitLookupSettings). It is the history CheckIpRateLimitLookup keeps
// for a caller's network, kept for another owner, such as an account: the
// identity must be a stable keyed hash, never the raw value; a repeat of an
// identity already counted spends nothing more; a refused lookup is recorded
// too; and nothing clears the history early. The key names no address, so no
// exclusion applies.
func CheckRateLimitLookup(
	ctx context.Context,
	redisKey string,
	identity string,
	now time.Time,
	settings RateLimitLookupSettings,
) (allowed bool, returnErr error) {
	if redisKey == "" || settings.Lookback < time.Millisecond || settings.Limit <= 0 {
		return false, fmt.Errorf("invalid rate-limit lookup settings")
	}
	if identity == "" {
		return false, fmt.Errorf("a rate-limit lookup needs an identity")
	}
	return runRateLimitLookup(ctx, redisKey, identity, now, settings.Lookback, settings.Limit)
}

// The lookup history of CheckIpRateLimitLookup and CheckRateLimitLookup, after
// their checks of the settings.
func runRateLimitLookup(
	ctx context.Context,
	redisKey string,
	identity string,
	now time.Time,
	lookback time.Duration,
	limit int,
) (allowed bool, returnErr error) {
	var allowedInt int64
	Redis(ctx, func(r RedisClient) {
		// the attempt script's address history alone, with the identity as
		// the member, so a repeat replaces its own entry. The script refuses
		// the entry that brings a history to its limit, so it is given one
		// past the budget: the budget's own identities pass, the next is
		// refused, and the history never holds more than one past it.
		allowedInt, returnErr = ipRateLimitAttemptScript.Run(
			ctx,
			r,
			[]string{redisKey},
			1,
			0,
			now.UnixMilli(),
			now.Add(lookback).UnixMilli(),
			0,
			identity,
			limit+1,
			0,
			lookback.Milliseconds(),
			0,
		).Int64()
	})
	return allowedInt == 1, returnErr
}

// Increments one caller-owned Redis counter unless its subnet is excluded.
// The caller owns the stable key name and threshold; this function owns the
// exclusion-before-storage invariant and bounded ttl.
func IncrementIpRateLimit(
	ctx context.Context,
	client *RateLimitClient,
	key string,
	duration time.Duration,
) (int64, error) {
	if client.excluded {
		return 0, nil
	}
	return IncrementRateLimitWindow(ctx, key, duration)
}

// The attempts of the window of $2 seconds, and the seconds until few enough are
// left for one more under the limit $3: until the oldest leaves, or, for a caller
// whose limit was higher before (a known extender's), until as many as are over
// it have. create_time stores UTC without a zone. Keep the window boundary and
// retry duration in that same clock, regardless of the PostgreSQL session
// timezone.
const networkCreateIpRateLimitWindowSQL = `
				SELECT
					COUNT(*),
					COALESCE(
						CEIL(EXTRACT(EPOCH FROM (
							(array_agg(create_time ORDER BY create_time))[GREATEST(COUNT(*) - $3::int + 1, 1)::int] +
								INTERVAL '1 seconds' * $2 - (now() AT TIME ZONE 'UTC')
						)))::bigint,
						0
					)
				FROM network_create_attempt
				WHERE
					client_address_hash = $1 AND
					(now() AT TIME ZONE 'UTC') - INTERVAL '1 seconds' * $2 <= create_time
			`

// Atomically checks and records a seedphrase account creation. PostgreSQL owns
// the rolling-window history; excluded callers return before opening it. The
// checks of one address bucket take turns, each counting the attempt the one
// before it recorded: two sign-ups sent together, such as two copies of one
// request, used to count the window before either recorded, and both passed a
// window with room for one.
func CheckNetworkCreateIpRateLimit(
	ctx context.Context,
	client *RateLimitClient,
	limit int,
	window time.Duration,
) (result NetworkCreateIpRateLimitResult) {
	if client.excluded {
		return
	}
	if limit <= 0 || window < time.Second {
		panic("invalid network-create ip rate-limit settings")
	}

	Tx(ctx, func(tx PgTx) {
		// a rerun of the transaction starts over: only the committed run's
		// insert is the recorded attempt
		result = NetworkCreateIpRateLimitResult{}
		// the bucket's lock, held to the commit. Read committed: a check that
		// waited for it counts what the check before it recorded, which a
		// repeatable read snapshot, taken before the wait, would miss.
		RaisePgResult(tx.Exec(
			ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"network-create-attempt/v1:"+client.clientIpHashHex,
		))
		queryResult, err := tx.Query(
			ctx,
			networkCreateIpRateLimitWindowSQL,
			client.clientIpHash[:],
			int(window/time.Second),
			limit,
		)
		WithPgResult(queryResult, err, func() {
			if queryResult.Next() {
				Raise(queryResult.Scan(&result.Count, &result.RetryAfterSeconds))
			}
		})
		if limit <= result.Count {
			return
		}
		attemptId := NewId()
		RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_create_attempt
				(network_create_attempt_id, client_address_hash, create_time)
				VALUES ($1, $2, $3)
			`,
			attemptId,
			client.clientIpHash[:],
			NowUtc(),
		))
		result.AttemptId = attemptId
	}, TxReadCommitted)
	return
}

// Removes one recorded seedphrase account-creation attempt: an attempt this
// check admitted that a later budget refused, so that the refusal does not
// spend the caller's address budget. A zero id is a no-op.
func RemoveNetworkCreateIpRateLimitAttempt(ctx context.Context, attemptId Id) {
	if attemptId == (Id{}) {
		return
	}
	Tx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network_create_attempt
				WHERE network_create_attempt_id = $1
			`,
			attemptId,
		))
	})
}

// Atomically records and checks a wallet-challenge source-address history.
// Excluded callers receive a zero attempt id and never open PostgreSQL.
//
// Scope, stated precisely because it is easy to over-read: this bounds FAILED
// issuance attempts per client address, matching what a login limiter does
// (`success = false` below, set from the domain outcome by
// controller.AuthWalletChallenge). It does NOT bound successful issuance, so a
// caller sending well-formed requests is limited only by the generic api
// limits and the hourly reaper on wallet_auth_challenge. Adding an issuance
// cap here is a deliberate policy change -- it needs its own much higher
// threshold, since NAT'd clients share one address hash.
func CheckWalletChallengeIpRateLimit(
	ctx context.Context,
	client *RateLimitClient,
	clientPort int,
	lookback time.Duration,
	failedLimit int,
) (attemptId Id, allowed bool) {
	if client.excluded {
		return Id{}, true
	}
	if clientPort < 0 || 65535 < clientPort || lookback < time.Second || failedLimit <= 0 {
		panic("invalid wallet-challenge ip rate-limit settings")
	}

	Tx(ctx, func(tx PgTx) {
		attemptId = NewId()
		// The port is not kept (owner, 2026-12-10: a rate limit keeps no more
		// of an address than it counts by): the column, NOT NULL in the
		// schema, is written 0. It must never be part of the count key either:
		// every request arrives on a fresh ephemeral port, so keying on it gave
		// each attempt its own bucket and no limit ever engaged. Key on the
		// address hash alone, as CheckNetworkCreateIpRateLimit and
		// CheckIpRateLimitAttempt do. An attempt is removed once past the
		// lookback (model.RemoveExpiredWalletAuthChallengeAttempts).
		RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO wallet_auth_challenge_attempt
				(wallet_auth_challenge_attempt_id, client_address_hash, client_address_port, success)
				VALUES ($1, $2, 0, $3)
			`,
			attemptId,
			client.clientIpHash[:],
			false,
		))

		failedCount := 0
		queryResult, err := tx.Query(
			ctx,
			`
				SELECT COUNT(*)
				FROM (
					SELECT 1
					FROM wallet_auth_challenge_attempt
					WHERE
						client_address_hash = $1 AND
						now() - INTERVAL '1 seconds' * $2 <= attempt_time AND
						success = false
					ORDER BY attempt_time DESC
					LIMIT $3
				) attempts
			`,
			client.clientIpHash[:],
			lookback/time.Second,
			failedLimit,
		)
		WithPgResult(queryResult, err, func() {
			if queryResult.Next() {
				Raise(queryResult.Scan(&failedCount))
			}
		})
		allowed = failedCount < failedLimit
	})
	return
}

// Marks a wallet-challenge attempt successful. A zero id represents an
// excluded no-op and returns before opening PostgreSQL.
func SetWalletChallengeIpRateLimitSuccess(
	ctx context.Context,
	attemptId Id,
	success bool,
) {
	if attemptId == (Id{}) {
		return
	}
	Tx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE wallet_auth_challenge_attempt
				SET success = $1
				WHERE wallet_auth_challenge_attempt_id = $2
			`,
			success,
			attemptId,
		))
	})
}

// Creates Connect admission state with production settings.
func NewConnectionRateLimitWithDefaults(
	ctx context.Context,
	clientAddress string,
	handlerId Id,
) (*ConnectionRateLimit, error) {
	return NewConnectionRateLimit(
		ctx,
		clientAddress,
		handlerId,
		DefaultConnectionRateLimitSettings(),
	)
}

// Creates Connect admission state through the canonical caller classifier.
func NewConnectionRateLimit(
	ctx context.Context,
	clientAddress string,
	handlerId Id,
	settings *ConnectionRateLimitSettings,
) (*ConnectionRateLimit, error) {
	client, err := NewRateLimitClient(clientAddress)
	if err != nil {
		return nil, err
	}
	return newConnectionRateLimit(ctx, client, handlerId, settings), nil
}

func newConnectionRateLimit(
	ctx context.Context,
	client *RateLimitClient,
	handlerId Id,
	settings *ConnectionRateLimitSettings,
) *ConnectionRateLimit {
	return &ConnectionRateLimit{
		ctx:       ctx,
		client:    client,
		handlerId: handlerId,
		settings:  settings,
		extender: !client.excluded &&
			1 < settings.ExtenderLimitFanOut &&
			settings.KnownExtender != nil &&
			settings.KnownExtender(client.clientAddr),
	}
}

// Whether the connection is from a known extender's address, and so counted
// and limited as an extender's (ConnectionRateLimitSettings.KnownExtender).
func (self *ConnectionRateLimit) Extender() bool {
	return self.extender
}

// Whether Admit admitted the connection only because it is a known extender's:
// one that the ordinary limits, on the extenders' own counts, would have
// refused.
func (self *ConnectionRateLimit) AboveOrdinaryLimit() bool {
	return self.aboveOrdinaryLimit
}

// The limits a Connect admission refuses for, as their metric label values.
const (
	// the network's new connections in its burst window
	ConnectionRateLimitBurst = "burst"
	// the network's concurrent connections to the handler
	ConnectionRateLimitTotal = "total"
)

// The refusal of an address over one of its connection limits. Its caller
// answers at once and tells its client the wait: a connection kept waiting
// outlasts what its client gives a dial, ends unanswered, and comes back as
// the next connection of its network.
type ConnectionRateLimitError struct {
	// the limit, in words
	Message string
	// ConnectionRateLimitBurst or ConnectionRateLimitTotal, the total when
	// both refuse
	Limit string
	// how long until the refused budget frees, as far as the counters tell:
	// the end of the burst window, or the total's wait
	// (ConnectionRateLimitSettings.TotalConnectionRetryAfter), and the later
	// of the two when both refuse
	RetryAfter time.Duration
}

// Names the limit.
func (self *ConnectionRateLimitError) Error() string {
	return self.Message
}

// Why Admit admitted its connection uncounted, or nil when it counted it: the
// store failed, or did not answer within StoreTimeout.
func (self *ConnectionRateLimit) OpenErr() error {
	return self.openErr
}

// Records one Connect admission and returns its mandatory disconnect callback.
// An address over a limit is refused at once, with a ConnectionRateLimitError
// that carries the wait until its budget frees, for the caller to tell its
// client. Excluded infrastructure returns before touching Redis.
//
// Only an admitted connection keeps its charge. Its disconnect gives back its
// place in the total, and its place in the burst stays spent: the burst counts
// the connections a network opened in its window. A connection that was not
// admitted, refused over a limit or ended before its charge was decided, gives
// back both, so the dial its client makes next is the only one counted.
// Charged anyway, a refusal of the total spent the burst the network's next
// admission needed, and a connection its client could not complete in time
// counted twice.
//
// A store that fails, or takes longer than StoreTimeout, admits the connection
// uncounted: an address's connections are still bound by the front's own caps,
// which need no store, and an outage of the store would otherwise refuse every
// new connection whose counters it holds. Only a count past a limit refuses.
func (self *ConnectionRateLimit) Admit() (err error, disconnect func()) {
	disconnect = func() {}
	if self.client.excluded {
		return
	}
	// a connection that already ended charges nothing
	if err = self.ctx.Err(); err != nil {
		return
	}

	burstLimit := int64(self.settings.BurstConnectionCount)
	totalLimit := int64(self.settings.MaxTotalConnectionCount)
	counterTag := "connect"
	if self.extender {
		burstLimit *= int64(self.settings.ExtenderLimitFanOut)
		totalLimit *= int64(self.settings.ExtenderLimitFanOut)
		counterTag = "connect_extender"
	}

	// Both counters for one caller share a Redis hash tag so the transaction
	// stays in one cluster slot while different callers distribute normally.
	now := NowUtc()
	windowSeconds := max(int64(self.settings.BurstDuration/time.Second), 1)
	window := now.Unix() / windowSeconds
	burstKey := fmt.Sprintf(
		"{%s_%s}burst_%d",
		counterTag,
		self.client.clientIpHashHex,
		window,
	)
	totalKey := fmt.Sprintf(
		"{%s_%s}total_%s",
		counterTag,
		self.client.clientIpHashHex,
		self.handlerId,
	)
	// a network the burst refuses is whole again when its window ends
	burstWindowEnd := time.Unix((window+1)*windowSeconds, 0)
	// the burst counter expires at the end of the window it counts (owner,
	// 2026-12-10: a counter keeps the hash in its name no longer than its
	// window); it was kept a whole window past its last admission
	burstTtl := max(burstWindowEnd.Sub(now), time.Millisecond)

	// Gives back a charge's place in the total, and with burst its place in the
	// burst as well.
	uncharge := func(burst bool) {
		// Cleanup must survive cancellation of the connection.
		cleanupCtx := context.Background()
		var cleanupErr error
		var totalCount int64
		Redis(cleanupCtx, func(r RedisClient) {
			totalCount, cleanupErr = connectionTotalReleaseScript.Run(
				cleanupCtx,
				r,
				[]string{totalKey},
				self.settings.TotalExpiration.Milliseconds(),
			).Int64()
			if cleanupErr != nil || !burst {
				return
			}
			_, cleanupErr = r.Pipelined(cleanupCtx, func(pipe redis.Pipeliner) error {
				pipe.Decr(cleanupCtx, burstKey)
				// A decrement can recreate an expired key. Keep that repair
				// bounded, to the end of the window the counter counts, without
				// extending a live counter's expiry.
				pipe.ExpireNX(cleanupCtx, burstKey, burstTtl)
				return nil
			})
		})
		// the connect limit lines name no caller: not its address, and not the
		// address hash its counters are keyed by, which is reversible over the
		// ipv4 address space (owner 2026-12-01: no logs, full stop)
		if cleanupErr != nil {
			glog.Errorf(
				"[ratelimit][connect]total could not decrement err = %s\n",
				cleanupErr,
			)
		} else if glog.V(1) {
			glog.Infof(
				"[ratelimit][connect]total -1 @%d (burst %t)\n",
				totalCount,
				burst,
			)
		}
	}
	// the end of an admitted connection
	release := func() {
		uncharge(false)
	}
	// a connection that was not admitted
	refund := func() {
		uncharge(true)
	}

	charged := make(chan connectionRateLimitCharge, 1)
	go func() {
		charge := connectionRateLimitCharge{}
		defer func() {
			charge.raised = recover()
			charged <- charge
		}()
		self.charge(burstKey, burstTtl, totalKey, &charge)
	}()
	// what the store charges once nothing waits for it is given back when it has
	unchargeLate := func(uncharge func()) {
		go HandleError(func() {
			if charge := <-charged; charge.raised == nil && charge.err == nil {
				uncharge()
			}
		})
	}
	var storeTimeout <-chan time.Time
	if 0 < self.settings.StoreTimeout {
		storeTimeout = time.After(self.settings.StoreTimeout)
	}
	var charge connectionRateLimitCharge
	select {
	case charge = <-charged:
	case <-storeTimeout:
		// admitted uncounted: the burst keeps the place its late charge takes,
		// and the total, which no disconnect releases, is given back
		unchargeLate(release)
		self.openErr = ErrConnectionRateLimitStoreTimeout
		return
	case <-self.ctx.Done():
		unchargeLate(refund)
		err = self.ctx.Err()
		return
	}
	if err = self.ctx.Err(); err != nil {
		// its store's failure is the end of its context
		if charge.raised == nil && charge.err == nil {
			disconnect = refund
		}
		return
	}
	if charge.raised != nil {
		panic(charge.raised)
	}
	if charge.err != nil {
		self.openErr = charge.err
		return
	}
	burstCount := charge.burstCount
	totalCount := charge.totalCount

	if glog.V(1) {
		glog.Infof(
			"[ratelimit][connect]total +1 @%d\n",
			totalCount,
		)
	}
	totalOver := totalLimit < totalCount
	burstOver := burstLimit < burstCount
	if !totalOver && !burstOver {
		self.aboveOrdinaryLimit = int64(self.settings.MaxTotalConnectionCount) < totalCount ||
			int64(self.settings.BurstConnectionCount) < burstCount
		disconnect = release
		return
	}

	disconnect = refund
	limitErr := &ConnectionRateLimitError{}
	if burstOver {
		limitErr.Message = "Burst connection count exceeded."
		limitErr.Limit = ConnectionRateLimitBurst
		limitErr.RetryAfter = burstWindowEnd.Sub(now)
	}
	if totalOver {
		retryAfter := self.settings.TotalConnectionRetryAfter
		if 0 < self.settings.TotalConnectionRetryAfterJitter {
			retryAfter += rand.N(self.settings.TotalConnectionRetryAfterJitter)
		}
		limitErr.Message = "Total connection count exceeded."
		limitErr.Limit = ConnectionRateLimitTotal
		limitErr.RetryAfter = max(limitErr.RetryAfter, retryAfter)
	}
	if glog.V(1) {
		glog.Infof(
			"[ratelimit][connect]%s limit @%d total @%d burst (retry after %.2fs)\n",
			limitErr.Limit,
			totalCount,
			burstCount,
			limitErr.RetryAfter.Seconds(),
		)
	}
	err = limitErr
	return
}

// Charges both counters for one connection.
func (self *ConnectionRateLimit) charge(burstKey string, burstTtl time.Duration, totalKey string, charge *connectionRateLimitCharge) {
	Redis(self.ctx, func(r RedisClient) {
		var burstCmd *redis.IntCmd
		var totalCmd *redis.IntCmd
		_, pipelineErr := r.TxPipelined(self.ctx, func(pipe redis.Pipeliner) error {
			burstCmd = pipe.Incr(self.ctx, burstKey)
			pipe.PExpire(self.ctx, burstKey, burstTtl)

			totalCmd = pipe.Incr(self.ctx, totalKey)
			pipe.Expire(self.ctx, totalKey, self.settings.TotalExpiration)
			return nil
		})
		if pipelineErr != nil {
			charge.err = pipelineErr
			return
		}
		charge.burstCount, charge.err = burstCmd.Result()
		if charge.err != nil {
			return
		}
		charge.totalCount, charge.err = totalCmd.Result()
	})
}

// Records and checks one caller against a fixed Redis window.
func CheckRateLimitWindow(
	ctx context.Context,
	clientAddress string,
	settings RateLimitWindowSettings,
) (RateLimitResult, error) {
	client, err := NewRateLimitClient(clientAddress)
	if err != nil {
		return RateLimitResult{}, err
	}
	return checkRateLimitWindow(ctx, client, settings, incrementRateLimitCounter)
}

// Applies the exclusion before invoking the supplied counter. The callback is
// injectable so the no-storage guarantee is deterministic to test.
func checkRateLimitWindow(
	ctx context.Context,
	client *RateLimitClient,
	settings RateLimitWindowSettings,
	counter rateLimitWindowCounter,
) (RateLimitResult, error) {
	if settings.Namespace == "" || settings.Name == "" {
		return RateLimitResult{}, fmt.Errorf("rate-limit namespace and name are required")
	}
	if settings.Duration < time.Millisecond {
		return RateLimitResult{}, fmt.Errorf("rate-limit duration must be at least one millisecond")
	}
	if settings.Limit <= 0 {
		return RateLimitResult{}, fmt.Errorf("rate-limit count must be positive")
	}
	if client.excluded {
		return RateLimitResult{
			Allowed:  true,
			Excluded: true,
		}, nil
	}

	now := NowUtc()
	window := now.UnixMilli() / settings.Duration.Milliseconds()
	key := fmt.Sprintf(
		"{ratelimit_%s_%s}%s_%d",
		settings.Namespace,
		client.clientIpHashHex,
		settings.Name,
		window,
	)
	// the counter is given the time left in its window as its ttl
	count, err := counter(ctx, key, rateLimitWindowRemaining(settings.Duration, now))
	if err != nil {
		return RateLimitResult{}, err
	}
	return RateLimitResult{
		Allowed: count <= settings.Limit,
		Count:   count,
	}, nil
}

// rateLimitWindowKey assigns one Redis key to one epoch-aligned fixed window.
// The window number is part of the key; merely refreshing a counter's TTL
// would instead turn a "per window" cap into a lifetime cap for any caller
// that remains active more frequently than duration.
func rateLimitWindowKey(key string, duration time.Duration, now time.Time) (string, error) {
	if key == "" || duration < time.Millisecond {
		return "", fmt.Errorf("invalid rate-limit counter settings")
	}
	windowMillis := duration.Milliseconds()
	return fmt.Sprintf("%s_%d", key, now.UnixMilli()/windowMillis), nil
}

// IncrementRateLimitWindow atomically increments the current epoch-aligned
// fixed-window counter. The window's key expires at the window's end (owner,
// 2026-12-10: a counter keeps the hash in its name no longer than its window);
// it used to be given a whole window from each count, so a counter last
// counted near the end of its window lived almost two.
func IncrementRateLimitWindow(ctx context.Context, key string, duration time.Duration) (int64, error) {
	return incrementRateLimitWindowAt(ctx, key, duration, NowUtc())
}

func incrementRateLimitWindowAt(
	ctx context.Context,
	key string,
	duration time.Duration,
	now time.Time,
) (count int64, returnErr error) {
	windowKey, err := rateLimitWindowKey(key, duration, now)
	if err != nil {
		return 0, err
	}
	return incrementRateLimitCounter(ctx, windowKey, rateLimitWindowRemaining(duration, now))
}

// The time from now to the end of the epoch-aligned fixed window of length
// duration that now falls in, at least a millisecond.
func rateLimitWindowRemaining(duration time.Duration, now time.Time) time.Duration {
	windowMillis := duration.Milliseconds()
	windowEnd := time.UnixMilli((now.UnixMilli()/windowMillis + 1) * windowMillis)
	return max(windowEnd.Sub(now), time.Millisecond)
}

// IncrementRateLimitWindowToEnd is IncrementRateLimitWindow with the
// window's end set as a time (PEXPIREAT) rather than as the time left in it.
// The lag limits keep no counter past its window (lag.dev/PLAN.md A6).
func IncrementRateLimitWindowToEnd(ctx context.Context, key string, duration time.Duration) (int64, error) {
	return incrementRateLimitWindowToEndAt(ctx, key, duration, NowUtc())
}

func incrementRateLimitWindowToEndAt(
	ctx context.Context,
	key string,
	duration time.Duration,
	now time.Time,
) (count int64, returnErr error) {
	windowKey, err := rateLimitWindowKey(key, duration, now)
	if err != nil {
		return 0, err
	}
	windowMillis := duration.Milliseconds()
	windowEnd := time.UnixMilli((now.UnixMilli()/windowMillis + 1) * windowMillis)
	Redis(ctx, func(r RedisClient) {
		var countCmd *redis.IntCmd
		_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			countCmd = pipe.Incr(ctx, windowKey)
			pipe.PExpireAt(ctx, windowKey, windowEnd)
			return nil
		})
		if err != nil {
			returnErr = err
			return
		}
		count, returnErr = countCmd.Result()
	})
	return
}

// incrementRateLimitCounter owns only the atomic Redis increment and cleanup
// TTL. Its callers must supply an already window-qualified physical key, and
// the time left in that window as its ttl.
func incrementRateLimitCounter(
	ctx context.Context,
	key string,
	ttl time.Duration,
) (count int64, returnErr error) {
	Redis(ctx, func(r RedisClient) {
		var countCmd *redis.IntCmd
		_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			countCmd = pipe.Incr(ctx, key)
			pipe.PExpire(ctx, key, ttl)
			return nil
		})
		if err != nil {
			returnErr = err
			return
		}
		count, returnErr = countCmd.Result()
	})
	return
}
