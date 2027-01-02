//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The TMPL cases' person: a laptop that installs templates, a phone that approves, and where the case has one, the
// agents' enclave that runs their schedules. Its VM and the reader of its repositories are the test's; its enrollment,
// admission, vault, Harness and scheduler are the product's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The version that the release ships each of its templates at, and the one that a case's own later release has.
	tmplVersion     = "1.1"
	tmplNextVersion = "1.2"

	tmplModel = "local-qwen-off"
	tmplRoom  = "build1"
	// How long the admission of the enclave stands, past the weeks a case moves through.
	tmplRoomLife = 60 * 24 * time.Hour
)

// The person's devices and the host their repositories are on.
type tmplWorld struct {
	*World
	// whose devices these are
	person    string
	network   *WorldNetwork
	directory string
	vault     sidecar.Id
	model     *computetest.ScriptedModel
	calendar  *userReviewCalendar
	host      *templateHost
	laptop    *userReviewTerminal
	phone     *userReviewTerminal
	phoneId   sidecar.Id
	writer    *sidecar.SidecarRecord
	answers   *sidecar.SidecarRecord
	gate      *sidecar.ApprovalGate
	room      *tmplEnclave
	// the installs that finish has taken, by schedule entry
	finished map[sidecar.Id]bool
	// the case's shared close, or nil for a world that has none
	closing *caseClose
	// Approves the program's schedule on the person's phone, whose card must hold every one of words.
	approve func(ctx context.Context, t testing.TB, approvalId sidecar.Id, words ...string)
}

// One agents' enclave of the person's.
type tmplEnclave struct {
	device    *sidecart3.T3Device
	enclaveId sidecar.Id
	stop      func()

	stateLock sync.Mutex
	notices   []sidecar.ProgramScheduleNotice
	noticed   chan struct{}
}

// Keeps what a schedule hosted there came to, or why it was refused, which no view says.
func (self *tmplEnclave) report(notice sidecar.ProgramScheduleNotice) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.notices = append(self.notices, notice)
	select {
	case self.noticed <- struct{}{}:
	default:
	}
}

// Its reports so far as words, and whether it gave up schedule. One that only waits for a read is not given up.
func (self *tmplEnclave) reported(schedule sidecar.Id) (string, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	words, refused := []string{}, false
	for _, notice := range self.notices {
		words = append(words, fmt.Sprintf("%s: %s due %s, next %s, %v", notice.ScheduleId, notice.Result.Outcome, notice.Result.Due.UTC(), notice.Result.Next.UTC(), notice.Err))
		refused = refused || notice.ScheduleId == schedule && errors.Is(notice.Err, sidecar.ErrProgramScheduleRefused)
	}
	return strings.Join(words, "\n"), refused
}

// What its daemon reads of the schedules it hosts, and where each goroutine that follows them stands.
func (self *tmplEnclave) describe(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	stacks := make([]byte, 64*1024*1024)
	stacks = stacks[:runtime.Stack(stacks, true)]
	words := []string{self.device.Sidecar().DescribeEnclaveProgramsForTest(ctx)}
	for stack := range strings.SplitSeq(string(stacks), "\n\n") {
		if strings.Contains(stack, "programScheduleComponent") || strings.Contains(stack, "ProgramScheduler") {
			words = append(words, stack)
		}
	}
	return strings.Join(words, "\n\n")
}

// Runs body over a person's laptop and phone, their schedules on one calendar the case moves, on a network of store's
// plan. closing is the case's close, which this world joins.
func withTmplWorld(t *testing.T, closing *caseClose, person string, store sidecart3.T3WorldStore, repositories map[string]*templateRepository, body func(context.Context, testing.TB, *tmplWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	directory := userReviewRuntimeDirectory(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		engine := tmplModels(t, "")
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.NetworkStore = store
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		self := &tmplWorld{World: world, person: person, closing: closing, directory: directory, model: engine, calendar: &userReviewCalendar{long: sidecartest.NewFakeClock(time.Now())},
			host: newTemplateHost(t, tmplModel, repositories)}
		add := world.AddNetwork
		if store == sidecart3.T3WorldStoreLocal {
			add = world.AddNetworkBeforeMove
		}
		network, err := add(ctx, strings.ToLower(person)+"-templates", 2, self.configure)
		if err != nil {
			t.Fatal(err)
		}
		self.network = network
		if self.vault, err = createWorldMemberVault(ctx, network); err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, self.vault)
		laptop, phone := network.Owner(), network.Clients[1]
		self.phoneId = phone.Sidecar().Identity().SidecarId
		if _, err := phone.Follower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		self.writer, self.answers = userProgramWriter(ctx, t, laptop), userProgramWriter(ctx, t, phone)
		if self.gate, err = world.InstallApprovalGate(ctx, laptop); err != nil {
			t.Fatal(err)
		}
		userProgramHarness(t, laptop.Sidecar(), engine)
		installTemplateHost(t, ctx, laptop.Sidecar(), self.host)
		self.laptop = newUserReviewTerminal(t, ctx, directory, "laptop", laptop.Sidecar())
		self.phone = newUserReviewTerminal(t, ctx, directory, "phone", phone.Sidecar())
		for _, method := range sidecar.DaemonApprovalsAppMethods() {
			if err := self.phone.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		self.approve = self.approveOnPhone
		body(ctx, t, self)
	})
}

// Each device's settings. The schedules and their runs alone move on the calendar: a world gives every device its
// services' own time after this, which its signed writes and proofs are held to.
func (self *tmplWorld) configure(_ string, settings *sidecar.SidecarSettings) {
	settings.Attest.FetchBaseUrls = nil
	nameEnclaveProvider(settings)
	if self.calendar != nil {
		settings.Harness.SetClockForTest(self.calendar)
		settings.Program.SetScheduleClockForTest(self.calendar)
		// a run renews its claim every half minute, which a week's jump leaves no time for
		settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = tmplRoomLife, tmplRoomLife
	}
}

// Enrolls the person's agents' enclave, admitted by the laptop as a launch does once its evidence passed, and runs its
// Harness and its schedules there.
func (self *tmplWorld) addRoom(ctx context.Context, t testing.TB) {
	t.Helper()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	devices, err := self.network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "dana-room", Count: 1, Settings: func(name string, settings *sidecar.SidecarSettings) {
		self.configure(name, settings)
		if err := settings.Harness.SetContainerForTest(&userReviewContainer{directory: folder}); err != nil {
			t.Errorf("give %s its container: %v", name, err)
		}
	}})
	if err != nil {
		t.Fatalf("enroll the enclave: %v", err)
	}
	laptop := self.network.Owner()
	room := &tmplEnclave{device: devices[0], enclaveId: sidecar.NewEnclaveId(), noticed: make(chan struct{}, 1)}
	t.Cleanup(func() {
		if t.Failed() {
			words, _ := room.reported(sidecar.Id{})
			t.Logf("%s's schedules reported:\n%s", tmplRoom, words)
		}
	})
	identity := room.device.Sidecar().Identity()
	pin, err := self.network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), MemberId: self.network.MemberId().Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey, IdentityAlg: model.SidecarIdentityAlgDouble,
		TagIds:       [][]byte{sidecar.EnclaveTagAtom().Bytes(), sidecar.EnclaveIdTagAtom(room.enclaveId).Bytes()},
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE),
		NotAfter:     time.Now().Add(tmplRoomLife).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("admit the enclave: %v", err)
	}
	if err := self.network.Follow(ctx, devices); err != nil {
		t.Fatalf("follow the network in the enclave: %v", err)
	}
	for _, device := range append(devices, self.network.Clients...) {
		if _, err := device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := worldKeysAwaitGeneration(ctx, room.device, self.vault, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("give the enclave its sponsor's vault: %v", err)
	}
	self.room = room
	self.host.runsIn(identity.SidecarId, tmplRoom)
	self.startRoom(ctx, t)
}

// Starts what the enclave's daemon runs: its record, the agents' Harness and the schedules it hosts.
func (self *tmplWorld) startRoom(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.room.device.Sidecar()
	// its daemon runs the record, which carries what a schedule came to back to the vault
	if _, err := core.AddComponent(sidecar.NewRecordComponent(userProgramWriter(ctx, t, self.room.device))); err != nil {
		t.Fatalf("run %s's record: %v", tmplRoom, err)
	}
	userProgramHarness(t, core, self.model)
	installTemplateHost(t, ctx, core, self.host)
	func() {
		self.host.stateLock.Lock()
		defer self.host.stateLock.Unlock()
		self.host.hostsRuns = true
	}()
	stop, err := core.HostReportedEnclaveProgramsForTest(ctx, self.room.enclaveId, self.room.report)
	if err != nil {
		t.Fatalf("host the enclave's schedules: %v", err)
	}
	self.room.stop = stop
	t.Cleanup(stop)
}

// The person's request for a template, as their app sends it.
func tmplRequest(t testing.TB, request *sidecar.ProgramTemplateRequest) string {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The app's preview of request.
func (self *tmplWorld) preview(t testing.TB, request *sidecar.ProgramTemplateRequest) *sidecar.ProgramTemplatePreview {
	t.Helper()
	raw, err := self.laptop.app.Programs().Preview(tmplRequest(t, request))
	preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	self.shows(tmplLaptop, "the app's preview for "+request.Repository, raw)
	return preview
}

// Files the previewed request from the app, and answers the one approval that waits for it on the phone.
func (self *tmplWorld) file(t testing.TB, request *sidecar.ProgramTemplateRequest, preview *sidecar.ProgramTemplatePreview) (sidecar.ProgramTemplateRequest, sidecar.Id) {
	t.Helper()
	filed := *request
	filed.PreviewSha256 = preview.PreviewSha256
	raw, err := self.laptop.app.Programs().Install(tmplRequest(t, &filed))
	waiting := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	approvalId, err := sidecar.ParseId(waiting.Pending)
	if err != nil {
		t.Fatalf("the install of %s did not wait for the person: %+v", preview.Template, waiting)
	}
	return filed, approvalId
}

// See approve: on the phone this world opened.
func (self *tmplWorld) approveOnPhone(ctx context.Context, t testing.TB, approvalId sidecar.Id, words ...string) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	approvals := self.phone.app.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	for _, word := range words {
		if !strings.Contains(shown.Text, word) {
			t.Fatalf("the phone's card does not name %q:\n%s", word, shown.Text)
		}
	}
	if shown.Action != "program_schedule" || shown.Channel != "device" {
		t.Fatalf("the phone shows a %s over %s", shown.Action, shown.Channel)
	}
	self.shows(tmplPhone, "the card of "+approvalId.String(), shown.Text, words...)
	s12SdkResult(ctx, t, "approve the template's schedule", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, shown, sdk.SidecarDecisionApprove, callback)
	})
	if err := flushCaseRecord(ctx, self.answers); err != nil {
		t.Fatal(err)
	}
	if decision, err := self.writer.Approvals().Decision(ctx, approvalId); err != nil || decision == nil {
		t.Fatalf("the laptop has no decision of the phone's: %v", err)
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Finishes a filed install or update once it was approved, and answers its first run's delivery.
func (self *tmplWorld) finish(ctx context.Context, t testing.TB, filed *sidecar.ProgramTemplateRequest, repository string) (*sidecar.ProgramTemplateResult, *templateDelivery) {
	t.Helper()
	raw, err := self.laptop.app.Programs().Install(tmplRequest(t, filed))
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	// the enclave delivered it once the approval stood, before or after this device asked
	delivered := slices.DeleteFunc(self.host.delivered(repository), func(each *templateDelivery) bool { return self.finished[each.entry] })
	if result.Pending != "" || len(delivered) != 1 || delivered[0].Result != *result {
		t.Fatalf("the approved %s of %s came to %+v with %d deliveries", filed.Template, repository, result, len(delivered))
	}
	if self.finished == nil {
		self.finished = map[sidecar.Id]bool{}
	}
	self.finished[delivered[0].entry] = true
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	return result, delivered[0]
}

// Installs a template on repository through the app, the phone's approval and its first run, whose pull request the
// person merges.
func (self *tmplWorld) install(ctx context.Context, t testing.TB, template, repository string) *sidecar.ProgramTemplateResult {
	t.Helper()
	request := &sidecar.ProgramTemplateRequest{Template: template, Repository: repository}
	preview := self.preview(t, request)
	if !preview.CanInstall || preview.Runner != tmplRoom {
		t.Fatalf("the preview of %s on %s: runner %q, missing pins %v, can install %t", template, repository, preview.Runner, preview.MissingPins, preview.CanInstall)
	}
	filed, approvalId := self.file(t, request, preview)
	self.approve(ctx, t, approvalId, repository, preview.Name)
	result, delivery := self.finish(ctx, t, &filed, repository)
	if result.Parked || !result.Draft || delivery.Title != "Install "+preview.Name+" "+preview.Version {
		t.Fatalf("the install of %s delivered %q: %+v", template, delivery.Title, result)
	}
	self.delivers(repository, "Install "+preview.Name+" "+preview.Version)
	self.host.merge(delivery)
	return result
}

// The program's own version as the laptop's vault holds it.
func (self *tmplWorld) version(ctx context.Context, t testing.TB, program sidecar.Id) *sidecar.ProgramVersion {
	t.Helper()
	store, err := self.laptop.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.Get(ctx, program)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// Waits out the laptop's push of what was just saved: a program's readers see a version once its stream is pushed.
func (self *tmplWorld) pushed(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatalf("push what the laptop saved: %v", err)
	}
}

// The page the app shows of a program, which the close holds to each of parts.
func (self *tmplWorld) page(t testing.TB, program sidecar.Id, parts ...string) *sidecar.ProgramPage {
	t.Helper()
	page, raw := self.readPage(t, program)
	self.shows(tmplLaptop, "the app's page of "+page.Program.Name, raw, parts...)
	return page
}

// The page as the app has it now, with its answer.
func (self *tmplWorld) readPage(t testing.TB, program sidecar.Id) (*sidecar.ProgramPage, string) {
	t.Helper()
	raw, err := self.laptop.app.Programs().Show(program.String())
	return userReviewJson[sidecar.ProgramPage](t, raw, err), raw
}

// Moves every device to the next time schedule's trigger is due, once the enclave waits for exactly that time.
func (self *tmplWorld) expireDue(ctx context.Context, t testing.TB, schedule sidecar.Id, trigger string) time.Time {
	t.Helper()
	parsed, err := sidecar.ParseProgramTrigger(trigger, "UTC", nil)
	if err != nil {
		t.Fatal(err)
	}
	due, ok := parsed.Next(self.calendar.Now())
	if !ok {
		t.Fatalf("%q is never due", trigger)
	}
	armed, cancel := self.StepContext(ctx, 2*time.Minute)
	defer cancel()
	for {
		pending, added := self.calendar.long.WatchTimers()
		if slices.ContainsFunc(pending, due.Equal) {
			break
		}
		if words, refused := self.room.reported(schedule); refused {
			t.Fatalf("%s gave up the schedule before %s:\n%s", tmplRoom, due.UTC(), words)
		}
		select {
		case <-added:
		case <-self.room.noticed:
		case <-armed.Done():
			t.Fatalf("%s waits for %v, not for %s: %v\n%s", tmplRoom, pending, due.UTC(), armed.Err(), self.room.describe(ctx))
		}
	}
	self.calendar.expire(ctx, t, due)
	return due
}

// Waits until count scheduled runs of repository are kept.
func (self *tmplWorld) awaitRuns(ctx context.Context, t testing.TB, repository string, count int) {
	t.Helper()
	ctx, cancel := self.StepContext(ctx, 2*time.Minute)
	defer cancel()
	for {
		self.host.stateLock.Lock()
		changed := self.host.changed
		self.host.stateLock.Unlock()
		runs, _ := self.host.ran(repository, "")
		if count <= len(runs) {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("%s has %d scheduled runs, want %d: %v\n%s", repository, len(runs), count, ctx.Err(), self.room.describe(ctx))
		}
	}
}

// The approvals the phone still shows, by id.
func (self *tmplWorld) waiting(ctx context.Context, t testing.TB) []string {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	items := self.phone.app.GetApprovals().GetPending()
	if items == nil {
		t.Fatal("the phone could not read what waits")
	}
	ids := []string{}
	for index := range items.Len() {
		ids = append(ids, items.Get(index).ApprovalId.String())
	}
	slices.Sort(ids)
	return ids
}

// The schedule of a program as the app's page shows it, once ready takes it.
func (self *tmplWorld) awaitSchedule(ctx context.Context, t testing.TB, program sidecar.Id, what string, ready func(*sidecar.ProgramListSchedule) bool) *sidecar.ProgramListSchedule {
	t.Helper()
	var shown *sidecar.ProgramListSchedule
	defer func() {
		if t.Failed() {
			t.Logf("the laptop shows the schedule as %+v", shown)
		}
	}()
	awaitPassiveVaultT3(t, ctx, what, func(context.Context) (bool, error) {
		page, _ := self.readPage(t, program)
		shown = page.Schedule
		return shown != nil && ready(shown), nil
	})
	return shown
}

// The enclave's machine is off until the calendar reaches at, and comes back after away ran.
func (self *tmplWorld) roomOffUntil(ctx context.Context, t testing.TB, at time.Time, away func()) {
	t.Helper()
	self.room.stop()
	self.calendar.advanceTo(at)
	self.calendar.long.AdvanceTo(at)
	away()
	if err := self.room.device.Restart(ctx); err != nil {
		t.Fatalf("start the enclave again: %v", err)
	}
	// a restarted device makes its evs client at the first call, and its record binds to that one
	if _, err := self.room.device.EvsClient(); err != nil {
		t.Fatalf("reach evs from the enclave again: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.room.device, self.vault, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("read the sponsor's vault again: %v", err)
	}
	self.startRoom(ctx, t)
}

// Nothing of a template ran on the laptop: its Harness has no agent and no run, and the enclave's own daemon asked the
// repository's host for the checkout of each of runCount scheduled runs.
func (self *tmplWorld) nothingLocal(ctx context.Context, t testing.TB, runCount int) {
	t.Helper()
	harness, err := self.laptop.core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := self.laptop.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	files, err := runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if agents := harness.Agents(); len(agents) != 0 || len(files) != 0 {
		t.Fatalf("the laptop has %d agents and %d runs of its own", len(agents), len(files))
	}
	devices := self.host.runDevices()
	if len(devices) != runCount {
		t.Fatalf("%d checkouts were opened for a run, want %d", len(devices), runCount)
	}
	for _, device := range devices {
		if device != self.room.device.Sidecar().Identity().SidecarId {
			t.Fatalf("%s opened a checkout for a run, not %s", device, tmplRoom)
		}
	}
}

// Waits until the enclave refused a start of schedule, which it tells its daemon.
func (self *tmplWorld) awaitRefused(ctx context.Context, t testing.TB, schedule sidecar.Id) {
	t.Helper()
	ctx, cancel := self.StepContext(ctx, 2*time.Minute)
	defer cancel()
	for {
		words, refused := self.room.reported(schedule)
		if refused {
			return
		}
		select {
		case <-self.room.noticed:
		case <-ctx.Done():
			t.Fatalf("%s refused no start of %s: %v\n%s\n%s", tmplRoom, schedule, ctx.Err(), words, self.room.describe(ctx))
		}
	}
}
