//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"os"
	"testing"
)

// Prints the receipt a scheduled row needs, for a test that calls no service, so that no fault can meet it: run.py's
// WITHOUT_FAULTS names each with its reason, and `full` runs it without chaos. Every other test reports through
// newUserVariantRun, which counts the faults the case survived. Call it before anything else, so that the receipt
// follows every check and cleanup. In a chaos run it names no fault, and the runner refuses it.
func reportUserCase(t *testing.T, name, variant string) {
	t.Helper()
	leg, scheduled := os.LookupEnv("SIDECAR_E2E_LEG")
	if !scheduled {
		return
	}
	if got := os.Getenv("SIDECAR_E2E_VARIANT"); leg != "stack" || got != variant {
		t.Fatalf("%s runs on the %s variant of the stack leg, not %q of %q", name, variant, got, leg)
	}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":0}`,
			name, variant, os.Getenv(worldBurstSeedEnv), os.Getenv("SIDECAR_E2E_CHAOS") == "1")
	})
}
