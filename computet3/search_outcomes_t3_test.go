//go:build sidecar_pending

package computet3

// Web search's outcomes, its day's reconciliation and its volume review on the private stores (SRCH-M13-09;
// DESIGN-COMPUTE §21.8, §21.10, compute-10, compute-11): computeservice's jobs over server's own adapters, so the take
// script's Lua runs on the test Redis and the reads of compute_search_outcome_hour, compute_charge, compute_lot,
// compute_account and compute_charge_day run on PostgreSQL 18.

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The signer's Day as the test sets it.
type t3ReconcileSigner struct {
	computeservice.SearchSignerClient
	day *protocol.SearchSignerDay
}

func (self *t3ReconcileSigner) Day(ctx context.Context, request *protocol.SearchSignerDayRequest) (*protocol.SearchSignerDay, error) {
	return &protocol.SearchSignerDay{
		DayS: request.GetDayS(), SettledCount: self.day.GetSettledCount(), SettledValue: self.day.GetSettledValue(),
		AttributedCount: self.day.GetAttributedCount(), AttributedValue: self.day.GetAttributedValue(),
	}, nil
}

func TestSearchOutcomesReconcileAndReviewOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)

		// two hours in {cmpo}: 01:00's closed long enough to move, 03:00's not yet
		closedHour := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
		openHour := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
		closedText, openText := strconv.FormatInt(closedHour.Unix(), 10), strconv.FormatInt(openHour.Unix(), 10)
		if err := t3.redis.HashSet(t3.ctx, computeservice.ComputeSearchOutcomesRedisKey(), map[string][]byte{
			closedText + ":ok": []byte("95"), closedText + ":timeout": []byte("6"), openText + ":ok": []byte("1"),
		}); err != nil {
			t.Fatal(err)
		}
		job, err := computeservice.NewComputeSearchOutcomesJob(&computeservice.ComputeSearchOutcomesJobArgs{
			ComputeSearchJobArgs: computeservice.ComputeSearchJobArgs{Env: t3.env, Clock: clock},
			Redis:                t3.redis,
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := job.Run(t3.ctx)
		if err != nil || len(result.Hours) != 1 || !result.Hours[0].Hour.Equal(closedHour) || !result.Hours[0].Pages {
			t.Fatalf("the job moved %+v (%v)", result, err)
		}
		fields, err := t3.redis.HashGetAll(t3.ctx, computeservice.ComputeSearchOutcomesRedisKey())
		if err != nil || len(fields) != 1 || string(fields[openText+":ok"]) != "1" {
			t.Fatalf("{cmpo} holds %v after the move (%v)", fields, err)
		}
		counts, err := model.ComputeSearchOutcomeHourOf(t3.env, t3.ctx, closedHour)
		if err != nil || counts[model.ComputeSearchOutcomeOk] != 95 || counts[model.ComputeSearchOutcomeTimeout] != 6 {
			t.Fatalf("the hour's rows are %v (%v)", counts, err)
		}
		review, err := job.FailureReview(t3.ctx, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
		if err != nil || review.Searches != 101 || review.Failed != 6 || review.Days[28].PagingHours != 1 {
			t.Fatalf("the month's review is %+v (%v)", review, err)
		}

		// the day before's three charges against the signer's three attributed settlements
		day := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
		t3.mustExec(model.ComputeChargePartitionStatement(day))
		networkId, sidecarId := sidecar.NewId(), sidecar.NewId()
		for i := 0; i < 3; i++ {
			minute := day.Add(time.Duration(10+i) * time.Hour)
			t3.mustExec(`
				INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, provider, units, amount_nano_usd,
					cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
				VALUES ($1, $2, $3, $4, $5, 8, '{"searches": 1}', 12000000, 10000000, 0, $6, $6, $6)
			`, sidecar.NewId(), networkId, int16(model.ComputeChargeKindWebSearch), sidecar.NewId(), sidecarId, minute)
		}
		reconcile, err := computeservice.NewComputeSearchReconcileDay(&computeservice.ComputeSearchReconcileArgs{
			Env:    t3.env,
			Signer: &t3ReconcileSigner{day: &protocol.SearchSignerDay{SettledCount: 3, SettledValue: 30_000, AttributedCount: 3, AttributedValue: 30_000}},
			Clock:  clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		reconciled, err := reconcile.Run(t3.ctx, day)
		if err != nil || !reconciled.Balanced || reconciled.Charges.Count != 3 || reconciled.Charges.CostNanoUsd != 30_000_000 || reconciled.MarkupNanoUsd != 6_000_000 {
			t.Fatalf("the day reconciled %+v (%v)", reconciled, err)
		}

		// a network first paid four days ago, at the new account's cap of 200 on each of its last three days
		today := now.Truncate(24 * time.Hour)
		t3.mustExec(`
			INSERT INTO compute_lot (lot_id, network_id, kind, market, market_ref, amount_nano_usd, remaining_nano_usd, create_time)
			VALUES ($1, $2, $3, $4, 'synthetic-checkout', 5000000000, 5000000000, $5)
		`, sidecar.NewId(), networkId, int16(model.ComputeLotKindPurchase), int16(model.ComputeMarketStripe), today.AddDate(0, 0, -4))
		for back := 1; back <= 3; back++ {
			t3.mustExec(`
				INSERT INTO compute_charge_day (network_id, day, kind, sidecar_id, provider, input_tokens, output_tokens, cached_tokens,
					seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
				VALUES ($1, $2::date, $3, $4, 8, 0, 0, 0, 0, 0, 200, 2400000000, 0, 200)
			`, networkId, today.AddDate(0, 0, -back).Format(time.DateOnly), int16(model.ComputeChargeKindWebSearch), sidecarId)
		}
		volume, err := computeservice.NewComputeSearchVolumeReview(&computeservice.ComputeSearchVolumeReviewArgs{Env: t3.env, Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		flags, err := volume.Run(t3.ctx)
		if err != nil || len(flags) != 1 || flags[0].NetworkId != networkId || len(flags[0].Days) != 3 {
			t.Fatalf("the review flagged %+v (%v)", flags, err)
		}
	})
}
