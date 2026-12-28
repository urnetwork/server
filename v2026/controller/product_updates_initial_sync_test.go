package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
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

// refuseTestContacts answers each address's add-contact as Brevo answers one it
// takes no contact for, and counts how often each was asked.
func refuseTestContacts(brevo *brevoInitialSyncFixture, emails ...string) (asked func(email string) int) {
	var stateLock sync.Mutex
	counts := map[string]int{}
	brevo.hook = func(w http.ResponseWriter, listId int, email string) bool {
		if listId != 0 || !slices.Contains(emails, email) {
			return false
		}
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			counts[email] += 1
		}()
		writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoContactResult{Code: "invalid_parameter"})
		return true
	}
	return func(email string) int {
		stateLock.Lock()
		defer stateLock.Unlock()
		return counts[email]
	}
}

// Addresses Brevo takes no contact for hold up nobody behind them, however
// many there are in a row: the pass reaches its end and the users after them are
// on the lists. Each refused address is asked for once a pass and stays pending,
// so it gets on the lists once Brevo takes it.
func TestInitialProductUpdatesGoOnPastRefusedContacts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		settings := testProductUpdatesInitialSyncSettings()
		users := createSubscribedProductUpdatesUsers(ctx, "synthetic-refused", settings.MaxConsecutiveFailures+2)
		refused, others := users[:settings.MaxConsecutiveFailures], users[settings.MaxConsecutiveFailures:]
		emails := []string{}
		for _, user := range refused {
			emails = append(emails, user.email)
		}
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)
		asked := refuseTestContacts(brevo, emails...)

		synced, failed, left := 0, 0, 0
		for _, run := range runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, settings, clock) {
			synced += run.Synced
			failed += run.Failed
			left += run.Refused
		}
		if synced != len(others) || failed != 0 || left != len(refused) {
			tb.Fatalf("the pass synced %d, failed %d and left out %d users, want %d, 0 and %d", synced, failed, left, len(others), len(refused))
		}
		for _, user := range others {
			for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
				if adds := brevo.adds(listId, user.email); adds != 1 {
					tb.Fatalf("list %d got user %s %d times, want once", listId, user.userId, adds)
				}
			}
			if network, login := productUpdatesMarkers(tb, ctx, user); !network || !login {
				tb.Fatal("markers after the pass", user.userId, network, login)
			}
		}
		for _, user := range refused {
			if n := asked(user.email); n != 1 {
				tb.Fatalf("a refused address was asked for %d times in the pass, want once", n)
			}
			if network, login := productUpdatesMarkers(tb, ctx, user); network || login {
				tb.Fatal("a refused address was recorded as added", user.userId, network, login)
			}
		}

		brevo.hook = nil
		runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, settings, clock)
		for _, user := range users {
			for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
				if adds := brevo.adds(listId, user.email); adds != 1 {
					tb.Fatalf("list %d got user %s %d times once every address was taken, want once", listId, user.userId, adds)
				}
			}
			if network, login := productUpdatesMarkers(tb, ctx, user); !network || !login {
				tb.Fatal("markers once every address was taken", user.userId, network, login)
			}
		}
	})
}

// Refused addresses stay pending, so a pass can hold nothing else. That is no
// sign that Brevo refuses every address, however many they are: the first pass
// only counts them, no later run fails for them, and a new sign-up behind them
// gets on the lists.
func TestInitialProductUpdatesAddASignUpBehindKnownRefusedContacts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		settings := testProductUpdatesInitialSyncSettings()
		settings.MaxConsecutiveFailures = 3
		settings.MinRefusedShareAddresses = 4
		settings.PassRestartInterval = 0
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)
		emails := []string{}
		for _, user := range createSubscribedProductUpdatesUsers(ctx, "synthetic-known", settings.MinRefusedShareAddresses+2) {
			emails = append(emails, user.email)
		}
		refuseTestContacts(brevo, emails...)

		pass := ProductUpdatesInitialSyncPass{}
		for i := range 3 {
			runs := runProductUpdatesInitialSyncPass(tb, ctx, pass, settings, clock)
			pass = runs[len(runs)-1].Pass
			if pass.AfterUserId != nil || pass.KnownRefused == nil || *pass.KnownRefused != len(emails) {
				tb.Fatalf("pass %d: the next one doesn't know the %d refused addresses: %+v", i, len(emails), pass)
			}
		}

		user := createSubscribedProductUpdatesUsers(ctx, "synthetic-behind-known", 1)[0]
		runProductUpdatesInitialSyncPass(tb, ctx, pass, settings, clock)
		for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
			if adds := brevo.adds(listId, user.email); adds != 1 {
				tb.Fatalf("list %d got the new sign-up %d times, want once", listId, adds)
			}
		}
	})
}

// Brevo starts to refuse every address while the sync runs from sign-up to
// sign-up. Each run sees only a few of them, and the count over the pass still
// fails one. What Brevo accepted is recorded, and the sync goes on by itself
// once Brevo takes the addresses.
func TestInitialProductUpdatesFailTheRunWhenMostContactsAreRefused(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		settings := testProductUpdatesInitialSyncSettings()
		settings.MinRefusedShareAddresses = 6
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)

		// the first whole pass, with nobody pending: no refusal is known
		settings.PassRestartInterval = 0
		runs := runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, settings, clock)
		pass := runs[len(runs)-1].Pass
		settings.PassRestartInterval = time.Hour

		accepted := createSubscribedProductUpdatesUsers(ctx, "synthetic-accepted", 2)
		runs = runProductUpdatesInitialSyncPass(tb, ctx, pass, settings, clock)
		pass = runs[len(runs)-1].Pass

		refused := []*productUpdatesTestUser{}
		emails := []string{}
		for i := range 3 {
			for _, user := range createSubscribedProductUpdatesUsers(ctx, fmt.Sprintf("synthetic-most-%d", i), 2) {
				refused = append(refused, user)
				emails = append(emails, user.email)
			}
			refuseTestContacts(brevo, emails...)
			run, err := syncInitialProductUpdatesRun(ctx, pass, settings, clock)
			// 2 accepted and 4 refused are enough to judge by, and most of them refused
			if fails := i == 1 || i == 2; errors.Is(err, errProductUpdatesInitialSyncRefused) != fails || !fails && err != nil {
				tb.Fatalf("%d refused after %d accepted: the run fails %t, want %t: %v", len(refused), len(accepted), err != nil, fails, err)
			}
			if err == nil {
				pass = run.Pass
			}
		}
		for _, user := range accepted {
			if network, login := productUpdatesMarkers(tb, ctx, user); !network || !login {
				tb.Fatal("an accepted address was not recorded", user.userId, network, login)
			}
		}

		// a failed run saves no pass: the sync goes on from the one before it
		brevo.hook = nil
		runs = runProductUpdatesInitialSyncPass(tb, ctx, pass, settings, clock)
		runProductUpdatesInitialSyncPass(tb, ctx, runs[len(runs)-1].Pass.restart(settings), settings, clock)
		for _, user := range refused {
			if network, login := productUpdatesMarkers(tb, ctx, user); !network || !login {
				tb.Fatal("markers once every address was taken", user.userId, network, login)
			}
		}
	})
}

// Runs the refusal rule with production's settings: a run every IdleRunDelay, a
// pass that starts over every PassRestartInterval, and answers(run) new
// addresses made and refused. A refused address is asked for again in every
// later pass. Returns the time of the run that fails, or false when none does
// in two days.
func simulateInitialSyncRefusals(pass ProductUpdatesInitialSyncPass, refusedBefore int, answers func(at time.Duration) (made int, refused int)) (time.Duration, bool) {
	settings := DefaultProductUpdatesInitialSyncSettings()
	pending, asked := refusedBefore, 0
	passStart := time.Duration(0)
	for at := time.Duration(0); at < 48*time.Hour; at += settings.IdleRunDelay {
		made, refused := answers(at)
		pending += refused
		if pass.mostRefused(made, pending-asked, settings) {
			return at, true
		}
		pass.Made += made
		pass.Refused += pending - asked
		asked = pending
		if settings.PassRestartInterval <= at-passStart {
			pass = pass.restart(settings)
			asked = 0
			passStart = at + settings.IdleRunDelay
		}
	}
	return 0, false
}

// Both sides of the limit, and how the count behaves over the runs of two days.
func TestProductUpdatesInitialSyncMostRefused(t *testing.T) {
	settings := DefaultProductUpdatesInitialSyncSettings()
	least := settings.MinRefusedShareAddresses
	half := least / 2
	known := func(n int) *int { return &n }
	for _, c := range []struct {
		name    string
		pass    ProductUpdatesInitialSyncPass
		made    int
		refused int
		want    bool
	}{
		{name: "nothing known yet", refused: 10 * least},
		{name: "too few addresses", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(0)}, refused: least - 1},
		{name: "as many as it takes, all refused", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(0)}, refused: least, want: true},
		{name: "half refused", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(0)}, made: half, refused: half},
		{name: "more than half refused", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(0)}, made: half - 1, refused: half + 1, want: true},
		{name: "all known", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(2 * least)}, refused: 2 * least},
		{name: "known and too few new", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(2 * least)}, refused: 3*least - 1},
		{name: "known and enough new", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(2 * least)}, refused: 3 * least, want: true},
		{name: "refused in earlier runs", pass: ProductUpdatesInitialSyncPass{Refused: least - 2, KnownRefused: known(0)}, refused: 2, want: true},
		{name: "accepted in earlier runs", pass: ProductUpdatesInitialSyncPass{Made: least, KnownRefused: known(0)}, refused: least},
	} {
		if got := c.pass.mostRefused(c.made, c.refused, settings); got != c.want {
			t.Errorf("%s: %d made and %d refused fail the run: %t, want %t", c.name, c.made, c.refused, got, c.want)
		}
	}
	off := DefaultProductUpdatesInitialSyncSettings()
	off.MinRefusedShareAddresses = 0
	if (ProductUpdatesInitialSyncPass{KnownRefused: known(0)}).mostRefused(0, 1000, off) {
		t.Error("the limit is off and failed a run")
	}

	const change = 5 * time.Hour
	for _, perRun := range []int{2, 3, 8, 20, least - 1, least} {
		at, failed := simulateInitialSyncRefusals(ProductUpdatesInitialSyncPass{KnownRefused: known(30)}, 30, func(at time.Duration) (int, int) {
			if at < change {
				return perRun, 0
			}
			return 0, perRun
		})
		if !failed || at < change || change+2*settings.PassRestartInterval < at {
			t.Errorf("%d sign-ups a run, all refused from %s on: failed %t at %s", perRun, change, failed, at)
		}
	}
	for _, c := range []struct {
		name          string
		pass          ProductUpdatesInitialSyncPass
		refusedBefore int
		made          int
		refused       int
	}{
		{name: "only known ones", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(6 * least)}, refusedBefore: 6 * least},
		{name: "known ones and a sign-up a run", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(6 * least)}, refusedBefore: 6 * least, made: 1},
		{name: "one in ten refused", pass: ProductUpdatesInitialSyncPass{KnownRefused: known(10)}, refusedBefore: 10, made: 9, refused: 1},
		{name: "the first pass finds many", refusedBefore: 6 * least, made: 1},
	} {
		if at, failed := simulateInitialSyncRefusals(c.pass, c.refusedBefore, func(time.Duration) (int, int) {
			return c.made, c.refused
		}); failed {
			t.Errorf("%s: a run failed at %s", c.name, at)
		}
	}
}

// The pass state in the task's args as the workers before it wrote and as they
// read it: a pass without the counts judges nothing until it was whole.
func TestProductUpdatesInitialSyncPassArgs(t *testing.T) {
	var before ProductUpdatesInitialSyncPass
	if err := json.Unmarshal([]byte(`{"start_time":"2026-01-02T03:04:05Z"}`), &before); err != nil || before.KnownRefused != nil {
		t.Fatal("args without the counts", before.KnownRefused, err)
	}
	none := 0
	bytes, err := json.Marshal(ProductUpdatesInitialSyncPass{Made: 3, KnownRefused: &none})
	if err != nil {
		t.Fatal(err)
	}
	var after ProductUpdatesInitialSyncPass
	if err := json.Unmarshal(bytes, &after); err != nil || after.Made != 3 || after.KnownRefused == nil || *after.KnownRefused != 0 {
		t.Fatalf("no known refusals became unknown: %s %+v %v", bytes, after, err)
	}
}

// A run still ends when Brevo fails every user it could add, also with refused
// addresses among them.
func TestInitialProductUpdatesEndTheRunWhenEveryAddFails(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		settings := testProductUpdatesInitialSyncSettings()
		settings.MaxConsecutiveFailures = 3
		users := createSubscribedProductUpdatesUsers(ctx, "synthetic-unavailable", 8)
		refused := map[string]bool{}
		for i, user := range users {
			refused[user.email] = i%2 == 0
		}
		clock := newFakeProductUpdatesSyncClock()
		brevo := newBrevoInitialSyncFixture(t, clock)
		brevo.hook = func(w http.ResponseWriter, listId int, email string) bool {
			if refused[email] {
				writeBrevoFixtureJson(w, http.StatusBadRequest, BrevoContactResult{Code: "invalid_parameter"})
			} else {
				writeBrevoFixtureJson(w, http.StatusServiceUnavailable, BrevoContactResult{Code: "synthetic_unavailable"})
			}
			return true
		}

		run, err := syncInitialProductUpdatesRun(ctx, ProductUpdatesInitialSyncPass{}, settings, clock)
		if !errors.Is(err, errProductUpdatesInitialSyncFailing) {
			tb.Fatal("the run did not end as failing:", err)
		}
		if run.PassDone || run.Failed != settings.MaxConsecutiveFailures {
			tb.Fatalf("the run failed %d users, pass done %t, want an end after %d", run.Failed, run.PassDone, settings.MaxConsecutiveFailures)
		}
		for _, user := range users {
			if strings.Contains(err.Error(), user.email) {
				tb.Fatal("the run's error names an address")
			}
		}
	})
}

// A user with two addresses, one of which Brevo takes no contact for, is on
// the lists with the other one, through the initial sync and through the user's
// own sync. The refused one stays pending in both, and gets on the lists once
// Brevo takes it.
func TestProductUpdatesSyncsAddTheAddressBesideARefusedOne(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		useTestProductUpdatesLists(tb)
		for _, refusedFirst := range []bool{true, false} {
			user := createSubscribedProductUpdatesUsers(ctx, fmt.Sprintf("synthetic-beside-%t", refusedFirst), 1)[0]
			second := "beside-" + user.userId.String() + "@example.invalid"
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_user_auth_sso (user_id, auth_type, user_auth, auth_jwt)
						VALUES ($1, $2, $3, '')
					`,
					user.userId,
					"google",
					second,
				))
			})
			// the provider's address is read before the password's
			refusedEmail, otherEmail := user.email, second
			if refusedFirst {
				refusedEmail, otherEmail = second, user.email
			}
			clock := newFakeProductUpdatesSyncClock()
			brevo := newBrevoInitialSyncFixture(t, clock)
			asked := refuseTestContacts(brevo, refusedEmail)

			settings := testProductUpdatesInitialSyncSettings()
			for pass := range 2 {
				runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, settings, clock)
				// the network is unrecorded, so its list is asked for again each pass
				if adds := brevo.adds(testNewNetworksListId, otherEmail); adds != pass+1 {
					tb.Fatalf("refused first %t, pass %d: new networks got the other address %d times", refusedFirst, pass, adds)
				}
				if adds := brevo.adds(testNetworkUsersListId, otherEmail); adds != 1 {
					tb.Fatalf("refused first %t, pass %d: product updates got the other address %d times, want once", refusedFirst, pass, adds)
				}
				if n := asked(refusedEmail); n != pass+1 {
					tb.Fatalf("refused first %t, pass %d: the refused address was asked for %d times", refusedFirst, pass, n)
				}
				if network, _ := productUpdatesMarkers(tb, ctx, user); network {
					tb.Fatalf("refused first %t, pass %d: the network was recorded without the refused address", refusedFirst, pass)
				}
			}

			clientSession := session.NewLocalClientSession(ctx, "", nil)
			defer clientSession.Cancel()
			args := &SyncProductUpdatesForUserArgs{UserId: user.userId}
			if _, err := SyncProductUpdatesForUser(args, clientSession); !isBrevoRefusedContact(err) {
				tb.Fatalf("refused first %t: the user's sync gave the refused address up: %v", refusedFirst, err)
			}
			if adds := brevo.adds(testNetworkUsersListId, otherEmail); adds != 2 {
				tb.Fatalf("refused first %t: the user's sync did not add the other address", refusedFirst)
			}

			brevo.hook = nil
			runProductUpdatesInitialSyncPass(tb, ctx, ProductUpdatesInitialSyncPass{}, settings, clock)
			for _, listId := range []int{testNewNetworksListId, testNetworkUsersListId} {
				if adds := brevo.adds(listId, refusedEmail); adds != 1 {
					tb.Fatalf("refused first %t: list %d got the address %d times once Brevo took it, want once", refusedFirst, listId, adds)
				}
			}
			if network, _ := productUpdatesMarkers(tb, ctx, user); !network {
				tb.Fatalf("refused first %t: the network was not recorded once Brevo took the address", refusedFirst)
			}
			if _, err := SyncProductUpdatesForUser(args, clientSession); err != nil {
				tb.Fatalf("refused first %t: the user's sync failed once Brevo took the address: %s", refusedFirst, err)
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
		iranOutcomes, iranTier := model.MailOutcomesForCountry("IR")
		model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{NetworkId: noMarketing.networkId, CreatedAt: server.NowUtc(), Email: true, Outcomes: iranOutcomes, PriceTier: iranTier})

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

// A 429's wait is its Retry-After, in seconds or as an HTTP date, else its
// x-sib-ratelimit-reset, else none; a value that does not parse names none,
// and no value names more than a day.
func TestBrevoRateLimitErrorWait(t *testing.T) {
	now := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	cases := []struct {
		retryAfter string
		reset      string
		wait       time.Duration
		ok         bool
	}{
		{retryAfter: "7", wait: 7 * time.Second, ok: true},
		{retryAfter: " 0 ", wait: 0, ok: true},
		{retryAfter: now.Add(90 * time.Second).Format(http.TimeFormat), wait: 90 * time.Second, ok: true},
		{retryAfter: now.Add(-time.Minute).Format(http.TimeFormat), wait: 0, ok: true},
		{retryAfter: "", reset: "42", wait: 42 * time.Second, ok: true},
		{retryAfter: "soon", reset: "3", wait: 3 * time.Second, ok: true},
		{retryAfter: "-5", wait: 0, ok: false},
		{retryAfter: "", reset: "", wait: 0, ok: false},
		{retryAfter: "99999999999999999", wait: 24 * time.Hour, ok: true},
	}
	for _, c := range cases {
		limited := &brevoRateLimitError{operation: brevoOperationAddContact, headers: brevoRateLimitHeaders{retryAfter: c.retryAfter, reset: c.reset}}
		wait, ok := limited.wait(now)
		if wait != c.wait || ok != c.ok {
			t.Errorf("Retry-After %q, reset %q: %s %t, want %s %t", c.retryAfter, c.reset, wait, ok, c.wait, c.ok)
		}
	}
}

// Every product-updates operation answers a 429 with its rate-limit error and
// its wait, whatever the body, in the bounded error format.
func TestBrevoProductUpdateOperationsReportRateLimits(t *testing.T) {
	const userEmail = "member@example.invalid"
	newBrevoProtocolTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "11")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("<html>member@example.invalid fixture-private-value</html>"))
	}))
	operations := []struct {
		operation brevoProductUpdatesOperation
		request   func(context.Context) error
	}{
		{operation: brevoOperationAddContact, request: func(ctx context.Context) error { return BrevoAddContact(ctx, userEmail) }},
		{operation: brevoOperationRemoveContact, request: func(ctx context.Context) error { return BrevoRemoveContact(ctx, userEmail) }},
		{operation: brevoOperationAddToList, request: func(ctx context.Context) error { return brevoAddContactToList(ctx, userEmail, 41) }},
		{operation: brevoOperationRemoveFromList, request: func(ctx context.Context) error { return BrevoRemoveFromList(ctx, userEmail, 41) }},
	}
	for _, operation := range operations {
		err := operation.request(context.Background())
		var limited *brevoRateLimitError
		if !errors.As(err, &limited) || limited.operation != operation.operation {
			t.Fatalf("%s: a 429 was not a rate limit: %v", operation.operation, err)
		}
		if wait, ok := limited.wait(time.Now()); !ok || wait != 11*time.Second {
			t.Fatalf("%s: the wait %s %t", operation.operation, wait, ok)
		}
		requireBrevoProtocolError(
			t,
			err,
			fmt.Sprintf("Brevo %s failed (status=429 Too Many Requests; provider_code=unclassified; failure_class=rate-limited)", operation.operation),
			userEmail,
			"fixture-private-value",
			brevoProtocolFixtureApiKey,
		)
	}
}

// The limiter spaces calls 1/CallsPerSecond apart on the run's clock, holds
// every call while a pause lasts, and takes no slot that starts at or after
// the deadline.
func TestProductUpdatesCallLimiterSpacesCallsAndHoldsForPauses(t *testing.T) {
	ctx := context.Background()
	clock := newFakeProductUpdatesSyncClock()
	start := clock.Now()
	limiter := newProductUpdatesCallLimiter(4)
	deadline := start.Add(10 * time.Second)
	starts := []time.Duration{}
	take := func() bool {
		ok, err := limiter.acquire(ctx, clock, deadline)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			starts = append(starts, clock.Now().Sub(start))
		}
		return ok
	}
	for range 3 {
		take()
	}
	limiter.pause(clock.Now().Add(5 * time.Second))
	take()
	want := []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, 5500 * time.Millisecond}
	if !slices.Equal(starts, want) {
		t.Fatal("call starts", starts, "want", want)
	}
	limiter.pause(deadline)
	if take() {
		t.Fatal("a slot at the deadline was taken")
	}
	if clock.Now().Sub(start) != 5500*time.Millisecond {
		t.Fatal("a refused slot waited", clock.Now().Sub(start))
	}

	unpaced := newProductUpdatesCallLimiter(0)
	for range 3 {
		if ok, err := unpaced.acquire(ctx, clock, deadline); !ok || err != nil {
			t.Fatal("an unpaced call waited or was refused", ok, err)
		}
	}
	if clock.Now().Sub(start) != 5500*time.Millisecond {
		t.Fatal("unpaced calls waited")
	}
}

// The next run starts after a 429's wait, soon while the pass has users left,
// and an idle delay out once it reached its last user.
func TestProductUpdatesInitialSyncNextRunDelay(t *testing.T) {
	settings := DefaultProductUpdatesInitialSyncSettings()
	cases := []struct {
		run   ProductUpdatesInitialSyncRun
		delay time.Duration
	}{
		{run: ProductUpdatesInitialSyncRun{}, delay: settings.BacklogRunDelay},
		{run: ProductUpdatesInitialSyncRun{PassDone: true}, delay: settings.IdleRunDelay},
		{run: ProductUpdatesInitialSyncRun{RetryAfter: time.Second}, delay: settings.BacklogRunDelay},
		{run: ProductUpdatesInitialSyncRun{RetryAfter: 3 * time.Minute}, delay: 3 * time.Minute},
		{run: ProductUpdatesInitialSyncRun{RetryAfter: 3 * time.Minute, PassDone: true}, delay: 3 * time.Minute},
	}
	for _, c := range cases {
		if delay := productUpdatesInitialSyncNextRunDelay(&c.run, settings); delay != c.delay {
			t.Errorf("%+v: %s, want %s", c.run, delay, c.delay)
		}
	}
	// the defaults fit the task's two minutes
	if task.DefaultMaxTime <= settings.RunBudget+settings.MaxRetryAfterWait {
		t.Fatal("a run and its longest wait outlast the task's limit")
	}
}
