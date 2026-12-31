//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FL-1 to FL-5 share: a laptop whose daemon hosts ur's hooks, MCP server,
// record and gateway for the recorded harnesses of
// user_fl_harness_process_test.go, a phone that sends them tasks through the
// app and the terminal, and a stand-in for the vendors' model APIs that keeps
// every request.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFlInstance = "floor-case"
	// The project both harnesses are open in, whose name the picker shows.
	userFlProject = "sidecar"
	userFlFixText = "fix the flaky test"
)

// Opens the hook path of both recorded harnesses, as a live run that passed at
// a commit would. The other paths of the same release stay closed.
func openUserFlHarnessPaths(t testing.TB) {
	t.Helper()
	paths := []sidecar.AttachedReleasePathForTest{}
	for binary, client := range userFlHarnessClients {
		paths = append(paths, sidecar.AttachedReleasePathForTest{Binary: binary, Version: client.Version, Path: "hook"})
	}
	sidecar.OpenAttachedReleaseForTest(t, strings.Repeat("5e", 20), paths...)
}

// The vendors' model APIs, outside URnetwork. Each request body is kept whole,
// so a case can say what a vendor was given and what it never was.
type userFlVendorApi struct {
	server    *httptest.Server
	stateLock sync.Mutex
	requests  []string
	refused   []string
}

// Serves Anthropic's Messages and OpenAI's Responses on loopback.
func newUserFlVendorApi(t testing.TB) *userFlVendorApi {
	t.Helper()
	api := &userFlVendorApi{}
	keep := func(request *http.Request) bool {
		body, err := io.ReadAll(request.Body)
		api.stateLock.Lock()
		defer api.stateLock.Unlock()
		if err != nil || request.Header.Get("Authorization") != "Bearer "+userFlOwnPlanToken {
			api.refused = append(api.refused, request.URL.Path)
			return false
		}
		api.requests = append(api.requests, request.URL.String()+"\n"+string(body))
		return true
	}
	answer := func(reply map[string]any) http.HandlerFunc {
		return func(writer http.ResponseWriter, request *http.Request) {
			if !keep(request) {
				http.Error(writer, "no plan", http.StatusUnauthorized)
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			json.NewEncoder(writer).Encode(reply)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /anthropic/v1/messages", answer(map[string]any{"id": "msg_recorded", "type": "message", "role": "assistant",
		"model": userFlOwnModels[userFlClaude], "stop_reason": "end_turn", "usage": map[string]int{"input_tokens": 11, "output_tokens": 7},
		"content": []any{map[string]string{"type": "text", "text": "Recorded answer from the Claude plan."}}}))
	mux.HandleFunc("POST /openai/v1/responses", answer(map[string]any{"id": "resp_recorded", "object": "response", "status": "completed",
		"model": userFlOwnModels[userFlCodex], "usage": map[string]int{"input_tokens": 11, "output_tokens": 7, "total_tokens": 18},
		"output": []any{map[string]any{"type": "message", "id": "msg_recorded", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": "Recorded answer from the ChatGPT plan.", "annotations": []any{}}}}}}))
	mux.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
		func() {
			api.stateLock.Lock()
			defer api.stateLock.Unlock()
			api.refused = append(api.refused, request.URL.Path)
		}()
		http.NotFound(writer, request)
	})
	api.server = httptest.NewServer(mux)
	t.Cleanup(func() {
		api.server.Close()
		if 0 < len(api.refused) {
			t.Errorf("the vendor APIs were asked for something no harness sends: %v", api.refused)
		}
	})
	return api
}

// How many requests the vendors answered.
func (self *userFlVendorApi) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.requests)
}

// Whether any request from index on held text.
func (self *userFlVendorApi) saw(from int, text string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.ContainsFunc(self.requests[from:], func(request string) bool { return strings.Contains(request, text) })
}

// The laptop as `ur daemon` runs it for one network, in the test's process,
// with the person's home, terminal and harness binaries beside it.
type userFlLaptop struct {
	device  *userFlDevice
	cli     *userGatewayCli
	server  *mcp.McpServer
	gateway *sidecar.GatewayServer
	runs    *sidecar.RunStore
	vendor  *userFlVendorApi
	project string
}

// The person's own methods on a control socket, by the caller's real process
// lineage: under a harness the same command is the agent's, not the person's.
func userFlPersonMethods() []*sidecar.DaemonMethod {
	pid := func(call *sidecar.DaemonCall) int {
		if call.Hello == nil {
			return 0
		}
		return int(call.Hello.PeerPid)
	}
	backends := &sidecar.DaemonAgentsBackends{
		UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return pid(call) <= 0 || call.Sidecar == nil || call.Sidecar.HarnessAncestor(ctx, pid(call))
		},
		TaintAncestors: func(ctx context.Context, call *sidecar.DaemonCall) error {
			if pid(call) <= 0 || call.Sidecar == nil {
				return errors.New("the caller's process cannot be read")
			}
			return call.Sidecar.TaintAncestorRuns(ctx, pid(call))
		},
		AncestorRun: func(ctx context.Context, call *sidecar.DaemonCall) (*sidecar.AgentsAncestorRun, error) {
			if pid(call) <= 0 || call.Sidecar == nil {
				return &sidecar.AgentsAncestorRun{Bound: true, Tainted: true}, nil
			}
			return call.Sidecar.AgentsAncestorRun(ctx, pid(call))
		},
	}
	return append(sidecar.DaemonRunsMethods(backends), sidecar.DaemonComputeDisclosureMethods(nil)...)
}

// Starts the laptop's daemon with the wiring cli/cmd_daemon.go gives it. The
// daemon itself runs here because its enrollment is the world's.
func newUserFlLaptop(t testing.TB, ctx context.Context, executable string, device *userFlDevice, router sidecar.InferRouter) *userFlLaptop {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-fl-laptop-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	state, config := filepath.Join(stateRoot, "ur", userFlInstance), filepath.Join(directory, "config")
	units, binaries, project := filepath.Join(config, "systemd", "user"), filepath.Join(directory, "bin"), filepath.Join(directory, userFlProject)
	for _, path := range []string{filepath.Join(home, ".claude"), filepath.Join(home, ".codex"), state, units, binaries, project} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The daemon runs in this process, so an instance-local unit file stands
	// for the one a systemd user manager would hold.
	if err := os.WriteFile(filepath.Join(units, "ur@"+userFlInstance+".service"), []byte("# Fixture daemon runs in the test process.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for binary := range userFlHarnessClients {
		if err := os.Symlink(self, filepath.Join(binaries, binary)); err != nil {
			t.Fatal(err)
		}
	}
	vendor := newUserFlVendorApi(t)
	cli := &userGatewayCli{executable: executable, home: home, instance: userFlInstance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + config,
		"UR_INSTANCE=" + userFlInstance, "PATH=" + strings.Join([]string{binaries, filepath.Dir(executable), "/usr/bin", "/bin"}, ":"),
		"TERM=dumb", "ANTHROPIC_BASE_URL=" + vendor.server.URL + "/anthropic", "OPENAI_BASE_URL=" + vendor.server.URL + "/openai/v1",
	}}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: userFlInstance, Home: home, StateDirectory: state, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", userFlInstance+".sock"), Local: device.settings.LocalSettings,
		LabelRoot: device.settings.UserRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	running := device.Sidecar()
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	settings := mcp.NewMcpServerSettings(device.settings, sidecar.Version)
	warned := &userFlDaemonLog{Logger: settings.Log}
	if warned.Logger == nil {
		warned.Logger = sidecar.NewNoopLogger()
	}
	settings.Log = warned
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the laptop's daemon warned:\n%s", strings.Join(warned.lines(), "\n"))
		}
	})
	server := mcp.NewMcpServer(mcp.DaemonOf(daemon), settings)
	if err := daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	ingest := mcp.NewIngest(&mcp.IngestArgs{Server: server, Home: home, Record: device.settings.Record, FileWatch: device.watch,
		Restore: mcp.NewRestorePoints(&mcp.RestorePointsArgs{Clock: settings.Clock, Ingest: settings.Ingest, Git: git})})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ingest.Close(ctx)
	})
	mcp.NewDaemonMcpCatalog(server, ingest).Install(server)
	mcp.NewDaemonMcpResources(ctx, server).Install()
	mcp.NewHarnessEvidenceStore(settings.Ingest, settings.Clock).Install(server)
	server.Binder().SetConfigCheck(mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{
		StateDirectory: state, Executable: func() (string, error) { return executable, nil }, Ingest: settings.Ingest,
	}).Check)
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	cli.daemon = daemon
	laptop := &userFlLaptop{device: device, cli: cli, server: server, runs: runs, vendor: vendor, project: project}
	networkId := running.Identity().NetworkId
	methods := append(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), userFlPersonMethods()...)
	methods = append(methods, server.DaemonMethods()...)
	methods = append(methods, &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		return map[string]string{"instance": userFlInstance, "version": sidecar.Version}, nil
	}}, &sidecar.DaemonMethod{Name: "status.context", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
		return map[string][]string{"lines": append(server.ReadRefusals(ctx, networkId), server.AttachedRefusals()...)}, nil
	}})
	if router != nil {
		hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
		laptop.gateway = sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: state})
		t.Cleanup(laptop.gateway.Close)
		laptop.gateway.SetHosts(hosts)
		laptop.gateway.SetRunBinder(server.Binder().GatewayRunBinder())
		laptop.gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
		methods = append(methods, laptop.gateway.DaemonMethods()...)
	}
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return laptop
}

// One question a command asks on its terminal, and what the person types. The
// person answers at the prompt's end, which is a yes-or-no unless until says.
type userFlAnswer struct {
	question string
	// an id that stands right after question, in either form (DESIGN-COMPUTE §31.5)
	id    string
	until string
	reply string
}

// Whether asked is what the person answers.
func (self *userFlAnswer) isAsked(asked string) bool {
	if self.id == "" {
		return strings.Contains(asked, self.question)
	}
	return saysUserFlId(asked, self.question, self.id)
}

// Whether text has words and then id, in either form.
func saysUserFlId(text, words, id string) bool {
	parts := strings.Split(text, words)
	return slices.ContainsFunc(parts[1:], func(after string) bool {
		end := strings.IndexFunc(after, isNoUserFlIdLetter)
		if end < 0 {
			end = len(after)
		}
		return sidecar.ToolIdSame(after[:end], id)
	})
}

// Whether text has id anywhere, in either form.
func namesUserFlId(text, id string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(text, isNoUserFlIdLetter), func(word string) bool { return sidecar.ToolIdSame(word, id) })
}

func isNoUserFlIdLetter(letter rune) bool {
	return !strings.ContainsRune("0123456789abcdefABCDEF-", letter)
}

// What a command left behind: all its terminal showed, and how it ended.
type userFlTerminal struct {
	output string
	err    error
}

// Runs a command on a terminal, answering each question once and in order. A
// question that never came is an error. One that was not expected is declined
// and is an error too, since the person here agrees to nothing unread.
func (self *userGatewayCli) converse(ctx context.Context, answers []userFlAnswer, args ...string) *userFlTerminal {
	return self.converseSized(ctx, nil, answers, args...)
}

// As converse, on a terminal that has a size, as a person's window has and a shell of another device's needs.
func (self *userGatewayCli) converseSized(ctx context.Context, size *pty.Winsize, answers []userFlAnswer, args ...string) *userFlTerminal {
	const yesOrNo = "[y/N] "
	cmd := self.command(ctx, self.executable, args...)
	terminal, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return &userFlTerminal{err: fmt.Errorf("open a terminal for ur %v: %w", args, err)}
	}
	defer terminal.Close()
	var output bytes.Buffer
	var problems []error
	read := 0
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		output.Write(buffer[:n])
		for {
			prompt := yesOrNo
			if 0 < len(answers) && answers[0].until != "" {
				prompt = answers[0].until
			}
			asked, _, prompted := bytes.Cut(output.Bytes()[read:], []byte(prompt))
			if !prompted {
				break
			}
			read += len(asked) + len(prompt)
			reply := "n"
			if 0 < len(answers) && answers[0].isAsked(string(asked)) {
				reply, answers = answers[0].reply, answers[1:]
			} else {
				problems = append(problems, fmt.Errorf("ur %v asked what the person did not expect: %s", args, asked[max(0, len(asked)-160):]))
			}
			if _, err := terminal.WriteString(reply + "\n"); err != nil {
				problems = append(problems, fmt.Errorf("answer ur %v: %w", args, err))
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				problems = append(problems, fmt.Errorf("read ur %v: %w", args, readErr))
			}
			break
		}
	}
	err = cmd.Wait()
	casePrinted(cmd, output.String())
	if 0 < len(answers) {
		problems = append(problems, fmt.Errorf("ur %v never asked %q", args, answers[0].question+answers[0].id))
	}
	return &userFlTerminal{output: strings.ReplaceAll(output.String(), "\r\n", "\n"), err: errors.Join(append(problems, err)...)}
}

// Runs a command in a second terminal while the test goes on.
func (self *userGatewayCli) converseAside(ctx context.Context, answers []userFlAnswer, args ...string) <-chan *userFlTerminal {
	done := make(chan *userFlTerminal, 1)
	go func() { done <- self.converse(ctx, answers, args...) }()
	return done
}

// Changes one models setting from the terminal, as the person confirms it.
func (self *userGatewayCli) setModels(t testing.TB, ctx context.Context, args ...string) {
	t.Helper()
	if ended := self.converse(ctx, []userFlAnswer{{question: "set the models key?", reply: "y"}}, append([]string{"models", "set"}, args...)...); ended.err != nil {
		t.Fatalf("ur models set %v: %v\n%s", args, ended.err, ended.output)
	}
}

// The person's reply to the notices of the policy's two search engines, Brave's and then Parallel's. A session on the
// gateway may search with either, so its install asks each once while the person is there to read it (owner decision 1557,
// DESIGN.md §21.7).
func userSearchNoticeAnswers(reply string) []userFlAnswer {
	answers := []userFlAnswer{}
	for _, id := range []string{"search:brave", "search:parallel"} {
		answers = append(answers, userFlAnswer{question: id + " · version 1 · asks before the first search", until: "or anything else for Not now: ", reply: reply})
	}
	return answers
}

// Installs ur into a harness from the terminal, confirming the one preview.
func (self *userFlLaptop) install(t testing.TB, ctx context.Context, binary string, more ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userGateCommandTimeout)
	defer cancel()
	answers := []userFlAnswer{{question: "write these changes to " + binary + "'s files and record its config seal?", reply: "y"}}
	if slices.Contains(more, "--gateway") {
		answers = append(userSearchNoticeAnswers(sidecar.HarnessDisclosureAcknowledgment), answers...)
	}
	ended := self.cli.converse(ctx, answers, append([]string{"install", binary}, more...)...)
	if ended.err != nil || !strings.Contains(ended.output, "installed in "+binary+"; its config is sealed as ") {
		listed, _ := self.cli.command(ctx, self.cli.executable, "models", "--all").CombinedOutput()
		t.Fatalf("ur install %s %v: %v\n%s\nthe laptop's models:\n%s", binary, more, ended.err, ended.output, listed)
	}
	return ended.output
}

// One open session of a recorded harness.
type userFlSession struct {
	laptop    *userFlLaptop
	binary    string
	sessionId string
	cmd       *exec.Cmd
	input     io.WriteCloser
	encoder   *json.Encoder
	decoder   *json.Decoder
	// What it writes to stderr, which a failure prints while it may still be running.
	complaint userParSyncBuffer
	closeOnce sync.Once
	// Its model calls so far, the ur tools it called and those that answered, for
	// what the vendor, the TEE model and the record each have to hold.
	asks     int
	tools    []string
	answered []string
	// Its calls of the tools that the daemon records itself, in order, as the
	// record names them: those refused too.
	observed []string
}

// ur's tools that may change something, of those the recorded sessions call.
// The daemon records each call of one itself, with its outcome, and the hooks
// record the answers of the others.
var userFlObservedTools = []string{"evs_write", "enclave_exec"}

// An observed call as a test names it, by its tool and whether it was refused.
func userFlObserved(name string, refused bool) string {
	if refused {
		return name + " refused"
	}
	return name
}

// Starts a harness as the person types its command, in the project folder.
func (self *userFlLaptop) open(t testing.TB, ctx context.Context, binary, sessionId string, command ...string) *userFlSession {
	t.Helper()
	path := filepath.Join(filepath.Dir(self.project), "bin", command[0])
	if command[0] == "ur" {
		path = self.cli.executable
	}
	return self.openAt(t, ctx, path, binary, sessionId, command[1:]...)
}

// Starts the harness whose program is at path.
func (self *userFlLaptop) openAt(t testing.TB, ctx context.Context, path, binary, sessionId string, arguments ...string) *userFlSession {
	t.Helper()
	session := &userFlSession{laptop: self, binary: binary, sessionId: sessionId}
	session.cmd = self.cli.command(ctx, path, arguments...)
	session.cmd.Dir = self.project
	session.cmd.Env = append(slices.Clone(session.cmd.Env), userFlHarnessEnv+"="+sessionId)
	session.cmd.Stderr = &session.complaint
	input, err := session.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := session.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.cmd.Start(); err != nil {
		t.Fatalf("start %s %v: %v", path, arguments, err)
	}
	session.input, session.encoder, session.decoder = input, json.NewEncoder(input), json.NewDecoder(output)
	t.Cleanup(func() { session.close(t) })
	session.read(t, "start")
	return session
}

// The daemon's log, whose warnings are kept so that a failure explains itself.
type userFlDaemonLog struct {
	sidecar.Logger
	stateLock sync.Mutex
	warnings  []string
}

// See sidecar.Logger.
func (self *userFlDaemonLog) Warningf(format string, args ...any) {
	self.Logger.Warningf(format, args...)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.warnings = append(self.warnings, time.Now().Format("15:04:05.000 ")+fmt.Sprintf(format, args...))
}

// Every warning so far.
func (self *userFlDaemonLog) lines() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.warnings)
}

// The session's next answer. A dead harness reports what it printed.
func (self *userFlSession) read(t testing.TB, op string) *userFlHarnessReply {
	t.Helper()
	reply := &userFlHarnessReply{}
	if err := self.decoder.Decode(reply); err != nil {
		self.input.Close()
		waitErr := self.cmd.Wait()
		t.Fatalf("%s %s ended at %s: %v (%v)\n%s", self.binary, self.sessionId, op, err, waitErr, self.complaint.String())
	}
	if reply.Error != "" {
		t.Fatalf("%s %s at %s: %s\n%s", self.binary, self.sessionId, op, reply.Error, self.complaint.String())
	}
	return reply
}

// Has the harness make one call, and reads its reply.
func (self *userFlSession) call(t testing.TB, call *userFlHarnessCall) *userFlHarnessReply {
	t.Helper()
	if err := self.encoder.Encode(call); err != nil {
		t.Fatalf("type into %s %s: %v\n%s", self.binary, self.sessionId, err, self.complaint.String())
	}
	return self.read(t, call.Op)
}

// The person types a turn. The session stays busy until finish.
func (self *userFlSession) prompt(t testing.TB, text string) *userFlHarnessReply {
	t.Helper()
	self.asks++
	return self.call(t, &userFlHarnessCall{Op: "prompt", Text: text})
}

// The recorded model calls one of ur's tools within its turn.
func (self *userFlSession) tool(t testing.TB, name string, args map[string]any) *userFlHarnessReply {
	t.Helper()
	self.asks++
	self.tools = append(self.tools, name)
	reply := self.call(t, &userFlHarnessCall{Op: "tool", Tool: name, Args: args})
	var result struct {
		IsError bool `json:"isError"`
	}
	refused := reply.Refusal != ""
	if !refused {
		if err := json.Unmarshal(reply.Result, &result); err != nil {
			t.Fatalf("read the answer of %s: %v", name, err)
		}
		refused = result.IsError
	}
	if !refused {
		self.answered = append(self.answered, name)
	}
	if slices.Contains(userFlObservedTools, name) {
		self.observed = append(self.observed, userFlObserved(name, refused))
	}
	return reply
}

// The recorded model runs a command in the harness's own shell.
func (self *userFlSession) shell(t testing.TB, command string) *userFlHarnessReply {
	t.Helper()
	self.asks++
	return self.call(t, &userFlHarnessCall{Op: "shell", Text: command})
}

// The person types a turn that attaches one of ur's resources.
func (self *userFlSession) mention(t testing.TB, uri string) *userFlHarnessReply {
	t.Helper()
	self.asks++
	return self.call(t, &userFlHarnessCall{Op: "mention", Text: uri})
}

// The turn ends. A task ur hands over opens the session's next turn.
func (self *userFlSession) finish(t testing.TB) string {
	t.Helper()
	task := self.call(t, &userFlHarnessCall{Op: "finish"}).Task
	if task != "" {
		self.asks++
	}
	return task
}

// Leaves the harness, whose exit has to be a clean one.
func (self *userFlSession) close(t testing.TB) {
	self.closeOnce.Do(func() {
		if self.cmd.ProcessState != nil {
			return
		}
		self.encoder.Encode(&userFlHarnessCall{Op: "end"})
		reply := &userFlHarnessReply{}
		err := self.decoder.Decode(reply)
		self.input.Close()
		if waitErr := self.cmd.Wait(); err != nil || reply.Error != "" || waitErr != nil {
			t.Errorf("leave %s %s: %v, %q, %v\n%s", self.binary, self.sessionId, err, reply.Error, waitErr, self.complaint.String())
		} else if t.Failed() {
			t.Logf("%s %s said:\n%s", self.binary, self.sessionId, self.complaint.String())
		}
	})
}

// The transcript the vendor keeps, which is all its session ever held.
func (self *userFlSession) transcript(t testing.TB) string {
	t.Helper()
	data, err := os.ReadFile(userFlTranscriptPath(self.laptop.cli.home, self.binary, self.sessionId))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The phone: one enrolled device, whose app and terminal share its daemon's
// methods and so its one verified view of the runs.
type userFlPhone struct {
	device *userFlDevice
	app    *sdk.Sidecar
	cli    *userGatewayCli
}

// Dana's phone, with the app and the terminal that answer what waits for her.
func newUserFlPhone(t testing.TB, ctx context.Context, executable string, device *userFlDevice) *userFlPhone {
	t.Helper()
	running := device.Sidecar()
	return &userFlPhone{device: device,
		// the app lists what waits for the person only where its daemon serves both the devices' and the runs' approvals
		app: net6SdkApp(t, ctx, running, slices.Concat(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), userFlPersonMethods(),
			[]*sidecar.DaemonMethod{sidecar.DaemonApprovalListMethod(userPendingApprovals(running))}, sidecar.DaemonApprovalsAppMethods())),
		cli: newUserModelPolicyCli(t, ctx, executable, running, userFlPersonMethods()...)}
}

// One run's card as the app lists it (§7.12).
type userFlCard struct {
	Id      string `json:"id"`
	Device  string `json:"device"`
	Harness string `json:"harness"`
	Session string `json:"session"`
	Project string `json:"project"`
	State   string `json:"state"`
	// The session's device has read the task and answered.
	Acknowledged bool   `json:"acknowledged"`
	Position     int    `json:"position"`
	Reason       string `json:"reason"`
	AfterTurn    bool   `json:"after_turn"`
	Result       string `json:"result"`
}

// Every run the phone's app shows.
func (self *userFlPhone) cards(t testing.TB) []userFlCard {
	t.Helper()
	raw, err := self.app.HarnessRuns().List()
	if err != nil {
		t.Fatalf("list the phone's runs: %v", err)
	}
	cards := []userFlCard{}
	if err := json.Unmarshal([]byte(raw), &cards); err != nil {
		t.Fatalf("read the phone's runs %s: %v", raw, err)
	}
	return cards
}

// Waits for the phone's card of a run to reach state.
func (self *userFlPhone) await(t testing.TB, ctx context.Context, run, state string) userFlCard {
	t.Helper()
	var found userFlCard
	awaitUserHelp(t, ctx, "the phone's card of "+run+" reads "+state, func() bool {
		for _, card := range self.cards(t) {
			if card.Id == run {
				found = card
			}
		}
		return found.State == state
	})
	return found
}

// Waits until the session's device has read the task and queued it, and the
// phone's card says so. The phone alone shows a task as queued from the start.
func (self *userFlPhone) awaitQueued(t testing.TB, ctx context.Context, run string) userFlCard {
	t.Helper()
	var found userFlCard
	awaitUserHelp(t, ctx, "the session's device queues "+run, func() bool {
		for _, card := range self.cards(t) {
			if card.Id == run {
				found = card
			}
		}
		return found.Acknowledged && found.State == "queued"
	})
	return found
}

// One offer as the app's Offers lists it.
type userFlOffer struct {
	Id         string `json:"id"`
	Model      string `json:"model"`
	Name       string `json:"name"`
	Harness    string `json:"harness"`
	Device     string `json:"device"`
	Project    string `json:"project"`
	Session    string `json:"session"`
	Effort     string `json:"effort"`
	Busy       bool   `json:"busy"`
	Disclosure *struct {
		Id           string `json:"id"`
		Version      uint32 `json:"version"`
		Text         string `json:"text"`
		Acknowledged bool   `json:"acknowledged"`
	} `json:"disclosure"`
}

// Every session the phone may send a task to now.
func (self *userFlPhone) offers(t testing.TB) []userFlOffer {
	t.Helper()
	raw, err := self.app.HarnessRuns().Offers()
	if err != nil {
		t.Fatalf("list the sessions the phone may use: %v", err)
	}
	offers := []userFlOffer{}
	if err := json.Unmarshal([]byte(raw), &offers); err != nil {
		t.Fatalf("read the offers %s: %v", raw, err)
	}
	return offers
}

// Waits until the phone holds the laptop's signed offer of each session.
func (self *userFlPhone) awaitOffers(t testing.TB, ctx context.Context, sessionIds ...string) []userFlOffer {
	t.Helper()
	slices.Sort(sessionIds)
	var offers []userFlOffer
	seen := []string{}
	defer func() {
		if t.Failed() {
			t.Logf("the phone last read the open sessions %v", seen)
		}
	}()
	awaitUserHelp(t, ctx, "the phone reads the open sessions "+strings.Join(sessionIds, ", "), func() bool {
		offers = self.offers(t)
		seen = []string{}
		for _, offer := range offers {
			seen = append(seen, offer.Session)
		}
		slices.Sort(seen)
		return slices.Equal(seen, sessionIds)
	})
	return offers
}

// Waits until the phone shows the session at work, and answers that offer. An
// offer stands for what the person saw, so one of the session while it was idle
// is stale once it works.
func (self *userFlPhone) awaitBusy(t testing.TB, ctx context.Context, sessionId string) userFlOffer {
	t.Helper()
	var found userFlOffer
	awaitUserHelp(t, ctx, "the phone shows "+sessionId+" at work", func() bool {
		for _, offer := range self.offers(t) {
			if offer.Session == sessionId && offer.Busy {
				found = offer
				return true
			}
		}
		return false
	})
	return found
}

// Signs the policy in force again as its next version, with change made to it,
// publishes it and has each device fetch it.
func republishUserFlPolicy(t testing.TB, ctx context.Context, world *teeComputeWorld, change func(*sidecar.ComputePolicy), devices ...*userFlDevice) {
	t.Helper()
	policy := &sidecar.ComputePolicy{}
	if err := json.Unmarshal(world.policy.Document, policy); err != nil {
		t.Fatal(err)
	}
	policy.Version = world.policy.Version + 1
	change(policy)
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	holders := []*computetest.FakePolicyDevice{}
	for _, device := range devices {
		holders = append(holders, device.policy)
	}
	publishSafetyRoutePolicy(ctx, t, world.directComputeWorld, signed, holders...)
	world.policy = signed
}

// The authored texts of the two harness disclosures, as the policy carries them.
func userFlHarnessDisclosures(t *testing.T) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	return userAuthoredDisclosures(t, "harness:"+userFlClaude, "harness:"+userFlCodex)
}

// The authored disclosures of ids, as the policy carries them, in the order they were written.
func userAuthoredDisclosures(t *testing.T, ids ...string) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(safetyDisclosureModule(t), "testdata", "disclosure", "disclosures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var authored []*sidecar.ComputePolicyDisclosure
	if err := json.Unmarshal(data, &authored); err != nil {
		t.Fatalf("read the authored disclosures: %v", err)
	}
	texts := []*sidecar.ComputePolicyDisclosure{}
	for _, disclosure := range authored {
		if disclosure != nil && slices.Contains(ids, disclosure.Id) {
			texts = append(texts, disclosure)
		}
	}
	if len(texts) != len(ids) {
		t.Fatalf("the authored policy holds %d of the disclosures %q", len(texts), ids)
	}
	return texts
}

// Gives each device the verified policy in its own store, its transport to the
// private broker, and its router with the path to Chutes' attested machines,
// or with recorded in that path's place.
func attachUserFlPolicy(t testing.TB, ctx context.Context, world *teeComputeWorld, recorded *userFlTeePath, devices ...*userFlDevice) []*sidecar.EnrolledDirectInferTest {
	t.Helper()
	infers := []*sidecar.EnrolledDirectInferTest{}
	for _, device := range devices {
		running := device.Sidecar()
		store, err := running.LocalStore().Directory("attest", "attest")
		if err != nil {
			t.Fatal(err)
		}
		policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Store: store, Sources: []sidecar.ComputePolicySource{world.tickets}})
		if err == nil {
			err = policy.Fetcher.Fetch(ctx)
		}
		if err != nil {
			t.Fatalf("give %s the signed policy: %v", device.Name, err)
		}
		device.policy = policy
		if device.t3 != nil {
			// the broker holds no copy of a Community network's configuration (D-CACL-9)
			world.awaitCallerAt(ctx, running.Identity().NetworkId, device.configVersion())
		}
		args := &sidecar.EnrolledDirectInferTestArgs{
			Device: running, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: world.apiClient(),
			Egress: &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()}, ProviderRoots: world.provider.RootCAs(),
			Marks: directFixtureMarks{device: running},
		}
		world.extension.caller(args)
		if recorded != nil {
			args.Tee, args.TeePath = nil, recorded
		}
		infer, err := sidecar.NewEnrolledDirectInferForTest(args)
		if err == nil {
			err = infer.InstallOnDevice()
		}
		if err != nil {
			t.Fatalf("give %s its router: %v", device.Name, err)
		}
		infers = append(infers, infer)
	}
	return infers
}

// Binds a device's record to the member's vault and runs it as the device's
// daemon does. Until the record has read its own stream's head every entry
// waits in the spool, and a session takes no task whose entry is not sealed.
func bindUserFlRecord(t testing.TB, ctx context.Context, device *userFlDevice) *sidecar.SidecarRecord {
	t.Helper()
	running := device.Sidecar()
	record, err := running.Record()
	if err == nil && device.t3 != nil {
		if err = record.BindMemberReplica(device.t3.Follower().Client(), running.EvsClient()); err == nil {
			_, err = running.AddComponent(sidecar.NewRecordComponent(record))
		}
	}
	if err != nil {
		t.Fatalf("run %s's record: %v", device.Name, err)
	}
	// Beside the member's vault a device writes the network's own logs, whose keys reach a new device on their own time.
	awaitUserHelp(t, ctx, device.Name+"'s keys to the logs it writes", func() bool {
		err := record.PrepareDirectWrites(ctx)
		if err != nil && !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatalf("prepare %s's record: %v", device.Name, err)
		}
		return err == nil
	})
	return record
}
