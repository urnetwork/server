//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-8: the salt that starts each remote request's system text belongs to one run (DESIGN-COMPUTE §6.6, QD-1653 and
// QD-1654). Two jobs of Dana's own Harness and one Claude Code session through the gateway run on one laptop, over a
// direct provider and a model inside verified hardware. No failure here says a salt: a call is named by its run.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

const (
	scope8Fix       = "dana-fix"
	scope8Notes     = "dana-notes"
	scope8Later     = "dana-fix-later"
	scope8SessionId = "3f6ab3ac-84d2-4f05-a511-000000000088"
	scope8TurnCount = 3
	scope8Answer    = "The second arrangement is on the stand."
	// A salt's line before its value, and the line's length with 32 bytes in hex.
	scope8SaltPrefix     = "[ur:"
	scope8SaltLineLength = len(scope8SaltPrefix) + 64 + len("]")
)

// Claude Code's session is answered as CACHE-11's is, and an agent of Dana's own Harness with one sentence.
func scope8Respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	if bytes.Contains(call.Body, []byte("Read each of the rehearsal's notes in order")) {
		return cache11Answer(scope8TurnCount)(call)
	}
	return &computetest.FakeInferenceTurn{Deltas: []string{scope8Answer}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 9}}
}

// One remote call's system text as its upstream received it, the salt's line apart from what follows it.
type scope8Head struct {
	salt   string
	system string
	usage  *computetest.FakeInferenceUsage
}

// The start of a request to a model: its salt line, and the system text after it.
func readScope8Head(t testing.TB, what string, call *computetest.FakeInferenceCall) *scope8Head {
	t.Helper()
	contents := []cache11Content{}
	switch call.Api {
	case sidecar.InferApiMessages:
		body := &cache11MessagesBody{}
		if err := json.Unmarshal(call.Body, body); err != nil {
			t.Fatalf("read the request of %s: %v", what, err)
		}
		contents = cache11Contents(t, body.System)
	case sidecar.InferApiChatCompletions:
		body := &cache11ChatBody{}
		if err := json.Unmarshal(call.Body, body); err != nil || len(body.Messages) == 0 || body.Messages[0].Role != "system" {
			t.Fatalf("the request of %s starts with no system message: %v", what, err)
		}
		contents = cache11Contents(t, body.Messages[0].Content)
	default:
		t.Fatalf("%s went to an api the case has no model on: %s", what, call.Api)
	}
	text := ""
	for _, content := range contents {
		text += content.Text
	}
	head := &scope8Head{usage: call.Usage}
	head.salt, head.system = sidecar.InferCacheSaltCut(text)
	if len(head.salt) != scope8SaltLineLength || head.system == "" {
		t.Fatalf("the system text of %s does not start with a line of 32 bytes in hex, %d characters", what, len(head.salt))
	}
	if bytes.Count(call.Body, []byte(scope8SaltPrefix)) != 1 {
		t.Fatalf("the request of %s holds %d salt lines", what, bytes.Count(call.Body, []byte(scope8SaltPrefix)))
	}
	return head
}

// Dana's laptop: one daemon with the gateway, her own Harness and the app over it, whose folders outlive a restart.
type scope8Desk struct {
	t       testing.TB
	world   *cacheStackWorld
	dana    *directComputeCaller
	record  *sidecar.SidecarRecord
	vaultId sidecar.Id
	state   string
	socket  string
	cli     *userGatewayCli
	// the app's view of the runs, and what ends this run of the daemon and its app
	desk *cache21Desk
	stop func()
	// the case's calls so far by the job they belong to, each salt known once
	jobs  []*scope8Job
	asked int
	// called ahead of each prompt
	before func(asked int)
}

// One job of Dana's: an agent and its run, with the salt and the system text of its first call.
type scope8Job struct {
	name    string
	runId   sidecar.Id
	agentId sidecar.Id
	head    *scope8Head
}

// Dana's laptop with ur at a terminal, whose daemon is the test process.
func openScope8Desk(ctx context.Context, t testing.TB, world *cacheStackWorld, executable string, dana *directComputeCaller, record *sidecar.SidecarRecord) *scope8Desk {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-scope-8-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "scope-8"
	home, config := filepath.Join(directory, "home"), filepath.Join(directory, "config")
	unitDirectory := filepath.Join(config, "systemd", "user")
	self := &scope8Desk{t: t, world: world, dana: dana, record: record, vaultId: dana.vaultId,
		state: filepath.Join(directory, "state", "ur", instance), socket: filepath.Join(directory, "ur", instance+".sock")}
	for _, path := range []string{home, unitDirectory, self.state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// the case is the daemon, so the install finds its unit in place and starts none
	if err := os.WriteFile(filepath.Join(unitDirectory, "ur@"+instance+".service"), []byte("# The case's daemon runs in the test process.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self.cli = &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(directory, "state"), "XDG_CONFIG_HOME=" + config,
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
	t.Setenv("XDG_RUNTIME_DIR", directory)
	self.start(ctx)
	t.Cleanup(func() { self.stop() })
	return self
}

// Starts the daemon as ur daemon does, over the device as it runs now, and opens the app on it.
func (self *scope8Desk) start(ctx context.Context) {
	t, running := self.t, self.dana.device.Sidecar()
	t.Helper()
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: self.cli.instance, Home: self.cli.home, StateDirectory: self.state, Version: sidecar.Version,
		SocketPath: self.socket, Local: settings.LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: self.state, Settings: settings.Gateway})
	hosts := sidecar.GatewayDaemonHosts(daemon)
	gateway.SetHosts(hosts)
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{})
	fronts.SetRecorder(sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts}))
	server := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(settings, sidecar.Version))
	gateway.SetRunBinder(server.Binder().GatewayRunBinder())
	for _, method := range slices.Concat(gateway.DaemonMethods(), fronts.DaemonMethods(), gateway.RunnerDaemonMethods(), daemon.HarnessMethods(),
		sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), sidecar.DaemonComputeDisclosureMethods(nil), sidecar.DaemonComputeMethods(nil),
		safeDeskContinueMethods(running)) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	if status := gateway.Start(); status.Hold && !status.Serving {
		t.Fatalf("the gateway's port is not served again: %+v", status)
	}
	self.cli.daemon = daemon
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	app := openScope8App(ctx, t, self.cli, running)
	view, err := app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	events, unlisten := watchUserBotFileEvents(ctx, view)
	self.desk = &cache21Desk{t: t, world: self.world.World, vaultId: self.vaultId, device: self.dana.device, record: self.record, cli: self.cli, app: app, view: view, events: events}
	stopped := false
	self.stop = func() {
		if stopped {
			return
		}
		stopped = true
		unlisten()
		closeUserStartSelectionRemote(t, app)
		gateway.Close()
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Dana's daemon: %v", err)
		}
	}
}

// The app on cli's daemon, which tells it of running. The desk closes it with the daemon.
func openScope8App(ctx context.Context, t testing.TB, cli *userGatewayCli, running *sidecar.Sidecar) *sdk.Sidecar {
	t.Helper()
	identity := running.Identity()
	for _, method := range []*sidecar.DaemonMethod{sidecar.DaemonEventsMethod(cli.daemon.Events()), {
		Name: "status",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			status := running.Status()
			return map[string]any{"networks": []map[string]any{{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}}}, nil
		},
	}} {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = cli.instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatalf("open the app on Dana's daemon: %v", err)
	}
	if err := s5Wait(ctx, func() error {
		if id := app.GetSidecarId(); id == nil || id.String() != identity.SidecarId.String() {
			return errors.New("the app has not read the daemon's device")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return app
}

// Stops the laptop's daemon, gateway and Sidecar in order and starts them again on what they kept.
func (self *scope8Desk) restart(ctx context.Context) {
	t, before := self.t, self.dana.device.Sidecar()
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	self.stop()
	// as ur daemon stops its networks: each run's session is given back while the store still answers
	if err := before.CloseAndWait(ctx); err != nil {
		t.Fatalf("stop the laptop: %v", err)
	}
	if err := self.dana.device.Restart(ctx); err != nil {
		t.Fatalf("restart the laptop: %v", err)
	}
	running := self.dana.device.Sidecar()
	if running == before {
		t.Fatal("the laptop's sidecar did not stop")
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.dana.device, self.vaultId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("read Dana's vault again: %v", err)
	}
	// the way to the models and the record stand before the Harness opens, which takes up its open runs as it does
	self.dana = self.world.attachDirectCaller(ctx, self.dana.device)
	self.dana.vaultId = self.vaultId
	if err := self.dana.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	self.record = prepareUserBotFileRecord(ctx, t, running)
	self.start(ctx)
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Reopen(ctx); err != nil {
		t.Fatalf("take up the open runs: %v", err)
	}
	for _, job := range self.jobs {
		agent, open := harness.Agent(job.agentId)
		if !open || agent.Run().Id() != job.runId {
			t.Fatalf("%s did not come back on its run", job.name)
		}
		if id, err := self.desk.view.NewAgent(fmt.Sprintf(`{"name":%q}`, job.name)); err != nil || id != job.agentId.String() {
			t.Fatalf("open %s in the restarted app: %v", job.name, err)
		}
	}
}

// Starts one of Dana's jobs from the app.
func (self *scope8Desk) job(name string, model string) *scope8Job {
	self.t.Helper()
	agent := self.desk.agent(&sidecar.HarnessAgentSpec{Name: name, Model: model})
	job := &scope8Job{name: name, runId: agent.Run().Id(), agentId: agent.Id()}
	self.jobs = append(self.jobs, job)
	return job
}

// Dana continues source's run in the app under a new name, from its newest message.
func (self *scope8Desk) continues(ctx context.Context, source *scope8Job, name string) *scope8Job {
	t := self.t
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	spec, err := json.Marshal(&sidecar.SessionContinueSpec{RunId: source.runId, Act: sidecar.SessionContinueActClone, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	newRunId, err := self.desk.view.Continue(string(spec))
	if err != nil {
		t.Fatalf("continue %s: %v", source.name, err)
	}
	harness, err := self.dana.device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range harness.Agents() {
		if agent.Run().Id().String() == newRunId && newRunId != source.runId.String() {
			// the continuation holds the salt and the system text it takes over
			job := &scope8Job{name: name, runId: agent.Run().Id(), agentId: agent.Id(), head: source.head}
			self.jobs = append(self.jobs, job)
			return job
		}
	}
	t.Fatalf("no agent runs the continuation of %s", source.name)
	return nil
}

// The model job's next call takes, picked in the app.
func (self *scope8Desk) move(job *scope8Job, model string) {
	self.t.Helper()
	if err := self.desk.view.SetModel(job.agentId.String(), model); err != nil {
		self.t.Fatalf("move %s to %s: %v", job.name, model, err)
	}
}

// Dana's next message to job, answered by one call at model, whose system text starts as the job's first call's did.
func (self *scope8Desk) ask(ctx context.Context, job *scope8Job, model string, text string) *scope8Head {
	t := self.t
	t.Helper()
	self.asked++
	if self.before != nil {
		self.before(self.asked)
	}
	what := fmt.Sprintf("%s's message %d on %s", job.name, self.asked, model)
	directCount, teeCount := len(self.world.provider.Calls()), len(self.world.tee.chutes.Calls())
	agent := userBotFileAgent(t, self.dana.device.Sidecar(), job.agentId.String())
	turn := self.desk.prompt(ctx, agent, text)
	if answer := turn.answer(agent); answer != scope8Answer {
		t.Fatalf("%s was answered %q\n%s", what, answer, turn.results())
	}
	direct, tee := self.world.provider.Calls()[directCount:], cache11TeeCalls(t, self.world)[teeCount:]
	calls := slices.Concat(direct, tee)
	if len(calls) != 1 || (len(tee) == 1) != (model == teeWorldModel) || !bytes.Contains(calls[0].Body, []byte(text)) {
		t.Fatalf("%s made %d calls at the direct provider and %d inside verified hardware, want its own one", what, len(direct), len(tee))
	}
	head := readScope8Head(t, what, calls[0])
	if job.head == nil {
		for _, other := range self.jobs {
			if other.head != nil && other.head.salt == head.salt {
				t.Fatalf("%s starts with the salt of %s, a run of its own", what, other.name)
			}
		}
		job.head = head
	}
	if head.salt != job.head.salt {
		t.Fatalf("%s does not start with its run's salt", what)
	}
	if head.system != job.head.system {
		t.Fatalf("%s changed the run's system text after the salt", what)
	}
	return head
}

// Claude Code's calls at the direct provider for one part of its session, each with its salt and Claude Code's own
// system text after it.
func (self *scope8Desk) claude(ctx context.Context, transcript *conformance.Transcript, session *conformance.TranscriptSession) ([]*computetest.FakeInferenceCall, []*scope8Head) {
	t := self.t
	t.Helper()
	count := len(self.world.provider.Calls())
	runCache11Session(t, ctx, self.cli, transcript, session, nil)
	calls := self.world.provider.Calls()[count:]
	if len(calls) != len(session.Requests) || len(self.world.provider.Refusals()) != 0 {
		t.Fatalf("the provider took %d calls of Claude Code's %d and refused %d", len(calls), len(session.Requests), len(self.world.provider.Refusals()))
	}
	heads := []*scope8Head{}
	for index, call := range calls {
		what := "Claude Code's " + session.Requests[index].Name
		head := readScope8Head(t, what, call)
		if head.system != cache11SystemText {
			t.Fatalf("%s does not carry Claude Code's own system text after the salt", what)
		}
		if heads = append(heads, head); head.salt != heads[0].salt {
			t.Fatalf("%s does not start with its session's salt", what)
		}
	}
	return calls, heads
}

// A gateway call's conversation as the provider received it, the salt's line cut.
func scope8Conversation(t testing.TB, call *computetest.FakeInferenceCall) []cache11Block {
	t.Helper()
	body := &cache11MessagesBody{}
	if err := json.Unmarshal(call.Body, body); err != nil {
		t.Fatal(err)
	}
	blocks := cache11MessagesBlocks(t, body)
	_, text := sidecar.InferCacheSaltCut(strings.TrimPrefix(blocks[0].place, "system:"))
	blocks[0].place = "system:" + text
	return blocks
}

// SCOPE-8: two jobs started alike on one laptop never share a salt; one keeps its salt from the direct provider to
// verified hardware and back, into its continuation and through a restart; and the gateway draws Claude Code's session
// another after the restart, at the cost of one cache miss, while the record keeps the words Claude Code sent.
func TestE2eUserScope8(t *testing.T) {
	run := newUserVariantRun(t, "SCOPE-8", "default")
	closing := newCaseClose(t, "SCOPE-8", nil)
	closing.leaveOut("the case holds each prompt and each of Claude Code's requests to its one call", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case settles every call once, books them and holds nothing back (checkCache11Charges)", sidecartest.CaseCheckMoney)
	closing.leaveOut("Dana's other device opens the signed runs and rebuilds Claude Code's requests (checkRecord)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	transcript := userGate2Transcript(t)
	executable := buildUserGatewayUr(t)
	writeCache11Claude(t, executable)
	settings := defaultCacheStackSettings()
	settings.Tee = true
	runCacheStackCase(t, settings, scope8Respond, func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, records := world.addDana(ctx, "dana-two-jobs", 2)
		desk := openScope8Desk(ctx, t, world, executable, callers[0], records[0])
		faults := 0
		desk.before = func(asked int) {
			if run.Chaos && asked == 2+int(run.Seed%4) {
				cutCacheBroker(ctx, world.directComputeWorld, world.callCount, desk.dana, fmt.Sprintf("message %d", asked))
				faults++
			}
		}
		for _, tier := range []string{sidecar.HarnessModelsTierOpus, sidecar.HarnessModelsTierSonnet, sidecar.HarnessModelsTierHaiku} {
			desk.cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=claude", "--tier="+tier, cacheStackMarkedModel)
		}
		installCache11Gateway(t, ctx, world, desk.cli, desk.dana.device.Sidecar())
		canary := world.T3().Net().Capture().CanaryText("SCOPE-8 prompt")

		// 1. Two jobs started with the same words.
		fix, notes := desk.job(scope8Fix, cacheStackMarkedModel), desk.job(scope8Notes, cacheStackMarkedModel)
		question := "Which arrangement is on the stand? " + canary
		first := desk.ask(ctx, fix, cacheStackMarkedModel, question)
		second := desk.ask(ctx, notes, cacheStackMarkedModel, question)
		if first.system != second.system {
			t.Fatal("the two jobs differ in more than their salts, so their salts are not what keeps them apart")
		}
		if first.usage.CachedInputTokens != 0 || second.usage.CachedInputTokens != 0 {
			t.Fatalf("a job's first call read %d and %d tokens of another run's from the provider's cache", first.usage.CachedInputTokens, second.usage.CachedInputTokens)
		}
		// One of them moves to verified hardware and back.
		desk.move(fix, teeWorldModel)
		desk.ask(ctx, fix, teeWorldModel, "Who wrote it?")
		desk.move(fix, cacheStackMarkedModel)
		if back := desk.ask(ctx, fix, cacheStackMarkedModel, "When is it played?"); back.usage.CachedInputTokens == 0 {
			t.Fatal("the run came back to the direct provider and read none of its own prefix")
		}
		desk.ask(ctx, notes, cacheStackMarkedModel, "Who turns the pages?")
		later := desk.continues(ctx, fix, scope8Later)
		desk.ask(ctx, later, cacheStackMarkedModel, "And after the interval?")

		// 2. Claude Code asks, asks again, and asks the same once more after the restart.
		session := cache11Session(t, transcript.Sessions[0], &cache11SessionArgs{Id: scope8SessionId, Model: cacheStackMarkedModel, TurnCount: scope8TurnCount, Again: true})
		calls, heads := desk.claude(ctx, transcript, session)
		for _, job := range desk.jobs {
			if job.head.salt == heads[0].salt {
				t.Fatalf("Claude Code's session shares the salt of %s", job.name)
			}
		}
		if again := calls[scope8TurnCount]; again.Usage.CachedInputTokens == 0 {
			t.Fatal("the same request sent twice read nothing from the provider's cache, so a restart could cost nothing")
		}
		desk.restart(ctx)
		repeated := *session
		last := *session.Requests[scope8TurnCount]
		last.Name = "repeat after the restart"
		repeated.Requests = []*conformance.TranscriptRequest{&last}
		afterCalls, afterHeads := desk.claude(ctx, transcript, &repeated)
		if afterHeads[0].salt == heads[0].salt {
			t.Fatal("the restarted gateway sent the salt it held in memory before")
		}
		if usage := afterCalls[0].Usage; usage.CachedInputTokens != 0 || usage.CacheWriteTokens == 0 {
			t.Fatalf("the repeated request read %d tokens from the cache and wrote %d, want one whole miss", usage.CachedInputTokens, usage.CacheWriteTokens)
		}
		if !slices.Equal(scope8Conversation(t, calls[scope8TurnCount]), scope8Conversation(t, afterCalls[0])) {
			t.Fatal("the repeated request differs in more than its salt")
		}
		// The jobs of Dana's own Harness keep theirs, which their record holds.
		desk.ask(ctx, later, cacheStackMarkedModel, "Is there an encore?")
		desk.move(notes, teeWorldModel)
		desk.ask(ctx, notes, teeWorldModel, "Is the hall booked?")
		desk.ask(ctx, fix, cacheStackMarkedModel, "Which key is it in?")

		salts := map[string]string{"Claude Code before the restart": heads[0].salt, "Claude Code after the restart": afterHeads[0].salt, fix.name: fix.head.salt, notes.name: notes.head.salt}
		desk.checkRecord(ctx, records[1], append(slices.Clone(session.Requests), &last), salts)
		checkCache11Charges(t, ctx, world, desk.dana, len(world.provider.Calls()), world.callCount())
		desk.checkUnsaid(ctx, closing, salts)

		desk.cli.confirm(t, ctx, "take the gateway's settings out", "uninstall", "claude", "--gateway")
		if removed := desk.cli.status(t, ctx); removed.Listener.Serving || len(removed.Grants.Grants) != 0 {
			t.Fatalf("the uninstall left a gateway grant: %+v", removed)
		}
		for _, job := range desk.jobs {
			if err := desk.desk.view.Close(job.agentId.String()); err != nil {
				t.Fatalf("close %s: %v", job.name, err)
			}
		}
		desk.stop()
		closing.Screens().Says(cache21DeskLaptop, cache21DeskView, scope8Answer)
		closing.finish(ctx, t)
		run.AddFaults(faults)
		run.Complete()
	})
}

// What Dana's phone reads of the runs: every request of Claude Code's as it sent it, before and after the restart, in
// one run that names no salt, and each job's recorded system text starting with its salt.
func (self *scope8Desk) checkRecord(ctx context.Context, phone *sidecar.SidecarRecord, requests []*conformance.TranscriptRequest, salts map[string]string) {
	t := self.t
	t.Helper()
	userBot4Flush(ctx, t, self.record)
	reader := phone.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("sync the record on Dana's phone: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatalf("read the record on Dana's phone: %v", err)
	}
	runs, err := self.dana.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	sessionRunIds := map[sidecar.Id]bool{}
	entries, _ := reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindModelCall)
	for _, entry := range entries {
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			t.Fatal(err)
		}
		if held, err := runs.Get(runId); err == nil && held != nil && slices.Contains(held.SessionIds, scope8SessionId) {
			sessionRunIds[runId] = true
		}
	}
	if len(sessionRunIds) != 1 {
		t.Fatalf("Claude Code's session has %d runs, want the one it went on in", len(sessionRunIds))
	}
	open := func(runId sidecar.Id) *sidecar.SessionRunView {
		t.Helper()
		view, err := phone.SessionReader().Open(ctx, self.vaultId, runId)
		if err != nil {
			t.Fatalf("open a run on Dana's phone: %v", err)
		}
		return view
	}
	for runId := range sessionRunIds {
		view := open(runId)
		if len(view.Calls) != len(requests) {
			t.Fatalf("the phone opened %d of Claude Code's calls, want %d", len(view.Calls), len(requests))
		}
		for index, call := range view.Calls {
			rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
			if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil {
				t.Fatalf("Claude Code's %s does not rebuild from the record: %v", requests[index].Name, err)
			}
			want := cache11HarnessBlocks(t, requests[index].Body)
			for at := range want {
				want[at].marker, want[at].inner = "", ""
			}
			if !slices.Equal(cache11RequestBlocks(rebuilt.Request), want) {
				t.Fatalf("the record of Claude Code's %s is not what it sent", requests[index].Name)
			}
		}
		for _, node := range view.Nodes {
			if node.Invalid != nil || node.Body == nil {
				t.Fatalf("a node of Claude Code's run did not open: %v", node.Invalid)
			}
			if restored, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes); err != nil {
				t.Fatalf("restore a node of Claude Code's run: %v", err)
			} else {
				if bytes.Contains(restored, []byte(scope8SaltPrefix)) {
					t.Fatal("the record of Claude Code's run holds a salt, which only the gateway's memory may")
				}
			}
		}
	}
	for _, job := range self.jobs {
		started := 0
		view := open(job.runId)
		for _, node := range view.Nodes {
			if node.Body == nil || node.Invalid != nil {
				t.Fatalf("a node of %s did not open: %v", job.name, node.Invalid)
			}
			restored, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes)
			if err != nil {
				t.Fatalf("restore a node of %s: %v", job.name, err)
			}
			for name, salt := range salts {
				count := bytes.Count(restored, []byte(salt))
				if count != 0 && salt != job.head.salt {
					t.Errorf("the record of %s holds the salt of %s", job.name, name)
				}
				if salt == job.head.salt {
					// the first line of a system text, as its JSON holds it
					if count != bytes.Count(restored, []byte(`"`+salt+`\n`)) {
						t.Errorf("the record of %s holds its salt elsewhere than at the start of its system text", job.name)
					}
					started += count
				}
			}
		}
		if started == 0 {
			t.Errorf("the recorded system text of %s does not start with its salt", job.name)
		}
	}
}

// Neither what the app and the terminal show of the runs nor the broker holds a salt, a key made from one or a word of
// the runs.
func (self *scope8Desk) checkUnsaid(ctx context.Context, closing *caseClose, salts map[string]string) {
	t := self.t
	t.Helper()
	agents, err := self.desk.view.Agents()
	if err != nil {
		t.Fatal(err)
	}
	closing.Screens().Showed(cache21DeskLaptop, "the app's list of the runs", agents)
	closing.Screens().Says(cache21DeskLaptop, "the app's list of the runs", scope8Fix, scope8Notes, scope8Later)
	status, err := self.cli.command(ctx, self.cli.executable, "gateway", "status").CombinedOutput()
	if err != nil {
		t.Fatalf("ur gateway status: %v", err)
	}
	forbidden := map[string]string{"Claude Code's system text": "Read each of the rehearsal's notes in order", "a job's answer": scope8Answer}
	for name, salt := range salts {
		key, err := sidecar.InferCacheSaltRoutingKey(salt)
		if err != nil {
			t.Fatal(err)
		}
		value := strings.TrimSuffix(strings.TrimPrefix(salt, scope8SaltPrefix), "]")
		forbidden["the salt of "+name], forbidden["the cache key of "+name] = value, key
		for what, shown := range map[string]string{"the app's list of the runs": agents, "ur gateway status": string(status)} {
			if strings.Contains(shown, value) || strings.Contains(shown, key) {
				t.Errorf("%s shows the salt of %s", what, name)
			}
		}
		for _, envelope := range self.world.tee.faults.Envelopes() {
			if bytes.Contains(envelope, []byte(value)) {
				t.Errorf("a sealed call crossed the broker with the salt of %s in the clear", name)
			}
		}
	}
	self.world.checkDirectLog(forbidden)
}
