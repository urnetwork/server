package controller

// The amount leg's memo grace is its setting
// (SolanaUnfulfilledAmountMatchSettings.MemoGrace): the same recorded payment
// stays recorded inside the default grace and is credited once a grace it has
// passed applies. Database-backed, with the fake chain of
// solana_unfulfilled_amount_match_db_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func TestSolanaReconcileAmountLegWaitsOutItsMemoGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		test := newSolanaAmountLegTest(t, ctx)

		networkId, reference, amountMicro := test.quote("grace", 6, 2450, 5*time.Minute)
		signature := test.pay("grace", amountMicro, 3*time.Minute)
		reconcile := func(settings *SolanaUnfulfilledAmountMatchSettings) *PaymentReconcileRunResult {
			result, err := RunPaymentReconciliationWithOptions(
				reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{
					Stores:                               []string{model.SubscriptionMarketSolana},
					SolanaUnfulfilledAmountMatchSettings: settings,
				},
			)
			connect.AssertEqual(t, err, nil)
			return result
		}

		// three minutes old: inside the default ten
		connect.AssertEqual(t, DefaultSolanaUnfulfilledAmountMatchSettings().MemoGrace, 10*time.Minute)
		result := reconcile(nil)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		test.assertUncredited(networkId, reference, signature)

		// a grace of two minutes has passed
		settings := DefaultSolanaUnfulfilledAmountMatchSettings()
		settings.MemoGrace = 2 * time.Minute
		result = reconcile(settings)
		credited := test.events(result, model.PaymentReconcileActionCredited)
		connect.AssertEqual(t, len(credited), 1)
		connect.AssertEqual(t, credited[0].Details["leg"], solanaAmountLegName)
		test.assertCreditedOnce(networkId, reference, signature)

		// no record is examined at all when the leg reads none back
		settings.MaxAge = 0
		result = reconcile(settings)
		connect.AssertEqual(t, len(test.events(result, model.PaymentReconcileActionCredited)), 0)
		test.assertCreditedOnce(networkId, reference, signature)
	})
}
