//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5 && sidecar_native_s5_cold

package sidecare2e

import "testing"

// Public HTTPS as the first bridge action of a fresh native daemon, after its config follower stands.
func TestE2eNativeCliPublicTlsColdFirstPublish(t *testing.T) {
	testE2eNativeCliPublicTls(t, false)
}
