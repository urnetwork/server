//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import "testing"

// LIFE-4's "Hosted data is gone on its clock". The deletion refuses every read of the store at once
// (TestE2eUserLife4, TestE2eUserLife4TeamDeletion), but its sealed objects stay where they are.
func TestE2eUserLife4HostedDataGone(t *testing.T) {
	t.Skip("not run: requires a job that removes a deleted network's hosted store (its repos by the shred phases, then its gkm " +
		"objects, proj/ and projrows/, DESIGN 11.12 and 20). The deletion's cleanup (model/network_deletion_cleanup.go) touches " +
		"no EVS or GKM object, and only a downgrade's grace and the orphaned log's job shred a network's repos")
}

// LIFE-4's enclaves and connections, which must end with the account that owns them.
func TestE2eUserLife4EnclavesAndConnectionsEnd(t *testing.T) {
	t.Skip("not run: requires the deletion to retire the network's enclaves (ENC-M14-24, which " +
		"model/network_deletion_cleanup_sidecar.go names as not yet done) and to revoke its connections at their providers, " +
		"which today only a member's own Disconnect, Replace or Leave on a device does")
}
