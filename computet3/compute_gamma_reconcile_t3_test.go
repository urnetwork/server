//go:build sidecar_pending

package computet3

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

func TestReconcileSumsChargesNotRollups(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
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
		t3.mustExec(`UPDATE compute_charge SET overrun_nano_usd=7 WHERE network_id=$1 AND amount_nano_usd>0`, networkId)
		t3.mustExec(`INSERT INTO compute_charge_day (network_id, day, kind, sidecar_id, provider, input_tokens, output_tokens,
			cached_tokens, seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
			VALUES ($1, $2::date, $3, $4, $5, 0, 0, 0, 0, 0, 0, 200, 10, 3)`,
			networkId, day.Format(time.DateOnly), int16(model.ComputeChargeKindInference), sidecarId, provider)
		paid, err := model.ComputePaymentInsert(t3.env, t3.ctx, &model.ComputePayment{
			PaymentId: sidecar.NewId(), Provider: provider, Method: model.ComputePaymentMethodGamma, AmountNanoUsd: 96,
			Reference: "fixture-payment", RecordedBy: "fixture-operator", Reason: "fixture funding", PaidTime: day, RecordTime: end,
		}, computeT3TreasuryTextMax)
		if err != nil || !paid {
			t.Fatalf("recorded payment %v, error %v", paid, err)
		}

		reconciler, err := computeservice.NewGammaReconciler(computeservice.ComputeReconcileReader{
			ChargeDays: func(ctx context.Context, start time.Time, end time.Time) ([]*model.ComputeProviderCostDay, error) {
				return model.ComputeProviderCostDays(t3.env, ctx, start, end)
			},
			RecordedPaymentDays: func(ctx context.Context, start time.Time, end time.Time) ([]model.ComputeProviderPaymentDay, error) {
				return model.ComputeRecordedPaymentDays(t3.env, ctx, start, end)
			},
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		read := func() computeservice.ComputeProviderReconcileDay {
			t.Helper()
			report, err := reconciler.Reconcile(t3.ctx, day, end)
			if err != nil || report == nil || len(report.Providers) != 1 {
				t.Fatalf("report %+v, error %v", report, err)
			}
			return report.Providers[0]
		}
		before := read()
		t3.mustExec(`UPDATE compute_charge_day SET amount_nano_usd = amount_nano_usd + $2 WHERE network_id = $1`, networkId, int64(1_000_000))
		after := read()
		if before.CostNanoUsd != 100 || before.PaidNanoUsd != 96 || before.OverrunCount != 2 || before.OverrunNanoUsd != 14 || before != after {
			t.Fatalf("before rollup edit %+v, after %+v", before, after)
		}
	})
}

func TestReconcileReadsRecordedPaymentDays(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		day := time.Date(2026, time.November, 24, 0, 0, 0, 0, time.UTC)
		end := day.AddDate(0, 0, 1)
		westernTime := time.FixedZone("fixture-west", int(-5*time.Hour/time.Second))
		first, second := int16(computeservice.ComputeProviderCodeChutes), int16(computeservice.ComputeProviderCodeEngy)
		record := func(provider int16, method model.ComputePaymentMethod, reference string, paidAt time.Time, amount int64) *model.ComputePayment {
			t.Helper()
			payment := &model.ComputePayment{
				PaymentId: sidecar.NewId(), Provider: provider, Method: method, AmountNanoUsd: amount,
				Reference: reference, RecordedBy: "fixture-operator", Reason: "fixture funding", PaidTime: paidAt,
				RecordTime: paidAt.Add(time.Hour),
			}
			if wrote, err := model.ComputePaymentInsert(t3.env, t3.ctx, payment, computeT3TreasuryTextMax); err != nil || !wrote {
				t.Fatalf("record %s: wrote %v, error %v", reference, wrote, err)
			}
			return payment
		}
		usd := model.ComputeCreditNanoUsd
		card := record(first, model.ComputePaymentMethodCard, "fixture-card", day.In(westernTime), usd+3)
		tao := record(first, model.ComputePaymentMethodTao, "fixture-tao", day.Add(time.Hour), 2*usd+31)
		record(first, model.ComputePaymentMethodUsdc, "fixture-usdc", end.Add(-time.Microsecond), 3*usd+200)
		record(second, model.ComputePaymentMethodGamma, "fixture-gamma", day.Add(2*time.Hour), 4*usd+7)
		before := record(first, model.ComputePaymentMethodCard, "fixture-before", day.Add(-time.Microsecond), 9*usd+77)
		record(first, model.ComputePaymentMethodTao, "fixture-end", end.In(westernTime), 8*usd+5)
		duplicate := *card
		duplicate.PaymentId = sidecar.NewId()
		if wrote, err := model.ComputePaymentInsert(t3.env, t3.ctx, &duplicate, computeT3TreasuryTextMax); err != nil || wrote {
			t.Fatalf("repeat payment: wrote %v, error %v", wrote, err)
		}

		want := []model.ComputeProviderPaymentDay{
			{Provider: first, Day: day, PaidNanoUsd: 6*usd + 234},
			{Provider: second, Day: day, PaidNanoUsd: 4*usd + 7},
		}
		check := func(start time.Time, end time.Time, want []model.ComputeProviderPaymentDay) {
			t.Helper()
			got, err := model.ComputeRecordedPaymentDays(t3.env, t3.ctx, start, end)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("payments in [%v, %v): %+v, want %+v, error %v", start, end, got, want, err)
			}
		}
		check(day.In(westernTime), end.In(westernTime), want)
		if wrote, err := model.ComputePaymentCredit(t3.env, t3.ctx, tao.PaymentId, usd+5, end.Add(2*time.Hour)); err != nil || !wrote {
			t.Fatalf("late credit: wrote %v, error %v", wrote, err)
		}
		if wrote, err := model.ComputePaymentCredit(t3.env, t3.ctx, before.PaymentId, 5*usd, day.Add(3*time.Hour)); err != nil || !wrote {
			t.Fatalf("credit against the prior day: wrote %v, error %v", wrote, err)
		}
		check(day, end, want)
		check(day, end.AddDate(0, 0, 1), []model.ComputeProviderPaymentDay{
			want[0],
			{Provider: first, Day: end, PaidNanoUsd: 8*usd + 5},
			want[1],
		})
		if got, err := model.ComputeRecordedPaymentDays(t3.env, t3.ctx, day.Add(time.Hour), end); !errors.Is(err, model.ErrComputePaymentArgs) || got != nil {
			t.Fatalf("partial day: payments %+v, error %v", got, err)
		}

		overflowDay := end.AddDate(0, 0, 1)
		record(first, model.ComputePaymentMethodCard, "fixture-large", overflowDay, math.MaxInt64)
		record(first, model.ComputePaymentMethodCard, "fixture-overflow", overflowDay, 1)
		if got, err := model.ComputeRecordedPaymentDays(t3.env, t3.ctx, overflowDay, overflowDay.AddDate(0, 0, 1)); err == nil || got != nil {
			t.Fatalf("daily overflow: payments %+v, error %v", got, err)
		}
	})
}
