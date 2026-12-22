//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-6: the provider's account, paid in US dollars.
package sidecare2e

import "testing"

// See INTEGRATION.md, TEEP-6.
func runUserTeep6(t *testing.T) {
	t.Skip("not run: TEEP-6 is being written")
}
