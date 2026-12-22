//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// All fifty pending children use normal Harness registration, work slots and
// local inference. The engine holds the first wave until the last launch has
// returned, then records its peak concurrency and every child's dispatch.
func TestE2eUserBot2HostedFanout(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		const count = 50
		const instructions = "Check your assigned studio."
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-bot-fanout", 1, nil)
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
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			t.Fatal(err)
		}
		journal, err := running.SessionJournal()
		if err != nil {
			t.Fatal(err)
		}
		runs, err := running.Runs()
		if err != nil {
			t.Fatal(err)
		}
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
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		engine := &botHiringFanoutEngine{
			ScriptedModel: model, release: release, entered: make(chan sidecar.Id, count),
		}
		router, err := sidecar.NewInferRouterForTest(&sidecar.InferRouterForTestArgs{Manifest: model.Manifest(), Engine: engine})
		if err != nil {
			t.Fatal(err)
		}
		sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
			Journal: journal, Runs: runs, Version: sidecar.Version, Catalog: router.Catalog,
		})
		harnessSettings := sidecar.DefaultHarnessSettings()
		harnessSettings.RetryCount = 0
		harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
			Settings: harnessSettings, Router: router, Journal: sources.Journal, Runs: runs, WorkspaceParent: t.TempDir(),
			Tools: map[string]*sidecar.HarnessToolSpec{},
			Skill: botHiringSkill{AgentsHarnessSkill: sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{
				Client: running.AgentsClient, Harness: "bot-two-fanout",
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer harness.Close()
		sources.Bind(harness)
		lead, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: botHiringLead, Model: computetest.ScriptedModelDefaultName})
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan string, 1)
		unsubscribe := harness.Subscribe(botHiringEndings(ended))
		defer unsubscribe()
		children := make([]sidecar.HarnessAgent, 0, count)
		for index := range count {
			child, err := harness.Launch(ctx, lead.Id(), &sidecar.HarnessLaunchSpec{
				Name: fmt.Sprintf("studio-%02d", index+1), Model: computetest.ScriptedModelDefaultName, Instructions: instructions,
			})
			if err != nil {
				t.Fatalf("launch child %d of %d: %v", index+1, count, err)
			}
			children = append(children, child)
		}
		limit := harnessSettings.AgentConcurrentCount
		initialIds := map[sidecar.Id]bool{}
		for range limit {
			select {
			case id := <-engine.entered:
				initialIds[id] = true
			case shown := <-ended:
				t.Fatalf("a child ended before its first model call: %s", shown)
			case <-ctx.Done():
				t.Fatalf("wait for the first %d work slots: %v", limit, ctx.Err())
			}
		}
		if len(initialIds) != limit || engine.active.Load() != int64(limit) || len(harness.Agents()) != count+1 {
			t.Fatalf("harness held %d agents, %d active streams and %d distinct initial children", len(harness.Agents()), engine.active.Load(), len(initialIds))
		}
		unblock()
		for _, child := range children {
			if err := child.WaitForIdle(ctx); err != nil {
				t.Fatalf("wait for the queued child %s: %v", child.Name(), err)
			}
		}
		calls := model.Calls()
		if len(calls) != count || model.Remaining() != 0 || engine.peak.Load() != int64(limit) {
			t.Fatalf("completed %d calls at peak %d, want %d at peak %d", len(calls), engine.peak.Load(), count, limit)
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

type botHiringFanoutEngine struct {
	*computetest.ScriptedModel
	release <-chan struct{}
	entered chan sidecar.Id
	active  atomic.Int64
	peak    atomic.Int64
}

func (self *botHiringFanoutEngine) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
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
