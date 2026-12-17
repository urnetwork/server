package connect

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
)

// The dnsedge tests' root, a documentation name.
const connectTestDnsRoot = "zone.example."

// A KSK and a ZSK, and the window the KSK signed over both, as a ceremony would make it.
type connectTestDnsKeys struct {
	ksk       *ecdsa.PrivateKey
	zsk       *ecdsa.PrivateKey
	kskRecord *dns.DNSKEY
	zskRecord *dns.DNSKEY
	window    *dnsservice.DnsKeyWindow
}

func connectTestDnsRdata(record dns.RR) string {
	return strings.TrimSpace(strings.TrimPrefix(record.String(), record.Header().String()))
}

// Keys whose 14-day window started a day before start.
func newConnectTestDnsKeys(t testing.TB, start time.Time) *connectTestDnsKeys {
	t.Helper()
	key := func(flags uint16) (*ecdsa.PrivateKey, *dns.DNSKEY) {
		record := &dns.DNSKEY{
			Hdr:       dns.RR_Header{Name: connectTestDnsRoot, Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
			Flags:     flags,
			Protocol:  3,
			Algorithm: dns.ECDSAP384SHA384,
		}
		private, err := record.Generate(384)
		if err != nil {
			t.Fatal(err)
		}
		return private.(*ecdsa.PrivateKey), record
	}
	self := &connectTestDnsKeys{}
	self.ksk, self.kskRecord = key(dns.ZONE | dns.SEP)
	self.zsk, self.zskRecord = key(dns.ZONE)
	notBefore := start.Add(-24 * time.Hour)
	notAfter := start.Add(13 * 24 * time.Hour)
	rrsig := &dns.RRSIG{
		Hdr:        dns.RR_Header{Name: connectTestDnsRoot, Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 3600},
		Algorithm:  dns.ECDSAP384SHA384,
		KeyTag:     self.kskRecord.KeyTag(),
		SignerName: connectTestDnsRoot,
		Inception:  uint32(notBefore.Unix()),
		Expiration: uint32(notAfter.Unix()),
	}
	if err := rrsig.Sign(self.ksk, []dns.RR{self.kskRecord, self.zskRecord}); err != nil {
		t.Fatal(err)
	}
	self.window = &dnsservice.DnsKeyWindow{
		Root:      connectTestDnsRoot,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Dnskeys:   []string{connectTestDnsRdata(self.kskRecord), connectTestDnsRdata(self.zskRecord)},
		Rrsigs:    []string{connectTestDnsRdata(rrsig)},
	}
	return self
}

// dns.yml for the test root, anchored to keys, naming a signer socket the tests' own signer stands in for.
func connectTestDnsSettings(t testing.TB, keys *connectTestDnsKeys) *dnsservice.DnsSettings {
	t.Helper()
	settings := dnsservice.DefaultDnsSettings()
	settings.Roots = []string{connectTestDnsRoot}
	settings.SignaturesPerSecond = 1000
	settings.Tcp.ConnectionsPerSource = 2
	settings.Rrl.ResponsesPerSecond = 1000
	settings.Signer.Socket = "/dnsedge-test/signer.sock"
	settings.TrustAnchors = map[string][]string{connectTestDnsRoot: {connectTestDnsRdata(keys.kskRecord)}}
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	return settings
}

// A feed over a fake store holding the test root's SOA and NS at serial 1, naming keys' window.
func newConnectTestDnsFeed(t testing.TB, clock sidecartest.Clock, keys *connectTestDnsKeys) *sidecartest.FakeDnsFeed {
	t.Helper()
	store := sidecartest.NewFakeDnsStore(clock, nil)
	if err := store.EnsureRoot(t.Context(), connectTestDnsRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(t.Context(), &dnsservice.DnsZoneWrite{Root: connectTestDnsRoot, Upserts: []dnsservice.DnsRecordSet{
		{Owner: connectTestDnsRoot, Type: dns.TypeSOA, Ttl: 3600, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{"ns1.zone.example. hostmaster.zone.example. 1 7200 3600 1209600 60"}},
		{Owner: connectTestDnsRoot, Type: dns.TypeNS, Ttl: 86400, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{"ns1.zone.example."}},
	}}); err != nil {
		t.Fatal(err)
	}
	feed := sidecartest.NewFakeDnsFeed(store, clock, nil, nil)
	feed.SetKeyWindow(keys.window)
	return feed
}

// Refuses every probe: no lb interface answers.
type connectTestNoLbDialer struct{}

// Refuses, as a dial to a host that is down does.
func (connectTestNoLbDialer) DialProbe(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	return nil, errors.New("no lb here")
}

// Takes every report.
type connectTestRouteProbes struct{}

// Takes report.
func (connectTestRouteProbes) RouteProbes(ctx context.Context, report *dnsservice.DnsRouteProbeReport) error {
	return nil
}

// Everything a dnsedge start needs, on fakes: the switch on, dns.yml, WhoDis's tlds, a data volume, the block's
// identity and feed, the host's signer as signer, and serviceHost, nil for the one dnsedge builds itself.
func connectTestDnsEdgeOptions(t testing.TB, settings *dnsservice.DnsSettings, feed dnsservice.DnsFeed, signer dnsservice.DnsZskSigner, serviceHost *sidecar.ServiceHost) *connectDnsEdgeOptions {
	t.Helper()
	return &connectDnsEdgeOptions{
		enabled:       true,
		dns:           settings,
		whoDisTlds:    h3DnsListenerTlds(DefaultConnectHandlerSettings()),
		dataDirectory: t.TempDir(),
		apiUrl:        "https://dns.example",
		host:          "a-edge-1",
		block:         "g1",
		deps: &dnshost.HostDeps{
			Feed:        feed,
			ProbeDialer: connectTestNoLbDialer{},
			RouteProbes: connectTestRouteProbes{},
			ZskSigner:   signer,
		},
		serviceHost: serviceHost,
	}
}

// Starts dnsedge on options and waits until it serves the test root, closing it when the test ends.
func startConnectTestDnsEdge(t testing.TB, options *connectDnsEdgeOptions) *connectDnsEdge {
	t.Helper()
	dnsEdge, err := newConnectDnsEdge(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if dnsEdge == nil {
		t.Fatal("no dnsedge with its switch on")
	}
	t.Cleanup(dnsEdge.Close)
	for {
		serial, changed := dnsEdge.edgeHost.ServedSerial(connectTestDnsRoot)
		if 1 <= serial {
			return dnsEdge
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatal("dnsedge never served the feed's view")
		}
	}
}

// The ZSK in this process on clock, standing in for the host's signer.
func newConnectTestZskLocal(t testing.TB, keys *connectTestDnsKeys, settings *dnsservice.DnsSettings, clock sidecar.Clock) *dnsservice.DnsZskLocal {
	t.Helper()
	local, err := dnsservice.NewDnsZskLocal(keys.zsk, settings, clock)
	if err != nil {
		t.Fatal(err)
	}
	return local
}

// With sidecar.yml's switch off nothing of dnsedge is built, whatever else is missing.
func TestConnectDnsEdgeIsOffWithItsSwitch(t *testing.T) {
	dnsEdge, err := newConnectDnsEdge(t.Context(), &connectDnsEdgeOptions{enabled: false, dnsErr: errors.New("no dns.yml")})
	if err != nil || dnsEdge != nil {
		t.Fatalf("with the switch off: %v %v", dnsEdge, err)
	}
}

// With the switch on, a dnsedge that cannot start refuses: a dns.yml that does not load, one naming no
// signer.socket (connect never holds the ZSK), a served root under, over or equal to a WhoDis tld, no WARP_DATA,
// no WARP_BLOCK, no UR_DNS_URL, and a class bearer that does not read.
func TestConnectDnsEdgeRefusesWhatCannotStart(t *testing.T) {
	keys := newConnectTestDnsKeys(t, time.Now())
	cases := map[string]func(options *connectDnsEdgeOptions){
		"a dns.yml that does not load": func(options *connectDnsEdgeOptions) {
			options.dns, options.dnsErr = nil, dnsservice.ErrDnsSettingsRefused
		},
		"no signer.socket": func(options *connectDnsEdgeOptions) {
			settings := *options.dns
			settings.Signer.Socket = ""
			options.dns = &settings
		},
		"a root under WhoDis's tld": func(options *connectDnsEdgeOptions) { options.whoDisTlds = []string{"example."} },
		"a root over WhoDis's tld":  func(options *connectDnsEdgeOptions) { options.whoDisTlds = []string{"t.zone.example."} },
		"a root equal to the tld":   func(options *connectDnsEdgeOptions) { options.whoDisTlds = []string{"ZONE.example."} },
		"no WARP_DATA":              func(options *connectDnsEdgeOptions) { options.dataDirectory = "" },
		"no WARP_BLOCK":             func(options *connectDnsEdgeOptions) { options.block = "" },
		"no UR_DNS_URL":             func(options *connectDnsEdgeOptions) { options.apiUrl = "" },
		"a bearer that does not read": func(options *connectDnsEdgeOptions) {
			options.bearerErr = dnsservice.ErrDnsCredentialRefused
		},
	}
	for name, change := range cases {
		settings := connectTestDnsSettings(t, keys)
		options := connectTestDnsEdgeOptions(t, settings, newConnectTestDnsFeed(t, nil, keys), newConnectTestZskLocal(t, keys, settings, sidecar.RealClock{}), nil)
		change(options)
		dnsEdge, err := newConnectDnsEdge(t.Context(), options)
		if err == nil || dnsEdge != nil {
			t.Errorf("%s: %v %v", name, dnsEdge, err)
			if dnsEdge != nil {
				dnsEdge.Close()
			}
		}
	}
}

// A root and a tld overlap when either is the other or under it, compared as names, not as bytes.
func TestConnectDnsEdgeRefusesARootUnderOrOverAWhoDisTld(t *testing.T) {
	for _, c := range []struct {
		roots    []string
		tlds     []string
		overlaps bool
	}{
		{roots: []string{"zone.example."}, tlds: []string{"ur.xyz."}, overlaps: false},
		{roots: []string{"ur.xyz."}, tlds: []string{"ur.xyz."}, overlaps: true},
		{roots: []string{"a.ur.xyz."}, tlds: []string{"ur.xyz."}, overlaps: true},
		{roots: []string{"xyz."}, tlds: []string{"ur.xyz."}, overlaps: true},
		{roots: []string{"zone.example.", "other.example."}, tlds: []string{"t.other.example."}, overlaps: true},
		{roots: []string{"zone.example."}, tlds: []string{"UR.XYZ"}, overlaps: false},
		{roots: []string{"ur.xyz."}, tlds: []string{"UR.XYZ"}, overlaps: true},
		{roots: []string{"xur.xyz."}, tlds: []string{"ur.xyz."}, overlaps: false},
	} {
		if err := checkConnectDnsEdgeRoots(c.roots, c.tlds); (err != nil) != c.overlaps {
			t.Errorf("roots %v and tlds %v: %v", c.roots, c.tlds, err)
		}
	}
}

// dnsedge's own ServiceHost holds no Redis handle, and nothing it does at start or while it answers acquires a
// Postgres connection (I-12): it serves the feed's view with every acquisition in the process refused, keeping its
// snapshot under its block's directory in the data volume.
func TestConnectDnsEdgeHoldsNoRedisOrDatabase(t *testing.T) {
	keys := newConnectTestDnsKeys(t, time.Now())
	settings := connectTestDnsSettings(t, keys)
	attempts, stop := server.DenyPostgresForTest(t)
	defer stop()
	options := connectTestDnsEdgeOptions(t, settings, newConnectTestDnsFeed(t, nil, keys), newConnectTestZskLocal(t, keys, settings, sidecar.RealClock{}), nil)
	dnsEdge := startConnectTestDnsEdge(t, options)
	if dnsEdge.host.Redis != nil {
		t.Fatal("dnsedge's host holds a Redis handle")
	}
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	resolver, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	query := &dns.Msg{}
	query.SetQuestion(connectTestDnsRoot, dns.TypeSOA)
	query.SetEdns0(dns.DefaultMsgSize, true)
	data, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	dnsEdge.DnsOtherHandler(conn)(data, resolver.LocalAddr())
	reply := connectTestReadDns(t, resolver)
	if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 2 {
		t.Fatalf("reply %v", reply)
	}
	if count := attempts(); count != 0 {
		t.Fatalf("dnsedge tried Postgres %d times", count)
	}
	if _, err := os.Stat(filepath.Join(options.dataDirectory, connectDnsEdgeDataDirectoryName, "g1", "zone.example")); err != nil {
		t.Errorf("no snapshot directory under the block's: %v", err)
	}
}

// The next DNS message conn reads, within a bound past any test's load.
func connectTestReadDns(t testing.TB, conn net.PacketConn) *dns.Msg {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, dns.MaxMsgSize)
	count, _, err := conn.ReadFrom(buffer)
	if err != nil {
		t.Fatal(err)
	}
	reply := &dns.Msg{}
	if err := reply.Unpack(buffer[:count]); err != nil {
		t.Fatal(err)
	}
	return reply
}

// connect's /status carries dnsedge's rollout proof beside its own status: once this block has answered a
// challenge's signed denial, the proof names its serial and digest; with no dnsedge the status is connect's alone.
func TestConnectStatusCarriesTheDnsedgeProof(t *testing.T) {
	keys := newConnectTestDnsKeys(t, time.Now())
	settings := connectTestDnsSettings(t, keys)
	dnsEdge := startConnectTestDnsEdge(t, connectTestDnsEdgeOptions(t, settings, newConnectTestDnsFeed(t, nil, keys), newConnectTestZskLocal(t, keys, settings, sidecar.RealClock{}), nil))
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	resolver, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	nonce := dnsservice.DnsRolloutNonce{7}
	query := &dns.Msg{}
	query.SetQuestion(nonce.Owner(connectTestDnsRoot), dns.TypeA)
	query.SetEdns0(dns.DefaultMsgSize, true)
	data, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	dnsEdge.DnsOtherHandler(conn)(data, resolver.LocalAddr())
	reply := connectTestReadDns(t, resolver)
	var nsec dns.RR
	var signature *dns.RRSIG
	for _, record := range reply.Ns {
		if record.Header().Rrtype == dns.TypeNSEC {
			nsec = record
		}
		if rrsig, ok := record.(*dns.RRSIG); ok && rrsig.TypeCovered == dns.TypeNSEC {
			signature = rrsig
		}
	}
	proof := dnsservice.DnsRolloutRecordProof(nsec, signature)
	if proof == "" {
		t.Fatalf("no signed denial in %v", reply)
	}
	served := 0
	status := func(writer http.ResponseWriter, request *http.Request) {
		served++
		writer.WriteHeader(http.StatusOK)
	}
	request := httptest.NewRequest(http.MethodGet, "/status", nil)
	request.Header.Set(dnsservice.DnsRolloutProofHeader, hex.EncodeToString(nonce[:])+" "+connectTestDnsRoot)
	recorder := httptest.NewRecorder()
	connectStatusWithDnsEdge(dnsEdge, status)(recorder, request)
	if served != 1 || recorder.Header().Get(dnsservice.DnsRolloutProofHeader) != "1 "+proof {
		t.Errorf("status served %d with proof %q, want %q", served, recorder.Header().Get(dnsservice.DnsRolloutProofHeader), "1 "+proof)
	}
	recorder = httptest.NewRecorder()
	connectStatusWithDnsEdge(nil, status)(recorder, request)
	if served != 2 || recorder.Header().Get(dnsservice.DnsRolloutProofHeader) != "" {
		t.Error("a status with no dnsedge carries a proof")
	}
}

// A block names its host as the lb inventory does: WARP_HOST as the inventory's name or qualified by the services
// domain, and as itself where no inventory host matches or the inventory does not load.
func TestConnectDnsEdgeInventoryHostMatchesWarpHost(t *testing.T) {
	servicesYaml := []byte("domain: example\nversions:\n  - lb:\n      interfaces:\n        a-edge-1.example:\n          eth0: {ipv4: 192.0.2.10}\n")
	load := func() ([]byte, error) { return servicesYaml, nil }
	for warpHost, want := range map[string]string{
		"a-edge-1":         "a-edge-1",
		"a-edge-1.example": "a-edge-1",
		"a-edge-2":         "a-edge-2",
		"":                 "",
	} {
		if got := connectDnsEdgeInventoryHost(t.Context(), warpHost, load); got != want {
			t.Errorf("%q: %q, want %q", warpHost, got, want)
		}
	}
	failing := func() ([]byte, error) { return nil, errors.New("no services.yml") }
	if got := connectDnsEdgeInventoryHost(t.Context(), "a-edge-1.example", failing); got != "a-edge-1.example" {
		t.Errorf("with no inventory: %q", got)
	}
}
