//go:build sidecar_pending

// What a pay-as-you-go block owes and gives back once its invoice moves on (DESIGN-COMPUTE §48.9, §9.11, §9.12): the
// invoices of a subscription the network has left, a payment that comes after the block was written off, one that went
// back, an unspent block's refund, a deletion with one unspent, and the gates that open with a first payment.
package computet3

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

var (
	computeT3PaygoOnce  sync.Once
	computeT3PaygoMeter = &testPaygoMeter{reports: map[string]int{}}
)

// Registers the meter a closure ends a subscription on, once a process.
func computeT3PaygoRegister() {
	computeT3PaygoOnce.Do(func() {
		controller.RegisterComputePaygoStripe(computeT3PaygoMeter)
	})
}

// One worker cycle: its outcome.
func (self *computeT3Renewing) paygoStep(meter *testPaygoMeter) string {
	self.t3.t.Helper()
	outcome, err := controller.ComputePaygoStep(self.env, self.t3.ctx, self.settings, self.networkId, meter)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return outcome
}

// The state as the routes answer it.
func (self *computeT3Renewing) paygo() *model.ComputePaygo {
	self.t3.t.Helper()
	row, err := controller.ComputePaygoOf(self.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return row
}

// Applies an event of invoiceId, of blocks on a subscription's item, twice, as a market may deliver it.
func (self *computeT3Renewing) paygoInvoice(setup *model.ComputePaygoBilling, invoiceId string, blocks int64, paid bool, final bool) {
	self.t3.t.Helper()
	for range 2 {
		if err := controller.ComputePaygoApplyInvoice(self.env, self.t3.ctx, self.settings, &model.ComputePaygoInvoice{
			NetworkId: self.networkId, StripeSub: setup.StripeSub, ItemId: setup.ItemId, Team: setup.Team, Start: setup.Anchor,
			End: self.clock.Now().Add(time.Minute), InvoiceId: invoiceId, Blocks: blocks, Paid: paid, Final: final,
		}); err != nil {
			self.t3.t.Fatal(err)
		}
	}
}

// The network's blocks, oldest first.
func (self *computeT3Renewing) paygoLots() []server.Id {
	self.t3.t.Helper()
	return self.lotIds(model.ComputeLotKindPaygoBlock)
}

// A network that moved its pay as you go to a Team's subscription still settles what its own one billed: the block the
// old invoice paid no longer counts against the new limit, and one it failed to pay suspends the sale until it is paid.
func TestComputePaygoFormerSubscriptionsInvoiceSettlesItsBlocks(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		n, person, meter := testPaygoNetworkOf(t3, false)
		block := n.settings.PaygoBlockNanoUsd
		n.spend(computeT3Usd(6))
		if n.paygoStep(meter) != "charged" || n.settled() != computeT3Usd(4)+block {
			t.Fatalf("the first block: settled %d", n.settled())
		}
		// the network becomes a Team, whose subscription takes the meter, one block at most unpaid
		team := *person
		team.StripeSub, team.ItemId, team.SetupId, team.Team = "sub_team_"+n.networkId.String(), "si_team_blocks", "cs_team_"+n.networkId.String(), true
		team.BillAtNanoUsd = block
		if err := controller.ComputePaygoActivate(n.env, t3.ctx, n.settings, &team, person.SetupId); err != nil {
			t.Fatal(err)
		}
		n.spend(computeT3Usd(5))
		if outcome := n.paygoStep(meter); outcome != "limited" || n.settled() != computeT3Usd(4) {
			t.Fatalf("a second block over the limit: %s, settled %d", outcome, n.settled())
		}
		// the person's own subscription bills its last block: refused first
		n.paygoInvoice(person, "in_person", 1, false, false)
		if n.paygo().State != model.ComputePaygoStateSuspended {
			t.Fatal("the old subscription's failed invoice left the sale on")
		}
		if !slices.Contains(computeT3Notifier.kinds(n.networkId), controller.ComputeNoticePaygoFailed) {
			t.Fatal("nobody was told the person's own invoice failed")
		}
		n.paygoInvoice(person, "in_person", 1, true, false)
		if state := n.paygo(); state.State != model.ComputePaygoStateOn || !state.FirstPaid || state.StripeSub != team.StripeSub {
			t.Fatalf("after the old invoice was paid: %+v", state)
		}
		if outcome := n.paygoStep(meter); outcome != "charged" || n.settled() != computeT3Usd(4)+block {
			t.Fatalf("the paid block still held the limit: %s, settled %d", outcome, n.settled())
		}
		// the present subscription is still billed by its own item alone
		if err := controller.ComputePaygoApplyInvoice(n.env, t3.ctx, n.settings, &model.ComputePaygoInvoice{
			NetworkId: n.networkId, StripeSub: team.StripeSub, ItemId: "si_unrelated", Start: team.Anchor, End: n.clock.Now().Add(time.Minute),
			InvoiceId: "in_unrelated", Blocks: 1, Paid: true,
		}); !errors.Is(err, model.ErrComputePaygoInvoice) {
			t.Fatalf("another item's invoice: %v", err)
		}
	})
}

// A block written off with its invoice comes back once when the payer pays that invoice after all, the first lot staying
// reversed, whatever order the market delivers in; the suspension of the write-off still waits for a person.
func TestComputePaygoPaymentAfterAWriteOffIsCreditedOnce(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		n, setup, meter := testPaygoNetworkOf(t3, false)
		n.spend(computeT3Usd(6))
		n.paygoStep(meter)
		n.paygoInvoice(setup, "in_late", 1, false, true)
		if n.settled() != computeT3Usd(4) {
			t.Fatalf("after the write-off: %d", n.settled())
		}
		n.paygoInvoice(setup, "in_late", 1, true, false)
		if n.settled() != computeT3Usd(9) {
			t.Fatalf("the money that came after the write-off was not credited: %d", n.settled())
		}
		// the write-off delivered late moves nothing more
		n.paygoInvoice(setup, "in_late", 1, false, true)
		if n.settled() != computeT3Usd(9) || len(n.paygoLots()) != 2 ||
			t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1 AND kind = $2 AND reversed_time IS NOT NULL`, n.networkId, int16(model.ComputeLotKindPaygoBlock)) != 1 {
			t.Fatalf("after a late write-off: settled %d, %d blocks", n.settled(), len(n.paygoLots()))
		}
		row, err := controller.ComputePaygoRead(n.env, t3.ctx, n.networkId)
		if err != nil || row == nil || row.InvoiceFailed || !row.FirstPaid {
			t.Fatalf("the setup after the payment: %+v %v", row, err)
		}
	})
}

// A block whose invoice was refunded at Stripe is reversed once, and the next one is sold as the balance asks for it.
// The bank's chargeback of the same payment takes nothing more and stops the sale until a person has looked (§9.11).
func TestComputePaygoRefundedInvoiceSellsOnAndAChargebackDoesNot(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		n, setup, meter := testPaygoNetworkOf(t3, false)
		reverse := func(chargeback bool, settled int64) {
			t.Helper()
			clock, err := n.env.Clock()
			if err != nil {
				t.Fatal(err)
			}
			for try := range 2 {
				var reversal *controller.ComputePaygoReversal
				finish := func() {}
				server.Tx(t3.ctx, func(tx server.PgTx) {
					var err error
					reversal, finish, err = controller.ComputePaygoReverseInvoiceInTx(n.env, t3.ctx, core.DbTxOf(tx), n.settings, n.networkId, "in_returned", chargeback, clock.Now())
					server.Raise(err)
				})
				finish()
				// the refund takes the block, once, and whatever is told of its payment after that takes nothing more
				if !reversal.Settled || reversal.Reversed != (try == 0 && !chargeback) || n.settled() != settled {
					t.Fatalf("chargeback %t, told %d times: %+v, settled %d, want %d", chargeback, try+1, reversal, n.settled(), settled)
				}
			}
		}
		n.spend(computeT3Usd(6))
		n.paygoStep(meter)
		n.paygoInvoice(setup, "in_returned", 1, true, false)
		if n.settled() != computeT3Usd(9) {
			t.Fatalf("with the block: %d", n.settled())
		}
		reverse(false, computeT3Usd(4))
		if outcome := n.paygoStep(meter); outcome != "charged" || n.settled() != computeT3Usd(9) {
			t.Fatalf("the sale after a refund: %s, settled %d", outcome, n.settled())
		}
		reverse(true, computeT3Usd(9))
		n.spend(computeT3Usd(6))
		if outcome := n.paygoStep(meter); outcome != "skipped" || n.settled() != computeT3Usd(3) {
			t.Fatalf("the sale after a chargeback: %s, settled %d", outcome, n.settled())
		}
	})
}

// A block is credit before its invoice is paid, so a person's own refund of one is refused whatever its invoice says, and
// nothing moves or is asked. The account's closure gives back what is unspent of each block, on the invoice that paid it.
func TestSelfServeRefundOfAPaygoBlockFollowsItsInvoice(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		registerComputeT3Refunds()
		computeT3PaygoRegister()
		n, setup, meter := testPaygoNetworkOf(t3, false)
		block := n.settings.PaygoBlockNanoUsd
		refused := func(label string, lotId server.Id) {
			t.Helper()
			before, remaining := n.settled(), n.remaining(lotId)
			answer, err := controller.ComputeRefundLot(n.env, t3.ctx, n.settings, &controller.ComputeRefundLotRequest{NetworkId: n.networkId, LotId: lotId})
			if err != nil {
				t.Fatal(err)
			}
			if answer.Refusal != controller.ComputeRefundRefusalNotRefundable || answer.Refunded || answer.RefundedNanoUsd != 0 || n.settled() != before || n.remaining(lotId) != remaining {
				t.Fatalf("%s: %+v, settled %d of %d", label, answer, n.settled(), before)
			}
			if made, asked := computeT3Refunds.of(lotId); made != nil || asked != 0 {
				t.Fatalf("%s: its refund was asked %d times: %+v", label, asked, made)
			}
		}
		n.spend(computeT3Usd(6))
		n.paygoStep(meter)
		if n.settled() != computeT3Usd(4)+block {
			t.Fatalf("the first block: settled %d", n.settled())
		}
		refused("an unbilled block", n.paygoLots()[0])
		n.clock.Advance(time.Minute)
		n.spend(computeT3Usd(5))
		n.paygoStep(meter)
		blocks := n.paygoLots()
		if len(blocks) != 2 || n.settled() != computeT3Usd(4)+block || n.remaining(blocks[1]) != block {
			t.Fatalf("the second block: %d blocks, settled %d", len(blocks), n.settled())
		}
		n.paygoInvoice(setup, "in_both", 2, false, false)
		refused("a block its unpaid invoice asks for", blocks[1])
		n.paygoInvoice(setup, "in_both", 2, true, false)
		refused("a paid block", blocks[1])

		n.rebuild()
		answer, err := controller.ComputeCloseNetwork(n.env, t3.ctx, n.settings, n.networkId, nil)
		if err != nil || !answer.Closed || answer.RefundedNanoUsd != computeT3Usd(4)+block || answer.ForfeitedNanoUsd != 0 || n.settled() != 0 {
			t.Fatalf("the closure: %+v %v, settled %d", answer, err, n.settled())
		}
		for i, cents := range []int64{400, 500} {
			made, _ := computeT3Refunds.of(blocks[i])
			if made == nil || made.Block == nil || !made.Block.Paid || made.Block.InvoiceId != "in_both" || made.Block.CustomerId != setup.CustomerId ||
				made.AmountCents != cents || made.Reason != controller.ComputeRefundReasonClosure {
				t.Fatalf("block %d's refund at the closure: %+v", i, made)
			}
		}
	})
}

// Deleting a network with an unspent block gives the block back, turns pay as you go off and ends the person's own
// metered subscription; asked again it does the same once more. A block an unpaid invoice asks for is forfeited, never
// refunded, and the deletion still ends. A Team's subscription is left to its seats.
func TestClosureEndsPayAsYouGoAndItsUnspentBlock(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		registerComputeT3Refunds()
		computeT3PaygoRegister()
		open := func(team bool) (*computeT3Renewing, *model.ComputePaygoBilling, *testPaygoMeter) {
			t.Helper()
			n, setup, meter := testPaygoNetworkOf(t3, team)
			n.spend(computeT3Usd(6))
			n.paygoStep(meter)
			n.rebuild()
			return n, setup, meter
		}
		closeAccount := func(n *computeT3Renewing) *controller.ComputeCloseAnswer {
			t.Helper()
			answer, err := controller.ComputeCloseNetwork(n.env, t3.ctx, n.settings, n.networkId, nil)
			if err != nil || !answer.Closed {
				t.Fatalf("the closure: %+v %v", answer, err)
			}
			return answer
		}
		person, setup, meter := open(false)
		blockId := person.paygoLots()[0]
		if answer := closeAccount(person); answer.RefundedNanoUsd != computeT3Usd(9) || answer.ForfeitedNanoUsd != 0 {
			t.Fatalf("a person's closure refunded %d and forfeited %d", answer.RefundedNanoUsd, answer.ForfeitedNanoUsd)
		}
		if made, _ := computeT3Refunds.of(blockId); made == nil || made.Block == nil || made.Block.CustomerId != setup.CustomerId || made.Block.InvoiceId != "" ||
			made.Block.Paid || made.AmountCents != 500 || made.Reason != controller.ComputeRefundReasonClosure {
			t.Fatalf("the unbilled block's refund: %+v", made)
		}
		if person.paygo().State != model.ComputePaygoStateOff || computeT3PaygoMeter.endCount(setup.StripeSub) != 1 {
			t.Fatalf("after the closure: %+v, ended %d times", person.paygo(), computeT3PaygoMeter.endCount(setup.StripeSub))
		}
		if outcome := person.paygoStep(meter); outcome != "skipped" || len(person.paygoLots()) != 1 {
			t.Fatalf("a deleted network was billed again: %s", outcome)
		}
		closeAccount(person)
		if _, asked := computeT3Refunds.of(blockId); asked != 2 || computeT3PaygoMeter.endCount(setup.StripeSub) != 2 {
			t.Fatalf("the retry asked the refund %d times and the end %d", asked, computeT3PaygoMeter.endCount(setup.StripeSub))
		}

		owing, setup, _ := open(false)
		blockId = owing.paygoLots()[0]
		owing.paygoInvoice(setup, "in_owing_"+owing.networkId.String(), 1, false, false)
		if answer := closeAccount(owing); answer.RefundedNanoUsd != computeT3Usd(4) || answer.ForfeitedNanoUsd != computeT3Usd(5) {
			t.Fatalf("a closure over an unpaid block refunded %d and forfeited %d", answer.RefundedNanoUsd, answer.ForfeitedNanoUsd)
		}
		if made, _ := computeT3Refunds.of(blockId); made != nil || computeT3PaygoMeter.endCount(setup.StripeSub) != 1 {
			t.Fatalf("an unpaid block's refund: %+v", made)
		}

		seats, setup, _ := open(true)
		closeAccount(seats)
		if computeT3PaygoMeter.endCount(setup.StripeSub) != 0 || seats.paygo().State != model.ComputePaygoStateOff {
			t.Fatal("a Team's subscription was ended by its compute")
		}
	})
}

// A block is credit before it is money: the GPU shapes and the first-payment gates open with the invoice that pays it,
// never with the block itself.
func TestComputeUnpaidBlockOpensNoPaymentGate(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		n, setup, meter := testPaygoNetworkOf(t3, false)
		// $45 paid, so one paid block of $5 reaches the GPU shapes' $50
		t3.mustExec(`UPDATE compute_lot SET amount_nano_usd = $2 WHERE network_id = $1`, n.networkId, computeT3Usd(45))
		n.spend(computeT3Usd(6))
		n.paygoStep(meter)
		allowance := func() *controller.ComputeEnclaveAllowance {
			t.Helper()
			value, err := controller.ComputeEnclaveAllowanceOf(n.env, t3.ctx, n.settings, n.networkId)
			if err != nil {
				t.Fatal(err)
			}
			return value
		}
		if allowance().GpuShapes {
			t.Fatal("an unpaid block opened the GPU shapes")
		}
		n.paygoInvoice(setup, "in_gate", 1, false, false)
		if allowance().GpuShapes {
			t.Fatal("a block whose payment failed opened the GPU shapes")
		}
		n.paygoInvoice(setup, "in_gate", 1, true, false)
		if !allowance().GpuShapes {
			t.Fatal("a paid block opened nothing")
		}
	})
}

// A block written off and paid after all is money the network paid: the lot that credits it again opens the gates of a
// first payment as a block paid in time does, while the written-off lot stays reversed.
func TestComputeBlockPaidAfterItsWriteOffOpensThePaymentGate(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		n, setup, meter := testPaygoNetworkOf(t3, false)
		// $45 paid, so one paid block of $5 reaches the GPU shapes' $50
		t3.mustExec(`UPDATE compute_lot SET amount_nano_usd = $2 WHERE network_id = $1`, n.networkId, computeT3Usd(45))
		n.spend(computeT3Usd(6))
		n.paygoStep(meter)
		for _, event := range []struct {
			paid  bool
			final bool
			opens bool
		}{{false, true, false}, {true, false, true}} {
			n.paygoInvoice(setup, "in_late", 1, event.paid, event.final)
			allowance, err := controller.ComputeEnclaveAllowanceOf(n.env, t3.ctx, n.settings, n.networkId)
			if err != nil {
				t.Fatal(err)
			}
			if allowance.GpuShapes != event.opens {
				t.Fatalf("the block's invoice paid %t, given up %t: the GPU shapes are open %t", event.paid, event.final, allowance.GpuShapes)
			}
		}
	})
}
