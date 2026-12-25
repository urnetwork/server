package controller

// The initial product-updates sync puts the email logins of subscribed users
// on Brevo's two lists, new_networks and network_users, and records each add
// in a marker (model ProductUpdatesInitialSyncUser). A task runs it every few
// minutes, two minutes at most a run.
//
// A run walks the users with something left to add in user id order, a small
// batch at a time, and records each user's markers as soon as Brevo accepted
// the user's adds. It paces its calls under Brevo's contacts limit, waits out
// a 429's Retry-After when it can, and returns well inside the task's limit
// with its pass state, which the task carries to the next run. A run that is
// cut short loses at most the calls in flight: what Brevo accepted is
// recorded, and nothing recorded is sent again.
//
// Before 2026-12-07 the sync recorded progress only after a shard of
// thousands of users. Every run hit the task's two minutes first and sent the
// same users again, ten callers at once, into Brevo's rate limit.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// ProductUpdatesInitialSyncSettings bound one run of the initial product-updates
// sync. The task that runs it has two minutes (task.DefaultMaxTime). Brevo's
// contacts API allows 10 requests a second and 36,000 an hour on the account's
// plan, shared with every other contacts call (the per-user syncs, the
// campaigns' contact upserts).
type ProductUpdatesInitialSyncSettings struct {
	// users read from the database at a time, in user id order. The pass's
	// cursor moves past a batch once every user in it was handled. Non-positive
	// reads one user at a time.
	BatchSize int
	// users synced at once within a batch. Brevo answers a call in about half a
	// second, so a few concurrent users keep CallsPerSecond busy. Non-positive
	// syncs one user at a time.
	Concurrency int
	// the run starts no Brevo call after this long, and returns with its pass
	// state for the next run. Below the task's two minutes, with room for the
	// calls in flight and their records.
	RunBudget time.Duration
	// the most Brevo calls the run starts a second, spaced evenly across its
	// users. 6 leaves 4 a second and 14,400 an hour of the account's limit to
	// every other contacts call. Non-positive does not pace (tests).
	CallsPerSecond float64
	// the longest Retry-After the run waits out before it calls again. A longer
	// one, or one that would end past RunBudget, ends the run, and the next run
	// starts after it.
	MaxRetryAfterWait time.Duration
	// the wait after a 429 that names none (no Retry-After, no
	// x-sib-ratelimit-reset)
	DefaultRetryAfter time.Duration
	// the longest wait a 429 can ask for; a longer one is cut to this, so a
	// malformed header cannot park the sync for a day
	MaxRetryAfter time.Duration
	// the next run's delay while the pass has users left
	BacklogRunDelay time.Duration
	// the next run's delay once the pass reached the last pending user; the
	// next run looks for users who signed up since
	IdleRunDelay time.Duration
	// a pass that reached its end and began this long ago starts over from the
	// first user id, which retries the users it failed and picks up older users
	// who opted in since. Non-positive starts over at every end.
	PassRestartInterval time.Duration
	// the bound on writing a user's markers after Brevo accepted its adds; it
	// runs after the run's own context ends, so an accepted add is recorded
	MarkerWriteTimeout time.Duration
	// users failed in a row that end the run with an error, as when Brevo
	// refuses every call: the task then retries the same users with its
	// backoff instead of failing through the pass. A user whose address Brevo
	// takes no contact for says nothing about the other calls, and doesn't
	// count. Non-positive never ends it.
	MaxConsecutiveFailures int
	// once Brevo answered for this many addresses or more, and took no contact
	// for more than MaxRefusedShare of them, a run returns an error at its end:
	// that is Brevo refusing addresses in general, not single bad ones. The
	// answers are counted over the runs of a pass, and on into the next pass
	// until they are this many, as a run between two sign-ups sees only a few.
	// The refusals known from before are left out: those addresses stay pending,
	// and once everybody else is synced a pass holds nothing else. Non-positive
	// never fails a run for it.
	MinRefusedShareAddresses int
	MaxRefusedShare          float64
}

func DefaultProductUpdatesInitialSyncSettings() *ProductUpdatesInitialSyncSettings {
	return &ProductUpdatesInitialSyncSettings{
		BatchSize:                25,
		Concurrency:              4,
		RunBudget:                90 * time.Second,
		CallsPerSecond:           6,
		MaxRetryAfterWait:        15 * time.Second,
		DefaultRetryAfter:        10 * time.Second,
		MaxRetryAfter:            10 * time.Minute,
		BacklogRunDelay:          5 * time.Second,
		IdleRunDelay:             5 * time.Minute,
		PassRestartInterval:      time.Hour,
		MarkerWriteTimeout:       10 * time.Second,
		MaxConsecutiveFailures:   10,
		MinRefusedShareAddresses: 50,
		MaxRefusedShare:          0.5,
	}
}

// ProductUpdatesInitialSyncPass is where a pass over the pending users stands
// between runs. The task carries it from one run to the next in its args. The
// zero value starts a pass.
type ProductUpdatesInitialSyncPass struct {
	// the last user the pass handled; nil before the first
	AfterUserId *server.Id `json:"after_user_id,omitempty"`
	// when the pass started from the first user id; zero before it did
	StartTime time.Time `json:"start_time,omitzero"`
	// the addresses Brevo has as a contact, since KnownRefused was last taken
	Made int `json:"made,omitempty"`
	// the addresses Brevo took no contact for, in this pass up to AfterUserId
	Refused int `json:"refused,omitempty"`
	// how many of a pass's refusals are known from before; nil until a first
	// whole pass counted them, and no run fails for its refusals before that
	KnownRefused *int `json:"known_refused,omitempty"`
}

// restart is the pass that starts over from the first user id after a whole
// one. The refusals of the whole pass are known from then on when it was the
// first, or when Brevo answered for enough addresses to judge by; the count
// goes on otherwise. The addresses still refused are counted again as the new
// pass gets to them.
func (self ProductUpdatesInitialSyncPass) restart(settings *ProductUpdatesInitialSyncSettings) ProductUpdatesInitialSyncPass {
	made, known := 0, self.Refused
	if self.KnownRefused != nil && self.Made+max(0, self.Refused-*self.KnownRefused) < settings.MinRefusedShareAddresses {
		made, known = self.Made, min(self.Refused, *self.KnownRefused)
	}
	return ProductUpdatesInitialSyncPass{Made: made, KnownRefused: &known}
}

// mostRefused is whether Brevo took no contact for most of the addresses
// (MaxRefusedShare), with a run's made and refused ones on top of the pass's.
func (self ProductUpdatesInitialSyncPass) mostRefused(made int, refused int, settings *ProductUpdatesInitialSyncSettings) bool {
	if self.KnownRefused == nil || settings.MinRefusedShareAddresses <= 0 {
		return false
	}
	newRefused := max(0, self.Refused+refused-*self.KnownRefused)
	answered := self.Made + made + newRefused
	return settings.MinRefusedShareAddresses <= answered && settings.MaxRefusedShare*float64(answered) < float64(newRefused)
}

// ProductUpdatesInitialSyncRun is what one run did, and what the next does.
type ProductUpdatesInitialSyncRun struct {
	// the pass state the next run continues from
	Pass ProductUpdatesInitialSyncPass
	// the run reached the last pending user of the pass
	PassDone bool
	// users whose every pending add Brevo accepted
	Synced int
	// users with an add that failed; the next pass tries them again
	Failed int
	// users with an address Brevo takes no contact for, and no other failure.
	// Their other addresses were added; the next pass tries them again.
	Refused int
	// users read who had nothing left to add when the run got to them: opted
	// out, suppressed or synced since the batch was read
	Skipped int
	// Brevo calls the run made
	Calls int
	// the wait a 429 asked for, when it ended the run; zero otherwise
	RetryAfter time.Duration
	// when the next run starts, from the end of this one
	NextRunDelay time.Duration
	// the bounded errors of the refused adds, joined; nil without any
	Err error
}

// productUpdatesSyncClock is the time a run reads and waits on: the wall clock
// in production, a fixture's in tests.
type productUpdatesSyncClock interface {
	Now() time.Time
	// Sleep waits d, or until ctx ends with its error.
	Sleep(ctx context.Context, d time.Duration) error
}

// productUpdatesWallClock is the production productUpdatesSyncClock.
type productUpdatesWallClock struct{}

func (self productUpdatesWallClock) Now() time.Time {
	return time.Now()
}

func (self productUpdatesWallClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// productUpdatesCallLimiter spaces a run's Brevo calls 1/CallsPerSecond apart
// across all of its users, and holds every call while a 429's wait lasts: the
// limit is the account's, not one caller's. Safe for concurrent use.
type productUpdatesCallLimiter struct {
	interval time.Duration

	stateLock sync.Mutex
	// the earliest start of the next call
	next time.Time
}

func newProductUpdatesCallLimiter(callsPerSecond float64) *productUpdatesCallLimiter {
	interval := time.Duration(0)
	if 0 < callsPerSecond {
		interval = time.Duration(float64(time.Second) / callsPerSecond)
	}
	return &productUpdatesCallLimiter{
		interval: interval,
	}
}

// acquire takes the next call's slot and waits for it. It takes none and
// returns false at once when the slot would start at or after deadline.
func (self *productUpdatesCallLimiter) acquire(ctx context.Context, clock productUpdatesSyncClock, deadline time.Time) (bool, error) {
	slot, ok := func() (time.Time, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		slot := clock.Now()
		if slot.Before(self.next) {
			slot = self.next
		}
		if !slot.Before(deadline) {
			return slot, false
		}
		self.next = slot.Add(self.interval)
		return slot, true
	}()
	if !ok {
		return false, nil
	}
	if wait := slot.Sub(clock.Now()); 0 < wait {
		if err := clock.Sleep(ctx, wait); err != nil {
			return false, err
		}
	}
	return true, nil
}

// pause holds every call that has not started until `until`.
func (self *productUpdatesCallLimiter) pause(until time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.next.Before(until) {
		self.next = until
	}
}

// brevoRateLimitWait is the wait a 429 asks for, as the run honors it: the
// wait it names (brevoRateLimitError.wait), else DefaultRetryAfter, and never
// more than MaxRetryAfter.
func brevoRateLimitWait(limited *brevoRateLimitError, now time.Time, settings *ProductUpdatesInitialSyncSettings) time.Duration {
	wait, ok := limited.wait(now)
	if !ok {
		wait = settings.DefaultRetryAfter
	}
	return max(0, min(wait, settings.MaxRetryAfter))
}

// productUpdatesInitialSyncNextRunDelay is when the run after one ends: after
// a 429's wait, soon while the pass has users left, and IdleRunDelay once it
// reached its last user.
func productUpdatesInitialSyncNextRunDelay(run *ProductUpdatesInitialSyncRun, settings *ProductUpdatesInitialSyncSettings) time.Duration {
	switch {
	case 0 < run.RetryAfter:
		return max(run.RetryAfter, settings.BacklogRunDelay)
	case run.PassDone:
		return settings.IdleRunDelay
	default:
		return settings.BacklogRunDelay
	}
}

// productUpdatesInitialSyncState is a run's shared tally and stop, written by
// its user workers. Safe for concurrent use.
type productUpdatesInitialSyncState struct {
	calls atomic.Int64

	stateLock sync.Mutex
	// the run starts nothing more: its budget ended, a 429 asked for a wait it
	// does not take, too many users failed in a row, or a worker failed
	stopped    bool
	retryAfter time.Duration
	// MaxConsecutiveFailures users failed in a row
	failing             bool
	consecutiveFailures int
	synced              int
	failed              int
	refused             int
	skipped             int
	// the addresses Brevo has as a contact, and the ones it takes no contact for
	madeContacts    int
	refusedContacts int
	// the refused adds' bounded errors
	errs []error
	// what failed a worker: the database, a panic
	workerErrs []error
}

func (self *productUpdatesInitialSyncState) stop() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stopped = true
}

func (self *productUpdatesInitialSyncState) stopForWait(retryAfter time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stopped = true
	self.retryAfter = max(self.retryAfter, retryAfter)
}

func (self *productUpdatesInitialSyncState) isStopped() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.stopped
}

func (self *productUpdatesInitialSyncState) addSynced() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.synced += 1
	self.consecutiveFailures = 0
}

func (self *productUpdatesInitialSyncState) addSkipped() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.skipped += 1
}

// addFailed counts a user with a refused add and keeps its errors. Too many in
// a row stop the run as failing.
func (self *productUpdatesInitialSyncState) addFailed(errs []error, maxConsecutiveFailures int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.failed += 1
	self.errs = append(self.errs, errs...)
	self.consecutiveFailures += 1
	if 0 < maxConsecutiveFailures && maxConsecutiveFailures <= self.consecutiveFailures {
		self.stopped = true
		self.failing = true
	}
}

// addRefused counts a user with an address Brevo takes no contact for and
// keeps its errors. The failures in a row stay as they are: the answer is
// about the address, not about Brevo's other calls.
func (self *productUpdatesInitialSyncState) addRefused(errs []error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refused += 1
	self.errs = append(self.errs, errs...)
}

func (self *productUpdatesInitialSyncState) addContact(made bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if made {
		self.madeContacts += 1
	} else {
		self.refusedContacts += 1
	}
}

func (self *productUpdatesInitialSyncState) contactCounts() (made int, refused int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.madeContacts, self.refusedContacts
}

// addWorkerError keeps what failed a worker and stops the run.
func (self *productUpdatesInitialSyncState) addWorkerError(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stopped = true
	self.workerErrs = append(self.workerErrs, err)
}

func (self *productUpdatesInitialSyncState) isFailing() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.failing || 0 < len(self.workerErrs)
}

// errProductUpdatesInitialSyncFailing ends a run in which the users failed in
// a row, so the task retries them with its backoff.
var errProductUpdatesInitialSyncFailing = errors.New("product-updates initial sync: every user failed")

// errProductUpdatesInitialSyncRefused is the error of a run at whose end Brevo
// took no contact for most addresses.
var errProductUpdatesInitialSyncRefused = errors.New("product-updates initial sync: most addresses were refused")

// syncInitialProductUpdatesRun is one run of the initial sync from pass. It
// returns an error when its context ends, when its users fail in a row
// (MaxConsecutiveFailures), when Brevo takes no contact for most addresses
// (MaxRefusedShare) or when the database fails; the task then retries
// from the pass it last recorded, and everything a user's markers record is
// skipped. A refused add of one user is in the run's Err, and the next pass
// tries the user again.
func syncInitialProductUpdatesRun(
	ctx context.Context,
	pass ProductUpdatesInitialSyncPass,
	settings *ProductUpdatesInitialSyncSettings,
	clock productUpdatesSyncClock,
) (*ProductUpdatesInitialSyncRun, error) {
	start := clock.Now()
	deadline := start.Add(settings.RunBudget)
	noMarketingCountries := model.Onboarding().MailPolicy().NoMarketingCountryCodes()
	if pass.StartTime.IsZero() {
		pass.StartTime = start
	}
	run := &ProductUpdatesInitialSyncRun{
		Pass: pass,
	}
	limiter := newProductUpdatesCallLimiter(settings.CallsPerSecond)
	state := &productUpdatesInitialSyncState{}
	batchSize := max(1, settings.BatchSize)
	concurrency := max(1, settings.Concurrency)

	var runErr error
	for {
		if err := ctx.Err(); err != nil {
			runErr = err
			break
		}
		if state.isStopped() || !clock.Now().Before(deadline) {
			break
		}
		after := server.Id{}
		if run.Pass.AfterUserId != nil {
			after = *run.Pass.AfterUserId
		}
		userIds := model.ListProductUpdatesInitialSyncUserIds(ctx, noMarketingCountries, after, batchSize)
		if len(userIds) == 0 {
			run.PassDone = true
			break
		}

		// the batch's users, concurrency at a time
		var next atomic.Int64
		var handled atomic.Int64
		var workers sync.WaitGroup
		for range min(concurrency, len(userIds)) {
			workers.Add(1)
			go server.HandleError(func() {
				defer workers.Done()
				for {
					i := int(next.Add(1)) - 1
					if len(userIds) <= i {
						return
					}
					if !syncInitialProductUpdatesUser(ctx, userIds[i], noMarketingCountries, settings, clock, deadline, limiter, state) {
						return
					}
					handled.Add(1)
				}
			}, func(err error) {
				state.addWorkerError(err)
			})
		}
		workers.Wait()

		// the cursor moves past a batch only when every user in it was
		// handled: a user the run stopped in is read again by the next run
		if int(handled.Load()) < len(userIds) || state.isFailing() {
			break
		}
		last := userIds[len(userIds)-1]
		run.Pass.AfterUserId = &last
		made, refused := state.contactCounts()
		run.Pass.Made = pass.Made + made
		run.Pass.Refused = pass.Refused + refused
	}

	func() {
		state.stateLock.Lock()
		defer state.stateLock.Unlock()
		run.Synced = state.synced
		run.Failed = state.failed
		run.Refused = state.refused
		run.Skipped = state.skipped
		run.RetryAfter = state.retryAfter
		run.Err = errors.Join(state.errs...)
		if state.failing {
			runErr = errors.Join(runErr, errProductUpdatesInitialSyncFailing, run.Err)
		}
		if pass.mostRefused(state.madeContacts, state.refusedContacts, settings) {
			runErr = errors.Join(runErr, errProductUpdatesInitialSyncRefused)
		}
		runErr = errors.Join(append([]error{runErr}, state.workerErrs...)...)
	}()
	run.Calls = int(state.calls.Load())
	if run.PassDone {
		// the next run looks after the last user for sign-ups since; a pass
		// that began PassRestartInterval ago starts over from the first user
		if settings.PassRestartInterval <= 0 || !clock.Now().Before(run.Pass.StartTime.Add(settings.PassRestartInterval)) {
			run.Pass = run.Pass.restart(settings)
		}
	}
	run.NextRunDelay = productUpdatesInitialSyncNextRunDelay(run, settings)
	glog.Infof(
		"[product_updates]initial sync run: synced=%d failed=%d refused=%d skipped=%d calls=%d pass_done=%t retry_after=%s next_run=%s\n",
		run.Synced,
		run.Failed,
		run.Refused,
		run.Skipped,
		run.Calls,
		run.PassDone,
		run.RetryAfter,
		run.NextRunDelay,
	)
	return run, runErr
}

// syncInitialProductUpdatesUser adds what is left for one user, read now, and
// records what Brevo accepted. It returns false when the run stopped before
// it was done with the user.
func syncInitialProductUpdatesUser(
	ctx context.Context,
	userId server.Id,
	noMarketingCountries []string,
	settings *ProductUpdatesInitialSyncSettings,
	clock productUpdatesSyncClock,
	deadline time.Time,
	limiter *productUpdatesCallLimiter,
	state *productUpdatesInitialSyncState,
) bool {
	if state.isStopped() || ctx.Err() != nil || !clock.Now().Before(deadline) {
		return false
	}
	// read when the sync gets to the user, not when its batch was read: an
	// opt-out since leaves the user out
	user := model.GetProductUpdatesInitialSyncUser(ctx, userId, noMarketingCountries)
	if user.Empty() {
		state.addSkipped()
		return true
	}

	stopped := false
	// one Brevo call under the limiter; stopped when the run stops instead
	call := func(f func() error) error {
		for {
			if err := ctx.Err(); err != nil {
				stopped = true
				return err
			}
			if state.isStopped() {
				stopped = true
				return nil
			}
			ok, err := limiter.acquire(ctx, clock, deadline)
			if err != nil {
				stopped = true
				return err
			}
			if !ok {
				state.stop()
				stopped = true
				return nil
			}
			// another user's 429 may have ended the run while this one waited
			if state.isStopped() {
				stopped = true
				return nil
			}
			state.calls.Add(1)
			err = f()
			var limited *brevoRateLimitError
			if !errors.As(err, &limited) {
				return err
			}
			now := clock.Now()
			wait := brevoRateLimitWait(limited, now, settings)
			limiter.pause(now.Add(wait))
			if wait <= settings.MaxRetryAfterWait && now.Add(wait).Before(deadline) {
				continue
			}
			state.stopForWait(wait)
			stopped = true
			return nil
		}
	}
	// the addresses Brevo takes no contact for: the others go on, and what
	// these are for stays unrecorded, so the next pass asks for them again
	var refusals []error
	// the contact once for each address, made or refused, then its lists
	contacts := map[string]error{}
	addContact := func(email string) error {
		if err, ok := contacts[email]; ok {
			return err
		}
		err := call(func() error {
			return BrevoAddContact(ctx, email)
		})
		switch {
		case stopped:
		case err == nil:
			contacts[email] = nil
			state.addContact(true)
		case isBrevoRefusedContact(err):
			contacts[email] = err
			refusals = append(refusals, err)
			state.addContact(false)
			glog.Warningf("[product_updates]initial sync goes on without %s: %s\n", maskEmail(email), err)
		}
		return err
	}
	addToList := func(email string, listId int) error {
		if err := addContact(email); err != nil || stopped {
			return err
		}
		return call(func() error {
			return brevoAddContactToList(ctx, email, listId)
		})
	}

	var errs []error
	// new_networks: every address, for each pending network
	networkIds := user.NetworkIds
	if 0 < len(networkIds) {
		for _, email := range user.Emails {
			err := addToList(email, newNetworksListId())
			if stopped {
				networkIds = nil
				break
			}
			if isBrevoRefusedContact(err) {
				networkIds = nil
				continue
			}
			if err != nil {
				// the network stays unrecorded, and the next pass adds every
				// address again: add no more of them now
				errs = append(errs, err)
				networkIds = nil
				glog.Warningf("[product_updates]initial sync could not add %s to new networks: %s\n", maskEmail(email), err)
				break
			}
		}
	}
	// network_users: each pending login, each address once
	logins := []*model.ProductUpdatesInitialSyncLogin{}
	if !stopped {
		added := map[string]bool{}
		refused := map[string]bool{}
		for _, login := range user.Logins {
			switch {
			case added[login.Email]:
				logins = append(logins, login)
				continue
			case refused[login.Email]:
				continue
			}
			err := addToList(login.Email, productUpdatesListId())
			if stopped {
				break
			}
			if isBrevoRefusedContact(err) {
				refused[login.Email] = true
				continue
			}
			if err != nil {
				errs = append(errs, err)
				refused[login.Email] = true
				glog.Warningf("[product_updates]initial sync could not add %s to product updates: %s\n", maskEmail(login.Email), err)
				continue
			}
			added[login.Email] = true
			logins = append(logins, login)
		}
	}

	if 0 < len(networkIds) || 0 < len(logins) {
		// recorded even when the run's context just ended: Brevo accepted
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settings.MarkerWriteTimeout)
		defer cancel()
		server.Tx(recordCtx, func(tx server.PgTx) {
			subscribed := model.SetProductUpdatesInitialSyncMarkersInTx(tx, recordCtx, userId, networkIds, logins, noMarketingCountries)
			if !subscribed {
				// opted out or suppressed since the sync read the user: the
				// per-user sync takes the addresses off the lists
				clientSession := session.NewLocalClientSession(recordCtx, "", nil)
				defer clientSession.Cancel()
				ScheduleSyncProductUpdatesForUser(clientSession, userId, tx)
			}
		})
		if glog.V(2) {
			for _, email := range user.Emails {
				glog.Infof("[product_updates]initial sync added %s\n", maskEmail(email))
			}
		}
	}

	if stopped {
		return false
	}
	switch {
	case 0 < len(errs):
		state.addFailed(append(errs, refusals...), settings.MaxConsecutiveFailures)
	case 0 < len(refusals):
		state.addRefused(refusals)
	default:
		state.addSynced()
	}
	return true
}

// SyncInitialProductUpdatesTask is one run of the initial sync for its task:
// from pass, with the default settings and the wall clock.
func SyncInitialProductUpdatesTask(ctx context.Context, pass ProductUpdatesInitialSyncPass) (*ProductUpdatesInitialSyncRun, error) {
	return syncInitialProductUpdatesRun(ctx, pass, DefaultProductUpdatesInitialSyncSettings(), productUpdatesWallClock{})
}

// SyncInitialProductUpdates runs one whole pass of the initial sync, from the
// first user id, run after run, and waits out a 429's wait between runs
// (bringyourctl product-updates sync). It returns the refused adds' errors,
// joined; everything Brevo accepted is recorded either way, and a repeat
// sends only what is left. The task runs one run at a time instead
// (SyncInitialProductUpdatesTask).
func SyncInitialProductUpdates(ctx context.Context) error {
	settings := DefaultProductUpdatesInitialSyncSettings()
	clock := productUpdatesWallClock{}
	pass := ProductUpdatesInitialSyncPass{}
	var errs []error
	for {
		run, err := syncInitialProductUpdatesRun(ctx, pass, settings, clock)
		if run != nil && run.Err != nil {
			errs = append(errs, run.Err)
		}
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if run.PassDone {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if 0 < run.RetryAfter {
			if err := clock.Sleep(ctx, run.RetryAfter); err != nil {
				return errors.Join(append(errs, err)...)
			}
		}
		pass = run.Pass
	}
}
