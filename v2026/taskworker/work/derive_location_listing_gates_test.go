package work

import (
	"context"
	"math"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
)

// The gates that keep a derivation from listing a provider where its evidence
// does not reach (connect/GEOMAP.md §5.4, §6):
//   - the listing's country rule, applied where the row is published, so a
//     crossing the listing would refuse is never published (B2);
//   - a genesis placed only in a region or a country gets a city only when
//     the pings fix the node to a city's width (B3);
//   - a city genesis keeps its city while the derived point stays within its
//     radius, so no city is relabelled without a move (B4);
//   - and the live listings follow every row a run withdraws or moves.

// On the synthetic graph the "country" provider has no fresh probe: its lookup
// placed it in ga, and its pings at Northgate, in cm. The listing refuses a
// derived place outside the lookup's country for an unprobed provider
// (controller derivedLocationRefusal), so the derivation must not publish it:
// a published row the listing refuses at every connect is a crossing counted
// as published that lists nothing. The provider keeps its genesis, and the
// refusal is counted against the lookup's country, not a probe's. Pure.
func TestPlanDerivationRefusesAnUnprobedCrossingOfTheLookupCountry(t *testing.T) {
	settings := deriveTestSettings()
	settings.LambdaRegion = 0
	settings.LambdaCountry = 0
	graph := newDeriveTestGraph(t, settings)
	nodeId := deriveNodeId(model.DerivedLocationNodeKindProvider, graph.providers["country"])
	connect.AssertEqual(t, graph.geneses[nodeId].probeCountryCode, "")
	inputs := graph.inputs(deriveTestGraphSamples)
	plan := planDerivation(inputs, graph.geneses, map[string]*model.DerivedLocation{}, graph.places, settings)

	// the solve does place it at Northgate, so only the gate keeps it back
	nodeResult := plan.result.Node(nodeId)
	if !solve.Publishable(nodeResult, settings) {
		t.Fatalf("the crossing provider is not publishable: %+v", nodeResult)
	}
	if publication := derivePublicationFor(plan, nodeId); publication != nil {
		t.Fatalf("an unprobed crossing out of the lookup's country was published at %s, %s", publication.mapping.place.City, publication.mapping.place.CountryCode)
	}
	summary := plan.summary(inputs)
	connect.AssertEqual(t, summary.RefusedLookupCountry, 1)
	connect.AssertEqual(t, summary.RefusedProbeCountry, 0)
	connect.AssertEqual(t, len(plan.countryRefusals), 1)
	refusal := plan.countryRefusals[0]
	connect.AssertEqual(t, refusal.nodeId, nodeId)
	connect.AssertEqual(t, refusal.place.CountryCode, "cm")
	connect.AssertEqual(t, refusal.listingCountryCode, "ga")
	connect.AssertEqual(t, refusal.probed, false)

	// the provider that crossed only a region inside its lookup's country is
	// not touched
	if derivePublicationFor(plan, deriveNodeId(model.DerivedLocationNodeKindProvider, graph.providers["region"])) == nil {
		t.Fatal("the gate refused a provider inside its lookup's country")
	}
}

// A provider whose lookup placed it only in ga, with GeoLite2's country radius,
// added to the synthetic graph. It is truly at Centreville and pings every
// extender `samples` times with the round trips Centreville implies, each
// queued: sample j waits deriveTestCoarseQueueMs/(j+1) longer, so the least of
// a few samples still runs a few ms long, and of many, hardly at all.
func addDeriveTestCoarseProvider(t testing.TB, graph *deriveTestGraph, samples int) (string, []*model.NetworkPingTerm) {
	t.Helper()
	gabon := &model.Location{
		LocationId:   server.NewId(),
		LocationType: model.LocationTypeCountry,
		Country:      "Gabon",
		CountryCode:  "ga",
	}
	gabon.CityLocationId = gabon.LocationId
	gabon.RegionLocationId = gabon.LocationId
	gabon.CountryLocationId = gabon.LocationId
	accuracyKm := float32(1000)
	genesis, ok := deriveTestResolver(t, gabon).providerGenesis(nil, &model.ConnectionGenesisLocation{
		CityLocationId:    gabon.LocationId,
		RegionLocationId:  gabon.LocationId,
		CountryLocationId: gabon.LocationId,
		GenesisLocationId: &gabon.LocationId,
		AccuracyKm:        &accuracyKm,
	})
	if !ok || !genesis.coarse() || genesis.place != nil {
		t.Fatalf("the country lookup is not a coarse genesis: %+v", genesis)
	}
	id := server.NewId()
	nodeId := deriveNodeId(model.DerivedLocationNodeKindProvider, id)
	graph.geneses[nodeId] = genesis
	truth := deriveTestLatLon(deriveTestCity(t, graph.places, 9008))
	graph.truth[nodeId] = truth
	rows := []*model.NetworkPingTerm{}
	for _, extenderId := range graph.extenders {
		propagationMs := solve.DistanceKm(truth, graph.truth[deriveNodeId(model.DerivedLocationNodeKindExtender, extenderId)])/graph.settings.KmPerMs + graph.settings.OverheadMs
		for j := range samples {
			rows = append(rows, &model.NetworkPingTerm{
				PingerKind:       model.NetworkPingPingerKindProvider,
				PingerId:         id,
				TargetExtenderId: extenderId,
				// rounded up, as the wire rounds (deriveTestRttMs)
				RttMs: int(math.Ceil(propagationMs + deriveTestCoarseQueueMs/float64(j+1))),
			})
		}
	}
	return nodeId, rows
}

// The longest a coarse provider's first sample waits in a queue
// (addDeriveTestCoarseProvider): the least of 8 samples waits 5 ms, 50 km at
// the test's KmPerMs of 10, and of 1 000, a rounding.
const deriveTestCoarseQueueMs = 40.0

// B3: a provider placed only in its country, whose pings move it toward
// Centreville and pass every gate of §5.4, but whose extenders lie 125 to 520
// km away with a few queued samples each: the least of them still runs about
// 5 ms (50 km) long, so its bounds leave it more than a city's width of room. The nearest city to its point would be a
// city its lookup never named, chosen by where the point happened to stop --
// how country-level providers were listed in border towns. It is not
// published, and keeps its country. Pure.
func TestPlanDerivationKeepsACoarseGenesisThePingsDoNotFixToACity(t *testing.T) {
	settings := deriveTestSettings()
	settings.LambdaRegion = 0
	settings.LambdaCountry = 0
	graph := newDeriveTestGraph(t, settings)
	nodeId, rows := addDeriveTestCoarseProvider(t, graph, 8)
	inputs := deriveTestInputs(settings, append(graph.pings(deriveTestGraphSamples), rows...))
	plan := planDerivation(inputs, graph.geneses, map[string]*model.DerivedLocation{}, graph.places, settings)

	nodeResult := plan.result.Node(nodeId)
	t.Logf(
		"coarse provider: moved %.1f km from its stand-in, %.1f km from the truth, uncertainty %.1f km",
		solve.DistanceKm(graph.geneses[nodeId].position, nodeResult.Position),
		solve.DistanceKm(graph.truth[nodeId], nodeResult.Position),
		nodeResult.UncertaintyKm,
	)
	if !solve.Publishable(nodeResult, settings) {
		t.Fatalf("the coarse provider is not publishable: %+v", nodeResult)
	}
	if !(settings.PublishCoarseMaxUncertaintyKm < nodeResult.UncertaintyKm) {
		t.Fatalf("the coarse provider is fixed to %.1f km", nodeResult.UncertaintyKm)
	}
	if publication := derivePublicationFor(plan, nodeId); publication != nil {
		t.Fatalf("a country-level lookup was published at the city %s with an uncertainty of %.1f km", publication.mapping.place.City, nodeResult.UncertaintyKm)
	}
	summary := plan.summary(inputs)
	connect.AssertEqual(t, summary.RefusedCoarseUncertain, 1)
	// a city genesis is not touched by the gate
	if derivePublicationFor(plan, deriveNodeId(model.DerivedLocationNodeKindProvider, graph.providers["region"])) == nil {
		t.Fatal("the gate refused a provider with a city genesis")
	}
}

// The control: the same provider with enough samples that the pings fix it
// to under a city's width is published at Centreville, where it is.
func TestPlanDerivationPublishesACoarseGenesisThePingsFixToACity(t *testing.T) {
	settings := deriveTestSettings()
	settings.LambdaRegion = 0
	settings.LambdaCountry = 0
	graph := newDeriveTestGraph(t, settings)
	nodeId, rows := addDeriveTestCoarseProvider(t, graph, 1000)
	inputs := deriveTestInputs(settings, append(graph.pings(deriveTestGraphSamples), rows...))
	plan := planDerivation(inputs, graph.geneses, map[string]*model.DerivedLocation{}, graph.places, settings)

	nodeResult := plan.result.Node(nodeId)
	t.Logf("coarse provider: %.1f km from the truth, uncertainty %.1f km", solve.DistanceKm(graph.truth[nodeId], nodeResult.Position), nodeResult.UncertaintyKm)
	if !(nodeResult.UncertaintyKm < settings.PublishCoarseMaxUncertaintyKm) {
		t.Fatalf("the coarse provider is fixed only to %.1f km", nodeResult.UncertaintyKm)
	}
	publication := derivePublicationFor(plan, nodeId)
	if publication == nil {
		t.Fatalf("a coarse provider the pings fix to %.1f km was not published", nodeResult.UncertaintyKm)
	}
	connect.AssertEqual(t, publication.mapping.place.City, "Centreville")
	connect.AssertEqual(t, publication.mapping.keptGenesis, false)
	connect.AssertEqual(t, plan.summary(inputs).RefusedCoarseUncertain, 0)
}

// B4: a lookup names West but carries a coordinate 100 km north of the list's
// West, 11 km from Westport -- a lookup's coordinate is one network's, not
// the list's. A derivation that moves the node 6 km, well inside the lookup's
// 50 km radius, is no move: it keeps West. Mapping its point to the nearest
// list city would relabel it Westport, and the next run, a km the other way,
// back. Beyond the radius the point maps to the nearest city as before, and a
// coarse genesis never keeps a place. Pure.
func TestMapDerivedPositionKeepsTheGenesisCityWithinItsRadius(t *testing.T) {
	places := loadDeriveTestPlaces(t)
	west := deriveTestCity(t, places, 9001)
	lookup := deriveTestCityLocation(west, false)
	lookup.Latitude = 0.9
	lookup.Longitude = 9.0
	accuracyKm := float32(50)
	genesis, ok := deriveTestResolver(t, lookup).providerGenesis(nil, &model.ConnectionGenesisLocation{
		CityLocationId:    lookup.LocationId,
		GenesisLocationId: &lookup.LocationId,
		AccuracyKm:        &accuracyKm,
	})
	if !ok || genesis.coarse() {
		t.Fatalf("the city lookup is not a city genesis: %+v", genesis)
	}
	connect.AssertEqual(t, genesis.place.GeonameId, west.GeonameId)

	nearby := solve.LatLon{Latitude: 0.95, Longitude: 9.0}
	if place, _ := places.NearestCity(nearby.Latitude, nearby.Longitude, ""); place.City != "Westport" {
		t.Fatalf("the nearest city to the derived point is %s", place.City)
	}
	mapping, ok := mapDerivedPosition(nearby, genesis, places)
	if !ok {
		t.Fatal("unmapped")
	}
	connect.AssertEqual(t, mapping.place.City, "West")
	connect.AssertEqual(t, mapping.keptGenesis, true)
	connect.AssertEqual(t, mapping.crossedRegion, false)
	connect.AssertEqual(t, mapping.crossedCountry, false)

	// beyond the radius the point is a move
	far := solve.LatLon{Latitude: 0, Longitude: 11.2}
	mapping, ok = mapDerivedPosition(far, genesis, places)
	if !ok {
		t.Fatal("unmapped")
	}
	connect.AssertEqual(t, mapping.place.City, "Middle")
	connect.AssertEqual(t, mapping.keptGenesis, false)
	connect.AssertEqual(t, mapping.crossedRegion, true)

	// a region genesis has no city to keep
	region := &deriveGenesis{level: solve.GenesisLevelRegion, position: deriveTestLatLon(west), radiusKm: 100, countryCode: "ga", region: "Estuaire", regionGeonameId: 9101, standIn: true}
	mapping, ok = mapDerivedPosition(nearby, region, places)
	if !ok {
		t.Fatal("unmapped")
	}
	connect.AssertEqual(t, mapping.place.City, "Westport")
	connect.AssertEqual(t, mapping.keptGenesis, false)
}

// B4 through the plan: a provider whose lookup allowed it 1000 km keeps its
// city after a 244 km correction, and the graph's extenders, which sit at
// their own cities with a genesis radius of 5 km, keep theirs whenever they
// are published. Pure.
func TestPlanDerivationKeepsTheGenesisCityOfANodeThatDidNotMove(t *testing.T) {
	settings := deriveTestSettings()
	settings.LambdaRegion = 0
	settings.LambdaCountry = 0
	graph := newDeriveTestGraph(t, settings)
	// within its radius of 1000 km, the region provider's 244 km is no move
	regionNodeId := deriveNodeId(model.DerivedLocationNodeKindProvider, graph.providers["region"])
	graph.geneses[regionNodeId].radiusKm = 1000
	plan := planDerivation(graph.inputs(deriveTestGraphSamples), graph.geneses, map[string]*model.DerivedLocation{}, graph.places, settings)

	publication := derivePublicationFor(plan, regionNodeId)
	if publication == nil {
		t.Fatal("the region provider was not published")
	}
	t.Logf("region provider: moved %.1f km within its radius of 1000 km", solve.DistanceKm(graph.geneses[regionNodeId].position, publication.nodeResult.Position))
	connect.AssertEqual(t, publication.mapping.place.City, "West")
	connect.AssertEqual(t, publication.mapping.keptGenesis, true)
	connect.AssertEqual(t, publication.mapping.crossedRegion, false)
	for name, extenderId := range graph.extenders {
		publication := derivePublicationFor(plan, deriveNodeId(model.DerivedLocationNodeKindExtender, extenderId))
		if publication != nil && !publication.mapping.keptGenesis {
			t.Fatalf("the %s extender was relabelled %s", name, publication.mapping.place.City)
		}
	}
}

// The reserved address a country-level lookup answers for in the relisting
// test.
const deriveTestCoarseClientIp = "198.51.100.25"

// The cleanup of B3 on the live listing: a provider whose lookup placed it only
// in ga was listed at Centreville by an earlier run's derived row, as the
// country-level providers on Main were listed in border towns. The next run
// refuses it a city (its pings fix it no better than a hundred-odd km),
// removes the row, and lists its live connection at its country again at
// once: a connection is located only as it connects, so without the relisting
// the withdrawn city answered for the provider until it reconnected.
func TestDeriveLocationsListsAProviderAtItsGenesisWhenItsRowIsWithdrawn(t *testing.T) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(deriveTestCoarseClientIp), server.IpInfo{
		Country:          "Gabon",
		CountryCode:      "ga",
		AccuracyRadiusKm: 1000,
	})
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_PushPlaces(deriveTestPlaces)()
		places := model.CurrentPlaces()
		if places == nil {
			t.Fatal("the pushed place list is not current")
		}
		settings := deriveTestSettings()
		settings.LambdaRegion = 0
		settings.LambdaCountry = 0
		graph := newDeriveTestGraph(t, settings)
		graph.places = places
		now := server.NowUtc()
		locations := seedDeriveTestGraph(t, ctx, graph, deriveTestGraphSamples, now)
		centreville := locations[9008]

		lookup, _, err := controller.GetLocationForIp(ctx, deriveTestCoarseClientIp)
		if err != nil {
			t.Fatal(err)
		}
		// the fixture is only meaningful while the address resolves to a country
		connect.AssertEqual(t, lookup.LocationType, model.LocationTypeCountry)
		connect.AssertEqual(t, lookup.CountryCode, "ga")
		model.CreateLocation(ctx, lookup)
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
		handlerId := model.CreateNetworkClientHandler(ctx)
		connectionId, _, _, _, err := model.ConnectNetworkClient(ctx, clientId, deriveTestCoarseClientIp+":0", handlerId)
		if err != nil {
			t.Fatal(err)
		}

		// the earlier run's row, and the connection listed at it
		model.ReplaceDerivedLocations(ctx, []*model.DerivedLocation{
			deriveTestStaleRow(model.DerivedLocationNodeKindProvider, clientId, centreville, now.Add(-8*time.Hour)),
		})
		connect.AssertEqual(t, controller.SetConnectionLocation(ctx, connectionId, deriveTestCoarseClientIp), nil)
		cityLocationId, _ := deriveTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, cityLocationId, centreville.CityLocationId)

		// its pings place it near Centreville, from extenders 125 to 520 km
		// away, a few queued samples each, as addDeriveTestCoarseProvider's
		truth := deriveTestLatLon(deriveTestCity(t, places, 9008))
		pings := []*model.NetworkPing{}
		for _, extenderId := range graph.extenders {
			propagationMs := solve.DistanceKm(truth, graph.truth[deriveNodeId(model.DerivedLocationNodeKindExtender, extenderId)])/settings.KmPerMs + settings.OverheadMs
			for j := range 8 {
				pings = append(pings, &model.NetworkPing{
					PingerKind:       model.NetworkPingPingerKindProvider,
					PingerId:         clientId,
					TargetExtenderId: extenderId,
					ProbeNonce:       server.NewId().Bytes(),
					RttMs:            int(math.Ceil(propagationMs + deriveTestCoarseQueueMs/float64(j+1))),
					ProbeTime:        now,
					Cosign:           model.NetworkPingCosignCosigned,
					PingerSignature:  []byte("pinger-signature"),
					Cosignature:      []byte("cosignature"),
					CreateTime:       now,
				})
			}
		}
		connect.AssertEqual(t, model.AddNetworkPings(ctx, pings), len(pings))

		result, err := deriveLocations(ctx, places, settings, DefaultDeriveLocationsSettings(), now)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%+v", result)
		if row := model.GetDerivedLocation(ctx, model.DerivedLocationNodeKindProvider, clientId); row != nil {
			t.Fatalf("a country-level provider was published at a city: %+v", row)
		}
		connect.AssertEqual(t, result.RefusedCoarseUncertain, 1)
		connect.AssertEqual(t, result.Relisted, 1)

		// the live connection is listed at its country again, as its
		// lookup placed it, without reconnecting
		cityLocationId, countryLocationId := deriveTestConnectionLocation(t, ctx, connectionId)
		connect.AssertEqual(t, countryLocationId, lookup.CountryLocationId)
		connect.AssertEqual(t, cityLocationId, lookup.CountryLocationId)

		// the run carries the counts to the monitor's history
		run, ok := model.GetDeriveLocationsRun(ctx)
		if !ok {
			t.Fatal("the run was not recorded")
		}
		connect.AssertEqual(t, run.RefusedCoarseUncertain, 1)
		connect.AssertEqual(t, run.Relisted, 1)

		// a second run has nothing left to relist
		second, err := deriveLocations(ctx, places, settings, DefaultDeriveLocationsSettings(), now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, second.Relisted, 0)
	})
}
