// The score export runs the latency split shadow after its pages are
// published, and the pages it publishes are the same whether the shadow
// computes or not: selection is unchanged. The test reads the export only
// through its own entry points and Redis, so it also builds against the export
// before the shadow existed, where it fails: no export took the shadow's lease.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func TestScoreExportRunsTheLatencySplitShadowAndLeavesTheDraws(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		const dueKey = "{subnet_latency_shadow_due}"
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		now := server.NowUtc()
		providers := []*egressTestProvider{}
		for range 3 {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			egressTestHealth(ctx, provider.clientId, now, 60, 0)
			for lookbackIndex := range ClientLookbacks {
				egressTestReliability(ctx, provider.clientId, lookbackIndex, 1, 0.5)
			}
			providers = append(providers, provider)
		}
		cachedDraws := func() map[RankMode]map[server.Id]ClientScore {
			draws := map[RankMode]map[server.Id]ClientScore{}
			for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
				draws[rankMode] = map[server.Id]ClientScore{}
				for clientId, clientScore := range egressTestCachedScores(ctx, t, city, rankMode, false) {
					draws[rankMode][clientId] = *clientScore
				}
			}
			return draws
		}
		dueKeyExists := func() bool {
			exists := false
			server.Redis(ctx, func(r server.RedisClient) {
				count, err := r.Exists(ctx, dueKey).Result()
				if err != nil && err != redis.Nil {
					server.Raise(err)
				}
				exists = 0 < count
			})
			return exists
		}

		// an export while another export of the interval holds the lease: the
		// shadow does not compute
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, dueKey, "held", time.Hour).Err())
		})
		egressTestPasses(ctx, t)
		held := cachedDraws()

		// the lease released, the next export computes the shadow and takes it
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, dueKey).Err())
		})
		egressTestPasses(ctx, t)
		if !dueKeyExists() {
			t.Fatalf("the export did not run the latency split shadow: nothing took its lease")
		}
		computed := cachedDraws()

		// the draws read the same scores either way
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			connect.AssertEqual(t, len(computed[rankMode]), len(held[rankMode]))
			for _, provider := range providers {
				a, okA := held[rankMode][provider.clientId]
				b, okB := computed[rankMode][provider.clientId]
				if okA != okB {
					t.Fatalf("%s: provider %s is in one export's pages only", rankMode, provider.clientId)
				}
				if !okA {
					continue
				}
				connect.AssertEqual(t, b.ScaledWeights, a.ScaledWeights)
				connect.AssertEqual(t, b.ReliabilityWeight, a.ReliabilityWeight)
				connect.AssertEqual(t, b.IndependentReliabilityWeight, a.IndependentReliabilityWeight)
				connect.AssertEqual(t, b.PassesMinimums, a.PassesMinimums)
				connect.AssertEqual(t, b.Online, a.Online)
				connect.AssertEqual(t, b.Tiers, a.Tiers)
				connect.AssertEqual(t, b.Scores, a.Scores)
			}
		}
	})
}
