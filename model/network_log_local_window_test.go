//go:build sidecar_pending

package model

// Which log a paid network's plan leaves it between two events (network_log_local.go, config_log_handback.go;
// QD-1933): a paid window that opens with no write, before the grace pass's next run; a Pro plan change's window, through
// which api goes on with the log; and a log its own store took over, once the network's Pro lapses. Under -tags
// sidecar_pending, since network_quota_state and network_config_handback are MG2's.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The version the network's log waits at for a hand-back, 0 with none waiting.
func testingWaitingHandback(ctx context.Context, networkId server.Id) (version int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COALESCE(MAX(base_version), 0) FROM network_config_handback WHERE network_id = $1 AND adopted_version IS NULL`,
			networkId,
		).Scan(&version))
	})
	return
}

// Requires that api takes no entry of the network's log.
func testingRequireNoAppend(t testing.TB, name string, err error) {
	t.Helper()
	var refused *ConfigLogError
	if !errors.As(err, &refused) || refused.Code != ConfigLogCodeLocalStore {
		t.Errorf("%s takes an entry after api's stale copy: %v", name, err)
	}
}

// A Pro network with a hosted log and hosted bytes, its Pro in window for 20 days more, its plan change's window
// started by the pass.
func testingPlanChangeNetwork(t testing.TB, ctx context.Context) (server.Id, *testingGraceDeps) {
	t.Helper()
	networkId := testingSidecarLimitNetwork(t, ctx)
	now := server.NowUtc()
	testingAddProSubscriptionBalance(ctx, networkId, now.Add(-10*testGraceDay), now.Add(20*testGraceDay))
	testingGraceHostedLog(t, ctx, networkId)
	connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, 4096), nil)
	deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}
	step := testingGraceStep(ctx, now, networkId, deps)
	connect.AssertEqual(t, step.started, 1)
	connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindChange)
	return networkId, deps
}

// A Pro balance written ahead of its window opens with no write. Until the grace pass's next run every reader already
// takes the log for the network's own store's, which went on with it through the fall, and api's first append records
// the hand-back instead of taking an entry after its stale copy. A network still free keeps its grace.
func TestNetworkLogLocalFromTheWindowThatOpensWithNoWrite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		t.Cleanup(Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) { return true, nil }))
		firsts := []struct {
			name  string
			first func(networkId server.Id)
		}{
			{name: "the sequencer's own check first", first: func(networkId server.Id) {
				testingRequireNoAppend(t, "the sequencer", configLogHandbackAppendCheck(ctx, networkId))
			}},
			{name: "a device's delta first", first: func(networkId server.Id) {
				testingRequireNoAppend(t, "the delta's route", ConfigLogAppendLocalCheck(ctx, networkId))
			}},
			{name: "a read of where the log is first", first: func(networkId server.Id) {
				if local, inGrace, err := NetworkLogLocal(ctx, networkId); err != nil || !local || !inGrace {
					t.Errorf("its log is its own store's %t, api's copy served %t, %v", local, inGrace, err)
				}
			}},
		}
		for _, c := range firsts {
			networkId, deps := testingGraceNetworkToRepay(t, ctx, testingGracePayments()[0])
			now := server.NowUtc()
			ahead := &TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(testGraceDay),
				EndTime:               now.Add(30 * testGraceDay),
				StartBalanceByteCount: Gib,
				BalanceByteCount:      Gib,
				NetRevenue:            UsdToNanoCents(5),
				Pro:                   true,
			}
			server.Tx(ctx, func(tx server.PgTx) {
				AddTransferBalanceInTx(ctx, tx, ahead)
			})
			// still free: the check ends no grace and records nothing
			if err := configLogHandbackAppendCheck(ctx, networkId); err != nil {
				t.Errorf("%s: a free network's log waits for a hand-back: %v", c.name, err)
			}
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).kind, NetworkDowngradeGraceKindLapse)
			connect.AssertEqual(t, testingWaitingHandback(ctx, networkId), int64(0))

			// the day passes, and no pass runs
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET start_time = $2 WHERE balance_id = $1`,
					ahead.BalanceId, now.Add(-time.Minute)))
			})
			connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierPro)
			server.Db(ctx, func(conn server.PgConn) {
				if !isNetworkLogLocalWithQuery(ctx, conn, networkId) {
					t.Errorf("%s: its published names come from api's stale copy", c.name)
				}
				if _, community := dnsZoneVerificationWithQuery(ctx, conn, networkId, server.NowUtc()); !community {
					t.Errorf("%s: its zone follows api's stale copy", c.name)
				}
			})
			connect.AssertEqual(t, testingWaitingHandback(ctx, networkId), int64(0))

			c.first(networkId)
			connect.AssertEqual(t, testingWaitingHandback(ctx, networkId), int64(testGraceHeadVersion))
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
			testingRequireNoAppend(t, c.name+", then the sequencer", configLogHandbackAppendCheck(ctx, networkId))
			testingRequireNoAppend(t, c.name+", then the delta's route", ConfigLogAppendLocalCheck(ctx, networkId))
			if frozen, err := NetworkAclLogFrozenInGrace(ctx, networkId); err != nil || !frozen {
				t.Errorf("%s: a tick goes after api's stale copy: %t, %v", c.name, frozen, err)
			}

			// the pass then finds the fall's grace ended, and the log stays where it is
			testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			connect.AssertEqual(t, testingWaitingHandback(ctx, networkId), int64(testGraceHeadVersion))
			testingRequireNoAppend(t, c.name+", after the pass", ConfigLogAppendLocalCheck(ctx, networkId))
		}
	})
}

// Through a Pro plan change's window api goes on with the log: the contract gate judges the network by its head, and
// its reaps and activations land. Once the window ends or its Pro does, the log is frozen as in any grace.
func TestAclHeadsAndTicksGoOnThroughAPlanChange(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		networkId, _ := testingPlanChangeNetwork(t, ctx)
		require := func(name string, live bool) {
			t.Helper()
			if listed := testingAclHeadListed(t, ctx, networkId); listed != live {
				t.Errorf("%s: the gates' heads list the network %t", name, listed)
			}
			if frozen, err := NetworkAclLogFrozenInGrace(ctx, networkId); err != nil || frozen == live {
				t.Errorf("%s: its ticks are frozen %t, %v", name, frozen, err)
			}
		}
		setEnd := func(end time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET grace_end_time = $2 WHERE network_id = $1`, networkId, end))
			})
		}
		require("in the window", true)
		connect.AssertEqual(t, configLogHandbackAppendCheck(ctx, networkId), nil)

		end := *testingGraceRow(t, ctx, networkId).endTime
		setEnd(server.NowUtc().Add(-time.Minute))
		require("past the window's end", false)
		setEnd(end)
		require("in the window again", true)

		// its own store takes the log over
		server.Tx(ctx, func(tx server.PgTx) {
			recordConfigLogHandbackInTx(ctx, tx, networkId)
		})
		require("once its own store has the log", false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_config_handback WHERE network_id = $1`, networkId))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE network_id = $1`, networkId, server.NowUtc().Add(-time.Minute)))
		})
		require("once its Pro lapsed", false)
	})
}

// A network that takes a compute plan in its plan change's window keeps its log at api, whose entries never stopped:
// nothing waits for a hand-back, whether the plan's own transaction or the pass ends the window. One whose own store
// had the log stopped in that window still waits for it.
func TestAComputePlanInAPlanChangeStopsNoLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		t.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true}))
		t.Cleanup(Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) { return true, nil }))
		for _, c := range []struct {
			name    string
			pass    bool
			stopped bool
		}{
			{name: "the plan's transaction"},
			{name: "the pass", pass: true},
			{name: "the plan's transaction, the log stopped before", stopped: true},
			{name: "the pass, the log stopped before", pass: true, stopped: true},
		} {
			networkId, deps := testingPlanChangeNetwork(t, ctx)
			if c.stopped {
				server.Tx(ctx, func(tx server.PgTx) {
					recordConfigLogHandbackInTx(ctx, tx, networkId)
				})
			}
			testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateActive)
			if c.pass {
				testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			} else {
				server.Tx(ctx, func(tx server.PgTx) {
					endPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
				})
			}
			row := testingGraceRow(t, ctx, networkId)
			if row.kind != "" || row.endTime != nil {
				t.Errorf("%s: the window stands: %s", c.name, testingGraceRowText(row))
			}
			if waits := testingWaitingHandback(ctx, networkId) != 0; waits != c.stopped {
				t.Errorf("%s: api's log waits for a hand-back %t", c.name, waits)
			}
			err := ConfigLogAppendLocalCheck(ctx, networkId)
			if c.stopped {
				testingRequireNoAppend(t, c.name, err)
			} else if err != nil {
				t.Errorf("%s: api's log takes no entry: %v", c.name, err)
			}
			if frozen, err := NetworkAclLogFrozenInGrace(ctx, networkId); err != nil || frozen != c.stopped {
				t.Errorf("%s: its ticks are frozen %t, %v", c.name, frozen, err)
			}
		}
	})
}

// A network whose own store took its log over keeps its zone on its verification when its Pro lapses, beside the head
// row of api's stopped copy: the hourly pass asks nobody what that copy published. A lapse whose log no store took goes
// on by its grants, as does one a compute plan hosts.
func TestDnsCommunityEdgeRecordsOutliveProOnceTheLogIsHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		defer Testing_SetDnsUserRoot(strings.TrimSuffix(root, "."))()
		now := server.NowUtc()
		// each published web and its apex while its log was api's, and is not verified
		network := func(home bool, plan bool) server.Id {
			networkId, _ := testVerifiedNetwork(t, ctx, now)
			testDnsCommunityHead(ctx, networkId)
			testNetworkLogLocalPro(ctx, networkId, now.Add(-2*time.Hour), now.Add(-time.Hour))
			if plan {
				testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateActive)
			}
			if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
				t.Fatal(err)
			}
			if _, err := SyncDnsEdgeRecords(ctx, networkId, root, DnsEdgeGrants{Wildcard: true, Apex: true}); err != nil {
				t.Fatal(err)
			}
			if home {
				server.Tx(ctx, func(tx server.PgTx) {
					recordConfigLogHandbackInTx(ctx, tx, networkId)
				})
			}
			testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
			return networkId
		}
		home := network(true, false)
		lapsed := network(false, false)
		hosted := network(true, true)
		// read without NetworkTierOfFresh's refresh of network_verified, which writes a Community zone itself
		_, tier := loadNetworkTierInConn(nil, ctx, home)
		connect.AssertEqual(t, tier.tier, NetworkTierFree)
		testDnsCommunityRequireFlags(t, ctx, root, home, true, true)

		asked := []server.Id{}
		defer SetDnsEdgePublishedSource(func(ctx context.Context, networkId server.Id, sourceNow time.Time) (*DnsEdgePublished, error) {
			asked = append(asked, networkId)
			return &DnsEdgePublished{Names: []*sidecar.AclPublishedName{{Host: "web", Port: 443}, {Host: "@", Port: 443}}}, nil
		})()
		result, err := ReconcileDnsEdgeRecords(ctx, now, nil, DefaultDnsEdgeRecordsReconcileSettings())
		if err != nil || result.NetworkCount != 3 || result.WriteCount != 1 || result.FailedCount != 0 {
			t.Errorf("the pass did %+v, %v, want one write of three networks", result, err)
		}
		if slices.Contains(asked, home) || !slices.Contains(asked, lapsed) || !slices.Contains(asked, hosted) || len(asked) != 2 {
			t.Errorf("the source was asked for %v, want all but %s", asked, home)
		}
		testDnsCommunityRequireFlags(t, ctx, root, home, false, false)
		testDnsCommunityRequireFlags(t, ctx, root, lapsed, true, true)
		testDnsCommunityRequireFlags(t, ctx, root, hosted, true, true)
	})
}
