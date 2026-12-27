package controller

// The settlement_pending leg on the test database: the purchase's records,
// the listing, the run on its one session and its audit rows are real; the
// grants, the chain and Stripe are fakes. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A full reconciliation run of the x402 store resolves each settlement_pending
// record the way the chain decides it, on the run's one session: the
// confirmed one granted and credited, the failed one settlement_failed, the
// one the chain does not show recorded for support. The records then list as
// resolved, so a later run reads none of them and grants nothing again.
func TestX402ReconcileSettlementPendingOnTheDatabase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer disableAllReconcileStores(t)()
		x402ReconcileHasCredentials = func() bool { return true }

		grants := &x402FakeGrants{granted: map[string]*X402Sku{}}
		chain := newX402FakeChain()
		prevProMonth := x402GrantProMonthFunc
		prevData := x402GrantDataFunc
		prevChain := newX402SettlementChainReaderFunc
		prevStripeEnabled := x402StripeRecordEnabledFunc
		t.Cleanup(func() {
			x402GrantProMonthFunc = prevProMonth
			x402GrantDataFunc = prevData
			newX402SettlementChainReaderFunc = prevChain
			x402StripeRecordEnabledFunc = prevStripeEnabled
		})
		grant := func(_ server.PgConn, ctx context.Context, networkId server.Id, sku *X402Sku, revenue model.NanoCents, response *X402SettleResponse, receipt *x402Receipt) error {
			return grants.grant(ctx, networkId, sku, revenue, response, receipt)
		}
		x402GrantProMonthFunc = grant
		x402GrantDataFunc = grant
		newX402SettlementChainReaderFunc = func() x402SettlementChainReader {
			return chain
		}
		x402StripeRecordEnabledFunc = func() bool { return false }

		ctx := context.Background()
		networkId := server.NewId()
		confirmed := x402PendingTestTransaction(31)
		failed := x402PendingTestTransaction(32)
		unconfirmed := x402PendingTestTransaction(33)
		for _, transaction := range []string{confirmed, failed, unconfirmed} {
			x402PendingTestRecord(networkId, x402PendingTestDataSku(), X402NetworkBase, transaction)
		}
		chain.states[confirmed] = x402ChainStateConfirmed
		chain.states[failed] = x402ChainStateFailed

		// read at once, and handed to support at the first read that does
		// not show it
		settings := DefaultPaymentReconcileSettings()
		settings.X402SettlementPendingDelay = 0
		settings.X402SettlementPendingMaxAge = 0
		options := &PaymentReconcileRunOptions{
			Stores:   []string{model.SubscriptionMarketX402},
			Settings: settings,
		}

		result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, t.Context()), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		evidenceActions := map[string][]string{}
		for _, event := range model.GetPaymentReconciliationEvents(ctx, result.RunId) {
			if event.Store == model.SubscriptionMarketX402 {
				evidenceActions[event.Evidence] = append(evidenceActions[event.Evidence], event.Action)
			}
		}
		for transaction, want := range map[string]string{
			confirmed:   model.PaymentReconcileActionCredited,
			failed:      model.PaymentReconcileActionSettlementFailed,
			unconfirmed: model.PaymentReconcileActionCreditUnfulfillable,
		} {
			if actions := evidenceActions[transaction]; len(actions) != 1 || actions[0] != want {
				t.Fatalf("the run recorded %v for a settlement_pending transaction, want [%s]", actions, want)
			}
		}
		connect.AssertEqual(t, result.Credited, 1)
		connect.AssertEqual(t, grants.calls, 1)
		connect.AssertNotEqual(t, grants.granted[confirmed], nil)
		connect.AssertEqual(t, len(model.GetUnresolvedSettlementPendingEvents(ctx, model.SubscriptionMarketX402, 10)), 0)
		_, watermarked := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketX402)
		connect.AssertEqual(t, watermarked, true)

		// resolved: a later run reads none of them and writes only its heartbeat
		reads := len(chain.reads)
		result, err = RunPaymentReconciliationWithOptions(reconcileTestSession(t, t.Context()), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, len(chain.reads), reads)
		connect.AssertEqual(t, grants.calls, 1)
		connect.AssertEqual(t, len(model.GetPaymentReconciliationEvents(ctx, result.RunId)), 1)
	})
}
