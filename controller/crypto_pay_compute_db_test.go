//go:build sidecar_pending

package controller

// Compute credits on the crypto rail, on the private stack's PostgreSQL and Redis (crypto_pay_compute.go; entry 23
// §48.8, D-TIER-14, TIER-6): an invoice credited by the scanner and the reconciler at once is one purchase lot, market
// crypto, named by the invoice, and a third credit adds nothing; no new-account limit binds a crypto purchase while the
// daily load and the balance cap do, and one credited past them is flagged; a void that wins the one-shot reverses the
// lot; and a payment gone from the chain at its final depth reverses the lot, the invoice held for review, an
// operator's credit refused under the reversed reference. Under -tags sidecar_pending, since the ledger's tables are
// MG-C1's.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The test's compute ledger for the rail: the store env's, until the test ends.
func testCryptoComputeLedger(t testing.TB) *testComputeStoreEnv {
	store := newTestComputeStoreEnv(t)
	previous := cryptoComputeDeps
	cryptoComputeDeps = store.deps
	t.Cleanup(func() { cryptoComputeDeps = previous })
	return store
}

// The credit of intent's whole payment by receipt.
func testCryptoComputeCredit(intent *model.CryptoPaymentIntent, receipt *model.CryptoPaymentReceipt) *cryptoCredit {
	return &cryptoCredit{
		usdNanoCents: intent.PriceUsdNanoCents,
		receipts:     []model.CryptoPaymentReceiptKey{receipt.Key()},
		receiptUsd:   map[model.CryptoPaymentReceiptKey]model.NanoCents{receipt.Key(): intent.PriceUsdNanoCents},
	}
}

// TIER-6's $25 in Monero: the invoice names compute_credits and a quantity of 5; the rail credits it twice at once and
// once more after, and $25 arrives once, a crypto lot naming the invoice, kept by no payer.
func TestCryptoComputeCreditsCreditOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptocomputeonce")
		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 25, 601)
		connect.AssertEqual(t, cryptoComputeQuantity(intent), int64(5))
		receipt := cryptoDbReceipt(t, ctx, intent, "tx-compute-once", intent.AmountAtomic, 1)

		start := make(chan struct{})
		var wait sync.WaitGroup
		results := make([]bool, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				<-start
				results[i], errs[i] = cryptoCreditIntent(clientSession, intent, testCryptoComputeCredit(intent, receipt))
			}()
		}
		close(start)
		wait.Wait()
		connect.AssertEqual(t, errs[0], nil)
		connect.AssertEqual(t, errs[1], nil)
		connect.AssertEqual(t, results[0] != results[1], true)

		lot := store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String())
		if lot == nil {
			t.Fatal("no crypto lot")
		}
		connect.AssertEqual(t, lot.Kind, sidecarmodel.ComputeLotKindPurchase)
		connect.AssertEqual(t, lot.NetworkId.String(), networkId.String())
		connect.AssertEqual(t, lot.AmountNanoUsd, 25*sidecarmodel.ComputeCreditNanoUsd)
		connect.AssertEqual(t, lot.ExpireTime, (*time.Time)(nil))
		connect.AssertEqual(t, store.credited(networkId), float64(25))
		credited := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
		connect.AssertEqual(t, credited.CreditedAt != nil, true)
		connect.AssertEqual(t, model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId)[0].State, model.CryptoReceiptStateCredited)

		again, err := cryptoCreditIntent(clientSession, credited, testCryptoComputeCredit(intent, receipt))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again, false)
		// a stale copy of the invoice, as a racing scanner holds it, credits nothing more either
		again, err = cryptoCreditIntent(clientSession, intent, testCryptoComputeCredit(intent, receipt))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again, false)
		connect.AssertEqual(t, store.credited(networkId), float64(25))
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM compute_lot WHERE network_id = $1`, networkId), int64(1))
	})
}

// TIER-6's limits: no new-account limit binds a crypto invoice, which a card's purchase of the same would pass; the
// $1,500 daily load does, past which the next invoice is refused; the $10,000 cap does too; and an invoice credited
// past the daily load (paid after others) is credited and flagged for review.
func TestCryptoComputeLimitsAreTheDailyLoadAndTheCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptocomputelimits")
		ledger := sidecarmodel.DefaultComputeLedgerSettings()

		// sales closed until a service the network may use can spend
		_, refusal := cryptoComputeIntentRequest(clientSession, model.CryptoAssetXmr, networkId, 5)
		if refusal == nil || refusal.Error.Code != CryptoComputeErrorCodeSalesClosed {
			t.Fatalf("closed sales: %+v", refusal)
		}
		testComputeSpendableSale.open(networkId)

		credit := func(ref string, usd int64) {
			t.Helper()
			_, err := sidecarcontroller.ComputeCreditLot(store.env, ctx, ledger, &sidecarcontroller.ComputeCreditRequest{
				NetworkId: networkId, Kind: sidecarmodel.ComputeLotKindPurchase, Market: sidecarmodel.ComputeMarketCrypto,
				MarketRef: ref, AmountNanoUsd: usd * sidecarmodel.ComputeCreditNanoUsd,
			})
			connect.AssertEqual(t, err, nil)
		}
		request, refusal := cryptoComputeIntentRequest(clientSession, model.CryptoAssetXmr, networkId, 20)
		connect.AssertEqual(t, refusal, (*CryptoPaymentIntentResult)(nil))
		connect.AssertEqual(t, request.item, CryptoItemComputeCredits)
		connect.AssertEqual(t, request.priceUsd, float64(100))
		connect.AssertEqual(t, request.delivery, model.CryptoDeliveryAccount)
		credit("synthetic-invoice-0", 100)

		// a new network's second $100 today: past the new-account $100 a day for a card, not for crypto
		card, err := sidecarcontroller.ComputePurchaseCheck(store.env, ctx, ledger, store.deps.Secrets(), &sidecarcontroller.ComputePurchaseRequest{
			NetworkId: networkId, AmountNanoUsd: 100 * sidecarmodel.ComputeCreditNanoUsd,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, card.Allowed, false)
		_, refusal = cryptoComputeIntentRequest(clientSession, model.CryptoAssetXmr, networkId, 20)
		connect.AssertEqual(t, refusal, (*CryptoPaymentIntentResult)(nil))

		// $1,500 in fifteen invoices: the daily load binds the next
		for i := 1; i < 15; i += 1 {
			credit(fmt.Sprintf("synthetic-invoice-%d", i), 100)
		}
		_, refusal = cryptoComputeIntentRequest(clientSession, model.CryptoAssetXmr, networkId, 1)
		if refusal == nil || refusal.Error.Code != CryptoComputeErrorCodeDailyLimit || !strings.Contains(refusal.Error.Message, "$1500") {
			t.Fatalf("past the daily load: %+v", refusal)
		}

		// an invoice paid past the load is credited, and flagged
		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 5, 602)
		receipt := cryptoDbReceipt(t, ctx, intent, "tx-compute-past", intent.AmountAtomic, 1)
		credited, err := cryptoCreditIntent(clientSession, intent, testCryptoComputeCredit(intent, receipt))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, store.metrics.Value("urnetwork_compute_alarms_total", sidecarcontroller.ComputeAlarmPurchaseFlagged), float64(1))
		connect.AssertEqual(t, store.credited(networkId), float64(1505))

		// the cap: an operator's $9,998 adjustment on another network leaves no room for $5
		capped, _, cappedSession := cryptoDbTestNetwork(t, ctx, "cryptocomputecap")
		testComputeSpendableSale.open(capped)
		_, err = sidecarcontroller.ComputeCreditLot(store.env, ctx, ledger, &sidecarcontroller.ComputeCreditRequest{
			NetworkId: capped, Kind: sidecarmodel.ComputeLotKindAdjustment, Market: sidecarmodel.ComputeMarketManual,
			MarketRef: "synthetic-case-1", AmountNanoUsd: 9_998 * sidecarmodel.ComputeCreditNanoUsd,
		})
		connect.AssertEqual(t, err, nil)
		_, refusal = cryptoComputeIntentRequest(cappedSession, model.CryptoAssetXmr, capped, 1)
		if refusal == nil || refusal.Error.Code != CryptoComputeErrorCodeBalanceCap {
			t.Fatalf("past the cap: %+v", refusal)
		}
	})
}

// The payment reconciliation session now commits the invoice and lot
// together. Neither a second session nor a later sweep is required.
func TestCryptoComputeCreditOnAPinnedSessionIncludesItsLot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptocomputepinned")
		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 15, 605)
		receipt := cryptoDbReceipt(t, ctx, intent, "tx-compute-pinned", intent.AmountAtomic, 1)
		var credited bool
		var err error
		server.Db(ctx, func(conn server.PgConn) {
			credited, err = cryptoCreditIntentInConn(conn, clientSession, intent, testCryptoComputeCredit(intent, receipt))
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt != nil, true)
		lot := store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String())
		if lot == nil || lot.AmountNanoUsd != 15*sidecarmodel.ComputeCreditNanoUsd {
			t.Fatalf("the pinned lot: %+v", lot)
		}
		connect.AssertEqual(t, *CryptoComputeLotSweep(ctx), CryptoComputeLotSweepResult{})
		connect.AssertEqual(t, store.credited(networkId), float64(15))
	})
}

// A void that wins the invoice's one-shot after the lot was written reverses the lot: a voided invoice buys nothing.
func TestCryptoComputeVoidReversesTheLot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptocomputevoid")
		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 10, 603)
		receipt := cryptoDbReceipt(t, ctx, intent, "tx-compute-void", intent.AmountAtomic, 1)
		// The first credit reached the ledger, but only the database portion
		// completed before the operator won the invoice one-shot.
		_, err := cryptoCreditComputeLot(ctx, cryptoComputeDepsFilled(), intent, 10*sidecarmodel.ComputeCreditNanoUsd)
		connect.AssertEqual(t, err, nil)
		// the operator's void lands while a scanner holds the invoice as it read it
		connect.AssertEqual(t, model.VoidCryptoPaymentIntent(ctx, intent.IntentId, server.NowUtc()), true)
		credited, err := cryptoCreditIntent(clientSession, intent, testCryptoComputeCredit(intent, receipt))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, false)
		lot := store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String())
		if lot == nil || lot.ReversedTime == nil {
			t.Fatalf("the voided invoice's lot stands: %+v", lot)
		}
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt, (*time.Time)(nil))
	})
}

// TIER-6's orphan: a credited payment the daemon no longer shows at its final depth reverses the invoice's lot, the
// receipt held for review as orphaned and the invoice open again; an operator's credit of it is refused under the
// reversed reference, so the payment is never credited twice by the same lot.
func TestCryptoComputeOrphanReversesTheLot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		moneroReconcileHasCredentials = func() bool { return true }
		cryptoTestStandardRates(t)
		wallet := newFakeCryptoWallet(model.CryptoAssetXmr)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: wallet})
		store := testCryptoComputeLedger(t)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cryptocomputeorphan")

		intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 25, 604)
		receipt := cryptoDbReceipt(t, ctx, intent, "tx-compute-gone", intent.AmountAtomic, 12)
		credited, err := cryptoCreditIntent(clientSession, intent, testCryptoComputeCredit(intent, receipt))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		model.MarkCryptoPaymentReceiptsFinalInConn(nil, ctx, model.CryptoAssetXmr, []model.CryptoPaymentReceiptKey{receipt.Key()}, server.NowUtc())
		model.SetCryptoScanCursorSuccessInConn(nil, ctx, model.CryptoAssetXmr, 1000, 1000, 1000, 1000, server.NowUtc())

		result, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketMonero}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.StoreResults[model.SubscriptionMarketMonero].Ended, 1)

		lot := store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String())
		if lot == nil || lot.ReversedTime == nil {
			t.Fatalf("the orphaned payment's lot stands: %+v", lot)
		}
		orphaned := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
		connect.AssertEqual(t, orphaned.CreditedAt, (*time.Time)(nil))
		for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intent.IntentId) {
			connect.AssertEqual(t, receipt.State, model.CryptoReceiptStateReview)
			connect.AssertEqual(t, receipt.ReviewReason, model.CryptoReviewReasonOrphaned)
		}

		// a run again reverses nothing more
		_, err = RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketMonero}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM compute_lot WHERE network_id = $1`, networkId), int64(1))

		// the payment found on the chain after all is an operator's manual lot, never the reversed reference again
		_, err = CryptoOperatorCredit(clientSession, intent.IntentId, false)
		connect.AssertEqual(t, errors.Is(err, errCryptoComputeLotReversed), true)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt, (*time.Time)(nil))
	})
}

// QD-1967. An existing id-based lot, a concurrent delivery and an
// operator's refund survive the unlink. No second lot can be created,
// including by an old scanner still holding the pre-unlink invoice.
func TestCryptoComputeUnlinkAndOperatorReversal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		cryptoTestSanctions(t, map[string]bool{}, nil)
		networkId, _, client := cryptoDbTestNetwork(t, ctx, "cryptocomputeunlink")
		before := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 10, 607)
		cryptoRefundTestCredit(t, ctx, client, before, "tx-compute-linked")
		after := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 25, 608)
		cryptoRefundTestCredit(t, ctx, client, after, "tx-compute-unlink")
		first := store.lot(sidecarmodel.ComputeMarketCrypto, before.IntentId.String())
		second := store.lot(sidecarmodel.ComputeMarketCrypto, after.IntentId.String())
		if first == nil || second == nil {
			t.Fatal("missing original compute lots")
		}
		_, err := CryptoOperatorRefund(client, before.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, store.lot(sidecarmodel.ComputeMarketCrypto, before.IntentId.String()).ReversedTime != nil, true)

		// Both orderings must leave exactly the same post-unlink references.
		start := make(chan struct{})
		credit := make(chan error, 1)
		go func() {
			<-start
			_, err := cryptoCreditComputeLot(ctx, cryptoComputeDepsFilled(), after, 25*sidecarmodel.ComputeCreditNanoUsd)
			credit <- err
		}()
		now := server.NowUtc()
		close(start)
		model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now)
		if err := <-credit; err != nil && !errors.Is(err, errCryptoComputeInvoiceClosed) {
			t.Fatal(err)
		}
		// FOR UPDATE SKIP LOCKED may have skipped the competing delivery.
		model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now)
		_, err = cryptoCreditComputeLot(ctx, cryptoComputeDepsFilled(), after, 25*sidecarmodel.ComputeCreditNanoUsd)
		connect.AssertEqual(t, errors.Is(err, errCryptoComputeInvoiceClosed), true)
		for _, intent := range []*model.CryptoPaymentIntent{before, after} {
			if store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String()) != nil {
				t.Fatal("unlink retained a database link to the invoice")
			}
			reference := model.CryptoInvoiceUnlinkKeys(intent.IntentId, nil).ComputeLotReference()
			lot := store.lot(sidecarmodel.ComputeMarketCrypto, reference)
			if lot == nil || (intent == before && (lot.LotId != first.LotId || lot.ReversedTime == nil)) ||
				(intent == after && (lot.LotId != second.LotId || lot.ReversedTime != nil)) {
				t.Fatalf("unlink changed the lot or its reversal for %s", intent.IntentId)
			}
		}
		target := CryptoRefundTarget{IntentId: &after.IntentId}
		_, err = CryptoOperatorCommitRefund(client, target, cryptoRefundTestPayout, "", "stale")
		connect.AssertEqual(t, errors.Is(err, ErrCryptoRefundDigestMismatch), true)
		_, err = CryptoOperatorRefund(client, after.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		_, err = CryptoOperatorRefund(client, after.IntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, errors.Is(err, errCryptoRefundRefused), true)
		reference := model.CryptoInvoiceUnlinkKeys(after.IntentId, nil).ComputeLotReference()
		connect.AssertEqual(t, store.lot(sidecarmodel.ComputeMarketCrypto, reference).ReversedTime != nil, true)
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM compute_lot WHERE network_id = $1`, networkId), int64(2))
	})
}

// QD-1967. Simulate a legacy reconciliation commit before its lot sweep.
// The payment value may be smaller than the invoice's original price.
func testCryptoComputeOwed(t testing.TB, ctx context.Context, networkId server.Id, slot int64) *model.CryptoPaymentIntent {
	t.Helper()
	intent := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, CryptoItemComputeCredits, 25, slot)
	server.Tx(ctx, func(tx server.PgTx) {
		if !model.MarkCryptoPaymentIntentCreditedInTx(tx, ctx, intent.IntentId, server.NowUtc(), 17_000_000_000) {
			t.Fatal("legacy credit failed")
		}
	})
	return intent
}

// A failed rekey rolls back the credit and leaves the invoice recoverable.
// The retry then unlinks once. Two sweeps and a stale scanner add nothing.
func TestCryptoComputeUnlinkRecoversAnOwedLot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "cryptocomputeowed")
		intent := testCryptoComputeOwed(t, ctx, networkId, 609)
		now := server.NowUtc()
		reference := model.CryptoInvoiceUnlinkKeys(intent.IntentId, nil).ComputeLotReference()
		// Fail the invoice update after the credit and rekey in the isolated test database.
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ALTER TABLE crypto_payment_intent ADD CONSTRAINT test_compute_unlink CHECK (unlinked_at IS NULL) NOT VALID`))
		})
		var failure error
		server.HandleError(func() {
			model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now)
		}, func(err error) {
			failure = err
		})
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ALTER TABLE crypto_payment_intent DROP CONSTRAINT test_compute_unlink`))
		})
		if failure == nil || !strings.Contains(failure.Error(), "test_compute_unlink") {
			t.Fatalf("expected the test transaction failure, got %v", failure)
		}
		linked := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
		if linked.NetworkId == nil || *linked.NetworkId != networkId || linked.UnlinkedAt != nil || linked.CreditedAt == nil {
			t.Fatal("failed unlink removed the sweep's source")
		}
		connect.AssertEqual(t, store.credited(networkId), float64(0))
		model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now)
		again := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
		if again.NetworkId != nil || again.UnlinkedAt == nil {
			t.Fatal("successful unlink retained the network")
		}
		lot := store.lot(sidecarmodel.ComputeMarketCrypto, reference)
		if lot == nil || lot.NetworkId != networkId || lot.AmountNanoUsd != 17_000_000_000 || lot.ReversedTime != nil {
			t.Fatalf("the recovered lot: %+v", lot)
		}
		_, err := cryptoCreditComputeLot(ctx, cryptoComputeDepsFilled(), intent, 17_000_000_000)
		connect.AssertEqual(t, errors.Is(err, errCryptoComputeInvoiceClosed), true)
		for range 2 {
			connect.AssertEqual(t, *CryptoComputeLotSweep(ctx), CryptoComputeLotSweepResult{})
		}
		connect.AssertEqual(t, store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String()), (*sidecarmodel.ComputeLot)(nil))
		connect.AssertEqual(t, store.credited(networkId), float64(17))
	})
}

// A first delivery on a previously credited invoice races the unlink.
// Either may get the invoice lock. Only one grant and its keyed reference survive.
func TestCryptoComputeUnlinkRacesTheFirstGrant(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		store := testCryptoComputeLedger(t)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "cryptocomputegrant")
		intent := testCryptoComputeOwed(t, ctx, networkId, 610)
		now := server.NowUtc()
		start := make(chan struct{})
		grant := make(chan error, 1)
		go func() {
			<-start
			_, err := cryptoCreditComputeLot(ctx, cryptoComputeDepsFilled(), intent, 17_000_000_000)
			grant <- err
		}()
		close(start)
		model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now)
		if err := <-grant; err != nil && !errors.Is(err, errCryptoComputeInvoiceClosed) {
			t.Fatal(err)
		}
		// A locked invoice is skipped by the batch, then selected on its next pass.
		model.UnlinkCryptoPaymentIntents(ctx, now.Add(time.Hour), 100, now)
		reference := model.CryptoInvoiceUnlinkKeys(intent.IntentId, nil).ComputeLotReference()
		if lot := store.lot(sidecarmodel.ComputeMarketCrypto, reference); lot == nil || lot.AmountNanoUsd != 17_000_000_000 {
			t.Fatal("lost the first grant")
		}
		connect.AssertEqual(t, store.lot(sidecarmodel.ComputeMarketCrypto, intent.IntentId.String()), (*sidecarmodel.ComputeLot)(nil))
		connect.AssertEqual(t, store.credited(networkId), float64(17))
	})
}
