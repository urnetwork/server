//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FL-7 and FL-8: Dana's laptop runs the release's own `ur` and its daemon, in a
// home laid out as her harnesses' installers leave it. The harnesses a later
// release adds to `ur install` are read by that release's `ur`.
package sidecare2e

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The reader line as the spec prints it, which every harness's own line follows.
	userFlClaudeReaders = "Anthropic reads what Claude Code reads through ur: the files, mail and history it opens with ur's tools, under your Anthropic account's terms. Claude Code also reads this computer's files without ur."
	userFlCodexReaders  = "OpenAI reads what Codex reads through ur: the files, mail and history it opens with ur's tools, under your OpenAI account's terms. Codex also reads this computer's files without ur."
	// What every reader line holds.
	userFlReadsThrough = " reads through ur: "
	// The second line of a harness whose model calls do not go through ur.
	userFlNoneOfThem = "With Not private off, ur gives it none of them until its model calls go through ur: ur install "
)

// The folders of a home that installing into a harness may write. Codex and
// Grok both read the skills under .agents.
var userFlInstallFolders = map[string][]string{
	inst1Claude: {".claude", ".claude.json"}, inst1Codex: {".codex", ".agents"}, inst1Grok: {".cursor", ".grok", ".agents"},
}

// Dana's own settings, as the fixture home has them.
var userFlOwnSettings = map[string]string{
	".claude/settings.json": `"theme": "dark"`, ".claude.json": `"numStartups": 12`, ".codex/config.toml": `model = "gpt-5.6"`,
}

// Exactly these harnesses are sealed, their own folders alone changed since
// before, and Dana's settings stand beside what ur wrote.
func requireUserFlInstalled(t testing.TB, laptop *inst1Laptop, before map[string]string, binaries ...string) {
	t.Helper()
	laptop.CheckSealed(t, slices.Clone(binaries)...)
	written := map[string]bool{}
	for _, name := range laptop.Changed(t, before) {
		top, _, _ := strings.Cut(name, "/")
		owners := slices.DeleteFunc(slices.Clone(binaries), func(binary string) bool { return !slices.Contains(userFlInstallFolders[binary], top) })
		if len(owners) == 0 {
			t.Errorf("installing %v wrote %s", binaries, name)
		}
		if top != ".agents" {
			for _, binary := range owners {
				written[binary] = true
			}
		}
	}
	if len(written) != len(binaries) {
		t.Errorf("installing %v wrote only the files of %v", binaries, slices.Sorted(maps.Keys(written)))
	}
	for name, setting := range userFlOwnSettings {
		if !strings.Contains(laptop.Read(t, name), setting) {
			t.Errorf("Dana's own setting left %s", name)
		}
	}
}

// The `ur` of a release that installs into every harness with a disclosure.
func userFlLaterUr(t *testing.T) string {
	t.Helper()
	return inst1ReleaseUr(t, "Antigravity, Gemini CLI and Copilot CLI join ur install at a later release",
		&computetest.FakeReleaseUrArgs{Harnesses: []string{inst1Claude, inst1Codex, inst1Grok, "agy", "gemini", "copilot"}})
}

// `ur install <name>` says who reads what the harness reads through ur, above
// its question, and touches nothing of Dana's before her y.
func TestE2eUserFl7(t *testing.T) {
	readers := readUserFlReaders(t)
	if readers[inst1Claude].line() != userFlClaudeReaders || readers[inst1Codex].line() != userFlCodexReaders ||
		readers[inst1Grok].readers != "SpaceXSI, and for another company's model, that company" {
		t.Fatalf("the disclosures name other readers than the install's lines: %+v, %+v, %+v", readers[inst1Claude], readers[inst1Codex], readers[inst1Grok])
	}
	later := userFlLaterUr(t)
	home := &computetest.FakeHomeArgs{Harnesses: append(inst1Harnesses(inst1Claude, inst1Codex, inst1Grok),
		&computetest.FakeHomeHarness{Name: "agy", Form: computetest.FakeHomeNative, Version: "1.0.4", Configured: true},
		&computetest.FakeHomeHarness{Name: "gemini", Form: computetest.FakeHomeNpm, Version: "0.61.0", Configured: true},
		&computetest.FakeHomeHarness{Name: "copilot", Form: computetest.FakeHomeNpm, Version: "1.4.2", Configured: true},
	)}
	runInst1(t, "FL-7", home, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		untouched := laptop.Files(t)
		sealed := []string{}
		requireUnchanged := func(before map[string]string, when string) {
			t.Helper()
			if changed := laptop.Changed(t, before); len(changed) != 0 {
				t.Fatalf("%s: ur wrote %v", when, changed)
			}
			laptop.CheckSealed(t, slices.Clone(sealed)...)
		}

		// Opens one install and reads down to its question, where nothing may have been written.
		ask := func(release *inst1Laptop, binary string) *inst1Terminal {
			t.Helper()
			before := laptop.Files(t)
			terminal := release.Terminal(ctx, t, "install", binary)
			text := terminal.Shown("[y/N] ")
			line := "\n" + readers[binary].line() + "\n"
			diff, notice, question := strings.LastIndex(text, "\n+++ b"), strings.Index(text, line), strings.Index(text, "write these changes to "+binary+"'s files")
			if diff < 0 || notice < diff || question < notice || strings.Count(text, line) != 1 || strings.Count(text, userFlReadsThrough) != 1 {
				t.Fatalf("ur install %s put its reader line at %d, its diff at %d and its question at %d:\n%s", binary, notice, diff, question, text)
			}
			requireUnchanged(before, "ur install "+binary+" at its question")
			return terminal
		}
		decline := func(release *inst1Laptop, binary string) {
			t.Helper()
			before := laptop.Files(t)
			terminal := ask(release, binary)
			terminal.Answer("n")
			if text := terminal.Exit(0); !strings.Contains(text, "nothing written") {
				t.Fatalf("ur install %s after Dana's n: %s", binary, text)
			}
			requireUnchanged(before, "ur install "+binary+" after Dana's n")
		}
		// A window closed at the question leaves nothing half written, and the next install asks from the start.
		cut := []string{inst1Claude, inst1Grok, inst1Codex}[world.Run.Seed%3]
		closeWindow := func(binary string) {
			t.Helper()
			if binary != cut {
				return
			}
			before := laptop.Files(t)
			terminal := ask(laptop, binary)
			if err := terminal.command.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			terminal.End()
			requireUnchanged(before, "ur install "+binary+" closed at its question")
		}

		// steps 1 and 2
		for _, binary := range []string{inst1Claude, inst1Grok} {
			closeWindow(binary)
			terminal := ask(laptop, binary)
			terminal.Answer("y")
			if text := terminal.Exit(0); !strings.Contains(text, "installed in "+binary+"; its config is sealed as ") {
				t.Fatalf("ur install %s after Dana's y: %s", binary, text)
			}
			sealed = append(sealed, binary)
			requireUserFlInstalled(t, laptop, untouched, sealed...)
		}

		// step 3, and the line again at the next install
		closeWindow(inst1Codex)
		for range 2 {
			decline(laptop, inst1Codex)
		}

		// Without a terminal nobody can say yes.
		before := laptop.Files(t)
		stdout, stderr, status := laptop.Script(ctx, t, "install", inst1Codex)
		if status == 0 || !strings.Contains(stderr, "Use --yes to approve without a terminal") || !strings.Contains(stdout, readers[inst1Codex].line()+"\n") {
			t.Fatalf("ur install codex with no terminal exited %d:\n%s\n%s", status, stdout, stderr)
		}
		requireUnchanged(before, "ur install codex with no terminal")

		// The rest join ur install each at its own release. Until then ur refuses it by name.
		for _, binary := range []string{"agy", "gemini", "copilot"} {
			release := laptop
			if !slices.Contains(mcp.HarnessNames(), binary) {
				if _, stderr, status := laptop.Script(ctx, t, "install", binary); status == 0 || !strings.Contains(stderr, "conformance run") {
					t.Fatalf("ur install %s before its release exited %d: %s", binary, status, stderr)
				}
				requireUnchanged(before, "ur install "+binary+" before its release")
				release = laptop.Running(later)
			}
			decline(release, binary)
			world.Closing.Screens().Says("laptop", "ur install", readers[binary].line())
		}
		requireUserFlInstalled(t, laptop, untouched, sealed...)

		// What Dana said yes to works: her Claude Code reads through ur, and her phone has the session.
		disturbed := world.Disturb(t)
		script := world.NewScript(inst1Claude)
		laptop.Session(ctx, t, inst1Claude, script)
		world.AwaitRun(ctx, t, inst1Claude, script)
		disturbed()
	})
}

// The checklist's one preview names the company behind each harness Dana
// picked and no other, above the one question that covers them all, and says
// under each line what TEE only keeps from it.
func TestE2eUserFl8(t *testing.T) {
	readers := readUserFlReaders(t)
	const gemini = "gemini"
	home := &computetest.FakeHomeArgs{Harnesses: append(inst1Harnesses(inst1Claude, inst1Codex),
		&computetest.FakeHomeHarness{Name: gemini, Form: computetest.FakeHomeNpm, Version: "0.61.0", Configured: true})}
	runInst1(t, "FL-8", home, userFlLaterUr(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		picked := []string{inst1Claude, inst1Codex}
		found := append(slices.Clone(picked), gemini)
		untouched := laptop.Files(t)
		const question = "Write these changes to 2 harnesses' files and seal them? [y/N] "
		// Each picked harness's line once, with the TEE only line under it
		// where that holds, in the order the files are shown.
		check := func(text string, teeOnly bool, picked ...string) {
			t.Helper()
			previous := 0
			for _, binary := range picked {
				line := "\n" + readers[binary].line() + "\n"
				if teeOnly {
					line += userFlNoneOfThem + binary + " --gateway\n"
				}
				at := strings.Index(text, line)
				if at <= previous || strings.LastIndex(text[:at], "\n+") < previous {
					t.Fatalf("%s's files and lines are not in their place with TEE only %t:\n%s", binary, teeOnly, text)
				}
				previous = at
			}
			floors := 0
			if teeOnly {
				floors = len(picked)
			}
			if strings.Count(text, userFlReadsThrough) != len(picked) || strings.Count(text, "With Not private off") != floors {
				t.Fatalf("the preview has %d reader lines and %d TEE only lines for %v:\n%s",
					strings.Count(text, userFlReadsThrough), strings.Count(text, "With Not private off"), picked, text)
			}
		}
		// Unchecks Gemini CLI in the open checklist and reads down to the one question.
		pick := func(terminal *inst1Terminal, teeOnly bool) {
			t.Helper()
			terminal.AwaitChecklist(found...)
			terminal.PressTo(inst1KeyDown, inst1Codex, found...)
			terminal.PressTo(inst1KeyDown, gemini, found...)
			terminal.PressTo(inst1KeySpace, gemini, picked...)
			terminal.Press(inst1KeyEnter)
			check(terminal.Shown(question), teeOnly, picked...)
			laptop.CheckNothingWritten(t, untouched)
		}
		decline := func(terminal *inst1Terminal) {
			t.Helper()
			terminal.Answer("n")
			if text := terminal.Exit(0); !strings.HasSuffix(text, "Nothing set up; nothing written.\n") || strings.Contains(text, "[y/N]") {
				t.Fatalf("a declined checklist said %q", text)
			}
			laptop.CheckNothingWritten(t, untouched)
		}
		// Dana's own switch, in her terminal, which each of her devices then holds.
		setTeeOnly := func(value string, want sidecar.ComputeModelRule) {
			t.Helper()
			terminal := laptop.Terminal(ctx, t, "models", "set", "--tee-only="+value)
			terminal.Await("set the models key? [y/N] ")
			terminal.Answer("y")
			terminal.Exit(0)
			rule, err := world.Phone.app.Core().McpModelFloor(ctx, sidecar.Id(world.Network.NetworkId))
			if err != nil || rule != want {
				t.Fatalf("after --tee-only=%s her phone holds the rule %q, not %q: %v", value, rule, want, err)
			}
		}

		// steps 1 and 2, by the checklist's keys and by its numbered form
		terminal := laptop.Terminal(ctx, t, "install")
		pick(terminal, false)
		decline(terminal)
		terminal = laptop.With("TERM=dumb").Terminal(ctx, t, "install")
		terminal.Await("row numbers to select, or 0 for none: ")
		terminal.Answer("1 2")
		check(terminal.Shown(question), false, picked...)
		decline(terminal)

		// step 3
		setTeeOnly("on", sidecar.ComputeModelRuleTeeOnly)
		terminal = laptop.Terminal(ctx, t, "install")
		pick(terminal, true)
		decline(terminal)

		// A dry run prints the lines and writes nothing.
		for _, names := range [][]string{picked, {inst1Codex}} {
			stdout, stderr, status := laptop.Script(ctx, t, slices.Concat([]string{"install"}, names, []string{"--dry-run"})...)
			if status != 0 {
				t.Fatalf("ur install %v --dry-run exited %d: %s", names, status, stderr)
			}
			check(stdout, true, names...)
			laptop.CheckNothingWritten(t, untouched)
		}

		// step 4
		stdout, stderr, status := laptop.Script(ctx, t, "install", inst1Codex, "--yes")
		if status != 0 {
			t.Fatalf("ur install codex --yes exited %d: %s", status, stderr)
		}
		check(stdout, true, inst1Codex)
		if done := strings.Index(stdout, "installed in codex; its config is sealed as "); done < strings.Index(stdout, userFlNoneOfThem) {
			t.Fatalf("ur install codex --yes wrote before it said who reads:\n%s", stdout)
		}
		requireUserFlInstalled(t, laptop, untouched, inst1Codex)
		laptop.Uninstall(ctx, t, inst1Codex)

		// Also: ur setup's second step is the same checklist, and her y to its one question covers both.
		untouched = laptop.Files(t)
		terminal = laptop.Terminal(ctx, t, "setup")
		if first := terminal.Shown(inst8StepTwo); !strings.HasSuffix(first, inst9Skipped(ctx, t, world.userVariantWorld)+strings.ReplaceAll(inst8StepTwo, "\r\n", "\n")) {
			t.Fatalf("ur setup did not go on to its second step: %q", first)
		}
		pick(terminal, true)
		terminal.Answer("y")
		if text := terminal.Exit(0); strings.Contains(text, "[y/N]") {
			t.Fatalf("one yes did not cover both harnesses: %s", text)
		}
		requireUserFlInstalled(t, laptop, untouched, picked...)
		for _, binary := range picked {
			world.Closing.Screens().Says("laptop", "ur setup", readers[binary].line(), userFlNoneOfThem+binary+" --gateway")
		}

		// What she set up works once the switch is off again.
		setTeeOnly("off", "")
		disturbed := world.Disturb(t)
		script := world.NewScript(inst1Claude)
		laptop.Session(ctx, t, inst1Claude, script)
		world.AwaitRun(ctx, t, inst1Claude, script)
		disturbed()
	})
}
