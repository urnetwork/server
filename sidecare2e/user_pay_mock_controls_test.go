//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exercise refunds and web-only billing with the enrolled owner and private processor.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// TestE2eUserPay2MockRefund covers one ordinary private checkout and its refund.
func TestE2eUserPay2MockRefund(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay2-mock-refund")
		client := world.client(buyer.Owner())
		computeledger.RegisterComputeSpendableService("pay2-mock-refund", computeLedgerStripeBuyer{networkId: sidecar.Id(buyer.NetworkId)})
		const credits = 10
		const amount = credits * computeLedgerCredit
		intent, purchased := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: credits})
		before, err := client.Balance(ctx)
		if err != nil || before == nil || before.BalanceNanoUsd != amount || before.AvailableNanoUsd != amount {
			t.Fatalf("one purchased credit pack: %+v, %v", before, err)
		}
		refund, err := client.Refund(ctx, purchased.LotId)
		if err != nil || refund == nil || refund.LotId != purchased.LotId || refund.RefundedNanoUsd != amount {
			t.Fatalf("refund the unspent lot: %+v, %v", refund, err)
		}
		refunded, err := client.Balance(ctx)
		if err != nil || refunded == nil || refunded.BalanceNanoUsd != 0 || refunded.AvailableNanoUsd != 0 ||
			refunded.HeldNanoUsd != 0 || refunded.State != sidecar.ComputeAccountStateSuspended || refunded.Version <= before.Version {
			t.Fatalf("the first refund emptied and suspended the wallet: before %+v, after %+v, %v", before, refunded, err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
		retry, err := client.Refund(ctx, purchased.LotId)
		if err != nil || retry == nil || retry.LotId != purchased.LotId || retry.RefundedNanoUsd != amount {
			t.Fatalf("read the same refund on retry: %+v, %v", retry, err)
		}
		if calls := world.stripe.RequestCount("POST /v1/refunds"); calls != 1 {
			t.Fatalf("the mock processor received %d refunds, want one", calls)
		}
		world.checkCharge(intent, amount, amount)
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.BalanceNanoUsd != 0 || after.AvailableNanoUsd != 0 || after.HeldNanoUsd != refunded.HeldNanoUsd || after.State != refunded.State || after.Version != refunded.Version {
			t.Fatalf("refund replay changed the wallet: first refund %+v, replay %+v, %v", refunded, after, err)
		}
		t.Log("private checkout and authorized refund settled once through replay")
	})
}

// Only settled spend triggers a metered block.
func TestE2eUserPay3MockTopup(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay3-mock-topup")
		device := buyer.Owner()
		client := world.client(device)
		networkId := sidecar.Id(buyer.NetworkId)
		computeledger.RegisterComputeSpendableService("pay3-mock-topup", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()
		const credit = computeLedgerCredit
		const credits, threshold, spend = 10, 5 * credit, 7 * credit
		requirePay3LegacyRefused(ctx, world, client, credits, threshold)
		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: credits})
		enablePay3Meter(ctx, world, buyer, client)
		const attemptsRoute = "POST /v1/payment_intents"
		initialAttempts := world.stripe.RequestCount(attemptsRoute)
		const sessionsRoute = "POST /v1/checkout/sessions"
		sessions := world.stripe.RequestCount(sessionsRoute)
		const oversizedPack = 100
		limit, err := computeledger.ComputePurchaseCheck(world.env, ctx, world.settings, computeledger.ComputeRegisteredLedgerSecrets(),
			&computeledger.ComputePurchaseRequest{NetworkId: networkId, AmountNanoUsd: oversizedPack * credit})
		if err != nil || limit == nil || limit.Allowed || len(limit.Breaches) != 1 ||
			limit.Breaches[0].Reason != computeledger.ComputeLimitNewAccountDay || limit.Breaches[0].Payer {
			t.Fatalf("the oversized pack should encounter the fresh network's daily purchase cap: %+v, %v", limit, err)
		}
		checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: oversizedPack})
		if checkout != nil {
			t.Fatal("the over-limit request opened a checkout")
		}
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalDailyLimit)
		if world.stripe.RequestCount(sessionsRoute) != sessions || world.stripe.RequestCount(attemptsRoute) != initialAttempts {
			t.Fatal("the refused checkout reached the private processor")
		}
		t.Log("the fresh account's daily limit refused checkout before the private processor")
		hold, err := world.holdInference(ctx, device, spend)
		if err != nil || hold == nil || !hold.Admitted {
			t.Fatalf("admit an ordinary synthetic metering hold: %+v, %v", hold, err)
		}
		held, err := client.Balance(ctx)
		if err != nil || held == nil || held.BalanceNanoUsd != credits*credit || held.AvailableNanoUsd != credits*credit-spend || held.HeldNanoUsd != spend {
			t.Fatalf("the hold changes available credit only: %+v, %v", held, err)
		}
		runPayMockTopupWorker(ctx, world, "above")
		requirePay3Meter(ctx, world, client, "on", 0)
		if calls := world.stripe.RequestCount(attemptsRoute); calls != initialAttempts {
			t.Fatalf("an unsettled hold sent %d processor requests, want none", calls-initialAttempts)
		}
		if result, err := computeledger.ComputeRelease(world.env, ctx, world.settings, networkId, hold.OpKey); err != nil || result != computeledger.ComputeReleaseReleased {
			t.Fatalf("release the unused hold: %s, %v", result, err)
		}
		world.settleInference(ctx, device, spend)
		world.book(ctx, networkId, 1)
		review, err := computeledger.ComputeSuspendEvaluate(world.env, ctx, world.settings, networkId)
		const lowBalance = credits*credit - spend
		if err != nil || review == nil || review.To != computemodel.ComputeAccountStateLow || review.BalanceNanoUsd != lowBalance {
			t.Fatalf("settled spend should leave the wallet low before automatic recovery: %+v, %v", review, err)
		}
		low, err := client.Balance(ctx)
		if err != nil || low == nil || low.BalanceNanoUsd != lowBalance || low.AvailableNanoUsd != lowBalance ||
			low.State != sidecar.ComputeAccountStateLow || low.HeldNanoUsd != 0 {
			t.Fatalf("read the low settled wallet before recovery: %+v, %v", low, err)
		}
		runPayMockTopupWorker(ctx, world, "charged")
		requirePay3Meter(ctx, world, client, "on", 1)
		runPayMockTopupWorker(ctx, world, "above")
		requirePay3Meter(ctx, world, client, "on", 1)
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.BalanceNanoUsd != lowBalance+pay3Block || after.AvailableNanoUsd != after.BalanceNanoUsd ||
			after.HeldNanoUsd != 0 || after.State != sidecar.ComputeAccountStateActive || after.Version <= low.Version {
			t.Fatalf("settled spend and one metered block: %+v, %v", after, err)
		}
		if world.stripe.RequestCount(attemptsRoute) != initialAttempts || world.stripe.RequestCount(sessionsRoute) != sessions {
			t.Fatal("a meter sweep attempted to charge a saved card or open another session")
		}
		world.checkCharge(initialIntent, credits*credit, 0)
		t.Log("settled spend added one metered block after setup replay")
	})
}

// The isolated worker must visit just this account once across all pages.
func runPayMockTopupWorker(ctx context.Context, world *computeLedgerStripeFixture, outcome string) {
	world.t.Helper()
	count := 0
	var cursor *operator.Id
	for {
		result, err := computeledger.ComputeAutoRenewRun(world.env, ctx, world.settings, cursor)
		if err != nil || result == nil || result.NetworkCount != result.Results[outcome] {
			world.t.Fatalf("meter worker outcome %q: %+v, %v", outcome, result, err)
		}
		count += result.NetworkCount
		if result.Cursor == nil {
			break
		}
		cursor = result.Cursor
	}
	if count != 1 {
		world.t.Fatalf("meter worker saw %d accounts for %q, want one", count, outcome)
	}
}

// Exercise retired instructions against the enrolled client without giving any
// of them a chance to open a session, save a payment method or charge a card.
func requirePay3LegacyRefused(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, credits, threshold int64) {
	t := world.t
	t.Helper()
	const attempts = "POST /v1/payment_intents"
	const sessions = "POST /v1/checkout/sessions"
	beforeSessions, beforeAttempts := world.stripe.RequestCount(sessions), world.stripe.RequestCount(attempts)
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, sidecar.ErrSidecarApiArgs) || !strings.Contains(err.Error(), "manage pay as you go on the signed-in web page") {
			t.Fatalf("want a local refusal with web guidance, got %v", err)
		}
		if world.stripe.RequestCount(sessions) != beforeSessions || world.stripe.RequestCount(attempts) != beforeAttempts {
			t.Fatal("a retired instruction reached the private processor")
		}
	}
	for _, args := range []*sidecar.ComputeCheckoutArgs{
		{Credits: credits, AutoRenew: sidecar.ComputeAutoRenewThreshold, BelowNanoUsd: threshold, TopUpPackCredits: credits},
		{Credits: credits, AutoRenew: sidecar.ComputeAutoRenewMonthly},
		{Credits: credits, BelowNanoUsd: threshold},
		{Credits: credits, TopUpPackCredits: credits},
		{Credits: credits, MonthLimitNanoUsd: pay3Cap},
	} {
		checkout, err := client.Checkout(ctx, args)
		if checkout != nil {
			t.Fatal("checkout dropped attached renewal instructions")
		}
		check(err)
	}
	setting, err := client.SetAutoRenew(ctx, &sidecar.ComputeAutoRenewChange{
		On: true, Mode: sidecar.ComputeAutoRenewThreshold, BelowNanoUsd: threshold, PackCredits: credits, MonthLimitNanoUsd: pay3Cap,
	})
	if setting != nil {
		t.Fatal("the retired renewal setter returned a setting")
	}
	check(err)
}

const (
	pay3Block = 5 * computeLedgerCredit
	pay3Cap   = 3 * pay3Block
)

// Only the synthetic network owner's signed web session may set up the
// meter. All HTTP goes to the world's local API and the loopback store.
func enablePay3Meter(ctx context.Context, world *computeLedgerStripeFixture, buyer *WorldNetwork, client *sidecar.ComputeClient) {
	t := world.t
	t.Helper()
	rail, ok := computeledger.ComputeRegisteredPaygoStripe().(*controller.ComputeServerStripe)
	if !ok || rail == nil {
		t.Fatal("the private Stripe adapter was not installed")
	}
	customer, err := rail.ComputeStripeCustomer(ctx, buyer.NetworkId, buyer.OwnerUserId)
	if err != nil || customer == "" {
		t.Fatalf("locate the owner's synthetic customer: %v", err)
	}
	world.stripe.OpenPaygo(customer, "", 0)
	token := session.NewByJwt(buyer.NetworkId, buyer.OwnerUserId, buyer.Name, false, false).Testing_Sign()
	origin := api.DefaultComputeApiMountSettings().PaygoOrigin
	if origin == "" {
		t.Fatal("missing signed-in origin")
	}
	post := func(web bool, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"on":true,"threshold_nano_usd":%d,"cap_nano_usd":%d}`, pay3Block, pay3Cap)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/compute/paygo", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		if web {
			request.Header.Set("Origin", origin)
		}
		response, err := world.apiClient().Do(request)
		if err != nil {
			t.Fatalf("private web setup: %v", err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("private web setup returned %d, want %d", response.StatusCode, want)
		}
		if web {
			var answer struct {
				CheckoutUrl string `json:"checkout_url"`
				State       string `json:"state"`
			}
			if err := json.NewDecoder(response.Body).Decode(&answer); err != nil || answer.State != "off" ||
				!strings.HasPrefix(answer.CheckoutUrl, "https://checkout.example/cs") {
				t.Fatal("setup did not return a private checkout with the meter still off")
			}
		}
	}
	const sessions = "POST /v1/checkout/sessions"
	const attempts = "POST /v1/payment_intents"
	before := world.stripe.RequestCount(sessions)
	intentCount := world.stripe.RequestCount(attempts)
	post(false, http.StatusForbidden)
	if world.stripe.RequestCount(sessions) != before || world.stripe.RequestCount(attempts) != intentCount {
		t.Fatal("the API opened a setup session without the signed-in origin")
	}
	post(true, http.StatusOK)
	if world.stripe.RequestCount(sessions) != before+1 || world.stripe.RequestCount(attempts) != intentCount {
		t.Fatal("the web mandate must open exactly one setup session without a payment")
	}
	if err := world.stripe.CompletePaygo(); err != nil {
		t.Fatal(err)
	}
	deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
	requirePay3Meter(ctx, world, client, "on", 0)
}

// Check the public device view and the independent fake processor together.
func requirePay3Meter(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, state string, blocks int) {
	t := world.t
	t.Helper()
	subscription, seats, billAt, count := world.stripe.PaygoUsage()
	row, err := client.Paygo(ctx)
	if err != nil || row == nil || row.State != state || row.ThresholdNanoUsd != pay3Block ||
		row.BlockNanoUsd != pay3Block || row.BillAtNanoUsd != world.settings.PaygoBillAtNanoUsd || row.CapNanoUsd != pay3Cap || row.PeriodBlocksNanoUsd != int64(blocks)*pay3Block ||
		subscription == "" || seats != 0 || billAt != world.settings.PaygoBillAtNanoUsd/pay3Block || count != blocks {
		t.Fatalf("meter state %+v, %v, %d units, want %s and %d units", row, err, count, state, blocks)
	}
}
