package controller

// App Store Family Sharing (owner 2026-12-08, "Give family members Pro";
// model/apple_family_grant_model.go). Family Sharing is on for the
// subscription, and each family member's Apple account holds a copy of the
// organizer's subscription (inAppOwnershipType FAMILY_SHARED): its own
// original transaction id, no appAccountToken, renewed and revoked with the
// organizer's. Family members got no Pro (68 copies since 2026-06), because a
// copy is not a purchase and was refused as one. Now:
//
//   - the copy the signed-in app reports through the authenticated verify
//     endpoint (Apple's signed transaction, verified against the pinned Apple
//     roots, this app's bundle and an accepted environment in api/handlers) is
//     bound to that network, once: one copy binds to one network and the
//     binding never moves (another network's report answers wrong_network);
//   - each transaction of a bound copy is a family grant on its network, from
//     the verify endpoint or the copy's SUBSCRIBED and DID_RENEW notifications
//     (appleFamilyNotificationInTx): Pro for the transaction's period and its
//     store grace, no sale, no revenue, never the
//     apple_subscription_transaction ledger;
//   - REVOKE (the organizer stopped sharing, left the family or was refunded),
//     REFUND and EXPIRED notifications of the copy end its grant now;
//   - a copy Apple revoked is never granted.
//
// An unbound copy's notification is refused as before (no network can be
// named) and recorded nowhere: it is not a payment. Apple redelivers it, and
// once the app has reported the copy the redelivery finds the binding.

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// appleFamilyGrantTx is the transactional state the family grant rules read
// and write. The production implementation is one db transaction; tests use a
// fake.
type appleFamilyGrantTx interface {
	// NetworkExists locks the network row for the rest of the tx
	NetworkExists(networkId server.Id) bool
	// BoundNetworkId is the network the copy's original transaction id is
	// bound to
	BoundNetworkId(originalTransactionId string) (server.Id, bool)
	// Bind records the copy's original transaction id -> networkId; false if
	// already bound
	Bind(transaction *validatedAppleTransaction, networkId server.Id) bool
	// Grant is model.AddAppleFamilyGrantInTx for the transaction's network:
	// false when the transaction was granted before
	Grant(transaction *validatedAppleTransaction) (bool, error)
}

type appleFamilyGrantResult struct {
	status string
	// reason is why a report was refused (logged)
	reason string
	// commit is false when the tx must roll back (nothing may persist)
	commit bool
	err    error
}

func appleFamilyGrantRefused(reason string) appleFamilyGrantResult {
	return appleFamilyGrantResult{status: VerifyPurchaseStatusInvalid, reason: reason}
}

// appleFamilyGrantOf is the grant a family member's transaction gives its
// network: the transaction's period, and the store grace every App Store
// window ends with.
func appleFamilyGrantOf(transaction *validatedAppleTransaction) *model.AppleFamilyGrant {
	return &model.AppleFamilyGrant{
		NetworkId:     transaction.networkId,
		TransactionId: transaction.transactionId,
		StartTime:     transaction.purchaseTime,
		PaidEndTime:   transaction.expiresTime,
		EndTime:       transaction.expiresTime.Add(SubscriptionGracePeriod),
	}
}

// appleGrantFamilySharedTransaction applies the rules to a verified family
// member's copy reported by sessionNetworkId: bind the copy to the session
// network unless it is bound already, refuse it when it is bound to another
// network, and grant the transaction once.
func appleGrantFamilySharedTransaction(
	store appleFamilyGrantTx,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
) appleFamilyGrantResult {
	if !transaction.familyShared {
		return appleFamilyGrantRefused("not a family member's copy")
	}
	if transaction.revoked {
		return appleFamilyGrantRefused("Apple revoked the family member's access")
	}
	if transaction.originalTransactionId == "" {
		return appleFamilyGrantRefused("no original transaction id")
	}
	if !store.NetworkExists(sessionNetworkId) {
		return appleFamilyGrantResult{err: errors.New("session network does not exist")}
	}
	if boundNetworkId, ok := store.BoundNetworkId(transaction.originalTransactionId); ok {
		if boundNetworkId != sessionNetworkId {
			return appleFamilyGrantResult{
				status: VerifyPurchaseStatusWrongNetwork,
				reason: "the family member's copy is bound to another network",
			}
		}
	} else if !store.Bind(transaction, sessionNetworkId) {
		return appleFamilyGrantRefused("the family member's copy is already bound")
	}
	transaction.networkId = sessionNetworkId
	granted, err := store.Grant(transaction)
	if err != nil {
		return appleFamilyGrantResult{err: err}
	}
	if granted {
		return appleFamilyGrantResult{status: VerifyPurchaseStatusCredited, commit: true}
	}
	return appleFamilyGrantResult{status: VerifyPurchaseStatusAlreadyCredited, commit: true}
}

// ----- db implementation -----

type appleFamilyGrantDbTx struct {
	tx  server.PgTx
	ctx context.Context
}

func (self *appleFamilyGrantDbTx) NetworkExists(networkId server.Id) bool {
	return appleNetworkExistsInTx(self.tx, self.ctx, networkId)
}

func (self *appleFamilyGrantDbTx) BoundNetworkId(originalTransactionId string) (server.Id, bool) {
	return model.GetAppleOfferCodeBindingNetworkIdInTx(self.tx, self.ctx, originalTransactionId)
}

func (self *appleFamilyGrantDbTx) Bind(transaction *validatedAppleTransaction, networkId server.Id) bool {
	return model.BindAppleOfferCodeTransactionInTx(
		self.tx,
		self.ctx,
		transaction.originalTransactionId,
		transaction.transactionId,
		networkId,
		model.AppleBindingFamilyShared,
	)
}

func (self *appleFamilyGrantDbTx) Grant(transaction *validatedAppleTransaction) (bool, error) {
	return model.AddAppleFamilyGrantInTx(self.tx, self.ctx, appleFamilyGrantOf(transaction))
}

type appleFamilyGrantRollback struct{}

// appleFamilyGrantRunFunc runs the rules in one ReadCommitted transaction (the
// grant's lock-then-check and its cycle grant need per-statement snapshots),
// rolled back unless the result says commit. Tests replace it with a fake
// store.
var appleFamilyGrantRunFunc = func(
	ctx context.Context,
	callback func(store appleFamilyGrantTx) appleFamilyGrantResult,
) (result appleFamilyGrantResult) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(appleFamilyGrantRollback); ok {
				return
			}
			panic(r)
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		result = callback(&appleFamilyGrantDbTx{tx: tx, ctx: ctx})
		if !result.commit {
			// a panic is the tx helper's rollback path
			panic(appleFamilyGrantRollback{})
		}
	}, server.TxReadCommitted)
	return
}

// appleFamilyGrantProRefreshFunc refreshes the Pro cache once a grant has
// committed. Tests replace it.
var appleFamilyGrantProRefreshFunc = func(ctx context.Context, networkId server.Id) {
	model.UpdateProNetwork(ctx, networkId)
}

// verifyAppleFamilySharedTransaction is the verify endpoint's path for a
// family member's copy: credited is a new grant, already_credited one granted
// before (a report or a notification), wrong_network a copy bound to another
// network, invalid one Apple revoked.
func verifyAppleFamilySharedTransaction(
	ctx context.Context,
	transaction *validatedAppleTransaction,
	sessionNetworkId server.Id,
) (*VerifyStorePurchaseResult, error) {
	result := appleFamilyGrantRunFunc(ctx, func(store appleFamilyGrantTx) appleFamilyGrantResult {
		return appleGrantFamilySharedTransaction(store, transaction, sessionNetworkId)
	})
	if result.err != nil {
		return nil, result.err
	}
	switch result.status {
	case VerifyPurchaseStatusCredited:
		glog.Infof(
			"[sub]verify apple family copy %s (original %s) granted to network %s\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			sessionNetworkId,
		)
		appleFamilyGrantProRefreshFunc(ctx, sessionNetworkId)
	case VerifyPurchaseStatusAlreadyCredited:
	default:
		glog.Infof(
			"[sub]verify apple family copy %s (original %s) for network %s refused: %s\n",
			transaction.transactionId,
			transaction.originalTransactionId,
			sessionNetworkId,
			result.reason,
		)
		if result.status == VerifyPurchaseStatusWrongNetwork {
			return verifyStatusResult(VerifyPurchaseStatusWrongNetwork), nil
		}
		return NewVerifyStorePurchaseInvalid(), nil
	}
	expiryTime := transaction.expiresTime
	return &VerifyStorePurchaseResult{Status: result.status, ExpiryTime: &expiryTime}, nil
}

// appleFamilyNotificationInTx applies an App Store notification of a family
// member's copy, bound to transaction.networkId, in the webhook's transaction
// after its notification ledger admitted it: SUBSCRIBED and DID_RENEW grant
// the transaction's period (no sale), and REVOKE, REFUND and EXPIRED end the
// transaction's grant now, the first two recorded as revoked under the family
// market. Any other type changes nothing: a copy has no billing of its own,
// so its billing grace, price and renewal settings are the organizer's.
func appleFamilyNotificationInTx(
	tx server.PgTx,
	ctx context.Context,
	notification AppleNotificationDecodedPayload,
	transaction *validatedAppleTransaction,
	now time.Time,
) (granted bool, endedNetworkIds []server.Id, returnErr error) {
	switch notification.NotificationType {
	case "SUBSCRIBED", "DID_RENEW":
		if transaction.revoked {
			return false, nil, nil
		}
		granted, returnErr = model.AddAppleFamilyGrantInTx(tx, ctx, appleFamilyGrantOf(transaction))
	case "REVOKE", "REFUND", "EXPIRED":
		endedNetworkIds = model.EndAppleFamilyGrantsInTx(tx, ctx, []string{transaction.transactionId}, now)
		if notification.NotificationType == "EXPIRED" {
			return
		}
		returnErr = model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     model.SubscriptionMarketAppleFamily,
			NetworkId: &transaction.networkId,
			Action:    model.PaymentReconcileActionRevoked,
			Evidence:  transaction.transactionId,
			Details: map[string]any{
				"notification_type":    notification.NotificationType,
				"subtype":              notification.Subtype,
				"original_transaction": transaction.originalTransactionId,
				"ended":                0 < len(endedNetworkIds),
			},
		})
	}
	return
}
