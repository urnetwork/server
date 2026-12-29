//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's desk in the GATE cases: her enrolled laptop and phone in the private
// compute world, the laptop's one router over a scripted local model, the
// direct provider and, in a TEE world, Chutes' attested machines, and the
// daemon that serves ur, the app and the gateway as ur daemon wires them. The
// daemon can stop and start again on the same state, as a planned restart does.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/mcp"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	userGateLocalModel = computetest.ScriptedModelDefaultName
	// $2 a million tokens either way over a million-token window: a few long calls spend an agent's day.
	userGateLongModel = "engy-" + directFixtureOther + "-off"
	// The direct model's window and most output, wide enough for a harness's own prompt and tools.
	userGateWindow     = 200_000
	userGateLongWindow = 1_000_000
	userGateMaxOutput  = 4_096
	userGateFunding    = 100 * computeLedgerCredit
)

// Dana's desk: her laptop and phone, the providers behind them, and what each of them recorded.
type userGateDesk struct {
	t             testing.TB
	ctx           context.Context
	world         *directComputeWorld
	laptop, phone *directComputeCaller
	router        *sidecar.EnrolledDirectInferTest
	policy        *computetest.FakePolicyDevice
	local         *computetest.ScriptedModel
	tee           *teeComputeWorld
	cli           *userGatewayCli
	app           *sdk.Sidecar
	writer        *sidecar.SidecarRecord
	reader        *sidecar.RecordReader
	sessions      *sidecar.SessionReader

	directory, stateDirectory string
	settings                  *sidecar.SidecarSettings
	daemon                    *sidecar.Daemon
	daemonDone                chan error
	gateway                   *sidecar.GatewayServer
	approvals                 *sidecar.ApprovalGate
	// Ages the gateway's tokens alone.
	tokenClock *directFixtureClock
	// The charges checkLedger booked, and what they cost by kind.
	bookedCount int
	kindSpent   map[computemodel.ComputeChargeKind]int64
	// what the case wrote in Dana's store beside her note
	files []*caseRepoFile
	// what the network had bought before the desk opened, userGateFunding where a case names none
	fundedNanoUsd int64
	// The bursts scripted so far, which make each answer its own.
	burstCount int
	// The unpaid calls recorded, and the one response a dearer model gave.
	localCount int
	limitedId  string
}

// Lists the fixture's direct models as a harness needs them, with tools, images and a long window, and its TEE model
// with tools; the provider's own prices stay. changes add to the answer.
func publishUserGateCatalog(t testing.TB, ctx context.Context, world *directComputeWorld, changes ...func(*protocol.InferCatalogAnswer)) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("fixture catalog: %v", err)
	}
	version := versions[0]
	for _, model := range version.Answer.Models {
		model.Tools = true
		if model.Kind != protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT {
			continue
		}
		model.ContextWindow, model.MaxOutput, model.Modalities = userGateWindow, userGateMaxOutput, []string{"text", "image"}
		if model.Model == directFixtureOther {
			model.ContextWindow = userGateLongWindow
		}
	}
	for _, change := range changes {
		change(version.Answer)
	}
	worst := int64(0)
	for _, model := range version.Answer.Models {
		if model.Kind == protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT {
			worst = max(worst, (model.ContextWindow*model.InputNanoUsdPerMillion+model.MaxOutput*model.OutputNanoUsdPerMillion)/1_000_000)
		}
	}
	for _, exposure := range version.Exposures {
		exposure.WorstCaseNanoUsd = worst
	}
	version.Version++
	version.PublishedTime = world.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	world.provider.SetBalance(world.signer.key.Hotkey(), 1_000_000_000)
}

// Enrolls Dana's two devices, funds her network and starts the laptop's daemon. The world's policy and catalog stand
// as the case left them. tee is the TEE world around world, or nil where the case has none.
func newUserGateDesk(t testing.TB, ctx context.Context, world *directComputeWorld, executable, name string, tee *teeComputeWorld) *userGateDesk {
	t.Helper()
	var callers []*directComputeCaller
	if tee == nil {
		callers = world.addCallersWithFunding(ctx, name, 2, userGateFunding)
	} else {
		callers = tee.addTeeCallers(ctx, name, 2)
	}
	return openUserGateDesk(t, ctx, world, executable, callers[0], callers[1], tee)
}

// Starts the daemon of one of Dana's enrolled computers, laptop here, whose record her phone reads. A phone may read more
// than one.
func openUserGateDesk(t testing.TB, ctx context.Context, world *directComputeWorld, executable string, laptop, phone *directComputeCaller, tee *teeComputeWorld) *userGateDesk {
	t.Helper()
	desk := &userGateDesk{t: t, ctx: ctx, world: world, laptop: laptop, phone: phone, tee: tee, settings: sidecar.DefaultSidecarSettings()}
	for index, caller := range []*directComputeCaller{laptop, phone} {
		running := caller.device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			// the daemon's record loop reads its stream's head at its start, before any call
			if err := record.PrepareDirectWrites(ctx); err != nil {
				t.Fatal(err)
			}
			desk.writer = record
		} else {
			desk.reader, desk.sessions = record.Reader(), record.SessionReader()
		}
	}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: nil})
	if err != nil {
		t.Fatal(err)
	}
	desk.local = model
	desk.router = desk.attachRouter(desk.laptop, model)
	desk.tokenClock = &directFixtureClock{}
	if err := desk.laptop.device.Sidecar().InstallGatewayClockForTest(desk.tokenClock); err != nil {
		t.Fatal(err)
	}

	desk.directory, err = os.MkdirTemp("", "ur-gate-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(desk.directory) })
	const instance = "gate-desk"
	home, config := filepath.Join(desk.directory, "home"), filepath.Join(desk.directory, "config")
	unitDirectory := filepath.Join(config, "systemd", "user")
	desk.stateDirectory = filepath.Join(desk.directory, "state", "ur", instance)
	for _, path := range []string{filepath.Join(home, ".codex"), filepath.Join(home, ".claude"), unitDirectory, desk.stateDirectory, filepath.Join(desk.directory, "ur")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// the fixture is the daemon, so the install finds its unit in place and starts none
	for path, content := range map[string]string{
		filepath.Join(unitDirectory, "ur@"+instance+".service"): "# Fixture daemon runs in the test process.\n",
		filepath.Join(home, ".codex", "config.toml"):            "# Dana's preferences\nmodel = \"personal-fixture\"\n",
		filepath.Join(home, ".claude", "settings.json"):         "{\n  \"theme\": \"dark\",\n  \"model\": \"personal-fixture\"\n}\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	desk.cli = &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + desk.directory, "XDG_STATE_HOME=" + filepath.Join(desk.directory, "state"), "XDG_CONFIG_HOME=" + config,
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
	installUserGateHarnesses(t, desk.cli)
	desk.startDaemon()
	t.Cleanup(desk.stopDaemon)

	// the app reaches the same daemon by the name its app group gives the socket
	if err := os.Symlink(desk.socketPath(), filepath.Join(desk.directory, sidecar.DaemonAppGroupSocketName(instance))); err != nil {
		t.Fatal(err)
	}
	appSettings := sdk.DefaultSidecarSettings()
	appSettings.Instance, appSettings.DaemonSocketDir = instance, desk.directory
	if desk.app, err = sdk.NewSidecarRemote(nil, appSettings); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(desk.app.Close)
	return desk
}

// The device's one router, its marks, budgets, disclosures and settlement the release's.
func (self *userGateDesk) attachRouter(caller *directComputeCaller, model *computetest.ScriptedModel) *sidecar.EnrolledDirectInferTest {
	self.t.Helper()
	policy, err := self.world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.world.policy, Sources: []sidecar.ComputePolicySource{self.world.tickets}})
	if err != nil {
		self.t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(self.ctx); err != nil {
		self.t.Fatal(err)
	}
	if caller == self.laptop {
		self.policy = policy
	}
	args := &sidecar.EnrolledDirectInferTestArgs{
		Device: caller.device.Sidecar(), Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.world.apiClient(),
		Egress: caller.egress, ProviderRoots: self.world.provider.RootCAs(), Reporter: caller.keeps, SettleAtBroker: true,
	}
	if model != nil {
		args.Engine, args.Manifest = model, model.Manifest()
	}
	if self.tee != nil {
		// the device's own path to Chutes' machines, its verifier over the stand-in vendors
		self.tee.extension.caller(args)
	}
	router, err := sidecar.NewEnrolledDirectInferForTest(args)
	if err == nil {
		err = router.InstallOnDevice()
	}
	if err == nil {
		err = router.InstallBroker()
	}
	if err != nil {
		self.t.Fatal(err)
	}
	return router
}

func (self *userGateDesk) socketPath() string {
	return filepath.Join(self.directory, "ur", self.cli.instance+".sock")
}

// Starts the daemon as ur daemon does: the gateway over the daemon's networks with its recorder and run handles, MCP
// with the check of what ur install sealed, and the methods ur and the app call.
func (self *userGateDesk) startDaemon() {
	self.t.Helper()
	daemon, err := sidecar.NewDaemon(self.ctx, &sidecar.DaemonSettings{
		Instance: self.cli.instance, Home: self.cli.home, StateDirectory: self.stateDirectory, Version: sidecar.Version,
		SocketPath: self.socketPath(), Local: self.settings.LocalSettings,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	running := self.laptop.device.Sidecar()
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		self.t.Fatal(err)
	}
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: self.stateDirectory, Settings: self.settings.Gateway})
	hosts := sidecar.GatewayDaemonHosts(daemon)
	gateway.SetHosts(hosts)
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{})
	fronts.SetRecorder(sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts}))
	server := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(self.settings, sidecar.Version))
	server.Binder().SetConfigCheck(mcp.HarnessConfigCheck(mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{
		StateDirectory: self.stateDirectory, Executable: func() (string, error) { return self.cli.executable, nil }, Ingest: self.settings.Ingest,
	}).Check))
	gateway.SetRunBinder(server.Binder().GatewayRunBinder())
	catalog := mcp.NewDaemonMcpCatalog(server, nil)
	catalog.Install(server)
	mcp.InstallMcpCatalogPlaceholders(catalog, server)
	// what the installed MCP configuration's ur mcp relays to
	if err := daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		self.t.Fatal(err)
	}
	methods := slices.Concat(gateway.DaemonMethods(), fronts.DaemonMethods(), gateway.RunnerDaemonMethods(), server.DaemonMethods(),
		sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: self.ctx}), sidecar.DaemonComputeDisclosureMethods(nil),
		sidecar.DaemonComputeMethods(nil), sidecar.DaemonComputeTermsMethods(nil), sidecar.DaemonPlanMethods(), sidecar.DaemonWebSearchMethods(nil))
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			self.t.Fatal(err)
		}
	}
	if status := gateway.Start(); status.Hold && !status.Serving {
		self.t.Fatalf("the gateway's port is not served again: %+v", status)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	self.daemon, self.gateway, self.daemonDone = daemon, gateway, done
	if self.app != nil {
		// the app's session ended with the daemon before: a read on it may find that out, and the next one dials anew
		if _, err := self.app.Compute().Balance(); err != nil {
			self.balance()
		}
	}
}

// Stops the daemon in ur daemon's order at a planned restart: the gateway's calls in flight end first, new ones refused
// meanwhile, then the daemon ends, and the gateway's port last.
func (self *userGateDesk) stopDaemon() {
	self.t.Helper()
	if self.daemon == nil {
		return
	}
	self.gateway.Drain(context.WithoutCancel(self.ctx))
	self.daemon.Close()
	if err := <-self.daemonDone; err != nil {
		self.t.Errorf("close Dana's daemon: %v", err)
	}
	self.gateway.Close()
	self.daemon = nil
}

// Begins the daemon's planned restart: answers once harness was told to come back later, with a channel closed when the
// last open call ended. It asks with an empty request, which goes nowhere before the restart begins either.
func (self *userGateDesk) drainDaemon(harness *userGateHarness) <-chan struct{} {
	self.t.Helper()
	stopped, gateway := make(chan struct{}), self.gateway
	go func() {
		defer close(stopped)
		gateway.Drain(self.ctx)
	}()
	for {
		reply := harness.call(&userGateHarnessOrder{Path: "/v1/responses", Body: "{}"})
		if reply.Status == http.StatusServiceUnavailable && reply.Header.Get("Retry-After") != "" {
			break
		}
		if reply.Status != http.StatusBadRequest {
			self.t.Fatalf("a new call during the planned restart got HTTP %d %s", reply.Status, reply.Body)
		}
	}
	select {
	case <-stopped:
		self.t.Fatal("the gateway stopped under its open calls")
	default:
	}
	return stopped
}

// Sets each harness's tiers to model, by the command Dana types.
func (self *userGateDesk) setModels(harness, model string, tiers ...string) {
	self.t.Helper()
	for _, tier := range tiers {
		self.cli.confirm(self.t, self.ctx, "set the models key?", "models", "set", "--harness="+harness, "--tier="+tier, model)
	}
}

// The one grant of harness.
func (self *userGateDesk) grant(harness string) *sidecar.GatewayGrantView {
	self.t.Helper()
	status := self.cli.status(self.t, self.ctx)
	var found *sidecar.GatewayGrantView
	for _, view := range status.Grants.Grants {
		if view.Grant == nil || view.Grant.Harness != harness {
			continue
		}
		if found != nil {
			self.t.Fatalf("%s has two grants", harness)
		}
		found = view
	}
	if found == nil {
		self.t.Fatalf("%s has no grant: %+v", harness, status.Grants)
	}
	return found
}

// Reports event through the one hook ur install wrote for it in the harness's own file, as the harness does.
func (self *userGateDesk) reportHook(harness *userGateHarness, event string, fields map[string]any, path ...string) {
	self.t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{self.cli.home}, path...)...))
	if err != nil {
		self.t.Fatal(err)
	}
	var settings userRecordHarnessHookConfig
	if err := json.Unmarshal(data, &settings); err != nil || len(settings.Hooks[event]) != 1 || len(settings.Hooks[event][0].Hooks) != 1 {
		self.t.Fatalf("ur install %s wrote no %s hook: %v: %s", harness.name, event, err, data)
	}
	reported := map[string]any{"hook_event_name": event, "cwd": self.cli.home}
	for name, value := range fields {
		reported[name] = value
	}
	body, err := json.Marshal(reported)
	if err != nil {
		self.t.Fatal(err)
	}
	if reply := harness.call(&userGateHarnessOrder{Op: "run", Argv: []string{"/bin/sh", "-c", settings.Hooks[event][0].Hooks[0].Command},
		Body: string(body)}); reply.Status != 0 {
		self.t.Fatalf("%s's %s hook ended with %d: %s", harness.name, event, reply.Status, reply.Body)
	}
}

// Dana's view of the disclosure id, which she has acknowledged.
func (self *userGateDesk) disclosure(id string) *sidecar.ComputeDisclosureView {
	self.t.Helper()
	list, err := self.laptop.device.Sidecar().ComputeDisclosures(self.ctx, "en")
	if err != nil {
		self.t.Fatal(err)
	}
	for _, view := range list.Disclosures {
		if view.Id == id {
			if view.Acknowledged != view.Version || !view.Covered {
				self.t.Fatalf("the acknowledged disclosure reads %+v", view)
			}
			return view
		}
	}
	self.t.Fatalf("no disclosure %s", id)
	return nil
}

// One question a command asks at the terminal and what Dana types.
type userGateAnswer struct {
	prompt, answer string
	// asked any number of times, none too, before the next question
	repeated bool
}

// How long one ur command may take at the terminal, its questions included.
const userGateCommandTimeout = time.Minute

// Installs harness on the gateway, acknowledging each disclosure as it is asked, and answers all the command showed.
func (self *userGateDesk) installGateway(harness string) string {
	self.t.Helper()
	return self.converse([]userGateAnswer{
		{prompt: `type "I understand"`, answer: sidecar.HarnessDisclosureAcknowledgment, repeated: true},
		{prompt: "write these changes", answer: "y"},
	}, "install", harness, "--gateway")
}

// Runs one ur command at Dana's terminal, answering its questions in the order it asks them, and answers all it showed.
func (self *userGateDesk) converse(answers []userGateAnswer, args ...string) string {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, userGateCommandTimeout)
	defer cancel()
	command := self.cli.command(ctx, self.cli.executable, args...)
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Rows: 60, Cols: 400})
	if err != nil {
		self.t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	shown, read, buffer := "", 0, make([]byte, 4096)
	// where the text not yet answered asks question, or -1
	asked := func(question int) int {
		if len(answers) <= question {
			return -1
		}
		return strings.Index(shown[read:], answers[question].prompt)
	}
	for {
		n, readErr := terminal.Read(buffer)
		shown += strings.ReplaceAll(string(buffer[:n]), "\r", "")
		for 0 < len(answers) {
			at := asked(0)
			if next := asked(1); answers[0].repeated && 0 <= next && (at < 0 || next < at) {
				answers = answers[1:]
				continue
			}
			if at < 0 {
				break
			}
			read += at + len(answers[0].prompt)
			if _, err := terminal.WriteString(answers[0].answer + "\n"); err != nil {
				self.t.Fatalf("answer ur %v: %v", args, err)
			}
			if !answers[0].repeated {
				answers = answers[1:]
			}
		}
		if readErr != nil {
			break
		}
	}
	unasked := slices.ContainsFunc(answers, func(answer userGateAnswer) bool { return !answer.repeated })
	casePrinted(command, shown)
	if err := command.Wait(); err != nil || unasked {
		self.t.Fatalf("ur %v ended with questions %+v unasked: %v\n%s", args, answers, err, shown)
	}
	return shown
}

// Dana raises an agent's daily budget in the app, approves it on her phone and lets the app finish it.
func (self *userGateDesk) raiseBudget(agentId sidecar.Id, current, amount int64) {
	self.t.Helper()
	if self.approvals == nil {
		gate, err := self.world.InstallApprovalGate(self.ctx, self.laptop.device)
		if err != nil {
			self.t.Fatal(err)
		}
		self.approvals = gate
	}
	const summary = "Codex reached today's budget"
	args, err := json.Marshal(&sidecar.ComputeBudgetRaiseArgs{AgentId: &agentId, Period: "day", CurrentNanoUsd: current, AmountNanoUsd: amount, Summary: summary})
	if err != nil {
		self.t.Fatal(err)
	}
	raise := func() *sidecar.ComputeBudgetRaiseResult {
		self.t.Helper()
		answer, err := self.app.Compute().RaiseBudget(string(args))
		if err != nil {
			self.t.Fatalf("raise the budget in the app: %v", err)
		}
		result := &sidecar.ComputeBudgetRaiseResult{}
		if err := json.Unmarshal([]byte(answer), result); err != nil {
			self.t.Fatalf("read the app's raise: %v: %s", err, answer)
		}
		return result
	}
	pending := raise()
	if pending.Outcome != sidecar.ComputeBudgetRaisePending || pending.ApprovalId == nil {
		self.t.Fatalf("the app's raise came to %+v before anyone approved it", pending)
	}
	if err := self.writer.Flush(self.ctx); err != nil {
		self.t.Fatalf("publish the raise: %v", err)
	}
	approver, err := self.phone.device.Sidecar().ApprovalApprover()
	if err != nil {
		self.t.Fatal(err)
	}
	items, err := approver.Pending(self.ctx)
	if err != nil {
		self.t.Fatal(err)
	}
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == *pending.ApprovalId })
	if index < 0 || items[index].Render == nil || items[index].Render.Summary != summary {
		self.t.Fatalf("Dana's phone does not show the raise among %d requests", len(items))
	}
	if err := approver.Decide(self.ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: items[index].RequestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		self.t.Fatalf("approve the raise on the phone: %v", err)
	}
	record, err := self.phone.device.Sidecar().Record()
	if err == nil {
		err = record.Flush(self.ctx)
	}
	if err == nil {
		err = self.approvals.Inbox().Poll(self.ctx)
	}
	if err != nil {
		self.t.Fatalf("bring the phone's approval to the laptop: %v", err)
	}
	if done := raise(); done.Outcome != sidecar.ComputeBudgetRaiseDone {
		self.t.Fatalf("the approved raise came to %+v", done)
	}
}

// Runs one ur command to its end with no terminal.
func (self *userGateDesk) ur(args ...string) (string, error) {
	command := self.cli.command(self.ctx, self.cli.executable, args...)
	output, err := command.CombinedOutput()
	casePrinted(command, string(output))
	return string(output), err
}

// A Responses request as Codex sends it: nothing stored, streamed, its own tools and the hosted search it always lists.
type userGateResponse struct {
	model  string
	prompt string
	// Items after the prompt: tool calls and their results, earlier turns.
	items []any
	image string
	tools []string
	// Text ahead of the prompt that makes the session long.
	history string
}

// The request as the harness sends it, with a history and a picture where the case has them.
func (self *userGateResponse) body(t testing.TB) string {
	t.Helper()
	content := []any{map[string]any{"type": "input_text", "text": self.prompt}}
	if self.image != "" {
		content = append(content, map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + self.image})
	}
	input := []any{}
	if self.history != "" {
		input = append(input,
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": self.history}}},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Read."}}})
	}
	input = append(input, map[string]any{"type": "message", "role": "user", "content": content})
	input = append(input, self.items...)
	tools := []any{map[string]any{"type": "web_search", "external_web_access": true}}
	for _, name := range self.tools {
		tools = append(tools, map[string]any{"type": "function", "name": name, "description": "Run it.", "parameters": map[string]any{"type": "object"}})
	}
	data, err := json.Marshal(map[string]any{"model": self.model, "instructions": "Work in Dana's folder.", "store": false, "stream": true,
		"include": []string{"reasoning.encrypted_content"}, "input": input, "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A completed Responses stream: its id, text and tool calls, in order.
type userGateResponseAnswer struct {
	id    string
	text  string
	calls []*userGateResponseCall
}

// A tool call in an answer.
type userGateResponseCall struct {
	CallId    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Reads the completed response from a stream's own last event.
func (self *userGateHarnessReply) response(t testing.TB) *userGateResponseAnswer {
	t.Helper()
	if self.Error != "" || self.Status != http.StatusOK {
		t.Fatalf("the harness's call came to HTTP %d, %s: %s", self.Status, self.Error, self.Body)
	}
	for _, line := range strings.Split(self.Body, "\n") {
		data, found := strings.CutPrefix(line, "data: ")
		if !found || !strings.Contains(data, `"response.completed"`) {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Id     string `json:"id"`
				Output []struct {
					Type string `json:"type"`
					userGateResponseCall
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("read the completed response: %v", err)
		}
		if event.Type != "response.completed" {
			continue
		}
		answer := &userGateResponseAnswer{id: event.Response.Id}
		for _, item := range event.Response.Output {
			switch item.Type {
			case "message":
				for _, part := range item.Content {
					answer.text += part.Text
				}
			case "function_call":
				call := item.userGateResponseCall
				answer.calls = append(answer.calls, &call)
			}
		}
		return answer
	}
	t.Fatalf("the harness's stream did not complete: %s", self.Body)
	return nil
}

// The API error a refused call carried, before or inside its stream.
type userGateRefusal struct {
	Status  int
	Code    string
	Type    string
	Message string
}

// The refusal in a reply, whichever of the wires' forms it has.
func (self *userGateHarnessReply) refusal(t testing.TB) *userGateRefusal {
	t.Helper()
	if self.Error != "" {
		t.Fatalf("the harness's call failed in transport: %s", self.Error)
	}
	type refusal struct {
		Code    string `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	documents := []string{self.Body}
	for _, line := range strings.Split(self.Body, "\n") {
		if data, found := strings.CutPrefix(line, "data: "); found {
			documents = append(documents, data)
		}
	}
	for _, document := range documents {
		var body struct {
			Error    *refusal `json:"error"`
			Response struct {
				Error *refusal `json:"error"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(document), &body) != nil {
			continue
		}
		found := body.Error
		if found == nil {
			found = body.Response.Error
		}
		if found != nil {
			return &userGateRefusal{Status: self.Status, Code: found.Code, Type: found.Type, Message: found.Message}
		}
	}
	t.Fatalf("the harness's call was not refused: HTTP %d %s", self.Status, self.Body)
	return nil
}

// Fails unless the call was refused with code.
func (self *userGateHarnessReply) refused(t testing.TB, status int, code string) *userGateRefusal {
	t.Helper()
	refusal := self.refusal(t)
	// Messages has no code of its own, so its message starts with it
	named := refusal.Code == code || refusal.Type == code || strings.HasPrefix(refusal.Message, code+": ")
	if !named || status != 0 && refusal.Status != status {
		t.Fatalf("the call was refused as %+v, want HTTP %d %s", refusal, status, code)
	}
	return refusal
}

// The names GET /v1/models offers the harness.
func (self *userGateHarness) models() []string {
	self.t.Helper()
	reply := self.call(&userGateHarnessOrder{Method: http.MethodGet, Path: "/v1/models"})
	var list struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(reply.Body), &list); err != nil || reply.Status != http.StatusOK {
		self.t.Fatalf("%s's model list: HTTP %d %s, %v", self.name, reply.Status, reply.Body, err)
	}
	names := []string{}
	for _, model := range list.Data {
		names = append(names, model.Id)
	}
	return names
}

// One model_call another device verified, its entry beside it.
type userGateRecordedCall struct {
	entry *sidecar.RecordReadEntry
	body  *protocol.ModelCallBody
}

// The model calls the phone reads from the laptop's record, after every pending write went out.
func (self *userGateDesk) recordedCalls() []*userGateRecordedCall {
	self.t.Helper()
	if err := self.writer.Flush(self.ctx); err != nil {
		self.t.Fatalf("flush the laptop's record: %v", err)
	}
	if err := self.reader.Sync(self.ctx, self.laptop.vaultId); err != nil {
		self.t.Fatalf("read the record on the phone: %v", err)
	}
	if _, err := self.reader.FetchBodies(self.ctx, self.laptop.vaultId, nil); err != nil {
		self.t.Fatalf("open the record's bodies on the phone: %v", err)
	}
	entries, _ := self.reader.EntriesOfKinds(self.laptop.vaultId, 0, sidecar.RecordKindModelCall)
	calls := []*userGateRecordedCall{}
	for _, entry := range entries {
		body := &protocol.ModelCallBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			self.t.Fatal(err)
		}
		calls = append(calls, &userGateRecordedCall{entry: entry, body: body})
	}
	return calls
}

// The recorded call of one response, which must be exactly one.
func (self *userGateDesk) recordedCall(responseId string) *userGateRecordedCall {
	self.t.Helper()
	var found *userGateRecordedCall
	calls := self.recordedCalls()
	for _, call := range calls {
		if call.body.GetRequestId() != responseId {
			continue
		}
		if found != nil {
			self.t.Fatalf("response %s is recorded twice", responseId)
		}
		found = call
	}
	if found == nil {
		self.t.Fatalf("response %s is not among the %d calls recorded", responseId, len(calls))
	}
	return found
}

// One session entry of the record, by its node id.
type userGateRecordedNode struct {
	entry *sidecar.RecordReadEntry
	body  *protocol.SessionEntryBody
}

// What the phone reads of the laptop's record, by the node's id.
func (self *userGateDesk) recordedNodes() map[string]*userGateRecordedNode {
	self.t.Helper()
	entries, _ := self.reader.EntriesOfKinds(self.laptop.vaultId, 0, sidecar.RecordKindSessionEntry)
	nodes := map[string]*userGateRecordedNode{}
	for _, entry := range entries {
		body := &protocol.SessionEntryBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			self.t.Fatal(err)
		}
		nodes[string(body.GetNodeId())] = &userGateRecordedNode{entry: entry, body: body}
	}
	return nodes
}

// A recorded call's own entry, its last input's and its first output's.
func (self *userGateDesk) recordedEntries(call *userGateRecordedCall) [3]*sidecar.RecordReadEntry {
	self.t.Helper()
	nodes, context := self.recordedNodes(), call.body.GetContext()
	input := nodes[string(context.GetInputNodeId())]
	if len(context.GetOutputNodeIds()) == 0 || input == nil || nodes[string(context.GetOutputNodeIds()[0])] == nil {
		self.t.Fatalf("the recorded call %s does not link its input to its answer", call.body.GetRequestId())
	}
	return [3]*sidecar.RecordReadEntry{call.entry, input.entry, nodes[string(context.GetOutputNodeIds()[0])].entry}
}

// The nodes of a recorded call's session as the phone reads them, by id.
func (self *userGateDesk) recordedSession(call *userGateRecordedCall) map[string]*sidecar.SessionReadNode {
	self.t.Helper()
	view, err := self.sessions.Open(self.ctx, self.laptop.vaultId, self.recordedRun(call.body.GetRequestId()))
	if err != nil {
		self.t.Fatalf("the phone does not open the session of %s: %v", call.body.GetRequestId(), err)
	}
	nodes := map[string]*sidecar.SessionReadNode{}
	for _, node := range view.Nodes {
		if id, ok := node.NodeId(); ok {
			nodes[string(id.Bytes())] = node
		}
	}
	return nodes
}

// The whole item of the session's node id, with every part that stands apart from it put back.
func (self *userGateDesk) recordedItem(call *userGateRecordedCall, nodes map[string]*sidecar.SessionReadNode, id string) string {
	self.t.Helper()
	node := nodes[id]
	if node == nil || node.Invalid != nil {
		self.t.Fatalf("the recorded session of %s breaks at an entry: %+v", call.body.GetRequestId(), node)
	}
	held := node
	if same := node.Body.GetSameAs(); len(same) != 0 {
		held = nodes[string(same)]
	}
	if held == nil || held.Body == nil {
		self.t.Fatalf("the recorded session of %s names an item the phone does not hold", call.body.GetRequestId())
	}
	for _, part := range held.Body.GetParts() {
		if _, ok := held.PartBytes[part.GetPointer()]; !ok {
			self.t.Fatalf("the recorded session of %s lacks its part %s of %d bytes", call.body.GetRequestId(), part.GetPointer(), part.GetSize())
		}
	}
	item, err := sidecar.SessionItemRestore(held.Body.GetItem(), held.Body.GetParts(), held.PartBytes)
	if err != nil {
		self.t.Fatalf("the recorded session of %s does not go back together: %v", call.body.GetRequestId(), err)
	}
	return string(item)
}

// The whole text of a recorded call's context as the phone reads it, from the session's start to its last input.
func (self *userGateDesk) recordedContext(call *userGateRecordedCall) string {
	self.t.Helper()
	nodes := self.recordedSession(call)
	texts := []string{}
	for id := string(call.body.GetContext().GetInputNodeId()); id != ""; id = string(nodes[id].Body.GetParentNodeId()) {
		texts = append(texts, self.recordedItem(call, nodes, id))
	}
	slices.Reverse(texts)
	return strings.Join(texts, "\n")
}

// The items a recorded call answered, whole, in order.
func (self *userGateDesk) recordedAnswer(call *userGateRecordedCall) []string {
	self.t.Helper()
	nodes := self.recordedSession(call)
	items := []string{}
	for _, id := range call.body.GetContext().GetOutputNodeIds() {
		items = append(items, self.recordedItem(call, nodes, string(id)))
	}
	return items
}

// Dana's own files under her home, by path: what an install must leave as it found them.
func readUserGateFiles(t testing.TB, home string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Every charge the app's charge list shows, newest first.
func (self *userGateDesk) charges() []*sidecar.ComputeChargeRow {
	self.t.Helper()
	rows := []*sidecar.ComputeChargeRow{}
	for cursor := ""; ; {
		answer, err := self.app.Compute().Charges(fmt.Sprintf(`{"cursor":%q}`, cursor))
		if err != nil {
			self.t.Fatalf("read the app's charges: %v", err)
		}
		var page sidecar.ComputeChargesView
		if err := json.Unmarshal([]byte(answer), &page); err != nil {
			self.t.Fatalf("read the app's charges: %v", err)
		}
		for _, row := range page.Charges {
			rows = append(rows, row.Charge)
		}
		if page.NextCursor == "" {
			return rows
		}
		cursor = page.NextCursor
	}
}

// Dana's money as the app shows it.
func (self *userGateDesk) balance() *sidecar.ComputeBalance {
	self.t.Helper()
	answer, err := self.app.Compute().Balance()
	if err != nil {
		self.t.Fatalf("read the app's balance: %v", err)
	}
	var balance sidecar.ComputeBalance
	if err := json.Unmarshal([]byte(answer), &balance); err != nil {
		self.t.Fatalf("read the app's balance: %v", err)
	}
	return &balance
}

// Each agent's net spend and count of charges over the app's spend screen's days.
func (self *userGateDesk) spendByAgent() map[sidecar.Id]*sidecar.ComputeSpendFigures {
	self.t.Helper()
	figures := map[sidecar.Id]*sidecar.ComputeSpendFigures{}
	for _, line := range self.spend("agent").Lines {
		for _, view := range line.Rows {
			if view.Row.AgentId == nil {
				continue
			}
			sum := figures[*view.Row.AgentId]
			if sum == nil {
				sum = &sidecar.ComputeSpendFigures{}
				figures[*view.Row.AgentId] = sum
			}
			for _, day := range view.Row.Days {
				sum.AmountNanoUsd += day.AmountNanoUsd
				sum.Count += day.Count
			}
		}
	}
	return figures
}

// The app's spend screen, broken down by one dimension.
func (self *userGateDesk) spend(by string) *sidecar.ComputeSpendView {
	self.t.Helper()
	answer, err := self.app.Compute().Spend(fmt.Sprintf(`{"by":%q}`, by))
	if err != nil {
		self.t.Fatalf("read the app's spend: %v", err)
	}
	spend := &sidecar.ComputeSpendView{}
	if err := json.Unmarshal([]byte(answer), spend); err != nil {
		self.t.Fatalf("read the app's spend: %v", err)
	}
	return spend
}

// Checks that the ledger settled exactly want calls since the desk opened, each one charge, holding nothing after.
func (self *userGateDesk) checkLedger(want int, spentNanoUsd int64) []*sidecar.ComputeChargeRow {
	self.t.Helper()
	// a settlement the broker could not answer at once, as over its restart, is sent again within the minute
	if err := self.router.Settlements.AwaitKept(self.ctx, 0); err != nil {
		self.t.Fatalf("%d of the laptop's calls have not settled: %v", len(self.router.Settlements.Kept()), err)
	}
	self.world.book(self.ctx, self.laptop.device.Sidecar().Identity().NetworkId, want-self.bookedCount)
	self.bookedCount = want
	funded := self.fundedNanoUsd
	if funded == 0 {
		funded = userGateFunding
	}
	balance := self.balance()
	if balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != funded-spentNanoUsd {
		self.t.Fatalf("Dana's balance is %+v, want %d spent and nothing held", balance, spentNanoUsd)
	}
	rows := self.charges()
	total, seen := int64(0), map[string]bool{}
	self.kindSpent = map[computemodel.ComputeChargeKind]int64{}
	for _, row := range rows {
		total += row.AmountNanoUsd
		index := slices.IndexFunc(computemodel.ComputeChargeKinds(), func(kind computemodel.ComputeChargeKind) bool { return kind.String() == row.Kind.String() })
		if index < 0 {
			self.t.Fatalf("the app shows a charge of an unknown kind: %+v", row)
		}
		self.kindSpent[computemodel.ComputeChargeKinds()[index]] += row.AmountNanoUsd
		seen[row.SubjectRef.String()] = true
	}
	if len(rows) != want || len(seen) != want || total != spentNanoUsd {
		self.t.Fatalf("the app shows %d charges of %d calls for %d nano-USD, want %d for %d", len(rows), len(seen), total, want, spentNanoUsd)
	}
	return rows
}

// Waits until the gateway has no open call, so nothing a cut left behind is still running.
func (self *userGateDesk) awaitProviderCalls(want int) []*computetest.FakeInferenceCall {
	self.t.Helper()
	for {
		ended := self.world.provider.CallEnded()
		calls := self.world.provider.Calls()
		if len(calls) == want && !slices.ContainsFunc(calls, func(call *computetest.FakeInferenceCall) bool { return call.Ended.IsZero() }) {
			return calls
		}
		if want < len(calls) {
			self.t.Fatalf("the provider took %d calls, want %d", len(calls), want)
		}
		select {
		case <-ended:
		case <-self.ctx.Done():
			self.t.Fatalf("wait for %d provider calls to end, %d taken: %v", want, len(calls), self.ctx.Err())
		}
	}
}

// Fails where one of texts, by its name, reached a URnetwork service on the wire, in a log or in a store.
func (self *userGateDesk) checkPrivacy(texts map[string]string) {
	self.t.Helper()
	services := self.world.T3().Net().Capture()
	stores, err := sidecart3.CaptureStores(self.world.T3().Net(), nil)
	if err != nil {
		self.t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.world.serviceLog, services} {
		for name, text := range texts {
			capture.Forbid(name, []byte(text))
		}
		for _, finding := range capture.Scan() {
			self.t.Errorf("%s reached %s of %s as %s", finding.Needle, finding.Class, finding.Source, finding.Form)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 || self.world.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
		self.t.Fatalf("the scan read %d objects, %d keys, %d rows and %d log lines, errors %v", objects, keys, rows,
			self.world.serviceLog.ItemCount(sidecartest.PrivacyClassLog), stores.Errors())
	}
}

// Ends a case at the desk in closing. Dana's credits paid for the calls checkLedger last counted and for nothing after
// them, her laptop's log holds both devices and her note beside statements, and none of words reached a service.
func (self *userGateDesk) finish(closing *caseClose, statements []string, words ...string) {
	self.t.Helper()
	network := self.laptop.network
	closing.plantPayWords(words...)
	note := closing.tierNote(self.ctx, self.t, network)
	closing.expectWallets(self.ctx, self.t, &payWallet{
		network: network, credited: cmp.Or(self.fundedNanoUsd, userGateFunding), kindSpent: self.kindSpent, files: append(slices.Clone(self.files), note),
		statements: slices.Concat([]string{"sidecar_admit"}, statements, []string{"repo_create", "repo_grant"}),
		// what Dana's own terminal prints, through the daemon the case ran on
		status: func(context.Context) (string, error) { return self.ur("compute", "status") },
	})
	closing.finish(self.ctx, self.t)
}

// The gateway's address as another program on the laptop dials it.
func (self *userGateDesk) gatewayAddress() string {
	self.t.Helper()
	status := self.cli.status(self.t, self.ctx)
	if !status.Listener.Serving {
		self.t.Fatalf("the gateway does not serve: %+v", status.Listener)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(status.Listener.Port))
}

// What a chaos run adds to a case at a desk: evs's answer to the nth push from now to its person's vault is lost, on which
// her other devices read what the desk recorded. The func it returns ends it.
func (self *userGateDesk) losePush(stock *userVariantRun, nth int) (over func()) {
	self.t.Helper()
	if !stock.Chaos {
		return func() {}
	}
	device := self.laptop.device
	vaultId := awaitWorldMemberVault(self.ctx, self.t, device.Follower(), device.MemberId)
	return stock.Disturb(self.t, self.world.World, 0, 1, userLostPush(nth, vaultId))
}

// Prints the case's qualification once every check of it passed.
func reportUserGate(t *testing.T, name, variant string, started time.Time) {
	t.Helper()
	seed := os.Getenv(worldBurstSeedEnv)
	if t.Failed() || t.Skipped() || seed == "" {
		return
	}
	if got := os.Getenv("SIDECAR_E2E_VARIANT"); got != variant {
		t.Fatalf("%s runs on the %s variant, not %q", name, variant, got)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":0}`,
		name, variant, seed, os.Getenv("SIDECAR_E2E_CHAOS") == "1")
	t.Logf("%s took %s", name, time.Since(started).Round(time.Millisecond))
}
