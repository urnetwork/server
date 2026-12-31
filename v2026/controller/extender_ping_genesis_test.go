package controller

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// B9: a provider's report records the lookup of its live connection beside
// its pings (model.RecordPingerGenesis), which outlives the connection: after
// the provider disconnects, and its connection's location is gone, the
// derivation still has the lookup its pings were measured from. A provider
// with no connection records nothing.
func TestExtenderPingReportRecordsTheProvidersLookup(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		target := newTestPingExtender(t, ctx, server.NewId())

		// with no connection: the report is stored, and no lookup recorded
		unconnected, unconnectedAttestor := newTestPingProvider(t, ctx)
		attestation := newTestPingAttestation(t, unconnectedAttestor, target.extender.PublicKey, 37, testPingNowMs())
		result, err := ExtenderPingReport(&ExtenderPingReportArgs{
			Pings: []*ExtenderPingArgs{testPingArgs(attestation, connect.ExtenderPingCosigned, target.cosign(t, attestation))},
		}, unconnected)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Accepted, 1)
		connect.AssertEqual(t, len(model.GetRecordedPingerGeneses(ctx, []server.Id{*unconnected.ByJwt.ClientId})), 0)

		// connected at a looked-up city
		clientSession, attestor := newTestPingProvider(t, ctx)
		clientId := *clientSession.ByJwt.ClientId
		city := &model.Location{
			LocationType: model.LocationTypeCity,
			City:         "Testville",
			Region:       "Test Region",
			Country:      "Testland",
			CountryCode:  "tl",
			Latitude:     10,
			Longitude:    20,
		}
		model.CreateLocation(ctx, city)
		handlerId := model.CreateNetworkClientHandler(ctx)
		connectionId, _, _, _, err := model.ConnectNetworkClient(ctx, clientId, "192.0.2.97:0", handlerId)
		if err != nil {
			t.Fatal(err)
		}
		accuracyKm := float32(20)
		if err := model.SetConnectionLocation(ctx, connectionId, city.LocationId, &model.ConnectionLocationScores{
			AccuracyKm:        &accuracyKm,
			GenesisLocationId: &city.LocationId,
		}); err != nil {
			t.Fatal(err)
		}
		attestation = newTestPingAttestation(t, attestor, target.extender.PublicKey, 41, testPingNowMs())
		result, err = ExtenderPingReport(&ExtenderPingReportArgs{
			Pings: []*ExtenderPingArgs{testPingArgs(attestation, connect.ExtenderPingCosigned, target.cosign(t, attestation))},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Accepted, 1)

		if err := model.DisconnectNetworkClient(ctx, connectionId); err != nil {
			t.Fatal(err)
		}
		recorded, ok := model.GetRecordedPingerGeneses(ctx, []server.Id{clientId})[clientId]
		if !ok {
			t.Fatal("the report recorded no lookup")
		}
		connect.AssertEqual(t, *recorded.GenesisLocationId, city.LocationId)
		connect.AssertEqual(t, recorded.CityLocationId, city.CityLocationId)
		connect.AssertEqual(t, *recorded.AccuracyKm, accuracyKm)
	})
}
