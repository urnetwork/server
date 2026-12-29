//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-15 (QD-1687, QD-1748): a model pull outlives the terminal that asked for it and ends with its daemon, and a
// session compacts by hand wherever its last turn left it. Dana downloads a test model in a terminal and closes it. The
// daemon that ur started by itself passes its idle deadline three times and goes on pulling. When it is told to stop,
// the pull is canceled and over before another daemon may take its place, and the next one goes on from the chunks that
// were kept. Then she compacts two idle sessions on her phone: one whose last word is an answer, and one that stopped
// on a tool's result, with nothing after it to keep. Neither loses a call or a result.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	attach15Instance = "attach15"
	// what the device keeps of the pull its daemon's stop cut
	attach15KeptChunks = 2
	attach15Model      = "the model on Dana's laptop"
	attach15Summaries  = "the summaries of Dana's sessions"
	// the messages a compaction signs: the model's answer, and the summary the session goes on from
	attach15AnswerType  = "ur-harness-compaction"
	attach15SummaryType = "ur-harness-compaction-summary"
)

// See the file's comment.
func TestE2eUserAttach15(t *testing.T) {
	run := parStockRunFor(t, "ATTACH-15", 2)
	closing := newCaseClose(t, "ATTACH-15", nil)
	closing.leaveOut("a model on the person's own device costs nothing, and nothing here is bought", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case opens both signed sessions itself and looks for each call, result and summary in them", sidecartest.CaseCheckRecord)
	settings := defaultParStackSettings()
	settings.ConfigureWorld = append(settings.ConfigureWorld, closing.join)
	withParStack(t, settings, func(t testing.TB, ctx context.Context, stack *parStack) {
		attach15Pull(ctx, t, stack, run, closing)
		attach15Compactions(ctx, t, stack, run, closing)

		stack.engine.check(t)
		stack.checkPrivacy(t)
		closing.finish(ctx, t)
		if run != nil {
			run.completed = true
		}
	})
}

// The daemon ur starts by itself on Dana's laptop, with its own pull and its own way of ending, on a clock the case
// moves.
type attach15Daemon struct {
	settings *sidecar.DaemonSettings
	daemon   *sidecar.Daemon
	pull     *sidecar.InferPull
	cli      *userGatewayCli
	// how many times its idle deadline found a pull at work
	kept atomic.Int32
	// how each pull ended, and how the daemon did
	ends   chan error
	exited chan error
}

// Starts one over directory, as ur daemon does (cli/cmd_daemon.go): a pull keeps it, and ends before its lock is given up.
func startAttach15Daemon(ctx context.Context, t testing.TB, stack *parStack, directory string, manifest *sidecar.InferManifest, clock sidecar.Clock) *attach15Daemon {
	t.Helper()
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", attach15Instance)
	files := sidecar.InferDesktopLocalDirectory(stateDirectory)
	models, engine := sidecar.InferModelDirectory(files), sidecar.InferEngineDirectory(files)
	for _, path := range []string{home, stateDirectory, models, engine} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	api := stack.world.T3().Api()
	pull, err := sidecar.NewInferPull(&sidecar.InferPullArgs{
		ApiUrl: api.Settings().ApiOrigin, Transport: api.Transport(), Manifest: manifest, ModelDirectory: models, EngineDirectory: engine,
		Device: func(context.Context) (*sidecar.InferDeviceCapabilities, error) {
			return &sidecar.InferDeviceCapabilities{Platform: manifest.Engines[0].Platform, Class: sidecar.InferDeviceClassDesktop,
				MemoryByteCount: 8 * 1024 * 1024 * 1024, Accelerators: []sidecar.InferAccelerator{sidecar.InferAcceleratorCpu}}, nil
		},
	})
	if err != nil {
		t.Fatalf("open the laptop's model pull: %v", err)
	}
	self := &attach15Daemon{pull: pull, ends: make(chan error, 1), exited: make(chan error, 1)}
	pulls := sidecar.NewInferPulls(ctx, func(ctx context.Context, name string, listener func(*sidecar.InferPullProgress)) error {
		err := pull.Pull(ctx, name, listener)
		self.ends <- err
		return err
	}, nil)
	self.settings = &sidecar.DaemonSettings{
		Instance: attach15Instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", attach15Instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
		AutoSpawned: true, Clock: clock, BeforeUnlock: pulls.Close,
		Busy: func() bool {
			running := pulls.Running()
			if running {
				self.kept.Add(1)
			}
			return running
		},
	}
	self.daemon, err = sidecar.NewDaemon(ctx, self.settings)
	if err != nil {
		t.Fatalf("start the laptop's daemon: %v", err)
	}
	laptop := stack.laptop.Sidecar()
	if err := self.daemon.AddSidecar(laptop.Identity().NetworkId, laptop); err != nil {
		t.Fatal(err)
	}
	for _, method := range sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx, Pull: pull, Pulls: pulls}) {
		if err := self.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	executable := stack.terminal.executable
	self.cli = &userGatewayCli{daemon: self.daemon, executable: executable, home: home, instance: attach15Instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + filepath.Join(directory, "config"),
		"UR_INSTANCE=" + attach15Instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
	go func() { self.exited <- self.daemon.Run() }()
	return self
}

// Runs ur models pull in a terminal of its own.
func (self *attach15Daemon) pulls(ctx context.Context, t testing.TB, stack *parStack) *parTerminal {
	t.Helper()
	return stack.followTerminal(t, self.cli.command(ctx, self.cli.executable, "models", "pull", userLocalModel))
}

// Lets one idle time pass whenever the daemon waits for one, until done; its own end is answered.
func (self *attach15Daemon) passIdle(ctx context.Context, t testing.TB, clock *sidecartest.FakeClock, done func() bool) (error, bool) {
	t.Helper()
	timeout := self.settings.Local.IdleExitTimeout
	for !done() {
		pending, added := clock.WatchTimers()
		if slices.ContainsFunc(pending, clock.Now().Add(timeout).Equal) {
			clock.Advance(timeout)
			continue
		}
		select {
		case err := <-self.exited:
			return err, true
		case <-added:
		case <-ctx.Done():
			t.Fatalf("the daemon neither waited for its idle deadline nor ended: %v", ctx.Err())
		}
	}
	return nil, false
}

// Step 1: a pull keeps an idle daemon, and a daemon told to stop ends it before it gives up its lock.
func attach15Pull(ctx context.Context, t testing.TB, stack *parStack, run *parStockRun, closing *caseClose) {
	t.Helper()
	mirror := newUserModelMirror(ctx, t, stack.world)
	defer func() {
		// the phone's sessions run on the scripted model
		stack.world.T3().Api().SetApiHook(nil)
		sidecar.UseInferReleaseManifestForTest(t, stack.engine.device.Manifest())
	}()
	manifest, libraries := attach15Engine(stack, mirror)
	file := manifest.Models[0].Files[0]
	// a socket's path has a short bound
	directory, err := os.MkdirTemp("", "ur-attach15-")
	if err != nil {
		t.Fatal(err)
	}
	// the case's close reads the model there
	t.Cleanup(func() { os.RemoveAll(directory) })
	clock := sidecartest.NewFakeClock(sidecar.RealClock{}.Now())

	// two chunks pass and the third hangs on the line
	link := mirror.attempt(attach15KeptChunks)
	daemon := startAttach15Daemon(ctx, t, stack, directory, manifest, clock)
	defer daemon.daemon.Close()
	progress := fmt.Sprintf("model %s: %d of %d chunks done", file.Name, attach15KeptChunks, mirror.index.ChunkCount())
	terminal := daemon.pulls(ctx, t, stack)
	closing.Screens().Showed("laptop", "the pull", terminal.await(ctx, t, progress))

	// Dana presses Ctrl-C and leaves
	if _, err := terminal.terminal.Write([]byte{3}); err != nil {
		t.Fatal(err)
	}
	left := attach15Failed(ctx, t, terminal)
	closing.Screens().Showed("laptop", "the terminal she left", left)
	closing.Screens().Says("laptop", "the terminal she left", "the daemon goes on with the pull", "ur models pull again shows it")
	run.checkpoint(ctx, t, stack, func() {
		if err, exited := daemon.passIdle(ctx, t, clock, func() bool { return 3 <= daemon.kept.Load() }); exited {
			t.Fatalf("the daemon left its pull at its idle deadline: %v", err)
		}
	})

	// she looks again: the same pull, where it was
	again := daemon.pulls(ctx, t, stack)
	closing.Screens().Showed("laptop", "the pull she came back to", again.await(ctx, t, progress))
	if calls, cuts, _ := link.observed(); calls[0] != 1 || calls[1] != 1 || calls[2] != 1 || cuts != 0 {
		t.Errorf("the pull she came back to asked for the chunks %v times, with %d cuts", calls, cuts)
	}

	// the laptop shuts down: the pull's end is held where it is written, and the lock with it
	barriers, site := stack.world.T3().Net().Barriers(), sidecartest.BarrierSite("infer_pulls.ended", "")
	if err := barriers.Arm(site, "", 0); err != nil {
		t.Fatal(err)
	}
	daemon.daemon.Close()
	if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
		t.Fatalf("the stopped daemon never ended its pull: %v", err)
	}
	if err := <-daemon.ends; !errors.Is(err, context.Canceled) {
		t.Errorf("the stopped daemon's pull ended with %v, not canceled", err)
	}
	select {
	case err := <-daemon.exited:
		t.Errorf("the daemon ended before its pull did: %v", err)
	default:
	}
	if second, err := sidecar.NewDaemon(ctx, daemon.settings); !errors.Is(err, sidecar.ErrDaemonRunning) {
		t.Errorf("a second daemon started while the first one's pull was ending: %v, %v", second, err)
	}
	if err := barriers.Release(site); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-daemon.exited:
		if err != nil {
			t.Errorf("the stopped daemon ended with %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("the stopped daemon never ended: %v", ctx.Err())
	}
	stopped := attach15Failed(ctx, t, again)
	closing.Screens().Showed("laptop", "the terminal its daemon left", stopped)
	closing.Screens().SaysError("laptop", "the terminal its daemon left", "the daemon stopped", "ur models pull again resumes at the first chunk missing")
	if state := daemon.pull.FileState(file); state != sidecar.InferPullFilePart {
		t.Errorf("the stopped pull left the model's file %s", state)
	}

	// the next ur starts a daemon of its own, which goes on from what was kept
	resumed := mirror.attempt(mirror.index.ChunkCount() + 1)
	next := startAttach15Daemon(ctx, t, stack, directory, manifest, clock)
	defer next.daemon.Close()
	whole := next.pulls(ctx, t, stack).finish(ctx, t)
	closing.Screens().Showed("laptop", "the resumed pull", whole)
	closing.Screens().Says("laptop", "the resumed pull", userLocalModel+" is on this device")
	if err := <-next.ends; err != nil {
		t.Errorf("the resumed pull ended with %v", err)
	}
	if calls, _, _ := resumed.observed(); !slices.Equal(calls, []int{0, 0, 1, 1}) {
		t.Errorf("the resumed pull asked for the chunks %v times", calls)
	}
	if count := libraries.Load(); count != 1 {
		t.Errorf("the three pulls fetched the engine's library %d times", count)
	}
	closing.Effects().Did(attach15Model, file.Sha256)
	closing.Effects().Read(attach15Model, func(ctx context.Context) ([]string, error) {
		path, err := next.pull.WholePath(ctx, file)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		return []string{hex.EncodeToString(digest[:])}, nil
	})
	// with no pull and nobody there, the idle deadline ends it
	if err, exited := next.passIdle(ctx, t, clock, func() bool { return false }); !exited || err != nil || next.kept.Load() != 0 {
		t.Errorf("the idle daemon ended %t with %v, kept %d times by a pull that was over", exited, err, next.kept.Load())
	}
}

// The release's manifest with this laptop's engine, whose one library is served beside the model's chunks, and how often
// that library was asked for.
func attach15Engine(stack *parStack, mirror *userModelMirror) (*sidecar.InferManifest, *atomic.Int32) {
	const path, library = "/attach15-engine", "Synthetic engine library, never loaded.\n"
	digest, asked := sha256.Sum256([]byte(library)), &atomic.Int32{}
	manifest := mirror.manifest()
	manifest.Engines = []*sidecar.InferManifestEngine{{
		Platform: runtime.GOOS + "/" + runtime.GOARCH, Version: manifest.Engines[0].Version,
		Libraries: []*sidecar.InferManifestFile{{Name: "lib-attach15.so", Url: mirror.phoneApi + path, ByteCount: int64(len(library)),
			Sha256: hex.EncodeToString(digest[:])}},
	}}
	stack.world.T3().Api().SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if request.URL.Path != path {
			return mirror.observe(request, serve)
		}
		asked.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: int64(len(library)),
			Body: io.NopCloser(strings.NewReader(library))}, nil
	})
	return manifest, asked
}

// Waits for a command that ends with a failure, and answers all it showed.
func attach15Failed(ctx context.Context, t testing.TB, terminal *parTerminal) string {
	t.Helper()
	terminal.fails(ctx, t)
	terminal.stateLock.Lock()
	defer terminal.stateLock.Unlock()
	return terminal.output.String()
}

// Step 2: two idle sessions on the phone, compacted by hand.
func attach15Compactions(ctx context.Context, t testing.TB, stack *parStack, run *parStockRun, closing *caseClose) {
	t.Helper()
	core := stack.phone.app.Core()
	if err := core.SetInferLocalEngine(stack.engine); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	view, err := stack.phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, parent))
	if err != nil {
		t.Fatal(err)
	}
	parent = agentFoldersParent(t, stack.phone.app.Core())
	events := watchParEvents(t, view)
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	open := func(name string, turnCount int) *parLongTask {
		before := attach15Directories(t, parent)
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: parModelName, Tools: []string{"read"}, MaxTurnCount: turnCount})
		if err != nil {
			t.Fatalf("open the session %s on the phone: %v", name, err)
		}
		task := &parLongTask{ask: stack.canary("ATTACH-15 " + name + " prompt"), summary: stack.canary("ATTACH-15 " + name + " summary"),
			view: view, events: events, record: stack.phoneRecord, agent: agent}
		for _, directory := range attach15Directories(t, parent) {
			if !slices.Contains(before, directory) {
				task.writePages(t, stack, directory, name, 1, 2048)
			}
		}
		if len(task.pages) != 1 {
			t.Fatalf("the session %s opened no workspace of its own", name)
		}
		return task
	}
	answered, cut := open("answered", 0), open("cut", 1)

	// one session ends on an answer, the other on the page a tool read
	attach15Read(ctx, t, stack, answered, sidecar.HarnessStopEnded, parSays("The page is read."))
	attach15Read(ctx, t, stack, cut, sidecar.HarnessStopMaxTurns)
	run.checkpoint(ctx, t, stack, func() {
		attach15Compact(ctx, t, stack, answered, closing)
		attach15Compact(ctx, t, stack, cut, closing)
	})
	for _, task := range []*parLongTask{answered, cut} {
		attach15CheckRecord(ctx, t, stack, task)
		if err := view.Close(task.agent.Id().String()); err != nil {
			t.Fatal(err)
		}
	}
	closing.Effects().Read(attach15Summaries, func(ctx context.Context) ([]string, error) {
		kept := []string{}
		for _, task := range []*parLongTask{answered, cut} {
			signed, err := task.openSigned(ctx, stack)
			if err != nil {
				return nil, err
			}
			for _, node := range signed.Nodes {
				if attach15KeepsSummary(node, attach15SummaryType, task.summary) {
					kept = append(kept, task.summary)
				}
			}
		}
		return kept, nil
	})
}

// The directories in parent, one for each open session.
func attach15Directories(t testing.TB, parent string) []string {
	t.Helper()
	entries, err := agentFolders(parent)
	if err != nil {
		t.Fatal(err)
	}
	directories := []string{}
	for _, entry := range entries {
		directories = append(directories, filepath.Join(parent, entry.Name()))
	}
	return directories
}

// Dana asks a session to read its page, and it comes to rest for the reason given.
func attach15Read(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask, stop string, after ...*computetest.ScriptedTurn) {
	t.Helper()
	task.model = stack.engine.script(t, task.ask, append([]*computetest.ScriptedTurn{parReads(t, task.agent.Name(), 1)}, after...)...)
	if err := task.view.Prompt(task.agent.Id().String(), "Read the page. "+task.ask); err != nil {
		t.Fatal(err)
	}
	task.events.await(ctx, t, task.agent.Name()+"'s rest", task.agent.Id(), 1, func(event *sidecar.HarnessEvent) bool {
		reason := ""
		return event.Type == sidecar.HarnessEventAgentSettled && event.Decode("stopReason", &reason) && reason == stop
	})
	if err := task.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

// Dana compacts an idle session, sees it end well, and goes on in it.
func attach15Compact(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask, closing *caseClose) {
	t.Helper()
	name, id := task.agent.Name(), task.agent.Id()
	task.summaries = stack.engine.script(t, parSummaryOf(task.ask), parSummarizes(task.summary))
	if err := task.view.Compact(id.String(), ""); err != nil {
		t.Fatalf("compact the session %s: %v", name, err)
	}
	// the model that sums the session up is shown the read whole: its call and its result
	asked := parLastRequest(t, task.summaries)
	calls, results := attach15Exchanges(asked)
	if want := []string{name + "-read-1"}; !slices.Equal(calls, want) || !slices.Equal(results, want) {
		t.Errorf("the summary of %s was made from the calls %v and the results %v", name, calls, results)
	}
	if held := task.held(asked); !slices.Equal(held, []int{1}) {
		t.Errorf("the summary of %s was made without the page that was read: %v", name, held)
	}
	shown := task.events.await(ctx, t, name+"'s compaction", id, 2, func(event *sidecar.HarnessEvent) bool {
		return event.Type == sidecar.HarnessEventCompactionStart || event.Type == sidecar.HarnessEventCompactionEnd
	})
	result, failure := &sidecar.HarnessCompactionResult{}, ""
	if len(shown) != 2 || shown[0].Type != sidecar.HarnessEventCompactionStart || shown[1].Type != sidecar.HarnessEventCompactionEnd ||
		shown[1].Decode("errorMessage", &failure) || !shown[1].Decode("result", result) || !strings.Contains(result.Summary, task.summary) {
		t.Errorf("the phone showed %d events of %s's compaction, the failure %q and the result %+v", len(shown), name, failure, result)
	}
	closing.Effects().Did(attach15Summaries, task.summary)

	// the session goes on from the summary, and no request holds half an exchange
	goesOn := "Going on from the summary."
	stack.engine.script(t, task.ask, parSays(goesOn))
	if err := task.view.Prompt(id.String(), "Go on. "+task.ask); err != nil {
		t.Fatal(err)
	}
	task.events.await(ctx, t, name+"'s next answer", id, 1, parSaid(goesOn))
	if err := task.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	next := parLastRequest(t, task.model)
	calls, results = attach15Exchanges(next)
	if !slices.Equal(calls, results) {
		t.Errorf("after its compaction %s holds the calls %v and the results %v", name, calls, results)
	}
	if count := parCountIn(next, task.summary); count != 1 || len(task.held(next)) != 0 {
		t.Errorf("after its compaction %s holds the summary %d times and the pages %v", name, count, task.held(next))
	}
	lines := []string{}
	for _, event := range task.events.of(id, func(*sidecar.HarnessEvent) bool { return true }) {
		line, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	closing.Screens().Showed("phone", "the session "+name, "You: Read the page. "+task.ask+"\n"+strings.Join(lines, "\n"))
	closing.Screens().Says("phone", "the session "+name, task.summary, goesOn)
}

// The tool calls and the tool results a request holds, in order, by call id.
func attach15Exchanges(request *sidecar.InferRequest) (calls, results []string) {
	calls, results = []string{}, []string{}
	for _, message := range request.Messages {
		if message == nil {
			continue
		}
		for _, call := range message.ToolCalls {
			calls = append(calls, call.Id)
		}
		if message.Role == sidecar.InferRoleTool {
			results = append(results, message.ToolCallId)
		}
	}
	return calls, results
}

// Whether a signed node is a message of a compaction's, of customType, with the summary: the summary its session goes on
// from, or the model's own answer, which is kept whole beside the conversation.
func attach15KeepsSummary(node *sidecar.SessionReadNode, customType string, summary string) bool {
	return node.Body != nil && node.Body.GetType() == uint32(sidecar.SessionNodeCustomMessage) &&
		strings.Contains(string(node.Body.GetItem()), `"customType":"`+customType+`"`) && strings.Contains(string(node.Body.GetItem()), summary)
}

// The signed session keeps the call, its result and the summary, whatever the context gave up.
func attach15CheckRecord(ctx context.Context, t testing.TB, stack *parStack, task *parLongTask) {
	t.Helper()
	exchange, pages, answers, summaries := 0, 0, 0, 0
	for _, node := range task.signed(ctx, t, stack).Nodes {
		if node.Body == nil {
			continue
		}
		item, kind := string(node.Body.GetItem()), node.Body.GetType()
		if kind == uint32(sidecar.SessionNodeMessage) && strings.Contains(item, task.agent.Name()+"-read-1") {
			exchange++
			if strings.Contains(item, task.pages[0]+" opens") && strings.Contains(item, task.pages[0]+" ends") {
				pages++
			}
		}
		if attach15KeepsSummary(node, attach15AnswerType, task.summary) {
			answers++
		}
		if attach15KeepsSummary(node, attach15SummaryType, task.summary) {
			summaries++
		}
	}
	if exchange < 2 || pages != 1 || answers != 1 || summaries != 1 {
		t.Errorf("the signed session %s keeps %d messages of its read, %d with the page, %d answers that sum it up and %d summaries",
			task.agent.Name(), exchange, pages, answers, summaries)
	}
}
