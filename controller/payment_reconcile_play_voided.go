package controller

// The Google Play refund leg of the payment reconciliation: orders Play
// voided (a refund, a chargeback, a revocation) end the window they paid for
// (owner, 2026-12-09: "Fix our reconciliation to remove subs that have been
// refunded").
//
// A Play refund that also revokes the purchase reaches the server as
// SUBSCRIPTION_REVOKED, and Play then reports the purchase EXPIRED, which the
// renewal leg ends too. A refund without the revocation, a chargeback, or an
// order Google refunded on its own leaves the purchase ACTIVE (or CANCELED
// with paid time left) until its next renewal: nothing ended it, the network
// stayed Pro for the whole window, and its revenue kept counting. Play names
// such orders only in its Voided Purchases API (and the voided purchase
// notification, playWebhook).
//
// decision table (a voided order, with Play's current state of its purchase):
//
//	order paid for a Team's period (team_store.go)          -> end what it gave
//	    and record the order voided, and no store call; ended already, nothing
//	order paid for a compute tier's month (compute_store_play.go) -> its lot
//	    reversed and its Pro ended once the run has released its lock, since
//	    the ledger takes connections of its own, and no store call; reversed
//	    already, nothing
//	order already recorded voided                          -> nothing, and no
//	    store call
//	purchase bought a supporter window that is open now, and the voided order
//	    is the one that paid for it (the latest successful order of the line
//	    item with the latest expiry), or Play reports the purchase over or
//	    gone                                               -> end that
//	    purchase's windows on each network that holds them, and record the
//	    order voided, in one transaction (model.EndVoidedPlayPurchaseInConn)
//	a data plan purchase with a data window open now, the voided order
//	    paying for it by the same rule                     -> end that
//	    purchase's open data windows on each network that holds them, and
//	    record the order voided, in one transaction
//	    (model.EndVoidedPlayDataPlanInConn; owner, 2026-12-10: "End it now")
//	the voided order is an earlier one, and a later order paid for the open
//	    window                                             -> record it only:
//	    the window a later payment paid for is kept
//	the purchase's windows are all over                    -> record it only
//	no window of ours                                      -> record it only:
//	    the gate never credits the voided order's window
//
// The record (a refunded event of store google, evidence the order id) is the
// credit gate's: Play can keep a refunded purchase active, and a window ended
// early is no longer in the purchase's credit history, so the gate
// (playCreditWindowInTx) refuses a window whose paying order was voided.
// Otherwise the next poll or run credited it afresh. Before 2026-12-10 a data
// plan's voided order was only recorded, so its data window ran to its end.
//
// Every pass lists the orders voided within RefundLookback (Play keeps 30
// days), like the Stripe refund leg, so the leg never holds the store's
// watermark; a pass the budget cuts short leaves a checkpoint the next run
// continues from.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/urnetwork/glog"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// How far back Play's Voided Purchases API lists: 30 days, less an hour so a
// start at the edge is never refused. A fact of the API.
const playVoidedPurchasesMaxLookback = 30*24*time.Hour - time.Hour

// A voided purchase as purchases.voidedpurchases.list returns it. The times
// are milliseconds since the epoch, as strings.
type playVoidedPurchase struct {
	PurchaseToken    string `json:"purchaseToken"`
	OrderId          string `json:"orderId"`
	VoidedTimeMillis string `json:"voidedTimeMillis"`
	// 0 the user, 1 the developer, 2 Google
	VoidedSource int `json:"voidedSource"`
	// 0 other, 1 remorse, 2 not received, 3 defective, 4 accidental purchase,
	// 5 fraud, 6 friendly fraud, 7 chargeback
	VoidedReason int `json:"voidedReason"`
}

type playVoidedPurchaseList struct {
	VoidedPurchases []*playVoidedPurchase `json:"voidedPurchases"`
	TokenPagination *struct {
		NextPageToken string `json:"nextPageToken"`
	} `json:"tokenPagination"`
}

// The orders that paid for the purchase's window ending at maxExpiryTime: the
// latest successful order of each line item with that expiry, or, when none
// names one, the purchase's latest order.
func playPaidOrderIds(sub *PlaySubscription, maxExpiryTime time.Time) []string {
	orderIds := []string{}
	for _, item := range sub.LineItems {
		if item == nil || item.LatestSuccessfulOrderId == "" {
			continue
		}
		if expiryTime, err := item.ParseExpiryTime(); err == nil && expiryTime.Equal(maxExpiryTime) {
			orderIds = append(orderIds, item.LatestSuccessfulOrderId)
		}
	}
	if len(orderIds) == 0 && sub.LatestOrderId != "" {
		orderIds = append(orderIds, sub.LatestOrderId)
	}
	return orderIds
}

// What the voided-order decision did (playHandleVoidedOrderInConn).
type playVoidOutcome struct {
	// the networks whose window the order paid for was ended
	endedNetworkIds []server.Id
	// why nothing ended, when nothing did; "" when something ended
	reason string
	// the dispositions a dry run would write
	wouldEndNetworkIds []server.Id
	// the purchase is a data plan: its windows are data, never Pro
	dataPlan bool
}

// The details of a voided order's record.
func playVoidDetails(purchaseToken string, voidedSource int, voidedReason int, leg string) map[string]any {
	return map[string]any{
		"leg":            leg,
		"purchase_token": purchaseToken,
		"voided_source":  voidedSource,
		"voided_reason":  voidedReason,
	}
}

// Applies the decision table (the file header) to one voided order, its
// purchase read from Play now, never from the voided record: the webhook's
// voided purchase notification and the reconcile leg both come here.
// readPurchase reads the purchase (the leg spends and retries it; nil sub and
// nil error mean the purchase is gone, 410). A dry run writes nothing and
// says what it would end. An error leaves the order unrecorded, so the next
// delivery or pass decides it again.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func playHandleVoidedOrderInConn(connOwner server.PgConn,
	clientSession *session.ClientSession,
	purchaseToken string,
	orderId string,
	details map[string]any,
	readPurchase func() (*PlaySubscription, error),
	now time.Time,
	dryRun bool,
) (*playVoidOutcome, error) {
	ctx := clientSession.Ctx
	outcome := &playVoidOutcome{}
	recordOnly := func(reason string) (*playVoidOutcome, error) {
		outcome.reason = reason
		details["reason"] = reason
		details["ended"] = false
		if dryRun {
			return outcome, nil
		}
		if _, err := model.AddPaymentReconciliationEventOnceInConn(connOwner, ctx, &model.PaymentReconciliationEvent{
			RunId:    server.NewId(),
			Store:    model.SubscriptionMarketGoogle,
			Action:   model.PaymentReconcileActionRefunded,
			Evidence: orderId,
			Details:  details,
		}); err != nil {
			return nil, err
		}
		return outcome, nil
	}

	networkIds, open := model.GetPlayPurchaseTokenNetworkIdsInConn(connOwner, ctx, purchaseToken, now)
	dataPlan := false
	if len(networkIds) == 0 {
		// a data plan writes no renewal row: its windows are data balances
		networkIds, open = model.GetPlayDataPlanNetworkIdsInConn(connOwner, ctx, purchaseToken, now)
		dataPlan = 0 < len(networkIds)
	}
	if dataPlan {
		details["data_plan"] = true
		outcome.dataPlan = true
	}
	if !dataPlan {
		networkIds = model.PlayPurchaseHolderNetworkIdsInConn(connOwner, ctx, purchaseToken, networkIds)
	}
	if len(networkIds) == 0 {
		// never credited here: the record keeps the gate from crediting the
		// voided order's window later. Not refund_unmatched, which names a
		// Stripe refund to the payment monitor.
		return recordOnly("not_credited")
	}
	if !open {
		return recordOnly("window_over")
	}

	sub, err := readPurchase()
	if err != nil {
		return nil, err
	}
	paidByOrder := false
	if sub == nil {
		// gone from the store
		details["subscription_state"] = "GONE"
		paidByOrder = true
	} else if 0 < len(sub.LineItems) {
		maxExpiryTime := sub.LineItems[0].RequireExpiryTime()
		for _, item := range sub.LineItems[1:] {
			if maxExpiryTime.Before(item.RequireExpiryTime()) {
				maxExpiryTime = item.RequireExpiryTime()
			}
		}
		details["subscription_state"] = sub.SubscriptionState
		details["expiry_time"] = maxExpiryTime.UTC().Format(time.RFC3339)
		switch sub.SubscriptionState {
		case "SUBSCRIPTION_STATE_EXPIRED", "SUBSCRIPTION_STATE_PENDING_PURCHASE_CANCELED":
			paidByOrder = true
		default:
			for _, paidOrderId := range playPaidOrderIds(sub, maxExpiryTime) {
				if paidOrderId == orderId {
					paidByOrder = true
				}
			}
			if !paidByOrder && sub.SubscriptionState == "SUBSCRIPTION_STATE_CANCELED" && !maxExpiryTime.After(now) {
				paidByOrder = true
			}
		}
	}
	if !paidByOrder {
		return recordOnly("earlier_order")
	}

	// a UR Pro purchase ends its supporter windows and the Pro they granted, a
	// data plan its data windows
	endVoided := model.EndVoidedPlayPurchaseInConn
	if dataPlan {
		endVoided = model.EndVoidedPlayDataPlanInConn
	}
	details["ended"] = true
	for _, networkId := range networkIds {
		if dryRun {
			outcome.wouldEndNetworkIds = append(outcome.wouldEndNetworkIds, networkId)
			continue
		}
		ended, err := endVoided(connOwner, ctx, networkId, purchaseToken, &model.PaymentReconciliationEvent{
			RunId:     server.NewId(),
			Store:     model.SubscriptionMarketGoogle,
			NetworkId: &networkId,
			Action:    model.PaymentReconcileActionRefunded,
			Evidence:  orderId,
			Details:   details,
		}, now)
		if errors.Is(err, model.ErrPaymentNetworkNotFound) {
			// deleted since the read: nothing of it is left to end
			continue
		}
		if err != nil {
			return nil, err
		}
		if ended {
			outcome.endedNetworkIds = append(outcome.endedNetworkIds, networkId)
		}
	}
	if len(outcome.endedNetworkIds) == 0 && len(outcome.wouldEndNetworkIds) == 0 {
		outcome.reason = "nothing_open"
	}
	return outcome, nil
}

// The Play refund leg's checkpoint, written while a pass is in progress: a run
// left it before it listed everything voided since PassSince.
type playVoidedCheckpoint struct {
	// the voided purchases of the pass were voided at or after it
	PassSince *time.Time `json:"pass_since,omitempty"`
	// when the pass in progress began
	PassStart *time.Time `json:"pass_start,omitempty"`
	// the page the pass continues at; "" for its first
	PageToken string `json:"page_token,omitempty"`
	// the run's voided purchases examined, for the operator
	Examined int `json:"examined"`
	// the run completed a pass
	Complete bool `json:"complete,omitempty"`
}

// reconcilePlayVoided is the Play refund leg (see the file header).
func (self *paymentReconcileRun) reconcilePlayVoided(packageName string) {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketGoogle
	settings := self.runSettings()
	earliest := self.now.Add(-playVoidedPurchasesMaxLookback)

	passSince := self.now.Add(-max(settings.RefundLookback, 0))
	passStart := self.now
	pageToken := ""
	checkpoint := &playVoidedCheckpoint{}
	resumed := self.readCheckpoint(store, paymentReconcileLegRefunds, checkpoint) &&
		checkpoint.PassSince != nil && checkpoint.PassStart != nil
	if resumed {
		// a pass a run left: the same window, at the page it reached
		passSince = *checkpoint.PassSince
		passStart = *checkpoint.PassStart
		pageToken = checkpoint.PageToken
	}
	if passSince.Before(earliest) {
		// Play lists no further back
		passSince = earliest
	}
	examinedBefore := self.storeResult(store).Examined
	complete := false
	restart := false

	func() {
		for {
			if !self.spend(store) {
				return
			}
			query := url.Values{
				"startTime":  []string{strconv.FormatInt(passSince.UnixMilli(), 10)},
				"type":       []string{"1"},
				"maxResults": []string{"1000"},
			}
			if pageToken != "" {
				query.Set("token", pageToken)
			}
			listUrl := fmt.Sprintf(
				"%s/androidpublisher/v3/applications/%s/purchases/voidedpurchases?%s",
				playPublisherApiBaseUrl,
				packageName,
				query.Encode(),
			)
			// a transient failure is sent once more (payment_reconcile_retry.go)
			page, err := paymentReconcileStoreCall(self, store, func() (*playVoidedPurchaseList, error) {
				return playApiGet(ctx, listUrl, server.ResponseJsonObject[*playVoidedPurchaseList])
			})
			if err != nil {
				self.record(
					store,
					model.PaymentReconcileActionError,
					nil,
					"",
					map[string]any{"error": fmt.Sprintf("list voided purchases: %s", err), "leg": paymentReconcileLegRefunds},
				)
				var statusErr *server.HttpStatusError
				if pageToken != "" && errors.As(err, &statusErr) &&
					400 <= statusErr.StatusCode && statusErr.StatusCode < 500 &&
					statusErr.StatusCode != http.StatusTooManyRequests {
					// a page token Play no longer takes: the next run begins the
					// pass again
					restart = true
				}
				return
			}
			for _, voided := range page.VoidedPurchases {
				if voided == nil || voided.PurchaseToken == "" || voided.OrderId == "" {
					continue
				}
				if !self.isolatePurchase(store, nil, voided.OrderId, func() bool {
					return self.reconcilePlayVoidedOrder(packageName, voided)
				}) {
					return
				}
			}
			if page.TokenPagination == nil || page.TokenPagination.NextPageToken == "" {
				complete = true
				return
			}
			pageToken = page.TokenPagination.NextPageToken
		}
	}()

	next := &playVoidedCheckpoint{
		Examined: self.storeResult(store).Examined - examinedBefore,
		Complete: complete,
	}
	if !complete && !restart {
		// a page cut short is read again from its start: the orders it
		// handled are recorded and cost no store call
		next.PassSince = &passSince
		next.PassStart = &passStart
		next.PageToken = pageToken
	}
	// a run that begins and completes its pass leaves nothing to continue,
	// and a checkpoint that says so is already the latest
	if resumed || next.PassStart != nil {
		self.writeCheckpoint(store, paymentReconcileLegRefunds, next)
	}
	self.publishPagedLeg(store, paymentReconcileLegRefunds, passStart, -1)
}

// reconcilePlayVoidedOrder examines one voided order (the decision table
// above). false when the budget ran out before anything was acted on.
func (self *paymentReconcileRun) reconcilePlayVoidedOrder(packageName string, voided *playVoidedPurchase) bool {
	ctx := self.clientSession.Ctx
	store := model.SubscriptionMarketGoogle
	self.examine(store)
	if paymentReconcilePurchaseFault != nil {
		paymentReconcilePurchaseFault(store, voided.OrderId)
	}
	// before the record is asked: a Team's payment credited while its void was
	// put on file still ends
	if teamNetworkId := model.LiveTeamStorePaymentNetworkIdInConn(self.connOwner, ctx, store, voided.OrderId, self.now); teamNetworkId != nil {
		self.reconcilePlayVoidedTeamOrder(*teamNetworkId, voided.OrderId)
		return true
	}
	// a compute tier's order, which its lot names and Pro's record does not
	if self.reconcilePlayVoidedComputeOrder(voided.OrderId) {
		return true
	}
	if model.PlayOrderVoidedInConn(self.connOwner, ctx, voided.OrderId) {
		return true
	}
	details := playVoidDetails(voided.PurchaseToken, voided.VoidedSource, voided.VoidedReason, paymentReconcileLegRefunds)
	if voidedMillis, err := strconv.ParseInt(voided.VoidedTimeMillis, 10, 64); err == nil {
		details["voided_time"] = time.UnixMilli(voidedMillis).UTC().Format(time.RFC3339)
	}
	budgetSpent := false
	outcome, err := playHandleVoidedOrderInConn(
		self.connOwner,
		self.clientSession,
		voided.PurchaseToken,
		voided.OrderId,
		details,
		func() (*PlaySubscription, error) {
			if !self.spend(store) {
				budgetSpent = true
				return nil, errPlayVoidedBudgetSpent
			}
			// a transient failure is sent once more (payment_reconcile_retry.go)
			sub, err := paymentReconcileStoreCall(self, store, func() (*PlaySubscription, error) {
				return playGetSubscription(ctx, packageName, voided.PurchaseToken)
			})
			var statusErr *server.HttpStatusError
			if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusGone {
				return nil, nil
			}
			return sub, err
		},
		self.now,
		self.dryRun,
	)
	if budgetSpent {
		return false
	}
	if err != nil {
		self.record(
			store,
			model.PaymentReconcileActionError,
			nil,
			voided.OrderId,
			map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds},
		)
		return true
	}
	for _, networkId := range outcome.endedNetworkIds {
		self.record(store, model.PaymentReconcileActionEnded, &networkId, voided.OrderId, details)
	}
	for _, networkId := range outcome.wouldEndNetworkIds {
		self.record(store, model.PaymentReconcileActionWouldEnd, &networkId, voided.OrderId, details)
	}
	return true
}

// Ends the Team period a voided order paid for, whose own notice was lost.
func (self *paymentReconcileRun) reconcilePlayVoidedTeamOrder(networkId server.Id, orderId string) {
	store := model.SubscriptionMarketGoogle
	details := map[string]any{"leg": paymentReconcileLegRefunds, "team": true}
	if self.dryRun {
		self.record(store, model.PaymentReconcileActionWouldEnd, &networkId, orderId, details)
		return
	}
	ended, err := teamStoreRefundInConn(self.connOwner, self.clientSession.Ctx, store, orderId, &networkId, "voided", self.now)
	if err != nil {
		self.record(store, model.PaymentReconcileActionError, &networkId, orderId, map[string]any{"error": err.Error(), "leg": paymentReconcileLegRefunds})
	} else if ended {
		self.record(store, model.PaymentReconcileActionEnded, &networkId, orderId, details)
	}
}

// The purchase read of a voided order found the leg's budget spent: nothing
// of the order was acted on.
var errPlayVoidedBudgetSpent = errors.New("the leg's store call budget is spent")

// Ends what a voided order paid for, from Play's voided purchase notification
// (playWebhook): the reconcile leg's decision, at once. Always answers: an
// error is the delivery's, so Pub/Sub redelivers.
func playHandleVoidedPurchaseNotification(
	clientSession *session.ClientSession,
	packageName string,
	notification *PlayVoidedPurchaseNotification,
) (*PlayWebhookResult, error) {
	if notification.PurchaseToken == "" || notification.OrderId == "" {
		return &PlayWebhookResult{}, nil
	}
	ctx := clientSession.Ctx
	details := playVoidDetails(notification.PurchaseToken, -1, -1, "webhook")
	delete(details, "voided_source")
	delete(details, "voided_reason")
	details["product_type"] = notification.ProductType
	details["refund_type"] = notification.RefundType
	if notification.RefundType == playVoidedRefundTypeQuantityPartial {
		// a partial refund of a multi-quantity one-time product: what was
		// kept stays paid for
		return &PlayWebhookResult{}, nil
	}
	if model.PlayOrderVoidedInConn(nil, ctx, notification.OrderId) {
		return &PlayWebhookResult{}, nil
	}
	outcome, err := playHandleVoidedOrderInConn(
		nil,
		clientSession,
		notification.PurchaseToken,
		notification.OrderId,
		details,
		func() (*PlaySubscription, error) {
			sub, err := playGetSubscription(ctx, packageName, notification.PurchaseToken)
			var statusErr *server.HttpStatusError
			if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusGone {
				return nil, nil
			}
			return sub, err
		},
		server.NowUtc(),
		false,
	)
	if err != nil {
		return nil, err
	}
	if !outcome.dataPlan {
		for _, networkId := range outcome.endedNetworkIds {
			// the onboarding refund outcome; a data plan was never an
			// onboarding purchase
			RecordRefund(ctx, networkId, model.OnboardingStorePlay, 0)
		}
	}
	glog.Infof("[sub]play voided purchase notification: ended %d network(s) (%s)\n", len(outcome.endedNetworkIds), outcome.reason)
	return &PlayWebhookResult{}, nil
}

// Acts on a voided order of a compute tier's month, by its lot. handled is false for an order that no lot was credited
// for.
func (self *paymentReconcileRun) reconcilePlayVoidedComputeOrder(orderId string) (handled bool) {
	store := model.SubscriptionMarketGoogle
	networkId, reversed := computeStoreLotInConn(self.connOwner, self.clientSession.Ctx, sidecarmodel.ComputeMarketGooglePlay, orderId)
	if networkId == nil {
		return false
	}
	if reversed {
		return true
	}
	if self.dryRun {
		self.record(store, model.PaymentReconcileActionWouldEnd, networkId, orderId, playVoidedComputeDetails())
		return true
	}
	self.playCompute = append(self.playCompute, &playVoidedComputeOrder{orderId: orderId, networkId: networkId})
	return true
}

func playVoidedComputeDetails() map[string]any {
	return map[string]any{"leg": paymentReconcileLegRefunds, "product_family": "compute"}
}

// A voided order of a compute tier whose lot stood during the run.
type playVoidedComputeOrder struct {
	orderId   string
	networkId *server.Id
}

// Ends what the voided compute orders a run found had given, after it released its lock, by the path their own notices
// take. One that fails, or panics, leaves the others to go on, and the store lists it again at the next run.
func playVoidedComputeSettle(ctx context.Context, runId server.Id, orders []*playVoidedComputeOrder) {
	for _, order := range orders {
		handled := false
		var err error
		server.HandleError(func() {
			handled, err = computePlayStoreProcess().Rtdn(ctx, &PlayRtdnMessage{
				VoidedPurchaseNotification: &PlayVoidedPurchaseNotification{OrderId: order.orderId},
			})
		}, func(panicked error) {
			err = panicked
		})
		if err == nil && !handled {
			err = errors.New("the compute ledger takes no store refund now")
		}
		event := &model.PaymentReconciliationEvent{
			RunId: runId, Store: model.SubscriptionMarketGoogle, NetworkId: order.networkId, Action: model.PaymentReconcileActionEnded,
			Evidence: order.orderId, Details: playVoidedComputeDetails(),
		}
		if err != nil {
			// the evidence names a customer's purchase, so it goes to the audit row and never to the log
			glog.Errorf("[reconcile]google: a voided compute order the run found was not settled: %s\n", err)
			event.Action = model.PaymentReconcileActionError
			event.Details["error"] = err.Error()
		}
		if err := model.AddPaymentReconciliationEvent(ctx, event); err != nil {
			glog.Errorf("[reconcile]google: could not record a voided compute order's %s event: %s\n", event.Action, err)
		}
	}
}
