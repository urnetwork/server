// A resident reads a withdrawn stream once while it is listed, and sends
// exactly what it sent when it read it every 30 s.
package connect

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// runStreamAuthorizations before residents remembered withdrawn streams, kept
// word for word: it reads every stream of the list on every pass.
func runStreamAuthorizationsBeforeMemory(self *Resident, snapshots <-chan []model.StreamHop) {
	ticker := self.timerSweep().NewTicker(streamAuthorizationRepublishInterval)
	defer ticker.Stop()
	hops := map[server.Id]model.StreamHop{}
	sent := map[server.Id]model.StreamAuthorization{}
	haveSnapshot := false
	initialized := false
	publish := func() {
		if !haveSnapshot {
			return
		}
		initialStreams := []*protocol.StreamOpen{}
		initialGrants := map[server.Id]model.StreamAuthorization{}
		for id, hop := range hops {
			if self.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(self.ctx, 2*time.Second)
			grant, err := model.AuthorizeStream(ctx, id, server.NowUtc())
			cancel()
			if err != nil {
				if !initialized {
					return
				}
				continue
			} // receiver timers enforce dependency failure
			if !grant.Allowed {
				if old, ok := sent[id]; ok {
					self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamAuthorization{StreamId: id.Bytes(), AuthorizationGeneration: old.Generation.Bytes(), Retired: true}))
					delete(sent, id)
				}
				continue
			}
			open := streamHopToProtocol(hop)
			open.PathHasIntermediaries = &grant.HasIntermediaries
			if !grant.Legacy {
				open.AuthorizationGeneration = grant.Generation.Bytes()
				open.AuthorizationLeaseMillis = grant.LeaseMillis
				open.AuthorizationDeadlineUnixMillis = grant.DeadlineUnixMillis
			}
			if initialized {
				self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(open))
				sent[id] = grant
			} else {
				initialStreams = append(initialStreams, open)
				initialGrants[id] = grant
			}
		}
		if !initialized {
			self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamReset{Streams: initialStreams}))
			sent = initialGrants
			initialized = true
		}
	}
	for {
		select {
		case <-self.ctx.Done():
			return
		case snapshot, ok := <-snapshots:
			if !ok {
				return
			}
			haveSnapshot = true
			next := map[server.Id]model.StreamHop{}
			for _, hop := range snapshot {
				next[hop.StreamId()] = hop
			}
			for id, old := range sent {
				if _, ok := next[id]; !ok {
					self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamClose{StreamId: id.Bytes(), AuthorizationGeneration: old.Generation.Bytes()}))
					delete(sent, id)
				}
			}
			hops = next
			publish()
		case <-ticker.C:
			publish()
		}
	}
}

// The reads of a stream came at these times after start, each at most one
// sweep tick late.
func requireStreamReads(t *testing.T, sweep *bubbleTimerSweep, worker *streamAuthorizationWorker, name string, stream *streamRecordFixture, start time.Time, after ...time.Duration) {
	t.Helper()
	reads := worker.records.readTimes(stream)
	if len(reads) != len(after) {
		t.Fatalf("%s was read %d times, want %d", name, len(reads), len(after))
	}
	for i, read := range reads {
		if late := read.Sub(start.Add(after[i])); late < 0 || sweep.sweep.Tick() <= late {
			t.Fatalf("read %d of %s came at %s, want %s", i, name, read.Sub(start), after[i])
		}
	}
}

// The times of the worker's ticks in (from, to].
func streamAuthorizationTicks(from time.Duration, to time.Duration) (ticks []time.Duration) {
	for tick := streamAuthorizationRepublishInterval; tick <= to; tick += streamAuthorizationRepublishInterval {
		if from < tick {
			ticks = append(ticks, tick)
		}
	}
	return
}

// The text of the frames sent about a stream.
func streamFrameTexts(worker *streamAuthorizationWorker, stream *streamRecordFixture) (texts []string) {
	for _, frame := range worker.sentFrames() {
		for _, kind := range []string{"open", "close", "authorization"} {
			prefix := fmt.Sprintf("%s %x ", kind, stream.streamId.Bytes())
			if len(prefix) <= len(frame.text) && frame.text[:len(prefix)] == prefix {
				texts = append(texts, kind)
			}
		}
	}
	return
}

// A withdrawn stream is read once, whether the read finds it withdrawn or
// withdraws it. One with nothing stored is read once per re-read timeout. One
// not bound yet, one whose reads fail and a live one are read every 30 s. The
// reads not made are counted.
func TestResidentReadsAWithdrawnStreamOnce(t *testing.T) {
	useStreamRecords(t)
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		start := time.Now()
		// an empty first list, so the failing reads do not hold it back
		worker.list()

		withdrawn, fenceOnly, lapsing := newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture()
		notBound, missing, live, failing := newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture(), newStreamRecordFixture()
		worker.records.setWithdrawn(withdrawn)
		worker.records.setFenceOnly(fenceOnly)
		worker.records.setLive(lapsing)
		worker.records.setNotBound(notBound)
		worker.records.setMissing(missing)
		worker.records.setLive(live)
		worker.records.setWithdrawn(failing)
		worker.records.update(func() { worker.records.failedReadStreamIds[failing.streamId] = true })
		streams := []*streamRecordFixture{withdrawn, fenceOnly, lapsing, notBound, missing, live, failing}

		rememberedBefore := testutil.ToFloat64(streamAuthorizationsRemembered)
		const listed, lapsed, end = 5 * time.Second, 75 * time.Second, 601 * time.Second
		time.Sleep(listed)
		worker.list(streams...)
		time.Sleep(lapsed - listed)
		worker.records.disconnect(lapsing)
		time.Sleep(300*time.Second - lapsed)
		// the records run out; the answer to both is still no
		worker.records.setMissing(withdrawn)
		worker.records.setMissing(fenceOnly)
		time.Sleep(end - 300*time.Second)
		synctest.Wait()

		ticks := streamAuthorizationTicks(listed, end)
		always := append([]time.Duration{listed}, ticks...)
		requireStreamReads(t, sweep, worker, "the withdrawn stream", withdrawn, start, listed)
		requireStreamReads(t, sweep, worker, "the stream with only a fence", fenceOnly, start, listed)
		requireStreamReads(t, sweep, worker, "the stream that lapsed", lapsing, start, listed, 30*time.Second, 60*time.Second, 90*time.Second)
		requireStreamReads(t, sweep, worker, "the stream not bound", notBound, start, always...)
		requireStreamReads(t, sweep, worker, "the stream with nothing stored", missing, start, listed, 330*time.Second)
		requireStreamReads(t, sweep, worker, "the live stream", live, start, always...)
		requireStreamReads(t, sweep, worker, "the stream whose reads fail", failing, start, always...)

		if texts := streamFrameTexts(worker, lapsing); !slices.Equal(texts, []string{"open", "open", "open", "authorization"}) {
			t.Errorf("the stream that lapsed sent %v", texts)
		}
		if texts := streamFrameTexts(worker, live); len(texts) != len(always) {
			t.Errorf("the live stream sent %d frames, want %d", len(texts), len(always))
		}
		for _, stream := range []*streamRecordFixture{withdrawn, fenceOnly, notBound, missing, failing} {
			if texts := streamFrameTexts(worker, stream); len(texts) != 0 {
				t.Errorf("a stream that was never allowed sent %v", texts)
			}
		}
		// each tick after a stream's first withdrawn answer skips it, and each
		// tick but the re-read skips the stream with nothing stored
		want := 2*len(ticks) + len(streamAuthorizationTicks(90*time.Second, end)) + len(ticks) - 1
		if remembered := testutil.ToFloat64(streamAuthorizationsRemembered) - rememberedBefore; remembered != float64(want) {
			t.Errorf("%v reads counted as remembered, want %d", remembered, want)
		}
	})
}

// A stream that left the list is read again when it comes back, and a change
// of the list around it is not a reason to read it. While it is listed the
// answer holds, even if its records are replaced.
func TestResidentReadsAWithdrawnStreamAgainAfterItLeftTheList(t *testing.T) {
	useStreamRecords(t)
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		start := time.Now()
		stream, other := newStreamRecordFixture(), newStreamRecordFixture()
		worker.records.setWithdrawn(stream)
		worker.records.setLive(other)
		at := func(after time.Duration) {
			time.Sleep(time.Until(start.Add(after)))
			synctest.Wait()
		}

		worker.list(stream)
		at(10 * time.Second)
		worker.list(stream, other)
		at(70 * time.Second)
		worker.list(stream)
		at(100 * time.Second)
		requireStreamReads(t, sweep, worker, "the listed stream", stream, start, 0)

		worker.list(other)
		at(130 * time.Second)
		worker.list(other, stream)
		at(160 * time.Second)
		requireStreamReads(t, sweep, worker, "the stream that came back", stream, start, 0, 130*time.Second)

		// as if the fence had ended and the stream had been bound again
		worker.records.setLive(stream)
		at(220 * time.Second)
		requireStreamReads(t, sweep, worker, "the stream still listed", stream, start, 0, 130*time.Second)
		if texts := streamFrameTexts(worker, stream); len(texts) != 0 {
			t.Fatalf("a withdrawn stream that never left the list sent %v", texts)
		}

		worker.list()
		at(230 * time.Second)
		worker.list(stream)
		at(301 * time.Second)
		requireStreamReads(t, sweep, worker, "the stream that came back allowed", stream, start, 0, 130*time.Second, 230*time.Second,
			240*time.Second, 270*time.Second, 300*time.Second)
		if texts := streamFrameTexts(worker, stream); !slices.Equal(texts, []string{"open", "open", "open", "open"}) {
			t.Fatalf("the stream that came back allowed sent %v", texts)
		}
	})
}

// A read that fails is not an answer, so it is not remembered as withdrawn:
// not one that gets an error, not one that gets no reply within its 2 s, and
// not one whose withdrawal cannot be written.
func TestResidentRemembersNoFailedRead(t *testing.T) {
	useStreamRecords(t)
	for _, test := range []struct {
		name  string
		setUp func(*streamReaderRecords, *streamRecordFixture)
		fail  func(*streamReaderRecords, *streamRecordFixture) map[server.Id]bool
		// what the resident tells its client, once the read succeeds
		texts []string
	}{
		{
			name:  "an error",
			setUp: (*streamReaderRecords).setWithdrawn,
			fail: func(records *streamReaderRecords, _ *streamRecordFixture) map[server.Id]bool {
				return records.failedReadStreamIds
			},
		},
		{
			name:  "no reply",
			setUp: (*streamReaderRecords).setWithdrawn,
			fail: func(records *streamReaderRecords, _ *streamRecordFixture) map[server.Id]bool {
				return records.stuckReadStreamIds
			},
		},
		{
			name: "a withdrawal that cannot be written",
			setUp: func(records *streamReaderRecords, stream *streamRecordFixture) {
				records.setLive(stream)
				records.disconnect(stream)
			},
			fail: func(records *streamReaderRecords, _ *streamRecordFixture) map[server.Id]bool {
				return records.failedRetireStreamIds
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sweep := newBubbleTimerSweep()
				defer sweep.close()
				worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
				defer worker.stop()
				start := time.Now()
				stream := newStreamRecordFixture()
				// the stream is allowed first, so its withdrawal is told once
				worker.records.setLive(stream)
				worker.list(stream)
				time.Sleep(10 * time.Second)
				test.setUp(worker.records, stream)
				failing := test.fail(worker.records, stream)
				worker.records.update(func() { failing[stream.streamId] = true })
				time.Sleep(90 * time.Second)
				worker.records.update(func() { delete(failing, stream.streamId) })
				if texts := streamFrameTexts(worker, stream); len(texts) != 0 {
					t.Errorf("a read that failed sent %v", texts)
				}
				time.Sleep(200 * time.Second)
				synctest.Wait()
				requireStreamReads(t, sweep, worker, "the stream", stream, start, 0, 30*time.Second, 60*time.Second, 90*time.Second, 120*time.Second)
				if texts := streamFrameTexts(worker, stream); !slices.Equal(texts, []string{"authorization"}) {
					t.Errorf("the withdrawn stream sent %v", texts)
				}
			})
		})
	}
}

// A first list that a failed read holds back is read again in full, withdrawn
// streams and streams with nothing stored included, and the reset goes out on
// the same tick as before. The list has many of them, so the worker, which
// visits it in the order of a map, reads some of them before the failure.
func TestResidentReadsAFirstListAgainInFull(t *testing.T) {
	useStreamRecords(t)
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		worker := startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations)
		defer worker.stop()
		start := time.Now()
		live, failing, withdrawn := newStreamRecordFixture(), newStreamRecordFixture(), []*streamRecordFixture{}
		worker.records.setLive(live)
		worker.records.setLive(failing)
		worker.records.update(func() { worker.records.failedReadStreamIds[failing.streamId] = true })
		// withdrawn streams and streams with nothing stored
		for i := range 40 {
			stream := newStreamRecordFixture()
			if i%2 == 0 {
				worker.records.setWithdrawn(stream)
			} else {
				worker.records.setMissing(stream)
			}
			withdrawn = append(withdrawn, stream)
		}
		worker.list(append([]*streamRecordFixture{live, failing}, withdrawn...)...)
		time.Sleep(75 * time.Second)
		if frames := worker.sentFrames(); len(frames) != 0 {
			t.Fatalf("a list that a read held back sent %v", frames)
		}
		heldBackReads := 0
		for _, stream := range withdrawn {
			heldBackReads += len(worker.records.readTimes(stream))
		}
		if heldBackReads == 0 {
			t.Fatal("no remembered stream was read before the failure")
		}
		worker.records.update(func() { delete(worker.records.failedReadStreamIds, failing.streamId) })
		time.Sleep(225 * time.Second)
		synctest.Wait()

		frames := worker.sentFrames()
		if len(frames) == 0 || !frames[0].time.Equal(sweep.fireTime(start.Add(90*time.Second))) || frames[0].text[:5] != "reset" {
			t.Fatalf("the first list's reset is %v", frames)
		}
		fromReset := func(stream *streamRecordFixture) []time.Time {
			return slices.DeleteFunc(worker.records.readTimes(stream), func(read time.Time) bool { return read.Before(frames[0].time) })
		}
		for _, stream := range withdrawn {
			if reads := fromReset(stream); len(reads) != 1 || !reads[0].Equal(frames[0].time) {
				t.Fatalf("from the reset at %s on a remembered stream was read at %v", frames[0].time, reads)
			}
		}
		if reads := fromReset(live); len(reads) < 7 {
			t.Fatalf("from the reset on the live stream was read %d times", len(reads))
		}
	})
}

// Residents of many clients read the same streams at the same instants, and
// each remembers for itself.
func TestResidentsRememberWithdrawnStreamsConcurrently(t *testing.T) {
	useStreamRecords(t)
	synctest.Test(t, func(t *testing.T) {
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		const residentCount = 12
		records := newStreamReaderRecords()
		withdrawn, lapsing, live := []*streamRecordFixture{}, []*streamRecordFixture{}, []*streamRecordFixture{}
		for range 6 {
			withdrawn = append(withdrawn, newStreamRecordFixture())
			lapsing = append(lapsing, newStreamRecordFixture())
			live = append(live, newStreamRecordFixture())
		}
		for i := range withdrawn {
			records.setWithdrawn(withdrawn[i])
			records.setLive(lapsing[i])
			records.setLive(live[i])
		}
		all := slices.Concat(withdrawn, lapsing, live)
		workers := []*streamAuthorizationWorker{}
		for range residentCount {
			worker := startStreamAuthorizationWorker(t, sweep, records, (*Resident).runStreamAuthorizations)
			defer worker.stop()
			workers = append(workers, worker)
		}
		var waits sync.WaitGroup
		for _, worker := range workers {
			waits.Go(func() {
				snapshot := []model.StreamHop{}
				for _, stream := range all {
					snapshot = append(snapshot, stream.hop())
				}
				// the same list again and again, as a resynchronized listener sends it
				for range 5 {
					worker.snapshots <- snapshot
					time.Sleep(7 * time.Second)
				}
			})
		}
		waits.Wait()
		for _, stream := range lapsing {
			records.disconnect(stream)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()

		// lists at 0, 7, 14, 21 and 28 s, ticks at 30 s, 60 s, ...: the lapse is
		// at 35 s, so the read at 60 s withdraws the stream
		for i := range withdrawn {
			if count := len(records.readTimes(withdrawn[i])); count != residentCount {
				t.Errorf("a withdrawn stream was read %d times by %d residents", count, residentCount)
			}
			if count := len(records.readTimes(lapsing[i])); count != 7*residentCount {
				t.Errorf("a stream that lapsed was read %d times, want %d", count, 7*residentCount)
			}
			if count := len(records.readTimes(live[i])); count != 16*residentCount {
				t.Errorf("a live stream was read %d times, want %d", count, 16*residentCount)
			}
		}
	})
}

// What both workers of a generated run are told, on the same instants.
type streamAuthorizationRun struct {
	workers []*streamAuthorizationWorker
}

func (self *streamAuthorizationRun) each(run func(*streamAuthorizationWorker)) {
	for _, worker := range self.workers {
		run(worker)
	}
}

// The worker sends exactly the frames it sent before it remembered withdrawn
// streams and streams with nothing stored, at the same times, over generated
// lists, records and failures. A stream stays withdrawn while it is listed, as
// its fence makes it (TestWithdrawnStreamStaysWithdrawnUntilItsRecordsAreGone
// in model), and one with nothing stored stays so, as a lapsed stream is never
// published again; once it left the list anything may be stored for it. Every
// read it makes, the old worker made at the same time.
func TestResidentWithdrawnMemoryChangesNoFrame(t *testing.T) {
	useStreamRecords(t)
	readCounts, frameCount := [2]int{}, 0
	for seed := range uint64(120) {
		synctest.Test(t, func(t *testing.T) {
			// deterministic so a failing run reproduces; never shapes traffic
			r := rand.New(rand.NewPCG(seed, 1204))
			sweep := newBubbleTimerSweep()
			defer sweep.close()
			run := &streamAuthorizationRun{workers: []*streamAuthorizationWorker{
				startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), runStreamAuthorizationsBeforeMemory),
				startStreamAuthorizationWorker(t, sweep, newStreamReaderRecords(), (*Resident).runStreamAuthorizations),
			}}
			defer run.each(func(worker *streamAuthorizationWorker) { worker.stop() })
			streams := []*streamRecordFixture{}
			for range 1 + r.IntN(5) {
				streams = append(streams, newStreamRecordFixture())
			}
			// the streams whose records say withdrawn or nothing stored, or will
			// once they are read, and the listed ones that were among them
			// since they were listed: no other answer can come
			isListed, closed, final := map[*streamRecordFixture]bool{}, map[*streamRecordFixture]bool{}, map[*streamRecordFixture]bool{}
			// each stream starts published, live or not bound yet: one with
			// nothing stored would be a lapsed stream
			for _, stream := range streams {
				live := r.IntN(2) == 0
				run.each(func(worker *streamAuthorizationWorker) {
					if live {
						worker.records.setLive(stream)
					} else {
						worker.records.setNotBound(stream)
					}
				})
			}
			steps := []string{}
			for range 60 {
				// never on a tick, so the order of a step and a pass is the same
				time.Sleep(time.Duration(1+r.IntN(200))*100*time.Millisecond + 37*time.Microsecond)
				stream := streams[r.IntN(len(streams))]
				step := ""
				switch choice := r.IntN(16); {
				case choice < 3:
					listed := []*streamRecordFixture{}
					for _, candidate := range streams {
						isListed[candidate] = r.IntN(10) < 7
						if isListed[candidate] {
							listed = append(listed, candidate)
						}
						final[candidate] = isListed[candidate] && (final[candidate] || closed[candidate])
					}
					step = fmt.Sprintf("list %d", len(listed))
					run.each(func(worker *streamAuthorizationWorker) { worker.list(listed...) })
				case choice < 6:
					step = "fail or recover"
					fails, withdrawalFails := r.IntN(3) == 0, r.IntN(3) == 0
					run.each(func(worker *streamAuthorizationWorker) {
						worker.records.update(func() {
							worker.records.failedReadStreamIds[stream.streamId] = fails
							worker.records.failedRetireStreamIds[stream.streamId] = withdrawalFails
						})
					})
				case final[stream] || choice < 7:
					// nothing stored is final too: a lapsed stream is never
					// published again (model.RemoveLapsedStreamHop)
					step = "missing"
					closed[stream], final[stream] = true, isListed[stream]
					run.each(func(worker *streamAuthorizationWorker) { worker.records.setMissing(stream) })
				case choice < 8:
					step = "not bound"
					closed[stream] = false
					run.each(func(worker *streamAuthorizationWorker) { worker.records.setNotBound(stream) })
				case choice < 12:
					step = "live"
					closed[stream] = false
					run.each(func(worker *streamAuthorizationWorker) { worker.records.setLive(stream) })
				case choice < 14:
					step = "lapse"
					closed[stream], final[stream] = true, isListed[stream]
					run.each(func(worker *streamAuthorizationWorker) {
						worker.records.setLive(stream)
						worker.records.disconnect(stream)
					})
				case choice < 15:
					step = "withdrawn"
					closed[stream], final[stream] = true, isListed[stream]
					run.each(func(worker *streamAuthorizationWorker) { worker.records.setWithdrawn(stream) })
				default:
					step = "fence only"
					closed[stream], final[stream] = true, isListed[stream]
					run.each(func(worker *streamAuthorizationWorker) { worker.records.setFenceOnly(stream) })
				}
				steps = append(steps, step)
			}
			time.Sleep(2 * time.Minute)
			synctest.Wait()

			before := sortStreamAuthorizationFrames(run.workers[0].sentFrames())
			after := sortStreamAuthorizationFrames(run.workers[1].sentFrames())
			if !slices.Equal(before, after) {
				t.Fatalf("seed %d: the frames changed\nbefore %v\nafter  %v\nsteps  %v", seed, before, after, steps)
			}
			frameCount += len(before)
			if len(before) == 0 {
				return
			}
			// a first list that a failure held back visits its streams in the
			// order of a map and stops at the failure, so only the reads from
			// the reset on can be compared
			reset := before[0].time
			for _, stream := range streams {
				beforeReads := slices.DeleteFunc(run.workers[0].records.readTimes(stream), func(read time.Time) bool { return read.Before(reset) })
				afterReads := slices.DeleteFunc(run.workers[1].records.readTimes(stream), func(read time.Time) bool { return read.Before(reset) })
				for _, read := range afterReads {
					if !slices.ContainsFunc(beforeReads, read.Equal) {
						t.Fatalf("seed %d: a read at %s that was not made before: %v", seed, read, steps)
					}
				}
				readCounts[0] += len(beforeReads)
				readCounts[1] += len(afterReads)
			}
		})
	}
	t.Logf("%d frames, the same; %d reads before, %d after", frameCount, readCounts[0], readCounts[1])
	if frameCount < 1000 || readCounts[0] <= readCounts[1] {
		t.Fatalf("the runs sent %d frames and made %d reads before, %d after", frameCount, readCounts[0], readCounts[1])
	}
}

// One pass over a list of withdrawn streams, as a busy provider has: before, it
// read each of them; now it reads none. The records are in memory, so a read
// here costs what the process does for it and nothing of the network.
func BenchmarkResidentWithdrawnStreamsPass(b *testing.B) {
	useStreamRecords(b)
	for _, test := range []struct {
		name string
		run  func(*Resident, <-chan []model.StreamHop)
	}{
		{"before", runStreamAuthorizationsBeforeMemory},
		{"after", (*Resident).runStreamAuthorizations},
	} {
		b.Run(test.name, func(b *testing.B) {
			sweep := newBubbleTimerSweep()
			defer sweep.close()
			worker := startStreamAuthorizationWorker(b, sweep, newStreamReaderRecords(), test.run)
			defer worker.stop()
			snapshot := []model.StreamHop{}
			for range 190 {
				stream := newStreamRecordFixture()
				worker.records.setWithdrawn(stream)
				snapshot = append(snapshot, stream.hop())
			}
			// the first list is read in full by both
			worker.snapshots <- snapshot
			worker.snapshots <- snapshot
			b.ReportAllocs()
			for b.Loop() {
				worker.snapshots <- snapshot
			}
		})
	}
}

// Counts the reads of one stream's records in the local test Redis.
type streamRecordReadCounter struct {
	key   string
	reads atomic.Int64
}

func (self *streamRecordReadCounter) DialHook(next redis.DialHook) redis.DialHook { return next }

func (self *streamRecordReadCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (self *streamRecordReadCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "mget" && 1 < len(cmd.Args()) && cmd.Args()[1] == self.key {
			self.reads.Add(1)
		}
		return next(ctx, cmd)
	}
}

// The same over the real records: the read that withdraws the stream is the
// resident's last one, and another resident of the client reads it for itself.
func TestResidentReadsAWithdrawnStreamOnceInRedis(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientId, peerId, generation := server.NewId(), server.NewId(), server.NewId()
		for id, connectionGeneration := range map[server.Id]server.Id{clientId: server.NewId(), peerId: generation} {
			credential := session.NewByJwt(server.NewId(), server.NewId(), "synthetic-stream", false, false).Client(server.NewId(), id)
			server.Raise(session.PublishConnectionAuthority(ctx, credential, connectionGeneration, 1, server.NowUtc().Add(time.Minute), time.Time{}))
		}
		streamId := model.AddToStream(ctx, server.NewId(), clientId, peerId, nil)
		hop := model.NewStreamHop(nil, &peerId, streamId)
		counter := &streamRecordReadCounter{key: streamRecordKey(streamId, "b")}
		server.Raise(server.RedisAuth(ctx, func(_ context.Context, r server.RedisClient) error {
			r.AddHook(counter)
			return nil
		}))

		fixture := newStreamAuthorizationResetFixture(t, clientId)
		if reset, ok := fixture.publish(t, []model.StreamHop{hop}).(*protocol.StreamReset); !ok || len(reset.Streams) != 1 {
			t.Fatal("the live stream was not in the first list")
		}
		next := func() {
			select {
			case fixture.snapshots <- []model.StreamHop{hop}:
			case <-fixture.ctx.Done():
				t.Fatal("the worker did not take a list")
			}
		}
		server.Raise(session.RetireConnectionAuthority(ctx, peerId, generation))
		// the second list is taken after the first is dealt with
		next()
		next()
		readsAtWithdrawal := counter.reads.Load()
		for range 5 {
			next()
		}
		if reads := counter.reads.Load(); reads != readsAtWithdrawal {
			t.Fatalf("the withdrawn stream was read %d times again", reads-readsAtWithdrawal)
		}

		other := newStreamAuthorizationResetFixture(t, clientId)
		if reset, ok := other.publish(t, []model.StreamHop{hop}).(*protocol.StreamReset); !ok || len(reset.Streams) != 0 {
			t.Fatal("another resident listed the withdrawn stream")
		}
		if reads := counter.reads.Load(); reads != readsAtWithdrawal+1 {
			t.Fatalf("another resident read the withdrawn stream %d times", reads-readsAtWithdrawal)
		}
	})
}
