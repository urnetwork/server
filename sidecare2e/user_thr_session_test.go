//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's Claude Code sessions as THR-10 and THR-11 record them: one in each repository on her laptop, which takes the
// runs a Finish sends it, does them with her own git, and asks her before any command its hook does not allow. No
// release carries a Finish into a live session, so the test plays the sessions and the product does the rest.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thrSessionTerms = "harness:claude"
	// what a session checks its work with: the repository's own tests, whose exit status counts the failures
	thrSessionCheck = "sh test.sh"
	// how long one repository's checks wait for another's to run beside them
	thrSessionMeets = time.Minute
	// For a run in a session to finish. It asks before and after each command whether the session still stands, which its
	// host answers for one run at a time and from the store: some thousand reads a run.
	thrSessionFinishes = 2 * time.Minute
)

// The repositories' tests: every file that still says TODO fails one.
var thrSessionTests = map[string]string{"test.sh": "failed=0\nfor file in *.txt; do\n  if grep -q TODO \"$file\"; then failed=$((failed + 1)); fi\ndone\nexit $failed\n"}

// Opens the recorded harness's path before the world starts, as a release that ships it would hold it.
func openThrSessionPath(t testing.TB) {
	t.Helper()
	sidecar.OpenAttachedReleaseForTest(t, userPar12Commit, userPar12Hooks([]*userPar12Harness{userPar12Claude})...)
}

// The sessions of one laptop.
type thrSessions struct {
	desk *thrDesk
	host *sidecar.AttachedHarnessHost
	// how her devices name the laptop
	laptop string

	stateLock sync.Mutex
	// by the repository each works in
	open map[string]*thrSession
}

// One session, and what it did.
type thrSession struct {
	desk       *thrDesk
	id         string
	repository string
	// What holds the session at the laptop's host, for as long as it is open.
	relay *sidecar.AttachedHarnessRelay
	// owner/name at the host
	fullName string
	pulls    bool
	// How it resolves a conflict: the files it writes.
	resolve map[string]string
	// Runs before each check, to hold it.
	checking func(ctx context.Context, run *sidecar.RecordedFinishRun) error

	stateLock sync.Mutex
	done      []string
}

// Has Dana accept what Claude Code reads, before anything else of the case acknowledges a disclosure, and sets the
// laptop up to take a session. It opens none.
func newThrSessions(ctx context.Context, t testing.TB, desk *thrDesk) *thrSessions {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			desk.logLaptop(t)
		}
	})
	desk.nameDevices(ctx, thr4Laptop, thr4Phone)
	laptop, phone := desk.desk.core, desk.phone.app.Core()
	policies, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := policies.NewPolicy(1)
	policy.Disclosures = append(policy.Disclosures, policies.Disclosure(thrSessionTerms, 1, policies.Start()))
	signed, err := policies.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, core := range []*sidecar.Sidecar{laptop, phone} {
		device, err := policies.NewDevice(&computetest.FakePolicyDeviceArgs{Clock: sidecar.RealClock{}, Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatal(err)
		}
	}
	// the app takes her yes only to a text it has shown her
	if notice := safetyRouteView(t, desk.phone.app, thrSessionTerms); !notice.Asks || notice.Summary == "" {
		t.Fatalf("the phone's notice for Claude Code: %+v", notice)
	}
	if err := desk.phone.app.AckDisclosure(thrSessionTerms); err != nil {
		t.Fatalf("accept what Claude Code reads on the phone: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the acceptance on the laptop", func(ctx context.Context) (bool, error) {
		if err := desk.phoneRecord.Flush(ctx); err != nil {
			return false, err
		}
		list, err := laptop.ComputeDisclosures(ctx, "en")
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool { return view.Id == thrSessionTerms && view.Covered }), nil
	})

	agents := userBotAgentsClient(t, desk.desk.device)
	me, err := agents.RegisterMe(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, desk.World, desk.network, me.AgentsRepoId, me.InboxRepoId)
	registration, err := agents.Register(ctx, &sidecar.AgentRegisterArgs{Name: userPar12Claude.binary, Harness: userPar12Claude.binary, Model: "recorded"})
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, desk.World, desk.network, registration.InboxRepoId)
	// the person's own agent and Claude Code
	desk.closing.registered(userToolLaptop, userToolLaptop)
	desk.sessions = &thrSessions{desk: desk, laptop: thr4Laptop, open: map[string]*thrSession{}}
	return desk.sessions
}

// Shows what the laptop logged of its threads and approvals. A Finish goes on after the call that confirmed it, so what
// ended it early is said there alone.
func (self *thrDesk) logLaptop(t testing.TB) {
	t.Helper()
	for _, line := range self.World.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+self.desk.device.Name) {
		if text := string(line); strings.HasPrefix(text, "[harness]") || strings.HasPrefix(text, "[approval]") {
			t.Logf("the laptop logged %s", text)
		}
	}
}

// Dana starts Claude Code in a repository and leaves it at its prompt. pulls says whether its host takes pull requests.
func (self *thrSessions) start(ctx context.Context, t testing.TB, repository string, fullName string, pulls bool) *thrSession {
	t.Helper()
	laptop := self.desk.desk.core
	if self.host == nil {
		host, err := laptop.NewAttachedHarnessHost()
		if err != nil {
			t.Fatal(err)
		}
		if err := host.BindQueue(sidecar.NewHarnessSessionQueue(nil)); err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallRecordedFinishForTest(self.desk.desk.harness, host, self); err != nil {
			t.Fatal(err)
		}
		self.host = host
	}
	session := &thrSession{desk: self.desk, id: "claude-in-" + filepath.Base(repository), repository: repository, fullName: fullName, pulls: pulls}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the session in %s last did %q", repository, session.take())
		}
	})
	self.stateLock.Lock()
	self.open[repository] = session
	pid := 500 + len(self.open)
	self.stateLock.Unlock()

	network := laptop.Identity().NetworkId
	process := sidecar.ProcessIdentity{Pid: pid, StartMillis: 91}
	relay := &sidecar.AttachedHarnessRelay{NetworkId: network, Binary: userPar12Claude.binary, Agent: userPar12Claude.binary, Client: userPar12Claude.client,
		Version: userPar12Claude.version, Process: process, Current: func() bool { return true }}
	hook := sidecar.AttachedHarnessHook{NetworkId: network, Process: process, Binary: userPar12Claude.binary, Version: userPar12Claude.version,
		Session: session.id, Project: filepath.Base(repository), Directory: repository, Permission: "ask", Model: "recorded", Effort: "high",
		RecordStart: func(context.Context, sidecar.AttachedTaskOrigin) error { return nil }, Start: true, Paths: []string{"hook"}}
	session.relay = relay
	if err := self.host.Observe(ctx, relay, &hook); err != nil {
		t.Fatalf("start Claude Code in %s: %v", repository, err)
	}
	idle := hook
	idle.Start, idle.Paths, idle.Idle = false, nil, true
	if err := self.host.Observe(ctx, relay, &idle); err != nil {
		t.Fatalf("leave Claude Code in %s at its prompt: %v", repository, err)
	}
	return session
}

// Dana quits Claude Code in every repository, which gives back the runs the laptop held for it.
func (self *thrSessions) quit(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	sessions := slices.Collect(maps.Values(self.open))
	self.stateLock.Unlock()
	for _, session := range sessions {
		if err := self.host.CloseRelay(ctx, session.relay); err != nil {
			t.Errorf("quit Claude Code in %s: %v", session.repository, err)
		}
	}
}

// The session that works in a repository.
func (self *thrSessions) of(repository string) (*thrSession, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	session := self.open[repository]
	if session == nil {
		return nil, fmt.Errorf("no session is open in %s", repository)
	}
	return session, nil
}

// The commit the host has a branch at, "" for a branch it has not.
func (self *thrSession) tip(ctx context.Context, branch string) (string, error) {
	commit, err := self.desk.host.Head(ctx, self.fullName, branch)
	if errors.Is(err, computetest.ErrFakeGitArgs) {
		return "", nil
	}
	return commit, err
}

// See sidecar.RecordedFinishSession. The reads the preview and each command make.
func (self *thrSessions) Inspect(ctx context.Context, repository string, branch string) (*sidecar.RecordedFinishSite, error) {
	session, err := self.of(repository)
	if err != nil {
		return nil, err
	}
	site := &sidecar.RecordedFinishSite{Target: "main", Remote: "origin", Destination: self.desk.host.CloneUrl(session.fullName),
		CanOpenPull: session.pulls, Checks: []string{thrSessionCheck}}
	if site.TargetTip, err = session.tip(ctx, site.Target); err != nil {
		return nil, err
	}
	if site.BranchTip, err = session.tip(ctx, branch); err != nil {
		return nil, err
	}
	pulls, err := self.desk.host.Pulls(session.fullName)
	if err != nil {
		return nil, err
	}
	for _, pull := range pulls {
		if pull.Merged {
			site.MergedPulls = append(site.MergedPulls, pull.HeadCommit)
		}
	}
	return site, nil
}

// Adds what the session did, in order.
func (self *thrSession) did(format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.done = append(self.done, fmt.Sprintf(format, args...))
}

// What the session did since the last call.
func (self *thrSession) take() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	done := self.done
	self.done = nil
	return done
}

// Runs one command as Claude Code does: its hook allowed it, or Dana says yes at the prompt.
func (self *thrSession) command(ctx context.Context, argv []string, allowed bool) error {
	how := "asked"
	if allowed {
		how = "allowed"
	}
	self.did("%s %s", how, strings.Join(argv, " "))
	_, err := self.desk.git.Git(ctx, self.repository, argv[1:]...)
	return err
}

// See sidecar.RecordedFinishSession.
func (self *thrSessions) Start(ctx context.Context, run *sidecar.RecordedFinishRun) error {
	session, err := self.of(run.Step.Repository)
	if err != nil {
		return err
	}
	if run.Session != session.id {
		return fmt.Errorf("the run in %s went to %s", run.Step.Repository, run.Session)
	}
	session.did("start %s", run.Step.Branch)
	at, err := self.desk.git.Git(ctx, session.repository, "symbolic-ref", "--short", "HEAD")
	if err != nil || at == run.Step.Branch {
		return err
	}
	// the preview names no command for this, so it is Dana's to allow
	return session.command(ctx, []string{"git", "switch", run.Step.Branch}, false)
}

// See sidecar.RecordedFinishSession.
func (self *thrSessions) Command(ctx context.Context, run *sidecar.RecordedFinishRun, argv []string, allowed bool) error {
	session, err := self.of(run.Step.Repository)
	if err != nil {
		return err
	}
	failed := session.command(ctx, argv, allowed)
	if failed == nil || !run.Step.Conflict || argv[1] != "merge" {
		return failed
	}
	unmerged, err := self.desk.git.Git(ctx, session.repository, "diff", "--name-only", "--diff-filter=U")
	if err != nil || unmerged == "" {
		return errors.Join(failed, err)
	}
	names := []string{}
	for _, name := range strings.Split(unmerged, "\n") {
		text, found := session.resolve[name]
		if !found {
			return fmt.Errorf("the session has no resolution of %s: %w", name, failed)
		}
		if err := os.WriteFile(filepath.Join(session.repository, name), []byte(text), 0o644); err != nil {
			return err
		}
		names = append(names, name)
	}
	if err := session.command(ctx, append([]string{"git", "add", "--"}, names...), false); err != nil {
		return err
	}
	return session.command(ctx, []string{"git", "commit", "--no-edit"}, false)
}

// See sidecar.RecordedFinishSession. Dana said yes to the commit that holds it.
func (self *thrSessions) Resolution(ctx context.Context, run *sidecar.RecordedFinishRun, commit string) error {
	session, err := self.of(run.Step.Repository)
	if err != nil {
		return err
	}
	if tip, err := self.desk.git.Git(ctx, session.repository, "rev-parse", "refs/heads/"+run.Step.Branch); err != nil || tip != commit {
		return fmt.Errorf("the resolution is %s, not %s: %w", tip, commit, err)
	}
	return nil
}

// See sidecar.RecordedFinishSession.
func (self *thrSessions) Check(ctx context.Context, run *sidecar.RecordedFinishRun) (int, error) {
	session, err := self.of(run.Step.Repository)
	if err != nil {
		return 0, err
	}
	if session.checking != nil {
		if err := session.checking(ctx, run); err != nil {
			return 0, err
		}
	}
	command := exec.CommandContext(ctx, "sh", "test.sh")
	command.Dir = session.repository
	output, err := command.CombinedOutput()
	exit := &exec.ExitError{}
	if err != nil && !errors.As(err, &exit) {
		return 0, fmt.Errorf("%s: %w: %s", thrSessionCheck, err, output)
	}
	session.did("check %d", command.ProcessState.ExitCode())
	return command.ProcessState.ExitCode(), nil
}

// See sidecar.RecordedFinishSession.
func (self *thrSessions) OpenPull(ctx context.Context, run *sidecar.RecordedFinishRun) (string, error) {
	session, err := self.of(run.Step.Repository)
	if err != nil {
		return "", err
	}
	session.did("asked open a pull request of %s into %s", run.Step.Branch, run.Step.Target)
	pull, err := self.desk.host.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: session.fullName, Author: self.desk.login, Title: "Finish " + run.Step.Branch,
		Head: run.Step.Branch, Base: run.Step.Target, RequestedReviewers: []string{"marc"}})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s#%d", session.fullName, pull.Number), nil
}

// See sidecar.RecordedFinishSession.
func (self *thrSessions) Stop(*sidecar.RecordedFinishRun) {}

// What the session has to have done for one step: its own way to the branch, the previewed commands as the plan lists
// them, the checks before and after the merge, and the last push at her prompt where pushAsked is set.
func thrSessionSteps(step sidecar.ThreadFinishStep, switched bool, resolved []string, pushAsked bool) []string {
	steps := []string{"start " + step.Branch}
	if switched {
		steps = append(steps, "asked git switch "+step.Branch)
	}
	commands := step.Commands()
	if step.Update {
		steps = append(steps, "allowed "+strings.Join(commands[0], " "))
		commands = commands[1:]
	}
	if step.Conflict {
		steps = append(steps, "asked git add -- "+strings.Join(resolved, " "), "asked git commit --no-edit")
	}
	steps = append(steps, "check 0")
	for index, command := range commands {
		how := "allowed "
		if pushAsked && index == len(commands)-1 {
			how = "asked "
		}
		steps = append(steps, how+strings.Join(command, " "))
	}
	if step.Practice == sidecar.ThreadFinishPull {
		return append(steps, "asked open a pull request of "+step.Branch+" into "+step.Target)
	}
	return append(steps, "check 0")
}

// Adds a repository to the desk whose main holds the tests, in a history that merges with merge commits where merges is
// set, and answers its folder.
func (self *thrDesk) finishable(ctx context.Context, name string, merges bool) string {
	self.t.Helper()
	repository := self.clone(ctx, name, "marc")
	self.commit(ctx, repository, "main", thrSessionTests)
	if merges {
		self.branch(ctx, repository, "first", "", map[string]string{"first.txt": "the first of " + name + "\n"})
		self.run(ctx, repository, "merge", "--quiet", "--no-ff", "--no-edit", "first")
		self.run(ctx, repository, "branch", "--quiet", "-D", "first")
	}
	self.run(ctx, repository, "push", "--quiet", "origin", "main")
	return repository
}

// Marc pushes a commit to main at the host, and Dana's clone fetches it.
func (self *thrDesk) drift(ctx context.Context, repository string, fullName string, files map[string]string) string {
	self.t.Helper()
	commit, err := self.host.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: fullName, Author: "marc", Message: "Marc's change", Files: files})
	if err != nil {
		self.t.Fatal(err)
	}
	if at := self.run(ctx, repository, "symbolic-ref", "--short", "HEAD"); at == "main" {
		self.run(ctx, repository, "pull", "--quiet", "--ff-only", "origin", "main")
	} else {
		self.run(ctx, repository, "fetch", "--quiet", "origin", "main:main")
	}
	return commit
}

// The commit the host has main at.
func (self *thrDesk) hostMain(ctx context.Context, fullName string) *computetest.FakeGitCommit {
	self.t.Helper()
	commits, err := self.host.Log(ctx, fullName, "main", 1)
	if err != nil || len(commits) != 1 {
		self.t.Fatalf("read main of %s at the host: %v", fullName, err)
	}
	return commits[0]
}

// The refs the host took a push of since the first from, as "owner/name ref".
func (self *thrDesk) pushed(from int) []string {
	pushed := []string{}
	for _, push := range self.host.Pushes()[from:] {
		if push.Refused == "" {
			pushed = append(pushed, push.Repository+" "+push.Ref)
		}
	}
	slices.Sort(pushed)
	return pushed
}

// The open row of a branch's work of one of those kinds, or of any where none is named; nil for none. A checkout with
// commits and changes has two.
func thrFinishRow(review *sidecar.ThreadReview, repository string, branch string, whats ...string) *sidecar.ThreadReviewRow {
	for _, group := range review.Groups {
		if group.Kind == "closed" || group.Kind == "dropped" {
			continue
		}
		for _, row := range group.Rows {
			if row.Repository == repository && row.Branch == branch && (len(whats) == 0 || slices.Contains(whats, row.What)) {
				return row
			}
		}
	}
	return nil
}

// Waits until the scanner has filed a branch's work, and answers its row.
func (self *thrDesk) awaitWork(ctx context.Context, repository string, branch string, whats ...string) *sidecar.ThreadReviewRow {
	self.t.Helper()
	return thrFinishRow(awaitThrLeft(ctx, self.t, self.desk.app, "the work on "+branch, func(review *sidecar.ThreadReview) bool {
		return thrFinishRow(review, repository, branch, whats...) != nil
	}), repository, branch, whats...)
}

// What an app shows before a Finish.
func thrFinishSheet(t testing.TB, app *sdk.Sidecar, choice *sidecar.ThreadChoice) *sidecar.ThreadPreview {
	t.Helper()
	encoded, err := json.Marshal(choice)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.Threads().Preview(string(encoded))
	if err != nil {
		t.Fatalf("read what Finish does with %s: %v", encoded, err)
	}
	sheet := &sidecar.ThreadPreview{}
	if err := json.Unmarshal([]byte(raw), sheet); err != nil {
		t.Fatal(err)
	}
	return sheet
}

// Dana's yes to the sheet in the app, with what the app then heard.
func thrFinishConfirm(t testing.TB, app *sdk.Sidecar, choice *sidecar.ThreadChoice, sheet *sidecar.ThreadPreview) error {
	t.Helper()
	encoded, err := json.Marshal(choice)
	if err != nil {
		t.Fatal(err)
	}
	if sheet.Blocked != "" || sheet.Need != "" || sheet.Digest == "" {
		t.Fatalf("the sheet of %s offers no Finish: %+v", encoded, sheet)
	}
	return app.Threads().Finish(string(encoded), sheet.Digest)
}

// Dana's yes to a sheet whose work needs her approval: the app hears that it waits for one, and nothing has run.
func thrFinishAsked(t testing.TB, app *sdk.Sidecar, choice *sidecar.ThreadChoice, sheet *sidecar.ThreadPreview) {
	t.Helper()
	if err := thrFinishConfirm(t, app, choice, sheet); err == nil || !strings.Contains(err.Error(), "is pending") {
		t.Fatalf("the app heard %v of a Finish that waits for her approval", err)
	}
}

// The approvals of a Finish that wait on Dana's phone, by the signed record.
func (self *thrDesk) finishRequests(ctx context.Context) ([]*sidecar.StoredApprovalRequest, error) {
	if err := self.desk.record.Flush(ctx); err != nil {
		return nil, err
	}
	pending, err := self.phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		return nil, err
	}
	requests := []*sidecar.StoredApprovalRequest{}
	for _, row := range pending {
		if row.Request != nil && row.Refused == nil && row.Request.Action.Action.GetDeviceAction().GetTool() == sidecar.ThreadFinishTool {
			requests = append(requests, row.Request)
		}
	}
	return requests, nil
}

// Dana approves on her phone the one Finish that waits there, whose card shows every command of the plan's items and
// nothing of the repositories left out.
func (self *thrDesk) approveFinish(ctx context.Context, items []sidecar.ThreadFinishStep, leftOut ...string) {
	self.t.Helper()
	var requests []*sidecar.StoredApprovalRequest
	awaitPassiveVaultT3(self.t, ctx, "the Finish on Dana's phone", thrPaced(func(ctx context.Context) (bool, error) {
		var err error
		requests, err = self.finishRequests(ctx)
		return len(requests) != 0, err
	}))
	if len(requests) != 1 {
		self.t.Fatalf("%d approvals of one Finish wait on the phone", len(requests))
	}
	request := requests[0]
	if kind := request.Action.Action.GetKind(); protocol.SidecarActionKind(kind) != protocol.SidecarActionKind_SIDECAR_ACTION_KIND_THREADS_FINISH {
		self.t.Errorf("the phone's request is of kind %v", protocol.SidecarActionKind(kind))
	}
	card := awaitUserRecordApprovalItem(ctx, self.t, self.phone.app.GetApprovals(), request.ApprovalId())
	for _, item := range items {
		for _, command := range item.Commands() {
			// the card shows the literal arguments
			argv, err := json.Marshal(command)
			if err != nil {
				self.t.Fatal(err)
			}
			if !strings.Contains(card.Text, string(argv)) {
				self.t.Errorf("the phone's card leaves out %s:\n%s", argv, card.Text)
			}
		}
	}
	for _, name := range leftOut {
		if strings.Contains(card.Text, name) {
			self.t.Errorf("the phone's card names %s, which needs no approval:\n%s", name, card.Text)
		}
	}
	if card.Uses != 1 {
		self.t.Errorf("the approval covers %d uses, not this Finish alone", card.Uses)
	}
	approveUserRecordAction(ctx, self.t, self.phone.app.GetApprovals(), self.phoneRecord, self.desk.record, self.desk.gate, request.ApprovalId(),
		sdk.SidecarDecisionApprove, self.phone.app.Core().Identity().SidecarId, request)
}

// Whether the review has the thread closed as finished, and what it says closed it.
func thrFinished(review *sidecar.ThreadReview, id string) (string, bool) {
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			if row.Id == id {
				return row.Closed, group.Kind == "closed" && row.State == "finished"
			}
		}
	}
	return "", false
}

// Waits until the thread closes on the merge commit the host then has at main, and answers that commit.
func (self *thrDesk) awaitFinished(ctx context.Context, id string, fullName string, branch string) *computetest.FakeGitCommit {
	self.t.Helper()
	review := awaitThrLeftWithin(ctx, self.t, thrSessionFinishes, self.desk.app, branch+" finished", func(review *sidecar.ThreadReview) bool {
		_, finished := thrFinished(review, id)
		return finished
	})
	merge := self.hostMain(ctx, fullName)
	if closed, _ := thrFinished(review, id); !strings.Contains(closed, merge.Id) || len(merge.Parents) != 2 {
		self.t.Fatalf("%s closed as %q and the host has main at %s with the parents %v", branch, closed, merge.Id, merge.Parents)
	}
	return merge
}
