//go:build sidecar_pending

package model

// The day a network's plan ended (network_plan_end_model.go; owner decision 1504), under -tags sidecar_pending through
// .stack/server-test.sh, since network_plan_end is a pending group's.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// What a test reads of a network's row: chosen "yes", "no" or "unknown".
type testingPlanEnd struct {
	planEndTime *time.Time
	chosen      string
	unpaidTime  *time.Time
}

// One run at now whose market answers reason for the network, and nothing for any other, then the network's row, nil for
// none.
func testingPlanEndAfterPass(t testing.TB, ctx context.Context, now time.Time, networkId server.Id, reason string) (end *testingPlanEnd) {
	t.Helper()
	_, err := RunNetworkPlanEndPass(ctx, now, nil, nil, func(ctx context.Context, askedId server.Id) (string, error) {
		if askedId != networkId {
			return "", nil
		}
		return reason, nil
	})
	connect.AssertEqual(t, err, nil)
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT plan_end_time, CASE WHEN chosen THEN 'yes' WHEN NOT chosen THEN 'no' ELSE 'unknown' END, unpaid_time
			FROM network_plan_end
			WHERE network_id = $1
		`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				end = &testingPlanEnd{}
				server.Raise(result.Scan(&end.planEndTime, &end.chosen, &end.unpaidTime))
			}
		})
	})
	return
}

func requirePlanEnd(t testing.TB, end *testingPlanEnd, planEndTime *time.Time, chosen string, unpaidTime *time.Time) {
	t.Helper()
	same := func(a *time.Time, b *time.Time) bool {
		return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
	}
	if end == nil || !same(end.planEndTime, planEndTime) || end.chosen != chosen || !same(end.unpaidTime, unpaidTime) {
		t.Fatalf("the row = %+v, want an end at %v, chosen %s, unpaid since %v", end, planEndTime, chosen, unpaidTime)
	}
}

// The network's compute plan in state since updateTime.
func testingPlanEndTier(ctx context.Context, networkId server.Id, state sidecarmodel.ComputeTierState, updateTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, $4, $5, $5, $6, $5)
				ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state, update_time = EXCLUDED.update_time
			`,
			networkId,
			int16(sidecarmodel.ComputeTierLevelMini),
			int16(sidecarmodel.ComputeMarketStripe),
			"sub_plan_end_"+networkId.String(),
			updateTime,
			int16(state),
		))
	})
}

// A fallen Pro keeps its end and what the market says of it; a new plan ends the row, and so do an empty store and the
// network's deletion.
func TestNetworkPlanEndOfPro(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		// what Postgres keeps of a time
		now := server.NowUtc().Truncate(time.Microsecond)
		endTime := now.Add(-time.Hour)
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, networkId, endTime.AddDate(0, -1, 0), endTime)
		testingStorageChargeStored(ctx, networkId, 4096)
		lapsedId, emptyId := testingSidecarLimitNetwork(t, ctx), testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, lapsedId, endTime.AddDate(0, -1, 0), endTime)
		testingStorageChargeStored(ctx, lapsedId, 4096)
		testingAddProSubscriptionBalance(ctx, emptyId, endTime.AddDate(0, -1, 0), endTime)
		testingStorageChargeStored(ctx, emptyId, 0)

		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, now, networkId, ""), &endTime, "unknown", &now)
		connect.AssertEqual(t, testingPlanEndAfterPass(t, ctx, now, emptyId, "") == nil, true)

		// the day of the first run stays, and the market's answer is written once
		later := now.Add(time.Hour)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, later, networkId, "customer_cancel"), &endTime, "yes", &now)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, later, networkId, "payment_failed"), &endTime, "yes", &now)

		// Pro again
		testingAddProSubscriptionBalance(ctx, networkId, now, now.AddDate(0, 1, 0))
		connect.AssertEqual(t, testingPlanEndAfterPass(t, ctx, later, networkId, "") == nil, true)
		// and again without it, a later end
		againTime := now.AddDate(0, 1, 0)
		afterTime := againTime.Add(time.Hour)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, afterTime, networkId, ""), &againTime, "unknown", &afterTime)

		testingStorageChargeStored(ctx, networkId, 0)
		connect.AssertEqual(t, testingPlanEndAfterPass(t, ctx, afterTime, networkId, "") == nil, true)

		// a deleted network's row goes with it
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, afterTime, lapsedId, ""), &endTime, "no", &now)
		if removed, _ := RemoveNetwork(ctx, lapsedId, nil); !removed {
			t.Fatal("the network did not go")
		}
		rows := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_plan_end WHERE network_id = $1`, lapsedId).Scan(&rows))
		})
		connect.AssertEqual(t, rows, 0)
	})
}

// A reason that no market gives within its day counts as not chosen, the longer time.
func TestNetworkPlanEndWithoutAReasonIsNotChosen(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		endTime := now.Add(-time.Hour)
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingAddProSubscriptionBalance(ctx, networkId, endTime.AddDate(0, -1, 0), endTime)
		testingStorageChargeStored(ctx, networkId, 4096)

		readMax := DefaultDowngradeGraceSettings().KindReadMax
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, now, networkId, DowngradeGraceEndReasonUnknown), &endTime, "unknown", &now)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, endTime.Add(readMax-time.Minute), networkId, ""), &endTime, "unknown", &now)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, endTime.Add(readMax), networkId, "customer_cancel"), &endTime, "no", &now)
	})
}

// A compute plan that was set to end is the person's choice only where the market says so, one whose payment failed
// isn't, and the Pro that a compute plan brought ends a day after it.
func TestNetworkPlanEndOfAComputePlan(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		graceEndTime := now.Add(ProGrantGrace)
		chosenId, failedId := testingSidecarLimitNetwork(t, ctx), testingSidecarLimitNetwork(t, ctx)
		for _, networkId := range []server.Id{chosenId, failedId} {
			testingStorageChargeStored(ctx, networkId, 4096)
			testingAddProSubscriptionBalance(ctx, networkId, now.AddDate(0, -1, 0), graceEndTime)
		}
		// its renewal is off, on again, and off
		testingPlanEndTier(ctx, chosenId, sidecarmodel.ComputeTierStateEnding, now.Add(-3*time.Hour))
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, now.Add(-3*time.Hour), chosenId, "customer_cancel"), nil, "unknown", nil)
		testingPlanEndTier(ctx, chosenId, sidecarmodel.ComputeTierStateActive, now.Add(-2*time.Hour))
		connect.AssertEqual(t, testingPlanEndAfterPass(t, ctx, now.Add(-2*time.Hour), chosenId, "") == nil, true)
		testingPlanEndTier(ctx, chosenId, sidecarmodel.ComputeTierStateEnding, now.Add(-time.Hour))
		testingPlanEndTier(ctx, failedId, sidecarmodel.ComputeTierStateRetry, now.Add(-time.Hour))
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, now.Add(-time.Hour), chosenId, ""), nil, "unknown", nil)

		// both plans end, and Pro runs one day more
		testingPlanEndTier(ctx, chosenId, sidecarmodel.ComputeTierStateEnded, now)
		testingPlanEndTier(ctx, failedId, sidecarmodel.ComputeTierStateEnded, now)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, now.Add(time.Hour), chosenId, ""), nil, "unknown", nil)
		connect.AssertEqual(t, testingPlanEndAfterPass(t, ctx, now.Add(time.Hour), failedId, "") == nil, true)

		after := graceEndTime.Add(time.Hour)
		reasons := map[server.Id]string{chosenId: "customer_cancel", failedId: "billing_retry_exhausted"}
		_, err := RunNetworkPlanEndPass(ctx, after, nil, nil, func(ctx context.Context, networkId server.Id) (string, error) {
			return reasons[networkId], nil
		})
		connect.AssertEqual(t, err, nil)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, after, chosenId, "payment_failed"), &graceEndTime, "yes", &after)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, after, failedId, "customer_cancel"), &graceEndTime, "no", &after)

		// the plan runs again
		testingPlanEndTier(ctx, chosenId, sidecarmodel.ComputeTierStateActive, after)
		connect.AssertEqual(t, testingPlanEndAfterPass(t, ctx, after, chosenId, "") == nil, true)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, after, failedId, ""), &graceEndTime, "no", &after)
	})
}

// A market that hangs takes its own time alone, and the rest are asked by the next run.
func TestNetworkPlanEndReasonsHaveATimeOfTheirOwn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		networkIds := []server.Id{}
		for index := range 3 {
			networkId := testingSidecarLimitNetwork(t, ctx)
			endTime := now.Add(-time.Duration(3-index) * time.Hour)
			testingAddProSubscriptionBalance(ctx, networkId, endTime.AddDate(0, -1, 0), endTime)
			testingStorageChargeStored(ctx, networkId, 4096)
			networkIds = append(networkIds, networkId)
		}
		settings := DefaultNetworkPlanEndSettings()
		settings.ReasonTimeout, settings.ReasonMaxTime = 50*time.Millisecond, 10*time.Second
		asked := []server.Id{}
		result, err := RunNetworkPlanEndPass(ctx, now, settings, nil, func(ctx context.Context, networkId server.Id) (string, error) {
			asked = append(asked, networkId)
			if networkId == networkIds[0] {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "customer_cancel", nil
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, asked, networkIds)
		connect.AssertEqual(t, result.ReasonCount, 2)

		// with no time for all of them, the first is asked and the others wait
		settings.ReasonTimeout, settings.ReasonMaxTime = time.Minute, 50*time.Millisecond
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_plan_end SET chosen = NULL`))
		})
		asked = nil
		result, err = RunNetworkPlanEndPass(ctx, now, settings, nil, func(ctx context.Context, networkId server.Id) (string, error) {
			asked = append(asked, networkId)
			<-ctx.Done()
			return "", ctx.Err()
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, asked, networkIds[:1])
		connect.AssertEqual(t, result.ReasonCount, 0)
	})
}

// While credit pays, no day runs; the days start over each time it runs out.
func TestNetworkPlanEndCountsFromWhenNothingPays(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingStorageChargeStored(ctx, networkId, 4096)
		testingPlanEndTier(ctx, networkId, sidecarmodel.ComputeTierStateEnded, now)
		testingStorageChargeAccount(ctx, networkId, sidecarmodel.ComputeAccountStateActive)
		testingStorageChargeSettled(ctx, networkId, 1_000_000_000)

		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, now, networkId, ""), &now, "unknown", nil)
		emptyTime := now.AddDate(0, 6, 0)
		testingStorageChargeSettled(ctx, networkId, 0)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, emptyTime, networkId, ""), &now, "no", &emptyTime)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, emptyTime.Add(time.Hour), networkId, ""), &now, "no", &emptyTime)
		testingStorageChargeSettled(ctx, networkId, 1)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, emptyTime.Add(2*time.Hour), networkId, ""), &now, "no", nil)
		// a balance that a suspended account can't spend pays for nothing
		suspendedTime := emptyTime.Add(3 * time.Hour)
		testingStorageChargeAccount(ctx, networkId, sidecarmodel.ComputeAccountStateSuspended)
		requirePlanEnd(t, testingPlanEndAfterPass(t, ctx, suspendedTime, networkId, ""), &now, "no", &suspendedTime)
	})
}
