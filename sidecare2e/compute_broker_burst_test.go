//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// Each network ultimately buys the same two packs, spends two amounts from the older lot, then returns that lot's
// unspent credit. The broker stops while the networks are in different phases and only the rebuilding network
// loses its Redis projection.
func TestComputeBrokerBurstAcrossRedisLoss(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		const firstCredits, secondCredits = 25, 10
		const firstPaid = firstCredits * computeLedgerCredit
		const secondPaid = secondCredits * computeLedgerCredit
		const spent = 5 * computeLedgerCredit
		accounts := make([]*computeBurstAccount, 0, 3)
		buyers := computeBurstBuyers{}
		for _, name := range []string{"burst-checkout", "burst-rebuild", "burst-refund"} {
			network := world.addNetwork(ctx, name, 2, world.configureStripeBuyer)
			account := &computeBurstAccount{network: network, client: world.client(network.Owner())}
			for i, device := range network.Clients {
				account.workers = append(account.workers, &computeLedgerWorker{device: device, amount: int64(i+2) * computeLedgerCredit})
			}
			accounts = append(accounts, account)
			buyers[account.id()] = true
		}
		computeledger.RegisterComputeSpendableService("integration-stripe-burst", buyers)
		checkout, rebuild, refund := accounts[0], accounts[1], accounts[2]
		purchases := make([]func() error, 0, len(accounts))
		for _, account := range accounts {
			purchases = append(purchases, func() (err error) {
				account.first, err = world.burstPurchase(ctx, account, firstCredits)
				return err
			})
		}
		if err := runComputeBurst(purchases...); err != nil {
			world.FailProgress(t, "concurrent initial Stripe purchases", err, nil)
		}
		// Keep the older pack ordered first even if the store events land in the same ledger millisecond.
		world.clock.Advance(time.Millisecond)
		world.requireBurstBalanceRefusal(ctx, checkout, firstPaid+1)
		world.prepareBurstHolds(ctx, append(rebuild.workers, refund.workers...))
		if err := runComputeLedgerWorkers(refund.workers, func(worker *computeLedgerWorker) error {
			return world.reportInference(ctx, worker.settlement, true)
		}); err != nil {
			world.FailProgress(t, "settle the refunding network's spend", err, nil)
		}
		// Book before the other network settles. Two test networks may share a booking shard.
		world.book(ctx, refund.id(), len(refund.workers))
		if err := world.reportInference(ctx, rebuild.workers[0].settlement, true); err != nil {
			t.Fatal(err)
		}
		world.checkBurstProjection(ctx, checkout, true, firstPaid, 0, 0)
		world.checkBurstProjection(ctx, rebuild, true, firstPaid, rebuild.workers[1].amount, rebuild.workers[0].amount)
		world.checkBurstProjection(ctx, refund, true, firstPaid-spent, 0, 0)

		world.interruptedBurst(ctx, checkout, rebuild, refund, secondCredits, firstPaid, spent)

		world.prepareBurstHolds(ctx, checkout.workers)
		if err := runComputeLedgerWorkers(checkout.workers, func(worker *computeLedgerWorker) error {
			return world.reportInference(ctx, worker.settlement, true)
		}); err != nil {
			world.FailProgress(t, "settle the purchasing network's spend", err, nil)
		}
		world.book(ctx, checkout.id(), len(checkout.workers))
		world.book(ctx, checkout.id(), 0)
		if err := runComputeBurst(
			func() (err error) { rebuild.second, err = world.burstPurchase(ctx, rebuild, secondCredits); return err },
			func() (err error) { refund.second, err = world.burstPurchase(ctx, refund, secondCredits); return err },
			func() error { return world.burstRefund(ctx, checkout, firstPaid-spent) },
		); err != nil {
			world.FailProgress(t, "finish the remaining purchases and first-lot refund", err, nil)
		}
		if err := world.burstRefund(ctx, rebuild, firstPaid-spent); err != nil {
			t.Fatal(err)
		}
		for route, want := range map[string]int{
			"POST /v1/checkout/sessions": 6, "POST /v1/payment_intents/{id}/capture": 6, "POST /v1/refunds": 3,
		} {
			if got := world.stripe.RequestCount(route); got != want {
				t.Fatalf("Stripe route %s ran %d times, want %d", route, got, want)
			}
		}
		for _, account := range accounts {
			world.checkCharge(account.first.MarketRef, firstPaid, firstPaid-spent)
			world.checkCharge(account.second.MarketRef, secondPaid, 0)
			world.requireBurstBalanceRefusal(ctx, account, secondPaid+1)
			world.checkBurstProjection(ctx, account, true, secondPaid, 0, 0)
			version := uint64(4)
			if account == refund {
				// Going to zero and then buying again also commits suspension and reactivation.
				version = 6
			}
			world.checkBurstLedger(ctx, account, firstPaid, secondPaid, spent, version)
		}
	})
}

type computeBurstBuyers map[sidecar.Id]bool

func (self computeBurstBuyers) Spendable(_ operator.Env, _ context.Context, networkId operator.Id) (bool, error) {
	return self[networkId], nil
}

type computeBurstAccount struct {
	network *WorldNetwork
	client  *sidecar.ComputeClient
	workers []*computeLedgerWorker
	first   *computemodel.ComputeLot
	second  *computemodel.ComputeLot
}

func (self *computeBurstAccount) id() sidecar.Id { return sidecar.Id(self.network.NetworkId) }

func runComputeBurst(steps ...func() error) error {
	var group sync.WaitGroup
	start := make(chan struct{})
	failures := make([]error, len(steps))
	for index, step := range steps {
		group.Go(func() {
			<-start
			failures[index] = step()
		})
	}
	close(start)
	group.Wait()
	return errors.Join(failures...)
}

func (self *computeLedgerStripeFixture) burstPurchase(ctx context.Context, account *computeBurstAccount, credits int64) (*computemodel.ComputeLot, error) {
	intentId, err := self.pay(ctx, account.client, &sidecar.ComputeCheckoutArgs{PackCredits: credits}, fmt.Sprintf("%s-card-%d", account.network.Name, credits))
	if err != nil {
		return nil, fmt.Errorf("%s checkout: %w", account.network.Name, err)
	}
	db, err := self.env.Db()
	if err != nil {
		return nil, err
	}
	var lot *computemodel.ComputeLot
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		lot, err = computemodel.ComputeLotByMarketRefInTx(self.env, ctx, tx, computemodel.ComputeMarketStripe, intentId, false)
		return err
	}, operator.DbIsolationReadCommitted)
	amount := credits * computeLedgerCredit
	if err != nil || lot == nil || lot.NetworkId != account.id() || lot.Kind != computemodel.ComputeLotKindPurchase ||
		lot.AmountNanoUsd != amount || lot.RemainingNanoUsd != amount || lot.RefundedNanoUsd != nil {
		return nil, fmt.Errorf("%s must have one new Stripe lot for %d credits: %v", account.network.Name, credits, err)
	}
	return lot, nil
}

func (self *computeLedgerStripeFixture) burstRefund(ctx context.Context, account *computeBurstAccount, amount int64) error {
	for range 2 {
		refund, err := account.client.Refund(ctx, account.first.LotId)
		if err != nil || refund.LotId != account.first.LotId || refund.RefundedNanoUsd != amount {
			return fmt.Errorf("%s refund = %+v, %v, want %d nanodollars", account.network.Name, refund, err, amount)
		}
	}
	intent := self.stripe.PaymentIntent(account.first.MarketRef)
	charge, _ := intent["latest_charge"].(map[string]any)
	chargeId, _ := charge["id"].(string)
	if chargeId == "" {
		return errors.New("the refunded intent is missing its Stripe charge")
	}
	return self.deliverStripeObject(ctx, "charge.refunded", chargeId)
}

func (self *computeLedgerStripeFixture) prepareBurstHolds(ctx context.Context, workers []*computeLedgerWorker) {
	self.t.Helper()
	if err := runComputeLedgerWorkers(workers, func(worker *computeLedgerWorker) (err error) {
		worker.settlement, err = self.prepareInference(ctx, worker.device, worker.amount)
		return err
	}); err != nil {
		self.FailProgress(self.t, "prepare concurrent burst holds", err, nil)
	}
	for _, worker := range workers {
		self.clock.AdvanceTo(worker.settlement.Outcome.EndTime)
	}
}

// Wait for both payment requests at Stripe's adapter before settling, rebuilding and booking. The requests stay in
// progress across the restart, so the three operations overlap independently of scheduling.
func (self *computeLedgerStripeFixture) interruptedBurst(parent context.Context, checkout, rebuild, refund *computeBurstAccount, credits, firstPaid, spent int64) {
	t := self.t
	t.Helper()
	ctx, cancel := self.StepContext(parent, 25*time.Second)
	defer cancel()
	checkoutReached, refundReached, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var checkoutOnce, refundOnce, releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(release) }) }
	hook := func(request *http.Request) error {
		if request.Method != http.MethodPost {
			return nil
		}
		switch request.URL.Path {
		case "/v1/checkout/sessions":
			checkoutOnce.Do(func() { close(checkoutReached) })
		case "/v1/refunds":
			refundOnce.Do(func() { close(refundReached) })
		default:
			return nil
		}
		select {
		case <-release:
			return nil
		case <-request.Context().Done():
			return request.Context().Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	self.route.beforeForward.Store(&hook)
	var markets sync.WaitGroup
	var buyErr, refundErr error
	defer func() {
		resume()
		markets.Wait()
		self.route.beforeForward.Store(nil)
	}()
	markets.Go(func() { checkout.second, buyErr = self.burstPurchase(ctx, checkout, credits) })
	markets.Go(func() { refundErr = self.burstRefund(ctx, refund, firstPaid-spent) })
	for _, reached := range []<-chan struct{}{checkoutReached, refundReached} {
		select {
		case <-reached:
		case <-ctx.Done():
			resume()
			markets.Wait()
			self.FailProgress(t, "the Stripe checkout and refund request barrier", errors.Join(ctx.Err(), buyErr, refundErr), nil)
		}
	}
	// The refund commits locally before sending to the card. The buying and refunding networks' projections
	// both survive the cut, and the held processor request has yet to refund the payment.
	self.checkCharge(refund.first.MarketRef, firstPaid, 0)
	suspended := self.checkBurstProjection(ctx, refund, true, 0, 0, 0)
	if suspended.State != computemodel.ComputeAccountStateSuspended || suspended.Version != "4" {
		t.Fatalf("the refund-only account did not suspend at zero balance: %+v", suspended)
	}
	if err := self.Stop(worldBlockComputeLedger); err != nil {
		self.FailProgress(t, "stop the broker during payment activity", err, nil)
	}
	if err := self.clearLedgerProjection(ctx, rebuild.network); err != nil {
		t.Fatal(err)
	}
	self.checkBurstProjection(ctx, rebuild, false, 0, 0, 0)
	self.checkBurstProjection(ctx, checkout, true, firstPaid, 0, 0)
	self.checkBurstProjection(ctx, refund, true, 0, 0, 0)
	self.checkBurstOperation(ctx, rebuild, rebuild.workers[0], computemodel.ComputeOpStateSettled)
	self.checkBurstOperation(ctx, rebuild, rebuild.workers[1], computemodel.ComputeOpStateOpen)
	for range 2 {
		answer, err := computeledger.ComputeSettle(self.env, ctx, self.settings, rebuild.workers[0].settlement)
		if err != nil || answer.State != computeledger.ComputeSettleRepeat || answer.Projected || answer.Outcome == nil ||
			answer.Outcome.AmountNanoUsd != rebuild.workers[0].amount {
			t.Fatalf("replay the pre-loss pending charge while down: %+v, %v", answer, err)
		}
	}
	if err := self.reportInference(ctx, rebuild.workers[1].settlement, false); err != nil {
		t.Fatal(err)
	}
	for _, worker := range rebuild.workers {
		self.checkBurstOperation(ctx, rebuild, worker, computemodel.ComputeOpStateSettled)
	}
	self.checkBurstProjection(ctx, rebuild, false, 0, 0, 0)
	if err := self.Start(worldBlockComputeLedger); err != nil {
		self.FailProgress(t, "restart the broker during payment activity", err, nil)
	}
	self.requireBurstBalanceRefusal(ctx, rebuild, firstPaid-spent+1)
	self.checkBurstProjection(ctx, rebuild, true, firstPaid, 0, spent)
	self.book(ctx, rebuild.id(), len(rebuild.workers))
	self.book(ctx, rebuild.id(), 0)
	self.checkBurstProjection(ctx, rebuild, true, firstPaid-spent, 0, 0)
	resume()
	markets.Wait()
	if err := errors.Join(buyErr, refundErr); err != nil {
		self.FailProgress(t, "complete the interrupted Stripe burst", err, nil)
	}
}

func (self *computeLedgerStripeFixture) requireBurstBalanceRefusal(ctx context.Context, account *computeBurstAccount, amount int64) {
	self.t.Helper()
	hold, err := self.holdInference(ctx, account.network.Owner(), amount)
	if err != nil || hold.Admitted || hold.Refusal == nil || hold.Refusal.Reason != computeledger.ComputeRefusalBalance {
		self.t.Fatalf("%s admission beyond available credit: %+v, %v", account.network.Name, hold, err)
	}
}

func (self *computeLedgerStripeFixture) checkBurstProjection(ctx context.Context, account *computeBurstAccount, present bool, settled, held, unbooked int64) *computemodel.ComputeProjection {
	self.t.Helper()
	projection, err := computemodel.ComputeProjectionRead(self.env, ctx, account.id())
	if err != nil || projection.Present != present || projection.SettledNanoUsd != settled || projection.HoldsNanoUsd != held || projection.UnsettledNanoUsd != unbooked {
		self.t.Fatalf("%s projection: %+v, %v, want present %t, settled %d, held %d and unbooked %d", account.network.Name, projection, err, present, settled, held, unbooked)
	}
	return projection
}

func (self *computeLedgerStripeFixture) checkBurstOperation(ctx context.Context, account *computeBurstAccount, worker *computeLedgerWorker, state computemodel.ComputeOpState) {
	self.t.Helper()
	op, err := computemodel.ComputeOpGet(self.env, ctx, account.id(), worker.settlement.OpKey)
	if err != nil || op == nil || op.State != state || op.HoldNanoUsd != worker.amount ||
		(state == computemodel.ComputeOpStateSettled && (op.Outcome == nil || op.Outcome.AmountNanoUsd != worker.amount)) {
		self.t.Fatalf("%s durable operation: %+v, %v, want state %v and hold %d", account.network.Name, op, err, state, worker.amount)
	}
}

func (self *computeLedgerStripeFixture) checkBurstLedger(ctx context.Context, account *computeBurstAccount, firstPaid, secondPaid, spent int64, version uint64) {
	t := self.t
	t.Helper()
	name := account.network.Name
	balance, err := account.client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != secondPaid || balance.AvailableNanoUsd != secondPaid ||
		balance.HeldNanoUsd != 0 || balance.PromoNanoUsd != 0 || balance.State != sidecar.ComputeAccountStateActive || balance.Version != version {
		t.Fatalf("%s reconciled balance: %+v, %v, want %d available and active at version %d", name, balance, err, secondPaid, version)
	}
	projections := make(map[sidecar.Id]*computeLedgerWorker, len(account.workers))
	chargeIds := make([]sidecar.Id, 0, len(account.workers))
	for _, worker := range account.workers {
		chargeId := worker.settlement.OpKey
		chargeIds = append(chargeIds, chargeId)
		projections[chargeId] = worker
		if op, err := computemodel.ComputeOpGet(self.env, ctx, account.id(), chargeId); !errors.Is(err, computemodel.ErrComputeOpNotFound) || op != nil {
			t.Fatalf("%s booked operation still pending: %+v, %v", name, op, err)
		}
	}
	charges, err := account.client.Charges(ctx, "")
	if err != nil || charges.NextCursor != "" || len(charges.Charges) != len(chargeIds) {
		t.Fatalf("%s's charge page: %+v, %v", name, charges, err)
	}
	for _, view := range charges.Charges {
		charge := view.Charge
		worker, found := projections[charge.ChargeId]
		if !found || charge.Kind != sidecar.ComputeChargeKindInference || charge.AmountNanoUsd != worker.amount ||
			charge.SidecarId != worker.device.Sidecar().Identity().SidecarId || charge.MemberId == nil || *charge.MemberId != worker.device.MemberId ||
			charge.Units.InputTokens != 100 || charge.Units.OutputTokens != 20 {
			t.Fatalf("%s wrong or repeated device charge: %+v", name, charge)
		}
		delete(projections, charge.ChargeId)
	}
	self.checkBurstStatement(ctx, account)
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		lots, err := computemodel.ComputeNetworkLotsInTx(self.env, ctx, tx, account.id())
		if err != nil {
			return err
		}
		if len(lots) != 2 {
			return fmt.Errorf("%s holds %d lots, want two", name, len(lots))
		}
		for _, lot := range lots {
			if lot.Market != computemodel.ComputeMarketStripe || lot.Kind != computemodel.ComputeLotKindPurchase || lot.ReversedTime != nil {
				return fmt.Errorf("%s holds an unexpected lot type or reversal", name)
			}
			switch lot.LotId {
			case account.first.LotId:
				if lot.MarketRef != account.first.MarketRef || lot.AmountNanoUsd != firstPaid || lot.RemainingNanoUsd != 0 ||
					lot.RefundedNanoUsd == nil || *lot.RefundedNanoUsd != firstPaid-spent {
					return fmt.Errorf("%s's older Stripe lot did not reconcile to its spend and exact refund", name)
				}
			case account.second.LotId:
				if lot.MarketRef != account.second.MarketRef || lot.AmountNanoUsd != secondPaid || lot.RemainingNanoUsd != secondPaid || lot.RefundedNanoUsd != nil {
					return fmt.Errorf("%s's newer Stripe lot did not retain its full credit", name)
				}
			default:
				return fmt.Errorf("%s has a lot that did not come from either checkout", name)
			}
		}
		draws, err := computemodel.ComputeChargeDrawsInTx(self.env, ctx, tx, chargeIds)
		if err != nil {
			return err
		}
		for _, worker := range account.workers {
			rows := draws[worker.settlement.OpKey]
			if len(rows) != 1 || rows[0].DrawIndex != 0 || rows[0].LotId != account.first.LotId || rows[0].AmountNanoUsd != worker.amount {
				return fmt.Errorf("%s's device charge must draw its exact amount once from the older lot", name)
			}
		}
		sums, err := computemodel.ComputeRollupSumsInTx(self.env, ctx, tx, []sidecar.Id{account.id()})
		if err != nil {
			return err
		}
		want := computemodel.ComputeRollupFigures{
			Units:         computemodel.ComputeUnits{InputTokens: 100 * int64(len(chargeIds)), OutputTokens: 20 * int64(len(chargeIds))},
			AmountNanoUsd: spent, Count: int64(len(chargeIds)),
		}
		if len(sums) != 1 || sums[0].Kind != computemodel.ComputeChargeKindInference || sums[0].Pruned != nil ||
			sums[0].Day != want || sums[0].Total != want {
			return fmt.Errorf("%s's day and lifetime rollups must agree with both exact device charges", name)
		}
		return nil
	}, operator.DbIsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
}

func (self *computeLedgerStripeFixture) checkBurstStatement(ctx context.Context, account *computeBurstAccount) {
	t := self.t
	t.Helper()
	months := map[string]bool{}
	lots := map[sidecar.Id]int64{account.first.LotId: 0, account.second.LotId: account.second.AmountNanoUsd}
	for _, lot := range []*computemodel.ComputeLot{account.first, account.second} {
		months[lot.CreateTime.UTC().Format("2006-01")] = true
	}
	workers := make(map[sidecar.Id]*computeLedgerWorker, len(account.workers))
	for _, worker := range account.workers {
		months[worker.settlement.Outcome.EndTime.UTC().Format("2006-01")] = true
		workers[worker.device.Sidecar().Identity().SidecarId] = worker
	}
	for month := range months {
		statement, err := account.client.Statement(ctx, month)
		if err != nil {
			t.Fatalf("%s's statement: %v", account.network.Name, err)
		}
		for _, lot := range statement.Lots {
			remaining, found := lots[lot.LotId]
			if !found || lot.Market != sidecar.ComputeMarketStripe || lot.Kind != sidecar.ComputeLotKindPurchase || lot.RemainingNanoUsd != remaining {
				t.Fatalf("%s's statement lists an unexpected Stripe lot: %+v", account.network.Name, lot)
			}
			delete(lots, lot.LotId)
		}
		for _, view := range statement.Rows {
			row := view.Row
			worker, found := workers[row.SidecarId]
			if !found || row.Kind != sidecar.ComputeChargeKindInference || row.AmountNanoUsd != worker.amount || row.RefundedNanoUsd != 0 ||
				row.Count != 1 || row.Day != worker.settlement.Outcome.EndTime.UTC().Format("2006-01-02") {
				t.Fatalf("%s's statement lists an unexpected device charge: %+v", account.network.Name, row)
			}
			delete(workers, row.SidecarId)
		}
	}
	if len(lots) != 0 || len(workers) != 0 {
		t.Fatalf("%s's statement missed %d lots and %d device charges", account.network.Name, len(lots), len(workers))
	}
}
