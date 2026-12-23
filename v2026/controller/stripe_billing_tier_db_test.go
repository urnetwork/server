package controller

// The readers of a Stripe card's billing country read the tier the customer
// kept in place of it (owner, 2026-12-10: "Rule outcomes only"): the client
// events' tier and the win-back offer's chargeable check price a network
// whose card is in a regional country at the regional tier, as they did from
// the country, a customer the release before recorded with the country
// included. Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func TestStripeBillingTierReadersReadTheKeptTier(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		priceTierTestTiers(t)

		newNetwork := func(name string) (server.Id, *session.ClientSession) {
			networkId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			return networkId, session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, name, false, false))
		}

		// no card, and an address with no country: the default tier, whose
		// month at half off Stripe charges
		networkId, clientSession := newNetwork("billingtier")
		connect.AssertEqual(t, eventPriceTier(clientSession).Name, model.PriceTierStandard)
		connect.AssertEqual(t, winbackStripeChargeableForNetwork(ctx, networkId, model.PriceTierStandard, 50), true)

		// a card in India: the regional tier, whose month at half off is under
		// Stripe's minimum charge
		connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, "cus_billingtier"), nil)
		connect.AssertEqual(t, model.SetStripeCustomerBillingCountry(ctx, "cus_billingtier", "IN"), true)
		connect.AssertEqual(t, eventPriceTier(clientSession).Name, priceTierTestRegional)
		connect.AssertEqual(t, winbackStripeChargeableForNetwork(ctx, networkId, model.PriceTierStandard, 50), false)

		// a customer the release before recorded keeps the country and no
		// tier: read from the country, until the replacement fills the tier
		legacyId, legacySession := newNetwork("billinglegacy")
		connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, legacyId, "cus_billinglegacy"), nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE stripe_customer SET billing_country = 'IN' WHERE network_id = $1`, legacyId))
		})
		connect.AssertEqual(t, eventPriceTier(legacySession).Name, priceTierTestRegional)
		connect.AssertEqual(t, winbackStripeChargeableForNetwork(ctx, legacyId, model.PriceTierStandard, 50), false)
		connect.AssertEqual(t, model.ReplaceKeptPurchaseCountries(ctx, false), int64(1))
		connect.AssertEqual(t, eventPriceTier(legacySession).Name, priceTierTestRegional)
		connect.AssertEqual(t, winbackStripeChargeableForNetwork(ctx, legacyId, model.PriceTierStandard, 50), false)
	})
}
