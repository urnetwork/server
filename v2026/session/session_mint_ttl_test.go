package session

// Mints keep a network's shared session keys alive past the retention of every
// session they register, and refresh the keys' expiry only when it falls short
// of that retention.

import (
	"context"
	"fmt"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server/v2026"
)

// Main 12-15 (CPUOPT20 connect 5): a mint refreshed the network's twelve shared
// keys whenever its retention passed their expiry, and the retention moves with
// each renewal's token, so nearly every mint wrote PEXPIREATs. Each refresh of
// the event id key was a keyspace expire event that reached every connect
// process, which discards it: 7.7k a second once sessions were on. Renewals
// within the headroom of the last refresh now write no ttl and publish nothing
// on the shared keys; a renewal past it refreshes them once more. After every
// mint each shared key still lives past the mint's retention.
func TestSessionMintMovesTheSharedKeysExpiryOncePerHeadroom(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		// no schema: pin the cap, so the mint reads no network's allowance
		defer Testing_SetSessionCapPolicy(defaultSessionCapPolicy())()
		ctx := t.Context()
		server.Testing_EnableKeyspaceNotifications(ctx)
		settings := defaultSessionMintSettings()
		networkId := server.NewId()
		start := server.NowUtc()
		credential := sessionFixtureCredential(networkId, start)

		// a renewal of the same session at start plus offset, with a token
		// that expires 30 days after it
		mint := func(offset time.Duration) time.Time {
			at := start.Add(offset)
			credential.ExpiresAt = gojwt.NewNumericDate(at.Add(30 * 24 * time.Hour))
			registration, err := RegisterNetworkSession(ctx, credential, "password", nil, false, at)
			if err != nil {
				t.Fatal(err)
			}
			return time.UnixMilli(registration.RetainUntil)
		}
		// the live set, the retained set, the revision and the sign-in index
		requireAlive := func(what string, retainUntil time.Time) map[string]time.Time {
			keyExpireTimes := sessionSharedKeyExpireTimes(t, ctx, networkId)
			if len(keyExpireTimes) != 5 {
				t.Fatalf("after %s %d shared keys have a ttl, want 5", what, len(keyExpireTimes))
			}
			for key, expireTime := range keyExpireTimes {
				if expireTime.Before(retainUntil) {
					t.Errorf("after %s %s expires at %s, before the retention %s", what, key, expireTime, retainUntil)
				}
				if retainUntil.Add(settings.retentionHeadroom).Before(expireTime) {
					t.Errorf("after %s %s expires at %s, past the retention %s and its headroom", what, key, expireTime, retainUntil)
				}
			}
			return keyExpireTimes
		}

		first := requireAlive("the first mint", mint(0))

		// every event of the network's keys: a plain subscription, without
		// the key-event transport's filter
		var pubsub server.RedisPubSub
		server.Redis(ctx, func(r server.RedisClient) {
			pubsub = r.PSubscribe(ctx, fmt.Sprintf("__keyspace@%d__:{ns_%s}*", server.RedisDb(), networkId))
		})
		defer pubsub.Close()
		if _, err := pubsub.Receive(ctx); err != nil {
			t.Fatal(err)
		}
		messages := pubsub.Channel()

		for _, offset := range []time.Duration{time.Minute, 30 * time.Minute, 59 * time.Minute} {
			what := fmt.Sprintf("the renewal at +%s", offset)
			for key, expireTime := range requireAlive(what, mint(offset)) {
				if !expireTime.Equal(first[key]) {
					t.Errorf("%s moved %s's expiry from %s to %s", what, key, first[key], expireTime)
				}
			}
		}

		// a write after the renewals: one node's key events arrive in order
		sharedChannels := map[string]bool{}
		for _, key := range sessionSharedKeys(networkId) {
			sharedChannels[fmt.Sprintf("__keyspace@%d__:%s", server.RedisDb(), key)] = true
		}
		barrierKey := SessionKey(networkId, "barrier")
		barrierChannel := fmt.Sprintf("__keyspace@%d__:%s", server.RedisDb(), barrierKey)
		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.Set(ctx, barrierKey, "1", time.Minute).Err()
		}))
		for barrier := false; !barrier; {
			select {
			case message, ok := <-messages:
				if !ok {
					t.Fatal("the subscription ended")
				}
				switch {
				case message.Channel == barrierChannel:
					barrier = true
				case sharedChannels[message.Channel]:
					t.Errorf("a renewal within the headroom published %s on %s", message.Payload, message.Channel)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the barrier write's event did not arrive")
			}
		}

		for key, expireTime := range requireAlive("the renewal past the headroom", mint(61*time.Minute)) {
			if expireTime.Equal(first[key]) {
				t.Errorf("the renewal past the headroom left %s's expiry at %s", key, expireTime)
			}
		}
	})
}
