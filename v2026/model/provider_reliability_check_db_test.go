package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Serving needs a completed reliability check (providerReliabilityUncheckedSql).
// The location pass marks a returning or new provider connected before the
// score pass that follows it writes the provider's first scores, and the
// passes run about 45 minutes apart. These tests run the passes in the order
// the taskworker runs them and stop between the two, the state in which
// missing history used to read as neutral, so the ordering is forced by the
// state transitions themselves, never by timing. They use no symbol the fix
// added, so they run unchanged against the code before it, where every
// provider below without a check is served.

// Connects a public provider at the city whose ten URL runs in the window all
// passed: the probe evidence a returning provider has before its check.
func reliabilityCheckTestConnect(ctx context.Context, t testing.TB, networkId server.Id, city *Location) *egressTestProvider {
	t.Helper()
	provider := egressTestConnectOn(ctx, t, networkId, city, egressTestFast, nil, nil)
	egressTestHealth(ctx, provider.clientId, server.NowUtc(), 10, 0)
	return provider
}

// Writes the scores of a completed check that found each provider steadily
// connected over every lookback, as the score pass writes them.
func reliabilityCheckTestCheckPasses(ctx context.Context, clientIds ...server.Id) {
	for _, clientId := range clientIds {
		for lookbackIndex := range ClientLookbacks {
			egressTestReliability(ctx, clientId, lookbackIndex, 1, 1)
		}
	}
}

// The providers FindProviders2 answers at the location in the mode, sorted.
func reliabilityCheckTestFind(ctx context.Context, t testing.TB, location *Location, rankMode RankMode) []server.Id {
	t.Helper()
	return countryFloorTestSortedIds(egressTestIds(egressTestFind(ctx, t, egressTestLocationSpec(location), rankMode, 10, false, server.NewId())))
}

// Checks what the export and the count pass serve at the city and its
// country: Online answers exactly served, no mode answers a held provider,
// the published count is served's, and a redial that names a provider is
// refused exactly for the held ones.
func reliabilityCheckTestServes(ctx context.Context, t testing.TB, city *Location, served []server.Id, held []server.Id) {
	t.Helper()
	country := &Location{LocationId: city.CountryLocationId}
	for _, location := range []*Location{country, city} {
		if answered := reliabilityCheckTestFind(ctx, t, location, RankModeOnline); !slices.Equal(answered, countryFloorTestSortedIds(served)) {
			t.Fatalf("%s online answered %v, want %v (held %v)", location.LocationId, answered, countryFloorTestSortedIds(served), held)
		}
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			answered := reliabilityCheckTestFind(ctx, t, location, rankMode)
			for _, clientId := range held {
				if slices.Contains(answered, clientId) {
					t.Fatalf("%s %s answered %s, which has no completed reliability check", location.LocationId, rankMode, clientId)
				}
			}
		}
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, location), len(served))
	}
	excluded, err := getProviderHardExclusions(ctx, append(slices.Clone(served), held...))
	connect.AssertEqual(t, err, nil)
	for _, clientId := range served {
		if excluded[clientId] {
			t.Fatalf("a named redial refuses %s, which passed its check", clientId)
		}
	}
	for _, clientId := range held {
		if !excluded[clientId] {
			t.Fatalf("a named redial reaches %s, which has no completed reliability check", clientId)
		}
	}
}

// The root cause: a provider back after an outage, connected and passing its
// URL probes, with no completed reliability check, was admitted. Back after
// more than 12 hours offline it has no scores; back after more than an hour
// it has only its 12 hour row, which passes. Either is held out of every
// mode, the location count and a named redial while a checked provider
// beside it is served, and the export right after its check passes admits
// it.
func TestReliabilityCheckHoldsReturningProviderUntilItPasses(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestCountryReserveOff(t)
		city := egressTestCity(ctx, "Returning City", "Returning Region", "Returning Country", "qm")
		resetCountryCodeLocationIds()

		steady := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		reliabilityCheckTestCheckPasses(ctx, steady.clientId)
		unscored := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		twelveHours := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		egressTestReliability(ctx, twelveHours.clientId, len(ClientLookbacks)-1, 0.9, 0.9)

		// the location pass marks them connected; the score pass has not run
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId}, []server.Id{unscored.clientId, twelveHours.clientId})

		// the check completes and passes
		reliabilityCheckTestCheckPasses(ctx, unscored.clientId, twelveHours.clientId)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId, unscored.clientId, twelveHours.clientId}, nil)
	})
}

// A check that fails keeps the provider held, as before: a completed check
// admits only by passing every floor.
func TestReliabilityCheckFailingFirstCheckStaysHeld(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestCountryReserveOff(t)
		city := egressTestCity(ctx, "Failing Check City", "Failing Check Region", "Failing Check Country", "qn")
		resetCountryCodeLocationIds()

		steady := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		reliabilityCheckTestCheckPasses(ctx, steady.clientId)
		returning := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId}, []server.Id{returning.clientId})

		// back for 20 of the hour's 60 blocks: the hour floor fails
		egressTestReliability(ctx, returning.clientId, 0, 1, 1)
		egressTestReliability(ctx, returning.clientId, providerReliabilityWitnessLookbackIndex, 20.0/60, 20.0/60)
		egressTestReliability(ctx, returning.clientId, len(ClientLookbacks)-1, 0.9, 0.9)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId}, []server.Id{returning.clientId})
	})
}

// A redial that names a provider outside the published cohort reads its
// exclusions through, with the export's rules: a connected provider without
// a completed check is refused there too, and reached once its check passes.
func TestReliabilityCheckReadThroughRefusesUncheckedNamedProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Read Through City", "Read Through Region", "Read Through Country", "qo")

		steady := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		reliabilityCheckTestCheckPasses(ctx, steady.clientId)
		returning := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		// the location pass alone: no export or count publishes a cohort
		now := server.NowUtc()
		UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
		hardExclusionTestClear(ctx, t)

		excluded, err := getProviderHardExclusions(ctx, []server.Id{steady.clientId, returning.clientId})
		connect.AssertEqual(t, err, nil)
		if excluded[steady.clientId] || !excluded[returning.clientId] {
			t.Fatalf("read-through exclusions %v: want only %s, which has no completed reliability check", excluded, returning.clientId)
		}

		reliabilityCheckTestCheckPasses(ctx, returning.clientId)
		excluded, err = getProviderHardExclusions(ctx, []server.Id{steady.clientId, returning.clientId})
		connect.AssertEqual(t, err, nil)
		if len(excluded) != 0 {
			t.Fatalf("read-through exclusions %v after both checks passed", excluded)
		}
	})
}

// A new provider in its qualification grace keeps the probe path it had: the
// location pass opens its URL probe cycle without reliability history, and
// its probes run. A passing probe does not admit it to serving; its first
// passing check does, at the export right after it, with no wait of its own.
func TestReliabilityCheckNewProviderProbedInGraceAndAdmittedOnFirstPass(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestCountryReserveOff(t)
		city := egressTestCity(ctx, "New Provider City", "New Provider Region", "New Provider Country", "qp")
		resetCountryCodeLocationIds()

		steady := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		reliabilityCheckTestCheckPasses(ctx, steady.clientId)
		newProvider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		attemptTime := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_intent_probe_priority (client_id, priority_since, update_time)
				VALUES ($1, $2, $2)`, newProvider.clientId, attemptTime))
		})

		egressTestPasses(ctx, t)
		if cycle := testingReadHistoryAdmissionCycle(t, ctx, newProvider.clientId); !cycle.exists || !cycle.eligible {
			t.Fatalf("the grace no longer opens the new provider's URL probe cycle: %+v", cycle)
		}
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId}, []server.Id{newProvider.clientId})

		// its probes pass in the grace: still no check
		egressTestHealth(ctx, newProvider.clientId, server.NowUtc(), 10, 0)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId}, []server.Id{newProvider.clientId})

		// its first passing check
		reliabilityCheckTestCheckPasses(ctx, newProvider.clientId)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{steady.clientId, newProvider.clientId}, nil)
	})
}

// Until any provider has a witness score no hour has been judged, as in a new
// environment, and missing history stays neutral, so the pool is not emptied:
// unchecked providers are served on their probes. The first witness score
// turns the rule on for every provider without one.
func TestReliabilityCheckRuleWaitsForTheFleetsFirstWitness(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestCountryReserveOff(t)
		city := egressTestCity(ctx, "First Witness City", "First Witness Region", "First Witness Country", "qq")
		resetCountryCodeLocationIds()

		first := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		second := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{first.clientId, second.clientId}, nil)

		reliabilityCheckTestCheckPasses(ctx, first.clientId)
		egressTestPasses(ctx, t)
		reliabilityCheckTestServes(ctx, t, city, []server.Id{first.clientId}, []server.Id{second.clientId})
	})
}

// Both filters every serving reader loads, the fleet's and the one scoped to
// a cohort, hold a connected, valid provider without a check as a failure of
// the reliability gate and a hard exclusion, and nothing else: not a checked
// provider, nor a disconnected one without scores.
func TestReliabilityCheckFiltersHoldOnlyConnectedUncheckedProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Filter City", "Filter Region", "Filter Country", "qr")

		steady := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		reliabilityCheckTestCheckPasses(ctx, steady.clientId)
		unchecked := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		departed := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		connect.AssertEqual(t, DisconnectNetworkClient(ctx, departed.connectionId), nil)
		now := server.NowUtc()
		UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)

		clientIds := []server.Id{steady.clientId, unchecked.clientId, departed.clientId}
		for name, filter := range map[string]providerCountFilter{
			"fleet":  newProviderCountFilter(ctx, true),
			"scoped": newProviderCountFilterForClients(ctx, clientIds),
		} {
			for _, c := range []struct {
				clientId server.Id
				held     bool
			}{
				{steady.clientId, false},
				{unchecked.clientId, true},
				{departed.clientId, false},
			} {
				facts := filter.egressFacts(c.clientId, nil, nil, nil, egressIndexSettings())
				if facts.reliabilityFailed != c.held || filter.hasHardEgressFailure(c.clientId) != c.held {
					t.Errorf("%s filter: %s reliability failed %t, hard excluded %t, want %t", name, c.clientId, facts.reliabilityFailed, filter.hasHardEgressFailure(c.clientId), c.held)
				}
			}
		}
	})
}

// The provider status tells an operator why a connected provider without a
// check is not offered: its hour has no check yet, which holds it back, while
// a checked provider on the same network is offered as before.
func TestReliabilityCheckProviderStatusTellsTheWait(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestCountryReserveOff(t)
		city := egressTestCity(ctx, "Status City", "Status Region", "Status Country", "qs")
		resetCountryCodeLocationIds()
		networkId := server.NewId()

		steady := reliabilityCheckTestConnect(ctx, t, networkId, city)
		reliabilityCheckTestCheckPasses(ctx, steady.clientId)
		unchecked := reliabilityCheckTestConnect(ctx, t, networkId, city)
		egressTestPasses(ctx, t)

		statuses := map[server.Id]*ProviderStatus{}
		for _, status := range GetProviderStatuses(ctx, networkId, []server.Id{steady.clientId, unchecked.clientId}) {
			statuses[status.ClientId] = status
		}
		if status := statuses[steady.clientId]; status == nil || !status.Admission.ReliabilityOk {
			t.Fatalf("the checked provider's status = %+v", status)
		}
		status := statuses[unchecked.clientId]
		if status == nil || status.Admission.ReliabilityOk || status.Reason != ProviderStatusReasonReliabilityWarmingUp {
			t.Fatalf("the unchecked provider's status = %+v", status)
		}
		if hour := testingProviderStatusNumber(status, ProviderStatusNumberReliability1h); hour == nil || hour.Passes || hour.HasValue {
			t.Fatalf("the unchecked provider's hour = %+v, want no value and a hold", hour)
		}
	})
}

// The URL-success rule's country guard counts a provider waiting for its
// check by its URLs, as it did before the hold: two unchecked providers whose
// URLs load keep the probe judged working in their country, so the checked
// provider there that never loaded one stays out, while the unchecked ones
// are held. Left out of the guard, they would leave the country with no
// measured success, which reads as a probe that fails there, and the dead
// provider would be served.
func TestReliabilityCheckCountryGuardCountsUncheckedProviders(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		egressTestCountryReserveOff(t)
		egressTestCountryFloorOff(t)
		city := egressTestCity(ctx, "Guard City", "Guard Region", "Guard Country", "qt")
		resetCountryCodeLocationIds()

		dead := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestHealth(ctx, dead.clientId, server.NowUtc(), 5, 5)
		reliabilityCheckTestCheckPasses(ctx, dead.clientId)
		returning := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		returning2 := reliabilityCheckTestConnect(ctx, t, server.NewId(), city)
		egressTestPasses(ctx, t)

		reliabilityCheckTestServes(ctx, t, city, nil, []server.Id{returning.clientId, returning2.clientId})
		// the URL-success rule keeps the dead provider out of every answer
		// and the count, though it is no hard exclusion: a redial that names
		// it still reaches it
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			if slices.Contains(reliabilityCheckTestFind(ctx, t, city, rankMode), dead.clientId) {
				t.Fatalf("%s answered the provider that never loaded a URL", rankMode)
			}
		}
	})
}
