package acceptance

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026/proxy/flowtrace"
	"github.com/urnetwork/userwireguard/v2026/tun/tuntest"
)

// The OpenVPN client against the proxy repo's OpenVPN bridge, in process, on
// loopback UDP and TCP. The bridge's tunnel goes into a stand-in hosted device
// that leads to an isolated netstack at 1.1.1.1, the resolver the bridge
// pushes, which answers DNS and serves an HTTP origin. No production, no root
// and no openvpn binary.

// openVPNTestPKI is a CA, the server's certificate and a tls-crypt-v2 server
// key, made for one test, and the issuer of its profiles.
type openVPNTestPKI struct {
	caCertPEM     []byte
	caKeyPEM      []byte
	serverCertPEM []byte
	serverKeyPEM  []byte
	serverKey     *proxy.OpenVpnTlsCryptV2ServerKey
	issuer        *proxy.OpenVpnIssuer
}

func newOpenVPNTestPKI(t *testing.T) *openVPNTestPKI {
	t.Helper()
	now := time.Now()
	caCertPEM, caKeyPEM, err := proxy.GenerateOpenVpnCa("URnetwork OpenVPN acceptance test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	serverCertPEM, serverKeyPEM, err := proxy.IssueOpenVpnServerCertificate(caCertPEM, caKeyPEM, now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := proxy.NewOpenVpnIssuer(caCertPEM, caKeyPEM, serverKey.Pem(), proxy.OpenVpnProfileTls{})
	if err != nil {
		t.Fatal(err)
	}
	return &openVPNTestPKI{
		caCertPEM:     caCertPEM,
		caKeyPEM:      caKeyPEM,
		serverCertPEM: serverCertPEM,
		serverKeyPEM:  serverKeyPEM,
		serverKey:     serverKey,
		issuer:        issuer,
	}
}

// issue makes a profile for the server and port as the api returns it: every
// field.
func (p *openVPNTestPKI) issue(t *testing.T, serverName string, port int, transport string) (*openVPNProfileResult, proxy.OpenVpnProfileId, [32]byte) {
	t.Helper()
	var profileID proxy.OpenVpnProfileId
	copy(profileID[:], connect.NewId().Bytes())
	issued, err := p.issuer.IssueProfile(profileID, serverName, port, transport, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return &openVPNProfileResult{
		ProfileID:      profileID.String(),
		ServerName:     serverName,
		Port:           port,
		Transport:      transport,
		Ovpn:           issued.Ovpn,
		CACert:         issued.CaCertPem,
		ClientCert:     issued.ClientCertPem,
		ClientKey:      issued.ClientKeyPem,
		TLSCryptV2Key:  issued.TlsCryptV2KeyPem,
		VerifyX509Name: proxy.OpenVpnServerName,
		DataCipher:     proxy.OpenVpnDataCipher,
		TLSVersionMin:  "1.3",
	}, profileID, issued.CertificateSha256
}

// openVPNTestDevice stands in for the proxy's hosted device: the bridge sends
// the tunnel's packets into the internet netstack, and the stack's packets to
// the attached tunnel address come back, as the device's return path does.
type openVPNTestDevice struct {
	ctx         context.Context
	internet    *tuntest.ChannelTUN
	lock        sync.Mutex
	receiveAddr netip.Addr
	receive     chan []byte
	opens       atomic.Int64
}

func (d *openVPNTestDevice) Active() bool         { return d.ctx.Err() == nil }
func (d *openVPNTestDevice) UpdateActivity() bool { return d.ctx.Err() == nil }
func (d *openVPNTestDevice) Cancel()              {}

func (d *openVPNTestDevice) SetReceive(receive chan []byte) {
	d.SetReceiveForAddress(netip.Addr{}, receive)
}

func (d *openVPNTestDevice) SetReceiveForAddress(addr netip.Addr, receive chan []byte) {
	d.lock.Lock()
	defer d.lock.Unlock()
	if receive == nil {
		addr = netip.Addr{}
	}
	d.receiveAddr = addr
	d.receive = receive
}

func (d *openVPNTestDevice) attached() netip.Addr {
	d.lock.Lock()
	defer d.lock.Unlock()
	return d.receiveAddr
}

// Send takes a packet the bridge borrows, so it is copied.
func (d *openVPNTestDevice) Send(packet []byte) bool {
	select {
	case d.internet.Inbound <- bytes.Clone(packet):
		return true
	case <-d.ctx.Done():
		return false
	}
}

func (d *openVPNTestDevice) run() {
	for {
		select {
		case <-d.ctx.Done():
			return
		case packet := <-d.internet.Outbound:
			d.lock.Lock()
			receive, addr := d.receive, d.receiveAddr
			d.lock.Unlock()
			if receive == nil || len(packet) < 20 || netip.AddrFrom4([4]byte(packet[16:20])) != addr {
				continue
			}
			select {
			case receive <- connect.MessagePoolCopy(packet):
			default:
			}
		}
	}
}

// openVPNTestBridge is the bridge on loopback UDP and TCP with the internet
// behind its device.
type openVPNTestBridge struct {
	pki     *openVPNTestPKI
	bridge  *proxy.OpenVpnProxy
	device  *openVPNTestDevice
	udpPort int
	tcpPort int
	udpDNS  *atomic.Int64
	tcpDNS  *atomic.Int64
	origin  *atomic.Int64
}

func newOpenVPNTestBridge(t *testing.T, truncateUDP bool, notFound bool, configure func(*openVPNTestPKI, *proxy.OpenVpnProxySettings)) *openVPNTestBridge {
	t.Helper()
	pki := newOpenVPNTestPKI(t)
	certificate, clientCAs, serverKeys, _, err := proxy.OpenVpnServerTrust(pki.caCertPEM, pki.serverCertPEM, pki.serverKeyPEM, pki.serverKey.Pem())
	if err != nil {
		t.Fatal(err)
	}
	settings := proxy.DefaultOpenVpnProxySettings()
	settings.Certificate = certificate
	settings.ClientCas = clientCAs
	settings.TlsCryptV2ServerKeys = serverKeys
	settings.Log = connect.NewNoopLogger()
	if configure != nil {
		configure(pki, settings)
	}

	ctx, cancel := context.WithCancel(context.Background())
	internetTUN := tuntest.NewChannelTUN()
	internet, err := newWireGuardStack(ctx, netip.MustParseAddr("1.1.1.1"), 1280, internetTUN)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	device := &openVPNTestDevice{ctx: ctx, internet: internetTUN}
	go device.run()

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	tcpListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		udpConn.Close()
		cancel()
		t.Fatal(err)
	}
	bridge := proxy.NewOpenVpnProxy(ctx, settings)
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = bridge.Serve([]*net.UDPConn{udpConn}, []net.Listener{tcpListener})
	}()
	t.Cleanup(func() {
		_ = bridge.Close()
		cancel()
		<-served
		internet.Close()
	})
	b := &openVPNTestBridge{
		pki:     pki,
		bridge:  bridge,
		device:  device,
		udpPort: udpConn.LocalAddr().(*net.UDPAddr).Port,
		tcpPort: tcpListener.Addr().(*net.TCPAddr).Port,
	}
	b.udpDNS, b.tcpDNS, b.origin = serveAcceptanceInternet(t, internet, truncateUDP, notFound)
	return b
}

func (b *openVPNTestBridge) port(transport string) int {
	if transport == proxy.OpenVpnTransportTcp {
		return b.tcpPort
	}
	return b.udpPort
}

// addProfile issues a profile on the transport and adds it to the bridge for
// the proxy, with the test device.
func (b *openVPNTestBridge) addProfile(t *testing.T, transport string, proxyKey string) (*openVPNProfileResult, proxy.OpenVpnProfileId) {
	t.Helper()
	issued, profileID, certificateSha256 := b.pki.issue(t, "127.0.0.1", b.port(transport), transport)
	b.bridge.AddClients(&proxy.OpenVpnClient{
		ProfileId:         profileID,
		Transport:         transport,
		CertificateSha256: certificateSha256,
		ProxyKey:          proxyKey,
		Tun: func() (proxy.WgTun, error) {
			b.device.opens.Add(1)
			return b.device, nil
		},
	})
	return issued, profileID
}

// openVPNTestSettings are the client's timers shortened for loopback.
func openVPNTestSettings() openVPNClientSettings {
	settings := defaultOpenVPNClientSettings()
	settings.firstAnswerTimeout = 2 * time.Second
	settings.handshakeTimeout = 15 * time.Second
	settings.retransmitTimeout = 200 * time.Millisecond
	settings.retransmitMaxTimeout = time.Second
	settings.maintenanceInterval = 20 * time.Millisecond
	return settings
}

// connect parses the issued profile strictly and establishes the client.
func openVPNTestConnect(t *testing.T, issued *openVPNProfileResult, settings openVPNClientSettings) (*wireGuardDiagnosticTransport, func()) {
	t.Helper()
	profile, err := parseIssuedOpenVPNProfile(issued, issued.Transport)
	if err != nil {
		t.Fatal(err)
	}
	transport, closeTransport, err := newOpenVPNTransport(context.Background(), profile, settings, 20*time.Second, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeTransport)
	return transport, closeTransport
}

func openVPNTestSession(t *testing.T, transport *wireGuardDiagnosticTransport) *openVPNSession {
	t.Helper()
	session, ok := transport.link.(*openVPNSession)
	if !ok {
		t.Fatalf("transport link is %T, not an OpenVPN session", transport.link)
	}
	return session
}

func openVPNTestGet(client *http.Client, target string) (int, error) {
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	request.Close = true
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	response.Body.Close()
	return response.StatusCode, nil
}

func waitForOpenVPNCondition(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The issued profile connects over each transport: TLS 1.3 with
// X25519MLKEM768, the push, the tunnel address the bridge attached, and HTTP
// both to an address and to a name the pushed resolver answers through the
// tunnel, never the host's. A UDP client's exit ends its session at once.
func TestOpenVPNClientCarriesTrafficOverUDPAndTCP(t *testing.T) {
	for _, transport := range []string{proxy.OpenVpnTransportUdp, proxy.OpenVpnTransportTcp} {
		t.Run(transport, func(t *testing.T) {
			hostLookups := failAcceptanceHostDNS(t)
			bridge := newOpenVPNTestBridge(t, false, false, nil)
			issued, _ := bridge.addProfile(t, transport, "proxy-acceptance")
			client, closeClient := openVPNTestConnect(t, issued, openVPNTestSettings())
			session := openVPNTestSession(t, client)
			if session.tlsState.Version != tls.VersionTLS13 || session.tlsState.CurveID != tls.X25519MLKEM768 {
				t.Fatalf("negotiated %x with %s", session.tlsState.Version, session.tlsState.CurveID)
			}
			if client.stack.tunnelName() != openVPNTransportLabel(transport) || client.stack.dnsServer != netip.MustParseAddr("1.1.1.1") {
				t.Fatalf("netstack is %s with resolver %s", client.stack.tunnelName(), client.stack.dnsServer)
			}
			httpClient := &http.Client{Transport: client, Timeout: 5 * time.Second}
			for _, target := range []string{"http://1.1.1.1/", "http://acceptance-dns.invalid/"} {
				status, err := openVPNTestGet(httpClient, target)
				if err != nil || status != http.StatusNoContent {
					t.Fatalf("%s = %d, %v", target, status, err)
				}
			}
			if hostLookups.Load() != 0 || bridge.udpDNS.Load() == 0 || bridge.origin.Load() != 2 {
				t.Fatalf("host DNS=%d tunnel DNS=%d origin=%d", hostLookups.Load(), bridge.udpDNS.Load(), bridge.origin.Load())
			}
			if attached := bridge.device.attached(); attached != client.stack.clientIPv4 {
				t.Fatalf("the bridge attached %s, the client was pushed %s", attached, client.stack.clientIPv4)
			}
			stats := bridge.bridge.Stats()
			if stats.Established != 1 || stats.PacketsFromClient == 0 || stats.PacketsToClient == 0 || stats.KeyExchanges["X25519MLKEM768"] != 1 {
				t.Fatalf("bridge stats = %+v", stats)
			}

			closeClient()
			waitForOpenVPNCondition(t, 5*time.Second, "the bridge to end the session", func() bool {
				return bridge.bridge.SessionCount() == 0
			})
			if exits := bridge.bridge.Stats().ClientExits; (transport == proxy.OpenVpnTransportUdp) != (exits == 1) {
				t.Fatalf("%s client exits = %d", transport, exits)
			}
		})
	}
}

// A truncated UDP answer falls back to DNS over TCP, inside the tunnel.
func TestOpenVPNProfileDNSFallsBackToTCPInsideTunnel(t *testing.T) {
	hostLookups := failAcceptanceHostDNS(t)
	bridge := newOpenVPNTestBridge(t, true, false, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	status, err := openVPNTestGet(&http.Client{Transport: client, Timeout: 5 * time.Second}, "http://acceptance-dns.invalid/")
	if err != nil || status != http.StatusNoContent || hostLookups.Load() != 0 || bridge.udpDNS.Load() == 0 || bridge.tcpDNS.Load() == 0 || bridge.origin.Load() != 1 {
		t.Fatalf("status=%d err=%v host DNS=%d tunnel UDP/TCP=%d/%d origin=%d", status, err, hostLookups.Load(), bridge.udpDNS.Load(), bridge.tcpDNS.Load(), bridge.origin.Load())
	}
}

// The pushed resolver's NXDOMAIN is the answer: no host lookup, and the error
// names the resolver that answered.
func TestOpenVPNTunnelDNSFailureDoesNotFallBackToHost(t *testing.T) {
	hostLookups := failAcceptanceHostDNS(t)
	bridge := newOpenVPNTestBridge(t, false, true, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	_, err := openVPNTestGet(&http.Client{Transport: client, Timeout: 5 * time.Second}, "http://acceptance-dns.invalid/")
	var dnsError *net.DNSError
	if !errors.As(err, &dnsError) || !dnsError.IsNotFound || dnsError.Server != "1.1.1.1:53" {
		t.Fatalf("expected tunneled NXDOMAIN attributed to the pushed resolver, got %v", err)
	}
	if hostLookups.Load() != 0 || bridge.udpDNS.Load() == 0 || bridge.origin.Load() != 0 {
		t.Fatalf("host DNS=%d tunnel DNS=%d origin=%d", hostLookups.Load(), bridge.udpDNS.Load(), bridge.origin.Load())
	}
	for _, want := range []string{"OpenVPN UDP inner packet trace", "OpenVPN UDP outer link trace", "session=established(key=0", "OpenVPN UDP DNS metadata frozen=true", "not_found=1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("DNS failure %q lacks %q", err, want)
		}
	}
}

// The request diagnostics of the OpenVPN netstack are WireGuard's, named for
// the tunnel: a successful exchange through the real resolver shows matched
// tuples and delivered reads.
func TestOpenVPNDNSMetadataRealResolver(t *testing.T) {
	bridge := newOpenVPNTestBridge(t, false, false, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportTcp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://acceptance-dns.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	body, ok := response.Body.(*wireGuardDiagnosticBody)
	if !ok {
		t.Fatal("missing diagnostic body")
	}
	text := body.dnsTrace
	response.Body.Close()
	dnsTraceContains(t, text, "OpenVPN TCP DNS metadata frozen=true", "packet_observed_before_injection=[{proto=17", "active_dns_tuple=matched", "success=1 not_found=0")
	if strings.Contains(text, "with_data=0") {
		t.Fatal("a successful DNS exchange had no delivered reads")
	}
}

// A request that fails in tunnel DNS does not borrow the target of the one
// before it, as for WireGuard.
func TestOpenVPNDNSFailureDoesNotReusePreviousRequestTarget(t *testing.T) {
	failAcceptanceHostDNS(t)
	bridge := newOpenVPNTestBridge(t, false, true, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	httpClient := &http.Client{Transport: client, Timeout: 5 * time.Second}
	if status, err := openVPNTestGet(httpClient, "http://1.1.1.1/"); err != nil || status != http.StatusNoContent {
		t.Fatalf("positive control = %d, %v", status, err)
	}
	_, err := openVPNTestGet(httpClient, "http://acceptance-dns.invalid/")
	if err == nil || !strings.Contains(err.Error(), "target=unavailable") || strings.Contains(err.Error(), "target=1.1.1.1:80") || strings.Contains(err.Error(), "tcp_recent=[") {
		t.Fatalf("DNS-failed request retained the previous origin: %v", err)
	}
}

// The readiness window over real OpenVPN requests names the tunnel and keeps
// every attempt.
func TestOpenVPNDNSReadinessWindowNamesTheTunnel(t *testing.T) {
	failAcceptanceHostDNS(t)
	bridge := newOpenVPNTestBridge(t, false, true, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	waits := 0
	count, err := probeHTTPSCampaign(context.Background(), "OpenVPN UDP", "http://acceptance-dns.invalid/", client, time.Minute, 0, time.Second,
		func(_ context.Context, duration time.Duration) error {
			waits++
			if duration != readinessRetryInterval {
				t.Fatal("diagnostics changed the readiness retry policy")
			}
			if waits == 2 {
				return context.DeadlineExceeded
			}
			return nil
		}, nil, nil)
	if count != 0 || err == nil || waits != 2 {
		t.Fatalf("readiness = %d successes, %d waits, %v", count, waits, err)
	}
	dnsTraceContains(t, err.Error(), "OpenVPN UDP path did not reach the HTTPS target", "OpenVPN UDP DNS readiness window frozen=true", "started=2 frozen_attempts=2", "a1{", "a2{")
}

// The DNS flow trace takes the OpenVPN tunnel's resolver queries as it takes
// WireGuard's.
func TestFlowTraceDNSRealOpenVPNRequestCorrelation(t *testing.T) {
	failAcceptanceHostDNS(t)
	bridge := newOpenVPNTestBridge(t, false, false, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	trace := &httpsRequestTrace{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, httpsRequestTraceContextKey{}, trace)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://acceptance-dns.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	wrapper := flowTraceTransport{protocol: "openvpn", transport: client, trace: &flowTraceClient{dnsEnabled: true}}
	response, err := wrapper.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	trace.stateLock.Lock()
	queries := append([]flowtrace.DnsQuery(nil), trace.dnsQueries...)
	trace.stateLock.Unlock()
	if len(queries) == 0 {
		t.Fatal("the OpenVPN request published no resolver queries")
	}
	for _, query := range queries {
		if query.LocalPort == 0 || query.Resolver != netip.MustParseAddrPort("1.1.1.1:53") || query.Active {
			t.Fatalf("resolver key missing or resurrected after close: %+v", query)
		}
	}
}

// The client renegotiates its keys as a stock client does every reneg-sec,
// here every 300 milliseconds, past the key id's wrap, and the tunnel carries
// requests throughout, in one session.
func TestOpenVPNClientRenegotiatesPastTheKeyIDWrap(t *testing.T) {
	bridge := newOpenVPNTestBridge(t, false, false, nil)
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	settings := openVPNTestSettings()
	settings.renegotiateAfter = 300 * time.Millisecond
	settings.keyTransition = 2 * time.Second
	settings.keyPromotion = 200 * time.Millisecond
	client, _ := openVPNTestConnect(t, issued, settings)
	session := openVPNTestSession(t, client)
	httpClient := &http.Client{Transport: client, Timeout: 5 * time.Second}
	renegotiations := func() int {
		session.lock.Lock()
		defer session.lock.Unlock()
		return session.renegotiations
	}
	deadline := time.Now().Add(30 * time.Second)
	requests := 0
	for renegotiations() < 9 || requests < 10 {
		if time.Now().After(deadline) {
			t.Fatalf("renegotiations=%d requests=%d bridge=%+v", renegotiations(), requests, bridge.bridge.Stats())
		}
		if status, err := openVPNTestGet(httpClient, "http://1.1.1.1/"); err != nil || status != http.StatusNoContent {
			t.Fatalf("request %d after %d renegotiations = %d, %v", requests, renegotiations(), status, err)
		}
		requests++
		time.Sleep(50 * time.Millisecond)
	}
	if err := session.endError(); err != nil {
		t.Fatalf("the session ended: %v", err)
	}
	stats := bridge.bridge.Stats()
	if stats.Renegotiations < 9 || stats.Established != 1 || bridge.bridge.SessionCount() != 1 {
		t.Fatalf("bridge stats = %+v sessions=%d", stats, bridge.bridge.SessionCount())
	}
}

// A profile the server does not hold, a revoked one here, gets no answer: over
// UDP the attempts see nothing, over TCP the server closes the connection.
// The attempts repeat until the window ends.
func TestOpenVPNClientGetsNoAnswerForAProfileTheServerDoesNotHold(t *testing.T) {
	for _, test := range []struct {
		transport string
		want      string
	}{
		{proxy.OpenVpnTransportUdp, "no answer from the OpenVPN UDP server"},
		{proxy.OpenVpnTransportTcp, "OpenVPN TCP link closed"},
	} {
		t.Run(test.transport, func(t *testing.T) {
			bridge := newOpenVPNTestBridge(t, false, false, nil)
			issued, profileID := bridge.addProfile(t, test.transport, "proxy-acceptance")
			bridge.bridge.RemoveClients(profileID)
			profile, err := parseIssuedOpenVPNProfile(issued, test.transport)
			if err != nil {
				t.Fatal(err)
			}
			settings := openVPNTestSettings()
			settings.firstAnswerTimeout = 500 * time.Millisecond
			_, _, err = newOpenVPNTransport(context.Background(), profile, settings, 5*time.Second, nil)
			if err == nil || !strings.Contains(err.Error(), "did not establish within 5s") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("revoked profile = %v", err)
			}
			if bridge.bridge.Stats().Established != 0 {
				t.Fatal("the bridge established a revoked profile's session")
			}
		})
	}
}

// What the server refuses after TLS reaches the client as AUTH_FAILED with
// its reason, and is not retried.
func TestOpenVPNClientReportsAuthFailed(t *testing.T) {
	bridge := newOpenVPNTestBridge(t, false, false, func(_ *openVPNTestPKI, settings *proxy.OpenVpnProxySettings) {
		settings.AuthorizeClient = func(*proxy.OpenVpnClient) error {
			return errors.New("OpenVPN is a UR Pro feature, and this proxy's network does not have UR Pro")
		}
	})
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	profile, err := parseIssuedOpenVPNProfile(issued, proxy.OpenVpnTransportUdp)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, _, err = newOpenVPNTransport(context.Background(), profile, openVPNTestSettings(), 20*time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "OpenVPN UDP session failed") || !strings.Contains(err.Error(), "AUTH_FAILED,OpenVPN is a UR Pro feature") {
		t.Fatalf("refused session = %v", err)
	}
	if 10*time.Second < time.Since(started) {
		t.Fatalf("a refusal was retried for %s", time.Since(started))
	}
}

// A server that will not take X25519MLKEM768 from a client that offers it is
// outside the locked profile.
func TestOpenVPNClientRefusesAClassicalKeyExchange(t *testing.T) {
	bridge := newOpenVPNTestBridge(t, false, false, func(_ *openVPNTestPKI, settings *proxy.OpenVpnProxySettings) {
		settings.CurvePreferences = []tls.CurveID{tls.X25519}
	})
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportTcp, "proxy-acceptance")
	profile, err := parseIssuedOpenVPNProfile(issued, proxy.OpenVpnTransportTcp)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = newOpenVPNTransport(context.Background(), profile, openVPNTestSettings(), 20*time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "the key exchange was X25519 although the client offered X25519MLKEM768 first") {
		t.Fatalf("classical key exchange = %v", err)
	}
}

// A server certificate of the profile's CA that is not named
// urnetwork-openvpn fails the handshake (verify-x509-name).
func TestOpenVPNClientRefusesAnotherServerName(t *testing.T) {
	bridge := newOpenVPNTestBridge(t, false, false, func(pki *openVPNTestPKI, settings *proxy.OpenVpnProxySettings) {
		settings.Certificate = openVPNTestServerCertificate(t, pki, "other-server")
	})
	issued, _ := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	profile, err := parseIssuedOpenVPNProfile(issued, proxy.OpenVpnTransportUdp)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = newOpenVPNTransport(context.Background(), profile, openVPNTestSettings(), 20*time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "TLS handshake") || !strings.Contains(err.Error(), proxy.OpenVpnServerName) {
		t.Fatalf("another server name = %v", err)
	}
}

// openVPNTestServerCertificate is a server certificate of the test CA under
// another name.
func openVPNTestServerCertificate(t *testing.T, pki *openVPNTestPKI, name string) tls.Certificate {
	t.Helper()
	caBlock, _ := pem.Decode(pki.caCertPEM)
	keyBlock, _ := pem.Decode(pki.caKeyPEM)
	if caBlock == nil || keyBlock == nil {
		t.Fatal("test CA does not decode")
	}
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caKey, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// The server's end of a live session reaches the requests that follow: a
// revoked profile's AUTH_FAILED is the reason they fail, at once.
func TestOpenVPNSessionEndsWithTheServersReason(t *testing.T) {
	bridge := newOpenVPNTestBridge(t, false, false, nil)
	issued, profileID := bridge.addProfile(t, proxy.OpenVpnTransportUdp, "proxy-acceptance")
	client, _ := openVPNTestConnect(t, issued, openVPNTestSettings())
	session := openVPNTestSession(t, client)
	httpClient := &http.Client{Transport: client, Timeout: 5 * time.Second}
	if status, err := openVPNTestGet(httpClient, "http://1.1.1.1/"); err != nil || status != http.StatusNoContent {
		t.Fatalf("before the revoke = %d, %v", status, err)
	}
	bridge.bridge.RemoveClients(profileID)
	waitForOpenVPNCondition(t, 5*time.Second, "the session to end", func() bool {
		return session.endError() != nil
	})
	started := time.Now()
	_, err := openVPNTestGet(httpClient, "http://1.1.1.1/")
	if err == nil || !strings.Contains(err.Error(), "the OpenVPN UDP session ended: the server ended the session: AUTH_FAILED,this profile was revoked") {
		t.Fatalf("after the revoke = %v", err)
	}
	if time.Second < time.Since(started) {
		t.Fatalf("an ended session's request took %s to fail", time.Since(started))
	}
	if state := session.state(); !strings.Contains(state, "ended(the server ended the session: AUTH_FAILED,this profile was revoked)") {
		t.Fatalf("session state = %s", state)
	}
}

// Errors of the client name the proxy host as the WireGuard path's do, but
// never the endpoint's address and port, a key, or the profile.
func TestOpenVPNClientErrorsNameNoEndpointOrSecret(t *testing.T) {
	pki := newOpenVPNTestPKI(t)
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := listener.LocalAddr().(*net.UDPAddr).Port
	// a port nothing serves: reads report the refusal ICMP brings, if any
	listener.Close()
	issued, profileID, _ := pki.issue(t, "127.0.0.1", port, proxy.OpenVpnTransportUdp)
	profile, err := parseIssuedOpenVPNProfile(issued, proxy.OpenVpnTransportUdp)
	if err != nil {
		t.Fatal(err)
	}
	settings := openVPNTestSettings()
	settings.firstAnswerTimeout = 300 * time.Millisecond
	_, _, err = newOpenVPNTransport(context.Background(), profile, settings, 3*time.Second, nil)
	if err == nil {
		t.Fatal("a closed port answered")
	}
	for _, secret := range []string{fmt.Sprintf(":%d", port), profileID.String(), "BEGIN", strings.TrimSpace(issued.ClientKey), strings.TrimSpace(issued.TLSCryptV2Key)} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error %q contains %q", err, secret)
		}
	}
}
