// The country reserve (provider_country_reserve.go), pure: what it waives and what it
// does not, whom it chooses and when it ends, where its providers stand in an answer, its
// setting, and what it publishes. Every value below is synthetic.
package model

import (
	"context"
	"maps"
	mathrand "math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The reserve waives the reliability rule and nothing else: every other fact that keeps
// a provider out of Online keeps it out, as a hard exclusion, whether it is in reserve
// or not. What it admits is online and counted, never native, whatever its URL verdict,
// and still held for its reliability.
func TestCountryReserveWaivesTheReliabilityRuleAlone(t *testing.T) {
	passes, fails := true, false
	native := func() *providerEgressFacts {
		return &providerEgressFacts{reliabilityFailed: true, egressQuality: &passes, qualityRunsMet: true, speedRunsMet: true}
	}
	for _, c := range []struct {
		name   string
		change func(facts *providerEgressFacts)
		online bool
	}{
		{name: "passing checks", change: func(facts *providerEgressFacts) {}, online: true},
		{name: "a failing ratio", change: func(facts *providerEgressFacts) { facts.egressQuality = &fails }, online: true},
		{name: "non-quality", change: func(facts *providerEgressFacts) { facts.arinNonQuality = true }, online: true},
		{name: "network risk", change: func(facts *providerEgressFacts) { facts.arinRisk = true }},
		{name: "a tls finding", change: func(facts *providerEgressFacts) { facts.tlsAuthenticationFailed = true }},
		{name: "zero carry", change: func(facts *providerEgressFacts) { facts.zeroCarry = true }},
		{name: "no url success", change: func(facts *providerEgressFacts) { facts.noUrlSuccess = true }},
		{name: "low url success", change: func(facts *providerEgressFacts) { facts.lowUrlSuccess = true }},
	} {
		facts := native()
		c.change(facts)
		if decision := decideProviderEgress(facts); decision.online || decision.countryReserve || !decision.hardExcluded || decision.reason != ProviderExcludedReliability {
			t.Errorf("%s, not in reserve: %+v, want the reliability rule's exclusion", c.name, decision)
		}
		facts.countryReserve = true
		decision := decideProviderEgress(facts)
		if decision.reason != ProviderExcludedReliability || decision.quality || decision.speed {
			t.Errorf("%s: %+v, want the reliability rule's reason and no native mode", c.name, decision)
		}
		if decision.online != c.online || decision.counted != c.online || decision.countryReserve != c.online || decision.hardExcluded == c.online {
			t.Errorf("%s: %+v, want online %t", c.name, decision, c.online)
		}
	}

	// a provider that passes is no reserve, whatever the last export published
	facts := native()
	facts.reliabilityFailed = false
	facts.countryReserve = true
	if decision := decideProviderEgress(facts); decision.countryReserve || !decision.quality || !decision.speed || decision.reason != "" {
		t.Errorf("a passing provider published in reserve: %+v, want its native modes", decision)
	}
}

// The filter's hard exclusion follows: with the reserve, only the other rules exclude.
func TestCountryReserveFilterKeepsEveryOtherExclusion(t *testing.T) {
	held, unchecked, risky, tls, zeroCarry := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
	everyone := map[server.Id]bool{held: true, unchecked: true, risky: true, tls: true, zeroCarry: true}
	filter := providerCountFilter{
		reliabilityFailed:       map[server.Id]bool{held: true, risky: true, tls: true, zeroCarry: true},
		reliabilityUnchecked:    map[server.Id]bool{unchecked: true},
		arinRisk:                map[server.Id]bool{risky: true},
		tlsAuthenticationFailed: map[server.Id]bool{tls: true},
		zeroCarry:               map[server.Id]bool{zeroCarry: true},
	}
	for clientId := range everyone {
		if !filter.hasHardEgressFailure(clientId) {
			t.Fatalf("%s is not excluded without the reserve", clientId)
		}
	}
	filter.countryReserve = everyone
	for clientId := range everyone {
		admitted := clientId == held || clientId == unchecked
		if filter.hasHardEgressFailure(clientId) == admitted {
			t.Errorf("held %s unchecked %s: %s excluded %t with the reserve", held, unchecked, clientId, !admitted)
		}
	}
	// the URL-success guard's population stays as it was
	if !filter.hasCommonGateFailure(held) {
		t.Errorf("the reserve took a provider out of the guard's exceptions")
	}
}

// One provider of a selection test. hour and halfDay are its reliability weights, zero
// for a lookback without a score and countryReserveTestNever for a measured zero.
type countryReserveTestProvider struct {
	country       string
	hour          float64
	halfDay       float64
	urlOk         int
	urlTotal      int
	networkOnly   bool
	locationGroup bool
	arinRisk      bool
}

// A lookback measured without a single valid minute.
const countryReserveTestNever = -1

// The export's rows and evidence for the providers: a row per lookback score, or the
// default row of a provider without one.
type countryReserveTestExport struct {
	rows     []clientScoreSourceRow
	filter   providerCountFilter
	settings *EgressIndexSettings
}

func newCountryReserveTestExport(providers map[server.Id]countryReserveTestProvider) *countryReserveTestExport {
	now := time.Unix(1_800_000_000, 0).UTC()
	export := &countryReserveTestExport{
		filter: providerCountFilter{
			now:                  now,
			healthWindowEnd:      now,
			reliabilityFailed:    map[server.Id]bool{},
			reliabilityUnchecked: map[server.Id]bool{},
			arinRisk:             map[server.Id]bool{},
			healthCounts:         map[server.Id]ProviderEgressHealthCounts{},
		},
		settings: DefaultEgressIndexSettings(),
	}
	minimums := map[int]float64{1: 0.95, 2: 0.7}
	for clientId, provider := range providers {
		country := provider.country
		row := func(lookbackIndex int, weight float64) {
			export.rows = append(export.rows, clientScoreSourceRow{
				score: &ClientScore{
					ClientId:                     clientId,
					LookbackIndex:                lookbackIndex,
					NetworkOnly:                  provider.networkOnly,
					IpFamilies:                   clientScoreIpFamilies(true, false),
					IndependentReliabilityWeight: weight,
					ReliabilityWeight:            weight,
				},
				egress:        &clientScoreEgress{publishedCountryCode: &country},
				locationGroup: provider.locationGroup,
			})
		}
		if provider.hour == 0 && provider.halfDay == 0 {
			row(0, 1)
		}
		for lookbackIndex, weight := range map[int]float64{1: provider.hour, 2: provider.halfDay} {
			if weight == 0 {
				continue
			}
			weight = max(0, weight)
			row(lookbackIndex, weight)
			if weight < minimums[lookbackIndex] {
				export.filter.reliabilityFailed[clientId] = true
			}
		}
		if provider.hour == 0 {
			export.filter.reliabilityUnchecked[clientId] = true
		}
		if provider.arinRisk {
			export.filter.arinRisk[clientId] = true
		}
		if 0 < provider.urlTotal {
			export.filter.healthCounts[clientId] = ProviderEgressHealthCounts{MeasuredAt: now, OKCount: provider.urlOk, Total: provider.urlTotal}
		}
	}
	return export
}

func (self *countryReserveTestExport) reserve() *clientScoreCountryReserve {
	return newClientScoreCountryReserve(self.rows, self.filter, self.settings)
}

// A set of the ids.
func countryReserveTestSet(clientIds ...server.Id) map[server.Id]bool {
	set := map[server.Id]bool{}
	for _, clientId := range clientIds {
		set[clientId] = true
	}
	return set
}

// A country with one passing provider gets two of those the reliability rule alone
// holds: the steadiest over the last hour, one without a judged hour last. Nobody is
// chosen for a country that has three, and neither a network-only provider nor a group's
// row counts or is chosen.
func TestCountryReserveChoosesTheSteadiestUpToTheNumber(t *testing.T) {
	passing := countryReserveTestProvider{country: "qm", hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10}
	steadiest, second, third, unjudged := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	providers := map[server.Id]countryReserveTestProvider{
		server.NewId(): passing,
		steadiest:      {country: "qm", hour: 1, halfDay: 0.4, urlOk: 10, urlTotal: 10},
		second:         {country: "qm", hour: 0.9, halfDay: 0.9, urlOk: 10, urlTotal: 10},
		third:          {country: "qm", hour: 0.3, halfDay: 0.9, urlOk: 10, urlTotal: 10},
		unjudged:       {country: "qm", urlOk: 10, urlTotal: 10},
		// neither supply nor candidates
		server.NewId(): {country: "qm", hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10, networkOnly: true},
		server.NewId(): {country: "qm", hour: 0.94, halfDay: 1, urlOk: 10, urlTotal: 10, networkOnly: true},
		server.NewId(): {country: "qm", hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10, locationGroup: true},
		// a country with enough
		server.NewId(): {country: "qn", hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10},
		server.NewId(): {country: "qn", hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10},
		server.NewId(): {country: "qn", hour: 1, halfDay: 1},
		server.NewId(): {country: "qn", hour: 0.9, halfDay: 0.9, urlOk: 10, urlTotal: 10},
	}
	reserve := newCountryReserveTestExport(providers).reserve()
	connect.AssertEqual(t, reserve.servingClientIds, countryReserveTestSet(steadiest, second))
	connect.AssertEqual(t, reserve.checkedClientIds, countryReserveTestSet(third, unjudged))
	connect.AssertEqual(t, reserve.countryCounts, map[string]int{"qm": 2})
	connect.AssertEqual(t, reserve.logSummary(), "3 providers per country; 1 countries on reserve with 2 providers, 2 more checked")

	// the order the rows come in changes nothing
	for range 20 {
		again := newCountryReserveTestExport(providers).reserve()
		connect.AssertEqual(t, again.servingClientIds, reserve.servingClientIds)
	}
}

// The reserve asks for a passed website check. A provider without one is checked, never
// offered, and one whose checks all fail or that carries a network risk is not offered
// either, although the country has nobody.
func TestCountryReserveOffersOnlyProvidersWithAPassedCheck(t *testing.T) {
	checked, unmeasured, failing, risky := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	reserve := newCountryReserveTestExport(map[server.Id]countryReserveTestProvider{
		checked:    {country: "qm", hour: 0.2, halfDay: 0.2, urlOk: 1, urlTotal: 1},
		unmeasured: {country: "qm", hour: 0.9, halfDay: 0.9},
		failing:    {country: "qm", hour: 0.9, halfDay: 0.9, urlOk: 0, urlTotal: 3},
		risky:      {country: "qm", hour: 0.9, halfDay: 0.9, urlOk: 10, urlTotal: 10, arinRisk: true},
	}).reserve()
	connect.AssertEqual(t, reserve.servingClientIds, countryReserveTestSet(checked))
	if !reserve.checkedClientIds[unmeasured] || reserve.checkedClientIds[risky] {
		t.Fatalf("checked %v: want the unmeasured %s and never the risky %s", reserve.checkedClientIds, unmeasured, risky)
	}
}

// The steadiest of a country may be unsteady, but not absent. A provider whose last hour
// and last half day were both measured without a valid minute is neither offered nor
// checked, although the country has nobody. One with a valid minute in either is offered,
// and so is one with a lookback that has no score.
func TestCountryReserveLeavesOutAProviderWithoutAValidMinute(t *testing.T) {
	never := float64(countryReserveTestNever)
	absent, thisMorning, returned, hourAlone, halfDayAlone := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
	provider := func(hour float64, halfDay float64) countryReserveTestProvider {
		return countryReserveTestProvider{country: "qm", hour: hour, halfDay: halfDay, urlOk: 10, urlTotal: 10}
	}
	for _, c := range []struct {
		providers map[server.Id]countryReserveTestProvider
		serving   map[server.Id]bool
	}{
		{providers: map[server.Id]countryReserveTestProvider{absent: provider(never, never)}, serving: countryReserveTestSet()},
		{
			providers: map[server.Id]countryReserveTestProvider{
				absent:      provider(never, never),
				thisMorning: provider(never, 0.5),
				returned:    provider(0.02, 0.002),
			},
			serving: countryReserveTestSet(thisMorning, returned),
		},
		{
			providers: map[server.Id]countryReserveTestProvider{hourAlone: provider(never, 0), halfDayAlone: provider(0, never)},
			serving:   countryReserveTestSet(hourAlone, halfDayAlone),
		},
	} {
		reserve := newCountryReserveTestExport(c.providers).reserve()
		connect.AssertEqual(t, reserve.servingClientIds, c.serving)
		connect.AssertEqual(t, len(reserve.checkedClientIds), 0)
	}
}

// The table holds at most twice the number per country, those on offer first.
func TestCountryReserveBoundsTheChecks(t *testing.T) {
	providers := map[server.Id]countryReserveTestProvider{}
	for range 40 {
		providers[server.NewId()] = countryReserveTestProvider{country: "qm", hour: 0.5, halfDay: 0.5, urlOk: 10, urlTotal: 10}
	}
	reserve := newCountryReserveTestExport(providers).reserve()
	connect.AssertEqual(t, len(reserve.servingClientIds), 3)
	connect.AssertEqual(t, len(reserve.checkedClientIds), 3)
}

// It ends by itself: with the third passing provider nobody is in reserve, on offer or
// checked, whatever the last export published.
func TestCountryReserveEndsWithTheThirdPassingProvider(t *testing.T) {
	held := server.NewId()
	providers := map[server.Id]countryReserveTestProvider{
		held: {country: "qm", hour: 0.9, halfDay: 0.9, urlOk: 10, urlTotal: 10},
	}
	for passingCount := range 5 {
		export := newCountryReserveTestExport(providers)
		export.filter.countryReserve = countryReserveTestSet(held)
		reserve := export.reserve()
		if on := passingCount < 3; reserve.servingClientIds[held] != on || len(reserve.checkedClientIds) != 0 {
			t.Fatalf("%d passing: on offer from the reserve %t, checked %d", passingCount, reserve.servingClientIds[held], len(reserve.checkedClientIds))
		}
		providers[server.NewId()] = countryReserveTestProvider{country: "qm", hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10}
	}
}

// Zero is the kill switch.
func TestCountryReserveOfZeroChoosesNobody(t *testing.T) {
	export := newCountryReserveTestExport(map[server.Id]countryReserveTestProvider{
		server.NewId(): {country: "qm", hour: 0.9, halfDay: 0.9, urlOk: 10, urlTotal: 10},
	})
	export.settings.CountryReserveProviders = 0
	reserve := export.reserve()
	connect.AssertEqual(t, len(reserve.servingClientIds)+len(reserve.checkedClientIds)+len(reserve.countryCounts), 0)
	connect.AssertEqual(t, reserve.logSummary(), "off (egress_index.country_reserve_providers is not positive)")
}

// A provider in reserve keeps the rows of its locations and leaves those of its groups;
// every other row stays.
func TestCountryReserveStaysOutOfLocationGroups(t *testing.T) {
	held, passing := server.NewId(), server.NewId()
	rows := []clientScoreSourceRow{}
	for _, clientId := range []server.Id{held, passing} {
		for _, locationGroup := range []bool{false, true} {
			rows = append(rows, clientScoreSourceRow{score: &ClientScore{ClientId: clientId}, locationGroup: locationGroup})
		}
	}
	reserve := &clientScoreCountryReserve{servingClientIds: countryReserveTestSet(held)}
	kept := map[server.Id]int{}
	for _, row := range reserve.targetRows(rows) {
		kept[row.score.ClientId] += 1
		if row.locationGroup && row.score.ClientId == held {
			t.Fatalf("a provider in reserve kept a location group's row")
		}
	}
	connect.AssertEqual(t, kept, map[server.Id]int{held: 1, passing: 2})
}

// The export ranks it online without a native mode and without a weight, also where a
// lookback fails its minimum, and in a tier of its own there. Every draw of an answer
// takes it after a passing provider with less evidence and a worse tier: the online
// union's, an online request's equal chances, and a force_minimum pool's equal weights,
// modern first or not, though the passing provider is not modern.
func TestCountryReserveComesAfterEveryPassingProvider(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	held := server.NewId()
	clientScore := &ClientScore{
		ClientId: held,
		LookbackClientScores: map[int]*ClientScore{
			1: {ReliabilityWeight: 0.9, IndependentReliabilityWeight: 0.9, Scores: map[string]int{RankModeQuality: 0, RankModeSpeed: 0}, Tiers: map[string]int{RankModeQuality: 0, RankModeSpeed: 0}},
		},
	}
	rankClientScore(
		clientScore,
		providerEgressDecision{reason: ProviderExcludedReliability, online: true, counted: true, countryReserve: true},
		providerCountFilter{now: now, healthWindowEnd: now},
		DefaultEgressIndexSettings(),
		map[int]float64{1: 0.95, 2: 0.7},
	)
	if !clientScore.Online || !clientScore.countryReserve || clientScore.ReliabilityWeight != 0 || len(clientScore.PassesMinimums) != 0 || len(clientScore.ScaledWeights) != 0 {
		t.Fatalf("ranked %+v, want online alone and without a weight", clientScore)
	}
	// its own tiers stay as measured, in its record and in the lookback's
	connect.AssertEqual(t, clientScore.Tiers, map[string]int{RankModeQuality: 0, RankModeSpeed: 0, RankModeOnline: ClientScoreCutoffTier})
	connect.AssertEqual(t, clientScore.LookbackClientScores[1].Tiers, map[string]int{RankModeQuality: 0, RankModeSpeed: 0})
	for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed, RankModeOnline} {
		connect.AssertEqual(t, clientScore.answerTier(rankMode), ClientScoreCutoffTier)
	}
	clientScore.Modern = true

	facets, err := ipFamilyFacetsForFilter("")
	if err != nil {
		t.Fatal(err)
	}
	passing := server.NewId()
	candidates := map[server.Id]*ClientScore{
		held: clientScore,
		passing: {
			ClientId: passing, Online: true, ReliabilityWeight: 0.01, UrlProbeSuccessWeight: 0.1,
			Scores: map[string]int{RankModeSpeed: MaxClientScore}, Tiers: map[string]int{RankModeSpeed: ClientScoreCutoffTier},
		},
	}
	connect.AssertEqual(t, candidates[passing].inCountryReserve(), false)
	equally := func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
		clientIds := slices.Collect(maps.Keys(candidateClientScores))
		mathrand.Shuffle(len(clientIds), func(i int, j int) {
			clientIds[i], clientIds[j] = clientIds[j], clientIds[i]
		})
		return clientIds[:min(n, len(clientIds))]
	}
	evidence := func(clientScore *ClientScore) clientScoreEvidenceRank { return clientScoreEvidence(clientScore, now) }
	for name, draw := range map[string]func(map[server.Id]*ClientScore, int) []server.Id{
		"equal chances": equally,
		"online": func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
			return selectOnlineClientScores(candidateClientScores, facets, n, nil, mathrand.Float64)
		},
		"online by evidence": func(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
			return selectOnlineClientScores(candidateClientScores, facets, n, evidence, mathrand.Float64)
		},
	} {
		for _, modernFirst := range []bool{false, true} {
			for range 50 {
				connect.AssertEqual(t, selectClientScoresModernFirst(candidates, 1, modernFirst, draw), []server.Id{passing})
				if both := selectClientScoresModernFirst(candidates, 2, modernFirst, draw); len(both) != 2 || both[1] != held {
					t.Fatalf("%s, modern first %t: answered %v, want the reserve %s last", name, modernFirst, both, held)
				}
				// nobody else: the reserve is the answer
				alone := map[server.Id]*ClientScore{held: clientScore}
				connect.AssertEqual(t, selectClientScoresModernFirst(alone, 2, modernFirst, draw), []server.Id{held})
			}
		}
	}
}

// country_reserve_providers in the egress_index block: absent is the default of three, a
// count replaces it, zero turns the reserve off, and a negative count is out of range and
// keeps the default.
func TestEgressIndexSettingsReadTheCountryReserve(t *testing.T) {
	connect.AssertEqual(t, DefaultEgressIndexSettings().CountryReserveProviders, 3)
	for _, c := range []struct {
		config string
		want   int
	}{
		{config: "online_url_success_ratio: 0.8\n", want: 3},
		{config: "egress_index: {country_reserve_providers: 5}\n", want: 5},
		{config: "egress_index: {country_reserve_providers: 0}\n", want: 0},
		{config: "egress_index: {country_reserve_providers: -1}\n", want: 3},
	} {
		settings := func() *EgressIndexSettings {
			pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte(c.config))
			defer pop()
			return egressIndexSettings()
		}()
		if settings.CountryReserveProviders != c.want {
			t.Errorf("%q: country reserve %d, want %d", c.config, settings.CountryReserveProviders, c.want)
		}
	}
}

// Neither capture the flag's presence nor the native census counts a provider that is
// online from the reserve alone.
func TestCountryReserveIsNeitherPresentNorInTheCensus(t *testing.T) {
	passing, held := server.NewId(), server.NewId()
	targets := map[server.Id]map[server.Id]*ClientScore{server.NewId(): {
		passing: {ClientId: passing, Online: true},
		held:    {ClientId: held, Online: true, countryReserve: true},
	}}
	present := newCtfPresenceProviders(onlineSuccessTestNow, targets, map[server.Id]*clientScoreEgress{}).Providers
	if len(present) != 1 || present[0].ClientId != passing {
		t.Fatalf("present %v, want %s alone", present, passing)
	}
	census := newClientScoreNativeCensus(onlineSuccessTestNow, onlineSuccessTestNow, onlineSuccessTestNow, nil, targets)
	connect.AssertEqual(t, census.Buckets["online"].Providers, 1)
}

// The supply publishes how many countries are on reserve, zero included, and how many
// providers each has there, with the measurement they came from.
func TestClientScoreSupplyPublishesTheCountryReserve(t *testing.T) {
	clock := newSupplyTestClock(time.Unix(1_800_000_000, 0))
	for _, c := range []struct {
		reserve   map[string]int
		countries float64
		providers map[string]float64
	}{
		{countries: 0, providers: map[string]float64{}},
		{
			reserve:   map[string]int{"qm": 2, "qn": 1, "not-a-country": 1},
			countries: 2,
			providers: map[string]float64{"qm": 2, "qn": 1},
		},
	} {
		collector := supplyTestProcess(clock, "taskworker-a", &supplyTestLease{now: clock.now})
		supply := supplyTestMeasurement(clock.now(), 3, "qm")
		supply.countryReserve = c.reserve
		collector.publish(context.Background(), supply)
		registry := prometheus.NewPedanticRegistry()
		registry.MustRegister(collector)
		gathered, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		countries := -1.0
		providers := map[string]float64{}
		for _, family := range gathered {
			for _, metric := range family.Metric {
				switch family.GetName() {
				case "urnetwork_client_score_country_reserve_countries":
					countries = metric.GetGauge().GetValue()
				case "urnetwork_client_score_country_reserve_providers":
					providers[metric.Label[0].GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
		connect.AssertEqual(t, countries, c.countries)
		connect.AssertEqual(t, providers, c.providers)
	}
}

// Turns the country reserve off in provider.yml until the test ends, for a test of the
// reliability rule: its countries are too small to hold three providers without the
// reserve offering the very providers the test holds.
func egressTestCountryReserveOff(t testing.TB) {
	t.Helper()
	egressTestIndexSetting(t, "country_reserve_providers", 0)
}
