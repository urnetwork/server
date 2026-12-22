//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-25: Claude Code lists its MCP tools as deferred and loads two of them mid-session. A Messages provider gets the
// deferral as Claude Code wrote it, so the load moves no byte of what it has cached. A model in a TEE takes plain tools
// and caches by itself, and it gets the whole list from the first call.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

const (
	cache25DeferredCount = 40
	cache25TurnCount     = 6
	// The request that first holds the two loaded tools.
	cache25LoadedTurn   = 4
	cache25CallIdPrefix = "toolu_deferral_"
)

// The deferred tools the session loads, by number.
var cache25Loaded = []int{7, 23}

// The name of a deferred MCP tool, as Claude Code names a server's.
func cache25ToolName(number int) string {
	return fmt.Sprintf("mcp__rehearsal__step_%02d", number)
}

// The tool each turn's answer calls, and its input; none after the last.
func cache25Step(turn int) (string, map[string]any) {
	switch turn {
	case 1, 2:
		return "FixtureRead", map[string]any{"name": fmt.Sprintf("note-%d", turn)}
	case 3:
		return "ToolSearch", map[string]any{"query": "select:" + cache25ToolName(cache25Loaded[0]) + "," + cache25ToolName(cache25Loaded[1])}
	case 4, 5:
		return cache25ToolName(cache25Loaded[turn-4]), map[string]any{"day": "Monday"}
	}
	return "", nil
}

// Claude Code's session of six calls on model, grown from the pinned release's recorded request: its own two tools and
// its tool search, then forty MCP tools, each deferred. The search's result names the two it loads.
func cache25Session(t testing.TB, recorded *conformance.TranscriptSession, sessionId, model, canary string) *conformance.TranscriptSession {
	t.Helper()
	session := &conformance.TranscriptSession{File: recorded.File, Id: sessionId, Title: recorded.Title}
	marker := map[string]any{"type": "ephemeral"}
	for turn := 1; turn <= cache25TurnCount; turn++ {
		body := map[string]any{}
		if err := json.Unmarshal(recorded.Requests[0].Body, &body); err != nil {
			t.Fatal(err)
		}
		body["model"] = model
		system := body["system"].([]any)
		system[1].(map[string]any)["text"] = cache11SystemText
		read := body["tools"].([]any)[0].(map[string]any)
		if system[1].(map[string]any)["cache_control"] == nil || read["cache_control"] == nil {
			t.Fatal("the recorded request marks neither its system text nor its tool")
		}
		delete(read, "defer_loading")
		tools := []any{map[string]any{"name": "ToolSearch", "description": "Load deferred tools.",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}}, read}
		for number := range cache25DeferredCount {
			tools = append(tools, map[string]any{"name": cache25ToolName(number), "description": fmt.Sprintf("Step %d of the rehearsal's checklist.", number),
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{"day": map[string]any{"type": "string"}}}, "defer_loading": true})
		}
		body["tools"] = tools
		messages := body["messages"].([]any)
		if 1 < turn {
			latest := messages[len(messages)-1].(map[string]any)["content"].([]any)
			delete(latest[len(latest)-1].(map[string]any), "cache_control")
		}
		for step := 1; step < turn; step++ {
			id := fmt.Sprintf("%s%d", cache25CallIdPrefix, step)
			name, input := cache25Step(step)
			content := []any{map[string]any{"type": "text", "text": fmt.Sprintf("Step %d: %s.", step, canary)}}
			if name == "ToolSearch" {
				content = []any{}
				for _, number := range cache25Loaded {
					content = append(content, map[string]any{"type": "tool_reference", "tool_name": cache25ToolName(number)})
				}
			}
			result := map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}
			if step == turn-1 {
				result["cache_control"] = marker
			}
			messages = append(messages,
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "text", "text": fmt.Sprintf("Taking step %d.", step)},
					map[string]any{"type": "tool_use", "id": id, "name": name, "input": input},
				}},
				map[string]any{"role": "user", "content": []any{result}})
		}
		body["messages"] = messages
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		expect := &conformance.TranscriptExpect{Status: http.StatusOK, Output: []string{"text"}, StopReason: "end_turn"}
		if name, input := cache25Step(turn); name != "" {
			arguments, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			expect.Output, expect.StopReason = []string{"text", "tool_use"}, "tool_use"
			expect.FunctionCalls = []*conformance.TranscriptToolCall{{Id: fmt.Sprintf("%s%d", cache25CallIdPrefix, turn), Name: name, Arguments: string(arguments)}}
		}
		session.Requests = append(session.Requests, &conformance.TranscriptRequest{Name: fmt.Sprintf("call-%d", turn), Body: encoded, Expect: expect})
	}
	return session
}

// The turn a request asks for, by the steps it has taken: each step's id is in it twice, on the call and on the result.
func cache25Turn(body []byte) int {
	return bytes.Count(body, []byte(`"`+cache25CallIdPrefix))/2 + 1
}

// The text and the tool call of one turn's answer.
func cache25Reply(t testing.TB, turn int) (string, string, string, string) {
	name, input := cache25Step(turn)
	if name == "" {
		return "The checklist holds for Monday.", "", "", ""
	}
	arguments, err := json.Marshal(input)
	if err != nil {
		t.Error(err)
	}
	return fmt.Sprintf("Taking step %d.", turn), fmt.Sprintf("%s%d", cache25CallIdPrefix, turn), name, string(arguments)
}

// The head as the session wrote it: its system text behind Claude Code's attribution, which the gateway takes, and the
// number of tokens the fake counts in it.
func cache25Head(t testing.TB, body json.RawMessage) (*cache11MessagesBody, string) {
	t.Helper()
	written := &cache11MessagesBody{}
	if err := json.Unmarshal(body, written); err != nil {
		t.Fatal(err)
	}
	texts := []string{}
	for _, block := range cache11Contents(t, written.System) {
		if !strings.HasPrefix(block.Text, cache11Attribution) {
			texts = append(texts, block.Text)
		}
	}
	return written, strings.Join(texts, "\n")
}

// The Messages provider received each deferral on the tool Claude Code put it on, one head on all six calls, and the
// load as Claude Code's own result, so the call that carries it reads the head and all before it from the cache.
func checkCache25Messages(t testing.TB, session *conformance.TranscriptSession, calls []*computetest.FakeInferenceCall) {
	t.Helper()
	var tools, system []byte
	for i, call := range calls {
		name := session.Requests[i].Name
		written, text := cache25Head(t, session.Requests[i].Body)
		received := &cache11MessagesBody{}
		if err := json.Unmarshal(call.Body, received); err != nil {
			t.Fatal(err)
		}
		if want, got := cache25Canonical(t, written.Tools, "cache_control", "strict"), cache25Canonical(t, received.Tools, "cache_control", "strict"); !slices.Equal(want, got) {
			t.Fatalf("%s's tools changed on the way:\nsent     %.1200q\nreceived %.1200q", name, want, got)
		}
		if deferred := bytes.Count(received.Tools, []byte(`"defer_loading":true`)); deferred != cache25DeferredCount {
			t.Fatalf("%s defers %d tools, wanted %d", name, deferred, cache25DeferredCount)
		}
		head := cache11Contents(t, received.System)
		if len(head) != 1 {
			t.Fatalf("%s's system text is %d blocks, Claude Code's one", name, len(head))
		}
		if salt, rest := sidecar.InferCacheSaltCut(head[0].Text); salt == "" || rest != text {
			t.Fatalf("%s's head is not Claude Code's behind the run's salt: %.200q", name, head[0].Text)
		}
		if want, got := cache25Blocks(t, written), cache25Blocks(t, received); !slices.Equal(want, got) {
			t.Fatalf("%s's conversation changed on the way:\nsent     %.1200q\nreceived %.1200q", name, want, got)
		}
		loads := bytes.Count(call.Body, []byte(`"type":"tool_reference"`))
		if want := map[bool]int{true: len(cache25Loaded)}[cache25LoadedTurn <= i+1]; loads != want {
			t.Fatalf("%s loads %d tools, wanted %d", name, loads, want)
		}
		if i == 0 {
			tools, system = received.Tools, received.System
			if call.Usage.CachedInputTokens != 0 {
				t.Fatalf("%s read %d tokens nobody had written", name, call.Usage.CachedInputTokens)
			}
			continue
		}
		if !bytes.Equal(received.Tools, tools) || !bytes.Equal(received.System, system) {
			t.Fatalf("%s's head is not the first call's bytes", name)
		}
		if call.Usage.CachedInputTokens < uint64(len(tools)+len(text))/4 || call.Usage.CachedInputTokens < calls[i-1].Usage.InputTokens*9/10 {
			t.Fatalf("%s read %d tokens, the call before it sent %d", name, call.Usage.CachedInputTokens, calls[i-1].Usage.InputTokens)
		}
	}
}

// The model in the TEE received the whole list as its form's plain tools and a head of Claude Code's text alone.
func checkCache25Tee(t testing.TB, session *conformance.TranscriptSession, calls []*computetest.FakeInferenceCall) {
	t.Helper()
	var tools, system []byte
	for i, call := range calls {
		name := session.Requests[i].Name
		written, text := cache25Head(t, session.Requests[i].Body)
		listed := []cache11Tool{}
		if err := json.Unmarshal(written.Tools, &listed); err != nil {
			t.Fatal(err)
		}
		var received struct {
			Tools    json.RawMessage   `json:"tools"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(call.Body, &received); err != nil || len(received.Messages) == 0 {
			t.Fatalf("%s: %v", name, err)
		}
		functions := []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}{}
		if err := json.Unmarshal(received.Tools, &functions); err != nil || len(functions) != len(listed) {
			t.Fatalf("%s lists %d tools, Claude Code listed %d: %v", name, len(functions), len(listed), err)
		}
		for j, tool := range functions {
			want, wantErr := sidecar.CanonicalJson(listed[j].InputSchema)
			got, gotErr := sidecar.CanonicalJson(tool.Function.Parameters)
			if wantErr != nil || gotErr != nil || tool.Type != "function" || tool.Function.Name != listed[j].Name ||
				tool.Function.Description != listed[j].Description || !bytes.Equal(want, got) {
				t.Fatalf("%s's tool %d is %s, Claude Code's is %s", name, j+1, tool.Function.Name, listed[j].Name)
			}
		}
		for _, foreign := range []string{"defer_loading", "cache_control", "tool_reference"} {
			if bytes.Contains(call.Body, []byte(`"`+foreign+`"`)) {
				t.Fatalf("%s carries %s, which the model's API does not take", name, foreign)
			}
		}
		var head struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(received.Messages[0], &head); err != nil {
			t.Fatal(err)
		}
		if salt, rest := sidecar.InferCacheSaltCut(head.Content); head.Role != "system" || salt == "" || rest != text {
			t.Fatalf("%s's head holds text of the gateway's own: %.200q", name, head.Content)
		}
		if i == 0 {
			tools, system = received.Tools, received.Messages[0]
			continue
		}
		if !bytes.Equal(received.Tools, tools) || !bytes.Equal(received.Messages[0], system) {
			t.Fatalf("%s's head is not the first call's bytes", name)
		}
		if call.Usage.CachedInputTokens < uint64(len(tools)+len(system))/4*9/10 {
			t.Fatalf("%s read %d tokens of a head of %d bytes", name, call.Usage.CachedInputTokens, len(tools)+len(system))
		}
	}
}

// Each object of a list as canonical JSON, without the members dropped names.
func cache25Canonical(t testing.TB, raw json.RawMessage, dropped ...string) []string {
	t.Helper()
	objects := []map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &objects); err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	for _, object := range objects {
		for _, name := range dropped {
			delete(object, name)
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		canonical, err := sidecar.CanonicalJson(encoded)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(canonical))
	}
	return lines
}

// A conversation's blocks in order, each behind its role, a marker with what it marks. Claude Code's own system message
// mid-conversation is left out: the gateway takes it and sends no one its text (§8.3).
func cache25Blocks(t testing.TB, body *cache11MessagesBody) []string {
	t.Helper()
	lines := []string{}
	for _, message := range body.Messages {
		if message.Role == "system" {
			continue
		}
		content, text := message.Content, ""
		if json.Unmarshal(content, &text) == nil {
			encoded, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
			if err != nil {
				t.Fatal(err)
			}
			content = encoded
		}
		for _, line := range cache25Canonical(t, content) {
			lines = append(lines, message.Role+":"+line)
		}
	}
	return lines
}

// The gateway's run of the session of sessionId on Dana's device, read whole from the signed record on her other one: every
// call of it, each rebuilt to the request the gateway took.
func checkCache25Record(ctx context.Context, t testing.TB, desk *cache21Desk, sessionId string) sidecar.Id {
	t.Helper()
	userBot4Flush(ctx, t, desk.record)
	reader := desk.witness.Reader()
	if err := reader.Sync(ctx, desk.vaultId); err != nil {
		t.Fatalf("sync the record on Dana's other device: %v", err)
	}
	runs, err := desk.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runIds := map[sidecar.Id]int{}
	entries, _ := reader.EntriesOfKinds(desk.vaultId, 0, sidecar.RecordKindModelCall)
	for _, entry := range entries {
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			t.Fatal(err)
		}
		run, err := runs.Get(runId)
		if err != nil || run == nil {
			t.Fatalf("a recorded call names no run: %v", err)
		}
		if slices.Contains(run.SessionIds, sessionId) {
			runIds[runId] += 1
		}
	}
	if len(runIds) != 1 {
		t.Fatalf("session %s is %d runs on Dana's other device", sessionId, len(runIds))
	}
	runId := slices.Collect(maps.Keys(runIds))[0]
	view, err := desk.witness.SessionReader().Open(ctx, desk.vaultId, runId)
	if err != nil || runIds[runId] != cache25TurnCount || len(view.Calls) != cache25TurnCount {
		t.Fatalf("Dana's other device holds %d calls of session %s, wanted %d: %v", runIds[runId], sessionId, cache25TurnCount, err)
	}
	for i, call := range view.Calls {
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
		if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || rebuilt.Request == nil {
			t.Fatalf("recorded call %d does not rebuild: %+v, %v", i+1, rebuilt, err)
		}
	}
	return runId
}

// Each call of either leg is charged once, for what its provider counted of it at the catalog's prices, and nothing else
// left Dana's balance.
func checkCache25Charges(ctx context.Context, t testing.TB, world *cacheStackWorld, dana *directComputeCaller) {
	t.Helper()
	checkCache11Charges(t, ctx, world, dana, cache25TurnCount, 2*cache25TurnCount)
	wanted, charged := map[string][]int64{}, map[string][]int64{}
	for _, call := range world.provider.Calls() {
		id := cache12CatalogId(cacheStackMarkedModel)
		wanted[id] = append(wanted[id], cache12Amount(world.settings, call.Usage))
	}
	for _, call := range world.tee.chutes.Calls() {
		id := cache12CatalogId(teeWorldModel)
		wanted[id] = append(wanted[id], cache12Amount(world.settings, call.Usage))
	}
	spent := int64(0)
	for id, rows := range cache12Charges(t, ctx, world, dana) {
		for _, row := range rows {
			if row.Kind != sidecar.ComputeChargeKindInference || row.AbsorbedNanoUsd != 0 {
				t.Fatalf("a charge of another kind, or one partly absorbed: %+v", row)
			}
			charged[id] = append(charged[id], row.AmountNanoUsd)
			spent += row.AmountNanoUsd
		}
	}
	// calls settle together, whichever came first
	for _, amounts := range []map[string][]int64{wanted, charged} {
		for _, list := range amounts {
			slices.Sort(list)
		}
	}
	if !maps.EqualFunc(wanted, charged, slices.Equal[[]int64]) {
		t.Fatalf("Dana was charged %v, her calls come to %v", charged, wanted)
	}
	balance, err := world.client(dana.device).Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != world.settings.FundingNanoUsd-spent {
		t.Fatalf("the balance is %+v, %v, want the funding less %d", balance, err, spent)
	}
}

// Dana's Claude Code defers forty MCP tools and loads two on its fourth call, once on a provider that speaks its own
// API and once on a model in a TEE.
func TestE2eUserCache25(t *testing.T) {
	stock := readCache21DeskStock(t, "CACHE-25")
	closing := newCache21DeskClose(t, "CACHE-25", "the case holds each call's charge to what its provider counted at the catalog's prices, and Dana's balance to their sum (checkCache25Charges)")
	closing.leaveOut("Dana reads Claude Code's own screen, and the case holds each reply it was given to the model's (runCache11Session)", sidecartest.CaseCheckScreen)
	transcript := userGate2Transcript(t)
	executable := buildUserGatewayUr(t)
	writeCache11Claude(t, executable)
	settings := defaultCacheStackSettings()
	settings.Tee = true
	answer := func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		text, id, name, arguments := cache25Reply(t, cache25Turn(call.Body))
		turn := &computetest.FakeInferenceTurn{Deltas: []string{text}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 24}}
		if name != "" {
			turn.ToolCalls = []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: arguments}}
		}
		return turn
	}
	runCacheStackCase(t, settings, answer, func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, records := world.addDana(ctx, "dana-deferral", 2)
		cli := newUserGatewayCli(t, ctx, executable, callers[0].device.Sidecar(), callers[0].Router)
		for tier, model := range map[string]string{sidecar.HarnessModelsTierOpus: cacheStackMarkedModel,
			sidecar.HarnessModelsTierSonnet: cacheStackMarkedModel, sidecar.HarnessModelsTierHaiku: teeWorldModel} {
			cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=claude", "--tier="+tier, model)
		}
		installCache11Gateway(t, ctx, world, cli, callers[0].device.Sidecar())
		desk := &cache21Desk{t: t, world: world.World, vaultId: callers[0].vaultId, device: callers[0].device, reader: callers[1].device, record: records[0], witness: records[1]}

		// The session on a provider that speaks Claude Code's own API, then the same requests to the model in the TEE.
		for leg, model := range []string{cacheStackMarkedModel, teeWorldModel} {
			kind := "CACHE-25 " + model
			canary := world.T3().Net().Capture().CanaryText(kind)
			closing.settings.Privacy.UnshownKindReasons[kind] = "it is in Claude Code's own session, which no view of URnetwork's prints, and each provider received it"
			session := cache25Session(t, transcript.Sessions[0], fmt.Sprintf("3f6ab3ac-84d2-4f05-a511-00000000025%d", leg), model, canary)
			runCache11Session(t, ctx, cli, transcript, session, nil)
			calls, check := world.provider.Calls(), checkCache25Messages
			if model == teeWorldModel {
				calls, check = cache11TeeCalls(t, world), checkCache25Tee
			}
			if len(calls) != cache25TurnCount || world.callCount() != (leg+1)*cache25TurnCount || len(world.provider.Refusals()) != 0 {
				t.Fatalf("%s took %d calls of %d in all, and the provider refused %d", model, len(calls), world.callCount(), len(world.provider.Refusals()))
			}
			check(t, session, calls)
			stock.at(ctx, desk, checkCache25Record(ctx, t, desk, session.Id), uint64(leg), 2)
		}
		checkCache25Charges(ctx, t, world, callers[0])
		closing.finish(ctx, t)
		stock.finish(t)
	})
}
