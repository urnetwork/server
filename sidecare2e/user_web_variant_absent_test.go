//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// WEB-4's and WEB-5's stock `ur` devices, which this build lacks (user_variant_absent_test.go).

package sidecare2e

import "testing"

// See the file's comment.
func runUserWeb4Native(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// See the file's comment.
func runUserWeb5Native(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
