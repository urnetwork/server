//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-2's child that loops on messages: it writes to the lead that launched it, and each answers the other whenever its
// own work or its person has it run. The wake limit ends it, with nothing lost and nobody asked.
package sidecare2e

import (
	"context"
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

// The lead launches a child that asks it about a date. What the child writes starts no turn of the lead, and the lead's
// reply none of the child (owner decision 1477): the lead reads in the turn that the child's end brings it, the child once
// Dana has it go on. She does until the wake limit, where the child's next message waits in the lead's inbox, both are
// idle, and the lead's status says why.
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
			settings.Skill.MaxWakesPerSender = userBot3TalkWakes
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
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%userBot3TalkWakes), leadCard.Card.AgentRepo))
		child, err := harness.Launch(ctx, lead.Id(), &sidecar.HarnessLaunchSpec{
			Name: userBot2LoopChild, Model: computetest.ScriptedModelDefaultName, Instructions: userBot3Ask, Tools: tools,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer child.Close()

		// the child wrote first, so the limit holds its third message from the lead
		var waiting []*sidecar.AgentMessageRead
		awaitPassiveVaultT3(t, ctx, "the wake limit to hold the child's message", func(ctx context.Context) (bool, error) {
			if err := child.WaitForIdle(ctx); err != nil {
				return false, err
			}
			heard := len(pair.child.texts())
			// each turn of the child ends in one of the lead, its own work, which reads what the child wrote
			if err := lead.WaitForIdle(ctx); err != nil {
				return false, err
			}
			if texts := pair.child.texts(); child.Running() || len(texts) != heard {
				return false, fmt.Errorf("what the lead wrote started the child: %q", texts[heard:])
			}
			var err error
			if waiting, err = client.Untaken(ctx, &sidecar.AgentUntakenArgs{Agent: userBot2LoopLead}); err != nil {
				return false, err
			}
			if len(waiting) == 1 && pair.child.sentCount() == userBot3TalkWakes+1 && pair.lead.sentCount() == userBot3TalkWakes {
				return true, nil
			}
			return false, child.Prompt(ctx, userBot3AskNext, nil)
		})
		disturbed()
		if waiting[0].Message.Seq != 2*userBot3TalkWakes+1 || waiting[0].Trust.Class != sidecar.AgentMessageTrustMemberRun ||
			pair.lead.sentCount() != userBot3TalkWakes {
			t.Fatalf("the loop stopped at message %d of trust %s, the lead having sent %d", waiting[0].Message.Seq, waiting[0].Trust.Class, pair.lead.sentCount())
		}
		awaitPassiveVaultT3(t, ctx, "the wake limit in the lead's status", func(ctx context.Context) (bool, error) {
			read, err := client.Status(ctx, userBot2LoopLead)
			if err != nil {
				return false, err
			}
			return read != nil && read.Status != nil && read.Status.Activity == userBot3LimitedActivity, nil
		})
		if lead.Run().Tainted() || child.Run().Tainted() || len(harness.Agents()) != 2 {
			t.Fatal("the loop tainted a run or launched another agent")
		}
		const sent = "message of the loop"
		effects := closing.Effects()
		// as each side's model numbers what it sends
		for name, count := range map[string]int{userBot2LoopLead: userBot3TalkWakes, userBot2LoopChild: userBot3TalkWakes + 1} {
			for number := range count {
				effects.Did(sent, fmt.Sprintf("%s: What about the %dth?", name, number+1))
			}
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
