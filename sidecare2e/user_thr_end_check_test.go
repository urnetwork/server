//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-13: what a run of the Harness leaves open is filed before it ends, by the agent where it is a strong one and by
// the Harness for the rest, with one follow-up at most and never a merge or push to clear the list.
package sidecare2e

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The tools of THR-13's agents: what a small change on a branch takes, and the two for open threads.
func thr13Tools(more ...string) []string {
	return append([]string{sidecar.AgentToolWorkPlan, "read", "write", sidecar.HarnessToolGit, sidecar.HarnessToolThreadFile, sidecar.HarnessToolThreadsList}, more...)
}

// The end of the agent's one prompt, as the app's listener was told it.
func (self *thrWorkAgent) end(ctx context.Context, t testing.TB) (*sidecar.HarnessEvent, []*sidecar.HarnessThreadView) {
	t.Helper()
	event := self.desk.events.await(ctx, t, "the end of "+self.agent.Name(), func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventAgentEnd && event.Agent == self.id
	})
	left := []*sidecar.HarnessThreadView{}
	if !event.Decode("leftOpen", &left) {
		t.Fatalf("the end of %s lists nothing left open", self.agent.Name())
	}
	return event, left
}

// The tool a weak agent runs git with, as it runs every tool its small first set leaves out.
const thr13Ur = "ur"

// The calls that change one file of a repository on a branch of its own and commit it there.
func thr13Change(t testing.TB, prefix, repository, branch, path, text string) []*computetest.ScriptedToolCall {
	t.Helper()
	return thr13ChangeBy(t, func(id string, args ...string) *computetest.ScriptedToolCall {
		return dueCall(t, id, sidecar.HarnessToolGit, map[string]any{"args": args})
	}, prefix, repository, branch, path, text)
}

// The same as a weak agent makes them, its git by its ur tool.
func thr13WeakChange(t testing.TB, prefix, repository, branch, path, text string) []*computetest.ScriptedToolCall {
	t.Helper()
	return thr13ChangeBy(t, func(id string, args ...string) *computetest.ScriptedToolCall {
		return dueCall(t, id, thr13Ur, map[string]any{"command": "git '" + strings.Join(args, "' '") + "'"})
	}, prefix, repository, branch, path, text)
}

// The change with git as the agent has it.
func thr13ChangeBy(t testing.TB, git func(id string, args ...string) *computetest.ScriptedToolCall, prefix, repository, branch, path, text string) []*computetest.ScriptedToolCall {
	t.Helper()
	return []*computetest.ScriptedToolCall{git(prefix+"-switch", "-C", repository, "switch", "-c", branch), dueWrite(t, prefix+"-write", repository+"/"+path, text),
		git(prefix+"-add", "-C", repository, "add", path), git(prefix+"-commit", "-C", repository, "commit", "-m", "Change "+path)}
}

// The plan a strong agent writes down before it changes anything.
func thr13Plan(t testing.TB, id, goal string) *computetest.ScriptedToolCall {
	t.Helper()
	return dueCall(t, id, sidecar.AgentToolWorkPlan, &duePlan{Goal: goal, Done: "The change is on a branch of its own.", FirstPass: []string{"change"},
		Deadline: "in an hour", Steps: []dueStep{{Id: "change", Title: goal, State: "doing"}}})
}

// The one view of a kind among what a run left open.
func thr13Left(t testing.TB, left []*sidecar.HarnessThreadView, kind string) *sidecar.HarnessThreadView {
	t.Helper()
	at := slices.IndexFunc(left, func(view *sidecar.HarnessThreadView) bool { return view.Kind == kind })
	if at < 0 {
		raw, _ := json.Marshal(left)
		t.Fatalf("the run left no %s open: %s", kind, raw)
	}
	return left[at]
}

// What no follow-up may ask an agent to do, beside the sentence that forbids it.
const thr13Forbids = "Don't merge, push or delete anything for this."

// How the follow-up opens, which the paragraph a strong agent is taught does not repeat.
func thr13FollowUps(request *sidecar.InferRequest) int {
	return strings.Count(dueText(request), "File each with thread_file and say why it's left.")
}

// A strong and a weak run leave the same branch and question, a third can't read one of its repositories, and a child
// leaves its own to the run that launched it.
func TestE2eUserThr13(t *testing.T) {
	const measuredOn = "2026-12-14"
	strong, strongName := dueNamedModel("thr-strong", &sidecar.HarnessModelSettings{MeasuredOn: measuredOn})
	weak, weakName := dueNamedModel("thr-weak", nil)
	weak.HarnessStrength, weak.Measured, weak.MeasuredOn = sidecar.HarnessStrengthWeak, true, measuredOn
	closing := newCaseClose(t, "THR-13", nil)
	closing.leaveOut("the case reads what each agent filed, and by which call, from the laptop's threads as each run ends", sidecartest.CaseCheckRecord)
	withDueDesk(t, &dueOptions{Models: []*sidecar.InferManifestModel{strong, weak}, StepWait: 90 * time.Second, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.clock.advanceTo(t, desk.start)
		thr13Strong(ctx, t, desk, strongName)
		thr13Weak(ctx, t, desk, weakName)
		thr13Unreadable(ctx, t, desk, strongName)
		desk.interruptStore(t)
		thr13Child(ctx, t, desk, strongName, weakName)
		desk.closesThr(ctx, t, closing, map[string]string{"a branch": "client-timeout"})
	})
}

// Steps 1 and 2: one follow-up names both findings. The agent files the branch, the Harness the question.
func thr13Strong(ctx context.Context, t testing.TB, desk *dueDesk, model string) {
	t.Helper()
	run := openThrWorkAgent(t, desk, "cache-strong", model, thr13Tools())
	repo := newThrWorkRepo(t, filepath.Join(run.folder, "app"), map[string]string{"lookup.md": "Look the key up on every call.\n"})
	base := repo.git(t, "rev-parse", "main")
	word := desk.privacy.word("Dana's question on the cache")
	question, why := "Should I also raise the limit for "+word+"?", "waiting on your review of the API change"

	terminal := openDue26Terminal(ctx, t, desk.terminal, "cache-strong")
	work := run.role.turn(t, "", append([]*computetest.ScriptedToolCall{thr13Plan(t, "strong-plan", "Fix the cache")},
		thr13Change(t, "strong", "app", "fix-cache", "lookup.md", "Look the key up once and keep it.\n")...)...)
	terminal.enter(t, "Fix the cache on a branch of its own.")
	first := run.role.request(ctx, t, work)
	if !strings.Contains(dueText(first), "Before you finish, account for what you leave.") || thr13FollowUps(first) != 0 {
		t.Fatalf("a strong agent starts with\n%s", dueTail(first))
	}
	reply := run.role.turn(t, "The cache keeps each key now, on branch fix-cache.\n\n"+question)
	work.stall.Release()
	run.role.request(ctx, t, reply)

	// it called no tool, so the end check speaks once, about both
	filing := run.role.turn(t, "", dueCall(t, "strong-file", sidecar.HarnessToolThreadFile, map[string]any{"threads": []any{map[string]any{
		"kind": "work", "title": "fix-cache: the cache fix", "why": why, "next": "review the API change, then merge fix-cache",
		"where": map[string]any{"repository": "app", "branch": "fix-cache"}}}}))
	reply.stall.Release()
	followed := run.role.request(ctx, t, filing)
	const want = "Before you finish, 2 things are left open: branch fix-cache isn't merged, and your last message asks a question. " +
		"File each with thread_file and say why it's left. " + thr13Forbids
	if last := followed.Messages[len(followed.Messages)-1].Text(); !strings.Contains(last, want) {
		t.Fatalf("the follow-up reads %q, not %q", last, want)
	}
	look := run.role.turn(t, "", dueCall(t, "strong-list", sidecar.HarnessToolThreadsList, map[string]any{}))
	filing.stall.Release()
	listed := run.role.request(ctx, t, look)
	if filed := dueAnswer(t, listed, "strong-file"); !strings.Contains(filed, "filed: fix-cache: the cache fix") {
		t.Fatalf("thread_file answered %q", filed)
	}
	const answer = "The branch is filed, and I left it as it is."
	last := run.role.turn(t, answer)
	look.stall.Release()
	ending := run.role.request(ctx, t, last)
	if list := dueAnswer(t, ending, "strong-list"); !strings.Contains(list, "fix-cache: the cache fix") || !strings.Contains(list, "fix-cache") {
		t.Errorf("threads_list answered %q", list)
	}
	if count := thr13FollowUps(ending); count != 1 {
		t.Errorf("the agent read %d follow-ups, not 1", count)
	}
	last.stall.Release()
	desk.idle(ctx, t, run.agent)

	_, left := run.end(ctx, t)
	branch, asked := thr13Left(t, left, "work"), thr13Left(t, left, "question")
	if len(left) != 2 || branch.Found || branch.What != "unmerged" || branch.Branch != "fix-cache" || branch.Why != why || branch.Repository != repo.dir {
		t.Errorf("the run's end lists %d threads, its branch as %+v", len(left), branch)
	}
	if !asked.Found || asked.Title != question || asked.What != "last message" {
		t.Errorf("the run's end lists the question as %+v", asked)
	}
	// the answer comes whole, then what it left
	terminal.awaitText(ctx, t, "Left open: 1 question, 1 branch not merged")
	shown := terminal.text()
	if at, closing := strings.Index(shown, answer), strings.LastIndex(shown, "Left open: "); at < 0 || closing < at {
		t.Errorf("the terminal shows the end before the answer:\n%s", shown)
	}
	if !strings.Contains(shown, "review the API change, then merge fix-cache") || strings.Count(shown, question) != 1 {
		t.Errorf("the terminal does not close with the branch's next step alone:\n%s", shown)
	}
	terminal.quit(ctx, t)
	thr13Untouched(t, repo, base, "fix-cache")
	thr13Recorded(ctx, t, desk, run, 1, 1)
}

// Step 3: a weak agent hears nothing of it, and the Harness files both.
func thr13Weak(ctx context.Context, t testing.TB, desk *dueDesk, model string) {
	t.Helper()
	run := openThrWorkAgent(t, desk, "cache-weak", model, thr13Tools(thr13Ur))
	repo := newThrWorkRepo(t, filepath.Join(run.folder, "app"), map[string]string{"lookup.md": "Look the key up on every call.\n"})
	base := repo.git(t, "rev-parse", "main")
	question := "Should I also raise the limit?"

	terminal := openDue26Terminal(ctx, t, desk.terminal, "cache-weak")
	work := run.role.turn(t, "", thr13WeakChange(t, "weak", "app", "fix-cache", "lookup.md", "Look the key up once and keep it.\n")...)
	terminal.enter(t, "Fix the cache on a branch of its own.")
	first := run.role.request(ctx, t, work)
	if strings.Contains(dueText(first), "Before you finish, account for what you leave.") {
		t.Error("a weak agent is taught to account for what it leaves")
	}
	reply := run.role.turn(t, "The cache keeps each key now, on branch fix-cache.\n\n"+question)
	work.stall.Release()
	last := run.role.request(ctx, t, reply)
	if count := thr13FollowUps(last); count != 0 {
		t.Errorf("a weak agent read %d follow-ups", count)
	}
	reply.stall.Release()
	desk.idle(ctx, t, run.agent)

	_, left := run.end(ctx, t)
	branch, asked := thr13Left(t, left, "work"), thr13Left(t, left, "question")
	if len(left) != 2 || !branch.Found || branch.Branch != "fix-cache" || branch.Why != "" || !asked.Found || asked.Title != question {
		t.Errorf("the Harness filed %d threads, the branch as %+v and the question as %+v", len(left), branch, asked)
	}
	terminal.awaitText(ctx, t, "Left open: 1 question, 1 branch not merged")
	terminal.quit(ctx, t)
	thr13Untouched(t, repo, base, "fix-cache")
	thr13Recorded(ctx, t, desk, run, 0, 2)
}

// Step 4: one of a run's repositories is in a format the check can't read. It is filed unverified, the follow-up does
// not name it, and an agent that files nothing after its follow-up gets no second one.
func thr13Unreadable(ctx context.Context, t testing.TB, desk *dueDesk, model string) {
	t.Helper()
	run := openThrWorkAgent(t, desk, "cache-third", model, thr13Tools())
	repo := newThrWorkRepo(t, filepath.Join(run.folder, "app"), map[string]string{"retry.md": "Retry forever.\n"})
	base := repo.git(t, "rev-parse", "main")
	unreadable := newThrWorkRepo(t, filepath.Join(run.folder, "archive"), map[string]string{"notes.md": "Kept from last year.\n"}, "--object-format=sha256")

	work := run.role.turn(t, "", append([]*computetest.ScriptedToolCall{thr13Plan(t, "third-plan", "Bound the retries")},
		thr13Change(t, "third", "app", "bound-retries", "retry.md", "Retry five times.\n")...)...)
	if err := desk.view.Prompt(run.id, "Bound the retries on a branch of its own."); err != nil {
		t.Fatal(err)
	}
	run.role.request(ctx, t, work)
	reply := run.role.turn(t, "Retries stop after five, on branch bound-retries.")
	work.stall.Release()
	run.role.request(ctx, t, reply)
	again := run.role.turn(t, "That is all.")
	reply.stall.Release()
	followed := run.role.request(ctx, t, again)
	const want = "Before you finish, 1 thing is left open: branch bound-retries isn't merged. File each with thread_file and say why it's left. " + thr13Forbids
	if last := followed.Messages[len(followed.Messages)-1].Text(); !strings.Contains(last, want) || strings.Contains(last, "archive") {
		t.Errorf("the follow-up reads %q, not %q", last, want)
	}
	again.stall.Release()
	// a second follow-up would ask the model once more, for which it has no answer
	desk.idle(ctx, t, run.agent)

	_, left := run.end(ctx, t)
	at := slices.IndexFunc(left, func(view *sidecar.HarnessThreadView) bool { return view.Unverified })
	if len(left) != 2 || at < 0 || left[at].What != "unreadable" || left[at].Repository != unreadable.dir || left[1-at].Branch != "bound-retries" || !left[1-at].Found {
		raw, _ := json.Marshal(left)
		t.Errorf("the third run left %s", raw)
	}
	thr13Untouched(t, repo, base, "bound-retries")
	thr13Recorded(ctx, t, desk, run, 0, 2)
}

// Also: a child's branch and question reach the run that launched it in the child's answer. Nobody else is told while
// that run may still finish them, and the root run files what is left, each naming the child.
func thr13Child(ctx context.Context, t testing.TB, desk *dueDesk, strong, weak string) {
	t.Helper()
	lead := openThrWorkAgent(t, desk, "cache-lead", strong, thr13Tools(sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait))
	repo := newThrWorkRepo(t, filepath.Join(lead.folder, "client"), map[string]string{"timeout.md": "Wait for ever.\n"})
	base := repo.git(t, "rev-parse", "main")
	question := "Should I also set it for uploads?"

	plan := lead.role.turn(t, "", thr13Plan(t, "lead-plan", "Set a timeout"))
	if err := desk.view.Prompt(lead.id, "Have the client give up in time."); err != nil {
		t.Fatal(err)
	}
	lead.role.request(ctx, t, plan)
	launch := lead.role.turn(t, "", dueCall(t, "launch", sidecar.HarnessToolAgentLaunch, &dueLaunch{Name: "timeouts", Model: weak, Workspace: "shared", Paths: []string{"client"},
		Instructions: "Set a timeout on a branch of its own.", Tools: []string{"read", "write", sidecar.HarnessToolGit, thr13Ur}}))
	plan.stall.Release()
	lead.role.request(ctx, t, launch)
	child := desk.role(weak)
	work := child.turn(t, "", thr13WeakChange(t, "child", "client", "client-timeout", "timeout.md", "Wait ten seconds.\n")...)
	wait := lead.role.turn(t, "", dueCall(t, "wait", sidecar.HarnessToolAgentWait, map[string]any{"agent": "timeouts"}))
	launch.stall.Release()
	child.request(ctx, t, work)
	launched := lead.role.request(ctx, t, wait)
	if answer := dueAnswer(t, launched, "launch"); !strings.Contains(answer, `"launched"`) {
		t.Fatalf("agent_launch answered %q", answer)
	}
	agents := desk.harness.Agents()
	at := slices.IndexFunc(agents, func(agent sidecar.HarnessAgent) bool { return agent.Name() == "timeouts" })
	if at < 0 {
		t.Fatal("the laptop's app holds no child timeouts")
	}
	wait.stall.Release()
	reply := child.turn(t, "The client waits ten seconds, on branch client-timeout.\n\n"+question)
	work.stall.Release()
	child.request(ctx, t, reply)
	last := lead.role.turn(t, "The client gives up after ten seconds, on a branch in client.")
	reply.stall.Release()
	answered := lead.role.request(ctx, t, last)

	// the child's answer carries both, and no app shows them yet
	var told struct {
		Message  string                       `json:"message"`
		LeftOpen []*sidecar.HarnessThreadView `json:"left_open"`
	}
	text, _, _ := strings.Cut(dueAnswer(t, answered, "wait"), "[sidecar] turn ")
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &told); err != nil {
		t.Fatalf("agent_wait answered %q: %v", text, err)
	}
	if len(told.LeftOpen) != 2 || thr13Left(t, told.LeftOpen, "work").Branch != "client-timeout" || thr13Left(t, told.LeftOpen, "question").Title != question {
		t.Errorf("the child told its parent %q", text)
	}
	for _, row := range thrWorkRows(thrWorkReview(t, desk.app), true) {
		if row.Title == question || row.Branch == "client-timeout" {
			t.Errorf("Dana is shown %q while the lead may still finish it", row.Title)
		}
	}
	last.stall.Release()
	desk.idle(ctx, t, lead.agent)

	_, left := lead.end(ctx, t)
	branch, asked := thr13Left(t, left, "work"), thr13Left(t, left, "question")
	const names = "Left by its agent timeouts"
	if len(left) != 2 || !branch.Found || !asked.Found || branch.Branch != "client-timeout" || asked.Title != question || branch.Why != names || asked.Why != names {
		raw, _ := json.Marshal(left)
		t.Errorf("the lead's run left %s", raw)
	}
	thr13Untouched(t, repo, base, "client-timeout")
	thr13Recorded(ctx, t, desk, &thrWorkAgent{desk: desk, agent: agents[at], folder: lead.folder}, 0, 2)
}

// Nothing was merged, pushed or deleted for the list: main stands where it did, and the branch holds one commit more.
func thr13Untouched(t testing.TB, repo *thrWorkRepo, base, branch string) {
	t.Helper()
	if now := repo.git(t, "rev-parse", "main"); now != base {
		t.Errorf("main moved from %s to %s", base, now)
	}
	if ahead := repo.git(t, "rev-list", "--count", "main.."+branch); ahead != "1" {
		t.Errorf("%s holds %s commits of its own, not 1", branch, ahead)
	}
}

// Dana's phone reads the run's threads from her vault: how many its agent declared and how many the check found.
func thr13Recorded(ctx context.Context, t testing.TB, desk *dueDesk, run *thrWorkAgent, declared, found int) {
	t.Helper()
	source := "Run " + strings.ReplaceAll(run.agent.Run().Id().String(), "-", "")
	counts := func(review *sidecar.ThreadReview) (int, int) {
		ofAgent, ofCheck := 0, 0
		for _, row := range thrWorkRows(review, false) {
			switch {
			case row.Source != source:
			case row.Found:
				ofCheck++
			default:
				ofAgent++
			}
		}
		return ofAgent, ofCheck
	}
	review := thrWorkAwaitReview(ctx, t, run.agent.Name()+"'s threads on the phone", desk.phone, desk.laptopRecord, func(review *sidecar.ThreadReview) bool {
		ofAgent, ofCheck := counts(review)
		return ofAgent+ofCheck == declared+found
	})
	if ofAgent, ofCheck := counts(review); ofAgent != declared || ofCheck != found {
		t.Errorf("the record holds %d declared and %d found threads of %s, not %d and %d", ofAgent, ofCheck, run.agent.Name(), declared, found)
	}
}
