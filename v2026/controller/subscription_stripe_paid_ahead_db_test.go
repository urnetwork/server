package controller

// A card plan credited while the network has Pro it already paid for
// (subscription_stripe_paid_ahead.go), against the test database and a synthetic
// Stripe.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

func moveChargeTestPending(ctx context.Context, networkId server.Id) []*MoveStripeRenewalArgs {
	return otherRenewalsTestArgs[MoveStripeRenewalArgs](ctx, moveChargeTestName(), networkId)
}

func moveChargeTestName() string {
	return task.NewTaskTargetWithPost(MoveStripeRenewal, MoveStripeRenewalPost).TargetFunctionName()
}

// Runs the network's one scheduled check as the task worker does, and its post.
func moveChargeTestRun(t testing.TB, ctx context.Context, networkId server.Id) *MoveStripeRenewalResult {
	t.Helper()
	pending := moveChargeTestPending(ctx, networkId)
	if len(pending) != 1 {
		t.Fatalf("%d checks of the next charge are scheduled, want 1", len(pending))
	}
	workerSession := session.Testing_CreateClientSession(ctx, nil)
	result, err := MoveStripeRenewal(pending[0], workerSession)
	connect.AssertEqual(t, err, nil)
	server.Tx(ctx, func(tx server.PgTx) {
		otherRenewalsTestDropInTx(tx, ctx, moveChargeTestName(), networkId)
		server.Raise(MoveStripeRenewalPost(pending[0], result, workerSession, tx))
	})
	return result
}

func cardOtherPlanTestBalance(clientSession *session.ClientSession) *CryptoOtherPlan {
	return otherPlanTestFullBalance(clientSession).CardOtherPlan
}

func paidAheadTestTerm(t testing.TB, ctx context.Context, networkId server.Id, invoiceId string, start time.Time, paidEnd time.Time) {
	t.Helper()
	term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, invoiceId)
	if term == nil || !term.StartTime.Equal(start) || !term.PaidEndTime.Equal(paidEnd) || !term.EndTime.Equal(paidEnd.Add(manualPaymentGracePeriod)) {
		t.Fatalf("the invoice was credited with %+v, want %s to %s", term, start, paidEnd)
	}
}

// Beside each plan the network already paid for, the first card period starts
// where the paid days end, with its whole length; Stripe's next charge moves to
// its end; and the other plan's renewal is turned off, or the balance asks the
// customer to. Before, the period started at once: the days up to the other plan's
// end were paid twice, and both plans renewed.
func TestCardPlanBesideAPaidPlanStartsAfterItAndChargesThen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		states := otherPlanAppleStates(t)
		yes := true
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)
		otherEnd := now.Add(20 * runningPlanTestDay)

		for _, market := range []string{
			model.SubscriptionMarketApple,
			model.SubscriptionMarketGamma,
			model.SubscriptionMarketMonero,
			model.SubscriptionMarketGift,
			"",
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cardahead-"+server.NewId().String())
			wantStart := start
			if market != "" {
				wantStart = otherEnd
				handle := runningPlanWindow(t, ctx, networkId, market, now.Add(-10*runningPlanTestDay), otherEnd, 0, model.UsdToNanoCents(5))
				states[handle] = &subscriptionStoreState{Active: true, AutoRenew: &yes, EndTime: &otherEnd}
			}
			if market == model.SubscriptionMarketGamma {
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanMonthly, model.PriceTierStandard, now)
				})
			}
			invoiceId := "in_" + networkId.String()
			// a payment sheet whose webhook has not marked it done yet
			subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
				"metadata": map[string]any{stripeMetadataNetworkId: networkId.String(), stripeMetadataPaymentSheet: stripePaymentSheetPending},
			}))
			invoice := stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end)
			before := len(stripeFake.changes())
			for range 2 {
				// Stripe delivers it twice
				_, err := stripeHandleInvoicePaid(invoice, clientSession)
				connect.AssertEqual(t, err, nil)
			}
			wantEnd := wantStart.Add(end.Sub(start))
			paidAheadTestTerm(t, ctx, networkId, invoiceId, wantStart, wantEnd)
			connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, wantStart, wantEnd.Add(manualPaymentGracePeriod)), 1)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketStripe), 1)

			if market == "" {
				connect.AssertEqual(t, len(moveChargeTestPending(ctx, networkId)), 0)
				connect.AssertEqual(t, besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe).Again, time.Duration(0))
				connect.AssertEqual(t, len(stripeFake.changes()), before)
				connect.AssertEqual(t, cardOtherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
				continue
			}
			connect.AssertEqual(t, moveChargeTestRun(t, ctx, networkId).Again, otherRenewalCheckMax)
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{fmt.Sprintf("%s charge at %d", subId, wantEnd.Unix())})
			sub := stripeFake.sub(subId)
			connect.AssertEqual(t, sub.periodEnd().Equal(wantEnd), true)
			connect.AssertEqual(t, stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd), invoiceId)
			connect.AssertEqual(t, sub.Metadata[stripeMetadataPaymentSheet], stripePaymentSheetAttached)
			// Stripe's $0 invoice for the move credits nothing
			_, err := stripeHandleInvoicePaid(stripeFake.bill("in_move_"+networkId.String(), subId, "subscription_update", 0, now, wantEnd), clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketStripe), 1)
			// the next check has nothing to change
			connect.AssertEqual(t, moveChargeTestRun(t, ctx, networkId).Again, otherRenewalCheckMax)
			connect.AssertEqual(t, len(stripeFake.changes()), before+1)

			// the other plan
			result := besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketStripe)
			said := cardOtherPlanTestBalance(clientSession)
			connect.AssertEqual(t, otherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
			switch market {
			case model.SubscriptionMarketApple:
				connect.AssertEqual(t, result.Again, otherRenewalCheckMin)
				if said == nil || said.Store != market || said.RenewalOff || !said.EndTime.Equal(otherEnd) {
					t.Fatalf("beside an App Store plan the balance says %+v", said)
				}
				// the customer cancels it there
				otherPlanRenewalChanged(ctx, networkId, market, "", false)
				connect.AssertEqual(t, cardOtherPlanTestBalance(clientSession), (*CryptoOtherPlan)(nil))
			case model.SubscriptionMarketGamma:
				connect.AssertEqual(t, gammaAccountRenews(model.GetGammaAccount(ctx, networkId)), false)
				if said == nil || said.Store != market || !said.RenewalOff {
					t.Fatalf("beside a Gamma plan the balance says %+v", said)
				}
			default:
				connect.AssertEqual(t, said, (*CryptoOtherPlan)(nil))
			}
		}
	})
}

// The App Store plan the customer kept renewed once more before the card's next
// charge, so that charge buys the days after it. The first charge after a free
// trial does too. An ordinary renewal and a free trial's first invoice start with
// their own period and turn nothing off. Before, every charge started with its own
// period.
func TestCardChargeAfterDaysWithoutAChargeWaitsForPaidDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)
		appleEnd := now.Add(12 * runningPlanTestDay)

		for _, entry := range []struct {
			name          string
			billingReason string
			total         int
			trialEnd      time.Time
			paidAhead     bool
			waits         bool
		}{
			{"the charge after days paid ahead", stripeBillingReasonSubscriptionCycle, 500, start, true, true},
			{"the first charge after a free trial", stripeBillingReasonSubscriptionCycle, 4000, start, false, true},
			{"an ordinary renewal", stripeBillingReasonSubscriptionCycle, 500, now.Add(-90 * runningPlanTestDay), true, false},
			{"a free trial's first invoice", stripeInvoiceBillingReasonSubscriptionCreate, 0, end, false, false},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cardagain-"+server.NewId().String())
			runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, now.Add(-18*runningPlanTestDay), appleEnd, 0, model.UsdToNanoCents(5))
			metadata := map[string]any{stripeMetadataNetworkId: networkId.String()}
			if entry.paidAhead {
				metadata[stripeMetadataPaidAhead] = stripePaidAheadValue(entry.trialEnd.Unix(), "in_before")
			}
			invoiceId := "in_" + networkId.String()
			subId := stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{"metadata": metadata, "trial_end": entry.trialEnd.Unix()}))
			before := len(stripeFake.changes())
			_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, entry.billingReason, entry.total, start, end), clientSession)
			connect.AssertEqual(t, err, nil)

			wantStart := start
			if entry.waits {
				wantStart = appleEnd
			}
			wantEnd := wantStart.Add(end.Sub(start))
			term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, invoiceId)
			if term == nil || !term.StartTime.Equal(wantStart) || !term.PaidEndTime.Equal(wantEnd) {
				t.Fatalf("%s was credited with %+v, want %s to %s", entry.name, term, wantStart, wantEnd)
			}
			if !entry.waits {
				connect.AssertEqual(t, len(moveChargeTestPending(ctx, networkId)), 0)
				connect.AssertEqual(t, len(besidePlanTestPending(ctx, networkId)), 0)
				continue
			}
			connect.AssertEqual(t, len(besidePlanTestPending(ctx, networkId)), 1)
			moveChargeTestRun(t, ctx, networkId)
			connect.AssertEqual(t, stripeFake.changes()[before:], []string{fmt.Sprintf("%s charge at %d", subId, wantEnd.Unix())})
			sub := stripeFake.sub(subId)
			connect.AssertEqual(t, stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd), invoiceId)
		}
	})
}

// The plan before a waiting card period ends early, as for a refund: the hourly
// reconciliation starts the period now, and the next check moves Stripe's charge
// up with it. A plan the customer canceled still ends with its period, a refunded
// period moves nothing, and a move Stripe refuses is tried again, and recorded for
// an operator after an hour.
func TestCardChargeFollowsItsWaitingPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		stripeFake := installOtherPlanStripe(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-time.Minute), now.Add(30*runningPlanTestDay)
		appleEnd := now.Add(20 * runningPlanTestDay)
		sell := func(name string, canceled bool) (networkId server.Id, subId string, invoiceId string) {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, name)
			runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, now.Add(-10*runningPlanTestDay), appleEnd, 0, model.UsdToNanoCents(5))
			invoiceId = "in_" + networkId.String()
			subId = stripeFake.set(invoiceId, otherPlanTestSub("active", end, map[string]any{
				"cancel_at_period_end": canceled,
				"metadata":             map[string]any{stripeMetadataNetworkId: networkId.String()},
			}))
			_, err := stripeHandleInvoicePaid(stripeFake.bill(invoiceId, subId, stripeInvoiceBillingReasonSubscriptionCreate, 500, start, end), clientSession)
			connect.AssertEqual(t, err, nil)
			return
		}
		events := func(networkId server.Id) int {
			return gammaDbCount(t, ctx, `SELECT COUNT(*) FROM payment_reconciliation_event WHERE network_id = $1 AND action = $2 AND store = $3`,
				networkId, model.PaymentReconcileActionOtherRenewalLeftOn, model.SubscriptionMarketStripe)
		}

		networkId, subId, invoiceId := sell("cardfollows", true)
		moveChargeTestRun(t, ctx, networkId)
		connect.AssertEqual(t, stripeFake.sub(subId).periodEnd().Equal(appleEnd.Add(end.Sub(start))), true)
		connect.AssertEqual(t, stripeFake.sub(subId).CancelAtPeriodEnd, true)
		cryptoDbExec(ctx, `UPDATE subscription_renewal SET end_time = $2, paid_end_time = $2 WHERE network_id = $1 AND market = $3`, networkId, now, model.SubscriptionMarketApple)
		connect.AssertEqual(t, model.RebaseQueuedGiftYears(ctx, server.NowUtc())[networkId], 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, invoiceId)
		connect.AssertEqual(t, term.PaidEndTime.Sub(term.StartTime), end.Sub(start))
		connect.AssertEqual(t, moveChargeTestRun(t, ctx, networkId).Again, time.Duration(0))
		connect.AssertEqual(t, len(moveChargeTestPending(ctx, networkId)), 0)
		charge := *stripeFake.sub(subId).periodEnd()
		if charge.Before(term.PaidEndTime) || term.PaidEndTime.Add(time.Second).Before(charge) {
			t.Fatalf("the next charge is at %s, want the paid end %s", charge, term.PaidEndTime)
		}
		connect.AssertEqual(t, stripeFake.sub(subId).CancelAtPeriodEnd, true)

		networkId, _, invoiceId = sell("cardrefunded", false)
		before := len(stripeFake.changes())
		cryptoDbExec(ctx, `UPDATE subscription_renewal SET end_time = $2 WHERE network_id = $1 AND transaction_id = $3`, networkId, now, invoiceId)
		connect.AssertEqual(t, moveChargeTestRun(t, ctx, networkId).Again, time.Duration(0))
		connect.AssertEqual(t, len(stripeFake.changes()), before)

		networkId, subId, _ = sell("cardrefusedmove", false)
		stripeFake.setRefuse(true)
		connect.AssertEqual(t, moveChargeTestRun(t, ctx, networkId).Again, otherRenewalCheckMin)
		connect.AssertEqual(t, events(networkId), 0)
		late := *moveChargeTestPending(ctx, networkId)[0]
		late.CreditTime = now.Add(-2 * time.Hour)
		for range 2 {
			result, err := MoveStripeRenewal(&late, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, 0 < result.Again && result.Again <= otherRenewalRetryMax, true)
			connect.AssertEqual(t, events(networkId), 1)
		}
		stripeFake.setRefuse(false)
		connect.AssertEqual(t, moveChargeTestRun(t, ctx, networkId).Again, otherRenewalCheckMax)
		connect.AssertEqual(t, stripeFake.sub(subId).periodEnd().Equal(appleEnd.Add(end.Sub(start))), true)
	})
}

// The customer cancels a card plan at once, inside a paid period that started
// later than Stripe's: the reconciliation keeps the period, as it keeps any paid
// one. The reconciler knew only periods that start with Stripe's, and ended it.
func TestPaymentReconcileKeepsACardPeriodThatWaited(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		start, end := now.Add(-40*runningPlanTestDay), now.Add(-10*runningPlanTestDay)
		appleEnd := now.Add(-5 * runningPlanTestDay)
		networkId, _, _ := cryptoDbTestNetwork(t, ctx, "cardwaitedcancel")
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketApple, now.Add(-45*runningPlanTestDay), appleEnd, 0, model.UsdToNanoCents(5))
		invoiceId, chargeId := "in_synthetic_waited", "ch_synthetic_waited"
		credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeInvoiceBillingReasonSubscriptionCreate, start, end, model.UsdToNanoCents(5))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		wantEnd := appleEnd.Add(end.Sub(start))
		paidAheadTestTerm(t, ctx, networkId, invoiceId, appleEnd, wantEnd)
		stripeEnv.fullInvoices[invoiceId] = stripeTestCanceledInvoice(invoiceId, "sub_of_"+invoiceId, networkId, start, end, "cancellation_requested", 500, chargeId)
		stripeEnv.charges[chargeId] = stripeTestCharge(chargeId, 500, 0, false)

		result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, 0)
		connect.AssertEqual(t, result.Errors, 0)
		paidAheadTestTerm(t, ctx, networkId, invoiceId, appleEnd, wantEnd)
	})
}

// The app reports a purchase after the server moved its next charge. Stripe's
// latest invoice is then the $0 one of the move, and the report still credits the
// paid one. Before, it asked the $0 invoice.
func TestPurchaseReportAfterAMovedChargeCreditsThePaidInvoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		fake := newStripeVerifyDbFake(t)
		now := server.NowUtc().Truncate(time.Second)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cardreportmoved")
		chargeAt := now.Add(50 * runningPlanTestDay).Unix()
		metadata := map[string]any{stripeMetadataPaymentSheet: stripePaymentSheetAttached, stripeMetadataPaidAhead: stripePaidAheadValue(chargeAt, "in_paid")}
		fake.setPaidSubscription("sub_moved", "in_paid", networkId, "trialing", 500, metadata, now)
		fake.setPaidSubscription("sub_moved", "in_zero", networkId, "trialing", 0, metadata, now)
		fake.stateLock.Lock()
		fake.subscriptions["sub_moved"]["trial_end"] = chargeAt
		fake.invoices["in_zero"]["billing_reason"] = "subscription_update"
		fake.stateLock.Unlock()

		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_moved"}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error == nil, true)
		ledger, renewals := stripeVerifyDbCounts(t, ctx, networkId, "in_paid")
		connect.AssertEqual(t, []int{ledger, renewals}, []int{1, 1})
		ledger, renewals = stripeVerifyDbCounts(t, ctx, networkId, "in_zero")
		connect.AssertEqual(t, []int{ledger, renewals}, []int{0, 0})
	})
}

// The charge after a free trial is the trial's conversion; the one after days paid
// ahead is an ordinary renewal.
func TestChargeAfterDaysPaidAheadIsNoTrialConversion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		trialEnd := server.NowUtc().Add(-time.Minute).Unix()
		for paidAhead, want := range map[string]bool{"": true, stripePaidAheadValue(trialEnd, "in_paid"): false} {
			networkId, _, _ := cryptoDbTestNetwork(t, ctx, "cardconversion-"+server.NewId().String())
			stripeRecordTrialOutcomeForInvoice(ctx, &stripe.Subscription{
				ID:       "sub_synthetic",
				Status:   stripe.SubscriptionStatusActive,
				TrialEnd: trialEnd,
				Metadata: map[string]string{stripeMetadataNetworkId: networkId.String(), stripeMetadataPlan: model.PlanYearly, stripeMetadataPaidAhead: paidAhead},
			}, &StripeEventInvoiceObject{Id: "in_synthetic", Total: 4000})
			connect.AssertEqual(t, model.HasOnboardingEvent(ctx, networkId, model.EventTrialConverted), want)
		}
	})
}
