//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// A person's Bot for the PAY cases, on a scripted local model.

package sidecare2e

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// The person's Bot on one of their enrolled devices, answering on a scripted local model: the prompt, the tools, the
// record and the compute reads are the device's own.
type userPayBot struct {
	t     testing.TB
	model *computetest.ScriptedModel
	core  *sidecar.Sidecar
}

// Installs the local model's manifest. Call it before the World opens a device.
func newUserPayBotModel(t testing.TB) *computetest.ScriptedModel {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	return model
}

// The Bot of the network's owner on their own first device, whose runs their vault records.
func newUserPayBot(ctx context.Context, t testing.TB, network *WorldNetwork, model *computetest.ScriptedModel) *userPayBot {
	t.Helper()
	device := network.Owner()
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("create the vault the Bot records in: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, device, vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("the Bot's device never held its vault's key: %v", err)
	}
	return openUserPayBot(ctx, t, device, model)
}

// The Bot of a device whose member already holds a vault.
func openUserPayBot(ctx context.Context, t testing.TB, device *sidecart3.T3Device, model *computetest.ScriptedModel) *userPayBot {
	t.Helper()
	core := device.Sidecar()
	prepareUserBotFileRecord(ctx, t, core)
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	return &userPayBot{t: t, model: model, core: core}
}

// Starts an agent of the Bot's with tools.
func (self *userPayBot) agent(ctx context.Context, name string, tools ...string) sidecar.HarnessAgent {
	self.t.Helper()
	harness, err := self.core.Harness()
	if err != nil {
		self.t.Fatal(err)
	}
	for _, tool := range tools {
		if !slices.Contains(harness.Tools().Names(sidecar.HarnessProfileLocal), tool) {
			self.t.Fatalf("the person's Bot has no %s tool", tool)
		}
	}
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName, Tools: tools})
	if err != nil {
		self.t.Fatalf("start the Bot's agent %s: %v", name, err)
	}
	return agent
}

// Asks agent prompt, which the model answers by calling tool with arguments, then with answer. Returns the text the
// tool gave the model.
func (self *userPayBot) ask(ctx context.Context, agent sidecar.HarnessAgent, prompt, callId, tool, arguments, answer string) string {
	self.t.Helper()
	before := len(self.model.Calls())
	if err := self.model.Script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: callId, Name: tool, Arguments: arguments}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: callId}, Text: []string{answer}},
	); err != nil {
		self.t.Fatal(err)
	}
	events, unsubscribe := userPay4Events(ctx, agent)
	defer unsubscribe()
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		self.t.Fatalf("ask %s: %v", agent.Name(), err)
	}
	if said, stop, message := awaitUserPay4End(self.t, ctx, events); stop != sidecar.HarnessStopEnded || said != answer {
		self.t.Fatalf("the Bot ended with %s and %q: %s", stop, said, message)
	}
	userBot4Idle(ctx, self.t, agent)
	return self.toolResult(before, callId)
}

// The one result of callId the model was given after its first before calls, without the turn's meter, which the
// Harness adds as a part of its own.
func (self *userPayBot) toolResult(before int, callId string) string {
	self.t.Helper()
	for _, call := range self.model.Calls()[before:] {
		if call.Err != nil {
			self.t.Fatalf("the Bot's model call failed: %v", call.Err)
		}
		for _, message := range call.Request.Messages {
			if message.ToolCallId == callId && 0 < len(message.Parts) {
				return message.Parts[0].Text
			}
		}
	}
	self.t.Fatalf("the Bot never gave its model the result of %s", callId)
	return ""
}
