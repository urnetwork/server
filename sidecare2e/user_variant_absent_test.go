//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// The store and island variants run stock `ur` devices, which only a Linux build with sidecar_native_s5 has. A row that
// names one without the tag is a wrong row, so it fails and does not skip.

package sidecare2e

import "testing"

func failUserVariantAbsent(t *testing.T, run *userVariantRun) {
	t.Helper()
	t.Fatalf("%s on %s needs a Linux build with tags=sidecar_native_s5", run.Case, run.Variant)
}

func runUserStart1Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserStart2Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserStore1Native(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome9Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome9Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome10Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome10Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome11Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
