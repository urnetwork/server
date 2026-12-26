//go:build sidecar_pending

package controller

// A web checkout of Pro for a team, whose own plan takes the place of Pro, and
// for a personal network, which buys as ever. The Stripe API is a fake that
// makes every session. Needs the test database and redis
// (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestStripeCheckoutSellsATeamNoPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		api := newStripePurchaseLimitTestApi(t)
		personal := newStripeCardHoldTestNetwork(t, ctx, "checkoutpersonal", "198.51.100.171:40001")
		team := newStripeCardHoldTestNetwork(t, ctx, "checkoutteam", "198.51.100.172:40001")
		items := []string{StripeItemProMonthly, StripeItemProYearly}

		// both are personal networks, and both plans are sold to both
		for _, itemId := range items {
			for _, buyer := range []string{"personal", "team"} {
				clientSession := personal
				if buyer == "team" {
					clientSession = team
				}
				if result := stripeCardHoldTestCheckout(t, clientSession, itemId); result.Error != nil || result.ClientSecret == "" || result.SessionId == "" {
					t.Fatalf("%s for %s, a personal network: %+v", itemId, buyer, result.Error)
				}
			}
		}
		if created := api.created(); created != 4 {
			t.Fatalf("%d sessions made for personal networks, want 4", created)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, team.ByJwt.NetworkId))
		})
		if !model.NetworkIsTeam(ctx, team.ByJwt.NetworkId) || model.NetworkIsTeam(ctx, personal.ByJwt.NetworkId) {
			t.Fatal("the wrong network is a team")
		}
		// more often than a network may start a purchase in an hour: the refusal
		// spends none, and never turns into another one
		for range 12 {
			for _, itemId := range items {
				result := stripeCardHoldTestCheckout(t, team, itemId)
				if result.Error == nil || result.Error.Code != PurchaseErrorCodeTeamPlan || result.Error.Message != purchaseTeamPlanMessage {
					t.Fatalf("%s for a team: %+v", itemId, result.Error)
				}
				if result.CheckoutUrl != "" || result.ClientSecret != "" || result.SessionId != "" {
					t.Fatalf("%s for a team is refused with something to pay on: %+v", itemId, result)
				}
			}
		}
		if created := api.created(); created != 4 {
			t.Fatalf("a team's refused checkout made a session: %d sessions", created)
		}
		// what isn't for sale is told as before
		if result := stripeCardHoldTestCheckout(t, team, "synthetic_item"); result.Error == nil || result.Error.Code != PurchaseErrorCodeInvalidRequest {
			t.Fatalf("an unknown item for a team: %+v", result.Error)
		}
		// the personal network buys on
		if result := stripeCardHoldTestCheckout(t, personal, StripeItemProMonthly); result.Error != nil || result.ClientSecret == "" {
			t.Fatalf("a personal network beside a team: %+v", result.Error)
		}
	})
}
