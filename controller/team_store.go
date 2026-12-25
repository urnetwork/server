package controller

// A Team's included seats sold by the App Store and Google Play (DESIGN.md 20.5's Becoming Team, 20.9's Seats on
// GitHub's model; owner decisions 911, 922, 930; PAY-6): one subscription, by the month or the year, whose product ids
// are pro.yml's team.store_products, the same in both stores and none until the owner makes them. Its purchases reach
// the server as Pro's do, and neither Pro's paths nor compute's read them:
//
//	the app's report   POST /subscription/verify-apple-transaction and verify-play-purchase, routed here by product.
//	                   The app finishes the purchase only at a terminal answer; pending is a network that is no Team
//	                   yet, whose owner makes it one before the purchase counts
//	the store's notice App Store notifications and Google Play's RTDNs, routed here by product: a purchase, a renewal
//	                   and a recovered renewal credit their period, a grace period keeps the Team with no data, and a
//	                   refund or a revocation ends what its payment gave, which a reversed refund gives back
//
// A period is credited once, by the App Store's transaction id or Google Play's order id, whichever message comes first
// (model.AddTeamStorePeriod), and never once the store gave its money back, though the refund came first. An order
// Google Play voided whose notice was lost is ended by the reconciler's refund leg (payment_reconcile_play_voided.go).
// The App Store's claims are verified against Apple's pinned roots before they come here, and a Google Play purchase is
// read back from the Android Publisher API, so neither a report nor a push is trusted for what was bought.
//
// The network is the one the purchase names, which the app sets to the Team's own id; one that names none is bound to
// the network whose signed-in app reports it first, and a notice of it waits for that report. A purchase shared by an
// App Store family is no Team, and one that moved no money (a sandbox purchase, a license tester's) counts only for an
// internal tester's network or where the settings say so. A change from the month to the year is the store's: it
// prorates the money, and what the month gave stands to its end.
//
// Beside it, a Team whose included seats a store bills buys no second base at Stripe (TeamCheckout), and buys further
// seats at ur.io on a Stripe subscription of their own (team_seat_checkout.go).

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Tunables of the store Team's paths.
type TeamStoreSettings struct {
	// Credit a Google Play license tester's purchase: false, since no money moves. The App Store's testers are
	// apple.yml's, as Pro's are.
	PlayTestCredit bool
	// The part of Google Play's price its fees take: 0.3, as Pro's credit counts Stripe's.
	PlayFeeFraction float64
}

// The defaults, the only place one is set.
func DefaultTeamStoreSettings() *TeamStoreSettings {
	return &TeamStoreSettings{
		PlayTestCredit:  false,
		PlayFeeFraction: 0.3,
	}
}

// The paths of a Team the stores bill. Safe for concurrent use.
type TeamStore struct {
	settings *TeamStoreSettings
	// The Android Publisher API as compute's paths read it.
	play *ComputePlayStore
	now  func() time.Time
}

// The paths over settings, play and now, nil taking the defaults and the process's own.
func NewTeamStore(settings *TeamStoreSettings, play *ComputePlayStore, now func() time.Time) *TeamStore {
	if settings == nil {
		settings = DefaultTeamStoreSettings()
	}
	if play == nil {
		play = computePlayStoreProcess()
	}
	if now == nil {
		now = func() time.Time { return appleVerifyNowFunc() }
	}
	return &TeamStore{settings: settings, play: play, now: now}
}

// The process's paths, which the verify routes and the notices share. Replaceable only by tests.
var teamStoreProcess = func() *TeamStore {
	return teamStoreDefault()
}

// The paths over the defaults, made at their first use.
var teamStoreDefault = sync.OnceValue(func() *TeamStore {
	return NewTeamStore(nil, nil, nil)
})

// What a binding made by a Team purchase records as its offer: an identifier.
const teamStoreBindingOffer = "team"

// Whether the store product is a Team's included seats.
func teamStoreProductOf(productId string) bool {
	_, _, ok := model.Pro().Team.StoreProduct(productId)
	return ok
}

// The product verified App Store claims name, "" for none.
func appleClaimProductId(claims map[string]any) string {
	productId, _ := appleControllerStringClaim(claims, "productId")
	return productId
}

// ----- the App Store -----

// Whether a verified notification is of a Team's product: its transaction's, else its renewal's.
func teamAppleNotificationOf(notification AppleNotificationDecodedPayload) bool {
	productId := appleClaimProductId(notification.TransactionInfo)
	if productId == "" {
		productId, _ = appleControllerStringClaim(notification.RenewalInfo, "autoRenewProductId")
	}
	return teamStoreProductOf(productId)
}

// The Team period the validated transaction paid for, for the network.
func teamApplePeriod(transaction *validatedAppleTransaction, networkId server.Id) *model.TeamStorePeriod {
	return &model.TeamStorePeriod{
		NetworkId:   networkId,
		Market:      model.SubscriptionMarketApple,
		PaymentId:   transaction.transactionId,
		StartTime:   transaction.purchaseTime,
		PaidEndTime: transaction.expiresTime,
		NetRevenue:  transaction.creditNetRevenue(),
	}
}

// The app's report of a Team transaction, whose claims were verified, from the session's network.
func (self *TeamStore) VerifyApple(ctx context.Context, claims map[string]any, sessionNetworkId server.Id) (*VerifyStorePurchaseResult, error) {
	now := self.now()
	transaction, err := validateAppleTransactionAccount(AppleNotificationDecodedPayload{
		SignedDate: now.UnixMilli(), TransactionInfo: claims,
	}, model.Pro().Team.StoreProductIds(), true, true)
	if err != nil {
		glog.Infof("[team]verify apple transaction: %s\n", err)
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if appleSandboxCreditRefused(transaction, sessionNetworkId) {
		return appleSandboxPurchaseRefusal(), nil
	}
	if transaction.familyShared || transaction.upgraded {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	networkId := &transaction.networkId
	if transaction.unboundAccountToken {
		if networkId, err = appleBindTransaction(ctx, transaction.originalTransactionId, transaction.transactionId, sessionNetworkId, teamStoreBindingOffer); err != nil {
			return nil, err
		}
	}
	if networkId == nil || *networkId != sessionNetworkId {
		return verifyStatusResult(VerifyPurchaseStatusWrongNetwork), nil
	}
	period := teamApplePeriod(transaction, *networkId)
	if transaction.revoked {
		// refunded: what it gave ends, and the report never credits
		return NewVerifyStorePurchaseInvalid(), self.end(ctx, period.NetworkId, period.Market, period.PaymentId, "report")
	}
	return self.report(ctx, period)
}

// Credits a reported period and says so as the verify routes do.
func (self *TeamStore) report(ctx context.Context, period *model.TeamStorePeriod) (*VerifyStorePurchaseResult, error) {
	added, err := model.AddTeamStorePeriod(ctx, period, self.now())
	switch {
	case errors.Is(err, model.ErrTeamStoreNotTeam):
		// its owner makes it a Team, and the app reports the purchase again
		return verifyStatusResult(VerifyPurchaseStatusPending), nil
	case errors.Is(err, model.ErrPaymentNetworkNotFound):
		computeStoreRecordUnowned(ctx, period.Market, period.PaymentId, "destination_deleted", &period.NetworkId)
		return NewVerifyStorePurchaseInvalid(), nil
	case errors.Is(err, model.ErrTeamStoreRefunded):
		return NewVerifyStorePurchaseInvalid(), nil
	case err != nil:
		return nil, err
	}
	result := verifyStatusResult(VerifyPurchaseStatusAlreadyCredited)
	if added {
		result.Status = VerifyPurchaseStatusCredited
	}
	result.ExpiryTime = &period.PaidEndTime
	return result, nil
}

// A verified notification of a Team's product. processed is true only where this call credited a period. An error has
// Apple send it again.
func (self *TeamStore) AppleNotification(ctx context.Context, notification AppleNotificationDecodedPayload) (processed bool, returnErr error) {
	hold := notification.NotificationType == "DID_FAIL_TO_RENEW" && notification.Subtype == appleGracePeriodSubtype
	switch notification.NotificationType {
	case "SUBSCRIBED", "DID_RENEW", "REFUND", "REVOKE", "REFUND_REVERSED":
	case "DID_CHANGE_RENEWAL_PREF":
		// a change to the year takes effect at once; one to the month at the next renewal
		if notification.Subtype != computeAppleSubtypeUpgrade {
			return false, nil
		}
	default:
		if !hold {
			return false, nil
		}
	}
	if notification.TransactionInfo == nil {
		return false, errors.New("team apple: a notification with no verified transaction")
	}
	ends := notification.NotificationType == "REFUND" || notification.NotificationType == "REVOKE"
	transaction, err := validateAppleTransactionAccount(notification, model.Pro().Team.StoreProductIds(), !ends, true)
	if err != nil {
		return false, err
	}
	if transaction.familyShared {
		// a family member's copy names no account, and neither buys a Team nor ends the buyer's
		return false, nil
	}
	if ends {
		// before the binding is read: a report binds the purchase before it credits it, so the later of the two sees the
		// other, and no report credits it from here on
		var named *server.Id
		if !transaction.unboundAccountToken {
			named = &transaction.networkId
		}
		model.AddTeamStoreRefundInConn(nil, ctx, model.SubscriptionMarketApple, transaction.transactionId, named, notification.NotificationType)
	}
	networkId := &transaction.networkId
	if transaction.unboundAccountToken {
		if networkId, err = computeAppleBoundNetworkId(ctx, transaction.originalTransactionId); err != nil {
			return false, err
		}
		if networkId == nil {
			if ends || hold {
				return false, nil
			}
			// nothing names its network until the app's report binds it
			appleRecordUnownedTransaction(ctx, notification, "destination_unresolved", nil)
			return false, errAppleAccountTokenInvalid
		}
	}
	if ends {
		return false, self.end(ctx, *networkId, model.SubscriptionMarketApple, transaction.transactionId, notification.NotificationType)
	}
	if appleSandboxCreditRefused(transaction, *networkId) {
		return false, nil
	}
	period := teamApplePeriod(transaction, *networkId)
	switch {
	case hold:
		graceEndTime, ok := appleGracePeriodExpires(notification.RenewalInfo)
		if !ok {
			return false, nil
		}
		_, err = model.HoldTeamStorePeriod(ctx, period, graceEndTime, self.now())
	case notification.NotificationType == "REFUND_REVERSED":
		processed, err = model.RestoreTeamStorePayment(ctx, period, self.now())
	case transaction.revoked || transaction.upgraded:
		return false, nil
	default:
		processed, err = model.AddTeamStorePeriod(ctx, period, self.now())
	}
	switch {
	case errors.Is(err, model.ErrPaymentNetworkNotFound):
		appleRecordUnownedTransaction(ctx, notification, "destination_deleted", networkId)
		return false, nil
	case errors.Is(err, model.ErrTeamStoreNotTeam):
		appleRecordUnownedTransaction(ctx, notification, "network_no_team", networkId)
	case errors.Is(err, model.ErrTeamStoreRefunded):
		// the payment's own notice, sent again after its refund
		return false, nil
	}
	return processed, err
}

// Ends what a payment gave.
func (self *TeamStore) end(ctx context.Context, networkId server.Id, market model.SubscriptionMarket, paymentId string, reason string) error {
	_, err := self.endInConn(nil, ctx, networkId, market, paymentId, reason)
	return err
}

// Puts the refund of a payment on file and ends what the payment gave, on file for support as a refund of Pro's is.
// ended is false where nothing of it stood.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func (self *TeamStore) endInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, market model.SubscriptionMarket, paymentId string, reason string) (ended bool, returnErr error) {
	model.AddTeamStoreRefundInConn(connOwner, ctx, market, paymentId, &networkId, reason)
	ended, err := model.EndTeamStorePaymentInConn(connOwner, ctx, networkId, market, paymentId, self.now())
	if errors.Is(err, model.ErrPaymentNetworkNotFound) || errors.Is(err, model.ErrTeamStoreNotTeam) {
		// the network is gone, or was never a Team: nothing was credited
		return false, nil
	}
	if err != nil || !ended {
		return false, err
	}
	return true, model.AddPaymentReconciliationEventInConn(connOwner, ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     string(market),
		NetworkId: &networkId,
		Action:    model.PaymentReconcileActionRevoked,
		Evidence:  paymentId,
		Details:   map[string]any{"reason": reason, "leg": "team"},
	})
}

// ----- Google Play -----

// A Google Play subscription's Team product, or false.
func teamPlayProductOf(sub *computePlaySubscription) (productId string, months int, priceUsd float64, ok bool) {
	if len(sub.LineItems) == 0 || sub.LineItems[0] == nil {
		return "", 0, 0, false
	}
	productId = sub.LineItems[0].ProductId
	months, priceUsd, ok = model.Pro().Team.StoreProduct(productId)
	return
}

// The period the subscription's line item is paid to: its months before the expiry, or from the subscription's start
// where that is later. In the store's grace period the expiry is the grace's end.
func teamPlayPeriod(sub *computePlaySubscription, months int) (startTime time.Time, endTime time.Time, returnErr error) {
	endTime, returnErr = sub.LineItems[0].ParseExpiryTime()
	if returnErr != nil {
		return
	}
	startTime = endTime.AddDate(0, -months, 0)
	if subscriptionStart, err := time.Parse(time.RFC3339, sub.StartTime); err == nil && startTime.Before(subscriptionStart) && subscriptionStart.Before(endTime) {
		startTime = subscriptionStart
	}
	return
}

// The app's report of a Team purchase from the session's network.
func (self *TeamStore) VerifyPlay(ctx context.Context, purchaseToken string, sessionNetworkId server.Id) (*VerifyStorePurchaseResult, error) {
	return self.playPeriod(ctx, purchaseToken, &sessionNetworkId)
}

// Credits what the purchase's subscription is paid for now, as the Android Publisher API holds it, and then
// acknowledges the purchase, which Google Play refunds by itself while it is not. reporter is the reporting network,
// nil for a notice.
func (self *TeamStore) playPeriod(ctx context.Context, purchaseToken string, reporter *server.Id) (*VerifyStorePurchaseResult, error) {
	sub, err := self.play.subscription(ctx, purchaseToken)
	if computePlayGone(err) {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if err != nil {
		return nil, err
	}
	productId, months, priceUsd, ok := teamPlayProductOf(sub)
	if !ok || sub.TestPurchase != nil && !self.settings.PlayTestCredit {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	hold := false
	switch sub.SubscriptionState {
	case computePlayStateActive, computePlayStateCancelled:
		// a cancelled subscription keeps the period it paid for
	case computePlayStateGrace:
		hold = true
	case computePlayStatePending, computePlayStateOnHold, computePlayStatePaused:
		return verifyStatusResult(VerifyPurchaseStatusPending), nil
	default:
		return NewVerifyStorePurchaseInvalid(), nil
	}
	orderId := computePlayPeriodOrderId(sub)
	if orderId == "" {
		return verifyStatusResult(VerifyPurchaseStatusPending), nil
	}
	networkId, err := self.play.networkOf(ctx, computePlayAccountIdOf(sub), purchaseToken, sub.LinkedPurchaseToken, reporter)
	if errors.Is(err, errComputePlayAccountId) {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if err != nil {
		// a lookup that failed says nothing of the purchase: an invalid answer would have the app finish it, and Google
		// refund it, unacknowledged
		return nil, err
	}
	if networkId == nil {
		return nil, errors.New("team play: a subscription no account id or binding names")
	}
	if reporter != nil && *networkId != *reporter {
		return verifyStatusResult(VerifyPurchaseStatusWrongNetwork), nil
	}
	startTime, endTime, err := teamPlayPeriod(sub, months)
	if err != nil {
		return nil, err
	}
	period := &model.TeamStorePeriod{
		NetworkId:     *networkId,
		Market:        model.SubscriptionMarketGoogle,
		PaymentId:     orderId,
		PurchaseToken: purchaseToken,
		StartTime:     startTime,
		PaidEndTime:   endTime,
		NetRevenue:    model.UsdToNanoCents((1 - self.settings.PlayFeeFraction) * priceUsd),
	}
	if hold {
		_, err := model.HoldTeamStorePeriod(ctx, period, endTime, self.now())
		return verifyStatusResult(VerifyPurchaseStatusPending), err
	}
	result, err := self.report(ctx, period)
	if err != nil || result.Status != VerifyPurchaseStatusCredited && result.Status != VerifyPurchaseStatusAlreadyCredited {
		return result, err
	}
	if err := self.play.acknowledge(ctx, productId, purchaseToken, sub); err != nil {
		return nil, err
	}
	return result, nil
}

// A Google Play notice of a Team's product or of an order that paid a Team, PlayWebhook's: handled is false for any
// other, which goes on to Pro's paths. An error has Google send it again.
func (self *TeamStore) PlayRtdn(ctx context.Context, message *PlayRtdnMessage) (handled bool, returnErr error) {
	if len(model.Pro().Team.StoreProductIds()) == 0 {
		return false, nil
	}
	switch {
	case message.SubscriptionNotification != nil:
		notification := message.SubscriptionNotification
		if !teamStoreProductOf(notification.SubscriptionId) {
			return false, nil
		}
		if notification.NotificationType == computePlaySubscriptionRevoked {
			return true, self.playRevoked(ctx, notification.PurchaseToken)
		}
		result, err := self.playPeriod(ctx, notification.PurchaseToken, nil)
		if err == nil && result.Status == VerifyPurchaseStatusPending && notification.NotificationType == computePlaySubscriptionPurchased {
			// paid for a network that is no Team yet, or not paid yet
			err = errors.New("team play: a purchase not credited yet")
		}
		return true, err
	case message.VoidedPurchaseNotification != nil:
		orderId := message.VoidedPurchaseNotification.OrderId
		networkId := model.TeamStorePaymentNetworkId(ctx, model.SubscriptionMarketGoogle, orderId)
		if networkId == nil {
			return false, nil
		}
		return true, self.end(ctx, *networkId, model.SubscriptionMarketGoogle, orderId, "voided")
	}
	return false, nil
}

// A revoked subscription: what the order of its current period gave ends. One gone from the store is ended by its
// voided purchase.
func (self *TeamStore) playRevoked(ctx context.Context, purchaseToken string) error {
	sub, err := self.play.subscription(ctx, purchaseToken)
	if computePlayGone(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if sub.SubscriptionState == computePlayStateActive {
		glog.Warningf("[team]play: a revoked notice of a subscription Google Play holds active, ignored\n")
		return nil
	}
	orderId := computePlayPeriodOrderId(sub)
	networkId := model.TeamStorePaymentNetworkId(ctx, model.SubscriptionMarketGoogle, orderId)
	if networkId == nil {
		return nil
	}
	return self.end(ctx, *networkId, model.SubscriptionMarketGoogle, orderId, "revoked")
}
