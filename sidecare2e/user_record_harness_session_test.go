//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The six recorded harnesses of REC-6: this test binary, started again under a harness's program name and driven turn by
// turn over its standard input, as a person at its window would. Each knows its vendor's files, payloads and rules and
// nothing of the test: it reads the hooks, the MCP servers, the ask rules and the skills where that vendor's harness
// reads them, asks its person before a tool its own rule or a hook's answer names, and tells what it did.
//
//	claude   ~/.claude.json, ~/.claude/settings.json and ~/.claude/skills; a trusted project's .mcp.json, .claude/settings.json
//	         and .claude/skills. It asks by permissions.ask
//	codex    ~/.codex/config.toml and hooks.json; a trusted project's .codex. It asks by a tool's approval_mode, and runs no
//	         hook its person has not trusted in /hooks, an answer it keeps in ~/.codex/config.toml
//	Cursor   Grok Build's Agents Window: ~/.cursor's mcp.json and hooks.json; a trusted project's .cursor. It asks by its
//	         beforeMCPExecution hook's answer
//	agy      ~/.gemini/config's mcp_config.json, hooks.json and skills. It asks by its PreToolUse hook's answer
//	gemini   ~/.gemini/settings.json, whose servers it connects in a trusted folder alone. It asks by BeforeTool's answer
//	copilot  ~/.copilot/mcp-config.json and hooks/ur.json. It asks by preToolUse's answer
//
// All but claude read their skills from ~/.agents/skills, a trusted project's from .agents/skills.

package sidecare2e

import (
	"bytes"
	"context"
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
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar/mcp"
)

// Its value is the session's rec6Start.
const rec6SessionEnv = "UR_REC6_HARNESS_SESSION"

// The files a harness reads in one place, by their paths below the home or the project.
type rec6Files struct {
	Hooks   []string
	Servers []string
	Skills  []string
}

// One event a vendor sends its hooks: its name and the fields that are always the same.
type rec6Event struct {
	name   string
	fields map[string]any
}

// What a vendor's payloads call things, and which events it sends. An event it does not have is nil.
type rec6Wire struct {
	session    string
	event      string
	folder     string
	transcript string
	common     map[string]any

	start      *rec6Event
	prompt     *rec6Event
	model      []*rec6Event
	before     *rec6Event
	permission *rec6Event
	after      *rec6Event
	stop       *rec6Event
	end        *rec6Event

	tool   string
	input  string
	callId string
	output string
	// The member of the before event's answer that has the harness ask its person, and its value; "" where a rule in the
	// harness's own file does.
	askMember string
	askValue  string
}

// One of the six harnesses.
type rec6Harness struct {
	// What `ur install` calls it, the program it runs as and the client its MCP session names.
	name    string
	program string
	client  mcpclient.Implementation
	user    rec6Files
	// Nil where `ur install --project` has no form for it.
	project *rec6Files
	wire    *rec6Wire
	// The gaps the coverage of a whole session names by design.
	gaps []string
}

// The six in the order `ur install` lists them.
func rec6Harnesses() []*rec6Harness {
	claude := &rec6Wire{
		session: "session_id", event: "hook_event_name", folder: "cwd", transcript: "transcript_path", common: map[string]any{"permission_mode": "default"},
		start:      &rec6Event{name: "SessionStart", fields: map[string]any{"source": "startup", "model": "recorded-model"}},
		prompt:     &rec6Event{name: "UserPromptSubmit"},
		before:     &rec6Event{name: "PreToolUse"},
		permission: &rec6Event{name: "PermissionRequest", fields: map[string]any{"permission_suggestions": []any{}}},
		after:      &rec6Event{name: "PostToolUse"},
		stop:       &rec6Event{name: "Stop", fields: map[string]any{"stop_hook_active": false}},
		end:        &rec6Event{name: "SessionEnd", fields: map[string]any{"reason": "exit"}},
		tool:       "tool_name", input: "tool_input", callId: "tool_use_id", output: "tool_response",
	}
	codex := *claude
	codex.common = map[string]any{"permission_mode": "default", "model": "recorded-model"}
	codex.start = &rec6Event{name: "SessionStart", fields: map[string]any{"source": "startup"}}
	codex.permission = &rec6Event{name: "PermissionRequest"}
	return []*rec6Harness{
		{
			name: "claude", program: "claude", client: mcpclient.Implementation{Name: "claude-code", Version: "2.1.40"},
			user:    rec6Files{Hooks: []string{".claude/settings.json"}, Servers: []string{".claude.json"}, Skills: []string{".claude/skills"}},
			project: &rec6Files{Hooks: []string{".claude/settings.json"}, Servers: []string{".mcp.json"}, Skills: []string{".claude/skills"}},
			wire:    claude,
		},
		{
			name: "codex", program: "codex", client: mcpclient.Implementation{Name: "codex-mcp-client", Version: "0.150.0"},
			user:    rec6Files{Hooks: []string{".codex/hooks.json"}, Servers: []string{".codex/config.toml"}, Skills: []string{".agents/skills"}},
			project: &rec6Files{Hooks: []string{".codex/hooks.json"}, Servers: []string{".codex/config.toml"}, Skills: []string{".agents/skills"}},
			wire:    &codex,
		},
		{
			name: "grok", program: "Cursor", client: mcpclient.Implementation{Name: "cursor-vscode", Version: "3.2.0"},
			user:    rec6Files{Hooks: []string{".cursor/hooks.json"}, Servers: []string{".cursor/mcp.json"}, Skills: []string{".agents/skills"}},
			project: &rec6Files{Hooks: []string{".cursor/hooks.json"}, Servers: []string{".cursor/mcp.json"}, Skills: []string{".agents/skills"}},
			wire: &rec6Wire{
				session: "conversation_id", event: "hook_event_name", transcript: "transcript_path",
				common:    map[string]any{"generation_id": "generation-1", "model": "recorded-model", "cursor_version": "3.2.0"},
				prompt:    &rec6Event{name: "beforeSubmitPrompt", fields: map[string]any{"attachments": []any{}}},
				before:    &rec6Event{name: "beforeMCPExecution"},
				after:     &rec6Event{name: "afterMCPExecution", fields: map[string]any{"duration": 5}},
				stop:      &rec6Event{name: "stop", fields: map[string]any{"status": "completed", "loop_count": 0}},
				tool:      "tool_name",
				input:     "tool_input",
				output:    "result_json",
				askMember: "permission", askValue: "ask",
			},
		},
		{
			name: "agy", program: "agy", client: mcpclient.Implementation{Name: "antigravity-cli", Version: "1.1.16"},
			user: rec6Files{Hooks: []string{".gemini/config/hooks.json"}, Servers: []string{".gemini/config/mcp_config.json"},
				Skills: []string{".agents/skills", ".gemini/config/skills"}},
			wire: &rec6Wire{
				session: "conversationId", event: "hookEventName", folder: "cwd", transcript: "transcriptPath", common: map[string]any{"modelName": "recorded-model"},
				start:     &rec6Event{name: "SessionStart", fields: map[string]any{"source": "startup"}},
				prompt:    &rec6Event{name: "PreInvocation"},
				model:     []*rec6Event{{name: "PostInvocation"}},
				before:    &rec6Event{name: "PreToolUse"},
				after:     &rec6Event{name: "PostToolUse"},
				stop:      &rec6Event{name: "Stop"},
				tool:      "toolName",
				input:     "toolInput",
				output:    "toolResponse",
				askMember: "decision", askValue: "force_ask",
			},
		},
		{
			name: "gemini", program: "gemini", client: mcpclient.Implementation{Name: "gemini-cli-mcp-client", Version: "0.31.0"},
			user: rec6Files{Hooks: []string{".gemini/settings.json"}, Servers: []string{".gemini/settings.json"}, Skills: []string{".agents/skills"}},
			wire: &rec6Wire{
				session: "session_id", event: "hook_event_name", folder: "cwd", transcript: "transcript_path",
				start:     &rec6Event{name: "SessionStart", fields: map[string]any{"source": "startup"}},
				prompt:    &rec6Event{name: "BeforeAgent"},
				model:     []*rec6Event{{name: "BeforeModel"}, {name: "AfterModel"}},
				before:    &rec6Event{name: "BeforeTool"},
				after:     &rec6Event{name: "AfterTool"},
				stop:      &rec6Event{name: "AfterAgent"},
				end:       &rec6Event{name: "SessionEnd", fields: map[string]any{"reason": "exit"}},
				tool:      "tool_name",
				input:     "tool_input",
				output:    "tool_response",
				askMember: "decision", askValue: "ask",
			},
			// its hooks give a call no id, and ur's reads and outward calls are recorded from them alone
			gaps: []string{"no_tool_id"},
		},
		{
			name: "copilot", program: "copilot", client: mcpclient.Implementation{Name: "github-copilot-cli", Version: "1.4.2"},
			user: rec6Files{Hooks: []string{".copilot/hooks/ur.json"}, Servers: []string{".copilot/mcp-config.json"}, Skills: []string{".agents/skills"}},
			wire: &rec6Wire{
				session: "sessionId", event: "hookEventName", folder: "cwd",
				start:      &rec6Event{name: "sessionStart", fields: map[string]any{"source": "new"}},
				prompt:     &rec6Event{name: "userPromptSubmitted"},
				before:     &rec6Event{name: "preToolUse"},
				permission: &rec6Event{name: "permissionRequest"},
				after:      &rec6Event{name: "postToolUse"},
				stop:       &rec6Event{name: "agentStop"},
				end:        &rec6Event{name: "sessionEnd", fields: map[string]any{"reason": "exit"}},
				tool:       "toolName",
				input:      "toolArgs",
				output:     "toolResult",
				askMember:  "permissionDecision", askValue: "ask",
			},
			// its hooks name no transcript, so its run says one is missing, and give a call no id
			gaps: []string{"missed_event", "no_tool_id"},
		},
	}
}

// Every file one install of ur's writes for the harness but its skills, by its path below the home or the project.
func (self *rec6Files) config() []string {
	files := append(slices.Clone(self.Hooks), self.Servers...)
	slices.Sort(files)
	return slices.Compact(files)
}

// How the person opened the session.
type rec6Start struct {
	SessionId string `json:"session_id"`
	// The person's answer to the harness's question about the folder. Without it no file of the project is read, and
	// Gemini CLI connects no server.
	Trusted bool `json:"trusted"`
	// Codex alone: the person opens /hooks, trusts the hooks there and leaves, with nothing else done.
	TrustHooks bool `json:"trust_hooks,omitempty"`
	// The version the program is, where another than the harness's own.
	Version string `json:"version,omitempty"`
	// The line that ur's hook has the harness show the person as the session starts, "" for none. A session shows this one
	// and no other.
	Notice string `json:"notice,omitempty"`
}

// The moves of a session's person and model.
const (
	rec6OpPrompt = "prompt"
	rec6OpCall   = "call"
	rec6OpShell  = "shell"
	rec6OpEnd    = "end"
	// ATTACH-1's (user_attach_evidence_test.go)
	rec6OpTell = "tell"
)

// One thing the test has a session do, as it is sent to the session's process.
type rec6Move struct {
	Op   string         `json:"op"`
	Text string         `json:"text,omitempty"`
	Tool string         `json:"tool,omitempty"`
	Args map[string]any `json:"args,omitempty"`
	// The person's answer where the harness asks before the call.
	Allow bool `json:"allow,omitempty"`
	// The server may refuse the call, which the reply then says. It fails the session otherwise.
	MayRefuse bool `json:"may_refuse,omitempty"`
}

// What a session tells after it opened and after each move.
type rec6Reply struct {
	Error string `json:"error,omitempty"`
	// The file that gave ur's server, "" for none, and the tools the server lists.
	Server string   `json:"server,omitempty"`
	Tools  []string `json:"tools,omitempty"`
	// The events hooked by a file, each as "<event> <file>", and those left out as the person has not trusted them.
	Hooked  []string `json:"hooked,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	// Each skill the harness offers its model, its text by the skill's folder.
	Skills map[string]string `json:"skills,omitempty"`
	// The file whose rule or hook had the harness ask its person before the call, "" where it asked nothing.
	Asked string `json:"asked,omitempty"`
	// The server's answer, absent where the person declined.
	Result json.RawMessage `json:"result,omitempty"`
	// What the server said as it refused the call, "" where it answered.
	Refused string `json:"refused,omitempty"`
	// What the hooks of the session's start or of a told event printed for the harness, and what they said was wrong with
	// the event.
	Printed   []string `json:"printed,omitempty"`
	Complaint string   `json:"complaint,omitempty"`
	// The session's start gave it the open threads of its folder.
	Threads bool `json:"threads,omitempty"`
}

// A test binary started under a harness's name with a session is that harness, before the testing package reads a flag.
func init() {
	text := os.Getenv(rec6SessionEnv)
	if text == "" {
		return
	}
	program := filepath.Base(os.Args[0])
	harnesses := rec6Harnesses()
	at := slices.IndexFunc(harnesses, func(harness *rec6Harness) bool { return harness.program == program })
	if at < 0 {
		return
	}
	session := &rec6Session{inst1Harness: inst1Harness{name: harnesses[at].name, home: os.Getenv("HOME"), report: &inst1Report{}}, harness: harnesses[at], asks: map[string]string{}}
	if err := session.serve(context.Background(), text); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// One session of a harness: the files' hooks and server, as inst1Harness reads them, and the tools a file's rule asks of.
type rec6Session struct {
	inst1Harness
	harness *rec6Harness
	start   rec6Start
	asks    map[string]string
	relay   *mcpclient.ClientSession
	calls   int
}

// Opens the session, then makes each move its person types until the input ends.
func (self *rec6Session) serve(ctx context.Context, text string) error {
	if err := json.Unmarshal([]byte(text), &self.start); err != nil {
		return err
	}
	encoder, decoder := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	answer := func(reply *rec6Reply, err error) error {
		if err != nil {
			reply.Error = err.Error()
		}
		return encoder.Encode(reply)
	}
	reply, err := self.open(ctx)
	if err := answer(reply, err); err != nil {
		return err
	}
	for {
		move := &rec6Move{}
		if err := decoder.Decode(move); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		reply := &rec6Reply{}
		if err := answer(reply, self.move(ctx, move, reply)); err != nil {
			return err
		}
	}
}

// The line a hook's answer has the harness show its person, "" where the answer is anything else or says more.
func rec6SystemMessage(output []byte) string {
	answer := struct {
		Message string `json:"systemMessage"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&answer) != nil || decoder.More() {
		return ""
	}
	return answer.Message
}

// Reads the vendor's files, tells the hooks the session began and connects ur's server where a file names one.
func (self *rec6Session) open(ctx context.Context) (*rec6Reply, error) {
	reply := &rec6Reply{Skills: map[string]string{}}
	var err error
	if self.project, err = os.Getwd(); err != nil {
		return reply, err
	}
	self.transcript = filepath.Join(self.home, filepath.Dir(self.harness.user.Hooks[0]), rec6SessionsFolder, self.start.SessionId+".jsonl")
	if err := os.MkdirAll(filepath.Dir(self.transcript), 0o700); err != nil {
		return reply, err
	}
	if err := self.read(self.home, &self.harness.user, reply); err != nil {
		return reply, err
	}
	if self.harness.project != nil && self.start.Trusted {
		if err := self.read(self.project, self.harness.project, reply); err != nil {
			return reply, err
		}
	}
	if self.start.TrustHooks {
		return reply, self.trustHooks()
	}
	if self.name == "gemini" && !self.start.Trusted {
		self.server, self.report.Server = nil, ""
	}
	for _, hook := range self.hooks {
		reply.Hooked = append(reply.Hooked, hook.event+" "+hook.file)
	}
	reply.Server = self.report.Server
	started, err := self.fire(ctx, self.harness.wire.start, "", nil)
	if err != nil {
		return reply, err
	}
	shown := ""
	for _, hook := range started {
		if hook.Printed == "" {
			continue
		}
		if notice := rec6SystemMessage([]byte(hook.Printed)); notice != "" && notice == self.start.Notice && shown == "" {
			shown = notice
		} else if threads, ok := userRecordSessionThreads([]byte(hook.Printed), self.harness.wire.start.fields["source"]); !ok {
			return reply, fmt.Errorf("the %s hook of %s answered %q", hook.Event, hook.File, hook.Printed)
		} else if threads {
			reply.Threads = true
		}
		reply.Printed = append(reply.Printed, hook.Printed)
	}
	if shown != self.start.Notice {
		return reply, fmt.Errorf("no hook of the session's start had the person shown %q", self.start.Notice)
	}
	if self.server == nil {
		return reply, nil
	}
	client := self.harness.client
	if self.start.Version != "" {
		client.Version = self.start.Version
	}
	command := exec.CommandContext(ctx, self.server[0], self.server[1:]...)
	command.Dir, command.Stderr = self.project, os.Stderr
	if self.relay, err = mcpclient.NewClient(&client, nil).Connect(ctx, &mcpclient.CommandTransport{Command: command}, nil); err != nil {
		return reply, fmt.Errorf("ur's server from %s: %w", self.report.Server, err)
	}
	listed, err := self.relay.ListTools(ctx, nil)
	if err != nil {
		return reply, fmt.Errorf("list ur's tools: %w", err)
	}
	for _, tool := range listed.Tools {
		reply.Tools = append(reply.Tools, tool.Name)
	}
	return reply, nil
}

// The folder below a harness's own where the recorded one keeps its transcripts, as the vendors keep theirs.
const rec6SessionsFolder = "recorded-sessions"

// Takes what the harness's files below one root give it.
func (self *rec6Session) read(root string, files *rec6Files, reply *rec6Reply) error {
	for _, name := range files.Hooks {
		file, before := filepath.Join(root, name), len(self.hooks)
		load := self.loadHooks
		if self.name == "copilot" {
			load = self.loadBashHooks
		}
		if err := load(file); err != nil {
			return err
		}
		if self.name == "codex" {
			trusted, err := self.trustedHooks(file)
			if err != nil {
				return err
			}
			if !trusted {
				for _, hook := range self.hooks[before:] {
					reply.Skipped = append(reply.Skipped, hook.event)
				}
				self.hooks = self.hooks[:before]
			}
		}
		if self.name == "claude" {
			if err := self.loadAskRules(file); err != nil {
				return err
			}
		}
	}
	for _, name := range files.Servers {
		file := filepath.Join(root, name)
		if err := self.loadServer(file); err != nil {
			return err
		}
		if self.name == "codex" {
			if err := self.loadApprovalModes(file); err != nil {
				return err
			}
		}
	}
	for _, name := range files.Skills {
		found, err := filepath.Glob(filepath.Join(root, name, "*", "SKILL.md"))
		if err != nil {
			return err
		}
		for _, file := range found {
			text, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			skill := filepath.Base(filepath.Dir(file))
			if held, ok := reply.Skills[skill]; ok && held != string(text) {
				return fmt.Errorf("the harness reads two texts of the skill %s", skill)
			}
			reply.Skills[skill] = string(text)
		}
	}
	return nil
}

// Copilot CLI's hooks, each a command for bash.
func (self *rec6Session) loadBashHooks(file string) error {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings struct {
		Version int `json:"version"`
		Hooks   map[string][]struct {
			Type string `json:"type"`
			Bash string `json:"bash"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return fmt.Errorf("the harness cannot read %s: %w", file, err)
	}
	if settings.Version != 1 {
		return fmt.Errorf("the harness reads no version %d of %s", settings.Version, file)
	}
	for _, event := range slices.Sorted(maps.Keys(settings.Hooks)) {
		for _, hook := range settings.Hooks[event] {
			if hook.Type == "command" && hook.Bash != "" {
				self.hooks = append(self.hooks, &inst1Hook{file: file, event: event, command: hook.Bash})
			}
		}
	}
	return nil
}

// Claude Code asks its person before each tool permissions.ask names.
func (self *rec6Session) loadAskRules(file string) error {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings struct {
		Permissions struct {
			Ask []string `json:"ask"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return fmt.Errorf("the harness cannot read %s: %w", file, err)
	}
	for _, rule := range settings.Permissions.Ask {
		if tool, ok := strings.CutPrefix(rule, "mcp__ur__"); ok {
			self.asks[tool] = file
		}
	}
	return nil
}

// Codex asks its person before each tool whose approval_mode is prompt.
func (self *rec6Session) loadApprovalModes(file string) error {
	tables, err := readUserFlToml(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for name, table := range tables {
		if tool, ok := strings.CutPrefix(name, "mcp_servers.ur.tools."); ok && userFlTomlText(table["approval_mode"]) == "prompt" {
			self.asks[tool] = file
		}
	}
	return nil
}

// Codex keeps every answer of /hooks in the person's own config.toml, a project's hooks among them.
func (self *rec6Session) trustFile() string {
	return filepath.Join(self.home, ".codex", "config.toml")
}

// Whether the harness's own file trusts these hooks as they read now. Without that file, or without hooks, none is
// trusted.
func (self *rec6Session) trustedHooks(hooks string) (bool, error) {
	header, line, err := inst1TrustLine(hooks)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	config, err := os.ReadFile(self.trustFile())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return strings.Contains(string(config), header+"\n"+line+"\n"), err
}

// /hooks: the person looks at every hooks file Codex reads here and trusts it as it is.
func (self *rec6Session) trustHooks() error {
	files := []string{filepath.Join(self.home, self.harness.user.Hooks[0])}
	if self.start.Trusted {
		files = append(files, filepath.Join(self.project, self.harness.project.Hooks[0]))
	}
	for _, file := range files {
		trusted, err := self.trustedHooks(file)
		if err != nil {
			return err
		}
		header, line, err := inst1TrustLine(file)
		if trusted || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		config, err := os.OpenFile(self.trustFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = config.WriteString("\n" + header + "\n" + line + "\n")
		if err := errors.Join(err, config.Close()); err != nil {
			return err
		}
	}
	return nil
}

// Makes one move, with the hooks and the calls it has in this harness.
func (self *rec6Session) move(ctx context.Context, move *rec6Move, reply *rec6Reply) error {
	wire := self.harness.wire
	switch move.Op {
	case rec6OpPrompt:
		if err := self.keep("user", move.Text); err != nil {
			return err
		}
		if _, err := self.fire(ctx, wire.prompt, "", map[string]any{"prompt": move.Text}); err != nil {
			return err
		}
		for _, event := range wire.model {
			if _, err := self.fire(ctx, event, "", nil); err != nil {
				return err
			}
		}
		return nil
	case rec6OpCall:
		return self.callTool(ctx, move, reply)
	case rec6OpShell:
		return self.runShell(ctx, move.Text)
	case rec6OpTell:
		self.tell(ctx, move, reply)
		return nil
	case rec6OpEnd:
		if err := self.keep("assistant", "Done."); err != nil {
			return err
		}
		_, stopErr := self.fire(ctx, wire.stop, "", nil)
		_, endErr := self.fire(ctx, wire.end, "", nil)
		if self.relay != nil {
			endErr = errors.Join(endErr, self.relay.Close())
		}
		return errors.Join(stopErr, endErr)
	}
	return fmt.Errorf("no move %q", move.Op)
}

// The model calls one of ur's tools. The harness asks its person first where its rule or its hook's answer says to.
func (self *rec6Session) callTool(ctx context.Context, move *rec6Move, reply *rec6Reply) error {
	if self.relay == nil {
		return errors.New("no file of the harness's names ur's server")
	}
	args := move.Args
	if args == nil {
		args = map[string]any{}
	}
	text, err := json.Marshal(args)
	if err != nil {
		return err
	}
	self.calls++
	wire, name := self.harness.wire, "mcp__ur__"+move.Tool
	fields := map[string]any{wire.tool: name, wire.input: args}
	switch self.name {
	case "grok":
		// Cursor names the server by its command and gives the arguments as text
		fields[wire.tool], fields[wire.input], fields["command"] = move.Tool, string(text), strings.Join(self.server, " ")
	case "copilot":
		fields[wire.input] = string(text)
	}
	if wire.callId != "" {
		fields[wire.callId] = fmt.Sprintf("call_%s_%d", self.start.SessionId, self.calls)
	}
	printed, err := self.fire(ctx, wire.before, name, fields)
	if err != nil {
		return err
	}
	reply.Asked = self.asks[move.Tool]
	for _, answer := range printed {
		if answer.Printed == "" {
			continue
		}
		said := map[string]any{}
		if err := json.Unmarshal([]byte(answer.Printed), &said); err != nil || wire.askMember == "" || len(said) != 1 || said[wire.askMember] != wire.askValue {
			return fmt.Errorf("the %s hook of %s answered %q", wire.before.name, answer.File, answer.Printed)
		}
		reply.Asked = answer.File
	}
	if reply.Asked != "" {
		// no hook answers the person's own question
		printed, err := self.fire(ctx, wire.permission, name, fields)
		if err != nil {
			return err
		}
		for _, answer := range printed {
			if answer.Printed != "" {
				return fmt.Errorf("the %s hook of %s answered for the person: %q", wire.permission.name, answer.File, answer.Printed)
			}
		}
		if !move.Allow {
			return self.keep("user", "The person declined the call.")
		}
	}
	result, err := self.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: move.Tool, Arguments: args})
	if code, _, ok := mcp.McpErrorCode(err); ok && code == mcp.McpCodeRefused && move.MayRefuse {
		// a harness has no hook of ur's for a call that failed
		reply.Refused = err.Error()
		return nil
	}
	if err != nil {
		return fmt.Errorf("call %s: %w", move.Tool, err)
	}
	if reply.Result, err = json.Marshal(result); err != nil {
		return err
	}
	if result.IsError {
		return fmt.Errorf("%s refused the call: %s", move.Tool, reply.Result)
	}
	fields[wire.output] = string(reply.Result)
	_, err = self.fire(ctx, wire.after, name, fields)
	return err
}

// The model runs a command in the harness's own shell, which Claude Code calls Bash, in the project's folder.
func (self *rec6Session) runShell(ctx context.Context, line string) error {
	if self.name != "claude" {
		return fmt.Errorf("the recorded %s has no shell", self.name)
	}
	self.calls++
	wire, name := self.harness.wire, "Bash"
	fields := map[string]any{wire.tool: name, wire.input: map[string]any{"command": line}, wire.callId: fmt.Sprintf("call_%s_%d", self.start.SessionId, self.calls)}
	printed, err := self.fire(ctx, wire.before, name, fields)
	if err != nil {
		return err
	}
	for _, answer := range printed {
		if answer.Printed != "" {
			return fmt.Errorf("the %s hook of %s answered %q", wire.before.name, answer.File, answer.Printed)
		}
	}
	command := exec.CommandContext(ctx, "/bin/sh", "-c", line)
	command.Dir = self.project
	var output, complaints strings.Builder
	command.Stdout, command.Stderr = &output, &complaints
	if err := command.Run(); err != nil {
		return fmt.Errorf("the shell: %w: %s", err, complaints.String())
	}
	fields[wire.output] = map[string]any{"stdout": output.String(), "stderr": complaints.String(), "interrupted": false}
	_, err = self.fire(ctx, wire.after, name, fields)
	return err
}

// Runs each command the files put on an event, in a shell, with the payload the vendor sends, and answers what each
// printed. An event the vendor does not have, or no file hooks, runs nothing.
func (self *rec6Session) fire(ctx context.Context, event *rec6Event, tool string, fields map[string]any) ([]*inst1HookRun, error) {
	if event == nil {
		return nil, nil
	}
	wire := self.harness.wire
	payload := map[string]any{wire.session: self.start.SessionId, wire.event: event.name}
	maps.Copy(payload, wire.common)
	if wire.folder != "" {
		payload[wire.folder] = self.project
	}
	if wire.transcript != "" {
		payload[wire.transcript] = self.transcript
	}
	switch self.name {
	case "grok":
		payload["workspace_roots"] = []string{self.project}
	case "copilot":
		payload["timestamp"] = time.Now().UnixMilli()
	}
	maps.Copy(payload, event.fields)
	maps.Copy(payload, fields)
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	runs := []*inst1HookRun{}
	for _, hook := range self.hooks {
		if hook.event != event.name {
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
			return nil, fmt.Errorf("the %s hook of %s: %v: %s", event.name, hook.file, err, complaint.String())
		}
		runs = append(runs, &inst1HookRun{File: hook.file, Event: event.name, Command: hook.command, Printed: strings.TrimSpace(string(printed))})
	}
	return runs, nil
}
