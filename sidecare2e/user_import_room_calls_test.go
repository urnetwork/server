//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The calls an import makes through its container's socket, the cards they wait on and Dana's agents who may hear of
// them, for the cases over user_import_room_world_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a call of the import's came to.
type userImportRoomAnswer struct {
	reply *userFlHarnessReply
	err   error
}

// Has the import call an MCP tool and leaves it to its answer, since a call that waits for Dana holds its harness.
func (self *userImportRoom) tool(ctx context.Context, tool string, args map[string]any) <-chan *userImportRoomAnswer {
	answered := make(chan *userImportRoomAnswer, 1)
	go func() {
		reply, err := self.turn(ctx, &userFlHarnessCall{Op: "tool", Tool: tool, Args: args})
		answered <- &userImportRoomAnswer{reply: reply, err: err}
	}()
	return answered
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

func requireImportWaits(t testing.TB, answered <-chan *userImportRoomAnswer) {
	t.Helper()
	select {
	case answer := <-answered:
		t.Fatalf("the import's call did not wait for Dana: %+v, %v", answer.reply, answer.err)
	default:
	}
}

func awaitImportAnswer(ctx context.Context, t testing.TB, answered <-chan *userImportRoomAnswer) *userFlHarnessReply {
	t.Helper()
	select {
	case answer := <-answered:
		if answer.err != nil {
			t.Fatalf("the import's call: %v", answer.err)
		}
		return answer.reply
	case <-ctx.Done():
		t.Fatalf("the import's call had no answer: %v", ctx.Err())
		return nil
	}
}

func requireImportAnswered(ctx context.Context, t testing.TB, answered <-chan *userImportRoomAnswer) *userFlHarnessReply {
	t.Helper()
	reply := awaitImportAnswer(ctx, t, answered)
	if reply.Refusal != "" || len(reply.Result) == 0 {
		t.Fatalf("the import's call was refused: %+v", reply)
	}
	return reply
}

func requireImportRefused(ctx context.Context, t testing.TB, answered <-chan *userImportRoomAnswer) {
	t.Helper()
	if reply := awaitImportAnswer(ctx, t, answered); reply.Refusal == "" {
		t.Fatalf("the import's call ran: %+v", reply)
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
		t.Fatalf("the card of the import's %s: %v", operation, err)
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

func requireNoMessages(ctx context.Context, t testing.TB, client *sidecar.AgentsClient, names ...string) {
	t.Helper()
	for _, name := range names {
		if deliveries, _ := readUserBotAgentDeliveries(ctx, t, client, sidecar.AgentName(name), sidecar.NewAgentWakeLimiter(sidecar.DefaultSidecarSettings().Skill)); len(deliveries) != 0 {
			t.Fatalf("%s received %d messages", name, len(deliveries))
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
