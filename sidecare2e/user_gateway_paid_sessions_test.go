//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-3's exact selector reports the paid gateway prerequisite.
package sidecare2e

import "testing"

// The full journey needs independent settled charges for two ordinary gateway sessions.
func TestE2eUserGate3(t *testing.T) {
	t.Skip("GATE-3 requires first-party paid gateway settlement and a verified per-call reference linking each signed gateway record to its Compute charge")
}
