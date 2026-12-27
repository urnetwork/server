//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !sidecar_native_s5

package sidecare2e

import "testing"

// A NAS is a stock `ur` device, which only a build with sidecar_native_s5 has. A
// row that names the variant without the tag is a wrong row, so it fails.
func runUserPar11Home(t *testing.T, qualification *userParQualification) {
	t.Helper()
	t.Fatalf("%s on %s needs tags=sidecar_native_s5", qualification.caseName, qualification.variant)
}
