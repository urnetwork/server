package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The carrier list offers only modern supply, as every location list does
// (FP2-MODERN.md): every lookup answers only modern providers
// (network_client_location_modern_rule.go), so a carrier listed for providers
// that are not modern is one a lookup answers nothing for. A carrier is listed
// for a location only with the floor of modern providers there, and with
// their count. A provider is modern as a lookup decides one it names: before
// the post-quantum marker, by the probe's evidence of the last seven days, so
// a classical provider, one whose evidence is older and one never measured
// are not; once the marker is set, by the score export's own decision
// ({provider_modern}), whatever the evidence says.
func TestFindProviderCarriersListsOnlyModernSupply(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		t.Cleanup(clientScorePostQuantumReadyState.reset)
		ctx := context.Background()
		settings := DefaultProviderCarrierSettings()
		settings.MaxAge = time.Hour
		defer Testing_SetProviderCarrierSettings(settings)()
		now := server.NowUtc()
		places := newTestCarrierPlaces()

		addressCount := 0
		// a connected public provider in the city on the carrier, with the
		// probe's evidence, nil for none
		provider := func(carrier *ProviderEgressCarrier, evidence *ProviderModernEvidence) server.Id {
			addressCount += 1
			clientId := places.insertProvider(ctx, now, fmt.Sprintf("198.51.100.%d", addressCount), carrier, time.Minute, true, ProvideModePublic)
			if evidence != nil {
				server.Raise(RecordProviderModernEvidence(ctx, clientId, *evidence))
			}
			return clientId
		}
		// a session with resizable windows, post-quantum or classical,
		// observed age ago
		measured := func(postQuantum bool, age time.Duration) *ProviderModernEvidence {
			keyExchange := "X25519"
			if postQuantum {
				keyExchange = "X25519MLKEM768"
			}
			return &ProviderModernEvidence{
				E2eNegotiated:             true,
				KeyExchange:               keyExchange,
				PostQuantum:               postQuantum,
				WindowAdvertised:          true,
				MaxReceiveWindowByteCount: 4 * 1024 * 1024,
				ObservedAt:                now.Add(-age),
			}
		}
		cellular := &ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Cellular", Mobile: true}
		mobile := &ProviderEgressCarrier{Asn: 64497, AsnOrg: "Synthetic Mobile", Mobile: true}
		wireless := &ProviderEgressCarrier{Asn: 64498, AsnOrg: "Synthetic Wireless", Mobile: true}

		// as64496: five providers, every one classical
		cellularClientIds := []server.Id{}
		for range 5 {
			cellularClientIds = append(cellularClientIds, provider(cellular, measured(false, time.Minute)))
		}
		// as64497: five modern providers, beside a classical one, one whose
		// modern evidence is past its seven days and one never measured
		mobileModernClientIds := []server.Id{}
		for range 5 {
			mobileModernClientIds = append(mobileModernClientIds, provider(mobile, measured(true, time.Minute)))
		}
		provider(mobile, measured(false, time.Minute))
		provider(mobile, measured(true, ProviderModernEvidenceMaxAge+time.Hour))
		provider(mobile, nil)
		// as64498: seven providers, four of them modern, under the floor of
		// five modern providers
		for i := range 7 {
			provider(wireless, measured(i < 4, time.Minute))
		}

		listed := func() string {
			result, err := FindProviderCarriers(&FindProviderCarriersArgs{LocationId: &places.city}, &session.ClientSession{Ctx: ctx})
			connect.AssertEqual(t, err, nil)
			carrierTexts := []string{}
			for _, carrier := range result.Carriers {
				carrierTexts = append(carrierTexts, fmt.Sprintf("%s %q %d", carrier.CarrierId, carrier.Name, carrier.ProviderCount))
			}
			return strings.Join(carrierTexts, ", ")
		}

		// before the post-quantum marker, the probe's evidence decides
		connect.AssertEqual(t, listed(), `as64497 "Synthetic Mobile" 5`)

		// once the marker is set, the score export's own decision: every
		// as64496 provider is a member of {provider_modern}, whatever its
		// evidence, and only three of as64497's are
		capabilities := map[server.Id]*clientScoreCapability{}
		ipFamilies := map[server.Id]uint8{}
		for _, clientId := range append(slices.Clone(cellularClientIds), mobileModernClientIds[:3]...) {
			capabilities[clientId] = &clientScoreCapability{
				postQuantumModern:           true,
				postQuantumModernValidUntil: now.Add(time.Hour),
			}
			ipFamilies[clientId] = ClientScoreIpFamilyV4
		}
		if err := publishProviderCapabilitySets(ctx, capabilities, ipFamilies, time.Hour); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, ClientScorePostQuantumReadyKey, "1", time.Hour).Err())
		})
		clientScorePostQuantumReadyState.reset()
		providerCarrierListings.reset()
		connect.AssertEqual(t, listed(), `as64496 "Synthetic Cellular" 5`)
	})
}
