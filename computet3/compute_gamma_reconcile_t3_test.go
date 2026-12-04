//go:build sidecar_pending

package computet3

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

func TestReconcileSumsChargesNotRollups(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		day := time.Date(2026, time.November, 24, 0, 0, 0, 0, time.UTC)
		end := day.AddDate(0, 0, 1)
		if err := model.ComputeChargePartitionsEnsure(t3.env, t3.ctx, []time.Time{day, end}); err != nil {
			t.Fatal(err)
		}
		provider := int16(computeservice.ComputeProviderCodeEngy)
		networkId, sidecarId := sidecar.NewId(), sidecar.NewId()
		addCharge := func(at time.Time, amount int64, cost int64) {
			t.Helper()
			t3.mustExec(`INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, provider, units,
				amount_nano_usd, cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
				VALUES ($1, $2, $3, $4, $5, $6, '{}'::jsonb, $7, $8, 0, $9, $9, $9)`,
				sidecar.NewId(), networkId, int16(model.ComputeChargeKindInference), sidecar.NewId(), sidecarId, provider, amount, cost, at)
		}
		addCharge(day, 130, 65)
		addCharge(day.Add(time.Hour), 80, 40)
		addCharge(day.Add(2*time.Hour), -10, -5)
		addCharge(end, 200, 200)
		t3.mustExec(`INSERT INTO compute_charge_day (network_id, day, kind, sidecar_id, provider, input_tokens, output_tokens,
			cached_tokens, seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
			VALUES ($1, $2::date, $3, $4, $5, 0, 0, 0, 0, 0, 0, 200, 10, 3)`,
			networkId, day.Format(time.DateOnly), int16(model.ComputeChargeKindInference), sidecarId, provider)

		reconciler, err := computeservice.NewGammaReconciler(computeservice.ComputeReconcileReader{
			ChargeDays: func(ctx context.Context, start time.Time, end time.Time) ([]*model.ComputeProviderCostDay, error) {
				return model.ComputeProviderCostDays(t3.env, ctx, start, end)
			},
			RecordedPaymentDays: func(ctx context.Context, start time.Time, end time.Time) ([]model.ComputeProviderPaymentDay, error) {
				return []model.ComputeProviderPaymentDay{{Provider: provider, Day: day, PaidNanoUsd: 96}}, nil
			},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		read := func() computeservice.ComputeProviderReconcileDay {
			t.Helper()
			report, err := reconciler.Reconcile(t3.ctx, day)
			if err != nil || report == nil || len(report.Providers) != 1 {
				t.Fatalf("report %+v, error %v", report, err)
			}
			return report.Providers[0]
		}
		before := read()
		t3.mustExec(`UPDATE compute_charge_day SET amount_nano_usd = amount_nano_usd + $2 WHERE network_id = $1`, networkId, int64(1_000_000))
		after := read()
		if before.CostNanoUsd != 100 || before.PaidNanoUsd != 96 || before != after {
			t.Fatalf("before rollup edit %+v, after %+v", before, after)
		}
	})
}
