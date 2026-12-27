//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PROG-3's world, the same on hosted and store: Dana's phone, her laptop with its Harness, its desktop app, its menu and
// `ur`, and build1, an enrolled computer of hers that stands here for her enclave. The three reach each other over her
// private links, and their agents run on a clock the case moves. On hosted she also has a tablet, which sleeps.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's devices, as her network names them.
const (
	prog3PhoneName  = "phone"
	prog3LaptopName = "laptop"
	prog3BuildName  = "build1"
	prog3TabletName = "tablet"
)

const (
	prog3ChecklistPath   = "AGENTS.md"
	prog3ChecklistBefore = "# Repos\n"
	prog3ChecklistAfter  = "# Repos\nEvery repo moved. Ask before you change one.\n"
)

// Bounds of the case. Everything the app promises a person keeps the time it ships with, a minute from a plan's change
// to the phone among it. How long a silent device still reads as there is shorter than the 15 minutes it ships with, and
// its agents' statuses are written again as much more often.
type prog3Settings struct {
	CaseTimeout time.Duration
	// How often an open run's status is written again, and how old one reads offline.
	StatusRefresh time.Duration
	OfflineAfter  time.Duration
	// What a status takes to land and be read, past the minute between two writes.
	StatusTravel time.Duration
	// How long a live link may take to show a change.
	LiveTravel time.Duration
	// How long a device's claim on a run lasts, past every move of the clock.
	SessionClaim time.Duration
	// How often a wait asks an app again, and how often one that outlasts StatusRefresh does. In hosted storage each
	// answer reads the program's entries from the servers, and the privacy check keeps every byte of that in memory.
	Poll, LongPoll time.Duration
}

// The values the case runs with.
func defaultProg3Settings() *prog3Settings {
	return &prog3Settings{CaseTimeout: 8 * time.Minute, StatusRefresh: time.Minute, OfflineAfter: 2 * time.Minute,
		StatusTravel: 15 * time.Second, LiveTravel: 5 * time.Second, SessionClaim: 24 * time.Hour,
		Poll: 250 * time.Millisecond, LongPoll: 2 * time.Second}
}

// The longest a change may take to the phone through the status file.
func (self *prog3Settings) statusLimit() time.Duration {
	return sidecar.DefaultSkillSettings().StatusMinInterval + self.StatusTravel
}

// PROG-3's world: a program that moves from the laptop to an enclave of its own, and what each side runs it on.
type prog3World struct {
	*userVariantWorld
	settings *prog3Settings
	run      *userVariantRun
	closing  *caseClose
	random   *rand.Rand
	privacy  *userVariantPrivacy
	clock    *dueClock
	links    *dueHostLinks

	// The laptop's model and build1's.
	model      *computetest.ScriptedModel
	buildModel *computetest.ScriptedModel

	laptop *userSdkPhone
	build  *userSdkPhone
	desk   *userReviewTerminal
	// Hosted alone: the tablet, its app open until Dana puts it away.
	tablet *userSdkPhone
	// The phone's own view of the laptop's agents, over the private link.
	live *dueHostView

	gate   *sidecar.ApprovalGate
	writer *sidecar.SidecarRecord
	reader *sidecar.SidecarRecord
	repoId sidecar.Id
	vault  sidecar.Id
	// The checklist's version before any agent changed it.
	baseline uint64
	// What Dana calls each of her devices that signs.
	names map[sidecar.Id]string
}

// The laptop's own sidecar.
func (self *prog3World) laptopCore() *sidecar.Sidecar { return self.laptop.app.Core() }

// The phone's own sidecar.
func (self *prog3World) phoneCore() *sidecar.Sidecar { return self.Phone.app.Core() }

// The address of a device of Dana's on her private links.
func prog3Where(core *sidecar.Sidecar) string {
	return "device:" + core.Identity().SidecarId.String()
}

// A scripted model with room for every tool.
func newProg3Model(t testing.TB) *computetest.ScriptedModel {
	t.Helper()
	served := computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)
	// room for every tool, those that launch agents and report work among them
	served.ContextWindow = 1024 * 1024
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{served}})
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// Opens the run's variant, plays the case in it and closes it.
func withProg3World(t *testing.T, run *userVariantRun, play func(testing.TB, context.Context, *prog3World)) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := closeTmpl(t, "PROG-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		// the case's free choices come from its seed, so a failed run can be made again
		self := &prog3World{settings: defaultProg3Settings(), run: run, closing: closing, random: rand.New(rand.NewPCG(run.Seed, 3)),
			privacy: newUserVariantPrivacy(t), clock: newDueClock(), links: newDueHostLinks(), model: newProg3Model(t), buildModel: newProg3Model(t)}
		sidecar.UseInferReleaseManifestForTest(t, self.model.Manifest())
		directory := userReviewRuntimeDirectory(t)
		variant := DefaultUserVariantSettings(run.Variant)
		// the laptop is an app of this process, whose agents the case scripts
		variant.Laptop = false
		// the network's wakes are on, as they are for every network that has phones
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			// Dana names her devices one after another here, and a network saves one settings snapshot a minute
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		names := []string{prog3PhoneName, prog3LaptopName, prog3BuildName, prog3TabletName}
		variant.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
			name := names[0]
			names = names[1:]
			return self.openApp(t, device, name)
		}
		self.userVariantWorld = newUserVariantWorld(t, variant)
		ctx, cancel := self.World.StepContext(t.Context(), self.settings.CaseTimeout)
		defer cancel()
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("the last model calls on the laptop:\n%s\non build1:\n%s\nhow the last links ended:\n%s",
					dueModelTrail(self.model), dueModelTrail(self.buildModel), self.links.trail())
			}
		})
		self.openDevices(ctx, t, directory)
		play(t, ctx, self)
		for _, model := range []*computetest.ScriptedModel{self.model, self.buildModel} {
			for _, call := range model.Calls() {
				if call.Turn < 0 {
					t.Errorf("a model was asked what no agent of the case asks:\n%s", dueTail(call.Request))
				}
			}
			if left := model.Remaining(); left != 0 {
				t.Errorf("the agents left %d of their scripted answers unasked", left)
			}
		}
		self.checkServers(ctx, t)
		self.closes(t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// What the shared close (README.md) reads of the case: the checklist's two versions, and Dana's one approval, on her
// laptop and on her phone. A network with a store of its own leaves nothing in the hosted one.
func (self *prog3World) closes(t testing.TB) {
	t.Helper()
	const version = "file version"
	effects := self.closing.Effects()
	effects.Did(version, caseFileVersion(prog3ChecklistPath, self.baseline, tmplLaptop))
	effects.Did(version, caseFileVersion(prog3ChecklistPath, self.baseline+1, tmplLaptop))
	notes := self.phoneCore().EvsClient().Repo(self.repoId)
	effects.Read(version, func(ctx context.Context) ([]string, error) {
		return caseFileVersions(ctx, notes, self.names, prog3ChecklistPath)
	})
	tmplRecord(self.closing, "Dana's vault", self.vault, self.names, progApproval(tmplLaptop), self.writer, self.reader)
	if self.run.Variant == userVariantStore {
		ids := append(slices.Collect(maps.Keys(self.names)), self.Nas.Binding.SidecarId)
		self.closing.keepsItsOwnStore(self.Network, ids, self.repoId, self.vault)
	}
}

// One of Dana's apps, on the case's clock and a machine of its own.
func (self *prog3World) openApp(t testing.TB, device *userSdkPhone, name string) *sdk.Sidecar {
	t.Helper()
	if name == prog3LaptopName || name == prog3BuildName {
		device.settings.HostClass = sdk.SidecarHostClassDesktop
	}
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, device.space, device.keyStore, device.presence, device.settings, func(settings *sidecar.SidecarSettings) {
		if settings.Harness == nil {
			settings.Harness = sidecar.DefaultHarnessSettings()
		}
		settings.Harness.SetClockForTest(self.clock)
		// an awake device renews its claim on a run every half minute, which a move of the clock leaves no time for
		settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = self.settings.SessionClaim, self.settings.SessionClaim
		settings.Harness.SessionClaimRenewAfter = self.settings.SessionClaim / 2
		// what else runs on the test's host is no load of Dana's machines
		newDueHost(defaultDueHostSettings(name)).install(settings)
		// an agent launched on another device is checked against what its parent signed
		settings.AgentSubkeys.SignRecordEntries = true
		if settings.Skill == nil {
			settings.Skill = sidecar.DefaultSkillSettings()
		}
		if settings.Program == nil {
			settings.Program = sidecar.DefaultProgramSettings()
		}
		skill := *settings.Skill
		skill.StatusRefreshInterval, skill.OfflineAfter = self.settings.StatusRefresh, self.settings.OfflineAfter
		settings.Skill = &skill
		program := *settings.Program
		program.StatusStaleAfter = self.settings.OfflineAfter
		settings.Program = &program
	})
	if err != nil {
		t.Fatalf("open the app on Dana's %s: %v", name, err)
	}
	hearCaseApp(t, app)
	return app
}

// Dana's laptop and build1, her vault, her agents' repo and a repo she shares with them, and what each device needs to
// run an agent and to show one.
func (self *prog3World) openDevices(ctx context.Context, t testing.TB, directory string) {
	t.Helper()
	self.laptop, self.build = self.AddPhone(ctx, t), self.AddPhone(ctx, t)
	laptop, build, phone := self.laptopCore(), self.build.app.Core(), self.phoneCore()
	devices := []*sidecar.Sidecar{laptop, build, phone}
	readers := devices
	self.names = map[sidecar.Id]string{phone.Identity().SidecarId: tmplPhone, laptop.Identity().SidecarId: tmplLaptop, build.Identity().SidecarId: prog3BuildName}
	if self.run.Variant == userVariantHosted {
		self.tablet = self.AddPhone(ctx, t)
		readers = append(slices.Clone(devices), self.tablet.app.Core())
		self.names[self.tablet.app.Core().Identity().SidecarId] = prog3TabletName
	}
	self.AllowPhoneApprovals(ctx, t)
	self.NameDevice(ctx, t, laptop.Identity().SidecarId, prog3LaptopName)
	self.NameDevice(ctx, t, build.Identity().SidecarId, prog3BuildName)
	if self.run.Variant == userVariantHosted {
		// every look at a program is answered its entries again, and both scans still read each answer whole
		self.privacy.Capture.HoldChunks()
		self.closing.currentCapture().HoldChunks()
		userFindCaptureEvs(t, self.World, self.privacy.Capture)
	}

	created := userVariantResult(ctx, t, "create the repos' notes", func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetEvs().CreateRepo("general", "repo-notes", false, callback)
	})
	notesId, err := sdk.ParseId(created)
	if err != nil {
		t.Fatal(err)
	}
	memberId := sidecar.Id(self.Network.MemberId())
	self.Grant(ctx, t, notesId, memberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if self.repoId, err = sidecar.IdFromBytes(notesId.Bytes()); err != nil {
		t.Fatal(err)
	}
	self.vault = awaitWorldMemberVault(ctx, t, laptop.ConfigFollower(), memberId)
	agents, err := laptop.AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	me, err := agents.RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("make Dana's agents' repo: %v", err)
	}
	for _, core := range readers {
		if err := core.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatalf("follow Dana's new repos: %v", err)
		}
		for _, repoId := range []sidecar.Id{self.repoId, self.vault, me.AgentsRepoId, me.InboxRepoId} {
			if err := s5Wait(ctx, func() error {
				_, err := core.EvsClient().Repo(repoId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
				return err
			}); err != nil {
				t.Fatalf("wait for the key of repo %s: %v", repoId, err)
			}
		}
	}
	self.baseline = userProgramWrite(ctx, t, laptop.EvsClient().Repo(self.repoId), prog3ChecklistPath, []byte(prog3ChecklistBefore)).PathVersion

	records := []*sidecar.SidecarRecord{}
	for _, core := range devices {
		records = append(records, prepareUserBotFileRecord(ctx, t, core))
		if _, err := core.AgentsClient(); err != nil {
			t.Fatal(err)
		}
		if _, err := core.AgentStatus(); err != nil {
			t.Fatalf("open a device's agents' statuses: %v", err)
		}
	}
	self.writer, self.reader = records[0], records[2]
	for i, model := range []*computetest.ScriptedModel{self.model, self.buildModel} {
		if err := devices[i].SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := devices[i].Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
	}
	self.gate = prog3ApprovalGate(ctx, t, laptop)

	self.links.join(t, laptop)
	self.links.join(t, build)
	self.links.join(t, phone)
	self.live = newDueHostView(t, prog3PhoneName, self.Phone.app)
	self.live.registerKey(t)

	self.desk = newUserReviewTerminal(t, ctx, directory, "prog3", laptop)
	// this case reads the program's surfaces, not the desktop's own view of an agent
	var drained sync.WaitGroup
	drained.Go(func() {
		for {
			select {
			case <-self.desk.events:
			case <-ctx.Done():
				return
			}
		}
	})
	t.Cleanup(drained.Wait)
	self.desk.confirm(t, ctx, "Turn off independent review for unattended runs?", "y", "harness", "reviewer", "none", "--default")
}

// The gate behind the laptop's writes, as `ur daemon` installs it over its verified configuration.
func prog3ApprovalGate(ctx context.Context, t testing.TB, core *sidecar.Sidecar) *sidecar.ApprovalGate {
	t.Helper()
	follower := core.ConfigFollower()
	client := follower.Client()
	gate, remove, err := core.InstallApprovalGate(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) {
			if follower.Client() != client || client.Fork() != nil {
				return nil, sidecar.ErrApprovalNoState
			}
			return sidecar.NewConfigApprovalStates(client.State(), false, follower.AclLocal())
		},
	})
	if err != nil {
		t.Fatalf("install the laptop's approval gate: %v", err)
	}
	inboxCtx, stop := context.WithCancel(t.Context())
	var inbox sync.WaitGroup
	t.Cleanup(func() {
		stop()
		inbox.Wait()
		remove()
	})
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatalf("read what waits at the laptop's approval gate: %v", err)
	}
	inbox.Go(func() { gate.Inbox().Run(inboxCtx) })
	return gate
}

// No service of the network read a goal, a step, an item or a count, in what it stores, queues, logs or was sent. On
// store none was sent the agents' files at all.
func (self *prog3World) checkServers(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.run.Variant == userVariantStore {
		if calls := self.Ingress.Calls("", "evs", ""); len(calls) != 0 {
			t.Errorf("a network whose NAS holds its files made %d calls to the hosted store, the first %+v", len(calls), calls[0])
		}
	}
	self.privacy.Check(ctx, t)
}

// Prompts a new agent of Dana's in her desktop app.
func (self *prog3World) prompt(t testing.TB, name, text string) sidecar.HarnessAgent {
	t.Helper()
	agent := self.desk.open(t, name, computetest.ScriptedModelDefaultName)
	if err := self.desk.view.Prompt(agent.Id().String(), text); err != nil {
		t.Fatalf("prompt %s in the app: %v", name, err)
	}
	return agent
}

// The program that Dana's list shows the agent's run as.
func (self *prog3World) programOf(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) sidecar.Id {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var program sidecar.Id
	if err := s5Wait(ctx, func() error {
		status, err := userParProgramOf(ctx, self.laptopCore(), agent.Run().Id())
		if err == nil {
			program = status.Program
		}
		return err
	}); err != nil {
		t.Fatalf("the program list does not show %s: %v", agent.Name(), err)
	}
	return program
}

// Saves a program of Dana's whose agents work on the laptop.
func (self *prog3World) save(ctx context.Context, t testing.TB, program *sidecar.Program) {
	t.Helper()
	store, err := self.laptopCore().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save %s: %v", program.Name, err)
	}
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// Runs a saved program from the desktop app.
func (self *prog3World) start(t testing.TB, program *sidecar.Program) *sidecar.ProgramRunResult {
	t.Helper()
	raw, err := self.desk.app.Programs().Run(program.Id.String(), "")
	return userReviewJson[sidecar.ProgramRunResult](t, raw, err)
}

// One agent of a saved program. Only one model runs here, and
// Dana turned the independent review off on the card, which IREV-1 to IREV-12 check.
func prog3Agent(name, role, instructions string, tools ...string) sidecar.ProgramAgent {
	return sidecar.ProgramAgent{Role: role, Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal,
		Model: computetest.ScriptedModelDefaultName, Instructions: instructions, Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto"}, SingleAttempt: true}}
}

// Waits until app shows the program as holds asks, within limit.
func (self *prog3World) await(ctx context.Context, t testing.TB, app *sdk.Sidecar, program sidecar.Id, limit time.Duration, what string, holds func(*sidecar.ProgramStatus) bool) *sidecar.ProgramStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	poll := self.settings.Poll
	if self.settings.StatusRefresh < limit {
		poll = self.settings.LongPoll
	}
	status, last := &sidecar.ProgramStatus{}, ""
	if err := s5WaitEvery(ctx, poll, func() error {
		raw, err := app.Programs().Status(program.String())
		if err != nil {
			// the program's definition or its agents' cards have not reached the device
			return err
		}
		last, status = raw, &sidecar.ProgramStatus{}
		if err := json.Unmarshal([]byte(raw), status); err != nil {
			return err
		}
		if !holds(status) {
			return errors.New("the app shows something else")
		}
		return nil
	}); err != nil {
		t.Fatalf("the app did not show %s within %s: %v\n%s", what, limit, err, last)
	}
	return status
}

// The program's page on app.
func prog3Page(t testing.TB, app *sdk.Sidecar, program sidecar.Id) *sidecar.ProgramPage {
	t.Helper()
	raw, err := app.Programs().Show(program.String())
	return userReviewJson[sidecar.ProgramPage](t, raw, err)
}

// Fails unless `ur program ls` shows each of words on the program's line, and `ur program show` in its status. Answers
// the page the second printed.
func (self *prog3World) terminalShows(ctx context.Context, t testing.TB, program sidecar.Id, words ...string) string {
	t.Helper()
	line := ""
	for candidate := range strings.Lines(self.desk.run(t, ctx, "program", "ls")) {
		if strings.Contains(candidate, program.String()) {
			line = candidate
			break
		}
	}
	shown := self.desk.run(t, ctx, "program", "show", program.String())
	_, status, _ := strings.Cut(shown, "\nStatus: ")
	status, _, _ = strings.Cut(status, "\n")
	for _, word := range words {
		if !strings.Contains(line, word) || !strings.Contains(status, word) {
			t.Errorf("ur does not show %q:\nls: %s\nshow: %s", word, line, shown)
		}
	}
	sayUserReview(prog3LaptopName, "ur program ls", line, words...)
	sayUserReview(prog3LaptopName, "ur program show", shown, words...)
	return shown
}

// The program's row in the desktop menu once Dana opens it and it reads as holds asks.
func (self *prog3World) menuShows(ctx context.Context, t testing.TB, program sidecar.Id, what string, holds func(*sdk.NetworkMenuProgram) bool) {
	t.Helper()
	menu := self.Space.GetApi().OpenNetworkMenuViewControllerWithSidecar(self.desk.app)
	defer menu.Close()
	menu.MenuOpened()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		snapshot := menu.GetSnapshot()
		if snapshot.ProgramsState != sdk.NetworkMenuProgramsShown {
			return fmt.Errorf("the menu's programs are %q", snapshot.ProgramsState)
		}
		names := []string{}
		for i := range snapshot.Programs.Len() {
			row := snapshot.Programs.Get(i)
			if row.ProgramId == program.String() {
				if holds(row) {
					sayUserReview(prog3LaptopName, "the desktop menu", row.Name+", "+row.Group, row.Name)
					return nil
				}
				return fmt.Errorf("the menu shows %+v", *row)
			}
			names = append(names, row.Name)
		}
		return fmt.Errorf("the menu shows only %q", names)
	}); err != nil {
		t.Errorf("the desktop menu does not show %s: %v", what, err)
	}
}

// What a tool answered the agent that called it, as its model was shown it.
func prog3Answer(t testing.TB, model *computetest.ScriptedModel, callId string) string {
	t.Helper()
	for _, call := range slices.Backward(model.Calls()) {
		for _, message := range call.Request.Messages {
			if message.Role == sidecar.InferRoleTool && message.ToolCallId == callId {
				return message.Text()
			}
		}
	}
	t.Fatalf("no model was shown an answer to %s", callId)
	return ""
}

// Attaches the phone to an agent on the laptop over Dana's private link, and follows it.
func (self *prog3World) follow(t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	where := prog3Where(self.laptopCore())
	attached, err := self.live.view.Attach(where, agent.Run().Id().String())
	if err != nil || attached != agent.Id().String() {
		t.Fatalf("attach the phone to the laptop's run: %q, %v", attached, err)
	}
	if err := self.live.view.Watch(where, "{}"); err != nil {
		t.Fatalf("follow the laptop from the phone: %v", err)
	}
}

// In a run with an added fault, the phone's link to the laptop breaks once, and Dana opens it again.
func (self *prog3World) breakLink(t testing.TB, agent sidecar.HarnessAgent) {
	t.Helper()
	if !self.run.Chaos {
		return
	}
	laptopId := self.laptopCore().Identity().SidecarId
	dropped := self.links.sleep(laptopId, true)
	self.links.sleep(laptopId, false)
	if dropped == 0 {
		t.Fatal("there was no link to the laptop to break")
	}
	self.run.AddFaults(1)
	self.follow(t, agent)
}

// Puts Dana's tablet away: its app is closed, its push token and its interest in her approvals stay with the network.
func (self *prog3World) sleepTablet(ctx context.Context, t testing.TB) *userLifeWakePhone {
	t.Helper()
	tablet := newUserLifeWakePhone(ctx, t, self.World, self.tablet, sdk.SidecarPushPlatformApns, self.repoId, self.vault)
	tablet.sleep(ctx, t)
	sender := startUserLifeWakeSender(ctx, t, self.World, tablet)
	t.Cleanup(sender.Close)
	return tablet
}

// The approval's notice reaches the tablet as a wake that names a class of news and a version. Nothing in it can be shown
// on a lock screen, and nothing else was ever sent to it.
func (self *prog3World) checkWake(ctx context.Context, t testing.TB, tablet *userLifeWakePhone, approvalId sidecar.Id) {
	t.Helper()
	notice := readUserRecordApprovalNotice(ctx, t, self.laptopCore().EvsClient().Repo(self.vault), approvalId)
	// what the laptop records right after the notice may stand for it
	hintId, version := tablet.awaitTimedHint(ctx, t, self.vault, "the hint of the migration's approval for the tablet",
		userWakeHintTells(notice.RefId, notice.CommitVersion, notice.Time))
	// a wake sent moments before stands for this one too
	settled := tablet.awaitSettlement(ctx, t, hintId, version)
	if !settled.Acked || settled.Result != pushservice.WakeSettledSent && settled.Result != pushservice.WakeSettledCoalesced {
		t.Errorf("the tablet's wake for the approval settled as %+v", settled)
	}
	tablet.awaitSubmission(ctx, t, "the message that wakes the tablet for the approval", 0,
		func(*sidecartest.FakeWakeSubmission) bool { return true })
	for _, wake := range tablet.vendor.Submissions() {
		if want := fmt.Sprintf(`{"aps":{"content-available":1},"t":%q,"v":%d}`, wake.Payload.TopicClass, wake.Payload.Version); string(wake.Body) != want || wake.Token != tablet.token {
			t.Errorf("the tablet's vendor was sent %q, want %q", wake.Body, want)
		}
	}
}
