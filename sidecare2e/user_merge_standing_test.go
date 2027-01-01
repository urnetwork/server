//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-15: a scheduled run acts on the person's approval as it stands at that moment (DESIGN §16.6's standing approval,
// DESIGN-COMPUTE §29.10). Dana owns a Team with Ben in it. She approves digests on her phone, and her desktop's daemon
// runs each at its time. A digest inside its approval goes out on evidence the desktop signs for that one send. A digest
// whose approval no longer fits waits for her, whichever part of it changed.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The version of a decision that names a standing approval as its basis (§16.6).
const merge15DecisionVersion = 4

// ApprovalUseBody's state of a use that took effect.
const merge15UseDone = 1

// The budgets every digest starts with, in nano-USD.
const (
	merge15RunBudget   = 1_000_000
	merge15MonthBudget = 10_000_000
)

// Who the covered digest also mails, outside Dana's network. Mail to its members alone is no outward act, so it asks no
// decision and leaves none.
const merge15Outsider = "stage.door@playhouse.example"

// What every message says.
const merge15Text = "Rehearsal starts at seven."

// The programs world with Ben's computer beside it.
type merge15Desk struct {
	*programWorld
	ben *sidecart3.T3Device
}

// One scheduled digest. Its model is its own, so no other run takes its turns.
type merge15Digest struct {
	name    string
	model   string
	program *sidecar.Program
	version *sidecar.RecordEntryRef
	request *sidecar.ProgramPageScheduleRequest
	// Dana's approval of the schedule, and what she approved as her record keeps it
	approval sidecar.Id
	action   []byte
	schedule sidecar.Id
	entry    sidecar.Id
	// where it may send
	recipients []string
	// its run waits here before its first word
	started *computetest.ScriptedStall
}

// What its one message is called.
func (self *merge15Digest) subject() string {
	return "Digest " + self.name
}

// The call that sends its one message.
func (self *merge15Digest) call() string {
	return "send-" + self.name
}

// Keeps a digest, asks for its schedule within the next minute or so, and has Dana read and approve it on her phone. The
// run it starts makes calls at once, then says it waits.
func (self *merge15Desk) digest(ctx context.Context, t testing.TB, name string, recipients []string, calls ...*computetest.ScriptedToolCall) *merge15Digest {
	t.Helper()
	digest := &merge15Digest{name: name, model: "local-" + name + "-off", started: computetest.NewScriptedStall(0)}
	digest.recipients = slices.Sorted(slices.Values(recipients))
	digest.program, digest.version = self.saveFor(ctx, t, digest.model, name, []string{"mail_send"}, "Send today's "+name+" digest.")
	if len(calls) == 0 {
		calls = []*computetest.ScriptedToolCall{self.send(t, digest.call(), self.mailbox.Address, digest.subject(), merge15Text)}
	}
	self.turns(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: digest.model}, Stall: digest.started, ToolCalls: calls},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: digest.model, ToolResultText: programParkedAnswer}, Text: []string{"It waits for you."}},
	)

	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	runner, pause := self.core.Identity().SidecarId, uint32(programWorldPauseLimit/time.Minute)
	due := self.calendar.Now().UTC().Add(90 * time.Second).Truncate(time.Minute)
	// a daily run, so a later edit keeps its time
	digest.request = &sidecar.ProgramPageScheduleRequest{
		Trigger: "daily " + due.Format("15:04"), Zone: "UTC", Runner: runner.String(), RunnerName: "Fixture desktop",
		Scope: &sidecar.ProgramStandingScope{MailRecipients: recipients}, Tools: []string{"mail_send"},
		RunBudgetNanoUsd: merge15RunBudget, MonthBudgetNanoUsd: merge15MonthBudget, PauseLimitMinutes: &pause,
	}
	review, err := sheet.Review(ctx, digest.program.Id, digest.request)
	if err != nil || review == nil || review.ReviewId == "" || review.Narrows {
		t.Fatalf("review %s's schedule: %+v, %v", name, review, err)
	}
	pending, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("%s's schedule did not wait for Dana: %+v, %v", name, pending, err)
	}
	digest.approval = *pending.ApprovalId
	self.checkDisclosed(ctx, t, digest, review.Approval, recipients)
	self.decide(ctx, t, digest.approval, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, sdk.SidecarDecisionApprove)
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil || filed.ScheduleEntryId == nil {
		t.Fatalf("file %s's approved schedule: %+v, %v", name, filed, err)
	}
	if !self.calendar.Now().Before(due) {
		t.Fatalf("%s's schedule was filed after its due time", name)
	}
	digest.schedule, digest.entry = *filed.ScheduleId, *filed.ScheduleEntryId
	return digest
}

// What Dana's phone shows before her answer is the review the desktop made: the runner, the tools, where they may send
// and both budgets, each in words, over a body whose hash her answer signs.
func (self *merge15Desk) checkDisclosed(ctx context.Context, t testing.TB, digest *merge15Digest, terms *sidecar.ProgramStandingApproval, recipients []string) {
	t.Helper()
	wanted := slices.Sorted(slices.Values(recipients))
	if terms == nil || !slices.Equal(terms.Tools, []string{"mail_send"}) || !slices.Equal(terms.Scope.MailRecipients, wanted) ||
		terms.RunBudget.Amount != merge15RunBudget || terms.MonthBudget.Amount != merge15MonthBudget ||
		terms.Schedule.RunnerSidecarId != self.core.Identity().SidecarId || terms.Schedule.ProgramEntryId != digest.version.EntryId {
		t.Fatalf("the review of %s shows %+v", digest.name, terms)
	}
	shown := self.decide(ctx, t, digest.approval, sidecar.SidecarActionProgramSchedule, sidecar.Id{}, "")
	lines, said := terms.Lines(), []string{}
	for _, start := range []string{"Runner ", "Tools: mail_send", "Mail to: " + wanted[0], "Budget "} {
		index := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, start) })
		if index < 0 {
			t.Fatalf("the approval of %s has no line %q in %q", digest.name, start, lines)
		}
		if !strings.Contains(shown.Text, lines[index]) {
			t.Fatalf("Dana's phone does not show %q:\n%s", lines[index], shown.Text)
		}
		said = append(said, lines[index])
	}
	sayUserReview(irevPhone, irevNeedsYou, shown.Text, said...)

	stored := self.request(ctx, t, digest.approval).Action
	body, err := terms.Body(nil)
	if err != nil {
		t.Fatal(err)
	}
	fields, sum := stored.Action.GetDeviceAction(), sha256.Sum256(body)
	if !bytes.Equal(fields.GetBody(), body) || !bytes.Equal(fields.GetBodySha256(), sum[:]) {
		t.Fatalf("Dana's phone was asked to sign another body than %s's review", digest.name)
	}
	digest.action = bytes.Clone(stored.Bytes)
}

// Every entry of kind in Dana's vault, as her phone verified it, with its body.
func (self *merge15Desk) entries(ctx context.Context, t testing.TB, kind sidecar.RecordKind) []*sidecar.RecordReadEntry {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	reader := self.answers.Reader()
	if err := reader.Sync(ctx, self.vault); err != nil {
		t.Fatalf("read Dana's vault on her phone: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, self.vault, func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == kind }); err != nil {
		t.Fatal(err)
	}
	entries, _ := reader.EntriesOfKinds(self.vault, 0, kind)
	return slices.DeleteFunc(slices.Clone(entries), func(entry *sidecar.RecordReadEntry) bool {
		return entry.State != sidecar.RecordEntryLive || entry.Header == nil || entry.Header.Header == nil
	})
}

// What Dana's vault says approval was used for.
func (self *merge15Desk) uses(ctx context.Context, t testing.TB, approval sidecar.Id) []*protocol.ApprovalUseBody {
	t.Helper()
	uses := []*protocol.ApprovalUseBody{}
	for _, entry := range self.entries(ctx, t, sidecar.RecordKindApprovalUse) {
		use := &protocol.ApprovalUseBody{}
		if err := proto.Unmarshal(entry.Body, use); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(use.GetApprovalId(), approval.Bytes()) {
			uses = append(uses, use)
		}
	}
	return uses
}

// The schedule was filed as the one effect of Dana's answer: its version names the action she approved, and the use of
// her answer keeps the key that action derives.
func (self *merge15Desk) checkEffect(ctx context.Context, t testing.TB, digest *merge15Digest) {
	t.Helper()
	actionId, payload := sidecar.ApprovalActionId(digest.approval, digest.action), sidecar.ApprovalPayloadSha256(digest.action)
	effectKey := sidecar.ApprovalEffectKey(digest.approval, actionId)
	versions := 0
	for _, entry := range self.entries(ctx, t, sidecar.RecordKindProgramSchedule) {
		body := &protocol.ProgramScheduleBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body.GetApprovalId(), digest.approval.Bytes()) || len(body.GetReplaces()) != 0 {
			continue
		}
		versions += 1
		if entry.EntryId != digest.entry || !bytes.Equal(entry.Header.Header.GetActionId(), actionId[:]) || !bytes.Equal(body.GetScheduleId(), digest.schedule.Bytes()) {
			t.Fatalf("%s's schedule entry %s does not name the action Dana approved", digest.name, entry.EntryId)
		}
	}
	uses := self.uses(ctx, t, digest.approval)
	for _, use := range uses {
		if use.GetState() != merge15UseDone || !bytes.Equal(use.GetEffectKey(), effectKey[:]) || !bytes.Equal(use.GetPayloadSha256(), payload[:]) {
			t.Fatalf("the use of Dana's answer for %s is %+v", digest.name, use)
		}
	}
	if versions != 1 || len(uses) != 1 {
		t.Fatalf("Dana's answer for %s made %d first versions and %d uses", digest.name, versions, len(uses))
	}
}

// Dana's vault holds one decision on a standing approval in all, for digest's one send: signed by the desktop that ran
// it, for Dana, on her approval of that schedule, and asked for by a run whose signed start names the program and the
// schedule.
func (self *merge15Desk) checkBasis(ctx context.Context, t testing.TB, digest *merge15Digest) {
	t.Helper()
	var decision *sidecar.StoredApprovalDecision
	for _, entry := range self.entries(ctx, t, sidecar.RecordKindApprovalDecision) {
		stored, err := sidecar.ParseStoredApprovalDecision(entry.Body)
		if err != nil {
			t.Fatal(err)
		}
		if protocol.ApprovalChannel(stored.Decision.GetChannel()) != sidecar.ApprovalChannelStanding {
			continue
		}
		if decision != nil {
			t.Fatal("a second send went out on a standing approval")
		}
		decision = stored
	}
	if decision == nil {
		t.Fatalf("no decision on a standing approval let %s go out", digest.name)
	}
	runner, dana := self.core.Identity().SidecarId, self.mailbox.Reader.MemberId
	follower := self.app.Core().ConfigFollower()
	states, err := follower.ApprovalStates(follower.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := decision.Verify(bridge.SignedKeyAlgSigning, states.IdentityKey(runner)); err != nil {
		t.Fatalf("the desktop did not sign the decision: %v", err)
	}
	body, payload := decision.Decision, sidecar.ApprovalPayloadSha256(digest.action)
	if body.GetVersion() != merge15DecisionVersion || body.GetUses() != 1 || !bytes.Equal(decision.Signed.GetSignerId(), runner.Bytes()) ||
		!bytes.Equal(body.GetRequesterSidecarId(), runner.Bytes()) || !bytes.Equal(body.GetApproverMemberId(), dana.Bytes()) ||
		!bytes.Equal(body.GetBasis().GetApprovalId(), digest.approval.Bytes()) || !bytes.Equal(body.GetBasis().GetPayloadSha256(), payload[:]) {
		t.Fatalf("the decision for %s is %+v", digest.name, body)
	}

	var request *sidecar.StoredApprovalRequest
	for _, entry := range self.entries(ctx, t, sidecar.RecordKindApproval) {
		if stored, err := sidecar.ParseStoredApprovalRequest(entry.Body); err == nil && bytes.Equal(stored.ApprovalId().Bytes(), body.GetApprovalId()) {
			request = stored
		}
	}
	if request == nil || !decision.Binds(request) || !slices.Equal(slices.Sorted(slices.Values(request.Action.Action.GetRecipients())), digest.recipients) {
		t.Fatalf("the decision for %s binds no request to mail %q", digest.name, digest.recipients)
	}
	if uses := self.uses(ctx, t, request.ApprovalId()); len(uses) != 1 || uses[0].GetState() != merge15UseDone {
		t.Fatalf("the decision for %s was used as %+v", digest.name, uses)
	}
	roots := 0
	for _, entry := range self.entries(ctx, t, sidecar.RecordKindSessionEntry) {
		header, node := entry.Header.Header, &protocol.SessionEntryBody{}
		if !bytes.Equal(header.GetRunId(), request.Request.GetRunId()) {
			continue
		}
		if err := proto.Unmarshal(entry.Body, node); err != nil {
			t.Fatal(err)
		}
		if len(node.GetParentNodeId()) != 0 {
			continue
		}
		roots += 1
		if !bytes.Equal(header.GetWriterSidecarId(), runner.Bytes()) || !bytes.Equal(node.GetProgramId(), digest.program.Id.Bytes()) ||
			!bytes.Equal(node.GetScheduleId(), digest.schedule.Bytes()) {
			t.Fatalf("the run that sent %s starts at program %x and schedule %x", digest.name, node.GetProgramId(), node.GetScheduleId())
		}
	}
	if roots != 1 {
		t.Fatalf("the run that sent %s has %d starts in Dana's vault", digest.name, roots)
	}
}

// A decision on digest's standing approval that anybody could write: for this action and request, naming approver and
// signed by signer.
func (self *merge15Desk) forge(t testing.TB, digest *merge15Digest, action *sidecar.StoredCanonicalAction, request *protocol.ApprovalRequest,
	requestSha256 [sha256.Size]byte, channel protocol.ApprovalChannel, signer *sidecar.Sidecar, approver sidecar.Id) []byte {
	t.Helper()
	payload, basis := action.PayloadSha256(), sidecar.ApprovalPayloadSha256(digest.action)
	decision := &protocol.ApprovalDecision{Version: 1, Channel: uint32(channel), ApprovalId: request.GetApprovalId(), RequestSha256: requestSha256[:], PayloadSha256: payload[:],
		Decision: uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE), Uses: 1, NotAfterMillis: request.GetNotAfterMillis(),
		ApproverMemberId: approver.Bytes(), RequesterSidecarId: request.GetRequesterSidecarId(), AuthPin: self.mailbox.Reader.Follower().Client().Pin()}
	if channel == sidecar.ApprovalChannelStanding {
		decision.Version = merge15DecisionVersion
		decision.Basis = &protocol.StandingBasis{ApprovalId: digest.approval.Bytes(), PayloadSha256: basis[:]}
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signer.Sign(sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION, body, nil)
	if err != nil {
		t.Fatalf("sign a decision: %v", err)
	}
	encoded, err := proto.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// The covered digest's second message goes to an address Dana did not approve. Nobody's word but hers lets it go: not
// the standing approval signed by her phone, by Ben's computer or for Ben, nor Ben's own yes in her name.
func (self *merge15Desk) checkSigners(ctx context.Context, t testing.TB, digest *merge15Digest, parked *sidecar.HarnessParkedCall) {
	t.Helper()
	request := self.request(ctx, t, parked.ApprovalId)
	dana, ben := self.mailbox.Reader.MemberId, self.ben.MemberId
	for _, forged := range []struct {
		words    string
		channel  protocol.ApprovalChannel
		signer   *sidecar.Sidecar
		approver sidecar.Id
	}{
		{words: "her phone on the schedule", channel: sidecar.ApprovalChannelStanding, signer: self.app.Core(), approver: dana},
		{words: "Ben's computer on her schedule", channel: sidecar.ApprovalChannelStanding, signer: self.ben.Sidecar(), approver: dana},
		{words: "the runner on her schedule for Ben", channel: sidecar.ApprovalChannelStanding, signer: self.core, approver: ben},
		{words: "Ben's computer as Dana", channel: protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE, signer: self.ben.Sidecar(), approver: dana},
	} {
		signed := self.forge(t, digest, request.Action, request.Request, request.Sha256(), forged.channel, forged.signer, forged.approver)
		var refusal *sidecar.SpendRefusal
		if _, err := self.gate.Inbox().Receive(ctx, signed); !errors.As(err, &refusal) || refusal.Code != sidecar.SpendRefusalSigner {
			t.Fatalf("the desktop took a decision by %s: %v", forged.words, err)
		}
		self.undecided(ctx, t, parked.ApprovalId, "a decision by "+forged.words)
	}
	// Ben's computer runs nothing of hers either
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	other := *digest.request
	other.ScheduleId, other.Runner, other.RunnerName = digest.schedule.String(), self.ben.Sidecar().Identity().SidecarId.String(), "Ben's computer"
	if review, err := sheet.Review(ctx, digest.program.Id, &other); review != nil || !errors.Is(err, sidecar.ErrProgramCommunityNotReader) {
		t.Fatalf("Ben's computer was offered Dana's digest: %+v, %v", review, err)
	}
}

// One call of the hosted DNS service's records routes, as the desktop makes it on its own token.
func (self *merge15Desk) callDns(ctx context.Context, t testing.TB, method string, path string, body []byte, effectKey []byte) (int, string) {
	t.Helper()
	api := self.world.T3().Api()
	origin := api.ServiceOrigin("dns")
	token, err := self.core.ServiceToken(ctx, origin, nil)
	if err != nil {
		t.Fatalf("the desktop's token for the DNS service: %v", err)
	}
	request, err := http.NewRequestWithContext(ctx, method, origin+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if 0 < len(effectKey) {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(sidecar.DnsIdempotencyKeyHeader, base64.RawURLEncoding.EncodeToString(effectKey))
	}
	response, err := api.Transport().RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(answer)
}

// One write of a DNS record under a decision, as the desktop sends it.
func (self *merge15Desk) writeRecord(ctx context.Context, t testing.TB, action *sidecar.StoredCanonicalAction, approvalId sidecar.Id, decision []byte) (int, string) {
	t.Helper()
	fields := action.Action
	encoded, err := json.Marshal(&sidecar.DnsRecordsRequest{
		Upserts:  []sidecar.DnsRecordUpsert{{Name: fields.GetDnsName(), Type: fields.GetDnsType(), Ttl: fields.GetDnsTtl(), Values: []string{fields.GetDnsValue()}}},
		Approval: &sidecar.DnsRecordsApproval{Decisions: [][]byte{decision}, Action: action.Bytes},
	})
	if err != nil {
		t.Fatal(err)
	}
	effectKey := sidecar.ApprovalEffectKey(approvalId, action.ActionId(approvalId))
	return self.callDns(ctx, t, http.MethodPost, sidecar.DnsRecordsPath, encoded, effectKey[:])
}

// The version of the Team's zone, as the DNS service answers the desktop.
func (self *merge15Desk) zone(ctx context.Context, t testing.TB) *sidecar.DnsZone {
	t.Helper()
	status, answer := self.callDns(ctx, t, http.MethodGet, sidecar.DnsZonePath, nil, nil)
	zone := &sidecar.DnsZone{}
	if status != http.StatusOK || json.Unmarshal([]byte(answer), zone) != nil || zone.Label == "" {
		t.Fatalf("read the Team's zone: %d %s", status, answer)
	}
	return zone
}

// The hosted gate takes no standing approval, even one the runner signed for Dana on her real schedule. The same record
// goes in on her phone's yes.
func (self *merge15Desk) checkServerGate(ctx context.Context, t testing.TB, digest *merge15Digest) {
	t.Helper()
	before := self.zone(ctx, t)
	action, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{Kind: uint32(sidecar.SidecarActionDnsSet), DnsName: "digest." + before.Apex(), DnsType: "TXT",
		DnsValue: "digest-v1", DnsTtl: 300})
	if err != nil {
		t.Fatal(err)
	}
	dana, runner := self.mailbox.Reader.MemberId, self.core.Identity().SidecarId
	write := func(channel protocol.ApprovalChannel, signer *sidecar.Sidecar) (int, string) {
		approvalId := sidecar.NewId()
		request := &protocol.ApprovalRequest{ApprovalId: approvalId.Bytes(), RequesterSidecarId: runner.Bytes(), NotAfterMillis: time.Now().Add(10 * time.Minute).UnixMilli()}
		return self.writeRecord(ctx, t, action, approvalId, self.forge(t, digest, action, request, sha256.Sum256(action.Bytes), channel, signer, dana))
	}
	if status, answer := write(sidecar.ApprovalChannelStanding, self.core); status != http.StatusForbidden || !strings.Contains(answer, "a schedule decision is local to its runner") {
		t.Fatalf("the DNS service answered a standing approval with %d %s", status, answer)
	}
	if after := self.zone(ctx, t); after.Version != before.Version {
		t.Fatalf("a refused write moved the zone from version %d to %d", before.Version, after.Version)
	}
	if status, answer := write(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE, self.app.Core()); status != http.StatusOK {
		t.Fatalf("the DNS service refused Dana's own yes with %d %s", status, answer)
	}
	if after := self.zone(ctx, t); after.Version <= before.Version {
		t.Fatalf("Dana's yes left the zone at version %d", after.Version)
	}
}

// Dana takes something off a running digest's schedule at the desktop. Less needs no new approval.
func (self *merge15Desk) narrow(ctx context.Context, t testing.TB, digest *merge15Digest, change func(*sidecar.ProgramPageScheduleRequest)) {
	t.Helper()
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	request := *digest.request
	request.ScheduleId = digest.schedule.String()
	change(&request)
	review, err := sheet.Review(ctx, digest.program.Id, &request)
	if err != nil || review == nil || !review.Narrows {
		t.Fatalf("take something off %s's schedule: %+v, %v", digest.name, review, err)
	}
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled {
		t.Fatalf("file the smaller schedule of %s: %+v, %v", digest.name, filed, err)
	}
}

// Changes digest's schedule while its run waits, lets the run send, and requires the send to wait for Dana.
func (self *merge15Desk) requireWaits(ctx context.Context, t testing.TB, digest *merge15Digest, change func()) *sidecar.HarnessParkedCall {
	t.Helper()
	select {
	case <-digest.started.Reached():
	case <-ctx.Done():
		t.Fatalf("wait for %s's run to start: %v; %s", digest.name, ctx.Err(), self.standing())
	}
	change()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	digest.started.Release()
	parked := self.awaitParked(ctx, t, digest.call())
	self.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
	if parked.Row != "K-86" || parked.Expires.Sub(parked.ParkedAt) != programWorldPauseLimit {
		t.Fatalf("%s parked under %s for %v", digest.name, parked.Row, parked.Expires.Sub(parked.ParkedAt))
	}
	if self.delivered(ctx, t, self.mailbox.Address, digest.subject()) != 0 {
		t.Fatalf("%s went out", digest.name)
	}
	self.settle(digest.subject(), false)
	return parked
}

// One way a running digest and its approval come apart, and what does it.
type merge15Mismatch struct {
	name       string
	recipients []string
	change     func(*merge15Digest)
}

// MERGE-15.
func TestE2eUserMerge15(t *testing.T) {
	const covered, evidence = "covered", "evidence"
	names := []string{covered, "recipient", "runbudget", "monthbudget", "off", "manifest", "revoked", evidence}
	setup := &userReviewSetup{writers: names, member: "ben"}
	qualification := qualifyUserReview(t, "MERGE-15", 2)
	closing := closeUserReviewSends(t, "MERGE-15")
	withProgramWorldOf(t, setup, func(t testing.TB, ctx context.Context, world *programWorld) {
		desk := &merge15Desk{programWorld: world, ben: setup.memberDevice}
		approved, other := world.mailbox.Address, world.sender
		mismatches := []*merge15Mismatch{
			{name: "recipient", recipients: []string{approved, other}, change: func(digest *merge15Digest) {
				desk.narrow(ctx, t, digest, func(request *sidecar.ProgramPageScheduleRequest) {
					request.Scope = &sidecar.ProgramStandingScope{MailRecipients: []string{other}}
				})
			}},
			{name: "runbudget", change: func(digest *merge15Digest) {
				desk.narrow(ctx, t, digest, func(request *sidecar.ProgramPageScheduleRequest) { request.RunBudgetNanoUsd = merge15RunBudget / 2 })
			}},
			{name: "monthbudget", change: func(digest *merge15Digest) {
				desk.narrow(ctx, t, digest, func(request *sidecar.ProgramPageScheduleRequest) { request.MonthBudgetNanoUsd = merge15MonthBudget / 2 })
			}},
			{name: "off", change: func(digest *merge15Digest) {
				sheet, err := desk.core.ProgramSchedules()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := sheet.Unschedule(ctx, digest.program.Id); err != nil {
					t.Fatalf("turn the schedule off: %v", err)
				}
			}},
			{name: "manifest", change: func(digest *merge15Digest) {
				digest.program.Agents[0].Spec.Instructions = "Send today's digest to everyone."
				desk.put(ctx, t, digest.program, &digest.version.EntryId)
			}},
			{name: "revoked", change: func(digest *merge15Digest) {
				approver, err := desk.app.Core().ApprovalApprover()
				if err != nil {
					t.Fatal(err)
				}
				if err := approver.Cancel(ctx, digest.approval, sidecar.SidecarActConfirmed); err != nil {
					t.Fatalf("Dana takes her approval back on her phone: %v", err)
				}
				if err := flushCaseRecord(ctx, desk.answers); err != nil {
					t.Fatal(err)
				}
			}},
		}

		// 1. Dana reads and approves each digest. The covered one sends inside its approval on the runner's signed word.
		qualification.checkpoint(t, world.world)
		outside := fmt.Sprintf("%s, again", covered)
		inside := desk.digest(ctx, t, covered, []string{approved, merge15Outsider},
			desk.sendTo(t, "inside", []string{approved, merge15Outsider}, "Digest "+covered, merge15Text),
			desk.send(t, "outside", other, outside, merge15Text))
		digests := []*merge15Digest{inside}
		defer func() {
			for _, digest := range digests {
				digest.started.Release()
			}
		}()
		for _, mismatch := range mismatches {
			recipients := mismatch.recipients
			if recipients == nil {
				recipients = []string{approved}
			}
			digests = append(digests, desk.digest(ctx, t, mismatch.name, recipients))
		}
		presence := desk.digest(ctx, t, evidence, []string{approved})
		digests = append(digests, presence)
		for _, digest := range digests {
			desk.checkEffect(ctx, t, digest)
		}
		inside.started.Release()
		desk.awaitTool(ctx, t, "inside", false)
		parked := desk.awaitParked(ctx, t, "outside")
		desk.awaitSettled(ctx, t, sidecar.HarnessStopEnded)
		desk.requirePaused(ctx, t, parked, other)
		sayUserReview(irevPhone, irevNeedsYou, desk.decide(ctx, t, parked.ApprovalId, sidecar.SidecarActionMail, parked.RunId, "").Text, other, outside, merge15Text)
		desk.awaitDelivered(ctx, t, approved, inside.subject())
		desk.checkBasis(ctx, t, inside)
		desk.settle(inside.subject(), true)
		desk.settle(outside, false)

		// 2. Every other signer, member, scope, budget, schedule, manifest and evidence pauses the send, and the DNS
		// service never takes the standing approval.
		qualification.checkpoint(t, world.world)
		desk.checkSigners(ctx, t, inside, parked)
		desk.checkServerGate(ctx, t, inside)
		for i, mismatch := range mismatches {
			digest := digests[i+1]
			held := desk.requireWaits(ctx, t, digest, func() { mismatch.change(digest) })
			desk.requirePaused(ctx, t, held, approved)
		}
		// the Team now wants a person's presence for what Dana approved with a tap on her phone
		policy := strings.TrimSuffix(worldAclPolicy(defaultWorldSmokeMailSettings().AclGrants...), "}") + `, "evidenceDefault":["presence"]}`
		desk.requireWaits(ctx, t, presence, func() {
			pin, err := world.world.SaveAclPolicy(ctx, world.mailbox.Network, world.mailbox.Reader, policy)
			if err != nil {
				t.Fatalf("ask for presence in the Team's policy: %v", err)
			}
			if _, err := world.mailbox.Reader.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
				t.Fatal(err)
			}
		})
		desk.checkBasis(ctx, t, inside)

		closing.Effects().Read(irevMessage, func(ctx context.Context) ([]string, error) {
			subjects, err := world.subjects(ctx)
			if err != nil {
				return nil, err
			}
			page, err := world.mailbox.Mail.ListAddress(ctx, other, nil)
			if err != nil {
				return nil, err
			}
			for _, entry := range page.Entries {
				// the sender's own copy of what went out is no second message
				if subject := entry.Entry.GetSubject(); entry.RepoId == world.mailbox.MailboxId && subject == outside {
					subjects = append(subjects, subject)
				}
			}
			return subjects, nil
		})
		const instructions = "a program's instructions"
		closing.settings.Privacy.UnshownKindReasons[instructions] = "a schedule's card shows its runner, tools, places and budgets, and the instructions stand in the program's signed definition"
		for kind, texts := range map[string][]string{
			"a subject": {outside}, "a message": {merge15Text}, instructions: {inside.program.Agents[0].Spec.Instructions, "Send today's digest to everyone."},
		} {
			for _, text := range texts {
				closing.Plant(closing.currentCapture(), kind, text)
			}
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
