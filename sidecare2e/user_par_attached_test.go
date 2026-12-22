//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-12's busy sessions: recorded harnesses open on Sam's laptop with a turn in
// progress, and the runs he sends to their models from his phone and his
// terminal. No harness process and no provider is reached.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/creack/pty"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// where a chaos run may lose EVS
	userPar12BeforeQueue = "before the busy sessions are sent any run"
	userPar12BeforeIdle  = "after the busy sessions' turns ended"

	// what a queued run's card says when its sender chose to queue it, and when
	// nothing its sender picks could have started it beside the busy turn
	userPar12Waits   = "starts when that session next finishes a turn"
	userPar12NoStart = "queued: this harness can't start another session"
)

// userPar12Session is one harness's session on the laptop, its own turn in
// progress until the case says it ended.
type userPar12Session struct {
	host  *sidecar.AttachedHarnessHost
	relay *sidecar.AttachedHarnessRelay
	name  string
	model string

	stateLock sync.Mutex
	recorded  []sidecar.AttachedTaskOrigin
}

// The harness as its own hook and relay show it: the folder it works in, what it
// may do there and that it is busy.
type userPar12Harness struct {
	binary, client, version string
	project                 string
	readOnly                bool
}

func openUserPar12Session(ctx context.Context, t testing.TB, host *sidecar.AttachedHarnessHost, laptop *sidecar.Sidecar, pid int, harness *userPar12Harness) *userPar12Session {
	t.Helper()
	networkId := laptop.Identity().NetworkId
	process := sidecar.ProcessIdentity{Pid: pid, StartMillis: 91}
	session := &userPar12Session{host: host, name: "recorded-" + harness.binary, model: "harness/" + harness.binary + "/recorded",
		relay: &sidecar.AttachedHarnessRelay{NetworkId: networkId, Binary: harness.binary, Agent: harness.binary, Client: harness.client,
			Version: harness.version, Process: process, Current: func() bool { return true }}}
	permission := "ask"
	if harness.readOnly {
		permission = "plan"
	}
	if err := host.Observe(ctx, session.relay, &sidecar.AttachedHarnessHook{
		NetworkId: networkId, Process: process, Binary: harness.binary, Version: harness.version, Session: session.name,
		Project: harness.project, Directory: t.TempDir(), Permission: permission, ReadOnly: harness.readOnly,
		Model: "recorded", Effort: "high", Start: true, Paths: []string{"hook"},
		RecordStart: func(_ context.Context, origin sidecar.AttachedTaskOrigin) error {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			session.recorded = append(session.recorded, origin)
			return nil
		},
	}); err != nil {
		t.Fatalf("open the recorded %s session: %v", harness.binary, err)
	}
	return session
}

// The runs the session's record says it started, in order.
func (self *userPar12Session) started() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	runs := []string{}
	for _, origin := range self.recorded {
		runs = append(runs, origin.ThreadId.String())
	}
	return runs
}

// The busy session looks at its queue as it does while its turn goes on, and is
// handed nothing.
func (self *userPar12Session) look(ctx context.Context, t testing.TB) {
	t.Helper()
	delivery, err := self.host.Next(ctx, self.relay, self.name, "hook", false)
	if err != nil {
		t.Fatalf("the busy %s session's queue: %v", self.relay.Binary, err)
	}
	if delivery != nil {
		t.Fatalf("a run reached the busy %s session's turn: %+v", self.relay.Binary, delivery)
	}
}

// The session's turn is over: it takes the next run, which must be this one, and
// answers it.
func (self *userPar12Session) work(ctx context.Context, t testing.TB, run, task, answer string) {
	t.Helper()
	delivery, err := self.host.Next(ctx, self.relay, self.name, "hook", true)
	if err != nil || delivery == nil {
		t.Fatalf("the idle %s session took no run: %v", self.relay.Binary, err)
	}
	if delivery.Thread.String() != run || !strings.HasSuffix(delivery.Text, task) || delivery.NewSession {
		t.Fatalf("the idle session took %+v, want %s %q", delivery, run, task)
	}
	if err := self.host.Complete(ctx, self.relay, self.name, "hook", delivery.Thread, answer, "completed", ""); err != nil {
		t.Fatalf("answer %q: %v", task, err)
	}
}

// userPar12Runs is Sam's view of his runs on one device.
type userPar12Runs struct {
	runs *sdk.SidecarHarnessRuns
}

// Sends a run and answers its id. The session's offer may still be on its way to
// the device.
func (self *userPar12Runs) start(ctx context.Context, t testing.TB, request map[string]any) string {
	t.Helper()
	started := &sidecar.DaemonRunStarted{}
	awaitPassiveVaultT3(t, ctx, "a run to send", func(context.Context) (bool, error) {
		raw, err := self.runs.Start(string(userProgramJson(t, request)))
		if err != nil && (strings.Contains(err.Error(), "no_such_offer") || strings.Contains(err.Error(), "no open matching session")) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, json.Unmarshal([]byte(raw), started)
	})
	if started.Run == "" {
		t.Fatalf("the run was not sent: %+v", started)
	}
	return started.Run
}

// The run's card once it holds, the session looking at its queue meanwhile.
func (self *userPar12Runs) await(ctx context.Context, t testing.TB, session *userPar12Session, run, what string, holds func(*sidecar.DaemonRunCard) bool) *sidecar.DaemonRunCard {
	t.Helper()
	var last *sidecar.DaemonRunCard
	defer func() {
		if t.Failed() {
			t.Logf("the card last read %+v", last)
		}
	}()
	awaitPassiveVaultT3(t, ctx, what, func(ctx context.Context) (bool, error) {
		session.look(ctx, t)
		raw, err := self.runs.List()
		if err != nil {
			return false, err
		}
		cards := []*sidecar.DaemonRunCard{}
		if err := json.Unmarshal([]byte(raw), &cards); err != nil {
			return false, err
		}
		for _, card := range cards {
			if card.Id == run {
				last = card
				return holds(card), nil
			}
		}
		return false, nil
	})
	return last
}

// A run that ended, however it did.
func userPar12Over(card *sidecar.DaemonRunCard) bool {
	return card.State == "finished" || card.State == "stopped" || card.State == "failed"
}

// The card of a run waiting behind the busy turn, at its place, with why.
func (self *userPar12Runs) awaitQueued(ctx context.Context, t testing.TB, session *userPar12Session, run string, place int, reason string) *sidecar.DaemonRunCard {
	t.Helper()
	card := self.await(ctx, t, session, run, "the run's place in the queue", func(card *sidecar.DaemonRunCard) bool { return card.State != "sent" })
	if card.State != "queued" || card.Position != place || card.Reason != reason || !card.Stoppable {
		t.Fatalf("the run's card reads %+v, want place %d and %q", card, place, reason)
	}
	return card
}

// userPar12Command is `ur run` in a terminal of its own, following its run.
type userPar12Command struct {
	terminal *os.File
	exited   chan error

	stateLock sync.Mutex
	output    bytes.Buffer
	changed   chan struct{}
}

// Runs `ur run` and answers its question as Sam does.
func startUserPar12Command(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) *userPar12Command {
	t.Helper()
	command := cli.command(ctx, cli.executable, append([]string{"run"}, args...)...)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatalf("open a terminal for ur run: %v", err)
	}
	run := &userPar12Command{terminal: terminal, exited: make(chan error, 1), changed: make(chan struct{})}
	go func() {
		buffer := make([]byte, 4096)
		for {
			count, err := terminal.Read(buffer)
			run.take(buffer[:count])
			if err != nil {
				break
			}
		}
		run.exited <- command.Wait()
		terminal.Close()
	}()
	run.await(ctx, t, "[y/N] ")
	if _, err := terminal.WriteString("y\n"); err != nil {
		t.Fatalf("answer ur run: %v", err)
	}
	return run
}

func (self *userPar12Command) take(output []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.output.Write(output)
	close(self.changed)
	self.changed = make(chan struct{})
}

// Waits until the terminal shows text, and answers all it shows.
func (self *userPar12Command) await(ctx context.Context, t testing.TB, text string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		output, changed := self.output.String(), self.changed
		self.stateLock.Unlock()
		if strings.Contains(output, text) {
			return output
		}
		select {
		case <-changed:
		case err := <-self.exited:
			self.exited <- err
			t.Fatalf("ur run ended before it showed %q: %v\n%s", text, err, output)
		case <-ctx.Done():
			t.Fatalf("ur run never showed %q: %v\n%s", text, ctx.Err(), output)
		}
	}
}

// The run `ur run` names.
func (self *userPar12Command) run(ctx context.Context, t testing.TB) string {
	t.Helper()
	for line := range strings.Lines(self.await(ctx, t, "\nrun ")) {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "run "); ok {
			return id
		}
	}
	t.Fatal("ur run named no run")
	return ""
}

// Waits for the command to end by itself once its run is over.
func (self *userPar12Command) wait(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case err := <-self.exited:
		if err != nil {
			t.Fatalf("ur run: %v\n%s", err, self.output.String())
		}
	case <-ctx.Done():
		t.Fatalf("ur run did not end with its run: %v", ctx.Err())
	}
}

// userPar12Desk is Sam's two devices with the harnesses' terms accepted: a phone
// that sends runs, and the laptop the sessions are open on.
type userPar12Desk struct {
	world   *World
	host    *sidecar.AttachedHarnessHost
	device  *sidecart3.T3Device
	laptop  *sidecar.Sidecar
	phone   *userPar12Runs
	app     *sdk.Sidecar
	cli     *userGatewayCli
	vaultId sidecar.Id
}

// The harness that documents no way to start another session (section 7.12), in
// its read-only mode.
var userPar12Copilot = &userPar12Harness{binary: "copilot", client: "copilot-cli", version: "1.0.118", project: "atlas", readOnly: true}

// Opens a recorded session on the laptop, and answers what closes it.
func (self *userPar12Desk) open(ctx context.Context, t testing.TB, pid int, harness *userPar12Harness) (*userPar12Session, func()) {
	t.Helper()
	session := openUserPar12Session(ctx, t, self.host, self.laptop, pid, harness)
	return session, func() {
		if err := self.host.CloseRelay(ctx, session.relay); err != nil {
			t.Errorf("close the recorded %s session: %v", harness.binary, err)
		}
	}
}

func withUserPar12Desk(t *testing.T, name string, run func(context.Context, testing.TB, *userPar12Desk)) {
	t.Helper()
	requireUserSdkFixture(t)
	disclosures := readSafetySettingsDisclosureFixture(t)
	executable := buildUserGatewayUr(t)
	// no commit of any ledger: a recording proves nothing about the live path
	sidecar.OpenAttachedReleaseForTest(t, strings.Repeat("f", 40), sidecar.AttachedReleasePathForTest{Binary: "claude", Version: "2.1.334", Path: "hook"},
		sidecar.AttachedReleasePathForTest{Binary: "copilot", Version: "1.0.118", Path: "hook"})
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, vaultId := addSafetyDisclosurePair(ctx, t, world, name)
		laptop, phone := network.Owner(), network.Clients[1]
		policies := []*computetest.FakePolicyDevice{}
		for _, device := range network.Clients {
			policy, _ := installUserModelRunnerPolicy(t, ctx, world, device.Sidecar(), world.apiClient(), nil, world.clock)
			policies = append(policies, policy)
		}
		policy := world.fakePolicy.NewPolicy(2)
		policy.Disclosures = disclosures
		signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		publishSafetyRoutePolicy(ctx, t, world, signed, policies...)

		me, err := userBotAgentsClient(t, phone).RegisterMe(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, network, me.AgentsRepoId, me.InboxRepoId)
		for _, binary := range []string{"claude", "copilot"} {
			registration, err := userBotAgentsClient(t, laptop).Register(ctx, &sidecar.AgentRegisterArgs{Name: binary, Harness: binary, Model: "recorded"})
			if err != nil {
				t.Fatal(err)
			}
			awaitWorldRepoKeys(t, ctx, world.World, network, registration.InboxRepoId)
		}
		methods := append(sidecar.DaemonComputeDisclosureMethods(nil), userFlRunMethods()...)
		app := net6SdkApp(t, ctx, phone.Sidecar(), append(methods, sidecar.HarnessDaemonMethods()...))
		// Sam reads each notice before accepting it
		shown, err := app.Disclosures()
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"harness:claude", "harness:copilot"} {
			if !strings.Contains(shown, strconv.Quote(id)) {
				t.Fatalf("the phone shows no notice for %s", id)
			}
			if err := app.AckDisclosure(id); err != nil {
				t.Fatalf("accept %s: %v", id, err)
			}
		}
		// the laptop asks for the same acceptance before a session may take a run
		awaitPassiveVaultT3(t, ctx, "Sam's acceptance on the laptop", func(ctx context.Context) (bool, error) {
			list, err := laptop.Sidecar().ComputeDisclosures(ctx, "en")
			if err != nil {
				return false, err
			}
			covered := 0
			for _, view := range list.Disclosures {
				if view.Covered && (view.Id == "harness:claude" || view.Id == "harness:copilot") {
					covered++
				}
			}
			return covered == 2, nil
		})
		// a session is claimed under the laptop's own right to write its record
		userProgramWriter(ctx, t, laptop)
		host, err := laptop.Sidecar().NewAttachedHarnessHost()
		if err != nil {
			t.Fatal(err)
		}
		if err := host.BindQueue(sidecar.NewHarnessSessionQueue(nil)); err != nil {
			t.Fatal(err)
		}
		run(ctx, t, &userPar12Desk{world: world.World, host: host, device: laptop, laptop: laptop.Sidecar(), phone: &userPar12Runs{runs: app.HarnessRuns()}, app: app, vaultId: vaultId,
			cli: newUserModelPolicyCli(t, ctx, executable, laptop.Sidecar(), userFlRunMethods()...)})
		// an open session's offer is a file with no versions, which only format 2 takes
	}, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
}

// PAR-12's busy sessions as far as a run can wait for one: a run its sender
// queues waits its turn, one for a harness that starts no second session queues
// whatever is picked, the default of Settings › Agents is what an unpicked run
// goes by, and a queued run is withdrawn before it starts. The busy turn is
// never handed a run, and the idle session takes each once, in order.
func TestE2eUserPar12BusySession(t *testing.T) {
	withUserPar12Desk(t, "sam-par-12-busy", func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		qualification := userParQualificationFor(t, "PAR-12", []string{"default"}, userPar12BeforeQueue, userPar12BeforeIdle)
		claude, closeClaude := desk.open(ctx, t, 73, &userPar12Harness{binary: "claude", client: "claude-code", version: "2.1.334", project: "notes"})
		defer closeClaude()
		copilot, closeCopilot := desk.open(ctx, t, 74, userPar12Copilot)
		defer closeCopilot()

		qualification.at(t, desk.world, userPar12BeforeQueue)

		// queued by choice, with one tap to start it instead
		const tidy = "Tidy the notes' index."
		chosen := desk.phone.start(ctx, t, map[string]any{"model": claude.model, "task": tidy, "when_busy": "queue"})
		if card := desk.phone.awaitQueued(ctx, t, claude, chosen, 1, userPar12Waits); card.SwitchTo != string(sidecar.HarnessWhenBusyNew) || card.Project != "notes" {
			t.Fatalf("the queued run's card offers no start in a new session: %+v", card)
		}

		// read-only work for the harness that starts no second session, whatever is picked
		const review = "Review the atlas for dead links."
		auto := desk.phone.start(ctx, t, map[string]any{"model": copilot.model, "task": review, "read_only": true})
		if card := desk.phone.awaitQueued(ctx, t, copilot, auto, 1, userPar12NoStart); card.SwitchTo != "" {
			t.Fatalf("the card offers a switch that could only lose its place: %+v", card)
		}
		const count = "Count the atlas's pages."
		terminal := startUserPar12Command(ctx, t, desk.cli, "--model="+copilot.model, "--when-busy=new", "--read-only", count)
		picked := terminal.run(ctx, t)
		copilot.look(ctx, t)
		if shown := terminal.await(ctx, t, userPar12NoStart); !strings.Contains(shown, "place 2") {
			t.Fatalf("ur run shows no place in the queue:\n%s", shown)
		}
		const outline = "Outline the atlas."
		queued := desk.phone.start(ctx, t, map[string]any{"model": copilot.model, "task": outline, "read_only": true, "when_busy": "queue"})
		desk.phone.awaitQueued(ctx, t, copilot, queued, 3, userPar12Waits)

		// Sam takes the first one back before it starts
		if err := desk.phone.runs.Stop(auto); err != nil {
			t.Fatalf("withdraw a queued run: %v", err)
		}
		if card := desk.phone.await(ctx, t, copilot, auto, "the withdrawn run", userPar12Over); card.Stopped != "withdrawn" || card.Result != "" {
			t.Fatalf("the withdrawn run's card reads %+v", card)
		}

		// the default changes from Auto in Settings › Agents, and the next run goes by it
		preferences := desk.app.HarnessPreferences()
		settings := userBot4Decode[sidecar.HarnessInstructions](t, preferences.Instructions)
		if settings.VaultId != desk.vaultId {
			t.Fatalf("Settings › Agents edits vault %s, want %s", settings.VaultId, desk.vaultId)
		}
		before := settings.Parallel
		if before == nil {
			before = &sidecar.HarnessParallelDefaults{Hedge: sidecar.HarnessHedgeAuto, WhenBusy: sidecar.HarnessWhenBusyAuto}
		}
		if before.WhenBusy != sidecar.HarnessWhenBusyAuto {
			t.Fatalf("the default was %q before Sam changed it", before.WhenBusy)
		}
		after := *before
		after.WhenBusy = sidecar.HarnessWhenBusyQueue
		if err := preferences.SetParallelDefaults(settings.VaultId.String(), string(userProgramJson(t, before)), string(userProgramJson(t, &after)), true); err != nil {
			t.Fatalf("change the default for busy sessions: %v", err)
		}
		const sort = "Sort the atlas's index."
		unpicked := desk.phone.start(ctx, t, map[string]any{"model": copilot.model, "task": sort, "read_only": true})
		desk.phone.awaitQueued(ctx, t, copilot, unpicked, 3, userPar12Waits)

		// nothing reached either turn while it went on; idle, each session takes its runs once, in order
		if runs := append(claude.started(), copilot.started()...); len(runs) != 0 {
			t.Fatalf("a busy session started %v", runs)
		}
		qualification.at(t, desk.world, userPar12BeforeIdle)
		claude.work(ctx, t, chosen, tidy, "The index is tidy.")
		copilot.work(ctx, t, picked, count, "Forty pages.")
		copilot.work(ctx, t, queued, outline, "Three parts.")
		copilot.work(ctx, t, unpicked, sort, "Sorted.")
		terminal.await(ctx, t, "Forty pages.")
		terminal.wait(ctx, t)
		copilot.look(ctx, t)
		for run, answer := range map[string]string{queued: "Three parts.", unpicked: "Sorted."} {
			if card := desk.phone.await(ctx, t, copilot, run, "the run's answer", userPar12Over); card.Result != answer {
				t.Fatalf("the finished run's card reads %+v, want %q", card, answer)
			}
		}
		if runs := copilot.started(); len(runs) != 3 {
			t.Fatalf("the session's record names the runs %v", runs)
		}
		qualification.report(t)
	})
}
