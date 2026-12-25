//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// The FIND cases' variants in a build that has neither the stock ur nor the native store: each fails and says what is
// missing, so none passes without having run.

package sidecare2e

import "testing"

func runUserFind1(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserFind1Team(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserFind2(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserFind2Lies(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserFind3(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserFind3SparseWorktree(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserFind4(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
