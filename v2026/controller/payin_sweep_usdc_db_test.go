package controller

// Database-backed test of the pay-in sweep's USDC leg end to end: a USDC
// payment credited by the Helius webhook is a pay-in of its week, and the
// sweep takes it in. Needs the test database (server.DefaultTestEnv); the
// hermetic sweep tests are in payin_sweep_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The Helius webhook credits a USDC invoice through the one credit, which
// records the credit on the invoice and writes no receipt (a USDC invoice has
// none). The sweep reads that credit: the payment is in its week's credited
// totals at its quoted amount and credited value, and a shadow run takes its
// USDC in for the week's send. When the sweep read receipts alone, a USDC
// pay-in was never counted and never sent.
func TestPayinSweepTakesInWebhookCreditedUsdc(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		_, _, clientSession := cryptoDbTestNetwork(t, ctx, "payinusdc")
		webhookSession := session.Testing_CreateClientSession(ctx, nil)
		solanaTestAmountSuffixes(t, 301)

		result, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error, (*CryptoPaymentError)(nil))
		connect.AssertEqual(t, result.AmountAtomic, "40000301")
		webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(result.Memo, "sig-payin-usdc", 40.000301)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		intent := model.GetCryptoPaymentIntent(ctx, server.RequireParseId(result.IntentId))
		connect.AssertEqual(t, intent.CreditedAt != nil, true)
		connect.AssertEqual(t, len(model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId)), 0)

		weekStart := payinSweepWeekStart(*intent.CreditedAt)
		week := payinSweepDbStore{}.CreditedTotals(ctx, []string{model.CryptoAssetUsdcSolana}, weekStart, weekStart.AddDate(0, 0, 7))
		connect.AssertEqual(t, week[model.CryptoAssetUsdcSolana].AmountAtomic.String(), "40000301")
		connect.AssertEqual(t, week[model.CryptoAssetUsdcSolana].UsdValueNanoCents.Int64(), model.UsdToNanoCents(40))
		connect.AssertEqual(t, week[model.CryptoAssetUsdcSolana].Count, int64(1))
		later := payinSweepDbStore{}.CreditedTotals(ctx, []string{model.CryptoAssetUsdcSolana}, weekStart.AddDate(0, 0, 7), time.Time{})
		connect.AssertEqual(t, later[model.CryptoAssetUsdcSolana].Count, int64(0))

		// a shadow run over USDC alone, started at the credit's week
		cfg, err := parsePayinSweepConfig([]byte(payinTestYaml("shadow", "", "")), nil, []byte(payinTestDemandYaml))
		connect.AssertEqual(t, err, nil)
		cfg.Start = weekStart
		cfg.Enabled = map[string]bool{"usdc": true}
		deps := payinSweepDeps{
			store:          payinSweepDbStore{},
			publicExchange: newFakePayinExchange(newFakePayinStore()),
			random:         func() float64 { return 0 },
			usdcReceiver:   func() string { return payinTestUsdcReceiver },
		}
		_, err = runPayinSweep(ctx, cfg, defaultPayinSweepSettings(), deps, intent.CreditedAt.Add(time.Minute))
		connect.AssertEqual(t, err, nil)
		raw, _ := model.GetPayinSweepState(ctx, model.PayinSweepModeShadow)
		state, err := decodePayinSweepState(raw, model.PayinSweepModeShadow)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, state.UsdcPayinMicro+state.UsdcPendingMicro, int64(40_000_301))
	})
}
