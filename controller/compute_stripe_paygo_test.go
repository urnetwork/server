//go:build sidecar_pending

// Check metered subscription setup for personal and team accounts.
package controller

import (
	"context"
	"encoding/json"
	"github.com/urnetwork/server"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"testing"
	"time"
)

// Setup, a metered event, invoice retries and a final failure through Stripe's
// actual HTTP adapter. Team seat invoices keep going through the Team branch.
func testComputePaygoSubscription(t *testing.T, team bool) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, env := newTestComputeRenew(tb)
		ctx := context.Background()
		serviceClock, err := env.Clock()
		if err != nil {
			tb.Fatal(err)
		}
		clock := sidecartest.NewFakeClock(serviceClock.Now().Add(-time.Hour))
		stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: "paygo", Clock: clock})
		if err != nil {
			tb.Fatal(err)
		}
		defer stores.Close()
		rail := stores.Stripe
		instance.settings.ApiUrl = rail.Url()
		instance.deps.ApiKey = func() (string, error) { return rail.ApiKey(), nil }
		instance.deps.Config = func() (*ComputeStripeConfig, error) {
			return &ComputeStripeConfig{ProductId: "prod_test_compute", SuccessUrl: "https://ur.example/success", CancelUrl: "https://ur.example/cancel",
				Paygo: ComputeStripePaygoConfig{SuccessUrl: "https://ur.example/app/account/compute?checkout=complete", CancelUrl: "https://ur.example/app/account/compute?checkout=cancel", TestOnly: true, PriceId: "price_test_compute_block", TeamPriceId: "price_test_team_compute_block", MeterId: "mtr_test_compute_blocks", EventName: "compute_blocks"}}, nil
		}
		networkId, payer := server.NewId(), server.NewId()
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		testComputeSpendableSale.open(networkId)
		customer, err := instance.ComputeStripeCustomer(ctx, networkId, payer)
		if err != nil {
			tb.Fatal(err)
		}
		account := &ComputeStripePaygoAccount{}
		seats := int64(0)
		if team {
			seats = 7
			account.CustomerId = customer
			account.SubscriptionId = rail.OpenPaygo(customer, networkId.String(), seats)
		} else {
			rail.OpenPaygo(customer, "", 0)
		}
		instance.deps.PaygoAccount = func(ctx context.Context, network server.Id, member server.Id) (*ComputeStripePaygoAccount, error) {
			if network != networkId || member != payer {
				tb.Fatal("setup changed payer")
			}
			return account, nil
		}
		settings := instance.deps.Ledger
		read := func() *sidecarmodel.ComputePaygo {
			tb.Helper()
			state, err := sidecarcontroller.ComputePaygoOf(env, ctx, settings, networkId)
			if err != nil {
				tb.Fatal(err)
			}
			return state
		}
		change := &sidecarcontroller.ComputePaygoChange{NetworkId: networkId, MemberId: payer, On: true, CapNanoUsd: 3 * settings.PaygoBlockNanoUsd}
		url, err := sidecarcontroller.ComputePaygoSet(env, ctx, settings, change, instance)
		if err != nil || url == "" || read().State != sidecarmodel.ComputePaygoStateOff {
			tb.Fatalf("setup %q %v", url, err)
		}
		if err := rail.CompletePaygo(); err != nil {
			tb.Fatal(err)
		}
		deliver := func(kind string, handled bool) {
			tb.Helper()
			event := &StripeWebhookArgs{}
			notice := rail.Events().Last(kind)
			if notice == nil {
				tb.Fatalf("no %s", kind)
			}
			if err := json.Unmarshal(notice.Body, event); err != nil {
				tb.Fatal(err)
			}
			for range 2 {
				got, _, err := instance.Webhook(ctx, event)
				if err != nil || got != handled {
					tb.Fatalf("%s handled=%t want %t %v", kind, got, handled, err)
				}
			}
		}
		deliver("checkout.session.completed", true)
		sub, actualSeats, threshold, count := rail.PaygoUsage()
		if sub == "" || team && sub != account.SubscriptionId || actualSeats != seats || threshold != 10 || count != 0 || read().State != sidecarmodel.ComputePaygoStateOn {
			tb.Fatalf("subscription %q seats=%d threshold=%d units=%d", sub, actualSeats, threshold, count)
		}
		for range 2 {
			if _, err := sidecarcontroller.ComputePaygoStep(env, ctx, settings, networkId, instance); err != nil {
				tb.Fatal(err)
			}
		}
		if _, _, _, count := rail.PaygoUsage(); count != 1 || read().PeriodBlocksNanoUsd != settings.PaygoBlockNanoUsd {
			tb.Fatalf("want one unit and one block, got %d and %+v", count, read())
		}
		clock.Advance(2 * time.Hour)
		for _, kind := range []string{"invoice.payment_failed", "invoice.marked_uncollectible"} {
			if err := rail.InvoicePaygo("in_block", kind, 1); err != nil {
				tb.Fatal(err)
			}
			deliver(kind, !team)
			if read().State != sidecarmodel.ComputePaygoStateSuspended {
				tb.Fatalf("%s did not suspend", kind)
			}
		}
		balance, err := sidecarcontroller.ComputeBalanceOf(env, ctx, settings, networkId)
		if err != nil || balance.BalanceNanoUsd != 0 {
			tb.Fatalf("only the unpaid block should reverse %+v %v", balance, err)
		}
		if len(rail.NotBuiltRequests()) != 0 {
			tb.Fatalf("unexpected Stripe calls %v", rail.NotBuiltRequests())
		}
	})
}

// A personal network gets a new subscription for the metered item.
func TestComputePaygoPersonalSubscription(t *testing.T) { testComputePaygoSubscription(t, false) }

// A Team gets a new meter on the same subscription and keeps every seat.
func TestComputePaygoTeamSubscription(t *testing.T) { testComputePaygoSubscription(t, true) }
