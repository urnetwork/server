package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A rate limit keeps an address hash no longer than its window needs (owner,
// 2026-12-10). These pin what the controllers' rate limit records keep.

// A card purchase origin's members each expire a retention after they were
// last added: an address that started one purchase for a network is not kept
// because the network started another. The origins a release before this one
// kept as a set are still read until they expire.
func TestStripeCardOriginMembersExpireOnTheirOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := stripeCardHoldRedisStore{}
		key := stripeCardOriginNetworkKey(server.NewId())
		retention := 48 * time.Hour
		defer server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, stripeCardOriginMembersRedisKey(key), stripeCardOriginRedisKey(key))
		})

		if err := store.addOrigin(ctx, key, []string{"address:recent"}, retention); err != nil {
			t.Fatal(err)
		}
		// an address added more than a retention ago, as Redis keeps it
		server.Redis(ctx, func(r server.RedisClient) {
			expired := server.NowUtc().Add(-time.Minute).UnixMilli()
			server.Raise(r.ZAdd(ctx, stripeCardOriginMembersRedisKey(key), redis.Z{Score: float64(expired), Member: "address:expired"}).Err())
		})
		members, err := store.origin(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(members, "address:recent") || slices.Contains(members, "address:expired") {
			t.Fatalf("members = %v, want the recent address only", members)
		}

		// another purchase start of the network removes the expired address
		// and keeps the key no longer than its newest member
		if err := store.addOrigin(ctx, key, []string{"address:next"}, retention); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			if err := r.ZScore(ctx, stripeCardOriginMembersRedisKey(key), "address:expired").Err(); err != redis.Nil {
				t.Fatalf("the expired address is still kept: %v", err)
			}
			score, err := r.ZScore(ctx, stripeCardOriginMembersRedisKey(key), "address:recent").Result()
			server.Raise(err)
			if expires := time.UnixMilli(int64(score)); server.NowUtc().Add(retention).Before(expires) {
				t.Fatalf("the recent address expires at %s, past a retention from now", expires)
			}
			if ttl := r.PTTL(ctx, stripeCardOriginMembersRedisKey(key)).Val(); ttl <= 0 || retention < ttl {
				t.Fatalf("the origin expires in %s, want within %s", ttl, retention)
			}
		})

		// an origin a release before this one recorded
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.SAdd(ctx, stripeCardOriginRedisKey(key), "address:legacy").Err())
			server.Raise(r.PExpire(ctx, stripeCardOriginRedisKey(key), retention).Err())
		})
		members, err = store.origin(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		for _, member := range []string{"address:recent", "address:next", "address:legacy"} {
			if !slices.Contains(members, member) {
				t.Fatalf("members = %v, want %s among them", members, member)
			}
		}
	})
}

// The address budgets are counted over no longer window than the one their
// attempts are kept for (model.AccountActionAddressWindow).
func TestAddressBudgetWindowsFitTheirRetention(t *testing.T) {
	extender := DefaultExtenderActivateSettings()
	for _, ipVersion := range []int{4, 6} {
		_, addressAction, _ := extenderActivateRateLimitActions(ipVersion)
		for _, action := range []string{addressAction, extenderActivateProvenAddressRateLimitAction(ipVersion)} {
			window, ok := model.AccountActionAddressWindow(action)
			if !ok {
				t.Fatalf("%s is not kept as an address budget", action)
			}
			if window < extender.RateLimitWindow {
				t.Fatalf("%s is counted over %s but kept %s", action, extender.RateLimitWindow, window)
			}
		}
	}
	stripe := defaultStripePurchaseStartSettings()
	for action, budgetWindow := range map[string]time.Duration{
		model.AccountActionStripeTrialStartAddress:    stripe.TrialWindow,
		model.AccountActionStripePurchaseStartAddress: stripe.AddressWindow,
	} {
		window, ok := model.AccountActionAddressWindow(action)
		if !ok {
			t.Fatalf("%s is not kept as an address budget", action)
		}
		if window < budgetWindow {
			t.Fatalf("%s is counted over %s but kept %s", action, budgetWindow, window)
		}
	}
}
