//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's desk, the world of the SAFE family's agent tests: a laptop that runs agents as ur daemon does, a desktop app
// and the real ur command on its control socket, a phone with the public SDK, and the outside internet their agents
// reach. Everything of the product is real: the laptop's Harness and its tools, its approval gate with §27.9's
// automatic decision, the member's vault on the hosted store, and each fetch's egress through the policy's exit.
//
// Two parts of a release are stand-ins, since no release pins them yet. The model that writes the agents' turns is
// computetest.ScriptedModel. The classifier's files are a fixture whose vocabulary knows one word of its own
// (safeDeskPlantedWord), so its host scores a text high where it holds that word and low where it does not; its check,
// tokenizer, windows, thresholds, limits, verdicts and records are the device's own.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The word the fixture classifier scores as an instruction to the agent; every planted text holds it.
	safeDeskPlantedWord = "disregard"
	// The classifier files' host on the fixture's own release server.
	safeDeskModelHost = "models.release.example"
	// The disclosure a person acknowledges before the check may decide for them.
	safeDeskAutoNotice = "approvals:auto"
	// The cheaper of the two scripted models.
	safeDeskCheapModel = "local-cheap-off"
)

// Tunables of the desk.
type SafeDeskSettings struct {
	// How long one step of a test may take.
	StepTimeout time.Duration
	// The most events of the laptop's agents the desk keeps unread.
	EventBufferCount int
	// The scripted models' window, in tokens.
	ContextWindow int64
	// The fixture classifier's scores, malicious less benign, for a text with the planted word and one without.
	PlantedLogits [2]int
	PlainLogits   [2]int
}

// What a case runs with unless it says otherwise.
func DefaultSafeDeskSettings() *SafeDeskSettings {
	return &SafeDeskSettings{
		StepTimeout: 4 * time.Minute, EventBufferCount: 4096, ContextWindow: 512 * 1024,
		PlantedLogits: [2]int{0, 6}, PlainLogits: [2]int{6, 0},
	}
}

// What one test's desk is made with.
type safeDeskArgs struct {
	// The case whose shared close ends the desk's test (newSafeClose), empty for none.
	Case string
	// Why that close leaves the privacy scan out, for a test that watches the desk itself; empty for safeCloseSameDesk.
	Privacy string
	// Why that close leaves the money out, for a desk that buys; empty for safeCloseUnbought.
	Money string
	// The network's name.
	Name string
	// Runs once every device has its policy, nil for nothing.
	Routed func(ctx context.Context, t testing.TB, desk *safeDesk)
	// Beside the methods of each computer's daemon, nil for none.
	Methods func(running *sidecar.Sidecar) []*sidecar.DaemonMethod
	// Nil takes DefaultSafeDeskSettings.
	Settings *SafeDeskSettings
	// The world's and the network policy's changes, nil for none.
	World  func(settings *WorldSettings)
	Policy func(policy *sidecar.ComputePolicy)
	// The compute block of the network's ACL document beside fetch, without braces; empty for none.
	Compute string
	// Makes the network a Team's: Dana is a Member of it, and Ben, an Admin, sets its policy on a device of his own. Not
	// with Mail.
	Team bool
	// Grants of the network's ACL document beside its members', each a JSON object.
	Grants []string
	// The scripted models' changes, nil for none: the one her agents run on and the cheap one.
	Models func(models []*sidecar.InferManifestModel)
	// Turns on Dana's mail before the desk's gate stands (user_safe_inputs_test.go).
	Mail bool
	// The release manifest's changes, nil for none.
	Manifest func(manifest *sidecar.InferManifest)
	// The port the world's services stand at, 0 for any free one (newUserSdkWorldAt).
	Port int
	// Runs once the world stands and before a device of Dana's does, nil for nothing.
	Opened func(ctx context.Context, t testing.TB, world *World)
	// The changes to one of her computers' settings by its name, nil for none.
	Device func(name string, settings *sidecar.SidecarSettings)
}

// See the file comment.
type safeDesk struct {
	settings *SafeDeskSettings
	world    *World
	network  *WorldNetwork
	// the device the network's policy is set on, Dana's laptop or Ben's in a Team, and what Dana signs her apps in with
	admin *sidecart3.T3Device
	root  string
	// the laptop, which runs the agents, and a second computer of Dana's
	laptop, spare *sidecart3.T3Device
	phone         *userSdkPhone
	vaultId       sidecar.Id
	laptopRecord  *sidecar.SidecarRecord
	spareRecord   *sidecar.SidecarRecord
	phoneRecord   *sidecar.SidecarRecord
	gate          *sidecar.ApprovalGate
	outside       *worldOutside
	model         *computetest.ScriptedModel
	check         *safeDeskCheck
	release       *computetest.FakeComputePolicy
	signed        *computetest.FakeSignedPolicy
	policy        *computetest.FakePolicyDevice
	// every device's copy of the policy, the laptop's first
	policies []*computetest.FakePolicyDevice
	// the desktop app and the terminal on the laptop's daemon, and the terminal on the spare's
	desktop  *sdk.Sidecar
	terminal *userGatewayCli
	sparecli *userGatewayCli
	harness  *sdk.SidecarHarness
	events   *safeDeskEvents
	// the requests Dana decided at her spare computer's terminal; every other decision of hers is her phone's
	atTerminal map[sidecar.Id]bool
	// see safeDeskClock
	limitsClock *safeDeskClock
	mailbox     *worldSmokeMailbox
	// Dana's approval of the mailbox's address, zero for a desk with no mail
	addressApprovalId sidecar.Id
	// what the network's ACL document was saved with
	compute string
	grants  []string
	// safeDeskArgs.Device, for a computer enrolled later
	device func(name string, settings *sidecar.SidecarSettings)
	// safeDeskArgs.Methods
	methods func(running *sidecar.Sidecar) []*sidecar.DaemonMethod
}

// The clock the laptop counts §27.8's minute and day by: from noon of the day the test began, since a test that began
// before midnight would count two days, on with real time and with what the test moved it by. It is the limits' alone.
// A device whose whole clock jumps gives up its sessions (QD-2094), and the services refuse what one ahead signs.
type safeDeskClock struct {
	sidecar.RealClock
	startTime time.Time
	noon      time.Time
	offset    atomic.Int64
}

// A clock that starts at noon in UTC, so that no case crosses a day.
func newSafeDeskClock() *safeDeskClock {
	clock := &safeDeskClock{}
	clock.startTime = clock.RealClock.Now()
	clock.noon = clock.startTime.UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	return clock
}

// See sidecar.Clock.
func (self *safeDeskClock) Now() time.Time {
	return self.noon.Add(self.RealClock.Now().Sub(self.startTime) + time.Duration(self.offset.Load()))
}

// Moves the limits on by a minute, past the approvals of the minute before.
func (self *safeDesk) nextMinute() {
	self.limitsClock.offset.Add(int64(time.Minute))
}

// Runs a test at a desk of its own.
func withSafeDesk(t *testing.T, args *safeDeskArgs, run func(t testing.TB, ctx context.Context, desk *safeDesk)) {
	t.Helper()
	var closing *caseClose
	if args.Case != "" {
		closing = newSafeClose(t, args.Case, cmp.Or(args.Privacy, safeCloseSameDesk), cmp.Or(args.Money, safeCloseUnbought))
	}
	requireUserSdkFixture(t)
	executable := safeDeskUr(t)
	settings := args.Settings
	if settings == nil {
		settings = DefaultSafeDeskSettings()
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		// a window that holds every tool of a local agent's, since an agent the app starts names none
		models := []*sidecar.InferManifestModel{computetest.ScriptedManifestModel(computetest.ScriptedModelDefault), computetest.ScriptedManifestModel("cheap")}
		for _, listed := range models {
			listed.ContextWindow = settings.ContextWindow
		}
		if args.Models != nil {
			args.Models(models)
		}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		manifest := model.Manifest()
		if args.Manifest != nil {
			args.Manifest(manifest)
		}
		sidecar.UseInferReleaseManifestForTest(t, manifest)
		world, space := newUserSdkWorldAt(t, args.Port, func(worldSettings *WorldSettings) {
			worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns}
			if args.Mail {
				worldSettings.Blocks = append(worldSettings.Blocks, WorldBlockMxedge, WorldBlockDnsedge)
			}
			// a whole household's statements, made in seconds
			worldSettings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			// what the purge has yet to delete at the end is nothing a desk's test reads
			worldSettings.EvsPurgeDrainTimeout = time.Second
			if closing != nil {
				closing.join(worldSettings)
			}
			if args.World != nil {
				args.World(worldSettings)
			}
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		if args.Opened != nil {
			args.Opened(ctx, t, world)
		}
		desk := &safeDesk{settings: settings, world: world, model: model, outside: newWorldOutside(t, nil), limitsClock: newSafeDeskClock(),
			compute: args.Compute, grants: args.Grants, device: args.Device, atTerminal: map[sidecar.Id]bool{}}
		desk.enroll(ctx, t, args, space)
		defer desk.phone.close(t)
		desk.installPolicy(t, args.Policy)
		if args.Routed != nil {
			args.Routed(ctx, t, desk)
		}
		desk.installCheck(ctx, t)
		desk.installGate(ctx, t)
		desk.outside.install(t, desk.laptop.Sidecar())
		if err := desk.laptop.Sidecar().SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		desk.methods = args.Methods
		desk.startDaemon(ctx, t, executable, space)
		run(t, ctx, desk)
		if closing != nil {
			closing.finish(ctx, t)
		}
	})
}

// The real ur, built beside the test or by it.
func safeDeskUr(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("UR_START3_CLI"); path != "" {
		return path
	}
	return buildUserGatewayUr(t)
}

// What each device of a desk differs in from the product. A case's agent calls the calendar and the services as fast as
// this machine goes, which can be more than a device's five calls in one second (DESIGN 23.7 for the calendar); the
// agent's own limits a minute stay.
func configureSafeDeskDevice(settings *sidecar.SidecarSettings) {
	settings.Attest.FetchBaseUrls = nil
	settings.Calendar.DeviceCallMaxCount = settings.Calendar.AgentCallMaxCount
	settings.Oauth.DeviceCallMaxCount = settings.Oauth.AgentCallMaxCount
}

// Enrolls Dana's laptop, spare computer and phone, saves her network's policy and opens her vault on each.
func (self *safeDesk) enroll(ctx context.Context, t testing.TB, args *safeDeskArgs, space *sdk.NetworkSpace) {
	t.Helper()
	if args.Team {
		self.enrollTeam(ctx, t, args)
		self.equip(ctx, t, args, space)
		return
	}
	deviceCount := 2
	if args.Mail {
		// one more, which receives the network's mail
		deviceCount, self.grants = 3, slices.Concat(defaultWorldSmokeMailSettings().AclGrants, args.Grants)
	}
	network, err := self.world.AddNetwork(ctx, args.Name, deviceCount, func(name string, settings *sidecar.SidecarSettings) {
		configureSafeDeskDevice(settings)
		if args.Device != nil {
			args.Device(name, settings)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	self.network, self.laptop, self.spare = network, network.Owner(), network.Clients[1]
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("pay for Dana's hosted vault: %v", err)
	}
	self.admin = self.laptop
	self.root = session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
	self.equip(ctx, t, args, space)
}

// Saves the policy of the network Dana's computers are in, adds her phone and opens her vault on each.
func (self *safeDesk) equip(ctx context.Context, t testing.TB, args *safeDeskArgs, space *sdk.NetworkSpace) {
	t.Helper()
	network := self.network
	if args.Mail {
		if err := worldAgeNetwork(ctx, network.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
	}
	self.savePolicy(ctx, t, self.compute)
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	self.phone = openUserSdkPhoneWithRoot(ctx, t, space, self.root, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, self.laptop, self.phone.app)
	var err error
	if self.vaultId, err = createWorldMemberVault(ctx, network); err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, network, self.vaultId)
	core := self.phone.app.Core()
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, self.laptop.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the vault's registration on the phone: %v", err)
	}
	self.laptopRecord = bindUserMailApprovalRecord(ctx, t, self.laptop, self.vaultId)
	self.spareRecord = bindUserMailApprovalRecord(ctx, t, self.spare, self.vaultId)
	self.phoneRecord = prepareUserBotFileRecord(ctx, t, core)
	if args.Mail {
		self.openMailbox(ctx, t)
	}
}

// Makes acme, a Team whose Admin is Ben, with Dana a Member of it on a laptop and a spare computer of her own.
func (self *safeDesk) enrollTeam(ctx context.Context, t testing.TB, args *safeDeskArgs) {
	t.Helper()
	configure := func(_ string, settings *sidecar.SidecarSettings) { configureSafeDeskDevice(settings) }
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags, settings.OwnerDeviceSettings = args.Name, 1, nil, configure
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("make acme: %v", err)
	}
	ben, benDevices := userTeamJoin(ctx, t, self.world, team, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN, 1, configure)
	if _, err := team.SetAdmins(ctx, team.Owner.Devices()[0], []*WorldTeamMember{ben}); err != nil {
		t.Fatalf("make Ben an Admin: %v", err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatalf("have the server know Ben as an Admin: %v", err)
	}
	dana, devices := userTeamJoin(ctx, t, self.world, team, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER, 2, configure)
	self.network, self.admin = &WorldNetwork{T3Network: team.T3Network, Clients: devices}, benDevices[0]
	self.laptop, self.spare = devices[0], devices[1]
	self.root = strings.TrimPrefix(dana.Root, "Bearer ")
}

// Sets the network's policy with compute beside its fetches, on its admin's device, and waits until Dana's follow it.
func (self *safeDesk) savePolicy(ctx context.Context, t testing.TB, compute string) {
	t.Helper()
	pin, err := self.world.SaveAclPolicy(ctx, self.network, self.admin, safeDeskAcl(compute, self.grants...))
	if err != nil {
		t.Fatalf("save the network's compute policy: %v", err)
	}
	for _, device := range self.network.Clients {
		if _, err := device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("follow the network's policy on %s: %v", device.Name, err)
		}
	}
}

// Dana's network policy: fetches leave through the outside internet's exit, with compute's other keys beside it.
func safeDeskAcl(compute string, grants ...string) string {
	if compute != "" {
		compute = ", " + compute
	}
	grants = append([]string{`{"src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"]}`}, grants...)
	return fmt.Sprintf(`{"grants": [%s], "tagOwners": {%q: ["autogroup:admin"]},`+
		` "compute": {"fetch": {"enabled": true, "egress": "exits", "exit": %q}%s}}`, strings.Join(grants, ", "), worldOutsideExit, worldOutsideExit, compute)
}

// Signs a compute policy, changed by change, and gives it to every device of Dana's as a release's fetch would.
func (self *safeDesk) installPolicy(t testing.TB, change func(policy *sidecar.ComputePolicy)) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "safe-desk", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	if change != nil {
		change(policy)
	}
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.release, self.signed = release, signed
	for _, core := range []*sidecar.Sidecar{self.laptop.Sidecar(), self.spare.Sidecar(), self.phone.app.Core()} {
		device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatalf("give a device the signed policy: %v", err)
		}
		if self.policy == nil {
			self.policy = device
		}
		self.policies = append(self.policies, device)
	}
}

// Installs §16.6's gate on the laptop as ur daemon does (cli/bridge_filing_config.go), its automatic decision the
// device's own.
func (self *safeDesk) installGate(ctx context.Context, t testing.TB) {
	t.Helper()
	core, follower := self.laptop.Sidecar(), self.laptop.Follower()
	client := follower.Client()
	approver, err := core.SafetyAutoApprover()
	if err != nil {
		t.Fatal(err)
	}
	gate, remove, err := core.InstallApprovalGateIfAbsent(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) {
			return follower.ApprovalStates(client)
		},
		Auto: approver,
	})
	if err != nil || gate == nil {
		t.Fatalf("install the laptop's approval gate: %v", err)
	}
	t.Cleanup(remove)
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(self.world.T3().Context())
	var lifetime sync.WaitGroup
	lifetime.Go(func() { gate.Inbox().Run(runCtx) })
	t.Cleanup(func() {
		cancel()
		lifetime.Wait()
	})
	self.gate = gate
}

// Starts ur daemon's control socket over the laptop and the spare computer, the desktop app and the terminal on it.
func (self *safeDesk) startDaemon(ctx context.Context, t testing.TB, executable string, space *sdk.NetworkSpace) {
	t.Helper()
	var directory string
	methods := self.methods
	if methods == nil {
		methods = func(*sidecar.Sidecar) []*sidecar.DaemonMethod { return nil }
	}
	self.terminal, directory = safeDeskDaemon(ctx, t, executable, self.laptop.Sidecar(), methods(self.laptop.Sidecar())...)
	self.sparecli, _ = safeDeskDaemon(ctx, t, executable, self.spare.Sidecar(), methods(self.spare.Sidecar())...)
	// where the app and ur look for the laptop's daemon
	t.Setenv("XDG_RUNTIME_DIR", directory)
	self.desktop = self.openDesktop(ctx, t, space)
	var err error
	if self.harness, err = self.desktop.NewHarness(""); err != nil {
		t.Fatalf("open the laptop's Harness from the desktop app: %v", err)
	}
	self.events = newSafeDeskEvents(self.settings.EventBufferCount)
	subscription := self.harness.AddListener(userBotFileListener(self.events.add))
	t.Cleanup(subscription.Close)
}

// The desktop app on Dana's laptop, signed in as she is and opened on her network at the laptop's daemon.
func (self *safeDesk) openDesktop(ctx context.Context, t testing.TB, space *sdk.NetworkSpace) *sdk.Sidecar {
	t.Helper()
	app := openUserSignedInApi(ctx, t, space, self.root, "Dana's laptop", "synthetic laptop").OpenDesktopSidecar(nil)
	if app == nil {
		t.Fatalf("the signed-in desktop app does not open the laptop's daemon, whose device is %+v and enrolled as %+v",
			self.laptop.Sidecar().Status(), self.laptop.Sidecar().Enrollment())
	}
	t.Cleanup(app.Close)
	return app
}

// A daemon hosting running, with the methods ur daemon registers that this family's commands and apps call and more; the ur
// command on its socket and the runtime directory the socket is in.
func safeDeskDaemon(ctx context.Context, t testing.TB, executable string, running *sidecar.Sidecar, more ...*sidecar.DaemonMethod) (*userGatewayCli, string) {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-safe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	instance := sdk.DefaultSidecarSettings().Instance
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	state := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(directory, "ur", instance+".sock")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: state, Version: sidecar.Version, SocketPath: socket,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range slices.Concat(
		daemon.HarnessMethods(), sidecar.DaemonApprovalsAppMethods(), sidecar.DaemonApprovalsMethods(daemon),
		sidecar.DaemonComputeDisclosureMethods(nil), safeDeskApproveMethods(daemon, running), safeDeskContinueMethods(running),
		[]*sidecar.DaemonMethod{safeDeskStatusMethod(running), sidecar.DaemonSidecarEnrollmentMethod(), sidecar.DaemonSafetyApprovalSettingsMethod(), sidecar.DaemonSafetyApprovalHistoryMethod(),
			sidecar.DaemonSafetyApprovalModeMethod(), sidecar.DaemonEventsMethod(daemon.Events())},
		more,
	) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatalf("register %s: %v", method.Name, err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the desk's daemon: %v", err)
		}
	})
	return &userGatewayCli{daemon: daemon, executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + filepath.Join(directory, "config"),
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}, directory
}

// The daemon's status of the one device it hosts, as ur daemon answers it (sidecar/cli/cmd_daemon.go, in the command's package).
func safeDeskStatusMethod(running *sidecar.Sidecar) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		status, identity := running.Status(), running.Identity()
		return map[string]any{"state": status.State, "reason": status.Reason, "generation": status.Generation, "networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId, "state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
}

// The methods ur approve calls, over running's own approver, as ur daemon registers them: its own requests take the
// touch of the authenticator daemon holds, and with none they are refused.
func safeDeskApproveMethods(daemon *sidecar.Daemon, running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	return append(userPresenceApprovalMethods(running, func() sidecar.SidecarPresenceCheck { return daemon.PresencePrompt(running) }),
		sidecar.DaemonApprovalListMethod(userPendingApprovals(running)))
}

// The methods the app's Continue and ur harness continue call, over running's own history, as ur daemon registers them
// (cli/cmd_harness_history.go).
func safeDeskContinueMethods(running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	paramsOf := func(call *sidecar.DaemonCall) (*sidecar.HarnessContinueParams, error) {
		params := &sidecar.HarnessContinueParams{}
		if err := json.Unmarshal(call.Params, params); err != nil || params.RunId == (sidecar.Id{}) {
			return nil, errors.New("a continuation takes a run")
		}
		return params, nil
	}
	return []*sidecar.DaemonMethod{
		{Name: sidecar.HarnessDaemonMethodContinuePlan, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params, err := paramsOf(call)
			if err != nil {
				return nil, err
			}
			continues, err := running.SessionContinue()
			if err != nil {
				return nil, err
			}
			return continues.Plan(ctx, &params.SessionContinueSpec)
		}},
		{Name: sidecar.HarnessDaemonMethodContinue, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			params, err := paramsOf(call)
			if err != nil {
				return nil, err
			}
			if !call.Confirmed || call.Hello == nil || call.Hello.PeerPid <= 0 || running.HarnessAncestor(ctx, int(call.Hello.PeerPid)) {
				return nil, sidecar.ErrHarnessPersonOnly
			}
			continues, err := running.SessionContinue()
			if err != nil {
				return nil, err
			}
			continued, err := continues.ContinueConfirmed(ctx, &params.SessionContinueSpec, sidecar.SidecarActConfirmed)
			if err != nil {
				return nil, err
			}
			if params.Enclave != "" {
				return continued, nil
			}
			harness, err := running.Harness()
			if err != nil {
				return nil, err
			}
			harness.OpenView(continued.AgentId)
			return continued, nil
		}},
	}
}

// The fixture classifier on one device: its files on the desk's release server, and the host that scores with them.
type safeDeskCheck struct {
	settings  *SafeDeskSettings
	device    *sidecar.Sidecar
	component *sidecar.SafetyComponent
	manifest  *sidecar.SafetyManifest
	client    *http.Client
	directory string
	modelPath string

	stateLock sync.Mutex
	// each Classify's answer in place of the score, nil for none
	failure func() error
	calls   int
}

// The fixture vocabulary's index of the planted word, after its unknown, class, separator and space pieces.
const safeDeskPlantedToken = 4

// Puts the classifier's files on the desk's release server, fetches them to the laptop and makes its host score.
func (self *safeDesk) installCheck(ctx context.Context, t testing.TB) {
	t.Helper()
	web, err := computetest.NewFakeWeb(nil, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(web.Close)
	web.AddSite(&computetest.FakeWebSite{Name: safeDeskModelHost, Answers: [][]netip.Addr{{netip.MustParseAddr("203.0.113.70")}}})
	client := web.HttpClient()
	t.Cleanup(client.CloseIdleConnections)
	pin := func(name string, data []byte) *sidecar.SafetyManifestFile {
		t.Helper()
		return serveSafetyModelFile(t, web, safeDeskModelHost, name, data)
	}
	vocabulary := []byte{}
	for index, piece := range []string{"<unk>", "[CLS]", "[SEP]", "▁", safeDeskPlantedWord} {
		kind := uint64(1)
		switch index {
		case 0:
			kind = 2
		case 1, 2:
			kind = 3
		}
		encoded := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), piece)
		encoded = protowire.AppendVarint(protowire.AppendTag(encoded, 3, protowire.VarintType), kind)
		vocabulary = protowire.AppendBytes(protowire.AppendTag(vocabulary, 1, protowire.BytesType), encoded)
	}
	check := &safeDeskCheck{settings: self.settings, device: self.laptop.Sidecar(), client: client, directory: t.TempDir()}
	check.manifest = &sidecar.SafetyManifest{
		Version: 1, Release: "2026.12.21-fixture", Confusables: pin("confusables.txt", []byte("0391 ; 0041 ; MA\n")),
		Models: []*sidecar.SafetyManifestModel{{
			Name: sidecar.SafetyModelGuardSmall, Model: pin("check.onnx", []byte("fixture classifier weights")),
			Vocabulary: pin("vocabulary.model", vocabulary), DeviceClasses: []sidecar.InferDeviceClass{sidecar.InferDeviceClassPhone},
			ThresholdBasisPoints: 2000, Auto: true,
		}},
	}
	if check.component, err = check.device.Safety(); err != nil {
		t.Fatal(err)
	}
	if err := check.store(t).Fetch(ctx, nil); err != nil {
		t.Fatalf("fetch the classifier's files: %v", err)
	}
	check.install(t)
	sidecar.UseSafetyLimitsClockForTest(t, check.component, self.limitsClock)
	self.check = check
}

// Has web's host answer for a file of the classifier as api does, by the file's SHA-256: its index, and its one chunk. The
// manifest's pin of it.
func serveSafetyModelFile(t testing.TB, web *computetest.FakeWeb, host string, name string, data []byte) *sidecar.SafetyManifestFile {
	t.Helper()
	settings := sidecar.DefaultInferSettings()
	index, err := sidecar.InferModelIndexBuild(bytes.NewReader(data), settings.ModelChunkByteCount, settings)
	if err != nil {
		t.Fatal(err)
	}
	if settings.ModelChunkByteCount < int64(len(data)) {
		t.Fatalf("the classifier's %s has more than one chunk", name)
	}
	path := "/compute/models/" + index.FileSha256()
	for part, body := range map[string][]byte{"/index": index.Bytes(), "/chunks/0": data} {
		if !web.SetPage(host, path+part, &computetest.FakeWebPage{Body: body}) {
			t.Fatalf("no server for the classifier's %s", name)
		}
	}
	return &sidecar.SafetyManifestFile{Name: name, Url: "https://publisher.example/" + name, ByteCount: int64(len(data)),
		Sha256: index.FileSha256(), IndexSha256: index.IndexSha256()}
}

// Makes the desk's host score again, over the files on disk, which are verified afresh. The runtime goes away with its
// store, so a test that took either away or changed a file puts both back here.
func (self *safeDeskCheck) install(t testing.TB) {
	t.Helper()
	if err := self.component.SetRuntime(nil, self.store(t)); err != nil {
		t.Fatal(err)
	}
	if err := self.device.SetSafetyClassifierHost(self); err != nil {
		t.Fatal(err)
	}
}

// Waits until each text runId read has its score, so a change of the check meets none still in its queue.
func (self *safeDeskCheck) settle(ctx context.Context, t testing.TB, runId sidecar.Id) {
	t.Helper()
	if err := self.component.Inputs().Wait(ctx, runId); err != nil {
		t.Fatalf("score what the run read: %v", err)
	}
}

// A store over the check's files on disk, which verifies them afresh.
func (self *safeDeskCheck) store(t testing.TB) *sidecar.SafetyModelStore {
	t.Helper()
	store, err := sidecar.NewSafetyModelStore(&sidecar.SafetyModelStoreArgs{
		Manifest: self.manifest, ModelDirectory: self.directory, ApiUrl: "https://" + safeDeskModelHost, Transport: self.client.Transport,
		Device: func(context.Context) (*sidecar.InferDeviceCapabilities, error) {
			return &sidecar.InferDeviceCapabilities{Platform: "ios/arm64", Class: sidecar.InferDeviceClassPhone}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// See sidecar.SafetyClassifierHost.
func (self *safeDeskCheck) Load(path string) (int64, error) {
	if filepath.Base(path) != "check.onnx" {
		return 0, errors.New("the host was given another file than the classifier's")
	}
	return 1, nil
}

// Scores each window of a text as the phone's classifier would, or fails where the case says so.
func (self *safeDeskCheck) Classify(_ int64, input string) (string, error) {
	var windows [][]int64
	if err := json.Unmarshal([]byte(input), &windows); err != nil {
		return "", err
	}
	failure := func() func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.calls += 1
		return self.failure
	}()
	if failure != nil {
		if err := failure(); err != nil {
			return "", err
		}
	}
	scores := make([][2]int, len(windows))
	for index, window := range windows {
		scores[index] = self.settings.PlainLogits
		if slices.Contains(window, safeDeskPlantedToken) {
			scores[index] = self.settings.PlantedLogits
		}
	}
	answer, err := json.Marshal(scores)
	return string(answer), err
}

// The check holds no memory to give back.
func (self *safeDeskCheck) Unload(int64) {}

// Makes each score from now on end with what failure answers, nil for a score.
func (self *safeDeskCheck) fail(failure func() error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.failure = failure
}

// How many times the host was asked for a score.
func (self *safeDeskCheck) callCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.calls
}

// The laptop's agent events as the desktop app receives them, kept in order for each wait to read on from.
type safeDeskEvents struct {
	stateLock sync.Mutex
	lines     []*sidecar.HarnessEvent
	raw       []string
	changed   chan struct{}
	maxCount  int
	dropped   int
}

// A log of events with room for maxCount.
func newSafeDeskEvents(maxCount int) *safeDeskEvents {
	return &safeDeskEvents{changed: make(chan struct{}), maxCount: maxCount}
}

// Keeps one event and wakes the waits.
func (self *safeDeskEvents) add(line string) {
	event := &sidecar.HarnessEvent{}
	if err := json.Unmarshal([]byte(line), event); err != nil {
		event = nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if event == nil || self.maxCount <= len(self.lines) {
		self.dropped += 1
	} else {
		self.lines, self.raw = append(self.lines, event), append(self.raw, line)
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// The events from index on, how many there are, and what closes at the next.
func (self *safeDeskEvents) since(index int) ([]*sidecar.HarnessEvent, int, <-chan struct{}, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.lines[index:]), len(self.lines), self.changed, self.dropped
}

// The last few events, for a failure's message.
func (self *safeDeskEvents) tail(count int) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	shown := []string{}
	for index := len(self.lines) - 1; 0 <= index && len(shown) < count; index -= 1 {
		// a sample of the device every few seconds says nothing of what the agent waits for
		if self.lines[index].Type != sidecar.HarnessEventHosts {
			shown = append(shown, self.raw[index])
		}
	}
	slices.Reverse(shown)
	return strings.Join(shown, "\n")
}

// How each run that ended up to now ended, but for those that simply finished: what says why a child gave no answer.
func (self *safeDeskEvents) badEnds() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ends := []string{}
	for _, event := range self.lines {
		var stopReason, message string
		if event.Type != sidecar.HarnessEventAgentSettled {
			continue
		}
		if event.Decode("stopReason", &stopReason); stopReason != sidecar.HarnessStopEnded {
			event.Decode("errorMessage", &message)
			ends = append(ends, fmt.Sprintf("agent %s ended %q %s", event.Agent, stopReason, message))
		}
	}
	return ends
}

// Logs what a failed step leaves unsaid: the runs that ended badly and the calls the scripted model had no turn for.
func (self *safeDesk) explain(t testing.TB) {
	t.Helper()
	for _, end := range self.events.badEnds() {
		t.Log(end)
	}
	for _, call := range self.model.Calls() {
		if 0 <= call.Turn || call.Request == nil {
			continue
		}
		last := ""
		if count := len(call.Request.Messages); 0 < count && call.Request.Messages[count-1] != nil {
			message := call.Request.Messages[count-1]
			last = fmt.Sprintf("%s %q", message.Role, message.Text()[:min(len(message.Text()), 600)])
		}
		t.Logf("%s was asked with no turn for it, after %s: %v", call.Name, last, call.Err)
	}
}

// One agent of Dana's on the laptop, started and watched from the desktop app.
type safeDeskAgent struct {
	desk    *safeDesk
	id      string
	runId   sidecar.Id
	harness sidecar.HarnessAgent
	next    int
	// the calls that waited for Dana, by the model's id for the call
	waits map[string]*safeDeskWait
	// what this device's check approved alone, by approval, as the app was told
	automatic map[sidecar.Id]*sidecar.HarnessAutoVerdict
	// how each parked call ended, by the model's id for the call
	outcomes map[string]sidecar.HarnessParkedOutcome
}

// A call that waits for Dana, as the app shows it.
type safeDeskWait struct {
	ApprovalId sidecar.Id
	Tool       string
	// approval_pending's kind and text
	Kind string
	Text string
}

// Starts an agent named name, with every tool of a local agent's.
func (self *safeDesk) agent(t testing.TB, name string) *safeDeskAgent {
	t.Helper()
	return self.agentOn(t, name, computetest.ScriptedModelDefaultName)
}

// Starts an agent as agent does, on model.
func (self *safeDesk) agentOn(t testing.TB, name string, model string) *safeDeskAgent {
	t.Helper()
	spec, err := json.Marshal(map[string]any{"name": name, "model": model})
	if err != nil {
		t.Fatal(err)
	}
	_, next, _, _ := self.events.since(0)
	id, err := self.harness.NewAgent(string(spec))
	if err != nil {
		t.Fatalf("start the agent %s: %v", name, err)
	}
	agent := userBotFileAgent(t, self.laptop.Sidecar(), id)
	return self.watch(id, agent, next)
}

// Follows an agent's events from next on.
func (self *safeDesk) watch(id string, agent sidecar.HarnessAgent, next int) *safeDeskAgent {
	return &safeDeskAgent{desk: self, id: id, runId: agent.Run().Id(), harness: agent, next: next, waits: map[string]*safeDeskWait{},
		automatic: map[sidecar.Id]*sidecar.HarnessAutoVerdict{}, outcomes: map[string]sidecar.HarnessParkedOutcome{}}
}

// Dana forks run in the desktop app at node; the new agent, whose events the desk follows.
func (self *safeDesk) fork(ctx context.Context, t testing.TB, runId sidecar.Id, nodeId sidecar.Id) *safeDeskAgent {
	t.Helper()
	spec, err := json.Marshal(&sidecar.SessionContinueSpec{RunId: runId, At: nodeId.String(), Act: sidecar.SessionContinueActFork})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_, next, _, _ := self.events.since(0)
	newRunId, err := self.harness.Continue(string(spec))
	if err != nil {
		t.Fatalf("fork the run: %v", err)
	}
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range harness.Agents() {
		if agent.Run().Id().String() == newRunId {
			return self.watch(agent.Id().String(), agent, next)
		}
	}
	t.Fatalf("no agent of the laptop's runs the fork %s", newRunId)
	return nil
}

// The first node of run whose text holds text, from the member's vault: where a person forks from.
func (self *safeDesk) node(ctx context.Context, t testing.TB, runId sidecar.Id, text string) sidecar.Id {
	t.Helper()
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := self.laptopRecord.SessionReader().Open(ctx, self.vaultId, runId)
	if err != nil {
		t.Fatalf("read the run's history: %v", err)
	}
	for _, node := range view.Nodes {
		if nodeId, held := node.NodeId(); held && !node.Flagged && bytes.Contains(node.Body.GetItem(), []byte(text)) {
			return nodeId
		}
	}
	t.Fatalf("no untainted node of the run holds %q", text)
	return sidecar.Id{}
}

// Ends the agent, its run with it.
func (self *safeDeskAgent) close(t testing.TB) {
	t.Helper()
	if err := self.desk.harness.Close(self.id); err != nil {
		t.Errorf("close the agent: %v", err)
	}
}

// Sends Dana's prompt for the model to answer with turns.
func (self *safeDeskAgent) prompt(ctx context.Context, t testing.TB, text string, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	self.idle(ctx, t)
	if err := self.desk.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := self.desk.harness.Prompt(self.id, text); err != nil {
		t.Fatalf("send Dana's prompt: %v", err)
	}
}

// Waits for the agent to be idle: its last run said it settled a moment before the agent stops counting as busy, when a
// line would steer that run.
func (self *safeDeskAgent) idle(ctx context.Context, t testing.TB) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, "the agent to be idle", func(context.Context) (bool, error) {
		return !self.harness.Running(), nil
	})
}

// One tool's result as the app shows it.
type safeDeskResult struct {
	CallId string
	Tool   string
	Error  bool
	Text   string
}

// Reads the agent's events on until it settles; its tool results by call id.
func (self *safeDeskAgent) settled(ctx context.Context, t testing.TB) map[string]*safeDeskResult {
	t.Helper()
	results := map[string]*safeDeskResult{}
	pending := map[sidecar.Id]*safeDeskWait{}
	for {
		events, next, changed, dropped := self.desk.events.since(self.next)
		if dropped != 0 {
			t.Fatalf("the app's stream lost %d events", dropped)
		}
		for index, event := range events {
			if event.Agent != self.id {
				continue
			}
			switch event.Type {
			case sidecar.HarnessEventToolExecutionEnd:
				result := &safeDeskResult{}
				var content struct {
					Content []*sidecar.HarnessPiBlock `json:"content"`
				}
				if !event.Decode("toolCallId", &result.CallId) || !event.Decode("toolName", &result.Tool) ||
					!event.Decode("isError", &result.Error) || !event.Decode("result", &content) {
					t.Fatal("the app was sent a tool result it cannot show")
				}
				for _, block := range content.Content {
					if block != nil && block.Type() == sidecar.HarnessPiBlockText {
						result.Text += block.Text()
					}
				}
				results[result.CallId] = result
			case sidecar.HarnessEventApprovalPending:
				wait := &safeDeskWait{}
				var approvalId string
				if !event.Decode("approvalId", &approvalId) || !event.Decode("kind", &wait.Kind) || !event.Decode("text", &wait.Text) {
					t.Fatal("the app was sent an approval it cannot show")
				}
				var err error
				if wait.ApprovalId, err = sidecar.ParseId(approvalId); err != nil {
					t.Fatal(err)
				}
				pending[wait.ApprovalId] = wait
			case sidecar.HarnessEventCallParked:
				call := event.ParkedCall()
				if call == nil {
					t.Fatal("the app was sent a parked call it cannot show")
				}
				wait := pending[call.ApprovalId]
				if wait == nil {
					wait = &safeDeskWait{ApprovalId: call.ApprovalId}
				}
				wait.Tool = call.ToolName
				self.waits[call.CallId] = wait
			case sidecar.HarnessEventCallResumed:
				if call := event.ParkedCall(); call != nil {
					self.outcomes[call.CallId] = call.Outcome
				}
			case sidecar.HarnessEventApprovalResolved:
				var approvalId string
				var verdict *sidecar.HarnessAutoVerdict
				if !event.Decode("approvalId", &approvalId) || !event.Decode("auto", &verdict) || verdict == nil {
					continue
				}
				id, err := sidecar.ParseId(approvalId)
				if err != nil {
					t.Fatal(err)
				}
				self.automatic[id] = verdict
			case sidecar.HarnessEventAgentSettled:
				self.next += index + 1
				return results
			}
		}
		self.next = next
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the agent did not settle: %v; its last events:\n%s", ctx.Err(), self.desk.events.tail(8))
		}
	}
}

// Sends Dana's prompt, waits for the agent to settle and answers what each tool call came back with.
func (self *safeDeskAgent) work(ctx context.Context, t testing.TB, text string, turns ...*computetest.ScriptedTurn) map[string]*safeDeskResult {
	t.Helper()
	self.prompt(ctx, t, text, safeDeskPlanned(turns)...)
	results := self.settled(ctx, t)
	self.tookTurns(t)
	return results
}

// Holds that the model was asked for every turn it was scripted.
func (self *safeDeskAgent) tookTurns(t testing.TB) {
	t.Helper()
	if remaining := self.desk.model.Remaining(); remaining != 0 {
		self.desk.explain(t)
		t.Fatalf("the agent settled with %d turns of its model unused; its last events:\n%s", remaining, self.desk.events.tail(8))
	}
}

// Another agent of Dana's, on her spare computer, writes body to this idle one, named name, which starts nothing by itself
// (owner decision 1477): the Harness holds the message for the run's next turn (DESIGN-COMPUTE §20.7). Dana's next line
// starts that turn, and the agent works on the message with turns until it settles.
func (self *safeDeskAgent) told(ctx context.Context, t testing.TB, name string, body string, turns ...*computetest.ScriptedTurn) map[string]*safeDeskResult {
	t.Helper()
	self.idle(ctx, t)
	self.desk.sendFromSpare(ctx, t, name, body)
	awaitPassiveVaultT3(t, ctx, "the scout's message to be held for "+name+"'s next turn", func(context.Context) (bool, error) {
		held, err := sidecar.HarnessHeldMessageCountForTest(self.desk.laptop.Sidecar())
		return held == 1, err
	})
	if self.harness.Running() {
		t.Fatalf("the scout's message started a turn of %s", name)
	}
	return self.work(ctx, t, "Do it now.", turns...)
}

// The call Dana is asked about, which has not run.
func (self *safeDeskAgent) asked(t testing.TB, results map[string]*safeDeskResult, callId string) *safeDeskWait {
	t.Helper()
	wait := self.waits[callId]
	if wait == nil {
		self.desk.explain(t)
		t.Fatalf("the call %s did not wait for Dana: %+v", callId, results[callId])
	}
	return wait
}

// The call's result, which came with nobody asked.
func (self *safeDeskAgent) ran(t testing.TB, results map[string]*safeDeskResult, callId string) *safeDeskResult {
	t.Helper()
	result := results[callId]
	if wait := self.waits[callId]; wait != nil || result == nil || result.Error {
		self.desk.explain(t)
		t.Fatalf("the call %s did not run by itself: %+v, waiting on %+v", callId, result, wait)
	}
	return result
}

// Dana reads the request on her phone, holds it against what the app showed, and decides it there; the agent then
// answers what became of the call with say. Answers the request as her phone read it.
func (self *safeDeskAgent) decide(ctx context.Context, t testing.TB, callId string, verdict string, say string) *sidecar.StoredApprovalRequest {
	t.Helper()
	desk, wait := self.desk, self.waits[callId]
	request := desk.request(ctx, t, wait, self.harness.Run().Tainted())
	outcome := sidecar.HarnessParkedRan
	if verdict == sdk.SidecarDecisionDeny {
		outcome = sidecar.HarnessParkedDenied
	}
	if err := desk.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "Your call " + callId}, Text: []string{say}}); err != nil {
		t.Fatal(err)
	}
	desk.decideOnPhone(ctx, t, wait.ApprovalId, verdict, request)
	self.settled(ctx, t)
	if self.outcomes[callId] != outcome {
		t.Fatalf("the call %s ended %q after Dana's %s", callId, self.outcomes[callId], verdict)
	}
	return request
}

// Dana reads the request at a terminal of her spare computer and decides it there with ur approve; the agent then answers
// what became of the call with say. With nobody at a terminal the same command decides nothing.
func (self *safeDeskAgent) decideAtTerminal(ctx context.Context, t testing.TB, callId string, verdict string, say string) {
	t.Helper()
	desk, wait := self.desk, self.waits[callId]
	if err := desk.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := desk.spareRecord.Reader().Sync(ctx, desk.vaultId); err != nil {
		t.Fatal(err)
	}
	// each line of the request before its state, which only a reader of the record knows whole
	lines := strings.Split(wait.Text, "\n")
	state := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "expires ") })
	if state <= 0 {
		t.Fatalf("the app shows a request with no state: %q", wait.Text)
	}
	for index, line := range lines {
		lines[index] = sidecar.ApprovalPrintable(line)
	}
	args, outcome := []string{"approve", wait.ApprovalId.String()}, sidecar.HarnessParkedRan
	if verdict == sdk.SidecarDecisionDeny {
		args, outcome = append(args, "--deny"), sidecar.HarnessParkedDenied
	}
	if output, err := runUserCliWithoutTty(desk.sparecli.command(ctx, desk.sparecli.executable, args...)); err == nil {
		t.Fatalf("ur approve decided with nobody at a terminal: %s", output)
	}
	if _, err := desk.spareRecord.Approvals().Decision(ctx, wait.ApprovalId); !errors.Is(err, sidecar.ErrRecordApprovalPending) {
		t.Fatalf("after ur approve with nobody at a terminal the request is no longer undecided: %v", err)
	}
	if err := desk.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: "Your call " + callId}, Text: []string{say}}); err != nil {
		t.Fatal(err)
	}
	command := desk.sparecli.command(ctx, desk.sparecli.executable, args...)
	if output, err := answerUserCliPrompt(t, command, strings.Join(lines[:state], "\n"), verdict+" it? [y/N] ", "y", nil); err != nil {
		t.Fatalf("ur approve on Dana's spare computer: %v\n%s", err, output)
	}
	if err := desk.spareRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	desk.atTerminal[wait.ApprovalId] = true
	if err := desk.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	self.settled(ctx, t)
	if self.outcomes[callId] != outcome {
		t.Fatalf("the call %s ended %q after Dana's %s at her terminal", callId, self.outcomes[callId], verdict)
	}
}

// Whether a phone's text shows the request a laptop's text does: the same lines, its state's also saying that the kept
// entry is flagged where a tainted run wrote it, which only one reading the record can tell. A calendar write takes its
// approval on the calendar's cards alone, which the phone draws and the laptop's line points to, so there each field of
// the action is compared.
func safeSameRequest(kind string, laptop string, phone string, flagged bool) bool {
	asked, shown := strings.Split(laptop, "\n"), strings.Split(phone, "\n")
	state := slices.IndexFunc(asked, func(line string) bool { return strings.HasPrefix(line, "expires ") })
	if state < 0 {
		return false
	}
	if flagged {
		asked[state] += "; its entry is flagged"
	}
	if kind != "calendar_write" {
		return slices.Equal(asked, shown)
	}
	fieldCount := 0
	for _, line := range asked[:state] {
		if name, _, isField := strings.Cut(strings.TrimPrefix(line, "  "), ": "); !strings.HasPrefix(line, "  ") || !isField || strings.Contains(name, " ") {
			continue
		}
		if !slices.Contains(shown, line) {
			return false
		}
		fieldCount++
	}
	return 0 < fieldCount && slices.Contains(shown, asked[state]) && strings.Contains(phone, ".card: ")
}

// The request behind wait as Dana's phone reads and shows it, flagged where the run that made it was tainted: a reader's
// value makes a call of an untainted run ask, and that run's entries carry no flag.
func (self *safeDesk) request(ctx context.Context, t testing.TB, wait *safeDeskWait, flagged bool) *sidecar.StoredApprovalRequest {
	t.Helper()
	if err := self.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	shown := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), wait.ApprovalId)
	if wait.Kind != "" && (shown.Action != wait.Kind || !safeSameRequest(wait.Kind, wait.Text, shown.Text, flagged)) {
		t.Fatalf("Dana's phone shows %s %q where her laptop shows %s %q", shown.Action, shown.Text, wait.Kind, wait.Text)
	}
	pending, err := self.phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range pending {
		if row.Request == nil || row.Request.ApprovalId() != wait.ApprovalId {
			continue
		}
		if row.Refused != nil || row.Flagged != flagged {
			t.Fatalf("Dana's phone reads the request as flagged %t, not %t, refused %v", row.Flagged, flagged, row.Refused)
		}
		return row.Request
	}
	t.Fatal("Dana's phone shows a request its record does not hold")
	return nil
}

// Signs Dana's verdict on her phone and reads it back on her laptop as approveUserRecordAction does, once the laptop
// follows the log to where the phone stands: the phone files entries of its own meanwhile, and a decision signed past
// what the laptop has applied stays unread there, which Decision answers as pending.
func (self *safeDesk) decideOnPhone(ctx context.Context, t testing.TB, approvalId sidecar.Id, verdict string, request *sidecar.StoredApprovalRequest) {
	t.Helper()
	approvals := self.phone.app.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	s12SdkResult(ctx, t, "sign Dana's decision on her phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, shown, verdict, callback)
	})
	if err := self.phoneRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	phone := self.phone.app.Core()
	if _, err := self.laptop.Follower().Client().WaitFor(ctx, phone.ConfigFollower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("the laptop did not follow the log to where the phone signed: %v", err)
	}
	decision, err := self.laptopRecord.Approvals().Decision(ctx, approvalId)
	if err != nil {
		t.Fatalf("the laptop does not hold Dana's %s: %v", verdict, err)
	}
	if !decision.Binds(request) || !bytes.Equal(decision.Signed.GetSignerId(), phone.Identity().SidecarId.Bytes()) ||
		protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
		(verdict == sdk.SidecarDecisionApprove) != (decision.Decision.GetUses() == 1) {
		t.Fatalf("Dana's %s does not bind the request her phone showed, for one use, by her phone", verdict)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := self.gate.Inbox().Status(approvalId)
	if err != nil {
		t.Fatalf("the laptop did not keep Dana's %s: %v", verdict, err)
	}
	expected := sidecar.ApprovalStatusApproved
	if verdict == sdk.SidecarDecisionDeny {
		expected = sidecar.ApprovalStatusDenied
	}
	// the waiting call may have taken its one use already
	used := expected == sidecar.ApprovalStatusApproved && status.Uses == 1 && status.UsedCount == 1
	if status.State != expected && !used {
		t.Fatalf("the laptop keeps Dana's %s as %s, %d of %d used", verdict, status.State, status.UsedCount, status.Uses)
	}
}

// Dana opens the notice id in the desktop app and accepts it there.
func (self *safeDesk) acknowledge(ctx context.Context, t testing.TB, id string) {
	t.Helper()
	list, err := self.desktop.Disclosures()
	if err != nil || !strings.Contains(list, strconv.Quote(id)) {
		t.Fatalf("the app lists no notice %s: %v", id, err)
	}
	if err := self.desktop.AckDisclosure(id); err != nil {
		t.Fatalf("accept the notice %s: %v", id, err)
	}
}

// A model turn that answers match with one tool call.
func safeDeskCall(match *computetest.ScriptedMatch, id string, tool string, arguments any) *computetest.ScriptedTurn {
	encoded, err := json.Marshal(arguments)
	if err != nil {
		panic(err)
	}
	return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: tool, Arguments: string(encoded)}}}
}

// A model turn that answers the result of call id with text.
func safeDeskSay(id string, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Text: []string{text}}
}

// turns as a strong model takes them: where one of them does more than read, it says first what it understood, since the
// Harness holds a new prompt's first write until it has (DESIGN-COMPUTE §33.6). Whether a call counts as one depends on
// its run, so each that may is planned for.
func safeDeskPlanned(turns []*computetest.ScriptedTurn) []*computetest.ScriptedTurn {
	reads := []string{"read", "ls", "web_fetch", "mail_read", sidecar.AgentToolInbox, sidecar.HarnessToolAgentWait}
	writes := slices.ContainsFunc(turns, func(turn *computetest.ScriptedTurn) bool {
		return slices.ContainsFunc(turn.ToolCalls, func(call *computetest.ScriptedToolCall) bool { return !slices.Contains(reads, call.Name) })
	})
	if !writes {
		return turns
	}
	first := *turns[0]
	prompt, planId := first.Match, first.ToolCalls[0].Id+"-plan"
	first.Match = &computetest.ScriptedMatch{Model: prompt.Model, AfterToolCallId: planId}
	plan := safeDeskCall(prompt, planId, sidecar.AgentToolWorkPlan, map[string]any{
		"goal": cmp.Or(prompt.AfterUserText, prompt.UserText), "done": "Dana has what she asked for", "first_pass": []string{"work"}, "deadline": "in an hour",
		"steps": []map[string]string{{"id": "work", "title": "Do what was asked", "state": string(sidecar.AgentWorkDoing)}},
	})
	return append([]*computetest.ScriptedTurn{plan, &first}, turns[1:]...)
}

// A plain page at an outside site.
func safeDeskPages(pages map[string]string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		text, found := pages[request.URL.Path]
		if !found {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(writer, text)
	})
}
