//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exercises the member's support conversation without contacting a live workspace.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHelpHost       = "example.com"
	userHelpEntry      = "100171"
	userHelpSecret     = "fixture-sensitive-strawberry-sample-0914"
	userHelpPersonText = "My synthetic build panel stops at the final step."
	userHelpBuildText  = "The synthetic build failed. The enclosed log has its event codes."
	userHelpMcpText    = "The harness saw the synthetic compiler failure."
	userHelpFileText   = "The harness can attach its synthetic compiler output."
	userHelpFile       = "sample compiler output: unexpected end of fixture\n"
	userHelpReply      = "We reproduced the sample build failure and fixed it."
)

var userHelpReplies = []string{
	"We received the report about the synthetic build panel.",
	"The event codes identify the failed synthetic build step.",
	userHelpReply,
}

// HELP-1. Sam writes to support from his phone, through an outage. His agents and his other harness report too: the clean
// one with a log and nobody asked, one with a file once he read it at the laptop that holds it, the others once he said
// yes on his phone. A person answers each of them without a model and marks one fixed. Then he turns automatic reports on,
// and a failure of sidecar's own sends its code. Nothing private goes: not from a log, not in an agent's message, not in
// what wakes his devices.
//
// Messages and replies carry no signature of their own (DESIGN-COMPUTE §28.10, CO-46), so what ties one to its sender is
// the approval, the signed vault entry of the exact bytes and the token, which this holds.
func TestE2eUserHelp1(t *testing.T) {
	const (
		offlineText = "The panel still stops, and I write this on the train."
		notesText   = "The panel's list of notes stays empty."
		enclaveText = "The same build fails in the enclave, at the same step."
		outputText  = "The compiler's output is worth a second look."
		fixedText   = "The build is repaired in the next release."
		fixedIn     = "1.4.0"
	)
	run := newSafeQualification(t, "HELP-1", "default", 1)
	t.Cleanup(func() { run.report(t) })
	withHelp1Desk(t, &help1DeskArgs{Name: "sam-help", StepTimeout: 8 * time.Minute}, func(t testing.TB, ctx context.Context, desk *help1Desk) {
		privacy := watchSafePrivacy(t, desk.world, slices.Concat(help1Corpus, []string{help1Token(), userHelpPersonText, offlineText, notesText,
			enclaveText, outputText, userHelpBuildText, userHelpMcpText, userHelpReply, fixedText})...)
		phone, laptop, support := desk.phone.app, desk.laptop.Sidecar(), desk.support
		enclave := desk.openEnclave(ctx, t, map[string]string{"build.sh": "echo 'the panel failed at its last step'\nexit 3\n"})

		// nothing goes before Sam read who reads it and accepted that
		if answer := userHelpPersonSend(t, phone, userHelpPersonText); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
			t.Fatalf("the phone sent before Sam accepted support's notice: %+v", answer)
		}
		desk.accept(ctx, t, 1, help1Provider)
		desk.awaitAccepted(ctx, t, enclave.device.Sidecar(), 1)

		// his first message is stored and its answer lost, his second written while support cannot be reached: each arrives once
		lost := support.Party().AddFault(sidecartest.OutsidePartyFaultArgs{Kind: sidecartest.OutsidePartyFaultLoseAnswer, Method: http.MethodPost, Count: 1})
		first := help1Queued(t, userHelpPersonSend(t, phone, userHelpPersonText))
		desk.resend(ctx, t, phone, first, 2)
		opened := support.Message(first)
		if lost.ActedCount() != 1 || len(support.Messages()) != 1 || opened.Tier != sidecar.SupportTierHuman || opened.Body.Text != userHelpPersonText ||
			!opened.Body.Sender.Person || opened.Body.Disclosure != 1 || opened.MemberId == nil || *opened.MemberId != desk.laptop.MemberId {
			t.Fatalf("the workspace holds %d messages after a lost answer, Sam's as %+v", len(support.Messages()), opened)
		}
		samEntry := opened.Entry
		support.Party().SetDown(true)
		second := help1Queued(t, help1Send(t, phone, map[string]any{"text": offlineText, "entry": samEntry, "kind": "bug"}))
		items, _ := help1Conversation(t, phone)
		if !slices.ContainsFunc(items, func(item *help1Item) bool {
			return slices.ContainsFunc(item.Outbox, func(waiting *sidecar.SupportPageOutbox) bool {
				return waiting.ClientRef == second && waiting.State == "sending" && waiting.Text == offlineText
			})
		}) {
			t.Fatal("the phone does not show the message that waits for support to be reached")
		}
		if len(support.Messages()) != 1 {
			t.Fatal("a message reached a workspace that is down")
		}
		support.Party().SetDown(false)
		desk.resend(ctx, t, phone, second, 1)
		if message := support.Message(second); message.Entry != samEntry || message.Body.Text != offlineText || len(support.Messages()) != 2 {
			t.Fatalf("the workspace holds %d messages, the one written offline as %+v", len(support.Messages()), message)
		}

		// the laptop's log is given what must not leave it, and Sam reads what a report would carry
		for _, planted := range append([]string{help1Token()}, help1Corpus...) {
			desk.ring(t, 0).Event(sidecar.SupportLogCodeDaemonStarted, sidecar.SupportLogFieldRelease(planted), sidecar.SupportLogFieldAutoSpawned(false))
		}
		before := help1Logs(ctx, t, desk.terminal)

		// his agent's build failed: its run read nothing foreign, so its report goes with the log and nobody is asked
		builder := desk.agent(t, "builder")
		results := builder.work(ctx, t, help1Corpus[0]+"? And the panel's build failed: tell support, with sidecar's log.",
			safeUserTurn("tell support, with sidecar's log", "b-report", "support_send", map[string]any{"text": userHelpBuildText, "kind": "bug", "logs": true}),
			safeDeskSay("b-report", "Support has it."))
		report := help1SentOf(t, builder.ran(t, results, "b-report").Text)
		buildRef := report.queued(t)
		build := desk.arrived(ctx, t, buildRef)
		if build.Tier != sidecar.SupportTierAgent || build.Approved != sidecar.SupportApprovedNone || build.Body.Text != userHelpBuildText ||
			build.Body.Sender.Agent != "builder" || build.Body.Sender.Where != "this device" || build.Body.Bundle == nil || report.Manifest == nil {
			t.Fatalf("the workspace holds the agent's report as %+v", build)
		}
		shipped := help1Bundle(t, "the log the workspace was sent", desk.attachment(ctx, t, buildRef, 0), "daemon.started")
		for _, event := range before.Events {
			if !slices.ContainsFunc(shipped.Events, func(sent *sidecar.SupportLogBundleEvent) bool {
				return sent.T == event.T && sent.Component == event.Component && sent.Code == event.Code
			}) {
				t.Fatalf("Sam was shown %s.%s and the report left without it", event.Component, event.Code)
			}
		}
		if after := help1Logs(ctx, t, desk.terminal, "--sent="+report.Written); help1Json(t, after) != help1Json(t, shipped) {
			t.Fatalf("Sam reads %s as what went, and the workspace holds %s", help1Json(t, after), help1Json(t, shipped))
		}

		// a secret in an agent's message refuses it, with nothing left to send; Sam is warned of his own
		desk.settle(ctx, t)
		held := len(support.Messages())
		results = builder.work(ctx, t, "Give support what it needs to sign in.",
			safeUserTurn("what it needs to sign in", "b-secret", "support_send", map[string]any{"text": "Sign in with " + help1Token()}),
			safeDeskSay("b-secret", "I may not send that."))
		if refused := results["b-secret"]; refused == nil || !refused.Error || !strings.Contains(refused.Text, string(sidecar.SupportRefusalSecretInMessage)) ||
			strings.Contains(refused.Text, help1Token()) {
			t.Fatalf("the agent's message with a secret came to %+v", refused)
		}
		if shown := help1Ur(ctx, t, desk.sparecli, []userFlAnswer{{question: "send this to URnetwork's support", reply: "y"},
			{question: "it looks like this holds a secret", reply: "n"}}, "support", "send", "My token is "+help1Token()); !strings.Contains(shown, "nothing sent") {
			t.Fatalf("Sam declined to send a secret and ur says %q", shown)
		}
		desk.settle(ctx, t)
		if len(support.Messages()) != held {
			t.Fatal("a message with a secret reached the workspace")
		}

		// a file asks Sam, whose laptop alone holds it: he reads it whole at the terminal there and says yes by his touch.
		// The next one he refuses on his phone, which offers him nothing else.
		desk.touchLaptop(ctx, t)
		results = builder.work(ctx, t, "Send support the compiler's output.",
			safeUserTurn("the compiler's output", "b-write", "write", map[string]any{"path": "output.txt", "content": userHelpFile}),
			safeNextTurn("b-write", "b-file", "support_send", map[string]any{"text": userHelpFileText, "files": []string{"output.txt"}}),
			safeDeskSay("b-file", "I asked for the file."))
		file := desk.approveFile(ctx, t, help1SentOf(t, results["b-file"].Text), userHelpFileText, "output.txt", userHelpFile)
		if file.Body.Sender.Agent != "builder" || file.Body.Files[0].Name != "output.txt" {
			t.Fatalf("the workspace holds the agent's file as %+v from %+v", file.Body.Files[0], file.Body.Sender)
		}
		results = builder.work(ctx, t, "Send support that output once more.",
			safeUserTurn("that output once more", "b-again", "support_send", map[string]any{"text": outputText, "files": []string{"output.txt"}}),
			safeDeskSay("b-again", "I asked for the file again."))
		refusedFile := help1SentOf(t, results["b-again"].Text)
		desk.decide(ctx, t, desk.laptopPlace(), refusedFile, outputText, sdk.SidecarDecisionDeny)

		// a run that read Sam's vault asks him
		reader := desk.agent(t, "reader")
		results = reader.work(ctx, t, "Look at my notes and tell support what is wrong with their list.",
			safeUserTurn("what is wrong with their list", "r-notes", "evs_list", map[string]any{"repo": desk.vaultId.String(), "path": ""}),
			safeNextTurn("r-notes", "r-send", "support_send", map[string]any{"text": notesText, "kind": "bug"}),
			safeDeskSay("r-send", "I asked to send it."))
		notes := help1SentOf(t, results["r-send"].Text)
		desk.decide(ctx, t, desk.laptopPlace(), notes, notesText, sdk.SidecarDecisionApprove)

		// the enclave's agent ran a build, whose output nobody vouches for, so its report with the enclave's log asks him too
		enclave.work(ctx, t, "Build the panel and tell support how it ends, with the log.",
			safeUserTurn("tell support how it ends", "c-build", "bash", map[string]any{"command": "sh build.sh"}),
			safeNextTurn("c-build", "c-report", "support_send", map[string]any{"text": enclaveText, "kind": "bug", "logs": true}),
			safeDeskSay("c-report", "I asked to report it."))
		if output := help1ToolText(t, desk.model, "c-build"); !strings.Contains(output, "the panel failed at its last step") {
			t.Fatalf("the enclave's build did not run: %q", output)
		}
		failed := help1SentOf(t, help1ToolText(t, desk.model, "c-report"))
		desk.decide(ctx, t, enclave.place, failed, enclaveText, sdk.SidecarDecisionApprove)

		// another harness on the laptop always asks
		session := desk.openMcp(ctx, t)
		if answer := help1McpRefused(ctx, t, session, "Sign in with "+help1Token(), sidecar.SupportRefusalSecretInMessage); strings.Contains(answer, help1Token()) {
			t.Fatal("the harness was told the secret it may not send")
		}
		foreign := help1McpSend(ctx, t, session, map[string]any{"text": userHelpMcpText, "entry": samEntry})
		row := desk.decide(ctx, t, desk.laptopPlace(), foreign, userHelpMcpText, sdk.SidecarDecisionApprove)

		released := map[string]*sidecartest.FakeSupportMessage{}
		for _, message := range []struct{ ref, agent, where, text string }{
			{ref: notes.ClientRef, agent: "reader", where: "this device", text: notesText}, {ref: failed.ClientRef, agent: safeEnclaveAgent, where: "an enclave of the member's", text: enclaveText},
			{ref: foreign.ClientRef, agent: help1HarnessAgent, where: "mcp", text: userHelpMcpText},
		} {
			sent := desk.arrived(ctx, t, message.ref)
			if sent.Tier != sidecar.SupportTierReleased || sent.Approved != sidecar.SupportApprovedPerson || sent.Body.Text != message.text ||
				sent.Body.Sender.Agent != message.agent || sent.Body.Sender.Where != message.where || sent.MemberId == nil || *sent.MemberId != desk.laptop.MemberId {
				t.Fatalf("the workspace holds %s's message as %+v from %+v", message.agent, sent, sent.Body.Sender)
			}
			released[message.agent] = sent
		}
		// no ur daemon runs in the enclave: its log begins with what its sidecar took of the network's config
		help1Bundle(t, "the enclave's log", desk.attachment(ctx, t, failed.ClientRef, 0), "config.base_applied")
		if released[help1HarnessAgent].Entry != samEntry || support.AttemptCount(refusedFile.ClientRef) != 0 || len(support.Messages()) != held+4 {
			t.Fatalf("the workspace holds %d messages, with %d tries of the one Sam refused", len(support.Messages()), support.AttemptCount(refusedFile.ClientRef))
		}
		desk.checkReport(ctx, t, run, row, released[help1HarnessAgent])

		// a person answers each, by hand; the phone, the agents and a terminal hear of it without a word of it
		notified := make(chan string, 64)
		listening, err := phone.Support().AddNotificationListener(help1Listener(func(line string) { notified <- line }))
		if err != nil {
			t.Fatal(err)
		}
		defer listening.Close()
		watched := desk.watchTerminal(ctx, t)
		buildEntry, notesEntry, enclaveEntry := build.Entry, released["reader"].Entry, released[safeEnclaveAgent].Entry
		seqs, calls := map[string]uint32{}, len(desk.model.Calls())
		for _, entry := range []string{samEntry, notesEntry, enclaveEntry} {
			answer, err := desk.human.Reply(ctx, entry, userHelpReply)
			if err != nil {
				t.Fatalf("answer #%s: %v", entry, err)
			}
			seqs[entry] = uint32(answer.Seq)
			desk.awaitHint(ctx, t, phone.Core().Identity().ClientId, entry, seqs[entry])
		}
		// the agent whose notes these were is told at its next turn, which Sam begins
		desk.holdsNotices(ctx, t, 1, calls)
		results = reader.work(ctx, t, "Did support answer about my notes?",
			safeUserTurn("support item "+notesEntry+": ", "r-list", "support_list", map[string]any{}), safeDeskSay("r-list", "Support answered."))
		if stubs := reader.ran(t, results, "r-list").Text; !strings.Contains(stubs, notesEntry) || strings.Contains(stubs, buildEntry) || strings.Contains(stubs, userHelpReply) {
			t.Fatalf("the agent whose notes these were lists %q once support answered", stubs)
		}
		var notices []*sidecar.AgentDelivery
		help1Await(ctx, t, "support's notice in the enclave agent's inbox", func() (bool, error) {
			notices = enclave.notices(ctx, t, enclaveEntry)
			return len(notices) != 0, nil
		})
		if notice := notices[0]; len(notices) != 1 || !notice.Wake || notice.Taints || notice.Message.Message.Body != "" || notice.Message.Message.Support.Seq != seqs[enclaveEntry] {
			t.Fatalf("the enclave's agent finds %d notices, the first %+v", len(notices), notice.Message.Message)
		}

		// the laptop's idle agent spends nothing on a reply: it is told at the next turn Sam begins, and stays clean until it
		// reads one (DESIGN-COMPUTE 28.9)
		calls = len(desk.model.Calls())
		answered, err := desk.human.Reply(ctx, buildEntry, userHelpReply)
		if err != nil {
			t.Fatal(err)
		}
		desk.holdsNotices(ctx, t, 1, calls)
		results = builder.work(ctx, t, "Did support answer about the build?",
			safeUserTurn("support item "+buildEntry+": ", "b-list", "support_list", map[string]any{}), safeDeskSay("b-list", "Support answered."))
		if notices, want := help1NoticesBefore(t, desk.model, "b-list"), []string{"support item " + buildEntry + ": note, status received"}; !slices.Equal(notices, want) {
			t.Fatalf("the agent's next request told it %q of support, want %q", notices, want)
		}
		if stubs := builder.ran(t, results, "b-list").Text; !strings.Contains(stubs, buildEntry) || strings.Contains(stubs, userHelpReply) ||
			strings.Contains(stubs, samEntry) || builder.harness.Run().Tainted() {
			t.Fatalf("a notice and a list told the agent %q and left its run tainted %t", stubs, builder.harness.Run().Tainted())
		}
		builder.idle(ctx, t)
		calls = len(desk.model.Calls())
		repaired, err := desk.human.MarkFixed(ctx, buildEntry, fixedIn, fixedText)
		if err != nil {
			t.Fatal(err)
		}
		desk.holdsNotices(ctx, t, 1, calls)
		results = builder.work(ctx, t, "Read what support says of the build.",
			safeUserTurn("support item "+buildEntry+": ", "b-read", "support_read", map[string]any{"entry": buildEntry}), safeDeskSay("b-read", "It is repaired."))
		if notices, want := help1NoticesBefore(t, desk.model, "b-read"), []string{
			"support item " + buildEntry + ": note, status received", "support item " + buildEntry + ": status, status fixed",
		}; !slices.Equal(notices, want) {
			t.Fatalf("the agent's requests told it %q of support, want %q", notices, want)
		}
		if read := builder.ran(t, results, "b-read").Text; !strings.Contains(read, userHelpReply) || !strings.Contains(read, fixedText) ||
			!slices.Contains(builder.harness.Run().TaintReasons(), sidecar.RunTaintUntrustedData) {
			t.Fatalf("the agent read %q with its run tainted by %v", read, builder.harness.Run().TaintReasons())
		}

		// past what an hour holds of support's since Sam last wrote, the next reply waits, and the agent's status says so
		builder.idle(ctx, t)
		calls = len(desk.model.Calls())
		later := []uint32{}
		for _, reply := range userHelpReplies {
			answer, err := desk.human.Reply(ctx, buildEntry, reply)
			if err != nil {
				t.Fatal(err)
			}
			later = append(later, uint32(answer.Seq))
		}
		agents := userBotAgentsClient(t, desk.laptop)
		help1Await(ctx, t, "the agent's status to say its messages wait", func() (bool, error) {
			status, err := agents.Status(ctx, "builder")
			return err == nil && status.Status != nil && strings.Contains(status.Status.Activity, "too many messages from one sender"), nil
		})
		desk.holdsNotices(ctx, t, help1WakeMaxCount, calls)

		// each reply told the phone once, by its place and state alone
		told := map[string]int{}
		help1Await(ctx, t, "the phone to be told of each reply", func() (bool, error) {
			for {
				select {
				case line := <-notified:
					notification := &sidecar.SupportNotification{}
					if err := json.Unmarshal([]byte(line), notification); err != nil {
						return false, err
					}
					if strings.Contains(line, userHelpReply) || strings.Contains(line, fixedText) || strings.Contains(line, userHelpReplies[0]) || strings.Contains(line, userHelpReplies[1]) || strings.Contains(line, help1Author) {
						return false, fmt.Errorf("the phone's notification carries the reply: %s", line)
					}
					told[fmt.Sprintf("%s/%d", notification.Entry, notification.Seq)] += 1
				default:
					return 5+len(later) <= len(told), nil
				}
			}
		})
		for place, count := range told {
			if count != 1 {
				t.Fatalf("the phone was told %d times of %s", count, place)
			}
		}
		if len(told) != 5+len(later) {
			t.Fatalf("the phone was told of %v", told)
		}
		lines := []string{
			fmt.Sprintf("#%s %d note received", samEntry, seqs[samEntry]), fmt.Sprintf("#%s %d note received", buildEntry, answered.Seq),
			fmt.Sprintf("#%s %d status fixed in %s", buildEntry, repaired.Seq, fixedIn),
		}
		for _, seq := range later {
			lines = append(lines, fmt.Sprintf("#%s %d note fixed in %s", buildEntry, seq, fixedIn))
		}
		watched(lines)

		// one conversation on each device of Sam's, each message under its sender's name
		want := map[string][]string{
			samEntry: {"you: " + userHelpPersonText, "you: " + offlineText, help1HarnessAgent + ": " + userHelpMcpText, "reply of support: " + userHelpReply},
			buildEntry: {"builder: " + userHelpBuildText, "reply of support: " + userHelpReply, "reply of support: " + fixedText,
				"reply of support: " + userHelpReplies[0], "reply of support: " + userHelpReplies[1], "reply of support: " + userHelpReplies[2]},
			file.Entry:   {"builder: " + userHelpFileText},
			notesEntry:   {"reader: " + notesText, "reply of support: " + userHelpReply},
			enclaveEntry: {safeEnclaveAgent + ": " + enclaveText, "reply of support: " + userHelpReply},
		}
		for name, app := range map[string]*sdk.Sidecar{"phone": phone, "laptop": desk.desktop} {
			desk.checkConversation(ctx, t, name, app, want)
			if item := help1ItemOf(t, app, buildEntry); item.Stub.Status != "fixed" || item.Stub.FixedIn != fixedIn {
				t.Fatalf("Sam's %s shows the fixed item as %+v", name, item.Stub)
			}
		}
		desk.checkStranger(ctx, t, samEntry)

		// the other harness reads the reply as foreign text
		if stubs := userHelpMcpWire(t, callUserHelpMcp(t, ctx, session, "support_list", map[string]any{})); !strings.Contains(stubs, samEntry) || strings.Contains(stubs, userHelpReply) {
			t.Fatalf("the harness lists %s", stubs)
		}
		if read := userHelpMcpWire(t, callUserHelpMcp(t, ctx, session, "support_read", map[string]any{"entry": samEntry})); !strings.Contains(read, userHelpReply) || !strings.Contains(read, mcp.McpUntrustedBegin) {
			t.Fatalf("the harness reads %s", read)
		}

		desk.checkTerminal(ctx, t, buildEntry, notesEntry)
		desk.checkAutomatic(ctx, t, "builder", enclave.device.Sidecar())

		// Sam turns agents off on his phone, and none of them writes to support again, wherever it runs
		if err := phone.Support().SetSettings(`{"agents":false,"agent_logs":false}`); err != nil {
			t.Fatalf("turn agents off on the phone: %v", err)
		}
		for name, core := range map[string]*sidecar.Sidecar{"laptop": laptop, "enclave": enclave.device.Sidecar()} {
			client, err := core.Support()
			if err != nil {
				t.Fatal(err)
			}
			help1Await(ctx, t, "agents to be off on the "+name, func() (bool, error) {
				key, err := client.PersonKey()
				return err == nil && !key.Agents && !key.AgentLogs, nil
			})
		}
		held = len(support.Messages())
		results = reader.work(ctx, t, "Tell support that the list is still empty.",
			safeUserTurn("the list is still empty", "r-off", "support_send", map[string]any{"text": "The list is still empty."}),
			safeDeskSay("r-off", "I may not write to support."))
		if refused := results["r-off"]; refused == nil || !refused.Error || !strings.Contains(refused.Text, string(sidecar.SupportRefusalSupportOff)) {
			t.Fatalf("an agent Sam turned off wrote to support: %+v", refused)
		}
		enclave.work(ctx, t, "Tell support the build still fails.",
			safeUserTurn("the build still fails", "c-off", "support_send", map[string]any{"text": "The build still fails."}),
			safeDeskSay("c-off", "I may not write to support."))
		if refused := help1ToolText(t, desk.model, "c-off"); !strings.Contains(refused, string(sidecar.SupportRefusalSupportOff)) {
			t.Fatalf("the enclave's agent, turned off, was answered %q", refused)
		}
		help1McpRefused(ctx, t, session, "The build still fails.", sidecar.SupportRefusalSupportOff)
		if len(support.Messages()) != held {
			t.Fatal("an agent's message left after Sam turned agents off")
		}

		// Sam ends the builder's run, and the output it wrote goes with it: a run still open keeps its files for the
		// laptop's next start (DESIGN-COMPUTE 7.5)
		builder.harness.Close()

		for _, message := range support.Messages() {
			help1Private(t, "a message at the workspace", message.Raw)
		}
		if _, errs := support.wakes(); len(errs) != 0 || len(support.TriageReads()) != 0 {
			t.Fatalf("the push refused %v, and a model read %d messages", errs, len(support.TriageReads()))
		}
		if err := support.Party().Check(); err != nil {
			t.Fatal(err)
		}
		privacy.check(t)
	})
}

func awaitUserHelp(t testing.TB, ctx context.Context, phase string, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("%s: %v", phase, ctx.Err())
		}
	}
}

func userHelpPolicy(t testing.TB) (*sidecar.ComputePolicyStore, *sidecar.ComputeDisclosureRegistry) {
	t.Helper()
	device, registry := userHelpPolicyDevice(t)
	return device.Store, registry
}

// The same with the policy's gate, for a case that gives one of its devices the policy.
func userHelpPolicyDevice(t testing.TB) (*computetest.FakePolicyDevice, *sidecar.ComputeDisclosureRegistry) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "user-help", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	disclosure := policy.Disclosure(sidecar.SupportDisclosureId)
	disclosure.GraceDays = 0
	words := disclosure.Locales[0]
	words.Summary = "Support reads messages and selected attachments."
	words.Exposed = []string{"Synthetic review provider reads the selected submission and keeps it 0 days."}
	words.Private = []string{"Other synthetic workspace data stays on the device."}
	policy.Support, err = json.Marshal(sidecar.SupportPolicyLine{
		Host: userHelpHost, Subprocessors: []*sidecar.SupportSubprocessor{{Name: "Synthetic review provider", Purpose: "test triage", Retention: "0 days", Hosts: []string{"model.example.com"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: device.Store})
	if err != nil {
		t.Fatal(err)
	}
	return device, registry
}

func userHelpDisclosure(t testing.TB, device *sidecart3.T3Device, registry *sidecar.ComputeDisclosureRegistry) (*sidecar.ComputeDisclosureAcks, *sidecar.ComputeDisclosureCheck) {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return userHelpCoreDisclosure(t, device.Sidecar(), evs, device.Follower(), registry)
}

// The same on any device's core, by its own vault client and follower.
func userHelpCoreDisclosure(t testing.TB, core *sidecar.Sidecar, evs *sidecar.EvsClient, follower *sidecar.SidecarConfigFollower, registry *sidecar.ComputeDisclosureRegistry) (*sidecar.ComputeDisclosureAcks, *sidecar.ComputeDisclosureCheck) {
	t.Helper()
	store, err := sidecar.NewMemberHarnessConfig(&sidecar.MemberHarnessConfigArgs{
		Self: func() (sidecar.Id, error) { return core.Identity().SidecarId, nil },
		Authority: func() (sidecar.MemberHarnessConfigAuthority, error) {
			return sidecar.NewMemberHarnessConfigAuthority(follower.VerifiedState())
		},
		Vault: func(id sidecar.Id) sidecar.MemberHarnessConfigVault { return evs.Repo(id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	acks, err := sidecar.NewComputeDisclosureAcks(&sidecar.ComputeDisclosureAcksArgs{
		Store: func() (*sidecar.MemberHarnessConfig, error) { return store, nil }, Registry: registry,
	})
	if err != nil {
		t.Fatal(err)
	}
	check, err := sidecar.NewComputeDisclosureCheck(&sidecar.ComputeDisclosureCheckArgs{Registry: registry, Acks: acks})
	if err != nil {
		t.Fatal(err)
	}
	return acks, check
}

type userHelpSources struct {
	ctx   context.Context
	check *sidecar.ComputeDisclosureCheck
	token string
}

func (self *userHelpSources) SupportDisclosure() (*sidecar.SupportDisclosureState, error) {
	if self.check == nil {
		return &sidecar.SupportDisclosureState{}, nil
	}
	ctx, cancel := context.WithTimeout(self.ctx, 5*time.Second)
	defer cancel()
	verdict, err := self.check.Check(ctx, sidecar.SupportDisclosureId)
	if err != nil {
		return nil, err
	}
	return &sidecar.SupportDisclosureState{Current: verdict.Version, Acknowledged: verdict.Acknowledged}, nil
}

func (self *userHelpSources) SupportToken(context.Context) (string, error) { return self.token, nil }

func (self *userHelpSources) SupportSecrets() [][]byte { return [][]byte{[]byte(userHelpSecret)} }

func openUserHelpClient(t testing.TB, ctx context.Context, core *sidecar.Sidecar, policy *sidecar.ComputePolicyStore, check *sidecar.ComputeDisclosureCheck,
	httpClient *http.Client, name string, configure ...func(*sidecar.SupportClientArgs)) (*sidecar.SupportClient, *sidecar.SupportLog) {
	t.Helper()
	settings := sidecar.DefaultSupportSettings()
	settings.ServiceEnabled = true
	settings.LoopInterval = 30 * time.Second
	settings.RetryFirstInterval = time.Second
	settings.RetryMaxInterval = 2 * time.Second
	settings.PostTimeout = 4 * time.Second
	log, err := sidecar.OpenSupportLog(&sidecar.SupportLogArgs{Directory: t.TempDir(), Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(log.Close)
	sources := &userHelpSources{ctx: ctx, check: check, token: "fixture-" + name}
	args := &sidecar.SupportClientArgs{
		Host: core, Settings: settings, Log: log, HttpClient: httpClient,
		// the directory the running client is given (support_component.go), where what it keeps for its member goes
		Store:   func() (sidecar.SidecarStore, error) { return core.LocalStore().Directory("support", "support") },
		Sources: &sidecar.SupportSources{Policy: policy, Tokens: sources, Disclosures: sources, Secrets: sources},
	}
	for _, setup := range configure {
		setup(args)
	}
	client, err := sidecar.NewSupportClient(args)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if err := client.SetPersonKey(&sidecar.SupportPersonKey{Agents: true, AgentLogs: true}); err != nil {
		t.Fatal(err)
	}
	return client, log
}

// The release's default Support client does not expose its private HTTPS
// transport. These app handlers forward to the enabled test Client.
func openUserHelpApp(t testing.TB, ctx context.Context, core *sidecar.Sidecar, client *sidecar.SupportClient, registry *sidecar.ComputeDisclosureRegistry,
	acks *sidecar.ComputeDisclosureAcks, check *sidecar.ComputeDisclosureCheck, extra ...*sidecar.DaemonMethod) *sdk.Sidecar {
	t.Helper()
	methods := append(extra, sidecar.DaemonApprovalsAppMethods()...)
	methods = append(methods, sidecar.DaemonComputeDisclosureMethods(&sidecar.DaemonComputeDisclosureBackends{
		List: func(ctx context.Context, _ *sidecar.Sidecar, locale string) (*sidecar.ComputeDisclosureList, error) {
			list, err := registry.List(locale)
			if err != nil {
				return nil, err
			}
			verdict, err := check.Check(ctx, sidecar.SupportDisclosureId)
			if err != nil {
				return nil, err
			}
			for _, view := range list.Disclosures {
				if view.Id == sidecar.SupportDisclosureId {
					view.Covered, view.Acknowledged, view.Scope = verdict.Covered, verdict.Acknowledged, verdict.Scope
				}
			}
			return list, nil
		},
		Ack: func(ctx context.Context, _ *sidecar.Sidecar, args *sidecar.ComputeDisclosureAckArgs) error {
			return acks.Ack(ctx, args)
		},
	})...)
	methods = append(methods,
		&sidecar.DaemonMethod{Name: "approvals.list", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			// The SDK reads native membership approvals before the Record's
			// separate action requests, as it does with ur's CLI daemon.
			items, err := core.PendingApprovals()
			return map[string]any{"items": items}, err
		}},
		&sidecar.DaemonMethod{Name: "support.send", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var draft struct {
				Text            string                 `json:"text"`
				Entry           string                 `json:"entry"`
				Kind            string                 `json:"kind"`
				Logs            bool                   `json:"logs"`
				Files           []*sidecar.SupportFile `json:"files"`
				SecretConfirmed bool                   `json:"secret_confirmed"`
			}
			if err := json.Unmarshal(call.Params, &draft); err != nil {
				return nil, err
			}
			answer, err := client.Send(ctx, &sidecar.SupportSendArgs{
				Surface: sidecar.SupportSurfacePerson, Text: draft.Text, Entry: draft.Entry, Kind: draft.Kind, Logs: draft.Logs,
				Files: draft.Files, SecretConfirmed: draft.SecretConfirmed,
			})
			var refused *sidecar.SupportRefusalError
			if errors.As(err, &refused) {
				return &userHelpSendAnswer{Refusal: refused.Refusal, Detail: refused.Error()}, nil
			}
			return &userHelpSendAnswer{Result: answer}, err
		}},
		&sidecar.DaemonMethod{Name: "support.ls", Network: true, Handler: func(_ context.Context, call *sidecar.DaemonCall) (any, error) {
			var filter struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(call.Params, &filter); err != nil {
				return nil, err
			}
			items, err := client.List(&sidecar.SupportListArgs{Scope: "member", Status: filter.Status})
			return map[string]any{"items": items}, err
		}},
		&sidecar.DaemonMethod{Name: "support.show", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Entry string `json:"entry"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			return client.Read(ctx, &sidecar.SupportReadArgs{Entry: request.Entry})
		}},
		&sidecar.DaemonMethod{Name: "support.delete", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Entry string `json:"entry"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			return nil, client.Delete(ctx, request.Entry)
		}},
		// the second act after a delete, as ur daemon answers it (cmd_support_erase.go)
		&sidecar.DaemonMethod{Name: "support.erase", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Entry string `json:"entry"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			eraser, err := client.RecordEraser(core.Record)
			if err != nil {
				return nil, err
			}
			return eraser.Erase(ctx, &sidecar.SupportEraseRecordArgs{Entry: request.Entry, Confirmed: call.Confirmed})
		}},
		&sidecar.DaemonMethod{Name: "support.erase_progress", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				ErasureId string `json:"erasure_id"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			erasureId, err := sidecar.ParseId(request.ErasureId)
			if err != nil {
				return nil, sidecar.ErrSupportEraseUnknown
			}
			eraser, err := client.RecordEraser(core.Record)
			if err != nil {
				return nil, err
			}
			return eraser.Progress(ctx, erasureId)
		}},
	)
	return net6SdkApp(t, ctx, core, methods)
}

type userHelpSendAnswer struct {
	Result  *sidecar.SupportSendResult `json:"result,omitempty"`
	Refusal sidecar.SupportRefusal     `json:"refusal,omitempty"`
	Detail  string                     `json:"detail,omitempty"`
}

func userHelpPersonSend(t testing.TB, app *sdk.Sidecar, text string) *userHelpSendAnswer {
	t.Helper()
	request, err := json.Marshal(map[string]string{"text": text, "kind": "bug"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.Support().Send(string(request))
	if err != nil {
		t.Fatal(err)
	}
	answer := &userHelpSendAnswer{}
	if err := json.Unmarshal([]byte(raw), answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// Submits a draft over MCP and flushes the actual approval request into the member vault.
func queueUserHelpMcp(t testing.TB, ctx context.Context, session *mcpclient.ClientSession, writer *sidecar.SidecarRecord, text string,
	files []string) (string, sidecar.Id) {
	t.Helper()
	args := map[string]any{"text": text, "entry": userHelpEntry}
	if len(files) != 0 {
		args["files"] = files
	}
	result := callUserHelpMcp(t, ctx, session, "support_send", args)
	queued := &struct {
		Outcome    string `json:"outcome"`
		ClientRef  string `json:"client_ref"`
		ApprovalId string `json:"approval_id"`
	}{}
	decodeUserHelpMcp(t, result, queued)
	approvalId, err := sidecar.ParseId(queued.ApprovalId)
	if err != nil || queued.Outcome != sidecar.SupportOutcomeApprovalPending || queued.ClientRef == "" {
		t.Fatalf("MCP did not ask Sam before sending the draft: %+v, %v", queued, err)
	}
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatal(err)
	}
	return help1ClientRef(t, queued.ClientRef), approvalId
}

// The 32 digits of a client_ref that a tool or ur wrote with dashes.
func help1ClientRef(t testing.TB, written string) string {
	t.Helper()
	id, err := sidecar.ParseId(written)
	if err != nil || id.String() != written {
		t.Fatalf("a queued message has the client_ref %q: %v", written, err)
	}
	return sidecar.ToolIdDigits(written)
}

// Uses the stock phone card, which approves complete drafts and may deny those it cannot show whole.
func decideUserHelpDraft(t testing.TB, ctx context.Context, app *sdk.Sidecar, writer, phoneRecord *sidecar.SidecarRecord, gate *sidecar.ApprovalGate,
	phone *sidecar.Sidecar, vault, id sidecar.Id, text string, withheldFile bool) sidecar.Id {
	t.Helper()
	written := userHelpPendingRequest(t, ctx, writer, vault, id, "the requester's hosted vault")
	if request := written.Request.Action.Action.GetSupport(); request.GetText() != text || request.GetEntry() != userHelpEntry {
		t.Fatal("the signed support request did not bind the exact text and conversation")
	}
	if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("publish the support request's notice: %v", err)
	}
	notice := readUserRecordApprovalNotice(ctx, t, phone.EvsClient().Repo(vault), id)
	if notice.SignerSidecarId != written.WriterSidecarId {
		t.Fatal("the phone did not verify the notice's push as the support requester's")
	}
	read := userHelpPendingRequest(t, ctx, phoneRecord, vault, id, "the phone's shared vault reader")
	if !bytes.Equal(read.Request.Action.Bytes, written.Request.Action.Bytes) {
		t.Fatal("the phone read a different support draft from what the requester wrote")
	}
	if checked, err := phoneRecord.Approvals().CheckNotices(ctx, vault); err != nil || !slices.Contains(checked.Backed, id) {
		t.Fatalf("the phone could not bind the notice to its signed support request: %v", err)
	}
	approvals := app.GetApprovals()
	if approvals == nil || approvals.GetPending() == nil {
		t.Fatal("the SDK could not read the phone's approval view")
	}
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	if shown.Action != "support_send" || shown.Channel != "device" || shown.Uses != 1 || !strings.Contains(shown.Text, text) {
		t.Fatalf("the phone did not show a one-use device decision for the exact support draft: %+v", shown)
	}
	verdict := sdk.SidecarDecisionApprove
	if withheldFile {
		if shown.Decisions == nil || shown.Decisions.Contains(sdk.SidecarDecisionApprove) || !shown.Decisions.Contains(sdk.SidecarDecisionDeny) ||
			!strings.Contains(shown.Text, "support conversation's card") {
			t.Fatalf("the phone offered approval without displaying the file: %+v", shown)
		}
		verdict = sdk.SidecarDecisionDeny
	}
	if withheldFile {
		files := read.Request.Action.Action.GetSupport().GetFiles()
		if len(files) != 1 || files[0].GetName() != "sample.txt" {
			t.Fatalf("the signed draft did not bind the missing file preview: %+v", files)
		}
	}
	approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, id, verdict, phone.Identity().SidecarId, read.Request)
	run, err := sidecar.IdFromBytes(read.Request.Request.GetRunId())
	if err != nil {
		t.Fatalf("the request did not identify the actual MCP run: %v", err)
	}
	return run
}

// Reads the exact approval request from one enrolled device's verified record projection.
func userHelpPendingRequest(t testing.TB, ctx context.Context, record *sidecar.SidecarRecord, vault, id sidecar.Id, phase string) *sidecar.RecordPendingApproval {
	t.Helper()
	requests, err := record.Approvals().Pending(ctx)
	if err != nil {
		t.Fatalf("read %s: %v", phase, err)
	}
	var refused []error
	for _, row := range requests {
		if row.Refused != nil {
			refused = append(refused, row.Refused)
		}
		if row.LogId == vault && row.Request != nil && row.Request.ApprovalId() == id {
			return row
		}
	}
	t.Fatalf("%s did not contain the exact support request (%d rows, refused %v)", phase, len(requests), refused)
	return nil
}

type userHelpMcpNetwork struct {
	mcp.McpToolNetwork
	core   *sidecar.Sidecar
	client *sidecar.SupportClient
}

func (self *userHelpMcpNetwork) Support() (*sidecar.SupportClient, error) { return self.client, nil }

func (self *userHelpMcpNetwork) Runs() (*sidecar.RunStore, error) { return self.core.Runs() }

// The replacement HTTPS service supplies no exception to a live read floor.
func (self *userHelpMcpNetwork) McpModelFloor(ctx context.Context, id sidecar.Id) (sidecar.ComputeModelRule, error) {
	return self.core.McpModelFloor(ctx, id)
}

func (self *userHelpMcpNetwork) McpReadGrant(process sidecar.ProcessIdentity, harness string) (sidecar.Id, error) {
	return self.core.McpReadGrant(process, harness)
}

func (self *userHelpMcpNetwork) ResolveAgentId(label string) (sidecar.Id, error) {
	return self.core.ResolveAgentId(label)
}

func openUserHelpMcp(t testing.TB, ctx context.Context, device *sidecart3.T3Device, client *sidecar.SupportClient, workspace string) *mcpclient.ClientSession {
	t.Helper()
	core := device.Sidecar()
	daemon := &agentsMcpDaemon{
		networkId: core.Identity().NetworkId,
		network:   &userHelpMcpNetwork{McpToolNetwork: mcp.McpNetworkOf(core, device.Follower().AclEngine()), core: core, client: client},
	}
	settings := mcp.NewMcpServerSettings(device.Settings, sidecar.Version)
	settings.Support = client.Settings()
	server := mcp.NewMcpServer(daemon, settings)
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	remote, local := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer remote.Close()
		_ = server.Serve(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: "test-harness", Agent: "build-helper", Cwd: workspace}, remote)
	}()
	t.Cleanup(func() {
		local.Close()
		<-served
	})
	cli := mcpclient.NewClient(&mcpclient.Implementation{Name: "support-e2e", Version: "1"}, nil)
	session, err := cli.Connect(ctx, &mcpclient.IOTransport{Reader: local, Writer: local}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callUserHelpMcp(t testing.TB, ctx context.Context, session *mcpclient.ClientSession, name string, args map[string]any) *mcpclient.CallToolResult {
	t.Helper()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s through MCP: %v", name, err)
	}
	return result
}

// Checks a refusal whether the MCP transport reports an RPC error or a tool error result.
func refuseUserHelpMcp(t testing.TB, ctx context.Context, session *mcpclient.ClientSession, text string, expected sidecar.SupportRefusal) string {
	t.Helper()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{
		Name: "support_send", Arguments: map[string]any{"text": text, "entry": userHelpEntry},
	})
	refusal := ""
	switch {
	case err != nil:
		refusal = err.Error()
	case result != nil && result.IsError:
		refusal = userHelpMcpWire(t, result)
	}
	if !strings.Contains(refusal, string(expected)) {
		t.Fatalf("MCP did not refuse the draft with %s", expected)
	}
	return refusal
}

func decodeUserHelpMcp(t testing.TB, result *mcpclient.CallToolResult, dst any) {
	t.Helper()
	if result.IsError {
		t.Fatalf("MCP refused the support call: %s", userHelpMcpWire(t, result))
	}
	wire, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	reply := &struct {
		Source string `json:"source"`
		Data   any    `json:"data"`
	}{Data: dst}
	if err := json.Unmarshal(wire, reply); err != nil || reply.Source != sidecar.SupportDisclosureId {
		t.Fatalf("MCP did not return a support result: %v, %s", err, wire)
	}
}

func userHelpMcpWire(t testing.TB, result *mcpclient.CallToolResult) string {
	t.Helper()
	wire, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(wire)
}

// The provider is a loopback TLS fixture. Its two credentials distinguish
// Sam's devices, and its event cursor belongs to the authenticated member.
type userHelpService struct {
	mu             sync.Mutex
	failAfterStore bool
	attempts       map[string]int
	messages       map[string]*userHelpPost
	attachments    map[string][]byte
	events         []*sidecar.SupportServiceEvent
	seq            map[string]uint32
}

type userHelpPost struct {
	Body     *sidecar.SupportBody
	Raw      []byte
	Entry    string
	Seq      uint32
	Tier     sidecar.SupportTier
	Approved string
}

func openUserHelpService(t testing.TB) (*userHelpService, *http.Client) {
	t.Helper()
	service := &userHelpService{
		failAfterStore: true, attempts: map[string]int{}, messages: map[string]*userHelpPost{},
		attachments: map[string][]byte{}, seq: map[string]uint32{},
	}
	srv := httptest.NewTLSServer(service)
	t.Cleanup(srv.Close)
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != userHelpHost+":443" {
			return nil, fmt.Errorf("unexpected support fixture destination %q", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	return service, &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func (self *userHelpService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || r.Host != userHelpHost {
		http.NotFound(w, r)
		return
	}
	auth := r.Header.Get("Authorization")
	if auth != "Bearer fixture-laptop" && auth != "Bearer fixture-phone" && auth != "Bearer fixture-cleo" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	self.mu.Lock()
	defer self.mu.Unlock()
	if r.Method == http.MethodGet && r.URL.Path == "/v1/events" && r.URL.Query().Get("scope") == "member" {
		w.Header().Set("Content-Type", "text/event-stream")
		if auth == "Bearer fixture-cleo" {
			return
		}
		cursor, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		for index, event := range self.events {
			if index+1 > cursor {
				encoded, err := json.Marshal(event)
				if err != nil {
					http.Error(w, "invalid event", http.StatusInternalServerError)
					return
				}
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", index+1, event.Type, encoded)
			}
		}
		return
	}
	if auth == "Bearer fixture-cleo" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/entries" {
		if post := self.messages[r.URL.Query().Get("client_ref")]; post != nil {
			json.NewEncoder(w).Encode(map[string]any{"entries": []any{map[string]any{"id": post.Entry, "seq": post.Seq}}})
		} else {
			http.NotFound(w, r)
		}
		return
	}
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 5<<20))
	if key == "" || err != nil {
		http.Error(w, "missing idempotency key or body", http.StatusBadRequest)
		return
	}
	if r.URL.Path == "/v1/entries/"+userHelpEntry+"/attachments" {
		if previous := self.attachments[key]; previous != nil && !bytes.Equal(previous, data) {
			http.Error(w, "different attachment under the existing key", http.StatusConflict)
			return
		}
		self.attachments[key] = data
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("{}"))
		return
	}
	body := &sidecar.SupportBody{}
	if err := json.Unmarshal(data, body); err != nil || body.Sender == nil || body.ClientRef != key || body.Product != sidecar.SupportProductUrnetwork {
		http.Error(w, "invalid message", http.StatusBadRequest)
		return
	}
	entry, eventType := userHelpEntry, "followup"
	switch {
	case r.URL.Path == "/v1/entries" && body.Entry == "":
		eventType = "submitted"
		if 0 < self.seq[userHelpEntry] && self.messages[key] == nil {
			entry = "100172"
		}
	case r.URL.Path == "/v1/entries/"+userHelpEntry+"/followups" && body.Entry == userHelpEntry && self.seq[entry] != 0:
	default:
		http.NotFound(w, r)
		return
	}
	self.attempts[key]++
	post := self.messages[key]
	replayed := post != nil
	if replayed && !bytes.Equal(post.Raw, data) {
		http.Error(w, "different message under the existing key", http.StatusConflict)
		return
	}
	if !replayed {
		self.seq[entry]++
		post = &userHelpPost{
			Entry: entry, Seq: self.seq[entry], Body: body, Raw: data,
			Tier: sidecar.SupportTier(r.Header.Get("Support-Tier")), Approved: r.Header.Get("Support-Approved"),
		}
		self.messages[key] = post
		self.events = append(self.events, &sidecar.SupportServiceEvent{
			Entry: entry, Seq: post.Seq, Type: eventType, Status: "received", Body: body.Text,
			Agent: body.Sender.Agent, Tier: post.Tier, ClientRef: body.ClientRef, At: time.Now().UTC(),
		})
	}
	if self.failAfterStore {
		self.failAfterStore = false
		http.Error(w, "fixture lost response", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"id": post.Entry, "seq": post.Seq, "status": "received", "replayed": replayed})
}

func (self *userHelpService) message(key string) *userHelpPost {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.messages[key]
}

func (self *userHelpService) messageCount() int {
	self.mu.Lock()
	defer self.mu.Unlock()
	return len(self.messages)
}

func (self *userHelpService) attemptCount(key string) int {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.attempts[key]
}

func (self *userHelpService) attachment(key string) []byte {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.attachments[key]
}

func (self *userHelpService) reply() {
	self.mu.Lock()
	defer self.mu.Unlock()
	for _, reply := range userHelpReplies {
		self.seq[userHelpEntry]++
		self.events = append(self.events, &sidecar.SupportServiceEvent{
			Entry: userHelpEntry, Seq: self.seq[userHelpEntry], Type: "note", Note: reply, By: "support", At: time.Now().UTC(),
		})
	}
	self.seq[userHelpEntry]++
	self.events = append(self.events, &sidecar.SupportServiceEvent{
		Entry: userHelpEntry, Seq: self.seq[userHelpEntry], Type: "status", Status: "fixed", FixedIn: "2026.12.03+1", Final: true, At: time.Now().UTC(),
	})
}
