//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-12: `ur uninstall --project` in one of Dana's repositories, beside another that keeps its install and one whose
// folder is gone.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/mcp"
)

// How a test names the seal of the install in Dana's own home.
const inst12Own = "Dana's own"

// Runs git in one of Dana's repositories, with none of the machine's own settings.
func inst12Git(ctx context.Context, t testing.TB, folder string, arguments ...string) string {
	t.Helper()
	command := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=Dana", "-c", "user.email=dana@mail.example", "-c", "init.defaultBranch=main"}, arguments...)...)
	command.Dir = folder
	command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + folder, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", arguments, folder, err, output)
	}
	return string(output)
}

// A repository of Dana's with its network's name and the team's own Claude Code settings committed.
func inst12Repository(ctx context.Context, t testing.TB, laptop *inst7Laptop, label, name string) string {
	t.Helper()
	folder := laptop.project(t, name)
	for path, content := range map[string]string{
		".ur":                   "network = \"" + label + "\"\n",
		".mcp.json":             "{\n  \"mcpServers\": {\n    \"tickets\": {\"command\": \"tickets-mcp\", \"args\": [\"" + name + "\"]}\n  }\n}\n",
		".claude/settings.json": "{\n    \"permissions\": { \"allow\": [\"Bash(make test)\"] }\n}\n",
		"README.md":             "# " + name + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(folder, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inst12Git(ctx, t, folder, "init", "--quiet")
	inst12Git(ctx, t, folder, "add", "--all")
	inst12Git(ctx, t, folder, "commit", "--quiet", "--message", "Start "+name)
	return folder
}

// Dana installs into a harness she names, and agrees to its one preview.
func (self *inst7Laptop) install(ctx context.Context, t testing.TB, arguments ...string) {
	t.Helper()
	terminal := self.Terminal(ctx, t, append([]string{"install"}, arguments...)...)
	terminal.Await(inst7YesOrNo)
	terminal.Answer("y")
	if words := terminal.Finish(); !strings.Contains(words, "; its config is sealed as ") {
		t.Fatalf("ur install %v: %q", arguments, words)
	}
}

// One yes takes ur out of the project Dana stands in and drops the record of the one whose folder is gone. The other
// project and her own install stay, and her own still records in the project she took ur out of. Without --project it
// is the other way round: her own install goes, and the projects are only listed.
func TestE2eUserInst12(t *testing.T) {
	runInst7World(t, "INST-12", func(ctx context.Context, t testing.TB, world *inst7World) {
		laptop := world.newLaptop(t, inst7Claude())
		laptop.login(ctx, t)
		laptop.install(ctx, t, "claude")
		// .ur names a network by its label or alias, never by its id
		label := inst7Label(ctx, t, world.userVariantWorld)
		folders := map[string]string{}
		for _, name := range []string{"billing-api", "site", "old-shop"} {
			folders[name] = inst12Repository(ctx, t, laptop, label, name)
			laptop.in(folders[name]).install(ctx, t, "claude", "--project")
			if changed := inst12Git(ctx, t, folders[name], "status", "--porcelain"); !strings.Contains(changed, " M .mcp.json") || !strings.Contains(changed, " M .claude/settings.json") || strings.Contains(changed, ".ur") {
				t.Fatalf("installing in %s left git status:\n%s", name, changed)
			}
		}
		if err := os.RemoveAll(folders["old-shop"]); err != nil {
			t.Fatal(err)
		}
		inSite := laptop.in(folders["site"])
		ofSite := func(path string) bool {
			return strings.Contains(path, "/src/site/")
		}
		before := laptop.harnessFiles(t)
		// where Dana's own Claude Code sends its model calls, which no project's install names
		telemetry := filepath.Join("ur", "s5", "harness", inst7Telemetry+".json")
		// whose install each seal holds: Dana's own, or a project's by its name
		seals := func(files map[string]string) []string {
			t.Helper()
			found := []string{}
			for path, content := range files {
				if filepath.Dir(path) != filepath.Join("ur", "s5", "harness") || !strings.HasSuffix(path, ".json") || path == telemetry {
					continue
				}
				seal := &mcp.HarnessSeal{}
				if err := json.Unmarshal([]byte(content), seal); err != nil {
					t.Fatalf("read the seal %s: %v", path, err)
				}
				if seal.ProjectDirectory == "" {
					found = append(found, inst12Own)
				} else {
					found = append(found, filepath.Base(seal.ProjectDirectory))
				}
			}
			slices.Sort(found)
			return found
		}
		if held := seals(before); !slices.Equal(held, []string{inst12Own, "billing-api", "old-shop", "site"}) {
			t.Fatalf("four installs left the seals of %q", held)
		}

		// 1. The checklist: this project and the one that is gone, with the other project's command under it.
		terminal := inSite.Terminal(ctx, t, "uninstall", "--project")
		checklist, preview := inSite.approveChecklist(t, terminal)
		for _, says := range []string{
			"[x] claude   ~/src/site/.mcp.json, ~/src/site/.claude/settings.json",
			"[x] claude   " + folders["old-shop"] + " · project gone, drop only its install metadata",
			"In projects, left as they are (committed files your team may share):",
			"  ~/src/billing-api  claude  cd ~/src/billing-api && ur uninstall --project\r\n",
		} {
			if !strings.Contains(checklist, says) {
				t.Fatalf("the checklist does not say %q: %q", says, checklist)
			}
		}
		if strings.Count(checklist, "[x]") != 2 || strings.Contains(checklist, "[ ]") {
			t.Fatalf("the checklist offers other rows than the two: %q", checklist)
		}

		// 2. One preview and one yes.
		for _, says := range []string{"kept: .ur names this project's network", "gone, drop only its install metadata"} {
			if !strings.Contains(preview, says) {
				t.Fatalf("the preview does not say %q: %q", says, preview)
			}
		}
		if strings.Contains(preview, "billing-api") {
			t.Fatalf("the preview names the project that stays: %q", preview)
		}
		words := terminal.Finish()
		if strings.Count(words, "removed ur's Claude Code project install for this instance") != 2 {
			t.Fatalf("the two removals are not both named: %q", words)
		}
		laptop.showed("ur uninstall --project", checklist+preview+words, "removed ur's Claude Code project install for this instance", "cd ~/src/billing-api && ur uninstall --project")
		if status := inst12Git(ctx, t, folders["site"], "status", "--porcelain", "--ignored"); status != "" {
			t.Fatalf("site is not as Dana committed it:\n%s", status)
		}

		// 3. Nothing outside the project changed but ur's own records of the two installs.
		after := laptop.harnessFiles(t)
		for _, path := range inst7Changed(before, after) {
			if _, kept := after[path]; !ofSite(path) && (kept || !strings.HasPrefix(path, filepath.Join("ur", "s5", "harness")+"/")) {
				t.Errorf("ur uninstall --project changed %s", path)
			}
		}
		if left := seals(after); !slices.Equal(left, []string{inst12Own, "billing-api"}) {
			t.Fatalf("the seals left are of %q, not of Dana's own install and billing-api's", left)
		}

		// Her own install still records, in the project she took ur out of.
		disturbed := world.disturbRecord(t)
		session := laptop.open(ctx, t, userFlClaude, "dana-site-session", folders["site"])
		prompt := "Fix the footer. " + world.privacy.Canary("what Dana asked in site")
		session.prompt(t, prompt)
		session.finish(t)
		session.close(t)
		world.awaitRun(ctx, t, laptop, session.sessionId, func(run *inst7Run) error {
			if !slices.Contains(run.prompts, prompt) {
				return fmt.Errorf("the run holds the prompts %q", run.prompts)
			}
			if run.configChanged {
				t.Fatal("taking a project's install out reads as a changed config of Dana's own")
			}
			return nil
		})
		disturbed()

		// Also: without --project, the project's install is listed and left, and Dana's own goes.
		inSite.install(ctx, t, "claude", "--project")
		before = laptop.harnessFiles(t)
		terminal = inSite.Terminal(ctx, t, "uninstall")
		checklist, _ = inSite.approveChecklist(t, terminal)
		terminal.Finish()
		if strings.Count(checklist, "[x]") != 1 || !strings.Contains(checklist, "  ~/src/site  claude  cd ~/src/site && ur uninstall --project\r\n") {
			t.Fatalf("ur uninstall in site does not list site's install under the checklist: %q", checklist)
		}
		after = laptop.harnessFiles(t)
		for _, path := range inst7Changed(before, after) {
			if strings.Contains(path, "/src/") {
				t.Errorf("ur uninstall changed %s of a project", path)
			}
		}
		if left := seals(after); !slices.Equal(left, []string{"billing-api", "site"}) {
			t.Fatalf("the seals left are of %q, not of the two projects", left)
		}
		if _, kept := after[telemetry]; kept || before[telemetry] == "" {
			t.Errorf("Claude Code's model calls had a place before %q, and Dana's uninstall kept it: %v", before[telemetry], kept)
		}
	})
}
