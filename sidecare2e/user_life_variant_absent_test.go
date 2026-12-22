//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// LIFE's cases on a store at home, in a build without stock `ur` devices (user_variant_absent_test.go).

package sidecare2e

import "testing"

func runUserLife3Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserLife4Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
