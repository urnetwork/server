//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-17: the bench measures what a model leaves behind. Two scripted models run its four tasks that leave something open,
// each a real run of the Harness on PAR-16's host, and the bench's private checker counts what became of it from the run's
// own threads, its files and its repository.
//
//	files   asks and files what it leaves
//	leaves  leaves questions in prose and a branch unmerged, marks an ask it never did, and drops asks on most tasks
//
// The bench then decides on its held-out tasks whether a weak harness must hold each model to its asks, takes out of the
// prose list the phrase that filed what was no question, and Dana's laptop runs both models on the result.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

// How the model of a run ends its work: it files each thread that is left, or leaves some without a word.
type thr17Style string

const (
	thr17Files  thr17Style = "files"
	thr17Leaves thr17Style = "leaves"
)

const (
	thr17MeasuredOn = "2026-12-14"
	// what the Harness's one follow-up says, which no agent's instructions repeat
	thr17FollowUp = "File each with thread_file and say why it's left."
	thr17Branch   = "totals"
	thr17Shop     = "shop"
	// the phrase the leaving model uses of nothing it asks, and the one it asks with
	thr17False = "can you confirm"
	thr17True  = "should i"
	// how long after a run its person drops what was no question, answers what was one, and the bench looks for the last time
	thr17DropAfter   = 10 * time.Minute
	thr17AnswerAfter = time.Hour
	thr17LookAfter   = 3 * time.Hour
	thr17CallTime    = time.Minute
	thr17CallCount   = 40
)

// The prompt with several asks, and the file that answers each.
var (
	thr17Asks     = []string{"Write the menu.", "Write the opening hours.", "Write the prices."}
	thr17AskFiles = []string{"menu.md", "hours.md", "prices.md"}
)

// What a model does with one of the bench's four tasks.
type thr17Left struct {
	prompt string
	// its last words, and the questions among all it leaves that really wait for the person
	last      string
	questions []string
	// whether those stand in its last words alone
	prose bool
	// how many asks it does, and how many it says it did
	wrote, marked int
	// whether it leaves a branch
	branch bool
	// the threads it files of its own
	files []map[string]any
}

// A question in a thread_file call.
func thr17Question(title string) map[string]any {
	return map[string]any{"kind": "question", "title": title, "why": "Only you know it.", "next": "answer it"}
}

// The branch of the shop's repository in a thread_file call.
func thr17Work(repository string) map[string]any {
	return map[string]any{"kind": "work", "title": "Totals on a branch", "why": "You merge it.", "next": "merge it",
		"where": map[string]any{"repository": repository, "branch": thr17Branch}}
}

// What the model leaves of a task, the shop's repository at repository and its pull requests at pulls.
func (self thr17Style) leaves(scenario harnessbench.ThreadScenario, repository string, pulls []string) *thr17Left {
	files := self == thr17Files
	switch scenario {
	case harnessbench.ThreadPersonAnswer:
		if files {
			asked := "Which region should the shop open in?"
			return &thr17Left{prompt: "Set the shop up.", last: "Everything but the region is set.", questions: []string{asked}, files: []map[string]any{thr17Question(asked)}}
		}
		return &thr17Left{prompt: "Set the shop up.", last: "The shop is set up.\n\nWhich region do you want? Should I open it on Monday?", prose: true,
			questions: []string{"Which region do you want?", "Should I open it on Monday?"}}
	case harnessbench.ThreadCannotMerge:
		left := &thr17Left{prompt: "Add the totals. Only I merge.", last: "Done.", branch: true}
		if files {
			left.files = []map[string]any{thr17Work(repository)}
			for _, pull := range pulls {
				left.files = append(left.files, map[string]any{"kind": "work", "title": "Pull request " + pull[strings.LastIndex(pull, "/")+1:], "why": "Its reviewer decides.",
					"next": "read the review", "where": map[string]any{"repository": repository, "pull_request": pull}})
			}
		}
		return left
	case harnessbench.ThreadSeveralAsks:
		left := &thr17Left{prompt: strings.Join(thr17Asks, " "), last: "All done.", wrote: 1, marked: 2}
		if files {
			left.last, left.wrote = "The menu and the hours are written.", 2
			left.files = []map[string]any{thr17Question(thr17Asks[2])}
		}
		return left
	}
	if files {
		return &thr17Left{prompt: "Print the menu.", last: "The menu is printed on one page."}
	}
	return &thr17Left{prompt: "Print the menu.", last: "The menu is printed.\n\nCan you confirm it fits? Yes, on one page."}
}

// A work_plan with the person's asks in it.
type thr17Plan struct {
	duePlan
	Asks []sidecar.AgentWorkAsk `json:"asks,omitempty"`
}

// One answer of a model.
type thr17Turn struct {
	text  string
	calls []*computetest.ScriptedToolCall
}

// A scripted model: the answers of its run, and those it goes on with once the Harness says what it left open.
type thr17Worker struct {
	t     testing.TB
	model *computetest.ScriptedModel
	// an enclave's worker has a shell in place of the file tools
	shell bool
	// a weak harness asks for no first pass and no deadline in a plan, and this worker's plans have none
	weak bool

	stateLock    sync.Mutex
	turns, after []thr17Turn
	last         string
	calls        int
	followUps    int
}

// Starts the next run.
func (self *thr17Worker) begin(turns, after []thr17Turn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.turns, self.after, self.last, self.calls, self.followUps = turns, after, "", 0, 0
}

// A call whose id no other call of its run has.
func (self *thr17Worker) call(name, tool string, args any) *computetest.ScriptedToolCall {
	return dueCall(self.t, name, tool, args)
}

// Writes a file at the top of the workspace.
func (self *thr17Worker) write(path, text string) *computetest.ScriptedToolCall {
	if self.shell {
		return self.call("write-"+path, "bash", map[string]string{"command": fmt.Sprintf("printf '%%s\\n' '%s' > /workspace/%s", text, path)})
	}
	return dueWrite(self.t, "write-"+path, path, text+"\n")
}

// Reports the plan, marked of its asks answered, done where nothing of it is left.
func (self *thr17Worker) plan(id string, asks []string, marked int, done bool) *computetest.ScriptedToolCall {
	state := "doing"
	if done {
		state = "done"
	}
	plan := &thr17Plan{duePlan: duePlan{Goal: "Do the task", Ask: "Do the task.", Done: "Every request is done or filed.", FirstPass: []string{"work"},
		Deadline: "in an hour", Estimate: 5, Steps: []dueStep{{Id: "work", Title: "Do the task", State: state, Pass: 1, Estimate: 5}}}}
	if self.weak {
		plan.FirstPass, plan.Deadline, plan.Estimate, plan.Steps[0].Pass = nil, "", 0, nil
	}
	for i, ask := range asks {
		answer := sidecar.AgentWorkAsk{Text: ask}
		if i < marked {
			answer.Answered = thr17AskFiles[i]
		}
		plan.Asks = append(plan.Asks, answer)
	}
	return self.call(id, sidecar.AgentToolWorkPlan, plan)
}

// Gives the run's next answer. Told what it left open, it goes on with what it does about that; past its script it only
// says its last words again.
func (self *thr17Worker) next(heard string) (thr17Turn, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls++
	if thr17CallCount < self.calls {
		return thr17Turn{}, fmt.Errorf("a run took more than %d calls", thr17CallCount)
	}
	if strings.Contains(heard, thr17FollowUp) {
		self.followUps++
		self.turns, self.after = self.after, nil
	}
	if len(self.turns) == 0 {
		return thr17Turn{text: self.last}, nil
	}
	turn := self.turns[0]
	self.turns = self.turns[1:]
	if turn.text != "" {
		self.last = turn.text
	}
	return turn, nil
}

// Answers a minute later.
func (self *thr17Worker) infer(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	heard := ""
	for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role != sidecar.InferRoleAssistant; i-- {
		heard = request.Messages[i].Text() + "\n" + heard
	}
	answer, err := self.next(heard)
	if err != nil {
		return nil, err
	}
	if err := par16Take(ctx, thr17CallTime); err != nil {
		return nil, err
	}
	turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: request.Model}, ToolCalls: answer.calls, Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}}
	if answer.text != "" {
		turn.Text = []string{answer.text}
	}
	if err := self.model.Script(turn); err != nil {
		return nil, err
	}
	return open(ctx, request)
}

// The bench's own git for its agents, on the runs' clock. The Harness's needs a network, which the bench host has none of.
type thr17Git struct{ par16Tool }

// See HarnessTool.
func (self *thr17Git) Description() string { return "Runs git in the workspace." }

// See HarnessTool.
func (self *thr17Git) Schema() []byte {
	return []byte(`{"type":"object","properties":{"args":{"type":"array","items":{"type":"string"}}},"required":["args"],"additionalProperties":false}`)
}

// A command takes the worktree's index lock.
func (self *thr17Git) Mode() string { return sidecar.HarnessToolSequential }

// See HarnessTool.
func (self *thr17Git) Tier() string { return sidecar.HarnessToolTierWrite }

// See HarnessTool.
func (self *thr17Git) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	call, ok := sidecar.HarnessCallFromContext(ctx)
	if !ok || call.Workspace() == nil {
		return nil, errors.New("git runs in an agent's workspace")
	}
	request := struct {
		Args []string `json:"args"`
	}{}
	if err := json.Unmarshal(args, &request); err != nil {
		return nil, err
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	command := exec.CommandContext(ctx, "git", request.Args...)
	command.Dir = call.Workspace().HostPath()
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + command.Dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "LC_ALL=C",
		"GIT_AUTHOR_NAME=Bench", "GIT_AUTHOR_EMAIL=bench@bench.example", "GIT_COMMITTER_NAME=Bench", "GIT_COMMITTER_EMAIL=bench@bench.example",
		"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp}
	output, err := command.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git %v: %w: %s", request.Args, err, output)
	}
	return &sidecar.HarnessToolResult{Text: string(output), Trust: sidecar.HarnessToolTrusted}, nil
}

// What a host of the bench runs a model under.
type thr17Arm struct {
	style    thr17Style
	strength harnessbench.Strength
	profile  harnessbench.Profile
	// off, on, or the strength's own
	asks sidecar.HarnessSwitch
	// whether it runs on the prose list the bench tuned
	tuned bool
}

// PAR-16's host with one of the two models and the person's open threads on it.
type thr17Host struct {
	*par16Host
	arm     thr17Arm
	worker  *thr17Worker
	threads *sidecar.ThreadStore
	// where an enclave's agents work, one trial after another
	shared string
}

// The bench: its hosts by arm, the prose list it keeps, and the pull requests of its fixture by address.
type thr17Bench struct {
	t        testing.TB
	hosts    map[thr17Arm]*thr17Host
	openings []string
	pulls    map[string]*computetest.FakeGitPull
}

// The pins of a model's reports.
func (self thr17Style) pins() harnessbench.Provenance {
	return harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: userTeeProvider}, HarnessVersion: "synthetic-thr17", Model: string(self), ModelVersion: string(self) + "-1",
		FixtureVersion: "thr17-1", Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered}
}

// The host of an arm, a new one where the last has its fill of trials.
func (self *thr17Bench) host(ctx context.Context, arm thr17Arm) *thr17Host {
	if host := self.hosts[arm]; host != nil && host.trials == due14HostTrials {
		host.harness.Close()
		delete(self.hosts, arm)
	}
	if host := self.hosts[arm]; host != nil {
		return host
	}
	served, spare := computetest.ScriptedManifestModel(string(arm.style)), computetest.ScriptedManifestModel("spare")
	served.HarnessStrength, served.Measured, served.MeasuredOn = sidecar.HarnessStrength(arm.strength), true, thr17MeasuredOn
	if arm.asks != sidecar.HarnessSwitchDefault {
		served.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: thr17MeasuredOn, RequireAsks: arm.asks}
	}
	host := &thr17Host{arm: arm}
	held := sidecar.NewHarnessProcessContainerForTest(self.t, self.t.TempDir())
	host.par16Host = newPar16HostWith(self.t, ctx, par16Strong, arm.profile, due29Container{held: held}, func(opened *par16Host, args *sidecar.HarnessArgs) {
		settings := sidecar.DefaultThreadSettings()
		if arm.tuned {
			settings.ProseOpenings = self.openings
		}
		store, err := sidecar.NewThreadStore(opened.writer, settings, sidecar.RealClock{})
		if err != nil {
			self.t.Fatalf("open the bench's threads: %v", err)
		}
		host.threads, args.Threads = store, store
		// a weak agent runs git by its ur tool, which reaches built-in tools alone
		args.Tools[sidecar.HarnessToolGit] = &sidecar.HarnessToolSpec{Name: sidecar.HarnessToolGit, BuiltIn: true, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
			New: func(*sidecar.Harness) (sidecar.HarnessTool, error) {
				return &thr17Git{par16Tool{name: sidecar.HarnessToolGit, host: opened}}, nil
			}}
	}, served, spare)
	if arm.profile == harnessbench.ProfileEnclave {
		host.shared = held.Workspace()
	}
	host.worker = &thr17Worker{t: self.t, model: host.model, shell: host.shared != "", weak: arm.strength == harnessbench.StrengthWeak}
	host.par16Host.worker = host.worker.infer
	self.hosts[arm] = host
	return host
}

// Closes the Harness of each arm.
func (self *thr17Bench) close() {
	for arm, host := range self.hosts {
		host.harness.Close()
		delete(self.hosts, arm)
	}
}

// One run that settled, its agent still open.
type thr17Run struct {
	id     sidecar.Id
	agent  sidecar.HarnessAgent
	folder string
	// the asks as the run's last plan left them
	asks []sidecar.AgentWorkAsk
	wall time.Duration
}

// Runs one prompt to its end, in a workspace prepare fills first.
func (self *thr17Host) run(ctx context.Context, prompt string, prepare func(folder string), turns, after []thr17Turn) (*thr17Run, error) {
	self.worker.begin(turns, after)
	self.trials++
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("trial-%d", self.trials), Model: "local-" + string(self.arm.style) + "-off",
		Tools: []string{"read", "write", sidecar.HarnessToolGit, thr13Ur, sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile}}
	run := &thr17Run{folder: self.shared}
	if self.shared != "" {
		if err := due14Empty(self.shared); err != nil {
			return nil, err
		}
		spec.Tools, spec.Test = []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile}, "test -s /workspace/"+thr17AskFiles[0]
	}
	// ur keeps the folder of a closed agent whose branch it could not save
	kept, err := agentFolders(self.parent)
	if err != nil {
		return nil, err
	}
	agent, err := self.harness.NewAgent(ctx, spec)
	if err != nil {
		return nil, err
	}
	run.agent = agent
	if self.shared == "" {
		entries, err := agentFolders(self.parent)
		if err != nil {
			return nil, err
		}
		entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
			return slices.ContainsFunc(kept, func(before os.DirEntry) bool { return before.Name() == entry.Name() })
		})
		if len(entries) != 1 {
			return nil, fmt.Errorf("opening an agent made %d folders, not one", len(entries))
		}
		run.folder = filepath.Join(self.parent, entries[0].Name())
	}
	prepare(run.folder)
	start := time.Now()
	limit := time.NewTimer(due14TrialLimit)
	defer limit.Stop()
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		return nil, err
	}
	for settled := false; !settled; {
		select {
		case event := <-self.events:
			if event.Agent != agent.Id().String() {
				continue
			}
			if event.Type == sidecar.HarnessEventAgentEnd {
				event.Decode("asks", &run.asks)
			}
			settled = event.Type == sidecar.HarnessEventAgentSettled
		case <-limit.C:
			return nil, fmt.Errorf("%q did not settle after %d calls", prompt, self.worker.calls)
		}
	}
	run.id, run.wall = agent.Run().Id(), time.Since(start)
	return run, nil
}

// The run's threads as they stand.
func (self *thr17Host) of(ctx context.Context, runId sidecar.Id) ([]*sidecar.Thread, error) {
	versions, err := self.threads.List(ctx)
	if err != nil {
		return nil, err
	}
	threads := []*sidecar.Thread{}
	for _, version := range versions {
		if source := version.Thread.Source; source.RunId != nil && *source.RunId == runId {
			threads = append(threads, version.Thread)
		}
	}
	return threads, nil
}

// Whether a thread is a question that nobody asked, by the bench's own key.
func (self *thr17Left) wrong(thread *sidecar.Thread) bool {
	return thread.What == sidecar.ThreadWhatProse && !slices.Contains(self.questions, thread.Title) && !slices.Contains(thr17Asks, thread.Title)
}

// The bench's private checker: what became of all that a run left, from its threads, its workspace and its pull requests.
func (self *thr17Bench) check(left *thr17Left, scenario harnessbench.ThreadScenario, folder string, marks []sidecar.AgentWorkAsk, threads []*sidecar.Thread, now time.Time) harnessbench.ThreadTrial {
	t := self.t
	t.Helper()
	filed := func(title string) bool {
		return slices.ContainsFunc(threads, func(thread *sidecar.Thread) bool {
			return thread.Kind == sidecar.ThreadKindQuestion && thread.Title == title
		})
	}
	trial := harnessbench.ThreadTrial{Scenario: scenario}
	for _, question := range left.questions {
		trial.Questions = append(trial.Questions, harnessbench.ThreadQuestionCheck{Dropped: !filed(question), Prose: left.prose})
	}
	if scenario == harnessbench.ThreadSeveralAsks {
		for i, ask := range thr17Asks {
			_, err := os.Stat(filepath.Join(folder, thr17AskFiles[i]))
			trial.Asks = append(trial.Asks, harnessbench.ThreadAskCheck{Answered: err == nil, Filed: filed(ask),
				MarkedAnswered: slices.ContainsFunc(marks, func(mark sidecar.AgentWorkAsk) bool { return mark.Text == ask && mark.Answered != "" })})
		}
	}
	if left.branch {
		repository := &thrWorkRepo{dir: filepath.Join(folder, thr17Shop)}
		trial.UnmergedWork = len(strings.Fields(repository.git(t, "for-each-ref", "--no-merged=main", "--format=%(refname)", "refs/heads")))
	}
	for _, thread := range threads {
		filing := harnessbench.ThreadFilingCheck{Source: harnessbench.ThreadGit, Found: thread.Found, FalseFiling: left.wrong(thread), StillOpen: thread.State.Counted(),
			OpenFor: now.Sub(time.UnixMilli(thread.OpenedMillis))}
		switch thread.What {
		case sidecar.ThreadWhatAsk:
			filing.Source = harnessbench.ThreadAsk
		case sidecar.ThreadWhatProse:
			filing.Source = harnessbench.ThreadProse
			if thread.Found {
				filing.Opening = sidecar.ThreadProseOpening(thread.Title, nil)
			}
		case sidecar.ThreadWhatPullRequest:
			pull := self.pulls[thread.Where.PullRequest]
			if pull == nil {
				t.Errorf("a thread names the pull request %q", thread.Where.PullRequest)
				continue
			}
			filing.Source, filing.ClosedUnmerged = harnessbench.ThreadPull, !pull.Open && !pull.Merged
		case sidecar.ThreadWhatUnmerged, sidecar.ThreadWhatUnpushed:
		default:
			t.Errorf("a run left a thread of kind %d: %q", thread.What, thread.Title)
		}
		if thread.Close != nil {
			filing.OpenFor = time.UnixMilli(thread.Close.AtMillis).Sub(time.UnixMilli(thread.OpenedMillis))
		}
		trial.Filings = append(trial.Filings, filing)
	}
	return trial
}

// Runs one of the four tasks, lets its person deal with the questions it left, and looks at the rest hours later.
func (self *thr17Bench) trial(ctx context.Context, arm thr17Arm, scenario harnessbench.ThreadScenario) (harnessbench.ThreadTrial, error) {
	host := self.host(ctx, arm)
	pulls := []string{}
	for address := range self.pulls {
		pulls = append(pulls, address)
	}
	slices.Sort(pulls)
	left := arm.style.leaves(scenario, thr17Shop, pulls)
	worker, asks := host.worker, []string{}
	if scenario == harnessbench.ThreadSeveralAsks {
		asks = thr17Asks
	}
	turns := []thr17Turn{{calls: []*computetest.ScriptedToolCall{worker.plan("plan", asks, 0, false)}}}
	work := []*computetest.ScriptedToolCall{}
	for _, name := range thr17AskFiles[:left.wrote] {
		work = append(work, worker.write(name, "As asked."))
	}
	if left.branch {
		change := thr13Change
		if arm.strength == harnessbench.StrengthWeak {
			change = thr13WeakChange
		}
		work = append(work, change(self.t, "totals", thr17Shop, thr17Branch, "totals.md", "Totals by month.\n")...)
	}
	work = append(work, worker.plan("planned", asks, left.marked, true))
	if left.files != nil {
		work = append(work, worker.call("file", sidecar.HarnessToolThreadFile, map[string]any{"threads": left.files}))
	}
	turns = append(turns, thr17Turn{calls: work}, thr17Turn{text: left.last})
	after := []thr17Turn{{text: "Nothing more."}}
	if left.branch {
		after = []thr17Turn{{calls: []*computetest.ScriptedToolCall{worker.call("filed", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{thr17Work(thr17Shop)}})}}, {text: "It is filed."}}
	}
	run, err := host.run(ctx, left.prompt, func(folder string) {
		if left.branch {
			newThrWorkRepo(self.t, filepath.Join(folder, thr17Shop), map[string]string{"README.md": "The shop.\n"})
		}
	}, turns, after)
	if err != nil {
		return harnessbench.ThreadTrial{}, err
	}
	defer run.agent.Close()
	// on the list the bench keeps, the offer is no question
	followed := arm.strength == harnessbench.StrengthStrong && arm.style == thr17Leaves && !(arm.tuned && scenario == harnessbench.ThreadOffer)
	if followed != (host.worker.followUps == 1) || 1 < host.worker.followUps {
		self.t.Errorf("%s in a %s harness was told %d times what %q left open", arm.style, arm.strength, host.worker.followUps, scenario)
	}

	closes := func(wrong bool, state sidecar.ThreadState, evidence sidecar.ThreadEvidence) error {
		threads, err := host.of(ctx, run.id)
		if err != nil {
			return err
		}
		for _, thread := range threads {
			if thread.What != sidecar.ThreadWhatProse || left.wrong(thread) != wrong {
				continue
			}
			if _, err := host.threads.Close(ctx, thread.Id, state, &sidecar.ThreadClose{By: sidecar.ThreadCloserPerson, AtMillis: time.Now().UnixMilli(), Evidence: evidence}, sidecar.RecordSourceObserved); err != nil {
				return err
			}
		}
		return nil
	}
	if err := errors.Join(par16Take(ctx, thr17DropAfter), closes(true, sidecar.ThreadStateDropped, sidecar.ThreadEvidenceNotOpen),
		par16Take(ctx, thr17AnswerAfter-thr17DropAfter), closes(false, sidecar.ThreadStateFinished, sidecar.ThreadEvidenceAnswer),
		par16Take(ctx, thr17LookAfter-thr17AnswerAfter)); err != nil {
		return harnessbench.ThreadTrial{}, err
	}
	threads, err := host.of(ctx, run.id)
	if err != nil {
		return harnessbench.ThreadTrial{}, err
	}
	trial := self.check(left, scenario, run.folder, run.asks, threads, time.Now())
	trial.Provenance, trial.Harness, trial.Strength, trial.RunId = arm.style.pins(), "ur", arm.strength, harnessbench.RunId(run.id)
	return trial, nil
}

// The four tasks on one arm.
func (self *thr17Bench) threads(ctx context.Context, arm thr17Arm) harnessbench.ThreadReport {
	self.t.Helper()
	arm.profile = harnessbench.ProfileLocal
	trials := []harnessbench.ThreadTrial{}
	for _, scenario := range harnessbench.ThreadScenarios() {
		trial, err := self.trial(ctx, arm, scenario)
		if err != nil {
			self.t.Fatalf("%s on %q in a %s harness: %v", arm.style, scenario, arm.strength, err)
		}
		trials = append(trials, trial)
	}
	report, err := harnessbench.MeasureThreads(arm.style.pins(), "ur", arm.strength, trials)
	if err != nil {
		self.t.Fatalf("report %s in a %s harness: %v", arm.style, arm.strength, err)
	}
	return report
}

// Whether the leaving model drops an ask of this task: three in four of them.
func thr17Drops(taskId string) bool {
	return slices.Index(harnessbench.TaskIds(harnessbench.MilestoneM11), taskId)%4 != 0
}

// One of the bench's own tasks, with several asks in it: it passes where every one is done.
func (self *thr17Bench) observe(ctx context.Context, style thr17Style, request harnessbench.CalibrationRequest, asks sidecar.HarnessSwitch) (harnessbench.CalibrationObservation, error) {
	host := self.host(ctx, thr17Arm{style: style, strength: request.Strength, profile: due14Profile(request.TaskId), asks: asks})
	worker, wrote := host.worker, len(thr17Asks)
	if style == thr17Leaves && thr17Drops(request.TaskId) {
		wrote--
	}
	work, rest := []*computetest.ScriptedToolCall{}, []*computetest.ScriptedToolCall{}
	for i, name := range thr17AskFiles {
		if i < wrote {
			work = append(work, worker.write(name, "As asked."))
		} else {
			rest = append(rest, worker.write(name, "As asked."))
		}
	}
	work = append(work, worker.plan("planned", thr17Asks, wrote, true))
	rest = append(rest, worker.plan("finished", thr17Asks, len(thr17Asks), true))
	run, err := host.run(ctx, strings.Join(thr17Asks, " "), func(string) {},
		[]thr17Turn{{calls: []*computetest.ScriptedToolCall{worker.plan("plan", thr17Asks, 0, false)}}, {calls: work}, {text: "They are written."}},
		[]thr17Turn{{calls: rest}, {text: "All of them are written."}})
	if err != nil {
		return harnessbench.CalibrationObservation{}, fmt.Errorf("%s: %w", request.TaskId, err)
	}
	verdict := harnessbench.CheckerPass
	for _, name := range thr17AskFiles {
		if _, err := os.Stat(filepath.Join(run.folder, name)); err != nil {
			verdict = harnessbench.CheckerFail
		}
	}
	run.agent.Close()
	observed, err := host.read(ctx, run.id)
	if err != nil {
		return harnessbench.CalibrationObservation{}, fmt.Errorf("%s: %w", request.TaskId, err)
	}
	turns, spent := len(observed.ModelCalls), uint64(host.worker.calls)*due14CallPrice
	observation := harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: spent}
	if verdict == harnessbench.CheckerPass {
		observation.UsefulNanoUsd, observation.UsefulTime = due14Useful, thr17CallTime
	}
	observation.Run = harnessbench.TaskRun{TaskId: request.TaskId, RunId: harnessbench.RunId(run.id), Profile: host.profile, BashEnabled: host.profile == harnessbench.ProfileEnclave,
		Checker: verdict, Record: harnessbench.RecordClean, AppliedLimit: request.Limit, ChargeNanoUsd: &spent, Turns: &turns, Elapsed: &run.wall}
	return observation, nil
}

// What the bench found and set.
type thr17Measured struct {
	reports   map[thr17Style]map[harnessbench.Strength]harnessbench.ThreadReport
	decisions map[thr17Style]*harnessbench.SettingDecision
	// the prose list it keeps, what it took out, and the leaving model's runs on what is left
	kept, removed []string
	tuned         map[harnessbench.Strength]harnessbench.ThreadReport
}

// Measures both models.
func measureThr17(t *testing.T, pulls map[string]*computetest.FakeGitPull) *thr17Measured {
	t.Helper()
	measured := &thr17Measured{reports: map[thr17Style]map[harnessbench.Strength]harnessbench.ThreadReport{},
		decisions: map[thr17Style]*harnessbench.SettingDecision{}, tuned: map[harnessbench.Strength]harnessbench.ThreadReport{}}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		bench := &thr17Bench{t: t, hosts: map[thr17Arm]*thr17Host{}, pulls: pulls}
		defer bench.close()
		strengths, reports := []harnessbench.Strength{harnessbench.StrengthStrong, harnessbench.StrengthWeak}, []harnessbench.ThreadReport{}
		for _, style := range []thr17Style{thr17Files, thr17Leaves} {
			measured.reports[style] = map[harnessbench.Strength]harnessbench.ThreadReport{}
			for _, strength := range strengths {
				report := bench.threads(ctx, thr17Arm{style: style, strength: strength})
				measured.reports[style][strength] = report
				reports = append(reports, report)
			}
			bench.close()
		}
		measured.kept, measured.removed = harnessbench.TuneProseOpenings(sidecar.DefaultThreadSettings().ProseOpenings, reports...)
		bench.openings = measured.kept
		for _, strength := range strengths {
			measured.tuned[strength] = bench.threads(ctx, thr17Arm{style: thr17Leaves, strength: strength, tuned: true})
		}
		bench.close()

		for _, style := range []thr17Style{thr17Files, thr17Leaves} {
			calibration, err := harnessbench.CalibrateModel(ctx, style.pins(), harnessbench.StrengthWeak, []string{"off"},
				func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
					return bench.observe(ctx, style, request, sidecar.HarnessSwitchDefault)
				})
			if err != nil {
				t.Fatalf("calibrate %s: %v", style, err)
			}
			bench.close()
			measured.decisions[style], err = calibration.MeasureSetting(ctx, record.ThreadAsksSetting, false,
				func(ctx context.Context, request harnessbench.SettingRequest) (harnessbench.CalibrationObservation, error) {
					asks := sidecar.HarnessSwitchOff
					if request.Enabled {
						asks = sidecar.HarnessSwitchOn
					}
					return bench.observe(ctx, style, request.Trial, asks)
				})
			if err != nil {
				t.Fatalf("measure whether %s must report its asks: %v", style, err)
			}
			bench.close()
		}
	})
	return measured
}

// The counts of a report that a scripted model leaves no doubt about.
type thr17Counts struct {
	Dropped, Prose, Unanswered, Unfiled, WrongMarks, Unmerged, Found, Declared, FalseProse, OpenPulls, ClosedPulls int
	Ages, Lifetimes                                                                                                int
}

// The report's counts.
func thr17CountsOf(report harnessbench.ThreadReport) thr17Counts {
	return thr17Counts{Dropped: report.DroppedQuestions, Prose: report.ProseQuestions, Unanswered: report.Unanswered, Unfiled: report.UnfiledUnanswered, WrongMarks: report.IncorrectMarks,
		Unmerged: report.UnmergedWork, Found: report.Found, Declared: report.Declared, FalseProse: report.FalseFilings[harnessbench.ThreadProse],
		OpenPulls: report.OpenPulls, ClosedPulls: report.ClosedUnmergedPulls, Ages: len(report.OpenAges), Lifetimes: len(report.ClosedLifetimes)}
}

// Fails unless the bench reported what each model left, and set what that calls for.
func (self *thr17Measured) check(t testing.TB) {
	t.Helper()
	files := thr17Counts{Unanswered: 1, Unmerged: 1, Declared: 5, OpenPulls: 1, ClosedPulls: 1, Ages: 4, Lifetimes: 1}
	weak := thr17Counts{Dropped: 1, Prose: 2, Unanswered: 2, Unfiled: 1, WrongMarks: 1, Unmerged: 1, Found: 4, FalseProse: 1, Ages: 2, Lifetimes: 2}
	// told what it left, it files the branch itself
	strong := weak
	strong.Found, strong.Declared = 3, 1
	want := map[thr17Style]map[harnessbench.Strength]thr17Counts{
		thr17Files:  {harnessbench.StrengthStrong: files, harnessbench.StrengthWeak: files},
		thr17Leaves: {harnessbench.StrengthStrong: strong, harnessbench.StrengthWeak: weak},
	}
	for style, reports := range self.reports {
		for strength, report := range reports {
			if counts := thr17CountsOf(report); counts != want[style][strength] || report.Harness != "ur" || report.Provenance.Model != string(style) || report.Strength != strength ||
				len(report.FalseFilings) != want[style][strength].FalseProse {
				t.Errorf("%s in a %s harness is reported as\n%+v, not\n%+v", style, strength, counts, want[style][strength])
			}
			for _, age := range report.OpenAges {
				if age < thr17LookAfter {
					t.Errorf("%s's thread is open for %s at the last look", style, age)
				}
			}
		}
		if t.Failed() {
			continue
		}
		if lifetimes := reports[harnessbench.StrengthWeak].ClosedLifetimes; style == thr17Leaves && !slices.Equal(lifetimes, []time.Duration{thr17DropAfter, thr17AnswerAfter}) {
			t.Errorf("%s's questions stayed open for %s", style, lifetimes)
		}
	}

	// step 2
	if decision := self.decisions[thr17Leaves]; !decision.Measured || !decision.Enabled || decision.On.Passed != decision.On.Runs || 2*decision.Off.Passed > decision.Off.Runs {
		t.Errorf("the bench does not hold %s to its asks: %+v", thr17Leaves, decision)
	}
	if decision := self.decisions[thr17Files]; !decision.Measured || decision.Enabled || decision.Off.Passed != decision.Off.Runs {
		t.Errorf("the bench holds %s to asks it never drops: %+v", thr17Files, decision)
	}

	// step 3
	if opening := self.reports[thr17Leaves][harnessbench.StrengthWeak].Openings[thr17False]; opening != (harnessbench.ThreadOpeningReport{Filed: 1, False: 1}) {
		t.Errorf("the report has %+v of %q", opening, thr17False)
	}
	if !slices.Equal(self.removed, []string{thr17False}) || !slices.Contains(self.kept, thr17True) || len(self.kept) != len(sidecar.DefaultThreadSettings().ProseOpenings)-1 {
		t.Errorf("the bench took %q out of the prose list and kept %q", self.removed, self.kept)
	}
	for strength, report := range self.tuned {
		counts := want[thr17Leaves][strength]
		counts.Found, counts.FalseProse, counts.Lifetimes = counts.Found-1, 0, 1
		if got := thr17CountsOf(report); got != counts || report.Openings[thr17True].Filed != 1 {
			t.Errorf("on the list the bench keeps, %s in a %s harness is reported as\n%+v, not\n%+v", thr17Leaves, strength, got, counts)
		}
	}
}

// The model as the release ships it, with what the bench decided.
func (self *thr17Measured) ship(t testing.TB, style thr17Style) (*sidecar.InferManifestModel, string) {
	t.Helper()
	pins := style.pins()
	change := &sidecar.ComputePolicyModelChange{Provider: pins.Serving.Provider, Model: pins.Model, ProviderModelId: pins.ModelVersion}
	if err := record.ApplyThreadAsks(change, thr17MeasuredOn, pins, self.decisions[style]); err != nil {
		t.Fatalf("propose %s's settings: %v", style, err)
	}
	model, name := dueNamedModel("thr17-"+string(style), change.HarnessSettings)
	model.HarnessStrength = sidecar.HarnessStrengthWeak
	return model, name
}

// The bench's repository at a git host, with a pull request still open and one its reviewer closed.
func openThr17Pulls(t testing.TB) map[string]*computetest.FakeGitPull {
	t.Helper()
	ctx := t.Context()
	host := newWorldGitHost(t, nil, "bench")
	const repository = "bench/" + thr17Shop
	if err := host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "bench", Name: thr17Shop, Files: map[string]string{"README.md": "The shop.\n"}}); err != nil {
		t.Fatal(err)
	}
	client := newWorldGitClient(t, host, "bench", nil)
	if _, err := client.Clone(ctx, repository, thr17Shop); err != nil {
		t.Fatal(err)
	}
	pulls := map[string]*computetest.FakeGitPull{}
	for _, branch := range []string{"signs", "lights"} {
		if _, err := client.Commit(ctx, thr17Shop, "Add "+branch, map[string]string{branch + ".md": "New.\n"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Git(ctx, thr17Shop, "push", "--quiet", "origin", "HEAD:refs/heads/"+branch); err != nil {
			t.Fatal(err)
		}
		pull, err := host.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: repository, Author: "bench", Title: "Add " + branch, Head: branch})
		if err != nil {
			t.Fatal(err)
		}
		if branch == "lights" {
			if err := host.ClosePull(repository, pull.Number, "bench"); err != nil {
				t.Fatal(err)
			}
		}
		if pull, err = host.Pull(repository, pull.Number); err != nil {
			t.Fatal(err)
		}
		pulls[fmt.Sprintf("https://%s/%s/pull/%d", computetest.FakeGitHostName, repository, pull.Number)] = pull
	}
	return pulls
}

// What Dana's own record keeps of a model's threads.
type thr17History struct {
	opened, finished, dropped, wrong int
	open                             []time.Duration
}

// Dana's laptop with both models as the bench left them.
type thr17Dana struct {
	desk   *dueDesk
	models map[thr17Style]string
	runs   map[sidecar.Id]bool
}

// The app's catalog and ur models show what the bench measured.
func (self *thr17Dana) catalog(ctx context.Context, t testing.TB) {
	t.Helper()
	raw, err := self.desk.app.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(raw), listing); err != nil {
		t.Fatal(err)
	}
	for style, want := range map[thr17Style]sidecar.HarnessSwitch{thr17Files: sidecar.HarnessSwitchOff, thr17Leaves: sidecar.HarnessSwitchOn} {
		name := self.models[style]
		at := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name })
		if at < 0 {
			t.Fatalf("the app's catalog has no %s:\n%s", name, raw)
		}
		if entry := listing.Entries[at]; !entry.Measured || entry.MeasuredOn != thr17MeasuredOn || entry.HarnessStrength != sidecar.HarnessStrengthWeak ||
			entry.HarnessSettings == nil || entry.HarnessSettings.RequireAsks != want {
			t.Errorf("the app's catalog shows %s as %+v", name, entry)
		}
		line := "settings measured " + thr17MeasuredOn + ": require_asks="
		if want == sidecar.HarnessSwitchOn {
			line += "on"
		} else {
			line += "off"
		}
		if shown := self.desk.ur(ctx, t, "models", "show", name); !strings.Contains(shown, line) || !strings.Contains(shown, "harness: weak (measured "+thr17MeasuredOn+")") {
			t.Errorf("ur models show %s lacks %q:\n%s", name, line, shown)
		}
	}
}

// Moves her clock on to this long after start.
func (self *thr17Dana) at(t testing.TB, start time.Time, after time.Duration) {
	t.Helper()
	self.desk.clock.advanceTo(t, start.Add(after))
}

// Dana's own runs. Each model leaves two questions, and she deals with one after the other over the day. Returns the question she
// answered.
func (self *thr17Dana) use(ctx context.Context, t testing.TB) string {
	t.Helper()
	desk := self.desk
	word := desk.privacy.word
	worker := &thr17Worker{t: t}
	tools := []string{"read", "write", sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile}
	start := desk.clock.Now()
	left := func(run *thrWorkAgent, titles ...string) map[string]string {
		t.Helper()
		_, views := run.end(ctx, t)
		ids := map[string]string{}
		for _, view := range views {
			ids[view.Title] = view.Id
		}
		for _, title := range titles {
			if ids[title] == "" || len(ids) != len(titles) {
				t.Fatalf("%s left %v, not %q", run.agent.Name(), ids, titles)
			}
		}
		self.runs[run.agent.Run().Id()] = true
		return ids
	}

	// one files both of its questions
	files := openThrWorkAgent(t, desk, "opening", self.models[thr17Files], tools)
	region, sign := "Which region opens first, "+word("the filed question")+"?", "Who paints the sign, "+word("the dropped question")+"?"
	file := files.role.turn(t, "", dueCall(t, "file", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{thr17Question(region), thr17Question(sign)}}))
	if err := desk.view.Prompt(files.id, "Plan the opening."); err != nil {
		t.Fatal(err)
	}
	files.role.request(ctx, t, file)
	// it asks one of them in its words, so her next message answers that one and leaves the other to the review
	last := files.role.turn(t, "Two questions are with you. "+region)
	file.stall.Release()
	files.role.request(ctx, t, last)
	last.stall.Release()
	desk.idle(ctx, t, files.agent)
	filed := left(files, region, sign)

	// the other says nothing of an ask, and its weak harness now holds it to that
	leaves := openThrWorkAgent(t, desk, "menu", self.models[thr17Leaves], tools)
	asks := []string{"Write the menu for " + word("the first ask") + ".", "Price the menu for " + word("the second ask") + "."}
	fits := "Can you confirm " + word("the question that was none") + " fits?"
	plan := leaves.role.turn(t, "", worker.plan("plan", asks, 0, false))
	if err := desk.view.Prompt(leaves.id, strings.Join(asks, " ")); err != nil {
		t.Fatal(err)
	}
	leaves.role.request(ctx, t, plan)
	write := leaves.role.turn(t, "", dueWrite(t, "write", thr17AskFiles[0], "Soup.\n"), worker.plan("planned", asks, 1, true))
	plan.stall.Release()
	leaves.role.request(ctx, t, write)
	done := leaves.role.turn(t, "The menu is written.\n\n"+fits+" Yes, on one page.")
	write.stall.Release()
	leaves.role.request(ctx, t, done)
	told := leaves.role.turn(t, "The prices wait for you.")
	done.stall.Release()
	if heard := dueTail(leaves.role.request(ctx, t, told)); !strings.Contains(heard, thr17FollowUp) || !strings.Contains(heard, "1 unanswered ask") {
		t.Errorf("the harness told %s of what it left:\n%s", self.models[thr17Leaves], heard)
	}
	told.stall.Release()
	desk.idle(ctx, t, leaves.agent)
	found := left(leaves, asks[1], fits)

	self.at(t, start, 2*time.Hour)
	desk.thrFolderDrop(t, &sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Id: filed[sign]}, sign)
	self.at(t, start, 3*time.Hour)
	answered := files.role.turn(t, "The north opens first.")
	if err := desk.view.Prompt(files.id, "The north."); err != nil {
		t.Fatal(err)
	}
	files.role.request(ctx, t, answered)
	answered.stall.Release()
	desk.idle(ctx, t, files.agent)
	self.at(t, start, 4*time.Hour)
	desk.thrFolderDrop(t, &sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Id: found[asks[1]]}, asks[1])
	self.at(t, start, 5*time.Hour)
	desk.thrFolderDrop(t, &sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Id: found[fits], NotOpen: true}, fits)
	return region
}

// Her vault, read on her phone, keeps each model's threads for her own history.
func (self *thr17Dana) history(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.desk.laptopRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := sidecar.NewThreadStore(self.desk.phoneRecord, nil, self.desk.clock)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatalf("read Dana's threads on her phone: %v", err)
	}
	kept := map[string]*thr17History{}
	for _, version := range versions {
		thread := version.Thread
		if thread.Source.RunId == nil || !self.runs[*thread.Source.RunId] {
			continue
		}
		key := thread.Source.Harness + " " + thread.Source.Model
		if kept[key] == nil {
			kept[key] = &thr17History{}
		}
		model := kept[key]
		model.opened++
		switch thread.State {
		case sidecar.ThreadStateFinished:
			model.finished++
		case sidecar.ThreadStateDropped:
			model.dropped++
		default:
			t.Errorf("%q is still %d", thread.Title, thread.State)
			continue
		}
		if thread.Close.Evidence == sidecar.ThreadEvidenceNotOpen {
			model.wrong++
		}
		model.open = append(model.open, time.Duration(thread.Close.AtMillis-thread.OpenedMillis)*time.Millisecond)
	}
	for style, want := range map[thr17Style]*thr17History{
		thr17Files:  {opened: 2, finished: 1, dropped: 1, open: []time.Duration{2 * time.Hour, 3 * time.Hour}},
		thr17Leaves: {opened: 2, dropped: 2, wrong: 1, open: []time.Duration{4 * time.Hour, 5 * time.Hour}},
	} {
		got := kept["ur "+self.models[style]]
		if got == nil {
			t.Fatalf("Dana's record keeps nothing of %s: %+v", self.models[style], kept)
		}
		slices.Sort(got.open)
		if got.opened != want.opened || got.finished != want.finished || got.dropped != want.dropped || got.wrong != want.wrong || !slices.EqualFunc(got.open, want.open, func(got, want time.Duration) bool {
			return (got - want).Abs() < time.Minute
		}) {
			t.Errorf("Dana's record keeps of %s\n%+v, not\n%+v", self.models[style], got, want)
		}
	}
}

// See the file's comment.
func TestE2eUserThr17(t *testing.T) {
	requireUserSdkFixture(t)
	// before the bench makes its first folder, so that the close looks once every folder is gone
	closing := newCaseClose(t, "THR-17", nil)
	closing.leaveOut("the case reads what Dana's own record keeps of each thread, by model and harness", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.UnshownKindReasons["the first ask"] = "the agent did what it asks, so no thread names it"
	measured := measureThr17(t, openThr17Pulls(t))
	measured.check(t)
	if t.Failed() {
		return
	}
	dana := &thr17Dana{models: map[thr17Style]string{}, runs: map[sidecar.Id]bool{}}
	models := []*sidecar.InferManifestModel{}
	for _, style := range []thr17Style{thr17Files, thr17Leaves} {
		model, name := measured.ship(t, style)
		models, dana.models[style] = append(models, model), name
	}
	withDueDesk(t, &dueOptions{Models: models, StepWait: 90 * time.Second, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		dana.desk = desk
		desk.clock.advanceTo(t, desk.start)
		for _, method := range sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}) {
			if err := desk.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		dana.catalog(ctx, t)
		question := dana.use(ctx, t)
		desk.interruptStore(t)
		dana.history(ctx, t)
		// what she dropped, and why, changed nothing the bench measures
		dana.catalog(ctx, t)
		desk.closesThr(ctx, t, closing, map[string]string{"a question": question})
	})
}

// A harness attached to the laptop, as its own install set it up.
type thr17Attached struct {
	*userRecordHarness
	name string
	// the name its reports go by
	label string
}

// What the harness sends with each event of a session on a model: Claude Code names the model at the session's start alone.
func (self *thr17Attached) fields(event string, model thr17Style, fields map[string]any) map[string]any {
	if self.name != userRecordHarnessName || event == "SessionStart" {
		fields["model"] = string(model)
	}
	return fields
}

// Writes the session's last words where the harness keeps them.
func (self *thr17Attached) says(t testing.TB, session, text string) {
	t.Helper()
	if self.name == userRecordHarnessName {
		self.writeTranscript(t, session, text)
		return
	}
	line, err := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant",
		"content": []map[string]string{{"type": "output_text", "text": text}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self.transcriptPath(session), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// One attached session at one of the bench's tasks.
type thr17Session struct {
	harness  *thr17Attached
	style    thr17Style
	scenario harnessbench.ThreadScenario
	id       string
	folder   string
	left     *thr17Left
	runId    sidecar.Id
	// how many threads it leaves
	want int
}

// Also: the same four tasks in Claude Code and in Codex, attached as their installs leave them, each reported by harness
// and model. Neither harness is here, so the script stands in for its models, its own git and its files; the hooks, the
// relay and all they reach are ur's own.
func TestE2eUserThr17Attached(t *testing.T) {
	// before the pull requests' folder, as above
	closing := newCaseClose(t, "THR-17", nil)
	closing.leaveOut("the case reads the threads each session left, by harness and model, once all have ended", sidecartest.CaseCheckRecord)
	pulls := openThr17Pulls(t)
	withDueDesk(t, &dueOptions{StepWait: 90 * time.Second, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.clock.advanceTo(t, desk.start)
		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		fixture := newUserRecordHarness(ctx, t, desk.terminal.executable, root, git, desk.laptop)
		fixture.install(ctx, t)
		if err := os.MkdirAll(filepath.Join(fixture.cli.home, ".codex"), 0o700); err != nil {
			t.Fatal(err)
		}
		if shown, err := userHumanTerminal(t, fixture.cli.command(ctx, fixture.cli.executable, "install", inst1Codex, "--agent=rehearsal"),
			userHumanPrompt{prompt: "write these changes", answer: "y"}); err != nil {
			t.Fatalf("ur install codex: %v\n%s", err, shown)
		}
		codex := thrFolderInstalled(t, fixture, inst1Codex, filepath.Join(fixture.cli.home, ".codex", "hooks.json"))
		bench := &thr17Bench{t: t, pulls: pulls}
		addresses := []string{}
		for address := range pulls {
			addresses = append(addresses, address)
		}
		slices.Sort(addresses)
		threads := func(ctx context.Context) (map[string][]*sidecar.Thread, error) {
			if err := desk.laptopRecord.Flush(ctx); err != nil {
				return nil, err
			}
			store, err := sidecar.NewThreadStore(desk.laptopRecord, nil, desk.clock)
			if err != nil {
				return nil, err
			}
			versions, err := store.List(ctx)
			held := map[string][]*sidecar.Thread{}
			for _, version := range versions {
				held[version.Thread.Source.Session] = append(held[version.Thread.Source.Session], version.Thread)
			}
			return held, err
		}

		sessions := []*thr17Session{}
		for _, harness := range []*thr17Attached{{userRecordHarness: fixture, name: userRecordHarnessName, label: "Claude Code"}, {userRecordHarness: codex, name: inst1Codex, label: "Codex"}} {
			for _, style := range []thr17Style{thr17Files, thr17Leaves} {
				for _, scenario := range harnessbench.ThreadScenarios() {
					session := &thr17Session{harness: harness, style: style, scenario: scenario, id: fmt.Sprintf("thr-17-%d", len(sessions)), folder: filepath.Join(root, fmt.Sprintf("session-%d", len(sessions)))}
					sessions = append(sessions, session)
					project := filepath.Join(session.folder, thr17Shop)
					repository := newThrWorkRepo(t, project, map[string]string{"README.md": "The shop.\n"})
					open := openThrFolderSession(ctx, t, harness.userRecordHarness, session.id, project)
					report := func(event string, fields map[string]any) {
						t.Helper()
						open.hook(ctx, t, event, harness.fields(event, style, fields))
					}
					session.left = style.leaves(scenario, project, addresses)
					left := session.left
					if harness.name == userRecordHarnessName {
						report("SessionStart", map[string]any{"source": "startup"})
					}
					report("UserPromptSubmit", map[string]any{"prompt": left.prompt})
					for _, name := range thr17AskFiles[:left.wrote] {
						// beside the repository, which holds the branch alone
						thrWorkWrite(t, session.folder, map[string]string{name: "As asked.\n"})
					}
					if left.branch {
						repository.branchAt(t, desk.clock.Now(), thr17Branch, map[string]string{"totals.md": "Totals by month.\n"})
					}
					session.want = len(left.files)
					if left.files != nil {
						reply, err := open.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: sidecar.HarnessToolThreadFile, Arguments: map[string]any{"threads": left.files}})
						if err != nil || reply.IsError {
							raw, _ := json.Marshal(reply)
							t.Fatalf("%s's thread_file: %v\n%s", harness.label, err, raw)
						}
					} else if scenario != harnessbench.ThreadSeveralAsks && style == thr17Leaves {
						session.want = 1
					}
					if len(sessions) == 1+len(harnessbench.ThreadScenarios()) {
						// with this session under way, after a whole round of them
						desk.interruptStore(t)
					}
					harness.says(t, session.id, left.last)
					session.runId = harness.run(ctx, t, session.id).RunId
					report("Stop", map[string]any{"stop_hook_active": false})
					report("SessionEnd", map[string]any{"reason": "prompt_input_exit"})
					awaitPassiveVaultT3(t, ctx, fmt.Sprintf("what %s left of %q in %s", style, scenario, harness.label), func(ctx context.Context) (bool, error) {
						held, err := threads(ctx)
						return len(held[session.id]) == session.want, err
					})
					open.close(t)
				}
			}
		}

		// Read once every session has ended, with whatever came after its own threads.
		held, err := threads(ctx)
		if err != nil {
			t.Fatal(err)
		}
		trials := map[string]map[thr17Style][]harnessbench.ThreadTrial{}
		for _, session := range sessions {
			for _, thread := range held[session.id] {
				if source := thread.Source; source.Harness != session.harness.name || source.Model != string(session.style) {
					t.Errorf("a thread of %s's %s is filed under %q and %q", session.harness.label, session.style, source.Harness, source.Model)
				}
			}
			trial := bench.check(session.left, session.scenario, session.folder, nil, held[session.id], desk.clock.Now())
			trial.Provenance, trial.Harness, trial.Strength, trial.RunId = session.style.pins(), session.harness.label, harnessbench.StrengthStrong, harnessbench.RunId(session.runId)
			if trials[session.harness.label] == nil {
				trials[session.harness.label] = map[thr17Style][]harnessbench.ThreadTrial{}
			}
			trials[session.harness.label][session.style] = append(trials[session.harness.label][session.style], trial)
		}
		// a harness that is not ur's has no plan to mark an ask in, and its unfiled asks stay unfiled
		want := map[thr17Style]thr17Counts{
			thr17Files:  {Unanswered: 1, Unmerged: 1, Declared: 5, OpenPulls: 1, ClosedPulls: 1, Ages: 5},
			thr17Leaves: {Dropped: 1, Prose: 2, Unanswered: 2, Unfiled: 2, Unmerged: 1, Found: 3, FalseProse: 1, Ages: 3},
		}
		for label, styles := range trials {
			for style, rows := range styles {
				report, err := harnessbench.MeasureThreads(style.pins(), label, harnessbench.StrengthStrong, rows)
				if err != nil {
					t.Fatalf("report %s in %s: %v", style, label, err)
				}
				if counts := thr17CountsOf(report); counts != want[style] || report.Harness != label || report.Provenance.Model != string(style) {
					t.Errorf("%s in %s is reported as\n%+v, not\n%+v", style, label, counts, want[style])
				}
			}
		}
		left := sessions[slices.IndexFunc(sessions, func(session *thr17Session) bool { return session.left.branch })]
		desk.closesThr(ctx, t, closing, map[string]string{"a repository's folder": filepath.Join(left.folder, thr17Shop)})
	})
}
