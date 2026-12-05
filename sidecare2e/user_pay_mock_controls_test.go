//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server/controller"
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
		intent, purchased := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{PackCredits: credits})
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

// TestE2eUserPay3MockTopup checks that only settled spend triggers a saved-card top-up.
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
		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{
			PackCredits: credits, AutoRenew: sidecar.ComputeAutoRenewThreshold, BelowNanoUsd: threshold, TopUpPackCredits: credits,
		})
		setting, err := client.AutoRenew(ctx)
		if err != nil || setting == nil || setting.Threshold == nil || !setting.Threshold.On ||
			setting.Threshold.BelowNanoUsd != threshold || setting.Threshold.PackCredits != credits {
			t.Fatalf("the buyer's saved threshold settings: %+v, %v", setting, err)
		}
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
		checkout, err := client.Checkout(ctx, &sidecar.ComputeCheckoutArgs{PackCredits: oversizedPack})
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
		const successKind = "payment_intent.succeeded"
		const expectedCents = credits * credit / (computeLedgerCredit / 100)
		previousEvents := map[string]bool{}
		for _, event := range world.stripe.Events().All() {
			previousEvents[event.Id] = true
		}
		runPayMockTopupWorker(ctx, world, "charged")
		topUpIntent := ""
		for _, event := range world.stripe.Events().All() {
			if event.Type != successKind || previousEvents[event.Id] {
				continue
			}
			var success struct {
				Data struct {
					Object struct {
						ID             string
						AmountReceived int64 `json:"amount_received"`
					}
				}
			}
			if err := json.Unmarshal(event.Body, &success); err != nil {
				t.Fatalf("decode the new mock Stripe success: %v", err)
			}
			intent := success.Data.Object
			if topUpIntent != "" || intent.ID == "" || intent.ID == initialIntent || intent.AmountReceived != expectedCents {
				t.Fatalf("expected one distinct %d-cent top-up intent, got %+v", expectedCents, intent)
			}
			topUpIntent = intent.ID
		}
		if topUpIntent == "" {
			t.Fatal("the mock processor did not emit a new top-up success")
		}
		if err := world.deliverStripeObject(ctx, successKind, topUpIntent); err != nil {
			t.Fatalf("replay the exact top-up success: %v", err)
		}
		world.checkCharge(topUpIntent, credits*credit, 0)
		runPayMockTopupWorker(ctx, world, "above")
		after, err := client.Balance(ctx)
		if err != nil || after == nil || after.BalanceNanoUsd != lowBalance+credits*credit || after.AvailableNanoUsd != after.BalanceNanoUsd ||
			after.HeldNanoUsd != 0 || after.State != sidecar.ComputeAccountStateActive || after.Version <= low.Version {
			t.Fatalf("settled spend and one automatic credit pack: %+v, %v", after, err)
		}
		setting, err = client.AutoRenew(ctx)
		if err != nil || setting == nil || setting.Threshold == nil || setting.Threshold.TopUpsToday != 1 ||
			setting.Threshold.MonthNanoUsd != credits*credit || world.stripe.RequestCount(attemptsRoute) != initialAttempts+1 {
			t.Fatalf("the private processor and ledger recorded one automatic top-up: %+v, %v", setting, err)
		}
		t.Log("the low wallet returned to active after one private top-up across worker and webhook replay")
	})
}

func runPayMockTopupWorker(ctx context.Context, world *computeLedgerStripeFixture, outcome string) {
	world.t.Helper()
	count := 0
	var cursor *operator.Id
	for {
		result, err := computeledger.ComputeAutoRenewRun(world.env, ctx, world.settings, cursor)
		if err != nil || result == nil || result.NetworkCount != result.Results[outcome] {
			world.t.Fatalf("threshold worker outcome %q: %+v, %v", outcome, result, err)
		}
		count += result.NetworkCount
		if result.Cursor == nil {
			break
		}
		cursor = result.Cursor
	}
	if count != 1 {
		world.t.Fatalf("threshold worker saw %d accounts for %q, want one", count, outcome)
	}
}
