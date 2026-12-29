package controller

// A Google Play subscription whose account is gone moves to the account its owner
// reports it from, under the App Store's rules (store_purchase_move.go). A purchase
// started in the app names the account it was bought for as its obfuscated account id,
// and one made outside the app is bound to an account
// (play_purchase_binding_controller.go), both for the life of the purchase, also when
// the customer deletes that account, or bought as a guest and loses the device.
//
// Google answers the purchase token's state to this server. The account the purchase
// names must be gone, and the purchase moves once. A period whose order is recorded as
// voided (model.PlayOrderVoidedInTx) counts as credited and opens nothing.
//
// Only UR Pro moves. A data plan's data was granted at once, to the account it was
// bought for.
//
// From the move on, everything that asks which account the purchase belongs to follows
// it (playFollowMoveFunc): the webhook, the renewal poll, the reconciler, the voided
// orders, and the later purchases of the same subscription. A credit that was on its
// way to the account the purchase left is refused under the purchase's lock, and its
// retry follows the move (playMoveForCreditInTx).

import (
	"context"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// playMovePurchase is a Play purchase Google answered for, reported by an account that
// it is not credited to.
type playMovePurchase struct {
	packageName   string
	purchaseToken string
	sub           *PlaySubscription
	// the product's configuration, nil when it is unknown
	sku       *Sku
	startTime time.Time
	// the latest and the earliest expiry of its line items
	maxExpiryTime time.Time
	minExpiryTime time.Time
	// the network it names, by its account identifiers or its binding
	networkId server.Id
	// the binding that names it, when nothing in the purchase does and it has none of
	// its own yet: a move keeps it, so that the purchase is found again
	bindRootPurchaseToken string
	bindOffer             string
}

func (self *playMovePurchase) moveNetworkId() server.Id {
	return self.networkId
}

func (self *playMovePurchase) setMoveNetworkId(networkId server.Id) {
	self.networkId = networkId
}

func (self *playMovePurchase) moveKey() string {
	return self.purchaseToken
}

func (self *playMovePurchase) moveRefusal(now time.Time) (status string, reason string) {
	if self.sku == nil || !self.sku.Supporter {
		return VerifyPurchaseStatusWrongNetwork, "only UR Pro moves"
	}
	switch self.sub.SubscriptionState {
	case "SUBSCRIPTION_STATE_PENDING",
		"SUBSCRIPTION_STATE_PAUSED",
		"SUBSCRIPTION_STATE_ON_HOLD",
		"SUBSCRIPTION_STATE_IN_GRACE_PERIOD":
		// not paid now, but it can be again: the app reports it again
		return VerifyPurchaseStatusPending, "Google has not been paid for the current period"
	}
	if !playPurchasePaid(self.sub, now) || !now.Before(self.maxExpiryTime) {
		return VerifyPurchaseStatusWrongNetwork, "the purchase's paid period is over"
	}
	return "", ""
}

// ----- db implementation -----

type playPurchaseMoveDbTx struct {
	storeMoveAccountsDbTx
	clientSession *session.ClientSession
	// Move found that the current period may be one that was credited, and may not
	creditUncertain bool
}

func (self *playPurchaseMoveDbTx) MovedTo(purchaseToken string) *model.StorePurchaseMove {
	move := model.GetPlayPurchaseMoveInTx(self.tx, self.ctx, purchaseToken)
	if move == nil {
		return nil
	}
	return &move.StorePurchaseMove
}

// Move also keeps how far the purchase is credited, read under its lock, which every
// credit and end of it takes: the restoring account's credit gate opens nothing up to
// there, now and later.
func (self *playPurchaseMoveDbTx) Move(purchase *playMovePurchase, fromNetworkId server.Id, toNetworkId server.Id, replaceToNetworkId *server.Id) bool {
	server.Raise(model.LockPlaySubscriptionPurchaseInTx(self.tx, self.ctx, toNetworkId, purchase.purchaseToken))
	var creditedExpiryTime *time.Time
	creditedThrough := func(expiryTime time.Time) {
		if creditedExpiryTime == nil || creditedExpiryTime.Before(expiryTime) {
			creditedExpiryTime = &expiryTime
		}
	}
	// an earlier move judged the periods up to the one that was current then, so a
	// later one is none that an old record can stand for
	judged := false
	if move := model.GetPlayPurchaseMoveInTx(self.tx, self.ctx, purchase.purchaseToken); move != nil && move.CreditedExpiryTime != nil {
		creditedThrough(*move.CreditedExpiryTime)
		judged = move.CreditedExpiryTime.Before(purchase.maxExpiryTime)
	}
	if credit := model.GetPlayPurchaseCreditInTx(self.tx, self.ctx, purchase.purchaseToken, server.NowUtc()); credit != nil {
		creditedThrough(credit.ExpiryTime)
		if credit.Uncertain && !judged {
			// the current period may be the one it was credited for, and no payment
			// is credited twice
			self.creditUncertain = credit.ExpiryTime.Before(purchase.maxExpiryTime)
			creditedThrough(purchase.maxExpiryTime)
		}
	}
	if model.PlayOrderVoidedInTx(self.tx, self.ctx, playPaidOrderIds(purchase.sub, purchase.maxExpiryTime)) {
		// the current period was refunded
		creditedThrough(purchase.maxExpiryTime)
		self.creditUncertain = false
	}
	if !model.MovePlayPurchaseInTx(
		self.tx,
		self.ctx,
		purchase.purchaseToken,
		fromNetworkId,
		toNetworkId,
		replaceToNetworkId,
		creditedExpiryTime,
		server.NowUtc(),
	) {
		return false
	}
	if purchase.bindRootPurchaseToken != "" {
		model.BindPlayPurchaseInTx(self.tx, self.ctx, purchase.purchaseToken, purchase.bindRootPurchaseToken, fromNetworkId, purchase.bindOffer)
	}
	return true
}

func (self *playPurchaseMoveDbTx) CreditedNetworkId(purchase *playMovePurchase) (server.Id, bool) {
	if self.creditUncertain {
		return server.Id{}, false
	}
	if credit := model.GetPlayPurchaseCreditInTx(self.tx, self.ctx, purchase.purchaseToken, server.NowUtc()); credit != nil && !credit.ExpiryTime.Before(purchase.maxExpiryTime) {
		return credit.NetworkId, true
	}
	if move := model.GetPlayPurchaseMoveInTx(self.tx, self.ctx, purchase.purchaseToken); move != nil && move.CreditedExpiryTime != nil && !move.CreditedExpiryTime.Before(purchase.maxExpiryTime) {
		return move.ToNetworkId, true
	}
	return server.Id{}, false
}

// A period that may have been credited is kept as credited by Move, so no gate credits
// it later either.
func (self *playPurchaseMoveDbTx) CreditKnown(purchase *playMovePurchase) bool {
	return !self.creditUncertain
}

func (self *playPurchaseMoveDbTx) HoldsWindow(networkId server.Id, purchase *playMovePurchase, now time.Time) bool {
	return model.HasOpenPlayPurchaseWindowInTx(self.tx, self.ctx, networkId, purchase.purchaseToken, now)
}

func (self *playPurchaseMoveDbTx) Credit(purchase *playMovePurchase) (bool, error) {
	return playCreditSubscriptionInTx(
		self.tx,
		self.clientSession,
		&PlaySubscriptionRenewalArgs{
			NetworkId:      purchase.networkId,
			PackageName:    purchase.packageName,
			SubscriptionId: purchase.sub.LineItems[0].ProductId,
			PurchaseToken:  purchase.purchaseToken,
		},
		purchase.sub,
		purchase.sku,
		purchase.startTime,
		purchase.maxExpiryTime,
	)
}

func (self *playPurchaseMoveDbTx) Rehome(purchase *playMovePurchase, fromNetworkIds []server.Id, toNetworkId server.Id, now time.Time) []server.Id {
	server.Raise(model.LockPlaySubscriptionPurchaseInTx(self.tx, self.ctx, toNetworkId, purchase.purchaseToken))
	var refundedExpiryTime *time.Time
	if model.PlayOrderVoidedInTx(self.tx, self.ctx, playPaidOrderIds(purchase.sub, purchase.maxExpiryTime)) {
		refundedExpiryTime = &purchase.maxExpiryTime
	}
	releasedNetworkIds := model.RehomePlayPurchaseEntitlementInTx(self.tx, self.ctx, purchase.purchaseToken, fromNetworkIds, toNetworkId, refundedExpiryTime, now)
	if 0 < len(releasedNetworkIds) {
		// the window can be the last period's, in its day of grace: the gate credits
		// the period after it, or holds the one that Google has yet to charge
		_, err := self.Credit(purchase)
		server.Raise(err)
	}
	return releasedNetworkIds
}

func (self *playPurchaseMoveDbTx) RecordMove(
	purchase *playMovePurchase,
	fromNetworkId server.Id,
	source storeMoveSource,
	toNetworkId server.Id,
	rehomed bool,
) {
	server.Raise(model.AddPaymentReconciliationEventInTx(self.tx, self.ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketGoogle,
		NetworkId: &toNetworkId,
		Action:    model.PaymentReconcileActionSubscriptionMoved,
		Evidence:  purchase.purchaseToken,
		Details: map[string]any{
			"from_network": fromNetworkId.String(),
			"from_account": string(source),
			"order":        purchase.sub.LatestOrderId,
			"rehomed":      rehomed,
			"leg":          "restore",
		},
	}))
	// the poll of a deleted account's purchase ended with the account
	SchedulePlaySubscriptionRenewal(
		session.NewLocalClientSession(self.ctx, "0.0.0.0:0", nil),
		self.tx,
		&PlaySubscriptionRenewalArgs{
			NetworkId:      toNetworkId,
			PackageName:    purchase.packageName,
			SubscriptionId: purchase.sub.LineItems[0].ProductId,
			PurchaseToken:  purchase.purchaseToken,
			CheckTime:      purchase.minExpiryTime,
		},
	)
}

func (self *playPurchaseMoveDbTx) RecordCreditUnknown(purchase *playMovePurchase, toNetworkId server.Id) {
	storeRecordCreditUnknownInTx(self.tx, self.ctx, model.SubscriptionMarketGoogle, toNetworkId, purchase.purchaseToken, map[string]any{
		"order":              purchase.sub.LatestOrderId,
		"product":            purchase.sub.LineItems[0].ProductId,
		"subscription_state": purchase.sub.SubscriptionState,
		"start_time":         purchase.sub.StartTime,
		"expiry_time":        purchase.maxExpiryTime.UTC().Format(time.RFC3339),
	})
}

// playPurchaseMoveRunFunc runs the rules in one transaction (runStorePurchaseMove).
// Tests replace it with a fake store.
var playPurchaseMoveRunFunc = func(
	clientSession *session.ClientSession,
	callback func(store storePurchaseMoveTx[*playMovePurchase]) storePurchaseMoveResult,
) storePurchaseMoveResult {
	return runStorePurchaseMove(clientSession.Ctx, func(accounts storeMoveAccountsDbTx) storePurchaseMoveResult {
		return callback(&playPurchaseMoveDbTx{storeMoveAccountsDbTx: accounts, clientSession: clientSession})
	})
}

// playFollowMoveFunc is the network a purchase that names namedNetworkId is
// credited to: the network it moved to when it did
// (model.FollowPlayPurchaseMoveInConn), and namedNetworkId otherwise. A new token of
// a subscription that moved, which Google names the old token with, follows it, and
// keeps that with inherit. Tests replace it.
var playFollowMoveFunc = func(
	connOwner server.PgConn,
	ctx context.Context,
	purchaseToken string,
	sub *PlaySubscription,
	namedNetworkId server.Id,
	inherit bool,
) server.Id {
	return model.FollowPlayPurchaseMoveInConn(connOwner, ctx, purchaseToken, playEarlierPurchaseTokens(sub), namedNetworkId, inherit)
}

// playFollowMoveOfRenewal is the renewal for the network the purchase is on now: a poll
// that was scheduled before the purchase moved names the one it left.
func playFollowMoveOfRenewal(
	connOwner server.PgConn,
	ctx context.Context,
	playSubscriptionRenewal *PlaySubscriptionRenewalArgs,
	sub *PlaySubscription,
) *PlaySubscriptionRenewalArgs {
	followed := *playSubscriptionRenewal
	followed.NetworkId = playFollowMoveFunc(connOwner, ctx, followed.PurchaseToken, sub, followed.NetworkId, true)
	return &followed
}

// The purchases that sub goes on from, as Google names them: the one it replaced or
// signed up again after, and the expired one of a Play Store "Resubscribe".
func playEarlierPurchaseTokens(sub *PlaySubscription) []string {
	purchaseTokens := []string{sub.LinkedPurchaseToken}
	if sub.OutOfAppPurchaseContext != nil {
		purchaseTokens = append(purchaseTokens, sub.OutOfAppPurchaseContext.ExpiredPurchaseToken)
	}
	return purchaseTokens
}

// playMoveForCreditInTx is the purchase's move, read under the purchase's lock by what
// is about to credit or hold it: nil when it never moved, and
// model.ErrPlayPurchaseMoved when it moved away from the credit's network.
func playMoveForCreditInTx(tx server.PgTx, ctx context.Context, playSubscriptionRenewal *PlaySubscriptionRenewalArgs) (*model.PlayPurchaseMove, error) {
	move := model.GetPlayPurchaseMoveInTx(tx, ctx, playSubscriptionRenewal.PurchaseToken)
	if move != nil && move.ToNetworkId != playSubscriptionRenewal.NetworkId {
		return nil, model.ErrPlayPurchaseMoved
	}
	return move, nil
}

// playBoundPurchase is a purchase without account identifiers as the move rules read
// it, with the network it is bound to: nil when it is bound to none, which the binding
// rules decide. ok is false when what names its network can't be read.
func playBoundPurchase(
	clientSession *session.ClientSession,
	packageName string,
	purchaseToken string,
	sub *PlaySubscription,
) (purchase *playMovePurchase, ok bool) {
	networkId, rootPurchaseToken, offer, bound, ok := playBindingOfPurchase(clientSession, purchaseToken, sub)
	if !ok || !bound {
		return nil, ok
	}
	return &playMovePurchase{
		packageName:           packageName,
		purchaseToken:         purchaseToken,
		sub:                   sub,
		networkId:             networkId,
		bindRootPurchaseToken: rootPurchaseToken,
		bindOffer:             offer,
	}, true
}

// playPurchaseBindingRowFunc is the purchase's own binding
// (model.GetPlayPurchaseBinding). Tests replace it.
var playPurchaseBindingRowFunc = model.GetPlayPurchaseBinding

// playBindingOfPurchase is the network that a purchase without account identifiers is
// bound to: by its own binding, by that of the purchase it goes on from, or as a Play
// Store "Resubscribe" of a purchase that named one. rootPurchaseToken and offer are the
// binding it has or would get. ok is false when a "Resubscribe" names its account in a
// way that can't be read.
func playBindingOfPurchase(
	clientSession *session.ClientSession,
	purchaseToken string,
	sub *PlaySubscription,
) (networkId server.Id, rootPurchaseToken string, offer string, bound bool, ok bool) {
	for _, boundPurchaseToken := range []string{purchaseToken, sub.LinkedPurchaseToken} {
		if boundPurchaseToken == "" {
			continue
		}
		if networkId, rootPurchaseToken, bound = playPurchaseBindingRowFunc(clientSession.Ctx, boundPurchaseToken); bound {
			return networkId, rootPurchaseToken, "", true, true
		}
	}
	resubscribedNetworkId, ok := playOutOfAppAccountNetworkIdInConn(nil, clientSession, sub, purchaseToken)
	if !ok || resubscribedNetworkId == nil {
		return server.Id{}, "", "", false, ok
	}
	return *resubscribedNetworkId, purchaseToken, model.PlayPurchaseBindingResubscribe, true, true
}

// verifyPlayPurchaseOfAnotherNetwork is the verify endpoint's answer to a purchase that
// belongs to another network than the session's: the move rules, and wrong_network when
// they refuse.
func verifyPlayPurchaseOfAnotherNetwork(
	clientSession *session.ClientSession,
	purchase *playMovePurchase,
) (*VerifyStorePurchaseResult, error) {
	sessionNetworkId := clientSession.ByJwt.NetworkId
	namedNetworkId := purchase.networkId
	refused := func(result storePurchaseMoveResult) (*VerifyStorePurchaseResult, error) {
		glog.Infof(
			"[sub]verify play purchase %s: it names network %s, session is %s: %s\n",
			purchase.sub.LatestOrderId,
			namedNetworkId,
			sessionNetworkId,
			result.reason,
		)
		return result.wrongNetworkResult(), nil
	}
	if len(purchase.sub.LineItems) == 0 {
		return refused(storePurchaseMoveRefused("it has no line items"))
	}
	var err error
	if purchase.startTime, err = purchase.sub.ParseStartTime(); err != nil {
		return refused(storePurchaseMoveRefused("its start can't be read"))
	}
	if purchase.maxExpiryTime, purchase.minExpiryTime, err = playLineItemExpiryRange(purchase.sub); err != nil {
		return refused(storePurchaseMoveRefused("its expiry can't be read"))
	}
	purchase.sku = playSkusFunc()[purchase.sub.LineItems[0].ProductId]

	now := server.NowUtc()
	result := playPurchaseMoveRunFunc(clientSession, func(store storePurchaseMoveTx[*playMovePurchase]) storePurchaseMoveResult {
		return moveGoneOwnerPurchase(store, purchase, sessionNetworkId, now)
	})
	if result.err != nil {
		return nil, result.err
	}
	if result.status == VerifyPurchaseStatusPending {
		return verifyStatusResult(VerifyPurchaseStatusPending), nil
	}
	if !result.commit {
		return refused(result)
	}
	glog.Infof(
		"[sub]verify play purchase %s of network %s for network %s: %s (%s)\n",
		purchase.sub.LatestOrderId,
		namedNetworkId,
		sessionNetworkId,
		result.status,
		result.reason,
	)
	finishStorePurchaseMove(clientSession.Ctx, model.SubscriptionMarketGoogle, purchase.sub.LatestOrderId, result, sessionNetworkId, playPurchaseBindingProRefreshFunc)
	expiryTime := purchase.minExpiryTime
	return &VerifyStorePurchaseResult{Status: result.status, ExpiryTime: &expiryTime}, nil
}
