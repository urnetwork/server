//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scripted host-metrics source of DUE-17 to DUE-24. It stands in for the
// counters of one machine: what a Harness on that device reports is what the
// test sets here. Sampling, sealing, admission and the vault stay the product's.
package sidecare2e

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// A read of a machine the test put to sleep.
var errDueHostAsleep = errors.New("the scripted host is asleep")

// A read before the test installed any measurements for the machine.
var errDueHostUnscripted = errors.New("the scripted host has no measurements for this call")

// One machine's fixed parts and its first measurements.
type dueHostSettings struct {
	Name     string
	Model    string
	Physical int
	Logical  int
	// Total and available memory, in bytes.
	Memory    int64
	Available int64
	// The workspace volume.
	Storage        int64
	Free           int64
	BytesPerSecond int64
	Accelerators   []sidecar.HarnessHostAccelerator
	OnBattery      bool
	Battery        float64
	Thermal        string
	// A relative core speed, zero where the machine reports none.
	Speed float64
	// The most calls the log keeps.
	CallCount int
}

// A plain eight-thread laptop on mains power, with room for work.
func defaultDueHostSettings(name string) *dueHostSettings {
	const gib = int64(1024 * 1024 * 1024)
	return &dueHostSettings{
		Name: name, Model: "Synthetic " + name + " CPU", Physical: 4, Logical: 8,
		Memory: 32 * gib, Available: 24 * gib,
		Storage: 512 * gib, Free: 384 * gib, BytesPerSecond: 512 * 1024 * 1024,
		Battery: 1, Thermal: "nominal", CallCount: 4096,
	}
}

// One read of the machine, or one memory warning it raised.
type dueHostCall struct {
	Kind string
	At   time.Time
	// Whether the machine answered, and with what.
	Answered bool
	Sample   sidecar.HarnessHostSample
}

const (
	dueHostCallMeasure = "measure"
	dueHostCallWatch   = "watch"
	dueHostCallUnwatch = "unwatch"
	dueHostCallWarn    = "warn"
)

// One scripted machine. Safe for concurrent use.
type dueHost struct {
	settings *dueHostSettings

	stateLock sync.Mutex
	sample    sidecar.HarnessHostSample
	follow    func(*sidecar.HarnessHostSample)
	asleep    bool
	calls     []dueHostCall
	measures  int
	watches   map[int]func()
	nextWatch int
	changed   chan struct{}
}

var _ sidecar.HarnessHostMeterForTest = (*dueHost)(nil)

// A machine with settings' measurements. It reports nothing until a device
// takes it with install.
func newDueHost(settings *dueHostSettings) *dueHost {
	return &dueHost{
		settings: settings,
		sample: sidecar.HarnessHostSample{
			Physical: settings.Physical, Logical: settings.Logical, Model: settings.Model,
			Total: settings.Memory, Available: settings.Available,
			Volumes: []sidecar.HarnessHostVolume{{Name: "workspace", Total: settings.Storage, Free: settings.Free,
				BytesPerSecond: settings.BytesPerSecond}},
			Accelerators: slices.Clone(settings.Accelerators),
			OnBattery:    settings.OnBattery, Battery: settings.Battery, Thermal: settings.Thermal, Speed: settings.Speed,
		},
		watches: map[int]func(){}, changed: make(chan struct{}),
	}
}

// Make this machine the one the device's Harness measures. Call it before
// the device starts.
func (self *dueHost) install(settings *sidecar.SidecarSettings) {
	settings.Harness.SetHostMeterForTest(self)
}

// Change what the next read answers.
func (self *dueHost) set(change func(*sidecar.HarnessHostSample)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	change(&self.sample)
}

// What the next read answers, without the parts the device fills in.
func (self *dueHost) reading() sidecar.HarnessHostSample {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.copyWithLock()
}

// Derive part of each read from the work the test sees running, on top of
// what set left. Nil ends it.
func (self *dueHost) following(follow func(*sidecar.HarnessHostSample)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.follow = follow
}

// A sleeping machine answers no read. Its connections are the test's to cut.
func (self *dueHost) sleep(asleep bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.asleep = asleep
}

// Raise the platform's memory warning, or let the pressure pass. Only the
// warning is an event: that it passed shows in the next read, as on a real
// machine. Answers how many watches took the warning.
func (self *dueHost) pressure(active bool) int {
	self.stateLock.Lock()
	self.sample.Pressure = active
	var notify []func()
	if active {
		for _, watch := range self.watches {
			notify = append(notify, watch)
		}
		self.recordWithLock(dueHostCall{Kind: dueHostCallWarn, Answered: len(notify) > 0})
	}
	self.stateLock.Unlock()
	for _, call := range notify {
		call()
	}
	return len(notify)
}

// See sidecar.HarnessHostMeterForTest.
func (self *dueHost) Measure(ctx context.Context, sample *sidecar.HarnessHostSample) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	self.stateLock.Lock()
	follow := self.follow
	self.stateLock.Unlock()
	// Run the test's own reading first, so it may take its own locks.
	followed := sidecar.HarnessHostSample{Load: -1, Available: -1}
	if follow != nil {
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			followed = self.copyWithLock()
		}()
		follow(&followed)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	call := dueHostCall{Kind: dueHostCallMeasure, At: sample.At}
	defer func() {
		self.measures++
		self.recordWithLock(call)
	}()
	if self.asleep {
		return errDueHostAsleep
	}
	if self.sample.Logical == 0 {
		return errDueHostUnscripted
	}
	reading := self.copyWithLock()
	if follow != nil {
		reading = followed
	}
	reading.SidecarId, reading.At, reading.Foreground = sample.SidecarId, sample.At, sample.Foreground
	*sample = reading
	call.Answered, call.Sample = true, reading
	return nil
}

// See sidecar.HarnessHostMeterForTest.
func (self *dueHost) WatchPressure(notify func()) func() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	id := self.nextWatch
	self.nextWatch++
	self.watches[id] = notify
	self.recordWithLock(dueHostCall{Kind: dueHostCallWatch, Answered: true})
	return sync.OnceFunc(func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.watches, id)
		self.recordWithLock(dueHostCall{Kind: dueHostCallUnwatch, Answered: true})
	})
}

// The caller may keep and change what it gets.
func (self *dueHost) copyWithLock() sidecar.HarnessHostSample {
	sample := self.sample
	sample.Volumes = slices.Clone(sample.Volumes)
	sample.Accelerators = slices.Clone(sample.Accelerators)
	return sample
}

// Keep the newest calls and wake whoever waits for one.
func (self *dueHost) recordWithLock(call dueHostCall) {
	self.calls = append(self.calls, call)
	if excess := len(self.calls) - self.settings.CallCount; excess > 0 {
		self.calls = slices.Delete(self.calls, 0, excess)
	}
	close(self.changed)
	self.changed = make(chan struct{})
}

// How often the machine was read so far, asleep or awake.
func (self *dueHost) measureCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.measures
}

// Every kept call of kind, oldest first.
func (self *dueHost) callsOf(kind string) []dueHostCall {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var calls []dueHostCall
	for _, call := range self.calls {
		if call.Kind == kind {
			calls = append(calls, call)
		}
	}
	return calls
}

// Wait until the machine was read more than count times.
func (self *dueHost) awaitMeasure(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	for {
		self.stateLock.Lock()
		measures, changed := self.measures, self.changed
		self.stateLock.Unlock()
		if measures > count {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("%s was read %d times, want more than %d: %v", self.settings.Name, measures, count, ctx.Err())
		}
	}
}

// Wait until the machine was read at from or later, by the Harness's clock.
func (self *dueHost) awaitMeasureFrom(ctx context.Context, t testing.TB, from time.Time) {
	t.Helper()
	for {
		// Counted first, so a read between the two is not waited for.
		count := self.measureCount()
		if reads := self.callsOf(dueHostCallMeasure); len(reads) != 0 && !reads[len(reads)-1].At.Before(from) {
			return
		}
		self.awaitMeasure(ctx, t, count)
	}
}

// The scripted machine is what Dana's laptop reports while a run works on it:
// each change shows in the next report, sleep ends them, and the run's end
// ends the reads.
func TestE2eDueHostMetrics(t *testing.T) {
	settings := defaultDueHostWorldSettings("dana-metrics")
	settings.Timeout = 3 * time.Minute
	runDueHostWorld(t, settings, func(t testing.TB, ctx context.Context, world *dueHostWorld) {
		laptop := world.hosts["laptop"]
		app := newDueDeskView(t, "laptop", laptop.openDesk(ctx, t, "metrics"))
		agentId, err := app.view.NewAgent(`{"name":"dana-metrics","model":"local-scripted-off"}`)
		if err != nil {
			t.Fatal(err)
		}
		agent := laptop.agent(t, agentId)
		defer app.view.Close(agentId)
		laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .25 })
		turns := []*dueCapacityTurn{{minute: 0, text: "Measured."}}
		scriptDueCapacityTurns(t, laptop.model, "metrics", "Measure this laptop.", turns)
		if err := app.view.Prompt(agentId, "Measure this laptop."); err != nil {
			t.Fatal(err)
		}
		reported := func(load float64) {
			t.Helper()
			app.awaitWhere(ctx, t, "a report at the scripted load", func(event *sidecar.HarnessEvent) bool {
				hosts := event.Hosts()
				return len(hosts) == 1 && hosts[0].SidecarId == laptop.id() && hosts[0].Load == load && hosts[0].Logical == 8
			}, 1)
		}
		reported(.25)
		laptop.host.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .8 })
		world.clock.Advance(5 * time.Second)
		reported(.8)
		turns[0].stall.Release()
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		app.await(ctx, t, sidecar.HarnessEventAgentSettled, 1)
		reads := laptop.host.measureCount()
		world.clock.Advance(time.Minute)
		if after := laptop.host.measureCount(); after != reads {
			t.Fatalf("the laptop was read %d times after its run ended", after-reads)
		}
	})
}
