//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-11: Chutes joins once its gate passes, paid in gamma.
package sidecare2e

import "testing"

// See INTEGRATION.md, TEEP-11.
func runUserTeep11(t *testing.T) {
	t.Skip("not run: TEEP-11 is being written")
}
