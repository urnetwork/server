package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

type providerUrlProbeClaimPlans struct {
	found   bool
	generic int64
	custom  int64
	mode    string
}

// testingReadProviderUrlProbeClaimPlans reads, on the session that ran the
// claim, how its prepared statement was planned so far, and the plan setting
// the claim's transaction is back on after the claim.
func testingReadProviderUrlProbeClaimPlans(ctx context.Context, query server.PgCanQuery, claimSql string) providerUrlProbeClaimPlans {
	plans := providerUrlProbeClaimPlans{}
	rows, err := query.Query(ctx, `SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE statement = $1`, claimSql)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var generic, custom int64
			server.Raise(rows.Scan(&generic, &custom))
			plans.found = true
			plans.generic += generic
			plans.custom += custom
		}
	})
	rows, err = query.Query(ctx, `SELECT current_setting('plan_cache_mode')`)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			server.Raise(rows.Scan(&plans.mode))
		}
	})
	return plans
}

// The probe claim is one statement of one ordered branch per owned slot, 256
// at the production 4 shards; planning it takes 30-55 ms on Main against 0.3
// ms to reuse a built plan. Planned custom (the planner's default for a new
// prepared statement, and on every execution while it keeps choosing custom),
// every claim paid the planning, about one backend of Main's CPU outside the
// claims' executions. Every execution of the claim must run the one generic
// plan its session built: no custom plan, ever, on any session. The claim's
// transaction must be back on the session's plan setting after the claim.
func TestProviderUrlProbeClaimReusesOneGenericPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlProbeFleet(t, now, 400)

		readings := []providerUrlProbeClaimPlans{}
		Testing_ProviderUrlProbeClaimSession = func(ctx context.Context, query server.PgCanQuery, claimSql string) {
			readings = append(readings, testingReadProviderUrlProbeClaimPlans(ctx, query, claimSql))
		}
		defer func() {
			Testing_ProviderUrlProbeClaimSession = nil
		}()

		claimed := 0
		for range 8 {
			claimed += len(ClaimProviderUrlProbeDue(ctx, now, 4, 0, 4))
		}
		if claimed == 0 {
			t.Fatalf("no provider claimed from a due fleet (want claims, so the claim statement ran)")
		}
		if len(readings) < 8 {
			t.Fatalf("claim statement observed %d times for 8 claims", len(readings))
		}
		for i, plans := range readings {
			if !plans.found {
				t.Fatalf("claim %d: its statement is not prepared on its session (want one prepared statement reused)", i)
			}
			if plans.custom != 0 || plans.generic < 1 {
				t.Fatalf("claim %d: session planned the claim %d custom and %d generic times (want 0 custom: every execution reuses the one generic plan)", i, plans.custom, plans.generic)
			}
			if plans.mode != "auto" {
				t.Fatalf("claim %d: transaction left on plan_cache_mode %q after the claim (want the session's auto)", i, plans.mode)
			}
		}
	})
}

// Reusing one plan must not change what a claim admits: a sharded claim from
// a due fleet returns at most its limit of distinct providers, each once
// across shards, and a second claim at the same time admits none of the
// providers the first one claimed.
func TestProviderUrlProbeGenericClaimAdmitsAsBefore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlProbeFleet(t, now, 400)

		seen := map[server.Id]int{}
		for shardIndex := range 4 {
			providers := ClaimProviderUrlProbeDue(ctx, now, 20, shardIndex, 4)
			if 20 < len(providers) {
				t.Fatalf("shard %d claimed %d providers (limit 20)", shardIndex, len(providers))
			}
			if len(providers) == 0 {
				t.Fatalf("shard %d claimed none from a due fleet", shardIndex)
			}
			for _, provider := range providers {
				seen[provider.ClientId] += 1
			}
		}
		for shardIndex := range 4 {
			for _, provider := range ClaimProviderUrlProbeDue(ctx, now, 20, shardIndex, 4) {
				seen[provider.ClientId] += 1
			}
		}
		for clientId, count := range seen {
			if count != 1 {
				t.Fatalf("provider %s claimed %d times at one time (want once)", clientId, count)
			}
		}
	})
}

// The single-shard claim (no shard_count) is one ordered head that plans in a
// few milliseconds, and its generic plan runs slower than its custom one: it
// keeps the planner's own choice, which plans a new statement's first
// executions custom.
func TestProviderUrlProbeSingleShardClaimKeepsThePlannersChoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		testingSeedUrlProbeFleet(t, now, 100)

		readings := []providerUrlProbeClaimPlans{}
		Testing_ProviderUrlProbeClaimSession = func(ctx context.Context, query server.PgCanQuery, claimSql string) {
			readings = append(readings, testingReadProviderUrlProbeClaimPlans(ctx, query, claimSql))
		}
		defer func() {
			Testing_ProviderUrlProbeClaimSession = nil
		}()

		if len(ClaimProviderUrlProbeDue(ctx, now, 4, 0, 1)) == 0 {
			t.Fatalf("no provider claimed from a due fleet")
		}
		if len(readings) == 0 || !readings[0].found {
			t.Fatalf("single-shard claim statement not observed on its session")
		}
		if readings[0].custom < 1 {
			t.Fatalf("single-shard claim planned %d custom and %d generic times on a new session statement (want the planner's custom first plans)", readings[0].custom, readings[0].generic)
		}
		if readings[0].mode != "auto" {
			t.Fatalf("single-shard claim ran under plan_cache_mode %q (want the session's auto)", readings[0].mode)
		}
	})
}
