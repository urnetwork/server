//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && !(linux && sidecar_native_s5)

// Dana's desk (user_record_desk_test.go) runs stock `ur` devices, as user_variant_absent_test.go's worlds do.

package sidecare2e

import "testing"

func runUserRec1(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserRec2(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserRec3(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }

func runUserRec4(t *testing.T, run *userVariantRun) { failUserVariantAbsent(t, run) }
