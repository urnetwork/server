//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// PROG-3 runs on the production store and the S5 client, which this build has not.
package sidecare2e

import "testing"

// See the file's comment.
func runUserProg3(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
