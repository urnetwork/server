package controller

// A payment that comes back late: a dispute won, or an App Store refund reversed, in
// or after the period it paid for, or before a period that waits. Against the test
// database and a synthetic Stripe.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// paymentBackTestPass lets `days` pass: what the network was credited with moves back.
func paymentBackTestPass(ctx context.Context, networkId server.Id, days int) {
	server.Tx(ctx, func(tx server.PgTx) {
		for _, sql := range []string{
			`
				UPDATE subscription_renewal
				SET
					start_time = start_time - $2 * interval '1 day',
					end_time = end_time - $2 * interval '1 day',
					paid_end_time = paid_end_time - $2 * interval '1 day'
				WHERE network_id = $1
			`,
			`
				UPDATE transfer_balance
				SET
					start_time = start_time - $2 * interval '1 day',
					end_time = end_time - $2 * interval '1 day'
				WHERE network_id = $1
			`,
			`
				UPDATE pro_grant_cycle
				SET
					cycle_start_time = cycle_start_time - $2 * interval '1 day',
					cycle_end_time = cycle_end_time - $2 * interval '1 day',
					ended_time = ended_time - $2 * interval '1 day'
				WHERE network_id = $1
			`,
		} {
			server.RaisePgResult(tx.Exec(ctx, sql, networkId, float64(days)))
		}
	})
	model.UpdateProNetwork(ctx, networkId)
}

// requirePaidDaysLeft is requirePaidUntil for days that start when they are given.
func requirePaidDaysLeft(t testing.TB, ctx context.Context, name string, networkId server.Id, days int) {
	t.Helper()
	left := time.Duration(0)
	if end := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc()); end != nil {
		left = time.Until(*end)
	}
	if off := left - time.Duration(days)*runningPlanTestDay; off < -time.Minute || time.Minute < off {
		t.Fatalf("%s: the network has %s of paid time left, want %d days", name, left, days)
	}
	if pro := model.IsProNetwork(ctx, networkId); pro != (0 < days) {
		t.Fatalf("%s: with %d days left the network is Pro: %t", name, days, pro)
	}
}

// pass lets `days` pass for the fixture's network and its invoice.
func (self *stripeDisputeWonFixture) pass(days int, subscriptionStatus string) {
	paymentBackTestPass(self.ctx, self.networkId, days)
	self.startTime = self.startTime.AddDate(0, 0, -days)
	self.periodEnd = self.periodEnd.AddDate(0, 0, -days)
	self.setSubscriptionStatus(subscriptionStatus)
}

func (self *stripeDisputeWonFixture) refund(t testing.TB) {
	t.Helper()
	_, err := StripeWebhook(stripeWebhookEvent(t, "charge.refunded", map[string]any{
		"id":              self.chargeId,
		"invoice":         self.invoiceId,
		"amount":          4000,
		"amount_refunded": 4000,
		"refunds": map[string]any{
			"data": []map[string]any{{"id": "re_" + self.chargeId, "charge": self.chargeId, "amount": 4000}},
		},
	}), reconcileTestSession(t, self.ctx))
	connect.AssertEqual(t, err, nil)
}

// A card plan bought beside paid days waits for their end. A dispute takes it, and a
// won one gives it back where it was, also once the period that Stripe names is long
// over. Before, the window was looked for at Stripe's period, and nothing came back.
func TestDisputeWonGivesAWaitingCardPlanBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		for _, passed := range []int{0, 70} {
			paidDays := 200 * runningPlanTestDay
			fixture := stripeDisputeTestFixture(t, ctx, env, fmt.Sprintf("waitingdispute%d", passed), stripeInvoiceBillingReasonSubscriptionCreate,
				now.Add(-time.Minute), now.Add(30*runningPlanTestDay), func(networkId server.Id) {
					daysGivenBackTestAdd(t, ctx, networkId, now.Add(-runningPlanTestDay), now.Add(paidDays))
				})
			term := 30*runningPlanTestDay + time.Minute
			requirePaidUntil(t, ctx, "the plan", fixture.networkId, now.Add(paidDays+term))
			fixture.deliver(t, "charge.dispute.created", "needs_response")
			requirePaidUntil(t, ctx, "the dispute", fixture.networkId, now.Add(paidDays))

			fixture.pass(passed, "active")
			start := now.Add(paidDays).AddDate(0, 0, -passed)
			for range 2 {
				fixture.deliver(t, "charge.dispute.closed", stripeDisputeStatusWon)
				requirePaidUntil(t, ctx, "the win", fixture.networkId, start.Add(term))
			}
			paidAheadTestTerm(t, ctx, fixture.networkId, fixture.invoiceId, start, start.Add(term))
			connect.AssertEqual(t, fixture.wonEvents(t), 1)
		}
	})
}

// A month disputed on its tenth day whose dispute is won after the month: the twenty
// days the customer paid for and didn't get come back as days, once, and so do the
// days the month had added before the dispute. That holds in the month's grace and
// after it, with or without a running subscription, and for a month credited before
// paid_end_time. In the month, the rest of it comes back, and the days since the dispute
// after it. A refund after all takes them again. Before, only a running month's rest
// came back.
func TestDisputeWonAfterTheMonthAddsItsRest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		setProCycleTestData(t, 10*model.Tib)
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)

		for _, entry := range []struct {
			passed       int
			subscription string
			legacy       bool
			status       string
			back         bool
		}{
			{5, "active", false, stripeDisputeStatusWon, true},
			{5, "canceled", false, stripeDisputeStatusWon, true},
			{45, "active", false, stripeDisputeStatusWon, true},
			{45, "canceled", false, stripeDisputeStatusWon, true},
			{70, "active", false, stripeDisputeStatusWon, true},
			{70, "canceled", false, stripeDisputeStatusWon, true},
			{70, "canceled", true, stripeDisputeStatusWon, true},
			{70, "active", false, "lost", false},
		} {
			for _, otherDays := range []int{0, 90} {
				name := fmt.Sprintf("latewin%d%s%t%s%d", entry.passed, entry.subscription, entry.legacy, entry.status, otherDays)
				start := server.NowUtc().Truncate(time.Second).AddDate(0, 0, -10)
				fixture := stripeDisputeTestFixture(t, ctx, env, name, stripeBillingReasonSubscriptionCycle,
					start, start.Add(30*runningPlanTestDay), func(networkId server.Id) {
						if 0 < otherDays {
							daysGivenBackTestAdd(t, ctx, networkId, start, start.Add(time.Duration(otherDays)*runningPlanTestDay))
						}
					})
				require := func(step string, added int) {
					t.Helper()
					if 0 < otherDays {
						requirePaidUntil(t, ctx, name+" "+step, fixture.networkId, fixture.startTime.Add(time.Duration(otherDays+added)*runningPlanTestDay))
					} else {
						// the days before the dispute are gone
						requirePaidDaysLeft(t, ctx, name+" "+step, fixture.networkId, max(0, added-10))
					}
				}
				fixture.deliver(t, "charge.dispute.created", "needs_response")
				if entry.legacy {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(ctx, `UPDATE subscription_renewal SET paid_end_time = NULL WHERE network_id = $1 AND transaction_id = $2`, fixture.networkId, fixture.invoiceId))
					})
				}
				fixture.pass(entry.passed, entry.subscription)
				require("before the close", 0)
				back := 0
				if entry.back {
					back = 30
				}
				for range 2 {
					fixture.deliver(t, "charge.dispute.closed", entry.status)
					require("closed", back)
				}
				for range 2 {
					fixture.refund(t)
					require("refunded", 0)
				}
			}
		}
	})
}

// A renewal whose payment failed first is paid late, beside a gift year: its month waits
// behind the year. Disputed there and won once the month runs, or is over, it comes back
// whole: every day the customer paid for, once.
func TestDisputeWonGivesAMonthPaidLateBesideAGiftYearBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		setProCycleTestData(t, 10*model.Tib)
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)

		for _, entry := range []struct {
			passed       int
			subscription string
		}{
			{180, "active"},
			{180, "canceled"},
			{230, "active"},
			{230, "canceled"},
		} {
			now := server.NowUtc().Truncate(time.Second)
			name := fmt.Sprintf("latepaidgift%d%s", entry.passed, entry.subscription)
			giftEnd := now.AddDate(0, 0, 165)
			fixture := stripeDisputeTestFixture(t, ctx, env, name, stripeBillingReasonSubscriptionCycle,
				now.AddDate(0, 0, -10), now.AddDate(0, 0, 20), func(networkId server.Id) {
					runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketGift, now.AddDate(0, 0, -200), giftEnd, 0, 0)
					server.Tx(ctx, func(tx server.PgTx) {
						model.RecordStripeInvoicePaymentFailureInTx(ctx, tx, &model.StripeInvoicePaymentFailure{
							InvoiceId:      "in_" + name,
							NetworkId:      networkId,
							CustomerId:     "cus_synthetic",
							SubscriptionId: "sub_synthetic",
							AttemptCount:   1,
						}, stripeDunningNow())
					})
				})
			paidAheadTestTerm(t, ctx, fixture.networkId, fixture.invoiceId, giftEnd, giftEnd.AddDate(0, 0, 30))
			fixture.deliver(t, "charge.dispute.created", "needs_response")
			requirePaidUntil(t, ctx, name+" disputed", fixture.networkId, giftEnd)

			fixture.pass(entry.passed, entry.subscription)
			requirePaidDaysLeft(t, ctx, name+" after the gift year", fixture.networkId, 0)
			for range 2 {
				fixture.deliver(t, "charge.dispute.closed", stripeDisputeStatusWon)
				requirePaidDaysLeft(t, ctx, name+" won", fixture.networkId, 30)
			}
			fixture.refund(t)
			requirePaidDaysLeft(t, ctx, name+" refunded", fixture.networkId, 0)
		}
	})
}

// A dispute ends a card month, and the customer buys the plan again, which starts at
// once, or behind other paid days as the first month did. Won before the first month is
// over, the dispute gives all that was left of it back after the new one, once, and a
// refund after all takes that again. A window beside the new month's would have lost it.
func TestDisputeWonBesideACardPlanBoughtAgainAddsItsRest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		setProCycleTestData(t, 10*model.Tib)
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)

		for _, entry := range []struct{ otherDays, again, won int }{
			// disputed on its tenth day
			{0, 30, 50},
			// disputed ten days into the other ones, of which 85 are left
			{100, 115, 145},
		} {
			name := fmt.Sprintf("boughtagain%d", entry.otherDays)
			start := server.NowUtc().Truncate(time.Second).AddDate(0, 0, -10)
			fixture := stripeDisputeTestFixture(t, ctx, env, name, stripeInvoiceBillingReasonSubscriptionCreate,
				start, start.AddDate(0, 0, 30), func(networkId server.Id) {
					if 0 < entry.otherDays {
						daysGivenBackTestAdd(t, ctx, networkId, start, start.AddDate(0, 0, entry.otherDays))
					}
				})
			fixture.deliver(t, "charge.dispute.created", "needs_response")
			fixture.pass(5, "canceled")

			now := server.NowUtc().Truncate(time.Second)
			credited, err := secondSubscriptionTestCredit(ctx, fixture.networkId, "in_again_"+name, stripeInvoiceBillingReasonSubscriptionCreate,
				now, now.AddDate(0, 0, 30), model.UsdToNanoCents(5))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, credited, true)
			model.UpdateProNetwork(ctx, fixture.networkId)
			requirePaidDaysLeft(t, ctx, name+" bought again", fixture.networkId, entry.again)

			for range 2 {
				fixture.deliver(t, "charge.dispute.closed", stripeDisputeStatusWon)
				requirePaidDaysLeft(t, ctx, name+" won", fixture.networkId, entry.won)
			}
			connect.AssertEqual(t, fixture.wonEvents(t), 1)
			for range 2 {
				fixture.refund(t)
				requirePaidDaysLeft(t, ctx, name+" refunded", fixture.networkId, entry.again)
			}
		}
	})
}

// The App Store's reversal of a refund, in the month or after it, does the same.
func TestAppleRefundReversedAfterTheMonthAddsItsRest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		setProCycleTestData(t, 10*model.Tib)
		ctx := context.Background()
		month := 30 * runningPlanTestDay

		for _, entry := range []struct{ passed, otherDays int }{{45, 0}, {45, 90}, {5, 0}, {5, 90}} {
			start := server.NowUtc().Truncate(time.Second).AddDate(0, 0, -10)
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("late-reversal-%d-%d", entry.passed, entry.otherDays), server.NewId())
			if 0 < entry.otherDays {
				daysGivenBackTestAdd(t, ctx, networkId, start, start.Add(time.Duration(entry.otherDays)*runningPlanTestDay))
			}
			transactionId := "late-reversal-" + server.NewId().String()
			notify := func(notificationType string, added int) {
				t.Helper()
				appleReversalDbNotify(t, ctx, notificationType, server.NewId().String(), appleReversalDbClaims(networkId, transactionId, start, month))
				if 0 < entry.otherDays {
					requirePaidUntil(t, ctx, notificationType, networkId, start.Add(time.Duration(entry.otherDays+added)*runningPlanTestDay))
				} else {
					requirePaidDaysLeft(t, ctx, notificationType, networkId, max(0, added-10))
				}
			}
			notify("SUBSCRIBED", 30)
			notify("REFUND", 0)
			paymentBackTestPass(ctx, networkId, entry.passed)
			start = start.AddDate(0, 0, -entry.passed)
			notify("REFUND_REVERSED", 30)
			notify("REFUND_REVERSED", 30)
			notify("REFUND", 0)
			notify("REFUND", 0)
		}
	})
}
