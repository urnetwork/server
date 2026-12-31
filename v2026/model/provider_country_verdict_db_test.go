package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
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

// The status that the provider's own network reads.
func countryVerdictTestStatus(ctx context.Context, t testing.TB, clientId server.Id) *ProviderStatus {
	t.Helper()
	var networkId server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT network_id FROM network_client WHERE client_id = $1`, clientId).Scan(&networkId))
	})
	statuses := GetProviderStatuses(ctx, networkId, []server.Id{clientId})
	connect.AssertEqual(t, len(statuses), 1)
	return statuses[0]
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

// A provider listed in one country whose confirmed pings place it in another is offered
// there and no longer in the country it was listed in, its region or its city, and one
// whose pings place it nowhere for certain is offered nowhere, and still answers who
// names it. Where the connections are listed stays, for the derivation and the points
// too, and once the pings agree again so does everything else.
func TestCountryVerdictMovesAndDropsAProvider(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		listed, measured := countryVerdictTestCity(ctx, "qm"), countryVerdictTestCity(ctx, "qn")
		connected := func(city *Location) server.Id { return countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1) }
		staying := []server.Id{connected(listed), connected(listed), connected(listed)}
		moved, dropped, local := connected(listed), connected(listed), connected(measured)
		all := append(slices.Clone(staying), moved, dropped)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, listed.LocationId, all...)
		countryVerdictTestServes(ctx, t, measured.CountryLocationId, local)

		verdicts := []*ProviderCountryVerdict{
			countryVerdictTestVerdict(moved, "qm", "qn", 0),
			countryVerdictTestVerdict(dropped, "qm", "", 0),
		}
		SetProviderCountryVerdicts(ctx, verdicts)
		// a drop waits for the export
		connect.AssertEqual(t, len(getProviderCountryDropsInForce(ctx, nil, server.NowUtc())), 0)
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{Located: 1, Set: 1})
		egressTestPasses(ctx, t)
		connect.AssertEqual(t, getProviderCountryDropsInForce(ctx, nil, server.NowUtc()), map[server.Id]bool{dropped: true})
		connect.AssertEqual(t, getProviderCountryDropsInForce(ctx, []server.Id{moved, local}, server.NowUtc()), map[server.Id]bool{})
		for _, locationId := range []server.Id{listed.LocationId, listed.RegionLocationId, listed.CountryLocationId} {
			countryVerdictTestServes(ctx, t, locationId, staying...)
		}
		countryVerdictTestServes(ctx, t, measured.CountryLocationId, local, moved)
		countryVerdictTestServes(ctx, t, measured.LocationId, local)
		countryReserveTestRedials(ctx, t, append(slices.Clone(all), local), nil)
		connect.AssertEqual(t, CountProviderEgress(ctx).ReasonCounts[ProviderExcludedCountry], int64(1))
		// their operators are told: the dropped one why it isn't offered, the moved
		// one, which nothing holds back, why it is listed there
		status := countryVerdictTestStatus(ctx, t, dropped)
		connect.AssertEqual(t, status.Reason, ProviderStatusReasonCountryUnconfirmed)
		connect.AssertEqual(t, status.ReasonCode, ProviderStatusCodeLocationInvalid)
		connect.AssertEqual(t, status.ReasonText, providerStatusReasonTexts[ProviderStatusReasonCountryUnconfirmed])
		status = countryVerdictTestStatus(ctx, t, moved)
		connect.AssertNotEqual(t, status.Reason, ProviderStatusReasonCountryUnconfirmed)
		connect.AssertEqual(t, status.Country.CountryCode, "qn")
		connect.AssertEqual(t, status.Country.Explanation, "Clients who choose Verdict Country qn can be offered this device: its network measurements fit that country rather than Verdict Country qm, where its internet address is listed.")
		connect.AssertEqual(t, countryVerdictTestStatus(ctx, t, staying[0]).Country.Explanation, "Clients who choose Verdict Country qm can be offered this device.")
		// without a publication the redial reads the rules through
		hardExclusionTestClear(ctx, t)
		readThrough, err := readProviderHardExclusions(ctx, []server.Id{moved, dropped, local})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(readThrough), 0)

		// the next derivation starts from where the connections are listed
		connect.AssertEqual(t, GetLastLookupCountryLocationIds(ctx, []server.Id{moved, dropped}), map[server.Id]server.Id{moved: listed.CountryLocationId, dropped: listed.CountryLocationId})

		// a run that finds the same keeps a drop in force
		SetProviderCountryVerdicts(ctx, verdicts)
		connect.AssertEqual(t, getProviderCountryDropsInForce(ctx, nil, server.NowUtc()), map[server.Id]bool{dropped: true})

		// the pings agree again
		SetProviderCountryVerdicts(ctx, nil)
		connect.AssertEqual(t, len(GetProviderCountryVerdicts(ctx)), 0)
		connect.AssertEqual(t, *SetProviderRealCountries(ctx), ProviderRealCountryChanges{Cleared: 1})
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
		countryReserveTestRedials(ctx, t, []server.Id{first, second, newer, older}, nil)

		third := countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, third)
		countryReserveTestRedials(ctx, t, []server.Id{first, second, third, older, newer}, nil)

		countryReserveTestWeights(ctx, third, 0.1, 0.1)
		egressTestCountryReserveOff(t)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, newer)

		// an expired verdict acts no more, whoever stopped renewing it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_country_verdict SET expire_time = $1`, server.NowUtc().Add(-time.Second)))
		})
		connect.AssertEqual(t, len(getProviderCountryDropsInForce(ctx, nil, server.NowUtc())), 0)
		egressTestPasses(ctx, t)
		countryVerdictTestServes(ctx, t, city.CountryLocationId, first, second, older, newer)
	})
}

// The setup of the tests below: five providers of one country, all modern by a
// post-quantum signal that the export and the requests read (the marker), one of them
// dropped by its pings.
func countryVerdictTestDropped(ctx context.Context, t testing.TB, name string) *capabilityTestFixture {
	t.Helper()
	t.Cleanup(clientScorePostQuantumReadyState.reset)
	enableSubscriberQualityPolicy(t)
	onlineTestFreshSubscriberCache(t)
	fixture := newCapabilityTestFixture(ctx, t, name)
	resetCountryCodeLocationIds()
	SetProviderCountryVerdicts(ctx, []*ProviderCountryVerdict{countryVerdictTestVerdict(fixture.a, "us", "", 0)})
	// the export's own marking follows the probe's state, which is not seeded here
	setReady := func() {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, ClientScorePostQuantumReadyKey, "1", time.Hour).Err())
		})
		clientScorePostQuantumReadyState.reset()
	}
	setReady()
	connect.AssertEqual(t, UpdateClientScores(ctx, time.Hour, 1), nil)
	connect.AssertEqual(t, UpdateClientLocations(ctx, time.Hour), nil)
	setReady()
	connect.AssertEqual(t, getProviderCountryDropsInForce(ctx, nil, server.NowUtc()), map[server.Id]bool{fixture.a: true})
	return fixture
}

// No search answers a dropped provider: in no mode, forced to the minimum neither, and
// by the client's own selection neither. The others of its country are answered.
func TestCountryVerdictKeepsADroppedProviderOutOfEverySearch(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := countryVerdictTestDropped(ctx, t, "Dropped")
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
			for _, forceMinimum := range []bool{false, true} {
				for _, providerSelect := range []*FindProviders2Select{nil, capabilityTestSelect("dualstack", "dualproto", 10, 0, 1, 0)} {
					providers := fixture.find(ctx, t, &FindProviders2Args{Count: 10, ForceCount: true, RankMode: rankMode, ForceMinimum: forceMinimum, Select: providerSelect}).Providers
					clientIds := egressTestIds(providers)
					if slices.Contains(clientIds, fixture.a) || !slices.Contains(clientIds, fixture.b) {
						t.Errorf("%s, minimum %t, selector %t: the dropped provider is answered %t, another one %t", rankMode, forceMinimum, providerSelect != nil, slices.Contains(clientIds, fixture.a), slices.Contains(clientIds, fixture.b))
					}
				}
			}
		}
	})
}

// Who has a dropped provider keeps it: a device's lookup that names its exit, which asks
// for a modern provider (FindProviders2ForLookup), is answered as before the verdict,
// alone and beside a search, whether it asks for post-quantum encryption or not.
func TestCountryVerdictAnswersWhoNamesADroppedProvider(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := countryVerdictTestDropped(ctx, t, "Named")
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
			for _, postQuantum := range []bool{false, true} {
				for _, specs := range [][]*ProviderSpec{
					{{ClientId: &fixture.a}},
					append(egressTestLocationSpec(fixture.city), &ProviderSpec{ClientId: &fixture.a}),
				} {
					providers := fixture.find(ctx, t, &FindProviders2Args{Specs: specs, Count: 1, RankMode: rankMode, RequireModernProvider: true, PostQuantumEncryption: postQuantum}).Providers
					if !slices.Contains(egressTestIds(providers), fixture.a) {
						t.Errorf("%s, post-quantum %t, %d specs: the exit it names is not answered", rankMode, postQuantum, len(specs))
					}
				}
			}
		}
	})
}

// A customer's fixed exit on a provider that is dropped then stays theirs: the sweep
// reads the real exclusions and holds, moves and marks nothing, in either replace mode,
// and the device's next check finds its exit assigned.
func TestCountryVerdictLeavesACustomerTheirUniqueExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		defer testResidentialExits()()
		// every provider is online, and the exclusions are the ones Main reads
		defer Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, nil
			},
			getProviderHardExclusions,
		)()
		dropped := testExitProviders(ctx, []string{"192.0.2.174"}, 2)[0]
		other := testExitProviders(ctx, []string{"192.0.2.175"}, 2)[0]
		providers = []*testExitProvider{dropped}
		strict := newTestStrictExit(t, ctx, providers, "")
		_, userSession := testUniqueExitProNetwork(ctx)
		created := testAuthUniqueExitProxy(t, userSession, UniqueExitReplaceAuto)
		connect.AssertEqual(t, created.Error == nil, true)
		auto := loadLiveProxyExitAssignment(ctx, *created.ClientId)
		connect.AssertEqual(t, auto.ProviderClientId, dropped.clientId)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, *created.ClientId, auto.AssignmentId, auto.EgressKey, strict.now), ProxyExitConfirmMatch)

		// there is another exit to move to
		providers = []*testExitProvider{dropped, other}
		verdicts := []*ProviderCountryVerdict{countryVerdictTestVerdict(dropped.clientId, "us", "", 0)}
		SetProviderCountryVerdicts(ctx, verdicts)
		setProviderCountryDropsInForce(ctx, verdicts, map[server.Id]bool{dropped.clientId: true})
		for range 2 {
			sweep := strict.sweep(ctx)
			connect.AssertEqual(t, []int{sweep.HeldCount, sweep.ReplacedCount, sweep.MarkedFailingCount}, []int{0, 0, 0})
			strict.assertAssigned(t, ctx)
			connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
			live := loadLiveProxyExitAssignment(ctx, *created.ClientId)
			if live.AssignmentId != auto.AssignmentId || live.State != proxyExitAssignmentActive || live.FailingReason != "" {
				t.Fatalf("the auto proxy's exit is %s %q, or another one", live.State, live.FailingReason)
			}
		}

		// a new customer gets the other one
		_, newSession := testUniqueExitProNetwork(ctx)
		next := testAuthUniqueExitProxy(t, newSession, UniqueExitReplaceAuto)
		connect.AssertEqual(t, next.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *next.ClientId).ProviderClientId, other.clientId)
	})
}

// A unique exit is its address and shows the address's country. A provider that its
// pings dropped, or whose real country is another one than that, is not drawn for one
// and not counted, and any other is: moved to the address's country, or waiting for the
// task.
func TestCountryVerdictKeepsUniqueExitsWhereTheirAddressIs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		// their addresses are in the US
		providers = testExitProviders(ctx, []string{"192.0.2.170", "192.0.2.171", "192.0.2.172", "192.0.2.173", "192.0.2.176"}, 2)
		away, home, waiting, plain, dropped := providers[0].clientId, providers[1].clientId, providers[2].clientId, providers[3].clientId, providers[4].clientId
		defer testResidentialExits()()
		networkId, userSession := testUniqueExitProNetwork(ctx)
		us, elsewhere := egressTestCity(ctx, "Albany", "New York", "United States", "us"), countryVerdictTestCity(ctx, "qn")
		now := server.NowUtc()
		draws := func(want ...server.Id) {
			t.Helper()
			candidates, err := drawUniqueExitCandidates(ctx, userSession, networkId, []*ProviderSpec{{BestAvailable: true}}, nil, "", DefaultUniqueExitSettings(), now, 16)
			connect.AssertEqual(t, err, nil)
			drawn := []server.Id{}
			for _, candidate := range candidates {
				drawn = append(drawn, candidate.ProviderClientId)
			}
			connect.AssertEqual(t, countryFloorTestSortedIds(drawn), countryFloorTestSortedIds(want))
			counted := []server.Id{}
			for _, provider := range readUniqueExitResidentialSupplyCohort(ctx, now.Add(-time.Hour), now.Add(-time.Hour)) {
				connect.AssertEqual(t, provider.countryCode, "us")
				counted = append(counted, provider.clientId)
			}
			// the count takes the dropped ones out by the export's decision
			connect.AssertEqual(t, slices.Contains(counted, away), slices.Contains(want, away))
			connect.AssertEqual(t, slices.Contains(counted, home) && slices.Contains(counted, waiting) && slices.Contains(counted, plain), true)
		}
		listed := func(clientId server.Id, location *Location, connectionLocation *Location) {
			var connectionCountryLocationId *server.Id
			if connectionLocation != nil {
				connectionCountryLocationId = &connectionLocation.CountryLocationId
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_client_location_reliability (client_id, update_block_number, country_location_id, connection_country_location_id, client_address_hash_count, location_count, connected, arin_risk, arin_non_quality)
					VALUES ($1, 1, $2, $3, 1, 1, true, false, false)
					ON CONFLICT (client_id) DO UPDATE SET country_location_id = $2, connection_country_location_id = $3
				`, clientId, location.CountryLocationId, connectionCountryLocationId))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_egress_location SET egress_class = $2, egress_class_observed_at = $3 WHERE client_id = $1`, clientId, ProviderEgressClassResidential, now))
			})
		}
		for _, provider := range providers {
			listed(provider.clientId, us, nil)
		}
		draws(away, home, waiting, plain, dropped)

		listed(away, elsewhere, us)
		listed(home, us, elsewhere)
		verdicts := []*ProviderCountryVerdict{
			countryVerdictTestVerdict(waiting, "us", "qn", 0),
			countryVerdictTestVerdict(dropped, "us", "", 0),
		}
		SetProviderCountryVerdicts(ctx, verdicts)
		setProviderCountryDropsInForce(ctx, verdicts[1:], map[server.Id]bool{dropped: true})
		draws(home, waiting, plain)

		// the pings agree again
		SetProviderCountryVerdicts(ctx, nil)
		listed(away, us, nil)
		draws(away, home, waiting, plain, dropped)
	})
}
