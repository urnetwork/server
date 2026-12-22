//go:build sidecar_pending

package computet3

// The ledger's gauges on the private stack's PostgreSQL (DESIGN-COMPUTE §14.7): the settlement lag, which monitor
// reads as the ledger family's liveness, and the operation rows by state and age, published with none of them, with
// rows standing, and again once they are booked.

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

func TestComputeOpAgesPublishTheSettlementLag(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Now().UTC().Truncate(time.Second)
		rollup := newComputeT3Rollup(t3, now)
		publish := func() {
			t3.t.Helper()
			if err := controller.ComputeOpAgesPublish(rollup.env, t3.ctx); err != nil {
				t3.t.Fatal(err)
			}
		}
		check := func(lag float64, open float64, openCount float64, settledCount float64) {
			t3.t.Helper()
			for _, gauge := range []struct {
				name   string
				labels []string
				value  float64
			}{
				{"urnetwork_compute_settlement_lag_seconds", nil, lag},
				{"urnetwork_compute_op_oldest_seconds", []string{"settled"}, lag},
				{"urnetwork_compute_op_oldest_seconds", []string{"open"}, open},
				{"urnetwork_compute_ops", []string{"open"}, openCount},
				{"urnetwork_compute_ops", []string{"settled"}, settledCount},
			} {
				if value := rollup.metrics.Value(gauge.name, gauge.labels...); value != gauge.value {
					t3.t.Fatalf("%s %v is %v, want %v", gauge.name, gauge.labels, value, gauge.value)
				}
			}
		}
		publish()
		check(0, 0, 0, 0)

		ledger := newComputeT3Ledger(t3)
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(20), now.Add(-72*time.Hour), nil)
		insert := func(state model.ComputeOpState, start time.Time, settled time.Time) {
			t3.t.Helper()
			op := &model.ComputeOp{
				OpKey: server.NewId(), NetworkId: ledger.networkId, State: state, Kind: model.ComputeChargeKindInference,
				SubjectRef: server.NewId(), SidecarId: ledger.sidecarId, Provider: 1, StartTime: start,
				HoldNanoUsd: 1000, ReserveNanoUsd: 1000,
			}
			insertRow := model.ComputeOpInsertOpen
			if state == model.ComputeOpStateSettled {
				op.Outcome = &model.ComputeOpOutcome{Units: model.ComputeUnits{InputTokens: 10}, AmountNanoUsd: 1000,
					CostNanoUsd: 900, EndTime: settled, SettleTime: settled}
				insertRow = model.ComputeOpInsertSettled
			}
			if inserted, _, err := insertRow(rollup.env, t3.ctx, rollup.settings, op); err != nil || !inserted {
				t3.t.Fatalf("a %s row: %v %v", state, inserted, err)
			}
		}
		// the lag runs from the settlement, not from the call's start
		insert(model.ComputeOpStateSettled, now.Add(-time.Hour), now.Add(-90*time.Second))
		insert(model.ComputeOpStateSettled, now.Add(-2*time.Hour), now.Add(-30*time.Second))
		insert(model.ComputeOpStateOpen, now.Add(-5*time.Minute), time.Time{})
		publish()
		check(90, 300, 1, 2)

		if result := ledger.book(); result.BookedCount != 2 {
			t3.t.Fatalf("the booking: %+v", result)
		}
		publish()
		check(0, 300, 1, 0)
	})
}
