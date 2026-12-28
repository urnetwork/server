//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"os/exec"
	"testing"
)

// INST-19 (INTEGRATION.md 10.10) runs the real uninstall.ps1, which only PowerShell can: over a Windows account's
// folders, with stand-ins for schtasks, the registry and the Authenticode check written in PowerShell too. The worker's
// image has no pwsh, and a script read or imitated without it would prove nothing about what it does, so the case is
// not run until the image has one. INST-20 holds the script to its release's signed sums and its switches to the guide.
func TestE2eUserInst19(t *testing.T) {
	program, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skipf("not run: uninstall.ps1 is Windows' own (D-INST-10) and a Windows machine is where it runs; the worker's image has no pwsh: %v", err)
	}
	t.Skipf("not run: the worker has PowerShell now, at %s, and the stand-ins for schtasks, the registry and Authenticode are not written", program)
}
