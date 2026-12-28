//go:build sidecar_pending

package controller

// The stores' side of a compute plan bought where another bills one, against a fake Stripe, a fake Play and the App
// Store Server API's calls replaced (compute_plan_stores.go; DESIGN-COMPUTE §48.6): a renewal turned off keeps its paid
// days; a next bill is moved once, charging nothing, however often it is asked; one that billed again is not moved from
// there, and the answer names the bill that stands; and Pro lasts as long as the plan. No call reaches a store.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A subscription at the fake Stripe, in status, paid from start until end.
func (self *testComputeRenewFake) subscribe(subscriptionId string, status string, start time.Time, end time.Time) map[string]any {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	object := map[string]any{
		"id": subscriptionId, "object": "subscription", "status": status, "metadata": map[string]any{},
		"items": map[string]any{"object": "list", "data": []any{map[string]any{
			"id": "si_" + subscriptionId, "object": "subscription_item", "current_period_start": start.Unix(), "current_period_end": end.Unix(),
		}}},
	}
	self.subscriptionObjects[subscriptionId] = object
	return object
}

func (self *testComputeRenewFake) updatesOf(subscriptionId string) []map[string]string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	updates := []map[string]string{}
	for _, values := range self.updates[subscriptionId] {
		update := map[string]string{}
		for key := range values {
			update[key] = values.Get(key)
		}
		updates = append(updates, update)
	}
	return updates
}

// Fails unless answer is made as moved says, its next bill at next.
func testPlanMove(t testing.TB, label string, answer *sidecarcontroller.ComputePlanMoveAnswer, err error, moved bool, next time.Time) {
	t.Helper()
	if err != nil || answer.Moved != moved || !answer.NextBillTime.Equal(next) {
		t.Fatalf("%s: %+v %v, want moved %v to %s", label, answer, err, moved, next)
	}
}

// Stripe's renewal is turned off at its period's end and never cancelled, but one that is unpaid, which has no paid day;
// one off, cancelled or gone asks for nothing.
func TestComputePlanStoresStopStripesRenewal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		stores := NewComputeServerPlanStores(nil, instance, &ComputePlayStore{})
		ctx := context.Background()
		start := server.NowUtc().Truncate(time.Second)
		fake.subscribe("sub_synthetic_active", "active", start, start.AddDate(0, 1, 0))
		fake.subscribe("sub_synthetic_moved", "trialing", start, start.AddDate(0, 1, 0))
		fake.subscribe("sub_synthetic_unpaid", "past_due", start, start.AddDate(0, 1, 0))
		fake.subscribe("sub_synthetic_ended", "canceled", start, start.AddDate(0, 1, 0))
		for range 2 {
			for _, subscriptionId := range []string{"sub_synthetic_active", "sub_synthetic_moved", "sub_synthetic_unpaid", "sub_synthetic_ended", "sub_synthetic_gone"} {
				if stop, err := stores.StopRenewal(ctx, sidecarmodel.ComputeMarketStripe, subscriptionId); err != nil || stop != sidecarmodel.ComputeOtherPlanStopDone {
					tb.Fatalf("%s: %v %v", subscriptionId, stop, err)
				}
			}
		}
		for subscriptionId, count := range map[string]int{"sub_synthetic_active": 1, "sub_synthetic_moved": 1, "sub_synthetic_unpaid": 0, "sub_synthetic_ended": 0} {
			updates := fake.updatesOf(subscriptionId)
			if len(updates) != count || (count == 1 && (len(updates[0]) != 1 || updates[0]["cancel_at_period_end"] != "true")) {
				tb.Errorf("%s: %v", subscriptionId, updates)
			}
		}
		if len(fake.cancelled) != 1 || fake.cancelled[0] != "sub_synthetic_unpaid" {
			tb.Errorf("cancelled %v", fake.cancelled)
		}
		// the App Store's is its holder's to end
		if stop, err := stores.StopRenewal(ctx, sidecarmodel.ComputeMarketAppStore, "1000000000000001"); err != nil || stop != sidecarmodel.ComputeOtherPlanStopHolder {
			tb.Errorf("the App Store's: %v %v", stop, err)
		}
		if _, err := stores.StopRenewal(ctx, sidecarmodel.ComputeMarketCrypto, "x"); err == nil {
			tb.Error("a market with no plans turned one off")
		}
	})
}

// Stripe's next bill moves by an unprorated trial under the move's own key, once; asked again it answers the same; a
// second move adds to the first; and a plan that billed again, or that is not paid, is moved nowhere.
func TestComputePlanStoresMoveStripesBill(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		stores := NewComputeServerPlanStores(nil, instance, &ComputePlayStore{})
		ctx := context.Background()
		start := server.NowUtc().Truncate(time.Second).Add(-time.Hour)
		end := start.AddDate(0, 1, 0)
		to := end.Add(18*24*time.Hour + 300*time.Millisecond)
		fake.subscribe("sub_synthetic_plan", "active", start, end)
		move := &sidecarcontroller.ComputePlanMove{Market: sidecarmodel.ComputeMarketStripe, MarketRef: "sub_synthetic_plan", From: end, To: to}
		for range 2 {
			answer, err := stores.MoveNextBill(ctx, move)
			testPlanMove(tb, "the move", answer, err, true, to.Truncate(time.Second))
		}
		updates := fake.updatesOf("sub_synthetic_plan")
		if len(updates) != 1 || len(updates[0]) != 2 || updates[0]["trial_end"] != fmt.Sprint(to.Unix()) || updates[0]["proration_behavior"] != "none" ||
			fake.updateKeyOrder[0] != fmt.Sprintf("compute_plan_move_sub_synthetic_plan_%d_%d", end.Unix(), to.Unix()) {
			tb.Fatalf("Stripe was asked %v under %v", updates, fake.updateKeyOrder)
		}
		further := &sidecarcontroller.ComputePlanMove{Market: move.Market, MarketRef: move.MarketRef, From: to.Truncate(time.Second), To: to.Truncate(time.Second).AddDate(0, 1, 0)}
		answer, err := stores.MoveNextBill(ctx, further)
		testPlanMove(tb, "a second move", answer, err, true, further.To)

		// billed again at end before the move was made: the bill that stands is named
		renewed := end.AddDate(0, 1, 0)
		fake.subscribe("sub_synthetic_renewed", "active", end, renewed)
		answer, err = stores.MoveNextBill(ctx, &sidecarcontroller.ComputePlanMove{Market: move.Market, MarketRef: "sub_synthetic_renewed", From: end, To: to})
		testPlanMove(tb, "a renewed plan", answer, err, false, renewed)
		// and so where the days owed end just where its new period does
		answer, err = stores.MoveNextBill(ctx, &sidecarcontroller.ComputePlanMove{Market: move.Market, MarketRef: "sub_synthetic_renewed", From: end, To: renewed})
		testPlanMove(tb, "a renewed plan of as many days", answer, err, false, renewed)
		if updates := fake.updatesOf("sub_synthetic_renewed"); len(updates) != 0 {
			tb.Fatalf("a renewed plan was changed: %v", updates)
		}
		fake.subscribe("sub_synthetic_unpaid", "past_due", start, end)
		for _, subscriptionId := range []string{"sub_synthetic_unpaid", "sub_synthetic_gone"} {
			if answer, err := stores.MoveNextBill(ctx, &sidecarcontroller.ComputePlanMove{Market: move.Market, MarketRef: subscriptionId, From: end, To: to}); err == nil {
				tb.Errorf("%s was moved: %+v", subscriptionId, answer)
			}
		}
		for _, bad := range []*sidecarcontroller.ComputePlanMove{
			{Market: move.Market, From: end, To: to},
			{Market: move.Market, MarketRef: "sub_synthetic_plan", From: to, To: end},
			{Market: sidecarmodel.ComputeMarketCrypto, MarketRef: "x", From: end, To: to},
		} {
			if answer, err := stores.MoveNextBill(ctx, bad); err == nil {
				tb.Errorf("%+v was moved: %+v", bad, answer)
			}
		}
	})
}

// Play's renewal is turned off as its user would, and its next bill deferred under the etag read, once and by a day at
// the least; one whose renewal is off is not deferred, and lasts longer by our record alone.
func TestComputePlanStoresAtGooglePlay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		store := newTestComputeStoreEnv(tb)
		fake := newTestComputePlayFake(tb)
		instance, _, _ := newTestComputeRenew(tb)
		stores := NewComputeServerPlanStores(nil, instance, newTestComputePlayStore(store, fake))
		ctx := context.Background()
		start := server.NowUtc().Truncate(time.Second)
		end := start.AddDate(0, 1, 0)
		plan := func(token string, renews bool) {
			fake.subscription(token, testComputeMini, "GPA.0000-0000-0000-"+token, start, end, "", "")
			fake.stateLock.Lock()
			defer fake.stateLock.Unlock()
			fake.subscriptions[token]["etag"] = "etag_first"
			fake.subscriptions[token]["lineItems"].([]any)[0].(map[string]any)["autoRenewingPlan"] = map[string]any{"autoRenewEnabled": renews}
		}
		plan("token_synthetic_stop", true)
		plan("token_synthetic_off", false)
		for range 2 {
			for _, token := range []string{"token_synthetic_stop", "token_synthetic_off", "token_synthetic_gone"} {
				if stop, err := stores.StopRenewal(ctx, sidecarmodel.ComputeMarketGooglePlay, token); err != nil || stop != sidecarmodel.ComputeOtherPlanStopDone {
					tb.Fatalf("%s: %v %v", token, stop, err)
				}
			}
		}
		if len(fake.cancels) != 1 || len(fake.cancels["token_synthetic_stop"]) != 1 {
			tb.Fatalf("Play's cancels: %v", fake.cancels)
		}
		if cancellation, _ := fake.cancels["token_synthetic_stop"][0]["cancellationContext"].(map[string]any); cancellation["cancellationType"] != "USER_REQUESTED_STOP_RENEWALS" {
			tb.Fatalf("Play's cancel: %v", fake.cancels["token_synthetic_stop"][0])
		}

		move := func(token string, to time.Time) *sidecarcontroller.ComputePlanMove {
			return &sidecarcontroller.ComputePlanMove{Market: sidecarmodel.ComputeMarketGooglePlay, MarketRef: token, From: end, To: to}
		}
		plan("token_synthetic_plan", true)
		to := end.Add(12*24*time.Hour + 5*time.Second)
		for range 2 {
			answer, err := stores.MoveNextBill(ctx, move("token_synthetic_plan", to))
			testPlanMove(tb, "the move", answer, err, true, to)
		}
		if len(fake.defers["token_synthetic_plan"]) != 1 {
			tb.Fatalf("Play's deferrals: %v", fake.defers["token_synthetic_plan"])
		}
		plan("token_synthetic_hours", true)
		for range 2 {
			answer, err := stores.MoveNextBill(ctx, move("token_synthetic_hours", end.Add(5*time.Hour)))
			testPlanMove(tb, "a few hours", answer, err, true, end.Add(24*time.Hour))
		}
		answer, err := stores.MoveNextBill(ctx, move("token_synthetic_off", to))
		testPlanMove(tb, "a renewal off", answer, err, true, to)
		if len(fake.defers["token_synthetic_off"]) != 0 {
			tb.Fatal("a plan that renews no more was deferred")
		}
		// it renewed before the move
		plan("token_synthetic_renewed", true)
		answer, err = stores.MoveNextBill(ctx, &sidecarcontroller.ComputePlanMove{
			Market: sidecarmodel.ComputeMarketGooglePlay, MarketRef: "token_synthetic_renewed", From: start, To: start.Add(5 * 24 * time.Hour),
		})
		testPlanMove(tb, "a renewed plan", answer, err, false, end)
		if _, err := stores.MoveNextBill(ctx, move("token_synthetic_gone", to)); err == nil {
			tb.Fatal("a plan gone from Play was moved")
		}
	})
}

// The App Store extends by whole days, 90 at the most a call, under an identifier that names the move, at the store the
// purchase was made in; asked again after it was made it answers the same; and one it does not extend is an error.
func TestComputePlanStoresAtTheAppStore(t *testing.T) {
	const originalTransactionId = "1000000000000001"
	ctx := context.Background()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	status, periodStart, periodEnd, environment := computeAppleStatusActive, start, end, "Production"
	requests, sandboxes := []*appleExtendRenewalDateRequest{}, []bool{}
	refused := false
	stores := &ComputeServerPlanStores{
		settings: DefaultComputePlanStoreSettings(),
		appleStatuses: func(ctx context.Context, transactionId string) (*appleSubscriptionStatusesResponse, error) {
			claims := appleTestTransactionClaims(t, server.NewId(), transactionId, testComputeMini, periodStart, periodEnd)
			claims["environment"] = environment
			return appleTestStatuses(t, status, transactionId, claims), nil
		},
		appleExtend: func(ctx context.Context, transactionId string, sandbox bool, request *appleExtendRenewalDateRequest) (*appleExtendRenewalDateResponse, error) {
			requests, sandboxes = append(requests, request), append(sandboxes, sandbox)
			if refused {
				return nil, errors.New("the synthetic store extends no more this year")
			}
			periodEnd = periodEnd.Add(time.Duration(request.ExtendByDays) * 24 * time.Hour)
			return &appleExtendRenewalDateResponse{Success: true, OriginalTransactionId: transactionId, EffectiveDate: periodEnd.UnixMilli()}, nil
		},
	}
	move := &sidecarcontroller.ComputePlanMove{Market: sidecarmodel.ComputeMarketAppStore, MarketRef: originalTransactionId, From: end, To: end.Add(17*24*time.Hour + time.Hour)}
	for range 2 {
		answer, err := stores.MoveNextBill(ctx, move)
		testPlanMove(t, "the move", answer, err, true, end.AddDate(0, 0, 18))
	}
	if len(requests) != 1 || requests[0].ExtendByDays != 18 || requests[0].ExtendReasonCode != 1 || len(requests[0].RequestIdentifier) != 64 || sandboxes[0] {
		t.Fatalf("the App Store was asked %+v, sandbox %v", requests, sandboxes)
	}
	// a year's worth: 90 days now
	periodEnd, environment = end, appleEnvironmentSandbox
	answer, err := stores.MoveNextBill(ctx, &sidecarcontroller.ComputePlanMove{Market: move.Market, MarketRef: move.MarketRef, From: end, To: end.AddDate(1, 0, 0)})
	testPlanMove(t, "a long move", answer, err, true, end.AddDate(0, 0, 90))
	if len(requests) != 2 || requests[1].RequestIdentifier == requests[0].RequestIdentifier || !sandboxes[1] {
		t.Fatalf("the long move asked %+v, sandbox %v", requests, sandboxes)
	}
	// it renewed before the move
	periodStart, periodEnd = end, end.AddDate(0, 1, 0)
	answer, err = stores.MoveNextBill(ctx, move)
	testPlanMove(t, "a renewed plan", answer, err, false, periodEnd)
	periodStart, periodEnd, refused = start, end, true
	if answer, err := stores.MoveNextBill(ctx, move); err == nil || len(requests) != 3 {
		t.Fatalf("a refused extension: %+v after %d requests", answer, len(requests))
	}
	status = 3
	if answer, err := stores.MoveNextBill(ctx, move); err == nil || len(requests) != 3 {
		t.Fatalf("an unpaid plan: %+v after %d requests", answer, len(requests))
	}
	// turned off: nothing is asked, and the alarm's reader makes the move
	status, refused, stores.settings.AppleExtendMaxDayCount = computeAppleStatusActive, false, 0
	if answer, err := stores.MoveNextBill(ctx, move); err == nil || len(requests) != 3 {
		t.Fatalf("extensions off: %+v after %d requests", answer, len(requests))
	}
}

// The plan's Pro is made longer from its paid period's end, once for each end, and ends with a refund of the period; a
// subscription with no paid period grants none.
func TestComputePlanMovePutsProWithIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, _ := newTestComputeRenew(tb)
		stores := NewComputeServerPlanStores(nil, instance, &ComputePlayStore{})
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "compute-plan-moved", server.NewId())
		start := server.NowUtc().Truncate(time.Second)
		end := start.AddDate(0, 1, 0)
		if granted, err := ComputeTierGrantPro(ctx, nil, &ComputeTierProPeriod{
			NetworkId: networkId, Tier: sidecar.ComputeTierMini, StartTime: start, PaidEndTime: end, Grace: 24 * time.Hour,
			TransactionId: "in_synthetic_plan", PurchaseToken: "sub_synthetic_plan",
		}); err != nil || !granted {
			tb.Fatalf("the period's Pro: %t %v", granted, err)
		}
		for _, to := range []time.Time{end.AddDate(0, 0, 9), end.AddDate(0, 0, 9), end.AddDate(0, 0, 40), end} {
			if err := stores.ExtendPro(ctx, networkId, "sub_synthetic_plan", sidecar.ComputeTierMini, to); err != nil {
				tb.Fatal(err)
			}
		}
		if err := stores.ExtendPro(ctx, networkId, "sub_synthetic_other", sidecar.ComputeTierMini, end.AddDate(0, 2, 0)); err != nil {
			tb.Fatal(err)
		}
		renewals := computeTierProTestRenewals(tb, ctx, networkId, model.SubscriptionMarketComputeTier)
		if len(renewals) != 3 {
			tb.Fatalf("the Pro periods %+v", renewals)
		}
		last := start
		for _, renewal := range renewals {
			if !renewal.startTime.Equal(last) || renewal.paidEndTime == nil || renewal.purchaseToken != "sub_synthetic_plan" {
				tb.Fatalf("the Pro periods leave a gap: %+v", renewals)
			}
			last = *renewal.paidEndTime
		}
		if !last.Equal(end.AddDate(0, 0, 40)) {
			tb.Fatalf("Pro lasts until %s", last)
		}
		// a refund of the period ends what it was made longer by as well
		if ended, err := ComputeTierEndPro(ctx, "in_synthetic_plan"); err != nil || len(ended) == 0 || ended[0] != networkId {
			tb.Fatalf("the refund ended %v, %v", ended, err)
		}
		now := server.NowUtc()
		for _, renewal := range computeTierProTestRenewals(tb, ctx, networkId, model.SubscriptionMarketComputeTier) {
			if now.Before(renewal.endTime) {
				tb.Fatalf("a refunded plan's Pro still lasts: %+v", renewal)
			}
		}
	})
}
