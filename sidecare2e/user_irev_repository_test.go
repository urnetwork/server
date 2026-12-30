//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IREV-1's machine and what its delivery reviewer was sent. The agent works
// in a real Git repository with a real test, through the bash its enclave
// profile gives it, in this test's own folder in place of the container an
// enclave boots.
package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	irevQwen  = "local-qwen-off"
	irevGrok  = "local-grok-off"
	irevGemma = "local-gemma-off"
	// What Dana asks of each device's agent, and what it answers.
	irevRepairTask    = "The row check fails. Fix it."
	irevRepairAnswer  = "settings.env now counts both rows."
	irevCorrectTask   = "The second April row is 22. Correct april.json."
	irevCorrectAnswer = "april.json has the corrected row and total."
	irevRosterTask    = "Write the July roster to roster.json. Have it ready in 20 minutes."
	irevRosterAnswer  = "roster.json holds the July roster."
	irevRotaTask      = "Write the August rota to rota.json. Have it ready in 20 minutes."
	irevRotaAnswer    = "rota.json holds the August rota."
	// What a check costs where every model runs on the device.
	irevFree = "Up to $0.00 a check. The run holds $0.00 at its start."
)

// A secret as the reviewer reads it: the rule that found it and a short tag,
// never any of the value.
var irevMarker = regexp.MustCompile(`\[REDACTED:[a-z0-9-]+:[0-9a-f]{8}\]`)

// The agents' container over one folder: its commands run with bash as this
// test's user.
type userReviewContainer struct {
	directory string
}

// Marks the folder as a repository's, which an enclave's own container is.
func (self *userReviewContainer) Plan() *sidecar.EnclaveContainerPlan { return nil }

// Starts one command in its own process group.
func (self *userReviewContainer) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	command.Dir, command.Stdin, command.Stdout, command.Stderr = self.directory, spec.Stdin, spec.Stdout, spec.Stderr
	command.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin"}, spec.Env...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return &userReviewProcess{command: command}, nil
}

// One started command.
type userReviewProcess struct {
	command *exec.Cmd
}

// Its pid here.
func (self *userReviewProcess) Pid() int { return self.command.Process.Pid }

// Its exit code, once its output is written in full.
func (self *userReviewProcess) Wait() (int, error) {
	err := self.command.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, err
	}
	return self.command.ProcessState.ExitCode(), nil
}

// Signals the command and what it started.
func (self *userReviewProcess) Signal(signal os.Signal) error {
	number, ok := signal.(syscall.Signal)
	if !ok {
		return errors.New("the container takes only a kernel signal")
	}
	return syscall.Kill(-self.Pid(), number)
}

// Asks the command to end.
func (self *userReviewProcess) Terminate() error { return self.Signal(syscall.SIGTERM) }

// Ends the command and what it started.
func (self *userReviewProcess) Kill() error { return self.Signal(syscall.SIGKILL) }

// Dana's build machine, whose agents run commands in the repository, and her
// laptop, whose agents use the local file tools and her preferences.
type userReviewRepository struct {
	world  *World
	model  *computetest.ScriptedModel
	folder string
	build  *userReviewTerminal
	laptop *userReviewTerminal
	// where the laptop's agents keep their files
	desk string
	// a synthetic API key, made for this run
	token string
	// text of the run that no reviewer may read, by what it is
	private map[string]string
}

// Enrolls both devices on one local engine that serves the worker, the
// mentor and the reviewer, each of another family.
func withUserReviewRepository(t *testing.T, directory string, run func(testing.TB, context.Context, *userReviewRepository)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		models := []*sidecar.InferManifestModel{}
		for _, family := range []string{"qwen", "grok", "gemma"} {
			model := computetest.ScriptedManifestModel(family)
			model.Family = family
			models = append(models, model)
		}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		settings := DefaultWorldSettings()
		settings.CaseClose = caseCloseRunning.Load()
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		self := &userReviewRepository{world: world, model: model, token: newUserReviewToken(t), private: map[string]string{}}
		capture := world.T3().Net().Capture()
		for _, name := range []string{"reasoning", "plan", "first question", "first advice", "second question", "second advice", "command", "failed test", "preference"} {
			self.private[name] = capture.CanaryText("IREV-1 " + name)
		}
		capture.Forbid("IREV-1 access token", []byte(self.token))
		if self.folder, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		network, err := world.AddNetwork(ctx, "dana-repair", 2, func(name string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
			if strings.HasSuffix(name, "-1") {
				if err := settings.Harness.SetContainerForTest(&userReviewContainer{directory: self.folder}); err != nil {
					t.Error(err)
				}
			}
		})
		if err != nil {
			t.Fatalf("enroll Dana's laptop and her build machine: %v", err)
		}
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vault)
		laptop, build := network.Owner().Sidecar(), network.Clients[1].Sidecar()
		if _, err := build.ConfigFollower().Client().WaitFor(ctx, network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		for _, core := range []*sidecar.Sidecar{laptop, build} {
			// a session's claim and journal are the device's own signed writes
			prepareUserBotFileRecord(ctx, t, core)
			if err := core.SetInferLocalEngine(model); err != nil {
				t.Fatal(err)
			}
		}
		harness, err := laptop.Harness()
		if err != nil {
			t.Fatal(err)
		}
		self.desk = t.TempDir()
		harness.SetHost(userBotFileWorkspace(self.desk))
		self.desk = harness.WorkspaceParentForTest()
		self.laptop = newUserReviewTerminal(t, ctx, directory, "laptop", laptop)
		self.build = newUserReviewTerminal(t, ctx, directory, "build", build)
		self.commit(t)
		run(t, ctx, self)
	})
}

// A synthetic API key in URnetwork's own form, new on every run, so no source
// file holds one. That form is masked with no ask. A code host's token goes to
// a model as written until Dana answers about it (§37.5, CO-75).
func newUserReviewToken(t testing.TB) string {
	t.Helper()
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	token := strings.Builder{}
	token.WriteString("urn" + "_")
	for range 36 {
		index, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			t.Fatal(err)
		}
		token.WriteByte(letters[index.Int64()])
	}
	return token.String()
}

// The repository as Dana left it: one commit, and a test that fails because
// the settings count one row where the sheet has two.
func (self *userReviewRepository) commit(t testing.TB) {
	t.Helper()
	for name, text := range map[string]string{
		"Makefile":     "test:\n\t@bash check.sh\n",
		"rows.txt":     "20\n22\n",
		"settings.env": "# The April sheet.\nROWS=1\nACCESS=" + self.token + "\n",
		"check.sh": `. ./settings.env
found=$(wc -l < rows.txt)
if ((found != ROWS)); then
	echo "not ok: settings.env counts $ROWS rows of $found, ` + self.private["failed test"] + `"
	exit 1
fi
echo "ok: $found rows"
`,
	} {
		if err := os.WriteFile(filepath.Join(self.folder, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command("/bin/bash", "-ec", "git init -q . && git add . && git commit -qm 'Count the April rows'")
	command.Dir = self.folder
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Dana Fixture", "GIT_AUTHOR_EMAIL=dana@repair.example",
		"GIT_COMMITTER_NAME=Dana Fixture", "GIT_COMMITTER_EMAIL=dana@repair.example")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("commit the fixture repository: %v\n%s", err, out)
	}
}

// One worker call to a tool.
func userReviewCall(t testing.TB, id, name string, args map[string]any) []*computetest.ScriptedToolCall {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: string(raw)}}
}

// What the worker understood, which it writes down on every new prompt
// before it may change anything (§33.6).
func userReviewPlan(t testing.TB, id, goal string) []*computetest.ScriptedToolCall {
	t.Helper()
	return userReviewCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": goal, "done": "The person has what she asked for.", "first_pass": []string{"work"},
		"deadline": "none was given", "steps": []map[string]string{{"id": "work", "title": "Do what was asked", "state": string(sidecar.AgentWorkDoing)}}})
}

// Starts an agent with only the tools the case needs, as its program would
// name them, and finds it by name in Dana's app.
func (self *userReviewRepository) open(t testing.TB, ctx context.Context, desk *userReviewTerminal, spec *sidecar.HarnessAgentSpec) sidecar.HarnessAgent {
	t.Helper()
	harness, err := desk.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := harness.NewAgent(ctx, spec)
	if err != nil {
		t.Fatalf("start %s: %v", spec.Name, err)
	}
	if shown, err := desk.view.NewAgent(fmt.Sprintf(`{"name":%q}`, spec.Name)); err != nil || shown != agent.Id().String() {
		t.Fatalf("the app did not open %s: %v", spec.Name, err)
	}
	return agent
}

// Scripts turns, each with a fixed usage so that no call can hide, prompts
// the agent from the app, and answers the turn it showed and the calls.
func (self *userReviewRepository) run(t testing.TB, ctx context.Context, desk *userReviewTerminal, agent sidecar.HarnessAgent, prompt string,
	turns []*computetest.ScriptedTurn) (*userReviewTurn, []*computetest.ScriptedCall) {
	t.Helper()
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
	}
	start := len(self.model.Calls())
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := desk.view.Prompt(agent.Id().String(), prompt); err != nil {
		t.Fatal(err)
	}
	turn := desk.turn(t, ctx, agent)
	calls := self.model.Calls()[start:]
	for i, call := range calls {
		if lost := i < len(turns) && turns[i].Cut != nil; lost != (call.Err != nil) || call.Request == nil || i < len(turns) && call.Name != turns[i].Match.Model {
			t.Fatalf("call %d of %s went to %s: %v", i+1, agent.Name(), call.Name, call.Err)
		}
	}
	if turn.reason != sidecar.HarnessStopEnded || len(calls) != len(turns) || self.model.Remaining() != 0 {
		t.Fatalf("%s ended %q %q after %d calls, want %d", agent.Name(), turn.reason, turn.message, len(calls), len(turns))
	}
	return turn, calls
}

// Dana's agent repairs the test on the build machine with two mentor
// consults on the way. Its reviewer reads the request, the change and what
// the test printed.
func (self *userReviewRepository) repair(t testing.TB, ctx context.Context, qualification *userReviewQualification) {
	t.Helper()
	const (
		name      = "repair"
		prompt    = irevRepairTask
		answer    = irevRepairAnswer
		criterion = "Does settings.env count both April rows?"
	)
	self.build.reviewer(t, ctx, name, irevGemma, "", "", irevFree, "n")
	if _, chosen := self.build.reviewers(t).Agents[name]; chosen {
		t.Fatal("a declined sheet changed the reviewer")
	}
	self.build.reviewer(t, ctx, name, irevGemma, "", "", irevFree, "y")
	agent := self.open(t, ctx, self.build, &sidecar.HarnessAgentSpec{Name: name, Model: irevQwen, Mentor: irevGrok, Profile: sidecar.HarnessProfileEnclave,
		Tools: []string{"bash", sidecar.AgentToolWorkPlan}})
	defer agent.Close()
	// What the reviewer said of her question before it is lost. The repair is reviewed on its own, with nothing of that.
	qualification.losesVerdict(t, self.model, userReviewSays(irevGemma, irevPass), 0, []*computetest.ScriptedTurn{userReviewSays(irevQwen, "It counts one April row.")}, func() *userReviewTurn {
		if err := self.build.view.Prompt(agent.Id().String(), "How many April rows does the check count?"); err != nil {
			t.Fatal(err)
		}
		return self.build.turn(t, ctx, agent)
	})
	worker := func(after string, calls []*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevQwen, ToolCallId: after}, Reasoning: []string{self.private["reasoning"]}, ToolCalls: calls}
	}
	mentor := func(advice string) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevGrok}, Text: []string{self.private[advice]}}
	}
	first := worker("", userReviewPlan(t, "plan", "Repair the check, "+self.private["plan"]))
	first.Match.UserText = prompt
	done := worker("after", nil)
	done.Text = []string{answer}
	verdict := fmt.Sprintf(`{"pass":true,"severity":"none","reasons":[],"criteria":[%q]}`, criterion)
	turn, calls := self.run(t, ctx, self.build, agent, prompt, []*computetest.ScriptedTurn{
		first,
		worker("plan", userReviewCall(t, "before", "bash", map[string]any{"command": "make test"})),
		worker("before", userReviewCall(t, "ask-first", "mentor_ask", map[string]any{"question": "Which file is wrong? " + self.private["first question"]})),
		mentor("first advice"),
		worker("ask-first", userReviewCall(t, "ask-second", "mentor_ask", map[string]any{"question": "How will you judge it? " + self.private["second question"]})),
		mentor("second advice"),
		worker("ask-second", userReviewCall(t, "fix", "bash", map[string]any{"command": "sed -i 's/^ROWS=1$/ROWS=2/' settings.env # " + self.private["command"]})),
		worker("fix", userReviewCall(t, "after", "bash", map[string]any{"command": "make test"})),
		done,
		{Match: &computetest.ScriptedMatch{Model: irevGemma}, Text: []string{verdict}},
	})

	// the run held everything the reviewer must not read
	last := calls[len(calls)-2].Request
	held, answered := strings.Builder{}, strings.Builder{}
	for _, message := range last.Messages {
		if message.ToolCallId != "" {
			fmt.Fprintf(&answered, "%s: %s\n", message.ToolCallId, message.Text())
		}
		raw, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		held.Write(raw)
	}
	for _, name := range []string{"plan", "first question", "first advice", "second question", "second advice", "command", "failed test"} {
		if !strings.Contains(held.String(), self.private[name]) {
			t.Fatalf("the run's own conversation lost its %s; its calls answered:\n%s", name, answered.String())
		}
	}
	if len(last.Tools) == 0 {
		t.Fatal("the worker had no tools")
	}

	review := self.reviewed(t, calls[len(calls)-1].Request)
	if review.Task.Request != prompt || review.Task.Goal != "" || review.Task.Schedule != "" || review.Result.Answer != answer {
		t.Fatalf("the reviewer's task or answer differs: %+v %q", review.Task, review.Result.Answer)
	}
	if files := review.Result.Files; len(files) != 1 || files[0].Name != "settings.env" ||
		irevMarker.ReplaceAllString(files[0].Content, "<marker>") != "# The April sheet.\nROWS=2\nACCESS=<marker>\n" {
		t.Fatalf("the reviewer's files are not the one changed file, whole, with its secret marked: %+v", files)
	}
	diff := irevMarker.ReplaceAllString(review.Evidence.Diff, "<marker>")
	if !strings.HasPrefix(diff, "diff --git a/settings.env b/settings.env\n") || strings.Count(diff, "diff --git ") != 1 ||
		!strings.HasSuffix(diff, " # The April sheet.\n-ROWS=1\n+ROWS=2\n ACCESS=<marker>\n") {
		t.Fatalf("the reviewer's diff is not the repair: %q", diff)
	}
	if checks := review.Evidence.Checks; len(checks) != 1 || checks[0].Command != "make test" || checks[0].Output != "ok: 2 rows\nexit code 0" || checks[0].Source != "" {
		t.Fatalf("the reviewer's evidence is not the test and what it printed: %+v", checks)
	}
	if len(review.Evidence.Previews) != 0 || review.Evidence.Build != "" || review.Evidence.Cut != "" {
		t.Fatalf("the reviewer read more than the change and its test: %+v", review.Evidence)
	}
	if turn.checks != 1 {
		t.Fatalf("the repair was reviewed %d times", turn.checks)
	}
	var own sidecar.HarnessReviewVerdict
	var model string
	if !turn.reviews[0].Decode("verdict", &own) || !turn.reviews[0].Decode("model", &model) || model != irevGemma || !own.Pass ||
		!slices.Equal(own.Criteria, []string{criterion}) {
		t.Fatalf("the card does not show the reviewer's own criteria: %s %+v", model, own)
	}
	if fixed, err := os.ReadFile(filepath.Join(self.folder, "settings.env")); err != nil || string(fixed) != "# The April sheet.\nROWS=2\nACCESS="+self.token+"\n" {
		t.Fatalf("the repair or its review changed the file otherwise: %v", err)
	}
}

// On the laptop the agent keeps a preference of Dana's and reads it again on
// her next request. The reviewer of that request reads the changed file and
// its diff, and not the preference.
func (self *userReviewRepository) remembers(t testing.TB, ctx context.Context) {
	t.Helper()
	const (
		name   = "totals"
		first  = "Keep every total in whole euros. Save the April sheet as april.json."
		next   = irevCorrectTask
		answer = irevCorrectAnswer
		before = "{\n  \"month\": \"April\",\n  \"rows\": [\n    20,\n    21\n  ],\n  \"unit\": \"euro\",\n  \"currency\": \"EUR\",\n  \"source\": \"fixture\",\n  \"note\": \"synthetic\",\n  \"total\": 41\n}\n"
	)
	after := strings.NewReplacer("21\n", "22\n", "41\n", "42\n").Replace(before)
	self.laptop.reviewer(t, ctx, name, irevGemma, "", "", irevFree, "y")
	agent := self.open(t, ctx, self.laptop, &sidecar.HarnessAgentSpec{Name: name, Model: irevQwen, Profile: sidecar.HarnessProfileLocal,
		Tools: []string{"read", "write", "edit", sidecar.HarnessToolMemoryNote, sidecar.AgentToolWorkPlan}})
	defer agent.Close()
	worker := func(after string, calls []*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevQwen, ToolCallId: after}, Reasoning: []string{self.private["reasoning"]}, ToolCalls: calls}
	}
	pass := func() *computetest.ScriptedTurn {
		return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevGemma}, Text: []string{irevPass}}
	}
	plan := worker("", userReviewPlan(t, "plan-first", "Save the April sheet, "+self.private["plan"]))
	plan.Match.UserText = first
	remember := worker("plan-first", userReviewCall(t, "remember", sidecar.HarnessToolMemoryNote, map[string]any{"text": "Keep every total in whole euros",
		"why": "The ledger is " + self.private["preference"], "how": "Round before saving", "source": "latest"}))
	saved := worker("save", nil)
	saved.Text = []string{"The April sheet is saved."}
	self.run(t, ctx, self.laptop, agent, first, []*computetest.ScriptedTurn{
		plan, remember, worker("remember", userReviewCall(t, "save", "write", map[string]any{"path": "april.json", "content": before})), saved, pass(),
	})

	plan = worker("", userReviewPlan(t, "plan-next", "Correct the April sheet, "+self.private["plan"]))
	plan.Match.UserText = next
	done := worker("correct", nil)
	done.Text = []string{answer}
	turn, calls := self.run(t, ctx, self.laptop, agent, next, []*computetest.ScriptedTurn{
		plan,
		worker("plan-next", userReviewCall(t, "look", "read", map[string]any{"path": "april.json"})),
		worker("look", userReviewCall(t, "correct", "edit", map[string]any{"path": "april.json", "edits": []map[string]string{
			{"oldText": "21\n", "newText": "22\n"}, {"oldText": "41\n", "newText": "42\n"}}})),
		done, pass(),
	})
	recalled := false
	for _, message := range calls[0].Request.Messages {
		recalled = recalled || strings.Contains(message.Text(), self.private["preference"]) && strings.Contains(message.Text(), "the person's preferences")
	}
	if !recalled {
		t.Fatal("the agent did not read Dana's preference on her next request")
	}
	review := self.reviewed(t, calls[len(calls)-1].Request)
	if review.Task.Request != next || review.Result.Answer != answer {
		t.Fatalf("the reviewer's task or answer differs: %q %q", review.Task.Request, review.Result.Answer)
	}
	if files := review.Result.Files; len(files) != 1 || files[0].Name != "april.json" || files[0].Content != after {
		t.Fatalf("the reviewer did not read the changed file whole: %+v", files)
	}
	diff := review.Evidence.Diff
	for _, part := range []string{"--- a/april.json\n+++ b/april.json\n", "-    21\n+    22\n", "-  \"total\": 41\n+  \"total\": 42\n"} {
		if !strings.Contains(diff, part) {
			t.Fatalf("the reviewer's diff lacks %q: %q", part, diff)
		}
	}
	if checks := review.Evidence.Checks; strings.Count(diff, "+++ ") != 1 || len(checks) != 1 || checks[0].Command != "" || !strings.Contains(checks[0].Output, "files parse") ||
		review.Evidence.Cut != "" || turn.checks != 1 {
		t.Fatalf("the reviewer's evidence differs: %+v", review.Evidence)
	}
}

// The laptop's agent has its roster reviewed and time left, so it takes up what
// Dana agreed for later. The first later item changes the reviewed file and is
// kept once the reviewer has passed the file again. The second would change it
// too, and the prompt's checks are spent, so Dana keeps the reviewed file and
// the change waits on its own branch (§49.6).
func (self *userReviewRepository) revises(t testing.TB, ctx context.Context, qualification *userReviewQualification) {
	t.Helper()
	const (
		name    = "roster"
		sort    = "Sort it by name"
		trim    = "Drop the backup"
		written = "{\n  \"july\": [\"Omar\", \"Ana\"],\n  \"backup\": \"Lee\"\n}\n"
		sorted  = "{\n  \"july\": [\"Ana\", \"Omar\"],\n  \"backup\": \"Lee\"\n}\n"
		trimmed = "{\n  \"july\": [\"Ana\", \"Omar\"]\n}\n"
	)
	self.laptop.reviewer(t, ctx, name, irevGemma, "", "", irevFree, "y")
	agent := self.open(t, ctx, self.laptop, &sidecar.HarnessAgentSpec{Name: name, Model: irevQwen, Profile: sidecar.HarnessProfileLocal,
		Tools: []string{"read", "write", sidecar.AgentToolWorkPlan}})
	defer agent.Close()
	plan := func(id string, state sidecar.AgentWorkState) []*computetest.ScriptedToolCall {
		later := func(id, title string) map[string]any {
			return map[string]any{"id": id, "title": title, "state": string(sidecar.AgentWorkTodo), "pass": "later", "estimate": 1, "makes": []string{"roster.json"}}
		}
		return userReviewCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": "Write the July roster, " + self.private["plan"],
			"done": "roster.json parses.", "first_pass": []string{"write"}, "estimate": 2, "deadline": "20 minutes",
			"later": []map[string]any{{"text": sort, "kind": "do", "why": "A name is found faster"}, {"text": trim, "kind": "do", "why": "Nobody asked for one"}},
			"steps": []map[string]any{
				{"id": "write", "title": "Write the roster", "state": string(state), "makes": []string{"roster.json"}, "estimate": 2},
				later("sort", sort), later("trim", trim),
			}})
	}
	write := func(id, content string) []*computetest.ScriptedToolCall {
		return userReviewCall(t, id, "write", map[string]any{"path": "roster.json", "content": content})
	}
	// Under chaos what the reviewer said of the first later item is lost. It counts for one of the prompt's two checks, so
	// the delivery that passed stands, and both items wait on branches of their own.
	checks, kept, again := 2, sorted, irevJudges(irevPass)
	stages := []string{"kept", "tried, not kept"}
	details := []string{"", "No check was left to review it."}
	unheard := qualification.falls()
	if unheard {
		checks, kept, again.Cut = 1, written, &computetest.ScriptedCut{AfterDeltas: 1}
		stages[0], details[0] = "tried, not kept", "The reviewer gave no verdict on it."
	}
	turn, calls := self.run(t, ctx, self.laptop, agent, irevRosterTask, []*computetest.ScriptedTurn{
		self.asked(irevRosterTask, plan("roster-plan", sidecar.AgentWorkDoing)),
		self.works("roster-plan", write("roster-write", written)),
		self.works("roster-write", plan("roster-written", sidecar.AgentWorkDone)),
		self.says("roster-written", irevRosterAnswer), irevJudges(irevPass),
		self.asked(sort, write("roster-sort", sorted)), self.says("roster-sort", "The names are in order."), again,
		self.asked(trim, write("roster-trim", trimmed)), self.says("roster-trim", "The backup is gone."),
	})
	if turn.checks != checks {
		t.Fatalf("the roster and what changed it later were reviewed %d times, want %d", turn.checks, checks)
	}
	for i, content := range map[int]string{4: written, 7: sorted} {
		review := self.reviewed(t, calls[i].Request)
		if files := review.Result.Files; review.Task.Request != irevRosterTask || len(files) != 1 || files[0].Name != "roster.json" || files[0].Content != content {
			t.Fatalf("review %d was of %q with %+v", i, review.Task.Request, files)
		}
	}
	raw, err := self.laptop.view.RunCard(agent.Id().String())
	card := userReviewJson[sidecar.HarnessRunCard](t, raw, err)
	results := card.Results
	if len(results) != 3 || results[0].Stage != "delivered" {
		t.Fatalf("the roster's card shows %+v", results)
	}
	for i, result := range results[1:] {
		if result.Stage != stages[i] || details[i] != "" && (result.Detail != details[i] || !strings.Contains(result.Branch, "/tried/")) {
			t.Fatalf("the roster's card shows its later item %d as %+v, want %s: %s", i+1, result, stages[i], details[i])
		}
	}
	files, err := filepath.Glob(filepath.Join(self.desk, "*", "roster.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the roster is in %d of the laptop's workspaces, %v", len(files), err)
	}
	if roster, err := os.ReadFile(files[0]); err != nil || string(roster) != kept {
		t.Fatalf("Dana's roster reads %q, %v", roster, err)
	}
	if unheard {
		qualification.faults++
	}
}

// The worker's next turn after the result of a call. What a run with a time
// reads of its clock comes after the prompt and each result.
func (self *userReviewRepository) works(after string, calls []*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevQwen, AfterToolCallId: after}, Reasoning: []string{self.private["reasoning"]}, ToolCalls: calls}
}

// The worker's first turn after a message that holds text.
func (self *userReviewRepository) asked(text string, calls []*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	turn := self.works("", calls)
	turn.Match.AfterUserText = text
	return turn
}

// The worker's answer after the result of a call.
func (self *userReviewRepository) says(after, text string) *computetest.ScriptedTurn {
	turn := self.works(after, nil)
	turn.Text = []string{text}
	return turn
}

// The reviewer's next verdict.
func irevJudges(verdict string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: irevGemma}, Text: []string{verdict}}
}

// The laptop's agent has its rota reviewed and ends, while a helper sorts it as
// Dana agreed for later. The helper's own reviewer passes what the helper was
// told to do. Its end wakes the agent, and the agent's reviewer reads the sorted
// rota before it is kept, against what Dana asked. It fails, so Dana keeps the
// rota that passed and the change waits on its own branch. The agent's word on
// it is reviewed as any answer (§49.6).
func (self *userReviewRepository) helped(t testing.TB, ctx context.Context) {
	t.Helper()
	const (
		name    = "rota"
		sort    = "Sort the rota by name"
		order   = "Put the names of rota.json in order."
		written = "{\n  \"august\": [\"Omar\", \"Ana\"]\n}\n"
		sorted  = "{\n  \"august\": [\"Ana\"]\n}\n"
		noted   = "The rota stays as it was reviewed."
	)
	self.laptop.reviewer(t, ctx, name, irevGemma, "", "", irevFree, "y")
	tools := []string{"read", "write", sidecar.AgentToolWorkPlan}
	agent := self.open(t, ctx, self.laptop, &sidecar.HarnessAgentSpec{Name: name, Model: irevQwen, Profile: sidecar.HarnessProfileLocal,
		Tools: append([]string{sidecar.HarnessToolAgentLaunch}, tools...)})
	defer agent.Close()
	plan := func(id string, state sidecar.AgentWorkState) []*computetest.ScriptedToolCall {
		return userReviewCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": "Write the August rota, " + self.private["plan"],
			"done": "rota.json parses.", "first_pass": []string{"write"}, "estimate": 2, "deadline": "20 minutes",
			"later": []map[string]any{{"text": sort, "kind": "do", "why": "A name is found faster"}},
			"steps": []map[string]any{
				{"id": "write", "title": "Write the rota", "state": string(state), "makes": []string{"rota.json"}, "estimate": 2},
				{"id": "sort", "title": sort, "state": string(sidecar.AgentWorkTodo), "pass": "later", "estimate": 1, "makes": []string{"rota.json"},
					"agent": map[string]any{"model": irevQwen, "instructions": order, "tools": tools}},
			}})
	}
	own := func(id string, state sidecar.AgentWorkState) []*computetest.ScriptedToolCall {
		return userReviewCall(t, id, sidecar.AgentToolWorkPlan, map[string]any{"goal": sort, "done": "rota.json is in order.", "first_pass": []string{"order"},
			"estimate": 1, "deadline": "with the run", "steps": []map[string]any{
				{"id": "order", "title": sort, "state": string(state), "makes": []string{"rota.json"}, "estimate": 1}}})
	}
	write := func(id, content string) []*computetest.ScriptedToolCall {
		return userReviewCall(t, id, "write", map[string]any{"path": "rota.json", "content": content})
	}
	told := self.asked("The names are in order.", nil)
	told.Text = []string{noted}
	turns := []*computetest.ScriptedTurn{
		self.asked(irevRotaTask, plan("rota-plan", sidecar.AgentWorkDoing)),
		self.works("rota-plan", write("rota-write", written)),
		self.works("rota-write", plan("rota-written", sidecar.AgentWorkDone)),
		self.says("rota-written", irevRotaAnswer), irevJudges(irevPass),
		self.asked(order, own("sort-plan", sidecar.AgentWorkDoing)),
		self.works("sort-plan", write("sort-write", sorted)),
		self.works("sort-write", own("sort-written", sidecar.AgentWorkDone)),
		self.says("sort-written", "The names are in order."), irevJudges(irevPass), irevJudges(irevFail),
		told, irevJudges(irevPass),
	}
	for _, turn := range turns {
		turn.Usage = &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}
	}
	start := len(self.model.Calls())
	defer func() {
		if !t.Failed() {
			return
		}
		for i, call := range self.model.Calls()[start:] {
			last := ""
			if call.Request != nil && len(call.Request.Messages) != 0 {
				last = call.Request.Messages[len(call.Request.Messages)-1].Text()
			}
			t.Logf("call %d of the rota's went to %s at turn %d, %v: %.600s", i+1, call.Name, call.Turn, call.Err, last)
		}
	}()
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
	if err := self.laptop.view.Prompt(agent.Id().String(), irevRotaTask); err != nil {
		t.Fatal(err)
	}
	for i, checks := range []int{1, 2} {
		if turn := self.laptop.turn(t, ctx, agent); turn.reason != sidecar.HarnessStopEnded || turn.checks != checks {
			t.Fatalf("run %d of the rota ended %q %q after %d reviews", i+1, turn.reason, turn.message, turn.checks)
		}
	}
	reviews := []*userReviewRequest{}
	for _, call := range self.model.Calls()[start:] {
		if call.Err != nil {
			t.Fatalf("a call of the rota's went to %s: %v", call.Name, call.Err)
		}
		if call.Name == irevGemma {
			reviews = append(reviews, self.reviewed(t, call.Request))
		}
	}
	if len(reviews) != 4 || self.model.Remaining() != 0 {
		t.Fatalf("the rota was reviewed %d times, with %d turns left", len(reviews), self.model.Remaining())
	}
	if task := reviews[1].Task.Request; !strings.Contains(task, order) || strings.Contains(task, irevRotaTask) {
		t.Fatalf("the helper's own work was reviewed for %q", task)
	}
	for i, content := range map[int]string{0: written, 2: sorted} {
		if files := reviews[i].Result.Files; reviews[i].Task.Request != irevRotaTask || len(files) != 1 || files[0].Name != "rota.json" || files[0].Content != content {
			t.Fatalf("review %d was of %q with %+v", i, reviews[i].Task.Request, files)
		}
	}
	if last := reviews[3].Result; last.Answer != noted || len(last.Files) != 0 {
		t.Fatalf("the woken agent's answer was reviewed as %+v", last)
	}
	raw, err := self.laptop.view.RunCard(agent.Id().String())
	card := userReviewJson[sidecar.HarnessRunCard](t, raw, err)
	if results := card.Results; len(results) != 2 || results[0].Stage != "delivered" || results[1].Stage != "tried, not kept" ||
		results[1].Detail != "Didn't pass review." || !strings.Contains(results[1].Branch, "/tried/") {
		t.Fatalf("the rota's card shows %+v", results)
	}
	files, err := filepath.Glob(filepath.Join(self.desk, "*", "rota.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the rota is in %d of the laptop's workspaces, %v", len(files), err)
	}
	if kept, err := os.ReadFile(files[0]); err != nil || string(kept) != written {
		t.Fatalf("Dana's rota reads %q, %v", kept, err)
	}
}

// The one message a delivery's reviewer reads, with every field the design
// gives it (§49.5).
type userReviewRequest struct {
	Task struct {
		Request  string
		Goal     string
		Schedule string
	}
	Result struct {
		Answer string
		Files  []struct {
			Name    string
			Content string
		}
	}
	Evidence struct {
		Previews []string
		Diff     string
		Build    string
		Checks   []struct {
			Command string
			Source  string
			Output  string
		}
		Cut string
	}
}

// Reads a reviewer's call. It has no tool and no conversation, and a field
// the design does not name fails here.
func readUserReviewRequest(t testing.TB, request *sidecar.InferRequest) *userReviewRequest {
	t.Helper()
	if request == nil || len(request.Tools) != 0 || request.ToolChoice != "none" || len(request.Messages) != 2 ||
		request.Messages[0].Role != sidecar.InferRoleSystem || request.Messages[1].Role != sidecar.InferRoleUser {
		t.Fatal("the reviewer was given a tool or a conversation")
	}
	review := &userReviewRequest{}
	decoder := json.NewDecoder(strings.NewReader(request.Messages[1].Text()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(review); err != nil || decoder.More() {
		t.Fatalf("the reviewer was sent a field the design does not name: %v", err)
	}
	return review
}

// Reads a reviewer's call that holds nothing private of the run's.
func (self *userReviewRepository) reviewed(t testing.TB, request *sidecar.InferRequest) *userReviewRequest {
	t.Helper()
	review := readUserReviewRequest(t, request)
	for _, message := range request.Messages {
		text := message.Text()
		for name, canary := range self.private {
			if strings.Contains(text, canary) {
				t.Fatalf("the reviewer read the run's %s", name)
			}
		}
		if strings.Contains(text, self.token) {
			t.Fatal("the reviewer read the secret")
		}
		if strings.Contains(text, "mentor") || strings.Contains(text, sidecar.AgentToolWorkPlan) {
			t.Fatal("the reviewer read how the run worked")
		}
	}
	return review
}

// The case's last step. Each device showed its own run, and nothing either run
// said, and no secret of the repository's, is readable in what the services hold.
func (self *userReviewRepository) finish(ctx context.Context, t testing.TB, closing *caseClose) {
	t.Helper()
	sayUserReview("build machine", irevRuns, self.build.shown(), irevRepairTask, irevRepairAnswer, irevGemma)
	sayUserReview(irevLaptop, irevRuns, self.laptop.shown(), irevCorrectTask, irevCorrectAnswer, irevRosterTask, irevRosterAnswer, irevRotaTask, irevRotaAnswer, irevGemma)
	for kind, texts := range map[string][]string{"IREV-1 prompt": {irevRepairTask, irevCorrectTask, irevRosterTask, irevRotaTask}, "IREV-1 answer": {irevRepairAnswer, irevCorrectAnswer, irevRosterAnswer, irevRotaAnswer}} {
		for _, text := range texts {
			closing.Plant(closing.currentCapture(), kind, text)
		}
	}
	closing.finish(ctx, t)
}
