//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-2's child that would loop on messages: it writes to the lead that launched it, and each answers whatever it reads.
// Neither's message starts a turn of the other, so no loop begins, with nothing lost and nobody asked.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userBot2LoopLead  = "tour-planner"
	userBot2LoopChild = "tour-timekeeper"
)

// One device's engine for two agents: each reads and answers for itself.
type userBot2Pair struct {
	*computetest.ScriptedModel
	leadId      func() sidecar.Id
	lead, child *userBot3Talker
}

// Passes a call to its own agent's model.
func (self *userBot2Pair) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if id := call.Request.AgentId; id != nil && *id == self.leadId() {
		return self.lead.Generate(ctx, call, emit)
	}
	return self.child.Generate(ctx, call, emit)
}

// The lead launches a child that asks it about a date. The lead answers in a turn of its own or at Dana's word, and there it
// ends (owner decision 1477): the answer waits in the child's inbox, and both are idle.
func TestE2eUserBot2ChildLoop(t *testing.T) {
	run := newUserVariantRun(t, "BOT-2", "default")
	closing := newCaseClose(t, "BOT-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBotFileModel(t, nil)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		worldSettings := DefaultWorldSettings()
		worldSettings.CaseClose = closing
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-child-loop", 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Skill.WatchPassMinInterval = 50 * time.Millisecond
			settings.Skill.StatusMinInterval = time.Second
		})
		if err != nil {
			world.FailProgress(t, "enroll Dana's desktop", err, nil)
		}
		core := network.Owner().Sidecar()
		client := userBotAgentsClient(t, network.Owner())
		me, err := client.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, me.AgentsRepoId, me.InboxRepoId, vaultId)
		prepareUserBotFileRecord(ctx, t, core)
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		turnOffUserBotReview(ctx, t, core)
		var lead sidecar.HarnessAgent
		pair := &userBot2Pair{ScriptedModel: model, lead: newUserBot3Talker(t, ""), child: newUserBot3Talker(t, userBot2LoopLead),
			leadId: func() sidecar.Id { return lead.Id() }}
		if err := core.SetInferLocalEngine(pair); err != nil {
			t.Fatal(err)
		}
		tools := []string{sidecar.AgentToolWorkPlan, sidecar.AgentToolSend}
		lead, err = harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: userBot2LoopLead, Model: computetest.ScriptedModelDefaultName, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		defer lead.Close()
		// a chaos run loses evs's answer to one of the loop's messages to the lead, which must still come once
		leadCard, err := client.Card(ctx, userBot2LoopLead)
		if err != nil {
			t.Fatal(err)
		}
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%2), leadCard.Card.AgentRepo))
		child, err := harness.Launch(ctx, lead.Id(), &sidecar.HarnessLaunchSpec{
			Name: userBot2LoopChild, Model: computetest.ScriptedModelDefaultName, Instructions: userBot3Ask, Tools: tools,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer child.Close()

		// the child's end starts a turn of the lead's, whose first request may be made before the child's message came. It is
		// answered at Dana's word then
		awaitPassiveVaultT3(t, ctx, "the lead's answer to the child", func(ctx context.Context) (bool, error) {
			if pair.child.sentCount() == 0 || lead.Running() || child.Running() {
				return false, nil
			}
			if pair.lead.sentCount() == 1 {
				return true, nil
			}
			if err := lead.Prompt(ctx, userBot3AskNext, nil); !errors.Is(err, sidecar.ErrHarnessAgentRunning) {
				return false, err
			}
			return false, nil
		})
		var waiting []*sidecar.AgentMessageRead
		awaitPassiveVaultT3(t, ctx, "the lead's answer in the child's inbox", func(ctx context.Context) (bool, error) {
			waiting, err = client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: userBot2LoopChild})
			return len(waiting) == 1, err
		})
		disturbed()
		if waiting[0].Message.Seq != 2 || waiting[0].Trust.Class != sidecar.AgentMessageTrustMemberRun {
			t.Fatalf("message %d of trust %s waits for the child", waiting[0].Message.Seq, waiting[0].Trust.Class)
		}
		// Dana's word to the lead, with nothing new to read, gives the child's inbox the time of a turn
		if err := lead.Prompt(ctx, userBot3AskNext, nil); err != nil {
			t.Fatal(err)
		}
		if err := lead.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		left, err := client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: userBot2LoopLead})
		if err != nil {
			t.Fatal(err)
		}
		if len(left) != 0 || lead.Running() || child.Running() || pair.lead.sentCount() != 1 || pair.child.sentCount() != 1 {
			t.Fatalf("the two went on without Dana: %d messages wait for the lead, which sent %d, and the child sent %d",
				len(left), pair.lead.sentCount(), pair.child.sentCount())
		}
		if lead.Run().Tainted() || child.Run().Tainted() || len(harness.Agents()) != 2 {
			t.Fatal("the loop tainted a run or launched another agent")
		}
		const sent = "message of the loop"
		effects := closing.Effects()
		// as each side's model numbers what it sends
		for _, name := range []string{userBot2LoopLead, userBot2LoopChild} {
			effects.Did(sent, fmt.Sprintf("%s: What about the %dth?", name, 1))
		}
		effects.Read(sent, func(ctx context.Context) ([]string, error) {
			inbox, err := client.PersonInbox(ctx, &sidecar.AgentPersonInboxArgs{Thread: waiting[0].Message.Thread.String()})
			if err != nil {
				return nil, err
			}
			said := []string{}
			for _, thread := range inbox.Threads {
				for _, message := range thread.Messages {
					said = append(said, message.From+": "+message.Body)
				}
			}
			return said, nil
		})
		showUserBotAgents(closing, "desktop", "what the lead heard", pair.lead.texts(), userBot2LoopChild)
		plantUserBotWords(closing, map[string][]string{"an agent's name": {userBot2LoopChild}})
		// Dana's own inbox, the lead's, and the child's at its first message (DESIGN-COMPUTE §20.5)
		expectUserBotNetwork(closing, network, []string{userBot3Ask}, map[sidecar.Id]string{core.Identity().SidecarId: "desktop"},
			"repo_create(agents) by desktop", "repo_create(agent) by desktop", "repo_create(vault) by desktop", "repo_create(agent) by desktop",
			"repo_create(agent) by desktop")
		closing.finish(ctx, t)
		run.Complete()
	})
}
