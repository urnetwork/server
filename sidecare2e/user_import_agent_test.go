//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-6 to IMP-10: what an import does once it runs, over the world of user_import_room_world_test.go. IMP-1 to IMP-5
// are in user_import_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// IMP-8: an import asks Dana before a word of it reaches another agent, and what does reach one says where it is from.
func TestE2eUserImp8(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-8")
	runUserImportRoomWorld(t, defaultUserImportRoomWorldSettings(), func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const declined, broadcast, sent = "Take the rate-limit notes from me, dawdler.", "Everyone: the build is green, larkspur.", "The rate limits are in the notes, marigold."
		laptop := world.registerAgents(ctx, t, "planner", "checker")
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")

		// 1. the whole message is on the card, and a declined one reaches nobody
		answer := room.tool(ctx, "agent_send", map[string]any{"to": "planner", "subject": "Notes", "body": declined})
		card := world.importCard(ctx, t, "agent_send", "planner", declined)
		requireImportWaits(t, answer)
		requireNoMessages(ctx, t, laptop, "planner", "checker")
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		requireImportRefused(ctx, t, answer)
		requireNoMessages(ctx, t, laptop, "planner", "checker")

		// 2. a broadcast is one card, and nothing goes to anybody until it is decided
		answer = room.tool(ctx, "agent_broadcast", map[string]any{"body": broadcast, "scope": "mine"})
		card = world.importCard(ctx, t, "agent_broadcast", broadcast)
		requireImportWaits(t, answer)
		if pending := world.importCards(); len(pending) != 1 {
			t.Fatalf("one broadcast waits on %d cards", len(pending))
		}
		requireNoMessages(ctx, t, laptop, "planner", "checker")
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		requireImportRefused(ctx, t, answer)
		requireNoMessages(ctx, t, laptop, "planner", "checker")

		// 4. an approved one arrives once, from the import and tainted
		answer = room.tool(ctx, "agent_send", map[string]any{"to": "planner", "subject": "Notes", "body": sent})
		card = world.importCard(ctx, t, "agent_send", "planner", sent)
		requireNoMessages(ctx, t, laptop, "planner", "checker")
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		requireImportAnswered(ctx, t, answer)
		arrived := awaitImportMessages(ctx, t, laptop, "planner", 1)
		if message := arrived[0].Message.Message; message.Body != sent || !arrived[0].Taints {
			t.Fatalf("the import's message arrived as %+v (taints %t)", message, arrived[0].Taints)
		}
		requireNoMessages(ctx, t, laptop, "checker")
		if pending := world.importCards(); len(pending) != 0 {
			t.Fatalf("%d cards still wait", len(pending))
		}
		qualification.hold()
	})
}

// IMP-10: outside its own branch an import writes nothing Dana did not approve on the exact card, however she writes
// to the same people and files herself.
func TestE2eUserImp10(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-10")
	settings := defaultUserImportRoomWorldSettings()
	// one parked call is left past its limit
	settings.ApprovalTimeout = 45 * time.Second
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const content, late, mail = "Rate limits: 100 a minute, saffron.\n", "Rate limits: none at all, bramble.\n", "The order is in, and thank you, juniper."
		notes, err := world.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create the notes repo: %v", err)
		}
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		evs, err := world.desk.device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		standing := func(path string) string {
			t.Helper()
			var content bytes.Buffer
			_, err := evs.Repo(notes).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
			if errors.Is(err, sidecar.ErrEvsPathAbsent) {
				return ""
			}
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			return content.String()
		}

		// 1. the card shows the path and the content, and the file stands only once she approves
		write := map[string]any{"repo": notes.String(), "path": "limits.md", "content": content, "base_version": 0}
		answer := room.tool(ctx, "evs_write", write)
		card := world.importCard(ctx, t, "evs_write", "limits.md", content)
		requireImportWaits(t, answer)
		if standing("limits.md") != "" {
			t.Fatal("the file was written before Dana decided")
		}
		world.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
		requireImportAnswered(ctx, t, answer)
		if standing("limits.md") != content {
			t.Fatal("the approved write is not the one that stands")
		}
		// a read needs nobody
		requireImportAnswered(ctx, t, room.tool(ctx, "evs_read", map[string]any{"repo": notes.String(), "path": "limits.md"}))

		// 2. mail waits all the same, whoever it is to, and the import is told
		answer = room.tool(ctx, "mail_send", map[string]any{"from_alias": "dana@mail.example", "to": []string{"bo@shop.example"}, "subject": "The order", "text": mail})
		card = world.importCard(ctx, t, "mail_send", "bo@shop.example", mail)
		requireImportWaits(t, answer)
		world.answerCard(ctx, t, card, sdk.SidecarDecisionDeny)
		requireImportRefused(ctx, t, answer)

		// 4. a call left past its limit never runs, whatever is decided after
		answer = room.tool(ctx, "evs_write", map[string]any{"repo": notes.String(), "path": "late.md", "content": late, "base_version": 0})
		world.importCard(ctx, t, "evs_write", "late.md", late)
		requireImportRefused(ctx, t, answer)
		if standing("late.md") != "" {
			t.Fatal("a call nobody decided wrote its file")
		}
		qualification.hold()
	})
}

// The world itself: a Get of the fixture pack reaches a running room whose harness has a tainted run of its own.
func TestE2eUserImportRoomWorld(t *testing.T) {
	runUserImportRoomWorld(t, defaultUserImportRoomWorldSettings(), func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		room := world.get(ctx, t, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		reply, err := room.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "What can you do here?"})
		if err != nil {
			t.Fatal(err)
		}
		if reply.ModelStatus != 200 || reply.Answer == "" || room.model.count() == 0 {
			t.Fatalf("the import's turn got no answer from its room's model: %+v", reply)
		}
		runs, err := room.room.guest.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if room.runId == (sidecar.Id{}) || !runs.Tainted(room.runId) {
			t.Fatal("the import's run is not tainted")
		}
	})
}
