//go:build sidecar_pending

// Pay as you go against the market's own invoices: FakeStripe bills the metered item by itself, at the threshold and at
// the period's end, and the product binds, pays, suspends and reverses the blocks those invoices name (DESIGN-COMPUTE
// §48.9, §48.10; TIER-16, TIER-17). compute_stripe_paygo_test.go sends invoices the test wrote; this holds the fake's to
// the same reader, so an end-to-end test may rely on them.
package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One network paying by usage over a FakeStripe that bills by itself.
type testComputePaygoMarket struct {
	tb        testing.TB
	ctx       context.Context
	instance  *ComputeServerStripe
	settings  *sidecarmodel.ComputeLedgerSettings
	clock     *sidecartest.FakeClock
	stripe    *computetest.FakeStripe
	account   *computetest.FakeStripePaygo
	networkId server.Id
	read      func() *sidecarmodel.ComputePaygo
	step      func()
	balance   func() int64
}

// Turns pay as you go on for a new network, a Team of seats where it is not 0, invoiced early at billAtBlocks, 0 for the
// default, and charged to a card that behaves as named.
func newTestComputePaygoMarket(tb testing.TB, seats int64, billAtBlocks int64, behavior computetest.FakeStripeCardBehavior) *testComputePaygoMarket {
	tb.Helper()
	ctx := context.Background()
	instance, _, env := newTestComputeRenew(tb)
	serviceClock, err := env.Clock()
	if err != nil {
		tb.Fatal(err)
	}
	// the market's period opens before the first block
	clock := sidecartest.NewFakeClock(serviceClock.Now().Add(-time.Hour))
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: "paygo market", Clock: clock})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(stores.Close)
	prices := computetest.DefaultFakeStripePaygoSettings()
	instance.settings.ApiUrl = stores.Stripe.Url()
	instance.deps.ApiKey = func() (string, error) { return stores.Stripe.ApiKey(), nil }
	instance.deps.Config = func() (*ComputeStripeConfig, error) {
		return &ComputeStripeConfig{ProductId: "prod_test_compute", SuccessUrl: "https://ur.example/success", CancelUrl: "https://ur.example/cancel",
			Paygo: ComputeStripePaygoConfig{SuccessUrl: "https://ur.example/app/account/compute?checkout=complete", CancelUrl: "https://ur.example/app/account/compute?checkout=cancel",
				TestOnly: true, PriceId: prices.PriceId, TeamPriceId: prices.TeamPriceId, MeterId: prices.MeterId, EventName: prices.EventName}}, nil
	}
	networkId, payer := server.NewId(), server.NewId()
	InstallComputeNotices()
	model.Testing_CreateNetwork(ctx, networkId, "market-"+networkId.String()[24:], payer)
	testComputeSpendableOnce.Do(func() {
		sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
	})
	testComputeSpendableSale.open(networkId)
	customer, err := instance.ComputeStripeCustomer(ctx, networkId, payer)
	if err != nil {
		tb.Fatal(err)
	}
	card := &computetest.FakeStripeCard{Label: "market", Behavior: behavior}
	existing := &ComputeStripePaygoAccount{}
	if seats != 0 {
		opened, err := stores.Stripe.OpenPaygoAccount(&computetest.FakeStripePaygoArgs{CustomerId: customer, Card: card, TeamNetworkId: networkId.String(), Seats: seats})
		if err != nil {
			tb.Fatal(err)
		}
		existing.CustomerId, existing.SubscriptionId = customer, opened.Subscription()
	} else {
		stores.Stripe.EnablePaygo(card)
	}
	instance.deps.PaygoAccount = func(ctx context.Context, network server.Id, member server.Id) (*ComputeStripePaygoAccount, error) {
		return existing, nil
	}
	settings := instance.deps.Ledger
	self := &testComputePaygoMarket{tb: tb, ctx: ctx, instance: instance, settings: settings, clock: clock, stripe: stores.Stripe, networkId: networkId}
	self.read = func() *sidecarmodel.ComputePaygo {
		tb.Helper()
		state, err := sidecarcontroller.ComputePaygoOf(env, ctx, settings, networkId)
		if err != nil {
			tb.Fatal(err)
		}
		return state
	}
	self.step = func() {
		tb.Helper()
		if _, err := sidecarcontroller.ComputePaygoStep(env, ctx, settings, networkId, instance); err != nil {
			tb.Fatal(err)
		}
	}
	self.balance = func() int64 {
		tb.Helper()
		balance, err := sidecarcontroller.ComputeBalanceOf(env, ctx, settings, networkId)
		if err != nil || balance == nil {
			tb.Fatalf("the balance: %+v %v", balance, err)
		}
		return balance.BalanceNanoUsd
	}
	change := &sidecarcontroller.ComputePaygoChange{NetworkId: networkId, MemberId: payer, On: true,
		BillAtNanoUsd: billAtBlocks * settings.PaygoBlockNanoUsd, CapNanoUsd: 3 * settings.PaygoBlockNanoUsd}
	if _, err := sidecarcontroller.ComputePaygoSet(env, ctx, settings, change, instance); err != nil {
		tb.Fatal(err)
	}
	self.account = stores.Stripe.Paygo(customer)
	if self.account == nil {
		tb.Fatal("the market opened no account for the setup")
	}
	if err := self.account.CompleteSetup(); err != nil {
		tb.Fatal(err)
	}
	self.deliver("checkout.session.completed", true)
	if self.read().State != sidecarmodel.ComputePaygoStateOn {
		tb.Fatal("the setup did not turn pay as you go on")
	}
	return self
}

// Delivers the newest event of kind twice, as a market may.
func (self *testComputePaygoMarket) deliver(kind string, handled bool) {
	self.tb.Helper()
	notice := self.stripe.Events().Last(kind)
	if notice == nil {
		self.tb.Fatalf("the market made no %s", kind)
	}
	event := &StripeWebhookArgs{}
	if err := json.Unmarshal(notice.Body, event); err != nil {
		self.tb.Fatal(err)
	}
	for range 2 {
		got, _, err := self.instance.Webhook(self.ctx, event)
		if err != nil || got != handled {
			self.tb.Fatalf("%s handled=%t want %t %v", kind, got, handled, err)
		}
	}
}

// How many of the network's blocks an invoice has, and how many of those it paid.
func (self *testComputePaygoMarket) blocks() (bound int, paid int) {
	self.tb.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `
			SELECT count(*) FILTER (WHERE invoice_id IS NOT NULL), count(*) FILTER (WHERE paid)
			FROM compute_paygo_usage WHERE network_id = $1
		`, self.networkId).Scan(&bound, &paid))
	})
	return bound, paid
}

// The market invoices a person's block at the threshold by itself, and its invoice.paid pays that block once.
func TestComputePaygoMarketThresholdInvoicePaysItsBlock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardSucceeds)
		market.step()
		invoices := market.account.Invoices()
		if len(invoices) != 1 || invoices[0].Reason != "subscription_threshold" || invoices[0].Blocks != 1 || invoices[0].Status != "paid" {
			tb.Fatalf("the market's invoices: %+v", invoices)
		}
		market.deliver("invoice.paid", true)
		if bound, paid := market.blocks(); bound != 1 || paid != 1 || !market.read().FirstPaid {
			tb.Fatalf("%d blocks bound and %d paid, first paid %t", bound, paid, market.read().FirstPaid)
		}
		if got := market.balance(); got != market.settings.PaygoBlockNanoUsd {
			tb.Fatalf("the balance: %d", got)
		}
	})
}

// A declined threshold invoice suspends the sale, and giving up on it takes its block back.
func TestComputePaygoMarketFailedInvoiceReversesItsBlock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardDeclines)
		market.step()
		market.deliver("invoice.payment_failed", true)
		if market.read().State != sidecarmodel.ComputePaygoStateSuspended || market.balance() != market.settings.PaygoBlockNanoUsd {
			tb.Fatalf("after the first failure: %+v", market.read())
		}
		if err := market.account.Uncollectible(market.account.Invoices()[0].Id); err != nil {
			tb.Fatal(err)
		}
		market.deliver("invoice.marked_uncollectible", true)
		if market.read().State != sidecarmodel.ComputePaygoStateSuspended || market.balance() != 0 {
			tb.Fatalf("after the final failure: %+v", market.read())
		}
	})
}

// A declined threshold invoice that a later card pays gives the sale back, its block paid and never reversed: the market's
// own retry on the new card is what the product hears of.
func TestComputePaygoMarketRetriedInvoicePaysItsBlock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardDeclines)
		market.step()
		market.deliver("invoice.payment_failed", true)
		if state := market.read(); state.State != sidecarmodel.ComputePaygoStateSuspended || state.FirstPaid {
			tb.Fatalf("after the failure: %+v", state)
		}
		if err := market.account.SetCard(&computetest.FakeStripeCard{Label: "new", Behavior: computetest.FakeStripeCardSucceeds}); err != nil {
			tb.Fatal(err)
		}
		if paid, err := market.account.Retry(market.account.Invoices()[0].Id); err != nil || !paid {
			tb.Fatalf("the retry on the new card: %t %v", paid, err)
		}
		market.deliver("invoice.paid", true)
		if state := market.read(); state.State != sidecarmodel.ComputePaygoStateOn || !state.FirstPaid {
			tb.Fatalf("after the retry: %+v", state)
		}
		if bound, paid := market.blocks(); bound != 1 || paid != 1 || market.balance() != market.settings.PaygoBlockNanoUsd {
			tb.Fatalf("%d blocks bound and %d paid, the balance %d", bound, paid, market.balance())
		}
	})
}

// A Team's one period invoice carries its base, its seats and the block, and reaches the Team's own reader too.
func TestComputePaygoMarketTeamInvoiceCarriesSeatsAndBlocks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 5, 0, computetest.FakeStripeCardSucceeds)
		market.step()
		market.clock.Advance(market.account.PeriodEnd().Sub(market.clock.Now()))
		if _, err := market.account.Renew(); err != nil {
			tb.Fatal(err)
		}
		invoices := market.account.Invoices()
		if len(invoices) != 1 || invoices[0].Seats != 5 || invoices[0].Blocks != 1 || invoices[0].BlocksAmount != 500 || invoices[0].Amount <= 500 {
			tb.Fatalf("the market's invoices: %+v", invoices)
		}
		market.deliver("invoice.paid", false)
		if bound, paid := market.blocks(); bound != 1 || paid != 1 {
			tb.Fatalf("%d blocks bound and %d paid", bound, paid)
		}
		if state := market.read(); state.State != sidecarmodel.ComputePaygoStateOn || !state.FirstPaid {
			tb.Fatalf("the Team's meter: %+v", state)
		}
	})
}
