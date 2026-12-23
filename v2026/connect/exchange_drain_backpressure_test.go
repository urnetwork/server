package connect

// The back-pressure on a drain's broadcast (DrainDbWaitPauseThreshold): while
// the fleet's Postgres pool acquire wait reads high, a draining process sends
// no migrate frames, and when it falls the frames resume at the drain's pace,
// within the drain's own bound. Without Redis and PostgreSQL: the fleet's
// reading and the broadcast's send are the tests' own, and the tests run in a
// testing/synctest bubble, whose clock moves only when every goroutine waits.
//
// On 2026-12-21 blocks g2 and g4 drained onto a database at 0.85-0.90 CPU
// busy. Their migrations' reconnects took it to 0.94-0.97, the other connect
// processes' pools queued (median acquire wait 100-460 ms against 2-9 ms in
// ordinary hours), and the api's p95 sat at 2-5 s for about five minutes a
// block while the drains kept migrating. The draining processes' own pools
// read 0-22 ms throughout, as their residents left.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The fleet's pool acquire wait while a drain stalls the database, and in an
// ordinary hour (2026-12-21).
const (
	drainBackPressureTestHighWait = 400 * time.Millisecond
	drainBackPressureTestLowWait  = 5 * time.Millisecond
)

// A fleet reading that is high until clearTime and low from then.
func drainBackPressureTestReading(clearTime time.Time) func(context.Context) (time.Duration, bool) {
	return func(ctx context.Context) (time.Duration, bool) {
		if time.Now().Before(clearTime) {
			return drainBackPressureTestHighWait, true
		}
		return drainBackPressureTestLowWait, true
	}
}

// Broadcasts a drain's migrations to residents with the exchange's settings
// and returns the end of its window and the frames sent, every resident's.
func drainBackPressureTestBroadcast(t *testing.T, exchange *Exchange, residents []*Resident) (time.Time, []drainPaceTestFrame) {
	var lock sync.Mutex
	frames := make([]drainPaceTestFrame, 0, len(residents))
	attemptedCount, sentClientIds, migrateEndTime := exchange.broadcastResidentMigrates(
		residents,
		time.Now().Add(exchange.settings.DrainAllTimeout),
		func(resident *Resident, migrateTime time.Time, sendTimeout time.Duration) bool {
			lock.Lock()
			defer lock.Unlock()
			frames = append(frames, drainPaceTestFrame{
				sendTime:    time.Now(),
				migrateTime: migrateTime,
			})
			return true
		},
	)
	if attemptedCount != len(residents) || len(sentClientIds) != len(residents) {
		t.Fatalf("the broadcast reached %d (sent %d) of %d residents", attemptedCount, len(sentClientIds), len(residents))
	}
	for _, frame := range frames {
		if !frame.migrateTime.Before(migrateEndTime) {
			t.Fatalf("a migrate time is at or after the window's end, %s past it", frame.migrateTime.Sub(migrateEndTime))
		}
	}
	return migrateEndTime, frames
}

// The earliest frame's send time and migrate time.
func drainBackPressureTestFirst(frames []drainPaceTestFrame) (time.Time, time.Time) {
	firstSendTime := frames[0].sendTime
	firstMigrateTime := frames[0].migrateTime
	for _, frame := range frames {
		if frame.sendTime.Before(firstSendTime) {
			firstSendTime = frame.sendTime
		}
		if frame.migrateTime.Before(firstMigrateTime) {
			firstMigrateTime = frame.migrateTime
		}
	}
	return firstSendTime, firstMigrateTime
}

// The root cause of 2026-12-21: a drain kept migrating its clients while the
// database it moved them onto was saturated. While the fleet's pool acquire
// wait reads high, the drain sends no move; once it falls, the moves resume at
// the drain's pace, with no catch-up for the pause, and the window ends the
// pause later than it would have.
func TestDrainSendsNoMovesWhileTheFleetPoolWaitIsHighAndResumesAtItsPace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		exchange := &Exchange{ctx: ctx, settings: settings}
		startTime := time.Now()
		highFor := 3 * time.Minute
		exchange.SetDrainFleetPoolAcquireWait(drainBackPressureTestReading(startTime.Add(highFor)))
		residents := drainPaceTestResidents(drainPaceTestLargeResidentCount)
		window, _, _ := exchange.drainPacingFor(len(residents))

		migrateEndTime, frames := drainBackPressureTestBroadcast(t, exchange, residents)

		firstSendTime, firstMigrateTime := drainBackPressureTestFirst(frames)
		if firstSendTime.Before(startTime.Add(highFor)) {
			t.Fatalf("the drain sent a move %s into its drain, while the fleet's pool acquire wait read %s", firstSendTime.Sub(startTime), drainBackPressureTestHighWait)
		}
		// it resumes at the first reading after the wait falls
		resumeTime := startTime.Add(highFor + settings.DrainDbWaitReadInterval)
		if resumeTime.Before(firstSendTime) {
			t.Fatalf("the drain resumed %s into its drain, more than one reading after the wait fell at %s", firstSendTime.Sub(startTime), highFor)
		}
		// no move is due before the drain resumed: none is sent late to catch up
		if firstMigrateTime.Before(firstSendTime) {
			t.Fatalf("a move resumed with a migrate time %s before its send", firstSendTime.Sub(firstMigrateTime))
		}
		perSecond := settings.DrainMigratePerSecond
		if maxCount := drainPaceTestPeakSecondCount(startTime, frames); perSecond+1 < maxCount {
			t.Fatalf("the drain scheduled %d migrations in one second after its pause, more than its pace of %d a second", maxCount, perSecond)
		}
		if paused := migrateEndTime.Sub(startTime) - window; paused < highFor || highFor+settings.DrainDbWaitReadInterval < paused {
			t.Fatalf("the window ended %s later for a pause of %s", paused, highFor)
		}
	})
}

// A wait that never falls pauses the drain for at most DrainDbWaitMaxPause;
// then the moves go out at the drain's pace whatever the wait.
func TestDrainPausesAtMostItsMaxPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		exchange := &Exchange{ctx: ctx, settings: settings}
		startTime := time.Now()
		exchange.SetDrainFleetPoolAcquireWait(func(ctx context.Context) (time.Duration, bool) {
			return drainBackPressureTestHighWait, true
		})
		residents := drainPaceTestResidents(drainPaceTestLargeResidentCount)
		window, _, _ := exchange.drainPacingFor(len(residents))

		migrateEndTime, frames := drainBackPressureTestBroadcast(t, exchange, residents)

		firstSendTime, _ := drainBackPressureTestFirst(frames)
		if paused := firstSendTime.Sub(startTime); paused != settings.DrainDbWaitMaxPause {
			t.Fatalf("the drain paused %s, want its max pause %s", paused, settings.DrainDbWaitMaxPause)
		}
		if end := migrateEndTime.Sub(startTime); end != window+settings.DrainDbWaitMaxPause {
			t.Fatalf("the window ended %s into the drain, want %s", end, window+settings.DrainDbWaitMaxPause)
		}
		if maxCount := drainPaceTestPeakSecondCount(startTime, frames); settings.DrainMigratePerSecond+1 < maxCount {
			t.Fatalf("the drain scheduled %d migrations in one second after its pause, more than its pace of %d a second", maxCount, settings.DrainMigratePerSecond)
		}
	})
}

// The pauses never take a drain past its own bound: the window ends before
// the drain's deadline (DrainAllTimeout, which warp's graceful stop matches)
// leaves the last move's deadline and the straggler sweep, even when the max
// pause would reach further.
func TestDrainPausesNeverPassTheDrainBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		// a bound only a little past the paced window: 12.5 min of migrations
		// within a 15 min window bound
		settings.DrainAllTimeout = 18 * time.Minute
		exchange := &Exchange{ctx: ctx, settings: settings}
		startTime := time.Now()
		exchange.SetDrainFleetPoolAcquireWait(func(ctx context.Context) (time.Duration, bool) {
			return drainBackPressureTestHighWait, true
		})
		residents := drainPaceTestResidents(drainPaceTestThirtyThousandResidentCount)
		window, latestWindow, _ := exchange.drainPacingFor(len(residents))
		bound := settings.DrainAllTimeout - settings.MoveCompulsoryTimeout - settings.DrainStragglerSweepTimeout
		if latestWindow != bound || bound-window >= settings.DrainDbWaitMaxPause {
			t.Fatalf("the window %s may grow to %s within the bound %s; the test wants the bound to be reached first", window, latestWindow, bound)
		}

		migrateEndTime, frames := drainBackPressureTestBroadcast(t, exchange, residents)

		if end := migrateEndTime.Sub(startTime); end != bound {
			t.Fatalf("the window ended %s into the drain, want the bound %s", end, bound)
		}
		lastEviction := migrateEndTime.Sub(startTime) + settings.MoveCompulsoryTimeout + settings.DrainStragglerSweepTimeout
		if settings.DrainAllTimeout < lastEviction {
			t.Fatalf("the drain's last eviction at %s comes after its deadline %s", lastEviction, settings.DrainAllTimeout)
		}
		firstSendTime, _ := drainBackPressureTestFirst(frames)
		if paused := firstSendTime.Sub(startTime); paused != bound-window {
			t.Fatalf("the drain paused %s, want the %s left within its bound", paused, bound-window)
		}
	})
}

// A reading that cannot be made, or that raises, does not pause the drain:
// its clients must still leave.
func TestDrainDoesNotPauseWithoutAFleetReading(t *testing.T) {
	readings := []func(context.Context) (time.Duration, bool){
		func(ctx context.Context) (time.Duration, bool) {
			return 0, false
		},
		func(ctx context.Context) (time.Duration, bool) {
			panic(errors.New("connect load read failed"))
		},
	}
	for _, reading := range readings {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			settings := DefaultExchangeSettings()
			exchange := &Exchange{ctx: ctx, settings: settings}
			startTime := time.Now()
			exchange.SetDrainFleetPoolAcquireWait(reading)
			residents := drainPaceTestResidents(2000)
			window, _, _ := exchange.drainPacingFor(len(residents))

			migrateEndTime, frames := drainBackPressureTestBroadcast(t, exchange, residents)

			if firstSendTime, _ := drainBackPressureTestFirst(frames); !firstSendTime.Equal(startTime) {
				t.Fatalf("the drain's first move went out %s into the drain, want at once", firstSendTime.Sub(startTime))
			}
			if end := migrateEndTime.Sub(startTime); end != window {
				t.Fatalf("the window ended %s into the drain, want %s", end, window)
			}
		})
	}
}

// Every excuse a drain writes at its start outlives the drain's last eviction
// after the longest pause the drain may take, by a client's redial, announce
// and first sync. Sized for the unpaused window, a client migrated after a
// pause would reconnect after its excuse expired.
func TestDrainExcuseOutlivesTheLongestPausedWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		var lock sync.Mutex
		excuseTtls := map[server.Id]time.Duration{}
		settings.drainExcuseWriteForTest = func(clientId server.Id, residentId server.Id, ttl time.Duration) {
			lock.Lock()
			defer lock.Unlock()
			excuseTtls[clientId] = ttl
		}
		exchange := &Exchange{
			ctx:            ctx,
			settings:       settings,
			drainedClients: map[server.Id]struct{}{},
		}
		startTime := time.Now()
		exchange.SetDrainFleetPoolAcquireWait(func(ctx context.Context) (time.Duration, bool) {
			return drainBackPressureTestHighWait, true
		})
		residents := drainPaceTestResidents(drainPaceTestLargeResidentCount)

		exchange.markDrainStart(residents, nil)
		migrateEndTime, _ := drainBackPressureTestBroadcast(t, exchange, residents)

		lastEviction := migrateEndTime.Sub(startTime) + settings.MoveCompulsoryTimeout + settings.DrainStragglerSweepTimeout
		if len(excuseTtls) != len(residents) {
			t.Fatalf("the drain excused %d of %d clients", len(excuseTtls), len(residents))
		}
		for clientId, ttl := range excuseTtls {
			if ttl < lastEviction+drainPaceTestRedialAllowance {
				t.Fatalf("client %s was excused for %s, which ends before its redial after the paused drain's last eviction at %s", clientId, ttl, lastEviction)
			}
		}
	})
}

// The fleet's wait is the median of the fresh records of the processes that
// are not draining: a draining process's pool empties as its residents
// leave, a stale record is not the fleet's state, and a record from a build
// before the field carries no wait.
func TestDrainFleetPoolAcquireWaitIsTheMedianOfTheFreshProcessesNotDraining(t *testing.T) {
	nodeTime := time.Unix(1800000000, 0)
	staleTimeout := 60 * time.Second
	load := func(wait time.Duration, age time.Duration, draining bool) *model.ConnectMoveLoad {
		return &model.ConnectMoveLoad{
			Host:            "edge-a.example",
			Block:           "g1",
			ExchangeId:      server.NewId(),
			Time:            nodeTime.Add(-age),
			Draining:        draining,
			PoolAcquireWait: wait,
		}
	}
	loads := []*model.ConnectMoveLoad{
		load(300*time.Millisecond, 10*time.Second, false),
		load(450*time.Millisecond, 20*time.Second, false),
		load(5*time.Millisecond, 5*time.Second, false),
		// a draining process reads no wait
		load(0, 5*time.Second, true),
		load(0, 5*time.Second, true),
		// stale
		load(0, 2*time.Minute, false),
		// a build before the field
		load(model.ConnectMoveLoadPoolAcquireWaitUnknown, 5*time.Second, false),
	}
	if wait, ok := drainFleetPoolAcquireWait(loads, nodeTime, staleTimeout); !ok || wait != 300*time.Millisecond {
		t.Fatalf("the fleet's wait = %s (%t), want the median of the three fresh processes not draining, 300ms", wait, ok)
	}
	if wait, ok := drainFleetPoolAcquireWait(loads[3:], nodeTime, staleTimeout); ok {
		t.Fatalf("the fleet's wait = %s from no fresh process with a wait", wait)
	}
	if wait, ok := drainFleetPoolAcquireWait(loads, nodeTime, 0); ok {
		t.Fatalf("the fleet's wait = %s with a non-positive stale timeout", wait)
	}
}

// Each load record carries the mean wait of the process's pool over the
// publisher's interval, which draining processes read.
func TestMoveLoadPublisherPublishesThePoolAcquireWait(t *testing.T) {
	settings := DefaultExchangeSettings()
	identity := MoveProcessIdentity{Host: "edge-a.example", Block: "g2", ExchangeId: server.NewId()}
	source := &moveTestLoadSource{counts: MoveLoadCounts{Residents: 1200}}
	sampler := &moveTestCpuSampler{sample: moveCpuSample{processCpu: 1.5, hostCpuBusy: 0.5, hostCores: 72}}
	store := &moveTestLoadStore{}
	publisher := newMoveLoadPublisherWithStore(context.Background(), identity, settings, source, sampler, store)
	defer publisher.Close()
	dbWait := &moveTestDbWait{wait: 230 * time.Millisecond}
	publisher.dbWait = dbWait

	if err := publisher.publish(); err != nil {
		t.Fatal(err)
	}
	if len(store.loads) != 1 || store.loads[0].PoolAcquireWait != 230*time.Millisecond {
		t.Fatalf("published %+v, want a pool acquire wait of 230ms", store.loads)
	}
}

// A pause holds back reconnects soon after the fleet's wait rises mid-drain,
// not only frames: a frame already sent keeps its migrate time, so frames sent
// minutes ahead keep the reconnects landing on the saturated database for
// minutes after the drain pauses. On 2026-12-21 each stall lasted about five
// minutes; with frames sent 4 min 30 s ahead, a pause that began with the
// stall would have held back almost none of its reconnects.
func TestDrainHoldsBackReconnectsWithinAMinuteOfTheFleetPoolWaitRising(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		exchange := &Exchange{ctx: ctx, settings: settings}
		startTime := time.Now()
		highStartTime := startTime.Add(2 * time.Minute)
		highEndTime := startTime.Add(7 * time.Minute)
		exchange.SetDrainFleetPoolAcquireWait(func(ctx context.Context) (time.Duration, bool) {
			if now := time.Now(); !now.Before(highStartTime) && now.Before(highEndTime) {
				return drainBackPressureTestHighWait, true
			}
			return drainBackPressureTestLowWait, true
		})
		residents := drainPaceTestResidents(drainPaceTestLargeResidentCount)

		_, frames := drainBackPressureTestBroadcast(t, exchange, residents)

		heldFromTime := highStartTime.Add(time.Minute)
		landedCount := 0
		for _, frame := range frames {
			if !frame.migrateTime.Before(heldFromTime) && frame.migrateTime.Before(highEndTime) {
				landedCount += 1
			}
		}
		if 0 < landedCount {
			t.Fatalf("%d clients were scheduled to reconnect between %s and %s into the drain, while the fleet's pool acquire wait read %s from %s", landedCount, heldFromTime.Sub(startTime), highEndTime.Sub(startTime), drainBackPressureTestHighWait, highStartTime.Sub(startTime))
		}
	})
}
