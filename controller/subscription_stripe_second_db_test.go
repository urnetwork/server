package controller

// Two card plans. The checkout refuses a second one while the first bills, but only
// when it is made, so two that were opened, or whose payment took long, can both be
// paid. Each is credited, one after the other, and one of them goes on. A second
// free trial is only recorded (stripeRecordSecondSubscriptionInTx).

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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

// Two card plans are both paid. Whichever payment is credited last, the server
// credits both, one after the other, and keeps the renewal of the one whose days
// come last: its next charge moves behind all of them, the other's renewal is turned
// off, and the balance says so. What Stripe says about the one that goes on doesn't
// take that notice back; the plan's details and its cancel follow it, though the
// other one runs now and stands under another customer; and nobody has to look at
// it. Before, both went on to renew, and an operator was told.
func TestTwoPaidCardPlansRunOneAfterTheOther(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)

		for _, olderIsLast := range []bool{false, true} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "twocards-"+server.NewId().String())
			subIds := []string{}
			invoices := []*StripeEventInvoiceObject{}
			for i := range 2 {
				invoiceId := fmt.Sprintf("in_two_%d_%s", i, networkId)
				subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
					"created":  start.Unix() + int64(i),
					"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
				}))
				subIds = append(subIds, subId)
				invoices = append(invoices, stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end))
			}
			if olderIsLast {
				slices.Reverse(subIds)
				slices.Reverse(invoices)
			}
			before := len(stripeFake.changes())

			// the first of them alone
			_, err := stripeHandleInvoicePaid(invoices[0], clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, len(stripeFake.changes()), before)
			connect.AssertEqual(t, cardOtherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))

			_, err = stripeHandleInvoicePaid(invoices[1], clientSession)
			connect.AssertEqual(t, err, nil)
			lastEnd := end.Add(end.Sub(start))
			paidAheadTestTerm(t, ctx, networkId, invoices[0].Id, start, end)
			paidAheadTestTerm(t, ctx, networkId, invoices[1].Id, end, lastEnd)
			moveChargeTestRun(t, ctx, networkId)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{
				fmt.Sprintf("%s charge at %d", subIds[1], lastEnd.Unix()),
				subIds[0] + " period end",
			})
			connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, invoices[1].Id), 0)

			for _, subId := range subIds {
				subJson, err := json.Marshal(stripeFake.sub(subId))
				connect.AssertEqual(t, err, nil)
				otherPlanStripeUpdated(subJson, clientSession)
			}
			said := cardOtherPlanTestBalance(clientSession)
			if said == nil || said.Store != model.SubscriptionMarketStripe || !said.RenewalOff || said.Trial || !said.EndTime.Equal(end) {
				t.Fatalf("beside another card plan the balance says %+v", said)
			}
			// apps hide a failed payment while another card plan is named: its own
			// changes nothing, that of the plan that goes on is what is said
			for i, named := range []bool{true, false} {
				failedInvoiceId := fmt.Sprintf("in_two_failed_%d_%s", i, networkId)
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordStripeInvoicePaymentFailureInTx(ctx, tx, &model.StripeInvoicePaymentFailure{
						InvoiceId:      failedInvoiceId,
						NetworkId:      networkId,
						CustomerId:     "cus_of_" + subIds[i],
						SubscriptionId: subIds[i],
						AttemptCount:   1,
					}, stripeDunningNow())
				})
				balance := otherPlanTestFullBalance(clientSession)
				if balance.PaymentPastDue == nil || (balance.CardOtherPlan != nil) != named {
					t.Fatalf("while a payment of %s fails the balance says %+v and %+v", subIds[i], balance.PaymentPastDue, balance.CardOtherPlan)
				}
				server.Tx(ctx, func(tx server.PgTx) {
					model.ResolveStripeInvoicePaymentFailureInTx(ctx, tx, failedInvoiceId, model.StripeInvoicePaymentFailureResolvePaid, stripeDunningNow())
				})
			}

			details, err := SubscriptionDetails(clientSession)
			connect.AssertEqual(t, err, nil)
			if len(details.Subscriptions) != 1 || details.Subscriptions[0].TransactionId != invoices[1].Id || !*details.Subscriptions[0].AutoRenew || !details.Subscriptions[0].EndTime.Equal(lastEnd) {
				t.Fatalf("the details name %+v, want the plan that goes on", details.Subscriptions)
			}
			// the plan turned off is the recorded customer's, as after a payment sheet
			stripeFake.customers["cus_sheet_"+networkId.String()] = []string{subIds[0]}
			connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, "cus_sheet_"+networkId.String()), nil)
			_, err = SubscriptionCancel(&SubscriptionCancelArgs{}, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, stripeFake.sub(subIds[1]).CancelAtPeriodEnd, true)
			connect.AssertEqual(t, stripeFake.changes()[before+2:], []string{subIds[1] + " period end"})
		}
	})
}

// A customer who turned the renewal of a card plan off can pay by card again: the new
// days start after the ones already paid for, Stripe's next charge comes after both,
// and the old plan stays canceled as it was. The new plan refuses a second tap, before
// its payment is credited and after. Before, the old plan refused every card until its
// days were over.
func TestCardPlanWithItsRenewalOffTakesAnotherPayment(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)
		oldStart, oldEnd := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)

		for field, value := range map[string]any{
			"cancel_at_period_end": true,
			"cancel_at":            oldEnd.Unix(),
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "payagain-"+server.NewId().String())
			customerId := "cus_" + networkId.String()
			connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
			customerHas := func(subIds ...string) {
				stripeFake.stateLock.Lock()
				defer stripeFake.stateLock.Unlock()
				stripeFake.customers[customerId] = subIds
			}
			oldId, oldInvoiceId := stripeFake.sellMonth(t, clientSession, oldStart, oldEnd, nil)
			customerHas(oldId)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))

			// while it renews, another tap would charge twice
			connect.AssertEqual(t, stripeNewSubscriptionRefusal(clientSession, customerId), stripeAlreadySubscribedMessage)
			stripeFake.setField(oldId, field, value)
			if refusal := stripeNewSubscriptionRefusal(clientSession, customerId); refusal != "" {
				t.Fatalf("a card plan with its %s set refuses a payment: %s", field, refusal)
			}
			old := stripeFake.sub(oldId)

			invoiceId := "in_" + networkId.String()
			subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
				"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
			}))
			customerHas(oldId, subId)
			connect.AssertEqual(t, stripeNewSubscriptionRefusal(clientSession, customerId), stripeAlreadySubscribedMessage)
			before := len(stripeFake.changes())
			invoice := stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end)
			for range 2 {
				// Stripe delivers it twice
				_, err := stripeHandleInvoicePaid(invoice, clientSession)
				connect.AssertEqual(t, err, nil)
			}
			newEnd := oldEnd.Add(end.Sub(start))
			paidAheadTestTerm(t, ctx, networkId, oldInvoiceId, oldStart, oldEnd)
			paidAheadTestTerm(t, ctx, networkId, invoiceId, oldEnd, newEnd)
			moveChargeTestRun(t, ctx, networkId)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{fmt.Sprintf("%s charge at %d", subId, newEnd.Unix())})
			connect.AssertEqual(t, stripeFake.sub(oldId), old)
			connect.AssertEqual(t, stripeFake.sub(subId).CancelAtPeriodEnd, false)

			// nothing was turned off for the customer to hear about
			connect.AssertEqual(t, cardOtherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
			details, err := SubscriptionDetails(clientSession)
			connect.AssertEqual(t, err, nil)
			if len(details.Subscriptions) != 1 || details.Subscriptions[0].TransactionId != invoiceId || !*details.Subscriptions[0].AutoRenew || !details.Subscriptions[0].EndTime.Equal(newEnd) {
				t.Fatalf("the details name %+v, want the plan that goes on", details.Subscriptions)
			}
			connect.AssertEqual(t, stripeNewSubscriptionRefusal(clientSession, customerId), stripeAlreadySubscribedMessage)
		}
	})
}

// A new plan beside the free trial of a card plan is paid at once: it starts no second
// trial. A trial that is over, one of another store, and the monthly plan are as before.
func TestPurchaseBesideACardTrialStartsNoSecondTrial(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		for _, entry := range []struct {
			name      string
			market    string
			paidEnd   time.Time
			trialDays int
		}{
			{"a running card trial", model.SubscriptionMarketStripe, now.Add(5 * runningPlanTestDay), 0},
			{"a card trial that is over, in its grace", model.SubscriptionMarketStripe, now.Add(-time.Hour), StripeSubscriptionTrialDays},
			{"a Google Play trial", model.SubscriptionMarketGoogle, now.Add(5 * runningPlanTestDay), StripeSubscriptionTrialDays},
		} {
			networkId := secondSubscriptionTestNetwork(t, ctx)
			connect.AssertEqual(t, stripePurchaseTrialDays(ctx, networkId, model.PlanYearly), StripeSubscriptionTrialDays)
			connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          now.Add(-9 * runningPlanTestDay),
				EndTime:            entry.paidEnd.Add(runningPlanTestDay),
				SubscriptionMarket: entry.market,
				TransactionId:      "synthetic-" + networkId.String(),
				PaidEndTime:        &entry.paidEnd,
			}), nil)
			if trialDays := stripePurchaseTrialDays(ctx, networkId, model.PlanYearly); trialDays != entry.trialDays {
				t.Errorf("beside %s the yearly plan starts with %d free days, want %d", entry.name, trialDays, entry.trialDays)
			}
			connect.AssertEqual(t, stripePurchaseTrialDays(ctx, networkId, model.PlanMonthly), 0)
		}
	})
}

// Which of the account's card plans are turned off after another one was paid.
func TestCardPlansBesideTheBoughtOne(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	running := &otherPlan{PlanId: "sub_running", creditedEnd: now.Add(10 * runningPlanTestDay)}
	waiting := &otherPlan{PlanId: "sub_waiting", creditedEnd: now.Add(40 * runningPlanTestDay)}
	bought := &otherPlan{PlanId: "sub_bought", creditedEnd: now.Add(70 * runningPlanTestDay)}
	// listed twice, for its customer and for its window
	boughtAgain := &otherPlan{PlanId: "sub_bought", creditedEnd: bought.creditedEnd}
	paying := &otherPlan{PlanId: "sub_paying"}
	failing := &otherPlan{PlanId: "sub_failing", retrying: true}
	for _, entry := range []struct {
		name  string
		plans []*otherPlan
		want  []string
	}{
		{"it is alone", []*otherPlan{bought, boughtAgain}, nil},
		{"beside a running and a waiting one", []*otherPlan{bought, running, boughtAgain, waiting}, []string{"sub_running", "sub_waiting"}},
		{"beside one whose first payment is still being taken", []*otherPlan{paying, bought}, nil},
		{"beside an old one whose renewal failed", []*otherPlan{failing, bought}, []string{"sub_failing"}},
		{"its payment went back", []*otherPlan{paying, failing}, nil},
	} {
		var planIds []string
		for _, plan := range cardPlansBesideBought(slices.Clone(entry.plans)) {
			planIds = append(planIds, plan.PlanId)
		}
		if !slices.Equal(planIds, entry.want) {
			t.Errorf("%s: %v are turned off, want %v", entry.name, planIds, entry.want)
		}
	}
}

// The free trial of a second card plan starts beside a paid one: it is credited,
// and recorded for an operator, once, with the market it stands beside. A
// redelivery, and the renewals of either, record nothing more.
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
		credit := func(invoiceId string, billingReason string, start time.Time, revenue model.NanoCents) bool {
			credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, billingReason, start, start.Add(month), revenue)
			connect.AssertEqual(t, err, nil)
			return credited
		}

		connect.AssertEqual(t, credit(firstId, stripeInvoiceBillingReasonSubscriptionCreate, now.Add(-2*time.Minute), paid), true)
		connect.AssertEqual(t, eventCount(firstId), 0)

		connect.AssertEqual(t, credit(secondId, stripeInvoiceBillingReasonSubscriptionCreate, now.Add(-time.Minute), 0), true)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketStripe), 2)
		details := paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionSecondSubscription, secondId)
		connect.AssertEqual(t, len(details), 1)
		connect.AssertEqual(t, details[0]["other_market"], model.SubscriptionMarketStripe)
		connect.AssertEqual(t, details[0]["subscription"], "sub_of_"+secondId)

		// Stripe redelivers the second
		connect.AssertEqual(t, credit(secondId, stripeInvoiceBillingReasonSubscriptionCreate, now.Add(-time.Minute), 0), false)
		connect.AssertEqual(t, eventCount(secondId), 1)
		connect.AssertEqual(t, eventCount(firstId), 0)

		// a renewal beside the other subscription
		renewalId := "in_second_c_" + suffix
		connect.AssertEqual(t, credit(renewalId, stripeBillingReasonSubscriptionCycle, now.Add(-time.Second), paid), true)
		connect.AssertEqual(t, eventCount(renewalId), 0)
	})
}

// Two free trials credited at the same time: whichever comes second finds the
// other, so exactly one is recorded.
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
				credited[i], errs[i] = secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeInvoiceBillingReasonSubscriptionCreate, start, start.Add(30*24*time.Hour), 0)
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

// Only a free trial beside another card plan is recorded. A paid one turns the
// other's renewal off (crypto_other_plan.go), as it does any other plan's. A card
// period that is over, and a first invoice credited after its own period, record
// nothing.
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
			{"a card plan, paid", model.SubscriptionMarketStripe, now.Add(20 * day), start, paidEnd, paid, false},
			{"a card plan, by a trial", model.SubscriptionMarketStripe, now.Add(20 * day), start, paidEnd, 0, true},
			{"an App Store plan", model.SubscriptionMarketApple, now.Add(20 * day), start, paidEnd, paid, false},
			{"a Google Play plan, by a trial", model.SubscriptionMarketGoogle, now.Add(20 * day), start, paidEnd, 0, false},
			{"a Gamma plan", model.SubscriptionMarketGamma, now.Add(20 * day), start, paidEnd, paid, false},
			{"a coin year", model.SubscriptionMarketMonero, now.Add(20 * day), start, paidEnd, paid, false},
			{"a card period that is over, in its grace", model.SubscriptionMarketStripe, now.Add(-day), start, paidEnd, 0, false},
			{"a card plan, credited after its own end", model.SubscriptionMarketStripe, now.Add(20 * day), now.Add(-32 * day), now.Add(-2 * day), 0, false},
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
