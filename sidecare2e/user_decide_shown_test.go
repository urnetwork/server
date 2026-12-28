//go:build sidecar_e2e

package sidecare2e

import (
	"github.com/urnetwork/sdk"
)

// A person's answer to the item that their app showed them, as every app of ours gives it: a request is answered by
// what was shown of it, and anything else by its id. Nothing here fills in a hash for an item that has none, so such a
// request is refused as it is in the app.
func userDecideShown(approvals *sdk.SidecarApprovals, item *sdk.SidecarApprovalItem, decision string, callback sdk.SidecarResultCallback) {
	if item.Kind == sdk.SidecarApprovalKindRequest {
		approvals.DecideRequest(item.ApprovalId, item.RequestSha256, decision, nil, callback)
		return
	}
	approvals.Decide(item.ApprovalId, decision, callback)
}
