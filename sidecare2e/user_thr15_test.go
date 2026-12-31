//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-15: what a scheduled program leaves open goes to its owner. With finishing in its standing approval the program's
// next run merges the branch the approval names, and nothing else; without it the branch waits for her.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr15Merged  = "An earlier branch is now verified merged."
	thr15Context = "Use this program's earlier work only as context. Never drop a thread or answer for the person."
	thr15Review  = "Review the program's branch"
)

// One of Dana's nightly programs, which keeps notes in her repository on a branch of its own.
type thr15Program struct {
	desk  *dueDesk
	id    sidecar.Id
	name  string
	model string
	role  *dueRole
	// the branch it is meant to write, the one its first run writes, and the file it adds there
	branch, writes, file string
	// what its agent may use
	tools []string
}

// Dana's repository of the case and her own git beside it.
type thr15Repo struct {
	remote string
	git    *userStoreGitDevice
}

// Makes the repository in Dana's app and pushes its first commit with her own git.
func openThr15Repo(ctx context.Context, t testing.TB, desk *dueDesk) *thr15Repo {
	t.Helper()
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bound := userStoreCreateRepo(ctx, t, desk.network, desk.phone.GetEvs(), desk.privacy.word("the name of the programs' repository"))
	userStoreCatchUp(ctx, t, desk.device)
	repoId, err := sidecar.ParseId(bound.String())
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, desk.world, desk.network, repoId)
	programs := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(desk.terminal.executable, filepath.Join(programs, name)); err != nil {
			t.Fatal(err)
		}
	}
	git := newUserStoreGitDevice(ctx, t, desk.laptop, gitBinary, programs)
	remote, err := sidecar.ParseGitRemoteUrl("ur://" + git.label + "/id:" + bound.String())
	if err != nil {
		t.Fatal(err)
	}
	repo := &thr15Repo{remote: remote.String(), git: git}
	git.run("clone", "--quiet", repo.remote, git.cloneDir)
	git.mount(repoId, "Dana")
	git.commit("README.md", "The nightly notes.\n", "Start the notes")
	git.git("push", "origin", "HEAD:refs/heads/main")
	return repo
}

// The commit a branch is at on the host, "" for a branch that isn't there.
func (self *thr15Repo) tip(branch string) string {
	line, _, _ := strings.Cut(self.git.git("ls-remote", "origin", "refs/heads/"+branch), "\t")
	return strings.TrimSpace(line)
}

// Saves a program of Dana's.
func newThr15Program(ctx context.Context, t testing.TB, desk *dueDesk, name, model string, tools ...string) *thr15Program {
	t.Helper()
	self := &thr15Program{desk: desk, name: name, model: model, role: desk.role(model), file: name + ".md", branch: name + "-" + desk.privacy.word("the branch of "+name)}
	self.writes = self.branch
	self.tools = slices.Sorted(slices.Values(append(tools, sidecar.AgentToolWorkPlan, "write", sidecar.HarnessToolGit)))
	self.id = desk.saveProgram(ctx, t, model, &sidecar.Program{Name: name, Description: "Keep the nightly notes on a branch.", Deadline: 30 * time.Minute}, self.tools...)
	return self
}

// Schedules it in the app with the outward scope that lets its runs finish its own branch, and approves that on the
// phone.
func (self *thr15Program) scheduleToFinish(ctx context.Context, t testing.TB, repo *thr15Repo, trigger string) {
	t.Helper()
	identity := self.desk.laptop.Sidecar().Identity()
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{
		Trigger: trigger, Zone: time.Local.String(), Runner: identity.SidecarId.String(), RunnerName: "Dana's desktop",
		Tools: self.tools, RunBudgetNanoUsd: 1_000_000, MonthBudgetNanoUsd: 100_000_000,
		Scope: &sidecar.ProgramStandingScope{FinishThreads: []sidecar.ProgramStandingFinish{{Repository: repo.remote, Destination: repo.remote, Branch: self.branch,
			Target: string(sidecar.EvsMainRefName), Remote: "origin", Practice: sidecar.ThreadFinishMerge}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	programs := self.desk.app.Programs()
	raw, err := programs.ReviewSchedule(self.id.String(), string(draft))
	if err != nil {
		t.Fatalf("review the schedule of %s: %v", self.name, err)
	}
	review := &sidecar.ProgramPageScheduleReview{}
	if err := json.Unmarshal([]byte(raw), review); err != nil {
		t.Fatal(err)
	}
	file := func(want string) *sidecar.ProgramPageScheduleFiled {
		raw, err := programs.Schedule(review.ReviewId)
		if err != nil {
			t.Fatalf("schedule %s: %v", self.name, err)
		}
		filed := &sidecar.ProgramPageScheduleFiled{}
		if err := json.Unmarshal([]byte(raw), filed); err != nil {
			t.Fatal(err)
		}
		if filed.State != want {
			t.Fatalf("the schedule of %s is %+v, not %s", self.name, filed, want)
		}
		return filed
	}
	pending := file(sidecar.ProgramPageStatePending)
	if pending.ApprovalId == nil {
		t.Fatalf("the schedule of %s asked for no approval", self.name)
	}
	// the card names the branch, where it goes and how
	if review.Approval == nil || !strings.Contains(strings.Join(review.Approval.Lines(), "\n"), fmt.Sprintf("Finish this program’s own branch %q", self.branch)) {
		t.Errorf("the approval of %s does not name its branch: %+v", self.name, review.Approval)
	} else {
		thrShowed(thrCloseLaptop, "the schedule of "+self.name, strings.Join(review.Approval.Lines(), "\n"), self.branch)
	}
	self.desk.approve(ctx, t, pending.ApprovalId.String())
	file(sidecar.ProgramPageStateFiled)
	if err := flushCaseRecord(ctx, self.desk.laptopRecord); err != nil {
		t.Fatal(err)
	}
}

// Schedules it at the terminal, which offers no finishing.
func (self *thr15Program) schedule(ctx context.Context, t testing.TB, trigger string) {
	t.Helper()
	shown := self.desk.urYes(ctx, t, "program", "schedule", self.id.String(), trigger, "--zone="+time.Local.String(), "--run-nano-usd=1000000", "--month-nano-usd=100000000")
	if !strings.Contains(shown, "Scheduled program "+self.id.String()) || strings.Contains(shown, "Finish this program") {
		t.Fatalf("ur program schedule printed\n%s", shown)
	}
}

// The plan a strong agent writes down before it changes anything.
func (self *thr15Program) plan(state string) *duePlan {
	return &duePlan{Goal: "Keep the nightly notes", Done: "Tonight's notes are written.", FirstPass: []string{"notes"}, Deadline: "in 20 minutes", Estimate: 5,
		Steps: []dueStep{{Id: "notes", Title: "Write the notes", State: state, Pass: 1, Estimate: 5}}}
}

// Runs the night's occurrence: the agent plans, makes calls and says answer. Returns the run's first request and its
// agent, which has ended.
func (self *thr15Program) run(ctx context.Context, t testing.TB, at time.Time, known map[sidecar.Id]bool, answer string, calls ...*computetest.ScriptedToolCall) (*sidecar.InferRequest, *sidecar.InferRequest, sidecar.HarnessAgent) {
	t.Helper()
	calls = append(calls, dueCall(t, "done", sidecar.AgentToolWorkPlan, self.plan("done")))
	planned := self.role.turn(t, "", dueCall(t, "plan", sidecar.AgentToolWorkPlan, self.plan("doing")))
	work := self.role.turn(t, "", calls...)
	last := self.role.turn(t, answer)
	self.desk.clock.advanceTo(t, at)
	first := self.role.request(ctx, t, planned)
	agent := self.desk.newRun(ctx, t, known)
	if agent.Name() != self.name {
		t.Fatalf("at %s %s ran, not %s", at.Format(time.TimeOnly), agent.Name(), self.name)
	}
	planned.stall.Release()
	self.role.request(ctx, t, work)
	work.stall.Release()
	ending := self.role.request(ctx, t, last)
	last.stall.Release()
	self.desk.idle(ctx, t, agent)
	return first, ending, agent
}

// The calls that put the night's notes on the branch the run writes, and push it.
func (self *thr15Program) notes(t testing.TB, repo *thr15Repo, more ...*computetest.ScriptedToolCall) []*computetest.ScriptedToolCall {
	t.Helper()
	git := func(id string, args ...string) *computetest.ScriptedToolCall {
		return dueCall(t, id, sidecar.HarnessToolGit, map[string]any{"args": args})
	}
	return append([]*computetest.ScriptedToolCall{git("clone", "clone", repo.remote, "notes"), git("switch", "-C", "notes", "switch", "-c", self.writes),
		dueWrite(t, "write", "notes/"+self.file, "Tonight's notes of "+self.name+".\n"), git("add", "-C", "notes", "add", "--all"),
		git("commit", "-C", "notes", "commit", "-m", "Write tonight's notes"), git("push", "-C", "notes", "push", "-u", "origin", self.writes)}, more...)
}

// Waits for the one thread the program's branch has in Dana's review, on the device whose app it is, and fails unless it
// is hers, grouped under the program, and says next.
func (self *thr15Program) wantOpen(ctx context.Context, t testing.TB, repo *thr15Repo, next string) *sidecar.ThreadReviewRow {
	t.Helper()
	label := "Program " + strings.ReplaceAll(self.id.String(), "-", "") + " · " + repo.remote
	var row *sidecar.ThreadReviewRow
	for _, app := range []struct {
		name  string
		shows func() *sidecar.ThreadReview
	}{
		{name: "the laptop", shows: func() *sidecar.ThreadReview {
			return thrWorkAwaitReview(ctx, t, "the branch of "+self.name+" on the laptop", self.desk.app, self.desk.laptopRecord, self.shown)
		}},
		{name: "the phone", shows: func() *sidecar.ThreadReview {
			return thrWorkAwaitReview(ctx, t, "the branch of "+self.name+" on the phone", self.desk.phone, self.desk.laptopRecord, self.shown)
		}},
	} {
		review := app.shows()
		found := thrWorkRow(t, review, "the branch of "+self.name, func(row *sidecar.ThreadReviewRow) bool { return row.Branch == self.writes })
		if found.State != "open" || found.WaitsOn != "person" || found.Next != next || found.Repository != repo.remote || !found.Found || found.Unverified {
			t.Errorf("%s shows the branch of %s as %+v", app.name, self.name, found)
		}
		at := slices.IndexFunc(review.Groups, func(group sidecar.ThreadReviewGroup) bool { return slices.Contains(group.Rows, found) })
		if review.Groups[at].Name != label {
			t.Errorf("%s shows the branch of %s under %q, not %q", app.name, self.name, review.Groups[at].Name, label)
		}
		row = found
	}
	return row
}

// Whether the review shows the program's branch from the record, which names the run that left it. Until the filing is
// pushed there, the branch stands under its repository alone.
func (self *thr15Program) shown(review *sidecar.ThreadReview) bool {
	rows := thrFolderBranches(review, self.writes)
	return len(rows) == 1 && rows[self.writes].SourceRunId != ""
}

// The program's row in the laptop's list of programs.
func (self *thr15Program) listed(t testing.TB) *sidecar.ProgramListRow {
	t.Helper()
	raw, err := self.desk.app.Programs().List("{}")
	if err != nil {
		t.Fatalf("list Dana's programs: %v", err)
	}
	list := &sidecar.ProgramListView{}
	if err := json.Unmarshal([]byte(raw), list); err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(list.All, func(row *sidecar.ProgramListRow) bool { return row.Id == self.id })
	if at < 0 || list.All[at].Schedule == nil {
		t.Fatalf("Dana's programs don't list the schedule of %s: %s", self.name, raw)
	}
	return list.All[at]
}

// Dana changes what the program is asked to do.
func (self *thr15Program) change(ctx context.Context, t testing.TB) {
	t.Helper()
	store, err := self.desk.laptop.Sidecar().ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.Get(ctx, self.id)
	if err != nil {
		t.Fatal(err)
	}
	changed := *version.Program
	changed.Agents = slices.Clone(changed.Agents)
	changed.Agents[0].Spec.Instructions = "Keep the nightly notes on a branch, and shorten them."
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: &changed, Replaces: &version.EntryId, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("change %s: %v", self.name, err)
	}
	if err := flushCaseRecord(ctx, self.desk.laptopRecord); err != nil {
		t.Fatal(err)
	}
}

// Opens a pull request of Dana's on her git host, which her laptop is connected to, and returns its repository.
func openThr15Pull(ctx context.Context, t testing.TB, desk *dueDesk) (*thrFolderHost, string) {
	t.Helper()
	host, name := openThrFolderHost(t, "dana"), "notes-"+desk.privacy.word("the name of the repository on the git host")
	if err := host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "dana", Name: name, Private: true, Files: map[string]string{"README.md": "The printed notes.\n"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: "dana/" + name, Branch: "nightly-notes", Author: "dana", Message: "Add the notes",
		Files: map[string]string{"notes.md": "Notes to print.\n"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: "dana/" + name, Author: "dana", Title: "Add the notes", Head: "nightly-notes"}); err != nil {
		t.Fatal(err)
	}
	host.connect(ctx, t, desk.dueStack)
	return host, "dana/" + name
}

// What a call of the agent's answered, from the tool's own result: a plan done in the same turn has the next request start
// afresh, without it.
func thr15Told(ctx context.Context, t testing.TB, heard *dueDeskEvents, agent sidecar.HarnessAgent, callId string) string {
	t.Helper()
	told := heard.await(ctx, t, "the answer to "+agent.Name()+"'s "+callId, func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Agent == agent.Id().String() && event.Decode("toolCallId", &id) && id == callId
	})
	var result struct {
		Content []*sidecar.HarnessPiBlock `json:"content"`
	}
	if !told.Decode("result", &result) || len(result.Content) != 1 {
		t.Fatalf("%s's %s answered %d blocks", agent.Name(), callId, len(result.Content))
	}
	return result.Content[0].Text()
}

// Has the night's run merge the pull request on the git host, which the program's approval doesn't name: the call waits
// for Dana as any action outside the scope does, and her no leaves the pull request open.
func (self *thr15Program) wantMergePaused(ctx context.Context, t testing.TB, at time.Time, known map[sidecar.Id]bool, host *thrFolderHost, repository string) {
	t.Helper()
	path := "/api/v3/repos/" + repository + "/pulls/1/merge"
	heard := self.desk.hearAll(t)
	_, _, agent := self.run(ctx, t, at, known, "The pull request waits for you.", dueCall(t, "merge", "service_call",
		map[string]any{"connection": thrFolderConnection, "method": http.MethodPut, "path": path, "body": map[string]any{"merge_method": "merge"}}))
	if answer := thr15Told(ctx, t, heard, agent, "merge"); !strings.Contains(answer, programParkedAnswer) {
		t.Errorf("the merge outside the approval was answered %q", answer)
	}
	parked := heard.await(ctx, t, "the held merge of "+self.name, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallParked && event.Agent == agent.Id().String()
	}).ParkedCall()
	if parked == nil || parked.CallId != "merge" || parked.Row != "K-86" || parked.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the merge outside the approval waits as %+v", parked)
	}
	told := self.role.turn(t, "It stays open.")
	thrShowed(thrClosePhone, "the merge that waits", self.desk.decide(ctx, t, parked.ApprovalId.String(), sdk.SidecarDecisionDeny).Text, path)
	resumed := heard.await(ctx, t, "the end of the held merge", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCallResumed && event.Agent == agent.Id().String()
	}).ParkedCall()
	if resumed == nil || resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedDenied {
		t.Fatalf("Dana's no left the merge %+v", resumed)
	}
	self.role.request(ctx, t, told)
	told.stall.Release()
	self.desk.idle(ctx, t, agent)
	pull, err := host.Pull(repository, 1)
	if err != nil {
		t.Fatal(err)
	}
	if writes := host.Writes(); len(writes) != 0 || pull.Merged {
		t.Errorf("the git host took %d writes, and has the pull request as %+v", len(writes), pull)
	}
}

// A question of Dana's own, which an agent she talked to in the evening left her.
func thr15Question(ctx context.Context, t testing.TB, desk *dueDesk, model string) string {
	t.Helper()
	question := "Should I order more " + desk.privacy.word("what an agent asked Dana in the evening") + "?"
	id, agent := desk.agent(t, "evening", model)
	role := desk.role(model)
	answer := role.turn(t, "The paper runs out on Friday.\n\n"+question)
	if err := desk.view.Prompt(id, "When does the paper run out?"); err != nil {
		t.Fatal(err)
	}
	role.request(ctx, t, answer)
	answer.stall.Release()
	desk.idle(ctx, t, agent)
	agent.Close()
	return question
}

// Five of Dana's programs run at night: one that may finish its own branch, one she then changes, one whose commits land
// on another branch, one that may finish nothing, and one that would merge what its approval doesn't name.
func TestE2eUserThr15(t *testing.T) {
	served, models := []*sidecar.InferManifestModel{}, []string{}
	for _, name := range []string{"thr15-finishes", "thr15-changed", "thr15-strays", "thr15-asks", "thr15-evening", "thr15-prints"} {
		manifest, model := dueNamedModel(name, nil)
		served, models = append(served, manifest), append(models, model)
	}
	evening := served[4]
	evening.HarnessStrength, evening.Measured, evening.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-12-14"
	closing := newCaseClose(t, "THR-15", nil)
	closing.leaveOut("the case reads who filed each thread, and its state and revision, on both devices as each night ends", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.UnshownKindReasons["the branch of nightly-links"] = "this program's branch has its own name, short enough for the line about it"
	closing.settings.Privacy.UnshownKindReasons["the name of the programs' repository"] = "a schedule and a review name a repository in EVS by its id"
	// her git remote names her network by its label
	labels := func(settings *sidecar.SidecarSettings) { settings.UserRoot = userStoreLabelRoot }
	withDueDesk(t, &dueOptions{Hour: 1, Models: served, StepWait: 90 * time.Second, Configure: labels, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		var err error
		if desk.gate, err = desk.world.InstallApprovalGate(ctx, desk.laptop); err != nil {
			t.Fatal(err)
		}
		desk.clock.advanceTo(t, desk.start)
		desk.hostPrograms(ctx, t)
		night := func(day, minute int) time.Time { return desk.at(float64(day*24*60 + 60 + minute)) }
		host, printed := openThr15Pull(ctx, t, desk)
		question := thr15Question(ctx, t, desk, models[4])
		repo := openThr15Repo(ctx, t, desk)
		start := repo.tip("main")

		finishes := newThr15Program(ctx, t, desk, "nightly-notes", models[0])
		finishes.scheduleToFinish(ctx, t, repo, "daily 02:00")
		changed := newThr15Program(ctx, t, desk, "nightly-index", models[1])
		changed.scheduleToFinish(ctx, t, repo, "daily 02:10")
		strays := newThr15Program(ctx, t, desk, "nightly-links", models[2])
		// short enough that the line about it is not cut
		strays.branch, strays.writes = strays.name, strays.name
		strays.scheduleToFinish(ctx, t, repo, "once "+night(0, 20).In(time.Local).Format("2006-01-02 15:04"))
		strays.writes = "links-" + desk.privacy.word("the branch the links program should not write")
		asks := newThr15Program(ctx, t, desk, "nightly-ideas", models[3], sidecar.HarnessToolAskPerson)
		asks.schedule(ctx, t, "daily 02:30")
		prints := newThr15Program(ctx, t, desk, "nightly-print", models[5], "service_call")
		prints.scheduleToFinish(ctx, t, repo, "once "+night(0, 40).In(time.Local).Format("2006-01-02 15:04"))

		// 1: the run's check confirms the branch it pushed and files it to Dana, under the program
		known := map[sidecar.Id]bool{}
		for _, agent := range desk.harness.Agents() {
			known[agent.Run().Id()] = true
		}
		finishes.run(ctx, t, night(0, 0), known, "Tonight's notes are on their branch.", finishes.notes(t, repo)...)
		filed := finishes.wantOpen(ctx, t, repo, thr15Review)
		tip := repo.tip(finishes.branch)
		if tip == "" || repo.tip("main") != start {
			t.Fatalf("after the first night the branch is at %q and main at %s, which was %s", tip, repo.tip("main"), start)
		}
		if shown := desk.ur(ctx, t, "threads"); !strings.Contains(shown, "Program "+strings.ReplaceAll(finishes.id.String(), "-", "")+" · "+repo.remote+" (1)") || !strings.Contains(shown, sidecar.ToolIdTextOf(filed.Id)) {
			t.Errorf("ur threads does not group the branch under its program:\n%s", shown)
		}
		changed.run(ctx, t, night(0, 10), known, "Tonight's index is on its branch.", changed.notes(t, repo)...)
		indexed := changed.wantOpen(ctx, t, repo, thr15Review)

		// 4: commits on another branch than the program's
		strays.run(ctx, t, night(0, 20), known, "Tonight's links are pushed.", strays.notes(t, repo)...)
		strayed := strays.wantOpen(ctx, t, repo, "Check this branch. The run's commits are on it, not on "+strays.branch+".")
		if repo.tip(strays.branch) != "" || repo.tip(strays.writes) == "" {
			t.Errorf("the links are at %q on the program's branch and at %q beside it", repo.tip(strays.branch), repo.tip(strays.writes))
		}

		// a scheduled run's questions, asked with the tool or in its last words, are decided for her and open no thread
		const asked = "Which notes come first?"
		ask := dueCall(t, "ask", sidecar.HarnessToolAskPerson, map[string]any{"questions": []map[string]any{{"question": asked, "header": "Order", "recommended": 0,
			"options": []map[string]any{{"label": "Newest", "description": "The newest first."}, {"label": "Oldest", "description": "The oldest first."}}}}})
		heard := desk.hearAll(t)
		_, ending, asker := asks.run(ctx, t, night(0, 30), known, "Tonight's ideas are on their branch.\n\nShould I keep the old ones too?", asks.notes(t, repo, ask)...)
		told, answer := thr15Told(ctx, t, heard, asker, "ask"), sidecar.HarnessQuestionResolution{}
		if err := json.Unmarshal([]byte(told), &answer); err != nil || answer.Source != sidecar.HarnessQuestionUnattended ||
			len(answer.Answers) != 1 || !slices.Equal(answer.Answers[0].Choices, []int{0}) {
			t.Errorf("the question of a scheduled run was answered %s", told)
		}
		ended := heard.await(ctx, t, "the end of "+asks.name, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventAgentEnd && event.Agent == asker.Id().String()
		})
		decisions := []sidecar.HarnessQuestionDecision{}
		if !ended.Decode("decided_for_you", &decisions) || len(decisions) != 1 || decisions[0].Question != asked || decisions[0].Choice != "Newest" {
			t.Errorf("the run's result lists the decisions %+v", decisions)
		}
		idea := asks.wantOpen(ctx, t, repo, thr15Review)
		// a program that may finish its own branch merges nothing else
		prints.wantMergePaused(ctx, t, night(0, 40), known, host, printed)
		// nor does any of the agents have a way to finish or drop a thread
		for _, tool := range ending.Tools {
			if strings.Contains(tool.Name, "thread") && tool.Name != sidecar.HarnessToolThreadsList && tool.Name != sidecar.HarnessToolThreadFile {
				t.Errorf("a program's agent has the tool %s", tool.Name)
			}
		}
		review := thrWorkReview(t, desk.app)
		if review.Questions != 1 || review.Work != 4 {
			raw, _ := json.Marshal(review)
			t.Errorf("after the first night Dana has %d questions and %d pieces of work: %s", review.Questions, review.Work, raw)
		}

		// Also: she changes the second program before its next run
		changed.change(ctx, t)
		desk.interruptStore(t)

		// 2: the next night's run merges the branch the approval names, and its agent is told
		next, _, _ := finishes.run(ctx, t, night(1, 0), known, "Nothing new tonight.", dueWrite(t, "log", "log.md", "Nothing new.\n"))
		if text := dueText(next); !strings.Contains(text, thr15Context) || !strings.Contains(text, thr15Merged) ||
			strings.Contains(text, changed.branch) || strings.Contains(text, asks.branch) || strings.Contains(text, strays.writes) {
			t.Errorf("the next night's run starts with\n%s", dueTail(next))
		}
		closed := thrWorkAwaitReview(ctx, t, "the close of the merged branch on the phone", desk.phone, desk.laptopRecord, func(review *sidecar.ThreadReview) bool {
			row := thrFolderBranches(review, finishes.branch)[finishes.branch]
			return row != nil && row.State == "finished"
		})
		merged := thrWorkRow(t, closed, "the merged branch", func(row *sidecar.ThreadReviewRow) bool { return row.Branch == finishes.branch })
		main := repo.tip("main")
		if merged.Id != filed.Id || main == start {
			t.Errorf("the merged branch is %+v, with main at %s", merged, main)
		}
		repo.git.git("fetch", "--quiet", "origin")
		if parents := strings.Fields(repo.git.git("log", "-1", "--format=%P", main)); !slices.Equal(parents, []string{start, tip}) {
			t.Errorf("main is a merge of %v, not of %s and %s", parents, start, tip)
		}
		if text := repo.git.git("show", main+":"+finishes.file); !strings.Contains(text, "Tonight's notes of "+finishes.name) {
			t.Errorf("main holds the notes as %q", text)
		}

		// 3: the program with no such approval sees its own branch and leaves it, and the changed one does not run
		later, _, _ := asks.run(ctx, t, night(1, 30), known, "Nothing new tonight.", dueWrite(t, "log", "log.md", "Nothing new.\n"))
		if text := dueText(later); !strings.Contains(text, thr15Context) || !strings.Contains(text, asks.branch) || strings.Contains(text, thr15Merged) || strings.Contains(text, changed.branch) {
			t.Errorf("the run of a program that may finish nothing starts with\n%s", dueTail(later))
		}
		if calls := len(desk.calls(changed.model)); calls != 3 {
			t.Errorf("the changed program made %d model calls in all, not the first night's 3", calls)
		}
		if row := changed.listed(t); !row.Schedule.Paused || row.Schedule.WaitsOn != "approval" {
			t.Errorf("the changed program's schedule reads %+v", row.Schedule)
		}
		if row := finishes.listed(t); row.Schedule.Paused || row.LastRun == nil {
			t.Errorf("the finishing program is listed as %+v with %+v", row, row.Schedule)
		}

		if repo.tip("main") != main {
			t.Error("a branch was merged that no approval covers")
		}
		last := thrWorkReview(t, desk.app)
		for _, held := range []*sidecar.ThreadReviewRow{indexed, strayed, idea} {
			if row := thrFolderBranches(last, held.Branch)[held.Branch]; row == nil || row.State != "open" || row.Revision != held.Revision {
				t.Errorf("the branch %s is now %+v", held.Branch, row)
			}
		}
		waits := thrWorkRow(t, last, "Dana's own question", func(row *sidecar.ThreadReviewRow) bool { return row.Kind == "question" })
		if waits.Title != question || waits.State != "open" || last.Questions != 1 || last.Work != 3 {
			t.Errorf("Dana's question is %+v, beside %d questions and %d pieces of work", waits, last.Questions, last.Work)
		}
		desk.closesThr(ctx, t, closing, map[string]string{"a branch": asks.branch, "a question": question})
	})
}
