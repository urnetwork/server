//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The outside harness of the GATE cases: a process named codex, claude or
// opencode that reads the settings ur installed, runs ur's credential command
// itself and sends the wire requests those harnesses send. It is the test
// binary run through a link of that name, so the kernel, the daemon's process
// table and the gateway see a harness's process and its children.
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
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sidecar"
)

// Set in the environment of a harness the test starts, and in nothing else.
const userGateHarnessEnv = "UR_GATE_HARNESS_FIXTURE"

// Takes the process over before the test flags parse, since a harness is
// started with its own arguments (codex --profile ur, claude --settings).
func init() {
	if os.Getenv(userGateHarnessEnv) == "" {
		return
	}
	os.Exit(runUserGateHarness(filepath.Base(os.Args[0]), os.Args[1:]))
}

// One order the test gives a harness, by its own id.
type userGateHarnessOrder struct {
	Id int
	// call, cancel, pings, token, run or mcp.
	Op     string
	Method string
	Path   string
	Header map[string]string
	Body   string
	// Read for the body in place of Body, for a session too long for a line.
	BodyFile string
	// Sent in place of the harness's own token.
	Token string
	// Closes the connection after this many stream events.
	CutAfter int
	// The call a cancel ends or a pings watches, and how many keepalives a pings waits for.
	Target int
	Pings  int
	// The command a run starts as the harness's tool would, with no terminal and Body on its stdin, or an mcp's server.
	Argv []string
	// The MCP tool an mcp calls with Body as its arguments; none lists the tools.
	Tool string
}

// What a call came to.
type userGateHarnessReply struct {
	Id     int
	Status int
	Header http.Header
	Body   string
	// The stream events read, and whether the harness closed it there.
	EventCount int
	Cut        bool
	Token      string
	// The token was refused as stale and the credential command ran again.
	Refreshed bool
	Error     string
}

// How the harness reaches the gateway, from what ur wrote or put in its environment.
type userGateHarnessConfig struct {
	baseUrl string
	model   string
	command []string
	token   string
}

// Reads the settings each harness reads for the arguments it was started with.
func readUserGateHarnessConfig(name string, args []string) (*userGateHarnessConfig, error) {
	switch name {
	case "codex":
		if !slices.Equal(args, []string{"--profile", "ur"}) {
			return nil, fmt.Errorf("codex was started with %q", args)
		}
		profile, err := parseUserGatewayProfile(filepath.Join(os.Getenv("HOME"), ".codex", "ur.config.toml"))
		if err != nil {
			return nil, err
		}
		return &userGateHarnessConfig{baseUrl: strings.TrimSuffix(profile.baseUrl, "/v1"), model: profile.model,
			command: append([]string{profile.command}, profile.args...)}, nil
	case "claude":
		if len(args) < 2 || args[0] != "--settings" {
			return nil, fmt.Errorf("claude was started with %q", args)
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return nil, err
		}
		var settings struct {
			ApiKeyHelper string            `json:"apiKeyHelper"`
			Env          map[string]string `json:"env"`
		}
		if err := json.Unmarshal(data, &settings); err != nil {
			return nil, err
		}
		// Claude Code gives its helper to a shell
		return &userGateHarnessConfig{baseUrl: settings.Env["ANTHROPIC_BASE_URL"], model: settings.Env["ANTHROPIC_DEFAULT_SONNET_MODEL"],
			command: []string{"/bin/sh", "-c", settings.ApiKeyHelper}}, nil
	default:
		// ur gateway run's environment is all another harness gets
		return &userGateHarnessConfig{baseUrl: strings.TrimSuffix(os.Getenv("OPENAI_BASE_URL"), "/v1"), token: os.Getenv("OPENAI_API_KEY")}, nil
	}
}

// Runs a harness until its input ends.
func runUserGateHarness(name string, args []string) int {
	if slices.Equal(args, []string{"--version"}) {
		fmt.Println(name + " 0.0.0-fixture")
		return 0
	}
	config, err := readUserGateHarnessConfig(name, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "harness fixture:", err)
		return 1
	}
	harness := &userGateHarnessProcess{name: name, config: config, token: config.token, cancels: map[int]context.CancelFunc{}, pings: map[int]chan struct{}{},
		client: &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	harness.reply(&userGateHarnessReply{Token: config.model, Body: config.baseUrl})
	input := json.NewDecoder(bufio.NewReader(os.Stdin))
	var calls sync.WaitGroup
	for {
		order := &userGateHarnessOrder{}
		if err := input.Decode(order); err != nil {
			harness.endAll()
			calls.Wait()
			if harness.mcp != nil {
				harness.mcp.Close()
			}
			if errors.Is(err, io.EOF) {
				return 0
			}
			fmt.Fprintln(os.Stderr, "harness fixture:", err)
			return 1
		}
		ctx := harness.begin(order)
		calls.Go(func() { harness.reply(harness.run(ctx, order)) })
	}
}

// One running harness.
type userGateHarnessProcess struct {
	name   string
	config *userGateHarnessConfig
	client *http.Client

	stateLock sync.Mutex
	cancels   map[int]context.CancelFunc
	// One value for each keepalive a call read.
	pings map[int]chan struct{}

	// Held while the credential command runs, so calls that need a token at once run it once. It is a lock of its own, for
	// a cancel or the harness's end waits for no command.
	credentialLock sync.Mutex
	token          string

	outputLock sync.Mutex

	mcpLock sync.Mutex
	mcp     *mcpclient.ClientSession
}

// Registers a call before its goroutine runs, so a later cancel finds it.
func (self *userGateHarnessProcess) begin(order *userGateHarnessOrder) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cancels[order.Id] = cancel
	self.pings[order.Id] = make(chan struct{}, 1024)
	return ctx
}

// Cancels every call that is still under way.
func (self *userGateHarnessProcess) endAll() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, cancel := range self.cancels {
		cancel()
	}
}

// Writes one reply as one line, whole whatever else is written.
func (self *userGateHarnessProcess) reply(reply *userGateHarnessReply) {
	data, err := json.Marshal(reply)
	if err != nil {
		panic(err)
	}
	self.outputLock.Lock()
	defer self.outputLock.Unlock()
	os.Stdout.Write(append(data, '\n'))
}

// The harness's token, from its credential command the first time and again after stale was refused.
func (self *userGateHarnessProcess) credential(stale string) (string, error) {
	self.credentialLock.Lock()
	defer self.credentialLock.Unlock()
	if self.token != "" && self.token != stale {
		return self.token, nil
	}
	if len(self.config.command) == 0 {
		return self.token, nil
	}
	command := exec.Command(self.config.command[0], self.config.command[1:]...)
	var refusal bytes.Buffer
	command.Stderr = &refusal
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("the credential command: %w: %s", err, strings.TrimSpace(refusal.String()))
	}
	self.token = strings.TrimSpace(string(output))
	return self.token, nil
}

// Carries out one order: a cancel, a key or a call.
func (self *userGateHarnessProcess) run(ctx context.Context, order *userGateHarnessOrder) *userGateHarnessReply {
	reply := &userGateHarnessReply{Id: order.Id}
	fail := func(err error) *userGateHarnessReply {
		reply.Error = err.Error()
		return reply
	}
	switch order.Op {
	case "cancel":
		self.stateLock.Lock()
		cancel := self.cancels[order.Target]
		self.stateLock.Unlock()
		if cancel == nil {
			return fail(errors.New("no such call"))
		}
		cancel()
		return reply
	case "pings":
		self.stateLock.Lock()
		pings := self.pings[order.Target]
		self.stateLock.Unlock()
		if pings == nil {
			return fail(errors.New("no such call"))
		}
		for range order.Pings {
			select {
			case <-pings:
			case <-ctx.Done():
				return fail(ctx.Err())
			}
		}
		return reply
	case "token":
		token, err := self.credential("")
		if err != nil {
			return fail(err)
		}
		reply.Token = token
		return reply
	case "run":
		command := exec.CommandContext(ctx, order.Argv[0], order.Argv[1:]...)
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		command.Stdin = strings.NewReader(order.Body)
		output, err := command.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return fail(err)
		}
		reply.Status, reply.Body = command.ProcessState.ExitCode(), string(output)
		return reply
	case "mcp":
		if err := self.callMcp(ctx, order, reply); err != nil {
			return fail(err)
		}
		return reply
	}
	body := []byte(order.Body)
	if order.BodyFile != "" {
		data, err := os.ReadFile(order.BodyFile)
		if err != nil {
			return fail(err)
		}
		body = data
	}
	token := order.Token
	if token == "" {
		own, err := self.credential("")
		if err != nil {
			return fail(err)
		}
		token = own
	}
	for {
		response, err := self.send(ctx, order, body, token)
		if err != nil {
			return fail(err)
		}
		if response.StatusCode == http.StatusUnauthorized && order.Token == "" && !reply.Refreshed && 0 < len(self.config.command) {
			response.Body.Close()
			reply.Refreshed = true
			if token, err = self.credential(token); err != nil {
				return fail(err)
			}
			continue
		}
		reply.Status, reply.Header = response.StatusCode, response.Header
		err = self.read(response.Body, order, reply)
		response.Body.Close()
		if err != nil {
			return fail(err)
		}
		return reply
	}
}

// Lists or calls the installed MCP server's tools over the relay, which the harness keeps as its child.
func (self *userGateHarnessProcess) callMcp(ctx context.Context, order *userGateHarnessOrder, reply *userGateHarnessReply) error {
	session, err := func() (*mcpclient.ClientSession, error) {
		self.mcpLock.Lock()
		defer self.mcpLock.Unlock()
		if self.mcp != nil {
			return self.mcp, nil
		}
		command := exec.Command(order.Argv[0], order.Argv[1:]...)
		command.Stderr = os.Stderr
		client := mcpclient.NewClient(&mcpclient.Implementation{Name: self.name, Version: "0.0.0-fixture"}, nil)
		session, err := client.Connect(context.Background(), &mcpclient.CommandTransport{Command: command}, nil)
		self.mcp = session
		return session, err
	}()
	if err != nil {
		return err
	}
	if order.Tool == "" {
		list, err := session.ListTools(ctx, nil)
		if err != nil {
			return err
		}
		names := []string{}
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
		}
		reply.Status, reply.Body = http.StatusOK, strings.Join(names, "\n")
		return nil
	}
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: order.Tool, Arguments: json.RawMessage(order.Body)})
	var refusal *jsonrpc.Error
	if errors.As(err, &refusal) {
		// the tool's own refusal, which a harness shows its model
		reply.Status, reply.Body = http.StatusBadGateway, refusal.Message
		return nil
	}
	if err != nil {
		return err
	}
	texts := []string{}
	for _, content := range result.Content {
		if text, ok := content.(*mcpclient.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	reply.Status, reply.Body = http.StatusOK, strings.Join(texts, "\n")
	if result.IsError {
		reply.Status = http.StatusBadGateway
	}
	return nil
}

// Sends one request with the headers this harness sends, its key where the harness puts it.
func (self *userGateHarnessProcess) send(ctx context.Context, order *userGateHarnessOrder, body []byte, token string) (*http.Response, error) {
	method := order.Method
	if method == "" {
		method = http.MethodPost
	}
	request, err := http.NewRequestWithContext(ctx, method, self.config.baseUrl+order.Path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if self.name == "claude" {
		// Claude Code sends its helper's key both ways
		request.Header.Set("X-Api-Key", token)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	for name, value := range order.Header {
		if strings.EqualFold(name, "Host") {
			request.Host = value
			continue
		}
		request.Header.Set(name, value)
	}
	return self.client.Do(request)
}

// Reads the answer, a stream's by its events, closing it after CutAfter of them.
func (self *userGateHarnessProcess) read(body io.Reader, order *userGateHarnessOrder, reply *userGateHarnessReply) error {
	reader := bufio.NewReader(body)
	var read strings.Builder
	defer func() { reply.Body = read.String() }()
	self.stateLock.Lock()
	pings := self.pings[order.Id]
	self.stateLock.Unlock()
	for {
		line, err := reader.ReadString('\n')
		read.WriteString(line)
		if line == "event: ping\n" {
			select {
			case pings <- struct{}{}:
			default:
			}
		}
		if strings.HasPrefix(line, "data:") {
			reply.EventCount++
			if order.CutAfter == reply.EventCount {
				reply.Cut = true
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// The test's end of one running harness.
type userGateHarness struct {
	t       testing.TB
	ctx     context.Context
	name    string
	model   string
	baseUrl string
	input   io.WriteCloser
	command *exec.Cmd
	// What it writes to stderr, which a failure prints while it may still be running.
	stderr *userParSyncBuffer
	ended  chan struct{}

	stateLock sync.Mutex
	nextId    int
	waiting   map[int]chan *userGateHarnessReply

	// Held while an order is written. The replies' reader takes stateLock alone, so it drains the harness's output while an
	// order waits for room in its input.
	inputLock sync.Mutex
}

// Puts codex, claude and opencode on the CLI's PATH, as Dana has them, each this fixture.
func installUserGateHarnesses(t testing.TB, cli *userGatewayCli) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"codex", "claude", "opencode"} {
		if err := os.Symlink(binary, filepath.Join(filepath.Dir(cli.executable), name)); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	cli.env = append(cli.env, userGateHarnessEnv+"=1")
}

// Starts what Dana types, a harness itself or ur starting one, and reads the settings it came up with.
func startUserGateHarness(t testing.TB, ctx context.Context, cli *userGatewayCli, name string, command ...string) *userGateHarness {
	t.Helper()
	path := filepath.Join(filepath.Dir(cli.executable), command[0])
	started := cli.command(ctx, path, command[1:]...)
	started.Args[0] = path
	input, err := started.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := started.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	settings := make(chan *userGateHarnessReply, 1)
	harness := &userGateHarness{t: t, ctx: ctx, name: name, input: input, command: started, stderr: &userParSyncBuffer{},
		ended: make(chan struct{}), waiting: map[int]chan *userGateHarnessReply{0: settings}}
	started.Stderr = harness.stderr
	if err := started.Start(); err != nil {
		t.Fatalf("start %v: %v", command, err)
	}
	go func() {
		defer close(harness.ended)
		replies := json.NewDecoder(output)
		for {
			reply := &userGateHarnessReply{}
			if replies.Decode(reply) != nil {
				return
			}
			harness.stateLock.Lock()
			waiting := harness.waiting[reply.Id]
			delete(harness.waiting, reply.Id)
			harness.stateLock.Unlock()
			if waiting != nil {
				waiting <- reply
			}
		}
	}()
	ready := harness.await(0, settings)
	harness.model, harness.baseUrl = ready.Token, ready.Body
	t.Cleanup(harness.close)
	return harness
}

// Ends the harness as its person does, and checks it left no error.
func (self *userGateHarness) close() {
	if self.command.ProcessState != nil {
		return
	}
	self.input.Close()
	<-self.ended
	if err := self.command.Wait(); err != nil && self.ctx.Err() == nil {
		self.t.Errorf("%s ended badly: %v\n%s", self.name, err, self.stderr)
	}
}

// Waits for the reply to an order. One that came as the process ended still counts.
func (self *userGateHarness) await(id int, replies chan *userGateHarnessReply) *userGateHarnessReply {
	self.t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-self.ended:
		select {
		case reply := <-replies:
			return reply
		default:
		}
		self.t.Fatalf("%s ended before it answered order %d\n%s", self.name, id, self.stderr)
	case <-self.ctx.Done():
		self.t.Fatalf("wait for %s's order %d: %v", self.name, id, self.ctx.Err())
	}
	return nil
}

// One order under way.
type userGateHarnessWait struct {
	harness *userGateHarness
	id      int
	replies chan *userGateHarnessReply
}

// Gives the harness an order and does not wait for it.
func (self *userGateHarness) start(order *userGateHarnessOrder) *userGateHarnessWait {
	self.t.Helper()
	wait := &userGateHarnessWait{harness: self, replies: make(chan *userGateHarnessReply, 1)}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.nextId++
		wait.id = self.nextId
		self.waiting[wait.id] = wait.replies
	}()
	sent := *order
	sent.Id = wait.id
	if sent.Op == "" {
		sent.Op = "call"
	}
	data, err := json.Marshal(&sent)
	if err == nil {
		err = func() error {
			self.inputLock.Lock()
			defer self.inputLock.Unlock()
			_, err := self.input.Write(append(data, '\n'))
			return err
		}()
	}
	if err != nil {
		self.t.Fatalf("give %s an order: %v\n%s", self.name, err, self.stderr)
	}
	return wait
}

// The order's reply, whatever it was.
func (self *userGateHarnessWait) reply() *userGateHarnessReply {
	self.harness.t.Helper()
	return self.harness.await(self.id, self.replies)
}

// Waits until the open call has read count more keepalives.
func (self *userGateHarnessWait) awaitPings(count int) {
	self.harness.t.Helper()
	if reply := self.harness.start(&userGateHarnessOrder{Op: "pings", Target: self.id, Pings: count}).reply(); reply.Error != "" {
		self.harness.t.Fatal(reply.Error)
	}
}

// Whether the order has not ended.
func (self *userGateHarnessWait) pending() bool {
	return len(self.replies) == 0
}

// Closes the call's connection and waits until the harness has.
func (self *userGateHarnessWait) cancel() {
	self.harness.t.Helper()
	if reply := self.harness.start(&userGateHarnessOrder{Op: "cancel", Target: self.id}).reply(); reply.Error != "" {
		self.harness.t.Fatal(reply.Error)
	}
	self.reply()
}

// Runs one call to its answer, failing on a transport error.
func (self *userGateHarness) call(order *userGateHarnessOrder) *userGateHarnessReply {
	self.t.Helper()
	reply := self.start(order).reply()
	if reply.Error != "" {
		self.t.Fatalf("%s's call: %s", self.name, reply.Error)
	}
	return reply
}

// Runs a command as the harness's own tool, answering its exit code and output.
func (self *userGateHarness) run(argv ...string) (int, string) {
	self.t.Helper()
	reply := self.call(&userGateHarnessOrder{Op: "run", Argv: argv})
	return reply.Status, reply.Body
}

// Calls a tool of the MCP server ur installed, or lists them where tool is empty.
func (self *userGateHarness) mcp(server []string, tool, arguments string) *userGateHarnessReply {
	self.t.Helper()
	return self.call(&userGateHarnessOrder{Op: "mcp", Argv: server, Tool: tool, Body: arguments})
}

// The token the harness holds, which its person can copy.
func (self *userGateHarness) token() string {
	self.t.Helper()
	reply := self.call(&userGateHarnessOrder{Op: "token"})
	if !strings.HasPrefix(reply.Token, sidecar.GatewayTokenPrefix) {
		self.t.Fatalf("%s holds no gateway token", self.name)
	}
	return reply.Token
}

// Reads the generated Codex profile's fixed fields, its argv array exactly.
func parseUserGatewayProfile(path string) (*userGatewayProfile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if key, value, found := strings.Cut(line, " = "); found {
			values[key] = value
		}
	}
	profile := &userGatewayProfile{}
	for _, field := range []struct {
		key   string
		value *string
	}{{key: "model", value: &profile.model}, {key: "base_url", value: &profile.baseUrl}, {key: "wire_api", value: &profile.wireApi}, {key: "web_search", value: &profile.webSearch}, {key: "command", value: &profile.command}} {
		value, err := strconv.Unquote(values[field.key])
		if err != nil {
			return nil, fmt.Errorf("read %s from the installed profile: %w", field.key, err)
		}
		*field.value = value
	}
	if err := json.Unmarshal([]byte(values["args"]), &profile.args); err != nil {
		return nil, fmt.Errorf("read credential argv from the installed profile: %w", err)
	}
	return profile, nil
}
