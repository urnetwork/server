//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-12's busy sessions: recorded harnesses open on Sam's laptop with a turn in
// progress, and the runs he sends to their models from his phone and his
// terminal. No harness process and no provider is reached.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"os"
	"slices"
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
	// where a chaos run loses EVS: not while a session is attached, since one
	// that cannot check its claim at the store is withdrawn (QD-2166)
	userPar12BeforeSessions = "before the busy sessions open"

	// what a queued run's card says when its sender chose to queue it, and when
	// nothing its sender picks could have started it beside the busy turn
	userPar12Waits   = "starts when that session next finishes a turn"
	userPar12NoStart = "queued: this harness can't start another session"
)

// One harness's session on the laptop, its own turn in
// progress until the case says it ended.
type userPar12Session struct {
	host  *sidecar.AttachedHarnessHost
	relay *sidecar.AttachedHarnessRelay
	name  string
	model string
	// what each of the session's hooks shows of it
	hook sidecar.AttachedHarnessHook

	stateLock sync.Mutex
	recorded  []sidecar.AttachedTaskOrigin
}

// The harness as its own hook and relay show it: the folder it works in, what it
// may do there and that it is busy.
type userPar12Harness struct {
	binary, client, version string
	project                 string
	// The folder it is open in, one of its own where empty.
	directory string
	readOnly  bool
	// The model its session runs, "recorded" where empty.
	model string
	// Its documented way to start another session, where it has one.
	starter *userPar12Starter
}

// A session whose hook has told ur that it started.
func openUserPar12Session(ctx context.Context, t testing.TB, host *sidecar.AttachedHarnessHost, laptop *sidecar.Sidecar, pid int, harness *userPar12Harness) *userPar12Session {
	t.Helper()
	session := newUserPar12Session(t, host, laptop, pid, harness)
	if err := session.start(ctx, "hook"); err != nil {
		t.Fatalf("open the recorded %s session: %v", harness.binary, err)
	}
	return session
}

// The harness's session before its first hook.
func newUserPar12Session(t testing.TB, host *sidecar.AttachedHarnessHost, laptop *sidecar.Sidecar, pid int, harness *userPar12Harness) *userPar12Session {
	t.Helper()
	networkId := laptop.Identity().NetworkId
	process := sidecar.ProcessIdentity{Pid: pid, StartMillis: 91}
	model := cmp.Or(harness.model, "recorded")
	session := &userPar12Session{host: host, name: "recorded-" + harness.binary, model: "harness/" + harness.binary + "/" + model,
		relay: &sidecar.AttachedHarnessRelay{NetworkId: networkId, Binary: harness.binary, Agent: harness.binary, Client: harness.client,
			Version: harness.version, Process: process, Current: func() bool { return true }}}
	directory := harness.directory
	if directory == "" {
		directory = t.TempDir()
	}
	permission := "ask"
	if harness.readOnly {
		permission = "plan"
	}
	session.hook = sidecar.AttachedHarnessHook{
		NetworkId: networkId, Process: process, Binary: harness.binary, Version: harness.version, Session: session.name,
		Project: harness.project, Directory: directory, Permission: permission, ReadOnly: harness.readOnly,
		Model: model, Effort: "high",
		RecordStart: func(_ context.Context, origin sidecar.AttachedTaskOrigin) error {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			session.recorded = append(session.recorded, origin)
			return nil
		},
	}
	if harness.starter != nil {
		session.hook.Starter = harness.starter
	}
	return session
}

// Its first hook, inside a turn its own person started, says the ways it has to
// take a run.
func (self *userPar12Session) start(ctx context.Context, paths ...string) error {
	start := self.hook
	start.Start, start.Paths = true, paths
	return self.host.Observe(ctx, self.relay, &start)
}

// The session's next hook: its turn's end where idle, else one inside a turn.
func (self *userPar12Session) show(ctx context.Context, t testing.TB, idle bool) {
	t.Helper()
	hook := self.hook
	hook.Idle = idle
	if err := self.host.Observe(ctx, self.relay, &hook); err != nil {
		t.Fatalf("the %s session's hook: %v", self.relay.Binary, err)
	}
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

// The session's turn is over: it takes the next run, which must be this one,
// answers it in a turn of its own and ends that turn.
func (self *userPar12Session) work(ctx context.Context, t testing.TB, run, task, answer string) {
	t.Helper()
	self.take(ctx, t, run, task)
	self.finish(ctx, t, run, answer)
}

// The session's turn is over: it takes the next run, which must be this one, and
// is busy with it.
func (self *userPar12Session) take(ctx context.Context, t testing.TB, run, task string) {
	t.Helper()
	self.show(ctx, t, true)
	delivery, err := self.host.Next(ctx, self.relay, self.name, "hook", true)
	if err != nil || delivery == nil {
		t.Fatalf("the idle %s session took no run: %v", self.relay.Binary, err)
	}
	if delivery.Thread.String() != run || !strings.HasSuffix(delivery.Text, task) || delivery.NewSession {
		t.Fatalf("the idle session took %+v, want %s %q", delivery, run, task)
	}
	self.show(ctx, t, false)
	self.look(ctx, t)
}

// The session answers the run it works on, which ends its turn.
func (self *userPar12Session) finish(ctx context.Context, t testing.TB, run, answer string) {
	t.Helper()
	id, err := sidecar.ParseAgentThreadId(run)
	if err != nil {
		t.Fatal(err)
	}
	self.show(ctx, t, true)
	if err := self.host.Complete(ctx, self.relay, self.name, "hook", id, answer, "completed", ""); err != nil {
		t.Fatalf("answer the run %s: %v", run, err)
	}
}

// The session's turn is over and no run is left for it.
func (self *userPar12Session) rest(ctx context.Context, t testing.TB) {
	t.Helper()
	self.show(ctx, t, true)
	if delivery, err := self.host.Next(ctx, self.relay, self.name, "hook", true); err != nil || delivery != nil {
		t.Fatalf("the idle %s session with nothing queued took %+v: %v", self.relay.Binary, delivery, err)
	}
}

// Sam's view of his runs on one device.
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

// `ur run` in a terminal of its own, following its run.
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

// Keeps what the command printed, and wakes who waits for it.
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

// Sam's two devices with the harnesses' terms accepted: a phone
// that sends runs, and the laptop the sessions are open on.
type userPar12Desk struct {
	world  *World
	host   *sidecar.AttachedHarnessHost
	device *sidecart3.T3Device
	laptop *sidecar.Sidecar
	phone  *userPar12Runs
	// The device the phone's app and terminal run on.
	sender  *sidecart3.T3Device
	app     *sdk.Sidecar
	cli     *userGatewayCli
	vaultId sidecar.Id
	// Each harness's agent and the inbox its runs arrive in, by the harness's binary.
	agentIds, inboxIds map[string]sidecar.Id
}

// The harness PAR-12 sends most of its runs to.
var userPar12Claude = &userPar12Harness{binary: "claude", client: "claude-code", version: "2.1.334", project: "notes"}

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

// Runs a test at a desk with nothing added to its world.
func withUserPar12Desk(t *testing.T, name string, run func(context.Context, testing.TB, *userPar12Desk)) {
	t.Helper()
	withExtendedUserPar12Desk(t, name, &directComputeExtension{}, run)
}

// The same desk in a world with what extension adds.
func withExtendedUserPar12Desk(t *testing.T, name string, extension *directComputeExtension, run func(context.Context, testing.TB, *userPar12Desk)) {
	t.Helper()
	withUserPar12Harnesses(t, name, extension, []*userPar12Harness{userPar12Claude, userPar12Copilot}, run)
}

// The same desk for sessions of these harnesses, each one's terms accepted.
func withUserPar12Harnesses(t *testing.T, name string, extension *directComputeExtension, harnesses []*userPar12Harness, run func(context.Context, testing.TB, *userPar12Desk)) {
	t.Helper()
	requireUserSdkFixture(t)
	disclosures := readSafetySettingsDisclosureFixture(t)
	executable := buildUserGatewayUr(t)
	// no commit of any ledger: a recording proves nothing about the live path
	sidecar.OpenAttachedReleaseForTest(t, userPar12Commit, userPar12Hooks(harnesses)...)
	runExtendedSafetyDisclosureWorld(t, extension, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, vaultId := addSafetyDisclosurePair(ctx, t, world, name)
		run(ctx, t, openUserPar12Desk(ctx, t, world, network, vaultId, disclosures, executable, harnesses))
	}, userPar12Format2)
}

// The commit an opened path names, which no ledger holds.
var userPar12Commit = strings.Repeat("f", 40)

// An open session's offer is a file with no versions, which only format 2 takes.
const userPar12Format2 = "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}"

// The harnesses' hook paths, the ones their recordings implement.
func userPar12Hooks(harnesses []*userPar12Harness) []sidecar.AttachedReleasePathForTest {
	paths := []sidecar.AttachedReleasePathForTest{}
	for _, harness := range harnesses {
		paths = append(paths, sidecar.AttachedReleasePathForTest{Binary: harness.binary, Version: harness.version, Path: "hook"})
	}
	return paths
}

// Sets the desk up on one member's two devices, the laptop first, in a network
// that may have more members: each harness's terms published, read and
// accepted, its agent registered and the laptop's host open.
func openUserPar12Desk(ctx context.Context, t testing.TB, world *directComputeWorld, network *WorldNetwork, vaultId sidecar.Id,
	disclosures []*sidecar.ComputePolicyDisclosure, executable string, harnesses []*userPar12Harness) *userPar12Desk {
	t.Helper()
	terms := []string{}
	for _, harness := range harnesses {
		terms = append(terms, "harness:"+harness.binary)
	}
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
	agentIds, inboxIds := map[string]sidecar.Id{}, map[string]sidecar.Id{}
	for _, harness := range harnesses {
		registration, err := userBotAgentsClient(t, laptop).Register(ctx, &sidecar.AgentRegisterArgs{Name: harness.binary, Harness: harness.binary, Model: "recorded"})
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, network, registration.InboxRepoId)
		agentIds[harness.binary], inboxIds[harness.binary] = registration.Card.AgentId, registration.InboxRepoId
	}
	methods := append(sidecar.DaemonComputeDisclosureMethods(nil), userFlRunMethods()...)
	methods = append(methods, sidecar.HarnessInstructionsDaemonMethods(func(ctx context.Context, call *sidecar.DaemonCall) bool {
		return call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
	})...)
	app := net6SdkApp(t, ctx, phone.Sidecar(), append(methods, sidecar.HarnessDaemonMethods()...))
	// Sam reads each notice before accepting it
	shown, err := app.Disclosures()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range terms {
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
			if view.Covered && slices.Contains(terms, view.Id) {
				covered++
			}
		}
		return covered == len(terms), nil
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
	return &userPar12Desk{world: world.World, host: host, device: laptop, laptop: laptop.Sidecar(), phone: &userPar12Runs{runs: app.HarnessRuns()},
		sender: phone, app: app, vaultId: vaultId, agentIds: agentIds, inboxIds: inboxIds,
		cli: newUserModelPolicyCli(t, ctx, executable, laptop.Sidecar(), userFlRunMethods()...)}
}
