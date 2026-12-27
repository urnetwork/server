//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M12-07's callers whose settlements take the shipped path. The device's
// keeper posts each receipt to the broker's settle route. The broker prices it,
// charges the ledger and forgets the call, with nothing delivered by hand.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/taskworker"
)

// The broker's settle route through the caller's own authenticated client, which exists only once its router does.
type directSettleRoute struct {
	client  atomic.Pointer[sidecar.ComputeServiceClient]
	limit   int
	refused atomic.Int64
}

// See sidecar.InferDirectSettleBroker.
func (self *directSettleRoute) Settle(ctx context.Context, request *protocol.InferSettleRequest) (*protocol.InferSettleAnswer, error) {
	client := self.client.Load()
	if client == nil {
		return nil, errors.New("the settling caller has no broker client yet")
	}
	answer := &protocol.InferSettleAnswer{}
	if err := client.Post(ctx, "/v1/infer/settle", request, answer, self.limit); err != nil {
		self.refused.Add(1)
		return nil, err
	}
	return answer, nil
}

// Records each call the device kept and the charge its first settlement answered, beside the shipped keeper.
type directSettledEvents struct {
	directFixtureEvents
	keeper *sidecar.InferDirectSettlementKeeper

	chargeLock sync.Mutex
	charges    map[sidecar.Id]*sidecar.InferDirectCharge
}

// See sidecar.InferDirectSettlement.
func (self *directSettledEvents) Keep(ctx context.Context, call *sidecar.InferDirectCall) *sidecar.InferDirectCharge {
	self.directFixtureEvents.Keep(ctx, call)
	charge := self.keeper.Keep(ctx, call)
	self.chargeLock.Lock()
	defer self.chargeLock.Unlock()
	self.charges[call.OpKey] = charge
	return charge
}

// What the device was shown for the call of opKey, nil where the broker had not settled it by the call's end.
func (self *directSettledEvents) charge(opKey sidecar.Id) *sidecar.InferDirectCharge {
	self.chargeLock.Lock()
	defer self.chargeLock.Unlock()
	return self.charges[opKey]
}

// An enrolled device whose direct calls settle themselves.
type directSettledCaller struct {
	*directComputeCaller
	events *directSettledEvents
	route  *directSettleRoute
	// Moves the keeper's retries, which no real minute paces.
	retry *sidecartest.FakeClock
}

// One agent of a settling caller, with the run its calls name.
type directSettledAgent struct {
	caller  *directSettledCaller
	agentId sidecar.Id
	runId   sidecar.Id
}

// Runs a case whose broker, ledger and provider share one clock, so an operation starts and settles on it.
func runComputeDirectSettledCase(t *testing.T, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, newDirectComputeWorldWithClock(t, ctx, ledger, &directFixtureClock{schedule: ledger.clock, scheduleStart: ledger.clock.Now()}))
	})
}

// The settlement request the shipped keeper sends for call, which a case repeats by hand.
func directSettleRequest(call *sidecar.InferDirectCall) *protocol.InferSettleRequest {
	return &protocol.InferSettleRequest{
		Model: call.Name, CatalogVersion: call.CatalogVersion, RequestId: call.RequestId.Bytes(), OpKey: call.OpKey.Bytes(),
		Nonce: call.Nonce, BodySha256: call.BodySha256, SettlementTag: call.SettlementTag, SettlementEpoch: call.SettlementEpoch,
		Receipt: call.Receipt,
	}
}

// Enrolls a funded network whose devices all confirmed the provider's disclosure and settle through the broker.
func (self *directComputeWorld) addSettledCallers(ctx context.Context, name string, count int) []*directSettledCaller {
	self.t.Helper()
	callers := make([]*directSettledCaller, 0, count)
	for _, caller := range self.addCallers(ctx, name, count) {
		settled := self.attachSettledCaller(ctx, caller)
		self.confirmDirect(ctx, settled.directComputeCaller)
		callers = append(callers, settled)
	}
	return callers
}

// Gives an enrolled caller a second router over the same policy, whose settlement is the shipped keeper.
func (self *directComputeWorld) attachSettledCaller(ctx context.Context, caller *directComputeCaller) *directSettledCaller {
	self.t.Helper()
	device := caller.device.Sidecar()
	settings := caller.device.Settings.Infer
	route := &directSettleRoute{limit: settings.DirectSettleAnswerMaxByteCount}
	retry := sidecartest.NewFakeClock(self.clock.Now())
	keeperCtx, stopKeeper := context.WithCancel(self.t3.Context())
	self.closes = append(self.closes, stopKeeper)
	keeper, err := sidecar.NewInferDirectSettlementKeeper(keeperCtx, &sidecar.InferDirectSettlementKeeperArgs{
		Settings: settings, Broker: route, Clock: retry,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	events := &directSettledEvents{keeper: keeper, charges: map[sidecar.Id]*sidecar.InferDirectCharge{}}
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: device, Policy: caller.policyDevice.Gate, PolicyStore: caller.policyDevice.Store, BrokerHttp: self.apiClient(),
		Egress: caller.egress, ProviderRoots: self.provider.RootCAs(), Settlement: events, Reporter: events,
		Marks: directFixtureMarks{device: device},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	route.client.Store(infer.Broker)
	return &directSettledCaller{
		directComputeCaller: &directComputeCaller{
			device: caller.device, EnrolledDirectInferTest: infer, keeps: &events.directFixtureEvents,
			policyDevice: caller.policyDevice, egress: caller.egress, network: caller.network,
		},
		events: events, route: route, retry: retry,
	}
}

// Names a new agent of the device and the run it works in.
func (self *directSettledCaller) newAgent(ctx context.Context) (*directSettledAgent, error) {
	agent := &directSettledAgent{caller: self, agentId: sidecar.NewId(), runId: sidecar.NewId()}
	runs, err := self.device.Sidecar().Runs()
	if err != nil {
		return nil, err
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: agent.runId, Harness: "compute-direct"}); err != nil {
		return nil, err
	}
	return agent, nil
}

// One of the agent's calls to the fixture's declared model.
func (self *directSettledAgent) call(ctx context.Context) directFixtureResult {
	request := directFixtureRequest()
	request.RunId, request.AgentId = &self.runId, &self.agentId
	return callDirect(ctx, self.caller.directComputeCaller, request)
}

// The enrolled device's network.
func (self *directSettledCaller) networkId() sidecar.Id {
	return self.device.Sidecar().Identity().NetworkId
}

// A network's own budgets for one day, by who a call is for, none where zero.
type directBudgetCaps struct {
	agentNanoUsd   int64
	deviceNanoUsd  int64
	memberNanoUsd  int64
	networkNanoUsd int64
}

// The policy document an owner saves to set them, beside the rules a network of the direct world starts with.
func (self *directBudgetCaps) policy(t testing.TB) string {
	t.Helper()
	budgets := []map[string]any{}
	for _, budget := range []struct {
		per     string
		nanoUsd int64
	}{{per: "agent", nanoUsd: self.agentNanoUsd}, {per: "subject", nanoUsd: self.deviceNanoUsd}, {per: "member", nanoUsd: self.memberNanoUsd}, {per: "network", nanoUsd: self.networkNanoUsd}} {
		if budget.nanoUsd != 0 {
			budgets = append(budgets, map[string]any{
				"subjects": []string{"autogroup:member"}, "per": budget.per,
				"day_usd": json.Number(fmt.Sprintf("%d.%09d", budget.nanoUsd/1_000_000_000, budget.nanoUsd%1_000_000_000)),
			})
		}
	}
	document, err := json.Marshal(map[string]any{
		"evidenceDefault": []string{"device"},
		"compute":         map[string]any{"providers": []string{"*"}, "budgets": budgets},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(document)
}

// The network's owner saves its budgets on their own device, and the broker reads the saved policy.
func (self *directComputeWorld) saveBudgets(ctx context.Context, owner *directSettledCaller, caps *directBudgetCaps) {
	self.t.Helper()
	pin, err := self.SaveAclPolicy(ctx, owner.network, owner.device, caps.policy(self.t))
	if err != nil {
		self.t.Fatalf("save the network's budgets: %v", err)
	}
	for _, device := range owner.network.Clients {
		if _, err := device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			self.t.Fatal(err)
		}
	}
	self.awaitApiProjection(ctx, owner.device)
	self.awaitCaller(ctx, owner.device)
}

// What one subject was charged and still has reserved today, as the projection counts it.
func (self *directComputeWorld) budgetCount(ctx context.Context, networkId sidecar.Id, subjectId sidecar.Id, budget string) (charged int64, reserved int64) {
	self.t.Helper()
	redis, err := self.env.Redis()
	if err != nil {
		self.t.Fatal(err)
	}
	day, err := computemodel.ComputeBudgetPeriodField(computemodel.ComputeBudgetPeriodDay, self.computeLedgerWorld.clock.Now())
	if err != nil {
		self.t.Fatal(err)
	}
	read := func(prefix string) int64 {
		value, found, err := redis.HashGet(ctx, computemodel.ComputeBudgetKey(networkId, subjectId), prefix+budget+":"+day)
		if err != nil {
			self.t.Fatal(err)
		}
		if !found {
			return 0
		}
		count := int64(0)
		if _, err := fmt.Sscan(string(value), &count); err != nil {
			self.t.Fatalf("read the %s counter %q: %v", budget, value, err)
		}
		return count
	}
	return read("c:"), read("r:")
}

// compute_gamma.yml as this deployment's operator writes it: each direct provider paid in gamma under the hotkey the
// broker signs its calls with. A seller that shares engy's hotkey has no entry, since the file refuses a shared one.
func (self *directComputeWorld) settleTreasuryConfig() (*computeservice.GammaTreasuryConfig, error) {
	var mintColdkey computeservice.GammaAccountId
	copy(mintColdkey[:], "the fixture's compute mint coldkey")
	file := fmt.Appendf(nil, "mint_coldkey: %s\nproviders:\n", mintColdkey.Ss58())
	entry := func(id computeservice.ComputeProviderId, provider *computetest.FakeInferenceProvider, key *computetest.FakeBtauthSigner) {
		file = fmt.Appendf(file, "  %s:\n    method: gamma\n    netuid: %d\n    service_hotkey: %s\n    api_key_hotkey: %s\n    floor_usd: 1\n", id, provider.PolicyDirect().Netuid, provider.ReceiverHotkey(), key.Hotkey())
	}
	entry(computeservice.ComputeProviderIdEngy, self.provider, self.signer.key)
	for _, seller := range self.sellers {
		if _, known := computeservice.ComputeProviderKindOf(seller.id); known && seller.key != nil {
			entry(seller.id, seller.provider, seller.key)
		}
	}
	return computeservice.ParseGammaTreasuryConfig(file, nil)
}

// compute_direct_settle's run as taskworker installs it, over env, the policy and the provider hosts the broker reaches,
// its lookups signed by signer, nil for a process that was given none.
func (self *directComputeWorld) settleRun(env operator.Env, signer computeservice.ComputeHotkeySigner, log sidecar.Logger) *taskworker.ComputeDirectSettleRun {
	return taskworker.NewComputeDirectSettleRun(&taskworker.ComputeDirectSettleArgs{
		Env: func() operator.Env { return env }, Config: self.settleTreasuryConfig, Providers: self.settings.Providers,
		Policy: self.brokerPolicy, Signer: signer, HttpClient: self.providerHttpClient(),
		Ledger: self.ledger, Settings: self.settings.Broker, Log: log,
		Registry: func(args *computeservice.ComputeProviderRegistryArgs) (computeservice.ComputeDirectSettleProviders, error) {
			if self.extension.adapters != nil {
				return self.engine.Providers(), nil
			}
			// The provider refuses a lookup signed off its own clock, which a case leaves behind the job's.
			args.Clock = self.clock
			return computeservice.NewComputeProviderRegistry(args)
		},
	})
}

// The minute job as taskworker installs it, on a process whose clock has already reached the end of the provider's
// window. Calls just made are then due, and it meets their devices' own settlements.
func (self *directComputeWorld) settleJobAhead(ahead time.Duration) *taskworker.ComputeDirectSettleRun {
	self.t.Helper()
	return self.settleRun(self.taskworkerEnv(ahead), self.settleSigner, nil)
}

// A taskworker's Env over the world's stores, its clock ahead of the world's.
func (self *directComputeWorld) taskworkerEnv(ahead time.Duration) operator.Env {
	self.t.Helper()
	host := sidecarhost.NewServiceHost(self.t3.Context(), &sidecarhost.ServiceHostOptions{
		Postgres: true, Blobs: self.clusters(), Clock: self.computeLedgerWorld.clock.WithOffset(ahead), ServiceTokens: self.t3.ServiceTokens(),
	})
	env, err := core.NewProcessEnv("taskworker", host)
	if err != nil {
		self.t.Fatal(err)
	}
	return env
}

// Scripts count turns that all stop at their own barrier after the first delta.
func (self *directComputeWorld) scriptStalled(count int, usage *computetest.FakeInferenceUsage) []*computetest.ScriptedStall {
	stalls := make([]*computetest.ScriptedStall, 0, count)
	for range count {
		stall := computetest.NewScriptedStall(1)
		turn := directFixtureTurn()
		turn.Stall, turn.Usage = stall, usage
		self.provider.Script(turn)
		stalls = append(stalls, stall)
	}
	return stalls
}

// Waits for every barrier to hold a call the provider accepted.
func (self *directComputeWorld) awaitStalled(ctx context.Context, stalls []*computetest.ScriptedStall) {
	self.t.Helper()
	for index, stall := range stalls {
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			self.t.Fatalf("only %d of %d calls reached the provider: %v", index, len(stalls), ctx.Err())
		}
	}
}
