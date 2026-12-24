//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// OVR-3 and OVR-4 on Sam's Community network. His NAS, a stock ur device, holds the network's store, and his laptop and
// his phone each run the SDK's app. URnetwork holds no policy of the network's, so each device reads the signed policy
// from that store, and the broker knows Sam by his account alone (D-CACL-9).
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// Sam's network over the two sellers.
type userOvrSam struct {
	*userOvrWorld
	home   *userVariantWorld
	laptop *userOvrDesk
	phone  *userOvrPhone
	// the NAS, the laptop and the phone
	woken []*pay3NoticeDevice
}

// Runs one case on Sam's network.
func runUserOvrSam(t *testing.T, name string, run func(ctx context.Context, sam *userOvrSam)) {
	t.Helper()
	stock := newUserVariantRun(t, name, "default")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, name, nil)
	executable, _ := parExecutable(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := &userOvrWorld{local: newParEngine(t, []*sidecar.InferManifestModel{parModel("par", 200*1024)}), settings: userOvrClosedSettings(), executable: executable, closing: closing}
		// what each app opened with, the laptop's first
		hostClass, opened := sdk.SidecarHostClassDesktop, []*sidecar.InferSettings{}
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
		settings.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			device.settings.HostClass = hostClass
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, device.space, device.keyStore, device.presence, device.settings, func(settings *sidecar.SidecarSettings) {
				world.configureDirectDevice("", settings)
				opened = append(opened, settings.Infer)
			})
			if err != nil {
				t.Fatalf("open the SDK app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		home := newUserVariantBase(t, settings)
		// two devices enroll and join by a terminal before the case begins
		ctx, cancel := home.World.StepContext(t.Context(), settings.OpenTimeout+world.settings.Timeout)
		defer cancel()
		ledger := attachComputeLedgerWorld(t, home.World)
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		// The broker reads who calls as its block does. The direct world's own gate looks for every network's
		// configuration at api, which holds none of a Community network.
		callers, closeCallers, err := computehost.NewHostAuthState(home.World.T3().Context(), home.World.T3().Host(),
			computeservice.DefaultComputeEngineSettings(), nil, &computehost.HostDeps{ServiceTokens: home.World.T3().ServiceTokens()})
		if err != nil {
			t.Fatal(err)
		}
		home.World.T3().OnClose(closeCallers)
		clock := &directFixtureClock{schedule: ledger.clock, scheduleStart: ledger.clock.Now()}
		extension := userOvrExtension(t, clock, world.local)
		// an app names its network as it ships
		extension.device = nil
		extension.deps = func(deps *computeservice.ComputeEngineDeps) { deps.AuthState = callers }
		world.directComputeWorld = newExtendedDirectComputeWorld(t, ctx, ledger, clock, extension)
		world.saygm = world.sellers[0].provider

		home.SignUp(ctx, t)
		home.OpenNas(ctx, t)
		networkId, memberId := home.NetworkId(), home.Network.MemberId()
		world.ledger.allowNetwork(networkId)
		world.paidLot(ctx, networkId, world.settings.FundingNanoUsd)
		laptop := home.AddPhone(ctx, t)
		hostClass = sdk.SidecarHostClassIos
		home.OpenPhone(ctx, t)
		cores := []*sidecar.Sidecar{laptop.app.Core(), home.Phone.app.Core()}
		vault := makeUserPlanVault(ctx, t, cores[0], memberId)
		for i, name := range []string{"sam-laptop", "sam-phone"} {
			awaitUserPlanVault(ctx, t, name, cores[i], vault)
			prepareUserBotFileRecord(ctx, t, cores[i])
		}
		userRecoveryWait(ctx, t, "the broker to know Sam's network", func() (bool, error) {
			_, answer := callers.Features(networkId)
			return answer == computeservice.ComputeAuthAllowed, fmt.Errorf("the broker answers %d", answer)
		})
		sam := &userOvrSam{userOvrWorld: world, home: home}
		sam.laptop = world.openDesk(ctx, "Sam", memberId, world.attachDirectCore(ctx, cores[0], opened[0]))
		sam.laptop.acknowledge(ctx)
		sam.phone = world.openPhone("Sam", world.attachDirectCore(ctx, cores[1], opened[1]))
		sam.woken = userOvrClientWakes(ctx, t, home.Nas.Binding.ClientId, cores[0].Identity().ClientId, cores[1].Identity().ClientId)
		disturbed := stock.Disturb(t, home.World, 0, 1, userOvrLostAnswer(stock))
		run(ctx, sam)
		disturbed()
		stock.Complete()
	})
}

// Each of Sam's devices has been sent count wakes.
func (self *userOvrSam) checkWakes(ctx context.Context, count int) {
	self.t.Helper()
	for _, watch := range self.woken {
		watch.requireHints(ctx, self.t, count)
	}
}

// Sam's phone and laptop show SayGM's question in state, open or not. The broker knows no member of a Community network,
// so each device is told of its own calls alone, all of them the laptop's here.
func (self *userOvrSam) checkQuestion(ctx context.Context, label, state string, open bool, count int64) {
	self.t.Helper()
	for screen, own := range map[*userOvrScreen]int64{self.laptop.userOvrScreen: count, self.phone.userOvrScreen: 0} {
		view, saygm := screen.overruns(ctx, "saygm")
		if saygm.State != state || saygm.Open != open || saygm.Count != own || len(view.Overruns) != int(own) || !view.CanAnswer {
			self.t.Errorf("%s: %s shows SayGM as %+v with %d overruns, answerable %t, want %s, open %t, %d calls", label, screen.name, saygm, len(view.Overruns), view.CanAnswer, state, open, own)
		}
	}
}

// newUserVariantBase: the NAS founds the network, serves its index and takes in the phone and the laptop, whose app makes
// the agents.
func userOvrSamLog(agents int) []string {
	return append([]string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas"}, userOvrAgentsLog("Sam", agents)...)
}

// How a case on Sam's network ends. URnetwork's services hold none of what was said, and no object of Sam's at all: his
// NAS has the network's store.
func (self *userOvrSam) came(ctx context.Context, said []string, came *userOvrCame) {
	t := self.t
	t.Helper()
	stores := scanUserPayPrivacy(t, self.World, self.serviceLog, said...)
	if objects, keys, rows := stores.Counts(); objects != 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Errorf("the scan read %d objects, %d Redis keys and %d rows, with errors %v, want no object of Sam's", objects, keys, rows, stores.Errors())
	}
	came.network, came.client, came.community = self.home.Network, self.phone.caller.core.ConfigFollower().Client(), true
	came.desks, came.phones = []*userOvrDesk{self.laptop}, []*userOvrPhone{self.phone}
	came.others = map[sidecar.Id]string{self.home.Nas.Binding.SidecarId: "nas"}
	self.userOvrWorld.came(ctx, said, came)
}

// Waits until every device of Sam's reads the policy his phone last saved, which stops the direct calls of providers.
func (self *userOvrSam) follow(ctx context.Context, providers ...string) {
	t := self.t
	t.Helper()
	config, err := self.phone.caller.core.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	version := config.Pin().GetVersion()
	self.home.Nas.AwaitConfig(ctx, t, version)
	for _, core := range []*sidecar.Sidecar{self.laptop.core(), self.phone.caller.core} {
		config, err := core.ConfigFollower().WaitStanding(ctx)
		if err != nil {
			t.Fatal(err)
		}
		state, err := config.WaitFor(ctx, version)
		if err != nil {
			t.Fatalf("a device did not verify version %d of Sam's policy: %v", version, err)
		}
		acl, err := state.Acl()
		if err != nil {
			t.Fatal(err)
		}
		if stopped := acl.Rows().GetComputeRows().GetDirectStopped(); !slices.Equal(stopped, providers) {
			t.Errorf("version %d of Sam's policy stops the direct calls of %q, want %q", version, stopped, providers)
		}
	}
}

// Also, on Community every device of Sam's gets the wake, and he answers on his phone, whose copy of the signed policy
// lets him write the compute block.
func TestE2eUserOvr3Community(t *testing.T) {
	runUserOvrSam(t, "OVR-3", func(ctx context.Context, sam *userOvrSam) {
		t, laptop := sam.t, sam.laptop
		builder, agentId := laptop.openWithLeft(ctx, "build-helper", userOvrSaygmFlash, 5*userOvrCent)
		sam.checkWakes(ctx, 0)
		const task = "Summarize the failing build."
		laptop.overrun(ctx, builder, task)
		sam.checkWakes(ctx, 1)
		laptop.hears(ctx, "saygm")
		sam.phone.hears(ctx, "saygm")
		sam.checkQuestion(ctx, "after the overrun", "in_use", true, 1)
		laptop.checkOverrun(ctx, &sidecar.ComputeOverrunItem{AgentId: &agentId, MemberId: &laptop.memberId, Provider: 3, ProviderSlug: "saygm",
			CatalogId: "saygm-" + userOvrR2, DeclaredId: "saygm-" + userOvrFlash, BindingBudget: "agent_day",
			AmountNanoUsd: userOvrPastCharge, OverrunNanoUsd: 195 * userOvrCent}, "build-helper")
		// the store's own device asks too
		nas := sam.home.Nas.Terminal(ctx, t, "compute", "providers")
		if shown := nas.Finish(); !strings.Contains(shown, "Keep using SayGM? Choose keep or stop.") {
			t.Errorf("ur compute providers on the NAS shows:\n%s", shown)
		}
		if told := userOvrMcpBalance(ctx, t, laptop.openMcp(ctx)); strings.Contains(told, "SayGM") || strings.Contains(told, "saygm") {
			t.Errorf("compute_balance tells an agent on Sam's laptop: %s", told)
		}

		sam.phone.answer(ctx, "saygm", "keep")
		sam.checkWakes(ctx, 2)
		sam.checkQuestion(ctx, "after Sam's answer", "kept", false, 1)
		sam.came(ctx, []string{task}, &userOvrCame{saygm: "kept", engy: "in use", costs: userOvrOverrunCosts(1), statements: userOvrSamLog(1), alarms: map[string]int{userOvrAlarmMismatch: 1}})
	})
}

// Also, on Community the stop is a rule of the policy Sam's store holds, and each device refuses SayGM from it: the
// broker, which reads no policy of the network's, is never asked.
func TestE2eUserOvr4Community(t *testing.T) {
	runUserOvrSam(t, "OVR-4", func(ctx context.Context, sam *userOvrSam) {
		t, laptop := sam.t, sam.laptop
		builder, _ := laptop.openWithLeft(ctx, "build-helper", userOvrSaygmFlash, 5*userOvrCent)
		tester, porter := laptop.open("test-runner", userOvrSaygmFlash), laptop.open("porter", userOvrEngyFlash)
		testerId := laptop.billed(ctx, tester)
		const task = "Summarize the failing build."
		laptop.overrun(ctx, builder, task)
		sam.follow(ctx)

		sam.phone.answer(ctx, "saygm", "stop")
		sam.follow(ctx, "saygm")
		sam.checkQuestion(ctx, "after the stop", "stopped", false, 1)
		const refused, carry, carried = "Run the tests.", "Pack the crates.", "Nine crates are packed."
		laptop.refused(ctx, tester, userOvrSaygmFlash, refused, "your network stopped using SayGM")
		sam.holdsOf(testerId, computeservice.ComputeProviderCodeSaygm, 0)
		laptop.checkGreyed(ctx, "Your network stopped using SayGM")
		if row := readUserBotAgentsJson[sidecar.InferPicker](t, func() (string, error) {
			return sdk.NewSidecarModelsForTest(t, sam.phone.caller.core).Picker(string(sidecar.PickerChat), true)
		}).Entry(userOvrSaygmFlash); row == nil || row.Disabled != "Your network stopped using SayGM" {
			t.Errorf("the picker on Sam's phone shows SayGM's model as %+v", row)
		}
		// engy goes on
		sam.provider.Script(userOvrAnswer(carried))
		laptop.prompt(porter, carry)
		laptop.answered(ctx, porter, carried, userOvrEngyFlash)
		laptop.settled(ctx)

		sam.phone.answer(ctx, "saygm", "resume")
		sam.follow(ctx)
		sam.checkQuestion(ctx, "after Use again", "in_use", false, 1)
		const back, backAnswer = "Run the tests again.", "Thirteen tests pass."
		laptop.serves(ctx, tester, userOvrSaygmFlash, back, backAnswer)
		sam.came(ctx, []string{task, refused, carry, carried, back, backAnswer}, &userOvrCame{saygm: "in use", engy: "in use", statements: userOvrSamLog(3), alarms: map[string]int{userOvrAlarmMismatch: 1},
			costs: append(userOvrOverrunCosts(1), userOvrCost{model: "saygm-" + userOvrFlash, amount: userOvrSmallCharge, count: 1},
				userOvrCost{model: "engy-" + userOvrFlash, amount: userOvrSmallCharge, count: 1})})
	})
}
