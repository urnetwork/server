package controller

// The daily pass over the unsubscribes Brevo keeps, against the local test
// database and a stand-in for Brevo.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

const (
	unsubscribeTestNewNetworksListId    = 101
	unsubscribeTestProductUpdatesListId = 102
)

// A Brevo that keeps the given contacts, and lists them in pages.
type unsubscribeTestBrevo struct {
	blocked []map[string]any
	lists   map[int][]map[string]any
	// the newsletter unsubscribe times by address
	unsubscriptions map[string][]string
	// the addresses asked for their statistics
	asked map[string]int
	// how many calls the rate limit refuses first
	limited int
	// the path whose call fails, whose page ends early, or whose later pages
	// are empty answers
	failing   string
	truncated string
	emptied   string
}

func (self *unsubscribeTestBrevo) block(email string, code string, at time.Time) {
	self.blocked = append(self.blocked, map[string]any{
		"email":       email,
		"senderEmail": "sender@example.invalid",
		"blockedAt":   at.Format("2006-01-02T15:04:05.000Z07:00"),
		"reason":      map[string]any{"code": code, "message": "synthetic"},
	})
}

func (self *unsubscribeTestBrevo) list(listId int, email string, blacklisted bool) {
	self.lists[listId] = append(self.lists[listId], map[string]any{
		"email":            email,
		"emailBlacklisted": blacklisted,
		"listIds":          []int{listId},
	})
}

func (self *unsubscribeTestBrevo) answer(r *http.Request) (map[string]any, error) {
	query := r.URL.Query()
	page := func(contacts []map[string]any) (map[string]any, error) {
		limit, _ := strconv.Atoi(query.Get("limit"))
		offset, _ := strconv.Atoi(query.Get("offset"))
		if limit <= 0 || query.Get("sort") != "asc" {
			return nil, fmt.Errorf("a page without a size or an order")
		}
		if 0 < offset && len(contacts) <= offset {
			return nil, fmt.Errorf("a page past the list's end")
		}
		if r.URL.Path == self.emptied && 0 < offset {
			return map[string]any{}, nil
		}
		end := min(offset+limit, len(contacts))
		if r.URL.Path == self.truncated {
			end -= 1
		}
		return map[string]any{
			"contacts": contacts[min(offset, end):end],
			"count":    len(contacts),
		}, nil
	}
	if r.Method != http.MethodGet {
		return nil, fmt.Errorf("a write at Brevo")
	}
	if r.URL.Path == "/v3/smtp/blockedContacts" {
		return page(self.blocked)
	}
	for listId, contacts := range self.lists {
		if r.URL.Path == fmt.Sprintf("/v3/contacts/lists/%d/contacts", listId) {
			return page(contacts)
		}
	}
	email, ok := strings.CutPrefix(r.URL.Path, "/v3/contacts/")
	if !ok || strings.Contains(email, "/") {
		return nil, fmt.Errorf("an unknown path")
	}
	self.asked[email] += 1
	user := []map[string]any{}
	for _, at := range self.unsubscriptions[email] {
		user = append(user, map[string]any{"campaignId": 1, "eventTime": at})
	}
	return map[string]any{
		"email":            email,
		"emailBlacklisted": true,
		"statistics": map[string]any{
			"unsubscriptions": map[string]any{"userUnsubscription": user, "adminUnsubscription": []any{}},
		},
	}, nil
}

func newUnsubscribeTestBrevo(t testing.TB) *unsubscribeTestBrevo {
	t.Helper()
	brevo := &unsubscribeTestBrevo{
		lists: map[int][]map[string]any{
			unsubscribeTestNewNetworksListId:    {},
			unsubscribeTestProductUpdatesListId: {},
		},
		unsubscriptions: map[string][]string{},
		asked:           map[string]int{},
	}
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if 0 < brevo.limited {
			brevo.limited -= 1
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path == brevo.failing {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		answer, err := brevo.answer(r)
		if err != nil {
			t.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Error(err)
		}
	}))
	previousBaseUrl, previousApiKey := brevoApiBaseUrl, brevoApiKey
	previousNetworks, previousUpdates := newNetworksListId, productUpdatesListId
	brevoApiBaseUrl = testServer.URL + "/v3"
	brevoApiKey = func() string { return "synthetic-brevo-key" }
	newNetworksListId = func() int { return unsubscribeTestNewNetworksListId }
	productUpdatesListId = func() int { return unsubscribeTestProductUpdatesListId }
	t.Cleanup(func() {
		testServer.Close()
		brevoApiBaseUrl, brevoApiKey = previousBaseUrl, previousApiKey
		newNetworksListId, productUpdatesListId = previousNetworks, previousUpdates
	})
	return brevo
}

func unsubscribeSyncTestSettings() *BrevoUnsubscribeSyncSettings {
	settings := DefaultBrevoUnsubscribeSyncSettings()
	settings.BlockedPageSize, settings.ListPageSize = 3, 2
	settings.CallsPerSecond = 0
	return settings
}

// unsubscribeSyncTestAccounts are networks and what Brevo keeps of their
// addresses.
type unsubscribeSyncTestAccounts struct {
	unsubscribeTime time.Time
	// the networks an unsubscribe turns off, with its time; of them the one
	// with several sign-ins and its user, the one on by default, the one with
	// an address on file and the one where nothing says which came first
	turnOff   map[server.Id]time.Time
	singleId  server.Id
	userId    server.Id
	defaultId server.Id
	onFileId  server.Id
	unclearId server.Id
	// the networks no unsubscribe turns off
	others []server.Id
	// off already, a minute after the unsubscribe
	recordedId   server.Id
	recordedAuth string
}

// newUnsubscribeSyncTestAccounts makes, for both kinds of unsubscribe: a
// network with several sign-ins, one with no preference, one with an address
// on file, one that unsubscribed from newsletters twice and one whose
// preference has no time and an old unsubscribe; a network that turned product
// updates on again later, one made later, one that bounced, one that complained
// and one that reads the newsletters; and one that is off already.
func newUnsubscribeSyncTestAccounts(t testing.TB, ctx context.Context, brevo *unsubscribeTestBrevo) *unsubscribeSyncTestAccounts {
	t.Helper()
	unsubscribeTime := server.NowUtc().AddDate(0, 0, -7).Truncate(time.Second)
	newsletterTime := unsubscribeTime.Add(-24 * time.Hour)
	accounts := &unsubscribeSyncTestAccounts{unsubscribeTime: unsubscribeTime, turnOff: map[server.Id]time.Time{}}
	newsletter := func(email string, times ...time.Time) {
		for _, at := range times {
			brevo.unsubscriptions[email] = append(brevo.unsubscriptions[email], at.Format(time.RFC3339))
		}
		brevo.list(unsubscribeTestNewNetworksListId, email, true)
		brevo.list(unsubscribeTestProductUpdatesListId, email, true)
	}

	singleId, singleUserId, singleAuth := unsubscribeTestNetwork(t, ctx, "single", "google")
	accounts.singleId, accounts.userId = singleId, singleUserId
	accounts.turnOff[singleId] = unsubscribeTime
	brevo.block(singleAuth, "unsubscribedViaEmail", unsubscribeTime.Add(-time.Hour))
	brevo.block(singleAuth, "unsubscribedViaApi", unsubscribeTime)
	defaultId, _, defaultAuth := unsubscribeTestNetwork(t, ctx, "default")
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM account_preferences WHERE network_id = $1`, defaultId))
	})
	accounts.defaultId = defaultId
	accounts.turnOff[defaultId] = unsubscribeTime
	brevo.block(strings.ToUpper(defaultAuth), "unsubscribedViaMA", unsubscribeTime)
	// its sign-in unsubscribed before the address went on file, and the
	// address after
	onFileId, _, onFileAuth := unsubscribeTestNetwork(t, ctx, "on-file")
	brevo.block(onFileAuth, "unsubscribedViaEmail", unsubscribeTime.Add(-2*time.Hour))
	server.Tx(ctx, func(tx server.PgTx) {
		model.RecordProductUpdatesEmailConsentInTx(tx, ctx, &model.ProductUpdatesEmail{
			ConsentId:   server.NewId(),
			NetworkId:   onFileId,
			Email:       "On.File@example.invalid",
			ConsentTime: unsubscribeTime.Add(-time.Hour),
		})
	})
	accounts.onFileId = onFileId
	accounts.turnOff[onFileId] = unsubscribeTime
	brevo.block("on.file@example.invalid", "unsubscribedViaEmail", unsubscribeTime)
	newsletterId, _, newsletterAuth := unsubscribeTestNetwork(t, ctx, "newsletter", "apple")
	accounts.turnOff[newsletterId] = newsletterTime
	newsletter(newsletterAuth, newsletterTime.Add(-time.Hour), newsletterTime)

	againId, _, againAuth := unsubscribeTestNetwork(t, ctx, "on-again")
	model.SetNetworkProductUpdatesSource(ctx, againId, onboarding.ConsentSourceSettings, unsubscribeTime.Add(time.Hour))
	brevo.block(againAuth, "unsubscribedViaEmail", unsubscribeTime)
	newerId, _, newerAuth := unsubscribeTestNetwork(t, ctx, "newer")
	setUnsubscribeTestCreateTime(ctx, newerId, unsubscribeTime.Add(time.Hour))
	brevo.block(newerAuth, "unsubscribedViaEmail", unsubscribeTime)
	unclearId, _, unclearAuth := unsubscribeTestNetwork(t, ctx, "unclear")
	setUnsubscribeTestCreateTime(ctx, unclearId, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE account_preferences SET product_updates_source = '', product_updates_source_time = NULL WHERE network_id = $1`,
			unclearId,
		))
	})
	accounts.unclearId = unclearId
	accounts.turnOff[unclearId] = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	brevo.block(unclearAuth, "unsubscribedViaEmail", accounts.turnOff[unclearId])
	bouncedId, _, bouncedAuth := unsubscribeTestNetwork(t, ctx, "bounced")
	brevo.block(bouncedAuth, "hardBounce", unsubscribeTime)
	complainedId, _, complainedAuth := unsubscribeTestNetwork(t, ctx, "complained")
	newsletter(complainedAuth)
	readerId, _, readerAuth := unsubscribeTestNetwork(t, ctx, "reader")
	brevo.list(unsubscribeTestProductUpdatesListId, readerAuth, false)
	accounts.others = []server.Id{againId, newerId, bouncedId, complainedId, readerId}

	accounts.recordedId, _, accounts.recordedAuth = unsubscribeTestNetwork(t, ctx, "recorded")
	model.AccountProductUpdatesUnsubscribeForEmail(ctx, accounts.recordedAuth, unsubscribeTime.Add(time.Minute))
	brevo.block(accounts.recordedAuth, "unsubscribedViaEmail", unsubscribeTime)
	newsletter(accounts.recordedAuth, unsubscribeTime)
	brevo.block("nobody@example.invalid", "unsubscribedViaEmail", unsubscribeTime)
	return accounts
}

// What a pass over newUnsubscribeSyncTestAccounts counts.
var unsubscribeSyncTestFound = BrevoUnsubscribeSyncResult{
	Blocked:       11,
	Blacklisted:   3,
	Applies:       4,
	TurnedOnAgain: 1,
	NewerNetwork:  1,
	Unclear:       1,
	Unexplained:   1,
}

func requireProductUpdatesOn(t testing.TB, ctx context.Context, networkIds ...server.Id) {
	t.Helper()
	for _, networkId := range networkIds {
		if !model.GetNetworkMailState(ctx, networkId).ProductUpdates {
			t.Fatal("product updates were turned off")
		}
	}
}

// The records of what passes turned off, by network.
func readUnsubscribeSyncRecords(ctx context.Context) map[server.Id]map[string]any {
	records := map[server.Id]map[string]any{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT network_id, props FROM network_onboarding_event WHERE name = $1`,
			model.EventProductUpdatesUnsubscribeApplied,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var props map[string]any
				server.Raise(result.Scan(&networkId, &props))
				if records[networkId] != nil {
					panic("a network has two records")
				}
				records[networkId] = props
			}
		})
	})
	return records
}

// A pass over newUnsubscribeSyncTestAccounts that turns off no network.
func requireNothingTurnedOff(t testing.TB, ctx context.Context, accounts *unsubscribeSyncTestAccounts) {
	t.Helper()
	requireProductUpdatesOn(t, ctx, accounts.others...)
	for networkId := range accounts.turnOff {
		requireProductUpdatesOn(t, ctx, networkId)
	}
	if len(readUnsubscribeSyncRecords(ctx)) != 0 || len(pendingProductUpdatesSyncs(ctx)) != 0 {
		t.Fatal("a pass that turned off nothing left a record or a sync")
	}
}

// A pass finds, over every page and both kinds of unsubscribe, the networks an
// unsubscribe turns off, and turns them off as of the unsubscribe with a record
// of what they were. It leaves the others alone, asks Brevo only about the
// addresses that matter, and waits out Brevo's rate limit. The next pass changes
// nothing, and a network that turns product updates on again after a pass keeps
// them on.
func TestBrevoUnsubscribeSyncTurnsOff(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		brevo := newUnsubscribeTestBrevo(t)
		accounts := newUnsubscribeSyncTestAccounts(t, ctx, brevo)
		pass := func(want BrevoUnsubscribeSyncResult) {
			t.Helper()
			result, err := syncBrevoUnsubscribes(ctx, unsubscribeSyncTestSettings())
			if err != nil {
				t.Fatal(err)
			}
			if *result != want {
				t.Fatalf("a pass found %+v, want %+v", *result, want)
			}
			requireProductUpdatesOn(t, ctx, accounts.others...)
		}
		before := map[server.Id]*model.NetworkMailState{}
		for networkId := range accounts.turnOff {
			before[networkId] = model.GetNetworkMailState(ctx, networkId)
		}

		brevo.limited = 2
		want := unsubscribeSyncTestFound
		want.TurnedOff = want.Applies + want.Unclear
		pass(want)
		if brevo.asked[accounts.recordedAuth] != 0 {
			t.Fatal("Brevo was asked about an address with nothing to turn off")
		}
		for networkId, at := range accounts.turnOff {
			requireUnsubscribed(t, ctx, networkId)
			if sourceTime := model.GetNetworkMailState(ctx, networkId).SourceTime; sourceTime == nil || !sourceTime.Equal(at) {
				t.Fatalf("unsubscribed as of %v, want %v", sourceTime, at)
			}
		}
		requireQueuedMirror(t, ctx, accounts.userId)
		onFile := model.GetLatestProductUpdatesEmail(ctx, accounts.onFileId)
		if onFile == nil || onFile.Live() || onFile.EndReason != model.ProductUpdatesEmailEndUnsubscribe {
			t.Fatal("the address on file did not end with the unsubscribe")
		}
		if sourceTime := model.GetNetworkMailState(ctx, accounts.recordedId).SourceTime; sourceTime == nil || !sourceTime.Equal(accounts.unsubscribeTime.Add(time.Minute)) {
			t.Fatalf("an unsubscribe recorded already changed to %v", sourceTime)
		}

		// the records name what each network was, and no address
		records := readUnsubscribeSyncRecords(ctx)
		if len(records) != len(accounts.turnOff) {
			t.Fatalf("%d records of %d networks", len(records), len(accounts.turnOff))
		}
		recordTime := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000Z") }
		for networkId, at := range accounts.turnOff {
			wantRecord := map[string]any{"unsubscribe_time": recordTime(at), "had_preference": networkId != accounts.defaultId}
			if networkId != accounts.defaultId && networkId != accounts.unclearId {
				wantRecord["source"] = before[networkId].Source
				wantRecord["source_time"] = recordTime(*before[networkId].SourceTime)
			}
			if networkId == accounts.onFileId {
				wantRecord["consent_id"] = onFile.ConsentId.String()
			}
			if !maps.Equal(records[networkId], wantRecord) {
				t.Fatalf("the record %v, want %v", records[networkId], wantRecord)
			}
		}

		want.Applies, want.Unclear, want.TurnedOff = 0, 0, 0
		pass(want)
		if again := readUnsubscribeSyncRecords(ctx); len(again) != len(records) {
			t.Fatalf("the next pass left %d records, want %d", len(again), len(records))
		}

		// the settings screen's tick, after the pass; Brevo still keeps the
		// unsubscribe
		againId := accounts.singleId
		clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(againId, accounts.userId, "on-again-after", false, false))
		defer clientSession.Cancel()
		if _, err := AccountPreferencesSetBySettings(&model.AccountPreferencesSetArgs{ProductUpdates: true}, clientSession); err != nil {
			t.Fatal(err)
		}
		// the tick's first write alone, before its source's: the preference is
		// on and still names the unsubscribe
		model.AccountPreferencesSetForNetwork(ctx, accounts.unclearId, true)
		want.TurnedOnAgain += 2
		pass(want)
		requireProductUpdatesOn(t, ctx, againId, accounts.unclearId)
	})
}

// A recent unsubscribe that a pass still finds is one the webhook did not
// apply: the pass turns the network off and counts it, once. One that the
// webhook applied leaves nothing to count.
func TestBrevoUnsubscribeSyncCountsWhatTheWebhookLeft(t *testing.T) {
	pushBrevoWebhookTestUsers(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		brevo := newUnsubscribeTestBrevo(t)
		unsubscribeTime := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		reportedId, _, reportedAuth := unsubscribeTestNetwork(t, ctx, "reported")
		leftId, _, leftAuth := unsubscribeTestNetwork(t, ctx, "left")
		oldId, _, oldAuth := unsubscribeTestNetwork(t, ctx, "old")
		for auth, at := range map[string]time.Time{
			reportedAuth: unsubscribeTime,
			leftAuth:     unsubscribeTime,
			oldAuth:      unsubscribeTime.AddDate(0, 0, -7),
		} {
			brevo.block(auth, "unsubscribedViaEmail", at)
		}
		if err := postUnsubscribeTestReport(ctx, reportedAuth); err != nil {
			t.Fatal(err)
		}

		recentBefore := testutil.ToFloat64(brevoUnsubscribeSyncRecentTotal)
		for _, want := range []BrevoUnsubscribeSyncResult{
			{Blocked: 3, Applies: 2, Recent: 1, TurnedOff: 2},
			{Blocked: 3},
		} {
			result, err := syncBrevoUnsubscribes(ctx, unsubscribeSyncTestSettings())
			if err != nil {
				t.Fatal(err)
			}
			if *result != want {
				t.Fatalf("a pass found %+v, want %+v", *result, want)
			}
			if recent := testutil.ToFloat64(brevoUnsubscribeSyncRecentTotal); recent != recentBefore+1 {
				t.Fatalf("the recent ones went from %v to %v", recentBefore, recent)
			}
			for _, networkId := range []server.Id{reportedId, leftId, oldId} {
				requireUnsubscribed(t, ctx, networkId)
			}
		}
	})
}

// A pass that would turn off more networks than its limit turns off none, and
// says so.
func TestBrevoUnsubscribeSyncHoldsAboveItsLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		brevo := newUnsubscribeTestBrevo(t)
		accounts := newUnsubscribeSyncTestAccounts(t, ctx, brevo)
		settings := unsubscribeSyncTestSettings()
		settings.MaxTurnedOff = len(accounts.turnOff) - 1
		heldBefore := testutil.ToFloat64(brevoUnsubscribeSyncPassesTotal.WithLabelValues(brevoUnsubscribeSyncHeld))
		result, err := syncBrevoUnsubscribes(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		want := unsubscribeSyncTestFound
		want.Held = true
		if *result != want {
			t.Fatalf("a pass found %+v, want %+v", *result, want)
		}
		if held := testutil.ToFloat64(brevoUnsubscribeSyncPassesTotal.WithLabelValues(brevoUnsubscribeSyncHeld)); held != heldBefore+1 {
			t.Fatalf("held passes went from %v to %v", heldBefore, held)
		}
		requireNothingTurnedOff(t, ctx, accounts)

		settings.MaxTurnedOff = len(accounts.turnOff)
		if result, err = syncBrevoUnsubscribes(ctx, settings); err != nil || result.Held || result.TurnedOff != len(accounts.turnOff) {
			t.Fatalf("a pass at its limit: %+v %v", result, err)
		}
	})
}

// A call Brevo refuses and a list that ends early end the pass with an error
// that names no address, and with nothing turned off.
func TestBrevoUnsubscribeSyncEndsWithAnUnreadPart(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		brevo := newUnsubscribeTestBrevo(t)
		accounts := newUnsubscribeSyncTestAccounts(t, ctx, brevo)
		listPath := fmt.Sprintf("/v3/contacts/lists/%d/contacts", unsubscribeTestProductUpdatesListId)
		for name, breakBrevo := range map[string]func(){
			"rate limit":      func() { brevo.limited = 1 << 20 },
			"failed list":     func() { brevo.failing = listPath },
			"shortened list":  func() { brevo.truncated = listPath },
			"shortened block": func() { brevo.truncated = "/v3/smtp/blockedContacts" },
			"empty page":      func() { brevo.emptied = "/v3/smtp/blockedContacts" },
		} {
			brevo.limited, brevo.failing, brevo.truncated, brevo.emptied = 0, "", "", ""
			breakBrevo()
			result, err := syncBrevoUnsubscribes(ctx, unsubscribeSyncTestSettings())
			if err == nil || result != nil {
				t.Fatalf("%s: the pass ended with %+v and no error", name, result)
			}
			if strings.Contains(err.Error(), "@") {
				t.Fatalf("%s: the error names an address", name)
			}
			requireNothingTurnedOff(t, ctx, accounts)
		}
	})
}

// A pass starts once a day, whatever the time a worker or the last pass ended.
func TestBrevoUnsubscribeSyncNextStart(t *testing.T) {
	settings := DefaultBrevoUnsubscribeSyncSettings()
	start := time.Date(2026, 1, 2, 1, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		now  time.Time
		want time.Time
	}{
		{start.Add(-time.Second), start},
		{start, start.Add(24 * time.Hour)},
		{start.Add(12 * time.Hour), start.Add(24 * time.Hour)},
	} {
		if at := settings.nextStart(test.now); !at.Equal(test.want) {
			t.Errorf("after %s the next pass starts at %s, want %s", test.now, at, test.want)
		}
	}
}

// A pass that reaches its time limit starts over, so its calls fit in it: at
// one hour the pace left a pass of many contacts no way to end.
func TestBrevoUnsubscribeSyncTimeCoversItsCalls(t *testing.T) {
	settings := DefaultBrevoUnsubscribeSyncSettings()
	start := time.Date(2026, 1, 2, 1, 30, 0, 0, time.UTC)
	clock := &fakeProductUpdatesSyncClock{now: start}
	limiter := newProductUpdatesCallLimiter(settings.CallsPerSecond)
	const contacts = 30000
	for i := range contacts {
		if ok, err := limiter.acquire(t.Context(), clock, start.Add(settings.MaxTime)); err != nil || !ok {
			t.Fatalf("a pass has time for %d of %d calls (%v)", i, contacts, err)
		}
	}
	// and it is over before the next day's
	if !start.Add(settings.MaxTime).Before(settings.nextStart(start)) {
		t.Errorf("a pass of %s meets the next one", settings.MaxTime)
	}
}
