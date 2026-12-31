package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The country reserve against the database: the passes in the order the taskworker runs
// them, then FindProviders2, the location counts, a redial that names a provider, and the
// website checks. These tests use no symbol the reserve added, so they run unchanged
// against the code before it, where every provider the reliability rule holds is out of
// every answer and its checks stop.

// Connects a public provider whose ten URL runs in the window passed, with reliability
// weights for the last hour and half a day, zero for a lookback without a score.
func countryReserveTestConnect(ctx context.Context, t testing.TB, city *Location, performance egressTestPerformance, hour float64, halfDay float64) server.Id {
	t.Helper()
	provider := egressTestConnect(ctx, t, city, performance, nil, nil)
	egressTestHealth(ctx, provider.clientId, server.NowUtc(), 10, 0)
	countryReserveTestWeights(ctx, provider.clientId, hour, halfDay)
	return provider.clientId
}

func countryReserveTestWeights(ctx context.Context, clientId server.Id, hour float64, halfDay float64) {
	for lookbackIndex, weight := range map[int]float64{
		providerReliabilityWitnessLookbackIndex: hour,
		len(ClientLookbacks) - 1:                halfDay,
	} {
		if weight != 0 {
			egressTestReliability(ctx, clientId, lookbackIndex, weight, weight)
		}
	}
}

// Checks what the country and the city serve: passing and reserve in every mode, the
// reserve in the Online fallback's band and after the others, both in the published
// count, and a redial that names one of held refused, one of the others not.
func countryReserveTestServes(ctx context.Context, t testing.TB, city *Location, passing []server.Id, reserve []server.Id, held []server.Id) {
	t.Helper()
	served := append(slices.Clone(passing), reserve...)
	for _, location := range []*Location{{LocationId: city.CountryLocationId}, city} {
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
			answered, providers := countryFloorTestFind(ctx, t, location, rankMode)
			if !slices.Equal(answered, countryFloorTestSortedIds(served)) {
				t.Fatalf("%s: answered %v, want passing %v and reserve %v", rankMode, answered, passing, reserve)
			}
			for i, provider := range providers {
				if inReserve := slices.Contains(reserve, provider.ClientId); inReserve != (len(passing) <= i) {
					t.Fatalf("%s: answered %v in this order, want the reserve %v last", rankMode, egressTestIds(providers), reserve)
				} else if inReserve && rankMode != RankModeOnline && provider.Tier < 2*egressTestBackfillOffset() {
					t.Fatalf("%s: a provider in reserve was answered at tier %d, ahead of the Online fallback's band", rankMode, provider.Tier)
				}
			}
		}
		connect.AssertEqual(t, egressTestLocationCount(ctx, t, location), len(served))
	}
	countryReserveTestRedials(ctx, t, served, held)
}

// Checks that an answer too short for everyone holds the passing providers alone, with
// and without selectors and in every mode, a forced minimum included, and that a longer
// one gives the reserve a later tier than theirs, where a client looks last.
func countryReserveTestComesLast(ctx context.Context, t testing.TB, location *Location, passing []server.Id, reserve []server.Id) {
	t.Helper()
	find := func(rankMode RankMode, forceMinimum bool, selected *FindProviders2Select, count int) []*FindProvidersProvider {
		clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "country-reserve", false, false))
		result, err := FindProviders2(&FindProviders2Args{
			Specs: egressTestLocationSpec(location), Count: count, ForceCount: true,
			RankMode: rankMode, ForceMinimum: forceMinimum, Select: selected,
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		return result.Providers
	}
	for _, selected := range []*FindProviders2Select{nil, {}} {
		for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
			for _, forceMinimum := range []bool{false, true} {
				for range 20 {
					if answered := countryFloorTestSortedIds(egressTestIds(find(rankMode, forceMinimum, selected, len(passing)))); !slices.Equal(answered, countryFloorTestSortedIds(passing)) {
						t.Fatalf("%s force %t selectors %t: a short answer is %v, want the passing %v", rankMode, forceMinimum, selected != nil, answered, passing)
					}
				}
				lastTier := -1
				providers := find(rankMode, forceMinimum, selected, len(passing)+len(reserve))
				for _, provider := range providers {
					if slices.Contains(passing, provider.ClientId) {
						lastTier = max(lastTier, provider.Tier)
					}
				}
				reserveCount := 0
				for _, provider := range providers {
					if slices.Contains(reserve, provider.ClientId) {
						reserveCount += 1
						if provider.Tier < lastTier || provider.Tier == lastTier && lastTier < ClientScoreCutoffTier {
							t.Fatalf("%s force %t selectors %t: a provider in reserve has tier %d beside a passing one's %d", rankMode, forceMinimum, selected != nil, provider.Tier, lastTier)
						}
					}
				}
				if reserveCount != len(reserve) {
					t.Fatalf("%s force %t selectors %t: answered %d of the reserve's %d", rankMode, forceMinimum, selected != nil, reserveCount, len(reserve))
				}
			}
		}
	}
}

func countryReserveTestRedials(ctx context.Context, t testing.TB, served []server.Id, held []server.Id) {
	t.Helper()
	excluded, err := getProviderHardExclusions(ctx, append(slices.Clone(served), held...))
	connect.AssertEqual(t, err, nil)
	for _, clientId := range served {
		if excluded[clientId] {
			t.Fatalf("a named redial refuses %s, which is on offer", clientId)
		}
	}
	for _, clientId := range held {
		if !excluded[clientId] {
			t.Fatalf("a named redial reaches %s, which is held", clientId)
		}
	}
}

// A country with one provider that passes gets the two steadiest of those the
// reliability rule alone holds, after the passing one although that one is slower, and
// the third stays held. It ends by itself: once three pass, only they are on offer, and
// the published exclusions name the others again.
func TestCountryReserveServesACountryWithTooFewUntilThreePass(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Reserve City", "Reserve Region", "Reserve Country", "qm")
		resetCountryCodeLocationIds()

		passing := countryReserveTestConnect(ctx, t, city, egressTestSlow, 1, 1)
		shortHistory := countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 0.4)
		reconnected := countryReserveTestConnect(ctx, t, city, egressTestFast, 0.9, 0.9)
		unjudged := countryReserveTestConnect(ctx, t, city, egressTestFast, 0, 0)
		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, city, []server.Id{passing}, []server.Id{shortHistory, reconnected}, []server.Id{unjudged})
		countryReserveTestComesLast(ctx, t, city, []server.Id{passing}, []server.Id{shortHistory, reconnected})

		// the same after the next passes
		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, city, []server.Id{passing}, []server.Id{shortHistory, reconnected}, []server.Id{unjudged})

		// two more pass
		countryReserveTestWeights(ctx, shortHistory, 1, 0.8)
		countryReserveTestWeights(ctx, unjudged, 1, 0.8)
		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, city, []server.Id{passing, shortHistory, unjudged}, nil, []server.Id{reconnected})
	})
}

// A country with three passing providers offers nobody the reliability rule holds.
func TestCountryReserveLeavesACountryWithEnoughUnchanged(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Enough City", "Enough Region", "Enough Country", "qn")
		resetCountryCodeLocationIds()

		passing := []server.Id{}
		for range 3 {
			passing = append(passing, countryReserveTestConnect(ctx, t, city, egressTestFast, 1, 1))
		}
		held := countryReserveTestConnect(ctx, t, city, egressTestFast, 0.9, 0.9)
		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, city, passing, nil, []server.Id{held})
	})
}

// Nobody passes, and of the four the reliability rule holds three have another rule
// against them: a network risk, a TLS finding and a zero-carry verdict. Only the fourth
// is served, from every answer and from the exclusions a redial reads through.
func TestCountryReserveWaivesNoOtherRule(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Rules City", "Rules Region", "Rules Country", "qo")
		resetCountryCodeLocationIds()
		// some provider of the fleet has a judged hour, or missing history is neutral
		elsewhere := egressTestCity(ctx, "Elsewhere City", "Elsewhere Region", "Elsewhere Country", "qp")
		resetCountryCodeLocationIds()
		countryReserveTestConnect(ctx, t, elsewhere, egressTestFast, 1, 1)

		held := countryReserveTestConnect(ctx, t, city, egressTestFast, 0.3, 0.3)
		risky := egressTestConnect(ctx, t, city, egressTestFast, nil, &ConnectionLocationScores{ArinQualityVerified: true, ArinRisk: true}).clientId
		egressTestHealth(ctx, risky, server.NowUtc(), 10, 0)
		countryReserveTestWeights(ctx, risky, 0.9, 0.9)
		tls := countryReserveTestConnect(ctx, t, city, egressTestFast, 0.9, 0.9)
		zeroCarry := countryReserveTestConnect(ctx, t, city, egressTestFast, 0.9, 0.9)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE provider_egress_health
				SET tls_authentication_failure = true, legacy_tls_authentication_failure = true, legacy_tls_cleared_at = NULL
				WHERE client_id = $1`, tls))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO provider_zero_carry (
					client_id, create_time, expire_time, client_version,
					contract_count, network_count, carried_byte_count
				)
				VALUES ($1, $2, $3, '', 10, 3, 0)`, zeroCarry, server.NowUtc(), server.NowUtc().Add(time.Hour)))
		})
		egressTestPasses(ctx, t)
		excluded := []server.Id{risky, tls, zeroCarry}
		countryReserveTestServes(ctx, t, city, nil, []server.Id{held}, excluded)

		// without a publication the redial reads the rules through
		hardExclusionTestClear(ctx, t)
		readThrough, err := readProviderHardExclusions(ctx, append(slices.Clone(excluded), held))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, readThrough, map[server.Id]bool{risky: true, tls: true, zeroCarry: true})
	})
}

// The website checks of a provider the reserve holds go on, those of one without a
// passed check included, which is on offer once one passes. Where a country has enough,
// the checks of a provider the reliability rule holds stop as before.
func TestCountryReserveKeepsTheChecksRunning(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		thin := egressTestCity(ctx, "Checks City", "Checks Region", "Checks Country", "qq")
		enough := egressTestCity(ctx, "Plenty City", "Plenty Region", "Plenty Country", "qr")
		resetCountryCodeLocationIds()
		for range 3 {
			countryReserveTestConnect(ctx, t, enough, egressTestFast, 1, 1)
		}
		heldElsewhere := countryReserveTestConnect(ctx, t, enough, egressTestFast, 0.9, 0.9)

		held := countryReserveTestConnect(ctx, t, thin, egressTestFast, 0.9, 0.9)
		unmeasured := egressTestConnect(ctx, t, thin, egressTestFast, nil, nil).clientId
		for range 2 {
			// the export admits them at once, and the next location pass keeps them
			egressTestPasses(ctx, t)
			countryReserveTestServes(ctx, t, thin, nil, []server.Id{held}, []server.Id{unmeasured})
			for clientId, checked := range map[server.Id]bool{held: true, unmeasured: true, heldElsewhere: false} {
				if cycle := testingReadHistoryAdmissionCycle(t, ctx, clientId); cycle.eligible != checked {
					t.Fatalf("held %s, unmeasured %s: the checks of %s are on: %t, want %t", held, unmeasured, clientId, cycle.eligible, checked)
				}
			}
		}

		// checked is not offered: a redial that reads the rules through is refused it
		readThrough, err := readProviderHardExclusions(ctx, []server.Id{held, unmeasured})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, readThrough, map[server.Id]bool{unmeasured: true})

		// its first check passes
		egressTestHealth(ctx, unmeasured, server.NowUtc(), 1, 0)
		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, thin, nil, []server.Id{held, unmeasured}, nil)
	})
}

// What the tests of the reliability rule say with the reserve off
// (TestFindProviders2NamedQualityKeepsCommonExclusions,
// TestFp2ReliabilityWriterPreservesObservedZero), said with it on, in a country with one
// passing provider. A redial that names a provider under the rule's floor is answered in
// Quality while the provider is on offer from the reserve. One measured over the last
// hour and the last half day without a valid minute is not on offer, not in reach of a
// redial and not checked, and with the reserve off neither is the other.
func TestCountryReserveAnswersANamedRedialUnderTheFloor(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		enableSubscriberQualityPolicy(t)
		ctx := t.Context()
		city := egressTestCity(ctx, "Redial City", "Redial Region", "Redial Country", "qs")
		resetCountryCodeLocationIds()

		connected := func(hour float64, halfDay float64) *egressTestProvider {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			egressTestHealth(ctx, provider.clientId, server.NowUtc(), 10, 0)
			egressTestReliability(ctx, provider.clientId, providerReliabilityWitnessLookbackIndex, hour, hour)
			egressTestReliability(ctx, provider.clientId, len(ClientLookbacks)-1, halfDay, halfDay)
			return provider
		}
		passing := connected(1, 1)
		unsteady := connected(0.1, 0.01)
		absent := connected(0, 0)
		checks := func(provider *egressTestProvider) bool {
			return testingReadHistoryAdmissionCycle(t, ctx, provider.clientId).eligible
		}

		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, city, []server.Id{passing.clientId}, []server.Id{unsteady.clientId}, []server.Id{absent.clientId})
		assertNamedRedialAnswered(ctx, t, unsteady, "a provider on offer from its country's reserve", nil, nil)
		assertNamedRedialRefused(ctx, t, absent, "a provider without a valid minute in half a day", nil, nil)
		connect.AssertEqual(t, checks(unsteady), true)
		connect.AssertEqual(t, checks(absent), false)

		egressTestCountryReserveOff(t)
		egressTestPasses(ctx, t)
		countryReserveTestServes(ctx, t, city, []server.Id{passing.clientId}, nil, []server.Id{unsteady.clientId, absent.clientId})
		assertNamedRedialRefused(ctx, t, unsteady, "a provider under the reliability floor", nil, nil)
		// the export admits to the checks, and the next location pass ends them
		egressTestPasses(ctx, t)
		connect.AssertEqual(t, checks(unsteady), false)
	})
}
