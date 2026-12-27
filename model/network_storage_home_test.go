//go:build sidecar_pending

package model

// What a network that moved home leaves with us (network_storage_home.go; owner decision 1585): nothing of it goes before
// its own store has proven that it holds everything, however long that takes, and once it has, everything goes, whatever
// plan the network once had. Under -tags sidecar_pending, since network_quota_state and network_log_hosted are MG2's.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Runs the hourly step of a network whose storage is home from start to its grace's end, each warning on its day, and ends
// the deletion as the job does. Nothing of the network is left for the pass then.
func testingGraceToItsEnd(t testing.TB, ctx context.Context, networkId server.Id, start time.Time, deps *testingGraceDeps) {
	t.Helper()
	connect.AssertEqual(t, testingGraceCandidates(ctx)[networkId], true)
	connect.AssertEqual(t, testingGraceStep(ctx, start, networkId, deps).started, 1)
	testingGraceStep(ctx, start.Add(25*time.Hour), networkId, deps)
	row := testingGraceRow(t, ctx, networkId)
	if row.kind == "" || row.endTime == nil {
		t.Fatalf("no kind a day on: %+v", row)
	}
	leads := []int{30, 7, 1}
	if row.kind == NetworkDowngradeGraceKindChosen {
		leads = []int{7, 1}
	}
	for _, lead := range leads {
		at := row.endTime.Add(-time.Duration(lead) * testGraceDay)
		connect.AssertEqual(t, testingGraceStep(ctx, at, networkId, deps).warned, 1)
	}
	due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, row.endTime.Add(-time.Second), nil)
	if err != nil || due != nil {
		t.Fatalf("due before its end: %+v, %v", due, err)
	}
	connect.AssertEqual(t, testingGraceStep(ctx, *row.endTime, networkId, deps).queued, 1)
	due, err = CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, *row.endTime, nil)
	if err != nil || due == nil {
		t.Fatalf("not due at its end: %v", err)
	}
	finished, err := FinishDowngradeGraceDelete(ctx, networkId, due.DowngradeTime, due.HeadVersion(), *row.endTime, nil)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, finished, true)
	ended, err := DowngradeGraceDeleteEnded(ctx, networkId, due.DowngradeTime)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, ended, true)
	if head, err := GetNetworkAclHead(ctx, networkId); err != nil || head != nil {
		t.Fatalf("its head stays: %+v, %v", head, err)
	}
	connect.AssertEqual(t, testingGraceCandidates(ctx)[networkId], false)
}

// The networks that a move home left something of with us, each with a hosted log that is moved home and no plan that keeps
// a store here. fell says which had a plan's end to count from.
var testStorageHomeNetworks = []struct {
	name string
	fell bool
	make func(t testing.TB, ctx context.Context) server.Id
}{
	{name: "Community after Pro", fell: true, make: func(t testing.TB, ctx context.Context) server.Id {
		networkId, _ := testingFallenNetwork(t, ctx)
		return networkId
	}},
	{name: "Community after Pro with a compute plan", fell: true, make: func(t testing.TB, ctx context.Context) server.Id {
		networkId, _ := testingFallenNetwork(t, ctx)
		testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateEnded)
		return networkId
	}},
	{name: "Community after a compute plan alone", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateEnded)
		testingGraceHostedLog(t, ctx, networkId)
		connect.AssertEqual(t, SetNetworkStoredByteCount(ctx, networkId, testStoragePlanHostedByteCount), nil)
		return networkId
	}},
	{name: "a network that never had a plan", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingGraceHostedLog(t, ctx, networkId)
		return networkId
	}},
	{name: "Pro with nothing counted", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId := testingSidecarLimitNetwork(t, ctx)
		now := server.NowUtc()
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(3, 0, 0))
		testingGraceHostedLog(t, ctx, networkId)
		return networkId
	}},
	{name: "Pro after a compute plan", make: func(t testing.TB, ctx context.Context) server.Id {
		networkId := testingSidecarLimitNetwork(t, ctx)
		now := server.NowUtc()
		testingAddProSubscriptionBalance(ctx, networkId, now.Add(-time.Hour), now.AddDate(3, 0, 0))
		testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateEnded)
		testingGraceHostedLog(t, ctx, networkId)
		return networkId
	}},
}

// Whatever plan it once had, a network whose storage is home leaves nothing with us once its days are over.
func TestStorageHomeLeavesNothingWhateverPlanItHad(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for _, network := range testStorageHomeNetworks {
			networkId := network.make(t, ctx)
			start := server.NowUtc().Truncate(time.Millisecond)
			detected, err := StartFallenNetworkDowngradeGraces(ctx, start, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, detected.StartedCount == 1, network.fell)
			if network.fell {
				// the detector's, which the pass would have started
				server.Tx(ctx, func(tx server.PgTx) { clearDowngradeGraceInTx(ctx, tx, networkId) })
			}
			deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceOn}
			testingGraceToItsEnd(t, ctx, networkId, start, deps)
			if kind := deps.deletes; len(kind) != 1 || kind[0] != networkId {
				t.Fatalf("%s: queued %v", network.name, kind)
			}
		}
	})
}

// The log's move home alone starts nothing: while a repo is still here, or none of it reads, neither the minute's detector
// nor the hourly pass starts a day, warns or queues, over two years. A grace that stands is cleared once a repo turns out
// to be here, and only waits where the read fails. The days count from when the last repo left.
func TestStorageHomeIsProvenBeforeAnyDayCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		unread := errors.New("a repo that does not read")
		for _, network := range testStorageHomeNetworks {
			networkId := network.make(t, ctx)
			start := server.NowUtc().Truncate(time.Millisecond)
			deps := &testingGraceDeps{reason: DowngradeGraceEndReasonCustomerCancel, mode: server.SidecarDowngradeGraceOn}
			nothing := func(state string) {
				t.Helper()
				for _, day := range []int{0, 1, 23, 29, 30, 31, 60, 89, 90, 91, 180, 730} {
					now := start.Add(time.Duration(day) * testGraceDay)
					detected, err := StartFallenNetworkDowngradeGraces(ctx, now, nil)
					connect.AssertEqual(t, err, nil)
					step := testingGraceStep(ctx, now, networkId, deps)
					if detected.StartedCount+step.started+step.kind+step.warned+step.moved+step.queued != 0 || step.state != state || len(deps.deletes) != 0 {
						t.Fatalf("%s, day %d: the detector %+v, the pass %+v", network.name, day, detected, step)
					}
					if due, err := CheckDowngradeGraceDeleteDue(ctx, networkId, time.Time{}, now, nil); err != nil || due != nil {
						t.Fatalf("%s, day %d: due %+v, %v", network.name, day, due, err)
					}
				}
				connect.AssertEqual(t, modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName), 0)
			}
			restore := testingStorageHome(time.Time{}, false, nil)
			nothing(downgradeGraceStateUnproven)
			restore()
			restore = testingStorageHome(time.Time{}, false, unread)
			nothing(downgradeGraceStateUnread)
			restore()
			restore = Testing_SetNetworkStorageHome(nil)
			nothing(downgradeGraceStateUnread)
			restore()

			// the last repo left ten days after the start
			homeTime := start.Add(10 * testGraceDay)
			restore = testingStorageHome(homeTime, true, nil)
			deps.reason = DowngradeGraceEndReasonUnknown
			connect.AssertEqual(t, testingGraceStep(ctx, homeTime, networkId, deps).started, 1)
			testingGraceStep(ctx, homeTime.Add(25*time.Hour), networkId, deps)
			end := homeTime.Add(90 * testGraceDay)
			row := testingGraceRow(t, ctx, networkId)
			if row.endTime == nil || !row.endTime.Equal(end) || row.kind == "" {
				t.Fatalf("%s: its grace is %+v, want the end %s", network.name, row, end)
			}
			restore()

			// a read that fails at a warning's day leaves the grace as it is and warns nobody
			restore = testingStorageHome(time.Time{}, false, unread)
			step := testingGraceStep(ctx, end.Add(-30*testGraceDay), networkId, deps)
			connect.AssertEqual(t, step.warned+step.cleared, 0)
			connect.AssertEqual(t, step.state, downgradeGraceStateUnread)
			connect.AssertEqual(t, testingGraceRowText(testingGraceRow(t, ctx, networkId)), testingGraceRowText(row))
			restore()

			// a repo that is here after all ends the grace, at the end's own look too
			restore = testingStorageHome(time.Time{}, false, nil)
			step = testingGraceStep(ctx, end, networkId, deps)
			connect.AssertEqual(t, step.queued, 0)
			connect.AssertEqual(t, step.cleared, 1)
			connect.AssertEqual(t, testingGraceRow(t, ctx, networkId).endTime == nil, true)
			restore()
			connect.AssertEqual(t, len(deps.deletes), 0)
			connect.AssertEqual(t, modelOutboxMessageCount(ctx, networkId, StorageGraceWarningTemplateName), 0)
		}
	})
}

// What is left of a log's objects is not deleted while a log of the network is on its way here again.
func TestStorageHomeDeletionStopsWhereTheLogComesBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		now := server.NowUtc()
		Testing_SetNetworkDowngradeGraceDue(ctx, networkId, NetworkDowngradeGraceKindLapse, now.Add(-time.Hour), 1, now.Add(-2*testGraceDay))
		head, err := GetNetworkAclHead(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		finished, err := FinishDowngradeGraceDelete(ctx, networkId, downgradeTime, head.Version, now, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, finished, true)
		version := int64(3)
		for _, arrival := range []struct {
			state   NetworkLogArrivalState
			version *int64
			ended   bool
		}{
			{state: NetworkLogArrivalReserved, version: &version},
			{state: NetworkLogArrivalWriting, version: &version},
			{state: NetworkLogArrivalEnded, version: &version},
			// given up before anything of it was written
			{state: NetworkLogArrivalEnded, ended: true},
		} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_log_arrival (network_id, move_id, state, version, state_time) VALUES ($1, $2, $3, $4, $5)
					ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state, version = EXCLUDED.version
				`, networkId, server.NewId(), int16(arrival.state), arrival.version, now))
			})
			ended, err := DowngradeGraceDeleteEnded(ctx, networkId, downgradeTime)
			connect.AssertEqual(t, err, nil)
			if ended != arrival.ended {
				t.Fatalf("a log that is %s: the objects may go %t", arrival.state, ended)
			}
		}
	})
}

// A network whose plan ended and whose log is home is told that its files are still here for as long as its own store has
// not proven them: moving while a device says so, else held, never with a day. Once the days of what is left run, nothing
// is said of files any more.
func TestStorageHomeLimitsSayThatUnprovenFilesAreHere(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "payment_failed")
		mails.run(mails.start)
		limits := &sidecar.QuotaLimits{}
		say := func() *sidecar.QuotaPlanEnd { return NetworkPlanEndLimits(mails.ctx, mails.networkId, limits).PlanEnd }
		connect.AssertEqual(t, say() != nil && say().ByteCount == 4096, true)
		server.Tx(mails.ctx, func(tx server.PgTx) {
			Testing_SetNetworkLogMovedInTx(mails.ctx, tx, mails.networkId, mails.now)
		})
		said := say()
		if said == nil || said.State != sidecar.QuotaPlanEndStateHeld || said.DeleteTime != nil || said.ByteCount != 8192 || !said.EndTime.Equal(mails.start.Add(-time.Hour)) {
			t.Fatalf("its devices are told %+v", said)
		}
		mails.exec(`
			INSERT INTO network_storage_move (network_id, sidecar_id, client_id, move_id, state, waits_for, repo_count, moved_repo_count, byte_count, moved_byte_count, heard_time)
			VALUES ($1, $2, $3, $4, 'moving', '', 2, 0, 4096, 0, $5)
		`, mails.networkId, server.NewId(), server.NewId(), server.NewId(), server.NowUtc())
		connect.AssertEqual(t, say() != nil && say().State == sidecar.QuotaPlanEndStateMoving, true)
		mails.exec(`UPDATE network_quota_state SET grace_kind = 'lapse', grace_end_time = $2 WHERE network_id = $1`, mails.networkId, server.NowUtc().Add(90*testGraceDay))
		connect.AssertEqual(t, say() == nil, true)
	})
}
