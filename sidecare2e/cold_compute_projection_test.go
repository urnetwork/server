//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An ordinary inference hold must distinguish an empty balance from a held projection.
package sidecare2e

import (
	"fmt"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// Exercises the first paid admission for an enrolled, unfunded network with cold Redis state.
func TestE2eUserDay4ColdComputeProjection(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		network := world.addNetwork(ctx, "day4-cold-balance", 2, nil)
		networkId := sidecar.Id(network.NetworkId)
		observer := world.client(network.Clients[1])

		balance, err := observer.Balance(ctx)
		if err != nil || balance == nil || balance.Version != 0 || balance.BalanceNanoUsd != 0 || balance.HeldNanoUsd != 0 || balance.AvailableNanoUsd != 0 {
			t.Fatalf("read the new network's zero compute balance: %+v, %v", balance, err)
		}
		before, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || before == nil || before.Present || before.Marked {
			t.Fatalf("the new network needs a cold compute projection: %+v, %v", before, err)
		}

		answer, err := world.holdInference(ctx, network.Owner(), directFixtureHold)
		if err != nil || answer == nil || answer.Admitted || answer.Refusal == nil || answer.OpKey == (sidecar.Id{}) {
			t.Fatalf("the new network's ordinary inference hold did not return a typed refusal: %+v, %v", answer, err)
		}
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		readErr := db.Tx(ctx, func(tx operator.DbTx) error {
			rows, err := computemodel.ComputeRebuildOpsInTx(world.env, ctx, tx, networkId)
			if err != nil {
				return err
			}
			if len(rows) != 0 {
				return fmt.Errorf("an empty ledger contained %d active operations", len(rows))
			}
			state, err := computemodel.ComputeOpStateInTx(world.env, ctx, tx, networkId, answer.OpKey)
			if err != nil {
				return err
			}
			if state != 0 {
				return fmt.Errorf("the refused hold left a durable operation in state %d", state)
			}
			indexRows, err := tx.Query(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_index
					WHERE indrelid = to_regclass('compute_op')
					  AND indexrelid = to_regclass('compute_op_pending_projection_drop')
					  AND indisvalid AND indpred IS NOT NULL
				)
			`)
			if err != nil {
				return err
			}
			defer indexRows.Close()
			if !indexRows.Next() {
				if err := indexRows.Err(); err != nil {
					return err
				}
				return fmt.Errorf("the pending compute projection index query returned no row")
			}
			var indexReady bool
			if err := indexRows.Scan(&indexReady); err != nil {
				return err
			}
			if !indexReady {
				return fmt.Errorf("the pending compute projection index is unavailable")
			}
			return nil
		}, operator.DbIsolationRepeatableRead, operator.DbReadOnly)
		if readErr != nil {
			t.Fatalf("empty-ledger admission returned %q; its durable projection read failed: %v", answer.Refusal.Reason, readErr)
		}
		if answer.Refusal.Reason != computeledger.ComputeRefusalBalance || answer.Refusal.RetryAfter != 0 {
			t.Fatalf("the empty rebuilt ledger did not return balance: %+v", answer.Refusal)
		}
		after, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || after == nil || !after.Present || after.Marked || after.BalanceNanoUsd() != 0 ||
			after.HoldsNanoUsd != 0 || after.AvailableNanoUsd() != 0 {
			t.Fatalf("verify the rebuilt empty compute projection: %+v, %v", after, err)
		}
		t.Log("The ordinary cold inference hold rebuilt an empty projection, returned balance, and left no operation.")
	})
}
