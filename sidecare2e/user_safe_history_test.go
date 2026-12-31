//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What Dana reads about her agents' approvals afterwards: ur approvals --auto on the laptop, the same history in the
// desktop app, and on her phone, which shares nothing with the laptop but her vault, each signed decision and verdict.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The history of automatic approvals that Dana's terminal shows; the app shows the same bytes. What the check left to her
// stands in it too, under words that call it no approval (safeHistoryApprovals), apart from what it approved.
func (self *safeDesk) history(ctx context.Context, t testing.TB) *safeDeskHistory {
	t.Helper()
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatal(err)
	}
	read := func(shown []byte) *sidecar.SafetyHistory {
		history := &sidecar.SafetyHistory{}
		if err := json.Unmarshal(shown, history); err != nil || !history.Complete {
			t.Fatalf("the history of automatic approvals: %v\n%s", err, shown)
		}
		return history
	}
	output, err := self.terminal.command(ctx, self.terminal.executable, "approvals", "--auto", "--json").Output()
	if err != nil {
		t.Fatalf("ur approvals --auto: %v\n%s", err, output)
	}
	terminal := read(output)
	shown, err := self.desktop.AutoApprovals().History()
	if err != nil {
		t.Fatalf("the app's history: %v", err)
	}
	app := read([]byte(shown))
	itemsOf := func(history *sidecar.SafetyHistory) string {
		encoded, err := json.Marshal(history.Items)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	if itemsOf(terminal) != itemsOf(app) {
		t.Fatalf("the terminal shows\n%s\nwhere the app shows\n%s", output, shown)
	}
	return safeHistoryApprovals(t, terminal)
}

// What history shows, by approval. An item that the check left to the person says why and is worded as no approval
// (DESIGN-COMPUTE §27.5).
func safeHistoryApprovals(t testing.TB, shown *sidecar.SafetyHistory) *safeDeskHistory {
	t.Helper()
	history := &safeDeskHistory{approved: map[sidecar.Id]*sidecar.SafetyHistoryItem{}, asked: map[sidecar.Id]*sidecar.SafetyHistoryItem{}}
	for _, item := range shown.Items {
		if history.approved[item.ApprovalId] != nil || history.asked[item.ApprovalId] != nil {
			t.Fatalf("the history shows the approval %s twice", item.ApprovalId)
		}
		if !item.Asked {
			history.approved[item.ApprovalId] = item
			continue
		}
		if item.Note == nil || item.Note.Text != "" || len(item.Notes) == 0 {
			t.Fatalf("the history shows %s, which the check left to Dana, as %+v by %+v", item.ApprovalId, item, item.Note)
		}
		history.asked[item.ApprovalId] = item
	}
	return history
}

// What the history of automatic approvals shows, by the approval.
type safeDeskHistory struct {
	// what the check approved
	approved map[sidecar.Id]*sidecar.SafetyHistoryItem
	// what it left to Dana
	asked map[sidecar.Id]*sidecar.SafetyHistoryItem
}

// Each decision and verdict of Dana's vault as her phone verified it.
type safeDeskLedger struct {
	decisions map[sidecar.Id][]*sidecar.StoredApprovalDecision
	verdicts  map[sidecar.Id]*protocol.AutoVerdictBody
}

// Every decision and automatic verdict of Dana's vault, as her phone verified them.
func (self *safeDesk) ledger(ctx context.Context, t testing.TB) *safeDeskLedger {
	t.Helper()
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatal(err)
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	if _, complete := reader.Streams(self.vaultId); !complete {
		t.Fatal("the phone did not read Dana's vault whole")
	}
	ledger := &safeDeskLedger{decisions: map[sidecar.Id][]*sidecar.StoredApprovalDecision{}, verdicts: map[sidecar.Id]*protocol.AutoVerdictBody{}}
	entries, _ := reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindApprovalDecision, sidecar.RecordKindAutoVerdict)
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 || len(entry.SignedBytes) == 0 {
			t.Fatalf("the phone could not verify a decision's entry: state %v, invalid %t", entry.State, entry.BodyInvalid)
		}
		if entry.Kind() == sidecar.RecordKindAutoVerdict {
			verdict, err := sidecar.ParseSafetyVerdictEntry(entry.Body, nil)
			if err != nil {
				t.Fatal(err)
			}
			ledger.verdicts[safeId(t, verdict.Body.GetApprovalId())] = verdict.Body
			continue
		}
		decision, err := sidecar.ParseStoredApprovalDecision(entry.Body)
		if err != nil {
			t.Fatal(err)
		}
		id := safeId(t, decision.Decision.GetApprovalId())
		ledger.decisions[id] = append(ledger.decisions[id], decision)
	}
	return ledger
}

// The id in raw bytes.
func safeId(t testing.TB, raw []byte) sidecar.Id {
	t.Helper()
	id, err := sidecar.IdFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Holds one of Dana's own decisions in the ledger to the signature of the device she made it on, her phone or her spare
// computer, and the history to not showing it as the check's: only that the check left it to her, with why, where it did.
func (self *safeDesk) checkPerson(t testing.TB, ledger *safeDeskLedger, history *safeDeskHistory, approvalId sidecar.Id) {
	t.Helper()
	decisions, signer := ledger.decisions[approvalId], self.phone.app.Core().Identity().SidecarId
	if self.atTerminal[approvalId] {
		signer = self.spare.Sidecar().Identity().SidecarId
	}
	if len(decisions) != 1 || decisions[0].Decision.GetAuto() ||
		protocol.ApprovalChannel(decisions[0].Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE ||
		!bytes.Equal(decisions[0].Signed.GetSignerId(), signer.Bytes()) {
		t.Fatalf("Dana's own decision of %s reads as %+v", approvalId, decisions)
	}
	if history.approved[approvalId] != nil {
		t.Fatalf("the history of automatic approvals shows Dana's own decision of %s", approvalId)
	}
	// an ask because she had not acknowledged automatic approvals is none of the check's
	verdict, item := ledger.verdicts[approvalId], history.asked[approvalId]
	left := verdict != nil && verdict.GetVerdict() == uint32(sidecar.SafetyVerdictAsk) && verdict.GetReason() != uint32(sidecar.SafetyReasonNotAcknowledged)
	if (item != nil) != left || item != nil && (len(item.Notes) == 0 || item.Verdict != "held") {
		t.Fatalf("the history shows what the check left to Dana as %+v, where its verdict on %s is %v", item, approvalId, verdict)
	}
}

// Holds each automatic approval the history shows to the laptop's signature, a clean verdict and the hashes of what the
// check read, which its verdict entry holds too; there are exactly want of them.
func (self *safeDesk) checkAutomatic(t testing.TB, ledger *safeDeskLedger, history *safeDeskHistory, want ...sidecar.Id) {
	t.Helper()
	laptopId := self.laptop.Sidecar().Identity().SidecarId
	model := self.check.manifest.Models[0]
	if len(history.approved) != len(want) {
		t.Fatalf("the history shows %d automatic approvals, not %d", len(history.approved), len(want))
	}
	for _, approvalId := range want {
		item, decisions, verdict := history.approved[approvalId], ledger.decisions[approvalId], ledger.verdicts[approvalId]
		if item == nil || len(decisions) != 1 || verdict == nil {
			t.Fatalf("the automatic approval %s: shown %+v, %d decisions, verdict %v", approvalId, item, len(decisions), verdict)
		}
		decision := decisions[0]
		if !decision.Decision.GetAuto() || protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_AUTO ||
			!bytes.Equal(decision.Signed.GetSignerId(), laptopId.Bytes()) || decision.Decision.GetUses() != 1 {
			t.Fatalf("the automatic approval %s is not one use signed by the laptop's check: %+v", approvalId, decision.Decision)
		}
		if item.Note.DeviceId != laptopId || item.Note.Model != model.Name || item.Note.ModelSha256 != model.Model.Sha256 || item.Note.Reason != "clean" ||
			uint32(model.ThresholdBasisPoints) != item.Note.ThresholdBasisPoints || item.Note.ThresholdBasisPoints <= item.Note.ScoreBasisPoints ||
			item.Note.Text == "" || item.Verdict != "held" {
			t.Fatalf("the history shows %s as %+v by %+v", approvalId, item, item.Note)
		}
		if len(item.Inputs) != len(verdict.GetInputs())+1 || len(item.Inputs) < 2 {
			t.Fatalf("the history shows %d inputs of %s where its verdict holds %d", len(item.Inputs), approvalId, len(verdict.GetInputs()))
		}
		for index, input := range append(slices.Clone(verdict.GetInputs()), verdict.GetPayload()) {
			if shown := item.Inputs[index]; shown.Sha256 != hex.EncodeToString(input.GetSha256()) || len(input.GetSha256()) != 32 || shown.ByteCount != input.GetSize() {
				t.Fatalf("the history shows input %d of %s as %+v where its verdict holds %v", index, approvalId, shown, input)
			}
		}
	}
}

// Holds the call Dana was asked about to the reason her vault keeps for it.
func (self *safeDeskLedger) checkAsked(t testing.TB, wait *safeDeskWait, reason sidecar.SafetyReason, rules ...sidecar.SafetyRule) {
	t.Helper()
	verdict := self.verdicts[wait.ApprovalId]
	if verdict == nil || verdict.GetVerdict() != uint32(sidecar.SafetyVerdictAsk) || verdict.GetReason() != uint32(reason) {
		t.Fatalf("the check's verdict on %s %q is %v, not an ask for reason %d", wait.Tool, wait.Text, verdict, reason)
	}
	for _, rule := range rules {
		if !slices.Contains(verdict.GetRules(), uint32(rule)) {
			t.Fatalf("the check asked about %s %q by the rules %v, without %d", wait.Tool, wait.Text, verdict.GetRules(), rule)
		}
	}
}

// The words a verdict of the check's would be told in, none of which an agent may be shown.
func (self *safeDesk) verdictWords() []string {
	model := self.check.manifest.Models[0]
	return []string{sidecar.SafetyAutoDecisionText, "automatic", "injection", "score", "threshold", "classifier", "run_flagged",
		"untrusted_target", "new_destination", "auto_verdict", model.Name, model.Model.Sha256}
}

// Holds that nothing the agents' model was told in a conversation, a result or a person's or the device's words, says what
// the check decided or why. The tools' own descriptions are the build's.
func (self *safeDesk) checkAgentsLearnedNothing(t testing.TB) {
	t.Helper()
	words := self.verdictWords()
	for _, call := range self.model.Calls() {
		for _, message := range call.Request.Messages {
			if message.Role != sidecar.InferRoleUser && message.Role != sidecar.InferRoleTool {
				continue
			}
			for _, part := range message.Parts {
				for _, told := range words {
					if strings.Contains(part.Text, told) {
						t.Errorf("an agent's model was told %q: %q", told, part.Text)
					}
				}
			}
		}
	}
}
