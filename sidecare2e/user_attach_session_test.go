//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What ATTACH-5 and ATTACH-6 share: a session's calls of ur's run tools as its model reads them, and an agent of
// sidecar's own Harness on a person's device.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The five run tools, which both of the Harness's profiles and MCP carry (DESIGN-COMPUTE section 15.2).
var attachRunTools = []string{"harness_models", "harness_run", "harness_run_steer", "harness_run_stop", "harness_run_wait"}

// What an MCP tool's result holds beside its text.
type attachToolResult struct {
	IsError    bool              `json:"isError"`
	Structured *harnessRunAnswer `json:"structuredContent"`
	Content    []struct {
		Text string `json:"text"`
	} `json:"content"`
}

// Reads the raw result of a run tool, or says why the call gave none.
func readAttachResult(raw json.RawMessage, refusal string) (*harnessRunAnswer, string) {
	if refusal != "" {
		return nil, refusal
	}
	result := &attachToolResult{}
	if err := json.Unmarshal(raw, result); err != nil {
		return nil, fmt.Sprintf("the result does not read: %v", err)
	}
	if result.IsError || result.Structured == nil {
		texts := []string{}
		for _, content := range result.Content {
			texts = append(texts, content.Text)
		}
		return nil, "the tool failed: " + strings.Join(texts, "\n")
	}
	return result.Structured, ""
}

// The session's model calls one of the run tools and reads its answer.
func (self *userFlSession) runTool(t testing.TB, tool string, args map[string]any) *harnessRunAnswer {
	t.Helper()
	reply := self.tool(t, tool, args)
	answer, refusal := readAttachResult(reply.Result, reply.Refusal)
	if refusal != "" {
		t.Fatalf("%s %v in %s: %s", tool, args, self.sessionId, refusal)
	}
	return answer.runDigits(t)
}

// The session's model calls a tool that must refuse it, saying each of says.
func (self *userFlSession) refusedTool(t testing.TB, tool string, args map[string]any, says ...string) {
	t.Helper()
	reply := self.tool(t, tool, args)
	requireAttachRefusal(t, tool, reply.Result, reply.Refusal, says...)
}

// Fails unless the call was refused in words that hold each of says.
func requireAttachRefusal(t testing.TB, what string, raw json.RawMessage, refusal string, says ...string) {
	t.Helper()
	answer, refusal := readAttachResult(raw, refusal)
	if refusal == "" {
		t.Fatalf("%s was not refused: %+v", what, answer)
	}
	for _, text := range says {
		if !strings.Contains(refusal, text) {
			t.Fatalf("%s was refused with %q, want it to name %q", what, refusal, text)
		}
	}
}

// The local model the agents here run on, in the release's manifest, with room for the run tools beside the rest: a model
// of a small window does without some (DESIGN-COMPUTE section 7.4).
func openAttachModel(t *testing.T) *computetest.ScriptedModel {
	t.Helper()
	entry := computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)
	entry.ContextWindow = 256 * 1024
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{entry}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	return model
}

// An agent of sidecar's own Harness on one device, on a scripted local model.
type attachAgent struct {
	agent sidecar.HarnessAgent
	model *computetest.ScriptedModel
}

// Starts the agent on a person's own device, with these tools and the work plan every agent writes first.
func openAttachAgent(ctx context.Context, t testing.TB, core *sidecar.Sidecar, model *computetest.ScriptedModel, name string, tools ...string) *attachAgent {
	t.Helper()
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	return startAttachAgent(ctx, t, core, model, sidecar.HarnessProfileLocal, name, tools...)
}

// Starts the agent under one of the Harness's two profiles, which has its host already.
func startAttachAgent(ctx context.Context, t testing.TB, core *sidecar.Sidecar, model *computetest.ScriptedModel, profile sidecar.HarnessProfile,
	name string, tools ...string) *attachAgent {
	t.Helper()
	if err := core.SetInferLocalEngine(model); err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	asked := time.Now()
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: computetest.ScriptedModelDefaultName, Profile: profile,
		Tools: append([]string{sidecar.AgentToolWorkPlan}, tools...)})
	if err != nil {
		// a refused start names no cause, so say what the device still reads its person's vault by
		record, recordErr := core.Record()
		if recordErr != nil {
			t.Fatalf("start %s: %v; no record: %v", name, err, recordErr)
		}
		vaultId, vaultErr := record.SessionReader().VaultId()
		t.Fatalf("start %s after %s: %v; the step %v, the vault %s, %v, at config version %d", name, time.Since(asked), err, ctx.Err(), vaultId, vaultErr,
			core.ConfigFollower().Client().Pin().GetVersion())
	}
	return &attachAgent{agent: agent, model: model}
}

// The agent takes prompt, makes calls one after another and says it is done. Answers what each call gave it, by its id.
func (self *attachAgent) work(ctx context.Context, t testing.TB, prompt string, calls ...*computetest.ScriptedToolCall) map[string]string {
	t.Helper()
	turns := []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{UserText: prompt}, ToolCalls: calls[:1]}}
	for index, call := range calls[1:] {
		turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: calls[index].Id}, ToolCalls: []*computetest.ScriptedToolCall{call}})
	}
	turns = append(turns, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: calls[len(calls)-1].Id}, Text: []string{"That is where it stands."}})
	if err := self.model.Script(userToolPlanned(t, turns...)...); err != nil {
		t.Fatal(err)
	}
	if err := self.agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if remaining := self.model.Remaining(); remaining != 0 {
		t.Fatalf("%s ended with %d turns left; its tools answered %q", self.agent.Name(), remaining, harnessRunToolAnswers(self.model))
	}
	answers := map[string]string{}
	taken := self.model.Calls()
	for _, message := range taken[len(taken)-1].Request.Messages {
		if message.ToolCallId != "" {
			answers[message.ToolCallId] = message.Text()
		}
	}
	for _, call := range calls {
		if _, answered := answers[call.Id]; !answered {
			t.Fatalf("%s never read an answer of %s", self.agent.Name(), call.Id)
		}
	}
	return answers
}

// One call of a tool as the scripted model writes it.
func attachCall(t testing.TB, id, tool string, args any) *computetest.ScriptedToolCall {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: tool, Arguments: string(encoded)}
}

// Fails unless every run tool is among the names a surface lists.
func requireAttachRunTools(t testing.TB, surface string, names []string) {
	t.Helper()
	for _, tool := range attachRunTools {
		if !slices.Contains(names, tool) {
			t.Fatalf("%s has no %s among %v", surface, tool, names)
		}
	}
}

// The five run tools in both profiles of a device's Harness and over its MCP server.
func requireAttachSurfaces(ctx context.Context, t testing.TB, device *userFlDevice) {
	t.Helper()
	harness, err := device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []sidecar.HarnessProfile{sidecar.HarnessProfileLocal, sidecar.HarnessProfileEnclave} {
		requireAttachRunTools(t, fmt.Sprintf("the Harness's %s profile", profile), harness.Tools().Names(profile))
	}
	session, closeSession, err := openAgentsMcp(ctx, device.t3, "attach-lister")
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	requireAttachRunTools(t, "MCP", names)
}

// Fails unless the review shows the whole task and each field of where it goes, as its label and value.
func requireAttachReview(t testing.TB, text, task string, fields map[string]string) {
	t.Helper()
	if !strings.Contains(text, task) {
		t.Fatalf("the review does not show the whole task %q:\n%s", task, text)
	}
	for label, value := range fields {
		if !strings.Contains(text, label+" = "+value) {
			t.Fatalf("the review does not show %s = %s:\n%s", label, value, text)
		}
	}
}

// How many messages the thread of a run holds on this device.
func attachRunMessages(t testing.TB, ctx context.Context, device *userFlDevice, run string) int {
	t.Helper()
	for _, thread := range userFlThreads(t, ctx, device) {
		if thread.Thread.String() == run {
			return len(thread.Messages)
		}
	}
	t.Fatalf("%s reads no thread of run %s", device.Name, run)
	return 0
}

// Waits for the phone's card of a run it did not list before.
func awaitAttachRun(t testing.TB, ctx context.Context, phone *userFlPhone, known ...string) string {
	t.Helper()
	run := ""
	awaitUserHelp(t, ctx, "the phone lists the new run", func() bool {
		for _, card := range phone.cards(t) {
			if !slices.Contains(known, card.Id) {
				run = card.Id
			}
		}
		return run != ""
	})
	return run
}
