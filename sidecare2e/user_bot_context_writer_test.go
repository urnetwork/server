//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-4's conversation by another writer: Dana's CI machine is no device of hers, and what she takes over from its
// agent taints her run.
package sidecare2e

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A tagged machine's taint bit is its own word (D-CTXH-9). Its agent's run reaches Dana's vault as the product files
// it, reads as untrusted in what she is shown before she continues, and taints the run that continues it, while its
// text reaches her model whole.
func TestE2eUserBot4OtherWriter(t *testing.T) {
	reportUserCase(t, "BOT-4", "hosted")
	closing := newCaseClose(t, "BOT-4", nil)
	closing.leaveOut("the case reads the machine's run and Dana's continuation back from her vault call by call", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		machineModel := newUserBot4Model(t, false, userBot4Turn(bot4DeskModel, bot4FirstPrompt, bot4FirstAnswer))
		deskModel := newUserBot4Model(t, false, userBot4Turn(bot4DeskModel, bot4SecondPrompt, bot4SecondAnswer))
		sidecar.UseInferReleaseManifestForTest(t, machineModel.Manifest())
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
		agent, err := userBot4Harness(t, machine.Sidecar(), machineModel).NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "ci-review", Model: bot4DeskModel})
		if errors.Is(err, sidecar.ErrSessionClaimUnavailable) {
			// the claim every run takes first is a file in the owner's vault, which a tagged machine only deposits to
			t.Skip("requires a session claim a tagged machine can hold (DESIGN-COMPUTE QD-2094): its Harness opens no run, so no other writer's node reaches Dana's vault")
		}
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, bot4FirstPrompt)
		userBot4ModelCalls(t, "the CI machine's conversation", machineModel, 1)
		if agent.Run().Tainted() {
			t.Fatal("the machine calls its own conversation tainted")
		}
		agent.Close()
		userBot4Flush(ctx, t, machineRecord)
		runId, machineId := agent.Run().Id(), machine.Sidecar().Identity().SidecarId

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
			view, err := deskRecord.SessionReader().Open(ctx, vaultId, runId)
			return err == nil && len(view.Calls) == 1, nil
		})
		continues, err := deskCore.SessionContinue()
		if err != nil {
			t.Fatal(err)
		}
		spec := &sidecar.SessionContinueSpec{RunId: runId, Name: "dana-takes-over"}
		plan, err := continues.Plan(ctx, spec)
		if err != nil {
			t.Fatalf("read what the CI machine's run carries: %v", err)
		}
		if plan.WriterSidecarId != machineId || plan.NodeCount == 0 || plan.UntrustedCount != plan.NodeCount || plan.FlaggedCount != 0 || !plan.Tainted {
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
		userBot4Prompt(ctx, t, taken, bot4SecondPrompt)
		text := strings.Builder{}
		for _, message := range userBot4ModelCalls(t, "Dana's continuation", deskModel, 1)[0].Request.Messages {
			text.WriteString(message.Text())
			text.WriteByte('\n')
		}
		if !strings.Contains(text.String(), bot4FirstPrompt) || !strings.Contains(text.String(), bot4FirstAnswer) {
			t.Fatal("Dana's model did not read the conversation she took over")
		}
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
		closing.finish(ctx, t)
	})
}
