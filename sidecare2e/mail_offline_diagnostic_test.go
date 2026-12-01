//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_mail_diagnostics

package sidecare2e

import "testing"

// Check wake scheduling when the first SMTP attempt has no sockets readiness
// probe. A hold can expire with no queued hint if the initial sockets view is
// unavailable, even when a later Find reaches a missing listener.
func TestE2eMailOfflineWakeWithoutSocketsReadinessProbe(t *testing.T) {
	runE2eMailBurnerReadAfterRestart(t, mailReceiverOfflineWithoutReadinessProbe)
}
