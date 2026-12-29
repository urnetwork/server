//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M12-07 puts the real direct router and admission engine on a private
// provider and stores. The direct accounting and settlement seams are fixtures
// at this pin. Ordinary ledger operations and service authentication stay live.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/computesign"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

const (
	directFixtureModelPart  = "fixture-model"
	directFixtureModel      = "engy-" + directFixtureModelPart + "-off"
	directFixtureOther      = "fixture-other"
	directFixtureDisclosure = "inference:engy"
	directFixtureAnswer     = "The inference fixture completed."
	// (1000 input + 500 output) tokens at $1 per million.
	directFixtureHold    = 1_500_000
	directFixtureReserve = 2 * directFixtureHold
	directFixtureFunding = 100 * directFixtureReserve
)

// A controllable clock that lets concurrent devices propose distinct nonces.
type directFixtureClock struct {
	sidecar.RealClock
	advance       atomic.Int64
	schedule      *sidecartest.FakeClock
	scheduleStart time.Time
}

// The broker and provider advance together while enrollment keeps wall time.
func (self *directFixtureClock) Now() time.Time {
	if self.schedule != nil {
		// Keep real subphase timestamps for unique nonces and take phase changes from the shared schedule.
		return self.RealClock.Now().UTC().Add(self.schedule.Now().Sub(self.scheduleStart))
	}
	return self.RealClock.Now().UTC().Add(time.Duration(self.advance.Load()))
}

// Moves the synthetic provider and broker to the next explicit phase.
func (self *directFixtureClock) Advance(duration time.Duration) {
	self.advance.Add(int64(duration))
}

// One seller beside engy, under a slug of its own. Its own part of the broker serves a call only for a slug the build
// knows, with an adapter (directComputeExtension.adapters).
type directFixtureSeller struct {
	id       computeservice.ComputeProviderId
	provider *computetest.FakeInferenceProvider
	// The hotkey URnetwork's calls to this seller are signed with, which the seller trusts. nil: the one engy's are.
	key *computetest.FakeBtauthSigner
}

// The seller's line in the policy.
func (self *directFixtureSeller) policyDirect() *sidecar.ComputePolicyDirect {
	direct := self.provider.PolicyDirect()
	direct.Slug = string(self.id)
	return direct
}

// Private dependencies and retained stores around successive broker lifetimes.
type directComputeWorld struct {
	*computeLedgerWorld
	clock    *directFixtureClock
	provider *computetest.FakeInferenceProvider
	sellers  []*directFixtureSeller
	signer   *directFixtureSigner
	// taskworker's signer: a client of the block's signing route
	settleSigner   *computesign.Client
	fakePolicy     *computetest.FakeComputePolicy
	policy         *computetest.FakeSignedPolicy
	tickets        *computetest.FakeTicketHost
	settings       *computeservice.ComputeEngineSettings
	ledger         *directFixtureLedger
	key            []byte
	region         netip.Addr
	caches         chan *sidecar.AclGateCache
	engines        chan *computeservice.ComputeEngine
	cache          *sidecar.AclGateCache
	engine         *computeservice.ComputeEngine
	serviceLog     *sidecartest.PrivacyCapture
	authorizeCount atomic.Int64
	// the broker's answers to the authorizations it refused, which authorizeCount counts too
	authorizeRefusalLock sync.Mutex
	authorizeRefusals    []string
	// What a case adds to the broker from its next start on, such as the enclave routes it serves.
	edits     []func(host *sidecar.ServiceHost, deps *computeservice.ComputeEngineDeps, test *computeservice.ComputeEngineTestDeps)
	extension *directComputeExtension

	// What the broker read of the policy it last asked for.
	brokerPolicyLock sync.Mutex
	brokerPolicyOf   *computetest.FakeSignedPolicy
	brokerPolicyRead *sidecar.ComputePolicy
}

// What a case adds to the direct world before its broker starts. A nil member adds nothing.
type directComputeExtension struct {
	// Edits the settings of a world that is opened for the extension (runExtendedSafetyDisclosureWorld), before it opens.
	world func(*WorldSettings)
	// Edits the direct provider before it starts: its models, APIs, caches and answers. balanceMicroUsd is the spending
	// hotkey's balance there, 0 for the fixture's own.
	provider        func(*computetest.FakeInferenceProviderArgs)
	balanceMicroUsd int64
	// Gives other sellers beside engy, each a private host the policy and the catalog list too.
	sellers func(*directFixtureClock, *directFixtureSigner) []*directFixtureSeller
	// Edits the broker's settings, and the policy before it is signed.
	settings func(*computeservice.ComputeEngineSettings)
	policy   func(*sidecar.ComputePolicy)
	// Edits each direct model's catalog row before it is published.
	catalog func(*protocol.InferCatalogModel)
	// Gives the catalog's further models. The world's stores are open, and its policy is signed.
	models func(context.Context, *directComputeWorld) []*protocol.InferCatalogModel
	// The broker's adapters in place of the registered ones.
	adapters func(*computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error)
	// Edits each enrolled device's settings before it starts. laptop then edits those of a network's first device alone.
	device func(*sidecar.SidecarSettings)
	laptop func(*sidecar.SidecarSettings)
	// Edits the dependencies of each broker run, and each caller's fixture.
	deps   func(*computeservice.ComputeEngineDeps)
	caller func(*sidecar.EnrolledDirectInferTestArgs)
	// Edits each broker engine before it serves.
	engine func(*computeservice.ComputeEngine)
}

// Starts a fixture broker in the same world and with the same real API mounts
// as the ledger cases. It takes the engine seam because RunHost at this pin
// cannot carry the policy, provider HTTP or hotkey dependencies.
func newDirectComputeWorld(t testing.TB, ctx context.Context, world *computeLedgerWorld) *directComputeWorld {
	t.Helper()
	return newDirectComputeWorldWithClock(t, ctx, world, &directFixtureClock{})
}

// Installs the fixture provider and the ordinary broker on the given world's clock and stores.
func newDirectComputeWorldWithClock(t testing.TB, ctx context.Context, world *computeLedgerWorld, clock *directFixtureClock) *directComputeWorld {
	t.Helper()
	return newExtendedDirectComputeWorld(t, ctx, world, clock, &directComputeExtension{})
}

// The same world with what extension adds.
func newExtendedDirectComputeWorld(t testing.TB, ctx context.Context, world *computeLedgerWorld, clock *directFixtureClock, extension *directComputeExtension) *directComputeWorld {
	t.Helper()
	signer := &directFixtureSigner{
		key:     computetest.NewFakeBtauthSigner(t.Name(), "private spending hotkey"),
		sellers: map[computeservice.ComputeProviderId]*computetest.FakeBtauthSigner{},
	}
	providerArgs := &computetest.FakeInferenceProviderArgs{
		Clock: clock, Seed: t.Name(), Senders: []*computetest.FakeBtauthSigner{signer.key},
		Models: []*computetest.FakeInferenceModel{
			{ModelId: directFixtureModelPart, ContextWindow: 1000, MaxOutput: 500,
				InputMicroUsdPerMillion: 1_000_000, OutputMicroUsdPerMillion: 1_000_000, ZeroRetention: true},
			{ModelId: directFixtureOther, ContextWindow: 1000, MaxOutput: 500,
				InputMicroUsdPerMillion: 2_000_000, OutputMicroUsdPerMillion: 2_000_000, ZeroRetention: true},
		},
	}
	if extension.provider != nil {
		extension.provider(providerArgs)
	}
	provider, err := computetest.NewFakeInferenceProvider(providerArgs)
	if err != nil {
		t.Fatal(err)
	}
	world.closes = append(world.closes, provider.Close)
	balance := int64(1_000_000)
	if 0 < extension.balanceMicroUsd {
		balance = extension.balanceMicroUsd
	}
	provider.SetBalance(signer.key.Hotkey(), balance)
	var sellers []*directFixtureSeller
	if extension.sellers != nil {
		sellers = extension.sellers(clock, signer)
	}
	for _, seller := range sellers {
		world.closes = append(world.closes, seller.provider.Close)
		key := seller.key
		if key == nil {
			key = signer.key
		}
		seller.provider.SetBalance(key.Hotkey(), balance)
		signer.sellers[seller.id] = key
	}
	fakePolicy, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	policy := fakePolicy.NewPolicy(1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{provider.PolicyDirect()}
	for _, seller := range sellers {
		policy.Direct.Providers = append(policy.Direct.Providers, seller.policyDirect())
	}
	if extension.policy != nil {
		extension.policy(policy)
	}
	signed, err := fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	tickets := fakePolicy.NewTicketHost()
	tickets.Publish(signed)
	tickets.Sit(batch)

	proxyAddr, err := netip.ParseAddrPort(world.t3.Api().Settings().RemoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	settings := computeservice.DefaultComputeEngineSettings()
	settings.Providers.Environment = "direct-fixture"
	settings.Providers.EnvironmentKinds["direct-fixture"] = computeservice.ComputeDeploymentDevelopment
	settings.Providers.ProviderEnvironments[computeservice.ComputeProviderIdEngy] = []string{"direct-fixture"}
	for _, seller := range sellers {
		if _, known := computeservice.ComputeProviderKindOf(seller.id); known {
			settings.Providers.ProviderEnvironments[seller.id] = []string{"direct-fixture"}
		}
	}
	if extension.settings != nil {
		extension.settings(settings)
	}
	result := &directComputeWorld{
		computeLedgerWorld: world, clock: clock, provider: provider, sellers: sellers, signer: signer, fakePolicy: fakePolicy,
		policy: signed, tickets: tickets, settings: settings, key: key, region: proxyAddr.Addr(),
		caches: make(chan *sidecar.AclGateCache, 1), engines: make(chan *computeservice.ComputeEngine, 1),
		serviceLog: sidecartest.NewPrivacyCapture(), extension: extension,
	}
	result.serveBlockSigner()
	result.ledger = newDirectFixtureLedger(world)
	result.publishCatalog(ctx)
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	// this world's broker answers no seller whether credit can be spent, and the word that one does is of the broker that
	// stopped: under it the API would wait for an answer until its request ends, since the ledger's time stands
	if err := world.redis.Delete(ctx, []string{computeservice.ComputeSalesAnsweringRedisKey()}); err != nil {
		t.Fatal(err)
	}
	world.Block(worldBlockComputeLedger).run = result.runDirectCompute
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	result.awaitBroker(ctx)
	return result
}

// Publishes the fixture's deterministic retail prices through the real store.
func (self *directComputeWorld) publishCatalog(ctx context.Context) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	catalogModels := self.catalogModels(ctx, db, computeservice.ComputeProviderIdEngy)
	// a provider's costliest model at its catalog's prices, as the prices job computes it
	costliest := func(id computeservice.ComputeProviderId, models []*protocol.InferCatalogModel) *computeservice.ComputeDirectExposure {
		exposure := &computeservice.ComputeDirectExposure{Provider: id}
		for _, model := range models {
			worst := (model.ContextWindow*model.InputNanoUsdPerMillion + model.MaxOutput*model.OutputNanoUsdPerMillion) / 1_000_000
			if exposure.ModelId == "" || exposure.WorstCaseNanoUsd < worst {
				exposure.ModelId, exposure.WorstCaseNanoUsd = model.ProviderModelId, worst
			}
		}
		return exposure
	}
	exposures := []*computeservice.ComputeDirectExposure{{
		Provider: computeservice.ComputeProviderIdEngy, ModelId: directFixtureOther, WorstCaseNanoUsd: directFixtureReserve,
	}}
	if 0 < len(self.sellers) {
		exposures[0] = costliest(computeservice.ComputeProviderIdEngy, catalogModels)
	}
	for _, seller := range self.sellers {
		models := self.catalogModels(ctx, db, seller.id)
		catalogModels = append(catalogModels, models...)
		exposures = append(exposures, costliest(seller.id, models))
	}
	if self.extension.models != nil {
		catalogModels = append(catalogModels, self.extension.models(ctx, self)...)
	}
	now := self.clock.Now()
	store := computeservice.NewComputeCatalogStore(db, self.settings.Broker)
	err = store.Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer:    &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Models: catalogModels},
		Exposures: exposures,
	})
	if err != nil {
		self.t.Fatal(err)
	}
}

// Records a provider's gate, where the build knows it, and answers its models' rows from the policy.
func (self *directComputeWorld) catalogModels(ctx context.Context, db operator.Db, providerId computeservice.ComputeProviderId) []*protocol.InferCatalogModel {
	self.t.Helper()
	if gate, known := computeservice.ComputeProviderGateOf(providerId); known {
		providers := computeservice.NewComputeProviderStore(db, self.settings.Providers)
		_, err := providers.RecordGate(ctx, providerId, &computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "fixture operator"}, self.clock.Now())
		if err != nil {
			self.t.Fatal(err)
		}
	}
	direct := self.policy.Policy.DirectProvider(string(providerId))
	targets := make([]*protocol.InferCatalogTarget, 0, len(direct.Targets))
	for _, target := range direct.Targets {
		targets = append(targets, &protocol.InferCatalogTarget{Method: target.Method, Path: target.Path})
	}
	catalogModels := []*protocol.InferCatalogModel{}
	for _, model := range direct.Models {
		price := int64(1_000_000_000)
		if model.Model == directFixtureOther {
			price *= 2
		}
		catalogModel := &protocol.InferCatalogModel{
			Provider: string(providerId), Model: model.Model, ProviderModelId: model.ProviderModelId,
			Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT, Label: string(sidecar.ComputeLabelNone),
			Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: 1000, MaxOutput: 500,
			InputNanoUsdPerMillion: price, OutputNanoUsdPerMillion: price, Modalities: []string{"text"},
			Host: direct.ApiHost, ReceiverHotkey: direct.ReceiverHotkey, Targets: targets,
		}
		if self.extension.catalog != nil {
			self.extension.catalog(catalogModel)
		}
		catalogModels = append(catalogModels, catalogModel)
	}
	return catalogModels
}

// A client that reaches engy and each seller at its own host.
func (self *directComputeWorld) providerHttpClient() *http.Client {
	if len(self.sellers) == 0 {
		return self.provider.HttpClient()
	}
	hosts := directSellerTransport{self.provider.Host(): self.provider.HttpClient().Transport}
	for _, seller := range self.sellers {
		hosts[seller.provider.Host()] = seller.provider.HttpClient().Transport
	}
	return &http.Client{Transport: hosts, CheckRedirect: self.provider.HttpClient().CheckRedirect}
}

// Each host's own transport.
type directSellerTransport map[string]http.RoundTripper

// Each provider's host has a stand-in, and any other host is refused.
func (self directSellerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport, ok := self[request.URL.Hostname()]
	if !ok {
		return nil, errors.New("direct fixture has no such provider host")
	}
	return transport.RoundTrip(request)
}

// Serves a fresh real engine on each start and retains the fixture's stores.
func (self *directComputeWorld) runDirectCompute(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	cache, closeCache, err := self.t3.AddGate(worldBlockComputeLedger)
	if err != nil {
		return err
	}
	defer closeCache()
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{
		Blobs: self.clusters(), Clock: self.clock, ServiceTokens: self.t3.ServiceTokens(), Abuse: self.ledger,
	})
	deps := &computeservice.ComputeEngineDeps{
		AuthState: computeservice.NewComputeAuthState(cache, self.revocations(), sidecar.RealClock{}),
		Env:       self.env, RegionLookup: directFixtureRegion{address: self.region},
		Policy:             self.brokerPolicy,
		ProviderHttpClient: self.providerHttpClient(), HotkeySigner: self.signer, DirectLedger: self.ledger,
		Log: self.serviceLog.Logger("compute"),
		SecretFile: func(name string) ([]byte, error) {
			switch name {
			case computeservice.ComputeSettlementKeySecretFileName:
				return fmt.Appendf(nil, "key: %s\n", base64.StdEncoding.EncodeToString(self.key)), nil
			case computeservice.ComputeProvidersSecretFileName:
				file := fmt.Appendf(nil, "engy:\n  receipt_keys: [%s]\n", hex.EncodeToString(self.provider.ReceiptKey()))
				for _, seller := range self.sellers {
					file = fmt.Appendf(file, "%s:\n  receipt_keys: [%s]\n", seller.id, hex.EncodeToString(seller.provider.ReceiptKey()))
				}
				return file, nil
			default:
				return nil, fmt.Errorf("%w: direct fixture has no %s file", server.ErrResourceNotFound, name)
			}
		},
	}
	// The production broker asks the real ledger about the request's provider.
	testDeps := &computeservice.ComputeEngineTestDeps{}
	if self.extension.adapters != nil {
		if testDeps.Adapters, err = self.extension.adapters(self.provider); err != nil {
			return err
		}
	}
	for _, edit := range self.edits {
		edit(host, deps, testDeps)
	}
	if err := computeservice.SetComputeEngineTestDeps(deps, testDeps); err != nil {
		return err
	}
	if self.extension.deps != nil {
		self.extension.deps(deps)
	}
	engine, err := computeservice.NewComputeEngine(ctx, host, self.settings, deps)
	if err != nil {
		return err
	}
	defer engine.Close()
	if deps.Tee == nil {
		// no TEE installation answers for the sellers, so the operator's gate stands for every one the policy pins
		engine.SetCatalogTeeEligibility(func(_ context.Context, policy *sidecar.ComputePolicy, _ *sidecar.ComputePolicyProvider) time.Time {
			return policy.NotAfter()
		})
	}
	if self.extension.engine != nil {
		self.extension.engine(engine)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"status":"ok"}`)
	})
	mux.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost && request.URL.Path == "/v1/infer/authorize" {
			self.authorizeCount.Add(1)
			answer := &directAuthorizeAnswer{ResponseWriter: writer}
			defer func() {
				if answer.status != 0 && answer.status != http.StatusOK {
					self.authorizeRefusalLock.Lock()
					defer self.authorizeRefusalLock.Unlock()
					self.authorizeRefusals = append(self.authorizeRefusals, fmt.Sprintf("%d %s", answer.status, answer.body.String()))
				}
			}()
			writer = answer
		}
		engine.Handler().ServeHTTP(writer, request)
	})
	service := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { service.Close() })
	defer stop()
	self.caches <- cache
	self.engines <- engine
	if err := service.Serve(listeners.status); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// One answer to an authorization as the broker writes it: its status, and a refusal's words.
type directAuthorizeAnswer struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

// Keeps the first status, as net/http sends it.
func (self *directAuthorizeAnswer) WriteHeader(status int) {
	if self.status == 0 {
		self.status = status
	}
	self.ResponseWriter.WriteHeader(status)
}

// Keeps the body of a refusal, for the case to read.
func (self *directAuthorizeAnswer) Write(data []byte) (int, error) {
	if self.status == 0 {
		self.status = http.StatusOK
	}
	if self.status != http.StatusOK {
		self.body.Write(data)
	}
	return self.ResponseWriter.Write(data)
}

func (self *directAuthorizeAnswer) Unwrap() http.ResponseWriter { return self.ResponseWriter }

// The answers to the authorizations the broker refused so far, each its status and its words.
func (self *directComputeWorld) refusedAuthorizations() []string {
	self.authorizeRefusalLock.Lock()
	defer self.authorizeRefusalLock.Unlock()
	return slices.Clone(self.authorizeRefusals)
}

// The policy in force as the broker's verifier reads it: the catalog lists a TEE model only under a signature that was
// checked. A policy that does not verify is given as it was parsed, with no signature.
func (self *directComputeWorld) brokerPolicy() *sidecar.ComputePolicy {
	signed := self.policy
	self.brokerPolicyLock.Lock()
	defer self.brokerPolicyLock.Unlock()
	if self.brokerPolicyOf == signed {
		return self.brokerPolicyRead
	}
	read := signed.Policy
	if verifier, err := self.fakePolicy.Verifier(signed.Signer == computetest.FakePolicySignerStaging); err == nil {
		if verified, err := verifier.Verify(signed.Document, signed.Signature, self.clock.Now()); err == nil {
			read = verified
		}
	}
	self.brokerPolicyOf, self.brokerPolicyRead = signed, read
	return read
}

// Joins the cache and engine installed by the latest broker restart.
func (self *directComputeWorld) awaitBroker(ctx context.Context) {
	self.t.Helper()
	select {
	case self.cache = <-self.caches:
	case <-ctx.Done():
		self.t.Fatalf("wait for private broker cache: %v", ctx.Err())
	}
	select {
	case self.engine = <-self.engines:
	case <-ctx.Done():
		self.t.Fatalf("wait for private broker engine: %v", ctx.Err())
	}
}

// Waits for the real broker's authorization projection on this generation.
func (self *directComputeWorld) awaitCaller(ctx context.Context, device *sidecart3.T3Device) {
	self.t.Helper()
	self.awaitCallerAt(ctx, device.Sidecar().Identity().NetworkId, device.Follower().Client().Pin().GetVersion())
}

// Waits until the broker's own copy of the network's configuration is at version or past it.
func (self *directComputeWorld) awaitCallerAt(ctx context.Context, networkId sidecar.Id, version uint64) {
	self.t.Helper()
	installed := make(chan struct{}, 1)
	remove := self.cache.AddInstallCallback(func(id sidecar.Id, snapshot *sidecar.AclGateSnapshot) {
		if id == networkId && version <= snapshot.Pin.GetVersion() {
			select {
			case installed <- struct{}{}:
			default:
			}
		}
	})
	defer remove()
	self.cache.Changed(networkId)
	snapshot, state := self.cache.State(networkId)
	if state == sidecar.AclGateLoaded && snapshot != nil && version <= snapshot.Pin.GetVersion() {
		return
	}
	select {
	case <-installed:
	case <-ctx.Done():
		self.t.Fatalf("wait for private broker caller projection: %v", ctx.Err())
	}
}

// The actual enrolled device and the two fixture handoff channels it owns.
type directComputeCaller struct {
	// nil for an app's own core
	device *sidecart3.T3Device
	// set by attachDirectCore
	core          *sidecar.Sidecar
	inferSettings *sidecar.InferSettings
	// its network and its member's vault, set by addCallers
	network *WorldNetwork
	vaultId sidecar.Id
	*sidecar.EnrolledDirectInferTest
	keeps        *directFixtureEvents
	policyDevice *computetest.FakePolicyDevice
	egress       *directFixtureEgress
}

// Enrolls a caller, creates its member vault and points it at the signed fixture.
func (self *directComputeWorld) addCallers(ctx context.Context, name string, count int) []*directComputeCaller {
	return self.addCallersWithFunding(ctx, name, count, directFixtureFunding)
}

// Lets a case begin with an empty ledger and fund the enrolled network later.
func (self *directComputeWorld) addCallersWithFunding(ctx context.Context, name string, count int, initialNanoUsd int64) []*directComputeCaller {
	self.t.Helper()
	// The fixture's member vault is paid by Pro, bought before enrollment and
	// independently of compute funding. Our servers hold its log (T3Network.HoldLog).
	account, err := self.T3().AddNetwork(ctx, name)
	if err != nil {
		self.t.Fatal(err)
	}
	if err := self.VerifyNetwork(ctx, &WorldNetwork{T3Network: account}, true, nil); err != nil {
		self.t.Fatal(err)
	}
	network, err := self.addNetworkDevices(ctx, account, count, self.configureDirectDevice)
	if err != nil {
		self.t.Fatal(err)
	}
	self.awaitApiProjection(ctx, network.Clients[len(network.Clients)-1])
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			self.t.Fatal(err)
		}
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		self.t.Fatal(err)
	}
	awaitWorldRepoKeys(self.t, ctx, self.World, network, vaultId)
	identity := network.Owner().Sidecar().Identity()
	if initialNanoUsd > 0 {
		self.paidLot(ctx, identity.NetworkId, initialNanoUsd)
	}
	self.ledger.allowNetwork(identity.NetworkId)
	callers := make([]*directComputeCaller, 0, count)
	for _, device := range network.Clients {
		caller := self.attachDirectCaller(ctx, device)
		caller.network, caller.vaultId = network, vaultId
		callers = append(callers, caller)
	}
	return callers
}

// Points an enrolled device's ordinary inference settings to the private broker.
func (self *directComputeWorld) configureDirectDevice(name string, settings *sidecar.SidecarSettings) {
	self.configureDevice(name, settings)
	settings.Infer.ComputeServiceRetryCount = 1
	settings.Infer.ComputeServiceRetryAfterMaxDuration = time.Millisecond
	settings.Attest.FetchBaseUrls = nil
	if self.extension != nil && self.extension.device != nil {
		self.extension.device(settings)
	}
	// a network numbers its devices from 0
	if self.extension != nil && self.extension.laptop != nil && strings.HasSuffix(name, "-0") {
		self.extension.laptop(settings)
	}
}

// Uses the existing enrolled device, vault and verified policy with the private provider transport.
func (self *directComputeWorld) attachDirectCaller(ctx context.Context, device *sidecart3.T3Device) *directComputeCaller {
	self.t.Helper()
	self.awaitCaller(ctx, device)
	caller := self.attachDirectCore(ctx, device.Sidecar(), device.Settings.Infer)
	caller.device = device
	return caller
}

// Points an enrolled core, which may be an app's own, to the private provider. The broker knows its network already, and
// inferSettings are what the core opened with.
func (self *directComputeWorld) attachDirectCore(ctx context.Context, core *sidecar.Sidecar, inferSettings *sidecar.InferSettings) *directComputeCaller {
	self.t.Helper()
	policy, err := self.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: self.policy, Sources: []sidecar.ComputePolicySource{self.tickets},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		self.t.Fatal(err)
	}
	keeps := &directFixtureEvents{}
	session := &directFixtureEgress{provider: self.provider, sellers: self.sellers, exitId: sidecar.NewId()}
	roots := self.provider.RootCAs()
	if 0 < len(self.sellers) {
		providers := []*computetest.FakeInferenceProvider{self.provider}
		for _, seller := range self.sellers {
			providers = append(providers, seller.provider)
		}
		roots = computetest.FakeProviderRoots(providers...)
	}
	args := &sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.apiClient(),
		Egress: session, ProviderRoots: roots, Settlement: keeps, Reporter: keeps,
		Marks: directFixtureMarks{device: core},
	}
	if self.extension.caller != nil {
		self.extension.caller(args)
	}
	infer, err := sidecar.NewEnrolledDirectInferForTest(args)
	if err != nil {
		self.t.Fatal(err)
	}
	return &directComputeCaller{core: core, inferSettings: inferSettings, EnrolledDirectInferTest: infer, keeps: keeps, policyDevice: policy, egress: session}
}

// Confirms the displayed version on the caller's actual member vault.
func (self *directComputeCaller) acknowledge(ctx context.Context) error {
	disclosure, err := self.Disclosures.Disclosure(directFixtureDisclosure)
	if err != nil {
		return err
	}
	return self.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
		Id: directFixtureDisclosure, Version: disclosure.Version(), Origin: sidecar.SidecarActConfirmed,
	})
}

type directFixtureSigner struct {
	// engy's hotkey, and each other seller's
	key     *computetest.FakeBtauthSigner
	sellers map[computeservice.ComputeProviderId]*computetest.FakeBtauthSigner
	sign    atomic.Int64
	// the signatures of the broker's own usage lookups, which sign counts too
	lookup atomic.Int64
	// The signer the compute block builds from its vault's key file, which signs for every provider compute_gamma.yml
	// gives a K_P (serveBlockSigner).
	block *computeservice.GammaHotkeySigner
}

// The hotkey of provider's calls, nil for a provider this world does not have.
func (self *directFixtureSigner) keyOf(provider computeservice.ComputeProviderId) *computetest.FakeBtauthSigner {
	if provider == computeservice.ComputeProviderIdEngy {
		return self.key
	}
	return self.sellers[provider]
}

// The local run store supplies real marks for CLI and Harness calls. The
// fixture's gateway binding stands in for the missing binding marks source.
type directFixtureMarks struct{ device *sidecar.Sidecar }

func (self directFixtureMarks) RunMarks(_ context.Context, runId sidecar.Id) ([]string, error) {
	runs, err := self.device.Runs()
	if err != nil {
		return nil, err
	}
	return runs.Marks(runId)
}

func (self directFixtureMarks) BindingMarks(_ context.Context, binding *sidecar.InferBinding) ([]string, error) {
	if binding == nil || binding.Handle == "" || binding.GrantId == (sidecar.Id{}) {
		return nil, errors.New("direct fixture requires a bound gateway run")
	}
	return nil, nil
}

func (self directFixtureMarks) RunSession(_ context.Context, runId sidecar.Id) (sidecar.Id, error) {
	runs, err := self.device.Runs()
	if err != nil {
		return sidecar.Id{}, err
	}
	return runs.Session(runId)
}

func (self directFixtureMarks) BindingLimitedSessions(ctx context.Context, binding *sidecar.InferBinding) ([]sidecar.Id, error) {
	_, err := self.BindingMarks(ctx, binding)
	return nil, err
}

// Returns only the synthetic hotkey the fixture provider trusts.
func (self *directFixtureSigner) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	key := self.keyOf(provider)
	if key == nil {
		return nil, errors.New("no private fixture hotkey for provider")
	}
	return &computeservice.ComputeHotkey{Ss58: key.Hotkey(), PublicKey: key.PublicKey(), Scheme: key.Scheme()}, nil
}

// The fixture sets no limits.
func (self *directFixtureSigner) Permit(ctx context.Context, _ computeservice.ComputeProviderId, _ computeservice.ComputeHotkeySpend) error {
	return ctx.Err()
}

// Signs what the stock broker and adapter send, tracking call signatures.
func (self *directFixtureSigner) SignBtauth(ctx context.Context, provider computeservice.ComputeProviderId, message []byte, spend *computeservice.ComputeHotkeySpend) ([]byte, error) {
	if _, err := self.Hotkey(provider); err != nil {
		return nil, err
	}
	self.sign.Add(1)
	// btauth/1's third line is the method, and the one GET the broker sends is its lookup
	if lines := strings.SplitN(string(message), "\n", 4); len(lines) == 4 && lines[2] == http.MethodGet {
		self.lookup.Add(1)
	}
	if _, err := self.block.Hotkey(provider); err == nil {
		return self.block.SignBtauth(ctx, provider, message)
	}
	// a seller of the fixture's own, or one that shares engy's hotkey, which the file refuses
	return self.keyOf(provider).SignMessage(message)
}

// See computesign.AccountReadSigner: what the block signs for taskworker.
func (self *directFixtureSigner) SignAccountRead(ctx context.Context, provider computeservice.ComputeProviderId, message []byte) ([]byte, error) {
	self.sign.Add(1)
	self.lookup.Add(1)
	return self.block.SignAccountRead(ctx, provider, message)
}

// Builds the signer as the compute block does, from its key file, compute_gamma.yml and the policy the broker follows,
// and serves the route taskworker has its lookups signed by.
func (self *directComputeWorld) serveBlockSigner() {
	self.t.Helper()
	keys := []byte("providers:\n")
	entry := func(id computeservice.ComputeProviderId, key *computetest.FakeBtauthSigner) {
		keys = fmt.Appendf(keys, "  %s: {scheme: %s, seed: \"0x%x\"}\n", id, key.Scheme(), key.Seed())
	}
	entry(computeservice.ComputeProviderIdEngy, self.signer.key)
	for _, seller := range self.sellers {
		if _, known := computeservice.ComputeProviderKindOf(seller.id); known && seller.key != nil {
			entry(seller.id, seller.key)
		}
	}
	block, err := computehost.NewGammaSigner(&computehost.GammaSignerArgs{
		Policy: self.brokerPolicy, NonceMaxSkew: self.settings.Broker.DirectNonceMaxSkew, Clock: self.clock, Config: self.settleTreasuryConfig,
		SecretFile: func(name string) ([]byte, error) {
			if name != computehost.HostGammaSignerFileName {
				return nil, fmt.Errorf("the signer asked for %s", name)
			}
			return keys, nil
		},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	self.signer.block = block

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		self.t.Fatal(err)
	}
	bearer := base64.RawURLEncoding.EncodeToString(secret)
	verifier, err := server.NewInternalGateVerifier(fmt.Appendf(nil, "taskworker: {class: taskworker, sha256: [%x]}\n", sha256.Sum256([]byte(bearer))))
	if err != nil {
		self.t.Fatal(err)
	}
	route, err := computesign.NewHandler(self.signer, verifier, nil)
	if err != nil {
		self.t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(computesign.Path, route)
	listener := httptest.NewServer(mux)
	self.closes = append(self.closes, listener.Close)
	self.settleSigner, err = computesign.NewClient(&computesign.ClientArgs{ComputeUrl: listener.URL, Bearer: bearer, HttpClient: listener.Client()})
	if err != nil {
		self.t.Fatal(err)
	}
}

type directFixtureRegion struct{ address netip.Addr }

// Places only the world's known synthetic proxy address.
func (self directFixtureRegion) Region(addr netip.Addr) (*computeservice.ComputeRegion, error) {
	if addr != self.address {
		return nil, errors.New("direct fixture region does not cover address")
	}
	return &computeservice.ComputeRegion{CountryCode: "us"}, nil
}

type directFixtureEgress struct {
	provider  *computetest.FakeInferenceProvider
	sellers   []*directFixtureSeller
	exitId    sidecar.Id
	localAddr atomic.Pointer[string]

	stateLock sync.Mutex
	dials     []directFixtureDial
}

// One connection the exit made: the host, and the country the call required of its exit.
type directFixtureDial struct{ host, country string }

// One call's window over the fixture's exit.
type directFixtureSession struct {
	*directFixtureEgress
	country string
}

// Every connection the exit made, in order.
func (self *directFixtureEgress) dialed() []directFixtureDial {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.dials)
}

// Notes each connection made, with the country it leaves from.
func (self *directFixtureSession) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	conn, err := self.directFixtureEgress.DialPinned(ctx, host, port, addrs)
	if err == nil {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dials = append(self.dials, directFixtureDial{host: host, country: self.country})
	}
	return conn, err
}

// Accepts only the real direct path's auto-egress requests.
func (self *directFixtureEgress) Session(_ context.Context, args *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	if args.Egress != sidecar.AclComputeEgressAuto {
		return nil, errors.New("direct fixture requires auto egress")
	}
	return &directFixtureSession{directFixtureEgress: self, country: args.RequiredCountry}, nil
}

// The fixture's exit is synthetic and independent of the device's identity.
func (self *directFixtureEgress) Exit() (sidecar.Id, string) { return self.exitId, "us" }

// Resolves only the private provider name to a documentation address.
func (self *directFixtureEgress) Resolve(_ context.Context, host string) ([]netip.Addr, error) {
	index := slices.Index(self.hosts(), host)
	if index < 0 {
		return nil, errors.New("direct fixture refused an unknown host")
	}
	return []netip.Addr{netip.AddrFrom4([4]byte{192, 0, 2, byte(45 + index)})}, nil
}

// The private hosts the exit reaches, engy's first.
func (self *directFixtureEgress) hosts() []string {
	hosts := []string{self.provider.Host()}
	for _, seller := range self.sellers {
		hosts = append(hosts, seller.provider.Host())
	}
	return hosts
}

// Connects to the provider's loopback TLS listener after checking its authority.
func (self *directFixtureEgress) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	expected, err := self.Resolve(ctx, host)
	if err != nil || port != 443 || len(addrs) != 1 || addrs[0] != expected[0] {
		return nil, errors.New("direct fixture refused an unpinned provider endpoint")
	}
	provider := self.provider
	if index := slices.Index(self.hosts(), host); 0 < index {
		provider = self.sellers[index-1].provider
	}
	conn, err := provider.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err == nil {
		address := conn.LocalAddr().String()
		self.localAddr.Store(&address)
	}
	return conn, err
}

// The shared listener is owned by the world.
func (self *directFixtureEgress) Close() error { return nil }

// Drives the standard server test environment and cleans up on any assertion.
func runDirectComputeCase(t *testing.T, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, newDirectComputeWorld(t, ctx, world))
	})
}

// Checks that the cache retained the authorization's body hash before settlement.
func (self *directComputeWorld) flightHash(ctx context.Context, nonce int64) ([]byte, error) {
	key := computeservice.ComputeDirectInFlightRedisKey(self.signer.key.PublicKey()) + ":h:" + strconv.FormatInt(nonce, 10)
	redis, err := self.engine.MainRedis(key)
	if err != nil {
		return nil, err
	}
	value, _, err := redis.Get(ctx, key)
	return value, err
}

// Removes the short-lived hash after the fixture settlement reaches a terminal row.
func (self *directComputeWorld) dropFlightHash(ctx context.Context, nonce int64) error {
	key := computeservice.ComputeDirectInFlightRedisKey(self.signer.key.PublicKey()) + ":h:" + strconv.FormatInt(nonce, 10)
	redis, err := self.engine.MainRedis(key)
	if err != nil {
		return err
	}
	return redis.Delete(ctx, []string{key})
}

// Waits for the provider's terminal state, which it writes after streaming
// the last response event.
func (self *directComputeWorld) awaitProviderEnd(ctx context.Context, nonce int64) {
	self.t.Helper()
	for {
		updated := self.provider.CallEnded()
		for _, call := range self.provider.Calls() {
			if call.Nonce == nonce && !call.Ended.IsZero() {
				return
			}
		}
		select {
		case <-updated:
		case <-ctx.Done():
			self.t.Fatalf("the accepted provider call did not end: %v", ctx.Err())
		}
	}
}

// Ensures the broker's actual log formatter did not publish call content.
func (self *directComputeWorld) checkDirectPrivacy(prompt string, call *sidecar.InferDirectCall) {
	self.t.Helper()
	if self.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
		self.t.Fatal("direct broker produced no captured log lines")
	}
	self.serviceLog.Forbid("private prompt", []byte(prompt))
	self.serviceLog.Forbid("private response", []byte(directFixtureAnswer))
	self.serviceLog.Forbid("direct body hash", call.BodySha256)
	if findings := self.serviceLog.Scan(); len(findings) != 0 {
		self.t.Fatalf("direct call leaked %v", findings)
	}
}
