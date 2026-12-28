//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The real compute Checkout, signed Stripe webhook and refund routes, with
// FakeStores answering all Stripe API requests on a private loopback port.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
)

// A child test process owns the default transport's scheme registrations.
// Every service and store fake still runs inside that process on an OS port.
const computeLedgerStripeChildEnv = "SIDECAR_E2E_LEDGER_STRIPE_CHILD_PID"

var errComputeLedgerStripeUnrouted = errors.New("compute Stripe fixture refused an unconfigured outbound origin")

// Routes the production adapter's default API endpoint into the Stripe fake.
// Every other outbound request using this transport is refused.
type computeLedgerStripeRoute struct {
	api           *url.URL
	fake          *url.URL
	local         *http.Transport
	beforeForward atomic.Pointer[func(*http.Request) error]
}

func (self *computeLedgerStripeRoute) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != self.api.Scheme || request.URL.Host != self.api.Host {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, errComputeLedgerStripeUnrouted
	}
	if hook := self.beforeForward.Load(); hook != nil {
		if err := (*hook)(request); err != nil {
			if request.Body != nil {
				request.Body.Close()
			}
			return nil, err
		}
	}
	forward := request.Clone(request.Context())
	forward.URL.Scheme = self.fake.Scheme
	forward.URL.Host = self.fake.Host
	forward.Host = self.fake.Host
	response, err := self.local.RoundTrip(forward)
	if err != nil {
		return nil, err
	}
	if http.StatusMultipleChoices <= response.StatusCode && response.StatusCode < http.StatusBadRequest {
		response.Body.Close()
		return nil, fmt.Errorf("%w: the Stripe fake redirected", errComputeLedgerStripeUnrouted)
	}
	response.Request = request
	return response, nil
}

// The synthetic service that can spend the one buyer's credit. Q-BAL-13
// still gates the checkout through the production service registry.
type computeLedgerStripeBuyer struct{ networkId sidecar.Id }

func (self computeLedgerStripeBuyer) Spendable(_ operator.Env, _ context.Context, networkId operator.Id) (bool, error) {
	return self.networkId == networkId, nil
}

// The buyer is sold the Compute plans too. See controller.ComputePlanService.
func (self computeLedgerStripeBuyer) RunsWithPlan(env operator.Env, ctx context.Context, networkId operator.Id, _ computeledger.ComputeSalesUse) (bool, error) {
	return self.Spendable(env, ctx, networkId)
}

// Installs only test-generated resources for the production Stripe adapter.
func (self *computeLedgerWorld) installStripe(stripe *computetest.FakeStripe) {
	self.closes = append(self.closes,
		// a money route answers no keyed request without the server's pepper
		server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-e2e-idempotency-pepper\n")),
		server.Vault.PushSimpleResource("stripe.yml", fmt.Appendf(nil, "api:\n  token: %s\nwebhook:\n  signing_secret: %s\n", stripe.ApiKey(), stripe.WebhookSecret())),
		server.Config.PushSimpleResource("stripe.yml", []byte(`compute:
  product_id: prod_integration
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
  paygo:
    test_only: true
    success_url: https://billing.example/app/account/compute?checkout=complete
    cancel_url: https://billing.example/app/account/compute?checkout=cancel
    price_id: price_test_compute_block
    team_price_id: price_test_team_compute_block
    meter_id: mtr_test_compute_blocks
    event_name: compute_blocks
`)),
	)
	stripe.Events().SetEndpoint(self.apiOrigin()+"/pay/stripe", self.apiClient())
}

// Replays the real signed event twice through the public payment webhook route.
func deliverComputeStripeEvent(t testing.TB, ctx context.Context, stripe *computetest.FakeStripe, kind string) {
	t.Helper()
	push := stripe.Events().Last(kind)
	if push == nil {
		t.Fatalf("the Stripe fake did not emit %s", kind)
	}
	for range 2 {
		if status, err := stripe.Events().Deliver(ctx, push.Id); err != nil || status != http.StatusOK {
			t.Fatalf("deliver %s: status %d, %v", kind, status, err)
		}
	}
}

// Runs the local market, its loopback transport and the compute world in a
// private child so the transport and spendable service registry stay isolated.
func runComputeLedgerStripeTest(t *testing.T, prepareLogs func(), run func(context.Context, *computeLedgerStripeFixture)) {
	t.Helper()
	runComputeLedgerStripeTestWithWorld(t, prepareLogs, newComputeLedgerWorld, run)
}

// Returns the successful child output to callers that need a scenario receipt.
func runComputeLedgerStripeTestWithWorld(t *testing.T, prepareLogs func(), newWorld func(testing.TB) *computeLedgerWorld, run func(context.Context, *computeLedgerStripeFixture)) (childOutput []byte, ranChild bool) {
	t.Helper()
	return runComputeLedgerStripeWithClock(t, prepareLogs, newWorld, sidecar.RealClock{}, run)
}

// Logs the receipt of the close that ran in the fixture's child.
func reportCaseCloseChild(t *testing.T, childOutput []byte) {
	t.Helper()
	for line := range strings.Lines(string(childOutput)) {
		if strings.HasPrefix(line, sidecartest.CaseReceiptMarker+" ") {
			t.Log(strings.TrimSpace(line))
		}
	}
}

// An invoice must bracket its ledger entries. A controllable processor clock
// lets the invoice test close a period without sleeping or changing JWT time.
func runComputeLedgerStripeWithClock(t *testing.T, prepareLogs func(), newWorld func(testing.TB) *computeLedgerWorld, clock sidecar.Clock, run func(context.Context, *computeLedgerStripeFixture)) (childOutput []byte, ranChild bool) {
	t.Helper()
	return runComputeLedgerStripeWithStores(t, prepareLogs, newWorld, clock, computetest.DefaultFakeStoresSettings(), run)
}

// A case whose stock ur opens Checkout names Stripe's own Checkout page in the
// stores' settings, the only page the released client accepts. Nothing dials it.
func runComputeLedgerStripeWithStores(t *testing.T, prepareLogs func(), newWorld func(testing.TB) *computeLedgerWorld, clock sidecar.Clock, stripeSettings *computetest.FakeStoresSettings, run func(context.Context, *computeLedgerStripeFixture)) (childOutput []byte, ranChild bool) {
	t.Helper()
	if os.Getenv(computeLedgerStripeChildEnv) != strconv.Itoa(os.Getppid()) {
		timeout := defaultE2eHostsSettings().CaseTimeout
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.timeout="+timeout.String())
		command.SysProcAttr = daemonSession()
		command.Env = append(os.Environ(), computeLedgerStripeChildEnv+"="+strconv.Itoa(os.Getpid()))
		if prepareLogs != nil {
			command.Env = append(command.Env, "BY_LOG_LOGTOSTDERR=false", "BY_LOG_STDERRTHRESHOLD=FATAL")
		}
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated Stripe test: %v\n%s", err, output)
		}
		reportCaseCloseChild(t, output)
		return output, true
	}
	if prepareLogs != nil {
		prepareLogs()
	}
	markets, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{
		Settings: stripeSettings, Seed: t.Name(), Clock: clock, SignatureClock: sidecar.RealClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer markets.Close()
	stripe := markets.Stripe
	fakeOrigin, err := url.Parse(stripe.Url())
	if err != nil {
		t.Fatal(err)
	}
	fakeAddress, err := netip.ParseAddrPort(fakeOrigin.Host)
	if err != nil || !fakeAddress.Addr().IsLoopback() || fakeOrigin.Scheme != "http" {
		t.Fatalf("the Stripe fixture did not supply an HTTP loopback origin: %v", err)
	}
	apiOrigin, err := url.Parse(controller.DefaultComputeStripeSettings().ApiUrl)
	if err != nil {
		t.Fatal(err)
	}
	checkoutOrigin, err := url.Parse(stripeSettings.Stripe.CheckoutUrlBase)
	if err != nil {
		t.Fatal(err)
	}
	local := &http.Transport{DisableKeepAlives: true}
	defer local.CloseIdleConnections()
	route := &computeLedgerStripeRoute{api: apiOrigin, fake: fakeOrigin, local: local}
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	transport := &http.Transport{Protocols: protocols}
	transport.RegisterProtocol("https", route)
	transport.RegisterProtocol("http", route)
	http.DefaultTransport = transport
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://unconfigured.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.RoundTrip(request); !errors.Is(err, errComputeLedgerStripeUnrouted) {
		t.Fatalf("the default transport did not refuse an unconfigured origin: %v", err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newWorld(t)
		defer world.Close()
		world.installLedgerKeys()
		world.installStripe(stripe)
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		run(ctx, &computeLedgerStripeFixture{
			computeLedgerWorld: world, markets: markets, stripe: stripe, route: route,
			checkoutUrlBase: stripeSettings.Stripe.CheckoutUrlBase, checkoutHost: checkoutOrigin.Host,
		})
		if requests := stripe.NotBuiltRequests(); len(requests) != 0 {
			t.Fatalf("Stripe calls missing from FakeStores: %v", requests)
		}
	})
	return nil, false
}

// The real compute world with Stripe's hermetic external dependencies.
type computeLedgerStripeFixture struct {
	*computeLedgerWorld
	markets         *computetest.FakeStores
	stripe          *computetest.FakeStripe
	route           *computeLedgerStripeRoute
	checkoutUrlBase string
	checkoutHost    string
}

// Enrolls a buyer with a Checkout allowlist scoped to the synthetic store.
func (self *computeLedgerStripeFixture) buyer(ctx context.Context, name string) *WorldNetwork {
	return self.addNetwork(ctx, name, 1, self.configureStripeBuyer)
}

func (self *computeLedgerStripeFixture) configureStripeBuyer(_ string, settings *sidecar.SidecarSettings) {
	settings.Compute.CheckoutHosts = []string{self.checkoutHost}
}

// Checks out one pack and delivers the signed Stripe events, repeating every
// delivery. The fake processor must record exactly one captured payment.
func (self *computeLedgerStripeFixture) purchase(ctx context.Context, buyer *sidecar.ComputeClient, pack *sidecar.ComputeCheckoutArgs) (string, *sidecar.ComputeLotRow) {
	self.t.Helper()
	return self.purchaseOwing(ctx, buyer, pack, 0)
}

// A purchase by a network that owes owedNanoUsd, which its new lot pays first.
func (self *computeLedgerStripeFixture) purchaseOwing(ctx context.Context, buyer *sidecar.ComputeClient, pack *sidecar.ComputeCheckoutArgs, owedNanoUsd int64) (string, *sidecar.ComputeLotRow) {
	self.t.Helper()
	return self.purchaseThroughOwing(ctx, buyer, pack.Credits, owedNanoUsd, func() (string, error) {
		return self.pay(ctx, buyer, pack, "integration-card")
	})
}

// Runs pay, which buys credits by card on any front door, and reads the lot it
// credited as buyer.
func (self *computeLedgerStripeFixture) purchaseThrough(ctx context.Context, buyer *sidecar.ComputeClient, credits int64, pay func() (string, error)) (string, *sidecar.ComputeLotRow) {
	self.t.Helper()
	return self.purchaseThroughOwing(ctx, buyer, credits, 0, pay)
}

// Checks as well that the credited lot has paid exactly the owedNanoUsd that
// its network had run below zero.
func (self *computeLedgerStripeFixture) purchaseThroughOwing(ctx context.Context, buyer *sidecar.ComputeClient, credits int64, owedNanoUsd int64, pay func() (string, error)) (string, *sidecar.ComputeLotRow) {
	self.t.Helper()
	const captureRoute = "POST /v1/payment_intents/{id}/capture"
	before := self.stripe.RequestCount(captureRoute)
	intentId, err := pay()
	if err != nil {
		self.t.Fatalf("create Stripe checkout: %v", err)
	}
	if captures := self.stripe.RequestCount(captureRoute) - before; captures != 1 {
		self.t.Fatalf("payment was captured %d times, want 1", captures)
	}
	paidAt := self.clock.Now()
	statement, err := buyer.Statement(ctx, paidAt.UTC().Format("2006-01"))
	if err != nil {
		self.t.Fatalf("purchase statement: %v", err)
	}
	var purchased *sidecar.ComputeLotRow
	for _, lot := range statement.Lots {
		if lot.CreateTime.Equal(paidAt) && lot.Market == sidecar.ComputeMarketStripe {
			if purchased != nil {
				self.t.Fatal("the statement lists multiple lots for one checkout")
			}
			purchased = lot
		}
	}
	if purchased == nil || purchased.AmountNanoUsd != credits*computeLedgerCredit || purchased.RemainingNanoUsd != purchased.AmountNanoUsd-owedNanoUsd {
		self.t.Fatalf("purchase statement: %+v with the lot %+v, want the newly credited pack less %d owed", statement, purchased, owedNanoUsd)
	}
	return intentId, purchased
}

// Runs one buyer's checkout and replays that checkout's signed Stripe events. The object ids distinguish events
// even when multiple buyers are completing checkouts and issuing refunds on the same fake processor.
func (self *computeLedgerStripeFixture) pay(ctx context.Context, buyer *sidecar.ComputeClient, pack *sidecar.ComputeCheckoutArgs, cardLabel string) (string, error) {
	checkout, err := buyer.Checkout(ctx, pack)
	if err != nil {
		return "", err
	}
	if !checkout.ExpireTime.After(self.clock.Now()) {
		return "", errors.New("checkout returned an expired session")
	}
	return self.payCheckoutUrl(ctx, checkout.Url, cardLabel)
}

// Pays the session a Checkout url opens, as its browser page does, and
// delivers its signed events.
func (self *computeLedgerStripeFixture) payCheckoutUrl(ctx context.Context, checkoutUrl, cardLabel string) (string, error) {
	return payComputeStripeCheckout(ctx, self.stripe, self.checkoutUrlBase, checkoutUrl, cardLabel)
}

// Pays the session checkoutUrl opens on stripe, whose page's address starts with checkoutUrlBase, and delivers its
// signed events.
func payComputeStripeCheckout(ctx context.Context, stripe *computetest.FakeStripe, checkoutUrlBase, checkoutUrl, cardLabel string) (string, error) {
	sessionId, ok := strings.CutPrefix(checkoutUrl, checkoutUrlBase)
	if !ok || sessionId == "" {
		return "", errors.New("checkout returned no session in the synthetic store")
	}
	intentId, err := stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: cardLabel})
	if err != nil {
		return "", err
	}
	for _, event := range []struct{ kind, objectId string }{
		{"payment_intent.amount_capturable_updated", intentId}, {"payment_intent.succeeded", intentId}, {"checkout.session.completed", sessionId},
	} {
		if err := deliverComputeStripeObject(ctx, stripe, event.kind, event.objectId); err != nil {
			return "", err
		}
	}
	return intentId, nil
}

func (self *computeLedgerStripeFixture) deliverStripeObject(ctx context.Context, kind, objectId string) error {
	return deliverComputeStripeObject(ctx, self.stripe, kind, objectId)
}

// Delivers stripe's one event of kind about objectId, twice as the processor may.
func deliverComputeStripeObject(ctx context.Context, stripe *computetest.FakeStripe, kind, objectId string) error {
	eventId := ""
	for _, event := range stripe.Events().All() {
		if event.Type != kind {
			continue
		}
		var body struct {
			Data struct{ Object struct{ Id string } }
		}
		if err := json.Unmarshal(event.Body, &body); err != nil {
			return fmt.Errorf("read the Stripe %s event: %w", kind, err)
		}
		if body.Data.Object.Id != objectId {
			continue
		}
		if eventId != "" {
			return fmt.Errorf("the Stripe fake emitted multiple %s events for one object", kind)
		}
		eventId = event.Id
	}
	if eventId == "" {
		return fmt.Errorf("the Stripe fake did not emit %s for the requested object", kind)
	}
	for range 2 {
		if status, err := stripe.Events().Deliver(ctx, eventId); err != nil || status != http.StatusOK {
			return fmt.Errorf("deliver Stripe %s: HTTP %d, %v", kind, status, err)
		}
	}
	return nil
}

// Checks the amounts that actually moved at the payment processor.
func (self *computeLedgerStripeFixture) checkCharge(intentId string, captured int64, refunded int64) {
	self.t.Helper()
	intent := self.stripe.PaymentIntent(intentId)
	charge, _ := intent["latest_charge"].(map[string]any)
	capturedCents := captured / (computeLedgerCredit / 100)
	refundedCents := refunded / (computeLedgerCredit / 100)
	if charge["amount_captured"] != capturedCents || charge["amount_refunded"] != refundedCents {
		self.t.Fatalf("Stripe captured %v and refunded %v cents, want %d and %d", charge["amount_captured"], charge["amount_refunded"], capturedCents, refundedCents)
	}
}

// Signed capture and completion events credit the buyer once. A refund returns
// just the unspent amount after replaying the request and refund webhook.
func TestComputePurchaseCreditsOnce(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "stripe-buyer")
		other := world.addNetwork(ctx, "stripe-other", 1, nil)
		buyerClient := world.client(buyer.Owner())
		otherClient := world.client(other.Owner())
		networkId := sidecar.Id(buyer.NetworkId)
		pack := &sidecar.ComputeCheckoutArgs{Credits: 25}
		_, err := buyerClient.Checkout(ctx, pack)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalSalesClosed)
		if got := world.stripe.RequestCount("POST /v1/checkout/sessions"); got != 0 {
			t.Fatalf("closed sales created %d checkout sessions", got)
		}
		computeledger.RegisterComputeSpendableService("integration-stripe", computeLedgerStripeBuyer{networkId: networkId})
		intentId, purchased := world.purchase(ctx, buyerClient, pack)
		amount := pack.Credits * computeLedgerCredit
		balance, err := buyerClient.Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != amount || balance.AvailableNanoUsd != amount || balance.Version != 1 {
			t.Fatalf("buyer's balance: %+v, %v", balance, err)
		}
		foreign, err := otherClient.Balance(ctx)
		if err != nil || foreign.BalanceNanoUsd != 0 || foreign.Version != 0 {
			t.Fatalf("nonbuyer's balance: %+v, %v", foreign, err)
		}
		lotId := purchased.LotId
		spent := 3 * computeLedgerCredit
		world.settleInference(ctx, buyer.Owner(), spent)
		world.book(ctx, networkId, 1)
		_, err = otherClient.Refund(ctx, lotId)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)
		for range 2 {
			refund, err := buyerClient.Refund(ctx, lotId)
			if err != nil || refund.LotId != lotId || refund.RefundedNanoUsd != amount-spent {
				t.Fatalf("refund unspent credit: %+v, %v", refund, err)
			}
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
		if got := world.stripe.RequestCount("POST /v1/refunds"); got != 1 {
			t.Fatalf("the store issued %d refunds, want 1", got)
		}
		world.checkCharge(intentId, amount, amount-spent)
		balance, err = buyerClient.Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != 0 || balance.AvailableNanoUsd != 0 || balance.HeldNanoUsd != 0 {
			t.Fatalf("balance after refund: %+v, %v", balance, err)
		}
	})
}

// Two unspent lots sit on either side of the exact self-serve deadline. The
// eligible lot refunds and the expired lot stays on the device's balance.
func TestComputeRefundRules(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "stripe-refund-window")
		client := world.client(buyer.Owner())
		computeledger.RegisterComputeSpendableService("integration-stripe", computeLedgerStripeBuyer{networkId: sidecar.Id(buyer.NetworkId)})
		pack := &sidecar.ComputeCheckoutArgs{Credits: 10}
		amount := pack.Credits * computeLedgerCredit
		expiredIntentId, expired := world.purchase(ctx, client, pack)
		world.clock.Advance(time.Millisecond)
		eligibleIntentId, eligible := world.purchase(ctx, client, pack)
		if eligible.CreateTime.Sub(expired.CreateTime) != time.Millisecond || expired.LotId == eligible.LotId {
			t.Fatalf("the two purchases did not create distinct lots one millisecond apart")
		}
		world.clock.AdvanceTo(expired.CreateTime.Add(world.settings.RefundWindow))

		_, err := client.Refund(ctx, expired.LotId)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)
		const refundsRoute = "POST /v1/refunds"
		if got := world.stripe.RequestCount(refundsRoute); got != 0 {
			t.Fatalf("refusal at the deadline sent %d Stripe refunds", got)
		}
		before, err := client.Balance(ctx)
		if err != nil || before.AvailableNanoUsd != 2*amount {
			t.Fatalf("balance after the deadline refusal: %+v, %v", before, err)
		}
		refund, err := client.Refund(ctx, eligible.LotId)
		if err != nil || refund.LotId != eligible.LotId || refund.RefundedNanoUsd != amount {
			t.Fatalf("refund one millisecond before expiry: %+v, %v", refund, err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
		if got := world.stripe.RequestCount(refundsRoute); got != 1 {
			t.Fatalf("one eligible lot returned %d Stripe refunds", got)
		}
		world.checkCharge(expiredIntentId, amount, 0)
		world.checkCharge(eligibleIntentId, amount, amount)
		after, err := client.Balance(ctx)
		if err != nil || after.BalanceNanoUsd != amount || after.AvailableNanoUsd != amount || after.Version != before.Version+1 {
			t.Fatalf("balance after refunding the eligible lot: %+v, %v", after, err)
		}
	})
}
