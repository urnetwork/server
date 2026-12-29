//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The bench host of PICK-8 and PICK-9: the tag set's private fixtures, and a scripted stand-in for each combination it
// measures. A trial is a real run of the Harness on PAR-16's host, whose clock only the stand-in's own turns move. What
// the run spent, how long it took and which calls its answer came from are read back from its signed record, never from
// the script.
//
//	a run    reads what the task names, reads a file it has no use for, writes the answer with a mistake, writes it
//	         again and says so. The first read and the last write are its useful work
//	a miss   the same run, whose last write still has the mistake
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	userPickBenchModel = "tag-worker"
	// the file a tag task asks for
	userPickBenchAnswer = "count.md"
	// eight tasks, three rounds each
	userPickBenchRuns  = 24
	userPickBenchCalls = 5
	userPickBenchLimit = 24 * time.Hour
)

// What a run spends on each of the two calls its answer comes from. It is the same for every combination, so that
// combinations differ in their price, their time, their success and what they waste.
var userPickBenchUseful = sidecar.PickerClasses{Fresh: 15_000, Read: 10_000, Output: 2_500}

// One cell to measure: a combination on a type, as its stand-in works.
type userPickArm struct {
	task         sidecar.PickerTask
	combination  string
	quantization string
	date         string
	// how many of its runs end right
	passes int
	// what each run spends, and how long its calls take together
	spent sidecar.PickerClasses
	takes time.Duration
}

// What a run spends where it wastes as much as it uses, and times that.
func userPickBenchSpent(times int64) sidecar.PickerClasses {
	return sidecar.PickerClasses{Fresh: 60_000 * times, Read: 40_000 * times, Output: 10_000 * times}
}

// What the person of a tag task asks, and the files they give.
type userPickTagTask struct {
	Prompt string            `json:"prompt"`
	Files  map[string]string `json:"files"`
}

// A tag task's key: the answer whole, and the files it follows from.
type userPickTagKey struct {
	Answer  string   `json:"answer"`
	Sources []string `json:"sources"`
}

// One bench host: its commitments, published before its first run, and what it has measured.
type userPickBench struct {
	t        testing.TB
	release  *sidecar.PickerRelease
	fixtures []harnessbench.TagFixture
	tags     *harnessbench.TagBench
	host     *par16Host

	arm *userPickArm
	// the arm's runs so far, and what all arms' runs are charged
	runs    int
	charged int64
	// the calls the run under way still makes
	turns []*computetest.ScriptedTurn
}

// Runs a bench on the simulated clock, which ends with it.
func runUserPickBench(t *testing.T, name string, run func(t testing.TB, ctx context.Context, bench *userPickBench)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		bench := &userPickBench{t: t, release: userPickRelease(), fixtures: userPickTagFixtures(t)}
		defer bench.close()
		tags, err := harnessbench.NewTagBench(name, bench.commitments(t))
		if err != nil {
			t.Fatal(err)
		}
		bench.tags = tags
		run(t, ctx, bench)
	})
}

// The private tag set: the twenty held-out tasks and the bench's additions, eight a type.
func userPickTagFixtures(t testing.TB) []harnessbench.TagFixture {
	t.Helper()
	held := []harnessbench.TagFixture{}
	for _, part := range []struct {
		task  sidecar.PickerTask
		size  string
		count int
	}{{sidecar.PickerFiles, "L", 4}, {sidecar.PickerHardBug, "L", 4}, {sidecar.PickerBuild, "L", 4}, {sidecar.PickerQuickFix, "S", 4},
		{sidecar.PickerOps, "M", 2}, {sidecar.PickerResearch, "M", 2}} {
		for range part.count {
			held = append(held, harnessbench.TagFixture{Id: fmt.Sprintf("held-out-%02d", len(held)+1), Task: part.task, Size: part.size})
		}
	}
	added, err := harnessbench.TagAdditions(held)
	if err != nil {
		t.Fatal(err)
	}
	fixtures := slices.Concat(held, added)
	for index := range fixtures {
		boxes := 40 + index
		fixture, err := json.Marshal(&userPickTagTask{Prompt: "Write how many boxes the cellar holds to " + userPickBenchAnswer + ".", Files: map[string]string{
			"cellar.md": fmt.Sprintf("The cellar holds %d boxes.\n", boxes), "attic.md": fmt.Sprintf("The attic holds %d chairs.\n", 2*boxes)}})
		if err != nil {
			t.Fatal(err)
		}
		key, err := json.Marshal(&userPickTagKey{Answer: fmt.Sprintf("%d boxes\n", boxes), Sources: []string{"cellar.md"}})
		if err != nil {
			t.Fatal(err)
		}
		fixtures[index].Fixture, fixtures[index].Key = fixture, key
		fixtures[index].Checker = []byte("The answer file holds the key's answer and nothing else.")
	}
	return fixtures
}

// The digests the bench publishes before it runs anything.
func (self *userPickBench) commitments(t testing.TB) []sidecar.PickerCommitment {
	t.Helper()
	held := sidecar.DefaultPickerSettings().HoldoutCount
	published, err := harnessbench.TagCommitments(self.fixtures[:held], self.fixtures[held:])
	if err != nil {
		t.Fatal(err)
	}
	return published
}

// Starts the bench's next round of measurements over what it has published.
func (self *userPickBench) resume(t testing.TB) {
	t.Helper()
	tags, err := harnessbench.ResumeTagBench(self.tags.Results.Bench, self.commitments(t), self.tags.Results)
	if err != nil {
		t.Fatal(err)
	}
	self.tags, self.charged = tags, 0
}

// The release's line of the arm's one model.
func (self *userPickBench) model(id string) sidecar.PickerModel {
	index := slices.IndexFunc(self.release.Models, func(model sidecar.PickerModel) bool { return model.Id == id })
	if index < 0 {
		self.t.Fatalf("the release has no %s", id)
	}
	return self.release.Models[index]
}

// Measures one cell whole, and checks what the bench keeps of each of its runs.
func (self *userPickBench) measure(ctx context.Context, arm userPickArm) {
	t := self.t
	t.Helper()
	self.arm, self.runs = &arm, 0
	model, before := self.model(arm.combination), len(self.tags.Runs)
	setup := sidecar.PickerSetup{Provider: model.Provider, Serving: model.Serving, Quantization: cmp.Or(arm.quantization, "fixture"), Effort: "high", Strength: "strong"}
	if err := self.tags.Measure(ctx, sidecar.PickerMeasurement{Task: arm.task, Combination: arm.combination, Bench: self.tags.Results.Bench, Date: arm.date, Worker: setup},
		self.fixtures, nil, self.run); err != nil {
		t.Fatalf("measure %s on %s: %v", arm.combination, arm.task, err)
	}
	if ran := len(self.tags.Runs) - before; ran != userPickBenchRuns || self.runs != userPickBenchRuns {
		t.Errorf("%s on %s took %d runs, %d of its own", arm.combination, arm.task, self.runs, ran)
	}
	if self.tags.SpentNanoUsd != self.charged {
		t.Errorf("the bench counts %d nano-USD of the %d its runs were charged", self.tags.SpentNanoUsd, self.charged)
	}
	index := slices.IndexFunc(self.tags.Results.Cells, func(cell sidecar.PickerMeasurement) bool {
		return cell.Task == arm.task && cell.Combination == arm.combination
	})
	if index < 0 {
		t.Fatalf("the bench keeps no cell of %s on %s", arm.combination, arm.task)
	}
	self.checkCell(t, &arm, self.tags.Results.Cells[index])
}

// Holds a measured cell to what its runs were: each of the type's eight tasks once a round, with its tokens by class,
// its time, whether it passed, and of a pass the two calls its answer came from.
func (self *userPickBench) checkCell(t testing.TB, arm *userPickArm, cell sidecar.PickerMeasurement) {
	t.Helper()
	want := map[string]bool{}
	for _, fixture := range self.fixtures {
		if fixture.Task == arm.task {
			for round := 1; round <= 3; round++ {
				want[fmt.Sprintf("%s %d", fixture.Id, round)] = true
			}
		}
	}
	passed, active := 0, arm.takes.Milliseconds()
	useful := sidecar.PickerUseful{Calls: 2, ActiveMs: 2 * active / userPickBenchCalls, Tokens: sidecar.PickerClasses{
		Fresh: 2 * userPickBenchUseful.Fresh, Read: 2 * userPickBenchUseful.Read, Output: 2 * userPickBenchUseful.Output}}
	for _, trial := range cell.Trials {
		run := fmt.Sprintf("%s %d", trial.TaskId, trial.Round)
		if !want[run] {
			t.Errorf("%s on %s has the run %s twice, or another type's", arm.combination, arm.task, run)
		}
		delete(want, run)
		share := sidecar.PickerUseful{}
		if trial.Counts.Passed {
			passed++
			share = useful
		}
		if trial.Counts.Worker != (sidecar.PickerUsage{Tokens: arm.spent, ActiveMs: active}) || trial.Counts.Mentor != (sidecar.PickerUsage{}) ||
			trial.Counts.ElapsedMs != active || trial.Counts.Useful != share {
			t.Errorf("%s on %s counts %s as %+v, want %+v over %d ms, of which %+v is useful", arm.combination, arm.task, run, trial.Counts, arm.spent, active, share)
		}
	}
	if len(want) != 0 || passed != arm.passes {
		t.Errorf("%s on %s passed %d of %d runs, want %d, and lacks %v", arm.combination, arm.task, passed, len(cell.Trials), arm.passes, want)
	}
}

// The bench's host, a new one once its vault has taken as many runs as one reads quickly.
func (self *userPickBench) open(ctx context.Context) *par16Host {
	if self.host != nil && self.host.trials == due14HostTrials {
		self.close()
	}
	if self.host == nil {
		worker, spare := computetest.ScriptedManifestModel(userPickBenchModel), computetest.ScriptedManifestModel("spare")
		worker.ContextWindow, worker.MaxOutput = 1024*1024, 64*1024
		worker.HarnessStrength = sidecar.HarnessStrengthStrong
		self.host = newPar16Host(self.t, ctx, par16Strong, harnessbench.ProfileLocal, worker, spare)
		self.host.worker = self.infer
	}
	return self.host
}

// Closes the bench's Harness, if one is open.
func (self *userPickBench) close() {
	if self.host != nil {
		self.host.harness.Close()
		self.host = nil
	}
}

// The calls of one run. The three its answer doesn't come from share what is left of what the run spends, the last
// taking what the others leave.
func (self *userPickBench) script(task *userPickTagTask, key *userPickTagKey, wrong bool) []*computetest.ScriptedTurn {
	const mistake = "a dozen boxes\n"
	answer := key.Answer
	if wrong {
		answer = mistake
	}
	usage := func(tokens sidecar.PickerClasses) *sidecar.InferUsage {
		return &sidecar.InferUsage{InputTokens: uint64(tokens.Fresh + tokens.Read), CachedTokens: uint64(tokens.Read), OutputTokens: uint64(tokens.Output)}
	}
	waste := sidecar.PickerClasses{Fresh: (self.arm.spent.Fresh - 2*userPickBenchUseful.Fresh) / 3, Read: (self.arm.spent.Read - 2*userPickBenchUseful.Read) / 3,
		Output: (self.arm.spent.Output - 2*userPickBenchUseful.Output) / 3}
	unused := ""
	for path := range task.Files {
		if !slices.Contains(key.Sources, path) {
			unused = path
		}
	}
	match := &computetest.ScriptedMatch{Model: "local-" + userPickBenchModel + "-off"}
	turn := func(tokens sidecar.PickerClasses, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: match, ToolCalls: calls, Usage: usage(tokens)}
	}
	spent, useful := self.arm.spent, userPickBenchUseful
	said := turn(sidecar.PickerClasses{Fresh: spent.Fresh - 2*(useful.Fresh+waste.Fresh), Read: spent.Read - 2*(useful.Read+waste.Read),
		Output: spent.Output - 2*(useful.Output+waste.Output)})
	said.Text = []string{"The count is written."}
	return []*computetest.ScriptedTurn{
		// a strong harness has the model say what it understood before its first change
		turn(userPickBenchUseful, slices.Concat(parPlans(self.t, "Count the boxes").ToolCalls, []*computetest.ScriptedToolCall{
			dueCall(self.t, "source", "read", map[string]string{"path": key.Sources[0]})})...),
		turn(waste, dueCall(self.t, "unused", "read", map[string]string{"path": unused})),
		turn(waste, dueWrite(self.t, "mistake", userPickBenchAnswer, mistake)),
		turn(userPickBenchUseful, dueWrite(self.t, "answer", userPickBenchAnswer, answer)),
		said,
	}
}

// Gives a call the run's next turn, which takes its time once the stream has started.
func (self *userPickBench) infer(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	if len(self.turns) == 0 {
		return nil, errors.New("the bench's run made a call past its last")
	}
	turn := self.turns[0]
	self.turns = self.turns[1:]
	if err := self.host.model.Script(turn); err != nil {
		return nil, err
	}
	events, err := open(ctx, request)
	if err != nil {
		return nil, err
	}
	return par16Timed(ctx, events, self.arm.takes/userPickBenchCalls, func() {}), nil
}

// Runs one trial to its end and reads its evidence: the checker's from the workspace, the rest from the signed record.
func (self *userPickBench) run(ctx context.Context, fixture harnessbench.TagFixture, cell sidecar.PickerMeasurement, _ int64, limit int64) (harnessbench.TagTrial, error) {
	none := harnessbench.TagTrial{}
	task, key := &userPickTagTask{}, &userPickTagKey{}
	if err := errors.Join(json.Unmarshal(fixture.Fixture, task), json.Unmarshal(fixture.Key, key)); err != nil {
		return none, err
	}
	// the misses fall evenly among the rounds
	misses := userPickBenchRuns - self.arm.passes
	wrong := (self.runs+1)*misses/userPickBenchRuns != self.runs*misses/userPickBenchRuns
	self.runs++
	host := self.open(ctx)
	host.trials++
	self.turns = self.script(task, key, wrong)
	agent, err := host.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("tag-%d", host.trials), Model: "local-" + userPickBenchModel + "-off",
		Task: string(fixture.Task), Tools: []string{"read", "write", sidecar.AgentToolWorkPlan}, Hedge: sidecar.HarnessHedgeOff})
	if err != nil {
		return none, err
	}
	defer agent.Close()
	entries, err := agentFolders(host.parent)
	if err != nil || len(entries) != 1 {
		return none, fmt.Errorf("the run has %d workspaces: %v", len(entries), err)
	}
	workspace := filepath.Join(host.parent, entries[0].Name())
	for path, text := range task.Files {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(text), 0o600); err != nil {
			return none, err
		}
	}
	limited := time.NewTimer(userPickBenchLimit)
	defer limited.Stop()
	start := time.Now()
	if err := agent.Prompt(ctx, task.Prompt, nil); err != nil {
		return none, err
	}
	for settled := false; !settled; {
		select {
		case event := <-host.events:
			if failed := false; event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("isError", &failed) && failed {
				id, result := "", json.RawMessage{}
				event.Decode("toolCallId", &id)
				event.Decode("result", &result)
				return none, fmt.Errorf("%s's call %s failed: %s", fixture.Id, id, result)
			}
			if settled = event.Type == sidecar.HarnessEventAgentSettled && event.Agent == agent.Id().String(); settled {
				reason, message := "", ""
				event.Decode("stopReason", &reason)
				event.Decode("errorMessage", &message)
				if reason != sidecar.HarnessStopEnded || len(self.turns) != 0 {
					return none, fmt.Errorf("the run ended %q with %d calls to make: %s", reason, len(self.turns), message)
				}
			}
		case <-limited.C:
			return none, fmt.Errorf("%s did not settle, %d calls left", fixture.Id, len(self.turns))
		}
	}
	wall, runId := time.Since(start), agent.Run().Id()
	answer, err := os.ReadFile(filepath.Join(workspace, userPickBenchAnswer))
	if err != nil {
		return none, err
	}
	recorded, err := self.recorded(ctx, runId, key)
	if err != nil {
		return none, fmt.Errorf("%s: %w", fixture.Id, err)
	}
	if elapsed := time.Duration(recorded.ElapsedMs) * time.Millisecond; wall < elapsed || elapsed+time.Second < wall {
		return none, fmt.Errorf("%s's record says it took %s of %s", fixture.Id, elapsed, wall)
	}
	trial := harnessbench.TagTrial{Id: harnessbench.RunId(runId), CallRecord: *recorded, Checker: harnessbench.CheckerFail, Record: harnessbench.RecordClean}
	if string(answer) == key.Answer {
		trial.Checker = harnessbench.CheckerPass
	}
	price := self.model(cell.Combination).Price.NanoUsd
	for _, call := range recorded.Calls {
		tokens := call.Usage.Tokens
		trial.ChargeNanoUsd += tokens.Fresh*price.Fresh + tokens.Read*price.Read + tokens.Write*price.Write + tokens.Output*price.Output
	}
	if limit < trial.ChargeNanoUsd {
		return none, fmt.Errorf("%s was charged %d of the %d nano-USD it may cost", fixture.Id, trial.ChargeNanoUsd, limit)
	}
	self.charged += trial.ChargeNanoUsd
	return trial, nil
}

// The run's calls as its own signed record has them, each with what it read or wrote. The call that last wrote the
// answer is the one kept, and it follows from the calls that had read what the key says the answer comes from.
func (self *userPickBench) recorded(ctx context.Context, runId sidecar.Id, key *userPickTagKey) (*harnessbench.RecordedRun, error) {
	observed, err := self.host.read(ctx, runId)
	if err != nil {
		return nil, err
	}
	if observed.Incomplete || len(observed.Gaps) != 0 {
		return nil, fmt.Errorf("the run's record is incomplete: %v", observed.Gaps)
	}
	view, err := self.host.reader.SessionReader().Open(ctx, self.host.vaultId, runId)
	if err != nil {
		return nil, err
	}
	toolMs := map[string]int64{}
	entries, _ := self.host.reader.Reader().EntriesOfKinds(self.host.vaultId, 0, sidecar.RecordKindToolCall)
	for _, entry := range entries {
		body := &protocol.ToolCallBody{}
		if !slices.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) {
			continue
		}
		if err := proto.Unmarshal(entry.BodyBytes(), body); err != nil {
			return nil, err
		}
		toolMs[body.GetToolUseId()] = body.GetEndedMillis() - body.GetStartedMillis()
	}
	run, reads, first, last := &harnessbench.RecordedRun{}, map[string][]string{}, int64(0), int64(0)
	for _, read := range view.Calls {
		body := read.Body
		if body == nil {
			return nil, errors.New("the record holds a model call without its body")
		}
		first, last = cmp.Or(first, body.GetStartedMillis()), body.GetStartedMillis()+int64(body.GetDurationMillis())
		cached, written := int64(body.GetCacheReadTokens()), int64(body.GetCacheWriteTokens())
		call := harnessbench.RecordedCall{Id: read.EntryId.String(), Usage: sidecar.PickerUsage{ActiveMs: int64(body.GetDurationMillis()), Tokens: sidecar.PickerClasses{
			Fresh: int64(body.GetInputTokens()) - cached - written, Read: cached, Write: written, Output: int64(body.GetOutputTokens())}}}
		for _, output := range body.GetContext().GetOutputNodeIds() {
			nodeId, err := sidecar.IdFromBytes(output)
			if err != nil {
				return nil, err
			}
			node, held := view.Node(nodeId)
			entry := &sidecar.HarnessPiEntry{}
			if !held || json.Unmarshal(node.Body.GetItem(), entry) != nil {
				return nil, errors.New("the record does not hold what a call answered")
			}
			for _, made := range entry.Message().ToolCalls() {
				arguments := struct {
					Path string `json:"path"`
				}{}
				if err := json.Unmarshal(made.Arguments, &arguments); err != nil {
					return nil, err
				}
				took, ran := toolMs[made.Id]
				if !ran {
					return nil, fmt.Errorf("the record has no end of the tool call %s", made.Id)
				}
				call.ToolMs += took
				switch {
				case made.Name == "read":
					reads[arguments.Path] = append(reads[arguments.Path], call.Id)
				case made.Name == "write" && arguments.Path == userPickBenchAnswer:
					run.Kept = []string{call.Id}
					for _, source := range key.Sources {
						call.Depends = append(call.Depends, reads[source]...)
					}
				}
			}
		}
		run.Calls = append(run.Calls, call)
	}
	if len(run.Calls) != userPickBenchCalls {
		return nil, fmt.Errorf("the record has %d calls", len(run.Calls))
	}
	run.ElapsedMs = last - first
	return run, nil
}

// The published report's line of one cell: what the release projected of it beside what the bench measured.
func (self *userPickBench) compared(t testing.TB, publication *harnessbench.TagPublication, task sidecar.PickerTask, combination string) *sidecar.PickerComparison {
	t.Helper()
	report := &sidecar.PickerReport{}
	if err := json.Unmarshal(publication.Report, report); err != nil {
		t.Fatal(err)
	}
	for _, row := range report.Rows {
		if row.Current.Task == task && row.Current.Combination == combination {
			return &row
		}
	}
	t.Fatalf("the published report has no %s on %s", combination, task)
	return nil
}

// What the bench publishes, which holds no task's text, answer or checker.
func (self *userPickBench) publication(t testing.TB) *harnessbench.TagPublication {
	t.Helper()
	publication, err := self.tags.Publication(*self.release)
	if err != nil {
		t.Fatalf("publish the bench's results: %v", err)
	}
	public := string(publication.Results) + string(publication.Report)
	for _, private := range []string{"cellar", "attic", "boxes", "nothing else"} {
		if strings.Contains(public, private) {
			t.Errorf("what the bench publishes says %q of a private task", private)
		}
	}
	return publication
}

// Signs the results the bench published into the network's next policy, and has each device verify them.
func (self *userPickWorld) publishTags(t testing.TB, ctx context.Context, published []byte, devices ...*userPlanDevice) {
	t.Helper()
	results := &sidecar.PickerResults{}
	if err := json.Unmarshal(published, results); err != nil {
		t.Fatal(err)
	}
	policy := *self.policy.Policy
	policy.Version++
	policy.Tags = results
	publishUserPlanPolicy(t, self.directComputeWorld, &policy)
	for _, device := range devices {
		if err := device.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("%s verifies the bench's results: %v", device.Name, err)
		}
	}
}
