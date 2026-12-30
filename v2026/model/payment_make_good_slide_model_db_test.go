package model

// Database-backed tests of the make-good slide (payment_make_good_slide_model.go)
// at the shared end core every refund, dispute and revocation goes through
// (endReconciledEntitlementInTx). A make-good stacked after a paid window the
// end cuts short slides up to close the gap, and no further: never before the
// end, never over another paid window. Before the slide it kept its start, and
// the network was out of Pro until then (owner, 2026-12-10: "Slide it to start
// now"). Needs the test database (server.DefaultTestEnv). Every network and
// transaction is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A paid window of transactionId in the market, as the store's credit writes
// it: from startTime, paid to paidEndTime, its end the market's grace later,
// with its Pro marker.
func makeGoodSlideTestPaid(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionId string,
	startTime time.Time,
	paidEndTime time.Time,
	grace time.Duration,
) {
	seedEndWindowTestRows(t, ctx, networkId, market, "", transactionId, startTime, []endWindowTestRow{
		{endTime: paidEndTime.Add(grace), paidEndTime: &paidEndTime, netRevenue: UsdToNanoCents(5.0)},
	})
}

// A make-good as bringyourctl upgrade-plan stacks it: a manual supporter
// renewal with no revenue, paid for days from startTime, Pro a day past that.
func makeGoodSlideTestMakeGood(t testing.TB, ctx context.Context, networkId server.Id, startTime time.Time, days int) {
	paidEndTime := startTime.Add(time.Duration(days) * 24 * time.Hour)
	if err := AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          startTime,
		EndTime:            paidEndTime.Add(24 * time.Hour),
		NetRevenue:         0,
		SubscriptionMarket: SubscriptionMarketManual,
		PaidEndTime:        &paidEndTime,
	}); err != nil {
		t.Fatal(err)
	}
}

// One manual window of a network: its start, paid end and end.
type makeGoodSlideTestWindow struct {
	startTime   time.Time
	paidEndTime time.Time
	endTime     time.Time
}

// The network's manual supporter windows, oldest start first.
func makeGoodSlideTestMakeGoods(t testing.TB, ctx context.Context, networkId server.Id) []makeGoodSlideTestWindow {
	windows := []makeGoodSlideTestWindow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT start_time, paid_end_time, end_time
			FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3
			ORDER BY start_time, end_time
			`,
			networkId,
			SubscriptionTypeSupporter,
			SubscriptionMarketManual,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				window := makeGoodSlideTestWindow{}
				server.Raise(result.Scan(&window.startTime, &window.paidEndTime, &window.endTime))
				windows = append(windows, window)
			}
		})
	})
	return windows
}

// Checks one make-good's window: it starts at startTime, paid for days, Pro a
// day past that.
func assertMakeGoodSlideTestWindow(t testing.TB, name string, window makeGoodSlideTestWindow, startTime time.Time, days int) {
	t.Helper()
	paidEndTime := startTime.Add(time.Duration(days) * 24 * time.Hour)
	if !window.startTime.Equal(startTime) || !window.paidEndTime.Equal(paidEndTime) || !window.endTime.Equal(paidEndTime.Add(24*time.Hour)) {
		t.Fatalf(
			"%s: the make-good runs %s to %s (Pro to %s), want %s to %s (Pro to %s)",
			name,
			window.startTime.Format(time.RFC3339),
			window.paidEndTime.Format(time.RFC3339),
			window.endTime.Format(time.RFC3339),
			startTime.Format(time.RFC3339),
			paidEndTime.Format(time.RFC3339),
			paidEndTime.Add(24*time.Hour).Format(time.RFC3339),
		)
	}
}

// A refund cuts a card window short: the make-good stacked after it, and a
// second one stacked after the first, slide up to start at the refund, back
// to back, each keeping its length. The first's cycle is granted at once, so
// the network stays Pro.
func TestEndReconciledEntitlementSlidesAStackedMakeGood(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingSetProData(t, 10*Tib)
		now := testingProCycleClock()

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "make-good-slide", server.NewId())
		invoiceId := "in_make_good_slide_" + server.NewId().String()
		paidEndTime := now.Add(20 * 24 * time.Hour)
		makeGoodSlideTestPaid(t, ctx, networkId, SubscriptionMarketStripe, invoiceId, now.Add(-10*24*time.Hour), paidEndTime, 30*24*time.Hour)
		if !testingGrantProCycle(ctx, networkId, now.Add(-time.Hour)) {
			t.Fatal("no grant for the paid window")
		}
		makeGoodSlideTestMakeGood(t, ctx, networkId, paidEndTime, 365)
		makeGoodSlideTestMakeGood(t, ctx, networkId, paidEndTime.Add(365*24*time.Hour), 30)

		ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketStripe, []string{invoiceId}, now)
		if err != nil || !ended {
			t.Fatalf("the refund ended nothing: %t %v", ended, err)
		}
		makeGoods := makeGoodSlideTestMakeGoods(t, ctx, networkId)
		if len(makeGoods) != 2 {
			t.Fatalf("%d make-goods, want 2", len(makeGoods))
		}
		assertMakeGoodSlideTestWindow(t, "the first make-good", makeGoods[0], now, 365)
		assertMakeGoodSlideTestWindow(t, "the second make-good", makeGoods[1], now.Add(365*24*time.Hour), 30)
		if !IsProNetworkFresh(ctx, networkId) {
			t.Fatal("not Pro after the refund: the make-good left a gap")
		}
		rows := testingProCycleGrantedRows(t, ctx, networkId)
		if len(rows) != 2 {
			t.Fatalf("%d cycle grants, want the refunded one and the make-good's first", len(rows))
		}
		assertProCycleGrant(t, "the make-good's first cycle", rows[1], now, addProCycleMonths(now, 1), 10*Tib)

		// a second delivery of the refund ends and slides nothing more
		ended, err = EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketStripe, []string{invoiceId}, now.Add(time.Minute))
		if err != nil || ended {
			t.Fatalf("the second delivery ended something: %t %v", ended, err)
		}
		makeGoods = makeGoodSlideTestMakeGoods(t, ctx, networkId)
		assertMakeGoodSlideTestWindow(t, "the first make-good again", makeGoods[0], now, 365)
	})
}

// A make-good slides only to close the gap the end left: to the paid end of
// another window that still covers part of it, never over that window. When
// that window is refunded too, the make-good slides on to its refund.
func TestEndReconciledEntitlementSlidesAMakeGoodToTheCoverBeforeIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingSetProData(t, 10*Tib)
		now := testingProCycleClock()

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "make-good-slide-cover", server.NewId())
		invoiceId := "in_make_good_slide_cover_" + server.NewId().String()
		cardPaidEndTime := now.Add(20 * 24 * time.Hour)
		makeGoodSlideTestPaid(t, ctx, networkId, SubscriptionMarketStripe, invoiceId, now.Add(-10*24*time.Hour), cardPaidEndTime, 30*24*time.Hour)
		appleTransactionId := "synthetic-make-good-slide-apple-" + server.NewId().String()
		applePaidEndTime := now.Add(8 * 24 * time.Hour)
		makeGoodSlideTestPaid(t, ctx, networkId, SubscriptionMarketApple, appleTransactionId, now.Add(-22*24*time.Hour), applePaidEndTime, 24*time.Hour)
		makeGoodSlideTestMakeGood(t, ctx, networkId, cardPaidEndTime, 365)

		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketStripe, []string{invoiceId}, now); err != nil || !ended {
			t.Fatalf("the refund ended nothing: %t %v", ended, err)
		}
		makeGoods := makeGoodSlideTestMakeGoods(t, ctx, networkId)
		assertMakeGoodSlideTestWindow(t, "after the card refund", makeGoods[0], applePaidEndTime, 365)

		refundedAt := now.Add(time.Hour)
		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, networkId, SubscriptionMarketApple, []string{appleTransactionId}, refundedAt); err != nil || !ended {
			t.Fatalf("the App Store refund ended nothing: %t %v", ended, err)
		}
		makeGoods = makeGoodSlideTestMakeGoods(t, ctx, networkId)
		assertMakeGoodSlideTestWindow(t, "after the App Store refund", makeGoods[0], refundedAt, 365)
	})
}

// Kept in place: a make-good another paid window still covers up to (the end
// leaves no gap before it), and one that starts inside the cut window's paid
// period (it was not stacked after that window).
func TestEndReconciledEntitlementKeepsAMakeGoodNotStackedAfterTheEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testingSetProData(t, 10*Tib)
		now := testingProCycleClock()

		coveredId := server.NewId()
		Testing_CreateNetwork(ctx, coveredId, "make-good-slide-covered", server.NewId())
		coveredInvoiceId := "in_make_good_slide_covered_" + server.NewId().String()
		makeGoodSlideTestPaid(t, ctx, coveredId, SubscriptionMarketStripe, coveredInvoiceId, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), 30*24*time.Hour)
		applePaidEndTime := now.Add(40 * 24 * time.Hour)
		makeGoodSlideTestPaid(t, ctx, coveredId, SubscriptionMarketApple, "synthetic-make-good-slide-kept-"+server.NewId().String(), now.Add(-20*24*time.Hour), applePaidEndTime, 24*time.Hour)
		makeGoodSlideTestMakeGood(t, ctx, coveredId, applePaidEndTime, 365)
		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, coveredId, SubscriptionMarketStripe, []string{coveredInvoiceId}, now); err != nil || !ended {
			t.Fatalf("the refund ended nothing: %t %v", ended, err)
		}
		assertMakeGoodSlideTestWindow(t, "covered", makeGoodSlideTestMakeGoods(t, ctx, coveredId)[0], applePaidEndTime, 365)

		insideId := server.NewId()
		Testing_CreateNetwork(ctx, insideId, "make-good-slide-inside", server.NewId())
		insideInvoiceId := "in_make_good_slide_inside_" + server.NewId().String()
		makeGoodSlideTestPaid(t, ctx, insideId, SubscriptionMarketStripe, insideInvoiceId, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), 30*24*time.Hour)
		insideStartTime := now.Add(10 * 24 * time.Hour)
		makeGoodSlideTestMakeGood(t, ctx, insideId, insideStartTime, 365)
		if ended, err := EndReconciledEntitlementForNetworkTransactions(ctx, insideId, SubscriptionMarketStripe, []string{insideInvoiceId}, now); err != nil || !ended {
			t.Fatalf("the refund ended nothing: %t %v", ended, err)
		}
		assertMakeGoodSlideTestWindow(t, "inside", makeGoodSlideTestMakeGoods(t, ctx, insideId)[0], insideStartTime, 365)
	})
}
