//go:build sidecar_pending

package controller

// customer.subscription.updated through the webhook's own handler, which reads it for two products: a card plan the
// customer canceled or resumed in Stripe's billing portal, and a Team's seats and cancellation. Each reaches its own
// subscriptions, and a Team's failure hides nothing of the card plan's.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestStripeSubscriptionUpdatedReachesTeamsAndCardPlans(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "cardportal-"+server.NewId().String())
		now := server.NowUtc()
		// what the balance says of the network's card plan beside another one
		publish := func(subscriptionId string, renewalOff bool) {
			publishOtherPlan(ctx, networkId, "", &publishedOtherPlan{
				CryptoOtherPlan: CryptoOtherPlan{
					Store: model.SubscriptionMarketStripe, RenewalOff: renewalOff,
					CreditTime: now, EndTime: now.Add(20 * 24 * time.Hour),
				},
				PlanId: subscriptionId,
			})
		}
		said := func() bool {
			return getOtherPlan(ctx, networkId, "") != nil
		}
		deliver := func(subscriptionId string, cancelAtPeriodEnd bool, metadata map[string]any) error {
			metadata[stripeMetadataNetworkId] = networkId.String()
			_, err := StripeWebhook(stripeWebhookEvent(t, "customer.subscription.updated", map[string]any{
				"id": subscriptionId, "object": "subscription", "status": "active",
				"cancel_at_period_end": cancelAtPeriodEnd, "metadata": metadata,
			}), clientSession)
			return err
		}

		// the card plan: canceled in the portal, then resumed there; another card plan's change says nothing of it
		publish("sub_card_plan", false)
		connect.AssertEqual(t, deliver("sub_card_other", true, map[string]any{}), nil)
		connect.AssertEqual(t, said(), true)
		connect.AssertEqual(t, deliver("sub_card_plan", true, map[string]any{}), nil)
		if said() {
			t.Fatal("the balance still says that a card plan canceled in Stripe's portal renews")
		}
		publish("sub_card_plan", true)
		connect.AssertEqual(t, deliver("sub_card_plan", false, map[string]any{}), nil)
		if said() {
			t.Fatal("the balance still says that a card plan resumed in Stripe's portal is turned off")
		}

		// a Team's change that can't be read is delivered again, and what the balance says is right already
		publish("sub_team_unread", false)
		if err := deliver("sub_team_unread", true, map[string]any{stripeMetadataTeam: stripeTeamMark}); err == nil {
			t.Fatal("a Team's change that was not read was answered as done")
		}
		if said() {
			t.Fatal("a Team's failure hid the change of the plan that the balance names")
		}

		// the Team's own: canceled in the portal, its next period has no seats
		team := newTestPaidSeats(t, ctx, env, "updated_event", false, 2)
		defer testSetTeamSeatsNow(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC))()
		connect.AssertEqual(t, team.quote(t, 5).Quote.FromNextSeats, int64(5))
		env.stateLock.Lock()
		env.subscriptions[team.subscriptionId]["cancel_at_period_end"] = true
		env.stateLock.Unlock()
		env.deliverSubscriptionUpdated(t, team.clientSession, team.subscriptionId)
		connect.AssertEqual(t, team.quote(t, 5).Quote.FromNextSeats, int64(0))
	})
}
