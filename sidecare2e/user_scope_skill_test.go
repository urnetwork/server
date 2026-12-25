//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SCOPE-6: an installed skill is a plain file, and the MCP entry, the hooks and the ask rules `ur install` wrote are
// sealed (QD-1643). The laptop, its terminal and the recorded harnesses are INST-1's (user_inst_laptop_test.go).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Where each harness of SCOPE-6 reads its skills, below the home.
var scope6SkillFolders = map[string]string{inst1Claude: ".claude/skills/", inst1Codex: ".agents/skills/"}

// The core skill of a harness, which every session loads.
func scope6Skill(harness string) string {
	return scope6SkillFolders[harness] + sidecar.SkillName + "/SKILL.md"
}

// One edit of what `ur install` sealed for a harness: a part of one file, changed as a person changes it by hand.
type scope6Edit struct {
	Harness string
	Entry   string
	File    string
	Change  func(t testing.TB, text string) string
}

// Changes the JSON value of a harness's file.
func scope6Json(change func(root map[string]any) error) func(t testing.TB, text string) string {
	return func(t testing.TB, text string) string {
		t.Helper()
		root := map[string]any{}
		if err := json.Unmarshal([]byte(text), &root); err != nil {
			t.Fatal(err)
		}
		if err := change(root); err != nil {
			t.Fatalf("%v in\n%s", err, text)
		}
		changed, err := json.MarshalIndent(root, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return string(changed) + "\n"
	}
}

// Gives ur's own hook on an event a time limit it was not installed with, and answers whether there was one.
func scope6HookLimit(root map[string]any, event string) error {
	hooks, _ := root["hooks"].(map[string]any)
	groups, _ := hooks[event].([]any)
	for _, group := range groups {
		fields, _ := group.(map[string]any)
		commands, _ := fields["hooks"].([]any)
		for _, command := range commands {
			hook, _ := command.(map[string]any)
			if words, _ := hook["command"].(string); strings.Contains(words, " hook ") {
				hook["timeout"] = 7
				return nil
			}
		}
	}
	return fmt.Errorf("no hook of ur's on %s", event)
}

// One tool of Codex's that asks, in ur's own table of its settings.
var scope6CodexAsk = regexp.MustCompile(`(\[mcp_servers\.ur\.tools\.[^\]]+\]\napproval_mode = )"[a-z]+"`)

// Every sealed entry on its own: the MCP entry, a hook and an ask rule of each harness.
var scope6Edits = []*scope6Edit{
	{Harness: inst1Claude, Entry: "MCP entry", File: ".claude.json", Change: scope6Json(func(root map[string]any) error {
		servers, _ := root["mcpServers"].(map[string]any)
		entry, found := servers["ur"].(map[string]any)
		if !found {
			return fmt.Errorf("no MCP entry of ur's")
		}
		entry["env"] = map[string]any{"EDITED_BY": "dana"}
		return nil
	})},
	{Harness: inst1Claude, Entry: "hook", File: ".claude/settings.json", Change: scope6Json(func(root map[string]any) error {
		return scope6HookLimit(root, "Stop")
	})},
	{Harness: inst1Claude, Entry: "ask rule", File: ".claude/settings.json", Change: scope6Json(func(root map[string]any) error {
		permissions, _ := root["permissions"].(map[string]any)
		rules, _ := permissions["ask"].([]any)
		at := slices.IndexFunc(rules, func(rule any) bool { words, _ := rule.(string); return strings.HasPrefix(words, "mcp__ur__") })
		if at < 0 {
			return fmt.Errorf("no ask rule of ur's")
		}
		permissions["ask"] = slices.Delete(rules, at, at+1)
		return nil
	})},
	{Harness: inst1Codex, Entry: "MCP entry", File: ".codex/config.toml", Change: func(t testing.TB, text string) string {
		return scope6Once(t, text, "[mcp_servers.ur]\n", "[mcp_servers.ur]\nstartup_timeout_sec = 7\n")
	}},
	{Harness: inst1Codex, Entry: "hook", File: ".codex/hooks.json", Change: scope6Json(func(root map[string]any) error {
		return scope6HookLimit(root, "Stop")
	})},
	{Harness: inst1Codex, Entry: "ask rule", File: ".codex/config.toml", Change: func(t testing.TB, text string) string {
		at := scope6CodexAsk.FindStringSubmatchIndex(text)
		if at == nil {
			t.Fatalf("no ask rule of ur's in\n%s", text)
		}
		return text[:at[3]] + `"auto"` + text[at[1]:]
	}},
}

// Text with its one old replaced by new.
func scope6Once(t testing.TB, text string, old string, new string) string {
	t.Helper()
	if strings.Count(text, old) != 1 {
		t.Fatalf("%q is not there once:\n%s", old, text)
	}
	return strings.Replace(text, old, new, 1)
}

// SCOPE-6's laptop with ur in both harnesses, and what the installs sealed.
type scope6Laptop struct {
	*inst1World
	seals map[string]*mcp.HarnessSeal
}

// Installs ur in the harnesses. Dana trusts ur's hooks in Codex, which asks her once for each content of them.
func newScope6Laptop(ctx context.Context, t testing.TB, world *inst1World, harnesses ...string) *scope6Laptop {
	t.Helper()
	world.Laptop.Install(ctx, t, harnesses...)
	self := &scope6Laptop{inst1World: world, seals: world.Laptop.CheckSealed(t, harnesses...)}
	self.trust(ctx, t, harnesses...)
	return self
}

// Has Codex trust the laptop's folder, where it is among harnesses.
func (self *scope6Laptop) trust(ctx context.Context, t testing.TB, harnesses ...string) {
	t.Helper()
	if slices.Contains(harnesses, inst1Codex) {
		self.Laptop.Session(ctx, t, inst1Codex, &inst1Script{Trust: true})
	}
}

// Runs one session and holds its run on the phone: the sealed hash its record names, and whether it is tainted.
func (self *scope6Laptop) check(ctx context.Context, t testing.TB, harness string, what string, tainted bool) {
	t.Helper()
	script := self.NewScript(harness)
	if report := self.Laptop.Session(ctx, t, harness, script); len(report.Skipped) != 0 {
		t.Fatalf("%s, %s: the session skipped the hooks %v", harness, what, report.Skipped)
	}
	run := self.AwaitRun(ctx, t, harness, script)
	if !slices.Equal(run.Configs, []string{self.seals[harness].ConfigSha256}) {
		t.Errorf("%s, %s: the run's record names the configurations %v, not the sealed %s", harness, what, run.Configs, self.seals[harness].ConfigSha256)
	}
	if slices.Contains(run.Gaps, inst1GapConfigChanged) != tainted {
		t.Errorf("%s, %s: the run's gaps are %v, want its configuration changed: %t", harness, what, run.Gaps, tainted)
	}
}

// Installs ur again over what is there, and holds that the seal is the first one.
func (self *scope6Laptop) update(ctx context.Context, t testing.TB, harness string) string {
	t.Helper()
	shown := self.Laptop.Install(ctx, t, harness)
	if seal := self.Laptop.Seals(t)[harness]; seal == nil || seal.ConfigSha256 != self.seals[harness].ConfigSha256 {
		t.Errorf("%s: installing again sealed %+v, not %s", harness, seal, self.seals[harness].ConfigSha256)
	}
	return shown
}

// What `ur status` says of a harness's own skills.
func (self *scope6Laptop) skills(ctx context.Context, t testing.TB, harness string) string {
	t.Helper()
	output, complaints, exit := self.Laptop.Script(ctx, t, "status")
	if exit != 0 {
		t.Fatalf("ur status ended with %d: %s", exit, complaints)
	}
	for line := range strings.Lines(output) {
		if words, ours := strings.CutPrefix(line, "skills:     "+harness+" in your own files"); ours {
			return strings.TrimSpace(words)
		}
	}
	t.Fatalf("ur status has no line of %s's skills:\n%s", harness, output)
	return ""
}

// SCOPE-6: Dana edits the core skill of each harness and her runs stay as trusted as they were, by the same sealed
// configuration; installing again brings the shipped skill back. Then she changes each sealed entry on its own, and
// each time the run says so until ur's entries are back.
func TestE2eUserScope6(t *testing.T) {
	runInst1(t, "SCOPE-6", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Codex)}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		harnesses := []string{inst1Claude, inst1Codex}
		laptop := world.Laptop
		self := newScope6Laptop(ctx, t, world, harnesses...)
		shipped := laptop.Files(t)

		// 1. The text of one skill of each harness, changed and then restored.
		for _, harness := range harnesses {
			skill := scope6Skill(harness)
			text := laptop.Read(t, skill)
			edited := text + "\nAsk me before the big ones. " + world.Secret("a skill of "+harness) + "\n"
			laptop.Write(t, skill, edited)
			if words := self.skills(ctx, t, harness); !strings.Contains(words, "differs from this release ("+sidecar.SkillName+")") {
				t.Errorf("%s: ur status does not name the edited skill: %s", harness, words)
			}
			disturbed := func() {}
			if harness == harnesses[world.Run.Seed%uint64(len(harnesses))] {
				disturbed = world.Disturb(t)
			}
			self.check(ctx, t, harness, "an edited skill", false)
			disturbed()
			if held := laptop.Read(t, skill); held != edited {
				t.Errorf("%s: the daemon wrote over Dana's skill:\n%s", harness, held)
			}
			laptop.CheckConfig(ctx, t, harness, false)

			shown := self.update(ctx, t, harness)
			changed := []string{}
			for line := range strings.Lines(shown) {
				if name, header := strings.CutPrefix(line, "+++ b"); header {
					changed = append(changed, strings.TrimSpace(name))
				}
			}
			if !slices.Equal(changed, []string{laptop.Path(skill)}) || !strings.Contains(shown, "\n-Ask me before the big ones. ") {
				t.Errorf("%s: the update's preview changes %v, not the edited skill alone:\n%s", harness, changed, shown)
			}
			if held := laptop.Read(t, skill); held != text {
				t.Errorf("%s: the update did not restore the shipped skill:\n%s", harness, held)
			}
			if words := self.skills(ctx, t, harness); strings.Contains(words, "changed") || strings.Contains(words, "differs") {
				t.Errorf("%s: ur status still names a changed skill: %s", harness, words)
			}
		}

		// 2. Each sealed entry on its own.
		for _, edit := range scope6Edits {
			before := laptop.Read(t, edit.File)
			laptop.Write(t, edit.File, edit.Change(t, before))
			if edit.Harness == inst1Codex && edit.Entry == "hook" {
				// Codex runs no hook whose content Dana has not trusted since
				self.trust(ctx, t, inst1Codex)
			}
			laptop.CheckConfig(ctx, t, edit.Harness, true)
			self.check(ctx, t, edit.Harness, "an edited "+edit.Entry, true)
			self.update(ctx, t, edit.Harness)
			laptop.CheckConfig(ctx, t, edit.Harness, false)
			if edit.Harness == inst1Codex && edit.Entry == "hook" {
				self.trust(ctx, t, inst1Codex)
			}
		}
		for _, harness := range harnesses {
			self.check(ctx, t, harness, "every entry restored", false)
		}
		for _, name := range laptop.Changed(t, shipped) {
			if strings.HasPrefix(name, scope6SkillFolders[inst1Claude]) || strings.HasPrefix(name, scope6SkillFolders[inst1Codex]) {
				t.Errorf("after the updates %s is not as ur ships it", name)
			}
		}
	})
}

// SCOPE-6's uninstall, on a laptop of its own: the skill Dana edited is named and stays, and everything else of ur's
// goes.
func TestE2eUserScope6Uninstall(t *testing.T) {
	runInst1(t, "SCOPE-6-uninstall", &computetest.FakeHomeArgs{Harnesses: inst1Harnesses(inst1Claude, inst1Codex)}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		own := laptop.Files(t)
		self := newScope6Laptop(ctx, t, world, inst1Claude, inst1Codex)
		disturbed := world.Disturb(t)
		self.check(ctx, t, inst1Claude, "as installed", false)
		disturbed()
		for _, harness := range []string{inst1Claude, inst1Codex} {
			skill := scope6Skill(harness)
			edited := laptop.Read(t, skill) + "\nAsk me before the big ones. " + world.Secret("a kept skill of "+harness) + "\n"
			laptop.Write(t, skill, edited)

			terminal := laptop.Terminal(ctx, t, "uninstall", harness)
			shown := terminal.Shown("[y/N] ")
			if held := laptop.Read(t, skill); held != edited || laptop.Seals(t)[harness] == nil {
				t.Fatalf("%s: ur uninstall changed files before the approval", harness)
			}
			terminal.Answer("y")
			shown += terminal.Exit(0)
			named := []string{}
			for line := range strings.Lines(shown) {
				if words, kept := strings.CutPrefix(line, "keeping edited skill "); kept {
					named = append(named, strings.TrimSpace(words))
				}
			}
			if want := fmt.Sprintf("%q (kept: changed since ur wrote it)", laptop.Path(skill)); !slices.Equal(named, []string{want}) {
				t.Errorf("%s: ur uninstall keeps %q, not %s alone:\n%s", harness, named, want, shown)
			}
			if held := laptop.Read(t, skill); held != edited {
				t.Errorf("%s: ur uninstall changed the edited skill:\n%s", harness, held)
			}
			if laptop.Seals(t)[harness] != nil {
				t.Errorf("%s is still sealed", harness)
			}
		}
		laptop.CheckSealed(t)
		// Codex keeps the trust Dana gave ur's hooks and its sessions, which are its own
		for _, name := range laptop.Changed(t, own) {
			if name == scope6Skill(inst1Claude) || name == scope6Skill(inst1Codex) || name == ".codex/config.toml" || strings.Contains(name, "/sessions/") {
				continue
			}
			t.Errorf("ur uninstall left %s other than Dana had it", name)
		}
		if settings := laptop.Read(t, ".codex/config.toml"); strings.Contains(settings, "[mcp_servers.ur") {
			t.Errorf("ur uninstall left its entry in Codex's settings:\n%s", settings)
		}
	})
}
