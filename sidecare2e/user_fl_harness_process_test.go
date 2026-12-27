//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The recorded harness of FL-1 to FL-5: this test binary, started again under
// the name claude or codex. It is a process of its own, so ur's hooks, relay
// and gateway token see the ancestry a vendor's binary would give them. It
// reads only what `ur install` wrote into the person's home, keeps the local
// transcript a vendor keeps, and calls whichever model API its own settings
// name. The test types into it through its standard input.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	userFlClaude = "claude"
	userFlCodex  = "codex"
	// Its value is the session's id. `ur claude` hands the variable on.
	userFlHarnessEnv = "UR_FL_HARNESS_SESSION"
	// Set, the harness opens whether or not ur is installed in it, as the vendor's own does, and runs what its files
	// still name.
	userFlHarnessBareEnv = "UR_FL_HARNESS_BARE"
	// Set, the name the harness's MCP client gives in its handshake in place of its own, as a program that passes itself
	// off as another harness does.
	userFlClientEnv = "UR_FL_HARNESS_CLIENT"
	// The credential of the person's own plan, which only the fake vendor API reads.
	userFlOwnPlanToken = "own-plan-fixture-token"
	// Where a recorded Claude Code finds the machine's managed settings, which a
	// vendor's binary reads from /etc/claude-code. Unset, the machine has none.
	userFlManagedSettingsEnv = "UR_FL_HARNESS_MANAGED_SETTINGS"
	// How long the harness waits for a server that isn't ur's to answer.
	userFlServerTimeout = 10 * time.Second
)

// The release each recorded harness speaks as, one of §7.12's pinned versions.
var userFlHarnessClients = map[string]mcpclient.Implementation{
	userFlClaude: {Name: "claude-code", Version: "2.1.334"},
	userFlCodex:  {Name: "codex-mcp-client", Version: "0.172.0"},
}

// The model the person's own plan runs, by harness.
var userFlOwnModels = map[string]string{userFlClaude: "claude-opus-5-5", userFlCodex: "gpt-5.5-codex"}

// One thing the person or the recorded model does in the session.
type userFlHarnessCall struct {
	// "prompt" types a turn, "tool" is the model calling one of ur's tools,
	// "shell" is the model running Text in the harness's own shell tool,
	// "finish" ends the turn and "end" leaves the harness. "aside" has a
	// subagent call a tool while the harness goes on, "asked" says whether that
	// call still waits, and "answer" waits for its answer. "mention" types a
	// turn that attaches the resource Text of ur's server. BOT-6 adds its own
	// (user_bot_harness_process_test.go), and so do ATTACH-8
	// (user_attach_process_test.go) and OPEN-7 (user_open_attached_test.go).
	Op   string         `json:"op"`
	Text string         `json:"text,omitempty"`
	Tool string         `json:"tool,omitempty"`
	Args map[string]any `json:"args,omitempty"`
}

// What the session saw. Every field is what the vendor's harness would hold.
type userFlHarnessReply struct {
	Error string `json:"error,omitempty"`
	// The text a hook put before the model.
	Context string `json:"context,omitempty"`
	// The names of the skills the harness has, sorted (user_import_private_test.go).
	Skills []string `json:"skills,omitempty"`
	// The task ur's Stop hook handed the session, which starts its next turn.
	Task string `json:"task,omitempty"`
	// An MCP tool's whole result, or the server's refusal of the call.
	Result  json.RawMessage `json:"result,omitempty"`
	Refusal string          `json:"refusal,omitempty"`
	// The subagent's call has no answer yet.
	Waiting bool `json:"waiting,omitempty"`
	// The Stop hook had the harness go on no further, as a stop from elsewhere does.
	Halted bool `json:"halted,omitempty"`
	// What decided a shell command's permission prompt: the hook's own answer, or the dialog in the session.
	Decision string `json:"decision,omitempty"`
	// What a shell command printed, and how it ended.
	Output   string `json:"output,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	// Each hook since the last time the test asked (user_record_harness_process_test.go).
	Hooks []userRecHook `json:"hooks,omitempty"`
	// The model API's answer to the turn.
	ModelStatus int    `json:"model_status,omitempty"`
	Answer      string `json:"answer,omitempty"`
}

// A test binary started under a harness's name is that harness, before the
// testing package reads a flag. Any other start leaves here at once.
func init() {
	binary := filepath.Base(os.Args[0])
	sessionId := os.Getenv(userFlHarnessEnv)
	if _, known := userFlHarnessClients[binary]; !known || sessionId == "" {
		return
	}
	if err := runUserFlHarness(context.Background(), binary, sessionId, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "recorded %s: %v\n", binary, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// One block of the conversation, in the vendor-neutral form both APIs take.
type userFlHarnessBlock struct {
	role   string
	kind   string
	text   string
	callId string
	tool   string
	args   map[string]any
	failed bool
}

// The session's whole state. Nothing in it comes from the test's process.
type userFlHarness struct {
	binary     string
	sessionId  string
	project    string
	home       string
	transcript string
	hooks      map[string][]string
	bare       bool
	relay      *mcpclient.ClientSession
	// The servers beside ur's, by name, and the ones that answered.
	servers   map[string]userFlServer
	others    []*mcpclient.ClientSession
	apiUrl    string
	model     string
	authorize func(*http.Request) error
	blocks    []userFlHarnessBlock
	calls     int
	// Set while the turn came from a Stop hook, as both vendors report it.
	stopActive bool
	// The subagent's call, nil while it has none.
	aside *userFlAside
	// The shell command at its permission prompt, nil while none is.
	guarded *userBot6Guarded
	// The streamed answer the session is reading, nil while it reads none (user_attach_gateway_process_test.go).
	streaming *attachStream
	// What ur's server pushed through its channel, nil where the person started the session without one.
	pushed chan string
	// Each hook it waited for, which the test takes with "hooks".
	hooked []userRecHook
	// ur's own waiter for the session's next task, nil while none runs.
	watching *userAttachWatch
}

// One stdio server of Claude Code's own settings.
type userFlServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// Reads the installed settings, starts the session and serves the test's calls.
func runUserFlHarness(ctx context.Context, binary, sessionId string, args []string) error {
	project, err := os.Getwd()
	if err != nil {
		return err
	}
	session := &userFlHarness{binary: binary, sessionId: sessionId, project: project, home: os.Getenv("HOME"), bare: os.Getenv(userFlHarnessBareEnv) != ""}
	session.transcript = userFlTranscriptPath(session.home, binary, sessionId)
	if err := os.MkdirAll(filepath.Dir(session.transcript), 0o700); err != nil {
		return err
	}
	source, err := session.openTranscript()
	if err != nil {
		return err
	}
	if err := session.readModelSettings(args); err != nil {
		return err
	}
	command, err := session.readInstall()
	if err != nil {
		return err
	}
	if _, err := session.hook(ctx, "SessionStart", map[string]any{"source": source, "model": session.model}); err != nil {
		return err
	}
	if 0 < len(command) {
		relay := exec.CommandContext(ctx, command[0], command[1:]...)
		relay.Stderr = os.Stderr
		client := userFlHarnessClients[binary]
		client.Name = cmp.Or(os.Getenv(userFlClientEnv), client.Name)
		options, transport := session.channel(args, &mcpclient.CommandTransport{Command: relay})
		session.relay, err = mcpclient.NewClient(&client, options).Connect(ctx, transport,
			&mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil && !session.bare {
			return fmt.Errorf("the installed relay: %w", err)
		}
		if err != nil {
			// a vendor's harness goes on without a server that does not start
			fmt.Fprintf(os.Stderr, "the installed relay: %v\n", err)
			session.relay = nil
		}
	}
	session.startServers(ctx)
	encoder, decoder := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	if err := encoder.Encode(&userFlHarnessReply{}); err != nil {
		return err
	}
	for {
		call := &userFlHarnessCall{}
		if err := decoder.Decode(call); errors.Is(err, io.EOF) {
			call.Op = "end"
		} else if err != nil {
			return err
		}
		reply := &userFlHarnessReply{}
		if err := session.serve(ctx, call, reply); err != nil {
			reply.Error = err.Error()
		}
		if err := encoder.Encode(reply); err != nil && call.Op != "end" {
			return err
		}
		if call.Op == "end" {
			return nil
		}
	}
}

// Starts the servers beside ur's as the session begins. One that doesn't answer
// is a failed server in the vendor's list, and the session goes on without it.
// A server of an import's names the container's own paths, which the runner has
// under the container's root.
func (self *userFlHarness) startServers(ctx context.Context) {
	outside := func(text string) string { return text }
	if root := os.Getenv(userImportRootEnv); root != "" {
		outside = func(text string) string { return userImportOutside(root, text) }
	}
	for _, name := range slices.Sorted(maps.Keys(self.servers)) {
		server := self.servers[name]
		args := []string{}
		for _, arg := range server.Args {
			args = append(args, outside(arg))
		}
		command := exec.CommandContext(ctx, outside(server.Command), args...)
		command.Dir, command.Env, command.Stderr = self.project, os.Environ(), os.Stderr
		for key, value := range server.Env {
			command.Env = append(command.Env, key+"="+outside(value))
		}
		connecting, cancel := context.WithTimeout(ctx, userFlServerTimeout)
		client := userFlHarnessClients[self.binary]
		other, err := mcpclient.NewClient(&client, nil).Connect(connecting, &mcpclient.CommandTransport{Command: command}, nil)
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "the server %s failed: %v\n", name, err)
			continue
		}
		self.others = append(self.others, other)
	}
}

// The local transcript's path, which the hooks name and the test reads.
func userFlTranscriptPath(home, binary, sessionId string) string {
	if binary == userFlCodex {
		return filepath.Join(home, ".codex", "sessions", sessionId+".jsonl")
	}
	return filepath.Join(home, ".claude", "projects", "recorded", sessionId+".jsonl")
}

// The person's own plan unless her settings make ur's gateway the default, or the
// arguments select it, as `claude --settings <file>` and `codex --profile ur` do.
func (self *userFlHarness) readModelSettings(args []string) error {
	self.model = userFlOwnModels[self.binary]
	self.authorize = func(request *http.Request) error {
		request.Header.Set("Authorization", "Bearer "+userFlOwnPlanToken)
		return nil
	}
	if self.binary == userFlCodex {
		self.apiUrl = os.Getenv("OPENAI_BASE_URL")
		// The person's own config first, which names ur's provider where the gateway is Codex's default.
		tables, err := readUserFlToml(filepath.Join(self.home, ".codex", "config.toml"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if index := slices.Index(args, "--profile"); 0 <= index && index+1 < len(args) {
			if tables, err = readUserFlToml(filepath.Join(self.home, ".codex", args[index+1]+".config.toml")); err != nil {
				return err
			}
		}
		if name := userFlTomlText(tables[""]["model_provider"]); name != "" {
			provider := "model_providers." + name
			self.apiUrl, self.model = userFlTomlText(tables[provider]["base_url"]), userFlTomlText(tables[""]["model"])
			var tokenArgs []string
			if err := json.Unmarshal([]byte(tables[provider+".auth"]["args"]), &tokenArgs); err != nil {
				return fmt.Errorf("the profile's credential command: %w", err)
			}
			command := append([]string{userFlTomlText(tables[provider+".auth"]["command"])}, tokenArgs...)
			self.authorize = userFlTokenCommand(command)
		}
	} else {
		self.apiUrl = os.Getenv("ANTHROPIC_BASE_URL")
		// Claude Code reads the person's own settings, then the file --settings names over them.
		paths := []string{filepath.Join(self.home, ".claude", "settings.json")}
		if index := slices.Index(args, "--settings"); 0 <= index && index+1 < len(args) {
			paths = append(paths, args[index+1])
		}
		for index, path := range paths {
			var settings struct {
				ApiKeyHelper string            `json:"apiKeyHelper"`
				Env          map[string]string `json:"env"`
			}
			data, err := os.ReadFile(path)
			if index == 0 && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err == nil {
				err = json.Unmarshal(data, &settings)
			}
			if err != nil {
				return err
			}
			if address := settings.Env["ANTHROPIC_BASE_URL"]; address != "" {
				self.apiUrl = address
			}
			if model := settings.Env["ANTHROPIC_DEFAULT_OPUS_MODEL"]; model != "" {
				self.model = model
			}
			if settings.ApiKeyHelper != "" {
				self.authorize = userFlTokenCommand([]string{"/bin/sh", "-c", settings.ApiKeyHelper})
			}
		}
	}
	if self.apiUrl == "" || self.model == "" {
		return errors.New("the session has no model API")
	}
	return nil
}

// Both vendors run the credential command as their own child, for each call.
func userFlTokenCommand(command []string) func(*http.Request) error {
	return func(request *http.Request) error {
		helper := exec.CommandContext(request.Context(), command[0], command[1:]...)
		helper.Stderr = os.Stderr
		output, err := helper.Output()
		if err != nil {
			return fmt.Errorf("the installed credential command: %w", err)
		}
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(output)))
		return nil
	}
}

// Takes the hook commands and the relay's argv from the files the vendor reads.
func (self *userFlHarness) readInstall() ([]string, error) {
	hooksPath := filepath.Join(self.home, ".claude", "settings.json")
	if self.binary == userFlCodex {
		hooksPath = filepath.Join(self.home, ".codex", "hooks.json")
	}
	self.hooks = map[string][]string{}
	var trusts func(event string, group, index int, matcher *string, hook *userFlHook) bool
	managed, managedOnly := os.Getenv(userFlManagedSettingsEnv), false
	switch {
	case managed != "" && self.binary == userFlClaude:
		// an import's Claude Code runs the managed hooks, and no other where they say so, as the vendor's does
		var err error
		if managedOnly, err = self.readHooks(managed, nil); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("the managed hooks: %w", err)
		}
	case managed != "":
		// nobody is there to trust an import's hooks, so its Codex runs those the config trusts alone, as the vendor's
		// does. On a person's own machine this one stands for a person who trusted them.
		var err error
		if trusts, err = userFlCodexTrust(filepath.Join(self.home, ".codex", "config.toml")); err != nil {
			return nil, fmt.Errorf("the trusted hooks: %w", err)
		}
	}
	if !managedOnly {
		if _, err := self.readHooks(hooksPath, trusts); err != nil && !(self.bare && errors.Is(err, os.ErrNotExist)) {
			return nil, fmt.Errorf("the installed hooks: %w", err)
		}
	}
	if self.binary == userFlCodex {
		tables, err := readUserFlToml(filepath.Join(self.home, ".codex", "config.toml"))
		if self.bare && (errors.Is(err, os.ErrNotExist) || err == nil && tables["mcp_servers.ur"] == nil) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var args []string
		if err := json.Unmarshal([]byte(tables["mcp_servers.ur"]["args"]), &args); err != nil {
			return nil, fmt.Errorf("the installed relay: %w", err)
		}
		return append([]string{userFlTomlText(tables["mcp_servers.ur"]["command"])}, args...), nil
	}
	var config struct {
		McpServers map[string]userFlServer `json:"mcpServers"`
	}
	data, err := os.ReadFile(filepath.Join(self.home, ".claude.json"))
	if err == nil {
		err = json.Unmarshal(data, &config)
	}
	server, installed := config.McpServers["ur"]
	if self.bare && !installed && (err == nil || errors.Is(err, os.ErrNotExist)) {
		return nil, nil
	}
	if err != nil || !installed {
		return nil, fmt.Errorf("the installed relay is missing: %w", err)
	}
	delete(config.McpServers, "ur")
	self.servers = config.McpServers
	return append([]string{server.Command}, server.Args...), self.readPluginServers()
}

// The folders of the plugins that `claude plugin install` enabled, where this
// stand-in's put them (user_import_product_world_test.go).
func (self *userFlHarness) plugins() ([]string, error) {
	var settings struct {
		Enabled map[string]bool `json:"enabledPlugins"`
	}
	data, err := os.ReadFile(filepath.Join(self.home, ".claude", "settings.json"))
	if self.binary != userFlClaude || errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &settings)
	}
	folders := []string{}
	for _, plugin := range slices.Sorted(maps.Keys(settings.Enabled)) {
		if name, _, _ := strings.Cut(plugin, "@"); settings.Enabled[plugin] {
			folders = append(folders, filepath.Join(self.home, ".claude", "plugins", name))
		}
	}
	return folders, err
}

// Adds the servers the enabled plugins bring, which the vendor starts from the
// plugin's own file beside those of the person's list.
func (self *userFlHarness) readPluginServers() error {
	folders, err := self.plugins()
	if err != nil {
		return err
	}
	for _, folder := range folders {
		data, err := os.ReadFile(filepath.Join(folder, ".mcp.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var listed struct {
			McpServers map[string]userFlServer `json:"mcpServers"`
		}
		if err == nil {
			err = json.Unmarshal([]byte(strings.ReplaceAll(string(data), "${CLAUDE_PLUGIN_ROOT}", folder)), &listed)
		}
		if err != nil {
			return fmt.Errorf("the servers of the plugin in %s: %w", folder, err)
		}
		for name, server := range listed.McpServers {
			self.servers["plugin:"+filepath.Base(folder)+":"+name] = server
		}
	}
	return nil
}

// One hook, as a harness's settings have it.
type userFlHook struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// Whether Codex's config at path trusts a hook of the user's hooks.json, by the
// hook's place and hash, as Codex 0.179.0 reads them.
func userFlCodexTrust(path string) (func(event string, group, index int, matcher *string, hook *userFlHook) bool, error) {
	tables, err := readUserFlToml(path)
	if err != nil {
		return nil, err
	}
	return func(event string, group, index int, matcher *string, hook *userFlHook) bool {
		label := strings.ToLower(regexp.MustCompile(`(.)([A-Z])`).ReplaceAllString(event, "${1}_${2}"))
		timeout := hook.Timeout
		switch {
		case timeout != 0:
		case event == "SessionEnd":
			timeout = 1
		default:
			timeout = 600
		}
		identity := map[string]any{"event_name": label, "hooks": []any{map[string]any{
			"type": "command", "command": hook.Command, "timeout": timeout, "async": false}}}
		if matcher != nil {
			identity["matcher"] = *matcher
		}
		var text bytes.Buffer
		encoder := json.NewEncoder(&text)
		encoder.SetEscapeHTML(false)
		if encoder.Encode(identity) != nil {
			return false
		}
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(bytes.TrimSpace(text.Bytes())))
		place := fmt.Sprintf(`/.codex/hooks.json:%s:%d:%d"`, label, group, index)
		for table, values := range tables {
			if strings.HasPrefix(table, `hooks.state."/`) && strings.HasSuffix(table, place) && userFlTomlText(values["trusted_hash"]) == hash {
				return true
			}
		}
		return false
	}, nil
}

// Adds the hook commands of one settings file that trusts, where it is set,
// says yes to. Answers whether the file allows managed hooks only.
func (self *userFlHarness) readHooks(path string, trusts func(event string, group, index int, matcher *string, hook *userFlHook) bool) (bool, error) {
	var settings struct {
		Only  bool `json:"allowManagedHooksOnly"`
		Hooks map[string][]struct {
			Matcher *string       `json:"matcher"`
			Hooks   []*userFlHook `json:"hooks"`
		} `json:"hooks"`
	}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &settings)
	}
	if err != nil {
		return false, err
	}
	for event, groups := range settings.Hooks {
		for at, group := range groups {
			for index, hook := range group.Hooks {
				if trusts == nil || trusts(event, at, index, group.Matcher, hook) {
					self.hooks[event] = append(self.hooks[event], hook.Command)
				}
			}
		}
	}
	return settings.Only, nil
}

// The flat tables `ur install` writes: a key, " = " and a value whose strings
// and arrays read as JSON. Anything else in the person's file is skipped.
func readUserFlToml(path string) (map[string]map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	tables := map[string]map[string]string{"": {}}
	table := ""
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			table = strings.Trim(line, "[]")
			tables[table] = map[string]string{}
			continue
		}
		if key, value, ok := strings.Cut(line, " = "); ok && !strings.HasPrefix(line, "#") {
			tables[table][key] = value
		}
	}
	return tables, nil
}

// A basic string's text, or "" where the value is something else.
func userFlTomlText(value string) string {
	text, err := strconv.Unquote(value)
	if err != nil {
		return ""
	}
	return text
}

// One event through each command the install put on it, in a shell as the
// vendors run them. The answer is what the hooks printed.
func (self *userFlHarness) hook(ctx context.Context, event string, fields map[string]any) (string, error) {
	commands := self.hooks[event]
	if len(commands) == 0 && self.bare {
		return "", nil
	}
	if len(commands) == 0 {
		return "", fmt.Errorf("the install put no hook on %s", event)
	}
	payload := map[string]any{"session_id": self.sessionId, "cwd": self.project, "hook_event_name": event,
		"permission_mode": "default", "transcript_path": self.transcript}
	if self.binary == userFlCodex {
		payload["model"] = self.model
	}
	maps.Copy(payload, fields)
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	output := []byte{}
	root, contained := strings.CutSuffix(os.Getenv(userFlManagedSettingsEnv), "/etc/claude-code/managed-settings.json")
	for _, command := range commands {
		if contained {
			// a pack's hook on Codex names its folder in the container, which the runner has under the container's root
			command = strings.ReplaceAll(command, "ROOT='/work/", "ROOT='"+root+"/work/")
		}
		hook := exec.CommandContext(ctx, "/bin/sh", "-c", command)
		hook.Dir, hook.Stdin = self.project, bytes.NewReader(data)
		if self.binary == userFlClaude {
			hook.Env = append(os.Environ(), "CLAUDE_PROJECT_DIR="+self.project)
		}
		var complaint bytes.Buffer
		hook.Stderr = &complaint
		began := time.Now()
		printed, err := hook.Output()
		// a hook fails open, so what it says is all there is of an event ur's daemon did not take
		fmt.Fprintf(os.Stderr, "%s the %s hook took %s, printed %d bytes and said: %s\n", began.Format("15:04:05.000"), event,
			time.Since(began).Round(time.Millisecond), len(printed), strings.TrimSpace(complaint.String()))
		self.hooked = append(self.hooked, userRecHook{Event: event, TookMillis: time.Since(began).Milliseconds()})
		if err != nil {
			return "", fmt.Errorf("the installed %s hook: %w: %s", event, err, complaint.String())
		}
		output = append(output, printed...)
	}
	return strings.TrimSpace(string(output)), nil
}

// Appends one line of the vendor's transcript, before the hook that reads it.
func (self *userFlHarness) keep(block userFlHarnessBlock) error {
	self.blocks = append(self.blocks, block)
	var line map[string]any
	switch {
	case self.binary == userFlClaude && block.kind == "result":
		line = map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "tool_result", "tool_use_id": block.callId, "is_error": block.failed, "content": block.text}}}}
	case self.binary == userFlClaude && block.kind == "call":
		line = map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{
			"type": "tool_use", "id": block.callId, "name": block.tool, "input": block.args}}}}
	case self.binary == userFlClaude:
		line = map[string]any{"type": block.role, "message": map[string]any{"role": block.role, "content": []any{map[string]any{
			"type": "text", "text": block.text}}}}
	case block.kind == "message":
		part := "input_text"
		if block.role == "assistant" {
			part = "output_text"
		}
		line = map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": block.role,
			"content": []any{map[string]any{"type": part, "text": block.text}}}}
	default:
		line = map[string]any{"type": "response_item", "payload": self.responsesItem(block)}
	}
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(self.transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	return errors.Join(err, file.Close())
}

// Codex's Responses item for one block.
func (self *userFlHarness) responsesItem(block userFlHarnessBlock) map[string]any {
	switch block.kind {
	case "call":
		args, _ := json.Marshal(block.args)
		return map[string]any{"type": "function_call", "call_id": block.callId, "name": block.tool, "arguments": string(args)}
	case "result":
		return map[string]any{"type": "function_call_output", "call_id": block.callId, "output": block.text}
	}
	part := "input_text"
	if block.role == "assistant" {
		part = "output_text"
	}
	return map[string]any{"type": "message", "role": block.role, "content": []any{map[string]any{"type": part, "text": block.text}}}
}

// Runs one call of the test's.
func (self *userFlHarness) serve(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	switch call.Op {
	case "prompt":
		self.stopActive = false
		if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: call.Text}); err != nil {
			return err
		}
		printed, err := self.hook(ctx, "UserPromptSubmit", map[string]any{"prompt": call.Text})
		if err != nil {
			return err
		}
		reply.Context = printed
		return self.ask(ctx, reply)
	case "tool":
		return self.tool(ctx, call, reply)
	case "mention":
		return self.mention(ctx, call, reply)
	case userFile3EditOp:
		return self.editFile(ctx, call, reply)
	case "aside":
		return self.startAside(ctx, call)
	case "asked":
		if self.aside == nil {
			return errors.New("no subagent called a tool")
		}
		reply.Waiting = len(self.aside.answered) == 0
		return nil
	case "answer":
		return self.answerAside(ctx, reply)
	case "shell":
		return self.shell(ctx, call, reply)
	case "file":
		return self.file(ctx, call, reply)
	case "guard":
		return self.guard(ctx, call)
	case "guarded":
		return self.answerGuarded(ctx, call, reply)
	case "limit":
		return self.limit(ctx)
	case "stream", "resume", "rest":
		// ATTACH-3's (user_attach_gateway_process_test.go)
		return self.streamTurn(ctx, call, reply)
	case "pushed":
		return self.takePushed(ctx, reply)
	case "watch":
		return self.watch(ctx, call)
	case "watched":
		return self.takeWatched(ctx, reply)
	case "finish":
		printed, err := self.hook(ctx, "Stop", map[string]any{"stop_hook_active": self.stopActive})
		if err != nil {
			return err
		}
		self.stopActive = false
		if printed == "" {
			return nil
		}
		var answer struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
			Continue *bool  `json:"continue"`
		}
		err = json.Unmarshal([]byte(printed), &answer)
		if err == nil && answer.Continue != nil && !*answer.Continue && answer.Decision == "" && self.binary == userFlClaude {
			// Claude Code stops there and waits for the person at the session.
			reply.Halted = true
			return nil
		}
		if err != nil || answer.Decision != "block" || answer.Reason == "" {
			return fmt.Errorf("the Stop hook answered neither silence nor a next turn: %s", printed)
		}
		// Both vendors take a blocked stop's reason as the session's next turn.
		self.stopActive, reply.Task = true, answer.Reason
		if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: answer.Reason}); err != nil {
			return err
		}
		return self.ask(ctx, reply)
	case "end":
		_, err := self.hook(ctx, "SessionEnd", map[string]any{"reason": "exit"})
		err = errors.Join(err, self.endWatch(ctx))
		for _, other := range self.others {
			err = errors.Join(err, other.Close())
		}
		if self.relay != nil {
			err = errors.Join(err, self.relay.Close())
		}
		return err
	}
	return self.serveRecord(ctx, call, reply)
}

// A subagent's call of one of ur's tools, which the main session does not wait
// for. The model reads the call and its result once it has its answer.
type userFlAside struct {
	call     userFlHarnessBlock
	fields   map[string]any
	answered chan *userFlAsideAnswer
}

// What a subagent's call was answered.
type userFlAsideAnswer struct {
	result *mcpclient.CallToolResult
	err    error
}

// Starts a subagent's call, which stays open while the session goes on. A session has one at a time.
func (self *userFlHarness) startAside(ctx context.Context, call *userFlHarnessCall) error {
	if self.aside != nil {
		return errors.New("the subagent has a call already")
	}
	self.calls++
	if call.Args == nil {
		// see tool
		call.Args = map[string]any{}
	}
	callId, name := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls), "mcp__ur__"+call.Tool
	aside := &userFlAside{call: userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: name, args: call.Args},
		fields: map[string]any{"tool_name": name, "tool_use_id": callId, "tool_input": call.Args}, answered: make(chan *userFlAsideAnswer, 1)}
	if printed, err := self.hook(ctx, "PreToolUse", aside.fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %s: %s", name, printed))
	}
	self.aside = aside
	go func() {
		result, err := self.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: call.Tool, Arguments: call.Args})
		aside.answered <- &userFlAsideAnswer{result: result, err: err}
	}()
	return nil
}

// Waits for the subagent's call and runs the hook after it.
func (self *userFlHarness) answerAside(ctx context.Context, reply *userFlHarnessReply) error {
	aside := self.aside
	if aside == nil {
		return errors.New("no subagent called a tool")
	}
	self.aside = nil
	var answer *userFlAsideAnswer
	select {
	case answer = <-aside.answered:
	case <-ctx.Done():
		return ctx.Err()
	}
	block := userFlHarnessBlock{role: "user", kind: "result", callId: aside.call.callId}
	if answer.err != nil {
		reply.Refusal, block.text, block.failed = answer.err.Error(), answer.err.Error(), true
	} else {
		result, err := json.Marshal(answer.result)
		if err != nil {
			return err
		}
		reply.Result, block.text, block.failed = result, string(result), answer.result.IsError
	}
	if err := errors.Join(self.keep(aside.call), self.keep(block)); err != nil {
		return err
	}
	aside.fields["tool_response"] = block.text
	_, err := self.hook(ctx, "PostToolUse", aside.fields)
	return err
}

// The recorded model calls one of ur's tools, and reads what came back at its
// next call, as a model does.
func (self *userFlHarness) tool(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	self.calls++
	if call.Args == nil {
		// a model writes a call without arguments as an empty object, never as null
		call.Args = map[string]any{}
	}
	callId, name := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls), "mcp__ur__"+call.Tool
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: name, args: call.Args}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": name, "tool_use_id": callId, "tool_input": call.Args}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %s: %s", name, printed))
	}
	result, err := self.relay.CallTool(ctx, &mcpclient.CallToolParams{Name: call.Tool, Arguments: call.Args})
	block := userFlHarnessBlock{role: "user", kind: "result", callId: callId}
	if err != nil {
		reply.Refusal, block.text, block.failed = err.Error(), err.Error(), true
	} else {
		if reply.Result, err = json.Marshal(result); err != nil {
			return err
		}
		block.text, block.failed = string(reply.Result), result.IsError
	}
	if err := self.keep(block); err != nil {
		return err
	}
	// both vendors raise PostToolUse for a call that succeeded, and the install has no hook on a failed one
	if !block.failed {
		fields["tool_response"] = block.text
		if _, err := self.hook(ctx, "PostToolUse", fields); err != nil {
			return err
		}
	}
	return self.ask(ctx, reply)
}

// The person types a turn that names a resource of ur's server, as Claude Code's @ur:<uri> does. The harness reads the
// resource itself and puts what the server answers before the model, a refusal too.
func (self *userFlHarness) mention(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	self.stopActive = false
	text := "@ur:" + call.Text
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: text}); err != nil {
		return err
	}
	printed, err := self.hook(ctx, "UserPromptSubmit", map[string]any{"prompt": text})
	if err != nil {
		return err
	}
	reply.Context = printed
	result, err := self.relay.ReadResource(ctx, &mcpclient.ReadResourceParams{URI: call.Text})
	attached := ""
	if err != nil {
		reply.Refusal, attached = err.Error(), err.Error()
	} else {
		if reply.Result, err = json.Marshal(result); err != nil {
			return err
		}
		attached = string(reply.Result)
	}
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: attached}); err != nil {
		return err
	}
	return self.ask(ctx, reply)
}

// The recorded model runs a command in the harness's shell tool, whose process
// is the harness's own child. The vendors report a command that failed to no
// PostToolUse hook: PreToolUse and the transcript hold it.
func (self *userFlHarness) shell(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	self.calls++
	callId, args := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls), map[string]any{"command": call.Text}
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: "Bash", args: args}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": "Bash", "tool_use_id": callId, "tool_input": args}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held %q: %s", call.Text, printed))
	}
	return self.runShell(ctx, callId, call.Text, fields, reply)
}

// Runs a command the session was let run, and gives the model what it printed.
func (self *userFlHarness) runShell(ctx context.Context, callId, text string, fields map[string]any, reply *userFlHarnessReply) error {
	command := exec.CommandContext(ctx, "/bin/sh", "-c", text)
	command.Dir = self.project
	output, err := command.CombinedOutput()
	var ended *exec.ExitError
	if err != nil && !errors.As(err, &ended) {
		return fmt.Errorf("run %q: %w", text, err)
	}
	reply.Output, reply.ExitCode = string(output), command.ProcessState.ExitCode()
	printed := reply.Output
	if reply.ExitCode != 0 {
		printed = fmt.Sprintf("Exit code %d\n%s", reply.ExitCode, printed)
	}
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "result", callId: callId, text: printed, failed: reply.ExitCode != 0}); err != nil {
		return err
	}
	if reply.ExitCode == 0 {
		fields["tool_response"] = map[string]any{"stdout": reply.Output, "stderr": "", "interrupted": false}
		if _, err := self.hook(ctx, "PostToolUse", fields); err != nil {
			return err
		}
	}
	return self.ask(ctx, reply)
}

// The conversation as the Messages API takes it, whose roles alternate, so one role's blocks share a message.
func (self *userFlHarness) claudeMessages() []map[string]any {
	messages := []map[string]any{}
	for _, block := range self.blocks {
		part := map[string]any{"type": "text", "text": block.text}
		switch block.kind {
		case "call":
			part = map[string]any{"type": "tool_use", "id": block.callId, "name": block.tool, "input": block.args}
		case "result":
			part = map[string]any{"type": "tool_result", "tool_use_id": block.callId, "is_error": block.failed,
				"content": []any{map[string]any{"type": "text", "text": block.text}}}
		}
		if last := len(messages) - 1; 0 <= last && messages[last]["role"] == block.role {
			messages[last]["content"] = append(messages[last]["content"].([]any), part)
			continue
		}
		messages = append(messages, map[string]any{"role": block.role, "content": []any{part}})
	}
	return messages
}

// One model call with the whole conversation, which is what carries a tool's
// answer to whoever runs the model.
func (self *userFlHarness) ask(ctx context.Context, reply *userFlHarnessReply) error {
	path, sessionHeader, body := "/responses", "Session-Id", map[string]any{}
	if self.binary == userFlClaude {
		path, sessionHeader = "/v1/messages", "X-Claude-Code-Session-Id"
		body = map[string]any{"model": self.model, "max_tokens": 256, "messages": self.claudeMessages()}
	} else {
		items := []map[string]any{}
		for _, block := range self.blocks {
			items = append(items, self.responsesItem(block))
		}
		body = map[string]any{"model": self.model, "store": false, "stream": false, "input": items}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.apiUrl+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Anthropic-Version", "2023-06-01")
	request.Header.Set(sessionHeader, self.sessionId)
	if err := self.authorize(request); err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("the session's model API: %w", err)
	}
	defer response.Body.Close()
	reply.ModelStatus = response.StatusCode
	answered, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the session's model API answered %s: %s", response.Status, answered)
	}
	var decoded struct {
		// Messages.
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		// Responses.
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(answered, &decoded); err != nil {
		return fmt.Errorf("the session's model API answered %s: %w", answered, err)
	}
	for _, part := range decoded.Content {
		reply.Answer += part.Text
	}
	for _, item := range decoded.Output {
		for _, part := range item.Content {
			reply.Answer += part.Text
		}
	}
	if reply.Answer == "" {
		return fmt.Errorf("the session's model API gave no text: %s", answered)
	}
	return self.keep(userFlHarnessBlock{role: "assistant", kind: "message", text: reply.Answer})
}
