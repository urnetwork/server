//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

const worldBlockCompute = "compute"

// The compute-only additions to the services and stores the base World owns.
type computeWorld struct {
	*World
	clock    *sidecartest.FakeClock
	env      *core.Env
	settings *computemodel.ComputeLedgerSettings
	origin   string
}

// Starts the broker through RunHost and wires the production API mounts to the
// same database and authorization log. T3's API fixture installs its own
// authorization consumers, so also install the API process's projection part
// to publish the cache that the compute API mounts consult.
func newComputeWorld(t testing.TB) *computeWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
	settings.SidecarYamlLines = []string{
		"  compute: {enabled: true, percent: 100}",
		fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features),
	}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.Sidecar = sidecart3.DefaultT3SidecarSettings()
	settings.T3.Sidecar.ServiceNames = append(settings.T3.Sidecar.ServiceNames, worldBlockCompute)
	world := NewWorld(t, settings)
	ready := false
	defer func() {
		if !ready {
			world.Close()
		}
	}()
	clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))
	apiHost := sidecarhost.NewServiceHost(world.t3.Context(), &sidecarhost.ServiceHostOptions{
		Postgres:      true,
		Blobs:         world.clusters(),
		Clock:         clock,
		ServiceTokens: world.t3.ServiceTokens(),
	})
	// the case's own stand-in says whether a network can spend credit, since this clock stands still (computeLedgerRedis.Get)
	apiHost.Redis = &computeLedgerRedis{Redis: apiHost.Redis, clock: clock}
	env, err := core.NewProcessEnv("api", apiHost)
	if err != nil {
		t.Fatal(err)
	}
	previousEnv := operator.GlobalEnv()
	operator.SetGlobalEnv(env)
	world.closes = append(world.closes, func() { operator.SetGlobalEnv(previousEnv) })

	// The projection and its signed log must use wall time like T3's clients.
	projectionHost := *apiHost
	projectionHost.Clock = sidecar.RealClock{}
	parts := controller.ApiRoutesInstallParts(&projectionHost, &controller.ApiRoutesInstallDeps{
		Clusters: func(context.Context) (sidecar.BlobStore, func(), error) {
			return world.clusters(), func() {}, nil
		},
	})
	for _, part := range parts {
		if part.Name == controller.InstallPartApiAuthorization {
			world.closes = append(world.closes, part.Install(world.t3.Context()))
			break
		}
	}
	if controller.ApiAuthorizationCache() == nil {
		t.Fatal("the API process did not install its authorization cache")
	}

	self := &computeWorld{World: world, clock: clock, env: env, settings: computemodel.DefaultComputeLedgerSettings()}
	apiOrigin := world.t3.Api().ServiceOrigin(worldBlockCompute)
	parsed, err := url.Parse(apiOrigin)
	if err != nil {
		t.Fatal(err)
	}
	port := 443
	if text := parsed.Port(); text != "" {
		port, err = strconv.Atoi(text)
		if err != nil {
			t.Fatal(err)
		}
	}
	hosts := &sidecar.SidecarHostList{Hosts: []sidecar.SidecarHostListEntry{{
		Host:        parsed.Hostname(),
		Tcp:         port,
		Service:     sidecar.SidecarHostServiceCompute,
		Requirement: sidecar.SidecarHostWithCompute,
	}}}
	self.origin = hosts.ComputeUrl()
	if self.origin != apiOrigin {
		t.Fatalf("compute host list points to %q, want %q", self.origin, apiOrigin)
	}
	block := &worldBlock{world: world, name: worldBlockCompute, service: worldBlockCompute, run: self.runCompute}
	world.blocks = append(world.blocks, block)
	if err := block.start(); err != nil {
		t.Fatalf("start compute: %v", err)
	}
	if err := world.awaitStartStatus(block); err != nil {
		t.Fatal(err)
	}
	ready = true
	return self
}

// Starts each broker run on the same stores with a fresh authorization cache.
func (self *computeWorld) runCompute(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	cache, closeCache, err := self.t3.AddGate(worldBlockCompute)
	if err != nil {
		return err
	}
	defer closeCache()
	return computehost.RunHost(ctx, worldComputeHostSettings(), worldComputeAdmissions(&computehost.HostDeps{
		AuthState: computeservice.NewComputeAuthState(cache, self.revocations(), sidecar.RealClock{}),
		Clusters:  self.clusters(),
		Env:       self.env,
		SecretFile: func(name string) ([]byte, error) {
			return nil, fmt.Errorf("%w: compute world did not supply %s", server.ErrResourceNotFound, name)
		},
		ServiceTokens:  self.t3.ServiceTokens(),
		StatusListener: listeners.status,
		WarpStatus:     &router.WarpStatusState{},
	}), 0)
}

// Points a device's broker client at the world's host table.
func (self *computeWorld) configureDevice(_ string, settings *sidecar.SidecarSettings) {
	settings.Infer.ComputeServiceUrl = self.origin
}

// Waits for the API's real projection cache to install the device's authorized
// log position before ledger requests run. The callback is armed before the read.
func (self *computeWorld) awaitApiProjection(ctx context.Context, device *sidecart3.T3Device) {
	self.t.Helper()
	networkId := device.Sidecar().Identity().NetworkId
	version := device.Follower().Client().Pin().GetVersion()
	cache := controller.ApiAuthorizationCache()
	installed := make(chan struct{}, 1)
	remove := cache.AddInstallCallback(func(id sidecar.Id, snapshot *sidecar.AclGateSnapshot) {
		if id == networkId && version <= snapshot.Pin.GetVersion() {
			select {
			case installed <- struct{}{}:
			default:
			}
		}
	})
	defer remove()
	cache.Changed(networkId)
	for {
		snapshot, status := cache.State(networkId)
		if status == sidecar.AclGateLoaded && snapshot != nil && version <= snapshot.Pin.GetVersion() {
			return
		}
		select {
		case <-installed:
		case <-ctx.Done():
			self.t.Fatalf("API projection for %s did not reach version %d from %d (%v): %v", networkId, version, snapshotVersion(snapshot), status, ctx.Err())
		}
	}
}

// Reads the last installed generation for a failed projection wait.
func snapshotVersion(snapshot *sidecar.AclGateSnapshot) uint64 {
	if snapshot == nil {
		return 0
	}
	return snapshot.Pin.GetVersion()
}

// Enrolls real devices and waits for API's projection to authorize them.
func (self *computeWorld) addNetwork(ctx context.Context, name string, devices int, configure func(string, *sidecar.SidecarSettings)) *WorldNetwork {
	self.t.Helper()
	network, err := self.AddNetwork(ctx, name, devices, configure)
	if err != nil {
		self.t.Fatal(err)
	}
	self.awaitApiProjection(ctx, network.Clients[len(network.Clients)-1])
	return network
}

// Gets the enrolled device's compute API client.
func (self *computeWorld) client(device *sidecart3.T3Device) *sidecar.ComputeClient {
	self.t.Helper()
	client, err := device.Sidecar().ComputeClient()
	if err != nil {
		self.t.Fatal(err)
	}
	return client
}

const computeCredit = computemodel.ComputeCreditNanoUsd

// Supplies synthetic credentials to the real compute API's ledger key reader.
func (self *computeWorld) installLedgerKeys() {
	self.t.Helper()
	newKey := func() string {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			self.t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(key)
	}
	contents := fmt.Appendf(nil, "payer_hash_key: %s\npromo_hash_key: %s\n", newKey(), newKey())
	self.closes = append(self.closes, server.Vault.PushSimpleResource(controller.ComputeLedgerSecretsResourceName, contents))
}

// A child test process owns the default transport's scheme registrations.
// Every service and store fake still runs inside that process on an OS port.
const computeStripeChildEnv = "SIDECAR_E2E_STRIPE_TRANSPORT_CHILD"

var errComputeStripeUnrouted = errors.New("compute Stripe fixture refused an unconfigured outbound origin")

// Routes the production adapter's default API endpoint into the Stripe fake.
// Every other outbound request using this transport is refused.
type computeStripeRoute struct {
	api   *url.URL
	fake  *url.URL
	local *http.Transport
}

func (self *computeStripeRoute) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != self.api.Scheme || request.URL.Host != self.api.Host {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, errComputeStripeUnrouted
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
		return nil, fmt.Errorf("%w: the Stripe fake redirected", errComputeStripeUnrouted)
	}
	response.Request = request
	return response, nil
}

// The synthetic service that can spend the one buyer's credit. Q-BAL-13
// still gates the checkout through the production service registry.
type computeStripeBuyer struct{ networkId sidecar.Id }

func (self computeStripeBuyer) Spendable(_ operator.Env, _ context.Context, networkId operator.Id) (bool, error) {
	return self.networkId == networkId, nil
}

// Installs only test-generated resources for the production Stripe adapter.
func (self *computeWorld) installStripe(stripe *computetest.FakeStripe) {
	self.closes = append(self.closes,
		server.Vault.PushSimpleResource("stripe.yml", fmt.Appendf(nil, "api:\n  token: %s\nwebhook:\n  signing_secret: %s\n", stripe.ApiKey(), stripe.WebhookSecret())),
		server.Config.PushSimpleResource("stripe.yml", []byte("compute:\n  product_id: prod_integration\n  success_url: https://billing.example/complete\n  cancel_url: https://billing.example/cancel\n")),
	)
	stripe.Events().SetEndpoint(self.apiOrigin()+"/pay/stripe", self.apiClient())
}

// Runs the local market, its loopback transport and the compute world in a
// private child so the transport and spendable service registry stay isolated.
func runComputeStripeTest(t *testing.T, run func(context.Context, *computeStripeFixture)) {
	t.Helper()
	if os.Getenv(computeStripeChildEnv) != strconv.Itoa(os.Getppid()) {
		timeout := defaultE2eHostsSettings().CaseTimeout
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.timeout="+timeout.String(), "-test.v")
		command.Env = append(os.Environ(), computeStripeChildEnv+"="+strconv.Itoa(os.Getpid()))
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated Stripe test: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "--- PASS: "+t.Name()+" (") {
			t.Fatalf("isolated Stripe child did not pass the selected test:\n%s", output)
		}
		return
	}
	stripeSettings := computetest.DefaultFakeStoresSettings()
	markets, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{
		Settings: stripeSettings, Seed: t.Name(), Clock: sidecar.RealClock{},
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
	route := &computeStripeRoute{api: apiOrigin, fake: fakeOrigin, local: local}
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
	if _, err := transport.RoundTrip(request); !errors.Is(err, errComputeStripeUnrouted) {
		t.Fatalf("the default transport did not refuse an unconfigured origin: %v", err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeWorld(t)
		defer world.Close()
		world.installLedgerKeys()
		world.installStripe(stripe)
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		run(ctx, &computeStripeFixture{
			computeWorld: world, stripe: stripe, checkoutUrlBase: stripeSettings.Stripe.CheckoutUrlBase, checkoutHost: checkoutOrigin.Host,
		})
		if requests := stripe.NotBuiltRequests(); len(requests) != 0 {
			t.Fatalf("Stripe calls missing from FakeStores: %v", requests)
		}
	})
}

// The real compute world with Stripe's hermetic external dependencies.
type computeStripeFixture struct {
	*computeWorld
	stripe          *computetest.FakeStripe
	checkoutUrlBase string
	checkoutHost    string
}

// Enrolls a buyer with a Checkout allowlist scoped to the synthetic store.
func (self *computeStripeFixture) buyer(ctx context.Context, name string) *WorldNetwork {
	return self.addNetwork(ctx, name, 1, self.configureStripeBuyer)
}

func (self *computeStripeFixture) configureStripeBuyer(_ string, settings *sidecar.SidecarSettings) {
	settings.Compute.CheckoutHosts = []string{self.checkoutHost}
}

// Checks out one pack and delivers the signed Stripe events, repeating every
// delivery. The fake processor must record exactly one captured payment.
func (self *computeStripeFixture) purchase(ctx context.Context, buyer *sidecar.ComputeClient, pack *sidecar.ComputeCheckoutArgs) (string, *sidecar.ComputeLotRow) {
	self.t.Helper()
	const captureRoute = "POST /v1/payment_intents/{id}/capture"
	before := self.stripe.RequestCount(captureRoute)
	intentId, err := self.pay(ctx, buyer, pack, "integration-card")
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
	if purchased == nil || purchased.AmountNanoUsd != pack.Credits*computeCredit || purchased.RemainingNanoUsd != purchased.AmountNanoUsd {
		self.t.Fatalf("purchase statement: %+v, want the newly credited pack", statement)
	}
	return intentId, purchased
}

// Runs one buyer's checkout and replays that checkout's signed Stripe events. The object ids distinguish events
// even when multiple buyers are completing checkouts and issuing refunds on the same fake processor.
func (self *computeStripeFixture) pay(ctx context.Context, buyer *sidecar.ComputeClient, pack *sidecar.ComputeCheckoutArgs, cardLabel string) (string, error) {
	checkout, err := buyer.Checkout(ctx, pack)
	if err != nil {
		return "", err
	}
	if !checkout.ExpireTime.After(self.clock.Now()) {
		return "", errors.New("checkout returned an expired session")
	}
	sessionId, ok := strings.CutPrefix(checkout.Url, self.checkoutUrlBase)
	if !ok || sessionId == "" {
		return "", errors.New("checkout returned no session in the synthetic store")
	}
	intentId, err := self.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: cardLabel})
	if err != nil {
		return "", err
	}
	for _, event := range []struct{ kind, objectId string }{
		{"payment_intent.amount_capturable_updated", intentId}, {"payment_intent.succeeded", intentId}, {"checkout.session.completed", sessionId},
	} {
		if err := self.deliverStripeObject(ctx, event.kind, event.objectId); err != nil {
			return "", err
		}
	}
	return intentId, nil
}

func (self *computeStripeFixture) deliverStripeObject(ctx context.Context, kind, objectId string) error {
	eventId := ""
	for _, event := range self.stripe.Events().All() {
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
		if status, err := self.stripe.Events().Deliver(ctx, eventId); err != nil || status != http.StatusOK {
			return fmt.Errorf("deliver Stripe %s: HTTP %d, %v", kind, status, err)
		}
	}
	return nil
}

// Checks the amounts that actually moved at the payment processor.
func (self *computeStripeFixture) checkCharge(intentId string, captured int64, refunded int64) {
	self.t.Helper()
	intent := self.stripe.PaymentIntent(intentId)
	charge, _ := intent["latest_charge"].(map[string]any)
	capturedCents := captured / (computeCredit / 100)
	refundedCents := refunded / (computeCredit / 100)
	if charge["amount_captured"] != capturedCents || charge["amount_refunded"] != refundedCents {
		self.t.Fatalf("Stripe captured %v and refunded %v cents, want %d and %d", charge["amount_captured"], charge["amount_refunded"], capturedCents, refundedCents)
	}
}
