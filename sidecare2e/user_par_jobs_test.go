//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-5's steps.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The foreground limit PAR-5's test policy sets, and the most one job shows of its output.
const (
	userParForegroundLimit = 5 * time.Second
	userParJobExcerpt      = 4096
)

// PAR-5's agent and what the person learned of its jobs.
type userParBuilder struct {
	*userParAgent
	ctx    context.Context
	desk   *userParDesk
	repoId sidecar.Id
	// the calls that became jobs, and whether each did at the foreground limit
	jobCallIds map[string]bool
}

// One event of a job as the app got it.
type userParJobEvent struct {
	index      int
	Type       sidecar.HarnessEventType
	Job        string
	Status     string
	Why        string
	Output     string
	StopReason string
	Failed     bool
	QueuedMs   int64
	ElapsedMs  int64
}

// The events of callId's job from from on.
func userParJobEvents(events []*sidecar.HarnessEvent, from int, callId string) []*userParJobEvent {
	jobs := []*userParJobEvent{}
	for index := from; index < len(events); index++ {
		event, call := events[index], ""
		if event.Type != sidecar.HarnessEventJobStart && event.Type != sidecar.HarnessEventJobUpdate && event.Type != sidecar.HarnessEventJobEnd ||
			!event.Decode("call", &call) || call != callId {
			continue
		}
		job := &userParJobEvent{index: index, Type: event.Type}
		event.Decode("job", &job.Job)
		event.Decode("status", &job.Status)
		event.Decode("why", &job.Why)
		event.Decode("output", &job.Output)
		event.Decode("stopReason", &job.StopReason)
		event.Decode("error", &job.Failed)
		event.Decode("queuedMs", &job.QueuedMs)
		event.Decode("elapsedMs", &job.ElapsedMs)
		jobs = append(jobs, job)
	}
	return jobs
}

// Waits for an event of callId's job that done takes.
func (self *userParBuilder) awaitJob(t testing.TB, from int, callId, what string, done func(job *userParJobEvent) bool) *userParJobEvent {
	t.Helper()
	events := self.feed.await(t, what, func(events []*sidecar.HarnessEvent) bool {
		return slices.ContainsFunc(userParJobEvents(events, from, callId), done)
	})
	jobs := userParJobEvents(events, from, callId)
	self.jobCallIds[callId] = jobs[0].Why == "foreground_limit"
	return jobs[slices.IndexFunc(jobs, done)]
}

// Whether the event starts a job.
func userParJobStarted(job *userParJobEvent) bool { return job.Type == sidecar.HarnessEventJobStart }

// Whether the event ends a job.
func userParJobEnded(job *userParJobEvent) bool { return job.Type == sidecar.HarnessEventJobEnd }

// A job as the model reads it.
type userParJobView struct {
	Job    string `json:"job"`
	Call   string `json:"call"`
	Status string `json:"status"`
	SoFar  string `json:"so_far"`
	Result string `json:"result"`
	Error  bool   `json:"error"`
	// the tool that gave the whole result before this message
	GivenBy string `json:"given_by"`
}

// Reads a job's JSON out of what the model got.
func readUserParJob[T any](t testing.TB, text string) *T {
	t.Helper()
	first, last := strings.Index(text, "{"), strings.LastIndex(text, "}")
	view := new(T)
	if first < 0 || last < first || json.Unmarshal([]byte(text[first:last+1]), view) != nil {
		t.Fatalf("the model did not get a job: %q", text)
	}
	return view
}

// A command's result as bash gives it.
type userParBashResult struct {
	ExitCode *int   `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Stdout   string `json:"stdout"`
}

// The messages a request carries that tell the agent of callId's job, oldest first.
func userParJobMessages(t testing.TB, call *computetest.ScriptedCall, callId string) []*userParJobView {
	t.Helper()
	views := []*userParJobView{}
	for _, message := range call.Request.Messages {
		if message.Role != sidecar.InferRoleUser || !strings.Contains(message.Text(), "Job result\n") {
			continue
		}
		if view := readUserParJob[userParJobView](t, message.Text()); view.Call == callId {
			views = append(views, view)
		}
	}
	return views
}

// Whether the app showed the message about callId's ended job on its way to the agent.
func userParJobTold(events []*sidecar.HarnessEvent, from int, callId string) bool {
	jobs := userParJobEvents(events, from, callId)
	index := slices.IndexFunc(jobs, userParJobEnded)
	if index < 0 {
		return false
	}
	told := func(text string) bool {
		return strings.HasPrefix(text, "Job result\n") && strings.Contains(text, fmt.Sprintf(`"call":%q`, callId))
	}
	for _, event := range events[jobs[index].index:] {
		var steering []string
		if event.Type == sidecar.HarnessEventQueueUpdate && event.Decode("steering", &steering) && slices.ContainsFunc(steering, told) {
			return true
		}
		if message := event.Message(); event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Role() == sidecar.HarnessPiRoleUser && told(message.Text()) {
			return true
		}
	}
	return false
}

// Lets the held answer of script's turn at index go once the ends of the jobs of callIds are on their way to the
// agent, and gives the request that told the agent of them: the held one, or the one after it, whose answer is this.
func (self *userParBuilder) hear(t testing.TB, from int, script *userParScript, index int, stall *computetest.ScriptedStall, callIds ...string) *computetest.ScriptedCall {
	t.Helper()
	self.awaitStall(self.ctx, t, stall)
	self.feed.await(t, fmt.Sprintf("the agent to hear of %v", callIds), func(events []*sidecar.HarnessEvent) bool {
		return !slices.ContainsFunc(callIds, func(id string) bool { return !userParJobTold(events, from, id) })
	})
	held := script.request(t, index)
	if !slices.ContainsFunc(callIds, func(id string) bool { return len(userParJobMessages(t, held, id)) == 0 }) {
		stall.Release()
		self.settled(t, from)
		return held
	}
	after := self.desk.script(t, self.told("Job result\n", &computetest.ScriptedTurn{Text: []string{"I have what the commands gave."}}))
	stall.Release()
	self.settled(t, from)
	return after.request(t, 0)
}

// A call of a tool in the model's script.
func userParJobCall(id, tool, arguments string) *computetest.ScriptedToolCall {
	return &computetest.ScriptedToolCall{Id: id, Name: tool, Arguments: arguments}
}

// What a test of 400 cases prints as it runs, some 10 KB.
func userParTestLines(name string) string {
	lines := strings.Builder{}
	for index := range 400 {
		fmt.Fprintf(&lines, "=== RUN   %s/%03d\n", name, index)
	}
	return lines.String()
}

// What the agent does while its jobs run: a note in the repo's README, which no job of the workspace holds.
func (self *userParBuilder) note(id string, base uint64) *computetest.ScriptedToolCall {
	return userParEvsWrite(id, self.repoId, "README.md", self.desk.canary("build1 checks the parser, and noted "+id)+"\n", base)
}

// The note landed beside the jobs.
func (self *userParBuilder) checkNoted(t testing.TB, events []*sidecar.HarnessEvent, from int, id string) {
	t.Helper()
	if call := userParCallOf(t, events, from, id); call.failed {
		t.Fatalf("the note beside the jobs answered %q", call.text)
	}
	if file := self.desk.read(self.ctx, t, self.repoId, "README.md"); !strings.Contains(file.body, "noted "+id) {
		t.Fatalf("the README does not hold the note of %s", id)
	}
}

// Steps 1 and 2. The tests run past the limit, and the agent edits the README in the repo meanwhile; they end while
// its next answer is on its way, and their result is there with the request after it.
func (self *userParBuilder) testSlowTests(t testing.TB) {
	t.Helper()
	const prompt, command = "Run the tests, and say in the README that they run.", "go test ./..."
	gate := self.machine.container.hold(t, command)
	first, second, third := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer first.Release()
	defer second.Release()
	defer third.Release()
	base := self.desk.versions(self.ctx, t, self.repoId, "README.md")["README.md"]
	started := self.desk.planned(t, self.prompted(prompt, userParBash("tests", command, `,"timeout_s":1800`)))
	from := self.prompt(t, prompt)
	gate.await(self.ctx, t)
	self.desk.private(prompt)
	// more than the call's answer holds, which has the first and the last of it
	head, newest := self.desk.canary("ok example.com/build1/parse 0.21s"), self.desk.canary("ok example.com/build1/lex 0.30s")
	gate.print(t, head+"\n"+userParTestLines("TestLexer")+newest+"\n")
	readme := self.desk.canary("build1 checks the parser, and its tests run") + "\n"
	edited := self.desk.script(t, self.after("tests", &computetest.ScriptedTurn{Stall: first,
		ToolCalls: []*computetest.ScriptedToolCall{userParEvsWrite("readme", self.repoId, "README.md", readme, base)}}))
	job := self.awaitJob(t, from, "tests", "the tests to become a job", userParJobStarted)
	if job.Why != "foreground_limit" || job.Status != "running" || job.ElapsedMs < userParForegroundLimit.Milliseconds() ||
		!strings.Contains(job.Output, head) || !strings.Contains(job.Output, newest) || userParJobExcerpt < len(job.Output) {
		t.Fatalf("the tests became a job as %+v", job)
	}
	// the next request is with the model while the tests still run
	self.awaitStall(self.ctx, t, first)
	if running := self.machine.container.running(); !slices.Equal(running, []string{command}) {
		t.Fatalf("build1 ran %v when the agent went on", running)
	}
	early := userParCallOf(t, self.feed.shown(), from, "tests")
	if view := readUserParJob[userParJobView](t, early.text); early.failed || view.Job != job.Job || view.Status != "running" ||
		!strings.HasPrefix(view.SoFar, head) || !strings.HasSuffix(view.SoFar, newest+"\n") || userParJobExcerpt < len(view.SoFar) {
		t.Fatalf("the call answered %q", early.text)
	}
	self.desk.script(t, self.after("readme", &computetest.ScriptedTurn{Stall: second,
		ToolCalls: []*computetest.ScriptedToolCall{userParJobCall("so-far", sidecar.HarnessToolJobRead, fmt.Sprintf(`{"id":%q}`, job.Job))}}))
	self.desk.script(t, self.after("so-far", &computetest.ScriptedTurn{Stall: third,
		ToolCalls: []*computetest.ScriptedToolCall{self.note("again", base+1)}}))
	last := self.desk.script(t,
		self.told("Job result\n", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{userParJobCall("final", sidecar.HarnessToolJobRead, fmt.Sprintf(`{"id":%q}`, job.Job))}}),
		self.after("final", &computetest.ScriptedTurn{Text: []string{"One test fails, and the README says how to run them."}}))
	first.Release()
	self.awaitStall(self.ctx, t, second)
	if file := self.desk.read(self.ctx, t, self.repoId, "README.md"); file.body != readme || file.info.Version != base+1 {
		t.Fatalf("the README stood at version %d while the tests ran", file.info.Version)
	}

	// what the tests print meanwhile shows as it comes, and no oftener than the limit
	middle := "ok example.com/build1/print 0.35s"
	gate.print(t, middle+"\n")
	self.awaitJob(t, from, "tests", "the tests' output to show", func(job *userParJobEvent) bool {
		return job.Type == sidecar.HarnessEventJobUpdate && strings.Contains(job.Output, middle)
	})
	// a job read while it runs gives its output so far, and runs on
	second.Release()
	self.awaitStall(self.ctx, t, third)
	if call := userParCallOf(t, self.feed.shown(), from, "so-far"); call.failed || readUserParJob[userParJobView](t, call.text).Status != "running" ||
		!strings.Contains(call.text, middle) || !slices.Equal(self.machine.container.running(), []string{command}) {
		t.Fatalf("job_read of the running tests gave %q", call.text)
	}

	// the tests end with more output than a message holds, so the message has its head and tail
	tail := "FAIL example.com/build1/print 4.02s"
	gate.print(t, userParTestLines("TestTable")+tail+"\n")
	gate.end(t, 1)
	end := self.awaitJob(t, from, "tests", "the tests to end", userParJobEnded)
	if end.Job != job.Job || end.Status != "done" || end.StopReason != "done" || end.Failed || end.ElapsedMs < job.ElapsedMs {
		t.Fatalf("the tests ended as %+v", end)
	}
	self.feed.await(t, "the tests' result to be on its way", func(events []*sidecar.HarnessEvent) bool { return userParJobTold(events, from, "tests") })
	third.Release()
	events := self.settled(t, from)
	self.checkNoted(t, events, from, "again")
	previous := int64(0)
	for _, shown := range userParJobEvents(events, from, "tests") {
		if shown.Type == sidecar.HarnessEventJobUpdate && shown.ElapsedMs-previous < userParForegroundLimit.Milliseconds() {
			t.Fatalf("the job showed again after %d ms", shown.ElapsedMs-previous)
		}
		previous = shown.ElapsedMs
	}

	// the result came between turns, once, and job_read gives the same
	if messages := userParJobMessages(t, edited.request(t, 0), "tests"); len(messages) != 0 {
		t.Fatal("the agent heard of the tests before they ended")
	}
	messages := userParJobMessages(t, last.request(t, 1), "tests")
	if len(userParJobMessages(t, last.request(t, 0), "tests")) != 1 {
		t.Fatal("the request after the tests ended did not say so")
	}
	if len(messages) != 1 || messages[0].Job != job.Job || messages[0].Status != "done" ||
		!strings.Contains(messages[0].Result, head) || !strings.Contains(messages[0].Result, tail) || !strings.Contains(messages[0].Result, `"exit_code":1`) ||
		userParJobExcerpt < len(messages[0].Result) {
		t.Fatalf("the agent heard of the tests' end as %+v", messages)
	}
	final := readUserParJob[userParJobView](t, userParCallOf(t, events, from, "final").text)
	result := readUserParJob[userParBashResult](t, final.Result)
	if final.Job != job.Job || final.Status != "done" || result.TimedOut || result.ExitCode == nil || *result.ExitCode != 1 ||
		!strings.HasPrefix(result.Stdout, head) || !strings.HasSuffix(result.Stdout, tail+"\n") || !strings.Contains(result.Stdout, "TestTable/200") {
		t.Fatalf("job_read of the ended tests gave status %q", final.Status)
	}
	started.request(t, 0)
}

// Step 3. A command asked for in the background answers at once, and job_stop ends it and all it started.
func (self *userParBuilder) testStopped(t testing.TB) {
	t.Helper()
	const prompt, command = "Soak the parser until I say stop.", "go test -run TestSoak -count=200 ./..."
	self.desk.private(prompt, command)
	container := self.machine.container
	gate := container.hold(t, command)
	bridge, stopping := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer bridge.Release()
	defer stopping.Release()
	base := self.desk.versions(self.ctx, t, self.repoId, "README.md")["README.md"]
	self.desk.planned(t, self.prompted(prompt, userParBash("soak", command, `,"background":true`)),
		self.after("soak", &computetest.ScriptedTurn{Stall: bridge, ToolCalls: []*computetest.ScriptedToolCall{self.note("meanwhile", base)}}))
	from := self.prompt(t, prompt)
	job := self.awaitJob(t, from, "soak", "the soak to start as a job", userParJobStarted)
	self.awaitStall(self.ctx, t, bridge)
	if call := userParCallOf(t, self.feed.shown(), from, "soak"); call.failed || job.Why != "background" || job.Status != "running" || userParForegroundLimit.Milliseconds() <= job.ElapsedMs {
		t.Fatalf("the soak started as %+v and answered %q", job, call.text)
	}
	gate.await(self.ctx, t)
	round := self.desk.canary("ok example.com/build1/parse round 1")
	gate.print(t, round+"\n")
	self.awaitJob(t, from, "soak", "the soak's output to show", func(job *userParJobEvent) bool { return strings.Contains(job.Output, round) })
	stopped := self.desk.script(t,
		self.after("meanwhile", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{userParJobCall("stop", sidecar.HarnessToolJobStop, fmt.Sprintf(`{"id":%q}`, job.Job))}}),
		self.next(&computetest.ScriptedTurn{Stall: stopping, Text: []string{"I asked it to stop."}}))
	bridge.Release()
	end := self.awaitJob(t, from, "soak", "the soak to end", userParJobEnded)
	if !container.run(t, command).gone() {
		t.Fatal("the soak's processes outlived job_stop")
	}
	if end.Job != job.Job || end.Status != "stopped" || end.StopReason != "stopped" || !strings.Contains(end.Output, round) {
		t.Fatalf("the stopped soak ended as %+v", end)
	}
	heard := self.hear(t, from, stopped, 1, stopping, "soak")
	self.checkNoted(t, self.feed.shown(), from, "meanwhile")
	if messages := userParJobMessages(t, heard, "soak"); len(messages) != 1 || messages[0].Status != "stopped" || !strings.Contains(messages[0].SoFar, round) {
		t.Fatalf("the agent heard of the stopped soak as %+v", messages)
	}
}

// Step 4. Nine jobs that touch nothing of each other's: eight run, and the ninth once one of them ends.
func (self *userParBuilder) testNine(t testing.TB) {
	t.Helper()
	const prompt, count = "Read the nine build logs.", 9
	self.desk.private(prompt)
	container := self.machine.container
	calls, ids, gates := []*computetest.ScriptedToolCall{}, []string{}, []*userParGate{}
	for index := 1; index <= count; index++ {
		name := fmt.Sprintf("build-%d.log", index)
		if err := os.WriteFile(filepath.Join(container.root, name), []byte("log "+fmt.Sprint(index)+" ends\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ids, gates = append(ids, fmt.Sprintf("log-%d", index)), append(gates, container.hold(t, "cat "+name))
		calls = append(calls, userParBash(ids[index-1], "cat "+name, `,"background":true`))
	}
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	script := self.desk.planned(t, self.prompted(prompt, calls...),
		self.after(ids[count-1], &computetest.ScriptedTurn{Stall: stall, Text: []string{"Nine reads are under way."}}))
	from := self.prompt(t, prompt)
	self.awaitStall(self.ctx, t, stall)
	running, queued := []int{}, -1
	for index, id := range ids {
		job := self.awaitJob(t, from, id, id+" to start as a job", userParJobStarted)
		if job.Status == "running" {
			running = append(running, index)
			gates[index].await(self.ctx, t)
		} else if job.Status == "queued" && job.Why == "queued" && queued < 0 {
			queued = index
		} else {
			t.Fatalf("%s started as %+v:\n%s", id, job, userParShown(self.feed.shown()[from:]))
		}
	}
	if len(running) != count-1 || queued < 0 || len(container.running()) != count-1 {
		t.Fatalf("of nine jobs %d ran, and build1 ran %v", len(running), container.running())
	}
	freed := self.desk.random.IntN(len(running))
	gates[running[freed]].end(t, 0)
	self.awaitJob(t, from, ids[running[freed]], "the first job to end", userParJobEnded)
	gates[queued].await(self.ctx, t)
	if job := self.awaitJob(t, from, ids[queued], "the queued job to run", func(job *userParJobEvent) bool { return job.Status == "running" }); job.Type != sidecar.HarnessEventJobUpdate {
		t.Fatalf("the queued job ran as %+v", job)
	}
	for index, gate := range gates {
		if index != running[freed] {
			gate.end(t, 0)
		}
	}
	heard := self.hear(t, from, script, 1, stall, ids...)
	for index, id := range ids {
		if messages := userParJobMessages(t, heard, id); len(messages) != 1 || !strings.Contains(messages[0].Result, fmt.Sprintf("log %d ends", index+1)) {
			t.Fatalf("the agent heard of %s as %+v", id, messages)
		}
	}
}

// Step 5. The agent ends its turn with a job running, the run shows it, and the job's end resumes the run. The build
// prints more than bash keeps of a stream, and the job's result is cut there as the call's would be.
func (self *userParBuilder) testEndedTurn(t testing.TB) {
	t.Helper()
	const prompt, command = "Check the build in the background, and tell me when it's done.", "go build ./..."
	const waiting, answer = "The build is running. I'll tell you when it ends.", "The build is done."
	self.desk.private(prompt, waiting, answer)
	gate := self.machine.container.hold(t, command)
	script := self.desk.planned(t, self.prompted(prompt, userParBash("build", command, `,"background":true`)),
		self.after("build", &computetest.ScriptedTurn{Text: []string{waiting}}),
		self.told("Job result\n", &computetest.ScriptedTurn{Text: []string{answer}}))
	from := self.prompt(t, prompt)
	events := self.settled(t, from)
	ended := userParIndex(events, from, sidecar.HarnessEventAgentSettled, "")
	job := self.awaitJob(t, from, "build", "the build to start as a job", userParJobStarted)
	gate.await(self.ctx, t)
	// the ended turn's run still shows the job
	self.awaitActivity(self.ctx, t, "the run to show its running job", func(run *sidecar.HarnessRunActivity) bool {
		return len(run.Jobs) == 1 && run.Jobs[0].Id == job.Job && run.Jobs[0].Status == "running"
	})
	built, past := self.desk.canary("# example.com/build1"), "the build's last line"
	kept := int(self.machine.harness.Settings().BashStreamByteCount)
	gate.print(t, built+"\n"+strings.Repeat("compile: a package of build1\n", kept/len("compile: a package of build1\n")+1)+past+"\n")
	gate.end(t, 0)
	events = self.settled(t, ended+1)
	messages := userParJobMessages(t, script.request(t, 2), "build")
	if len(messages) != 1 || messages[0].Job != job.Job || !strings.Contains(messages[0].Result, `"exit_code":0`) || !strings.Contains(messages[0].Result, built) ||
		!strings.HasSuffix(messages[0].Result, `"stdout_truncated":true}`) || strings.Contains(messages[0].Result, past) || userParJobExcerpt < len(messages[0].Result) {
		t.Fatalf("the agent heard of the build as %+v", messages)
	}
	self.awaitActivity(self.ctx, t, "the run to show no job", func(run *sidecar.HarnessRunActivity) bool { return len(run.Jobs) == 0 })
}

// Holds. The model's own time limit still stops a command that became a job.
func (self *userParBuilder) testHardStop(t testing.TB) {
	t.Helper()
	const prompt, command = "Vet the repo, for eight seconds at most.", "go vet ./..."
	self.desk.private(prompt)
	gate := self.machine.container.hold(t, command)
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	script := self.desk.planned(t, self.prompted(prompt, userParBash("vet", command, `,"timeout_s":8`)),
		self.next(&computetest.ScriptedTurn{Stall: stall, Text: []string{"Vet is still going."}}))
	from := self.prompt(t, prompt)
	gate.await(self.ctx, t)
	checked := "# example.com/build1"
	gate.print(t, checked+"\n")
	self.awaitJob(t, from, "vet", "vet to become a job", userParJobStarted)
	end := self.awaitJob(t, from, "vet", "vet to reach its time limit", userParJobEnded)
	if end.StopReason != "timed_out" || end.ElapsedMs < 8000 || !self.machine.container.run(t, command).gone() {
		t.Fatalf("vet ended as %+v", end)
	}
	messages := userParJobMessages(t, self.hear(t, from, script, 1, stall, "vet"), "vet")
	if len(messages) != 1 || !strings.Contains(messages[0].Result, `"timed_out":true`) || !strings.Contains(messages[0].Result, checked) {
		t.Fatalf("the agent heard of vet as %+v", messages)
	}
}

// What job_wait gives the model.
type userParWaitView struct {
	Settled []*userParJobView `json:"settled"`
	Working []string          `json:"working"`
}

// Holds. job_wait returns when one or all of its jobs ended, or at its timeout with those that did, and is no job.
func (self *userParBuilder) testWaits(t testing.TB) {
	t.Helper()
	const prompt = "Read both reports and wait for them."
	self.desk.private(prompt)
	const timeoutMs = 1500
	container := self.machine.container
	for _, name := range []string{"one.txt", "two.txt"} {
		if err := os.WriteFile(filepath.Join(container.root, name), []byte("report "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gates := map[string]*userParGate{"one": container.hold(t, "cat one.txt"), "two": container.hold(t, "cat two.txt")}
	bridge := computetest.NewScriptedStall(0)
	defer bridge.Release()
	base := self.desk.versions(self.ctx, t, self.repoId, "README.md")["README.md"]
	self.desk.planned(t, self.prompted(prompt, userParBash("one", "cat one.txt", `,"background":true`), userParBash("two", "cat two.txt", `,"background":true`)),
		self.after("two", &computetest.ScriptedTurn{Stall: bridge, ToolCalls: []*computetest.ScriptedToolCall{self.note("while", base)}}))
	from := self.prompt(t, prompt)
	jobIds := map[string]string{}
	for id, gate := range gates {
		jobIds[id] = self.awaitJob(t, from, id, id+" to start as a job", userParJobStarted).Job
		gate.await(self.ctx, t)
	}
	self.awaitStall(self.ctx, t, bridge)
	wait := func(id, mode string, timeout int) *computetest.ScriptedToolCall {
		return userParJobCall(id, sidecar.HarnessToolJobWait, fmt.Sprintf(`{"ids":[%q,%q],"mode":%q,"timeout_ms":%d}`, jobIds["one"], jobIds["two"], mode, timeout))
	}
	// one ends first or two does, as the seed has it
	early, late := "one", "two"
	if self.desk.random.IntN(2) == 0 {
		early, late = late, early
	}
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	script := self.desk.script(t,
		self.after("while", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{wait("any", "any", 60_000)}}),
		self.next(&computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{wait("brief", "all", timeoutMs)}}),
		self.next(&computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{wait("all", "all", 60_000)}}),
		self.next(&computetest.ScriptedTurn{Stall: stall, Text: []string{"Both reports are read."}}))
	bridge.Release()
	open := func(id string) func(events []*sidecar.HarnessEvent) bool {
		return func(events []*sidecar.HarnessEvent) bool { return userParJobWaitOf(events, from, id) != nil }
	}
	events := self.feed.await(t, "job_wait to wait for either job", open("any"))
	if 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "any") {
		t.Fatal("job_wait returned with both jobs running")
	}
	gates[early].end(t, 0)
	events = self.feed.await(t, "job_wait to wait for both jobs", open("all"))
	any, brief := readUserParJob[userParWaitView](t, userParCallOf(t, events, from, "any").text), readUserParJob[userParWaitView](t, userParCallOf(t, events, from, "brief").text)
	for mode, view := range map[string]*userParWaitView{"any": any, "all": brief} {
		if len(view.Settled) != 1 || view.Settled[0].Job != jobIds[early] || !strings.Contains(view.Settled[0].Result, "report "+early+".txt") || !slices.Equal(view.Working, []string{jobIds[late]}) {
			t.Fatalf("job_wait %s returned %+v with %v working", mode, view.Settled, view.Working)
		}
	}
	if timed := userParJobWaitOf(events, from, "brief"); timed.end == nil || timed.end.Ended != sidecar.HarnessWaitDeadline || timed.end.DurationMs < timeoutMs {
		t.Fatalf("job_wait ended before its timeout: %+v", timed.end)
	}
	// the wait goes on past the foreground limit, which the running job's own next report measures
	reports := len(userParJobEvents(events, from, late))
	for round := 1; round <= 2; round++ {
		gates[late].print(t, fmt.Sprintf("round %d\n", round))
		events = self.feed.await(t, "the running job to report", func(events []*sidecar.HarnessEvent) bool {
			return reports+round <= len(userParJobEvents(events, from, late))
		})
	}
	if 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "all") {
		t.Fatal("job_wait for both returned with one running")
	}
	gates[late].end(t, 0)
	heard := self.hear(t, from, script, 3, stall, early, late)
	events = self.feed.shown()
	self.checkNoted(t, events, from, "while")
	// job_wait gave each result whole, so each job's own message says only that it ended
	for _, id := range []string{early, late} {
		told := userParJobMessages(t, heard, id)
		if len(told) != 1 || told[0].Status != "done" || told[0].Result != "" || told[0].SoFar != "" || told[0].GivenBy != sidecar.HarnessToolJobWait {
			t.Fatalf("the agent heard of the end of %s after job_wait as %+v", id, told)
		}
	}
	if all := readUserParJob[userParWaitView](t, userParCallOf(t, events, from, "all").text); len(all.Settled) != 2 || len(all.Working) != 0 {
		t.Fatalf("job_wait for both returned %d settled and %d working", len(all.Settled), len(all.Working))
	}
	for _, id := range []string{"any", "brief", "all"} {
		if len(userParJobEvents(events, from, id)) != 0 {
			t.Fatalf("job_wait %s became a job itself", id)
		}
	}
}

// The wait for jobs that a job_wait call began, or nil.
func userParJobWaitOf(events []*sidecar.HarnessEvent, from int, callId string) *userParWait {
	for _, wait := range userParWaitsOf(events, from) {
		if wait.start.Cause == sidecar.HarnessWaitJob && wait.start.Row == "K-24" && wait.start.CallId == callId {
			return wait
		}
	}
	return nil
}

// Also. A write to the workspace behind a running command's job waits for the job's end.
func (self *userParBuilder) testBehind(t testing.TB) {
	t.Helper()
	const prompt, command = "Generate the tables, then note it in the workspace.", "go generate ./..."
	self.desk.private(prompt)
	gate := self.machine.container.hold(t, command)
	stall := computetest.NewScriptedStall(0)
	defer stall.Release()
	note := self.desk.canary("the tables are generated") + "\n"
	script := self.desk.planned(t, self.prompted(prompt, userParBash("generate", command, `,"background":true`)),
		self.after("generate", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{
			userParJobCall("note", "edit", fmt.Sprintf(`{"path":"README.md","edits":[{"oldText":%q,"newText":%q}]}`, "build1 checks the parser", "build1 checks the parser. "+strings.TrimSpace(note)))}}),
		self.next(&computetest.ScriptedTurn{Stall: stall, Text: []string{"The note is in."}}))
	from := self.prompt(t, prompt)
	gate.await(self.ctx, t)
	events := self.feed.await(t, "the edit to wait for the job", func(events []*sidecar.HarnessEvent) bool {
		return userParWaitOn(events, from, "note", "generate") != nil
	})
	contents, err := os.ReadFile(filepath.Join(self.workspace, "README.md"))
	if err != nil || strings.Contains(string(contents), strings.TrimSpace(note)) || 0 <= userParIndex(events, from, sidecar.HarnessEventToolExecutionEnd, "note") {
		t.Fatalf("the edit ran beside the job: %v", err)
	}
	gate.end(t, 0)
	if messages := userParJobMessages(t, self.hear(t, from, script, 2, stall, "generate"), "generate"); len(messages) != 1 {
		t.Fatalf("the agent heard of the tables %d times", len(messages))
	}
	events = self.feed.shown()
	contents, err = os.ReadFile(filepath.Join(self.workspace, "README.md"))
	if call := userParCallOf(t, events, from, "note"); err != nil || call.failed || !strings.Contains(string(contents), strings.TrimSpace(note)) {
		t.Fatalf("the edit behind the job returned %q: %v", call.text, err)
	}
}

// Holds. The run's meter counts the time every job ran, whichever turn it ended in.
func (self *userParBuilder) checkMeter(t testing.TB) {
	t.Helper()
	meter, err := self.machine.harness.ParallelMeter(self.Id(), self.Run().Id())
	if err != nil || meter == nil {
		t.Fatalf("the run has no meter: %v", err)
	}
	events, ranMs := self.feed.shown(), int64(0)
	for id := range self.jobCallIds {
		jobs := userParJobEvents(events, 0, id)
		ranMs += jobs[len(jobs)-1].ElapsedMs
	}
	// a job's own clock starts a moment before the meter counts it
	if ranMs == 0 || meter.WorkMs+int64(len(self.jobCallIds)) < ranMs {
		t.Fatalf("the meter counts %d ms of work, and the jobs alone ran %d ms", meter.WorkMs, ranMs)
	}
}

// Holds. Each job is one call in the signed record: its result once, as the call gave it, with the time it took to give
// it, and its end as a message. A command and a read of the person's own files cost nothing, as a job or not: the run's
// charge is its model calls'.
func (self *userParBuilder) checkRecord(t testing.TB, view *sidecar.SessionRunView) {
	t.Helper()
	record, ends := self.desk.recorded(self.ctx, t, view.RunId, view), map[string]int{}
	for _, text := range record.told {
		if strings.HasPrefix(text, "Job result\n") || strings.Contains(text, "\nJob result\n") {
			ends[readUserParJob[userParJobView](t, text).Call]++
		}
	}
	limitMs := self.machine.harness.Settings().JobForegroundLimit.Milliseconds()
	for id, atLimit := range self.jobCallIds {
		record.checkCalls(t, id)
		if ends[id] != 1 {
			t.Fatalf("the record holds %d ends of %s", ends[id], id)
		}
		receipt := record.receipts[id]
		tookMs := receipt.GetEndedMillis() - receipt.GetStartedMillis()
		if receipt.GetStartedMillis() <= 0 || tookMs < 0 || atLimit && tookMs < limitMs {
			t.Fatalf("the record says %s took %d ms", id, tookMs)
		}
	}

	var usage []*protocol.ModelUsage
	entries, _ := self.desk.reader.Reader().EntriesOfKinds(self.desk.vaultId, 0, sidecar.RecordKindCost)
	for _, entry := range entries {
		if !bytes.Equal(entry.Header.Header.GetRunId(), view.RunId.Bytes()) {
			continue
		}
		cost := &protocol.RunCostBody{}
		if entry.State != sidecar.RecordEntryLive || proto.Unmarshal(entry.Body, cost) != nil || len(cost.GetUsage()) != 1 || cost.GetMeteredBytes() != 0 {
			t.Fatalf("the record holds a cost of the run as %+v", cost)
		}
		// each idle writes the run's cost so far
		if usage == nil || usage[0].GetCalls() < cost.GetUsage()[0].GetCalls() {
			usage = cost.GetUsage()
		}
	}
	if usage == nil || usage[0].GetCalls() != uint64(len(view.Calls)) || usage[0].GetReportedMicroUsd() != 0 {
		t.Fatalf("the record charges the run %+v for its %d model calls", usage, len(view.Calls))
	}
}
