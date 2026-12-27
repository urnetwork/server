//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The DUE cases share Dana's laptop and phone, her clock at 3:00 pm and a
// local model whose every answer waits until the test has read its request.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The local models of a DUE stack. The release manifest signs each one's
// strength, its refusal of later work and its estimate correction.
const (
	dueWorker    = "local-due-worker-off"
	dueMeasured  = "local-due-measured-off"
	dueWeak      = "local-due-weak-off"
	dueWeakStern = "local-due-weak-stern-off"
	dueMentor    = "local-due-mentor-off"
	dueHelper    = "local-due-helper-off"
)

// Bounds of the fixture, each wide enough for a loaded test host.
type dueSettings struct {
	// The time the world takes to open, at most, before Dana's afternoon starts.
	Lead            time.Duration
	StepTimeout     time.Duration
	TerminalTimeout time.Duration
	// How long a device's claim on a run lasts. A device that is awake renews it every half minute, which a jump of
	// the runs' clock leaves no time for, so it outlasts every jump a case makes.
	SessionClaim time.Duration
	// How soon a phone dials its laptop again after a moving configuration cost it the link, a minute unless set.
	ProbeInterval time.Duration
	Instance      string
}

// Ten minutes for each deadline's lead, and room for a slow machine.
func defaultDueSettings() *dueSettings {
	return &dueSettings{Lead: 10 * time.Minute, StepTimeout: 8 * time.Minute, TerminalTimeout: 45 * time.Second,
		SessionClaim: 24 * time.Hour, ProbeInterval: 200 * time.Millisecond, Instance: "due"}
}

// Real time moved forward by the test. A wait for a time fires when the moved
// clock reaches it. A wait for a duration still runs in real time, so moving
// the calendar never expires a request that is under way.
type dueClock struct {
	sidecar.RealClock

	// when the clock was made, which every reading counts from
	base time.Time

	stateLock sync.Mutex
	offset    time.Duration
	waits     map[*dueWait]bool
}

// One wait on the case's clock, and the real timer that stands for it.
type dueWait struct {
	at    time.Time
	call  func()
	timer *time.Timer
}

func newDueClock() *dueClock {
	return &dueClock{base: time.Now(), waits: map[*dueWait]bool{}}
}

// The moved time.
func (self *dueClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.nowWithLock()
}

// Counts from base by the monotonic clock alone. The Harness measures a run in process, by monotonic readings, and a
// test moves this clock by the times it reads from the app, which hold the wall time alone. A host that sets its wall
// clock in between would move the two apart.
func (self *dueClock) nowWithLock() time.Time {
	return self.base.Add(time.Since(self.base) + self.offset)
}

// The moved reading of a real time.
func (self *dueClock) moved(at time.Time) time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return at.Add(self.offset)
}

// See sidecar.ClockAt.
func (self *dueClock) AfterAt(at time.Time) <-chan time.Time {
	fired := make(chan time.Time, 1)
	self.AfterFuncAt(at, func() { fired <- at })
	return fired
}

// See sidecar.ClockAt.
func (self *dueClock) AfterFuncAt(at time.Time, call func()) func() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	wait := &dueWait{at: at, call: call}
	self.waits[wait] = true
	self.armWithLock(wait)
	return func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.waits[wait] {
			return false
		}
		delete(self.waits, wait)
		wait.timer.Stop()
		return true
	}
}

// Sets the wait's timer for the time left on the moved clock.
func (self *dueClock) armWithLock(wait *dueWait) {
	left := max(0, wait.at.Sub(self.nowWithLock()))
	wait.timer = time.AfterFunc(left, func() {
		self.stateLock.Lock()
		due := self.waits[wait] && !self.nowWithLock().Before(wait.at)
		if due {
			delete(self.waits, wait)
		}
		self.stateLock.Unlock()
		if due {
			wait.call()
		}
	})
}

// Moves the clock forward to at and sets every open wait again. The clock
// never moves back.
func (self *dueClock) advanceTo(t testing.TB, at time.Time) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	move := at.Sub(self.nowWithLock())
	if move < 0 {
		t.Fatalf("the test's clock already passed %s by %s", at.Format(time.TimeOnly), -move)
	}
	self.offset += move
	for wait := range self.waits {
		wait.timer.Stop()
		self.armWithLock(wait)
	}
}

// The time between two readings is the same by the wall clock as by the monotonic one, before and after a move.
func TestDueClockKeepsWallAndMonotonicTogether(t *testing.T) {
	clock := newDueClock()
	first := clock.Now()
	for _, move := range []time.Duration{0, 4 * time.Minute, 3 * time.Hour} {
		clock.advanceTo(t, clock.Now().Round(0).Add(move+time.Second))
		next := clock.Now()
		if within, shown := next.Sub(first), next.Round(0).Sub(first.Round(0)); within != shown || within < move {
			t.Fatalf("after %s the run counts %s and the app shows %s", move, within, shown)
		}
	}
}

// A fixed zone that puts 3:00 pm a little after now, and that time. Dana's
// afternoon then starts after a short move of the clock, which ages none of the
// world's tokens. Whole minutes only, since a wire time has no seconds in its offset.
func dueAfternoon(now time.Time, lead time.Duration) (*time.Location, time.Time) {
	const day = 24 * 60
	start := now.Add(lead).UTC().Truncate(time.Minute)
	offset := (15*60 - start.Hour()*60 - start.Minute() + day) % day
	if offset > 14*60 {
		offset -= day
	}
	zone := time.FixedZone("DUE", offset*60)
	return zone, start.In(zone)
}

// The next full hour, in the zone where Dana's day then shows this hour. A
// schedule names its zone, so this one has a name every device knows.
func dueHour(t testing.TB, now time.Time, lead time.Duration, hour int) (*time.Location, time.Time) {
	t.Helper()
	start := now.Add(lead).UTC().Truncate(time.Hour).Add(time.Hour)
	_, zone := dueZoneAtHour(t, start, hour)
	return zone, start.In(zone)
}

// The name of a whole-hour zone where the wall clock now shows this hour.
func dueZoneAtHour(t testing.TB, now time.Time, hour int) (string, *time.Location) {
	t.Helper()
	// the names of these zones count hours west of Greenwich, from 14 east to 12 west
	west := (now.UTC().Hour()-hour+38)%24 - 14
	if west > 12 {
		west -= 24
	}
	name := "Etc/GMT"
	if west != 0 {
		name += fmt.Sprintf("%+d", west)
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return name, zone
}

// Writes zone as a TZif file, which the terminal's own process reads from TZ.
func writeDueZone(t testing.TB, zone *time.Location) string {
	t.Helper()
	name, offset := time.Now().In(zone).Zone()
	data := []byte("TZif\x00" + strings.Repeat("\x00", 15))
	for _, count := range []uint32{0, 0, 0, 0, 1, uint32(len(name) + 1)} {
		data = binary.BigEndian.AppendUint32(data, count)
	}
	data = binary.BigEndian.AppendUint32(data, uint32(int32(offset)))
	data = append(data, 0, 0)
	data = append(append(data, name...), 0)
	path := filepath.Join(t.TempDir(), "dana-zone")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Dana's laptop and phone on one hosted network, with one clock and one local model.
type dueStack struct {
	settings *dueSettings
	world    *World
	network  *WorldNetwork
	laptop   *sidecart3.T3Device
	// her enclave where the case has one, and the container its agents work in
	build     *sidecart3.T3Device
	container *dueContainer
	phone     *sdk.Sidecar
	// the phone under the app, and how its app opens on the test's clock
	device    *userSdkPhone
	openPhone func(testing.TB, *userSdkPhone) *sdk.Sidecar
	space     *sdk.NetworkSpace
	model     *computetest.ScriptedModel
	// the answers scripted so far, over every model
	scripted int
	clock    *dueClock
	// 3:00 pm in Dana's zone
	start    time.Time
	vaultId  sidecar.Id
	zonePath string
	// each device's writer and reader of the record in Dana's vault, the enclave's where the case has one
	phoneRecord  *sidecar.SidecarRecord
	laptopRecord *sidecar.SidecarRecord
	buildRecord  *sidecar.SidecarRecord
	privacy      *duePrivacy
	// nil where no scheduler asked for the run
	qualification *dueQualification
	// the laptop's approval gate, where a case installed one
	gate *sidecar.ApprovalGate
	// the shared close, nil where the case has none, and what it is handed at the end
	closing *caseClose
	shown   []*dueShown
	settles bool
}

// What a case changes in its stack.
type dueOptions struct {
	// Each device's Harness settings, before the device opens.
	Harness func(settings *sidecar.HarnessSettings)
	// The zone the devices' own processes read. Nil takes Dana's, as on a desktop.
	ProcessZone *time.Location
	// Whether the network's phones may be woken.
	Wake bool
	// Whether Dana has an enclave, build1, with a repository in it.
	Build bool
	// The hour of her day the case starts at, in a whole-hour zone with a name. Zero is 3:00 pm in a zone of its own.
	Hour int
	// The models her devices serve themselves. Nil is the manifest every case shares.
	Models []*sidecar.InferManifestModel
	// Turns her network's mail on before her laptop's agents start.
	Mail func(testing.TB, context.Context, *dueStack)
	// The rest of each device's settings, before the device opens.
	Configure func(*sidecar.SidecarSettings)
	// How long the case waits for one step. Zero is the fixture's own time.
	StepWait time.Duration
	// Makes the network Dana's laptop owns, its devices adjusted, and gives the credential her phone signs in with. Nil is
	// a personal network of hers.
	Network func(ctx context.Context, t testing.TB, world *World, adjust func(*sidecar.SidecarSettings)) (*WorldNetwork, string)
	// The shared close the case ends with (INTEGRATION.md 10.3), made before its world. Nil for a case with none.
	Close *caseClose
	// set by closeDueCase, which reads the run's settings before the close
	qualification *dueQualification
	closesOnStack bool
}

// The manifest's models: a strong worker, a strong one whose estimates run a
// quarter short, a weak one, a weak one the bench holds to pass 1 and a mentor.
func dueModels() []*sidecar.InferManifestModel {
	const measuredOn = "2026-12-14"
	named := func(name string, strength sidecar.HarnessStrength, settings *sidecar.HarnessModelSettings) *sidecar.InferManifestModel {
		model := computetest.ScriptedManifestModel(name)
		model.Family = "synthetic-" + name
		model.HarnessStrength = strength
		model.Measured = strength != "" || settings != nil
		model.HarnessSettings = settings
		if model.Measured {
			model.MeasuredOn = measuredOn
		}
		return model
	}
	return []*sidecar.InferManifestModel{
		named("due-worker", "", nil),
		named("due-measured", sidecar.HarnessStrengthStrong, &sidecar.HarnessModelSettings{MeasuredOn: measuredOn, DeadlineEstimatePercent: 125}),
		named("due-weak", sidecar.HarnessStrengthWeak, nil),
		named("due-weak-stern", sidecar.HarnessStrengthWeak, &sidecar.HarnessModelSettings{MeasuredOn: measuredOn, RefuseLater: sidecar.HarnessSwitchOn}),
		named("due-mentor", "", nil),
		named("due-helper", "", nil),
	}
}

// Enrolls both devices on Dana's clock and gives each the same scripted model.
func withDueStack(t *testing.T, caseId string, run func(testing.TB, context.Context, *dueStack)) {
	t.Helper()
	withDueOptions(t, closeDueCase(t, caseId, &dueOptions{}), run)
}

// The same with a case's own options. The run ends with the checks every case makes.
func withDueOptions(t *testing.T, options *dueOptions, run func(testing.TB, context.Context, *dueStack)) {
	t.Helper()
	requireUserSdkFixture(t)
	settings := defaultDueSettings()
	settings.TerminalTimeout = cmp.Or(options.StepWait, settings.TerminalTimeout)
	qualification := options.qualification
	if !options.closesOnStack {
		qualification = readDueQualification(t)
		t.Cleanup(func() { qualification.report(t) })
	}
	zone, start := dueAfternoon(time.Now(), settings.Lead)
	if options.Hour != 0 {
		zone, start = dueHour(t, time.Now(), settings.Lead, options.Hour)
	}
	models := options.Models
	if models == nil {
		models = dueModels()
	}
	previous := time.Local
	time.Local = zone
	if options.ProcessZone != nil {
		time.Local = options.ProcessZone
	}
	t.Cleanup(func() { time.Local = previous })
	zonePath := writeDueZone(t, zone)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		clock := newDueClock()
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			if options.Close != nil {
				options.Close.join(settings)
			}
			if options.Wake {
				settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			}
			if options.Mail != nil {
				settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockDns}
			}
		})
		defer world.Close()
		defer space.Close()
		privacy := newDuePrivacy(t, world)
		ctx, cancel := world.StepContext(t.Context(), settings.StepTimeout)
		defer cancel()
		adjust := func(core *sidecar.SidecarSettings) {
			core.Attest.FetchBaseUrls = nil
			if core.Harness == nil {
				core.Harness = sidecar.DefaultHarnessSettings()
			}
			// the runs and their schedules alone move, since the services hold a device's proofs and writes to their own time
			core.Harness.SetClockForTest(clock)
			core.Program.SetScheduleClockForTest(clock)
			core.Harness.SessionClaimDuration, core.Harness.SessionClaimMaxDuration = settings.SessionClaim, settings.SessionClaim
			// a device that can't renew its claim gives the run up at once (QD-2094), so no renewal falls due while a case has
			// the record's store down
			core.Harness.SessionClaimRenewAfter = settings.SessionClaim / 2
			core.Ssh.RemoteHarnessProbeInterval = settings.ProbeInterval
			if options.Harness != nil {
				options.Harness(core.Harness)
			}
			if options.Configure != nil {
				options.Configure(core)
			}
		}
		var network *WorldNetwork
		var root string
		if options.Network != nil {
			network, root = options.Network(ctx, t, world, adjust)
		} else {
			if network, err = world.AddNetwork(ctx, "dana-due", 1, func(_ string, core *sidecar.SidecarSettings) { adjust(core) }); err != nil {
				t.Fatal(err)
			}
			if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
				t.Fatalf("enable Dana's hosted record vault: %v", err)
			}
			root = session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		}
		laptop := network.Owner()
		var build *sidecart3.T3Device
		var container *dueContainer
		if options.Build {
			build, container = addDueBuild(ctx, t, network, adjust)
		}
		openPhone := func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings, adjust)
			if err != nil {
				t.Fatalf("open Dana's phone on the test clock: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		phone := openUserSdkPhoneWithApp(ctx, t, space, root, openPhone, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		core := phone.app.Core()
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow Dana's member vault on the phone: %v", err)
		}
		devices := []*sidecar.Sidecar{core, laptop.Sidecar()}
		if build != nil {
			devices = append(devices, build.Sidecar())
		}
		for _, device := range devices {
			if err := device.SetInferLocalEngine(model); err != nil {
				t.Fatal(err)
			}
		}
		var buildRecord *sidecar.SidecarRecord
		if build != nil {
			// its Harness claims each run in Dana's vault too
			buildRecord = prepareUserBotFileRecord(ctx, t, build.Sidecar())
		}
		run(t, ctx, &dueStack{settings: settings, world: world, network: network, laptop: laptop, build: build, container: container, phone: phone.app, device: phone, openPhone: openPhone,
			space: space, model: model,
			clock: clock, start: start, vaultId: vaultId, zonePath: zonePath,
			phoneRecord: prepareUserBotFileRecord(ctx, t, core), laptopRecord: prepareUserBotFileRecord(ctx, t, laptop.Sidecar()), buildRecord: buildRecord,
			privacy: privacy, qualification: qualification, closing: options.Close})
		for _, call := range model.Calls() {
			if call.Turn < 0 {
				t.Errorf("a call to %s had no scripted answer:\n%s", call.Name, dueTail(call.Request))
			}
		}
		if left := model.Remaining(); left != 0 {
			t.Errorf("the run left %d of its scripted answers unused", left)
		}
		privacy.check(t, world)
		if options.Close != nil {
			options.Close.finish(ctx, t)
		}
		if qualification != nil {
			qualification.completed = true
		}
	})
}

// The time this many minutes after Dana's request at 3:00 pm.
func (self *dueStack) at(minutes float64) time.Time {
	return self.start.Add(time.Duration(minutes * float64(time.Minute)))
}

// A step of a scripted work_plan.
type dueStep struct {
	Id       string   `json:"id"`
	Title    string   `json:"title"`
	State    string   `json:"state"`
	Pass     any      `json:"pass,omitempty"`
	Estimate int      `json:"estimate,omitempty"`
	After    []string `json:"after,omitempty"`
	Makes    []string `json:"makes,omitempty"`
}

// A ranked later item of a scripted work_plan.
type dueLater struct {
	Text string `json:"text"`
	Why  string `json:"why"`
	Kind string `json:"kind"`
}

// The arguments of a scripted work_plan.
type duePlan struct {
	Goal      string     `json:"goal"`
	Ask       string     `json:"ask,omitempty"`
	Done      string     `json:"done,omitempty"`
	FirstPass []string   `json:"first_pass,omitempty"`
	Deadline  string     `json:"deadline,omitempty"`
	Estimate  int        `json:"estimate,omitempty"`
	Later     []dueLater `json:"later,omitempty"`
	Steps     []dueStep  `json:"steps,omitempty"`
}

// The same plan with some steps in another state.
func (self duePlan) with(states map[string]string) duePlan {
	self.Steps = slices.Clone(self.Steps)
	for i, step := range self.Steps {
		if state := states[step.Id]; state != "" {
			self.Steps[i].State = state
		}
	}
	return self
}

// A scripted call of tool id with its arguments as JSON.
func dueCall(t testing.TB, id, tool string, args any) *computetest.ScriptedToolCall {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedToolCall{Id: id, Name: tool, Arguments: string(data)}
}

// A scripted whole-file write.
func dueWrite(t testing.TB, id, path, content string) *computetest.ScriptedToolCall {
	t.Helper()
	return dueCall(t, id, "write", map[string]string{"path": path, "content": content})
}

// One model answer, held before its first word.
type dueTurn struct {
	// its place in the scripted model's own script
	index int
	stall *computetest.ScriptedStall
	// the answer itself, whose calls a test may fill in once it has read the request
	scripted *computetest.ScriptedTurn
}

// Whether a call took this answer.
func (self *dueTurn) taken() bool {
	select {
	case <-self.stall.Reached():
		return true
	default:
		return false
	}
}

// A model's part in a test: each answer is scripted, and none is given before
// the test has read the request it answers.
type dueScript struct {
	stack *dueStack
	model string
}

// The calls model takes from here on.
func (self *dueStack) script(model string) *dueScript {
	return &dueScript{stack: self, model: model}
}

// Adds the next answer: its tool calls, or its last words where it has none.
func (self *dueScript) turn(t testing.TB, text string, calls ...*computetest.ScriptedToolCall) *dueTurn {
	t.Helper()
	return self.held(t, 0, text, calls...)
}

// The same, held once its first words are out. A laptop starts no later work's answer beside a first pass's that has not
// begun, as it can't yet tell what sharing its engine costs that one (§35.13).
func (self *dueScript) begun(t testing.TB, text string, calls ...*computetest.ScriptedToolCall) *dueTurn {
	t.Helper()
	return self.held(t, 1, text, calls...)
}

// Adds an answer held after this many of its pieces.
func (self *dueScript) held(t testing.TB, pieces int, text string, calls ...*computetest.ScriptedToolCall) *dueTurn {
	t.Helper()
	turn := &dueTurn{index: self.stack.scripted, stall: computetest.NewScriptedStall(pieces)}
	scripted := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model}, ToolCalls: calls, Stall: turn.stall,
		Usage: &sidecar.InferUsage{InputTokens: 90, OutputTokens: 12}}
	if text != "" {
		scripted.Text = []string{text}
	}
	self.add(t, scripted)
	return turn
}

// Adds an answer that never comes: the call ends with failure instead.
func (self *dueScript) fail(t testing.TB, failure *sidecar.InferError) *dueTurn {
	t.Helper()
	turn := &dueTurn{index: self.stack.scripted, stall: computetest.NewScriptedStall(0)}
	self.add(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: self.model}, Stall: turn.stall, Fail: failure})
	return turn
}

// Puts a turn at the end of the script.
func (self *dueScript) add(t testing.TB, turn *computetest.ScriptedTurn) {
	t.Helper()
	if err := self.stack.model.Script(turn); err != nil {
		t.Fatal(err)
	}
	self.stack.scripted++
}

// Waits until the model holds this turn's request and returns that request.
func (self *dueScript) request(ctx context.Context, t testing.TB, turn *dueTurn) *sidecar.InferRequest {
	t.Helper()
	select {
	case <-turn.stall.Reached():
	case <-ctx.Done():
		t.Fatalf("%s never asked for scripted answer %d (%d calls made, %d answers left): %v\n%s", self.model, turn.index+1,
			len(self.stack.model.Calls()), self.stack.model.Remaining(), ctx.Err(), self.last())
	}
	return self.sent(t, turn)
}

// The request a taken answer answers, as the model received it.
func (self *dueScript) sent(t testing.TB, turn *dueTurn) *sidecar.InferRequest {
	t.Helper()
	for _, call := range self.stack.model.Calls() {
		if call.Turn == turn.index {
			return call.Request
		}
	}
	t.Fatalf("no call took scripted answer %d", turn.index+1)
	return nil
}

// The end of the newest request, for a failure's message. All text is the test's own.
func (self *dueScript) last() string {
	calls := self.stack.model.Calls()
	if len(calls) == 0 || calls[len(calls)-1].Request == nil {
		return ""
	}
	return dueTail(calls[len(calls)-1].Request)
}

// The last messages of a request.
func dueTail(request *sidecar.InferRequest) string {
	var text strings.Builder
	for _, message := range request.Messages[max(0, len(request.Messages)-3):] {
		fmt.Fprintf(&text, "%s: %s\n", message.Role, message.Text())
	}
	return text.String()
}

// What the tool call of this id answered the model.
func dueAnswer(t testing.TB, request *sidecar.InferRequest, callId string) string {
	t.Helper()
	for _, message := range request.Messages {
		if message.Role == sidecar.InferRoleTool && message.ToolCallId == callId {
			return message.Text()
		}
	}
	t.Fatalf("the request holds no answer to %s:\n%s", callId, dueTail(request))
	return ""
}

// Every message of a request in order.
func dueText(request *sidecar.InferRequest) string {
	var text strings.Builder
	for _, message := range request.Messages {
		text.WriteString(message.Text())
		text.WriteByte('\n')
	}
	return text.String()
}

// The newest meter line a request carries, without its counters of tokens and cost.
func dueMeter(t testing.TB, request *sidecar.InferRequest) string {
	t.Helper()
	const prefix = "[sidecar] turn "
	for _, message := range slices.Backward(request.Messages) {
		for line := range strings.SplitSeq(message.Text(), "\n") {
			if strings.HasPrefix(line, prefix) {
				return line
			}
		}
	}
	t.Fatalf("the request carries no meter line:\n%s", dueTail(request))
	return ""
}

// Fails unless the request's meter line carries want between its separators.
func dueWantMeter(t testing.TB, request *sidecar.InferRequest, want string) {
	t.Helper()
	line := dueMeter(t, request)
	if !slices.Contains(strings.Split(line, " | "), want) {
		t.Fatalf("the meter line reads %q, want %q:\n%s", line, want, dueTail(request))
	}
}
