package controller

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Crypto on sale for the route tests of crypto_intent_owner_route_db_test.go
// until the test ends: USDC on Solana with unique amounts, and XMR at the
// standard rates with a fake wallet and a pool of ten synthetic addresses.
func CryptoIntentOwnerTestUseCrypto(t testing.TB, ctx context.Context) {
	cryptoTestResetLimiters()
	cryptoTestStandardRates(t)
	config := cryptoTestConfig()
	config.AddressPoolTarget = 10
	cryptoTestEnable(t, config, map[string]*fakeCryptoWallet{model.CryptoAssetXmr: newFakeCryptoWallet(model.CryptoAssetXmr)})
	solanaTestAmountSuffixes(t, 421, 422, 423, 424, 425, 426)
	taskSession := session.Testing_CreateClientSession(ctx, nil)
	if _, err := RunCryptoAddressRefill(taskSession, model.CryptoAssetXmr); err != nil {
		t.Fatal(err)
	}
	if _, err := RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr); err != nil {
		t.Fatal(err)
	}
	resetCryptoAvailability()
}
