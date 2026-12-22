//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && !sidecar_testhooks

// The build without test hooks has the hosted bodies of WEB-4 and WEB-5 alone.

package sidecare2e

import (
	"os"
	"testing"
)

// Fails a row that names another stack than hosted, which this build cannot run.
func runUserWeb4Variant(t *testing.T) bool {
	t.Helper()
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant != "" && variant != "hosted" {
		t.Fatalf("the %s stack needs a build with tags=sidecar_testhooks", variant)
	}
	return false
}

// See runUserWeb4Variant.
func runUserWeb5Variant(t *testing.T) bool {
	t.Helper()
	return runUserWeb4Variant(t)
}
