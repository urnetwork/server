//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// The variant world runs stock `ur` devices, which only a Linux build with sidecar_native_s5 has. A row that names a
// case of its without the tag is a wrong row, so it fails and does not skip.

package sidecare2e

import "testing"

// Fails a case that this build leaves out. See the file's comment.
func failUserVariantAbsent(t *testing.T, run *userVariantRun) {
	t.Helper()
	t.Fatalf("%s on %s needs a Linux build with tags=sidecar_native_s5", run.Case, run.Variant)
}

// See the file's comment.
func runUserStart1(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// See the file's comment.
func runUserNet6Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// See the file's comment.
func runUserStart2Hosted(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// See the file's comment.
func runUserStart2Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// See the file's comment.
func runUserStore1Native(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// See the file's comment.
func runUserStore2Folder(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
