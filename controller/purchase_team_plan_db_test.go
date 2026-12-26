//go:build sidecar_pending

package controller

// Pro for a team, whose own plan takes the place of Pro, and for a personal
// network, which buys as ever: a web checkout, the crypto rail, Gamma and x402.
// purchase_team_plan_route_db_test.go has the routes of the card and of Solana.
// No payment is real: Stripe, the chains and the facilitator are fakes. Needs
// the test database and redis (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

func purchaseTeamTestConvert(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, networkId))
	})
}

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

		purchaseTeamTestConvert(ctx, team.ByJwt.NetworkId)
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

// The crypto rail sells a team its data and no plan, and sells neither to a
// team's member without the right to its billing.
func TestCryptoInvoiceOfATeam(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptoteam")
		plan := &CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}
		pack := &CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, ItemId: StripeItemData1Tib}
		open := func(name string, args *CreateCryptoPaymentIntentArgs) {
			if result, err := CreateCryptoPaymentIntent(args, clientSession); err != nil || result.Error != nil || result.IntentId == "" {
				t.Fatalf("%s: %+v, %v", name, result, err)
			}
		}
		made := func() int {
			return gammaDbCount(t, ctx, `SELECT COUNT(*) FROM crypto_payment_intent WHERE network_id = $1`, networkId)
		}
		open("a plan for a personal network", plan)
		open("a data pack for a personal network", pack)

		purchaseTeamTestConvert(ctx, networkId)
		cryptoTestResetLimiters()
		before := made()
		// more often than a network may start one in a minute: no refusal spends
		for range 30 {
			result, err := CreateCryptoPaymentIntent(plan, clientSession)
			if err != nil || result.Error == nil || result.Error.Code != PurchaseErrorCodeTeamPlan || result.IntentId != "" || result.Address != "" {
				t.Fatalf("a plan for a team: %+v, %v", result, err)
			}
		}
		if after := made(); after != before {
			t.Fatalf("%d invoices were made for a team's refused plan", after-before)
		}
		open("a data pack for a team", pack)

		for role, pays := range map[model.NetworkMemberRole]bool{model.NetworkMemberRoleBillingAdmin: true, model.NetworkMemberRoleMember: false} {
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
			server.Tx(ctx, func(tx server.PgTx) {
				member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: networkId, UserId: userId, Role: role})
				server.Raise(err)
				clientSession.ByJwt.MemberId = &member.MemberId
			})
			if pays {
				open("a data pack for a "+string(role), pack)
				continue
			}
			before := made()
			for _, args := range []*CreateCryptoPaymentIntentArgs{plan, pack} {
				result, err := CreateCryptoPaymentIntent(args, clientSession)
				if result != nil || err == nil || !strings.HasPrefix(err.Error(), "403 ") || !strings.Contains(err.Error(), router.RolePermissionRefusedMessage) {
					t.Fatalf("an invoice for a %s: %+v, %v", role, result, err)
				}
			}
			if after := made(); after != before {
				t.Fatalf("%d invoices were made for a %s", after-before, role)
			}
		}
	})
}

func TestGammaPurchaseOfATeam(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		networkId, _, clientSession := cryptoDbTestNetwork(t, f.ctx, "gammateam")
		if readiness := f.run().Readiness; readiness != gammaReady {
			t.Fatalf("Gamma is %v", readiness)
		}
		made := func() int {
			return gammaDbCount(t, f.ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1`, networkId)
		}
		if result := gammaDbIntent(t, clientSession, &CreateGammaPaymentIntentArgs{Plan: model.SolanaPlanYearly}); result.Error != nil || made() != 1 {
			t.Fatalf("a plan for a personal network: %+v, %d made", result.Error, made())
		}
		purchaseTeamTestConvert(f.ctx, networkId)
		for _, plan := range []string{model.SolanaPlanMonthly, model.SolanaPlanYearly} {
			if result := gammaDbIntent(t, clientSession, &CreateGammaPaymentIntentArgs{Plan: plan}); result.Error == nil || result.Error.Code != PurchaseErrorCodeTeamPlan || result.IntentId != "" || result.DepositHotkey != "" {
				t.Fatalf("%s for a team: %+v", plan, result)
			}
		}
		if count := made(); count != 1 {
			t.Fatalf("%d purchases are there after a team's refusals, want the one from before", count)
		}
		if result := gammaDbIntent(t, clientSession, &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib}); result.Error != nil {
			t.Fatalf("a data pack for a team: %+v", result.Error)
		}
	})
}

// x402 quotes no Pro to anybody any more, and still takes a payment for the
// terms of an earlier version. A team's is refused before it is verified, so
// it takes nothing.
func TestX402TakesNoProMonthFromATeam(t *testing.T) {
	installSyntheticPro(t)
	previousEnd := x402ProMonthQuotesEndTime
	x402ProMonthQuotesEndTime = time.Now().Add(time.Hour)
	t.Cleanup(func() { x402ProMonthQuotesEndTime = previousEnd })
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		x402AgentTestDbConfig(t, "http://127.0.0.1:1")
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "x402team")
		month := &X402PurchaseArgs{SkuId: X402SkuProMonth}
		if sku, err := x402PurchaseSku(ctx, networkId, month); err != nil || sku == nil || !sku.Pro {
			t.Fatalf("an earlier quote of a personal network: %+v, %v", sku, err)
		}
		purchaseTeamTestConvert(ctx, networkId)
		// a payment that can't be read at all would be refused as one, had
		// anything looked at it
		_, err := X402Purchase(ctx, networkId, "synthetic", month, x402PurchaseResource)
		var refused *X402PaymentError
		if !errors.As(err, &refused) || refused.Status != http.StatusForbidden || refused.Reason != PurchaseErrorCodeTeamPlan || refused.Terms != nil {
			t.Fatalf("a Pro month for a team: %+v", err)
		}
		if sku, err := x402PurchaseSku(ctx, networkId, &X402PurchaseArgs{SkuId: X402SkuData1Tib}); err != nil || sku == nil {
			t.Fatalf("a data pack for a team: %+v, %v", sku, err)
		}
	})
}

// The balance says that the network is a team, so that no app opens a store's
// sheet for Pro, and says nothing of it to a personal network.
func TestBalanceNamesATeam(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "balanceteam")
		named := func() bool {
			balance, err := SubscriptionBalance(clientSession)
			server.Raise(err)
			data, err := json.Marshal(balance)
			server.Raise(err)
			fields := map[string]any{}
			server.Raise(json.Unmarshal(data, &fields))
			team, sent := fields["team"]
			if sent != balance.Team || (sent && team != true) {
				t.Fatalf("the balance sends team %v", team)
			}
			return sent
		}
		if named() {
			t.Fatal("a personal network's balance names a team")
		}
		purchaseTeamTestConvert(ctx, networkId)
		if !named() {
			t.Fatal("a team's balance doesn't say so")
		}
	})
}
