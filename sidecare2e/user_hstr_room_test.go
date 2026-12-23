//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Where HSTR-16 to HSTR-18 run: a laptop and an agents' enclave, each with a model in a weak harness, one in a strong one,
// a weak one whose signed settings turn the typed tools on, and a strong one with a small window.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The models by the harness they run in.
const (
	hstr16Weak   = "primitives"
	hstr16Strong = "typed-set"
	hstr16Typed  = "primitives-and-typed"
	hstr16Small  = "small-window"
	// a window whose quarter the profile's whole set passes and its small set fits
	hstr16SmallWindow = 48 * 1024
	// the enclave as the case's close names it
	hstr16Enclave = "enclave"
)

// The release's manifest of those models.
func hstr16Models() []*sidecar.InferManifestModel {
	typed := userParDeskModel(hstr16Typed, sidecar.HarnessStrengthWeak)

	typed.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: typed.MeasuredOn, TypedTools: sidecar.HarnessSwitchOn}
	small := userParDeskModel(hstr16Small, sidecar.HarnessStrengthStrong)
	small.ContextWindow = hstr16SmallWindow
	return []*sidecar.InferManifestModel{userParDeskModel(hstr16Weak, sidecar.HarnessStrengthWeak), userParDeskModel(hstr16Strong, sidecar.HarnessStrengthStrong), typed, small}
}

// The world of one of the cases, whose laptop can hold a person's own service.
func hstr16Settings(name, caseId string) *userToolWorldSettings {
	settings := userTool4Settings(name)
	settings.Case, settings.Close, settings.Models, settings.Timeout = caseId, caseId, hstr16Models(), 9*time.Minute
	return settings
}

// A device's Harness with the four models behind it.
type hstr16Room struct {
	*userToolDesk
	t       testing.TB
	closing *userToolClose
	profile sidecar.HarnessProfile
	agents  int
}

// Puts the four models behind desk, whose agents run in profile.
func openHstr16Room(t testing.TB, world *userToolWorld, desk *userToolDesk, profile sidecar.HarnessProfile) *hstr16Room {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: hstr16Models()})
	if err != nil {
		t.Fatal(err)
	}
	// a mentor reads its worker's own question between the markers, which taints nobody
	desk.model = &userToolModel{ScriptedModel: model, runs: desk.model.runs, own: []string{"worker"}}
	if err := desk.core.SetInferLocalEngine(desk.model); err != nil {
		t.Fatal(err)
	}
	return &hstr16Room{userToolDesk: desk, t: t, closing: world.closing, profile: profile}
}

// Dana's agents' enclave with the four models behind it. The case's close knows it from then on.
func openHstr16Enclave(ctx context.Context, t testing.TB, world *userToolWorld, services *userToolServices) *hstr16Room {
	t.Helper()
	desk := openUserTool4Enclave(ctx, t, world, services)
	hstr16Admitted(world, desk)
	return openHstr16Room(t, world, desk, sidecar.HarnessProfileEnclave)
}

// What the enclave's admission signed: Dana's laptop registers her before it, since no enclave makes the agents' list.
func hstr16Admitted(world *userToolWorld, enclave *userToolDesk) {
	world.closing.registered(userToolLaptop)
	world.closing.admitted(enclave.core, hstr16Enclave)
}

// One agent of the room, and the model it runs on.
type hstr16Agent struct {
	sidecar.HarnessAgent
	room  *hstr16Room
	model string
	// the calls its script has made, whose ids name them
	calls int
}

// Starts an agent on model. Without tools it has all its harness gives it.
func (self *hstr16Room) start(ctx context.Context, model string, tools ...string) *hstr16Agent {
	self.t.Helper()
	return self.startWith(ctx, model, &sidecar.HarnessAgentSpec{Tools: tools})
}

// Starts the agent spec describes on model. The room names it.
func (self *hstr16Room) startWith(ctx context.Context, model string, spec *sidecar.HarnessAgentSpec) *hstr16Agent {
	self.t.Helper()
	self.agents++
	// every agent of Dana's has a name of its own, wherever it runs
	place := map[sidecar.HarnessProfile]string{sidecar.HarnessProfileLocal: "laptop", sidecar.HarnessProfileEnclave: "build1"}[self.profile]
	spec.Name, spec.Model, spec.Profile = fmt.Sprintf("%s-%s-%d", place, model, self.agents), userParDeskModelName(model), self.profile
	agent := &hstr16Agent{HarnessAgent: self.startAgent(ctx, spec), room: self, model: spec.Model}
	self.closing.registered(map[sidecar.HarnessProfile]string{sidecar.HarnessProfileLocal: userToolLaptop, sidecar.HarnessProfileEnclave: hstr16Enclave}[self.profile])
	return agent
}

// Reads agent's calls from index from until its run settles with stop, which is another end than its last answer.
func (self *hstr16Room) settles(ctx context.Context, agent *hstr16Agent, from int, stop string) *userToolTurn {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userToolTurnTimeout)
	defer cancel()
	turn, id := &userToolTurn{calls: map[string]*userToolCall{}, next: from}, agent.Id().String()
	for {
		event := self.events.await(ctx, self.t, agent.Name()+" to settle", &turn.next, func(event *sidecar.HarnessEvent) bool { return event.Agent == id })
		switch event.Type {
		case sidecar.HarnessEventToolExecutionEnd:
			var callId string
			var shown struct {
				Content []*sidecar.HarnessPiBlock
			}
			call := &userToolCall{}
			if !event.Decode("toolCallId", &callId) || !event.Decode("isError", &call.failed) || !event.Decode("result", &shown) {
				self.t.Fatal("the app showed a tool result it could not read")
			}
			for _, block := range shown.Content {
				if block != nil && block.Type() == sidecar.HarnessPiBlockText {
					call.text += block.Text()
				}
			}
			turn.calls[callId] = call
			turn.order = append(turn.order, callId)
		case sidecar.HarnessEventCallParked:
			turn.parked = append(turn.parked, self.parkedCall(event))
		case sidecar.HarnessEventAgentSettled:
			event.Decode("stopReason", &turn.stop)
			event.Decode("errorMessage", &turn.detail)
			if turn.stop != stop {
				self.t.Fatalf("%s settled with %q (%s) after %v, want %q", agent.Name(), turn.stop, turn.detail, turn.order, stop)
			}
			if err := agent.WaitForIdle(ctx); err != nil {
				self.t.Fatal(err)
			}
			return turn
		}
	}
}

// The typed tool whose card the app shows for the call id of ur, read from event from on. A typed call shows its own.
func (self *hstr16Room) card(from int, id string) string {
	self.t.Helper()
	for next := from; next < self.events.count(); {
		event := self.events.await(self.t.Context(), self.t, "an event the app has", &next, nil)
		var callId, tool, stands string
		if event.Type != sidecar.HarnessEventToolExecutionEnd || !event.Decode("toolCallId", &callId) || callId != id || !event.Decode("toolName", &tool) {
			continue
		}
		if event.Decode("commandTool", &stands); stands != "" {
			return stands
		}
		return tool
	}
	return ""
}

// One response of a script: its calls, or its words.
type hstr16Turn struct {
	calls []*hstr16Call
	text  string
}

// One tool call as its model writes it. The run gives it its id.
type hstr16Call struct {
	name string
	args map[string]any
	id   string
}

// A call of a typed tool.
func hstr16Tool(name string, args map[string]any) *hstr16Call {
	return &hstr16Call{name: name, args: args}
}

// A command, with the text it reads on stdin where it takes any.
func hstr16Ur(command string, stdin ...string) *hstr16Call {
	args := map[string]any{"command": command}
	if len(stdin) != 0 {
		args["stdin"] = stdin[0]
	}
	return &hstr16Call{name: "ur", args: args}
}

// Loads typed tools by name.
func hstr16Load(names ...string) *hstr16Call {
	return &hstr16Call{name: "tools_load", args: map[string]any{"names": names}}
}

// Scripts turns, the first answering text, and each next one the calls of the one before it.
func (self *hstr16Agent) script(text string, turns ...*hstr16Turn) {
	t := self.room.t
	t.Helper()
	match := &computetest.ScriptedMatch{Model: self.model, AfterUserText: text}
	for _, turn := range turns {
		scripted := &computetest.ScriptedTurn{Match: match, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}
		if turn.text != "" {
			scripted.Text = []string{turn.text}
		}
		for _, call := range turn.calls {
			self.calls++
			call.id = fmt.Sprintf("%s-%d", self.Name(), self.calls)
			scripted.ToolCalls = append(scripted.ToolCalls, userToolScriptedCall(t, call.id, call.name, call.args))
		}
		self.room.script(scripted)
		if len(turn.calls) != 0 {
			match = &computetest.ScriptedMatch{Model: self.model, AfterToolCallId: turn.calls[len(turn.calls)-1].id}
		}
	}
}

// Runs one prompt whose model plays turns.
func (self *hstr16Agent) runs(ctx context.Context, text string, turns ...*hstr16Turn) *userToolTurn {
	self.room.t.Helper()
	self.script(text, turns...)
	return self.room.prompt(ctx, self, text)
}

// The last request the agent's model answered.
func (self *hstr16Agent) lastRequest() *sidecar.InferRequest {
	self.room.t.Helper()
	calls := self.room.model.Calls()
	for index := len(calls) - 1; 0 <= index; index-- {
		if calls[index].Name == self.model {
			return calls[index].Request
		}
	}
	self.room.t.Fatalf("%s's model was asked nothing", self.Name())
	return nil
}

// A model's declaration of one tool, by the tool's name.
func hstr16Declared(request *sidecar.InferRequest) map[string]*sidecar.InferTool {
	declared := map[string]*sidecar.InferTool{}
	for _, tool := range request.Tools {
		declared[tool.Name] = tool
	}
	return declared
}

// Whether two declarations say the same of a tool.
func hstr16Same(t testing.TB, one, other *sidecar.InferTool) bool {
	t.Helper()
	if one == nil || other == nil {
		return one == other
	}
	first, err := json.Marshal(one)
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	return string(first) == string(second)
}

// The tools a signed session says its run had: those it began with, and what each later load added.
type hstr16Kept struct {
	first  []string
	loaded [][]string
}

// Reads on the phone what the record keeps of a run's tools, once the run's last answer is there.
func readHstr16Kept(ctx context.Context, t testing.TB, world *userToolWorld, room *hstr16Room, agent *hstr16Agent, answer string) *hstr16Kept {
	t.Helper()
	if err := room.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	reader, runId := world.phoneRecord.SessionReader(), agent.Run().Id()
	var entries []*userBot7Entry
	awaitPassiveVaultT3(t, ctx, "the phone to read "+agent.Name()+"'s tools", func(step context.Context) (bool, error) {
		read, err := readUserBot7Session(step, reader, world.vaultId, runId)
		entries = read
		return slices.ContainsFunc(read, func(each *userBot7Entry) bool {
			message := each.entry.Message()
			return message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(message.Text(), answer)
		}), err
	})
	kept := &hstr16Kept{}
	loading := false
	for _, each := range entries {
		var custom string
		json.Unmarshal(each.entry.Field("customType"), &custom)
		if custom == "ur-harness-tools-load" {
			loading = true
			kept.loaded = append(kept.loaded, nil)
			continue
		}
		message := each.entry.Message()
		if message == nil || message.Role() != sidecar.HarnessPiRoleSystem || message.Field("toolsAdded") == nil {
			continue
		}
		var tools []*sidecar.HarnessPiTool
		if err := json.Unmarshal(message.Field("toolsAdded"), &tools); err != nil {
			t.Fatal(errors.Join(errors.New("a signed system message holds no list of tools"), err))
		}
		for _, tool := range tools {
			if loading {
				last := len(kept.loaded) - 1
				kept.loaded[last] = append(kept.loaded[last], tool.Name)
			} else {
				kept.first = append(kept.first, tool.Name)
			}
		}
	}
	slices.Sort(kept.first)
	for _, names := range kept.loaded {
		slices.Sort(names)
	}
	return kept
}

// Every name of lists once, sorted.
func hstr16Union(lists ...[]string) []string {
	names := slices.Concat(lists...)
	slices.Sort(names)
	return slices.Compact(names)
}

// The names of list that drop does not hold.
func hstr16Without(list, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(name string) bool { return slices.Contains(drop, name) })
}
