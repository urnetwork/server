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
// because the network started another. The origins the releases before this
// one kept, as a set and as a sorted set, are still read until they expire,
// and an add removes the sorted set's members past their expiry.
func TestStripeCardOriginMembersExpireOnTheirOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := stripeCardHoldRedisStore{}
		key := stripeCardOriginNetworkKey(server.NewId())
		retention := 48 * time.Hour
		defer server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, stripeCardOriginFieldsRedisKey(key), stripeCardOriginMembersRedisKey(key), stripeCardOriginRedisKey(key))
		})

		if err := store.addOrigin(ctx, key, []string{"address:recent"}, retention); err != nil {
			t.Fatal(err)
		}
		// addresses the release before kept in its sorted set, one past its
		// expiry and one not
		server.Redis(ctx, func(r server.RedisClient) {
			now := server.NowUtc()
			server.Raise(r.ZAdd(ctx, stripeCardOriginMembersRedisKey(key),
				redis.Z{Score: float64(now.Add(-time.Minute).UnixMilli()), Member: "address:expired"},
				redis.Z{Score: float64(now.Add(time.Hour).UnixMilli()), Member: "address:scored"},
			).Err())
			server.Raise(r.PExpire(ctx, stripeCardOriginMembersRedisKey(key), retention).Err())
		})
		members, err := store.origin(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(members, "address:recent") || !slices.Contains(members, "address:scored") || slices.Contains(members, "address:expired") {
			t.Fatalf("members = %v, want the recent and scored addresses only", members)
		}

		// another purchase start of the network removes the expired address
		// of the sorted set, and each field expires a retention after its add
		if err := store.addOrigin(ctx, key, []string{"address:next"}, retention); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			if err := r.ZScore(ctx, stripeCardOriginMembersRedisKey(key), "address:expired").Err(); err != redis.Nil {
				t.Fatalf("the expired address is still kept: %v", err)
			}
			ttls, err := r.HPTTL(ctx, stripeCardOriginFieldsRedisKey(key), "address:recent", "address:next").Result()
			server.Raise(err)
			for i, ttl := range ttls {
				if ttl <= 0 || retention.Milliseconds() < ttl {
					t.Fatalf("field %d expires in %d ms, want within %s", i, ttl, retention)
				}
			}
			if ttl := r.PTTL(ctx, stripeCardOriginFieldsRedisKey(key)).Val(); ttl <= 0 || retention < ttl {
				t.Fatalf("the origin expires in %s, want within %s", ttl, retention)
			}
		})

		// an origin a release before 2026-12-10 recorded
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.SAdd(ctx, stripeCardOriginRedisKey(key), "address:legacy").Err())
			server.Raise(r.PExpire(ctx, stripeCardOriginRedisKey(key), retention).Err())
		})
		members, err = store.origin(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		for _, member := range []string{"address:recent", "address:next", "address:scored", "address:legacy"} {
			if !slices.Contains(members, member) {
				t.Fatalf("members = %v, want %s among them", members, member)
			}
		}
	})
}

// The threat model says a card purchase origin is gone 48 hours after its
// last write. A member was kept in a sorted set that expired with its newest
// member, so one added just before another stayed in Redis until the next
// add or the set's own expiry, up to about 96 hours: reads skipped it, Redis
// still held it. Each member is now a field that expires on its own (owner
// decision 43, 2026-12-12: "Tighten to 48 h"). With a retention of seconds:
// the first member is gone from every key of its origin once its retention
// has passed, though a second was added within it, and the origin is gone
// with its last member.
func TestStripeCardOriginMemberIsGoneARetentionAfterItsLastAdd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := stripeCardHoldRedisStore{}
		key := stripeCardOriginNetworkKey(server.NewId())
		retention := 3 * time.Second
		keys := []string{stripeCardOriginFieldsRedisKey(key), stripeCardOriginMembersRedisKey(key), stripeCardOriginRedisKey(key)}
		defer server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, keys...)
		})
		// whether Redis holds the member under any key of the origin, whatever
		// a read would skip
		held := func(member string) bool {
			found := false
			server.Redis(ctx, func(r server.RedisClient) {
				for _, key := range keys {
					switch r.Type(ctx, key).Val() {
					case "hash":
						found = found || r.HExists(ctx, key, member).Val()
					case "zset":
						found = found || r.ZScore(ctx, key, member).Err() == nil
					case "set":
						found = found || r.SIsMember(ctx, key, member).Val()
					}
				}
			})
			return found
		}

		start := time.Now()
		if err := store.addOrigin(ctx, key, []string{"address:first"}, retention); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(start.Add(2 * time.Second)))
		if err := store.addOrigin(ctx, key, []string{"address:second"}, retention); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(start.Add(retention + 500*time.Millisecond)))
		if held("address:first") {
			t.Fatal("the first member is still in Redis past its retention, kept by the second's add")
		}
		members, err := store.origin(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(members, []string{"address:second"}) {
			t.Fatalf("members = %v, want the second only", members)
		}
		time.Sleep(time.Until(start.Add(2*time.Second + retention + 500*time.Millisecond)))
		if held("address:second") {
			t.Fatal("the second member is still in Redis past its retention")
		}
		server.Redis(ctx, func(r server.RedisClient) {
			if count := r.Exists(ctx, keys...).Val(); count != 0 {
				t.Fatalf("%d keys of the origin outlive its last member", count)
			}
		})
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
