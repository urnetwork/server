package session

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// guestUseDayStore is the record that a recorder reads and writes, in memory.
type guestUseDayStore struct {
	stateLock sync.Mutex
	days      map[server.Id]time.Time
	loads     int
	writes    int
	// the next reads and writes that fail
	loadFailures  int
	writeFailures int
	// what holds up every read, nil for nothing
	hold chan struct{}
}

func (self *guestUseDayStore) recorder() *guestUseDayRecorder {
	away := errors.New("the database is away")
	return newGuestUseDayRecorder(
		func(ctx context.Context) (map[server.Id]time.Time, error) {
			if self.hold != nil {
				<-self.hold
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.loads += 1
			if 0 < self.loadFailures {
				self.loadFailures -= 1
				return nil, away
			}
			return maps.Clone(self.days), nil
		},
		func(ctx context.Context, networkId server.Id, day time.Time) error {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.writes += 1
			if 0 < self.writeFailures {
				self.writeFailures -= 1
				return away
			}
			self.days[networkId] = day
			return nil
		},
		defaultGuestUseDayRecorderSettings(),
	)
}

// The first use of a day is written, and no other one that day: a phone connects many
// times a day, and the day is all that is kept. An account that is not on record costs
// nothing and gets nothing.
func TestGuestUseDayIsWrittenOncePerDay(t *testing.T) {
	networkId := server.NewId()
	day := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	store := &guestUseDayStore{days: map[server.Id]time.Time{networkId: day.AddDate(0, 0, -1)}}
	recorder := store.recorder()
	use := func(networkId server.Id, now time.Time) {
		recorder.observe(networkId, now)
		recorder.pending.Wait()
	}

	for i, now := range []time.Time{
		day,
		day.Add(time.Minute),
		// the same day in another zone
		day.Add(2 * time.Minute).In(time.FixedZone("", -6*60*60)),
		// after the accounts were read again
		day.Add(24*time.Hour - time.Nanosecond),
	} {
		use(networkId, now)
		use(server.NewId(), now)
		connect.AssertEqual(t, store.writes, 1)
		connect.AssertEqual(t, store.loads, map[bool]int{true: 2, false: 1}[i == 3])
	}
	use(networkId, day.Add(24*time.Hour))
	connect.AssertEqual(t, store.writes, 2)
	connect.AssertEqual(t, maps.Equal(store.days, map[server.Id]time.Time{networkId: day.Add(24 * time.Hour)}), true)
}

// A use never waits for the record. One from before the first read is kept until then,
// and one that could not be written is written with the account's next use.
func TestGuestUseDayNeverHoldsTheUse(t *testing.T) {
	networkId := server.NewId()
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	today := now.Truncate(24 * time.Hour)
	store := &guestUseDayStore{
		days:          map[server.Id]time.Time{networkId: today.AddDate(0, 0, -1)},
		loadFailures:  1,
		writeFailures: 1,
		hold:          make(chan struct{}),
	}
	recorder := store.recorder()

	// returns while the read is held up
	recorder.observe(networkId, now)
	recorder.observe(networkId, now)
	close(store.hold)
	recorder.pending.Wait()
	connect.AssertEqual(t, store.loads, 1)
	connect.AssertEqual(t, store.writes, 0)

	// another account's use reads the record again, and the write fails
	recorder.observe(server.NewId(), now.Add(recorder.settings.loadInterval))
	recorder.pending.Wait()
	connect.AssertEqual(t, store.loads, 2)
	connect.AssertEqual(t, store.writes, 1)
	connect.AssertEqual(t, store.days[networkId].Equal(today), false)

	recorder.observe(networkId, now.Add(recorder.settings.loadInterval+time.Second))
	recorder.pending.Wait()
	connect.AssertEqual(t, store.writes, 2)
	connect.AssertEqual(t, store.days[networkId].Equal(today), true)
}

// A signed-in request is a use, also with a sign-in that has no session of its own. A
// task is none: it runs for an account whose device may be gone.
func TestAuthenticatedUseIsAGuestUseDay(t *testing.T) {
	request := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}
	deferred := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}
	stored := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}
	store := &guestUseDayStore{days: map[server.Id]time.Time{
		request.NetworkId:  {},
		deferred.NetworkId: {},
		stored.NetworkId:   {},
	}}
	previous := guestUseDayRecords.Swap(store.recorder())
	t.Cleanup(func() { guestUseDayRecords.Store(previous) })

	ctx := context.Background()
	(&ClientSession{Ctx: ctx, ClientAddress: "192.0.2.1:443", ByJwt: request}).ObserveAuthenticatedUse()
	NewDeferredClientSession(ctx, deferred).ObserveAuthenticatedUse()
	NewLocalClientSessionWithAddressHash(ctx, [32]byte{1}, 443, stored).ObserveAuthenticatedUse()
	(&ClientSession{Ctx: ctx, ClientAddress: "192.0.2.1:443"}).ObserveAuthenticatedUse()
	guestUseDayRecords.Load().pending.Wait()

	connect.AssertEqual(t, store.writes, 1)
	connect.AssertEqual(t, store.days[request.NetworkId].IsZero(), false)
}

// With the record in memory the first use in a process, a second one and one after
// the next read is due leave no goroutine behind. The bubble's end checks that: the
// pool that the process's own record opens would outlive it.
func TestGuestUseDaysInMemoryLeaveNothingBehind(t *testing.T) {
	own := guestUseDayRecords.Load()
	restore := Testing_SetGuestUseDaysInMemory()
	synctest.Test(t, func(t *testing.T) {
		credential := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId()}
		for _, wait := range []time.Duration{0, time.Second, 2 * defaultGuestUseDayRecorderSettings().loadInterval} {
			time.Sleep(wait)
			(&ClientSession{Ctx: t.Context(), ClientAddress: "192.0.2.1:443", ByJwt: credential}).ObserveAuthenticatedUse()
		}
		synctest.Wait()
		records := guestUseDayRecords.Load()
		records.stateLock.Lock()
		defer records.stateLock.Unlock()
		if records == own || records.days == nil || len(records.days) != 0 || records.loading {
			t.Errorf("own record %t, days %v, loading %t, want an empty record in memory", records == own, records.days, records.loading)
		}
	})
	restore()
	connect.AssertEqual(t, guestUseDayRecords.Load() == own, true)
}

// A use changes the day of an account that is on record, never to an earlier one, and
// puts no account on record.
func TestGuestUseDayRecordDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		today := server.NowUtc().Truncate(24 * time.Hour)
		networkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO guest_use_day (network_id, use_day) VALUES ($1, $2::date)`,
				networkId, today.AddDate(0, 0, -3),
			))
		})
		for _, write := range []struct {
			networkId server.Id
			daysAgo   int
			want      int
		}{
			{networkId, 1, 1},
			{networkId, 2, 1},
			{server.NewId(), 0, 1},
			{networkId, 0, 0},
		} {
			connect.AssertEqual(t, writeGuestUseDay(ctx, write.networkId, today.AddDate(0, 0, -write.daysAgo)), nil)
			days, err := loadGuestUseDays(ctx)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, maps.EqualFunc(days, map[server.Id]time.Time{networkId: today.AddDate(0, 0, -write.want)}, time.Time.Equal), true)
		}
	})
}
