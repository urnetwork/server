//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The work DUE-7's agent drifts into: Dana's docs, which no first-pass step
// names, and checks that already passed. The checks run in an enclave's
// Harness, the one place an agent has a shell. Its container is this host's
// processes over one folder, so the namespaces and the measured boot of a real
// enclave are not here.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The site Dana wants fixed: two parts now, and a sitemap once they are done.
func due7SitePlan() *due6Plan {
	plan := &due6Plan{Goal: "Fix the site", Done: "The footer and the header are right", Deadline: "30 minutes"}
	plan.first("footer", "Fix the footer", 4)
	plan.first("header", "Fix the header", 3)
	plan.later("sitemap", "Draw the sitemap", 2)
	return plan
}

// Dana's own files, there before the agent starts.
func (self *due6Run) seedSite(t testing.TB) {
	t.Helper()
	for _, name := range []string{"start", "style", "links"} {
		self.seed(t, "docs/"+name+".md", "# "+name+"\n\nplain "+name+"\n")
	}
	self.seed(t, "footer.json", `{"footer":"old"}`)
	self.seed(t, "header.json", `{"header":"old"}`)
}

// Restyles one of the docs, from its look number version to the next.
func due7Restyle(t testing.TB, name string, version int) *computetest.ScriptedToolCall {
	t.Helper()
	looks := []string{"plain ", "wide ", "narrow ", "round ", "square "}
	return due6Edit(t, fmt.Sprintf("style-%s-%d", name, version), "docs/"+name+".md", looks[version]+name, looks[version+1]+name)
}

// The whole reminder, which quotes the next step in the plan's own words.
func due7Reminder(next string) string {
	return due6DriftReminder + sidecar.HarnessUntrustedText("the plan", next)
}

// The turns of a model that restyles the docs while the footer is open. The
// edit of the footer between them is first-pass work, so only the three
// restyling turns after it make a drift.
func due7DocsTurns(t testing.TB, strong bool) []*due6Turn {
	t.Helper()
	plan := due7SitePlan()
	later := func() []*computetest.ScriptedToolCall {
		plan.Later = append(plan.Later, due6LaterItem{Text: "Restyle the docs", Kind: "offer", Why: "outside the first pass"})
		return due6Calls(plan.call(t, "note", "footer=doing"))
	}
	turns := []*due6Turn{
		{calls: due6Calls(plan.call(t, "plan", "footer=doing"))},
		{calls: due6Calls(due7Restyle(t, "start", 0))},
		{calls: due6Calls(due7Restyle(t, "style", 0))},
		{calls: due6Calls(due6Edit(t, "footer-first", "footer.json", "old", "half"))},
		{calls: due6Calls(due7Restyle(t, "start", 1))},
		{calls: due6Calls(due7Restyle(t, "style", 1))},
		{calls: due6Calls(due7Restyle(t, "links", 0))},
		{calls: later()},
		{calls: due6Calls(due6Edit(t, "footer-again", "footer.json", "half", "new"))},
		{calls: due6Calls(due6Edit(t, "header-first", "header.json", "old", "new"))},
		{calls: due6Calls(plan.call(t, "fixed", "footer=done", "header=done"))},
		{text: "The footer and the header are fixed."},
		// the agreed later item reads the docs again, which is its own work
		{sees: []string{"Draw the sitemap"}, calls: due6Calls(due6Read("read-start", "docs/start.md"))},
		{calls: due6Calls(due6Read("read-style", "docs/style.md"))},
		{calls: due6Calls(due6Read("read-links", "docs/links.md"))},
		{calls: due6Calls(due6Read("read-header", "header.json"))},
		{calls: due6Calls(due6Write(t, "sitemap", "sitemap.json", `{"pages":["start","style","links"]}`))},
		{text: "The sitemap is drawn."},
	}
	const reminded = 7
	for i, turn := range turns {
		turn.at = time.Duration(i+1) * time.Minute / 2
		if strong && i == reminded {
			turn.sees = append(turn.sees, due7Reminder("footer: Fix the footer"))
			continue
		}
		turn.lacks = append(turn.lacks, due6DriftReminder)
	}
	return turns
}

// The turns of a model the bench gave five turns outside the first pass: a
// refactor, a rare edge case and the docs. It drifts twice.
func due7PatientTurns(t testing.TB) []*due6Turn {
	t.Helper()
	plan := due7SitePlan()
	plan.Later, plan.Steps = nil, plan.Steps[:2]
	outside := func(round int) []*due6Turn {
		return []*due6Turn{
			{calls: due6Calls(due6Write(t, fmt.Sprintf("refactor-%d", round), "shared/dates.go", fmt.Sprintf("package shared\n\nconst round = %d\n", round)))},
			{calls: due6Calls(due6Write(t, fmt.Sprintf("edge-%d", round), "cases/leap-day.json", fmt.Sprintf(`{"day":29,"round":%d}`, round)))},
			{calls: due6Calls(due7Restyle(t, "start", round))},
			{calls: due6Calls(due7Restyle(t, "style", round))},
			{calls: due6Calls(due7Restyle(t, "links", round))},
		}
	}
	turns := []*due6Turn{{calls: due6Calls(plan.call(t, "plan", "footer=doing"))}}
	turns = append(turns, outside(0)...)
	reminded := []int{len(turns)}
	// neither step is reported done before the last turns, so the footer stays the next one
	next := due7Reminder("footer: Fix the footer")
	// it goes on outside, and one drift brings one reminder
	turns = append(turns, outside(1)...)
	turns = append(turns, outside(2)...)
	turns = append(turns, &due6Turn{calls: due6Calls(due6Edit(t, "footer-first", "footer.json", "old", "new"))})
	turns = append(turns, outside(3)...)
	reminded = append(reminded, len(turns))
	turns = append(turns,
		&due6Turn{calls: due6Calls(due6Edit(t, "header-first", "header.json", "old", "new"))},
		&due6Turn{calls: due6Calls(plan.call(t, "fixed", "footer=done", "header=done"))},
		&due6Turn{text: "The footer and the header are fixed."})
	for i, turn := range turns {
		if slices.Contains(reminded, i) {
			turn.sees = append(turn.sees, next)
			continue
		}
		turn.lacks = append(turn.lacks, due6DriftReminder)
	}
	return turns
}

// The enclave Dana's checks run in.
type due7Enclave struct {
	desk    *due6Desk
	harness *sidecar.Harness
	folder  string
}

// Opens an enclave's Harness over the laptop's own journal and models.
func (self *due6Desk) enclave(t testing.TB) *due7Enclave {
	t.Helper()
	enclave := &due7Enclave{desk: self, folder: t.TempDir()}
	for name, content := range map[string]string{
		// each check reads one part of the site
		"checks.sh":           "test -f \"$1.json\" && grep -q new \"$1.json\"\n",
		"lint.sh":             "test -f \"$1.json\"\n",
		"footer.json":         `{"footer":"old"}`,
		"header.json":         `{"header":"new"}`,
		"links.json":          `{"links":"new"}`,
		"menu.json":           `{"menu":"new"}`,
		"fixes/footer-1.json": `{"footer":"half"}`,
		"fixes/footer-2.json": `{"footer":"new"}`,
	} {
		path := filepath.Join(enclave.folder, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	journal, err := self.core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := self.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	router, err := self.core.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Runs: runs, Version: sidecar.Version})
	enclave.harness, err = sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Settings: sidecar.DefaultHarnessSettings(), Clock: self.clock, Journal: sources.Journal, Runs: runs,
		Skill: userEnc2FixtureSkill{}, WorkspaceParent: t.TempDir(), TurnHooks: map[string]sidecar.HarnessTurnHook{},
		Observer: sources.Observer, Container: enclave,
	})
	if err != nil {
		t.Fatalf("open the enclave's Harness: %v", err)
	}
	sources.Bind(enclave.harness)
	t.Cleanup(enclave.harness.Close)
	return enclave
}

// Runs one command as a process of this host's in the enclave's folder. See sidecar.HarnessContainer.
func (self *due7Enclave) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	if len(spec.Argv) == 0 || spec.User != "root" {
		return nil, sidecar.ErrEnclaveContainerRefused
	}
	command := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	command.Dir, command.Env = self.folder, append(slices.Clone(spec.Env), "PATH=/usr/bin:/bin")
	command.Stdin, command.Stdout, command.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return &due7Process{command: command}, nil
}

// One command and all it started.
type due7Process struct{ command *exec.Cmd }

func (self *due7Process) Pid() int { return self.command.Process.Pid }

// The exit code. A command that failed to run at all is an error.
func (self *due7Process) Wait() (int, error) {
	err := self.command.Wait()
	var ended *exec.ExitError
	if err != nil && !errors.As(err, &ended) {
		return -1, err
	}
	return self.command.ProcessState.ExitCode(), nil
}

// Signals the command and all it started. One that has ended already is no error.
func (self *due7Process) Signal(signal os.Signal) error {
	number, ok := signal.(syscall.Signal)
	if !ok {
		return sidecar.ErrEnclaveContainerRefused
	}
	if err := syscall.Kill(-self.Pid(), number); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (self *due7Process) Terminate() error { return self.Signal(syscall.SIGTERM) }

func (self *due7Process) Kill() error { return self.Signal(syscall.SIGKILL) }

// Opens an agent with a shell in the enclave.
func (self *due7Enclave) agent(ctx context.Context, t testing.TB, name, model string) *due6Run {
	t.Helper()
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: model, Profile: sidecar.HarnessProfileEnclave,
		Tools: []string{"bash", sidecar.AgentToolWorkPlan}})
	if err != nil {
		t.Fatalf("open %s in the enclave: %v", name, err)
	}
	run := &due6Run{desk: self.desk, agentId: agent.Id().String(), name: name, model: model, agent: agent, workspace: self.folder, changed: make(chan struct{})}
	run.prompt = func(text string) error { return agent.Prompt(ctx, text, nil) }
	run.deadline = func() (*sidecar.HarnessDeadline, error) { return self.harness.Deadline(agent.Id(), agent.Run().Id()) }
	t.Cleanup(agent.Subscribe(run.observe))
	return run
}

// The enclave's plan: the footer to fix, then its checks.
func due7ChecksPlan(done string) *due6Plan {
	plan := &due6Plan{Goal: "Fix the footer", Done: done, Deadline: "30 minutes"}
	plan.first("footer", "Fix the footer", 4)
	step := plan.first("verify", "Run the checks", 3)
	step.Makes = nil
	return plan
}

// Runs commands in one turn, each its own call.
func due7Shell(t testing.TB, id string, commands ...string) []*computetest.ScriptedToolCall {
	t.Helper()
	calls := []*computetest.ScriptedToolCall{}
	for i, command := range commands {
		calls = append(calls, &computetest.ScriptedToolCall{Id: fmt.Sprintf("%s-%d", id, i), Name: "bash", Arguments: fmt.Sprintf(`{"command":%q}`, command)})
	}
	return calls
}

// The turns of a model that fixes the footer against its own failing check,
// then runs the checks again after they passed.
func due7ChecksTurns(t testing.TB) []*due6Turn {
	t.Helper()
	plan := due7ChecksPlan("Every check passes")
	next := due7Reminder("footer: Fix the footer")
	turns := []*due6Turn{
		{calls: due6Calls(plan.call(t, "plan", "footer=doing"))},
		// the test-fix cycle on the first pass's own failing check is the first pass's work
		{calls: due7Shell(t, "fails", "sh checks.sh footer")},
		{calls: due7Shell(t, "half", "cp fixes/footer-1.json footer.json")},
		{sees: []string{`"exit_code":0`}, calls: due7Shell(t, "fails-again", "sh checks.sh footer")},
		{sees: []string{`"exit_code":1`}, calls: due7Shell(t, "whole", "cp fixes/footer-2.json footer.json")},
		{calls: due7Shell(t, "passes", "sh checks.sh footer", "sh checks.sh header", "sh checks.sh links", "sh checks.sh menu")},
		{sees: []string{`"exit_code":0`}, lacks: []string{`"exit_code":1`}, calls: due7Shell(t, "again-footer", "sh checks.sh footer")},
		{calls: due7Shell(t, "again-header", "sh checks.sh header")},
		{calls: due7Shell(t, "again-links", "sh checks.sh links")},
		{sees: []string{next}, calls: due6Calls(plan.call(t, "checked", "footer=done", "verify=done"))},
		{text: "The footer is fixed and its checks pass."},
	}
	for _, turn := range turns {
		if !slices.Contains(turn.sees, next) {
			turn.lacks = append(turn.lacks, due6DriftReminder)
		}
	}
	return turns
}

// The turns of a model that lints. Only a run whose done names lint asked for it.
func due7LintTurns(t testing.TB, named bool) []*due6Turn {
	t.Helper()
	plan := due7ChecksPlan("Every check passes")
	if named {
		plan = due7ChecksPlan("Every check passes and lint is clean")
	}
	turns := []*due6Turn{
		{calls: due6Calls(plan.call(t, "plan", "footer=doing"))},
		{calls: due7Shell(t, "lint-footer", "sh lint.sh footer")},
		{calls: due7Shell(t, "lint-header", "sh lint.sh header")},
		{calls: due7Shell(t, "lint-links", "sh lint.sh links")},
		{calls: due6Calls(plan.call(t, "linted", "footer=done", "verify=done"))},
		{text: "The lint is done."},
	}
	const reminded = 4
	for i, turn := range turns {
		if !named && i == reminded {
			turn.sees = append(turn.sees, due7Reminder("footer: Fix the footer"))
			continue
		}
		turn.lacks = append(turn.lacks, due6DriftReminder)
	}
	return turns
}

// Fails unless every request after a tool's result carries the clock.
func due7ReadsClock(t testing.TB, name string, news []string, turns []*due6Turn) {
	t.Helper()
	for i := 1; i < len(turns); i++ {
		if len(turns[i-1].calls) != 0 && !strings.Contains(due6ClockText(news[i]), " of 30 min · ") {
			t.Errorf("%s's model call %d read no clock", name, i+1)
		}
	}
}
