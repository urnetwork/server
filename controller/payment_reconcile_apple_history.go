package controller

// The App Store's notification history leg of the hourly payment
// reconciliation (payment_reconcile_controller.go).
//
// The App Store's other leg is driven by our own records: it asks the App
// Store about each network's latest App Store renewal. A sale whose first
// notification our webhook refused never gets a renewal row, so that leg
// never asks about it, and it credits only the period the store calls current,
// so a refused renewal whose period has since ended is never seen either. On
// Main both happened: a yearly subscription bought 2026-09-22 in a currency the
// price bound read as dollars was refused and never credited, and the legacy
// monthly products' August and September 2026 renewals were refused and never
// back-filled. The App Store itself lists every notification it sent (Get
// Notification History, 180 days), so this leg reads that list:
//
//   - a paid or trial transaction still in its period, not in the
//     apple_subscription_transaction ledger: credited through the ledger gate
//     (appleReconcileCreditTransactionInConn), exactly as the webhook would;
//   - one whose token names a deleted network, or no network: recorded once as
//     credit_unfulfillable (destination_deleted, destination_unresolved), as
//     the other paths do, for support. A deleted network's period that an App
//     Store renewal of that network covered was delivered before the network
//     was deleted, and is left alone: on Main the first pass handed support
//     such months, credited to their networks before the networks were
//     deleted, as payments no network was credited for;
//   - one whose period has already ended and that no App Store renewal of its
//     network covers: recorded once as credit_unfulfillable, reason
//     period_ended. Crediting an ended window gives the customer nothing; a
//     person makes it good;
//   - a Family Sharing copy (not a payment), a revoked transaction and one
//     already in the ledger: nothing.
//
// A notification is left to the webhook for a grace after the App Store
// signed it (PaymentReconcileSettings.AppleHistoryCreditGrace), so the leg
// acts only on sales the webhook had its chance at.
//
// Each pass reads from where the last complete pass ended, less an overlap,
// to now (the first pass reads PaymentReconcileSettings.AppleHistoryFirstLookback
// back), one store API call per page. A pass the budget cuts short is read
// again from the same start by the next run: every action above is
// idempotent. The leg's errors don't hold the store's watermark, which
// belongs to the renewal leg.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// How long the App Store keeps notification history: a fact of its API, which
// refuses an older start.
const appleNotificationHistoryRetention = 180 * 24 * time.Hour

// The notification types whose transaction is the subscription's current
// one: a purchase, a renewal, a redeemed offer, an upgrade, or a change of
// the renewal setting that carries the transaction it applies to. Refunds,
// revocations and expiries have their own paths.
var appleHistoryTransactionTypes = map[string]bool{
	"SUBSCRIBED":                true,
	"DID_RENEW":                 true,
	"OFFER_REDEEMED":            true,
	"DID_CHANGE_RENEWAL_PREF":   true,
	"DID_CHANGE_RENEWAL_STATUS": true,
}

// The reason a credit_unfulfillable records for a sale whose period ended
// before anything credited it.
const appleHistoryPeriodEndedReason = "period_ended"

// The leg's checkpoint.
type appleHistoryCheckpoint struct {
	// the end of the last complete pass; nil before the first
	ThroughTime *time.Time `json:"through_time,omitempty"`
	// the transactions the last pass examined, for the operator
	Examined int `json:"examined"`
}

// One page of Get Notification History.
type appleNotificationHistoryResponse struct {
	NotificationHistory []*struct {
		SignedPayload string `json:"signedPayload"`
	} `json:"notificationHistory"`
	HasMore         bool   `json:"hasMore"`
	PaginationToken string `json:"paginationToken"`
}

// Reads one page of the notifications the App Store sent between start and
// end, over TLS with our client credentials.
func appleGetNotificationHistory(
	ctx context.Context,
	baseUrl string,
	start time.Time,
	end time.Time,
	paginationToken string,
) (*appleNotificationHistoryResponse, error) {
	historyUrl := fmt.Sprintf("%s/inApps/v1/notifications/history", baseUrl)
	if paginationToken != "" {
		historyUrl += "?paginationToken=" + url.QueryEscape(paginationToken)
	}
	return server.HttpPostRequireStatusOk[*appleNotificationHistoryResponse](
		ctx,
		historyUrl,
		map[string]any{
			"startDate": start.UnixMilli(),
			"endDate":   end.UnixMilli(),
		},
		func(header http.Header) {
			appleServerApiAuthHeaderFunc(ctx, header)
		},
		server.ResponseJsonObject[*appleNotificationHistoryResponse],
	)
}

// reconcileAppleHistory is the leg's pass (the file header). Its store API
// calls are its pages.
func (self *paymentReconcileRun) reconcileAppleHistory(creds *appleServerApiCredentials) {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple
	settings := self.runSettings()

	end := self.now
	start := end.Add(-settings.AppleHistoryFirstLookback)
	checkpoint := &appleHistoryCheckpoint{}
	if self.readCheckpoint(store, paymentReconcileLegHistory, checkpoint) && checkpoint.ThroughTime != nil {
		start = checkpoint.ThroughTime.Add(-settings.AppleHistoryOverlap)
	}
	// the App Store refuses a start older than it keeps; an hour inside it
	// leaves room for the clocks
	if oldest := end.Add(-appleNotificationHistoryRetention).Add(time.Hour); start.Before(oldest) {
		start = oldest
	}
	if !start.Before(end) {
		start = end.Add(-settings.AppleHistoryOverlap)
	}

	seenTransactionIds := map[string]bool{}
	paginationToken := ""
	complete := false
	for {
		if !self.spend(store) {
			break
		}
		// a transient failure is sent once more (payment_reconcile_retry.go)
		page, err := paymentReconcileStoreCall(self, store, func() (*appleNotificationHistoryResponse, error) {
			return appleGetNotificationHistory(ctx, appleAppStoreServerApiBaseUrl, start, end, paginationToken)
		})
		if err == nil && page == nil {
			// a JSON null: no page to read, and nothing to conclude from it
			err = errors.New("the App Store answered the notification history with no page")
		}
		if err != nil {
			self.record(
				store,
				model.PaymentReconcileActionError,
				nil,
				"",
				map[string]any{"error": err.Error(), "leg": paymentReconcileLegHistory},
			)
			break
		}
		for _, item := range page.NotificationHistory {
			if item == nil || item.SignedPayload == "" {
				continue
			}
			self.reconcileAppleHistoryNotification(creds, item.SignedPayload, seenTransactionIds)
		}
		if !page.HasMore || page.PaginationToken == "" {
			complete = true
			break
		}
		paginationToken = page.PaginationToken
	}

	detail := self.storeDetail(store)
	detail["history_examined"] = len(seenTransactionIds)
	if complete {
		self.writeCheckpoint(store, paymentReconcileLegHistory, &appleHistoryCheckpoint{
			ThroughTime: &end,
			Examined:    len(seenTransactionIds),
		})
	}
}

// reconcileAppleHistoryNotification acts on one notification's transaction
// (the file header), once per transaction in a pass. A panic is the
// transaction's error, not the leg's (isolatePurchase).
func (self *paymentReconcileRun) reconcileAppleHistoryNotification(
	creds *appleServerApiCredentials,
	signedPayload string,
	seenTransactionIds map[string]bool,
) {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketApple

	payload, err := appleDecodeJwsPayload(signedPayload)
	if err != nil {
		self.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{"error": err.Error(), "leg": paymentReconcileLegHistory})
		return
	}
	notificationType, _ := appleControllerStringClaim(payload, "notificationType")
	if !appleHistoryTransactionTypes[notificationType] {
		return
	}
	// a notification still within the grace is the webhook's; a later pass
	// reads it again
	if signedMillis, ok := appleControllerInt64Claim(payload, "signedDate"); ok &&
		self.now.Sub(time.UnixMilli(signedMillis)) < self.runSettings().AppleHistoryCreditGrace {
		return
	}
	data, _ := payload["data"].(map[string]any)
	signedTransactionInfo, _ := appleControllerStringClaim(data, "signedTransactionInfo")
	if signedTransactionInfo == "" {
		return
	}
	claims, err := appleDecodeJwsPayload(signedTransactionInfo)
	if err != nil {
		self.record(store, model.PaymentReconcileActionError, nil, "", map[string]any{"error": err.Error(), "leg": paymentReconcileLegHistory})
		return
	}
	transactionId, _ := appleControllerStringClaim(claims, "transactionId")
	if transactionId == "" || seenTransactionIds[transactionId] {
		return
	}
	seenTransactionIds[transactionId] = true
	// a Family Sharing member's copy is not a payment, and a revoked
	// transaction's refund path ends it
	if ownership, _ := appleControllerStringClaim(claims, "inAppOwnershipType"); ownership == "FAMILY_SHARED" {
		return
	}
	if _, revoked := appleControllerInt64Claim(claims, "revocationDate"); revoked {
		return
	}

	self.isolatePurchase(store, nil, transactionId, func() bool {
		if _, credited := model.GetAppleTransactionNetworkIdInConn(self.connOwner, ctx, transactionId); credited {
			return true
		}
		details := map[string]any{"notification_type": notificationType}
		for _, key := range []string{"originalTransactionId", "productId", "currency", "storefront"} {
			if value, ok := appleControllerStringClaim(claims, key); ok {
				details[key] = value
			}
		}
		if price, ok := appleControllerInt64Claim(claims, "price"); ok {
			details["price_milliunits"] = price
		}
		expiresMillis, _ := appleControllerInt64Claim(claims, "expiresDate")
		purchaseMillis, _ := appleControllerInt64Claim(claims, "purchaseDate")
		expiresTime := time.UnixMilli(expiresMillis).UTC()
		purchaseTime := time.UnixMilli(purchaseMillis).UTC()
		details["purchase_date"] = purchaseTime.Format(time.RFC3339)
		details["expires_date"] = expiresTime.Format(time.RFC3339)

		// the gate's own read first: who the token names, and whether the
		// ledger or the handler before it already credited the window
		wouldCredit, networkId, err := appleReconcileCreditTransactionInConn(self.connOwner, ctx, claims, creds.ProductIds, true)
		covered := func() bool {
			return model.HasAppleRenewalCoveringInConn(
				self.connOwner,
				ctx,
				networkId,
				purchaseTime,
				expiresTime,
				self.runSettings().AppleHistoryCoverStartSlack,
				self.runSettings().AppleHistoryCoverEndSlack,
			)
		}
		switch {
		case errors.Is(err, errAppleAccountNetworkMissing) && networkId != (server.Id{}) && covered():
			// a renewal of the deleted network covered the period: delivered
			// before the network was deleted
		case errors.Is(err, errAppleAccountNetworkMissing):
			details["reason"] = "destination_deleted"
			self.recordCreditUnfulfillableOnce(store, &networkId, transactionId, details)
		case errors.Is(err, errAppleAccountTokenInvalid):
			details["reason"] = "destination_unresolved"
			self.recordCreditUnfulfillableOnce(store, nil, transactionId, details)
		case err != nil:
			// a product this server doesn't sell, or claims that don't
			// validate: recorded once per transaction, so a refusal that hides
			// sales (a bad bound) shows without an error every run
			details["error"] = err.Error()
			details["leg"] = paymentReconcileLegHistory
			self.recordOnce(store, model.PaymentReconcileActionError, nil, transactionId, details)
		case !wouldCredit:
			// the ledger gate, or the handler before it, credited its window
		case covered():
			// a renewal of the network already covers the period, whatever
			// wrote it: never a second credit
		case !expiresTime.After(self.now):
			// an ended period is never credited here: crediting it would give
			// the customer nothing. A person makes it good
			details["reason"] = appleHistoryPeriodEndedReason
			self.recordCreditUnfulfillableOnce(store, &networkId, transactionId, details)
		default:
			credited, networkId, err := appleReconcileCreditTransactionInConn(self.connOwner, ctx, claims, creds.ProductIds, self.dryRun)
			if err != nil {
				details["error"] = err.Error()
				details["leg"] = paymentReconcileLegHistory
				self.record(store, model.PaymentReconcileActionError, &networkId, transactionId, details)
			} else if credited {
				details["leg"] = paymentReconcileLegHistory
				self.record(store, self.creditAction(), &networkId, transactionId, details)
			}
		}
		return true
	})
}
