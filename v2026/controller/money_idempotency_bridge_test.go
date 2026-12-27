package controller

// The bridge from the money routes' idempotency tests
// (money_idempotency_route_db_test.go, package controller_test), which serve
// the routes through the api's real route table, to this package's private
// fixtures and seams: the simulated Gamma chain and its clock, the Stripe and
// Circle seams, the crypto, Stripe report and Google Play fakes, the sn fleet
// and claim relay environments, and the rate limiters. Test code only; it uses
// nothing a server without the routes' idempotency keys lacks, so the route
// tests also run against one, where they fail.

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Gives the test a product spec of its own until it ends (installSyntheticPro).
func MoneyIdempotencyTestInstallSyntheticPro(t testing.TB) {
	installSyntheticPro(t)
}

// Resets the per-address, per-network, gift and claim limiters, so a test's
// requests are never refused for the requests of the tests before it.
func MoneyIdempotencyTestResetLimiters() {
	giftPurchaseTestResetLimiters()
	gammaClaimTestResetLimiter()
}

// Gamma of runtime 493, simulated (gamma_sim_chain_test.go), with this
// package's settings and clock pointed at it until the test ends.
type MoneyIdempotencyTestGamma struct {
	t       testing.TB
	fixture *gammaDbFixture
}

func NewMoneyIdempotencyTestGamma(t testing.TB) *MoneyIdempotencyTestGamma {
	return &MoneyIdempotencyTestGamma{t: t, fixture: newGammaDbFixture(t)}
}

// Runs the biller once.
func (self *MoneyIdempotencyTestGamma) Run() {
	self.fixture.run()
}

// Finalizes the next block, with the spends submitted so far.
func (self *MoneyIdempotencyTestGamma) Mine() {
	self.fixture.sim.mine()
}

// Holds the first read of the Gamma clock (gammaNow) after this call until
// release, and releases it at the next read, when another request reads the
// clock: a request held there has read nothing it holds, and writes nothing,
// until it is released. entered closes when the first read is held. Restored
// when the test ends.
func (self *MoneyIdempotencyTestGamma) HoldFirstClockRead() (entered <-chan struct{}, release func()) {
	previous := gammaNow
	enteredC := make(chan struct{})
	releaseC := make(chan struct{})
	release = sync.OnceFunc(func() { close(releaseC) })
	var stateLock sync.Mutex
	reads := 0
	gammaNow = func() time.Time {
		read := func() int {
			stateLock.Lock()
			defer stateLock.Unlock()
			reads += 1
			return reads
		}()
		if read == 1 {
			close(enteredC)
			<-releaseC
		} else {
			release()
		}
		return previous()
	}
	self.t.Cleanup(func() {
		release()
		gammaNow = previous
	})
	return enteredC, release
}

// Opens the deposit of the deposit hotkey with units of gamma, owned by a
// synthetic coldkey, with no daily cap.
func (self *MoneyIdempotencyTestGamma) FundDeposit(depositHotkey string, units uint64) {
	self.fixture.sim.setDeposit(gammaTestAccount(self.t, depositHotkey), &gammaSimDeposit{
		coldkey: gammaTestAccount(self.t, gammaTestColdkey),
		balance: units,
	})
}

// Moves the Gamma clock on.
func (self *MoneyIdempotencyTestGamma) Advance(d time.Duration) {
	self.fixture.now = self.fixture.now.Add(d)
}

// How many spends were submitted since the last mined block.
func (self *MoneyIdempotencyTestGamma) Submitted() int {
	return len(self.fixture.sim.submitted)
}

// The pool loses the submitted spends, and their era runs out.
func (self *MoneyIdempotencyTestGamma) LoseSpends() {
	self.fixture.sim.drop = true
	self.fixture.sim.mine()
	self.fixture.sim.drop = false
	self.fixture.sim.advance(int(self.fixture.settings.EraPeriod) + 2)
}

// The network's paid Gamma plan terms, oldest first: when each starts, and when its
// paid time ends.
func (self *MoneyIdempotencyTestGamma) PlanTerms(networkId server.Id) (terms [][2]time.Time) {
	server.Db(self.fixture.ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			self.fixture.ctx,
			`SELECT start_time, end_time FROM subscription_renewal WHERE network_id = $1 AND market = 'gamma' ORDER BY start_time`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var startTime, endTime time.Time
				server.Raise(result.Scan(&startTime, &endTime))
				terms = append(terms, [2]time.Time{startTime, endTime.Add(-manualPaymentGracePeriod)})
			}
		})
	})
	return
}

// What the hotkey has spent at our service: the chain's GammaSpent total.
func (self *MoneyIdempotencyTestGamma) Spent(hotkey string) uint64 {
	return self.fixture.sim.spentTotal(self.fixture.settings.ServiceHotkey, gammaTestAccount(self.t, hotkey))
}

// A payer's own hotkey (never one we assigned), and its signature of a
// message.
func (self *MoneyIdempotencyTestGamma) Payer() (address string, sign func(message string) string) {
	keypair, address := gammaTestPayer(self.t)
	return address, func(message string) string {
		return gammaTestSign(self.t, keypair, message)
	}
}

// A spend of units at our service straight from the payer's deposit, in the
// next block.
func (self *MoneyIdempotencyTestGamma) DirectPayment(payer string, units uint64) {
	self.fixture.sim.directPayment(gammaTestAccount(self.t, payer), units, true)
}

// The price of a data pack sold with Gamma, in gamma units.
func (self *MoneyIdempotencyTestGamma) PackUnits(itemId string) uint64 {
	priceUsd, ok := dataPackPriceUsd(itemId, model.DataRailGamma)
	if !ok {
		self.t.Fatalf("%s is not sold with Gamma", itemId)
	}
	return uint64(model.UsdToNanoCents(priceUsd))
}

// Points this package's Stripe calls at a synthetic Stripe at url, until the
// test ends: stripe-go's api backend and the raw reads (stripeApiBaseUrl),
// with synthetic keys, the Checkout return urls, a product for each data pack
// sold by card, and a price for each tier's Pro plans, which an environment
// without stripe.yml lacks.
func MoneyIdempotencyTestUseStripe(t testing.TB, url string) {
	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	previousToken := stripeApiToken
	previousPublishableKey := stripePublishableKey
	previousCheckoutUrls := stripeCheckoutUrls
	previousSkus := stripeSkus
	previousBackend := stripe.GetBackend(stripe.APIBackend)

	stripeApiBaseUrl = url
	stripeApiTokenFunc = func() string { return "sk_test_money_idempotency" }
	stripeApiToken = func() string { return "sk_test_money_idempotency" }
	stripePublishableKey = func() string { return "pk_test_money_idempotency" }
	stripeCheckoutUrls = func() StripeCheckoutUrls {
		return StripeCheckoutUrls{
			SuccessUrl: "https://checkout.example/success?session_id={CHECKOUT_SESSION_ID}",
			CancelUrl:  "https://checkout.example/cancel",
			ReturnUrl:  "https://checkout.example/return?session_id={CHECKOUT_SESSION_ID}",
		}
	}
	skus := map[string]*Sku{}
	for _, sku := range model.Pro().DataCodeSkusOn(model.DataRailCard) {
		skus[fmt.Sprintf("prod_synthetic_%s", sku.Sku)] = &Sku{BalanceByteCountHumanReadable: fmt.Sprintf("%db", int64(sku.Data))}
	}
	stripeSkus = func() map[string]*Sku { return skus }
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               stripe.String(url),
		MaxNetworkRetries: stripe.Int64(0),
	}))
	priceKeys := []string{}
	for _, tier := range model.Pro().PriceTiers() {
		for _, plan := range []string{model.PlanMonthly, model.PlanYearly} {
			priceKey := tier.Name + "/" + plan
			if _, ok := stripeTierPriceCache.Load(priceKey); !ok {
				stripeTierPriceCache.Store(priceKey, "price_synthetic_"+plan+"_"+tier.Name)
				priceKeys = append(priceKeys, priceKey)
			}
		}
	}
	t.Cleanup(func() {
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		stripeApiToken = previousToken
		stripePublishableKey = previousPublishableKey
		stripeCheckoutUrls = previousCheckoutUrls
		stripeSkus = previousSkus
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		for _, priceKey := range priceKeys {
			stripeTierPriceCache.Delete(priceKey)
		}
	})
}

// Returns ctx whose requests make their user-wallet calls to Circle through
// do (none reaches Circle), with apiToken as the api token and Polygon as the
// configured blockchain (circleUserClientOf).
func MoneyIdempotencyTestCircleContext(ctx context.Context, apiToken string, do func(*http.Request) (*http.Response, error)) context.Context {
	client := &circleUserClient{
		core: CoreCircleApiClient{
			readHooks: paymentReadHooks{do: do},
			readToken: func() string { return apiToken },
		},
		defaultName:  "Polygon",
		defaultChain: model.MATIC.String(),
	}
	return context.WithValue(ctx, circleUserClientKey{}, client)
}

// Sells with crypto as the crypto tests do (crypto_pay_fake_test.go): USDC on
// Solana and the coins of cryptoTestConfig, without wallets, with the unique
// amounts' sub-cent suffixes picked in turn, until the test ends. The route
// tests send purchases together, so the turns are taken under a lock
// (solanaTestAmountSuffixes' own counter is for one request at a time).
func MoneyIdempotencyTestUseCrypto(t testing.TB) {
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
	solanaTestAmountSuffixes(t, 311, 312, 313, 314, 315, 316)
	pick := solanaPickAmountSuffixMicro
	var stateLock sync.Mutex
	solanaPickAmountSuffixMicro = func() int64 {
		stateLock.Lock()
		defer stateLock.Unlock()
		return pick()
	}
}

// A synthetic Stripe of the purchase reports (subscription_verify_stripe_db_test.go)
// that holds a completed, paid Pro checkout of the network, sessionId, until
// the test ends.
func MoneyIdempotencyTestPaidStripeCheckout(t testing.TB, networkId server.Id, sessionId string) {
	setProCycleTestData(t, 10*model.Tib)
	fake := newStripeVerifyDbFake(t)
	subscriptionId := "sub_" + sessionId
	invoiceId := "in_" + sessionId
	fake.setPaidSubscription(subscriptionId, invoiceId, networkId, "active", 500, nil, server.NowUtc().Add(-time.Minute))
	fake.setCompletedCheckout(sessionId, networkId, subscriptionId, invoiceId)
}

// Runs run in the fleet environment of sn_fleet_auto_db_test.go, its owner's
// payout consent and hotkey authorization given: a network the app prompts to
// claim, with a device that could fill the spot, a funded top-up key and a
// chain that says a top-up is owed. owner is the owner's
// credential, and relays counts the transfers queued.
func MoneyIdempotencyTestFleetTopUp(t *testing.T, run func(t testing.TB, ctx context.Context, owner string, relays func() int)) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		env.consent()
		env.authorize([32]byte{0xb1})
		env.device(env.f.provider, 1, 1)
		env.check(env.f.provider, &SnFleetDeviceArgs{})
		run(t, env.ctx(), "Bearer "+env.f.owner.Testing_Sign(), func() int {
			return len(env.relayRows())
		})
	})
}

// The claim relay of sn_claim_relay_db_test.go, running, with one coldkey
// under its automatic threshold, which the coldkey's network may tap to claim
// now: the network's credential, the coldkey, and how many taps the relay
// holds.
func MoneyIdempotencyTestClaimRelay(t testing.TB) (ctx context.Context, bearer string, coldkeySs58 string, requests func() int) {
	world := newClaimRelayDbWorld(t, claimRelayTestAlpha(2*snClaimRelayAutomaticTaoRao), claimRelayTestAlpha(10*snClaimRelayFloorTaoRao))
	// a pass claims the first coldkey's account, and leaves the second under
	// its threshold, for a tap
	if result := SnClaimRelayPass(world.ctx); result.State != SnClaimRelayStateRunning {
		t.Fatalf("pass: %s", result)
	}
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("relay%s", networkId.String()[:8])
	model.Testing_CreateNetwork(world.ctx, networkId, networkName, userId)
	coldkey := claimRelayTestColdkey(1)
	address, err := ss58.Encode(coldkey, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	model.SetStWallet(world.ctx, networkId, address, coldkey)
	byJwt := session.NewByJwt(networkId, userId, networkName, false, false)
	return world.ctx, "Bearer " + byJwt.Testing_Sign(), address, func() int {
		return len(model.GetSnClaimRelayRequests(world.ctx, world.cfg.DeploymentKey(), 100))
	}
}

// A synthetic Google Play (play_purchase_binding_db_test.go) that holds an
// active Pro subscription bought with purchaseToken, outside the app's
// billing flow, until the test ends. Its product id.
func MoneyIdempotencyTestPlayPurchase(t testing.TB, purchaseToken string) string {
	setProCycleTestData(t, 10*model.Tib)
	env := newPlayWebhookTestEnv(t, playSignedInBindingTestSkus)
	now := server.NowUtc()
	productId := "supporter_monthly"
	env.subscriptions[purchaseToken] = playSignedInBindingTestSubscription(productId, now.Add(-time.Minute), now.Add(30*24*time.Hour), "GPA.synthetic-"+purchaseToken)
	return productId
}

// The x402 rail of x402_v2_test.go, on until the test ends: the synthetic CDP
// facilitator, which verifies and settles every payment, and the in-memory
// grants, keyed by the settle transaction, here made safe for concurrent
// use. The v2 client payment's PAYMENT-SIGNATURE, how many settles the
// facilitator received, and how many settled payments were granted.
func MoneyIdempotencyTestX402(t *testing.T) (paymentSignature string, settles func() int, granted func() int) {
	setup := newX402V2TestSetup(t)
	payment, _ := x402V2TestClientPayment(t)
	var stateLock sync.Mutex
	locked := func(grant func(server.PgConn, context.Context, server.Id, *X402Sku, model.NanoCents, *X402SettleResponse, *x402Receipt) error) func(server.PgConn, context.Context, server.Id, *X402Sku, model.NanoCents, *X402SettleResponse, *x402Receipt) error {
		return func(connOwner server.PgConn, ctx context.Context, networkId server.Id, sku *X402Sku, revenue model.NanoCents, response *X402SettleResponse, receipt *x402Receipt) error {
			stateLock.Lock()
			defer stateLock.Unlock()
			return grant(connOwner, ctx, networkId, sku, revenue, response, receipt)
		}
	}
	previousProMonth := x402GrantProMonthFunc
	previousData := x402GrantDataFunc
	previousAdd := addPaymentReconciliationEvent
	previousAddOnce := addPaymentReconciliationEventOnce
	previousGranted := x402ReconcileTransactionGranted
	x402GrantProMonthFunc = locked(previousProMonth)
	x402GrantDataFunc = locked(previousData)
	addPaymentReconciliationEvent = func(connOwner server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) error {
		stateLock.Lock()
		defer stateLock.Unlock()
		return previousAdd(connOwner, ctx, event)
	}
	addPaymentReconciliationEventOnce = func(connOwner server.PgConn, ctx context.Context, event *model.PaymentReconciliationEvent) (bool, error) {
		stateLock.Lock()
		defer stateLock.Unlock()
		return previousAddOnce(connOwner, ctx, event)
	}
	x402ReconcileTransactionGranted = func(connOwner server.PgConn, ctx context.Context, networkId server.Id, transaction string) bool {
		stateLock.Lock()
		defer stateLock.Unlock()
		return previousGranted(connOwner, ctx, networkId, transaction)
	}
	t.Cleanup(func() {
		x402GrantProMonthFunc = previousProMonth
		x402GrantDataFunc = previousData
		addPaymentReconciliationEvent = previousAdd
		addPaymentReconciliationEventOnce = previousAddOnce
		x402ReconcileTransactionGranted = previousGranted
	})
	settles = func() int {
		return len(setup.facilitator.receivedOn("/settle"))
	}
	granted = func() int {
		stateLock.Lock()
		defer stateLock.Unlock()
		return len(setup.grants.granted)
	}
	return payment, settles, granted
}
