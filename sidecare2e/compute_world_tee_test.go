//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M15-01's world: the direct world with a TEE provider beside the direct one. The device's TEE path, evidence
// tunnel, verifier and nonce record, and the broker's TEE routes, tunnel, collateral cache, holds and settlement, are
// the product's own. Outside URnetwork stand FakeTeeEvidence (the CPU vendors and NRAS), FakeTeeService (Chutes, and a
// second TEE provider the policy pins but the broker of this pin does not admit) and FakeTeeAuthority (what a deployment
// supplies at the provider's gate).
//
// The callers reach the broker through a TLS front of its own, since an evidence tunnel upgrades its connection. The
// front is where FakeBrokerFaults makes the broker lie; it is honest until a test sets a fault.

package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/computehost"
)

// What a case may change of the world before it starts.
type teeComputeWorldSettings struct {
	// The instances Chutes lists for the world's model. None names a GPU: the world's policy pins no floor for one
	// (QD-2142), and TEE-11 and TEEP-1 run with them.
	Instances []*computetest.FakeTeeInstanceArgs
	// Its window, and its prices at the provider and in the catalog alike.
	ContextWindow                 int64
	MaxOutput                     int64
	InputMicroUsdPerMillion       int64
	OutputMicroUsdPerMillion      int64
	CachedInputMicroUsdPerMillion int64
	// URnetwork's balance at the provider.
	AccountMicroUsd int64
	// Each network's paid balance.
	FundingNanoUsd int64
	// The ACL document each network's Owner saves once its devices stand; empty saves none. No instance here has custody
	// evidence, and nothing proves where a network is billed, so without the Owner's anonymous_eu every call is refused
	// before it is sealed (QD-2143).
	AclPolicy string
	// The names of further models Chutes serves, each on an instance of its own at the first one's window and prices, and
	// lists after it.
	More []string
	// Whether the catalog lists the model at the second TEE provider too, whose calls the broker does not take.
	SecondListed bool
	// Nil takes the stand-in's own.
	Service *computetest.FakeTeeServiceSettings
	// How long URnetwork's checks of Chutes and its quote stand, after which the broker lists none of its models; nil
	// takes the stand-in's own.
	Authority *computetest.FakeTeeAuthoritySettings
	// The prompt cache each of Chutes' instances keeps; nil has none.
	Cache *computetest.FakePrefixCacheSettings
	// Edit the model's row in the policy before it is signed, and in the catalog; nil leaves each as the world makes it.
	PolicyModel  func(row *sidecar.ComputePolicyModel)
	CatalogModel func(row *protocol.InferCatalogModel)
	// Edits each of More's rows in the catalog, which start as the first model's; nil leaves them so.
	MoreCatalogModel func(row *protocol.InferCatalogModel)
	// The clock the providers, the policy, the broker and the callers' paths read; nil takes one of the world's own,
	// which the callers' TEE paths don't read.
	Clock *directFixtureClock
	// Pays Chutes in gamma (CO-97): the broker signs each request of it by btauth/1 under a spending hotkey of Chutes'
	// own, whose balance there is AccountMicroUsd, and holds no API key. False takes the prepaid fallback.
	Gamma bool
	// The case's own changes to the direct half, each made after the TEE world's. The catalog's models stay the world's.
	Direct  *directComputeExtension
	Timeout time.Duration
}

// Three of Chutes' instances, one far away and one under load, and an account that covers the case's calls.
func defaultTeeComputeWorldSettings() *teeComputeWorldSettings {
	return &teeComputeWorldSettings{
		Instances:     []*computetest.FakeTeeInstanceArgs{{Region: "Finland"}, {LoadHintMilli: 250}, {}},
		ContextWindow: 16384, MaxOutput: 1024,
		InputMicroUsdPerMillion: 1_000_000, OutputMicroUsdPerMillion: 2_000_000, CachedInputMicroUsdPerMillion: 100_000,
		AccountMicroUsd: 10_000_000, FundingNanoUsd: 10_000_000_000,
		AclPolicy: `{"evidenceDefault":["device"],"compute":{"providers":["*"],"anonymous_eu":true}}`,
		Timeout:   5 * time.Minute,
	}
}

const (
	teeWorldModelPart = "sealed-model"
	teeWorldModel     = "chutes-" + teeWorldModelPart + "-off"
	teeWorldModelId   = "11111111-2222-4333-8444-555555555555"
	teeWorldSecondId  = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	teeWorldAccountId = "fixture-tee-account"
	teeWorldUnitId    = "fixture-micro-usd"
)

// Chutes' own id of the further model at index.
func teeWorldMoreModelId(index int) string {
	return fmt.Sprintf("77777777-2222-4333-8444-%012d", index)
}

// The world and its TEE stand-ins.
type teeComputeWorld struct {
	*directComputeWorld
	ledgerWorld *computeLedgerWorld
	teeSettings *teeComputeWorldSettings
	evidence    *computetest.FakeTeeEvidence
	chutes      *computetest.FakeTeeService
	second      *computetest.FakeTeeService
	cache       *computetest.FakePrefixCache
	net         *computetest.FakeEvidenceNet
	authority   *computetest.FakeTeeAuthority
	faults      *computetest.FakeBrokerFaults
	front       *computetest.FakeBrokerFront
	// URnetwork's account at Chutes and its unit, and, paid in gamma, the provider that holds the balance, the hotkey
	// that spends it and the treasury's line for both
	accountId string
	unitId    string
	seller    *computetest.FakeInferenceProvider
	payer     *computetest.FakeBtauthSigner
	treasury  *computeservice.GammaTreasuryConfig
	// the broker's clock, known before the direct world is, which the hotkey's signer holds a nonce to
	signerClock *directFixtureClock
	// the signed policy as the broker verified it, which every broker run reads
	verified atomic.Pointer[sidecar.ComputePolicy]
}

// Starts the stand-ins, then the direct world with them.
func newTeeComputeWorld(t testing.TB, ctx context.Context, ledger *computeLedgerWorld, settings *teeComputeWorldSettings) *teeComputeWorld {
	t.Helper()
	clock := settings.Clock
	if clock == nil {
		clock = &directFixtureClock{}
	}
	world := &teeComputeWorld{ledgerWorld: ledger, teeSettings: settings, signerClock: clock}
	nras, err := url.Parse(sidecar.DefaultAttestSettings().NrasUrl)
	if err != nil {
		t.Fatal(err)
	}
	// where Chutes' adapter reads its gamma service, whatever host the policy pins: a stand-in answers it on this
	// world's own network
	gammaOrigin, err := url.Parse(sidecar.DefaultAttestSettings().ChutesEvidenceUrl)
	if err != nil {
		t.Fatal(err)
	}
	evidenceSettings := computetest.DefaultFakeTeeEvidenceSettings()
	// the broker's tunnel opens NRAS at its one fixed authority
	evidenceSettings.NrasHost = nras.Hostname()
	if world.evidence, err = computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: t.Name(), Clock: clock, Settings: evidenceSettings}); err != nil {
		t.Fatal(err)
	}
	ledger.closes = append(ledger.closes, world.evidence.Close)
	var cache *computetest.FakePrefixCache
	if settings.Cache != nil {
		if cache, err = computetest.NewFakePrefixCache(settings.Cache, clock); err != nil {
			t.Fatal(err)
		}
	}
	serve := func(kind computetest.FakeInferenceProviderKind, slug string, modelId string, instances []*computetest.FakeTeeInstanceArgs, more []string, cache *computetest.FakePrefixCache) (*computetest.FakeInferenceProvider, *computetest.FakeTeeService) {
		provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
			Kind: kind, Seed: t.Name(), Clock: clock, Host: "api." + slug + ".example",
		})
		if err != nil {
			t.Fatal(err)
		}
		ledger.closes = append(ledger.closes, provider.Close)
		gammaHost := ""
		if settings.Gamma && kind == computetest.FakeInferenceProviderChutes {
			gammaHost = gammaOrigin.Hostname()
		}
		models := []*computetest.FakeTeeModel{}
		for index, name := range append([]string{teeWorldModelPart}, more...) {
			model := &computetest.FakeTeeModel{Instances: instances, Model: &computetest.FakeInferenceModel{
				ModelId: modelId, CanonicalModel: name, ContextWindow: settings.ContextWindow, MaxOutput: settings.MaxOutput,
				InputMicroUsdPerMillion: settings.InputMicroUsdPerMillion, OutputMicroUsdPerMillion: settings.OutputMicroUsdPerMillion,
				CachedInputMicroUsdPerMillion: settings.CachedInputMicroUsdPerMillion,
			}}
			if 0 < index {
				model.Instances, model.Model.ModelId = []*computetest.FakeTeeInstanceArgs{{}}, teeWorldMoreModelId(index)
			}
			models = append(models, model)
		}
		service, err := provider.ServeTee(&computetest.FakeTeeServeArgs{
			Settings: settings.Service, Tee: world.evidence, Slug: slug, Cache: cache, GammaHost: gammaHost,
			Models: models,
		})
		if err != nil {
			t.Fatal(err)
		}
		return provider, service
	}
	first, chutes := serve(computetest.FakeInferenceProviderChutes, "chutes", teeWorldModelId, settings.Instances, settings.More, cache)
	other, second := serve(computetest.FakeInferenceProviderTee, "ptest", teeWorldSecondId, []*computetest.FakeTeeInstanceArgs{{}, {}}, nil, nil)
	world.cache = cache
	world.chutes, world.second, world.seller = chutes, second, first
	world.accountId, world.unitId = teeWorldAccountId, teeWorldUnitId
	if settings.Gamma {
		world.openGamma(t)
	}
	if world.authority, err = computetest.NewFakeTeeAuthority(&computetest.FakeTeeAuthorityArgs{
		Settings: settings.Authority, Service: chutes, AccountId: world.accountId, UnitId: world.unitId,
	}); err != nil {
		t.Fatal(err)
	}
	extension := &directComputeExtension{}
	if settings.Direct != nil {
		*extension = *settings.Direct
	}
	extension.settings = teeWorldInTurn(world.configureBroker, extension.settings)
	extension.policy = teeWorldInTurn(func(policy *sidecar.ComputePolicy) {
		world.evidence.ApplyPolicy(policy)
		world.evidence.ApplyGpuPolicy(policy)
		chutes.ApplyPolicy(policy)
		second.ApplyPolicy(policy)
		if settings.PolicyModel != nil {
			settings.PolicyModel(policy.Provider(chutes.Slug()).Models[0])
		}
	}, extension.policy)
	extension.models = func(ctx context.Context, direct *directComputeWorld) []*protocol.InferCatalogModel {
		// the direct provider's hosts are known only now, before the first broker that reaches providers starts
		servers := []computetest.FakeHostServer{world.evidence, direct.provider, first, other}
		for _, seller := range direct.sellers {
			servers = append(servers, seller.provider)
		}
		world.net = computetest.NewFakeEvidenceNet(servers...)
		return world.openProvider(ctx, direct)
	}
	extension.deps = teeWorldInTurn(world.addBrokerDeps, extension.deps)
	if settings.SecondListed {
		// no build has an adapter or a gate for the second provider: its gate is taken as passed, and Chutes' stays its own
		extension.engine = teeWorldInTurn(func(engine *computeservice.ComputeEngine) {
			engine.SetCatalogTeeEligibility(func(ctx context.Context, policy *sidecar.ComputePolicy, provider *sidecar.ComputePolicyProvider) time.Time {
				if provider.Id == second.Slug() {
					return policy.NotAfter()
				}
				return engine.ChutesUsdcGateUntil(ctx, policy, provider)
			})
		}, extension.engine)
	}
	extension.caller = teeWorldInTurn(func(args *sidecar.EnrolledDirectInferTestArgs) {
		args.BrokerHttp = world.front.HttpClient()
		args.Tee = &sidecar.EnrolledTeeInferTestArgs{
			EvidenceRoots: world.net.RootCAs(), Settings: world.evidence.AttestSettings(), TunnelHttp: args.BrokerHttp,
		}
		if settings.Clock != nil {
			args.Clock, args.Tee.Clock = clock, clock
		}
	}, extension.caller)
	world.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, ledger, clock, extension)
	origin, err := url.Parse(ledger.origin)
	if err != nil {
		t.Fatal(err)
	}
	if world.faults, err = computetest.NewFakeBrokerFaults(&computetest.FakeBrokerFaultsArgs{
		Seed: t.Name(), PlainUrl: "https://" + chutes.PlainHost() + "/v1/chat/completions", PlainHttp: world.net.HttpClient(),
	}); err != nil {
		t.Fatal(err)
	}
	served, err := ledger.T3().Api().WithFaults(worldBlockComputeLedger, http.HandlerFunc(world.serveBlock))
	if err != nil {
		t.Fatal(err)
	}
	if world.front, err = world.faults.Serve(origin.Hostname(), served); err != nil {
		t.Fatal(err)
	}
	ledger.closes = append(ledger.closes, world.front.Close)
	return world
}

// Calls first, then second where there is one.
func teeWorldInTurn[T any](first func(T), second func(T)) func(T) {
	return func(value T) {
		first(value)
		if second != nil {
			second(value)
		}
	}
}

// The lb in front of the compute block, for a request that reached the front from the world's one client address.
func (self *teeComputeWorld) serveBlock(writer http.ResponseWriter, request *http.Request) {
	request.RemoteAddr = self.t3.Api().Settings().RemoteAddr
	(&worldLb{block: self.Block(worldBlockComputeLedger)}).ServeHTTP(writer, request)
}

// Gives URnetwork a spending hotkey of Chutes' own, trusted and funded there, and the treasury's line for it.
func (self *teeComputeWorld) openGamma(t testing.TB) {
	t.Helper()
	self.payer = computetest.NewFakeBtauthSigner(t.Name(), "chutes spending hotkey")
	self.accountId, self.unitId = self.payer.Hotkey(), computeservice.ComputeChutesGammaUnit
	self.seller.Trust(self.payer)
	self.seller.SetBalance(self.payer.Hotkey(), self.teeSettings.AccountMicroUsd)
	treasury, err := computeservice.ParseGammaTreasuryConfig(fmt.Appendf(nil, `mint_coldkey: %s
providers:
  chutes:
    method: gamma
    netuid: 64
    service_hotkey: %s
    api_key_hotkey: %s
    floor_usd: 200
`, computetest.NewFakeBtauthSigner(t.Name(), "mint coldkey").Hotkey(), self.seller.ReceiverHotkey(), self.payer.Hotkey()), nil)
	if err != nil {
		t.Fatal(err)
	}
	self.treasury = treasury
}

// The broker's spending hotkeys, Chutes' beside the direct world's.
type teeWorldHotkeys struct {
	computeservice.ComputeHotkeySigner
	// The signer the compute block builds from its vault's key file, which holds Chutes' alone here, and treasury.
	chutes *computeservice.GammaHotkeySigner
}

// The broker's hotkeys with Chutes' own signer beside them, which reads its seed as it does on a host.
func newTeeWorldHotkeys(deps *computeservice.ComputeEngineDeps, payer *computetest.FakeBtauthSigner, treasury *computeservice.GammaTreasuryConfig, clock sidecar.Clock) (*teeWorldHotkeys, error) {
	chutes, err := computehost.NewGammaSigner(&computehost.GammaSignerArgs{
		Policy: deps.Policy, NonceMaxSkew: computeservice.DefaultComputeBrokerSettings().DirectNonceMaxSkew, Clock: clock,
		Config: func() (*computeservice.GammaTreasuryConfig, error) { return treasury, nil },
		SecretFile: func(name string) ([]byte, error) {
			if name != computehost.HostGammaSignerFileName {
				return nil, fmt.Errorf("the signer asked for %s", name)
			}
			return fmt.Appendf(nil, "providers:\n  chutes: {scheme: %s, seed: \"0x%x\"}\n", payer.Scheme(), payer.Seed()), nil
		},
	})
	if err != nil {
		return nil, err
	}
	return &teeWorldHotkeys{ComputeHotkeySigner: deps.HotkeySigner, chutes: chutes}, nil
}

// Chutes' hotkey is the treasury's.
func (self *teeWorldHotkeys) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	if provider != computeservice.ComputeProviderIdChutes {
		return self.ComputeHotkeySigner.Hotkey(provider)
	}
	return self.chutes.Hotkey(provider)
}

// The world sets no limits on Chutes' account.
func (self *teeWorldHotkeys) Permit(ctx context.Context, provider computeservice.ComputeProviderId, spend computeservice.ComputeHotkeySpend) error {
	if provider != computeservice.ComputeProviderIdChutes {
		return self.ComputeHotkeySigner.Permit(ctx, provider, spend)
	}
	return ctx.Err()
}

// Chutes' signature is by the treasury's key.
func (self *teeWorldHotkeys) SignBtauth(ctx context.Context, provider computeservice.ComputeProviderId, message []byte, spend *computeservice.ComputeHotkeySpend) ([]byte, error) {
	if provider != computeservice.ComputeProviderIdChutes {
		return self.ComputeHotkeySigner.SignBtauth(ctx, provider, message, spend)
	}
	return self.chutes.SignBtauth(ctx, provider, message)
}

// Enables Chutes' adapter, and points the collateral cache at the stand-in vendors.
func (self *teeComputeWorld) configureBroker(settings *computeservice.ComputeEngineSettings) {
	settings.Providers.ProviderEnvironments[computeservice.ComputeProviderIdChutes] = []string{settings.Providers.Environment}
	settings.Providers.Chutes = computeservice.DefaultComputeChutesProviderSettings()
	settings.Providers.Chutes.Gamma, settings.Providers.Chutes.UsdcFallback = self.treasury, self.treasury == nil
	settings.Providers.Chutes.Tee.InvocationIdHeader = self.chutes.Settings().InvocationIdHeader
	settings.Collateral = computeservice.DefaultComputeCollateralSettings()
	settings.Collateral.Attest = self.evidence.AttestSettings()
}

// Passes the provider's gate, reads URnetwork's balance there, and gives the model's catalog row.
func (self *teeComputeWorld) openProvider(ctx context.Context, direct *directComputeWorld) []*protocol.InferCatalogModel {
	t := direct.t
	t.Helper()
	verifier, err := direct.fakePolicy.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifier.Verify(direct.policy.Document, direct.policy.Signature, direct.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	self.verified.Store(verified)
	db, err := direct.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
	if _, err := computeservice.NewComputeProviderStore(db, direct.settings.Providers).RecordGate(ctx, computeservice.ComputeProviderIdChutes,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "fixture operator", Evidence: "FakeTeeAuthority"}, direct.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if self.payer == nil {
		self.readAccount(ctx, direct, self.teeSettings.AccountMicroUsd)
	}
	line := verified.Provider(self.chutes.Slug())
	row := &protocol.InferCatalogModel{
		Provider: self.chutes.Slug(), Model: teeWorldModelPart, ProviderModelId: teeWorldModelId,
		Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(line.Label), ServingCodeUnmeasured: true,
		Efforts: []string{"off"}, DefaultEffort: "off", Modalities: []string{"text"},
		ContextWindow: self.teeSettings.ContextWindow, MaxOutput: self.teeSettings.MaxOutput,
		InputNanoUsdPerMillion:       1000 * self.teeSettings.InputMicroUsdPerMillion,
		OutputNanoUsdPerMillion:      1000 * self.teeSettings.OutputMicroUsdPerMillion,
		CachedInputNanoUsdPerMillion: 1000 * self.teeSettings.CachedInputMicroUsdPerMillion,
	}
	if self.teeSettings.CatalogModel != nil {
		self.teeSettings.CatalogModel(row)
	}
	models := []*protocol.InferCatalogModel{row}
	for index, name := range self.teeSettings.More {
		further := proto.Clone(row).(*protocol.InferCatalogModel)
		further.Model, further.ProviderModelId = name, teeWorldMoreModelId(index+1)
		if self.teeSettings.MoreCatalogModel != nil {
			self.teeSettings.MoreCatalogModel(further)
		}
		models = append(models, further)
	}
	if self.teeSettings.SecondListed {
		second := proto.Clone(row).(*protocol.InferCatalogModel)
		second.Provider, second.ProviderModelId = self.second.Slug(), teeWorldSecondId
		models = append(models, second)
	}
	return models
}

// Records a read of URnetwork's prepaid balance at the provider. The block reads one of gamma itself (awaitAccountRead).
func (self *teeComputeWorld) readAccount(ctx context.Context, direct *directComputeWorld, microUsd int64) {
	direct.t.Helper()
	account := computemodel.ComputeUsdcAccountRef{
		Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: self.accountId, UnitId: self.unitId,
	}
	if err := computemodel.ComputeUsdcObserveBalance(direct.env, ctx, account, computemodel.ComputeUsdcBalance{Units: microUsd, ReadTime: direct.clock.Now()}, nil); err != nil {
		direct.t.Fatal(err)
	}
}

// URnetwork's account at the provider as the broker keeps it, in the account's units.
type teeWorldAccount struct {
	balanceUnits int64
	// zero where no balance was read
	readTime         time.Time
	heldUnits        int64
	unreflectedUnits int64
}

// The provider's account as the ledger has it.
func (self *teeComputeWorld) account(ctx context.Context) (*teeWorldAccount, error) {
	db, err := self.env.Db()
	if err != nil {
		return nil, err
	}
	account := &teeWorldAccount{}
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `
			SELECT coalesce(balance_units, 0), balance_read_time, held_units, unreflected_units
			FROM compute_usdc_account WHERE account_id = $1 AND unit_id = $2`, self.accountId, self.unitId)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var readTime *time.Time
			if err := rows.Scan(&account.balanceUnits, &readTime, &account.heldUnits, &account.unreflectedUnits); err != nil {
				return err
			}
			if readTime != nil {
				account.readTime = *readTime
			}
		}
		return rows.Err()
	})
	return account, err
}

// Starts the compute block again, as a deploy does, which reads the account's balance before its first hour, and waits
// for that read and for the callers' projections.
func (self *teeComputeWorld) restartAndRead(ctx context.Context, callers ...*directComputeCaller) {
	self.t.Helper()
	from := self.clock.Now()
	self.restartBlock(worldBlockComputeLedger)
	self.awaitBroker(ctx)
	self.awaitAccountRead(ctx, from)
	for _, caller := range callers {
		self.awaitCaller(ctx, caller.device)
	}
}

// Waits until the block read the account's balance at from or later.
func (self *teeComputeWorld) awaitAccountRead(ctx context.Context, from time.Time) {
	self.t.Helper()
	awaitPassiveVaultT3(self.t, ctx, "the block's read of its balance at the provider", func(ctx context.Context) (bool, error) {
		account, err := self.account(ctx)
		// the store keeps microseconds
		return err == nil && !account.readTime.IsZero() && !account.readTime.Before(from.Truncate(time.Microsecond)), err
	})
}

// The TEE installation and its reach, over the direct fixture's dependencies.
func (self *teeComputeWorld) addBrokerDeps(deps *computeservice.ComputeEngineDeps) {
	deps.Policy = self.verified.Load
	deps.ProviderHttpClient = self.net.HttpClient()
	deps.CollateralHttpClient = self.net.HttpClient()
	deps.TunnelDialer = self.net
	account := computeservice.DefaultComputeChutesUsdcSettings()
	account.AccountId, account.UnitId = self.accountId, self.unitId
	deps.Tee = &computeservice.ComputeTeeInstallation{Account: account, Authority: self.authority, Ledger: self.ledgerWorld.settings}
	if self.payer != nil {
		hotkeys, err := newTeeWorldHotkeys(deps, self.payer, self.treasury, self.signerClock)
		if err != nil {
			self.ledgerWorld.t.Errorf("the block's signer of Chutes' hotkey: %v", err)
			return
		}
		deps.HotkeySigner = hotkeys
		// the charges and the providers' ledger, which the block's hourly read of the balance needs
		deps.GroupLinked = func(group computeservice.ComputeMigrationGroup) bool {
			return group == computeservice.ComputeMigrationGroupC1 || group == computeservice.ComputeMigrationGroupC2
		}
		// and no API key, so nothing can fall back to one
		return
	}
	directFile := deps.SecretFile
	deps.SecretFile = func(name string) ([]byte, error) {
		contents, err := directFile(name)
		if err == nil && name == computeservice.ComputeProvidersSecretFileName {
			contents = fmt.Appendf(contents, "chutes:\n  api_key: %s\n", self.chutes.ApiKey())
		}
		return contents, err
	}
}

// Enrolls a member's devices, funded, each with the TEE path beside the direct one.
func (self *teeComputeWorld) addTeeCallers(ctx context.Context, name string, count int) []*directComputeCaller {
	self.t.Helper()
	callers := self.addCallersWithFunding(ctx, name, count, self.teeSettings.FundingNanoUsd)
	if self.teeSettings.AclPolicy == "" {
		return callers
	}
	network := &WorldNetwork{T3Network: callers[0].device.Network}
	for _, caller := range callers {
		network.Clients = append(network.Clients, caller.device)
	}
	if _, err := self.SaveAclPolicy(ctx, network, network.Owner(), self.teeSettings.AclPolicy); err != nil {
		self.t.Fatalf("save the Owner's compute policy: %v", err)
	}
	for _, caller := range callers {
		self.awaitCaller(ctx, caller.device)
	}
	return callers
}

// One plain question to the world's TEE model.
func teeWorldRequest(prompt string) *sidecar.InferRequest {
	return &sidecar.InferRequest{
		Model: teeWorldModel,
		Messages: []*sidecar.InferMessage{{
			Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: prompt}},
		}},
	}
}

// Settles every operation bound so far, as the broker's recovery does for a call whose device left before its charge.
func (self *teeComputeWorld) recoverCharges(ctx context.Context) {
	self.t.Helper()
	for _, lookup := range self.authority.Bound() {
		if err := self.engine.RecoverTeeCharge(ctx, lookup.OpKey); err != nil {
			self.t.Fatalf("recover the charge of operation %s: %v", lookup.OpKey, err)
		}
	}
}

// Whether nothing of a call left the device but the evidence read and the prepare: no sealed request reached the broker,
// no provider took a call on any route, and nothing is held.
func (self *teeComputeWorld) requireNothingSent(ctx context.Context, caller *directComputeCaller, sealedCount int, what string) {
	self.t.Helper()
	if len(self.faults.Envelopes()) != sealedCount || len(self.chutes.Calls()) != sealedCount || len(self.second.Calls()) != 0 ||
		len(self.chutes.PlainRequests()) != 0 || len(self.second.PlainRequests()) != 0 || len(self.provider.Calls()) != 0 || self.authorizeCount.Load() != 0 {
		self.t.Fatalf("%s: %d sealed requests, want %d; %d calls at the provider, %d outside its TEE, %d at the direct provider", what,
			len(self.faults.Envelopes()), sealedCount, len(self.chutes.Calls()), len(self.chutes.PlainRequests()), len(self.provider.Calls()))
	}
	self.heldDirect(ctx, caller, 0)
}

// Binds the member replica of each caller's record, and gives the first's record and the last's reader. The first's
// record reads its vault's head before any run: a run whose first entries wait in the spool records no model call at all.
func (self *teeComputeWorld) bindRecords(callers []*directComputeCaller) (*sidecar.SidecarRecord, *sidecar.RecordReader) {
	self.t.Helper()
	records := make([]*sidecar.SidecarRecord, 0, len(callers))
	for _, caller := range callers {
		running := caller.device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			self.t.Fatal(err)
		}
		records = append(records, record)
	}
	if err := records[0].PrepareDirectWrites(self.t.Context()); err != nil {
		self.t.Fatal(err)
	}
	return records[0], records[len(records)-1].Reader()
}

// Runs one case in a TEE world of its own.
func runTeeComputeCase(t *testing.T, settings *teeComputeWorldSettings, run func(context.Context, *teeComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		world := newTeeComputeWorld(t, ctx, ledger, settings)
		defer func() {
			if t.Failed() {
				world.logCalls()
			}
		}()
		run(ctx, world)
	})
}

// Logs how far each call came at every stand-in, for a case that failed: ids, counts and errors, no content.
func (self *teeComputeWorld) logCalls() {
	asked := map[string]int{}
	for _, name := range self.authority.Calls() {
		asked[name]++
	}
	self.t.Logf("TEE world: %d instance lists, %d evidence reads, prepared %v, %d envelopes, %d calls, %d turns left, the authority asked %v",
		len(self.chutes.ListReads()), len(self.chutes.EvidenceReads()), self.faults.PreparedCounts(), len(self.faults.Envelopes()),
		len(self.chutes.Calls()), self.chutes.Remaining(), asked)
	for _, refusal := range self.chutes.Refusals() {
		self.t.Logf("TEE world: the provider refused: %+v", *refusal)
	}
	for _, call := range self.net.Calls() {
		if call.Err != nil {
			self.t.Logf("TEE world: %s was not reached: %v", call.Host, call.Err)
		}
	}
	for index, call := range self.chutes.Calls() {
		self.t.Logf("TEE world: call %d at %s: %v", index, call.InstanceId, call.Err)
	}
}
