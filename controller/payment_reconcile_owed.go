package controller

// A compute tier's or a Team's store purchase whose notice was lost (DESIGN.md 20.9's Seats on demand, DESIGN-COMPUTE.md
// 9.12). Pro's purchases have the reconciliation's own credit and end; these two have the paths their notices take
// (compute_store_apple.go, compute_store_play.go, team_store.go), which take PostgreSQL sessions of their own, so no
// run settles one while it holds its lock on the one it has.
//
//	the run           an App Store notification of such a product (payment_reconcile_apple_history.go), or an order
//	                  Google Play voided (payment_reconcile_play_voided.go), is compared with what stands here: a paid
//	                  period nothing credited is kept as sale_owed, a refund whose grants stand as refund_owed, once
//	                  each. A dry run keeps nothing and says what it would do.
//	PaymentOwedSweep  once the run has let its lock go, reads the transaction as the App Store holds it now and hands
//	                  it to the path its notice would have taken: credited, ended, or moot where nothing is left to do.
//	                  A payment that no network can be credited for, and a Team's period that is over, go to support as
//	                  credit_unfulfillable, as Pro's do. A compute month is credited however late, since its credits
//	                  don't lapse with it. A failure is an error event, and the next sweep tries again; a payment that
//	                  fails for SaleMaxAge goes to support too.
//
// A Family Sharing copy and a sandbox purchase are owed nothing.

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

// The sweep's tunables.
type PaymentOwedSettings struct {
	// The most payments, and the most refunds, of one store that a sweep settles: 100, the rest left for the next.
	SweepBatchCount int
	// How long after it was found a payment that can't be credited is tried again, before support gets it: 7 days.
	SaleMaxAge time.Duration
}

// The defaults, the only place one is set.
func DefaultPaymentOwedSettings() *PaymentOwedSettings {
	return &PaymentOwedSettings{SweepBatchCount: 100, SaleMaxAge: 7 * 24 * time.Hour}
}

// The sweep's settings. Replaceable only by tests.
var paymentOwedSettings = DefaultPaymentOwedSettings()

// The reasons the sweep records, beside those of Pro's legs.
const (
	paymentOwedReasonSettled   = "settled_since"
	paymentOwedReasonNow       = "not_owed_now"
	paymentOwedReasonUnsettled = "not_credited"
)

// The leg the events name.
const paymentOwedLeg = "owed"

// Whether productId is one whose App Store purchases are settled by the sweep.
func appleOwedProduct(productId string) bool {
	return sidecar.ComputeStoreProductFamilyOf(productId) || teamStoreProductOf(productId)
}

// Whether the App Store's transaction still owes something here: a payment nothing credited, or with refund a payment
// whose grants stand at now. False where this binary links no tables for the product.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func appleOwedInConn(connOwner server.PgConn, ctx context.Context, productId string, transactionId string, refund bool, now time.Time) bool {
	if teamStoreProductOf(productId) {
		if !server.SidecarMg6Linked() {
			return false
		}
		if refund {
			return model.LiveTeamStorePaymentNetworkIdInConn(connOwner, ctx, model.SubscriptionMarketApple, transactionId, now) != nil
		}
		return model.LiveTeamStorePaymentNetworkIdInConn(connOwner, ctx, model.SubscriptionMarketApple, transactionId, time.Time{}) == nil
	}
	if !server.SidecarMgC1Linked() {
		return false
	}
	lot := model.ComputeStoreLotInConn(connOwner, ctx, sidecarmodel.ComputeMarketAppStore, transactionId)
	if refund {
		return lot != nil && lot.ReversedTime == nil
	}
	return lot == nil
}

// Whether the App Store's claims of a transaction are of a purchase the sweep credits, or with refund ends.
func appleOwedClaims(claims map[string]any, refund bool) bool {
	ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType")
	environment, _ := appleControllerStringClaim(claims, "environment")
	upgraded, _ := claims["isUpgraded"].(bool)
	_, revoked := appleControllerInt64Claim(claims, "revocationDate")
	return ownership != "FAMILY_SHARED" && environment != appleEnvironmentSandbox && !upgraded && revoked == refund
}

// The network the claims' own token names, or nil.
func appleOwedNetworkId(claims map[string]any) *server.Id {
	token, _ := appleControllerStringClaim(claims, "appAccountToken")
	networkId, err := server.ParseId(token)
	if err != nil || networkId == (server.Id{}) {
		return nil
	}
	return &networkId
}

// Keeps what the notification of a compute tier's or a Team's transaction shows and nothing here settled, once per
// transaction in a pass. false where the pass must stop, incomplete, and be read again: the budget ran out, or what
// was found could not be written.
func (self *paymentReconcileRun) reconcileAppleHistoryOwed(claims map[string]any, productId string, transactionId string, refund bool, seenIds map[string]bool) bool {
	store := model.SubscriptionMarketApple
	if transactionId == "" || seenIds[transactionId] {
		return true
	}
	if !refund && !appleOwedClaims(claims, false) {
		// the notification's own copy: no payment of an account's own, or refunded, which its REFUND names
		seenIds[transactionId] = true
		return true
	}
	return self.isolatePurchase(store, nil, transactionId, func() bool {
		if model.PaymentOwedSettledInConn(self.connOwner, self.clientSession.Ctx, store, refund, transactionId) ||
			!appleOwedInConn(self.connOwner, self.clientSession.Ctx, productId, transactionId, refund, self.now) {
			seenIds[transactionId] = true
			return true
		}
		details := map[string]any{"leg": paymentReconcileLegHistory, "product": productId}
		if !self.dryRun {
			action := model.PaymentReconcileActionSaleOwed
			if refund {
				action = model.PaymentReconcileActionRefundOwed
			}
			seenIds[transactionId] = true
			return self.recordOnce(store, action, appleOwedNetworkId(claims), transactionId, details)
		}
		current, read, spent := self.appleHistoryCurrentClaims(store, transactionId)
		if !spent {
			return false
		}
		seenIds[transactionId] = true
		if !read || !appleOwedClaims(current, refund) {
			return true
		}
		action := self.creditAction()
		if refund {
			action = model.PaymentReconcileActionWouldEnd
		}
		self.record(store, action, appleOwedNetworkId(current), transactionId, details)
		return true
	})
}

// Keeps the refund of an order Google Play voided where its compute lot still stands. handled is false for an order no
// compute lot was credited for.
func (self *paymentReconcileRun) reconcilePlayVoidedComputeOrder(orderId string) (handled bool) {
	store := model.SubscriptionMarketGoogle
	lot := model.ComputeStoreLotInConn(self.connOwner, self.clientSession.Ctx, sidecarmodel.ComputeMarketGooglePlay, orderId)
	if lot == nil {
		return false
	}
	if lot.ReversedTime != nil {
		return true
	}
	networkId := lot.NetworkId
	details := map[string]any{"leg": paymentReconcileLegRefunds, "compute": true}
	if self.dryRun {
		self.record(store, model.PaymentReconcileActionWouldEnd, &networkId, orderId, details)
		return true
	}
	// written or not, the store lists the order again at the next run
	self.recordOnce(store, model.PaymentReconcileActionRefundOwed, &networkId, orderId, details)
	return true
}

// Takes what the store is owed settling for, this run's and what earlier sweeps left, on the run's own session.
func (self *paymentReconcileRun) takeOwed(store string) {
	if self.dryRun || !server.SidecarMg6Linked() && !server.SidecarMgC1Linked() {
		return
	}
	for _, refund := range []bool{false, true} {
		events := model.GetUnresolvedPaymentOwedEventsInConn(self.connOwner, self.clientSession.Ctx, store, refund, paymentOwedSettings.SweepBatchCount)
		self.owed = append(self.owed, events...)
	}
}

// What one sweep did.
type PaymentOwedSweepResult struct {
	Credited int `json:"credited"`
	Ended    int `json:"ended"`
	Errors   int `json:"errors"`
}

// Settles what a run took as owed (see the file header). Call it on no pinned session: it takes connections of its own.
// A failure is recorded and counted, and the sweep of the next run tries again.
func PaymentOwedSweep(ctx context.Context, owed []*model.PaymentReconciliationEvent) (result *PaymentOwedSweepResult) {
	result = &PaymentOwedSweepResult{}
	for _, event := range owed {
		if ctx.Err() != nil {
			return
		}
		paymentOwedSettle(ctx, paymentOwedSettings, event, event.Action == model.PaymentReconcileActionRefundOwed, result)
	}
	return result
}

// Settles one event and records what became of it.
func paymentOwedSettle(ctx context.Context, settings *PaymentOwedSettings, event *model.PaymentReconciliationEvent, refund bool, result *PaymentOwedSweepResult) {
	outcome := &paymentOwedOutcome{networkId: event.NetworkId}
	var settleErr error
	server.HandleError(func() {
		if event.Store == model.SubscriptionMarketGoogle {
			settleErr = playOwedSettle(ctx, event, outcome)
		} else {
			settleErr = appleOwedSettle(ctx, event, refund, server.NowUtc(), outcome)
		}
	}, func(err error) {
		settleErr = err
	})
	if settleErr != nil && ctx.Err() != nil {
		// stopped, not failed: the event stands
		return
	}
	details := map[string]any{"leg": paymentOwedLeg}
	if product, ok := event.Details["product"]; ok {
		details["product"] = product
	}
	if settleErr != nil {
		details["error"] = settleErr.Error()
		outcome.action = model.PaymentReconcileActionError
		result.Errors += 1
		// the purchase is a customer's: its id and the store's answer stay in the audit row
		glog.Errorf("[reconcile]%s: an owed purchase could not be settled; its error is in payment_reconciliation_event\n", event.Store)
		if !refund && settings.SaleMaxAge < server.NowUtc().Sub(event.EventTime) {
			outcome.action, outcome.reason = model.PaymentReconcileActionCreditUnfulfillable, paymentOwedReasonUnsettled
		}
	}
	if outcome.reason != "" {
		details["reason"] = outcome.reason
	}
	written := &model.PaymentReconciliationEvent{
		RunId: server.NewId(), Store: event.Store, NetworkId: outcome.networkId, Action: outcome.action, Evidence: event.Evidence, Details: details,
	}
	var err error
	if outcome.action == model.PaymentReconcileActionCreditUnfulfillable {
		// the path the notice takes may have recorded it so already
		_, err = addPaymentReconciliationEventOnce(nil, ctx, written)
	} else {
		err = addPaymentReconciliationEvent(nil, ctx, written)
	}
	if err != nil {
		// what was settled stands: the next sweep finds nothing left of it and records that
		glog.Errorf("[reconcile]%s: could not record what became of an owed purchase: %s\n", event.Store, err)
		result.Errors += 1
		return
	}
	switch outcome.action {
	case model.PaymentReconcileActionCredited:
		result.Credited += 1
	case model.PaymentReconcileActionEnded:
		result.Ended += 1
	}
}

// What became of an owed purchase.
type paymentOwedOutcome struct {
	action    string
	reason    string
	networkId *server.Id
}

// Settles an App Store transaction from its state now.
func appleOwedSettle(ctx context.Context, event *model.PaymentReconciliationEvent, refund bool, now time.Time, outcome *paymentOwedOutcome) error {
	transactionId := event.Evidence
	productId, _ := event.Details["product"].(string)
	outcome.action = model.PaymentReconcileActionSaleMoot
	if refund {
		outcome.action = model.PaymentReconcileActionRefundMoot
	}
	if !appleOwedInConn(nil, ctx, productId, transactionId, refund, now) {
		outcome.reason = paymentOwedReasonSettled
		return nil
	}
	claims, err := appleOwedCurrentClaims(ctx, transactionId)
	if err != nil {
		return err
	}
	if !appleOwedClaims(claims, refund) {
		outcome.reason = paymentOwedReasonNow
		return nil
	}
	if networkId := appleOwedNetworkId(claims); networkId != nil {
		outcome.networkId = networkId
	}
	notification := AppleNotificationDecodedPayload{SignedDate: now.UnixMilli(), TransactionInfo: claims}
	team := teamStoreProductOf(productId)
	notify := func() (bool, error) {
		if team {
			return teamStoreProcess().AppleNotification(ctx, notification)
		}
		return computeAppleStoreProcess().Notification(ctx, notification)
	}
	if refund {
		notification.NotificationType = appleHistoryRefundType
		if _, err := notify(); err != nil {
			return err
		}
		outcome.action = model.PaymentReconcileActionEnded
		return nil
	}

	notification.NotificationType = "SUBSCRIBED"
	if team {
		if expiresMillis, _ := appleControllerInt64Claim(claims, "expiresDate"); !time.UnixMilli(expiresMillis).After(now) {
			outcome.action, outcome.reason = model.PaymentReconcileActionCreditUnfulfillable, appleHistoryPeriodEndedReason
			return nil
		}
	} else if notification.RenewalInfo, err = appleOwedRenewalInfo(ctx, transactionId, claims); err != nil {
		return err
	}
	credited, err := notify()
	switch {
	case errors.Is(err, errAppleAccountTokenInvalid):
		outcome.action, outcome.reason = model.PaymentReconcileActionCreditUnfulfillable, "destination_unresolved"
	case errors.Is(err, model.ErrTeamStoreNotTeam):
		// its owner makes it a Team, and the app reports the purchase again
		outcome.action, outcome.reason = model.PaymentReconcileActionCreditUnfulfillable, "network_no_team"
	case err != nil:
		return err
	case credited:
		outcome.action = model.PaymentReconcileActionCredited
	default:
		// credited in between, an upgrade that owes nothing, or a network that is gone, which the path recorded
		outcome.reason = paymentOwedReasonSettled
	}
	return nil
}

// The transaction's claims as the App Store holds them now.
func appleOwedCurrentClaims(ctx context.Context, transactionId string) (map[string]any, error) {
	info, err := appleGetTransactionInfo(ctx, appleAppStoreServerApiBaseUrl, transactionId)
	if err != nil {
		return nil, err
	}
	if info == nil || info.SignedTransactionInfo == "" {
		return nil, errors.New("the App Store answered the transaction's info with no signed transaction")
	}
	claims, err := appleDecodeJwsPayload(info.SignedTransactionInfo)
	if err != nil {
		return nil, err
	}
	if currentId, _ := appleControllerStringClaim(claims, "transactionId"); currentId != transactionId {
		return nil, fmt.Errorf("the App Store answered the transaction's info with transaction %q", currentId)
	}
	return claims, nil
}

// Whether the transaction's subscription renews, and as which product, as the App Store holds it now: a plan's report
// says so to auto-renew, and a payment credited late must not turn a cancelled plan's renewal on again. A subscription
// the App Store names no status for renews nothing.
func appleOwedRenewalInfo(ctx context.Context, transactionId string, claims map[string]any) (map[string]any, error) {
	originalTransactionId, _ := appleControllerStringClaim(claims, "originalTransactionId")
	if originalTransactionId == "" {
		originalTransactionId = transactionId
	}
	statuses, err := appleGetSubscriptionStatuses(ctx, appleAppStoreServerApiBaseUrl, transactionId)
	if err != nil {
		return nil, err
	}
	if err := validateAppleSubscriptionStatuses(statuses); err != nil {
		return nil, err
	}
	for _, group := range statuses.Data {
		for _, transaction := range group.LastTransactions {
			if transaction.OriginalTransactionId == originalTransactionId && transaction.SignedRenewalInfo != "" {
				return appleDecodeJwsPayload(transaction.SignedRenewalInfo)
			}
		}
	}
	return map[string]any{"autoRenewStatus": float64(0)}, nil
}

// Ends what a voided Google Play order's compute lot gave, by the path its own notice takes.
func playOwedSettle(ctx context.Context, event *model.PaymentReconciliationEvent, outcome *paymentOwedOutcome) error {
	lot := model.ComputeStoreLotInConn(nil, ctx, sidecarmodel.ComputeMarketGooglePlay, event.Evidence)
	if lot == nil || lot.ReversedTime != nil {
		outcome.action, outcome.reason = model.PaymentReconcileActionRefundMoot, paymentOwedReasonSettled
		return nil
	}
	handled, err := computePlayStoreProcess().Rtdn(ctx, &PlayRtdnMessage{
		VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{OrderId: event.Evidence},
	})
	if err != nil {
		return err
	}
	if !handled {
		return errors.New("the compute ledger takes no store refund now")
	}
	outcome.action = model.PaymentReconcileActionEnded
	return nil
}
