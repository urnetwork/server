package controller

// The subscription of a card payment that went back whole is canceled at Stripe (stripe_refund_cancel.go; owner
// decisions 1627 and 1629): Pro's, against the test database and a fake Stripe. A Team's is in team_stripe_refund_db_test.go.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The cancellations a fake Stripe took, whose invoices hold their subscription expanded.
type stripeTestCancellations struct {
	canceled []string
	// the next one is answered 503, and nothing is canceled
	refuseNext bool
}

// DELETE /v1/subscriptions/{subscriptionId}, as Stripe answers it: one that is canceled is no longer found.
func (self *stripeTestCancellations) handler(invoices func() map[string]map[string]any, writeJson func(w http.ResponseWriter, object any)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if self.refuseNext {
			self.refuseNext = false
			http.Error(w, "synthetic unavailable", http.StatusServiceUnavailable)
			return
		}
		var canceled map[string]any
		for _, invoice := range invoices() {
			sub, ok := invoice["subscription"].(map[string]any)
			if ok && sub["id"] == r.PathValue("subscriptionId") && sub["status"] != "canceled" {
				sub["status"] = "canceled"
				sub["cancellation_details"] = map[string]any{"reason": stripeCancellationReasonRequested}
				canceled = sub
			}
		}
		if canceled == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		self.canceled = append(self.canceled, r.PathValue("subscriptionId"))
		writeJson(w, canceled)
	}
}

func refundCancelTestName() string {
	return task.NewTaskTargetWithPost(CancelRefundedStripeSubscription, CancelRefundedStripeSubscriptionPost).TargetFunctionName()
}

// The network's cancellations that wait for a worker.
func refundCancelTestPending(ctx context.Context, networkId server.Id) []*CancelRefundedStripeSubscriptionArgs {
	return otherRenewalsTestArgs[CancelRefundedStripeSubscriptionArgs](ctx, refundCancelTestName(), networkId)
}

// Runs the network's one waiting cancellation as a worker does: one that fails goes on waiting.
func refundCancelTestRun(t testing.TB, ctx context.Context, networkId server.Id) error {
	t.Helper()
	pending := refundCancelTestPending(ctx, networkId)
	if len(pending) != 1 {
		t.Fatalf("%d cancellations wait for the network, want 1", len(pending))
	}
	workerSession := session.Testing_CreateClientSession(ctx, nil)
	result, err := CancelRefundedStripeSubscription(pending[0], workerSession)
	if err != nil {
		return err
	}
	server.Tx(ctx, func(tx server.PgTx) {
		otherRenewalsTestDropInTx(tx, ctx, refundCancelTestName(), networkId)
		server.Raise(CancelRefundedStripeSubscriptionPost(pending[0], result, workerSession, tx))
	})
	return nil
}

func refundCancelTestEvents(t testing.TB, ctx context.Context, action string, subscriptionId string) int {
	return countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, action, subscriptionId)
}

// A network that pays for Pro by card.
type refundCancelTestPro struct {
	ctx       context.Context
	env       *stripeRefundTestEnv
	networkId server.Id
}

func newRefundCancelTestPro(t testing.TB, ctx context.Context, env *stripeRefundTestEnv, name string) *refundCancelTestPro {
	t.Helper()
	pro := &refundCancelTestPro{ctx: ctx, env: env, networkId: server.NewId()}
	model.Testing_CreateNetwork(ctx, pro.networkId, name, server.NewId())
	return pro
}

// The invoice of the subscription, paid for a period of 30 days that began days ago.
func (self *refundCancelTestPro) pay(t testing.TB, invoiceId string, subscriptionId string, days int) {
	t.Helper()
	start := server.NowUtc().Truncate(time.Second).AddDate(0, 0, -days)
	end := start.AddDate(0, 0, 30)
	credited, err := stripeCreditInvoicePaid(self.ctx, self.networkId, invoiceId, model.UsdToNanoCents(3.5), start, end.Add(manualPaymentGracePeriod))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, credited, true)
	self.env.fullInvoices[invoiceId] = stripeTestFullInvoice(invoiceId, subscriptionId, self.networkId, start, end, "active", false)
	self.env.charges["ch_"+invoiceId] = map[string]any{"id": "ch_" + invoiceId, "invoice": invoiceId, "amount": 500, "amount_refunded": 0}
}

func (self *refundCancelTestPro) deliver(t testing.TB, eventType string, object map[string]any) {
	t.Helper()
	result, err := StripeWebhook(stripeWebhookEvent(t, eventType, object), reconcileTestSession(t, self.ctx))
	connect.AssertEqual(t, err, nil)
	connect.AssertNotEqual(t, result, nil)
}

// The refund of the invoice's charge, of which cents went back in all, delivered twice.
func (self *refundCancelTestPro) refund(t testing.TB, invoiceId string, cents int) {
	t.Helper()
	self.env.charges["ch_"+invoiceId]["amount_refunded"] = cents
	for range 2 {
		self.deliver(t, "refund.created", map[string]any{"id": "re_" + invoiceId, "charge": "ch_" + invoiceId, "amount": cents, "status": "succeeded"})
	}
}

func (self *refundCancelTestPro) dispute(t testing.TB, invoiceId string, eventType string, status string) {
	t.Helper()
	for range 2 {
		self.deliver(t, eventType, map[string]any{"id": "dp_" + invoiceId, "charge": "ch_" + invoiceId, "amount": 500, "status": status})
	}
}

// Requires that the plan's end is told apart from one the customer chose: its files keep the longer time.
func requireTestPaymentReversed(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	reason, err := ReadNetworkFallEndReason(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, reason, MarketEndReasonPaymentReversed)
	kind, _ := model.DowngradeGraceKindOfEndReason(model.DefaultDowngradeGraceSettings(), string(reason))
	connect.AssertEqual(t, kind, model.NetworkDowngradeGraceKindLapse)
}

// A full refund and a chargeback cancel the subscription once, however often Stripe tells of them. A call that fails is
// made again, also after a restart, since the waiting task is in the database, and what our call says at Stripe is not
// taken for the customer's choice.
func TestStripeProReversalCancelsTheSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		for _, name := range []string{"refunded", "disputed"} {
			env.cancellations = stripeTestCancellations{}
			pro := newRefundCancelTestPro(t, ctx, env, "cancel"+name)
			invoiceId, subscriptionId := "in_cancel_"+name, "sub_cancel_"+name
			pro.pay(t, invoiceId, subscriptionId, 3)
			if name == "refunded" {
				pro.refund(t, invoiceId, 500)
			} else {
				pro.dispute(t, invoiceId, "charge.dispute.funds_withdrawn", "needs_response")
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, pro.networkId), false)
			requireTestPaymentReversed(t, ctx, pro.networkId)

			env.cancellations.refuseNext = true
			if err := refundCancelTestRun(t, ctx, pro.networkId); err == nil {
				t.Fatalf("a refused cancellation was taken for done")
			}
			connect.AssertEqual(t, len(env.cancellations.canceled), 0)
			connect.AssertEqual(t, refundCancelTestEvents(t, ctx, model.PaymentReconcileActionSubscriptionCanceled, subscriptionId), 0)
			waiting := refundCancelTestPending(ctx, pro.networkId)[0]
			connect.AssertEqual(t, refundCancelTestRun(t, ctx, pro.networkId), nil)
			connect.AssertEqual(t, env.cancellations.canceled, []string{subscriptionId})
			// its answer was lost: Stripe has it canceled, so it's done
			_, err := CancelRefundedStripeSubscription(waiting, session.Testing_CreateClientSession(ctx, nil))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, env.cancellations.canceled, []string{subscriptionId})
			connect.AssertEqual(t, refundCancelTestEvents(t, ctx, model.PaymentReconcileActionSubscriptionCanceled, subscriptionId), 1)
			requireTestPaymentReversed(t, ctx, pro.networkId)
		}
	})
}

// What leaves the subscription paid for cancels nothing: a part of the money, an inquiry, a period that is over, and a
// payment whose plan was changed since, on the same subscription.
func TestStripeProReversalThatLeavesThePlanCancelsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)

		kept := newRefundCancelTestPro(t, ctx, env, "cancelkept")
		kept.pay(t, "in_kept_before", "sub_kept", 33)
		kept.pay(t, "in_kept", "sub_kept", 3)
		kept.refund(t, "in_kept", 200)
		kept.dispute(t, "in_kept", "charge.dispute.created", "warning_needs_response")
		kept.refund(t, "in_kept_before", 500)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, kept.networkId), true)
		connect.AssertEqual(t, len(refundCancelTestPending(ctx, kept.networkId)), 0)

		changed := newRefundCancelTestPro(t, ctx, env, "cancelchanged")
		changed.pay(t, "in_changed_before", "sub_changed", 5)
		changed.pay(t, "in_changed", "sub_changed", 2)
		changed.refund(t, "in_changed_before", 500)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, changed.networkId), nil)
		connect.AssertEqual(t, len(env.cancellations.canceled), 0)
		connect.AssertEqual(t, refundCancelTestEvents(t, ctx, model.PaymentReconcileActionSubscriptionCanceled, "sub_changed"), 0)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, changed.networkId), true)
		// what paid for the plan it was changed to
		changed.refund(t, "in_changed", 500)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, changed.networkId), nil)
		connect.AssertEqual(t, env.cancellations.canceled, []string{"sub_changed"})
	})
}

// Of two Pro subscriptions only the one whose payment went back is canceled, the earlier or the later. The other goes on
// and keeps the network on Pro.
func TestStripeProReversalCancelsOneOfTwoSubscriptions(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		for _, c := range []struct {
			name           string
			refunded, kept int
		}{
			{"later", 2, 3},
			{"earlier", 3, 2},
		} {
			env.cancellations = stripeTestCancellations{}
			pro := newRefundCancelTestPro(t, ctx, env, "canceltwo"+c.name)
			refunded, kept := "two_"+c.name+"_refunded", "two_"+c.name+"_kept"
			pro.pay(t, "in_"+refunded, "sub_"+refunded, c.refunded)
			pro.pay(t, "in_"+kept, "sub_"+kept, c.kept)
			pro.refund(t, "in_"+refunded, 500)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, pro.networkId), true)
			connect.AssertEqual(t, refundCancelTestRun(t, ctx, pro.networkId), nil)
			connect.AssertEqual(t, env.cancellations.canceled, []string{"sub_" + refunded})
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, pro.networkId), true)
			goesOn, known := stripeLastWindowSubscriptionGoesOn(ctx, pro.networkId)
			connect.AssertEqual(t, []bool{goesOn, known}, []bool{true, true})
			// the last payment that stood
			pro.refund(t, "in_"+kept, 500)
			connect.AssertEqual(t, refundCancelTestRun(t, ctx, pro.networkId), nil)
			connect.AssertEqual(t, env.cancellations.canceled, []string{"sub_" + refunded, "sub_" + kept})
			requireTestPaymentReversed(t, ctx, pro.networkId)
		}
	})
}

// The window of the period before runs its grace past a renewal that was refunded: the subscription is canceled, and the
// end of that window isn't the customer's choice either.
func TestStripeProRenewalRefundCancelsTheSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		pro := newRefundCancelTestPro(t, ctx, env, "cancelrenewal")
		pro.pay(t, "in_renewal_before", "sub_renewal", 33)
		pro.pay(t, "in_renewal", "sub_renewal", 3)
		pro.refund(t, "in_renewal", 500)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, pro.networkId), nil)
		connect.AssertEqual(t, env.cancellations.canceled, []string{"sub_renewal"})
		connect.AssertEqual(t, model.GetNetworkFallSubscriptionRenewal(ctx, pro.networkId).TransactionId, "in_renewal_before")
		requireTestPaymentReversed(t, ctx, pro.networkId)
	})
}

// A subscription that names another network than its invoice credited is that one's: it goes on, and an operator is told.
func TestStripeProReversalLeavesAnotherNetworksSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripeRefundTestEnv(t)
		pro := newRefundCancelTestPro(t, ctx, env, "cancelmoved")
		pro.pay(t, "in_moved", "sub_moved", 3)
		env.fullInvoices["in_moved"]["subscription"].(map[string]any)["metadata"] = map[string]any{"network_id": server.NewId().String()}
		pro.refund(t, "in_moved", 500)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, pro.networkId), nil)
		connect.AssertEqual(t, len(env.cancellations.canceled), 0)
		connect.AssertEqual(t, refundCancelTestEvents(t, ctx, model.PaymentReconcileActionError, "sub_moved"), 1)
	})
}

// A chargeback won after the cancellation, or before Stripe has taken it, gives back the time paid for. It doesn't renew,
// the plan can be bought again, and a refund after that ends it for good.
func TestStripeProDisputeWonAfterTheCancellation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, c := range []struct {
			name          string
			canceledFirst bool
		}{
			{"cancelthenwon", true},
			{"wonthencancel", false},
		} {
			fixture := newStripeDisputeWonFixture(t, c.name)
			ctx, subscriptionId := fixture.ctx, "sub_"+fixture.invoiceId
			fixture.deliver(t, "charge.dispute.created", "needs_response")
			fixture.assertCut(t)
			if c.canceledFirst {
				connect.AssertEqual(t, refundCancelTestRun(t, ctx, fixture.networkId), nil)
			}
			fixture.deliver(t, "charge.dispute.closed", stripeDisputeStatusWon)
			if !c.canceledFirst {
				connect.AssertEqual(t, refundCancelTestRun(t, ctx, fixture.networkId), nil)
			}
			connect.AssertEqual(t, fixture.env.cancellations.canceled, []string{subscriptionId})
			end, open := stripeTestActiveRenewalEnd(ctx, fixture.networkId, fixture.invoiceId)
			connect.AssertEqual(t, open && end.Equal(fixture.periodEnd.Add(manualPaymentGracePeriod)), true)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, fixture.networkId), true)

			state, err := stripeLookupSubscriptionState(ctx, "", fixture.invoiceId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, *state.AutoRenew, false)
			goesOn, known := stripeLastWindowSubscriptionGoesOn(ctx, fixture.networkId)
			connect.AssertEqual(t, []bool{goesOn, known}, []bool{false, true})
			requireTestPaymentReversed(t, ctx, fixture.networkId)

			fixture.env.charges[fixture.chargeId]["amount_refunded"] = 4000
			refund := map[string]any{"id": "re_" + c.name, "charge": fixture.chargeId, "amount": 4000}
			result, err := StripeWebhook(stripeWebhookEvent(t, "refund.created", refund), reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)
			connect.AssertNotEqual(t, result, nil)
			fixture.assertCut(t)
			connect.AssertEqual(t, refundCancelTestRun(t, ctx, fixture.networkId), nil)
			connect.AssertEqual(t, len(fixture.env.cancellations.canceled), 1)
		}
	})
}

// The reconciliation finds a chargeback whose events never came: it cancels as the webhook does, gives back the time once
// the chargeback is won, and leaves that window alone, though its subscription is over and its charge stays marked
// disputed.
func TestPaymentReconcileStripeDisputeWonAfterTheCancellation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		invoiceId, chargeId := "in_synthetic_canceled_won", "ch_synthetic_canceled_won"
		networkId, windowEnd := stripeRefundLegTestNetwork(t, ctx, stripeEnv, "canceledwon", invoiceId, chargeId, 500, 0, true)
		dispute := map[string]any{"id": "dp_synthetic_canceled_won", "object": "dispute", "charge": chargeId, "amount": 500, "status": "needs_response"}
		stripeEnv.disputes = []map[string]any{dispute}

		stripeDisputeWonTestRun(t, ctx)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
		connect.AssertEqual(t, refundCancelTestRun(t, ctx, networkId), nil)
		connect.AssertEqual(t, stripeEnv.cancellations.canceled, []string{"sub_" + invoiceId})

		dispute["status"] = stripeDisputeStatusWon
		stripeDisputeWonTestRun(t, ctx)
		result := stripeDisputeWonTestRun(t, ctx)
		connect.AssertEqual(t, result.Ended, 0)
		end, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId)
		connect.AssertEqual(t, open && end.Equal(windowEnd), true)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), true)
	})
}
