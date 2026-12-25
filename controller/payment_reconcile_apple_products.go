package controller

// The products of the App Store's notification history leg (payment_reconcile_apple_history.go) that are no Pro: a
// Team's included seats (team_store.go; DESIGN.md 20.9) and the compute tiers (compute_store_apple.go; DESIGN-COMPUTE
// 9.5). A renewal or a refund whose notice our webhook lost shows only in the App Store's own list. The leg judged such
// a transaction as one of Pro's, found a product Pro does not sell and put an error on file for each sale, so nothing
// repaired it: a Team kept the seats of a month whose money Apple gave back, and one whose renewal's notice was lost
// waited for its owner's app to report it.
//
//	a sale     not credited here: credited from the transaction's current state, unless it was refunded or upgraded
//	           since; one whose period is over goes on file for support, as Pro's does
//	a refund   of a payment that still gives something: what it gave ends; and it is on file from then on, credited or
//	           not, so no report of an app that still holds the old claims credits it
//	a refund   the App Store took back, of a Team's payment: what it gave comes back, as the webhook's REFUND_REVERSED
//	           gives it back. A compute tier's lot stays reversed there too, and Pro's stays the webhook's
//
// A Team's period is written on the run's own session. The compute ledger takes connections of its own, which the run's
// pinned session may not, so a compute transaction is only found here and settled once the run has released its lock
// (appleHistoryComputeSettle). A step that fails is on file as the transaction's error, and the next runs find the
// transaction again while the leg's overlap covers its notice.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A compute transaction the leg found unsettled, by the claims the App Store answered for it during the run.
type appleHistoryComputeTransaction struct {
	transactionId string
	claims        map[string]any
	refund        bool
}

// Acts on a notice of a Team's or a compute tier's transaction. ours is false for every other product, which the leg
// goes on with. more is false when the budget ran out before the transaction's current state was read.
func (self *paymentReconcileRun) reconcileAppleHistoryProduct(claims map[string]any, transactionId string, refund bool, seenIds map[string]bool) (ours bool, more bool) {
	productId := appleClaimProductId(claims)
	team := teamStoreProductOf(productId)
	if !team && !sidecar.ComputeStoreProductFamilyOf(productId) {
		return false, true
	}
	if transactionId == "" || seenIds[transactionId] {
		return true, true
	}
	if ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType"); ownership == "FAMILY_SHARED" {
		// a family member's copy buys nothing and ends nothing
		seenIds[transactionId] = true
		return true, true
	}
	store := model.SubscriptionMarketApple
	return true, self.isolatePurchase(store, nil, transactionId, func() bool {
		if team {
			if self.appleHistoryTeamSettled(transactionId, refund) {
				seenIds[transactionId] = true
				return true
			}
		} else if self.appleHistoryComputeSettled(claims, transactionId, refund) {
			seenIds[transactionId] = true
			return true
		}
		// the notice's copy can predate a refund, its reversal or an upgrade: the current state decides
		current, read, spent := self.appleHistoryCurrentClaims(store, transactionId)
		if !spent {
			return false
		}
		seenIds[transactionId] = true
		if !read {
			return true
		}
		_, revoked := appleControllerInt64Claim(current, "revocationDate")
		upgraded, _ := current["isUpgraded"].(bool)
		ownership, _ := appleControllerStringClaim(current, "inAppOwnershipType")
		if revoked != refund || upgraded || ownership == "FAMILY_SHARED" {
			return true
		}
		switch {
		case !team:
			self.appleHistoryComputeFound(transactionId, current, refund)
		case refund:
			self.appleHistoryTeamRefund(transactionId, current)
		default:
			self.appleHistoryTeamSale(transactionId, current, false)
		}
		return true
	})
}

// Gives back a Team's payment whose refund the App Store took back, where that notice was lost: the refund on file kept
// every later run and every report from crediting it, so the Team stayed without the months it pays for. false when the
// budget ran out before the transaction's current state was read.
func (self *paymentReconcileRun) reconcileAppleHistoryReversal(claims map[string]any, transactionId string, seenIds map[string]bool) bool {
	if transactionId == "" || seenIds[transactionId] || !teamStoreProductOf(appleClaimProductId(claims)) {
		return true
	}
	if ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType"); ownership == "FAMILY_SHARED" {
		seenIds[transactionId] = true
		return true
	}
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple
	return self.isolatePurchase(store, nil, transactionId, func() bool {
		// a payment with no refund on file is a sale as any other, and one that gives something has come back. Both are
		// read before the current state, so a refund that comes after it is not the one given back
		if self.appleHistoryPeriodEnded(claims) || !model.TeamStorePaymentRefundedInConn(self.connOwner, ctx, store, transactionId) ||
			model.LiveTeamStorePaymentNetworkIdInConn(self.connOwner, ctx, store, transactionId, self.now) != nil {
			seenIds[transactionId] = true
			return true
		}
		current, read, spent := self.appleHistoryCurrentClaims(store, transactionId)
		if !spent {
			return false
		}
		seenIds[transactionId] = true
		if !read {
			return true
		}
		_, revoked := appleControllerInt64Claim(current, "revocationDate")
		upgraded, _ := current["isUpgraded"].(bool)
		if !revoked && !upgraded {
			self.appleHistoryTeamSale(transactionId, current, true)
		}
		return true
	})
}

// What the leg's events name of a transaction.
func appleHistoryProductDetails(claims map[string]any, product string) map[string]any {
	details := map[string]any{"leg": paymentReconcileLegHistory, "product_family": product}
	for _, key := range []string{"originalTransactionId", "productId", "currency", "storefront"} {
		if value, ok := appleControllerStringClaim(claims, key); ok {
			details[key] = value
		}
	}
	return details
}

// Whether the transaction's period, as its claims name it, is over: crediting it would give nobody anything.
func (self *paymentReconcileRun) appleHistoryPeriodEnded(claims map[string]any) bool {
	expiresMillis, ok := appleControllerInt64Claim(claims, "expiresDate")
	return ok && !time.UnixMilli(expiresMillis).After(self.now)
}

// ----- a Team's included seats -----

// Whether nothing is left to do for a Team's payment: a sale that was credited, whatever ended it since, and a refund
// on file whose payment gives nothing any more.
func (self *paymentReconcileRun) appleHistoryTeamSettled(transactionId string, refund bool) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple
	if !refund {
		return model.LiveTeamStorePaymentNetworkIdInConn(self.connOwner, ctx, store, transactionId, time.Time{}) != nil
	}
	return model.LiveTeamStorePaymentNetworkIdInConn(self.connOwner, ctx, store, transactionId, self.now) == nil &&
		model.TeamStorePaymentRefundedInConn(self.connOwner, ctx, store, transactionId)
}

// Credits a Team's period whose notice was lost; reversed gives back one whose refund the App Store took back.
func (self *paymentReconcileRun) appleHistoryTeamSale(transactionId string, claims map[string]any, reversed bool) {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple
	details := appleHistoryProductDetails(claims, "team")
	transaction, err := validateAppleTransactionAccount(AppleNotificationDecodedPayload{
		SignedDate: self.now.UnixMilli(), TransactionInfo: claims,
	}, model.Pro().Team.StoreProductIds(), true, true)
	if err == nil && transaction.unboundAccountToken {
		networkId, bound := appleOfferCodeBindingLookupFunc(self.connOwner, ctx, transaction.originalTransactionId)
		if bound {
			transaction.networkId = networkId
		} else {
			err = errAppleAccountTokenInvalid
		}
	}
	if errors.Is(err, errAppleAccountTokenInvalid) {
		// nothing names its network until the app's report binds it
		details["reason"] = "destination_unresolved"
		self.recordCreditUnfulfillableOnce(store, nil, transactionId, details)
		return
	}
	if err != nil {
		details["error"] = err.Error()
		self.recordOnce(store, model.PaymentReconcileActionError, nil, transactionId, details)
		return
	}
	networkId := transaction.networkId
	if appleSandboxCreditRefused(transaction, networkId) {
		return
	}
	if self.appleHistoryPeriodEnded(claims) {
		// the first pass reads months back, and what a payment gave is deleted a while past its end: a month the network
		// had is no payment for support
		if !model.TeamStorePaymentCreditedInConn(self.connOwner, ctx, networkId, store, transactionId) {
			details["reason"] = appleHistoryPeriodEndedReason
			self.recordCreditUnfulfillableOnce(store, &networkId, transactionId, details)
		}
		return
	}
	if self.dryRun {
		self.record(store, self.creditAction(), &networkId, transactionId, details)
		return
	}
	credit := model.AddTeamStorePeriodInConn
	if reversed {
		credit = model.RestoreTeamStorePaymentInConn
		details["notification_type"] = appleHistoryRefundReversedType
	}
	added, err := credit(self.connOwner, ctx, teamApplePeriod(transaction, networkId), self.now)
	switch {
	case errors.Is(err, model.ErrTeamStoreRefunded):
		// the refund's own reversal gives it back (reconcileAppleHistoryReversal)
	case errors.Is(err, model.ErrPaymentNetworkNotFound):
		details["reason"] = "destination_deleted"
		self.recordCreditUnfulfillableOnce(store, &networkId, transactionId, details)
	case errors.Is(err, model.ErrTeamStoreNotTeam):
		// its owner makes it a Team, and the app reports the purchase again
		details["reason"] = "network_no_team"
		self.recordCreditUnfulfillableOnce(store, &networkId, transactionId, details)
	case err != nil:
		details["error"] = err.Error()
		self.record(store, model.PaymentReconcileActionError, &networkId, transactionId, details)
	case added:
		self.record(store, self.creditAction(), &networkId, transactionId, details)
	}
}

// Ends what a Team's refunded payment gave, and puts the refund on file whether or not the payment was credited.
func (self *paymentReconcileRun) appleHistoryTeamRefund(transactionId string, claims map[string]any) {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple
	details := appleHistoryProductDetails(claims, "team")
	networkId := model.LiveTeamStorePaymentNetworkIdInConn(self.connOwner, ctx, store, transactionId, self.now)
	if self.dryRun {
		if networkId != nil {
			self.record(store, model.PaymentReconcileActionWouldEnd, networkId, transactionId, details)
		}
		return
	}
	if networkId == nil {
		model.AddTeamStoreRefundInConn(self.connOwner, ctx, store, transactionId, nil, appleHistoryRefundType)
		return
	}
	ended, err := teamStoreProcess().endInConn(self.connOwner, ctx, *networkId, store, transactionId, appleHistoryRefundType)
	if err != nil {
		details["error"] = err.Error()
		self.record(store, model.PaymentReconcileActionError, networkId, transactionId, details)
	} else if ended {
		self.record(store, model.PaymentReconcileActionEnded, networkId, transactionId, details)
	}
}

// ----- the compute tiers -----

// Whether nothing is left to do for a compute transaction: a sale with its lot and its period's Pro, and a refund on file
// of one that was never credited, or of one whose lot is reversed and whose Pro and tier ended. The lot, the Pro and the
// tier's end are writes of their own, in that order, so one that stopped halfway shows its lot alone, and its notice may
// be the lost one. Read on the run's session, from the ledger's tables in this same database.
func (self *paymentReconcileRun) appleHistoryComputeSettled(claims map[string]any, transactionId string, refund bool) bool {
	if !server.SidecarMgC1Linked() {
		// this binary has no compute ledger, so another one settles it
		return true
	}
	networkId, reversed := computeStoreLotInConn(self.connOwner, self.clientSession.Ctx, sidecarmodel.ComputeMarketAppStore, transactionId)
	if networkId == nil {
		// a report of claims from before the refund would credit it while no refund is on file
		return refund && model.TeamStorePaymentRefundedInConn(self.connOwner, self.clientSession.Ctx, model.SubscriptionMarketApple, transactionId)
	}
	if refund {
		return reversed && !self.appleHistoryComputeStands(claims, transactionId, *networkId)
	}
	return reversed || self.appleHistoryPeriodEnded(claims) || self.appleHistoryComputeHasPro(transactionId, *networkId)
}

// Whether the Pro of a credited compute transaction's period was written, whatever ended it since, or its network takes
// none: a Team, and one deleted since, whose delivered month would go on file as paid for nothing.
func (self *paymentReconcileRun) appleHistoryComputeHasPro(transactionId string, networkId server.Id) (has bool) {
	ctx := self.clientSession.Ctx
	server.TxInConn(ctx, self.connOwner, func(tx server.PgTx) {
		has = false
		rows, err := tx.Query(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4
			)
		`, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketComputeTier, transactionId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&has))
			}
		})
		if !has {
			has = computeTierProTeamInTx(ctx, tx, networkId) || !model.NetworkExistsInTx(tx, ctx, networkId)
		}
	}, server.TxReadCommitted)
	return
}

// Whether a refunded compute transaction still gives the network its period's Pro, or its tier.
func (self *paymentReconcileRun) appleHistoryComputeStands(claims map[string]any, transactionId string, networkId server.Id) (stands bool) {
	ctx := self.clientSession.Ctx
	originalTransactionId, _ := appleControllerStringClaim(claims, "originalTransactionId")
	expiresMillis, _ := appleControllerInt64Claim(claims, "expiresDate")
	server.DbInConn(ctx, self.connOwner, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4 AND $5 < end_time
			) OR EXISTS (
				SELECT 1 FROM compute_tier
				WHERE network_id = $1 AND market = $6 AND market_ref = $7 AND period_end = $8 AND state <> $9
			)
		`, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketComputeTier, transactionId, self.now,
			int16(sidecarmodel.ComputeMarketAppStore), originalTransactionId, time.UnixMilli(expiresMillis).UTC(), int16(sidecarmodel.ComputeTierStateEnded))
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&stands))
			}
		})
	})
	return
}

// The network a store's compute payment was credited to, nil for one that no lot stands for or in a binary without the
// ledger, and whether its lot was reversed. Read from the ledger's table in this same database.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func computeStoreLotInConn(connOwner server.PgConn, ctx context.Context, market sidecarmodel.ComputeMarket, marketRef string) (networkId *server.Id, reversed bool) {
	if !server.SidecarMgC1Linked() {
		return nil, false
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT network_id, reversed_time IS NOT NULL FROM compute_lot WHERE market = $1 AND market_ref = $2`,
			int16(market), marketRef)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&networkId, &reversed))
			}
		})
	})
	return
}

// Keeps a compute transaction for the settlement after the run; a dry run says what that would do.
func (self *paymentReconcileRun) appleHistoryComputeFound(transactionId string, claims map[string]any, refund bool) {
	store := model.SubscriptionMarketApple
	details := appleHistoryProductDetails(claims, "compute")
	if !refund && self.appleHistoryPeriodEnded(claims) {
		details["reason"] = appleHistoryPeriodEndedReason
		self.recordCreditUnfulfillableOnce(store, appleHistoryNamedNetwork(claims), transactionId, details)
		return
	}
	if self.dryRun {
		action := self.creditAction()
		if refund {
			if networkId, _ := computeStoreLotInConn(self.connOwner, self.clientSession.Ctx, sidecarmodel.ComputeMarketAppStore, transactionId); networkId == nil {
				// put on file, and nothing ends
				return
			}
			action = model.PaymentReconcileActionWouldEnd
		}
		self.record(store, action, appleHistoryNamedNetwork(claims), transactionId, details)
		return
	}
	self.appleCompute = append(self.appleCompute, &appleHistoryComputeTransaction{transactionId: transactionId, claims: claims, refund: refund})
}

// The network a transaction's account token names, or nil.
func appleHistoryNamedNetwork(claims map[string]any) *server.Id {
	token, _ := appleControllerStringClaim(claims, "appAccountToken")
	networkId, err := server.ParseId(token)
	if err != nil || networkId == (server.Id{}) {
		return nil
	}
	return &networkId
}

// Settles the compute transactions a run found, after it released its lock: each credited or reversed as the app's own
// report of it would be, once however often it comes. One that fails, or panics, leaves the others to go on.
func appleHistoryComputeSettle(ctx context.Context, runId server.Id, transactions []*appleHistoryComputeTransaction) {
	for _, transaction := range transactions {
		var networkId *server.Id
		changed := false
		var err error
		server.HandleError(func() {
			networkId, changed, err = computeAppleStoreProcess().Reconcile(ctx, transaction.claims)
		}, func(panicked error) {
			err = panicked
		})
		event := &model.PaymentReconciliationEvent{
			RunId: runId, Store: model.SubscriptionMarketApple, NetworkId: networkId, Action: model.PaymentReconcileActionCredited,
			Evidence: transaction.transactionId, Details: appleHistoryProductDetails(transaction.claims, "compute"),
		}
		switch {
		case err != nil:
			// the evidence names a customer's purchase, so it goes to the audit row and never to the log
			glog.Errorf("[reconcile]apple: a compute purchase the run found was not settled: %s\n", err)
			event.Action = model.PaymentReconcileActionError
			event.Details["error"] = fmt.Sprint(err)
		case !changed:
			continue
		case transaction.refund:
			event.Action = model.PaymentReconcileActionEnded
		}
		if err := model.AddPaymentReconciliationEvent(ctx, event); err != nil {
			glog.Errorf("[reconcile]apple: could not record a compute purchase's %s event: %s\n", event.Action, err)
		}
	}
}
