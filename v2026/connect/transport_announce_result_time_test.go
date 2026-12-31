package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// A speed test's result needs a measurable time: one in the same instant as
// its test counts as one millisecond.
func TestConnectionAnnounceSpeedResultHasAMeasurableTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, elapsed := range []time.Duration{0, time.Millisecond / 4, time.Millisecond, 8 * time.Millisecond} {
			announce := newTestPaceAnnounce()
			announce.testConfig.MaxSpeedCount = 1
			announce.stateLock.Lock()
			speedTest := announce.beginSpeedWithLock(time.Now())
			announce.stateLock.Unlock()
			if !announce.SendSpeed(speedTest) {
				t.Fatal("the current speed test was not sent")
			}
			time.Sleep(elapsed)
			if !announce.ReceiveSpeed(&SpeedTest{TestId: speedTest.TestId, TotalByteCount: speedTest.TotalByteCount}) {
				t.Fatalf("the result after %s did not count", elapsed)
			}
			want := 1000 * speedTest.TotalByteCount / max(1, model.ByteCount(elapsed/time.Millisecond))
			if announce.maxBytesPerSecond != want {
				t.Fatalf("the result after %s is %d bytes per second, want %d", elapsed, announce.maxBytesPerSecond, want)
			}
		}
	})
}

// A result counts only once the writer took its test: neither for the first
// test of a connection, nor with the send time of the test before.
func TestConnectionAnnounceResultWaitsForItsTestToBeSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		announce := newTestPaceAnnounce()
		announce.settings.MaxLatencyCount = 1
		announce.testConfig.MaxSpeedCount = 1
		// a finished latency test starts no speed test here
		announce.unsampledSpeedProven = true
		for i := range 3 {
			announce.stateLock.Lock()
			latencyTest := announce.beginLatencyWithLock(time.Now())
			speedTest := announce.beginSpeedWithLock(time.Now())
			announce.stateLock.Unlock()
			time.Sleep(time.Second)
			latencyResult := &LatencyTest{TestId: latencyTest.TestId}
			speedResult := &SpeedTest{TestId: speedTest.TestId, TotalByteCount: speedTest.TotalByteCount}
			if announce.ReceiveLatency(latencyResult) || announce.ReceiveSpeed(speedResult) {
				t.Fatalf("round %d: a result counted before its test was sent", i)
			}
			if !announce.SendLatency(latencyTest) || !announce.SendSpeed(speedTest) {
				t.Fatalf("round %d: the early result ended its test", i)
			}
			time.Sleep(time.Second)
			if !announce.ReceiveLatency(latencyResult) || !announce.ReceiveSpeed(speedResult) {
				t.Fatalf("round %d: the result of a sent test did not count", i)
			}
			if announce.minLatencyMillis != 1000 || announce.maxBytesPerSecond != speedTest.TotalByteCount {
				t.Fatalf("round %d: %d ms and %d bytes per second, want 1000 and %d", i, announce.minLatencyMillis, announce.maxBytesPerSecond, speedTest.TotalByteCount)
			}
		}
	})
}
