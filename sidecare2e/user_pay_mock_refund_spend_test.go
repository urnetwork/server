//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The owner's refund waits while an inference debit books against the same Stripe lot.
func TestE2eUserPay2MockRefundDuringSpend(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay2-mock-refund-spend")
		note := closing.tierNote(ctx, t, buyer)
		device := buyer.Owner()
		client := world.client(device)
		networkId := sidecar.Id(buyer.NetworkId)
		computeledger.RegisterComputeSpendableService("pay2-mock-refund-spend", computeLedgerStripeBuyer{networkId: networkId})
		const credits = 10
		const purchasedAmount = credits * computeLedgerCredit
		const spent = 3 * computeLedgerCredit
		const refundedAmount = purchasedAmount - spent
		intent, purchased := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: credits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		settlement := world.settleInference(ctx, device, spent)
		refund := world.refundWhileBookingInference(ctx, client, networkId, purchased.LotId)
		if refund == nil || refund.LotId != purchased.LotId || refund.RefundedNanoUsd != refundedAmount {
			t.Fatalf("refund for the lot while booking its debit = %+v, want %d nanodollars back", refund, refundedAmount)
		}
		balance, err := client.Balance(ctx)
		if err != nil || balance == nil || balance.BalanceNanoUsd != 0 || balance.AvailableNanoUsd != 0 ||
			balance.HeldNanoUsd != 0 || balance.State != sidecar.ComputeAccountStateSuspended {
			t.Fatalf("balance after booking and refund: %+v, %v", balance, err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
		retry, err := client.Refund(ctx, purchased.LotId)
		if err != nil || retry == nil || *retry != *refund {
			t.Fatalf("refund replay = %+v, %v, want the original result %+v", retry, err, refund)
		}
		if calls := world.stripe.RequestCount("POST /v1/refunds"); calls != 1 {
			t.Fatalf("the mock processor received %d refund requests, want one", calls)
		}
		world.checkCharge(intent, purchasedAmount, refundedAmount)
		world.book(ctx, networkId, 0)
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.BalanceNanoUsd != balance.BalanceNanoUsd || after.AvailableNanoUsd != balance.AvailableNanoUsd ||
			after.HeldNanoUsd != balance.HeldNanoUsd || after.State != balance.State || after.Version != balance.Version {
			t.Fatalf("replay changed the balance from %+v to %+v, %v", balance, after, err)
		}
		charges, err := client.Charges(ctx, "")
		if err != nil || charges == nil || charges.NextCursor != "" || len(charges.Charges) != 1 {
			t.Fatalf("charge page after refund replay: %+v, %v", charges, err)
		}
		charge := charges.Charges[0].Charge
		if charge == nil || charge.ChargeId != settlement.OpKey || charge.Kind != sidecar.ComputeChargeKindInference ||
			charge.AmountNanoUsd != spent || charge.SidecarId != device.Sidecar().Identity().SidecarId ||
			charge.MemberId == nil || *charge.MemberId != device.MemberId {
			t.Fatalf("the original inference charge must stand after the lot refund: %+v", charge)
		}
		world.checkRefundSpendLot(ctx, intent, purchased, settlement, refundedAmount)
		t.Log("the queued refund returned only unspent Stripe credit and retained the original inference debit")
		wallet := paySoloWallet(buyer, note, purchasedAmount, refundedAmount, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spent})
		wallet.says = []string{"state      " + string(sidecar.ComputeAccountStateSuspended)}
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}

func (self *computeLedgerStripeFixture) refundWhileBookingInference(parent context.Context, client *sidecar.ComputeClient, networkId, lotId sidecar.Id) *sidecar.ComputeRefund {
	t := self.t
	t.Helper()
	ctx, cancel := self.StepContext(parent, 15*time.Second)
	defer cancel()
	shard := computemodel.ComputeOpShard(self.settings, networkId)
	net := self.t3.Net()
	barriers := net.Barriers()
	actor := net.Actors().Actor(ctx, "pay2-book-inference")
	site := sidecartest.BarrierSite("compute_book.commit.before", "shard:"+strconv.Itoa(int(shard)))
	if err := barriers.Arm(site, actor.Name(), 0); err != nil {
		t.Fatal(err)
	}
	booking := barriers.Start(actor, func() error {
		result, err := computeledger.ComputeBook(self.env, actor.Context(), self.settings, shard)
		if err == nil && result.BookedCount != 1 {
			return fmt.Errorf("booking applied %d charges, want one", result.BookedCount)
		}
		return err
	})
	if err := barriers.AwaitHeldOrEnded(ctx, site, actor.Name(), booking); err != nil {
		actor.Kill()
		barriers.AbandonHeld(actor.Name())
		t.Fatalf("pause the inference booking before commit: %v", err)
	}
	actorSite := sidecartest.ActorBarrierSite(actor.Name(), site)
	var refund *sidecar.ComputeRefund
	var refundErr error
	refundDone := make(chan struct{})
	go func() {
		defer close(refundDone)
		refund, refundErr = client.Refund(ctx, lotId)
	}()
	defer func() {
		cancel()
		_ = barriers.Release(actorSite)
		<-booking.Ended()
		<-refundDone
	}()
	if err := awaitRefundSpendFence(ctx, self.env, networkId, refundDone); err != nil {
		select {
		case <-refundDone:
			t.Fatalf("refund ended before booking was released: %+v, %v (%v)", refund, refundErr, err)
		default:
			t.Fatalf("wait for the refund at the buyer's ledger fence: %v", err)
		}
	}
	if calls := self.stripe.RequestCount("POST /v1/refunds"); calls != 0 {
		t.Fatalf("the processor received %d refund requests before the debit committed", calls)
	}
	if err := barriers.Release(actorSite); err != nil {
		t.Fatal(err)
	}
	<-booking.Ended()
	if err := booking.Err(); err != nil {
		t.Fatal(err)
	}
	<-refundDone
	if refundErr != nil {
		t.Fatalf("refund after the concurrent lot debit: %v", refundErr)
	}
	return refund
}

// Observe PostgreSQL's actual waiter before allowing the booking to commit.
func awaitRefundSpendFence(ctx context.Context, env operator.Env, networkId sidecar.Id, refundDone <-chan struct{}) error {
	db, err := env.Db()
	if err != nil {
		return err
	}
	return db.Db(ctx, func(conn operator.DbConn) error {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			// PostgreSQL stores the high and low words of the ledger's bigint advisory key separately.
			rows, err := conn.Query(ctx, `
				WITH fence AS (SELECT hashtextextended($1, 0) AS key)
				SELECT EXISTS (
					SELECT 1 FROM pg_locks, fence
					WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
					  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
					  AND classid::bigint = ((key >> 32) & 4294967295)
					  AND objid::bigint = (key & 4294967295)
				)
			`, "compute_fence:"+networkId.String())
			if err != nil {
				return err
			}
			var waiting bool
			if rows.Next() {
				err = rows.Scan(&waiting)
			}
			rows.Close()
			if err != nil {
				return err
			}
			if err := rows.Err(); err != nil || waiting {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-refundDone:
				return fmt.Errorf("the refund finished without an observed fence wait")
			case <-tick.C:
			}
		}
	}, operator.DbReadWrite, operator.DbRetryNone)
}

func (self *computeLedgerStripeFixture) checkRefundSpendLot(ctx context.Context, intent string, purchased *sidecar.ComputeLotRow,
	settlement *computeledger.ComputeSettleRequest, refunded int64) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		lot, err := computemodel.ComputeLotByMarketRefInTx(self.env, ctx, tx, computemodel.ComputeMarketStripe, intent, false)
		if err != nil {
			return err
		}
		if lot == nil || lot.LotId != purchased.LotId || lot.NetworkId != settlement.NetworkId ||
			lot.AmountNanoUsd != purchased.AmountNanoUsd || lot.RemainingNanoUsd != 0 || lot.ReversedTime != nil ||
			lot.RefundedNanoUsd == nil || *lot.RefundedNanoUsd != refunded {
			return fmt.Errorf("Stripe lot after the debit and refund = %+v, want %d refunded and zero remaining", lot, refunded)
		}
		draws, err := computemodel.ComputeChargeDrawsInTx(self.env, ctx, tx, []sidecar.Id{settlement.OpKey})
		if err != nil {
			return err
		}
		rows := draws[settlement.OpKey]
		if len(rows) != 1 || rows[0].DrawIndex != 0 || rows[0].LotId != lot.LotId || rows[0].AmountNanoUsd != settlement.Outcome.AmountNanoUsd {
			return fmt.Errorf("the charge must retain one full draw from the refunded lot: %+v", rows)
		}
		return nil
	}, operator.DbIsolationRepeatableRead, operator.DbReadOnly)
	if err != nil {
		t.Fatal(err)
	}
}
