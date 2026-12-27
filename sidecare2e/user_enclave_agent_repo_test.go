//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-2 and IMP-8 (INTEGRATION.md): the inbox repo of an agent in an enclave, which the person's devices administer
// and the enclave only reads and writes.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// ENC-2 and IMP-8: an agent in Dana's enclave has an inbox of its own, so another agent writes to it first. The
// enclave's own daemon files the repo's creation and places it, her desk or her phone forms its group, and the repo is
// hers: her devices administer it, and the enclave only reads and writes it (DESIGN-COMPUTE §16.6, §20.5).
func TestE2eUserEnc2AgentRepo(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-2", "default")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Egress = "dana-enc2-repo", string(sidecar.EnclaveEgressNone)
	closing := newCaseClose(t, "ENC-2", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const question, answer = "Marjoram-canary: does the parser build there?", "Tarragon-canary: it builds, two warnings."
		const typed = "Chervil-canary: leave the warnings for tomorrow."
		world.public.expectImportWindows(closing)
		world.readsNotice(t, userImportRoomProviderText)
		desk := world.registerAgents(ctx, t, "planner")
		room := world.launchAgents(ctx, t, "build1")
		world.expectRoomEnds(closing, room)
		core := room.room.guest.Sidecar()
		enclaveId := core.Identity().SidecarId
		agents, err := core.AgentsClient()
		if err != nil {
			t.Fatalf("open the enclave's agents client: %v", err)
		}
		// a device of Dana's that is slow to form the group leaves the agent working without its repo, which its next
		// registration goes on with
		var builder *sidecar.AgentRegistration
		told := ""
		awaitPassiveVaultWithinT3(t, ctx, 90*time.Second, "the enclave's agent to have a repo of its own", func(ctx context.Context) (bool, error) {
			registration, err := agents.Register(ctx, &sidecar.AgentRegisterArgs{Name: "builder", Harness: "fixture", Model: "fixture", Host: "enclave:build1"})
			if err != nil {
				// the enclave may not hold the key of Dana's agents repo yet
				if err.Error() != told {
					told = err.Error()
					t.Logf("the enclave's registration: %s", told)
				}
				return false, nil
			}
			builder = registration
			return builder.Card.AgentRepo != (sidecar.Id{}), nil
		})
		repoId := builder.Card.AgentRepo
		if builder.InboxRepoId != repoId {
			t.Fatalf("the agent's messages land in %v, not in its repo %v", builder.InboxRepoId, repoId)
		}
		tip := core.ConfigFollower().Client().Pin().GetVersion()
		state, err := world.desk.device.Follower().Client().WaitFor(ctx, tip)
		if err != nil {
			t.Fatalf("follow the log on Dana's desk: %v", err)
		}
		acl, err := state.Acl()
		if err != nil {
			t.Fatal(err)
		}
		if creatorId, ok := acl.AgentRepoEnclave(repoId); !ok || creatorId != enclaveId || !acl.MemberAgentRepo(world.network.MemberId(), repoId) {
			t.Fatalf("the repo is %v's, %t: %v", creatorId, ok, acl.Repo(repoId))
		}
		admins := acl.Repo(repoId).GetAdmins()
		deskId := world.desk.device.Sidecar().Identity().SidecarId
		isAdmin := func(sidecarId sidecar.Id) bool {
			return slices.ContainsFunc(admins, func(admin *protocol.AclRepoAdminRow) bool { return sidecar.Id(admin.GetSidecarId()) == sidecarId })
		}
		if !isAdmin(deskId) || isAdmin(enclaveId) {
			t.Fatalf("the repo's admins are %v", admins)
		}

		// her laptop's agent writes to it first, in a thread of its own there
		sent, err := desk.Send(ctx, &sidecar.AgentSendArgs{From: "planner", To: "builder", Subject: "Parser", Body: question, RunId: sidecar.NewId(), ToolCallId: "ask"})
		if err != nil || sent.RepoId != repoId {
			t.Fatalf("write to the enclave's agent: %+v, %v", sent, err)
		}
		arrived := awaitImportMessages(ctx, t, agents, "builder", 1)
		if message := arrived[0].Message.Message; message.Body != question || message.From.Name != "planner" || message.Thread != sent.Message.Thread {
			t.Fatalf("the enclave's agent got %+v", message)
		}
		// each text is recorded as the device that opened it read it
		userEncShowed(closing, "the enclave", "its agent's inbox", arrived[0].Message.Message.Body, map[string]string{"question to the enclave's agent": question})
		replied, err := agents.Send(ctx, &sidecar.AgentSendArgs{From: "builder", To: "planner", Thread: sent.Message.Thread, ThreadRepoId: repoId, Body: answer,
			RunId: sidecar.NewId(), ToolCallId: "answer", Tainted: true})
		if err != nil || replied.RepoId != repoId {
			t.Fatalf("answer from the enclave: %+v, %v", replied, err)
		}
		back := awaitImportMessages(ctx, t, desk, "planner", 1)[0].Message.Message
		if back.Body != answer || back.From.SidecarId != enclaveId {
			t.Fatalf("the desk's agent got %+v", back)
		}
		userEncShowed(closing, "laptop", "its agent's inbox", back.Body, map[string]string{"answer of the enclave's agent": answer})

		userEncRestartVaults(t, world.World, qualification)
		// Dana writes to it from her phone, which shows the thread. What she says lands in its own inbox too
		awaitWorldRepoKeys(t, ctx, world.World, world.network, repoId)
		opened := readUserBotAgentsJson[sidecar.DaemonAgentsSendReply](t, func() (string, error) {
			return world.phone.app.Agents().Send(fmt.Sprintf(`{"to":"builder","subject":"Parser","body":%q}`, typed))
		})
		if !opened.Person || opened.AgentSendToolResult == nil || opened.To != "builder" || opened.Repo != hex.EncodeToString(repoId[:]) {
			t.Fatalf("Dana's message went to %+v", opened)
		}
		if message := awaitImportMessages(ctx, t, agents, "builder", 1)[0].Message.Message; message.Body != typed || !message.From.Person || message.Thread.String() != opened.Thread {
			t.Fatalf("the enclave's agent got %+v from Dana", message)
		}
		shown := readUserBotAgentsJson[sidecar.AgentPersonInbox](t, func() (string, error) {
			return world.phone.app.Agents().Inbox(fmt.Sprintf(`{"thread":%q}`, opened.Thread))
		})
		if len(shown.Threads) != 1 || len(shown.Threads[0].Messages) != 1 {
			t.Fatalf("the phone shows of Dana's thread: %+v", shown)
		}
		userEncShowed(closing, "phone", "the thread with the enclave's agent", shown.Threads[0].Messages[0].Body, map[string]string{"message Dana typed": typed})

		// the enclave makes no other repo, and its agent keeps the one it has
		client := core.EvsClient()
		if client == nil {
			t.Fatal("the enclave has no EVS client")
		}
		// this world's client files any statement, so api's own verifier refuses it here
		var refused *sidecar.SidecarApiError
		if _, err := client.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL}); !errors.As(err, &refused) ||
			refused.Status != http.StatusForbidden || refused.Code != "config_refused" {
			t.Errorf("the enclave made a repo of another kind: %v", err)
		}
		// nor a second one for the same agent, as two sends at once would file
		danaId := world.network.MemberId()
		if _, err := client.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_AGENT, OwnerMemberId: &danaId, LabelMac: acl.Repo(repoId).GetLabelMac()}); !errors.As(err, &refused) ||
			refused.Status != http.StatusForbidden || refused.Code != "config_refused" {
			t.Errorf("the enclave made its agent a second repo: %v", err)
		}
		again, err := agents.Register(ctx, &sidecar.AgentRegisterArgs{Name: "builder", Harness: "fixture", Model: "fixture", Host: "enclave:build1"})
		if err != nil || again.Card.AgentRepo != repoId || again.Created {
			t.Errorf("the agent's next registration: %+v, %v", again, err)
		}
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}
