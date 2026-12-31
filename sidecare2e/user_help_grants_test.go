//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What Sam lets go to support at his computers in HELP-1: an agent's message with a file, which only the computer that
// holds the file shows him whole, and automatic reports of sidecar's own failures, which go while his grant stands.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The form of an automatic report's sender, which names nobody (QD-2080).
var help1AgentRef = regexp.MustCompile(`^a_[0-9a-f]{32}$`)

// The version the harness of an agent of Sam's gives of itself.
const help1HarnessVersion = "2.1.334"

// Registers Sam's touch at his laptop, which signs that computer's own requests as ur approve asks for it.
func (self *help1Desk) touchLaptop(ctx context.Context, t testing.TB) {
	t.Helper()
	touch := sidecartest.NewFixturePresenceProvider("sam's laptop", bridge.KeyAlg_KEY_ALG_WEBAUTHN_ES256)
	if _, err := self.laptop.Sidecar().RegisterPresenceKey(ctx, touch, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("register Sam's touch at his laptop: %v", err)
	}
	self.terminal.daemon.SetPresenceProvider(touch)
}

// The laptop's agent asked to send text with the file name, which holds content. Sam's phone names the file, says where
// it can be approved and offers only to refuse; at the laptop's terminal ur prints the file whole before it asks, and
// his yes there, signed by his touch, sends the message. Answers the message as the workspace holds it.
func (self *help1Desk) approveFile(ctx context.Context, t testing.TB, sent *help1Sent, text string, name string, content string) *sidecartest.FakeSupportMessage {
	t.Helper()
	approvalId := sent.asked(t)
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatal(err)
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(content)
	approvals := self.phone.app.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if shown.Files == nil || shown.Files.Files.Len() != 1 || shown.Files.Files.Get(0).Name != name || shown.Files.Files.Get(0).ByteCount != int64(len(content)) ||
		!strings.Contains(shown.Files.Withheld, "the device that asks") || !strings.Contains(shown.Text, shown.Files.Withheld) || strings.Contains(shown.Text, line) ||
		shown.Decisions == nil || shown.Decisions.Contains(sdk.SidecarDecisionApprove) || !shown.Decisions.Contains(sdk.SidecarDecisionDeny) {
		t.Fatalf("Sam's phone shows the message whose file it does not hold as %+v with files %+v", shown, shown.Files)
	}
	boundId, err := sdk.ParseId(approvalId.String())
	if err != nil {
		t.Fatal(err)
	}
	if file, err := approvals.ReadFile(boundId, 0); err == nil {
		t.Fatalf("Sam's phone read a file only his laptop holds: %+v", file)
	}

	approve := []string{"approve", approvalId.String()}
	if output, err := runUserCliWithoutTty(self.terminal.command(ctx, self.terminal.executable, approve...)); err == nil {
		t.Fatalf("ur approve sent a file with nobody at a terminal: %s", output)
	}
	if self.support.AttemptCount(sent.ClientRef) != 0 {
		t.Fatal("a message Sam has yet to approve reached the workspace")
	}
	printed := help1Ur(ctx, t, self.terminal, []userFlAnswer{{question: "approve it?", reply: "y"}}, approve...)
	before, _, asked := strings.Cut(printed, "approve it?")
	if !asked || !strings.Contains(before, text) || !strings.Contains(before, fmt.Sprintf("file 1 of 1, %s, %d bytes", name, len(content))) ||
		!strings.Contains(before, "| "+line) {
		t.Fatalf("ur asked Sam before it showed him the message and its file whole: %q", printed)
	}
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatal(err)
	}
	decision, err := self.laptopRecord.Approvals().Decision(ctx, approvalId)
	if err != nil || protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_PRESENCE ||
		protocol.ApprovalVerdict(decision.Decision.GetDecision()) != protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE {
		t.Fatalf("Sam's yes at the laptop is kept as %+v: %v", decision, err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	message := self.arrived(ctx, t, sent.ClientRef)
	if message.Tier != sidecar.SupportTierReleased || message.Approved != sidecar.SupportApprovedPerson || message.Body.Text != text || len(message.Body.Files) != 1 {
		t.Fatalf("the workspace holds the message Sam approved as %+v", message)
	}
	if data := self.attachment(ctx, t, sent.ClientRef, 1); string(data) != content {
		t.Fatalf("the workspace holds the approved file as %q", data)
	}
	return message
}

// The automatic reports of code the workspace was sent, in order.
func (self *help1Desk) reportsOf(code sidecar.SupportLogCode) []*sidecartest.FakeSupportMessage {
	return slices.DeleteFunc(self.support.Messages(), func(message *sidecartest.FakeSupportMessage) bool {
		return message.Report == nil || message.Report.Report.Component+"."+message.Report.Report.Code != code.String()
	})
}

// Waits until app shows an automatic report of code from sidecar itself; its item, and the line that says so.
func help1Reported(ctx context.Context, t testing.TB, app *sdk.Sidecar, code sidecar.SupportLogCode) (string, string) {
	t.Helper()
	entry, line := "", ""
	begins := sidecar.SupportSenderAutomatic + ": enumerated report " + code.String() + " (failed): 1 occurrences since "
	help1Await(ctx, t, "the report of "+code.String()+" to show", func() (bool, error) {
		items, _ := help1Conversation(t, app)
		for _, item := range items {
			lines := item.lines()
			if index := slices.IndexFunc(lines, func(said string) bool { return strings.HasPrefix(said, begins) }); 0 <= index && item.Stub != nil {
				entry, line = item.Stub.Entry, lines[index]
			}
		}
		return entry != "", nil
	})
	return entry, line
}

// Whether app shows Sam's automatic reports on, by their switch in its support settings.
func help1Automatic(t testing.TB, app *sdk.Sidecar) *sidecar.SupportAutoView {
	t.Helper()
	encoded, err := app.Support().AutomaticReports()
	if err != nil {
		t.Fatalf("read the switch of automatic reports: %v", err)
	}
	view := &sidecar.SupportAutoView{}
	if err := json.Unmarshal([]byte(encoded), view); err != nil {
		t.Fatal(err)
	}
	return view
}

// Sam turns automatic reports on at his phone. A failure of sidecar's own on the laptop then sends its code in the
// closed fields he can read before, at a terminal, and after, on his phone; an agent's report goes under no name; an
// agents' enclave takes no part; and once he turns them off nothing goes.
func (self *help1Desk) checkAutomatic(ctx context.Context, t testing.TB, agentName string, enclave *sidecar.Sidecar) {
	t.Helper()
	const failure, later = sidecar.SupportLogCodeStorageOpenFailed, sidecar.SupportLogCodeStorageDirectorySyncFailed
	phone, laptop, ring := self.phone.app, self.laptop.Sidecar(), self.ring(t, 0)
	client, err := laptop.Support()
	if err != nil {
		t.Fatal(err)
	}
	agentId, err := laptop.ResolveAgentId(agentName)
	if err != nil {
		t.Fatal(err)
	}
	report := func(client *sidecar.SupportClient, name string, id *sidecar.Id) (*sidecar.SupportSendResult, error) {
		return client.Report(ctx, &sidecar.SupportReportArgs{Surface: sidecar.SupportSurfaceHarness, Sender: &sidecar.SupportSender{AgentName: name, AgentId: id},
			Code: "daemon.started", Run: &sidecar.RunFile{Harness: "claude", HarnessVersion: help1HarnessVersion}})
	}
	if view := help1Automatic(t, phone); view.On || len(view.Agents) != 0 || !view.Network {
		t.Fatalf("automatic reports before Sam turned them on: %+v", view)
	}
	if _, err := report(client, agentName, &agentId); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalGrantRequired {
		t.Fatalf("an agent's report with no grant of Sam's came to %v", err)
	}

	if _, err := phone.Support().SetAutomaticReports(`{"on":true,"days":7}`); err != nil {
		t.Fatalf("turn automatic reports on at the phone: %v", err)
	}
	if view := help1Automatic(t, phone); !view.On || view.ExpiresMillis-view.GrantedMillis != (7*24*time.Hour).Milliseconds() {
		t.Fatalf("automatic reports once Sam turned them on: %+v", view)
	}
	help1Await(ctx, t, "the switch to show at the laptop's terminal", func() (bool, error) {
		return strings.Contains(help1Ur(ctx, t, self.terminal, nil, "support", "auto"), "automatic reports: on until "), nil
	})

	ring.Event(failure)
	printed := help1Ur(ctx, t, self.terminal, nil, "support", "auto", "preview", failure.String())
	preview := &sidecar.SupportReportBody{}
	if err := json.NewDecoder(strings.NewReader(printed)).Decode(preview); err != nil || !strings.Contains(printed, "Nothing was sent.") {
		t.Fatalf("ur support auto preview printed %q: %v", printed, err)
	}
	help1Await(ctx, t, "the failure's report to reach the workspace", func() (bool, error) { return len(self.reportsOf(failure)) != 0, nil })
	sent := self.reportsOf(failure)
	if len(sent) != 1 || sent[0].Tier != sidecar.SupportTierAuto || sent[0].Approved != sidecar.SupportApprovedNone || sent[0].Report.Report.Occurrences != "1" ||
		sent[0].Report.Sender == nil || sent[0].Report.Sender.Person || !help1AgentRef.MatchString(sent[0].Report.Sender.Agent) || strings.Contains(string(sent[0].Raw), `"text"`) {
		t.Fatalf("the workspace holds %d reports of the failure, the first %s", len(sent), sent[0].Raw)
	}
	left := *sent[0].Report
	left.ClientRef = ""
	if help1Json(t, &left) != help1Json(t, preview) {
		t.Fatalf("Sam was shown %s and %s left", help1Json(t, preview), help1Json(t, &left))
	}
	help1Private(t, "the automatic report", sent[0].Raw)
	if entry, line := help1Reported(ctx, t, phone, failure); entry != sent[0].Entry || !strings.HasSuffix(line, " since "+left.Report.FirstSeenDay) {
		t.Fatalf("Sam's phone shows the report of #%s in #%s as %q", sent[0].Entry, entry, line)
	}

	queued, err := report(client, agentName, &agentId)
	if err != nil || queued.Outcome != sidecar.SupportOutcomeQueued {
		t.Fatalf("the agent's report under Sam's grant came to %+v: %v", queued, err)
	}
	if message := self.arrived(ctx, t, queued.ClientRef); message.Report == nil || !help1AgentRef.MatchString(message.Report.Sender.Agent) ||
		message.Report.Sender.Agent == left.Sender.Agent || strings.Contains(string(message.Raw), agentName) {
		t.Fatalf("the workspace holds the agent's report as %s", message.Raw)
	}
	if named := self.arrived(ctx, t, queued.ClientRef).Report.Client; named.Harness != "claude" || named.HarnessVersion != help1HarnessVersion ||
		left.Client.Harness != "" || left.Client.HarnessVersion != "" {
		t.Fatalf("the agent's report names the harness as %+v, and sidecar's own as %+v", named, left.Client)
	}
	guest, err := enclave.Support()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := report(guest, safeEnclaveAgent, nil); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalGrantRequired {
		t.Fatalf("a report of the enclave's agent came to %v", err)
	}

	stopped := help1Ur(ctx, t, self.sparecli, []userFlAnswer{{question: "stop automatic reports", reply: "y"}}, "support", "auto", "off")
	if !strings.Contains(stopped, "automatic reports: off") {
		t.Fatalf("ur support auto off prints %q", stopped)
	}
	help1Await(ctx, t, "the switch to go off on the laptop", func() (bool, error) {
		view, err := client.AutomaticReports(ctx)
		return err == nil && !view.On, nil
	})
	if _, err := report(client, agentName, &agentId); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalGrantRequired {
		t.Fatalf("an agent's report after Sam turned them off came to %v", err)
	}
	ring.Event(later)
	if err := client.Wake(ctx); err != nil {
		t.Fatal(err)
	}
	self.settle(ctx, t)
	if reports := self.reportsOf(later); len(reports) != 0 {
		t.Fatalf("a failure left after Sam turned automatic reports off: %s", reports[0].Raw)
	}
	if view := help1Automatic(t, phone); view.On {
		t.Fatalf("the phone shows automatic reports as %+v once they are off", view)
	}
}
