//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-5's step 2: the person steers their desktop's agent from ur.io, in the page's own Worker and against `ur daemon`,
// over the network's own way to the desktop. The approval reaches the page by the page's approval channel, never by the
// link. The world, the page and the desktop's scripted model are SITE-3's (user_site_desktop_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot5PageSaved   = "The note is saved."
	userBot5PageLong    = "Write the long rehearsal plan."
	userBot5PageLookout = "dana-lookout"
	userBot5PageLook    = "Look at the room."
	userBot5PageLooked  = "The room is empty."
)

// The page's view of the desktop.
type userBot5Page struct {
	*userSite3
	// The desktop as the page's harness list names it.
	target string
	// What every request of the open view carries.
	scope map[string]any
	agent string
	// Every event the page was given, in its order.
	heard []*sidecar.HarnessEvent
}

// The desktop's daemon again, with a local model the case scripts.
func startUserBot5NativeModel(ctx context.Context, t testing.TB, native *userVariantNative, model *computetest.ScriptedModel) {
	t.Helper()
	device, err := model.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	described, err := json.Marshal(device)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(native.dir, "model.sock")
	serveSiteDesktopModel(t, model, socket)
	native.Stop()
	native.profile.env = append(slices.Clone(native.profile.env), "UR_E2E_MODEL_SOCKET="+socket, "UR_E2E_MODEL_DEVICE="+string(described))
	native.env = native.profile.env
	native.Start(ctx, t)
	native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
}

// The person lets their own devices reach the desktop's Harness, on the desktop, and files the page's key on the page.
func (self *userBot5Page) registerKeys(ctx context.Context, t testing.TB) {
	t.Helper()
	registering := self.Laptop.Terminal(ctx, t, "harness", "register-key")
	registering.Await("[y/N] ")
	registering.Answer("yes")
	registering.Finish()
	var asked *sidecar.HarnessRemoteReply
	if err := self.page.await(ctx, func() bool {
		asked = self.page.Remote(ctx, t, "chat", "register_key_preview", nil, nil)
		return asked != nil && asked.Key != nil
	}); err != nil {
		t.Fatalf("the page shows no key of its own: %v\n%s", err, self.page.diagnosis())
	}
	if asked.Key.Device != self.pageId.String() {
		t.Fatalf("the page asks about another device's key: %+v", asked.Key)
	}
	if done := self.page.Remote(ctx, t, "chat", "register_key", nil, map[string]any{"reference": asked.Key.Reference, "confirmed": true}); done == nil {
		t.Fatalf("the page's key is not filed: %s", self.page.diagnosis())
	}
}

// Whether the page's harness list names the desktop.
func (self *userBot5Page) lists(ctx context.Context, t testing.TB) bool {
	t.Helper()
	reply := self.page.Request(ctx, t, "chat", sidecar.HarnessPageOpRemoteList, nil)
	if !reply.Ok {
		return false
	}
	listed := struct {
		Harness *sidecar.RemoteHarnessList `json:"harness"`
	}{}
	reply.into(t, &listed)
	return listed.Harness != nil && slices.ContainsFunc(listed.Harness.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool {
		return entry.Id == self.target
	})
}

// One operation of the open view, which the desktop must take.
func (self *userBot5Page) act(ctx context.Context, t testing.TB, operation string, body any) *sidecar.HarnessRemoteReply {
	t.Helper()
	reply := self.page.Remote(ctx, t, "chat", operation, self.scope, body)
	if reply == nil {
		t.Fatalf("the desktop did not take the page's %s %v: %s\n%s", operation, body, self.page.diagnosis(), self.Laptop.recentLogs())
	}
	return reply
}

// Sends the page's agent words, or its stop.
func (self *userBot5Page) command(ctx context.Context, t testing.TB, mode, text string) {
	t.Helper()
	body := map[string]any{"agent": self.agent, "mode": mode}
	if text != "" {
		body["text"] = text
	}
	self.act(ctx, t, "command", body)
}

// Reads what the page is given until found, and answers whether it was told meanwhile that its link is down.
func (self *userBot5Page) hear(ctx context.Context, t testing.TB, what string, found func(event *sidecar.HarnessEvent, reconnecting bool) bool) {
	t.Helper()
	if err := self.page.await(ctx, func() bool {
		reply := self.act(ctx, t, "events", map[string]any{})
		seen := reply.Reconnecting && found(nil, true)
		for _, raw := range reply.Events {
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal(raw, event); err != nil {
				t.Fatalf("the page was given %s: %v", raw, err)
			}
			self.heard = append(self.heard, event)
			seen = found(event, false) || seen
		}
		return seen
	}); err != nil {
		t.Fatalf("the page did not hear %s in %d events: %v\n%s\n%s", what, len(self.heard), err, self.page.diagnosis(), self.Laptop.recentLogs())
	}
}

// Dana's agent on her laptop, in her terminal there. Its tools are named: the scripted model's 32k window holds less
// than the laptop's whole set, so an agent that names none is given the small one, which has no evs_write (§7.4).
func (self *userBot5Page) openTerminal(ctx context.Context, t testing.TB) *userVariantTerminal {
	t.Helper()
	client, err := self.Laptop.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	opened := &sidecar.HarnessAgentReply{}
	if err := client.Call(ctx, sidecar.HarnessDaemonMethodAgent, &sidecar.HarnessAgentParams{
		Network: self.NetworkId().String(), Name: userBot5AgentName, Model: computetest.ScriptedModelDefaultName,
		Tools: []string{"read", sidecar.HarnessToolEvsWrite},
	}, true, opened); err != nil || !opened.Created {
		t.Fatalf("open the agent on the laptop: %+v %v\n%s", opened, err, self.Laptop.recentLogs())
	}
	terminal := self.Laptop.Terminal(ctx, t, "harness", "--agent="+userBot5AgentName)
	if shown := terminal.Await("Type to prompt"); !strings.Contains(shown, opened.Run) {
		t.Fatalf("the terminal opened another run than %s: %s", opened.Run, shown)
	}
	return terminal
}

// Waits for the laptop's model to reach a turn, and says what the laptop did instead.
func (self *userBot5Page) awaitStall(ctx context.Context, t testing.TB, terminal *userVariantTerminal, desk *computetest.ScriptedModel, stall *computetest.ScriptedStall, label string) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	select {
	case <-stall.Reached():
		return
	case <-waitCtx.Done():
	}
	lines := []string{}
	for _, call := range desk.Calls() {
		last := userBot4LastModelMessage(call)
		lines = append(lines, fmt.Sprintf("the model read %s: %.300q", last.Role, last.Text()))
	}
	for _, event := range self.desktopEvents(ctx, t).Events {
		lines = append(lines, fmt.Sprintf("the laptop's event: %.500s", event))
	}
	t.Fatalf("%s did not reach its fixture pause, %d turns left: %v\n%s\nthe terminal:\n%s\n%s",
		label, desk.Remaining(), waitCtx.Err(), strings.Join(lines, "\n"), terminal.screen(), self.Laptop.recentLogs())
}

// The desktop's own events of its agent, from its daemon.
func (self *userBot5Page) desktopEvents(ctx context.Context, t testing.TB) *sidecar.HarnessEventsReply {
	t.Helper()
	client, err := self.Laptop.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	all := &sidecar.HarnessEventsReply{}
	for {
		next := &sidecar.HarnessEventsReply{}
		if err := client.Call(ctx, sidecar.HarnessDaemonMethodEvents,
			&sidecar.HarnessEventsParams{Network: self.NetworkId().String(), Agent: self.agent, After: all.Next}, true, next); err != nil || next.Gap {
			t.Fatalf("read the desktop's own events after %d, with a gap %t: %v", all.Next, next.Gap, err)
		}
		if len(next.Events) == 0 {
			return all
		}
		all.Next = next.Next
		all.Events = append(all.Events, next.Events...)
	}
}

// The shared file as the phone reads it.
func (self *userBot5Page) sharedFile(ctx context.Context, t testing.TB, repoId sidecar.Id) userBot5File {
	t.Helper()
	return readUserBot5File(ctx, t, self.Phone.app.Core().EvsClient().Repo(repoId))
}

// Dana's agent runs in `ur harness` on her laptop. At ur.io she finds it, prompts, steers, follows up and stops it, and
// opens another there. The page's network ends while the agent works, and the page goes on from the last event it had.
// The change the agent asks for is decided on the page's own card, and no word over the link decides it. With chaos evs
// serves the page's yes and its answer is lost.
func TestE2eUserBot5Page(t *testing.T) {
	run := newUserVariantRun(t, "BOT-5", "node")
	binary := os.Getenv(userSite3DeskBinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur whose local model a case scripts via %s (testdata/native_model/build.sh)", userSite3DeskBinaryEnv)
	}
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-5", nil)
	closing.leaveOut("each model is of the device it answers on, which costs nothing, and nothing here is bought", sidecartest.CaseCheckMoney)
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserBot5Page(t, run, closing) })
	run.Complete()
}

// BOT-5's step 2, from the page's first look at the desktop to the case's close.
func runUserBot5Page(t testing.TB, run *userVariantRun, closing *caseClose) {
	desk, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	// the page reaches the laptop over its own socket to the platform, which takes it once an environment names its origin
	world, ctx, pageSettings := openUserSite3(t, run, closing, func(settings *userVariantSettings) {
		settings.Configure = append(settings.Configure, admitSitePageOrigin)
		// the agent's terminal stands open for the whole journey, a minute of which is the page's lost link
		settings.TerminalTimeout = 8 * time.Minute
	})
	laptop := world.Laptop
	self := &userBot5Page{userSite3: world, target: "device:" + laptop.Binding.SidecarId.String()}

	// the repo both devices work in, whose instructions for agents no agent changes without a yes
	created := userVariantResult(ctx, t, "create the rehearsal's repo", func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetEvs().CreateRepo("general", "rehearsal", false, callback)
	})
	sdkRepoId, err := sdk.ParseId(created)
	if err != nil {
		t.Fatal(err)
	}
	repoId, err := sidecar.ParseId(created)
	if err != nil {
		t.Fatal(err)
	}
	granted := self.Grant(ctx, t, sdkRepoId, self.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	userVariantResult(ctx, t, "write the rehearsal's instructions", func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetEvs().Write(sdkRepoId, userBot5Path, []byte(userBot5Before), "", callback)
	})
	seed := self.sharedFile(ctx, t, repoId)
	if seed.body != userBot5Before {
		t.Fatalf("the shared file begins as %q", seed.body)
	}

	startUserBot5NativeModel(ctx, t, laptop, desk)
	laptop.AwaitConfig(ctx, t, granted)
	// the address in the network at which Dana's other devices find the laptop
	block := awaitNet1Address(ctx, t, laptop, "the network's block", func(shown *net1Address) bool { return shown.Block.IsValid() }).Block
	if words, err := laptop.run(ctx, "tun", "ip", net1AddressAt(block, 0x0533).String()); err != nil {
		t.Fatalf("the laptop claims an address: %v %q\n%s", err, words, laptop.recentLogs())
	}
	self.openPage(ctx, t, pageSettings)
	unopened := map[string]any{"harness": self.target}
	if refused := self.page.Remote(ctx, t, "chat", "manage", unopened, nil); refused != nil {
		t.Fatal("the page reached a laptop whose person let nobody in")
	}
	self.registerKeys(ctx, t)

	first, follow, long := computetest.NewScriptedStall(1), computetest.NewScriptedStall(1), computetest.NewScriptedStall(1)
	defer first.Release()
	defer follow.Release()
	defer long.Release()
	if err := desk.Script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userBot5Prompt}, Text: []string{"Checking the note."}, Stall: first},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userBot5Steer}, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: userBot5ToolId, Name: sidecar.HarnessToolEvsWrite, Arguments: userBot4Json(t, map[string]any{
				"repo": repoId.String(), "path": userBot5Path, "content": userBot5After, "base_version": seed.info.Version}),
		}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: userBot5ToolId, ToolResultText: "This hasn't happened yet."}, Text: []string{"The note waits for Dana."}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userBot5Follow}, Text: []string{"Reviewing the saved note."}, Stall: follow},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userBot5ToolResult}, Text: []string{userBot5PageSaved}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userBot5PageLong}, Text: []string{"First, the lights."}, Stall: long},
	); err != nil {
		t.Fatal(err)
	}
	terminal := self.openTerminal(ctx, t)

	// The page finds the laptop and its agent, and attaches to the agent's run.
	if err := self.page.await(ctx, func() bool { return self.lists(ctx, t) }); err != nil {
		t.Fatalf("the page's harness list does not name the laptop: %v\n%s", err, self.page.diagnosis())
	}
	var managed *sidecar.HarnessRemoteReply
	if err := self.page.await(ctx, func() bool {
		managed = self.page.Remote(ctx, t, "chat", "manage", unopened, nil)
		return managed != nil
	}); err != nil {
		t.Fatalf("the page does not reach the laptop: %v\n%s\n%s", err, self.page.diagnosis(), laptop.recentLogs())
	}
	if len(managed.Agents) != 1 || managed.Agents[0].Name != userBot5AgentName {
		t.Fatalf("the laptop shows the page the agents %+v", managed.Agents)
	}
	attached := self.page.Remote(ctx, t, "chat", "attach", unopened, map[string]any{"session": managed.Agents[0].Run.String()})
	if attached == nil || attached.Agent != managed.Agents[0].Id.String() {
		t.Fatalf("the page did not attach to the agent's run: %+v\n%s\n%s", attached, self.page.diagnosis(), laptop.recentLogs())
	}
	self.agent, self.scope = attached.Agent, map[string]any{"harness": self.target, "view": attached.View}
	self.act(ctx, t, "watch", map[string]any{"agents": []string{self.agent}, "level": "all"})

	// She prompts and steers it, and queues what it does next.
	self.command(ctx, t, sidecar.HarnessRpcPrompt, userBot5Prompt)
	waitUserBot5Stall(ctx, t, first, "the page's prompt on the laptop")
	self.command(ctx, t, sidecar.HarnessRpcSteer, userBot5Steer)
	self.command(ctx, t, sidecar.HarnessRpcFollowUp, userBot5Follow)

	// The page's network ends, and the agent goes on without it, to the change that waits for Dana.
	self.Ingress.SetOffline(pageSettings.Name, true)
	self.hear(ctx, t, "that its link is down", func(_ *sidecar.HarnessEvent, reconnecting bool) bool { return reconnecting })
	droppedAt := uint64(0)
	if 0 < len(self.heard) {
		droppedAt = self.heard[len(self.heard)-1].Seq
	}
	first.Release()
	self.awaitStall(ctx, t, terminal, desk, follow, "the follow-up, past the change that waits")
	resumeAt := userBot5LastShown(t, self.desktopEvents(ctx, t))
	if resumeAt <= droppedAt {
		t.Fatalf("the laptop's agent did nothing while the page was away: its events end at %d", resumeAt)
	}
	self.Ingress.SetOffline(pageSettings.Name, false)
	self.hear(ctx, t, "what the agent did meanwhile", func(event *sidecar.HarnessEvent, _ bool) bool { return event != nil && resumeAt <= event.Seq })

	// The change is on the page's own card. Over the link nobody can answer it.
	card := self.page.AwaitApproval(ctx, t, "chat", "agent_config_write")
	for _, line := range []string{
		fmt.Sprintf("repo_id: %x\n", repoId.Bytes()), "path: " + userBot5Path + "\n",
		fmt.Sprintf("content_sha256: %x\n", sha256.Sum256([]byte(userBot5After))), fmt.Sprintf("base_version: %d\n", seed.info.Version),
	} {
		if card.Channel != "device" || !strings.Contains(card.Text, line) {
			t.Fatalf("the page shows Dana another change, without %q: %+v", line, card)
		}
	}
	closing.Screens().Showed("browser", "the change to decide", card.Text)
	closing.Screens().Says("browser", "the change to decide", userBot5Path)
	if answered := self.page.Remote(ctx, t, "chat", "respond_ui", self.scope, map[string]any{"id": card.Id, "confirmed": true}); answered != nil {
		t.Error("the laptop took an approval over the link")
	}
	if approved := self.page.Remote(ctx, t, "chat", "approve", self.scope, map[string]any{"id": card.Id, "confirmed": true}); approved != nil {
		t.Error("the page's link has an operation that approves")
	}
	if waiting := self.sharedFile(ctx, t, repoId); waiting.info.Version != seed.info.Version || waiting.body != userBot5Before {
		t.Fatalf("the agent changed the shared file before Dana decided: %d %q", waiting.info.Version, waiting.body)
	}
	if !slices.Contains(card.Decisions, userSite3Approved) {
		t.Fatalf("the card offers %v", card.Decisions)
	}
	disturbed := run.DisturbFront(t, self.Ingress, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs", Method: http.MethodPost, Count: 1})
	// her yes is on the key origin's sheet, which has the card from the Worker (owner decision 1441, DESIGN.md §18.8)
	decided := self.page.Press(ctx, t, "chat", "decideApproval", []string{sitePageDecisionButtons[userSite3Approved]}, map[string]any{
		"approvalId": card.Id, "decision": userSite3Approved, "confirmation": card.Confirmation,
	})
	if !decided.Ok {
		t.Fatalf("the page's yes was refused: %s\n%s", decided.raw, self.page.diagnosis())
	}
	if read := decided.read(); !strings.Contains(read, userBot5Path) {
		t.Errorf("the key origin's sheet does not name the file that Dana's yes changes:\n%s", read)
	}
	self.requireDecidedOnPage(ctx, t, card.Id)
	self.hear(ctx, t, "that the change is written", func(event *sidecar.HarnessEvent, _ bool) bool {
		var steering []string
		return event != nil && event.Type == sidecar.HarnessEventQueueUpdate && event.Decode("steering", &steering) &&
			slices.ContainsFunc(steering, func(text string) bool {
				return strings.Contains(text, userBot5ToolResult) && strings.Contains(text, `"status":"written"`)
			})
	})
	disturbed()
	written := self.sharedFile(ctx, t, repoId)
	if written.info.Version != seed.info.Version+1 || written.body != userBot5After || written.info.SignerSidecarId != laptop.Binding.SidecarId {
		t.Fatalf("the approved change is version %d by %s: %q", written.info.Version, written.info.SignerSidecarId, written.body)
	}
	follow.Release()
	settled := func(aborted bool) func(event *sidecar.HarnessEvent, _ bool) bool {
		return func(event *sidecar.HarnessEvent, _ bool) bool {
			var was bool
			return event != nil && event.Type == sidecar.HarnessEventAgentSettled && event.Decode("aborted", &was) && was == aborted
		}
	}
	self.hear(ctx, t, "the end of the agent's work", settled(false))
	terminal.Await(userBot5PageSaved)

	// She stops it from the page.
	self.command(ctx, t, sidecar.HarnessRpcPrompt, userBot5PageLong)
	waitUserBot5Stall(ctx, t, long, "the page's second prompt")
	self.command(ctx, t, sidecar.HarnessRpcAbort, "")
	self.hear(ctx, t, "that the agent stopped", settled(true))

	// What the page heard is what the laptop's own daemon says of the run, across the drop.
	native := self.desktopEvents(ctx, t)
	last := userBot5LastShown(t, native)
	if self.heard[len(self.heard)-1].Seq < last {
		self.hear(ctx, t, "the run's last event", func(event *sidecar.HarnessEvent, _ bool) bool { return event != nil && last <= event.Seq })
	}
	said, heard := []json.RawMessage{}, []*sidecar.HarnessEvent{}
	for _, raw := range native.Events {
		said = append(said, userBot5PageValue(t, raw))
	}
	for _, event := range self.heard {
		raw, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		same := &sidecar.HarnessEvent{}
		if err := json.Unmarshal(userBot5PageValue(t, raw), same); err != nil {
			t.Fatal(err)
		}
		// a relayed event names the device it came from, which the laptop's own leave out
		if same.Enclave != self.target {
			t.Fatalf("the page has event %d as %q's, not the laptop's", same.Seq, same.Enclave)
		}
		same.Enclave = ""
		heard = append(heard, same)
	}
	assertUserBot5Replay(t, said, heard)
	calls := desk.Calls()
	if len(calls) != 6 || desk.Remaining() != 0 {
		t.Fatalf("the laptop's model took %d turns and left %d", len(calls), desk.Remaining())
	}
	tools := userBot5ToolNames(calls[0])
	if !slices.Equal(tools, []string{sidecar.HarnessToolEvsWrite, "read"}) {
		t.Fatalf("the laptop's agent has the tools %q", tools)
	}
	for index, call := range calls {
		if names := userBot5ToolNames(call); !slices.Equal(names, tools) {
			t.Errorf("turn %d had the tools %q, not the laptop's %q", index, names, tools)
		}
	}
	self.act(ctx, t, "unmanage", map[string]any{})

	// She opens another agent there, with the laptop's tools alone.
	managed = self.page.Remote(ctx, t, "chat", "manage", unopened, nil)
	if managed == nil {
		t.Fatalf("the page does not reach the laptop again: %s\n%s", self.page.diagnosis(), laptop.recentLogs())
	}
	self.scope = map[string]any{"harness": self.target, "view": managed.View}
	launch := map[string]any{"name": userBot5PageLookout, "model": computetest.ScriptedModelDefaultName, "instructions": "Look after the hall.",
		"tools": []string{"read", "page_reads_all"}}
	if refused := self.page.Remote(ctx, t, "chat", "launch", self.scope, launch); refused != nil {
		t.Error("the laptop opened an agent with a tool only the page names")
	}
	// the page hears only a refusal, and the laptop's log says it was the agent's own
	if err := self.page.await(ctx, func() bool {
		return strings.Contains(laptop.recentLogs(), "an agent launched from another device did not start: ")
	}); err != nil {
		t.Errorf("the laptop refused the page's agent for another reason: %v\n%s", err, laptop.recentLogs())
	}
	launch["tools"] = []string{"read"}
	if err := desk.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userBot5PageLook}, Text: []string{userBot5PageLooked}}); err != nil {
		t.Fatal(err)
	}
	self.agent = self.act(ctx, t, "launch", launch).Agent
	shown := len(self.heard)
	self.act(ctx, t, "watch", map[string]any{"agents": []string{self.agent}, "level": "all"})
	self.command(ctx, t, sidecar.HarnessRpcPrompt, userBot5PageLook)
	self.hear(ctx, t, "the second agent's answer", func(event *sidecar.HarnessEvent, _ bool) bool {
		message := (*sidecar.HarnessPiMessage)(nil)
		if event != nil && event.Type == sidecar.HarnessEventMessageEnd {
			message = event.Message()
		}
		return message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() == userBot5PageLooked
	})
	calls = desk.Calls()
	if names := userBot5ToolNames(calls[len(calls)-1]); len(calls) != 7 || !slices.Equal(names, []string{"read"}) {
		t.Errorf("the second agent took turn %d with the tools %q", len(calls), names)
	}
	if own := self.browser.Calls(); len(own) != 0 {
		t.Errorf("the page's own model answered %d times for the laptop's", len(own))
	}
	self.showHeard(t, "the laptop's agent", self.heard[:shown], "Checking the note.", "Reviewing the saved note.", userBot5PageSaved)
	self.showHeard(t, "the second agent", self.heard[shown:], userBot5PageLooked)
	closing.Screens().Showed(userVariantLaptop, "the agent's terminal", terminal.screen())
	closing.Screens().Says(userVariantLaptop, "the agent's terminal", userBot5PageSaved)

	// Once Dana takes the browser out, the laptop answers it no more.
	revoking := laptop.Terminal(ctx, t, "devices", "revoke", self.pageId.String())
	revoking.AnswerOrdinaryRemoval()
	revoking.Await("Revoke it?")
	revoking.Answer("yes")
	revoking.Finish()
	if err := self.page.await(ctx, func() bool {
		return self.page.Remote(ctx, t, "chat", "command", self.scope, map[string]any{"agent": self.agent, "mode": sidecar.HarnessRpcPrompt, "text": "Too late."}) == nil
	}); err != nil {
		t.Fatalf("a revoked browser still directs the laptop's agent: %v", err)
	}
	if again := self.page.Remote(ctx, t, "chat", "manage", unopened, nil); again != nil {
		t.Errorf("a revoked browser reaches the laptop's agents %+v", again.Agents)
	}
	terminal.Answer("/quit")
	terminal.End()

	const wrote = "write of the shared file"
	closing.Effects().Did(wrote, userVariantPhone)
	closing.Effects().Did(wrote, userVariantLaptop)
	closing.Effects().Read(wrote, func(ctx context.Context) ([]string, error) {
		history, err := self.Phone.app.Core().EvsClient().Repo(repoId).History(ctx, &sidecar.EvsReadArgs{Path: userBot5Path, Fresh: true})
		if err != nil {
			return nil, err
		}
		names := map[sidecar.Id]string{self.phone.id(): userVariantPhone, laptop.Binding.SidecarId: userVariantLaptop}
		writers := []string{}
		for _, version := range history.Versions {
			writers = append(writers, fmt.Sprint(names[version.SignerSidecarId]))
		}
		return writers, nil
	})
	plantUserBotWords(closing, map[string][]string{
		"a prompt": {userBot5Prompt, userBot5Steer, userBot5Follow}, "an answer": {"Reviewing the saved note."},
	})
	self.finish(ctx, t, "repo_create by phone", "repo_grant by phone", "bridge_address by laptop", "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser",
		"key_register by laptop", "key_register by browser", "repo_create(agents) by laptop", "repo_create(agent) by laptop",
		"repo_create(agent) by laptop", "sidecar_revoke by laptop")
}

// The phone reads the decision as Dana's on that page, on the device's own channel.
func (self *userBot5Page) requireDecidedOnPage(ctx context.Context, t testing.TB, approval string) {
	t.Helper()
	approvalId, err := sidecar.ParseId(approval)
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the page's decision on the phone", func(step context.Context) (bool, error) {
		decision, err := self.phone.record.Approvals().Decision(step, approvalId)
		if errors.Is(err, sidecar.ErrRecordApprovalPending) || errors.Is(err, sidecar.ErrRecordApprovalUnknown) || errors.Is(err, sidecar.ErrGkmKeyMissing) || churnLoadTransient(err) != "" {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(decision.Signed.GetSignerId(), self.pageId.Bytes()) || decision.Decision.GetUses() != 1 ||
			protocol.ApprovalChannel(decision.Decision.GetChannel()) != protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE {
			t.Fatalf("the decision is signed by %x on channel %d, not by the page", decision.Signed.GetSignerId(), decision.Decision.GetChannel())
		}
		return true, nil
	})
}

// Keeps what the page showed of one agent for the close.
func (self *userBot5Page) showHeard(t testing.TB, what string, events []*sidecar.HarnessEvent, parts ...string) {
	t.Helper()
	lines := []string{}
	for _, event := range events {
		line, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	showUserBotOutput(self.closing, "browser", what, strings.Join(lines, "\n"), parts...)
}

// The value of a JSON text in one spelling: a page holds the events as the browser's objects, which keep a string's
// value and not Go's escapes of it. Numbers keep their digits.
func userBot5PageValue(t testing.TB, raw []byte) json.RawMessage {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	spelled, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return spelled
}

// The names of the tools one call of a model was given, sorted.
func userBot5ToolNames(call *computetest.ScriptedCall) []string {
	names := []string{}
	for _, tool := range call.Request.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}
