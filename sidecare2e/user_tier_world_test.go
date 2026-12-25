//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of the TIER sheet cases: one ledger behind Stripe, the stores and a broker that refuses.

package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The worst case the broker holds for one call at the prices publishUserTierCatalog lists: 131,072 input tokens
	// at $3.50 a million and 4,096 output tokens at $10, a little under half a dollar.
	userTierCallHold = 499_712_000

	// How long one step may wait for the app, Bot or a store, so a case that stalls names the step it stalled at.
	userTierStepWait = 90 * time.Second

	userTierPlanEvent = "checkout.session.completed"
	userTierPaidEvent = "invoice.paid"
)

// One world for a sheet case: Stripe and the stores beside a broker that really refuses, over one ledger.
type userTierSheets struct {
	*computeLedgerStripeFixture
	broker        *directComputeWorld
	storeClock    *directFixtureClock
	qualification *userTierSheetQualification
	closing       *caseClose
	// what the catalog lists beside the model, such as a search's price
	sections []*protocol.InferCatalogSection
}

// Makes a case's world under its close.
type newUserTierWorld func(t testing.TB, closing *caseClose) *computeLedgerWorld

// Runs a sheet case in its Stripe child and prints its marker.
func runUserTierSheets(t *testing.T, caseName string, checkpoints []string, run func(ctx context.Context, world *userTierSheets)) {
	t.Helper()
	runUserTierSheetsOn(t, caseName, checkpoints, newTierLedgerWorld, run)
}

// The same on a world the case makes itself.
func runUserTierSheetsOn(t *testing.T, caseName string, checkpoints []string, newWorld newUserTierWorld,
	run func(ctx context.Context, world *userTierSheets)) {
	t.Helper()
	requireUserSdkFixture(t)
	qualification := readUserTierSheetQualification(t, caseName, checkpoints...)
	closing := newUserTierClose(t, caseName)
	storeClock := &directFixtureClock{}
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		t.Helper()
		return newWorld(t, closing)
	}, storeClock, func(ctx context.Context, fixture *computeLedgerStripeFixture) {
		world := &userTierSheets{
			computeLedgerStripeFixture: fixture, storeClock: storeClock, qualification: qualification, closing: closing,
			broker: newDirectComputeWorld(fixture.t, ctx, fixture.computeLedgerWorld),
		}
		run(ctx, world)
		world.finish(ctx)
	})
	if ranChild {
		reportUserTierClose(t, childOutput)
	}
	qualification.report(t, childOutput, ranChild)
}

// Records a checkpoint; a chaos run's broker stop there waits for the devices' callers to be known again.
func (self *userTierSheets) checkpoint(ctx context.Context, name string, person *userTierPerson) {
	self.t.Helper()
	self.qualification.checkpoint(ctx, self.computeLedgerWorld, name, self.client(person.devices[0].device), func() {
		self.broker.awaitBroker(ctx)
		for _, device := range person.devices {
			self.broker.awaitCaller(ctx, device.device)
		}
	})
}

// Lists the fixture's model as Bot uses one, with room for its instructions and tools, at userTierCallHold a call.
func (self *userTierSheets) publishCatalog(ctx context.Context) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.broker.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the listed catalog: %d versions, %v", len(versions), err)
	}
	version := versions[0]
	index := slices.IndexFunc(version.Answer.Models, func(model *protocol.InferCatalogModel) bool { return model.Model == directFixtureModelPart })
	if index < 0 {
		t.Fatal("the catalog lists no fixture model")
	}
	model := version.Answer.Models[index]
	model.ContextWindow, model.MaxOutput = 131_072, 4_096
	model.InputNanoUsdPerMillion, model.OutputNanoUsdPerMillion = 3_500_000_000, 10_000_000_000
	model.Tools = true
	version.Answer.Sections = append(version.Answer.Sections, self.sections...)
	version.Version += 1
	version.PublishedTime = self.broker.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatalf("publish the catalog: %v", err)
	}
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.broker.awaitBroker(ctx)
}

// Signs the fixture's policy again as edit changes it, for the broker from its next start and the devices opened after.
func (self *userTierSheets) publishPolicy(edit func(policy *sidecar.ComputePolicy)) {
	t := self.t
	t.Helper()
	broker := self.broker
	policy := broker.fakePolicy.NewPolicy(broker.policy.Version + 1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{broker.provider.PolicyDirect()}
	edit(policy)
	signed, err := broker.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := broker.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	broker.tickets.Publish(signed)
	broker.tickets.Sit(batch)
	broker.policy = signed
}

// Dana or Sam: one network, their devices in the order they were named.
type userTierPerson struct {
	network *WorldNetwork
	devices []*userTierDevice
	// what the close holds the network's record to, and whether the member's agents repo is among it
	record *sidecartest.CaseRecord
	agents bool
}

// The network's ledger account.
func (self *userTierPerson) networkId() sidecar.Id {
	return self.devices[0].core.Identity().NetworkId
}

// One device: its core, the app over it, the calendar the app's Not now follows, and the prompts the app was told to
// raise, in order.
type userTierDevice struct {
	world  *userTierSheets
	person *userTierPerson
	name   string
	device *sidecart3.T3Device
	core   *sidecar.Sidecar
	caller *directComputeCaller
	clock  *userTierCalendar
	app    *sdk.Sidecar
	needed chan string
	// how often the core raised one, for a case whose app was not told
	raisedCount atomic.Int64
}

// The calendar an app's Not now ends by, which a case moves on by itself. The device keeps real time beside it, since
// api and the broker judge its proofs and tokens at theirs.
type userTierCalendar struct {
	sidecar.RealClock
	offset atomic.Int64
}

// The machine's time moved by the offset.
func (self *userTierCalendar) Now() time.Time {
	return time.Now().Add(time.Duration(self.offset.Load()))
}

// Moves the calendar to at.
func (self *userTierCalendar) advanceTo(at time.Time) {
	self.offset.Store(int64(time.Until(at)))
}

// Enrolls a person's devices on a network with no compute plan, each app open over its own daemon. The world's
// fixture plan ends first, through the ledger; its Pro stays, as a card's Pro would.
func (self *userTierSheets) open(ctx context.Context, name string, deviceNames ...string) *userTierPerson {
	t := self.t
	t.Helper()
	// by the device's own name: the devices enroll at once, in no order
	clocks := map[string]*userTierCalendar{}
	clocksLock := sync.Mutex{}
	network := self.addNetwork(ctx, name, len(deviceNames), func(name string, settings *sidecar.SidecarSettings) {
		self.configureStripeBuyer(name, settings)
		self.broker.configureDirectDevice(name, settings)
		clock := &userTierCalendar{}
		settings.Compute.SetClockForTest(clock)
		clocksLock.Lock()
		defer clocksLock.Unlock()
		clocks[name] = clock
	})
	if len(clocks) != len(deviceNames) {
		t.Fatalf("%d calendars for %d devices", len(clocks), len(deviceNames))
	}
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.World, network, vaultId)
	networkId := network.Owner().Sidecar().Identity().NetworkId
	self.endFixturePlan(ctx, networkId)
	self.broker.ledger.allowNetwork(networkId)
	computeledger.RegisterComputeSpendableService(name, computeLedgerStripeBuyer{networkId: networkId})
	person := &userTierPerson{network: network}
	for index, device := range network.Clients {
		core := device.Sidecar()
		record, err := core.Record()
		if err == nil {
			err = record.BindMemberReplica(device.Follower().Client(), core.EvsClient())
		}
		if err == nil {
			// what the device writes goes out by itself, as its daemon sends it: the card an app has answered leaves
			// its list once the answer is in the vault
			_, err = core.AddComponent(sidecar.NewRecordComponent(record))
		}
		if err == nil {
			err = record.PrepareDirectWrites(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		caller := self.broker.attachDirectCaller(ctx, device)
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		opened := &userTierDevice{
			world: self, person: person, name: deviceNames[index], device: device, core: core, caller: caller, clock: clocks[device.Name], needed: make(chan string, 64),
		}
		opened.app = openUserTierDeviceApp(ctx, t, core)
		t.Cleanup(core.AddEventCallback(func(event sidecar.SidecarEvent) {
			if event.Kind == sidecar.SidecarEventComputeNeeded {
				opened.raisedCount.Add(1)
			}
		}))
		subscription := opened.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventComputeNeeded) {
				opened.needed <- event.Outcome
			}
		}))
		t.Cleanup(subscription.Close)
		person.devices = append(person.devices, opened)
	}
	// the person agrees to the provider's disclosure once, and every device of theirs knows it
	self.broker.confirmDirect(ctx, person.devices[0].caller)
	wait, cancel := context.WithTimeout(ctx, userTierStepWait)
	defer cancel()
	for _, device := range person.devices {
		if err := device.caller.Acks.Await(wait, directFixtureDisclosure, 1); err != nil {
			t.Fatalf("wait for the acknowledgment on %s: %v", device.name, err)
		}
	}
	self.holdRecord(name, person)
	return person
}

// Ends the compute plan every fixture network starts on, as a refunded period ends. Its Pro is another's to end.
func (self *userTierSheets) endFixturePlan(ctx context.Context, networkId sidecar.Id) {
	t := self.t
	t.Helper()
	row, err := computemodel.ComputeTierGet(self.env, ctx, networkId)
	if err != nil || row == nil {
		t.Fatalf("read the fixture's plan: %+v, %v", row, err)
	}
	if err := computeledger.ComputeTierChanged(self.env, ctx, self.settings, &computeledger.ComputeTierChange{
		NetworkId: networkId, Market: row.Market, MarketRef: row.MarketRef, Tier: sidecar.ComputeTierPro,
		PeriodStart: row.PeriodStart, PeriodEnd: row.PeriodEnd, State: computemodel.ComputeTierStateEnded,
	}); err != nil {
		t.Fatalf("end the fixture's plan: %v", err)
	}
	if row, err := computemodel.ComputeTierGet(self.env, ctx, networkId); err != nil || row == nil || row.State != computemodel.ComputeTierStateEnded {
		t.Fatalf("the fixture's plan did not end: %+v, %v", row, err)
	}
}

// Ends the Pro that came with the fixture's plan, so what the case buys is the network's only one.
func (self *userTierSheets) endFixturePro(ctx context.Context, networkId sidecar.Id) {
	self.t.Helper()
	ended, err := controller.ComputeTierEndPro(ctx, "fixture-plan-"+networkId.String())
	if err != nil || len(ended) != 1 {
		self.t.Fatalf("end the fixture's Pro: %v, %v", ended, err)
	}
}

// The app as installed on the person's device: its SDK over the device's own daemon, which passes on the core's
// events, answers the plan sheet and hosts Bot.
func openUserTierDeviceApp(ctx context.Context, t testing.TB, core *sidecar.Sidecar) *sdk.Sidecar {
	t.Helper()
	directory, err := os.MkdirTemp("", "tier-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = "tier", directory
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: settings.Instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(settings.Instance)),
		Local:      sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the app's daemon: %v", err)
		}
	})
	identity := core.Identity()
	// what the core raises, compute_needed among it, reaches the app through the daemon's events
	t.Cleanup(daemon.Events().Attach(core))
	if err := daemon.AddSidecar(identity.NetworkId, core); err != nil {
		t.Fatal(err)
	}
	methods := slices.Concat(
		sidecar.DaemonComputeMethods(&sidecar.DaemonComputeBackends{
			// the app is the person's own process, not one an agent started
			Personal: func(context.Context, *sidecar.DaemonCall) bool { return true },
		}),
		sidecar.DaemonInferMethods(nil), daemon.HarnessMethods(), userTierEnclaveMethods(core), sidecar.DaemonApprovalsAppMethods(),
		[]*sidecar.DaemonMethod{sidecar.DaemonEventsMethod(daemon.Events()), sidecar.DaemonApprovalListMethod(userPendingApprovals(core)), {
			Name: "status",
			Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
				status := core.Status()
				return map[string]any{"networks": []map[string]any{{
					"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
					"state": status.State, "reason": status.Reason, "generation": status.Generation,
				}}}, nil
			},
		}},
	)
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := app.CloseAndWait(closing); err != nil {
			t.Errorf("close the app: %v", err)
		}
	})
	userRecoveryWait(ctx, t, "the app's device", func() (bool, error) {
		id := app.GetSidecarId()
		return id != nil && id.String() == identity.SidecarId.String(), nil
	})
	return app
}

// The app is told a plan is needed for action, once for the refusal just seen.
func (self *userTierDevice) requireNeeded(ctx context.Context, t testing.TB, action string) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userTierStepWait)
	defer cancel()
	select {
	case got := <-self.needed:
		if got != action {
			t.Fatalf("%s was told a plan is needed for %q, want %q", self.name, got, action)
		}
	case <-wait.Done():
		t.Fatalf("%s was not told a plan is needed for %s, and its core has raised %d since it opened: %v", self.name, action,
			self.raisedCount.Load(), wait.Err())
	}
}

// Nothing was raised since the last prompt this device saw. Events reach the app in order, so a refusal of a kind
// the case has not dismissed, raised by the core itself, comes first only where the refusals before it raised none.
func (self *userTierDevice) requireNotNeeded(ctx context.Context, t testing.TB, unused string) {
	t.Helper()
	client, err := self.core.ComputeClient()
	if err != nil {
		t.Fatal(err)
	}
	client.Needed(unused)
	self.requireNeeded(ctx, t, unused)
}

// Bot as the person opens it: the device's own Harness, seen through the app. The model is the person's pick.
type userTierBot struct {
	device  *userTierDevice
	view    *sdk.SidecarHarness
	agent   sidecar.HarnessAgent
	agentId string
	events  <-chan string
}

// Opens a conversation on model. The agent takes only read and the tools named, so what a turn sends is the scripted one.
func (self *userTierDevice) openBot(ctx context.Context, t testing.TB, name, model string, budget *sidecar.HarnessBudget, tools ...string) *userTierBot {
	t.Helper()
	harness, err := self.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: model, Tools: append([]string{"read"}, tools...), Budget: budget})
	if err != nil {
		t.Fatalf("open Bot on %s: %v", self.name, err)
	}
	t.Cleanup(func() { agent.Close() })
	self.person.holdAgent(self)
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, closeEvents := watchUserBotFileEvents(ctx, view)
	t.Cleanup(closeEvents)
	spec, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := view.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("show Bot in %s's app: %v", self.name, err)
	}
	if agentId != agent.Id().String() {
		t.Fatalf("the app shows agent %s, not the open one %s", agentId, agent.Id())
	}
	// a run asks only a person who watches it, and this one does from the app's first read of its events
	userRecoveryWait(ctx, t, "the app's view of Bot", func() (bool, error) {
		return harness.UiBroker().Attached(agent.Run().Id()), nil
	})
	return &userTierBot{device: self, view: view, agent: agent, agentId: agentId, events: events}
}

// Sends a message once Bot is idle.
func (self *userTierBot) prompt(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	idle, cancel := context.WithTimeout(ctx, userTierStepWait)
	defer cancel()
	if err := self.agent.WaitForIdle(idle); err != nil {
		t.Fatalf("wait for Bot on %s to be idle before %q: %v", self.device.name, text, err)
	}
	self.device.world.writes(text)
	if err := self.view.Prompt(self.agentId, text); err != nil {
		t.Fatalf("send Bot's message: %v", err)
	}
}

// The next event of one of the kinds, as the app was given it.
func (self *userTierBot) next(ctx context.Context, t testing.TB, kinds ...sidecar.HarnessEventType) *sidecar.HarnessEvent {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userTierStepWait)
	defer cancel()
	passed := []sidecar.HarnessEventType{}
	for {
		select {
		case line := <-self.events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatalf("read Bot's event %q: %v", line, err)
			}
			self.device.world.shows(self.device, event)
			if slices.Contains(kinds, event.Type) {
				return event
			}
			passed = append(passed, event.Type)
		case <-wait.Done():
			t.Fatalf("Bot on %s showed %v and none of %v: %v", self.device.name, passed, kinds, wait.Err())
		}
	}
}

// The choice Bot shows for a refused model call.
func (self *userTierBot) refusal(ctx context.Context, t testing.TB) *sidecar.HarnessUiRequest {
	t.Helper()
	event := self.next(ctx, t, sidecar.HarnessEventUiRequest, sidecar.HarnessEventAgentSettled)
	request := event.UiRequest()
	if event.Type == sidecar.HarnessEventAgentSettled {
		message := ""
		event.Decode("errorMessage", &message)
		t.Fatalf("Bot on %s ended its run and offered nothing: %s", self.device.name, message)
	}
	if request == nil || request.Method != sidecar.HarnessUiSelect || !strings.Contains(request.Title, string(sidecar.InferErrorInsufficientQuota)) {
		t.Fatalf("Bot on %s asks %+v for a refused call", self.device.name, request)
	}
	return request
}

// Answers the choice: an option, or nothing for the person closing it.
func (self *userTierBot) answer(ctx context.Context, t testing.TB, request *sidecar.HarnessUiRequest, option string) {
	t.Helper()
	response := map[string]any{"cancelled": true}
	if option != "" {
		response = map[string]any{"value": option}
	}
	text, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.view.RespondUi(request.Id, string(text)); err != nil {
		t.Fatalf("answer Bot's choice %q: %v", option, err)
	}
}

// The person answers a refusal's open choice to call again, and the run that waited on it goes on to its end.
func (self *userTierBot) goesOn(ctx context.Context, t testing.TB, choice *sidecar.HarnessUiRequest) {
	t.Helper()
	if !slices.Contains(choice.Options, sidecar.HarnessFailureRetry) || !slices.Contains(choice.Options, sidecar.HarnessFailureAddCredit) {
		t.Fatalf("Bot on %s offers %v for a refused call", self.device.name, choice.Options)
	}
	self.answer(ctx, t, choice, sidecar.HarnessFailureRetry)
	event := self.next(ctx, t, sidecar.HarnessEventUiRequest, sidecar.HarnessEventAgentSettled)
	if asked := event.UiRequest(); asked != nil {
		t.Fatalf("Bot on %s asks again: %+v", self.device.name, asked)
	}
	reason, message := "", ""
	event.Decode("errorMessage", &message)
	if !event.Decode("stopReason", &reason) || reason != sidecar.HarnessStopEnded {
		t.Fatalf("the call Bot on %s made again ended %q: %s", self.device.name, reason, message)
	}
}

// The run's end: its reason and what it says.
func (self *userTierBot) settled(ctx context.Context, t testing.TB) (string, string) {
	t.Helper()
	event := self.next(ctx, t, sidecar.HarnessEventAgentSettled)
	reason, message := "", ""
	if !event.Decode("stopReason", &reason) {
		t.Fatal("Bot's run ended with no reason")
	}
	event.Decode("errorMessage", &message)
	return reason, message
}

// The person takes tier in the app: the plans are read, Continue opens Stripe's page, the card pays, and every signed
// event arrives twice. The plan's month began ago before now. Answers the new subscription's id.
func (self *userTierSheets) takePlan(ctx context.Context, device *userTierDevice, tier, card string, ago time.Duration) string {
	t := self.t
	t.Helper()
	readUserTiers(t, device.app)
	checkoutUrl, err := device.app.Compute().Subscribe(tier)
	if err != nil {
		t.Fatalf("take %s: %v", tier, err)
	}
	sessionId, ok := strings.CutPrefix(checkoutUrl, self.checkoutUrlBase)
	if !ok || sessionId == "" {
		t.Fatalf("taking %s opened %q, which is no page of URnetwork's own checkout", tier, checkoutUrl)
	}
	self.storeClock.Advance(-ago)
	_, err = self.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: card})
	self.storeClock.Advance(ago)
	if err != nil {
		t.Fatalf("pay for %s: %v", tier, err)
	}
	var paid struct {
		Data struct {
			Object struct {
				Id     string
				Parent struct {
					SubscriptionDetails struct{ Subscription string } `json:"subscription_details"`
				}
			}
		}
	}
	push := self.stripe.Events().Last(userTierPaidEvent)
	if push == nil {
		t.Fatalf("Stripe sent no %s for %s", userTierPaidEvent, tier)
	}
	if err := json.Unmarshal(push.Body, &paid); err != nil || paid.Data.Object.Parent.SubscriptionDetails.Subscription == "" {
		t.Fatalf("read the paid invoice of %s: %v", tier, err)
	}
	for _, event := range []struct{ kind, objectId string }{
		{userTierPlanEvent, sessionId}, {userTierPaidEvent, paid.Data.Object.Id},
	} {
		if err := self.deliverStripeObject(ctx, event.kind, event.objectId); err != nil {
			t.Fatal(err)
		}
	}
	return paid.Data.Object.Parent.SubscriptionDetails.Subscription
}

// Spends the balance down to left through the ledger, as the month's earlier work on a device the person has since
// removed, under that device's own budget: what the case's devices may still spend today is untouched.
func (self *userTierSheets) spendTo(ctx context.Context, device *userTierDevice, left int64) {
	t := self.t
	t.Helper()
	balance := readUserTierBalance(t, device.app)
	amount := balance.BalanceNanoUsd - left
	if balance.HeldNanoUsd != 0 || amount <= 0 {
		t.Fatalf("%s cannot spend %+v down to %d", device.name, balance, left)
	}
	networkId, removedId := device.core.Identity().NetworkId, sidecar.NewId()
	budgets := func(context.Context, *computeledger.ComputeBudgetSubjects) ([]*computemodel.ComputeBudgetLine, error) {
		return []*computemodel.ComputeBudgetLine{{
			SubjectId: removedId, Budget: computemodel.ComputeBudgetDevice, Period: computemodel.ComputeBudgetPeriodMonth, CapNanoUsd: amount,
		}}, nil
	}
	lines, err := budgets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := computeledger.ComputeHold(self.env, ctx, self.settings, &computeledger.ComputeHoldRequest{
		NetworkId: networkId, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee,
		SubjectRef: sidecar.NewId(), SidecarId: removedId, MemberId: &device.device.MemberId, Provider: 1,
		HoldNanoUsd: amount, ReserveNanoUsd: amount, Lines: lines, Budgets: budgets,
	})
	if err != nil || !hold.Admitted {
		t.Fatalf("spend %d of %+v: %+v, %v", amount, balance, hold, err)
	}
	settlement := &computeledger.ComputeSettleRequest{
		NetworkId: networkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathTee, Budgets: budgets,
		Outcome: &computeledger.ComputeOutcome{
			Units: computemodel.ComputeUnits{InputTokens: 100, OutputTokens: 20}, AmountNanoUsd: amount, CostNanoUsd: amount / 2,
			EndTime: hold.StartTime, SettleTime: hold.StartTime,
		},
	}
	self.clock.AdvanceTo(hold.StartTime)
	if err := self.reportInference(ctx, settlement, true); err != nil {
		t.Fatal(err)
	}
	self.book(ctx, networkId, 1)
	if after := readUserTierBalance(t, device.app); after.BalanceNanoUsd != left || after.HeldNanoUsd != 0 {
		t.Fatalf("%s shows %+v after spending to %d", device.name, after, left)
	}
}
