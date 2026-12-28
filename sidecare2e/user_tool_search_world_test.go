//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a paid web search runs on in the TOOL cases. The broker is the compute
// block's own RunHost and the search signer its own RunHost, joined by the
// broker's mTLS client file, each on its stock engine, stores and jobs. The
// signer's tables stand in the test's one database, where production gives them
// a database of their own.
//
// What stands in lies outside URnetwork: Parallel's gateway behind the exits,
// Base and its two providers, one published sanctions list, and the release key
// that signs the compute policy. A small proxy before the broker keeps every
// request it was sent, and can lose one answer on its way back.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/searchsignerhost"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userToolSearchDisclosure = "search:parallel"
	userToolSearchTerms      = "Searches made by this network are paid for by URnetwork.\nThis is a synthetic clause for a private test."
	// $0.012: Parallel's $0.01 and the compute markup
	userToolSearchPrice         = int64(12_000_000)
	userToolSearchAdmissionPath = "/v1/search/admission"
	userToolSearchAuthorizePath = "/v1/search/authorize"
)

// The signer's own tables, which no other service reads.
var userToolSearchSignerTables = []string{
	"search_signer_nonce", "search_signer_day", "search_signer_cursor", "search_signer_facilitator",
	"search_signer_screen", "search_signer_operator_stop",
}

// What a case sets of paid web search.
type userToolSearchSettings struct {
	// How soon the broker asks the signer for final authorizations, and the
	// signer's own jobs run.
	JobInterval time.Duration
	// USDC in the payer's address, in its six decimals.
	FloatAmount int64
	// What a search may cost at most by the signed policy, in USDC's decimals.
	CeilingAmount uint64
	// The least of the UTC day a case needs left, since the caps count days.
	DayRemaining time.Duration
}

// The values the cases run with.
func defaultUserToolSearchSettings() *userToolSearchSettings {
	return &userToolSearchSettings{
		JobInterval:   200 * time.Millisecond,
		FloatAmount:   1_000_000_000,
		CeilingAmount: 15_000,
		DayRemaining:  6 * time.Minute,
	}
}

// Paid web search with all that stands behind it: the chain, the search provider and the broker's signed price.
type userToolSearch struct {
	t        testing.TB
	settings *userToolSearchSettings
	world    *computeLedgerWorld
	public   *userPublicNet
	// real time, moved ahead only where a case waits for a window to end
	clock    *directFixtureClock
	base     *computetest.FakeBase
	parallel *computetest.FakeParallel
	wire     *userToolSearchWire
	line     *sidecar.WebSearchPolicyLine
	policies *computetest.FakeComputePolicy
	signed   *computetest.FakeSignedPolicy
	tickets  *computetest.FakeTicketHost
	db       operator.Db
	// the payee the published list names
	listed computetest.FakeEvmAddress

	engineSettings *computeservice.ComputeEngineSettings
	brokerFile     []byte
	pki            *userToolSearchPki
	signerUrl      string
	abuse          *model.NetworkAbuseGate

	stateLock sync.Mutex
	cache     *sidecar.AclGateCache
}

// Runs a case in a world whose compute block pays for searches.
func runUserToolSearchWorld(t *testing.T, settings *userToolWorldSettings,
	run func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch)) {
	t.Helper()
	searchSettings := defaultUserToolSearchSettings()
	awaitUserUtcDay(t, searchSettings.DayRemaining)
	var search *userToolSearch
	settings.StartCompute = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, public *userPublicNet) {
		search = startUserToolSearch(ctx, t, world, public, searchSettings)
	}
	configure := settings.ConfigureComputer
	settings.ConfigureComputer = func(name string, device *sidecar.SidecarSettings) {
		// the signed policy comes from the fixture, never from a host outside
		device.Attest.FetchBaseUrls = nil
		if configure != nil {
			configure(name, device)
		}
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		// the phone holds the signed policy too, without which it shows none of its approval settings
		search.install(ctx, world.phone.app.Core())
		if world.closing != nil {
			world.closing.causes(sidecartest.CaseSurpriseError, "the world gives the signer no refill account, so its hourly refill has none to draw on",
				`\[searchsigner\] compute_search_float's pass failed: failed$`, 1, 1)
		}
		run(ctx, t, world, search)
	})
}

// Opens paid web search on the world's ledger: the chain, the provider, the signer and the policy.
func startUserToolSearch(ctx context.Context, t testing.TB, world *computeLedgerWorld, public *userPublicNet, settings *userToolSearchSettings) *userToolSearch {
	t.Helper()
	self := &userToolSearch{t: t, settings: settings, world: world, public: public, clock: &directFixtureClock{}}
	var err error
	if self.db, err = world.env.Db(); err != nil {
		t.Fatal(err)
	}
	self.startOutside()
	payerKey, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	signerKey, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	payer := sidecar.WebSearchAddressOfKey(payerKey.PubKey())
	self.line = &sidecar.WebSearchPolicyLine{
		Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: settings.CeilingAmount}},
		Network: self.base.Network(), ChainId: self.base.ChainId(),
		Asset: sidecar.WebSearchAddress(self.base.Usdc()), AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer: payer, SignerKey: signerKey.PublicKey(),
	}
	self.base.Fund(computetest.FakeEvmAddress(payer), big.NewInt(settings.FloatAmount))
	self.signPolicy()
	signerBytes, err := signerKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	keys := fmt.Appendf(nil, "payer_key: %s\nsigner_key: %s\n", hex.EncodeToString(payerKey.Serialize()), hex.EncodeToString(signerBytes))
	self.startSigner(ctx, keys)
	self.publishCatalog(ctx)
	self.startBroker(ctx)
	restore := handler.InstallComputeTermsPublicationForTest(world.settings, computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: userToolSearchTerms,
	})
	world.closes = append(world.closes, restore)
	return self
}

// Parallel's gateway beyond the exits, Base, and the published list.
func (self *userToolSearch) startOutside() {
	t := self.t
	t.Helper()
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: self.clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	self.base = base
	// its certificate's authority is the public net's, so the seed is too
	parallel, err := computetest.NewFakeParallel(&computetest.FakeParallelArgs{Clock: self.clock, Seed: userPublicNetSeed, Base: base})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parallel.Close)
	self.parallel = parallel
	self.public.serve(computetest.FakeParallelHost, netip.MustParseAddr("203.0.113.70"), func(ctx context.Context) (net.Conn, error) {
		return parallel.DialContext(ctx, "tcp", net.JoinHostPort(computetest.FakeParallelHost, "443"))
	})
	self.listed = computetest.NewFakeEvmKey(t.Name(), "a payee the published list names").Address()
}

// Signs a policy that lists the search at its price.
func (self *userToolSearch) signPolicy() {
	t := self.t
	t.Helper()
	line, err := sidecar.WebSearchPolicyLineJson(self.line)
	if err != nil {
		t.Fatal(err)
	}
	if self.policies, err = computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: self.clock, Seed: t.Name()}); err != nil {
		t.Fatal(err)
	}
	policy := self.policies.NewPolicy(1)
	policy.Search = line
	if self.signed, err = self.policies.Sign(policy, computetest.FakePolicySignerPolicy); err != nil {
		t.Fatal(err)
	}
	batch, err := self.policies.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: self.signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.tickets = self.policies.NewTicketHost()
	self.tickets.Publish(self.signed)
	self.tickets.Sit(batch)
}

// One price for a search in every mode the gateway has, whose gate has passed.
func (self *userToolSearch) publishCatalog(ctx context.Context) {
	t := self.t
	t.Helper()
	section := &protocol.WebSearchCatalogSection{}
	for _, mode := range sidecar.WebSearchModes {
		section.Entries = append(section.Entries, &protocol.WebSearchCatalogEntry{
			Engine: sidecar.WebSearchEngineParallel, Mode: mode, NanoUsdPerSearch: userToolSearchPrice,
		})
	}
	body, err := proto.Marshal(section)
	if err != nil {
		t.Fatal(err)
	}
	self.engineSettings = computeservice.DefaultComputeEngineSettings()
	self.engineSettings.Search.ReportPollInterval = self.settings.JobInterval
	now := self.clock.Now()
	passUserSearchGate(t, ctx, self.db, now)
	if err := computeservice.NewComputeCatalogStore(self.db, self.engineSettings.Broker).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Sections: []*protocol.InferCatalogSection{{
			Name: computeservice.ComputeSearchCatalogSectionName, Body: body,
		}}},
	}); err != nil {
		t.Fatalf("publish the catalog's search price: %v", err)
	}
}

// Starts the signer's block and waits until it would sign.
func (self *userToolSearch) startSigner(ctx context.Context, keys []byte) {
	t := self.t
	t.Helper()
	if err := self.db.Tx(ctx, func(tx operator.DbTx) error {
		for _, migration := range searchsigner.SearchSignerMigrations() {
			if _, err := tx.Exec(ctx, migration.Sql); err != nil {
				return fmt.Errorf("%s: %w", migration.Id, err)
			}
		}
		// The gateway's settlement address, as an operator records it. No
		// command does so yet.
		facilitator := self.parallel.Facilitator()
		_, err := tx.Exec(ctx, `INSERT INTO search_signer_facilitator (address, add_time) VALUES ($1, $2)`, facilitator[:], self.clock.Now())
		return err
	}); err != nil {
		t.Fatalf("make the signer's tables: %v", err)
	}
	lists := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" standalone="yes"?>
<sdnList xmlns="urn:example:sdn-list"><sdnEntry><uid>90001</uid><lastName>EXAMPLE TRADING ONE</lastName><sdnType>Entity</sdnType>
<idList><id><uid>91001</uid><idType>Digital Currency Address - ETH</idType><idNumber>%s</idNumber></id></idList></sdnEntry></sdnList>`, self.listed.Hex())
	}))
	t.Cleanup(lists.Close)

	pki := newUserToolSearchPki(t)
	self.pki = pki
	signerListener, statusListener := userToolSearchListen(t), userToolSearchListen(t)
	self.signerUrl = "https://" + signerListener.Addr().String()
	self.brokerFile = userToolSearchLiteralFile(
		[2]string{"url", self.signerUrl},
		[2]string{"certificate", pki.brokerCertificate}, [2]string{"key", pki.brokerKey}, [2]string{"ca", pki.root})
	serverFile := userToolSearchLiteralFile(
		[2]string{"certificate", pki.signerCertificate}, [2]string{"key", pki.signerKey}, [2]string{"ca", pki.root})
	settings := searchsignerhost.DefaultHostSettings()
	signer := settings.Engine.Signer
	signer.SettleInterval, signer.WatchInterval = self.settings.JobInterval, self.settings.JobInterval
	signer.ListSources = []*searchsigner.SearchListSourceSettings{{
		Name: searchsigner.SearchListOfacSdn, Url: lists.URL + "/sdn.xml", Format: searchsigner.SearchListFormatOfacSdnXml,
	}}
	sources := []searchsigner.SearchBaseSource{}
	for _, kind := range []computetest.FakeBaseSourceKind{computetest.FakeBaseCdp, computetest.FakeBaseAlchemy} {
		source, err := searchsigner.NewSearchBaseRpcSource(string(kind), self.base.Source(kind).Url(), self.base.HttpClient(), signer)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	policy := self.signed.Policy
	hostCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() {
		done <- searchsignerhost.RunHost(hostCtx, settings, &searchsignerhost.HostDeps{
			Db: self.db, Redis: sidecarhost.NewRedis(nil),
			Policy:      func() *sidecar.ComputePolicy { return policy },
			BaseSources: sources, Egress: lists.Client(), Clock: self.clock,
			SecretFile: func(name string) ([]byte, error) {
				switch name {
				case searchsignerhost.HostKeysFileName:
					return bytes.Clone(keys), nil
				case searchsignerhost.HostServerFileName:
					return bytes.Clone(serverFile), nil
				}
				return nil, fmt.Errorf("the search signer's fixture holds no %s", name)
			},
			SchemaReady:    func(context.Context) (bool, string, error) { return true, "", nil },
			SigningEnabled: func() bool { return true },
			StatusListener: statusListener, SignerListener: signerListener,
			// the block names its own mTLS port even where the listener is bound already
		}, 0, signerListener.Addr().(*net.TCPAddr).Port)
	}()
	self.world.closes = append(self.world.closes, func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stop the search signer: %v", err)
		}
	})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	userRecoveryWait(ctx, t, "the search signer to be ready with its sanctions list", func() (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+statusListener.Addr().String()+"/status", nil)
		if err != nil {
			return false, err
		}
		response, err := client.Do(request)
		if err != nil {
			return false, err
		}
		defer response.Body.Close()
		var status struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&status); err != nil {
			return false, fmt.Errorf("read the signer's status: %w", err)
		}
		if !e2eStatusReady(status.Status) {
			return false, fmt.Errorf("the signer's status is %q", status.Status)
		}
		listed, err := self.count(ctx, `SELECT count(*) FROM search_signer_screen`)
		return err == nil && 0 < listed, err
	})
}

// Starts the compute block behind the recording proxy.
func (self *userToolSearch) startBroker(ctx context.Context) {
	t := self.t
	t.Helper()
	proxyAddr, err := netip.ParseAddrPort(self.world.t3.Api().Settings().RemoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	self.wire = &userToolSearchWire{}
	self.abuse = model.NewAbuseGate(context.WithoutCancel(ctx), nil, nil)
	self.world.closes = append(self.world.closes, self.abuse.Close)
	serviceLog := computeservice.NewLoggerComputeServiceLog(self.world.T3().Net().Capture().Logger("the broker's service log"))
	self.world.Block(worldBlockComputeLedger).run = func(hostCtx context.Context, listeners *worldBlockListeners) error {
		cache, closeCache, err := self.world.t3.AddGate(worldBlockComputeLedger)
		if err != nil {
			listeners.close()
			return err
		}
		defer closeCache()
		inner, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			listeners.close()
			return err
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.cache = cache
		}()
		front := &http.Server{Handler: self.wire.handler(inner.Addr().String()), ReadHeaderTimeout: 5 * time.Second}
		served := make(chan error, 1)
		go func() { served <- front.Serve(listeners.status) }()
		settings := worldComputeHostSettings()
		settings.Compute = self.engineSettings
		policy := self.signed.Policy
		runErr := computehost.RunHost(hostCtx, settings, &computehost.HostDeps{
			AuthState: computeservice.NewComputeAuthState(cache, self.world.revocations(), sidecar.RealClock{}),
			Clusters:  self.world.clusters(), Env: self.world.env, Abuse: self.abuse, Clock: self.clock,
			RegionLookup:          directFixtureRegion{address: proxyAddr.Addr()},
			Policy:                func() *sidecar.ComputePolicy { return policy },
			AdmissionsRedis:       sidecarhost.NewRedis(nil),
			AdmissionsPersistence: userToolSearchPersistence,
			ServiceLog:            serviceLog,
			SecretFile: func(name string) ([]byte, error) {
				if name == computehost.HostSearchSignerClientFileName {
					return bytes.Clone(self.brokerFile), nil
				}
				return nil, fmt.Errorf("%w: the search broker's fixture holds no %s", server.ErrResourceNotFound, name)
			},
			ServiceTokens: self.world.t3.ServiceTokens(), StatusListener: inner,
		}, 0)
		front.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			runErr = errors.Join(runErr, err)
		}
		return runErr
	}
	if err := self.world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start the compute block: %v", err)
	}
}

// What the run's Redis keeps, as it says itself.
func userToolSearchPersistence(ctx context.Context) (*computeservice.ComputeRedisPersistence, error) {
	persistence := &computeservice.ComputeRedisPersistence{}
	var returnErr error
	read := func(ctx context.Context, client redis.Cmdable) error {
		save, err := client.ConfigGet(ctx, "save").Result()
		if err != nil {
			return err
		}
		appendOnly, err := client.ConfigGet(ctx, "appendonly").Result()
		if err != nil {
			return err
		}
		persistence.Snapshots = persistence.Snapshots || strings.TrimSpace(save["save"]) != ""
		persistence.AppendOnly = persistence.AppendOnly || appendOnly["appendonly"] != "no"
		return nil
	}
	server.Redis(ctx, func(client server.RedisClient) {
		if cluster, ok := client.(*redis.ClusterClient); ok {
			var stateLock sync.Mutex
			returnErr = cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
				stateLock.Lock()
				defer stateLock.Unlock()
				return read(ctx, node)
			})
			return
		}
		returnErr = read(ctx, client)
	})
	return persistence, returnErr
}

// Gives the device the signed policy its release would carry, and waits until
// the broker knows the device.
func (self *userToolSearch) admit(ctx context.Context, device *sidecart3.T3Device) {
	self.t.Helper()
	self.install(ctx, device.Sidecar())
	self.awaitCaller(ctx, device)
}

// Gives a device the policy the case signed, as its own fetch would.
func (self *userToolSearch) install(ctx context.Context, core *sidecar.Sidecar) {
	t := self.t
	t.Helper()
	policy, err := self.policies.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: self.signed, Sources: []sidecar.ComputePolicySource{self.tickets}, Clock: self.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
}

// Waits until the broker has read device's network as far as device has.
func (self *userToolSearch) awaitCaller(ctx context.Context, device *sidecart3.T3Device) {
	self.t.Helper()
	networkId := device.Sidecar().Identity().NetworkId
	version := device.Follower().Client().Pin().GetVersion()
	userRecoveryWait(ctx, self.t, "the broker to read the network's authorization and standing", func() (bool, error) {
		cache := func() *sidecar.AclGateCache {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.cache
		}()
		cache.Changed(networkId)
		snapshot, state := cache.State(networkId)
		standing, loaded := self.abuse.Standing(connect.Id(networkId))
		return state == sidecar.AclGateLoaded && snapshot != nil && version <= snapshot.Pin.GetVersion() &&
			loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended, nil
	})
}

// Gives the network a paid lot of credits dollars.
func (self *userToolSearch) fund(ctx context.Context, networkId sidecar.Id, credits int64) {
	self.t.Helper()
	self.world.paidLot(ctx, networkId, credits*computeLedgerCredit)
	// a purchase updates a projection only once the network has one
	if _, err := computeledger.ComputeRebuild(self.world.env, ctx, self.world.settings, networkId, self.world.inferenceBudgets); err != nil {
		self.t.Fatalf("read the network's ledger: %v", err)
	}
}

// The authorizations the signer has issued, by what became of them.
type userToolSearchIssued struct {
	issued, open, settled, lapsed, outOfBand int64
	// final, and not yet answered by the broker
	unanswered int64
	// final, and joined to no network
	unattributed int64
}

// How many authorizations the ledger holds, by what became of each.
func (self *userToolSearch) issued(ctx context.Context) (*userToolSearchIssued, error) {
	counts := &userToolSearchIssued{}
	err := self.db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `SELECT count(*), count(*) FILTER (WHERE outcome = 0), count(*) FILTER (WHERE outcome = 1),
			count(*) FILTER (WHERE outcome = 2), count(*) FILTER (WHERE outcome = 3),
			count(*) FILTER (WHERE outcome <> 0 AND answer = 0), count(*) FILTER (WHERE answer = 2) FROM search_signer_nonce`)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return errors.Join(errors.New("the signer's nonces count nothing"), rows.Err())
		}
		return rows.Scan(&counts.issued, &counts.open, &counts.settled, &counts.lapsed, &counts.outOfBand, &counts.unanswered, &counts.unattributed)
	})
	return counts, err
}

// One number of the hosted database.
func (self *userToolSearch) count(ctx context.Context, sql string, args ...any) (value int64, returnErr error) {
	returnErr = self.db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return errors.Join(errors.New("the query selects nothing"), rows.Err())
		}
		return rows.Scan(&value)
	})
	return value, returnErr
}

// Base finalizes every block it has. Returns once the signer has read them and
// the broker has answered for each authorization they made final, leaving open
// ones open.
func (self *userToolSearch) finalize(ctx context.Context, open int64) *userToolSearchIssued {
	self.t.Helper()
	latest, _, _ := self.base.Heads()
	if err := self.base.Finalize(latest); err != nil {
		self.t.Fatal(err)
	}
	var counts *userToolSearchIssued
	userRecoveryWait(ctx, self.t, "the signer to report what Base settled and the broker to answer", func() (bool, error) {
		var err error
		if counts, err = self.issued(ctx); err != nil {
			return false, err
		}
		if counts.open != open || counts.unanswered != 0 {
			return false, fmt.Errorf("%+v, want %d open", counts, open)
		}
		return true, nil
	})
	return counts
}

// Lets every open window end on Base and in the hosted services. No device may
// search after it, since a device takes an authorization by its own clock.
func (self *userToolSearch) endWindows() {
	self.clock.Advance(5 * time.Minute)
	self.base.Mine(1)
}

// Books what settled, with the ledger's clock brought to the broker's.
func (self *userToolSearch) book(ctx context.Context, networkId sidecar.Id, want int) {
	self.t.Helper()
	self.bringLedger()
	self.world.book(ctx, networkId, want)
}

// Brings the ledger's clock up to the case's.
func (self *userToolSearch) bringLedger() {
	if now := self.clock.Now(); self.world.clock.Now().Before(now) {
		self.world.clock.AdvanceTo(now)
	}
}

// The payments the gateway took, by nonce.
func (self *userToolSearch) settledNonces() map[string]int {
	nonces := map[string]int{}
	for _, settlement := range self.parallel.Settlements() {
		nonces[hex.EncodeToString(settlement.Payment.Authorization.Nonce[:])] += 1
	}
	return nonces
}

// Fails where a private value of a search stands anywhere on the hosted side:
// the queries, results and prompts nowhere at all, and a payee in none but the
// signer's own rows.
func (self *userToolSearch) requirePrivate(ctx context.Context, world *userToolWorld, values map[string]string) {
	t := self.t
	t.Helper()
	capture := world.T3().Net().Capture()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		capture.Add(sidecartest.PrivacyClassMetric, "the services' metrics", []byte(family.String()))
	}
	for index, exchange := range self.wire.exchanges() {
		capture.Add(sidecartest.PrivacyClassHandler, "a request to the broker "+strconv.Itoa(index), exchange.request)
		capture.Add(sidecartest.PrivacyClassHandler, "the broker's answer "+strconv.Itoa(index), exchange.answer)
	}
	for index, request := range self.parallel.Requests() {
		if request.Payment != nil {
			capture.AddSecret("payee "+strconv.Itoa(index), []byte(request.Payment.Accepted.PayTo))
			capture.AddSecret("payee "+strconv.Itoa(index)+" as bytes", request.Payment.Authorization.To[:])
		}
	}
	// the signer pays the payee, so its own tables and keys hold it, here and in the shared close's later scan
	for class, source := range map[sidecartest.PrivacyClass]string{
		sidecartest.PrivacyClassPostgres: "postgres search_signer_", sidecartest.PrivacyClassRedis: "redis {ssg}",
	} {
		if err := capture.ExpectCredential("payee ", class, source); err != nil {
			t.Fatal(err)
		}
	}
	world.requirePrivateBut(t, values, userToolSearchSignerTables, func(*sidecartest.PrivacyFinding) bool { return false })
}

// What every search's case holds at its close: none of what was searched for stands on the hosted side, and the network
// paid once for each search the broker authorized, whatever became of it.
func (self *userToolSearch) closes(ctx context.Context, world *userToolWorld, values map[string]string) {
	t, closing := self.t, world.closing
	t.Helper()
	self.requirePrivate(ctx, world, values)
	closing.plant(values)
	ledger := closing.computeLedger(userTool1Credits * computeLedgerCredit)
	for _, requestId := range self.paidSearches() {
		ledger.Moves(userToolChargeCause(sidecar.ComputeChargeKindWebSearch, requestId), world.network.Name, -userToolSearchPrice)
	}
	closing.asksThePerson(t)
}

// What the network's own computers keep on their disks.
type userToolSearchDisks struct {
	stateLock sync.Mutex
	backends  map[string]sidecar.SidecarStoreBackend
}

// A store in memory, kept under name for the case to read.
func (self *userToolSearchDisks) open(name string) (sidecar.SidecarStoreBackend, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.backends[name] = sidecar.NewSidecarMemoryBackend()
	return self.backends[name], nil
}

// Holds that no file of the desk, of its app and of the phone holds any of a search's results, each sealed one read through
// the device that sealed it, where a file of the run that read them reads as the device wrote it.
func (self *userToolSearchDisks) requireNoResult(t testing.TB, world *userToolWorld, runId sidecar.Id, results ...string) {
	t.Helper()
	const phoneName = "the phone"
	files := map[string][]byte{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for name, backend := range self.backends {
			entries, err := backend.List("")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				reader, err := backend.Open(entry.Name)
				if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
					// the device took it away since the list
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				content, err := io.ReadAll(reader)
				if err := errors.Join(err, reader.Close()); err != nil {
					t.Fatal(err)
				}
				files[name+": "+entry.Name] = content
			}
		}
	}()
	for name, root := range map[string]string{"the desk's folder": filepath.Dir(world.desk.cli.home), phoneName: world.phone.settings.StateDir} {
		count := len(files)
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			content, err := os.ReadFile(path)
			if err == nil {
				files[name+": "+strings.TrimPrefix(path, root)] = content
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s keeps %d files", name, len(files)-count)
	}
	opened := 0
	for _, name := range slices.Sorted(maps.Keys(files)) {
		owner, _, _ := strings.Cut(name, ": ")
		core := map[string]*sidecar.Sidecar{world.desk.device.Name: world.desk.core, phoneName: world.phone.app.Core()}[owner]
		content, sealed, err := openUserToolSearchFile(core, name, files[name])
		if err != nil {
			t.Errorf("read what %s keeps: %v", name, err)
		}
		if sealed {
			files[name] = content
			opened += 1
		}
	}
	t.Logf("read %d files, %d of them sealed", len(files), opened)
	if !slices.ContainsFunc(slices.Collect(maps.Values(files)), func(content []byte) bool {
		return bytes.Contains(content, []byte(runId.String())) || bytes.Contains(content, runId.Bytes())
	}) {
		t.Fatalf("none of the devices' %d files reads as the run's", len(files))
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		for _, result := range results {
			if bytes.Contains(files[name], []byte(result)) {
				t.Errorf("a search's result %q is kept in %s", result, name)
			}
		}
	}
}

// What a sealed file or log of core's network holds, whose class stands clear in its header. sealed is false for every other
// file.
func openUserToolSearchFile(core *sidecar.Sidecar, name string, raw []byte) (content []byte, sealed bool, err error) {
	// a magic of four bytes, the version, the generation of eight, and the class behind its length
	const classAt = 14
	magic := string(raw[:min(4, len(raw))])
	if magic != "URSF" && magic != "URSL" {
		return nil, false, nil
	}
	if len(raw) < classAt || len(raw) < classAt+int(raw[classAt-1]) {
		return nil, true, io.ErrUnexpectedEOF
	}
	if core == nil {
		return nil, true, errors.New("sealed by no device of the case")
	}
	_, path, found := strings.Cut(name, "net/"+core.NetworkId().String()+"/")
	if !found {
		return nil, true, errors.New("sealed for another network")
	}
	if path == "keychain.ur" {
		// the network's keys alone, which no store opens
		return nil, false, nil
	}
	local := core.LocalStore()
	if scratch, found := strings.CutPrefix(path, ".scratch/"); found {
		local, path = sidecar.ScratchStoreForTest(local), scratch
	}
	store, err := local.Directory("", string(raw[classAt:classAt+int(raw[classAt-1])]))
	if err != nil {
		return nil, true, err
	}
	if magic == "URSL" {
		log, err := sidecar.OpenSidecarStoreLog(store, path)
		if err == nil {
			err = log.Read(func(_ uint64, record []byte) error {
				content = append(append(content, record...), '\n')
				return nil
			})
		}
		if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
			err = nil
		}
		return content, true, err
	}
	reader, err := store.Open(path)
	if errors.Is(err, sidecar.ErrSidecarStoreAbsent) {
		// the device took it away since the list
		return nil, true, nil
	}
	if err != nil {
		return nil, true, err
	}
	content, err = io.ReadAll(reader)
	return content, true, errors.Join(err, reader.Close())
}

// The searches the broker gave an authorization, each once however often it was asked for or paid again.
func (self *userToolSearch) paidSearches() []sidecar.Id {
	t := self.t
	t.Helper()
	requestIds := []sidecar.Id{}
	for _, exchange := range self.wire.authorizations() {
		if exchange.status != http.StatusOK {
			continue
		}
		requestId, err := sidecar.IdFromBytes(exchange.authorize(t).RequestId)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(requestIds, requestId) {
			requestIds = append(requestIds, requestId)
		}
	}
	return requestIds
}

// Every request the compute block was sent, and its answer.
type userToolSearchWire struct {
	stateLock sync.Mutex
	kept      []*userToolSearchExchange
	losing    int
}

// One request the compute block was sent, and its answer.
type userToolSearchExchange struct {
	path    string
	status  int
	request []byte
	answer  []byte
	lost    bool
}

// Loses the next count answers to a search's authorization on their way back.
func (self *userToolSearchWire) lose(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.losing = count
}

// What crossed the wire so far.
func (self *userToolSearchWire) exchanges() []*userToolSearchExchange {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.kept)
}

// The authorization an exchange asked for, and nothing beside it.
func (self *userToolSearchExchange) authorize(t testing.TB) *protocol.ComputeSearchAuthorizeRequest {
	t.Helper()
	request := &protocol.ComputeSearchAuthorizeRequest{}
	if err := proto.Unmarshal(self.request, request); err != nil || len(request.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("the broker was sent something else than its request: %v", err)
	}
	return request
}

// The exchanges of the authorization's path.
func (self *userToolSearchWire) authorizations() []*userToolSearchExchange {
	return self.exchangesOf(userToolSearchAuthorizePath)
}

// The device's questions whether the broker takes its searches, asked before a query leaves.
func (self *userToolSearchWire) admissions() []*userToolSearchExchange {
	return self.exchangesOf(userToolSearchAdmissionPath)
}

func (self *userToolSearchWire) exchangesOf(path string) []*userToolSearchExchange {
	return slices.DeleteFunc(self.exchanges(), func(exchange *userToolSearchExchange) bool { return exchange.path != path })
}

// Passes the broker's requests on to the block at address, and keeps each with its answer.
func (self *userToolSearchWire) handler(address string) http.Handler {
	upstream := &url.URL{Scheme: "http", Host: address}
	proxy := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(upstream)
		request.Out.Host = request.In.Host
		for name, values := range request.In.Header {
			if strings.HasPrefix(name, "X-") {
				request.Out.Header[name] = values
			}
		}
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			proxy.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "unread", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		answer := httptest.NewRecorder()
		proxy.ServeHTTP(answer, r)
		exchange := &userToolSearchExchange{path: r.URL.Path, status: answer.Code, request: body, answer: answer.Body.Bytes()}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if 0 < self.losing && r.URL.Path == userToolSearchAuthorizePath {
				self.losing -= 1
				exchange.lost = true
			}
			self.kept = append(self.kept, exchange)
		}()
		maps.Copy(w.Header(), answer.Header())
		w.Header().Set("Content-Length", strconv.Itoa(len(exchange.answer)))
		w.WriteHeader(answer.Code)
		if exchange.lost {
			// the answer breaks off, as a connection that dies under it
			w.Write(exchange.answer[:len(exchange.answer)/2])
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		w.Write(exchange.answer)
	})
}

// A loopback listener on a free port.
func userToolSearchListen(t testing.TB) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

// A YAML mapping of literal blocks, as a vault file holds a chain and its key.
func userToolSearchLiteralFile(fields ...[2]string) []byte {
	var file bytes.Buffer
	for _, field := range fields {
		if !strings.Contains(strings.TrimSpace(field[1]), "\n") {
			fmt.Fprintf(&file, "%s: %s\n", field[0], strings.TrimSpace(field[1]))
			continue
		}
		fmt.Fprintf(&file, "%s: |\n", field[0])
		for _, line := range strings.Split(strings.TrimSpace(field[1]), "\n") {
			fmt.Fprintf(&file, "  %s\n", line)
		}
	}
	return file.Bytes()
}

// The signer checks its caller's certificate by the case's clock, which a case may move ahead by days.
const userToolSearchPkiLife = 7 * 24 * time.Hour

// The certificates the broker and the signer know each other by.
type userToolSearchPki struct {
	root                         string
	signerCertificate, signerKey string
	brokerCertificate, brokerKey string
}

// The certificates the broker and the signer know each other by.
func newUserToolSearchPki(t testing.TB) *userToolSearchPki {
	t.Helper()
	now := time.Now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "search signer test root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(userToolSearchPkiLife),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootDer, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(serial int64, name string, usage x509.ExtKeyUsage) (string, string) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(userToolSearchPkiLife),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
			DNSNames: []string{name}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		}, root, &key.PublicKey, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDer, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
			string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer}))
	}
	self := &userToolSearchPki{root: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDer}))}
	self.signerCertificate, self.signerKey = issue(2, "searchsigner.example", x509.ExtKeyUsageServerAuth)
	self.brokerCertificate, self.brokerKey = issue(3, "compute.example", x509.ExtKeyUsageClientAuth)
	return self
}

// The Owner's document over the rules her network began with: a saved document
// replaces them whole, so it carries them, each member's searches among them,
// beside a cap of dayMax searches a day.
func userToolSearchCap(t testing.TB, dayMax int64) string {
	t.Helper()
	const grants = `"grants": [`
	source := string(sidecar.AclImplicitPolicySource())
	if strings.Count(source, grants) != 1 {
		t.Fatalf("a network's first rules are written otherwise: %s", source)
	}
	return strings.Replace(source, grants, fmt.Sprintf(
		`"compute": {"search": {"enabled": true, "modes": ["fast"], "day_max": %d}}, `, dayMax)+grants+
		` { "src": ["autogroup:member"], "dst": ["compute:search"], "allow": ["query"] },`, 1)
}
