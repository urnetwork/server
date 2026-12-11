package controller

// An invoice for the account or for a named network is handed out again
// rather than a second one (GetOpenCryptoPaymentIntentForReuse). Two copies
// of one purchase that both looked before either inserted (a resend that
// arrives while the first copy still runs, without an idempotency key, or two
// copies sent together) inserted two invoices: two quotes to pay for one
// purchase. The open invoice now holds its purchase's reuse slot
// (purchase_reuse_schema.go; the slot's own test is the model's
// purchase_reuse_db_test.go). Needs the test database and pro.yml.

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The second copy runs whole while the first is between its look and its
// insert, the order a resend makes. The first then finds the second's
// invoice when it looks again in its insert's transaction, and hands it out.
func TestCryptoPurchaseCopiesThatLookedTogetherRecordOneInvoice(t *testing.T) {
	skipWithoutProYml(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptoreuserace")
		solanaTestAmountSuffixes(t, 311, 312)
		args := &CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}

		var second *CryptoPaymentIntentResult
		cryptoTestHoldUsdcInsert(t, func() {
			cryptoTestResetLimiters()
			result, err := CreateCryptoPaymentIntent(args, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			second = result
		})
		cryptoTestResetLimiters()
		first, err := CreateCryptoPaymentIntent(args, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if first.Error != nil || second == nil || second.Error != nil {
			t.Fatalf("a copy was refused: %+v / %+v", first.Error, second)
		}
		if first.IntentId != second.IntentId || first.Amount != second.Amount {
			t.Errorf("two copies of one purchase were handed two invoices (%s for %s, %s for %s)", first.IntentId, first.Amount, second.IntentId, second.Amount)
		}
		count := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM crypto_payment_intent WHERE network_id = $1`, networkId).Scan(&count))
		})
		if count != 1 {
			t.Fatalf("two copies of one purchase inserted %d invoices, want one", count)
		}
	})
}
