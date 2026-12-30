//go:build sidecar_pending

// Compute credit whose payment goes back, by a refund outside the ledger or a bank's chargeback, against the test
// database: whichever of its events come, how often and in which order, it is reversed once, never after its dispute was
// won, and a credit a person gave back stays. What no event told, the reconciliation finds (compute_stripe_reversal.go).
package controller

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A payment that bought a network compute credit, all of it unspent.
type testComputePayment struct {
	t         testing.TB
	ctx       context.Context
	instance  *ComputeServerStripe
	networkId server.Id
	intentId  string
	chargeId  string
	// the pay-as-you-go invoice it paid, "" for a pack
	invoiceId string
	cents     int64
	// what the charge says of itself
	metadata map[string]any
	nanoUsd  int64
	// the write-off suspended compute before any of this
	suspended bool
	// lists a refund of all of it at Stripe, with what its maker said of it, and its id
	refund func(metadata map[string]string) string
}

// A pack of 25 credits. Its payment is authorized, and neither captured nor credited before its event is delivered.
func newTestComputePackAuthorized(t testing.TB) (payment *testComputePayment, credit func()) {
	compute := newTestComputeStripeEnv(t)
	networkId, memberId := compute.network()
	checkoutSession := compute.checkout(&sidecarcontroller.ComputeCheckoutRequest{NetworkId: networkId, MemberId: memberId, Credits: 25})
	intentId := compute.fake.pay(checkoutSession.SessionId, "fp_synthetic_reversed")
	payment = &testComputePayment{
		t: t, ctx: compute.ctx, instance: compute.instance, networkId: networkId, intentId: intentId, chargeId: "ch_synthetic_" + intentId,
		cents: 2500, nanoUsd: 25 * sidecarmodel.ComputeCreditNanoUsd,
		metadata: map[string]any{ComputeStripeMetadataCompute: computeStripeMetadataVersion},
	}
	payment.refund = func(metadata map[string]string) string {
		compute.fake.stateLock.Lock()
		defer compute.fake.stateLock.Unlock()
		refundId := "re_synthetic_" + intentId
		compute.fake.refunds[payment.chargeId] = []map[string]any{{"id": refundId, "object": "refund", "amount": payment.cents, "status": "succeeded", "metadata": metadata}}
		return refundId
	}
	return payment, func() {
		compute.deliver(compute.fake.intentEvent("payment_intent.amount_capturable_updated", intentId))
	}
}

func newTestComputePackPaid(t testing.TB) *testComputePayment {
	payment, credit := newTestComputePackAuthorized(t)
	credit()
	return payment
}

// The payment of market's one invoice, which billed one block.
func newTestComputeInvoicePayment(t testing.TB, market *testComputePaygoMarket) *testComputePayment {
	t.Helper()
	payment := &testComputePayment{
		t: t, ctx: market.ctx, instance: market.instance, networkId: market.networkId, invoiceId: market.account.Invoices()[0].Id,
		metadata: map[string]any{}, nanoUsd: market.settings.PaygoBlockNanoUsd,
	}
	client, err := market.instance.client()
	if err == nil {
		payment.intentId, err = market.instance.invoiceIntent(market.ctx, client, payment.invoiceId)
	}
	if err != nil || payment.intentId == "" {
		t.Fatalf("the invoice's payment: %q %v", payment.intentId, err)
	}
	intent, err := client.V1PaymentIntents.Retrieve(market.ctx, payment.intentId, nil)
	if err != nil || intent.LatestCharge == nil {
		t.Fatalf("the payment: %+v %v", intent, err)
	}
	payment.chargeId, payment.cents = intent.LatestCharge.ID, intent.Amount
	payment.refund = func(metadata map[string]string) string {
		refund, err := client.V1Refunds.Create(market.ctx, &stripe.RefundCreateParams{PaymentIntent: stripe.String(payment.intentId), Metadata: metadata})
		if err != nil {
			t.Fatal(err)
		}
		return refund.ID
	}
	return payment
}

// An invoice of pay as you go, paid.
func newTestComputeInvoicePaid(t testing.TB) *testComputePayment {
	market := newTestComputePaygoMarket(t, 0, 1, computetest.FakeStripeCardSucceeds)
	market.step()
	market.deliver("invoice.paid", true)
	return newTestComputeInvoicePayment(t, market)
}

// An invoice of pay as you go that was written off and paid after all, so another lot stands in for its block's.
func newTestComputeInvoicePaidLate(t testing.TB) *testComputePayment {
	market := newTestComputePaygoMarket(t, 0, 1, computetest.FakeStripeCardDeclines)
	market.step()
	market.deliver("invoice.payment_failed", true)
	invoiceId := market.account.Invoices()[0].Id
	if err := market.account.Uncollectible(invoiceId); err != nil {
		t.Fatal(err)
	}
	market.deliver("invoice.marked_uncollectible", true)
	if err := market.account.SetCard(&computetest.FakeStripeCard{Label: "later", Behavior: computetest.FakeStripeCardSucceeds}); err != nil {
		t.Fatal(err)
	}
	if paid, err := market.account.PayWrittenOff(invoiceId); err != nil || !paid {
		t.Fatalf("the payment after the write-off: %t %v", paid, err)
	}
	market.deliver("invoice.paid", true)
	payment := newTestComputeInvoicePayment(t, market)
	payment.suspended = true
	return payment
}

var testComputePayments = []struct {
	name string
	make func(testing.TB) *testComputePayment
}{
	{"pack", newTestComputePackPaid},
	{"invoice", newTestComputeInvoicePaid},
	{"invoice_paid_late", newTestComputeInvoicePaidLate},
}

func (self *testComputePayment) requireBalance(nanoUsd int64) {
	self.t.Helper()
	balance, err := sidecarcontroller.ComputeBalanceOf(self.instance.deps.Env(), self.ctx, self.instance.deps.Ledger, self.networkId)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, balance.BalanceNanoUsd, nanoUsd)
}

// Whether compute is suspended for a person's review, as a chargeback leaves it.
func (self *testComputePayment) requireSuspended(suspended bool) {
	self.t.Helper()
	got, err := sidecarcontroller.ComputeChargebackSuspended(self.instance.deps.Env(), self.ctx, self.networkId)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, got, suspended || self.suspended)
}

func (self *testComputePayment) requireAlarms(kind string, count float64) {
	self.t.Helper()
	metrics, err := self.instance.deps.Env().Metrics()
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, metrics.(*sidecartest.FakeMetrics).Value("urnetwork_compute_alarms_total", kind), count)
}

// Whether the ledger of refunds and disputes holds reversalId.
func (self *testComputePayment) requireKnown(reversalId string, known bool) {
	self.t.Helper()
	_, got := model.GetStripeRefundLedgerActionInConn(nil, self.ctx, reversalId)
	connect.AssertEqual(self.t, got, known)
}

// Delivers an event of the payment twice, as Stripe may. It never reaches a plan's handlers.
func (self *testComputePayment) deliver(eventType string, object map[string]any) {
	self.t.Helper()
	body, err := json.Marshal(object)
	if err != nil {
		self.t.Fatal(err)
	}
	for range 2 {
		handled, _, err := self.instance.Webhook(self.ctx, &StripeWebhookArgs{Id: "evt_synthetic_" + eventType, Type: eventType, Data: &StripeEventData{Object: body}})
		if err != nil || !handled {
			self.t.Fatalf("%s: handled %t, %v", eventType, handled, err)
		}
	}
}

func (self *testComputePayment) dispute(disputeId string, status string) map[string]any {
	return map[string]any{"id": disputeId, "object": "dispute", "charge": self.chargeId, "payment_intent": self.intentId, "amount": self.cents, "status": status}
}

func (self *testComputePayment) charge(refundedCents int64) map[string]any {
	return map[string]any{
		"id": self.chargeId, "object": "charge", "payment_intent": self.intentId, "amount": self.cents, "amount_refunded": refundedCents,
		"captured": true, "metadata": self.metadata,
	}
}

// A person gives the payment's credit back after a review, as support does: under its own case.
func (self *testComputePayment) giveBack(caseId string) {
	self.t.Helper()
	answer, err := sidecarcontroller.ComputeCreditLot(self.instance.deps.Env(), self.ctx, self.instance.deps.Ledger, &sidecarcontroller.ComputeCreditRequest{
		NetworkId: self.networkId, Kind: sidecarmodel.ComputeLotKindAdjustment, Market: sidecarmodel.ComputeMarketManual, MarketRef: caseId, AmountNanoUsd: self.nanoUsd,
	})
	if err != nil || !answer.Credited {
		self.t.Fatalf("the credit given back: %+v %v", answer, err)
	}
}

// A chargeback takes the credit once for both its events, each delivered twice. Won, it asks for one review, and the
// credit given back then stays, whichever of its events comes again.
func TestComputeDisputeRepeatedAfterItsCreditCameBack(t *testing.T) {
	for _, c := range testComputePayments {
		t.Run(c.name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				const disputeId = "dp_synthetic_repeated"
				payment := c.make(t)
				payment.requireBalance(payment.nanoUsd)
				payment.deliver("charge.dispute.created", payment.dispute(disputeId, "warning_needs_response"))
				payment.requireBalance(payment.nanoUsd)
				payment.requireKnown(disputeId, false)

				events := func(status string) {
					for _, eventType := range []string{"charge.dispute.created", "charge.dispute.funds_withdrawn"} {
						payment.deliver(eventType, payment.dispute(disputeId, status))
					}
				}
				events("needs_response")
				payment.requireBalance(0)
				payment.requireSuspended(true)
				payment.requireKnown(disputeId, true)
				payment.requireAlarms(ComputeAlarmPurchaseDisputeWon, 0)

				payment.deliver("charge.dispute.closed", payment.dispute(disputeId, "won"))
				payment.requireBalance(0)
				payment.requireAlarms(ComputeAlarmPurchaseDisputeWon, 1)

				payment.giveBack("case_synthetic_repeated")
				events("needs_response")
				events("won")
				payment.deliver("charge.dispute.closed", payment.dispute(disputeId, "won"))
				payment.requireBalance(payment.nanoUsd)
				payment.requireAlarms(ComputeAlarmPurchaseDisputeWon, 1)
			})
		})
	}
}

// The suspension of a chargeback ends by the staff's own act after a review, and by nothing before it: not by credit bought
// later, nor by the end of an operator's hold.
func TestComputeDisputeReviewedByTheStaff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		const disputeId = "dp_synthetic_reviewed"
		payment := newTestComputePackPaid(t)
		reviewer := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
		previousEnv := abuseComputeHoldDeps.env
		abuseComputeHoldDeps.env = payment.instance.deps.Env
		t.Cleanup(func() { abuseComputeHoldDeps.env = previousEnv })
		act := func(fields string) any {
			t.Helper()
			result, err := AbuseStaffAction(payment.ctx, reviewer, []byte(`{"network_id":"`+payment.networkId.String()+`",`+fields+`}`))
			if err != nil {
				t.Fatal(err)
			}
			return result.Result
		}
		requireState := func(state sidecarmodel.ComputeAccountState) {
			t.Helper()
			got, err := sidecarcontroller.ComputeAccountStateOf(payment.instance.deps.Env(), payment.ctx, payment.networkId)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, got, state)
		}
		payment.deliver("charge.dispute.created", payment.dispute(disputeId, "needs_response"))
		payment.giveBack("case_synthetic_later")
		act(`"kind":"compute_resume"`)
		payment.requireSuspended(true)
		requireState(sidecarmodel.ComputeAccountStateSuspended)
		connect.AssertEqual(t, act(`"kind":"compute_hold"`).(*AbuseStaffComputeHoldRead).ChargebackSuspended, true)

		review := `"kind":"compute_resume","chargeback":true,"review":"case-17"`
		connect.AssertEqual(t, *act(review).(*AbuseStaffComputeChargebackView), AbuseStaffComputeChargebackView{NetworkId: payment.networkId, Reviewed: 1, State: "active"})
		payment.deliver("charge.dispute.funds_withdrawn", payment.dispute(disputeId, "needs_response"))
		payment.requireSuspended(false)
		requireState(sidecarmodel.ComputeAccountStateActive)
		payment.requireBalance(payment.nanoUsd)
		connect.AssertEqual(t, *act(review).(*AbuseStaffComputeChargebackView), AbuseStaffComputeChargebackView{NetworkId: payment.networkId, State: "active"})
		connect.AssertEqual(t, act(`"kind":"compute_hold"`).(*AbuseStaffComputeHoldRead).ChargebackSuspended, false)
	})
}

// Stripe orders no events. A dispute whose won close is the first to come takes nothing afterwards; another dispute's
// events, and a refund's, still do.
func TestComputeDisputeWonBeforeItsOtherEvents(t *testing.T) {
	for _, c := range testComputePayments {
		t.Run(c.name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				const wonId, lostId = "dp_synthetic_won_first", "dp_synthetic_lost"
				payment := c.make(t)
				payment.deliver("charge.dispute.closed", payment.dispute(wonId, "won"))
				for _, eventType := range []string{"charge.dispute.funds_withdrawn", "charge.dispute.created"} {
					payment.deliver(eventType, payment.dispute(wonId, "needs_response"))
				}
				payment.requireBalance(payment.nanoUsd)
				payment.requireSuspended(false)

				payment.deliver("charge.dispute.closed", payment.dispute(lostId, "lost"))
				payment.requireBalance(payment.nanoUsd)
				payment.deliver("charge.dispute.created", payment.dispute(lostId, "needs_response"))
				payment.requireBalance(0)
				payment.requireSuspended(true)
			})
		})
	}
}

// A refund in full outside the ledger takes the credit once for both its events, in either order, and one made since
// stays. A refund the ledger made itself took its credit when it was made, and takes nothing more.
func TestComputeRefundRepeatedAfterItsCreditCameBack(t *testing.T) {
	for _, c := range testComputePayments {
		for _, byLedger := range []bool{false, true} {
			name := c.name
			metadata := map[string]string{}
			if byLedger {
				name += "_by_ledger"
				metadata[ComputeStripeMetadataRefund] = "synthetic"
			}
			t.Run(name, func(t *testing.T) {
				server.DefaultTestEnv().Run(t, func(t testing.TB) {
					payment := c.make(t)
					refundId := payment.refund(metadata)
					refund := map[string]any{"id": refundId, "object": "refund", "charge": payment.chargeId, "payment_intent": payment.intentId, "amount": payment.cents, "status": "succeeded"}
					payment.deliver("refund.created", refund)
					payment.deliver("charge.refunded", payment.charge(payment.cents))
					payment.requireKnown(refundId, true)
					payment.requireSuspended(false)
					if byLedger {
						payment.requireBalance(payment.nanoUsd)
						return
					}
					payment.requireBalance(0)
					payment.giveBack("case_synthetic_refund")
					payment.deliver("charge.refunded", payment.charge(payment.cents))
					payment.deliver("refund.created", refund)
					payment.requireBalance(payment.nanoUsd)
				})
			})
		}
	}
}

// A chargeback whose first event comes before the invoice is known as paid takes nothing yet and is not taken for done:
// the next event does.
func TestComputeDisputeBeforeItsInvoiceIsPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		const disputeId = "dp_synthetic_early"
		market := newTestComputePaygoMarket(t, 0, 1, computetest.FakeStripeCardSucceeds)
		market.step()
		payment := newTestComputeInvoicePayment(t, market)
		payment.deliver("charge.dispute.created", payment.dispute(disputeId, "needs_response"))
		payment.requireKnown(disputeId, false)
		market.deliver("invoice.paid", true)
		payment.requireBalance(payment.nanoUsd)
		payment.deliver("charge.dispute.funds_withdrawn", payment.dispute(disputeId, "needs_response"))
		payment.requireKnown(disputeId, true)
		payment.requireBalance(0)
		payment.requireSuspended(true)
	})
}

// ----- the reconciliation -----

// Points the process at payment's instance, where no compute routes are mounted, as in the process that reconciles, and
// shows its charge at Stripe with a refund or a dispute that no event told of.
func (self *testComputePayment) lose(env *teamStripeTestEnv, disputeId string, refund map[string]any) {
	previousProcess := computeStripeProcess
	computeStripeProcess = func() *ComputeServerStripe { return self.instance }
	self.t.Cleanup(func() { computeStripeProcess = previousProcess })
	self.instance.deps.Active = func() bool { return false }
	env.stateLock.Lock()
	defer env.stateLock.Unlock()
	refundedCents := int64(0)
	if refund != nil {
		refund["charge"], refund["object"], refund["status"] = self.chargeId, "refund", "succeeded"
		refundedCents = refund["amount"].(int64)
		env.refunds = append(env.refunds, refund)
	}
	if disputeId != "" {
		env.disputes = append(env.disputes, self.dispute(disputeId, "needs_response"))
	}
	env.charges[self.chargeId] = self.charge(refundedCents)
	if self.invoiceId != "" {
		env.invoicePayments[self.intentId] = self.invoiceId
	}
}

// Every event of a refund and of a chargeback was lost: the reconciliation takes the credit once, as they would have. The
// event that comes after all takes nothing given back since, and a won close that was lost asks for one review.
func TestComputeReversalsFoundByTheReconciliation(t *testing.T) {
	for _, c := range testComputePayments {
		for _, disputed := range []bool{false, true} {
			name := c.name + "_refunded"
			if disputed {
				name = c.name + "_disputed"
			}
			t.Run(name, func(t *testing.T) {
				server.DefaultTestEnv().Run(t, func(t testing.TB) {
					const disputeId = "dp_synthetic_lost_events"
					env := newTeamStripeTestEnv(t)
					defer disableAllReconcileStores(t)()
					stripeReconcileHasCredentials = func() bool { return true }
					payment := c.make(t)
					reversalId := disputeId
					if disputed {
						payment.lose(env, disputeId, nil)
					} else {
						reversalId = payment.refund(map[string]string{})
						payment.lose(env, "", map[string]any{"id": reversalId, "amount": payment.cents})
					}
					for range 2 {
						runTestTeamReconciliation(t, payment.ctx)
						payment.requireBalance(0)
						payment.requireSuspended(disputed)
					}
					payment.requireKnown(reversalId, true)
					connect.AssertEqual(t, testCountStripeEvents(t, payment.ctx, model.PaymentReconcileActionEnded, reversalId), 1)
					connect.AssertEqual(t, testCountStripeEvents(t, payment.ctx, model.PaymentReconcileActionRefundUnmatched, reversalId), 0)

					payment.giveBack("case_synthetic_found")
					payment.instance.deps.Active = func() bool { return true }
					if !disputed {
						payment.deliver("charge.refunded", payment.charge(payment.cents))
						payment.requireBalance(payment.nanoUsd)
						return
					}
					payment.deliver("charge.dispute.created", payment.dispute(disputeId, "needs_response"))
					payment.requireBalance(payment.nanoUsd)
					env.stateLock.Lock()
					env.disputes[0]["status"] = "won"
					env.stateLock.Unlock()
					for range 2 {
						runTestTeamReconciliation(t, payment.ctx)
						payment.requireBalance(payment.nanoUsd)
						payment.requireAlarms(ComputeAlarmPurchaseDisputeWon, 1)
					}
					payment.deliver("charge.dispute.closed", payment.dispute(disputeId, "won"))
					payment.requireAlarms(ComputeAlarmPurchaseDisputeWon, 1)
					connect.AssertEqual(t, testCountStripeEvents(t, payment.ctx, model.PaymentReconcileActionDisputeWon, disputeId), 1)
				})
			})
		}
	}
}

// What the reconciliation leaves alone: a refund the ledger made itself, and one in part, which asks for a person once.
func TestComputeReconciliationKeepsWhatStaysPaid(t *testing.T) {
	for _, c := range testComputePayments {
		for _, byLedger := range []bool{false, true} {
			name := c.name + "_partial"
			if byLedger {
				name = c.name + "_by_ledger"
			}
			t.Run(name, func(t *testing.T) {
				server.DefaultTestEnv().Run(t, func(t testing.TB) {
					const refundId = "re_synthetic_kept"
					env := newTeamStripeTestEnv(t)
					defer disableAllReconcileStores(t)()
					stripeReconcileHasCredentials = func() bool { return true }
					payment := c.make(t)
					refund, alarms := map[string]any{"id": refundId, "amount": payment.cents / 2}, float64(1)
					if byLedger {
						refund["amount"], refund["metadata"], alarms = payment.cents, map[string]string{ComputeStripeMetadataRefund: "synthetic"}, 0
					}
					payment.lose(env, "", refund)
					for range 2 {
						runTestTeamReconciliation(t, payment.ctx)
						payment.requireBalance(payment.nanoUsd)
						payment.requireKnown(refundId, true)
						payment.requireAlarms(ComputeAlarmPurchaseRefundPartial, alarms)
					}
				})
			})
		}
	}
}

// A chargeback found before the credit it takes back is written is not taken for done: the run after the credit reverses
// it.
func TestComputeReversalFoundBeforeItsCredit(t *testing.T) {
	for _, invoiced := range []bool{false, true} {
		name := "pack"
		if invoiced {
			name = "invoice"
		}
		t.Run(name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				const disputeId = "dp_synthetic_found_early"
				env := newTeamStripeTestEnv(t)
				defer disableAllReconcileStores(t)()
				stripeReconcileHasCredentials = func() bool { return true }
				var payment *testComputePayment
				var credit func()
				if invoiced {
					market := newTestComputePaygoMarket(t, 0, 1, computetest.FakeStripeCardSucceeds)
					market.step()
					payment = newTestComputeInvoicePayment(t, market)
					credit = func() { market.deliver("invoice.paid", true) }
				} else {
					payment, credit = newTestComputePackAuthorized(t)
				}
				payment.lose(env, disputeId, nil)
				runTestTeamReconciliation(t, payment.ctx)
				payment.requireKnown(disputeId, false)

				payment.instance.deps.Active = func() bool { return true }
				credit()
				payment.requireBalance(payment.nanoUsd)
				payment.instance.deps.Active = func() bool { return false }
				runTestTeamReconciliation(t, payment.ctx)
				payment.requireKnown(disputeId, true)
				payment.requireBalance(0)
				payment.requireSuspended(true)
			})
		})
	}
}
