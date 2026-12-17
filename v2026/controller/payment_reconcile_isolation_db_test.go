// One purchase's failure in the hourly payment reconciliation is that
// purchase's error, never its leg's. Before, a panic in one purchase unwound
// the whole store: the Google Play renewal leg wrote no checkpoint past the
// purchase, so every later run restarted its cycle and died at the same
// purchase, and the purchases after it were never re-checked. On Main from
// 2026-11-07 that purchase was an expired one whose renewal window held many
// open hold rows (the end then failed on subscription_renewal_pkey). The
// tests fault one purchase with paymentReconcilePurchaseFault and check that
// the next purchase of the same leg is still reconciled, and that the fault
// is recorded against its purchase and holds the store's watermark like any
// error. The last test reconciles the shape Main held: an expired Play trial
// whose window has its credit and many open holds.
package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Faults the purchase with the given evidence in the given store for the
// test, and restores the hook on cleanup.
func faultReconcilePurchase(t testing.TB, store string, evidence string) {
	t.Helper()
	previous := paymentReconcilePurchaseFault
	paymentReconcilePurchaseFault = func(faultStore string, faultEvidence string) {
		if faultStore == store && faultEvidence == evidence {
			panic(fmt.Sprintf("synthetic fault in %s", evidence))
		}
	}
	t.Cleanup(func() { paymentReconcilePurchaseFault = previous })
}

// The run's error events of the store whose evidence is the faulted
// purchase and that record a panic.
func countReconcilePanicEvents(events []*model.PaymentReconciliationEvent, store string, evidence string) int {
	count := 0
	for _, event := range events {
		if event.Store == store && event.Action == model.PaymentReconcileActionError && event.Evidence == evidence && event.Details["panic"] != nil {
			count += 1
		}
	}
	return count
}

// Google Play: the first purchase of the cycle panics; the second, a renewal
// Play charged whose notification never arrived, is credited in the same run,
// once. The fault is the first purchase's error event and holds the store's
// watermark. Before the fix the panic ended the leg at the first purchase and
// nothing was credited.
func TestPaymentReconcilePlayPanicInOnePurchaseReachesTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		playEnv := newPlayPollTestEnv(t)
		previousHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

		now := server.NowUtc().Truncate(time.Second)
		day := 24 * time.Hour

		// the cycle walks purchases in token order: the faulted one first
		faultedNetworkId := newPlayPollTestNetwork(ctx, "isolation-faulted")
		faultedToken := "synthetic-isolation-a-faulted"
		faultedStart := now.Add(-10 * day)
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          faultedNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          faultedStart,
			EndTime:            now.Add(20 * day),
			PurchaseToken:      faultedToken,
			SubscriptionMarket: model.SubscriptionMarketGoogle,
		}), nil)
		playEnv.subscriptions[faultedToken] = playTestSubscription(faultedNetworkId, playPollTestProProductId, faultedStart, now.Add(20*day))
		faultReconcilePurchase(t, model.SubscriptionMarketGoogle, faultedToken)

		// a month credited, then a renewal Play charged with no notification
		missedNetworkId := newPlayPollTestNetwork(ctx, "isolation-missed")
		missedToken := "synthetic-isolation-b-missed"
		missedStart := now.Add(-35 * day)
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          missedNetworkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          missedStart,
			EndTime:            now.Add(-5 * day),
			NetRevenue:         model.UsdToNanoCents(3.5),
			PurchaseToken:      missedToken,
			SubscriptionMarket: model.SubscriptionMarketGoogle,
		}), nil)
		missedExpiry := now.Add(25 * day)
		missed := playTestSubscription(missedNetworkId, playPollTestProProductId, missedStart, missedExpiry)
		missed.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		playEnv.subscriptions[missedToken] = missed
		connect.AssertEqual(t, model.IsProNetwork(ctx, missedNetworkId), false)

		priorWatermark := now.Add(-6 * time.Hour)
		connect.AssertEqual(t, model.SetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle, priorWatermark), nil)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		if result.Credited != 1 || !model.IsProNetwork(ctx, missedNetworkId) {
			t.Fatalf("a panic in one Play purchase left the next uncredited: credited %d, Pro %v", result.Credited, model.IsProNetwork(ctx, missedNetworkId))
		}
		connect.AssertEqual(t, countReconcileEvents(events, model.SubscriptionMarketGoogle, model.PaymentReconcileActionCredited), 1)
		connect.AssertEqual(t, countReconcilePanicEvents(events, model.SubscriptionMarketGoogle, faultedToken), 1)
		connect.AssertEqual(t, result.Errors, 1)
		watermark, ok := model.GetPaymentReconcileWatermark(ctx, model.SubscriptionMarketGoogle)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, watermark.Equal(priorWatermark), true)

		// the next run credits nothing twice, and still records the fault
		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Credited, 0)
		events = model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcilePanicEvents(events, model.SubscriptionMarketGoogle, faultedToken), 1)
	})
}

// Stripe's open renewals: the first pair of the cycle panics; the second, a
// subscription Stripe canceled, still ends in the same run.
func TestPaymentReconcileStripeRenewalPanicInOnePurchaseReachesTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc()
		start := now.Add(-30 * 24 * time.Hour).Truncate(time.Second)
		periodEnd := start.Add(365 * 24 * time.Hour)

		// the cycle walks (network, invoice) pairs in network order: ids are
		// time ordered, so the faulted network, made first, comes first
		faultedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, faultedNetworkId, "synthetic-isolation-stripe-faulted", server.NewId())
		faultedInvoiceId := "in_synthetic_isolation_faulted"
		credited, err := stripeCreditInvoicePaid(ctx, faultedNetworkId, faultedInvoiceId, model.UsdToNanoCents(28.0), start, periodEnd.Add(SubscriptionGracePeriod))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[faultedInvoiceId] = stripeTestFullInvoice(faultedInvoiceId, "sub_synthetic_isolation_faulted", faultedNetworkId, start, periodEnd, "active", false)
		faultReconcilePurchase(t, model.SubscriptionMarketStripe, faultedInvoiceId)

		canceledNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, canceledNetworkId, "synthetic-isolation-stripe-canceled", server.NewId())
		canceledInvoiceId := "in_synthetic_isolation_canceled"
		credited, err = stripeCreditInvoicePaid(ctx, canceledNetworkId, canceledInvoiceId, model.UsdToNanoCents(28.0), start, periodEnd.Add(SubscriptionGracePeriod))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)
		stripeEnv.fullInvoices[canceledInvoiceId] = stripeTestFullInvoice(canceledInvoiceId, "sub_synthetic_isolation_canceled", canceledNetworkId, start, periodEnd, "canceled", false)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		after := server.NowUtc()
		if canceledEnd := renewalEndTimeFor(t, ctx, canceledNetworkId, model.SubscriptionMarketStripe, canceledInvoiceId, ""); canceledEnd.After(after) {
			t.Fatalf("a panic in one Stripe renewal left the next open until %s", canceledEnd)
		}
		connect.AssertEqual(t, result.Ended, 1)
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcilePanicEvents(events, model.SubscriptionMarketStripe, faultedInvoiceId), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, faultedNetworkId), true)
	})
}

// The App Store: the newest renewal panics; the next network's subscription,
// which the App Store reports expired, still ends in the same run.
func TestPaymentReconcileApplePanicInOnePurchaseReachesTheNext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		setResponse := appleStatusResponseFixture(t)
		now := server.NowUtc().Truncate(time.Millisecond)

		// the leg reads the renewals newest window end first: the faulted
		// one ends later
		faultedNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, faultedNetworkId, "synthetic-isolation-apple-faulted", server.NewId())
		faultedTransactionId := "synthetic-isolation-apple-faulted-transaction"
		appleTestCredit(t, ctx, faultedNetworkId, faultedTransactionId, "supporter_monthly", now.Add(-24*time.Hour), now.Add(29*24*time.Hour))
		faultReconcilePurchase(t, model.SubscriptionMarketApple, faultedTransactionId)

		expiredNetworkId := server.NewId()
		model.Testing_CreateNetwork(ctx, expiredNetworkId, "synthetic-isolation-apple-expired", server.NewId())
		appleTestCredit(t, ctx, expiredNetworkId, "synthetic-isolation-apple-expired-transaction", "supporter_monthly", now.Add(-48*time.Hour), now.Add(28*24*time.Hour))

		// every subscription the fake store knows has expired
		setResponse(`{"data":[{"lastTransactions":[{"status":2}]}]}`)

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		if result.Ended != 1 || model.IsProNetwork(ctx, expiredNetworkId) {
			t.Fatalf("a panic in one App Store renewal left the next open: ended %d, Pro %v", result.Ended, model.IsProNetwork(ctx, expiredNetworkId))
		}
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, countReconcilePanicEvents(events, model.SubscriptionMarketApple, faultedTransactionId), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, faultedNetworkId), true)
	})
}

// The shape Main held from 2026-12-06: a Play trial that ended unpaid, whose
// renewal window holds its credit and a hold row per poll and run since the
// trial ended. Play reports it expired. The reconciler ends it: one row of
// the window ends now, its holds are gone, the network is no longer Pro, and
// the run records no error. The code before the hold-row fix failed this end
// on subscription_renewal_pkey on every run.
func TestPaymentReconcilePlayEndsAnExpiredTrialWithManyOpenHolds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, reconcileTestProByteCount)
		defer disableAllReconcileStores(t)()
		playEnv := newPlayPollTestEnv(t)
		previousHasCredentials := playReconcileHasCredentials
		playReconcileHasCredentials = func() bool { return true }
		t.Cleanup(func() { playReconcileHasCredentials = previousHasCredentials })

		now := server.NowUtc().Truncate(time.Microsecond)
		networkId := newPlayPollTestNetwork(ctx, "isolation-many-holds")
		purchaseToken := "synthetic-isolation-many-holds"
		startTime := now.Add(-16 * 24 * time.Hour)

		// the trial's credit, its paid end two days ago and its grace day
		paidEndTime := now.Add(-2 * 24 * time.Hour)
		revenue := model.UsdToNanoCents(3.5)
		ends := []time.Time{paidEndTime.Add(SubscriptionGracePeriod)}
		// a hold per poll and run since, each a day past the moment it was
		// written: the first few already over, most still open, and the last
		// at Play's latest moved expiry, as Main held them
		for i := 0; i < 21; i += 1 {
			ends = append(ends, now.Add(time.Duration(i)*70*time.Minute-3*time.Hour+time.Duration(i)*time.Millisecond))
		}
		ends = append(ends, now.Add(5*24*time.Hour))
		for i, endTime := range ends {
			renewal := &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          startTime,
				EndTime:            endTime,
				PurchaseToken:      purchaseToken,
				SubscriptionMarket: model.SubscriptionMarketGoogle,
			}
			if i == 0 {
				renewal.NetRevenue = revenue
				renewal.PaidEndTime = &paidEndTime
			}
			connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, renewal), nil)
			model.AddTransferBalance(ctx, &model.TransferBalance{
				NetworkId:         networkId,
				StartTime:         startTime,
				EndTime:           endTime,
				SubsidyNetRevenue: renewal.NetRevenue,
				PurchaseToken:     purchaseToken,
				Pro:               true,
			})
		}
		model.UpdateProNetwork(ctx, networkId)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)

		expired := playTestSubscription(networkId, playPollTestProProductId, startTime, now.Add(-26*time.Hour))
		expired.SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"
		expired.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		playEnv.subscriptions[purchaseToken] = expired

		result, err := RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 1)
		// nothing of the purchase is open or Pro, and the credit keeps its
		// revenue and paid end; the holds that had already ended stay ended
		if model.IsProNetwork(ctx, networkId) {
			t.Fatal("the expired trial left the network Pro")
		}
		if count := countActivePlayRenewals(t, ctx, networkId, purchaseToken); count != 0 {
			t.Fatalf("%d renewals of the expired trial still open, want none", count)
		}
		credits := 0
		for _, row := range playHoldRowsWindow(t, ctx, networkId, purchaseToken, startTime) {
			if server.NowUtc().Before(row.endTime) {
				t.Fatalf("a row of the window still ends in the future: %s", playHoldRowsString([]playHoldRowsRow{row}))
			}
			if row.netRevenue == revenue && row.paidEndTime != nil {
				credits += 1
			}
		}
		connect.AssertEqual(t, credits, 1)

		// a second run finds nothing left to end
		result, err = RunPaymentReconciliation(reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Errors, 0)
		connect.AssertEqual(t, result.Ended, 0)
	})
}
