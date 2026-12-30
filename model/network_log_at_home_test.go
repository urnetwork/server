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
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// Fails unless a network on a compute plan keeps its own storage, or doesn't, wherever that is asked, its devices reading
// it by rule: at the source, from the caches, at both kinds of gate host and at the compute caller. Its plan has hosted
// storage either way, so api takes the log when it comes.
func testingRequireOwnStorageOnAComputePlan(t testing.TB, ctx context.Context, name string, networkId server.Id, ownerId server.Id, own bool, rule string) {
	t.Helper()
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
	if storage := limits.Limits[quotaStorageLimitKey]; own != (storage == 0) || limits.StorageRule != rule {
		t.Errorf("%s: its devices read storage %d by rule %q", name, storage, limits.StorageRule)
	}
	// the plan has hosted storage, so the move is offered for as long as the log is at home (DESIGN-UI ST13)
	if offered := NetworkStorageOffered(ctx, networkId); offered != own {
		t.Errorf("%s: its devices are offered the move %t", name, offered)
	}
	// its plan has hosted storage, so api takes the log when it comes
	if NetworkPlanLeavesLogAtHomeFresh(ctx, networkId) {
		t.Errorf("%s: api would not adopt its log", name)
	}
}

// A compute plan's network keeps its own storage while its devices hold its log: at the source, from the caches, at
// both kinds of gate host, at the compute caller, whose payer is the owner, and in what its devices are told, also
// once the first device is replaced. Once api holds the log, and once every device that held it is gone, it is a
// hosted network's.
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
			rule := ""
			if own {
				rule = sidecar.QuotaStorageRuleLocalStore
			}
			testingRequireOwnStorageOnAComputePlan(t, ctx, name, networkId, ownerId, own, rule)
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
				if !NetworkKeepsOwnStorageFresh(ctx, networkId) || !NetworkPlanLeavesLogAtHomeFresh(ctx, networkId) {
					t.Fatalf("%s: before the purchase its log is not its own", name)
				}
				testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(0, 1, 0))
				Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, state, now.Add(-time.Hour))

				func() {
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

// A network pays for a compute plan again in the days after a plan's end, its log away on the device it went home to: it
// goes on keeping its own storage, so that a new device can restore it where that one is lost, and is a hosted network's
// as soon as the log is back. No grace, no deletion and no charge follow from that answer: they are those of a network
// whose log never left. A Team is hosted from its payment on, its roles being judged here.
func TestNetworkThatPaysAgainKeepsItsOwnUntilItsLogIsBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingSetTeamProConfig()()
		defer Testing_SetNetworkLogHasGenesis(func(context.Context, server.Id) (bool, error) { return true, nil })()
		defer Testing_SetNetworkStorageIncluded(0, 0)()
		testingGraceSettings(t)
		now := server.NowUtc()
		chain := sha256.Sum256([]byte("the log as it went home"))
		network := func(logAway bool) (server.Id, server.Id) {
			networkId, ownerId := server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, "again-"+networkId.String(), ownerId)
			testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour).AddDate(0, -1, 0), now.Add(-time.Hour))
			if _, err := AdvanceNetworkAclHead(ctx, networkId, 3, chain[:], false); err != nil {
				t.Fatal(err)
			}
			if err := SetNetworkStoredByteCount(ctx, networkId, 4096); err != nil {
				t.Fatal(err)
			}
			if !logAway {
				testingLogNotMoved(ctx, networkId)
				return networkId, ownerId
			}
			testingLogMoved(t, ctx, networkId)
			server.Tx(ctx, func(tx server.PgTx) {
				if !StartNetworkDowngradeGraceInTx(ctx, tx, networkId, now.Add(time.Hour)) {
					t.Fatal("the days after the plan did not start")
				}
			})
			if !NetworkKeepsOwnStorageFresh(ctx, networkId) {
				t.Fatal("before the payment its log is not its own")
			}
			return networkId, ownerId
		}
		away, awayOwner := network(true)
		stayed, stayedOwner := network(false)
		for _, networkId := range []server.Id{away, stayed} {
			testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Minute), now.AddDate(0, 1, 0))
			Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Minute))
		}

		testingRequireOwnStorageOnAComputePlan(t, ctx, "its log away", away, awayOwner, true, sidecar.QuotaStorageRuleReleased)
		testingRequireOwnStorageOnAComputePlan(t, ctx, "its log here all along", stayed, stayedOwner, false, "")
		// api takes no entry, and its copy, as the log left it, still reads
		if local, inGrace, err := NetworkLogLocal(ctx, away); err != nil || !local || !inGrace {
			t.Errorf("the log's routes read local %t, in a grace %t, %v", local, inGrace, err)
		}
		if testingAclHeadListed(t, ctx, away) || !testingAclHeadListed(t, ctx, stayed) {
			t.Error("the gates are given the stopped copy's head, or not the other network's")
		}
		for networkId, want := range map[server.Id]bool{away: true, stayed: false} {
			if stays, err := NetworkPlanStorageStaysHome(ctx, networkId); err != nil || stays != want {
				t.Errorf("a buyer is told that the storage stays home %t, want %t, %v", stays, want, err)
			}
		}

		// what deletes and what charges
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceOn}
		for _, networkId := range []server.Id{away, stayed} {
			for _, at := range []time.Time{now, now.Add(20 * testGraceDay)} {
				if step := testingGraceStep(ctx, at, networkId, deps); step.started != 0 {
					t.Errorf("the days before a deletion began at %s", at)
				}
				if due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, at, nil); err != nil || due != nil {
					t.Errorf("due for deletion at %s: %+v, %v", at, due, err)
				}
			}
			if row := testingGraceRow(t, ctx, networkId); row.endTime != nil {
				t.Errorf("a grace stands: %+v", row)
			}
		}
		sampled := map[server.Id]int64{}
		sample, err := NetworkStorageChargeSampleNetworks(ctx, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, network := range sample {
			sampled[network.NetworkId] = network.StoredByteCount
		}
		if len(sampled) != 2 || sampled[away] != 4096 || sampled[stayed] != 4096 {
			t.Errorf("the hourly sample is %v, want both networks alike", sampled)
		}
		if limit := NetworkStorageLimitByteCount(ctx, away); limit != NetworkStorageLimitByteCount(ctx, stayed) {
			t.Errorf("its hosted store's own limit became %d", limit)
		}

		// the device that has the log hands it back
		handback, err := readConfigLogHandback(ctx, away)
		if err != nil || handback == nil {
			t.Fatalf("no hand-back waits: %+v, %v", handback, err)
		}
		next, request := sha256.Sum256([]byte("what the device added")), sha256.Sum256([]byte("its request"))
		if claimed, adopted, err := claimConfigLogHandback(ctx, away, handback.id, request[:], 1); err != nil || !claimed || adopted != nil {
			t.Fatalf("the hand-back's claim answers %t, %v, %v", claimed, adopted, err)
		}
		testingRequireOwnStorageOnAComputePlan(t, ctx, "its log on its way back", away, awayOwner, true, sidecar.QuotaStorageRuleReleased)
		if finished, err := finishConfigLogHandback(ctx, away, handback.id, request[:], &bridge.AuthPin{Version: 4, Chain: next[:]}, false); err != nil || !finished {
			t.Fatalf("the hand-back's end answers %t, %v", finished, err)
		}
		testingRequireOwnStorageOnAComputePlan(t, ctx, "its log back", away, awayOwner, false, "")
		if !testingAclHeadListed(t, ctx, away) {
			t.Error("the gates are not given the log that came back")
		}

		// a Team pays again: api answers for it as for one whose log never left, but takes no entry until the log is back
		for _, plan := range testingOwnStoragePlans(t, ctx) {
			if plan.name != "Team" {
				continue
			}
			networkId, _ := network(true)
			plan.begin(networkId, now.Add(-time.Minute))
			limits := NetworkQuotaLimits(ctx, networkId)
			if limits.Tier != string(NetworkTierTeam) || limits.StorageHosted == nil || !*limits.StorageHosted || limits.StorageRule != "" || limits.GraceKind != "" {
				t.Errorf("a Team whose log is away reads %+v", limits)
			}
			if NetworkKeepsOwnStorageFresh(ctx, networkId) || NetworkKeepsOwnStorage(ctx, networkId) || ReadNetworkKeepsOwnStorage(ctx, networkId, nil) {
				t.Error("a Team whose log is away keeps its own storage")
			}
			if !testingAclHeadListed(t, ctx, networkId) {
				t.Error("the gates are not given a Team's head while its log is away")
			}
			testingRefusedAsLocalStore(t, "a Team whose log is away", ConfigLogAppendLocalCheck(ctx, networkId))
			if NetworkPlanLeavesLogAtHomeFresh(ctx, networkId) {
				t.Error("api would not take a Team's log back")
			}
			for _, at := range []time.Time{now, now.Add(20 * testGraceDay)} {
				if step := testingGraceStep(ctx, at, networkId, deps); step.started != 0 {
					t.Errorf("a Team's days before a deletion began at %s", at)
				}
				if due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, at, nil); err != nil || due != nil {
					t.Errorf("a Team is due for deletion at %s: %+v, %v", at, due, err)
				}
			}
			if row := testingGraceRow(t, ctx, networkId); row.endTime != nil {
				t.Errorf("a Team's grace stands: %+v", row)
			}
		}
	})
}
