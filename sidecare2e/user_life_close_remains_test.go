//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import "testing"

// LIFE-4's enclaves and connections, which must end with the account that owns them.
func TestE2eUserLife4EnclavesAndConnectionsEnd(t *testing.T) {
	t.Skip("not run: requires the deletion to retire the network's enclaves (ENC-M14-24, which " +
		"model/network_deletion_cleanup_sidecar.go names as not yet done) and to revoke its connections at their providers, " +
		"which today only a member's own Disconnect, Replace or Leave on a device does")
}
