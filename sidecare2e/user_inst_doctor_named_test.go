//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-27: which commands name ur doctor, and when.

package sidecare2e

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// What the person runs, as ur.io's page shows it, and what install.sh ends with on Linux.
	userDocInstall     = "curl -fsSL " + computetest.FakeReleaseScriptUrl + "/install.sh | sh"
	userDocInstallDays = "install.sh: ur checks for updates once a day: ur update --daily off turns that off.\n"
	// The line ur status ends with where one of its lines is ur doctor's to look at.
	userDocStatusLine = "ur doctor checks this computer's setup and fixes what it can\n"
)

// Holds that a command that failed says so in lines that each name what fixes it, the last of them ur doctor.
func requireUserDocNamed(t testing.TB, on *userOffComputer, words string, line string) {
	t.Helper()
	if !strings.Contains(words, line) || !strings.Contains(line, "ur doctor") || strings.Count(words, "ur doctor") != 1 {
		t.Errorf("%s: the failure is not %q, naming ur doctor once:\n%s", on.Name, line, words)
	}
}

// install.sh names the ur that hides its own, and hands over to ur setup; ur status, ur install, ur setup and ur
// uninstall name ur doctor where something is wrong, and only there; and uninstall.sh never runs it.
func TestE2eUserInst27(t *testing.T) {
	runUserDoc(t, &userDocCase{Name: "INST-27", Host: 127, Variants: []string{"default"}, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		// 1. install.sh where another ur comes first on PATH, on a clean computer, and as root.
		on := world.LayOut(t, "laptop", computetest.FakeInstallByScript, nil, "claude", "codex")
		vendor := on.Home() + "/bin/ur"
		if err := on.WriteFile(vendor, []byte("#!/bin/sh\necho 'ur, a tool of another vendor'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(on.Env, func(pair string) bool { return strings.HasPrefix(pair, "PATH=") })
		found := on.Env[at]
		on.Env[at] = "PATH=" + on.Home() + "/bin:" + strings.TrimPrefix(found, "PATH=")
		screen := on.At(ctx, t, 0, []string{"/bin/sh", "-c", userDocInstall})
		if hidden := "install.sh: Your shell finds " + vendor + " instead of " + userDocUr + " first. Check your PATH with " + userDocUr + " doctor.\n"; !strings.HasSuffix(screen, hidden+"install.sh: Next: ur setup\n"+userDocInstallDays) {
			t.Errorf("install.sh does not end with the ur that hides its own:\n%s", screen)
		}
		// which that command then shows
		if screen := on.At(ctx, t, 1, []string{userDocUr, "doctor", "--dry-run"}); !strings.Contains(strings.Join(userDocLines(screen, "✗"), "\n"), "Your shell finds "+vendor+" first, not "+userDocUr+".") {
			t.Errorf("ur doctor does not name the ur the shell finds first:\n%s", screen)
		}
		if err := os.Remove(on.Host(vendor)); err != nil {
			t.Fatal(err)
		}
		on.Env[at] = found

		clean := world.LayOut(t, "clean", computetest.FakeInstallByScript, nil, "claude")
		screen = clean.At(ctx, t, 0, []string{"/bin/sh", "-c", userDocInstall})
		if !strings.HasSuffix(screen, "\ninstall.sh: Next: ur setup\n"+userDocInstallDays) || strings.Contains(screen, "Your shell finds") || strings.Contains(screen, "ur doctor") {
			t.Errorf("install.sh on a clean computer does not end with ur setup alone:\n%s", screen)
		}
		userDocShowed(clean, "install.sh", screen, "install.sh: Next: ur setup")
		rooted := world.LayOut(t, "server", computetest.FakeInstallByScript, nil)
		screen = rooted.At(ctx, t, 0, []string{"/bin/sh", "-c", strings.TrimSuffix(userDocInstall, "sh") + "sudo sh"})
		if !strings.HasSuffix(screen, "\ninstall.sh: Next: run ur setup as yourself\n"+userDocInstallDays) || strings.Contains(screen, "Next: ur setup") {
			t.Errorf("install.sh as root does not send the person to run ur setup as themselves:\n%s", screen)
		}
		userDocShowed(rooted, "install.sh", screen, "install.sh: Next: run ur setup as yourself")
		if ran := rooted.UrRan(0); len(ran) != 0 {
			t.Errorf("install.sh ran ur as root: %q", ran)
		}

		// 2. ur status with nothing wrong, and with a daemon older than ur.
		world.Enroll(ctx, t, on, "claude", "codex")
		if words := on.Do(ctx, t, 0, "ur", "status"); strings.Contains(words, "ur doctor") {
			t.Errorf("ur status names ur doctor with nothing wrong:\n%s", words)
		}
		second := world.kit.promote(world.t, userDocRelease(world.t, world.kit, releaseKitSecond, nil))
		if result, err := on.Install(ctx, second); err != nil {
			t.Fatalf("update ur: %v\n%+v", err, result)
		}
		words := on.Do(ctx, t, 0, "ur", "status")
		if older := "daemon:     the daemon runs " + releaseKitFirst + "; ur is " + releaseKitSecond + ": it restarts when idle\n"; !strings.Contains(words, older) || !strings.HasSuffix(words, "\n"+userDocStatusLine) {
			t.Errorf("ur status does not end with ur doctor under the older daemon:\n%s", words)
		}
		older := "The daemon runs " + releaseKitFirst + ", this ur is " + releaseKitSecond + ". Restart the unit."
		screen = on.Doctor(ctx, t, 0, userOffAnswer{"Apply this fix? [y/N] ", "y"})
		requireUserDocFails(t, on, screen, older)
		requireUserDocSays(t, on, screen, "✓ Fixed "+older)
		world.release = second
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if words := on.Do(ctx, t, 0, "ur", "status"); strings.Contains(words, "ur doctor") {
			t.Errorf("ur status names ur doctor once the daemon is ur's own release:\n%s", words)
		}

		// 3. Codex's settings are no TOML any more: ur install, ur setup and ur uninstall each name ur doctor once.
		config := on.Home() + "/.codex/config.toml"
		whole, err := on.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := on.WriteFile(config, []byte("[tui\n"+string(whole)), 0o600); err != nil {
			t.Fatal(err)
		}
		const again = ". Fix it, then ur install codex, or run ur doctor.\n"
		words = on.Do(ctx, t, 1, "ur", "install", "--yes", "claude", "codex")
		_, reason, _ := strings.Cut(words, "ur install: codex failed: ")
		requireUserDocNamed(t, on, words, "ur install: codex failed: "+reason)
		if !strings.HasSuffix(reason, again) || !strings.Contains(words, "1 of 2 set up.\n") {
			t.Errorf("ur install does not say how to go on after Codex:\n%s", words)
		}
		picking := on.Open(ctx, t, on.urCommand("setup")...)
		on.Expect(ctx, t, picking, userImportChecklistHint)
		// both are checked, and Enter goes on with them
		if err := picking.Type("\r"); err != nil {
			t.Fatal(err)
		}
		screen = on.Finish(ctx, t, picking, 1)
		requireUserDocNamed(t, on, screen, "ur setup: ur install: codex failed: "+reason)
		words = on.Do(ctx, t, 1, "ur", "uninstall", "--yes", "codex")
		if _, left, _ := strings.Cut(words, "ur uninstall: codex failed: "); !strings.HasSuffix(left, ", or run ur doctor\n") {
			t.Errorf("ur uninstall does not name ur doctor after Codex:\n%s", words)
		}
		if err := on.WriteFile(config, whole, 0o600); err != nil {
			t.Fatal(err)
		}
		on.Do(ctx, t, 0, "ur", "install", "--yes", "codex")
		on.DoctorWithoutHost(ctx, t, world.run)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))

		// a sign-in that Dana declines in her browser is a failed step too
		terminal := clean.OpenAtScreen(ctx, t, "ur", "setup")
		clean.Expect(ctx, t, terminal, "Approve only if the page shows this code:\r\n\r\n")
		clean.Expect(ctx, t, terminal, "\r\n")
		prompt := userDocLoginPrompt.FindStringSubmatch(terminal.Screen())
		if prompt == nil {
			t.Fatalf("ur setup shows no page and code: %q", terminal.Screen())
		}
		answerInst7Consent(ctx, t, world.userVariantWorld, clean.Name, prompt[1], world.Credential, false)
		screen = clean.Finish(ctx, t, terminal, 1)
		_, declined, _ := strings.Cut(screen, "\nur setup: ur login: ")
		requireUserDocNamed(t, clean, screen, "ur setup: ur login: "+declined)
		if !strings.HasSuffix(declined, ", or run ur doctor\n") || strings.Contains(screen, "Step 2 of 2") {
			t.Errorf("ur setup does not stop at the sign-in and name ur doctor:\n%s", screen)
		}

		// 4. uninstall.sh goes to its end without ur doctor.
		started := len(on.Execs())
		screen = on.At(ctx, t, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{userOffRemoveQuestion, "y"}, userOffAnswer{userOffDataQuestion, ""})
		if !strings.Contains(screen, "\nRemoved:\n") || on.Exists(userDocUr) {
			t.Errorf("uninstall.sh did not run to its end:\n%s", screen)
		}
		if ran := on.UrRan(started); len(ran) == 0 || slices.ContainsFunc(ran, func(command string) bool { return strings.Contains(command, "doctor") }) {
			t.Errorf("uninstall.sh ran %q", ran)
		}
	}})
}
