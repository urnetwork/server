//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-7's search payer: Dana's enrolled device pays for web searches through the real broker and the real isolated
// signer (searchsigner), with computetest.FakeParallel as the gateway and computetest.FakeBase as Base. The signer's
// own tables stand beside the broker's here, which production never does (DESIGN-COMPUTE §14.4's MG-S1).
package sidecare2e

import (
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"google.golang.org/protobuf/proto"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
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
	// What Dana is charged a search, over the gateway's one cent.
	userPay7SearchPrice = 12_000_000
	// How often the broker reads the signer's reports and tells it the stop, in place of ten seconds.
	userPay7SignerPoll = 100 * time.Millisecond
)

// The operator stops payments between a search's signature and its payment. That search ends and is charged as it would
// have been. No search after it is signed for, across a restart of the signer and the broker, until two operators
// clear the stop. A transfer from the payer that no search made then stops everything by itself.
func TestE2eUserPay7Search(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-7 search payer")
	qualification := readTierQualification(t, "PAY-7", "default", 1)
	closing := newTierClose(t, "PAY-7", false)
	runPayClosedCompute(t, closing, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		// the broker counts it at each read of the signer while a stop stands, so how often is the clock's
		if err := closing.Surprises().Expect("the operator stops payments, and later the strange transfer does", sidecartest.CaseSurpriseAlarm,
			`\{kind=`+computeservice.ComputeAlarmChainStopped+`\} rose by [0-9]+$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		payer := newUserPay7Payer(ctx, world)
		caller := world.addCallers(ctx, "dana-search-stop", 1)[0]
		client := world.client(caller.device)
		networkId := caller.device.Sidecar().Identity().NetworkId
		search := payer.admitSearch(ctx, caller)
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		stop := computeservice.NewComputeChainStop(db)
		config := userPayGammaConfig(t)

		if _, err := search.Search(ctx, userPay7Query()); err != nil {
			t.Fatalf("Dana's first search: %v", err)
		}
		payer.requirePaid(ctx, 1)
		var incident *computemodel.ComputeChainStopState
		racing := userPay7Query()
		racing.BeforePay = func(*sidecar.WebSearchPayment) (err error) {
			incident, err = stop.Set(ctx, "operator-one", "private search payer alarm")
			return err
		}
		if answer, err := search.Search(ctx, racing); err != nil || answer == nil || len(answer.Results) == 0 || incident == nil {
			t.Fatalf("the search signed before the stop did not end as it would: %+v, %v", answer, err)
		}
		payer.requirePaid(ctx, 2)
		requirePaused := func(phase string, incident *computemodel.ComputeChainStopState, issued int) {
			t.Helper()
			if answer, err := search.Search(ctx, userPay7Query()); answer != nil || sidecar.WebSearchErrorCode(err) != sidecar.WebSearchCodePaused {
				t.Fatalf("%s: a search answered %+v, %v, want paused", phase, answer, err)
			}
			payer.requirePaid(ctx, issued)
			requireUserPayStopped(ctx, t, stop, config, incident)
		}
		requirePaused("under the stop", incident, 2)
		payer.settle(ctx, 2)
		userRecoveryWait(ctx, t, "the two searches' settlement", func() (bool, error) {
			balance, err := client.Balance(ctx)
			return err == nil && balance.HeldNanoUsd == 0, err
		})
		world.book(ctx, networkId, 2)
		requireWallet := func(searches int64) {
			t.Helper()
			want := directFixtureFunding - searches*userPay7SearchPrice
			if balance, err := client.Balance(ctx); err != nil || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want || balance.HeldNanoUsd != 0 {
				t.Fatalf("Dana's wallet after %d charged searches is %+v, want %d: %v", searches, balance, want, err)
			}
		}
		requireWallet(2)

		// The signer holds the stop itself, so it refuses whoever asks, and a new process of it starts stopped.
		payer.awaitStopped(ctx, true)
		payer.requireRefused(ctx)
		payer.restart(ctx)
		payer.awaitStopped(ctx, true)
		payer.requireRefused(ctx)
		if err := world.Restart(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		world.awaitBroker(ctx)
		world.awaitCaller(ctx, caller.device)
		// the broker refused a search already, so the device asks it before another query leaves
		asked := len(payer.parallel.Requests())
		requirePaused("after the signer and the broker restarted", incident, 2)
		if reached := len(payer.parallel.Requests()); reached != asked {
			t.Fatalf("a search under the stop sent the gateway %d requests, want none", reached-asked)
		}
		requireWallet(2)

		clearUserPayIncident(ctx, t, stop, incident)
		payer.awaitStopped(ctx, false)
		if qualification.chaos {
			world.restartPayBroker(ctx, caller, qualification)
		}
		if _, err := search.Search(ctx, userPay7Query()); err != nil {
			t.Fatalf("Dana's search after two operators cleared the stop: %v", err)
		}
		payer.requirePaid(ctx, 3)
		payer.settle(ctx, 1)

		// A thief of the payer's key sends its USDC to a stranger.
		stranger := computetest.NewFakeEvmKey(t.Name(), "stranger").Address()
		if _, err := payer.base.Transfer(computetest.FakeEvmAddress(payer.address), stranger, big.NewInt(1)); err != nil {
			t.Fatal(err)
		}
		if result, err := payer.signer.Load().Watch(ctx); err != nil || !result.Stopped {
			t.Fatalf("the signer's watch answered %+v, %v", result, err)
		}
		payer.requireRefused(ctx)
		var automatic *computemodel.ComputeChainStopState
		userRecoveryWait(ctx, t, "the payer's incident on the primary", func() (bool, error) {
			state, err := stop.Status(ctx)
			automatic = state
			return err == nil && state != nil && state.Revision == incident.Revision+2, err
		})
		if automatic.RecordedBy != "searchsigner" || automatic.IncidentId == incident.IncidentId {
			t.Fatalf("the strange transfer recorded %+v", automatic)
		}
		requirePaused("after the strange transfer", automatic, 3)
	})
	qualification.finish(t)
}

// A search that names nothing real.
func userPay7Query() *sidecar.WebSearchQuery {
	return &sidecar.WebSearchQuery{Objective: "synthetic objective for the payment stop", Queries: []string{"synthetic observatory hours"}}
}

// The payer of web searches as the broker reaches it: the current process of the signer over its stores.
type userPay7Payer struct {
	t        testing.TB
	world    *directComputeWorld
	base     *computetest.FakeBase
	parallel *computetest.FakeParallel
	address  sidecar.WebSearchAddress
	host     *searchsigner.SearchSignerHost
	settings *searchsigner.SearchSignerSettings
	metrics  *sidecartest.FakeMetrics
	signer   atomic.Pointer[searchsigner.SearchSigner]
	// The broker's link to the signer is down.
	cut atomic.Bool
}

// Puts the search line on the signed policy and the search price in the catalog, and restarts the broker on a real
// signer. Call before the device is enrolled, which fetches the policy.
func newUserPay7Payer(ctx context.Context, world *directComputeWorld) *userPay7Payer {
	t := world.t
	t.Helper()
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: world.clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	parallel, err := computetest.NewFakeParallel(&computetest.FakeParallelArgs{Clock: world.clock, Seed: t.Name(), Base: base})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parallel.Close)
	draw := func(label string) []byte {
		hash := sha256.Sum256([]byte(t.Name() + " " + label))
		return hash[:]
	}
	payerKey := secp256k1.PrivKeyFromBytes(draw("payer"))
	signerKey, err := hpke.MLKEM768X25519().DeriveKeyPair(draw("signer"))
	if err != nil {
		t.Fatal(err)
	}
	signerBytes, err := signerKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	keysFile := []byte("payer_key: " + hex.EncodeToString(payerKey.Serialize()) + "\nsigner_key: " + hex.EncodeToString(signerBytes) + "\n")
	self := &userPay7Payer{t: t, world: world, base: base, parallel: parallel, address: sidecar.WebSearchAddressOfKey(payerKey.PubKey()),
		settings: searchsigner.DefaultSearchSignerSettings(), metrics: sidecartest.NewFakeMetrics(nil)}
	self.settings.Enabled = true
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		// why searches are closed for a network stands in the broker's log alone: the API and the device say only that they are
		for _, line := range world.serviceLog.Bodies(sidecartest.PrivacyClassLog, "compute") {
			if text := string(line); strings.Contains(text, "a network cannot spend credit on "+computeservice.ComputeSalesWebSearch) ||
				strings.Contains(text, "a seller's question got no answer") {
				t.Logf("the broker said: %s", text)
			}
		}
	})
	base.Fund(computetest.FakeEvmAddress(self.address), big.NewInt(1_000_000_000))
	line, err := sidecar.WebSearchPolicyLineJson(&sidecar.WebSearchPolicyLine{
		Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: 15_000}},
		Network: base.Network(), ChainId: base.ChainId(), Asset: sidecar.WebSearchAddress(base.Usdc()),
		AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer: self.address, SignerKey: signerKey.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := world.fakePolicy.NewPolicy(1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	for _, seller := range world.sellers {
		policy.Direct.Providers = append(policy.Direct.Providers, seller.policyDirect())
	}
	if world.extension.policy != nil {
		world.extension.policy(policy)
	}
	policy.Search = line
	if world.policy, err = world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy); err != nil {
		t.Fatal(err)
	}
	world.tickets.Publish(world.policy)
	self.publishPrice(ctx)

	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		for _, migration := range searchsigner.SearchSignerMigrations() {
			if _, err := tx.Exec(ctx, migration.Sql); err != nil {
				return err
			}
		}
		return nil
	}, operator.DbIsolationReadCommitted)
	if err != nil {
		t.Fatalf("make the signer's tables: %v", err)
	}
	redis, err := world.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	sources := []searchsigner.SearchBaseSource{}
	for _, kind := range []computetest.FakeBaseSourceKind{computetest.FakeBaseCdp, computetest.FakeBaseAlchemy} {
		source, err := searchsigner.NewSearchBaseRpcSource(string(kind), base.Source(kind).Url(), base.HttpClient(), self.settings)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	self.host = &searchsigner.SearchSignerHost{
		SecretFile: func(string) ([]byte, error) { return append([]byte{}, keysFile...), nil },
		Policy:     func() *sidecar.ComputePolicy { return world.policy.Policy }, Db: db, Redis: redis,
		RedisPersistence: func(context.Context) (*searchsigner.SearchSignerRedisPersistence, error) {
			return &searchsigner.SearchSignerRedisPersistence{}, nil
		},
		BaseSources: sources, Screen: userPay7Screen{}, Clock: world.clock, Metrics: self.metrics,
	}
	t.Cleanup(func() {
		if signer := self.signer.Load(); signer != nil {
			signer.Close()
		}
	})
	self.start(ctx)
	if err := self.signer.Load().AddFacilitator(ctx, sidecar.WebSearchAddress(parallel.Facilitator())); err != nil {
		t.Fatal(err)
	}
	// the first pass starts the signer's cursor, without which it signs nothing
	self.settle(ctx, 0)

	worldDeps := world.extension.deps
	world.extension.deps = func(deps *computeservice.ComputeEngineDeps) {
		if worldDeps != nil {
			worldDeps(deps)
		}
		// The stack's Redis keeps no snapshot and no append-only file, as admissions require of theirs.
		deps.SearchSigner, deps.AdmissionsRedis = self, redis
		deps.AdmissionsPersistence = func(context.Context) (*computeservice.ComputeRedisPersistence, error) {
			return &computeservice.ComputeRedisPersistence{}, nil
		}
		// This broker never restores from a backup, whose recovery holds the signer's reports.
		deps.SearchRecoveryHeld = func(context.Context) bool { return false }
		// As the host reads the binary's markers. The broker tells the signer the stop only with the ledger's group linked.
		deps.GroupLinked = func(group computeservice.ComputeMigrationGroup) bool {
			switch group {
			case computeservice.ComputeMigrationGroupC1:
				return server.SidecarMgC1Linked()
			case computeservice.ComputeMigrationGroupC2:
				return server.SidecarMgC2Linked()
			}
			return false
		}
	}
	search := computeservice.DefaultComputeSearchSettings()
	search.ReportPollInterval = userPay7SignerPoll
	world.settings.Search = search
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	return self
}

// Adds search's price to the newest catalog and passes the gateway's gate.
func (self *userPay7Payer) publishPrice(ctx context.Context) {
	t := self.t
	t.Helper()
	db, err := self.world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	passUserSearchGate(t, ctx, db, self.world.clock.Now())
	store := computeservice.NewComputeCatalogStore(db, self.world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture's catalog: %d versions, %v", len(versions), err)
	}
	section, err := proto.Marshal(&protocol.WebSearchCatalogSection{Entries: []*protocol.WebSearchCatalogEntry{{
		Engine: sidecar.WebSearchEngineParallel, Mode: sidecar.WebSearchModeFast, NanoUsdPerSearch: userPay7SearchPrice,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	version := versions[0]
	version.Version++
	version.PublishedTime = self.world.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	version.Answer.Sections = append(version.Answer.Sections, &protocol.InferCatalogSection{Name: computeservice.ComputeSearchCatalogSectionName, Body: section})
	if err := store.Publish(ctx, version); err != nil {
		t.Fatalf("publish the search price: %v", err)
	}
}

// Starts a process of the signer on its stores.
func (self *userPay7Payer) start(ctx context.Context) {
	self.t.Helper()
	signer, err := searchsigner.NewSearchSigner(self.world.T3().Context(), self.host, self.settings)
	if err != nil {
		self.t.Fatalf("start the search signer: %v", err)
	}
	self.signer.Store(signer)
}

// Replaces the signer's process. Its new one reads its cursor before it could sign.
func (self *userPay7Payer) restart(ctx context.Context) {
	self.t.Helper()
	self.signer.Load().Close()
	self.start(ctx)
	self.settle(ctx, 0)
}

// Finalizes Base and runs the signer's settlement, which must find the given number of new payments.
func (self *userPay7Payer) settle(ctx context.Context, want int) {
	t := self.t
	t.Helper()
	self.base.Mine(1)
	latest, _, _ := self.base.Heads()
	if err := self.base.Finalize(latest); err != nil {
		t.Fatal(err)
	}
	if result, err := self.signer.Load().Settle(ctx); err != nil || result.SettledCount != want || result.OutOfBandCount != 0 {
		t.Fatalf("the signer settled %+v, want %d payments: %v", result, want, err)
	}
}

// The gateway and the signer agree on every payment ever made: count signed, and count settled.
func (self *userPay7Payer) requirePaid(ctx context.Context, count int) {
	t := self.t
	t.Helper()
	db, err := self.world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	issued := 0
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		rows, err := tx.Query(ctx, `SELECT count(*) FROM search_signer_nonce`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := rows.Scan(&issued); err != nil {
				return err
			}
		}
		return rows.Err()
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	if err != nil || issued != count || len(self.parallel.Settlements()) != count {
		t.Fatalf("the signer signed %d searches and the gateway settled %d, want %d: %v", issued, len(self.parallel.Settlements()), count, err)
	}
}

// Waits for the broker to bring the operators' decision to the signer.
func (self *userPay7Payer) awaitStopped(ctx context.Context, want bool) {
	self.t.Helper()
	userRecoveryWait(ctx, self.t, "the signer's copy of the operators' decision", func() (bool, error) {
		return self.signer.Load().Stopped() == want, nil
	})
}

// The signer refuses a request that reached it whatever the broker thought.
func (self *userPay7Payer) requireRefused(ctx context.Context) {
	self.t.Helper()
	ticket := sha256.Sum256(sidecar.NewId().Bytes())
	response, err := self.signer.Load().Sign(ctx, &protocol.SearchSignRequest{
		Ticket: ticket[:], Amount: 10_000, MinuteS: self.world.clock.Now().Truncate(time.Minute).Unix(), SealedPayee: []byte("never opened"),
	})
	if err != nil || response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED || len(response.GetSealedAuthorization()) != 0 {
		self.t.Fatalf("a stopped signer answered %v, %v", response, err)
	}
}

// Dana takes the web search clause as it stands, and her search client opens.
func (self *userPay7Payer) admitSearch(ctx context.Context, caller *directComputeCaller) *sidecar.WebSearchClient {
	self.t.Helper()
	self.world.acceptSearchClause(self.t, ctx, caller.device, nil)
	return self.openSearch(caller)
}

// The network's Owner accepts the web search clause on device, without which no search of the network leaves a device.
// open says whether its searches are open, for a case whose own stand-in takes them, and nil has them open, as the world's
// broker takes them (installWorldSearchTerms).
func (self *directComputeWorld) acceptSearchClause(t testing.TB, ctx context.Context, device *sidecart3.T3Device, open func() bool) {
	t.Helper()
	settings := self.computeLedgerWorld.settings
	const text = "Synthetic web search clause."
	if open == nil {
		t.Cleanup(installWorldSearchTerms(settings, text))
	} else {
		clause := computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: text}
		t.Cleanup(handler.InstallComputeTermsSearchOpenForTest(settings, clause, open))
	}
	if _, err := computeledger.ComputeRebuild(self.env, ctx, settings, device.Sidecar().Identity().NetworkId, self.inferenceBudgets); err != nil {
		t.Fatal(err)
	}
	if _, err := self.client(device).AcceptTerms(ctx, 1); err != nil {
		t.Fatalf("accept the web search clause: %v", err)
	}
}

// Dana's own web search client on her enrolled device, which reads the policy it verified, asks the real broker and
// leaves through the fixture's exit.
func (self *userPay7Payer) openSearch(caller *directComputeCaller) *sidecar.WebSearchClient {
	t := self.t
	t.Helper()
	device := caller.device.Sidecar()
	err := device.InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
		PolicyStore: caller.policyDevice.Store, PolicyGate: caller.policyDevice.Gate, Pricing: userPay7Pricing{},
		Broker: userPay7SearchBroker{client: caller.Broker}, Egress: userPay7Egress{parallel: self.parallel},
		RootCAs: self.parallel.RootCAs(), Clock: self.world.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := device.WebSearchClient()
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// The signer as the broker reaches it: its current process, unless their link is down.
func (self *userPay7Payer) link() (*searchsigner.SearchSigner, error) {
	if self.cut.Load() {
		return nil, errors.New("the link to the signer is down")
	}
	return self.signer.Load(), nil
}

// The broker's signer client.
func (self *userPay7Payer) Sign(ctx context.Context, request *protocol.SearchSignRequest) (*protocol.SearchSignResponse, error) {
	signer, err := self.link()
	if err != nil {
		return nil, err
	}
	return signer.Sign(ctx, request)
}

// Asks the signer over the link.
func (self *userPay7Payer) Reports(ctx context.Context) (*protocol.SearchSignerReports, error) {
	signer, err := self.link()
	if err != nil {
		return nil, err
	}
	return signer.Reports(ctx)
}

// Answers the signer over the link.
func (self *userPay7Payer) Answer(ctx context.Context, answers *protocol.SearchSignerAnswers) error {
	signer, err := self.link()
	if err != nil {
		return err
	}
	return signer.Answer(ctx, answers)
}

// Asks the signer over the link.
func (self *userPay7Payer) Day(ctx context.Context, request *protocol.SearchSignerDayRequest) (*protocol.SearchSignerDay, error) {
	signer, err := self.link()
	if err != nil {
		return nil, err
	}
	return signer.Day(ctx, request)
}

// Asks the signer over the link.
func (self *userPay7Payer) OperatorStop(ctx context.Context, revision int64) (*protocol.SearchSignerOperatorAnswer, error) {
	signer, err := self.link()
	if err != nil {
		return nil, err
	}
	return signer.OperatorStop(ctx, revision)
}

// Passes every payee: the lists are outside parties of their own.
type userPay7Screen struct{}

// Every address passes.
func (userPay7Screen) Check(context.Context, sidecar.WebSearchAddress, bool) (searchsigner.SearchSignerScreenAnswer, error) {
	return searchsigner.SearchSignerScreenPass, nil
}

// The catalog's price as the device's catalog would list it. The device reads the line from its verified policy.
type userPay7Pricing struct{}

// The device reads the line from its verified policy, so this is never asked.
func (userPay7Pricing) Line(context.Context) (*sidecar.WebSearchPolicyLine, error) {
	return nil, errors.New("the device reads the line from its verified policy")
}

// One price for every search.
func (userPay7Pricing) Price(context.Context, string, string) (*sidecar.WebSearchPrice, error) {
	return &sidecar.WebSearchPrice{CatalogVersion: 2, NanoUsdPerSearch: userPay7SearchPrice}, nil
}

// The price never changes.
func (userPay7Pricing) RefreshCatalog(context.Context) error { return nil }

// The broker's search routes with the device's own credentials.
type userPay7SearchBroker struct {
	client *sidecar.ComputeServiceClient
}

// Asks whether a search may run, before its query leaves.
func (self userPay7SearchBroker) CheckAdmission(ctx context.Context) error {
	return self.client.Get(ctx, "/v1/search/admission", nil, 0)
}

// Asks the broker as a device does.
func (self userPay7SearchBroker) Authorize(ctx context.Context, request *protocol.ComputeSearchAuthorizeRequest) (*protocol.ComputeSearchAuthorizeResponse, error) {
	response := &protocol.ComputeSearchAuthorizeResponse{}
	if err := self.client.Post(ctx, "/v1/search/authorize", request, response, 0); err != nil {
		return nil, err
	}
	return response, nil
}

// Tells the broker as a device does.
func (self userPay7SearchBroker) ReportOutcomes(ctx context.Context, request *protocol.ComputeSearchOutcomesRequest) error {
	return self.client.Post(ctx, "/v1/search/outcomes", request, nil, 0)
}

// One exit, which reaches only the fixture's gateway.
type userPay7Egress struct {
	parallel *computetest.FakeParallel
}

// One session for every search.
func (self userPay7Egress) Session(context.Context, *sidecar.WebSearchSessionArgs) (sidecar.WebSearchSession, error) {
	return self, nil
}

// The one exit's name.
func (self userPay7Egress) Exit() string { return "synthetic-exit" }

// Every address leads to the stand-in for the search's seller.
func (self userPay7Egress) DialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	return self.parallel.DialContext(ctx, network, address)
}

// Nothing is held open.
func (self userPay7Egress) Close() error { return nil }
