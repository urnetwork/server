//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-7, also (INTEGRATION.md): the laptop's daemon restarts with one of its two networks revoked.

package sidecare2e

import "testing"

// Cleo's work device removes her laptop from acme while the laptop's daemon is stopped. Restarted, it names acme as
// removed and why, shows nothing acme wrote since, and works on in her own network.
func TestE2eUserStart7Revoked(t *testing.T) {
	run := newUserVariantRun(t, "START-7", userVariantHosted)
	runUserStartSelection(t, userStart7Removed, nil, func(world *World) {
		if !run.Chaos {
			return
		}
		// on a chaos run the vault host goes away and comes back while the laptop is off
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatalf("restart the vault host: %v", err)
		}
		run.AddFaults(1)
	})
	run.Complete()
}
