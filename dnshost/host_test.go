package dnshost

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"maps"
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

	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/warp"
)

const hostTestRoot = "zone.example."

// A KSK and a ZSK, the window the KSK signed over both, as DNS-M5-19's ceremony would make it.
type hostTestKeys struct {
	ksk       *ecdsa.PrivateKey
	zsk       *ecdsa.PrivateKey
	kskRecord *dns.DNSKEY
	zskRecord *dns.DNSKEY
	window    *dnsservice.DnsKeyWindow
}

func hostTestRdata(record dns.RR) string {
	return strings.TrimSpace(strings.TrimPrefix(record.String(), record.Header().String()))
}

func newHostTestKeys(t testing.TB, start time.Time) *hostTestKeys {
	t.Helper()
	key := func(flags uint16) (*ecdsa.PrivateKey, *dns.DNSKEY) {
		record := &dns.DNSKEY{
			Hdr:       dns.RR_Header{Name: hostTestRoot, Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 3600},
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
	self := &hostTestKeys{}
	self.ksk, self.kskRecord = key(dns.ZONE | dns.SEP)
	self.zsk, self.zskRecord = key(dns.ZONE)
	notBefore := start.Add(-24 * time.Hour)
	notAfter := start.Add(13 * 24 * time.Hour)
	rrsig := &dns.RRSIG{
		Hdr:        dns.RR_Header{Name: hostTestRoot, Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 3600},
		Algorithm:  dns.ECDSAP384SHA384,
		KeyTag:     self.kskRecord.KeyTag(),
		SignerName: hostTestRoot,
		Inception:  uint32(notBefore.Unix()),
		Expiration: uint32(notAfter.Unix()),
	}
	if err := rrsig.Sign(self.ksk, []dns.RR{self.kskRecord, self.zskRecord}); err != nil {
		t.Fatal(err)
	}
	self.window = &dnsservice.DnsKeyWindow{
		Root:      hostTestRoot,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Dnskeys:   []string{hostTestRdata(self.kskRecord), hostTestRdata(self.zskRecord)},
		Rrsigs:    []string{hostTestRdata(rrsig)},
	}
	return self
}

// dns.yml for the test root, with its anchors.
func hostTestSettings(t testing.TB, keys *hostTestKeys) *dnsservice.DnsSettings {
	t.Helper()
	settings := dnsservice.DefaultDnsSettings()
	settings.Roots = []string{hostTestRoot}
	settings.SignaturesPerSecond = 1000
	settings.Tcp.ConnectionsPerSource = 2
	settings.Rrl.ResponsesPerSecond = 1000
	settings.Edge.UdpReaderCount = 1
	if keys != nil {
		settings.TrustAnchors = map[string][]string{hostTestRoot: {hostTestRdata(keys.kskRecord)}}
	}
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	return settings
}

// A secret directory holding the files given.
func hostTestSecrets(t testing.TB, files map[string]string) string {
	t.Helper()
	directory := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return directory
}

// Refuses every probe: no interface answers.
type hostTestDialer struct{}

func (hostTestDialer) DialProbe(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	return nil, errors.New("no lb here")
}

// Takes every report.
type hostTestRouteProbes struct{}

func (hostTestRouteProbes) RouteProbes(ctx context.Context, report *dnsservice.DnsRouteProbeReport) error {
	return nil
}

// A ZSK file with no key, a missing ZSK, and a root with no anchors each leave the edge role not ready
// and serving nothing, so its block reverts.
func TestEdgeHostNotReadyWithoutItsKeys(t *testing.T) {
	keys := newHostTestKeys(t, sidecartest.DefaultClockStart())
	zskFile := keys.zskRecord.PrivateKeyString(keys.zsk)
	cases := []struct {
		name     string
		files    map[string]string
		settings *dnsservice.DnsSettings
	}{
		{name: "a bad zsk", files: map[string]string{HostZskFileName: "Private-key-format: v1.3\nAlgorithm: 14 (ECDSAP384SHA384)\nPrivateKey: bm90IGEga2V5\n"}, settings: hostTestSettings(t, keys)},
		{name: "no zsk", files: map[string]string{}, settings: hostTestSettings(t, keys)},
		{name: "no anchors", files: map[string]string{HostZskFileName: zskFile}, settings: hostTestSettings(t, nil)},
	}
	for _, c := range cases {
		host := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost()
		engine, err := NewEdgeHost(t.Context(), host, &HostSettings{
			Dns:               c.settings,
			SecretDirectory:   hostTestSecrets(t, c.files),
			SnapshotDirectory: t.TempDir(),
		}, &HostDeps{Feed: sidecartest.NewFakeDnsFeed(sidecartest.NewFakeDnsStore(nil, nil), nil, nil, nil), ProbeDialer: hostTestDialer{}, RouteProbes: hostTestRouteProbes{}})
		if err == nil || engine.Ready() {
			t.Errorf("%s: err %v, ready %v", c.name, err, engine.Ready())
		}
	}
}

// The edge starts not ready, is ready once its feed gives a snapshot and its key set checks, and then
// answers over UDP with every Postgres acquisition in the process refused (I-12).
func TestEdgeHostServesFromItsFeedWithNoPostgres(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	keys := newHostTestKeys(t, clock.Now())
	store := sidecartest.NewFakeDnsStore(clock, nil)
	ctx := t.Context()
	if err := store.EnsureRoot(ctx, hostTestRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(ctx, &dnsservice.DnsZoneWrite{Root: hostTestRoot, Upserts: []dnsservice.DnsRecordSet{
		{Owner: hostTestRoot, Type: dns.TypeSOA, Ttl: 3600, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{"ns1.zone.example. hostmaster.zone.example. 1 7200 3600 1209600 60"}},
		{Owner: hostTestRoot, Type: dns.TypeNS, Ttl: 86400, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{"ns1.zone.example."}},
	}}); err != nil {
		t.Fatal(err)
	}
	feed := sidecartest.NewFakeDnsFeed(store, clock, nil, nil)
	feed.SetKeyWindow(keys.window)
	host := sidecartest.NewFakeHost(ctx, clock, nil, nil, nil).ServiceHost()
	host.Redis = nil
	attempts, stop := server.DenyPostgresForTest(t)
	defer stop()
	engine, err := NewEdgeHost(ctx, host, &HostSettings{
		Dns:               hostTestSettings(t, keys),
		SecretDirectory:   hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
		SnapshotDirectory: t.TempDir(),
	}, &HostDeps{Feed: feed, ProbeDialer: hostTestDialer{}, RouteProbes: hostTestRouteProbes{}})
	if err != nil {
		t.Fatal(err)
	}
	edgeHost := engine.(*EdgeHost)
	defer edgeHost.Close()
	for {
		serial, changed := edgeHost.edge.ServedSerial(hostTestRoot)
		if 1 <= serial {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("the edge never served the feed's snapshot")
		}
	}
	if !edgeHost.Ready() {
		t.Fatal("serving and not ready")
	}
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go edgeHost.ServeUdp(conn)
	client := &dns.Client{Net: "udp"}
	query := &dns.Msg{}
	query.SetQuestion(hostTestRoot, dns.TypeSOA)
	reply, _, err := client.ExchangeContext(ctx, query, conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 1 || reply.Answer[0].(*dns.SOA).Serial != 1 {
		t.Fatalf("reply %v", reply)
	}
	nonce := dnsservice.DnsRolloutNonce{1}
	request := httptest.NewRequest(http.MethodGet, "/status", nil)
	request.Header.Set(dnsservice.DnsRolloutProofHeader, hex.EncodeToString(nonce[:])+" "+hostTestRoot)
	headers := http.Header{}
	edgeHost.RolloutStatusHeaders(headers, request)
	if headers.Get(dnsservice.DnsRolloutProofHeader) != "" {
		t.Fatal("private lookup signed an unserved question")
	}
	// the served serial needs no signature, and a root that isn't served has none
	for root, want := range map[string]string{hostTestRoot: "1", "other.example.": ""} {
		serialRequest := httptest.NewRequest(http.MethodGet, "/status", nil)
		serialRequest.Header.Set(dnsservice.DnsRolloutProofHeader, RolloutSerialProbe+" "+root)
		serialHeaders := http.Header{}
		edgeHost.RolloutStatusHeaders(serialHeaders, serialRequest)
		if got := serialHeaders.Get(dnsservice.DnsRolloutProofHeader); got != want {
			t.Fatalf("the serial of %s reads %q, want %q", root, got, want)
		}
	}
	query.SetQuestion(nonce.Owner(hostTestRoot), dns.TypeA)
	query.SetEdns0(dns.DefaultMsgSize, true)
	reply, _, err = client.ExchangeContext(ctx, query, conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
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
	edgeHost.RolloutStatusHeaders(headers, request)
	if proof := dnsservice.DnsRolloutRecordProof(nsec, signature); proof == "" || headers.Get(dnsservice.DnsRolloutProofHeader) != "1 "+proof {
		t.Fatal("the private process receipt did not match the signature from the UDP listener")
	}
	if count := attempts(); count != 0 {
		t.Fatalf("the edge tried Postgres %d times", count)
	}
}

// Without its tables the API role's store reads nothing, so the block is not ready, and its verifier
// and lb inventory come from its secret files.
func TestApiHostNotReadyWithoutItsTables(t *testing.T) {
	if server.SidecarMg5Linked() {
		t.Skip("this binary links MG5; the tables' presence is TestApiHostReadyOnItsTables's")
	}
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fakeHost := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
	host := fakeHost.ServiceHost()
	if err := fakeHost.Gates.Set("sidecar:\n  dns: {enabled: true}\n"); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(host.Redis)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	engine, err := NewApiHost(t.Context(), host, &HostSettings{
		Dns: hostTestSettings(t, nil),
		SecretDirectory: hostTestSecrets(t, map[string]string{
			HostServicesFileName: "domain: example\nversions:\n  - lb:\n      interfaces:\n        a-edge-1.example:\n          eth0: {ipv4: 192.0.2.10, ipv6: \"2001:db8::10\"}\n",
		}),
	}, &HostDeps{Store: store, RecordGate: dnsservice.DnsUnloadedRecordGate{}, KeyRecordGate: dnsservice.NewDnsAclKeyRecordGate(nil)})
	if err != nil {
		t.Fatal(err)
	}
	api := engine.(*apiHost)
	defer api.Close()
	for {
		count, changed := api.Probes()
		if 1 <= count {
			break
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatal("no probe")
		}
	}
	if api.Ready() {
		t.Fatal("ready with no tables")
	}
}

// The API role's windows (DNS-M5-19): a root's window file in secret_files is released, verified by
// dns.yml's anchors; one whose signature was damaged refuses the block; and with no file nothing is
// released, so no edge becomes ready.
func TestApiHostReleasesTheWindowFileInItsSecrets(t *testing.T) {
	start := time.Date(2027, time.February, 3, 12, 0, 0, 0, time.UTC)
	keys := newHostTestKeys(t, start)
	host := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost()
	file := &dnsservice.DnsKeyWindowFile{Format: dnsservice.DnsKeyWindowFileFormat, Root: hostTestRoot, Windows: []dnsservice.DnsKeyWindow{*keys.window}}
	data, err := file.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	settings := &HostSettings{
		Dns:             hostTestSettings(t, keys),
		SecretDirectory: hostTestSecrets(t, map[string]string{dnsservice.DnsKeyWindowFileName(hostTestRoot): string(data)}),
	}
	release, err := hostKeyWindowRelease(settings, host)
	if err != nil {
		t.Fatal(err)
	}
	if window := release.Window(hostTestRoot, start); window == nil || !window.NotBefore.Equal(keys.window.NotBefore) {
		t.Errorf("released %+v", window)
	}

	// another signature of the right size, made by no key the window publishes
	other := newHostTestKeys(t, start)
	damaged := *keys.window
	damaged.Rrsigs = other.window.Rrsigs
	file.Windows = []dnsservice.DnsKeyWindow{damaged}
	damagedData, err := file.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	settings.SecretDirectory = hostTestSecrets(t, map[string]string{dnsservice.DnsKeyWindowFileName(hostTestRoot): string(damagedData)})
	if _, err := hostKeyWindowRelease(settings, host); !errors.Is(err, dnsservice.ErrDnsKeyWindowRefused) {
		t.Errorf("a signature by another key: %v", err)
	}

	settings.SecretDirectory = hostTestSecrets(t, nil)
	release, err = hostKeyWindowRelease(settings, host)
	if err != nil {
		t.Fatal(err)
	}
	if window := release.Window(hostTestRoot, start); window != nil {
		t.Errorf("released %+v with no file", window)
	}
}

// The lb inventory as the feed names it: every edge host's public interfaces, by <host>-<iface>, each with its
// host's inventory name, which an edge block's reports name its own by (owner decision 810).
func TestHostLbInterfacesFromServicesYaml(t *testing.T) {
	interfaces, err := hostLbInterfaces([]byte("domain: example\nversions:\n  - lb:\n      interfaces:\n        a-edge-1.example:\n          eth0: {ipv4: 192.0.2.10, ipv6: \"2001:db8::10\"}\n          eth1: {ipv4: 192.0.2.11, transparent: true}\n        a-core-1.example:\n          eth0: {ipv4: 192.0.2.20}\n"), 25)
	if err != nil {
		t.Fatal(err)
	}
	if len(interfaces) != 1 || interfaces[0].Name != "a-edge-1-eth0" || interfaces[0].Ipv4 != netip.MustParseAddr("192.0.2.10") || interfaces[0].Ipv6 != netip.MustParseAddr("2001:db8::10") {
		t.Fatalf("interfaces %+v", interfaces)
	}
	if interfaces[0].Router {
		t.Error("a router where nothing sends 25 to mxedge")
	}
	if interfaces[0].Host != "a-edge-1" {
		t.Errorf("the interface's host %q, want the inventory's a-edge-1", interfaces[0].Host)
	}
}

// W4's router list (§19.5; DNS-M7-01): an interface is a router when its TCP 25 reaches mxedge's
// router, by the version's stream services or its own, and its own override the version's, so
// rpt.bringyour.com's two, which reach mxedge-platform, are not; an older version's map counts for
// nothing.
func TestHostLbInterfacesMarkW4sRouters(t *testing.T) {
	servicesYaml := `
domain: example
versions:
  - lb:
      tcp_stream_port_services:
        25: mxedge
        444: other
      interfaces:
        a-edge-1.example:
          eth0: {ipv4: 192.0.2.10, ipv6: "2001:db8::10"}
          eth1:
            ipv4: 192.0.2.11
            tcp_stream_port_services: {25: mxedge-platform}
        a-edge-2.example:
          eth0:
            ipv4: 192.0.2.20
            tcp_stream_port_services: {8443: tlsedge}
  - lb:
      tcp_stream_port_services: {25: mxedge-platform}
      interfaces:
        a-edge-1.example:
          eth0: {ipv4: 192.0.2.10}
`
	interfaces, err := hostLbInterfaces([]byte(servicesYaml), 25)
	if err != nil {
		t.Fatal(err)
	}
	routers := map[string]bool{}
	for _, lbInterface := range interfaces {
		routers[lbInterface.Name] = lbInterface.Router
	}
	want := map[string]bool{"a-edge-1-eth0": true, "a-edge-1-eth1": false, "a-edge-2-eth0": true}
	if !maps.Equal(routers, want) {
		t.Errorf("routers %v, want %v", routers, want)
	}
	// with no version naming mxedge, none is a router
	interfaces, err = hostLbInterfaces([]byte(strings.Replace(servicesYaml, "25: mxedge\n", "25: mxedge-platform\n", 1)), 25)
	if err != nil {
		t.Fatal(err)
	}
	for _, lbInterface := range interfaces {
		if lbInterface.Router {
			t.Errorf("%s is a router with no 25 to mxedge", lbInterface.Name)
		}
	}
}

// A role that is neither api nor edge is never ready, and RunHost runs no block for it.
func TestNewHostRefusesAnUnknownRole(t *testing.T) {
	host := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost()
	engine, err := NewHost(t.Context(), "both", host, &HostSettings{Dns: hostTestSettings(t, nil)}, nil)
	if err == nil || engine.Ready() {
		t.Fatalf("err %v, ready %v", err, engine.Ready())
	}
	if err := RunHost(t.Context(), "both", &HostSettings{Dns: hostTestSettings(t, nil)}, nil, &HostPorts{Status: 80, Dns: 53}); err == nil {
		t.Fatal("RunHost ran a role that is neither")
	}
}

// An interface's name is the one lbmap, sidecar.yml's drained list and the <env>-lb sets give it (TLS-M5-03,
// TLS-M6-01), so lbmap's polls and reports and a drained interface each find the feed's entry: a regression of
// the host/interface form, which matched none of them.
func TestHostLbInterfaceNameIsLbmapsName(t *testing.T) {
	cases := []struct {
		host          string
		interfaceName string
		block         string
		domain        string
	}{
		{host: "main-edge-1", interfaceName: "eth0", block: "main-edge-1.example.com-eth0", domain: "example.com"},
		{host: "main-edge-2.g1", interfaceName: "eth1", block: "main-edge-2.g1.example.com-eth1", domain: "example.com"},
	}
	for _, c := range cases {
		if name, lbmap := hostLbInterfaceName(c.host, c.interfaceName), warp.LbMapInterfaceName(c.block, c.domain); name != lbmap {
			t.Errorf("%s %s: the feed names %q, lbmap %q", c.host, c.interfaceName, name, lbmap)
		}
	}
}

// A bound TCP listener and signed zone cannot make a block ready when the UDP port is occupied.
func TestEdgeHostRequiresItsUdpListenerBeforeReadiness(t *testing.T) {
	occupied, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	engine := &hostTestReadyEngine{}
	options := &sidecarhost.RunOptions{Engine: engine}
	err = runWithHostUdp(t.Context(), options, []netip.AddrPort{netip.MustParseAddrPort("[::1]:0"), occupied.LocalAddr().(*net.UDPAddr).AddrPort()}, func(net.PacketConn) error {
		t.Error("started with an occupied UDP port")
		return nil
	}, func(_ context.Context, options *sidecarhost.RunOptions) error {
		if options.Engine.Ready() || !engine.closed {
			t.Error("binding failure left the signed zone ready or its feed running")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type hostTestReadyEngine struct {
	closed bool
}

func (self *hostTestReadyEngine) Ready() bool { return !self.closed }
func (self *hostTestReadyEngine) Close()      { self.closed = true }
func (self *hostTestReadyEngine) Drain()      {}

// A packet loop ending after startup takes down the block, even if its TCP listener remains healthy.
func TestEdgeHostWithdrawsAfterItsPacketListenerEnds(t *testing.T) {
	started := make(chan struct{})
	bound := make(chan netip.Addr, 2)
	lost := errors.New("synthetic listener loss")
	err := runWithHostUdp(t.Context(), &sidecarhost.RunOptions{Engine: &hostTestReadyEngine{}}, []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:0"), netip.MustParseAddrPort("[::1]:0")}, func(conn net.PacketConn) error {
		bound <- conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		<-started
		return lost
	}, func(ctx context.Context, options *sidecarhost.RunOptions) error {
		if !options.Engine.Ready() {
			t.Fatal("bound edge was not ready")
		}
		first, second := <-bound, <-bound
		if first.Is4() == second.Is4() || !first.IsLoopback() || !second.IsLoopback() {
			t.Errorf("unexpected DNS listeners %v, %v", first, second)
		}
		close(started)
		<-ctx.Done()
		return nil
	})
	if !errors.Is(err, lost) {
		t.Fatalf("lost listener: %v", err)
	}
}

// A fake store holding the test root's SOA and NS at serial 1, and a feed over it naming keys' window.
func newHostTestFeed(t testing.TB, clock *sidecartest.FakeClock, keys *hostTestKeys) *sidecartest.FakeDnsFeed {
	t.Helper()
	store := sidecartest.NewFakeDnsStore(clock, nil)
	ctx := t.Context()
	if err := store.EnsureRoot(ctx, hostTestRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(ctx, &dnsservice.DnsZoneWrite{Root: hostTestRoot, Upserts: []dnsservice.DnsRecordSet{
		{Owner: hostTestRoot, Type: dns.TypeSOA, Ttl: 3600, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{"ns1.zone.example. hostmaster.zone.example. 1 7200 3600 1209600 60"}},
		{Owner: hostTestRoot, Type: dns.TypeNS, Ttl: 86400, Kind: dnsservice.DnsRecordKindSystem, Rdata: []string{"ns1.zone.example."}},
	}}); err != nil {
		t.Fatal(err)
	}
	feed := sidecartest.NewFakeDnsFeed(store, clock, nil, nil)
	feed.SetKeyWindow(keys.window)
	return feed
}

// Waits until the edge serves the test root at serial 1 or later.
func awaitHostTestServed(t testing.TB, edgeHost *EdgeHost) {
	t.Helper()
	for {
		serial, changed := edgeHost.ServedSerial(hostTestRoot)
		if 1 <= serial {
			return
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatal("the edge never served the feed's snapshot")
		}
	}
}

// A unix socket path short enough for every system's bound, removed when the test ends.
func hostTestSocket(t testing.TB) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "dnssig")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	return filepath.Join(directory, "s.sock")
}

// Every RRSIG in reply verifies under zsk, and there is at least one.
func hostTestWantSigned(t testing.TB, reply *dns.Msg, zsk *dns.DNSKEY) {
	t.Helper()
	signed := 0
	for _, section := range [][]dns.RR{reply.Answer, reply.Ns} {
		rrsets := map[string][]dns.RR{}
		for _, record := range section {
			if _, ok := record.(*dns.RRSIG); !ok {
				key := dns.CanonicalName(record.Header().Name) + " " + dns.TypeToString[record.Header().Rrtype]
				rrsets[key] = append(rrsets[key], record)
			}
		}
		for _, record := range section {
			if rrsig, ok := record.(*dns.RRSIG); ok {
				key := dns.CanonicalName(rrsig.Hdr.Name) + " " + dns.TypeToString[rrsig.TypeCovered]
				if err := rrsig.Verify(zsk, rrsets[key]); err != nil {
					t.Errorf("%s: %v", key, err)
				}
				signed += 1
			}
		}
	}
	if signed == 0 {
		t.Errorf("nothing signed: %v", reply)
	}
}

// With dns.yml naming signer.socket, the edge signs through the host's signer, which alone holds the ZSK
// (owner decision 809): its secret directory has no ZSK file, it becomes ready on the signer's checks, and its
// answers verify under the window's ZSK.
func TestEdgeHostSignsThroughItsHostsSigner(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	keys := newHostTestKeys(t, clock.Now())
	settings := hostTestSettings(t, keys)
	settings.Signer.Socket = hostTestSocket(t)
	// the socket's deadlines read the wall clock, so a bound past any test's load
	settings.Signer.TimeoutMilliseconds = 60 * 1000
	settings.Signing.JitterSeconds = 0
	signerHost := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil).ServiceHost()
	signerHost.Redis = nil
	signer, err := NewSignerHost(t.Context(), signerHost, &HostSettings{
		Dns:             settings,
		SecretDirectory: hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer signer.Close()
	if !signer.Ready() {
		t.Fatal("the signer is not ready with its key and socket")
	}

	host := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil).ServiceHost()
	host.Redis = nil
	engine, err := NewEdgeHost(t.Context(), host, &HostSettings{
		Dns:               settings,
		SecretDirectory:   hostTestSecrets(t, nil),
		SnapshotDirectory: t.TempDir(),
	}, &HostDeps{Feed: newHostTestFeed(t, clock, keys), ProbeDialer: hostTestDialer{}, RouteProbes: hostTestRouteProbes{}})
	if err != nil {
		t.Fatal(err)
	}
	edgeHost := engine.(*EdgeHost)
	defer edgeHost.Close()
	if edgeHost.signerClient == nil {
		t.Fatal("the edge signs in its own process with signer.socket set")
	}
	awaitHostTestServed(t, edgeHost)
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go edgeHost.ServeUdp(conn)
	query := &dns.Msg{}
	query.SetQuestion(hostTestRoot, dns.TypeSOA)
	query.SetEdns0(dns.DefaultMsgSize, true)
	reply, _, err := (&dns.Client{Net: "udp"}).ExchangeContext(t.Context(), query, conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 2 {
		t.Fatalf("reply %v", reply)
	}
	hostTestWantSigned(t, reply, keys.zskRecord)
}

// The edge's default bearer is the class's one file, internal-dnsedge.yml (owner decision 810), which its feed
// sends to the block; with no such file the edge does not start.
func TestEdgeHostReadsTheClassBearerByDefault(t *testing.T) {
	keys := newHostTestKeys(t, sidecartest.DefaultClockStart())
	bearer := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))
	authorizations := make(chan string, 64)
	block := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case authorizations <- request.Header.Get("Authorization"):
		default:
		}
		http.Error(writer, "not today", http.StatusServiceUnavailable)
	}))
	defer block.Close()
	host := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost()
	host.Redis = nil
	engine, err := NewEdgeHost(t.Context(), host, &HostSettings{
		Dns: hostTestSettings(t, keys),
		SecretDirectory: hostTestSecrets(t, map[string]string{
			HostZskFileName:        keys.zskRecord.PrivateKeyString(keys.zsk),
			HostCredentialFileName: "current: " + bearer + "\n",
		}),
		ApiUrl:            block.URL,
		SnapshotDirectory: t.TempDir(),
	}, &HostDeps{ProbeDialer: hostTestDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	select {
	case authorization := <-authorizations:
		if authorization != "Bearer "+bearer {
			t.Errorf("the feed sent %q", authorization)
		}
	case <-t.Context().Done():
		t.Fatal("the feed never asked the block")
	}

	engine, err = NewEdgeHost(t.Context(), host, &HostSettings{
		Dns:               hostTestSettings(t, keys),
		SecretDirectory:   hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
		ApiUrl:            block.URL,
		SnapshotDirectory: t.TempDir(),
	}, &HostDeps{ProbeDialer: hostTestDialer{}})
	if err == nil || !strings.Contains(err.Error(), "credential") || engine.Ready() {
		t.Errorf("with no class bearer: %v, ready %v", err, engine.Ready())
	}
}

// Takes every report, handing each to the test.
type hostTestReports struct {
	reports chan *dnsservice.DnsRouteProbeReport
}

// Hands report to the test, or drops it while the test has not taken the last.
func (self *hostTestReports) RouteProbes(ctx context.Context, report *dnsservice.DnsRouteProbeReport) error {
	select {
	case self.reports <- report:
	default:
	}
	return nil
}

// An edge given its host and block posts its report under them every round, from its first, with its signer
// up while it signs in its own process; one given a host and no block does not start.
func TestEdgeHostPostsItsReportUnderItsHostAndBlock(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	keys := newHostTestKeys(t, clock.Now())
	host := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil).ServiceHost()
	host.Redis = nil
	reports := &hostTestReports{reports: make(chan *dnsservice.DnsRouteProbeReport, 16)}
	engine, err := NewEdgeHost(t.Context(), host, &HostSettings{
		Dns:               hostTestSettings(t, keys),
		SecretDirectory:   hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
		SnapshotDirectory: t.TempDir(),
		Host:              "a-edge-1",
		Block:             "g1",
	}, &HostDeps{Feed: newHostTestFeed(t, clock, keys), ProbeDialer: hostTestDialer{}, RouteProbes: reports})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	select {
	case report := <-reports.reports:
		if report.Host != "a-edge-1" || report.Block != "g1" || !report.SignerUp || len(report.Served) != 1 || report.Served[0].Root != hostTestRoot {
			t.Errorf("report %+v", report)
		}
	case <-t.Context().Done():
		t.Fatal("no report")
	}

	engine, err = NewEdgeHost(t.Context(), host, &HostSettings{
		Dns:               hostTestSettings(t, keys),
		SecretDirectory:   hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
		SnapshotDirectory: t.TempDir(),
		Host:              "a-edge-1",
	}, &HostDeps{Feed: newHostTestFeed(t, clock, keys), ProbeDialer: hostTestDialer{}, RouteProbes: reports})
	if err == nil || engine.Ready() {
		t.Errorf("a host with no block: %v, ready %v", err, engine.Ready())
	}
}

// The handler the edge gives connect's WhoDis decoder answers each query it is handed to the query's source on
// the socket the decoder read it from: the zone's signed, a name in no root REFUSED.
func TestEdgeHostAnswersTheDecodersQueriesOnItsSocket(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	keys := newHostTestKeys(t, clock.Now())
	host := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil).ServiceHost()
	host.Redis = nil
	engine, err := NewEdgeHost(t.Context(), host, &HostSettings{
		Dns:               hostTestSettings(t, keys),
		SecretDirectory:   hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
		SnapshotDirectory: t.TempDir(),
	}, &HostDeps{Feed: newHostTestFeed(t, clock, keys), ProbeDialer: hostTestDialer{}, RouteProbes: hostTestRouteProbes{}})
	if err != nil {
		t.Fatal(err)
	}
	edgeHost := engine.(*EdgeHost)
	defer edgeHost.Close()
	awaitHostTestServed(t, edgeHost)
	decoderSocket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer decoderSocket.Close()
	resolver, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	handler := edgeHost.DnsOtherHandler(decoderSocket)
	ask := func(name string, rrType uint16) *dns.Msg {
		t.Helper()
		query := &dns.Msg{}
		query.SetQuestion(name, rrType)
		query.SetEdns0(dns.DefaultMsgSize, true)
		data, err := query.Pack()
		if err != nil {
			t.Fatal(err)
		}
		handler(data, resolver.LocalAddr())
		if err := resolver.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
		buffer := make([]byte, dns.MaxMsgSize)
		count, from, err := resolver.ReadFrom(buffer)
		if err != nil {
			t.Fatal(err)
		}
		if from.String() != decoderSocket.LocalAddr().String() {
			t.Errorf("answered from %v, not the decoder's socket", from)
		}
		reply := &dns.Msg{}
		if err := reply.Unpack(buffer[:count]); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if reply := ask(hostTestRoot, dns.TypeSOA); reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 2 {
		t.Errorf("the zone's SOA %v", reply)
	} else {
		hostTestWantSigned(t, reply, keys.zskRecord)
	}
	if reply := ask("www.other.example.", dns.TypeA); reply.Rcode != dns.RcodeRefused {
		t.Errorf("a name in no root %v", reply)
	}
}

// The API reads each NS's served serial from every block's report (QD-1458's sixth answer), kept on a Store's
// Redis, unless a test or a local authority gives its own reader; a store with no Redis keeps no report and
// reads each NS's SOA at its glue, as before the reports.
func TestApiHostReadsEachNsFromTheBlocksReports(t *testing.T) {
	fakeHost := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil)
	store, err := NewStore(fakeHost.ServiceHost().Redis)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	settings := hostTestSettings(t, nil)
	reports, err := hostApiEdgeReports(store, &HostDeps{})
	if err != nil || reports == nil {
		t.Fatalf("a Store's reports %v %v", reports, err)
	}
	if _, ok := hostApiSoaReader(settings, &HostDeps{}, reports, nil).(*dnsservice.DnsReportedSoaReader); !ok {
		t.Error("with reports, an NS's serial is not read from them")
	}
	given := hostTestServedSoaReader{}
	if reader := hostApiSoaReader(settings, &HostDeps{SoaReader: given}, reports, nil); reader != given {
		t.Error("a given reader was replaced")
	}
	fakeStore := sidecartest.NewFakeDnsStore(nil, nil)
	if reports, err := hostApiEdgeReports(fakeStore, &HostDeps{}); err != nil || reports != nil {
		t.Errorf("a store with no Redis keeps reports %v %v", reports, err)
	}
	if reader := hostApiSoaReader(settings, &HostDeps{}, nil, nil); reader == nil {
		t.Error("with no reports, no reader")
	} else if _, reported := reader.(*dnsservice.DnsReportedSoaReader); reported {
		t.Error("with no reports, an NS's serial is read from reports")
	}
}

// Reads every NS at serial 1.
type hostTestServedSoaReader struct{}

// Serial 1, for every root and NS.
func (hostTestServedSoaReader) ReadSoa(ctx context.Context, root string, ns string) (uint32, error) {
	return 1, nil
}
