//go:build sidecar_pending

package controller

// The Pro days that a Team's period covers, which come after it (model/team_pro_days_model.go), when the
// card payment they belong to goes back and comes again. Against the test database and a synthetic
// Stripe.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A chargeback of a card Pro that had ended already finds no window to end, and takes the days that wait
// after the Team. Won before the end of what was paid, it gives those days back, and no window.
func TestDisputeWonOfAnEndedProGivesItsDaysAfterATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		setProCycleTestData(t, 10*model.Tib)
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		start := server.NowUtc().Truncate(time.Second).AddDate(0, 0, -10)
		fixture := stripeDisputeTestFixture(t, ctx, env, "endedprobesideteam", stripeInvoiceBillingReasonSubscriptionCreate,
			start, start.AddDate(0, 0, 30), func(networkId server.Id) {})
		connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          fixture.networkId,
			SubscriptionType:   model.SubscriptionTypeTeam,
			StartTime:          start.AddDate(0, 0, 2),
			EndTime:            start.AddDate(0, 0, 20),
			NetRevenue:         model.UsdToNanoCents(10),
			SubscriptionMarket: model.SubscriptionMarketSolana,
			TransactionId:      "team_" + fixture.invoiceId,
		}), nil)

		// the customer ended the plan at once: eight of its ten days were the Team's too
		ended := model.EndReconciledEntitlementForTransactions(ctx, model.SubscriptionMarketStripe, []string{fixture.invoiceId}, server.NowUtc())
		connect.AssertEqual(t, ended, []server.Id{fixture.networkId})
		fixture.setSubscriptionStatus("canceled")
		// ten more of the Team, then those eight
		if end := model.GetPaidProCoverEnd(ctx, fixture.networkId, server.NowUtc()); end == nil || end.Sub(start).Round(time.Hour) != 28*runningPlanTestDay {
			t.Fatalf("the plan ended: the network's paid time ends %v, want 28 days after %s", end, start)
		}

		fixture.deliver(t, "charge.dispute.created", "needs_response")
		if end := model.GetPaidProCoverEnd(ctx, fixture.networkId, server.NowUtc()); end != nil {
			t.Fatalf("disputed: the network has paid time to %s", end)
		}
		// the Team is over, and the period that the card paid for isn't
		fixture.pass(12, "canceled")
		model.UpdateProNetwork(ctx, fixture.networkId)
		requirePaidDaysLeft(t, ctx, "disputed", fixture.networkId, 0)

		for range 2 {
			fixture.deliver(t, "charge.dispute.closed", stripeDisputeStatusWon)
			requirePaidDaysLeft(t, ctx, "won", fixture.networkId, 8)
			connect.AssertEqual(t, activeRenewalCount(t, ctx, fixture.networkId, model.SubscriptionMarketStripe), 0)
		}
		connect.AssertEqual(t, fixture.wonEvents(t), 1)

		// a refund of the same payment takes them again
		fixture.refund(t)
		requirePaidDaysLeft(t, ctx, "refunded", fixture.networkId, 0)
	})
}
