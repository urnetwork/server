//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import "github.com/urnetwork/sdk"

// userDecideShown of the item the device lists under approvalId now. An id it lists no more goes as it is, and the
// device answers what became of it.
func decideListedApproval(approvals *sdk.SidecarApprovals, approvalId *sdk.Id, decision string, callback sdk.SidecarResultCallback) {
	pending := approvals.GetPending()
	for index := range pending.Len() {
		if item := pending.Get(index); item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() {
			userDecideShown(approvals, item, decision, callback)
			return
		}
	}
	approvals.Decide(approvalId, decision, callback)
}
