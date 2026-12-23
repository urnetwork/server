//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-7, also (INTEGRATION.md): the laptop's daemon restarts with one of its two networks revoked.

package sidecare2e

import "testing"

// Cleo's work device removes her laptop from acme while the laptop's daemon is stopped. Restarted, it names acme as
// removed and why, shows nothing acme wrote since, and works on in her own network.
func TestE2eUserStart7Revoked(t *testing.T) {
	run := newUserVariantRun(t, "START-7", userVariantHosted)
	runUserStartSelection(t, userStart7Removed, nil, func(world *World) {
		// while the laptop is off
		cutUserStart(t, run, world, WorldBlockEvs)
	})
	run.Complete()
}
