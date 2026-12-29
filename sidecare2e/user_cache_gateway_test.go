//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-11: Claude Code through the gateway to a provider that takes markers, to one that takes explicit breakpoints and
// to a model inside verified hardware that caches by itself. ur installs the gateway for Claude Code and starts it; a
// stand-in executable named claude reads the settings ur hands it and asks their helper for its key, so the gateway
// binds a living Claude Code process; and the pinned release's recorded request, its conversation grown by eight turns,
// goes out on that key. What the provider received is compared byte for byte, and Dana's second device reads the record.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

const (
	cache11TurnCount    = 8
	cache11CallIdPrefix = "toolu_notes_"
	cache11Attribution  = "x-anthropic-billing-header:"
	cache11Breakpoint   = `{"ttl":"30m"}`
)

// A harness's system text, well past the smallest prefix a provider keeps.
var cache11SystemText = "Use the fixture tool to read the result.\n" + strings.Repeat("Read each of the rehearsal's notes in order before you answer Dana. ", 200)

// One content block as a Messages request carries it; the members a comparison reads.
type cache11Content struct {
	Type         string          `json:"type"`
	Text         string          `json:"text"`
	Id           string          `json:"id"`
	Name         string          `json:"name"`
	Input        json.RawMessage `json:"input"`
	ToolUseId    string          `json:"tool_use_id"`
	Content      json.RawMessage `json:"content"`
	CacheControl json.RawMessage `json:"cache_control"`
}

// What a prompt cache reads of a Messages request.
type cache11MessagesBody struct {
	Model        string          `json:"model"`
	System       json.RawMessage `json:"system"`
	Tools        json.RawMessage `json:"tools"`
	CacheControl json.RawMessage `json:"cache_control"`
	Messages     []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// One item of a Responses request's input, of any type.
type cache11ResponsesItem struct {
	Type       string           `json:"type"`
	Role       string           `json:"role"`
	Content    []cache11Content `json:"content"`
	Name       string           `json:"name"`
	CallId     string           `json:"call_id"`
	Arguments  string           `json:"arguments"`
	Output     []cache11Content `json:"output"`
	Breakpoint json.RawMessage  `json:"prompt_cache_breakpoint"`
}

// What a prompt cache reads of a Responses request.
type cache11ResponsesBody struct {
	Instructions   json.RawMessage   `json:"instructions"`
	Tools          json.RawMessage   `json:"tools"`
	Input          []json.RawMessage `json:"input"`
	PromptCacheKey string            `json:"prompt_cache_key"`
}

// A Chat Completions request as a model inside verified hardware opens it.
type cache11ChatBody struct {
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallId string          `json:"tool_call_id"`
		ToolCalls  []struct {
			Id       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
	Tools []struct {
		Function json.RawMessage `json:"function"`
	} `json:"tools"`
	// Fresh for each call, for the instance to seal its answer to.
	ResponseKey string `json:"e2e_response_pk"`
}

// A tool as any of the APIs declares it, its marker beside it.
type cache11Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	Parameters   json.RawMessage `json:"parameters"`
	DeferLoading *bool           `json:"defer_loading"`
	CacheControl json.RawMessage `json:"cache_control"`
	Breakpoint   json.RawMessage `json:"prompt_cache_breakpoint"`
}

// One block of a conversation, whichever API carries it: what it says and where, and the markers on it and on the text
// inside it.
type cache11Block struct {
	place  string
	marker string
	inner  string
}

// Content as a list, whether the request wrote it as a string or as blocks.
func cache11Contents(t testing.TB, raw json.RawMessage) []cache11Content {
	t.Helper()
	contents := []cache11Content{}
	if len(raw) == 0 {
		return contents
	}
	text := ""
	if json.Unmarshal(raw, &text) == nil {
		return []cache11Content{{Type: "text", Text: text}}
	}
	if err := json.Unmarshal(raw, &contents); err != nil {
		t.Fatalf("read content %.200s: %v", raw, err)
	}
	return contents
}

// One tool call as a line, with its arguments in canonical form, for the two wires to be compared.
func cache11Call(id string, name string, arguments []byte) string {
	canonical, err := sidecar.CanonicalJson(arguments)
	if err != nil {
		canonical = arguments
	}
	return "call:" + id + ":" + name + ":" + string(canonical)
}

// A Messages request's blocks in order: its system text, then its conversation.
func cache11MessagesBlocks(t testing.TB, body *cache11MessagesBody) []cache11Block {
	t.Helper()
	blocks := []cache11Block{}
	for _, content := range cache11Contents(t, body.System) {
		blocks = append(blocks, cache11Block{place: "system:" + content.Text, marker: string(content.CacheControl)})
	}
	for _, message := range body.Messages {
		for _, content := range cache11Contents(t, message.Content) {
			block := cache11Block{marker: string(content.CacheControl)}
			switch content.Type {
			case "text":
				block.place = message.Role + ":" + content.Text
			case "tool_use":
				block.place = cache11Call(content.Id, content.Name, content.Input)
			case "tool_result":
				block.place = "result:" + content.ToolUseId
				for _, inner := range cache11Contents(t, content.Content) {
					block.place += ":" + inner.Text
					block.inner += string(inner.CacheControl)
				}
			default:
				t.Fatalf("a %q block in a request", content.Type)
			}
			blocks = append(blocks, block)
		}
	}
	return blocks
}

// A Responses request's items in order, its leading developer message as the system text it came from.
func cache11ResponsesBlocks(t testing.TB, body *cache11ResponsesBody) []cache11Block {
	t.Helper()
	blocks := []cache11Block{}
	for index, raw := range body.Input {
		item := &cache11ResponsesItem{}
		if err := json.Unmarshal(raw, item); err != nil {
			t.Fatalf("read input item %d: %v", index, err)
		}
		block := cache11Block{marker: string(item.Breakpoint)}
		switch item.Type {
		case "message":
			role := item.Role
			if index == 0 {
				if role != "developer" {
					t.Fatalf("the system text leads as %q, want a developer message", role)
				}
				role = "system"
			}
			if len(item.Content) != 1 {
				t.Fatalf("input item %d holds %d blocks", index, len(item.Content))
			}
			block.place = role + ":" + item.Content[0].Text
		case "function_call":
			block.place = cache11Call(item.CallId, item.Name, []byte(item.Arguments))
		case "function_call_output":
			block.place = "result:" + item.CallId
			for _, inner := range item.Output {
				block.place += ":" + inner.Text
			}
		default:
			t.Fatalf("a %q item in a request", item.Type)
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// A Chat Completions request's messages in order, its system message first.
func cache11ChatBlocks(t testing.TB, body *cache11ChatBody) []cache11Block {
	t.Helper()
	blocks := []cache11Block{}
	for _, message := range body.Messages {
		contents := []cache11Content{}
		if string(message.Content) != "null" {
			contents = cache11Contents(t, message.Content)
		}
		for _, content := range contents {
			place := message.Role + ":" + content.Text
			if message.Role == "tool" {
				place = "result:" + message.ToolCallId + ":" + content.Text
			}
			blocks = append(blocks, cache11Block{place: place, marker: string(content.CacheControl)})
		}
		for _, call := range message.ToolCalls {
			blocks = append(blocks, cache11Block{place: cache11Call(call.Id, call.Function.Name, []byte(call.Function.Arguments))})
		}
	}
	return blocks
}

// The blocks of a request as the harness wrote it that a model is meant to read: not Claude Code's attribution block
// nor its system message mid-conversation, which the gateway takes and sends no one (§8.3).
func cache11HarnessBlocks(t testing.TB, raw json.RawMessage) []cache11Block {
	t.Helper()
	body := &cache11MessagesBody{}
	if err := json.Unmarshal(raw, body); err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(cache11MessagesBlocks(t, body), func(block cache11Block) bool {
		return strings.HasPrefix(block.place, "system:"+cache11Attribution) || block.place == "system:fixture-mid-session-hint"
	})
}

// What a session of Claude Code's is grown to.
type cache11SessionArgs struct {
	Id        string
	Model     string
	TurnCount int
	// Whether the last request goes out a second time.
	Again bool
	// Whether the system text's marker asks for an hour, as Claude Code's does for some accounts.
	LongHead bool
}

// Claude Code's session of args.TurnCount turns, grown from the pinned release's recorded request. Every request marks
// the system text, the last tool and the latest message, as Claude Code does; the marker of a tool turn sits on the
// result, or on the text inside it, as the recorded second turn's does.
func cache11Session(t testing.TB, recorded *conformance.TranscriptSession, args *cache11SessionArgs) *conformance.TranscriptSession {
	t.Helper()
	session := &conformance.TranscriptSession{File: recorded.File, Id: args.Id, Title: recorded.Title}
	marker := map[string]any{"type": "ephemeral"}
	for turn := 1; turn <= args.TurnCount; turn++ {
		body := map[string]any{}
		if err := json.Unmarshal(recorded.Requests[0].Body, &body); err != nil {
			t.Fatal(err)
		}
		body["model"] = args.Model
		system := body["system"].([]any)
		attribution, head := system[0].(map[string]any), system[1].(map[string]any)
		if text, _ := attribution["text"].(string); !strings.HasPrefix(text, cache11Attribution) || head["cache_control"] == nil {
			t.Fatal("the recorded request has no attribution block before a marked system text")
		}
		// the block changes on every request, as Claude Code's fingerprint of the conversation does
		attribution["text"] = fmt.Sprintf("%s cc_version=2.1.330; cc_entrypoint=cli; cch=fixture-attribution-%d;", cache11Attribution, turn)
		head["text"] = cache11SystemText
		if args.LongHead {
			head["cache_control"] = map[string]any{"type": "ephemeral", "ttl": "1h"}
		}
		tools := body["tools"].([]any)
		if last := tools[len(tools)-1].(map[string]any); last["cache_control"] == nil {
			t.Fatal("the recorded request marks no tool")
		}
		body["tools"] = append([]any{map[string]any{"name": "FixtureList", "description": "List the fixtures.",
			"input_schema": map[string]any{"type": "object"}}}, tools...)
		messages := body["messages"].([]any)
		if turn > 1 {
			latest := messages[len(messages)-1].(map[string]any)["content"].([]any)
			delete(latest[len(latest)-1].(map[string]any), "cache_control")
		}
		for read := 1; read < turn; read++ {
			id := fmt.Sprintf("%s%d", cache11CallIdPrefix, read)
			text := map[string]any{"type": "text", "text": fmt.Sprintf("Note %d of the rehearsal. ", read) + strings.Repeat("The second arrangement held. ", 60)}
			result := map[string]any{"type": "tool_result", "tool_use_id": id, "content": []any{text}}
			if read == turn-1 {
				if read%2 == 1 {
					text["cache_control"] = marker
				} else {
					result["cache_control"] = marker
				}
			}
			messages = append(messages,
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "text", "text": fmt.Sprintf("Reading note %d.", read)},
					map[string]any{"type": "tool_use", "id": id, "name": "FixtureRead", "input": map[string]any{"name": fmt.Sprintf("note-%d", read)}},
				}},
				map[string]any{"role": "user", "content": []any{result}})
		}
		body["messages"] = messages
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		expect := &conformance.TranscriptExpect{Status: http.StatusOK, Output: []string{"text"}, StopReason: "end_turn"}
		if turn < args.TurnCount {
			expect.Output, expect.StopReason = []string{"text", "tool_use"}, "tool_use"
			expect.FunctionCalls = []*conformance.TranscriptToolCall{{Id: fmt.Sprintf("%s%d", cache11CallIdPrefix, turn), Name: "FixtureRead",
				Arguments: fmt.Sprintf(`{"name":"note-%d"}`, turn)}}
		}
		session.Requests = append(session.Requests, &conformance.TranscriptRequest{Name: fmt.Sprintf("turn-%d", turn), Body: encoded, Expect: expect})
	}
	if args.Again {
		last := *session.Requests[args.TurnCount-1]
		last.Name += "-again"
		session.Requests = append(session.Requests, &last)
	}
	return session
}

// A model that reads one note a turn and answers on turn turnCount, by how many notes the request has read already.
func cache11Answer(turnCount int) func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	return func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		// each call's id is in the request twice, on the call and on its result
		turn := bytes.Count(call.Body, []byte(`"`+cache11CallIdPrefix))/2 + 1
		if turn >= turnCount {
			return &computetest.FakeInferenceTurn{Deltas: []string{"Every note names ", "the second arrangement."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 12}}
		}
		return &computetest.FakeInferenceTurn{
			Deltas: []string{"Reading note ", fmt.Sprintf("%d.", turn)},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: fmt.Sprintf("%s%d", cache11CallIdPrefix, turn), Name: "FixtureRead",
				Arguments: fmt.Sprintf(`{"name":"note-%d"}`, turn)}},
			Usage: &computetest.FakeInferenceUsage{OutputTokens: 24},
		}
	}
}

// Claude Code's process as ur claude starts it: the settings' base URL, and a key from their helper when asked.
type cache11Claude struct {
	baseUrl string
	input   io.WriteCloser
	output  *bufio.Reader
	cmd     *exec.Cmd
}

// Puts a stand-in executable named claude beside ur. It does what the gateway sees of Claude Code: it lives as long as
// its session, takes its base URL from the settings it is started with, and runs their apiKeyHelper for each key.
func writeCache11Claude(t testing.TB, executable string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("the stand-in for Claude Code reads its settings with python3: %v", err)
	}
	script := `#!/bin/sh
settings=
while [ $# -gt 0 ]; do
  if [ "$1" = --settings ]; then settings=$2; shift; fi
  shift
done
member() {
  ` + python + ` -I -c 'import json, sys
value = json.load(open(sys.argv[1]))
for name in sys.argv[2:]:
    value = value[name]
print(value)' "$settings" "$@"
}
member env ANTHROPIC_BASE_URL
helper=$(member apiKeyHelper)
while read -r word; do
  /bin/sh -c "$helper"
done
`
	if err := os.WriteFile(filepath.Join(filepath.Dir(executable), "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Starts `ur claude` on the case's stand-in for Claude Code, which reads the settings ur hands it and asks their
// helper for its key.
func startCache11Claude(t testing.TB, ctx context.Context, cli *userGatewayCli) *cache11Claude {
	t.Helper()
	claude := &cache11Claude{cmd: cli.command(ctx, cli.executable, "claude")}
	input, err := claude.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := claude.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	claude.cmd.Stderr = os.Stderr
	claude.input, claude.output = input, bufio.NewReader(output)
	if err := claude.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// the stand-in ends when its input does, however the case ends
	t.Cleanup(func() { input.Close() })
	if claude.baseUrl, err = claude.line(); err != nil {
		t.Fatalf("ur claude started no Claude Code with the gateway's settings: %v", err)
	}
	return claude
}

// The stand-in's next line.
func (self *cache11Claude) line() (string, error) {
	line, err := self.output.ReadString('\n')
	return strings.TrimSpace(line), err
}

// Has the stand-in ask the settings' helper for its key, as Claude Code does before a call.
func (self *cache11Claude) key() (string, error) {
	if _, err := io.WriteString(self.input, "key\n"); err != nil {
		return "", err
	}
	key, err := self.line()
	if err == nil && !strings.HasPrefix(key, sidecar.GatewayTokenPrefix) {
		err = fmt.Errorf("the settings' helper answered no gateway token")
	}
	return key, err
}

// Ends the stand-in by the end of its input, as closing Claude Code does.
func (self *cache11Claude) end(t testing.TB) {
	t.Helper()
	self.input.Close()
	if err := self.cmd.Wait(); err != nil {
		t.Fatalf("ur claude ended with Claude Code: %v", err)
	}
}

// One upstream and the session Claude Code holds with it.
type cache11Upstream struct {
	tier    string
	model   string
	api     sidecar.InferApiForm
	session *conformance.TranscriptSession
	calls   []*computetest.FakeInferenceCall
	salt    string
}

// CACHE-11 on the stock runner: Claude Code's growing conversation through the gateway to three kinds of caching
// provider.
func runUserCache11(t *testing.T) {
	stock := readCacheStackRun(t, "CACHE-11")
	closing := stock.close(t)
	transcript := userGate2Transcript(t)
	executable := buildUserGatewayUr(t)
	writeCache11Claude(t, executable)
	settings := defaultCacheStackSettings()
	settings.Tee = true
	runCacheStackCase(t, settings, cache11Answer(cache11TurnCount), func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, records := world.addDana(ctx, "dana-cache-gateway", 2)
		running := callers[0].device.Sidecar()
		cli := newUserGatewayCli(t, ctx, executable, running, callers[0].Router)
		upstreams := []*cache11Upstream{
			{tier: sidecar.HarnessModelsTierOpus, model: cacheStackMarkedModel, api: sidecar.InferApiMessages},
			{tier: sidecar.HarnessModelsTierSonnet, model: cacheStackBreakpointModel, api: sidecar.InferApiResponses},
			{tier: sidecar.HarnessModelsTierHaiku, model: teeWorldModel, api: sidecar.InferApiChatCompletions},
		}
		for index, upstream := range upstreams {
			cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=claude", "--tier="+upstream.tier, upstream.model)
			upstream.session = cache11Session(t, transcript.Sessions[0], &cache11SessionArgs{
				Id: fmt.Sprintf("3f6ab3ac-84d2-4f05-a511-00000000001%d", index), Model: upstream.model, TurnCount: cache11TurnCount, Again: true,
			})
		}
		closing.Screens().Showed(cache21DeskLaptop, cacheRunTerminal, installCache11Gateway(t, ctx, world, cli, running))
		closing.Screens().Says(cache21DeskLaptop, cacheRunTerminal, "run ur claude")

		salts := map[string]bool{}
		for index, upstream := range upstreams {
			directCount := len(world.provider.Calls())
			runCache11Session(t, ctx, cli, transcript, upstream.session, nil)
			if upstream.api == sidecar.InferApiChatCompletions {
				upstream.calls = cache11TeeCalls(t, world)
			} else {
				upstream.calls = world.provider.Calls()[directCount:]
			}
			if want := (index + 1) * len(upstream.session.Requests); len(upstream.calls) != len(upstream.session.Requests) || world.callCount() != want ||
				len(world.provider.Refusals()) != 0 {
				t.Fatalf("%s took %d calls of %d in all, and the provider refused %d", upstream.model, len(upstream.calls), world.callCount(), len(world.provider.Refusals()))
			}
			checkCache11Upstream(t, upstream)
			salts[upstream.salt] = true
		}
		if len(salts) != len(upstreams) {
			t.Fatal("two sessions share one salt")
		}

		checkCache11Charges(t, ctx, world, callers[0], len(world.provider.Calls()), world.callCount())
		checkCacheStackMoney(t, ctx, world.client(callers[0].device), settings, world.usages())
		checkCache11Record(t, ctx, world, callers, records, upstreams, stock)
		checkCache11Privacy(t, world, upstreams, closing)

		cli.confirm(t, ctx, "take the gateway's settings out", "uninstall", "claude", "--gateway")
		if removed := cli.status(t, ctx); removed.Listener.Serving || len(removed.Grants.Grants) != 0 {
			t.Fatalf("the uninstall left a gateway grant: %+v", removed)
		}
		stock.completed = true
		closing.finish(ctx, t)
	})
}

// The calls that reached an instance, as the direct provider's are read. What tells two apart there is the key each
// asks its answer sealed to.
func cache11TeeCalls(t testing.TB, world *cacheStackWorld) []*computetest.FakeInferenceCall {
	t.Helper()
	calls := []*computetest.FakeInferenceCall{}
	for index, call := range world.tee.chutes.Calls() {
		body := &cache11ChatBody{}
		if err := json.Unmarshal(call.Body, body); err != nil || call.Err != nil || call.Usage == nil {
			t.Fatalf("call %d at the instance: %v, %v", index+1, call.Err, err)
		}
		calls = append(calls, &computetest.FakeInferenceCall{Api: sidecar.InferApiChatCompletions, Body: call.Body, User: body.ResponseKey, Usage: call.Usage, Started: call.Started})
	}
	if len(world.tee.chutes.PlainRequests()) != 0 || len(world.tee.second.Calls()) != 0 {
		t.Fatal("a call left the verified hardware")
	}
	return calls
}

// Dana reads and acknowledges the provider's disclosure, then installs the gateway for Claude Code, whose tiers the
// models key names already. Returns what her terminal showed of the install.
func installCache11Gateway(t testing.TB, ctx context.Context, world *cacheStackWorld, cli *userGatewayCli, running *sidecar.Sidecar) string {
	t.Helper()
	view := userDirectDisclosureView(t, ctx, running, 2, 0)
	if output, err := answerUserCliPrompt(t, cli.command(ctx, cli.executable, "disclosures", "ack", directFixtureDisclosure),
		strings.TrimSpace(view.TerminalText()), `type "I understand"`, sidecar.HarnessDisclosureAcknowledgment,
		func() { requireUserDirectCalls(t, world.directComputeWorld, 0) }); err != nil {
		t.Fatalf("acknowledge the provider's disclosure: %q, %v", output, err)
	}
	// the install also asks for the disclosure of each of the policy's two search engines (owner decision 1557), which these
	// sessions have no use for: Dana says not now to both
	later := userGateAnswer{prompt: fmt.Sprintf("type %q", sidecar.HarnessDisclosureAcknowledgment), answer: "not now"}
	shown := (&userGateDesk{t: t, ctx: ctx, cli: cli}).converse([]userGateAnswer{
		later, later, {prompt: "write these changes", answer: "y"},
	}, "install", "claude", "--gateway")
	if !strings.Contains(shown, "run ur claude") {
		t.Fatalf("the install named no way to start Claude Code: %s", shown)
	}
	grant := cli.status(t, ctx)
	if !grant.Listener.Serving || len(grant.Grants.Grants) != 1 || grant.Grants.Grants[0].Grant.Harness != sidecar.HarnessModelsClaudeCode {
		t.Fatalf("the install left no serving grant for Claude Code: %+v", grant)
	}
	return shown
}

// One whole session of Claude Code's, started by ur claude and ended after its last answer. before, where a case has
// one, is called ahead of each request.
func runCache11Session(t testing.TB, ctx context.Context, cli *userGatewayCli, transcript *conformance.Transcript, session *conformance.TranscriptSession,
	before func(request *conformance.TranscriptRequest)) {
	t.Helper()
	claude := startCache11Claude(t, ctx, cli)
	address := strings.TrimPrefix(claude.baseUrl, "http://")
	if host, _, err := net.SplitHostPort(address); err != nil || host != "127.0.0.1" {
		t.Fatalf("the settings send Claude Code to %q, not this device's gateway", claude.baseUrl)
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	replay := *transcript
	replay.Sessions = []*conformance.TranscriptSession{session}
	report, err := conformance.Run(ctx, &replay, &conformance.Target{
		BaseUrl: claude.baseUrl,
		Client:  &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Token:   func(context.Context, *conformance.TranscriptSession) (string, error) { return claude.key() },
		BeforeRequest: func(_ context.Context, _ *conformance.TranscriptSession, request *conformance.TranscriptRequest) error {
			if before != nil {
				before(request)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Claude Code's session %s: %v", session.Id, err)
	}
	if !report.Passed() || len(report.Requests) != len(session.Requests) {
		t.Fatalf("Claude Code's session %s: %v", session.Id, report.Failures())
	}
	claude.end(t)
}

// What one upstream received of a session: the harness's blocks in their order with their markers as the upstream takes
// them, one head on every call, and one request sent twice as the same bytes.
func checkCache11Upstream(t testing.TB, upstream *cache11Upstream) {
	t.Helper()
	var head []byte
	for index, call := range upstream.calls {
		request := upstream.session.Requests[index]
		name := fmt.Sprintf("%s's %s", upstream.model, request.Name)
		if call.Api != upstream.api || bytes.Contains(call.Body, []byte(cache11Attribution)) || bytes.Contains(call.Body, []byte(upstream.session.Id)) {
			t.Fatalf("%s went to %s, or carried Claude Code's attribution or session", name, call.Api)
		}
		harness := cache11HarnessBlocks(t, request.Body)
		var blocks []cache11Block
		var sent []byte
		switch upstream.api {
		case sidecar.InferApiMessages:
			body := &cache11MessagesBody{}
			if err := json.Unmarshal(call.Body, body); err != nil {
				t.Fatal(err)
			}
			if len(body.CacheControl) != 0 {
				t.Fatalf("%s gained a marker over the whole request: %s", name, body.CacheControl)
			}
			blocks = cache11MessagesBlocks(t, body)
			sent = slices.Concat(body.System, body.Tools)
			checkCache11Tools(t, name, request.Body, body.Tools, upstream.api)
		case sidecar.InferApiChatCompletions:
			body := &cache11ChatBody{}
			if err := json.Unmarshal(call.Body, body); err != nil || len(body.Messages) == 0 {
				t.Fatalf("read %s: %v", name, err)
			}
			for _, word := range []string{"cache_control", "ephemeral", "breakpoint", "prompt_cache", `"ttl"`} {
				if bytes.Contains(call.Body, []byte(word)) {
					t.Fatalf("%s holds %q, on a model that caches by itself", name, word)
				}
			}
			blocks = cache11ChatBlocks(t, body)
			tools := []json.RawMessage{}
			for _, tool := range body.Tools {
				tools = append(tools, tool.Function)
			}
			declared, err := json.Marshal(tools)
			if err != nil {
				t.Fatal(err)
			}
			sent = slices.Concat(body.Messages[0].Content, declared)
			checkCache11Tools(t, name, request.Body, declared, upstream.api)
		default:
			body := &cache11ResponsesBody{}
			if err := json.Unmarshal(call.Body, body); err != nil {
				t.Fatal(err)
			}
			if len(body.Instructions) != 0 || len(body.Input) == 0 {
				t.Fatalf("%s put the system text in instructions: %s", name, body.Instructions)
			}
			blocks = cache11ResponsesBlocks(t, body)
			sent = slices.Concat(body.Input[0], body.Tools, []byte(body.PromptCacheKey))
			checkCache11Tools(t, name, request.Body, body.Tools, upstream.api)
			// the same blocks, each marker as an explicit breakpoint, on the whole result where it was inside one
			for at := range harness {
				if harness[at].marker != "" || harness[at].inner != "" {
					harness[at].marker, harness[at].inner = cache11Breakpoint, ""
				}
			}
			salt, _ := sidecar.InferCacheSaltCut(strings.TrimPrefix(blocks[0].place, "system:"))
			key, err := sidecar.InferCacheSaltRoutingKey(salt)
			if err != nil || body.PromptCacheKey != key || strings.Contains(salt, key) {
				t.Fatalf("%s's cache key is not the opaque key of its salt: %q, %v", name, body.PromptCacheKey, err)
			}
		}
		salt, text := sidecar.InferCacheSaltCut(strings.TrimPrefix(blocks[0].place, "system:"))
		if salt == "" || upstream.salt != "" && salt != upstream.salt {
			t.Fatalf("%s starts with salt %q, the session's is %q", name, salt, upstream.salt)
		}
		upstream.salt = salt
		if bytes.Count(call.Body, []byte(salt)) != 1 {
			t.Fatalf("%s holds the salt's line %d times", name, bytes.Count(call.Body, []byte(salt)))
		}
		blocks[0].place = "system:" + text
		if marked := len(slices.DeleteFunc(slices.Clone(harness), func(block cache11Block) bool { return block.marker == "" && block.inner == "" })); marked != 2 ||
			harness[0].marker == "" || harness[len(harness)-1].marker == "" && harness[len(harness)-1].inner == "" {
			t.Fatalf("%s marks %d blocks, want the system text and the latest message", name, marked)
		}
		if upstream.api == sidecar.InferApiChatCompletions {
			for at := range harness {
				harness[at].marker, harness[at].inner = "", ""
			}
		}
		if !slices.Equal(blocks, harness) {
			t.Fatalf("%s's blocks and markers changed on the way:\nsent     %.1500q\nreceived %.1500q", name, harness, blocks)
		}
		if head == nil {
			head = sent
		} else if !bytes.Equal(head, sent) {
			t.Fatalf("%s's head is not the first call's bytes:\nfirst %.600s\nnow   %.600s", name, head, sent)
		}
		if index == 0 && call.Usage.CachedInputTokens != 0 || index > 0 && call.Usage.CachedInputTokens == 0 {
			t.Fatalf("%s read %d tokens from the provider's cache", name, call.Usage.CachedInputTokens)
		}
	}
	// the caller value, and a sealed call's response key, is drawn afresh for each request (§6.6) and is all that tells
	// the two apart
	first, again := upstream.calls[cache11TurnCount-1], upstream.calls[cache11TurnCount]
	if first.User == "" || first.User == again.User {
		t.Fatalf("two requests on %s share the caller value %q", upstream.model, first.User)
	}
	if !bytes.Equal(bytes.Replace(first.Body, []byte(first.User), nil, 1), bytes.Replace(again.Body, []byte(again.User), nil, 1)) {
		t.Fatalf("one request on %s was translated to two different bodies", upstream.model)
	}
}

// The harness's tools in their order, the marker on the last dropped: an entry ending there would hold no salt.
func checkCache11Tools(t testing.TB, name string, harnessBody json.RawMessage, raw json.RawMessage, api sidecar.InferApiForm) {
	t.Helper()
	body := &cache11MessagesBody{}
	if err := json.Unmarshal(harnessBody, body); err != nil {
		t.Fatal(err)
	}
	harness, received := []cache11Tool{}, []cache11Tool{}
	if err := json.Unmarshal(body.Tools, &harness); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &received); err != nil {
		t.Fatal(err)
	}
	if len(harness) != 2 || len(received) != len(harness) || len(harness[1].CacheControl) == 0 {
		t.Fatalf("%s carries %d of the harness's %d tools", name, len(received), len(harness))
	}
	for index, tool := range received {
		want, schema := harness[index], tool.InputSchema
		if api != sidecar.InferApiMessages {
			schema = tool.Parameters
		}
		wantSchema, wantErr := sidecar.CanonicalJson(want.InputSchema)
		gotSchema, gotErr := sidecar.CanonicalJson(schema)
		deferred := want.DeferLoading != nil && *want.DeferLoading
		if tool.Name != want.Name || tool.Description != want.Description || wantErr != nil || gotErr != nil || !bytes.Equal(wantSchema, gotSchema) ||
			(api == sidecar.InferApiMessages && deferred) != (tool.DeferLoading != nil && *tool.DeferLoading) {
			t.Fatalf("%s's tool %d is %s, the harness's is %+v", name, index, raw, want)
		}
		if len(tool.CacheControl) != 0 || len(tool.Breakpoint) != 0 {
			t.Fatalf("%s kept a marker before the salt, on tool %s", name, tool.Name)
		}
	}
}

// Every call is settled once and nothing is left held; the direct provider's are settled by Dana's device.
func checkCache11Charges(t testing.TB, ctx context.Context, world *cacheStackWorld, caller *directComputeCaller, directCount int, count int) {
	t.Helper()
	world.settles.await(t, ctx, directCount)
	requireUserDirectCalls(t, world.directComputeWorld, directCount)
	world.book(ctx, caller.device.Sidecar().Identity().NetworkId, count)
	world.heldDirect(ctx, caller, 0)
}

// The bodies on Dana's second device: each call's request rebuilt from its nodes and equal to what Claude Code sent, no
// node holding a marker or a salt.
func checkCache11Record(t testing.TB, ctx context.Context, world *cacheStackWorld, callers []*directComputeCaller, records []*sidecar.SidecarRecord,
	upstreams []*cache11Upstream, stock *cacheStackRun) {
	t.Helper()
	vaultId, err := records[0].SessionReader().VaultId()
	if err != nil {
		t.Fatal(err)
	}
	if err := records[0].Flush(ctx); err != nil {
		t.Fatalf("flush Dana's record: %v", err)
	}
	reader := records[1].Reader()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync the record on Dana's second device: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("read the record on Dana's second device: %v", err)
	}
	runs, err := callers[0].device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall)
	sessionRunIds := map[string]sidecar.Id{}
	for _, entry := range entries {
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			t.Fatal(err)
		}
		run, err := runs.Get(runId)
		if err != nil || run == nil || len(run.SessionIds) != 1 {
			t.Fatalf("a recorded call's run holds no one session: %+v, %v", run, err)
		}
		if known, ok := sessionRunIds[run.SessionIds[0]]; ok && known != runId {
			t.Fatalf("session %s has two runs", run.SessionIds[0])
		}
		sessionRunIds[run.SessionIds[0]] = runId
	}
	for _, upstream := range upstreams {
		runId, ok := sessionRunIds[upstream.session.Id]
		if !ok {
			t.Fatalf("the second device holds no call of session %s", upstream.session.Id)
		}
		view, err := records[1].SessionReader().Open(ctx, vaultId, runId)
		if err != nil || len(view.Calls) != len(upstream.session.Requests) {
			t.Fatalf("the second device opened %d calls of %s, want %d: %v", len(view.Calls), upstream.model, len(upstream.session.Requests), err)
		}
		for index, call := range view.Calls {
			rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
			if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil {
				t.Fatalf("call %d of %s is not its recorded request: %+v, %v", index+1, upstream.model, rebuilt, err)
			}
			want := cache11HarnessBlocks(t, upstream.session.Requests[index].Body)
			for at := range want {
				want[at].marker, want[at].inner = "", ""
			}
			if got := cache11RequestBlocks(rebuilt.Request); !slices.Equal(got, want) {
				t.Fatalf("the record of call %d of %s is not what Claude Code sent:\nsent     %.1200q\nrecorded %.1200q", index+1, upstream.model, want, got)
			}
			caseCloseRunning.Load().Screens().Showed(cacheStackOther, cacheStackRecorded, cache11RequestText(rebuilt.Request))
		}
		for _, node := range view.Nodes {
			if node.Invalid != nil || node.Body == nil {
				t.Fatalf("a node of %s did not open: %v", upstream.model, node.Invalid)
			}
			held := [][]byte{node.Body.GetItem()}
			for _, part := range node.PartBytes {
				held = append(held, part)
			}
			for _, bytesHeld := range held {
				for _, word := range []string{"cache_control", "prompt_cache_breakpoint", "ephemeral", upstream.salt, cache11Attribution} {
					if bytes.Contains(bytesHeld, []byte(word)) {
						t.Fatalf("the record of %s holds %q", upstream.model, word)
					}
				}
			}
		}
	}

	sessionEntries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindSessionEntry)
	if len(sessionEntries) < 2 {
		t.Fatalf("the second device holds %d session entries", len(sessionEntries))
	}
	cut := &userGatewayStockRun{seed: stock.seed, chaos: stock.chaos}
	cut.checkRecordedEntry(t, ctx, world.World, callers[1].device.Sidecar().EvsClient(), vaultId,
		[3]*sidecar.RecordReadEntry{entries[0], sessionEntries[0], sessionEntries[len(sessionEntries)-1]})
	stock.faults += cut.cuts
}

// A rebuilt request's blocks as cache11MessagesBlocks reads a request's.
func cache11RequestBlocks(request *sidecar.InferRequest) []cache11Block {
	blocks := []cache11Block{}
	for _, message := range request.Messages {
		if message.Role == sidecar.InferRoleTool {
			place := "result:" + message.ToolCallId
			for _, part := range message.Parts {
				place += ":" + part.Text
			}
			blocks = append(blocks, cache11Block{place: place})
			continue
		}
		for _, part := range message.Parts {
			blocks = append(blocks, cache11Block{place: string(message.Role) + ":" + part.Text})
		}
		for _, call := range message.ToolCalls {
			blocks = append(blocks, cache11Block{place: cache11Call(call.Id, call.Name, []byte(call.Arguments))})
		}
	}
	return blocks
}

// A rebuilt request as a person reads it: a line for each of its blocks.
func cache11RequestText(request *sidecar.InferRequest) string {
	text := strings.Builder{}
	for _, block := range cache11RequestBlocks(request) {
		text.WriteString(block.place + "\n")
	}
	return text.String()
}

// The broker's log names no text, salt or key of a call, nor does anything else the case's services hold, and a sealed
// call crossed it as ciphertext alone.
func checkCache11Privacy(t testing.TB, world *cacheStackWorld, upstreams []*cache11Upstream, closing *caseClose) {
	t.Helper()
	forbidden := map[string]string{"the system text": "Read each of the rehearsal's notes in order", "a tool's result": "The second arrangement held",
		"an answer": "Every note names"}
	needles, unshown := map[string]string{"the system text": forbidden["the system text"], "a tool's result": forbidden["a tool's result"]}, map[string]string{}
	closing.Screens().Says(cacheStackOther, cacheStackRecorded, needles["the system text"], needles["a tool's result"])
	for _, upstream := range upstreams {
		key, err := sidecar.InferCacheSaltRoutingKey(upstream.salt)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"the salt of " + upstream.model: upstream.salt, "the cache key of " + upstream.model: key} {
			forbidden[name], needles[name] = value, value
			unshown[name] = "the gateway puts it into each request itself and shows it to nobody"
		}
	}
	plantUserCache(closing, closing.currentCapture(), needles, unshown)
	world.checkDirectLog(forbidden)
	if envelopes := world.tee.faults.Envelopes(); len(envelopes) != cache11TurnCount+1 || slices.ContainsFunc(envelopes, func(envelope []byte) bool {
		return slices.ContainsFunc([]string{"rehearsal's notes", "second arrangement", upstreams[len(upstreams)-1].salt}, func(text string) bool {
			return bytes.Contains(envelope, []byte(text))
		})
	}) {
		t.Fatalf("%d sealed calls crossed the broker, or one crossed it in the clear", len(envelopes))
	}
}
