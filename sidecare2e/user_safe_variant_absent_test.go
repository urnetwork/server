//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !sidecar_native_s5

package sidecare2e

import "testing"

// The store and island worlds open stock `ur` devices, which the build of their schedule's row holds.
func runUserSafe3Community(t *testing.T, run *safeQualification) {
	t.Fatalf("%s on %s needs the build tag sidecar_native_s5", run.Case, run.Variant)
}
