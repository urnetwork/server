//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !sidecar_native_s5

// The store variants of FL-4 and FL-5 in a build without the native store: each fails and says so, since its NAS is a
// stock `ur` device.

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/sidecar"
)

// The store variant's NAS is a stock `ur` device (user_variant_absent_test.go).
func failUserFlStoreAbsent(t *testing.T, qualification *userFlQualification) {
	t.Helper()
	t.Fatalf("%s on %s needs a Linux build with tags=sidecar_native_s5", qualification.name, qualification.variant)
}

// FL-4's store variant can't run in this build.
func runUserFl4Store(t *testing.T, _ *caseClose, _ string, _ []*sidecar.ComputePolicyDisclosure, qualification *userFlQualification) {
	t.Helper()
	failUserFlStoreAbsent(t, qualification)
}

// FL-5's store variant can't run in this build.
func runUserFl5Store(t *testing.T, _ *caseClose, _ string, _ []*sidecar.ComputePolicyDisclosure, qualification *userFlQualification) {
	t.Helper()
	failUserFlStoreAbsent(t, qualification)
}
