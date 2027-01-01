//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The recorded harnesses of INST-1 to INST-6: this test binary, started again under a harness's name. Each is a process
// of its own that knows nothing of the test: it reads the files its vendor's harness reads, where that harness's own
// variables put them, runs the hooks and the MCP server it finds there and tells on its standard output what it ran.
//
//	claude   ~/.claude/settings.json and ~/.claude.json
//	codex    config.toml and hooks.json in ~/.codex or CODEX_HOME. It runs no hook the person has not trusted in /hooks,
//	         whose answer it keeps in config.toml as Codex does
//	grok     the TUI: config.toml and hooks/*.json in ~/.grok or GROK_HOME, and beside them Claude Code's and Cursor's
//	         files, a server's name in config.toml winning over the same name in theirs
//	Cursor   Grok Build's Agents Window: ~/.cursor's mcp.json and hooks.json
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The recorded harnesses, by the names their programs run under.
const (
	inst1Claude = "claude"
	inst1Codex  = "codex"
	inst1Grok   = "grok"
	inst1Window = "Cursor"

	// Its value is the session's inst1Script.
	inst1SessionEnv = "UR_INST_HARNESS_SESSION"
)

// The program a recorded session runs as, and the client its MCP session names.
var inst1Programs = map[string]*mcpclient.Implementation{
	inst1Claude: {Name: "claude-code", Version: "2.1.40"},
	inst1Codex:  {Name: "codex-mcp-client", Version: "0.150.0"},
	inst1Grok:   {Name: "grok-build", Version: "1.4.0"},
	inst1Window: {Name: "cursor-vscode", Version: "3.2.0"},
}

// What the person and the model do in a session: one turn, with one call of ur's where Tool names one.
type inst1Script struct {
	SessionId string         `json:"session_id"`
	Prompt    string         `json:"prompt,omitempty"`
	Tool      string         `json:"tool,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	// The person leaves the session open after the turn, until its standard input ends. It tells its report as the turn
	// ends, beside the one at its own end.
	Stay bool `json:"stay,omitempty"`
	// Codex alone: the person opens /hooks, trusts what is there now and leaves.
	Trust bool `json:"trust,omitempty"`

	// What the test holds the session's run to beside its prompt and its call: the note the call writes, and the events
	// its hooks tell, nil where the test does not count them.
	note   string
	events []string
}

// One hook command a session ran: the file that named it, on which event, and what it printed.
type inst1HookRun struct {
	File    string `json:"file"`
	Event   string `json:"event"`
	Command string `json:"command"`
	Printed string `json:"printed,omitempty"`
}

// What a session did. Server is the file that gave its MCP server.
type inst1Report struct {
	Error   string          `json:"error,omitempty"`
	Hooks   []*inst1HookRun `json:"hooks,omitempty"`
	Skipped []string        `json:"skipped,omitempty"`
	Server  string          `json:"server,omitempty"`
	Tools   int             `json:"tools,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
}

// A test binary started under a harness's name with a script is that harness, before the testing package reads a flag.
func init() {
	name := filepath.Base(os.Args[0])
	script := os.Getenv(inst1SessionEnv)
	if inst1Programs[name] == nil || script == "" {
		return
	}
	session := &inst1Harness{name: name, home: os.Getenv("HOME"), report: &inst1Report{}}
	err := json.Unmarshal([]byte(script), &session.script)
	if err == nil {
		err = session.run(context.Background())
	}
	if err != nil {
		session.report.Error = err.Error()
	}
	if err := json.NewEncoder(os.Stdout).Encode(session.report); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// One hook a file gives, under the event name its vendor's format uses.
type inst1Hook struct {
	file    string
	event   string
	matcher string
	command string
}

// One session of a recorded harness: what its files gave it and what it has done.
type inst1Harness struct {
	name       string
	home       string
	project    string
	transcript string
	script     inst1Script
	hooks      []*inst1Hook
	server     []string
	report     *inst1Report
}

// The folder a variable moves, or its place in the home.
func (self *inst1Harness) folder(variable string, name string) string {
	if folder := os.Getenv(variable); folder != "" {
		return folder
	}
	return filepath.Join(self.home, name)
}

// Reads the harness's files, then runs the one session.
func (self *inst1Harness) run(ctx context.Context) error {
	var err error
	if self.project, err = os.Getwd(); err != nil {
		return err
	}
	if self.script.Trust {
		return self.trust()
	}
	if err := self.load(); err != nil {
		return err
	}
	folder := map[string]string{inst1Claude: self.folder("CLAUDE_CONFIG_DIR", ".claude"), inst1Codex: self.folder("CODEX_HOME", ".codex"),
		inst1Grok: self.folder("GROK_HOME", ".grok"), inst1Window: filepath.Join(self.home, ".cursor")}[self.name]
	self.transcript = filepath.Join(folder, "sessions", self.script.SessionId+".jsonl")
	if err := os.MkdirAll(filepath.Dir(self.transcript), 0o700); err != nil {
		return err
	}
	if err := self.keep("user", self.script.Prompt); err != nil {
		return err
	}
	if err := self.hook(ctx, "SessionStart", "", map[string]any{"source": "startup", "model": "recorded-model"}); err != nil {
		return err
	}
	relay, err := self.connect(ctx)
	if err != nil {
		return err
	}
	if err := self.hook(ctx, "UserPromptSubmit", "", map[string]any{"prompt": self.script.Prompt}); err != nil {
		return err
	}
	if err := self.hook(ctx, "beforeSubmitPrompt", "", map[string]any{"prompt": self.script.Prompt, "attachments": []any{}}); err != nil {
		return err
	}
	if self.script.Tool != "" {
		if err := self.call(ctx, relay); err != nil {
			return errors.Join(err, relay.Close())
		}
	}
	if self.script.Stay {
		if err := json.NewEncoder(os.Stdout).Encode(self.report); err != nil {
			return errors.Join(err, relay.Close())
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			return errors.Join(err, relay.Close())
		}
	}
	if err := self.keep("assistant", "Done."); err != nil {
		return err
	}
	if err := self.hook(ctx, "Stop", "", map[string]any{"stop_hook_active": false}); err != nil {
		return err
	}
	if err := self.hook(ctx, "stop", "", map[string]any{"status": "completed", "loop_count": 0}); err != nil {
		return err
	}
	return errors.Join(self.hook(ctx, "SessionEnd", "", map[string]any{"reason": "exit"}), relay.Close())
}

// Takes the hooks and the MCP server from each file the harness reads, a later server's name never over an earlier one.
func (self *inst1Harness) load() error {
	claude, cursor := self.folder("CLAUDE_CONFIG_DIR", ".claude"), filepath.Join(self.home, ".cursor")
	claudeServers := filepath.Join(self.home, ".claude.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		claudeServers = filepath.Join(claude, ".claude.json")
	}
	switch self.name {
	case inst1Claude:
		return errors.Join(self.loadHooks(filepath.Join(claude, "settings.json")), self.loadServer(claudeServers))
	case inst1Codex:
		codex := self.folder("CODEX_HOME", ".codex")
		hooks := filepath.Join(codex, "hooks.json")
		if err := errors.Join(self.loadHooks(hooks), self.loadServer(filepath.Join(codex, "config.toml"))); err != nil {
			return err
		}
		trusted, err := self.trusted(hooks)
		if err != nil {
			return err
		}
		if !trusted {
			for _, hook := range self.hooks {
				self.report.Skipped = append(self.report.Skipped, hook.event)
			}
			self.hooks = nil
		}
		return nil
	case inst1Grok:
		grok := self.folder("GROK_HOME", ".grok")
		own, err := filepath.Glob(filepath.Join(grok, "hooks", "*.json"))
		if err != nil {
			return err
		}
		slices.Sort(own)
		for _, file := range append(own, filepath.Join(claude, "settings.json"), filepath.Join(cursor, "hooks.json")) {
			if err := self.loadHooks(file); err != nil {
				return err
			}
		}
		for _, file := range []string{filepath.Join(grok, "config.toml"), claudeServers, filepath.Join(cursor, "mcp.json")} {
			if err := self.loadServer(file); err != nil {
				return err
			}
		}
		return nil
	case inst1Window:
		return errors.Join(self.loadHooks(filepath.Join(cursor, "hooks.json")), self.loadServer(filepath.Join(cursor, "mcp.json")))
	}
	return fmt.Errorf("no harness %q", self.name)
}

// The hooks of one JSON file: Claude Code's and Codex's groups of hooks, or Cursor's hooks alone. No file is none.
func (self *inst1Harness) loadHooks(file string) error {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Command string `json:"command"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return fmt.Errorf("the harness cannot read %s: %w", file, err)
	}
	for _, event := range slices.Sorted(maps.Keys(settings.Hooks)) {
		for _, group := range settings.Hooks[event] {
			if group.Command != "" {
				self.hooks = append(self.hooks, &inst1Hook{file: file, event: event, matcher: group.Matcher, command: group.Command})
			}
			for _, hook := range group.Hooks {
				self.hooks = append(self.hooks, &inst1Hook{file: file, event: event, matcher: group.Matcher, command: hook.Command})
			}
		}
	}
	return nil
}

// ur's MCP server as one file gives it, unless an earlier file did.
func (self *inst1Harness) loadServer(file string) error {
	if self.server != nil {
		return nil
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if filepath.Ext(file) == ".toml" {
		tables, err := readUserFlToml(file)
		if err != nil {
			return err
		}
		if command := userFlTomlText(tables["mcp_servers.ur"]["command"]); command != "" {
			var args []string
			if err := json.Unmarshal([]byte(tables["mcp_servers.ur"]["args"]), &args); err != nil {
				return fmt.Errorf("the harness cannot read %s: %w", file, err)
			}
			self.server, self.report.Server = append([]string{command}, args...), file
		}
		return nil
	}
	var config struct {
		McpServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("the harness cannot read %s: %w", file, err)
	}
	if server, ok := config.McpServers["ur"]; ok {
		self.server, self.report.Server = append([]string{server.Command}, server.Args...), file
	}
	return nil
}

// The line Codex keeps for a hooks file the person trusted: its content's hash, in config.toml.
func inst1TrustLine(hooks string) (string, string, error) {
	data, err := os.ReadFile(hooks)
	if err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(data)
	return fmt.Sprintf("[hooks.state.%q]", hooks), fmt.Sprintf("trusted_hash = %q", "sha256:"+hex.EncodeToString(digest[:])), nil
}

// Whether the person trusted what the hooks file holds now.
func (self *inst1Harness) trusted(hooks string) (bool, error) {
	header, line, err := inst1TrustLine(hooks)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	config, err := os.ReadFile(filepath.Join(filepath.Dir(hooks), "config.toml"))
	return strings.Contains(string(config), header+"\n"+line+"\n"), err
}

// /hooks: the person looks at the hooks and trusts them.
func (self *inst1Harness) trust() error {
	folder := self.folder("CODEX_HOME", ".codex")
	header, line, err := inst1TrustLine(filepath.Join(folder, "hooks.json"))
	if err != nil {
		return err
	}
	config, err := os.OpenFile(filepath.Join(folder, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = config.WriteString("\n" + header + "\n" + line + "\n")
	return errors.Join(err, config.Close())
}

// Appends one line to the transcript the vendor keeps, before the hook that reads it.
func (self *inst1Harness) keep(role string, text string) error {
	line, err := json.Marshal(map[string]any{"type": role, "message": map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": text}}}})
	if err != nil {
		return err
	}
	file, err := os.OpenFile(self.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	return errors.Join(err, file.Close())
}

// Whether an event's name is Cursor's, whose first letter is small.
func inst1CursorEvent(event string) bool {
	return 'a' <= event[0] && event[0] <= 'z'
}

// Runs each command the harness's files put on an event, in a shell, with the payload that event's vendor sends. An
// event no file hooks runs nothing.
func (self *inst1Harness) hook(ctx context.Context, event string, tool string, fields map[string]any) error {
	payload := map[string]any{"hook_event_name": event, "transcript_path": self.transcript}
	if inst1CursorEvent(event) {
		maps.Copy(payload, map[string]any{"conversation_id": self.script.SessionId, "generation_id": self.script.SessionId + "-1",
			"model": "recorded-model", "cursor_version": inst1Programs[self.name].Version, "workspace_roots": []string{self.project}})
	} else {
		maps.Copy(payload, map[string]any{"session_id": self.script.SessionId, "cwd": self.project, "permission_mode": "default"})
	}
	maps.Copy(payload, fields)
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	for _, hook := range self.hooks {
		if hook.event != event {
			continue
		}
		if tool != "" && hook.matcher != "" && hook.matcher != "*" {
			if matched, err := regexp.MatchString("^(?:"+hook.matcher+")$", tool); err != nil || !matched {
				continue
			}
		}
		command := exec.CommandContext(ctx, "/bin/sh", "-c", hook.command)
		command.Dir, command.Stdin = self.project, bytes.NewReader(data)
		var complaint bytes.Buffer
		command.Stderr = &complaint
		printed, err := command.Output()
		if err != nil || complaint.Len() != 0 {
			return fmt.Errorf("the %s hook of %s: %v: %s", event, hook.file, err, complaint.String())
		}
		self.report.Hooks = append(self.report.Hooks, &inst1HookRun{File: hook.file, Event: event, Command: hook.command, Printed: strings.TrimSpace(string(printed))})
	}
	return nil
}

// The harness's MCP session with ur's server.
func (self *inst1Harness) connect(ctx context.Context) (*mcpclient.ClientSession, error) {
	if self.server == nil {
		return nil, errors.New("no file of the harness's names ur's server")
	}
	relay := exec.CommandContext(ctx, self.server[0], self.server[1:]...)
	relay.Dir, relay.Stderr = self.project, os.Stderr
	session, err := mcpclient.NewClient(inst1Programs[self.name], nil).Connect(ctx, &mcpclient.CommandTransport{Command: relay}, nil)
	if err != nil {
		return nil, fmt.Errorf("ur's server from %s: %w", self.report.Server, err)
	}
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("list ur's tools: %w", err), session.Close())
	}
	self.report.Tools = len(listed.Tools)
	return session, nil
}

// The model calls one of ur's tools between its two hooks.
func (self *inst1Harness) call(ctx context.Context, relay *mcpclient.ClientSession) error {
	args := self.script.Args
	if args == nil {
		args = map[string]any{}
	}
	text, err := json.Marshal(args)
	if err != nil {
		return err
	}
	name, callId := "mcp__ur__"+self.script.Tool, "call_"+self.script.SessionId
	theirs := map[string]any{"tool_name": name, "tool_use_id": callId, "tool_input": args}
	cursors := map[string]any{"tool_name": self.script.Tool, "tool_input": string(text), "command": strings.Join(self.server, " ")}
	if err := errors.Join(self.hook(ctx, "PreToolUse", name, theirs), self.hook(ctx, "beforeMCPExecution", name, cursors)); err != nil {
		return err
	}
	result, err := relay.CallTool(ctx, &mcpclient.CallToolParams{Name: self.script.Tool, Arguments: args})
	if err != nil {
		return fmt.Errorf("call %s: %w", self.script.Tool, err)
	}
	if self.report.Result, err = json.Marshal(result); err != nil {
		return err
	}
	if result.IsError {
		return fmt.Errorf("%s refused the call: %s", self.script.Tool, self.report.Result)
	}
	theirs["tool_response"] = string(self.report.Result)
	cursors["result_json"], cursors["duration"] = string(self.report.Result), 5
	return errors.Join(self.hook(ctx, "PostToolUse", name, theirs), self.hook(ctx, "afterMCPExecution", name, cursors))
}
