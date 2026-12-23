//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What REC-1 to REC-4 need of the recorded harness beside user_fl_harness_process_test.go: a session that is resumed or
// forked, the harness's own file and page tools, its permission prompt on a tool of ur's, and how long each hook held the
// session up. Each event has the fields the vendor's own release sends.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// How the session starts, as SessionStart names it: startup where unset, resume, or fork, which takes its history
	// from the session userRecHarnessParentEnv names.
	userRecHarnessSourceEnv = "UR_REC_HARNESS_SOURCE"
	userRecHarnessParentEnv = "UR_REC_HARNESS_PARENT"

	userRecSourceStartup = "startup"
	userRecSourceResume  = "resume"
	userRecSourceFork    = "fork"
)

// One hook as the session waited for it.
type userRecHook struct {
	Event string `json:"event"`
	// The time from the shell's start to its end, in milliseconds.
	TookMillis int64 `json:"took_millis"`
}

// What ur's MCP server gives a harness at its handshake, before any call of its own.
type userRecServer struct {
	Instructions string   `json:"instructions"`
	Tools        []string `json:"tools"`
}

// Opens the session's local transcript and answers what SessionStart names as its source. A new session's is empty, a
// resumed one goes on where it stood, and a fork starts from its parent's under an id of its own.
func (self *userFlHarness) openTranscript() (string, error) {
	source := os.Getenv(userRecHarnessSourceEnv)
	switch source {
	case "":
		return userRecSourceStartup, os.WriteFile(self.transcript, nil, 0o600)
	case userRecSourceResume:
		_, err := os.Stat(self.transcript)
		return source, err
	case userRecSourceFork:
		history, err := os.ReadFile(userFlTranscriptPath(self.home, self.binary, os.Getenv(userRecHarnessParentEnv)))
		if err != nil {
			return "", err
		}
		return source, os.WriteFile(self.transcript, history, 0o600)
	}
	return "", fmt.Errorf("no session starts from %q", source)
}

// Runs one of the calls named here, and hands any other on.
func (self *userFlHarness) serveRecord(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	argument := func(name string) string {
		text, _ := call.Args[name].(string)
		return text
	}
	switch call.Op {
	case "write":
		// the harness's Write tool, on a path of the project
		path, content := filepath.Join(self.project, argument("path")), argument("content")
		return self.ownTool(ctx, "Write", map[string]any{"file_path": path, "content": content}, reply, func() (string, any, error) {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return "", nil, err
			}
			return "The file " + path + " has been updated successfully.", map[string]any{"type": "update", "filePath": path, "content": content},
				os.WriteFile(path, []byte(content), 0o644)
		})
	case "fetch":
		// the harness's WebFetch tool, whose request is its own
		address := argument("url")
		return self.ownTool(ctx, "WebFetch", map[string]any{"url": address, "prompt": call.Text}, reply, func() (string, any, error) {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
			if err != nil {
				return "", nil, err
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				return "", nil, err
			}
			defer response.Body.Close()
			page, err := io.ReadAll(response.Body)
			if err == nil && response.StatusCode != http.StatusOK {
				err = fmt.Errorf("the page answered %s", response.Status)
			}
			reply.Output = string(page)
			return string(page), map[string]any{"url": address, "code": response.StatusCode, "codeText": http.StatusText(response.StatusCode),
				"bytes": len(page), "result": string(page)}, err
		})
	case "load":
		// the model loads one of the harness's skills by its name, whose text then stands in its context
		return self.ownTool(ctx, "Skill", map[string]any{"skill": call.Text}, reply, func() (string, any, error) {
			text, err := os.ReadFile(filepath.Join(self.skills(), call.Text, "SKILL.md"))
			reply.Output = string(text)
			return reply.Output, map[string]any{"success": err == nil, "commandName": call.Text}, err
		})
	case "server":
		// what ur's server told the harness as it connected: its instructions and its tools
		told := &userRecServer{Instructions: self.relay.InitializeResult().Instructions}
		for tool, err := range self.relay.Tools(ctx, &mcpclient.ListToolsParams{}) {
			if err != nil {
				return err
			}
			told.Tools = append(told.Tools, tool.Name)
		}
		var err error
		reply.Result, err = json.Marshal(told)
		return err
	case "prompted":
		return self.prompted(ctx, call, reply)
	case "hooks":
		reply.Hooks, self.hooked = self.hooked, nil
		return nil
	}
	return self.serveSkills(ctx, call, reply)
}

// The recorded model uses a tool of the harness's own: the hook before it, the act, and the hook after it.
func (self *userFlHarness) ownTool(ctx context.Context, name string, args map[string]any, reply *userFlHarnessReply,
	act func() (text string, response any, err error)) error {
	self.calls++
	callId := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls)
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: name, args: args}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": name, "tool_use_id": callId, "tool_input": args}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %s: %s", name, printed))
	}
	text, response, err := act()
	if err != nil {
		return fmt.Errorf("the session's %s: %w", name, err)
	}
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "result", callId: callId, text: text}); err != nil {
		return err
	}
	fields["tool_response"] = response
	if _, err := self.hook(ctx, "PostToolUse", fields); err != nil {
		return err
	}
	return self.ask(ctx, reply)
}

// The recorded model calls a tool of ur's that the person's settings do not allow yet, so the session asks them. Their
// choice is the call's text, allow or deny, unless the hook answered first.
func (self *userFlHarness) prompted(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	self.calls++
	if call.Args == nil {
		// see tool
		call.Args = map[string]any{}
	}
	name := "mcp__ur__" + call.Tool
	asked := map[string]any{"tool_name": name, "tool_input": call.Args}
	if self.binary == userFlClaude {
		asked["permission_suggestions"] = []any{map[string]any{"type": "addRules", "behavior": "allow", "destination": "localSettings",
			"rules": []any{map[string]any{"toolName": name}}}}
	}
	callId := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls)
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: name, args: call.Args}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": name, "tool_use_id": callId, "tool_input": call.Args}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %s: %s", name, printed))
	}
	printed, err := self.hook(ctx, "PermissionRequest", asked)
	if err != nil {
		return err
	}
	reply.Decision = call.Text
	if printed != "" {
		var answer struct {
			Output struct {
				Decision struct {
					Behavior string `json:"behavior"`
				} `json:"decision"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal([]byte(printed), &answer); err != nil || answer.Output.Decision.Behavior == "" {
			return fmt.Errorf("the PermissionRequest hook answered no decision: %s", printed)
		}
		reply.Decision = answer.Output.Decision.Behavior
	}
	block := userFlHarnessBlock{role: "user", kind: "result", callId: callId}
	switch reply.Decision {
	case "allow":
		result, err := self.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: call.Tool, Arguments: call.Args})
		if err != nil {
			reply.Refusal, block.text, block.failed = err.Error(), err.Error(), true
			break
		}
		if reply.Result, err = json.Marshal(result); err != nil {
			return err
		}
		block.text, block.failed = string(reply.Result), result.IsError
	case "deny":
		block.text, block.failed = "The user doesn't want to proceed with this tool use. The tool use was rejected.", true
	default:
		return fmt.Errorf("the dialog has no choice %q", reply.Decision)
	}
	if err := self.keep(block); err != nil {
		return err
	}
	if !block.failed {
		fields["tool_response"] = block.text
		if _, err := self.hook(ctx, "PostToolUse", fields); err != nil {
			return err
		}
	}
	return self.ask(ctx, reply)
}
