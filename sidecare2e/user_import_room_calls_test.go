//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The calls an import makes through its container's socket, the cards they wait on and Dana's agents who may hear of
// them, for the cases over user_import_room_world_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Has a subagent of the import's call an MCP tool, which the import does not wait for.
func (self *userImportRoom) tool(ctx context.Context, t testing.TB, tool string, args map[string]any) {
	t.Helper()
	if _, err := self.turn(ctx, &userFlHarnessCall{Op: "aside", Tool: tool, Args: args}); err != nil {
		t.Fatalf("the import calls %s: %v", tool, err)
	}
}

// Fails unless the subagent's call still waits and the import takes a turn meanwhile.
func (self *userImportRoom) requireWaits(ctx context.Context, t testing.TB) {
	t.Helper()
	asked, answered := self.model.count(), 0
	for _, op := range []string{"asked", "prompt", "asked"} {
		reply, err := self.turn(ctx, &userFlHarnessCall{Op: op, Text: "Meanwhile, read the README."})
		if err != nil {
			t.Fatalf("a turn beside the waiting call: %v", err)
		}
		if op == "asked" && !reply.Waiting {
			answered++
		}
	}
	if answered != 0 {
		t.Fatal("the import's call did not wait for Dana")
	}
	if self.model.count() == asked {
		t.Fatal("the import's other turn never reached its model")
	}
}

// The answer to the harness's open call. failed says that it came back as a refusal or an error.
func (self *userImportRoom) awaitAnswer(ctx context.Context, t testing.TB) (reply *userFlHarnessReply, failed bool) {
	t.Helper()
	reply, err := self.turn(ctx, &userFlHarnessCall{Op: "answer"})
	if err != nil {
		t.Fatalf("the import's call: %v", err)
	}
	if reply.Refusal != "" {
		return reply, true
	}
	var result struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		t.Fatalf("the import's call answered %s: %v", reply.Result, err)
	}
	return reply, result.IsError
}

// The harness's answer, which must be no refusal.
func (self *userImportRoom) requireAnswered(ctx context.Context, t testing.TB) *userFlHarnessReply {
	t.Helper()
	reply, failed := self.awaitAnswer(ctx, t)
	if failed {
		t.Fatalf("the import's call was refused: %s%s", reply.Refusal, reply.Result)
	}
	return reply
}

// Fails unless the import is told its call did not run for want of Dana's yes.
func (self *userImportRoom) requireRefused(ctx context.Context, t testing.TB) {
	t.Helper()
	const says = "the import cannot make this call without its current personal authorization"
	if reply, failed := self.awaitAnswer(ctx, t); !failed || !strings.Contains(reply.Refusal+string(reply.Result), says) {
		t.Fatalf("the import's call was not refused for want of Dana's yes: %s%s", reply.Refusal, reply.Result)
	}
}

// The lines of a part's name in the room's own log, which says what the import is not told of a refusal.
func (self *userImportRoomWorld) logged(room *userImportRoom, part string) string {
	lines := []string{}
	for _, body := range self.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+room.room.guest.Name) {
		if line := strings.TrimSpace(string(body)); strings.Contains(line, part) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// Fails where a file of the container's keeps a gateway token, or an environment gives its harness another credential.
func (self *userImportRoom) requireNoCredential(t testing.TB) {
	t.Helper()
	if err := filepath.WalkDir(self.root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || strings.HasPrefix(name, self.path("bin")) {
			return err
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(sidecar.GatewayTokenPrefix)) {
			t.Errorf("%s keeps a gateway token", strings.TrimPrefix(name, self.root))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, entry := range self.env {
		if name, _, _ := strings.Cut(entry, "="); strings.HasSuffix(name, "_KEY") || strings.HasSuffix(name, "_TOKEN") {
			t.Errorf("the container's environment has %s", name)
		}
	}
}

// Fails unless each token the container's gateway gave the harness for its turns lives an hour and no longer, or where
// it gives one to a command of the container's that is not the harness's.
func (self *userImportRoom) requireHourTokens(ctx context.Context, t testing.TB, harness string) {
	t.Helper()
	data, err := os.ReadFile(self.path("token-times"))
	if err != nil {
		t.Fatalf("the tokens the import's harness asked for: %v", err)
	}
	for line := range strings.Lines(string(data)) {
		var name string
		var given, ends int64
		if _, err := fmt.Sscan(line, &name, &given, &ends); err != nil {
			t.Fatalf("the times of a gateway token, %q: %v", line, err)
		}
		// the daemon counts the hour from a moment before the token is given
		if life := time.Duration(ends-given) * time.Millisecond; name != harness || life <= 59*time.Minute || time.Hour < life {
			t.Errorf("a gateway token of %s for %s lives %s more, not an hour", harness, name, life)
		}
	}
	if output, err := self.exec(ctx, nil, "ur", "gateway", "token", "--harness", harness); err == nil ||
		!strings.Contains(err.Error(), sidecar.ErrEnclaveContainerCaller.Error()) {
		t.Errorf("a command beside the import's %s asked for its gateway token: %v (%d bytes)", harness, err, len(output))
	}
}

// Every card of an import's write that waits on Dana's phone.
func (self *userImportRoomWorld) importCards() []*sdk.SidecarApprovalItem {
	cards := []*sdk.SidecarApprovalItem{}
	if items := self.phone.app.GetApprovals().GetPending(); items != nil {
		for index := range items.Len() {
			if item := items.Get(index); strings.Contains(item.Text, computetest.FakePackStack+" • ") {
				cards = append(cards, item)
			}
		}
	}
	return cards
}

// Waits for the card of the import's operation, and fails unless it shows each text whole for one use by Dana alone.
func (self *userImportRoomWorld) importCard(ctx context.Context, t testing.TB, operation string, texts ...string) *sdk.SidecarApprovalItem {
	t.Helper()
	cardCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	card, err := self.awaitCard(cardCtx, func(item *sdk.SidecarApprovalItem) bool {
		return strings.Contains(item.Text, computetest.FakePackStack+" • "+operation)
	})
	if err != nil {
		t.Fatalf("the card of the import's %s: %v%s", operation, err, self.told(ctx))
	}
	if card.Kind != sdk.SidecarApprovalKindRequest || card.Uses != 1 || card.Channel != "device" || card.Refused != "" {
		t.Fatalf("the import's %s is not one device decision: %+v", operation, card)
	}
	for _, text := range texts {
		if !strings.Contains(card.Text, strings.TrimSpace(text)) {
			t.Fatalf("the card of the import's %s does not show %q:\n%s", operation, text, card.Text)
		}
	}
	return card
}

// What each import was told of a call that waits for no card.
func (self *userImportRoomWorld) told(ctx context.Context) string {
	self.stateLock.Lock()
	rooms := slices.Collect(maps.Values(self.rooms))
	self.stateLock.Unlock()
	text := &strings.Builder{}
	for _, room := range rooms {
		if asked, err := room.turn(ctx, &userFlHarnessCall{Op: "asked"}); err != nil || asked.Waiting {
			continue
		}
		if reply, err := room.turn(ctx, &userFlHarnessCall{Op: "answer"}); err == nil {
			fmt.Fprintf(text, "\nthe import was told: %s%s", reply.Refusal, reply.Result)
		}
	}
	return text.String()
}

// Decides a card on the phone.
func (self *userImportRoomWorld) answerCard(ctx context.Context, t testing.TB, card *sdk.SidecarApprovalItem, verdict string) {
	t.Helper()
	id, err := sidecar.ParseId(card.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.decideOnPhone(ctx, id, verdict, nil); err != nil {
		t.Fatalf("answer the card: %v", err)
	}
}

// The signed request behind a card of the import's, in Dana's record as her phone reads it: it names the import, the call,
// its run and her desk, whose approvals gate holds an import's calls.
func (self *userImportRoomWorld) recordedCall(ctx context.Context, t testing.TB, room *userImportRoom, card *sdk.SidecarApprovalItem, operation string) sidecar.Id {
	t.Helper()
	id, err := sidecar.ParseId(card.ApprovalId.String())
	if err != nil {
		t.Fatal(err)
	}
	pending, err := self.phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range pending {
		if row.Request == nil || row.Request.ApprovalId() != id {
			continue
		}
		request := row.Request.Request
		if row.Refused != nil || !strings.HasPrefix(row.Request.Action.Action.GetSend().GetText(), computetest.FakePackStack+" • "+operation+"\n") ||
			!bytes.Equal(request.GetRequesterSidecarId(), self.desk.core.Identity().SidecarId.Bytes()) || !bytes.Equal(request.GetRunId(), room.runId.Bytes()) {
			t.Fatalf("the record's request of the import's %s: %v (%v)", operation, request, row.Refused)
		}
		return id
	}
	t.Fatalf("Dana's record has no request of the import's %s", operation)
	return id
}

// Fails unless the call's request stands as state on Dana's desk, and her record has the decision that made it so.
func (self *userImportRoomWorld) requireRecorded(ctx context.Context, t testing.TB, id sidecar.Id, state sidecar.ApprovalStatusState) {
	t.Helper()
	status, err := self.desk.gate.Inbox().Status(id)
	if err != nil {
		t.Fatalf("the import's request %s: %v", id, err)
	}
	_, err = self.phoneRecord.Approvals().Decision(ctx, id)
	if undecided := errors.Is(err, sidecar.ErrRecordApprovalPending); err != nil && !undecided || undecided != (state == sidecar.ApprovalStatusExpired) {
		t.Fatalf("Dana's record of the import's request %s, which should be %s: %v", id, state, err)
	}
	if status.State != state {
		t.Fatalf("the import's request %s is %s, want %s", id, status.State, state)
	}
}

// Answers a card whose limit has passed, as a phone that still shows it would.
func (self *userImportRoomWorld) decideLate(ctx context.Context, card *sdk.SidecarApprovalItem, verdict string) error {
	answer := make(chan error, 1)
	decideShownApproval(self.phone.app.GetApprovals(), card, verdict, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err == nil && (result == nil || !result.Ok) {
			err = fmt.Errorf("the phone's decision: %+v", result)
		}
		answer <- err
	}))
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Opens Dana's agents repo from her desk and registers agents there, and answers the client that reads their inboxes.
func (self *userImportRoomWorld) registerAgents(ctx context.Context, t testing.TB, names ...string) *sidecar.AgentsClient {
	t.Helper()
	client := userBotAgentsClient(t, self.desk.device)
	me, err := client.RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("open Dana's agents repo: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, self.World, self.network, me.AgentsRepoId, me.InboxRepoId)
	for _, name := range names {
		registration, err := client.Register(ctx, &sidecar.AgentRegisterArgs{Name: name, Harness: "fixture", Model: "fixture", Host: "laptop"})
		if err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		awaitWorldRepoKeys(t, ctx, self.World, self.network, registration.Card.AgentRepo)
	}
	return client
}

// Launches an agents' enclave of Dana's own with Claude Code open in it. Answers the name of the agent there and its room.
func (self *userImportRoomWorld) openAgents(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, name string) (string, *userImportRoom) {
	t.Helper()
	room := self.launchAgents(ctx, t, name)
	if _, err := room.exec(ctx, nil, "ur", "install", userFlClaude, "--gateway"); err != nil {
		t.Fatalf("install Claude Code in %s: %v", name, err)
	}
	session, err := room.openSession(ctx, userFlClaude)
	if err != nil {
		t.Fatalf("open Claude Code in %s: %v", name, err)
	}
	room.keepSession(session)
	// it has its card from its first call of the agents' tools
	if reply, err := session.call(&userFlHarnessCall{Op: "tool", Tool: "agent_inbox", Args: map[string]any{"unread_only": true}}); err != nil || reply.Refusal != "" {
		t.Fatalf("read the inbox in %s: %+v, %v", name, reply, err)
	}
	return string(self.importAgent(ctx, t, client, room)), room
}

// The name a room registered its agent under in Dana's agents repo, once her desk reads it.
func (self *userImportRoomWorld) importAgent(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, room *userImportRoom) sidecar.AgentName {
	t.Helper()
	writer := room.room.guest.Sidecar().Identity().SidecarId
	var name sidecar.AgentName
	awaitPassiveVaultT3(t, ctx, "the room's agent to be in Dana's agents repo", func(ctx context.Context) (bool, error) {
		read, err := client.ReadAgents(ctx, nil)
		if err != nil {
			return false, err
		}
		for _, agent := range read.Agents {
			if agent.Card != nil && agent.Card.AgentCardRead != nil && agent.Card.Card != nil && agent.Card.WriterSidecarId == writer {
				name = agent.Card.Card.Name
				return true, nil
			}
		}
		return false, nil
	})
	return name
}

// Requires that none of the named agents has a message to read.
func requireNoMessages(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, names ...string) {
	t.Helper()
	for _, name := range names {
		if deliveries, _ := readUserBotAgentDeliveries(ctx, t, client, sidecar.AgentName(name), sidecar.NewAgentWakeLimiter(sidecar.DefaultSidecarSettings().Skill)); len(deliveries) != 0 {
			t.Fatalf("%s received %d messages", name, len(deliveries))
		}
	}
}

// Fails where name's inbox holds a message that says body.
func requireNotDelivered(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, name, body string) {
	t.Helper()
	deliveries, _ := readUserBotAgentDeliveries(ctx, t, client, sidecar.AgentName(name), sidecar.NewAgentWakeLimiter(sidecar.DefaultSidecarSettings().Skill))
	for _, delivery := range deliveries {
		if strings.Contains(delivery.Message.Message.Body, body) {
			t.Fatalf("%s received a message nobody approved", name)
		}
	}
}

// Waits until name's inbox holds count messages.
func awaitImportMessages(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, name string, count int) []*sidecar.AgentDelivery {
	t.Helper()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	var arrived []*sidecar.AgentDelivery
	for {
		deliveries, _ := readUserBotAgentDeliveries(ctx, t, client, sidecar.AgentName(name), sidecar.NewAgentWakeLimiter(sidecar.DefaultSidecarSettings().Skill))
		for _, delivery := range deliveries {
			if !slices.ContainsFunc(arrived, func(held *sidecar.AgentDelivery) bool { return held.Message.Message.Id == delivery.Message.Message.Id }) {
				arrived = append(arrived, delivery)
			}
		}
		if count <= len(arrived) {
			return arrived
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("%s received %d messages, want %d: %v", name, len(arrived), count, ctx.Err())
		}
	}
}
