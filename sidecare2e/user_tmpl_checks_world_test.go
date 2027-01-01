//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The people of TMPL-6 to TMPL-10. Dana has a laptop, a phone that approves and an agents' enclave, build1, that runs
// her schedules. She and Cleo work on the acme organization's repositories at the fake git host, whose CI runs each
// workflow's own steps. Enrollment, admission, the vault, the Harness and the scheduler are the product's.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How long build1's admission stands, past the weeks a case moves through.
const tmplChecksRunnerLife = 60 * 24 * time.Hour

// How long a case waits for the runs of one due time. A run proves its schedule against the vault before every step,
// hundreds of reads that take turns on one runner, so six schedules due at the same minute take minutes together.
const tmplChecksRunWait = 5 * time.Minute

// How long a case's world stands.
const tmplChecksLife = 8 * time.Minute

// The world in which a template's checks run: acme's repositories at the git host, the laptop that installs the
// template and the model it asks.
type tmplChecksWorld struct {
	*World
	// tmplChecksLife and tmplChecksRunWait, where a case's runs take longer; 0 for neither.
	life, runWait time.Duration
	// How many of an evaluation's agents work at once, 0 for the product's own.
	parallel int
	network  *WorldNetwork
	vault    sidecar.Id
	model    *computetest.ScriptedModel
	calendar *userReviewCalendar
	git      *computetest.FakeGitHost
	// acme's repositories, by their whole names.
	repositories []string
	// The pull requests the case had opened, by repository and title, in their order.
	titles          []string
	cleo            *computetest.FakeGitClient
	host            *tmplChecksHost
	laptop, phone   *userReviewTerminal
	writer, answers *sidecar.SidecarRecord
	gate            *sidecar.ApprovalGate
	room            *sidecart3.T3Device
	// The enclave that room is an incarnation of.
	enclaveId sidecar.Id
	// Cleo's changes, for the names of their clones.
	changes int
	// The installs' pull requests that finish has taken, by repository and number.
	merged map[string]bool
	// The first answer to each install asked for, by its repository and template.
	asked map[[2]string]*sidecar.ProgramTemplateResult
	// The repositories whose suite's tools were released.
	suites map[string]bool
	// What build1's schedules came to, or why one was refused, which no view says.
	reports tmplChecksReports
	// Dana's own connection to the git host (user_tmpl_delivery_world_test.go). Nil is none.
	link *tmplDeliveryLink
	// The command that build1's image lacks and no pinned tool brings, "" for none (user_tmpl_own_world_test.go).
	lacks string
	// The model Dana pays for (user_tmpl_paid_world_test.go). Nil is none, and her agents have the local one alone.
	paid *tmplPaidModel
	// The case's shared close, which its world joins. Nil for a case that checks its end by itself.
	closing *caseClose
	// Each of Dana's devices names a source of enclaves, as an installed ur does: the console's gallery asks for it first.
	provides bool
}

// What a Harness reported of its scheduled runs and installs.
type tmplChecksReports struct {
	stateLock sync.Mutex
	notices   []sidecar.ProgramScheduleNotice
	// What Dana is to be told of a schedule, the first failure in a row or its pause, which comes beside the run's own end
	// and before or after it (owner decision 1256).
	tells []sidecar.ProgramScheduleNotice
	// What the installs of the test's own host came to, apart from the runs that came due.
	installs  []sidecar.ProgramScheduleNotice
	installed func(result *sidecar.ProgramScheduleResult, err error) bool
	noticed   chan struct{}
}

// Keeps a notice with the installs, with what Dana is told or with the runs, and wakes who waits for one.
func (self *tmplChecksReports) add(notice sidecar.ProgramScheduleNotice) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case notice.Tell != "":
		self.tells = append(self.tells, notice)
	case notice.Result.Outcome != "" && self.installed(&notice.Result, notice.Err):
		self.installs = append(self.installs, notice)
	default:
		self.notices = append(self.notices, notice)
	}
	select {
	case self.noticed <- struct{}{}:
	default:
	}
}

// The reports as words, each with what its run said and what it left out, and whether one of them is a schedule refused
// before it came due. A run that completed without all of its work says so in its notes alone.
func (self *tmplChecksReports) words() (string, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	words, refused := []string{}, false
	for _, notice := range self.tells {
		words = append(words, fmt.Sprintf("%s: Dana is told %s of the run due %s, %s", notice.ScheduleId, notice.Tell, notice.Result.Due.UTC(), notice.Result.Reason))
	}
	for _, notice := range slices.Concat(self.installs, self.notices) {
		words = append(words, fmt.Sprintf("%s: %s due %s, next %s, %v%s", notice.ScheduleId, notice.Result.Outcome, notice.Result.Due.UTC(), notice.Result.Next.UTC(), notice.Err, tmplCauses(notice.Err)))
		if result := notice.Result.Template; result != nil {
			words = append(words, fmt.Sprintf("  it said %q", result.Words))
			for _, note := range result.Notes {
				words = append(words, fmt.Sprintf("  and noted %s: %q", note.Kind, note.Text))
			}
		}
		refused = refused || notice.ScheduleId != (sidecar.Id{}) && notice.Result.Outcome == "" && errors.Is(notice.Err, sidecar.ErrProgramScheduleRefused)
	}
	return strings.Join(words, "\n"), refused
}

// What an error's own words leave out for its reader: every cause beneath it, for a case that failed.
func tmplCauses(err error) string {
	words, seen := "", ""
	if err != nil {
		seen = err.Error()
	}
	var walk func(err error)
	walk = func(err error) {
		var causes []error
		switch err := err.(type) {
		case interface{ Unwrap() []error }:
			causes = err.Unwrap()
		case interface{ Unwrap() error }:
			causes = []error{err.Unwrap()}
		}
		for _, cause := range causes {
			if cause == nil {
				continue
			}
			if text := cause.Error(); !strings.Contains(seen, text) {
				words, seen = words+"; because "+text, seen+text
			}
			walk(cause)
		}
	}
	walk(err)
	return words
}

// Forgets the ends a case has looked at.
func (self *tmplChecksReports) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.notices, self.tells = nil, nil
}

// Waits until build1 reports that schedule's due run ended before it began and that the schedule paused, since the
// program changed after its approval (DESIGN-COMPUTE 29.10, Appendix K's K-85; owner decision 1256), and until Dana is to
// be told of the pause.
func (self *tmplChecksReports) awaitUncovered(ctx context.Context, t testing.TB, schedule sidecar.Id) {
	t.Helper()
	uncovered := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		paused := func(notice sidecar.ProgramScheduleNotice) bool {
			return notice.ScheduleId == schedule && notice.Result.Outcome == sidecar.ProgramScheduleStopped && notice.Result.Paused &&
				notice.Result.Reason == sidecar.ProgramScheduleReasonApproval
		}
		return slices.ContainsFunc(self.notices, func(notice sidecar.ProgramScheduleNotice) bool {
			return paused(notice) && errors.Is(notice.Err, sidecar.ErrProgramScheduleRefused)
		}) && slices.ContainsFunc(self.tells, func(notice sidecar.ProgramScheduleNotice) bool {
			return paused(notice) && notice.Tell == sidecar.ProgramFinishReasonSchedulePaused
		})
	}
	for !uncovered() {
		select {
		case <-self.noticed:
		case <-ctx.Done():
			words, _ := self.words()
			t.Fatalf("build1 never paused %s for the approval that its program's change needs: %v\n%s", schedule, ctx.Err(), words)
		}
	}
}

// Waits until build1 reports a run that stopped for a reason in these words, which is where a run's reason ends today:
// an agents' enclave may write no thread into its sponsor's vault, and the schedule's own record says only "stopped".
func (self *tmplChecksReports) awaitStopped(ctx context.Context, t testing.TB, reason string) {
	t.Helper()
	stopped := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.ContainsFunc(self.notices, func(notice sidecar.ProgramScheduleNotice) bool {
			return notice.Result.Outcome == sidecar.ProgramScheduleStopped && notice.Err != nil && strings.Contains(notice.Err.Error(), reason)
		})
	}
	for !stopped() {
		select {
		case <-self.noticed:
		case <-ctx.Done():
			words, _ := self.words()
			t.Fatalf("no run stopped with %q: %v\n%s", reason, ctx.Err(), words)
		}
	}
}

// Runs body over acme's repositories, given by name with their files.
func withTmplChecksWorld(t *testing.T, name string, repositories map[string]map[string]string, body func(context.Context, testing.TB, *tmplChecksWorld)) {
	t.Helper()
	runTmplChecksWorld(t, name, repositories, false, body)
}

// The same people. own leaves the deployment's half to the product's own provider (user_tmpl_own_world_test.go).
func runTmplChecksWorld(t *testing.T, name string, repositories map[string]map[string]string, own bool, body func(context.Context, testing.TB, *tmplChecksWorld), options ...func(testing.TB, *tmplChecksWorld)) {
	t.Helper()
	runTmplChecksClosed(t, nil, name, repositories, own, body, options...)
}

// The same in a world that joins closing, which its caller made before anything else. Nil is none. The options are taken
// before the world is made, which a connected git host changes.
func runTmplChecksClosed(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, own bool, body func(context.Context, testing.TB, *tmplChecksWorld), options ...func(testing.TB, *tmplChecksWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		manifest := computetest.ScriptedManifestModel("qwen")
		manifest.Family = "qwen"
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{manifest}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		self := &tmplChecksWorld{closing: closing, model: engine, calendar: &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())}, suites: map[string]bool{}, merged: map[string]bool{}, asked: map[[2]string]*sidecar.ProgramTemplateResult{},
			reports: tmplChecksReports{noticed: make(chan struct{}, 1)}}
		for _, option := range options {
			option(t, self)
		}
		settings := DefaultWorldSettings()
		if self.link != nil {
			// a connection to a service is kept in versionless records, which the hosted store takes in format 2 alone
		}
		self.paid.prepare(settings)
		if closing != nil {
			closing.join(settings)
		}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), cmp.Or(self.life, tmplChecksLife))
		defer cancel()
		self.World = world
		self.paid.attach(t, self)
		self.addRepositories(ctx, t, repositories)
		self.host.own, self.reports.installed = own, self.host.installed
		if self.network, err = world.AddNetwork(ctx, name, 2, self.configure); err != nil {
			t.Fatal(err)
		}
		if self.vault, err = createWorldMemberVault(ctx, self.network); err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, self.network, self.vault)
		laptop, phone := self.network.Owner(), self.network.Clients[1]
		// what Dana signs in to on the laptop is sealed to its own key
		awaitPassiveVaultT3(t, ctx, "gkm to take the laptop's ReaderKey", func(context.Context) (bool, error) { return laptop.HoldsReaderKey(), nil })
		if _, err := phone.Follower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		self.writer, self.answers = userProgramWriter(ctx, t, laptop), userProgramWriter(ctx, t, phone)
		if self.gate, err = world.InstallApprovalGate(ctx, laptop); err != nil {
			t.Fatal(err)
		}
		self.equip(ctx, t, laptop.Sidecar())
		self.laptop = newUserReviewTerminal(t, ctx, directory, "laptop", laptop.Sidecar())
		self.laptop.printed = func(typed, output string) { self.shows(tmplLaptop, "ur "+typed, output) }
		self.phone = newUserReviewTerminal(t, ctx, directory, "phone", phone.Sidecar())
		for _, method := range sidecar.DaemonApprovalsAppMethods() {
			if err := self.phone.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		self.addRunner(ctx, t)
		started := time.Now()
		body(ctx, t, self)
		self.tellHostAsked(t, time.Since(started))
	})
}

// Says how often the case asked the git host's API while its body ran for elapsed, what for, how many that would be in an
// hour, and how much of it the host counts against a person's hourly limit (it answers 304 to the rest,
// oauth_service_held.go). The host's own log has the world's clock, which says nothing of the pace.
func (self *tmplChecksWorld) tellHostAsked(t testing.TB, elapsed time.Duration) {
	t.Helper()
	asked, all, counted := map[string]int{}, 0, 0
	for _, request := range self.git.Requests() {
		if strings.HasPrefix(request.Operation, "git.") || request.Token == "" {
			// git's own protocol and a public page have no such limit
			continue
		}
		asked[request.Operation]++
		all++
		if request.Status != http.StatusNotModified {
			counted++
		}
	}
	hourly := func(count int) int { return int(float64(count) / elapsed.Hours()) }
	t.Logf("the git host was asked %d times in %s, %d an hour, and counts %d of them, %d an hour, over %d calls of the models: %v", all, elapsed.Round(time.Second), hourly(all), counted, hourly(counted), len(self.model.Calls()), asked)
}

// The schedules and their runs alone move: the world gives each device the servers' time, which its signed writes and
// proofs are held to.
func (self *tmplChecksWorld) configure(_ string, settings *sidecar.SidecarSettings) {
	settings.Attest.FetchBaseUrls = nil
	nameEnclaveProvider(settings)
	settings.Harness.SetClockForTest(self.calendar)
	settings.Program.SetScheduleClockForTest(self.calendar)
	settings.Program.ScheduleReadRetryInterval = tmplFaultAgain
	// a device answers an install with what its first run came to, and with "on its way" once it waited this long. The
	// product's 20 seconds are too few for hundreds of reads on a busy machine; the checks' own provider waits as long
	settings.Program.TemplateInstallWaitTimeout = tmplChecksRunWait
	// a run's claim is renewed every half minute, which a week's jump leaves no time for
	settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = tmplChecksRunnerLife, tmplChecksRunnerLife
	if self.parallel != 0 {
		settings.Program.TemplateEval.ParallelCount = self.parallel
		// the Harness lets as many agents work at once: at its 32 the rest of a batch of 54 stood in line, their rooms open
		settings.Harness.AgentConcurrentCount = max(settings.Harness.AgentConcurrentCount, self.parallel)
	}
	self.link.configure(settings)
	self.paid.configure(settings)
	if self.provides {
		nameUserEnclaveSource(settings)
	}
}

// Gives a device its Harness with the local model, and the host. A paid model's router comes first, since the Harness
// keeps the one it finds.
func (self *tmplChecksWorld) equip(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	if self.paid != nil {
		self.host.installOn(ctx, t, core)
		userProgramHarness(t, core, self.model)
		return
	}
	userProgramHarness(t, core, self.model)
	self.host.installOn(ctx, t, core)
}

// Makes acme's repositories, with Dana its owner and Cleo a colleague who may push branches, and a CI runner that has
// the release's tools.
func (self *tmplChecksWorld) addRepositories(ctx context.Context, t testing.TB, repositories map[string]map[string]string) {
	t.Helper()
	self.git = newWorldGitHost(t, self.link.args(), tmplChecksDana, tmplChecksCleo)
	if err := self.git.AddAccount(&computetest.FakeGitAccountArgs{Login: "acme", Organization: true, Owners: []string{tmplChecksDana}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(repositories)) {
		if err := self.git.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "acme", Name: name, Private: true,
			Collaborators: map[string]computetest.FakeGitRole{tmplChecksCleo: computetest.FakeGitRoleWrite}, Files: repositories[name]}); err != nil {
			t.Fatal(err)
		}
		self.repositories = append(self.repositories, "acme/"+name)
	}
	self.cleo = newWorldGitClient(t, self.git, tmplChecksCleo, nil)
	self.host = newTmplChecksHost(t, self.git, newWorldGitClient(t, self.git, tmplChecksDana, nil))
	tools := t.TempDir()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("a CI runner has Node.js: %v", err)
	}
	if err := os.Symlink(node, filepath.Join(tools, "node")); err != nil {
		t.Fatal(err)
	}
	self.host.link, self.host.paid = self.link.serve(t, self.git), self.paid
	self.git.ScriptCi("", "", computetest.FakeGitCiShell(&computetest.FakeGitCiShellArgs{Env: append(self.host.reach(), "PATH="+tools+":/usr/local/bin:/usr/bin:/bin")}))
	self.host.ci = tools
}

// Enrolls build1, admitted by the laptop as a launch does once its evidence passed, and runs its Harness and its
// schedules there.
func (self *tmplChecksWorld) addRunner(ctx context.Context, t testing.TB) {
	t.Helper()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var container sidecar.HarnessContainer = &userReviewContainer{directory: folder}
	if self.host.own {
		// the product's own provider names the directory each command runs in
		container = sidecar.NewHarnessProcessContainerForTest(t, folder)
	}
	devices, err := self.network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "dana-" + tmplChecksRunner, Count: 1, Settings: func(name string, settings *sidecar.SidecarSettings) {
		self.configure(name, settings)
		if err := settings.Harness.SetContainerForTest(container); err != nil {
			t.Errorf("give %s its container: %v", name, err)
		}
	}})
	if err != nil {
		t.Fatalf("enroll the enclave: %v", err)
	}
	self.room = devices[0]
	laptop, core, enclaveId := self.network.Owner(), self.room.Sidecar(), sidecar.NewEnclaveId()
	self.enclaveId = enclaveId
	identity := core.Identity()
	pin, err := self.network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), MemberId: self.network.MemberId().Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble,
		TagIds:       [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(enclaveId).Bytes()},
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE),
		NotAfter:     time.Now().Add(tmplChecksRunnerLife).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("admit the enclave: %v", err)
	}
	if err := self.network.Follow(ctx, devices); err != nil {
		t.Fatalf("follow the network in the enclave: %v", err)
	}
	for _, each := range []*sidecar.Sidecar{laptop.Sidecar(), self.phone.core, core} {
		if _, err := each.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.room, self.vault, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give the enclave its sponsor's vault: %v", err)
	}
	func() {
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
		self.host.runner = identity.SidecarId
	}()
	record := userProgramWriter(ctx, t, self.room)
	// its daemon's follower runs the record, which carries what a schedule came to back to the vault
	if _, err := core.AddComponent(sidecar.NewRecordComponent(record)); err != nil {
		t.Fatalf("run %s's record: %v", tmplChecksRunner, err)
	}
	self.equip(ctx, t, core)
	stop, err := core.HostReportedEnclaveProgramsForTest(ctx, enclaveId, self.reports.add)
	if err != nil {
		t.Fatalf("host the enclave's schedules: %v", err)
	}
	t.Cleanup(stop)
}

// Installs the host on a device, under a signed policy of its own.
func (self *tmplChecksHost) installOn(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name() + core.Identity().SidecarId.String()})
	if err != nil {
		t.Fatal(err)
	}
	unsigned := release.NewPolicy(1)
	self.link.define(release, unsigned)
	self.paid.define(t, unsigned)
	signed, err := release.Sign(unsigned, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := release.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	tickets := release.NewTicketHost()
	tickets.Publish(signed)
	tickets.Sit(batch)
	policy, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed, Sources: []sidecar.ComputePolicySource{tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
	self.link.reach(t, core, self.git)
	self.paid.install(t, core, policy)
	if self.own {
		return
	}
	store, err := core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	remove, err := core.InstallEnclaveProvisioner(&tmplChecksProvider{host: self, device: core.Identity().SidecarId}, &sidecar.EnclaveLifecycle{Sidecar: core, Store: store,
		Keeper: &sidecar.EnclaveKeeper{Store: store, Clock: sidecar.RealClock{}, Observe: func(context.Context, sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
			return nil, sidecar.ErrEnclaveSettingsUnavailable
		}}})
	if err != nil {
		t.Fatalf("install the template host: %v", err)
	}
	t.Cleanup(remove)
}

// The request as JSON text.
func tmplChecksRequest(t testing.TB, request any) string {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The app's preview of a template on a repository, once the release's checksums cover every tool it names. A scheduled
// run ends on the repository's own suite, so the CI gate's tools are released with the first template's, and a sweep's
// runs start the repository's formatters too, which are Guardrails' own.
func (self *tmplChecksWorld) preview(t testing.TB, template, repository string) *sidecar.ProgramTemplatePreview {
	t.Helper()
	read := func(template string) *sidecar.ProgramTemplatePreview {
		raw, err := self.laptop.app.Programs().Preview(tmplChecksRequest(t, &sidecar.ProgramTemplateRequest{Template: template, Repository: repository}))
		return userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	}
	missing := []string{}
	if !self.suites[repository] {
		self.suites[repository] = true
		missing = append(missing, read("ci-gate").MissingPins...)
	}
	if template == "dead-code" && self.asked[[2]string{repository, "guardrails"}] == nil {
		// an installed Guardrails brought its pins with it, and has no preview but its update's
		missing = append(missing, read("guardrails").MissingPins...)
	}
	preview := read(template)
	if missing = append(missing, preview.MissingPins...); 0 < len(missing) {
		self.host.release(missing...)
		self.host.equip(self.host.ci)
		preview = read(template)
	}
	return preview
}

// Asks for a template from the app and approves its schedule on the phone. The answer is the request that the approval
// lets through.
func (self *tmplChecksWorld) approve(ctx context.Context, t testing.TB, template, repository string) (string, *sidecar.ProgramTemplatePreview) {
	t.Helper()
	preview := self.preview(t, template, repository)
	if !preview.CanInstall || preview.Runner != tmplChecksRunner || len(preview.Unsupported) != 0 {
		t.Fatalf("the preview of %s on %s: runner %q, missing pins %v, unsupported %v, can install %t", template, repository, preview.Runner, preview.MissingPins, preview.Unsupported, preview.CanInstall)
	}
	return self.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: template, Repository: repository}, preview), preview
}

// Files the previewed install or update, which the phone approves. See approve.
func (self *tmplChecksWorld) file(ctx context.Context, t testing.TB, asked *sidecar.ProgramTemplateRequest, preview *sidecar.ProgramTemplatePreview) string {
	t.Helper()
	request, shown := self.ask(ctx, t, asked, preview)
	self.allow(ctx, t, shown)
	return request
}

// Installs again what stopped, once the laptop shows that it did: Dana's own word and her approval of that. The answer
// is as approve's.
func (self *tmplChecksWorld) again(ctx context.Context, t testing.TB, template, repository string) (string, *sidecar.ProgramTemplatePreview) {
	t.Helper()
	self.awaitOutcome(ctx, t, self.asked[[2]string{repository, template}].Program, sidecar.ProgramScheduleStopped)
	preview := self.preview(t, template, repository)
	return self.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: template, Repository: repository, Again: true}, preview), preview
}

// Files the previewed install or update, which then waits on the phone.
func (self *tmplChecksWorld) ask(ctx context.Context, t testing.TB, asked *sidecar.ProgramTemplateRequest, preview *sidecar.ProgramTemplatePreview) (string, *sdk.SidecarApprovalItem) {
	t.Helper()
	asked.PreviewSha256 = preview.PreviewSha256
	request := tmplChecksRequest(t, asked)
	raw, err := self.laptop.app.Programs().Install(request)
	waiting := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	approvalId, err := sidecar.ParseId(waiting.Pending)
	if err != nil {
		t.Fatalf("the install of %s did not wait for Dana: %+v", asked.Template, waiting)
	}
	self.asked[[2]string{asked.Repository, asked.Template}] = waiting
	// a change of an installed suite's drafts names its program alone, and its preview the repository
	return request, self.card(ctx, t, approvalId, preview.Repository, preview.Name)
}

// The approval as Dana's phone shows it, a schedule that names the repository and the program.
func (self *tmplChecksWorld) card(ctx context.Context, t testing.TB, approvalId sidecar.Id, repository, name string) *sdk.SidecarApprovalItem {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	shown := awaitUserRecordApprovalItem(ctx, t, self.phone.app.GetApprovals(), approvalId)
	if shown.Action != "program_schedule" || !strings.Contains(shown.Text, repository) || !strings.Contains(shown.Text, name) {
		t.Fatalf("the phone shows a %s:\n%s", shown.Action, shown.Text)
	}
	self.shows(tmplPhone, "the card of "+approvalId.String(), shown.Text, repository, name)
	return shown
}

// Keeps what one of Dana's devices showed for the shared close, as tmplWorld.shows does.
func (self *tmplChecksWorld) shows(device, surface, text string, parts ...string) {
	(&tmplWorld{person: "Dana", closing: self.closing}).shows(device, surface, text, parts...)
}

// Dana's yes on the phone, once the laptop holds it.
func (self *tmplChecksWorld) allow(ctx context.Context, t testing.TB, shown *sdk.SidecarApprovalItem) {
	t.Helper()
	s12SdkResult(ctx, t, "approve the template's schedule", func(callback sdk.SidecarResultCallback) {
		userDecideShown(self.phone.app.GetApprovals(), shown, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, self.answers); err != nil {
		t.Fatal(err)
	}
	approvalId, err := sidecar.ParseId(shown.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := self.writer.Approvals().Decision(ctx, approvalId); err != nil || decision == nil {
		t.Fatalf("the laptop has no decision of the phone's: %v", err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Moves an installed template to this release's version, by Dana's act on the laptop and her approval on the phone. The
// changed checks stay parked for her.
func (self *tmplChecksWorld) update(ctx context.Context, t testing.TB, template, repository string) *sidecar.ProgramTemplateResult {
	t.Helper()
	request := &sidecar.ProgramTemplateRequest{Template: template, Repository: repository, Update: true}
	read := func() *sidecar.ProgramTemplatePreview {
		raw, err := self.laptop.app.Programs().Preview(tmplChecksRequest(t, request))
		return userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	}
	preview := read()
	if 0 < len(preview.MissingPins) {
		self.host.release(preview.MissingPins...)
		preview = read()
	}
	if preview.Proposal || !preview.CanInstall {
		t.Fatalf("the update of %s on %s from %s to %s: a proposal %t, can install %t", template, repository, preview.Previous, preview.Version, preview.Proposal, preview.CanInstall)
	}
	raw, err := self.laptop.app.Programs().Install(self.file(ctx, t, request, preview))
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	if result.Pending != "" || !result.Parked {
		t.Fatalf("the approved update of %s came to %+v", template, result)
	}
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	return result
}

// Installs a template on a repository: the app's preview, the phone's approval and the first run, whose draft pull
// request Dana marks ready and merges once its CI passed.
func (self *tmplChecksWorld) install(ctx context.Context, t testing.TB, template, repository string) (*sidecar.ProgramTemplateResult, *sidecar.ProgramTemplatePreview) {
	t.Helper()
	request, preview := self.approve(ctx, t, template, repository)
	return self.finish(ctx, t, request, preview), preview
}

// See install, from the approved request on.
func (self *tmplChecksWorld) finish(ctx context.Context, t testing.TB, request string, preview *sidecar.ProgramTemplatePreview) *sidecar.ProgramTemplateResult {
	t.Helper()
	template, repository := preview.Template, preview.Repository
	raw, err := self.laptop.app.Programs().Install(request)
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	// the enclave opened it once the approval stood, before or after this device asked
	pulls := slices.DeleteFunc(self.host.opened(), func(pull *computetest.FakeGitPull) bool {
		return pull.Repository != repository || self.merged[fmt.Sprintf("%s#%d", repository, pull.Number)]
	})
	if result.Pending != "" || result.Parked || !result.Draft || len(pulls) != 1 {
		t.Fatalf("the approved install of %s on %s opened %d pull requests: %+v", template, repository, len(pulls), result)
	}
	pull := pulls[0]
	self.merged[fmt.Sprintf("%s#%d", repository, pull.Number)] = true
	if !pull.Draft || pull.Title != "Install "+preview.Name+" "+preview.Version || pull.Head != result.Branch || !strings.HasPrefix(pull.Head, preview.Prefix) {
		t.Fatalf("the install of %s opened %+v", template, pull)
	}
	self.delivers(repository, pull.Title)
	self.shows(tmplLaptop, "the install of "+template+" on "+repository, raw, result.Branch)
	for _, run := range self.ci(ctx, t, repository, pull.Head) {
		if run.Conclusion != computetest.FakeGitCiSuccess {
			t.Fatalf("the install of %s turned its own CI red: %s", template, tmplChecksCi(run))
		}
	}
	if err := self.git.SetPullDraft(repository, pull.Number, tmplChecksDana, false); err != nil {
		t.Fatal(err)
	}
	self.merge(ctx, t, repository, pull.Number, tmplChecksDana)
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	return result
}

// Merges a pull request on the host as login.
func (self *tmplChecksWorld) merge(ctx context.Context, t testing.TB, repository string, number int, login string) {
	t.Helper()
	if _, err := self.git.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: repository, Number: number, Login: login}); err != nil {
		t.Fatalf("%s merges %s#%d: %v", login, repository, number, err)
	}
}

// Every CI run of a branch's head, ended.
func (self *tmplChecksWorld) ci(ctx context.Context, t testing.TB, repository, branch string) []*computetest.FakeGitCiRun {
	t.Helper()
	runs, err := self.git.AwaitCi(ctx, repository, branch)
	if err != nil {
		t.Fatalf("the CI of %s at %s: %v", repository, branch, err)
	}
	return runs
}

// A run's jobs with what each printed, for a failure.
func tmplChecksCi(run *computetest.FakeGitCiRun) string {
	text := run.Workflow + " on " + run.Event + ": " + run.Conclusion
	for _, job := range run.Jobs {
		text += fmt.Sprintf("\n%s: %s\n%s", job.Job, job.Conclusion, job.Log)
	}
	return text
}

// The jobs of a pull request's own runs, by id. No two workflows here have a job of one name.
func (self *tmplChecksWorld) pullJobs(ctx context.Context, t testing.TB, pull *computetest.FakeGitPull) map[string]*computetest.FakeGitCiJobRun {
	t.Helper()
	jobs := map[string]*computetest.FakeGitCiJobRun{}
	for _, run := range self.ci(ctx, t, pull.Repository, pull.Head) {
		if run.Event != "pull_request" {
			continue
		}
		for _, job := range run.Jobs {
			name := job.Job
			if name == "checks" {
				name = strings.TrimSuffix(filepath.Base(run.Workflow), ".yml")
			}
			jobs[name] = job
		}
	}
	return jobs
}

// A job's notes, each "path:line title: message" at its level.
func tmplChecksNotes(job *computetest.FakeGitCiJobRun) []string {
	notes := []string{}
	if job != nil {
		for _, note := range job.Annotations {
			notes = append(notes, fmt.Sprintf("%s %s:%d %s: %s", note.Level, note.Path, note.StartLine, note.Title, note.Message))
		}
	}
	return notes
}

// Cleo's pull request: her clone of main, her change pushed on a branch of her own, and the request. An empty text
// deletes its file.
func (self *tmplChecksWorld) propose(ctx context.Context, t testing.TB, repository, title string, files map[string]string) *computetest.FakeGitPull {
	t.Helper()
	self.changes++
	branch := fmt.Sprintf("cleo/%d", self.changes)
	dir, err := self.cleo.Clone(ctx, repository, fmt.Sprintf("change-%d", self.changes))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.cleo.Git(ctx, dir, "checkout", "--quiet", "-b", branch); err != nil {
		t.Fatal(err)
	}
	files = maps.Clone(files)
	for name, text := range files {
		if text == "" {
			delete(files, name)
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := self.cleo.Commit(ctx, dir, title, files); err != nil {
		t.Fatal(err)
	}
	if _, err := self.cleo.Git(ctx, dir, "push", "--quiet", "origin", branch); err != nil {
		t.Fatal(err)
	}
	pull, err := self.git.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: repository, Author: tmplChecksCleo, Title: title, Head: branch})
	if err != nil {
		t.Fatal(err)
	}
	return pull
}

// Adds a commit to Cleo's branch and pushes it.
func (self *tmplChecksWorld) amend(ctx context.Context, t testing.TB, pull *computetest.FakeGitPull, title string, files map[string]string) {
	t.Helper()
	dir := "change-" + strings.TrimPrefix(pull.Head, "cleo/")
	if _, err := self.cleo.Commit(ctx, dir, title, files); err != nil {
		t.Fatal(err)
	}
	if _, err := self.cleo.Git(ctx, dir, "push", "--quiet", "origin", pull.Head); err != nil {
		t.Fatal(err)
	}
}

// Dana's commit on main at the host's site.
func (self *tmplChecksWorld) commit(ctx context.Context, t testing.TB, repository, message string, files map[string]string) {
	t.Helper()
	if _, err := self.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: repository, Branch: "main", Author: tmplChecksDana, Message: message, Files: files}); err != nil {
		t.Fatal(err)
	}
}

// The main branch's files.
func (self *tmplChecksWorld) files(ctx context.Context, t testing.TB, repository string) map[string]string {
	t.Helper()
	files, err := self.git.Files(ctx, repository, "main")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Moves every device to the next time the trigger is due, once build1 waits for exactly that time, and answers when
// count runs in all have ended there.
func (self *tmplChecksWorld) runDue(ctx context.Context, t testing.TB, trigger string, count int) {
	t.Helper()
	parsed, err := sidecar.ParseProgramTrigger(trigger, "UTC", nil)
	if err != nil {
		t.Fatal(err)
	}
	due, ok := parsed.Next(self.calendar.Now())
	if !ok {
		t.Fatalf("%q is never due", trigger)
	}
	// build1 waits for that time, or says why it never will
	for {
		pending, added := self.calendar.long.WatchTimers()
		if slices.ContainsFunc(pending, due.Equal) {
			break
		}
		words, refused := self.reports.words()
		if refused {
			t.Fatalf("%s gave up a schedule before %s:\n%s", tmplChecksRunner, due.UTC(), words)
		}
		select {
		case <-added:
		case <-self.reports.noticed:
		case <-ctx.Done():
			t.Fatalf("%s waits for %v, not for %s: %v\n%s", tmplChecksRunner, pending, due.UTC(), ctx.Err(), words)
		}
	}
	self.calendar.expire(ctx, t, due)
	self.host.awaitEnded(ctx, count, func() string {
		words, _ := self.reports.words()
		return words
	})
}

// The schedule as Dana's app shows it, once its last run came to outcome. That run may be a first run that has only begun,
// so this waits as long as for any run.
func (self *tmplChecksWorld) awaitOutcome(ctx context.Context, t testing.TB, program sidecar.Id, outcome string) {
	t.Helper()
	last := ""
	defer func() {
		if t.Failed() {
			words, _ := self.reports.words()
			t.Logf("the last run shows as %q, and %s reported:\n%s", last, tmplChecksRunner, words)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, cmp.Or(self.runWait, tmplChecksRunWait), "the run to show as "+outcome, func(context.Context) (bool, error) {
		raw, err := self.laptop.app.Programs().Show(program.String())
		if err != nil {
			return false, err
		}
		page := &sidecar.ProgramPage{}
		if err := json.Unmarshal([]byte(raw), page); err != nil {
			return false, err
		}
		if page.Schedule != nil {
			last = page.Schedule.LastOutcome
		}
		return last == outcome, nil
	})
}

// The program's checks as Dana's app shows them.
func (self *tmplChecksWorld) checks(t testing.TB, program sidecar.Id) *sidecar.ProgramTemplateChecksView {
	t.Helper()
	raw, err := self.laptop.app.Programs().TemplateChecks(program.String())
	self.shows(tmplLaptop, tmplChecksPage, raw)
	return userReviewJson[sidecar.ProgramTemplateChecksView](t, raw, err)
}

// One check's row, or nil.
func tmplChecksRow(view *sidecar.ProgramTemplateChecksView, tool string) *sidecar.ProgramTemplateCheckView {
	for i := range view.Rows {
		if view.Rows[i].Tool == tool {
			return &view.Rows[i]
		}
	}
	return nil
}
