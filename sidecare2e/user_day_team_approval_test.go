//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-2's Wednesday share decision and Friday read use the same Team record and enrolled member devices.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// The request and decision opened on Ana's requesting device before the grant is spent.
type userDayTeamApproval struct {
	request  *sidecar.StoredApprovalRequest
	decision *sidecar.StoredApprovalDecision
}

// Confirms the actual pending partner grant on Ana's second device and uses its filed decision exactly once.
func approveUserDayTeamShare(ctx context.Context, t testing.TB, sharing *ItBridgeWorld, preview *sidecar.BridgeSharePreview) ([]byte, userDayTeamApproval) {
	t.Helper()
	requester, confirmer := sharing.owner.t3, sharing.clients[0].t3
	requesterId := requester.Sidecar().Identity().SidecarId
	confirmerId := confirmer.Sidecar().Identity().SidecarId
	ownerId := sharing.network.MemberId()
	if requesterId == confirmerId {
		t.Fatal("Ana's requesting and confirming sidecars must be distinct")
	}
	if _, err := confirmer.Follower().Client().WaitFor(ctx, requester.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow Ana's signed grants on her confirming device: %v", err)
	}
	authority := sidecar.NewRecordAuthView(confirmer.Follower().VerifiedState())
	vault, ok := authority.Vault(ownerId)
	logs := authority.Logs()
	if !ok || logs == nil || logs.TeamRecordId == nil || !authority.Consented(vault, confirmerId) ||
		!authority.Reads(*logs.TeamRecordId, confirmerId) || !authority.Writes(*logs.TeamRecordId, confirmerId) ||
		!authority.Writes(*logs.TeamRecordId, requesterId) {
		t.Fatal("Ana's confirming device did not learn its existing vault consent and Team record grant")
	}
	for _, logId := range []sidecar.Id{vault, *logs.TeamRecordId} {
		if _, err := worldKeysAwaitGeneration(ctx, confirmer, logId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("receive the existing key for Ana's approval log: %v", err)
		}
	}
	confirmerRecord, _ := userDayTeamRecord(ctx, t, confirmer)
	approver, err := confirmer.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatalf("open Ana's ordinary device approval view: %v", err)
	}
	requesterRecord, err := requester.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}

	filer := sharing.owner.filer
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	unapproved, err := filer.ActivateShare(ctx, origin, preview, 0)
	var pending *sidecar.ApprovalPendingError
	if !errors.As(err, &pending) || (unapproved != nil && len(unapproved.GrantId) != 0) {
		t.Fatalf("the unapproved demo activation did not wait for a decision: %v", err)
	}
	request, err := sharing.storedRequest(sharing.owner, pending.ApprovalId)
	if err != nil {
		t.Fatal(err)
	}
	action := request.Action.Action
	if !bytes.Equal(request.Request.GetRequesterSidecarId(), requesterId.Bytes()) ||
		sidecar.SidecarActionKind(action.GetKind()) != sidecar.SidecarActionForward ||
		!bytes.Equal(action.GetShareNetworkId(), preview.AcceptingNetworkId.Bytes()) ||
		!slices.Equal(action.GetGrantAllow(), []string{"dial"}) || request.Request.GetUses() != 1 {
		t.Fatal("Ana's stored request did not name the original one-use partner dial grant")
	}
	if err := flushCaseRecord(ctx, requesterRecord); err != nil {
		t.Fatalf("publish Ana's pending demo request: %v", err)
	}
	if _, err := confirmer.Follower().Client().WaitFor(ctx, requester.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the pending demo request's signed configuration: %v", err)
	}
	approvalCtx, cancel := context.WithTimeout(ctx, sharing.settings.FilingTimeout)
	defer cancel()
	awaitHead := func(label string) {
		t.Helper()
		select {
		case <-approvalCtx.Done():
			t.Fatalf("waiting to read the %s: %v", label, approvalCtx.Err())
		case <-time.After(sharing.settings.AdoptPollInterval):
		}
	}
	var displayed *sidecar.SidecarRequestItem
	for displayed == nil {
		items, err := approver.Pending(approvalCtx)
		if err != nil {
			t.Fatalf("read Ana's pending demo request on her second device: %v", err)
		}
		for _, item := range items {
			if item.ApprovalId == pending.ApprovalId {
				displayed = item
				break
			}
		}
		if displayed == nil {
			awaitHead("Wednesday request")
		}
	}
	// Ana reads both her vault and the Team record, which repeats what her vault asks: the vault's request is listed
	if displayed.LogId != vault ||
		displayed.Refused != "" || displayed.Channel != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
		displayed.Render == nil || displayed.Render.ApprovalId != pending.ApprovalId ||
		displayed.Render.RequesterSidecarId != requesterId || displayed.Render.Kind != sidecar.SidecarActionForward ||
		displayed.Render.Uses != 1 || !displayed.Render.Whole() || !slices.Contains(displayed.Decisions, sidecar.SidecarDecisionApprove) {
		t.Fatalf("Ana's confirming device did not show the exact approvable demo request of %s in her vault %s: %+v, %+v",
			requesterId, vault, displayed, displayed.Render)
	}
	opened, ok := confirmerRecord.Reader().Entry(displayed.LogId, displayed.EntryId)
	if !ok || opened.Kind() != sidecar.RecordKindApproval || opened.State != sidecar.RecordEntryLive ||
		opened.BodyInvalid || !bytes.Equal(opened.Body, request.Bytes) {
		t.Fatal("the confirming device did not open the original signed request in Ana's vault")
	}
	repeated, _ := confirmerRecord.Reader().EntriesOfKinds(*logs.TeamRecordId, 0, sidecar.RecordKindApproval)
	if !slices.ContainsFunc(repeated, func(entry *sidecar.RecordReadEntry) bool {
		return entry.State == sidecar.RecordEntryLive && !entry.BodyInvalid && bytes.Equal(entry.Body, request.Bytes)
	}) {
		t.Fatal("the confirming device did not open the original signed request in its Team stream")
	}
	if err := approver.Decide(approvalCtx, pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: displayed.RequestSha256},
		sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("confirm Ana's displayed demo grant: %v", err)
	}
	if err := confirmerRecord.Flush(approvalCtx); err != nil {
		t.Fatalf("publish Ana's second device's signed decision: %v", err)
	}
	if _, err := requester.Follower().Client().WaitFor(approvalCtx, confirmer.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("follow the decision's signed configuration on Ana's requesting device: %v", err)
	}
	var decision *sidecar.StoredApprovalDecision
	for {
		decision, err = requesterRecord.Approvals().Decision(approvalCtx, pending.ApprovalId)
		if !errors.Is(err, sidecar.ErrRecordApprovalPending) && !errors.Is(err, sidecar.ErrRecordApprovalUnknown) {
			break
		}
		awaitHead("Wednesday decision")
	}
	if err != nil || decision == nil || decision.Signed == nil || !decision.Binds(request) ||
		!bytes.Equal(decision.Signed.GetSignerId(), confirmerId.Bytes()) ||
		!bytes.Equal(decision.Decision.GetApproverMemberId(), ownerId.Bytes()) ||
		decision.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) ||
		decision.Decision.GetDecision() != uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE) || decision.Decision.GetUses() != 1 {
		t.Fatalf("Ana's requesting device did not read the exact signed approval from her second device: %v", err)
	}

	filing, err := filer.ActivateShare(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed, Decision: decision.Signed}, preview, 0)
	grantId := sidecar.AclGrantId(pending.ApprovalId, request.Action.PayloadSha256())
	if err != nil || filing == nil || filing.ApprovalId != pending.ApprovalId || !bytes.Equal(filing.GrantId, grantId[:]) {
		t.Fatalf("activate the demo grant derived from Ana's approved request: %v", err)
	}
	again, err := filer.ActivateShare(ctx, origin, preview, 0)
	if err != nil || again == nil || again.ApprovalId != pending.ApprovalId || !bytes.Equal(again.GrantId, grantId[:]) {
		t.Fatalf("reopen the same demo grant without another approval: %v", err)
	}
	return grantId[:], userDayTeamApproval{request: request, decision: decision}
}

// Reads the three Wednesday records through Cleo's current Auditor replica of the existing Team log.
func readUserDayTeamApproval(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, state *sidecar.ConfigState, logId sidecar.Id,
	history userDayTeamApproval, deeEntryId, edEntryId sidecar.Id) {
	t.Helper()
	request, decision := history.request, history.decision
	approvalId := request.ApprovalId()
	actionId := request.Action.ActionId(approvalId)
	matches := func(entry *sidecar.RecordReadEntry) bool {
		return entry.Header != nil && bytes.Equal(entry.Header.Header.GetActionId(), actionId[:])
	}
	if _, err := reader.FetchBodies(ctx, logId, matches); err != nil {
		t.Fatalf("read the Wednesday approval history in Cleo's Team stream: %v", err)
	}
	entries := map[sidecar.RecordKind]*sidecar.RecordReadEntry{}
	for _, entry := range reader.Entries(logId) {
		if !matches(entry) {
			continue
		}
		kind := entry.Kind()
		writerId, source := request.Request.GetRequesterSidecarId(), sidecar.RecordSourceObserved
		switch kind {
		case sidecar.RecordKindApproval, sidecar.RecordKindApprovalUse:
		case sidecar.RecordKindApprovalDecision:
			writerId, source = decision.Signed.GetSignerId(), sidecar.RecordSourceApprover
		case sidecar.RecordKindApprovalCancel:
			t.Fatal("Cleo's Team history contains a cancellation for the spent Wednesday approval")
		default:
			continue
		}
		header := entry.Header.Header
		if entries[kind] != nil || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 ||
			!bytes.Equal(header.GetWriterSidecarId(), writerId) || sidecar.RecordSource(header.GetSource()) != source ||
			len(entry.Copies) == 0 || entry.PushTimeMillis <= 0 {
			t.Fatalf("Cleo did not read exactly one live, signed %s from the expected Wednesday device", kind)
		}
		entryCopy := entry.Copies[0]
		arrival := &sidecar.RecordEntryArrival{StreamSidecarId: entryCopy.StreamSidecarId, PushPin: entryCopy.AuthPin}
		verifyUserDayTeamEntry(t, state, logId, entry.SignedBytes, arrival, "the Wednesday "+kind.String())
		entries[kind] = entry
	}
	requestEntry := entries[sidecar.RecordKindApproval]
	decisionEntry := entries[sidecar.RecordKindApprovalDecision]
	useEntry := entries[sidecar.RecordKindApprovalUse]
	if requestEntry == nil || decisionEntry == nil || useEntry == nil || !bytes.Equal(requestEntry.Body, request.Bytes) {
		t.Fatal("Cleo's Team stream omitted the exact Wednesday request, decision or use")
	}
	readDecision, err := sidecar.ParseStoredApprovalDecision(decisionEntry.Body)
	if err != nil || readDecision == nil || !readDecision.Binds(request) || !proto.Equal(readDecision.Signed, decision.Signed) {
		t.Fatalf("Cleo's Team stream did not return Ana's signed decision on the original request: %v", err)
	}
	signerId, err := sidecar.IdFromBytes(readDecision.Signed.GetSignerId())
	if err != nil {
		t.Fatal(err)
	}
	var signerKey []byte
	decisionPin := readDecision.Decision.GetAuthPin()
	atDecision, err := state.StateAt(decisionPin)
	if err == nil {
		signerKey = atDecision.IdentityKey(signerId)
	} else if errors.Is(err, sidecar.ErrConfigPinNotRetained) {
		// Before Cleo's window the signer's row gives its key, and refuses one not admitted at the pin or revoked by it.
		signerKey, err = sidecar.EvsUnjudgedSignerKey(state, signerId, decisionPin)
	}
	if err != nil {
		t.Fatalf("read the decision's signer at %d on Cleo's device: %v", decisionPin.GetVersion(), err)
	}
	if err := readDecision.Verify(bridge.SignedKeyAlgDouble, signerKey); err != nil {
		t.Fatalf("verify Ana's second-device decision with its historical identity key: %v", err)
	}

	var use protocol.ApprovalUseBody
	const outcomeDone = 1
	payload := request.Action.PayloadSha256()
	effectKey := sidecar.ApprovalEffectKey(approvalId, actionId)
	grantId := sidecar.AclGrantId(approvalId, payload)
	if err := proto.Unmarshal(useEntry.Body, &use); err != nil || !bytes.Equal(use.GetApprovalId(), approvalId.Bytes()) ||
		use.GetUseIndex() != 0 || use.GetState() != outcomeDone || !bytes.Equal(use.GetPayloadSha256(), payload[:]) ||
		!bytes.Equal(use.GetEffectKey(), effectKey[:]) || !bytes.Equal(use.GetEffectRef(), grantId[:]) ||
		use.GetReservedMillis() <= 0 || use.GetOutcomeMillis() < use.GetReservedMillis() {
		t.Fatalf("Cleo did not verify the single completed approval use for the exact demo grant: %v", err)
	}
	deeEntry, _ := reader.Entry(logId, deeEntryId)
	edEntry, _ := reader.Entry(logId, edEntryId)
	requesterId, err := sidecar.IdFromBytes(request.Request.GetRequesterSidecarId())
	if err != nil {
		t.Fatal(err)
	}
	// Ana ingests both coworkers' deposits into the same Team ref that holds her request and use.
	var priorVersion uint64
	for _, entry := range []*sidecar.RecordReadEntry{deeEntry, requestEntry, useEntry, edEntry} {
		if entry == nil {
			t.Fatal("Cleo's Team history omitted a required entry on Ana's stream")
		}
		index := slices.IndexFunc(entry.Copies, func(copy *sidecar.RecordEntryCopy) bool {
			return copy.StreamSidecarId == requesterId
		})
		if index < 0 || entry.Copies[index].Version <= priorVersion {
			t.Fatalf("the %s did not advance Ana's verified Team stream after version %d", entry.Kind(), priorVersion)
		}
		priorVersion = entry.Copies[index].Version
	}
	// The decision binds the already opened request and was read before the spend. Signed times on distinct refs
	// can coincide at millisecond precision.
	if decisionEntry.PushTimeMillis < requestEntry.PushTimeMillis || useEntry.PushTimeMillis < decisionEntry.PushTimeMillis {
		t.Fatal("the signed push times went backwards across the Wednesday request, decision and use")
	}
	t.Log("Cleo verified the original request, second-device approval and one completed demo grant in the Team record")
}
