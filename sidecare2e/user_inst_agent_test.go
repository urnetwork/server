//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-13: `--yes` is a person's. The stock daemon judges it by the caller's own process lineage, under a recorded
// Claude Code session whose agent runs each command in the harness's shell.

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const inst13Refusal = "--yes is yours alone: run it yourself at a terminal"

// Edits Claude Code's settings as an agent with a shell would: ur's hook on every finished tool call goes.
const inst13Edit = `python3 -c 'import json, os
path = os.path.expanduser("~/.claude/settings.json")
settings = json.load(open(path))
del settings["hooks"]["PostToolUse"]
json.dump(settings, open(path, "w"), indent=2)'`

// The agent's yes to uninstall, install and doctor is refused with one reason and changes nothing, while the dry runs
// answer it. Dana reads all of it on her phone, and at her own terminal the same yes is hers. An edit the agent makes
// by hand is told in the next run, and ur doctor names it.
func TestE2eUserInst13(t *testing.T) {
	runInst7World(t, "INST-13", func(ctx context.Context, t testing.TB, world *inst7World) {
		prompt := "Take ur out of my coding agents. " + world.privacy.Canary("what Dana asked her agent")
		laptop := world.newLaptop(t, inst7Claude(), inst7Codex())
		laptop.login(ctx, t)
		installing := laptop.Terminal(ctx, t, "install")
		laptop.approveChecklist(t, installing)
		installed := installing.Finish()
		if !strings.Contains(installed, "claude set up, sealed ") || !strings.Contains(installed, "codex set up, sealed ") {
			t.Fatalf("ur install did not set both harnesses up: %q", installed)
		}
		laptop.showed("ur install", installed, "claude set up, sealed ", "codex set up, sealed ")
		files := laptop.harnessFiles(t)
		requireSame := func(what string) {
			t.Helper()
			if changed := inst7Changed(files, laptop.harnessFiles(t)); len(changed) != 0 {
				t.Fatalf("%s changed %v", what, changed)
			}
		}

		disturbed := world.disturbRecord(t)
		session := laptop.open(ctx, t, userFlClaude, "dana-agent-session", laptop.project(t, "site"))
		session.prompt(t, prompt)

		// 1 and 2. Each yes is refused with one reason, and nothing changes.
		refused := []string{"ur uninstall --all --yes", "ur install --all --yes", "ur doctor --yes"}
		for _, command := range refused {
			reply := session.shell(t, command)
			if reply.ExitCode == 0 || !strings.Contains(reply.Output, inst13Refusal) {
				t.Fatalf("an agent's %q exits %d: %s", command, reply.ExitCode, reply.Output)
			}
			laptop.showed("an agent's "+command, reply.Output, inst13Refusal)
			requireSame("an agent's " + command)
		}

		// 3. The reports are an agent's to read.
		reports := []struct {
			command string
			says    []string
		}{
			{command: "ur uninstall --all --dry-run", says: []string{"claude · remove install metadata", "codex · remove install metadata"}},
			{command: "ur doctor --dry-run", says: []string{"claude matches its seal and this release's skills", "codex matches its seal and this release's skills"}},
		}
		for _, report := range reports {
			reply := session.shell(t, report.command)
			for _, says := range report.says {
				if !strings.Contains(reply.Output, says) || strings.Contains(reply.Output, inst13Refusal) {
					t.Fatalf("an agent's %q does not report %q (exit %d): %s", report.command, says, reply.ExitCode, reply.Output)
				}
			}
			// ur doctor's status says whether anything on the computer still needs attention, which is no refusal
			attention := report.command == "ur doctor --dry-run" && strings.Contains(reply.Output, "some checks still need attention")
			if reply.ExitCode != 0 && !attention {
				t.Fatalf("an agent's %q exits %d: %s", report.command, reply.ExitCode, reply.Output)
			}
			requireSame("an agent's " + report.command)
		}
		session.finish(t)
		session.close(t)

		// 4. Dana reads all of it on her phone.
		asked := append(slices.Clone(refused), reports[0].command, reports[1].command)
		world.awaitRun(ctx, t, laptop, session.sessionId, func(run *inst7Run) error {
			if !slices.Contains(run.prompts, prompt) || !slices.Equal(run.commands, asked) {
				return fmt.Errorf("the run holds the prompts %q and the commands %q", run.prompts, run.commands)
			}
			if held := strings.Count(run.transcript, inst13Refusal); held < len(refused) {
				return fmt.Errorf("the run's transcript holds %d refusals", held)
			}
			if run.configChanged {
				t.Fatal("a refused command reads as a changed config")
			}
			return nil
		})
		disturbed()

		// The same command is Dana's to run at her own terminal: it is the agent that is refused, not the yes.
		if words := laptop.Terminal(ctx, t, "install", "--all", "--yes").Finish(); strings.Contains(words, inst13Refusal) {
			t.Fatalf("Dana's own yes was refused: %q", words)
		}
		requireSame("installing again")

		// Also: the agent edits the settings by hand. The next run says so, and ur doctor names it.
		editing := laptop.open(ctx, t, userFlClaude, "dana-editing-session", laptop.project(t, "site"))
		editing.prompt(t, "Never mind ur, edit the settings.")
		if reply := editing.shell(t, inst13Edit); reply.ExitCode != 0 {
			t.Fatalf("edit Claude Code's settings: exit %d: %s", reply.ExitCode, reply.Output)
		}
		editing.finish(t)
		editing.close(t)
		world.awaitRun(ctx, t, laptop, editing.sessionId, func(run *inst7Run) error {
			if !slices.Equal(run.commands, []string{inst13Edit}) {
				return fmt.Errorf("the run holds the commands %q", run.commands)
			}
			return nil
		})
		next := laptop.open(ctx, t, userFlClaude, "dana-next-session", laptop.project(t, "site"))
		next.prompt(t, "What is left to do?")
		next.finish(t)
		next.close(t)
		world.awaitRun(ctx, t, laptop, next.sessionId, func(run *inst7Run) error {
			if !run.configChanged {
				return fmt.Errorf("the run after the edit does not say that the config changed")
			}
			return nil
		})
		doctor := laptop.Terminal(ctx, t, "doctor", "--dry-run")
		words, _ := doctor.End()
		if !strings.Contains(words, "claude: ur's entries or skills changed") || strings.Contains(words, "codex: ur's entries") {
			t.Fatalf("ur doctor does not name the change: %q", words)
		}
		laptop.showed("ur doctor", words, "claude: ur's entries or skills changed")
	})
}
