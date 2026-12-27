package controller

// A make-good stacked after a paid window slides up when a refund cuts that
// window short (model/payment_make_good_slide_model.go), through the Stripe
// refund webhook: the composed path a support make-good meets. Before the
// slide the make-good kept its start at the refunded window's old paid end,
// and the network was out of Pro until then (owner, 2026-12-10: "Slide it to
// start now"). Every network, invoice and charge is synthetic; the store API
// is the fake of subscription_stripe_refund_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The network's manual supporter windows, oldest start first: each its start,
// paid end and end.
func makeGoodSlideTestManualWindows(ctx context.Context, networkId server.Id) [][3]time.Time {
	windows := [][3]time.Time{}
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
			model.SubscriptionTypeSupporter,
			model.SubscriptionMarketManual,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var window [3]time.Time
				server.Raise(result.Scan(&window[0], &window[1], &window[2]))
				windows = append(windows, window)
			}
		})
	})
	return windows
}

// A paid card month, then a make-good year stacked after it as upgrade-plan
// stacks one (at the paid Pro end the cycle grant reads). The month's charge is
// refunded: its window ends at the refund, and the make-good starts there,
// keeping its length, so the network stays Pro.
func TestStripeRefundSlidesAStackedMakeGoodToTheRefund(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		env := newStripeRefundTestEnv(t)

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "stripemakegoodslide", server.NewId())
		invoiceId := "in_make_good_slide_1"
		now := server.NowUtc().Truncate(time.Second)
		periodEndTime := now.Add(20 * 24 * time.Hour)
		credited, err := stripeCreditInvoicePaid(
			ctx, networkId, invoiceId, model.UsdToNanoCents(10.00),
			now.Add(-10*24*time.Hour), periodEndTime.Add(manualPaymentGracePeriod),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)

		// the make-good, as upgrade-plan's commit writes it
		var proEndTime time.Time
		server.Tx(ctx, func(tx server.PgTx) {
			periods, _ := model.ReadProPaidStateInTx(tx, ctx, networkId, server.NowUtc())
			for _, period := range periods {
				if proEndTime.Before(period.EndTime) {
					proEndTime = period.EndTime
				}
			}
		}, server.TxReadCommitted)
		connect.AssertEqual(t, proEndTime.Equal(periodEndTime), true)
		makeGoodPaidEndTime := proEndTime.Add(365 * 24 * time.Hour)
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          proEndTime,
			EndTime:            makeGoodPaidEndTime.Add(24 * time.Hour),
			NetRevenue:         0,
			SubscriptionMarket: model.SubscriptionMarketManual,
			PaidEndTime:        &makeGoodPaidEndTime,
		}), nil)

		env.charges["ch_make_good_slide_1"] = map[string]any{
			"id":             "ch_make_good_slide_1",
			"invoice":        invoiceId,
			"payment_intent": "pi_make_good_slide_1",
		}
		chargeRefunded := map[string]any{
			"id":              "ch_make_good_slide_1",
			"invoice":         invoiceId,
			"payment_intent":  "pi_make_good_slide_1",
			"amount_refunded": 1000,
			"refunds": map[string]any{
				"data": []map[string]any{
					{"id": "re_make_good_slide_1", "charge": "ch_make_good_slide_1", "amount": 1000},
				},
			},
		}
		refundStartTime := server.NowUtc()
		_, err = StripeWebhook(stripeWebhookEvent(t, "charge.refunded", chargeRefunded), reconcileTestSession(t, ctx))
		refundEndTime := server.NowUtc()
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketStripe), 0)

		windows := makeGoodSlideTestManualWindows(ctx, networkId)
		connect.AssertEqual(t, len(windows), 1)
		startTime := windows[0][0]
		if startTime.Before(refundStartTime) || refundEndTime.Before(startTime) {
			t.Fatalf("the make-good starts at %s, want the refund, between %s and %s", startTime, refundStartTime, refundEndTime)
		}
		connect.AssertEqual(t, windows[0][1].Sub(startTime), 365*24*time.Hour)
		connect.AssertEqual(t, windows[0][2].Sub(startTime), 366*24*time.Hour)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}
