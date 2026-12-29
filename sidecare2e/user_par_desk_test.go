//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A person's laptop in the PAR cases: its daemon with the real ur beside it, the desktop app's view of the same Harness,
// and the run's events in the order the app shows them.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The install the case runs in, apart from any other on the machine.
const parDeskInstance = "par-desk"

// The longest a case waits for one thing it gated or looks for, so a failure tells what the run did before the case ends.
const parDeskWait = 150 * time.Second

// One scheduled run of a PAR case: its seed picks where the added fault falls.
type parDeskStock struct {
	name      string
	seedText  string
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

// Nil outside a scheduled run.
func readParDeskStock(t testing.TB, name string) *parDeskStock {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs on the default stack variant with an explicit chaos mode and a canonical decimal seed", name)
	}
	return &parDeskStock{name: name, seedText: seedText, seed: seed, chaos: chaos == "1"}
}

// Whether the added fault falls at this one of count checkpoints.
func (self *parDeskStock) cutsAt(checkpoint, count uint64) bool {
	return self != nil && self.chaos && self.seed%count == checkpoint
}

// Prints the receipt of a completed journey and nothing for any other.
func (self *parDeskStock) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.completed || self.faults != want {
		t.Fatalf("%s completed=%t with %d verified faults, want %d", self.name, self.completed, self.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.seedText, self.chaos, self.faults)
}

// The stock ur, or one built from the paired source.
func parDeskExecutable(t *testing.T) string {
	t.Helper()
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		return buildUserGatewayUr(t)
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("the supplied ur path must be absolute")
	}
	return executable
}

// A laptop as its person has it: ur, the desktop app and the Harness they share.
type parDesk struct {
	cli        *userGatewayCli
	app        *sdk.Sidecar
	view       *sdk.SidecarHarness
	core       *sidecar.Sidecar
	daemon     *sidecar.Daemon
	harness    *sidecar.Harness
	workspaces string
}

// Runs the laptop's daemon over its enrolled Sidecar and opens the desktop app on it.
func newParDesk(t testing.TB, ctx context.Context, executable string, core *sidecar.Sidecar) *parDesk {
	t.Helper()
	// a socket path has little room, so the daemon's folder takes a short name
	directory, err := os.MkdirTemp("", "par-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	home, state := filepath.Join(directory, "home"), filepath.Join(directory, "state", "ur", parDeskInstance)
	for _, path := range []string{home, state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: parDeskInstance, Home: home, StateDirectory: state,
		Version: sidecar.Version, SocketPath: filepath.Join(directory, "ur", parDeskInstance+".sock"),
		Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(core.Identity().NetworkId, core); err != nil {
		t.Fatal(err)
	}
	for _, method := range slices.Concat(daemon.HarnessMethods(), sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	workspaces := t.TempDir()
	harness.SetHost(userBotFileWorkspace(workspaces))
	workspaces = harness.WorkspaceParentForTest()
	t.Setenv("XDG_RUNTIME_DIR", directory)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = parDeskInstance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	view, err := app.NewHarness(`{}`)
	if err != nil {
		t.Fatal(err)
	}
	return &parDesk{app: app, view: view, core: core, daemon: daemon, harness: harness, workspaces: workspaces,
		cli: &userGatewayCli{executable: executable, home: home, instance: parDeskInstance, env: []string{
			"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(directory, "state"),
			"XDG_CONFIG_HOME=" + filepath.Join(directory, "config"), "UR_INSTANCE=" + parDeskInstance,
			"PATH=" + filepath.Dir(executable), "TERM=dumb"}}}
}

// Opens an agent from the app and names its private workspace folder.
func (self *parDesk) agent(t testing.TB, spec map[string]any) (sidecar.HarnessAgent, string) {
	t.Helper()
	before := map[string]bool{}
	for _, name := range self.folders(t) {
		before[name] = true
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	id, err := self.view.NewAgent(string(encoded))
	if err != nil {
		t.Fatalf("open the agent %v: %v", spec["name"], err)
	}
	opened := slices.DeleteFunc(self.folders(t), func(name string) bool { return before[name] })
	if len(opened) != 1 {
		t.Fatalf("the agent opened %d workspaces", len(opened))
	}
	return userBotFileAgent(t, self.core, id), filepath.Join(self.workspaces, opened[0])
}

// The workspaces the laptop's agents hold now.
func (self *parDesk) folders(t testing.TB) []string {
	t.Helper()
	entries, err := agentFolders(self.workspaces)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// Ends an agent from the app and holds its workspace to leaving with it.
func (self *parDesk) close(t testing.TB, agent sidecar.HarnessAgent, workspace string) {
	t.Helper()
	if err := self.view.Close(agent.Id().String()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatalf("the closed agent %s left its workspace: %v", agent.Name(), err)
	}
}

// Every line the desktop app was shown and the case has not read yet. The app takes each as it comes, so a case that is busy
// elsewhere never holds up the run it watches.
type parDeskLines struct {
	changed chan struct{}

	stateLock sync.Mutex
	unread    []string
}

// Takes the app's lines until ctx ends.
func keepParDeskLines(ctx context.Context, lines <-chan string) *parDeskLines {
	kept := &parDeskLines{changed: make(chan struct{}, 1)}
	go func() {
		for {
			select {
			case line := <-lines:
				kept.add(line)
			case <-ctx.Done():
				return
			}
		}
	}()
	return kept
}

// Keeps a line for the test and wakes whoever waits for one.
func (self *parDeskLines) add(line string) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.unread = append(self.unread, line)
	}()
	select {
	case self.changed <- struct{}{}:
	default:
	}
}

// The oldest unread line, if there is one.
func (self *parDeskLines) next() (string, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.unread) == 0 {
		return "", false
	}
	line := self.unread[0]
	self.unread = self.unread[1:]
	return line, true
}

// One agent's events, in the order the desktop app shows them, or every agent's where none is named.
type parDeskEvents struct {
	ctx   context.Context
	lines *parDeskLines
	agent string
	seen  []*sidecar.HarnessEvent
}

// Watches one agent from before its prompt. A failed case tells the last of its events.
func (self *parDesk) watch(t testing.TB, ctx context.Context, agent sidecar.HarnessAgent) (*parDeskEvents, func()) {
	t.Helper()
	lines, closeView := watchUserBotFileEvents(ctx, self.view)
	events := &parDeskEvents{ctx: ctx, lines: keepParDeskLines(ctx, lines), agent: agent.Id().String()}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("%s showed %s", agent.Name(), events.tail(t))
		}
	})
	return events, closeView
}

// Keeps one shown event, unless another agent than the watched one sent it.
func (self *parDeskEvents) take(t testing.TB, line string) *sidecar.HarnessEvent {
	t.Helper()
	event := &sidecar.HarnessEvent{}
	if err := json.Unmarshal([]byte(line), event); err != nil {
		t.Fatal(err)
	}
	if self.agent != "" && event.Agent != "" && event.Agent != self.agent {
		return nil
	}
	self.seen = append(self.seen, event)
	return event
}

// Reads up to the first event that matches.
func (self *parDeskEvents) until(t testing.TB, phase string, match func(*sidecar.HarnessEvent) bool) *sidecar.HarnessEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, parDeskWait)
	defer cancel()
	for {
		line, ok := self.lines.next()
		if !ok {
			select {
			case <-self.lines.changed:
			case <-ctx.Done():
				t.Fatalf("wait for %s: %v", phase, ctx.Err())
			}
			continue
		}
		if event := self.take(t, line); event != nil && match(event) {
			return event
		}
	}
}

// Reads up to the agent's settling and returns why it stopped.
func (self *parDeskEvents) settled(t testing.TB) (string, string) {
	t.Helper()
	event := self.until(t, "the run to settle", func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
	var reason, message string
	event.Decode("stopReason", &reason)
	event.Decode("errorMessage", &message)
	return reason, message
}

// The last events shown, for a failure's words. The list of hosts is sent again and again and says nothing of the run.
func (self *parDeskEvents) tail(t testing.TB) string {
	t.Helper()
	for line, ok := self.lines.next(); ok; line, ok = self.lines.next() {
		self.take(t, line)
	}
	words := []string{}
	for _, event := range self.seen {
		word := string(event.Type)
		if word == "hosts" {
			continue
		}
		if message := event.Message(); message != nil && event.Type == sidecar.HarnessEventMessageEnd {
			word += fmt.Sprintf("(%s %.120q)", message.Role(), message.Text())
		}
		if wait := event.Wait(); wait != nil {
			word += fmt.Sprintf("(%s %s)", wait.Row, wait.Phase)
		}
		if event.Type == sidecar.HarnessEventUiRequest {
			if asked, err := json.Marshal(event); err == nil {
				word += fmt.Sprintf("(%.600s)", asked)
			}
		}
		var tool string
		if event.Decode("toolName", &tool) && tool != "" {
			word += "(" + tool + ")"
		}
		words = append(words, word)
	}
	return fmt.Sprintf("%d events: %s", len(self.seen), strings.Join(words[max(0, len(words)-24):], " "))
}

// Waits for something the test gates or observes, bounded by the case and by parDeskWait.
func parDeskAwait[T any](t testing.TB, ctx context.Context, phase string, ready <-chan T) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, parDeskWait)
	defer cancel()
	select {
	case value := <-ready:
		return value
	case <-ctx.Done():
		t.Fatalf("wait for %s: %v", phase, ctx.Err())
	}
	panic("unreachable")
}

// Has a failed case say what the scripted model was last asked and refused: a run stopped on a call its script doesn't
// answer waits for its person, and reads as nothing but time.
func parDeskExplain(t testing.TB, model *computetest.ScriptedModel) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		calls := model.Calls()
		for _, call := range calls[max(0, len(calls)-6):] {
			last := ""
			if messages := call.Request.Messages; len(messages) != 0 {
				message := messages[len(messages)-1]
				last = fmt.Sprintf("%s %s %.300q", message.Role, message.ToolCallId, message.Text())
			}
			t.Logf("%s took turn %d (%v) after %s", call.Name, call.Turn, call.Err, last)
		}
		t.Logf("the script holds %d turns no call took", model.Remaining())
	})
}

// A scripted response that calls tools, in order.
func parDeskCalls(match *computetest.ScriptedMatch, calls ...*computetest.ScriptedToolCall) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, ToolCalls: calls, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}
}

// A scripted response in words.
func parDeskText(match *computetest.ScriptedMatch, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, Text: []string{text}, Usage: &sidecar.InferUsage{InputTokens: 80, OutputTokens: 20}}
}

// One tool call whose arguments are args' JSON.
func parDeskCall(t testing.TB, id, name string, args any) *computetest.ScriptedToolCall {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: name, Arguments: string(encoded)}
}
