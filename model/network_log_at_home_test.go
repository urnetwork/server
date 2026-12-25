//go:build sidecar_pending

package model

// A network whose own devices hold its log, after it bought a plan with hosted storage: nothing moved its log to our
// servers, so every gate goes on answering as before the purchase, by who holds the log (networkKeepsOwnStorageOf).

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A compute plan's network keeps its own storage while its devices hold its log: at the source, from the caches, at
// both kinds of gate host, at the compute caller, whose payer is the owner, and in what its devices are told, also once
// the first device is replaced. With the rule off, once api holds the log, and once every device that held it is gone, it
// is a hosted network's.
func TestNetworkThatBuysAComputePlanGoesOnKeepingItsLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) {
			return false, nil
		})()
		require := func(name string, networkId server.Id, ownerId server.Id, own bool) {
			t.Helper()
			networkDowngradeGraceSnapshotLocal.forget(networkId)
			for _, read := range []struct {
				name string
				own  bool
			}{
				{name: "at the source", own: NetworkKeepsOwnStorageFresh(ctx, networkId)},
				{name: "from the caches", own: NetworkKeepsOwnStorage(ctx, networkId)},
				{name: "in one statement", own: ReadNetworkKeepsOwnStorage(ctx, networkId, nil)},
			} {
				if read.own != own {
					t.Errorf("%s: it keeps its own storage %t, read %s", name, read.own, read.name)
				}
			}
			if gate, err := AclGateCommunityTier(ctx, networkId); err != nil || gate != own {
				t.Errorf("%s: a gate host with Postgres reads %t, %v", name, gate, err)
			}
			if gate, err := AclGateCommunityTierOfQuota(ctx, testingOwnStorageQuota{}, networkId); err != nil || gate != own {
				t.Errorf("%s: a gate host without Postgres reads %t, %v", name, gate, err)
			}
			billing := ReadComputeNetworkBilling(ctx, networkId)
			if billing.Community != own || billing.Tier != NetworkTierPro || (billing.OwnerId != nil) != own || own && *billing.OwnerId != ownerId {
				t.Errorf("%s: the compute caller is billed by %+v", name, billing)
			}
			limits := NetworkQuotaLimits(ctx, networkId)
			if limits.StorageHosted == nil || *limits.StorageHosted == own {
				t.Errorf("%s: its devices are told the other answer", name)
			}
			if storage := limits.Limits[quotaStorageLimitKey]; own != (storage == 0) || own != (limits.StorageRule == sidecar.QuotaStorageRuleLocalStore) {
				t.Errorf("%s: its devices read storage %d by rule %q", name, storage, limits.StorageRule)
			}
			// its plan has hosted storage, so api takes the log when it comes
			if NetworkPlanLeavesLogAtHomeFresh(ctx, networkId) {
				t.Errorf("%s: api would not adopt its log", name)
			}
		}
		for _, state := range []sidecarmodel.ComputeTierState{sidecarmodel.ComputeTierStateActive, sidecarmodel.ComputeTierStateEnding} {
			for _, proBefore := range []bool{false, true} {
				name := "bought on Community"
				if proBefore {
					name = "bought on Pro"
				}
				name += ", " + state.String()
				now := server.NowUtc()
				networkId, ownerId := server.NewId(), server.NewId()
				Testing_CreateNetwork(ctx, networkId, "at-home-"+networkId.String(), ownerId)
				if proBefore {
					testingAddProSubscriptionBalance(ctx, networkId, now.Add(-4*time.Hour), now.Add(-time.Hour))
				}
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-3*time.Hour))
				func() {
					defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})()
					if !NetworkKeepsOwnStorageFresh(ctx, networkId) || !NetworkPlanLeavesLogAtHomeFresh(ctx, networkId) {
						t.Fatalf("%s: before the purchase its log is not its own", name)
					}
				}()
				testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(0, 1, 0))
				Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, state, now.Add(-time.Hour))

				require(name+", the rule off", networkId, ownerId, false)
				func() {
					defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})()
					require(name, networkId, ownerId, true)
					if local, inGrace, err := NetworkLogLocal(ctx, networkId); err != nil || !local || inGrace {
						t.Errorf("%s: the log's routes read local %t, in a grace %t, %v", name, local, inGrace, err)
					}
					// a device let in after the purchase changes nothing while the first one lives
					testNetworkLogLocalSidecar(t, ctx, networkId, now)
					require(name+", with a new device", networkId, ownerId, true)

					if proBefore {
						chain := sha256.Sum256([]byte("at home"))
						if _, err := AdvanceNetworkAclHead(ctx, networkId, 3, chain[:], false); err != nil {
							t.Fatal(err)
						}
						require(name+", its log with us", networkId, ownerId, false)
						return
					}
					// a phone replaced: the new device took the first one's place before it went
					revoke := func(before time.Time, revokeTime time.Time) {
						server.Tx(ctx, func(tx server.PgTx) {
							server.RaisePgResult(tx.Exec(ctx, `
								UPDATE sidecar_identity SET revoke_time = $3 WHERE network_id = $1 AND create_time < $2 AND revoke_time IS NULL
							`, networkId, before, revokeTime))
						})
					}
					revoke(now.Add(-time.Minute), now.Add(time.Second))
					require(name+", its first device replaced", networkId, ownerId, true)
					// every device gone, and one that begins anew on the plan
					revoke(now.Add(time.Minute), now.Add(2*time.Second))
					testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(3*time.Second))
					require(name+", begun anew", networkId, ownerId, false)
				}()
			}
		}
	})
}

// A Team whose devices hold its log is no network that keeps its own storage: its rules are judged by a log our
// servers hold, so every gate that needs it goes on refusing.
func TestTeamWhoseDevicesHoldItsLogIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})()
		for _, plan := range testingOwnStoragePlans(t, ctx) {
			if plan.name != "Team" {
				continue
			}
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "at-home-"+networkId.String(), server.NewId())
			testNetworkLogLocalSidecar(t, ctx, networkId, server.NowUtc().Add(-3*time.Hour))
			plan.begin(networkId, server.NowUtc().Add(-time.Hour))
			if NetworkKeepsOwnStorageFresh(ctx, networkId) || NetworkKeepsOwnStorage(ctx, networkId) || ReadNetworkKeepsOwnStorage(ctx, networkId, nil) {
				t.Error("a Team keeps its own storage")
			}
			if billing := ReadComputeNetworkBilling(ctx, networkId); billing.Community || billing.OwnerId != nil {
				t.Errorf("a Team's caller is billed by %+v", billing)
			}
			return
		}
		t.Fatal("no Team among the plans")
	})
}
