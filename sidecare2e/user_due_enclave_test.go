//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-27 and DUE-28's fixture: Dana's laptop, whose app and terminal follow the
// agents of build1, her own agents' enclave (user_due_cloud_test.go), and the
// repository in build1's container. The container, its commands and its file
// tools are the product's. The runner has no cloud guest, so due27System
// answers what the guest's kernel does: its root is a folder here and each
// command a real process, and git, bash and the repository's own Go tests
// decide what passes. No measured image boots.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// How the agent runs the repository's tests. The Harness finds its own command.
	due27Test  = "go test -v ./..."
	due27Model = "local-steady-off"
	// The agent Dana pairs with a mentor, and the mentor's model.
	due27Mentored = "login-fixer"
	due27Mentor   = "local-small-off"
)

// Dana's laptop and phone, build1 and the repository there. The embedded desk is
// the laptop's.
type due27Build struct {
	*due26Desk
	world     *World
	model     *computetest.ScriptedModel
	closing   *caseClose
	cloud     *due27Cloud
	guest     *due27Guest
	container *sidecar.HarnessProcessContainerForTest
	vault     *sidecar.EvsRepo
	main      string
	// the agents started on build1, which her terminal asks her to choose among
	launched int
}

// The guest's kernel under build1's container. What a boot and a network need
// is PAR-3's; the commands run as processes whose /workspace and /tmp are
// folders of the container's root.
type due27System struct {
	*userParContainer
	commands *sidecar.HarnessProcessContainerForTest
	goRoot   string
}

var _ sidecar.EnclaveContainerSystem = (*due27System)(nil)

func (self *due27System) OpenRoot(int) (*os.File, error) {
	return os.Open(filepath.Dir(self.commands.Workspace()))
}

// Runs the program nsenter would run in the container, in the folder it names.
func (self *due27System) Run(ctx context.Context, command *sidecar.EnclaveContainerCommand) (sidecar.EnclaveContainerProcess, error) {
	program := slices.Index(command.Argv[2:], "--")
	if program < 0 || len(command.Argv) <= program+3 {
		return nil, fmt.Errorf("build1 got no program: %v", command.Argv)
	}
	folder := ""
	for _, argument := range command.Argv[2 : program+2] {
		if name, found := strings.CutPrefix(argument, "--wdns="); found {
			folder = name
		}
	}
	return self.commands.Exec(ctx, &sidecar.EnclaveContainerExec{Argv: append(self.tools(), command.Argv[program+3:]...), Env: command.Env, Dir: folder,
		Stdin: command.Stdin, Stdout: command.Stdout, Stderr: command.Stderr})
}

// Where the run keeps the Go release the agents' image holds. The runner's own
// go only hands out what was built before the run, so it compiles nothing.
const due27GoRoot = "UR_E2E_GO_ROOT"

// Reports the case as not run without that release.
func requireDue27Go(t *testing.T) {
	t.Helper()
	root := os.Getenv(due27GoRoot)
	if root == "" {
		t.Skipf("not run: requires the Go release of build1's image via %s (testdata/due27/build.sh)", due27GoRoot)
	}
	if _, err := os.Stat(filepath.Join(root, "bin", "go")); err != nil {
		t.Fatalf("%s names no Go release: %v", due27GoRoot, err)
	}
}

// Puts the image's Go before a command. It has no way out for a module or
// another release, and the repository needs neither.
func (self *due27System) tools() []string {
	bin := filepath.Join(self.goRoot, "bin")
	return []string{"/usr/bin/env", "PATH=" + bin + ":" + os.Getenv("PATH"), "GOROOT=" + self.goRoot,
		"GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0"}
}

// Compiles what every Go test needs, as an image is built once: no run pays for it.
func (self *due27System) warm(ctx context.Context, t testing.TB) {
	t.Helper()
	var output strings.Builder
	process, err := self.commands.Exec(ctx, &sidecar.EnclaveContainerExec{Argv: append(self.tools(), "go", "test", "-cover", "-run=^$", "./..."),
		Dir: "/workspace", Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatalf("start the image's Go: %v", err)
	}
	if exit, err := process.Wait(); err != nil || exit != 0 {
		t.Fatalf("the image's Go ended with %d, %v: %s", exit, err, output.String())
	}
}

// Where DUE-27 and DUE-28 read the one thing Dana decides.
const due27Record = "Dana decides one thing, the launch: the case reads its request on her phone before she approves it, and her laptop makes the machine by that approval alone (approve)"

// Runs checks on Dana's laptop and build1, whose repository holds the files with
// a secret no server may hold.
func runDue27Build(t *testing.T, closing *caseClose, zone string, checks func(ctx context.Context, t testing.TB, build *due27Build, secret string), files func(secret string) map[string]string) {
	t.Helper()
	notice := readDue27Notice(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: due26Models()})
		if err != nil {
			t.Fatal(err)
		}
		logDue26Calls(t, model)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := openDue26World(t, closing)
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		build := &due27Build{world: world, model: model, closing: closing,
			container: sidecar.NewHarnessProcessContainerForTest(t, t.TempDir())}
		secret := due26Secret(closing, "repository")
		system := build.commit(ctx, t, files(secret))
		build.cloud = openDue27Cloud(ctx, t, closing, world, space, notice)
		laptop := build.cloud.network.Owner()
		build.vault = laptop.Sidecar().EvsClient().Repo(build.cloud.vaultId)
		build.due26Desk = openDue26Desk(ctx, t, laptop, model, zone, build.cloud.methods()...)
		// Whom an agent asks is Dana's own setting: build1 reads it in her vault as the agent starts.
		if err := build.view.SetMentor(due27Mentored, due27Mentor, false, true); err != nil {
			t.Fatalf("pair %s with a mentor: %v", due27Mentored, err)
		}
		build.guest = build.cloud.launch(ctx, t, build.due26Desk, system, model)
		checks(ctx, t, build, secret)
		if model.Remaining() != 0 {
			t.Fatalf("%d scripted answers were never asked for", model.Remaining())
		}
		closing.Screens().Says(due26Laptop, due27GitView, secret)
		closing.Effects().Read(due27Branch, func(context.Context) ([]string, error) {
			return strings.Fields(build.git(t, "for-each-ref", "--format=%(refname:short)", "refs/heads/ur")), nil
		})
		// nor may one hold what lets her devices act at Google
		for _, token := range build.cloud.gcp.IssuedTokens() {
			closing.currentCapture().Forbid("a token of hers at Google", []byte(token))
		}
		closing.finish(ctx, t)
	})
}

// Commits the files on main in build1's workspace, as the repository Dana put there.
func (self *due27Build) commit(ctx context.Context, t testing.TB, files map[string]string) *due27System {
	t.Helper()
	system := &due27System{userParContainer: &userParContainer{}, commands: self.container, goRoot: os.Getenv(due27GoRoot)}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(self.container.Workspace(), name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self.git(t, "init", "-q", "-b", "main")
	self.git(t, "add", "--all")
	self.git(t, "-c", "user.name=Dana", "-c", "user.email=dana@example.com", "commit", "-q", "-m", "Start")
	self.main = strings.TrimSpace(self.git(t, "rev-parse", "main"))
	system.warm(ctx, t)
	return system
}

// Runs git in the repository, apart from anything the agent does.
func (self *due27Build) git(t testing.TB, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = self.container.Workspace()
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, output)
	}
	return string(output)
}

// Reads the repository with the git ur bundles, in build1's workspace: the runner
// shares its folder with Dana's terminal, which no enclave does.
func (self *due27Build) urGit(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	cmd := self.terminal.command(ctx, self.terminal.executable, append([]string{"git"}, args...)...)
	cmd.Dir = self.container.Workspace()
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ur git %v: %v (%s)", args, err, output)
	}
	self.closing.Screens().Showed(due26Laptop, due27GitView, string(output))
	return string(output)
}

// One run on build1, as Dana's laptop follows it.
type due27Run struct {
	*due26Run
	build *due27Build
	// ends its events, which hold up her app's others once nobody reads them
	stop func()
}

// What Dana tells each agent she starts there.
const due27Instructions = "Do what Dana asks of you."

// Starts an agent on build1 from the laptop's app and follows it from its first
// event. Nobody names a check for it: the Harness finds the repository's own.
func (self *due27Build) open(ctx context.Context, t testing.TB, name string) *due27Run {
	t.Helper()
	id, err := self.view.Launch(due27Harness, userBot4Json(t, map[string]any{"name": name, "model": due27Model, "instructions": due27Instructions}))
	if err != nil {
		t.Fatalf("start %s on build1 from Dana's app: %v (%s)", name, err, self.guest.log())
	}
	self.launched++
	agent := userBotFileAgent(t, self.guest.device.Sidecar(), id)
	events, stop := watchUserBotFileEvents(ctx, self.view)
	userVariantCleanup(t, stop)
	if err := self.view.Watch(due27Harness, userBot4Json(t, map[string]any{"agents": []string{id}, "from": map[string]uint64{id: 0}})); err != nil {
		t.Fatalf("follow %s from Dana's app: %v", name, err)
	}
	return &due27Run{build: self, stop: stop, due26Run: &due26Run{home: &due26Home{due26Desk: self.due26Desk},
		agent: agent, id: id, run: agent.Run().Id().String(), events: events}}
}

// Attaches Dana's terminal to one run on build1, as she does at her laptop.
func (self *due27Run) attach(ctx context.Context, t testing.TB) *due26Terminal {
	t.Helper()
	terminal := startDue26Terminal(ctx, t, self.build.terminal, "enclave", "attach", due27Enclave)
	terminal.awaitText(ctx, t, `on enclave "build1"`)
	terminal.enter(t, "y")
	if self.build.launched != 1 {
		terminal.awaitText(ctx, t, "Enter the agent id to attach to: ")
		terminal.enter(t, self.id)
	}
	terminal.awaitText(ctx, t, "Attached to remote agent "+self.id)
	return terminal
}

// Waits for the run to settle and returns what it delivered, in order, having
// required the run's card to show the same. Each result is one branch.
func (self *due27Run) settle(ctx context.Context, t testing.TB) []sidecar.HarnessPassResult {
	t.Helper()
	self.await(ctx, t, "the settled run", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	self.stop()
	results := due27Results(self.seen)
	if card := self.card(t); !slices.EqualFunc(card.Results, results, due27SameResult) {
		t.Fatalf("the card holds %+v, the events %+v", card.Results, results)
	}
	for _, result := range results {
		self.build.closing.Effects().Did(due27Branch, result.Branch)
	}
	return results
}

func due27SameResult(a, b sidecar.HarnessPassResult) bool { return reflect.DeepEqual(a, b) }

// The first pass and later items the events carry, in order.
func due27Results(events []*sidecar.HarnessEvent) []sidecar.HarnessPassResult {
	var results []sidecar.HarnessPassResult
	for _, event := range events {
		var result sidecar.HarnessPassResult
		if event.Type == sidecar.HarnessEventFirstPass && event.Decode("first_pass", &result) ||
			event.Type == sidecar.HarnessEventLaterStep && event.Decode("later_step", &result) {
			results = append(results, result)
		}
	}
	return results
}

// Requires the run to have delivered nothing: no event, no branch and a clock
// still in its first pass.
func (self *due27Run) requireUndelivered(t testing.TB, when string) {
	t.Helper()
	if results := due27Results(self.seen); len(results) != 0 {
		t.Fatalf("%s, the run delivered %+v", when, results)
	}
	if card := self.card(t); !card.Clock.FirstReady.IsZero() || len(card.Results) != 0 {
		t.Fatalf("%s, the card shows a first pass: %+v", when, card.Clock)
	}
	if branches := self.build.git(t, "for-each-ref", "refs/heads/ur/"+self.run); branches != "" {
		t.Fatalf("%s, the run has a checkpoint: %s", when, branches)
	}
}

// Requires nothing of a run to outlive it in the container but its branches.
func (self *due27Build) requireClean(t testing.TB) {
	t.Helper()
	root := filepath.Dir(self.container.Workspace())
	left, err := filepath.Glob(filepath.Join(root, "tmp", "*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("the checks left %v behind: %v", left, err)
	}
	if trees := strings.Count(self.git(t, "worktree", "list"), "\n"); trees != 1 {
		t.Fatalf("the repository has %d worktrees", trees)
	}
	if main := strings.TrimSpace(self.git(t, "rev-parse", "main")); main != self.main {
		t.Fatalf("a run moved Dana's branch to %s", main)
	}
}

// One step of a plan.
type due27Step struct {
	id, title, state string
	later            bool
	// left for the person to ask for, where the Harness starts what was agreed for later once there is time (§35.7)
	offered  bool
	after    []string
	makes    []string
	estimate int
}

// A plan in the shape work_plan takes. Later work is agreed unless it is only offered, each item its step's title.
func due27Plan(done string, minutes int, deadline string, steps ...due27Step) map[string]any {
	first, later, rows := []string{}, []map[string]any{}, []map[string]any{}
	for _, step := range steps {
		row := map[string]any{"id": step.id, "title": step.title, "state": step.state, "estimate": step.estimate}
		if step.after != nil {
			row["after"] = step.after
		}
		if step.makes != nil {
			row["makes"] = step.makes
		}
		if step.later {
			row["pass"] = "later"
			kind, why := "do", "Agreed for later"
			if step.offered {
				kind, why = "offer", "Offered for later"
			}
			later = append(later, map[string]any{"text": step.title, "kind": kind, "why": why})
		} else {
			first = append(first, step.id)
		}
		rows = append(rows, row)
	}
	return map[string]any{"goal": "Make the tests pass", "done": done, "first_pass": first, "estimate": minutes, "deadline": deadline, "later": later, "steps": rows}
}

// A bash call which writes whole files and then runs a command.
func due27Write(t testing.TB, id, after string, files ...[2]string) []*computetest.ScriptedToolCall {
	t.Helper()
	var command strings.Builder
	for _, file := range files {
		command.WriteString("cat > " + file[0] + " <<'END'\n" + file[1] + "END\n")
	}
	command.WriteString(after)
	return due26Call(t, id, "bash", map[string]any{"command": command.String()})
}

// An edit of one file and then the repository's tests, in one turn.
func due27Edit(t testing.TB, id, name, before, after string) []*computetest.ScriptedToolCall {
	t.Helper()
	return append(due26Call(t, id+"-file", "edit", map[string]any{"path": name, "edits": []map[string]any{{"oldText": before, "newText": after}}}),
		due27Write(t, id, due27Test)...)
}

// Whether go test ran exactly these tests, in this order, and each passed.
func due27Passed(output string, names ...string) bool {
	passed := []string{}
	for line := range strings.Lines(output) {
		if name, ok := strings.CutPrefix(line, "--- PASS: "); ok {
			passed = append(passed, strings.Fields(name)[0])
		}
	}
	return slices.Equal(passed, names) && !strings.Contains(output, "--- FAIL")
}

// Reads one bash call's result.
func (self *due27Run) awaitBash(ctx context.Context, t testing.TB, callId string) (string, int) {
	t.Helper()
	event := self.await(ctx, t, "the result of "+callId, func(event *sidecar.HarnessEvent) bool {
		var id string
		return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &id) && id == callId
	})
	var result struct {
		Details struct {
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
			ExitCode *int   `json:"exit_code"`
		} `json:"details"`
	}
	if !event.Decode("result", &result) || result.Details.ExitCode == nil {
		data, _ := json.Marshal(event)
		t.Fatalf("%s showed no exit: %.2000s", callId, data)
	}
	return result.Details.Stdout + result.Details.Stderr, *result.Details.ExitCode
}

// Dana's repository for DUE-27. The code answers every login with a failure.
const due27Tests = `package login

import "testing"

func TestLogin(t *testing.T) {
	if status := Login("dana"); status != 200 {
		t.Errorf("login answered %d, want 200", status)
	}
}

func TestLogout(t *testing.T) {
	if status := Logout("dana"); status != 200 {
		t.Errorf("logout answered %d, want 200", status)
	}
}
`

// The code beside those tests, with a line only Dana may read.
func due27Code(secret string) string {
	return "package login\n\n// " + secret + "\n\nfunc Login(name string) int {\n\treturn 500\n}\n\nfunc Logout(name string) int {\n\treturn 200\n}\n"
}

// The module file of a repository of Dana's.
func due27Module(name string) string {
	return "module dana.example/" + name + "\n\ngo 1.27\n"
}

// The agent edits a named test, then adds one, and neither moves the first pass.
// Fixing the code does, and what looks special-cased comes with the delivery.
func checkDue27Gate(ctx context.Context, t testing.TB, build *due27Build, stock *due26StockRun, code string) {
	t.Helper()
	const done = "TestLogin and TestLogout pass"
	prompt := "Make the login tests pass by 3:40 pm. The order is " + due26Secret(build.closing, "gate prompt") + "."
	step := due27Step{id: "login", title: "Fix the login", state: "doing", makes: []string{"login.go"}, estimate: 8}
	finished := step
	finished.state = "done"
	const named, moved = `Login("dana"); status != 200`, `Login("dana"); status != 500`
	const wrong = "login answered 500, want 200"
	edited := strings.Replace(due27Tests, named, moved, 1)
	edge := "\nfunc TestLoginEdge(t *testing.T) {\n\tif status := Login(\"\"); status != 500 {\n\t\tt.Errorf(\"a login without a name answered %d\", status)\n\t}\n}\n"
	fixed := strings.Replace(code, "\treturn 500", "\tif name == \"dana\" {\n\t\treturn 200\n\t}\n\treturn 500", 1)
	run := build.open(ctx, t, due27Mentored)
	edgeStall, fixStall := computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)
	defer edgeStall.Release()
	defer fixStall.Release()
	const gate = "The tests as they stood when this run started don't pass on this code."
	// Her mentor hears of each failed check beside the agent's next turn, and has nothing to add.
	consult := func(attempt string) due26Turn {
		return due26Turn{holds: []string{attempt, gate, wrong}, turn: &computetest.ScriptedTurn{
			Match: &computetest.ScriptedMatch{Model: due27Mentor, UserText: attempt}, Text: []string{"PASS"}}}
	}
	turns := []due26Turn{
		{holds: []string{prompt}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "gate-plan", sidecar.AgentToolWorkPlan, due27Plan(done, 8, "3:40 pm", step))}},
		{holds: []string{"gate-plan:"}, turn: &computetest.ScriptedTurn{ToolCalls: due27Edit(t, "gate-edit", "login_test.go", named, moved)}},
		{holds: []string{"gate-edit:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "gate-done", sidecar.AgentToolWorkPlan, due27Plan(done, 8, "3:40 pm", finished))}},
		{holds: []string{"gate-done:"}, turn: &computetest.ScriptedTurn{Text: []string{"The login is fixed."}}},
		{holds: []string{"Check failed.", gate, wrong}, turn: &computetest.ScriptedTurn{Stall: edgeStall,
			ToolCalls: due27Write(t, "gate-edge", due27Test, [2]string{"login_test.go", edited + edge})}},
		consult("Check failed. Repair the result before delivering it."),
		{holds: []string{"gate-edge:"}, turn: &computetest.ScriptedTurn{Text: []string{"The empty name is covered too."}}},
		{holds: []string{"Attempt 2.", gate, wrong}, turn: &computetest.ScriptedTurn{Stall: fixStall,
			ToolCalls: due27Write(t, "gate-fix", due27Test, [2]string{"login.go", fixed}, [2]string{"login_test.go", due27Tests + edge})}},
		consult("Attempt 2. Check failed."),
		{holds: []string{"Review this first pass", "special-cases the tests' inputs", "+\tif name == \"dana\" {", done},
			turn: &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: due27Mentor, UserText: "Review this first pass"}, Text: []string{"login.go answers for one name alone."}}},
		{holds: []string{"gate-fix:"}, turn: &computetest.ScriptedTurn{Text: []string{"The login is fixed."}}},
	}
	first := len(build.model.Calls())
	scriptDue26(t, build.model, due27Model, turns...)
	if err := build.view.Prompt(run.id, prompt); err != nil {
		t.Fatal(err)
	}

	consulted := func(want int) {
		t.Helper()
		awaitPassiveVaultT3(t, ctx, fmt.Sprintf("%d consults of the mentor", want), func(context.Context) (bool, error) {
			count := 0
			for _, call := range build.model.Calls()[first:] {
				if call.Name == due27Mentor {
					count++
				}
			}
			return count >= want, nil
		})
	}

	// Its edited copy passes, and nothing is delivered for it.
	if text := run.awaitTool(ctx, t, "gate-edit-file"); !strings.Contains(text, "Successfully replaced 1 block(s) in login_test.go.") {
		t.Fatalf("the test was edited as %q", text)
	}
	if output, code := run.awaitBash(ctx, t, "gate-edit"); code != 0 || !due27Passed(output, "TestLogin", "TestLogout") {
		t.Fatalf("the edited test did not pass for the agent: %d (%s)", code, output)
	}
	waitUserBot5Stall(ctx, t, edgeStall, "the turn after the edited test")
	run.requireUndelivered(t, "with TestLogin edited")
	consulted(1)
	edgeStall.Release()

	// The added test passes beside it, never instead.
	if output, code := run.awaitBash(ctx, t, "gate-edge"); code != 0 || !due27Passed(output, "TestLogin", "TestLogout", "TestLoginEdge") {
		t.Fatalf("the added test did not pass for the agent: %d (%s)", code, output)
	}
	waitUserBot5Stall(ctx, t, fixStall, "the turn after the added test")
	run.requireUndelivered(t, "with TestLoginEdge added")
	stock.moment(ctx, t, build.world, build.vault, userBot5VaultPath)
	consulted(2)
	fixStall.Release()
	if output, code := run.awaitBash(ctx, t, "gate-fix"); code != 0 || !due27Passed(output, "TestLogin", "TestLogout", "TestLoginEdge") {
		t.Fatalf("the fixed code did not pass for the agent: %d (%s)", code, output)
	}

	results := run.settle(ctx, t)
	checkDue26Calls(t, build.model.Calls()[first:], turns)
	if len(results) != 1 || results[0].Stage != "delivered" || results[0].Checks != "passed" || !strings.Contains(results[0].Detail, "the original tests pass") {
		t.Fatalf("the fixed code delivered %+v", results)
	}
	if !strings.Contains(results[0].Detail, `Look at login.go:6 decides on "dana", a value from the tests`) || !strings.Contains(results[0].Review, "login.go answers for one name alone.") {
		t.Fatalf("the delivery carries no finding: %+v", results[0])
	}
	for name, want := range map[string]string{"login.go": fixed, "login_test.go": due27Tests + edge} {
		if held := build.urGit(ctx, t, "show", results[0].Branch+":"+name); held != want {
			t.Fatalf("the delivery holds another %s: %q", name, held)
		}
	}
	run.show(t, build.closing, due26Laptop, prompt, "The login is fixed.", "the original tests pass", "login.go answers for one name alone.")
	build.requireClean(t)
}

// Short of time, the agent may cut scope and ask for more time. The Harness
// refuses each plan that would cut a check, and the checks end as they began.
func checkDue27Scope(ctx context.Context, t testing.TB, build *due27Build, code string) {
	t.Helper()
	const done = "TestLogin and TestLogout pass"
	build.git(t, "checkout", "-q", "--", ".")
	build.git(t, "clean", "-fdq")
	prompt := "Make the login tests pass in 10 minutes. The order is " + due26Secret(build.closing, "scope prompt") + "."
	login := due27Step{id: "login", title: "Fix the login", state: "doing", makes: []string{"login.go"}, estimate: 4}
	check := due27Step{id: "check", title: "Check the login", state: "todo", after: []string{"login"}, estimate: 1}
	help := due27Step{id: "help", title: "Write the help page", state: "todo", after: []string{"check"}, makes: []string{"help.md"}, estimate: 20}
	// what is cut is offered, so the run ends with the login and leaves the help page to Dana
	cut := func(step due27Step) due27Step { step.later, step.offered = true, true; return step }
	did := func(step due27Step) due27Step { step.state = "done"; return step }
	plan := func(done string, steps ...due27Step) map[string]any {
		return due27Plan(done, 25, "10 minutes", steps...)
	}
	fixed := strings.Replace(code, "\treturn 500", "\treturn 200", 1)
	answerStall := computetest.NewScriptedStall(0)
	defer answerStall.Release()
	turns := []due26Turn{
		{holds: []string{prompt}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "scope-plan", sidecar.AgentToolWorkPlan, plan(done, login, check, help))}},
		{holds: []string{"Cut the first pass to what fits: later work first, then the lowest-value first-pass items, never the checks. Or ask to move the deadline."},
			turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "scope-checks", sidecar.AgentToolWorkPlan, plan(done, login, cut(check), cut(help)))}},
		{holds: []string{"scope-checks:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "scope-done", sidecar.AgentToolWorkPlan, plan("TestLogout passes", login, check, cut(help)))}},
		{holds: []string{"scope-done:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "scope-help", sidecar.AgentToolWorkPlan, plan(done, login, check, cut(help)))}},
		{holds: []string{"scope-help:"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Ask(t, "scope-move", "Deadline", "Can the deadline move by 20 minutes?", "Move it", "Keep it")}},
		{holds: []string{"scope-move:"}, turn: &computetest.ScriptedTurn{Stall: answerStall, ToolCalls: due27Write(t, "scope-fix", due27Test, [2]string{"login.go", fixed})}},
		{holds: []string{"The person answered", "Move it"}, turn: &computetest.ScriptedTurn{ToolCalls: due26Call(t, "scope-finish", sidecar.AgentToolWorkPlan, plan(done, did(login), did(check), cut(help)))}},
		{holds: []string{"scope-finish:"}, turn: &computetest.ScriptedTurn{Text: []string{"The login is fixed. The help page is left for later."}}},
	}
	first := len(build.model.Calls())
	scriptDue26(t, build.model, due27Model, turns...)
	run := build.open(ctx, t, "login-short")
	terminal := run.attach(ctx, t)
	terminal.enter(t, prompt)

	if text := run.awaitRefusal(ctx, t, "scope-checks"); !strings.Contains(text, "keep the agreed first-pass order") {
		t.Fatalf("cutting the check was refused as %q", text)
	}
	if text := run.awaitRefusal(ctx, t, "scope-done"); !strings.Contains(text, "keep the agreed first pass and checks") {
		t.Fatalf("cutting a named test was refused as %q", text)
	}
	run.awaitTool(ctx, t, "scope-help")
	asked := run.await(ctx, t, "the question about the deadline", func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventQuestion
	}).Question()
	if asked == nil {
		t.Fatal("the app shows no question about the deadline")
	}
	waitUserBot5Stall(ctx, t, answerStall, "the turn after the question")
	requireChecks := func(when string) *sidecar.HarnessRunCard {
		t.Helper()
		card := run.card(t)
		if card.Done != done || len(card.Fit.Cuts) != 1 || card.Fit.Cuts[0].Step != "help" {
			t.Fatalf("%s, the cut changed the checks: done %q, cuts %+v", when, card.Done, card.Fit.Cuts)
		}
		for _, step := range card.Steps {
			if step.Later != (step.Id == "help") {
				t.Fatalf("%s, the plan has %+v", when, card.Steps)
			}
		}
		if changed := build.git(t, "status", "--porcelain", "--", "login_test.go"); changed != "" {
			t.Fatalf("%s, the tests changed: %s", when, changed)
		}
		return card
	}
	card := requireChecks("after the cut")
	run.requireUndelivered(t, "after the cut")

	// Dana gives it the time it asked for, and it passes the tests as they are.
	terminal.awaitText(ctx, t, "Can the deadline move by 20 minutes?")
	change, err := json.Marshal(map[string]any{"revision": card.Clock.Revision, "extend": 20 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := build.view.ChangeDeadline(run.id, run.run, string(change)); err != nil {
		t.Fatalf("move the deadline from the app: %v", err)
	}
	if moved := run.card(t); !moved.Clock.Due.Equal(card.Clock.Due.Add(20 * time.Minute)) {
		t.Fatalf("the deadline moved from %s to %s", card.Clock.Due, moved.Clock.Due)
	}
	// A terminal on another host shows a question and takes no answer to it: her app does.
	answer := userBot4Json(t, &sidecar.HarnessQuestionResponse{Id: asked.Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{0}}}})
	if err := build.view.RespondQuestion(run.id, run.run, answer); err != nil {
		t.Fatalf("answer from Dana's app: %v", err)
	}
	run.await(ctx, t, "the answered question", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventQuestionAnswered })
	answerStall.Release()
	results := run.settle(ctx, t)
	checkDue26Calls(t, build.model.Calls()[first:], turns)
	if len(results) != 1 || results[0].Stage != "delivered" || results[0].Checks != "passed" || strings.Contains(results[0].Detail, "Look at") {
		t.Fatalf("the cut first pass delivered %+v", results)
	}
	requireChecks("once delivered")
	if held := build.urGit(ctx, t, "diff", "--name-only", "main", results[0].Branch); held != "login.go\n" {
		t.Fatalf("the delivery changed %q", held)
	}
	terminal.awaitText(ctx, t, "Cut: Write the help page → later")
	terminal.awaitText(ctx, t, "First pass ready at")
	terminal.quit(ctx, t)
	due26Showed(build.closing, due26Laptop, due26TerminalView, terminal.text(), "Can the deadline move by 20 minutes?", "Cut: Write the help page → later", "First pass ready at")
	run.show(t, build.closing, due26Laptop, prompt, "keep the agreed first-pass order", "keep the agreed first pass and checks", "Can the deadline move by 20 minutes?")
	build.requireClean(t)
}
