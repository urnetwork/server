package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"math"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Extender proximity (connect/DESIGNNOTES4.md): the hint, and the latency
// report against the real key store and the real signature check. The latency
// report is the ingest the ping report supersedes (connect/GEOMAP.md D14); it
// is kept, and tested, for the one release extenders on the previous binary
// still post to it.

// The hint reads no database: the address the request arrived from, placed by
// GeoLite2 and mapped to its continent the way the geo dns maps it. It is the
// same answer the record's continent tag gives (SignExtenderRecord).
func TestExtenderHintPlacesTheCallerAddress(t *testing.T) {
	requireGeoLite2Database(t)
	// a portable fixture places loopback
	server.UseNoIpOverridesForTest(t)

	ctx := context.Background()

	// an address of MaxMind's published test data, which the deployed
	// GeoLite2 build places in the United States
	clientSession := session.NewLocalClientSession(ctx, net.JoinHostPort("67.43.156.1", "443"), nil)
	defer clientSession.Cancel()
	result, err := ExtenderHint(clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.ContinentCode, "NA")
	ipInfo, err := server.GetIpInfoFromString("67.43.156.1")
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.ContinentCode, model.ContinentCodeForCountry(ipInfo.CountryCode))
	// and its country, which picks the client's spoof list
	connect.AssertEqual(t, result.CountryCode, "us")
	connect.AssertEqual(t, result.CountryCode, ipInfo.CountryCode)
	// and its point, rounded as the hint carries it (connect/EXTENDER.md E8)
	connect.AssertEqual(t, result.Coordinates, extenderHintCoordinates(ipInfo.Latitude, ipInfo.Longitude))

	// an ipv6 address is placed the same way (MaxMind test data as well)
	clientSession.ClientAddress = net.JoinHostPort("2a02:ec80::1", "443")
	result, err = ExtenderHint(clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.ContinentCode, "NA")
	connect.AssertEqual(t, result.CountryCode, "us")

	// loopback is nowhere, and nowhere is an empty hint, not an error
	clientSession.ClientAddress = net.JoinHostPort("127.0.0.1", "443")
	result, err = ExtenderHint(clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.ContinentCode, "")
	connect.AssertEqual(t, result.CountryCode, "")

	// as is an address that cannot be read
	clientSession.ClientAddress = ""
	result, err = ExtenderHint(clientSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.ContinentCode, "")
	connect.AssertEqual(t, result.CountryCode, "")
}

// The hint of a placed address is filled from its location alone: the
// continent its country maps to, and the country itself in the lower case
// form every location the api returns carries, which is what a client names
// its country spoof list by (connect SpoofDomainsForCountry). No address and
// no database is involved.
func TestExtenderHintForLocationFillsTheCountry(t *testing.T) {
	cases := []struct {
		countryCode   string
		continentCode string
		hintCountry   string
	}{
		{countryCode: "ru", continentCode: "EU", hintCountry: "ru"},
		{countryCode: "us", continentCode: "NA", hintCountry: "us"},
		{countryCode: " KZ ", continentCode: "AS", hintCountry: "kz"},
		{countryCode: "", continentCode: "", hintCountry: ""},
	}
	for _, c := range cases {
		result := extenderHintForLocation(&model.Location{
			LocationType: model.LocationTypeCountry,
			Country:      "Somewhere",
			CountryCode:  c.countryCode,
		}, nil)
		connect.AssertEqual(t, result.ContinentCode, c.continentCode)
		connect.AssertEqual(t, result.CountryCode, c.hintCountry)
	}

	// no location is no hint
	result := extenderHintForLocation(nil, nil)
	connect.AssertEqual(t, *result, ExtenderHintResult{})

	// the wire names are the connect client's contract
	resultJson, err := json.Marshal(extenderHintForLocation(&model.Location{CountryCode: "ru"}, nil))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, string(resultJson), `{"continent_code":"EU","country_code":"ru"}`)
}

// The hint carries the two points of the client's extender path weight
// (connect/EXTENDER.md E8): the caller's, with its country only, and the
// platform's, with or without a placed caller. Each is rounded to 0.01 degree
// and omitted when there is none: (0, 0) is how GeoLite2 and the host
// settings leave a point they do not have. No address and no database is
// involved.
func TestExtenderHintForLocationFillsThePoints(t *testing.T) {
	platform := extenderHintCoordinates(37.5049, -121.9951)
	connect.AssertEqual(t, *platform, connect.LocationCoordinates{Lat: 37.5, Lon: -122})

	result := extenderHintForLocation(&model.Location{
		LocationType: model.LocationTypeCity,
		City:         "Somewhere",
		CountryCode:  "ru",
		Latitude:     43.1164,
		Longitude:    131.8836,
	}, platform)
	connect.AssertEqual(t, result.CountryCode, "ru")
	connect.AssertEqual(t, *result.Coordinates, connect.LocationCoordinates{Lat: 43.12, Lon: 131.88})
	connect.AssertEqual(t, *result.PlatformCoordinates, connect.LocationCoordinates{Lat: 37.5, Lon: -122})

	// the wire names are the connect client's contract
	resultJson, err := json.Marshal(result)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(
		t,
		string(resultJson),
		`{"continent_code":"EU","country_code":"ru","coordinates":{"lat":43.12,"lon":131.88},"platform_coordinates":{"lat":37.5,"lon":-122}}`,
	)
	// and the client reads them as its own hint
	clientResult := &connect.ExtenderHintResult{}
	connect.AssertEqual(t, json.Unmarshal(resultJson, clientResult), nil)
	connect.AssertEqual(t, *clientResult.Coordinates, *result.Coordinates)
	connect.AssertEqual(t, *clientResult.PlatformCoordinates, *result.PlatformCoordinates)

	// a location with no point, or with no country, carries no caller point
	result = extenderHintForLocation(&model.Location{CountryCode: "ru"}, platform)
	connect.AssertEqual(t, result.Coordinates == nil, true)
	result = extenderHintForLocation(&model.Location{Latitude: 43.1164, Longitude: 131.8836}, platform)
	connect.AssertEqual(t, result.Coordinates == nil, true)

	// an address placed nowhere still learns where the platform is
	result = extenderHintForLocation(nil, platform)
	connect.AssertEqual(t, *result, ExtenderHintResult{PlatformCoordinates: platform})

	// no point, and what is not a wgs84 point, is none
	for _, point := range [][2]float64{{0, 0}, {90.5, 0}, {0, -180.5}, {math.NaN(), 10}} {
		connect.AssertEqual(t, extenderHintCoordinates(point[0], point[1]) == nil, true)
	}
	// a point on the equator or the prime meridian alone is a point
	connect.AssertEqual(t, *extenderHintCoordinates(0, 10.004), connect.LocationCoordinates{Lat: 0, Lon: 10})
}

// A provider with a registered client key, and the attestor its probes sign
// with.
func newTestLatencyProvider(t testing.TB, ctx context.Context) (server.Id, *connect.ExtenderProbeAttestor) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientId := server.NewId()
	model.SetClientPublicKey(ctx, clientId, publicKey)
	return clientId, &connect.ExtenderProbeAttestor{
		ClientId: connect.Id(clientId),
		Sign: func(data []byte) []byte {
			return ed25519.Sign(privateKey, data)
		},
	}
}

// An active extender owned by `clientId`, with a fresh identity key.
func newTestLatencyExtender(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id) *model.NetworkExtender {
	t.Helper()
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := connect.ExtenderPublicKeyFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	extender := &model.NetworkExtender{
		ExtenderId:  server.NewId(),
		NetworkId:   networkId,
		ClientId:    clientId,
		PublicKey:   publicKey,
		CreateTime:  server.NowUtc(),
		TcpPort:     443,
		UdpPort:     443,
		DnsPort:     connect.ExtenderDnsPort,
		DnsTld:      connect.DefaultExtenderDnsTld,
		CountryCode: "us",
		Active:      true,
	}
	model.Testing_CreateNetworkExtender(ctx, extender, nil)
	return extender
}

// A signed attestation of the provider against the extender, as the report
// carries it.
func newTestLatencyAttestation(
	t testing.TB,
	attestor *connect.ExtenderProbeAttestor,
	extender *model.NetworkExtender,
	rttMs uint32,
) (*protocol.ExtenderProbeAttestation, *ExtenderLatencyAttestationArgs) {
	t.Helper()
	return newTestLatencyAttestationAt(t, attestor, extender, rttMs, uint64(server.NowUtc().UnixMilli()))
}

// The same, signed with the given timestamp.
func newTestLatencyAttestationAt(
	t testing.TB,
	attestor *connect.ExtenderProbeAttestor,
	extender *model.NetworkExtender,
	rttMs uint32,
	timestampMs uint64,
) (*protocol.ExtenderProbeAttestation, *ExtenderLatencyAttestationArgs) {
	t.Helper()
	nonce, err := connect.NewExtenderProbeNonce()
	if err != nil {
		t.Fatal(err)
	}
	attestation := &protocol.ExtenderProbeAttestation{
		ProbeClientId:     attestor.ClientId.Bytes(),
		ExtenderPublicKey: extender.PublicKey,
		ProbeNonce:        nonce,
		RttMs:             rttMs,
		TimestampMs:       timestampMs,
	}
	if err := connect.SignExtenderProbeAttestation(attestor, attestation); err != nil {
		t.Fatal(err)
	}
	return attestation, testLatencyAttestationArgs(attestation)
}

// The json the previous extender binary posts: a provider claim is a provider
// ping, so the transport of the ping report encodes it field for field.
func testLatencyAttestationArgs(attestation *protocol.ExtenderProbeAttestation) *ExtenderLatencyAttestationArgs {
	transport := connect.ExtenderPingReportFromProto(attestation, connect.ExtenderPingUnknown, nil)
	return &ExtenderLatencyAttestationArgs{
		ClientId:             transport.PingerClientId,
		ExtenderPublicKeyHex: transport.TargetExtenderPublicKeyHex,
		ProbeNonce:           transport.ProbeNonce,
		RttMs:                transport.RttMs,
		TimestampMs:          transport.TimestampMs,
		Signature:            transport.Signature,
	}
}

// A verified attestation is stored as the provider signed it, a replay is not
// a second sample, and the rows stay apart from the pinger-reported ones
// until the sweep removes them.
func TestExtenderLatencyReportStoresWhatVerifies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientSession := newTestExtenderSession(t, ctx, net.JoinHostPort("127.0.0.1", "443"))
		extender := newTestLatencyExtender(t, ctx, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId)
		providerClientId, attestor := newTestLatencyProvider(t, ctx)

		attestation, attestationArgs := newTestLatencyAttestation(t, attestor, extender, 37)
		result, err := ExtenderLatencyReport(&ExtenderLatencyReportArgs{
			Attestations: []*ExtenderLatencyAttestationArgs{attestationArgs},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error, "")
		connect.AssertEqual(t, result.Accepted, 1)
		connect.AssertEqual(t, result.Rejected, 0)

		stored := model.GetNetworkExtenderLatencies(ctx, extender.ExtenderId, time.Time{})
		connect.AssertEqual(t, len(stored), 1)
		connect.AssertEqual(t, stored[0].ClientId, providerClientId)
		connect.AssertEqual(t, stored[0].RttMs, 37)
		connect.AssertEqual(t, stored[0].ProbeTime.UnixMilli(), int64(attestation.TimestampMs))
		if len(stored[0].ProbeNonce) != connect.ExtenderProbeNonceByteCount {
			t.Fatalf("stored nonce is %d bytes", len(stored[0].ProbeNonce))
		}

		// a replay of the same attestation is not a second sample
		result, err = ExtenderLatencyReport(&ExtenderLatencyReportArgs{
			Attestations: []*ExtenderLatencyAttestationArgs{attestationArgs},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Accepted, 0)
		connect.AssertEqual(t, result.Rejected, 1)
		connect.AssertEqual(t, len(model.GetNetworkExtenderLatencies(ctx, extender.ExtenderId, time.Time{})), 1)

		// a fresh one is
		_, secondArgs := newTestLatencyAttestation(t, attestor, extender, 41)
		result, err = ExtenderLatencyReport(&ExtenderLatencyReportArgs{
			Attestations: []*ExtenderLatencyAttestationArgs{secondArgs},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Accepted, 1)
		connect.AssertEqual(t, len(model.GetNetworkExtenderLatencies(ctx, extender.ExtenderId, time.Time{})), 2)

		// the target-reported rows are kept apart from the pinger-reported
		// ones: the dashboard counts the network_ping tallies, and the solver
		// reads these as unknown-verdict rows until the retention drains
		// them (D14)
		connect.AssertEqual(t, model.CountExtenderPings(ctx, server.NowUtc()).Pings24h, int64(0))
		connect.AssertEqual(t, len(model.GetNetworkPings(ctx, extender.ExtenderId, time.Time{})), 0)

		// the sweep removes what is older than its cut
		connect.AssertEqual(t, model.RemoveOldNetworkExtenderLatencies(ctx, server.NowUtc().Add(-time.Hour)), 0)
		connect.AssertEqual(t, model.RemoveOldNetworkExtenderLatencies(ctx, server.NowUtc().Add(time.Hour)), 2)
		connect.AssertEqual(t, len(model.GetNetworkExtenderLatencies(ctx, extender.ExtenderId, time.Time{})), 0)
	})
}

// Every way a claim can fail the operator's check, each counted and none
// stored: the extender cannot change what the provider signed, cannot invent
// a provider, cannot report for an extender it does not run, and cannot
// attest to itself.
func TestExtenderLatencyReportRejectsWhatDoesNotVerify(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientSession := newTestExtenderSession(t, ctx, net.JoinHostPort("127.0.0.1", "443"))
		extender := newTestLatencyExtender(t, ctx, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId)
		_, attestor := newTestLatencyProvider(t, ctx)

		// another client's extender
		otherSession := newTestExtenderSession(t, ctx, net.JoinHostPort("127.0.0.1", "443"))
		otherExtender := newTestLatencyExtender(t, ctx, otherSession.ByJwt.NetworkId, *otherSession.ByJwt.ClientId)
		// a provider with no registered key
		_, unregisteredPrivateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		unregisteredAttestor := &connect.ExtenderProbeAttestor{
			ClientId: connect.NewId(),
			Sign: func(data []byte) []byte {
				return ed25519.Sign(unregisteredPrivateKey, data)
			},
		}
		// the extender's own client, with a registered key
		_, extenderPrivateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		model.SetClientPublicKey(ctx, extender.ClientId, extenderPrivateKey.Public().(ed25519.PublicKey))
		selfAttestor := &connect.ExtenderProbeAttestor{
			ClientId: connect.Id(extender.ClientId),
			Sign: func(data []byte) []byte {
				return ed25519.Sign(extenderPrivateKey, data)
			},
		}

		cases := map[string]func() *ExtenderLatencyAttestationArgs{
			"altered rtt": func() *ExtenderLatencyAttestationArgs {
				attestation, _ := newTestLatencyAttestation(t, attestor, extender, 100)
				attestation.RttMs = 1
				return testLatencyAttestationArgs(attestation)
			},
			"altered timestamp": func() *ExtenderLatencyAttestationArgs {
				attestation, _ := newTestLatencyAttestation(t, attestor, extender, 100)
				attestation.TimestampMs += 1
				return testLatencyAttestationArgs(attestation)
			},
			"no signature": func() *ExtenderLatencyAttestationArgs {
				attestation, _ := newTestLatencyAttestation(t, attestor, extender, 100)
				attestation.Signature = nil
				return testLatencyAttestationArgs(attestation)
			},
			"unregistered provider": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestation(t, unregisteredAttestor, extender, 100)
				return args
			},
			"unknown extender": func() *ExtenderLatencyAttestationArgs {
				unknown := &model.NetworkExtender{PublicKey: []byte(extender.PublicKey)}
				unknown.PublicKey = append([]byte(nil), extender.PublicKey...)
				unknown.PublicKey[0] ^= 1
				_, args := newTestLatencyAttestation(t, attestor, unknown, 100)
				return args
			},
			"another client's extender": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestation(t, attestor, otherExtender, 100)
				return args
			},
			"self attestation": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestation(t, selfAttestor, extender, 100)
				return args
			},
			"unreadable client id": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestation(t, attestor, extender, 100)
				args.ClientId = "not-an-id"
				return args
			},
			"unreadable nonce": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestation(t, attestor, extender, 100)
				args.ProbeNonce = "!"
				return args
			},
			// signed by the provider, so it verifies, but no round trip is
			// this long and the column could not hold it: rejected rather
			// than failing the report
			"unstorable rtt": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestation(t, attestor, extender, math.MaxUint32)
				return args
			},
			"a timestamp two days old": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestationAt(t, attestor, extender, 100, uint64(server.NowUtc().Add(-48*time.Hour).UnixMilli()))
				return args
			},
			"a timestamp far in the future": func() *ExtenderLatencyAttestationArgs {
				_, args := newTestLatencyAttestationAt(t, attestor, extender, 100, math.MaxUint64)
				return args
			},
		}
		for name, build := range cases {
			result, err := ExtenderLatencyReport(&ExtenderLatencyReportArgs{
				Attestations: []*ExtenderLatencyAttestationArgs{build()},
			}, clientSession)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if result.Error != "" || result.Accepted != 0 || result.Rejected != 1 {
				t.Fatalf("%s: accepted=%d rejected=%d error=%q", name, result.Accepted, result.Rejected, result.Error)
			}
		}
		connect.AssertEqual(t, len(model.GetNetworkExtenderLatencies(ctx, extender.ExtenderId, time.Time{})), 0)
		connect.AssertEqual(t, len(model.GetNetworkExtenderLatencies(ctx, otherExtender.ExtenderId, time.Time{})), 0)

		// a mixed report stores what verifies and counts the rest
		_, good := newTestLatencyAttestation(t, attestor, extender, 55)
		result, err := ExtenderLatencyReport(&ExtenderLatencyReportArgs{
			Attestations: []*ExtenderLatencyAttestationArgs{cases["altered rtt"](), good, nil},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Accepted, 1)
		connect.AssertEqual(t, result.Rejected, 2)
	})
}

// An empty report does nothing, an oversized one is refused whole, and the
// rate limit holds the caller after its budget.
func TestExtenderLatencyReportBounds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := newTestExtenderSession(t, ctx, net.JoinHostPort("127.0.0.1", "443"))

		// an empty report is fine and does nothing
		result, err := ExtenderLatencyReport(&ExtenderLatencyReportArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error, "")
		connect.AssertEqual(t, result.Accepted, 0)

		// too many is refused whole
		settings := DefaultExtenderLatencyReportSettings()
		attestations := make([]*ExtenderLatencyAttestationArgs, settings.MaxCount+1)
		for i := range attestations {
			attestations[i] = &ExtenderLatencyAttestationArgs{}
		}
		result, err = ExtenderLatencyReport(&ExtenderLatencyReportArgs{Attestations: attestations}, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error == "" {
			t.Fatal("an oversized report was not refused")
		}

		// the rate limit holds the caller after its budget
		for i := 0; i < settings.RateLimit; i += 1 {
			result, err = ExtenderLatencyReport(&ExtenderLatencyReportArgs{
				Attestations: []*ExtenderLatencyAttestationArgs{{}},
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Error, "")
		}
		result, err = ExtenderLatencyReport(&ExtenderLatencyReportArgs{
			Attestations: []*ExtenderLatencyAttestationArgs{{}},
		}, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error == "" {
			t.Fatal("the rate limit did not hold")
		}
	})
}
