package controller

// A Stripe invoice whose payment went back before its credit
// (stripeCreditInvoicePaidInTx): a refund or a dispute processed while the
// invoice was not credited was recorded as unmatched, and the credit that came
// later granted the whole window for money returned. Needs the test database
// and redis (server.DefaultTestEnv).

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A refund in full and a dispute that withdrew the funds, which the refund
// leg processed before the invoices were credited, recorded refund_unmatched
// (nothing was credited to claw back). A run after, the listing credited the
// invoices, whose invoice.paid was lost, through the webhook's path: the whole
// window for money that went back, which nothing ended, because the refund
// was already in the ledger. The credit reads the ledger first: it is
// withheld, recorded once for support (credit_withheld). A partial refund
// still credits, and the dry run reports what the real run does.
func TestPaymentReconcileStripeWithholdsCreditRefundedFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		type reversedInvoice struct {
			name           string
			reversalId     string
			amountRefunded int64
			disputed       bool
			wantCredited   bool
			networkId      server.Id
		}
		invoices := []*reversedInvoice{
			{name: "refunded", reversalId: "re_synthetic_withheld_refunded", amountRefunded: 1000},
			{name: "disputed", reversalId: "dp_synthetic_withheld_disputed", disputed: true},
			{name: "partial", reversalId: "re_synthetic_withheld_partial", amountRefunded: 400, wantCredited: true},
		}
		invoiceId := func(invoice *reversedInvoice) string {
			return "in_synthetic_withheld_" + invoice.name
		}
		chargeId := func(invoice *reversedInvoice) string {
			return "ch_synthetic_withheld_" + invoice.name
		}
		listed := []map[string]any{}
		for _, invoice := range invoices {
			invoice.networkId = server.NewId()
			model.Testing_CreateNetwork(ctx, invoice.networkId, "withheld"+invoice.name, server.NewId())
			stripeEnv.fullInvoices[invoiceId(invoice)] = stripeTestFullInvoice(
				invoiceId(invoice), "sub_synthetic_withheld_"+invoice.name, invoice.networkId,
				now.Add(-30*time.Minute), now.Add(30*24*time.Hour),
				"active", false,
			)
			charge := stripeTestCharge(chargeId(invoice), 1000, invoice.amountRefunded, invoice.disputed)
			charge["invoice"] = invoiceId(invoice)
			stripeEnv.charges[chargeId(invoice)] = charge
			listed = append(listed, map[string]any{
				"id":          invoiceId(invoice),
				"object":      "invoice",
				"status":      "paid",
				"total":       1000,
				"amount_paid": 1000,
				"created":     now.Add(-30 * time.Minute).Unix(),
			})
		}
		stripeEnv.refunds = []map[string]any{
			{"id": "re_synthetic_withheld_refunded", "object": "refund", "charge": "ch_synthetic_withheld_refunded", "amount": 1000, "status": "succeeded"},
			{"id": "re_synthetic_withheld_partial", "object": "refund", "charge": "ch_synthetic_withheld_partial", "amount": 400, "status": "succeeded"},
		}
		stripeEnv.disputes = []map[string]any{
			{"id": "dp_synthetic_withheld_disputed", "object": "dispute", "charge": "ch_synthetic_withheld_disputed", "amount": 1000, "status": "needs_response"},
		}
		options := &PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}}

		// the refund leg processes the refunds and the dispute while nothing
		// is credited: nothing to claw back
		first, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, first.Errors, 0)
		for _, invoice := range invoices {
			action, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, invoice.reversalId)
			connect.AssertEqual(t, processed, true)
			connect.AssertEqual(t, action, model.PaymentReconcileActionRefundUnmatched)
		}

		// the invoices, whose invoice.paid was lost, are listed a run later
		stripeEnv.listInvoices = listed
		second, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, second.Errors, 0)
		for _, invoice := range invoices {
			if _, open := stripeTestActiveRenewalEnd(ctx, invoice.networkId, invoiceId(invoice)); open != invoice.wantCredited {
				t.Fatalf("%s: the invoice's window is open %t, want %t", invoice.name, open, invoice.wantCredited)
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, invoice.networkId), invoice.wantCredited)
			_, credited := model.GetStripeInvoiceNetworkId(ctx, invoiceId(invoice))
			connect.AssertEqual(t, credited, invoice.wantCredited)
			withheld := paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketStripe, "credit_withheld", invoiceId(invoice))
			if invoice.wantCredited {
				connect.AssertEqual(t, len(withheld), 0)
				continue
			}
			connect.AssertEqual(t, len(withheld), 1)
			connect.AssertEqual(t, withheld[0]["reason"], "payment_reversed")
			connect.AssertEqual(t, withheld[0]["reversal"], invoice.reversalId)
			connect.AssertEqual(t, withheld[0]["charge"], chargeId(invoice))
		}
		connect.AssertEqual(t, second.Credited, 1)

		// the next run lists them again (its overlap): nothing is credited, and
		// support still has one record of each
		third, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), options)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, third.Errors, 0)
		connect.AssertEqual(t, third.Credited, 0)
		for _, invoice := range invoices {
			wantWithheld := 1
			if invoice.wantCredited {
				wantWithheld = 0
			}
			connect.AssertEqual(t, len(paymentEventDetailsForEvidence(t, ctx, model.SubscriptionMarketStripe, "credit_withheld", invoiceId(invoice))), wantWithheld)
		}

		// a dry run reports the withheld credits, and no would_credit
		dryRun, err := RunPaymentReconciliationWithOptions(
			reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketStripe}, DryRun: true},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, dryRun.Errors, 0)
		connect.AssertEqual(t, dryRun.Credited, 0)
		dryEvents := model.GetPaymentReconciliationEvents(ctx, dryRun.RunId)
		connect.AssertEqual(t, countReconcileEvents(dryEvents, model.SubscriptionMarketStripe, "credit_withheld"), 2)
		for _, event := range dryEvents {
			if event.Action == "credit_withheld" {
				connect.AssertEqual(t, event.DryRun, true)
			}
		}
	})
}

// Marks the context of the refund whose first transaction
// stripeRefundBeginTracer waits for.
type stripeRefundBeginKey struct{}

// The query tracer of TestStripeRefundEndsACreditThatCommittedBeforeItsClawback:
// runs onBegin once, as the first transaction of a context carrying
// stripeRefundBeginKey begins, before its BEGIN reaches the database.
type stripeRefundBeginTracer struct {
	onBegin func()
	once    sync.Once
}

func (self *stripeRefundBeginTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if ctx.Value(stripeRefundBeginKey{}) != nil &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(data.SQL)), "begin") {
		self.once.Do(self.onBegin)
	}
	return ctx
}

func (*stripeRefundBeginTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// A refund processed as its invoice's credit committed. The refund read the
// stripe_invoice ledger before its transaction and found the invoice not
// credited, the credit committed the whole window, and the refund's
// transaction recorded the refund as unmatched: the window for money that
// went back stayed open, and nothing ended it. The refund reads the ledger in
// its transaction, under the invoice's lock, which the credit takes too, so
// whichever commits second sees the other. Here the credit commits at the
// moment the refund begins its transaction.
func TestStripeRefundEndsACreditThatCommittedBeforeItsClawback(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		networkId := server.NewId()
		invoiceId := "in_synthetic_refund_race"
		chargeId := "ch_synthetic_refund_race"
		refundId := "re_synthetic_refund_race"
		periodStart := now.Add(-time.Hour)
		windowEnd := now.Add(30 * 24 * time.Hour).Add(manualPaymentGracePeriod)

		creditCommitted := false
		tracer := &stripeRefundBeginTracer{onBegin: func() {
			// the invoice.paid delivery, on its own connection, commits first
			credited, err := stripeCreditInvoicePaid(ctx, networkId, invoiceId, model.UsdToNanoCents(7.0), periodStart, windowEnd)
			creditCommitted = err == nil && credited
		}}
		scope, err := server.NewTestPgQueryScope(t.Context(), tracer)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := scope.Close(); err != nil {
				t.Error(err)
			}
		}()
		model.Testing_CreateNetwork(ctx, networkId, "refundracecredit", server.NewId())

		refundSession := session.Testing_CreateClientSession(context.WithValue(ctx, stripeRefundBeginKey{}, true), nil)
		err = stripeHandleRefund(
			refundSession,
			refundId,
			chargeId,
			invoiceId,
			"",
			model.PaymentReconcileActionRefunded,
			"refund.created",
			1000,
			false,
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, creditCommitted, true)

		// the refund ended the window the credit committed
		if end, open := stripeTestActiveRenewalEnd(ctx, networkId, invoiceId); open {
			t.Fatalf("the refunded invoice's window is still open to %s", end)
		}
		action, processed := model.GetStripeRefundLedgerActionInConn(nil, ctx, refundId)
		connect.AssertEqual(t, processed, true)
		connect.AssertEqual(t, action, model.PaymentReconcileActionRefunded)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)
	})
}
