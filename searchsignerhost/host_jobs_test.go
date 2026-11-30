//go:build sidecar_pending && sidecar_testhooks

package searchsignerhost

// TestSearchSignerJobsRunOnceAcrossTwoHosts (CSRV-M13-01; DESIGN-COMPUTE §14.5): two signer engines on one database of
// the private stack, as a failover's two hosts share the signer's, each its own metrics, under the Postgres jobs'
// lock. The test moves a fake clock one interval at a time and reads the engines' barriers around the lock (each try's
// outcome, each lead's start and end, each pass's end), so it knows each step has happened with no sleep.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// The barrier events the test reads, as "<name> <key>".
type hostTestJobEvents struct {
	events chan string
}

func newHostTestJobEvents(t testing.TB) *hostTestJobEvents {
	self := &hostTestJobEvents{events: make(chan string, 4096)}
	sidecar.SetTestHooks(&sidecar.TestHooks{Barrier: func(name string, key string) {
		switch name {
		case searchsigner.BarrierSearchSignerJobLockTried, searchsigner.BarrierSearchSignerJobLeadAfter, searchsigner.BarrierSearchSignerJobLeadEnd,
			searchsigner.BarrierSearchSignerJobPassAfter:
			self.events <- name + " " + key
		}
	}})
	t.Cleanup(func() { sidecar.SetTestHooks(nil) })
	return self
}

// Takes count events and answers how many of each there were.
func (self *hostTestJobEvents) take(t testing.TB, count int) map[string]int {
	t.Helper()
	seen := map[string]int{}
	for range count {
		select {
		case event := <-self.events:
			name, _, _ := strings.Cut(event, " ")
			if name == searchsigner.BarrierSearchSignerJobPassAfter {
				seen[name] += 1
			} else {
				seen[event] += 1
			}
		case <-time.After(hostTestStepTimeout):
			t.Fatalf("waited for %d events, saw %v", count, seen)
		}
	}
	return seen
}

// No event is waiting.
func (self *hostTestJobEvents) none(t testing.TB) {
	t.Helper()
	select {
	case event := <-self.events:
		t.Fatalf("%s happened", event)
	default:
	}
}

// Two engines on one database: the first takes the jobs' lock and runs each job at once and every interval; the
// second's tries each find it held and none of its passes runs, the database holding one lead; once the first's
// process ends its lead ends and its session releases the lock, and the second's next try takes it and runs every job.
func TestSearchSignerJobsRunOnceAcrossTwoHosts(t *testing.T) {
	runHostTestDatabase(t, func(t testing.TB, ctx context.Context) {
		if _, err := server.ApplySearchSignerDbMigrations(ctx, nil); err != nil {
			t.Fatal(err)
		}
		events := newHostTestJobEvents(t)
		world := newHostTestWorld(t)
		settings := DefaultHostSettings()
		signer := *settings.Engine.Signer
		signer.SettleInterval, signer.WatchInterval, signer.ListsFetchInterval, signer.FloatInterval = time.Minute, time.Minute, time.Minute, time.Minute
		settings.Engine.Signer = &signer
		settings.Engine.JobLeaderRetryInterval = time.Minute
		// the lead's own check stays pending through the test, one timer of the leader's
		settings.Engine.JobLeaderCheckInterval = 24 * time.Hour
		jobCount := 4
		host := func(metrics *sidecartest.FakeMetrics) *searchsigner.SearchSignerEngine {
			deps := world.deps(core.NewDb())
			deps.Redis = sidecarhost.NewRedis(nil)
			deps.SchemaReady = nil
			deps.Metrics = metrics
			engine, err := NewHost(ctx, settings, deps)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(engine.Close)
			if !engine.Ready() {
				t.Fatalf("not ready: %s", engine.Waiting())
			}
			return engine
		}
		awaitTimers := func(count int) {
			awaitCtx, cancel := context.WithTimeout(ctx, hostTestStepTimeout)
			defer cancel()
			if err := world.clock.AwaitTimers(awaitCtx, count); err != nil {
				t.Fatalf("%d timers did not come: %v", count, world.clock.PendingTimers())
			}
		}
		firstMetrics := sidecartest.NewFakeMetrics(nil)
		first := host(firstMetrics)
		// the first takes the free lock, leads, and runs each job at once
		seen := events.take(t, 2+jobCount)
		if seen[searchsigner.BarrierSearchSignerJobLockTried+" taken"] != 1 || seen[searchsigner.BarrierSearchSignerJobLeadAfter+" searchsigner.jobs"] != 1 ||
			seen[searchsigner.BarrierSearchSignerJobPassAfter] != jobCount {
			t.Fatalf("the first host's start: %v", seen)
		}
		secondMetrics := sidecartest.NewFakeMetrics(nil)
		second := host(secondMetrics)
		if seen := events.take(t, 1); seen[searchsigner.BarrierSearchSignerJobLockTried+" held"] != 1 {
			t.Fatalf("the second host's try: %v", seen)
		}
		// the first's four jobs and its lead's check, and the second's retry, wait on the clock
		awaitTimers(jobCount + 2)
		for step := 0; step < 3; step++ {
			world.clock.Advance(time.Minute)
			seen := events.take(t, jobCount+1)
			if seen[searchsigner.BarrierSearchSignerJobPassAfter] != jobCount || seen[searchsigner.BarrierSearchSignerJobLockTried+" held"] != 1 {
				t.Fatalf("step %d: %v", step, seen)
			}
			awaitTimers(jobCount + 2)
		}
		events.none(t)
		for _, design := range []string{searchsigner.SearchSignerJobSettle, searchsigner.SearchSignerJobWatch, searchsigner.SearchSignerJobSanctionsList, searchsigner.SearchSignerJobFloat} {
			passes := 0.0
			secondPasses := 0.0
			for _, outcome := range []string{"ok", "not_built", "timeout", "base", "failed"} {
				passes += firstMetrics.Value("urnetwork_compute_signer_job_passes_total", design, outcome)
				secondPasses += secondMetrics.Value("urnetwork_compute_signer_job_passes_total", design, outcome)
			}
			if passes != 4 || secondPasses != 0 {
				t.Fatalf("%s: the first host passed %v times and the second %v, want 4 and 0", design, passes, secondPasses)
			}
		}
		// the first's process ends: its lead ends, and its session releases the lock before its close returns
		first.Close()
		if seen := events.take(t, 1); seen[searchsigner.BarrierSearchSignerJobLeadEnd+" searchsigner.jobs"] != 1 {
			t.Fatalf("the first host's end: %v", seen)
		}
		world.clock.Advance(time.Minute)
		seen = events.take(t, 2+jobCount)
		if seen[searchsigner.BarrierSearchSignerJobLockTried+" taken"] != 1 || seen[searchsigner.BarrierSearchSignerJobLeadAfter+" searchsigner.jobs"] != 1 ||
			seen[searchsigner.BarrierSearchSignerJobPassAfter] != jobCount {
			t.Fatalf("the second host's lead: %v", seen)
		}
		if secondMetrics.Value("urnetwork_compute_signer_job_leader") != 1 || firstMetrics.Value("urnetwork_compute_signer_job_leader") != 0 {
			t.Fatal("the leader gauges do not say the second leads")
		}
		second.Close()
	})
}
