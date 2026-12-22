//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// INST-8's first step, on a computer that has no ur: the real install.sh from ur.io's stand-in puts ur there and leaves
// Dana with the command that goes on from it, which that ur has. The one line after it on Linux is §45.13's, on the
// daily check for updates.
func TestE2eUserInst8Download(t *testing.T) {
	qualification := newUserVariantRun(t, "INST-8", "default")
	kit := newReleaseKit(t, 45)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	result, err := on.Install(t.Context(), release)
	if err != nil {
		t.Fatalf("install.sh: %v\n%+v", err, result)
	}
	if !strings.HasSuffix(result.Stdout, "\ninstall.sh: Next: ur setup\ninstall.sh: ur checks for updates once a day: ur update --daily off turns that off.\n") {
		t.Fatalf("install.sh ends with something else than what to run next:\n%s", result.Stdout)
	}
	if help := releaseKitUr(t, on, 0, "setup", "--help"); !strings.Contains(help, "ur setup is ur login, then ur install. Anything it does, those two do.") {
		t.Fatalf("the installed ur's setup says %q", help)
	}
	if err := on.CheckRoot(on.RootSteps()...); err != nil {
		t.Fatal(err)
	}
	qualification.Complete()
}
