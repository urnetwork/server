//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-1 to INST-6: how `ur install` finds the harnesses of Dana's laptop, asks her and sets them up. The laptop, its
// terminal and the recorded harnesses are user_inst_laptop_test.go's and user_inst_session_test.go's.
package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The harnesses Dana has, each installed its usual way with settings of her own.
func inst1Harnesses(names ...string) []*computetest.FakeHomeHarness {
	all := []*computetest.FakeHomeHarness{
		{Name: inst1Claude, Form: computetest.FakeHomeNative, Version: "2.1.40", Configured: true},
		{Name: inst1Codex, Form: computetest.FakeHomeNpm, Version: "0.150.0", Configured: true},
		{Name: inst1Grok, Form: computetest.FakeHomeNative, Configured: true},
	}
	return slices.DeleteFunc(all, func(harness *computetest.FakeHomeHarness) bool { return !slices.Contains(names, harness.Name) })
}

// INST-2: each key of the checklist does its one thing, the plain form takes the same choice as a line, and nothing is
// written before the one approval.
func TestE2eUserInst2(t *testing.T) {
	runInst1(t, "INST-2", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Codex, inst1Grok)}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		before := laptop.Files(t)
		const nothing = "Nothing set up; nothing written.\n"

		// step 1: down to codex, Space takes its check away, Esc leaves
		terminal := laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Codex, inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeySpace, inst1Codex, inst1Claude, inst1Grok)
		terminal.Press(inst1KeyEscape)
		if words := terminal.Exit(0); !strings.HasSuffix(words, nothing) {
			t.Fatalf("Esc said %q", words)
		}
		laptop.CheckNothingWritten(t, before)

		// each key does the one thing on every row: the arrows stop at the ends, Space turns its own row alone, a letter
		// turns none
		terminal = laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyUp, inst1Claude, inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeySpace, inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Codex, inst1Codex, inst1Grok)
		terminal.PressTo("x", inst1Codex, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeySpace, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Grok, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Grok, inst1Grok)
		terminal.PressTo(inst1KeySpace, inst1Grok)
		// step 4: Enter with no row checked
		terminal.Press(inst1KeyEnter)
		if words := terminal.Exit(0); !strings.HasSuffix(words, nothing) {
			t.Fatalf("Enter with no row checked said %q", words)
		}
		laptop.CheckNothingWritten(t, before)

		// step 2: Ctrl-C at the checklist, which starts with every row checked again
		terminal = laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex, inst1Grok)
		terminal.Press(inst1KeyCtrlC)
		terminal.Exit(130)
		laptop.CheckNothingWritten(t, before)

		// also: a window of another size draws the checklist again with the same row and the same checks, which Enter takes
		terminal = laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Codex, inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeySpace, inst1Codex, inst1Claude, inst1Grok)
		_, drawn := terminal.frame()
		terminal.Resize(world.Settings.Rows/2, world.Settings.Columns/2)
		terminal.AwaitRows("the same checks in another size", func(rows []inst1Row, frames int) bool {
			return drawn < frames && len(rows) == 3 && rows[1].Current && slices.Equal(inst1CheckedRows(rows), []string{inst1Claude, inst1Grok})
		})
		terminal.Press(inst1KeyEnter)
		checkInst1Preview(t, terminal.Shown("Write these changes to 2 harnesses' files and seal them? [y/N] "), inst1Claude, inst1Grok)
		terminal.Answer("n")
		if words := terminal.Exit(0); !strings.HasSuffix(words, nothing) {
			t.Fatalf("a no said %q", words)
		}
		laptop.CheckNothingWritten(t, before)

		// step 3: a terminal that gives no keys gets numbered rows and one line
		plain := laptop.With("TERM=dumb")
		const ask = "Enter for checked rows, row numbers to select, or 0 for none: "
		terminal = plain.Terminal(ctx, t, "install")
		terminal.Await(ask)
		terminal.Answer("0")
		if words := terminal.Exit(0); !strings.HasSuffix(words, nothing) {
			t.Fatalf("0 said %q", words)
		}
		terminal = plain.Terminal(ctx, t, "install")
		screen := terminal.Shown(ask)
		for i, name := range []string{inst1Claude, inst1Codex, inst1Grok} {
			if !strings.Contains(screen, "\n"+string(rune('1'+i))+" [x] "+name+" ") {
				t.Fatalf("the plain form does not number %s: %q", name, screen)
			}
		}
		if strings.Contains(screen, "\x1b[") {
			t.Fatalf("a dumb terminal was sent control sequences: %q", screen)
		}
		terminal.Answer("1 3")
		checkInst1Preview(t, terminal.Shown("Write these changes to 2 harnesses' files and seal them? [y/N] "), inst1Claude, inst1Grok)
		laptop.CheckNothingWritten(t, before)
		terminal.Answer("y")
		terminal.Exit(0)
		laptop.CheckSealed(t, inst1Claude, inst1Grok)

		// what the plain form set up records
		disturbed := world.Disturb(t)
		script := world.NewScript(inst1Claude)
		laptop.Session(ctx, t, inst1Claude, script)
		world.AwaitRun(ctx, t, inst1Claude, script)
		disturbed()
	})
}

// Fails unless a preview holds the changes of exactly these harnesses, each under its own name.
func checkInst1Preview(t testing.TB, preview string, names ...string) {
	t.Helper()
	for _, name := range []string{inst1Claude, inst1Codex, inst1Grok} {
		if strings.Contains(preview, " ("+name+") · ") != slices.Contains(names, name) {
			t.Fatalf("the preview does not hold exactly %v: %s", names, preview)
		}
	}
}

// INST-5: with no terminal `ur install` writes nothing and waits for nothing, until --yes says so.
func TestE2eUserInst5(t *testing.T) {
	runInst1(t, "INST-5", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Codex)}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		job := world.Laptop
		before := job.Files(t)

		// step 1: each harness found with its own command
		output, complaints, status := job.Script(ctx, t, "install")
		if output != "claude: ur install claude\ncodex: ur install codex\n" || status != 1 ||
			complaints != "ur install: No terminal for the checklist: name the harnesses, or use --all --yes.\n" {
			t.Fatalf("ur install with no terminal exited %d and said %q, %q", status, output, complaints)
		}
		job.CheckNothingWritten(t, before)

		// step 2, and the same for one harness by its name
		for _, arguments := range [][]string{{"install", "--all"}, {"install", inst1Codex}} {
			output, complaints, status = job.Script(ctx, t, arguments...)
			if status != 1 || !strings.Contains(complaints, "--yes") || !strings.Contains(output, "+++ b"+job.Path(".codex/hooks.json")) {
				t.Fatalf("ur %v exited %d and said %q, %q", arguments, status, output, complaints)
			}
			if arguments[1] == "--all" {
				checkInst1Preview(t, output, inst1Claude, inst1Codex)
			}
			job.CheckNothingWritten(t, before)
		}

		// step 3
		planned, complaints, status := job.Script(ctx, t, "install", "--all", "--dry-run")
		if status != 0 || complaints != "" {
			t.Fatalf("the dry run exited %d: %q", status, complaints)
		}
		checkInst1Preview(t, planned, inst1Claude, inst1Codex)
		job.CheckNothingWritten(t, before)
		log, complaints, status := job.Script(ctx, t, "install", "--all", "--yes")
		if status != 0 || complaints != "" {
			t.Fatalf("ur install --all --yes exited %d: %q", status, complaints)
		}
		seals := job.CheckSealed(t, inst1Claude, inst1Codex)
		preview, result, found := strings.Cut(log, "claude set up, sealed "+seals[inst1Claude].ConfigSha256+"\n")
		if !found || !strings.Contains(result, "codex set up, sealed "+seals[inst1Codex].ConfigSha256+"\n") {
			t.Fatalf("the job's log does not hold the result after the preview: %s", log)
		}
		checkInst1Preview(t, preview, inst1Claude, inst1Codex)
		changed := job.Changed(t, before)
		for _, name := range changed {
			if !strings.Contains(preview, job.Path(name)) {
				t.Errorf("the job's log shows no preview of %s", name)
			}
		}
		for _, name := range []string{".claude.json", ".claude/settings.json", ".codex/config.toml", ".codex/hooks.json"} {
			if !slices.Contains(changed, name) || !strings.Contains(planned, "+++ b"+job.Path(name)) {
				t.Errorf("%s was not both planned and written", name)
			}
		}

		// step 4
		disturbed := world.Disturb(t)
		script := world.NewScript(inst1Claude)
		job.Session(ctx, t, inst1Claude, script)
		world.AwaitRun(ctx, t, inst1Claude, script)
		disturbed()
	})
}

// Codex's settings as Dana keeps them, with a comment no server may hold.
func inst1CodexSettings(comment string) string {
	return "# " + comment + "\nmodel = \"gpt-5.6\"   # the one the team pays for\n\n[tui]\nnotifications = true\n\n[mcp_servers.tickets]\ncommand = \"/opt/tickets/bin/serve\"\nargs = [\"--stdio\"]\n"
}

// INST-3: one preview and one question for both harnesses, then each written and sealed on its own beside Dana's own
// settings.
func TestE2eUserInst3(t *testing.T) {
	runInst1(t, "INST-3", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Codex)}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		own := inst1CodexSettings(world.Secret("a comment in Codex's settings"))
		laptop.Write(t, ".codex/config.toml", own)
		before := laptop.Files(t)
		question := "Write these changes to 2 harnesses' files and seal them? [y/N] "
		harnessFiles := map[string][]string{inst1Claude: {".claude.json", ".claude/settings.json"}, inst1Codex: {".codex/config.toml", ".codex/hooks.json"}}

		// step 1: under each harness's name the diffs of its files, then its skills by name and size
		terminal := laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex)
		terminal.Press(inst1KeyEnter)
		preview := terminal.Shown(question)
		checkInst1Preview(t, preview, inst1Claude, inst1Codex)
		claudePart, codexPart, _ := strings.Cut(preview, " (codex) · ")
		skills, sizes := 0, map[string]string{}
		for name, part := range map[string]string{inst1Claude: claudePart, inst1Codex: codexPart} {
			for _, file := range harnessFiles[name] {
				if strings.Count(part, "+++ b"+laptop.Path(file)+"\n") != 1 || strings.Count(preview, "+++ b"+laptop.Path(file)+"\n") != 1 {
					t.Errorf("the preview does not hold one diff of %s under %s", file, name)
				}
			}
			named := inst1SkillLine.FindAllStringSubmatch(part, -1)
			if len(named) == 0 {
				t.Errorf("the preview names no skill file under %s", name)
			}
			skills += len(named)
			for _, line := range named {
				if sizes[line[1]] = line[2]; line[3] != "new" {
					t.Errorf("the preview's skill line is %q", line[0])
				}
				if strings.Contains(preview, "+++ b"+line[1]+"\n") {
					t.Errorf("the preview prints %s whole without --diff", line[1])
				}
			}
		}

		// step 2: Enter alone is a no
		terminal.Answer("")
		if words := terminal.Exit(0); !strings.HasSuffix(words, "Nothing set up; nothing written.\n") {
			t.Fatalf("Enter at the question said %q", words)
		}
		laptop.CheckNothingWritten(t, before)

		// step 3: --diff prints the skills whole, and y writes both
		terminal = laptop.Terminal(ctx, t, "install", "--diff")
		terminal.AwaitChecklist(inst1Claude, inst1Codex)
		terminal.Press(inst1KeyEnter)
		whole := terminal.Shown(question)
		if inst1SkillLine.MatchString(whole) {
			t.Error("--diff still names a skill file by its size")
		}
		laptop.CheckNothingWritten(t, before)
		terminal.Answer("y")
		result := terminal.Exit(0)
		if strings.Contains(result, "[y/N]") {
			t.Fatalf("a second question was asked: %q", result)
		}
		seals := laptop.CheckSealed(t, inst1Claude, inst1Codex)
		for name, files := range harnessFiles {
			if sealed := laptop.SealedFiles(t, seals[name]); !slices.Equal(sealed, files) {
				t.Errorf("%s's seal names %v, not %v", name, sealed, files)
			}
			if !strings.Contains(result, name+" set up, sealed "+seals[name].ConfigSha256+"\n") {
				t.Errorf("the result does not say %s is set up: %q", name, result)
			}
		}
		if !strings.Contains(result, "codex: open codex and trust ur's hooks in /hooks; until then nothing is recorded\n") {
			t.Errorf("the result does not say what Codex waits for: %q", result)
		}
		changed := laptop.Changed(t, before)
		if want := skills + len(harnessFiles[inst1Claude]) + len(harnessFiles[inst1Codex]); len(changed) != want {
			t.Errorf("%d files changed of the %d the preview named: %v", len(changed), want, changed)
		}
		for _, name := range changed {
			if !strings.Contains(preview, laptop.Path(name)) {
				t.Errorf("%s changed and no preview named it", name)
			}
			// each line of a new file is a line of the diff
			if slices.Contains(harnessFiles[inst1Claude], name) || slices.Contains(harnessFiles[inst1Codex], name) {
				continue
			}
			skill := laptop.Read(t, name)
			if text := "+" + strings.ReplaceAll(strings.TrimSuffix(skill, "\n"), "\n", "\n+") + "\n"; !strings.Contains(whole, text) {
				t.Errorf("--diff did not print %s whole", name)
			}
			if size := strconv.Itoa(len(skill)); sizes[laptop.Path(name)] != size {
				t.Errorf("the preview gave %s %q bytes, and it has %s", name, sizes[laptop.Path(name)], size)
			}
		}
		if written := laptop.Read(t, ".codex/config.toml"); strings.Count(written, own) != 1 {
			t.Errorf("Dana's own settings are not byte for byte as they were: %s", written)
		}

		// step 4: until Dana trusts the hooks Codex runs none and nothing is recorded, then both record
		disturbed := world.Disturb(t)
		untrusted := world.NewSilentScript(inst1Codex)
		if report := laptop.Session(ctx, t, inst1Codex, untrusted); len(report.Hooks) != 0 || len(report.Skipped) == 0 {
			t.Fatalf("Codex ran hooks nobody trusted: %+v", report)
		}
		laptop.Session(ctx, t, inst1Codex, &inst1Script{Trust: true})
		for _, name := range []string{inst1Claude, inst1Codex} {
			script := world.NewScript(name)
			laptop.Session(ctx, t, name, script)
			if run := world.AwaitRun(ctx, t, name, script); slices.Contains(run.Gaps, inst1GapConfigChanged) {
				t.Errorf("%s's run reads as a changed config: %+v", name, run)
			}
		}
		disturbed()

		// step 5: nothing to change is said once and asked about never
		standing := laptop.Files(t)
		terminal = laptop.Terminal(ctx, t, "install", inst1Codex)
		if words := terminal.Exit(0); strings.Contains(words, "[y/N]") || !strings.Contains(words, "codex: ur's entries are installed as they are: nothing to change\n") {
			t.Fatalf("ur install codex said %q", words)
		}
		if again := laptop.Changed(t, standing); len(again) != 0 {
			t.Fatalf("an install with nothing to change wrote %v", again)
		}

		// the old names are unknown, and the help lists the new ones
		_, unknown, unknownStatus := laptop.Script(ctx, t, "no-such-command")
		for _, old := range []string{"install-harness", "uninstall-harness"} {
			_, complaints, status := laptop.Script(ctx, t, old, inst1Claude)
			if status != unknownStatus || complaints != strings.ReplaceAll(unknown, "no-such-command", old) {
				t.Errorf("ur %s exited %d and said %q, not as an unknown command does", old, status, complaints)
			}
		}
		help, _, status := laptop.Script(ctx, t, "--help")
		for _, name := range []string{"install", "uninstall", "setup", "doctor"} {
			if status != 0 || !strings.Contains(help, "\n  "+name+" ") {
				t.Errorf("ur's help does not list %s", name)
			}
		}
		if strings.Contains(help, "install-harness") {
			t.Error("ur's help still names an old command")
		}

		// also: Claude Code's settings are a link into Dana's dotfiles, and two files change while the question waits
		laptop.Uninstall(ctx, t, inst1Claude, inst1Codex)
		dotfile := "{\n  \"theme\": \"light\",\n  \"permissions\": {\"allow\": [\"Read\"]}\n}\n"
		laptop.Write(t, "dotfiles/claude/settings.json", dotfile)
		if err := os.Remove(laptop.Path(".claude/settings.json")); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join("..", "dotfiles", "claude", "settings.json")
		if err := os.Symlink(link, laptop.Path(".claude/settings.json")); err != nil {
			t.Fatal(err)
		}
		terminal = laptop.Terminal(ctx, t, "install", inst1Claude, inst1Codex)
		terminal.Await(question)
		added := "\n[profiles.review]\nmodel = \"gpt-5.6-mini\"\n"
		laptop.Write(t, ".codex/config.toml", own+added)
		laptop.Write(t, ".claude.json", "{\n  \"numStartups\": 13\n}\n")
		terminal.Answer("y")
		result = terminal.Exit(0)
		for _, file := range []string{"claude: ~/.claude.json", "codex: ~/.codex/config.toml"} {
			if strings.Count(result, file+" changed after the preview: planned again from its new bytes\n") != 1 {
				t.Errorf("the result does not say %s was planned again: %q", file, result)
			}
		}
		if strings.Count(result, "changed after the preview") != 2 {
			t.Errorf("the result names a file that did not change: %q", result)
		}
		if target, err := os.Readlink(laptop.Path(".claude/settings.json")); err != nil || target != link {
			t.Errorf("the link into the dotfiles is %q: %v", target, err)
		}
		if held := laptop.Read(t, "dotfiles/claude/settings.json"); !strings.Contains(held, `"theme": "light"`) || !strings.Contains(held, " hook claude") {
			t.Errorf("the dotfile does not hold ur's entries beside Dana's: %s", held)
		}
		if held := laptop.Read(t, ".codex/config.toml"); !strings.Contains(held, own+added) || !strings.Contains(held, "[mcp_servers.ur]") {
			t.Errorf("Codex's file does not hold ur's entries beside its new bytes: %s", held)
		}
		if held := laptop.Read(t, ".claude.json"); !strings.Contains(held, `"numStartups": 13`) || !strings.Contains(held, `"ur"`) {
			t.Errorf("Claude Code's file does not hold ur's entries beside its new bytes: %s", held)
		}
		laptop.CheckSealed(t, inst1Claude, inst1Codex)
		laptop.CheckConfig(ctx, t, inst1Claude, false)
		laptop.CheckConfig(ctx, t, inst1Codex, false)
	})
}

// INST-6: a harness that fails is named with its fix, and the others are set up without it.
func TestE2eUserInst6(t *testing.T) {
	runInst1(t, "INST-6", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Codex, inst1Grok)}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		whole := "{\n  \"version\": 1,\n  \"hooks\": {\n    \"stop\": [\n      {\n        \"command\": \"/bin/true done\"\n      }\n    ],\n    \"beforeSubmitPrompt\": [\n      {\n        \"timeout\": 5,\n        \"command\": \"/bin/true start\"\n      }\n    ]\n  }\n}\n"
		cut := strings.Join(strings.Split(whole, "\n")[:11], "\n") + "\n        \"comm"
		laptop.Write(t, ".cursor/hooks.json", cut)

		// step 1: the file that does not parse is named above the preview, which holds the other two
		terminal := laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex, inst1Grok)
		terminal.Press(inst1KeyEnter)
		shown := terminal.Shown("Write these changes to 2 harnesses' files and seal them? [y/N] ")
		const said = "~/.cursor/hooks.json doesn't parse at line 12"
		left, claudeAt := strings.Index(shown, "\ngrok: "+said+"; left out\n"), strings.Index(shown, " (claude) · ")
		if left < 0 || claudeAt < left {
			t.Fatalf("the file is not named above the preview: %s", shown)
		}
		checkInst1Preview(t, shown, inst1Claude, inst1Codex)

		// step 2: both are set up, grok is named with its fix
		terminal.Answer("y")
		result := terminal.Exit(1)
		if !strings.HasSuffix(result, "2 of 3 set up.\nur install: grok failed: "+said+". Fix it, then ur install grok, or run ur doctor.\n") {
			t.Fatalf("the result reads %q", result)
		}
		laptop.CheckSealed(t, inst1Claude, inst1Codex)
		if held := laptop.Read(t, ".cursor/hooks.json"); held != cut {
			t.Fatalf("the file that does not parse was written: %s", held)
		}

		// also: Ctrl-C after the approval. The terminal holds its output, so ur waits where it says claude is set up, with
		// codex still to come, until it has taken the interrupt
		laptop.Uninstall(ctx, t, inst1Claude, inst1Codex)
		standing := laptop.Files(t)
		terminal = laptop.Terminal(ctx, t, "install", inst1Claude, inst1Codex)
		terminal.Await("[y/N] ")
		terminal.Hold(true)
		terminal.Answer("y")
		if err := s5Wait(ctx, func() error {
			_, err := os.Stat(filepath.Join(laptop.State, "harness", "claude.json"))
			return err
		}); err != nil {
			t.Fatalf("claude was not set up: %v", err)
		}
		terminal.Interrupt()
		terminal.Hold(false)
		if words := terminal.Exit(130); !strings.HasSuffix(words, "ur install: interrupted: 1 of 2 set up: claude\n") || strings.Contains(words, "codex set up") {
			t.Fatalf("the interrupted install said %q", words)
		}
		laptop.CheckSealed(t, inst1Claude)
		laptop.CheckConfig(ctx, t, inst1Claude, false)
		for _, name := range laptop.Changed(t, standing) {
			if strings.HasPrefix(name, ".codex/") {
				t.Errorf("the interrupt did not stop before codex: %s changed", name)
			}
		}

		// step 3: the folder codex reads its skills from may not be written, so its write fails after claude's and after its
		// own settings and hooks
		laptop.Uninstall(ctx, t, inst1Claude)
		locked := laptop.Path(".agents/skills")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(locked, 0o755) })
		terminal = laptop.Terminal(ctx, t, "install", inst1Claude, inst1Codex)
		terminal.Await("[y/N] ")
		terminal.Answer("y")
		result = terminal.Exit(1)
		if !strings.Contains(result, "claude set up, sealed ") || strings.Contains(result, "codex set up") || !strings.Contains(result, "1 of 2 set up.\nur install: codex failed: ") ||
			!strings.HasSuffix(result, ". Fix it, then ur install codex, or run ur doctor.\n") {
			t.Fatalf("the result of a failed write reads %q", result)
		}
		laptop.CheckSealed(t, inst1Claude)
		laptop.CheckConfig(ctx, t, inst1Claude, false)
		laptop.CheckConfig(ctx, t, inst1Codex, true)
		if held := laptop.Read(t, ".codex/config.toml"); !strings.Contains(held, "[mcp_servers.ur]") {
			t.Fatalf("codex does not keep what was written before the failure: %s", held)
		}
		disturbed := world.Disturb(t)
		laptop.Session(ctx, t, inst1Codex, &inst1Script{Trust: true})
		session := func(name string, harness string, changed bool) {
			t.Helper()
			script := world.NewScript(name)
			laptop.Session(ctx, t, name, script)
			if run := world.AwaitRun(ctx, t, harness, script); slices.Contains(run.Gaps, inst1GapConfigChanged) != changed {
				t.Errorf("%s's run reads as a changed config %t, not %t: %+v", harness, !changed, changed, run)
			}
		}
		session(inst1Claude, inst1Claude, false)
		session(inst1Codex, inst1Codex, true)
		if err := os.Chmod(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		// what the stopped install left is put back first, with Dana's yes, but for the file that codex wrote to since
		terminal = laptop.Terminal(ctx, t, "install", inst1Codex)
		if left := terminal.Shown("Put this back, then go on with the install? [y/N] "); !strings.Contains(left, "ur's install in Codex stopped before its end.\n") ||
			!strings.Contains(left, "  remove      ~/.codex/hooks.json (ur made it)\n") || !strings.Contains(left, "  leave       ~/.codex/config.toml (changed since)\n") {
			t.Fatalf("the stopped install is not named before the next: %s", left)
		}
		terminal.Answer("y")
		terminal.Await("[y/N] ")
		terminal.Answer("y")
		terminal.Exit(0)
		laptop.CheckSealed(t, inst1Claude, inst1Codex)
		laptop.CheckConfig(ctx, t, inst1Codex, false)
		session(inst1Codex, inst1Codex, false)

		// step 4
		laptop.Write(t, ".cursor/hooks.json", whole)
		laptop.Install(ctx, t, inst1Grok)
		laptop.CheckSealed(t, inst1Claude, inst1Codex, inst1Grok)
		laptop.CheckConfig(ctx, t, inst1Grok, false)
		if held := laptop.Read(t, ".cursor/hooks.json"); !strings.Contains(held, "/bin/true done") || !strings.Contains(held, "/bin/true start") || !strings.Contains(held, " hook grok") {
			t.Fatalf("grok's hooks do not hold ur's beside Dana's: %s", held)
		}
		session(inst1Window, inst1Grok, false)
		disturbed()
	})
}
