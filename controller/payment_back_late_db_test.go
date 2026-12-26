package controller

// A payment that comes back late: a dispute won while the plan waits for its start.
// Against the test database and a synthetic Stripe.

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

// pass lets `days` pass for the fixture's network and its invoice.
func (self *stripeDisputeWonFixture) pass(days int, subscriptionStatus string) {
	paymentBackTestPass(self.ctx, self.networkId, days)
	self.startTime = self.startTime.AddDate(0, 0, -days)
	self.periodEnd = self.periodEnd.AddDate(0, 0, -days)
	self.setSubscriptionStatus(subscriptionStatus)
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
