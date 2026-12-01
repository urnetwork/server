//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// CTEST-M12-05 exercises concurrent ledger admissions and settlement across two
// networks. Only the disrupted network's compute projection keys are cleared.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server/sidecart3"
)

// A worker keeps the admitted operation key across the disruption boundary.
type computeLedgerWorker struct {
	device     *sidecart3.T3Device
	amount     int64
	settlement *computeledger.ComputeSettleRequest
}

// Releases the workers together for a phase, joining them before moving on.
func runComputeLedgerWorkers(workers []*computeLedgerWorker, step func(*computeLedgerWorker) error) error {
	var group sync.WaitGroup
	start := make(chan struct{})
	failures := make([]error, len(workers))
	for index, worker := range workers {
		group.Go(func() {
			<-start
			if err := step(worker); err != nil {
				failures[index] = fmt.Errorf("%s: %w", worker.device.Name, err)
			}
		})
	}
	close(start)
	group.Wait()
	return errors.Join(failures...)
}

// Reads the cold-store evidence through the device's normal API after booking.
func (self *computeLedgerWorld) checkRecoveredLedger(ctx context.Context, network *WorldNetwork, lot *computemodel.ComputeLot, spent int64, operationKeys map[sidecar.Id]int64) {
	self.t.Helper()
	client := self.client(network.Owner())
	remaining := lot.AmountNanoUsd - spent
	balance, err := client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != remaining || balance.AvailableNanoUsd != remaining ||
		balance.HeldNanoUsd != 0 || balance.Version != 2 {
		self.t.Fatalf("%s's reconciled balance: %+v, %v, want %d", network.Name, balance, err, remaining)
	}
	statement, err := client.Statement(ctx, lot.CreateTime.UTC().Format("2006-01"))
	if err != nil || len(statement.Lots) != 1 || statement.Lots[0].LotId != lot.LotId || statement.Lots[0].RemainingNanoUsd != remaining {
		self.t.Fatalf("%s's statement: %+v, %v", network.Name, statement, err)
	}
	charges, err := client.Charges(ctx, "")
	if err != nil || len(charges.Charges) != len(operationKeys) || charges.NextCursor != "" {
		self.t.Fatalf("%s's charges: %+v, %v", network.Name, charges, err)
	}
	for _, row := range charges.Charges {
		charge := row.Charge
		want, found := operationKeys[charge.ChargeId]
		if !found || charge.Kind != sidecar.ComputeChargeKindInference || charge.AmountNanoUsd != want {
			self.t.Fatalf("%s's charge %s: %+v", network.Name, charge.ChargeId, charge)
		}
		delete(operationKeys, charge.ChargeId)
	}
}

// Takes concurrent holds, loses one network's Redis projection while the
// broker is stopped, and replays each settlement across the restart. Both
// networks must reconcile to the same balances, lot draws and operation totals.
func TestComputeLedgerConcurrencyWithRedisLoss(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		control := world.addNetwork(ctx, "compute-control", 2, nil)
		disrupted := world.addNetwork(ctx, "compute-disrupted", 2, nil)
		networks := []*WorldNetwork{control, disrupted}
		credits := 20 * computeLedgerCredit
		amounts := []int64{2 * computeLedgerCredit, 3 * computeLedgerCredit}
		spent := amounts[0] + amounts[1]
		lots := make(map[sidecar.Id]*computemodel.ComputeLot)
		workers := []*computeLedgerWorker{}
		for _, network := range networks {
			networkId := sidecar.Id(network.NetworkId)
			lots[networkId] = world.paidLot(ctx, networkId, credits)
			for index, device := range network.Clients {
				workers = append(workers, &computeLedgerWorker{device: device, amount: amounts[index]})
			}
		}
		if err := runComputeLedgerWorkers(workers, func(worker *computeLedgerWorker) (err error) {
			worker.settlement, err = world.prepareInference(ctx, worker.device, worker.amount)
			return err
		}); err != nil {
			world.FailProgress(t, "prepare concurrent holds", err, nil)
		}
		for _, worker := range workers {
			world.clock.AdvanceTo(worker.settlement.Outcome.EndTime)
		}
		for _, network := range networks {
			projection, err := computemodel.ComputeProjectionRead(world.env, ctx, sidecar.Id(network.NetworkId))
			if err != nil || !projection.Present || projection.HoldsNanoUsd != spent || projection.UnsettledNanoUsd != 0 {
				t.Fatalf("%s's projection before Redis loss: %+v, %v", network.Name, projection, err)
			}
		}

		if err := world.Stop(worldBlockComputeLedger); err != nil {
			world.FailProgress(t, "stop the compute broker", err, nil)
		}
		disruptedId := sidecar.Id(disrupted.NetworkId)
		if err := world.clearLedgerProjection(ctx, disrupted); err != nil {
			t.Fatalf("remove the disrupted network's projection: %v", err)
		}
		projection, err := computemodel.ComputeProjectionRead(world.env, ctx, disruptedId)
		if err != nil || projection.Present {
			t.Fatalf("disrupted projection after Redis loss: %+v, %v", projection, err)
		}
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.FailProgress(t, "restart the compute broker", err, nil)
		}
		if err := runComputeLedgerWorkers(workers, func(worker *computeLedgerWorker) error {
			return world.reportInference(ctx, worker.settlement, worker.settlement.NetworkId != disruptedId)
		}); err != nil {
			world.FailProgress(t, "settle and replay after Redis loss", err, nil)
		}
		// A new hold must rebuild first, then see the unbooked settlements.
		hold, err := world.holdInference(ctx, disrupted.Owner(), credits-spent+1)
		if err != nil || hold.Admitted || hold.Refusal == nil || hold.Refusal.Reason != computeledger.ComputeRefusalBalance {
			t.Fatalf("admission after Redis loss: %+v, %v, want a balance refusal", hold, err)
		}
		projection, err = computemodel.ComputeProjectionRead(world.env, ctx, disruptedId)
		if err != nil || !projection.Present || projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != spent {
			t.Fatalf("the rebuilt projection has %+v, %v", projection, err)
		}

		// The two networks can hash to the same shard. Book each shard once.
		counts := map[int16]int{}
		for _, worker := range workers {
			counts[computemodel.ComputeOpShard(world.settings, worker.settlement.NetworkId)]++
		}
		for _, network := range networks {
			networkId := sidecar.Id(network.NetworkId)
			shard := computemodel.ComputeOpShard(world.settings, networkId)
			if count, exists := counts[shard]; exists {
				world.book(ctx, networkId, count)
				world.book(ctx, networkId, 0)
				delete(counts, shard)
			}
		}
		for _, network := range networks {
			networkId := sidecar.Id(network.NetworkId)
			chargeAmounts := map[sidecar.Id]int64{}
			for _, worker := range workers {
				if worker.settlement.NetworkId == networkId {
					chargeAmounts[worker.settlement.OpKey] = worker.amount
				}
			}
			world.checkRecoveredLedger(ctx, network, lots[networkId], spent, chargeAmounts)
			after, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
			if err != nil || !after.Present || after.SettledNanoUsd != credits-spent || after.HoldsNanoUsd != 0 || after.UnsettledNanoUsd != 0 {
				t.Fatalf("%s's projection after booking: %+v, %v", network.Name, after, err)
			}
		}
	})
}

// Deletes just the test network's projection, unbooked map, and enrolled devices' budget lines.
func (self *computeLedgerWorld) clearLedgerProjection(ctx context.Context, network *WorldNetwork) error {
	redis, err := self.env.Redis()
	if err != nil {
		return err
	}
	networkId := sidecar.Id(network.NetworkId)
	projectionKey := computemodel.ComputeProjectionKey(networkId)
	keys := []string{projectionKey, projectionKey + ":u"}
	for _, device := range network.Clients {
		keys = append(keys, computemodel.ComputeBudgetKey(networkId, device.Sidecar().Identity().SidecarId))
	}
	return redis.Delete(ctx, keys)
}
