package controller_test

// An Embed network's operator hands a client token to each user of its app,
// so on POST /pay/crypto/intent the network's open invoice of a purchase may
// be another user's. A client token of an Embed network gets an invoice of
// its own every time, and its invoice is never handed out again, to another
// user or to the network's own credential, which still gets its own open
// invoice back. Served through the api's real route table (api.Routes()), as
// a client calls it. Needs the test database and pro.yml.

import (
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func TestEmbedClientTokenIsNeverHandedAnotherAppUsersInvoice(t *testing.T) {
	controller.MoneyIdempotencyTestSkipWithoutProYml(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newMoneyRouteFixture(t, ctx)
		controller.CryptoIntentOwnerTestUseCrypto(t, ctx)
		clientLimit := 1000
		if err := model.EnableNetworkEmbed(ctx, f.networkId, &clientLimit); err != nil {
			t.Fatal(err)
		}
		if !model.NetworkRefusesClientAdmin(ctx, f.networkId) {
			t.Fatal("the Embed network is not known as one")
		}
		// two users of the operator's app: two installations, two client tokens
		clientToken := func(name string) string {
			deviceId, clientId := server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, f.networkId, deviceId, clientId, name, "test")
			return session.NewByJwt(f.networkId, f.userId, f.networkName, false, false).Client(deviceId, clientId).Testing_Sign()
		}
		firstToken := clientToken("synthetic first user")
		secondToken := clientToken("synthetic second user")
		const firstAddr = "198.51.100.41:4000"
		const secondAddr = "203.0.113.41:4000"
		const operatorAddr = "192.0.2.41:4000"

		for _, asset := range []string{model.CryptoAssetXmr, model.CryptoAssetUsdcSolana} {
			body := map[string]any{
				"asset":             asset,
				"item_id":           controller.StripeItemData1Tib,
				"shows_refund_code": true,
			}
			first := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" first user", cryptoOwnerTestPostAs(ctx, f, firstAddr, firstToken, "/pay/crypto/intent", body))
			if first.Error != nil || first.RefundCode == "" {
				t.Fatalf("%s: the first user's invoice was %+v", asset, first)
			}

			// the second user asks for the same coin and pack
			second := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" second user", cryptoOwnerTestPostAs(ctx, f, secondAddr, secondToken, "/pay/crypto/intent", body))
			if second.Error != nil {
				t.Fatalf("%s: the second user's invoice was %+v", asset, second)
			}
			if second.IntentId == first.IntentId {
				t.Errorf("%s: the second user was handed the first user's invoice %s", asset, first.IntentId)
			}
			if second.Address == first.Address && second.AmountAtomic == first.AmountAtomic && second.Memo == first.Memo {
				t.Errorf("%s: the second user was handed the first user's payment target (%s, %s, %q)", asset, first.Address, first.AmountAtomic, first.Memo)
			}
			if extra := moneyTestCount(t, ctx, `SELECT COALESCE(cardinality(extra_status_token_hashes), 0) FROM crypto_payment_intent WHERE intent_id = $1`, server.RequireParseId(first.IntentId)); extra != 0 {
				t.Errorf("%s: the first user's invoice holds %d status tokens of other callers", asset, extra)
			}
			secondRead := moneyTestAnswer[cryptoOwnerTestStatus](t, asset+" second user's status", cryptoOwnerTestPost(ctx, f, secondAddr, "/pay/crypto/status", map[string]any{
				"intent_id":    first.IntentId,
				"status_token": second.StatusToken,
			}))
			if secondRead.Status != controller.CryptoPaymentStatusUnknown {
				t.Errorf("%s: the second user's token read the first user's invoice: %+v", asset, secondRead)
			}

			// the network's own credential gets neither user's invoice, and
			// its own open invoice back
			operator := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" operator", cryptoOwnerTestPostAs(ctx, f, operatorAddr, f.token, "/pay/crypto/intent", body))
			if operator.Error != nil || operator.IntentId == first.IntentId || operator.IntentId == second.IntentId {
				t.Fatalf("%s: the network credential was answered %+v; the users' invoices are %s and %s", asset, operator, first.IntentId, second.IntentId)
			}
			again := moneyTestAnswer[cryptoOwnerTestInvoice](t, asset+" operator again", cryptoOwnerTestPostAs(ctx, f, operatorAddr, f.token, "/pay/crypto/intent", body))
			if again.Error != nil || again.IntentId != operator.IntentId {
				t.Errorf("%s: the network credential asking again was answered %+v, want its open invoice %s", asset, again, operator.IntentId)
			}

			// the first user still reads its own invoice and refund code
			own := moneyTestAnswer[cryptoOwnerTestStatus](t, asset+" first user's status", cryptoOwnerTestPost(ctx, f, firstAddr, "/pay/crypto/status", map[string]any{
				"intent_id":    first.IntentId,
				"status_token": first.StatusToken,
			}))
			if own.IntentId != first.IntentId || own.Status != controller.CryptoPaymentStatusPending || own.RefundCode != first.RefundCode {
				t.Errorf("%s: the first user's own token read %+v, want its pending invoice %s with its refund code", asset, own, first.IntentId)
			}
		}
	})
}
