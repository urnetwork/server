package api

import (
	"context"
	"math"
	"sync"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server/controller"
	servermodel "github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
)

// The public feed and device read share one broker catalog and provider
// gates. As on the compute host, an absent verified policy allows no TEE
// model. The API never asks a provider for a price or reads its keys.
var installComputeTierPrices = sync.OnceFunc(func() {
	handler.RegisterComputeTierPrices(func(env operator.Env, ctx context.Context) (*model.ComputePriceList, error) {
		source, err := controller.ComputeTierPriceListSource(env)
		if err != nil {
			return nil, err
		}
		return source.PriceList(ctx)
	})
	handler.RegisterComputeNetworkPlans(computeNetworkPlanPrices)
})

// Pro's and Team's prices, pro.yml's, which the checkouts charge. Pro() is asked for each
// answer, as they ask it. A price pro.yml lacks is left zero, and the answer leaves it out.
// Team is sold by the month alone (stripeTeamPriceMismatch), so it has no year's price, and
// one with no base or no seat price is not sold (stripeTeamCheckoutItems), so it has none.
func computeNetworkPlanPrices() *handler.ComputeNetworkPlanSettings {
	config := servermodel.Pro()
	settings := &handler.ComputeNetworkPlanSettings{
		ProMonthNanoUsd: computePlanNanoUsd(config.PriceMonthlyUsd()),
		ProYearNanoUsd:  computePlanNanoUsd(config.PriceYearlyUsd()),
	}
	if team := config.Team; 0 < team.PriceBaseUsd && 0 < team.PriceSeatUsd {
		settings.TeamMonthNanoUsd = computePlanNanoUsd(team.PriceBaseUsd)
		settings.TeamIncludedSeats = max(0, team.IncludedSeats)
		settings.TeamSeatMonthNanoUsd = computePlanNanoUsd(team.PriceSeatUsd)
	}
	return settings
}

// A price in dollars as nano-dollars, to the nearest one. No price is none.
func computePlanNanoUsd(usd float64) int64 {
	if !(0 < usd) {
		return 0
	}
	return int64(math.Round(usd * 1e9))
}
