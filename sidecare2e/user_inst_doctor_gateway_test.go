//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// INST-23's Codex on the gateway: an ur that has moved since set it up, and its token command names the old place. ur
// doctor writes the entries again, and a Codex call through the gateway is recorded. It has a laptop of INST-7's, since
// the daemon of a release takes only the published compute policy, which no provider here is in; the unit, the app and
// the extension are TestE2eUserInst23's.
func TestE2eUserInst23Gateway(t *testing.T) {
	runInst7Gateway(t, "INST-23-gateway", func(ctx context.Context, t testing.TB, world *inst7Gateway) {
		laptop, running := world.laptop, world.laptop.device.Sidecar()
		disclosure := userDirectDisclosureView(t, ctx, running, 2, 0)
		if output, err := answerUserCliPrompt(t, laptop.cli.command(ctx, laptop.cli.executable, "disclosures", "ack", directFixtureDisclosure),
			strings.TrimSpace(disclosure.TerminalText()), `type "I understand"`, sidecar.HarnessDisclosureAcknowledgment, func() {}); err != nil {
			t.Fatalf("acknowledge the provider's disclosure: %q, %v", output, err)
		}
		laptop.cli.setModels(t, ctx, "--harness="+userFlCodex, "--tier=model", cacheStackBreakpointModel)

		codex := func() map[string]string {
			files := map[string]string{}
			for _, name := range []string{"config.toml", "ur.config.toml", "hooks.json"} {
				data, err := os.ReadFile(filepath.Join(laptop.cli.home, ".codex", name))
				if err != nil {
					t.Fatal(err)
				}
				files[name] = string(data)
			}
			return files
		}
		old := *laptop.cli
		old.executable = filepath.Join(filepath.Dir(laptop.project), "old", "ur")
		if err := os.MkdirAll(filepath.Dir(old.executable), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := inst7Copy(laptop.cli.executable, old.executable); err != nil {
			t.Fatal(err)
		}
		before := *laptop
		before.cli = &old
		before.install(t, ctx, userFlCodex, "--gateway")
		// the same entries with the path of the ur Dana has now are what doctor has to write
		healthy := codex()
		for name, content := range healthy {
			healthy[name] = strings.ReplaceAll(content, old.executable, laptop.cli.executable)
		}
		if named := strings.Count(codex()["ur.config.toml"]+codex()["config.toml"], old.executable); named < 2 {
			t.Fatalf("the old ur's install names it %d times, want its server and its token command", named)
		}
		if err := os.Remove(old.executable); err != nil {
			t.Fatal(err)
		}

		// This laptop has no unit and no release's install, which doctor says too. One yes covers what it can fix.
		wrong := "codex: ur's hooks and token command name " + old.executable + ", which is gone, not " + laptop.cli.executable
		commandCtx, cancel := context.WithTimeout(ctx, inst7CommandTimeout)
		defer cancel()
		ended := laptop.cli.converse(commandCtx, []userFlAnswer{{question: "Apply th", reply: "y"}}, "doctor")
		screen := strings.ReplaceAll(ended.output, "\r\n", "\n")
		t.Logf("ur doctor: %v\n%s", ended.err, screen)
		for _, line := range []string{"✗ " + wrong, "✓ Fixed " + wrong} {
			if !strings.Contains(screen, "\n  "+line+"\n") {
				t.Fatalf("ur doctor does not say %q:\n%s", line, screen)
			}
		}
		if now := codex(); now["config.toml"] != healthy["config.toml"] || now["ur.config.toml"] != healthy["ur.config.toml"] || now["hooks.json"] != healthy["hooks.json"] {
			t.Fatalf("doctor's Codex is not ur install's: %q", inst7Changed(healthy, now))
		}
		if status := laptop.cli.status(t, ctx); !status.Listener.Serving || len(status.Grants.Grants) != 1 {
			t.Fatalf("the fix changed Codex's grant: %+v", status)
		}

		world.converseThroughGateway(t, ctx, userFlCodex, "dana-codex", "Fix the footer.", "codex", "--profile", "ur")
		world.requireCalls(t, ctx, map[string]string{"dana-codex": cacheStackBreakpointModel})
		world.requireCharged(t, ctx)
	})
}
