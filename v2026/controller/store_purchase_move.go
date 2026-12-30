package controller

// How a store purchase whose account is gone moves to the account its owner restores
// it from: one set of rules for the App Store (apple_subscription_move_controller.go)
// and Google Play (play_purchase_move_controller.go). What a store's proof is worth,
// what it says of the purchase, and how a credit is recorded are the store's; who may
// give a purchase up, that it moves once, and that nothing is credited twice are not.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A purchase the store verified, as the move rules read it.
type storeMovePurchase interface {
	// the network the purchase names, and from a move or a credit on the network that
	// reported it
	moveNetworkId() server.Id
	setMoveNetworkId(networkId server.Id)
	// the key the purchase's move is kept by, "" when it has none
	moveKey() string
	// what to answer, and why, when the purchase is not one to move: "" when it is
	moveRefusal(now time.Time) (status string, reason string)
}

// The transactional state the move rules read and write. The production
// implementations are one ReadCommitted db transaction; tests use a fake.
type storePurchaseMoveTx[P storeMovePurchase] interface {
	// NetworkExists locks the network row for the rest of the tx
	NetworkExists(networkId server.Id) bool
	// NetworkDeleted reports whether the network has a deletion record
	NetworkDeleted(networkId server.Id) bool
	// GuestReach is whether the network can be reached. A guest nobody can reach
	// gets no new way in for the rest of the tx. exists is false when there is no
	// such network. It locks in the order of an account removal, so it is never
	// called for a network whose row the tx has locked.
	GuestReach(networkId server.Id, now time.Time) (reach model.GuestReach, exists bool, err error)
	// MovedTo is the purchase's move, nil when it never moved
	MovedTo(moveKey string) *model.StorePurchaseMove
	// Move records that the purchase, which names fromNetworkId, moved to
	// toNetworkId. replaceToNetworkId is the network an earlier move gave it to, nil
	// for a first move. false when another move got there first.
	Move(purchase P, fromNetworkId server.Id, toNetworkId server.Id, replaceToNetworkId *server.Id) bool
	// CreditedNetworkId is the network that what the purchase paid for was credited to
	CreditedNetworkId(purchase P) (server.Id, bool)
	// CreditKnown reports whether CreditedNetworkId would name every credit of the
	// purchase
	CreditKnown(purchase P) bool
	// HoldsWindow reports whether the network holds a window the purchase paid for
	// that has not ended
	HoldsWindow(networkId server.Id, purchase P, now time.Time) bool
	// Credit runs the store's credit gate for the purchase's network. false when the
	// gate had nothing to credit.
	Credit(purchase P) (bool, error)
	// Rehome gives toNetworkId the rest of the window the purchase paid for and ends
	// it on the fromNetworkIds that hold it, which it returns: none when none of them
	// holds it any more
	Rehome(purchase P, fromNetworkIds []server.Id, toNetworkId server.Id, now time.Time) []server.Id
	// RecordMove writes the move's subscription_moved event
	RecordMove(purchase P, fromNetworkId server.Id, source storeMoveSource, toNetworkId server.Id, rehomed bool)
	// RecordCreditUnknown writes the record for support of a paid purchase that moved
	// to toNetworkId and opened no Pro, because nothing tells whether its period ever
	// was credited (storeRecordCreditUnknownInTx)
	RecordCreditUnknown(purchase P, toNetworkId server.Id)
}

// Why an account may give up its purchase, "" when it may not.
type storeMoveSource string

const (
	storeMoveSourceDeleted          storeMoveSource = "deleted"
	storeMoveSourceUnreachableGuest storeMoveSource = "unreachable_guest"
)

type storePurchaseMoveResult struct {
	// a VerifyPurchaseStatus
	status string
	// why a report was refused, or what the move did (logged)
	reason string
	// the first day on which the account that keeps the purchase counts as gone, when
	// only its last use keeps it (model.GuestReach). The answer to the person carries
	// it, and no log does.
	freeDay *time.Time
	// this report gave the session network a window of the purchase that another
	// account held, or the purchase itself
	moved bool
	// why the account it moved from gave it up, "" when nothing moved
	source storeMoveSource
	// the purchase moved and nothing was credited, because nothing tells whether its
	// period ever was
	creditUnknown bool
	// the accounts still there that a window was taken from, whose Pro ends
	releasedNetworkIds []server.Id
	// commit is false when the tx must roll back (nothing may persist)
	commit bool
	err    error
}

func storePurchaseMoveRefused(reason string) storePurchaseMoveResult {
	return storePurchaseMoveResult{status: VerifyPurchaseStatusWrongNetwork, reason: reason}
}

// wrongNetworkResult is the answer to a refused restore, with when to try again if the
// account that keeps the purchase may be one that nobody uses any more.
func (self *storePurchaseMoveResult) wrongNetworkResult() *VerifyStorePurchaseResult {
	result := verifyStatusResult(VerifyPurchaseStatusWrongNetwork)
	if self.freeDay != nil {
		result.Reason = VerifyPurchaseReasonAccountUsedLately
		result.RetryDay = self.freeDay.Format(time.DateOnly)
	}
	return result
}

// storeMoveSourceOf reports whether the account networkId is gone, and refusal says
// why it is not.
func storeMoveSourceOf[P storeMovePurchase](
	store storePurchaseMoveTx[P],
	networkId server.Id,
	now time.Time,
) (source storeMoveSource, refusal model.GuestReach, returnErr error) {
	reach, exists, err := store.GuestReach(networkId, now)
	switch {
	case err != nil:
		return "", model.GuestReach{}, err
	case exists && reach.Reason != "":
		return "", reach, nil
	case exists:
		return storeMoveSourceUnreachableGuest, model.GuestReach{}, nil
	case !store.NetworkDeleted(networkId):
		// not found is not deleted: never move a purchase on a guess
		return "", model.GuestReach{Reason: "it has no deletion record"}, nil
	}
	return storeMoveSourceDeleted, model.GuestReach{}, nil
}

// moveGoneOwnerPurchase applies the move rules to a verified purchase that names
// another network than sessionNetworkId, the network that reported it, or names that
// network after the purchase moved away from it.
//
//   - It moves only when the account it names is gone. Either it is deleted: its
//     network row is gone and the account has a deletion record (deleted_network); a
//     network that is merely not found was never ours to give away. Or it is a guest
//     that nobody can reach: no sign-in and no use for 30 days on record, judged under
//     locks that let no new way in until the move commits
//     (model/unreachable_guest_model.go). The purchase of any other account stays its
//     own (wrong_network). When only its last use keeps it there, the answer says from
//     which day a restore may take it.
//   - It moves once: the first restore records the move, and a concurrent one from
//     another account finds it and stays refused. A purchase that moved to an account
//     that is gone in turn moves again the same way. A guest that is opened again after
//     its purchase moved does not get it back while the account it moved to can be
//     reached.
//   - It moves with what was paid. A paid window that is still open on the account that
//     is gone ends there, and the restoring account gets its rest, with no second
//     revenue; a goodwill marker that keeps the window goes with it. A period that was
//     never credited is credited here through the store's gate. One that was credited
//     and whose window has ended, as a refund ends it, opens nothing, and so does one of
//     which nothing tells whether it was credited: no payment is credited twice, and
//     that one is recorded for support. The purchase moves all the same, so its next
//     renewal is credited here.
//
// The move, the credit and the subscription_moved event commit together or not at all.
func moveGoneOwnerPurchase[P storeMovePurchase](
	store storePurchaseMoveTx[P],
	purchase P,
	sessionNetworkId server.Id,
	now time.Time,
) storePurchaseMoveResult {
	if purchase.moveNetworkId() == (server.Id{}) || purchase.moveKey() == "" {
		return storePurchaseMoveRefused("no subscription to move")
	}
	if !store.NetworkExists(sessionNetworkId) {
		return storePurchaseMoveResult{err: errors.New("session network does not exist")}
	}
	namedNetworkId := purchase.moveNetworkId()
	ownPurchase := namedNetworkId == sessionNetworkId
	var source storeMoveSource
	refusal := model.GuestReach{}
	if !ownPurchase {
		var err error
		source, refusal, err = storeMoveSourceOf(store, namedNetworkId, now)
		if err != nil {
			return storePurchaseMoveResult{err: err}
		}
	}

	// The purchase stays with an account that can be reached. A purchase that would not
	// move from there anyway has no day to come back on.
	keptBy := func(reason string, reach model.GuestReach) storePurchaseMoveResult {
		result := storePurchaseMoveRefused(reason + ": " + reach.Reason)
		if status, _ := purchase.moveRefusal(now); status == "" {
			result.freeDay = reach.FreeDay
		}
		return result
	}

	// Moves the purchase's window here from the accounts that hold it, and returns
	// which of them are still there.
	rehome := func(fromNetworkIds []server.Id) (releasedNetworkIds []server.Id, rehomed bool) {
		for _, networkId := range store.Rehome(purchase, fromNetworkIds, sessionNetworkId, now) {
			rehomed = true
			if store.NetworkExists(networkId) {
				releasedNetworkIds = append(releasedNetworkIds, networkId)
			}
		}
		return
	}

	// The purchase is the session network's. The store's records decide credited or
	// already credited, except for a window that is still open on the account the
	// purchase moved from: it follows the purchase here.
	creditHere := func(reason string) storePurchaseMoveResult {
		refusalStatus, refusal := purchase.moveRefusal(now)
		if refusalStatus == VerifyPurchaseStatusPending {
			return storePurchaseMoveResult{status: refusalStatus, reason: refusal}
		}
		purchase.setMoveNetworkId(sessionNetworkId)
		if !ownPurchase && refusal == "" && !store.HoldsWindow(sessionNetworkId, purchase, now) {
			if releasedNetworkIds, rehomed := rehome([]server.Id{namedNetworkId}); rehomed {
				windowSource := storeMoveSourceDeleted
				if 0 < len(releasedNetworkIds) {
					windowSource = storeMoveSourceUnreachableGuest
				}
				// what it took may be a hold, which pays for nothing
				status := VerifyPurchaseStatusCredited
				holds := store.HoldsWindow(sessionNetworkId, purchase, now)
				if !holds {
					status = VerifyPurchaseStatusAlreadyCredited
				}
				store.RecordMove(purchase, namedNetworkId, windowSource, sessionNetworkId, holds)
				return storePurchaseMoveResult{
					status:             status,
					reason:             reason,
					moved:              true,
					source:             windowSource,
					releasedNetworkIds: releasedNetworkIds,
					commit:             true,
				}
			}
		}
		status := VerifyPurchaseStatusAlreadyCredited
		if _, credited := store.CreditedNetworkId(purchase); !credited && (ownPurchase || store.CreditKnown(purchase)) {
			creditedHere, err := store.Credit(purchase)
			if err != nil {
				return storePurchaseMoveResult{err: err}
			}
			if creditedHere {
				status = VerifyPurchaseStatusCredited
			}
		}
		return storePurchaseMoveResult{status: status, reason: reason, commit: true}
	}
	// whether an earlier move took this purchase, and not only an older one of
	// the same subscription made for another account
	coversPurchase := func(move *model.StorePurchaseMove) bool {
		return move != nil && (move.FromNetworkId == namedNetworkId || source == storeMoveSourceDeleted)
	}

	move := store.MovedTo(purchase.moveKey())
	if coversPurchase(move) && move.ToNetworkId == sessionNetworkId {
		return creditHere("the subscription moved to this account before")
	}
	if ownPurchase && !coversPurchase(move) {
		return creditHere("the purchase is this account's own")
	}
	if !ownPurchase && source == "" {
		return keptBy("the purchase's account keeps it", refusal)
	}

	fromNetworkId := namedNetworkId
	var replaceToNetworkId *server.Id
	if move != nil {
		replaceToNetworkId = &move.ToNetworkId
		if move.ToNetworkId != sessionNetworkId {
			// it moved to another account, and moves again only when that
			// account is gone too
			holderSource, holderRefusal, err := storeMoveSourceOf(store, move.ToNetworkId, now)
			if err != nil {
				return storePurchaseMoveResult{err: err}
			}
			if holderSource == "" {
				return keptBy("the subscription moved to another account, which keeps it", holderRefusal)
			}
			fromNetworkId = move.ToNetworkId
			source = holderSource
		}
	}

	if status, refusal := purchase.moveRefusal(now); refusal != "" {
		return storePurchaseMoveResult{status: status, reason: refusal}
	}

	if !store.Move(purchase, namedNetworkId, sessionNetworkId, replaceToNetworkId) {
		// another restore moved it first: read its move again
		if move := store.MovedTo(purchase.moveKey()); coversPurchase(move) && move.ToNetworkId == sessionNetworkId {
			return creditHere("a concurrent restore from this account moved the subscription")
		}
		return storePurchaseMoveRefused("another account restored the subscription first")
	}

	holderNetworkIds := []server.Id{namedNetworkId, fromNetworkId}
	creditedNetworkId, credited := store.CreditedNetworkId(purchase)
	if credited && creditedNetworkId != sessionNetworkId && !slices.Contains(holderNetworkIds, creditedNetworkId) {
		creditedSource, creditedRefusal, err := storeMoveSourceOf(store, creditedNetworkId, now)
		if err != nil {
			return storePurchaseMoveResult{err: err}
		}
		if creditedSource == "" {
			// credited to an account that can be reached: never take it from there
			return keptBy("the transaction is credited to another account, which keeps it", creditedRefusal)
		}
		holderNetworkIds = append(holderNetworkIds, creditedNetworkId)
	}
	holderNetworkIds = slices.DeleteFunc(holderNetworkIds, func(networkId server.Id) bool {
		return networkId == sessionNetworkId
	})

	purchase.setMoveNetworkId(sessionNetworkId)
	status := VerifyPurchaseStatusCredited
	rehomed := false
	creditUnknown := false
	var releasedNetworkIds []server.Id
	if store.HoldsWindow(sessionNetworkId, purchase, now) {
		status = VerifyPurchaseStatusAlreadyCredited
	} else if releasedNetworkIds, rehomed = rehome(holderNetworkIds); !rehomed || !store.HoldsWindow(sessionNetworkId, purchase, now) {
		status = VerifyPurchaseStatusAlreadyCredited
		// what it took from an account may be a hold, which pays for nothing
		released := rehomed
		rehomed = false
		switch {
		case credited:
			// its window has ended: there is no rest to move
		case !store.CreditKnown(purchase):
			// it may have been credited, and no credit is given twice
			creditUnknown = true
		case released:
			// the store's gate has run, and had nothing to credit
		default:
			creditedHere, err := store.Credit(purchase)
			if err != nil {
				return storePurchaseMoveResult{err: err}
			}
			if creditedHere {
				status = VerifyPurchaseStatusCredited
			} else if _, raced := store.CreditedNetworkId(purchase); raced {
				return storePurchaseMoveRefused("the transaction was credited while it moved")
			}
		}
	}
	store.RecordMove(purchase, fromNetworkId, source, sessionNetworkId, rehomed)
	if creditUnknown {
		store.RecordCreditUnknown(purchase, sessionNetworkId)
	}
	reason := "moved from a deleted account"
	if source == storeMoveSourceUnreachableGuest {
		reason = "moved from a guest account that nobody can reach"
	}
	return storePurchaseMoveResult{
		status:             status,
		reason:             reason,
		moved:              true,
		source:             source,
		creditUnknown:      creditUnknown,
		releasedNetworkIds: releasedNetworkIds,
		commit:             true,
	}
}

// What a move gave the account the purchase moved to, for the count.
func (self *storePurchaseMoveResult) credit() string {
	switch {
	case self.creditUnknown:
		return storeMoveCreditUnknown
	case self.status == VerifyPurchaseStatusCredited:
		return storeMoveCreditGiven
	}
	return storeMoveCreditNone
}

// ----- db implementation -----

// What the move rules ask of the accounts, the same for every store.
type storeMoveAccountsDbTx struct {
	tx  server.PgTx
	ctx context.Context
}

func (self *storeMoveAccountsDbTx) NetworkExists(networkId server.Id) bool {
	return appleNetworkExistsInTx(self.tx, self.ctx, networkId)
}

func (self *storeMoveAccountsDbTx) NetworkDeleted(networkId server.Id) bool {
	return model.IsNetworkDeletedInTx(self.tx, self.ctx, networkId)
}

func (self *storeMoveAccountsDbTx) GuestReach(networkId server.Id, now time.Time) (reach model.GuestReach, exists bool, returnErr error) {
	reach, err := model.LockUnreachableGuestInTx(self.ctx, self.tx, networkId, now)
	if errors.Is(err, model.ErrPaymentNetworkNotFound) {
		return model.GuestReach{}, false, nil
	}
	return reach, err == nil, err
}

// The record of a moved purchase of unknown credit is one of the uncredited payments
// (credit_unfulfillable), where support looks the purchase up and decides: nothing
// credits it by itself. It is written with the move, once for each, because no later
// report of the purchase would tell again. details are the store's own of the purchase.
func storeRecordCreditUnknownInTx(
	tx server.PgTx,
	ctx context.Context,
	market model.SubscriptionMarket,
	toNetworkId server.Id,
	evidence string,
	details map[string]any,
) {
	details["reason"] = "credit_unknown_before_ledger"
	details["leg"] = "restore"
	server.Raise(model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     market,
		NetworkId: &toNetworkId,
		Action:    model.PaymentReconcileActionCreditUnfulfillable,
		Evidence:  evidence,
		Details:   details,
	}))
}

type storePurchaseMoveRollback struct{}

// runStorePurchaseMove runs the rules in one ReadCommitted transaction (the cycle
// grant and the Play gate read again after their locks), rolled back unless the
// result says commit. OptNoRetry: a balance ownership refusal in the window's move
// aborts the transaction, and the client reports again.
func runStorePurchaseMove(
	ctx context.Context,
	callback func(accounts storeMoveAccountsDbTx) storePurchaseMoveResult,
) (result storePurchaseMoveResult) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(storePurchaseMoveRollback); ok {
				return
			}
			panic(r)
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		result = callback(storeMoveAccountsDbTx{tx: tx, ctx: ctx})
		if !result.commit {
			// a panic is the tx helper's rollback path
			panic(storePurchaseMoveRollback{})
		}
	}, server.TxReadCommitted, server.OptNoRetry())
	return
}

// finishStorePurchaseMove counts a committed move, says so when it gave nothing
// because the purchase's credit is unknown, and refreshes the Pro of the accounts whose
// windows it changed. purchaseId is the store's name of the purchase in the log.
func finishStorePurchaseMove(
	ctx context.Context,
	market model.SubscriptionMarket,
	purchaseId string,
	result storePurchaseMoveResult,
	sessionNetworkId server.Id,
	refreshPro func(ctx context.Context, networkId server.Id),
) {
	if result.moved {
		storePurchaseMoves.WithLabelValues(market, string(result.source), result.credit()).Inc()
	}
	if result.creditUnknown {
		glog.Warningf(
			"[sub]%s purchase %s moved to network %s and credited nothing: nothing tells whether its period was credited; recorded for support as credit_unfulfillable\n",
			market,
			purchaseId,
			sessionNetworkId,
		)
	}
	if result.status == VerifyPurchaseStatusCredited || result.moved {
		refreshPro(ctx, sessionNetworkId)
	}
	for _, networkId := range result.releasedNetworkIds {
		refreshPro(ctx, networkId)
	}
}
