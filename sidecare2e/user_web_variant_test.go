//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Where WEB-4 and WEB-5 leave their hosted body for the stack their row names. The hosted bodies are in files that the
// build without test hooks also holds, and the variant runs need the hooks.

package sidecare2e

import (
	"os"
	"testing"
)

// Runs WEB-4 on the network's own store where the row names that stack, and says whether it did.
func runUserWeb4Variant(t *testing.T) bool {
	t.Helper()
	if os.Getenv("SIDECAR_E2E_VARIANT") != userVariantStore {
		return false
	}
	runUserWeb4Native(t, newUserVariantRun(t, "WEB-4", userVariantStore))
	return true
}

// Runs WEB-5 on the network's own store or on two islands where the row names that stack, and says whether it did.
func runUserWeb5Variant(t *testing.T) bool {
	t.Helper()
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant != userVariantStore && variant != userVariantIsland {
		return false
	}
	runUserWeb5Native(t, newUserVariantRun(t, "WEB-5", userVariantStore, userVariantIsland))
	return true
}
