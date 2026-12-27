package work

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
)

// The light-speed check of where providers are listed
// (derive_location_light_bound.go), on a world of a few real cities: a
// country's distance from a point is to the nearest of its cities here.
var lightBoundTestCities = map[string][]solve.LatLon{
	"us": {
		{Latitude: 40.71, Longitude: -74.01},
		{Latitude: 41.88, Longitude: -87.63},
		{Latitude: 32.78, Longitude: -96.80},
	},
	"de": {{Latitude: 50.11, Longitude: 8.68}},
	"fr": {{Latitude: 48.86, Longitude: 2.35}},
	"jp": {{Latitude: 35.68, Longitude: 139.69}},
	"sg": {{Latitude: 1.29, Longitude: 103.85}},
}

// The cities, nodes, geneses and terms of a light-speed test.
type lightBoundTestWorld struct {
	cities   map[string][]solve.LatLon
	nodeKeys map[string]deriveNodeKey
	geneses  map[string]*deriveGenesis
	terms    []solve.Term
}

func newLightBoundTestWorld() *lightBoundTestWorld {
	cities := map[string][]solve.LatLon{}
	for countryCode, countryCities := range lightBoundTestCities {
		cities[countryCode] = countryCities
	}
	return &lightBoundTestWorld{
		cities:   cities,
		nodeKeys: map[string]deriveNodeKey{},
		geneses:  map[string]*deriveGenesis{},
	}
}

// The distance from a point to the nearest of the world's cities of a
// country.
func (self *lightBoundTestWorld) countryDistanceKm(p solve.LatLon, countryCode string) (float64, bool) {
	cities, ok := self.cities[countryCode]
	if !ok {
		return 0, false
	}
	distanceKm := solve.DistanceKm(p, cities[0])
	for _, city := range cities[1:] {
		distanceKm = min(distanceKm, solve.DistanceKm(p, city))
	}
	return distanceKm, true
}

// An extender whose activation placed it at the first test city of a
// country, with a 20 km radius.
func (self *lightBoundTestWorld) extender(countryCode string) string {
	id := server.NewId()
	nodeId := deriveNodeId(model.DerivedLocationNodeKindExtender, id)
	self.nodeKeys[nodeId] = deriveNodeKey{nodeKind: model.DerivedLocationNodeKindExtender, id: id}
	self.geneses[nodeId] = &deriveGenesis{
		source:      deriveGenesisSourceActivation,
		level:       solve.GenesisLevelCity,
		position:    self.cities[countryCode][0],
		radiusKm:    20,
		countryCode: countryCode,
	}
	return nodeId
}

// A provider whose lookup placed it in a country, and whose fresh probe, when
// probeCountryCode is set, saw its exit in another: the country it is listed
// in is the probe's, else the lookup's.
func (self *lightBoundTestWorld) provider(lookupCountryCode string, probeCountryCode string) string {
	id := server.NewId()
	nodeId := deriveNodeId(model.DerivedLocationNodeKindProvider, id)
	self.nodeKeys[nodeId] = deriveNodeKey{nodeKind: model.DerivedLocationNodeKindProvider, id: id}
	self.geneses[nodeId] = &deriveGenesis{
		source:           deriveGenesisSourceConnection,
		level:            solve.GenesisLevelCountry,
		position:         self.cities[lookupCountryCode][0],
		radiusKm:         1000,
		countryCode:      lookupCountryCode,
		probeCountryCode: probeCountryCode,
	}
	return nodeId
}

// A provider's least round trip toward an extender, as the derivation
// aggregates it.
func (self *lightBoundTestWorld) ping(providerNodeId string, extenderNodeId string, rttMs float64) {
	self.terms = append(self.terms, solve.Term{Source: providerNodeId, Target: extenderNodeId, RttMs: rttMs, Samples: 4})
}

func (self *lightBoundTestWorld) check(jobSettings *DeriveLocationsSettings) *deriveLightBound {
	return checkLightBound(self.terms, self.nodeKeys, self.geneses, self.countryDistanceKm, jobSettings)
}

// A provider listed in the United States that pings two extenders in Europe
// at 5 and 6 ms is flagged: light covers about 750 km in 5 ms, there and back,
// and the nearest US city is over 6 000 km from either. Frankfurt and Paris
// are two independent extenders. A provider whose probe lists it in Germany,
// with the same pings, is where its pings say.
func TestLightBoundFlagsAProviderAnotherContinentAway(t *testing.T) {
	jobSettings := DefaultDeriveLocationsSettings()
	world := newLightBoundTestWorld()
	frankfurt := world.extender("de")
	paris := world.extender("fr")
	newYork := world.extender("us")
	listedUs := world.provider("us", "")
	world.ping(listedUs, frankfurt, 5)
	world.ping(listedUs, paris, 6)
	world.ping(listedUs, newYork, 80)
	probedDe := world.provider("us", "de")
	world.ping(probedDe, frankfurt, 5)
	world.ping(probedDe, paris, 6)

	lightBound := world.check(jobSettings)
	connect.AssertEqual(t, lightBound.tested, 2)
	connect.AssertEqual(t, len(lightBound.suspectExtenders), 0)
	if len(lightBound.flags) != 1 {
		t.Fatalf("flags %d, want 1", len(lightBound.flags))
	}
	flag := lightBound.flags[0]
	connect.AssertEqual(t, flag.nodeId, listedUs)
	connect.AssertEqual(t, flag.listedCountryCode, "us")
	connect.AssertEqual(t, flag.closestCountryCode, "de")
	connect.AssertEqual(t, flag.extenders, 2)
	connect.AssertEqual(t, flag.leastRttMs, 5.0)
	connect.AssertEqual(t, lightBound.counts, []model.DeriveLightBoundCount{{Listed: "us", Closest: "de", Count: 1}})

	flags := lightBound.modelFlags()
	key, _ := deriveNodeKeyOf(listedUs)
	connect.AssertEqual(t, len(flags), 1)
	connect.AssertEqual(t, *flags[0], model.DeriveLightBoundFlag{ClientId: key.id, Listed: "us", Closest: "de", Extenders: 2, LeastRttMs: 5})
}

// One bad extender flags no one: an extender whose activation put it in Tokyo
// while it serves from the United States rules out the US listing of every
// US provider that pings it at 5 ms, but a flag takes two independent
// extenders, and a second extender placed by the same lookup at the same
// place is not independent of the first.
func TestLightBoundOneBadExtenderFlagsNothing(t *testing.T) {
	jobSettings := DefaultDeriveLocationsSettings()
	world := newLightBoundTestWorld()
	misplaced := world.extender("jp")
	misplacedTwin := world.extender("jp")
	newYork := world.extender("us")
	for i := 0; i < 3; i += 1 {
		provider := world.provider("us", "")
		world.ping(provider, misplaced, 5)
		world.ping(provider, misplacedTwin, 5)
		world.ping(provider, newYork, 6)
	}
	lightBound := world.check(jobSettings)
	connect.AssertEqual(t, lightBound.tested, 3)
	if len(lightBound.flags) != 0 {
		t.Fatalf("flagged %d providers on one misplaced host", len(lightBound.flags))
	}
	connect.AssertEqual(t, len(lightBound.counts), 0)
}

// Extenders that rule out many providers are suspect, and their verdicts are
// left out: twelve US providers each ruled out by two independent extenders,
// one placed in Tokyo and one in Singapore, both of which rule out all twelve
// of their pingers, are not flagged. With a suspect threshold above twelve,
// the same pings flag all twelve -- the exclusion is what holds them.
func TestLightBoundLeavesOutSuspectExtenders(t *testing.T) {
	world := newLightBoundTestWorld()
	tokyo := world.extender("jp")
	singapore := world.extender("sg")
	for i := 0; i < 12; i += 1 {
		provider := world.provider("us", "")
		world.ping(provider, tokyo, 5)
		world.ping(provider, singapore, 5)
	}
	jobSettings := DefaultDeriveLocationsSettings()
	lightBound := world.check(jobSettings)
	if len(lightBound.flags) != 0 {
		t.Fatalf("flagged %d providers on suspect extenders", len(lightBound.flags))
	}
	want := []string{tokyo, singapore}
	if singapore < tokyo {
		want = []string{singapore, tokyo}
	}
	connect.AssertEqual(t, lightBound.suspectExtenders, want)

	jobSettings.LightBoundSuspectMinProviders = 13
	lightBound = world.check(jobSettings)
	connect.AssertEqual(t, len(lightBound.flags), 12)
	connect.AssertEqual(t, len(lightBound.suspectExtenders), 0)
}

// The gauge's labels stay bounded: providers flagged under 25 different
// listed countries name the 20 pairs flagged most (then by name), and add the
// rest into other/other.
func TestLightBoundCountsAreBounded(t *testing.T) {
	jobSettings := DefaultDeriveLocationsSettings()
	// two extenders rule every provider out here, which would make both
	// suspect; this test is of the labels
	jobSettings.LightBoundSuspectMinProviders = 1000
	world := newLightBoundTestWorld()
	frankfurt := world.extender("de")
	paris := world.extender("fr")
	countryCodes := []string{}
	for i := 0; i < 25; i += 1 {
		countryCode := fmt.Sprintf("c%02d", i)
		countryCodes = append(countryCodes, countryCode)
		world.cities[countryCode] = []solve.LatLon{{Latitude: -30, Longitude: 150}}
	}
	for i, countryCode := range countryCodes {
		// c00 flagged twice, the rest once
		for range 1 + max(0, 1-i) {
			provider := world.provider("us", countryCode)
			world.ping(provider, frankfurt, 1)
			world.ping(provider, paris, 2)
		}
	}
	lightBound := world.check(jobSettings)
	connect.AssertEqual(t, len(lightBound.flags), 26)
	connect.AssertEqual(t, len(lightBound.counts), jobSettings.LightBoundMaxLabelPairs+1)
	connect.AssertEqual(t, lightBound.counts[0], model.DeriveLightBoundCount{Listed: "c00", Closest: "de", Count: 2})
	connect.AssertEqual(t, lightBound.counts[19], model.DeriveLightBoundCount{Listed: "c19", Closest: "de", Count: 1})
	connect.AssertEqual(t, lightBound.counts[20], model.DeriveLightBoundCount{Listed: model.DeriveLightBoundOtherLabel, Closest: model.DeriveLightBoundOtherLabel, Count: 5})
}

// The job records the check with its run and stores its flags, and moves
// nothing for them. On the seeded graph, a provider listed in cg (its lookup)
// that pings the extenders at West and East in 1 ms -- 560 km from cg's only
// city, past the 155 km light covers there and back, the extender's radius
// and the slack -- is flagged with its closest extender in ga; the graph's
// own providers, whose round trips light allows, are not.
func TestDeriveLocationsRecordsLightBoundFlags(t *testing.T) {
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
		for _, name := range []string{"west", "east"} {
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
		connect.AssertEqual(t, model.AddNetworkPings(ctx, fast), 2)

		result, err := deriveLocations(ctx, places, settings, DefaultDeriveLocationsSettings(), now)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, result.LightBoundTested, 3)
		connect.AssertEqual(t, result.LightBoundFlagged, 1)
		connect.AssertEqual(t, result.LightBoundSuspectExtenders, 0)

		run, ok := model.GetDeriveLocationsRun(ctx)
		if !ok {
			t.Fatal("the run was not recorded")
		}
		connect.AssertEqual(t, run.LightBoundTested, 3)
		connect.AssertEqual(t, run.LightBoundFlagged, 1)
		connect.AssertEqual(t, run.LightBoundFalsified, []model.DeriveLightBoundCount{{Listed: "cg", Closest: "ga", Count: 1}})

		runTime, flags, ok := model.GetDeriveLightBoundFlags(ctx)
		if !ok {
			t.Fatal("the flags were not stored")
		}
		connect.AssertEqual(t, runTime.Unix(), now.Unix())
		connect.AssertEqual(t, len(flags), 1)
		connect.AssertEqual(t, *flags[0], model.DeriveLightBoundFlag{ClientId: farId, Listed: "cg", Closest: "ga", Extenders: 2, LeastRttMs: 1})
	})
}
