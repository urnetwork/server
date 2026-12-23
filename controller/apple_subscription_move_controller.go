package controller

// An App Store subscription whose account is gone moves to the account its
// owner restores it from (owner 2026-11-17: "Restore moves it."; support inbox
// 2489). A purchase names the network it was bought for in its
// appAccountToken for the life of the subscription. A customer who deletes the
// account and signs up again kept paying Apple for a subscription nothing
// could credit: its renewals named a network that is gone (destination_deleted)
// and a restore from the new account answered wrong_network. A customer who
// bought as a guest and lost the device was stuck the same way: a guest has no
// sign-in, so nobody can open the account the plan is on. Now the verify
// endpoint's restore, with Apple's verified transaction, moves it, under the rules
// Google Play shares (store_purchase_move.go). What is the App Store's own:
//
//   - the subscription is known by its original transaction id
//     (apple_subscription_move), whoever holds the Apple ID;
//   - it moves only while it is an active purchase of the customer's own: its paid
//     period is running, Apple has not refunded or revoked it, and it is not a family
//     member's shared access;
//   - the ledger (apple_subscription_transaction) tells what was credited, and to
//     whom. A window from before the ledger was kept has no row there and moves as
//     well. A transaction from then with no window open counts as credited: nothing
//     tells whether it was.
//
// From the move on, a renewal or a revocation whose token names the account it moved
// from resolves to the account it moved to, in the notification webhook and the
// reconciler (validateAppleTransactionBound), and the Pro cycle grants follow that
// account's renewals. Nothing of a deleted account comes back: its rows stay as
// history. A guest keeps its account and everything else on it.

import (
	"context"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func (self *validatedAppleTransaction) moveNetworkId() server.Id {
	return self.networkId
}

func (self *validatedAppleTransaction) setMoveNetworkId(networkId server.Id) {
	self.networkId = networkId
}

func (self *validatedAppleTransaction) moveKey() string {
	return self.originalTransactionId
}

func (self *validatedAppleTransaction) moveRefusal(now time.Time) (status string, reason string) {
	switch {
	case self.revoked:
		reason = "Apple refunded or revoked the purchase"
	case self.upgraded:
		reason = "the subscription went on as another transaction"
	case self.familyShared:
		reason = "a family member's shared access is not the account's purchase"
	case !now.Before(self.expiresTime):
		reason = "the purchase's paid period is over"
	default:
		return "", ""
	}
	return VerifyPurchaseStatusWrongNetwork, reason
}

// ----- db implementation -----

type appleSubscriptionMoveDbTx struct {
	storeMoveAccountsDbTx
}

func (self *appleSubscriptionMoveDbTx) MovedTo(originalTransactionId string) *model.StorePurchaseMove {
	return model.GetAppleSubscriptionMoveInTx(self.tx, self.ctx, originalTransactionId)
}

func (self *appleSubscriptionMoveDbTx) Move(
	transaction *validatedAppleTransaction,
	fromNetworkId server.Id,
	toNetworkId server.Id,
	replaceToNetworkId *server.Id,
) bool {
	return model.MoveAppleSubscriptionInTx(
		self.tx,
		self.ctx,
		transaction.originalTransactionId,
		transaction.transactionId,
		fromNetworkId,
		toNetworkId,
		replaceToNetworkId,
		server.NowUtc(),
	)
}

func (self *appleSubscriptionMoveDbTx) CreditedNetworkId(transaction *validatedAppleTransaction) (server.Id, bool) {
	return model.GetAppleTransactionNetworkIdInTx(self.tx, self.ctx, transaction.transactionId)
}

// The ledger names every credit made since it is kept.
func (self *appleSubscriptionMoveDbTx) CreditKnown(transaction *validatedAppleTransaction) bool {
	return model.AppleLedgerKeptAtInTx(self.tx, self.ctx, transaction.purchaseTime)
}

func (self *appleSubscriptionMoveDbTx) HoldsWindow(networkId server.Id, transaction *validatedAppleTransaction, now time.Time) bool {
	return 0 < len(model.GetOpenAppleTransactionWindowsInTx(
		self.tx,
		self.ctx,
		[]server.Id{networkId},
		transaction.transactionId,
		transaction.expiresTime.Add(SubscriptionGracePeriod),
		now,
	))
}

func (self *appleSubscriptionMoveDbTx) Credit(transaction *validatedAppleTransaction) (bool, error) {
	// the ledger row's notification_uuid is only a provenance pointer; a
	// client report has no notification
	return appleCreditSubscriptionTransactionInTx(self.tx, self.ctx, server.NewId(), transaction), nil
}

func (self *appleSubscriptionMoveDbTx) Rehome(
	transaction *validatedAppleTransaction,
	fromNetworkIds []server.Id,
	toNetworkId server.Id,
	now time.Time,
) []server.Id {
	return model.RehomeAppleTransactionEntitlementInTx(
		self.tx,
		self.ctx,
		&model.AppleTransactionPurchase{
			TransactionId:   transaction.transactionId,
			ProductId:       transaction.productId,
			PriceMilliunits: transaction.priceMilliunits,
			Currency:        transaction.currency,
			PaidEndTime:     transaction.expiresTime,
			EndTime:         transaction.expiresTime.Add(SubscriptionGracePeriod),
		},
		fromNetworkIds,
		toNetworkId,
		now,
	)
}

func (self *appleSubscriptionMoveDbTx) RecordMove(
	transaction *validatedAppleTransaction,
	fromNetworkId server.Id,
	source storeMoveSource,
	toNetworkId server.Id,
	rehomed bool,
) {
	server.Raise(model.AddPaymentReconciliationEventInTx(self.tx, self.ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketApple,
		NetworkId: &toNetworkId,
		Action:    model.PaymentReconcileActionSubscriptionMoved,
		Evidence:  transaction.originalTransactionId,
		Details: map[string]any{
			"from_network": fromNetworkId.String(),
			"from_account": string(source),
			"transaction":  transaction.transactionId,
			"rehomed":      rehomed,
			"leg":          "restore",
		},
	}))
}

// RecordCreditUnknown keeps the transaction itself: support asks the store about it.
func (self *appleSubscriptionMoveDbTx) RecordCreditUnknown(transaction *validatedAppleTransaction, toNetworkId server.Id) {
	storeRecordCreditUnknownInTx(self.tx, self.ctx, model.SubscriptionMarketApple, toNetworkId, transaction.transactionId, map[string]any{
		"original_transaction": transaction.originalTransactionId,
		"product":              transaction.productId,
		"price_milliunits":     transaction.priceMilliunits,
		"currency":             transaction.currency,
		"purchase_date":        transaction.purchaseTime.UTC().Format(time.RFC3339),
		"expires_date":         transaction.expiresTime.UTC().Format(time.RFC3339),
	})
}

// appleSubscriptionMoveRunFunc runs the rules in one transaction
// (runStorePurchaseMove). Tests replace it with a fake store.
var appleSubscriptionMoveRunFunc = func(
	ctx context.Context,
	callback func(store storePurchaseMoveTx[*validatedAppleTransaction]) storePurchaseMoveResult,
) storePurchaseMoveResult {
	return runStorePurchaseMove(ctx, func(accounts storeMoveAccountsDbTx) storePurchaseMoveResult {
		return callback(&appleSubscriptionMoveDbTx{storeMoveAccountsDbTx: accounts})
	})
}

var appleSubscriptionMoveProRefreshFunc = func(ctx context.Context, networkId server.Id) {
	model.UpdateProNetwork(ctx, networkId)
}

// verifyAppleTransactionForAnotherNetwork is the verify endpoint's answer to a
// transaction whose appAccountToken or binding names another network than the
// session's, or whose subscription moved away from the session's: the move
// rules, wrong_network when they refuse.
func verifyAppleTransactionForAnotherNetwork(
	ctx context.Context,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
) (*VerifyStorePurchaseResult, error) {
	tokenNetworkId := transaction.networkId
	now := appleVerifyNowFunc()
	result := appleSubscriptionMoveRunFunc(ctx, func(store storePurchaseMoveTx[*validatedAppleTransaction]) storePurchaseMoveResult {
		return moveGoneOwnerPurchase(store, transaction, sessionNetworkId, now)
	})
	if result.err != nil {
		return nil, result.err
	}
	if !result.commit || result.status == VerifyPurchaseStatusWrongNetwork || result.status == "" {
		glog.Infof(
			"[sub]verify apple transaction %s (original %s): its token or binding names network %s, session is %s: %s\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			tokenNetworkId,
			sessionNetworkId,
			result.reason,
		)
		return verifyStatusResult(VerifyPurchaseStatusWrongNetwork), nil
	}
	glog.Infof(
		"[sub]verify apple transaction %s (original %s) of network %s for network %s: %s (%s)\n",
		transaction.transactionId,
		transaction.originalTransactionId,
		tokenNetworkId,
		sessionNetworkId,
		result.status,
		result.reason,
	)
	finishStorePurchaseMove(ctx, model.SubscriptionMarketApple, transaction.transactionId, result, sessionNetworkId, appleSubscriptionMoveProRefreshFunc)
	expiryTime := transaction.expiresTime
	return &VerifyStorePurchaseResult{Status: result.status, ExpiryTime: &expiryTime}, nil
}

// appleSubscriptionMoveLookupFunc resolves a subscription whose
// appAccountToken names a network that it moved from. Tests replace it.
var appleSubscriptionMoveLookupFunc = func(
	connOwner server.PgConn,
	ctx context.Context,
	originalTransactionId string,
	tokenNetworkId server.Id,
) (server.Id, bool) {
	return model.GetAppleSubscriptionMoveTargetInConn(connOwner, ctx, originalTransactionId, tokenNetworkId)
}

// appleSubscriptionMovedAway reports whether the subscription of a transaction
// that names networkId moved to another network: the move rules then decide a
// report from networkId, and not its token.
func appleSubscriptionMovedAway(
	ctx context.Context,
	transaction *validatedAppleTransaction,
	networkId server.Id,
) bool {
	if transaction.originalTransactionId == "" {
		return false
	}
	toNetworkId, ok := appleSubscriptionMoveLookupFunc(nil, ctx, transaction.originalTransactionId, networkId)
	return ok && toNetworkId != networkId
}

// resolveAppleSubscriptionMove points a transaction whose appAccountToken or
// binding names a network its subscription moved from at the network it moved
// to, for the paths that credit and end windows without a session (the
// notification webhook and the reconciler, through
// validateAppleTransactionBound).
func resolveAppleSubscriptionMove(
	connOwner server.PgConn,
	ctx context.Context,
	transaction *validatedAppleTransaction,
) {
	if transaction.networkId == (server.Id{}) || transaction.originalTransactionId == "" {
		return
	}
	toNetworkId, ok := appleSubscriptionMoveLookupFunc(connOwner, ctx, transaction.originalTransactionId, transaction.networkId)
	if !ok || toNetworkId == transaction.networkId {
		return
	}
	fromNetworkId := transaction.networkId
	transaction.movedFromNetworkId = &fromNetworkId
	transaction.networkId = toNetworkId
}
