// The country verdicts that name no country (provider_country_verdict.go), pure: what a
// drop does to a provider, which are in force, what a country keeps, and what is
// published. Every value below is synthetic.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A verdict that drops a provider takes it out of every bucket and the counts under its
// own reason, after the hard exclusions and before the URL-success rule, in reserve too.
// It is no hard exclusion, and lifts none.
func TestCountryVerdictDropsWithoutAHardExclusion(t *testing.T) {
	passes := true
	native := providerEgressFacts{egressQuality: &passes, qualityRunsMet: true, speedRunsMet: true}
	if decision := decideProviderEgress(&native); !decision.quality || !decision.speed || !decision.online {
		t.Fatalf("a passing provider decided %+v", decision)
	}
	for _, c := range []struct {
		name   string
		change func(facts *providerEgressFacts)
		reason string
		hard   bool
	}{
		{name: "a passing provider", change: func(facts *providerEgressFacts) {}, reason: ProviderExcludedCountry},
		{name: "without a url success", change: func(facts *providerEgressFacts) { facts.noUrlSuccess = true }, reason: ProviderExcludedCountry},
		{name: "with a network risk", change: func(facts *providerEgressFacts) { facts.arinRisk = true }, reason: ProviderExcludedArinRisk, hard: true},
		{name: "with a zero-carry verdict", change: func(facts *providerEgressFacts) { facts.zeroCarry = true }, reason: ProviderExcludedZeroCarry, hard: true},
		{name: "in its country's reserve", change: func(facts *providerEgressFacts) {
			facts.reliabilityFailed = true
			facts.countryReserve = true
		}, reason: ProviderExcludedReliability, hard: true},
	} {
		facts := native
		facts.countryRuledOut = true
		c.change(&facts)
		if decision := decideProviderEgress(&facts); decision.hardExcluded != c.hard || decision.online || decision.counted || decision.quality || decision.speed || decision.reason != c.reason {
			t.Errorf("%s, dropped: %+v, want out for %s, hard excluded %t", c.name, decision, c.reason, c.hard)
		}
	}

	dropped, reserved := server.NewId(), server.NewId()
	filter := providerCountFilter{
		countryDrops:   map[server.Id]bool{dropped: true, reserved: true},
		countryReserve: map[server.Id]bool{reserved: true},
	}
	for clientId, excluded := range map[server.Id]bool{dropped: true, reserved: true, server.NewId(): false} {
		if filter.hasHardEgressFailure(clientId) {
			t.Errorf("dropped %s, reserved %s: %s is hard excluded", dropped, reserved, clientId)
		}
		if ruledOut := filter.egressFacts(clientId, nil, nil, nil, DefaultEgressIndexSettings()).countryRuledOut; ruledOut != excluded {
			t.Errorf("%s: the facts say ruled out %t, want %t", clientId, ruledOut, excluded)
		}
	}
	// the URL-success guard's population stays as it was
	if filter.hasCommonGateFailure(dropped) {
		t.Errorf("a country verdict took a provider out of the guard's population")
	}
}

// An export of providers with verdicts, each country with a location row.
type countryVerdictTestExport struct {
	*countryReserveTestExport
	verdicts           map[server.Id]*ProviderCountryVerdict
	countryLocationIds map[string]server.Id
}

func newCountryVerdictTestExport(providers map[server.Id]countryReserveTestProvider) *countryVerdictTestExport {
	self := &countryVerdictTestExport{
		countryReserveTestExport: newCountryReserveTestExport(providers),
		verdicts:                 map[server.Id]*ProviderCountryVerdict{},
		countryLocationIds:       map[string]server.Id{"qm": server.NewId(), "qn": server.NewId()},
	}
	for i, row := range self.rows {
		cityId, regionId, countryId := server.NewId(), server.NewId(), self.countryLocationIds[normalizeCountryCode(row.egress.publishedCountryCode)]
		self.rows[i].cityId, self.rows[i].regionId, self.rows[i].countryId = &cityId, &regionId, &countryId
	}
	return self
}

func (self *countryVerdictTestExport) verdict(clientId server.Id, listed string, act int) {
	actTime := self.filter.now.Add(time.Duration(act) * time.Hour)
	self.verdicts[clientId] = &ProviderCountryVerdict{ClientId: clientId, ListedCountryCode: listed, ActTime: actTime, LastTime: actTime}
}

func (self *countryVerdictTestExport) decide() (*clientScoreCountryDrops, *clientScoreCountryReserve) {
	return newClientScoreCountryDrops(self.rows, self.verdicts, self.filter, self.settings)
}

// A provider that passes every rule, in the country.
func countryVerdictTestPassing(country string) countryReserveTestProvider {
	return countryReserveTestProvider{country: country, hour: 1, halfDay: 1, urlOk: 10, urlTotal: 10}
}

// A dropped provider keeps its rows and joins no target, a location group neither, and is
// decided for the requests that name it. The rows the export read are not changed.
func TestCountryVerdictKeepsADroppedProvidersRowsForItsName(t *testing.T) {
	dropped := server.NewId()
	providers := map[server.Id]countryReserveTestProvider{dropped: countryVerdictTestPassing("qm")}
	for range 3 {
		providers[server.NewId()] = countryVerdictTestPassing("qm")
	}
	export := newCountryVerdictTestExport(providers)
	export.verdict(dropped, "qm", 0)
	before := slices.Clone(export.rows)
	drops, _ := export.decide()
	connect.AssertEqual(t, drops.clientIds, map[server.Id]bool{dropped: true})
	connect.AssertEqual(t, drops.stateCounts(), map[string]int{"dropped": 1, "held_by_floor": 0, "listed_elsewhere": 0})

	groupId := server.NewId()
	targetRows := drops.targetRows(export.rows)
	connect.AssertEqual(t, len(targetRows), len(before))
	for _, row := range targetRows {
		connect.AssertEqual(t, row.namedOnly, row.score.ClientId == dropped)
	}
	droppedGroup := targetRows[slices.IndexFunc(targetRows, func(row clientScoreSourceRow) bool { return row.score.ClientId == dropped })]
	droppedGroup.locationGroup, droppedGroup.locationGroupIds = true, []server.Id{groupId}
	targetMaps := newClientScoreTargetMaps(append(targetRows, droppedGroup), nil, export.filter.hasHardEgressFailure)
	for _, target := range targetMaps.targets() {
		if target.clientScores[dropped] != nil {
			t.Fatalf("a target has the dropped provider, group %t", target.locationGroup)
		}
	}
	connect.AssertEqual(t, len(targetMaps.locationClientScores[export.countryLocationIds["qm"]]), 3)
	if clientScores, ok := targetMaps.locationGroupClientScores[groupId]; !ok || len(clientScores) != 0 {
		t.Fatalf("the group of the dropped provider alone is not an empty target")
	}
	connect.AssertEqual(t, targetMaps.clientIdEgresses[dropped] != nil, true)
	connect.AssertEqual(t, targetMaps.clientIdIpFamilies[dropped], clientScoreIpFamilies(true, false))
	connect.AssertEqual(t, len(targetMaps.hardExcludedClientIds), 0)
	connect.AssertEqual(t, export.rows, before)
}

// A verdict is about the country its pings ruled out: it is not in force once the
// provider is listed in another one, nor for a provider that offers itself to its own
// network alone. Turned off, none is.
func TestCountryVerdictIsInForceOnlyWhereItWasFound(t *testing.T) {
	here, elsewhere, networkOnly := server.NewId(), server.NewId(), server.NewId()
	own := countryVerdictTestPassing("qm")
	own.networkOnly = true
	providers := map[server.Id]countryReserveTestProvider{
		here: countryVerdictTestPassing("qm"), elsewhere: countryVerdictTestPassing("qn"), networkOnly: own,
	}
	for range 3 {
		providers[server.NewId()] = countryVerdictTestPassing("qm")
		providers[server.NewId()] = countryVerdictTestPassing("qn")
	}
	export := newCountryVerdictTestExport(providers)
	export.verdict(here, "qm", 0)
	export.verdict(elsewhere, "qm", 0)
	export.verdict(networkOnly, "qm", 0)
	// a provider the export doesn't have keeps what the last one decided
	export.verdict(server.NewId(), "qm", 0)
	drops, _ := export.decide()
	connect.AssertEqual(t, drops.clientIds, map[server.Id]bool{here: true})
	connect.AssertEqual(t, drops.stateCounts(), map[string]int{"dropped": 1, "held_by_floor": 0, "listed_elsewhere": 1})
	connect.AssertEqual(t, len(drops.decided), 3)

	export.settings.CountryVerdictsPerRound = 0
	drops, _ = export.decide()
	connect.AssertEqual(t, len(drops.clientIds), 0)
	connect.AssertEqual(t, len(drops.decided), 4)
	connect.AssertEqual(t, drops.targetRows(export.rows), export.rows)
}

// A country keeps three providers whatever their pings say, the ones with the newest
// verdicts. What the country offers without them counts, and one that no answer would
// offer keeps nobody's place.
func TestCountryVerdictLeavesACountryThree(t *testing.T) {
	for _, c := range []struct {
		name string
		// others that pass in the country, and providers with a verdict there
		passing, contradicted int
		inForce               int
	}{
		{name: "enough without them", passing: 3, contradicted: 4, inForce: 4},
		{name: "two others", passing: 2, contradicted: 4, inForce: 3},
		{name: "nobody else", passing: 0, contradicted: 5, inForce: 2},
		{name: "three at most", passing: 0, contradicted: 3, inForce: 0},
		{name: "fewer than three", passing: 1, contradicted: 1, inForce: 0},
	} {
		providers := map[server.Id]countryReserveTestProvider{}
		for range c.passing {
			providers[server.NewId()] = countryVerdictTestPassing("qm")
		}
		contradicted := []server.Id{}
		for range c.contradicted {
			contradicted = append(contradicted, server.NewId())
			providers[contradicted[len(contradicted)-1]] = countryVerdictTestPassing("qm")
		}
		// contradicted, and offered by no answer before
		idle := server.NewId()
		providers[idle] = countryReserveTestProvider{country: "qm", hour: 1, halfDay: 1, urlOk: 0, urlTotal: 10}
		export := newCountryVerdictTestExport(providers)
		export.filter.zeroCarry = map[server.Id]bool{idle: true}
		export.verdict(idle, "qm", 0)
		for i, clientId := range contradicted {
			export.verdict(clientId, "qm", i)
		}
		verdicts, reserve := export.decide()
		if len(verdicts.clientIds) != c.inForce+1 || verdicts.heldByFloor != c.contradicted-c.inForce {
			t.Errorf("%s: %d in force and %d kept, want %d and %d", c.name, len(verdicts.clientIds), verdicts.heldByFloor, c.inForce+1, c.contradicted-c.inForce)
		}
		for i, clientId := range contradicted {
			if _, ok := verdicts.clientIds[clientId]; ok != (i < c.inForce) {
				t.Errorf("%s: the verdict number %d is in force %t, want the oldest %d", c.name, i, ok, c.inForce)
			}
		}
		connect.AssertEqual(t, len(reserve.servingClientIds), 0)
	}
}

// The country reserve goes first. A country with one passing provider and one the
// reliability rule alone holds keeps one contradicted provider, not two, and the reserve
// still offers the held one. A provider the pings contradict is no reserve of the
// country.
func TestCountryVerdictLetsTheReserveGoFirst(t *testing.T) {
	held, contradictedHeld := server.NewId(), server.NewId()
	providers := map[server.Id]countryReserveTestProvider{
		server.NewId():   countryVerdictTestPassing("qm"),
		held:             {country: "qm", hour: 0.9, halfDay: 0.9, urlOk: 10, urlTotal: 10},
		contradictedHeld: {country: "qm", hour: 0.94, halfDay: 0.94, urlOk: 10, urlTotal: 10},
	}
	older, newer := server.NewId(), server.NewId()
	providers[older] = countryVerdictTestPassing("qm")
	providers[newer] = countryVerdictTestPassing("qm")
	export := newCountryVerdictTestExport(providers)
	export.verdict(older, "qm", 0)
	export.verdict(newer, "qm", 1)
	export.verdict(contradictedHeld, "qm", 0)
	verdicts, reserve := export.decide()
	connect.AssertEqual(t, verdicts.clientIds, map[server.Id]bool{older: true, contradictedHeld: true})
	connect.AssertEqual(t, reserve.servingClientIds, countryReserveTestSet(held))
	connect.AssertEqual(t, verdicts.heldByFloor, 1)

	// a country that offers its three only with a contradicted provider from its reserve
	// keeps that one too
	alone := newCountryVerdictTestExport(map[server.Id]countryReserveTestProvider{
		server.NewId():   countryVerdictTestPassing("qm"),
		server.NewId():   countryVerdictTestPassing("qm"),
		contradictedHeld: {country: "qm", hour: 0.94, halfDay: 0.94, urlOk: 10, urlTotal: 10},
	})
	alone.verdict(contradictedHeld, "qm", 0)
	verdicts, reserve = alone.decide()
	connect.AssertEqual(t, len(verdicts.clientIds), 0)
	connect.AssertEqual(t, verdicts.heldByFloor, 1)
	connect.AssertEqual(t, reserve.servingClientIds, countryReserveTestSet(contradictedHeld))

	// without verdicts the reserve is what it was
	export.verdicts = nil
	verdicts, reserve = export.decide()
	connect.AssertEqual(t, len(verdicts.clientIds), 0)
	connect.AssertEqual(t, reserve.servingClientIds, export.reserve().servingClientIds)
}

// The bound of a run is 25 with no config, and zero, the kill switch, is taken.
func TestEgressIndexSettingsReadTheCountryVerdicts(t *testing.T) {
	connect.AssertEqual(t, DefaultEgressIndexSettings().CountryVerdictsPerRound, 25)
	for _, c := range []struct {
		config string
		want   int
	}{
		{config: "egress_index:\n  country_verdicts_per_round: 7\n", want: 7},
		{config: "egress_index:\n  country_verdicts_per_round: 0\n", want: 0},
		{config: "egress_index:\n  country_verdicts_per_round: -1\n", want: 25},
		{config: "egress_index:\n  country_reserve_providers: 0\n", want: 25},
	} {
		pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte(c.config))
		if got := ProviderCountryVerdictsPerRound(); got != c.want {
			t.Errorf("%q: %d a run, want %d", c.config, got, c.want)
		}
		pop()
	}
}

// The supply publishes every state, zero included, with the measurement it came from.
func TestClientScoreSupplyPublishesTheCountryVerdicts(t *testing.T) {
	clock := newSupplyTestClock(time.Unix(1_800_000_000, 0))
	collector := supplyTestProcess(clock, "taskworker-a", &supplyTestLease{now: clock.now})
	supply := supplyTestMeasurement(clock.now(), 3, "qm")
	verdicts := &clientScoreCountryDrops{clientIds: map[server.Id]bool{server.NewId(): true, server.NewId(): true}, heldByFloor: 4}
	supply.countryVerdicts = verdicts.stateCounts()
	collector.publish(context.Background(), supply)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	gathered, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]float64{}
	for _, family := range gathered {
		if family.GetName() != "urnetwork_client_score_country_verdicts" {
			continue
		}
		for _, metric := range family.Metric {
			states[metric.Label[0].GetValue()] = metric.GetGauge().GetValue()
		}
	}
	connect.AssertEqual(t, states, map[string]float64{"dropped": 2, "held_by_floor": 4, "listed_elsewhere": 0})
}
