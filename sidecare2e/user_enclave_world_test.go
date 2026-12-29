//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's own enclaves, as ENC-1 to ENC-3 use them: the desk, phone, broker and rooms of user_import_room_world_test.go,
// with `ur enclave` answered at the desk by the methods ur daemon registers (sidecar/cli/cmd_enclave_*.go, which is a
// main package), and the desk's own egress acts.
//
// Two things stand in for the product's own here: the desk's provision source with its egress host, and the report of
// whether an enclave took untrusted input while offline. The source a release ships (sidecar.EnclaveBrokerProvision) runs
// in compute_enclaves_source_test.go and compute_enclaves_egress_test.go. The broker's enclave authority is a stand-in
// too where a case does not install the deployment's own (installDeployment). A case over this world is no evidence of
// any of them.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The desk's provision source, which also holds its acts on its enclaves' egress.
type userEncSource struct {
	*userImportRoomSource
	egress *sidecar.EnclaveEgress
	// Take the egress acts' lookups off the desk's gate, which reserves no use of an act without one.
	unregister []func()

	stateLock sync.Mutex
	// The network's exits by the names Dana gives them.
	exits map[string]sidecar.Id
	// Whether an enclave's daemon reports untrusted input taken with its internet off.
	tookTainted bool
	// How many mailboxes the network's indexer is quoted for, zero while none is offered.
	mailboxCount int
	// The shape of the indexer's room, empty for the rooms' own.
	indexerShape string
	// The settings of the rooms that count as moved to a measured machine, which name its provider and label.
	measured map[sidecar.Id]*sidecar.EnclaveSettingsFile
}

var _ sidecar.EnclaveEgressHost = (*userEncSource)(nil)

// The source with its own egress acts, filed at the desk's gate as ur daemon files them.
func newUserEncSource(source *userImportRoomSource) (*userEncSource, error) {
	core := source.device.Sidecar()
	follower := core.ConfigFollower()
	if follower == nil {
		return nil, errors.New("the desk follows no config")
	}
	filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{Sidecar: core, Config: follower.Client(), Heads: follower.Heads(), AclLocal: follower.AclLocal})
	if err != nil {
		return nil, err
	}
	store, err := core.EnclaveSettingsStore()
	if err != nil {
		return nil, err
	}
	egress, err := sidecar.NewEnclaveEgress(&sidecar.EnclaveEgressArgs{Gate: core, Filer: filer, Settings: store})
	if err != nil {
		return nil, err
	}
	return &userEncSource{userImportRoomSource: source, egress: egress, exits: map[string]sidecar.Id{},
		measured: map[sidecar.Id]*sidecar.EnclaveSettingsFile{}, unregister: []func(){filer.Register(), egress.Register()}}, nil
}

func (self *userEncSource) DeviceEgress() *sidecar.EnclaveEgress { return self.egress }

// The broker's current view of the incarnation, and the exit a name means.
func (self *userEncSource) ObserveEnclaveEgress(ctx context.Context, target sidecar.EnclaveLifecycleTarget, choice string) (*sidecar.EnclaveEgressObservation, error) {
	view, err := self.view(ctx, target.EnclaveId)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if file := self.measured[target.EnclaveId]; file != nil {
		// the broker started the room elsewhere, and its machine is a stand-in too
		view = proto.CloneOf(view)
		view.Provider, view.Label = file.Provider, file.Label
	}
	return &sidecar.EnclaveEgressObservation{NetworkId: self.networkId(), Target: target, View: view, Choice: choice,
		ExitSidecarId: self.exits[choice], InputKnown: true, TookTainted: self.tookTainted}, nil
}

// See sidecar.EnclaveEgressHost: what the enclave's daemon took while its internet was off. It says nothing of the mode it
// holds.
func (self *userEncSource) AskEnclaveEgress(context.Context, sidecar.EnclaveLifecycleTarget) *sidecar.EnclaveEgressAnswer {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return &sidecar.EnclaveEgressAnswer{InputKnown: true, TookTainted: self.tookTainted}
}

// Counts the enclave as started where file says, or where the broker started it with a nil file.
func (self *userEncSource) countMeasured(enclaveId sidecar.Id, file *sidecar.EnclaveSettingsFile) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.measured[enclaveId] = file
}

// Gives an exit the name that Dana knows it by.
func (self *userEncSource) nameExit(name string, id sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.exits[name] = id
}

// Has the enclave's daemon report whether untrusted input came in while its internet was off.
func (self *userEncSource) reportTainted(took bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.tookTainted = took
}

// Quotes the network's indexer from now on, for this many mailboxes. None ends the offer.
func (self *userEncSource) offerIndexer(mailboxCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.mailboxCount = mailboxCount
}

// As offerIndexer, in a room of another shape than the agents' enclaves have here, at their price.
func (self *userEncSource) offerIndexerIn(shape string, mailboxCount int) {
	self.offerIndexer(mailboxCount)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.indexerShape = shape
}

// See sidecar.EnclaveIndexerQuoteHost: the month and its reserve at the shape's price, which the balance covers.
func (self *userEncSource) QuoteIndexer(ctx context.Context, _ sidecar.Id, reserveMonth bool) (sidecar.EnclaveIndexerQuote, error) {
	self.stateLock.Lock()
	mailboxCount, shape := self.mailboxCount, self.indexerShape
	self.stateLock.Unlock()
	if mailboxCount == 0 {
		return sidecar.EnclaveIndexerQuote{}, sidecar.ErrEnclaveIndexerUnavailable
	}
	if shape == "" {
		shape = self.enclaveSponsor.world.cathedral.Templates[0].ShapeId
	}
	hour := self.enclaveSponsor.world.hourNanoUsd()
	quote := sidecar.EnclaveIndexerQuote{Tier: "team", Provider: sidecar.EnclaveProviderCathedral, Shape: shape,
		MailboxCount: mailboxCount, MonthlyNanoUsd: 730 * uint64(hour), HourNanoUsd: hour, ReserveOptOut: !reserveMonth, ReserveFunded: true, PinnedHost: true,
		Disclosure: enclaveWorldDisclosure}
	if reserveMonth {
		month, err := sidecar.DefaultComputeEnclaveMonthSettings().Quote(hour)
		if err != nil {
			return sidecar.EnclaveIndexerQuote{}, err
		}
		quote.ReserveNanoUsd = uint64(month)
	}
	return quote, ctx.Err()
}

// A world with Dana's enclaves and the sources that provision them.
type userEncWorld struct {
	*userImportRoomWorld
	source *userEncSource
	// Each person's source, by their desk.
	sources map[*sidecar.Sidecar]*userEncSource
	// The cards of the enclave's agents that were answered.
	answered map[string]bool
}

// A room that runs commands, and one disclosure of its provider's that every step can accept.
func newUserEncSettings(name string) *userImportRoomWorldSettings {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Commands = name, true
	settings.Disclosures = []*sidecar.ComputePolicyDisclosure{{Id: par15RoomDisclosure, Version: 1, GraceDays: 14, SinceMs: time.Now().Add(-time.Hour).UnixMilli(),
		Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en", Summary: "Synthetic text of the enclave's provider.",
			Exposed: []string{"What the enclave's provider could see."}, Private: []string{"What the enclave's provider can't see."}}}}}
	return settings
}

// The shared fixture's model with a window that holds every tool of an enclave. An agent of a 32k window that names no
// tools gets the small set, which has no bash (DESIGN-COMPUTE §7.4).
func userEncWideModels() []*sidecar.InferManifestModel {
	model := computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)
	model.ContextWindow = 256 * 1024
	return []*sidecar.InferManifestModel{model}
}

// Runs a case over Dana's enclaves.
func runUserEncWorld(t *testing.T, settings *userImportRoomWorldSettings, run func(ctx context.Context, t testing.TB, world *userEncWorld)) {
	t.Helper()
	sources := map[*sidecar.Sidecar]*userEncSource{}
	settings.Source = func(source *userImportRoomSource) sidecar.EnclaveProvisionSource {
		made, err := newUserEncSource(source)
		if err != nil {
			t.Fatalf("the desk's enclave egress: %v", err)
		}
		sources[source.device.Sidecar()] = made
		for _, unregister := range made.unregister {
			t.Cleanup(unregister)
		}
		if settings.Templates != nil {
			return &userEncTemplateSource{EnclaveEgressHost: made, templateProvider: &templateProvider{EnclaveProvisionSource: made, host: settings.Templates, device: source.device.Sidecar().Identity().SidecarId}}
		}
		return made
	}
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		self := &userEncWorld{userImportRoomWorld: world, source: sources[world.desk.core], sources: sources}
		openUserEncCommands(t, world.desk)
		defer func() {
			if t.Failed() {
				self.tellLogs(t)
			}
		}()
		run(ctx, t, self)
	})
}

// Runs the broker again on the installation its configuration describes, under the policy it reads, and waits until it
// knows Dana's network: a broker that has not read a network yet answers its first request unavailable.
func (self *userEncWorld) installDeployment(ctx context.Context) {
	self.enclaves.verified.Store(self.compute.brokerPolicy())
	self.enclaves.installDeployment()
	self.compute.awaitBroker(ctx)
	self.compute.awaitCaller(ctx, self.desk.device)
}

// The enclave and Dana's desk sync the calendar link her devices keep sealed, as each does by itself every few minutes:
// the enclave asks for its secret and the desk seals it a copy. Returns once the enclave holds it.
func (self *userEncWorld) shareLink(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, repoId sidecar.Id) {
	t.Helper()
	asks, err := guest.DeviceSealKeeper()
	if err != nil {
		t.Fatal(err)
	}
	answers, err := self.desk.core.DeviceSealKeeper()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the calendar's secret to be sealed to the enclave", func(step context.Context) (bool, error) {
		synced, err := asks.SyncRepo(step, repoId)
		if err == nil && len(synced.Held) == 0 {
			_, err = answers.SyncRepo(step, repoId)
		}
		if err != nil && churnLoadTransient(err) == "" {
			return false, err
		}
		return err == nil && 0 < len(synced.Held), nil
	})
}

// Prints what Dana's desk and each enclave's guest logged last of their agents and of the links between them: the
// other end of a link hears only that it was refused.
func (self *userEncWorld) tellLogs(t testing.TB) {
	const kept = 40
	devices := []string{self.desk.device.T3Sidecar.Name}
	for _, room := range self.enclaves.rooms.all() {
		if room.guest != nil {
			devices = append(devices, room.guest.Name)
		}
	}
	for _, device := range devices {
		lines := []string{}
		for _, body := range self.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+device) {
			line := strings.TrimSpace(string(body))
			if strings.Contains(line, "[harness]") || strings.Contains(line, "[ssh]") || strings.Contains(line, "[enclave") ||
				strings.Contains(line, "[search]") {
				lines = append(lines, line)
			}
		}
		t.Logf("the log of %s:\n%s", device, strings.Join(lines[max(0, len(lines)-kept):], "\n"))
	}
}

// In a chaos run, takes the vaults' host down and brings it back on its stores, and counts that fault.
func userEncRestartVaults(t testing.TB, world *World, run *userVariantRun) {
	t.Helper()
	if !run.Chaos {
		return
	}
	if err := world.Restart(WorldBlockEvs); err != nil {
		t.Fatalf("restart the vaults' host: %v", err)
	}
	run.AddFaults(1)
}

// Brings the ledger's clock, which stands, up to the present: a month an enclave reserves starts no later than the
// ledger's now, and the broker asks for it by its own clock.
func (self *userEncWorld) followLedger() {
	self.computeLedgerWorld.clock.AdvanceTo(time.Now().Add(time.Minute))
}

// The params of a method that takes an enclave by its name.
type userEncNamed struct {
	Network string `json:"network"`
	Locale  string `json:"locale"`
	Name    string `json:"name"`
}

// The params of an act on one of an enclave's agents.
type userEncAgentAct struct {
	Agent      sidecar.Id       `json:"agent"`
	Act        sidecar.AgentAct `json:"act"`
	Compromise bool             `json:"compromise"`
	SinceN     uint64           `json:"since_n"`
}

// The params of the list of enclaves.
type userEncListed struct {
	Network string `json:"network"`
	Enclave string `json:"enclave"`
	Live    bool   `json:"live"`
}

// The params of a launch, whose review is there once the person has read it.
type userEncLaunch struct {
	Network string                       `json:"network"`
	Spec    sidecar.EnclaveLaunchSpec    `json:"spec"`
	Review  *sidecar.EnclaveLaunchReview `json:"review"`
}

// The params of stopping or removing an enclave, with the review the person read.
type userEncChange struct {
	Network   string                          `json:"network"`
	EnclaveId sidecar.Id                      `json:"enclave_id"`
	Remove    bool                            `json:"remove"`
	Review    *sidecar.EnclaveLifecycleReview `json:"review"`
}

// The params of one setting: its choice to plan, or the plan to confirm.
type userEncChoice[Review any] struct {
	Network   string     `json:"network"`
	EnclaveId sidecar.Id `json:"enclave_id"`
	Choice    string     `json:"choice"`
	Review    *Review    `json:"review"`
}

// One of ur daemon's settings of an enclave: a plan, and the person's confirmation of exactly that plan.
type userEncSetting[Review any] interface {
	Plan(context.Context, sidecar.Id, string) (*Review, error)
	Confirm(context.Context, Review, sidecar.SidecarActOrigin) error
}

// A setting's two methods, as ur daemon serves them: plan reads, and save takes the person's yes to that same plan.
func userEncSettingMethods[Review any, Setting userEncSetting[Review]](plan string, save string, open func() (Setting, error)) []*sidecar.DaemonMethod {
	return []*sidecar.DaemonMethod{
		userTeeOfferMethod(plan, false, func(ctx context.Context, params *userEncChoice[Review]) (any, error) {
			setting, err := open()
			if err != nil {
				return nil, err
			}
			return setting.Plan(ctx, params.EnclaveId, params.Choice)
		}),
		userTeeOfferMethod(save, true, func(ctx context.Context, params *userEncChoice[Review]) (any, error) {
			setting, err := open()
			if err != nil {
				return nil, err
			}
			if params.Review == nil {
				return nil, sidecar.ErrEnclaveSettingsConflict
			}
			return struct{}{}, setting.Confirm(ctx, *params.Review, sidecar.SidecarActConfirmed)
		}),
	}
}

// The params of releasing held versions, with the list the person read.
type userEncReleased struct {
	EnclaveId sidecar.Id                  `json:"enclave_id"`
	List      *sidecar.HarnessReleaseList `json:"list"`
	Refs      []string                    `json:"refs"`
}

// Answers `ur enclave`, `ur ssh` and `ur admin agents` at a desk.
func openUserEncCommands(t testing.TB, desk *userToolDesk) {
	t.Helper()
	core := desk.core
	methods := []*sidecar.DaemonMethod{
		userTeeOfferMethod("enclave.machines", false, func(ctx context.Context, _ *userEncNamed) (any, error) {
			launcher, err := core.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Machines(ctx)
		}),
		userTeeOfferMethod("admin.agents.plan", false, func(ctx context.Context, params *userEncAgentAct) (any, error) {
			plan, err := core.PlanAgentAct(params.Agent, params.Act, params.Compromise, params.SinceN)
			if err != nil {
				return nil, err
			}
			return map[string]any{"act": plan.Act, "agent_id": plan.AgentId, "tag_ids": plan.TagIds, "revoked": plan.Revoked, "since_n": plan.SinceN}, nil
		}),
		userTeeOfferMethod("admin.agents.act", true, func(ctx context.Context, params *userEncAgentAct) (any, error) {
			_, _, err := core.SignAgentAct(ctx, params.Agent, params.Act, params.Compromise, params.SinceN, sidecar.SidecarActConfirmed, nil)
			return nil, err
		}),
		userTeeOfferMethod("harness.list", false, func(ctx context.Context, params *userEncListed) (any, error) {
			return core.DaemonHarnessSnapshot(ctx, params.Enclave, params.Live)
		}),
		userTeeOfferMethod("enclave.indexer_shape", false, func(ctx context.Context, _ *userEncNamed) (any, error) {
			launcher, err := core.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			shape, err := launcher.IndexerShape(ctx)
			return map[string]string{"indexer_shape": shape}, err
		}),
		userTeeOfferMethod("enclave.launch_plan", false, func(ctx context.Context, params *userEncLaunch) (any, error) {
			launcher, err := core.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Plan(ctx, params.Spec)
		}),
		userTeeOfferMethod("enclave.launch", true, func(ctx context.Context, params *userEncLaunch) (any, error) {
			launcher, err := core.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			if params.Review == nil {
				return nil, sidecar.ErrHarnessPersonOnly
			}
			if err := launcher.Launch(ctx, params.Spec, *params.Review, sidecar.SidecarActConfirmed); err != nil {
				return nil, err
			}
			return map[string]any{"enclave_id": params.Review.EnclaveId}, nil
		}),
		userTeeOfferMethod("enclave.resolve", false, func(ctx context.Context, params *userEncNamed) (any, error) {
			store, err := core.EnclaveSettingsStore()
			if err != nil {
				return nil, err
			}
			id, err := store.ResolveName(ctx, params.Name)
			if err != nil {
				return nil, err
			}
			return map[string]string{"enclave_id": id.String()}, nil
		}),
		userTeeOfferMethod("enclave.list", false, func(ctx context.Context, params *userEncNamed) (any, error) {
			cards, err := core.EnclaveSummaries(ctx, params.Name, params.Locale)
			return map[string]any{"cards": cards}, err
		}),
		userTeeOfferMethod("enclave.change_plan", false, func(ctx context.Context, params *userEncChange) (any, error) {
			lifecycle, err := core.EnclaveLifecycle()
			if err != nil {
				return nil, err
			}
			return lifecycle.ReviewChange(ctx, params.EnclaveId, params.Remove)
		}),
		userTeeOfferMethod("enclave.change", true, func(ctx context.Context, params *userEncChange) (any, error) {
			lifecycle, err := core.EnclaveLifecycle()
			if err != nil {
				return nil, err
			}
			if params.Review == nil || params.Review.Target.EnclaveId != params.EnclaveId || params.Review.Remove != params.Remove {
				return nil, sidecar.ErrEnclaveSettingsConflict
			}
			return struct{}{}, lifecycle.ConfirmChange(ctx, *params.Review, sidecar.SidecarActConfirmed)
		}),
		userTeeOfferMethod("enclave.held", false, func(ctx context.Context, params *userEncReleased) (any, error) {
			release, err := core.HarnessRelease()
			if err != nil {
				return nil, err
			}
			return release.Held(ctx, params.EnclaveId)
		}),
		userTeeOfferMethod("enclave.release", true, func(ctx context.Context, params *userEncReleased) (any, error) {
			release, err := core.HarnessRelease()
			if err != nil {
				return nil, err
			}
			return struct{}{}, release.Release(ctx, params.List, params.Refs, sidecar.SidecarActConfirmed)
		}),
		// no harness of this desk runs in a process of its own, so none of its processes is a run's
		desk.daemon.SshRunMethod(sidecar.DefaultSidecarSettings().Ingest, func(context.Context, *sidecar.Sidecar, int) (*sidecar.Id, error) { return nil, nil }),
	}
	methods = append(methods, safeDeskContinueMethods(core)...)
	// the app at the desk reads Dana's threads through its daemon
	pidOf := func(call *sidecar.DaemonCall) int {
		if call.Hello == nil || call.Hello.PeerPid <= 0 || call.Sidecar == nil {
			return 0
		}
		return int(call.Hello.PeerPid)
	}
	methods = append(methods, sidecar.DaemonAgentsMethods(&sidecar.DaemonAgentsBackends{
		UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			pid := pidOf(call)
			return pid == 0 || call.Sidecar.HarnessAncestor(ctx, pid)
		},
		TaintAncestors: func(ctx context.Context, call *sidecar.DaemonCall) error {
			pid := pidOf(call)
			if pid == 0 {
				return errors.New("the caller's process cannot be read, so no untrusted text is returned")
			}
			return call.Sidecar.TaintAncestorRuns(ctx, pid)
		},
		AncestorRun: func(ctx context.Context, call *sidecar.DaemonCall) (*sidecar.AgentsAncestorRun, error) {
			pid := pidOf(call)
			if pid == 0 {
				return &sidecar.AgentsAncestorRun{Bound: true, Tainted: true}, nil
			}
			return call.Sidecar.AgentsAncestorRun(ctx, pid)
		},
	})...)
	methods = append(methods, userEncSettingMethods("enclave.egress_plan", "enclave.egress", core.EnclaveEgressChoices)...)
	methods = append(methods, userEncSettingMethods("enclave.keeper_plan", "enclave.keeper", core.EnclaveKeeperSettings)...)
	for _, method := range methods {
		// as in ur's own daemon: a release waits for its person's approval
		method.Long = method.Long || method.Name == "enclave.release"
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("answer %s at the desk: %v", method.Name, err)
		}
	}
}

// What a person answers to create an enclave whose provider they read of for the first time.
func userEncDisclosed() userFlAnswer {
	return userFlAnswer{question: "type ", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment}
}

// Creates an enclave from the terminal, answering its questions with the disclosure's first where disclosed is false,
// and decides on the phone. Answers the running room and all the terminal showed.
func (self *userEncWorld) create(ctx context.Context, t testing.TB, name string, disclosed bool, options ...string) (*userImportRoom, string) {
	t.Helper()
	answers := []userFlAnswer{{question: "Request approval for this launch?", reply: "y"}}
	if !disclosed {
		answers = slices.Insert(answers, 0, userEncDisclosed())
	}
	var shown *userFlTerminal
	self.makeOwn(func() {
		shown = self.desk.cli.converse(ctx, answers, slices.Concat([]string{"enclave", "create", name,
			"--shape=" + enclaveWorldShape, "--provider=" + sidecar.EnclaveProviderCathedral}, options)...)
	})
	if shown.err != nil {
		t.Fatalf("create %s: %v\n%s\n%s", name, shown.err, shown.output, self.enclaves.rooms.describe())
	}
	return self.ownRoom(ctx, t, name, self.running(ctx, t, name)), shown.output
}

// The running incarnation the desk's settings hold under a name.
func (self *userEncWorld) running(ctx context.Context, t testing.TB, name string) sidecar.EnclaveLifecycleTarget {
	t.Helper()
	file := self.file(ctx, t, name)
	last := file.Incarnations[len(file.Incarnations)-1]
	if last.SidecarId == nil {
		t.Fatalf("incarnation %d of %s has no device", last.Incarnation, name)
	}
	return self.sponsor.requireRunning(ctx, file.EnclaveId, last.Incarnation)
}

// The desk's settings of the enclave that has this name.
func (self *userEncWorld) file(ctx context.Context, t testing.TB, name string) *sidecar.EnclaveSettingsFile {
	t.Helper()
	store, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.ResolveName(ctx, name)
	if err != nil {
		t.Fatalf("resolve %s: %v", name, err)
	}
	read, err := store.Read(ctx, id)
	if err != nil || read.File == nil || len(read.File.Incarnations) == 0 {
		t.Fatalf("read %s's settings: %+v, %v", name, read, err)
	}
	return read.File
}

// Why a case whose few letters draw on the mail meter alone leaves the money check out of its close.
const userEncLetterMoney = "a few letters of a few hundred bytes are all the case moves; TIER-3 and MAIL-4 hold mail's draw to its ledger"

// Keeps what one of Dana's devices showed as what, for the close. Each of private, by its kind, stands there and is for
// her devices alone.
func userEncShowed(closing *caseClose, device, what, shown string, private map[string]string) {
	capture := closing.currentCapture()
	closing.Screens().Showed(device, what, shown)
	for kind, text := range private {
		closing.Plant(capture, kind, text)
		closing.Screens().Says(device, what, text)
	}
}

// The room of an incarnation that served no agent, under the target it was made for.
func (self *userEncWorld) madeRoom(made *enclaveRoom, target sidecar.EnclaveLifecycleTarget) *userImportRoom {
	room := self.roomOf(made)
	room.stateLock.Lock()
	defer room.stateLock.Unlock()
	room.target = target
	return room
}

// The person's own cards of their enclaves, as their app lists them.
func userEncCards(t testing.TB, app *sdk.Sidecar) map[string]*sidecar.EnclaveSummary {
	t.Helper()
	listed, err := app.Enclaves().List()
	if err != nil {
		t.Fatalf("list the enclaves: %v", err)
	}
	var cards []*sidecar.EnclaveSummary
	if err := json.Unmarshal([]byte(listed), &cards); err != nil {
		t.Fatal(err)
	}
	named := map[string]*sidecar.EnclaveSummary{}
	for _, card := range cards {
		named[card.Name] = card
	}
	return named
}

// Runs a command the desk's gate holds for the phone: the first run files its request, Dana decides on her phone, and
// the same command again is the act. Answers the card she decided on and what the second run showed.
func (self *userEncWorld) approved(ctx context.Context, t testing.TB, action string, verdict string, question string, args ...string) (*sdk.SidecarApprovalItem, *userFlTerminal) {
	t.Helper()
	command := "ur " + strings.Join(args, " ")
	answers := []userFlAnswer{{question: question, reply: "y"}}
	first := self.desk.cli.converse(ctx, answers, args...)
	if first.err == nil {
		t.Fatalf("%s did not wait for the phone\n%s", command, first.output)
	}
	// a refusal files nothing, so no card would ever come
	step, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	card, err := self.awaitCard(step, func(item *sdk.SidecarApprovalItem) bool { return item.Action == action })
	if err != nil {
		t.Fatalf("%s ended with %v and the phone: %v\n%s", command, first.err, err, first.output)
	}
	id, err := sidecar.ParseId(card.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.decideOnPhone(ctx, id, verdict, nil); err != nil {
		t.Fatalf("decide %s on the phone: %v", command, err)
	}
	return card, self.desk.cli.converse(ctx, answers, args...)
}

// Waits until the enclave's state at the broker is one the desk reads as state.
func (self *userEncWorld) awaitShown(ctx context.Context, t testing.TB, name string, state string) *sidecar.EnclaveSummary {
	t.Helper()
	var card *sidecar.EnclaveSummary
	awaitPassiveVaultWithinT3(t, ctx, time.Minute, fmt.Sprintf("%s to be %s on the desk", name, state), func(step context.Context) (bool, error) {
		cards, err := self.desk.core.EnclaveSummaries(step, name, "")
		if err != nil || len(cards) != 1 {
			return false, step.Err()
		}
		card = cards[0]
		return card.State == state, step.Err()
	})
	return card
}

// Has the room take the egress its sponsor chose, as its daemon applies it before it serves and at each change. The
// release's guest daemon applies none alone (sidecar/cli/cmd_enclave_daemon.go), so the other modes' rules are the
// product's, over an edge of this test's.
func (self *userEncWorld) applyEgress(ctx context.Context, t testing.TB, room *userImportRoom, plan *sidecar.EnclaveEgressPlan) *sidecar.EnclaveEgressState {
	t.Helper()
	state, _, err := self.source.egress.Current(ctx, room.at().EnclaveId)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(ctx, state); err != nil {
		t.Fatalf("the enclave applies %s: %v", state.Mode, err)
	}
	return state
}

// The routes and packet filter of an enclave's machine, and its daemon's plan over them.
type userEncEdge struct {
	*par15RoomEdge
	plan *sidecar.EnclaveEgressPlan
}

// Puts the room on its sponsor's egress before it serves a command, as its daemon does.
func (self *userEncWorld) openEdge(ctx context.Context, t testing.TB, room *userImportRoom) *userEncEdge {
	t.Helper()
	edge := &userEncEdge{par15RoomEdge: &par15RoomEdge{}}
	firewall := sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: edge})
	if err := firewall.Install(ctx, &sidecar.EnclaveFirewallPlan{TunInterface: "ur-ur", Mode: sidecar.EnclaveEgressNone}); err != nil {
		t.Fatal(err)
	}
	var err error
	if edge.plan, err = sidecar.NewEnclaveEgressPlan(&sidecar.EnclaveEgressPlanArgs{Tun: edge, Firewall: firewall}); err != nil {
		t.Fatal(err)
	}
	self.applyEgress(ctx, t, room, edge.plan)
	remove, err := room.room.guest.Sidecar().InstallWebFetchEnclaveEgress(edge.plan)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	return edge
}

// Whether the machine's default route is its overlay's, and whether its table lets everything but mail out of the host.
// Every mode refuses port 25, before anything is accepted.
func (self *userEncEdge) passes(t testing.TB) (routed bool, open bool) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	chains, chain := map[string][]string{}, ""
	for _, line := range strings.Split(self.listing, "\n") {
		line = strings.TrimSpace(line)
		if name, found := strings.CutPrefix(line, "chain "); found {
			chain = strings.Fields(name)[0]
			continue
		}
		chains[chain] = append(chains[chain], line)
	}
	for _, name := range []string{"output", "forward"} {
		mail := slices.Index(chains[name], "tcp dport 25 drop")
		if accept := slices.Index(chains[name], "accept"); mail < 0 || 0 <= accept && accept < mail {
			t.Errorf("the enclave's %s chain does not refuse mail first:\n%s", name, self.listing)
		}
	}
	return self.routed, slices.Contains(chains["output"], "accept")
}

// Has the desk and the phone reach the enclave over a relay that carries each link, as the overlay would. A case that
// wants the session bound to evidence first moves the room to a measured machine of the reference provider's: one of
// Cathedral's gives none, and its session rests on the room's host key alone (SCOPE-4).
func (self *userEncWorld) reach(ctx context.Context, t testing.TB, room *userImportRoom, core *sidecar.Sidecar) *userTeeRelay {
	t.Helper()
	relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: core.Identity().SidecarId, enclave: room.room.guest.Sidecar().Identity().SidecarId}
	core.UseEnclaveSshDialForTest(t, relay.dial)
	return relay
}

// Has the enclave hear what other devices write to the repos it follows, as the image's daemon does
// (sidecar/cli/daemon_clients.go).
func (self *userEncWorld) hear(t testing.TB, room *userImportRoom) {
	t.Helper()
	guest := room.room.guest.Sidecar()
	if _, err := guest.AddComponent(sidecar.NewEvsComponent(guest.EvsClient())); err != nil {
		t.Fatalf("have the enclave hear its person's repos: %v", err)
	}
}

// Moves the room to a measured machine and has the person read who runs it.
func (self *userEncWorld) measure(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	self.settings.Measured.measure(ctx, t, self.userImportRoomWorld, room)
	store, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx, room.at().EnclaveId)
	if err != nil || read.File == nil {
		t.Fatalf("read the measured enclave's settings: %+v, %v", read, err)
	}
	self.source.countMeasured(read.File.EnclaveId, read.File)
	self.readsNotice(t, par15RoomDisclosure)
}

// Gives the enclave back to the provider its broker started it at.
func (self *userEncWorld) unmeasure(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	store, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	target := room.at()
	read, err := store.Read(ctx, target.EnclaveId)
	if err != nil || read.File == nil {
		t.Fatalf("read the enclave's settings: %+v, %v", read, err)
	}
	file := *read.File
	file.Provider, file.Label, file.Incarnations = sidecar.EnclaveProviderCathedral, "", slices.Clone(read.File.Incarnations)
	for index, state := range file.Incarnations {
		if state.Incarnation == target.Incarnation {
			restored := *state
			restored.Attestation = nil
			file.Incarnations[index] = &restored
		}
	}
	if _, err := store.Write(ctx, read, &file); err != nil {
		t.Fatal(err)
	}
	self.source.countMeasured(target.EnclaveId, nil)
}

// Decides a call that waits in the enclave on the phone, and answers the turn its agent then takes. what is on the card.
func (self *userEncWorld) decided(ctx context.Context, t testing.TB, phone *userEncPhone, agentId string, action string, what string, verdict string) *userToolTurn {
	t.Helper()
	defer func() {
		if t.Failed() {
			phone.logLast(t, agentId)
		}
	}()
	self.answerCard(ctx, t, self.awaitAsked(ctx, t, action, what), verdict)
	return phone.awaitLongTurn(ctx, t, agentId, userEncAnswerTimeout)
}

// How long a turn that Dana's answer starts may take to end or to ask her again. An enclave's gate hears her answer as the
// approval log hints of it, so no poll of that log is in it.
const userEncAnswerTimeout = userBot5ViewTimeout

// How long Dana's answer on her phone takes at most to reach the enclave whose call waits for it.
const userEncHearTimeout = 5 * time.Second

// As decided, in an enclave that polls no approval log within the case, so that only the log's hint brings Dana's answer:
// fails where it took longer than userEncHearTimeout from her tap to the enclave's own record of it.
func (self *userEncWorld) decidedByHint(ctx context.Context, t testing.TB, room *userImportRoom, phone *userEncPhone, agentId string, action string, what string, verdict string) *userToolTurn {
	t.Helper()
	defer func() {
		if t.Failed() {
			phone.logLast(t, agentId)
		}
	}()
	card := self.awaitAsked(ctx, t, action, what)
	took, heard := self.answerHeard(ctx, t, room, card, verdict, userEncAnswerTimeout)
	if !heard {
		t.Fatalf("the enclave never heard Dana's answer about %s", what)
	}
	t.Logf("the enclave heard Dana's answer about %s after %s", what, took)
	if userEncHearTimeout < took {
		t.Errorf("the enclave heard Dana's answer about %s only after %s", what, took)
	}
	return phone.awaitLongTurn(ctx, t, agentId, userEncAnswerTimeout)
}

// Answers card as Dana on her phone, and says how long the enclave whose call waits took to hear it. heard is false
// where it did not within timeout. Past userEncHearTimeout what hands a hint on is printed, since it logs nothing.
func (self *userEncWorld) answerHeard(ctx context.Context, t testing.TB, room *userImportRoom, card *sdk.SidecarApprovalItem, verdict string, timeout time.Duration) (took time.Duration, heard bool) {
	t.Helper()
	gate, err := room.room.guest.Sidecar().ApprovalGate()
	if err != nil {
		t.Fatalf("the enclave's gate: %v", err)
	}
	asked := sidecar.Id(card.ApprovalId.Bytes())
	heardTimes := make(chan time.Time, 1)
	// another request's news says nothing of this answer
	remove := gate.Inbox().AddUpdateCallback(func(approvalId sidecar.Id) {
		if approvalId != asked {
			return
		}
		select {
		case heardTimes <- time.Now():
		default:
		}
	})
	defer remove()
	answeredTime := time.Now()
	self.answerCard(ctx, t, card, verdict)
	step, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	late, stop := context.WithTimeout(ctx, userEncHearTimeout)
	defer stop()
	select {
	case heardTime := <-heardTimes:
		return heardTime.Sub(answeredTime), true
	case <-late.Done():
		self.tellHints(ctx, t, room)
		tellUserEncStacks(t, "(*evsSubscriber).run(", "(*publisherRun).run(", "(*ApprovalInbox).Run(")
	}
	select {
	case heardTime := <-heardTimes:
		return heardTime.Sub(answeredTime), true
	case <-step.Done():
		return 0, false
	}
}

// The last userEncPublisherSteps steps of a client's publisher, oldest first: its live key written, a read of the hints
// written since, a reset, and an ack its client gave. It logs none of them.
func (self *userEncWorld) publisherSteps(clientId string) []string {
	steps := []string{}
	for _, event := range self.T3().Net().Barriers().Trace() {
		step, isPublisher := strings.CutPrefix(event.Name, "pushservice.publisher.")
		if step, isBefore := strings.CutSuffix(step, ".before"); isPublisher && isBefore && event.Key == clientId {
			steps = append(steps, step)
		}
	}
	return steps[max(0, len(steps)-userEncPublisherSteps):]
}

const userEncPublisherSteps = 40

// Prints how far the hint of Dana's answer came: the vault's topic as the push service last wrote it for the enclave, the
// newest hint in the enclave's stream, and the one its client acknowledged.
func (self *userEncWorld) tellHints(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	redis, clientId := self.T3().Host().Redis, connect.Id(room.room.guest.Sidecar().Identity().ClientId)
	versions, versionsErr := redis.HashGetAll(ctx, pushservice.HintVersionsKey(clientId))
	tail, found, tailErr := pushservice.ReadHintTail(ctx, redis, clientId)
	t.Logf("the enclave's hints: %s is at %d (%v), the newest %+v, %t (%v)", sidecar.PushTopicEvs(self.vaultId),
		pushservice.ParseHintVersions(versions)[sidecar.PushTopicEvs(self.vaultId)], versionsErr, tail, found, tailErr)
	for _, key := range []string{pushservice.HintSeqKey(clientId), pushservice.HintAckKey(clientId), pushservice.HintLiveKey(clientId)} {
		value, held, err := redis.Get(ctx, key)
		t.Logf("the enclave's %s holds %q, %t (%v)", key, value, held, err)
	}
	t.Logf("the enclave's publisher did %q", self.publisherSteps(clientId.String()))
	t.Logf("the enclave's subscriptions: %s", room.room.guest.Sidecar().EvsClient().SubscriptionsForTest())
	phoneId := connect.Id(self.phone.app.Core().Identity().ClientId)
	t.Logf("the phone's did %q", self.publisherSteps(phoneId.String()))
	t.Logf("the phone's subscriptions: %s", self.phone.app.Core().EvsClient().SubscriptionsForTest())
}

// Waits for the phone's card of a call that waits for Dana, and answers each card once. what is on the card.
func (self *userEncWorld) awaitAsked(ctx context.Context, t testing.TB, action string, what string) *sdk.SidecarApprovalItem {
	t.Helper()
	step, cancel := context.WithTimeout(ctx, userEncAnswerTimeout)
	defer cancel()
	card, err := self.awaitCard(step, func(item *sdk.SidecarApprovalItem) bool {
		return item.Action == action && strings.Contains(item.Text, what) && !self.answered[item.ApprovalId.String()]
	})
	if err != nil {
		shown := []string{}
		for _, item := range self.pending(t) {
			shown = append(shown, item.Action+": "+item.Text)
		}
		t.Fatalf("the %s about %s: %v, and these wait: %q", action, what, err, shown)
	}
	if self.answered == nil {
		self.answered = map[string]bool{}
	}
	self.answered[card.ApprovalId.String()] = true
	return card
}

// Revokes an enclave as compromised at Dana's desktop, from the plan it shows her. An enclave is a tagged device, so her
// devices' own list never revokes one (DESIGN's D-CORE-20): the admin's command for agents does, a stopped one's too.
func userEncRevokeCompromised(ctx context.Context, t testing.TB, desk *userToolDesk, device sidecar.Id) {
	t.Helper()
	revoked := desk.cli.converse(ctx, []userFlAnswer{{question: "revoke it?", reply: "y"}}, "admin", "agents", "revoke", device.String(), "--compromise")
	if revoked.err != nil || !strings.Contains(revoked.output, "revoke "+device.String()+": done") || !strings.Contains(revoked.output, "for compromise: what it signed") {
		t.Fatalf("revoke the compromised enclave: %v\n%s", revoked.err, revoked.output)
	}
}

// The newest generation of a repo's keys that a device holds, zero for none.
func userEncGeneration(core *sidecar.Sidecar, repoId sidecar.Id) uint64 {
	newest := uint64(0)
	for core.GkmHeldKey(repoId, newest+1) != nil {
		newest += 1
	}
	return newest
}

// The requests that wait on the person's phone.
func (self *userEncWorld) pending(t testing.TB) []*sdk.SidecarApprovalItem {
	t.Helper()
	waiting, list := []*sdk.SidecarApprovalItem{}, self.phone.app.GetApprovals().GetPending()
	if list == nil {
		return waiting
	}
	for index := range list.Len() {
		waiting = append(waiting, list.Get(index))
	}
	return waiting
}

// An enclave's agents, as Dana's phone manages them.
type userEncPhone struct {
	*userBot5Device
	relay *userTeeRelay
	// What the enclave's agents think.
	model *computetest.ScriptedModel
	core  *sidecar.Sidecar
	// The newest event read of each agent.
	read map[string]uint64
}

// Opens the phone's link to the enclave's Harness, and says what its relay saw where that fails.
func (self *userEncWorld) manage(ctx context.Context, t testing.TB, room *userImportRoom, name string) *userEncPhone {
	t.Helper()
	phone := self.phoneBy(ctx, t, room, name)
	if err := phone.view.Manage(phone.harness); err != nil {
		t.Fatalf("manage %s from the phone: %v, link states %v, relayed %s", phone.harness, err, phone.shown(), phone.relay.told())
	}
	return phone
}

// The phone beside an enclave whose agents it may ask to manage, and the model those agents think with.
func (self *userEncWorld) phoneBy(ctx context.Context, t testing.TB, room *userImportRoom, name string) *userEncPhone {
	t.Helper()
	core, app := room.room.guest.Sidecar(), self.phone.app
	model, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	phone := &userEncPhone{relay: self.reach(ctx, t, room, app.Core()), model: model, core: core, read: map[string]uint64{}}
	phone.userBot5Device = newUserBot5Device(ctx, t, app, sidecar.Id{})
	phone.harness = "enclave:" + name
	return phone
}

// Starts an agent in the enclave and follows it beside those started before.
func (self *userEncPhone) launch(ctx context.Context, t testing.TB, name string) string {
	t.Helper()
	agentId, err := self.view.Launch(self.harness, userBot4Json(t, map[string]any{
		"name": name, "model": userImportRoomModelName, "instructions": "Do what Dana asks of you.",
	}))
	if err != nil {
		t.Fatalf("start %s in %s from the phone: %v, relayed %s", name, self.harness, err, self.relay.told())
	}
	self.read[agentId] = 0
	self.follow(ctx, t)
	return agentId
}

// Follows each agent from the last event the phone has read of it.
func (self *userEncPhone) follow(ctx context.Context, t testing.TB) {
	t.Helper()
	agents := []string{}
	for agent := range self.read {
		agents = append(agents, agent)
	}
	slices.Sort(agents)
	if err := self.view.Watch(self.harness, userBot4Json(t, map[string]any{"agents": agents, "from": self.read})); err != nil {
		t.Fatalf("watch the enclave's agents: %v", err)
	}
	self.awaitState(ctx, t, sidecar.HarnessAttachAttached)
}

// What the enclave's model read in the prompt that holds text.
func (self *userEncPhone) promptOf(text string) string {
	return userEncPromptOf(self.model, text)
}

// What a model read in the message that holds text, empty for none.
func userEncPromptOf(model *computetest.ScriptedModel, text string) string {
	for _, call := range model.Calls() {
		for _, message := range call.Request.Messages {
			if strings.Contains(message.Text(), text) {
				return message.Text()
			}
		}
	}
	return ""
}

// Has an agent take the person's words, and answers the turn they started.
func (self *userEncPhone) ask(ctx context.Context, t testing.TB, agentId string, text string) *userToolTurn {
	t.Helper()
	self.tell(t, agentId, text)
	return self.awaitTurn(ctx, t, agentId)
}

// Has an agent take the person's words, whose turn may wait for the person's answer to a call.
func (self *userEncPhone) tell(t testing.TB, agentId string, text string) {
	t.Helper()
	if err := self.view.Prompt(agentId, text); err != nil {
		t.Fatalf("prompt the enclave's agent from the phone: %v", err)
	}
}

// Logs the last events the phone was sent of an agent, for a step that failed.
func (self *userEncPhone) logLast(t testing.TB, agentId string) {
	t.Helper()
	self.stateLock.Lock()
	events := slices.DeleteFunc(slices.Clone(self.events), func(event *sidecar.HarnessEvent) bool {
		return event.Agent != agentId || event.Type != sidecar.HarnessEventToolExecutionEnd && event.Type != sidecar.HarnessEventMessageEnd &&
			event.Type != sidecar.HarnessEventAgentSettled
	})
	self.stateLock.Unlock()
	for _, event := range events[max(0, len(events)-8):] {
		shown, err := event.Json()
		t.Logf("the phone was sent %s %.700s %v", event.Type, shown, err)
	}
}

// Reads an agent's events from the last its turns read until it settles.
func (self *userEncPhone) awaitTurn(ctx context.Context, t testing.TB, agentId string) *userToolTurn {
	t.Helper()
	return self.awaitLongTurn(ctx, t, agentId, userBot5ViewTimeout)
}

// As awaitTurn, of a turn that works for up to limit.
func (self *userEncPhone) awaitLongTurn(ctx context.Context, t testing.TB, agentId string, limit time.Duration) *userToolTurn {
	t.Helper()
	turn, from := &userToolTurn{calls: map[string]*userToolCall{}}, self.read[agentId]
	var read []*sidecar.HarnessEvent
	awaitPassiveVaultWithinT3(t, ctx, limit, "the turn of the enclave's agent", func(step context.Context) (bool, error) {
		events, broken := func() ([]*sidecar.HarnessEvent, error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return slices.Clone(self.events), self.broken
		}()
		if broken != nil {
			return false, fmt.Errorf("%w; the enclave's model answered with these faults: %q", broken, self.modelFaults())
		}
		read = slices.DeleteFunc(events, func(event *sidecar.HarnessEvent) bool { return event.Agent != agentId || event.Seq <= from })
		return slices.ContainsFunc(read, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled }), step.Err()
	})
	for _, event := range read {
		self.read[agentId] = event.Seq
		switch event.Type {
		case sidecar.HarnessEventToolExecutionEnd:
			var id string
			var shown struct {
				Content []*sidecar.HarnessPiBlock
				Details json.RawMessage
			}
			call := &userToolCall{}
			if !event.Decode("toolCallId", &id) || !event.Decode("toolName", &call.name) || !event.Decode("isError", &call.failed) || !event.Decode("result", &shown) {
				t.Fatal("the phone was sent a tool result it cannot read")
			}
			for _, block := range shown.Content {
				if block != nil && block.Type() == sidecar.HarnessPiBlockText {
					call.text += block.Text()
				}
			}
			call.details = shown.Details
			turn.calls[id], turn.order = call, append(turn.order, id)
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() != "" {
				turn.answer = message.Text()
			}
		case sidecar.HarnessEventAgentSettled:
			event.Decode("stopReason", &turn.stop)
			event.Decode("errorMessage", &turn.detail)
			return turn
		}
	}
	return turn
}

// The enclave's own record of an agent's run.
func (self *userEncPhone) run(t testing.TB, agentId string) *sidecar.HarnessRun {
	t.Helper()
	harness, err := self.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	return userBot4Agent(t, harness, agentId).Run()
}

// Fails unless the enclave's agents asked for every turn of their script and got it.
func (self *userEncPhone) check(t testing.TB) {
	t.Helper()
	if remaining := self.model.Remaining(); remaining != 0 {
		t.Errorf("the enclave's agents never asked for %d turns", remaining)
	}
	for _, fault := range self.modelFaults() {
		t.Error(fault)
	}
}

// Each call the enclave's model refused, with the message it was asked last.
func (self *userEncPhone) modelFaults() []string {
	faults := []string{}
	for index, call := range self.model.Calls() {
		if call.Err != nil {
			asked := ""
			if messages := call.Request.Messages; len(messages) != 0 {
				asked = messages[len(messages)-1].Text()
			}
			faults = append(faults, fmt.Sprintf("model call %d in the enclave: %v, asked %.500q", index+1, call.Err, asked))
		}
	}
	return faults
}

// The reviewer's own turn: work that nothing but its answer shows is judged by a model of its own before it is delivered
// (DESIGN-COMPUTE 49.5), and this one passes the answer to the prompt that began with request.
func userEncReviewed(request string) *computetest.ScriptedTurn {
	return parDeskText(&computetest.ScriptedMatch{UserText: `{"task":{"request":"` + request}, userParReviewPass)
}

// What a bash call of an agent's answered.
type userEncShell struct {
	ExitCode *int   `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// The user ids under which the commands that hold text entered a room's container, in their order. The room runs them
// as the test's own user, so a program there cannot tell.
func userEncUsers(room *userImportRoom, text string) []string {
	users := []string{}
	for _, run := range room.system.started() {
		// the shell reads a command for faults (-n) before it runs one
		if strings.Contains(run.command, text) && !strings.HasPrefix(run.command, "/bin/bash -n ") {
			users = append(users, run.user)
		}
	}
	return users
}

// Prints the goroutines whose stacks hold one of texts, for a wait whose parts log nothing.
func tellUserEncStacks(t testing.TB, texts ...string) {
	t.Helper()
	stacks := make([]byte, 64*1024*1024)
	stacks = stacks[:runtime.Stack(stacks, true)]
	for _, stack := range strings.Split(string(stacks), "\n\n") {
		if slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(stack, text) }) {
			t.Logf("what is waited for stands at:\n%s", stack)
		}
	}
}

// What a bash call of the turn came to. A failed call fails the case.
func readUserEncShell(t testing.TB, turn *userToolTurn, id string) *userEncShell {
	t.Helper()
	call, shell := turn.call(t, id), &userEncShell{}
	if call.failed {
		t.Fatalf("bash %s was answered %s", id, call.text)
	}
	if err := json.Unmarshal(call.details, shell); err != nil {
		t.Fatalf("bash %s answered %s: %v", id, call.details, err)
	}
	return shell
}
