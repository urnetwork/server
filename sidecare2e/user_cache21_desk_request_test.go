//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What the CACHE cases read of a request its provider received, on each of the three APIs, as the bytes it was sent in.
package sidecare2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A model as a run reaches it: its API, its names at two efforts, its provider's cache and that provider's script.
type cache21DeskRoute struct {
	// Dana's own plan. Only her choice puts an agent on it, so a run there launches no helper on it (QD-2035).
	personal  bool
	api       sidecar.InferApiForm
	part      string
	low, high string
	// What its record names the route its calls take.
	recorded string
	// Micro-USD per million tokens of input; none on a plan.
	inputPrice int64
	cache      *computetest.FakePrefixCache
	script     func(answers ...*cache21DeskAnswer) error
	remaining  func() int
}

// What a conversation's message or item says of a change of effort in it, where it is one.
func (self *cache21DeskRoute) effortChange(t testing.TB, raw json.RawMessage) (string, bool) {
	t.Helper()
	var item struct {
		Type      string `json:"type"`
		Role      string `json:"role"`
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	switch {
	case self.api == sidecar.InferApiResponses && item.Type == "configuration_update":
		return item.Reasoning.Effort, true
	case self.api == sidecar.InferApiMessages && item.Role == "system":
		return string(item.Content), true
	}
	return "", false
}

// One request as its provider received it.
type cache21DeskRequest struct {
	record *computetest.FakePrefixCacheRecord
	// The top-level members, each as sent.
	members map[string]json.RawMessage
	// Its input items on Responses, else its messages, each as sent.
	input []json.RawMessage
}

// The members and the conversation of each request.
func cache21DeskRequests(t testing.TB, records []*computetest.FakePrefixCacheRecord) []*cache21DeskRequest {
	t.Helper()
	requests := make([]*cache21DeskRequest, 0, len(records))
	for i, record := range records {
		request := &cache21DeskRequest{record: record}
		if err := json.Unmarshal(record.Body, &request.members); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		conversation, ok := request.members["input"]
		if !ok {
			conversation = request.members["messages"]
		}
		if err := json.Unmarshal(conversation, &request.input); err != nil || len(request.input) == 0 {
			t.Fatalf("request %d holds no conversation: %v", i+1, err)
		}
		requests = append(requests, request)
	}
	return requests
}

// The members every request of one run sends alike, its settings and tools among them.
func (self *cache21DeskRequest) fixed() map[string]json.RawMessage {
	fixed := maps.Clone(self.members)
	for _, name := range userCache21Moving {
		delete(fixed, name)
	}
	return fixed
}

// The settings no run sends, so a provider's own default stands for each and nothing can change it mid-run: a service
// tier, an output schema, a verbosity, parallel tool calls and how images are read. Answers those the request holds.
func (self *cache21DeskRequest) unsent(t testing.TB) []string {
	t.Helper()
	held := []string{}
	for _, name := range []string{"service_tier", "response_format", "output_format", "text", "verbosity", "parallel_tool_calls", "modalities", "media_resolution"} {
		if _, ok := self.members[name]; ok {
			held = append(held, name)
		}
	}
	var config map[string]json.RawMessage
	if raw, ok := self.members["output_config"]; ok {
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := config["format"]; ok {
		held = append(held, "output_config.format")
	}
	var choice map[string]json.RawMessage
	if json.Unmarshal(self.members["tool_choice"], &choice) == nil {
		if _, ok := choice["disable_parallel_tool_use"]; ok {
			held = append(held, "tool_choice.disable_parallel_tool_use")
		}
	}
	return held
}

// The role and text of the first message, which holds the head on Responses and Chat Completions.
func (self *cache21DeskRequest) head(t testing.TB) (string, string) {
	t.Helper()
	var head struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(self.input[0], &head); err != nil {
		t.Fatal(err)
	}
	text := ""
	if json.Unmarshal(head.Content, &text) == nil {
		return head.Role, text
	}
	// The same message as content parts.
	parts := []struct {
		Text string `json:"text"`
	}{}
	if err := json.Unmarshal(head.Content, &parts); err != nil || len(parts) == 0 {
		t.Fatalf("the first input item is no text message: %v", err)
	}
	for _, part := range parts {
		text += part.Text
	}
	return head.Role, text
}

// The tokens of the part of the request every agent of its run shares, as cache counts them and without a marker's
// bytes: the system text, and the tools where they come before it.
func (self *cache21DeskRequest) headTokens(cache *computetest.FakePrefixCache) int64 {
	settings, head := cache.Settings(), 0
	if settings.Form == computetest.FakePrefixCacheChatCompletions {
		head = len(self.input[0])
	} else {
		var tools []json.RawMessage
		if json.Unmarshal(self.members["tools"], &tools) == nil {
			for _, tool := range tools {
				head += len(tool)
			}
		}
		if settings.Form == computetest.FakePrefixCacheResponses {
			head += len(self.input[0])
		} else {
			var system []struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(self.members["system"], &system) == nil {
				for _, block := range system {
					head += len(block.Text)
				}
			}
		}
	}
	return int64(head / settings.TokenByteCount)
}

// The input map of each tool call in the conversation, by the call's id, as sent.
func (self *cache21DeskRequest) arguments(t testing.TB) map[string]string {
	t.Helper()
	arguments := map[string]string{}
	for _, raw := range self.input {
		var item struct {
			Type      string `json:"type"`
			CallId    string `json:"call_id"`
			Arguments string `json:"arguments"`
			ToolCalls []struct {
				Id       string `json:"id"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		if item.Type == "function_call" {
			arguments[item.CallId] = item.Arguments
		}
		for _, call := range item.ToolCalls {
			arguments[call.Id] = call.Function.Arguments
		}
		blocks := []struct {
			Type  string          `json:"type"`
			Id    string          `json:"id"`
			Input json.RawMessage `json:"input"`
		}{}
		if json.Unmarshal(item.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type == "tool_use" {
				arguments[block.Id] = string(block.Input)
			}
		}
	}
	return arguments
}

// The text of the result of callId in a Chat Completions request.
func cache21DeskToolResult(body []byte, callId string) (string, error) {
	var request struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallId string `json:"tool_call_id"`
			Content    string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return "", err
	}
	for _, message := range request.Messages {
		if message.Role == "tool" && message.ToolCallId == callId {
			return message.Content, nil
		}
	}
	return "", fmt.Errorf("the request holds no result of %s", callId)
}

// Holds a request to the one before it: every byte of that one leads it, read from the provider's cache, its settings
// and tools are the same, and it holds added more messages. Answers how many tokens it grew by.
func checkCache21DeskAppended(t testing.TB, cache *computetest.FakePrefixCache, before, after *cache21DeskRequest, added int) int64 {
	t.Helper()
	if len(after.input) != len(before.input)+added {
		t.Fatalf("a request of %d messages followed one of %d", len(after.input), len(before.input))
	}
	for i, message := range before.input {
		if !bytes.Equal(message, after.input[i]) {
			t.Fatalf("message %d changed after it was sent", i+1)
		}
	}
	if !reflect.DeepEqual(before.fixed(), after.fixed()) {
		t.Fatal("the run's settings or tools changed after they were sent")
	}
	settings := cache.Settings()
	whole := int64(len(before.record.Prefix)) / int64(settings.TokenByteCount)
	if !bytes.HasPrefix(after.record.Prefix, before.record.Prefix) || after.record.Usage.ReadTokenCount < whole-whole%settings.StepTokenCount {
		t.Fatalf("a request read %d tokens of the %d before it", after.record.Usage.ReadTokenCount, whole)
	}
	return after.record.Usage.InputTokenCount - before.record.Usage.InputTokenCount
}
