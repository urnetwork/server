//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The HOME journeys lane e2e-home-9-11 is still writing. None has a schedule row until it is here.
package sidecare2e

import "testing"

func runUserHome9Island(t *testing.T, run *userVariantRun) {
	t.Skipf("%s on %s: the journey is not written yet", run.Case, run.Variant)
}

func runUserHome9Store(t *testing.T, run *userVariantRun) {
	t.Skipf("%s on %s: the journey is not written yet", run.Case, run.Variant)
}

func runUserHome11Island(t *testing.T, run *userVariantRun) {
	t.Skipf("%s on %s: the journey is not written yet", run.Case, run.Variant)
}
