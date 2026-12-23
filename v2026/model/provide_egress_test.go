package model

import (
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A provide that removes the client's Public key deletes its probed egress
// row in the same transaction (owner 2026-12-12: the row deleted when
// providing stops). A provide that keeps the Public key, or that only adds
// keys, leaves it. Before, the row stayed until its retention, 28 days.
func TestProvideThatDropsThePublicKeyDeletesTheProbedEgress(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		location := &Location{LocationType: LocationTypeCountry, Country: "Australia", CountryCode: "au"}
		CreateLocation(ctx, location)
		provider := func() server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "synthetic provider", "synthetic")
			SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: []byte("public-secret")})
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  location.LocationId,
				CountryCode: "au",
				ObservedAt:  server.NowUtc(),
			})
			return clientId
		}

		stops := provider()
		keeps := provider()
		SetProvide(ctx, stops, map[ProvideMode][]byte{ProvideModeNetwork: []byte("network-secret")})
		SetProvide(ctx, keeps, map[ProvideMode][]byte{
			ProvideModePublic:  []byte("public-secret"),
			ProvideModeNetwork: []byte("network-secret"),
		})
		if egress := GetProviderEgressLocation(ctx, stops); egress != nil {
			t.Fatalf("a provider that stopped providing publicly keeps its probed egress: %+v", egress)
		}
		if egress := GetProviderEgressLocation(ctx, keeps); egress == nil {
			t.Fatal("a provider that still provides publicly lost its probed egress")
		}

		// and one that stops providing altogether
		SetProvide(ctx, keeps, map[ProvideMode][]byte{})
		if egress := GetProviderEgressLocation(ctx, keeps); egress != nil {
			t.Fatalf("a provider that stopped providing keeps its probed egress: %+v", egress)
		}
	})
}
