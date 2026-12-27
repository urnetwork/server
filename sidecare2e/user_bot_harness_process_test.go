//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a task from another device needs of the recorded harness beside
// user_fl_harness_process_test.go: a shell command that stops at a permission
// prompt, a turn the plan's limit ends, and Claude Code's channels preview.
// Each event has the fields the vendor's own release sends.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	userBot6ChannelFlag   = "--dangerously-load-development-channels"
	userBot6ChannelServer = "server:ur"
	userBot6ChannelMethod = "notifications/claude/channel"
	// What Claude Code says in the session once its plan's limit ends a turn.
	userBot6LimitText = "You've hit your session limit, which resets at 3pm (UTC)."
)

// One shell command at its permission prompt. The dialog stands in the session
// while the hook waits for an answer from elsewhere.
type userBot6Guarded struct {
	callId   string
	command  string
	fields   map[string]any
	answered chan *userBot6HookAnswer
	// The hook's own answer once read. Silence leaves the prompt to the dialog.
	answer *userBot6HookAnswer
}

// What a hook's process printed, and how it ended.
type userBot6HookAnswer struct {
	printed string
	err     error
}

// The model asks to run a command its settings don't allow, and the harness
// goes on drawing its dialog.
func (self *userFlHarness) guard(ctx context.Context, call *userFlHarnessCall) error {
	if self.guarded != nil {
		return errors.New("a command waits at its prompt already")
	}
	self.calls++
	callId, args := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls), map[string]any{"command": call.Text}
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: "Bash", args: args}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": "Bash", "tool_use_id": callId, "tool_input": args}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %q: %s", call.Text, printed))
	}
	guarded := &userBot6Guarded{callId: callId, command: call.Text, fields: fields, answered: make(chan *userBot6HookAnswer, 1)}
	self.guarded = guarded
	asked := map[string]any{"tool_name": "Bash", "tool_input": args}
	if self.binary == userFlClaude {
		asked["permission_suggestions"] = []any{map[string]any{"type": "addRules", "behavior": "allow", "destination": "localSettings",
			"rules": []any{map[string]any{"toolName": "Bash", "ruleContent": call.Text}}}}
	}
	go func() {
		printed, err := self.hook(ctx, "PermissionRequest", asked)
		guarded.answered <- &userBot6HookAnswer{printed: printed, err: err}
	}()
	return nil
}

// Waits for the hook, then for the person at the session, whose choice is the
// call's text: allow, deny, or nothing yet.
func (self *userFlHarness) answerGuarded(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	guarded := self.guarded
	if guarded == nil {
		return errors.New("no command waits at a prompt")
	}
	if guarded.answer == nil {
		select {
		case guarded.answer = <-guarded.answered:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if guarded.answer.err != nil {
		return guarded.answer.err
	}
	decision := call.Text
	if printed := guarded.answer.printed; printed != "" {
		var answer struct {
			Output struct {
				Event    string         `json:"hookEventName"`
				Decision map[string]any `json:"decision"`
			} `json:"hookSpecificOutput"`
		}
		err := json.Unmarshal([]byte(printed), &answer)
		behavior, _ := answer.Output.Decision["behavior"].(string)
		// a decision for this one call has nothing but its behavior: a rule or a mode beside it would stand for the next
		if err != nil || answer.Output.Event != "PermissionRequest" || behavior != "allow" && behavior != "deny" || len(answer.Output.Decision) != 1 {
			return fmt.Errorf("the PermissionRequest hook answered more than one call's decision: %s", printed)
		}
		if decision != "" {
			return fmt.Errorf("the prompt was answered %s before the person at the session chose", behavior)
		}
		decision = behavior
	}
	switch decision {
	case "":
		reply.Waiting = true
		return nil
	case "allow":
		self.guarded, reply.Decision = nil, decision
		return self.runShell(ctx, guarded.callId, guarded.command, guarded.fields, reply)
	case "deny":
		self.guarded, reply.Decision = nil, decision
		if err := self.keep(userFlHarnessBlock{role: "user", kind: "result", callId: guarded.callId, failed: true,
			text: "The user doesn't want to proceed with this tool use. The tool use was rejected."}); err != nil {
			return err
		}
		return self.ask(ctx, reply)
	}
	return fmt.Errorf("the dialog has no choice %q", decision)
}

// The plan's limit ends the turn: Claude Code says so in the session and
// raises StopFailure in Stop's place, whose output it ignores.
func (self *userFlHarness) limit(ctx context.Context) error {
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "message", text: userBot6LimitText}); err != nil {
		return err
	}
	printed, err := self.hook(ctx, "StopFailure", map[string]any{"error": "rate_limit", "error_details": "429 Too Many Requests",
		"last_assistant_message": userBot6LimitText})
	self.stopActive = false
	if err == nil && printed != "" {
		err = fmt.Errorf("the StopFailure hook printed %s", printed)
	}
	return err
}

// The session's relay as the person started it: with ur's channel named, the
// client says so as it connects and reads what the server pushes.
func (self *userFlHarness) channel(args []string, transport mcpclient.Transport) (*mcpclient.ClientOptions, mcpclient.Transport) {
	index := slices.Index(args, userBot6ChannelFlag)
	if self.binary != userFlClaude || index < 0 || len(args) <= index+1 || args[index+1] != userBot6ChannelServer {
		return nil, transport
	}
	self.pushed = make(chan string, 8)
	return &mcpclient.ClientOptions{Capabilities: &mcpclient.ClientCapabilities{
		Experimental: map[string]any{"claude/channel": map[string]any{"server": "ur"}},
	}}, &userBot6ChannelTransport{Transport: transport, pushed: self.pushed}
}

// A transport that hands the channel's notifications to the session, which a
// client that never heard of the preview would refuse.
type userBot6ChannelTransport struct {
	mcpclient.Transport
	pushed chan string
}

// Connects as the harness does, with the channel's pushes taken out of what the client reads.
func (self *userBot6ChannelTransport) Connect(ctx context.Context) (mcpclient.Connection, error) {
	connection, err := self.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &userBot6ChannelConnection{Connection: connection, pushed: self.pushed}, nil
}

// A connection that hands the channel's pushes to the case, since the client knows no such message.
type userBot6ChannelConnection struct {
	mcpclient.Connection
	pushed chan string
}

// The next message that is no push. A push without text fails the read.
func (self *userBot6ChannelConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		message, err := self.Connection.Read(ctx)
		request, ok := message.(*jsonrpc.Request)
		if err != nil || !ok || request.Method != userBot6ChannelMethod {
			return message, err
		}
		var params struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(request.Params, &params); err != nil || params.Content == "" {
			return nil, fmt.Errorf("the channel pushed no text: %s", request.Params)
		}
		select {
		case self.pushed <- params.Content:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// The next message from the channel, which opens a turn of the idle session.
func (self *userFlHarness) takePushed(ctx context.Context, reply *userFlHarnessReply) error {
	if self.pushed == nil {
		return errors.New("the session was started without ur's channel")
	}
	ctx, cancel := context.WithTimeout(ctx, userFlServerTimeout)
	defer cancel()
	select {
	case reply.Task = <-self.pushed:
	case <-ctx.Done():
		return fmt.Errorf("nothing came through the channel: %w", ctx.Err())
	}
	self.stopActive = false
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: reply.Task}); err != nil {
		return err
	}
	return self.ask(ctx, reply)
}
