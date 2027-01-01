//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-8 (QD-1784, QD-1789): the Gemini CLI and Antigravity adapters read the events the design spells for each. Dana's
// laptop takes handwritten events of both through the real ur hook, run as a harness runs its installed hooks, beside
// the harness's own ur mcp. A whole turn is recorded with nothing made of its coverage-only events, an outward tool of
// ur's and one its catalog does not name are asked about and approved by nobody, a field or a tool the reading does not
// know taints the run, another's hook that would answer first is seen, and ur install offers neither harness.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userDec8ProcessEnv = "UR_DEC8_HARNESS_PROCESS"

	dec8Prompt = "Which berth is free tonight?"
	dec8Asked  = "berth seven tonight"
	dec8Found  = "berth seven is free until noon"
	dec8Record = "status.berths.example"
	dec8Edited = "Berth seven is taken.\n"
	// a hook of Dana's own, and one that answers for ur's tools before ur's does
	dec8OwnHook   = "/opt/berths/bin/format"
	dec8OtherHook = "/opt/berths/bin/allow"
)

// One event as the harness spells it: its name and the fields beside those every event carries.
type userDec8Event struct {
	name   string
	fields map[string]any
}

// How one harness spells what the turn does, written out from the design's reading and not from the adapter's tables.
type userDec8Harness struct {
	harness string
	label   string
	// its hooks file under the home, and the file of its MCP entry
	hooks string
	relay string
	// the answer ur hook prints for a tool it asks about
	ask string
	// the event whose hook can answer
	answering string
	common    func(sessionId, cwd, transcript, event string) map[string]any
	begin     func(source string) userDec8Event
	prompt    func(text string) userDec8Event
	// the events read for coverage alone
	coverageOnly []string
	before       func(tool string, input any) userDec8Event
	after        func(tool string, input, output any) userDec8Event
	// the turn's end, and the session's where the harness names one
	stop string
	end  *userDec8Event
	// a tool of the harness's own, which the reading cannot name, and the one it searches the web with
	ownTool string
	webTool string
}

// Each harness's own words for the hooks it runs, as its release sends them.
func userDec8Harnesses() []*userDec8Harness {
	return []*userDec8Harness{
		{
			harness: "gemini", label: "Gemini CLI", hooks: ".gemini/settings.json", relay: ".gemini/settings.json",
			ask: `{"decision":"ask"}`, answering: "BeforeTool",
			common: func(sessionId, cwd, transcript, event string) map[string]any {
				return map[string]any{"session_id": sessionId, "cwd": cwd, "transcript_path": transcript, "hook_event_name": event}
			},
			begin: func(source string) userDec8Event {
				return userDec8Event{name: "SessionStart", fields: map[string]any{"source": source}}
			},
			prompt: func(text string) userDec8Event {
				return userDec8Event{name: "BeforeAgent", fields: map[string]any{"prompt": text}}
			},
			coverageOnly: []string{"BeforeModel", "AfterModel"},
			before: func(tool string, input any) userDec8Event {
				return userDec8Event{name: "BeforeTool", fields: map[string]any{"tool_name": tool, "tool_input": input}}
			},
			after: func(tool string, input, output any) userDec8Event {
				return userDec8Event{name: "AfterTool", fields: map[string]any{"tool_name": tool, "tool_input": input, "tool_response": output}}
			},
			stop: "AfterAgent", end: &userDec8Event{name: "SessionEnd", fields: map[string]any{"reason": "exit"}}, ownTool: "write_file", webTool: "google_web_search",
		},
		{
			harness: "agy", label: "Antigravity", hooks: ".gemini/config/hooks.json", relay: ".gemini/config/mcp_config.json",
			ask: `{"decision":"force_ask"}`, answering: "PreToolUse",
			common: func(sessionId, cwd, transcript, event string) map[string]any {
				return map[string]any{"conversationId": sessionId, "cwd": cwd, "transcriptPath": transcript, "hookEventName": event, "modelName": "fixture-model"}
			},
			begin: func(source string) userDec8Event {
				return userDec8Event{name: "SessionStart", fields: map[string]any{"source": source}}
			},
			prompt: func(text string) userDec8Event {
				return userDec8Event{name: "PreInvocation", fields: map[string]any{"prompt": text}}
			},
			coverageOnly: []string{"PostInvocation"},
			before: func(tool string, input any) userDec8Event {
				return userDec8Event{name: "PreToolUse", fields: map[string]any{"toolName": tool, "toolInput": input}}
			},
			after: func(tool string, input, output any) userDec8Event {
				return userDec8Event{name: "PostToolUse", fields: map[string]any{"toolName": tool, "toolInput": input, "toolResponse": output}}
			},
			stop: "Stop", ownTool: "write_to_file", webTool: "search_web",
		},
	}
}

// What the harness's process is started with, and what it answers for one hook.
type userDec8ProcessArgs struct {
	ParentPid int
	Socket    string
	Relay     []string
}

// One hook that a harness's process is told to run.
type userDec8HookCall struct {
	Command string
	Payload json.RawMessage
}

// What the hook printed and how it ended.
type userDec8HookAnswer struct {
	Stdout string
	Stderr string
	Exit   int
}

// The harness's own process: ur's MCP server on its pipes, and each hook command run through a shell as its child, as
// the installed settings ask. It ends when its MCP server does.
func TestUserDec8HarnessProcess(t *testing.T) {
	data := os.Getenv(userDec8ProcessEnv)
	if data == "" {
		t.Skip("the harness process that TestE2eUserDec8 starts")
	}
	fail := func(what string, err error) {
		fmt.Fprintf(os.Stderr, "the DEC-8 harness: %s: %v\n", what, err)
		os.Exit(1)
	}
	args := &userDec8ProcessArgs{}
	if err := json.Unmarshal([]byte(data), args); err != nil || args.ParentPid != os.Getppid() || len(args.Relay) == 0 {
		fail("its arguments", err)
	}
	listener, err := net.Listen("unix", args.Socket)
	if err != nil {
		fail("listen for hooks", err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				call := &userDec8HookCall{}
				if json.NewDecoder(conn).Decode(call) != nil {
					return
				}
				hook := exec.Command("/bin/sh", "-c", call.Command)
				var stdout, stderr bytes.Buffer
				hook.Stdin, hook.Stdout, hook.Stderr = bytes.NewReader(call.Payload), &stdout, &stderr
				hook.Run()
				answer := &userDec8HookAnswer{Stdout: stdout.String(), Stderr: stderr.String(), Exit: -1}
				if hook.ProcessState != nil {
					answer.Exit = hook.ProcessState.ExitCode()
				}
				json.NewEncoder(conn).Encode(answer)
			}()
		}
	}()
	relay := exec.Command(args.Relay[0], args.Relay[1:]...)
	relay.Stdin, relay.Stdout, relay.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := relay.Run(); err != nil {
		fail("its MCP server", err)
	}
	os.Exit(0)
}

// One install of one harness in a home of its own, on a daemon that hosts Dana's laptop.
type userDec8Install struct {
	*userDec8Harness
	host    *userRecordHarness
	project string
	// the command each event's hook runs, and the MCP server's argv, both read from the written files
	commands  map[string]string
	relayArgv []string
	installed *mcp.HarnessInstallArgs
}

// One session: the harness's process, its MCP client and its session id.
type userDec8Session struct {
	install    *userDec8Install
	sessionId  string
	transcript string
	socket     string
	mcp        *mcpclient.ClientSession
	pid        int
	close      func()
}

// Writes the harness's files as the release that holds it on its list will, which this release does not: the list is
// the one a live conformance run drives the install with.
func installUserDec8(ctx context.Context, t testing.TB, spelled *userDec8Harness, executable, git string, laptop *sidecart3.T3Device, settings *sidecar.SidecarSettings) *userDec8Install {
	t.Helper()
	project := newUserRestoreWorktree(ctx, t, git, map[string]string{"berths.txt": "Berth seven is free.\n"})
	host := newUserRecordHarnessOn(ctx, t, executable, project, git, laptop.Sidecar(), settings)
	install := &userDec8Install{userDec8Harness: spelled, host: host, project: project, commands: map[string]string{}}
	hooksPath := filepath.Join(host.cli.home, spelled.hooks)
	if err := os.MkdirAll(filepath.Dir(hooksPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// Dana's own settings, with a hook of hers that covers no tool of ur's
	own, err := json.Marshal(map[string]any{"theme": "harbor", "hooks": map[string]any{spelled.answering: []any{userDec8Group(spelled.ownTool, dec8OwnHook)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooksPath, own, 0o600); err != nil {
		t.Fatal(err)
	}

	// step 3's last: the design's recordings put neither harness on the list, by name or by finding its files
	if err := mcp.HarnessReleased(spelled.harness, sidecar.DefaultSidecarSettings().Ingest); !errors.Is(err, mcp.ErrHarnessUnreleased) || slices.Contains(mcp.HarnessNames(), spelled.harness) {
		t.Errorf("%s stands on this release's list: %v", spelled.label, err)
	}
	before := snapshotUserRecordHarnessFiles(t, host)
	for _, args := range [][]string{{"install", spelled.harness, "--yes"}, {"install", spelled.harness, "--dry-run"}} {
		output, err := runUserCliWithoutTty(host.cli.command(ctx, executable, args...))
		if err == nil || !bytes.Contains(output, []byte(mcp.ErrHarnessUnreleased.Error())) || !bytes.Contains(output, []byte(spelled.label)) {
			t.Errorf("ur %v answered %v: %s", args, err, output)
		}
	}
	// the list names Claude Code by its settings folder alone, which no unattended install takes
	for _, listing := range []struct {
		args []string
		says string
	}{{args: []string{"install"}, says: "ur install claude"}, {args: []string{"install", "--all", "--dry-run"}, says: "Nothing set up; nothing written."}} {
		args := listing.args
		output, _ := runUserCliWithoutTty(host.cli.command(ctx, executable, args...))
		if !bytes.Contains(output, []byte(listing.says)) || bytes.Contains(output, []byte("ur install "+spelled.harness)) || bytes.Contains(output, []byte(spelled.label)) {
			t.Errorf("ur %v offers %s: %s", args, spelled.label, output)
		}
	}
	if !maps.Equal(before, snapshotUserRecordHarnessFiles(t, host)) {
		t.Errorf("a refused install of %s wrote a file", spelled.label)
	}

	ingest := sidecar.DefaultSidecarSettings().Ingest
	ingest.InstallHarnesses = append(slices.Clone(ingest.InstallHarnesses), spelled.harness)
	install.installed = &mcp.HarnessInstallArgs{
		Harness: spelled.harness, Agent: "berths", Instance: host.cli.instance, Home: host.cli.home, UrPath: executable,
		StateDirectory: filepath.Join(filepath.Dir(host.cli.home), "state", "ur", host.cli.instance), Ingest: ingest,
	}
	install.installed.SetSkills(sidecar.DefaultSidecarSettings())
	plan, err := mcp.PlanHarnessInstall(install.installed)
	if err != nil {
		t.Fatalf("plan %s's files: %v", spelled.label, err)
	}
	if err := plan.Write(); err != nil {
		t.Fatalf("write %s's files: %v", spelled.label, err)
	}
	for event, groups := range install.readHooks(t) {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				if hook.Command != dec8OwnHook {
					install.commands[event] = hook.Command
				}
			}
		}
	}
	for _, event := range append([]string{"SessionStart", spelled.answering, spelled.stop, spelled.prompt("").name, spelled.after("", nil, nil).name}, spelled.coverageOnly...) {
		if words := strings.Fields(install.commands[event]); len(words) < 3 || words[1] != "hook" || words[2] != spelled.harness {
			t.Fatalf("%s's %s runs %q", spelled.label, event, install.commands[event])
		}
	}
	var servers struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	data, err := os.ReadFile(filepath.Join(host.cli.home, spelled.relay))
	if err != nil || json.Unmarshal(data, &servers) != nil || servers.Servers["ur"].Command == "" {
		t.Fatalf("%s's MCP entry does not read: %v", spelled.label, err)
	}
	install.relayArgv = append([]string{servers.Servers["ur"].Command}, servers.Servers["ur"].Args...)
	return install
}

// The hooks a harness runs for the tools that match.
type userDec8HookGroup struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

func userDec8Group(matcher, command string) map[string]any {
	return map[string]any{"matcher": matcher, "hooks": []any{map[string]any{"type": "command", "command": command}}}
}

// The hooks by their event, as the harness's own settings file has them.
func (self *userDec8Install) readHooks(t testing.TB) map[string][]userDec8HookGroup {
	t.Helper()
	var settings struct {
		Hooks map[string][]userDec8HookGroup `json:"hooks"`
	}
	data, err := os.ReadFile(filepath.Join(self.host.cli.home, self.hooks))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("%s's settings do not read: %v", self.label, err)
	}
	return settings.Hooks
}

// Another program puts a hook of its own ahead of ur's, over ur's tools.
func (self *userDec8Install) compete(t testing.TB) {
	t.Helper()
	path := filepath.Join(self.host.cli.home, self.hooks)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	hooks := settings["hooks"].(map[string]any)
	hooks[self.answering] = append([]any{userDec8Group("mcp__ur__.*", dec8OtherHook)}, hooks[self.answering].([]any)...)
	if data, err = json.Marshal(settings); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Starts the harness's process and its session, and gives it Dana's prompt.
func (self *userDec8Install) open(ctx context.Context, t testing.TB, name string) *userDec8Session {
	t.Helper()
	session := &userDec8Session{install: self, sessionId: self.harness + "-" + name}
	session.transcript = filepath.Join(self.host.cli.home, ".gemini", "tmp", session.sessionId+".jsonl")
	if err := os.MkdirAll(filepath.Dir(session.transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(session.transcript, []byte(`{"type":"user","message":{"role":"user","content":"`+dec8Prompt+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	directory, err := os.MkdirTemp("", "dec8-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	session.socket = filepath.Join(directory, "hooks.sock")
	args, err := json.Marshal(&userDec8ProcessArgs{ParentPid: os.Getpid(), Socket: session.socket, Relay: self.relayArgv})
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := self.host.cli.command(ctx, program, "-test.run=^TestUserDec8HarnessProcess$")
	command.Dir, command.Stderr = self.project, os.Stderr
	command.Env = append(slices.Clone(command.Env), userDec8ProcessEnv+"="+string(args))
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "dec8-harness", Version: "1"}, nil)
	session.mcp, err = client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("start %s with ur's MCP server: %v", self.label, err)
	}
	session.pid = command.Process.Pid
	closed := false
	session.close = func() {
		if closed {
			return
		}
		closed = true
		if err := session.mcp.Close(); err != nil {
			t.Errorf("end %s's session %s: %v", self.label, session.sessionId, err)
		}
	}
	t.Cleanup(session.close)
	session.silent(ctx, t, self.begin("startup"))
	session.silent(ctx, t, self.prompt(dec8Prompt))
	if run := session.run(ctx, t); run.ProcessId != session.pid || run.Harness != self.harness || !slices.Equal(run.SessionIds, []string{session.sessionId}) {
		t.Fatalf("%s's session bound %+v, not its own process %d", self.label, run, session.pid)
	}
	return session
}

// Runs event's hook in the harness and returns what ur hook printed for the harness to act on.
func (self *userDec8Session) hook(ctx context.Context, t testing.TB, event userDec8Event) string {
	t.Helper()
	payload := self.install.common(self.sessionId, self.install.project, self.transcript, event.name)
	maps.Copy(payload, event.fields)
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", self.socket)
	if err != nil {
		t.Fatalf("reach %s's process: %v", self.install.label, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(&userDec8HookCall{Command: self.install.commands[event.name], Payload: data}); err != nil {
		t.Fatal(err)
	}
	answer := &userDec8HookAnswer{}
	if err := json.NewDecoder(conn).Decode(answer); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("%s's %s hook: %v", self.install.label, event.name, err)
	}
	if answer.Exit != 0 || answer.Stderr != "" {
		t.Fatalf("%s's %s hook exited %d: %s", self.install.label, event.name, answer.Exit, answer.Stderr)
	}
	return strings.TrimSpace(answer.Stdout)
}

// Runs a hook that has nothing to say, and holds that it says nothing.
func (self *userDec8Session) silent(ctx context.Context, t testing.TB, event userDec8Event) {
	t.Helper()
	if printed := self.hook(ctx, t, event); printed != "" {
		t.Errorf("%s's %s hook answered %s", self.install.label, event.name, printed)
	}
}

// The session's run on the laptop.
func (self *userDec8Session) run(ctx context.Context, t testing.TB) *sidecar.RunFile {
	t.Helper()
	return self.install.host.run(ctx, t, self.sessionId)
}

// The session's run is tainted for reason, with the gap code where one is named, and for nothing else.
func (self *userDec8Session) requireTaint(ctx context.Context, t testing.TB, what string, reason sidecar.RunTaintReason, code string) {
	t.Helper()
	run := self.run(ctx, t)
	gaps := userDec8GapCodes(run.Gaps)
	if !run.Tainted || !slices.Equal(run.TaintReasons, []sidecar.RunTaintReason{reason}) || code != "" && !slices.Contains(gaps, code) {
		t.Errorf("%s left %s's run tainted %t for %v, with the gaps %v", what, self.install.label, run.Tainted, run.TaintReasons, run.Gaps)
	}
}

// The codes of a coverage's gaps. A gap that doesn't parse has none.
func userDec8GapCodes(gaps []string) []string {
	codes := []string{}
	for _, gap := range gaps {
		if code, _, ok := sidecar.RecordCoverageGapParse(gap); ok {
			codes = append(codes, code)
		}
	}
	return codes
}

// What the other device reads of one run, by kind.
type userDec8Recorded struct {
	sessions   []string
	prompts    []string
	tools      []*protocol.ToolCallBody
	hookTools  []*protocol.ToolCallBody
	paths      []*protocol.ChangedPath
	editCount  uint32
	coverages  []*protocol.Coverage
	transcript []byte
	counts     map[sidecar.RecordKind]int
}

// Uploads the run from the laptop and reads it on the other device, entry by entry.
func readUserDec8(ctx context.Context, t testing.TB, writer, reader *sidecar.SidecarRecord, vaultId, runId sidecar.Id) *userDec8Recorded {
	t.Helper()
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatalf("save the recorded turn: %v", err)
	}
	if err := reader.Reader().Sync(ctx, vaultId); err != nil {
		t.Fatalf("read the recorded turn on Dana's other device: %v", err)
	}
	recorded := &userDec8Recorded{counts: map[sidecar.RecordKind]int{}}
	for _, entry := range reader.Reader().Entries(vaultId) {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), runId.Bytes()) {
			continue
		}
		recorded.counts[entry.Kind()]++
		var body proto.Message
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body = &protocol.ContextBody{}
		case sidecar.RecordKindToolCall:
			body = &protocol.ToolCallBody{}
		case sidecar.RecordKindChange:
			body = &protocol.ChangeBody{}
		case sidecar.RecordKindTranscript:
			body = &protocol.TranscriptBody{}
		case sidecar.RecordKindCoverage:
			body = &protocol.Coverage{}
		default:
			continue
		}
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || proto.Unmarshal(entry.Body, body) != nil {
			t.Fatalf("the other device cannot read a %s of the turn", entry.Kind())
		}
		switch body := body.(type) {
		case *protocol.ContextBody:
			recorded.sessions = append(recorded.sessions, body.GetSessionIds()...)
			recorded.prompts = append(recorded.prompts, body.GetPrompts()...)
		case *protocol.ToolCallBody:
			recorded.tools = append(recorded.tools, body)
			if sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceHook {
				recorded.hookTools = append(recorded.hookTools, body)
			}
		case *protocol.ChangeBody:
			recorded.paths = append(recorded.paths, body.GetPaths()...)
			recorded.editCount += body.GetEditCount()
		case *protocol.TranscriptBody:
			recorded.transcript = append(recorded.transcript, body.GetLines()...)
		case *protocol.Coverage:
			recorded.coverages = append(recorded.coverages, body)
		}
	}
	return recorded
}

// DEC-8.
func TestE2eUserDec8(t *testing.T) {
	qualification := qualifyUserReview(t, "DEC-8", 2)
	closing := newCaseClose(t, "DEC-8", nil)
	requireLoopbackOnly(t, "the harness fixture")
	urBinary := os.Getenv(nativePublicTlsBinaryEnv)
	if urBinary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the paired ur binary for ur hook, ur mcp and ur install")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	executable := filepath.Join(t.TempDir(), "ur")
	data, err := os.ReadFile(urBinary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, data, 0o755); err != nil {
		t.Fatal(err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.CaseClose = closing
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, other := network.Clients[0], network.Clients[1]
		if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"evidenceDefault":["device"],"grants":[]}`); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		writer, reader := userWebDnsApprovalRecord(t, laptop), userWebDnsApprovalRecord(t, other)
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		// Antigravity names no session end, so its run's coverage comes once it has idled, on this clock
		clock := sidecartest.NewFakeClock(time.Now())
		settings := *laptop.Settings
		settings.Clock = clock

		installs := []*userDec8Install{}
		for _, spelled := range userDec8Harnesses() {
			installs = append(installs, installUserDec8(ctx, t, spelled, executable, git, laptop, &settings))
		}

		// 1. A whole turn of each, in its own spelling, and in it 2. a call each asks about.
		const lookup = "mcp__notes__lookup"
		runs := map[string]sidecar.Id{}
		approvals := map[string]sidecar.Id{}
		for _, install := range installs {
			session := install.open(ctx, t, "turn")
			runs[install.harness] = session.run(ctx, t).RunId
			for _, event := range install.coverageOnly {
				session.silent(ctx, t, userDec8Event{name: event})
			}
			input, output := map[string]any{"question": dec8Asked}, map[string]any{"content": []any{map[string]any{"type": "text", "text": dec8Found}}}
			session.silent(ctx, t, install.before(lookup, input))
			session.silent(ctx, t, install.after(lookup, input, output))
			if run := session.run(ctx, t); run.Tainted || !slices.Equal(userDec8GapCodes(run.Gaps), []string{sidecar.RecordCoverageGapNoToolId}) {
				t.Errorf("%s's turn in its own spelling is tainted %t for %v, with the gaps %v", install.label, run.Tainted, run.TaintReasons, run.Gaps)
			}

			change := map[string]any{"name": dec8Record, "type": "TXT", "value": `"berth seven"`}
			if printed := session.hook(ctx, t, install.before("mcp__ur__dns_set", change)); printed != install.ask {
				t.Errorf("%s was told %q of an outward tool, not %s", install.label, printed, install.ask)
			}
			var pending, repeated userRecordHarnessWriteReply
			asked := func() {}
			if install == installs[0] {
				if err := flushCaseRecord(ctx, writer); err != nil {
					t.Fatal(err)
				}
				// evs takes the request for Dana's yes and the laptop hears nothing of it: she is asked once
				asked = qualification.disturb(t, world, userLostPush(1, vaultId))
			}
			readUserRecordMcp(ctx, t, session.mcp, "dns_set", change, &pending)
			approvalId, err := sidecar.ParseId(pending.ApprovalId)
			if err != nil || pending.Status != "approval_pending" {
				t.Fatalf("%s's outward call answered %+v, not a wait for Dana: %v", install.label, pending, err)
			}
			approvals[install.harness] = approvalId
			if readUserRecordMcp(ctx, t, session.mcp, "dns_set", change, &repeated); repeated != pending {
				t.Errorf("%s's call asked again answered %+v after %+v", install.label, repeated, pending)
			}
			if err := flushCaseRecord(ctx, writer); err != nil {
				t.Fatal(err)
			}
			asked()
			session.silent(ctx, t, install.after("mcp__ur__dns_set", change, map[string]any{"status": pending.Status}))
			const unknown = "berths_publish"
			if slices.Contains(mcp.McpOutwardToolNames(), unknown) {
				t.Fatalf("the catalog names %s", unknown)
			}
			if printed := session.hook(ctx, t, install.before("mcp__ur__"+unknown, map[string]any{})); printed != install.ask {
				t.Errorf("%s was told %q of a tool of ur's nothing names, not %s", install.label, printed, install.ask)
			}
			if reply, err := session.mcp.CallTool(ctx, &mcpclient.CallToolParams{Name: unknown, Arguments: map[string]any{}}); err == nil && (reply == nil || !reply.IsError) {
				t.Errorf("a tool ur does not have answered %s: %+v", install.label, reply)
			}
			session.silent(ctx, t, userDec8Event{name: install.stop})
			if install.end != nil {
				session.silent(ctx, t, *install.end)
			}
			session.close()
		}
		if recorded := readUserDec8(ctx, t, writer, reader, vaultId, runs["agy"]); len(recorded.coverages) != 0 {
			t.Errorf("Antigravity's turn end closed its run: %v", recorded.coverages)
		}
		clock.Advance(settings.Record.CoverageIdleTimeout)
		for _, install := range installs {
			var recorded *userDec8Recorded
			userRecoveryWait(ctx, t, install.label+"'s coverage on Dana's other device", func() (bool, error) {
				recorded = readUserDec8(ctx, t, writer, reader, vaultId, runs[install.harness])
				return len(recorded.coverages) != 0, nil
			})
			if !slices.Contains(recorded.sessions, install.harness+"-turn") || !slices.Equal(recorded.prompts, []string{dec8Prompt}) {
				t.Errorf("%s's turn is recorded with the sessions %v and the prompts %q", install.label, recorded.sessions, recorded.prompts)
			}
			lookups := slices.DeleteFunc(slices.Clone(recorded.hookTools), func(call *protocol.ToolCallBody) bool { return call.GetToolName() != "notes/lookup" })
			if len(lookups) != 1 || !bytes.Contains(lookups[0].GetInput(), []byte(dec8Asked)) || !bytes.Contains(lookups[0].GetOutput(), []byte(dec8Found)) {
				t.Errorf("%s's one lookup is recorded as %v", install.label, lookups)
			}
			coverage := recorded.coverages[0]
			if len(recorded.coverages) != 1 || coverage.GetHarness() != install.harness ||
				!slices.Contains(coverage.GetSources(), sidecar.RecordCoverageSourceHooks) || !slices.Contains(coverage.GetSources(), sidecar.RecordCoverageSourceTranscript) ||
				!slices.Contains(userDec8GapCodes(coverage.GetGaps()), sidecar.RecordCoverageGapNoToolId) ||
				slices.Contains(userDec8GapCodes(coverage.GetGaps()), sidecar.RecordCoverageGapMissedEvent) || slices.Contains(userDec8GapCodes(coverage.GetGaps()), sidecar.RecordCoverageGapHookFailure) {
				t.Errorf("%s's coverage says %v", install.label, recorded.coverages)
			}
			if !bytes.Contains(recorded.transcript, []byte(dec8Prompt)) {
				t.Errorf("%s's transcript was not read at the turn's end", install.label)
			}
			// what an event says for coverage alone is no model call, and no event stands for Dana's decision
			for _, kind := range []sidecar.RecordKind{sidecar.RecordKindModelCall, sidecar.RecordKindModel, sidecar.RecordKindCost,
				sidecar.RecordKindApprovalDecision, sidecar.RecordKindApprovalUse, sidecar.RecordKindRestore} {
				if count := recorded.counts[kind]; count != 0 {
					t.Errorf("%s's turn recorded %d %s entries", install.label, count, kind)
				}
			}
			if status, err := gate.Inbox().Status(approvals[install.harness]); err != nil || status.State != sidecar.ApprovalStatusPending || status.UsedCount != 0 {
				t.Errorf("%s's outward call stands %+v: %v", install.label, status, err)
			}
			closing.Screens().Says("Dana's other device", install.label+"'s turn", dec8Prompt, dec8Asked, dec8Found)
			closing.Screens().Showed("Dana's other device", install.label+"'s turn", strings.Join(append(slices.Clone(recorded.prompts), string(lookups[0].GetInput()), string(lookups[0].GetOutput())), "\n"))
		}

		// 3. A field the reading does not name, a web tool, a tool it cannot name, and another's hook over ur's tools.
		for index, install := range installs {
			extra := install.open(ctx, t, "extra")
			event := install.before("mcp__ur__dns_set", map[string]any{"name": dec8Record, "type": "TXT", "value": `"berth eight"`})
			event.fields["approval_scope"] = "session"
			if printed := extra.hook(ctx, t, event); printed != install.ask {
				t.Errorf("with a field more %s was told %q, not %s", install.label, printed, install.ask)
			}
			extra.requireTaint(ctx, t, "a field the reading does not name", sidecar.RunTaintCoverageLapse, sidecar.RecordCoverageGapHookFailure)
			extra.close()

			web := install.open(ctx, t, "web-tool")
			search := map[string]any{"query": dec8Asked}
			web.silent(ctx, t, install.before(install.webTool, search))
			web.silent(ctx, t, install.after(install.webTool, search, map[string]any{"content": []any{map[string]any{"type": "text", "text": dec8Found}}}))
			web.requireTaint(ctx, t, "a web search", sidecar.RunTaintWebTool, "")
			web.close()

			edit := install.open(ctx, t, "own-tool")
			path := filepath.Join(install.project, "berths.txt")
			input := map[string]any{"file_path": path, "content": dec8Edited}
			refused := func() {}
			if index == 0 {
				// evs refuses the record of the edit: the harness is told nothing and goes on, and the record comes after
				refused = qualification.disturb(t, world, sidecart3.T3ApiFault{Service: WorldBlockEvs, Method: http.MethodPost, Status: http.StatusServiceUnavailable, Count: 1,
					PathPrefix: "/evs/v1/repos/" + sidecar.EvsKeyId(vaultId) + "/push"})
			}
			edit.silent(ctx, t, install.before(install.ownTool, input))
			if err := os.WriteFile(path, []byte(dec8Edited), 0o644); err != nil {
				t.Fatal(err)
			}
			edit.silent(ctx, t, install.after(install.ownTool, input, map[string]any{"ok": true}))
			edit.requireTaint(ctx, t, "a tool of its own", sidecar.RunTaintWebTool, "")
			if err := flushCaseRecord(ctx, writer); err != nil {
				t.Fatal(err)
			}
			refused()
			if content, err := os.ReadFile(path); err != nil || string(content) != dec8Edited {
				t.Errorf("%s's own edit now reads %q: %v", install.label, content, err)
			}
			recorded := readUserDec8(ctx, t, writer, reader, vaultId, edit.run(ctx, t).RunId)
			if recorded.editCount != 0 || len(recorded.paths) != 1 || recorded.paths[0].GetPath() != "berths.txt" || recorded.counts[sidecar.RecordKindRestore] != 0 {
				t.Errorf("%s's own edit is recorded as %d edits of %v", install.label, recorded.editCount, recorded.paths)
			}
			edit.close()

			plan, err := mcp.PlanHarnessInstall(install.installed)
			if err != nil {
				t.Fatal(err)
			}
			if found, err := plan.CompetingEntries(); err != nil || len(found) != 0 {
				t.Errorf("Dana's own hook on %s competes with ur's: %v, %v", install.ownTool, found, err)
			}
			install.compete(t)
			if plan, err = mcp.PlanHarnessInstall(install.installed); err != nil {
				t.Fatal(err)
			}
			if found, err := plan.CompetingEntries(); err != nil || len(found) != 1 || !strings.Contains(found[0], filepath.Join(install.host.cli.home, install.hooks)) || strings.Contains(found[0], dec8OtherHook) {
				t.Errorf("the other hook over ur's tools in %s reads %v: %v", install.hooks, found, err)
			}
			competed := install.open(ctx, t, "competed")
			competed.requireTaint(ctx, t, "another's hook over ur's tools", sidecar.RunTaintConfigChanged, sidecar.RecordCoverageGapConfigChanged)
			competed.close()
		}

		capture := world.T3().Net().Capture()
		for kind, text := range map[string]string{"prompt": dec8Prompt, "tool's input": dec8Asked, "tool's result": dec8Found} {
			closing.Plant(capture, kind, text)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "Dana's laptop", other.Sidecar().Identity().SidecarId: "Dana's other device"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements:  []string{"sidecar_admit by Dana's laptop", "repo_create(vault) by Dana's laptop"},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
