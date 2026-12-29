//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One harness set up by the actual `ur install` in a home and a project of its own, for the cases that drive its hooks
// themselves (HUMAN-6, DEC-8 and the gateway's). REC-6's own laptop is user_record_harnesses_test.go's.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

// A real installation in a separate home and project, with its hook and relay argv.
type userRecordHarnessInstall struct {
	harness   *userRecordHarness
	adapter   string
	label     string
	skillPath string
}

// The test's view of the installed command hook and the Claude ask rules.
type userRecordHarnessHookConfig struct {
	Hooks map[string][]struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"hooks"`
	} `json:"hooks"`
	Permissions struct {
		Ask []string `json:"ask"`
	} `json:"permissions"`
}

// Installs through the actual CLI and checks the planner's precise file footprint.
func installUserRecordHarness(ctx, lifetime context.Context, t testing.TB, executable, git string, laptop *sidecart3.T3Device,
	adapter string, project bool) *userRecordHarnessInstall {
	t.Helper()
	scope := "user"
	if project {
		scope = "project"
	}
	label := adapter + "-" + scope
	directory := newUserRestoreWorktree(ctx, t, git, map[string]string{"personal.txt": "Dana's separate project notes.\n"})
	harness := newUserRecordHarness(lifetime, t, executable, directory, git, laptop)
	root := harness.cli.home
	installArgs := &mcp.HarnessInstallArgs{
		Harness: adapter, Agent: label, Instance: harness.cli.instance, Home: harness.cli.home, UrPath: executable,
		StateDirectory: filepath.Join(filepath.Dir(harness.cli.home), "state", "ur", harness.cli.instance),
		Ingest:         sidecar.DefaultSidecarSettings().Ingest,
	}
	installArgs.SetSkills(sidecar.DefaultSidecarSettings())
	args := []string{"install", adapter, "--agent=" + label}
	if project {
		root = directory
		installArgs.ProjectDirectory = directory
		args = append(args, "--project")
	}
	hookPath, relayPath, skillDirectory := userRecordHarnessPaths(adapter, root, project)
	if err := os.MkdirAll(skillDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	const personal = "dana-personal-model"
	if adapter == "claude" {
		userRestoreWriteFile(t, filepath.Dir(hookPath), filepath.Base(hookPath), `{"model":"`+personal+`"}`+"\n")
		userRestoreWriteFile(t, filepath.Dir(relayPath), filepath.Base(relayPath), `{"mcpServers":{"personal":{"type":"stdio","command":"/usr/bin/false"}}}`+"\n")
	} else {
		userRestoreWriteFile(t, filepath.Dir(relayPath), filepath.Base(relayPath), "model = \""+personal+"\"\n\n[mcp_servers.personal]\ncommand = \"/usr/bin/false\"\n")
	}
	before := snapshotUserRecordHarnessFiles(t, harness)
	plan, err := mcp.PlanHarnessInstall(installArgs)
	if err != nil {
		t.Fatalf("plan %s install: %v", label, err)
	}
	if !maps.Equal(before, snapshotUserRecordHarnessFiles(t, harness)) {
		t.Fatalf("%s changed a file before the install was confirmed", label)
	}
	want := maps.Clone(before)
	for _, file := range plan.Files {
		want[file.Path] = userRecordHarnessFile{mode: file.Mode, bytes: string(file.After)}
	}
	// The project cwd selects the shipped --project plan.
	cli := *harness.cli
	cli.home = directory
	cli.confirm(t, ctx, "write these changes", args...)
	if installed := snapshotUserRecordHarnessFiles(t, harness); !maps.Equal(want, installed) {
		t.Fatalf("%s did not apply exactly the planned project and home edits:\n%s", label, userRecordHarnessDifference(want, installed))
	}
	if !strings.Contains(want[relayPath].bytes, "/usr/bin/false") || adapter == "claude" &&
		!strings.Contains(want[hookPath].bytes, personal) || adapter == "codex" && !strings.Contains(want[relayPath].bytes, personal) {
		t.Fatalf("%s discarded Dana's existing settings", label)
	}
	seals, unreadable, err := mcp.ReadHarnessSeals(installArgs.StateDirectory, installArgs.Ingest.HarnessConfigByteCount)
	if err != nil || unreadable != 0 || len(seals) != 1 {
		t.Fatalf("%s did not leave a single readable config seal: %v", label, err)
	}
	cmd := cli.command(ctx, executable, args...)
	output, err := runUserCliWithoutTty(cmd)
	if err != nil || !bytes.Contains(output, []byte("nothing to change")) || !maps.Equal(want, snapshotUserRecordHarnessFiles(t, harness)) {
		t.Fatalf("%s did not preserve its config on reinstallation: %v", label, err)
	}

	var hooks userRecordHarnessHookConfig
	if err := json.Unmarshal([]byte(want[hookPath].bytes), &hooks); err != nil {
		t.Fatalf("decode the installed %s hooks: %v", label, err)
	}
	argv := []string{"mcp", "--harness", adapter, "--agent", label, "--instance", harness.cli.instance}
	harness.config = userRecordInstalledConfig{relay: executable, relayArgs: argv, hookCommands: map[string]string{}}
	checkUserRecordHarnessRelay(t, adapter, label, executable, argv, want[relayPath].bytes, hooks.Permissions.Ask)
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PermissionRequest", "PreToolUse", "PostToolUse", "SessionEnd"} {
		groups := hooks.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 || (event == "PermissionRequest" && (groups[0].Matcher != "*" || groups[0].Hooks[0].Timeout <= 0)) {
			t.Fatalf("%s has no complete %s command hook", label, event)
		}
		harness.config.hookCommands[event] = groups[0].Hooks[0].Command
	}
	skillPath := filepath.Join(skillDirectory, "skills", sidecar.SkillName, "SKILL.md")
	wantedSkill, err := sidecar.SkillTextForSet(sidecar.SkillProfileInstalled, sidecar.SkillSet(sidecar.DefaultSidecarSettings()))
	if err != nil || want[skillPath].bytes != wantedSkill {
		t.Fatalf("%s installed a different published skill: %v", label, err)
	}
	// the support skill is there exactly when the release has support on
	offered := slices.ContainsFunc(sidecar.SkillSet(sidecar.DefaultSidecarSettings()), func(skill *sidecar.SidecarSkill) bool { return skill.Name == sidecar.SupportSkillName })
	if _, err := os.Stat(filepath.Join(skillDirectory, "skills", sidecar.SupportSkillName, "SKILL.md")); err != nil && !errors.Is(err, os.ErrNotExist) || (err == nil) != offered {
		t.Fatalf("a release that offers the support skill (%t) left %s with it otherwise: %v", offered, label, err)
	}
	return &userRecordHarnessInstall{harness: harness, adapter: adapter, label: label, skillPath: skillPath}
}

// The shipped file locations under a project or the person's home.
func userRecordHarnessPaths(adapter, root string, project bool) (hooks, relay, skillDirectory string) {
	if adapter == "codex" {
		return filepath.Join(root, ".codex", "hooks.json"), filepath.Join(root, ".codex", "config.toml"), filepath.Join(root, ".agents")
	}
	skillDirectory = filepath.Join(root, ".claude")
	relay = filepath.Join(root, ".claude.json")
	if project {
		relay = filepath.Join(root, ".mcp.json")
	}
	return filepath.Join(skillDirectory, "settings.json"), relay, skillDirectory
}

// Verifies the written argv and every fixed outward ask rule.
func checkUserRecordHarnessRelay(t testing.TB, adapter, label, executable string, argv []string, config string, ask []string) {
	t.Helper()
	if adapter == "claude" {
		var file struct {
			Servers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(config), &file); err != nil || file.Servers["ur"].Command != executable || !slices.Equal(file.Servers["ur"].Args, argv) {
			t.Fatalf("%s installed the wrong MCP command: %v", label, err)
		}
		for _, tool := range mcp.McpOutwardToolNames() {
			if !slices.Contains(ask, "mcp__ur__"+tool) {
				t.Fatalf("%s omitted the ask rule for %s", label, tool)
			}
		}
		return
	}
	quoted := make([]string, 0, len(argv))
	for _, arg := range argv {
		quoted = append(quoted, fmt.Sprintf("%q", arg))
	}
	server := fmt.Sprintf("[mcp_servers.ur]\ncommand = %q\nargs = [%s]", executable, strings.Join(quoted, ", "))
	if !strings.Contains(config, server) {
		t.Fatalf("%s installed the wrong MCP command", label)
	}
	for _, tool := range mcp.McpOutwardToolNames() {
		if !strings.Contains(config, "[mcp_servers.ur.tools."+tool+"]\napproval_mode = \"prompt\"") {
			t.Fatalf("%s omitted the prompt rule for %s", label, tool)
		}
	}
}

// File mode and contents in the isolated home or project.
type userRecordHarnessFile struct {
	mode  fs.FileMode
	bytes string
}

// Captures the complete visible install footprint, including unrelated files.
func snapshotUserRecordHarnessFiles(t testing.TB, harness *userRecordHarness) map[string]userRecordHarnessFile {
	t.Helper()
	files := map[string]userRecordHarnessFile{}
	for _, root := range []string{harness.cli.home, harness.project} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err == nil {
				files[path] = userRecordHarnessFile{mode: info.Mode().Perm(), bytes: string(data)}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// Which files of got are not those of want, a line each, with the first line that differs.
func userRecordHarnessDifference(want map[string]userRecordHarnessFile, got map[string]userRecordHarnessFile) string {
	lines := []string{}
	for path, planned := range want {
		file, ok := got[path]
		if !ok {
			lines = append(lines, path+" is missing")
			continue
		}
		if file == planned {
			continue
		}
		plannedLines, fileLines := strings.Split(planned.bytes, "\n"), strings.Split(file.bytes, "\n")
		i := 0
		for i < min(len(plannedLines), len(fileLines))-1 && plannedLines[i] == fileLines[i] {
			i++
		}
		lines = append(lines, fmt.Sprintf("%s has mode %o, planned %o; line %d reads %q, planned %q", path, file.mode, planned.mode, i+1, fileLines[i], plannedLines[i]))
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			lines = append(lines, path+" was not planned")
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// Drives the configured hook at the recognized event boundary.
func (self *userRecordHarnessInstall) hook(ctx context.Context, t testing.TB, variant, event string, fields map[string]any) {
	t.Helper()
	userBotHarnessScenario{harness: self.adapter}.hook(ctx, t, self.harness, self.label+"-"+variant, event, fields)
}

// A scripted run with its signed-record identity.
type userRecordHarnessRun struct {
	file *sidecar.RunFile
	end  func()
}

// Records the vendor's startup and Dana's prompt.
func (self *userRecordHarnessInstall) open(ctx context.Context, t testing.TB, variant, prompt string) *userRecordHarnessRun {
	t.Helper()
	sessionId := self.label + "-" + variant
	self.harness.writeTranscript(t, sessionId, "Recorded rehearsal fixture.")
	self.hook(ctx, t, variant, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	self.hook(ctx, t, variant, "UserPromptSubmit", map[string]any{"prompt": prompt})
	return &userRecordHarnessRun{file: self.harness.run(ctx, t, sessionId), end: sync.OnceFunc(func() {
		self.hook(ctx, t, variant, "SessionEnd", map[string]any{"reason": "exit"})
	})}
}

// The MCP reply reports a pending one-use approval or the exact committed push.
type userRecordHarnessWriteReply struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	PushId     string `json:"push_id"`
	Version    uint64 `json:"version"`
}
