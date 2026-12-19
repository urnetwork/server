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
// the api's p95 at 5 s for about three minutes.

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The residents of a large connect process: about what one process of a
// block held on 2026-12-15.
const drainPaceTestLargeResidentCount = 12000

// The most migrations a second a drain of a large process may schedule on
// average: half of what saturated the database on 2026-12-15.
const drainPaceTestMaxPerSecond = 50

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

// Broadcasts a drain's migrations to residents with the default settings and
// returns its window from the broadcast's start, and the migrate times sent.
func drainPaceTestBroadcast(t *testing.T, exchange *Exchange, residents []*Resident) (time.Duration, []time.Time) {
	var lock sync.Mutex
	migrateTimes := make([]time.Time, 0, len(residents))
	startTime := time.Now()
	attemptedCount, sentClientIds, migrateEndTime := exchange.broadcastResidentMigrates(
		residents,
		startTime.Add(exchange.settings.DrainAllTimeout),
		func(resident *Resident, migrateTime time.Time, sendTimeout time.Duration) bool {
			lock.Lock()
			defer lock.Unlock()
			migrateTimes = append(migrateTimes, migrateTime)
			return true
		},
	)
	if attemptedCount != len(residents) || len(sentClientIds) != len(residents) {
		t.Fatalf("the broadcast reached %d (sent %d) of %d residents", attemptedCount, len(sentClientIds), len(residents))
	}
	window := migrateEndTime.Sub(startTime)
	for _, migrateTime := range migrateTimes {
		if migrateTime.Before(startTime) || !migrateTime.Before(migrateEndTime) {
			t.Fatalf("a migrate time %s is outside the window [0, %s)", migrateTime.Sub(startTime), window)
		}
	}
	return window, migrateTimes
}

// A large process spreads its migrations so that it schedules at most
// drainPaceTestMaxPerSecond a second, and none later than a client waits for
// a scheduled migration. With the two-minute window it scheduled 100 a second.
func TestDrainPacesALargeProcessUnderTheClientMigrateCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exchange := &Exchange{ctx: ctx, settings: DefaultExchangeSettings()}

		window, _ := drainPaceTestBroadcast(t, exchange, drainPaceTestResidents(drainPaceTestLargeResidentCount))

		clientCap := connect.DefaultApiMultiClientGeneratorSettings().MigrateMaxScheduleDelay
		if clientCap <= window {
			t.Fatalf("the migrate window %s reaches the clients' cap on a scheduled migration %s", window, clientCap)
		}
		perSecond := float64(drainPaceTestLargeResidentCount) / window.Seconds()
		if drainPaceTestMaxPerSecond < perSecond {
			t.Fatalf("a drain of %d residents schedules %.1f migrations a second over %s, more than %d", drainPaceTestLargeResidentCount, perSecond, window, drainPaceTestMaxPerSecond)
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
