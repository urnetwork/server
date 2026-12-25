//go:build sidecar_pending

package model

// Who holds the log of a new network on each plan, and what each gate answers, with Community's rules on at api
// (NetworkLogLocalSettings.CommunityLocal): a network that keeps its own storage, Community's or Pro's without a
// compute plan, holds its log itself, and api, the gates and the compute caller say so; a compute plan's and a Team's
// is api's (DESIGN.md §11.13.1; DESIGN-COMPUTE.md §8.10; owner decision 816). The plans are walked by the ledger's own
// lists of tiers and states, so one added there is held to a compute plan's answer here until someone decides
// otherwise.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A Quota that answers a network's limits as api's internal limits route does, for a gate host with no Postgres.
type testingOwnStorageQuota struct {
	sidecar.Quota
}

func (testingOwnStorageQuota) Limits(ctx context.Context, networkId connect.Id) (*sidecar.QuotaLimits, error) {
	return NetworkQuotaLimits(ctx, server.Id(networkId)), nil
}

// One plan a network can be on.
type testingOwnStoragePlan struct {
	name string
	tier NetworkTier
	// whether the network keeps its own storage
	own bool
	// a Team's network, whose own credential names no payer
	team bool
	// the network's plan, begun at startTime
	begin func(networkId server.Id, startTime time.Time)
}

// Every plan, a compute plan's in each state the ledger names.
func testingOwnStoragePlans(t testing.TB, ctx context.Context) []*testingOwnStoragePlan {
	pro := func(networkId server.Id, startTime time.Time) {
		testingAddProSubscriptionBalance(ctx, networkId, startTime, startTime.AddDate(0, 1, 0))
	}
	team := func(networkId server.Id, startTime time.Time) {
		pro(networkId, startTime)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET tier = 'team' WHERE network_id = $1`, networkId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
		})
	}
	plans := []*testingOwnStoragePlan{
		{name: "Community", tier: NetworkTierFree, own: true, begin: func(server.Id, time.Time) {}},
		{name: "Pro", tier: NetworkTierPro, own: true, begin: pro},
		// credits alone are no plan: the balance is spent on an agent's computer, and the network stays Community's
		{name: "Community with compute credits", tier: NetworkTierFree, own: true, begin: func(networkId server.Id, startTime time.Time) {
			testingOwnStorageCredits(t, ctx, networkId)
		}},
		{name: "Pro with compute credits", tier: NetworkTierPro, own: true, begin: func(networkId server.Id, startTime time.Time) {
			pro(networkId, startTime)
			testingOwnStorageCredits(t, ctx, networkId)
		}},
		// a hosted quota of the network's own, set by hand: its devices read the hosted store from it
		{name: "Pro with a hosted quota of its own", tier: NetworkTierPro, own: false, begin: func(networkId server.Id, startTime time.Time) {
			pro(networkId, startTime)
			if err := SetNetworkSidecarLimit(ctx, networkId, quotaStorageLimitKey, 1<<30, "own storage test"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "Team", tier: NetworkTierTeam, own: false, team: true, begin: team},
		{name: "Community after a Team", tier: NetworkTierFree, own: true, team: true, begin: func(networkId server.Id, startTime time.Time) {
			team(networkId, startTime.AddDate(0, -2, 0))
		}},
		// a payment retried past the day of grace a period's Pro runs on: the tier reads free and the plan stands
		{name: "a compute plan whose payment is retried past Pro's grace", tier: NetworkTierFree, own: false, begin: func(networkId server.Id, startTime time.Time) {
			Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateRetry, startTime)
		}},
	}
	for level := sidecarmodel.ComputeTierLevelMini; level.Valid(); level += 1 {
		for state := sidecarmodel.ComputeTierStateActive; state.Valid(); state += 1 {
			plans = append(plans, &testingOwnStoragePlan{
				name: "Compute " + level.String() + ", " + state.String(),
				tier: NetworkTierPro,
				own:  state == sidecarmodel.ComputeTierStateEnded,
				begin: func(networkId server.Id, startTime time.Time) {
					pro(networkId, startTime)
					Testing_SetNetworkComputePlan(ctx, networkId, level, state, startTime)
				},
			})
		}
	}
	return plans
}

// Gives the network a compute balance and no plan.
func testingOwnStorageCredits(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time)
			VALUES ($1, 5000000000, $2, 0, 1, now())
		`, networkId, int16(sidecarmodel.ComputeAccountStateActive)))
	})
}

func TestNewNetworkOfEveryPlanUnderLocalLogs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})()
		// a new network: api holds no entry 0
		defer Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) {
			return false, nil
		})()
		now := server.NowUtc()
		for _, plan := range testingOwnStoragePlans(t, ctx) {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "own-storage-"+networkId.String(), server.NewId())
			plan.begin(networkId, now.Add(-2*time.Hour))
			// its first device enrolled after the plan began
			testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-time.Hour))
			if tier := NetworkTierOfFresh(ctx, networkId); tier != plan.tier {
				t.Fatalf("%s: tier %s, want %s", plan.name, tier, plan.tier)
			}

			// who holds the log, as its devices decide it from what api answers them, which says it outright
			limits := NetworkQuotaLimits(ctx, networkId)
			if limits.StorageHosted == nil || *limits.StorageHosted == plan.own {
				t.Errorf("%s: api tells the devices nothing, or the other answer", plan.name)
			}
			if deviceOwn, known := sidecar.QuotaLimitsKeepOwnStorage(limits); !known || deviceOwn != plan.own {
				t.Errorf("%s: its devices hold the log %t (known %t)", plan.name, deviceOwn, known)
			}
			// a device's build before that answer reads the tier and `storage`, as it always did: only a payment's
			// long retry, whose tier reads free, is misread by it
			told := *limits
			told.StorageHosted = nil
			if olderOwn, known := sidecar.QuotaLimitsKeepOwnStorage(&told); !known || olderOwn != (plan.own || plan.tier == NetworkTierFree) {
				t.Errorf("%s: older devices hold the log %t (known %t)", plan.name, olderOwn, known)
			}

			// api: takes the log, or answers that its devices hold it
			local, inGrace, err := NetworkLogLocal(ctx, networkId)
			if err != nil || local != plan.own || inGrace {
				t.Errorf("%s: api reads the log local %t, in grace %t, %v", plan.name, local, inGrace, err)
			}
			for what, refusal := range map[string]error{
				"base 1":    ConfigLogBaseOneLocalCheck(ctx, networkId),
				"an append": ConfigLogAppendLocalCheck(ctx, networkId),
				"a read":    ConfigLogReadLocalCheck(ctx, networkId),
			} {
				if plan.own != (refusal != nil) {
					t.Errorf("%s: %s answers %v", plan.name, what, refusal)
				} else if refusal != nil && refusal.(*ConfigLogError).Code != ConfigLogCodeLocalStore {
					t.Errorf("%s: %s is refused as %v", plan.name, what, refusal)
				}
			}

			// connect's and dns's gates, sockets' and smtpedge's, and the compute caller
			if community, err := AclGateCommunityTier(ctx, networkId); err != nil || community != plan.own {
				t.Errorf("%s: a gate with Postgres takes api's local marker %t, %v", plan.name, community, err)
			}
			if community, err := AclGateCommunityTierOfQuota(ctx, testingOwnStorageQuota{}, networkId); err != nil || community != plan.own {
				t.Errorf("%s: a gate with no Postgres takes api's local marker %t, %v", plan.name, community, err)
			}
			if billing := ReadComputeNetworkBilling(ctx, networkId); billing.Community != plan.own || (plan.own && !plan.team) != (billing.OwnerId != nil) {
				t.Errorf("%s: the compute caller is on its own storage %t, names a payer %t", plan.name, billing.Community, billing.OwnerId != nil)
			}
		}
	})
}
