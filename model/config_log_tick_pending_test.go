//go:build sidecar_pending

package model

import (
	"context"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/task"
)

// §7.9's reap ticks at api (TEAM-M2-14), which need MG1's lease and bindings, and the ticks a downgrade's grace
// holds back, which need MG2's network_quota_state. The effects of the log's entries need MG1 too, an activation that
// they schedule among them; config_log_effects_release_test.go has them without it.

// The pending tick tasks of the network.
func testConfigLogTickTasks(t testing.TB, ctx context.Context, networkId server.Id) (tickTasks []*task.Task) {
	t.Helper()
	tickName := task.NewTaskTarget(AppendConfigLogTickTask).TargetFunctionName()
	for _, pending := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
		if pending.FunctionName == tickName && pending.ArgsJson == `{"network_id":"`+networkId.String()+`"}` {
			tickTasks = append(tickTasks, pending)
		}
	}
	return
}

// Every reap of a network in a minute schedules the one tick task of that network, a tick interval on, so
// their ids go in one tick; another network's reap has its own.
func TestConfigLogReapsCoalesceIntoOneTick(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newClientOwnerFixture(t)
		other := newClientOwnerFixture(t)
		before := server.NowUtc()
		for range 3 {
			ephemeral := newTestEphemeralClient(t, self, server.NowUtc())
			reaped, err := ReapEphemeralClient(self.ctx, ephemeral.clientId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, reaped, true)
		}
		otherEphemeral := newTestEphemeralClient(t, other, server.NowUtc())
		reaped, err := ReapEphemeralClient(other.ctx, otherEphemeral.clientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, reaped, true)

		tickTasks := testConfigLogTickTasks(t, self.ctx, self.networkId)
		connect.AssertEqual(t, len(tickTasks), 1)
		interval := DefaultConfigLogTickSettings().TickInterval
		connect.AssertEqual(t, !tickTasks[0].RunAt.Before(before.Add(interval-time.Second)), true)
		connect.AssertEqual(t, len(testConfigLogTickTasks(t, other.ctx, other.networkId)), 1)
	})
}

// A tick names a sidecar only once every client bound to it is inactive or gone: a reaped ephemeral client
// leaves its sidecar so, a live one or a second live client does not.
func TestReapedEphemeralSidecarsAreThoseWithNoLiveClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newClientOwnerFixture(t)
		bind := func(sidecarId server.Id, generation int64, clientId server.Id) {
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					self.ctx,
					`
						INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
						VALUES ($1, $2, $3, $4, $5, $6)
					`,
					sidecarId, generation, clientId, make([]byte, 32), []byte("synthetic binding "+clientId.String()), server.NowUtc(),
				))
			})
		}
		reapedSidecar := server.NewId()
		reapedClient := newTestEphemeralClient(t, self, server.NowUtc())
		bind(reapedSidecar, 1, reapedClient.clientId)
		liveSidecar := server.NewId()
		liveClient := newTestEphemeralClient(t, self, server.NowUtc())
		bind(liveSidecar, 1, liveClient.clientId)
		mixedSidecar := server.NewId()
		mixedOld := newTestEphemeralClient(t, self, server.NowUtc())
		mixedNew := newTestEphemeralClient(t, self, server.NowUtc())
		bind(mixedSidecar, 1, mixedOld.clientId)
		bind(mixedSidecar, 2, mixedNew.clientId)
		unbound := server.NewId()

		for _, clientId := range []server.Id{reapedClient.clientId, mixedOld.clientId} {
			reaped, err := ReapEphemeralClient(self.ctx, clientId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, reaped, true)
		}
		got := reapedEphemeralSidecars(self.ctx, []sidecar.Id{
			sidecar.Id(reapedSidecar), sidecar.Id(liveSidecar), sidecar.Id(mixedSidecar), sidecar.Id(unbound),
		})
		connect.AssertEqual(t, slices.Equal(got, []sidecar.Id{sidecar.Id(reapedSidecar)}), true)
	})
}

// A downgrade's grace freezes api's copy of the log at its tip (owner decision of 2026-12-08): while Community's rules
// hold at api, the tick tasks skip a network whose grace the pass has started, by GetNetworkAclHeads's own test
// (NetworkAclLogFrozenInGrace). A reap tick appends nothing to it, and its due activation waits, looked at again a
// recheck interval on, the tip as it stood; a network out of a grace gets its tick as before; once the grace ends the
// network gets both.
func TestConfigLogTicksSkipANetworkInAGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		tb.Cleanup(Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{MoveHome: true}))
		grace := func(networkId server.Id, in bool) {
			tb.Helper()
			testingLogMoved(tb, ctx, networkId)
			server.Tx(ctx, func(tx server.PgTx) {
				if in {
					connect.AssertEqual(tb, StartNetworkDowngradeGraceInTx(ctx, tx, networkId, server.NowUtc().Add(90*24*time.Hour)), true)
				} else {
					connect.AssertEqual(tb, clearDowngradeGraceInTx(ctx, tx, networkId), true)
				}
			})
			frozen, err := NetworkAclLogFrozenInGrace(ctx, networkId)
			connect.AssertEqual(tb, err, nil)
			connect.AssertEqual(tb, frozen, in)
		}
		// a network with an ephemeral device whose one client is gone, which a reap tick names
		reapable := func(label string) (*testConfigLogActivationNet, *sidecartest.AdmissionDevice) {
			tb.Helper()
			net := newTestConfigLogActivationNet(t)
			owner := net.Owner()
			device := net.Device(label+" ephemeral", owner.MemberId)
			net.MustLand(net.Sign(owner, bridge.SignedType_SIGNED_SIDECAR_ADMIT, net.Admission(device, nil, true, net.Clock().Now().Add(24*time.Hour).UnixMilli(), 0)))
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
						VALUES ($1, $2, $3, $4, $5, $6)
					`,
					server.Id(device.SidecarId), 1, server.NewId(), make([]byte, 32), []byte("synthetic binding "+label), server.NowUtc(),
				))
			})
			return net, device
		}
		tick := func(net *testConfigLogActivationNet) *AppendConfigLogTickResult {
			tb.Helper()
			result, err := appendConfigLogTickAt(ctx, net.sequencer, server.Id(net.NetworkId()), net.settings)
			connect.AssertEqual(tb, err, nil)
			net.Sync()
			return result
		}
		ticked := func(name string, net *testConfigLogActivationNet, device *sidecartest.AdmissionDevice) {
			tb.Helper()
			result := tick(net)
			if result.N == nil {
				tb.Fatalf("%s: no tick: %+v", name, result)
			}
			if verdict := net.VerdictAt(*result.N); !verdict.Accepted() || verdict.Kind != bridge.AuthEntryKindTick {
				tb.Fatalf("%s: the tick at %d: %v", name, *result.N, verdict.Refusal)
			}
			connect.AssertEqual(tb, net.Row(device).GetRevokedAt(), *result.N)
		}
		skipped := func(name string, net *testConfigLogActivationNet, device *sidecartest.AdmissionDevice) {
			tb.Helper()
			tip := net.Tip().GetVersion()
			if result := tick(net); result.N != nil || result.More {
				tb.Fatalf("%s: a tick in a grace: %+v", name, result)
			}
			connect.AssertEqual(tb, net.Tip().GetVersion(), tip)
			connect.AssertEqual(tb, net.Row(device).GetRevokedAt(), uint64(0))
		}

		inGrace, inGraceDevice := reapable("in a grace")
		outOfGrace, outOfGraceDevice := reapable("out of a grace")
		grace(server.Id(inGrace.NetworkId()), true)
		skipped("in a grace", inGrace, inGraceDevice)
		ticked("out of a grace", outOfGrace, outOfGraceDevice)
		grace(server.Id(inGrace.NetworkId()), false)
		ticked("after the grace", inGrace, inGraceDevice)

		// an activation due in a grace waits a recheck interval, and lands once the grace ends
		net := newTestConfigLogActivationNet(t)
		phone := net.Device("owner phone", net.Owner().MemberId)
		proposalId := net.ProposeByRecovery(net.ownerKey(), phone)
		net.waitUntil(net.mustSchedule(proposalId))
		grace(server.Id(net.NetworkId()), true)
		tip := net.Tip().GetVersion()
		waiting := net.run(proposalId)
		if waiting.N != nil || waiting.RunAt == nil || !waiting.RunAt.Equal(net.Clock().Now().Add(net.settings.ActivationRecheckInterval)) {
			tb.Fatalf("an activation in a grace: %+v", waiting)
		}
		connect.AssertEqual(tb, net.Tip().GetVersion(), tip)
		connect.AssertEqual(tb, net.Admitted(phone), false)
		grace(server.Id(net.NetworkId()), false)
		if activated := net.run(proposalId); activated.N == nil || activated.RunAt != nil || !net.Admitted(phone) {
			tb.Fatalf("the activation after the grace: %+v", activated)
		}
	})
}

// A recovery whose activation was never scheduled, as after a kill between its entry and the schedule or a database
// away for that moment (QD-745): no other signature may ever come, in a network of one person none can, so the effects
// task the append owes schedules it, at its window's end. A run that already walked the entry schedules nothing more; a
// fresh process's does, and makes no second task; and a proposal that closed meanwhile is scheduled by nobody.
func TestTheEffectsScheduleAnActivationTheAppendLost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		net := newTestConfigLogActivationNet(t)
		networkId := server.Id(net.NetworkId())
		owner := net.Owner()
		key := net.ownerKey()
		phoneId := net.ProposeByRecovery(key, net.Device("owner phone", owner.MemberId))
		// the append's own schedule goes nowhere
		due := net.mustSchedule(phoneId)
		functionName := task.NewTaskTarget(AppendConfigLogActivationTask).TargetFunctionName()
		read := func() map[string]time.Time {
			tasks := map[string]time.Time{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT run_once_key, run_at FROM pending_task WHERE function_name = $1`, functionName)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var key string
						var runAt time.Time
						server.Raise(result.Scan(&key, &runAt))
						tasks[key] = runAt
					}
				})
			})
			return tasks
		}
		taskKey := func(proposalId []byte) string {
			return task.RunOnce("config_log_activation", networkId, hex.EncodeToString(proposalId)).String()
		}
		apply := func(sequencer *ConfigLogSequencer) {
			t.Helper()
			result, err := ApplyConfigLogEffects(ctx, sequencer, networkId, DefaultConfigLogEffectsSettings())
			if err != nil || result.Through != net.Tip().GetVersion() {
				t.Fatalf("the effects: %+v, %v", result, err)
			}
		}
		fresh := func() *ConfigLogSequencer {
			settings := DefaultConfigLogSettings()
			settings.Clock = net.Clock()
			return NewConfigLogSequencer(net.cluster, settings, nil)
		}
		if tasks := read(); len(tasks) != 0 {
			t.Fatalf("before the effects: %v", tasks)
		}
		worker := fresh()
		apply(worker)
		if tasks := read(); len(tasks) != 1 || !tasks[taskKey(phoneId)].Equal(due) {
			t.Fatalf("after the effects: %v, not one at %s", tasks, due)
		}

		// the task went and the worker walked the entry: it owes nothing more, a fresh process schedules it once
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE function_name = $1`, functionName))
		})
		apply(worker)
		if tasks := read(); len(tasks) != 0 {
			t.Fatalf("a run that walked nothing scheduled %v", tasks)
		}
		apply(fresh())
		apply(fresh())
		if tasks := read(); len(tasks) != 1 || !tasks[taskKey(phoneId)].Equal(due) {
			t.Fatalf("after two fresh processes: %v", tasks)
		}

		// a second one, vetoed before any run saw it
		tabletId := net.ProposeByRecovery(key, net.Device("owner tablet", owner.MemberId))
		net.MustLand(net.Sign(owner, bridge.SignedType_SIGNED_RECOVERY_VETO, net.RecoveryVeto(tabletId)))
		apply(worker)
		if tasks := read(); len(tasks) != 1 {
			t.Fatalf("a vetoed proposal is scheduled: %v", tasks)
		}
	})
}
