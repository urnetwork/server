//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-4 is the conformance run of Grok Build's TUI (DESIGN-COMPUTE §38.6, D-INST-19). The tree keeps the TUI's entries
// off until a release turns them on, so the laptop's `ur` is a test release's with that one switch on, its daemon too.
package sidecare2e

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// INST-4: `ur install grok` writes the TUI's own entries beside the Agents Window's, and a TUI session, which also runs
// the hooks of Claude Code's and Cursor's files, is recorded once, as grok's.
func TestE2eUserInst4(t *testing.T) {
	binary := inst1ReleaseUr(t, "the entries of Grok Build's TUI need the ur of a release that turned them on", &computetest.FakeReleaseUrArgs{GrokTui: true})
	runInst1(t, "INST-4", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Grok)}, binary, func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		own := "# " + world.Secret("a comment in Grok's settings") + "\n[ui]\ntheme = \"dark\"   # easier at night\n\n[mcp_servers.tickets]\ncommand = \"/opt/tickets/bin/serve\"\n"
		laptop.Write(t, ".grok/config.toml", own)
		laptop.Install(ctx, t, inst1Claude)
		before := laptop.Files(t)
		files := []string{".cursor/hooks.json", ".cursor/mcp.json", ".grok/config.toml", ".grok/hooks/ur.json"}

		// step 1
		terminal := laptop.Terminal(ctx, t, "install", inst1Grok)
		preview := terminal.Shown("[y/N] ")
		for _, file := range files {
			if strings.Count(preview, "+++ b"+laptop.Path(file)+"\n") != 1 {
				t.Errorf("the preview does not hold %s: %s", file, preview)
			}
		}
		if !strings.Contains(preview, "--- /dev/null\n+++ b"+laptop.Path(".grok/hooks/ur.json")+"\n") {
			t.Errorf("the preview does not say the TUI's hooks are a new file: %s", preview)
		}
		if !strings.Contains(preview, "\n+[mcp_servers.ur]\n") {
			t.Errorf("the preview does not hold the TUI's server: %s", preview)
		}
		if changed := laptop.Changed(t, before); len(changed) != 0 {
			t.Fatalf("ur wrote before the approval: %v", changed)
		}

		// step 2
		terminal.Answer("y")
		terminal.Exit(0)
		seals := laptop.CheckSealed(t, inst1Claude, inst1Grok)
		if sealed := laptop.SealedFiles(t, seals[inst1Grok]); !slices.Equal(sealed, files) || seals[inst1Grok].Locations.GrokDirectory != laptop.Path(".grok") {
			t.Fatalf("grok's seal names %v, in %+v", sealed, seals[inst1Grok].Locations)
		}
		laptop.CheckConfig(ctx, t, inst1Grok, false)
		held := laptop.Read(t, ".grok/config.toml")
		above, below, found := strings.Cut(held, own)
		foreign := slices.ContainsFunc(strings.Split(below, "\n"), func(line string) bool {
			return strings.HasPrefix(line, "[") && !strings.HasPrefix(line, "[mcp_servers.ur")
		})
		if !found || strings.TrimSpace(above) != "" || !strings.HasPrefix(strings.TrimSpace(below), "[mcp_servers.ur]") || foreign {
			t.Fatalf("something but ur's server changed in the TUI's settings: %s", held)
		}

		// step 3: the TUI takes its server from its own file and runs the hooks of all three. Its call writes a note, so the
		// record tells which run its MCP session is bound to, and its run holds the events of the TUI's own hooks alone
		disturbed := world.Disturb(t)
		checkTui := func(laptop *inst1Laptop, folder string) {
			t.Helper()
			script := world.NewNoteScript("tui")
			script.events = []string{}
			report := laptop.Session(ctx, t, inst1Grok, script)
			ran := map[string]bool{}
			for _, hook := range report.Hooks {
				ran[hook.File] = true
				if hook.File == filepath.Join(folder, "hooks", "ur.json") && hook.Event != "afterMCPExecution" {
					script.events = append(script.events, hook.Event)
				}
			}
			if report.Server != filepath.Join(folder, "config.toml") || !ran[filepath.Join(folder, "hooks", "ur.json")] ||
				!ran[laptop.Path(".claude/settings.json")] || !ran[laptop.Path(".cursor/hooks.json")] {
				t.Fatalf("the TUI did not load what a TUI loads: %+v", report)
			}
			world.AwaitRun(ctx, t, inst1Grok, script)
		}
		checkTui(laptop, laptop.Path(".grok"))

		// step 4
		script := world.NewScript("agents window")
		laptop.Session(ctx, t, inst1Window, script)
		world.AwaitRun(ctx, t, inst1Grok, script)
		disturbed()

		// also: GROK_HOME moves the TUI's entries, and the seal names its folder
		laptop.Uninstall(ctx, t, inst1Grok)
		if held := laptop.Read(t, ".grok/config.toml"); held != own {
			t.Fatalf("ur uninstall did not leave the TUI's settings as they were: %s", held)
		}
		moved := laptop.With("GROK_HOME=" + laptop.Path("work/grok-home"))
		moved.Install(ctx, t, inst1Grok)
		files = []string{".cursor/hooks.json", ".cursor/mcp.json", "work/grok-home/config.toml", "work/grok-home/hooks/ur.json"}
		seal := moved.CheckSealed(t, inst1Claude, inst1Grok)[inst1Grok]
		if sealed := moved.SealedFiles(t, seal); !slices.Equal(sealed, files) || seal.Locations.GrokDirectory != laptop.Path("work/grok-home") {
			t.Fatalf("with GROK_HOME grok's seal names %v, in %+v", sealed, seal.Locations)
		}
		if held := laptop.Read(t, ".grok/config.toml"); held != own {
			t.Fatalf("with GROK_HOME set ur wrote in ~/.grok: %s", held)
		}
		checkTui(moved, laptop.Path("work/grok-home"))
	})
}
