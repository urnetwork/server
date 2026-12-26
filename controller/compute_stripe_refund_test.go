//go:build sidecar_pending

package controller

// Compute's refunds on Stripe (BAL-M12-14; DESIGN-COMPUTE §9.12) against the fake Stripe of compute_stripe_renew_test.go,
// the stand-in for CTEST's computetest.FakeStores until it lands: a lot's refund is a partial refund of its whole cents
// on its PaymentIntent, its metadata naming the ledger's reason and the lot, so its charge.refunded books nothing more;
// asked again for the lot, past any idempotency key's life, it finds that refund and makes none; a refund's second ask is
// queued in its own transaction; and network removal's
// compute step closes a network's account and leaves one with none alone.

import (
	"context"
	"errors"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A lot's refund is made once, with the ledger's metadata, however often it is asked.
func TestComputeRefundLotRefundsOnceALot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, fake, _ := newTestComputeRenew(tb)
		ctx := context.Background()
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
		if err := networkRemoveCloseCompute(removing, stores); err != nil {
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
		if err := networkRemoveCloseCompute(elsewhere, nil); err != nil {
			tb.Fatal(err)
		}
	})
}
