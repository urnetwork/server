package controller

// Tests of reading a data pack's charge before its codes are made
// (subscription_stripe_checkout_payment.go; a follow-up to the 2026-12-09
// payments audit). A refund or a dispute that took the money back before the
// checkout was fulfilled found no code to void, and a later delivery of the
// paid checkout, or the client's report, made a live code from the old paid
// payload. The database tests run against the fake Stripe API of
// subscription_stripe_refund_test.go and need the test database
// (server.DefaultTestEnv); the verdict tests need nothing.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A data pack checkout for a network, paid and not fulfilled yet: one line of
// the test product (stripeCheckoutPaymentTestProduct), and the charge that
// paid it, which the fake Stripe API serves by its id, by the session its
// payment intent finds, and expanded on the session.
type stripeDataPackChargeTestPack struct {
	ctx             context.Context
	env             *stripeRefundTestEnv
	clientSession   *session.ClientSession
	networkId       server.Id
	sessionId       string
	chargeId        string
	paymentIntentId string
	disputeId       string
}

func newStripeDataPackChargeTestPack(t testing.TB, name string) *stripeDataPackChargeTestPack {
	ctx := context.Background()
	dataPackTestInstall(t, dataPackTestSkus()...)
	// the suite's pro.yml may set no duration, and a sale refuses to make a
	// code that expires the instant it is made
	pro := model.Pro()
	previousDuration := pro.DataCodeDuration
	pro.DataCodeDuration = 365 * 24 * time.Hour
	t.Cleanup(func() { pro.DataCodeDuration = previousDuration })
	env := newStripeRefundTestEnv(t)
	previousSkus := stripeSkusFunc
	stripeSkusFunc = func() map[string]*Sku {
		return map[string]*Sku{
			stripeCheckoutPaymentTestProduct: {FeeFraction: 0.3, BalanceByteCountHumanReadable: "1tib"},
		}
	}
	t.Cleanup(func() { stripeSkusFunc = previousSkus })

	pack := &stripeDataPackChargeTestPack{
		ctx:             ctx,
		env:             env,
		clientSession:   reconcileTestSession(t, ctx),
		networkId:       server.NewId(),
		sessionId:       "cs_synthetic_" + name,
		chargeId:        "ch_synthetic_" + name,
		paymentIntentId: "pi_synthetic_" + name,
		disputeId:       "dp_synthetic_" + name,
	}
	testingCreatePaymentNetworkRow(ctx, pack.networkId)
	env.charges[pack.chargeId] = map[string]any{
		"id":              pack.chargeId,
		"payment_intent":  pack.paymentIntentId,
		"amount":          500,
		"amount_refunded": 0,
	}
	env.sessionsByPaymentIntent[pack.paymentIntentId] = []map[string]any{{"id": pack.sessionId}}
	env.lineItems[pack.sessionId] = []map[string]any{{
		"id":           "li_" + pack.sessionId,
		"object":       "item",
		"amount_total": 500,
		"currency":     "usd",
		"quantity":     1,
		"price":        map[string]any{"id": "price_synthetic", "product": stripeCheckoutPaymentTestProduct, "unit_amount": 500},
	}}
	checkoutSession := stripeCheckoutPaymentTestSession(pack.sessionId, "paid", pack.networkId)
	checkoutSession["created"] = server.NowUtc().Unix()
	checkoutSession["payment_intent"] = map[string]any{
		"id":     pack.paymentIntentId,
		"object": "payment_intent",
		"latest_charge": map[string]any{
			"id":              pack.chargeId,
			"object":          "charge",
			"status":          "succeeded",
			"amount":          500,
			"amount_refunded": 0,
			"refunded":        false,
			"disputed":        false,
		},
	}
	env.checkoutSessions[pack.sessionId] = checkoutSession
	return pack
}

// The charge the session read serves, to change.
func (self *stripeDataPackChargeTestPack) charge() map[string]any {
	return self.env.checkoutSessions[self.sessionId]["payment_intent"].(map[string]any)["latest_charge"].(map[string]any)
}

// Delivers the paid checkout, as checkout.session.completed does (the event
// names the payment intent by its id).
func (self *stripeDataPackChargeTestPack) complete(t testing.TB) {
	completed := stripeCheckoutPaymentTestSession(self.sessionId, "paid", self.networkId)
	completed["payment_intent"] = self.paymentIntentId
	result, err := StripeWebhook(stripeWebhookEvent(t, "checkout.session.completed", completed), self.clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertNotEqual(t, result, nil)
}

// The dispute as the fake lists it from now on.
func (self *stripeDataPackChargeTestPack) setDispute(status string) {
	self.charge()["disputed"] = true
	self.env.disputes = []map[string]any{{
		"id":     self.disputeId,
		"charge": self.chargeId,
		"amount": 500,
		"status": status,
	}}
}

// Delivers a dispute event of the charge.
func (self *stripeDataPackChargeTestPack) deliverDispute(t testing.TB, eventType string, status string) {
	result, err := StripeWebhook(stripeWebhookEvent(t, eventType, map[string]any{
		"id":     self.disputeId,
		"charge": self.chargeId,
		"amount": 500,
		"status": status,
	}), self.clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertNotEqual(t, result, nil)
}

// Whether the checkout has its code, and the data balances of its network.
func (self *stripeDataPackChargeTestPack) fulfilment() (coded bool, balanceCount int) {
	return stripeCheckoutTestFulfilment(self.ctx, self.sessionId, self.networkId)
}

// The records of the checkout that say it was never fulfilled.
func (self *stripeDataPackChargeTestPack) refusals(t testing.TB) int {
	return countPaymentReconciliationEventRows(t, self.ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionRefunded, self.sessionId)
}

// A data pack refunded in full before it was fulfilled is never fulfilled:
// the refund's clawback finds no code, and a later delivery of the paid
// checkout, and the client's report, make none. The refusal is recorded once
// for support.
func TestStripeDataPackRefundedBeforeFulfilmentIsNeverFulfilled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		pack := newStripeDataPackChargeTestPack(t, "pack_refund_first")
		ctx := pack.ctx

		connect.AssertEqual(t, stripeHandleRefund(
			pack.clientSession,
			"re_synthetic_pack_refund_first",
			pack.chargeId,
			"",
			pack.paymentIntentId,
			model.PaymentReconcileActionRefunded,
			"refund.created",
			500,
			false,
		), nil)
		connect.AssertEqual(
			t,
			countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketStripe, model.PaymentReconcileActionRefundUnmatched, "re_synthetic_pack_refund_first"),
			1,
		)
		pack.charge()["refunded"] = true
		pack.charge()["amount_refunded"] = 500

		for range 2 {
			pack.complete(t)
		}
		if coded, balanceCount := pack.fulfilment(); coded || balanceCount != 0 {
			t.Fatalf("a data pack refunded before its fulfilment was fulfilled (code %t, %d balances)", coded, balanceCount)
		}
		connect.AssertEqual(t, pack.refusals(t), 1)

		// the client's report makes none either, and says so
		reporter := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: pack.networkId,
			UserId:    server.NewId(),
		})
		result, err := verifyStripeCheckoutSession(pack.sessionId, reporter, defaultStripeVerifySettings())
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusInvalid)
		if coded, balanceCount := pack.fulfilment(); coded || balanceCount != 0 {
			t.Fatalf("the client's report fulfilled a refunded data pack (code %t, %d balances)", coded, balanceCount)
		}
		connect.AssertEqual(t, pack.refusals(t), 1)
	})
}

// A dispute that withdrew the funds before the data pack was fulfilled holds
// its fulfilment: a delivery of the paid checkout makes no code and no
// record, and the dispute's close fulfils it, once, when it is won.
func TestStripeDataPackDisputedBeforeFulfilmentWaitsForTheClose(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		pack := newStripeDataPackChargeTestPack(t, "pack_dispute_first")

		pack.setDispute("needs_response")
		pack.deliverDispute(t, "charge.dispute.created", "needs_response")
		for range 2 {
			pack.complete(t)
		}
		if coded, balanceCount := pack.fulfilment(); coded || balanceCount != 0 {
			t.Fatalf("a data pack was fulfilled while a dispute held its funds (code %t, %d balances)", coded, balanceCount)
		}
		connect.AssertEqual(t, pack.refusals(t), 0)

		pack.setDispute(stripeDisputeStatusWon)
		for range 2 {
			pack.deliverDispute(t, "charge.dispute.closed", stripeDisputeStatusWon)
		}
		if coded, balanceCount := pack.fulfilment(); !coded || balanceCount != 1 {
			t.Fatalf("a won dispute must fulfil the data pack it held, once (code %t, %d balances)", coded, balanceCount)
		}
		pack.complete(t)
		if _, balanceCount := pack.fulfilment(); balanceCount != 1 {
			t.Fatalf("a later delivery fulfilled the data pack again, %d balances", balanceCount)
		}
	})
}

// A dispute lost before the data pack was fulfilled: never fulfilled, and
// recorded once; an inquiry withdraws nothing, so its data pack is fulfilled.
func TestStripeDataPackDisputeLostBeforeFulfilmentIsNeverFulfilled(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		lost := newStripeDataPackChargeTestPack(t, "pack_dispute_lost")
		lost.setDispute("needs_response")
		lost.deliverDispute(t, "charge.dispute.created", "needs_response")
		lost.setDispute(stripeDisputeStatusLost)
		lost.deliverDispute(t, "charge.dispute.closed", stripeDisputeStatusLost)
		for range 2 {
			lost.complete(t)
		}
		if coded, balanceCount := lost.fulfilment(); coded || balanceCount != 0 {
			t.Fatalf("a data pack whose dispute was lost was fulfilled (code %t, %d balances)", coded, balanceCount)
		}
		connect.AssertEqual(t, lost.refusals(t), 1)

		inquiry := newStripeDataPackChargeTestPack(t, "pack_inquiry")
		inquiry.setDispute("warning_needs_response")
		inquiry.complete(t)
		if coded, balanceCount := inquiry.fulfilment(); !coded || balanceCount != 1 {
			t.Fatalf("an inquiry must not hold a data pack (code %t, %d balances)", coded, balanceCount)
		}
		connect.AssertEqual(t, inquiry.refusals(t), 0)
	})
}
