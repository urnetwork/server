//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_compute_test.go -- models, their catalog and prepaid credit in the server of the journeys
// (alone_world_test.go). The compute block is the one that a release runs (computehost.RunHost) on the server's own stores.
// Around it stands the internet as the journeys' container has it (its /etc/hosts): each outside service at its own name
// on port 443, under an authority that the container trusts as a device trusts its platform's:
//
//	apt.ur.io                                    the signed policy and its tickets, signed by the build machine's key of
//	                                             testdata/store5/attest_policy_builder_keys.txt, which the programs are built with
//	api.chutes.ai                                the private model's provider (alone_world_model_test.go)
//	*.trustedservices.intel.com, kdsintf.amd.com the chip makers' lists for its evidence
//	cathedral.journeys.dev                       the seller of our cloud computers (alone_world_computers_test.go)
//	inference.journeys.dev                       a company's service for a person's own key
//	engy.journeys.dev                            a company whose model runs in no verified hardware (alone_world_direct_test.go)
//	feedback.store-five.example                  our own support service (alone_world_rest_test.go)
//	api.stripe.com                               the card company (alone_world_money_test.go)
//
// What the apps themselves reach there, web search among it, is in alone_world_mail_test.go.
//
// No real service is ever reached: the container's network is its own loopback.

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/releasesig"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
)

// Set where the container has the internet's names and port 443 for this server; without it there are no models.
const aloneWorldInternetEnv = "URNETWORK_ALONE_WORLD_INTERNET"

const (
	// What the policy's keys are drawn from: the committed public keys belong to it.
	alonePolicySeed    = "urnetwork journeys of one app"
	aloneKeyHost       = "inference.journeys.dev"
	aloneChutesKey     = "journeys-provider-key"
	aloneChutesAccount = "journeys-account"
	aloneChutesUnit    = "journeys-nano-usd"
)

// The chip makers' hosts, as the broker asks them (AttestSettings).
var aloneChipHosts = []string{"api.trustedservices.intel.com", "certificates.trustedservices.intel.com", "kdsintf.amd.com"}

// Where these names stand: in no reserved range, since an app and the broker call no private address for a model. The container
// has it on its loopback.
const aloneServicesAddress = "11.22.33.45"

// Every outside name of the container's /etc/hosts.
func aloneServiceNames() []string {
	return append([]string{"apt.ur.io", aloneModelHost, aloneKeyHost, aloneDirectHost, aloneSupportHost, aloneComputersHost, aloneCardHost, aloneAppStoreHost, aloneAppStoreSandboxHost, aloneAuthorityHost, aloneXHost,
		aloneReleasesHost, aloneReleaseAssetsHost, alonePackagesHost},
		aloneChipHosts...)
}

// The outside services by name.
type aloneServices struct {
	services map[string]http.Handler
	// every authority the container trusts, as its platform's store
	trustPath string
}

// The handler of a name that several of the world's parts serve, each its own paths.
func (self *aloneServices) mux(name string) *http.ServeMux {
	mux, _ := self.services[name].(*http.ServeMux)
	if mux == nil {
		mux = http.NewServeMux()
		self.services[name] = mux
	}
	return mux
}

// Serves the named services on port 443 and makes their authority one that this process trusts too. Called before
// anything reads the platform's roots.
func newAloneServices(t testing.TB, directory string) *aloneServices {
	t.Helper()
	self := &aloneServices{services: map[string]http.Handler{}, trustPath: filepath.Join(directory, "platform-trust.pem")}
	// the core takes no weaker key from a service of ours, as apt.ur.io is (sidecar service_tls.go)
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "journeys' internet"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(platformCertificateTime), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDer, err := x509.CreateCertificate(rand.Reader, root, root, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter, DNSNames: append(aloneServiceNames(), alonePlanHosts...),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDer, err := x509.CreateCertificate(rand.Reader, leaf, root, leafKey.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self.trustPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDer}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", self.trustPath)
	certificate := tls.Certificate{Certificate: [][]byte{leafDer, rootDer}, PrivateKey: leafKey}
	listeners := []net.Listener{}
	// exact addresses, since other services of the internet stand on port 443 of others (alone_world_mail_test.go)
	for _, address := range []string{"127.0.0.1", aloneServicesAddress} {
		listener, err := tls.Listen("tcp4", net.JoinHostPort(address, "443"),
			&tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, Certificates: []tls.Certificate{certificate}})
		if err != nil {
			t.Fatalf("the container gives no port 443 at %s: %v", address, err)
		}
		listeners = append(listeners, listener)
	}
	service := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handler := self.services[strings.TrimSuffix(r.Host, ":443")]; handler != nil {
			handler.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})}
	for _, listener := range listeners {
		go service.Serve(listener)
	}
	t.Cleanup(func() { service.Close() })
	return self
}

// Adds the platform's own authority of the server's services to the trust store.
func (self *aloneServices) trust(t testing.TB, caPath string) {
	t.Helper()
	added, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	have, err := os.ReadFile(self.trustPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self.trustPath, append(have, added...), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Models, credit and the block that sells them.
type aloneCompute struct {
	world     *World
	env       *core.Env
	model     *aloneModel
	keys      *aloneKeyService
	provider  *alonePrivateProvider
	direct    *aloneDirect
	computers *aloneComputers
	search    *aloneSearch
	policy    *sidecar.ComputePolicy
	ledger    *computemodel.ComputeLedgerSettings
	plan      *alonePlan
}

func aloneComputeSettings(settings *WorldSettings) {
	configureComputeLedgerWorld(settings, "")
}

// Puts the block, its catalog and the outside services on world, on the wall clock.
func newAloneCompute(t testing.TB, ctx context.Context, world *World, internet *aloneServices) *aloneCompute {
	t.Helper()
	self := &aloneCompute{world: world, model: newAloneModel(), computers: newAloneComputers(internet), search: newAloneSearch(t),
		ledger: computemodel.DefaultComputeLedgerSettings()}
	self.keys = &aloneKeyService{model: self.model, keys: map[string]string{}}
	self.direct = newAloneDirect(t, self.model)
	chip := self.addProvider(t, internet)
	internet.services[aloneKeyHost], internet.services[aloneDirectHost] = self.keys, self.direct
	self.servePolicy(t, chip, internet)
	self.attach(t)
	self.plan = newAlonePlan(t, self.model, self.policy, internet)
	self.publish(t, ctx)
	self.search.start(t, world, self.db(t), self.policy)
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start compute: %v", err)
	}
	return self
}

// The provider of private models, and the chip makers behind it.
func (self *aloneCompute) addProvider(t testing.TB, internet *aloneServices) *computetest.FakeTeeEvidence {
	t.Helper()
	chipSettings := computetest.DefaultFakeTeeEvidenceSettings()
	chipSettings.IntelPcsHost, chipSettings.IntelCertificatesHost, chipSettings.AmdKdsHost = aloneChipHosts[0], aloneChipHosts[1], aloneChipHosts[2]
	chip, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: alonePolicySeed, Settings: chipSettings, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chip.Close)
	if self.provider, err = newAlonePrivateProvider(self.model, chip, aloneChutesKey); err != nil {
		t.Fatal(err)
	}
	for _, name := range aloneChipHosts {
		internet.services[name] = &httputil.ReverseProxy{Transport: chip.HttpClient().Transport, Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "https", name
		}}
	}
	internet.services[aloneModelHost] = self.provider
	return chip
}

// The build machine's public keys, which the journeys' programs are built with in the place of attest_policy_builder_keys.txt.
const alonePolicyKeysPath = "testdata/alone/attest_policy_builder_keys.txt"

// The keys of the programs are those that sign here.
func TestAloneWorldPolicyIsTheAppsPolicy(t *testing.T) {
	signer, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: alonePolicySeed, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	builder, want := signer.Keys().Builder, ""
	for _, key := range []struct {
		kind   string
		public []byte
	}{{releasesig.Ed25519Name, builder.Ed25519.Public().(ed25519.PublicKey)}, {releasesig.MlDsa87Name, builder.MlDsa87.PublicKey().Bytes()}} {
		want += fmt.Sprintf("policy %s %s %s\n", key.kind, releasesig.KeyId(key.kind, key.public), base64.StdEncoding.EncodeToString(key.public))
	}
	held, err := os.ReadFile(alonePolicyKeysPath)
	if err != nil || string(held) != want {
		t.Fatalf("%s is another build machine's (%v); it has to hold:\n%s", alonePolicyKeysPath, err, want)
	}
}

// What the first release's policy says of the companies a person can choose: its texts, its plans, the page of the privacy
// tiers, and the tier of each company that document names.
func alonePolicyRelease(t testing.TB, document *sidecar.ComputePolicy) {
	t.Helper()
	named, since := map[string]bool{"key:custom": true}, document.Disclosures[0].SinceMs
	for _, disclosure := range document.Disclosures {
		named[disclosure.Id] = true
	}
	for _, name := range []string{"compute-policy-first.json", "compute-policy-tiers.json"} {
		encoded, err := os.ReadFile("../../factury/release/" + name)
		if err != nil {
			t.Fatal(err)
		}
		release := &struct {
			Disclosures []struct {
				Disclosure *sidecar.ComputePolicyDisclosure `json:"disclosure"`
			} `json:"disclosures"`
			Plans json.RawMessage              `json:"plans"`
			Tiers []*sidecar.ComputePolicyTier `json:"tiers"`
		}{}
		if err := json.Unmarshal(encoded, release); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, each := range release.Disclosures {
			if !named[each.Disclosure.Id] {
				named[each.Disclosure.Id] = true
				each.Disclosure.SinceMs = since
				document.Disclosures = append(document.Disclosures, each.Disclosure)
			}
		}
		if 0 < len(release.Plans) {
			document.Plans = release.Plans
		}
		for _, tier := range release.Tiers {
			if named[tier.Id] {
				tier.SinceMs = since
				document.Tiers = append(document.Tiers, tier)
			}
		}
	}
}

// Each release carries the policy current at its build (DESIGN-COMPUTE 5.4), and the journeys' programs carry the first. The world serves
// the next, which a device fetches with its first remote work.
const (
	aloneReleasePolicyVersion = 1
	aloneServedPolicyVersion  = 2
)

// Where TestAloneReleasePolicy writes the policy that the journeys' programs are built with.
const aloneReleasePolicyEnv = "URNETWORK_ALONE_RELEASE_POLICY"

// Not a check: the build of the journeys' programs has their policy from it, as a release has its own from the build machine.
func TestAloneReleasePolicy(t *testing.T) {
	directory := os.Getenv(aloneReleasePolicyEnv)
	if directory == "" {
		t.Skip("the build of the journeys' programs sets " + aloneReleasePolicyEnv)
	}
	internet := &aloneServices{services: map[string]http.Handler{}}
	self := &aloneCompute{model: newAloneModel(), computers: newAloneComputers(internet), search: newAloneSearch(t)}
	self.direct = newAloneDirect(t, self.model)
	_, signed := self.signPolicy(t, self.addProvider(t, internet), aloneReleasePolicyVersion)
	for name, body := range map[string][]byte{"compute-policy.json": signed.Document, "compute-policy.json.sig": signed.Signature} {
		if err := os.WriteFile(filepath.Join(directory, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The policy of version, signed as the build machine does.
func (self *aloneCompute) signPolicy(t testing.TB, chip *computetest.FakeTeeEvidence, version uint64) (*computetest.FakeComputePolicy, *computetest.FakeSignedPolicy) {
	t.Helper()
	signer, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: alonePolicySeed, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	document := signer.NewPolicy(version)
	chip.ApplyPolicy(document)
	self.provider.policy(document.Provider("chutes"))
	// the one company without verified hardware here
	document.Direct.Providers = []*sidecar.ComputePolicyDirect{self.direct.provider.PolicyDirect()}
	document.Support = aloneSupportPolicy()
	self.computers.policy(t, document, signer.Disclosure("enclave:"+sidecar.EnclaveProviderCathedral, 2, time.UnixMilli(document.Disclosures[0].SinceMs)))
	aloneCloudPolicy(t, chip, signer, document)
	alonePolicyRelease(t, document)
	alonePlanPolicy(t, document)
	self.search.policy(t, document)
	aloneServicePolicy(t, document, signer.Disclosure("connect:"+aloneServiceId, 1, time.UnixMilli(document.Disclosures[0].SinceMs)))
	signed, err := signer.Sign(document, computetest.FakePolicySignerBuilder)
	if err != nil {
		t.Fatal(err)
	}
	return signer, signed
}

// Signs the policy and today's ticket, and serves both where a release's are.
func (self *aloneCompute) servePolicy(t testing.TB, chip *computetest.FakeTeeEvidence, internet *aloneServices) {
	t.Helper()
	signer, signed := self.signPolicy(t, chip, aloneServedPolicyVersion)
	serveAloneCloudRelease(t, chip, internet)
	verifier, err := signer.Verifier(false)
	if err != nil {
		t.Fatal(err)
	}
	if self.policy, err = verifier.Verify(signed.Document, signed.Signature, time.Now()); err != nil {
		t.Fatal(err)
	}
	batch, err := signer.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true, Signer: computetest.FakePolicySignerBuilder,
		Expires: time.Now().Add(sidecar.DefaultAttestSettings().BuilderTicketBatchMaxLifetime)})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{sidecar.ComputePolicyFileName(signed.Version): signed.Document, sidecar.ComputePolicySignatureFileName(signed.Version): signed.Signature}
	for _, ticket := range batch.Tickets {
		files[sidecar.ComputePolicyTicketFileName(ticket.Day())] = ticket.File
	}
	base, err := url.Parse(sidecar.DefaultAttestSettings().FetchBaseUrls[0])
	if err != nil {
		t.Fatal(err)
	}
	internet.services[base.Host] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, found := strings.CutPrefix(path.Clean(r.URL.Path), base.Path+"/")
		if body := files[name]; found && body != nil {
			w.Write(body)
			return
		}
		http.NotFound(w, r)
	})
}

// The API's side of compute over the same stores as the block, and the block itself.
func (self *aloneCompute) attach(t testing.TB) {
	t.Helper()
	world := self.world
	apiHost := sidecarhost.NewServiceHost(world.t3.Context(), &sidecarhost.ServiceHostOptions{Postgres: true, Blobs: world.clusters(), ServiceTokens: world.t3.ServiceTokens()})
	env, err := core.NewProcessEnv("api", apiHost)
	if err != nil {
		t.Fatal(err)
	}
	self.env, self.computers.env = env, env
	previous := operator.GlobalEnv()
	operator.SetGlobalEnv(env)
	world.closes = append(world.closes, func() { operator.SetGlobalEnv(previous) })
	for _, part := range controller.ApiRoutesInstallParts(apiHost, &controller.ApiRoutesInstallDeps{
		Clusters: func(context.Context) (sidecar.BlobStore, func(), error) { return world.clusters(), func() {}, nil }}) {
		if part.Name == controller.InstallPartApiAuthorization {
			world.closes = append(world.closes, part.Install(world.t3.Context()))
			break
		}
	}
	if controller.ApiAuthorizationCache() == nil {
		t.Fatal("the API process did not install its authorization cache")
	}
	world.blocks = append(world.blocks, &worldBlock{world: world, name: worldBlockComputeLedger, service: worldBlockComputeLedger, run: self.run})
}

func (self *aloneCompute) run(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	settings := computehost.DefaultHostSettings()
	settings.Compute.Providers.Environment = "local"
	settings.Compute.Providers.ProviderEnvironments[computeservice.ComputeProviderIdChutes] = []string{"local"}
	settings.Compute.Providers.ProviderEnvironments[computeservice.ComputeProviderIdCathedral] = []string{"local"}
	settings.Compute.Providers.ProviderEnvironments[aloneDirectProvider] = []string{"local"}
	chutes := computeservice.DefaultComputeChutesProviderSettings()
	chutes.UsdcFallback = true
	chutes.Tee.Usage = computeservice.ComputeChutesUsageStream
	settings.Compute.Providers.Chutes = chutes
	account := computeservice.DefaultComputeChutesUsdcSettings()
	account.AccountId, account.UnitId, account.BalanceMaxAge = aloneChutesAccount, aloneChutesUnit, 2*aloneWorldTimeout
	// who may call is the released host's own answer: a network whose plan keeps its own storage has its log on its device, not here
	return computehost.RunHost(ctx, settings, &computehost.HostDeps{
		Clusters: self.world.clusters(),
		Env:      self.env,
		Policy:   func() *sidecar.ComputePolicy { return self.policy },
		Tee: &computeservice.ComputeTeeInstallation{Account: account, Ledger: self.ledger,
			Authority: &aloneChutesBill{bills: map[sidecar.Id]computeservice.ComputeTeeBill{}}},
		RegionLookup: aloneRegion{},
		HotkeySigner: self.direct.signer,
		SecretFile: func(name string) ([]byte, error) {
			if name == computeservice.ComputeProvidersSecretFileName {
				return []byte("chutes:\n  api_key: " + aloneChutesKey + "\n" + self.direct.credentials() + self.computers.credentials()), nil
			}
			if name == computeservice.ComputeSettlementKeySecretFileName {
				return self.direct.settlementKeyFile(), nil
			}
			if name == computeservice.ComputeSearchSignerClientFileName {
				return slices.Clone(self.search.clientFile), nil
			}
			return nil, fmt.Errorf("the journeys' server has no %s", name)
		},
		// the second Redis is the test stack's one, which keeps nothing
		AdmissionsRedis: sidecarhost.NewRedis(nil),
		AdmissionsPersistence: func(context.Context) (*computeservice.ComputeRedisPersistence, error) {
			return &computeservice.ComputeRedisPersistence{}, nil
		},
		ServiceTokens:  self.world.t3.ServiceTokens(),
		StatusListener: listeners.status,
		WarpStatus:     &router.WarpStatusState{},
	}, 0)
}

func (self *aloneCompute) db(t testing.TB) operator.Db {
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// Publishes the models, web search and what they cost, and opens the providers' gates as an operator does.
func (self *aloneCompute) publish(t testing.TB, ctx context.Context) {
	t.Helper()
	db, now := self.db(t), time.Now().UTC().Truncate(time.Millisecond)
	gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
	if _, err := computeservice.NewComputeProviderStore(db, nil).RecordGate(ctx, computeservice.ComputeProviderIdChutes,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "journeys"}, now); err != nil {
		t.Fatal(err)
	}
	self.computers.publish(t, ctx, db, now)
	account := computemodel.ComputeUsdcAccountRef{Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: aloneChutesAccount, UnitId: aloneChutesUnit}
	if err := computemodel.ComputeUsdcObserveBalance(self.env, ctx, account, computemodel.ComputeUsdcBalance{Units: 1_000_000_000_000_000, ReadTime: now}, nil); err != nil {
		t.Fatal(err)
	}
	direct, exposures := self.direct.publish(t, ctx, db, now)
	if err := computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{Version: 1, PublishedTime: now, ExposureTime: now, Exposures: exposures,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Sections: self.search.publish(t, ctx, db, now, self.ledger), Models: []*protocol.InferCatalogModel{{
			Provider: "chutes", Model: aloneModelName, ProviderModelId: aloneModelChuteId, Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE,
			Label: "AP", ServingCodeUnmeasured: true, Efforts: []string{"low", "high"}, DefaultEffort: "low", Tools: true, StructuredOutput: true, Modalities: []string{"text"},
			ContextWindow: 200_000, MaxOutput: 16_000, InputNanoUsdPerMillion: 100_000_000, CachedInputNanoUsdPerMillion: 50_000_000, OutputNanoUsdPerMillion: 400_000_000}, direct}}}); err != nil {
		t.Fatal(err)
	}
}

// A payment of credit that has arrived.
func (self *aloneCompute) credit(ctx context.Context, networkId sidecar.Id, nanoUsd int64) error {
	credited, err := computeledger.ComputeCreditLot(self.env, ctx, self.ledger, &computeledger.ComputeCreditRequest{NetworkId: networkId,
		Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketGooglePlay, MarketRef: "journey-" + connect.NewId().String(), AmountNanoUsd: nanoUsd})
	if err == nil && !credited.Credited {
		err = errors.New("the payment was not credited")
	}
	if err == nil {
		err = alonePaidFromHome(ctx, server.Id(networkId))
	}
	return err
}

// Everybody is in one country.
type aloneRegion struct{}

func (self aloneRegion) Region(netip.Addr) (*computeservice.ComputeRegion, error) {
	return &computeservice.ComputeRegion{CountryCode: "us"}, nil
}

// The control's part about models and credit.
func (self *aloneCompute) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	self.direct.control(of)
	of("/model/script", func(ctx context.Context, value func(name string) string) (string, error) {
		turns := []*aloneModelTurn{}
		if err := json.Unmarshal([]byte(value("turns")), &turns); err != nil {
			return "", err
		}
		if len(value("talk")) < 8 {
			return "", errors.New("a talk needs a word of its own")
		}
		self.model.script(value("talk"), turns)
		return "", nil
	})
	of("/model/heard", func(ctx context.Context, value func(name string) string) (string, error) {
		asks, beside, left := self.model.heard(value("talk"))
		encoded, err := json.Marshal(map[string]any{"asks": asks, "beside": beside, "left": left})
		return string(encoded), err
	})
	of("/model/holds", func(ctx context.Context, value func(name string) string) (string, error) {
		return strconv.FormatBool(self.model.holds(value("talk"), value("text"))), nil
	})
	of("/model/go", func(ctx context.Context, value func(name string) string) (string, error) {
		return "", self.model.letGo(value("talk"))
	})
	of("/model/key", func(ctx context.Context, value func(name string) string) (string, error) {
		self.keys.allow(value("key"), value("name"))
		return aloneKeyHost, nil
	})
	of("/credit", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := sidecar.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		nanoUsd, err := strconv.ParseInt(value("nano_usd"), 10, 64)
		if err != nil {
			return "", err
		}
		return "", self.credit(ctx, networkId, nanoUsd)
	})
	self.plan.control(of)
}
