package controller

// A purchase for the account hands its open intent out again rather than a
// second one the deposit would also pay (gammaStartPurchase). Two copies of
// one purchase that both looked before either recorded (a resend that arrives
// while the first copy still runs, without an idempotency key, or two copies
// sent together) recorded two intents, and the biller charged both to the
// deposit. The open purchase now holds its purchase's reuse slot
// (purchase_reuse_schema.go). Needs the test database and pro.yml.

import (
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The 1 TiB pack for the account, priced for Gamma.
func gammaReuseTestPurchase(t testing.TB) *gammaPurchase {
	priceUsd, ok := dataPackPriceUsd(StripeItemData1Tib, model.DataRailGamma)
	if !ok {
		t.Fatal("the 1 TiB pack is not sold with Gamma")
	}
	return &gammaPurchase{
		item:       StripeItemData1Tib,
		delivery:   model.CryptoDeliveryAccount,
		priceUsd:   priceUsd,
		regularUsd: priceUsd,
	}
}

// Funds the deposit of the intent's hotkey with three packs, runs the biller
// until it is done, and fails unless the deposit paid exactly one pack.
func gammaReuseTestChargedOnce(t testing.TB, f *gammaDbFixture, clientSession *session.ClientSession, intent *GammaPaymentIntentResult) {
	hotkey := gammaTestAccount(t, intent.DepositHotkey)
	price := uint64(model.UsdToNanoCents(gammaReuseTestPurchase(t).priceUsd))
	f.sim.setDeposit(hotkey, &gammaSimDeposit{coldkey: gammaTestAccount(t, gammaTestColdkey), balance: 3 * price})
	for range 4 {
		f.run()
		f.sim.mine()
	}
	f.run()
	if spent := f.sim.spentTotal(f.settings.ServiceHotkey, hotkey); spent != price {
		t.Fatalf("the deposit paid %d units for one purchase of %d", spent, price)
	}
	connect.AssertEqual(t, gammaDbStatus(t, clientSession, intent).Status, gammaStatusPaid)
}

// The two copies look in turn, then record in turn: the order a resend makes
// when it arrives while the first copy is between its look and its insert.
// The second copy finds the first's intent when it looks again in its
// recording transaction, and hands it out, and the deposit pays once.
func TestGammaPurchaseCopiesThatLookedTogetherRecordOneIntent(t *testing.T) {
	skipWithoutProYml(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammareuserace")
		f.run()
		view, refusal := gammaPurchaseView(clientSession)
		if refusal != nil {
			t.Fatalf("gamma is not selling: %+v", refusal.Error)
		}

		// both copies look before either records
		starts := []*gammaPurchaseStart{}
		for range 2 {
			start, refusal := gammaStartPurchase(clientSession, view, gammaReuseTestPurchase(t))
			if refusal != nil {
				t.Fatalf("the purchase was refused: %+v", refusal.Error)
			}
			if start.open != nil {
				t.Fatal("an open purchase existed before either copy recorded")
			}
			starts = append(starts, start)
		}
		first, err := gammaReuseTestIssue(clientSession, starts[0])
		if err != nil {
			t.Fatal(err)
		}
		second, err := gammaReuseTestIssue(clientSession, starts[1])
		if err != nil {
			t.Fatal(err)
		}
		if first.Error != nil || second.Error != nil {
			t.Fatalf("a copy was refused: %+v / %+v", first.Error, second.Error)
		}
		if second.IntentId != first.IntentId {
			t.Errorf("two copies of one purchase recorded two intents (%s, %s)", first.IntentId, second.IntentId)
		}
		if count := gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'purchase'`, networkId); count != 1 {
			t.Errorf("two copies of one purchase recorded %d intents, want one", count)
		}
		gammaReuseTestChargedOnce(t, f, clientSession, first)
	})
}
