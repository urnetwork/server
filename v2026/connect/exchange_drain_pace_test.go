package connect

// The pace of a drain (drainPacingFor): a process with many residents
// schedules their migrations over a longer window, under the clients' own cap
// on a scheduled migration, and their excuses outlive that window and the
// straggler sweep. Without Redis and PostgreSQL: the broadcast's send and the
// excuse write are the tests' own, and the tests run in a testing/synctest
// bubble, whose clock moves only when every goroutine waits.
//
// On 2026-12-15 one connect block (five processes of about 13k clients each)
// migrated its clients within the two-minute window, about 100 migrations a
// second a process: their reconnects saturated the database pools and held
// the api's p95 at 5 s for about three minutes. On 2026-12-21 the window was
// capped at 4 min 30 s, under the clients' cap on a scheduled migration, so
// a block of 22-34k clients a process again migrated about 90 a second a
// process and held the api's p95 at 5 s for about six minutes.

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The residents of a large connect process: about what one process of a
// block held on 2026-12-15.
const drainPaceTestLargeResidentCount = 12000

// The most migrations a second a drain of a large process may schedule on
// average: half of what saturated the database on 2026-12-15.
const drainPaceTestMaxPerSecond = 50

// The residents of the largest connect processes on 2026-12-21.
const drainPaceTestThirtyThousandResidentCount = 30000

// The redial, the announce delay and the first sync of a migrated client,
// which its excuse must still cover after the drain's last scheduled
// migration or eviction (CONNECTDRAIN2.md §3.1: ~2-3 min).
const drainPaceTestRedialAllowance = 3 * time.Minute

func drainPaceTestResidents(count int) []*Resident {
	residents := make([]*Resident, count)
	for i := range residents {
		residents[i] = &Resident{
			clientId:   server.NewId(),
			residentId: server.NewId(),
		}
	}
	return residents
}

// One migrate frame a drain sent: when, and the migrate time it carries.
type drainPaceTestFrame struct {
	sendTime    time.Time
	migrateTime time.Time
}

// Broadcasts a drain's migrations to residents with the exchange's settings
// and returns its window from the broadcast's start, and the frames sent.
func drainPaceTestBroadcast(t *testing.T, exchange *Exchange, residents []*Resident) (time.Duration, []drainPaceTestFrame) {
	var lock sync.Mutex
	frames := make([]drainPaceTestFrame, 0, len(residents))
	startTime := time.Now()
	attemptedCount, sentClientIds, migrateEndTime := exchange.broadcastResidentMigrates(
		residents,
		startTime.Add(exchange.settings.DrainAllTimeout),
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
	window := migrateEndTime.Sub(startTime)
	for _, frame := range frames {
		if frame.migrateTime.Before(startTime) || !frame.migrateTime.Before(migrateEndTime) {
			t.Fatalf("a migrate time %s is outside the window [0, %s)", frame.migrateTime.Sub(startTime), window)
		}
	}
	return window, frames
}

// The most migrate times in any one second of the window, counted in the
// seconds from startTime.
func drainPaceTestPeakSecondCount(startTime time.Time, frames []drainPaceTestFrame) int {
	secondCounts := map[int64]int{}
	maxCount := 0
	for _, frame := range frames {
		second := int64(frame.migrateTime.Sub(startTime) / time.Second)
		secondCounts[second] += 1
		maxCount = max(maxCount, secondCounts[second])
	}
	return maxCount
}

// A rollout predicts a block's drain from the pace its processes publish
// (drain_migrations_per_second), so the published pace is the one the drain
// keeps: a large process's broadcast schedules that many migrations a second.
// An exchange whose drain keeps no pace publishes 0.
func TestDrainPublishesThePaceItKeeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		exchange := &Exchange{ctx: ctx, settings: settings}
		startTime := time.Now()

		exchange.publishDrainPace()

		pace := testutil.ToFloat64(drainMigrationsPerSecondGauge)
		window, frames := drainPaceTestBroadcast(t, exchange, drainPaceTestResidents(drainPaceTestThirtyThousandResidentCount))
		if perSecond := float64(len(frames)) / window.Seconds(); pace <= 0 || perSecond < pace-1 || pace+1 < perSecond {
			t.Fatalf("the drain moves %.1f clients a second and publishes %.0f", perSecond, pace)
		}
		if maxCount := drainPaceTestPeakSecondCount(startTime, frames); pace+1 < float64(maxCount) {
			t.Fatalf("the drain moves %d clients in one second and publishes %.0f a second", maxCount, pace)
		}

		settings.EnableDrainCoordination = false
		exchange.publishDrainPace()
		if pace := testutil.ToFloat64(drainMigrationsPerSecondGauge); pace != 0 {
			t.Fatalf("a drain without the migrate broadcast publishes %.0f migrations a second", pace)
		}
		settings.EnableDrainCoordination = true
		settings.DrainMigratePerSecond = 0
		exchange.publishDrainPace()
		if pace := testutil.ToFloat64(drainMigrationsPerSecondGauge); pace != 0 {
			t.Fatalf("a drain without a target rate publishes %.0f migrations a second", pace)
		}
	})
}

// The root cause of 2026-12-21: a process of 30k residents is moved no faster
// than its target rate (DrainMigratePerSecond) in any second of its drain, and
// still within the drain's deadline. With the window capped at 4 min 30 s it
// scheduled about 111 migrations a second.
func TestDrainMovesThirtyThousandResidentsNoFasterThanTheTargetRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		exchange := &Exchange{ctx: ctx, settings: settings}
		startTime := time.Now()

		window, frames := drainPaceTestBroadcast(t, exchange, drainPaceTestResidents(drainPaceTestThirtyThousandResidentCount))

		perSecond := settings.DrainMigratePerSecond
		if maxCount := drainPaceTestPeakSecondCount(startTime, frames); perSecond+1 < maxCount {
			t.Fatalf("a drain of %d residents scheduled %d migrations in one second, more than its target of %d a second (window %s)", drainPaceTestThirtyThousandResidentCount, maxCount, perSecond, window)
		}
		// the drain's last eviction still comes before its deadline, which
		// warp's graceful stop matches
		lastEviction := window + settings.MoveCompulsoryTimeout + settings.DrainStragglerSweepTimeout
		if settings.DrainAllTimeout < lastEviction {
			t.Fatalf("a drain of %d residents ends its last eviction at %s, after its deadline %s", drainPaceTestThirtyThousandResidentCount, lastEviction, settings.DrainAllTimeout)
		}
	})
}

// A large process spreads its migrations so that it schedules at most
// drainPaceTestMaxPerSecond a second, and sends each frame no earlier than a
// client waits for a scheduled migration: a client cuts a longer wait short
// and migrates at once.
func TestDrainPacesALargeProcessUnderTheClientMigrateCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exchange := &Exchange{ctx: ctx, settings: DefaultExchangeSettings()}
		startTime := time.Now()

		window, frames := drainPaceTestBroadcast(t, exchange, drainPaceTestResidents(drainPaceTestThirtyThousandResidentCount))

		clientCap := connect.DefaultApiMultiClientGeneratorSettings().MigrateMaxScheduleDelay
		for _, frame := range frames {
			if lead := frame.migrateTime.Sub(frame.sendTime); clientCap <= lead {
				t.Fatalf("a frame sent at %s carries a migrate time %s later, at or past the clients' cap on a scheduled migration %s", frame.sendTime.Sub(startTime), lead, clientCap)
			}
		}
		if maxCount := drainPaceTestPeakSecondCount(startTime, frames); drainPaceTestMaxPerSecond < maxCount {
			t.Fatalf("a drain of %d residents schedules %d migrations in one second over %s, more than %d", drainPaceTestThirtyThousandResidentCount, maxCount, window, drainPaceTestMaxPerSecond)
		}
	})
}

// A process with few residents keeps the shortest window: pacing never slows
// a drain that is already gentle.
func TestDrainKeepsTheShortestMigrateWindowForFewResidents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exchange := &Exchange{ctx: ctx, settings: DefaultExchangeSettings()}

		window, _ := drainPaceTestBroadcast(t, exchange, drainPaceTestResidents(200))

		if window != exchange.settings.DrainMigrateWindow {
			t.Fatalf("a drain of 200 residents used a %s window, not the shortest %s", window, exchange.settings.DrainMigrateWindow)
		}
	})
}

// Every excuse a drain writes at its start outlives the drain's last eviction
// (the migrate window, the last drain move's deadline, the straggler sweep) by
// a client's redial, announce and first sync. With the five-minute ttl, a
// client swept at the end of a drain, or migrated late in a long window,
// reconnected after its excuse expired, and its reconnect counted against its
// reliability.
func TestDrainExcuseOutlivesTheLastPacedEviction(t *testing.T) {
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
		residents := drainPaceTestResidents(drainPaceTestLargeResidentCount)
		connectionOnlyClientIds := []server.Id{server.NewId(), server.NewId()}

		exchange.markDrainStart(residents, connectionOnlyClientIds)
		window, _ := drainPaceTestBroadcast(t, exchange, residents)

		if len(excuseTtls) != len(residents)+len(connectionOnlyClientIds) {
			t.Fatalf("the drain excused %d of %d clients", len(excuseTtls), len(residents)+len(connectionOnlyClientIds))
		}
		// the sweep starts after the migrate window, or after the last drain
		// move's deadline, MoveCompulsoryTimeout past its migrate time
		lastEviction := window + settings.MoveCompulsoryTimeout + settings.DrainStragglerSweepTimeout
		for _, resident := range residents {
			if !resident.drained.Load() {
				t.Fatalf("a resident was not marked drained")
			}
		}
		for clientId, ttl := range excuseTtls {
			if ttl < lastEviction+drainPaceTestRedialAllowance {
				t.Fatalf("client %s was excused for %s, which ends before its redial after the drain's last eviction at %s", clientId, ttl, lastEviction)
			}
		}
	})
}

// An excuse written outside a drain (a recycle, a balance move) keeps
// DrainExcuseTtl.
func TestDrainExcuseOutsideADrainKeepsItsTtl(t *testing.T) {
	settings := DefaultExchangeSettings()
	var ttls []time.Duration
	settings.drainExcuseWriteForTest = func(clientId server.Id, residentId server.Id, ttl time.Duration) {
		ttls = append(ttls, ttl)
	}
	exchange := &Exchange{
		ctx:            context.Background(),
		settings:       settings,
		drainedClients: map[server.Id]struct{}{},
	}

	exchange.markClientDrained(server.NewId(), server.Id{})

	if len(ttls) != 1 || ttls[0] != settings.DrainExcuseTtl {
		t.Fatalf("an excuse outside a drain was written with %v, not %s", ttls, settings.DrainExcuseTtl)
	}
}

// A long drain streams its moves for most of its window, and each move's
// deadline is enforced as it comes, beside the stream. Enforced only after
// the last frame, as when every frame went out at once, the clients that did
// not move would stay on the draining process up to the window's length past
// their deadline and then close together.
func TestDrainEnforcesEachMoveDeadlineWhileTheMovesStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultExchangeSettings()
		residents := drainPaceTestResidents(drainPaceTestThirtyThousandResidentCount)
		exchange := &Exchange{
			ctx:         ctx,
			settings:    settings,
			residents:   map[server.Id]*Resident{},
			connections: map[server.Id]map[server.Id]context.CancelFunc{},
		}
		for _, resident := range residents {
			exchange.residents[resident.clientId] = resident
		}
		startTime := time.Now()
		drainEndTime := startTime.Add(settings.DrainAllTimeout)

		var lock sync.Mutex
		var lastSendTime time.Time
		lateness := []time.Duration{}
		exchange.moveResidentsForDrainWith(
			residents,
			drainEndTime,
			func(resident *Resident, migrateTime time.Time, sendTimeout time.Duration) (*residentMove, bool) {
				move := exchange.newResidentMove(server.Id{}, model.ResidentMoveKindDrain, "", nil, migrateTime)
				resident.move.Store(move)
				lock.Lock()
				defer lock.Unlock()
				lastSendTime = time.Now()
				return move, true
			},
			func(resident *Resident, move *residentMove) {
				// none of the clients moved: the deadline retires each resident
				exchange.stateLock.Lock()
				delete(exchange.residents, resident.clientId)
				exchange.stateLock.Unlock()
				lock.Lock()
				defer lock.Unlock()
				lateness = append(lateness, time.Since(move.closeTime))
			},
		)

		if len(lateness) != len(residents) {
			t.Fatalf("the drain enforced %d of %d move deadlines", len(lateness), len(residents))
		}
		if !startTime.Add(settings.MoveCompulsoryTimeout).Before(lastSendTime) {
			t.Fatalf("the last frame went out %s into the drain, before the first deadline: the moves did not stream", lastSendTime.Sub(startTime))
		}
		for _, late := range lateness {
			if late < 0 || time.Second < late {
				t.Fatalf("a move's deadline was enforced %s after it came", late)
			}
		}
		if len(exchange.residents) != 0 {
			t.Fatalf("%d residents remain after the drain moves", len(exchange.residents))
		}
	})
}
