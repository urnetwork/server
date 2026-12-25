//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-11: what a plan sets aside for the mail enclave's month, and what it leaves to spend.

package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
)

const (
	// Cathedral's cpu-1 before the markup, which makes it $0.006 an hour, and the raised one, $0.009
	tier11SellerHour       = int64(5_000_000)
	tier11RaisedSellerHour = int64(7_500_000)
	tier11Hour             = int64(6_000_000)
	// 730 hours of it, and Compute Mini's compute part
	tier11EnclavePart = 4_380_000_000
	tier11ComputePart = 5 * computeLedgerCredit

	// How far the clock moves between two passes of the enclave's meter, inside the day a pass looks back over
	tier11MeterStep = 20 * time.Hour
)

// Whether the month from start to end is at most the 30 days a started enclave reserves, and the next has 31, which its
// renewal pays.
func tier11ShortThenLong(start time.Time, end time.Time) bool {
	const day = 24 * time.Hour
	return end.Sub(start) <= 30*day && end.AddDate(0, 1, 0).Sub(end) == 31*day
}

// One person, with their app, who has no plan until they take one.
type tier11Person struct {
	*tierApp
	world          *computeLedgerStripeFixture
	network        *WorldNetwork
	networkId      sidecar.Id
	subscriptionId string
	// what their model calls cost
	spent int64
}

// A person with one device and no plan yet.
func newTier11Person(ctx context.Context, world *computeLedgerStripeFixture, name string) *tier11Person {
	world.t.Helper()
	network := world.buyer(ctx, name)
	device := network.Owner()
	networkId := device.Sidecar().Identity().NetworkId
	world.endFixturePlan(ctx, networkId)
	computeledger.RegisterComputeSpendableService(name, computeLedgerStripeBuyer{networkId: networkId})
	return &tier11Person{tierApp: openTierApp(ctx, world.t, device, nil), world: world, network: network, networkId: networkId}
}

// The plan's period as the app shows it.
func (self *tier11Person) period() (time.Time, time.Time) {
	self.t.Helper()
	plans := self.tiers()
	if plans.NetworkPlan != "network_pro" || plans.Period == nil || plans.Period.Tier != "mini" || plans.Period.Market != "stripe" || plans.Period.State != "active" {
		self.t.Fatalf("the plan sheet shows %q, %+v, want an active Compute Mini and the Pro it includes", plans.NetworkPlan, plans.Period)
	}
	return time.UnixMilli(plans.Period.StartMs).UTC(), time.UnixMilli(plans.Period.EndMs).UTC()
}

// Stripe renews the plan at its period's end, a little after the period turned.
func (self *tier11Person) renew(ctx context.Context) {
	self.t.Helper()
	if _, err := self.world.stripe.RenewSubscription(self.subscriptionId); err != nil {
		self.t.Fatalf("renew the plan: %v", err)
	}
	self.world.deliverTierInvoice(ctx, self.subscriptionId)
}

// The mail enclave's month as the balance page lists it, which must be the only one and run to the plan's own end.
func (self *tier11Person) month(enclaveId sidecar.Id) *sidecar.ComputeReserve {
	self.t.Helper()
	balance := self.balance()
	_, end := self.period()
	if len(balance.Reserves) != 1 {
		self.t.Fatalf("the balance page lists %d months, want the mail enclave's", len(balance.Reserves))
	}
	month := balance.Reserves[0]
	start := time.UnixMilli(month.PeriodStartMs).UTC()
	want, err := computeledger.ComputeEnclaveReserveAmount(tier11Hour, start, end)
	if err != nil || month.EnclaveId != enclaveId || !month.Open || !month.Renew || month.PeriodEndMs != end.UnixMilli() || month.AmountNanoUsd != want {
		self.t.Fatalf("the mail enclave's month %+v, want %d to the plan's renewal at %s (%v)", month, want, end, err)
	}
	return month
}

// Sam's plan sets his mail enclave's month aside at each renewal and leaves the rest to spend, which carries over.
// Dana, with no mail enclave, has her whole grant as credit. The grant follows the cheapest cpu-1.
func TestE2eUserTier11(t *testing.T) {
	run := readTierRun(t, "TIER-11")
	closing := newPayStripeClose(t, "TIER-11")
	start := time.Now().UTC().Truncate(time.Second)
	stripeClock := sidecartest.NewFakeClock(start)
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		settings.CaseClose = closing
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start compute: %v", err)
		}
		return world
	}, stripeClock, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runTier11(ctx, world, run, stripeClock, closing)
		run.completed = true
	})
	run.reportChild(t, childOutput, ranChild)
}

// See the file's comment.
func runTier11(ctx context.Context, world *computeLedgerStripeFixture, run *tierRun, stripeClock *sidecartest.FakeClock, closing *caseClose) {
	t := world.t
	t.Helper()
	defer controller.Testing_UseComputeTierProviders(t, computeservice.ComputeProviderIdCathedral)()
	world.publishTierCatalog(ctx)
	world.priceTierShapes(ctx, map[string]int64{"cpu-1": tier11SellerHour, "cpu-2s": 2 * tier11SellerHour})
	// the months pass on the ledger's clock, and Redis stamps each call's hold by it
	world.redis.followsClock.Store(true)
	advance := func(at time.Time) {
		world.clock.AdvanceTo(at)
		stripeClock.AdvanceTo(at)
	}

	// both people take Compute Mini, whose sheet shows the grant the cheapest cpu-1 makes
	sam := newTier11Person(ctx, world, "sam-tier-11")
	dana := newTier11Person(ctx, world, "dana-tier-11")
	const grant = tier11EnclavePart + tier11ComputePart
	for _, person := range []*tier11Person{sam, dana} {
		if plan := tierPlan(t, person.tiers(), "mini"); plan.GrantNanoUsd != grant || plan.ComputeCredits != 5 {
			t.Fatalf("the sheet's Compute Mini grants %d with %d credits, want %d with 5", plan.GrantNanoUsd, plan.ComputeCredits, int64(grant))
		}
		person.subscriptionId = person.subscribe(ctx, world, "mini")
		if balance := person.balance(); balance.AvailableNanoUsd != grant || len(balance.Reserves) != 0 {
			t.Fatalf("the first month: %d available, %d months set aside, want %d and none", balance.AvailableNanoUsd, len(balance.Reserves), int64(grant))
		}
	}

	// months pass until one of at most 30 days before one of 31, whichever day this runs: Sam spends each month's grant,
	// and Dana spends none of hers
	months := int64(1)
	for !tier11ShortThenLong(sam.period()) {
		_, end := sam.period()
		sam.spend(ctx, sam.balance().AvailableNanoUsd)
		advance(end.Add(time.Minute))
		sam.renew(ctx)
		dana.renew(ctx)
		months++
	}

	// Sam sets up his mail enclave on cpu-1, which runs from here on, and spends the rest of this month
	rooms := newPayEnclavesOfShape(world.computeLedgerWorld, sam.device, "cpu-1", tier11Hour)
	indexer := rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, true)
	enclaveId := indexer.Ref.EnclaveId
	if balance := sam.balance(); len(balance.Reserves) != 1 || balance.Reserves[0].EnclaveId != enclaveId || balance.Reserves[0].AmountNanoUsd != 720*tier11Hour {
		t.Fatalf("starting the mail enclave set aside %+v, want 30 days at cpu-1's price", balance.Reserves)
	}
	runEnclave := func(until time.Time) {
		for at := world.clock.Now(); at.Before(until); {
			at = at.Add(tier11MeterStep)
			if until.Before(at) {
				at = until
			}
			advance(at)
			rooms.meter(ctx)
			if _, err := computeledger.ComputeBook(world.env, ctx, world.settings, computemodel.ComputeOpShard(world.settings, sam.networkId)); err != nil {
				t.Fatalf("book the mail enclave's running time: %v", err)
			}
		}
	}
	// The interval the start opened counts against the balance until the account's next version, though the month pays for it
	// (compute_enclave_reserve.go's "hold"), and a call for the whole balance is told to retry, so the meter runs once first.
	runEnclave(world.clock.Now().Add(tier11MeterStep))
	sam.spend(ctx, sam.balance().AvailableNanoUsd)

	// (1) the plan renews: the enclave's month takes the plan's own 31 days, first
	_, firstEnd := sam.period()
	runEnclave(firstEnd.Add(-time.Minute))
	before := sam.funds(world.clock.Now())
	advance(firstEnd.Add(time.Minute))
	sam.autoRenew(ctx)
	sam.renew(ctx)
	periodStart, periodEnd := sam.period()
	if !periodStart.Equal(firstEnd) || periodEnd.Sub(periodStart) != 31*24*time.Hour {
		t.Fatalf("the renewed period runs from %s to %s, want 31 days from %s", periodStart, periodEnd, firstEnd)
	}
	month := sam.month(enclaveId)
	if start := time.UnixMilli(month.PeriodStartMs).UTC(); start.Before(firstEnd.Add(-world.settings.EnclaveInterval)) || start.After(firstEnd.Add(time.Minute)) {
		t.Fatalf("the mail enclave's month starts at %s, want the interval running at the renewal, %s", start, firstEnd)
	}
	// 31 days of cpu-1 by hand, from at most one interval before the period turned to a minute after it
	interval := tier11Hour * int64(world.settings.EnclaveInterval) / int64(time.Hour)
	if whole := 31 * 24 * tier11Hour; month.AmountNanoUsd < whole-tier11Hour/60 || whole+interval < month.AmountNanoUsd {
		t.Fatalf("the 31-day month sets %d aside, want %d", month.AmountNanoUsd, whole)
	}
	// once the interval the period turned in is booked, all that came in is this month's grant
	runEnclave(world.clock.Now().Add(world.settings.EnclaveInterval))
	renewed := sam.funds(world.clock.Now())
	renewed.requireGranted(t, before, grant, world.settings.EnclaveInterval)
	available := renewed.available
	t.Logf("the 31-day period reserves %s of the %s grant and leaves %s of it; %s is available, with %s from the month before",
		sidecar.ComputeMoneyText(month.AmountNanoUsd), sidecar.ComputeMoneyText(grant), sidecar.ComputeMoneyText(grant-month.AmountNanoUsd),
		sidecar.ComputeMoneyText(available), sidecar.ComputeMoneyText(before.total()))

	// (3) Dana's plan renews the same day: with no mail enclave the whole grant is credit
	dana.renew(ctx)
	if balance := dana.balance(); balance.AvailableNanoUsd != (months+1)*grant || len(balance.Reserves) != 0 {
		t.Fatalf("Dana has %d available and %d months set aside, want every whole grant, %d", balance.AvailableNanoUsd, len(balance.Reserves), (months+1)*grant)
	}
	run.checkpoint(t, world.World, worldBlockComputeLedger, 0, 2)

	// (2) Sam spends $2 of it while his mail enclave runs on its month alone, and the plan renews again
	const spent = 2 * computeLedgerCredit
	sam.spend(ctx, spent)
	runEnclave(periodStart.Add(24 * time.Hour))
	if now := sam.balance(); now.AvailableNanoUsd != available-spent || now.Reserves[0].DrawnNanoUsd <= 0 {
		t.Fatalf("after $2 and a day's running: %d available, %d drawn, want %d and the running time from the month", now.AvailableNanoUsd, now.Reserves[0].DrawnNanoUsd, available-spent)
	}
	runEnclave(periodEnd.Add(-time.Minute))
	before = sam.funds(world.clock.Now())
	if before.balance != available-spent {
		t.Fatalf("a balance of %d before the second renewal, want the unspent %d", before.balance, available-spent)
	}
	advance(periodEnd.Add(time.Minute))
	sam.autoRenew(ctx)
	sam.renew(ctx)
	month = sam.month(enclaveId)
	runEnclave(world.clock.Now().Add(world.settings.EnclaveInterval))
	renewed = sam.funds(world.clock.Now())
	renewed.requireGranted(t, before, grant, world.settings.EnclaveInterval)
	// The unspent carries over whole, but for the interval the period turned in: the ending month pays its part of it and
	// the balance the rest.
	if want := available - spent + grant - month.AmountNanoUsd; want < renewed.available || renewed.available <= want-interval {
		t.Fatalf("%d available after the second renewal, want the unspent %d and the new month's rest, %d", renewed.available, available-spent, want)
	}
	run.checkpoint(t, world.World, worldBlockComputeLedger, 1, 2)

	// the cheapest cpu-1 goes up: the next grant follows it, the compute part still $5
	world.priceTierShapes(ctx, map[string]int64{"cpu-1": tier11RaisedSellerHour, "cpu-2s": 2 * tier11RaisedSellerHour})
	const raised = tier11EnclavePart*3/2 + tier11ComputePart
	if plan := tierPlan(t, dana.tiers(), "mini"); plan.GrantNanoUsd != raised || plan.ComputeCredits != 5 {
		t.Fatalf("the sheet's Compute Mini grants %d with %d credits at the raised price, want %d with 5", plan.GrantNanoUsd, plan.ComputeCredits, int64(raised))
	}
	dana.renew(ctx)
	if balance := dana.balance(); balance.AvailableNanoUsd != (months+1)*grant+raised || len(balance.Reserves) != 0 {
		t.Fatalf("Dana has %d available after the raised grant, want %d", balance.AvailableNanoUsd, (months+1)*grant+raised)
	}

	// Sam's mail enclave stops at the end of an interval, which gives back what its month has left. It cost its price
	// for as long as it ran.
	runEnclave(world.clock.Now().Truncate(world.settings.EnclaveInterval).Add(world.settings.EnclaveInterval))
	if stopped, err := rooms.rooms.Stop(ctx, indexer.Ref); err != nil || stopped == nil || !stopped.VmGone {
		t.Fatalf("stop the mail enclave: %+v, %v", stopped, err)
	}
	for range 2 {
		rooms.meter(ctx)
		if _, err := computeledger.ComputeBook(world.env, ctx, world.settings, computemodel.ComputeOpShard(world.settings, sam.networkId)); err != nil {
			t.Fatalf("book the mail enclave's last interval: %v", err)
		}
	}
	window, err := rooms.store.ReadRunWindow(ctx, indexer.Ref)
	if err != nil || window == nil || window.RunningFrom.IsZero() || window.RunningUntil.IsZero() {
		t.Fatalf("the mail enclave's committed window: %+v, %v", window, err)
	}
	// a month's price and running time are rounded alike
	ran, err := computeledger.ComputeEnclaveReserveAmount(tier11Hour, window.RunningFrom, window.RunningUntil)
	if err != nil {
		t.Fatal(err)
	}
	closing.expectWallets(ctx, t,
		paySoloWallet(sam.network, closing.tierNote(ctx, t, sam.network), (months+2)*grant, 0, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: sam.spent, computemodel.ComputeChargeKindEnclaveRun: ran,
		}),
		paySoloWallet(dana.network, closing.tierNote(ctx, t, dana.network), (months+1)*grant+raised, 0, nil))
	closing.finish(ctx, t)
}

// What the balance page says a person has at a time their enclave's meter has just been booked.
type tier11Funds struct {
	at time.Time
	// the balance with the open holds left out, and with them counted
	balance   int64
	available int64
	// what the mail enclave's month has left
	left int64
}

// What the person has at a time: the balance, the month set aside, and what is left to spend.
func (self *tier11Person) funds(at time.Time) *tier11Funds {
	self.t.Helper()
	page := self.balance()
	if len(page.Reserves) != 1 {
		self.t.Fatalf("the balance page lists %d months, want the mail enclave's", len(page.Reserves))
	}
	return &tier11Funds{at: at, balance: page.BalanceNanoUsd, available: page.AvailableNanoUsd, left: page.Reserves[0].LeftNanoUsd}
}

// Every credit the person has, spendable or set aside.
func (self *tier11Funds) total() int64 {
	return self.balance + self.left
}

// Between before and now the person got grant and paid for the mail enclave's finished intervals, to the nano-USD.
func (self *tier11Funds) requireGranted(t testing.TB, before *tier11Funds, grant int64, interval time.Duration) {
	t.Helper()
	intervals := int64(self.at.Truncate(interval).Sub(before.at.Truncate(interval)) / interval)
	ran := intervals * tier11Hour * int64(interval) / int64(time.Hour)
	if want := before.total() + grant - ran; self.total() != want {
		t.Fatalf("the renewal left %d in all, %d of it set aside, want %d: %d before, the grant of %d and %d intervals' %d", self.total(), self.left, want, before.total(), grant, intervals, ran)
	}
	if self.available != self.balance {
		t.Fatalf("%d of the balance of %d is available, want all of it with the enclave's interval on its month", self.available, self.balance)
	}
}

// Spends amount on a model call of the person's device, settled and booked.
func (self *tier11Person) spend(ctx context.Context, amount int64) {
	self.t.Helper()
	before := self.balance().AvailableNanoUsd
	self.world.settleInference(ctx, self.device, amount)
	self.spent += amount
	if _, err := computeledger.ComputeBook(self.world.env, ctx, self.world.settings, computemodel.ComputeOpShard(self.world.settings, self.networkId)); err != nil {
		self.t.Fatalf("book the spend: %v", err)
	}
	if after := self.balance().AvailableNanoUsd; after != before-amount {
		self.t.Fatalf("spending %d left %d available of %d", amount, after, before)
	}
}

// The minute's renewal job, which looks at the months before Stripe's invoice arrives.
func (self *tier11Person) autoRenew(ctx context.Context) {
	self.t.Helper()
	job := work.RegisteredJob(work.ComputeJobAutoRenew)
	if job == nil {
		self.t.Fatal("the renewal job is missing from the work registry")
	}
	var args []byte
	for {
		next, err := job.Run(ctx, args)
		if err != nil {
			self.t.Fatalf("the renewal job: %v", err)
		}
		if next == nil {
			return
		}
		args = next
	}
}
