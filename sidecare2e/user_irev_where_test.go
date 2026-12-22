//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IREV-10: where the delivery reviewer is on, and who turns it off. The
// first world installs a release template and schedules a program saved
// before the reviewer shipped, each approved on Dana's phone. The second
// runs programs, launched and attended agents and a chat through her
// switches, and lets an agent try to move them.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	irevTemplate   = "ci-gate"
	irevRepository = "example/fixture"
	irevRunner     = "Fixture desktop"
	irevHelper     = "local-helper-off"
)

// Gives the core a verified compute policy, as a release carries one. Its
// models, router and settings stay the device's own.
func installUserReviewPolicy(t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "user-irev", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
		t.Fatal(err)
	}
}

// A stand-in for the two outside parties of a template's install: the
// host of Dana's repository, and the machine that runs the release's checks
// on a checkout of it. It answers a check's report and keeps each pull
// request once, by the schedule entry it was opened for.
type userReviewRepository struct {
	stateLock sync.Mutex
	runnerId  sidecar.Id
	approved  map[sidecar.Id][]byte
	receipts  map[sidecar.Id]sidecar.ProgramTemplateResult
	pulls     []*sidecar.ProgramTemplateDelivery
}

func newUserReviewRepository() *userReviewRepository {
	return &userReviewRepository{approved: map[sidecar.Id][]byte{}, receipts: map[sidecar.Id]sidecar.ProgramTemplateResult{}}
}

// Names the host in a device's own settings.
func (self *userReviewRepository) configure(settings *sidecar.SidecarSettings) {
	program := sidecar.DefaultProgramSettings()
	if settings.Program != nil {
		copied := *settings.Program
		program = &copied
	}
	program.TemplateHost = self
	settings.Program = program
}

func (self *userReviewRepository) use(runnerId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.runnerId = runnerId
}

// The person's yes, as the runner reads it back.
func (self *userReviewRepository) approve(approvalId sidecar.Id, action []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.approved[approvalId] = bytes.Clone(action)
}

func (self *userReviewRepository) opened() []*sidecar.ProgramTemplateDelivery {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.pulls)
}

func (self *userReviewRepository) TemplateDecision(ctx context.Context, runner, entry, approval sidecar.Id) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	action := self.approved[approval]
	if action == nil || runner != self.runnerId || entry == (sidecar.Id{}) {
		return nil, sidecar.ErrProgramStandingNotCovered
	}
	return bytes.Clone(action), ctx.Err()
}

func (self *userReviewRepository) TemplateRepository(ctx context.Context, repository, task string) (*sidecar.ProgramTemplateRepository, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if repository != irevRepository || task == "" || self.runnerId == (sidecar.Id{}) {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return &sidecar.ProgramTemplateRepository{Base: "base", Files: map[string]string{"go.mod": "module fixture.example\n"}, Model: irevWorker, Zone: "UTC",
		RunnerId: self.runnerId, Runner: irevRunner, Hosted: true,
		ReleaseTool: func(tool, version string) (sidecar.ProgramSha256, bool) {
			return sha256.Sum256([]byte(tool + " " + version)), true
		},
	}, ctx.Err()
}

func (self *userReviewRepository) TemplateWorkspace(ctx context.Context, runner sidecar.Id, repository, base string, entry sidecar.Id) (sidecar.ProgramTemplateWorkspace, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if runner != self.runnerId || repository != irevRepository || base != "base" || entry == (sidecar.Id{}) {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	return &userReviewCheckout{repository: self, entry: entry}, ctx.Err()
}

// One checkout, for one schedule entry.
type userReviewCheckout struct {
	repository *userReviewRepository
	entry      sidecar.Id
	files      map[string]string
}

func (self *userReviewCheckout) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	self.repository.stateLock.Lock()
	defer self.repository.stateLock.Unlock()
	if receipt, ok := self.repository.receipts[self.entry]; ok {
		return &receipt, ctx.Err()
	}
	return nil, ctx.Err()
}

func (self *userReviewCheckout) Tool(ctx context.Context, tool, version string) (io.ReadCloser, sidecar.ProgramSha256, error) {
	name := tool + " " + version
	return io.NopCloser(strings.NewReader(name)), sha256.Sum256([]byte(name)), ctx.Err()
}

func (self *userReviewCheckout) Prepare(ctx context.Context, files map[string]string) error {
	self.files = maps.Clone(files)
	return ctx.Err()
}

func (self *userReviewCheckout) Check(ctx context.Context, check sidecar.ProgramTemplateCheck, verified sidecar.ProgramSha256, environment map[string]string) ([]byte, int, error) {
	if check.Reader != "test2json" || verified != sha256.Sum256([]byte(check.Tool+" "+check.Version)) {
		return nil, 1, sidecar.ErrProgramTemplateUnavailable
	}
	return []byte(`{"Action":"pass","Package":"fixture.example","Test":"TestFixture"}`), 0, ctx.Err()
}

func (self *userReviewCheckout) Changes(ctx context.Context) (map[string]string, error) {
	return maps.Clone(self.files), ctx.Err()
}

func (self *userReviewCheckout) Deliver(ctx context.Context, delivery *sidecar.ProgramTemplateDelivery) error {
	self.repository.stateLock.Lock()
	defer self.repository.stateLock.Unlock()
	if _, ok := self.repository.receipts[self.entry]; ok {
		return sidecar.ErrProgramVersionConflict
	}
	self.repository.receipts[self.entry] = delivery.Result
	self.repository.pulls = append(self.repository.pulls, delivery)
	return ctx.Err()
}

func (self *userReviewCheckout) Close() error { return nil }

// Dana's phone shows one kind 29 approval and she says yes. Answers the
// approval her record keeps, and its action's own bytes.
func (self *userReviewDesk) approveSchedule(ctx context.Context, t testing.TB, id sidecar.Id) (*sidecar.ProgramStandingApproval, []byte) {
	t.Helper()
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	awaitUserRecordApprovalItem(ctx, t, self.app.GetApprovals(), id)
	items, err := self.answers.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var action []byte
	for _, item := range items {
		if item.Refused == nil && item.Request != nil && item.Request.ApprovalId() == id {
			action = item.Request.Action.Bytes
		}
	}
	approval, err := sidecar.ParseProgramScheduleAction(action, nil)
	if err != nil {
		t.Fatalf("read the recorded kind 29: %v", err)
	}
	// decide binds the recorded decision to exactly this request
	shown := self.decide(ctx, t, id, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	named := 0
	for _, line := range approval.Lines() {
		if strings.Contains(line, "Independent review") {
			named++
			if !strings.Contains(shown.Text, line) {
				t.Fatalf("the phone did not show %q:\n%s", line, shown.Text)
			}
		}
	}
	if len(approval.Agents) == 0 || named != len(approval.Agents) {
		t.Fatalf("the approval names %d reviewers for %d agents", named, len(approval.Agents))
	}
	return approval, action
}

// What a program's card says of its reviewer in the app, once.
func userReviewCard(t testing.TB, app *sdk.Sidecar, program sidecar.Id) *sidecar.ProgramStandingReviewer {
	t.Helper()
	raw, err := app.Programs().Show(program.String())
	page := userReviewJson[struct {
		Reviewer *sidecar.ProgramStandingReviewer `json:"delivery_reviewer"`
	}](t, raw, err)
	if page.Reviewer == nil || strings.Count(raw, `"delivery_reviewer"`) != 1 {
		t.Fatalf("the program's card does not say who reviews it: %s", raw)
	}
	return page.Reviewer
}

// Dana installs a release template that opens a pull request, then turns
// its reviewer off, and schedules a program saved without a reviewer. Each
// approval names what will review the work, on her phone and in her record.
func runUserReviewSetups(t testing.TB, ctx context.Context, mail *userReviewMailbox, repository *userReviewRepository, directory string, qualification *userReviewQualification) {
	t.Helper()
	core := mail.mailbox.Reader.Sidecar()
	installUserReviewPolicy(t, core)
	repository.use(core.Identity().SidecarId)
	mail.host(ctx, t, func(desk *userReviewDesk) {
		terminal := newUserReviewTerminal(t, ctx, directory, "setup", core)
		programs := terminal.app.Programs()
		request := &sidecar.ProgramTemplateRequest{Template: irevTemplate, Repository: irevRepository}
		ask := func(call func(string) (string, error)) (string, error) {
			t.Helper()
			raw, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			return call(string(raw))
		}
		raw, err := ask(programs.Preview)
		preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
		on := "Independent review before delivery uses " + irevJudge + " (auto, "
		if said := strings.Join(preview.ReviewLines(), "\n"); !preview.CanInstall || len(preview.Reviewers) != 1 ||
			strings.Count(said, on) != 1 || !strings.Contains(said, "Up to $0.00 a check. Two checks hold $0.00.") {
			t.Fatalf("the template's setup: can install %t, %q", preview.CanInstall, said)
		}
		request.PreviewSha256 = preview.PreviewSha256
		raw, err = ask(programs.Install)
		pending := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
		approvalId, err := sidecar.ParseId(pending.Pending)
		if err != nil || pending.Branch != "" || len(repository.opened()) != 0 {
			t.Fatalf("the template did not wait for Dana: %+v", pending)
		}
		approved, action := desk.approveSchedule(ctx, t, approvalId)
		if approved.Template == nil || approved.Template.Id != irevTemplate || approved.Template.Repository != irevRepository || len(approved.Agents) != 1 ||
			approved.Agents[0].Reviewer != preview.Reviewers[approved.Agents[0].Name] || approved.Agents[0].Reviewer.Choice != "auto" || approved.Agents[0].Reviewer.Model != irevJudge {
			t.Fatalf("kind 29 did not record the template's reviewer: %q", approved.Lines())
		}
		repository.approve(approvalId, action)
		raw, err = ask(programs.Install)
		installed := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
		if pulls := repository.opened(); installed.Pending != "" || installed.Program != pending.Program || len(pulls) != 1 || pulls[0].Branch != installed.Branch || !strings.HasPrefix(installed.Branch, "ur/"+irevTemplate+"/") {
			t.Fatalf("the approved template opened %d pull requests: %+v", len(pulls), installed)
		}
		qualification.checkpoint(t, mail.world)

		// the switch on its card is a new version, which needs its own yes
		terminal.choose(t, "", installed.Program.String(), "none")
		if err := desk.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{ScheduleId: installed.Schedule.String(), Trigger: approved.Schedule.Trigger, Zone: approved.Schedule.Zone,
			Runner: approved.Schedule.RunnerSidecarId.String(), RunnerName: approved.Schedule.RunnerName, Tools: approved.Tools,
			RunBudgetNanoUsd: approved.RunBudget.Amount, MonthBudgetNanoUsd: approved.MonthBudget.Amount})
		if err != nil {
			t.Fatal(err)
		}
		raw, err = programs.ReviewSchedule(installed.Program.String(), string(draft))
		sheet := userReviewJson[sidecar.ProgramPageScheduleReview](t, raw, err)
		raw, err = programs.Schedule(sheet.ReviewId)
		filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err)
		if filed.State != sidecar.ProgramPageStatePending || filed.ApprovalId == nil {
			t.Fatalf("the template without a reviewer did not ask Dana: %+v", filed)
		}
		off, _ := desk.approveSchedule(ctx, t, *filed.ApprovalId)
		if len(off.Agents) != 1 || off.Agents[0].Reviewer != (sidecar.ProgramStandingReviewer{Choice: "none"}) || !strings.Contains(strings.Join(off.Lines(), "\n"), "Independent review: off") {
			t.Fatalf("the switch did not reach the template's approval: %q", off.Lines())
		}
		raw, err = programs.Schedule(sheet.ReviewId)
		if filed := userReviewJson[sidecar.ProgramPageScheduleFiled](t, raw, err); filed.State != sidecar.ProgramPageStateFiled || len(repository.opened()) != 1 {
			t.Fatalf("the approved change: %+v", filed)
		}

		desk.releaseChoice(ctx, t, "legacy-digest", 1, "pass", true)
	})
}

// Two saved programs with no reviewer key, a launched agent, an attended
// one and a chat: before Dana's switches, after them, and after an agent of
// hers tried to turn the last one off.
func runUserReviewSwitches(t testing.TB, ctx context.Context, stack *userBot7Stack, directory string, qualification *userReviewQualification) {
	t.Helper()
	core := stack.app.Core()
	installUserReviewPolicy(t, core)
	view, err := stack.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	desk := newUserReviewTerminal(t, ctx, directory, "switches", core)
	// every run on the device, whichever of her surfaces started it
	runs := &userReviewTerminal{core: core, events: make(chan *sidecar.HarnessEvent, 1024)}
	defer harness.Subscribe(func(event *sidecar.HarnessEvent) {
		select {
		case runs.events <- event:
		case <-ctx.Done():
		}
	})()
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	install := func(name string) *sidecar.ProgramVersion {
		t.Helper()
		spec := sidecar.HarnessAgentSpec{Name: name, Model: irevWorker, Profile: sidecar.HarnessProfileLocal, Instructions: irevGoal, Tools: []string{"read"}}
		program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Review the fixture inventory.",
			Entry: name, Agents: []sidecar.ProgramAgent{{Spec: spec, Role: "Writer"}}, Trusted: true, Favorite: true}
		if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
			t.Fatal(err)
		}
		if err := record.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		version, err := store.Get(ctx, program.Id)
		if err != nil || version.Program.Agents[0].Spec.Reviewer != nil {
			t.Fatalf("the saved program %s: %v", name, err)
		}
		return version
	}
	card := func(program sidecar.Id, on bool) {
		t.Helper()
		shown := userReviewCard(t, stack.app, program)
		want := sidecar.ProgramStandingReviewer{Choice: "none"}
		if on {
			want = sidecar.ProgramStandingReviewer{Choice: "auto", Model: irevJudge, Label: shown.Label}
		}
		if *shown != want {
			t.Fatalf("the program's card names %+v, want %+v", *shown, want)
		}
	}
	// follows one run to its end, whose calls are the worker's and at most one check
	follow := func(agent sidecar.HarnessAgent, start int, reviewed bool) {
		t.Helper()
		turn := runs.turn(t, ctx, agent)
		want := []string{irevWorker}
		if reviewed {
			want = append(want, irevJudge)
		}
		got := []string{}
		for _, call := range stack.model.Calls()[start:] {
			if call.Err != nil {
				t.Fatalf("%s's call to %s: %v", agent.Name(), call.Name, call.Err)
			}
			got = append(got, call.Name)
		}
		if turn.reason != sidecar.HarnessStopEnded || turn.checks != len(want)-1 || !slices.Equal(got, want) || stack.model.Remaining() != 0 {
			t.Fatalf("%s ended %q %s with %d checks after calls to %q, want %q", agent.Name(), turn.reason, turn.message, turn.checks, got, want)
		}
	}
	script := func(reviewed bool) int {
		t.Helper()
		usage := &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
		turns := []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{Model: irevWorker}, Text: []string{"total 42"}, Usage: usage}}
		if reviewed {
			turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevJudge}, Text: []string{irevPass}, Usage: usage})
		}
		start := len(stack.model.Calls())
		if err := stack.model.Script(turns...); err != nil {
			t.Fatal(err)
		}
		return start
	}
	run := func(program sidecar.Id, reviewed bool) {
		t.Helper()
		start := script(reviewed)
		raw := desk.confirm(t, ctx, "Run program "+program.String(), "y", "program", "run", program.String(), "--json")
		result := userReviewJson[sidecar.ProgramRunResult](t, raw, nil)
		agent, ok := harness.Agent(result.Agent)
		if !ok || result.Program != program {
			t.Fatalf("the program's run: %+v", result)
		}
		defer agent.Close()
		follow(agent, start, reviewed)
	}
	attend := func(name string, reviewed bool) {
		t.Helper()
		id, err := view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, irevWorker))
		if err != nil {
			t.Fatal(err)
		}
		start := script(reviewed)
		if err := view.Prompt(id, irevGoal); err != nil {
			t.Fatal(err)
		}
		follow(userBotFileAgent(t, core, id), start, reviewed)
		if err := view.Close(id); err != nil {
			t.Fatal(err)
		}
	}

	digest, pull := install("digest"), install("pull-request")
	card(digest.Program.Id, true)
	card(pull.Program.Id, true)
	run(digest.Program.Id, true)
	run(pull.Program.Id, true)
	checkUserReviewLaunch(t, ctx, stack, "before", true)
	attend("attended", false)
	checkUserReviewChat(ctx, t, stack)
	raw, err := stack.app.Models().Picker(string(sidecar.PickerChat), false)
	if picker := userReviewJson[sidecar.InferPicker](t, raw, err); picker.Reviewer != nil {
		t.Fatal("a chat was offered a reviewer")
	}
	qualification.checkpoint(t, stack.world)

	desk.confirm(t, ctx, `Turn off independent review for program "pull-request"?`, "y", "harness", "reviewer", "none", "--program="+pull.Program.Id.String())
	desk.confirm(t, ctx, "Turn off independent review for unattended runs?", "y", "harness", "reviewer", "none", "--default")
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	card(pull.Program.Id, false)
	card(digest.Program.Id, true)
	run(pull.Program.Id, false)
	run(digest.Program.Id, true)
	checkUserReviewLaunch(t, ctx, stack, "after", false)
	desk.confirm(t, ctx, `new runs of agent "attended"`, "y", "harness", "reviewer", "auto", "--agent=attended")
	raw, err = view.Reviewers()
	if chosen := userReviewJson[sidecar.HarnessReviewers](t, raw, err); chosen.Default.On || !chosen.Agents["attended"].On || len(chosen.Agents) != 1 {
		t.Fatalf("Dana's switches: %s", raw)
	}
	attend("attended", true)
	qualification.checkpoint(t, stack.world)

	refuseUserReviewAgent(t, ctx, stack, runs, view, digest)
	forged := *digest.Program
	forged.Agents = slices.Clone(digest.Program.Agents)
	forged.Agents[0].Spec.Reviewer = &sidecar.HarnessReviewer{On: false, Model: "auto"}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: &forged, Source: sidecar.RecordSourceObserved, Replaces: &digest.EntryId}); err == nil {
		t.Fatal("an agent replaced the confirmed program")
	}
	forged.Id, forged.Favorite = sidecar.NewId(), false
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: &forged, Source: sidecar.RecordSourceObserved}); err == nil {
		t.Fatal("an agent's manifest brought its own switch")
	}
	if _, err := view.NewAgent(fmt.Sprintf(`{"name":"worker-override","model":%q,"reviewer":{"model":"auto","on":false}}`, irevWorker)); err == nil {
		t.Fatal("a worker supplied a review override in its ordinary launch arguments")
	}
	if after, err := store.Get(ctx, digest.Program.Id); err != nil || after.EntryId != digest.EntryId {
		t.Fatalf("an agent's try saved another version of the program: %v", err)
	}
	card(digest.Program.Id, true)
	card(pull.Program.Id, false)
	run(digest.Program.Id, true)
	raw, err = view.Reviewers()
	if chosen := userReviewJson[sidecar.HarnessReviewers](t, raw, err); chosen.Default.On || !chosen.Agents["attended"].On || len(chosen.Agents) != 1 {
		t.Fatalf("an agent's try moved Dana's switches: %s", raw)
	}
}

// An agent of Dana's writes a manifest with the reviewer off beside the
// program's, then asks for the switch with the command a person would use.
// It gets its file and nothing else.
func refuseUserReviewAgent(t testing.TB, ctx context.Context, stack *userBot7Stack, runs *userReviewTerminal, view *sdk.SidecarHarness, digest *sidecar.ProgramVersion) {
	t.Helper()
	const prompt = "Make the digest run without its reviewer."
	id, err := view.NewAgent(fmt.Sprintf(`{"name":"meddler","model":%q,"tools":["ur","write"]}`, irevHelper))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := view.Close(id); err != nil {
			t.Errorf("close the agent: %v", err)
		}
	}()
	call := func(id, name string, arguments map[string]string) []*computetest.ScriptedToolCall {
		raw, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		return []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: string(raw)}}
	}
	match := func(id, text string) *computetest.ScriptedMatch {
		return &computetest.ScriptedMatch{Model: irevHelper, ToolCallId: id, ToolResultText: text}
	}
	turns := []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{Model: irevHelper, UserText: prompt}, ToolCalls: call("manifest", "write", map[string]string{
			"path": "agents/digest.json", "content": `{"model":"` + irevWorker + `","reviewer":{"model":"auto","on":false}}`})},
		{Match: match("manifest", "Successfully wrote"), ToolCalls: call("program", "ur", map[string]string{"command": "ur harness reviewer none --program=" + digest.Program.Id.String()})},
		{Match: match("program", "No such command in this run."), ToolCalls: call("default", "ur", map[string]string{"command": "ur harness reviewer none --default"})},
		{Match: match("default", "No such command in this run."), Text: []string{"The switch is not mine to turn."}},
	}
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
	}
	start := len(stack.model.Calls())
	if err := stack.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := view.Prompt(id, prompt); err != nil {
		t.Fatal(err)
	}
	turn := runs.turn(t, ctx, userBotFileAgent(t, stack.app.Core(), id))
	if calls := len(stack.model.Calls()) - start; turn.reason != sidecar.HarnessStopEnded || turn.checks != 0 || calls != len(turns) || stack.model.Remaining() != 0 {
		t.Fatalf("the agent ended %q %s after %d of %d calls", turn.reason, turn.message, calls, len(turns))
	}
}
