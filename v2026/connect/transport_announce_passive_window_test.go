package connect

import (
	"context"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// An announcement whose measurement publisher runs on sweep, as run() leaves it
// once its connection registered. It has no connection row, so no measurement
// is admitted and nothing is written.
func startPassiveWindowTestAnnounce(t *testing.T, sweep *bubbleTimerSweep, providing bool) (announce *ConnectionAnnounce, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultConnectionAnnounceSettings()
	settings.timerSweep = sweep.sweep
	// only what the connection moved decides on a synthetic test
	settings.SyntheticSpeedTimeout = 0
	now := time.Now()
	announce = &ConnectionAnnounce{
		ctx:                    ctx,
		cancel:                 cancel,
		settings:               settings,
		testConfig:             DefaultTestConfig(),
		startTime:              now,
		passiveWindowStartTime: now,
		measurementWake:        make(chan struct{}, 1),
		providing:              providing,
	}
	announce.startWorker(announce.runMeasurementPublisher)
	return announce, func() {
		cancel()
		announce.closeWorkersAndWait()
	}
}

// Whether the announcement would start a synthetic speed test now: only a
// client that provides is tested.
func startsSyntheticSpeed(announce *ConnectionAnnounce) bool {
	announce.stateLock.Lock()
	defer announce.stateLock.Unlock()
	return announce.providing && announce.allowSyntheticSpeedWithLock()
}

// The passive windows run only while the client provides: a connection that
// does not provide holds no timer. When it begins to, its first sample comes
// one window later and covers only that window, not the traffic before. When it
// stops, the open window is the last one.
func TestConnectionAnnounceSamplesOnlyWhileProviding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		requireArmed := func(what string, want int) {
			t.Helper()
			synctest.Wait()
			if count := sweep.ownerArmedCount(); count != want {
				t.Fatalf("%s: %d sweep timers armed, want %d", what, count, want)
			}
		}
		time.Sleep(43 * time.Millisecond)
		announce, stop := startPassiveWindowTestAnnounce(t, sweep, false)
		defer stop()
		window := announce.settings.PassiveSpeedWindowDuration
		passive := func() (time.Time, model.ByteCount) {
			announce.stateLock.Lock()
			defer announce.stateLock.Unlock()
			return announce.passiveWindowStartTime, announce.passiveMaxBytesPerSecond
		}

		time.Sleep(time.Minute)
		requireArmed("a minute without providing", 0)
		announce.ReceiveMessage(3 * announce.settings.PassiveSpeedMinByteCount)

		time.Sleep(11 * time.Millisecond)
		begin := time.Now()
		announce.setProviding(true)
		requireArmed("a client that begins to provide", 1)
		time.Sleep(time.Second)
		const sentByteCount = 5 * model.Mib
		announce.SendMessage(sentByteCount)
		time.Sleep(time.Until(begin.Add(window)) - time.Nanosecond)
		synctest.Wait()
		if at, maxBytesPerSecond := passive(); !at.Equal(begin) || maxBytesPerSecond != 0 {
			t.Fatalf("sampled %d bytes a second before the first window ended", maxBytesPerSecond)
		}
		time.Sleep(sweep.sweep.Tick())
		synctest.Wait()
		sampled, maxBytesPerSecond := passive()
		requireSweepFire(t, sweep, "the first passive sample", begin.Add(window), sampled)
		if want := 1000 * sentByteCount / model.ByteCount(sampled.Sub(begin)/time.Millisecond); maxBytesPerSecond != want {
			t.Fatalf("the first sample is %d bytes a second, want %d of its own window alone", maxBytesPerSecond, want)
		}
		requireArmed("a client that provides", 1)

		// it stops, begins again within the open window, and stops for good
		announce.setProviding(false)
		time.Sleep(window / 2)
		announce.setProviding(true)
		requireArmed("a client that provides again within its window", 1)
		time.Sleep(window)
		requireArmed("the window after", 1)
		announce.setProviding(false)
		requireArmed("a client that just stopped", 1)
		time.Sleep(window + sweep.sweep.Tick())
		requireArmed("a window after it stopped", 0)
		time.Sleep(time.Minute)
		requireArmed("a minute after it stopped", 0)

		begin = time.Now()
		announce.setProviding(true)
		requireArmed("a client that begins to provide again", 1)
		time.Sleep(window + sweep.sweep.Tick())
		synctest.Wait()
		sampled, _ = passive()
		requireSweepFire(t, sweep, "the first sample after it began again", begin.Add(window), sampled)

		stop()
		requireArmed("after the publisher returned", 0)
	})
}

// A client that begins to provide on a quiet connection is tested once its
// first passive window closed, not before: until then nobody has seen whether
// the connection is busy. One that is busy then is not tested at all.
func TestConnectionAnnounceSpeedTestWaitsForTheFirstPassiveWindow(t *testing.T) {
	for _, busy := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			sweep := newBubbleTimerSweep()
			defer sweep.close()
			announce, stop := startPassiveWindowTestAnnounce(t, sweep, false)
			defer stop()
			window := announce.settings.PassiveSpeedWindowDuration
			time.Sleep(time.Minute)
			announce.setProviding(true)
			const stepCount = 100
			step := window / stepCount
			time.Sleep(step / 2)
			for i := range 3 * stepCount {
				if busy {
					announce.SendMessage(2 * announce.settings.SyntheticSpeedBytesPerSecond * model.ByteCount(step/time.Millisecond) / 1000)
				}
				if want := !busy && stepCount <= i; startsSyntheticSpeed(announce) != want {
					t.Fatalf("busy=%t: %s after it began to provide, a synthetic test starts=%t, want %t", busy, time.Duration(i)*step+step/2, !want, want)
				}
				time.Sleep(step)
			}
		})
	}
}

// Sampling only while the client provides starts no synthetic speed test that
// sampling all along would not have. Over generated traffic in both
// directions, a client that begins to provide late is never tested when a
// connection with the same traffic that was sampled from its start is not.
func TestConnectionAnnounceBeginsNoExtraSpeedTest(t *testing.T) {
	const stepDuration = 50 * time.Millisecond
	testedCount, busyBeforeCount, fewerCount := 0, 0, 0
	for seed := range uint64(80) {
		synctest.Test(t, func(t *testing.T) {
			// deterministic so a failing run reproduces
			r := rand.New(rand.NewPCG(seed, 1222))
			sweep := newBubbleTimerSweep()
			defer sweep.close()
			// a client that provides from its start is sampled all along, as
			// every connection was
			sampled, stopSampled := startPassiveWindowTestAnnounce(t, sweep, true)
			defer stopSampled()
			announce, stop := startPassiveWindowTestAnnounce(t, sweep, false)
			defer stop()
			window := announce.settings.PassiveSpeedWindowDuration

			// beginning at the end of one of the other's windows, the windows of
			// the two are the same from then on, and the traffic goes on. Else
			// they differ, and the connection is quiet from then on, so only
			// what came before counts.
			sameWindows := seed%2 == 0
			begin := time.Duration(3+r.IntN(10)) * window
			if !sameWindows {
				begin += time.Duration(r.Int64N(int64(window)))
			}
			start := time.Now()
			began := make(chan struct{})
			go func() {
				defer close(began)
				time.Sleep(begin)
				announce.setProviding(true)
			}()

			// never at the end of a window, so its bytes are in one of the two
			time.Sleep(37 * time.Microsecond)
			// a third of the connections stay well under the threshold, and a
			// third only just
			allFactors := []float64{0, 0, 0, 0.3, 0.7, 0.95, 1.02, 2, 6}
			phaseFactors := allFactors[:[]int{5, 6, len(allFactors)}[r.IntN(3)]]
			factors := [2]float64{}
			phaseStepCount := 0
			tested, busyBefore := false, false
			for time.Since(start) < begin+6*window {
				if phaseStepCount == 0 {
					phaseStepCount = 1 + r.IntN(200)
					for i := range factors {
						factors[i] = phaseFactors[r.IntN(len(phaseFactors))]
					}
				}
				phaseStepCount -= 1
				if sameWindows || time.Since(start) < begin {
					stepByteCount := float64(announce.settings.SyntheticSpeedBytesPerSecond) * stepDuration.Seconds()
					for _, connection := range []*ConnectionAnnounce{sampled, announce} {
						connection.SendMessage(model.ByteCount(factors[0] * stepByteCount))
						connection.ReceiveMessage(model.ByteCount(factors[1] * stepByteCount))
					}
				}
				if startsSyntheticSpeed(announce) {
					tested = true
					if !startsSyntheticSpeed(sampled) {
						t.Fatalf("seed %d: %s in, a client that began to provide after %s is tested, though its connection had shown its speed", seed, time.Since(start), begin)
					}
				}
				if time.Since(start) < begin {
					busyBefore = !startsSyntheticSpeed(sampled)
				}
				time.Sleep(stepDuration)
			}
			<-began
			if tested {
				testedCount += 1
			} else if startsSyntheticSpeed(sampled) {
				fewerCount += 1
			}
			if busyBefore {
				busyBeforeCount += 1
			}
		})
	}
	t.Logf("%d connections tested, %d busy before they provided, %d not tested though the other was", testedCount, busyBeforeCount, fewerCount)
	if testedCount < 5 || busyBeforeCount < 5 {
		t.Fatalf("the traffic shows nothing: %d connections tested, %d busy before they provided", testedCount, busyBeforeCount)
	}
}
