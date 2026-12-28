//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_search_test.go -- web search in the server of the journeys (alone_world_test.go; DESIGN-COMPUTE §21, decision
// 1498): Brave first, Parallel where Brave can't answer. An app asks an engine itself, through a provider of the network,
// and each search is paid by itself. What stands here in a release's place:
//
//	the engines   computetest's Brave and Parallel at their own names on the internet (alone_world_mail_test.go)
//	the money     a chain of the test's, whose blocks are final at once; the payer has test money on it
//	the signer    searchsignerhost.RunHost, as a release runs it, with its own keys, its own certificates and its jobs.
//	              Its tables stand in the server's database here, and in a database of the signer's own in a release
//	the clause    a text of the journeys' own (publishAloneSearchTerms). The real one is the owner's, in sidecar's
//	              model/compute_terms_web_search.release, and nothing here says that it's written
//
// All apps share the engines, so what Brave does to a journey hangs on a word that only this journey's search holds.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/searchsignerhost"
)

// What the chain, the engines and the signer's keys are drawn from, the same in the policy that the programs carry.
const aloneSearchSeed = alonePolicySeed + ", web search"

// The engines' names on the internet.
var aloneSearchHosts = []string{computetest.FakeBraveHost, computetest.FakeParallelHost}

// The web search clause that the journeys' persons read. Installed before the API is mounted; the answer takes it away.
func publishAloneSearchTerms() func() {
	return handler.InstallComputeTermsPublicationForTest(nil, computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1,
		Text: "The journeys' own text about web search, which stands in no release. Each search goes to Brave or to Parallel and is paid by itself."})
}

type aloneSearch struct {
	base  *computetest.FakeBase
	brave *computetest.FakeBrave
	// Brave, asking to be paid at an address that isn't its own
	strange  *computetest.FakeBrave
	parallel *computetest.FakeParallel

	payerKey  *secp256k1.PrivateKey
	signerKey hpke.PrivateKey
	line      *sidecar.WebSearchPolicyLine
	// the broker's credentials at the signer, as the compute block's vault has them
	clientFile []byte

	braveSite, strangeSite, parallelSite http.Handler

	stateLock sync.Mutex
	// what Brave does to a search, by the word that it holds
	does map[string]string
	// every request to Brave's name
	braveAsks []*aloneSearchAsk
}

// One request to an engine.
type aloneSearchAsk struct {
	query     string
	userAgent string
	carried   bool
}

func aloneSearchBytes(label string) []byte {
	hash := sha256.Sum256([]byte(aloneSearchSeed + " " + label))
	return hash[:]
}

// The chain, the engines and the keys: the same line of the policy each time.
func newAloneSearch(t testing.TB) *aloneSearch {
	t.Helper()
	self := &aloneSearch{does: map[string]string{}, payerKey: secp256k1.PrivKeyFromBytes(aloneSearchBytes("payer"))}
	failed := func(err error) {
		if err != nil {
			t.Fatalf("web search: %v", err)
		}
	}
	var err error
	self.signerKey, err = hpke.MLKEM768X25519().DeriveKeyPair(aloneSearchBytes("signer"))
	failed(err)
	self.base, err = computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: sidecar.RealClock{}, Seed: aloneSearchSeed})
	failed(err)
	t.Cleanup(self.base.Close)
	for _, each := range []**computetest.FakeBrave{&self.brave, &self.strange} {
		*each, err = computetest.NewFakeBrave(&computetest.FakeBraveArgs{Base: self.base, Clock: sidecar.RealClock{}, Seed: aloneSearchSeed})
		failed(err)
		t.Cleanup((*each).Close)
	}
	self.strange.SetPayee(computetest.NewFakeEvmKey(aloneSearchSeed, "a stranger").Address())
	self.parallel, err = computetest.NewFakeParallel(&computetest.FakeParallelArgs{Base: self.base, Clock: sidecar.RealClock{}, Seed: aloneSearchSeed})
	failed(err)
	t.Cleanup(self.parallel.Close)
	self.braveSite = aloneSearchSite(computetest.FakeBraveHost, self.brave.DialContext, self.brave.RootCAs())
	self.strangeSite = aloneSearchSite(computetest.FakeBraveHost, self.strange.DialContext, self.strange.RootCAs())
	self.parallelSite = aloneSearchSite(computetest.FakeParallelHost, self.parallel.DialContext, self.parallel.RootCAs())
	amounts := computeservice.DefaultComputeSearchSettings().GatewayAmounts
	self.line = &sidecar.WebSearchPolicyLine{
		Network: self.base.Network(), ChainId: self.base.ChainId(), Asset: sidecar.WebSearchAddress(self.base.Usdc()),
		AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer: sidecar.WebSearchAddressOfKey(self.payerKey.PubKey()), SignerKey: self.signerKey.PublicKey(),
		Engines: []*sidecar.WebSearchPolicyEngine{
			{Engine: sidecar.WebSearchEngineBrave, Host: computetest.FakeBraveHost, CeilingAmount: amounts[sidecar.WebSearchEngineBrave],
				Payees: []sidecar.WebSearchAddress{sidecar.WebSearchAddress(self.brave.Payee())}},
			{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: amounts[sidecar.WebSearchEngineParallel], PayeeFresh: true},
		},
	}
	return self
}

// An engine behind its name, asked as it's asked there.
func aloneSearchSite(host string, dial func(ctx context.Context, network string, address string) (net.Conn, error), roots *x509.CertPool) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host, request.Out.Host = "https", host, host
		},
		Transport: &http.Transport{DialContext: dial, TLSClientConfig: &tls.Config{RootCAs: roots}, DisableCompression: true},
	}
}

// The policy's search line, and the tier of an engine that the release's own file doesn't name yet.
func (self *aloneSearch) policy(t testing.TB, document *sidecar.ComputePolicy) {
	t.Helper()
	line, err := sidecar.WebSearchPolicyLineJson(self.line)
	if err != nil {
		t.Fatal(err)
	}
	document.Search = line
	for _, engine := range self.line.Engines {
		id := sidecar.WebSearchDisclosureId(engine.Engine)
		if !slices.ContainsFunc(document.Tiers, func(tier *sidecar.ComputePolicyTier) bool { return tier.Id == id }) {
			// as the release's list has them (decision 1557)
			tier := sidecar.ModelTierNotPrivate
			if engine.Engine == sidecar.WebSearchEngineBrave {
				tier = sidecar.ModelTierLight
			}
			document.Tiers = append(document.Tiers, &sidecar.ComputePolicyTier{Id: id, Tier: tier,
				Name: sidecar.WebSearchEngineName(engine.Engine), SinceMs: document.Disclosures[0].SinceMs})
		}
	}
}

// The catalog's prices of a search, and both engines' gates, as an operator opens them.
func (self *aloneSearch) publish(t testing.TB, ctx context.Context, db operator.Db, now time.Time, ledger *computemodel.ComputeLedgerSettings) []*protocol.InferCatalogSection {
	t.Helper()
	section, unit := &protocol.WebSearchCatalogSection{}, sidecar.DefaultWebSearchSettings().AssetUnitNanoUsd
	kinds := map[string][]string{sidecar.WebSearchEngineBrave: {sidecar.WebSearchKindContext}, sidecar.WebSearchEngineParallel: sidecar.WebSearchModes}
	for _, engine := range self.line.Engines {
		id := computeservice.ComputeProviderId(engine.Engine)
		gate, found := computeservice.ComputeProviderGateOf(id)
		if !found {
			t.Fatalf("%s has no gate", engine.Engine)
		}
		if _, err := computeservice.NewComputeProviderStore(db, nil).RecordGate(ctx, id,
			&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "journeys"}, now); err != nil {
			t.Fatal(err)
		}
		price, err := computemodel.ComputeRetailPrice(ledger, computemodel.ComputePriceClassSearch, int64(engine.CeilingAmount)*unit)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range kinds[engine.Engine] {
			section.Entries = append(section.Entries, &protocol.WebSearchCatalogEntry{Engine: engine.Engine, Mode: kind, NanoUsdPerSearch: price})
		}
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(section)
	if err != nil {
		t.Fatal(err)
	}
	return []*protocol.InferCatalogSection{{Name: computeservice.ComputeSearchCatalogSectionName, Body: body}}
}

// The signer's block, ready, and the chain that goes on by itself.
func (self *aloneSearch) start(t testing.TB, world *World, db operator.Db, policy *sidecar.ComputePolicy) {
	t.Helper()
	ctx, cancel := context.WithCancel(world.t3.Context())
	failed := func(err error) {
		if err != nil {
			cancel()
			t.Fatalf("the search signer: %v", err)
		}
	}
	failed(db.Db(ctx, func(conn operator.DbConn) error {
		for _, migration := range searchsigner.SearchSignerMigrations() {
			if _, err := conn.Exec(ctx, migration.Sql); err != nil {
				return err
			}
		}
		return nil
	}, operator.DbReadWrite))
	// whose settlements are the engines', as an operator says it
	signer := searchsigner.NewSearchSignerOperator(db, sidecar.RealClock{})
	for _, facilitator := range []computetest.FakeEvmAddress{self.brave.Facilitator(), self.parallel.Facilitator()} {
		failed(signer.AddFacilitator(ctx, sidecar.WebSearchAddress(facilitator)))
	}
	self.base.Fund(computetest.FakeEvmAddress(self.line.Payer), big.NewInt(1_000_000_000))
	go self.mine(ctx)

	settings := searchsignerhost.DefaultHostSettings()
	sources := []searchsigner.SearchBaseSource{}
	for _, kind := range []computetest.FakeBaseSourceKind{computetest.FakeBaseCdp, computetest.FakeBaseAlchemy} {
		source, err := searchsigner.NewSearchBaseRpcSource(string(kind), self.base.Source(kind).Url(), self.base.HttpClient(), settings.Engine.Signer)
		failed(err)
		sources = append(sources, source)
	}
	statusListener, err := net.Listen("tcp", "127.0.0.1:0")
	failed(err)
	signerListener, err := net.Listen("tcp", "127.0.0.1:0")
	failed(err)
	files, err := self.credentials("https://" + signerListener.Addr().String())
	failed(err)
	status, ended := &router.WarpStatusState{}, make(chan error, 1)
	go func() {
		ended <- searchsignerhost.RunHost(ctx, settings, &searchsignerhost.HostDeps{
			Db: db,
			// the test stack's Redis keeps nothing
			RedisPersistence: func(context.Context) (*searchsigner.SearchSignerRedisPersistence, error) {
				return &searchsigner.SearchSignerRedisPersistence{}, nil
			},
			SecretFile: func(name string) ([]byte, error) {
				if file := files[name]; file != nil {
					return slices.Clone(file), nil
				}
				return nil, fmt.Errorf("the journeys' signer has no %s", name)
			},
			Policy:      func() *sidecar.ComputePolicy { return policy },
			BaseSources: sources,
			Egress:      &http.Client{Transport: aloneSanctionsList{}},
			// its tables were made above
			SchemaReady:    func(context.Context) (bool, string, error) { return true, "", nil },
			SigningEnabled: func() bool { return true },
			WarpStatus:     status,
			StatusListener: statusListener,
			SignerListener: signerListener,
		}, 0, 9443)
	}()
	// before the database goes: the signer that leads holds a connection of its own as long as it runs
	userVariantCleanup(t, func() {
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("the search signer ended: %v", err)
		}
	})
	for end := time.Now().Add(time.Minute); status.Status() != "ok"; time.Sleep(100 * time.Millisecond) {
		if !time.Now().Before(end) {
			t.Fatalf("the search signer isn't ready: %s", status.Status())
		}
	}
}

// A block every two seconds, never ahead of the clock, and each final at once: what a real chain takes minutes for.
func (self *aloneSearch) mine(ctx context.Context) {
	for {
		latest, _, _ := self.base.Heads()
		if at, found := self.base.BlockTime(latest); found && !time.Now().Before(at.Add(2*time.Second)) {
			self.base.Mine(1)
			latest += 1
		}
		// a search that settles meanwhile is final with the next
		self.base.Finalize(latest)
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// The signer's vault files, and the broker's own beside it: one authority of the test's for both ends.
func (self *aloneSearch) credentials(signerUrl string) (map[string][]byte, error) {
	now := time.Now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "journeys' signer"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(platformCertificateTime), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDer, err := x509.CreateCertificate(rand.Reader, root, root, rootKey.Public(), rootKey)
	if err != nil {
		return nil, err
	}
	authority := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDer}))
	file := func(serial int64, usage x509.ExtKeyUsage, more map[string]string) ([]byte, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: root.NotBefore, NotAfter: root.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
		der, err := x509.CreateCertificate(rand.Reader, leaf, root, key.Public(), rootKey)
		if err != nil {
			return nil, err
		}
		keyDer, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		values := map[string]string{"certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
			"key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})), "ca": authority}
		for name, value := range more {
			values[name] = value
		}
		return yaml.Marshal(values)
	}
	files := map[string][]byte{}
	if files[searchsignerhost.HostServerFileName], err = file(2, x509.ExtKeyUsageServerAuth, nil); err != nil {
		return nil, err
	}
	if self.clientFile, err = file(3, x509.ExtKeyUsageClientAuth, map[string]string{"url": signerUrl}); err != nil {
		return nil, err
	}
	signerKey, err := self.signerKey.Bytes()
	if err != nil {
		return nil, err
	}
	files[searchsignerhost.HostKeysFileName], err = yaml.Marshal(map[string]string{"payer_key": hex.EncodeToString(self.payerKey.Serialize()), "signer_key": hex.EncodeToString(signerKey)})
	return files, err
}

// The one list that the signer screens each payee against, with nobody of these journeys on it.
type aloneSanctionsList struct{}

func (self aloneSanctionsList) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		request.Body.Close()
	}
	for _, source := range searchsigner.DefaultSearchSignerSettings().ListSources {
		if request.Method == http.MethodGet && request.URL.String() == source.Url {
			const list = `<?xml version="1.0" standalone="yes"?><sdnList><sdnEntry><uid>1</uid><lastName>NOBODY</lastName><sdnType>Entity</sdnType><idList><id><uid>2</uid>` +
				`<idType>Digital Currency Address - ETH</idType><idNumber>0x00000000000000000000000000000000000000a1</idNumber></id></idList></sdnEntry></sdnList>`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {"application/xml"}},
				Body: io.NopCloser(strings.NewReader(list)), ContentLength: int64(len(list)), Request: request}, nil
		}
	}
	return nil, errors.New("the journeys' signer has no way out but to its list")
}

// Both engines, by the name each is asked under.
func (self *aloneSearch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if host, _, _ := strings.Cut(r.Host, ":"); host == computetest.FakeParallelHost {
		self.parallelSite.ServeHTTP(w, r)
		return
	}
	query := r.URL.Query().Get("q")
	does := func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.braveAsks = append(self.braveAsks, &aloneSearchAsk{query: query, userAgent: r.UserAgent(), carried: r.Header.Get(sidecar.DefaultWebSearchSettings().PaymentHeader) != ""})
		for word, does := range self.does {
			if strings.Contains(query, word) {
				return does
			}
		}
		return ""
	}()
	switch does {
	case "refuses":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":"not from here"}`)
	case "gone":
		panic(http.ErrAbortHandler)
	case "asks for a stranger":
		self.strangeSite.ServeHTTP(w, r)
	default:
		self.braveSite.ServeHTTP(w, r)
	}
}

// What one engine got of the searches that hold a word.
type aloneSearchCount struct {
	Asked int `json:"asked"`
	// requests with a payment, and the payments that the chain took
	Carried int `json:"carried"`
	Settled int `json:"settled"`
	// who asked, as they said it
	UserAgents []string `json:"user_agents"`
}

func (self *aloneSearchCount) add(userAgent string, carried bool, settled bool) {
	self.Asked += 1
	if carried {
		self.Carried += 1
	}
	if settled {
		self.Settled += 1
	}
	if !slices.Contains(self.UserAgents, userAgent) {
		self.UserAgents = append(self.UserAgents, userAgent)
	}
}

func (self *aloneSearch) count(word string) map[string]*aloneSearchCount {
	brave, parallel := &aloneSearchCount{UserAgents: []string{}}, &aloneSearchCount{UserAgents: []string{}}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, ask := range self.braveAsks {
			if strings.Contains(ask.query, word) {
				brave.add(ask.userAgent, ask.carried, false)
			}
		}
	}()
	for _, site := range []*computetest.FakeBrave{self.brave, self.strange} {
		for _, request := range site.Requests() {
			if request.Settlement != nil && strings.Contains(request.Params.Get("q"), word) {
				brave.Settled += 1
			}
		}
	}
	for _, request := range self.parallel.Requests() {
		if strings.Contains(strings.Join(append(slices.Clone(request.SearchQueries), request.Query, request.Objective), "\n"), word) {
			parallel.add(request.Header.Get("User-Agent"), request.Payment != nil, request.Settlement != nil)
		}
	}
	return map[string]*aloneSearchCount{sidecar.WebSearchEngineBrave: brave, sidecar.WebSearchEngineParallel: parallel}
}

// See aloneControlled.
func (self *aloneSearch) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/search/brave", func(ctx context.Context, value func(name string) string) (string, error) {
		word, does := value("word"), value("does")
		if len(word) < 8 {
			return "", errors.New("a search needs a word of its own")
		}
		if !slices.Contains([]string{"refuses", "gone", "asks for a stranger"}, does) {
			return "", fmt.Errorf("Brave does no %q here", does)
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.does[word] = does
		return "", nil
	})
	of("/search/count", func(ctx context.Context, value func(name string) string) (string, error) {
		if len(value("word")) < 8 {
			return "", errors.New("a search needs a word of its own")
		}
		encoded, err := json.Marshal(self.count(value("word")))
		return string(encoded), err
	})
}
