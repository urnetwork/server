//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HSTR-13: the bench measures the tags' baseline, Opus 5.5 alone, over its own route. The route's requests go as real
// HTTP to a fake of Anthropic's Messages API that keeps each one and refuses what the API refuses. Its prompts and tools
// are what the Harness gives an agent of each strength; the loop around the route is the bench's, not the Harness's.
//
//	history     a thinking block is signed over the system prompt, the tools and every block before it, from the latest
//	            compaction on, so an edit of any of them fails the next request that sends the block back
//	effort      more of it costs more tokens an answer. Below high the scripted model gets some tasks wrong
//	price       the model's list price, by the classes of the usage the fake reports
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	hstr13Account  = "fixture-bench-account"
	hstr13Provider = "anthropic"
	hstr13Name     = "anthropic-opus-5.5"
	hstr13Version  = "claude-opus-5-5"
	hstr13Day      = "2026-12-21"
	// large enough never to cut a turn
	hstr13MaxTokens = 32_000
	// the prompt's tokens from which the bench asks the API to clear and compact
	hstr13WorkingBudget = 160_000
	// what the API takes for its triggers where a request names none
	hstr13ClearAt, hstr13CompactAt, hstr13KeepResults = 100_000, 150_000, 3
	hstr13Done                                        = "There are 41 jars."
	hstr13Wrong                                       = "There are no jars."
	hstr13AnswerTokens                                = 60
	hstr13Category                                    = "cyber"
	// the API's own words for the two refusals the design turns on
	hstr13Forced = `tool_choice: type "tool" and "any" are not supported for this model.`
	hstr13Edited = "Invalid `signature` in `thinking` block. The block is bound to a different conversation."
)

// The efforts the API has, least first, and the thinking an answer takes at each.
var (
	hstr13Efforts  = []string{"low", "medium", "high", "xhigh", "max"}
	hstr13Thinking = map[string]int64{"low": 100, "medium": 200, "high": 400, "xhigh": 1500, "max": 4000}
)

// How one run's model behaves: the tool calls before its last words, and the request the safety classifier stops.
type hstr13Script struct {
	calls  int
	answer string
	refuse int
	// the bytes of each tool result
	result int
}

// One block of a conversation with the role that said it, which is what a signature covers.
type hstr13Block struct {
	Role  string         `json:"role"`
	Block map[string]any `json:"block"`
}

// A context edit a request asks for.
type hstr13Edit struct {
	Type    string `json:"type"`
	Trigger struct {
		Value int `json:"value"`
	} `json:"trigger"`
	Keep struct {
		Value int `json:"value"`
	} `json:"keep"`
}

// A request's body as the API reads it.
type hstr13Body struct {
	Model     string           `json:"model"`
	Stream    bool             `json:"stream"`
	MaxTokens int              `json:"max_tokens"`
	System    string           `json:"system"`
	Tools     []map[string]any `json:"tools"`
	Messages  []struct {
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
	} `json:"messages"`
	Thinking   map[string]any `json:"thinking"`
	ToolChoice struct {
		Type string `json:"type"`
	} `json:"tool_choice"`
	OutputConfig struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
	Context struct {
		Edits []hstr13Edit `json:"edits"`
	} `json:"context_management"`
}

// Every block of the conversation, in order.
func (self *hstr13Body) blocks() []hstr13Block {
	blocks := []hstr13Block{}
	for _, message := range self.Messages {
		for _, block := range message.Content {
			blocks = append(blocks, hstr13Block{Role: message.Role, Block: block})
		}
	}
	return blocks
}

// One request the API took, and what it answered.
type hstr13Sent struct {
	run     int
	trial   harnessbench.CalibrationRequest
	fields  []string
	betas   []string
	version string
	body    *hstr13Body
	// the tool names, sorted, with those only a search finds apart
	offered, deferred []string
	answer            []map[string]any
	stop              string
	cleared           int
	compacted         bool
}

// The fake API. A run is one conversation, and one is open at a time.
type hstr13Api struct {
	t      testing.TB
	server *httptest.Server
	secret []byte

	stateLock sync.Mutex
	run       int
	trial     harnessbench.CalibrationRequest
	script    hstr13Script
	// the tokens of the run's request before this one, which the prompt cache holds
	cached int64
	sent   []*hstr13Sent
	// the last request's bytes and header, for a test that changes them
	wire   []byte
	header http.Header
	// what it refused, in its own words
	refused []string
}

// Starts the API with an account for the bench.
func newHstr13Api(t testing.TB) *hstr13Api {
	api := &hstr13Api{t: t, secret: []byte("the fixture's signing key")}
	api.server = httptest.NewServer(api)
	t.Cleanup(api.server.Close)
	return api
}

// Opens a run's conversation.
func (self *hstr13Api) begin(trial harnessbench.CalibrationRequest, script hstr13Script) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.run++
	self.trial, self.script, self.cached = trial, script, 0
	return self.run
}

// The requests of one run, or of every run for 0.
func (self *hstr13Api) requests(run int) []*hstr13Sent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.DeleteFunc(slices.Clone(self.sent), func(sent *hstr13Sent) bool { return run != 0 && sent.run != run })
}

// A thinking block's signature after earlier. A compaction starts the conversation anew.
func (self *hstr13Api) sign(body *hstr13Body, earlier []hstr13Block, thinking any) string {
	tools := slices.SortedFunc(slices.Values(body.Tools), func(a, b map[string]any) int {
		return strings.Compare(fmt.Sprint(a["name"]), fmt.Sprint(b["name"]))
	})
	data, err := json.Marshal([]any{body.System, tools, earlier[hstr13Compacted(earlier):], thinking})
	if err != nil {
		self.t.Error(err)
	}
	mac := hmac.New(sha256.New, self.secret)
	mac.Write(data)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Where the latest compaction is, or the start.
func hstr13Compacted(blocks []hstr13Block) int {
	for index := len(blocks) - 1; 0 <= index; index-- {
		if blocks[index].Block["type"] == "compaction" {
			return index
		}
	}
	return 0
}

// Why the API takes no such request, or nothing where it does.
func (self *hstr13Api) refusal(header http.Header, fields map[string]json.RawMessage, body *hstr13Body) string {
	for _, field := range []string{"temperature", "top_p", "top_k"} {
		if fields[field] != nil {
			return "`" + field + "` is not supported for this model."
		}
	}
	if body.Thinking != nil && (body.Thinking["type"] != "adaptive" || body.Thinking["budget_tokens"] != nil) {
		return fmt.Sprintf("thinking: type %q is not supported for this model.", body.Thinking["type"])
	}
	if body.ToolChoice.Type == "any" || body.ToolChoice.Type == "tool" {
		return hstr13Forced
	}
	if body.OutputConfig.Effort != "" && !slices.Contains(hstr13Efforts, body.OutputConfig.Effort) {
		return "output_config.effort: unknown level"
	}
	api, betas := harnessbench.DefaultBaselineApiSettings(), strings.Split(header.Get("Anthropic-Beta"), ",")
	for _, edit := range body.Context.Edits {
		beta := map[string]string{api.ClearEdit: api.ClearBeta, api.CompactEdit: api.CompactBeta}[edit.Type]
		if beta == "" || !slices.Contains(betas, beta) {
			return "context_management: " + edit.Type + " is not permitted without its beta"
		}
		if edit.Type == api.CompactEdit && edit.Trigger.Value != 0 && edit.Trigger.Value < 50_000 {
			return "context_management: a compaction starts at 50000 tokens or later"
		}
	}
	search, plain, deferred := false, false, false
	for _, tool := range body.Tools {
		if tool["type"] == api.ToolSearchType {
			search = true
			continue
		}
		if tool["strict"] == true {
			if problem := hstr13Loose(tool["input_schema"]); problem != "" {
				return fmt.Sprintf("tools: %v: %s", tool["name"], problem)
			}
		}
		if tool["defer_loading"] == true {
			deferred = true
		} else {
			plain = true
		}
	}
	if deferred && (!search || !plain) {
		return "tools: a deferred tool needs a tool search and one tool that is not deferred"
	}
	blocks := body.blocks()
	latest := hstr13Compacted(blocks)
	if len(blocks) != 0 && blocks[latest].Block["type"] == "compaction" && !slices.Contains(betas, api.CompactBeta) {
		return "messages: a compaction block needs its beta"
	}
	for index := latest; index < len(blocks); index++ {
		if block := blocks[index].Block; block["type"] == "thinking" && block["signature"] != self.sign(body, blocks[:index], block["thinking"]) {
			return fmt.Sprintf("messages: block %d: %s", index, hstr13Edited)
		}
	}
	return ""
}

// What a strict tool's schema may not hold: a limit the API can't enforce, or an object that takes other names.
func hstr13Loose(schema any) string {
	node, held := schema.(map[string]any)
	if !held {
		return ""
	}
	for _, keyword := range []string{"minLength", "maxLength", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "maxItems",
		"uniqueItems", "minProperties", "maxProperties", "oneOf", "patternProperties"} {
		if node[keyword] != nil {
			return "For a strict tool, " + keyword + " is not supported"
		}
	}
	if node["type"] == "object" && node["additionalProperties"] != false {
		return "For a strict tool, additionalProperties must be explicitly set to false"
	}
	below := []any{node["items"]}
	for _, keyword := range []string{"properties", "$defs"} {
		if named, held := node[keyword].(map[string]any); held {
			for _, child := range named {
				below = append(below, child)
			}
		}
	}
	for _, keyword := range []string{"anyOf", "allOf"} {
		if choices, held := node[keyword].([]any); held {
			below = append(below, choices...)
		}
	}
	for _, child := range below {
		if problem := hstr13Loose(child); problem != "" {
			return problem
		}
	}
	return ""
}

// Answers POST /v1/messages. The answer is made with the state locked and sent once it is free, so a caller that sends or
// reads slowly holds up no other.
func (self *hstr13Api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	wire, err := io.ReadAll(r.Body)
	if err != nil {
		self.t.Error(err)
		return
	}
	status, contentType, reply := self.take(r, wire)
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if _, err := w.Write(reply); err != nil {
		self.t.Error(err)
	}
}

// Keeps a request whose body is wire, and makes its reply: the status, the content type and the bytes.
func (self *hstr13Api) take(r *http.Request, wire []byte) (int, string, []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	fail := func(status int, kind, message string) (int, string, []byte) {
		self.refused = append(self.refused, message)
		reply, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}})
		if err != nil {
			self.t.Error(err)
		}
		return status, "application/json", append(reply, '\n')
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
		return fail(http.StatusNotFound, "not_found_error", "Not found")
	}
	if r.Header.Get("X-Api-Key") != hstr13Account {
		return fail(http.StatusUnauthorized, "authentication_error", "invalid x-api-key")
	}
	fields, body := map[string]json.RawMessage{}, &hstr13Body{}
	if err := json.Unmarshal(wire, &fields); err != nil {
		return fail(http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	if err := json.Unmarshal(wire, body); err != nil {
		return fail(http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	self.wire, self.header = wire, r.Header.Clone()
	if refusal := self.refusal(r.Header, fields, body); refusal != "" {
		return fail(http.StatusBadRequest, "invalid_request_error", refusal)
	}
	sent := &hstr13Sent{run: self.run, trial: self.trial, body: body, version: r.Header.Get("Anthropic-Version")}
	for field := range fields {
		sent.fields = append(sent.fields, field)
	}
	if beta := r.Header.Get("Anthropic-Beta"); beta != "" {
		sent.betas = strings.Split(beta, ",")
	}
	for _, tool := range body.Tools {
		name := fmt.Sprint(tool["name"])
		if tool["defer_loading"] == true {
			sent.deferred = append(sent.deferred, name)
		} else {
			sent.offered = append(sent.offered, name)
		}
	}
	slices.Sort(sent.offered)
	slices.Sort(sent.deferred)
	self.sent = append(self.sent, sent)
	reply := &bytes.Buffer{}
	self.answerWithLock(reply, sent)
	// a run's many requests repeat its tools, which are checked by now
	body.Tools = nil
	return http.StatusOK, "text/event-stream", reply.Bytes()
}

// Writes the script's next answer as the stream's events.
func (self *hstr13Api) answerWithLock(w io.Writer, sent *hstr13Sent) {
	event := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, err := json.Marshal(fields)
		if err != nil {
			self.t.Error(err)
			return
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
			self.t.Error(err)
		}
	}
	body, blocks := sent.body, sent.body.blocks()
	number, results := 1, 0
	for _, message := range body.Messages {
		if message.Role == "assistant" {
			number++
		}
	}
	for _, block := range blocks {
		if block.Block["type"] == "tool_result" {
			results++
		}
	}
	prompt, err := json.Marshal([]any{body.System, body.Tools, blocks[hstr13Compacted(blocks):]})
	if err != nil {
		self.t.Error(err)
	}
	tokens := int64(len(prompt) / 4)
	add := func(block map[string]any) { sent.answer = append(sent.answer, block) }
	thought := func(text string) {
		earlier := slices.Clone(blocks)
		for _, block := range sent.answer {
			earlier = append(earlier, hstr13Block{Role: "assistant", Block: block})
		}
		add(map[string]any{"type": "thinking", "thinking": text, "signature": self.sign(body, earlier, text)})
	}
	for _, edit := range body.Context.Edits {
		switch at := int64(edit.Trigger.Value); edit.Type {
		case harnessbench.DefaultBaselineApiSettings().ClearEdit:
			keep := edit.Keep.Value
			if at == 0 {
				at, keep = hstr13ClearAt, hstr13KeepResults
			}
			if at <= tokens {
				sent.cleared = max(0, results-keep)
			}
		default:
			if at == 0 {
				at = hstr13CompactAt
			}
			if at <= tokens {
				sent.compacted = true
				add(map[string]any{"type": "compaction", "content": fmt.Sprintf("The model read %d notes and counts jars.", results)})
			}
		}
	}
	if sent.compacted {
		// the usage is of the prompt the answer was made from, which begins at the compaction
		if prompt, err = json.Marshal([]any{body.System, body.Tools, sent.answer}); err != nil {
			self.t.Error(err)
		}
		tokens = int64(len(prompt) / 4)
	}
	read := min(self.cached, tokens)
	self.cached = tokens
	output, details := hstr13Thinking[body.OutputConfig.Effort]+hstr13AnswerTokens, map[string]any(nil)
	switch {
	case self.script.refuse == number:
		// a classifier's stop comes as an answer without content
		sent.answer, sent.stop, output = nil, "refusal", 0
		details = map[string]any{"type": "refusal", "category": hstr13Category, "explanation": "A synthetic refusal."}
	case number <= self.script.calls:
		sent.stop = "tool_use"
		thought(fmt.Sprintf("Read note <%d> & count its jars.", number))
		add(map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d_%d", sent.run, number), "name": "read", "input": map[string]any{"path": fmt.Sprintf("note-%d.md", number)}})
	default:
		sent.stop = "end_turn"
		thought("Every note is read.")
		add(map[string]any{"type": "text", "text": self.script.answer})
	}
	event("message_start", map[string]any{"message": map[string]any{"type": "message", "role": "assistant", "model": body.Model, "content": []any{},
		"usage": map[string]any{"input_tokens": 3, "cache_read_input_tokens": read, "cache_creation_input_tokens": tokens - read, "output_tokens": 1}}})
	for index, block := range sent.answer {
		delta := func(fields map[string]any) {
			event("content_block_delta", map[string]any{"index": index, "delta": fields})
		}
		start := map[string]any{"type": block["type"]}
		switch block["type"] {
		case "thinking":
			start["thinking"], start["signature"] = "", ""
		case "text":
			start["text"] = ""
		case "compaction":
			start["content"] = nil
		case "tool_use":
			start["id"], start["name"], start["input"] = block["id"], block["name"], map[string]any{}
		}
		event("content_block_start", map[string]any{"index": index, "content_block": start})
		switch block["type"] {
		case "thinking":
			delta(map[string]any{"type": "thinking_delta", "thinking": block["thinking"]})
			delta(map[string]any{"type": "signature_delta", "signature": block["signature"]})
		case "text":
			delta(map[string]any{"type": "text_delta", "text": block["text"]})
		case "compaction":
			delta(map[string]any{"type": "compaction_delta", "content": block["content"]})
		case "tool_use":
			input, err := json.Marshal(block["input"])
			if err != nil {
				self.t.Error(err)
			}
			half := len(input) / 2
			delta(map[string]any{"type": "input_json_delta", "partial_json": string(input[:half])})
			delta(map[string]any{"type": "input_json_delta", "partial_json": string(input[half:])})
		}
		event("content_block_stop", map[string]any{"index": index})
	}
	ended := map[string]any{"delta": map[string]any{"stop_reason": sent.stop, "stop_details": details}, "usage": map[string]any{"output_tokens": output}}
	if sent.cleared != 0 {
		ended["context_management"] = map[string]any{"applied_edits": []any{map[string]any{"type": harnessbench.DefaultBaselineApiSettings().ClearEdit, "cleared_tool_uses": sent.cleared}}}
	}
	event("message_delta", ended)
	event("message_stop", map[string]any{})
}

// What a strength's baseline is given: the Harness's own prompt and tools.
type hstr13Prompt struct {
	system string
	tools  []harnessbench.BaselineTool
}

// What a run came to.
type hstr13Ran struct {
	run     int
	report  harnessbench.BaselineReport
	passed  bool
	charge  uint64
	useful  uint64
	turns   int
	elapsed time.Duration
	record  harnessbench.RecordedRun
}

// The bench's runner of the baseline, with its test account.
type hstr13Bench struct {
	t       testing.TB
	api     *hstr13Api
	pins    harnessbench.Provenance
	prompts map[harnessbench.Strength]*hstr13Prompt
	stage   *harnessbench.Stage
	runs    uint64
	rows    []harnessbench.BaselineReport
}

// The bench over the prompts the Harness rendered. A weak harness's search finds the tools the strong one starts with.
func newHstr13Bench(t testing.TB, rendered map[sidecar.HarnessStrength]*hstr15Rendered) *hstr13Bench {
	t.Helper()
	bench := &hstr13Bench{t: t, api: newHstr13Api(t), prompts: map[harnessbench.Strength]*hstr13Prompt{}, pins: harnessbench.Provenance{
		Serving: harnessbench.ServingPin{Provider: hstr13Provider, Quantization: "undisclosed"}, HarnessVersion: userModel10Harness, Model: hstr13Name,
		ModelVersion: hstr13Version, FixtureVersion: "bench-fixtures-r1", Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered}}
	var err error
	if bench.stage, err = harnessbench.StageTasks(harnessbench.StageArgs{Milestone: bench.pins.Milestone, Billing: bench.pins.Billing, EnclaveProfile: true}); err != nil {
		t.Fatal(err)
	}
	for strength, name := range map[sidecar.HarnessStrength]harnessbench.Strength{sidecar.HarnessStrengthWeak: harnessbench.StrengthWeak, sidecar.HarnessStrengthStrong: harnessbench.StrengthStrong} {
		prompt := &hstr13Prompt{system: rendered[strength].system}
		add := func(tools []*sidecar.InferTool, deferred bool) {
			for _, tool := range tools {
				if slices.ContainsFunc(prompt.tools, func(held harnessbench.BaselineTool) bool { return held.Name == tool.Name }) {
					continue
				}
				prompt.tools = append(prompt.tools, harnessbench.BaselineTool{Name: tool.Name, Description: tool.Description, InputSchema: tool.Schema, Deferred: deferred})
			}
		}
		add(rendered[strength].tools, false)
		if name == harnessbench.StrengthWeak {
			add(rendered[sidecar.HarnessStrengthStrong].tools, true)
		}
		bench.prompts[name] = prompt
	}
	return bench
}

// The route's transport: the request's wire form under the bench's account, and the streamed answer.
func (self *hstr13Bench) send(ctx context.Context, request harnessbench.BaselineRequest) (harnessbench.BaselineReply, error) {
	wire, header, err := request.Wire()
	if err != nil {
		return harnessbench.BaselineReply{}, err
	}
	response, err := self.post(ctx, wire, header)
	if err != nil {
		return harnessbench.BaselineReply{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		failure, err := io.ReadAll(response.Body)
		if err != nil {
			return harnessbench.BaselineReply{}, err
		}
		return harnessbench.BaselineReply{}, fmt.Errorf("the API answered %d: %s", response.StatusCode, failure)
	}
	return harnessbench.DecodeBaselineReply(response.Body, request.Api)
}

// Sends wire to the API with the bench's key.
func (self *hstr13Bench) post(ctx context.Context, wire []byte, header http.Header) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.api.server.URL+"/v1/messages", bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	request.Header = header.Clone()
	request.Header.Set("X-Api-Key", hstr13Account)
	return self.api.server.Client().Do(request)
}

// A run's opening words.
func hstr13Opening(t testing.TB) json.RawMessage {
	t.Helper()
	return userProgramJson(t, []map[string]string{{"type": "text", "text": "Count the jars in the shop's notes."}})
}

// The results of an answer's tool calls, each of size bytes.
func hstr13Results(reply harnessbench.BaselineReply, size int) (json.RawMessage, error) {
	blocks, results := []map[string]any{}, []map[string]any{}
	if err := json.Unmarshal(reply.Content, &blocks); err != nil {
		return nil, err
	}
	for _, block := range blocks {
		if block["type"] == "tool_use" {
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": block["id"], "content": "Jars: " + strings.Repeat("a jar of plums, ", size/16)})
		}
	}
	return json.Marshal(results)
}

// A request's place in the bench's tasks, under the limit of its size.
func (self *hstr13Bench) trial(taskId string, strength harnessbench.Strength, effort string, limit harnessbench.RunLimit) harnessbench.CalibrationRequest {
	return harnessbench.CalibrationRequest{Provenance: self.pins, TaskId: taskId, Strength: strength, Effort: effort, Limit: limit}
}

// Runs one task on the baseline to its end. The bench asks for clearing and compaction once the last prompt reached the
// working budget.
func (self *hstr13Bench) run(ctx context.Context, trial harnessbench.CalibrationRequest, script hstr13Script) (*hstr13Ran, error) {
	t, prompt := self.t, self.prompts[trial.Strength]
	session, err := harnessbench.NewBaselineSession(trial, hstr13Day, hstr13MaxTokens, prompt.system, prompt.tools, self.send)
	if err != nil {
		return nil, err
	}
	ran := &hstr13Ran{run: self.api.begin(trial, script)}
	content, full, said, start := hstr13Opening(t), false, "", time.Now()
	for {
		called := time.Now()
		reply, err := session.Next(ctx, content, full)
		if err != nil {
			return nil, err
		}
		ran.turns++
		tokens := reply.Usage.InputTokens + reply.Usage.CacheReadTokens + reply.Usage.CacheWriteTokens
		sent := uint64(4000*reply.Usage.InputTokens + 200*reply.Usage.CacheReadTokens + 5000*reply.Usage.CacheWriteTokens)
		ran.charge += sent + uint64(20_000*reply.Usage.OutputTokens)
		// of a run that passes the last answer is kept, whatever its thinking came to
		ran.useful = sent + 20_000*hstr13AnswerTokens
		call := harnessbench.RecordedCall{Id: fmt.Sprint("call-", ran.turns), Usage: sidecar.PickerUsage{ActiveMs: 1 + time.Since(called).Milliseconds(),
			Tokens: sidecar.PickerClasses{Fresh: reply.Usage.InputTokens, Read: reply.Usage.CacheReadTokens, Write: reply.Usage.CacheWriteTokens, Output: reply.Usage.OutputTokens}}}
		if 1 < ran.turns {
			call.Depends = []string{fmt.Sprint("call-", ran.turns-1)}
		}
		ran.record.Calls = append(ran.record.Calls, call)
		full = hstr13WorkingBudget <= tokens
		if reply.StopReason != "tool_use" {
			blocks := []map[string]any{}
			if len(reply.Content) != 0 {
				if err := json.Unmarshal(reply.Content, &blocks); err != nil {
					return nil, err
				}
			}
			for _, block := range blocks {
				if block["type"] == "text" {
					said = fmt.Sprint(block["text"])
				}
			}
			break
		}
		if content, err = hstr13Results(reply, script.result); err != nil {
			return nil, err
		}
	}
	ran.report, ran.elapsed = session.Report(), max(time.Millisecond, time.Since(start))
	ran.passed = ran.report.Failure == "" && said == hstr13Done
	ran.record.ElapsedMs = max(ran.elapsed.Milliseconds(), 1)
	if ran.passed {
		ran.record.Kept = []string{ran.record.Calls[len(ran.record.Calls)-1].Id}
	} else {
		ran.useful = 0
	}
	if ran.report.Failure != "" {
		// a stopped run is over: nothing sends it again, to this model or to another
		if _, err := session.Next(ctx, content, false); err == nil || len(self.api.requests(ran.run)) != ran.turns {
			t.Errorf("after its %s the run went on: %v", ran.report.Failure, err)
		}
	}
	self.rows = append(self.rows, ran.report)
	return ran, nil
}

// The run as the bench's evidence has it.
func (self *hstr13Bench) evidence(trial harnessbench.CalibrationRequest, ran *hstr13Ran) harnessbench.TaskRun {
	self.runs++
	row := harnessbench.TaskRun{TaskId: trial.TaskId, Checker: harnessbench.CheckerFail, Record: harnessbench.RecordClean, AppliedLimit: trial.Limit,
		ChargeNanoUsd: &ran.charge, Turns: &ran.turns, Elapsed: &ran.elapsed}
	binary.BigEndian.PutUint64(row.RunId[8:], self.runs)
	if task, staged := self.stage.Task(trial.TaskId); staged {
		row.Profile, row.BashEnabled = task.Profile, task.BashEnabled
	}
	if ran.passed {
		row.Checker = harnessbench.CheckerPass
	}
	return row
}

// HSTR-13. The tags' baseline runs at the strength, effort and budgets the bench measured, by its API's own rules, and
// its route is no model of anybody's device.
func TestE2eUserHstr13(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "HSTR-13", 1, "default")
	closing := openParClose(t, "HSTR-13", "the case counts each call that reached a provider, and the close holds the compute accounts to their own lots and charges",
		"its one call is an ordinary one outside any run, and the case is about the calls that must not be made")
	var rendered map[sidecar.HarnessStrength]*hstr15Rendered
	synctest.Test(t, func(t *testing.T) { rendered = renderHstr15(t, t.Context(), harnessbench.ProfileLocal) })
	bench := newHstr13Bench(t, rendered)
	ctx := t.Context()
	bench.probe(ctx)
	calibrated := bench.calibrate(ctx)
	bench.comparePaired(ctx, calibrated)
	bench.measureTag(ctx, calibrated)
	bench.checkRequests()
	bench.checkRefusals(ctx)
	if !t.Failed() {
		runHstr13Person(t, qualification, closing, bench)
	}
}

// Also: before anything is measured, the probe has the API take its own reasoning back, and once more after a clearing.
func (self *hstr13Bench) probe(ctx context.Context) {
	t, trial, prompt := self.t, self.trial(self.stage.TaskIds()[0], harnessbench.StrengthWeak, "low", harnessbench.RunLimit{BudgetNanoUsd: hstr14Dollar}), self.prompts[harnessbench.StrengthWeak]
	t.Helper()
	results := func(reply harnessbench.BaselineReply) (json.RawMessage, error) { return hstr13Results(reply, 64) }
	session, err := harnessbench.NewBaselineSession(trial, hstr13Day, hstr13MaxTokens, prompt.system, prompt.tools, self.send)
	if err != nil {
		t.Fatal(err)
	}
	run := self.api.begin(trial, hstr13Script{calls: 3, answer: hstr13Done})
	if err := session.ProbeReasoning(ctx, hstr13Opening(t), results); err != nil {
		t.Fatal(err)
	}
	sent := self.api.requests(run)
	if len(sent) != 4 || sent[1].cleared != 0 || sent[2].cleared != 1 || len(sent[2].body.Context.Edits) == 0 {
		t.Fatalf("the probe's %d requests cleared nothing between its two checks", len(sent))
	}
	thoughts := 0
	for _, block := range sent[3].body.blocks() {
		if block.Block["type"] == "thinking" {
			thoughts++
		}
	}
	if thoughts != 3 {
		t.Errorf("after the clearing the probe sent %d of its 3 turns of reasoning back", thoughts)
	}

	// a route that changes the reasoning on the way fails there, and says where
	asked := 0
	broken, err := harnessbench.NewBaselineSession(trial, hstr13Day, hstr13MaxTokens, prompt.system, prompt.tools, func(ctx context.Context, request harnessbench.BaselineRequest) (harnessbench.BaselineReply, error) {
		asked++
		if asked == 4 {
			request.Messages.Messages[3].Content = bytes.Replace(request.Messages.Messages[3].Content, []byte("Read note"), []byte("Read a note"), 1)
		}
		return self.send(ctx, request)
	})
	if err != nil {
		t.Fatal(err)
	}
	self.api.begin(trial, hstr13Script{calls: 3, answer: hstr13Done})
	if err := broken.ProbeReasoning(ctx, hstr13Opening(t), results); err == nil || !strings.Contains(err.Error(), "after the clearing") || !strings.Contains(err.Error(), "bound to a different conversation") {
		t.Errorf("the probe of a route that edits reasoning says %v", err)
	}
}

// 1, its sweep. The weak harness, where a frontier model starts, at each effort from low to max; then the budgets.
func (self *hstr13Bench) calibrate(ctx context.Context) *harnessbench.ModelCalibration {
	t := self.t
	t.Helper()
	before, taken := len(self.api.requests(0)), map[string]int{}
	calibrated, err := harnessbench.CalibrateModel(ctx, self.pins, harnessbench.StrengthWeak, hstr13Efforts,
		func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
			script, index := hstr13Script{calls: 1, answer: hstr13Done, result: 400}, taken[request.Effort]
			taken[request.Effort]++
			if !request.BudgetCalibration && (request.Effort == "low" && index%2 == 1 || request.Effort == "medium" && index%3 == 1) {
				script.answer = hstr13Wrong
			}
			ran, err := self.run(ctx, request, script)
			if err != nil {
				return harnessbench.CalibrationObservation{}, err
			}
			observation := harnessbench.CalibrationObservation{Request: request, Run: self.evidence(request, ran), SpentNanoUsd: ran.charge, UsefulNanoUsd: ran.useful}
			if ran.passed {
				observation.UsefulTime = ran.elapsed
			}
			return observation, nil
		})
	if err != nil {
		t.Fatalf("calibrate the baseline: %v", err)
	}
	levels := []string{}
	for _, sent := range self.api.requests(0)[before:] {
		if level := string(sent.trial.Strength) + " " + sent.body.OutputConfig.Effort; len(levels) == 0 || levels[len(levels)-1] != level {
			levels = append(levels, level)
		}
	}
	if want := []string{"weak low", "weak medium", "weak high", "weak xhigh", "weak max", "weak high"}; !slices.Equal(levels, want) {
		t.Errorf("the sweep's requests went out at %v, want %v", levels, want)
	}
	if calibrated.Effort != "high" || calibrated.Strength != harnessbench.StrengthWeak || len(calibrated.Efforts) != len(hstr13Efforts) || len(calibrated.Sizes) != 3 {
		t.Fatalf("the sweep picks %s at %s of %d levels, %d sizes", calibrated.Effort, calibrated.Strength, len(calibrated.Efforts), len(calibrated.Sizes))
	}
	return calibrated
}

// 1, its strengths. Three rounds of every task, the weak harness first, at the measured effort and budgets.
func (self *hstr13Bench) comparePaired(ctx context.Context, calibrated *harnessbench.ModelCalibration) {
	t := self.t
	t.Helper()
	before, rounds := len(self.api.requests(0)), []harnessbench.Round{}
	for number := 1; number <= 3; number++ {
		for _, strength := range []harnessbench.Strength{harnessbench.StrengthWeak, harnessbench.StrengthStrong} {
			round := harnessbench.Round{Number: number, Strength: strength, Provenance: self.pins}
			for index, id := range self.stage.TaskIds() {
				limit, held := calibrated.Limit(id)
				if !held {
					t.Fatalf("the calibration has no limit for %s", id)
				}
				script := hstr13Script{calls: 1, answer: hstr13Done, result: 400}
				if strength == harnessbench.StrengthStrong && index == 0 {
					script.answer = hstr13Wrong
				}
				trial := self.trial(id, strength, calibrated.Effort, limit)
				ran, err := self.run(ctx, trial, script)
				if err != nil {
					t.Fatalf("%s in a %s harness: %v", id, strength, err)
				}
				round.Tasks = append(round.Tasks, self.evidence(trial, ran))
			}
			rounds = append(rounds, round)
		}
	}
	comparison, err := calibrated.ComparePaired(rounds)
	if err != nil {
		t.Fatal(err)
	}
	if strength, settled := comparison.Selection(true); strength != harnessbench.StrengthWeak || !settled {
		t.Errorf("the bench keeps the %s harness, settled %t", strength, settled)
	}
	order := []harnessbench.Strength{}
	for _, sent := range self.api.requests(0)[before:] {
		if len(order) == 0 || order[len(order)-1] != sent.trial.Strength {
			order = append(order, sent.trial.Strength)
		}
	}
	weak, strong := harnessbench.StrengthWeak, harnessbench.StrengthStrong
	if want := []harnessbench.Strength{weak, strong, weak, strong, weak, strong}; !slices.Equal(order, want) {
		t.Errorf("the rounds ran %v, want %v", order, want)
	}
}

// 2 to 4. A tag's cell of the baseline: one run outgrows the working budget, one is refused and one is wrong. The
// results name the baseline's strength, effort and budgets with the API's features each run used.
func (self *hstr13Bench) measureTag(ctx context.Context, calibrated *harnessbench.ModelCalibration) {
	t, tags := self.t, newHstr14Tags(self.t, "hstr-13")
	t.Helper()
	const long, refused, wrong = 2, 5, 8
	first, ran := len(self.rows), []*hstr13Ran{}
	cell := sidecar.PickerMeasurement{Task: sidecar.PickerHardBug, Combination: hstr13Name + "-" + calibrated.Effort, Bench: tags.tags.Results.Bench, Date: hstr13Day,
		Worker: sidecar.PickerSetup{Provider: hstr13Provider, Serving: "messages", Quantization: "undisclosed", Effort: calibrated.Effort, Strength: string(calibrated.Strength)}}
	err := tags.tags.Measure(ctx, cell, tags.fixtures, calibrated.TagBudgets(),
		func(ctx context.Context, fixture harnessbench.TagFixture, _ sidecar.PickerMeasurement, _ int64, limit int64) (harnessbench.TagTrial, error) {
			script := hstr13Script{calls: 2, answer: hstr13Done, result: 400}
			switch len(ran) {
			case long:
				script.calls, script.result = 9, 90_000
			case refused:
				script.refuse = 2
			case wrong:
				script.answer = hstr13Wrong
			}
			trial := self.trial(fixture.Id, calibrated.Strength, calibrated.Effort, harnessbench.RunLimit{BudgetNanoUsd: uint64(limit)})
			run, err := self.run(ctx, trial, script)
			if err != nil {
				return harnessbench.TagTrial{}, err
			}
			ran = append(ran, run)
			evidence := self.evidence(trial, run)
			return harnessbench.TagTrial{Id: evidence.RunId, CallRecord: run.record, Checker: evidence.Checker, Record: evidence.Record, ChargeNanoUsd: int64(run.charge)}, nil
		})
	if err != nil {
		t.Fatalf("measure the baseline: %v", err)
	}

	// the budget of the runs: nothing is asked for before it, both features are at it, and the turns after go on from there
	api, asked := harnessbench.DefaultBaselineApiSettings(), 0
	for index, sent := range self.api.requests(ran[long].run) {
		kinds := []string{}
		for _, edit := range sent.body.Context.Edits {
			kinds = append(kinds, edit.Type)
		}
		switch {
		case len(kinds) != 0:
			asked++
			if !slices.Equal(kinds, []string{api.ClearEdit, api.CompactEdit}) || !slices.Contains(sent.betas, api.ClearBeta) || !slices.Contains(sent.betas, api.CompactBeta) || !sent.compacted || sent.cleared == 0 {
				t.Errorf("at its working budget the run asks for %v under %v: %d results cleared, compacted %t", kinds, sent.betas, sent.cleared, sent.compacted)
			}
		case asked == 0 && len(sent.betas) != 0:
			t.Errorf("request %d of the long run names %v before its working budget", index+1, sent.betas)
		case asked != 0 && !slices.Equal(sent.betas, []string{api.CompactBeta}):
			t.Errorf("request %d of the long run names %v after its compaction", index+1, sent.betas)
		}
	}
	if asked != 1 || !ran[long].passed || ran[long].turns != 10 {
		t.Errorf("the long run asked %d times for clearing and compaction in %d turns, passed %t", asked, ran[long].turns, ran[long].passed)
	}
	if stopped := self.api.requests(ran[refused].run); len(stopped) != 2 || stopped[1].stop != "refusal" || stopped[1].body.Model != hstr13Version {
		t.Errorf("the refused run made %d requests", len(stopped))
	}

	data, err := json.Marshal(map[string]any{"results": tags.tags.Results, "baseline": self.rows[first:]})
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Results struct {
			Cells []struct {
				Worker struct {
					Effort   string `json:"effort"`
					Strength string `json:"strength"`
				} `json:"worker"`
				Trials []struct {
					Budget uint64 `json:"budget_nano_usd"`
					Counts struct {
						Passed bool `json:"passed"`
					} `json:"counts"`
				} `json:"trials"`
			} `json:"cells"`
		} `json:"results"`
		Baseline []struct {
			Model    string          `json:"model"`
			Strength string          `json:"harness"`
			Effort   string          `json:"effort"`
			Day      string          `json:"measured_on"`
			Budget   uint64          `json:"budget_nano_usd"`
			Features map[string]bool `json:"features"`
			Api      []string        `json:"api"`
			Failure  string          `json:"failure"`
			Category string          `json:"refusal_category"`
		} `json:"baseline"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Results.Cells) != 1 || len(file.Results.Cells[0].Trials) != userPickBenchRuns || len(file.Baseline) != userPickBenchRuns {
		t.Fatalf("the results file has %d cells and %d rows", len(file.Results.Cells), len(file.Baseline))
	}
	measured, budget := file.Results.Cells[0], uint64(calibrated.TagBudgets()["L"])
	if measured.Worker.Effort != calibrated.Effort || measured.Worker.Strength != "weak" || budget < 6*hstr14Dollar {
		t.Errorf("the results name the baseline at %+v, large budget %d", measured.Worker, budget)
	}
	for index, row := range file.Baseline {
		trial := measured.Trials[index]
		if row.Model != hstr13Version || row.Strength != "weak" || row.Effort != calibrated.Effort || row.Day != hstr13Day || row.Budget != budget || trial.Budget != budget {
			t.Errorf("run %d of the results is %+v at %d, want the measured weak harness at %s and %d", index+1, row, trial.Budget, calibrated.Effort, budget)
		}
		used := []string{"anthropic-version " + api.Version, api.ToolSearchType}
		if index == long {
			used = append(used, api.ClearBeta+" "+api.ClearEdit, api.CompactBeta+" "+api.CompactEdit)
		}
		want := map[string]bool{"tool_search": true, "clear_old_results": index == long, "compact": index == long}
		if !slices.Equal(row.Api, used) || !reflect.DeepEqual(row.Features, want) {
			t.Errorf("run %d of the results used %v at %v, want %v at %v", index+1, row.Features, row.Api, want, used)
		}
		failure, category := "", ""
		if index == refused {
			failure, category = "refusal", hstr13Category
		}
		if row.Failure != failure || row.Category != category || trial.Counts.Passed != (index != refused && index != wrong) {
			t.Errorf("run %d of the results failed %q %q, passed %t", index+1, row.Failure, row.Category, trial.Counts.Passed)
		}
	}
}

// 1, 2 and the first hold, over every request the API took: the effort is the one under test, nothing the model refuses
// or the bench may not use is in it, and it sends the conversation so far as it was.
func (self *hstr13Bench) checkRequests() {
	t, requests := self.t, self.api.requests(0)
	t.Helper()
	known := []string{"cache_control", "context_management", "max_tokens", "messages", "model", "output_config", "stream", "system", "thinking", "tool_choice", "tools"}
	version, search := harnessbench.DefaultBaselineApiSettings().Version, harnessbench.DefaultBaselineApiSettings().ToolSearchName
	for index, sent := range requests {
		body, name := sent.body, fmt.Sprintf("request %d (%s, %s, %s)", index+1, sent.trial.TaskId, sent.trial.Strength, sent.trial.Effort)
		for _, field := range sent.fields {
			if !slices.Contains(known, field) {
				t.Errorf("%s carries %s", name, field)
			}
		}
		if !slices.Contains(sent.fields, "output_config") || body.OutputConfig.Effort != sent.trial.Effort {
			t.Errorf("%s goes out at the effort %q", name, body.OutputConfig.Effort)
		}
		if body.Model != hstr13Version || !body.Stream || body.MaxTokens != hstr13MaxTokens || sent.version != version ||
			!reflect.DeepEqual(body.Thinking, map[string]any{"type": "adaptive"}) || body.ToolChoice.Type != "auto" {
			t.Errorf("%s asks %s at version %q for thinking %v and the tool choice %q", name, body.Model, sent.version, body.Thinking, body.ToolChoice.Type)
		}
		if body.System != self.prompts[sent.trial.Strength].system || slices.Contains(sent.offered, "context_edit") || !slices.Contains(sent.offered, "read") {
			t.Errorf("%s has another strength's prompt or the wrong tools %v", name, sent.offered)
		}
		if weak := sent.trial.Strength == harnessbench.StrengthWeak; slices.Contains(sent.offered, search) != weak || (len(sent.deferred) != 0) != weak {
			t.Errorf("%s offers the tool search over %d deferred tools", name, len(sent.deferred))
		}
		if index == 0 || requests[index-1].run != sent.run {
			if len(body.Messages) != 1 {
				t.Errorf("%s opens its run with %d messages", name, len(body.Messages))
			}
			continue
		}
		before := requests[index-1]
		count := len(before.body.Messages)
		if len(body.Messages) != count+2 || !reflect.DeepEqual(body.Messages[:count], before.body.Messages) {
			t.Errorf("%s does not begin with the %d messages before it", name, count)
			continue
		}
		if answer := body.Messages[count]; answer.Role != "assistant" || !reflect.DeepEqual(answer.Content, before.answer) || body.Messages[count+1].Role != "user" {
			t.Errorf("%s sends back %v, and the API said %v", name, answer.Content, before.answer)
		}
	}
}

// What the fake's silence is worth: the last run's own request, changed in one way the API does not take, is refused,
// and unchanged or at another effort it is not.
func (self *hstr13Bench) checkRefusals(ctx context.Context) {
	t := self.t
	t.Helper()
	trial := self.trial(self.stage.TaskIds()[0], harnessbench.StrengthWeak, "high", harnessbench.RunLimit{BudgetNanoUsd: hstr14Dollar})
	if _, err := self.run(ctx, trial, hstr13Script{calls: 2, answer: hstr13Done, result: 64}); err != nil {
		t.Fatal(err)
	}
	wire, header := self.api.wire, self.api.header
	if refused := self.api.refused; len(refused) != 1 || !strings.Contains(refused[0], hstr13Edited) {
		t.Errorf("the API refused %q, want the broken probe's request alone", refused)
	}
	block := func(body map[string]any, message, index int) map[string]any {
		return body["messages"].([]any)[message].(map[string]any)["content"].([]any)[index].(map[string]any)
	}
	set := func(field string, value any) func(body map[string]any) {
		return func(body map[string]any) { body[field] = value }
	}
	for _, trial := range []struct {
		name   string
		change func(body map[string]any)
		want   string
	}{
		{name: "nothing", change: func(map[string]any) {}},
		{name: "the effort", change: set("output_config", map[string]any{"effort": "max"})},
		{name: "a temperature", change: set("temperature", 0.2), want: "temperature"},
		{name: "a top_p", change: set("top_p", 0.9), want: "top_p"},
		{name: "a top_k", change: set("top_k", 40), want: "top_k"},
		{name: "a thinking budget", change: set("thinking", map[string]any{"type": "enabled", "budget_tokens": 4096}), want: "thinking"},
		{name: "disabled thinking", change: set("thinking", map[string]any{"type": "disabled"}), want: "thinking"},
		{name: "any tool forced", change: set("tool_choice", map[string]any{"type": "any"}), want: hstr13Forced},
		{name: "one tool forced", change: set("tool_choice", map[string]any{"type": "tool", "name": "read"}), want: hstr13Forced},
		{name: "another prompt", change: set("system", "You are helpful."), want: hstr13Edited},
		{name: "an edited request", change: func(body map[string]any) { block(body, 0, 0)["text"] = "Count the lids." }, want: hstr13Edited},
		{name: "an edited result", change: func(body map[string]any) { block(body, 2, 0)["content"] = "cleared" }, want: hstr13Edited},
		{name: "changed thinking", change: func(body map[string]any) { block(body, 1, 0)["thinking"] = "Skip it." }, want: hstr13Edited},
		{name: "dropped thinking", change: func(body map[string]any) {
			message := body["messages"].([]any)[1].(map[string]any)
			message["content"] = message["content"].([]any)[1:]
		}, want: hstr13Edited},
	} {
		body := map[string]any{}
		if err := json.Unmarshal(wire, &body); err != nil {
			t.Fatal(err)
		}
		trial.change(body)
		changed, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		response, err := self.post(ctx, changed, header)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		failure := struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}{}
		if trial.want == "" {
			if response.StatusCode != http.StatusOK {
				t.Errorf("with %s changed the API answers %d: %s", trial.name, response.StatusCode, answer)
			}
			continue
		}
		if err := json.Unmarshal(answer, &failure); err != nil || response.StatusCode != http.StatusBadRequest || !strings.Contains(failure.Error.Message, trial.want) {
			t.Errorf("with %s the API answers %d %q", trial.name, response.StatusCode, failure.Error.Message)
		}
	}
}

// Holds: no catalog of a person's lists the baseline, and no name reaches its route from their device.
func runHstr13Person(t *testing.T, qualification *userPlanQualification, closing *caseClose, bench *hstr13Bench) {
	executable := buildUserGatewayUr(t)
	measured := len(bench.api.requests(0))
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		unchanged := func(*sidecar.ComputePolicyDirectModel) {}
		world.publishUserModel10(t, ctx, map[string]func(model *sidecar.ComputePolicyDirectModel){userModel10Strong: unchanged, userModel10Near: unchanged, userModel10Weak: unchanged})
		plans := newUserPlanWorld(t, ctx, world)
		laptop := plans.enrollAlone(t, ctx, "sam-baseline", 1, nil).devices[0]
		world.paidLot(ctx, laptop.Sidecar().Identity().NetworkId, directFixtureFunding)
		terminal, app, served := laptop.terminal(t, ctx, executable), laptop.app(t, ctx), "engy-"+userModel10Weak+"-off"
		hearCaseApp(t, app)
		acknowledgeUserModel9(t, ctx, terminal)
		qualification.at(t, ctx, plans, 0, laptop)
		const private = "HSTR-13 private question"
		question := "Count the jars. " + closing.currentCapture().CanaryText(private)
		closing.settings.Privacy.UnshownKindReasons[private] = "a bare call of a model has no screen, and its answer does not repeat the question"

		raw, err := app.Models().Catalog()
		if err != nil {
			t.Fatal(err)
		}
		listing := &sidecar.InferModelsListing{}
		if err := json.Unmarshal([]byte(raw), listing); err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, entry := range listing.Entries {
			names = append(names, entry.Name)
		}
		listed := terminal.planRun(t, ctx, "models")
		if !slices.Contains(names, served) || !strings.Contains(listed, served) {
			t.Fatalf("Sam's catalog lacks %s: %v\n%s", served, names, listed)
		}
		for _, name := range append(names, listed) {
			if shown := strings.ToLower(name); strings.Contains(shown, "opus") || strings.Contains(shown, "anthropic-") {
				t.Errorf("Sam's catalog lists the baseline: %s", name)
			}
		}
		shown := terminal.planRun(t, ctx, "models", "show", served)
		if !strings.Contains(shown, served) {
			t.Errorf("ur models show %s:\n%s", served, shown)
		}
		closing.Screens().Showed("laptop", "ur models", listed)
		closing.Screens().Showed("laptop", "ur models show", shown)
		closing.Screens().Says("laptop", "ur models show", served)
		world.provider.Script(directFixtureTurn())
		if answer, err := laptop.ask(ctx, served, question); err != nil || answer != directFixtureAnswer {
			t.Fatalf("%s answers Sam %q, %v", served, answer, err)
		}
		calls := len(world.provider.Calls())
		for _, name := range []string{hstr13Name + "-high", hstr13Name + "-low", "anthropic-" + hstr13Version + "-high", "engy-" + hstr13Version + "-high"} {
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "models", "show", name))
			if err == nil {
				t.Errorf("ur models show %s:\n%s", name, output)
			}
			if answer, err := laptop.ask(ctx, name, question); err == nil || answer != "" {
				t.Errorf("%s answers Sam %q, %v", name, answer, err)
			}
		}
		if called := len(world.provider.Calls()); called != calls || len(bench.api.requests(0)) != measured {
			t.Errorf("Sam's calls of the baseline reached a provider %d times and the bench's route %d times", called-calls, len(bench.api.requests(0))-measured)
		}
		closing.finish(ctx, t)
		if !t.Failed() {
			qualification.complete()
		}
	})
}
