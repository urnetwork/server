//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// HOME-9 to HOME-11 on Community need stock `ur` devices (user_variant_absent_test.go).
package sidecare2e

import "testing"

func runUserHome9Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome9Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome10Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome10Store(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserHome11Island(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
