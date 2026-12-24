//go:build sidecar_pending

package model

// A hosted log the person has not moved home (network_log_hosted.go; owner decision 1188; DESIGN.md §20.7): no plan
// change starts the days that end in its deletion, a grace an earlier build wrote is cleared and binds nobody meanwhile,
// and with the clock run far past 90 days nothing is warned of, queued or due, in the mode that deletes. Once it is
// moved, the days count from then. Under -tags sidecar_pending, since network_quota_state and
// network_log_hosted are MG2's.

import (
	"context"
	"testing"
	"time"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The two networks a plan change leaves with a hosted log that is on no credits: Community after a fall from Pro, and
// Pro whose store entry 23 made local. Each with a hosted log, hosted bytes and nothing moved home.
var testLogHostedNetworks = []struct {
	name string
	make func(t testing.TB, ctx context.Context) server.Id
}{
	{name: "Community after Pro", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId, _ := testingFallenNetwork(t, ctx)
		return networkId
	}},
	{name: "Pro", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId := testingSidecarLimitNetwork(t, ctx)
		now := server.NowUtc()
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(3, 0, 0))
		testingGraceHostedLog(t, ctx, networkId)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, testStoragePlanHostedByteCount), nil)
		return networkId
	}},
}

// The network's hosted log is not moved home.
func testingLogNotMoved(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_log_hosted WHERE network_id = $1`, networkId))
	})
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// The network keeps its hosted log and store with nothing of a grace on them, and nothing is due for it at now.
func testingLogHostedKept(t testing.TB, ctx context.Context, name string, networkId server.Id, now time.Time) {
	t.Helper()
	due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil)
	if err != nil || due != nil {
		t.Fatalf("%s at %s: due for deletion %+v, %v", name, now, due, err)
	}
	dues, _, err := ListDowngradeGraceDeleteDue(ctx, now, nil, 100, nil)
	if err != nil || len(dues) != 0 {
		t.Fatalf("%s at %s: %d networks due, %v", name, now, len(dues), err)
	}
	if grace := getQuotaOverLimitGraces(ctx)[networkId]; grace != nil {
		t.Fatalf("%s at %s: its store is read-only for a grace: %+v", name, now, grace)
	}
	if limits := NetworkQuotaLimits(ctx, networkId); limits.GraceEndTime != nil || limits.GraceKind != "" {
		t.Fatalf("%s at %s: its devices read a grace: %+v", name, now, limits)
	}
	if head, err := GetNetworkAclHead(ctx, networkId); err != nil || head == nil {
		t.Fatalf("%s at %s: its log's head: %v, %v", name, now, head, err)
	}
	if count := modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName); count != 0 {
		t.Fatalf("%s at %s: %d warnings", name, now, count)
	}
}

// With the move home off, and with it on for a person who has not run it, the days never start: the
// minute's detector and the hourly pass run from the plan change to past two years on, in the mode that deletes, and
// the network keeps all it has. So it does where an earlier build wrote the grace, past its end with every warning
// sent: nothing is due by it before the pass, and the pass clears it.
func TestHostedLogNotMovedHomeIsNeverDeleted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for _, network := range testLogHostedNetworks {
			for _, moveHome := range []bool{false, true} {
				for _, written := range []bool{false, true} {
					name := network.name
					if moveHome {
						name += ", the move on"
					}
					if written {
						name += ", a grace written before"
					}
					restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true, MoveHome: moveHome})
					networkId := network.make(t, ctx)
					start := server.NowUtc()
					if written {
						kind := NetworkDowngradeGraceKindLapse
						if network.name == "Pro" {
							kind = NetworkDowngradeGraceKindChange
						}
						Testing_SetNetworkDowngradeGraceDue(ctx, networkId, kind, start.Add(-testGraceDay), 1, start.Add(-3*testGraceDay))
						server.Tx(ctx, func(tx server.PgTx) {
							server.RaisePgResult(tx.Exec(ctx, `UPDATE network_quota_state SET grace_change_time = $2 WHERE network_id = $1`, networkId, start.Add(-91*testGraceDay)))
						})
					}
					testingLogNotMoved(ctx, networkId)
					testingLogHostedKept(t, ctx, name, networkId, start)

					deps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: server.SidecarDowngradeGraceOn}
					for _, day := range []int{0, 1, 2, 23, 29, 30, 31, 60, 83, 89, 90, 91, 92, 180, 730} {
						now := start.Add(time.Duration(day) * testGraceDay)
						detected, err := StartFallenNetworkDowngradeGraces(ctx, now, nil)
						connect.AssertEqual(t, err, nil)
						result, err := RunDowngradeGracePass(ctx, now, nil, nil, deps.deps())
						connect.AssertEqual(t, err, nil)
						if detected.StartedCount+result.StartedCount+result.KindCount+result.WarnedCount+result.QueuedCount != 0 || len(deps.deletes) != 0 {
							t.Fatalf("%s, day %d: the detector %+v, the pass %+v", name, day, detected, result)
						}
						if cleared := result.ClearedCount == 1; cleared != (written && day == 0) {
							t.Fatalf("%s, day %d: %d graces cleared", name, day, result.ClearedCount)
						}
						if row := testingGraceRow(t, ctx, networkId); row.endTime != nil || row.kind != "" || row.warnedLeadDays != nil {
							t.Fatalf("%s, day %d: a grace stands: %+v", name, day, row)
						}
						testingLogHostedKept(t, ctx, name, networkId, now)
					}
					restore()
				}
			}
		}
	})
}

// The days count from when the person moved the log home, however long ago the plan changed: a lapse's
// 90 with each warning ahead of its end, and the 30 of a downgrade the person chose, and at the end the deletion is due
// as before. The first record of the move stands, and a grace that ran before it goes as it comes.
func TestHostedLogsDaysCountFromItsMoveHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for _, item := range []struct {
			name   string
			reason string
			days   int
			leads  []int
		}{
			{name: "a lapse", reason: DowngradeGraceEndReasonUnknown, days: 90, leads: []int{30, 7, 1}},
			{name: "a chosen downgrade", reason: DowngradeGraceEndReasonCustomerCancel, days: 30, leads: []int{7, 1}},
		} {
			networkId, downgradeTime := testingFallenNetwork(t, ctx)
			testingLogNotMoved(ctx, networkId)
			start := downgradeTime.Add(200 * testGraceDay)
			// what an earlier build wrote at the fall
			server.Tx(ctx, func(tx server.PgTx) {
				connect.AssertEqual(t, StartNetworkDowngradeGraceInTx(ctx, tx, networkId, downgradeTime.Add(90*testGraceDay)), true)
			})

			moved, err := SetNetworkLogMoved(ctx, networkId, start)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, moved, true)
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
			moved, err = SetNetworkLogMoved(ctx, networkId, start.Add(testGraceDay))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, moved, false)

			deps := &testingGraceDeps{reason: item.reason, mode: server.SidecarDowngradeGraceOn}
			at := func(day int) time.Time { return start.Add(time.Duration(day) * testGraceDay) }
			connect.AssertEqual(t, testingGraceStep(ctx, at(0), networkId, deps).started, 1)
			testingGraceStep(ctx, at(1).Add(time.Hour), networkId, deps)
			row := testingGraceRow(t, ctx, networkId)
			if row.endTime == nil || !row.endTime.Equal(at(item.days)) {
				t.Fatalf("%s: its grace is %+v, want the end %s", item.name, row, at(item.days))
			}
			for _, lead := range item.leads {
				connect.AssertEqual(t, testingGraceStep(ctx, at(item.days-lead).Add(-time.Hour), networkId, deps).warned, 0)
				connect.AssertEqual(t, testingGraceStep(ctx, at(item.days-lead), networkId, deps).warned, 1)
			}
			due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, at(item.days).Add(-time.Second), nil)
			if err != nil || due != nil {
				t.Fatalf("%s: due before its end: %+v, %v", item.name, due, err)
			}
			due, err = CheckDowngradeGraceDeleteDue(ctx, networkId, downgradeTime, at(item.days), nil)
			if err != nil || due == nil {
				t.Fatalf("%s: not due at its end: %v", item.name, err)
			}
			finished, err := FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, due.HeadVersion(), at(item.days), nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, finished, true)
			// what was kept of the move goes with the head
			held := true
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1)`, networkId).Scan(&held))
			})
			connect.AssertEqual(t, held, false)
		}
	})
}

// A move is recorded only while the move is on, and only for a hosted log whose network keeps its own storage.
func TestHostedLogsMoveIsRecordedOnlyWhereThereIsOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		now := server.NowUtc()
		refused := func(name string, networkId server.Id) {
			t.Helper()
			if moved, err := SetNetworkLogMoved(ctx, networkId, now); err != nil || moved {
				t.Fatalf("%s: recorded %t, %v", name, moved, err)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				if movedTime := networkLogMovedTimeInTx(ctx, tx, networkId); movedTime != nil {
					t.Fatalf("%s: moved at %s", name, movedTime)
				}
			})
		}
		refused("no hosted log", testingSidecarLimitNetwork(t, ctx))

		hosted, _ := testingFallenNetwork(t, ctx)
		testingLogNotMoved(ctx, hosted)
		Testing_SetNetworkComputePlan(ctx, hosted, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Minute))
		testingAddProSubscriptionBalance(ctx, hosted, now.Add(-time.Minute), now.Add(30*testGraceDay))
		refused("a compute plan's hosted store", hosted)

		fallen, _ := testingFallenNetwork(t, ctx)
		testingLogNotMoved(ctx, fallen)
		restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})
		refused("the move off", fallen)
		restore()
		moved, err := SetNetworkLogMoved(ctx, fallen, now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, moved, true)
	})
}
