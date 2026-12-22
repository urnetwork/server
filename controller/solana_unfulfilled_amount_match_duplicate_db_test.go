package controller

// The amount leg's duplicate rule (solana_unfulfilled_amount_match.go): a
// recorded USDC payment that names one intent by its exact amount is not
// credited when the intent's network got another supporter term after the
// payment was sent. The customer paid again by another route, and a second
// term for one purchase is support's decision (a return, or a longer term).
// Database-backed, with the fake chain of solana_unfulfilled_amount_match_db_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A supporter term for the network, from startTime, a month long, paid.
func solanaAmountLegTestTerm(t testing.TB, ctx context.Context, networkId server.Id, market string, startTime time.Time) {
	paidEndTime := startTime.Add(solanaPlanDuration(model.SolanaPlanMonthly))
	err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          startTime,
		EndTime:            paidEndTime.Add(manualPaymentGracePeriod),
		NetRevenue:         model.UsdToNanoCents(6),
		SubscriptionMarket: market,
		TransactionId:      "SyntheticOtherTerm" + server.NewId().String(),
		PaidEndTime:        &paidEndTime,
	})
	connect.AssertEqual(t, err, nil)
}

// The reported shape: the exact payment of the one open intent, from an
// exchange whose memo matched no intent, and after it a payment in another
// coin that was credited (its term started after the USDC payment was sent).
// The customer asked for the USDC back. The reconcile leaves the payment
// recorded, however often it runs, and the network keeps the one term.
func TestSolanaReconcileLeavesAPaymentWhoseNetworkWasCreditedSince(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("again", 6, 2470, 30*time.Minute)
		signature := test.pay("again", amountMicro, 28*time.Minute)
		// paid again in another coin, credited after the USDC payment was sent
		solanaAmountLegTestTerm(t, ctx, networkId, cryptoAssetMarket(model.CryptoAssetSol), test.now.Add(-10*time.Minute))

		for range 2 {
			result := test.reconcile(false)
			if credited := test.events(result, model.PaymentReconcileActionCredited); len(credited) != 0 {
				t.Fatalf("the reconcile credited %d payments, want the payment of a network credited since left for support", len(credited))
			}
		}
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, reference).TxSignature, (*string)(nil))
		connect.AssertEqual(t, model.IsSolanaPaymentCompleted(ctx, signature), false)
		_, err := model.GetUnfulfilledSolanaPayment(ctx, signature)
		connect.AssertEqual(t, err, nil)
		// the one term: the other payment's
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana).count, 1)
	})
}

// A term that started before the payment holds nothing back: a network that
// buys another term while Pro paid once for it, and the payment is credited.
func TestSolanaReconcileCreditsAPaymentOfANetworkPaidBefore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("before", 6, 2480, 30*time.Minute)
		solanaAmountLegTestTerm(t, ctx, networkId, model.SubscriptionMarketStripe, test.now.Add(-20*24*time.Hour))
		signature := test.pay("before", amountMicro, 28*time.Minute)

		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 1)
		test.assertCreditedOnce(networkId, reference, signature)
	})
}

// Nor does a term bought before the payment that waits for paid days and starts
// after it: the payment buys a third term. Before, the waiting term read as paid
// after the payment, which was left for support and bought nothing.
func TestSolanaReconcileCreditsAPaymentOfANetworkWhoseTermWaits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("waits", 6, 2490, 30*time.Minute)
		solanaAmountLegTestTerm(t, ctx, networkId, model.SubscriptionMarketStripe, test.now.Add(-20*24*time.Hour))
		// bought 5 days ago, for the days from the 10th on
		solanaAmountLegTestTerm(t, ctx, networkId, model.SubscriptionMarketSolana, test.now.Add(15*24*time.Hour))
		waiting := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId: networkId,
			StartTime: waiting.startTime,
			EndTime:   waiting.endTime,
			Pro:       true,
		})
		solanaTestShiftCredits(ctx, networkId, 5*24*time.Hour)
		signature := test.pay("waits", amountMicro, 28*time.Minute)

		result := test.reconcile(false)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 1)
		connect.AssertEqual(t, *model.GetSolanaPaymentIntent(ctx, reference).TxSignature, signature)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana).count, 2)
	})
}
