package providertunnel

// Root cause, 2026-12-02: the probe's DNS over HTTPS step dialed every
// resolver of its in-tunnel settings by address with no tls server name, and
// verified the certificate against the address, so providers whose egress
// resets or garbles a handshake without a name failed the step on every run
// while their handshakes with a name passed. The probe's resolver selection
// (providerDnsResolvers), through the cache a tunnel builds over its dialer
// (newTunnelDohCache), must send every resolver a host name and verify the
// certificate against that name. A local tls server records each ClientHello
// and mints its certificate per handshake; the resolvers are walked from the
// settings, never named, and only documentation addresses and .example names
// appear here.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026"
)

// A local DoH server whose certificate a test authority mints at each
// handshake: for the server name the ClientHello carries, or, once
// certifyAddrOnly is set, for that address alone. A ClientHello without a name
// gets a certificate that names nothing. It records every ClientHello's name,
// "" for none, and answers each A and AAAA query with a documentation address.
// Safe for concurrent use.
type testResolverNameServer struct {
	listener net.Listener
	rootCas  *x509.CertPool
	caCert   *x509.Certificate
	caKey    *ecdsa.PrivateKey

	stateLock   sync.Mutex
	helloNames  []string
	certifyAddr netip.Addr
	// reset every ClientHello that carries a name, as a censor of a DoH name
	// does
	resetNamedHellos bool
}

func newTestResolverNameServer(t *testing.T) *testResolverNameServer {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "probe resolver name test authority"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDer, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDer)
	if err != nil {
		t.Fatal(err)
	}
	rootCas := x509.NewCertPool()
	rootCas.AddCert(caCert)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &testResolverNameServer{
		listener: listener,
		rootCas:  rootCas,
		caCert:   caCert,
		caKey:    caKey,
	}
	tlsListener := tls.NewListener(listener, &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if server.resetNamed(hello.ServerName) {
				if tcpConn, ok := hello.Conn.(*net.TCPConn); ok {
					tcpConn.SetLinger(0)
				}
				hello.Conn.Close()
				return nil, errors.New("reset")
			}
			certificate, err := server.mint(hello.ServerName)
			if err != nil {
				return nil, err
			}
			return &tls.Config{
				Certificates: []tls.Certificate{certificate},
				NextProtos:   []string{"h2", "http/1.1"},
			}, nil
		},
	})
	httpServer := &http.Server{
		Handler: http.HandlerFunc(testResolverNameAnswer),
		// the refused certificates are the point of some tests
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go httpServer.Serve(tlsListener)
	t.Cleanup(func() {
		httpServer.Close()
	})
	return server
}

// Answers an RFC 8484 GET with a documentation address of the question's
// family; anything else gets a 400.
func testResolverNameAnswer(w http.ResponseWriter, r *http.Request) {
	raw, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(raw)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	question, err := parser.Question()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: header.ID, Response: true, RecursionAvailable: true})
	builder.StartQuestions()
	builder.Question(question)
	builder.StartAnswers()
	resourceHeader := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60}
	switch question.Type {
	case dnsmessage.TypeA:
		builder.AResource(resourceHeader, dnsmessage.AResource{A: netip.MustParseAddr("192.0.2.7").As4()})
	case dnsmessage.TypeAAAA:
		builder.AAAAResource(resourceHeader, dnsmessage.AAAAResource{AAAA: netip.MustParseAddr("2001:db8::7").As16()})
	}
	response, err := builder.Finish()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/dns-message")
	w.Write(response)
}

// Records the ClientHello's name and mints the certificate it is answered
// with (see testResolverNameServer).
func (self *testResolverNameServer) mint(helloName string) (tls.Certificate, error) {
	certifyAddr := func() netip.Addr {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.helloNames = append(self.helloNames, helloName)
		return self.certifyAddr
	}()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	switch {
	case certifyAddr.IsValid():
		template.IPAddresses = []net.IP{net.IP(certifyAddr.AsSlice())}
	case helloName != "":
		template.DNSNames = []string{helloName}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.caCert, &key.PublicKey, self.caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// Records a ClientHello that carries a name, and whether to reset it
// (resetNamedHellos); every other one is recorded as it is answered (mint).
func (self *testResolverNameServer) resetNamed(helloName string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.resetNamedHellos || helloName == "" {
		return false
	}
	self.helloNames = append(self.helloNames, helloName)
	return true
}

// From here on, reset every ClientHello that carries a name.
func (self *testResolverNameServer) resetNamedHandshakes() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.resetNamedHellos = true
}

// From here on, mint certificates for addr alone.
func (self *testResolverNameServer) certifyAddrOnly(addr netip.Addr) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.certifyAddr = addr
}

// The names the ClientHellos so far carried, "" for none.
func (self *testResolverNameServer) recordedHelloNames() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.helloNames)
}

// The tunnel's dialer as this server sees it: every address reaches it.
func (self *testResolverNameServer) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", self.listener.Addr().String())
}

// The address of a DoH url's host, or the zero address for a host name.
func testResolverUrlAddr(t *testing.T, dohUrl string) netip.Addr {
	t.Helper()
	u, err := url.Parse(dohUrl)
	if err != nil {
		t.Fatalf("%s: %v", dohUrl, err)
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// Whether name is a host name a ClientHello can carry: not empty, not an
// address, and dot-separated labels of letters, digits and hyphens.
func testIsResolverHostName(name string) bool {
	if name == "" {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// The probe tunnel's resolver with dohUrl as its one DNS over HTTPS server,
// trusting server's authority: a private copy, as each probe owns its own.
func testResolverWithOneServer(resolver *connect.DnsResolverSettings, dohUrl string, server *testResolverNameServer, ipv6 bool) *connect.DnsResolverSettings {
	private := *resolver
	private.RemoteDohUrlsIpv4, private.RemoteDohUrlsIpv6 = nil, nil
	if ipv6 {
		private.RemoteDohUrlsIpv6 = []string{dohUrl}
	} else {
		private.RemoteDohUrlsIpv4 = []string{dohUrl}
	}
	private.TlsConfig = &tls.Config{RootCAs: server.rootCas}
	return &private
}

// One lookup of the url's family through a tunnel cache over the server's
// dialer: the addresses it answered.
func testResolverLookup(t *testing.T, resolver *connect.DnsResolverSettings, server *testResolverNameServer, ipv6 bool) []netip.Addr {
	t.Helper()
	return testResolverLookupReporting(t, resolver, server, ipv6, nil)
}

// testResolverLookup, the cache telling dohResult, nil for none, the route of
// each answer.
func testResolverLookupReporting(t *testing.T, resolver *connect.DnsResolverSettings, server *testResolverNameServer, ipv6 bool, dohResult providerDohResultCallback) []netip.Addr {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cache := newTunnelDohCache(server.dial, true, resolver, dohResult)
	defer cache.Close()
	recordType := "A"
	if ipv6 {
		recordType = "AAAA"
	}
	addrs, _ := cache.QueryResult(ctx, recordType, "probe.example")
	return addrs
}

// The probe's DNS over HTTPS servers, as its resolver selection hands them to
// a tunnel of a provider in a country with no recommendation and in one with
// a plaintext recommendation, without repeats and addressed by ip.
func testProbeTunnelDohUrls(t *testing.T) []string {
	t.Helper()
	dohUrls := []string{}
	for _, cfg := range []Config{{}, {ProviderCountry: "ru"}} {
		tunResolver, _, err := providerDnsResolvers(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !tunResolver.EnableRemoteDoh {
			t.Fatalf("country %q: the probe tunnel's resolver asks no DNS over HTTPS server", cfg.ProviderCountry)
		}
		for _, dohUrl := range slices.Concat(tunResolver.RemoteDohUrlsIpv4, tunResolver.RemoteDohUrlsIpv6) {
			if testResolverUrlAddr(t, dohUrl).IsValid() && !slices.Contains(dohUrls, dohUrl) {
				dohUrls = append(dohUrls, dohUrl)
			}
		}
	}
	if len(dohUrls) == 0 {
		t.Fatal("the probe tunnel's resolver addresses no DNS over HTTPS server by ip")
	}
	return dohUrls
}

// Root cause: every resolver of the probe tunnel's DNS step was dialed with no
// tls server name. Each must be sent a host name and answer under a
// certificate for that name.
func TestProbeTunnelResolverSendsEveryServerAName(t *testing.T) {
	tunResolver, _, err := providerDnsResolvers(Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, dohUrl := range testProbeTunnelDohUrls(t) {
		ipv6 := testResolverUrlAddr(t, dohUrl).Is6()
		server := newTestResolverNameServer(t)
		addrs := testResolverLookup(t, testResolverWithOneServer(tunResolver, dohUrl, server, ipv6), server, ipv6)
		helloNames := server.recordedHelloNames()
		if len(helloNames) == 0 {
			t.Errorf("%s: no tls handshake reached the server", dohUrl)
			continue
		}
		for _, helloName := range helloNames {
			if !testIsResolverHostName(helloName) {
				t.Errorf("%s: handshake server name %q, want the operator's host name", dohUrl, helloName)
			}
		}
		if len(addrs) == 0 {
			t.Errorf("%s: no answer under a certificate for the name the handshake carried (%q)", dohUrl, helloNames)
		}
	}
}

// Root cause: the probe tunnel's resolvers had their certificates verified
// against their addresses. A certificate that names only the address must be
// refused.
func TestProbeTunnelResolverRefusesAnAddressCertificate(t *testing.T) {
	tunResolver, _, err := providerDnsResolvers(Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, dohUrl := range testProbeTunnelDohUrls(t) {
		addr := testResolverUrlAddr(t, dohUrl)
		server := newTestResolverNameServer(t)
		server.certifyAddrOnly(addr)
		if addrs := testResolverLookup(t, testResolverWithOneServer(tunResolver, dohUrl, server, addr.Is6()), server, addr.Is6()); len(addrs) != 0 {
			t.Errorf("%s: answered %v under a certificate naming only its address, want it refused", dohUrl, addrs)
		}
		if helloNames := server.recordedHelloNames(); len(helloNames) == 0 || !testIsResolverHostName(helloNames[0]) {
			t.Errorf("%s: handshake server names %q, want the operator's host name", dohUrl, helloNames)
		}
	}
}

// A resolver whose network resets every handshake that carries its name, as a
// censor of a DoH name does, is reached through the probe tunnel's cache by
// connect's one retry without a name, verified against the address, and the
// answer's route says it was made without one: the probe meets such a path
// as the apps do.
func TestProbeTunnelResolverRetriesWithoutANameAServerThatResetsNamedHandshakes(t *testing.T) {
	tunResolver, _, err := providerDnsResolvers(Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, dohUrl := range testProbeTunnelDohUrls(t) {
		addr := testResolverUrlAddr(t, dohUrl)
		server := newTestResolverNameServer(t)
		server.certifyAddrOnly(addr)
		server.resetNamedHandshakes()
		routes := make(chan *connect.DohRoute, 4)
		addrs := testResolverLookupReporting(t, testResolverWithOneServer(tunResolver, dohUrl, server, addr.Is6()), server, addr.Is6(), func(domain string, addrs []netip.Addr, route *connect.DohRoute) {
			select {
			case routes <- route:
			default:
			}
		})
		helloNames := server.recordedHelloNames()
		if len(addrs) == 0 {
			t.Errorf("%s: no answer by the retry without a name (hellos %q)", dohUrl, helloNames)
			continue
		}
		if len(helloNames) != 2 || !testIsResolverHostName(helloNames[0]) || helloNames[1] != "" {
			t.Errorf("%s: handshake server names %q, want the operator's name, then none", dohUrl, helloNames)
		}
		select {
		case route := <-routes:
			if route == nil || !route.Tls || route.TlsServerName != "" {
				t.Errorf("%s: the answer's route %+v, want tls without a server name", dohUrl, route)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the cache reported no route for its answer", dohUrl)
		}
	}
}
