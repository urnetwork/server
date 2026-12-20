package api

// The rollout's decisions on where two kinds of mint keep their answers (owner
// decisions, 2026-12-11):
//   - A mint whose run again destroys the secret its first answer handed out
//     (regenerate-seedphrase, wg-config) records in Postgres. In Redis, a
//     record a failover lost, or an outage, let a repeat of the key run again.
//   - A route whose answer is a bearer credential (code-create) keeps it no
//     longer than the credential settings keep one.
//
// These tests use only the routes and the stores' own keys.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// The idempotency records in Redis (router redisIdempotencyKey), by key.
const idempotencyDecisionTestRedisKeys = "http_idempotency:*"

func idempotencyDecisionTestRedisRecords(ctx context.Context) []string {
	var keys []string
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		keys, err = r.Keys(ctx, idempotencyDecisionTestRedisKeys).Result()
		server.Raise(err)
	})
	return keys
}

// Loses every idempotency record Redis holds, as a failover to a replica that
// had not yet received them loses them.
func idempotencyDecisionTestLoseRedisRecords(ctx context.Context) {
	keys := idempotencyDecisionTestRedisRecords(ctx)
	if len(keys) == 0 {
		return
	}
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Del(ctx, keys...).Err())
	})
}

// The root cause for a seedphrase: a new seedphrase request resent with its
// key after Redis lost its record is answered with the first answer, and the
// phrase in it still signs in. In Redis, the resend ran again and replaced the
// phrase, so the phrase in the lost answer stopped working for good.
func TestRegenerateSeedphraseKeyOutlivesALostRedisRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		var generated controller.GenerateSeedphraseResult
		fixture.call(t, http.MethodPost, "/auth/generate-seedphrase", fixture.root(), map[string]any{}, http.StatusOK, &generated)
		if generated.Error != nil || generated.Seedphrase == "" {
			t.Fatalf("no seedphrase to replace: %+v", generated.Error)
		}
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/auth/regenerate-seedphrase", fixture.root(), key, map[string]any{})
		idempotencyDecisionTestLoseRedisRecords(ctx)
		resent := fixture.serveKeyed(ctx, "/auth/regenerate-seedphrase", fixture.root(), key, map[string]any{})

		regenerated := decodeIdempotencyTestAnswer[controller.RegenerateSeedphraseResult](t, "/auth/regenerate-seedphrase", first)
		if regenerated.Error != nil || regenerated.Seedphrase == "" {
			t.Fatalf("the request made no new seedphrase: %s", first.Body.String())
		}
		if fixture.seedphraseLogin(t, regenerated.Seedphrase) == nil {
			t.Error("the seedphrase in the first answer no longer signs in: the resend replaced it")
		}
		requireResendAnsweredFirst(t, "/auth/regenerate-seedphrase", first, resent)
	})
}

// The root cause for a WireGuard config: a config request resent with its key
// after Redis lost its record is answered with the first config, which stays
// the proxy's current one. In Redis, the resend ran again and was refused by
// the minute's limit, and the config in the lost answer, shown only once, was
// lost.
func TestProxyWgConfigKeyOutlivesALostRedisRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		installIdempotencyTestWgHost(t, ctx)
		fixture := newRouteAccessDbFixture(t, ctx)
		proxyClientId, proxyId := fixture.wgProxy(t)
		key := server.NewId().String()
		body := map[string]any{"client_id": proxyClientId}

		first := fixture.serveKeyed(ctx, "/network/proxy/wg-config", fixture.root(), key, body)
		idempotencyDecisionTestLoseRedisRecords(ctx)
		resent := fixture.serveKeyed(ctx, "/network/proxy/wg-config", fixture.root(), key, body)

		config := decodeIdempotencyTestAnswer[model.ProxyWgConfigResult](t, "/network/proxy/wg-config", first)
		if config.Error != nil || config.WgConfig == nil {
			t.Fatalf("the config request made none: %s", first.Body.String())
		}
		if current := idempotencyTestCount(
			ctx,
			`SELECT count(*) FROM proxy_client_wg_peer WHERE proxy_id = $1 AND expire_time IS NULL AND client_public_key = $2`,
			proxyId,
			config.WgConfig.ClientPublicKey,
		); current != 1 {
			t.Errorf("the config in the first answer is not the proxy's current one")
		}
		requireResendAnsweredFirst(t, "/network/proxy/wg-config", first, resent)
	})
}

// The root cause for an auth code: its record, which holds the bearer code
// the answer carries, lives no longer than the credential settings keep a
// credential answer. Before, it lived the default 10 minutes.
func TestAuthCodeCreateKeepsItsCodeAsBrieflyAsACredential(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := map[string]bool{}
		for _, key := range idempotencyDecisionTestRedisRecords(ctx) {
			before[key] = true
		}

		created := fixture.serveKeyed(ctx, "/auth/code-create", fixture.root(), server.NewId().String(), map[string]any{"uses": 1, "duration_minutes": 5})
		if created.Code != http.StatusOK {
			t.Fatalf("the code create answered %d: %s", created.Code, created.Body.String())
		}

		records := []string{}
		for _, key := range idempotencyDecisionTestRedisRecords(ctx) {
			if !before[key] {
				records = append(records, key)
			}
		}
		if len(records) != 1 {
			t.Fatalf("the keyed code create left %d records, want one", len(records))
		}
		var lifetime time.Duration
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			lifetime, err = r.PTTL(ctx, records[0]).Result()
			server.Raise(err)
		})
		limit := router.DefaultCredentialIdempotencySettings().RecordTimeout
		if lifetime <= 0 || limit < lifetime {
			t.Fatalf("the code create's answer, a bearer code, is kept %s, want at most %s", lifetime, limit)
		}
	})
}
