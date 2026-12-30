package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The country verdicts against the database: the passes in the order the taskworker runs
// them, then FindProviders2, the location counts and a redial that names a provider.

// A verdict that acts since `act` ago.
func countryVerdictTestVerdict(clientId server.Id, listed string, measured string, act time.Duration) *ProviderCountryVerdict {
	now := server.NowUtc()
	return &ProviderCountryVerdict{ClientId: clientId, ListedCountryCode: listed, MeasuredCountryCode: measured, ActTime: now.Add(-act), LastTime: now}
}

func countryVerdictTestCity(ctx context.Context, countryCode string) *Location {
	city := egressTestCity(ctx, "Verdict City "+countryCode, "Verdict Region "+countryCode, "Verdict Country "+countryCode, countryCode)
	resetCountryCodeLocationIds()
	return city
}

// Checks what a place serves: exactly the wanted providers in every mode, and as many in
// its published count.
func countryVerdictTestServes(ctx context.Context, t testing.TB, locationId server.Id, want ...server.Id) {
	t.Helper()
	location := &Location{LocationId: locationId}
	for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
		if answered, _ := countryFloorTestFind(ctx, t, location, rankMode); !slices.Equal(answered, countryFloorTestSortedIds(want)) {
			t.Fatalf("%s: answered %v, want %v", rankMode, answered, want)
		}
	}
	connect.AssertEqual(t, egressTestLocationCount(ctx, t, location), len(want))
}

// A provider listed in one country whose pings place it in another is offered there and
// no longer in the country it was listed in, its region or its city, and one whose pings
// place it nowhere for certain is offered nowhere, by its own name neither. Where the
// connections are listed stays, and once the pings agree again so does everything else.
func TestCountryVerdictMovesAndDropsAProvider(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		listed, measured := countryVerdictTestCity(ctx, "qm"), countryVerdictTestCity(ctx, "qn")
		staying := []server.Id{}
		for range 3 {
			staying = append(staying, countryReserveTestConnect(ctx, t, listed, egressTestFast, 1, 1))
		}
		moved := countryReserveTestConnect(ctx, t, listed, egressTestFast, 1, 1)
		dropped := countryReserveTestConnect(ctx, t, listed, egressTestFast, 1, 1)
		local := countryReserveTestConnect(ctx, t, measured, egressTestFast, 1, 1)
		all := append(slices.Clone(staying), moved, dropped)

		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, listed.LocationId, all...)
		countryVerdictTestServes(ctx, t, measured.CountryLocationId, local)

		SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{
			countryVerdictTestVerdict(moved, "qm", "qn", 0),
			countryVerdictTestVerdict(dropped, "qm", "", 0),
		})
		// a verdict waits for the export
		connect.AssertEqual(t, len(getProviderCountryVerdictsInForce(ctx, nil, server.NowUtc())), 0)
		egressTestPasses(ctx, t)
		connect.AssertEqual(t, getProviderCountryVerdictsInForce(ctx, nil, server.NowUtc()), map[server.Id]string{moved: "qn", dropped: ""})
		connect.AssertEqual(t, getProviderCountryVerdictsInForce(ctx, []server.Id{dropped, local}, server.NowUtc()), map[server.Id]string{dropped: ""})
		for _, locationId := range []server.Id{listed.LocationId, listed.RegionLocationId, listed.CountryLocationId} {
			countryVerdictTestServes(ctx, t, locationId, staying...)
		}
		countryVerdictTestServes(ctx, t, measured.CountryLocationId, local, moved)
		countryVerdictTestServes(ctx, t, measured.LocationId, local)
		countryReserveTestRedials(ctx, t, append(slices.Clone(staying), moved, local), []server.Id{dropped})
		connect.AssertEqual(t, CountProviderEgress(ctx).ReasonCounts[ProviderExcludedCountry], int64(1))
		// without a publication the redial reads the rules through
		hardExclusionTestClear(ctx, t)
		readThrough, err := readProviderHardExclusions(ctx, []server.Id{moved, dropped, local})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, readThrough, map[server.Id]bool{dropped: true})

		// the next derivation starts from where the connections are listed
		connect.AssertEqual(t, GetLastLookupCountryLocationIds(ctx, []server.Id{moved, dropped}), map[server.Id]server.Id{moved: listed.CountryLocationId, dropped: listed.CountryLocationId})

		// a run that finds the same keeps them in force, one that names another
		// country waits for the export again
		SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{
			countryVerdictTestVerdict(moved, "qm", "", 0),
			countryVerdictTestVerdict(dropped, "qm", "", 0),
		})
		connect.AssertEqual(t, getProviderCountryVerdictsInForce(ctx, nil, server.NowUtc()), map[server.Id]string{dropped: ""})

		// the pings agree again
		SetProviderCountryVerdicts(ctx, nil)
		connect.AssertEqual(t, len(GetProviderCountryVerdicts(ctx)), 0)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, listed.LocationId, all...)
		countryVerdictTestServes(ctx, t, measured.CountryLocationId, local)
		countryReserveTestRedials(ctx, t, append(all, local), nil)
	})
}

// A country of four, two of them contradicted by their pings, keeps three: the newer
// verdict waits. When another provider comes, it acts too, and when that one leaves, the
// provider is back with the next export.
func TestCountryVerdictKeepsThreeInACountry(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := countryVerdictTestCity(ctx, "qo")
		first, second := countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1), countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1)
		older, newer := countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1), countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1)
		SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{
			countryVerdictTestVerdict(older, "qo", "", 8*time.Hour),
			countryVerdictTestVerdict(newer, "qo", "", 0),
		})
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, newer)
		countryReserveTestRedials(ctx, t, []server.Id{first, second, newer}, []server.Id{older})

		third := countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, third)
		countryReserveTestRedials(ctx, t, []server.Id{first, second, third}, []server.Id{older, newer})

		countryReserveTestWeights(ctx, third, 0.1, 0.1)
		egressTestCountryReserveOff(t)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, newer)

		// an expired verdict acts no more, whoever stopped renewing it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_country_verdict SET expire_time = $1`, server.NowUtc().Add(-time.Second)))
		})
		connect.AssertEqual(t, len(getProviderCountryVerdictsInForce(ctx, nil, server.NowUtc())), 0)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, older, newer)
	})
}

// A unique exit is its address and shows the address's country. A provider that its
// pings moved away from there is not drawn for one, and any other is: moved to the
// country its address names, with a verdict that is not in force, or without one.
func TestCountryVerdictKeepsUniqueExitsWhereTheirAddressIs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		// their addresses are in the US
		providers = testExitProviders(ctx, []string{"192.0.2.170", "192.0.2.171", "192.0.2.172", "192.0.2.173"}, 2)
		away, home, waiting, plain := providers[0].clientId, providers[1].clientId, providers[2].clientId, providers[3].clientId
		defer testResidentialExits()()
		networkId, userSession := testUniqueExitProNetwork(ctx)
		draws := func(want ...server.Id) {
			t.Helper()
			candidates, err := drawUniqueExitCandidates(ctx, userSession, networkId, []*ProviderSpec{{BestAvailable: true}}, nil, "", DefaultUniqueExitSettings(), server.NowUtc(), 16)
			connect.AssertEqual(t, err, nil)
			drawn := []server.Id{}
			for _, candidate := range candidates {
				drawn = append(drawn, candidate.ProviderClientId)
			}
			connect.AssertEqual(t, countryFloorTestSortedIds(drawn), countryFloorTestSortedIds(want))
		}
		draws(away, home, waiting, plain)

		verdicts := []*ProviderCountryVerdict{
			countryVerdictTestVerdict(away, "us", "qn", 0),
			countryVerdictTestVerdict(home, "qn", "us", 0),
			countryVerdictTestVerdict(waiting, "us", "qn", 0),
		}
		SetProviderCountryVerdicts(ctx, verdicts)
		setProviderCountryVerdictsInForce(ctx, verdicts, map[server.Id]string{away: "qn", home: "us"})
		draws(home, waiting, plain)

		// the pings agree again
		SetProviderCountryVerdicts(ctx, nil)
		draws(away, home, waiting, plain)
	})
}
