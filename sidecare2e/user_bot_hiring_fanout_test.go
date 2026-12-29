//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's lead hires fifty readers at once. Every launch returns while the engine still holds the first of them: the
// others wait for the host's room, never more at once than the backstop (DESIGN-COMPUTE §§6.5, 35.15). Each then
// gets its one call under its own run, and the lead hears each answer once. Readers share the lead's workspace, since
// children with a copy of their own are kept below three quarters of the host's cores.
func TestE2eUserBot2HostedFanout(t *testing.T) {
	run := newUserVariantRun(t, "BOT-2", "default")
	closing := newCaseClose(t, "BOT-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const count = 50
		const instructions = "Check your assigned studio."
		var turns []*computetest.ScriptedTurn
		for range count {
			turns = append(turns, &computetest.ScriptedTurn{
				Match: &computetest.ScriptedMatch{UserText: instructions},
				Text:  []string{"The assigned studio is ready."},
			})
		}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		settings := DefaultWorldSettings()
		settings.Blocks, settings.CaseClose = []string{WorldBlockEvs, WorldBlockGkm}, closing
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		limit := 0
		network, err := world.AddNetwork(ctx, "dana-bot-fanout", 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Harness.RetryCount = 1
			// a run on a desktop has 200 at work (DESIGN-COMPUTE §53.7, Q-MANY-8), more than there are children here, so
			// Dana's takes the 32 of every other device, and those past them wait their turn
			limit = settings.Harness.AgentConcurrentCount
			settings.Harness.AgentDesktopConcurrentCount = limit
		})
		if err != nil {
			t.Fatal(err)
		}
		device := network.Owner()
		running := device.Sidecar()
		agents := userBotAgentsClient(t, device)
		person, err := agents.RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId, person.AgentsRepoId)
		prepareUserBotFileRecord(ctx, t, running)
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		engine := &botHiringFanoutEngine{
			ScriptedModel: model, release: release, entered: make(chan sidecar.Id, count), lead: newUserBot3Talker(t, ""),
		}
		if err := running.SetInferLocalEngine(engine); err != nil {
			t.Fatal(err)
		}
		harness, err := running.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		turnOffUserBotReview(ctx, t, running)
		lead, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: botHiringLead, Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		engine.leadId = lead.Id()
		ended := make(chan string, 1)
		unsubscribe := harness.Subscribe(botHiringEndings(ended))
		defer unsubscribe()
		// a chaos run loses evs's answer to one push of what the children's runs write to the vault as they start
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%2), vaultId))
		children := make([]sidecar.HarnessAgent, 0, count)
		for index := range count {
			child, err := harness.Launch(ctx, lead.Id(), &sidecar.HarnessLaunchSpec{
				Name: fmt.Sprintf("studio-%02d", index+1), Model: computetest.ScriptedModelDefaultName, Instructions: instructions,
				Tools: []string{"read"},
			})
			if err != nil {
				t.Fatalf("launch child %d of %d: %v", index+1, count, err)
			}
			children = append(children, child)
		}
		select {
		case <-engine.entered:
		case shown := <-ended:
			t.Fatalf("a child ended before its first model call: %s", shown)
		case <-ctx.Done():
			t.Fatalf("wait for the first child's model call: %v", ctx.Err())
		}
		if active := engine.active.Load(); active < 1 || int64(limit) < active || len(harness.Agents()) != count+1 {
			t.Fatalf("harness held %d agents and %d active streams past the backstop of %d", len(harness.Agents()), active, limit)
		}
		unblock()
		for _, child := range children {
			if err := child.WaitForIdle(ctx); err != nil {
				t.Fatalf("wait for the queued child %s: %v", child.Name(), err)
			}
		}
		disturbed()
		calls := model.Calls()
		if len(calls) != count || model.Remaining() != 0 || int64(limit) < engine.peak.Load() {
			t.Fatalf("completed %d calls at peak %d, want %d at no more than %d", len(calls), engine.peak.Load(), count, limit)
		}
		agentIdRunIds := map[sidecar.Id]sidecar.Id{}
		for _, call := range calls {
			if call.Err != nil || call.Request == nil || call.Request.AgentId == nil || call.Request.RunId == nil {
				t.Fatalf("a child dispatch failed or lost its identity: %+v", call)
			}
			agentIdRunIds[*call.Request.AgentId] = *call.Request.RunId
		}
		for _, child := range children {
			if agentIdRunIds[child.Id()] != child.Run().Id() {
				t.Fatalf("the queued child %s did not get exactly one call under its run", child.Name())
			}
		}
		// each answer reaches the lead once, though it waited for none of them
		var heard map[string]int
		awaitPassiveVaultT3(t, ctx, "the lead to hear every child's answer", func(context.Context) (bool, error) {
			heard = map[string]int{}
			for _, text := range engine.lead.texts() {
				for _, child := range children {
					if strings.Contains(text, "Child answer") && strings.Contains(text, fmt.Sprintf("%q", child.Name())) {
						heard[child.Name()] += 1
					}
				}
			}
			return len(heard) == count && !lead.Running(), nil
		})
		for name, times := range heard {
			if times != 1 {
				t.Fatalf("the lead heard %s's answer %d times", name, times)
			}
		}
		const hired = "call of a hired reader"
		effects := closing.Effects()
		for _, child := range children {
			effects.Did(hired, child.Name())
		}
		effects.Read(hired, func(context.Context) ([]string, error) {
			names := []string{}
			for _, call := range model.Calls() {
				if index := slices.IndexFunc(children, func(child sidecar.HarnessAgent) bool { return child.Id() == *call.Request.AgentId }); 0 <= index {
					names = append(names, children[index].Name())
				}
			}
			return names, nil
		})
		showUserBotAgents(closing, "desktop", "what the lead heard", engine.lead.texts(), children[0].Name(), children[count-1].Name(), "The assigned studio is ready.")
		plantUserBotWords(closing, map[string][]string{"an answer": {"The assigned studio is ready."}, "an agent's name": {children[count-1].Name()}})
		// Dana's own inbox and the lead's: a child that sends nothing gets none (DESIGN-COMPUTE §20.5)
		expectUserBotNetwork(closing, network, []string{"The assigned studio is ready."}, map[sidecar.Id]string{running.Identity().SidecarId: "desktop"},
			"repo_create(agents) by desktop", "repo_create(agent) by desktop", "repo_create(vault) by desktop", "repo_create(agent) by desktop")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Sends ended the first settled run's last events, as the app shows them.
func botHiringEndings(ended chan<- string) func(event *sidecar.HarnessEvent) {
	var stateLock sync.Mutex
	agentShown := map[string][]string{}
	return func(event *sidecar.HarnessEvent) {
		text, err := event.Json()
		if err != nil {
			text = []byte(err.Error())
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		shown := agentShown[event.Agent]
		shown = append(shown[max(0, len(shown)-userBotFileShownEvents+1):], string(text))
		agentShown[event.Agent] = shown
		if event.Type == sidecar.HarnessEventAgentSettled {
			select {
			case ended <- strings.Join(shown, "\n"):
			default:
			}
		}
	}
}

// The children's calls are held and counted; the lead's, which their answers wake, are not.
type botHiringFanoutEngine struct {
	*computetest.ScriptedModel
	leadId  sidecar.Id
	lead    *userBot3Talker
	release <-chan struct{}
	entered chan sidecar.Id
	active  atomic.Int64
	peak    atomic.Int64
}

// Answers the lead's call at once, and holds a child's until all are released.
func (self *botHiringFanoutEngine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	if *call.Request.AgentId == self.leadId {
		return self.lead.Generate(ctx, call, emit)
	}
	active := self.active.Add(1)
	defer self.active.Add(-1)
	for before := self.peak.Load(); before < active; before = self.peak.Load() {
		if self.peak.CompareAndSwap(before, active) {
			break
		}
	}
	select {
	case self.entered <- *call.Request.AgentId:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-self.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return self.ScriptedModel.Generate(ctx, call, emit)
}
