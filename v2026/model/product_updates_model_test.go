package model

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/reengagement"
	//
	// "github.com/urnetwork/server/v2026/session"
)

func TestProductUpdates(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		fakeUserId := server.NewId()

		productUpdates, marketingSuppressed, noMarketing, userEmails := GetProductUpdateUserEmailsForUser(ctx, fakeUserId)
		connect.AssertEqual(t, productUpdates, false)
		connect.AssertEqual(t, marketingSuppressed, false)
		connect.AssertEqual(t, noMarketing, false)
		connect.AssertEqual(t, len(userEmails), 0)

		connect.AssertEqual(t, len(ListProductUpdatesInitialSyncUserIds(ctx, nil, server.Id{}, 10)), 0)
		connect.AssertEqual(t, GetProductUpdatesInitialSyncUser(ctx, fakeUserId, nil).Empty(), true)

		subscribed := true
		server.Tx(ctx, func(tx server.PgTx) {
			subscribed = SetProductUpdatesInitialSyncMarkersInTx(tx, ctx, fakeUserId, nil, nil, nil)
		})
		connect.AssertEqual(t, subscribed, false)

	})
}

// The sync reads the suppression with the preference. The initial sync never
// adds a suppressed network's logins and adds them once a lift clears the
// suppression. The first suppression's time stays, and so does its reason
// unless a reason no connection lifts follows a liftable one. The liftable
// reasons are the program's own (reengagement.LiftableSuppressions: only the
// reader's "switched" answer since the sunset was dropped, owner 2026-11-15);
// a bounce or complaint is not liftable.
func TestProductUpdatesHonorMarketingSuppression(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		email := Testing_CreateNetwork(ctx, networkId, "synthetic-suppression-sync", userId)
		AccountPreferencesSetForNetwork(ctx, networkId, true)
		liftable := reengagement.LiftableSuppressions()
		switched := reengagement.SuppressSwitched
		now := server.NowUtc().Truncate(time.Second)

		expect := func(label string, productUpdates bool, suppressed bool, reason string) {
			t.Helper()
			readProductUpdates, readSuppressed, noMarketing, userEmails := GetProductUpdateUserEmailsForUser(ctx, userId)
			if readProductUpdates != productUpdates || readSuppressed != suppressed || noMarketing || len(userEmails) != 1 || userEmails[0] != email {
				t.Fatalf("%s: sync read (%t, %t, %t, %d logins), want (%t, %t, false, 1)", label, readProductUpdates, readSuppressed, noMarketing, len(userEmails), productUpdates, suppressed)
			}
			state := GetNetworkMailState(ctx, networkId)
			if (state.SuppressedAt != nil) != suppressed || state.SuppressedReason != reason {
				t.Fatalf("%s: suppression %v %q, want %t %q", label, state.SuppressedAt, state.SuppressedReason, suppressed, reason)
			}
			pending := GetProductUpdatesInitialSyncUser(ctx, userId, nil)
			userPending := len(pending.Logins) == 1 && pending.Logins[0].Email == email
			networkPending := len(pending.NetworkIds) == 1 && pending.NetworkIds[0] == networkId
			listed := slices.Contains(ListProductUpdatesInitialSyncUserIds(ctx, nil, server.Id{}, 100), userId)
			subscribed := productUpdates && !suppressed
			if userPending != subscribed || networkPending != subscribed || listed != subscribed {
				t.Fatalf("%s: initial sync would add (%t, %t), listed %t, want %t", label, userPending, networkPending, listed, subscribed)
			}
		}
		suppress := func(reason string, at time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				SuppressNetworkMarketingInTx(tx, ctx, networkId, reason, at)
			})
		}
		lift := func() (lifted bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				lifted = LiftNetworkMarketingSuppressionInTx(tx, ctx, networkId, liftable)
			})
			return
		}
		clearSuppression := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE account_preferences SET marketing_suppressed_at = NULL, marketing_suppressed_reason = '' WHERE network_id = $1`, networkId))
			})
		}
		expectFirstTime := func(label string) {
			t.Helper()
			if at := GetNetworkMailState(ctx, networkId).SuppressedAt; at == nil || !at.Equal(now) {
				t.Fatalf("%s: the first suppression's time changed: %v", label, at)
			}
		}

		expect("subscribed", true, false, "")

		suppress(switched, now)
		expect("switched", true, true, switched)
		// a replay keeps the first suppression's time and reason
		suppress(switched, now.Add(time.Hour))
		expect("replayed switched", true, true, switched)
		expectFirstTime("replayed switched")

		if !lift() {
			t.Fatal("a switched answer was not lifted")
		}
		expect("lifted", true, false, "")
		if lift() {
			t.Fatal("a replayed lift lifted again")
		}

		for _, reason := range []string{"bounced", "complained"} {
			suppress(reason, now)
			if lift() {
				t.Fatalf("a %s suppression was lifted", reason)
			}
			expect(reason, true, true, reason)
			clearSuppression()
		}

		// a reason no connection lifts, after a liftable one, replaces it and
		// keeps the first time. Before 2026-11-13 the liftable reason stayed,
		// and the next connection lifted the complaint, the bounce or the
		// operator's suppression with it.
		for _, reason := range []string{"complained", "bounced", "sanctions", "automated_signup"} {
			suppress(switched, now)
			suppress(reason, now.Add(time.Hour))
			expect(reason+" after a switched answer", true, true, reason)
			expectFirstTime(reason + " after a switched answer")
			if lift() {
				t.Fatalf("a %s suppression recorded after a switched answer was lifted", reason)
			}
			expect(reason+" after a connection", true, true, reason)
			// a liftable reason after it changes nothing, nor does another
			// reason no connection lifts
			suppress(switched, now.Add(2*time.Hour))
			expect("switched after "+reason, true, true, reason)
			suppress("unsubscribe", now.Add(2*time.Hour))
			expect("another reason after "+reason, true, true, reason)
			clearSuppression()
		}

		// an opt-out reads as such with or without a suppression
		AccountPreferencesSetForNetwork(ctx, networkId, false)
		expect("opted out", false, false, "")
		suppress(switched, now)
		expect("opted out and suppressed", false, true, switched)
		if !lift() {
			t.Fatal("a switched answer was not lifted")
		}
		expect("opted out after the lift", false, false, "")

		var adminUserId server.Id
		var ok, unknownOk bool
		server.Tx(ctx, func(tx server.PgTx) {
			adminUserId, ok = GetNetworkAdminUserIdInTx(tx, ctx, networkId)
			_, unknownOk = GetNetworkAdminUserIdInTx(tx, ctx, server.NewId())
		})
		if !ok || adminUserId != userId || unknownOk {
			t.Fatalf("admin lookup (%s, %t), unknown network %t", adminUserId, ok, unknownOk)
		}
	})
}

// The product-updates queries leave out a network whose sign-up kept the
// no-marketing outcome: the initial sync would add neither list, the per-user
// sync reads the bit, and the mirror's listing pages through exactly those
// networks. A network without an onboarding row, or whose sign-up country was
// unknown, kept no outcome and stays in. A row the release before wrote keeps
// a country and no outcome, which the list of no-marketing countries reads
// until the country is replaced; the kept outcome needs no list (owner,
// 2026-12-10: "Rule outcomes only").
func TestProductUpdatesLeaveOutNoMarketingCountries(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		type fixture struct {
			networkId server.Id
			userId    server.Id
			email     string
		}
		create := func(name string, country string, onboardingRow bool) fixture {
			f := fixture{networkId: server.NewId(), userId: server.NewId()}
			f.email = Testing_CreateNetwork(ctx, f.networkId, name, f.userId)
			AccountPreferencesSetForNetwork(ctx, f.networkId, true)
			if onboardingRow {
				outcomes, tier := MailOutcomesForCountry(country)
				CreateNetworkOnboarding(ctx, &NetworkOnboarding{NetworkId: f.networkId, CreatedAt: now, Email: true, Outcomes: outcomes, PriceTier: tier})
			}
			return f
		}
		iran := create("synthetic-country-a", "IR", true)
		syria := create("synthetic-country-b", "SY", true)
		unitedStates := create("synthetic-country-c", "US", true)
		withoutRow := create("synthetic-country-d", "", false)
		unknown := create("synthetic-country-e", "", true)
		// a sign-up in Cuba as the release before kept it: the country and
		// no outcome
		cuba := create("synthetic-country-f", "", false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_onboarding (network_id, created_at, email, country) VALUES ($1, $2, true, 'CU')`, cuba.networkId, now))
		})
		noMarketingCountries := []string{"IR", "SY", "CU", "KP"}

		for f, want := range map[fixture]bool{iran: true, syria: true, unitedStates: false, withoutRow: false, unknown: false, cuba: true} {
			if _, _, noMarketing, _ := GetProductUpdateUserEmailsForUser(ctx, f.userId); noMarketing != want {
				t.Fatalf("%s: the sync read no-marketing %t, want %t", f.email, noMarketing, want)
			}
		}

		listed := ListProductUpdatesInitialSyncUserIds(ctx, noMarketingCountries, server.Id{}, 100)
		for _, f := range []fixture{iran, syria, cuba} {
			pending := GetProductUpdatesInitialSyncUser(ctx, f.userId, noMarketingCountries)
			if 0 < len(pending.Logins) {
				t.Fatal("the initial sync would add a no-marketing country's login to network_users")
			}
			if 0 < len(pending.NetworkIds) {
				t.Fatal("the initial sync would add a no-marketing country's login to new_networks")
			}
			if slices.Contains(listed, f.userId) {
				t.Fatal("the initial sync listed a no-marketing country's user")
			}
		}
		for _, f := range []fixture{unitedStates, withoutRow, unknown} {
			pending := GetProductUpdatesInitialSyncUser(ctx, f.userId, noMarketingCountries)
			if len(pending.Logins) != 1 || pending.Logins[0].Email != f.email || len(pending.NetworkIds) != 1 || pending.NetworkIds[0] != f.networkId || !slices.Contains(listed, f.userId) {
				t.Fatal("the initial sync left out a login whose country gets marketing")
			}
		}
		// without a list the kept outcome still leaves a login out; the
		// release before's row, read by its country, is added, as before
		for _, list := range [][]string{nil, {}} {
			if !GetProductUpdatesInitialSyncUser(ctx, iran.userId, list).Empty() || slices.Contains(ListProductUpdatesInitialSyncUserIds(ctx, list, server.Id{}, 100), iran.userId) {
				t.Fatal("no list added a login whose sign-up kept the no-marketing outcome")
			}
			if GetProductUpdatesInitialSyncUser(ctx, cuba.userId, list).Empty() {
				t.Fatal("no list left out the release before's row")
			}
		}

		// the mirror's listing, one network a page
		listing := func(countries []string) map[server.Id]server.Id {
			got := map[server.Id]server.Id{}
			var after *server.Id
			for pages := 0; ; pages += 1 {
				if 5 < pages {
					t.Fatal("the listing did not end")
				}
				admins := ListNoMarketingCountryNetworkAdmins(ctx, countries, after, 1)
				if len(admins) == 0 {
					break
				}
				if len(admins) != 1 {
					t.Fatal("a page held more than its limit", len(admins))
				}
				got[admins[0].NetworkId] = admins[0].AdminUserId
				after = &admins[0].NetworkId
			}
			return got
		}
		got := listing(noMarketingCountries)
		if len(got) != 3 || got[iran.networkId] != iran.userId || got[syria.networkId] != syria.userId || got[cuba.networkId] != cuba.userId {
			t.Fatal("the listing", got)
		}
		// without a list, the kept outcomes alone
		got = listing(nil)
		if len(got) != 2 || got[iran.networkId] != iran.userId || got[syria.networkId] != syria.userId {
			t.Fatal("the listing without a list", got)
		}
	})
}

// The operator's batch suppression writes each existing network that is not
// suppressed for good, keeps the first suppression's time when it replaces a
// liftable reason, leaves a reason no connection lifts and an id that names
// no network alone, and writes nothing on a repeat.
func TestSuppressNetworksMarketingInTx(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		earlier := server.NowUtc().Add(-24 * time.Hour).Truncate(time.Second)
		now := server.NowUtc().Truncate(time.Second)
		create := func(name string) (networkId server.Id, userId server.Id) {
			networkId, userId = server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, name, userId)
			return
		}
		suppress := func(networkId server.Id, reason string) {
			server.Tx(ctx, func(tx server.PgTx) {
				SuppressNetworkMarketingInTx(tx, ctx, networkId, reason, earlier)
			})
		}
		// no preference row, a subscriber, a liftable "switched" answer, a
		// complaint, a missing id
		freshNetworkId, freshUserId := create("synthetic-batch-fresh")
		subscribedNetworkId, subscribedUserId := create("synthetic-batch-subscribed")
		AccountPreferencesSetForNetwork(ctx, subscribedNetworkId, true)
		switchedNetworkId, switchedUserId := create("synthetic-batch-switched")
		suppress(switchedNetworkId, reengagement.SuppressSwitched)
		complainedNetworkId, _ := create("synthetic-batch-complained")
		suppress(complainedNetworkId, "complained")
		missingNetworkId := server.NewId()
		networkIds := []server.Id{freshNetworkId, subscribedNetworkId, switchedNetworkId, complainedNetworkId, missingNetworkId}

		states := GetNetworksMarketingSuppression(ctx, networkIds)
		if _, ok := states[missingNetworkId]; ok || len(states) != 4 {
			t.Fatal("states of", len(states), "networks")
		}
		if states[freshNetworkId].SuppressedAt != nil || states[subscribedNetworkId].SuppressedAt != nil ||
			states[switchedNetworkId].SuppressedReason != reengagement.SuppressSwitched || states[complainedNetworkId].SuppressedReason != "complained" {
			t.Fatal("states before")
		}

		var written []*ProductUpdatesNetworkAdmin
		server.Tx(ctx, func(tx server.PgTx) {
			if inTx := GetNetworksMarketingSuppressionInTx(tx, ctx, networkIds); len(inTx) != 4 {
				t.Fatal("states in the transaction", len(inTx))
			}
			written = SuppressNetworksMarketingInTx(tx, ctx, networkIds, "sanctions", now)
		})
		wantAdmins := map[server.Id]server.Id{freshNetworkId: freshUserId, subscribedNetworkId: subscribedUserId, switchedNetworkId: switchedUserId}
		if len(written) != len(wantAdmins) {
			t.Fatal("wrote", len(written), "networks")
		}
		for i, admin := range written {
			if wantAdmins[admin.NetworkId] != admin.AdminUserId {
				t.Fatal("wrote an unexpected network or admin")
			}
			if 0 < i && !written[i-1].NetworkId.Less(admin.NetworkId) {
				t.Fatal("not in network id order")
			}
		}

		states = GetNetworksMarketingSuppression(ctx, networkIds)
		for _, networkId := range []server.Id{freshNetworkId, subscribedNetworkId} {
			if state := states[networkId]; state.SuppressedAt == nil || !state.SuppressedAt.Equal(now) || state.SuppressedReason != "sanctions" {
				t.Fatal("a new suppression", state.SuppressedAt, state.SuppressedReason)
			}
		}
		if state := states[switchedNetworkId]; !state.SuppressedAt.Equal(earlier) || state.SuppressedReason != "sanctions" {
			t.Fatal("the switched answer was not replaced with its first time kept", state.SuppressedAt, state.SuppressedReason)
		}
		if state := states[complainedNetworkId]; !state.SuppressedAt.Equal(earlier) || state.SuppressedReason != "complained" {
			t.Fatal("a complaint was replaced", state.SuppressedAt, state.SuppressedReason)
		}
		// a network without a preference row is subscribed and suppressed, as
		// SuppressNetworkMarketingInTx leaves it
		if mail := GetNetworkMailState(ctx, freshNetworkId); !mail.ProductUpdates || mail.SuppressedAt == nil {
			t.Fatal("the fresh network's preference row")
		}

		// a repeat writes nothing, and no connection lifts what it wrote
		server.Tx(ctx, func(tx server.PgTx) {
			if again := SuppressNetworksMarketingInTx(tx, ctx, networkIds, "sanctions", now.Add(time.Hour)); len(again) != 0 {
				t.Fatal("a repeat wrote", len(again), "networks")
			}
			for _, networkId := range []server.Id{freshNetworkId, subscribedNetworkId, switchedNetworkId} {
				if LiftNetworkMarketingSuppressionInTx(tx, ctx, networkId, reengagement.LiftableSuppressions()) {
					t.Fatal("a connection lifted an operator's suppression")
				}
			}
		})
		if state := GetNetworksMarketingSuppression(ctx, networkIds)[freshNetworkId]; !state.SuppressedAt.Equal(now) {
			t.Fatal("a repeat moved the suppression's time", state.SuppressedAt)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			if none := SuppressNetworksMarketingInTx(tx, ctx, nil, "sanctions", now); len(none) != 0 {
				t.Fatal("no networks wrote", len(none))
			}
		})
	})
}

// The initial sync pages through the users with something left to add in user
// id order after a cursor, so a run that stops resumes where it stopped. A
// user leaves the listing once both of its markers are set, stays while
// either is unset, and a login's marker is set only while the row still holds
// the address that was added.
func TestProductUpdatesInitialSyncPagesUsersAndRecordsMarkers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		type fixture struct {
			networkId server.Id
			userId    server.Id
			email     string
		}
		fixtures := []fixture{}
		for i := range 5 {
			f := fixture{networkId: server.NewId(), userId: server.NewId()}
			f.email = Testing_CreateNetwork(ctx, f.networkId, fmt.Sprintf("synthetic-initial-sync-%d", i), f.userId)
			AccountPreferencesSetForNetwork(ctx, f.networkId, true)
			fixtures = append(fixtures, f)
		}
		slices.SortFunc(fixtures, func(a fixture, b fixture) int {
			return a.userId.Cmp(b.userId)
		})
		userIds := []server.Id{}
		for _, f := range fixtures {
			userIds = append(userIds, f.userId)
		}
		page := func(after server.Id) []server.Id {
			return ListProductUpdatesInitialSyncUserIds(ctx, nil, after, 2)
		}
		walk := func() []server.Id {
			walked := []server.Id{}
			after := server.Id{}
			for range 10 {
				ids := page(after)
				if len(ids) == 0 {
					return walked
				}
				if 2 < len(ids) {
					t.Fatal("a page held more than its limit", len(ids))
				}
				walked = append(walked, ids...)
				after = ids[len(ids)-1]
			}
			t.Fatal("the listing did not end")
			return nil
		}
		if walked := walk(); !slices.Equal(walked, userIds) {
			t.Fatal("the pages", walked, "want", userIds)
		}
		if ids := page(userIds[1]); !slices.Equal(ids, userIds[2:4]) {
			t.Fatal("the page after the second user", ids)
		}

		mark := func(f fixture, networks bool, logins bool) bool {
			pending := GetProductUpdatesInitialSyncUser(ctx, f.userId, nil)
			networkIds := []server.Id{}
			if networks {
				networkIds = pending.NetworkIds
			}
			marked := []*ProductUpdatesInitialSyncLogin{}
			if logins {
				marked = pending.Logins
			}
			subscribed := false
			server.Tx(ctx, func(tx server.PgTx) {
				subscribed = SetProductUpdatesInitialSyncMarkersInTx(tx, ctx, f.userId, networkIds, marked, nil)
			})
			return subscribed
		}
		// both markers: the user leaves the listing
		if !mark(fixtures[0], true, true) {
			t.Fatal("a subscribed user read as unsubscribed")
		}
		if !GetProductUpdatesInitialSyncUser(ctx, fixtures[0].userId, nil).Empty() {
			t.Fatal("a synced user has adds left")
		}
		// one marker: the user stays, with the other half left
		mark(fixtures[1], true, false)
		if pending := GetProductUpdatesInitialSyncUser(ctx, fixtures[1].userId, nil); len(pending.NetworkIds) != 0 || len(pending.Logins) != 1 {
			t.Fatal("a half-synced user's adds", len(pending.NetworkIds), len(pending.Logins))
		}
		if walked := walk(); !slices.Equal(walked, userIds[1:]) {
			t.Fatal("the pages after the markers", walked)
		}

		// a login whose address changed after the add keeps its marker unset
		pending := GetProductUpdatesInitialSyncUser(ctx, fixtures[2].userId, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_password SET user_auth = $2 WHERE user_id = $1`, fixtures[2].userId, "changed-"+fixtures[2].email))
			SetProductUpdatesInitialSyncMarkersInTx(tx, ctx, fixtures[2].userId, nil, pending.Logins, nil)
		})
		if after := GetProductUpdatesInitialSyncUser(ctx, fixtures[2].userId, nil); len(after.Logins) != 1 || after.Logins[0].Email != "changed-"+fixtures[2].email {
			t.Fatal("a changed address was recorded as added")
		}

		// a user who opted out reads as unsubscribed when the markers are set
		AccountPreferencesSetForNetwork(ctx, fixtures[3].networkId, false)
		if mark(fixtures[3], false, false) {
			t.Fatal("an opted-out user read as subscribed")
		}
		if !GetProductUpdatesInitialSyncUser(ctx, fixtures[3].userId, nil).Empty() || slices.Contains(walk(), fixtures[3].userId) {
			t.Fatal("an opted-out user has adds left")
		}
	})
}
