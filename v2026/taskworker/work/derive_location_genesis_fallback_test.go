package work

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
)

// B9: a provider that pinged and then left. A disconnect deletes its
// connection, and with it the lookup, within a minute, while its pings stay a
// day (§5.7), so the derivation read no genesis for it and dropped its terms:
// 22% of the nodes of the 2026-12-21 02:08Z run. The fallbacks of
// model/derive_location_genesis_fallback.go place it.

// Adds, beside the seeded graph, a provider that connects with its lookup at
// Middle (ga), pings every extender `samples` times from there and
// disconnects. With recordLookup its ping report recorded its lookup while it
// was connected, as the ingest does (controller.ExtenderPingReport).
func addDeriveTestDepartedProvider(
	t testing.TB,
	ctx context.Context,
	graph *deriveTestGraph,
	locations map[uint32]*model.Location,
	samples int,
	now time.Time,
	recordLookup bool,
) server.Id {
	t.Helper()
	middle := deriveTestCity(t, graph.places, 9002)
	location := locations[middle.GeonameId]
	clientId := server.NewId()
	model.Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
	handlerId := model.CreateNetworkClientHandler(ctx)
	connectionId, _, _, _, err := model.ConnectNetworkClient(ctx, clientId, "192.0.2.98:0", handlerId)
	if err != nil {
		t.Fatal(err)
	}
	accuracyKm := float32(25)
	if err := model.SetConnectionLocation(ctx, connectionId, location.LocationId, &model.ConnectionLocationScores{
		AccuracyKm:        &accuracyKm,
		GenesisLocationId: &location.LocationId,
	}); err != nil {
		t.Fatal(err)
	}
	pings := []*model.NetworkPing{}
	for _, extenderId := range graph.extenders {
		rttMs := deriveTestRttMs(graph.settings, deriveTestLatLon(middle), graph.truth[deriveNodeId(model.DerivedLocationNodeKindExtender, extenderId)])
		for range samples {
			pings = append(pings, &model.NetworkPing{
				PingerKind:       model.NetworkPingPingerKindProvider,
				PingerId:         clientId,
				TargetExtenderId: extenderId,
				ProbeNonce:       server.NewId().Bytes(),
				RttMs:            rttMs,
				ProbeTime:        now,
				Cosign:           model.NetworkPingCosignCosigned,
				PingerSignature:  []byte("pinger-signature"),
				Cosignature:      []byte("cosignature"),
				CreateTime:       now,
			})
		}
	}
	connect.AssertEqual(t, model.AddNetworkPings(ctx, pings), len(pings))
	if recordLookup {
		if !model.RecordPingerGenesis(ctx, clientId, now, controller.DefaultExtenderPingReportSettings().KeepTimeout()) {
			t.Fatal("the connected provider's lookup was not recorded")
		}
	}
	if err := model.DisconnectNetworkClient(ctx, connectionId); err != nil {
		t.Fatal(err)
	}
	if _, ok := model.GetConnectionGenesisLocations(ctx, []server.Id{clientId})[clientId]; ok {
		t.Fatal("the departed provider's connection still places it")
	}
	return clientId
}

// The root cause: a provider that left after its pings, with no egress probe,
// whose reliability row keeps the country it was listed in. Before B9 it had
// no genesis and its four terms were dropped; it is now solved, standing at its
// country, and no term is dropped.
func TestDeriveLocationsPlacesAProviderThatLeftAfterItsPings(t *testing.T) {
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
		now := server.NowUtc()
		locations := seedDeriveTestGraph(t, ctx, graph, deriveTestGraphSamples, now)
		departedId := addDeriveTestDepartedProvider(t, ctx, graph, locations, deriveTestGraphSamples, now, false)
		// the reliability row it left, at its listed place
		middle := locations[9002]
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO network_client_location_reliability (
					client_id,
					update_block_number,
					city_location_id,
					region_location_id,
					country_location_id
				) VALUES ($1, 1, $2, $3, $4)
				`,
				departedId,
				middle.CityLocationId,
				middle.RegionLocationId,
				middle.CountryLocationId,
			))
		})

		result, err := deriveLocations(ctx, places, settings, DefaultDeriveLocationsSettings(), now)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%+v", result)
		connect.AssertEqual(t, result.NodesSeen, 7)
		connect.AssertEqual(t, result.NodesWithoutGenesis, 0)
		connect.AssertEqual(t, result.ProviderNodes, 3)
		connect.AssertEqual(t, result.DroppedTerms, 0)
		connect.AssertEqual(t, result.LastCountryGeneses, 1)
		connect.AssertEqual(t, result.RecordedLookupGeneses, 0)
	})
}

// A provider that left after its pings, whose ping report recorded the lookup
// of its connection while it was connected, is solved from that lookup -- a
// city, with the lookup's radius -- ahead of the country its reliability row
// would give.
func TestDeriveLocationsPlacesADepartedProviderAtItsRecordedLookup(t *testing.T) {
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
		now := server.NowUtc()
		locations := seedDeriveTestGraph(t, ctx, graph, deriveTestGraphSamples, now)
		departedId := addDeriveTestDepartedProvider(t, ctx, graph, locations, deriveTestGraphSamples, now, true)

		recorded := model.GetRecordedPingerGeneses(ctx, []server.Id{departedId, server.NewId()})
		connect.AssertEqual(t, len(recorded), 1)
		connect.AssertEqual(t, *recorded[departedId].GenesisLocationId, locations[9002].LocationId)

		result, err := deriveLocations(ctx, places, settings, DefaultDeriveLocationsSettings(), now)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, result.NodesWithoutGenesis, 0)
		connect.AssertEqual(t, result.DroppedTerms, 0)
		connect.AssertEqual(t, result.RecordedLookupGeneses, 1)
		connect.AssertEqual(t, result.LastCountryGeneses, 0)
		// solved at its city, which its pings agree with: no move, nothing
		// published for it
		if row := model.GetDerivedLocation(ctx, model.DerivedLocationNodeKindProvider, departedId); row != nil {
			t.Fatalf("the departed provider was published at %+v", row)
		}
	})
}

// The departed provider's genesis, in order: the lookup its report recorded,
// anchored as its connection's was; else only the country of its reliability
// row's place, at the country's representative -- the place itself may be a
// derived one, never an anchor -- and with neither, none. Pure.
func TestDeriveDepartedProviderGenesis(t *testing.T) {
	places := loadDeriveTestPlaces(t)
	west := deriveTestCity(t, places, 9001)
	middle := deriveTestCity(t, places, 9002)
	lookup := deriveTestCityLocation(west, true)
	listed := deriveTestCityLocation(middle, true)
	gabon := &model.Location{LocationId: server.NewId(), LocationType: model.LocationTypeCountry, Country: "Gabon", CountryCode: "ga"}
	gabon.CountryLocationId = gabon.LocationId
	listed.CountryLocationId = gabon.LocationId
	resolver := deriveTestResolver(t, lookup, listed, gabon)
	accuracyKm := float32(40)

	recorded := &model.ConnectionGenesisLocation{
		CityLocationId:    lookup.LocationId,
		CountryLocationId: gabon.LocationId,
		GenesisLocationId: &lookup.LocationId,
		AccuracyKm:        &accuracyKm,
	}
	genesis, ok := resolver.departedProviderGenesis(recorded, &gabon.LocationId)
	assertDeriveGenesis(t, "recorded lookup", genesis, ok, deriveTestLatLon(west), 40, false)
	connect.AssertEqual(t, genesis.source, deriveGenesisSourceRecordedLookup)

	// the reliability row names the listed city; only its country is taken
	genesis, ok = resolver.departedProviderGenesis(nil, &listed.LocationId)
	if !ok || genesis.source != deriveGenesisSourceLastCountry || genesis.level != solve.GenesisLevelCountry ||
		!genesis.standIn || genesis.countryCode != "ga" || genesis.place != nil || genesis.region != "" {
		t.Fatalf("last country: %+v, %v", genesis, ok)
	}
	if _, ok := resolver.departedProviderGenesis(nil, nil); ok {
		t.Fatal("a provider with no fallback was placed")
	}
	missingId := server.NewId()
	if _, ok := resolver.departedProviderGenesis(nil, &missingId); ok {
		t.Fatal("a provider whose country row is gone was placed")
	}
}
