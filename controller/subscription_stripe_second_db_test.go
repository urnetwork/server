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
	"github.com/urnetwork/server/session"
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

// While the renewal of a card plan fails, the customer can pay with another card.
// Opening the form changes nothing. Once the new payment is credited, the old plan
// ends and its open invoice is void, so nothing is charged twice, also for a plan that
// was bought at the web checkout, with no customer on file and its last window long
// over. The new plan is paid at once and refuses a second tap. Before, the failing plan
// refused every card for as long as Stripe retried it.
func TestCardPlanThatFailsGivesWayToANewPayment(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installPlanChangeStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)

		for _, entry := range []struct {
			name     string
			customer bool
			oldEnd   time.Time
			// Stripe gave up collecting it
			uncollectible bool
		}{
			{"a payment sheet's plan", true, now.Add(-5 * runningPlanTestDay), false},
			{"a web checkout's plan, its last window over", false, now.Add(-40 * runningPlanTestDay), true},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "failsthenpays-"+server.NewId().String())
			customerId := ""
			customerHas := func(subIds ...string) {}
			if entry.customer {
				customerId = "cus_" + networkId.String()
				connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
				customerHas = func(subIds ...string) {
					stripeFake.stateLock.Lock()
					defer stripeFake.stateLock.Unlock()
					stripeFake.customers[customerId] = subIds
				}
			}
			oldId, _ := stripeFake.sellMonth(t, clientSession, entry.oldEnd.Add(-30*runningPlanTestDay), entry.oldEnd, nil)
			customerHas(oldId)
			besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe)
			failed := stripeFake.failRenewal(ctx, networkId, oldId, entry.oldEnd, entry.oldEnd.Add(60*runningPlanTestDay))
			if entry.uncollectible {
				stripeFake.stateLock.Lock()
				stripeFake.invoiceFields[failed.Id]["status"] = "uncollectible"
				stripeFake.stateLock.Unlock()
			}
			before := len(stripeFake.changes())

			if refusal := stripeNewSubscriptionRefusal(clientSession, customerId); refusal != "" {
				t.Fatalf("%s whose renewal fails refuses a payment: %s", entry.name, refusal)
			}
			connect.AssertEqual(t, stripePurchaseTrialDays(ctx, networkId, model.PlanYearly), 0)
			connect.AssertEqual(t, len(stripeFake.changes()), before)
			connect.AssertEqual(t, stripeFake.sub(oldId).Status, "past_due")

			invoiceId := "in_" + networkId.String()
			subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
				"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
			}))
			customerHas(oldId, subId)
			_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end), clientSession)
			connect.AssertEqual(t, err, nil)
			paidAheadTestTerm(t, ctx, networkId, invoiceId, start, end)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{oldId + " now", failed.Id + " void"})
			connect.AssertEqual(t, stripeFake.sub(subId).CancelAtPeriodEnd, false)
			said := cardOtherPlanTestBalance(clientSession)
			if said == nil || said.Store != model.SubscriptionMarketStripe || !said.RenewalOff {
				t.Fatalf("after %s gave way the balance says %+v", entry.name, said)
			}
			connect.AssertEqual(t, stripeNewSubscriptionRefusal(clientSession, customerId), stripeAlreadySubscribedMessage)
		}
	})
}

// The last window of an old card plan whose renewal fails: a paid one that is in its
// grace, a paid one that is over with its grace, and a free trial, which has a day of
// grace only.
var failingPlanTestWindows = []struct {
	name string
	// since its paid end
	ended time.Duration
	total int
}{
	{"a paid period in its grace", 5 * runningPlanTestDay, 500},
	{"a paid period that is over", 40 * runningPlanTestDay, 500},
	{"a free trial that is over", 3 * runningPlanTestDay, 0},
}

// Stripe ends the failing plan but doesn't void its invoice, which a customer could
// still pay: the checks go on for the invoice alone, at least hourly, and after an hour
// it is recorded once for an operator. Before, the checks ended with the plan, or with
// its last window.
func TestOpenInvoiceOfAnEndedPlanIsVoidedLater(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)

		for _, window := range failingPlanTestWindows {
			oldEnd, end := now.Add(-window.ended), now.Add(30*runningPlanTestDay)
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "voidlater-"+server.NewId().String())
			sell := func(invoiceId string, total int, start time.Time, end time.Time) string {
				subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
					"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
				}))
				_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, total, start, end), clientSession)
				connect.AssertEqual(t, err, nil)
				return subId
			}
			oldId := sell("in_old_"+networkId.String(), window.total, oldEnd.Add(-14*runningPlanTestDay), oldEnd)
			if 0 < window.total {
				besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe)
			}
			failed := stripeFake.failRenewal(ctx, networkId, oldId, oldEnd, oldEnd.Add(30*runningPlanTestDay))
			sell("in_new_"+networkId.String(), 500, now.Add(-time.Minute), end)
			before := len(stripeFake.changes())

			stripeFake.setRefuseVoid(true)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, otherRenewalCheckMin)
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{oldId + " now"})
			connect.AssertEqual(t, stripeFake.invoiceStatus(failed.Id), "open")
			if said := cardOtherPlanTestBalance(clientSession); said == nil || !said.RenewalOff {
				t.Fatalf("%s: the plan is over, and the balance says %+v", window.name, said)
			}
			events := func() int {
				return countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionOtherRenewalLeftOn,
					fmt.Sprintf("%s/%s", networkId, now.Add(-2*time.Hour).Format(time.DateOnly)))
			}
			connect.AssertEqual(t, events(), 0)
			late := *besidePlanTestPending(ctx, networkId)[0]
			late.CreditTime = now.Add(-2 * time.Hour)
			for range 2 {
				result, err := TurnOffRenewalsBesidePlan(&late, session.Testing_CreateClientSession(ctx, nil))
				connect.AssertEqual(t, err, nil)
				if result.Again <= 0 || otherRenewalRetryMax < result.Again {
					t.Fatalf("%s: with its invoice open the next check comes in %s", window.name, result.Again)
				}
				connect.AssertEqual(t, events(), 1)
			}

			stripeFake.setRefuseVoid(false)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, len(besidePlanTestPending(ctx, networkId)), 0)
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{oldId + " now", failed.Id + " void"})
		}
	})
}

// The new plan is credited, and the old one can't be ended: Stripe refuses every
// change for more than an hour, or the plan is already gone when the cancel arrives.
// The customer keeps the new days whatever happens. If Stripe collects the failed
// invoice in that time, its days come after the new plan's, so nothing is paid twice.
// The operator has one record after an hour, and once Stripe answers again the old plan
// is turned off. Of a plan that is gone, the open invoice is voided at the next check.
func TestNewPlanKeepsItsDaysWhileTheOldOneCantBeEnded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(365*runningPlanTestDay)

		// Stripe refuses in the first case, and the plan is gone in every window's
		for i, window := range append(failingPlanTestWindows[:1:1], failingPlanTestWindows...) {
			gone := 0 < i
			oldEnd := now.Add(-window.ended)
			lateEnd := oldEnd.Add(30 * runningPlanTestDay)
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cantend-"+server.NewId().String())
			sell := func(invoiceId string, total int, start time.Time, end time.Time) string {
				subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
					"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
				}))
				_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, total, start, end), clientSession)
				connect.AssertEqual(t, err, nil)
				return subId
			}
			records := func() int {
				return countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionOtherRenewalLeftOn,
					fmt.Sprintf("%s/%s", networkId, now.Add(-2*time.Hour).Format(time.DateOnly)))
			}
			oldId := sell("in_old_"+networkId.String(), window.total, oldEnd.Add(-14*runningPlanTestDay), oldEnd)
			if 0 < window.total {
				besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe)
			}
			failed := stripeFake.failRenewal(ctx, networkId, oldId, oldEnd, lateEnd)
			newInvoiceId := "in_new_" + networkId.String()
			newId := sell(newInvoiceId, 500, start, end)
			before := len(stripeFake.changes())

			if gone {
				stripeFake.stateLock.Lock()
				stripeFake.goneBeforeCancel = oldId
				stripeFake.stateLock.Unlock()
				connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, otherRenewalCheckMin)
				connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
				if changes := stripeFake.changes()[before:]; !slices.Equal(changes, []string{failed.Id + " void"}) {
					t.Fatalf("%s: of the plan that is gone Stripe was asked for %v, want its invoice voided", window.name, changes)
				}
				connect.AssertEqual(t, records(), 0)
				paidAheadTestTerm(t, ctx, networkId, newInvoiceId, start, end)
				connect.AssertEqual(t, stripeFake.sub(newId).CancelAtPeriodEnd, false)
				continue
			}

			stripeFake.setRefuse(true)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, otherRenewalCheckMin)
			connect.AssertEqual(t, records(), 0)
			late := *besidePlanTestPending(ctx, networkId)[0]
			late.CreditTime = now.Add(-2 * time.Hour)
			for range 2 {
				result, err := TurnOffRenewalsBesidePlan(&late, session.Testing_CreateClientSession(ctx, nil))
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, 0 < result.Again && result.Again <= otherRenewalRetryMax, true)
				connect.AssertEqual(t, records(), 1)
			}
			paidAheadTestTerm(t, ctx, networkId, newInvoiceId, start, end)

			stripeFake.payFailedRenewal(t, clientSession, oldId, failed)
			lastEnd := end.Add(lateEnd.Sub(oldEnd))
			paidAheadTestTerm(t, ctx, networkId, newInvoiceId, start, end)
			paidAheadTestTerm(t, ctx, networkId, failed.Id, end, lastEnd)
			connect.AssertEqual(t, 0 < moveChargeTestRun(t, ctx, networkId).Again, true)
			connect.AssertEqual(t, 0 < besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, true)
			connect.AssertEqual(t, len(stripeFake.changes()), before)

			stripeFake.setRefuse(false)
			moveChargeTestRun(t, ctx, networkId)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{
				fmt.Sprintf("%s charge at %d", newId, lastEnd.Unix()),
				oldId + " period end",
			})
			connect.AssertEqual(t, stripeFake.sub(newId).CancelAtPeriodEnd, false)
		}
	})
}

// The failed renewal is paid after all, after the plan bought meanwhile was credited:
// both payments count, one after the other. The plan the customer bought goes on, its
// next charge comes after every paid day, and the old one is turned off. A failed
// renewal that is paid with no other plan keeps its own period, and so do its next
// charges. Before, the late period ran beside the new plan's, and its days were lost.
func TestFailedRenewalPaidAfterAnotherPlanWaitsBehindIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		oldEnd := now.Add(-5 * runningPlanTestDay)
		lateEnd := oldEnd.Add(30 * runningPlanTestDay)
		start, end := now.Add(-time.Minute), now.Add(365*runningPlanTestDay)

		for _, entry := range []struct {
			name string
			// the new plan's first check ran before the late payment, and Stripe
			// refused it
			checkedBefore bool
			alone         bool
		}{
			{"before the first check", false, false},
			{"after a check that failed", true, false},
			{"no other plan", false, true},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "paidlate-"+server.NewId().String())
			sell := func(invoiceId string, start time.Time, end time.Time) string {
				subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
					"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
				}))
				_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end), clientSession)
				connect.AssertEqual(t, err, nil)
				return subId
			}
			oldId := sell("in_old_"+networkId.String(), oldEnd.Add(-30*runningPlanTestDay), oldEnd)
			besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe)
			failed := stripeFake.failRenewal(ctx, networkId, oldId, oldEnd, lateEnd)
			if entry.alone {
				stripeFake.payFailedRenewal(t, clientSession, oldId, failed)
				paidAheadTestTerm(t, ctx, networkId, failed.Id, oldEnd, lateEnd)
				connect.AssertEqual(t, len(moveChargeTestPending(ctx, networkId)), 0)
				connect.AssertEqual(t, len(besidePlanTestPending(ctx, networkId)), 0)
				continue
			}

			newInvoiceId := "in_new_" + networkId.String()
			newId := sell(newInvoiceId, start, end)
			if entry.checkedBefore {
				stripeFake.setRefuse(true)
				connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, otherRenewalCheckMin)
				stripeFake.setRefuse(false)
			}
			before := len(stripeFake.changes())
			stripeFake.payFailedRenewal(t, clientSession, oldId, failed)
			lastEnd := end.Add(lateEnd.Sub(oldEnd))
			paidAheadTestTerm(t, ctx, networkId, newInvoiceId, start, end)
			paidAheadTestTerm(t, ctx, networkId, failed.Id, end, lastEnd)

			moveChargeTestRun(t, ctx, networkId)
			connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{
				fmt.Sprintf("%s charge at %d", newId, lastEnd.Unix()),
				oldId + " period end",
			})
			connect.AssertEqual(t, stripeFake.sub(newId).CancelAtPeriodEnd, false)
			details, err := SubscriptionDetails(clientSession)
			connect.AssertEqual(t, err, nil)
			if len(details.Subscriptions) != 1 || !*details.Subscriptions[0].AutoRenew || !details.Subscriptions[0].EndTime.Equal(lastEnd) {
				t.Fatalf("%s: the details name %+v, want the plan the customer bought", entry.name, details.Subscriptions)
			}
		}
	})
}

// Two failed renewals of the old plan are paid after the new plan was credited. The days
// of both come after the new plan's, one after the other, and each moves the next charge
// of the new plan, which goes on.
func TestTwoFailedRenewalsPaidLateMoveTheNewPlansCharge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		month := 30 * runningPlanTestDay
		oldEnd, end := now.Add(-35*runningPlanTestDay), now.Add(365*runningPlanTestDay)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "paidlatetwice")
		sell := func(invoiceId string, start time.Time, end time.Time) string {
			subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
				"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
			}))
			_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end), clientSession)
			connect.AssertEqual(t, err, nil)
			return subId
		}
		oldId := sell("in_old", oldEnd.Add(-month), oldEnd)
		first := stripeFake.failRenewal(ctx, networkId, oldId, oldEnd, oldEnd.Add(month))
		second := stripeFake.failRenewal(ctx, networkId, oldId, oldEnd.Add(month), oldEnd.Add(2*month))
		newId := sell("in_new", now.Add(-time.Minute), end)

		stripeFake.payFailedRenewal(t, clientSession, oldId, first)
		stripeFake.payFailedRenewal(t, clientSession, oldId, second)
		paidAheadTestTerm(t, ctx, networkId, first.Id, end, end.Add(month))
		paidAheadTestTerm(t, ctx, networkId, second.Id, end.Add(month), end.Add(2*month))
		for _, args := range moveChargeTestPending(ctx, networkId) {
			_, err := MoveStripeRenewal(args, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
		}
		connect.AssertEqual(t, stripeFake.changes(), []string{
			fmt.Sprintf("%s charge at %d", newId, end.Add(month).Unix()),
			fmt.Sprintf("%s charge at %d", newId, end.Add(2*month).Unix()),
		})
	})
}

// A customer buys another card plan and turns its renewal off at once, before its next
// charge has moved. The old plan, canceled for the end of its period or with its payment
// failing, still ends later at Stripe. The details show the new plan, and the cancel, and
// a resume after it, change that one alone. Before, they found the old plan: the details
// and the cancel said that the renewal was off, the new plan charged all the same, and a
// resume turned the old one back on.
func TestCancelReachesTheCardPlanBoughtLast(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)

		for _, entry := range []struct {
			name  string
			fails bool
			// the new plan was bought at the web checkout, by a customer of its own
			checkout bool
		}{
			{"renewal off", false, false},
			{"renewal off, new plan at the checkout", false, true},
			{"payment fails", true, false},
			{"payment fails, new plan at the checkout", true, true},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cancelslast-"+server.NewId().String())
			customerId := "cus_" + networkId.String()
			connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
			customerHas := func(subIds ...string) {
				stripeFake.stateLock.Lock()
				defer stripeFake.stateLock.Unlock()
				stripeFake.customers[customerId] = subIds
			}
			sell := func(invoiceId string, start time.Time, end time.Time) string {
				subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
					"metadata": map[string]any{stripeMetadataNetworkId: networkId.String()},
				}))
				_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end), clientSession)
				connect.AssertEqual(t, err, nil)
				return subId
			}
			oldEnd := now.Add(200 * runningPlanTestDay)
			if entry.fails {
				oldEnd = now.Add(-5 * runningPlanTestDay)
			}
			oldId := sell("in_old_"+networkId.String(), oldEnd.Add(-365*runningPlanTestDay), oldEnd)
			customerHas(oldId)
			besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe)
			if entry.fails {
				stripeFake.failRenewal(ctx, networkId, oldId, oldEnd, oldEnd.Add(365*runningPlanTestDay))
			} else {
				stripeFake.setField(oldId, "cancel_at_period_end", true)
			}
			old := stripeFake.sub(oldId)

			newInvoiceId := "in_new_" + networkId.String()
			newId := sell(newInvoiceId, start, end)
			if !entry.checkout {
				customerHas(oldId, newId)
			}
			details, err := SubscriptionDetails(clientSession)
			connect.AssertEqual(t, err, nil)
			if len(details.Subscriptions) != 1 || details.Subscriptions[0].TransactionId != newInvoiceId || !*details.Subscriptions[0].AutoRenew || details.Subscriptions[0].EndTime.Equal(*old.periodEnd()) {
				t.Fatalf("%s: the details name %+v, want the plan bought last", entry.name, details.Subscriptions)
			}
			canceled, err := SubscriptionCancel(&SubscriptionCancelArgs{}, clientSession)
			connect.AssertEqual(t, err, nil)
			if canceled.Error != nil || *canceled.AutoRenew || !stripeFake.sub(newId).CancelAtPeriodEnd {
				t.Fatalf("%s: the cancel answers %+v, and the plan bought last is %+v", entry.name, canceled, stripeFake.sub(newId))
			}
			resumed, err := SubscriptionResume(&SubscriptionCancelArgs{}, clientSession)
			connect.AssertEqual(t, err, nil)
			if resumed.Error != nil || !*resumed.AutoRenew || stripeFake.sub(newId).CancelAtPeriodEnd {
				t.Fatalf("%s: the resume answers %+v, and the plan bought last is %+v", entry.name, resumed, stripeFake.sub(newId))
			}
			connect.AssertEqual(t, stripeFake.sub(oldId), old)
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
	over := &otherPlan{PlanId: "sub_over", over: true}
	for _, entry := range []struct {
		name  string
		plans []*otherPlan
		want  []string
	}{
		{"it is alone", []*otherPlan{bought, boughtAgain}, nil},
		{"beside a running and a waiting one", []*otherPlan{bought, running, boughtAgain, waiting}, []string{"sub_running", "sub_waiting"}},
		{"beside one whose first payment is still being taken", []*otherPlan{paying, bought}, nil},
		{"beside an old one whose renewal failed", []*otherPlan{failing, bought}, []string{"sub_failing"}},
		{"beside one that is over, its last window too", []*otherPlan{over, bought}, []string{"sub_over"}},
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
