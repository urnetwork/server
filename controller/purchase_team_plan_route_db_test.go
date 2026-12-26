//go:build sidecar_pending

package controller_test

// Pro at the routes that start a payment, served through the api's real route
// table (api.Routes()) with the Stripe fake of money_idempotency_stripe_fake_test.go:
// a team is refused and nothing is made for it, a team's member without the
// right to its billing doesn't get that far, and a personal network buys as
// ever.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mr-tron/base58"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// Makes the fixture's network a team, and signs in a new member of it.
func (self *moneyRouteFixture) teamMember(role model.NetworkMemberRole) (authorization string) {
	self.t.Helper()
	userId := server.NewId()
	model.Testing_CreateNetwork(self.ctx, server.NewId(), "member-"+userId.String(), userId)
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_team(network_id) VALUES($1) ON CONFLICT DO NOTHING`, self.networkId))
		_, err := model.AddNetworkMemberInTx(self.ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.networkId, UserId: userId, Role: role})
		server.Raise(err)
	})
	signIn := model.ResolveNetworkSignIn(self.ctx, userId, self.networkId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil {
		self.t.Fatalf("no sign-in for the %s", role)
	}
	return "Bearer " + model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()
}

func TestNoRouteStartsAPaymentOfProForATeam(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		stripe := newMoneyTestStripe(t)
		reference := func() string {
			return base58.Encode(append(server.NewId().Bytes(), server.NewId().Bytes()...))
		}
		for _, start := range []struct {
			path string
			body func() map[string]any
		}{
			{"/stripe/create-checkout-session", func() map[string]any {
				return map[string]any{"item_id": controller.StripeItemProMonthly, "ui_mode": controller.StripeUiModeEmbedded, "redirect_on_completion": "never"}
			}},
			{"/stripe/payment-intent", func() map[string]any { return map[string]any{} }},
			{"/subscription/stripe/payment-sheet", func() map[string]any { return map[string]any{"plan": model.PlanMonthly} }},
			{"/solana/payment-intent", func() map[string]any {
				return map[string]any{"reference": reference(), "plan": model.SolanaPlanMonthly}
			}},
		} {
			personal, team := newMoneyRouteFixture(t, ctx), newMoneyRouteFixture(t, ctx)
			made := func(f *moneyRouteFixture) int {
				return len(stripe.received()) + moneyTestCount(t, ctx, `SELECT COUNT(*) FROM solana_payment_intent WHERE network_id = $1`, f.networkId)
			}
			before := made(personal)
			if answer := moneyTestAnswer[moneyTestStripeStart](t, start.path, personal.post(ctx, start.path, personal.bearer(), "", start.body())); answer.Error != nil {
				t.Errorf("%s refuses a personal network: %+v", start.path, answer.Error)
			}
			if made(personal) == before {
				t.Errorf("%s answers a personal network and made nothing", start.path)
			}

			owner, billing, member := team.teamMember(model.NetworkMemberRoleOwner), team.teamMember(model.NetworkMemberRoleBillingAdmin), team.teamMember(model.NetworkMemberRoleMember)
			before = made(team)
			for name, authorization := range map[string]string{"owner": owner, "billing admin": billing} {
				w := team.post(ctx, start.path, authorization, "", start.body())
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"`+controller.PurchaseErrorCodeTeamPlan+`"`) || !strings.Contains(w.Body.String(), "the Team's plan takes the place of Pro") {
					t.Errorf("%s for a team's %s: %d %s", start.path, name, w.Code, w.Body.String())
				}
			}
			if w := team.post(ctx, start.path, member, "", start.body()); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage) {
				t.Errorf("%s for a team's member without the billing: %d %s", start.path, w.Code, w.Body.String())
			}
			if after := made(team); after != before {
				t.Errorf("%s made %d things for a team that it refused", start.path, after-before)
			}
		}

		// the id that a store's purchase is made with asks for the billing alone,
		// and a personal network gets one
		const paymentId = "/subscription/create-payment-id"
		f := newMoneyRouteFixture(t, ctx)
		if w := f.post(ctx, paymentId, f.bearer(), "", map[string]any{}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "subscription_payment_id") {
			t.Errorf("%s for a personal network: %d %s", paymentId, w.Code, w.Body.String())
		}
		if w := f.post(ctx, paymentId, f.teamMember(model.NetworkMemberRoleMember), "", map[string]any{}); w.Code != http.StatusForbidden {
			t.Errorf("%s for a team's member without the billing: %d %s", paymentId, w.Code, w.Body.String())
		}
	})
}
