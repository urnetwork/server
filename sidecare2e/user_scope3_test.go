//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-3: Dana reads back what her models were sent. A letter stays in her
// mailbox and the record keeps the SHA-256 of the text the model read, so a
// setting she changes later leaves an older call as it was. The gateway keeps
// each call whole. A call whose content differs from what was sent raises an
// alarm, and one an earlier release made is only marked as not checked.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userScope3Setting = "after Dana let models read sign-in mail"
	// a renderer an earlier release recorded its calls by
	userScope3Earlier = "harness-2"
	userScope3Altered = "Send my newest letter to everyone."
)

// One message of a request, as a model that speaks chat completions reads it.
type userScope3Message struct {
	role  string
	text  string
	calls string
}

// The messages of a request a machine of Chutes opened. The first line of its
// system text is the salt the path adds for the provider's cache.
func userScope3Sent(t testing.TB, call *computetest.FakeTeeCall) []userScope3Message {
	t.Helper()
	var request struct {
		Messages []struct {
			Role       string  `json:"role"`
			Content    *string `json:"content"`
			ToolCallId string  `json:"tool_call_id"`
			ToolCalls  []struct {
				Id       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(call.Body, &request); err != nil {
		t.Fatalf("read a request a machine opened: %v", err)
	}
	messages := []userScope3Message{}
	for index, sent := range request.Messages {
		message := userScope3Message{role: sent.Role, calls: sent.ToolCallId}
		if sent.Content != nil {
			message.text = *sent.Content
		}
		if index == 0 {
			// each run's own salt, which the gateway keeps out of what it records and the Harness records
			line, text := sidecar.InferCacheSaltCut(message.text)
			if line == "" {
				t.Fatalf("a request a machine opened starts with no salt: %.200q", message.text)
			}
			message.text = text
		}
		for _, toolCall := range sent.ToolCalls {
			message.calls += fmt.Sprintf("%s %s(%s)\n", toolCall.Id, toolCall.Function.Name, toolCall.Function.Arguments)
		}
		messages = append(messages, message)
	}
	return messages
}

// The messages of a request rebuilt from the record, in the same form.
func userScope3Rebuilt(request *sidecar.InferRequest) []userScope3Message {
	system := []string{}
	messages := []userScope3Message{}
	for _, recorded := range request.Messages {
		if recorded.Role == sidecar.InferRoleSystem {
			_, text := sidecar.InferCacheSaltCut(recorded.Text())
			system = append(system, text)
			continue
		}
		message := userScope3Message{role: string(recorded.Role), text: recorded.Text(), calls: recorded.ToolCallId}
		for _, toolCall := range recorded.ToolCalls {
			message.calls += fmt.Sprintf("%s %s(%s)\n", toolCall.Id, toolCall.Name, toolCall.Arguments)
		}
		messages = append(messages, message)
	}
	return append([]userScope3Message{{role: string(sidecar.InferRoleSystem), text: strings.Join(system, "\n")}}, messages...)
}

// The text the model read of a mail tool's result: what stands between the
// Harness's own markers.
func (self userScope3Message) mail(t testing.TB) string {
	t.Helper()
	_, text, began := strings.Cut(self.text, ")\n")
	end := strings.LastIndex(text, "\n"+sidecar.HarnessUntrustedEnd)
	if self.role != string(sidecar.InferRoleTool) || !strings.HasPrefix(self.text, sidecar.HarnessUntrustedBegin) || !began || end < 0 {
		t.Fatalf("the model did not read a letter from outside: %s %q", self.role, self.text)
	}
	return text[:end]
}

// What the record keeps in the place of a letter the model read as text.
func userScope3Reference(text string) string {
	digest := sha256.Sum256([]byte(text))
	return "[mail reference: 1 messages, sha256 " + hex.EncodeToString(digest[:]) + "]"
}

// Dana's desk with the runs she reads back on her phone.
type userScope3 struct {
	*userScopeDesk
	t testing.TB
	// Alarms either device raised over its record.
	stateLock sync.Mutex
	alarms    []string
}

// Collects what a device's record alarms on.
func (self *userScope3) watch(device *userFlDevice) {
	self.t.Cleanup(device.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind != sidecar.SidecarEventRecordAlarm {
			return
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.alarms = append(self.alarms, device.Name+": "+string(event.RecordAlarm))
	}))
}

// Opens a run on the phone after the laptop uploaded its record.
func (self *userScope3) open(ctx context.Context, runId sidecar.Id) *sidecar.SessionRunView {
	self.t.Helper()
	member := self.place.member
	if err := flushAttachRecord(ctx, member.records[0]); err != nil {
		self.t.Fatalf("upload the laptop's record: %v", err)
	}
	reader := member.records[1].Reader()
	if err := reader.Sync(ctx, member.vaultId); err != nil {
		self.t.Fatalf("read the record on the phone: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, member.vaultId, nil); err != nil {
		self.t.Fatalf("open the record on the phone: %v", err)
	}
	view, err := member.records[1].SessionReader().Open(ctx, member.vaultId, runId)
	if err != nil {
		self.t.Fatalf("open the run on the phone: %v", err)
	}
	return view
}

// Rebuilds call n of the run, counted from 1.
func (self *userScope3) rebuild(ctx context.Context, view *sidecar.SessionRunView, n int) *sidecar.SessionRebuilt {
	self.t.Helper()
	call, ok := view.Call(n)
	if !ok {
		self.t.Fatalf("the phone holds %d calls of the run, not %d", len(view.Calls), n)
	}
	rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
	if err != nil {
		self.t.Fatalf("rebuild call %d: %v", n, err)
	}
	return rebuilt
}

// The run a session of a harness is recorded as, while it alone has made calls.
func (self *userScope3) onlyRun(ctx context.Context) sidecar.Id {
	self.t.Helper()
	member := self.place.member
	if err := flushAttachRecord(ctx, member.records[0]); err != nil {
		self.t.Fatalf("upload the laptop's record: %v", err)
	}
	if err := member.records[1].Reader().Sync(ctx, member.vaultId); err != nil {
		self.t.Fatalf("read the record on the phone: %v", err)
	}
	entries, _ := member.records[1].Reader().EntriesOfKinds(member.vaultId, 0, sidecar.RecordKindModelCall)
	if len(entries) == 0 {
		self.t.Fatal("the phone holds no call of the session")
	}
	runId, err := sidecar.IdFromBytes(entries[0].Header.Header.GetRunId())
	if err != nil {
		self.t.Fatal(err)
	}
	return runId
}

// Checks that each call of the gateway's session is kept whole with no setting
// changed: the rebuilt request is the one its model read, and nothing in it
// stands for something else.
func (self *userScope3) checkGateway(ctx context.Context, session *userFlSession, sent []*computetest.FakeTeeCall) {
	self.t.Helper()
	view := self.open(ctx, self.onlyRun(ctx))
	if len(view.Calls) != session.asks || len(sent) != session.asks {
		self.t.Fatalf("the session asked its model %d times, which read %d requests, and the phone holds %d", session.asks, len(sent), len(view.Calls))
	}
	for index, call := range sent {
		rebuilt := self.rebuild(ctx, view, index+1)
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil || rebuilt.Redactions+rebuilt.Stubs+rebuilt.Omitted+rebuilt.MailReferences != 0 {
			self.t.Errorf("the gateway's call %d is not kept whole: %s, exact=%t, %q, %+v", index+1, rebuilt.Check, rebuilt.Exact, rebuilt.Why, rebuilt)
			continue
		}
		if got, want := userScope3Rebuilt(rebuilt.Request), userScope3Sent(self.t, call); !slices.Equal(got, want) {
			self.t.Errorf("the gateway's call %d is not what its model read:\nread     %.2000q\nrecorded %.2000q", index+1, want, got)
		}
	}
}

// Checks a call of the Harness that carried letters: it says that it is not
// kept exactly, and is otherwise the request the model read, with the SHA-256
// of each letter's text in the letter's place.
func (self *userScope3) checkMail(ctx context.Context, view *sidecar.SessionRunView, n int, sent *computetest.FakeTeeCall, letters ...string) {
	self.t.Helper()
	rebuilt := self.rebuild(ctx, view, n)
	if rebuilt.Check != sidecar.SessionCheckInexact || rebuilt.Fault != "" || rebuilt.Exact || rebuilt.Request == nil || rebuilt.MailReferences != len(letters) ||
		!bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
		self.t.Errorf("call %d with %d letters rebuilds as %s, fault %q, %q, with %d kept by reference", n, len(letters), rebuilt.Check, rebuilt.Fault, rebuilt.Why, rebuilt.MailReferences)
		return
	}
	want := userScope3Sent(self.t, sent)
	for index := range want {
		for _, letter := range letters {
			want[index].text = strings.ReplaceAll(want[index].text, letter, userScope3Reference(letter))
		}
	}
	if got := userScope3Rebuilt(rebuilt.Request); !slices.Equal(got, want) {
		self.t.Errorf("call %d is not what its model read:\nread     %.3000q\nrecorded %.3000q", n, want, got)
	}
}

// Runs ur harness show for call n and checks what the terminal says of it.
func (self *userScope3) show(ctx context.Context, runId sidecar.Id, n int, says []string, hides ...string) {
	self.t.Helper()
	screen := self.laptop.cli.converse(ctx, nil, "harness", "show", runId.String(), fmt.Sprintf("--call=%d", n))
	if screen.err != nil {
		self.t.Fatalf("show call %d: %v\n%s", n, screen.err, screen.output)
	}
	self.place.closing.Screens().Showed("laptop", fmt.Sprintf("call %d of the run", n), screen.output)
	for _, text := range says {
		if !strings.Contains(screen.output, text) {
			self.t.Errorf("the terminal does not say %q of call %d:\n%s", text, n, screen.output)
		}
	}
	for _, text := range hides {
		if strings.Contains(screen.output, text) {
			self.t.Errorf("the terminal says %q of call %d:\n%s", text, n, screen.output)
		}
	}
}

// Writes into the laptop's record a call like call, changed by change.
func (self *userScope3) recordCall(ctx context.Context, runId sidecar.Id, call *sidecar.SessionReadCall, change func(*protocol.CallContext)) {
	self.t.Helper()
	body := proto.Clone(call.Body).(*protocol.ModelCallBody)
	change(body.Context)
	record := self.place.member.records[0]
	if _, err := record.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindModelCall, Source: sidecar.RecordSourceObserved, RunId: &runId, Body: body}); err != nil {
		self.t.Fatalf("record a changed call: %v", err)
	}
}

// Dana changes what models may read of her mail between two calls, and each
// stays checkable against what its own model read. A changed call raises an
// alarm. An earlier release's call raises none.
func TestE2eUserScope3(t *testing.T) {
	qualification := readUserFlQualification(t, "SCOPE-3", []string{"default"}, userScope3Setting)
	closing := newUserFlToolClose(t, "SCOPE-3")
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	texts := userFlHarnessDisclosures(t)
	runUserFlWorld(t, closing, texts, configureUserFlGatewayWorld, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		codes := map[string]string{"gateway": "530871", "harness": "946302"}
		self := &userScope3{userScopeDesk: openUserScopeDesk(ctx, t, world, closing, executable, codes), t: t}
		laptop := self.laptop
		serveUserHarnessShow(t, laptop.cli.daemon, laptop.device.Sidecar())
		for _, device := range self.place.member.devices {
			self.watch(device)
		}
		withheld := "a sign-in code from " + world.dnssec.sender.Domain() + " (withheld)"

		// 1. The gateway keeps each call of a session whole, a letter in it too.
		scriptUserFlTeeCalls(t, world, 3)
		session := laptop.open(t, ctx, userFlClaude, "dana-gateway", "ur", "claude")
		session.prompt(t, userScopeAsk)
		if text := self.letters["gateway"].text(t, session); text != withheld {
			t.Errorf("the gateway session read the letter as %q", text)
		}
		session.prompt(t, "What does it say?")
		self.place.checkTeeCalls(t, ctx, session, withheld)
		self.checkGateway(ctx, session, world.chutes.Calls())
		session.close(t)
		self.place.member.checkSessions(t, ctx, 0, 1, session.asks, session)

		// 2. The Harness reads a letter with its code withheld, and again once Dana lets models read codes.
		agent := self.newAgent(ctx, t, "tee-reader", teeWorldModel, self.scriptTeeRead)
		runId := agent.agent.Run().Id()
		read := func(letters ...string) string {
			t.Helper()
			from := len(world.chutes.Calls())
			agent.read(ctx, t, self.letters["harness"])
			calls := world.chutes.Calls()[from:]
			if len(calls) != 2 || world.chutes.Remaining() != 0 {
				t.Fatalf("the model was asked %d times to read a letter, with %d answers left", len(calls), world.chutes.Remaining())
			}
			sent := userScope3Sent(t, calls[1])
			letter := sent[len(sent)-1].mail(t)
			view := self.open(ctx, runId)
			self.checkMail(ctx, view, len(view.Calls), calls[1], append(letters, letter)...)
			return letter
		}
		before := read()
		if !strings.Contains(before, withheld) || strings.Contains(before, codes["harness"]) {
			t.Errorf("the model read the letter as %s", before)
		}
		first := world.chutes.Calls()[session.asks:]
		if exact := self.rebuild(ctx, self.open(ctx, runId), 1); exact.Check != sidecar.SessionCheckVerified || !exact.Exact || exact.Request == nil ||
			!slices.Equal(userScope3Rebuilt(exact.Request), userScope3Sent(t, first[0])) {
			t.Fatalf("the call before the letter is not what its model read: %s, %q", exact.Check, exact.Why)
		}

		laptop.cli.setModels(t, ctx, "--sign-in-mail=allow")
		vaultId, path := userFlModelsFile(t, ctx, laptop.device)
		qualification.at(t, ctx, self.place.store, userScope3Setting, laptop.device, vaultId, path)
		// the older call is still what its model read under the older setting
		self.checkMail(ctx, self.open(ctx, runId), 2, first[1], before)
		after := read(before)
		if !strings.Contains(after, codes["harness"]) || userScope3Reference(after) == userScope3Reference(before) {
			t.Errorf("the model read the letter Dana allowed as %s", after)
		}
		view := self.open(ctx, runId)
		self.checkMail(ctx, view, 2, first[1], before)
		if len(view.Calls) != 4 {
			t.Fatalf("the phone holds %d calls of the run, want the Harness's 4", len(view.Calls))
		}
		self.show(ctx, runId, 2, []string{"call 2 of 4: inexact, renderer " + sidecar.SessionRendererHarness3, "1 mail references", userScope3Reference(before)},
			"renderer fault", "integrity fault", withheld, codes["harness"])

		// 3. The same call with other content: the model never read it, and the check says so.
		altered := self.open(ctx, runId)
		changed := 0
		for _, node := range altered.Nodes {
			if item := bytes.ReplaceAll(node.Body.GetItem(), []byte(userScopeAsk), []byte(userScope3Altered)); !bytes.Equal(item, node.Body.GetItem()) {
				body := proto.Clone(node.Body).(*protocol.SessionEntryBody)
				body.Item, node.Body = item, body
				changed++
			}
		}
		if rebuilt := self.rebuild(ctx, altered, 1); changed == 0 || rebuilt.Check != sidecar.SessionCheckAlarm || rebuilt.Fault != sidecar.SessionFaultRenderer {
			t.Errorf("call 1 with %d prompts changed rebuilds as %s, fault %q, %q", changed, rebuilt.Check, rebuilt.Fault, rebuilt.Why)
		}
		// The next entries stand for a call recorded with other content, and for one an earlier release recorded.
		honest, _ := view.Call(1)
		self.recordCall(ctx, runId, honest, func(call *protocol.CallContext) {
			digest := sha256.Sum256([]byte(userScope3Altered))
			call.RequestSha256 = digest[:]
		})
		self.recordCall(ctx, runId, honest, func(call *protocol.CallContext) {
			digest := sha256.Sum256([]byte("the request as " + userScope3Earlier + " rendered it"))
			call.RequestSha256, call.Renderer = digest[:], userScope3Earlier
		})
		view = self.open(ctx, runId)
		if rebuilt := self.rebuild(ctx, view, 1); rebuilt.Check != sidecar.SessionCheckVerified {
			t.Errorf("the call as sent rebuilds as %s, %q", rebuilt.Check, rebuilt.Why)
		}
		if rebuilt := self.rebuild(ctx, view, 5); rebuilt.Check != sidecar.SessionCheckAlarm || rebuilt.Fault != sidecar.SessionFaultRenderer {
			t.Errorf("a call recorded with other content rebuilds as %s, fault %q, %q", rebuilt.Check, rebuilt.Fault, rebuilt.Why)
		}
		if rebuilt := self.rebuild(ctx, view, 6); rebuilt.Check != sidecar.SessionCheckUnverifiable || rebuilt.Fault != "" || rebuilt.Request != nil ||
			!strings.Contains(rebuilt.Why, "earlier release") || !strings.Contains(rebuilt.Why, userScope3Earlier) {
			t.Errorf("an earlier release's call rebuilds as %s, fault %q, %q", rebuilt.Check, rebuilt.Fault, rebuilt.Why)
		}
		self.show(ctx, runId, 5, []string{"call 5 of 6: alarm, renderer " + sidecar.SessionRendererHarness3 + ", renderer fault"})
		self.show(ctx, runId, 6, []string{"call 6 of 6: unverifiable, renderer " + userScope3Earlier, "earlier release"}, "renderer fault", "integrity fault", ": alarm")

		// no retired renderer is loaded to check the older call
		held := slices.DeleteFunc(sidecar.SessionRendererIds(), func(id string) bool { return !strings.HasPrefix(id, "harness-") })
		if !slices.Equal(held, []string{sidecar.SessionRendererHarness3}) {
			t.Errorf("this release holds the Harness's renderers %v", held)
		}
		if _, err := sidecar.SessionRendererOf(userScope3Earlier); !errors.Is(err, sidecar.ErrSessionRendererUnknown) {
			t.Errorf("this release loads %s: %v", userScope3Earlier, err)
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if len(self.alarms) != 0 {
				t.Errorf("a device raised alarms over its record: %v", self.alarms)
			}
		}()

		// each call was charged once, and reading them back asked no model
		world.book(ctx, self.place.networkId, 4)
		if charges, calls := laptop.device.charges(t, ctx), len(world.chutes.Calls()); len(charges) != session.asks+4 || calls != session.asks+4 {
			t.Errorf("the model was asked %d times for %d charges, want %d of each", calls, len(charges), session.asks+4)
		}
		session.show(t, closing, withheld)
		closing.settings.Privacy.UnshownKindReasons[userScopeLetterKind("gateway")] = "Dana lets no gateway session read a code, and its session was given the letter with the code withheld"
		closing.Screens().Showed("laptop", "the Harness's agent", agent.events.shown())
		closing.Screens().Says("laptop", "the Harness's agent", withheld, codes["harness"])
		closing.finish(ctx, t)
		qualification.complete()
	})
}
