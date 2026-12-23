package controller

// Tests of how far a crypto payment may fall short of its invoice
// (crypto_pay_shortfall.go), at the decisions that credit or hold it: an
// invoice's judgment for every coin the scanner reads, and the webhook's
// decision of a USDC payment that names its quote. The rule's own arithmetic
// is in crypto_pay_test.go, and the scanner and the reconcile on a database in
// crypto_pay_shortfall_db_test.go.

import (
	"math/big"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The coins the scanner credits from receipts, and a synthetic rate for each.
var cryptoShortfallTestRates = map[string]float64{
	model.CryptoAssetZec: 400,
	model.CryptoAssetXmr: 300,
	model.CryptoAssetTao: 200,
	model.CryptoAssetBtc: 50_000,
	model.CryptoAssetEth: 2_000,
	model.CryptoAssetSol: 100,
}

// An invoice of priceUsd, quoted at quotedAt at the coin's synthetic rate.
func cryptoShortfallTestIntent(t testing.TB, asset string, priceUsd float64, quotedAt time.Time) *model.CryptoPaymentIntent {
	t.Helper()
	intent := cryptoTestIntent(asset, 7, quotedAt)
	rateUsd := cryptoShortfallTestRates[asset]
	amountAtomic, ok := cryptoAssetQuoteAmountAtomic(asset, priceUsd, rateUsd, 0.5)
	connect.AssertEqual(t, ok, true)
	intent.Item = StripeItemData1Tib
	intent.PriceUsdNanoCents = model.UsdToNanoCents(priceUsd)
	intent.RegularPriceUsdNanoCents = intent.PriceUsdNanoCents
	intent.AmountAtomic = amountAtomic
	intent.RateUsd = rateUsd
	return intent
}

// The part of an invoice's amount that is usd of its price, rounded down.
func cryptoShortfallTestPart(intent *model.CryptoPaymentIntent, usd float64) int64 {
	return int64(float64(intent.AmountAtomic) * usd / model.NanoCentsToUsd(intent.PriceUsdNanoCents))
}

// The root cause, reproduced for every coin: a $3 invoice paid 2 cents short,
// in time. The rail accepted half a percent missing, 1.5 cents of $3, so the
// buyer's payment was held as underpaid over the half cent past it. It pays in
// full: while the quote is open, once it ended, and when an earlier judgment
// already holds it, so the scanner credits a held one by itself.
func TestCryptoPaymentShortByCentsIsCredited(t *testing.T) {
	quotedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for asset := range cryptoShortfallTestRates {
		policy := cryptoTestPolicy(asset)
		intent := cryptoShortfallTestIntent(t, asset, 3, quotedAt)
		paidAtomic := intent.AmountAtomic - cryptoShortfallTestPart(intent, 0.02)
		paid := cryptoTestReceipt(intent, "tx-cents-short", paidAtomic, int(policy.creditConfirmations), quotedAt.Add(5*time.Minute), model.CryptoReceiptStateConfirmed)
		held := *paid
		held.State = model.CryptoReceiptStateReview
		held.ReviewReason = model.CryptoReviewReasonUnderpaid

		ended := policy.onTimeUntil(intent).Add(time.Hour)
		for _, c := range []struct {
			name    string
			receipt *model.CryptoPaymentReceipt
			now     time.Time
		}{
			{"while the quote is open", paid, quotedAt.Add(10 * time.Minute)},
			{"once the quote ended", paid, ended},
			{"held as underpaid before", &held, ended},
		} {
			view := cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{c.receipt}, policy, c.now)
			if view.Action != cryptoIntentActionCredit {
				t.Errorf("%s %s: action %d, status %s %s, want the payment credited", asset, c.name, view.Action, view.Status, view.ReviewReason)
				continue
			}
			connect.AssertEqual(t, view.CreditUsd, intent.PriceUsdNanoCents)
			connect.AssertEqual(t, view.Late, false)
			connect.AssertEqual(t, view.RemainingAtomic, int64(0))
			connect.AssertEqual(t, view.ReceivedAtomic, paidAtomic)
			connect.AssertEqual(t, view.CreditReceipts, cryptoTestKeys(c.receipt))
		}
	}
}

// How a payment comes up short: the buyer types the plain dollar price into a
// wallet whose rate is 0.3% above the quote's. The quote asks 0.5% more than
// the price (its buffer), so what arrives is 99.2% of it.
func TestCryptoPlainPriceTypedIntoAWalletIsCredited(t *testing.T) {
	quotedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, priceUsd := range []float64{3, 20, 40, 100} {
		policy := cryptoTestPolicy(model.CryptoAssetBtc)
		intent := cryptoShortfallTestIntent(t, model.CryptoAssetBtc, priceUsd, quotedAt)
		walletRateUsd := intent.RateUsd * 1.003
		sent := cryptoTestReceipt(
			intent, "tx-plain-price", int64(priceUsd/walletRateUsd*100_000_000),
			1, quotedAt.Add(20*time.Minute), model.CryptoReceiptStateConfirmed,
		)
		view := cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{sent}, policy, quotedAt.Add(21*time.Minute))
		if view.Action != cryptoIntentActionCredit || view.CreditUsd != intent.PriceUsdNanoCents {
			t.Errorf("$%v typed into a wallet, %d of %d satoshis: %s, want it credited at the price", priceUsd, sent.AmountAtomic, intent.AmountAtomic, view.Status)
		}
	}
}

// The larger of 1% and 5 cents may be missing, and never more than 5% of the
// price: what is short by more is still to be topped up while the quote is
// open, and held as underpaid once it ended.
func TestCryptoPaymentShortByMoreThanAllowedIsHeld(t *testing.T) {
	quotedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		priceUsd float64
		shortUsd float64
		pays     bool
	}{
		// 5 cents is the larger under $5
		{3, 0.05, true},
		{3, 0.0501, false},
		{4.99, 0.05, true},
		{4.99, 0.051, false},
		// the same at $5
		{5, 0.05, true},
		{5, 0.0501, false},
		// 1% is the larger over it
		{20, 0.20, true},
		{20, 0.201, false},
		{40, 0.40, true},
		{40, 0.401, false},
		{100, 1, true},
		{100, 1.001, false},
		// under a dollar the cents are bounded: a small invoice is not given
		// away
		{0.75, 0.0375, true},
		{0.75, 0.0376, false},
		{0.10, 0.005, true},
		{0.10, 0.05, false},
		{0.05, 0.05, false},
	} {
		policy := cryptoTestPolicy(model.CryptoAssetXmr)
		intent := cryptoShortfallTestIntent(t, model.CryptoAssetXmr, c.priceUsd, quotedAt)
		paid := cryptoTestReceipt(
			intent, "tx-short", intent.AmountAtomic-cryptoShortfallTestPart(intent, c.shortUsd),
			1, quotedAt.Add(5*time.Minute), model.CryptoReceiptStateConfirmed,
		)
		receipts := []*model.CryptoPaymentReceipt{paid}
		open := cryptoEvaluateIntent(intent, receipts, policy, quotedAt.Add(10*time.Minute))
		ended := cryptoEvaluateIntent(intent, receipts, policy, intent.ExpiresAt.Add(time.Hour))
		if c.pays {
			if open.Action != cryptoIntentActionCredit || ended.Action != cryptoIntentActionCredit {
				t.Errorf("$%v short by $%v: %s then %s, want it credited", c.priceUsd, c.shortUsd, open.Status, ended.Status)
			}
			continue
		}
		if open.Status != CryptoPaymentStatusSeen || open.Action != cryptoIntentActionNone || open.RemainingAtomic != intent.AmountAtomic-paid.AmountAtomic {
			t.Errorf("$%v short by $%v while open: %s, remaining %d, want it to be topped up", c.priceUsd, c.shortUsd, open.Status, open.RemainingAtomic)
		}
		if ended.Action != cryptoIntentActionReview || ended.ActionReason != model.CryptoReviewReasonUnderpaid {
			t.Errorf("$%v short by $%v once ended: %s %s, want it held as underpaid", c.priceUsd, c.shortUsd, ended.Status, ended.ActionReason)
		}
	}
}

// The limit of every coin, to its smallest unit: the amount less the larger of
// 1% of the price and 5 cents, a part of a unit in the buyer's favor. Exactly
// that is credited at the price, one unit less is held, and an overpayment is
// credited at the price and no more. The limit is worked out here in whole
// numbers, apart from the rule's own code.
func TestCryptoEveryCoinIsPaidFromItsLimitToTheUnit(t *testing.T) {
	quotedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for asset := range cryptoShortfallTestRates {
		policy := cryptoTestPolicy(asset)
		for _, priceCents := range []int64{300, 499, 500, 501, 2_000, 4_000, 9_999} {
			intent := cryptoShortfallTestIntent(t, asset, float64(priceCents)/100, quotedAt)
			// hundredths of a cent of the price: all of it, less 1% or 5 cents
			limit := big.NewInt(100*priceCents - max(priceCents, 500))
			limit.Mul(limit, big.NewInt(intent.AmountAtomic))
			limit.Quo(limit, big.NewInt(100*priceCents))
			limitAtomic := limit.Int64()

			ended := policy.onTimeUntil(intent).Add(time.Hour)
			for _, c := range []struct {
				name       string
				paidAtomic int64
				pays       bool
			}{
				{"one unit under the limit", limitAtomic - 1, false},
				{"at the limit", limitAtomic, true},
				{"in full", intent.AmountAtomic, true},
				{"overpaid", 2 * intent.AmountAtomic, true},
			} {
				paid := cryptoTestReceipt(intent, "tx-limit", c.paidAtomic, int(policy.creditConfirmations), quotedAt.Add(5*time.Minute), model.CryptoReceiptStateConfirmed)
				view := cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{paid}, policy, ended)
				if !c.pays {
					if view.Action != cryptoIntentActionReview || view.ActionReason != model.CryptoReviewReasonUnderpaid {
						t.Errorf("%s $%d.%02d %s, %d of %d: %s %s, want it held as underpaid", asset, priceCents/100, priceCents%100, c.name, c.paidAtomic, intent.AmountAtomic, view.Status, view.ActionReason)
					}
					continue
				}
				if view.Action != cryptoIntentActionCredit || view.CreditUsd != intent.PriceUsdNanoCents {
					t.Errorf("%s $%d.%02d %s, %d of %d: %s %s, want it credited at the price", asset, priceCents/100, priceCents%100, c.name, c.paidAtomic, intent.AmountAtomic, view.Status, view.ReviewReason)
				}
			}
		}
	}
}

// Parts are added up as before, and their sum may be short by the same: the
// first part alone waits for the rest, both together are credited at the price
// at the shallower one's depth, and a sum short by more is held.
func TestCryptoPartialPaymentsMayBeShortTogether(t *testing.T) {
	quotedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	policy := cryptoTestPolicy(model.CryptoAssetXmr)
	intent := cryptoShortfallTestIntent(t, model.CryptoAssetXmr, 3, quotedAt)
	during := quotedAt.Add(20 * time.Minute)
	part := func(txId string, amountAtomic int64, confirmations int, state string) *model.CryptoPaymentReceipt {
		return cryptoTestReceipt(intent, txId, amountAtomic, confirmations, quotedAt.Add(5*time.Minute), state)
	}
	first := part("tx-first", cryptoShortfallTestPart(intent, 2), 4, model.CryptoReceiptStateConfirmed)
	restAtomic := intent.AmountAtomic - first.AmountAtomic

	view := cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{first}, policy, during)
	connect.AssertEqual(t, view.Status, CryptoPaymentStatusSeen)
	connect.AssertEqual(t, view.Action, cryptoIntentActionNone)
	connect.AssertEqual(t, view.RemainingAtomic, restAtomic)

	// 4 cents short together: in the mempool the second is not deep enough yet
	secondAtomic := restAtomic - cryptoShortfallTestPart(intent, 0.04)
	second := part("tx-second", secondAtomic, 0, model.CryptoReceiptStateSeen)
	view = cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{first, second}, policy, during)
	connect.AssertEqual(t, view.Status, CryptoPaymentStatusConfirming)
	connect.AssertEqual(t, view.Confirmations, 0)
	connect.AssertEqual(t, view.Action, cryptoIntentActionNone)
	connect.AssertEqual(t, view.RemainingAtomic, int64(0))

	second = part("tx-second", secondAtomic, 1, model.CryptoReceiptStateConfirmed)
	view = cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{first, second}, policy, during)
	connect.AssertEqual(t, view.Action, cryptoIntentActionCredit)
	connect.AssertEqual(t, view.Confirmations, 1)
	connect.AssertEqual(t, view.CreditUsd, intent.PriceUsdNanoCents)
	connect.AssertEqual(t, view.CreditReceipts, cryptoTestKeys(first, second))

	// 6 cents short together
	second = part("tx-second", restAtomic-cryptoShortfallTestPart(intent, 0.06), 1, model.CryptoReceiptStateConfirmed)
	view = cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{first, second}, policy, during)
	connect.AssertEqual(t, view.Status, CryptoPaymentStatusSeen)
	view = cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{first, second}, policy, intent.ExpiresAt.Add(time.Hour))
	connect.AssertEqual(t, view.ActionReason, model.CryptoReviewReasonUnderpaid)
	connect.AssertEqual(t, view.ReviewReceipts, cryptoTestKeys(first, second))
}

// A payment that came after its quote is still valued at its first-seen rate
// and credited at that value; the value may be short of the price by the same
// share, and by no more.
func TestCryptoLatePaymentShortByCents(t *testing.T) {
	quotedAt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	policy := cryptoTestPolicy(model.CryptoAssetXmr)
	rateUsd := 100.0
	for _, c := range []struct {
		priceUsd float64
		// at $100 a coin, 10^12 piconero to the coin: a cent is 10^8
		lateAtomic int64
		valueUsd   float64
		pays       bool
	}{
		{3, 29_600_000_000, 2.96, true},
		{3, 29_500_000_000, 2.95, true},
		{3, 29_499_000_000, 2.9499, false},
		{40, 396_000_000_000, 39.60, true},
		{40, 395_990_000_000, 39.599, false},
	} {
		intent := cryptoShortfallTestIntent(t, model.CryptoAssetXmr, c.priceUsd, quotedAt)
		late := cryptoTestReceipt(intent, "tx-late", c.lateAtomic, 1, intent.ExpiresAt.Add(time.Minute), model.CryptoReceiptStateConfirmed)
		late.FirstSeenRateUsd = &rateUsd
		view := cryptoEvaluateIntent(intent, []*model.CryptoPaymentReceipt{late}, policy, intent.ExpiresAt.Add(time.Hour))
		if !c.pays {
			if view.ActionReason != model.CryptoReviewReasonLateUnderpaid {
				t.Errorf("$%v late for $%v: %s %s, want it held as late_underpaid", c.valueUsd, c.priceUsd, view.Status, view.ActionReason)
			}
			continue
		}
		if view.Action != cryptoIntentActionCredit {
			t.Errorf("$%v late for $%v: %s %s, want it credited", c.valueUsd, c.priceUsd, view.Status, view.ActionReason)
			continue
		}
		connect.AssertEqual(t, view.Late, true)
		// at what it is worth, not at the price
		connect.AssertEqual(t, view.CreditUsd, model.UsdToNanoCents(c.valueUsd))
	}
}

// USDC takes the same rule where the payment names its quote: the webhook, the
// chain leg and the receiver leg all decide here. It accepted one cent. What
// is short by more is recorded as underpaid, and a payment that names no open
// quote is not credited by a near amount.
func TestSolanaUsdcPaymentShortByCentsIsCredited(t *testing.T) {
	t.Cleanup(setCryptoPayConfigForTest(cryptoTestConfig()))
	previousReceivers := solanaReceiverAddresses
	solanaReceiverAddresses = []string{"SyntheticShortfallReceiver1111111111111111111"}
	t.Cleanup(func() {
		solanaReceiverAddresses = previousReceivers
	})
	reference := solanaSyntheticReference("shortfall")
	networkId := server.NewId()
	for _, c := range []struct {
		// the price plus the quote's sub-cent suffix
		quotedUsd   float64
		receivedUsd float64
		pays        bool
	}{
		{3.004321, 3.004321, true},
		{3.004321, 3.00, true},
		{3.004321, 2.98, true},
		{3.004321, 2.954321, true},
		{3.004321, 2.95, false},
		{40.004321, 39.61, true},
		{40.004321, 39.60, false},
		{40.004321, 3.004321, false},
	} {
		lookups := &fakeSolanaChainLookups{intents: map[string]*model.PaymentIntentSearchResult{
			reference: {
				NetworkId:         &networkId,
				PaymentReference:  reference,
				ExpectedAmountUsd: c.quotedUsd,
				SubscriptionPlan:  model.SolanaPlanYearly,
			},
		}}
		decision := solanaDecidePayment(solanaTestPayment(reference, "sig-shortfall", c.receivedUsd), lookups)
		if !c.pays {
			if decision.action != solanaPaymentActionRecord || decision.unfulfilled.Reason != model.SolanaUnfulfilledReasonUnderpaid {
				t.Errorf("%v USDC for a quote of %v: action %d, want it recorded as underpaid", c.receivedUsd, c.quotedUsd, decision.action)
			}
			continue
		}
		if decision.action != solanaPaymentActionCredit {
			t.Errorf("%v USDC for a quote of %v: action %d, want it credited", c.receivedUsd, c.quotedUsd, decision.action)
			continue
		}
		connect.AssertEqual(t, decision.intent.PaymentReference, reference)
		connect.AssertEqual(t, decision.tokenAmountUsd, c.receivedUsd)

		// the same payment without the reference: recorded for an operator
		unnamed := solanaDecidePayment(solanaTestPayment(solanaSyntheticReference("shortfall-other"), "sig-unnamed", c.receivedUsd), lookups)
		connect.AssertEqual(t, unnamed.action, solanaPaymentActionRecord)
		connect.AssertEqual(t, unnamed.unfulfilled.Reason, model.SolanaUnfulfilledReasonNoIntent)
	}
}
