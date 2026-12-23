package model

import (
	"context"
	"maps"
	"net/netip"
	"slices"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The composed path: the best-available fixture's providers exported and
// answered by FindProviders2, three of the four US providers probed on one
// mobile carrier and measured modern, the providers the listing counts, and
// the fourth on a fixed network. In both modes, a carrier-filtered request
// answers the carrier's providers only and echoes the carrier; a carrier with
// fewer providers than the floor answers none; a provider named by client id
// is answered without the filter; and the listing lists the carrier for the
// US, for a US caller's best available, and for no German caller.
func TestFindProviders2CarrierAnswersOnlyTheCarriersDiscoveredProviders(t *testing.T) {
	server.UseIpDbFileForTest(t, writeBestAvailableTestGeoDatabase(t))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		settings := DefaultProviderCarrierSettings()
		settings.MinListedProviders = 3
		defer Testing_SetProviderCarrierSettings(settings)()
		fixture := newBestAvailableTestFixture(t, ctx)

		usLocationId := countryCodeLocationIds()["us"]
		usClientIds := slices.SortedFunc(maps.Keys(fixture.usClientIds), func(a, b server.Id) int {
			return a.Cmp(b)
		})
		connect.AssertEqual(t, len(usClientIds), 4)
		now := server.NowUtc()
		for i, clientId := range usClientIds {
			carrier := &ProviderEgressCarrier{Asn: 64496, AsnOrg: "Synthetic Mobile", Mobile: true}
			if i == 3 {
				carrier = &ProviderEgressCarrier{Asn: 64497, AsnOrg: "Synthetic Fixed", Mobile: false}
			}
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  usLocationId,
				CountryCode: "us",
				ObservedAt:  now,
			})
			SetProviderEgressKeyClassAndCarrier(ctx, clientId, netip.AddrFrom4([4]byte{198, 51, 100, byte(70 + i)}), ProviderEgressClassResidential, 1_764_000_000, carrier, now)
			if carrier.Mobile {
				// modern by the probe's evidence: the listing counts only the
				// providers a lookup answers (FP2-MODERN.md)
				server.Raise(RecordProviderModernEvidence(ctx, clientId, ProviderModernEvidence{
					E2eNegotiated:             true,
					KeyExchange:               "X25519MLKEM768",
					PostQuantum:               true,
					WindowAdvertised:          true,
					MaxReceiveWindowByteCount: 4 * 1024 * 1024,
					ObservedAt:                now,
				}))
			}
		}
		mobileClientIds := map[server.Id]bool{usClientIds[0]: true, usClientIds[1]: true, usClientIds[2]: true}
		fixedClientId := usClientIds[3]

		answer := func(args *FindProviders2Args) (map[server.Id]bool, string) {
			result, err := FindProviders2(args, fixture.caller(bestAvailableTestUsCaller))
			connect.AssertEqual(t, err, nil)
			clientIds := map[server.Id]bool{}
			for _, provider := range result.Providers {
				clientIds[provider.ClientId] = true
			}
			connect.AssertEqual(t, len(clientIds), len(result.Providers))
			return clientIds, result.Carrier
		}
		for _, mode := range []string{bestAvailableTestLegacyMode, bestAvailableTestSelectorAnyMode, bestAvailableTestSelectorDefaultMode} {
			us := func() *FindProviders2Args {
				args := bestAvailableTestForcedArgs(4, mode)
				args.Specs = []*ProviderSpec{{LocationId: &usLocationId}}
				return args
			}

			args := us()
			clientIds, echo := answer(args)
			connect.AssertEqual(t, clientIds, fixture.usClientIds)
			connect.AssertEqual(t, echo, "")

			args = us()
			args.Carrier = "as64496"
			clientIds, echo = answer(args)
			connect.AssertEqual(t, clientIds, mobileClientIds)
			connect.AssertEqual(t, echo, "as64496")

			// the fixed network is never a mobile carrier's, and a carrier
			// listed nowhere matches no provider
			for _, carrier := range []string{"as64497", "as64498"} {
				args = us()
				args.Carrier = carrier
				clientIds, echo = answer(args)
				connect.AssertEqual(t, clientIds, map[server.Id]bool{})
				connect.AssertEqual(t, echo, carrier)
			}

			// a named provider is answered without the filter
			args = us()
			args.Carrier = "as64496"
			args.Specs = append(args.Specs, &ProviderSpec{ClientId: &fixedClientId})
			clientIds, _ = answer(args)
			want := maps.Clone(mobileClientIds)
			want[fixedClientId] = true
			connect.AssertEqual(t, clientIds, want)
		}

		listed := []*ProviderCarrier{{CarrierId: "as64496", Name: "Synthetic Mobile", ProviderCount: 3}}
		result, err := FindProviderCarriers(&FindProviderCarriersArgs{LocationId: &usLocationId}, fixture.caller(bestAvailableTestDeCaller))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Carriers, listed)
		result, err = FindProviderCarriers(&FindProviderCarriersArgs{}, fixture.caller(bestAvailableTestUsCaller))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Carriers, listed)
		// a German caller's best available draws from Germany, which has no
		// mobile carrier
		result, err = FindProviderCarriers(&FindProviderCarriersArgs{}, fixture.caller(bestAvailableTestDeCaller))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Carriers, []*ProviderCarrier{})
	})
}
