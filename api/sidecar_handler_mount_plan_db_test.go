//go:build sidecar_pending

package api

// What the plan sheet is told of a network's plan (planCaller), read on Postgres.

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/handler"
)

// A network with no Pro, plan or Team is told so while its log is hosted, where nothing marks it as one that keeps its
// own storage: the sheet marked no plan as its own. One that pays is not.
func TestComputeApiPlanCallerTellsOfANetworkWithNoPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		freeId, proId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, freeId, "plan-sheet-"+freeId.String(), server.NewId())
		model.Testing_CreateNetwork(ctx, proId, "plan-sheet-"+proId.String(), server.NewId())
		if err := model.Testing_HoldNetworkLog(ctx, freeId); err != nil {
			tb.Fatal(err)
		}
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
				NetworkId: proId, Pro: true, StartTime: now.Add(-time.Hour), EndTime: now.Add(time.Hour),
				StartBalanceByteCount: 1024, BalanceByteCount: 1024,
			})
		})
		mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
		for _, network := range []struct {
			networkId server.Id
			tier      model.NetworkTier
		}{
			{freeId, model.NetworkTierFree}, {proId, model.NetworkTierPro},
		} {
			caller := &handler.ComputeApiCaller{NetworkId: network.networkId}
			if refusal := mount.planCaller(ctx, caller); refusal != nil || caller.NetworkTier != string(network.tier) || caller.Community || caller.Team {
				tb.Errorf("the plan sheet is told %+v (%+v) of a network on %s", caller, refusal, network.tier)
			}
		}
	})
}
