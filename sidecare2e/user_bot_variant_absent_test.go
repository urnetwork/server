//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// The BOT cases' variants in a build that has neither the stock ur nor the native store: each fails and says what is
// missing, so none passes without having run.

package sidecare2e

import "testing"

// BOT-1's variants need the stock ur and the store of the native build.
func runUserBot1Variant(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// BOT-3's variant needs them too.
func runUserBot3Variant(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

// BOT-4's variants need them too.
func runUserBot4Variant(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
