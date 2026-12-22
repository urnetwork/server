//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userScopeAsk    = "Read my newest letter."
	userScopeAnswer = "I read the letter."
)

// Dana's laptop, with Claude Code through the gateway to a model in a TEE, her
// phone, and a mailbox that holds a sign-in code from outside for each reader.
type userScopeDesk struct {
	world   *teeComputeWorld
	place   *userFlPlace
	laptop  *userFlLaptop
	harness *sidecar.Harness
	// by the reader's name
	letters map[string]*userFlMail
}

// Delivers a letter with each of codes and starts the laptop.
func openUserScopeDesk(ctx context.Context, t testing.TB, world *teeComputeWorld, closing *caseClose, executable string, codes map[string]string) *userScopeDesk {
	t.Helper()
	network := world.addNetwork(ctx, "dana", 2, world.configureDirectDevice)
	smoke := defaultWorldSmokeSettings()
	if err := worldAgeNetwork(ctx, network.NetworkId, smoke.Mail.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), string(userFl4Policy(t, smoke.Mail.AclGrants))); err != nil {
		t.Fatal(err)
	}
	mailbox := worldSmokeMailInbound(t, world.World, smoke, network)
	desk := &userScopeDesk{world: world, letters: map[string]*userFlMail{}}
	for name, code := range codes {
		message := deliverUserFlMail(t, ctx, world.World, mailbox, "Your sign-in code for "+name, "Your verification code is "+code+".")
		desk.letters[name] = newUserFlMail(t, message.Read.RepoId, message.Entry.Entry, mcp.McpTrustUntrusted)
	}
	desk.place = &userFlPlace{world: world, store: &userPlanHostedStore{world: world.World}, networkId: sidecar.Id(network.NetworkId),
		member: setUpUserFlMember(t, ctx, world, nil, userFlDevicesOf(t, network.Clients...)...), closing: closing}
	desk.place.fund(t, ctx)
	desk.laptop = newUserFlLaptop(t, ctx, executable, desk.place.member.devices[0], desk.place.member.infers[0].Router)
	for _, tier := range []string{"opus", "sonnet", "haiku"} {
		desk.laptop.cli.setModels(t, ctx, userFlTierArgs(userFlClaude, tier)...)
	}
	desk.laptop.install(t, ctx, userFlClaude, "--gateway")
	harness, err := desk.laptop.device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	desk.harness = harness
	return desk
}

// An agent of the stock Harness on one model, allowed to read mail alone.
type userScopeAgent struct {
	agent  sidecar.HarnessAgent
	model  string
	events *userToolEvents
	// Has the model read a letter and then answer.
	script      func(t testing.TB, callId string, arguments string)
	next, count int
}

func (self *userScopeDesk) newAgent(ctx context.Context, t testing.TB, name, model string, script func(t testing.TB, callId string, arguments string)) *userScopeAgent {
	t.Helper()
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: model, Tools: []string{sidecar.HarnessToolMailRead}})
	if err != nil {
		t.Fatalf("start an agent on %s: %v", model, err)
	}
	t.Cleanup(func() { agent.Close() })
	reader := &userScopeAgent{agent: agent, model: model, events: newUserToolEvents(), script: script}
	t.Cleanup(agent.Subscribe(func(event *sidecar.HarnessEvent) {
		if encoded, err := json.Marshal(event); err == nil {
			reader.events.OnEvent(string(encoded))
		}
	}))
	return reader
}

// Has the agent read mail, and answers the result its tool gave.
func (self *userScopeAgent) read(ctx context.Context, t testing.TB, mail *userFlMail) string {
	t.Helper()
	self.count++
	arguments, err := json.Marshal(mail.read.args)
	if err != nil {
		t.Fatal(err)
	}
	self.script(t, fmt.Sprintf("read-%d", self.count), string(arguments))
	if err := self.agent.Prompt(ctx, userScopeAsk, nil); err != nil {
		t.Fatalf("ask the agent on %s: %v", self.model, err)
	}
	ended := self.events.await(ctx, t, "the letter read on "+self.model, &self.next, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventToolExecutionEnd
	})
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("the agent on %s did not finish: %v", self.model, err)
	}
	return string(ended.Field("result"))
}

// The TEE model's two answers to one request to read a letter.
func (self *userScopeDesk) scriptTeeRead(t testing.TB, callId string, arguments string) {
	t.Helper()
	usage := &computetest.FakeInferenceUsage{InputTokens: userFlTeeInputTokens, OutputTokens: userFlTeeOutputTokens}
	if err := self.world.chutes.Script(
		&computetest.FakeTeeTurn{Usage: usage, ToolCalls: []*computetest.FakeTeeToolCall{{Id: callId, Name: sidecar.HarnessToolMailRead, Arguments: arguments}}},
		&computetest.FakeTeeTurn{Usage: usage, Text: userScopeAnswer},
	); err != nil {
		t.Fatal(err)
	}
}
