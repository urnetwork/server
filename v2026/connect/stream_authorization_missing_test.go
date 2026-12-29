// A resident reads a listed stream with nothing stored for it once per re-read
// timeout, and removes its hop from the client's hop set.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Main 12-14 (CPUOPT20 connect 1): 13.0k of the 13.4k stream permission reads
// a second found nothing stored for the stream, and each such stream was read
// again every 30 s for as long as its hop stayed listed. A stream with nothing
// stored is now read again only at the first pass at least the re-read timeout
// after its last read. One whose records come back is allowed at that re-read.
// Live and not-bound streams are still read every 30 s, and the reads not made
// are counted.
func TestResidentReadsAStreamWithNothingStoredOncePerRereadTimeout(t *testing.T) {
	useStreamRecords(t)
	if timeout := DefaultExchangeSettings().StreamAuthorizationMissingRereadTimeout; timeout != 5*time.Minute {
		t.Fatalf("the re-read timeout is %s, want 5m", timeout)
	}
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		start := time.Now()
		// an empty first list
		worker.list()

		missing, returning, live, notBound := newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture()
		worker.records.setMissing(missing)
		worker.records.setMissing(returning)
		worker.records.setLive(live)
		worker.records.setNotBound(notBound)

		rememberedBefore := testutil.ToFloat64(streamAuthorizationsRemembered)
		const listed, back, end = 5 * time.Second, 100 * time.Second, 701 * time.Second
		time.Sleep(listed)
		worker.list(missing, returning, live, notBound)
		time.Sleep(back - listed)
		// as if Redis had lost a live stream's records and its next
		// publication had stored them again
		worker.records.setLive(returning)
		time.Sleep(end - back)
		synctest.Wait()

		ticks := streamAuthorizationTicks(listed, end)
		always := append([]time.Duration{listed}, ticks...)
		// the ticks at 300 s and 600 s come less than 5 minutes after the
		// reads at 5 s and 330 s
		requireStreamReads(t, sweep, worker, "the stream with nothing stored", missing, start, listed, 330*time.Second, 630*time.Second)
		returned := streamAuthorizationTicks(300*time.Second, end)
		requireStreamReads(t, sweep, worker, "the stream whose records came back", returning, start, append([]time.Duration{listed}, returned...)...)
		requireStreamReads(t, sweep, worker, "the live stream", live, start, always...)
		requireStreamReads(t, sweep, worker, "the stream not bound", notBound, start, always...)

		if texts := streamFrameTexts(worker, missing); len(texts) != 0 {
			t.Errorf("the stream with nothing stored sent %v", texts)
		}
		texts := streamFrameTexts(worker, returning)
		if len(texts) != len(returned) || slices.ContainsFunc(texts, func(text string) bool { return text != "open" }) {
			t.Errorf("the stream whose records came back sent %v, want %d opens", texts, len(returned))
		}
		// every tick but the two re-reads skips the stream with nothing
		// stored, and every tick before the re-read at 330 s the other
		want := len(ticks) - 2 + len(streamAuthorizationTicks(listed, 300*time.Second))
		if remembered := testutil.ToFloat64(streamAuthorizationsRemembered) - rememberedBefore; remembered != float64(want) {
			t.Errorf("%v reads counted as remembered, want %d", remembered, want)
		}
	})
}

// A read that finds nothing stored for a listed stream removes the stream's hop
// from the client's hop set, which takes it off the list
// (model.RemoveLapsedStreamHop). No other answer removes a hop, a failed read
// included. Off the list, the stream is neither read nor removed again.
func TestResidentRemovesTheHopOfAStreamWithNothingStored(t *testing.T) {
	useStreamRecords(t)
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		start := time.Now()
		// an empty first list, so the failing reads do not hold it back
		worker.list()

		missing, live, notBound, withdrawn := newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture()
		fenceOnly, lapsing, failing := newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture()
		worker.records.setMissing(missing)
		worker.records.setLive(live)
		worker.records.setNotBound(notBound)
		worker.records.setWithdrawn(withdrawn)
		worker.records.setFenceOnly(fenceOnly)
		worker.records.setLive(lapsing)
		worker.records.setMissing(failing)
		worker.records.update(func() { worker.records.failedReadStreamIds[failing.streamId] = true })
		others := []*streamRecordFixture{live, notBound, withdrawn, fenceOnly, lapsing, failing}

		const listed, unlisted = 5 * time.Second, 400 * time.Second
		time.Sleep(listed)
		worker.list(append([]*streamRecordFixture{missing}, others...)...)
		time.Sleep(75*time.Second - listed)
		worker.records.disconnect(lapsing)
		time.Sleep(unlisted - 75*time.Second)
		synctest.Wait()

		reads := worker.records.readTimes(missing)
		if len(reads) != 2 {
			t.Fatalf("the stream with nothing stored was read %d times, want 2", len(reads))
		}
		if removals := worker.hopRemovalTimes(missing); !slices.EqualFunc(removals, reads, time.Time.Equal) {
			t.Fatalf("the stream with nothing stored lost its hop at %v, want at its reads %v", removals, reads)
		}
		for _, stream := range others {
			if removals := worker.hopRemovalTimes(stream); len(removals) != 0 {
				t.Errorf("a stream with something stored, or whose reads fail, lost its hop at %v", removals)
			}
		}

		// the hop set's listener lists the client's streams without it
		worker.list(others...)
		time.Sleep(time.Hour)
		synctest.Wait()
		requireStreamReads(t, sweep, worker, "the stream off the list", missing, start, reads[0].Sub(start), reads[1].Sub(start))
		if removals := worker.hopRemovalTimes(missing); len(removals) != 2 {
			t.Fatalf("the stream off the list lost its hop %d times, want 2", len(removals))
		}
	})
}
