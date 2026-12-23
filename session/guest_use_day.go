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
	"time"

	"github.com/urnetwork/server"
)

const guestUseDay = 24 * time.Hour

// How long a process goes by the accounts it read. An account is new to the record on
// a day that counts as used, so a use that comes before the next read changes nothing.
const guestUseDayLoadInterval = 5 * time.Minute

// The accounts whose use a process remembers until its first read is done.
const guestUseDayWaitingLimit = 1 << 16

const guestUseDayBudget = 5 * time.Second

type guestUseDayRecorder struct {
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
) *guestUseDayRecorder {
	return &guestUseDayRecorder{
		load:    load,
		write:   write,
		waiting: map[server.Id]time.Time{},
	}
}

var guestUseDayRecords = newGuestUseDayRecorder(loadGuestUseDays, writeGuestUseDay)

// observe never waits for the database: it is read and written beside the request.
func (self *guestUseDayRecorder) observe(networkId server.Id, now time.Time) {
	day := now.UTC().Truncate(guestUseDay)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.loading && (self.loadTime.IsZero() || guestUseDayLoadInterval <= now.Sub(self.loadTime)) {
		self.loading = true
		self.loadTime = now
		self.run(self.reload, func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.loading = false
		})
	}
	if self.days == nil {
		if len(self.waiting) < guestUseDayWaitingLimit {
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
			ctx, cancel := context.WithTimeout(context.Background(), guestUseDayBudget)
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
