//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M13-06 joins the parts one web search crosses: an enrolled device's own search tool, the compute block through
// RunHost, the search signer through its own host and mTLS listener, their two Redis instances and Postgres, and the
// shipped jobs. The stand-ins are the parties outside URnetwork: Parallel's gateway, Base behind its two sources, and
// the publisher of the sanctions list.
//
// Every part but enrollment waits on one clock, which moves only when a case moves it. The signer's own database is the
// world's here, since the test environment grants a process one; production keeps them apart.

package sidecare2e

import (
	"bytes"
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
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/searchsignerhost"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

const (
	worldBlockSearchSigner = "searchsigner"
	// The service port the signer's mTLS listener takes in the world's block.
	searchFixtureSignerPort = 443
	// The signer's Redis, as its service would mount the file.
	searchFixtureSignerRedisFile = "redis-searchsigner.yml"

	// Base Sepolia's id, for which the signer's float asks nobody for USDC.
	searchFixtureChainId = 84532
	// The gateway's price in USDC's 6 decimals, the network's price for it, and the policy's ceiling.
	searchFixtureAmount  = uint64(10_000)
	searchFixtureCeiling = uint64(15_000)
	searchFixturePrice   = int64(12_000_000)
	searchFixtureFunding = 25 * computeLedgerCredit

	// How far one step moves the clock: the signer's settlement and watch interval, so each step frees one pass of them.
	searchFixtureStep = 2 * time.Second
)

// The world of one case.
type computeSearchWorld struct {
	*computeLedgerWorld
	base        *computetest.FakeBase
	parallel    *computetest.FakeParallel
	facilitator sidecar.WebSearchAddress
	fakePolicy  *computetest.FakeComputePolicy
	policy      *computetest.FakeSignedPolicy
	tickets     *computetest.FakeTicketHost
	line        *sidecar.WebSearchPolicyLine
	region      netip.Addr
	lists       *searchFixtureLists
	metrics     *sidecartest.FakeMetrics
	serviceLog  *searchFixtureServiceLog
	// Both blocks' vault files by name.
	files map[string][]byte
	// The ticket maps on their own instances, which a case loses.
	admissions   *server.RedisInstance
	signerRedis  *server.RedisInstance
	signerBlock  *worldBlock
	signerAuthor *searchFixtureAuthority
	brokerAuthor *searchFixtureAuthority
	// The broker's client certificate and key, in PEM.
	brokerCertificate [2]string
	// An operator's process on the signer's stores: it adds the facilitator, clears a stop and reads a day.
	operator *searchsigner.SearchSigner

	brokerLock sync.Mutex
	cache      *sidecar.AclGateCache
	abuse      *model.NetworkAbuseGate
}

// Runs one case on a private world whose clock stands at noon of the coming UTC day.
func runComputeSearchCase(t *testing.T, timeout time.Duration, run func(context.Context, *computeSearchWorld)) {
	t.Helper()
	env := e2eTestEnv()
	env.RedisInstanceDbs = 2 // the admissions' and the signer's
	env.Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		ledger := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), timeout)
		defer cancel()
		run(ctx, newComputeSearchWorld(t, ctx, ledger))
	})
}

// Bytes drawn from a label.
func searchFixtureBytes(label string) []byte {
	hash := sha256.Sum256([]byte("compute search fixture " + label))
	return hash[:]
}

// Starts the signer, then the broker that dials it.
func newComputeSearchWorld(t testing.TB, ctx context.Context, ledger *computeLedgerWorld) *computeSearchWorld {
	t.Helper()
	noon := ledger.clock.Now().UTC().Truncate(24 * time.Hour).Add(36*time.Hour + 5*time.Second)
	ledger.clock.AdvanceTo(noon)
	self := &computeSearchWorld{
		computeLedgerWorld: ledger, files: map[string][]byte{}, lists: &searchFixtureLists{},
		metrics: sidecartest.NewFakeMetrics(nil), serviceLog: &searchFixtureServiceLog{},
	}
	proxy, err := netip.ParseAddrPort(ledger.t3.Api().Settings().RemoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	self.region = proxy.Addr()

	self.base, err = computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: ledger.clock, Seed: t.Name(), ChainId: searchFixtureChainId})
	if err != nil {
		t.Fatal(err)
	}
	ledger.closes = append(ledger.closes, self.base.Close)
	gateway := computetest.DefaultFakeParallelSettings()
	// every fixture exit is loopback to the gateway, which would count the devices as one address
	gateway.RequestsPerMinute = 100_000
	self.parallel, err = computetest.NewFakeParallel(&computetest.FakeParallelArgs{Base: self.base, Clock: ledger.clock, Seed: t.Name(), Settings: gateway})
	if err != nil {
		t.Fatal(err)
	}
	ledger.closes = append(ledger.closes, self.parallel.Close)
	self.facilitator = sidecar.WebSearchAddress(self.parallel.Facilitator())

	payerKey := secp256k1.PrivKeyFromBytes(searchFixtureBytes("payer"))
	payer := sidecar.WebSearchAddressOfKey(payerKey.PubKey())
	self.base.Fund(computetest.FakeEvmAddress(payer), big.NewInt(1_000_000_000))
	signerKey, err := hpke.MLKEM768X25519().DeriveKeyPair(searchFixtureBytes("signer"))
	if err != nil {
		t.Fatal(err)
	}
	signerKeyBytes, err := signerKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	self.files[searchsigner.SearchSignerKeysFileName] = fmt.Appendf(nil, "payer_key: %s\nsigner_key: %s\n",
		hex.EncodeToString(payerKey.Serialize()), hex.EncodeToString(signerKeyBytes))
	self.line = &sidecar.WebSearchPolicyLine{
		Network: self.base.Network(), ChainId: self.base.ChainId(),
		Asset: sidecar.WebSearchAddress(self.base.Usdc()), AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer: payer, SignerKey: signerKey.PublicKey(),
		Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: searchFixtureCeiling}},
	}
	self.signPolicy()
	self.openEngine(ctx)
	self.publishCatalog(ctx)
	self.startSigner(ctx)
	self.startBroker(ctx)
	return self
}

// Signs the compute policy whose search line names this gateway, payer and signer, and seats its tickets.
func (self *computeSearchWorld) signPolicy() {
	self.t.Helper()
	fakePolicy, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: self.clock, Seed: self.t.Name()})
	if err != nil {
		self.t.Fatal(err)
	}
	policy := fakePolicy.NewPolicy(1)
	if policy.Search, err = sidecar.WebSearchPolicyLineJson(self.line); err != nil {
		self.t.Fatal(err)
	}
	signed, err := fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		self.t.Fatal(err)
	}
	batch, err := fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		self.t.Fatal(err)
	}
	tickets := fakePolicy.NewTicketHost()
	tickets.Publish(signed)
	tickets.Sit(batch)
	self.fakePolicy, self.policy, self.tickets = fakePolicy, signed, tickets
}

// Records the pass of the engine's gate, as an operator does: until then the broker takes no search for it (owner decision
// 1498).
func (self *computeSearchWorld) openEngine(ctx context.Context) {
	self.t.Helper()
	gate, known := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdParallel)
	if !known {
		self.t.Fatal("the search engine has no gate")
	}
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	if _, err := computeservice.NewComputeProviderStore(db, nil).RecordGate(ctx, computeservice.ComputeProviderIdParallel,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "fixture operator"}, self.clock.Now()); err != nil {
		self.t.Fatalf("open the search engine: %v", err)
	}
}

// Publishes a catalog whose search section prices every mode alike, through the broker's own store.
func (self *computeSearchWorld) publishCatalog(ctx context.Context) {
	self.t.Helper()
	section := &protocol.WebSearchCatalogSection{}
	for _, mode := range sidecar.WebSearchModes {
		section.Entries = append(section.Entries, &protocol.WebSearchCatalogEntry{
			Engine: sidecar.WebSearchEngineParallel, Mode: mode, NanoUsdPerSearch: searchFixturePrice,
		})
	}
	body, err := proto.Marshal(section)
	if err != nil {
		self.t.Fatal(err)
	}
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	now := self.clock.Now()
	err = computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Sections: []*protocol.InferCatalogSection{
			{Name: computeservice.ComputeSearchCatalogSectionName, Body: body},
		}},
	})
	if err != nil {
		self.t.Fatalf("publish the search catalog: %v", err)
	}
}

// Leases a Redis database of its own for a block's instance and serves its vault file.
func (self *computeSearchWorld) leaseRedis(ctx context.Context, fileName string) *server.RedisInstance {
	self.t.Helper()
	contents, release := server.Testing_LeaseRedisDb(ctx, self.t.Name())
	self.closes = append(self.closes, release)
	self.closes = append(self.closes, server.Vault.PushSimpleResource(fileName, contents))
	instance, err := server.OpenRedisInstance(fileName, nil)
	if err != nil {
		self.t.Fatal(err)
	}
	self.closes = append(self.closes, instance.Close)
	return instance
}

// Migrates the signer's tables, starts its host and adds the gateway's facilitator as an operator does.
func (self *computeSearchWorld) startSigner(ctx context.Context) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	for _, migration := range searchsigner.SearchSignerMigrations() {
		err := db.Tx(ctx, func(tx operator.DbTx) error {
			_, err := tx.Exec(ctx, migration.Sql)
			return err
		})
		if err != nil {
			self.t.Fatalf("apply the signer's %s: %v", migration.Id, err)
		}
	}
	self.signerRedis = self.leaseRedis(ctx, searchFixtureSignerRedisFile)
	now := self.clock.Now()
	self.signerAuthor = newSearchFixtureAuthority(self.t, "signer authority", now)
	self.brokerAuthor = newSearchFixtureAuthority(self.t, "broker authority", now)
	certificate, key := self.signerAuthor.issue(self.t, "searchsigner.example", x509.ExtKeyUsageServerAuth, now)
	self.files[searchsigner.SearchSignerServerFileName] = searchFixtureLiteralFile(
		[2]string{"certificate", certificate}, [2]string{"key", key}, [2]string{"ca", self.brokerAuthor.pem})

	self.signerBlock = &worldBlock{
		world: self.World, name: worldBlockSearchSigner, directPorts: []int{searchFixtureSignerPort},
		fixedAddresses: map[int]netip.AddrPort{},
		run: func(ctx context.Context, listeners *worldBlockListeners) error {
			return self.runSigner(ctx, listeners, db)
		},
	}
	self.blocks = append(self.blocks, self.signerBlock)
	passes := self.signerPasses()
	if err := self.Start(worldBlockSearchSigner); err != nil {
		self.t.Fatalf("start the search signer: %v", err)
	}
	// the broker's file names this address, so every later run takes it again
	address, err := netip.ParseAddrPort(self.signerBlock.DirectAddress(searchFixtureSignerPort))
	if err != nil {
		self.t.Fatal(err)
	}
	self.signerBlock.fixedAddresses[searchFixtureSignerPort] = address

	settings := searchsigner.DefaultSearchSignerSettings()
	settings.Enabled = true
	sources, err := self.baseSources(settings)
	if err != nil {
		self.t.Fatal(err)
	}
	redis := sidecarhost.NewInstanceRedis(nil, self.signerRedis)
	self.operator, err = searchsigner.NewSearchSigner(ctx, &searchsigner.SearchSignerHost{
		SecretFile: self.secretFile, Policy: self.searchPolicy, Db: db, Redis: redis,
		RedisPersistence: searchFixturePersistence(redis), BaseSources: sources, Clock: self.clock,
		Metrics: sidecartest.NewFakeMetrics(nil), Log: sidecar.NewNoopLogger(),
	}, settings)
	if err != nil {
		self.t.Fatalf("open the signer's stores for an operator: %v", err)
	}
	self.closes = append(self.closes, self.operator.Close)
	if err := self.operator.AddFacilitator(ctx, self.facilitator); err != nil {
		self.t.Fatalf("add the gateway's facilitator: %v", err)
	}
	self.awaitSigner(ctx, passes)
}

// Waits for this run of the signer to have read Base's finalized head and fetched the sanctions list, before which it
// signs nothing. passes are the two jobs' counts before the run started.
func (self *computeSearchWorld) awaitSigner(ctx context.Context, passes [2]float64) {
	self.t.Helper()
	self.driveUntil(ctx, "the signer's cursor and sanctions list", func() (bool, error) {
		now := self.signerPasses()
		return passes[0] < now[0] && passes[1] < now[1], nil
	})
}

// How many passes of the settlement and of the list's job have ended well, across the signer's runs.
func (self *computeSearchWorld) signerPasses() [2]float64 {
	return [2]float64{
		self.metrics.Value("urnetwork_compute_signer_job_passes_total", searchsigner.SearchSignerJobSettle, "ok"),
		self.metrics.Value("urnetwork_compute_signer_job_passes_total", searchsigner.SearchSignerJobSanctionsList, "ok"),
	}
}

// Moves the clock to five seconds into the next minute, so a case knows the minute its searches are admitted in.
func (self *computeSearchWorld) nextMinute() time.Time {
	minute := self.clock.Now().UTC().Truncate(time.Minute).Add(time.Minute)
	self.clock.AdvanceTo(minute.Add(5 * time.Second))
	return minute
}

// Both of Base's sources, over the clients a block builds.
func (self *computeSearchWorld) baseSources(settings *searchsigner.SearchSignerSettings) ([]searchsigner.SearchBaseSource, error) {
	sources := []searchsigner.SearchBaseSource{}
	for _, kind := range []computetest.FakeBaseSourceKind{computetest.FakeBaseCdp, computetest.FakeBaseAlchemy} {
		source, err := searchsigner.NewSearchBaseRpcSource(string(kind), self.base.Source(kind).Url(), self.base.HttpClient(), settings)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

// What redis keeps, as the signer's host asks it.
func searchFixturePersistence(redis *sidecarhost.Redis) func(ctx context.Context) (*searchsigner.SearchSignerRedisPersistence, error) {
	return func(ctx context.Context) (*searchsigner.SearchSignerRedisPersistence, error) {
		kept, err := redis.Persistence(ctx)
		if err != nil {
			return nil, err
		}
		return &searchsigner.SearchSignerRedisPersistence{Snapshots: kept.Snapshots, AppendOnly: kept.AppendOnly}, nil
	}
}

// One run of the signer's block on its retained stores.
func (self *computeSearchWorld) runSigner(ctx context.Context, listeners *worldBlockListeners, db operator.Db) error {
	defer listeners.close()
	sources, err := self.baseSources(searchsigner.DefaultSearchSignerSettings())
	if err != nil {
		return err
	}
	redis := sidecarhost.NewInstanceRedis(nil, self.signerRedis)
	return searchsignerhost.RunHost(ctx, nil, &searchsignerhost.HostDeps{
		Db: db, Redis: redis, RedisPersistence: searchFixturePersistence(redis), SecretFile: self.secretFile,
		Policy: self.searchPolicy, BaseSources: sources, Egress: &http.Client{Transport: self.lists},
		SchemaReady:    func(context.Context) (bool, string, error) { return true, "", nil },
		SigningEnabled: func() bool { return true },
		Clock:          self.clock, Metrics: self.metrics, WarpStatus: &router.WarpStatusState{},
		StatusListener: listeners.status, SignerListener: listeners.direct[searchFixtureSignerPort],
	}, 0, searchFixtureSignerPort)
}

// Writes the broker's client file and its admissions instance's, then starts its block.
func (self *computeSearchWorld) startBroker(ctx context.Context) {
	self.t.Helper()
	self.admissions = self.leaseRedis(ctx, computehost.HostAdmissionsRedisFileName)
	certificate, key := self.brokerAuthor.issue(self.t, "broker", x509.ExtKeyUsageClientAuth, self.clock.Now())
	self.brokerCertificate = [2]string{certificate, key}
	self.files[computeservice.ComputeSearchSignerClientFileName] = searchFixtureLiteralFile(
		[2]string{"url", "https://" + self.signerBlock.DirectAddress(searchFixtureSignerPort)},
		[2]string{"certificate", certificate}, [2]string{"key", key}, [2]string{"ca", self.signerAuthor.pem})
	self.Block(worldBlockComputeLedger).run = self.runBroker
	if err := self.Start(worldBlockComputeLedger); err != nil {
		self.t.Fatalf("start the search broker: %v", err)
	}
}

// One run of the compute block. It opens its admissions instance from its own vault file.
func (self *computeSearchWorld) runBroker(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	cache, closeCache, err := self.t3.AddGate(worldBlockComputeLedger)
	if err != nil {
		return err
	}
	defer closeCache()
	abuse := model.NewAbuseGate(ctx, nil, nil)
	defer abuse.Close()
	func() {
		self.brokerLock.Lock()
		defer self.brokerLock.Unlock()
		self.cache, self.abuse = cache, abuse
	}()
	return computehost.RunHost(ctx, worldComputeHostSettings(), &computehost.HostDeps{
		AuthState: computeservice.NewComputeAuthState(cache, self.revocations(), sidecar.RealClock{}),
		Clusters:  self.clusters(), Env: self.env, Policy: self.searchPolicy, SecretFile: self.secretFile,
		RegionLookup: directFixtureRegion{address: self.region}, Clock: self.clock, Abuse: abuse,
		ServiceTokens: self.t3.ServiceTokens(), ServiceLog: self.serviceLog,
		StatusListener: listeners.status, WarpStatus: &router.WarpStatusState{},
	}, 0)
}

// The newest verified policy, as both blocks read it.
func (self *computeSearchWorld) searchPolicy() *sidecar.ComputePolicy {
	return self.policy.Policy
}

// The signer's API as the reconciliation reaches it, over the broker's own mTLS credentials.
func (self *computeSearchWorld) signerClient() computeservice.SearchSignerClient {
	self.t.Helper()
	certificate, err := tls.X509KeyPair([]byte(self.brokerCertificate[0]), []byte(self.brokerCertificate[1]))
	if err != nil {
		self.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(self.signerAuthor.certificate)
	transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{certificate}, RootCAs: roots, MinVersion: tls.VersionTLS13,
	}}
	self.closes = append(self.closes, transport.CloseIdleConnections)
	client, err := computeservice.NewSearchSignerHttpClient("https://"+self.signerBlock.DirectAddress(searchFixtureSignerPort), &http.Client{Transport: transport}, nil)
	if err != nil {
		self.t.Fatal(err)
	}
	return client
}

// Either block's vault file of name.
func (self *computeSearchWorld) secretFile(name string) ([]byte, error) {
	contents, ok := self.files[name]
	if !ok {
		return nil, fmt.Errorf("%w: the search fixture holds no %s", server.ErrResourceNotFound, name)
	}
	return bytes.Clone(contents), nil
}

// Moves the clock a step at a time until check holds. The blocks' loops wait on this clock, so a step frees at most one
// pass of each, and a slow pass costs more steps rather than a missed one.
func (self *computeSearchWorld) driveUntil(ctx context.Context, phase string, check func() (bool, error)) {
	self.t.Helper()
	self.awaitSearch(ctx, phase, func() { self.clock.Advance(searchFixtureStep) }, check)
}

// Waits until check holds with the clock standing.
func (self *computeSearchWorld) awaitStanding(ctx context.Context, phase string, check func() (bool, error)) {
	self.t.Helper()
	self.awaitSearch(ctx, phase, func() {}, check)
}

// Runs step until check holds or ctx ends, for searches that move on only as something is done.
func (self *computeSearchWorld) awaitSearch(ctx context.Context, phase string, step func(), check func() (bool, error)) {
	self.t.Helper()
	interval := time.NewTicker(100 * time.Millisecond)
	defer interval.Stop()
	for {
		ok, err := check()
		if ok {
			return
		}
		step()
		select {
		case <-ctx.Done():
			self.t.Fatalf("waiting for %s: %v", phase, errors.Join(ctx.Err(), err))
		case <-interval.C:
		}
	}
}

// Finalizes everything mined so far on Base.
func (self *computeSearchWorld) finalize() {
	self.t.Helper()
	latest, _, _ := self.base.Heads()
	if err := self.base.Finalize(latest); err != nil {
		self.t.Fatal(err)
	}
}

// The signer's settlement has read Base's finalized head, so everything final by then is judged.
func (self *computeSearchWorld) awaitSettled(ctx context.Context) {
	self.t.Helper()
	_, _, finalized := self.base.Heads()
	self.driveUntil(ctx, "the signer to read the finalized head", func() (bool, error) {
		block, err := self.queryInt(ctx, `SELECT COALESCE(MAX(block_number), -1) FROM search_signer_cursor WHERE name = 'finalized'`)
		return int64(finalized) <= block, err
	})
}

// The broker has answered every authorization the signer holds as final.
func (self *computeSearchWorld) awaitAnswered(ctx context.Context) {
	self.t.Helper()
	self.awaitSettled(ctx)
	self.driveUntil(ctx, "the broker to answer the signer's reports", func() (bool, error) {
		open, err := self.queryInt(ctx, `SELECT count(*) FROM search_signer_nonce WHERE outcome <> 0 AND answer = 0`)
		return open == 0, err
	})
}

// One integer the world's database answers.
func (self *computeSearchWorld) queryInt(ctx context.Context, query string, args ...any) (int64, error) {
	db, err := self.env.Db()
	if err != nil {
		return 0, err
	}
	value := int64(0)
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return errors.Join(rows.Err(), errors.New("the query answered no row"))
		}
		return rows.Scan(&value)
	}, operator.DbReadOnly)
	return value, err
}

// Requires want of a count.
func (self *computeSearchWorld) requireCount(ctx context.Context, what string, want int64, query string, args ...any) {
	self.t.Helper()
	got, err := self.queryInt(ctx, query, args...)
	if err != nil || got != want {
		self.t.Fatalf("%s: %d, %v, want %d", what, got, err, want)
	}
}

// The signer's totals for the UTC day of at.
func (self *computeSearchWorld) signerDay(ctx context.Context, at time.Time) *protocol.SearchSignerDay {
	self.t.Helper()
	day, err := self.operator.Day(ctx, &protocol.SearchSignerDayRequest{DayS: at.UTC().Truncate(24 * time.Hour).Unix()})
	if err != nil {
		self.t.Fatalf("read the signer's day: %v", err)
	}
	return day
}

// Requires a day's counts, each value the gateway's price for every search counted.
func (self *computeSearchWorld) requireSignerDay(ctx context.Context, at time.Time, issued, settled, attributed, unattributed uint64) {
	self.t.Helper()
	day := self.signerDay(ctx, at)
	if day.GetIssuedCount() != issued || day.GetSettledCount() != settled || day.GetAttributedCount() != attributed || day.GetUnattributedCount() != unattributed {
		self.t.Fatalf("the signer's day reads %v, want issued %d, settled %d, attributed %d, unattributed %d", day, issued, settled, attributed, unattributed)
	}
	if day.GetSettledValue() != settled*searchFixtureAmount || day.GetAttributedValue() != attributed*searchFixtureAmount || day.GetUnattributedValue() != unattributed*searchFixtureAmount {
		self.t.Fatalf("the signer's day values do not match its counts: %v", day)
	}
}

// Drops every key of one block's Redis, as an instance that keeps nothing does when it restarts.
func (self *computeSearchWorld) loseRedis(ctx context.Context, instance *server.RedisInstance) {
	self.t.Helper()
	if err := instance.Do(ctx, func(client server.RedisClient) error {
		return client.FlushDB(ctx).Err()
	}); err != nil {
		self.t.Fatalf("lose the block's Redis: %v", err)
	}
}

// The sanctions list's publisher.
type searchFixtureLists struct {
	stateLock sync.Mutex
	listed    []sidecar.WebSearchAddress
	fetches   int
}

// Lists address from the publisher's next answer on.
func (self *searchFixtureLists) list(address sidecar.WebSearchAddress) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listed = append(self.listed, address)
}

// How often the list was fetched.
func (self *searchFixtureLists) fetchCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.fetches
}

// Serves the list's publication and refuses every other address, so the signer reaches nothing else.
func (self *searchFixtureLists) RoundTrip(request *http.Request) (*http.Response, error) {
	source := searchsigner.DefaultSearchSignerSettings().ListSources[0]
	if request.Method != http.MethodGet || request.URL.String() != source.Url {
		return nil, errors.New("the search fixture publishes the sanctions list alone")
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.fetches += 1
	var body strings.Builder
	body.WriteString("<?xml version=\"1.0\"?>\n<sdnList><sdnEntry><uid>1</uid><lastName>EXAMPLE</lastName><idList>")
	addresses := append([]sidecar.WebSearchAddress{{19: 0xa1}}, self.listed...)
	for index, address := range addresses {
		fmt.Fprintf(&body, "<id><uid>%d</uid><idType>Digital Currency Address - ETH</idType><idNumber>%s</idNumber></id>", index+2, address.Hex())
	}
	body.WriteString("</idList></sdnEntry></sdnList>")
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Request: request,
		Body: io.NopCloser(strings.NewReader(body.String())), ContentLength: int64(body.Len()),
	}, nil
}

// An authority both ends of the signer's mTLS pin.
type searchFixtureAuthority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	pem         string
}

// Makes an authority that outlives every clock move of a case.
func newSearchFixtureAuthority(t testing.TB, name string, now time.Time) *searchFixtureAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: now.AddDate(0, 0, -30), NotAfter: now.AddDate(1, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &searchFixtureAuthority{certificate: certificate, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// Issues a leaf for one end, its certificate and key in PEM. The signer's is dialed by its loopback address.
func (self *searchFixtureAuthority) issue(t testing.TB, name string, usage x509.ExtKeyUsage, now time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name},
		NotBefore: now.AddDate(0, 0, -30), NotAfter: now.AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	if usage == x509.ExtKeyUsageServerAuth {
		template.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.certificate, &key.PublicKey, self.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDer, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer}))
}

// A vault file of literal blocks, in order.
func searchFixtureLiteralFile(fields ...[2]string) []byte {
	var body bytes.Buffer
	for _, field := range fields {
		fmt.Fprintf(&body, "%s: |-\n", field[0])
		for _, line := range strings.Split(strings.TrimSpace(field[1]), "\n") {
			fmt.Fprintf(&body, "  %s\n", line)
		}
	}
	return body.Bytes()
}

// A device that searches through its own tool.
type searchFixtureDevice struct {
	world    *computeSearchWorld
	device   *sidecart3.T3Device
	tool     *sidecar.WebSearchTool
	broker   *searchFixtureBroker
	policy   *computetest.FakePolicyDevice
	pricing  *searchFixturePricing
	outcomes *sidecar.WebSearchOutcomeLog
	agentId  sidecar.Id
}

// Enrolls a funded network whose devices hold the verified policy, before anyone accepted anything.
func (self *computeSearchWorld) addSearchDevices(ctx context.Context, name string, count int) []*searchFixtureDevice {
	self.t.Helper()
	// the acknowledgment is a sealed record of the member's vault, which needs the network's storage entitlement
	account, err := self.T3().AddNetwork(ctx, name)
	if err != nil {
		self.t.Fatal(err)
	}
	if err := self.VerifyNetwork(ctx, &WorldNetwork{T3Network: account}, true, nil); err != nil {
		self.t.Fatal(err)
	}
	network, err := self.addNetworkDevices(ctx, account, count, func(name string, settings *sidecar.SidecarSettings) {
		self.configureDevice(name, settings)
		settings.Infer.ComputeServiceRetryCount = 1
		settings.Infer.ComputeServiceRetryAfterMaxDuration = time.Millisecond
		settings.Attest.FetchBaseUrls = nil
	})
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
	networkId := network.Owner().Sidecar().Identity().NetworkId
	self.paidLot(ctx, networkId, searchFixtureFunding)
	if _, err := computeledger.ComputeRebuild(self.env, ctx, self.settings, networkId, self.inferenceBudgets); err != nil {
		self.t.Fatalf("warm the network's projection: %v", err)
	}
	self.awaitSearchCaller(ctx, network.Clients[len(network.Clients)-1])
	devices := []*searchFixtureDevice{}
	for _, device := range network.Clients {
		devices = append(devices, self.attachSearchDevice(ctx, device))
	}
	return devices
}

// Waits for the broker's current run to know the device and its network's standing.
func (self *computeSearchWorld) awaitSearchCaller(ctx context.Context, device *sidecart3.T3Device) {
	self.t.Helper()
	networkId := device.Sidecar().Identity().NetworkId
	version := device.Follower().Client().Pin().GetVersion()
	cache, abuse := func() (*sidecar.AclGateCache, *model.NetworkAbuseGate) {
		self.brokerLock.Lock()
		defer self.brokerLock.Unlock()
		return self.cache, self.abuse
	}()
	cache.Changed(networkId)
	self.awaitStanding(ctx, "the broker to know its caller", func() (bool, error) {
		snapshot, state := cache.State(networkId)
		standing, loaded := abuse.Standing(connect.Id(networkId))
		return state == sidecar.AclGateLoaded && snapshot != nil && version <= snapshot.Pin.GetVersion() &&
			loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended, nil
	})
}

// Gives the device's own search tool the signed policy, the broker's catalog and the way out to the gateway.
func (self *computeSearchWorld) attachSearchDevice(ctx context.Context, device *sidecart3.T3Device) *searchFixtureDevice {
	self.t.Helper()
	core := device.Sidecar()
	policy, err := self.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.policy, Sources: []sidecar.ComputePolicySource{self.tickets}})
	if err != nil {
		self.t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		self.t.Fatal(err)
	}
	keeps := &directFixtureEvents{}
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.apiClient(),
		ProviderRoots: self.parallel.RootCAs(), Settlement: keeps, Reporter: keeps, Marks: directFixtureMarks{device: core},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	outcomes, err := sidecar.NewWebSearchOutcomeLog(&sidecar.WebSearchOutcomeLogArgs{Store: sidecartest.NewFakeStore().Root(), Clock: self.clock})
	if err != nil {
		self.t.Fatal(err)
	}
	result := &searchFixtureDevice{
		world: self, device: device, broker: &searchFixtureBroker{client: infer.Broker}, policy: policy,
		pricing: &searchFixturePricing{world: self, device: device}, outcomes: outcomes, agentId: sidecar.NewId(),
	}
	if err := result.pricing.RefreshCatalog(ctx); err != nil {
		self.t.Fatal(err)
	}
	err = core.InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
		PolicyStore: policy.Store, PolicyGate: policy.Gate, Pricing: result.pricing, Broker: result.broker,
		Egress: searchFixtureEgress{parallel: self.parallel}, RootCAs: self.parallel.RootCAs(), Outcomes: outcomes, Clock: self.clock,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if result.tool, err = core.WebSearchTool(); err != nil {
		self.t.Fatal(err)
	}
	return result
}

// Publishes the clause once and lets the devices' owner accept it.
func (self *computeSearchWorld) acceptClause(ctx context.Context, device *searchFixtureDevice) {
	self.t.Helper()
	terms, err := self.client(device.device).Terms(ctx)
	if err != nil || terms == nil || terms.WebSearchClause == nil {
		self.t.Fatalf("read the published web search clause: %+v, %v", terms, err)
	}
	if _, err := self.client(device.device).AcceptTerms(ctx, terms.WebSearchClause.Version); err != nil {
		self.t.Fatalf("accept the web search clause: %v", err)
	}
}

// Publishes the clause the compute terms carry for web search.
func (self *computeSearchWorld) publishClause() {
	self.t.Helper()
	self.closes = append(self.closes, installWorldSearchTerms(self.settings, "A synthetic web search clause."))
}

// Shows the device's person the gateway's disclosure and confirms it.
func (self *searchFixtureDevice) acknowledge(ctx context.Context) {
	self.world.t.Helper()
	list, err := self.device.Sidecar().ComputeDisclosures(ctx, "en")
	if err != nil {
		self.world.t.Fatal(err)
	}
	for _, shown := range list.Disclosures {
		if shown.Id == searchFixtureDisclosure {
			err := self.device.Sidecar().AckComputeDisclosureShown(ctx, sidecar.ComputeDisclosureShown{
				Id: shown.Id, Version: shown.Version, Revision: shown.Revision, Locale: shown.Locale,
			}, sidecar.SidecarActConfirmed)
			if err != nil {
				self.world.t.Fatalf("confirm the gateway's disclosure: %v", err)
			}
			return
		}
	}
	self.world.t.Fatalf("the verified policy shows no %s", searchFixtureDisclosure)
}

const searchFixtureDisclosure = "search:parallel"

// Enrolls a funded network ready to search: the clause accepted and every device's disclosure confirmed.
func (self *computeSearchWorld) addSearchers(ctx context.Context, name string, count int) []*searchFixtureDevice {
	self.t.Helper()
	devices := self.addSearchDevices(ctx, name, count)
	self.acceptClause(ctx, devices[0])
	for _, device := range devices {
		device.acknowledge(ctx)
	}
	return devices
}

// The device's network.
func (self *searchFixtureDevice) networkId() sidecar.Id {
	return self.device.Sidecar().Identity().NetworkId
}

// One search by the device's agent.
func (self *searchFixtureDevice) search(ctx context.Context, objective string) (*sidecar.WebSearchSurfaceAnswer, error) {
	return self.searchAs(ctx, self.agentId, objective)
}

// One search charged to agentId.
func (self *searchFixtureDevice) searchAs(ctx context.Context, agentId sidecar.Id, objective string) (*sidecar.WebSearchSurfaceAnswer, error) {
	return self.tool.SearchSurface(ctx, &sidecar.WebSearchSurfaceArgs{
		Surface: sidecar.WebSearchSurfaceTerminal, Objective: objective, Queries: []string{objective + " query"}, AgentId: &agentId,
	})
}

// One search that has to be served at the published price.
func (self *searchFixtureDevice) requireSearch(ctx context.Context, objective string) *sidecar.WebSearchSurfaceAnswer {
	self.world.t.Helper()
	answer, err := self.search(ctx, objective)
	if err != nil {
		self.world.t.Fatalf("search %q: %v", objective, err)
	}
	if answer.Results == 0 || answer.PriceNanoUsd != searchFixturePrice || len(answer.Stub.Payments) == 0 {
		self.world.t.Fatalf("search %q answered %+v", objective, answer)
	}
	return answer
}

// One search the device has to refuse or be refused with code.
func (self *searchFixtureDevice) requireRefused(ctx context.Context, objective string, code string) error {
	self.world.t.Helper()
	answer, err := self.search(ctx, objective)
	if err == nil || sidecar.WebSearchErrorCode(err) != code {
		self.world.t.Fatalf("search %q answered %+v, %v, want %s", objective, answer, err, code)
	}
	return err
}

// The reason the broker gave a refused search.
func searchRefusalReason(err error) string {
	var refusal *sidecar.ComputeServiceError
	if errors.As(err, &refusal) {
		return refusal.Reason
	}
	return ""
}

// Asks the broker for one authorization as the device's client does, with a nonce of its own and no gateway behind it.
// The device's client paces itself below the broker's limits, which this reaches.
func (self *searchFixtureDevice) authorize(ctx context.Context, amount uint64) (*protocol.ComputeSearchAuthorization, error) {
	settings := sidecar.DefaultWebSearchSettings()
	line := self.world.line
	nonce := make([]byte, settings.NonceByteCount)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	payTo := sidecar.WebSearchAddress(searchFixtureBytes("payee " + hex.EncodeToString(nonce))[:len(sidecar.WebSearchAddress{})])
	sealed, answerKey, err := sidecar.WebSearchSealPayee(line.SignerKey, &protocol.SearchPayee{PayTo: payTo[:], Nonce: nonce},
		&sidecar.WebSearchSealBinding{Engine: sidecar.WebSearchEngineParallel, Amount: amount, Asset: line.Asset, Network: line.Network}, settings)
	if err != nil {
		return nil, err
	}
	requestId := sidecar.NewId()
	answer := &protocol.ComputeSearchAuthorizeResponse{}
	err = self.broker.client.Post(ctx, "/v1/search/authorize", &protocol.ComputeSearchAuthorizeRequest{
		CatalogVersion: 1, RequestId: requestId.Bytes(), Attempt: 1, AgentId: self.agentId.Bytes(), SealedPayee: sealed,
		Amount: amount, Asset: line.Asset[:], Network: line.Network, Engine: sidecar.WebSearchEngineParallel,
	}, answer, 0)
	if err != nil {
		return nil, err
	}
	authorization, err := sidecar.WebSearchOpenAuthorization(answerKey, answer.GetSealedAuthorization())
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(authorization.GetNonce(), nonce) || !bytes.Equal(authorization.GetTo(), payTo[:]) || authorization.GetValue() != amount {
		return nil, errors.New("the signer signed another payment than the device asked for")
	}
	return authorization, nil
}

// The operation one payment was admitted under.
func (self *searchFixtureDevice) op(ctx context.Context, payment *sidecar.WebSearchStubPayment) *computemodel.ComputeOp {
	self.world.t.Helper()
	requestId, err := hex.DecodeString(payment.RequestId)
	if err != nil {
		self.world.t.Fatal(err)
	}
	opKey, _, err := computeledger.ComputeOpKeyForSearch(self.world.settings, self.networkId(), sidecar.Id(requestId), int16(payment.Attempt), time.Unix(payment.MinuteS, 0))
	if err != nil {
		self.world.t.Fatal(err)
	}
	op, err := computemodel.ComputeOpGet(self.world.env, ctx, self.networkId(), opKey)
	if err != nil {
		self.world.t.Fatalf("read the search's operation: %v", err)
	}
	return op
}

// Requires the network's balance as its owner reads it.
func (self *searchFixtureDevice) requireBalance(ctx context.Context, phase string, spent int64, held int64) {
	self.world.t.Helper()
	balance, err := self.world.client(self.device).Balance(ctx)
	if err != nil {
		self.world.t.Fatalf("%s: read the balance: %v", phase, err)
	}
	if balance.HeldNanoUsd != held || balance.AvailableNanoUsd != searchFixtureFunding-spent-held {
		self.world.t.Fatalf("%s: %d is held and %d available, want %d and %d", phase, balance.HeldNanoUsd, balance.AvailableNanoUsd, held, searchFixtureFunding-spent-held)
	}
}

// The broker as the device reaches it, keeping what crossed and able to lose an answer on its way back.
type searchFixtureBroker struct {
	client *sidecar.ComputeServiceClient

	stateLock sync.Mutex
	requests  []*protocol.ComputeSearchAuthorizeRequest
	answers   []*protocol.ComputeSearchAuthorizeResponse
	lose      int
}

// See sidecar.WebSearchBroker.
func (self *searchFixtureBroker) CheckAdmission(ctx context.Context) error {
	return self.client.Get(ctx, "/v1/search/admission", nil, 0)
}

// See sidecar.WebSearchBroker.
func (self *searchFixtureBroker) Authorize(ctx context.Context, request *protocol.ComputeSearchAuthorizeRequest) (*protocol.ComputeSearchAuthorizeResponse, error) {
	answer := &protocol.ComputeSearchAuthorizeResponse{}
	if err := self.client.Post(ctx, "/v1/search/authorize", request, answer, 0); err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.requests = append(self.requests, proto.Clone(request).(*protocol.ComputeSearchAuthorizeRequest))
	self.answers = append(self.answers, proto.Clone(answer).(*protocol.ComputeSearchAuthorizeResponse))
	if 0 < self.lose {
		self.lose -= 1
		return nil, errors.New("the search fixture lost the broker's answer")
	}
	return answer, nil
}

// See sidecar.WebSearchBroker.
func (self *searchFixtureBroker) ReportOutcomes(ctx context.Context, request *protocol.ComputeSearchOutcomesRequest) error {
	return self.client.Post(ctx, "/v1/search/outcomes", request, nil, 0)
}

// Loses the next count answers after the broker gave them.
func (self *searchFixtureBroker) loseAnswers(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lose = count
}

// Every admitted request with the broker's answer to it, in order.
func (self *searchFixtureBroker) admitted() ([]*protocol.ComputeSearchAuthorizeRequest, []*protocol.ComputeSearchAuthorizeResponse) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*protocol.ComputeSearchAuthorizeRequest{}, self.requests...), append([]*protocol.ComputeSearchAuthorizeResponse{}, self.answers...)
}

// The catalog's price as this device reads it from the broker. The deployment takes the policy's line from the device's
// own verified policy, so Line is never asked here.
type searchFixturePricing struct {
	world  *computeSearchWorld
	device *sidecart3.T3Device

	stateLock sync.Mutex
	version   uint64
	prices    map[string]int64
}

// See sidecar.WebSearchPolicy.
func (self *searchFixturePricing) Line(context.Context) (*sidecar.WebSearchPolicyLine, error) {
	return nil, errors.New("the search fixture's prices name no policy line")
}

// See sidecar.WebSearchPolicy.
func (self *searchFixturePricing) Price(_ context.Context, engine string, mode string) (*sidecar.WebSearchPrice, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	price, ok := self.prices[engine+"/"+mode]
	if !ok {
		return nil, fmt.Errorf("the broker's catalog lists no %s/%s", engine, mode)
	}
	return &sidecar.WebSearchPrice{CatalogVersion: self.version, NanoUsdPerSearch: price}, nil
}

// See sidecar.WebSearchPolicy.
func (self *searchFixturePricing) RefreshCatalog(ctx context.Context) error {
	status, answer := self.world.catalog(ctx, self.device, worldBlockComputeLedger)
	if status != http.StatusOK {
		return fmt.Errorf("the broker's catalog answered %d", status)
	}
	prices := map[string]int64{}
	for _, section := range answer.GetSections() {
		if section.GetName() != computeservice.ComputeSearchCatalogSectionName {
			continue
		}
		body := &protocol.WebSearchCatalogSection{}
		if err := proto.Unmarshal(section.GetBody(), body); err != nil {
			return err
		}
		for _, entry := range body.GetEntries() {
			prices[entry.GetEngine()+"/"+entry.GetMode()] = entry.GetNanoUsdPerSearch()
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.version, self.prices = answer.GetVersion(), prices
	return nil
}

// The way out of one search: an exit of its own, whose dials the gateway's listener answers.
type searchFixtureEgress struct {
	parallel *computetest.FakeParallel
}

// One way out to the search provider, by the exit it takes.
type searchFixtureSession struct {
	parallel *computetest.FakeParallel
	exit     string
}

// See sidecar.WebSearchDialer.
func (self searchFixtureEgress) Session(_ context.Context, args *sidecar.WebSearchSessionArgs) (sidecar.WebSearchSession, error) {
	if args.Egress != sidecar.AclComputeEgressAuto {
		return nil, errors.New("a search left by an exit of the network's own")
	}
	return &searchFixtureSession{parallel: self.parallel, exit: sidecar.NewId().String()}, nil
}

func (self *searchFixtureSession) Exit() string {
	return self.exit
}

func (self *searchFixtureSession) DialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	return self.parallel.DialContext(ctx, network, address)
}

func (self *searchFixtureSession) Close() error {
	return nil
}

// Every line the broker's service log would write, for the privacy scan.
type searchFixtureServiceLog struct {
	stateLock sync.Mutex
	lines     []string
}

// See computeservice.ComputeServiceLog.
func (self *searchFixtureServiceLog) Write(entry *computeservice.ComputeServiceLogEntry) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf("%+v", *entry))
}

// The lines kept so far.
func (self *searchFixtureServiceLog) text() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.lines, "\n")
}

// Submits authorization to Base from sender, as the facilitator or anyone holding it can.
func (self *computeSearchWorld) submit(sender sidecar.WebSearchAddress, authorization *protocol.ComputeSearchAuthorization) *computetest.FakeBaseReceipt {
	self.t.Helper()
	transfer := &computetest.FakeTransferAuthorization{
		Value: new(big.Int).SetUint64(authorization.GetValue()), ValidAfter: uint64(authorization.GetValidAfterS()), ValidBefore: uint64(authorization.GetValidBeforeS()),
	}
	copy(transfer.From[:], authorization.GetFrom())
	copy(transfer.To[:], authorization.GetTo())
	copy(transfer.Nonce[:], authorization.GetNonce())
	receipt, err := self.base.TransferWithAuthorization(computetest.FakeEvmAddress(sender), transfer, authorization.GetSignature())
	if err != nil {
		self.t.Fatalf("submit an authorization to Base: %v", err)
	}
	return receipt
}

// Ends the broker right after it committed its count-th answer to a report and before it told the signer, by ending
// the goroutine that pulls them. Every report of that pull comes again to the broker's next run, which this starts.
func (self *computeSearchWorld) cutBrokerAfterAnswers(ctx context.Context, device *searchFixtureDevice, count int) {
	self.t.Helper()
	cut := make(chan struct{})
	var lock sync.Mutex
	answered := 0
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name string, key string) {
		if name != computeservice.BarrierComputeSearchAnswerAfter {
			return
		}
		lock.Lock()
		answered += 1
		last := answered == count
		lock.Unlock()
		if last {
			close(cut)
			runtime.Goexit()
		}
	}})
	defer sidecar.SetTestHooks(nil)
	self.driveUntil(ctx, "the broker to end between its answer and the signer", func() (bool, error) {
		select {
		case <-cut:
			return true, nil
		default:
			return false, nil
		}
	})
	sidecar.SetTestHooks(nil)
	open, err := self.queryInt(ctx, `SELECT count(*) FROM search_signer_nonce WHERE outcome <> 0 AND answer = 0`)
	if err != nil || open != int64(count) {
		self.t.Fatalf("the signer holds %d unanswered reports after the cut, %v, want %d", open, err, count)
	}
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		self.t.Fatalf("restart the broker: %v", err)
	}
	self.awaitSearchCaller(ctx, device.device)
}

// A copy of request a case may change.
func cloneSearchRequest(request *protocol.ComputeSearchAuthorizeRequest) *protocol.ComputeSearchAuthorizeRequest {
	return proto.Clone(request).(*protocol.ComputeSearchAuthorizeRequest)
}

// Fetches the policy and its tickets again, as a device does while it runs, after the clock moved by hours.
func (self *searchFixtureDevice) refresh(ctx context.Context) {
	self.world.t.Helper()
	if err := self.policy.Fetcher.Fetch(ctx); err != nil {
		self.world.t.Fatal(err)
	}
}
