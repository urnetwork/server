//go:build sidecar_pending

// Pay as you go against the market's own invoices: FakeStripe bills the metered item by itself, at the threshold and at
// the period's end, and the product binds, pays, suspends and reverses the blocks those invoices name (DESIGN-COMPUTE
// §48.9, §48.10; TIER-16, TIER-17). compute_stripe_paygo_test.go sends invoices the test wrote; this holds the fake's to
// the same reader, so an end-to-end test may rely on them.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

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
	networkId, payer := server.NewId(), server.NewId()
	// a test makes several over one database, which holds each of the market's subscriptions once
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: "paygo market " + networkId.String(), Clock: clock})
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

// The newest event of kind, as the market sends it.
func (self *testComputePaygoMarket) event(kind string) *StripeWebhookArgs {
	self.tb.Helper()
	notice := self.stripe.Events().Last(kind)
	if notice == nil {
		self.tb.Fatalf("the market made no %s", kind)
	}
	event := &StripeWebhookArgs{}
	if err := json.Unmarshal(notice.Body, event); err != nil {
		self.tb.Fatal(err)
	}
	return event
}

// Delivers the newest event of kind twice, as a market may.
func (self *testComputePaygoMarket) deliver(kind string, handled bool) {
	self.tb.Helper()
	event := self.event(kind)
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

// The network's setup as the ledger holds it.
func (self *testComputePaygoMarket) billing() *sidecarmodel.ComputePaygoBilling {
	self.tb.Helper()
	row, err := sidecarcontroller.ComputePaygoRead(self.instance.deps.Env(), self.ctx, self.networkId)
	if err != nil || row == nil {
		self.tb.Fatalf("the setup: %+v %v", row, err)
	}
	return row
}

// Asks the market for a refund of amountCents of a block, twice, as a retry does.
func (self *testComputePaygoMarket) refundBlock(lotId server.Id, invoiceId string, paid bool, amountCents int64) {
	self.tb.Helper()
	for range 2 {
		if err := self.instance.RefundLot(self.ctx, &sidecarcontroller.ComputeStripeLotRefund{
			PaymentIntentId: "paygo_synthetic_block", LotId: lotId, AmountCents: amountCents, Reason: sidecarcontroller.ComputeRefundReasonSelfServe,
			Block: &sidecarmodel.ComputePaygoBlock{CustomerId: self.billing().CustomerId, InvoiceId: invoiceId, Paid: paid},
		}); err != nil {
			self.tb.Fatal(err)
		}
	}
}

// An unspent block no invoice has yet is given back off the next one, once, and the end of a deleted network's
// subscription bills what is left at once: the card pays the spent part alone, and the subscription is gone.
func TestComputePaygoMarketEndBillsTheSpentPartAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 0, computetest.FakeStripeCardSucceeds)
		market.step()
		row := market.billing()
		market.refundBlock(server.NewId(), "", false, 300)
		credits := market.stripe.BalanceCredits(row.CustomerId)
		if len(credits) != 1 || credits[0].Amount != -300 || credits[0].Metadata[ComputeStripeMetadataRefund] != sidecarcontroller.ComputeRefundReasonSelfServe {
			tb.Fatalf("the credits on the customer's balance: %+v", credits)
		}
		for range 2 {
			if err := market.instance.PaygoEnd(market.ctx, row); err != nil {
				tb.Fatal(err)
			}
		}
		invoices := market.account.Invoices()
		if len(invoices) != 1 || invoices[0].Blocks != 1 || invoices[0].Amount != 500 || invoices[0].AmountDue != 200 || invoices[0].Status != "paid" {
			tb.Fatalf("the last invoice: %+v", invoices)
		}
		market.deliver("customer.subscription.deleted", true)
		market.deliver("invoice.paid", true)
		if bound, paid := market.blocks(); bound != 1 || paid != 1 || market.read().State != sidecarmodel.ComputePaygoStateOff {
			tb.Fatalf("after the end: %d blocks bound and %d paid, %+v", bound, paid, market.read())
		}
		if len(market.stripe.NotBuiltRequests()) != 0 {
			tb.Fatalf("unexpected Stripe calls %v", market.stripe.NotBuiltRequests())
		}
	})
}

// A block whose invoice was paid is given back on the card that paid it, once, and never on the customer's balance.
func TestComputePaygoMarketRefundsAPaidBlockOnItsInvoice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardSucceeds)
		market.step()
		market.deliver("invoice.paid", true)
		market.refundBlock(server.NewId(), market.account.Invoices()[0].Id, true, 300)
		if count := market.stripe.RequestCount("POST /v1/refunds"); count != 1 || len(market.stripe.BalanceCredits(market.billing().CustomerId)) != 0 {
			tb.Fatalf("%d refunds, credits %+v", count, market.stripe.BalanceCredits(market.billing().CustomerId))
		}
		// the ledger made it, so the market's word of it reverses nothing
		market.deliver("charge.refunded", true)
		if got := market.balance(); got != market.settings.PaygoBlockNanoUsd {
			tb.Fatalf("the ledger's own refund moved the balance to %d", got)
		}
	})
}

// The market takes what it owes a customer off a block's invoice first, and charges the card for the rest. The block is
// given back the way it was paid: to the card what it paid, the rest to the customer's balance, and each once.
func TestComputePaygoMarketRefundsABlockPaidFromCredit(t *testing.T) {
	const part = 400
	for _, test := range []struct {
		// what the market owes the customer before the block, and what its refund gives the card
		owed int64
		card int64
	}{{300, 200}, {500, 0}} {
		server.DefaultTestEnv().Run(t, func(tb testing.TB) {
			market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardSucceeds)
			customer := market.billing().CustomerId
			client, err := market.instance.client()
			if err != nil {
				tb.Fatal(err)
			}
			if _, err := client.V1CustomerBalanceTransactions.Create(market.ctx, &stripe.CustomerBalanceTransactionCreateParams{
				Customer: stripe.String(customer), Amount: stripe.Int64(-test.owed), Currency: stripe.String(computeStripeCurrency),
			}); err != nil {
				tb.Fatal(err)
			}
			market.step()
			market.deliver("invoice.paid", true)
			invoice := market.account.Invoices()[0]
			if invoice.Amount != 500 || invoice.AmountDue != 500-test.owed {
				tb.Fatalf("a block billed with %d cents owed: %+v", test.owed, invoice)
			}
			lotId := server.NewId()
			market.refundBlock(lotId, invoice.Id, true, part)
			balance, err := market.stripe.CustomerBalance(customer)
			if err != nil {
				tb.Fatal(err)
			}
			if card := testComputeLotRefunded(tb, market.stripe, lotId); card != test.card || balance != test.card-part {
				tb.Fatalf("a block billed with %d cents owed gave back %d to the card and %d to the balance, want %d and %d", test.owed, card, -balance, test.card, part-test.card)
			}
		})
	}
}

// A payer whose subscription ended at the market sets pay as you go up again and gets a new one, which bills.
func TestComputePaygoMarketSetsUpAgainAfterTheSubscriptionEnded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardSucceeds)
		former := market.account.Subscription()
		if err := market.account.Cancel(); err != nil {
			tb.Fatal(err)
		}
		market.deliver("customer.subscription.deleted", true)
		if market.read().State != sidecarmodel.ComputePaygoStateOff {
			tb.Fatalf("after the subscription ended: %+v", market.read())
		}
		env := market.instance.deps.Env()
		if _, err := sidecarcontroller.ComputePaygoSet(env, market.ctx, market.settings, &sidecarcontroller.ComputePaygoChange{
			NetworkId: market.networkId, MemberId: market.billing().MemberId, On: true,
		}, market.instance); err != nil {
			tb.Fatal(err)
		}
		if err := market.account.CompleteSetup(); err != nil {
			tb.Fatal(err)
		}
		market.deliver("checkout.session.completed", true)
		if state := market.read(); state.State != sidecarmodel.ComputePaygoStateOn || state.StripeSub == former || state.StripeSub != market.account.Subscription() {
			tb.Fatalf("after the second setup: %+v, the first subscription %s", state, former)
		}
		market.step()
		if got := market.balance(); got != market.settings.PaygoBlockNanoUsd {
			tb.Fatalf("the balance on the new subscription: %d", got)
		}
	})
}

// A person's own subscription bills its last block after the network moved to a Team's: the invoice pays that block, and
// the Team's setup stands.
func TestComputePaygoMarketFormerSubscriptionPaysItsBlock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 0, computetest.FakeStripeCardSucceeds)
		market.step()
		person := market.billing()
		team := *person
		team.StripeSub, team.ItemId, team.CustomerId, team.SetupId, team.Team = "sub_test_team_"+market.networkId.String(), "si_test_team", "cus_test_team", "cs_test_team_"+market.networkId.String(), true
		if err := sidecarcontroller.ComputePaygoActivate(market.instance.deps.Env(), market.ctx, market.settings, &team, person.SetupId); err != nil {
			tb.Fatal(err)
		}
		market.clock.Advance(market.account.PeriodEnd().Sub(market.clock.Now()))
		if _, err := market.account.Renew(); err != nil {
			tb.Fatal(err)
		}
		market.deliver("invoice.paid", true)
		if bound, paid := market.blocks(); bound != 1 || paid != 1 {
			tb.Fatalf("%d blocks bound and %d paid", bound, paid)
		}
		if state := market.read(); state.StripeSub != team.StripeSub || state.State != sidecarmodel.ComputePaygoStateOn || !state.FirstPaid {
			tb.Fatalf("the Team's setup: %+v", state)
		}
	})
}

// An invoice written off and then paid from the market's own page credits its block again, once.
func TestComputePaygoMarketPaymentAfterAWriteOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardDeclines)
		market.step()
		market.deliver("invoice.payment_failed", true)
		invoiceId := market.account.Invoices()[0].Id
		if err := market.account.Uncollectible(invoiceId); err != nil {
			tb.Fatal(err)
		}
		market.deliver("invoice.marked_uncollectible", true)
		if err := market.account.SetCard(&computetest.FakeStripeCard{Label: "later", Behavior: computetest.FakeStripeCardSucceeds}); err != nil {
			tb.Fatal(err)
		}
		if paid, err := market.account.PayWrittenOff(invoiceId); err != nil || !paid {
			tb.Fatalf("the payment after the write-off: %t %v", paid, err)
		}
		market.deliver("invoice.paid", true)
		market.deliver("invoice.marked_uncollectible", true)
		if _, paid := market.blocks(); paid != 1 || market.balance() != market.settings.PaygoBlockNanoUsd {
			tb.Fatalf("%d blocks paid, the balance %d", paid, market.balance())
		}
	})
}

// The bank takes back what paid a block's invoice: the block is reversed once, and compute is suspended for a person's
// review, as after any chargeback.
func TestComputePaygoMarketDisputeReversesItsBlocks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		market := newTestComputePaygoMarket(tb, 0, 1, computetest.FakeStripeCardSucceeds)
		market.step()
		market.deliver("invoice.paid", true)
		intentId, err := func() (string, error) {
			client, err := market.instance.client()
			if err != nil {
				return "", err
			}
			return market.instance.invoiceIntent(market.ctx, client, market.account.Invoices()[0].Id)
		}()
		if err != nil || intentId == "" {
			tb.Fatalf("the invoice's payment: %q %v", intentId, err)
		}
		if _, err := market.stripe.Dispute(intentId, "fraudulent"); err != nil {
			tb.Fatal(err)
		}
		market.deliver("charge.dispute.created", true)
		market.deliver("charge.dispute.funds_withdrawn", true)
		if got := market.balance(); got != 0 {
			tb.Fatalf("the balance after the chargeback: %d", got)
		}
		state, err := sidecarcontroller.ComputeAccountStateOf(market.instance.deps.Env(), market.ctx, market.networkId)
		if err != nil || state != sidecarmodel.ComputeAccountStateSuspended {
			tb.Fatalf("the account after the chargeback: %s %v", state, err)
		}
	})
}

// The money that paid a block's invoice goes back before the invoice's own event binds the block, or credits it again
// after a write-off: the refund's and the dispute's events find nothing to reverse. The invoice's event reverses the block
// then, and a chargeback suspends compute also where the payment was refunded too, which by itself suspends nothing
// (DESIGN-COMPUTE §9.11, §9.12). Where the market cannot say what the bank did, the event fails and the next delivery
// reverses the block. A dispute won and the ledger's own refund take nothing.
func TestComputePaygoMarketPaymentThatWentBackBeforeItsInvoiceWasBound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for _, test := range []struct {
			name string
			// a Team's, 0 for a person's own
			seats int64
			// the invoice was written off before it was paid
			writtenOff bool
			// refunded in full, by whom the refund's metadata says
			refunded map[string]string
			disputed bool
			// the dispute is won before the invoice's event comes
			won bool
			// the market fails to list the disputes at the first delivery
			listFails bool
			reversed  bool
			review    bool
		}{
			{name: "refunded", refunded: map[string]string{}, reversed: true},
			{name: "charged back", disputed: true, reversed: true, review: true},
			{name: "charged back, told late", disputed: true, listFails: true, reversed: true, review: true},
			{name: "refunded and charged back", refunded: map[string]string{}, disputed: true, reversed: true, review: true},
			{name: "a Team's refunded", seats: 5, refunded: map[string]string{}, reversed: true},
			{name: "a Team's charged back", seats: 5, disputed: true, reversed: true, review: true},
			// the write-off itself waits for a review
			{name: "written off, paid and refunded", writtenOff: true, refunded: map[string]string{}, reversed: true, review: true},
			{name: "a dispute won", disputed: true, won: true},
			{name: "refunded by the ledger", refunded: map[string]string{ComputeStripeMetadataRefund: sidecarcontroller.ComputeRefundReasonSelfServe}},
		} {
			behavior := computetest.FakeStripeCardSucceeds
			if test.writtenOff {
				behavior = computetest.FakeStripeCardDeclines
			}
			market := newTestComputePaygoMarket(tb, test.seats, 1, behavior)
			personal := test.seats == 0
			block := market.settings.PaygoBlockNanoUsd
			market.step()
			invoiceId := market.account.Invoices()[0].Id
			if test.writtenOff {
				market.deliver("invoice.payment_failed", personal)
				if err := market.account.Uncollectible(invoiceId); err != nil {
					tb.Fatal(err)
				}
				market.deliver("invoice.marked_uncollectible", personal)
				if err := market.account.SetCard(&computetest.FakeStripeCard{Label: "later", Behavior: computetest.FakeStripeCardSucceeds}); err != nil {
					tb.Fatal(err)
				}
				if paid, err := market.account.PayWrittenOff(invoiceId); err != nil || !paid {
					tb.Fatalf("%s: the payment after the write-off: %t %v", test.name, paid, err)
				}
			}
			// an earlier block has its invoice, so the market is asked whose payment went back
			server.Tx(market.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(market.ctx, `
					INSERT INTO compute_paygo_usage (reference, network_id, stripe_sub, customer_id, create_time, sent, invoice_id, paid)
					VALUES ($1, $2, 'sub_synthetic_before', 'cus_synthetic_before', now(), true, 'in_synthetic_before', true)
				`, "paygo_synthetic_before_"+market.networkId.String(), market.networkId))
			})

			client, err := market.instance.client()
			if err != nil {
				tb.Fatal(err)
			}
			intentId, err := market.instance.invoiceIntent(market.ctx, client, invoiceId)
			if err != nil || intentId == "" {
				tb.Fatalf("%s: the invoice's payment: %q %v", test.name, intentId, err)
			}
			before := market.balance()
			if test.refunded != nil {
				if _, err := client.V1Refunds.Create(market.ctx, &stripe.RefundCreateParams{PaymentIntent: stripe.String(intentId), Metadata: test.refunded}); err != nil {
					tb.Fatal(err)
				}
				market.deliver("charge.refunded", personal)
			}
			if test.disputed {
				disputeId, err := market.stripe.Dispute(intentId, "fraudulent")
				if err != nil {
					tb.Fatal(err)
				}
				market.deliver("charge.dispute.created", personal)
				if test.won {
					if err := market.stripe.CloseDispute(disputeId, true); err != nil {
						tb.Fatal(err)
					}
				}
			}
			if got := market.balance(); got != before {
				tb.Fatalf("%s: the balance went from %d to %d before the invoice's own event", test.name, before, got)
			}

			if test.listFails {
				const route = "GET /v1/disputes"
				if err := market.stripe.Arm(computetest.FakeStoreFaultRateLimited, route, 0); err != nil {
					tb.Fatal(err)
				}
				if handled, _, err := market.instance.Webhook(market.ctx, market.event("invoice.paid")); !handled || err == nil {
					tb.Fatalf("%s: with the disputes unread the event was taken, handled %t", test.name, handled)
				}
				market.stripe.Disarm(route)
			}
			market.deliver("invoice.paid", personal)
			if bound, paid := market.blocks(); bound != 2 || paid != 2 {
				tb.Fatalf("%s: %d blocks bound and %d paid, want both", test.name, bound, paid)
			}
			want := block
			if test.reversed {
				want = 0
			}
			if got := market.balance(); got != want {
				tb.Fatalf("%s: the balance is %d, want %d", test.name, got, want)
			}
			review, err := sidecarcontroller.ComputeChargebackSuspended(market.instance.deps.Env(), market.ctx, market.networkId)
			if err != nil || review != test.review {
				tb.Fatalf("%s: waits for a review %t, want %t, %v", test.name, review, test.review, err)
			}
			if len(market.stripe.NotBuiltRequests()) != 0 {
				tb.Fatalf("%s: unexpected Stripe calls %v", test.name, market.stripe.NotBuiltRequests())
			}
		}
	})
}

// A person's metered invoice, and the end of their subscription, that reach a process where compute is not active: it can
// neither bind the blocks nor turn the meter off, so it answers an error, as for the rest of compute's money
// (compute_stripe_webhook.go), and the market's next delivery, to a process where compute is active, does both. A Team's
// go on to the handlers of its base and seats all the same.
func TestComputePaygoMarketEventsWaitForAProcessWithCompute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		for _, seats := range []int64{0, 5} {
			personal := seats == 0
			market := newTestComputePaygoMarket(tb, seats, 1, computetest.FakeStripeCardSucceeds)
			active := true
			market.instance.deps.Active = func() bool { return active }
			// kind's newest event where compute is not active
			unserved := func(kind string) {
				tb.Helper()
				active = false
				handled, _, err := market.instance.Webhook(market.ctx, market.event(kind))
				active = true
				if handled != personal || personal != errors.Is(err, errComputeStripeInactive) || !personal && err != nil {
					tb.Fatalf("%d seats: %s with compute not active: handled %t, %v", seats, kind, handled, err)
				}
			}

			market.step()
			unserved("invoice.paid")
			if bound, paid := market.blocks(); bound != 0 || paid != 0 {
				tb.Fatalf("%d seats: %d blocks bound and %d paid with compute not active", seats, bound, paid)
			}
			market.deliver("invoice.paid", personal)
			if bound, paid := market.blocks(); bound != 1 || paid != 1 {
				tb.Fatalf("%d seats: %d blocks bound and %d paid, want the invoice's one", seats, bound, paid)
			}

			if err := market.account.Cancel(); err != nil {
				tb.Fatal(err)
			}
			unserved("customer.subscription.deleted")
			if state := market.read().State; state != sidecarmodel.ComputePaygoStateOn {
				tb.Fatalf("%d seats: the meter is %v with compute not active", seats, state)
			}
			market.deliver("customer.subscription.deleted", personal)
			if state := market.read().State; state != sidecarmodel.ComputePaygoStateOff {
				tb.Fatalf("%d seats: the meter is %v once its subscription ended", seats, state)
			}
		}
	})
}
