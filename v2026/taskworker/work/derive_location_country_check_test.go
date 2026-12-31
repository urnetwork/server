package work

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/geo"
	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
)

// The country check of where providers are listed
// (derive_location_country_check.go), on a world of a few real cities. A
// round trip there is fiber's time over the distance, plus the detour and the
// provider's own delay a test gives it.
var countryCheckTestCities = []*geo.Place{
	{City: "Tokyo", CountryCode: "jp", Latitude: 35.68, Longitude: 139.69},
	{City: "Osaka", CountryCode: "jp", Latitude: 34.69, Longitude: 135.50},
	{City: "Sapporo", CountryCode: "jp", Latitude: 43.06, Longitude: 141.35},
	{City: "Seoul", CountryCode: "kr", Latitude: 37.57, Longitude: 126.98},
	{City: "Frankfurt", CountryCode: "de", Latitude: 50.11, Longitude: 8.68},
	{City: "Berlin", CountryCode: "de", Latitude: 52.52, Longitude: 13.40},
	{City: "Munich", CountryCode: "de", Latitude: 48.14, Longitude: 11.58},
	{City: "Paris", CountryCode: "fr", Latitude: 48.86, Longitude: 2.35},
	{City: "Amsterdam", CountryCode: "nl", Latitude: 52.37, Longitude: 4.90},
	{City: "Luxembourg", CountryCode: "lu", Latitude: 49.61, Longitude: 6.13},
	{City: "Cairo", CountryCode: "eg", Latitude: 30.04, Longitude: 31.24},
	{City: "Nairobi", CountryCode: "ke", Latitude: -1.29, Longitude: 36.82},
	{City: "Santiago", CountryCode: "cl", Latitude: -33.45, Longitude: -70.67},
}

func countryCheckTestPosition(city string) solve.LatLon {
	i := slices.IndexFunc(countryCheckTestCities, func(place *geo.Place) bool {
		return place.City == city
	})
	return solve.LatLon{Latitude: countryCheckTestCities[i].Latitude, Longitude: countryCheckTestCities[i].Longitude}
}

// The nodes, networks, true positions and terms of a country check test.
type countryCheckTestWorld struct {
	settings *DeriveCountryCheckSettings
	nodeKeys map[string]deriveNodeKey
	geneses  map[string]*deriveGenesis
	// where each node really is
	positions map[string]solve.LatLon
	terms     []solve.Term
}

func newCountryCheckTestWorld() *countryCheckTestWorld {
	return &countryCheckTestWorld{
		settings:  DefaultDeriveCountryCheckSettings(),
		nodeKeys:  map[string]deriveNodeKey{},
		geneses:   map[string]*deriveGenesis{},
		positions: map[string]solve.LatLon{},
	}
}

func (self *countryCheckTestWorld) node(nodeKind int, listedCity string, city string, radiusKm float64) string {
	id := server.NewId()
	networkId := server.NewId()
	nodeId := deriveNodeId(nodeKind, id)
	i := slices.IndexFunc(countryCheckTestCities, func(place *geo.Place) bool {
		return place.City == listedCity
	})
	self.nodeKeys[nodeId] = deriveNodeKey{nodeKind: nodeKind, id: id}
	self.geneses[nodeId] = &deriveGenesis{
		position:    countryCheckTestPosition(listedCity),
		radiusKm:    radiusKm,
		countryCode: countryCheckTestCities[i].CountryCode,
		networkId:   &networkId,
	}
	self.positions[nodeId] = countryCheckTestPosition(city)
	return nodeId
}

// An extender of its own network, listed at a city within 20 km, that stands
// in another when `city` differs.
func (self *countryCheckTestWorld) extender(listedCity string, city string) string {
	return self.node(model.DerivedLocationNodeKindExtender, listedCity, city, 20)
}

// A provider of its own network, listed in a city's country, that stands in
// another when `city` differs.
func (self *countryCheckTestWorld) provider(listedCity string, city string) string {
	return self.node(model.DerivedLocationNodeKindProvider, listedCity, city, 1000)
}

// A node's round trip to an extender: fiber's time between where both really
// are, 5 ms of detour, and the node's own delay.
func (self *countryCheckTestWorld) ping(nodeId string, extenderNodeId string, delayMs float64) {
	distanceKm := solve.DistanceKm(self.positions[nodeId], self.positions[extenderNodeId])
	self.terms = append(self.terms, solve.Term{
		Source:  nodeId,
		Target:  extenderNodeId,
		RttMs:   distanceKm/self.settings.FiberKmPerMs + 5 + delayMs,
		Samples: 4,
	})
}

// Two correctly listed extenders in each city, by default in Japan, Korea and
// Germany, and the pings between them, which prove their places.
func (self *countryCheckTestWorld) provenExtenders(cities ...string) []string {
	if len(cities) == 0 {
		cities = []string{"Tokyo", "Osaka", "Sapporo", "Seoul", "Frankfurt", "Berlin", "Munich"}
	}
	extenderNodeIds := []string{}
	for _, city := range slices.Concat(cities, cities) {
		extenderNodeIds = append(extenderNodeIds, self.extender(city, city))
	}
	self.mesh(extenderNodeIds)
	return extenderNodeIds
}

func (self *countryCheckTestWorld) mesh(extenderNodeIds []string) {
	for i, nodeId := range extenderNodeIds {
		for _, otherNodeId := range extenderNodeIds[i+1:] {
			self.ping(nodeId, otherNodeId, 0)
		}
	}
}

func (self *countryCheckTestWorld) check() *deriveCountryCheck {
	cells := deriveCountryCells(slices.Values(countryCheckTestCities), self.settings.CellDegrees)
	return checkCountries(self.terms, self.nodeKeys, self.geneses, cells, self.settings)
}

// A provider listed in Japan that really sends from Germany, behind a line
// that adds 150 ms to every round trip, as a tunnel does. Every one of its
// round trips is long enough for Japan, so the light-speed check sees
// nothing, but the German extenders answer 90 ms before the Japanese ones.
// They name Germany by their detours alone, so the country is unproven.
func TestCountryCheckSeesThroughACommonDelay(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	nodeId := world.provider("Tokyo", "Frankfurt")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(nodeId, extenderNodeId, 150)
	}

	countryDistanceKm := func(p solve.LatLon, countryCode string) (float64, bool) {
		distanceKm, ok := 0.0, false
		for _, place := range countryCheckTestCities {
			if place.CountryCode == countryCode {
				placeDistanceKm := solve.DistanceKm(p, solve.LatLon{Latitude: place.Latitude, Longitude: place.Longitude})
				if !ok || placeDistanceKm < distanceKm {
					distanceKm, ok = placeDistanceKm, true
				}
			}
		}
		return distanceKm, ok
	}
	lightBound := checkLightBound(world.terms, world.nodeKeys, world.geneses, countryDistanceKm, DefaultDeriveLocationsSettings())
	connect.AssertEqual(t, lightBound.tested, 1)
	connect.AssertEqual(t, len(lightBound.flags), 0)

	check := world.check()
	connect.AssertEqual(t, check.extenders, len(extenderNodeIds))
	connect.AssertEqual(t, check.provenExtenders, len(extenderNodeIds))
	connect.AssertEqual(t, check.tested, 1)
	connect.AssertEqual(t, check.measured, 1)
	connect.AssertEqual(t, check.agreed, 0)
	connect.AssertEqual(t, len(check.disagreements), 1)
	disagreement := check.disagreements[0]
	connect.AssertEqual(t, []string{disagreement.nodeId, disagreement.listedCountryCode, disagreement.measuredCountryCode}, []string{nodeId, "jp", "de"})
	connect.AssertEqual(t, disagreement.unproven(), true)
}

// A move needs the reachable distance of two networks' extenders. A provider that is
// listed in Japan and stands in Frankfurt is moved while its round trips rule out
// every place far from Germany. Behind a line that adds 40 ms they still rule out
// Japan, and Cairo is as possible as Frankfurt: it is dropped. Behind one that adds
// 150 ms they don't rule out Japan either: Germany is unproven, and no number of runs
// confirms it. A verdict that was unproven starts over once it is proven.
func TestCountryCheckMoveNeedsTheReachableDistance(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cairoKm := solve.DistanceKm(countryCheckTestPosition("Munich"), countryCheckTestPosition("Cairo"))
	for _, c := range []struct {
		delayMs  float64
		measured string
		unproven bool
	}{
		{delayMs: 0, measured: "de"},
		{delayMs: 10, measured: "de"},
		{delayMs: 40, measured: ""},
		{delayMs: 150, measured: "de", unproven: true},
	} {
		world := newCountryCheckTestWorld()
		extenderNodeIds := world.provenExtenders()
		nodeId := world.provider("Tokyo", "Frankfurt")
		for _, extenderNodeId := range extenderNodeIds {
			world.ping(nodeId, extenderNodeId, c.delayMs)
		}
		check := world.check()
		connect.AssertEqual(t, len(check.disagreements), 1)
		disagreement := check.disagreements[0]
		if disagreement.measuredCountryCode != c.measured || disagreement.unproven() != c.unproven {
			t.Fatalf("%.0f ms: measured %q, unproven %t, %.0f km from Germany; want %q, %t", c.delayMs, disagreement.measuredCountryCode, disagreement.unproven(), disagreement.reachKm, c.measured, c.unproven)
		}
		if c.measured == "" {
			connect.AssertEqual(t, disagreement.reachKm, cairoKm)
		} else if !c.unproven && world.settings.MaxMoveReachKm < disagreement.reachKm {
			t.Fatalf("%.0f ms: moved, and up to %.0f km from Germany", c.delayMs, disagreement.reachKm)
		}

		previousRunTime, record := time.Time{}, []*model.DeriveCountryVerdict(nil)
		run := func(i int) *model.DeriveCountryVerdict {
			runTime := start.Add(time.Duration(i) * 8 * time.Hour)
			var verdicts []*model.DeriveCountryVerdict
			verdicts, record, _ = continueCountryVerdicts(check, previousRunTime, record, runTime, world.settings)
			previousRunTime = runTime
			return verdicts[0]
		}
		for i := range 12 {
			if want := 0 < i && !c.unproven; run(i).Confirmed != want {
				t.Fatalf("%.0f ms: run %d confirmed %t, want %t", c.delayMs, i+1, !want, want)
			}
		}
		if c.unproven {
			disagreement.ruledOut = true
			for i, want := range []bool{false, true} {
				if run(12+i).Confirmed != want {
					t.Fatalf("%.0f ms: run %d of the proven one confirmed %t, want %t", c.delayMs, i+1, !want, want)
				}
			}
		}
	}
}

// The log names the totals of the verdicts that lasted, by what they come from, and
// how far from the named country the providers may be.
func TestCountryCheckSummarizesTheLastingVerdicts(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	check := &deriveCountryCheck{}
	verdicts := []*model.DeriveCountryVerdict{}
	add := func(runs int, disagreement deriveCountryDisagreement) {
		if disagreement.measuredCountryCode != "" {
			disagreement.namedCountryCode = disagreement.measuredCountryCode
		}
		clientId := server.NewId()
		disagreement.nodeId = deriveNodeId(model.DerivedLocationNodeKindProvider, clientId)
		check.disagreements = append(check.disagreements, &disagreement)
		verdicts = append(verdicts, &model.DeriveCountryVerdict{ClientId: clientId, Runs: runs})
	}
	add(2, deriveCountryDisagreement{measuredCountryCode: "de", ruledOut: true, reachKm: 900})
	add(2, deriveCountryDisagreement{measuredCountryCode: "de", ruledOut: true, reachKm: 0})
	add(3, deriveCountryDisagreement{measuredCountryCode: "de", ruledOut: true, reachKm: 1500, probed: true})
	add(1, deriveCountryDisagreement{measuredCountryCode: "de", ruledOut: true, reachKm: 900})
	add(2, deriveCountryDisagreement{ruledOut: true, namedCountryCode: "de", reachKm: 2600, probed: true})
	add(2, deriveCountryDisagreement{ruledOut: true, namedCountryCode: "de", reachKm: 9000})
	add(2, deriveCountryDisagreement{ruledOut: true})
	add(2, deriveCountryDisagreement{probed: true})
	add(2, deriveCountryDisagreement{measuredCountryCode: "de", reachKm: 9000})
	connect.AssertEqual(t, summarizeCountryVerdicts(check, verdicts, settings),
		"moved 3 (1 probed in the listed country), dropped 3 (1) with the listed country out of reach and 1 (1) by detours, unproven 1 (0); reach of a named country up to 1000 km 2, 1500 km 1, 2000 km 0, 3000 km 1, farther 1")
}

// Long round trips alone contradict no country: providers that stand where
// they are listed agree behind any delay of their own, up to seconds.
func TestCountryCheckLongRoundTripsAgree(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	delaysMs := []float64{0, 50, 200, 500, 3000}
	for _, delayMs := range delaysMs {
		for _, city := range []string{"Tokyo", "Seoul", "Munich"} {
			nodeId := world.provider(city, city)
			for _, extenderNodeId := range extenderNodeIds {
				world.ping(nodeId, extenderNodeId, delayMs)
			}
		}
	}
	check := world.check()
	connect.AssertEqual(t, check.measured, 3*len(delaysMs))
	connect.AssertEqual(t, check.agreed, 3*len(delaysMs))
	connect.AssertEqual(t, len(check.disagreements), 0)
}

// Extenders listed in Japan and Korea that stand in Chile would drop a
// provider that really is in Japan: they answer it long after Germany does.
// They answer Germany only 32 ms later than from Japan, which
// proves nothing at that distance, and no node near their listed places
// reaches them in time, so they judge no one, though they agree with each
// other, and the provider is not measured.
func TestCountryCheckMisplacedExtendersJudgeNoOne(t *testing.T) {
	world := newCountryCheckTestWorld()
	german := []string{}
	for _, city := range []string{"Frankfurt", "Berlin", "Munich", "Paris", "Amsterdam"} {
		german = append(german, world.extender(city, city))
	}
	misplaced := []string{}
	for _, listedCity := range []string{"Tokyo", "Osaka", "Sapporo", "Seoul"} {
		misplaced = append(misplaced, world.extender(listedCity, "Santiago"))
	}
	world.mesh(slices.Concat(german, misplaced))
	nodeId := world.provider("Tokyo", "Tokyo")
	for _, extenderNodeId := range slices.Concat(german, misplaced) {
		world.ping(nodeId, extenderNodeId, 0)
	}

	check := world.check()
	connect.AssertEqual(t, check.tested, 1)
	connect.AssertEqual(t, check.measured, 0)
	connect.AssertEqual(t, len(check.disagreements), 0)
	connect.AssertEqual(t, check.provenExtenders, len(german))

	// judged by them all the same
	anchors := []deriveCountryAnchor{}
	for _, term := range world.terms {
		if term.Source == nodeId {
			genesis := world.geneses[term.Target]
			anchors = append(anchors, deriveCountryAnchor{
				nodeId:      term.Target,
				networkId:   *genesis.networkId,
				countryCode: genesis.countryCode,
				position:    genesis.position,
				radiusKm:    genesis.radiusKm,
				rttMs:       term.RttMs,
			})
		}
	}
	cells := deriveCountryCells(slices.Values(countryCheckTestCities), world.settings.CellDegrees)
	countryCells := map[string][]deriveCountryCell{}
	for _, cell := range cells {
		countryCells[cell.countryCode] = append(countryCells[cell.countryCode], cell)
	}
	measured, _, disagreement := judgeCountry(independentAnchors(anchors, world.settings), "jp", countryCells, cells, world.settings)
	connect.AssertEqual(t, measured, true)
	if disagreement == nil {
		t.Fatal("the misplaced extenders judged and found nothing")
	}
}

// A large fleet of two networks, listed in Japan and standing in Germany,
// reaches the German extenders faster than fiber could from Japan. It
// outnumbers the nodes that prove them, but not their networks, so the
// extenders stay proven and the fleet is found.
func TestCountryCheckFleetDoesNotDisproveExtenders(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	fleetNetworkIds := []server.Id{server.NewId(), server.NewId()}
	const fleetSize = 40
	for i := range fleetSize {
		nodeId := world.provider("Tokyo", "Frankfurt")
		world.geneses[nodeId].networkId = &fleetNetworkIds[i%len(fleetNetworkIds)]
		for _, extenderNodeId := range extenderNodeIds {
			world.ping(nodeId, extenderNodeId, 0)
		}
	}
	check := world.check()
	connect.AssertEqual(t, check.provenExtenders, len(extenderNodeIds))
	connect.AssertEqual(t, check.measured, fleetSize)
	connect.AssertEqual(t, len(check.disagreements), fleetSize)
}

// Extenders of one network that vouch for each other prove nothing. Proven by
// others they judge a provider of their own network too, beside an extender
// of another.
func TestCountryCheckOwnNetworkProvesNothing(t *testing.T) {
	cities := []string{"Tokyo", "Osaka", "Sapporo", "Seoul", "Frankfurt", "Berlin", "Munich"}
	world := newCountryCheckTestWorld()
	networkId := server.NewId()
	fleet := []string{}
	for _, city := range cities {
		nodeId := world.extender(city, city)
		world.geneses[nodeId].networkId = &networkId
		fleet = append(fleet, nodeId)
	}
	world.mesh(fleet)
	nodeId := world.provider("Tokyo", "Frankfurt")
	world.geneses[nodeId].networkId = &networkId
	for _, extenderNodeId := range fleet {
		world.ping(nodeId, extenderNodeId, 0)
	}
	check := world.check()
	connect.AssertEqual(t, check.provenExtenders, 0)
	connect.AssertEqual(t, check.measured, 0)

	others := []string{}
	for _, city := range cities {
		others = append(others, world.extender(city, city))
	}
	world.mesh(slices.Concat(fleet, others))
	// of two at one place the quicker judges: the others in Tokyo and
	// Frankfurt, its own network's elsewhere
	for i, extenderNodeId := range others {
		delayMs := 1.0
		if cities[i] == "Tokyo" || cities[i] == "Frankfurt" {
			delayMs = -1
		}
		world.ping(nodeId, extenderNodeId, delayMs)
	}
	check = world.check()
	connect.AssertEqual(t, check.provenExtenders, 2*len(cities))
	connect.AssertEqual(t, len(check.disagreements), 1)
	connect.AssertEqual(t, check.disagreements[0].measuredCountryCode, "de")
}

// Without proven extenders near the listed country the pings cannot tell a
// detour from a distance: a provider listed in Kenya is not measured, however
// quickly Germany answers, unless light rules Kenya out.
func TestCountryCheckNothingNearIsNotMeasured(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	nodeId := world.provider("Nairobi", "Frankfurt")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(nodeId, extenderNodeId, 150)
	}
	check := world.check()
	connect.AssertEqual(t, check.tested, 1)
	connect.AssertEqual(t, check.measured, 0)
	connect.AssertEqual(t, len(check.disagreements), 0)

	world = newCountryCheckTestWorld()
	extenderNodeIds = world.provenExtenders()
	nodeId = world.provider("Nairobi", "Frankfurt")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(nodeId, extenderNodeId, 0)
	}
	check = world.check()
	connect.AssertEqual(t, check.measured, 1)
	connect.AssertEqual(t, len(check.disagreements), 1)
	connect.AssertEqual(t, check.disagreements[0].measuredCountryCode, "de")
}

// A provider in Frankfurt listed in France agrees: the pings cannot tell
// neighbors apart.
func TestCountryCheckNeighborsAgree(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	nodeId := world.provider("Paris", "Frankfurt")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(nodeId, extenderNodeId, 30)
	}
	check := world.check()
	connect.AssertEqual(t, check.measured, 1)
	connect.AssertEqual(t, check.agreed, 1)
}

// A provider listed in Japan that stands in Luxembourg, whose quickest
// extenders are in Germany, France and the Netherlands: it is not in Japan,
// and no one country is certain, so it is dropped and not moved.
func TestCountryCheckDropsWhenNoCountryIsCertain(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders("Tokyo", "Osaka", "Sapporo", "Seoul", "Frankfurt", "Paris", "Amsterdam")
	nodeId := world.provider("Tokyo", "Luxembourg")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(nodeId, extenderNodeId, 150)
	}
	check := world.check()
	connect.AssertEqual(t, len(check.disagreements), 1)
	connect.AssertEqual(t, *check.disagreements[0], deriveCountryDisagreement{nodeId: nodeId, listedCountryCode: "jp"})
}

// A provider whose three quickest extenders are all in Germany is moved there
// only when they answer well before any extender of another country: with
// Paris 4 ms behind the first it is dropped, 7 ms behind it is moved.
func TestCountryCheckMovesOnlyWithALead(t *testing.T) {
	for _, c := range []struct {
		parisDelayMs        float64
		measuredCountryCode string
	}{
		{parisDelayMs: 0, measuredCountryCode: ""},
		{parisDelayMs: 3, measuredCountryCode: "de"},
	} {
		world := newCountryCheckTestWorld()
		extenderNodeIds := world.provenExtenders("Tokyo", "Osaka", "Sapporo", "Seoul", "Frankfurt", "Berlin", "Munich", "Paris")
		nodeId := world.provider("Tokyo", "Munich")
		for _, extenderNodeId := range extenderNodeIds {
			delayMs := 150.0
			switch world.positions[extenderNodeId] {
			case countryCheckTestPosition("Munich"):
				// so that Frankfurt, Munich and Berlin answer within 2 ms
				delayMs += 4
			case countryCheckTestPosition("Paris"):
				delayMs += c.parisDelayMs
			}
			world.ping(nodeId, extenderNodeId, delayMs)
		}
		check := world.check()
		connect.AssertEqual(t, len(check.disagreements), 1)
		connect.AssertEqual(t, check.disagreements[0].measuredCountryCode, c.measuredCountryCode)
	}
}

// The verdicts do not depend on the order of the terms.
func TestCountryCheckIsOrderIndependent(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	for i := range 8 {
		listedCity := []string{"Tokyo", "Seoul", "Paris", "Munich"}[i%4]
		nodeId := world.provider(listedCity, "Frankfurt")
		for _, extenderNodeId := range extenderNodeIds {
			world.ping(nodeId, extenderNodeId, float64(20*i))
		}
	}
	check := world.check()
	connect.AssertEqual(t, check.measured, 8)
	connect.AssertEqual(t, len(check.disagreements), 4)
	slices.Reverse(world.terms)
	connect.AssertEqual(t, world.check(), check)
}

// A check that measured `measured` providers and found those of `nodeIds`
// listed in Japan and measured in a country.
func countryCheckTestResult(measured int, measuredCountryCode string, clientIds ...server.Id) *deriveCountryCheck {
	check := &deriveCountryCheck{tested: measured, measured: measured, agreed: measured - len(clientIds)}
	for _, clientId := range clientIds {
		check.disagreements = append(check.disagreements, &deriveCountryDisagreement{
			nodeId:              deriveNodeId(model.DerivedLocationNodeKindProvider, clientId),
			listedCountryCode:   "jp",
			measuredCountryCode: measuredCountryCode,
			ruledOut:            true,
		})
	}
	return check
}

// One run confirms nothing. The same verdict in the next run, a period later,
// does; a run repeated by hand minutes later, a run after a gap, and a
// verdict that changed do not.
func TestCountryCheckConfirmsOverTwoRuns(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	clientId := server.NewId()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first, _, held := continueCountryVerdicts(countryCheckTestResult(1000, "de", clientId), time.Time{}, nil, start, settings)
	connect.AssertEqual(t, held, false)
	connect.AssertEqual(t, len(first), 1)
	connect.AssertEqual(t, *first[0], model.DeriveCountryVerdict{ClientId: clientId, Listed: "jp", Measured: "de", FirstTime: start, Runs: 1, LastTime: start})

	for _, c := range []struct {
		name                string
		after               time.Duration
		measuredCountryCode string
		runs                int
		confirmed           bool
	}{
		{name: "the next run", after: 8 * time.Hour, measuredCountryCode: "de", runs: 2, confirmed: true},
		{name: "a run repeated at once", after: 10 * time.Minute, measuredCountryCode: "de", runs: 2, confirmed: false},
		{name: "a run after a gap", after: 16 * time.Hour, measuredCountryCode: "de", runs: 1, confirmed: false},
		{name: "another country", after: 8 * time.Hour, measuredCountryCode: "fr", runs: 1, confirmed: false},
		{name: "no country", after: 8 * time.Hour, measuredCountryCode: "", runs: 1, confirmed: false},
	} {
		next, _, _ := continueCountryVerdicts(countryCheckTestResult(1000, c.measuredCountryCode, clientId), start, first, start.Add(c.after), settings)
		if len(next) != 1 || next[0].Runs != c.runs || next[0].Confirmed != c.confirmed {
			t.Errorf("%s: %+v, want %d runs, confirmed %t", c.name, next, c.runs, c.confirmed)
		}
	}

	// a provider that agrees again has no verdict
	next, record, _ := continueCountryVerdicts(countryCheckTestResult(1000, "de"), start, first, start.Add(8*time.Hour), settings)
	connect.AssertEqual(t, len(next), 0)
	connect.AssertEqual(t, len(record), 0)
}

// Many providers that newly disagree in one run are held: a carrier's outage or
// a bad place list would look like this. That run confirms nothing new, the
// runs after it do not confirm the held ones until days have passed, and a
// verdict confirmed before stays confirmed.
func TestCountryCheckHoldsAMassChange(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	confirmedId := server.NewId()
	waitingId := server.NewId()
	previous := []*model.DeriveCountryVerdict{
		{ClientId: confirmedId, Listed: "jp", Measured: "de", FirstTime: start.Add(-8 * time.Hour), Runs: 2, Confirmed: true, LastTime: start},
		{ClientId: waitingId, Listed: "jp", Measured: "de", FirstTime: start, Runs: 1, LastTime: start},
	}
	clientIds := []server.Id{confirmedId, waitingId}
	for range settings.HoldMinNew {
		clientIds = append(clientIds, server.NewId())
	}
	confirmedIds := func(verdicts []*model.DeriveCountryVerdict) []server.Id {
		ids := []server.Id{}
		for _, verdict := range verdicts {
			if verdict.Confirmed {
				ids = append(ids, verdict.ClientId)
			}
		}
		return ids
	}

	verdicts, _, held := continueCountryVerdicts(countryCheckTestResult(1000, "de", clientIds...), start, previous, start.Add(8*time.Hour), settings)
	connect.AssertEqual(t, held, false)
	connect.AssertEqual(t, confirmedIds(verdicts), []server.Id{confirmedId, waitingId})

	clientIds = append(clientIds, server.NewId())
	massCheck := countryCheckTestResult(1000, "de", clientIds...)
	// the same number is a small share of a large fleet
	_, _, held = continueCountryVerdicts(countryCheckTestResult(100000, "de", clientIds...), start, previous, start.Add(8*time.Hour), settings)
	connect.AssertEqual(t, held, false)

	// also when the job stood still before it
	for _, after := range []time.Duration{8 * time.Hour, 16 * time.Hour} {
		runTime := start.Add(after)
		verdicts, _, held = continueCountryVerdicts(massCheck, start, previous, runTime, settings)
		connect.AssertEqual(t, held, true)
		connect.AssertEqual(t, len(verdicts), len(clientIds))
		if after <= settings.MaxRunGap {
			connect.AssertEqual(t, confirmedIds(verdicts), []server.Id{confirmedId})
		} else {
			connect.AssertEqual(t, len(confirmedIds(verdicts)), 0)
		}
		// the runs of the next three days: the two from before go their own
		// way, and the others are confirmed by the last alone
		for run := 1; run <= 9; run++ {
			previousRunTime := runTime
			runTime = runTime.Add(8 * time.Hour)
			verdicts, _, held = continueCountryVerdicts(massCheck, previousRunTime, verdicts, runTime, settings)
			connect.AssertEqual(t, held, run < 9)
			if run < 9 {
				connect.AssertEqual(t, confirmedIds(verdicts), []server.Id{confirmedId, waitingId})
			} else {
				connect.AssertEqual(t, len(confirmedIds(verdicts)), len(clientIds))
			}
		}
	}
}

// A held verdict cannot shorten its wait by a change of its country or by a
// gap between the runs: it starts over, and is held still.
func TestCountryCheckKeepsAChangedVerdictHeld(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clientId := server.NewId()
	previous := []*model.DeriveCountryVerdict{
		{ClientId: clientId, Listed: "jp", Measured: "de", FirstTime: start.Add(-64 * time.Hour), Runs: 9, Held: true, LastTime: start},
	}
	for _, c := range []struct {
		name                string
		after               time.Duration
		measuredCountryCode string
		confirmed           bool
	}{
		{name: "the same", after: 8 * time.Hour, measuredCountryCode: "de", confirmed: true},
		{name: "another country", after: 8 * time.Hour, measuredCountryCode: "fr"},
		{name: "after a gap", after: 16 * time.Hour, measuredCountryCode: "de"},
	} {
		check := countryCheckTestResult(1000, c.measuredCountryCode, clientId)
		verdicts, _, held := continueCountryVerdicts(check, start, previous, start.Add(c.after), settings)
		next, _, nextHeld := continueCountryVerdicts(check, start.Add(c.after), verdicts, start.Add(c.after+8*time.Hour), settings)
		if verdicts[0].Confirmed != c.confirmed || held == c.confirmed || next[0].Confirmed != c.confirmed || nextHeld == c.confirmed {
			t.Errorf("%s: %+v then %+v, want confirmed %t", c.name, *verdicts[0], *next[0], c.confirmed)
		}
	}
}

// A held provider that does not disagree in a run, or is not measured in it,
// is held still when it comes back alone, and starts over. Its hold ends once
// it has stayed away as long as a held verdict waits.
func TestCountryCheckKeepsAnAbsentVerdictHeld(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clientIds := []server.Id{}
	for range settings.HoldMinNew + 1 {
		clientIds = append(clientIds, server.NewId())
	}
	run := func(runTime time.Time, record []*model.DeriveCountryVerdict, clientIds ...server.Id) ([]*model.DeriveCountryVerdict, []*model.DeriveCountryVerdict) {
		verdicts, record, _ := continueCountryVerdicts(countryCheckTestResult(1000, "de", clientIds...), runTime.Add(-8*time.Hour), record, runTime, settings)
		return verdicts, record
	}
	for _, c := range []struct {
		absentRuns int
		held       bool
	}{{absentRuns: 1, held: true}, {absentRuns: 8, held: true}, {absentRuns: 9, held: false}} {
		runTime := start
		_, record := run(runTime, nil, clientIds...)
		for range c.absentRuns {
			runTime = runTime.Add(8 * time.Hour)
			var verdicts []*model.DeriveCountryVerdict
			verdicts, record = run(runTime, record, clientIds[1:]...)
			connect.AssertEqual(t, len(verdicts), len(clientIds)-1)
		}
		for i := 1; i <= 2; i++ {
			runTime = runTime.Add(8 * time.Hour)
			var verdicts []*model.DeriveCountryVerdict
			verdicts, record = run(runTime, record, clientIds[0])
			confirmed := !c.held && i == 2
			if len(verdicts) != 1 || verdicts[0].Runs != i || verdicts[0].Held != c.held || verdicts[0].Confirmed != confirmed {
				t.Errorf("run %d after %d without it: %+v, want held %t confirmed %t", i, c.absentRuns, *verdicts[0], c.held, confirmed)
			}
		}
	}
}

// Many providers whose measured country changes in one run are a mass change
// too, though each disagreed before.
func TestCountryCheckHoldsAMassChangeOfCountry(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clientIds := []server.Id{}
	for range settings.HoldMinNew + 1 {
		clientIds = append(clientIds, server.NewId())
	}
	_, record, held := continueCountryVerdicts(countryCheckTestResult(1000, "de", clientIds...), time.Time{}, nil, start, settings)
	connect.AssertEqual(t, held, false)
	verdicts, _, held := continueCountryVerdicts(countryCheckTestResult(1000, "fr", clientIds...), start, record, start.Add(8*time.Hour), settings)
	connect.AssertEqual(t, held, true)
	for _, verdict := range verdicts {
		if !verdict.Held || verdict.Confirmed {
			t.Fatalf("a changed verdict = %+v, want held", *verdict)
		}
	}
}

// The first run ever has nothing to compare with, so none of its verdicts are
// held, however many.
func TestCountryCheckHoldsNothingOfTheFirstRun(t *testing.T) {
	settings := DefaultDeriveCountryCheckSettings()
	clientIds := []server.Id{}
	for range 5 * settings.HoldMinNew {
		clientIds = append(clientIds, server.NewId())
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	verdicts, _, held := continueCountryVerdicts(countryCheckTestResult(1000, "de", clientIds...), time.Time{}, nil, start, settings)
	connect.AssertEqual(t, held, false)
	connect.AssertEqual(t, len(verdicts), len(clientIds))
	for _, verdict := range verdicts {
		if verdict.Held || verdict.Confirmed {
			t.Fatalf("the first run's verdict = %+v, want neither held nor confirmed", *verdict)
		}
	}
}

// Pings that no country explains -- here one extender answers from beside the
// provider and every other far later than from anywhere on earth -- are
// counted apart, and not as agreement.
func TestCountryCheckCountsUnexplainedPingsApart(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	nodeId := world.provider("Tokyo", "Tokyo")
	for i, extenderNodeId := range extenderNodeIds {
		delayMs := 300.0
		if i == 0 {
			delayMs = 0
		}
		world.ping(nodeId, extenderNodeId, delayMs)
	}
	check := world.check()
	connect.AssertEqual(t, check.measured, 1)
	connect.AssertEqual(t, check.agreed, 0)
	connect.AssertEqual(t, check.unexplained, 1)
	connect.AssertEqual(t, len(check.disagreements), 0)
}

// A panic while a provider is judged reaches the caller, which recovers it: in
// the goroutine that judges it would end the process.
func TestCountryCheckPanicReachesTheCaller(t *testing.T) {
	world := newCountryCheckTestWorld()
	extenderNodeIds := world.provenExtenders()
	nodeId := world.provider("Tokyo", "Frankfurt")
	for _, extenderNodeId := range extenderNodeIds {
		world.ping(nodeId, extenderNodeId, 0)
	}
	connect.AssertEqual(t, len(world.check().disagreements), 1)
	// a verdict takes no extender, so there is no quickest one
	world.settings.MinExtenders = 0
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("the check did not panic")
		}
	}()
	world.check()
}

// The pairs a run names are bounded, the rest added into other/other, and a
// provider placed nowhere counts under none.
func TestCountryCheckCountsAreBounded(t *testing.T) {
	verdicts := []*model.DeriveCountryVerdict{}
	for i := range 5 {
		for range 5 - i {
			verdicts = append(verdicts, &model.DeriveCountryVerdict{ClientId: server.NewId(), Listed: fmt.Sprintf("a%d", i), Measured: "de"})
		}
	}
	verdicts = append(verdicts, &model.DeriveCountryVerdict{ClientId: server.NewId(), Listed: "jp"})
	connect.AssertEqual(t, countCountryVerdicts(verdicts, 2), []model.DeriveCountryCount{
		{Listed: "a0", Measured: "de", Count: 5},
		{Listed: "a1", Measured: "de", Count: 4},
		{Listed: "other", Measured: "other", Count: 7},
	})
	counts := countCountryVerdicts(verdicts, 20)
	connect.AssertEqual(t, len(counts), 6)
	connect.AssertEqual(t, counts[5], model.DeriveCountryCount{Listed: "jp", Measured: model.DeriveCountryNoneLabel, Count: 1})
	connect.AssertEqual(t, len(countCountryVerdicts(nil, 20)), 0)
}

// The job counts the check and changes no listing. A provider listed in a country
// whose every city is farther from three extenders than fiber reaches in
// their 1 ms, and the graph's provider that stands across the border from its
// lookup, are recorded as dropped, stored with their first time, and
// confirmed by the next run 8 h later, which makes the verdicts act and not before
// (derive_location_country_action.go). A verdict that no run has found for days ends
// there and is counted. The listings stay what they were, and a failed run leaves what
// acts.
func TestDeriveLocationsRecordsCountryCheck(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_PushPlaces(deriveTestPlaces)()
		places := model.CurrentPlaces()
		if places == nil {
			t.Fatal("the pushed place list is not current")
		}

		settings := deriveTestSettings()
		graph := newDeriveTestGraph(t, settings)
		graph.places = places
		south := deriveTestCity(t, places, 9005)
		farId := server.NewId()
		farNodeId := deriveNodeId(model.DerivedLocationNodeKindProvider, farId)
		graph.providers["far"] = farId
		graph.truth[farNodeId] = deriveTestLatLon(south)
		graph.geneses[farNodeId] = &deriveGenesis{
			source:          deriveGenesisSourceConnection,
			level:           solve.GenesisLevelCity,
			position:        deriveTestLatLon(south),
			radiusKm:        deriveTestGraphRadiusKm,
			countryCode:     south.CountryCode,
			region:          south.Region,
			regionGeonameId: south.RegionGeonameId,
			place:           south,
		}
		now := server.NowUtc()
		seedDeriveTestGraph(t, ctx, graph, deriveTestGraphSamples, now)
		fast := []*model.NetworkPing{}
		for _, name := range []string{"west", "east", "north"} {
			fast = append(fast, &model.NetworkPing{
				PingerKind:       model.NetworkPingPingerKindProvider,
				PingerId:         farId,
				TargetExtenderId: graph.extenders[name],
				ProbeNonce:       server.NewId().Bytes(),
				RttMs:            1,
				ProbeTime:        now,
				Cosign:           model.NetworkPingCosignCosigned,
				PingerSignature:  []byte("pinger-signature"),
				Cosignature:      []byte("cosignature"),
				CreateTime:       now,
			})
		}
		connect.AssertEqual(t, model.AddNetworkPings(ctx, fast), 3)
		disagreeingIds := []server.Id{farId, graph.providers["country"]}
		listings := model.GetLiveConnectionListings(ctx, disagreeingIds)
		connect.AssertEqual(t, len(listings), 2)

		jobSettings := DefaultDeriveLocationsSettings()
		// the graph's round trips are ten times fiber's
		jobSettings.CountryCheck.FiberKmPerMs = settings.KmPerMs
		for i, confirmed := range []bool{false, true} {
			runTime := now.Add(time.Duration(i) * 8 * time.Hour)
			lapsed := testutil.ToFloat64(deriveCountryVerdictChanges.WithLabelValues(deriveCountryActionLapsed))
			if confirmed {
				lastTime := now.Add(-model.ProviderCountryVerdictMaxAge - time.Hour)
				model.SetProviderCountryVerdicts(ctx, []*model.ProviderCountryVerdict{
					{ClientId: server.NewId(), ListedCountryCode: "jp", MeasuredCountryCode: "de", ActTime: lastTime, LastTime: lastTime},
				})
				lapsed += 1
			}
			if _, err := deriveLocations(ctx, places, settings, jobSettings, runTime); err != nil {
				t.Fatal(err)
			}
			run, ok := model.GetDeriveLocationsRun(ctx)
			if !ok {
				t.Fatal("the run was not recorded")
			}
			confirmedCount := 0
			if confirmed {
				confirmedCount = 2
			}
			connect.AssertEqual(t, run.CountryCheckTested, 3)
			connect.AssertEqual(t, run.CountryCheckExtenders, 4)
			connect.AssertEqual(t, run.CountryCheckProvenExtenders, 4)
			connect.AssertEqual(t, run.CountryCheckMeasured, 3)
			connect.AssertEqual(t, run.CountryCheckAgreed, 1)
			connect.AssertEqual(t, run.CountryCheckMoved, 0)
			connect.AssertEqual(t, run.CountryCheckDropped, 2)
			connect.AssertEqual(t, run.CountryCheckDroppedConfirmed, confirmedCount)
			connect.AssertEqual(t, run.CountryCheckHeld, false)
			connect.AssertEqual(t, run.CountryCheckDisagreements, []model.DeriveCountryCount{
				{Listed: "cg", Measured: model.DeriveCountryNoneLabel, Count: 1},
				{Listed: "ga", Measured: model.DeriveCountryNoneLabel, Count: 1},
			})

			verdictsRunTime, verdicts, ok := model.GetDeriveCountryVerdicts(ctx)
			if !ok {
				t.Fatal("the verdicts were not stored")
			}
			connect.AssertEqual(t, verdictsRunTime.Unix(), runTime.Unix())
			connect.AssertEqual(t, len(verdicts), 2)
			for _, verdict := range verdicts {
				connect.AssertEqual(t, slices.Contains(disagreeingIds, verdict.ClientId), true)
				connect.AssertEqual(t, verdict.FirstTime.Unix(), now.Unix())
				connect.AssertEqual(t, verdict.Runs, i+1)
				connect.AssertEqual(t, verdict.Confirmed, confirmed)
			}
			connect.AssertEqual(t, testutil.ToFloat64(deriveCountryVerdictChanges.WithLabelValues(deriveCountryActionLapsed)), lapsed)
			acting := model.GetProviderCountryVerdicts(ctx)
			connect.AssertEqual(t, len(acting), confirmedCount)
			for _, verdict := range verdicts {
				if action := acting[verdict.ClientId]; confirmed && (action == nil || action.ListedCountryCode != verdict.Listed || action.MeasuredCountryCode != "") {
					t.Fatalf("run %d: %+v acts for %+v, want the provider dropped", i, action, verdict)
				}
			}
		}
		connect.AssertEqual(t, model.GetLiveConnectionListings(ctx, disagreeingIds), listings)

		// a check that fails, here by a panic and by a record it cannot read,
		// costs the run its counts and nothing else, and leaves the record
		redisRecord := func() (value string) {
			server.Redis(ctx, func(client server.RedisClient) {
				value = client.Get(ctx, model.DeriveCountryVerdictsRedisKey).Val()
			})
			return value
		}
		failedRun := func(runTime time.Time) {
			t.Helper()
			before := redisRecord()
			connect.AssertNotEqual(t, before, "")
			result, err := deriveLocations(ctx, places, settings, jobSettings, runTime)
			if err != nil {
				t.Fatal(err)
			}
			run, ok := model.GetDeriveLocationsRun(ctx)
			connect.AssertEqual(t, ok, true)
			connect.AssertEqual(t, run.RunTime.Unix(), runTime.Unix())
			connect.AssertEqual(t, run.Nodes, result.Nodes)
			connect.AssertEqual(t, run.CountryCheckTested, 0)
			connect.AssertEqual(t, redisRecord(), before)
			connect.AssertEqual(t, len(model.GetProviderCountryVerdicts(ctx)), 2)
		}
		minExtenders := jobSettings.CountryCheck.MinExtenders
		jobSettings.CountryCheck.MinExtenders = 0
		failedRun(now.Add(16 * time.Hour))
		jobSettings.CountryCheck.MinExtenders = minExtenders
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.Set(ctx, model.DeriveCountryVerdictsRedisKey, "{", time.Hour).Err())
		})
		failedRun(now.Add(24 * time.Hour))
	})
}
