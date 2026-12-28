package api

import (
	"context"
	"math"
	"sync"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	servermodel "github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
)

// The public feed and device read share one broker catalog and provider
// gates. As on the compute host, an absent verified policy
// (controller.InstallComputeTierPolicy) allows no TEE model. The API never
// asks a provider for a price or reads its keys.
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
// A Team's term with no price for the first seats or for a further one is not sold
// (stripeTeamCheckoutItems), so it has none.
func computeNetworkPlanPrices() *handler.ComputeNetworkPlanSettings {
	config := servermodel.Pro()
	settings := &handler.ComputeNetworkPlanSettings{
		ProMonthNanoUsd: computePlanNanoUsd(config.PriceMonthlyUsd()),
		ProYearNanoUsd:  computePlanNanoUsd(config.PriceYearlyUsd()),

		ComputeStorageByteCount: config.ProStorageByteCount(),
	}
	if server.CurrentSidecarConfig().StorageMove() {
		// Pro keeps its storage on its own devices, so it stores nothing with us until a device can move it here
		settings.ProStorageByteCount = config.ProStorageByteCount()
	}
	team := &config.Team
	if 0 < team.PriceBaseUsd && 0 < team.PriceSeatUsd {
		settings.TeamMonthNanoUsd = computePlanNanoUsd(team.PriceBaseUsd)
		settings.TeamSeatMonthNanoUsd = computePlanNanoUsd(team.PriceSeatUsd)
		if transferTibUsd, ok := team.OverageTransferTibUsd(); ok {
			settings.TeamTransferTibNanoUsd = computePlanNanoUsd(transferTibUsd)
		}
	}
	if 0 < team.PriceBaseYearUsd && 0 < team.PriceSeatYearUsd {
		settings.TeamYearNanoUsd = computePlanNanoUsd(team.PriceBaseYearUsd)
		settings.TeamSeatYearNanoUsd = computePlanNanoUsd(team.PriceSeatYearUsd)
	}
	if 0 < settings.TeamMonthNanoUsd || 0 < settings.TeamYearNanoUsd {
		settings.TeamIncludedSeats = max(0, team.IncludedSeats)
		settings.TeamSeatStorageByteCount = config.TeamSeatStorageByteCount()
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
