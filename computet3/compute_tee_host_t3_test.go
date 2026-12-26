//go:build sidecar_pending && sidecar_testhooks

// The registered device client and the installed broker, using a synthetic provider,
// a private primary and the ledger's real Redis scripts. No external network transport.
package computet3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/computehost"
)

// One real ledger and a verifier that can lose the first billing answer.
type computeT3Tee struct {
	gamma *computeT3GammaService
	// Chutes' streamed answers, with the deployment's own authority in place of this one's; nil for the whole answer
	stream                     *computeT3ChutesStream
	policy                     atomic.Pointer[sidecar.ComputePolicy]
	ledger                     *computeT3Direct
	eligibility                computeservice.ComputeTeeEligibility
	lookup                     computeservice.ComputeTeeLookup
	billingPending             bool
	denyAccount, denyTechnical bool
	providerReads              int
	calls                      int
	// a client of the same device with a token issued at the fixture's time, as a device renews its 15 minutes
	signIn func() *sidecar.ComputeTeeBrokerClientTest
}

// The fixture can withhold the account confirmation independently.
func (self *computeT3Tee) CheckAccount(context.Context, time.Time) (computeservice.ComputeTeeEligibility, error) {
	if self.denyAccount {
		return computeservice.ComputeTeeEligibility{}, errors.New("authority withheld")
	}
	return self.eligibility, nil
}

// The transport confirmation binds the same account and unit.
func (self *computeT3Tee) CheckTechnical(context.Context, *sidecar.ComputePolicyProvider, time.Time) (computeservice.ComputeTeeEligibility, error) {
	if self.denyTechnical {
		return computeservice.ComputeTeeEligibility{}, errors.New("authority withheld")
	}
	return self.eligibility, nil
}

// A fixed test contract leaves room above the final five-unit bill.
func (self *computeT3Tee) Quote(context.Context, string, uint64) (computeservice.ComputeTeeQuote, error) {
	if self.gamma != nil {
		return computeservice.ComputeTeeQuote{ContractId: "prices", BillingScope: "billing", Until: self.eligibility.Until, ReserveUnits: 176, NanoUsdPerUnit: 1}, nil
	}
	return computeservice.ComputeTeeQuote{ContractId: "prices", BillingScope: "billing", Until: self.eligibility.Until, ReserveUnits: 8, NanoUsdPerUnit: 22}, nil
}

// Remember the identity confirmed before the first send.
func (self *computeT3Tee) Bind(ctx context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeLookup, error) {
	self.lookup = lookup
	return lookup, nil
}

// Withhold billing until the fixture simulates recovery.
func (self *computeT3Tee) Lookup(ctx context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeBill, error) {
	if self.billingPending || lookup != self.lookup {
		return computeservice.ComputeTeeBill{}, errors.New("lookup pending")
	}
	usage, err := self.Usage(ctx, "served")
	units, _ := self.Price(ctx, "prices", *usage)
	return computeservice.ComputeTeeBill{Lookup: lookup, Usage: *usage, Units: units}, err
}

// The confirmed usage always costs five test units.
func (self *computeT3Tee) Price(context.Context, string, computeservice.ComputeUsage) (int64, error) {
	if self.gamma != nil {
		return 110, nil
	}
	return 5, nil
}

// The clear provider receipt for the single synthetic model.
func (self *computeT3Tee) Usage(ctx context.Context, requestId string) (*computeservice.ComputeUsage, error) {
	return &computeservice.ComputeUsage{State: computeservice.ComputeUsageFinished, RequestId: requestId, ModelId: "chute-test-0001", InputTokens: 100, CachedInputTokens: 20, OutputTokens: 10, ReasoningTokens: 4}, nil
}

// The test principal remains valid until the fixture closes.
func (self *computeT3Tee) CheckRevocation(ctx context.Context, principal *sidecar.Principal) error {
	return nil
}

// Use the authenticated device and the funded network member.
func (self *computeT3Tee) Caller(principal *sidecar.Principal) (*computeservice.ComputeCaller, computeservice.ComputeAuthAnswer) {
	return &computeservice.ComputeCaller{Principal: principal, NetworkId: sidecar.Id(principal.NetworkId), ClientId: sidecar.Id(principal.ClientId), SidecarId: sidecar.Id(*principal.SidecarId),
		MemberId: self.ledger.memberId, Community: true, Consented: true}, computeservice.ComputeAuthAllowed
}

// Community callers require no extra paid feature.
func (self *computeT3Tee) Features(networkId sidecar.Id) (computeservice.ComputeAuthFeatures, computeservice.ComputeAuthAnswer) {
	return 0, computeservice.ComputeAuthAllowed
}

// Keep the synthetic address inside an admitted region.
func (self *computeT3Tee) Region(addr netip.Addr) (*computeservice.ComputeRegion, error) {
	return &computeservice.ComputeRegion{CountryCode: "us"}, nil
}

// Accept exactly the two documented requests. Check the prepaid reservation and
// operation fence before accepting an opaque envelope.
func (self *computeT3Tee) RoundTrip(req *http.Request) (*http.Response, error) {
	reserved := int64(8)
	if self.gamma != nil {
		if req.URL.Host == "api.chutes.ai" {
			return self.gamma.read(req)
		}
		if req.URL.Host != "api.chutes.test" || !self.gamma.authorized(req) {
			return nil, errors.New("unsigned gamma relay")
		}
		reserved = 176
	} else if req.URL.Host != "api.chutes.test" || req.Header.Get("Authorization") != "Bearer fixture-key" {
		return nil, errors.New("unexpected provider or credential")
	}
	header := http.Header{}
	var body string
	switch {
	case req.Method == http.MethodGet && req.URL.Path == "/e2e/instances/chute-test-0001":
		self.providerReads++
		body = `{"instances":[{"instance_id":"first","e2e_pubkey":"Aw==","nonces":["same","second"]}]}`
		header.Set("Content-Type", "application/json")
	case req.Method == http.MethodPost && req.URL.Path == "/e2e/invoke" && self.stream != nil:
		self.calls++
		return self.stream.invoke(self.ledger.t3, req)
	case req.Method == http.MethodPost && req.URL.Path == "/e2e/invoke":
		self.calls++
		defer req.Body.Close()
		envelope, err := io.ReadAll(req.Body)
		if err != nil || string(envelope) != "sealed" || req.Header.Get("X-E2E-Nonce") != "same" || req.Header.Get("X-Instance-Id") != "first" {
			return nil, errors.New("unexpected sealed request")
		}
		t3 := self.ledger.t3
		if t3.queryInt(`SELECT held_units FROM compute_usdc_account`) != reserved || t3.queryInt(`SELECT COUNT(*) FROM compute_tee_grant WHERE op_key=$1 AND dispatched`, self.lookup.OpKey) != 1 {
			t3.t.Fatal("invocation before the two holds and dispatch fence")
		}
		header.Set("X-Test-Invocation", "served")
		header.Set("Content-Type", "application/octet-stream")
		body = "sealed-answer"
	default:
		return nil, errors.New("unexpected provider path")
	}
	return &http.Response{Request: req, StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// The in-memory response cannot block on a downstream socket. Expose the same flush and
// deadline capabilities that the production relay requires of its writer.
type computeT3TeeWriter struct {
	*httptest.ResponseRecorder
}

// Expose the recorder flush through the response controller.
func (self *computeT3TeeWriter) FlushError() error {
	self.Flush()
	return nil
}

// The in-memory recorder has no blocking socket.
func (self *computeT3TeeWriter) SetWriteDeadline(deadline time.Time) error {
	return nil
}

// Forward to the installed guarded HTTP routes, without opening a socket.
type computeT3TeeForwarder struct {
	handler http.Handler
}

// Route the device through the same guarded handlers as the host.
func (self *computeT3TeeForwarder) RoundTrip(req *http.Request) (*http.Response, error) {
	forwarded := req.Clone(req.Context())
	forwarded.Header.Set("X-UR-Forwarded-For", "192.0.2.10")
	if req.Body != nil {
		defer req.Body.Close()
	}
	response := &computeT3TeeWriter{httptest.NewRecorder()}
	self.handler.ServeHTTP(response, forwarded)
	return response.Result(), nil
}

// Seed a synthetic catalog and prepaid account on the private stores. Only this
// fixture supplies the deployment's account authorities and confirmed header.
func (self *computeT3Tee) install(t *testing.T) (*computeservice.ComputeEngine, *sidecar.ComputeTeeBrokerClientTest) {
	t.Helper()
	t3 := self.ledger.t3
	now := time.Now().UTC().Truncate(time.Millisecond)
	self.eligibility = computeservice.ComputeTeeEligibility{AccountId: "test-usdc-account", UnitId: "test-unit", Until: now.Add(time.Hour)}
	if self.gamma != nil {
		self.eligibility.AccountId = self.gamma.account.Ss58()
		self.eligibility.UnitId = computeservice.ComputeChutesGammaUnit
	}
	account := model.ComputeUsdcAccountRef{Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: self.eligibility.AccountId, UnitId: self.eligibility.UnitId}
	if self.gamma == nil {
		if err := model.ComputeUsdcObserveBalance(t3.env, t3.ctx, account, model.ComputeUsdcBalance{Units: 100, ReadTime: now}, nil); err != nil {
			t.Fatal(err)
		}
	}
	t3.mustExec(`INSERT INTO compute_provider(provider,slug,kind,status,status_time,history) VALUES($1,'chutes',$2,$3,$4,'[]')`,
		account.Provider, int16(computeservice.ComputeProviderKindInference), int16(computeservice.ComputeProviderStatusGated), now)
	entry := &protocol.InferCatalogModel{Provider: "chutes", Model: "test-model-27b", Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE,
		Label: "AP", ServingCodeUnmeasured: true, Efforts: []string{"low"}, ProviderModelId: "chute-test-0001", ContextWindow: 1000, MaxOutput: 200,
		InputNanoUsdPerMillion: 1_000_000, CachedInputNanoUsdPerMillion: 500_000, OutputNanoUsdPerMillion: 2_000_000}
	version := &computeservice.ComputeCatalogVersion{Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, Models: []*protocol.InferCatalogModel{entry}}}
	if err := computeservice.NewComputeCatalogStore(t3.db, nil).Publish(t3.ctx, version); err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(now)
	fixture, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	document := fixture.NewPolicy(1)
	line := document.Provider("chutes")
	line.Models = []*sidecar.ComputePolicyModel{{Model: entry.Model, ProviderModelId: entry.ProviderModelId}}
	line.Transport = &sidecar.ComputePolicyTeeTransport{
		InstanceList: sidecar.ComputePolicyTeeEndpoint{Host: "api.chutes.test", Path: "/e2e/instances/{model}"},
		Evidence:     sidecar.ComputePolicyTeeEndpoint{Host: "api.chutes.test", Path: "/chutes/{model}/evidence"},
		Invoke:       sidecar.ComputePolicyTeeEndpoint{Host: "api.chutes.test", Path: "/e2e/invoke"},
		Envelope:     "synthetic", BindingScheme: sidecar.ComputePolicySchemeChutesE2e,
		InvokeHeaders: []string{"x-chute-id", "x-instance-id", "x-e2e-nonce", "x-e2e-stream"}}
	if self.stream != nil {
		line.Transport.Envelope = sidecar.InferChutesStreamEnvelopeId
	}
	signed, err := fixture.Sign(document, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := fixture.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := verifier.Verify(signed.Document, signed.Signature, now)
	if err != nil {
		t.Fatal(err)
	}
	self.policy.Store(policy)
	fake := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
	networkId, sidecarId := connect.Id(self.ledger.networkId), connect.Id(self.ledger.sidecarId)
	fake.Gates.OpenService("compute", networkId)
	fake.Abuse.Set(networkId, sidecar.AbuseStandingStandard, true)
	settings := computehost.DefaultHostSettings()
	settings.Compute.Providers.Environment = "local"
	settings.Compute.Providers.ProviderEnvironments[computeservice.ComputeProviderIdChutes] = []string{"local"}
	settings.Compute.Providers.Chutes = computeservice.DefaultComputeChutesProviderSettings()
	var signer computeservice.ComputeHotkeySigner
	if self.gamma == nil {
		settings.Compute.Providers.Chutes.UsdcFallback = true
	} else {
		self.gamma.clock = clock
		self.gamma.metrics = fake.Metrics
		signer = self.gamma
		settings.Compute.Providers.Chutes.Gamma = self.gamma.config
	}
	settings.Compute.Providers.Chutes.Tee.InvocationIdHeader = "X-Test-Invocation"
	usdc := computeservice.DefaultComputeChutesUsdcSettings()
	usdc.AccountId, usdc.UnitId = account.AccountId, account.UnitId
	tee := &computeservice.ComputeTeeInstallation{Account: usdc, Authority: self, Ledger: self.ledger.settings}
	if self.stream != nil {
		// all of it from compute_gamma.yml, as a block builds it
		settings.Compute.Providers = settings.Compute.Providers.WithTreasury(self.gamma.config)
		tee, err = computeservice.NewChutesGammaInstallation(&computeservice.ChutesGammaAuthorityArgs{
			Env: t3.env, Config: self.gamma.config, Providers: settings.Compute.Providers, Ledger: self.ledger.settings, Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
	}
	host, err := computehost.NewHost(t.Context(), fake.ServiceHost(), settings, &computehost.HostDeps{
		Env: t3.env, AdmissionsRedis: t3.redis, AuthState: self, RegionLookup: self,
		Policy: self.policy.Load, ProviderHttpClient: &http.Client{Transport: self}, HotkeySigner: signer,
		Tee:        tee,
		SecretFile: func(name string) ([]byte, error) { return []byte("chutes:\n  api_key: fixture-key\n"), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	// Each attempt checks one authorization state. On a capacity refusal the
	// client's retry timer would otherwise wait on the fixture's stopped clock.
	clientSettings := sidecar.DefaultInferSettings()
	clientSettings.ComputeServiceRetryCount = 0
	clientId := connect.NewId()
	self.signIn = func() *sidecar.ComputeTeeBrokerClientTest {
		t.Helper()
		issued := clock.Now()
		token := fake.Authenticator.Issue(&sidecar.Principal{NetworkId: networkId, ClientId: clientId, SidecarId: &sidecarId,
			Audience: computeservice.ComputeAudience, IssuedAt: issued, ExpiresAt: issued.Add(15 * time.Minute)})
		client, err := sidecar.NewComputeTeeBrokerClientForTest(&sidecar.ComputeTeeBrokerClientTestArgs{
			BaseUrl: "https://compute.example", HttpClient: &http.Client{Transport: &computeT3TeeForwarder{handler: host.Engine().Handler()}},
			Token: token, Clock: clock, CatalogVersion: 1, Settings: clientSettings})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	return host.Engine(), self.signIn()
}

// Both K-112 checks must pass before the broker can read even an instance key.
func TestComputeTeeInstalledHostNeedsBothChecks(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		world := &computeT3Tee{ledger: newComputeT3Direct(t3)}
		world.ledger.fund(10_000_000)
		_, client := world.install(t)
		for _, denied := range []string{"account", "technical"} {
			world.denyAccount, world.denyTechnical = denied == "account", denied == "technical"
			prepared, err := client.Prepare(t3.ctx, "chutes-test-model-27b-low", sidecar.NewId(), &world.ledger.agentId, 1)
			var refusal *sidecar.ComputeServiceError
			if !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalCapacity) || prepared != nil ||
				world.providerReads != 0 || world.calls != 0 ||
				t3.queryInt("SELECT COUNT(*) FROM compute_tee_grant") != 0 {
				t.Fatalf("prepare without %s approval: %v %+v", denied, err, prepared)
			}
		}
		world.denyAccount, world.denyTechnical = false, false
		prepared, err := client.Prepare(t3.ctx, "chutes-test-model-27b-low", sidecar.NewId(), &world.ledger.agentId, 1)
		if err != nil || len(prepared.Nonces["first"]) != 2 || world.providerReads != 1 {
			t.Fatalf("prepare with both approvals: %v %+v", err, prepared)
		}
	})
}

// Both the ordinary path and a lost billing answer settle once from the clear usage.
// Neither replay nor recovery is allowed a second send.
func TestComputeTeeInstalledHost(t *testing.T) {
	for _, name := range []string{"ordinary", "recover", "unsigned"} {
		pending := name == "recover"
		t.Run(name, func(t *testing.T) {
			runComputeT3(t, func(t3 *computeT3) {
				world := &computeT3Tee{ledger: newComputeT3Direct(t3), billingPending: pending}
				world.ledger.fund(10_000_000)
				engine, client := world.install(t)
				args := &sidecar.ComputeTeeInvokeTestArgs{Model: "chutes-test-model-27b-low", RequestId: sidecar.NewId(), AgentId: &world.ledger.agentId,
					CatalogVersion: 1, InstanceId: "first", Nonce: "same", MaxInputTokens: 1, MaxOutputTokens: 1, Envelope: []byte("sealed")}
				prepared, err := client.Prepare(t3.ctx, args.Model, args.RequestId, args.AgentId, 1)
				if err != nil || len(prepared.Nonces["first"]) != 2 {
					t.Fatalf("prepare: %v %+v", err, prepared)
				}
				if name == "unsigned" {
					// An unsigned object with the same version, provider and pins cannot
					// authorize a call after the verified policy has been withdrawn.
					verified := world.policy.Load()
					world.policy.Store(&sidecar.ComputePolicy{Version: verified.Version, NotAfterMs: verified.NotAfterMs, Providers: verified.Providers})
					reply, err := client.Invoke(t3.ctx, args)
					var refusal *sidecar.ComputeServiceError
					if !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalCapacity) || reply != nil ||
						world.calls != 0 || t3.queryInt("SELECT held_units FROM compute_usdc_account") != 0 ||
						t3.queryInt("SELECT COUNT(*) FROM compute_tee_grant WHERE dispatched") != 0 {
						t.Fatalf("invoke with withdrawn approval: %v %+v", err, reply)
					}
					return
				}
				reply, err := client.Invoke(t3.ctx, args)
				if world.calls != 1 {
					t.Fatalf("invoke: %d sends, %v %+v", world.calls, err, reply)
				}
				if pending {
					if t3.queryInt(`SELECT held_units FROM compute_usdc_account`) != 8 {
						t.Fatal("lost the reservation before the lookup answered")
					}
					world.billingPending = false
				} else if err != nil || reply.ReadError != nil || string(reply.Answer) != "sealed-answer" || reply.ChargeId == nil ||
					*reply.ChargeId != world.lookup.OpKey || reply.Usage.ChargeNanoUsd != 110 {
					t.Fatalf("settlement: %v %+v", err, reply)
				}
				for range 2 {
					if err := engine.RecoverTeeCharge(t3.ctx, world.lookup.OpKey); err != nil {
						t.Fatal(err)
					}
				}
				for _, nonce := range []string{"same", "second"} {
					args.Nonce = nonce
					repeated, err := client.Invoke(t3.ctx, args)
					if err != nil || repeated.ChargeId != nil || len(repeated.Answer) != 0 || world.calls != 1 {
						t.Fatalf("replay: %d sends, %v %+v", world.calls, err, repeated)
					}
				}
				if t3.queryInt(`SELECT held_units FROM compute_usdc_account`) != 0 ||
					t3.queryInt(`SELECT unreflected_units FROM compute_usdc_account`) != 5 ||
					t3.queryInt(`SELECT COUNT(*) FROM compute_tee_grant WHERE finished IS NOT NULL`) != 1 {
					t.Fatal("missing unique terminal settlement")
				}
			})
		})
	}
}
