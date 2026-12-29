// When an announcement starts a connection test, and when it repeats one whose
// result does not come.
//
// A finished test is repeated on the ordinary schedule, every MinTestTimeout
// to MaxTestTimeout. The sync rounds come far more often than that, so a test
// without a result has a pause of its own before another takes its place:
// TestRetryTimeout, doubling with each further one in a row, and from
// MaxUnfinishedTestCount in a row an ordinary schedule's wait. The test that
// waits stays current, so a slow connection's late result still counts.
//
// A reconnect starts these pauses over. A speed test sends far more than a
// latency test, so a client also has a limit of unfinished speed tests over
// all of its connections and processes
// (model/client_unfinished_speed_test_model.go).
package connect

import (
	mathrand "math/rand/v2"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	connectionTestLatency = "latency"
	connectionTestSpeed   = "speed"
)

const (
	// the writer took the test
	connectionTestStarted = "started"
	// its result counted
	connectionTestFinished = "finished"
	// another took its place, or its connection ended, before its result
	connectionTestUnfinished = "unfinished"
	// not sent: the client has too many unfinished speed tests
	connectionTestWithheld = "withheld"
)

var connectionTestsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connection_tests_total",
		Help:      "Latency and speed tests of providers' connections, by test and result: started (handed to the writer), finished (its result counted), unfinished (replaced, or its connection ended, before a result) or withheld (a speed test not sent, its client has too many unfinished ones)",
	},
	[]string{"test", "result"},
)

var connectionSpeedTestBytesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connection_speed_test_bytes_total",
		Help:      "Bytes of the speed tests' probes, by direction: sent to the client, and received as its echo. Tests without a result count too",
	},
	[]string{"direction"},
)

var (
	connectionSpeedTestSentBytesCounter     prometheus.Counter
	connectionSpeedTestReceivedBytesCounter prometheus.Counter
)

func init() {
	prometheus.MustRegister(connectionTestsCounter)
	prometheus.MustRegister(connectionSpeedTestBytesCounter)
	for _, test := range []string{connectionTestLatency, connectionTestSpeed} {
		for _, result := range []string{connectionTestStarted, connectionTestFinished, connectionTestUnfinished} {
			connectionTestsCounter.WithLabelValues(test, result)
		}
	}
	connectionTestsCounter.WithLabelValues(connectionTestSpeed, connectionTestWithheld)
	connectionSpeedTestSentBytesCounter = connectionSpeedTestBytesCounter.WithLabelValues("sent")
	connectionSpeedTestReceivedBytesCounter = connectionSpeedTestBytesCounter.WithLabelValues("received")
}

// The repeats of one kind of test on one connection. Its owner's stateLock
// guards it.
type connectionTestPace struct {
	// tests started in a row without a result
	unfinishedCount int
	// when the next may start while the last has no result
	retryTime time.Time
	// whether the writer took the last test
	sent bool
}

// Notes a start at now, which replaces a test that may have no result yet.
func (self *connectionTestPace) start(test string, now time.Time, settings *ConnectionAnnounceSettings) {
	self.end(test)
	self.unfinishedCount += 1
	self.retryTime = now.Add(settings.testRetryTimeout(self.unfinishedCount))
}

// Notes that the writer took the test.
func (self *connectionTestPace) send(test string) {
	self.sent = true
	connectionTestsCounter.WithLabelValues(test, connectionTestStarted).Inc()
}

func (self *connectionTestPace) finish(test string) {
	self.unfinishedCount = 0
	self.retryTime = time.Time{}
	self.sent = false
	connectionTestsCounter.WithLabelValues(test, connectionTestFinished).Inc()
}

// Gives the last test up if the writer took it and no result came.
func (self *connectionTestPace) end(test string) {
	if self.sent {
		self.sent = false
		connectionTestsCounter.WithLabelValues(test, connectionTestUnfinished).Inc()
	}
}

func (self *connectionTestPace) retryDue(now time.Time) bool {
	return !now.Before(self.retryTime)
}

// The wait after the start of the unfinishedCount-th test in a row without a
// result.
func (self *ConnectionAnnounceSettings) testRetryTimeout(unfinishedCount int) time.Duration {
	if self.MaxUnfinishedTestCount <= unfinishedCount {
		return self.nextTestTimeout()
	}
	timeout := self.TestRetryTimeout
	for i := 1; i < unfinishedCount && timeout < self.MinTestTimeout; i += 1 {
		timeout *= 2
	}
	return min(timeout, self.MinTestTimeout)
}

// The wait between two finished tests of a connection.
func (self *ConnectionAnnounceSettings) nextTestTimeout() time.Duration {
	timeout := self.MinTestTimeout
	if spread := self.MaxTestTimeout - self.MinTestTimeout; 0 < spread {
		timeout += time.Duration(mathrand.Int64N(int64(spread)))
	}
	return timeout
}

// The test a sync round starts at now: the first of a schedule, or the repeat
// of one without a result once its pause is over. A client that has not
// answered a latency test is not tested for speed.
func (self *ConnectionAnnounce) dueTestWithLock(now time.Time) (nextLatency bool, nextSpeed bool) {
	if self.testConfig.AllowLatency() {
		if self.latencyTest != nil {
			nextLatency = self.latencyPace.retryDue(now)
		} else {
			nextLatency = self.latencyCount == 0
		}
		if nextLatency || self.latencyCount == 0 {
			return
		}
	}
	if self.allowSyntheticSpeedWithLock() {
		if self.speedTest != nil {
			nextSpeed = self.speedPace.retryDue(now)
		} else {
			nextSpeed = self.speedCount == 0
		}
	}
	return
}

// Begins the next schedule's tests. A test without a result keeps its place
// and its pause: the sync round repeats it.
func (self *ConnectionAnnounce) scheduledTestWithLock() (nextLatency bool, nextSpeed bool) {
	// a connection is tested only while its client provides
	if !self.providing || self.latencyTest != nil {
		return
	}
	self.latencyCount = 0
	if self.speedTest == nil {
		self.speedCount = 0
	}
	if self.testConfig.AllowLatency() {
		nextLatency = true
	} else {
		nextSpeed = self.speedTest == nil && self.allowSyntheticSpeedWithLock()
	}
	return
}

func (self *ConnectionAnnounce) beginLatencyWithLock(now time.Time) *LatencyTest {
	latencyTest := &LatencyTest{
		TestId: server.NewId(),
	}
	self.latencyTest = latencyTest
	self.latencyTestSendTime = time.Time{}
	self.latencyPace.start(connectionTestLatency, now, self.settings)
	return latencyTest
}

func (self *ConnectionAnnounce) beginSpeedWithLock(now time.Time) *SpeedTest {
	speedTest := &SpeedTest{
		TestId:         self.speedTestId,
		TotalByteCount: self.testConfig.SpeedTotalByteCount,
	}
	self.speedTestId += 1
	self.speedTest = speedTest
	self.speedTestSendTime = time.Time{}
	self.speedPace.start(connectionTestSpeed, now, self.settings)
	return speedTest
}

func (self *ConnectionAnnounce) startTest(nextLatency bool, nextSpeed bool) {
	if nextLatency {
		self.nextLatency()
	} else if nextSpeed {
		self.nextSpeed()
	}
}

// Whether the client may be sent one more speed test, which counts as
// unfinished from now. A client whose count cannot be read may: its
// connection's own pauses still hold. It waits for redis, so only a worker
// calls it.
func (self *ConnectionAnnounce) admitClientSpeedTest() bool {
	unfinishedCount := model.AddClientUnfinishedSpeedTest(self.ctx, self.clientId, self.settings.ClientUnfinishedSpeedTimeout)
	if int64(self.settings.MaxClientUnfinishedSpeedCount) < unfinishedCount {
		connectionTestsCounter.WithLabelValues(connectionTestSpeed, connectionTestWithheld).Inc()
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.clientSpeedTestCounted = true
	return true
}

// Ends the tests that have no result as their connection ends.
func (self *ConnectionAnnounce) endTestsWithLock() {
	self.latencyPace.end(connectionTestLatency)
	self.speedPace.end(connectionTestSpeed)
}
