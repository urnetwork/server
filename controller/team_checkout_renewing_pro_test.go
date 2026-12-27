package controller

import (
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
)

// Only a plan that renews by itself is in a Team checkout's way: a plan paid
// once never is, and one paid with Gamma is while its renewal is on.
func TestTeamCheckoutRenewingPro(t *testing.T) {
	for _, market := range []model.SubscriptionMarket{
		model.SubscriptionMarketManual, model.SubscriptionMarketX402, model.SubscriptionMarketGift,
		model.SubscriptionMarketSolana, model.SubscriptionMarketMonero, model.SubscriptionMarketZcash,
		model.SubscriptionMarketBittensor, model.SubscriptionMarketBitcoin, model.SubscriptionMarketEthereum,
	} {
		connect.AssertEqual(t, teamCheckoutRenewingPro([]model.SubscriptionMarket{market}, true), false)
	}
	gamma := []model.SubscriptionMarket{model.SubscriptionMarketGift, model.SubscriptionMarketGamma}
	connect.AssertEqual(t, teamCheckoutRenewingPro(gamma, false), false)
	connect.AssertEqual(t, teamCheckoutRenewingPro(gamma, true), true)
	connect.AssertEqual(t, teamCheckoutRenewingPro([]model.SubscriptionMarket{model.SubscriptionMarketApple}, false), true)
	connect.AssertEqual(t, teamCheckoutRenewingPro(nil, true), false)
}
