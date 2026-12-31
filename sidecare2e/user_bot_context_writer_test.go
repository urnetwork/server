//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-4's conversation by another writer: Dana's CI machine is no device of hers, and what she takes over from its
// agent taints her run.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A tagged machine's taint bit is its own word (D-CTXH-9). What Dana's CI machine deposits in her vault as a conversation
// reads as untrusted in what she is shown before she continues it, and taints the run that takes it, while its text
// reaches her model whole. The machine files the conversation itself, as one somebody broke into can: its own Harness
// opens no run, whose claim only the vault's own devices can write (DESIGN-COMPUTE QD-2094).
func TestE2eUserBot4OtherWriter(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", "hosted")
	closing := newCaseClose(t, "BOT-4", nil)
	closing.leaveOut("the case reads the machine's run and Dana's continuation back from her vault call by call", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		deskModel := newUserBot4Model(t, false, userBot4Turn(bot4DeskModel, bot4SecondPrompt, bot4SecondAnswer))
		sidecar.UseInferReleaseManifestForTest(t, deskModel.Manifest())
		worldSettings := DefaultWorldSettings()
		worldSettings.CaseClose = closing
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-ci-machine"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{"ci"}
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "open Dana's team", err, nil)
		}
		desk := team.WorldNetwork.Owner()
		vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, team.WorldNetwork, vaultId)
		machines, err := team.AddTagged(ctx, desk, settings.Tags[0], 1)
		if err != nil {
			world.FailProgress(t, "enroll Dana's CI machine", err, nil)
		}
		machine := machines[0]
		machineRecord := userBot4Record(t, machine.Sidecar())
		if err := machineRecord.BindMemberReplica(machine.Follower().Client(), machine.Sidecar().EvsClient()); err != nil {
			t.Fatal(err)
		}
		// a chaos run loses evs's answer to what the machine deposits in the vault, or to what the desk writes there next
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%2), vaultId))
		runId, machineId := depositUserBot4Conversation(ctx, t, machine.Sidecar(), machineRecord), machine.Sidecar().Identity().SidecarId

		deskCore := desk.Sidecar()
		deskRecord := userBot4Record(t, deskCore)
		if err := deskRecord.BindMemberReplica(desk.Follower().Client(), deskCore.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := deskRecord.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		deskHarness := userBot4Harness(t, deskCore, deskModel)
		awaitPassiveVaultT3(t, ctx, "the CI machine's run in Dana's vault", func(ctx context.Context) (bool, error) {
			// her desk takes in what others deposit, as the pass of ur daemon's record loop does
			if err := deskRecord.Ingester().Ingest(ctx, vaultId); err != nil {
				return false, err
			}
			if err := flushCaseRecord(ctx, deskRecord); err != nil {
				return false, err
			}
			view, err := deskRecord.SessionReader().Open(ctx, vaultId, runId)
			return err == nil && len(view.Nodes) == 2, nil
		})
		continues, err := deskCore.SessionContinue()
		if err != nil {
			t.Fatal(err)
		}
		spec := &sidecar.SessionContinueSpec{RunId: runId, Name: "dana-takes-over", Model: bot4DeskModel}
		plan, err := continues.Plan(ctx, spec)
		if err != nil {
			t.Fatalf("read what the CI machine's run carries: %v", err)
		}
		if plan.WriterSidecarId != machineId || plan.NodeCount != 2 || plan.UntrustedCount != 2 || plan.FlaggedCount != 0 || !plan.Tainted {
			t.Fatalf("Dana is not told that another machine wrote this conversation: %+v", plan)
		}
		continued, err := continues.Continue(ctx, spec)
		if err != nil {
			t.Fatalf("take over the CI machine's conversation: %v", err)
		}
		taken, ok := deskHarness.Agent(continued.AgentId)
		if !ok || !taken.Run().Tainted() {
			t.Fatalf("Dana's run did not take the other writer's taint, open %t", ok)
		}
		defer taken.Close()
		showUserBotAgent(t, closing, "desk", "the conversation she goes on with", taken, bot4SecondAnswer)
		userBot4Prompt(ctx, t, taken, bot4SecondPrompt)
		text := strings.Builder{}
		for _, message := range userBot4ModelCalls(t, "Dana's continuation", deskModel, 1)[0].Request.Messages {
			text.WriteString(message.Text())
			text.WriteByte('\n')
		}
		if !strings.Contains(text.String(), bot4FirstPrompt) || !strings.Contains(text.String(), bot4FirstAnswer) {
			t.Fatal("Dana's model did not read the conversation she took over")
		}
		userBot4Flush(ctx, t, deskRecord)
		disturbed()
		closing.Effects().Did("conversation taken over", runId.String())
		closing.Effects().Read("conversation taken over", func(ctx context.Context) ([]string, error) {
			view, err := deskRecord.SessionReader().Open(ctx, vaultId, taken.Run().Id())
			if err != nil {
				return nil, err
			}
			parents := []string{}
			for _, node := range view.Nodes {
				if parentId, err := sidecar.IdFromBytes(node.Body.GetParentRunId()); err == nil {
					parents = append(parents, parentId.String())
				}
			}
			return parents, nil
		})
		showUserBotOutput(closing, "desk", "the conversation she took over", text.String(), bot4FirstAnswer)
		plantUserBotWords(closing, map[string][]string{"an answer": {bot4FirstAnswer, bot4SecondAnswer}})
		expectUserBotNetwork(closing, team.WorldNetwork, []string{bot4FirstAnswer, bot4SecondAnswer},
			map[sidecar.Id]string{deskCore.Identity().SidecarId: "desk", machineId: "CI machine"})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Files a prompt and its answer as a run of core's own, each chained to the one before and with its taint bit clear, and
// publishes them to the vault of the member the machine stands for. Answers the run.
func depositUserBot4Conversation(ctx context.Context, t testing.TB, core *sidecar.Sidecar, record *sidecar.SidecarRecord) sidecar.Id {
	t.Helper()
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "ci-review"}); err != nil {
		t.Fatalf("open the CI machine's run: %v", err)
	}
	now := time.Now().UTC()
	// a first node's parent counts as 32 zero bytes
	parentNodeId, parentChain, parentEntryId := []byte(nil), make([]byte, sha256.Size), "null"
	for index, message := range []string{
		fmt.Sprintf(`{"content":%q,"role":"user","timestamp":%d}`, bot4FirstPrompt, now.UnixMilli()),
		fmt.Sprintf(`{"content":[{"text":%q,"type":"text"}],"role":"assistant","stopReason":"stop","timestamp":%d}`, bot4FirstAnswer, now.UnixMilli()),
	} {
		entryId := fmt.Sprintf("0000000%d", index+1)
		item, err := sidecar.CanonicalJson(fmt.Appendf(nil, `{"id":%q,"message":%s,"parentId":%s,"timestamp":%q,"type":"message"}`,
			entryId, message, parentEntryId, now.Format("2006-01-02T15:04:05.000Z")))
		if err != nil {
			t.Fatal(err)
		}
		itemSha256 := sha256.Sum256(item)
		chainSha256 := sha256.Sum256(append(append([]byte{}, parentChain...), itemSha256[:]...))
		nodeId := sidecar.NewId()
		if _, err := record.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindSessionEntry, Source: sidecar.RecordSourceObserved, RunId: &runId,
			Body: &protocol.SessionEntryBody{NodeId: nodeId.Bytes(), ParentNodeId: parentNodeId, Type: uint32(sidecar.SessionNodeMessage),
				Item: item, ItemSha256: itemSha256[:], ChainSha256: chainSha256[:]}}); err != nil {
			t.Fatalf("file a node of the CI machine's conversation: %v", err)
		}
		parentNodeId, parentChain, parentEntryId = nodeId.Bytes(), chainSha256[:], fmt.Sprintf("%q", entryId)
	}
	userBot4Flush(ctx, t, record)
	return runId
}
