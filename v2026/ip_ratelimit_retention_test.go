package server

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A rate limit keeps an address hash no longer than its window needs (owner,
// 2026-12-10). These pin what each counter and record keeps.

// A fixed-window counter expires at the end of the window it counts. It used
// to be given a whole window from each count, so a counter last counted near
// the end of its window lived almost two.
func TestFixedWindowCounterExpiresAtItsWindowEnd(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		duration := time.Hour
		// a minute before the end of a window
		windowStart := NowUtc().Truncate(duration)
		now := windowStart.Add(duration - time.Minute)
		baseKey := "rate_limit_window_end_test_" + NewId().String()
		windowKey, err := rateLimitWindowKey(baseKey, duration, now)
		if err != nil {
			t.Fatal(err)
		}
		defer Redis(ctx, func(r RedisClient) {
			r.Del(ctx, windowKey)
		})

		count, err := incrementRateLimitWindowAt(ctx, baseKey, duration, now)
		if err != nil || count != 1 {
			t.Fatalf("count = %d, error = %v", count, err)
		}
		Redis(ctx, func(r RedisClient) {
			ttl := r.PTTL(ctx, windowKey).Val()
			if ttl <= 0 || time.Minute < ttl {
				t.Fatalf("the counter expires in %s, want at its window's end, a minute away", ttl)
			}
		})
	})
}

// A caller's window counter (CheckRateLimitWindow, the OAuth registration
// limit) expires at the end of its window too.
func TestRateLimitWindowKeyExpiresAtItsWindowEnd(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientAddress := "203.0.113.51:40000"
		client, err := NewRateLimitClient(clientAddress)
		if err != nil {
			t.Fatal(err)
		}
		if client.Excluded() {
			t.Fatal("the test address is excluded from caller limits")
		}
		settings := RateLimitWindowSettings{
			Namespace: "retention_test_" + NewId().String(),
			Name:      "registration",
			Duration:  time.Hour,
			Limit:     10,
		}
		before := NowUtc()
		result, err := CheckRateLimitWindow(ctx, clientAddress, settings)
		if err != nil || !result.Allowed || result.Count != 1 {
			t.Fatalf("result = %+v, error = %v", result, err)
		}
		window := before.UnixMilli() / settings.Duration.Milliseconds()
		key := fmt.Sprintf("{ratelimit_%s_%s}%s_%d", settings.Namespace, client.IpHashHex(), settings.Name, window)
		windowEnd := time.UnixMilli((window + 1) * settings.Duration.Milliseconds())
		Redis(ctx, func(r RedisClient) {
			defer r.Del(ctx, key)
			ttl := r.PTTL(ctx, key).Val()
			if ttl <= 0 || windowEnd.Sub(before)+time.Second < ttl {
				t.Fatalf("the counter expires in %s, want at its window's end, %s away", ttl, windowEnd.Sub(before))
			}
		})
	})
}

// A wallet challenge attempt keeps the address hash it is counted by and no
// port.
func TestWalletChallengeAttemptKeepsNoPort(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var clientIpHash [32]byte
		clientIpHash[0] = 0xd7
		client := NewStoredRateLimitClient(clientIpHash)

		attemptId, allowed := CheckWalletChallengeIpRateLimit(ctx, client, 41000, 5*time.Minute, 5)
		if !allowed {
			t.Fatal("the first attempt was refused")
		}
		var storedHash []byte
		var storedPort int
		Tx(ctx, func(tx PgTx) {
			Raise(tx.QueryRow(
				ctx,
				`
					SELECT client_address_hash, client_address_port
					FROM wallet_auth_challenge_attempt
					WHERE wallet_auth_challenge_attempt_id = $1
				`,
				attemptId,
			).Scan(&storedHash, &storedPort))
		})
		if string(storedHash) != string(clientIpHash[:]) {
			t.Fatal("the attempt does not keep the address hash it is counted by")
		}
		if storedPort != 0 {
			t.Fatalf("the attempt keeps port %d, want none (0)", storedPort)
		}
	})
}
