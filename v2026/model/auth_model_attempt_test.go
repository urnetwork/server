package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func authAttemptRedisCardinality(t testing.TB, ctx context.Context, key string) int64 {
	t.Helper()
	var count int64
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		count, err = r.ZCard(ctx, key).Result()
		if err != nil {
			t.Fatalf("ZCARD %q: %v", key, err)
		}
	})
	return count
}

func authAttemptRedisTTL(t testing.TB, ctx context.Context, key string) time.Duration {
	t.Helper()
	var ttl time.Duration
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		ttl, err = r.PTTL(ctx, key).Result()
		if err != nil {
			t.Fatalf("PTTL %q: %v", key, err)
		}
	})
	return ttl
}

func authAttemptRedisEntries(t testing.TB, ctx context.Context, key string) []redis.Z {
	t.Helper()
	var entries []redis.Z
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		entries, err = r.ZRangeWithScores(ctx, key, 0, -1).Result()
		if err != nil {
			t.Fatalf("ZRANGE %q: %v", key, err)
		}
	})
	return entries
}

// The legacy user_auth_attempt table is dropped: the limiter counts only in
// Redis, so an attempt that wrote the table would fail rather than pass.
func authAttemptLegacyTableExists(t testing.TB, ctx context.Context) bool {
	t.Helper()
	exists := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT to_regclass('public.user_auth_attempt') IS NOT NULL`).Scan(&exists))
	})
	return exists
}

func authAttemptTestSession(ctx context.Context, address string) *session.ClientSession {
	return session.NewLocalClientSession(ctx, address, nil)
}

func redisHashTag(key string) string {
	start := strings.IndexByte(key, '{')
	end := strings.IndexByte(key, '}')
	if start < 0 || end <= start {
		return ""
	}
	return key[start+1 : end]
}

func TestUserAuthAttemptGlobalAndAddressLimitsAreCountBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sessionA := authAttemptTestSession(ctx, "203.0.113.8:41001")
		defer sessionA.Cancel()
		sessionB := authAttemptTestSession(ctx, "203.0.113.24:41002")
		defer sessionB.Cancel()
		sessionC := authAttemptTestSession(ctx, "203.0.113.40:41003")
		defer sessionC.Cancel()

		settings := userAuthAttemptSettings{
			addressLookback:      2 * time.Minute,
			addressLimit:         3,
			globalLookback:       10 * time.Minute,
			globalLimit:          5,
			lookupLookback:       time.Minute,
			lookupLimit:          20,
			lookupIpv4PrefixBits: 32,
			lookupIpv6PrefixBits: 64,
		}
		userAuth := "bounded@example.com"
		now := server.NowUtc()

		attempt := func(clientSession *session.ClientSession, offset time.Duration) (UserAuthAttemptId, bool) {
			return userAuthAttemptAt(&userAuth, clientSession, now.Add(offset), settings)
		}

		tokenA, allow := attempt(sessionA, 0)
		if !allow {
			t.Fatal("first address-A attempt was rejected")
		}
		_, allow = attempt(sessionA, time.Millisecond)
		if !allow {
			t.Fatal("second address-A attempt was rejected")
		}
		tokenB, allow := attempt(sessionB, 2*time.Millisecond)
		if !allow {
			t.Fatal("first address-B attempt was rejected")
		}
		_, allow = attempt(sessionB, 3*time.Millisecond)
		if !allow {
			t.Fatal("second address-B attempt was rejected")
		}
		tokenC, allow := attempt(sessionC, 4*time.Millisecond)
		if allow {
			t.Fatal("fifth global attempt was allowed")
		}

		// Continued rejected attempts rotate the oldest members rather than
		// growing either set beyond its threshold.
		for i := 0; i < 12; i++ {
			_, allow = attempt(sessionA, time.Duration(5+i)*time.Millisecond)
			if allow {
				t.Fatalf("attempt %d after the global threshold was allowed", i)
			}
		}

		if got := authAttemptRedisCardinality(t, ctx, tokenA.addressRedisKey); got != int64(settings.addressLimit) {
			t.Fatalf("address-A history size = %d, want %d", got, settings.addressLimit)
		}
		if got := authAttemptRedisCardinality(t, ctx, tokenB.addressRedisKey); got != 2 {
			t.Fatalf("address-B history size = %d, want 2", got)
		}
		if got := authAttemptRedisCardinality(t, ctx, tokenC.addressRedisKey); got != 1 {
			t.Fatalf("address-C history size = %d, want 1", got)
		}
		if got := authAttemptRedisCardinality(t, ctx, tokenA.globalRedisKey); got != int64(settings.globalLimit) {
			t.Fatalf("global history size = %d, want %d", got, settings.globalLimit)
		}
		if ttl := authAttemptRedisTTL(t, ctx, tokenA.addressRedisKey); ttl <= 0 || settings.addressLookback+time.Second < ttl {
			t.Fatalf("thresholded address history TTL = %v, want at most %v", ttl, settings.addressLookback)
		}
		if ttl := authAttemptRedisTTL(t, ctx, tokenA.globalRedisKey); ttl <= 0 || settings.globalLookback+time.Second < ttl {
			t.Fatalf("thresholded global history TTL = %v, want at most %v", ttl, settings.globalLookback)
		}

		// Identity-less flows retain the prior address-only behavior and are
		// independently capped at the address threshold.
		var anonymousToken UserAuthAttemptId
		for i := 0; i < settings.addressLimit; i++ {
			var anonymousAllowed bool
			anonymousToken, anonymousAllowed = userAuthAttemptAt(
				nil,
				sessionC,
				now.Add(time.Duration(30+i)*time.Millisecond),
				settings,
			)
			if anonymousAllowed != (i < settings.addressLimit-1) {
				t.Fatalf("anonymous attempt %d allow = %t, want %t", i+1, anonymousAllowed, i < settings.addressLimit-1)
			}
		}
		if anonymousToken.globalRedisKey != "" {
			t.Fatalf("anonymous attempt unexpectedly has global key %q", anonymousToken.globalRedisKey)
		}
		if got := authAttemptRedisCardinality(t, ctx, anonymousToken.addressRedisKey); got != int64(settings.addressLimit) {
			t.Fatalf("anonymous history size = %d, want %d", got, settings.addressLimit)
		}

		if authAttemptLegacyTableExists(t, ctx) {
			t.Fatal("the legacy user_auth_attempt table exists after every migration")
		}
	})
}

func TestUserAuthAttemptHistoriesAreTimeBoundedAndOrdered(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "198.51.100.8:42001")
		defer clientSession.Cancel()

		settings := userAuthAttemptSettings{
			addressLookback:      2 * time.Second,
			addressLimit:         4,
			globalLookback:       5 * time.Second,
			globalLimit:          6,
			lookupLookback:       time.Minute,
			lookupLimit:          20,
			lookupIpv4PrefixBits: 32,
			lookupIpv6PrefixBits: 64,
		}
		userAuth := "time-bounded@example.com"
		now := server.NowUtc()

		token, allow := userAuthAttemptAt(&userAuth, clientSession, now, settings)
		if !allow {
			t.Fatal("first attempt was rejected")
		}

		addressTTL := authAttemptRedisTTL(t, ctx, token.addressRedisKey)
		if addressTTL <= settings.addressLookback-time.Second || settings.addressLookback+time.Second < addressTTL {
			t.Fatalf("address history TTL = %v, want approximately %v", addressTTL, settings.addressLookback)
		}
		globalTTL := authAttemptRedisTTL(t, ctx, token.globalRedisKey)
		if globalTTL <= settings.globalLookback-time.Second || settings.globalLookback+time.Second < globalTTL {
			t.Fatalf("global history TTL = %v, want approximately %v", globalTTL, settings.globalLookback)
		}

		// Moving logical time past the address lookback prunes its old member,
		// while the longer global history still retains it.
		_, allow = userAuthAttemptAt(&userAuth, clientSession, now.Add(3*time.Second), settings)
		if !allow {
			t.Fatal("attempt after address lookback was rejected")
		}
		if got := authAttemptRedisCardinality(t, ctx, token.addressRedisKey); got != 1 {
			t.Fatalf("address history retained expired entry: size = %d, want 1", got)
		}
		if got := authAttemptRedisCardinality(t, ctx, token.globalRedisKey); got != 2 {
			t.Fatalf("global history size = %d, want 2", got)
		}
		globalEntries := authAttemptRedisEntries(t, ctx, token.globalRedisKey)
		if len(globalEntries) != 2 || globalEntries[0].Score >= globalEntries[1].Score {
			t.Fatalf("global history is not ordered by time: %+v", globalEntries)
		}

		// At eleven seconds both earlier global members have expired, so only
		// the new attempt remains. Its score is the set's absolute expiry.
		logicalNow := now.Add(11 * time.Second)
		_, allow = userAuthAttemptAt(&userAuth, clientSession, logicalNow, settings)
		if !allow {
			t.Fatal("attempt after global expiration was rejected")
		}
		globalEntries = authAttemptRedisEntries(t, ctx, token.globalRedisKey)
		if len(globalEntries) != 1 {
			t.Fatalf("global history retained expired entries: size = %d, want 1", len(globalEntries))
		}
		if globalEntries[0].Score != float64(logicalNow.Add(settings.globalLookback).UnixMilli()) {
			t.Fatalf("global score = %.0f, want expiry %d", globalEntries[0].Score, logicalNow.Add(settings.globalLookback).UnixMilli())
		}
	})
}

func TestUserAuthAttemptSuccessClearsGlobalAndCurrentAddressOnly(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sessionA := authAttemptTestSession(ctx, "192.0.2.8:43001")
		defer sessionA.Cancel()
		sessionB := authAttemptTestSession(ctx, "192.0.2.24:43002")
		defer sessionB.Cancel()

		settings := userAuthAttemptSettings{
			addressLookback:      time.Minute,
			addressLimit:         5,
			globalLookback:       5 * time.Minute,
			globalLimit:          10,
			lookupLookback:       time.Minute,
			lookupLimit:          20,
			lookupIpv4PrefixBits: 32,
			lookupIpv6PrefixBits: 64,
		}
		userAuth := "success@example.com"
		now := server.NowUtc()

		tokenA, _ := userAuthAttemptAt(&userAuth, sessionA, now, settings)
		tokenA, _ = userAuthAttemptAt(&userAuth, sessionA, now.Add(time.Millisecond), settings)
		tokenB, _ := userAuthAttemptAt(&userAuth, sessionB, now.Add(2*time.Millisecond), settings)
		tokenB, _ = userAuthAttemptAt(&userAuth, sessionB, now.Add(3*time.Millisecond), settings)

		SetUserAuthAttemptSuccess(ctx, tokenA, false)
		if got := authAttemptRedisCardinality(t, ctx, tokenA.globalRedisKey); got != 4 {
			t.Fatalf("unsuccessful update changed global history: size = %d, want 4", got)
		}

		SetUserAuthAttemptSuccess(ctx, tokenA, true)
		if got := authAttemptRedisCardinality(t, ctx, tokenA.globalRedisKey); got != 0 {
			t.Fatalf("successful auth left %d global entries", got)
		}
		if got := authAttemptRedisCardinality(t, ctx, tokenA.addressRedisKey); got != 0 {
			t.Fatalf("successful auth left %d current-address entries", got)
		}
		if got := authAttemptRedisCardinality(t, ctx, tokenB.addressRedisKey); got != 2 {
			t.Fatalf("successful auth changed other-address history: size = %d, want 2", got)
		}

		// Identity-less flows have only an address history; success resets it.
		anonymousToken, _ := userAuthAttemptAt(nil, sessionA, now, settings)
		if anonymousToken.globalRedisKey != "" {
			t.Fatalf("anonymous attempt unexpectedly has global key %q", anonymousToken.globalRedisKey)
		}
		SetUserAuthAttemptSuccess(ctx, anonymousToken, true)
		if got := authAttemptRedisCardinality(t, ctx, anonymousToken.addressRedisKey); got != 0 {
			t.Fatalf("anonymous success left %d address entries", got)
		}
	})
}

func TestUserAuthAttemptKeysArePrivateAndClusterCoLocated(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sessionA := authAttemptTestSession(ctx, "203.0.113.72:44001")
		defer sessionA.Cancel()
		sessionB := authAttemptTestSession(ctx, "203.0.113.88:44002")
		defer sessionB.Cancel()
		userA := "private-a@example.com"
		userB := "private-b@example.com"

		tokenAA, allow := UserAuthAttempt(&userA, sessionA)
		if !allow {
			t.Fatal("first user-A attempt was rejected")
		}
		tokenAB, _ := UserAuthAttempt(&userA, sessionB)
		tokenBA, _ := UserAuthAttempt(&userB, sessionA)

		for _, key := range []string{
			tokenAA.addressRedisKey,
			tokenAA.globalRedisKey,
			tokenAB.addressRedisKey,
			tokenBA.addressRedisKey,
			tokenBA.globalRedisKey,
		} {
			if strings.Contains(key, userA) || strings.Contains(key, userB) {
				t.Fatalf("Redis key exposes raw user auth: %q", key)
			}
		}

		userATag := redisHashTag(tokenAA.globalRedisKey)
		if userATag == "" || redisHashTag(tokenAA.addressRedisKey) != userATag || redisHashTag(tokenAB.addressRedisKey) != userATag {
			t.Fatalf("user-A keys are not in one Redis Cluster slot: %q, %q, %q", tokenAA.globalRedisKey, tokenAA.addressRedisKey, tokenAB.addressRedisKey)
		}
		if redisHashTag(tokenBA.globalRedisKey) == userATag {
			t.Fatal("different users share a Redis Cluster hash tag")
		}
	})
}

func TestUserAuthAttemptUpdatesAreAtomicAtThreshold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "198.51.100.40:45001")
		defer clientSession.Cancel()
		settings := userAuthAttemptSettings{
			addressLookback:      time.Minute,
			addressLimit:         8,
			globalLookback:       time.Minute,
			globalLimit:          8,
			lookupLookback:       time.Minute,
			lookupLimit:          20,
			lookupIpv4PrefixBits: 32,
			lookupIpv6PrefixBits: 64,
		}
		userAuth := "concurrent@example.com"
		now := server.NowUtc()

		const attemptCount = 32
		var allowed atomic.Int64
		var firstToken UserAuthAttemptId
		var tokenLock sync.Mutex
		var waitGroup sync.WaitGroup
		waitGroup.Add(attemptCount)
		for i := 0; i < attemptCount; i++ {
			go func() {
				defer waitGroup.Done()
				token, allow := userAuthAttemptAt(&userAuth, clientSession, now, settings)
				if allow {
					allowed.Add(1)
				}
				tokenLock.Lock()
				if firstToken.addressRedisKey == "" {
					firstToken = token
				}
				tokenLock.Unlock()
			}()
		}
		waitGroup.Wait()

		// The current attempt is included in the threshold, preserving the
		// prior limiter's behavior: attempt eight is the first rejected one.
		if got := allowed.Load(); got != int64(settings.addressLimit-1) {
			t.Fatalf("allowed concurrent attempts = %d, want %d", got, settings.addressLimit-1)
		}
		if got := authAttemptRedisCardinality(t, ctx, firstToken.addressRedisKey); got != int64(settings.addressLimit) {
			t.Fatalf("atomic address history size = %d, want %d", got, settings.addressLimit)
		}
		if got := authAttemptRedisCardinality(t, ctx, firstToken.globalRedisKey); got != int64(settings.globalLimit) {
			t.Fatalf("atomic global history size = %d, want %d", got, settings.globalLimit)
		}
	})
}

// Settings for the lookup budget tests: per-account limits that never bind in
// them, and a budget of three addresses a minute.
func lookupBudgetTestSettings() userAuthAttemptSettings {
	return userAuthAttemptSettings{
		addressLookback:      time.Minute,
		addressLimit:         10,
		globalLookback:       time.Minute,
		globalLimit:          10,
		lookupLookback:       time.Minute,
		lookupLimit:          3,
		lookupIpv4PrefixBits: 32,
		lookupIpv6PrefixBits: 64,
	}
}

// Checks that an attempt was refused by the lookup budget, with the 429, the
// Retry-After of its lookback and the wording for a limit shared at the
// caller's address.
func assertLookupBudgetRefusal(t testing.TB, token UserAuthAttemptId, allow bool, userAuth string, lookback time.Duration) {
	t.Helper()
	if allow {
		t.Fatalf("%s was allowed past the lookup budget", userAuth)
	}
	if token.lookupRefusal == nil {
		t.Fatalf("%s was refused, but not by the lookup budget", userAuth)
	}
	err := token.refusal(&userAuth)
	var rateLimit *rateLimitError
	if !errors.As(err, &rateLimit) || !strings.HasPrefix(err.Error(), "429 ") {
		t.Fatalf("refusal = %v, want a 429 rate limit error", err)
	}
	if got, want := rateLimit.RetryAfterSeconds(), int(lookback/time.Second); got != want {
		t.Fatalf("Retry-After = %d s, want %d", got, want)
	}
	if !strings.Contains(err.Error(), "shared with everyone else on it") {
		t.Fatalf("refusal %q is not worded for a limit shared at the address", err)
	}
}

// The budget counts different addresses: a repeat of one already counted
// spends nothing more, the next new address is refused, and while the ip is
// over its budget every lookup is refused. The history stays bounded however
// long the ip keeps going, another ip keeps its own budget, and the budget is
// whole again a lookback after the ip stops.
func TestUserAuthAttemptLookupBudgetCountsDifferentAddressesPerIp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "198.51.100.80:46001")
		defer clientSession.Cancel()
		otherSession := authAttemptTestSession(ctx, "198.51.100.81:46002")
		defer otherSession.Cancel()

		settings := lookupBudgetTestSettings()
		now := server.NowUtc()
		offset := time.Duration(0)
		attempt := func(clientSession *session.ClientSession, userAuth string) (UserAuthAttemptId, bool) {
			offset += time.Millisecond
			return userAuthAttemptAt(&userAuth, clientSession, now.Add(offset), settings)
		}

		for i := 0; i < 3; i += 1 {
			if _, allow := attempt(clientSession, "budget-a@example.com"); !allow {
				t.Fatalf("repeat %d of one address was refused", i+1)
			}
		}
		for _, userAuth := range []string{"budget-b@example.com", "budget-c@example.com"} {
			if _, allow := attempt(clientSession, userAuth); !allow {
				t.Fatalf("%s was refused within the budget", userAuth)
			}
		}
		token, allow := attempt(clientSession, "budget-d@example.com")
		assertLookupBudgetRefusal(t, token, allow, "budget-d@example.com", settings.lookupLookback)
		if token.addressRedisKey != "" || token.globalRedisKey != "" {
			t.Fatalf("a lookup the budget refused spent the account's histories: %+v", token)
		}

		token, allow = attempt(clientSession, "budget-a@example.com")
		assertLookupBudgetRefusal(t, token, allow, "budget-a@example.com", settings.lookupLookback)
		for i := 0; i < 12; i += 1 {
			userAuth := fmt.Sprintf("budget-more-%d@example.com", i)
			token, allow = attempt(clientSession, userAuth)
			assertLookupBudgetRefusal(t, token, allow, userAuth, settings.lookupLookback)
		}
		if got := authAttemptRedisCardinality(t, ctx, token.lookupRedisKey); got != int64(settings.lookupLimit+1) {
			t.Fatalf("lookup history size = %d, want %d", got, settings.lookupLimit+1)
		}
		if ttl := authAttemptRedisTTL(t, ctx, token.lookupRedisKey); ttl <= 0 || settings.lookupLookback+time.Second < ttl {
			t.Fatalf("lookup history TTL = %v, want at most %v", ttl, settings.lookupLookback)
		}

		if _, allow := attempt(otherSession, "budget-d@example.com"); !allow {
			t.Fatal("another ip was refused by this ip's spent budget")
		}

		offset += settings.lookupLookback
		for _, userAuth := range []string{"budget-e@example.com", "budget-f@example.com", "budget-g@example.com"} {
			if _, allow := attempt(clientSession, userAuth); !allow {
				t.Fatalf("%s was refused a lookback after the ip stopped", userAuth)
			}
		}
		token, allow = attempt(clientSession, "budget-h@example.com")
		assertLookupBudgetRefusal(t, token, allow, "budget-h@example.com", settings.lookupLookback)
	})
}

// A successful sign-in clears the account's own histories, never the ip's
// lookup history: otherwise one account's sign-in would give back the budget
// of every lookup made before it.
func TestUserAuthAttemptLookupBudgetSurvivesSuccess(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "198.51.100.90:47001")
		defer clientSession.Cancel()

		settings := lookupBudgetTestSettings()
		now := server.NowUtc()
		attempt := func(userAuth string, offset time.Duration) (UserAuthAttemptId, bool) {
			return userAuthAttemptAt(&userAuth, clientSession, now.Add(offset), settings)
		}

		var token UserAuthAttemptId
		for i := 0; i < settings.lookupLimit; i += 1 {
			var allow bool
			token, allow = attempt(fmt.Sprintf("success-%d@example.com", i), time.Duration(i)*time.Millisecond)
			if !allow {
				t.Fatalf("lookup %d was refused within the budget", i+1)
			}
		}
		SetUserAuthAttemptSuccess(ctx, token, true)
		if got := authAttemptRedisCardinality(t, ctx, token.globalRedisKey); got != 0 {
			t.Fatalf("success left %d entries in the account's global history", got)
		}
		if got := authAttemptRedisCardinality(t, ctx, token.lookupRedisKey); got != int64(settings.lookupLimit) {
			t.Fatalf("lookup history size after success = %d, want %d", got, settings.lookupLimit)
		}

		next, allow := attempt("success-next@example.com", time.Second)
		assertLookupBudgetRefusal(t, next, allow, "success-next@example.com", settings.lookupLookback)
	})
}

// An attempt with no email or phone (an SSO, wallet or seed phrase sign-in, a
// password set) names no address to look up: it neither spends the ip's
// lookup budget nor is refused by a spent one.
func TestUserAuthAttemptLookupBudgetLeavesIdentityLessAttemptsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "198.51.100.100:48001")
		defer clientSession.Cancel()

		settings := lookupBudgetTestSettings()
		now := server.NowUtc()

		var lookupRedisKey string
		for i := 0; i < settings.lookupLimit; i += 1 {
			userAuth := fmt.Sprintf("identity-less-%d@example.com", i)
			token, allow := userAuthAttemptAt(&userAuth, clientSession, now.Add(time.Duration(i)*time.Millisecond), settings)
			if !allow {
				t.Fatalf("lookup %d was refused within the budget", i+1)
			}
			lookupRedisKey = token.lookupRedisKey
		}
		userAuth := "identity-less-over@example.com"
		token, allow := userAuthAttemptAt(&userAuth, clientSession, now.Add(10*time.Millisecond), settings)
		assertLookupBudgetRefusal(t, token, allow, userAuth, settings.lookupLookback)

		for i := 0; i < settings.addressLimit-1; i += 1 {
			token, allow := userAuthAttemptAt(nil, clientSession, now.Add(time.Duration(20+i)*time.Millisecond), settings)
			if !allow {
				t.Fatalf("identity-less attempt %d was refused", i+1)
			}
			if token.lookupRedisKey != "" || token.lookupRefusal != nil {
				t.Fatalf("identity-less attempt %d touched the lookup budget: %+v", i+1, token)
			}
		}
		if got := authAttemptRedisCardinality(t, ctx, lookupRedisKey); got != int64(settings.lookupLimit+1) {
			t.Fatalf("lookup history size = %d, want %d", got, settings.lookupLimit+1)
		}
	})
}

// The production limits: UserAuthAttempt lets one ip name 20 different
// addresses in 5 minutes, counting IPv4 addresses one by one and IPv6 by /64,
// and refuses the 21st with a 429 that asks for those 5 minutes.
func TestUserAuthAttemptDefaultLookupBudgetIsTwentyAddressesInFiveMinutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "192.0.2.90:49001")
		defer clientSession.Cancel()

		settings := defaultUserAuthAttemptSettings()
		if settings.lookupLimit != 20 || settings.lookupLookback != 5*time.Minute ||
			settings.lookupIpv4PrefixBits != 32 || settings.lookupIpv6PrefixBits != 64 {
			t.Fatalf("default lookup budget = %d per %v by /%d and /%d, want 20 per 5m0s by /32 and /64",
				settings.lookupLimit, settings.lookupLookback, settings.lookupIpv4PrefixBits, settings.lookupIpv6PrefixBits)
		}

		for i := 1; i <= 20; i += 1 {
			userAuth := fmt.Sprintf("default-budget-%d@example.com", i)
			if _, allow := UserAuthAttempt(&userAuth, clientSession); !allow {
				t.Fatalf("default budget refused address %d", i)
			}
		}
		userAuth := "default-budget-21@example.com"
		token, allow := UserAuthAttempt(&userAuth, clientSession)
		assertLookupBudgetRefusal(t, token, allow, userAuth, 5*time.Minute)
		if err := token.refusal(&userAuth); !strings.Contains(err.Error(), "try again in 5 minutes") {
			t.Fatalf("refusal %q does not ask for 5 minutes", err)
		}
	})
}

// The lookup history keeps no raw address: its key names the ip by a keyed
// hash, and its members are the accounts' keyed hashes, the hash tag the
// account's own histories use.
func TestUserAuthAttemptLookupHistoryIsPrivate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "203.0.113.90:50001")
		defer clientSession.Cancel()

		userAuth := "private-lookup@example.com"
		token, allow := UserAuthAttempt(&userAuth, clientSession)
		if !allow {
			t.Fatal("the first lookup was refused")
		}
		if token.lookupRedisKey == "" || strings.Contains(token.lookupRedisKey, "203.0.113.90") || strings.Contains(token.lookupRedisKey, userAuth) {
			t.Fatalf("lookup history key %q is missing or exposes the caller", token.lookupRedisKey)
		}
		entries := authAttemptRedisEntries(t, ctx, token.lookupRedisKey)
		if len(entries) != 1 {
			t.Fatalf("lookup history holds %d entries, want 1", len(entries))
		}
		member, _ := entries[0].Member.(string)
		if member == "" || strings.Contains(member, userAuth) || member != redisHashTag(token.globalRedisKey) {
			t.Fatalf("lookup history member %q is not the account's keyed hash %q", member, redisHashTag(token.globalRedisKey))
		}
	})
}

// A deferred session keeps only its subnet bucket's hash, so it is counted by
// that bucket, in a key of its own: the bucket's first address, whose own hash
// is the same value, keeps its own budget.
func TestUserAuthAttemptDeferredSessionSpendsItsBucketLookupBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bucketHash, err := server.ClientIpHash("203.0.113.100")
		if err != nil {
			t.Fatal(err)
		}
		deferredSession := session.NewLocalClientSessionWithAddressHash(ctx, bucketHash, 0, nil)
		defer deferredSession.Cancel()
		firstAddressSession := authAttemptTestSession(ctx, "203.0.113.96:51001")
		defer firstAddressSession.Cancel()

		settings := lookupBudgetTestSettings()
		now := server.NowUtc()
		var token UserAuthAttemptId
		for i := 0; i < settings.lookupLimit; i += 1 {
			userAuth := fmt.Sprintf("deferred-%d@example.com", i)
			var allow bool
			token, allow = userAuthAttemptAt(&userAuth, deferredSession, now.Add(time.Duration(i)*time.Millisecond), settings)
			if !allow {
				t.Fatalf("deferred lookup %d was refused within the budget", i+1)
			}
		}
		if !strings.HasSuffix(token.lookupRedisKey, ".bucket") {
			t.Fatalf("deferred lookup history key %q is not its bucket's", token.lookupRedisKey)
		}
		userAuth := "deferred-over@example.com"
		over, allow := userAuthAttemptAt(&userAuth, deferredSession, now.Add(10*time.Millisecond), settings)
		assertLookupBudgetRefusal(t, over, allow, userAuth, settings.lookupLookback)

		for i := 0; i < settings.lookupLimit; i += 1 {
			userAuth := fmt.Sprintf("first-address-%d@example.com", i)
			own, allow := userAuthAttemptAt(&userAuth, firstAddressSession, now.Add(time.Duration(20+i)*time.Millisecond), settings)
			if !allow {
				t.Fatalf("the bucket's first address was refused at lookup %d by the deferred session's budget", i+1)
			}
			if own.lookupRedisKey == token.lookupRedisKey {
				t.Fatalf("the first address shares the deferred session's lookup history %q", own.lookupRedisKey)
			}
		}
	})
}
