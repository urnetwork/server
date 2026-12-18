//go:build sidecar_pending

// D-CACHE-25's served sums on the real store (DESIGN-SECOND-PASS.md entry 25 §50.11; CACHE-20's "the check reads sums
// per model and the bill"): model.ComputeServedCachedTokenSums sums a month's kind 1 charges' cached tokens per provider
// and catalog id across networks, leaving out refunds, other kinds, charges outside the month and charges that name no
// model or provider; computeservice's check reads those sums against computetest's fake seller bill and confirms each
// model's billed price.
package computet3

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Compare monthly charges across networks with the seller's per-model bill.
func TestComputeServedCachedTokenSumsFeedTheCachedPriceCheck(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		month := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
		end := month.AddDate(0, 1, 0)
		days := []time.Time{month.AddDate(0, 0, -1), month, month.AddDate(0, 0, 14), end.AddDate(0, 0, -1), end}
		if err := model.ComputeChargePartitionsEnsure(t3.env, t3.ctx, days); err != nil {
			t.Fatal(err)
		}
		chutes := int16(computeservice.ComputeProviderCodeChutes)
		engy := int16(computeservice.ComputeProviderCodeEngy)
		first, second := sidecar.NewId(), sidecar.NewId()
		addCharge := func(networkId sidecar.Id, at time.Time, kind model.ComputeChargeKind, provider int16, catalogId *string, cached int64, amount int64) {
			t.Helper()
			units := `{"input_tokens": 0, "cached_tokens": ` + strconv.FormatInt(cached, 10) + `}`
			t3.mustExec(`INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, catalog_id, provider, units,
				amount_nano_usd, cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, 0, 0, $10, $10, $10)`,
				sidecar.NewId(), networkId, int16(kind), sidecar.NewId(), sidecar.NewId(), catalogId, provider, units, amount, at)
		}
		glm, qwen, direct := "chutes-glm-5.2", "chutes-qwen3.5-27b", "engy-some-model"
		inference := model.ComputeChargeKindInference
		// in the month, two networks
		addCharge(first, month, inference, chutes, &glm, 2_000_000, 300)
		addCharge(second, month.AddDate(0, 0, 14), inference, chutes, &glm, 1_000_000, 150)
		addCharge(first, end.Add(-time.Microsecond), inference, chutes, &qwen, 2_000_000, 120)
		addCharge(second, month.AddDate(0, 0, 14), inference, engy, &direct, 7, 1)
		// a refund of the first call: the call still counts, the refund adds nothing
		addCharge(first, month, inference, chutes, &glm, 2_000_000, -300)
		// outside the month, another kind, no model, no provider
		addCharge(first, month.Add(-time.Microsecond), inference, chutes, &glm, 9, 1)
		addCharge(first, end, inference, chutes, &glm, 9, 1)
		addCharge(first, month, model.ComputeChargeKindWebSearch, chutes, &glm, 9, 1)
		addCharge(first, month, inference, chutes, nil, 9, 1)
		addCharge(first, month, model.ComputeChargeKindAdjustment, 0, &glm, 9, -1)

		sums, err := model.ComputeServedCachedTokenSums(t3.env, t3.ctx, month, end)
		if err != nil {
			t.Fatal(err)
		}
		want := []*model.ComputeServedCachedTokens{
			{Provider: chutes, CatalogId: glm, CachedTokens: 3_000_000, Count: 2},
			{Provider: chutes, CatalogId: qwen, CachedTokens: 2_000_000, Count: 1},
			{Provider: engy, CatalogId: direct, CachedTokens: 7, Count: 1},
		}
		if len(sums) != len(want) {
			t.Fatalf("sums %d, want %d", len(sums), len(want))
		}
		for i := range want {
			if *sums[i] != *want[i] {
				t.Errorf("sum %d: %+v, want %+v", i, sums[i], want[i])
			}
		}
		if _, err := model.ComputeServedCachedTokenSums(t3.env, t3.ctx, month.Add(time.Hour), end); !errors.Is(err, model.ErrComputeOpArgs) {
			t.Errorf("a window off whole days: %v", err)
		}

		// the check over the real sums and a bill at a tenth of input for GLM-5.2 and half for Qwen3.5 27B
		bill := computetest.NewFakeSellerBill()
		if err := bill.Bill(month, "zai-org/GLM-5.2-TEE", 3_000_000, 125_000_000); err != nil {
			t.Fatal(err)
		}
		if err := bill.Bill(month, "Qwen/Qwen3.5-27B-TEE", 2_000_000, 90_000_000); err != nil {
			t.Fatal(err)
		}
		check, err := computeservice.NewComputeCachedPriceCheck(&computeservice.ComputeCachedPriceCheckArgs{
			Bills: map[computeservice.ComputeProviderId]computeservice.ComputeSellerBill{computeservice.ComputeProviderIdChutes: bill},
			Served: func(ctx context.Context, start time.Time, end time.Time) ([]*model.ComputeServedCachedTokens, error) {
				return model.ComputeServedCachedTokenSums(t3.env, ctx, start, end)
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		tee := protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE
		answer := &protocol.InferCatalogAnswer{Models: []*protocol.InferCatalogModel{
			{Provider: "chutes", Model: "glm-5.2", ProviderModelId: "zai-org/GLM-5.2-TEE", Kind: tee,
				InputNanoUsdPerMillion: 1_500_000_000, CachedInputNanoUsdPerMillion: 150_000_000},
			{Provider: "chutes", Model: "qwen3.5-27b", ProviderModelId: "Qwen/Qwen3.5-27B-TEE", Kind: tee,
				InputNanoUsdPerMillion: 216_000_000, CachedInputNanoUsdPerMillion: 54_000_000},
		}}
		report, err := check.Check(t3.ctx, month, end.Add(48*time.Hour), answer, nil)
		if err != nil {
			t.Fatal(err)
		}
		glmChecked := report.Confirmed(computeservice.ComputeProviderIdChutes, "zai-org/GLM-5.2-TEE")
		qwenChecked := report.Confirmed(computeservice.ComputeProviderIdChutes, "Qwen/Qwen3.5-27B-TEE")
		if glmChecked == nil || glmChecked.ServedCachedTokens != 3_000_000 || glmChecked.BilledRetailNanoUsdPerMillion != 150_000_000 {
			t.Errorf("GLM-5.2: %+v", glmChecked)
		}
		if qwenChecked == nil || qwenChecked.ServedCachedTokens != 2_000_000 || qwenChecked.BilledRetailNanoUsdPerMillion != 108_000_000 {
			t.Errorf("Qwen3.5 27B: %+v", qwenChecked)
		}
		if reads := bill.Reads(); !slices.Equal(reads, []time.Time{month}) {
			t.Errorf("the bill read for %v", reads)
		}
	})
}
