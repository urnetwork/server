//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk of PAR-1 to PAR-5: one person's enrolled laptop with its daemon, its app over the daemon, the real ur CLI
// and stock Git, an agent on a scripted model, and a second enrolled device that reads what the laptop signed. A case
// may add build1, the person's enclave (user_par_enclave_test.go). The scripted model stands in for the model's maker,
// and nothing of the product is replaced. The feed keeps a run's events as the app got them, so a case asserts on the
// order the person saw.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The bounds of one desk case.
type userParDeskSettings struct {
	// The whole journey, past the world's start.
	CaseTimeout time.Duration
	// One wait on an event the person should see.
	ShownTimeout time.Duration
	// One read of the store while its block is down.
	OutageTimeout time.Duration
	// How long a device's claim on a run holds.
	SessionClaim time.Duration
}

// The values the cases run with.
func defaultUserParDeskSettings() *userParDeskSettings {
	return &userParDeskSettings{
		CaseTimeout:   6 * time.Minute,
		ShownTimeout:  60 * time.Second,
		OutageTimeout: 20 * time.Second,
		SessionClaim:  48 * time.Hour,
	}
}

// One scheduled run of a PAR case: its seed, which also picks the case's free choices, and its one added outage.
type userParStock struct {
	name      string
	variant   string
	seed      uint64
	scheduled bool
	chaos     bool
	cuts      int
	completed bool
}

// Reads the schedule's leg, variant, seed and mode. A run outside the schedule takes seed 0 and adds no outage.
func readUserParStock(t testing.TB, name string) *userParStock {
	t.Helper()
	return readUserParStockOn(t, name, "default")
}

// The same for a case of another variant.
func readUserParStockOn(t testing.TB, name, variant string) *userParStock {
	t.Helper()
	stock := &userParStock{name: name, variant: variant}
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return stock
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != variant || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("the %s schedule requires the %s stack variant, a canonical decimal seed and an explicit chaos mode", name, variant)
	}
	stock.seed, stock.scheduled, stock.chaos = seed, true, chaos == "1"
	return stock
}

// The case's free choices, the same for the same seed.
func (self *userParStock) rand() *rand.Rand {
	return rand.New(rand.NewPCG(self.seed, 0x504152))
}

// Reports the run after the fixture closed.
func (self *userParStock) report(t testing.TB) {
	t.Helper()
	if !self.scheduled || t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	if !self.completed || self.cuts != wantCuts {
		t.Fatalf("%s completed=%t with %d store outages, want %d", self.name, self.completed, self.cuts, wantCuts)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		userCaseOf(self.name), self.variant, strconv.FormatUint(self.seed, 10), self.chaos, self.cuts)
}

// What one case needs of its desk.
type userParDeskArgs struct {
	// The person, whose network carries the name.
	Who    string
	Models []*sidecar.InferManifestModel
	// Adjusts each device's settings, as a test policy would; nil keeps the defaults.
	Device func(settings *sidecar.SidecarSettings)
	// Adjusts the world, such as its clock; nil keeps the defaults.
	World func(settings *WorldSettings)
	// The person's enclave, admitted beside the laptop; nil for a case without one.
	Build *userParContainer
	// Whether the person is a Member of the Team acme (user_par_team_test.go), in place of a network of their own.
	Team bool
	// Whether the laptop's long waits run on the case's calendar, for one that reaches a deadline of hours.
	Calendar bool
	// Whether the world runs the broker, for a case that spends or raises a budget.
	Compute bool
	// Whether the person's machines have room for all the case runs at once, whatever else the test's own host does.
	Roomy bool
	// The variant the case's header names; empty for default.
	Variant string
	// The case's shared close, which the desk joins, feeds and finishes; nil for a case that ends in the desk's checks alone.
	Close *userParDeskClose
}

// What a case at the desk reads itself, each a reason for the shared close to leave that check out.
type userParDeskReads struct {
	Once   string
	Money  string
	Record string
	Screen string
}

// The shared close of a case at the desk (INTEGRATION.md 10.3), with the case's schedule.
type userParDeskClose struct {
	*caseClose
	stock *userParStock
}

// Makes the close, and the schedule's report before it, so that a finding withholds the report. Call it before anything
// else of the case, its enclave's container too: whatever is made later must be gone by the end.
func newUserParDeskClose(t *testing.T, name, variant string, reads *userParDeskReads) *userParDeskClose {
	t.Helper()
	requireUserSdkFixture(t)
	stock := readUserParStockOn(t, name, variant)
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, name, nil)
	closing.leaveOut(reads.Once, sidecartest.CaseCheckOnce)
	closing.leaveOut(reads.Money, sidecartest.CaseCheckMoney)
	closing.leaveOut(reads.Record, sidecartest.CaseCheckRecord)
	closing.leaveOut(reads.Screen, sidecartest.CaseCheckScreen)
	return &userParDeskClose{caseClose: closing, stock: stock}
}

// One computer of the person's: its Sidecar and daemon, and the app and the CLI over that daemon.
type userParMachine struct {
	desk    *userParDesk
	device  *sidecart3.T3Device
	core    *sidecar.Sidecar
	harness *sidecar.Harness
	git     *userStoreGitDevice
	cli     *userGatewayCli
	app     *sdk.Sidecar
	view    *sdk.SidecarHarness
	writer  *sidecar.SidecarRecord
	// The enclave's container, whose root its agents work in; nil on the laptop, whose agents each get a directory.
	container *userParContainer
}

// See the file header. The laptop is the network's owner device.
type userParDesk struct {
	settings   *userParDeskSettings
	stock      *userParStock
	random     *rand.Rand
	world      *World
	space      *sdk.NetworkSpace
	network    *WorldNetwork
	laptop     *userParMachine
	build      *userParMachine
	witness    *sidecart3.T3Device
	team       *userParTeam
	calendar   *userReviewCalendar
	compute    *computeLedgerWorld
	reader     *sidecar.SidecarRecord
	store      *userParStore
	model      *computetest.ScriptedModel
	turnCount  int
	vaultId    sidecar.Id
	stores     *sidecartest.PrivacyCapture
	unreadable *sidecartest.PrivacyCapture
	// the case's shared close, nil without one, and the agents whose runs it has not been given yet
	closing *caseClose
	agents  []*userParAgent
}

// A local model of one maker the desk's agents run on, in the harness the bench measured for it.
func userParDeskModel(name string, strength sidecar.HarnessStrength) *sidecar.InferManifestModel {
	model := computetest.ScriptedManifestModel(name)
	model.Family = "synthetic-" + name
	// room for the profile's whole tool set, so an agent opened from the app has what a person's agent has
	model.ContextWindow = 200 * 1024
	if strength == sidecar.HarnessStrengthWeak {
		model.HarnessStrength, model.Measured, model.MeasuredOn = strength, true, "2026-12-14"
	}
	return model
}

// The name the catalog gives userParDeskModel's model.
func userParDeskModelName(name string) string {
	return "local-" + name + "-off"
}

// Runs one case at a fresh desk, checks its privacy, and reports it.
func withUserParDesk(t *testing.T, name string, args *userParDeskArgs, run func(ctx context.Context, t testing.TB, desk *userParDesk)) {
	t.Helper()
	requireUserSdkFixture(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	var stock *userParStock
	if args.Close != nil {
		stock = args.Close.stock
	} else {
		stock = readUserParStockOn(t, name, cmp.Or(args.Variant, "default"))
		t.Cleanup(func() { stock.report(t) })
	}
	executable := userParExecutable(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: args.Models})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		configure := []func(*WorldSettings){}
		if args.Close != nil {
			configure = append(configure, args.Close.join)
		}
		if args.World != nil {
			configure = append(configure, args.World)
		}
		if args.Compute {
			configure = append(configure, func(settings *WorldSettings) {
				configureComputeLedgerWorld(settings, "")
				// the broker's client trusts the system's roots alone
				t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
			})
		}
		world, space := newUserSdkWorld(t, configure...)
		defer world.Close()
		defer space.Close()
		settings := defaultUserParDeskSettings()
		ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
		defer cancel()
		desk := &userParDesk{settings: settings, stock: stock, random: stock.rand(), world: world, space: space, model: model}
		if args.Close != nil {
			desk.closing = args.Close.caseClose
		}
		if args.Calendar {
			desk.calendar = &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())}
		}
		if args.Compute {
			desk.compute = attachComputeLedgerWorld(t, world)
			if err := world.Start(worldBlockComputeLedger); err != nil {
				t.Fatalf("start the broker: %v", err)
			}
		}
		desk.enroll(ctx, t, args)
		if desk.team != nil {
			defer desk.team.phone.close(t)
		}
		desk.laptop.serve(ctx, t, gitBinary, executable)
		defer desk.laptop.app.Close()
		if desk.build != nil {
			desk.build.serve(ctx, t, gitBinary, executable)
			defer desk.build.app.Close()
		}
		run(ctx, t, desk)
		if remaining := model.Remaining(); remaining != 0 {
			t.Fatalf("the script kept %d turns no request took", remaining)
		}
		desk.checkPrivate(t)
		desk.finishClose(ctx, t)
		stock.completed = true
	})
}

// The real ur, linked where Git finds its remote helper beside it.
func userParExecutable(t *testing.T) string {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		executable = buildUserGatewayUr(t)
	} else {
		if !filepath.IsAbs(executable) {
			t.Fatal("the supplied ur CLI path must be absolute")
		}
		link := filepath.Join(t.TempDir(), "ur")
		if err := os.Symlink(executable, link); err != nil {
			t.Fatal(err)
		}
		executable = link
	}
	if err := os.Symlink(executable, filepath.Join(filepath.Dir(executable), "git-remote-ur")); err != nil {
		t.Fatal(err)
	}
	return executable
}

// Enrolls the person's devices with their vault and records, and puts the case's front before the store.
func (self *userParDesk) enroll(ctx context.Context, t testing.TB, args *userParDeskArgs) {
	t.Helper()
	if args.Team {
		self.enrollTeam(ctx, t, args)
	} else {
		self.enrollOwn(ctx, t, args)
	}
	self.reader = prepareUserBotFileRecord(ctx, t, self.witness.Sidecar())
	self.stores, self.unreadable = self.world.T3().Net().Capture(), sidecartest.NewPrivacyCapture()
	self.store = newUserParStore(self)
	captureUserRecordEvs(t, self.world, self.stores, self.unreadable, self.store.wrap)
}

// Enrolls the laptop, the witness and the enclave where the case has one, on a network of the person's own.
func (self *userParDesk) enrollOwn(ctx context.Context, t testing.TB, args *userParDeskArgs) {
	t.Helper()
	count := 2
	if args.Build != nil {
		count = 3
	}
	network, err := self.world.AddNetwork(ctx, args.Who, count, func(name string, settings *sidecar.SidecarSettings) {
		self.policy(args, settings, name)
		// the laptop is the first by name, then the witness, then the enclave
		if strings.HasSuffix(name, "-2") {
			args.Build.serve(t, settings)
		}
	})
	if err != nil {
		t.Fatalf("enroll %s's devices: %v", args.Who, err)
	}
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("verify %s's network: %v", args.Who, err)
	}
	self.network, self.witness = network, network.Clients[1]
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	self.vaultId = vaultId
	awaitWorldRepoKeys(t, ctx, self.world, network, vaultId)
	self.laptop = newUserParMachine(ctx, t, self, network.Clients[0], nil)
	if args.Build != nil {
		self.build = newUserParMachine(ctx, t, self, network.Clients[2], args.Build)
	}
}

// Has a device's claims on its runs outlast the case. A run whose claim is not renewed in time ends at once (QD-2094), and
// neither a day's jump of the calendar nor an outage, for which the hosted store drains most of a minute, leaves time to.
func (self *userParDeskSettings) holdSessions(settings *sidecar.SidecarSettings) {
	settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = self.SessionClaim, self.SessionClaim
	settings.Harness.SessionClaimRenewAfter = self.SessionClaim / 2
}

// The settings of the person's device of that name. The devices enroll side by side, and the laptop's name is the first.
func (self *userParDesk) policy(args *userParDeskArgs, settings *sidecar.SidecarSettings, name string) {
	settings.UserRoot = userStoreLabelRoot
	self.settings.holdSessions(settings)
	if self.calendar != nil && strings.HasSuffix(name, "-0") {
		// the Harness's own: the servers hold the device's signed writes and tokens to the real one
		settings.Harness.SetClockForTest(self.calendar)
	}
	if args.Roomy {
		newUserParHost(name).install(settings)
	}
	if self.compute != nil {
		self.compute.configureDevice("", settings)
	}
	if args.Device != nil {
		args.Device(settings)
	}
}

// A machine with room for all a case runs at once, so that its calls and jobs wait only for each other.
func newUserParHost(name string) *dueHost {
	const gib = int64(1) << 30
	settings := defaultDueHostSettings(name)
	settings.Physical, settings.Logical = 16, 32
	settings.Memory, settings.Available = 256*gib, 224*gib
	return newDueHost(settings)
}

// A device's record and its Harness on the case's model.
func newUserParMachine(ctx context.Context, t testing.TB, desk *userParDesk, device *sidecart3.T3Device, container *userParContainer) *userParMachine {
	t.Helper()
	machine := &userParMachine{desk: desk, device: device, core: device.Sidecar(), container: container}
	machine.writer = prepareUserBotFileRecord(ctx, t, machine.core)
	if err := machine.core.SetInferLocalEngine(desk.model); err != nil {
		t.Fatal(err)
	}
	harness, err := machine.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	machine.harness = harness
	return machine
}

// Starts the machine's daemon with Git and the Harness, and opens the app and the CLI over it.
func (self *userParMachine) serve(ctx context.Context, t testing.TB, gitBinary, executable string) {
	t.Helper()
	self.serveOver(t, newUserStoreGitDevice(ctx, t, self.device, gitBinary, filepath.Dir(executable)), executable)
}

// serve over git, whose daemon runs already: a device that asks another root for its network's label waits for none.
func (self *userParMachine) serveOver(t testing.TB, git *userStoreGitDevice, executable string) {
	t.Helper()
	self.git = git
	for _, method := range slices.Concat(self.git.daemon.HarnessMethods(), sidecar.ProgramDaemonMethods(self.git.daemon)) {
		if err := self.git.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Dir(self.git.cloneDir)
	self.cli = &userGatewayCli{executable: executable, home: home, instance: "store",
		env: append(slices.Clone(self.git.environment), "HOME="+home, "TERM=dumb")}
	// a sandboxed app finds the daemon's socket in its own directory, under its own name
	if err := os.Symlink(filepath.Join("ur", self.cli.instance+".sock"), filepath.Join(home, sidecar.DaemonAppGroupSocketName(self.cli.instance))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = self.cli.instance, home
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	self.app = app
	if self.view, err = app.NewHarness(`{}`); err != nil {
		t.Fatal(err)
	}
}

// Text with a mark of its own behind it, which the stores and services must never hold in the clear.
func (self *userParDesk) canary(text string) string {
	mark := self.stores.CanaryText(text)
	self.unreadable.Forbid(text, []byte(mark))
	return text + " " + mark
}

// Has checkPrivate look for what the person and the agent say to each other, beside the files' own marks.
func (self *userParDesk) private(texts ...string) {
	for _, capture := range []*sidecartest.PrivacyCapture{self.stores, self.unreadable} {
		if capture == nil {
			continue
		}
		for _, text := range texts {
			capture.Forbid(text, []byte(text))
		}
	}
}

// Nothing the person or the agent wrote left the laptop in the clear.
func (self *userParDesk) checkPrivate(t testing.TB) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(self.world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.stores, self.unreadable} {
		for _, finding := range capture.Scan() {
			t.Errorf("private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 ||
		self.unreadable.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
		t.Fatalf("the privacy capture read %d objects, %d Redis keys and %d rows, errors %v", objects, keys, rows, stores.Errors())
	}
}

// Gives the close what agent's machine showed: its run as the app was told it, and the files it worked on.
func (self *userParDesk) showed(t testing.TB, agent *userParAgent) {
	t.Helper()
	if self.closing == nil {
		return
	}
	device := "laptop"
	if agent.machine.container != nil {
		device = "enclave"
	}
	self.showedRun(t, device, agent)
	self.showedFiles(t, device, agent.Name()+"'s files", agent.workspace)
}

// Gives the close agent's run as the app on device was told it.
func (self *userParDesk) showedRun(t testing.TB, device string, agent *userParAgent) {
	t.Helper()
	if self.closing == nil {
		return
	}
	lines := []string{}
	for _, event := range agent.feed.shown() {
		line, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("read what the app was told of %s: %v", agent.Name(), err)
		}
		lines = append(lines, string(line))
	}
	self.closing.Screens().Showed(device, agent.Name()+"'s run", strings.Join(lines, "\n"))
}

// Gives the close the files under root, but Git's own, as the person opens them on device.
func (self *userParDesk) showedFiles(t testing.TB, device, what, root string) {
	t.Helper()
	var text strings.Builder
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		body, err := os.ReadFile(path)
		text.Write(body)
		return err
	}); err != nil {
		t.Fatalf("read %s: %v", what, err)
	}
	self.closing.Screens().Showed(device, what, text.String())
}

// The case's last step, where it has a shared close: gives it what is still open, and has it judge the world.
func (self *userParDesk) finishClose(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.closing == nil {
		return
	}
	for _, agent := range self.agents {
		self.showed(t, agent)
		agent.closeFeed()
	}
	if self.build != nil {
		self.showedFiles(t, "enclave", "the container's files", self.build.container.root)
	}
	self.closing.finish(ctx, t)
}

// A shared repo of the person's with files at their first version.
func (self *userParDesk) repo(ctx context.Context, t testing.TB, pathTexts map[string]string) sidecar.Id {
	t.Helper()
	repoId, err := self.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, self.network, repoId)
	repo := self.laptop.core.EvsClient().Repo(repoId)
	paths := []string{}
	for path := range pathTexts {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: path, Content: strings.NewReader(pathTexts[path]), Size: int64(len(pathTexts[path])),
		}); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	return repoId
}

// A shared repo of the person's that began with a Git commit of files, pushed from the machine: what a clone of it holds.
func (self *userParMachine) source(ctx context.Context, t testing.TB, pathTexts map[string]string) sidecar.Id {
	t.Helper()
	repoId, err := self.desk.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatalf("make a repo for its first commit: %v", err)
	}
	git := *self.git
	git.cloneDir = filepath.Join(t.TempDir(), "source")
	self.clone(ctx, t, repoId, git.cloneDir)
	git.mount(repoId, "Dana")
	for path, text := range pathTexts {
		file := filepath.Join(git.cloneDir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatalf("write %s in the clone: %v", path, err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatalf("write %s in the clone: %v", path, err)
		}
	}
	git.git("add", "--all")
	git.git("commit", "--quiet", "--message", "Start the files")
	git.git("push", "--quiet", "origin", "HEAD:refs/heads/main")
	return repoId
}

// Commits and pushes what an agent left in a clone, as its person does before closing it: the laptop keeps the folder of
// an agent whose work is nowhere else.
func (self *userParMachine) keep(t testing.TB, clone, person, message string) {
	t.Helper()
	self.git.run("-C", clone, "add", "--all")
	// the store takes a commit from the device that pushes it, which a clone nobody mounted has to be told
	self.git.run("-C", clone, "-c", "user.name="+person, "-c", "user.email="+strings.ToLower(person)+"@people.example",
		"-c", "committer.name=Dana's sidecar", "-c", "committer.email="+self.git.committerEmail, "commit", "--quiet", "--message", message)
	self.git.run("-C", clone, "push", "--quiet", "origin", "HEAD")
}

// One file of a repo as the witness device reads it from the store.
type userParFile struct {
	info *sidecar.EvsFileInfo
	body string
}

// Reads path at its head on the witness, or its absence as a nil info.
func (self *userParDesk) read(ctx context.Context, t testing.TB, repoId sidecar.Id, path string) userParFile {
	t.Helper()
	var body bytes.Buffer
	info, err := self.witness.Sidecar().EvsClient().Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, Provenance: true}, &body)
	if refusal, ok := sidecar.EvsErrorOf(err); ok && refusal.Status == http.StatusNotFound {
		return userParFile{}
	}
	if err != nil || info == nil {
		t.Fatalf("the second device could not read %s: %v", path, err)
	}
	if self.closing != nil {
		self.closing.Screens().Showed("second device", path, body.String())
	}
	return userParFile{info: info, body: body.String()}
}

// The version each of paths stands at, which an agent that read it gives as base_version. A new file takes the repo's own
// next version, so a repo's files start at different ones.
func (self *userParDesk) versions(ctx context.Context, t testing.TB, repoId sidecar.Id, paths ...string) map[string]uint64 {
	t.Helper()
	versions := map[string]uint64{}
	for _, path := range paths {
		file := self.read(ctx, t, repoId, path)
		if file.info == nil {
			t.Fatalf("the repo holds no %s", path)
		}
		versions[path] = file.info.Version
	}
	return versions
}

// The second device reads path at a point the case picked. Under chaos the store then goes down once, and the same signed
// file is there after it is back.
func (self *userParDesk) outage(ctx context.Context, t testing.TB, repoId sidecar.Id, path string) {
	t.Helper()
	if self.stock.cuts != 0 {
		return
	}
	before := self.read(ctx, t, repoId, path)
	if before.info == nil {
		t.Fatalf("the outage needs %s", path)
	}
	if !self.stock.chaos {
		return
	}
	block := self.world.Block(WorldBlockEvs)
	runCount := block.RunCount()
	if err := self.world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	outageCtx, cancel := context.WithTimeout(ctx, self.settings.OutageTimeout)
	var body bytes.Buffer
	_, err := self.witness.Sidecar().EvsClient().Repo(repoId).ReadHead(outageCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	cancel()
	refusal, ok := sidecar.EvsErrorOf(err)
	if !ok || refusal.Status != http.StatusServiceUnavailable || body.Len() != 0 {
		t.Fatalf("a read with the store down returned %d bytes and %v", body.Len(), err)
	}
	if err := self.world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	after := self.read(ctx, t, repoId, path)
	if block.RunCount() != runCount+1 || after.info == nil || after.body != before.body || after.info.PushId != before.info.PushId ||
		after.info.Version != before.info.Version {
		t.Fatalf("%s changed across the store's outage", path)
	}
	self.stock.cuts++
}

// In the outage's place for a case whose files are in no store, or which is about its agents' runs alone: evs's answer to
// one of the next pushes of what those runs write to the vault is lost. The func it returns ends it.
func (self *userParDesk) losePush(t testing.TB) (over func()) {
	t.Helper()
	run := &userVariantRun{Case: self.stock.name, Seed: self.stock.seed, Chaos: self.stock.chaos}
	disturbed := run.Disturb(t, self.world, 0, 1, userLostPush(1+int(self.stock.seed%3), self.vaultId))
	return func() {
		t.Helper()
		disturbed()
		self.stock.cuts += run.faults
	}
}

// One agent the person opened from the app, its workspace and what the app shows of it.
type userParAgent struct {
	sidecar.HarnessAgent
	machine   *userParMachine
	id        string
	model     string
	parent    string
	workspace string
	feed      *userParFeed
	closeFeed func()
}

// Opens an agent from the app over the machine's daemon, with the app's listener on its run.
func (self *userParMachine) open(ctx context.Context, t testing.TB, name, model string) *userParAgent {
	t.Helper()
	return self.openSpec(ctx, t, &sidecar.HarnessAgentSpec{Name: name, Model: model})
}

// The same with the task, or the run's budget, that spec names.
func (self *userParMachine) openSpec(ctx context.Context, t testing.TB, spec *sidecar.HarnessAgentSpec) *userParAgent {
	t.Helper()
	name := spec.Name
	agent := &userParAgent{machine: self, model: spec.Model}
	if self.container == nil {
		agent.parent = t.TempDir()
		self.harness.SetHost(userBotFileWorkspace(agent.parent))
		agent.parent = self.harness.WorkspaceParentForTest()
	}
	if self.container == nil {
		request := map[string]any{"name": name, "model": spec.Model}
		if spec.Task != "" {
			request["task"] = spec.Task
		}
		if spec.Budget != nil {
			request["budget"] = map[string]any{"run": float64(spec.Budget.RunNanoUsd) / 1e9}
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		id, err := self.view.NewAgent(string(encoded))
		if err != nil {
			t.Fatalf("open %s from the app: %v", name, err)
		}
		agent.id, agent.HarnessAgent = id, userBotFileAgent(t, self.core, id)
		agent.workspace = checkUserBotFileWorkspace(t, agent.parent, true)
	} else {
		// an enclave's agents are its own Harness's to start, in the profile no app's request names, and the app then opens
		// the one that runs by its name
		enclave := *spec
		enclave.Profile = sidecar.HarnessProfileEnclave
		opened, err := self.harness.NewAgent(ctx, &enclave)
		if err != nil {
			t.Fatalf("start %s in the enclave: %v", name, err)
		}
		id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name))
		if err != nil || id != opened.Id().String() {
			t.Fatalf("open %s in the enclave's app: %s, %v", name, id, err)
		}
		agent.id, agent.HarnessAgent = id, opened
		agent.workspace = self.container.root
	}
	agent.feed = newUserParFeed(ctx, self.desk.settings, agent.id)
	agent.closeFeed = sync.OnceFunc(self.view.AddListener(agent.feed).Close)
	if self.desk.closing != nil {
		self.desk.agents = append(self.desk.agents, agent)
	}
	return agent
}

// Closes the agent from the app and checks its own workspace went with it.
func (self *userParAgent) finish(t testing.TB) {
	t.Helper()
	desk := self.machine.desk
	desk.showed(t, self)
	desk.agents = slices.DeleteFunc(desk.agents, func(agent *userParAgent) bool { return agent == self })
	if err := self.machine.view.Close(self.id); err != nil {
		t.Fatalf("close %s from the app: %v", self.Name(), err)
	}
	self.closeFeed()
	if self.machine.container == nil {
		checkUserBotFileWorkspace(t, self.parent, false)
	}
}

// Sends the person's prompt from the app once the agent is idle, and answers where in the feed its turn begins. A turn's
// record is still leaving when agent_settled comes, and until it has, the Harness refuses a prompt as a running agent's.
func (self *userParAgent) prompt(t testing.TB, text string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.feed.ctx, self.feed.settings.ShownTimeout)
	defer cancel()
	if err := self.WaitForIdle(ctx); err != nil {
		t.Fatalf("%s's last turn did not end: %v", self.Name(), err)
	}
	from := len(self.feed.shown())
	if err := self.machine.view.Prompt(self.id, text); err != nil {
		t.Fatalf("prompt %s from the app: %v", self.Name(), err)
	}
	return from
}

// Waits until the run's turn, begun at from, settled, and answers every event so far.
func (self *userParAgent) settled(t testing.TB, from int) []*sidecar.HarnessEvent {
	t.Helper()
	return self.settledWithin(t, self.feed.settings.ShownTimeout, from)
}

// settled, for a turn that waits on what may take limit to come.
func (self *userParAgent) settledWithin(t testing.TB, limit time.Duration, from int) []*sidecar.HarnessEvent {
	t.Helper()
	events := self.feed.awaitWithin(t, limit, self.Name()+"'s turn to settle", func(events []*sidecar.HarnessEvent) bool {
		return 0 <= userParIndex(events, from, sidecar.HarnessEventAgentSettled, "")
	})
	settled := userParIndex(events, from, sidecar.HarnessEventAgentSettled, "")
	var reason string
	if !events[settled].Decode("stopReason", &reason) || reason != sidecar.HarnessStopEnded {
		t.Fatalf("%s settled as %q", self.Name(), reason)
	}
	return events
}

// The run as the app shows it: each event once, in the order it came. Safe for concurrent use.
type userParFeed struct {
	ctx      context.Context
	settings *userParDeskSettings
	// The one agent whose events it keeps; empty keeps every agent's.
	agentId string
	monitor *connect.Monitor

	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	fault     error
}

// The events of one agent, none heard yet.
func newUserParFeed(ctx context.Context, settings *userParDeskSettings, agentId string) *userParFeed {
	return &userParFeed{ctx: ctx, settings: settings, agentId: agentId, monitor: connect.NewMonitor()}
}

// Takes one event from the app's listener.
func (self *userParFeed) OnEvent(line string) {
	event := &sidecar.HarnessEvent{}
	err := json.Unmarshal([]byte(line), event)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if err != nil {
			self.fault = err
		} else if self.agentId == "" || event.Agent == self.agentId {
			self.events = append(self.events, event)
		}
	}()
	self.monitor.NotifyAll()
}

// Everything shown so far.
func (self *userParFeed) shown() []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.events)
}

// Waits, within the bound of one shown event, until done holds for what the app has shown.
func (self *userParFeed) await(t testing.TB, what string, done func(events []*sidecar.HarnessEvent) bool) []*sidecar.HarnessEvent {
	t.Helper()
	return self.awaitWithin(t, self.settings.ShownTimeout, what, done)
}

// await, for what may take limit to come.
func (self *userParFeed) awaitWithin(t testing.TB, limit time.Duration, what string, done func(events []*sidecar.HarnessEvent) bool) []*sidecar.HarnessEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, limit)
	defer cancel()
	for {
		changed := self.monitor.NotifyChannel()
		events, fault := func() ([]*sidecar.HarnessEvent, error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return slices.Clone(self.events), self.fault
		}()
		if fault != nil {
			t.Fatalf("the app got an event that does not read: %v", fault)
		}
		if done(events) {
			return events
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v; the app showed\n%s", what, ctx.Err(), userParShown(events))
		}
	}
}

// The feed in one line per event, for a failure.
func userParShown(events []*sidecar.HarnessEvent) string {
	lines := strings.Builder{}
	for index, event := range events {
		if event.Type == sidecar.HarnessEventMessageUpdate {
			continue
		}
		fmt.Fprintf(&lines, "%4d %s", index, event.Type)
		for _, name := range []string{"toolCallId", "toolName", "isError", "stopReason", "wait", "parked", "question", "answer", "job", "message"} {
			if value := event.Field(name); len(value) != 0 {
				fmt.Fprintf(&lines, " %s=%.300s", name, value)
			}
		}
		lines.WriteByte('\n')
	}
	return lines.String()
}

// Where the first event of eventType stands from from on, for callId where it names one, or -1.
func userParIndex(events []*sidecar.HarnessEvent, from int, eventType sidecar.HarnessEventType, callId string) int {
	for index := from; index < len(events); index++ {
		if events[index].Type != eventType {
			continue
		}
		var id string
		if callId == "" || events[index].Decode("toolCallId", &id) && id == callId {
			return index
		}
	}
	return -1
}

// Where the response that made callId ended, or -1.
func userParResponseEnd(events []*sidecar.HarnessEvent, from int, callId string) int {
	for index := from; index < len(events); index++ {
		if events[index].Type != sidecar.HarnessEventMessageEnd {
			continue
		}
		message := events[index].Message()
		if message != nil && message.Role() == sidecar.HarnessPiRoleAssistant &&
			slices.ContainsFunc(message.ToolCalls(), func(call *sidecar.HarnessPiToolCall) bool { return call.Id == callId }) {
			return index
		}
	}
	return -1
}

// One call as the app showed it.
type userParCall struct {
	start  int
	end    int
	text   string
	failed bool
}

// The one start and end the app showed for callId from from on.
func userParCallOf(t testing.TB, events []*sidecar.HarnessEvent, from int, callId string) userParCall {
	t.Helper()
	start := userParIndex(events, from, sidecar.HarnessEventToolExecutionStart, callId)
	end := userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, callId)
	if start < 0 || end < start || 0 <= userParIndex(events, start+1, sidecar.HarnessEventToolExecutionStart, callId) ||
		0 <= userParIndex(events, end+1, sidecar.HarnessEventToolExecutionEnd, callId) {
		t.Fatalf("the app did not show one start and one end of %s\n%s", callId, userParShown(events))
	}
	call := userParCall{start: start, end: end}
	var result struct {
		Content []*sidecar.HarnessPiBlock `json:"content"`
	}
	if !events[end].Decode("isError", &call.failed) || !events[end].Decode("result", &result) || len(result.Content) != 1 ||
		result.Content[0] == nil || result.Content[0].Type() != sidecar.HarnessPiBlockText {
		t.Fatalf("the app did not show the result of %s", callId)
	}
	call.text = result.Content[0].Text()
	return call
}

// One wait of a run as the app showed it, its end nil while it is open.
type userParWait struct {
	start *sidecar.HarnessWaitRecord
	end   *sidecar.HarnessWaitRecord
}

// Every wait the app showed from from on, in the order they began.
func userParWaitsOf(events []*sidecar.HarnessEvent, from int) []*userParWait {
	waits, byId := []*userParWait{}, map[uint64]*userParWait{}
	for _, event := range events[from:] {
		record := event.Wait()
		switch {
		case record == nil:
		case record.Phase == sidecar.HarnessWaitPhaseStart:
			wait := &userParWait{start: record}
			waits, byId[record.Id] = append(waits, wait), wait
		case byId[record.Id] != nil:
			byId[record.Id].end = record
		}
	}
	return waits
}

// The wait of callId for a key that onId holds, or nil.
func userParWaitOn(events []*sidecar.HarnessEvent, from int, callId, onId string) *userParWait {
	for _, wait := range userParWaitsOf(events, from) {
		if wait.start.Cause == sidecar.HarnessWaitKey && wait.start.CallId == callId && strings.HasPrefix(wait.start.On, "call "+onId+" touching ") {
			return wait
		}
	}
	return nil
}

// The calls of one response start in call order, and each has one start and one end.
func checkUserParOrder(t testing.TB, events []*sidecar.HarnessEvent, from int, callIds ...string) {
	t.Helper()
	previous := from - 1
	for _, id := range callIds {
		call := userParCallOf(t, events, from, id)
		if call.start <= previous {
			t.Fatalf("%s started out of call order\n%s", id, userParShown(events))
		}
		previous = call.start
	}
}

// The tool results a request carries after its last assistant message, in the order the model reads them.
func userParResults(t testing.TB, call *computetest.ScriptedCall, wantIds ...string) []*sidecar.InferMessage {
	t.Helper()
	if call.Err != nil || call.Request == nil {
		t.Fatalf("the model did not complete a scripted request: %v", call.Err)
	}
	messages := call.Request.Messages
	last := len(messages) - 1
	for 0 <= last && messages[last].Role != sidecar.InferRoleAssistant {
		last--
	}
	results, ids := []*sidecar.InferMessage{}, []string{}
	for _, message := range messages[last+1:] {
		if message.Role == sidecar.InferRoleTool {
			results, ids = append(results, message), append(ids, message.ToolCallId)
		}
	}
	if !slices.Equal(ids, wantIds) {
		t.Fatalf("the next request carried the results of %v, want %v", ids, wantIds)
	}
	return results
}

// The witness opens the signed run once the machine's record is out, and rebuilds every request the model got.
func (self *userParMachine) record(ctx context.Context, t testing.TB, runId sidecar.Id, model string) *sidecar.SessionRunView {
	t.Helper()
	userBot4Flush(ctx, t, self.writer)
	wantCount := 0
	for _, call := range self.desk.model.Calls() {
		if call.Request.RunId != nil && *call.Request.RunId == runId {
			wantCount++
		}
	}
	view, rebuilt := userBot4Rebuild(ctx, t, self.desk.reader, self.desk.vaultId, runId, self.core.Identity().SidecarId, model, wantCount)
	if len(rebuilt) != wantCount {
		t.Fatalf("the second device rebuilt %d requests, want %d", len(rebuilt), wantCount)
	}
	return view
}

// A run's messages as the witness reads them from the signed record.
type userParRecord struct {
	// How often each call is asked, answered and received.
	callCounts    map[string]int
	answerCounts  map[string]int
	receiptCounts map[string]int
	// Each call's receipt.
	receipts map[string]*protocol.ToolCallBody
	// Each call's answer, and what came between turns, in order.
	results map[string]string
	told    []string
}

// Reads view's messages, with the tool receipts of its calls.
func (self *userParDesk) recorded(ctx context.Context, t testing.TB, runId sidecar.Id, view *sidecar.SessionRunView) *userParRecord {
	t.Helper()
	record := &userParRecord{callCounts: map[string]int{}, answerCounts: map[string]int{}, receiptCounts: map[string]int{},
		receipts: map[string]*protocol.ToolCallBody{}, results: map[string]string{}}
	for _, node := range view.Nodes {
		if node.Body == nil || node.Body.GetType() != uint32(sidecar.SessionNodeMessage) {
			continue
		}
		message := userBotFileSignedMessage(t, node)
		switch message.Role() {
		case sidecar.HarnessPiRoleAssistant:
			// a read that starts before its response ends is journaled ahead of it on a side branch, and the response
			// holds the call as it does any other (§34.5)
			if message.StopReason() == sidecar.HarnessPiStopPending {
				continue
			}
			for _, call := range message.ToolCalls() {
				record.callCounts[call.Id]++
			}
		case sidecar.HarnessPiRoleToolResult:
			record.answerCounts[message.ToolCallId()]++
			record.results[message.ToolCallId()] = userParWholeMessage(t, node).Text()
		case sidecar.HarnessPiRoleUser:
			record.told = append(record.told, message.Text())
		}
	}
	if err := self.reader.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	receipts, _ := self.reader.Reader().EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindToolCall)
	for id := range record.callCounts {
		actionId, err := sidecar.RecordToolActionId(runId, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, receipt := range receipts {
			if receipt.State == sidecar.RecordEntryLive && bytes.Equal(receipt.Header.Header.GetActionId(), actionId[:]) {
				body := &protocol.ToolCallBody{}
				if err := proto.Unmarshal(receipt.Body, body); err != nil {
					t.Fatalf("the receipt of %s does not read: %v", id, err)
				}
				record.receiptCounts[id]++
				record.receipts[id] = body
			}
		}
	}
	return record
}

// A signed node's message, with each long text put back that the record keeps in a part of its own.
func userParWholeMessage(t testing.TB, node *sidecar.SessionReadNode) *sidecar.HarnessPiMessage {
	t.Helper()
	item, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes)
	if err != nil {
		t.Fatalf("put a signed message's parts back: %v", err)
	}
	entry := &sidecar.HarnessPiEntry{}
	if err := json.Unmarshal(item, entry); err != nil || entry.Message() == nil {
		t.Fatalf("read a signed message with its parts: %v", err)
	}
	return entry.Message()
}

// Each of callIds is one call, with one answer and one receipt.
func (self *userParRecord) checkCalls(t testing.TB, callIds ...string) {
	t.Helper()
	for _, id := range callIds {
		if self.callCounts[id] != 1 || self.answerCounts[id] != 1 || self.receiptCounts[id] != 1 {
			t.Fatalf("the record holds %s as %d calls with %d answers and %d receipts", id, self.callCounts[id], self.answerCounts[id], self.receiptCounts[id])
		}
	}
}

// Text in the pieces a stream brings it in, cut where the seed has it.
func (self *userParDesk) pieces(text string) []string {
	deltas := []string{}
	for 0 < len(text) {
		size := min(len(text), 128+self.random.IntN(512))
		deltas, text = append(deltas, text[:size]), text[size:]
	}
	return deltas
}

// A stretch of the desk's script, by the place of its first turn.
type userParScript struct {
	desk  *userParDesk
	first int
}

// Adds turns to the script, each with a local model's usage where it names none.
func (self *userParDesk) script(t testing.TB, turns ...*computetest.ScriptedTurn) *userParScript {
	t.Helper()
	for index, turn := range turns {
		if turn.Usage == nil {
			turn.Usage = &sidecar.InferUsage{InputTokens: uint64(index + 31), OutputTokens: uint64(index + 11)}
		}
	}
	script := &userParScript{desk: self, first: self.turnCount}
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	self.turnCount += len(turns)
	return script
}

// script for a prompt a strong model writes files under. It says what it understood in a turn of its own first, as the
// strong harness holds a new prompt's first write until it has (§33.6). The turns count from the one after the plan.
func (self *userParDesk) planned(t testing.TB, turns ...*computetest.ScriptedTurn) *userParScript {
	t.Helper()
	return self.plannedFiles(t, []string{}, turns...)
}

// planned, for work of several turns on files: the plan names them, as the strong harness steers back an agent that
// works outside its plan for some turns (§35.8).
func (self *userParDesk) plannedFiles(t testing.TB, paths []string, turns ...*computetest.ScriptedTurn) *userParScript {
	t.Helper()
	first, planId := turns[0].Match, fmt.Sprintf("plan-%d", self.turnCount)
	arguments, err := json.Marshal(map[string]any{
		"goal": first.UserText, "done": "The person has what they asked for", "first_pass": []string{"work"}, "deadline": "in an hour",
		"steps": []map[string]any{{"id": "work", "title": "Do what was asked", "state": sidecar.AgentWorkDoing, "makes": paths}},
	})
	if err != nil {
		t.Fatalf("write the plan of %q: %v", first.UserText, err)
	}
	plan := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: first.Model, UserText: first.UserText},
		ToolCalls: []*computetest.ScriptedToolCall{{Id: planId, Name: sidecar.AgentToolWorkPlan, Arguments: string(arguments)}}}
	first.UserText, first.ToolCallId = "", planId
	script := self.script(t, append([]*computetest.ScriptedTurn{plan}, turns...)...)
	script.first++
	return script
}

// Scripts what agent answers when the strong harness asks it to account for the changes it didn't commit (§36.10), once
// for its run: it files them as the person's to commit, at repository, a path of its workspace. An enclave's agent isn't
// asked: the check reads the repositories on its Harness's own host, and these are in the agents' container.
func (self *userParDesk) leaves(t testing.TB, agent *userParAgent, repository string, paths ...string) {
	t.Helper()
	filed := fmt.Sprintf("filed-%d", self.turnCount)
	arguments, err := json.Marshal(map[string]any{"threads": []map[string]any{{
		"kind": "work", "title": "Commit the changes", "why": "The person commits them after a look", "next": "Look them over and commit them",
		"where": map[string]any{"repository": repository, "paths": paths},
	}}})
	if err != nil {
		t.Fatalf("write what %s leaves: %v", agent.Name(), err)
	}
	self.script(t,
		agent.told("aren't committed", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{{Id: filed, Name: sidecar.HarnessToolThreadFile, Arguments: string(arguments)}}}),
		agent.after(filed, &computetest.ScriptedTurn{Text: []string{"I left the changes for you to commit."}}))
}

// The one request the stretch's index-th turn answered.
func (self *userParScript) request(t testing.TB, index int) *computetest.ScriptedCall {
	t.Helper()
	calls := slices.DeleteFunc(self.desk.model.Calls(), func(call *computetest.ScriptedCall) bool { return call.Turn != self.first+index })
	if len(calls) != 1 {
		t.Fatalf("turn %d answered %d requests", index+1, len(calls))
	}
	return calls[0]
}

// A turn that answers the person's prompt with calls.
func (self *userParAgent) prompted(prompt string, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model, UserText: prompt}, ToolCalls: calls}
}

// turn as the answer to the results that end with callId's.
func (self *userParAgent) after(callId string, turn *computetest.ScriptedTurn) *computetest.ScriptedTurn {
	turn.Match = &computetest.ScriptedMatch{Model: self.model, ToolCallId: callId}
	return turn
}

// turn as the answer to a message between turns that carries text, whatever notes of the Harness's own follow it, such as
// the one on the run's time.
func (self *userParAgent) told(text string, turn *computetest.ScriptedTurn) *computetest.ScriptedTurn {
	turn.Match = &computetest.ScriptedMatch{Model: self.model, AfterUserText: text}
	return turn
}

// turn as the answer to whichever request comes next.
func (self *userParAgent) next(turn *computetest.ScriptedTurn) *computetest.ScriptedTurn {
	turn.Match = &computetest.ScriptedMatch{Model: self.model}
	return turn
}

// Waits until the model got the request the stalled turn answers.
func (self *userParAgent) awaitStall(ctx context.Context, t testing.TB, stall *computetest.ScriptedStall) {
	t.Helper()
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("wait for the next request to reach the model: %v\n%s", ctx.Err(), userParShown(self.feed.shown()))
	}
}

// Waits until what the app lists of the run satisfies done.
func (self *userParAgent) awaitActivity(ctx context.Context, t testing.TB, what string, done func(run *sidecar.HarnessRunActivity) bool) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, what, func(context.Context) (bool, error) {
		listed, err := self.machine.view.Agents()
		if err != nil {
			return false, err
		}
		var rows []struct {
			Agent       string                      `json:"agent"`
			RunActivity *sidecar.HarnessRunActivity `json:"run_activity"`
		}
		if err := json.Unmarshal([]byte(listed), &rows); err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.Agent == self.id {
				return row.RunActivity != nil && done(row.RunActivity), nil
			}
		}
		return false, fmt.Errorf("the app does not list %s", self.Name())
	})
}

// The messages between turns a request carries that hold text, oldest first.
func userParHeard(call *computetest.ScriptedCall, text string) []string {
	heard := []string{}
	for _, message := range call.Request.Messages {
		if message.Role == sidecar.InferRoleUser && strings.Contains(message.Text(), text) {
			heard = append(heard, message.Text())
		}
	}
	return heard
}
