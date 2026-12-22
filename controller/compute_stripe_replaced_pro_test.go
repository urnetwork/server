//go:build sidecar_pending

package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A yearly Pro a tier replaces is credited for its unused months, so its window ends as the tier's Pro opens and the
// tier's end leaves no Pro behind (§48.6, TIER-8). It is so whether the payer moves the subscription in place or
// another member's Checkout cancels it, and whichever of the Checkout's two events comes first. Pro its payer cancelled
// before, with nothing credited, keeps the year paid for.
func TestComputeTierEndsTheProItReplaced(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, _ := newTestComputeRenew(tb)
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		card := &computetest.FakeStripeCard{Label: "replaced pro", Behavior: computetest.FakeStripeCardSucceeds}
		product, _ := sidecar.ComputeStoreProductOfTier(nil, sidecar.ComputeTierMini)
		for _, test := range []struct {
			name string
			// another member of the network buys the tier, through Checkout
			other bool
			// the Checkout's events reversed: the invoice's before the session's
			invoiceFirst bool
			// the payer cancelled Pro before the tier
			cancelled bool
			// Pro after the tier's end
			wantPro bool
		}{
			{name: "moved in place"},
			{name: "replaced at checkout", other: true},
			{name: "replaced at checkout, the invoice first", other: true, invoiceFirst: true},
			{name: "cancelled by its payer", cancelled: true, wantPro: true},
		} {
			clock := sidecartest.NewFakeClock(now.AddDate(0, -5, 0))
			stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: test.name, Clock: clock})
			if err != nil {
				tb.Fatal(err)
			}
			defer stores.Close()
			rail := stores.Stripe
			instance.settings.ApiUrl = rail.Url()
			instance.deps.ApiKey = func() (string, error) { return rail.ApiKey(), nil }
			networkId, payerId, otherId := server.NewId(), server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "replaced-"+networkId.String()[24:], payerId)
			customer, err := instance.ComputeStripeCustomer(ctx, networkId, payerId)
			if err != nil {
				tb.Fatal(err)
			}
			proId, proInvoiceId, err := rail.AddYearlySubscription(customer, "prod_pro", 4000, map[string]string{
				stripeMetadataNetworkId: networkId.String(), stripeMetadataProPayer: payerId.String(),
			}, card, time.Time{})
			if err != nil {
				tb.Fatal(err)
			}
			proStart := clock.Now()
			proEnd := proStart.AddDate(1, 0, 0)
			server.Tx(ctx, func(tx server.PgTx) {
				credited, err := stripeCreditInvoicePaidInTx(tx, ctx, &stripeInvoiceCredit{
					networkId: networkId, subscriptionId: proId, startTime: proStart, paidEndTime: proEnd, endTime: proEnd.Add(24 * time.Hour),
				}, &StripeEventInvoiceObject{Id: proInvoiceId}, model.UsdToNanoCents(40))
				if err != nil || !credited {
					tb.Fatalf("%s: the Pro year: %t %v", test.name, credited, err)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			clock.AdvanceTo(now)
			if test.cancelled {
				request, err := http.NewRequestWithContext(ctx, http.MethodDelete, rail.Url()+"/v1/subscriptions/"+proId, nil)
				if err != nil {
					tb.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+rail.ApiKey())
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					tb.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusOK {
					tb.Fatalf("%s: the payer's cancel: HTTP %d", test.name, response.StatusCode)
				}
			}
			request := &sidecarcontroller.ComputeStripeTierRequest{
				NetworkId: networkId, MemberId: payerId, Tier: product.Tier, ProductId: product.ProductId, PriceNanoUsd: product.PriceNanoUsd,
			}
			if test.other {
				request.MemberId = otherId
			}
			answer, err := instance.TierCheckout(ctx, request)
			if err != nil || answer.Changed == (test.other || test.cancelled) {
				tb.Fatalf("%s: the tier's checkout: %+v %v", test.name, answer, err)
			}
			kinds := []string{"invoice.paid"}
			if !answer.Changed {
				if _, err := rail.CompleteCheckout(answer.Session.SessionId, card); err != nil {
					tb.Fatal(err)
				}
				kinds = []string{"checkout.session.completed", "invoice.paid"}
				if test.invoiceFirst {
					kinds = []string{"invoice.paid", "checkout.session.completed"}
				}
			}
			open := func(market model.SubscriptionMarket) (transactionIds []string) {
				for _, renewal := range model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter) {
					if renewal.Market == market {
						transactionIds = append(transactionIds, renewal.TransactionId)
					}
				}
				return transactionIds
			}
			// each event twice, as Stripe may deliver it, and Pro held after every one
			for _, kind := range append(kinds, kinds...) {
				event := &StripeWebhookArgs{}
				if err := json.Unmarshal(rail.Events().Last(kind).Body, event); err != nil {
					tb.Fatal(err)
				}
				if handled, _, err := instance.Webhook(ctx, event); err != nil || !handled {
					tb.Fatalf("%s: %s: %t %v", test.name, kind, handled, err)
				}
				if !model.IsProNetworkFresh(ctx, networkId) {
					tb.Fatalf("%s: a gap in Pro after %s", test.name, kind)
				}
			}
			tierInvoices := open(model.SubscriptionMarketComputeTier)
			if len(tierInvoices) != 1 {
				tb.Fatalf("%s: the tier's Pro periods %v", test.name, tierInvoices)
			}
			if kept := open(model.SubscriptionMarketStripe); (len(kept) == 1) != test.wantPro {
				tb.Fatalf("%s: the replaced Pro's open windows %v", test.name, kept)
			}
			if _, err := ComputeTierEndPro(ctx, tierInvoices...); err != nil {
				tb.Fatal(err)
			}
			if pro := model.IsProNetworkFresh(ctx, networkId); pro != test.wantPro {
				tb.Fatalf("%s: Pro after the tier's end is %t", test.name, pro)
			}
		}
	})
}
