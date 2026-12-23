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
// endpoint's restore, with Apple's verified transaction, moves it:
//
//   - only when the account the token names is gone. Either it is deleted: its
//     network row is gone and the account has a deletion record
//     (deleted_network); a network that is merely not found was never ours to
//     give away. Or it is a guest that nobody can reach: no sign-in, no device
//     signed in, no live session and no use for 30 days on record, judged under
//     locks that keep it so until the move commits
//     (model/unreachable_guest_model.go). The purchase of any other account stays
//     its own (wrong_network, as before), whoever holds the Apple ID;
//   - only an active purchase of the customer's own: its paid period is
//     running, Apple has not refunded or revoked it, and it is not a family
//     member's shared access;
//   - once: the first restore records the move (apple_subscription_move, keyed
//     by the original transaction id), and a concurrent restore from another
//     account finds it and stays refused. A subscription moved to an account
//     that is gone in turn moves again the same way. A guest that is opened
//     again after its subscription moved does not get it back while the account
//     it moved to can be reached;
//   - with what was paid: a paid window that is still open on the account that
//     is gone moves with its rest (that account's window ends, the restoring
//     account's starts, with no second revenue), also one credited before the
//     ledger, which has no row there, and one a goodwill marker keeps, with the
//     marker (model.movePaymentGoodwillsInTx); a transaction that was never
//     credited is credited to the restoring account through the ledger gate; and a
//     credited one whose window has ended, as a refund ends it, opens nothing. One
//     bought before the ledger was kept with no window open counts as credited:
//     nothing tells whether it was, and no payment is ever credited twice. The
//     subscription moves all the same, so its next renewal is credited here.
//
// The move, the credit and its subscription_moved audit event commit together
// or not at all. From the move on, a renewal or a revocation whose token names
// the account it moved from resolves to the account it moved to, in the
// notification webhook and the reconciler (validateAppleTransactionBound), and
// the Pro cycle grants follow that account's renewals. Nothing of a deleted
// account comes back: its rows stay as history. A guest keeps its account and
// everything else on it.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The transactional state the move rules read and write. The production
// implementation is one ReadCommitted db transaction; tests use a fake.
type appleSubscriptionMoveTx interface {
	// NetworkExists locks the network row for the rest of the tx
	NetworkExists(networkId server.Id) bool
	// NetworkDeleted reports whether the network has a deletion record
	NetworkDeleted(networkId server.Id) bool
	// GuestReach says why the network can be reached, "" for a guest nobody can
	// reach, which it keeps so for the rest of the tx. exists is false when
	// there is no such network. It locks in the order of an account removal, so
	// it is never called for a network whose row the tx has locked.
	GuestReach(networkId server.Id, now time.Time) (reach string, exists bool, err error)
	// MovedTo is the subscription's move, nil when it never moved
	MovedTo(originalTransactionId string) *model.AppleSubscriptionMove
	// Move records that the subscription whose purchases name fromNetworkId
	// moved to toNetworkId. replaceToNetworkId is the network an earlier move
	// gave it to, nil for a first move. false when another move got there first.
	Move(transaction *validatedAppleTransaction, fromNetworkId server.Id, toNetworkId server.Id, replaceToNetworkId *server.Id) bool
	// CreditedNetworkId is the network the ledger credited the transaction to
	CreditedNetworkId(transactionId string) (server.Id, bool)
	// LedgerKept reports whether the ledger was kept when the transaction was
	// bought: a credit of it would be known
	LedgerKept(transaction *validatedAppleTransaction) bool
	// HoldsWindow reports whether the network holds a window the transaction
	// paid for that has not ended
	HoldsWindow(networkId server.Id, transaction *validatedAppleTransaction, now time.Time) bool
	// Credit is appleCreditSubscriptionTransactionInTx for the transaction's
	// networkId
	Credit(transaction *validatedAppleTransaction) bool
	// Rehome gives toNetworkId the rest of the window the transaction paid for
	// and ends it on the fromNetworkIds that hold it, which it returns: none
	// when none of them holds it any more
	Rehome(transaction *validatedAppleTransaction, fromNetworkIds []server.Id, toNetworkId server.Id, now time.Time) []server.Id
	// RecordMove writes the move's subscription_moved event
	RecordMove(transaction *validatedAppleTransaction, fromNetworkId server.Id, source appleMoveSource, toNetworkId server.Id, rehomed bool)
	// RecordCreditUnknown writes the record for support of a paid transaction that
	// moved to toNetworkId and opened no Pro, because nothing tells whether it ever
	// was credited
	RecordCreditUnknown(transaction *validatedAppleTransaction, toNetworkId server.Id)
}

// Why an account may give up its subscription, "" when it may not.
type appleMoveSource string

const (
	appleMoveSourceDeleted          appleMoveSource = "deleted"
	appleMoveSourceUnreachableGuest appleMoveSource = "unreachable_guest"
)

// appleMoveSourceOf reports whether the account networkId is gone, and refusal
// says why it is not.
func appleMoveSourceOf(
	store appleSubscriptionMoveTx,
	networkId server.Id,
	now time.Time,
) (source appleMoveSource, refusal string, returnErr error) {
	reach, exists, err := store.GuestReach(networkId, now)
	switch {
	case err != nil:
		return "", "", err
	case exists && reach != "":
		return "", reach, nil
	case exists:
		return appleMoveSourceUnreachableGuest, "", nil
	case !store.NetworkDeleted(networkId):
		// not found is not deleted: never move a purchase on a guess
		return "", "it has no deletion record", nil
	}
	return appleMoveSourceDeleted, "", nil
}

type appleSubscriptionMoveResult struct {
	// a VerifyPurchaseStatus
	status string
	// why a report was refused, or what the move did (logged)
	reason string
	// this report gave the session network a window of the subscription that
	// another account held, or the subscription itself
	moved bool
	// why the account it moved from gave it up, "" when nothing moved
	source appleMoveSource
	// the subscription moved and nothing was credited, because nothing tells whether
	// its purchase, from before the ledger was kept, ever was
	creditUnknown bool
	// the accounts still there that a window was taken from, whose Pro ends
	releasedNetworkIds []server.Id
	// commit is false when the tx must roll back (nothing may persist)
	commit bool
	err    error
}

func appleSubscriptionMoveRefused(reason string) appleSubscriptionMoveResult {
	return appleSubscriptionMoveResult{status: VerifyPurchaseStatusWrongNetwork, reason: reason}
}

// appleMovePurchaseRefusal is why a verified purchase is not one to move, ""
// when it is: an active purchase of the customer's own.
func appleMovePurchaseRefusal(transaction *validatedAppleTransaction, now time.Time) string {
	switch {
	case transaction.revoked:
		return "Apple refunded or revoked the purchase"
	case transaction.upgraded:
		return "the subscription went on as another transaction"
	case transaction.familyShared:
		return "a family member's shared access is not the account's purchase"
	case !now.Before(transaction.expiresTime):
		return "the purchase's paid period is over"
	}
	return ""
}

// appleMoveGoneOwnerSubscription applies the move rules to a verified
// transaction whose appAccountToken, or the binding of a subscription bought
// without one (apple_offer_code_binding_controller.go), names another network
// than sessionNetworkId, the network that reported it, or names that network
// after the subscription moved away from it. On a move or a credit the
// transaction's networkId is the session network.
func appleMoveGoneOwnerSubscription(
	store appleSubscriptionMoveTx,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
	now time.Time,
) appleSubscriptionMoveResult {
	if transaction.networkId == (server.Id{}) || transaction.originalTransactionId == "" {
		return appleSubscriptionMoveRefused("no subscription to move")
	}
	if !store.NetworkExists(sessionNetworkId) {
		return appleSubscriptionMoveResult{err: errors.New("session network does not exist")}
	}
	tokenNetworkId := transaction.networkId
	ownPurchase := tokenNetworkId == sessionNetworkId
	var source appleMoveSource
	refusal := ""
	if !ownPurchase {
		var err error
		source, refusal, err = appleMoveSourceOf(store, tokenNetworkId, now)
		if err != nil {
			return appleSubscriptionMoveResult{err: err}
		}
	}

	// Moves the transaction's window here from the accounts that hold it, and
	// returns which of them are still there.
	rehome := func(fromNetworkIds []server.Id) (releasedNetworkIds []server.Id, rehomed bool) {
		for _, networkId := range store.Rehome(transaction, fromNetworkIds, sessionNetworkId, now) {
			rehomed = true
			if store.NetworkExists(networkId) {
				releasedNetworkIds = append(releasedNetworkIds, networkId)
			}
		}
		return
	}

	// The subscription is the session network's. The ledger decides credited or
	// already credited, except for a window that is still open on the account the
	// subscription moved from: it follows the subscription here.
	creditHere := func(reason string) appleSubscriptionMoveResult {
		transaction.networkId = sessionNetworkId
		if !ownPurchase && appleMovePurchaseRefusal(transaction, now) == "" &&
			!store.HoldsWindow(sessionNetworkId, transaction, now) {
			if releasedNetworkIds, rehomed := rehome([]server.Id{tokenNetworkId}); rehomed {
				windowSource := appleMoveSourceDeleted
				if 0 < len(releasedNetworkIds) {
					windowSource = appleMoveSourceUnreachableGuest
				}
				store.RecordMove(transaction, tokenNetworkId, windowSource, sessionNetworkId, true)
				return appleSubscriptionMoveResult{
					status:             VerifyPurchaseStatusCredited,
					reason:             reason,
					moved:              true,
					source:             windowSource,
					releasedNetworkIds: releasedNetworkIds,
					commit:             true,
				}
			}
		}
		_, credited := store.CreditedNetworkId(transaction.transactionId)
		if !credited && (ownPurchase || store.LedgerKept(transaction)) && store.Credit(transaction) {
			return appleSubscriptionMoveResult{status: VerifyPurchaseStatusCredited, reason: reason, commit: true}
		}
		return appleSubscriptionMoveResult{status: VerifyPurchaseStatusAlreadyCredited, reason: reason, commit: true}
	}
	// whether an earlier move took this purchase, and not only an older one of
	// the same subscription made for another account
	coversPurchase := func(move *model.AppleSubscriptionMove) bool {
		return move != nil && (move.FromNetworkId == tokenNetworkId || source == appleMoveSourceDeleted)
	}

	move := store.MovedTo(transaction.originalTransactionId)
	if coversPurchase(move) && move.ToNetworkId == sessionNetworkId {
		return creditHere("the subscription moved to this account before")
	}
	if ownPurchase && !coversPurchase(move) {
		return creditHere("the purchase is this account's own")
	}
	if !ownPurchase && source == "" {
		return appleSubscriptionMoveRefused("the purchase's account keeps it: " + refusal)
	}

	fromNetworkId := tokenNetworkId
	var replaceToNetworkId *server.Id
	if move != nil {
		replaceToNetworkId = &move.ToNetworkId
		if move.ToNetworkId != sessionNetworkId {
			// it moved to another account, and moves again only when that
			// account is gone too
			holderSource, holderRefusal, err := appleMoveSourceOf(store, move.ToNetworkId, now)
			if err != nil {
				return appleSubscriptionMoveResult{err: err}
			}
			if holderSource == "" {
				return appleSubscriptionMoveRefused("the subscription moved to another account, which keeps it: " + holderRefusal)
			}
			fromNetworkId = move.ToNetworkId
			source = holderSource
		}
	}

	if refusal := appleMovePurchaseRefusal(transaction, now); refusal != "" {
		return appleSubscriptionMoveRefused(refusal)
	}

	if !store.Move(transaction, tokenNetworkId, sessionNetworkId, replaceToNetworkId) {
		// another restore moved it first: read its move again
		if move := store.MovedTo(transaction.originalTransactionId); coversPurchase(move) && move.ToNetworkId == sessionNetworkId {
			return creditHere("a concurrent restore from this account moved the subscription")
		}
		return appleSubscriptionMoveRefused("another account restored the subscription first")
	}

	holderNetworkIds := []server.Id{tokenNetworkId, fromNetworkId}
	creditedNetworkId, credited := store.CreditedNetworkId(transaction.transactionId)
	if credited && creditedNetworkId != sessionNetworkId && !slices.Contains(holderNetworkIds, creditedNetworkId) {
		creditedSource, creditedRefusal, err := appleMoveSourceOf(store, creditedNetworkId, now)
		if err != nil {
			return appleSubscriptionMoveResult{err: err}
		}
		if creditedSource == "" {
			// credited to an account that can be reached: never take it from there
			return appleSubscriptionMoveRefused("the transaction is credited to another account, which keeps it: " + creditedRefusal)
		}
		holderNetworkIds = append(holderNetworkIds, creditedNetworkId)
	}
	holderNetworkIds = slices.DeleteFunc(holderNetworkIds, func(networkId server.Id) bool {
		return networkId == sessionNetworkId
	})

	transaction.networkId = sessionNetworkId
	status := VerifyPurchaseStatusCredited
	rehomed := false
	creditUnknown := false
	var releasedNetworkIds []server.Id
	if store.HoldsWindow(sessionNetworkId, transaction, now) {
		status = VerifyPurchaseStatusAlreadyCredited
	} else if releasedNetworkIds, rehomed = rehome(holderNetworkIds); !rehomed {
		switch {
		case credited:
			// its window has ended: there is no rest to move
			status = VerifyPurchaseStatusAlreadyCredited
		case !store.LedgerKept(transaction):
			// it may have been credited, and no credit is given twice
			status = VerifyPurchaseStatusAlreadyCredited
			creditUnknown = true
		case !store.Credit(transaction):
			return appleSubscriptionMoveRefused("the transaction was credited while it moved")
		}
	}
	store.RecordMove(transaction, fromNetworkId, source, sessionNetworkId, rehomed)
	if creditUnknown {
		store.RecordCreditUnknown(transaction, sessionNetworkId)
	}
	reason := "moved from a deleted account"
	if source == appleMoveSourceUnreachableGuest {
		reason = "moved from a guest account that nobody can reach"
	}
	return appleSubscriptionMoveResult{
		status:             status,
		reason:             reason,
		moved:              true,
		source:             source,
		creditUnknown:      creditUnknown,
		releasedNetworkIds: releasedNetworkIds,
		commit:             true,
	}
}

// ----- db implementation -----

type appleSubscriptionMoveDbTx struct {
	tx  server.PgTx
	ctx context.Context
}

func (self *appleSubscriptionMoveDbTx) NetworkExists(networkId server.Id) bool {
	return appleNetworkExistsInTx(self.tx, self.ctx, networkId)
}

func (self *appleSubscriptionMoveDbTx) NetworkDeleted(networkId server.Id) bool {
	return model.IsNetworkDeletedInTx(self.tx, self.ctx, networkId)
}

func (self *appleSubscriptionMoveDbTx) GuestReach(networkId server.Id, now time.Time) (string, bool, error) {
	reach, err := model.LockUnreachableGuestInTx(self.ctx, self.tx, networkId, now)
	if errors.Is(err, model.ErrPaymentNetworkNotFound) {
		return "", false, nil
	}
	return reach, true, err
}

func (self *appleSubscriptionMoveDbTx) MovedTo(originalTransactionId string) *model.AppleSubscriptionMove {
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

func (self *appleSubscriptionMoveDbTx) CreditedNetworkId(transactionId string) (server.Id, bool) {
	return model.GetAppleTransactionNetworkIdInTx(self.tx, self.ctx, transactionId)
}

func (self *appleSubscriptionMoveDbTx) LedgerKept(transaction *validatedAppleTransaction) bool {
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

func (self *appleSubscriptionMoveDbTx) Credit(transaction *validatedAppleTransaction) bool {
	// the ledger row's notification_uuid is only a provenance pointer; a
	// client report has no notification
	return appleCreditSubscriptionTransactionInTx(self.tx, self.ctx, server.NewId(), transaction)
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
	source appleMoveSource,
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

// The record is one of the uncredited payments (credit_unfulfillable), where support
// looks the purchase up and decides: nothing credits it by itself. It is written with
// the move, once for each, because no later report of the purchase would tell again.
func (self *appleSubscriptionMoveDbTx) RecordCreditUnknown(transaction *validatedAppleTransaction, toNetworkId server.Id) {
	server.Raise(model.AddPaymentReconciliationEventInTx(self.tx, self.ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketApple,
		NetworkId: &toNetworkId,
		Action:    model.PaymentReconcileActionCreditUnfulfillable,
		Evidence:  transaction.transactionId,
		Details: map[string]any{
			"reason":               "credit_unknown_before_ledger",
			"leg":                  "restore",
			"original_transaction": transaction.originalTransactionId,
			"product":              transaction.productId,
			"price_milliunits":     transaction.priceMilliunits,
			"currency":             transaction.currency,
			"purchase_date":        transaction.purchaseTime.UTC().Format(time.RFC3339),
			"expires_date":         transaction.expiresTime.UTC().Format(time.RFC3339),
		},
	}))
}

type appleSubscriptionMoveRollback struct{}

// appleSubscriptionMoveRunFunc runs the rules in one ReadCommitted
// transaction (the cycle grant reads the chain after its lock), rolled back
// unless the result says commit. OptNoRetry: a balance ownership refusal in
// the window's move aborts the transaction, and the client reports again.
// Tests replace it with a fake store.
var appleSubscriptionMoveRunFunc = func(
	ctx context.Context,
	callback func(store appleSubscriptionMoveTx) appleSubscriptionMoveResult,
) (result appleSubscriptionMoveResult) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(appleSubscriptionMoveRollback); ok {
				return
			}
			panic(r)
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		result = callback(&appleSubscriptionMoveDbTx{tx: tx, ctx: ctx})
		if !result.commit {
			// a panic is the tx helper's rollback path
			panic(appleSubscriptionMoveRollback{})
		}
	}, server.TxReadCommitted, server.OptNoRetry())
	return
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
	result := appleSubscriptionMoveRunFunc(ctx, func(store appleSubscriptionMoveTx) appleSubscriptionMoveResult {
		return appleMoveGoneOwnerSubscription(store, transaction, sessionNetworkId, now)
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
	if result.moved {
		storePurchaseMoves.WithLabelValues(string(model.SubscriptionMarketApple), string(result.source), result.credit()).Inc()
	}
	if result.creditUnknown {
		glog.Warningf(
			"[apple]transaction %s (original %s) moved to network %s and credited nothing: it was bought before the ledger, and nothing tells whether it was credited; recorded for support as credit_unfulfillable\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			sessionNetworkId,
		)
	}
	if result.status == VerifyPurchaseStatusCredited || result.moved {
		appleSubscriptionMoveProRefreshFunc(ctx, sessionNetworkId)
	}
	for _, networkId := range result.releasedNetworkIds {
		appleSubscriptionMoveProRefreshFunc(ctx, networkId)
	}
	expiryTime := transaction.expiresTime
	return &VerifyStorePurchaseResult{Status: result.status, ExpiryTime: &expiryTime}, nil
}

// What a move gave the account the subscription moved to, for the count.
func (self *appleSubscriptionMoveResult) credit() string {
	switch {
	case self.creditUnknown:
		return storeMoveCreditUnknown
	case self.status == VerifyPurchaseStatusCredited:
		return storeMoveCreditGiven
	}
	return storeMoveCreditNone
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
