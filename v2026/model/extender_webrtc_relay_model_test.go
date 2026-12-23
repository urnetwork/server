package model

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The webrtc carrier's signaling relay keys (connect/EXTENDER.md S8,
// extender_webrtc_relay_model.go), and the first-contact rule that keeps an
// extender accepted on webrtc alone out of what a client reaches the operator
// by.

// Root cause: every exchange process found its residents' offers by matching
// a `{*}w_offer` pattern against the keyspace notification of every set on
// Main. Observable: an offer's wake goes to the one channel of the exchange
// process its client's resident registration names, and carries the client
// id alone.
func TestExtenderWebRtcOfferWakesNameTheResidentsProcess(t *testing.T) {
	clientId := server.NewId()
	resident := &NetworkClientResident{
		ClientId:        clientId,
		ResidentHost:    "edge-0",
		ResidentService: "connect",
		ResidentBlock:   "g3",
	}
	connect.AssertEqual(t, ExtenderWebRtcOfferChannelForResident(resident), "extender_webrtc_offer_edge-0_connect_g3")
	connect.AssertEqual(t, ExtenderWebRtcOfferChannel("edge-0", "connect", "g4") == ExtenderWebRtcOfferChannelForResident(resident), false)
	if parsed, ok := ParseExtenderWebRtcOfferWake(clientId.String()); !ok || parsed != clientId {
		t.Fatalf("wake parsed to %s %t", parsed, ok)
	}
	for _, payload := range []string{"", "not-an-id", extenderWebRtcOfferKey(clientId)} {
		if _, ok := ParseExtenderWebRtcOfferWake(payload); ok {
			t.Fatalf("the wake %q parsed", payload)
		}
	}
	// both keys of a client share its slot
	connect.AssertEqual(t, extenderWebRtcOfferKey(clientId)[:38], extenderWebRtcAnswerKey(clientId, server.NewId())[:38])
}

// A client's pending offers are bounded at the add, carry their ttl, and are
// taken once each; an offer its prober gave up on is removed.
func TestExtenderWebRtcOffersAreBoundedAndTakenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientId := server.NewId()
		newOffer := func() *ExtenderWebRtcOffer {
			return &ExtenderWebRtcOffer{
				RequestId:    server.NewId(),
				ExpireTimeMs: server.NowUtc().Add(5 * time.Second).UnixMilli(),
				Offer:        `{"type":"offer","sdp":"v=0"}`,
			}
		}
		first := newOffer()
		second := newOffer()
		firstMember, added := AddExtenderWebRtcOffer(ctx, clientId, first, 2, 30*time.Second)
		connect.AssertEqual(t, added, true)
		_, added = AddExtenderWebRtcOffer(ctx, clientId, second, 2, 30*time.Second)
		connect.AssertEqual(t, added, true)
		// a third finds the bound
		if _, added := AddExtenderWebRtcOffer(ctx, clientId, newOffer(), 2, 30*time.Second); added {
			t.Fatal("an offer past the pending bound was added")
		}
		var ttl time.Duration
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			ttl, err = r.PTTL(ctx, extenderWebRtcOfferKey(clientId)).Result()
			server.Raise(err)
		})
		if ttl <= 0 || 30*time.Second < ttl {
			t.Fatalf("offers ttl %s, want (0, 30s]", ttl)
		}

		// a probe that gave up takes its offer back
		RemoveExtenderWebRtcOffer(ctx, clientId, firstMember)
		taken := TakeExtenderWebRtcOffers(ctx, clientId, 16)
		if len(taken) != 1 || taken[0].RequestId != second.RequestId || taken[0].ExpireTimeMs != second.ExpireTimeMs || taken[0].Offer != second.Offer {
			t.Fatalf("taken = %+v, want the second offer alone", taken)
		}
		if again := TakeExtenderWebRtcOffers(ctx, clientId, 16); len(again) != 0 {
			t.Fatalf("a second take found %d", len(again))
		}
		// another client's set is its own
		AddExtenderWebRtcOffer(ctx, clientId, newOffer(), 2, 30*time.Second)
		if other := TakeExtenderWebRtcOffers(ctx, server.NewId(), 16); len(other) != 0 {
			t.Fatalf("another client took %d offers", len(other))
		}
		if limited := TakeExtenderWebRtcOffers(ctx, clientId, 0); len(limited) != 0 {
			t.Fatal("a take of none took an offer")
		}
	})
}

// An answer is waited for once, under its request id, and expires with its
// ttl; a wait with no answer ends at its timeout.
func TestExtenderWebRtcAnswerIsTakenByItsProber(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientId := server.NewId()
		requestId := server.NewId()
		PutExtenderWebRtcAnswer(ctx, clientId, requestId, &ExtenderWebRtcAnswer{
			Answer: `{"type":"answer","sdp":"v=0"}`,
		}, 30*time.Second)
		var ttl time.Duration
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			ttl, err = r.PTTL(ctx, extenderWebRtcAnswerKey(clientId, requestId)).Result()
			server.Raise(err)
		})
		if ttl <= 0 || 30*time.Second < ttl {
			t.Fatalf("answer ttl %s, want (0, 30s]", ttl)
		}
		// another request's wait does not take it
		if _, ok := WaitExtenderWebRtcAnswer(ctx, clientId, server.NewId(), time.Second); ok {
			t.Fatal("another request took the answer")
		}
		answer, ok := WaitExtenderWebRtcAnswer(ctx, clientId, requestId, time.Second)
		if !ok || answer.Answer != `{"type":"answer","sdp":"v=0"}` || answer.Error != "" {
			t.Fatalf("answer = %+v %t", answer, ok)
		}
		if _, ok := WaitExtenderWebRtcAnswer(ctx, clientId, requestId, time.Second); ok {
			t.Fatal("the answer was taken twice")
		}
		// a refusal comes back as such
		refusedId := server.NewId()
		PutExtenderWebRtcAnswer(ctx, clientId, refusedId, &ExtenderWebRtcAnswer{
			Error: ExtenderWebRtcRelayErrorBusy,
		}, 30*time.Second)
		refused, ok := WaitExtenderWebRtcAnswer(ctx, clientId, refusedId, time.Second)
		if !ok || refused.Error != ExtenderWebRtcRelayErrorBusy {
			t.Fatalf("refusal = %+v %t", refused, ok)
		}
	})
}

// An address can be a first contact when it serves a socket carrier; one
// accepted on webrtc alone cannot.
func TestExtenderAddressFirstContact(t *testing.T) {
	for _, c := range []struct {
		carriers []string
		want     bool
	}{
		{carriers: []string{connect.ExtenderCarrierTcp}, want: true},
		{carriers: []string{connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic}, want: true},
		{carriers: []string{connect.ExtenderCarrierDns, connect.ExtenderCarrierWebRtc}, want: true},
		{carriers: []string{connect.ExtenderCarrierWebRtc}, want: false},
		{carriers: []string{}, want: false},
	} {
		if got := ExtenderAddressFirstContact(c.carriers); got != c.want {
			t.Fatalf("%v: first contact = %t, want %t", c.carriers, got, c.want)
		}
	}
}

// Root cause: the dns sets, the seed cohort and an activation's bootstrap are
// a client's first contact, and an extender accepted on webrtc alone is
// reached only through an exchange connection (S8). Observable: its address
// is in no dns set, an extender with a socket address and a webrtc-only one
// keeps only the socket address in dns, and a webrtc-only extender is never
// sampled for a bootstrap, while its uptime target carries its client id.
func TestWebRtcOnlyExtendersAreNoFirstContact(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		baseTime := server.NowUtc().Add(-time.Hour)
		newExtender := func(i int, clientId server.Id, addresses ...*NetworkExtenderAddress) server.Id {
			extenderId := server.NewId()
			Testing_CreateNetworkExtender(
				ctx,
				&NetworkExtender{
					ExtenderId:  extenderId,
					NetworkId:   networkId,
					ClientId:    clientId,
					PublicKey:   []byte(fmt.Sprintf("extender-public-key-webrtc-%05d", i)),
					CreateTime:  baseTime,
					TcpPort:     443,
					UdpPort:     443,
					DnsPort:     53,
					DnsTld:      connect.DefaultExtenderDnsTld,
					CountryCode: "US",
					Active:      true,
				},
				addresses,
			)
			return extenderId
		}
		address := func(ip string, carriers ...string) *NetworkExtenderAddress {
			addr := netip.MustParseAddr(ip)
			ipVersion := 4
			if addr.Is6() {
				ipVersion = 6
			}
			return &NetworkExtenderAddress{
				IpVersion:    ipVersion,
				Ip:           addr,
				Carriers:     carriers,
				ActivateTime: baseTime,
				Active:       true,
			}
		}
		webRtcClientId := server.NewId()
		webRtcOnlyId := newExtender(0, webRtcClientId, address("192.0.2.200", connect.ExtenderCarrierWebRtc))
		mixedId := newExtender(
			1,
			server.NewId(),
			address("192.0.2.201", connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc),
			address("2001:db8::201", connect.ExtenderCarrierWebRtc),
		)
		tcpId := newExtender(2, server.NewId(), address("192.0.2.202", connect.ExtenderCarrierTcp))

		dnsIps := map[string]server.Id{}
		for _, dnsAddress := range GetActiveNetworkExtenderDnsAddresses(ctx, server.NowUtc()) {
			dnsIps[dnsAddress.Ip.String()] = dnsAddress.ExtenderId
		}
		if _, ok := dnsIps["192.0.2.200"]; ok {
			t.Fatal("a webrtc-only address is in the dns pool")
		}
		if _, ok := dnsIps["2001:db8::201"]; ok {
			t.Fatal("a webrtc-only address of a mixed extender is in the dns pool")
		}
		connect.AssertEqual(t, dnsIps["192.0.2.201"], mixedId)
		connect.AssertEqual(t, dnsIps["192.0.2.202"], tcpId)

		sampledIds := map[server.Id]int{}
		for _, sampled := range GetRandomActiveNetworkExtenders(ctx, 8, server.Id{}) {
			sampledIds[sampled.Extender.ExtenderId] = len(sampled.Addresses)
		}
		if _, ok := sampledIds[webRtcOnlyId]; ok {
			t.Fatal("a webrtc-only extender was sampled for a bootstrap")
		}
		// a sampled extender's record keeps every active address
		connect.AssertEqual(t, sampledIds[mixedId], 2)
		connect.AssertEqual(t, sampledIds[tcpId], 1)

		// the uptime task probes the webrtc-only address through its client
		found := false
		for _, target := range GetActiveNetworkExtenderProbeTargets(ctx) {
			if target.ExtenderId == webRtcOnlyId {
				found = true
				connect.AssertEqual(t, target.ClientId, webRtcClientId)
				connect.AssertEqual(t, target.Carriers, []string{connect.ExtenderCarrierWebRtc})
			}
		}
		if !found {
			t.Fatal("the webrtc-only address is not probed for uptime")
		}
	})
}

// The extenders of one network that the webrtc-only counts are tested over,
// each with its own client and a key named by its index.
type testWebRtcOnlyFleet struct {
	ctx       context.Context
	networkId server.Id
	baseTime  time.Time
}

func newTestWebRtcOnlyFleet(ctx context.Context) *testWebRtcOnlyFleet {
	return &testWebRtcOnlyFleet{
		ctx:       ctx,
		networkId: server.NewId(),
		baseTime:  server.NowUtc().Add(-time.Hour),
	}
}

// Creates one extender, active or not, holding these addresses, and answers
// its key.
func (self *testWebRtcOnlyFleet) extender(i int, active bool, addresses ...*NetworkExtenderAddress) []byte {
	publicKey := []byte(fmt.Sprintf("extender-public-key-webrtc-only-%05d", i))
	Testing_CreateNetworkExtender(
		self.ctx,
		&NetworkExtender{
			ExtenderId:  server.NewId(),
			NetworkId:   self.networkId,
			ClientId:    server.NewId(),
			PublicKey:   publicKey,
			CreateTime:  self.baseTime,
			TcpPort:     443,
			UdpPort:     443,
			DnsPort:     53,
			DnsTld:      connect.DefaultExtenderDnsTld,
			CountryCode: "US",
			Active:      active,
		},
		addresses,
	)
	return publicKey
}

// One address on ip, of ip's family, active or not, listing carriers.
func (self *testWebRtcOnlyFleet) address(ip string, active bool, carriers ...string) *NetworkExtenderAddress {
	addr := netip.MustParseAddr(ip)
	ipVersion := 4
	if addr.Is6() {
		ipVersion = 6
	}
	return &NetworkExtenderAddress{
		IpVersion:    ipVersion,
		Ip:           addr,
		Carriers:     carriers,
		ActivateTime: self.baseTime,
		Active:       active,
	}
}

// The population beside the activation's cap
// (urnetwork_stats_webrtc_only_extenders). Root cause: nothing counted the
// extenders the operator accepted on the webrtc carrier without tcp.
// Observable: the count is of active extenders with an active address that
// lists webrtc and not tcp -- one listing webrtc beside quic counts, one
// listing tcp beside webrtc, a tcp one, an inactive address and an inactive
// extender do not -- each extender once however many such addresses it has.
func TestCountActiveWebRtcOnlyNetworkExtenders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		connect.AssertEqual(t, CountActiveWebRtcOnlyNetworkExtenders(ctx), 0)

		fleet := newTestWebRtcOnlyFleet(ctx)
		// two webrtc-only addresses, counted once
		fleet.extender(
			0,
			true,
			fleet.address("192.0.2.210", true, connect.ExtenderCarrierWebRtc),
			fleet.address("2001:db8::210", true, connect.ExtenderCarrierWebRtc),
		)
		fleet.extender(1, true, fleet.address("192.0.2.211", true, connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic))
		fleet.extender(2, true, fleet.address("192.0.2.212", true, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc))
		fleet.extender(3, true, fleet.address("192.0.2.213", true, connect.ExtenderCarrierTcp))
		fleet.extender(4, true, fleet.address("192.0.2.214", false, connect.ExtenderCarrierWebRtc))
		fleet.extender(5, false, fleet.address("192.0.2.215", true, connect.ExtenderCarrierWebRtc))

		connect.AssertEqual(t, CountActiveWebRtcOnlyNetworkExtenders(ctx), 2)

		connect.AssertEqual(t, ExtenderAddressWebRtcOnly([]string{connect.ExtenderCarrierWebRtc}), true)
		connect.AssertEqual(t, ExtenderAddressWebRtcOnly([]string{connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic}), true)
		connect.AssertEqual(t, ExtenderAddressWebRtcOnly([]string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc}), false)
		connect.AssertEqual(t, ExtenderAddressWebRtcOnly([]string{connect.ExtenderCarrierQuic}), false)
	})
}

// Root cause: the activation's cap counted extenders
// (CountActiveWebRtcOnlyNetworkExtenders), while what it guards, the uptime
// pass's webrtc probes, go one to an address: an extender on both families is
// two probes a pass, and the cap of 2,000 extenders bounded the 4,000
// addresses the probe pool is sized for only by assuming two for each (owner,
// 2026-11-29: count addresses). Observable: the count is of the addresses the
// uptime pass probes over webrtc alone -- active addresses of active
// extenders that list webrtc and not tcp, so one listing webrtc beside quic
// counts, and one listing tcp beside webrtc, a tcp one, an inactive address
// and the addresses of an inactive extender do not; an extender on both
// families is two; each of three extenders on one ip is one of its own, since
// each is probed through its own client; and the address left out is the
// excluded key's on the excluded family alone, so its other family still
// counts, and a family it holds no such address on leaves nothing out.
func TestCountActiveWebRtcOnlyNetworkExtenderAddresses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		connect.AssertEqual(t, CountActiveWebRtcOnlyNetworkExtenderAddresses(ctx, nil, 0), 0)

		fleet := newTestWebRtcOnlyFleet(ctx)
		bothFamiliesKey := fleet.extender(
			0,
			true,
			fleet.address("192.0.2.220", true, connect.ExtenderCarrierWebRtc),
			fleet.address("2001:db8::220", true, connect.ExtenderCarrierWebRtc),
		)
		sharedIpKeys := [][]byte{}
		for i := range 3 {
			sharedIpKeys = append(sharedIpKeys, fleet.extender(1+i, true, fleet.address("192.0.2.221", true, connect.ExtenderCarrierWebRtc)))
		}
		fleet.extender(4, true, fleet.address("192.0.2.222", true, connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic))
		fleet.extender(5, true, fleet.address("192.0.2.223", true, connect.ExtenderCarrierTcp, connect.ExtenderCarrierWebRtc))
		fleet.extender(6, true, fleet.address("192.0.2.224", true, connect.ExtenderCarrierTcp))
		fleet.extender(7, true, fleet.address("192.0.2.225", false, connect.ExtenderCarrierWebRtc))
		fleet.extender(
			8,
			false,
			fleet.address("192.0.2.226", true, connect.ExtenderCarrierWebRtc),
			fleet.address("2001:db8::226", true, connect.ExtenderCarrierWebRtc),
		)
		// tcp on ipv4, webrtc alone on ipv6
		mixedKey := fleet.extender(
			9,
			true,
			fleet.address("192.0.2.227", true, connect.ExtenderCarrierTcp),
			fleet.address("2001:db8::227", true, connect.ExtenderCarrierWebRtc),
		)

		// two, three, one and one addresses, on six extenders
		connect.AssertEqual(t, CountActiveWebRtcOnlyNetworkExtenderAddresses(ctx, nil, 0), 7)
		connect.AssertEqual(t, CountActiveWebRtcOnlyNetworkExtenders(ctx), 6)

		// exactly the addresses the uptime pass probes on its webrtc pool
		webRtcOnlyTargetCount := 0
		for _, target := range GetActiveNetworkExtenderProbeTargets(ctx) {
			if ExtenderAddressWebRtcOnly(target.Carriers) {
				webRtcOnlyTargetCount += 1
			}
		}
		connect.AssertEqual(t, webRtcOnlyTargetCount, 7)

		for _, c := range []struct {
			name      string
			key       []byte
			ipVersion int
			count     int
		}{
			{name: "both families, ipv4 left out", key: bothFamiliesKey, ipVersion: 4, count: 6},
			{name: "both families, ipv6 left out", key: bothFamiliesKey, ipVersion: 6, count: 6},
			{name: "one of three on a shared ip", key: sharedIpKeys[0], ipVersion: 4, count: 6},
			{name: "a shared ip's extender on the family it does not hold", key: sharedIpKeys[0], ipVersion: 6, count: 7},
			{name: "a mixed extender's webrtc family", key: mixedKey, ipVersion: 6, count: 6},
			{name: "a mixed extender's tcp family", key: mixedKey, ipVersion: 4, count: 7},
			{name: "a key with no extender", key: []byte("extender-public-key-none"), ipVersion: 4, count: 7},
		} {
			if count := CountActiveWebRtcOnlyNetworkExtenderAddresses(ctx, c.key, c.ipVersion); count != c.count {
				t.Errorf("%s: %d addresses, want %d", c.name, count, c.count)
			}
		}
	})
}
