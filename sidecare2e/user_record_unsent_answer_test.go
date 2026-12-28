//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-2's answer that cannot leave the phone at once: evs refuses what the phone writes while it serves what it reads.
// The phone keeps the answer, says beside the request that it has not gone out, takes no second one, and sends it by
// itself once evs takes writes again (RECORD.md section 5.3's retry row).

package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The request id as the phone lists it, nil where it lists it no more.
func listedUserRecordAction(t testing.TB, approvals *sdk.SidecarApprovals, id sidecar.Id) *sdk.SidecarApprovalItem {
	t.Helper()
	pending := approvals.GetPending()
	if pending == nil {
		t.Fatal("Dana's phone could not read what waits for her")
	}
	for i := range pending.Len() {
		if item := pending.Get(i); item.ApprovalId != nil && item.ApprovalId.String() == id.String() {
			return item
		}
	}
	return nil
}

// Dana declines request on her phone while evs refuses the phone's pushes to her vault. It returns once the laptop's
// writer reads her answer, which the phone sent with nobody asking it to.
func declineUserRecordActionUnsent(ctx context.Context, t testing.TB, world *World, vault sidecar.Id, phone *sdk.Sidecar,
	session *mcpclient.ClientSession, writer *sidecar.SidecarRecord, request *sidecar.StoredApprovalRequest, draft userRecordApprovalDraft) {
	t.Helper()
	id, approvals := request.ApprovalId(), phone.GetApprovals()
	boundId, err := sdk.ParseId(id.String())
	if err != nil {
		t.Fatal(err)
	}
	refusal := userLostPushBy(phone.Core().Identity().ClientId, vault)
	refusal.Status, refusal.Count = http.StatusServiceUnavailable, 0
	refused, err := world.T3().Api().AddFault(refusal)
	if err != nil {
		t.Fatal(err)
	}
	defer refused.Stop()

	// she is not kept waiting: the answer is signed and kept, and goes when it can
	s12SdkResult(ctx, t, "decline the changed draft while evs takes no writes", func(callback sdk.SidecarResultCallback) {
		decideListedApproval(approvals, boundId, sdk.SidecarDecisionDeny, callback)
	})
	select {
	case <-refused.Met():
	case <-ctx.Done():
		t.Fatalf("Dana's phone did not try to send her answer: %v", ctx.Err())
	}
	if item := listedUserRecordAction(t, approvals, id); item == nil || !item.AnswerUnsent || item.Decisions == nil || item.Decisions.Len() != 0 {
		t.Fatalf("Dana's phone does not say that her answer has not gone out: %+v", item)
	}
	second := userDecAnswer(ctx, t, "a second answer", func(callback sdk.SidecarResultCallback) {
		decideListedApproval(approvals, boundId, sdk.SidecarDecisionApprove, callback)
	})
	if second.Ok || second.Code != sdk.SidecarCodeApprovalDecided {
		t.Fatalf("Dana's phone took a second answer: %t %s %s", second.Ok, second.Code, second.Message)
	}
	userRecordApprovalStatus(ctx, t, session, request, "pending", 0, draft)

	if refused.Stop() == 0 {
		t.Fatal("evs refused none of the phone's pushes")
	}
	awaitPassiveVaultT3(t, ctx, "the answer Dana's phone kept", func(ctx context.Context) (bool, error) {
		_, err := writer.Approvals().Decision(ctx, id)
		if errors.Is(err, sidecar.ErrRecordApprovalPending) {
			return false, nil
		}
		return err == nil, err
	})
	awaitPassiveVaultT3(t, ctx, "the answered request to leave Dana's phone", func(context.Context) (bool, error) {
		return listedUserRecordAction(t, approvals, id) == nil, nil
	})
}
