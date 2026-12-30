//go:build sidecar_pending

// Exercise metered compute billing against the ledger with a controllable payment provider.
package computet3

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
)

// A Stripe endpoint that can lose a receipt after accepting an event.
type testPaygoMeter struct {
	stateLock sync.Mutex
	reports   map[string]int
	loseNext  bool
	payerGone bool
	// The subscriptions a closure ended, in order.
	ended []string
}

// Return a synthetic setup address without contacting a payment service.
func (self *testPaygoMeter) PaygoCheckout(context.Context, *controller.ComputePaygoChange, *model.ComputePaygoBilling) (string, error) {
	return "https://checkout.example/setup", nil
}

// Simulate the payer disappearing between setup and the next charge.
func (self *testPaygoMeter) PaygoMayBill(context.Context, *model.ComputePaygoBilling) (bool, error) {
	return !self.payerGone, nil
}

var errPaygoNoReceipt = errors.New("synthetic lost receipt")

// Count each reference, optionally losing the next receipt after the report arrives.
func (self *testPaygoMeter) PaygoMeter(ctx context.Context, item *model.ComputePaygoUsage) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reports[item.Reference]++
	if self.loseNext {
		self.loseNext = false
		return errPaygoNoReceipt
	}
	return nil
}

// Record a deleted network's subscription ended.
func (self *testPaygoMeter) PaygoEnd(ctx context.Context, billing *model.ComputePaygoBilling) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ended = append(self.ended, billing.StripeSub)
	return nil
}

// How often subscriptionId was ended.
func (self *testPaygoMeter) endCount(subscriptionId string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, ended := range self.ended {
		if ended == subscriptionId {
			count += 1
		}
	}
	return count
}

// A Team's network whose $10 initial purchase is outside its first seven days.
func testPaygoNetwork(t3 *computeT3) (*computeT3Renewing, *model.ComputePaygoBilling, *testPaygoMeter) {
	t3.t.Helper()
	return testPaygoNetworkOf(t3, true)
}

// The same, a Team's network or a person's own.
func testPaygoNetworkOf(t3 *computeT3, team bool) (*computeT3Renewing, *model.ComputePaygoBilling, *testPaygoMeter) {
	t3.t.Helper()
	now := time.Date(2027, time.January, 12, 12, 0, 0, 0, time.UTC)
	t3.mustExec(model.ComputeChargePartitionStatement(now))
	network := newComputeT3Renewing(t3, now)
	computeT3SpendableOnce.Do(func() { controller.RegisterComputeSpendableService("computet3_test_spendable", computeT3SpendableSale) })
	computeT3SpendableSale.open(network.networkId)
	setup := &model.ComputePaygoBilling{
		ComputePaygo: model.ComputePaygo{NetworkId: network.networkId, StripeSub: "sub_" + network.networkId.String(), CapNanoUsd: computeT3Usd(15)},
		CustomerId:   "cus_team", ItemId: "si_blocks", SetupId: "cs_" + network.networkId.String(), MemberId: network.payerId,
		PayerHash: network.payer("fp_" + network.card), Anchor: now.Add(-time.Hour), Team: team,
	}
	if err := controller.ComputePaygoActivate(network.env, t3.ctx, network.settings, setup, ""); err != nil {
		t3.t.Fatal(err)
	}
	return network, setup, &testPaygoMeter{reports: map[string]int{}}
}

// PAY-3, TIER-16 and TIER-17. A tier grant pays first. A failed invoice
// suspends billing. Its final failure reverses just its own unpaid blocks.
func TestComputePaygoCapAndInvoiceIsolation(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		n, setup, meter := testPaygoNetwork(t3)
		read := func() *model.ComputePaygo {
			t.Helper()
			row, err := controller.ComputePaygoOf(n.env, t3.ctx, n.settings, n.networkId)
			if err != nil {
				t.Fatal(err)
			}
			return row
		}
		step := func() {
			t.Helper()
			if _, err := controller.ComputePaygoStep(n.env, t3.ctx, n.settings, n.networkId, meter); err != nil {
				t.Fatal(err)
			}
		}
		n.credit(&controller.ComputeCreditRequest{NetworkId: n.networkId, Kind: model.ComputeLotKindSubscription, Market: model.ComputeMarketStripe, MarketRef: "tier_grant", AmountNanoUsd: computeT3Usd(5)})
		n.spend(computeT3Usd(10))
		step()
		if n.settled() != computeT3Usd(5) || len(meter.reports) != 0 {
			t.Fatal("threshold equality or grant order")
		}
		n.spend(computeT3Usd(1))
		meter.payerGone = true
		step()
		if len(meter.reports) != 0 {
			t.Fatal("billed an absent payer")
		}
		meter.payerGone = false
		meter.loseNext = true
		if _, err := controller.ComputePaygoStep(n.env, t3.ctx, n.settings, n.networkId, meter); !errors.Is(err, errPaygoNoReceipt) {
			t.Fatalf("receipt error %v", err)
		}
		if n.settled() != computeT3Usd(9) {
			t.Fatal("meter timeout lost immediate credit")
		}
		step()
		if len(meter.reports) != 1 || n.settled() != computeT3Usd(9) {
			t.Fatal("retry double charged a block")
		}
		for _, tries := range meter.reports {
			if tries != 2 {
				t.Fatal("lost receipt did not retry")
			}
		}
		for range 2 {
			n.clock.Advance(time.Minute)
			n.spend(computeT3Usd(5))
			step()
		}
		n.spend(computeT3Usd(5))
		step()
		if len(meter.reports) != 3 || read().PeriodBlocksNanoUsd != computeT3Usd(15) || n.settled() != computeT3Usd(4) {
			t.Fatal("monthly cap or usage count")
		}
		invoice := &model.ComputePaygoInvoice{NetworkId: n.networkId, StripeSub: setup.StripeSub, ItemId: setup.ItemId, Start: setup.Anchor,
			End: n.clock.Now().Add(time.Minute), InvoiceId: "in_1", Blocks: 1, Paid: true}
		apply := func() {
			t.Helper()
			if err := controller.ComputePaygoApplyInvoice(n.env, t3.ctx, n.settings, invoice); err != nil {
				t.Fatal(err)
			}
		}
		apply()
		invoice.Paid = false
		apply()
		if state := read(); !state.FirstPaid || state.State != model.ComputePaygoStateOn || state.PeriodBlocksNanoUsd != computeT3Usd(15) {
			t.Fatalf("stale failure reset paid state %+v", state)
		}
		invoice.InvoiceId, invoice.Blocks = "in_2", 2
		apply()
		if read().State != model.ComputePaygoStateSuspended {
			t.Fatal("unpaid invoice left billing on")
		}
		invoice.Final = true
		apply()
		apply()
		if n.settled() != -computeT3Usd(6) || t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id=$1 AND reversed_time IS NOT NULL AND kind=5`, n.networkId) != 2 {
			t.Fatalf("repeated reversal or wrong invoice %d", n.settled())
		}
		if err := controller.ComputePaygoActivate(n.env, t3.ctx, n.settings, setup, ""); err != nil || read().State != model.ComputePaygoStateSuspended {
			t.Fatalf("setup replay reactivated the account %v", err)
		}
	})
}

// A block doesn't wait for the account to be low (owner decision 1715): it comes as the balance falls under pay as you
// go's own $5, while the account is active, and no low balance is emailed.
func TestComputePaygoBlockComesWhileTheAccountIsActive(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		n, _, meter := testPaygoNetwork(t3)
		n.rebuild()
		n.spend(computeT3Usd(5))
		n.clock.Advance(n.settings.BurnWindow + time.Minute)
		if outcome := n.paygoStep(meter); outcome != "above" || len(meter.reports) != 0 {
			t.Fatalf("at $5: %s, %d blocks", outcome, len(meter.reports))
		}
		n.spend(computeT3Usd(0.01))
		if change := n.review(); change.To != model.ComputeAccountStateActive || change.BalanceNanoUsd != computeT3Usd(4.99) {
			t.Fatalf("a cent under $5: %+v", change)
		}
		n.paygoStep(meter)
		if len(meter.reports) != 1 || n.settled() != computeT3Usd(9.99) {
			t.Fatalf("a cent under $5: %d blocks, %d nano-USD", len(meter.reports), n.settled())
		}
		if change := n.review(); change.To != model.ComputeAccountStateActive {
			t.Fatalf("after the block: %+v", change)
		}
		if kinds := computeT3Notifier.kinds(n.networkId); slices.Contains(kinds, controller.ComputeNoticeLow) {
			t.Fatalf("the notices: %v", kinds)
		}
	})
}

// Two simultaneous workers send only a single logical meter event. Once
// turned off, neither a setup replay nor a new fall can add another lot.
func TestComputePaygoConcurrentWorkers(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		n, setup, meter := testPaygoNetwork(t3)
		n.spend(computeT3Usd(6))
		results := make(chan error, 2)
		for range cap(results) {
			go func() {
				_, err := controller.ComputePaygoStep(n.env, t3.ctx, n.settings, n.networkId, meter)
				results <- err
			}()
		}
		first, second := <-results, <-results
		if first != nil || second != nil || n.settled() != computeT3Usd(9) || len(meter.reports) != 1 {
			t.Fatalf("simultaneous steps %v %v balance %d records %v", first, second, n.settled(), meter.reports)
		}
		if _, err := controller.ComputePaygoSet(n.env, t3.ctx, n.settings, &controller.ComputePaygoChange{NetworkId: n.networkId, MemberId: n.payerId}, meter); err != nil {
			t.Fatal(err)
		}
		if err := controller.ComputePaygoActivate(n.env, t3.ctx, n.settings, setup, ""); err != nil {
			t.Fatal(err)
		}
		older := *setup
		older.SetupId = "cs_started_before_off"
		if err := controller.ComputePaygoActivate(n.env, t3.ctx, n.settings, &older, setup.SetupId); err != controller.ErrComputePaygoChanged {
			t.Fatalf("checkout from before turn-off was accepted: %v", err)
		}
		n.spend(computeT3Usd(5))
		if _, err := controller.ComputePaygoStep(n.env, t3.ctx, n.settings, n.networkId, meter); err != nil || n.settled() != computeT3Usd(4) || len(meter.reports) != 1 {
			t.Fatal("off still billed")
		}
	})
}

// A lost receipt beyond the retry window requires review. Never create
// another usage id or debit a second block to compensate.
func TestComputePaygoOldMeterTimeout(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		n, _, meter := testPaygoNetwork(t3)
		meter.loseNext = true
		n.spend(computeT3Usd(6))
		if _, err := controller.ComputePaygoStep(n.env, t3.ctx, n.settings, n.networkId, meter); !errors.Is(err, errPaygoNoReceipt) {
			t.Fatal(err)
		}
		n.clock.Advance(n.settings.PaygoMeterRetryWindow)
		if _, err := controller.ComputePaygoStep(n.env, t3.ctx, n.settings, n.networkId, meter); !errors.Is(err, controller.ErrComputePaygoReview) {
			t.Fatal(err)
		}
		for _, tries := range meter.reports {
			if tries != 1 {
				t.Fatal("retried beyond the deduplication window")
			}
		}
		if len(meter.reports) != 1 || n.settled() != computeT3Usd(9) {
			t.Fatal("timeout changed the lot")
		}
	})
}
