package work

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// What the country check's verdicts do from run to run
// (derive_location_country_action.go).

var countryActionTestStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// A confirmed verdict that first stood `age` before the start.
func countryActionTestVerdict(clientId server.Id, listed string, measured string, age time.Duration) *model.DeriveCountryVerdict {
	return &model.DeriveCountryVerdict{
		ClientId:  clientId,
		Listed:    listed,
		Measured:  measured,
		FirstTime: countryActionTestStart.Add(-age),
		Runs:      2,
		Confirmed: true,
		LastTime:  countryActionTestStart,
	}
}

func countryActionTestActing(actions []*model.ProviderCountryVerdict) map[server.Id]*model.ProviderCountryVerdict {
	acting := map[server.Id]*model.ProviderCountryVerdict{}
	for _, action := range actions {
		acting[action.ClientId] = action
	}
	return acting
}

// Only a confirmed verdict acts: one run, and a verdict that came with too many others
// at once, change nothing. A moved provider names its measured country, a dropped one
// none.
func TestCountryActionsActOnConfirmedVerdictsAlone(t *testing.T) {
	moved, dropped, once, held := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	unconfirmed := countryActionTestVerdict(once, "jp", "de", 0)
	unconfirmed.Confirmed = false
	waiting := countryActionTestVerdict(held, "jp", "de", 8*time.Hour)
	waiting.Confirmed = false
	waiting.Held = true
	actions, changes := continueCountryActions(nil, []*model.DeriveCountryVerdict{
		countryActionTestVerdict(moved, "jp", "de", 8*time.Hour),
		countryActionTestVerdict(dropped, "jp", "", 8*time.Hour),
		unconfirmed,
		waiting,
	}, nil, countryActionTestStart, 25)
	connect.AssertEqual(t, *changes, deriveCountryActionChanges{moved: 1, dropped: 1})
	acting := countryActionTestActing(actions)
	connect.AssertEqual(t, len(acting), 2)
	connect.AssertEqual(t, *acting[moved], model.ProviderCountryVerdict{
		ClientId: moved, ListedCountryCode: "jp", MeasuredCountryCode: "de", ActTime: countryActionTestStart, LastTime: countryActionTestStart,
	})
	connect.AssertEqual(t, acting[dropped].MeasuredCountryCode, "")
}

// One run changes at most the given number of providers, those whose verdicts stand the
// longest first, and the rest follow run by run. What acts already takes no place.
func TestCountryActionsChangeAFewProvidersARun(t *testing.T) {
	verdicts := []*model.DeriveCountryVerdict{}
	for i := range 7 {
		verdicts = append(verdicts, countryActionTestVerdict(server.NewId(), "jp", "de", time.Duration(8+i)*time.Hour))
	}
	var actions []*model.ProviderCountryVerdict
	for i, c := range []struct{ acting, moved, waiting int }{{3, 3, 4}, {6, 3, 1}, {7, 1, 0}, {7, 0, 0}} {
		var changes *deriveCountryActionChanges
		actions, changes = continueCountryActions(countryActionTestActing(actions), verdicts, nil, countryActionTestStart.Add(time.Duration(i)*8*time.Hour), 3)
		connect.AssertEqual(t, len(actions), c.acting)
		connect.AssertEqual(t, *changes, deriveCountryActionChanges{moved: c.moved, waiting: c.waiting})
		acting := countryActionTestActing(actions)
		for _, verdict := range verdicts[7-c.acting:] {
			if acting[verdict.ClientId] == nil {
				t.Fatalf("run %d: a verdict that stands longer than another waits", i)
			}
		}
	}
	// since when each acts stays
	connect.AssertEqual(t, countryActionTestActing(actions)[verdicts[6].ClientId].ActTime, countryActionTestStart)
	connect.AssertEqual(t, countryActionTestActing(actions)[verdicts[6].ClientId].LastTime, countryActionTestStart.Add(24*time.Hour))
}

// The way back: one run whose pings agree with the listed country again ends a verdict.
// Pings that say nothing keep it, for as long as it may go without a run that finds it.
func TestCountryActionsEndWhenThePingsAgreeAgain(t *testing.T) {
	agrees, silent, disagrees := server.NewId(), server.NewId(), server.NewId()
	start, _ := continueCountryActions(nil, []*model.DeriveCountryVerdict{
		countryActionTestVerdict(agrees, "jp", "de", 8*time.Hour),
		countryActionTestVerdict(silent, "jp", "", 8*time.Hour),
		countryActionTestVerdict(disagrees, "jp", "de", 8*time.Hour),
	}, nil, countryActionTestStart, 25)
	connect.AssertEqual(t, len(start), 3)

	verdicts := []*model.DeriveCountryVerdict{countryActionTestVerdict(disagrees, "jp", "de", 8*time.Hour)}
	next, changes := continueCountryActions(countryActionTestActing(start), verdicts, map[server.Id]bool{agrees: true}, countryActionTestStart.Add(8*time.Hour), 25)
	connect.AssertEqual(t, *changes, deriveCountryActionChanges{returned: 1})
	acting := countryActionTestActing(next)
	connect.AssertEqual(t, len(acting), 2)
	connect.AssertEqual(t, acting[silent].LastTime, countryActionTestStart)
	connect.AssertEqual(t, acting[disagrees].LastTime, countryActionTestStart.Add(8*time.Hour))

	for _, c := range []struct {
		after  time.Duration
		lapsed int
	}{
		{after: model.ProviderCountryVerdictMaxAge - time.Second},
		{after: model.ProviderCountryVerdictMaxAge, lapsed: 1},
	} {
		last, changes := continueCountryActions(countryActionTestActing(next), verdicts, nil, countryActionTestStart.Add(c.after), 25)
		connect.AssertEqual(t, *changes, deriveCountryActionChanges{lapsed: c.lapsed})
		connect.AssertEqual(t, countryActionTestActing(last)[silent] != nil, c.lapsed == 0)
		connect.AssertEqual(t, countryActionTestActing(last)[disagrees] != nil, true)
	}
}

// Another measured country takes a confirmed verdict of its own, and until then the
// provider stays as it is: the pings contradict its listed country either way. A verdict
// on another listed country is about another address, so what acted ends at once.
func TestCountryActionsFollowAChangedVerdict(t *testing.T) {
	clientId := server.NewId()
	start, _ := continueCountryActions(nil, []*model.DeriveCountryVerdict{countryActionTestVerdict(clientId, "jp", "de", 8*time.Hour)}, nil, countryActionTestStart, 25)
	runTime := countryActionTestStart.Add(8 * time.Hour)
	for _, c := range []struct {
		name      string
		listed    string
		measured  string
		confirmed bool
		maxNew    int
		acts      bool
		want      string
		changes   deriveCountryActionChanges
	}{
		{name: "another country, seen once", listed: "jp", measured: "fr", maxNew: 25, acts: true, want: "de"},
		{name: "no country, seen once", listed: "jp", measured: "", maxNew: 25, acts: true, want: "de"},
		{name: "another country, confirmed", listed: "jp", measured: "fr", confirmed: true, maxNew: 25, acts: true, want: "fr", changes: deriveCountryActionChanges{moved: 1}},
		{name: "no country, confirmed", listed: "jp", measured: "", confirmed: true, maxNew: 25, acts: true, want: "", changes: deriveCountryActionChanges{dropped: 1}},
		{name: "another listing, seen once", listed: "kr", measured: "de", maxNew: 25, changes: deriveCountryActionChanges{lapsed: 1}},
		{name: "turned off", listed: "jp", measured: "de", confirmed: true, changes: deriveCountryActionChanges{returned: 1}},
	} {
		verdict := countryActionTestVerdict(clientId, c.listed, c.measured, 8*time.Hour)
		verdict.Confirmed = c.confirmed
		next, changes := continueCountryActions(countryActionTestActing(start), []*model.DeriveCountryVerdict{verdict}, nil, runTime, c.maxNew)
		if len(next) != 0 != c.acts || *changes != c.changes {
			t.Errorf("%s: acts %d, %+v, want acts %t, %+v", c.name, len(next), *changes, c.acts, c.changes)
			continue
		}
		if c.acts && (next[0].MeasuredCountryCode != c.want || !next[0].LastTime.Equal(runTime)) {
			t.Errorf("%s: %+v, want measured %q", c.name, *next[0], c.want)
		}
	}
	// what acted before is not changed in place
	connect.AssertEqual(t, start[0].LastTime, countryActionTestStart)
}

// An unproven verdict does not renew a move, which lapses as if the provider had
// stopped pinging. A dropped provider stays dropped: its pings contradict its listed
// country either way.
func TestCountryActionsUnprovenVerdictsRenewNoMove(t *testing.T) {
	for _, measured := range []string{"de", ""} {
		clientId := server.NewId()
		actions, _ := continueCountryActions(nil, []*model.DeriveCountryVerdict{countryActionTestVerdict(clientId, "jp", measured, 8*time.Hour)}, nil, countryActionTestStart, 25)
		connect.AssertEqual(t, len(actions), 1)
		unproven := countryActionTestVerdict(clientId, "jp", "de", 0)
		unproven.Confirmed = false
		unproven.Unproven = true
		for age := 8 * time.Hour; age <= model.ProviderCountryVerdictMaxAge; age += 8 * time.Hour {
			var changes *deriveCountryActionChanges
			actions, changes = continueCountryActions(countryActionTestActing(actions), []*model.DeriveCountryVerdict{unproven}, nil, countryActionTestStart.Add(age), 25)
			lapses := measured != "" && age == model.ProviderCountryVerdictMaxAge
			if len(actions) == 0 != lapses || (changes.lapsed == 1) != lapses {
				t.Fatalf("measured %q, after %s: %d act, %+v", measured, age, len(actions), *changes)
			}
			if !lapses {
				connect.AssertEqual(t, actions[0].MeasuredCountryCode, measured)
			}
		}
	}
}

// The check names the providers whose pings agree, which is what ends a verdict: the one
// that stands where it is listed, and neither one that stands elsewhere nor one whose
// pings no place explains.
func TestCountryCheckNamesTheProvidersThatAgree(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	agreeing := world.provider("Osaka", "Osaka")
	elsewhere := world.provider("Osaka", "Frankfurt")
	unpinged := world.provider("Osaka", "Osaka")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(agreeing, extenderNodeId, 30)
		world.ping(elsewhere, extenderNodeId, 30)
	}
	check := world.check()
	connect.AssertEqual(t, check.agreedNodeIds, []string{agreeing})
	connect.AssertEqual(t, check.agreed, 1)
	connect.AssertEqual(t, slices.Contains(check.agreedNodeIds, unpinged), false)
}
