package connect

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A resident without a stream holds no timer for its stream authorizations. One
// that gets a stream publishes it at once and again at each of the resident's
// own 30 s steps, and when the stream leaves the list the timer goes with it.
// Either way the first list is answered with a reset at once.
func TestResidentStreamAuthorizationTimerRunsOnlyWithStreams(t *testing.T) {
	useStreamRecords(t)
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
		// the resident's steps fall between two ticks of the sweep
		time.Sleep(43 * time.Millisecond)
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		start := time.Now()
		requireArmed("before the first list", 0)
		worker.list()
		if frames := worker.sentFrames(); len(frames) != 1 || frames[0].text != "reset []" || !frames[0].time.Equal(start) {
			t.Fatalf("an empty first list sent %v, want a reset at once", frames)
		}
		time.Sleep(5 * time.Minute)
		requireArmed("five minutes with an empty list", 0)

		stream, second := newStreamRecordFixture(), newStreamRecordFixture()
		worker.records.setLive(stream)
		worker.records.setLive(second)
		listed := 5*time.Minute + 17*time.Second
		time.Sleep(time.Until(start.Add(listed)))
		worker.list(stream)
		requireArmed("a listed stream", 1)
		requireStreamReads(t, sweep, worker, "the stream just listed", stream, start, listed)

		// another stream neither moves the steps nor adds a timer
		secondListed := listed + 25*time.Second
		time.Sleep(time.Until(start.Add(secondListed)))
		worker.list(stream, second)
		requireArmed("two listed streams", 1)
		gone := 8 * time.Minute
		time.Sleep(time.Until(start.Add(gone - time.Second)))
		synctest.Wait()
		ticks := streamAuthorizationTicks(listed, gone-time.Second)
		if len(ticks) < 3 || ticks[0]-listed != 13*time.Second {
			t.Fatalf("the steps %v do not show the resident's rhythm", ticks)
		}
		reads := append([]time.Duration{listed, secondListed}, ticks...)
		slices.Sort(reads)
		requireStreamReads(t, sweep, worker, "the listed stream", stream, start, reads...)

		// one step before the next publication
		worker.list()
		requireArmed("an empty list again", 0)
		closes := 0
		for _, frame := range worker.sentFrames() {
			if strings.HasPrefix(frame.text, "close ") {
				closes += 1
			}
		}
		if closes != 2 {
			t.Fatalf("%d streams closed as the list emptied, want 2", closes)
		}
		time.Sleep(2 * time.Minute)
		requireArmed("two minutes with an empty list", 0)
		requireStreamReads(t, sweep, worker, "the stream off the list", stream, start, reads...)

		// the timer is armed again for the next stream, on the same steps
		relisted := 10*time.Minute + 4*time.Second
		time.Sleep(time.Until(start.Add(relisted)))
		worker.list(stream)
		requireArmed("a stream listed again", 1)
		time.Sleep(time.Minute)
		synctest.Wait()
		reads = append(append(reads, relisted), streamAuthorizationTicks(relisted, relisted+time.Minute)...)
		requireStreamReads(t, sweep, worker, "the stream listed again", stream, start, reads...)

		worker.stop()
		requireArmed("after the resident ended", 0)
	})
}

// A pass that outlasts the interval, because the reads get no reply, is
// followed by the next one at once and then at the next step, as when a ticker
// drove the passes.
func TestResidentStreamAuthorizationPassLongerThanTheInterval(t *testing.T) {
	useStreamRecords(t)
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		// 2 s to give up on each: a pass takes 34 s
		const stuckCount = 17
		live := newStreamRecordFixture()
		streams := []*streamRecordFixture{live}
		for range stuckCount {
			streams = append(streams, newStreamRecordFixture())
		}
		workers := []*streamAuthorizationWorker{
			startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), runStreamAuthorizationsBeforeMemory),
			startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations),
		}
		start := time.Now()
		for _, worker := range workers {
			defer worker.stop()
			for _, stream := range streams {
				worker.records.setLive(stream)
			}
			worker.list(live)
		}
		time.Sleep(11*time.Second + 37*time.Microsecond)
		for _, worker := range workers {
			worker.records.update(func() {
				for _, stream := range streams[1:] {
					worker.records.stuckReadStreamIds[stream.streamId] = true
				}
			})
			worker.list(streams...)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()

		// a pass reads its streams in the order of a map, so the times of all
		// the stuck streams' reads together are what two workers share
		readTimes := [2][]time.Duration{}
		for i, worker := range workers {
			for _, stream := range streams[1:] {
				for _, read := range worker.records.readTimes(stream) {
					readTimes[i] = append(readTimes[i], read.Sub(start))
				}
			}
			slices.Sort(readTimes[i])
		}
		if len(readTimes[0]) < 5*stuckCount {
			t.Fatalf("%d reads in five minutes do not show passes one after the other", len(readTimes[0]))
		}
		if !slices.Equal(readTimes[0], readTimes[1]) {
			t.Fatalf("the reads came at\n%v\nwant as with the ticker\n%v", readTimes[1], readTimes[0])
		}
	})
}
