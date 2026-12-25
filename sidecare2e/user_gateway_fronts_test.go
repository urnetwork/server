//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What Claude Code and the Chat Completions harnesses send through the gateway
// in the GATE cases, and how they read what comes back. Codex's Responses are
// in user_gateway_desk_test.go.
package sidecare2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const (
	// The block Claude Code puts first in its system text: its version and a made-up conversation fingerprint.
	userGateAttribution = "x-anthropic-billing-header: cc_version=2.1.330.f1c; cc_entrypoint=cli;"
	userGateClaudeRole  = "Work in Dana's folder as her coding agent."
)

// A Messages request as Claude Code sends it for a model id it does not know.
type userGateMessage struct {
	model  string
	prompt string
	image  string
	tools  []string
	// Claude Code's own WebSearch, Anthropic's hosted tool, listed too.
	hosted bool
	// The turns after the prompt: tool calls, their results, later words.
	turns []any
	// The session its header names.
	session string
	// A count_tokens request, which holds no max_tokens and does not stream.
	count bool
}

// The order that has Claude Code's process send this message with its own system text and markers.
func (self *userGateMessage) order(t testing.TB) *userGateHarnessOrder {
	t.Helper()
	content := []any{map[string]any{"type": "text", "text": self.prompt}}
	if self.image != "" {
		content = append(content, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": self.image}})
	}
	body := map[string]any{
		"model": self.model,
		"system": []any{
			map[string]any{"type": "text", "text": userGateAttribution},
			map[string]any{"type": "text", "text": userGateClaudeRole, "cache_control": map[string]any{"type": "ephemeral"}},
		},
		"messages": append([]any{map[string]any{"role": "user", "content": content}}, self.turns...),
		"thinking": map[string]any{"type": "adaptive"},
		"metadata": map[string]any{"user_id": "fixture-user"},
	}
	tools := []any{}
	for _, name := range self.tools {
		tools = append(tools, map[string]any{"name": name, "description": "Run it.", "input_schema": map[string]any{"type": "object"}})
	}
	if self.hosted {
		tools = append(tools, map[string]any{"type": "web_search_20250305", "name": "web_search", "max_uses": 8})
	}
	if 0 < len(tools) {
		body["tools"] = tools
	}
	path := "/v1/messages?beta=true"
	if self.count {
		path = "/v1/messages/count_tokens?beta=true"
	} else {
		body["max_tokens"], body["stream"] = 1024, true
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	header := map[string]string{"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "claude-code-20250219", "User-Agent": "claude-cli/2.1.330 (external, cli)"}
	if self.session != "" {
		header["X-Claude-Code-Session-Id"] = self.session
	}
	return &userGateHarnessOrder{Path: path, Header: header, Body: string(data)}
}

// A completed Messages stream, as Claude Code assembles it.
type userGateMessageAnswer struct {
	id, model, text, stopReason string
	inputTokens, outputTokens   int64
	calls                       []*userGateMessageCall
	pingCount                   int
}

type userGateMessageCall struct {
	id, name, input string
}

// The answer as Claude Code sends it back, with what each of its tools gave, in order.
func (self *userGateMessageAnswer) turns(results ...string) []any {
	said, gave := []any{}, []any{}
	if self.text != "" {
		said = append(said, map[string]any{"type": "text", "text": self.text})
	}
	for index, call := range self.calls {
		said = append(said, map[string]any{"type": "tool_use", "id": call.id, "name": call.name, "input": json.RawMessage(call.input)})
		gave = append(gave, map[string]any{"type": "tool_result", "tool_use_id": call.id, "content": results[index]})
	}
	return []any{map[string]any{"role": "assistant", "content": said}, map[string]any{"role": "user", "content": gave}}
}

// Reads a whole stream by its events, in the order Claude Code requires them.
func (self *userGateHarnessReply) message(t testing.TB) *userGateMessageAnswer {
	t.Helper()
	if self.Error != "" || self.Status != http.StatusOK {
		t.Fatalf("Claude Code's call came to HTTP %d, %s: %s", self.Status, self.Error, self.Body)
	}
	answer := &userGateMessageAnswer{}
	open, stopped := -1, false
	var current *userGateMessageCall
	for _, line := range strings.Split(self.Body, "\n") {
		data, found := strings.CutPrefix(line, "data: ")
		if !found {
			continue
		}
		var event struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message struct {
				Id    string `json:"id"`
				Model string `json:"model"`
			} `json:"message"`
			ContentBlock struct {
				Type string `json:"type"`
				Id   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJson string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("read a Messages event: %v: %s", err, data)
		}
		if stopped || answer.id == "" && event.Type != "message_start" && event.Type != "ping" {
			t.Fatalf("a %s event came outside its message", event.Type)
		}
		switch event.Type {
		case "message_start":
			answer.id, answer.model = event.Message.Id, event.Message.Model
		case "ping":
			answer.pingCount++
		case "content_block_start":
			if 0 <= open {
				t.Fatalf("block %d began inside block %d", event.Index, open)
			}
			open, current = event.Index, nil
			if event.ContentBlock.Type == "tool_use" {
				current = &userGateMessageCall{id: event.ContentBlock.Id, name: event.ContentBlock.Name}
				answer.calls = append(answer.calls, current)
			}
		case "content_block_delta":
			if open != event.Index {
				t.Fatalf("a delta names block %d while %d is open", event.Index, open)
			}
			answer.text += event.Delta.Text
			if current != nil {
				current.input += event.Delta.PartialJson
			}
		case "content_block_stop":
			open = -1
		case "message_delta":
			answer.stopReason = event.Delta.StopReason
			answer.inputTokens, answer.outputTokens = event.Usage.InputTokens, event.Usage.OutputTokens
		case "message_stop":
			stopped = true
		case "error":
			t.Fatalf("Claude Code's stream failed: %s", data)
		}
	}
	if !stopped || answer.id == "" || 0 <= open {
		t.Fatalf("Claude Code's stream did not complete: %s", self.Body)
	}
	return answer
}

// A Chat Completions request as OpenCode sends it.
func userGateChatOrder(t testing.TB, model, prompt string) *userGateHarnessOrder {
	t.Helper()
	data, err := json.Marshal(map[string]any{"model": model, "stream": true, "stream_options": map[string]any{"include_usage": true},
		"messages": []any{map[string]any{"role": "system", "content": "Work in Dana's folder."}, map[string]any{"role": "user", "content": prompt}}})
	if err != nil {
		t.Fatal(err)
	}
	return &userGateHarnessOrder{Path: "/v1/chat/completions", Body: string(data)}
}

// Reads a whole Chat Completions stream: its id and text.
func (self *userGateHarnessReply) chat(t testing.TB) *userGateResponseAnswer {
	t.Helper()
	if self.Error != "" || self.Status != http.StatusOK || !strings.Contains(self.Body, "data: [DONE]") {
		t.Fatalf("OpenCode's call came to HTTP %d, %s: %s", self.Status, self.Error, self.Body)
	}
	answer, finish := &userGateResponseAnswer{}, ""
	for _, line := range strings.Split(self.Body, "\n") {
		data, found := strings.CutPrefix(line, "data: ")
		if !found || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Id      string `json:"id"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil || chunk.Error != nil {
			t.Fatalf("read a Chat Completions chunk: %v: %s", err, data)
		}
		answer.id = chunk.Id
		for _, choice := range chunk.Choices {
			answer.text += choice.Delta.Content
			finish += choice.FinishReason
		}
	}
	if finish != "stop" || answer.id == "" {
		t.Fatalf("OpenCode's stream did not complete: %s", self.Body)
	}
	return answer
}
