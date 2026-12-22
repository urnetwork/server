package controller

// The card credit's own check for a second subscription
// (stripeRecordSecondSubscriptionInTx). The checkout refuses a second one when
// it is made, so two checkouts opened before either was paid can both be paid.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Credits an invoice of a synthetic subscription, as invoice.paid does.
func secondSubscriptionTestCredit(
	ctx context.Context,
	networkId server.Id,
	invoiceId string,
	billingReason string,
	start time.Time,
	paidEnd time.Time,
	revenue model.NanoCents,
) (credited bool, err error) {
	return stripeCreditInvoicePaidInConn(nil, ctx, &stripeInvoiceCredit{
		networkId:      networkId,
		subscriptionId: "sub_of_" + invoiceId,
		startTime:      start,
		paidEndTime:    paidEnd,
		endTime:        paidEnd.Add(manualPaymentGracePeriod),
	}, &StripeEventInvoiceObject{Id: invoiceId, BillingReason: billingReason}, revenue)
}

func secondSubscriptionTestNetwork(t testing.TB, ctx context.Context) server.Id {
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, "secondsub-"+networkId.String(), server.NewId())
	return networkId
}

// Two checkouts are both paid: both are credited, and the second is recorded
// for an operator, once, with the market it stands beside. A redelivery, and
// the renewals of either, record nothing more. Before, nothing showed that the
// customer pays twice.
func TestSecondCardSubscriptionIsCreditedAndRecordedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := secondSubscriptionTestNetwork(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		month := 30 * 24 * time.Hour
		paid := model.UsdToNanoCents(5)
		suffix := server.NewId().String()
		firstId, secondId := "in_second_a_"+suffix, "in_second_b_"+suffix
		eventCount := func(invoiceId string) int {
			return countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, invoiceId)
		}
		credit := func(invoiceId string, billingReason string, start time.Time) bool {
			credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, billingReason, start, start.Add(month), paid)
			connect.AssertEqual(t, err, nil)
			return credited
		}

		connect.AssertEqual(t, credit(firstId, stripeInvoiceBillingReasonSubscriptionCreate, now.Add(-2*time.Minute)), true)
		connect.AssertEqual(t, eventCount(firstId), 0)

		connect.AssertEqual(t, credit(secondId, stripeInvoiceBillingReasonSubscriptionCreate, now.Add(-time.Minute)), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketStripe), 2)
		details := paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, secondId)
		connect.AssertEqual(t, len(details), 1)
		connect.AssertEqual(t, details[0]["other_market"], model.SubscriptionMarketStripe)
		connect.AssertEqual(t, details[0]["subscription"], "sub_of_"+secondId)

		// Stripe redelivers the second
		connect.AssertEqual(t, credit(secondId, stripeInvoiceBillingReasonSubscriptionCreate, now.Add(-time.Minute)), false)
		connect.AssertEqual(t, eventCount(secondId), 1)
		connect.AssertEqual(t, eventCount(firstId), 0)

		// a renewal beside the other subscription
		renewalId := "in_second_c_" + suffix
		connect.AssertEqual(t, credit(renewalId, stripeBillingReasonSubscriptionCycle, now.Add(-time.Second)), true)
		connect.AssertEqual(t, eventCount(renewalId), 0)
	})
}

// Two first payments credited at the same time: whichever comes second finds
// the other, so exactly one is recorded.
func TestSecondCardSubscriptionCreditedAtOnceIsRecordedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := secondSubscriptionTestNetwork(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		suffix := server.NewId().String()
		invoiceIds := []string{"in_atonce_a_" + suffix, "in_atonce_b_" + suffix}
		credited := make([]bool, len(invoiceIds))
		errs := make([]error, len(invoiceIds))
		var wait sync.WaitGroup
		for i, invoiceId := range invoiceIds {
			wait.Add(1)
			go server.HandleError(func() {
				defer wait.Done()
				start := now.Add(-time.Duration(i+1) * time.Minute)
				credited[i], errs[i] = secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeInvoiceBillingReasonSubscriptionCreate, start, start.Add(30*24*time.Hour), model.UsdToNanoCents(5))
			})
		}
		wait.Wait()

		events := 0
		for i, invoiceId := range invoiceIds {
			connect.AssertEqual(t, errs[i], nil)
			connect.AssertEqual(t, credited[i], true)
			events += countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, invoiceId)
		}
		connect.AssertEqual(t, events, 1)
	})
}

// Only another card plan is recorded: any other plan's renewal is turned off
// (crypto_other_plan.go), or it never renews. A card period that is over, and a
// first invoice credited after its own period, record nothing.
func TestSecondCardSubscriptionBesideOtherPlans(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		paid := model.UsdToNanoCents(5)
		start, paidEnd := now.Add(-time.Minute), now.Add(30*day)

		for _, entry := range []struct {
			name string
			// the plan the new subscription stands beside
			market       string
			otherPaidEnd time.Time
			// the new subscription's first invoice
			start   time.Time
			paidEnd time.Time
			revenue model.NanoCents
			want    bool
		}{
			{"a card plan", model.SubscriptionMarketStripe, now.Add(20 * day), start, paidEnd, paid, true},
			{"a card plan, by a trial", model.SubscriptionMarketStripe, now.Add(20 * day), start, paidEnd, 0, true},
			{"an App Store plan", model.SubscriptionMarketApple, now.Add(20 * day), start, paidEnd, paid, false},
			{"a Google Play plan, by a trial", model.SubscriptionMarketGoogle, now.Add(20 * day), start, paidEnd, 0, false},
			{"a Gamma plan", model.SubscriptionMarketGamma, now.Add(20 * day), start, paidEnd, paid, false},
			{"a coin year", model.SubscriptionMarketMonero, now.Add(20 * day), start, paidEnd, paid, false},
			{"a card period that is over, in its grace", model.SubscriptionMarketStripe, now.Add(-day), start, paidEnd, paid, false},
			{"a card plan, credited after its own end", model.SubscriptionMarketStripe, now.Add(20 * day), now.Add(-32 * day), now.Add(-2 * day), paid, false},
		} {
			networkId := secondSubscriptionTestNetwork(t, ctx)
			runningPlanWindow(t, ctx, networkId, entry.market, now.Add(-40*day), entry.otherPaidEnd, manualPaymentGracePeriod, paid)
			invoiceId := "in_beside_" + networkId.String()
			credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeInvoiceBillingReasonSubscriptionCreate, entry.start, entry.paidEnd, entry.revenue)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, true)

			count := countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, invoiceId)
			if want := map[bool]int{true: 1}[entry.want]; count != want {
				t.Fatalf("a card subscription beside %s is recorded %d times, want %d", entry.name, count, want)
			}
		}
	})
}
