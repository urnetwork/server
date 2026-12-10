package controller

// Database-backed tests of the hourly reconcile's Bitcoin legs
// (reconcileCryptoAsset), through the composed path
// (RunPaymentReconciliationWithOptions, the Bitcoin store only) on the run's
// one session, with the connection guard of the reconcile tests: the credit of
// a covered review here, a credited payment that left the chain in
// crypto_pay_reconcile_btc_kept_db_test.go. The chain is the in-memory wallet
// of crypto_pay_fake_test.go as a Bitcoin reader: its credits stand over a
// reorg, and each payment names its senders for the sanctions screen (whose
// list is a fake). Needs the test database (server.DefaultTestEnv) and
// pro.yml. Every address, sender and transaction is synthetic.

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The in-memory wallet as the Bitcoin reader the reconcile reads: its credits
// stand whatever the chain does after (cryptoWalletKeepsCredits), and its read
// of a payment reads the pool as the chain readers do.
type cryptoReconcileTestBtcWallet struct {
	*fakeCryptoWallet
}

func (self *cryptoReconcileTestBtcWallet) KeepsCredits() bool {
	return true
}

// The in-memory wallet's read of a payment, after the pool's index of each
// address it paid, as the chain readers read it inside theirs
// (cryptoResolveAddresses): on the session the caller lends, or a connection
// of its own, which the reconcile tests' guard refuses during a run.
func (self *cryptoReconcileTestBtcWallet) Transaction(ctx context.Context, txId string) ([]*cryptoWalletReceipt, bool, error) {
	receipts, found, err := self.fakeCryptoWallet.Transaction(ctx, txId)
	if found {
		addresses := []string{}
		for _, receipt := range receipts {
			addresses = append(addresses, receipt.Address)
		}
		cryptoResolveAddresses(ctx, model.CryptoAssetBtc, addresses)
	}
	return receipts, found, err
}

// Turns Bitcoin on for the reconcile against the in-memory reader, credited at
// depth 2 and final at 6, with listed the senders the sanctions list holds.
// The pool's addresses are read as in production, from the database. Call
// after disableAllReconcileStores.
func cryptoReconcileTestBtc(t testing.TB, listed map[string]bool) *cryptoReconcileTestBtcWallet {
	config := cryptoCoinFlowConfig(model.CryptoAssetBtc)
	config.Assets[model.CryptoAssetBtc].CreditConfirmations = 2
	config.Assets[model.CryptoAssetBtc].FinalConfirmations = 6
	config.Assets[model.CryptoAssetBtc].ReorgWindowBlocks = 6
	wallet := &cryptoReconcileTestBtcWallet{fakeCryptoWallet: newFakeCryptoWallet(model.CryptoAssetBtc)}
	resolveAddresses := cryptoResolveAddresses
	// cryptoTestEnable restores the production read on cleanup
	cryptoTestEnable(t, config, map[string]*fakeCryptoWallet{model.CryptoAssetBtc: wallet.fakeCryptoWallet})
	cryptoResolveAddresses = resolveAddresses
	previousWalletFor := cryptoWalletFor
	cryptoWalletFor = func(asset string, settings *cryptoWalletSettings, assetConfig *CryptoPayAssetConfig) (cryptoWallet, error) {
		if asset == model.CryptoAssetBtc {
			return wallet, nil
		}
		return previousWalletFor(asset, settings, assetConfig)
	}
	t.Cleanup(func() { cryptoWalletFor = previousWalletFor })
	cryptoTestSanctions(t, listed, nil)
	cryptoRailReconcileHasCredentials = func() bool { return true }
	return wallet
}

// Records a receipt of the Bitcoin invoice at the output the in-memory reader
// reports for its address, 10 deep (block 991).
func cryptoReconcileTestBtcReceipt(
	t testing.TB,
	ctx context.Context,
	intent *model.CryptoPaymentIntent,
	txId string,
	amountAtomic int64,
	state string,
	reviewReason string,
) *model.CryptoPaymentReceipt {
	receipt := cryptoTestReceipt(intent, txId, amountAtomic, 10, server.NowUtc(), state)
	receipt.OutputKey = fakeCryptoOutputKey(model.CryptoAssetBtc, uint64(*intent.AddressIndex))
	receipt.ReviewReason = reviewReason
	inserted, stored := model.UpsertCryptoPaymentReceiptInConn(nil, ctx, receipt)
	connect.AssertEqual(t, inserted, true)
	return stored
}

// Puts a payment on the in-memory chain, in block 991, sent by senders.
func (self *cryptoReconcileTestBtcWallet) payFrom(txId string, index int64, amountAtomic int64, senders []string) {
	paid := self.pay(txId, uint64(index), uint64(amountAtomic))
	self.stateLock.Lock()
	paid.Senders = senders
	self.stateLock.Unlock()
	self.mine(txId, 991)
}

// One run of the Bitcoin store, or a dry run.
func cryptoReconcileTestBtcRun(t testing.TB, ctx context.Context, dryRun bool) *PaymentReconcileRunResult {
	result, err := RunPaymentReconciliationWithOptions(
		reconcileTestSession(t, ctx),
		&PaymentReconcileRunOptions{DryRun: dryRun, Stores: []string{model.SubscriptionMarketBitcoin}},
	)
	connect.AssertEqual(t, err, nil)
	return result
}

// Each receipt of the invoice as "<state>/<review reason>", in transaction
// order.
func cryptoReconcileTestReceiptStates(ctx context.Context, intentId server.Id) []string {
	receipts := model.GetCryptoPaymentReceiptsForIntent(ctx, intentId)
	slices.SortFunc(receipts, func(a *model.CryptoPaymentReceipt, b *model.CryptoPaymentReceipt) int {
		if a.TxId < b.TxId {
			return -1
		}
		if b.TxId < a.TxId {
			return 1
		}
		return 0
	})
	states := []string{}
	for _, receipt := range receipts {
		states = append(states, receipt.State+"/"+receipt.ReviewReason)
	}
	return states
}

// The hourly reconcile credits a Bitcoin review that a top-up covered only
// after the scanner's sanctions screen of every part's senders: an invoice
// whose top-up came from a listed sender is held for review (sanctions_hold)
// and not credited; one whose top-up the chain source cannot read now is left
// as it was, and a later run credits it once its senders read clean; a clean
// one is credited. A dry run holds and credits nothing, and would credit only
// a clean one. Each screen reads the pool on the run's session (the guard
// refuses a second connection). Root cause: the reconcile credited a covered
// review with no screen, so a payment whose senders the scanner's screen could
// not read (it waits: cryptoScreenRetry) was credited unscreened by the next
// hourly run.
func TestCryptoReconcileScreensACoveredBitcoinReviewBeforeItsCredit(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		const cleanSender = "bc1qsyntheticsendercleanxxxxxxxxxxxxxxxxx"
		const listedSender = "bc1qsyntheticsenderlistedxxxxxxxxxxxxxxxx"
		wallet := cryptoReconcileTestBtc(t, map[string]bool{listedSender: true})
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "btcreconcilescreen")

		// an invoice paid in two parts: the first held as underpaid, the top-up
		// confirmed and covering the rest, each sent by its senders (nil: the
		// chain source does not know the top-up now)
		covered := func(index int64, firstSenders []string, topUpSenders []string) *model.CryptoPaymentIntent {
			intent := cryptoDbCreateCoinbaseIntent(t, ctx, model.CryptoAssetBtc, &networkId, StripeItemData1Tib, 3, index, fmt.Sprintf("bc1qsyntheticscreen%05d", index))
			first := intent.AmountAtomic / 2
			firstTxId := fmt.Sprintf("tx-screen-%d-a", index)
			topUpTxId := fmt.Sprintf("tx-screen-%d-b", index)
			cryptoReconcileTestBtcReceipt(t, ctx, intent, firstTxId, first, model.CryptoReceiptStateReview, model.CryptoReviewReasonUnderpaid)
			cryptoReconcileTestBtcReceipt(t, ctx, intent, topUpTxId, intent.AmountAtomic-first, model.CryptoReceiptStateConfirmed, "")
			wallet.payFrom(firstTxId, index, first, firstSenders)
			if topUpSenders != nil {
				wallet.payFrom(topUpTxId, index, intent.AmountAtomic-first, topUpSenders)
			}
			return intent
		}
		creditedAt := func(intentId server.Id) *time.Time {
			return model.GetCryptoPaymentIntent(ctx, intentId).CreditedAt
		}
		uncredited := []string{
			model.CryptoReceiptStateReview + "/" + model.CryptoReviewReasonUnderpaid,
			model.CryptoReceiptStateConfirmed + "/",
		}

		listed := covered(811, []string{cleanSender}, []string{cleanSender, listedSender})
		unread := covered(812, []string{cleanSender}, nil)
		clean := covered(813, []string{cleanSender}, []string{cleanSender})

		result := cryptoReconcileTestBtcRun(t, ctx, false)
		// a listed sender: held for the owner and counsel, never credited
		connect.AssertEqual(t, creditedAt(listed.IntentId), (*time.Time)(nil))
		connect.AssertEqual(t, cryptoReconcileTestReceiptStates(ctx, listed.IntentId), []string{
			model.CryptoReceiptStateReview + "/" + model.CryptoReviewReasonSanctionsHold,
			model.CryptoReceiptStateReview + "/" + model.CryptoReviewReasonSanctionsHold,
		})
		// senders that cannot be read now: no credit this run, nothing held
		connect.AssertEqual(t, creditedAt(unread.IntentId), (*time.Time)(nil))
		connect.AssertEqual(t, cryptoReconcileTestReceiptStates(ctx, unread.IntentId), uncredited)
		// clean: credited
		connect.AssertEqual(t, creditedAt(clean.IntentId) != nil, true)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketBitcoin, model.PaymentReconcileActionCredited), 1)
		// no error but the verify leg's: the clean invoice's receipts, unlinked
		// at its credit, carry the day, so they are due for re-verification at
		// once, and this test runs no scanner the leg could trust
		var errors []string
		for _, event := range events {
			if event.Store == model.SubscriptionMarketBitcoin && event.Action == model.PaymentReconcileActionError {
				errors = append(errors, fmt.Sprint(event.Details["leg"]))
			}
		}
		connect.AssertEqual(t, len(errors) <= 1, true)
		for _, leg := range errors {
			connect.AssertEqual(t, leg, "verify")
		}

		// the top-up's senders read clean now: the next run credits it, and the
		// listed one stays held
		wallet.payFrom(fmt.Sprintf("tx-screen-%d-b", 812), 812, unread.AmountAtomic-unread.AmountAtomic/2, []string{cleanSender})
		cryptoReconcileTestBtcRun(t, ctx, false)
		connect.AssertEqual(t, creditedAt(unread.IntentId) != nil, true)
		connect.AssertEqual(t, creditedAt(listed.IntentId), (*time.Time)(nil))

		// a dry run screens without holding: it would credit the clean invoice
		// only, and writes nothing
		listedDry := covered(814, []string{cleanSender}, []string{listedSender})
		cleanDry := covered(815, []string{cleanSender}, []string{cleanSender})
		dryRun := cryptoReconcileTestBtcRun(t, ctx, true)
		wouldCredit := []string{}
		for _, event := range model.GetPaymentReconciliationEvents(ctx, dryRun.RunId) {
			if event.Store == model.SubscriptionMarketBitcoin && event.Action == model.PaymentReconcileActionWouldCredit {
				wouldCredit = append(wouldCredit, event.Evidence)
			}
		}
		connect.AssertEqual(t, wouldCredit, []string{cleanDry.IntentId.String()})
		for _, intent := range []*model.CryptoPaymentIntent{listedDry, cleanDry} {
			connect.AssertEqual(t, creditedAt(intent.IntentId), (*time.Time)(nil))
			connect.AssertEqual(t, cryptoReconcileTestReceiptStates(ctx, intent.IntentId), uncredited)
		}
	})
}
