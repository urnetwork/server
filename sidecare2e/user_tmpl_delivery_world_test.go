//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How a template's work leaves Dana's agents' enclave in TMPL-4 to TMPL-14. The world is TMPL-6's, and here she has
// also connected her git host: its signed definition is in every device's policy, she signs in on the laptop, and her
// devices seal the connection's token to build1. The branch, its one tap, the push, the draft and its mark are the
// product's. The checkout's repository, which the product keeps in EVS, is a bare one of this file's.
package sidecare2e

import (
	"bytes"
	"cmp"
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
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmplDeliveryClient     = "git-host-desktop"
	tmplDeliveryDisclosure = "connect:git-host"
	// Long enough for the CI of one commit here, which takes seconds.
	tmplDeliveryCiWait = 2 * time.Minute
)

// Dana's git host as a service she connects, and her connection to it. A nil one is a world without it.
type tmplDeliveryLink struct {
	issuer *computetest.FakeOauthIssuer
	// The policy's services line.
	services json.RawMessage
	git      *computetest.FakeGitHost
	// Set once she has signed in.
	connection sidecar.Id
	// The bare repositories that stand for the member's own in EVS.
	kept string
	// How long a run waits for CI.
	ciWait time.Duration
	// A repository whose host no signed policy defines, so Dana has no connection to it.
	unhosted string
	// The installs of that repository, whose branches stay in EVS.
	installs []*sidecar.ProgramTemplateDelivery
}

// The issuer that signs Dana in, made before the host, which asks it whose each token is.
func newTmplDeliveryLink(t testing.TB) *tmplDeliveryLink {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{Mode: computetest.FakeOauthIssuerStrict, Clock: sidecar.RealClock{}, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: tmplChecksDana}); err != nil {
		t.Fatal(err)
	}
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{Id: tmplDeliveryClient, Platform: computetest.FakeOauthPlatformDesktop, RedirectUris: []string{"http://127.0.0.1/cb/git-host"}}); err != nil {
		t.Fatal(err)
	}
	return &tmplDeliveryLink{issuer: issuer, kept: t.TempDir(), ciWait: tmplDeliveryCiWait}
}

// What the git host is made with.
func (self *tmplDeliveryLink) args() *computetest.FakeGitHostArgs {
	if self == nil {
		return nil
	}
	return &computetest.FakeGitHostArgs{TokenCheck: self.issuer.CheckAccessToken, Sites: computetest.DefaultFakeGitSites()[1:]}
}

// Has the host sign people in, and takes the definition a release's signers would list for it.
func (self *tmplDeliveryLink) serve(t testing.TB, git *computetest.FakeGitHost) *tmplDeliveryLink {
	t.Helper()
	if self == nil {
		return nil
	}
	if err := git.ServeIssuer(self.issuer); err != nil {
		t.Fatal(err)
	}
	definition, err := git.ServiceDefinition(&computetest.FakeGitServiceArgs{Issuer: self.issuer, ClientId: tmplDeliveryClient, Ready: true, Workflows: true})
	if err != nil {
		t.Fatal(err)
	}
	// the account shows as its address, whose name owns a quarantined test
	definition.Identity = &sidecar.ServiceIdentity{Scopes: []string{"openid", "email"}, Claim: "email"}
	line, err := json.Marshal([]*sidecar.ServiceDefinition{definition})
	if err != nil {
		t.Fatal(err)
	}
	self.services, self.git = line, git
	return self
}

// Lists the host in a policy before it is signed.
func (self *tmplDeliveryLink) define(release *computetest.FakeComputePolicy, policy *sidecar.ComputePolicy) {
	if self != nil {
		policy.Services = self.services
		policy.Disclosures = append(policy.Disclosures, release.Disclosure(tmplDeliveryDisclosure, 1, time.Now().Add(-time.Hour)))
	}
}

// A run asks for its commit's CI every second, not every minute.
func (self *tmplDeliveryLink) configure(settings *sidecar.SidecarSettings) {
	if self != nil {
		settings.Program.TemplateDelivery.CiPollInterval, settings.Program.TemplateDelivery.CiWaitTimeout = time.Second, self.ciWait
	}
}

// Lets a device's service calls reach the host.
func (self *tmplDeliveryLink) reach(t testing.TB, core *sidecar.Sidecar, git *computetest.FakeGitHost) {
	t.Helper()
	if self != nil {
		if err := core.InstallServiceEgressForTest(git.Egress(), git.RootCAs()); err != nil {
			t.Fatal(err)
		}
	}
}

// Says in an offer whose host the repository has: Dana's connection, or none.
func (self *tmplDeliveryLink) offer(offer *sidecar.ProgramTemplateOffer) {
	switch {
	case self == nil:
	case offer.Repository == self.unhosted:
		offer.Hosted, offer.Actions = false, false
	default:
		offer.Connection = self.connection
	}
}

// A run whose checkout has its repository beside it.
func (self *tmplDeliveryLink) checker(checker *tmplChecksChecker) sidecar.ProgramTemplateChecker {
	if self == nil {
		return checker
	}
	return &tmplDeliveryChecker{tmplChecksChecker: checker, link: self}
}

// See sidecar.ProgramTemplateRepositoryGuest.
type tmplDeliveryChecker struct {
	*tmplChecksChecker
	link *tmplDeliveryLink
	// The member's own copy, once this run fetched main into it.
	objects string
}

// The member's own copy of a repository, with everything main has.
func (self *tmplDeliveryLink) repository(ctx context.Context, person *computetest.FakeGitClient, name string) (string, error) {
	dir := filepath.Join(self.kept, strings.ReplaceAll(name, "/", "-")+".git")
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if _, err := person.Git(ctx, "", "init", "--quiet", "--bare", dir); err != nil {
			return "", err
		}
	}
	_, err := person.Git(ctx, dir, "fetch", "--quiet", self.git.CloneUrl(name), "+refs/heads/main:refs/heads/main")
	return dir, err
}

// Runs Git in dir with nobody's settings.
func tmplDeliveryGit(ctx context.Context, dir string, input []byte, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir, command.Stdin = dir, bytes.NewReader(input)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C"}
	out, err := command.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("git %s: %w: %s", args[0], err, exit.Stderr)
	}
	return out, err
}

// An agent starts from the branch its run took up.
func (self *tmplDeliveryChecker) Fix(ctx context.Context, request sidecar.ProgramTemplateFixRequest) (map[string]string, error) {
	if self.candidate == nil {
		self.candidate = request.Start
	}
	return self.tmplChecksChecker.Fix(ctx, request)
}

// One git object of the checkout, with its kind.
func (self *tmplDeliveryChecker) TemplateObject(ctx context.Context, checkout sidecar.ProgramTemplateCheckout, oid string) (string, []byte, error) {
	if self.closed || checkout != self.target {
		return "", nil, sidecar.ErrProgramStandingNotCovered
	}
	if self.objects == "" {
		dir, err := self.link.repository(ctx, self.host.person, checkout.Scope.Repository)
		if err != nil {
			return "", nil, err
		}
		self.objects = dir
	}
	dir := self.objects
	kind, err := tmplDeliveryGit(ctx, dir, nil, "cat-file", "-t", oid)
	if err != nil {
		return "", nil, err
	}
	name := strings.TrimSpace(string(kind))
	content, err := tmplDeliveryGit(ctx, dir, nil, "cat-file", name, oid)
	return name, content, err
}

// Takes a delivery's objects and its branch into the repository, unless the branch moved.
func (self *tmplDeliveryChecker) KeepTemplateBranch(ctx context.Context, checkout sidecar.ProgramTemplateCheckout, branch *sidecar.ProgramTemplateBranch) error {
	if self.closed || checkout != self.target {
		return sidecar.ErrProgramStandingNotCovered
	}
	dir, err := self.link.repository(ctx, self.host.person, checkout.Scope.Repository)
	if err != nil {
		return err
	}
	if _, err := tmplDeliveryGit(ctx, dir, branch.Pack, "unpack-objects", "-q", "--strict"); err != nil {
		return err
	}
	old := branch.Old
	if old == "" {
		old = strings.Repeat("0", 40)
	}
	_, err = tmplDeliveryGit(ctx, dir, nil, "update-ref", "refs/heads/"+branch.Name, branch.Head, old)
	return err
}

// The branches kept in the member's own repository, main left out.
func (self *tmplDeliveryLink) branches(ctx context.Context, t testing.TB, repository string) map[string]string {
	t.Helper()
	dir := filepath.Join(self.kept, strings.ReplaceAll(repository, "/", "-")+".git")
	out, err := tmplDeliveryGit(ctx, dir, nil, "for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/heads")
	if err != nil {
		t.Fatal(err)
	}
	branches := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if name, head, _ := strings.Cut(strings.TrimSpace(line), " "); name != "main" {
			branches[name] = head
		}
	}
	return branches
}

// TMPL-6's world with Dana's connection. build1 asks for its own effects.
type tmplDeliveryWorld struct {
	*tmplChecksWorld
	roomGate   *sidecar.ApprovalGate
	roomRecord *sidecar.SidecarRecord
	// The requests a case has looked at.
	shown map[string]bool
}

// Runs body over acme's repositories once Dana has connected the git host and build1 holds the connection.
func withTmplDeliveryWorld(t *testing.T, name string, repositories map[string]map[string]string, body func(context.Context, testing.TB, *tmplDeliveryWorld), options ...func(*tmplDeliveryLink)) {
	t.Helper()
	withTmplDeliveryClose(t, nil, name, repositories, body, options...)
}

// The same in a world that joins closing, the case's shared close, which body ends in closes. Nil is none.
func withTmplDeliveryClose(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, body func(context.Context, testing.TB, *tmplDeliveryWorld), options ...func(*tmplDeliveryLink)) {
	t.Helper()
	runTmplChecksClosed(t, closing, name, repositories, false, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		self := &tmplDeliveryWorld{tmplChecksWorld: world, shown: map[string]bool{}}
		self.connect(ctx, t)
		var err error
		if self.roomGate, err = world.InstallApprovalGate(ctx, world.room); err != nil {
			t.Fatal(err)
		}
		if self.roomRecord, err = world.room.Sidecar().Record(); err != nil {
			t.Fatal(err)
		}
		body(ctx, t, self)
	}, func(t testing.TB, world *tmplChecksWorld) {
		world.link = newTmplDeliveryLink(t)
		for _, option := range options {
			option(world.link)
		}
	})
}

// Dana reads what a connected service may see and signs in to the git host on the laptop, in her browser. The laptop
// then seals the connection's token to build1.
func (self *tmplDeliveryWorld) connect(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.laptop.core
	awaitPassiveVaultT3(t, ctx, "the laptop's format-2 admission", func(context.Context) (bool, error) {
		return core.EvsClient().Format2Admitted(), nil
	})
	acks, err := core.ComputeDisclosureAcks()
	if err != nil {
		t.Fatal(err)
	}
	if err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: tmplDeliveryDisclosure, Version: 1, Origin: sidecar.SidecarActConfirmed}); err != nil {
		t.Fatalf("acknowledge the git host's disclosure: %v", err)
	}
	connector, err := core.Connector()
	if err != nil {
		t.Fatal(err)
	}
	flow, err := connector.Begin(ctx, &sidecar.ConnectArgs{Origin: sidecar.SidecarActConfirmed, ServiceId: "git-host", Features: []string{"read", "write"}, Label: "work"})
	if err != nil {
		t.Fatalf("begin the sign-in to the git host: %v", err)
	}
	defer flow.Close()
	redirect, err := self.link.issuer.SignIn(ctx, flow.AuthorizationUrl(), &computetest.FakeOauthConsent{User: tmplChecksDana})
	if err != nil || redirect.Url == "" {
		t.Fatalf("sign in to the git host: %v", err)
	}
	if _, err := self.link.issuer.Deliver(ctx, redirect); err != nil {
		t.Fatal(err)
	}
	result, err := flow.Wait(ctx)
	if err != nil || result == nil || result.Entry == nil {
		t.Fatalf("finish the sign-in to the git host: %v", err)
	}
	room := self.room.Sidecar()
	services := &userToolServices{t: t}
	services.awaitConnection(ctx, room, "work", nil)
	services.shareSealed(ctx, &userToolDesk{userToolStation: &userToolStation{core: core}}, room, result.Entry.RepoId)
	self.link.connection = result.Entry.RepoId
}

// The next request that waits on Dana's phone with line, which build1's program made. The program makes it after its
// checks, once it proved its schedule again, so this waits as long as for any run.
func (self *tmplDeliveryWorld) waiting(ctx context.Context, t testing.TB, line string) *sdk.SidecarApprovalItem {
	t.Helper()
	var found *sdk.SidecarApprovalItem
	seen := []string{}
	defer func() {
		if t.Failed() {
			words, _ := self.reports.words()
			t.Logf("the phone showed %q, and %s reported:\n%s", seen, tmplChecksRunner, words)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, cmp.Or(self.runWait, tmplChecksRunWait), "the phone to ask "+line, func(step context.Context) (bool, error) {
		if err := self.roomRecord.Flush(step); err != nil && churnLoadTransient(err) == "" {
			return false, err
		}
		pending := self.phone.app.GetApprovals().GetPending()
		if pending == nil {
			// the app could not read them this time
			return false, nil
		}
		seen = seen[:0]
		for i := range pending.Len() {
			item := pending.Get(i)
			seen = append(seen, item.Action+": "+item.Text)
			if item.ApprovalId != nil && !self.shown[item.ApprovalId.String()] && strings.Contains(item.Text, line) {
				found = item
			}
		}
		return found != nil, nil
	})
	self.shown[found.ApprovalId.String()] = true
	self.shows(tmplPhone, "what waits as "+found.ApprovalId.String(), found.Text, line)
	return found
}

// Dana's answer on her phone, once build1 has it.
func (self *tmplDeliveryWorld) answer(ctx context.Context, t testing.TB, shown *sdk.SidecarApprovalItem, decision string) {
	t.Helper()
	s12SdkResult(ctx, t, "answer the program's pull request", func(callback sdk.SidecarResultCallback) {
		self.phone.app.GetApprovals().Decide(shown.ApprovalId, decision, callback)
	})
	if err := self.answers.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.roomGate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// What a schedule's run number run came to, as build1 reported it and as Dana's laptop shows it.
func (self *tmplDeliveryWorld) result(ctx context.Context, t testing.TB, installed *sidecar.ProgramTemplateResult, run int) *sidecar.ProgramTemplateRunResult {
	t.Helper()
	outcome, words := self.installEnd(ctx, t, installed.Schedule, run)
	runId := self.installRun(t, installed.Schedule, run)
	var result *sidecar.ProgramTemplateRunResult
	func() {
		self.reports.stateLock.Lock()
		defer self.reports.stateLock.Unlock()
		for _, notice := range self.reports.notices {
			if notice.Result.RunId == runId && notice.Result.Template != nil {
				result = notice.Result.Template
			}
		}
	}()
	if result == nil {
		t.Fatalf("run %d ended %s with no result: %s", run, outcome, words)
	}
	// a page shows a result's words on one line
	want, shown := strings.ReplaceAll(tmplChecksRequest(t, result), `\n`, " "), ""
	defer func() {
		if t.Failed() {
			t.Logf("run %d came to\n%s\nand the laptop shows\n%s", run, want, shown)
		}
	}()
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the laptop to show run %d", run), func(step context.Context) (bool, error) {
		if err := self.roomRecord.Flush(step); err != nil && churnLoadTransient(err) == "" {
			return false, err
		}
		if last := self.checks(t, installed.Program).Last; last != nil {
			shown = tmplChecksRequest(t, last)
		}
		return shown == want, nil
	})
	if self.closing != nil {
		said := result.State
		if result.Delivery != nil {
			said = result.Delivery.Branch
		}
		self.closing.Screens().Says("Dana's "+tmplLaptop, tmplChecksPage, said)
	}
	return result
}

// Leaves what the program asked unanswered until its schedule's pause limit ends it.
func (self *tmplDeliveryWorld) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	limit := sidecar.DefaultProgramSettings().PauseLimitDefault
	for {
		pending, added := self.calendar.long.WatchTimers()
		index := slices.IndexFunc(pending, func(at time.Time) bool {
			left := at.Sub(self.calendar.Now())
			return left <= limit && limit-time.Hour < left
		})
		if 0 <= index {
			self.calendar.expire(ctx, t, pending[index])
			return
		}
		select {
		case <-added:
		case <-ctx.Done():
			t.Fatalf("no pause limit runs out, only %v: %v", pending, ctx.Err())
		}
	}
}

// Dana's open thread with title, as her laptop's review lists it. An empty kind takes any.
func (self *tmplChecksWorld) thread(ctx context.Context, t testing.TB, kind, title string) *sidecar.ThreadReviewRow {
	t.Helper()
	var found *sidecar.ThreadReviewRow
	shown := ""
	defer func() {
		if t.Failed() {
			t.Logf("Dana's threads:\n%s", shown)
		}
	}()
	awaitPassiveVaultT3(t, ctx, "the thread "+title, func(context.Context) (bool, error) {
		found, shown = nil, ""
		for _, row := range self.threads(t) {
			shown += fmt.Sprintf("%s %s %q why %q next %q branch %s waits on %s\n", row.Kind, row.State, row.Title, row.Why, row.Next, row.Branch, row.WaitsOn)
			// an earlier Monday's merged pull request may have had the same title
			if row.Title == title && row.Closed == "" && (kind == "" || row.Kind == kind) {
				found = row
			}
		}
		return found != nil, nil
	})
	self.shows(tmplLaptop, "her threads", shown, title)
	return found
}

// Every row of Dana's review on the laptop.
func (self *tmplChecksWorld) threads(t testing.TB) []*sidecar.ThreadReviewRow {
	t.Helper()
	rows := []*sidecar.ThreadReviewRow{}
	for _, group := range readUserBotAgentsJson[sidecar.ThreadReview](t, self.laptop.app.Threads().List).Groups {
		rows = append(rows, group.Rows...)
	}
	return rows
}

// Gives a program to an agent. work edits the tree the run started from, whatever attempt it is, and answers the agent's
// last words. run counts the runs that had work for it, from 1.
func (self *tmplDeliveryWorld) agent(repository, template string, work func(run int, request sidecar.ProgramTemplateFixRequest, tree map[string]string) string) {
	run, start := 0, map[string]string{}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.fixers[[2]string{repository, template}] = func(ctx context.Context, request sidecar.ProgramTemplateFixRequest, tree map[string]string) (map[string]string, error) {
		if request.Attempt == 1 {
			run, start = run+1, maps.Clone(tree)
		}
		tree = maps.Clone(start)
		words := work(run, request, tree)
		if request.Reply != nil {
			request.Reply.Text = words
		}
		return tree, ctx.Err()
	}
}

// Moves to the next Monday, on which every program runs, count runs in all, and answers its day as a branch names it.
func (self *tmplDeliveryWorld) monday(ctx context.Context, t testing.TB, count int) string {
	t.Helper()
	self.runDue(ctx, t, tmplChecksTrigger, count)
	return self.calendar.Now().UTC().Format("20060102")
}

// Fails where the host has branch, or a pull request from it.
func (self *tmplDeliveryWorld) requireUnsent(ctx context.Context, t testing.TB, repository, branch string) {
	t.Helper()
	branches, err := self.git.Branches(ctx, repository)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := branches[branch]; ok || len(self.pulls(t, repository, branch)) != 0 {
		t.Fatalf("%s left before Dana's tap: %v", branch, branches)
	}
}

// Dana's yes or no to a finding's question in the app, on the sheet it shows her.
func (self *tmplDeliveryWorld) decideFinding(ctx context.Context, t testing.TB, row *sidecar.ThreadReviewRow, answer string) {
	t.Helper()
	choice := tmplChecksRequest(t, &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id, Answer: answer})
	raw, err := self.laptop.app.Threads().Preview(choice)
	sheet := userReviewJson[sidecar.ThreadPreview](t, raw, err)
	if sheet.Digest == "" || sheet.Blocked != "" {
		t.Fatalf("Dana can't answer %q: %+v", row.Title, sheet)
	}
	if err := self.laptop.app.Threads().Finish(choice, sheet.Digest); err != nil {
		t.Fatalf("answer %q: %v", row.Title, err)
	}
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// The program's own pull requests at the host, in order.
func (self *tmplDeliveryWorld) pulls(t testing.TB, repository, prefix string) []*computetest.FakeGitPull {
	t.Helper()
	pulls, err := self.git.Pulls(repository)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(pulls, func(pull *computetest.FakeGitPull) bool {
		return !strings.HasPrefix(pull.Head, prefix) || pull.Head == prefix+"install"
	})
}
