//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

package sidecare2e

import "testing"

func runUserBot1Variant(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserBot3Variant(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserBot4Variant(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
