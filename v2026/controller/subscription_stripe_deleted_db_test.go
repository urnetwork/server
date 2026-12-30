package controller

// Root-cause tests of customer.subscription.deleted for a subscription that
// paid nothing (subscription_stripe_deleted.go). The webhook ended no window:
// it left a canceled trial's window to the hourly reconcile, whose
// open-renewal check had run out of calls, so 23 trials canceled through the
// API on 2026-12-05 kept Pro to their trial's end plus a day. These drive the
// real webhook entry point (StripeWebhook) against a fake Stripe API. Needs
// the test database and redis (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Credits the window a trial's $0 invoice writes: the trial, and the free
// period's day after it (subscription_stripe_grace.go).
func stripeDeletedTestCreditTrial(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	invoiceId string,
	trialStart time.Time,
	trialEnd time.Time,
) {
	credited, err := stripeCreditInvoicePaidInConn(nil, ctx, &stripeInvoiceCredit{
		networkId:   networkId,
		startTime:   trialStart,
		paidEndTime: trialEnd,
		endTime:     trialEnd.Add(stripeGraceSettingsFunc().periodGrace(false)),
	}, &StripeEventInvoiceObject{Id: invoiceId}, 0)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, credited, true)
}

// An invoice of a subscription's listing (GET /v1/invoices?subscription=), in
// the API shape that names the subscription under parent.
func stripeDeletedTestInvoice(invoiceId string, subscriptionId string, amountPaid int64) map[string]any {
	return map[string]any{
		"id":          invoiceId,
		"object":      "invoice",
		"status":      "paid",
		"amount_paid": amountPaid,
		"parent": map[string]any{
			"subscription_details": map[string]any{"subscription": subscriptionId},
		},
	}
}

// The customer.subscription.deleted payload of a subscription of the network,
// canceled now for reason; a trial's when trialEnd is set.
func stripeDeletedTestSubscription(
	subscriptionId string,
	networkId server.Id,
	now time.Time,
	trialEnd time.Time,
	reason string,
) map[string]any {
	subscription := map[string]any{
		"id":                   subscriptionId,
		"object":               "subscription",
		"status":               "canceled",
		"canceled_at":          now.Unix(),
		"ended_at":             now.Unix(),
		"metadata":             map[string]any{"network_id": networkId.String()},
		"cancellation_details": map[string]any{"reason": reason},
	}
	if !trialEnd.IsZero() {
		subscription["trial_end"] = trialEnd.Unix()
	}
	return subscription
}

// Delivers a Stripe event through the webhook entry point.
func stripeDeletedTestDeliver(t testing.TB, ctx context.Context, eventType string, object map[string]any) {
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	result, err := StripeWebhook(stripeWebhookEvent(t, eventType, object), clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertNotEqual(t, result, nil)
}

// The real ended events the store recorded for evidence, oldest first.
func stripeDeletedTestEndedEvents(t testing.TB, ctx context.Context, evidence string) []*model.PaymentReconciliationEvent {
	events := []*model.PaymentReconciliationEvent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_id, details
			FROM payment_reconciliation_event
			WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
			ORDER BY event_time
			`,
			model.SubscriptionMarketStripe,
			model.PaymentReconcileActionEnded,
			evidence,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				event := &model.PaymentReconciliationEvent{}
				var detailsJson *string
				server.Raise(result.Scan(&event.NetworkId, &detailsJson))
				if detailsJson != nil {
					connect.AssertEqual(t, json.Unmarshal([]byte(*detailsJson), &event.Details), nil)
				}
				events = append(events, event)
			}
		})
	})
	return events
}

// A free trial canceled with nothing paid loses Pro when Stripe reports the
// subscription deleted, with an ended event that says why; a redelivery
// changes nothing. Before the fix the webhook only recorded the trial's
// outcome, and the network kept Pro to the trial's end plus a day.
func TestStripeSubscriptionDeletedEndsUnpaidTrialAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour

		// a 14-day trial two days in, canceled by an operator
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "deletedtrial", server.NewId())
		subscriptionId := "sub_synthetic_deleted_trial"
		invoiceId := "in_synthetic_deleted_trial"
		trialStart := now.Add(-2 * day)
		trialEnd := trialStart.Add(14 * day)
		stripeDeletedTestCreditTrial(t, ctx, networkId, invoiceId, trialStart, trialEnd)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		stripeEnv.subscriptionInvoices[subscriptionId] = []map[string]any{
			stripeDeletedTestInvoice(invoiceId, subscriptionId, 0),
		}

		deleted := stripeDeletedTestSubscription(subscriptionId, networkId, now, trialEnd, stripeCancellationReasonRequested)
		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted", deleted)

		if model.IsProNetwork(ctx, networkId) {
			t.Fatalf("a trial canceled with nothing paid kept Pro after customer.subscription.deleted, to %s", stripeTestRenewalEnd(ctx, networkId, invoiceId))
		}
		endTime := renewalEndTimeFor(t, ctx, networkId, model.SubscriptionMarketStripe, invoiceId, "")
		if endTime.After(server.NowUtc()) {
			t.Fatalf("the trial window still runs to %s", endTime)
		}
		events := stripeDeletedTestEndedEvents(t, ctx, subscriptionId)
		connect.AssertEqual(t, len(events), 1)
		connect.AssertEqual(t, *events[0].NetworkId, networkId)
		connect.AssertEqual(t, events[0].Details["leg"], "subscription_deleted")
		connect.AssertEqual(t, events[0].Details["reason"], "trial_canceled_unpaid")
		connect.AssertEqual(t, events[0].Details["cancellation_reason"], stripeCancellationReasonRequested)
		connect.AssertEqual(t, events[0].Details["took_payment"], false)

		// Stripe delivers the event again: nothing more ends or is recorded
		ended := stripeTestRenewalEnd(ctx, networkId, invoiceId)
		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted", deleted)
		connect.AssertEqual(t, stripeTestRenewalEnd(ctx, networkId, invoiceId), ended)
		connect.AssertEqual(t, len(stripeDeletedTestEndedEvents(t, ctx, subscriptionId)), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// The end touches only the deleted subscription's own windows that no payment
// paid for: a trial of one subscription ends while the same network's paid
// window of another subscription keeps Pro, and a trial that converted keeps
// the paid window its first charge bought when it is canceled inside it.
func TestStripeSubscriptionDeletedEndsOnlyItsUnpaidWindows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour

		// a trial on one subscription and a paid month on another
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "deletedtrialpaidother", server.NewId())
		trialInvoiceId := "in_synthetic_deleted_trial_beside_paid"
		trialSubscriptionId := "sub_synthetic_deleted_trial_beside_paid"
		trialStart := now.Add(-3 * day)
		trialEnd := trialStart.Add(14 * day)
		stripeDeletedTestCreditTrial(t, ctx, networkId, trialInvoiceId, trialStart, trialEnd)
		paidInvoiceId := "in_synthetic_deleted_other_paid"
		paidStart := now.Add(-5 * day)
		paidEnd := paidStart.Add(30 * day)
		credited, err := stripeCreditInvoicePaid(ctx, networkId, paidInvoiceId, model.UsdToNanoCents(3.5), paidStart, paidEnd.Add(manualPaymentGracePeriod))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		paidWindowEnd := stripeTestRenewalEnd(ctx, networkId, paidInvoiceId)
		stripeEnv.subscriptionInvoices[trialSubscriptionId] = []map[string]any{
			stripeDeletedTestInvoice(trialInvoiceId, trialSubscriptionId, 0),
			// a listing that names another subscription's invoice is not trusted
			stripeDeletedTestInvoice(paidInvoiceId, "sub_synthetic_deleted_other_paid", 0),
		}

		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted",
			stripeDeletedTestSubscription(trialSubscriptionId, networkId, now, trialEnd, stripeCancellationReasonRequested))

		if renewalEndTimeFor(t, ctx, networkId, model.SubscriptionMarketStripe, trialInvoiceId, "").After(server.NowUtc()) {
			t.Fatalf("the deleted subscription's trial window was not ended")
		}
		connect.AssertEqual(t, stripeTestRenewalEnd(ctx, networkId, paidInvoiceId), paidWindowEnd)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		// a trial that converted a day ago, canceled at once inside the month
		// its first charge paid: the trial's last day ends, the paid month
		// stays (a cancel gives no money back)
		convertedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, convertedNetworkId, "deletedconverted", server.NewId())
		convertedSubscriptionId := "sub_synthetic_deleted_converted"
		convertedTrialInvoiceId := "in_synthetic_deleted_converted_trial"
		convertedPaidInvoiceId := "in_synthetic_deleted_converted_paid"
		convertedTrialEnd := now.Add(-12 * time.Hour)
		stripeDeletedTestCreditTrial(t, ctx, convertedNetworkId, convertedTrialInvoiceId, convertedTrialEnd.Add(-14*day), convertedTrialEnd)
		credited, err = stripeCreditInvoicePaid(ctx, convertedNetworkId, convertedPaidInvoiceId, model.UsdToNanoCents(3.5), convertedTrialEnd, convertedTrialEnd.Add(30*day).Add(manualPaymentGracePeriod))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		convertedPaidWindowEnd := stripeTestRenewalEnd(ctx, convertedNetworkId, convertedPaidInvoiceId)
		stripeEnv.subscriptionInvoices[convertedSubscriptionId] = []map[string]any{
			stripeDeletedTestInvoice(convertedPaidInvoiceId, convertedSubscriptionId, 500),
			stripeDeletedTestInvoice(convertedTrialInvoiceId, convertedSubscriptionId, 0),
		}

		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted",
			stripeDeletedTestSubscription(convertedSubscriptionId, convertedNetworkId, now, convertedTrialEnd, stripeCancellationReasonRequested))

		if renewalEndTimeFor(t, ctx, convertedNetworkId, model.SubscriptionMarketStripe, convertedTrialInvoiceId, "").After(server.NowUtc()) {
			t.Fatalf("the converted trial's last day was not ended")
		}
		connect.AssertEqual(t, stripeTestRenewalEnd(ctx, convertedNetworkId, convertedPaidInvoiceId), convertedPaidWindowEnd)
		connect.AssertEqual(t, model.IsProNetwork(ctx, convertedNetworkId), true)
		events := stripeDeletedTestEndedEvents(t, ctx, convertedSubscriptionId)
		connect.AssertEqual(t, len(events), 1)
		connect.AssertEqual(t, events[0].Details["transaction_ids"], []any{convertedTrialInvoiceId})
	})
}
