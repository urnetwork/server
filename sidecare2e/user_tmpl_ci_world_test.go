//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of TMPL-11 to TMPL-14: Dana's laptop and phone, her real agents' enclave at the stock broker, a git host
// with her organization's repositories, and the stock `ur` on both devices.
//
// The stand-ins are the git host, the tools a template's checks run (testdata/tmpl/ci.py), and the deployment's half of
// a template, tmplCiEnclave: its reader of a repository and the worker that checks one out in the enclave. The product
// has sidecar.ProgramTemplateProvider for that half and no implementation. What the worker is told to run, what its
// tools' reports mean, what is written and what is delivered are the product's own.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

//go:embed testdata/tmpl/ci.py
var tmplCiScript []byte

const (
	tmplCiModel  = "local-qwen-off"
	tmplCiRunner = "build"
	// What the terminal asks under the preview.
	tmplCiQuestion = "File this template, its schedule and first run for approval?"
)

// The names the checks call their tools by.
var tmplCiPrograms = []string{"uv", "cargo", "gremlins", "go", "deadcode", "knip", "vitest", "stryker", "gradle", "staticcheck", "golangci-lint", "date"}

// The tools the deployment holds, at the versions whose licences and checksums it verified. A release that names
// another can't be installed from here.
var tmplCiInventory = []string{
	"Go@1.27.5", "Vitest@5.1.2", "pytest@9.2.0", "cargo-nextest@0.9.152", "Gradle@9.9.3",
	"Gremlins@0.8.0", "StrykerJS@10.1.1", "Cosmic Ray@8.9.0", "cargo-mutants@27.1.0", "PIT@1.30.2",
	"rapid@1.3.0", "fast-check@4.11.0", "Hypothesis@6.170.35", "proptest@1.12.0", "Kotest@6.2.7",
	"deadcode@0.53.0", "go fix@1.27.5", "knip@6.54.0", "vulture@2.16", "cargo-shear@1.14.1", "Clippy@1.100.1", "cargo-semver-checks@0.52.0",
	"go fuzz@1.27.5", "Atheris@3.1.0", "staticcheck@2026.2.2", "unparam@2.15.0", "go mod tidy@1.27.5",
}

// Where a tool leaves its report, for those that print none.
var tmplCiReports = map[string]string{
	"pytest": "tests.xml", "Hypothesis": "tests.xml",
	"cargo-nextest": "target/nextest/ci/junit.xml", "proptest": "target/nextest/ci/junit.xml",
	"Gradle": "build/test-results/test/TEST-schedule.xml", "Kotest": "build/test-results/test/TEST-schedule.xml",
	"Gremlins": "mutants.json", "cargo-mutants": "mutants.out/outcomes.json", "PIT": "build/reports/pitest/mutations.xml", "StrykerJS": "reports/mutation/mutation.json",
}

// The world of the templates that work in a CI enclave: Dana's laptop and phone, the git host and the enclave.
type tmplCiWorld struct {
	*computeEnclaveWorld
	laptop, phone *enclaveSponsor
	desk, pocket  *userReviewTerminal
	runner        sidecar.EnclaveLifecycleTarget
	git           *computetest.FakeGitHost
	enclave       *tmplCiEnclave
	// The PATH of a runner and of the enclave: the pinned tools first.
	path string
	// The case's shared close.
	closing *caseClose
	// The repositories Dana installed a template on, in order.
	installs []string
	// Runs while an install of hers waits for the phone's answer.
	asked func()
}

// Runs the case called name, its id first, in that world, in a process of its own, and ends it in the shared close. No
// hosted service may come to hold any of private's values.
func runTmplCi(t *testing.T, name string, private map[string]string, body func(ctx context.Context, t testing.TB, world *tmplCiWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	qualification := qualifyUserReview(t, name, 1)
	// the child has the world, and the parent nothing to close
	if os.Getenv(computeBudgetChildEnv) == strconv.Itoa(os.Getppid()) {
		caseId, _, _ := strings.Cut(name, " ")
		closing := newCaseClose(t, caseId, nil)
		closing.leaveOut("the case launches one enclave, whose cost ENC-1 reads, and asks no model", sidecartest.CaseCheckMoney)
	}
	directory := userReviewRuntimeDirectory(t)
	ran := false
	runComputeEnclaveTest(t, nil, func(ctx context.Context, enclaves *computeEnclaveWorld) {
		ran = true
		world := newTmplCiWorld(ctx, enclaves, directory)
		world.asked = sync.OnceFunc(func() { qualification.checkpoint(enclaves.t, enclaves.World) })
		body(ctx, enclaves.t, world)
		world.closes(ctx, private)
		qualification.finish(enclaves.t)
	})
	if !ran && !t.Failed() {
		qualification.ranInChild()
	}
}

// The case's last step, while Dana's devices are open: each install opened its one pull request, which her phone approved,
// and no service holds private's texts.
func (self *tmplCiWorld) closes(ctx context.Context, private map[string]string) {
	t := self.t
	t.Helper()
	self.closing.Effects().Read(tmplDelivery, func(context.Context) ([]string, error) {
		titles := []string{}
		for _, repository := range slices.Compact(slices.Sorted(slices.Values(self.installs))) {
			pulls, err := self.git.Pulls(repository)
			if err != nil {
				return nil, err
			}
			for _, pull := range pulls {
				if strings.HasPrefix(pull.Head, "ur/") {
					titles = append(titles, repository+": "+pull.Title)
				}
			}
		}
		return titles, nil
	})
	laptop, phone := self.laptop.device, self.phone.device
	vault, _ := awaitMemberVault(ctx, t, laptop)
	names := map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: tmplLaptop, phone.Sidecar().Identity().SidecarId: tmplPhone}
	// her phone approved the enclave's launch too
	tmplRecord(self.closing, "Dana's vault", vault, names, slices.Repeat(tmplApproved, 1+len(self.installs)), self.laptop.record, self.phone.record)
	for kind, text := range private {
		if kind != "repository" {
			self.closing.settings.Privacy.UnshownKindReasons[kind] = "it stays in the repository and in its CI jobs' logs, on Dana's git host and her enclave, and her devices show the files' names"
		}
		self.closing.Plant(self.closing.currentCapture(), kind, text)
	}
	// the enclave enrolled by a key api made for it, which stands in the answer that made it and the request that spent it,
	// and which the close holds to a spent one where api keeps the answer
	capture := self.closing.currentCapture()
	if err := errors.Join(
		capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api response body"),
		capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api request body"),
	); err != nil {
		t.Fatal(err)
	}
	self.closing.finish(ctx, t)
}

// Dana's laptop and phone, the git host and the enclave her templates run in.
func newTmplCiWorld(ctx context.Context, enclaves *computeEnclaveWorld, directory string) *tmplCiWorld {
	t := enclaves.t
	t.Helper()
	family := computetest.ScriptedManifestModel("qwen")
	family.Family = "qwen"
	engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{family}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
	self := &tmplCiWorld{computeEnclaveWorld: enclaves, closing: caseCloseRunning.Load()}
	self.laptop, self.phone = enclaves.addSponsor(ctx, "dana-checks")
	for _, sponsor := range []*enclaveSponsor{self.laptop, self.phone} {
		if err := sponsor.record.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		userProgramHarness(t, sponsor.device.Sidecar(), engine)
	}
	self.laptop.acknowledge(ctx)
	self.runner = self.laptop.mustLaunch(ctx, self.laptop.newSpec(tmplCiRunner))

	tools := t.TempDir()
	script := filepath.Join(tools, "ci.py")
	if err := os.WriteFile(script, tmplCiScript, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range tmplCiPrograms {
		if err := os.WriteFile(filepath.Join(tools, name), fmt.Appendf(nil, "#!/bin/sh\nexec python3 -I -B %s %s \"$@\"\n", script, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// what StrykerJS runs on
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("a CI runner has Node.js: %v", err)
	}
	if err := os.Symlink(node, filepath.Join(tools, "node")); err != nil {
		t.Fatal(err)
	}
	// what a template's own script runs in
	if err := os.Symlink("/bin/sh", filepath.Join(tools, "sh")); err != nil {
		t.Fatal(err)
	}
	self.path = tools + ":/usr/local/bin:/usr/bin:/bin"

	self.git = newWorldGitHost(t, nil, "dana", "cleo")
	if err := self.git.AddAccount(&computetest.FakeGitAccountArgs{Login: "acme", Organization: true, Owners: []string{"dana"}}); err != nil {
		t.Fatal(err)
	}
	client := newWorldGitClient(t, self.git, "dana", []string{"contents:write", "pull_requests:write", "workflows:write"})
	self.enclave = &tmplCiEnclave{world: self, client: client, receipts: map[sidecar.Id]*sidecar.ProgramTemplateResult{},
		deliveries: map[string]*sidecar.ProgramTemplateDelivery{}, ran: map[string][]string{}}
	self.laptop.templates, self.phone.templates = self.enclave, self.enclave
	self.desk = newUserReviewTerminal(t, ctx, directory, "laptop", self.laptop.device.Sidecar())
	self.pocket = newUserReviewTerminal(t, ctx, directory, "phone", self.phone.device.Sidecar())
	for device, terminal := range map[string]*userReviewTerminal{tmplLaptop: self.desk, tmplPhone: self.pocket} {
		terminal.printed = func(typed, output string) { self.closing.Screens().Showed("Dana's "+device, "ur "+typed, output) }
	}
	return self
}

// Adds a private repository of the organization that Cleo may write to. Its CI runs each job's own steps.
func (self *tmplCiWorld) addRepository(ctx context.Context, name string, files map[string]string, modes map[string]string) string {
	t := self.t
	t.Helper()
	if err := self.git.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "acme", Name: name, Private: true, Files: files, Modes: modes,
		Collaborators: map[string]computetest.FakeGitRole{"cleo": computetest.FakeGitRoleWrite}}); err != nil {
		t.Fatal(err)
	}
	return "acme/" + name
}

// What a runner does with a job: its own steps, with the pinned tools on its PATH.
func (self *tmplCiWorld) shell() computetest.FakeGitCiScript {
	return computetest.FakeGitCiShell(&computetest.FakeGitCiShellArgs{Env: []string{"PATH=" + self.path}})
}

// Dana installs template in repository from her terminal. It waits for her other device, she approves it there, and
// asking again finishes the one install.
func (self *tmplCiWorld) install(ctx context.Context, template, repository string) *sidecar.ProgramTemplateResult {
	t := self.t
	t.Helper()
	command := []string{"program", "new", "--template=" + template, "--repo=" + repository}
	branches, err := self.git.Branches(ctx, repository)
	if err != nil {
		t.Fatal(err)
	}
	output := self.desk.confirm(t, ctx, tmplCiQuestion, "y", command...)
	waiting := regexp.MustCompile(`Waiting for approval ([0-9a-f-]{36})`).FindStringSubmatch(output)
	if waiting == nil {
		t.Fatalf("the install of %s did not wait for approval:\n%s", template, output)
	}
	if after, err := self.git.Branches(ctx, repository); err != nil || !maps.Equal(after, branches) {
		t.Fatalf("%s changed %s before Dana approved it: %v, %v", template, repository, after, err)
	}
	id, err := sidecar.ParseId(waiting[1])
	if err != nil {
		t.Fatal(err)
	}
	self.approve(ctx, id, repository)
	output = self.desk.confirm(t, ctx, tmplCiQuestion, "y", command...)
	installed := regexp.MustCompile(`Program ([0-9a-f-]{36}), branch (\S+)`).FindStringSubmatch(output)
	if installed == nil {
		t.Fatalf("the approved install of %s did not finish:\n%s", template, output)
	}
	program, err := sidecar.ParseId(installed[1])
	if err != nil {
		t.Fatal(err)
	}
	result := self.enclave.receiptOf(program)
	if result == nil || result.Branch != installed[2] || result.Branch != "ur/"+template+"/install" || result.Parked || !result.Draft {
		t.Fatalf("the install of %s left %+v and said:\n%s", template, result, output)
	}
	self.installs = append(self.installs, repository)
	self.closing.Effects().Did(tmplDelivery, repository+": "+self.pull(repository, result.Branch).Title)
	self.closing.Screens().Says("Dana's "+tmplPhone, "ur approve "+id.String(), repository)
	self.closing.Screens().Says("Dana's "+tmplLaptop, "ur "+strings.Join(command, " "), installed[0])
	return result
}

// Dana reads the standing approval on her phone and answers yes.
func (self *tmplCiWorld) approve(ctx context.Context, id sidecar.Id, shown string) {
	t := self.t
	t.Helper()
	if err := flushCaseRecord(ctx, self.laptop.record); err != nil {
		t.Fatal(err)
	}
	self.asked()
	awaitPassiveVaultT3(t, ctx, "the standing approval on Dana's phone", func(ctx context.Context) (bool, error) {
		return strings.Contains(self.pocket.run(t, ctx, "approve"), id.String()), nil
	})
	self.pocket.confirm(t, ctx, shown, "y", "approve", id.String())
	if err := flushCaseRecord(ctx, self.phone.record); err != nil {
		t.Fatal(err)
	}
	if err := self.laptop.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	decision, err := self.laptop.record.Approvals().Decision(ctx, id)
	if err != nil || decision == nil {
		t.Fatalf("the laptop has no decision of %s: %v", id, err)
	}
}

// The one open pull request from branch, as the git host holds it.
func (self *tmplCiWorld) pull(repository, branch string) *computetest.FakeGitPull {
	t := self.t
	t.Helper()
	pulls, err := self.git.Pulls(repository)
	if err != nil {
		t.Fatal(err)
	}
	var found *computetest.FakeGitPull
	for _, pull := range pulls {
		if pull.Head != branch || !pull.Open {
			continue
		}
		if found != nil {
			t.Fatalf("%s has two open pull requests from %s", repository, branch)
		}
		found = pull
	}
	if found == nil {
		t.Fatalf("%s has no open pull request from %s", repository, branch)
	}
	return found
}

// Dana reviews the install's draft and merges it.
func (self *tmplCiWorld) merge(ctx context.Context, repository, branch string) {
	t := self.t
	t.Helper()
	pull := self.pull(repository, branch)
	if !pull.Draft || pull.Author != "dana" {
		t.Fatalf("the install's pull request: %+v", pull)
	}
	if _, err := self.git.AwaitCi(ctx, repository, branch); err != nil {
		t.Fatal(err)
	}
	if err := self.git.SetPullDraft(repository, pull.Number, "dana", false); err != nil {
		t.Fatal(err)
	}
	if _, err := self.git.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: repository, Number: pull.Number, Login: "dana"}); err != nil {
		t.Fatal(err)
	}
}

// Cleo opens a pull request with those files on a branch of her own, and its CI runs to its end.
func (self *tmplCiWorld) change(ctx context.Context, repository, branch string, files map[string]string, removes ...string) (*computetest.FakeGitPull, map[string]*computetest.FakeGitCiJobRun) {
	t := self.t
	t.Helper()
	if _, err := self.git.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: repository, Branch: branch, Author: "cleo", Message: "Change " + branch, Files: files, Removes: removes}); err != nil {
		t.Fatal(err)
	}
	pull, err := self.git.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: repository, Author: "cleo", Title: "Change " + branch, Head: branch})
	if err != nil {
		t.Fatal(err)
	}
	return pull, self.jobs(ctx, repository, branch)
}

// Every job of the pull request's runs on branch's commit, by its id.
func (self *tmplCiWorld) jobs(ctx context.Context, repository, branch string) map[string]*computetest.FakeGitCiJobRun {
	t := self.t
	t.Helper()
	runs, err := self.git.AwaitCi(ctx, repository, branch)
	if err != nil {
		t.Fatal(err)
	}
	jobs := map[string]*computetest.FakeGitCiJobRun{}
	for _, run := range runs {
		// a push to the branch runs the template's own workflow over the whole repository too
		if run.Event != computetest.FakeGitCiPullRequest {
			continue
		}
		for _, job := range run.Jobs {
			if jobs[job.Job] != nil {
				t.Fatalf("%s ran %s twice on %s", repository, job.Job, branch)
			}
			jobs[job.Job] = job
		}
	}
	return jobs
}

// The messages a job noted at level, in order.
func tmplCiNotes(job *computetest.FakeGitCiJobRun, level string) []string {
	var notes []string
	if job != nil {
		for _, note := range job.Annotations {
			if note.Level == level {
				notes = append(notes, note.Message)
			}
		}
	}
	return notes
}

// The deployment's reader of a repository, and its worker in the enclave. One serves both of Dana's devices.
type tmplCiEnclave struct {
	world  *tmplCiWorld
	client *computetest.FakeGitClient

	// One delivery at a time, whole for whoever asks for its receipt. It is taken before stateLock, which nothing holds
	// while git runs.
	deliveryLock sync.Mutex

	stateLock  sync.Mutex
	receipts   map[sidecar.Id]*sidecar.ProgramTemplateResult
	deliveries map[string]*sidecar.ProgramTemplateDelivery
	// The command lines run for each template, in order, and those run with no deadline.
	ran     map[string][]string
	endless []string
	// What the enclave holds of the last run, for the device that reads it.
	checks func(sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateCheckEvidence
}

// The bytes of a tool the inventory holds: the script that answers for it, under its name and version.
func tmplCiArtifact(key string) []byte {
	return append([]byte("# "+key+"\n"), tmplCiScript...)
}

// The delivery of the program made from a template, or nil.
func (self *tmplCiEnclave) receiptOf(program sidecar.Id) *sidecar.ProgramTemplateResult {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, receipt := range self.receipts {
		if receipt.Program == program {
			result := *receipt
			return &result
		}
	}
	return nil
}

// The delivery of the install that entry started, or nil.
func (self *tmplCiEnclave) receiptOfInstall(entry sidecar.Id) *sidecar.ProgramTemplateResult {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if receipt := self.receipts[entry]; receipt != nil {
		result := *receipt
		return &result
	}
	return nil
}

// The delivery of the install in repository, or nil.
func (self *tmplCiEnclave) receiptFor(repository string) *sidecar.ProgramTemplateResult {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for key, delivery := range self.deliveries {
		if strings.HasPrefix(key, repository+" ") {
			result := delivery.Result
			return &result
		}
	}
	return nil
}

// Every command line that ran with nothing to end it.
func (self *tmplCiEnclave) unbounded() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.endless)
}

// Every command line the enclave ran for template.
func (self *tmplCiEnclave) commands(template string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.ran[template])
}

// See sidecar.ProgramTemplateProvider. The revision is the digest of the rest, so any change makes another.
func (self *tmplCiEnclave) TemplateOffer(ctx context.Context, owner sidecar.ProgramTemplateOwner, repository, task string) (*sidecar.ProgramTemplateOffer, error) {
	files, err := self.world.git.Files(ctx, repository, "main")
	if err != nil {
		return nil, errors.Join(sidecar.ErrProgramTemplateUnavailable, err)
	}
	base, err := self.world.git.Head(ctx, repository, "main")
	if err != nil {
		return nil, err
	}
	pins := map[string]sidecar.ProgramSha256{}
	for _, key := range tmplCiInventory {
		pins[key] = sha256.Sum256(tmplCiArtifact(key))
	}
	offer := &sidecar.ProgramTemplateOffer{Owner: owner, Repository: repository, Task: task, RunnerId: self.world.runner.SidecarId, Runner: tmplCiRunner,
		Base: base, Files: files, Model: tmplCiModel, Zone: "UTC", CreatePriceNanoUsd: uint64(enclaveWorldHourNanoUsd), Hosted: true, Actions: true, ToolPins: pins}
	raw, err := json.Marshal(offer)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	if offer.Revision, err = sidecar.IdFromBytes(digest[:16]); err != nil {
		return nil, err
	}
	return offer, ctx.Err()
}

// The receipt of an install, by the program and schedule it installed.
func (self *tmplCiEnclave) TemplateInstalled(ctx context.Context, owner sidecar.ProgramTemplateOwner, revision sidecar.Id, repository string, program, schedule sidecar.Id, release string) (*sidecar.ProgramTemplateResult, error) {
	receipt := self.receiptOf(program)
	if receipt == nil || receipt.Schedule != schedule {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return receipt, ctx.Err()
}

// Clones the repository at the approved base into a folder of this install alone.
func (self *tmplCiEnclave) OpenTemplateInstall(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateInstaller, error) {
	if checkout.Scope.RunnerId != self.world.runner.SidecarId || checkout.InstallEntryId == (sidecar.Id{}) || checkout.Scope.RunId != (sidecar.Id{}) {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	tree := filepath.Join(self.world.t.TempDir(), "tree")
	if output, err := self.client.Git(ctx, "", "clone", "--quiet", self.world.git.CloneUrl(checkout.Scope.Repository), tree); err != nil {
		return nil, fmt.Errorf("clone: %w: %s", err, output)
	}
	if output, err := self.client.Git(ctx, tree, "checkout", "--quiet", "--detach", checkout.Scope.Base); err != nil {
		return nil, fmt.Errorf("check out the approved base: %w: %s", err, output)
	}
	return &tmplCiInstaller{enclave: self, checkout: checkout, tree: tree}, nil
}

// Nothing is due in this world. The weekly runs are in user_tmpl_weekly_world_test.go's.
func (self *tmplCiEnclave) OpenTemplateRun(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateChecker, error) {
	return nil, sidecar.ErrProgramTemplateUnavailable
}

// See sidecar.ProgramTemplateCheckReader.
func (self *tmplCiEnclave) ReadTemplateChecks(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateCheckEvidence, error) {
	if self.checks == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.checks(scope), ctx.Err()
}

// See sidecar.ProgramTemplateReportReader. TMPL-15 has the world of user_tmpl_checks_world_test.go.
func (self *tmplCiEnclave) ReadTemplateReport(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
	return nil, sidecar.ErrProgramTemplateUnavailable
}

// One install's checkout in the enclave.
type tmplCiInstaller struct {
	enclave  *tmplCiEnclave
	checkout sidecar.ProgramTemplateCheckout
	tree     string
	closed   bool
}

// See sidecar.ProgramTemplateGuest.
func (self *tmplCiInstaller) Current(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) error {
	if self.closed || checkout != self.checkout {
		return sidecar.ErrProgramTemplateUnavailable
	}
	return ctx.Err()
}

// A stand-in for the tool, if the inventory has it.
func (self *tmplCiInstaller) Tool(ctx context.Context, tool, version string) (io.ReadCloser, sidecar.ProgramSha256, error) {
	key := tool + "@" + version
	if !slices.Contains(tmplCiInventory, key) {
		return nil, sidecar.ProgramSha256{}, sidecar.ErrProgramTemplateUnavailable
	}
	data := tmplCiArtifact(key)
	return io.NopCloser(bytes.NewReader(data)), sha256.Sum256(data), ctx.Err()
}

// The tree stays for the case to read.
func (self *tmplCiInstaller) Close() error {
	self.closed = true
	return nil
}

// See sidecar.ProgramTemplateInstaller.
func (self *tmplCiInstaller) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	self.enclave.deliveryLock.Lock()
	defer self.enclave.deliveryLock.Unlock()
	return self.enclave.receiptOfInstall(self.checkout.InstallEntryId), ctx.Err()
}

// Writes the files into the install's tree.
func (self *tmplCiInstaller) Prepare(ctx context.Context, files map[string]string) error {
	for name, content := range files {
		path := filepath.Join(self.tree, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Runs one check in a copy of the checkout, so a report a tool leaves is no change of the template's, with nothing in
// its environment but the check's own.
func (self *tmplCiInstaller) Check(ctx context.Context, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, environment map[string]string) ([]byte, int, error) {
	if pin != sha256.Sum256(tmplCiArtifact(check.Tool+"@"+check.Version)) {
		return nil, 0, sidecar.ErrProgramTemplateUnavailable
	}
	line := strings.Join(check.Command, " ")
	func() {
		self.enclave.stateLock.Lock()
		defer self.enclave.stateLock.Unlock()
		self.enclave.ran[self.checkout.Template] = append(self.enclave.ran[self.checkout.Template], line)
		if _, ok := ctx.Deadline(); !ok {
			self.enclave.endless = append(self.enclave.endless, line)
		}
	}()
	scratch := filepath.Join(self.enclave.world.t.TempDir(), "check")
	if err := os.CopyFS(scratch, os.DirFS(self.tree)); err != nil {
		return nil, 0, err
	}
	program := check.Command[0]
	if strings.HasPrefix(program, "./") {
		program = filepath.Join(scratch, program)
	} else {
		program = filepath.Join(filepath.SplitList(self.enclave.world.path)[0], program)
	}
	command := exec.CommandContext(ctx, program, check.Command[1:]...)
	command.Dir, command.Env = scratch, []string{"PATH=" + self.enclave.world.path, "HOME=" + scratch}
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		command.Env = append(command.Env, name+"="+environment[name])
	}
	var printed, complaints bytes.Buffer
	command.Stdout, command.Stderr = &printed, &complaints
	err := command.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, 0, fmt.Errorf("%s: %w: %s", check.Tool, err, complaints.String())
	}
	output := printed.Bytes()
	if report := tmplCiReports[check.Tool]; report != "" {
		if output, err = os.ReadFile(filepath.Join(scratch, filepath.FromSlash(report))); err != nil {
			return nil, 0, fmt.Errorf("%s left no report: %w: %s", check.Tool, err, complaints.String())
		}
	}
	return output, command.ProcessState.ExitCode(), nil
}

// The files the installer changed in its tree, with their text.
func (self *tmplCiInstaller) Changes(ctx context.Context) (map[string]string, error) {
	output, err := self.enclave.client.Git(ctx, self.tree, "status", "--porcelain", "--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for line := range strings.Lines(output) {
		// the client trims the first line's leading space with the rest of its output
		_, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			return nil, fmt.Errorf("git status printed %q", line)
		}
		content, err := os.ReadFile(filepath.Join(self.tree, filepath.FromSlash(strings.TrimSpace(name))))
		if err != nil {
			return nil, err
		}
		files[strings.TrimSpace(name)] = string(content)
	}
	return files, ctx.Err()
}

// Pushes the delivery's branch with Dana's connection and opens its pull request, once for an entry.
func (self *tmplCiInstaller) Commit(ctx context.Context, checkout sidecar.ProgramTemplateCheckout, delivery *sidecar.ProgramTemplateDelivery) error {
	self.enclave.deliveryLock.Lock()
	defer self.enclave.deliveryLock.Unlock()
	if checkout != self.checkout || self.enclave.receiptOfInstall(checkout.InstallEntryId) != nil {
		return sidecar.ErrProgramTemplateUnavailable
	}
	if !delivery.Parked {
		if _, err := self.enclave.client.Commit(ctx, self.tree, delivery.Title, delivery.Files); err != nil {
			return err
		}
		if output, err := self.enclave.client.Git(ctx, self.tree, "push", "--quiet", "origin", "HEAD:refs/heads/"+delivery.Branch); err != nil {
			return fmt.Errorf("push %s: %w: %s", delivery.Branch, err, output)
		}
		if _, err := self.enclave.world.git.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: checkout.Scope.Repository, Author: "dana",
			Title: delivery.Title, Head: delivery.Branch, Draft: delivery.Draft}); err != nil {
			return err
		}
	}
	result, held := delivery.Result, *delivery
	held.Files = maps.Clone(delivery.Files)
	self.enclave.stateLock.Lock()
	defer self.enclave.stateLock.Unlock()
	self.enclave.receipts[checkout.InstallEntryId] = &result
	self.enclave.deliveries[checkout.Scope.Repository+" "+delivery.Branch] = &held
	return nil
}
