package controller

// The least a sku costs for the purchase that makes a network with it to skip
// the per-source sign-up limit (owner 2026-12-20: "Minimum $3 to skip
// limit"): x402SkuSkipsSignupLimit, against the catalog the packs and the
// agents' skus make. The composed paths are pinned on the database
// (x402_signup_limit_min_db_test.go).

import (
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The minimum is the owner's $3, compared in nano cents on both sides: a
// price at it skips the limit, a price under it does not, even a micro dollar
// (USDC's atomic unit) under.
func TestX402SkuSkipsSignupLimitFromThreeDollars(t *testing.T) {
	connect.AssertEqual(t, X402SkipSignupLimitMinUsd, 3.0)
	connect.AssertEqual(t, model.UsdToNanoCents(X402SkipSignupLimitMinUsd), model.NanoCents(3_000_000_000))

	cases := []struct {
		priceUsd float64
		skips    bool
	}{
		{0, false},
		{0.75, false},
		{1, false},
		{2.99, false},
		{2.999999, false},
		{3, true},
		{3.01, true},
		{5, true},
		{10, true},
		{20, true},
		{100, true},
	}
	for _, c := range cases {
		sku := &X402Sku{SkuId: "synthetic", PriceUsd: c.priceUsd}
		if skips := x402SkuSkipsSignupLimit(sku); skips != c.skips {
			t.Errorf("a sku at $%v skips the sign-up limit = %v, want %v", c.priceUsd, skips, c.skips)
		}
	}
	connect.AssertEqual(t, x402SkuSkipsSignupLimit(nil), false)
}

// Of the catalog: the 256 GiB pack at $0.75 is under the minimum; the 1 TiB
// pack at $3, the 10 TiB pack, the Team month and every compute credit step
// skip the limit.
func TestX402CatalogSkusSkipTheSignupLimitByPrice(t *testing.T) {
	dataPackTestInstall(t, dataPackTestSkus()...)
	x402AgentTestTeamPrices(t)
	c := x402AgentTestConfig(t, model.TeamX402SkuMonth, model.TeamX402SkuSeat, X402SkuComputeCreditConfigKey)

	skips := map[string]bool{
		X402SkuData256Gib:      false,
		X402SkuData1Tib:        true,
		X402SkuData10Tib:       true,
		model.TeamX402SkuMonth: true,
		"compute_credit_5":     true,
		"compute_credit_100":   true,
	}
	for skuId, want := range skips {
		sku := x402SkuByIdForConfig(c, skuId)
		if sku == nil {
			t.Fatalf("the catalog has no %s", skuId)
		}
		if got := x402SkuSkipsSignupLimit(sku); got != want {
			t.Errorf("%s at $%v skips the sign-up limit = %v, want %v", skuId, sku.PriceUsd, got, want)
		}
	}
}
