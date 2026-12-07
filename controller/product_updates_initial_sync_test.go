package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
)

// fakeProductUpdatesSyncClock is a productUpdatesSyncClock that never waits:
// Sleep moves its time and records the wait.
type fakeProductUpdatesSyncClock struct {
	stateLock sync.Mutex
	now       time.Time
	sleeps    []time.Duration
}

func newFakeProductUpdatesSyncClock() *fakeProductUpdatesSyncClock {
	return &fakeProductUpdatesSyncClock{
		now: time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC),
	}
}

func (self *fakeProductUpdatesSyncClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *fakeProductUpdatesSyncClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < d {
		self.now = self.now.Add(d)
		self.sleeps = append(self.sleeps, d)
	}
	return nil
}

// The settings the run tests drive: one user at a time, unpaced, with no
// budget to end a run early.
func testProductUpdatesInitialSyncSettings() *ProductUpdatesInitialSyncSettings {
	settings := DefaultProductUpdatesInitialSyncSettings()
	settings.BatchSize = 2
	settings.Concurrency = 1
	settings.CallsPerSecond = 0
	settings.RunBudget = time.Hour
	settings.MaxRetryAfterWait = 30 * time.Second
	return settings
}

// brevoInitialSyncFixture is a fake Brevo for the initial sync: the contacts
// and list memberships of any address, answered as the provider answers the
// sync's calls (a duplicate contact and an add to a list the address is on are
// refusals the sync treats as done). It counts the adds it answered as done,
// per list and address, and the fixture clock's time at each request. A hook
// may answer a request first.
type brevoInitialSyncFixture struct {
	clock *fakeProductUpdatesSyncClock

	stateLock sync.Mutex
	contacts  map[string]bool
	lists     map[int]map[string]bool
	// the adds answered as done (added, or already on the list), by list and address
	listAdds map[int]map[string]int
	// every address a request named
	addresses map[string]bool
	arrivals  []time.Time
	requests  int

	// answers the request instead of the fake when it returns true. listId is
	// 0 for a contact request.
	hook func(w http.ResponseWriter, listId int, email string) bool
}

func newBrevoInitialSyncFixture(t *testing.T, clock *fakeProductUpdatesSyncClock) *brevoInitialSyncFixture {
	fixture := &brevoInitialSyncFixture{
		clock:     clock,
		contacts:  map[string]bool{},
		lists:     map[int]map[string]bool{},
		listAdds:  map[int]map[string]int{},
		addresses: map[string]bool{},
	}
	newBrevoProtocolTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listId := 0
		email := ""
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v3/contacts":
			var args BrevoContactArgs
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
				t.Error("invalid contact request")
				writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoContactResult{Code: "invalid_json"})
				return
			}
			email = args.Email
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v3/contacts/lists/") && strings.HasSuffix(r.URL.Path, "/contacts/add"):
			id, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v3/contacts/lists/"), "/contacts/add"))
			var args BrevoListArgs
			if err != nil || json.NewDecoder(r.Body).Decode(&args) != nil || len(args.Emails) != 1 {
				t.Error("invalid list request", r.URL.Path)
				writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoListResult{Code: "invalid_json"})
				return
			}
			listId = id
			email = args.Emails[0]
		default:
			t.Error("unexpected Brevo request", r.Method, r.URL.Path)
			writeBrevoFixtureJson(w, http.StatusNotFound, BrevoContactResult{Code: "not_found"})
			return
		}
		func() {
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			fixture.requests += 1
			fixture.addresses[email] = true
			fixture.arrivals = append(fixture.arrivals, clock.Now())
		}()
		if hook := fixture.hook; hook != nil && hook(w, listId, email) {
			return
		}
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if listId == 0 {
			if fixture.contacts[email] {
				writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoContactResult{Code: "duplicate_parameter"})
				return
			}
			fixture.contacts[email] = true
			writeBrevoFixtureJson(w, http.StatusCreated, BrevoContactResult{Id: 1})
			return
		}
		if fixture.listAdds[listId] == nil {
			fixture.listAdds[listId] = map[string]int{}
			fixture.lists[listId] = map[string]bool{}
		}
		if !fixture.contacts[email] {
			// the provider refuses an absent contact as it does an address on the list
			writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoListResult{Code: "invalid_parameter"})
			return
		}
		fixture.listAdds[listId][email] += 1
		if fixture.lists[listId][email] {
			writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoListResult{Code: "invalid_parameter"})
			return
		}
		fixture.lists[listId][email] = true
		writeBrevoFixtureJson(w, http.StatusOK, BrevoListResult{Contacts: &BrevoListResultContacts{Success: []string{email}}})
	}))
	return fixture
}

func writeBrevoFixtureJson(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(value)
}

// adds is how many adds of the address to the list were answered as done.
func (self *brevoInitialSyncFixture) adds(listId int, email string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.listAdds[listId][email]
}

func (self *brevoInitialSyncFixture) reached(email string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.addresses[email]
}

func (self *brevoInitialSyncFixture) requestCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.requests
}

func (self *brevoInitialSyncFixture) arrivalTimes() []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.arrivals)
}

// The two lists of the tests, in place of the config's.
const (
	testNewNetworksListId   = 101
	testNetworkUsersListId  = 102
	testProductUpdatesUsers = 4
)

func useTestProductUpdatesLists(tb testing.TB) {
	previousNetworks, previousUpdates := newNetworksListId, productUpdatesListId
	newNetworksListId, productUpdatesListId = func() int { return testNewNetworksListId }, func() int { return testNetworkUsersListId }
	tb.Cleanup(func() {
		newNetworksListId, productUpdatesListId = previousNetworks, previousUpdates
	})
}

// productUpdatesTestUser is a sign-up the initial sync tests create: its
// network, its admin and the admin's email login.
type productUpdatesTestUser struct {
	networkId server.Id
	userId    server.Id
	email     string
}

// Creates count sign-ups with product updates on, in user id order.
func createSubscribedProductUpdatesUsers(ctx context.Context, name string, count int) []*productUpdatesTestUser {
	users := []*productUpdatesTestUser{}
	for i := range count {
		user := &productUpdatesTestUser{
			networkId: server.NewId(),
			userId:    server.NewId(),
		}
		user.email = model.Testing_CreateNetwork(ctx, user.networkId, name+"-"+strconv.Itoa(i), user.userId)
		model.AccountPreferencesSetForNetwork(ctx, user.networkId, true)
		users = append(users, user)
	}
	slices.SortFunc(users, func(a *productUpdatesTestUser, b *productUpdatesTestUser) int {
		switch {
		case a.userId.Less(b.userId):
			return -1
		case b.userId.Less(a.userId):
			return 1
		default:
			return 0
		}
	})
	return users
}

// The markers of the user's network (new_networks) and logins (network_users).
func productUpdatesMarkers(tb testing.TB, ctx context.Context, user *productUpdatesTestUser) (network bool, login bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT
				(SELECT product_updates_sync FROM network WHERE network_id = $1),
				(SELECT bool_and(product_updates_sync) FROM network_user_auth_password WHERE user_id = $2)`,
			user.networkId,
			user.userId,
		).Scan(&network, &login))
	})
	return
}

// Runs the sync from pass until the pass reaches its last user.
func runProductUpdatesInitialSyncPass(tb testing.TB, ctx context.Context, pass ProductUpdatesInitialSyncPass, settings *ProductUpdatesInitialSyncSettings, clock productUpdatesSyncClock) []*ProductUpdatesInitialSyncRun {
	tb.Helper()
	runs := []*ProductUpdatesInitialSyncRun{}
	for range 100 {
		run, err := syncInitialProductUpdatesRun(ctx, pass, settings, clock)
		if err != nil {
			tb.Fatal("run failed:", err)
		}
		runs = append(runs, run)
		if run.PassDone {
			return runs
		}
		pass = run.Pass
	}
	tb.Fatal("the pass did not reach its end")
	return nil
}

// A run that ends mid-way, as every run did at the task's two minutes, keeps
// what Brevo accepted: the next run adds only what is left, and no address is
// added to a list twice. The sync recorded its markers only after a shard of
// thousands of users, so a run cut short recorded nothing and the next run
// sent the same users again (2026-12-07: 1,557 failed runs, ~25k opted-in
// sign-ups since 11-09 never on the list).
func TestInitialProductUpdatesResumeWhereAnInterruptedRunStopped(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		users := createSubscribedProductUpdatesUsers(ctx, "synthetic-resume", testProductUpdatesUsers)
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)

		runCtx, cancelRun := context.WithCancel(ctx)
		defer cancelRun()
		// the first run ends after three adds, as the task's limit ends it:
		// its context ends, and nothing after reaches the provider
		var interrupted atomic.Bool
		var firstRun atomic.Bool
		firstRun.Store(true)
		answered := 0
		var answeredLock sync.Mutex
		brevo.hook = func(w http.ResponseWriter, listId int, email string) bool {
			if !firstRun.Load() {
				return false
			}
			answeredLock.Lock()
			defer answeredLock.Unlock()
			if interrupted.Load() || 3 <= answered {
				if interrupted.CompareAndSwap(false, true) {
					cancelRun()
				}
				writeBrevoFixtureJson(w, http.StatusServiceUnavailable, BrevoListResult{Code: "synthetic_unavailable"})
				return true
			}
			if listId != 0 {
				answered += 1
			}
			return false
		}

		settings := testProductUpdatesInitialSyncSettings()
		if _, err := syncInitialProductUpdatesRun(runCtx, ProductUpdatesInitialSyncPass{}, settings, clock); err == nil {
			tb.Fatal("the interrupted run reported success")
		}
		if !interrupted.Load() {
			tb.Fatal("the first run was not interrupted")
		}
		firstRun.Store(false)

		// the task retries from the pass it last recorded: the start
		runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, settings, clock)

		for _, user := range users {
			for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
				if adds := brevo.adds(listId, user.email); adds != 1 {
					tb.Fatalf("list %d got user %s %d times, want once", listId, user.userId, adds)
				}
			}
			if network, login := productUpdatesMarkers(tb, ctx, user); !network || !login {
				tb.Fatal("markers after the pass", user.userId, network, login)
			}
		}
	})
}

// A 429 that asks for a wait the run can afford is waited out on the run's
// clock, and the refused add is sent again after it, before anything else.
// The sync went on calling at once, ten callers in parallel, and failed the
// refused users.
func TestInitialProductUpdatesWaitOutRetryAfter(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		users := createSubscribedProductUpdatesUsers(ctx, "synthetic-retry-after", 2)
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)

		var limited atomic.Bool
		// the index of the refused request among the arrivals
		var limitedRequest atomic.Int64
		brevo.hook = func(w http.ResponseWriter, listId int, email string) bool {
			if listId == 0 || !limited.CompareAndSwap(false, true) {
				return false
			}
			limitedRequest.Store(int64(brevo.requestCount() - 1))
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}

		runs := runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, testProductUpdatesInitialSyncSettings(), clock)
		if !limited.Load() {
			tb.Fatal("no request was refused")
		}
		arrivals := brevo.arrivalTimes()
		refused := int(limitedRequest.Load())
		if len(arrivals) <= refused+1 {
			tb.Fatal("nothing was sent after the 429")
		}
		if waited := arrivals[refused+1].Sub(arrivals[refused]); waited < 7*time.Second {
			tb.Fatalf("the next call went %s after a 429 that asked for 7s", waited)
		}
		for _, run := range runs {
			if run.RetryAfter != 0 || run.Failed != 0 {
				tb.Fatal("a wait the run could afford ended it or failed a user", run.RetryAfter, run.Failed)
			}
		}
		for _, user := range users {
			for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
				if adds := brevo.adds(listId, user.email); adds != 1 {
					tb.Fatalf("list %d got user %s %d times, want once", listId, user.userId, adds)
				}
			}
		}
	})
}

// A 429 that asks for a longer wait than the run waits ends the run at once:
// no other call goes, and the next run is scheduled after the wait. The sync
// went on with every other user, each refused again.
func TestInitialProductUpdatesEndTheRunOnALongRetryAfter(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		users := createSubscribedProductUpdatesUsers(ctx, "synthetic-long-retry-after", 3)
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)
		brevo.hook = func(w http.ResponseWriter, listId int, email string) bool {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}

		run, err := syncInitialProductUpdatesRun(ctx, ProductUpdatesInitialSyncPass{}, testProductUpdatesInitialSyncSettings(), clock)
		if err != nil {
			tb.Fatal("a rate limit failed the run:", err)
		}
		if requests := brevo.requestCount(); requests != 1 {
			tb.Fatal("calls after a 429 that asked for ten minutes:", requests)
		}
		if run.PassDone || run.RetryAfter != 10*time.Minute || run.NextRunDelay < 10*time.Minute {
			tb.Fatal("the run did not end for the wait", run.PassDone, run.RetryAfter, run.NextRunDelay)
		}
		for _, user := range users {
			if network, login := productUpdatesMarkers(tb, ctx, user); network || login {
				tb.Fatal("a refused user was recorded", user.userId)
			}
		}
	})
}

// Only users subscribed when the sync gets to them reach Brevo: product
// updates on, marketing not suppressed, a sign-up country that gets marketing.
// The sync read every user once, at the start of a run that then went on for
// minutes, and added a user who had opted out since. A user who opts out
// after the add gets the per-user sync, which takes the address off the lists.
func TestInitialProductUpdatesAddOnlyUsersSubscribedWhenSent(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		users := createSubscribedProductUpdatesUsers(ctx, "synthetic-subscribed", 6)
		// in user id order: subscribed throughout; opts out once the run
		// started; opts out while its add is in flight; opted out; suppressed;
		// a no-marketing sign-up country
		subscribed, optsOut, optsOutAfterAdd, optedOut, suppressed, noMarketing := users[0], users[1], users[2], users[3], users[4], users[5]
		model.AccountPreferencesSetForNetwork(ctx, optedOut.networkId, false)
		server.Tx(ctx, func(tx server.PgTx) {
			model.SuppressNetworkMarketingInTx(tx, ctx, suppressed.networkId, "complained", server.NowUtc())
		})
		model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{NetworkId: noMarketing.networkId, CreatedAt: server.NowUtc(), Email: true, Country: "IR"})

		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)
		var started atomic.Bool
		brevo.hook = func(w http.ResponseWriter, listId int, email string) bool {
			if started.CompareAndSwap(false, true) {
				model.AccountPreferencesSetForNetwork(ctx, optsOut.networkId, false)
			}
			if email == optsOutAfterAdd.email && listId == testNetworkUsersListId {
				model.AccountPreferencesSetForNetwork(ctx, optsOutAfterAdd.networkId, false)
			}
			return false
		}

		runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, testProductUpdatesInitialSyncSettings(), clock)

		for _, user := range []*productUpdatesTestUser{optsOut, optedOut, suppressed, noMarketing} {
			if brevo.reached(user.email) {
				tb.Fatal("a user not subscribed when the sync got to it reached Brevo", user.userId)
			}
		}
		for _, user := range []*productUpdatesTestUser{subscribed, optsOutAfterAdd} {
			for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
				if adds := brevo.adds(listId, user.email); adds != 1 {
					tb.Fatalf("list %d got user %s %d times, want once", listId, user.userId, adds)
				}
			}
			if network, login := productUpdatesMarkers(tb, ctx, user); !network || !login {
				tb.Fatal("an accepted add was not recorded", user.userId, network, login)
			}
		}
		if _, queued := pendingProductUpdatesSyncs(ctx)[task.RunOnce("sync_product_updates_for_user", optsOutAfterAdd.userId).String()]; !queued {
			tb.Fatal("a user who opted out during the add got no per-user sync to take the address off")
		}
	})
}
