//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What Sam's money does on a network whose log is on his own devices (TIER-19's Pro; DESIGN-COMPUTE 14.3, D-CACL-9; the
// commands of PAY-1, PAY-2 and TIER-5). api knows none of his devices there, so `ur` asks for his own sign-in, for one
// read or one act at a time, which he allows in his browser once it shows him what the act does.

package sidecare2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The processor's own page, which nothing here opens.
const tier19CheckoutUrl = "https://checkout.stripe.com/c/pay/"

// The processor Sam buys from, and the keys the ledger hashes his codes with, for the life of the case.
func installTier19Money(t testing.TB) *computetest.FakeStripe {
	t.Helper()
	settings := computetest.DefaultFakeStoresSettings()
	// ur opens no page of another host
	settings.Stripe.CheckoutUrlBase = tier19CheckoutUrl
	markets, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{
		Settings: settings, Seed: t.Name(), Clock: sidecar.RealClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { markets.Close() })
	stripe := markets.Stripe
	routeTier19Stripe(t, stripe)
	key := func(name string) string {
		return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%-32.32s", name)))
	}
	t.Cleanup(server.Vault.PushSimpleResource("stripe.yml",
		fmt.Appendf(nil, "api:\n  token: %s\nwebhook:\n  signing_secret: %s\n", stripe.ApiKey(), stripe.WebhookSecret())))
	t.Cleanup(server.Config.PushSimpleResource("stripe.yml",
		[]byte("compute:\n  product_id: prod_integration\n  success_url: https://billing.example/complete\n  cancel_url: https://billing.example/cancel\n")))
	t.Cleanup(server.Vault.PushSimpleResource(controller.ComputeLedgerSecretsResourceName,
		fmt.Appendf(nil, "payer_hash_key: %s\npromo_hash_key: %s\n", key("payer"), key("promo"))))
	return stripe
}

// Sends what this process asks of the processor's own address to stripe, for the life of the case, and everything else
// where it went before.
func routeTier19Stripe(t testing.TB, stripe *computetest.FakeStripe) {
	t.Helper()
	api, err := url.Parse(controller.DefaultComputeStripeSettings().ApiUrl)
	if err != nil {
		t.Fatal(err)
	}
	fake, err := url.Parse(stripe.Url())
	if err != nil {
		t.Fatal(err)
	}
	local := &http.Transport{DisableKeepAlives: true}
	previous := http.DefaultTransport
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	transport := &http.Transport{Protocols: protocols}
	route := &tier19StripeRoute{processor: &computeStripeRoute{api: api, fake: fake, local: local}, other: previous}
	transport.RegisterProtocol("https", route)
	transport.RegisterProtocol("http", route)
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previous
		local.CloseIdleConnections()
	})
}

type tier19StripeRoute struct {
	processor *computeStripeRoute
	other     http.RoundTripper
}

func (self *tier19StripeRoute) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme == self.processor.api.Scheme && request.URL.Host == self.processor.api.Host {
		return self.processor.RoundTrip(request)
	}
	return self.other.RoundTrip(request)
}

// Sam redeems a code, reads what it did, and buys credits on his laptop, each with one yes of his in his browser. The
// code is on no page, and running the same redemption again credits nothing more.
func checkTier19OwnersMoney(ctx context.Context, t testing.TB, world *userVariantWorld, env *core.Env, stripe *computetest.FakeStripe) {
	t.Helper()
	const amount = 3 * computeLedgerCredit
	now := server.NowUtc()
	promo, err := computeledger.ComputeCreatePromo(env, ctx, computemodel.DefaultComputeLedgerSettings(), computeledger.ComputeRegisteredLedgerSecrets(),
		&computeledger.ComputePromoCreate{Campaign: "tier19", AmountNanoUsd: amount, RedeemMaxCount: 1, LastDay: now.AddDate(0, 0, 1),
			ForNetwork: true, CreatedBy: "test-operator", Reason: "a code for Sam's network"})
	if err != nil {
		t.Fatalf("make a promotion code: %v", err)
	}
	question := "Redeem the promotion code …" + promo.Code[len(promo.Code)-4:] + " for this network? [y/N] "
	redeemed := ""
	for range 2 {
		words := world.RunConsentedAct(ctx, t, world.Laptop, "/compute/promo/redeem", map[string]string{"code_commitment": ""}, question,
			"compute", "redeem", promo.Code)
		line := ""
		for text := range strings.SplitSeq(words, "\r\n") {
			if strings.HasPrefix(text, "redeemed ") {
				line = text
			}
		}
		if !strings.Contains(line, sidecar.ComputeMoneyText(amount)+" of promotional credit, lot ") || redeemed != "" && line != redeemed || strings.Contains(words, promo.Code) {
			t.Fatalf("ur compute redeem says %q, after %q", words, redeemed)
		}
		redeemed = line
	}
	month := now.Format("2006-01")
	statement := world.RunConsented(ctx, t, world.Laptop, "/compute/statement", map[string]string{"month": month}, "compute", "statement", "--month="+month)
	if lotId := redeemed[strings.LastIndex(redeemed, " ")+1:]; strings.Count(statement, lotId) != 1 {
		t.Fatalf("Sam's statement does not list the code's one lot %s: %q", lotId, statement)
	}
	if spend := world.RunConsented(ctx, t, world.Laptop, "/compute/spend", map[string]string{"days": "30"}, "compute", "spend"); !strings.Contains(spend, " in all") {
		t.Fatalf("ur compute spend says %q", spend)
	}

	// credits go on sale once something of his can spend them (Q-BAL-13)
	computeledger.RegisterComputeSpendableService("tier-19-"+world.Network.NetworkId.String(), computeLedgerStripeBuyer{networkId: sidecar.Id(world.Network.NetworkId)})
	opened := stripe.RequestCount(userTierCheckoutRoute)
	bought := world.RunConsentedAct(ctx, t, world.Laptop, "/compute/checkout", map[string]string{"credits": "10"}, "", "compute", "buy", "10")
	if !strings.Contains(bought, "checkout   "+tier19CheckoutUrl) {
		t.Fatalf("ur compute buy 10 says %q", bought)
	}
	if count := stripe.RequestCount(userTierCheckoutRoute) - opened; count != 1 {
		t.Errorf("one purchase opened %d checkouts", count)
	}
}
