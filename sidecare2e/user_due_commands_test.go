//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-19, DUE-20 and DUE-24 for commands: builds and test shards that the agents
// on Dana's laptop send to her enclaves. Only her own untagged device may run a
// command in an enclave (QD-2110, QD-2115), so her agents are there and not on
// build1, as the cases' older text has it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the image of both enclaves has: a job that needs the workspace beside
// it and runs until the test lets it end, and what brings the workspace there.
const (
	dueCommandJob = "#!/bin/sh\ncd \"$(dirname \"$0\")/../work\" || exit 9\n[ -e tree ] || { echo \"no workspace\" >&2; exit 4; }\n" +
		"echo ran >> \"started-$1\"\nwhile [ ! -e \"go-$1\" ]; do sleep 0.1; done\necho \"job $1 passed\"\n"
	dueCommandSetup = "#!/bin/sh\ncd \"$(dirname \"$0\")/../work\" || exit 9\necho ran >> setups\n: > tree\n"
	dueCommandBring = "bringtree 0123abcd"
	// the shared close's name for a job that ran
	dueCommandEffect = "job run"
)

// One of Dana's enclaves, its scripted machine and the relay to it.
type dueCommandRoom struct {
	name  string
	room  *userImportRoom
	host  *dueHost
	relay *userTeeRelay
	id    sidecar.Id

	stateLock sync.Mutex
	load      float64
	// Closed once a dial was refused, where one shall be.
	refuse chan struct{}
}

// Reach the enclave, or refuse this one dial.
func (self *dueCommandRoom) dial(ctx context.Context, networkId sidecar.Id, deviceId sidecar.Id) (net.Conn, error) {
	self.stateLock.Lock()
	refuse := self.refuse
	self.refuse = nil
	self.stateLock.Unlock()
	if refuse != nil {
		close(refuse)
		return nil, sidecar.ErrRemoteHarnessUnavailable
	}
	return self.relay.dial(ctx, networkId, deviceId)
}

// The load of the machine's own work and other programs, beside which a
// running job fills it.
func (self *dueCommandRoom) setLoad(load float64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.load = load
}

// Whether the job started there.
func (self *dueCommandRoom) started(job string) bool {
	_, err := os.Stat(self.room.path(filepath.Join("work", "started-"+job)))
	return err == nil
}

// Let the job there end.
func (self *dueCommandRoom) finish(t testing.TB, job string) {
	t.Helper()
	if err := os.WriteFile(self.room.path(filepath.Join("work", "go-"+job)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Each start of a job there, a job that started twice named twice.
func (self *dueCommandRoom) starts() ([]string, error) {
	paths, err := filepath.Glob(self.room.path("work/started-*"))
	if err != nil {
		return nil, err
	}
	starts := []string{}
	for _, path := range paths {
		log, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for range strings.Count(string(log), "ran\n") {
			starts = append(starts, dueCommandStart(strings.TrimPrefix(filepath.Base(path), "started-"), self))
		}
	}
	return starts, nil
}

// A job's start as the shared close names it.
func dueCommandStart(job string, place *dueCommandRoom) string {
	return job + " on " + place.name
}

// How often the workspace was brought there.
func (self *dueCommandRoom) setups(t testing.TB) int {
	t.Helper()
	log, err := os.ReadFile(self.room.path("work/setups"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(log), "ran\n")
}

// Dana's laptop with enclaves that take its agents' commands. The first,
// build1, holds the workspace.
type dueCommandWorld struct {
	*userImportRoomWorld
	t            testing.TB
	rooms        []*dueCommandRoom
	localityWait time.Duration
	closing      *caseClose
	// what Dana calls her suite, which no server may read
	suite string
	jobs  []*dueCommandAgent
}

// One agent of the laptop's with one job, and what its Harness told.
type dueCommandAgent struct {
	world *dueCommandWorld
	job   string
	agent sidecar.HarnessAgent

	stateLock sync.Mutex
	waits     []*sidecar.HarnessWaitRecord
	result    *sidecar.SshExecResult
	failure   string
	// What the agent answered so far, and all that the app showed of it.
	said    []string
	events  []*sidecar.HarnessEvent
	changed chan struct{}
}

// Runs a case on count enclaves, each with 16 cores. It ends with the shared
// close: each job ran once, where its answer says.
func runDueCommandWorld(t *testing.T, caseId, name string, count int, run func(ctx context.Context, t testing.TB, world *dueCommandWorld)) {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	var rooms []*dueCommandRoom
	for i := range count {
		room := &dueCommandRoom{name: fmt.Sprintf("build%d", i+1)}
		rooms = append(rooms, room)
		host := defaultDueHostSettings(room.name)
		host.Physical, host.Logical = 16, 16
		room.host, room.load = newDueHost(host), .1
	}
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Commands, settings.Measured, settings.Timeout = name, true, newUserTeeEnclaves(t), 8*time.Minute
	settings.Egress = string(sidecar.EnclaveEgressNone)
	settings.ConfigureWorld = closing.join
	settings.Disclosures = []*sidecar.ComputePolicyDisclosure{{Id: par15RoomDisclosure, Version: 1, GraceDays: 14, SinceMs: time.Now().Add(-time.Hour).UnixMilli(),
		Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en", Summary: "Synthetic text of the enclave's provider.",
			Exposed: []string{"What the enclave's provider could see."}, Private: []string{"What the enclave's provider can't see."}}}}}
	var bootLock sync.Mutex
	booted := 0
	settings.Guest = func(guest *sidecar.SidecarSettings) {
		place := func() int {
			bootLock.Lock()
			defer bootLock.Unlock()
			booted++
			return booted - 1
		}()
		if place < len(rooms) {
			rooms[place].host.install(guest)
		}
	}
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		self := &dueCommandWorld{userImportRoomWorld: world, t: t, rooms: rooms,
			localityWait: sidecar.DefaultHarnessSettings().Hosts.LocalityWait, closing: closing}
		world.public.expectImportWindows(closing)
		self.suite = closing.currentCapture().CanaryText("the suite's name")
		world.readsNotice(t, userImportRoomProviderText)
		desk := world.desk.core
		for index, place := range rooms {
			place.room = world.launchAgents(ctx, t, place.name)
			settings.Measured.measure(ctx, t, world, place.room)
			if index == 0 {
				world.readsNotice(t, par15RoomDisclosure)
			}
			guest := place.room.room.guest.Sidecar()
			(&par15RoomEdge{}).installMode(ctx, t, guest, sidecar.EnclaveEgressNone)
			for name, script := range map[string]string{"job": dueCommandJob, "bringtree": dueCommandSetup} {
				if err := os.WriteFile(place.room.path("bin/"+name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			place.id = guest.Identity().SidecarId
			place.relay = &userTeeRelay{ctx: ctx, binding: place.room.binding, phoneId: desk.Identity().SidecarId, enclave: place.id}
			place.host.following(func(sample *sidecar.HarnessHostSample) {
				func() {
					place.stateLock.Lock()
					defer place.stateLock.Unlock()
					sample.Load = place.load
				}()
				for _, command := range place.room.system.running() {
					if strings.Contains(command, "job ") {
						sample.Load = 1
					}
				}
			})
		}
		// build1 alone holds the workspace
		if err := os.WriteFile(rooms[0].room.path("work/tree"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		par15RegisterSsh(t, ctx, desk)
		desk.UseEnclaveSshDialForTest(t, func(ctx context.Context, networkId sidecar.Id, deviceId sidecar.Id) (net.Conn, error) {
			for _, place := range rooms {
				if place.id == deviceId {
					return place.dial(ctx, networkId, deviceId)
				}
			}
			return nil, sidecar.ErrRemoteHarnessUnavailable
		})
		// nothing to run a job with is installed on her laptop
		t.Setenv("PATH", t.TempDir())
		run(ctx, t, self)
		self.finish(ctx, t)
	})
}

// Ends the case: what the laptop showed of each job, where each one ran, and
// the enclaves, which are all still there.
func (self *dueCommandWorld) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, job := range self.jobs {
		job.stateLock.Lock()
		shown := dueShownLines(job.events)
		job.stateLock.Unlock()
		due26Showed(self.closing, due26Laptop, "job "+job.job, shown, self.suite, "job "+job.job+" passed", "Job "+job.job+" is done.")
	}
	places := []*userImportRoom{}
	for _, place := range self.rooms {
		places = append(places, place.room)
	}
	self.closing.Effects().Read(dueCommandEffect, func(context.Context) ([]string, error) {
		starts := []string{}
		for _, place := range self.rooms {
			here, err := place.starts()
			if err != nil {
				return nil, err
			}
			starts = append(starts, here...)
		}
		return starts, nil
	})
	self.expectRoomEnds(self.closing, places...)
	self.finishClose(ctx, t, self.closing, places...)
}

// In a chaos run, refuse one read of an enclave that a job may run in. The job
// runs on build1, which is free, and what follows needs the refused one again.
func (self *dueCommandWorld) refuseRead(ctx context.Context, qualification *dueCapacityQualification) {
	self.t.Helper()
	if !qualification.chaos {
		return
	}
	other, refused := self.rooms[1], make(chan struct{})
	func() {
		other.stateLock.Lock()
		defer other.stateLock.Unlock()
		other.refuse = refused
	}()
	job := self.send(ctx, "refused", 600)
	select {
	case <-refused:
	case <-ctx.Done():
		self.t.Fatalf("%s was never read: %v\n%s", other.name, ctx.Err(), job.told())
	}
	qualification.faults++
	job.awaitStart(ctx, self.t, self.rooms[0])
	job.awaitResult(ctx, self.t, self.rooms[0])
}

// Has an agent of its own send the job, which may run in any of the enclaves.
func (self *dueCommandWorld) send(ctx context.Context, job string, timeoutSeconds int) *dueCommandAgent {
	self.t.Helper()
	agent, err := self.desk.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "job-" + job, Model: computetest.ScriptedModelDefaultName,
		Tools: []string{sidecar.AgentToolWorkPlan, "ssh_exec"}})
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(agent.Close)
	sender := &dueCommandAgent{world: self, job: job, agent: agent, changed: make(chan struct{})}
	self.t.Cleanup(agent.Subscribe(sender.take))
	self.jobs = append(self.jobs, sender)
	ask, id := "Run job "+job+" of the suite "+self.suite+".", "send-"+job
	others := []string{}
	for _, room := range self.rooms[1:] {
		others = append(others, room.name)
	}
	self.desk.script(userToolPlanned(self.t,
		parDeskCalls(&computetest.ScriptedMatch{UserText: ask}, parDeskCall(self.t, id, "ssh_exec", map[string]any{"host": self.rooms[0].name,
			"or_hosts": others, "setup": dueCommandBring, "command": "job " + job, "timeout": timeoutSeconds, "background": true})),
		parDeskText(&computetest.ScriptedMatch{ToolCallId: id}, "Job "+job+" is sent."),
		parDeskText(&computetest.ScriptedMatch{AfterUserText: "job " + job + " passed"}, "Job "+job+" is done."),
	)...)
	if err := agent.Prompt(ctx, ask, nil); err != nil {
		self.t.Fatal(err)
	}
	return sender
}

// Keeps the waits, the job's end and what the agent said.
func (self *dueCommandAgent) take(event *sidecar.HarnessEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
	if record := event.Wait(); record != nil {
		self.waits = append(self.waits, record)
	}
	if event.Type == sidecar.HarnessEventMessageEnd {
		if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
			self.said = append(self.said, message.Text())
		}
	}
	if event.Type == sidecar.HarnessEventJobEnd {
		var call, output string
		if event.Decode("call", &call) && call == "send-"+self.job && event.Decode("output", &output) {
			result := &sidecar.SshExecResult{}
			if err := json.Unmarshal([]byte(output), result); err != nil {
				self.failure = output
			} else {
				self.result = result
			}
		}
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// The host waits it showed in that row, each at its start or end.
func (self *dueCommandAgent) hostWaits(row, phase string) []*sidecar.HarnessWaitRecord {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	records := []*sidecar.HarnessWaitRecord{}
	for _, record := range self.waits {
		if record.Row == row && record.Phase == phase {
			records = append(records, record)
		}
	}
	return records
}

// Checks that it waited for place, which holds its data, until five seconds
// were over and no longer. What place lacks may change meanwhile, which shows as
// a wait of its own with the same end.
func (self *dueCommandAgent) checkDataWait(t testing.TB, place *dueCommandRoom) {
	t.Helper()
	waits, ends := self.hostWaits("K-98", sidecar.HarnessWaitPhaseStart), self.hostWaits("K-98", sidecar.HarnessWaitPhaseEnd)
	if len(waits) == 0 || len(ends) != len(waits) {
		t.Errorf("job %s did not wait for its data's host\n%s", self.job, self.told())
		return
	}
	limit := self.world.localityWait
	for _, wait := range waits {
		if wait.Cause != sidecar.HarnessWaitHost || !strings.Contains(wait.On, place.id.String()) || !wait.Deadline.Equal(waits[0].Deadline) || limit < wait.Deadline.Sub(waits[0].Started) {
			t.Errorf("job %s waited for %s until %s, wanted %s and at most %s", self.job, wait.On, wait.Deadline, place.name, limit)
		}
	}
	last := ends[len(ends)-1]
	if held := last.Started.Add(time.Duration(last.DurationMs) * time.Millisecond).Sub(waits[0].Started); held < limit-time.Second {
		t.Errorf("job %s left its data's host after %s\n%s", self.job, held, self.told())
	}
}

// Everything it showed, for a failure.
func (self *dueCommandAgent) told() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	lines := []string{fmt.Sprintf("result %+v, failure %q, said %q", self.result, self.failure, self.said)}
	for _, record := range self.waits {
		line := fmt.Sprintf("%s %s %s", record.Phase, record.Row, record.On)
		if record.Phase == sidecar.HarnessWaitPhaseEnd {
			line += fmt.Sprintf(", %s after %d ms", record.Ended, record.DurationMs)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// What the laptop's log says of the enclaves its commands may run in, for a
// failure: each report that did not come, and what its connections met.
func (self *dueCommandWorld) hostLogs() string {
	desk, lines := self.desk.device.T3Sidecar, []string{}
	for _, body := range self.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+desk.Name) {
		if line := strings.TrimSpace(string(body)); strings.Contains(line, "gave no report") || strings.Contains(line, "host report") {
			lines = append(lines, desk.Name+" "+line)
		}
	}
	ends := []*sidecart3.T3Sidecar{desk}
	for _, place := range self.rooms {
		ends = append(ends, place.room.room.guest)
	}
	return strings.Join(append(lines, par15SshLogs(self.userImportRoomWorld, ends...)), "\n")
}

// The enclave the job started in, nil before that.
func (self *dueCommandAgent) place() *dueCommandRoom {
	for _, room := range self.world.rooms {
		if room.started(self.job) {
			return room
		}
	}
	return nil
}

// Waits until the job started, which must be in one of places.
func (self *dueCommandAgent) awaitAnyStart(ctx context.Context, t testing.TB, places ...*dueCommandRoom) {
	t.Helper()
	bound := time.After(90 * time.Second)
	for {
		if place := self.place(); place != nil {
			if !slices.Contains(places, place) {
				t.Fatalf("job %s ran in %s\n%s\n%s", self.job, place.name, self.told(), self.world.hostLogs())
			}
			return
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-bound:
			t.Fatalf("job %s never started\n%s\n%s", self.job, self.told(), self.world.hostLogs())
		case <-ctx.Done():
			t.Fatalf("job %s: %v\n%s", self.job, ctx.Err(), self.told())
		}
	}
}

// Waits until the job started in place.
func (self *dueCommandAgent) awaitStart(ctx context.Context, t testing.TB, place *dueCommandRoom) {
	t.Helper()
	self.awaitAnyStart(ctx, t, place)
}

// Waits until it shows a wait for a host in that row, which names place.
func (self *dueCommandAgent) awaitWait(ctx context.Context, t testing.TB, row string, places ...*dueCommandRoom) {
	t.Helper()
	bound := time.After(90 * time.Second)
	for {
		self.stateLock.Lock()
		changed := self.changed
		self.stateLock.Unlock()
		for _, record := range self.hostWaits(row, sidecar.HarnessWaitPhaseStart) {
			for _, place := range places {
				if record.Cause == sidecar.HarnessWaitHost && strings.Contains(record.On, place.id.String()) {
					return
				}
			}
		}
		select {
		case <-changed:
		case <-bound:
			t.Fatalf("job %s never waited in %s\n%s", self.job, row, self.told())
		case <-ctx.Done():
			t.Fatalf("job %s: %v\n%s", self.job, ctx.Err(), self.told())
		}
	}
}

// Waits until the agent said text.
func (self *dueCommandAgent) awaitSaid(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	bound := time.After(90 * time.Second)
	for {
		self.stateLock.Lock()
		changed, said := self.changed, slices.Contains(self.said, text)
		self.stateLock.Unlock()
		if said {
			return
		}
		select {
		case <-changed:
		case <-bound:
			t.Fatalf("job %s: the agent never said %q\n%s", self.job, text, self.told())
		case <-ctx.Done():
			t.Fatalf("job %s: %v\n%s", self.job, ctx.Err(), self.told())
		}
	}
}

// Lets the job end and checks that its answer came back and names place. The
// agent said that it sent the job before, and is told of the end after: the
// job's own event comes ahead of the message that wakes the agent.
func (self *dueCommandAgent) awaitResult(ctx context.Context, t testing.TB, place *dueCommandRoom) {
	t.Helper()
	self.awaitSaid(ctx, t, "Job "+self.job+" is sent.")
	place.finish(t, self.job)
	bound := time.After(90 * time.Second)
	for {
		self.stateLock.Lock()
		changed, result, failure := self.changed, self.result, self.failure
		self.stateLock.Unlock()
		if result != nil || failure != "" {
			want := sidecar.SshExecResult{Stdout: "job " + self.job + " passed\n", Host: place.name}
			if result == nil || *result != want {
				t.Fatalf("job %s answered %+v, wanted %+v\n%s\n%s", self.job, result, want, self.told(),
					par15SshLogs(self.world.userImportRoomWorld, self.world.desk.device.T3Sidecar, place.room.room.guest))
			}
			break
		}
		select {
		case <-changed:
		case <-bound:
			t.Fatalf("job %s gave no answer\n%s", self.job, self.told())
		case <-ctx.Done():
			t.Fatalf("job %s: %v\n%s", self.job, ctx.Err(), self.told())
		}
	}
	self.world.closing.Effects().Did(dueCommandEffect, dueCommandStart(self.job, place))
	self.awaitSaid(ctx, t, "Job "+self.job+" is done.")
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

// DUE-19 for test shards. While build1 is full a shard goes to build2, with the
// workspace brought there first. With both full the next one waits with cause
// host, and the agent's request for a further enclave shows its cost and what
// it would save on Dana's phone. She declines it, nothing is created, and the
// shard runs as capacity frees. An enclave that sleeps is given nothing.
func TestE2eUserDue19Commands(t *testing.T) {
	const ask, declined = "Get the suite a third machine.", "She keeps the two."
	qualification := readDueCapacityQualification(t, "DUE-19")
	runDueCommandWorld(t, "DUE-19", "dana-due19-shards", 2, func(ctx context.Context, t testing.TB, world *dueCommandWorld) {
		build1, build2 := world.rooms[0], world.rooms[1]
		world.refuseRead(ctx, qualification)
		first := world.send(ctx, "one", 600)
		first.awaitStart(ctx, t, build1)
		second := world.send(ctx, "two", 600)
		second.awaitStart(ctx, t, build2)
		second.checkDataWait(t, build1)
		if count := build2.setups(t); count != 1 || build1.setups(t) != 0 {
			t.Errorf("the workspace was brought to build2 %d times and to build1 %d times", count, build1.setups(t))
		}
		third := world.send(ctx, "three", 600)
		third.awaitWait(ctx, t, "K-97", build1, build2)

		// Her agent asks for one more. Its plan says how long the suite is.
		lead := world.desk.newAgent(ctx, "lead", sidecar.AgentToolWorkPlan, "enclave_create")
		made := len(world.enclaves.rooms.all())
		world.desk.script(
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: ask}, ToolCalls: []*computetest.ScriptedToolCall{
				parDeskCall(t, "plan-suite", sidecar.AgentToolWorkPlan, map[string]any{"goal": "Run the suite", "done": "Every shard passed.", "deadline": "in two hours",
					"first_pass": []string{"suite"}, "steps": []map[string]any{
						{"id": "suite", "title": "Run the suite", "state": "doing", "estimate": 20, "width": 48, "shards": true}}})}},
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "plan-suite"}, parDeskCall(t, "create", "enclave_create",
				map[string]any{"name": "build3", "shape": enclaveWorldShape, "provider": sidecar.EnclaveProviderCathedral})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "create"}, "A third machine waits for Dana's word."),
			parDeskText(&computetest.ScriptedMatch{AfterUserText: "the person denied it"}, declined),
		)
		turn := world.desk.prompt(ctx, lead, ask)
		if len(turn.parked) != 1 {
			t.Fatalf("the create parked %d calls, and the run ended with %q", len(turn.parked), turn.answer)
		}
		saving := "One more enclave of 16 cores would shorten the first pass by about 20 min, from 40 to 20 min, by the plan's own estimates."
		price := ""
		turn = world.decide(ctx, lead, turn.parked[0], sdk.SidecarDecisionDeny, func(item *sdk.SidecarApprovalItem, asked *userToolAsked) {
			if asked.action.GetKind() != uint32(sidecar.SidecarActionEnclaveCreate) || asked.request.GetSummary() != saving {
				t.Errorf("the request is of kind %d and says %q", asked.action.GetKind(), asked.request.GetSummary())
			}
			price = sidecar.EnclavePriceText(asked.action.GetEnclave().GetPricePerHour())
			if !strings.Contains(item.Text, "build3") || !strings.Contains(item.Text, price) || !strings.Contains(item.Text, saving) {
				t.Errorf("Dana's phone shows neither the cost, %s an hour, nor the saving:\n%s", price, item.Text)
			}
			due26Showed(world.closing, due26Phone, due26CardView, item.Text, "build3", price, saving)
		})
		if count := len(world.enclaves.rooms.all()); count != made || turn.answer != declined {
			t.Errorf("declined, the create left %d enclaves of %d, and the run ended with %q", count, made, turn.answer)
		}
		if build1.started("three") || build2.started("three") {
			t.Fatalf("the third shard started with both enclaves full\n%s", third.told())
		}

		// The first shard ends, and the one that waited takes its place.
		first.awaitResult(ctx, t, build1)
		third.awaitStart(ctx, t, build1)
		second.awaitResult(ctx, t, build2)

		// With build2 asleep the next one waits for build1 alone.
		build2.host.sleep(true)
		build2.relay.leave()
		fourth := world.send(ctx, "four", 600)
		fourth.awaitWait(ctx, t, "K-97", build1)
		if waits := fourth.hostWaits("K-98", sidecar.HarnessWaitPhaseStart); len(waits) != 0 {
			t.Errorf("a shard waited for its data's host with no other awake\n%s", fourth.told())
		}
		third.awaitResult(ctx, t, build1)
		fourth.awaitStart(ctx, t, build1)
		fourth.awaitResult(ctx, t, build1)
		qualification.completed = true
	})
}

// The minutes a fresh agent's plan of three builds, each as wide as an enclave
// and 20 minutes long, is forecast to take. The model is told the same.
func (self *dueCommandWorld) forecastBuilds(ctx context.Context, name string) int {
	self.t.Helper()
	ask := "Plan the three builds with " + name + "."
	steps := []map[string]any{}
	for _, build := range []string{"linux", "darwin", "windows"} {
		steps = append(steps, map[string]any{"id": build, "title": "Build for " + build, "state": "todo", "estimate": 20, "width": 16})
	}
	lead := self.desk.newAgent(ctx, name, sidecar.AgentToolWorkPlan, "ssh_exec")
	// Its run is held while the card is read.
	hold := computetest.NewScriptedStall(0)
	last := parDeskText(&computetest.ScriptedMatch{ToolCallId: "plan-" + name}, "The plan stands.")
	last.Stall = hold
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: ask}, ToolCalls: []*computetest.ScriptedToolCall{
		parDeskCall(self.t, "plan-"+name, sidecar.AgentToolWorkPlan, map[string]any{"goal": "Ship it", "done": "Every build passed.", "deadline": "in two hours",
			"first_pass": []string{"linux", "darwin", "windows"}, "steps": steps})}}, last)
	from := self.desk.send(ctx, lead, ask)
	select {
	case <-hold.Reached():
	case <-ctx.Done():
		self.t.Fatalf("%s never planned: %v", name, ctx.Err())
	}
	card, err := self.desk.harness.RunCard(ctx, lead.Id(), lead.Run().Id())
	if err != nil {
		self.t.Fatal(err)
	}
	hold.Release()
	if turn := self.desk.awaitTurn(ctx, lead, from); turn.answer != "The plan stands." {
		self.t.Fatalf("%s ended with %q", name, turn.answer)
	}
	return card.Fit.EstimateMinutes
}

// DUE-20, steps 1 and 2 for builds, each as wide as an enclave. With build1
// alone awake a plan's three run one after another. With all three awake they
// run at the same time, in the forecast and in fact.
func TestE2eUserDue20Commands(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-20")
	runDueCommandWorld(t, "DUE-20", "dana-due20-builds", 3, func(ctx context.Context, t testing.TB, world *dueCommandWorld) {
		build1, others := world.rooms[0], world.rooms[1:]
		for _, place := range others {
			place.host.sleep(true)
			place.relay.leave()
		}
		first := world.send(ctx, "one", 600)
		first.awaitStart(ctx, t, build1)
		if minutes := world.forecastBuilds(ctx, "one-host"); minutes != 60 {
			t.Errorf("on build1 alone three builds of 20 minutes are forecast at %d", minutes)
		}
		second := world.send(ctx, "two", 600)
		second.awaitWait(ctx, t, "K-97", build1)
		first.awaitResult(ctx, t, build1)
		second.awaitStart(ctx, t, build1)
		second.awaitResult(ctx, t, build1)

		for _, place := range others {
			place.host.sleep(false)
			place.relay.comeBack()
		}
		world.refuseRead(ctx, qualification)
		// All three build at once: none ends before the last has started.
		builds := []*dueCommandAgent{}
		for i, place := range world.rooms {
			build := world.send(ctx, fmt.Sprintf("at-once-%d", i), 600)
			builds = append(builds, build)
			if i == 0 {
				build.awaitStart(ctx, t, place)
				continue
			}
			// The two others are alike, so either may take it.
			build.awaitAnyStart(ctx, t, others...)
		}
		if minutes := world.forecastBuilds(ctx, "three-hosts"); minutes != 20 {
			t.Errorf("on three hosts three builds of 20 minutes are forecast at %d", minutes)
		}
		places := map[string]bool{}
		for _, build := range builds {
			place := build.place()
			places[place.name] = true
			build.awaitResult(ctx, t, place)
		}
		if len(places) != len(world.rooms) {
			t.Errorf("three builds ran at once on %d enclaves", len(places))
		}
		for _, place := range others {
			if count := place.setups(t); count != 1 {
				t.Errorf("the workspace was brought to %s %d times", place.name, count)
			}
		}
		qualification.completed = true
	})
}

// DUE-24 for long builds. build1 holds the workspace and its cache. At its CPU
// target a build waits for it and starts there once it frees in time. When it
// stays full, the build goes to build2 at five seconds, its workspace brought
// there first. A short check waits for neither.
func TestE2eUserDue24Commands(t *testing.T) {
	qualification := readDueCapacityQualification(t, "DUE-24")
	runDueCommandWorld(t, "DUE-24", "dana-due24-builds", 2, func(ctx context.Context, t testing.TB, world *dueCommandWorld) {
		build1, build2 := world.rooms[0], world.rooms[1]
		world.refuseRead(ctx, qualification)
		build1.setLoad(1)
		first := world.send(ctx, "one", 600)
		first.awaitWait(ctx, t, "K-98", build1)
		build1.setLoad(.1)
		first.awaitStart(ctx, t, build1)
		if build2.setups(t) != 0 {
			t.Error("the workspace was moved for a build that stayed")
		}
		first.awaitResult(ctx, t, build1)

		build1.setLoad(1)
		second := world.send(ctx, "two", 600)
		second.awaitWait(ctx, t, "K-98", build1)
		second.awaitStart(ctx, t, build2)
		second.checkDataWait(t, build1)
		if count := build2.setups(t); count != 1 {
			t.Errorf("the workspace was brought to build2 %d times", count)
		}
		second.awaitResult(ctx, t, build2)

		// A check of one file is short, whatever holds its data.
		third := world.send(ctx, "three", 30)
		third.awaitStart(ctx, t, build2)
		if waits := third.hostWaits("K-98", sidecar.HarnessWaitPhaseStart); len(waits) != 0 {
			t.Errorf("a short check waited for its data's host\n%s", third.told())
		}
		third.awaitResult(ctx, t, build2)
		qualification.completed = true
	})
}
