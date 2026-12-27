//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A turn the recorded Claude Code reads as a stream, as the vendor's own does, and what it does when the connection
// breaks under it (ATTACH-3):
//
//	stream  types a turn, and reads the answer up to its first words
//	resume  loses that connection. Claude Code sends the same bytes again where its settings turn its non-streaming
//	        fallback off, and otherwise asks for the whole answer without a stream. Reads up to the first words again
//	rest    reads the answer to its end, runs the tools it calls, each once, and streams the turns that follow
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// The setting that makes Claude Code resend a broken stream as it was (DESIGN-COMPUTE section 8.8).
	attachFallbackSetting = "CLAUDE_CODE_DISABLE_NONSTREAMING_FALLBACK"
	// The turns one prompt may take before the recorded session is taken for one that never ends.
	attachStreamTurnMax = 8
)

// One streamed answer as far as the session has read it.
type attachStream struct {
	// the request's bytes, which a resend repeats
	body     []byte
	cancel   context.CancelFunc
	response *http.Response
	reader   *bufio.Reader
	id       string
	text     string
	// the tools it calls, in order, their input as written so far
	calls  []*attachStreamCall
	stop   string
	starts int
}

// One tool call of a stream, its arguments as they arrive.
type attachStreamCall struct {
	Id    string `json:"id"`
	Name  string `json:"name"`
	input strings.Builder
}

// One event of the Messages API's stream, with the fields a session reads.
type attachStreamEvent struct {
	Type    string `json:"type"`
	Message struct {
		Id string `json:"id"`
	} `json:"message"`
	ContentBlock struct {
		Type string `json:"type"`
		attachStreamCall
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJson string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Error json.RawMessage `json:"error"`
}

// The three ops of the file's header.
func (self *userFlHarness) streamTurn(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	if self.binary != userFlClaude {
		return errors.New("only Claude Code's streams are recorded")
	}
	switch call.Op {
	case "stream":
		self.stopActive = false
		if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: call.Text}); err != nil {
			return err
		}
		printed, err := self.hook(ctx, "UserPromptSubmit", map[string]any{"prompt": call.Text})
		if err != nil {
			return err
		}
		reply.Context = printed
		body, err := self.streamBody(true)
		if err != nil {
			return err
		}
		if self.streaming, err = self.openStream(ctx, body); err != nil {
			return err
		}
	case "resume":
		if self.streaming == nil {
			return errors.New("the session reads no stream")
		}
		body := self.streaming.body
		self.streaming.close()
		resends, err := self.resendsStreams()
		if err != nil {
			return err
		}
		if !resends {
			return self.askWhole(ctx, reply)
		}
		if self.streaming, err = self.openStream(ctx, body); err != nil {
			return err
		}
	case "rest":
		return self.finishStreams(ctx, reply)
	}
	if err := self.streaming.readTo(func(stream *attachStream) bool { return stream.text != "" }); err != nil {
		return err
	}
	reply.Answer = self.streaming.text
	return nil
}

// Whether the settings the session started with turn the non-streaming fallback off.
func (self *userFlHarness) resendsStreams() (bool, error) {
	paths := []string{filepath.Join(self.home, ".claude", "settings.json")}
	if index := slices.Index(os.Args, "--settings"); 0 <= index && index+1 < len(os.Args) {
		paths = append(paths, os.Args[index+1])
	}
	value := os.Getenv(attachFallbackSetting)
	for _, path := range paths {
		var settings struct {
			Env map[string]string `json:"env"`
		}
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &settings)
		}
		if err != nil {
			return false, err
		}
		if set, named := settings.Env[attachFallbackSetting]; named {
			value = set
		}
	}
	return value == "1", nil
}

// The request of the session's next turn, with the one tool the recorded model may call.
func (self *userFlHarness) streamBody(stream bool) ([]byte, error) {
	return json.Marshal(map[string]any{"model": self.model, "max_tokens": 256, "stream": stream, "messages": self.claudeMessages(),
		"tools": []any{map[string]any{"name": "mcp__ur__evs_write", "description": "Write a file.", "input_schema": map[string]any{"type": "object"}}}})
}

// Sends one Messages request and answers its response.
func (self *userFlHarness) sendMessages(ctx context.Context, body []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.apiUrl+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Anthropic-Version", "2023-06-01")
	request.Header.Set("X-Claude-Code-Session-Id", self.sessionId)
	if err := self.authorize(request); err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("the session's model API: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		answered, err := io.ReadAll(response.Body)
		response.Body.Close()
		return nil, errors.Join(fmt.Errorf("the session's model API answered %s: %s", response.Status, answered), err)
	}
	return response, nil
}

// Sends body and answers the stream while it is still open, for a case that cuts it.
func (self *userFlHarness) openStream(ctx context.Context, body []byte) (*attachStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	response, err := self.sendMessages(ctx, body)
	if err != nil {
		cancel()
		return nil, err
	}
	return &attachStream{body: body, cancel: cancel, response: response, reader: bufio.NewReader(response.Body)}, nil
}

// Ends the connection as a network does, whatever is still on it.
func (self *attachStream) close() {
	self.cancel()
	self.response.Body.Close()
}

// Reads events until ready, which must come before the stream ends.
func (self *attachStream) readTo(ready func(stream *attachStream) bool) error {
	for !ready(self) {
		line, err := self.reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("the stream ended after %q: %w", self.text, err)
		}
		data, isData := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !isData {
			continue
		}
		event := &attachStreamEvent{}
		if err := json.Unmarshal([]byte(data), event); err != nil {
			return fmt.Errorf("the stream's event %s: %w", data, err)
		}
		switch event.Type {
		case "message_start":
			self.id = event.Message.Id
			self.starts++
		case "content_block_start":
			if event.ContentBlock.Type == "tool_use" {
				self.calls = append(self.calls, &attachStreamCall{Id: event.ContentBlock.Id, Name: event.ContentBlock.Name})
			}
		case "content_block_delta":
			self.text += event.Delta.Text
			if event.Delta.PartialJson != "" {
				if len(self.calls) == 0 {
					return fmt.Errorf("the stream gives input to no call: %s", data)
				}
				self.calls[len(self.calls)-1].input.WriteString(event.Delta.PartialJson)
			}
		case "message_delta":
			self.stop = event.Delta.StopReason
		case "error":
			return fmt.Errorf("the stream failed: %s", event.Error)
		}
	}
	return nil
}

// The whole answer without a stream, which Claude Code asks for once its stream broke, unless it was told not to.
func (self *userFlHarness) askWhole(ctx context.Context, reply *userFlHarnessReply) error {
	self.streaming = nil
	body, err := self.streamBody(false)
	if err != nil {
		return err
	}
	response, err := self.sendMessages(ctx, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answered, err := io.ReadAll(response.Body)
	reply.Output = string(answered)
	return err
}

// Reads the streamed answer to its end and goes on as its model says, until an answer calls no tool.
func (self *userFlHarness) finishStreams(ctx context.Context, reply *userFlHarnessReply) error {
	for range attachStreamTurnMax {
		stream := self.streaming
		if stream == nil {
			return errors.New("the session reads no stream")
		}
		if err := stream.readTo(func(stream *attachStream) bool { return stream.stop != "" }); err != nil {
			return err
		}
		// the stream's own end is left to the vendor's parser, so the connection closes as it does
		stream.close()
		self.streaming = nil
		if stream.starts != 1 || stream.id == "" {
			return fmt.Errorf("the stream holds %d messages, the last %q", stream.starts, stream.id)
		}
		reply.Answer = stream.text
		if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "message", text: stream.text}); err != nil {
			return err
		}
		if len(stream.calls) == 0 {
			return nil
		}
		for _, called := range stream.calls {
			if err := self.runStreamCall(ctx, called, reply); err != nil {
				return err
			}
		}
		body, err := self.streamBody(true)
		if err != nil {
			return err
		}
		if self.streaming, err = self.openStream(ctx, body); err != nil {
			return err
		}
	}
	return fmt.Errorf("the turn did not end in %d answers", attachStreamTurnMax)
}

// Runs one of ur's tools the streamed answer called, as tool does for a call the test names.
func (self *userFlHarness) runStreamCall(ctx context.Context, called *attachStreamCall, reply *userFlHarnessReply) error {
	args := map[string]any{}
	if err := json.Unmarshal([]byte(called.input.String()), &args); err != nil {
		return fmt.Errorf("the input of %s, %q: %w", called.Name, called.input.String(), err)
	}
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: called.Id, tool: called.Name, args: args}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": called.Name, "tool_use_id": called.Id, "tool_input": args}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %s: %s", called.Name, printed))
	}
	result, err := self.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: strings.TrimPrefix(called.Name, "mcp__ur__"), Arguments: args})
	if err != nil {
		return fmt.Errorf("%s: %w", called.Name, err)
	}
	if reply.Result, err = json.Marshal(result); err != nil {
		return err
	}
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "result", callId: called.Id, text: string(reply.Result), failed: result.IsError}); err != nil {
		return err
	}
	if result.IsError {
		return nil
	}
	fields["tool_response"] = string(reply.Result)
	_, err = self.hook(ctx, "PostToolUse", fields)
	return err
}
