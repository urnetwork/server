//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import "github.com/urnetwork/sdk"

// Decides the item a person read on a device, as the app's own card does: a request names what was shown
// (sdk.SidecarApprovals.DecideRequest), and every other item goes by its id.
func decideShownApproval(approvals *sdk.SidecarApprovals, shown *sdk.SidecarApprovalItem, decision string, callback sdk.SidecarResultCallback) {
	if shown.Kind == sdk.SidecarApprovalKindRequest {
		approvals.DecideRequest(shown.ApprovalId, shown.RequestSha256, decision, nil, callback)
		return
	}
	approvals.Decide(shown.ApprovalId, decision, callback)
}

// decideShownApproval of the item the device lists under approvalId now. An id it lists no more goes as it is, and the
// device answers what became of it.
func decideListedApproval(approvals *sdk.SidecarApprovals, approvalId *sdk.Id, decision string, callback sdk.SidecarResultCallback) {
	pending := approvals.GetPending()
	for index := range pending.Len() {
		if item := pending.Get(index); item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() {
			decideShownApproval(approvals, item, decision, callback)
			return
		}
	}
	approvals.Decide(approvalId, decision, callback)
}
