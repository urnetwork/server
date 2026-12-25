package controller

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

// Runs hold once, when the first USDC invoice insert is about to run, before
// it runs: the insert's look for the purchase's open invoice is then repeated
// after whatever hold inserted (crypto_purchase_reuse_race_db_test.go).
func cryptoTestHoldUsdcInsert(t testing.TB, hold func()) {
	previous := cryptoCreateLinkedSolanaIntent
	calls := 0
	cryptoCreateLinkedSolanaIntent = func(ctx context.Context, intent *model.CryptoPaymentIntent, priceUsd float64, reuse *model.CryptoPaymentIntentReuse) (*model.CryptoPaymentIntent, error) {
		calls += 1
		if calls == 1 {
			hold()
		}
		return previous(ctx, intent, priceUsd, reuse)
	}
	t.Cleanup(func() {
		cryptoCreateLinkedSolanaIntent = previous
	})
}
