//go:build sidecar_pending

package controller

// Compute's refunds on Stripe (BAL-M12-14; DESIGN-COMPUTE §9.12) against the fake Stripe of compute_stripe_renew_test.go,
// the stand-in for CTEST's computetest.FakeStores until it lands: a lot's refund is a partial refund of its whole cents
// on its PaymentIntent, its metadata naming the ledger's reason and the lot, so its charge.refunded books nothing more;
// asked again for the lot, past any idempotency key's life, it finds that refund and makes none; a refund's second ask is
// queued in its own transaction; a month the customer's credit paid for goes back to that credit; and network removal's
// compute step closes a network's account and leaves one with none alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A lot's refund is made once, with the ledger's metadata, however often it is asked.
func TestComputeRefundLotRefundsOnceALot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		ctx := context.Background()
		fake.stateLock.Lock()
		fake.intents["pi_synthetic_refund"] = map[string]any{"id": "pi_synthetic_refund", "object": "payment_intent", "status": "succeeded", "amount": 1000}
		fake.stateLock.Unlock()
		lotId := server.NewId()
		request := &sidecarcontroller.ComputeStripeLotRefund{PaymentIntentId: "pi_synthetic_refund", LotId: lotId, AmountCents: 499, Reason: sidecarcontroller.ComputeRefundReasonSelfServe}
		for i := 0; i < 3; i += 1 {
			if err := instance.RefundLot(ctx, request); err != nil {
				tb.Fatal(err)
			}
		}
		fake.stateLock.Lock()
		refunds := append([]map[string]string{}, fake.refundsMade()...)
		fake.stateLock.Unlock()
		if len(refunds) != 1 {
			tb.Fatalf("%d refunds made", len(refunds))
		}
		refund := refunds[0]
		if refund["payment_intent"] != "pi_synthetic_refund" || refund["amount"] != "499" || refund["metadata[compute_refund]"] != "self_serve" ||
			refund["metadata[compute_refund_lot]"] != lotId.String() {
			tb.Fatalf("the refund: %v", refund)
		}
		// another lot of the same PaymentIntent is its own refund
		if err := instance.RefundLot(ctx, &sidecarcontroller.ComputeStripeLotRefund{PaymentIntentId: "pi_synthetic_refund", LotId: server.NewId(), AmountCents: 100, Reason: sidecarcontroller.ComputeRefundReasonClosure}); err != nil {
			tb.Fatal(err)
		}
		fake.stateLock.Lock()
		count := len(fake.refundsMade())
		fake.stateLock.Unlock()
		if count != 2 {
			tb.Fatalf("%d refunds after a second lot", count)
		}
	})
}

// What Stripe took and a card's company sent back is told apart from what arrived, and from refunds that are not the
// ledger's.
func TestComputeRefundsThatStripeSentBackAreTheLedgersAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		refund := func(id string, created int64, status string, metadata map[string]any) map[string]any {
			return map[string]any{"id": id, "object": "refund", "amount": 2500, "status": status, "failure_reason": "lost_or_stolen_card", "payment_intent": "pi_" + id, "created": created, "metadata": metadata}
		}
		lotId := server.NewId().String()
		ours := map[string]any{ComputeStripeMetadataRefund: "self_serve", computeStripeMetadataRefundLot: lotId}
		fake.stateLock.Lock()
		fake.refundsByTime = []map[string]any{
			refund("re_arrived", 1_790_000_000, "succeeded", ours), refund("re_waits", 1_790_000_000, "pending", ours), refund("re_back", 1_790_000_000, "failed", ours),
			refund("re_elsewhere", 1_790_000_000, "failed", map[string]any{}), refund("re_stopped", 1_790_000_000, "canceled", map[string]any{ComputeStripeMetadataRefund: "closed"}),
			refund("re_older", 1_780_000_000, "failed", ours),
		}
		fake.stateLock.Unlock()
		failed, err := instance.FailedRefunds(context.Background(), time.Unix(1_789_000_000, 0))
		if err != nil || len(failed) != 2 {
			tb.Fatalf("read %v, %v", failed, err)
		}
		if want := (ComputeStripeFailedRefund{PaymentIntentId: "pi_re_back", LotId: lotId, AmountCents: 2500, Reason: "self_serve", FailureReason: "lost_or_stolen_card", CreateTime: time.Unix(1_790_000_000, 0).UTC()}); *failed[0] != want {
			tb.Fatalf("read %+v, want %+v", *failed[0], want)
		}
		if failed[1].PaymentIntentId != "pi_re_stopped" || failed[1].LotId != "" {
			tb.Fatalf("read %+v", *failed[1])
		}
	})
}

// An owed refund is one queued run a lot, due when it is said, exactly where the refund's transaction commits.
func TestComputeRefundOwedIsQueuedWithItsTransaction(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, env := newTestComputeRenew(tb)
		ctx := context.Background()
		db, err := env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		lotId, runAt := server.NewId(), server.NowUtc().Add(5*time.Minute).Truncate(time.Millisecond)
		queued := func() (count int, at time.Time) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*), coalesce(min(run_at), now()) FROM pending_task WHERE run_once_key LIKE '%' || $1 || '%'`, lotId.String()).Scan(&count, &at))
			})
			return count, at
		}
		undone := errors.New("the refund's transaction is undone")
		owe := func(end error) error {
			return db.Tx(ctx, func(tx operator.DbTx) error {
				if err := instance.OweInTx(env, ctx, tx, lotId, runAt); err != nil {
					return err
				}
				return end
			})
		}
		if err := owe(undone); !errors.Is(err, undone) {
			tb.Fatal(err)
		}
		if count, _ := queued(); count != 0 {
			tb.Fatalf("%d runs of a refund that was undone", count)
		}
		for range 2 {
			if err := owe(nil); err != nil {
				tb.Fatal(err)
			}
		}
		if count, at := queued(); count != 1 || !at.UTC().Truncate(time.Millisecond).Equal(runAt) {
			tb.Fatalf("%d runs, the first at %v, want one at %v", count, at.UTC(), runAt)
		}
	})
}

// Stripe takes what is unused of a Pro a tier replaced off the tier's first months, and charges the card for the rest, or
// nothing. A month's refund goes back the way it was paid: to the card what it paid, and the rest to the customer's credit,
// each once however often it is asked, also where the first ask was cut between the two.
func TestComputeRefundLotOfAMonthPaidFromCredit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const fromCredit = 250
		for i, test := range []struct {
			// the days gone of the year of Pro the tier replaces
			days int
			// whether the card paid any of the month
			card bool
		}{{0, false}, {265, true}} {
			self := newTestComputePayOnce(tb, fmt.Sprintf("refund-credit-%d", i))
			customer, err := self.instance.ComputeStripeCustomer(self.ctx, self.networkId, self.payerId)
			if err != nil {
				tb.Fatal(err)
			}
			subscriptionId, _, err := self.rail.AddYearlySubscription(customer, "prod_pro", testComputeProYearCents, map[string]string{
				stripeMetadataNetworkId: self.networkId.String(), stripeMetadataProPayer: self.payerId.String(),
			}, testComputePayOnceCard("pays", computetest.FakeStripeCardSucceeds), self.clock.Now().AddDate(0, 0, -test.days))
			if err != nil {
				tb.Fatal(err)
			}
			self.delivered[self.rail.Events().Last("invoice.paid").Id] = true
			self.change(sidecar.ComputeTierMini, "")
			self.deliver(false, "invoice.paid")

			invoiceIds := self.rail.SubscriptionInvoices(subscriptionId)
			paymentRef := invoiceIds[len(invoiceIds)-1]
			paid := self.rail.Invoice(paymentRef)["amount_paid"].(int64)
			if test.card {
				client, err := self.instance.client()
				if err != nil {
					tb.Fatal(err)
				}
				if paymentRef, err = self.instance.invoiceIntent(self.ctx, client, paymentRef); err != nil {
					tb.Fatal(err)
				}
			}
			lot, err := self.instance.lotOf(self.ctx, paymentRef)
			if err != nil || lot == nil || lot.AmountNanoUsd < (paid+fromCredit)*computeStripeNanoUsdPerCent || (0 < paid) != test.card {
				tb.Fatalf("%d days into the year: the month's lot %+v, %v, %d cents of it paid by card", test.days, lot, err, paid)
			}
			before, err := self.rail.CustomerBalance(customer)
			if err != nil {
				tb.Fatal(err)
			}
			request := &sidecarcontroller.ComputeStripeLotRefund{
				PaymentIntentId: paymentRef, LotId: lot.LotId, AmountCents: paid + fromCredit, Reason: sidecarcontroller.ComputeRefundReasonSelfServe,
			}
			cutting := true
			self.cutRequests(func(form url.Values) bool {
				return cutting && form.Get("amount") == fmt.Sprint(-fromCredit)
			})
			if err := self.instance.RefundLot(self.ctx, request); err == nil {
				tb.Fatalf("%d days into the year: refunded with the credit's answer cut", test.days)
			}
			cutting = false
			for range 2 {
				if err := self.instance.RefundLot(self.ctx, request); err != nil {
					tb.Fatal(err)
				}
				after, err := self.rail.CustomerBalance(customer)
				if err != nil || before-after != fromCredit {
					tb.Fatalf("%d days into the year: %d cents went back to the customer's credit, %v, want %d", test.days, before-after, err, fromCredit)
				}
				if refunded := testComputeLotRefunded(tb, self.rail, lot.LotId); refunded != paid {
					tb.Fatalf("%d days into the year: %d cents went back to the card, which paid %d", test.days, refunded, paid)
				}
			}
		}
	})
}

// What rail refunded on cards for lotId, in cents.
func testComputeLotRefunded(t testing.TB, rail *computetest.FakeStripe, lotId operator.Id) int64 {
	t.Helper()
	cents := int64(0)
	for _, sent := range rail.Events().All() {
		if sent.Type != "refund.created" {
			continue
		}
		event := &StripeWebhookArgs{}
		if err := json.Unmarshal(sent.Body, event); err != nil {
			t.Fatal(err)
		}
		refund := &struct {
			Amount   int64             `json:"amount"`
			Metadata map[string]string `json:"metadata"`
		}{}
		if err := json.Unmarshal(event.Data.Object, refund); err != nil {
			t.Fatal(err)
		}
		if refund.Metadata[computeStripeMetadataRefundLot] == lotId.String() {
			cents += refund.Amount
		}
	}
	return cents
}

// Closes networkId's compute account as its removal does, one it holds an adjustment in, which goes back to no card.
func testComputeCloseAccount(t testing.TB, env operator.Env, networkId server.Id) {
	t.Helper()
	ctx := context.Background()
	if _, err := sidecarcontroller.ComputeCreditLot(env, ctx, model.DefaultComputeLedgerSettings(), &sidecarcontroller.ComputeCreditRequest{
		NetworkId: networkId, Kind: model.ComputeLotKindAdjustment, Market: model.ComputeMarketManual,
		MarketRef: "case_synthetic_" + networkId.String(), AmountNanoUsd: 3 * model.ComputeCreditNanoUsd,
	}); err != nil {
		t.Fatal(err)
	}
	before := networkRemoveComputeEnv
	networkRemoveComputeEnv = func() operator.Env { return env }
	defer func() { networkRemoveComputeEnv = before }()
	removing := &session.ClientSession{Ctx: ctx, ByJwt: &session.ByJwt{NetworkId: networkId}}
	stores, err := networkRemoveComputeStores(removing)
	if err != nil {
		t.Fatal(err)
	}
	if err := networkRemoveCloseCompute(removing, stores, func() {}); err != nil {
		t.Fatal(err)
	}
}

// A payment may reach an account that closed after its payer paid, and by then have gone back to them: refunded by hand, or
// taken back by their bank, after which Stripe refunds it no more. Its event is done with, a pack's as a top-up's, credits
// nothing and is no failure for good. A refund that Stripe refuses for another reason is asked again.
func TestComputeClosedAccountTakesAPaymentThatWentBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for _, test := range []struct {
			code     string
			gaveBack bool
		}{{"charge_already_refunded", true}, {"charge_disputed", true}, {"balance_insufficient", false}} {
			compute := newTestComputeStripeEnv(tb)
			networkId, memberId := compute.network()
			checkout := compute.checkout(&sidecarcontroller.ComputeCheckoutRequest{NetworkId: networkId, MemberId: memberId, Credits: 25})
			packId := compute.fake.pay(checkout.SessionId, "fp_synthetic_closed_"+test.code)
			compute.fake.stateLock.Lock()
			compute.fake.intents[packId]["status"] = "succeeded"
			compute.fake.refundError = test.code
			compute.fake.stateLock.Unlock()
			testComputeCloseAccount(tb, compute.env, networkId)

			renew, renewFake, renewEnv := newTestComputeRenew(tb)
			renewNetworkId := server.NewId()
			charge, err := renew.ChargeOffSession(compute.ctx, &sidecarcontroller.ComputeOffSessionCharge{
				NetworkId: renewNetworkId, PayerMemberId: server.NewId(), StripeCustomerId: "cus_synthetic_renew", StripePaymentMethodId: "pm_synthetic_renew",
				PackCredits: 20, AmountNanoUsd: 20 * model.ComputeCreditNanoUsd, IdempotencyKey: "compute_top_up_synthetic_" + test.code,
			})
			if err != nil {
				tb.Fatal(err)
			}
			renewFake.stateLock.Lock()
			renewFake.refundError = test.code
			topUpEvent := testComputeRenewEvent("payment_intent.succeeded", renewFake.intents[charge.PaymentIntentId])
			renewFake.stateLock.Unlock()
			testComputeCloseAccount(tb, renewEnv, renewNetworkId)

			for _, payment := range []struct {
				what     string
				instance *ComputeServerStripe
				event    *StripeWebhookArgs
				intentId string
			}{
				{"a pack", compute.instance, compute.fake.intentEvent("payment_intent.succeeded", packId), packId},
				{"a top-up", renew, topUpEvent, charge.PaymentIntentId},
			} {
				for range 2 {
					handled, _, err := payment.instance.Webhook(compute.ctx, payment.event)
					if !handled || (err == nil) != test.gaveBack {
						tb.Fatalf("%s's payment, its refund refused as %s: handled %t, %v", payment.what, test.code, handled, err)
					}
				}
				if lot, err := payment.instance.lotOf(compute.ctx, payment.intentId); err != nil || lot != nil {
					tb.Fatalf("%s's payment credited a closed account: %+v, %v", payment.what, lot, err)
				}
			}
		}
	})
}

// Network removal's compute step closes the account of a network that holds one, refunding nothing that is not a
// Stripe lot, and passes over a network with none.
func TestNetworkRemoveClosesTheComputeAccount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		_, _, env := newTestComputeRenew(tb)
		ctx := context.Background()
		before := networkRemoveComputeEnv
		networkRemoveComputeEnv = func() operator.Env { return env }
		defer func() { networkRemoveComputeEnv = before }()
		networkId := server.NewId()
		ledger := model.DefaultComputeLedgerSettings()
		if _, err := sidecarcontroller.ComputeCreditLot(env, ctx, ledger, &sidecarcontroller.ComputeCreditRequest{
			NetworkId: networkId, Kind: model.ComputeLotKindAdjustment, Market: model.ComputeMarketManual,
			MarketRef: "case_synthetic_" + networkId.String(), AmountNanoUsd: 3 * model.ComputeCreditNanoUsd,
		}); err != nil {
			tb.Fatal(err)
		}
		removing := &session.ClientSession{Ctx: ctx, ByJwt: &session.ByJwt{NetworkId: networkId}}
		stores, err := networkRemoveComputeStores(removing)
		if err != nil || len(stores.AppStoreTransactionIds) != 0 || len(stores.GooglePlayPurchaseTokens) != 0 || stores.Truncated {
			tb.Fatalf("the store read: %+v %v", stores, err)
		}
		if err := networkRemoveCloseCompute(removing, stores, func() {}); err != nil {
			tb.Fatal(err)
		}
		state, err := sidecarcontroller.ComputeAccountStateOf(env, ctx, networkId)
		if err != nil || state != model.ComputeAccountStateClosed {
			tb.Fatalf("the account after the step: %s %v", state, err)
		}
		// a network with no account has nothing to close
		elsewhere := &session.ClientSession{Ctx: ctx, ByJwt: &session.ByJwt{NetworkId: server.NewId()}}
		if stores, err := networkRemoveComputeStores(elsewhere); err != nil || len(stores.AppStoreTransactionIds) != 0 || len(stores.GooglePlayPurchaseTokens) != 0 {
			tb.Fatalf("the store read of a network with no compute state: %+v %v", stores, err)
		}
		if err := networkRemoveCloseCompute(elsewhere, nil, func() {}); err != nil {
			tb.Fatal(err)
		}
	})
}
