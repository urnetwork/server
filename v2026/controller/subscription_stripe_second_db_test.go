package controller

// The card credit's own check for a second subscription
// (stripeRecordSecondSubscriptionInTx). The checkout refuses a second one when
// it is made, so two checkouts opened before either was paid can both be paid.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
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

// What a new card subscription stands beside: another store's plan is recorded,
// a trial's first invoice of nothing included; a plan that bills nobody again,
// a period that is over, and a window credited after its own end are not.
func TestSecondCardSubscriptionBesideOtherPlans(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Microsecond)
		day := 24 * time.Hour
		paid := model.UsdToNanoCents(5)
		start, paidEnd := now.Add(-time.Minute), now.Add(30*day)
		gamma := func(networkId server.Id, autoRenew bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanYearly, model.PriceTierStandard, now)
			})
			cryptoDbExec(ctx, `UPDATE gamma_account SET auto_renew = $2 WHERE network_id = $1`, networkId, autoRenew)
		}

		for _, entry := range []struct {
			name string
			// the plan the new subscription stands beside
			market       string
			otherPaidEnd time.Time
			prepare      func(networkId server.Id)
			// the new subscription's first invoice
			start   time.Time
			paidEnd time.Time
			revenue model.NanoCents
			// the market recorded, "" for no record
			want string
		}{
			{"an App Store plan", model.SubscriptionMarketApple, now.Add(20 * day), nil, start, paidEnd, paid, model.SubscriptionMarketApple},
			{"a Google Play plan, by a trial", model.SubscriptionMarketGoogle, now.Add(20 * day), nil, start, paidEnd, 0, model.SubscriptionMarketGoogle},
			{"a renewing Gamma plan", model.SubscriptionMarketGamma, now.Add(20 * day), func(networkId server.Id) { gamma(networkId, true) }, start, paidEnd, paid, model.SubscriptionMarketGamma},
			{"a Gamma plan, its renewal off", model.SubscriptionMarketGamma, now.Add(20 * day), func(networkId server.Id) { gamma(networkId, false) }, start, paidEnd, paid, ""},
			{"a coin year", model.SubscriptionMarketMonero, now.Add(20 * day), nil, start, paidEnd, paid, ""},
			{"a gift year", model.SubscriptionMarketGift, now.Add(20 * day), nil, start, paidEnd, paid, ""},
			{"a manual grant", model.SubscriptionMarketManual, now.Add(20 * day), nil, start, paidEnd, paid, ""},
			{"a card period that is over, in its grace", model.SubscriptionMarketStripe, now.Add(-day), nil, start, paidEnd, paid, ""},
			{"an App Store plan, credited after its own end", model.SubscriptionMarketApple, now.Add(20 * day), nil, now.Add(-32 * day), now.Add(-2 * day), paid, ""},
		} {
			networkId := secondSubscriptionTestNetwork(t, ctx)
			runningPlanWindow(t, ctx, networkId, entry.market, now.Add(-40*day), entry.otherPaidEnd, manualPaymentGracePeriod, paid)
			if entry.prepare != nil {
				entry.prepare(networkId)
			}
			invoiceId := "in_beside_" + networkId.String()
			credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeInvoiceBillingReasonSubscriptionCreate, entry.start, entry.paidEnd, entry.revenue)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, true)

			details := paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, invoiceId)
			switch {
			case entry.want == "" && len(details) != 0:
				t.Fatalf("a card subscription beside %s was recorded: %v", entry.name, details)
			case entry.want != "" && (len(details) != 1 || details[0]["other_market"] != entry.want):
				t.Fatalf("a card subscription beside %s recorded %v, want %s once", entry.name, details, entry.want)
			}
		}
	})
}
