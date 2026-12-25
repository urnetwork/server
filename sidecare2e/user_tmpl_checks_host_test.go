//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the template checks of TMPL-6 to TMPL-10 run on: a deployment's half of a template
// (sidecar.ProgramTemplateProvider), for which the product has an interface and no implementation. It reads Dana's
// repositories at the fake git host, fetches each tool from a registry of its own, runs the release's commands on a
// real checkout, pushes an approved install with Dana's git and opens its pull request, and keeps a run's result
// private. The tools are testdata/tmplchecks/tool.py, one program that answers as each tool does.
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmplChecksDana   = "dana"
	tmplChecksCleo   = "cleo"
	tmplChecksRunner = "build1"
	tmplChecksModel  = "local-qwen-off"
	// What one attempt spends of a run's budget.
	tmplChecksAttemptNanoUsd = 200_000_000
	tmplChecksAttemptTurns   = 10
)

//go:embed testdata/tmplchecks/tool.py
var tmplChecksTool string

// A tool's released artifact: the body under a header that names it.
func tmplChecksArtifact(tool, version string) []byte {
	return fmt.Appendf(nil, "#!/usr/bin/env -S python3 -I -B\nTOOL, VERSION = %q, %q\n%s", tool, version, tmplChecksTool)
}

// One command the checks ran, with all it was given.
type tmplChecksCommand struct {
	Repository string
	// "install" or "run".
	Phase  string
	Check  sidecar.ProgramTemplateCheck
	Sha256 sidecar.ProgramSha256
	Env    map[string]string
	Exit   int
	// What it printed, or the report it wrote instead.
	Output string
	// How many tools its checkout had fetched by then.
	Fetched int
}

// A scheduled run's private result, with what its checks first printed.
type tmplChecksRun struct {
	Target   sidecar.ProgramTemplateCheckout
	Review   sidecar.ProgramTemplateRunReview
	Findings map[string][]tmplChecksPlace
}

// Where a finding is and what its tool says of it.
type tmplChecksPlace struct {
	Place, Message string
}

// An agent's work on one attempt: the tree it leaves of the one it is given.
type tmplChecksFix func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error)

// See the file header. Safe for concurrent use.
type tmplChecksHost struct {
	t   testing.TB
	git *computetest.FakeGitHost
	// Dana's own git, which an approved install pushes with.
	person *computetest.FakeGitClient
	dir    string
	// Where the CI runner finds the released tools.
	ci string
	// The product's own provider serves the devices, and nothing here does.
	own bool
	// The connection a run's branch leaves by. Nil is none, and its work stays here.
	link *tmplDeliveryLink
	// The model Dana pays for, on each of her devices. Nil is none.
	paid *tmplPaidModel

	stateLock sync.Mutex
	model     string
	runner    sidecar.Id
	pins      map[string]sidecar.ProgramSha256
	registry  map[string][]byte
	// Commands the enclave's image lacks.
	missing map[string]bool
	// Files the checks of a repository's install leave in its checkout, beside those prepared there.
	leaves map[string]map[string]string
	// Reads of one commit, by repository and commit.
	trees    map[string]map[string]string
	receipts map[sidecar.Id]*sidecar.ProgramTemplateResult
	// The runs of the schedules that were installs, with why each stopped one did, and a channel that is closed and
	// replaced whenever one ends.
	installs map[sidecar.Id]string
	received chan struct{}
	parked   []*sidecar.ProgramTemplateDelivery
	commands []*tmplChecksCommand
	runs     []*tmplChecksRun
	pulls    []*computetest.FakeGitPull
	// Scheduled runs that ended, whatever they came to.
	ended int
	// Closed and replaced whenever a run ends.
	wake chan struct{}
	// The agent's work on one attempt, given what the run hands it and the tree it starts from.
	fix tmplChecksFix
	// The agents of single programs, each in place of fix, by the program's repository and template.
	fixers   map[[2]string]tmplChecksFix
	requests []sidecar.ProgramTemplateFixRequest
	// What the worker measures of a finished attempt, and the tests of it that fail on the base. Nil measures nothing.
	finish  func(ctx context.Context, run *tmplChecksChecker, base, candidate map[string]string) (sidecar.ProgramTemplateFinishEvidence, error)
	witness func(ctx context.Context, run *tmplChecksChecker, base, candidate map[string]string) (map[string]bool, error)
	// The reviewer's word on finished work, and all it was shown, under stateLock. Nil passes everything.
	judge  func(work *sidecar.ProgramTemplateReviewWork) sidecar.HarnessReviewVerdict
	judged []*sidecar.ProgramTemplateReviewWork
	// The enclave's last evaluation of a rule. Nil is none.
	report func(sidecar.ProgramTemplateReadScope) *sidecar.ProgramTemplateReportEvidence
	// What the drafts of a rule cost with a drafting model. Nil offers no drafts.
	quote func(model string) (sidecar.ProgramTemplateDraftQuote, error)

	// How the model is served, for a release that measured it so, under stateLock. The zero value is no measured way.
	cell sidecar.ProgramTemplateCell
}

// A host of templates over the Git host, with nothing installed.
func newTmplChecksHost(t testing.TB, git *computetest.FakeGitHost, person *computetest.FakeGitClient) *tmplChecksHost {
	t.Helper()
	self := &tmplChecksHost{t: t, git: git, person: person, dir: t.TempDir(), model: tmplChecksModel,
		pins: map[string]sidecar.ProgramSha256{}, registry: map[string][]byte{}, missing: map[string]bool{}, leaves: map[string]map[string]string{}, fixers: map[[2]string]tmplChecksFix{}, trees: map[string]map[string]string{},
		receipts: map[sidecar.Id]*sidecar.ProgramTemplateResult{}, received: make(chan struct{}), installs: map[sidecar.Id]string{}, wake: make(chan struct{})}
	return self
}

// Publishes the tools a preview has no checksum for, each "tool@version", with its true artifact, and records what the
// release records of it.
func (self *tmplChecksHost) release(keys ...string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, key := range keys {
		at := strings.LastIndex(key, "@")
		artifact := tmplChecksArtifact(key[:at], key[at+1:])
		self.pins[key], self.registry[key] = sha256.Sum256(artifact), artifact
	}
}

// Serves artifact for the tool from now on. The release's checksum stays.
func (self *tmplChecksHost) serve(tool, version string, artifact []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.registry[tool+"@"+version] = artifact
}

// The main branch of repository and its files.
func (self *tmplChecksHost) tree(ctx context.Context, repository string) (string, map[string]string, error) {
	head, err := self.git.Head(ctx, repository, "main")
	if err != nil {
		return "", nil, err
	}
	key := repository + "@" + head
	self.stateLock.Lock()
	files := self.trees[key]
	self.stateLock.Unlock()
	if files == nil {
		if files, err = self.git.Files(ctx, repository, head); err != nil {
			return "", nil, err
		}
		self.stateLock.Lock()
		self.trees[key] = files
		self.stateLock.Unlock()
	}
	return head, maps.Clone(files), nil
}

// The offer of one read. Its revision is the digest of the rest, so a change to any of it is another offer.
func (self *tmplChecksHost) offer(ctx context.Context, owner sidecar.ProgramTemplateOwner, repository, task string) (*sidecar.ProgramTemplateOffer, error) {
	head, files, err := self.tree(ctx, repository)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	offer := &sidecar.ProgramTemplateOffer{Owner: owner, Repository: repository, Task: task, RunnerId: self.runner, Runner: tmplChecksRunner,
		Base: head, Files: files, Model: self.model, Cell: self.cell, Zone: "UTC", CreatePriceNanoUsd: 24_000_000, Hosted: true, Actions: true,
		ToolPins: maps.Clone(self.pins)}
	self.link.offer(offer)
	raw, err := json.Marshal(offer)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	offer.Revision, err = sidecar.IdFromBytes(digest[:16])
	return offer, err
}

// Serves the model as cell says from now on.
func (self *tmplChecksHost) serveModel(cell sidecar.ProgramTemplateCell) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cell = cell
}

// Every command run so far in a phase, or in both for "".
func (self *tmplChecksHost) ran(repository, phase string) []*tmplChecksCommand {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.DeleteFunc(slices.Clone(self.commands), func(command *tmplChecksCommand) bool {
		return command.Repository != repository || phase != "" && command.Phase != phase
	})
}

// The runs kept so far.
func (self *tmplChecksHost) kept() []*tmplChecksRun {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.runs)
}

// Waits until count scheduled runs have ended, or says what the runner reported in their place. A wait shorter than
// tmplChecksRunWait was cut off by the end of the case's or of the whole test's own time, not by a run that is too slow.
func (self *tmplChecksHost) awaitEnded(ctx context.Context, count int, reported func() string) {
	self.t.Helper()
	began := time.Now()
	ctx, cancel := context.WithTimeout(ctx, tmplChecksRunWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		ended, wake := self.ended, self.wake
		self.stateLock.Unlock()
		if count <= ended {
			return
		}
		select {
		case <-wake:
		case <-ctx.Done():
			self.t.Fatalf("%d of %d scheduled runs ended in %s: %v\n%s", ended, count, time.Since(began).Round(time.Second), ctx.Err(), reported())
		}
	}
}

// What each attempt was given so far.
func (self *tmplChecksHost) asked() []sidecar.ProgramTemplateFixRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.requests)
}

// The environment of a program in the enclave or on a CI runner: its connections leave through the git host's proxy,
// which reaches that host alone and records every other name a program asks for.
func (self *tmplChecksHost) reach() []string {
	return []string{"LC_ALL=C", "HTTPS_PROXY=" + self.git.ProxyUrl(), "https_proxy=" + self.git.ProxyUrl(), "SSL_CERT_FILE=" + self.git.CaFile()}
}

// Every name a program asked the proxy for that is not the git host's.
func (self *tmplChecksHost) strangers() []string {
	names := []string{}
	for _, dial := range self.git.Dials() {
		if dial.Refused {
			names = append(names, dial.Address)
		}
	}
	return names
}

// The command each tool is run by.
var tmplChecksPrograms = map[string]string{
	"golangci-lint": "golangci-lint", "gofumpt": "gofumpt", "staticcheck": "staticcheck", "deadcode": "deadcode", "Go": "go",
	"Biome": "biome", "Prettier": "prettier", "ESLint": "eslint", "TypeScript": "tsc", "dependency-cruiser": "depcruise", "knip": "knip", "Vitest": "vitest", "StrykerJS": "stryker",
	"Ruff": "ruff", "basedpyright": "basedpyright", "import-linter": "lint-imports", "vulture": "vulture", "pytest": "pytest",
	"cargo-nextest": "cargo", "SwiftFormat": "swiftformat", "SwiftLint": "swiftlint", "ktfmt": "ktfmt", "detekt": "detekt",
}

// Puts every released tool that has a command of its own in dir, for a CI runner whose lockfile installed it. Clippy,
// rustfmt and cargo-deny are cargo's, and typescript-eslint, nolintlint and depguard are part of the tool that runs them.
func (self *tmplChecksHost) equip(dir string) {
	self.t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	write := func(name string, data []byte) {
		// a job of an earlier merge may be running the one there
		next := filepath.Join(dir, "."+name)
		if err := errors.Join(os.WriteFile(next, data, 0o755), os.Rename(next, filepath.Join(dir, name))); err != nil {
			self.t.Fatal(err)
		}
	}
	// uv run --locked <command>: the locked environment's own program
	write("uv", []byte("#!/bin/sh\nshift 2\nexec \"$@\"\n"))
	for key, artifact := range self.registry {
		if name := tmplChecksPrograms[key[:strings.LastIndex(key, "@")]]; name != "" {
			write(name, artifact)
		}
	}
}

// One device's side of the host. See sidecar.ProgramTemplateProvider.
type tmplChecksProvider struct {
	// The device launches no enclave here.
	sidecar.EnclaveProvisionSource
	host   *tmplChecksHost
	device sidecar.Id
}

// Offers the host's templates.
func (self *tmplChecksProvider) TemplateOffer(ctx context.Context, owner sidecar.ProgramTemplateOwner, repository, task string) (*sidecar.ProgramTemplateOffer, error) {
	return self.host.offer(ctx, owner, repository, task)
}

// The receipt of the template installed as program and schedule.
func (self *tmplChecksProvider) TemplateInstalled(ctx context.Context, owner sidecar.ProgramTemplateOwner, revision sidecar.Id, repository string, program, schedule sidecar.Id, release string) (*sidecar.ProgramTemplateResult, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	for _, receipt := range self.host.receipts {
		if receipt.Program == program && receipt.Schedule == schedule {
			result := *receipt
			return &result, ctx.Err()
		}
	}
	return nil, sidecar.ErrProgramTemplateUnavailable
}

// The enclave does an install once its approval stands. Every other device waits for that one's end.
func (self *tmplChecksProvider) OpenTemplateInstall(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateInstaller, error) {
	if self.device != checkout.Scope.RunnerId {
		return &tmplChecksInstallView{tmplChecksInstaller: &tmplChecksInstaller{tmplChecksGuest: &tmplChecksGuest{host: self.host, target: checkout, phase: "install"}}}, ctx.Err()
	}
	guest, err := self.host.open(ctx, checkout, "install")
	if err != nil {
		return nil, err
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.installs[templateFirstRun(checkout.InstallEntryId)] = ""
	return &tmplChecksInstaller{tmplChecksGuest: guest}, nil
}

// Checks the run's tree out, and answers who checks it.
func (self *tmplChecksProvider) OpenTemplateRun(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateChecker, error) {
	guest, err := self.host.open(ctx, checkout, "run")
	if err != nil {
		return nil, err
	}
	return self.host.link.checker(&tmplChecksChecker{tmplChecksGuest: guest, limit: 1_000_000_000, turns: 40, findings: map[string][]tmplChecksPlace{}}), nil
}

// The private checks of the program's last run, for the member who holds its current version.
func (self *tmplChecksProvider) ReadTemplateChecks(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateCheckEvidence, error) {
	evidence := &sidecar.ProgramTemplateCheckEvidence{Scope: scope, Checks: map[string]sidecar.ProgramTemplateCheckDetail{}}
	for _, run := range slices.Backward(self.host.kept()) {
		if run.Target.Scope.ProgramId != scope.ProgramId || run.Target.ReleaseSha256 != scope.ReleaseSha256 {
			continue
		}
		places := map[string]int{}
		for _, finding := range run.Review.Findings {
			detail, ok := evidence.Checks[finding.Rule]
			if !ok {
				detail = sidecar.ProgramTemplateCheckDetail{Revision: run.Review.Revisions[finding.Rule], Fixed: map[sidecar.Id]bool{}, NanoUsd: 1_000_000, Eligible: true}
			}
			at := tmplChecksPlace{Place: run.Target.Scope.Repository, Message: finding.Rule}
			if seen := places[finding.Rule]; seen < len(run.Findings[finding.Rule]) {
				at = run.Findings[finding.Rule][seen]
			}
			places[finding.Rule]++
			detail.Findings = append(detail.Findings, sidecar.ProgramTemplateFinding{Id: finding.FindingId, Rule: finding.Rule, Place: at.Place, Message: at.Message})
			detail.Fixed[finding.FindingId] = finding.Fixed
			evidence.Checks[finding.Rule] = detail
		}
		break
	}
	return evidence, ctx.Err()
}

// See sidecar.ProgramTemplateReportReader.
func (self *tmplChecksProvider) ReadTemplateReport(ctx context.Context, scope sidecar.ProgramTemplateReadScope) (*sidecar.ProgramTemplateReportEvidence, error) {
	if self.host.report == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return self.host.report(scope), ctx.Err()
}

// The price of an eval suite's drafts, which the product asks for by this method's name.
func (self *tmplChecksProvider) TemplateQuote(ctx context.Context, owner sidecar.ProgramTemplateOwner, revision sidecar.Id, task, model string) (sidecar.ProgramTemplateDraftQuote, error) {
	if self.host.quote == nil {
		return sidecar.ProgramTemplateDraftQuote{}, sidecar.ErrProgramTemplateUnavailable
	}
	return self.host.quote(model)
}

// One checkout in the enclave, and the tools it fetched. The product uses it serially.
type tmplChecksGuest struct {
	host   *tmplChecksHost
	target sidecar.ProgramTemplateCheckout
	phase  string
	dir    string
	base   map[string]string
	tools  map[string]string
	closed bool
	// How often each command ran on each tree, by the digest of both. Guarded by the host's stateLock.
	ran map[[32]byte]int
}

// A checkout of the repository at the commit the installer was let into, for one phase of its work.
func (self *tmplChecksHost) open(ctx context.Context, target sidecar.ProgramTemplateCheckout, phase string) (*tmplChecksGuest, error) {
	head, files, err := self.tree(ctx, target.Scope.Repository)
	if err != nil {
		return nil, err
	}
	if head != target.Scope.Base {
		return nil, sidecar.ErrProgramStandingNotCovered
	}
	dir, err := os.MkdirTemp(self.dir, phase+"-")
	if err != nil {
		return nil, err
	}
	return &tmplChecksGuest{host: self, target: target, phase: phase, dir: dir, base: files, tools: map[string]string{}}, nil
}

// Holds that the checkout is open and that its base is still where main stands.
func (self *tmplChecksGuest) Current(ctx context.Context, target sidecar.ProgramTemplateCheckout) error {
	if self.closed || target != self.target {
		return sidecar.ErrProgramStandingNotCovered
	}
	head, err := self.host.git.Head(ctx, target.Scope.Repository, "main")
	if err != nil {
		return err
	}
	if head != target.Scope.Base {
		return sidecar.ErrProgramStandingNotCovered
	}
	return ctx.Err()
}

// Removes the checkout.
func (self *tmplChecksGuest) Close() error {
	self.closed = true
	return os.RemoveAll(self.dir)
}

// Fetches a tool from the registry. What runs later is this copy, whose bytes the product compares with the pin.
func (self *tmplChecksGuest) Tool(ctx context.Context, tool, version string) (io.ReadCloser, sidecar.ProgramSha256, error) {
	key := tool + "@" + version
	self.host.stateLock.Lock()
	artifact, pin := self.host.registry[key], self.host.pins[key]
	self.host.stateLock.Unlock()
	if artifact == nil {
		return nil, sidecar.ProgramSha256{}, sidecar.ErrProgramTemplateUnavailable
	}
	file := filepath.Join(self.dir, fmt.Sprintf("tool-%d.py", len(self.tools)))
	if err := os.WriteFile(file, artifact, 0o600); err != nil {
		return nil, sidecar.ProgramSha256{}, err
	}
	self.tools[key] = file
	return io.NopCloser(bytes.NewReader(artifact)), pin, ctx.Err()
}

// The file a check's tool writes its report to instead of its output, or "".
func tmplChecksReport(check sidecar.ProgramTemplateCheck) string {
	switch check.Tool {
	case "StrykerJS":
		return "reports/mutation/mutation.json"
	case "Gradle":
		return "build/test-results/test/TEST-suite.xml"
	}
	for i, word := range check.Command {
		switch {
		case word == "--xunit-output" && i+1 < len(check.Command):
			return check.Command[i+1]
		case strings.HasPrefix(word, "--output="):
			return strings.TrimPrefix(word, "--output=")
		case word == "--report" && i+1 < len(check.Command):
			return strings.TrimPrefix(check.Command[i+1], "sarif:")
		case strings.HasPrefix(word, "--junitxml="):
			return strings.TrimPrefix(word, "--junitxml=")
		case word == "nextest":
			return "target/nextest/ci/junit.xml"
		}
	}
	return ""
}

// Runs one check's command on a fresh copy of tree, under the environment the product gave it and nothing of this
// process's own.
func (self *tmplChecksGuest) run(ctx context.Context, tree map[string]string, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, env map[string]string) ([]byte, int, error) {
	argv := check.Command
	self.host.stateLock.Lock()
	missing := self.host.missing[argv[0]]
	self.host.stateLock.Unlock()
	if missing {
		return nil, 0, &exec.Error{Name: argv[0], Err: exec.ErrNotFound}
	}
	if argv[0] == "uv" {
		argv = argv[3:]
	}
	root, err := os.MkdirTemp(self.dir, "tree-")
	if err != nil {
		return nil, 0, err
	}
	for name, text := range tree {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(text), 0o644)); err != nil {
			return nil, 0, err
		}
	}
	command := exec.CommandContext(ctx, "python3", append([]string{"-I", "-B", self.tools[check.Tool+"@"+check.Version]}, argv[1:]...)...)
	command.Dir = root
	// which run of this very command on this very tree it is, for a test that fails one of several
	again, err := json.Marshal([]any{check.Command, tree, env})
	if err != nil {
		return nil, 0, err
	}
	self.host.stateLock.Lock()
	if self.ran == nil {
		self.ran = map[[32]byte]int{}
	}
	self.ran[sha256.Sum256(again)]++
	command.Env = append(self.host.reach(), "PATH=/usr/bin:/bin", "HOME="+self.dir, "UR_RUN="+strconv.Itoa(self.ran[sha256.Sum256(again)]))
	self.host.stateLock.Unlock()
	for _, name := range slices.Sorted(maps.Keys(env)) {
		command.Env = append(command.Env, name+"="+env[name])
	}
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, 0, err
	}
	if 0 < stderr.Len() {
		// the tools print there only when they are wrong themselves
		return nil, 0, fmt.Errorf("the fixture's %s: %s", check.Tool, stderr.Bytes())
	}
	code, output := command.ProcessState.ExitCode(), stdout.Bytes()
	var unreported error
	if report := tmplChecksReport(check); report != "" {
		output, unreported = os.ReadFile(filepath.Join(root, filepath.FromSlash(report)))
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.commands = append(self.host.commands, &tmplChecksCommand{Repository: self.target.Scope.Repository, Phase: self.phase, Check: check, Sha256: pin, Env: maps.Clone(env),
		Exit: code, Output: string(output), Fetched: len(self.tools)})
	return output, code, unreported
}

// One approved installation. See sidecar.ProgramTemplateInstaller.
type tmplChecksInstaller struct {
	*tmplChecksGuest
	planned map[string]string
}

// What this install delivered, nil before.
func (self *tmplChecksInstaller) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	if receipt := self.host.receipts[self.target.InstallEntryId]; receipt != nil {
		result := *receipt
		return &result, ctx.Err()
	}
	return nil, ctx.Err()
}

// See tmplChecksProvider.OpenTemplateInstall. It has no checkout.
type tmplChecksInstallView struct {
	*tmplChecksInstaller
}

// See sidecar.ProgramTemplateInstaller. An install that stopped answers why, as the product's own view of one does.
func (self *tmplChecksInstallView) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	ctx, cancel := context.WithTimeout(ctx, tmplChecksRunWait)
	defer cancel()
	for {
		self.host.stateLock.Lock()
		received, stopped := self.host.received, self.host.installs[templateFirstRun(self.target.InstallEntryId)]
		self.host.stateLock.Unlock()
		if receipt, err := self.tmplChecksInstaller.Receipt(ctx); err != nil || receipt != nil {
			return receipt, err
		}
		if stopped != "" {
			return nil, fmt.Errorf("%w: %s", sidecar.ErrProgramTemplateInstallStopped, stopped)
		}
		select {
		case <-received:
		case <-ctx.Done():
			return nil, fmt.Errorf("%s left no receipt of the install on %s: %w", tmplChecksRunner, self.target.Scope.Repository, ctx.Err())
		}
	}
}

// Whether a schedule's ended run was an install, whose end the other devices then hear of.
func (self *tmplChecksHost) installed(result *sidecar.ProgramScheduleResult, err error) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.installs[result.RunId]; !ok {
		return false
	}
	if result.Outcome != sidecar.ProgramScheduleCompleted {
		self.installs[result.RunId] = fmt.Sprintf("%s: %v", result.Outcome, err)
	}
	close(self.received)
	self.received = make(chan struct{})
	return true
}

// Keeps the files for the checks.
func (self *tmplChecksInstaller) Prepare(ctx context.Context, files map[string]string) error {
	self.planned = maps.Clone(files)
	return ctx.Err()
}

// Runs a check on the base with the prepared files in it.
func (self *tmplChecksInstaller) Check(ctx context.Context, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, env map[string]string) ([]byte, int, error) {
	tree := maps.Clone(self.base)
	maps.Copy(tree, self.planned)
	return self.run(ctx, tree, check, pin, env)
}

// Each check has a copy of its own, so the checkout holds what was prepared, and what the case says the checks left.
func (self *tmplChecksInstaller) Changes(ctx context.Context) (map[string]string, error) {
	changed := maps.Clone(self.planned)
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	maps.Copy(changed, self.host.leaves[self.target.Scope.Repository])
	return changed, ctx.Err()
}

// Pushes the reviewed branch and opens its draft pull request, or keeps a parked delivery here, and records the
// receipt.
func (self *tmplChecksInstaller) Commit(ctx context.Context, target sidecar.ProgramTemplateCheckout, delivery *sidecar.ProgramTemplateDelivery) error {
	if delivery.Parked {
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
		self.host.parked = append(self.host.parked, delivery)
	} else if link := self.host.link; link != nil && target.Scope.Repository == link.unhosted {
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
		link.installs = append(link.installs, delivery)
	} else {
		if err := self.host.push(ctx, target.Scope.Repository, target.Scope.Base, delivery); err != nil {
			return err
		}
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
	}
	result := delivery.Result
	self.host.receipts[target.InstallEntryId] = &result
	close(self.host.received)
	self.host.received = make(chan struct{})
	return nil
}

// Pushes a template's delivery as a branch on top of base.
func (self *tmplChecksHost) push(ctx context.Context, repository, base string, delivery *sidecar.ProgramTemplateDelivery) error {
	dir, err := os.MkdirTemp(self.dir, "push-")
	if err != nil {
		return err
	}
	clone := filepath.Join(dir, "clone")
	if _, err := self.person.Clone(ctx, repository, clone); err != nil {
		return err
	}
	if _, err := self.person.Git(ctx, clone, "checkout", "--quiet", "-b", delivery.Branch, base); err != nil {
		return err
	}
	if _, err := self.person.Commit(ctx, clone, delivery.Title, delivery.Files); err != nil {
		return err
	}
	if _, err := self.person.Git(ctx, clone, "push", "--quiet", "origin", "HEAD:refs/heads/"+delivery.Branch); err != nil {
		return err
	}
	pull, err := self.git.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: repository, Author: tmplChecksDana, Title: delivery.Title, Body: delivery.Body, Head: delivery.Branch, Draft: delivery.Draft})
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.pulls = append(self.pulls, pull)
	return nil
}

// The pull requests approved installs opened, in order.
func (self *tmplChecksHost) opened() []*computetest.FakeGitPull {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.pulls)
}

// One scheduled run. See sidecar.ProgramTemplateChecker.
type tmplChecksChecker struct {
	*tmplChecksGuest
	limit     uint64
	turns     int
	candidate map[string]string
	findings  map[string][]tmplChecksPlace
}

// The run's base, with its target's own template and model.
func (self *tmplChecksChecker) Base(ctx context.Context) (*sidecar.ProgramTemplateRunBase, error) {
	self.host.stateLock.Lock()
	cell := self.host.cell
	self.host.stateLock.Unlock()
	cell.Template, cell.Manifest, cell.Model = self.target.Template, self.target.ReleaseSha256, self.target.Scope.Model
	return &sidecar.ProgramTemplateRunBase{Scope: self.target.Scope, Files: maps.Clone(self.base), Cell: cell}, ctx.Err()
}

// The run's own limits.
func (self *tmplChecksChecker) Meter(ctx context.Context) (uint64, int, error) {
	return self.limit, self.turns, ctx.Err()
}

// Runs a check, and keeps what it found while there is no candidate.
func (self *tmplChecksChecker) CheckTree(ctx context.Context, tree map[string]string, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, env map[string]string) ([]byte, int, error) {
	data, exit, err := self.run(ctx, tree, check, pin, env)
	if err == nil && self.candidate == nil {
		self.note(check, data)
	}
	return data, exit, err
}

// Keeps where each of the base's findings is and what its tool says of it, by the check it counts for, in the tool's
// order.
func (self *tmplChecksChecker) note(check sidecar.ProgramTemplateCheck, data []byte) {
	rule := check.Language + "/" + check.Tool
	if check.When != "" {
		rule += "/" + check.When
	}
	add := func(rule, file string, line int, message string) {
		self.findings[rule] = append(self.findings[rule], tmplChecksPlace{Place: fmt.Sprintf("%s:%d", file, line), Message: message})
	}
	switch check.Reader {
	case "golangci":
		report := struct {
			Issues []struct {
				FromLinter, Text string
				Pos              struct {
					Filename string
					Line     int
				}
			}
		}{}
		json.Unmarshal(data, &report)
		for _, issue := range report.Issues {
			// a check of one linter alone counts for that check, as the product counts it
			name := rule
			if issue.FromLinter != check.Tool {
				name += "/" + issue.FromLinter
			}
			add(name, issue.Pos.Filename, issue.Pos.Line, issue.Text)
		}
	case "json":
		report := []struct {
			Code, Message, Filename string
			Location                struct{ Row int }
		}{}
		json.Unmarshal(data, &report)
		for _, issue := range report {
			add(rule, issue.Filename, issue.Location.Row, issue.Code+" "+issue.Message)
		}
	case "biome":
		report := struct {
			Diagnostics []struct {
				Category, Message string
				Location          struct {
					Path  string
					Start struct{ Line int }
				}
			}
		}{}
		json.Unmarshal(data, &report)
		for _, issue := range report.Diagnostics {
			add(rule, issue.Location.Path, issue.Location.Start.Line, issue.Category+" "+issue.Message)
		}
	case "gremlins":
		report := struct {
			Files []struct {
				File_name string
				Mutations []struct {
					Type, Status string
					Line         int
				}
			}
		}{}
		json.Unmarshal(data, &report)
		for _, file := range report.Files {
			for _, mutation := range file.Mutations {
				if mutation.Status == "LIVED" {
					add(rule, file.File_name, mutation.Line, "No test sees this change: "+mutation.Type)
				}
			}
		}
	}
}

// Spends one attempt's share of the run's budget on the agent's work.
func (self *tmplChecksChecker) Fix(ctx context.Context, request sidecar.ProgramTemplateFixRequest) (map[string]string, error) {
	self.host.stateLock.Lock()
	fix := self.host.fix
	if own := self.host.fixers[[2]string{self.target.Scope.Repository, self.target.Template}]; own != nil {
		fix = own
	}
	self.host.requests = append(self.host.requests, request)
	// each attempt's runs are counted for themselves, so that a test which fails one of several fails it every time
	self.ran = nil
	self.host.stateLock.Unlock()
	if fix == nil {
		return nil, errors.New("no agent works on this run")
	}
	tree := self.candidate
	if tree == nil {
		tree = self.base
	}
	candidate, err := fix(ctx, request, maps.Clone(tree))
	if err != nil {
		return nil, err
	}
	self.limit -= tmplChecksAttemptNanoUsd
	self.turns -= tmplChecksAttemptTurns
	self.candidate = candidate
	return maps.Clone(candidate), nil
}

// The run is over, whatever it came to.
func (self *tmplChecksChecker) Close() error {
	defer func() {
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
		self.host.ended++
		close(self.host.wake)
		self.host.wake = make(chan struct{})
	}()
	return self.tmplChecksGuest.Close()
}

// What the case's witness says, or that no test failed before the fix.
func (self *tmplChecksChecker) RegressionFailures(ctx context.Context, base, candidate map[string]string) (map[string]bool, error) {
	if self.host.witness != nil {
		return self.host.witness(ctx, self, base, candidate)
	}
	// no test here failed before a fix
	return map[string]bool{}, ctx.Err()
}

// What the case says proves the work, or nothing.
func (self *tmplChecksChecker) FinishEvidence(ctx context.Context, base, candidate map[string]string) (sidecar.ProgramTemplateFinishEvidence, error) {
	if self.host.finish != nil {
		return self.host.finish(ctx, self, base, candidate)
	}
	return sidecar.ProgramTemplateFinishEvidence{}, ctx.Err()
}

// The model of a stand-in's reviewer.
const tmplChecksReviewer = "synthetic-reviewer"

// A reviewer's verdict: reason is why it fails, and an empty one passes.
func tmplChecksVerdict(reason string) sidecar.HarnessReviewVerdict {
	const criterion = "The change does what its findings ask"
	verdict := sidecar.HarnessReviewVerdict{Pass: reason == "", Severity: "none", Criteria: []string{criterion}, Reasons: []sidecar.HarnessReviewReason{}}
	if reason != "" {
		verdict.Severity = "major"
		verdict.Reasons = append(verdict.Reasons, sidecar.HarnessReviewReason{Criterion: criterion, Finding: reason, Evidence: "the diff"})
	}
	return verdict
}

// See sidecar.ProgramTemplateWorkReviewer. The runner decides when it is asked and what a fail means.
func (self *tmplChecksChecker) ReviewWork(ctx context.Context, work *sidecar.ProgramTemplateReviewWork) (*sidecar.HarnessReview, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.judged = append(self.host.judged, work)
	verdict := tmplChecksVerdict("")
	if self.host.judge != nil {
		verdict = self.host.judge(work)
	}
	return &sidecar.HarnessReview{Model: tmplChecksReviewer, Verdict: verdict}, ctx.Err()
}

// Keeps the run's review and findings for the case to read.
func (self *tmplChecksChecker) Retain(ctx context.Context, target sidecar.ProgramTemplateCheckout, review *sidecar.ProgramTemplateRunReview) error {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.runs = append(self.host.runs, &tmplChecksRun{Target: target, Review: *review, Findings: maps.Clone(self.findings)})
	return ctx.Err()
}
