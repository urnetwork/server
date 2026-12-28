//go:build sidecar_pending

package model

// Who holds a paid network's log, by its plan (the owner's decision of 2026-12-22; D-TEAM-38, Q-ACL-12): a Pro network
// with no compute plan stores on its own devices and follows Community's rules everywhere api and the gates ask, a first
// device enrolled on Pro included, while a compute plan's and a Team's network keeps the hosted log and every check on
// it. Only api's own rows decide.

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A compute plan of the network whose current period started at start, its Pro balance beside it.
func testNetworkLogLocalPlan(ctx context.Context, networkId server.Id, start time.Time) {
	end := server.NowUtc().Add(30 * 24 * time.Hour)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
		`, networkId, int16(sidecarmodel.ComputeTierLevelPro), int16(sidecarmodel.ComputeMarketStripe), "log-local-"+networkId.String(),
			start, end, int16(sidecarmodel.ComputeTierStateActive)))
	})
	testNetworkLogLocalPro(ctx, networkId, start, end)
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// A paid period of a compute tier's Pro that has ended, as its renewal row keeps it.
func testNetworkLogLocalPaidPeriod(ctx context.Context, networkId server.Id, start time.Time, end time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO subscription_renewal (network_id, subscription_type, start_time, end_time, net_revenue_nano_cents, market)
			VALUES ($1, $2, $3, $4, 0, $5)
		`, networkId, SubscriptionTypeSupporter, start, end, SubscriptionMarketComputeTier))
	})
}

// A Quota that answers one network's limits as api's route does.
type testNetworkLogLocalQuota struct {
	sidecar.Quota
	limits *sidecar.QuotaLimits
}

// See sidecar.Quota: the test's limits, for any network.
func (self *testNetworkLogLocalQuota) Limits(ctx context.Context, networkId connect.Id) (*sidecar.QuotaLimits, error) {
	return self.limits, nil
}

// Whether a network's log is its own devices' or api's follows its plan, and api's log takes an entry only where it is
// api's.
func TestNetworkLogLocalFollowsThePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		if !networkStoragePlanRulesLinked() || !server.SidecarMg6Linked() {
			t.Fatal("this binary does not link the plans' tables")
		}
		now := server.NowUtc()
		day := 24 * time.Hour
		hasGenesis := map[server.Id]bool{}
		defer Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) {
			return hasGenesis[networkId], nil
		})()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true})()

		team := func(networkId server.Id, start time.Time) {
			balance := &TransferBalance{
				NetworkId: networkId, StartTime: start, EndTime: now.Add(30 * day),
				StartBalanceByteCount: 1024, BalanceByteCount: 1024, Pro: true,
			}
			AddTransferBalance(ctx, balance)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET tier = 'team' WHERE balance_id = $1`, balance.BalanceId))
			})
			UpdateProNetwork(ctx, networkId)
		}
		held := func(networkId server.Id) {
			chain := sha256.Sum256([]byte("a hosted head"))
			if _, err := AdvanceNetworkAclHead(ctx, networkId, 3, chain[:], false); err != nil {
				t.Fatal(err)
			}
			hasGenesis[networkId] = true
		}
		released := func(networkId server.Id) {
			held(networkId)
			server.Tx(ctx, func(tx server.PgTx) {
				Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, now)
				recordConfigLogHandbackInTx(ctx, tx, networkId)
			})
		}
		// a log that waits for its hand-back is the device's where the plan stores there, and api's, taking no entry, where
		// the plan hosts it
		inGraces, waits := map[string]bool{"Pro whose own store took its log over": true}, map[string]bool{"a compute plan whose log is still to come back": true}
		// a Team never counts as one that keeps its own storage: its roles and seats are judged by a log our servers hold,
		// so no gate confirms the marker while its log is still with its devices, and api takes no entry of it either
		judgedHere := map[string]bool{"Pro, then a Team, before the first migration": true}
		for _, c := range []struct {
			name  string
			setUp func(networkId server.Id)
			local bool
		}{
			{"Pro whose own store took its log over", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-2*day), now.Add(30*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-day))
				released(networkId)
			}, true},
			{"a compute plan whose log is still to come back", func(networkId server.Id) {
				testNetworkLogLocalPlan(ctx, networkId, now.Add(-day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-day))
				released(networkId)
			}, false},
			{"Pro, its first device enrolled on Pro", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-2*day), now.Add(30*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-day))
			}, true},
			{"Pro with no device yet", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-2*day), now.Add(30*day))
			}, true},
			{"Community, then Pro", func(networkId server.Id) {
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-2*day))
				testNetworkLogLocalPro(ctx, networkId, now.Add(-day), now.Add(30*day))
			}, true},
			{"Pro whose content is still in the hosted store", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-2*day), now.Add(30*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-day))
				held(networkId)
			}, false},
			{"a compute plan, its device enrolled on it", func(networkId server.Id) {
				testNetworkLogLocalPlan(ctx, networkId, now.Add(-2*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-day))
			}, false},
			{"a compute plan with no device yet", func(networkId server.Id) {
				testNetworkLogLocalPlan(ctx, networkId, now.Add(-2*day))
			}, false},
			{"a renewed compute plan, its device enrolled in an earlier period", func(networkId server.Id) {
				testNetworkLogLocalPaidPeriod(ctx, networkId, now.Add(-32*day), now.Add(-day))
				testNetworkLogLocalPlan(ctx, networkId, now.Add(-day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-20*day))
			}, false},
			{"Pro, then a compute plan, before the first migration", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-3*day), now.Add(30*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-2*day))
				testNetworkLogLocalPlan(ctx, networkId, now.Add(-day))
			}, true},
			{"Pro, then a compute plan, its log adopted", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-3*day), now.Add(30*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-2*day))
				testNetworkLogLocalPlan(ctx, networkId, now.Add(-day))
				held(networkId)
			}, false},
			{"a Team, its device enrolled on it", func(networkId server.Id) {
				team(networkId, now.Add(-2*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-day))
			}, false},
			{"Pro, then a Team, before the first migration", func(networkId server.Id) {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-3*day), now.Add(30*day))
				testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-2*day))
				team(networkId, now.Add(-day))
			}, true},
		} {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "log-plan-"+networkId.String()[:13], server.NewId())
			c.setUp(networkId)
			networkDowngradeGraceSnapshotLocal.forget(networkId)

			local, inGrace, err := NetworkLogLocal(ctx, networkId)
			if err != nil || local != c.local || inGrace != inGraces[c.name] {
				t.Errorf("%s: its log is local %t, in a grace %t, %v, want local %t", c.name, local, inGrace, err, c.local)
			}
			refusal := ConfigLogAppendLocalCheck(ctx, networkId)
			if refused := refusal != nil; refused != (c.local || waits[c.name]) {
				t.Errorf("%s: api's log takes an entry with %v", c.name, refusal)
			}
			// a gate that holds Postgres, and one that reads api's limits, confirm api's marker for the same networks
			own := c.local && !judgedHere[c.name]
			if confirmed, err := AclGateCommunityTier(ctx, networkId); err != nil || confirmed != own {
				t.Errorf("%s: a gate with Postgres confirms the marker %t, %v", c.name, confirmed, err)
			}
			limits := NetworkQuotaLimits(ctx, networkId)
			if confirmed, err := AclGateCommunityTierOfQuota(ctx, &testNetworkLogLocalQuota{limits: limits}, networkId); err != nil || confirmed != own {
				t.Errorf("%s: a gate with api's limits confirms the marker %t, %v", c.name, confirmed, err)
			}
			server.Db(ctx, func(conn server.PgConn) {
				if community := networkKeepsOwnStorageWithQuery(ctx, conn, networkId); community != own {
					t.Errorf("%s: its published names come from its live registrations %t", c.name, community)
				}
				if _, community := dnsZoneVerificationWithQuery(ctx, conn, networkId, now); community != own {
					t.Errorf("%s: its zone follows its verification %t", c.name, community)
				}
			})
		}
	})
}

// While no app can move a log home, a Pro network whose log nobody holds keeps it with its own devices all the same, and
// its limits name the hosting that says so.
func TestNetworkLogLocalWithNoMoveHomeLeavesProItsOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		defer Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) { return false, nil })()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: false})()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "log-plan-off", server.NewId())
		testNetworkLogLocalPro(ctx, networkId, now.Add(-2*time.Hour), now.Add(30*24*time.Hour))
		testNetworkLogLocalSidecar(t, ctx, networkId, now.Add(-time.Hour))
		if local, _, err := NetworkLogLocal(ctx, networkId); err != nil || !local {
			t.Fatalf("with no move home the log is local %t, %v", local, err)
		}
		if own, known := sidecar.QuotaLimitsKeepOwnStorage(NetworkQuotaLimits(ctx, networkId)); !own || !known {
			t.Fatalf("with no move home the limits say its storage is its own %t, %t", own, known)
		}
	})
}
