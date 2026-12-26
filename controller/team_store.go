package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The Team plan bought in a store (DESIGN.md 20.9; owner decisions 911, 922, 930; Q-UI-46, UI-109):
// the App Store's and Google Play's team.* products (sidecar.TeamStoreProducts), each the first
// price's three seats for a month or a year. Routed by product family before Pro's paths read
// anything, as compute's are, so a Team product never grants Pro and Pro's never makes a Team.
//
//	the app's report   the verify routes: credited once by its transaction or order, for the network
//	                   the purchase names, which must be a Team already. The app makes it one first
//	                   (POST /network/team-create). A report of a network that is no Team yet answers
//	                   pending, so the app keeps the purchase and reports it again
//	the notices        a renewal is credited as its report would be, a refund ends the period it paid
//	                   for, a refund the store takes back gives it again, and a failed payment tells the
//	                   Owners and Billing admins
//
// Further seats are Stripe's alone (team_stripe_seats.go), which bills them beside the store's.

// What a store keeps of a price, as Pro's store credit counts it.
const teamStoreFeeFraction = 0.3

// Tunables of the store paths.
type TeamStoreSettings struct {
	// Credit a purchase of Play's license testers: no money moves, so it is false, and a staging env
	// sets it. The App Store's sandbox follows apple.yml's testers (appleSandboxCreditRefused).
	TestCredit bool
}

func DefaultTeamStoreSettings() *TeamStoreSettings {
	return &TeamStoreSettings{}
}

// Replaceable only by tests.
var teamStoreSettingsFunc = DefaultTeamStoreSettings
var teamStoreNow = server.NowUtc

// What the product brings a period, less the store's fee: pro.yml's price, which every store
// charges in every region.
func teamStoreNetRevenue(product sidecar.TeamStoreProduct) model.NanoCents {
	team := &model.Pro().Team
	priceUsd := team.PriceBaseUsd
	if product.Year {
		priceUsd = team.PriceBaseYearUsd
	}
	return model.UsdToNanoCents((1.0 - teamStoreFeeFraction) * priceUsd)
}

// The status a report of the credit answers, or an error for one to send again.
func teamStoreCreditStatus(ctx context.Context, period *model.TeamStorePeriod) (status string, credited bool, returnErr error) {
	credited, err := model.CreditTeamStorePeriod(ctx, period, teamStoreNow())
	switch {
	case errors.Is(err, model.ErrTeamStoreNotTeam):
		return VerifyPurchaseStatusPending, false, err
	case errors.Is(err, model.ErrPaymentNetworkNotFound):
		computeStoreRecordUnowned(ctx, period.Market, period.TransactionId, "destination_deleted", &period.NetworkId)
		return VerifyPurchaseStatusInvalid, false, nil
	case err != nil:
		return "", false, fmt.Errorf("team store: %s: %w", period.Market, err)
	}
	clearSubscriptionDetailsCached(ctx, period.NetworkId)
	if credited {
		glog.Infof("[sub][team]network %s: a team period from the store %s is credited to %s\n", period.NetworkId, period.Market, period.EndTime.Format(time.RFC3339))
		return VerifyPurchaseStatusCredited, true, nil
	}
	return VerifyPurchaseStatusAlreadyCredited, false, nil
}

// ----- the App Store -----

// One Team transaction as its verified claims name it.
type teamAppleTransaction struct {
	computeAppleTransaction
	product sidecar.TeamStoreProduct
}

func teamAppleTransactionOf(claims map[string]any) (*teamAppleTransaction, error) {
	transaction := &teamAppleTransaction{}
	productId, _ := appleControllerStringClaim(claims, "productId")
	product, ok := sidecar.TeamStoreProductOf(productId)
	if !ok {
		return nil, fmt.Errorf("team apple: %q is no team product sold", productId)
	}
	transaction.product = product
	transaction.transactionId, _ = appleControllerStringClaim(claims, "transactionId")
	if transaction.transactionId == "" || 128 < len(transaction.transactionId) {
		return nil, errors.New("team apple: no transaction id")
	}
	transaction.originalTransactionId, _ = appleControllerStringClaim(claims, "originalTransactionId")
	if transaction.originalTransactionId == "" {
		transaction.originalTransactionId = transaction.transactionId
	}
	if 128 < len(transaction.originalTransactionId) {
		return nil, errors.New("team apple: an original transaction id past its bound")
	}
	if kind, ok := appleControllerStringClaim(claims, "type"); ok && kind != computeAppleTypeSubscription {
		return nil, fmt.Errorf("team apple: a %s product of type %q", productId, kind)
	}
	namesNoNetwork := false
	if token, _ := appleControllerStringClaim(claims, "appAccountToken"); token != "" {
		networkId, err := server.ParseId(token)
		if namesNoNetwork = err != nil || networkId == (server.Id{}); !namesNoNetwork {
			transaction.networkId = &networkId
		}
	}
	purchaseMillis, ok := appleControllerInt64Claim(claims, "purchaseDate")
	if !ok || purchaseMillis <= 0 {
		return nil, errors.New("team apple: no purchase date")
	}
	transaction.purchaseTime = time.UnixMilli(purchaseMillis).UTC()
	expiresMillis, ok := appleControllerInt64Claim(claims, "expiresDate")
	if !ok || expiresMillis <= purchaseMillis {
		return nil, errors.New("team apple: a subscription with no period")
	}
	transaction.expiresTime = time.UnixMilli(expiresMillis).UTC()
	if revocationMillis, ok := appleControllerInt64Claim(claims, "revocationDate"); ok && 0 < revocationMillis {
		transaction.revoked = true
	}
	transaction.environment, _ = appleControllerStringClaim(claims, "environment")
	transaction.sandbox = transaction.environment == appleEnvironmentSandbox
	ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType")
	transaction.shared = ownership == computeAppleOwnershipShared
	transaction.storefront, _ = appleControllerStringClaim(claims, "storefront")
	if namesNoNetwork {
		return transaction, errAppleStoreNoNetwork
	}
	return transaction, nil
}

// Whether the network may not be credited for a sandbox purchase: as Pro's, apple.yml's testers may
// (App Review buys in the sandbox).
func (self *teamAppleTransaction) refusedSandbox(networkId server.Id) bool {
	return appleSandboxCreditRefused(&validatedAppleTransaction{transactionId: self.transactionId, environment: self.environment}, networkId)
}

func (self *teamAppleTransaction) period(networkId server.Id, renews bool) *model.TeamStorePeriod {
	return &model.TeamStorePeriod{
		NetworkId:       networkId,
		Market:          model.SubscriptionMarketApple,
		SubscriptionRef: self.originalTransactionId,
		TransactionId:   self.transactionId,
		ProductId:       self.product.ProductId,
		SeatCount:       self.product.SeatCount,
		YearTerm:        self.product.Year,
		StartTime:       self.purchaseTime,
		EndTime:         self.expiresTime,
		NetRevenue:      teamStoreNetRevenue(self.product),
		Renews:          renews,
	}
}

// The app's report of a Team transaction, from sessionNetworkId.
func teamAppleVerifyTransaction(ctx context.Context, claims map[string]any, sessionNetworkId server.Id) (*VerifyStorePurchaseResult, error) {
	transaction, err := teamAppleTransactionOf(claims)
	if err != nil {
		glog.Infof("[sub][team]verify apple transaction: %s\n", err)
		if errors.Is(err, errAppleStoreNoNetwork) {
			transaction.recordUnowned(ctx, "destination_unresolved", nil)
		}
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if transaction.shared {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	if transaction.revoked {
		if _, err := model.RefundTeamStoreTransaction(ctx, model.SubscriptionMarketApple, transaction.transactionId, teamStoreNow()); err != nil {
			return nil, err
		}
		return NewVerifyStorePurchaseInvalid(), nil
	}
	networkId := transaction.networkId
	if networkId == nil {
		if networkId, err = computeAppleBoundNetworkId(ctx, transaction.originalTransactionId); err != nil {
			return nil, err
		}
	}
	if networkId == nil {
		if networkId, err = computeAppleBind(ctx, &transaction.computeAppleTransaction, sessionNetworkId); err != nil {
			return nil, err
		}
	}
	if networkId == nil {
		// the bind answers who holds the purchase, the reporter or an earlier one, so there is always one
		return nil, errAppleAccountTokenInvalid
	}
	if *networkId != sessionNetworkId {
		held, err := model.TeamStoreTransactionHeld(ctx, model.SubscriptionMarketApple, transaction.transactionId, *networkId)
		if err != nil {
			return nil, err
		}
		return transaction.anothersReport(ctx, *networkId, held, computeStoreNetworkExists)
	}
	if transaction.refusedSandbox(*networkId) {
		return appleSandboxPurchaseRefusal(), nil
	}
	period := transaction.period(*networkId, true)
	period.RenewsUnknown = true
	status, _, err := teamStoreCreditStatus(ctx, period)
	if err != nil && !errors.Is(err, model.ErrTeamStoreNotTeam) {
		return nil, err
	}
	if err == nil {
		teamAppleSetBilledRegion(ctx, *networkId, transaction)
	}
	return verifyStatusResult(status), nil
}

// Whether a verified notification is of a Team product: its transaction's, else its renewal's.
func teamAppleNotificationOf(notification AppleNotificationDecodedPayload) bool {
	productId, _ := appleControllerStringClaim(notification.TransactionInfo, "productId")
	if productId == "" {
		productId, _ = appleControllerStringClaim(notification.RenewalInfo, "autoRenewProductId")
	}
	return sidecar.TeamStoreProductFamilyOf(productId)
}

// A notification of a Team product. processed is true only where this call credited.
func teamAppleNotification(ctx context.Context, notification AppleNotificationDecodedPayload) (processed bool, returnErr error) {
	credits := false
	switch notification.NotificationType {
	case "SUBSCRIBED", "DID_RENEW":
		credits = true
	case "DID_CHANGE_RENEWAL_PREF":
		// an upgrade, or a month that became a year, takes effect at once; anything else at the next
		// renewal, whose DID_RENEW credits it
		credits = notification.Subtype == computeAppleSubtypeUpgrade
		if !credits {
			return false, nil
		}
	case "DID_CHANGE_RENEWAL_STATUS", "DID_FAIL_TO_RENEW", "GRACE_PERIOD_EXPIRED", "EXPIRED":
	case "REFUND", "REVOKE":
	case "REFUND_REVERSED":
		// what the refund ended runs again; a purchase that was never credited here is credited now
		credits = true
	default:
		return false, nil
	}
	if notification.TransactionInfo == nil {
		return false, errors.New("team apple: a notification with no verified transaction")
	}
	transaction, err := teamAppleTransactionOf(notification.TransactionInfo)
	if err != nil {
		if credits && errors.Is(err, errAppleStoreNoNetwork) {
			transaction.recordUnowned(ctx, "destination_unresolved", nil)
		}
		return false, err
	}
	now := teamStoreNow()
	if notification.NotificationType == "REFUND" || notification.NotificationType == "REVOKE" {
		_, err := model.RefundTeamStoreTransaction(ctx, model.SubscriptionMarketApple, transaction.transactionId, now)
		return false, err
	}
	renews := notification.NotificationType != "EXPIRED"
	if status, ok := appleControllerInt64Claim(notification.RenewalInfo, "autoRenewStatus"); ok && status == 0 {
		renews = false
	}
	if !credits {
		status := &model.TeamStoreStatus{
			Market:          model.SubscriptionMarketApple,
			SubscriptionRef: transaction.originalTransactionId,
			Renews:          renews,
			PaymentFailed:   notification.NotificationType == "DID_FAIL_TO_RENEW",
		}
		if graceMillis, ok := appleControllerInt64Claim(notification.RenewalInfo, "gracePeriodExpiresDate"); ok && 0 < graceMillis {
			status.RetryEndTime = time.UnixMilli(graceMillis).UTC()
		}
		model.SetTeamStoreStatus(ctx, status, now)
		return false, nil
	}
	if transaction.shared || transaction.revoked {
		return false, nil
	}
	networkId := transaction.networkId
	if networkId == nil {
		if networkId, err = computeAppleBoundNetworkId(ctx, transaction.originalTransactionId); err != nil {
			return false, err
		}
		if networkId == nil {
			// nothing names its network until the app's report binds it: Apple sends it again
			transaction.unreported(ctx, now)
			return false, errAppleAccountTokenInvalid
		}
	}
	if transaction.refusedSandbox(*networkId) {
		return false, nil
	}
	if notification.NotificationType == "REFUND_REVERSED" {
		if restored, err := model.RestoreTeamStoreTransaction(ctx, model.SubscriptionMarketApple, transaction.transactionId, renews, now); err != nil || restored {
			return restored, err
		}
	}
	// a network that is no Team yet is an error too, and Apple sends the notice again
	_, credited, err := teamStoreCreditStatus(ctx, transaction.period(*networkId, renews))
	if err == nil {
		teamAppleSetBilledRegion(ctx, *networkId, transaction)
	}
	return credited, err
}

// ----- Google Play -----

// A purchase token's name in our tables: tokens run past an index's width, and are credentials.
func teamPlaySubscriptionRef(purchaseToken string) string {
	if purchaseToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(purchaseToken))
	return hex.EncodeToString(sum[:])
}

// The paid period of the subscription's line item: a month or a year before its expiry, or the
// subscription's start where that is later, to its expiry.
func teamPlayPaidPeriod(sub *computePlaySubscription, product sidecar.TeamStoreProduct) (start time.Time, end time.Time, err error) {
	end, err = sub.LineItems[0].ParseExpiryTime()
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("team play: the period's expiry: %w", err)
	}
	start = end.AddDate(0, -1, 0)
	if product.Year {
		start = end.AddDate(-1, 0, 0)
	}
	if subscriptionStart, err := time.Parse(time.RFC3339, sub.StartTime); err == nil && start.Before(subscriptionStart) && subscriptionStart.Before(end) {
		start = subscriptionStart.UTC()
	}
	return start.UTC(), end.UTC(), nil
}

// Credits a subscription's current period, then acknowledges the purchase, without which Play
// refunds it after three days. reporter is the reporting network, nil for a notice.
func teamPlayPeriod(ctx context.Context, store *ComputePlayStore, purchaseToken string, reporter *server.Id) (status string, held bool, returnErr error) {
	sub, err := store.subscription(ctx, purchaseToken)
	if computePlayGone(err) {
		return VerifyPurchaseStatusInvalid, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if len(sub.LineItems) == 0 || sub.LineItems[0] == nil {
		return VerifyPurchaseStatusInvalid, false, nil
	}
	product, ok := sidecar.TeamStoreProductOf(sub.LineItems[0].ProductId)
	if !ok || sub.TestPurchase != nil && !teamStoreSettingsFunc().TestCredit {
		return VerifyPurchaseStatusInvalid, false, nil
	}
	switch sub.SubscriptionState {
	case computePlayStateActive, computePlayStateCancelled:
		// a cancelled subscription keeps the period it paid for
	case computePlayStatePending, computePlayStateGrace:
		return VerifyPurchaseStatusPending, false, nil
	default:
		return VerifyPurchaseStatusInvalid, false, nil
	}
	orderId := computePlayPeriodOrderId(sub)
	if orderId == "" {
		return VerifyPurchaseStatusPending, false, nil
	}
	networkId, err := store.networkOf(ctx, computePlayAccountIdOf(sub), purchaseToken, sub.LinkedPurchaseToken, reporter)
	if errors.Is(err, errComputePlayNoNetwork) {
		return VerifyPurchaseStatusInvalid, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if networkId == nil {
		return "", false, errors.New("team play: a subscription no account id or binding names")
	}
	if reporter != nil && *networkId != *reporter {
		held, err = model.TeamStoreTransactionHeld(ctx, model.SubscriptionMarketGoogle, orderId, *networkId)
		if err != nil {
			return "", false, err
		}
		if !held {
			exists, err := computeStoreNetworkExists(ctx, *networkId)
			if err != nil {
				return "", false, err
			}
			if !exists {
				// its own network is gone: Play gives the money back, as for that network's own report
				return VerifyPurchaseStatusInvalid, false, store.refund(ctx, orderId)
			}
		}
		return VerifyPurchaseStatusWrongNetwork, held, nil
	}
	start, end, err := teamPlayPaidPeriod(sub, product)
	if err != nil {
		return "", false, err
	}
	status, _, err = teamStoreCreditStatus(ctx, &model.TeamStorePeriod{
		NetworkId:               *networkId,
		Market:                  model.SubscriptionMarketGoogle,
		SubscriptionRef:         teamPlaySubscriptionRef(purchaseToken),
		PurchaseToken:           purchaseToken,
		TransactionId:           orderId,
		ProductId:               product.ProductId,
		SeatCount:               product.SeatCount,
		YearTerm:                product.Year,
		StartTime:               start,
		EndTime:                 end,
		NetRevenue:              teamStoreNetRevenue(product),
		Renews:                  playSubscriptionRenews(&sub.PlaySubscription),
		ReplacesSubscriptionRef: teamPlaySubscriptionRef(sub.LinkedPurchaseToken),
	})
	if err != nil {
		return status, false, err
	}
	if status == VerifyPurchaseStatusInvalid {
		// the network is gone: Play gives the money back
		if err := store.refund(ctx, orderId); err != nil {
			return "", false, err
		}
		return status, false, nil
	}
	if sub.TestPurchase == nil {
		setBilledRegion(ctx, *networkId, start, sub.RegionCode)
	}
	if err := store.acknowledge(ctx, product.ProductId, purchaseToken, sub); err != nil {
		return "", false, err
	}
	return status, false, nil
}

// The app's report of a Team purchase, from clientSession's network.
func teamPlayVerifyPurchase(args *VerifyPlayPurchaseArgs, clientSession *session.ClientSession) (*VerifyStorePurchaseResult, error) {
	if _, ok := sidecar.TeamStoreProductOf(args.ProductId); !ok {
		return NewVerifyStorePurchaseInvalid(), nil
	}
	reporter := clientSession.ByJwt.NetworkId
	status, held, err := teamPlayPeriod(clientSession.Ctx, computePlayStoreProcess(), args.PurchaseToken, &reporter)
	if err != nil && !errors.Is(err, model.ErrTeamStoreNotTeam) {
		return nil, err
	}
	if status == VerifyPurchaseStatusWrongNetwork {
		return verifyWrongNetworkResult(held), nil
	}
	return verifyStatusResult(status), nil
}

// A Team RTDN: handled is false for a message of none of the Team's products or payments.
func teamPlayRtdn(ctx context.Context, message *PlayRtdnMessage) (handled bool, returnErr error) {
	now := teamStoreNow()
	switch {
	case message.VoidedPurchaseNotification != nil:
		return model.RefundTeamStoreTransaction(ctx, model.SubscriptionMarketGoogle, message.VoidedPurchaseNotification.OrderId, now)
	case message.SubscriptionNotification == nil || !sidecar.TeamStoreProductFamilyOf(message.SubscriptionNotification.SubscriptionId):
		return false, nil
	}
	store := computePlayStoreProcess()
	notification := message.SubscriptionNotification
	switch notification.NotificationType {
	case computePlaySubscriptionPurchased, computePlaySubscriptionRenewed, computePlaySubscriptionRecovered, computePlaySubscriptionRestarted:
		_, _, err := teamPlayPeriod(ctx, store, notification.PurchaseToken, nil)
		return true, err
	}
	sub, err := store.subscription(ctx, notification.PurchaseToken)
	if computePlayGone(err) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if notification.NotificationType == computePlaySubscriptionRevoked {
		_, err := model.RefundTeamStoreTransaction(ctx, model.SubscriptionMarketGoogle, computePlayPeriodOrderId(sub), now)
		return true, err
	}
	status := &model.TeamStoreStatus{
		Market:          model.SubscriptionMarketGoogle,
		SubscriptionRef: teamPlaySubscriptionRef(notification.PurchaseToken),
		Renews:          playSubscriptionRenews(&sub.PlaySubscription),
	}
	if sub.SubscriptionState == computePlayStateGrace || sub.SubscriptionState == computePlayStateOnHold {
		status.PaymentFailed = true
		if sub.SubscriptionState == computePlayStateGrace && 0 < len(sub.LineItems) && sub.LineItems[0] != nil {
			// in its grace period Play moves the expiry on
			if expiryTime, err := sub.LineItems[0].ParseExpiryTime(); err == nil {
				status.RetryEndTime = expiryTime.UTC()
			}
		}
	}
	model.SetTeamStoreStatus(ctx, status, now)
	return true, nil
}
