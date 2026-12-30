package session

// The day a guest account with a store plan was last used, which a restore of the plan
// from another account reads (model/unreachable_guest_model.go). It is a day,
// overwritten in place: no time, place or device is kept, and no earlier day.
//
// The taskworker decides which accounts have one (model.KeepGuestUseDays). A use only
// changes the day of an account that has one, so for every other account, and for a
// second use on the same day, it ends at a lookup in memory.

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server/v2026"
)

const guestUseDay = 24 * time.Hour

type guestUseDayRecorderSettings struct {
	// how long a process goes by the accounts it read. 5m: an account is new to the
	// record on a day that counts as used, so a use that comes before the next read
	// changes nothing. Non-positive reads them at every use.
	loadInterval time.Duration
	// the most accounts whose use a process remembers until its first read is done.
	// 65536: a few MB at most. Non-positive remembers none.
	maxWaitingCount int
	// the time a read or a write may take, beside the request. 5s: the account's next
	// use tries again. Non-positive lets none through.
	budget time.Duration
}

func defaultGuestUseDayRecorderSettings() *guestUseDayRecorderSettings {
	return &guestUseDayRecorderSettings{
		loadInterval:    5 * time.Minute,
		maxWaitingCount: 64 * 1024,
		budget:          5 * time.Second,
	}
}

type guestUseDayRecorder struct {
	settings *guestUseDayRecorderSettings

	load  func(ctx context.Context) (map[server.Id]time.Time, error)
	write func(ctx context.Context, networkId server.Id, day time.Time) error

	stateLock sync.Mutex
	loading   bool
	loadTime  time.Time
	// the accounts on record with their days, nil before the first read
	days map[server.Id]time.Time
	// the uses from before the first read
	waiting map[server.Id]time.Time

	pending sync.WaitGroup
}

func newGuestUseDayRecorder(
	load func(ctx context.Context) (map[server.Id]time.Time, error),
	write func(ctx context.Context, networkId server.Id, day time.Time) error,
	settings *guestUseDayRecorderSettings,
) *guestUseDayRecorder {
	return &guestUseDayRecorder{
		settings: settings,
		load:     load,
		write:    write,
		waiting:  map[server.Id]time.Time{},
	}
}

// The process's recorder.
var guestUseDayRecords atomic.Pointer[guestUseDayRecorder]

func init() {
	guestUseDayRecords.Store(newGuestUseDayRecorder(loadGuestUseDays, writeGuestUseDay, defaultGuestUseDayRecorderSettings()))
}

// Testing_SetGuestUseDaysInMemory gives the process a record in memory with no
// account on it, and returns a function that puts its own back. For a test with a
// clock of its own, or one that counts what a request does: the first use in a
// process opens the database pool to read the record, beside the request.
func Testing_SetGuestUseDaysInMemory() func() {
	previous := guestUseDayRecords.Swap(newGuestUseDayRecorder(
		func(ctx context.Context) (map[server.Id]time.Time, error) {
			return map[server.Id]time.Time{}, nil
		},
		func(ctx context.Context, networkId server.Id, day time.Time) error {
			return nil
		},
		defaultGuestUseDayRecorderSettings(),
	))
	return func() { guestUseDayRecords.Store(previous) }
}

// observe never waits for the database: it is read and written beside the request.
func (self *guestUseDayRecorder) observe(networkId server.Id, now time.Time) {
	day := now.UTC().Truncate(guestUseDay)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.loading && (self.loadTime.IsZero() || self.settings.loadInterval <= now.Sub(self.loadTime)) {
		self.loading = true
		self.loadTime = now
		self.run(self.reload, func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.loading = false
		})
	}
	if self.days == nil {
		if len(self.waiting) < self.settings.maxWaitingCount {
			self.waiting[networkId] = day
		} else {
			sessionUseDrops.Inc()
		}
		return
	}
	self.useWithLock(networkId, day)
}

func (self *guestUseDayRecorder) useWithLock(networkId server.Id, day time.Time) {
	previousDay, ok := self.days[networkId]
	if !ok || !previousDay.Before(day) {
		return
	}
	self.days[networkId] = day
	self.run(func(ctx context.Context) error {
		return self.write(ctx, networkId, day)
	}, func() {
		// the account's next use tries again
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.days[networkId].Equal(day) {
			self.days[networkId] = previousDay
		}
	})
}

func (self *guestUseDayRecorder) reload(ctx context.Context) error {
	days, err := self.load(ctx)
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.loading = false
	self.days = days
	waiting := self.waiting
	self.waiting = nil
	for networkId, day := range waiting {
		self.useWithLock(networkId, day)
	}
	return nil
}

// run does work beside the request, which ends before the work does.
func (self *guestUseDayRecorder) run(work func(ctx context.Context) error, failed func()) {
	self.pending.Add(1)
	go func() {
		defer self.pending.Done()
		fail := func(err error) {
			sessionUseDrops.Inc()
			failed()
		}
		server.HandleError(func() {
			ctx, cancel := context.WithTimeout(context.Background(), self.settings.budget)
			defer cancel()
			if err := work(ctx); err != nil {
				fail(err)
			}
		}, fail)
	}()
}

func loadGuestUseDays(ctx context.Context) (days map[server.Id]time.Time, err error) {
	err = sessionTx(ctx, func(tx server.PgTx) error {
		days = map[server.Id]time.Time{}
		result, err := tx.Query(ctx, `SELECT network_id, use_day FROM guest_use_day`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var useDay time.Time
				server.Raise(result.Scan(&networkId, &useDay))
				days[networkId] = useDay.UTC()
			}
		})
		return nil
	})
	return days, err
}

// writeGuestUseDay changes the day of an account that is still on record. It adds none,
// so a use that crosses the end of the plan or of the account leaves nothing behind.
func writeGuestUseDay(ctx context.Context, networkId server.Id, day time.Time) error {
	return sessionTx(ctx, func(tx server.PgTx) error {
		_, err := tx.Exec(
			ctx,
			`UPDATE guest_use_day SET use_day = $2::date WHERE network_id = $1 AND use_day < $2::date`,
			networkId,
			day.UTC(),
		)
		return err
	})
}
