//go:build sidecar_pending

package controller

// A compute tier's payment that goes back on Stripe (DESIGN-COMPUTE §9.11, §9.12, §48.6; server/PRO-GRANT-CYCLE.md),
// against the fake Stripe: its lot is reversed and, where it paid for a month, the Pro that the month brought ends.

import (
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	servermodel "github.com/urnetwork/server/model"
)

// The latest invoice of subscriptionId, which is paid, and the PaymentIntent that paid it.
func (self *testComputePayOnce) latestPayment(subscriptionId string) (invoiceId string, intentId string) {
	self.t.Helper()
	invoiceIds := self.rail.SubscriptionInvoices(subscriptionId)
	invoiceId = invoiceIds[len(invoiceIds)-1]
	client, err := self.instance.client()
	if err != nil {
		self.t.Fatal(err)
	}
	intentId, err = self.instance.invoiceIntent(self.ctx, client, invoiceId)
	if err != nil || intentId == "" {
		self.t.Fatalf("the payment of %s: %q %v", invoiceId, intentId, err)
	}
	return invoiceId, intentId
}

// Refunds cents of intentId as Stripe's dashboard does, all of it for 0, with metadata on the refund.
func (self *testComputePayOnce) refund(intentId string, cents int64, metadata map[string]string) {
	self.t.Helper()
	client, err := self.instance.client()
	if err != nil {
		self.t.Fatal(err)
	}
	params := &stripe.RefundCreateParams{PaymentIntent: stripe.String(intentId), Metadata: metadata}
	if 0 < cents {
		params.Amount = stripe.Int64(cents)
	}
	if _, err := client.V1Refunds.Create(self.ctx, params); err != nil {
		self.t.Fatal(err)
	}
}

// Fails the case where the lot of intentId isn't credited, or its reversal, the network's Pro or its wait for a review
// is not as said.
func (self *testComputePayOnce) requireReversed(step string, intentId string, reversed bool, pro bool, review bool) {
	self.t.Helper()
	lot, err := self.instance.lotOf(self.ctx, intentId)
	if err != nil || lot == nil {
		self.t.Fatalf("%s: the payment's lot: %+v %v", step, lot, err)
	}
	if got := lot.ReversedTime != nil; got != reversed {
		self.t.Fatalf("%s: the payment's lot is reversed %t, want %t", step, got, reversed)
	}
	if got := servermodel.IsProNetworkFresh(self.ctx, self.networkId); got != pro {
		self.t.Fatalf("%s: the network has Pro %t, want %t", step, got, pro)
	}
	if got, err := sidecarcontroller.ComputeChargebackSuspended(self.env, self.ctx, self.networkId); err != nil || got != review {
		self.t.Fatalf("%s: waits for a review %t, want %t, %v", step, got, review, err)
	}
	if requests := self.rail.NotBuiltRequests(); len(requests) != 0 {
		self.t.Fatalf("%s: unexpected Stripe calls %v", step, requests)
	}
}

// The events of a payment that went back.
var testComputeWentBackEvents = []string{"charge.refunded", "charge.dispute.created", "charge.dispute.funds_withdrawn"}

// A tier's month whose payment goes back in full ends the Pro that it brought, as a store's refund of a month does. A
// refund in part ends nothing, and neither does one of an upgrade's invoice, which brought no Pro of its own: its lot
// is reversed and the month that was paid before keeps its credit and its Pro.
func TestComputeStripeTierMonthThatWentBackEndsItsPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for _, test := range []struct {
			name string
			// the plan was moved up in its month, and that payment goes back
			upgrade bool
			// refunded at Stripe rather than taken back by the payer's bank, by so many cents, 0 for all
			refunded bool
			cents    int64
			reversed bool
			pro      bool
		}{
			{name: "refunded", refunded: true, reversed: true},
			{name: "charged-back", reversed: true},
			{name: "refunded-in-part", refunded: true, cents: 100, pro: true},
			{name: "upgrade-refunded", upgrade: true, refunded: true, reversed: true, pro: true},
			{name: "upgrade-charged-back", upgrade: true, reversed: true, pro: true},
		} {
			self := newTestComputePayOnce(tb, "back-"+test.name)
			subscriptionId := self.buy(sidecar.ComputeTierMini)
			_, monthIntentId := self.latestPayment(subscriptionId)
			intentId := monthIntentId
			if test.upgrade {
				self.clock.Advance(10 * 24 * time.Hour)
				self.change(sidecar.ComputeTierPro, subscriptionId)
				self.deliver(false, "invoice.paid", "customer.subscription.updated")
				_, intentId = self.latestPayment(subscriptionId)
				if intentId == monthIntentId {
					tb.Fatalf("%s: the move up has no payment of its own", test.name)
				}
			}
			self.requireReversed(test.name+", paid", intentId, false, true, false)

			if test.refunded {
				self.refund(intentId, test.cents, nil)
			} else if _, err := self.rail.Dispute(intentId, "fraudulent"); err != nil {
				tb.Fatal(err)
			}
			self.deliver(false, testComputeWentBackEvents...)
			self.requireReversed(test.name, intentId, test.reversed, test.pro, !test.refunded)
			if test.upgrade {
				self.requireReversed(test.name+", the month", monthIntentId, false, true, !test.refunded)
			}
		}
	})
}
