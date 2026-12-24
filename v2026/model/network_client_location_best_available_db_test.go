package model

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The callers of the best-available tests, each in a documentation subnet
// the synthetic geolocation places (writeBestAvailableTestGeoDatabase).
const (
	bestAvailableTestDeCaller = "203.0.113.1:0"
	bestAvailableTestCnCaller = "203.0.113.17:0"
	bestAvailableTestUsCaller = "203.0.113.33:0"
	// the address of a hosted proxy device's and the unique-exit sweeper's
	// in-process session, which geolocation does not place
	bestAvailableTestUnplacedCaller = "0.0.0.0:0"
)

// The probe's UDP switch, as config main sets it since 2026-11-11: the list
// best available keeps on the US.
const bestAvailableTestQualityprobeYml = `schema_version: 1
country_settings:
  cn:
    udp_probes: false
  ir:
    udp_probes: false
  ru:
    udp_probes: false
  tm:
    udp_probes: false
`

// A synthetic GeoLite2 City database that places the test callers: no
// downloaded data, documentation addresses only.
func writeBestAvailableTestGeoDatabase(t testing.TB) string {
	t.Helper()
	writer, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType:            "GeoLite2-City",
		IncludeReservedNetworks: true,
		Description:             map[string]string{"en": "synthetic best-available callers"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		prefix      string
		countryCode string
	}{
		{prefix: "203.0.113.0/28", countryCode: "DE"},
		{prefix: "203.0.113.16/28", countryCode: "CN"},
		{prefix: "203.0.113.32/28", countryCode: "US"},
	} {
		_, network, err := net.ParseCIDR(row.prefix)
		if err != nil {
			t.Fatal(err)
		}
		err = writer.Insert(network, mmdbtype.Map{
			"country": mmdbtype.Map{
				"iso_code":   mmdbtype.String(row.countryCode),
				"geoname_id": mmdbtype.Uint32(1),
				"names":      mmdbtype.Map{"en": mmdbtype.String(row.countryCode)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var content bytes.Buffer
	if _, err := writer.WriteTo(&content); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "geolite2.mmdb")
	if err := os.WriteFile(path, content.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Providers in Germany (3), the US (4) and China (2), with scores exported,
// and the callers' sessions by address.
type bestAvailableTestFixture struct {
	ctx         context.Context
	deClientIds map[server.Id]bool
	usClientIds map[server.Id]bool
	cnClientIds map[server.Id]bool
}

func newBestAvailableTestFixture(t testing.TB, ctx context.Context) *bestAvailableTestFixture {
	t.Helper()
	// every location exists before the export, which writes each caller
	// country's pages
	berlin := &Location{LocationType: LocationTypeCity, City: "Berlin", Region: "Berlin", Country: "Germany", CountryCode: "de"}
	CreateLocation(ctx, berlin)
	paloAlto := &Location{LocationType: LocationTypeCity, City: "Palo Alto", Region: "California", Country: "United States", CountryCode: "us"}
	CreateLocation(ctx, paloAlto)
	shanghai := &Location{LocationType: LocationTypeCity, City: "Shanghai", Region: "Shanghai", Country: "China", CountryCode: "cn"}
	CreateLocation(ctx, shanghai)

	self := &bestAvailableTestFixture{
		ctx:         ctx,
		deClientIds: map[server.Id]bool{},
		usClientIds: map[server.Id]bool{},
		cnClientIds: map[server.Id]bool{},
	}
	handlerId := CreateNetworkClientHandler(ctx)
	providerIndex := 0
	connectProviders := func(location *Location, n int, clientIds map[server.Id]bool) {
		for range n {
			providerIndex += 1
			networkId := server.NewId()
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
			// providers connect from addresses the synthetic geolocation
			// does not place, as the other provider-search fixtures do
			connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, fmt.Sprintf("192.0.2.%d:0", providerIndex), handlerId)
			connect.AssertEqual(t, err, nil)
			SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
			err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{ArinQualityVerified: true})
			connect.AssertEqual(t, err, nil)
			AddClientReliabilityStats(ctx, networkId, clientId, [32]byte{}, server.NowUtc(), &ClientReliabilityStats{
				ConnectionEstablishedCount: 1,
				ProvideEnabledCount:        1,
				ReceiveMessageCount:        1,
				ReceiveByteCount:           1024,
				SendMessageCount:           1,
				SendByteCount:              1024,
			})
			clientIds[clientId] = true
		}
	}
	connectProviders(berlin, 3, self.deClientIds)
	connectProviders(paloAlto, 4, self.usClientIds)
	connectProviders(shanghai, 2, self.cnClientIds)

	// up to now: the hour lookback of a score an hour from now would begin at
	// this minute, and leave out a provider recorded before the minute turned
	UpdateClientReliabilityScores(ctx, server.NowUtc(), true)
	// a provider-search fixture, not a reliability history test
	allClientIds := slices.Collect(maps.Keys(self.deClientIds))
	allClientIds = append(allClientIds, slices.Collect(maps.Keys(self.usClientIds))...)
	allClientIds = append(allClientIds, slices.Collect(maps.Keys(self.cnClientIds))...)
	testing_providerReliabilityPasses(ctx, allClientIds...)
	// longer than the whole test: a score key that expires reads empty
	UpdateClientScores(ctx, 5*time.Minute, 1)
	return self
}

// The caller's session, from address.
func (self *bestAvailableTestFixture) caller(address string) *session.ClientSession {
	clientSession := session.Testing_CreateClientSession(self.ctx, session.NewByJwt(server.NewId(), server.NewId(), "caller", false, false))
	clientSession.ClientAddress = address
	return clientSession
}

// The bodies of FindProviders2 a best-available request is answered by.
const (
	bestAvailableTestLegacyMode = "legacy"
	// selector mode for an ipv4 window of either protocol, as hosted proxies
	// ask: one pool, no IPv6 need and no overflow
	bestAvailableTestSelectorAnyMode = "selector_any"
	// selector mode with every default: dualstack and dualproto, so an IPv6
	// need whose tcp pool is overflow, and the overflow step
	bestAvailableTestSelectorDefaultMode = "selector_default"
)

// A forced best-available request for exactly count providers, answered by
// the body of mode.
func bestAvailableTestForcedArgs(count int, mode string) *FindProviders2Args {
	args := &FindProviders2Args{
		Specs:        []*ProviderSpec{{BestAvailable: true}},
		Count:        count,
		ForceCount:   true,
		ForceMinimum: true,
	}
	switch mode {
	case bestAvailableTestSelectorAnyMode:
		ip := ProviderCapabilityIpIpv4
		protocol := ProviderCapabilityProtocolAny
		args.Select = &FindProviders2Select{Ip: &ip, Protocol: &protocol}
	case bestAvailableTestSelectorDefaultMode:
		args.Select = &FindProviders2Select{}
	}
	return args
}

// A Quality best-available request for exactly count providers, without
// force_minimum, answered by the body of mode.
func bestAvailableTestQualityArgs(count int, mode string) *FindProviders2Args {
	args := bestAvailableTestForcedArgs(count, mode)
	args.ForceMinimum = false
	return args
}

// The tiers of the providers FindProviders2 answers args from address, by
// client id.
func (self *bestAvailableTestFixture) tiers(t testing.TB, args *FindProviders2Args, address string) map[server.Id]int {
	t.Helper()
	result, err := FindProviders2(args, self.caller(address))
	connect.AssertEqual(t, err, nil)
	tiers := map[server.Id]int{}
	for _, provider := range result.Providers {
		tiers[provider.ClientId] = provider.Tier
	}
	connect.AssertEqual(t, len(tiers), len(result.Providers))
	return tiers
}

// How many of the answered providers are in clientIds.
func bestAvailableTestCount(tiers map[server.Id]int, clientIds map[server.Id]bool) int {
	n := 0
	for clientId := range tiers {
		if clientIds[clientId] {
			n++
		}
	}
	return n
}

// Runs check over a fixture of German, US and Chinese providers once per
// body of FindProviders2, with the synthetic geolocation and the probe's UDP
// switch configured.
func runBestAvailableTest(t *testing.T, check func(t testing.TB, fixture *bestAvailableTestFixture, mode string, fillTierOffset int)) {
	server.UseIpDbFileForTest(t, writeBestAvailableTestGeoDatabase(t))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Config.PushSimpleResource(ProviderEgressSitesResourceName, []byte(bestAvailableTestQualityprobeYml))()
		fixture := newBestAvailableTestFixture(t, ctx)
		fillTierOffset := 2 * requestEgressIndexSettings().BackfillTierOffset
		for _, mode := range []string{bestAvailableTestLegacyMode, bestAvailableTestSelectorAnyMode, bestAvailableTestSelectorDefaultMode} {
			check(t, fixture, mode, fillTierOffset)
		}
	})
}

// The root cause (android#212): best available answered every caller from
// the US. A caller in Germany, which has the providers the request asks for,
// is answered from Germany alone, at its providers' own tiers.
func TestFindProviders2BestAvailableAnswersAWellServedCallerFromItsCountry(t *testing.T) {
	runBestAvailableTest(t, func(t testing.TB, fixture *bestAvailableTestFixture, mode string, fillTierOffset int) {
		deTiers := fixture.tiers(t, bestAvailableTestForcedArgs(3, mode), bestAvailableTestDeCaller)
		connect.AssertEqual(t, len(deTiers), 3)
		connect.AssertEqual(t, bestAvailableTestCount(deTiers, fixture.deClientIds), 3)
		for _, tier := range deTiers {
			connect.AssertEqual(t, tier < fillTierOffset, true)
		}
	})
}

// A caller whose country holds fewer providers than the request asks for gets
// every one of them, and the US fills the rest, each fill provider ranked
// after every provider of the caller's country.
func TestFindProviders2BestAvailableFillsAThinCountryFromTheUs(t *testing.T) {
	runBestAvailableTest(t, func(t testing.TB, fixture *bestAvailableTestFixture, mode string, fillTierOffset int) {
		// the US providers' own tiers, as a US caller is answered
		usTiers := fixture.tiers(t, bestAvailableTestForcedArgs(4, mode), bestAvailableTestUsCaller)
		connect.AssertEqual(t, bestAvailableTestCount(usTiers, fixture.usClientIds), 4)
		deTiers := fixture.tiers(t, bestAvailableTestForcedArgs(3, mode), bestAvailableTestDeCaller)

		filledTiers := fixture.tiers(t, bestAvailableTestForcedArgs(5, mode), bestAvailableTestDeCaller)
		connect.AssertEqual(t, len(filledTiers), 5)
		connect.AssertEqual(t, bestAvailableTestCount(filledTiers, fixture.deClientIds), 3)
		connect.AssertEqual(t, bestAvailableTestCount(filledTiers, fixture.usClientIds), 2)
		for clientId, tier := range filledTiers {
			if fixture.usClientIds[clientId] {
				connect.AssertEqual(t, tier, usTiers[clientId]+fillTierOffset)
			} else {
				connect.AssertEqual(t, tier, deTiers[clientId])
			}
		}
	})
}

// China keeps the US, and so do a US caller and a caller without a country
// (the in-process session of a hosted proxy device), at the US's own tiers:
// what best available answered before.
func TestFindProviders2BestAvailableKeepsTheUsForCensoredUsAndUnknownCallers(t *testing.T) {
	runBestAvailableTest(t, func(t testing.TB, fixture *bestAvailableTestFixture, mode string, fillTierOffset int) {
		usTiers := fixture.tiers(t, bestAvailableTestForcedArgs(4, mode), bestAvailableTestUsCaller)
		for _, address := range []string{bestAvailableTestCnCaller, bestAvailableTestUsCaller, bestAvailableTestUnplacedCaller} {
			tiers := fixture.tiers(t, bestAvailableTestForcedArgs(3, mode), address)
			connect.AssertEqual(t, len(tiers), 3)
			connect.AssertEqual(t, bestAvailableTestCount(tiers, fixture.usClientIds), 3)
			for clientId, tier := range tiers {
				connect.AssertEqual(t, tier, usTiers[clientId])
			}
		}
	})
}

// The caller's country lends only its healthy providers, those that pass a
// mode's minimums: its Online fallback waits behind the US fill. The fixture's
// providers are Online members that pass no minimums, so a pick of Germany
// answers its own, at the Online band, and a German caller's best available
// leaves them to the US fill, whose Online band ranks after twice the backfill
// offset more.
func TestFindProviders2BestAvailableLeavesTheCallersOnlineFallbackToTheUsFill(t *testing.T) {
	runBestAvailableTest(t, func(t testing.TB, fixture *bestAvailableTestFixture, mode string, fillTierOffset int) {
		onlineTier := 2 * requestEgressIndexSettings().BackfillTierOffset
		de := countryCodeLocationIds()["de"]
		pick := bestAvailableTestQualityArgs(3, mode)
		pick.Specs = []*ProviderSpec{{LocationId: &de}}
		pickTiers := fixture.tiers(t, pick, bestAvailableTestDeCaller)
		connect.AssertEqual(t, len(pickTiers), 3)
		connect.AssertEqual(t, bestAvailableTestCount(pickTiers, fixture.deClientIds), 3)
		for _, tier := range pickTiers {
			connect.AssertEqual(t, tier, onlineTier)
		}

		tiers := fixture.tiers(t, bestAvailableTestQualityArgs(3, mode), bestAvailableTestDeCaller)
		connect.AssertEqual(t, len(tiers), 3)
		connect.AssertEqual(t, bestAvailableTestCount(tiers, fixture.usClientIds), 3)
		for _, tier := range tiers {
			connect.AssertEqual(t, tier, onlineTier+fillTierOffset)
		}
	})
}
