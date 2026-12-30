package connect

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// An announcement of a connection that provides and is quiet, without its run
// loop: a test calls each sync round itself, at a time of its own.
func newTestPaceAnnounce() *ConnectionAnnounce {
	settings := DefaultConnectionAnnounceSettings()
	settings.SyntheticSpeedTimeout = 0
	return &ConnectionAnnounce{
		settings:   settings,
		testConfig: DefaultTestConfig(),
		startTime:  time.Now(),
		providing:  true,
	}
}

// The round's test at now, taken by the writer at once.
func (self *ConnectionAnnounce) startDueTestForTest(now time.Time) (latencyTest *LatencyTest, speedTest *SpeedTest) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		nextLatency, nextSpeed := self.dueTestWithLock(now)
		if nextLatency {
			latencyTest = self.beginLatencyWithLock(now)
		} else if nextSpeed {
			speedTest = self.beginSpeedWithLock(now)
		}
	}()
	if latencyTest != nil {
		self.SendLatency(latencyTest)
	}
	if speedTest != nil {
		self.SendSpeed(speedTest)
	}
	return
}

// Answers every latency test of a schedule, as the client's echo does.
func (self *ConnectionAnnounce) passLatencyForTest() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.latencyTest = nil
	self.latencyCount = self.settings.MaxLatencyCount
	self.latencyPace = connectionTestPace{}
}

// The pauses between the starts of a test that never gets a result, over
// roundCount sync rounds: doubling at first, then an ordinary schedule's.
func requireUnfinishedPauses(t *testing.T, announce *ConnectionAnnounce, starts []time.Time) {
	t.Helper()
	settings := announce.settings
	round := settings.SyncConnectionTimeout
	if len(starts) <= settings.MaxUnfinishedTestCount+1 {
		t.Fatalf("%d starts, too few to see the ordinary schedule", len(starts))
	}
	for i := 1; i < len(starts); i += 1 {
		pause := starts[i].Sub(starts[i-1])
		low, high := settings.MinTestTimeout, settings.MaxTestTimeout
		if i < settings.MaxUnfinishedTestCount {
			low = settings.TestRetryTimeout << (i - 1)
			high = low
		}
		if pause < low || high+round < pause {
			t.Fatalf("pause %d was %s, want %s to %s", i, pause, low, high+round)
		}
	}
}

// A test whose result never comes is started again after growing pauses, not
// with every sync round.
func TestConnectionAnnounceUnfinishedTestWaitsLonger(t *testing.T) {
	for _, test := range []string{connectionTestLatency, connectionTestSpeed} {
		announce := newTestPaceAnnounce()
		if test == connectionTestSpeed {
			announce.passLatencyForTest()
		}
		started := testutil.ToFloat64(connectionTestsCounter.WithLabelValues(test, connectionTestStarted))
		unfinished := testutil.ToFloat64(connectionTestsCounter.WithLabelValues(test, connectionTestUnfinished))
		begin := time.Now()
		var starts []time.Time
		for now := begin; now.Sub(begin) < 7*24*time.Hour; now = now.Add(announce.settings.SyncConnectionTimeout) {
			latencyTest, speedTest := announce.startDueTestForTest(now)
			if latencyTest != nil && test == connectionTestSpeed || speedTest != nil && test == connectionTestLatency {
				t.Fatalf("%s: another kind of test started beside the one without a result", test)
			}
			if latencyTest != nil || speedTest != nil {
				starts = append(starts, now)
			}
		}
		requireUnfinishedPauses(t, announce, starts)

		func() {
			announce.stateLock.Lock()
			defer announce.stateLock.Unlock()
			// the end of the connection gives the last one up, once
			announce.endTestsWithLock()
			announce.endTestsWithLock()
		}()
		started = testutil.ToFloat64(connectionTestsCounter.WithLabelValues(test, connectionTestStarted)) - started
		unfinished = testutil.ToFloat64(connectionTestsCounter.WithLabelValues(test, connectionTestUnfinished)) - unfinished
		if started != float64(len(starts)) || unfinished != started {
			t.Fatalf("%s: counted %.0f started and %.0f unfinished, want %d each", test, started, unfinished, len(starts))
		}
	}
}

// A result ends the pauses, however late it comes: the test is then not
// repeated before the next schedule, and a later one without a result starts
// again at the shortest pause.
func TestConnectionAnnounceLateResultEndsThePauses(t *testing.T) {
	announce := newTestPaceAnnounce()
	announce.passLatencyForTest()
	announce.testConfig.MaxSpeedCount = 1
	round := announce.settings.SyncConnectionTimeout
	now := time.Now()

	var last *SpeedTest
	for startCount := 0; startCount < 3; now = now.Add(round) {
		if _, speedTest := announce.startDueTestForTest(now); speedTest != nil {
			last = speedTest
			startCount += 1
		}
	}
	// many rounds later, before the next pause ends
	for range 10 {
		now = now.Add(round)
		if _, speedTest := announce.startDueTestForTest(now); speedTest != nil {
			t.Fatal("a round started another speed test during the pause")
		}
	}
	// the echo of the test that waits takes no measurable time here
	announce.speedTestSendTime = time.Now().Add(-time.Second)
	if !announce.ReceiveSpeed(&SpeedTest{TestId: last.TestId, TotalByteCount: last.TotalByteCount}) {
		t.Fatal("the late result of the waiting speed test did not count")
	}
	for range 24 * time.Hour / round {
		now = now.Add(round)
		if latencyTest, speedTest := announce.startDueTestForTest(now); latencyTest != nil || speedTest != nil {
			t.Fatal("a round started a test after the finished one, before the next schedule")
		}
	}

	announce.stateLock.Lock()
	nextLatency, nextSpeed := announce.scheduledTestWithLock()
	announce.stateLock.Unlock()
	if !nextLatency || nextSpeed {
		t.Fatalf("the next schedule starts latency=%t speed=%t, want latency first", nextLatency, nextSpeed)
	}
	announce.passLatencyForTest()
	if _, speedTest := announce.startDueTestForTest(now); speedTest == nil {
		t.Fatal("the next schedule's speed test did not start")
	}
	if pause := announce.speedPace.retryTime.Sub(now); pause != announce.settings.TestRetryTimeout {
		t.Fatalf("the first pause after a finished test is %s, want %s", pause, announce.settings.TestRetryTimeout)
	}
}

// A speed test without a result does not hold up the latency tests of the
// next schedule, and keeps its own pause through it.
func TestConnectionAnnounceScheduleKeepsUnfinishedSpeedTest(t *testing.T) {
	announce := newTestPaceAnnounce()
	announce.passLatencyForTest()
	now := time.Now()
	_, waiting := announce.startDueTestForTest(now)
	retryTime := announce.speedPace.retryTime

	announce.stateLock.Lock()
	nextLatency, nextSpeed := announce.scheduledTestWithLock()
	announce.stateLock.Unlock()
	if !nextLatency || nextSpeed {
		t.Fatalf("the schedule starts latency=%t speed=%t, want the latency tests only", nextLatency, nextSpeed)
	}
	announce.passLatencyForTest()
	if _, speedTest := announce.startDueTestForTest(now.Add(announce.settings.SyncConnectionTimeout)); speedTest != nil {
		t.Fatal("the schedule cut the unfinished speed test's pause short")
	}
	if announce.speedTest != waiting || announce.speedPace.retryTime != retryTime {
		t.Fatal("the schedule replaced the unfinished speed test")
	}
}

// A client that never answered a latency test is not tested for speed.
func TestConnectionAnnounceSpeedWaitsForTheFirstLatencyAnswer(t *testing.T) {
	announce := newTestPaceAnnounce()
	now := time.Now()
	for range 1000 {
		if _, speedTest := announce.startDueTestForTest(now); speedTest != nil {
			t.Fatal("a speed test started before any latency answer")
		}
		now = now.Add(announce.settings.SyncConnectionTimeout)
	}
	announce.stateLock.Lock()
	latencyTest := announce.latencyTest
	// the answer ends the latency tests and starts nothing here
	announce.settings.MaxLatencyCount = 1
	announce.unsampledSpeedProven = true
	announce.stateLock.Unlock()
	if !announce.ReceiveLatency(&LatencyTest{TestId: latencyTest.TestId}) {
		t.Fatal("the late latency answer did not count")
	}
}

// Over generated connections, whose tests finish or not, at any time: two
// starts of a test are never closer than its pause while the first has no
// result, and in any day a connection has few starts without one.
func TestConnectionAnnounceTestStartsAreBounded(t *testing.T) {
	const dayStartCount = 5
	for seed := range uint64(60) {
		// deterministic so a failing run reproduces
		r := rand.New(rand.NewPCG(seed, 1227))
		announce := newTestPaceAnnounce()
		announce.passLatencyForTest()
		announce.testConfig.MaxSpeedCount = 1
		finishShare := []float64{0, 0.001, 0.02, 0.5}[r.IntN(4)]
		round := announce.settings.SyncConnectionTimeout
		now := time.Now()
		var unfinishedStarts []time.Time
		var waiting *SpeedTest
		for range 5 * 24 * time.Hour / round {
			now = now.Add(round)
			if waiting != nil && r.Float64() < finishShare {
				announce.speedTestSendTime = time.Now().Add(-time.Second)
				if !announce.ReceiveSpeed(&SpeedTest{TestId: waiting.TestId, TotalByteCount: waiting.TotalByteCount}) {
					t.Fatalf("seed %d: the waiting speed test's result did not count", seed)
				}
				waiting = nil
				unfinishedStarts = nil
			}
			if waiting == nil && r.IntN(2000) == 0 {
				announce.stateLock.Lock()
				announce.scheduledTestWithLock()
				announce.stateLock.Unlock()
				announce.passLatencyForTest()
			}
			_, speedTest := announce.startDueTestForTest(now)
			if speedTest == nil {
				continue
			}
			waiting = speedTest
			unfinishedStarts = append(unfinishedStarts, now)
			count := len(unfinishedStarts)
			if 1 < count && now.Sub(unfinishedStarts[count-2]) < announce.settings.TestRetryTimeout {
				t.Fatalf("seed %d: a speed test started %s after one without a result", seed, now.Sub(unfinishedStarts[count-2]))
			}
			if dayStartCount < count && now.Sub(unfinishedStarts[count-1-dayStartCount]) < 24*time.Hour {
				t.Fatalf("seed %d: more than %d speed tests without a result started in a day", seed, dayStartCount)
			}
		}
	}
}
