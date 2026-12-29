//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the TIER cases have beyond URnetwork: a search gateway, its chain, and models that ask for a search.

package sidecare2e

import (
	"context"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTierSearchDisclosure  = "search:parallel"
	userTierSearchPrice       = 100_000_000
	userTierEnclaveDisclosure = "enclave:" + sidecar.EnclaveProviderCathedral

	// the hour of the fixture's machine, and the 30 days of them a start sets aside: $4.32 on cpu-1 (DESIGN-COMPUTE
	// §48.13), while a plan's month of credit is the average month's 730 hours
	userTierEnclaveHour  = 6_000_000
	userTierEnclaveMonth = 30 * 24 * userTierEnclaveHour
	// the ten minutes held ahead while the machine runs (§9.7)
	userTierEnclaveInterval = userTierEnclaveHour / 6
)

// Paid web search: the gateway and chain beyond URnetwork, and the policy line and price it is offered at. The case
// takes it to the ledger's answer and pays for none, so no signer stands behind it.
type userTierSearch struct {
	world    *userTierSheets
	parallel *computetest.FakeParallel
	line     *sidecar.WebSearchPolicyLine
	section  *protocol.InferCatalogSection
}

// Stands up the search gateway and its chain, and lists the search in the policy.
func (self *userTierSheets) startSearch(ctx context.Context) *userTierSearch {
	t := self.t
	t.Helper()
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: self.broker.clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	parallel, err := computetest.NewFakeParallel(&computetest.FakeParallelArgs{Clock: self.broker.clock, Seed: t.Name(), Base: base})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parallel.Close)
	signer, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	prices := &protocol.WebSearchCatalogSection{}
	for _, mode := range sidecar.WebSearchModes {
		prices.Entries = append(prices.Entries, &protocol.WebSearchCatalogEntry{
			Engine: sidecar.WebSearchEngineParallel, Mode: mode, NanoUsdPerSearch: userTierSearchPrice,
		})
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(prices)
	if err != nil {
		t.Fatal(err)
	}
	search := &userTierSearch{
		world: self, parallel: parallel,
		line: &sidecar.WebSearchPolicyLine{
			Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: 15_000}},
			Network: base.Network(), ChainId: base.ChainId(), Asset: sidecar.WebSearchAddress(base.Usdc()),
			AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
			Payer: sidecar.WebSearchAddress(computetest.NewFakeEvmKey(t.Name(), "search payer").Address()), SignerKey: signer.PublicKey(),
		},
		section: &protocol.InferCatalogSection{Name: computeservice.ComputeSearchCatalogSectionName, Body: body},
	}
	// its gate's pass, as an operator records it: until then the broker takes no search for it (decision 1498)
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	gate, known := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdParallel)
	if !known {
		t.Fatal("the search engine has no gate")
	}
	if _, err := computeservice.NewComputeProviderStore(db, self.broker.settings.Providers).RecordGate(ctx, computeservice.ComputeProviderIdParallel,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "fixture operator"}, self.broker.clock.Now()); err != nil {
		t.Fatalf("open the search engine: %v", err)
	}
	t.Cleanup(handler.InstallComputeTermsPublicationForTest(self.settings, computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: "Synthetic web search terms.",
	}))
	self.sections = append(self.sections, search.section)
	self.broker.settings.Search.ReportPollInterval = 0
	self.broker.edits = append(self.broker.edits, func(host *sidecar.ServiceHost, deps *computeservice.ComputeEngineDeps, _ *computeservice.ComputeEngineTestDeps) {
		deps.SearchSigner = userTierNoSigner{}
		deps.AdmissionsRedis = host.Redis
		// the stack's Redis is disposable, with snapshots and the append-only file off
		deps.AdmissionsPersistence = func(context.Context) (*computeservice.ComputeRedisPersistence, error) {
			return &computeservice.ComputeRedisPersistence{}, nil
		}
	})
	return search
}

// A local model that searches the web for question and then ends its run.
func userTierSearchTurns(model, question string) []*computetest.ScriptedTurn {
	return []*computetest.ScriptedTurn{
		{
			Match:     &computetest.ScriptedMatch{Model: model, UserText: question},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: "hours", Name: sidecar.WebSearchToolName, Arguments: `{"queries":["synthetic hours"]}`}},
			Usage:     &sidecar.InferUsage{InputTokens: 13, OutputTokens: 5},
		},
		{
			Match: &computetest.ScriptedMatch{ToolCallId: "hours"}, Text: []string{"The search did not run."},
			Usage: &sidecar.InferUsage{InputTokens: 13, OutputTokens: 5},
		},
	}
}

// The web search line as the policy has it.
func (self *userTierSearch) policyLine() json.RawMessage {
	self.world.t.Helper()
	line, err := sidecar.WebSearchPolicyLineJson(self.line)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return line
}

// Lets the person's device search, once they agree to the network's clause and to the engine's disclosure.
func (self *userTierSearch) install(ctx context.Context, device *userTierDevice) {
	t := self.world.t
	t.Helper()
	if err := device.core.InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
		PolicyStore: device.caller.policyDevice.Store, PolicyGate: device.caller.policyDevice.Gate,
		Pricing: &userTierSearchPricing{device: device}, Broker: &userTierSearchBroker{device: device},
		Egress: &userTierSearchEgress{parallel: self.parallel}, RootCAs: self.parallel.RootCAs(), Clock: self.world.broker.clock,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := self.world.client(device.device).AcceptTerms(ctx, 1); err != nil {
		t.Fatalf("accept the web search clause: %v", err)
	}
	if err := device.caller.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
		Id: userTierSearchDisclosure, Version: 1, Origin: sidecar.SidecarActConfirmed,
	}); err != nil {
		t.Fatalf("agree to the search engine's disclosure: %v", err)
	}
}

// Every search ended at the gateway's price: it asked for a payment and was given none.
func (self *userTierSearch) requireUnpaid() {
	t := self.world.t
	t.Helper()
	requests := self.parallel.Requests()
	if len(requests) == 0 {
		t.Fatal("the search never reached the gateway")
	}
	for _, request := range requests {
		if request.Payment != nil {
			t.Fatalf("a search with no balance was paid for: %+v", request)
		}
	}
}

// The signer a refused search never reaches.
type userTierNoSigner struct{}

var errUserTierNoSigner = errors.New("no search in this case is paid for")

// No signer is there to sign.
func (userTierNoSigner) Sign(context.Context, *protocol.SearchSignRequest) (*protocol.SearchSignResponse, error) {
	return nil, errUserTierNoSigner
}

// No signer is there to ask.
func (userTierNoSigner) Reports(context.Context) (*protocol.SearchSignerReports, error) {
	return nil, errUserTierNoSigner
}

// No signer is there to answer.
func (userTierNoSigner) Answer(context.Context, *protocol.SearchSignerAnswers) error {
	return errUserTierNoSigner
}

// No signer is there to ask.
func (userTierNoSigner) Day(context.Context, *protocol.SearchSignerDayRequest) (*protocol.SearchSignerDay, error) {
	return nil, errUserTierNoSigner
}

// The device's broker calls, over the transport its model calls take.
type userTierSearchBroker struct{ device *userTierDevice }

// Asks whether a search may run, before its query leaves.
func (self *userTierSearchBroker) CheckAdmission(ctx context.Context) error {
	return self.device.caller.Broker.Get(ctx, "/v1/search/admission", nil, 0)
}

// Asks the broker as the device does.
func (self *userTierSearchBroker) Authorize(ctx context.Context, request *protocol.ComputeSearchAuthorizeRequest) (*protocol.ComputeSearchAuthorizeResponse, error) {
	answer := &protocol.ComputeSearchAuthorizeResponse{}
	if err := self.device.caller.Broker.Post(ctx, "/v1/search/authorize", request, answer, 64*1024); err != nil {
		return nil, err
	}
	return answer, nil
}

// Nothing here reads how a search came out.
func (self *userTierSearchBroker) ReportOutcomes(context.Context, *protocol.ComputeSearchOutcomesRequest) error {
	return nil
}

// The catalog's price as the device's own calls read it.
type userTierSearchPricing struct{ device *userTierDevice }

// The device reads the line from its verified policy, so this is never asked.
func (self *userTierSearchPricing) Line(context.Context) (*sidecar.WebSearchPolicyLine, error) {
	return nil, errors.New("the device reads the line from its verified policy")
}

// The price in the broker's catalog.
func (self *userTierSearchPricing) Price(ctx context.Context, _ string, _ string) (*sidecar.WebSearchPrice, error) {
	catalog := &protocol.InferCatalogAnswer{}
	if err := self.device.caller.Broker.Get(ctx, "/v1/catalog", catalog, 1024*1024); err != nil {
		return nil, err
	}
	return &sidecar.WebSearchPrice{CatalogVersion: catalog.Version, NanoUsdPerSearch: userTierSearchPrice}, nil
}

// Each price reads the catalog anew.
func (self *userTierSearchPricing) RefreshCatalog(context.Context) error { return nil }

// One exit to the gateway's host alone.
type userTierSearchEgress struct{ parallel *computetest.FakeParallel }

// One session for every search, which must ask for the automatic egress.
func (self *userTierSearchEgress) Session(_ context.Context, args *sidecar.WebSearchSessionArgs) (sidecar.WebSearchSession, error) {
	if args.Egress != sidecar.AclComputeEgressAuto {
		return nil, fmt.Errorf("a search asked for the egress %v", args.Egress)
	}
	return self, nil
}

// The one exit's name.
func (self *userTierSearchEgress) Exit() string { return "synthetic-exit" }

// Every address leads to the stand-in for the search's seller.
func (self *userTierSearchEgress) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return self.parallel.DialContext(ctx, network, address)
}

// Nothing is held open.
func (self *userTierSearchEgress) Close() error { return nil }

// Dana's enclaves: the Mac asks, her phone approves, and the broker's own routes keep the month and make the machine
// at the stand-in provider. It is the Mac's launch host here, since a stand-in machine has no room for a build's own
// source to check: TestComputeEnclaveShippedSource starts, stops and removes one with that source.
type userTierEnclaves struct {
	*payEnclaves
	sheets *userTierSheets
	mac    *userTierDevice
	iphone *userTierDevice
	gate   *sidecar.ApprovalGate
	dana   *casePerson
	// the broker's own answer to who may start one
	authority *computeservice.ComputeEnclaveAuthority
	// the name of the enclave being started, and the enclave the last admitted start made
	name    string
	created sidecar.Id
}

// The block serves the enclaves' routes where this build has their tables.
func userTierGroupLinked(group computeservice.ComputeMigrationGroup) bool {
	switch group {
	case computeservice.ComputeMigrationGroupC1:
		return server.SidecarMgC1Linked()
	case computeservice.ComputeMigrationGroupC2:
		return server.SidecarMgC2Linked()
	case computeservice.ComputeMigrationGroupC3:
		return server.SidecarMgC3Linked()
	}
	return false
}

// Has the broker launch enclaves for the person: their Mac asks, and their iPhone hears of it.
func (self *userTierSheets) openEnclaves(ctx context.Context, person *userTierPerson) *userTierEnclaves {
	t := self.t
	t.Helper()
	mac, iphone := person.devices[0], person.devices[1]
	enclaves := &userTierEnclaves{
		payEnclaves: newPayEnclaves(self.computeLedgerWorld, mac.device, userTierEnclaveHour),
		sheets:      self, mac: mac, iphone: iphone, dana: newCasePerson(self.closing, "dana", nil),
	}
	authority, err := computeservice.NewComputeEnclaveAuthority(func(context.Context, sidecar.Id) (string, error) { return "pro", nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	enclaves.authority = authority
	broker, err := computeservice.NewEnclaveBroker(enclaves.rooms, enclaves)
	if err != nil {
		t.Fatal(err)
	}
	self.broker.edits = append(self.broker.edits, func(_ *sidecar.ServiceHost, deps *computeservice.ComputeEngineDeps, test *computeservice.ComputeEngineTestDeps) {
		test.Enclaves, deps.GroupLinked = broker, userTierGroupLinked
	})
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.broker.awaitBroker(ctx)
	for _, device := range person.devices {
		self.broker.awaitCaller(ctx, device.device)
	}
	if enclaves.gate, err = self.InstallApprovalGate(ctx, mac.device); err != nil {
		t.Fatal(err)
	}
	remove, err := mac.core.InstallEnclaveLaunchHost(enclaves)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	return enclaves
}

// Dana reads the provider's disclosure before her first enclave, on the Mac.
func (self *userTierEnclaves) acknowledge(ctx context.Context) {
	t := self.sheets.t
	t.Helper()
	if err := self.mac.caller.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
		Id: userTierEnclaveDisclosure, Version: 2, Origin: sidecar.SidecarActConfirmed,
	}); err != nil {
		t.Fatalf("agree to the enclave provider's disclosure: %v", err)
	}
}

// Creates an enclave in the Mac's app as Dana does: the plan it shows her, then Create.
func (self *userTierEnclaves) start(name string) error {
	t := self.sheets.t
	t.Helper()
	self.name = name
	month := true
	spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{
		Name: name, Shape: payRoomShape, Provider: sidecar.EnclaveProviderCathedral, Role: "agents", ReserveMonth: &month,
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := self.mac.app.Enclaves().LaunchPlan(string(spec))
	if err != nil {
		t.Fatalf("show Dana the enclave's plan: %v", err)
	}
	var shown struct {
		Review *sidecar.EnclaveLaunchReview `json:"review"`
	}
	if err := json.Unmarshal([]byte(plan), &shown); err != nil || shown.Review == nil || shown.Review.HourNanoUsd != userTierEnclaveHour ||
		!shown.Review.ReserveMonth || shown.Review.ReserveNanoUsd != userTierEnclaveMonth || shown.Review.NeedsDisclosure {
		t.Fatalf("the enclave's plan shows %s, %v", plan, err)
	}
	_, err = self.mac.app.Enclaves().Create(plan)
	return err
}

// The machine boots and joins, and the first interval is paid from the month.
func (self *userTierEnclaves) running(ctx context.Context, role protocol.EnclaveRole) {
	t := self.sheets.t
	t.Helper()
	ref := computeservice.EnclaveIncarnation{NetworkId: self.mac.core.Identity().NetworkId, EnclaveId: self.created, Incarnation: 1}
	record, err := self.rooms.Read(ctx, ref)
	if err != nil || record == nil || record.Role != role {
		t.Fatalf("read Dana's enclave: %+v, %v", record, err)
	}
	self.ready(ctx, record)
}

// Holds how many machines the provider runs.
func (self *userTierEnclaves) requireMachines(ctx context.Context, want int) {
	t := self.sheets.t
	t.Helper()
	machines, err := self.provider.ListVms(ctx)
	if err != nil || len(machines) != want {
		t.Fatalf("the provider runs %d machines, %v, want %d", len(machines), err, want)
	}
}

// See EnclaveBrokerAuthority: the product's own, which takes a start of the Mac's under the approval of exactly it.
func (self *userTierEnclaves) AuthorizeEnclave(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck) error {
	return self.authority.AuthorizeEnclave(ctx, caller, check)
}

// Offers the case's one shape at its price.
func (self *userTierEnclaves) EnclaveOffer(context.Context, *computeservice.ComputeCaller, computeservice.EnclaveBrokerCheck) (*computeservice.EnclaveBrokerOffer, error) {
	return &computeservice.EnclaveBrokerOffer{
		Shape:               &computeservice.ComputeProviderShape{ShapeId: payRoomShape, Label: sidecar.ComputeLabelNone},
		PricePerHourNanoUsd: self.hourly, Tier: "pro", Egress: sidecar.EnclaveEgressAuto,
	}, nil
}

// See EnclaveLaunchHost.
func (self *userTierEnclaves) Quote(_ context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	if review.Shape != payRoomShape {
		return sidecar.EnclaveLaunchQuote{}, sidecar.ErrEnclaveShapeUnoffered
	}
	return sidecar.EnclaveLaunchQuote{
		Provider: sidecar.EnclaveProviderCathedral, HourNanoUsd: self.hourly, StoppedIncarnation: review.Incarnation - 1,
	}, nil
}

// Asks for the approval, and Dana reads the card in her phone's app and gives it there.
func (self *userTierEnclaves) Decide(ctx context.Context, canonical []byte) (*bridge.Signed, error) {
	stored, err := sidecar.ParseStoredCanonicalAction(canonical)
	if err != nil {
		return nil, err
	}
	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskHigh, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		return nil, err
	}
	action.Effect = userCalendarEffect(func(context.Context, []byte) ([]byte, error) { return nil, sidecar.ErrSidecarEffectNotDone })
	var pending *sidecar.ApprovalPendingError
	if err := self.mac.core.Authorize(ctx, action, nil); !errors.As(err, &pending) {
		return nil, fmt.Errorf("the start asked for no approval: %w", err)
	}
	card, err := self.dana.decide(ctx, self.iphone.name, self.iphone.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "enclave_create", Reads: []string{self.name, "$0.006 an hour", "reserves $4.32 for 30 days"},
	}, sdk.SidecarDecisionApprove)
	if err != nil {
		return nil, err
	}
	if card.ApprovalId.String() != pending.ApprovalId.String() {
		return nil, fmt.Errorf("the phone showed the request %s and not the start's %s", card.ApprovalId, pending.ApprovalId)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		return nil, err
	}
	ledger, err := self.mac.core.ApprovalLedger()
	if err != nil {
		return nil, err
	}
	state, err := ledger.State(pending.ApprovalId)
	if err != nil {
		return nil, err
	}
	if state == nil || len(state.Decisions) != 1 {
		return nil, errors.New("the Mac did not take the phone's decision")
	}
	decision, err := sidecar.ParseStoredApprovalDecision(state.Decisions[0])
	if err != nil {
		return nil, err
	}
	return decision.Signed, nil
}

// Posts the approved create to the broker, as a build's provisioner does first.
func (self *userTierEnclaves) Run(ctx context.Context, review sidecar.EnclaveLaunchReview, canonical []byte, effectKey []byte) ([]byte, error) {
	spend, ok := sidecar.ApprovalSpendFromContext(ctx)
	if !ok {
		return nil, sidecar.ErrSidecarEffectNotDone
	}
	root := self.provider.Image(payRoomImage).PayloadRootSha256()
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: review.EnclaveId, Incarnation: review.Incarnation, NetworkId: review.NetworkId, SidecarId: review.DeviceId,
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, ImageVersion: payRoomImage, PayloadRootSha256: root[:], BrokerUrl: "https://compute.example",
	}, self.payEnclaves.settings.Enclave.Formats)
	if err != nil {
		return nil, err
	}
	digest := sidecar.EnclaveBootstrapSha256(bootstrap)
	view := &protocol.EnclaveView{}
	if err := self.mac.caller.Broker.PostIdempotent(ctx, "/v1/enclaves", base64.RawURLEncoding.EncodeToString(effectKey), &protocol.EnclaveCreateRequest{
		Action: canonical, Decisions: spend.Decisions, Shape: review.Shape, ProviderPreference: []string{review.Provider},
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, Bootstrap: bootstrap, BootstrapSha256: digest[:],
	}, view, 1024*1024); err != nil {
		return nil, err
	}
	self.created = review.EnclaveId
	return review.EnclaveId.Bytes(), nil
}

// No outcome is ever certain.
func (self *userTierEnclaves) Lookup(context.Context, []byte, []byte) (*sidecar.SidecarOutcome, error) {
	return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
}

// What `ur daemon` answers the Mac's app for an enclave's plan and its start (the CLI's urEnclaveLaunchMethods).
func userTierEnclaveMethods(core *sidecar.Sidecar) []*sidecar.DaemonMethod {
	type launchParams struct {
		Network string                       `json:"network,omitempty"`
		Spec    sidecar.EnclaveLaunchSpec    `json:"spec"`
		Review  *sidecar.EnclaveLaunchReview `json:"review,omitempty"`
	}
	read := func(call *sidecar.DaemonCall) (*launchParams, *sidecar.EnclaveLauncher, error) {
		params := &launchParams{}
		if err := json.Unmarshal(call.Params, params); err != nil {
			return nil, nil, err
		}
		launcher, err := core.EnclaveLauncher()
		return params, launcher, err
	}
	return []*sidecar.DaemonMethod{
		{Name: "enclave.launch_plan", Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params, launcher, err := read(call)
			if err != nil {
				return nil, err
			}
			return launcher.Plan(ctx, params.Spec)
		}},
		{Name: "enclave.launch", Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params, launcher, err := read(call)
			if err != nil || params.Review == nil || !call.Confirmed {
				return nil, errors.Join(sidecar.ErrHarnessPersonOnly, err)
			}
			if err := launcher.Launch(ctx, params.Spec, *params.Review, sidecar.SidecarActConfirmed); err != nil {
				return nil, err
			}
			return map[string]string{"enclave_id": params.Review.EnclaveId.String()}, nil
		}},
	}
}
