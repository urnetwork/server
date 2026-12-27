package controller

// Transactional App Store entitlement processing. Inputs are the already
// verified nested JWS claims produced by api/handlers; notification and
// transaction ledgers make retries idempotent.
//
// A transaction's price is in milliunits of its own ISO 4217 currency, while
// net revenue (subscription_renewal, transfer_balance) is USD. Only a USD price
// converts. Any other currency records the paid marker, and the transaction
// ledger keeps its price and currency. The signed transaction carries no
// proceeds, and Apple directs revenue accounting to App Store Connect reports.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const appleMaximumSubscriptionDuration = 2 * 366 * 24 * time.Hour

// The App Store's billing grace period: a renewal's charge failed, Apple retries
// it, and the customer stays entitled until the renewal info's
// gracePeriodExpiresDate. DID_FAIL_TO_RENEW with this subtype starts it, and the
// subscription's status reads appleStatusBillingGrace until it ends.
const appleGracePeriodSubtype = "GRACE_PERIOD"
const appleStatusBillingGrace = 4

// A failed renewal is retried, for up to 60 days, without an entitlement.
const appleStatusBillingRetry = 3

// The subscription status of a transaction the App Store refunded or revoked
// from Family Sharing.
const appleStatusRevoked = 5

// How far a transaction's purchaseDate may lie after the moment its claims are
// judged (the notification's signedDate, or now for the verify endpoint and
// the reconciler). A purchase the customer made is dated when it was made, so
// only clock skew separates the two. A renewal is not: the App Store charges
// it ahead of the expiry (up to a day), and its purchaseDate is the start of
// the period it pays for, the previous transaction's expiresDate. On Main the
// renewals of 2026-10-17 and 2026-10-26 were charged about 8 hours before
// their period started, and every check in that span refused them as
// implausible: the DID_RENEW webhook, and the reconciler until the period
// began. Since the transaction ledger started (2026-08-11) the webhook never
// credited an ordinary production renewal; only a billing recovery, whose
// purchaseDate is its charge.
const appleMaximumPurchaseLead = 5 * time.Minute
const appleMaximumRenewalLead = 48 * time.Hour

// appleTransactionPurchaseLead is the lead the transaction's purchaseDate may
// have: a renewal's, when the claims name the transaction a RENEWAL or, when
// they name no reason, when it is not the subscription's first transaction
// (as appleSalesKind reads it).
func appleTransactionPurchaseLead(transaction *validatedAppleTransaction) time.Duration {
	switch transaction.transactionReason {
	case "RENEWAL":
		return appleMaximumRenewalLead
	case "":
		if transaction.originalTransactionId != "" && transaction.originalTransactionId != transaction.transactionId {
			return appleMaximumRenewalLead
		}
	}
	return appleMaximumPurchaseLead
}

// Apple's highest USD price, $10,000. It bounds only a USD price: a price in
// another currency is not dollars (a year of Pro in KRW is about 66,000 units)
// and records no USD revenue to bound.
const appleMaximumUsdPriceMilliunits int64 = 10_000_000

// The only currency whose price is recorded as net revenue.
const appleUsdCurrency = "USD"

// The App Store subscriptions the apps sold before the 2026 price tier
// (supporter_monthly_26 and supporter_yearly_26, from 2026-02): "supporter",
// the monthly plan from 2025-02, and "supporter_yearly", the yearly plan from
// 2025-10. Their subscribers keep renewing on them, so every path that
// credits a verified transaction (the notification webhook, the verify
// endpoint and the payment reconciler) accepts them next to the configured
// product_ids. Without them each such renewal was refused, and the subscriber
// dropped to Free while the App Store kept charging.
var appleLegacySupporterProductIds = []string{"supporter", "supporter_yearly"}

// appleProductAllowed reports whether a verified transaction's product is a
// Pro subscription this server credits. The App Store sells UR Pro only: a
// product named like a data pack (data_*) is never credited, whatever apple.yml
// lists. The packs are sold on the rails pro.yml names (data_pack_rails.go),
// and the stores are not one, so the 256 GiB pack cannot be sold here.
func appleProductAllowed(allowedProductIds []string, productId string) bool {
	if isDataPackItem(productId) {
		return false
	}
	return slices.Contains(allowedProductIds, productId) ||
		slices.Contains(appleLegacySupporterProductIds, productId)
}

type validatedAppleTransaction struct {
	networkId     server.Id
	transactionId string
	productId     string
	purchaseTime  time.Time
	expiresTime   time.Time
	// USD. Only a USD price converts; a price in any other currency, or with no
	// currency, records the paid marker so that the balance stays paid.
	netRevenue model.NanoCents
	// the transaction price in milliunits of currency, the three-letter ISO
	// 4217 code from the claims ("" when they name none or a malformed one)
	priceMilliunits int64
	currency        string
	// storefront is the App Store storefront (ISO alpha-3), which prices the
	// regional tier; the offer fields say whether the purchase used an offer
	// (offerType 3 = offer code) and which one
	storefront        string
	offerType         int64
	offerIdentifier   string
	offerDiscountType string
	// originalTransactionId names the subscription across renewals; an
	// offer-code binding (apple_offer_code_binding) is keyed on it
	originalTransactionId string
	// originalPurchaseTime is when the subscription's first transaction was
	// bought, zero when the claims do not say; read for the sales notice
	originalPurchaseTime time.Time
	// transactionReason is PURCHASE (the customer bought) or RENEWAL (the
	// store renewed), "" when the claims do not say; read for the sales notice
	transactionReason string
	// environment is the App Store environment the signed transaction names
	// ("Production", "Sandbox"), "" when the claims do not say. Every path that
	// reads the claims verified them first: the webhook and the verify
	// endpoint against the pinned Apple roots and apple.yml's accepted
	// environments, the reconciler as an authenticated pull from Apple.
	environment string
	// unboundAccountToken is set when the claims carry no appAccountToken at
	// all (bought in Apple's sheets or the App Store: an offer-code redemption
	// through the redeem sheet or link, or a subscription bought there).
	// networkId is then zero until the binding resolves it.
	unboundAccountToken bool
	// revoked is set when the claims carry a revocationDate: Apple refunded
	// the transaction or revoked its family sharing
	revoked bool
	// upgraded is set when the claims carry isUpgraded: the customer upgraded,
	// the subscription went on as another transaction from that moment, and
	// Apple refunded the rest of this one
	upgraded bool
	// familyShared is set when the transaction is a family member's access to
	// the purchaser's subscription (inAppOwnershipType FAMILY_SHARED), not a
	// purchase of the account's own
	familyShared bool
	// movedFromNetworkId is the network the appAccountToken names when
	// networkId is the network the subscription moved to
	// (apple_subscription_move_controller.go); nil otherwise
	movedFromNetworkId *server.Id
}

// sandbox reports whether the transaction is a sandbox purchase: TestFlight,
// App Review or a sandbox tester. No money moves for it.
func (self *validatedAppleTransaction) sandbox() bool {
	return self.environment == appleEnvironmentSandbox
}

// The fraction of an App Store USD price the server keeps out of the net
// revenue it records for a transaction. The subscriptions dashboard's revenue
// takes the same fraction off an App Store price
// (subscriptionMetricsStoreFeeFractions).
const appleTransactionFeeFraction = 0.2

// creditNetRevenue is the net revenue a credit records for the transaction:
// zero for a sandbox purchase, which keeps its Pro entitlement but earned
// nothing, and the validated net revenue otherwise.
func (self *validatedAppleTransaction) creditNetRevenue() model.NanoCents {
	if self.sandbox() {
		return 0
	}
	return self.netRevenue
}

// Returns true only when this call committed a new entitlement. Valid retries
// return false and are acknowledged without adding balances a second time.
//
// A compute.* product's notification goes to compute's own path
// (compute_store_apple.go), routed by product family before anything here
// reads it, so it never grants Pro and Pro's products never credit compute.
func ProcessAppleNotification(
	ctx context.Context,
	notification AppleNotificationDecodedPayload,
	allowedProductIds []string,
) (processed bool, returnErr error) {
	if computeAppleNotificationOf(notification) {
		return computeAppleStoreProcess().Notification(ctx, notification)
	}
	// and a team.* product's to the Team's (team_store.go)
	if teamAppleNotificationOf(notification) {
		return teamAppleNotification(ctx, notification)
	}
	notificationId, err := server.ParseId(notification.NotificationUUID)
	if err != nil {
		return false, errors.New("invalid notification UUID")
	}

	actionable := notification.NotificationType == "SUBSCRIBED" || notification.NotificationType == "DID_RENEW"
	// REFUND / REVOKE: Apple returned the money (or revoked family-shared
	// access) -- the transaction's entitlement must END now (UPGRADE.md §2 S7).
	// Verified through the SAME pinned-root path as SUBSCRIBED/DID_RENEW (this
	// function only ever sees already-verified claims), and the transaction is
	// validated the same way minus the entitlement fields a revocation payload
	// need not carry.
	revocation := notification.NotificationType == "REFUND" || notification.NotificationType == "REVOKE"
	// REFUND_REVERSED: Apple reversed a refund, and the paid window the REFUND
	// ended comes back for what is left of it (appleReverseRefund). It needs
	// the transaction's paid window, so its claims are validated like a
	// credit's.
	reversal := notification.NotificationType == "REFUND_REVERSED"
	var transaction *validatedAppleTransaction
	// DID_FAIL_TO_RENEW in the billing grace period holds Pro to its end
	// (appleHoldGraceEntitlementInTx). The hold needs the transaction's paid
	// window; a payload without one is still acknowledged, as before, and holds
	// nothing.
	var graceTransaction *validatedAppleTransaction
	// A revocation's claims with the transaction's paid window: the window of a credit
	// from before the ledger is known by its end alone. A payload without one ends the
	// window that names the transaction.
	var revokedTransaction *validatedAppleTransaction
	if notification.TransactionInfo != nil {
		transaction, err = validateAppleTransactionBound(ctx, notification, allowedProductIds, actionable || reversal)
		if err != nil {
			if actionable && errors.Is(err, errAppleAccountTokenInvalid) {
				appleRecordUnownedTransaction(ctx, notification, "destination_unresolved", nil)
			}
			return false, err
		}
		if notification.NotificationType == "DID_FAIL_TO_RENEW" && notification.Subtype == appleGracePeriodSubtype {
			if graceTransaction, err = validateAppleTransactionBound(ctx, notification, allowedProductIds, true); err != nil {
				glog.Infof("[sub]apple grace notification for transaction %s holds nothing: %v\n", transaction.transactionId, err)
				graceTransaction = nil
			}
		}
		if revocation && !transaction.familyShared {
			if revokedTransaction, err = validateAppleTransactionBound(ctx, notification, allowedProductIds, true); err != nil {
				glog.Infof("[sub]apple revocation of transaction %s names no paid window: %v\n", transaction.transactionId, err)
				revokedTransaction = nil
			}
		}
	} else if actionable || revocation || reversal || notification.NotificationType == "EXPIRED" {
		return false, errors.New("missing verified transaction claims")
	}

	var revokedNetworkIds []server.Id
	graceHeld := false
	var restored *model.ReconcileSubscriptionRenewal
	family := transaction != nil && transaction.familyShared
	// the purchase's account was deleted: a refund or revocation ends its window as any
	// other, and nothing else is done for it
	accountGone := false
	refundTakenBack := false
	reversed := false
	var familyEndedNetworkIds []server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		processed = false
		returnErr = nil
		revokedNetworkIds = nil
		graceHeld = false
		restored = nil
		familyEndedNetworkIds = nil
		accountGone = false
		refundTakenBack = false
		reversed = false

		if transaction != nil {
			accountGone = !appleNetworkExistsInTx(tx, ctx, transaction.networkId)
			if accountGone && (!revocation || family) {
				returnErr = errAppleAccountNetworkMissing
				return
			}
		}

		notificationTag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO apple_notification (
					notification_uuid,
					notification_type,
					subtype,
					signed_date
				)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING
			`,
			notificationId,
			notification.NotificationType,
			notification.Subtype,
			appleSignedTime(notification),
		))
		if notificationTag.RowsAffected() == 0 {
			return
		}
		if family {
			// a family member's copy: a family grant, never a sale
			// (apple_family_grant_controller.go)
			var familyErr error
			processed, familyEndedNetworkIds, familyErr = appleFamilyNotificationInTx(tx, ctx, notification, transaction, server.NowUtc())
			// the grant or end commits with the notification's ledger row or
			// neither does; Apple retries the notification
			server.Raise(familyErr)
			return
		}
		if !(actionable || revocation || reversal || graceTransaction != nil) {
			return
		}

		if reversal {
			restored = appleReverseRefund(&appleRefundReversalDbTx{tx: tx, ctx: ctx}, transaction, notification, server.NowUtc())
			if restored == nil {
				// a refund of a period that was over ended no window, and took back
				// only the days given back for it
				model.GiveBackStoreOverlapAgainInTx(tx, ctx, transaction.networkId, model.SubscriptionMarketApple, transaction.transactionId, server.NowUtc())
			}
			reversed = true
			return
		}

		if graceTransaction != nil {
			if graceExpires, ok := appleGracePeriodExpires(notification.RenewalInfo); ok {
				held, holdErr := appleHoldGraceEntitlementInTx(tx, ctx, graceTransaction, graceExpires, server.NowUtc())
				// the hold commits with the notification's ledger row or neither
				// does; Apple retries the notification
				server.Raise(holdErr)
				graceHeld = held
			}
			return
		}

		if notification.NotificationType == "REFUND" &&
			model.AppleRefundTakenBackInTx(tx, ctx, transaction.transactionId, appleSignedTime(notification), appleRefundsSince(revokedTransaction)) {
			// Apple took this refund back, and the reversal was processed
			// first: the purchase stands
			refundTakenBack = true
			return
		}

		if revocation {
			// End the transaction's renewal and the pro balance it granted; the
			// apple_subscription_transaction ledger row STAYS as history (it is
			// the idempotency gate for the credit, and the credit did happen).
			// Idempotent two ways: the notification ledger above absorbs a
			// redelivery, and the end itself only touches windows still in the
			// future -- so a REFUND after a REVOKE (or after natural expiry)
			// ends nothing twice.
			revokedNetworkIds = model.EndReconciledEntitlementForTransactionsInTx(
				tx,
				ctx,
				model.SubscriptionMarketApple,
				[]string{transaction.transactionId},
				server.NowUtc(),
			)
			// and the window of a credit from before the ledger, which does not
			// name the transaction
			if revokedTransaction != nil {
				for _, networkId := range model.EndPreLedgerAppleEntitlementInTx(
					tx,
					ctx,
					transaction.networkId,
					transaction.transactionId,
					revokedTransaction.expiresTime.Add(SubscriptionGracePeriod),
					server.NowUtc(),
				) {
					if !slices.Contains(revokedNetworkIds, networkId) {
						revokedNetworkIds = append(revokedNetworkIds, networkId)
					}
				}
			}
			// a period that is over has nothing left to end, but the days given
			// back for it can still wait
			for _, networkId := range model.RevokeStoreOverlapInTx(tx, ctx, model.SubscriptionMarketApple, transaction.transactionId, server.NowUtc()) {
				if !slices.Contains(revokedNetworkIds, networkId) {
					revokedNetworkIds = append(revokedNetworkIds, networkId)
				}
			}
			if eventErr := model.AddPaymentReconciliationEventInTx(tx, ctx, &model.PaymentReconciliationEvent{
				RunId:     server.NewId(),
				Store:     model.SubscriptionMarketApple,
				NetworkId: &transaction.networkId,
				Action:    model.PaymentReconcileActionRevoked,
				Evidence:  transaction.transactionId,
				Details: map[string]any{
					"notification_type": notification.NotificationType,
					"subtype":           notification.Subtype,
					"signed_date":       appleSignedTime(notification),
					"ended":             0 < len(revokedNetworkIds),
				},
			}); eventErr != nil {
				// the event commits with the clawback or neither does; Apple
				// retries the notification
				server.Raise(eventErr)
			}
			return
		}

		processed = appleCreditSubscriptionTransactionInTx(tx, ctx, notificationId, transaction)
	}, server.TxReadCommitted, server.OptNoRetry())

	if processed {
		model.UpdateProNetwork(ctx, transaction.networkId)
	}
	if graceHeld {
		model.UpdateProNetwork(ctx, graceTransaction.networkId)
	}
	for _, networkId := range revokedNetworkIds {
		// the entitlement ended under the network -- make the downgrade visible
		// immediately rather than after ProCacheTtl
		model.UpdateProNetwork(ctx, networkId)
	}
	for _, networkId := range familyEndedNetworkIds {
		model.UpdateProNetwork(ctx, networkId)
	}
	if restored != nil {
		// a marker retention removed has no row to reopen; the repair's own
		// checks make this a no-op when the marker came back with the window
		if _, err := model.RepairReconciledProEntitlement(ctx, model.SubscriptionMarketApple, restored, server.NowUtc(), false); err != nil {
			glog.Errorf("[sub]apple refund reversal of transaction %s: could not repair the Pro marker: %v\n", transaction.transactionId, err)
		}
		glog.Infof("[sub]apple refund reversal: restored transaction %s on network %s\n", transaction.transactionId, restored.NetworkId)
	}
	if reversed {
		// the window, or the days given back for a period that is over
		model.UpdateProNetwork(ctx, transaction.networkId)
	}
	if refundTakenBack {
		glog.Infof("[sub]apple refund of transaction %s: Apple took it back already, nothing ended\n", transaction.transactionId)
	}
	if actionable && errors.Is(returnErr, errAppleAccountNetworkMissing) {
		appleRecordUnownedTransaction(ctx, notification, "destination_deleted", &transaction.networkId)
	}
	if returnErr == nil && transaction != nil && !family && !accountGone && !refundTakenBack {
		// a family member is no customer of the onboarding funnel: no trial
		// outcome and no refund of its own
		appleRecordOnboardingOutcome(ctx, notification.NotificationType, transaction, processed, revokedNetworkIds)
		if autoRenewStatus, ok := appleControllerInt64Claim(notification.RenewalInfo, "autoRenewStatus"); ok {
			otherPlanRenewalChanged(ctx, transaction.networkId, model.SubscriptionMarketApple, "", autoRenewStatus == 1)
		}
	}
	return processed, returnErr
}

// appleSignedTime is when Apple signed the notification, the same in every repeat.
func appleSignedTime(notification AppleNotificationDecodedPayload) time.Time {
	return time.UnixMilli(notification.SignedDate).UTC()
}

// appleRefundsSince is a time before the first refund the transaction can have: the
// App Store charges a renewal ahead of its period. Zero, for all of them, when
// the claims name no paid window.
func appleRefundsSince(transaction *validatedAppleTransaction) time.Time {
	if transaction == nil || transaction.purchaseTime.IsZero() {
		return time.Time{}
	}
	return transaction.purchaseTime.Add(-appleMaximumRenewalLead)
}

// The verified transaction names no network this server can credit: no
// appAccountToken and no binding, or a token that is not a network id. The
// message is the one these refusals always logged.
var errAppleAccountTokenInvalid = errors.New("invalid App Store account token")

// The verified transaction's appAccountToken names a network that does not
// exist (deleted).
var errAppleAccountNetworkMissing = errors.New("App Store account token does not name an existing network")

// appleRecordUnownedTransactionFunc is the durable-record seam for paid App
// Store transactions no live network can be credited for. Replaceable only by
// hermetic tests; production never mutates it.
var appleRecordUnownedTransactionFunc = model.AddPaymentReconciliationEventOnce

// appleRecordUnownedTransaction records, once per transaction, a verified paid
// App Store transaction (SUBSCRIBED / DID_RENEW) that no live network can be
// credited for: no appAccountToken and no binding (destination_unresolved), or
// a token naming a deleted network (destination_deleted). The App Store keeps
// charging that subscriber, so the payment must stay visible to the owner even
// though the notification is refused; nothing here picks an owner. Apple
// redelivers a refused notification, and each delivery finds the one row. A
// purchase the signed-in app reports later is bound and credited through the
// ledger, which resolves the row for the monitor. A family-shared transaction
// is not the customer's own purchase and is not recorded. Never fails the
// caller.
func appleRecordUnownedTransaction(
	ctx context.Context,
	notification AppleNotificationDecodedPayload,
	reason string,
	networkId *server.Id,
) {
	claims := notification.TransactionInfo
	if ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType"); ownership == "FAMILY_SHARED" {
		return
	}
	transactionId, _ := appleControllerStringClaim(claims, "transactionId")
	if transactionId == "" || len(transactionId) > 128 {
		return
	}
	details := map[string]any{
		"reason":            reason,
		"leg":               "webhook",
		"notification_type": notification.NotificationType,
		"subtype":           notification.Subtype,
	}
	for key, claim := range map[string]string{
		"original_transaction": "originalTransactionId",
		"product":              "productId",
		"storefront":           "storefront",
		"currency":             "currency",
	} {
		if value, ok := appleControllerStringClaim(claims, claim); ok && value != "" && len(value) <= 128 {
			details[key] = value
		}
	}
	for key, claim := range map[string]string{
		"purchase_date": "purchaseDate",
		"expires_date":  "expiresDate",
	} {
		if millis, ok := appleControllerInt64Claim(claims, claim); ok {
			details[key] = time.UnixMilli(millis).UTC().Format(time.RFC3339)
		}
	}
	if price, ok := appleControllerInt64Claim(claims, "price"); ok {
		details["price_milliunits"] = price
	}
	added, err := appleRecordUnownedTransactionFunc(ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketApple,
		NetworkId: networkId,
		Action:    model.PaymentReconcileActionCreditUnfulfillable,
		Evidence:  transactionId,
		Details:   details,
	})
	if err != nil {
		glog.Errorf("[apple]transaction %s: could not record the unowned payment: %s\n", transactionId, err)
		return
	}
	if added {
		glog.Errorf(
			"[apple]transaction %s (original %v) is paid but no live network can be credited (%s); recorded for support as credit_unfulfillable\n",
			transactionId,
			details["original_transaction"],
			reason,
		)
	}
}

// appleRecordOnboardingOutcome writes the onboarding trial and refund outcomes
// a notification implies (mmm/onboarding/PLAN.md "MEASUREMENT", S3): a
// DID_RENEW credited after a recorded trial purchase is trial.converted, an
// EXPIRED within the trial window is trial.cancelled, and REFUND / REVOKE is a
// refund for every network whose entitlement ended. Never fails the caller.
func appleRecordOnboardingOutcome(ctx context.Context, notificationType string, transaction *validatedAppleTransaction, processed bool, revokedNetworkIds []server.Id) {
	defer func() {
		if r := recover(); r != nil {
			glog.Warningf("[onboarding]apple outcome %s: %v\n", notificationType, r)
		}
	}()
	now := server.NowUtc()
	plan := applePlanForProductId(transaction.productId)
	switch notificationType {
	case "DID_RENEW":
		if processed {
			storeTrialConverted(ctx, transaction.networkId, model.OnboardingStoreApple, plan, now)
		}
	case "EXPIRED":
		storeTrialCancelled(ctx, transaction.networkId, model.OnboardingStoreApple, plan, now)
	case "REFUND", "REVOKE":
		networkIds := revokedNetworkIds
		if len(networkIds) == 0 {
			networkIds = []server.Id{transaction.networkId}
		}
		for _, networkId := range networkIds {
			RecordRefund(ctx, networkId, model.OnboardingStoreApple, 0)
		}
	}
}

func appleNetworkExistsInTx(tx server.PgTx, ctx context.Context, networkId server.Id) bool {
	err := model.LockPaymentNetworkInTx(tx, ctx, networkId)
	if errors.Is(err, model.ErrPaymentNetworkNotFound) {
		return false
	}
	server.Raise(err)
	return true
}

// appleCreditSubscriptionTransactionInTx is the ONE place a verified App Store
// transaction turns into an entitlement, gated by the
// apple_subscription_transaction ledger (ON CONFLICT DO NOTHING,
// rows-affected checked) in the SAME tx as the credit. Shared by the
// notification webhook (ProcessAppleNotification) and the payment reconciler,
// so a reconcile credit racing a late notification for the same transaction
// produces exactly one credit -- whichever inserts the ledger row second sees
// zero rows affected and adds nothing.
//
// notificationId is the notification UUID for webhook credits; the reconciler
// passes a fresh id (the column is only a provenance pointer, unique per row).
// The ledger row keeps the transaction's price and currency, the only record
// of what a credit in another currency was paid. Returns true only when this
// call committed a new entitlement. The caller must refresh the pro cache
// (model.UpdateProNetwork) after commit when true.
//
// A sandbox purchase (TestFlight, App Review) is credited only for an
// internal tester's network (apple_sandbox_testers.go); for any other network
// nothing is written, not even the ledger row, and false is returned. A
// tester's sandbox purchase is credited like any other, through the same
// ledger gate. It records no revenue on the renewal or the balance, and posts
// no sales notice. The balance's paid column is generated from its revenue,
// so the sandbox balance is unpaid: payout planning counts its traffic as
// unpaid.
func appleCreditSubscriptionTransactionInTx(
	tx server.PgTx,
	ctx context.Context,
	notificationId server.Id,
	transaction *validatedAppleTransaction,
) bool {
	if appleSandboxCreditRefused(transaction, transaction.networkId) {
		// a free purchase for a network that is not an internal tester
		return false
	}
	if transaction.revoked {
		// Apple refunded or revoked it: a credit now would give Pro for money
		// returned, and the refund's end has already run
		return false
	}
	if transaction.upgraded {
		// the subscription went on as another transaction, which pays for the
		// period from the upgrade: a credit of this one would give Pro to its
		// old expiry a second time, and count a sale Apple refunded the rest of
		return false
	}
	if transaction.familyShared {
		// a family member's copy is not a purchase: its Pro is a family grant
		// (apple_family_grant_controller.go), never a second sale of the
		// organizer's price
		return false
	}
	if appleTransactionCreditedBeforeLedgerInTx(tx, ctx, transaction) {
		// the pre-ledger handler already credited this paid window; a second
		// credit would add another Pro balance for it
		return false
	}
	if model.AppleRefundStandsInTx(tx, ctx, transaction.transactionId, appleRefundsSince(transaction)) {
		// Apple refunded it since these claims were signed: a repeated
		// notification, or an app's report, can come after the refund's. The
		// caller sees it as in claims that name the revocation
		transaction.revoked = true
		return false
	}
	if appleWindowCutInTx(tx, ctx, transaction) {
		// it credited this paid window and something ended it early. The
		// purchase stands, so what was paid for is given back, and it is no
		// second sale
		return appleGiveBackWindowRestInTx(tx, ctx, notificationId, transaction, server.NowUtc())
	}
	if !appleAddLedgerTransactionInTx(tx, ctx, notificationId, transaction) {
		return false
	}

	endTime := transaction.expiresTime.Add(SubscriptionGracePeriod)
	paidEndTime := transaction.expiresTime
	renewal := &model.SubscriptionRenewal{
		NetworkId:          transaction.networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          transaction.purchaseTime,
		EndTime:            endTime,
		NetRevenue:         transaction.creditNetRevenue(),
		SubscriptionMarket: model.SubscriptionMarketApple,
		TransactionId:      transaction.transactionId,
		PaidEndTime:        &paidEndTime,
	}
	server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, renewal))
	if 0 < transaction.priceMilliunits && 0 < renewal.NetRevenue {
		// the days of the period that were paid for already in another way are
		// added after them (model/store_overlap_model.go)
		model.GiveBackStoreOverlapInTx(tx, ctx, transaction.networkId, model.SubscriptionMarketApple, transaction.purchaseTime, paidEndTime, server.NowUtc())
	}
	// the regional price tier (from the storefront) and the welcome offer (an
	// offer-code purchase)
	appleRecordOnboardingInTx(tx, ctx, transaction)
	appleSetBilledRegionInTx(tx, ctx, transaction)
	// the re-engagement program's win-back offer (a win-back offer purchase),
	// under its own savepoint
	appleRecordWinbackInTx(tx, ctx, transaction)

	// the period's Pro marker holds no data (SupporterPeriodTransferBalance)
	model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
		NetworkId:             transaction.networkId,
		StartTime:             transaction.purchaseTime,
		EndTime:               endTime,
		StartBalanceByteCount: SupporterPeriodTransferBalance,
		SubsidyNetRevenue:     transaction.creditNetRevenue(),
		BalanceByteCount:      SupporterPeriodTransferBalance,
		Pro:                   true,
	})
	// the period's data: the full Pro grant for the cycle it starts
	model.GrantProCycleInTx(tx, ctx, transaction.networkId)
	if transaction.sandbox() {
		// no payment was made, so there is no sale to post
		return true
	}
	// the ledger row is new: this transaction is a new payment, posted once
	// the caller's transaction commits
	addSalesPaymentNoticeInTx(tx, func() *model.SalesPaymentNotice {
		return appleSalesNotice(transaction)
	})
	return true
}

// Adds the transaction to the apple_subscription_transaction ledger; false when it
// is there already.
func appleAddLedgerTransactionInTx(
	tx server.PgTx,
	ctx context.Context,
	notificationId server.Id,
	transaction *validatedAppleTransaction,
) bool {
	transactionTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO apple_subscription_transaction (
				transaction_id,
				notification_uuid,
				network_id,
				product_id,
				price_milliunits,
				currency
			)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))
			ON CONFLICT DO NOTHING
		`,
		transaction.transactionId,
		notificationId,
		transaction.networkId,
		transaction.productId,
		transaction.priceMilliunits,
		transaction.currency,
	))
	return transactionTag.RowsAffected() == 1
}

// appleWindowCutInTx reports whether the handler from before the ledger credited the
// transaction's window and something ended it early
// (model.HasCutPreLedgerAppleRenewalInTx).
func appleWindowCutInTx(tx server.PgTx, ctx context.Context, transaction *validatedAppleTransaction) bool {
	return model.HasCutPreLedgerAppleRenewalInTx(
		tx,
		ctx,
		transaction.networkId,
		transaction.purchaseTime,
		transaction.expiresTime.Add(SubscriptionGracePeriod),
	)
}

// appleGiveBackWindowRestInTx gives the network what is left of a window that was
// ended early (appleWindowCutInTx), once: the ledger row, which the first credit had
// none of, holds back every later report. The first credit recorded the sale, so this
// one records no revenue and posts no sales notice. false when
// it gave nothing: the window's own end has passed, or the ledger has the transaction.
// The caller has established that it is neither refunded nor upgraded, and refreshes
// the pro cache after the commit when true.
func appleGiveBackWindowRestInTx(
	tx server.PgTx,
	ctx context.Context,
	notificationId server.Id,
	transaction *validatedAppleTransaction,
	now time.Time,
) bool {
	purchase := appleTransactionPurchase(transaction)
	if !now.Before(purchase.EndTime) || !appleAddLedgerTransactionInTx(tx, ctx, notificationId, transaction) {
		return false
	}
	model.OpenAppleTransactionRestInTx(tx, ctx, purchase, transaction.networkId, now)
	glog.Infof("[sub]apple transaction %s: its window ended early, and the rest of it was given back\n", transaction.transactionId)
	return true
}

func appleTransactionPurchase(transaction *validatedAppleTransaction) *model.AppleTransactionPurchase {
	return &model.AppleTransactionPurchase{
		TransactionId:   transaction.transactionId,
		ProductId:       transaction.productId,
		PriceMilliunits: transaction.priceMilliunits,
		Currency:        transaction.currency,
		Paid:            0 < transaction.priceMilliunits && !transaction.sandbox(),
		PaidEndTime:     transaction.expiresTime,
		EndTime:         transaction.expiresTime.Add(SubscriptionGracePeriod),
	}
}

// The end of the billing grace period the renewal info names; ok false when it
// names none.
func appleGracePeriodExpires(renewalClaims map[string]any) (time.Time, bool) {
	millis, ok := appleControllerInt64Claim(renewalClaims, "gracePeriodExpiresDate")
	if !ok || millis <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(millis).UTC(), true
}

// Keeps Pro through the App Store's billing grace period: the renewal's charge
// failed, and Apple keeps the customer entitled until gracePeriodExpiresDate
// while it retries. This is the Play grace hold's shape
// (playHoldGraceEntitlementInTx): a renewal row with no revenue, carrying the
// transaction's id, so the reconcile's end direction and a REFUND or REVOKE of
// the transaction retire it with the purchase, and a zero-byte Pro marker with
// its exact window. Nothing records the unpaid renewal as paid: no bytes, no
// revenue, no sales notice. When the charge goes through, its DID_RENEW credits
// the next period as usual. When Apple stops retrying, the reconcile ends the
// hold, and otherwise it runs out a day after the grace period, like any App
// Store window.
//
// held is false when the grace period has ended, adds nothing past the
// transaction's own expiry, or already holds. The caller refreshes the pro cache
// after the commit. The tx must be ReadCommitted, so the check after the lock
// sees a concurrent hold.
func appleHoldGraceEntitlementInTx(
	tx server.PgTx,
	ctx context.Context,
	transaction *validatedAppleTransaction,
	graceExpires time.Time,
	now time.Time,
) (held bool, returnErr error) {
	endTime := graceExpires.Add(SubscriptionGracePeriod)
	if !now.Before(endTime) || !transaction.expiresTime.Before(graceExpires) {
		return false, nil
	}
	if appleSandboxCreditRefused(transaction, transaction.networkId) {
		// a sandbox subscription's grace holds Pro only for an internal tester
		return false, nil
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("apple-grace-hold:%s:%s", transaction.networkId, transaction.transactionId),
	))
	if model.HasAppleGraceHoldInTx(tx, ctx, transaction.networkId, transaction.purchaseTime, endTime) {
		return false, nil
	}
	if err := model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
		NetworkId:          transaction.networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          transaction.purchaseTime,
		EndTime:            endTime,
		NetRevenue:         0,
		SubscriptionMarket: model.SubscriptionMarketApple,
		TransactionId:      transaction.transactionId,
	}); err != nil {
		return false, err
	}
	model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
		NetworkId:             transaction.networkId,
		StartTime:             transaction.purchaseTime,
		EndTime:               endTime,
		StartBalanceByteCount: 0,
		NetRevenue:            0,
		SubsidyNetRevenue:     0,
		BalanceByteCount:      0,
		Pro:                   true,
	})
	return true, nil
}

// appleTransactionCreditedBeforeLedgerInTx reports whether the notification
// handler from before the apple_subscription_transaction ledger already
// credited this transaction's paid window (model.HasPreLedgerAppleRenewalInTx),
// or may have credited it to an account it moved from since
// (appleMovedCreditUnknownInTx). Such a credit has no ledger row, so the ledger
// gate alone would credit the window again.
func appleTransactionCreditedBeforeLedgerInTx(
	tx server.PgTx,
	ctx context.Context,
	transaction *validatedAppleTransaction,
) bool {
	return model.HasPreLedgerAppleRenewalInTx(
		tx,
		ctx,
		transaction.networkId,
		transaction.expiresTime.Add(SubscriptionGracePeriod),
	) || appleMovedCreditUnknownInTx(tx, ctx, transaction)
}

// appleMovedCreditUnknownInTx reports whether a restore moved the transaction from
// one account to another (apple_subscription_move_controller.go) and it was bought
// before the ledger was kept. A credit of it is then on record only as a window of
// the account it moved from, and that window may have ended, so the account it is on
// now tells nothing. The restore gave that account what was left, or recorded for
// support that the credit is unknown; a credit here could be the second one for one
// payment. A renewal bought since the ledger began is credited as any other, and so
// is every transaction that never moved, however old.
func appleMovedCreditUnknownInTx(
	tx server.PgTx,
	ctx context.Context,
	transaction *validatedAppleTransaction,
) bool {
	if transaction.originalTransactionId == "" {
		return false
	}
	move := model.GetAppleSubscriptionMoveInTx(tx, ctx, transaction.originalTransactionId)
	if move == nil {
		return false
	}
	if transaction.movedFromNetworkId == nil && move.FromNetworkId != transaction.networkId {
		// a purchase of the same subscription that names this account itself
		return false
	}
	return !model.AppleLedgerKeptAtInTx(tx, ctx, transaction.purchaseTime)
}

func validateAppleTransaction(
	notification AppleNotificationDecodedPayload,
	allowedProductIds []string,
	requireEntitlementFields bool,
) (*validatedAppleTransaction, error) {
	return validateAppleTransactionAccount(notification, allowedProductIds, requireEntitlementFields, false)
}

// validateAppleTransactionAccount is validateAppleTransaction that, with
// allowUnboundAccountToken, accepts claims carrying no appAccountToken at all
// (bought in Apple's sheets or the App Store) as long as they name an
// originalTransactionId. The result is then marked unboundAccountToken with a
// zero networkId; the caller must resolve the network through the binding
// (validateAppleTransactionBound) or the binding rules
// (appleBindUnboundTransaction) before crediting anything. A token that is
// present but malformed is still invalid.
func validateAppleTransactionAccount(
	notification AppleNotificationDecodedPayload,
	allowedProductIds []string,
	requireEntitlementFields bool,
	allowUnboundAccountToken bool,
) (*validatedAppleTransaction, error) {
	transactionClaims := notification.TransactionInfo
	renewalClaims := notification.RenewalInfo

	accountToken, _ := appleControllerStringClaim(transactionClaims, "appAccountToken")
	if accountToken == "" {
		accountToken, _ = appleControllerStringClaim(renewalClaims, "appAccountToken")
	}
	originalTransactionId, _ := appleControllerStringClaim(transactionClaims, "originalTransactionId")
	if originalTransactionId == "" {
		originalTransactionId, _ = appleControllerStringClaim(renewalClaims, "originalTransactionId")
	}
	if len(originalTransactionId) > 128 {
		return nil, errors.New("invalid App Store original transaction ID")
	}
	// a family member's copy (inAppOwnershipType FAMILY_SHARED) is never the
	// account's own purchase: whatever token it carries would name the
	// organizer, so only the copy's own binding names its network
	// (apple_family_grant_controller.go)
	ownership, _ := appleControllerStringClaim(transactionClaims, "inAppOwnershipType")
	familyShared := ownership == "FAMILY_SHARED"
	var networkId server.Id
	unboundAccountToken := false
	if (accountToken == "" || familyShared) && allowUnboundAccountToken && originalTransactionId != "" {
		// no token at all, or a family member's copy: only a binding can name
		// the network
		unboundAccountToken = true
	} else {
		var err error
		networkId, err = server.ParseId(accountToken)
		if err != nil || networkId == (server.Id{}) {
			return nil, errAppleAccountTokenInvalid
		}
	}
	if renewalAccountToken, exists := appleControllerStringClaim(renewalClaims, "appAccountToken"); exists && renewalAccountToken != accountToken {
		return nil, errors.New("transaction and renewal account tokens do not match")
	}

	transactionId, _ := appleControllerStringClaim(transactionClaims, "transactionId")
	if transactionId == "" {
		transactionId, _ = appleControllerStringClaim(transactionClaims, "appTransactionId")
	}
	if transactionId == "" || len(transactionId) > 128 {
		return nil, errors.New("invalid App Store transaction ID")
	}

	productId, _ := appleControllerStringClaim(transactionClaims, "productId")
	if productId == "" {
		productId, _ = appleControllerStringClaim(renewalClaims, "autoRenewProductId")
	}
	if !appleProductAllowed(allowedProductIds, productId) {
		return nil, fmt.Errorf("App Store product %q is not allowed", productId)
	}

	validated := &validatedAppleTransaction{
		networkId:             networkId,
		transactionId:         transactionId,
		productId:             productId,
		originalTransactionId: originalTransactionId,
		unboundAccountToken:   unboundAccountToken,
	}
	validated.storefront, _ = appleControllerStringClaim(transactionClaims, "storefront")
	validated.offerType, _ = appleControllerInt64Claim(transactionClaims, "offerType")
	validated.offerIdentifier, _ = appleControllerStringClaim(transactionClaims, "offerIdentifier")
	validated.offerDiscountType, _ = appleControllerStringClaim(transactionClaims, "offerDiscountType")
	validated.transactionReason, _ = appleControllerStringClaim(transactionClaims, "transactionReason")
	validated.environment, _ = appleControllerStringClaim(transactionClaims, "environment")
	if revocationMillis, ok := appleControllerInt64Claim(transactionClaims, "revocationDate"); ok && 0 < revocationMillis {
		validated.revoked = true
	}
	if upgraded, _ := transactionClaims["isUpgraded"].(bool); upgraded {
		validated.upgraded = true
	}
	validated.familyShared = familyShared
	if !requireEntitlementFields {
		return validated, nil
	}

	purchaseMillis, purchaseExists := appleControllerInt64Claim(transactionClaims, "purchaseDate")
	expiresMillis, expiresExists := appleControllerInt64Claim(transactionClaims, "expiresDate")
	priceMilliunits, priceExists := appleControllerInt64Claim(transactionClaims, "price")
	// Apple sends the code in upper case; anything that is not three letters
	// names no currency
	currency, _ := appleControllerStringClaim(transactionClaims, "currency")
	currency = strings.ToUpper(currency)
	if len(currency) != 3 || strings.Trim(currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		currency = ""
	}
	if !purchaseExists || !expiresExists || !priceExists || priceMilliunits < 0 ||
		(currency == appleUsdCurrency && appleMaximumUsdPriceMilliunits < priceMilliunits) {
		return nil, errors.New("invalid App Store purchase dates or price")
	}
	// in UTC, as the timestamp columns these reach hold it
	validated.purchaseTime = time.UnixMilli(purchaseMillis).UTC()
	validated.expiresTime = time.UnixMilli(expiresMillis).UTC()
	if originalMillis, ok := appleControllerInt64Claim(transactionClaims, "originalPurchaseDate"); ok && 0 < originalMillis {
		validated.originalPurchaseTime = time.UnixMilli(originalMillis).UTC()
	}
	if !validated.expiresTime.After(validated.purchaseTime) ||
		validated.expiresTime.Sub(validated.purchaseTime) > appleMaximumSubscriptionDuration ||
		validated.purchaseTime.After(time.UnixMilli(notification.SignedDate).Add(appleTransactionPurchaseLead(validated))) {
		return nil, errors.New("implausible App Store subscription period")
	}
	validated.priceMilliunits = priceMilliunits
	validated.currency = currency

	switch {
	case priceMilliunits == 0:
		// Preserve trial and promotional entitlements while retaining a paid
		// balance marker, matching the prior App Store behavior.
		validated.netRevenue = model.UsdToNanoCents(0.01)
	case validated.currency == appleUsdCurrency:
		priceUsd := float64(priceMilliunits) / 1000
		priceNanoCents := model.UsdToNanoCents(priceUsd)
		validated.netRevenue = model.NanoCents(float64(priceNanoCents) * (1 - appleTransactionFeeFraction))
	default:
		// A price in another currency, or with no currency, is not USD, and the
		// server has no reliable rate to convert it. Record the same paid marker
		// as a trial: the balance stays paid with its grant and entitlement
		// unchanged, and revenue accounting counts nothing rather than the
		// foreign figure as USD. The ledger keeps the price and currency.
		validated.netRevenue = model.UsdToNanoCents(0.01)
	}
	if validated.netRevenue <= 0 {
		return nil, errors.New("invalid App Store net revenue")
	}
	return validated, nil
}

func appleControllerStringClaim(claims map[string]any, key string) (string, bool) {
	if claims == nil {
		return "", false
	}
	value, exists := claims[key]
	if !exists {
		return "", false
	}
	stringValue, ok := value.(string)
	return stringValue, ok
}

func appleControllerInt64Claim(claims map[string]any, key string) (int64, bool) {
	if claims == nil {
		return 0, false
	}
	value, exists := claims[key]
	if !exists {
		return 0, false
	}
	switch value := value.(type) {
	case float64:
		if value != float64(int64(value)) {
			return 0, false
		}
		return int64(value), true
	case json.Number:
		intValue, err := value.Int64()
		return intValue, err == nil
	default:
		return 0, false
	}
}
