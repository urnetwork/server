//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The outside internet for a test that lets a real sidecar leave the network: pages, a calendar provider and a
// connected service's API, each on a synthetic name. The sidecar's own egress runs whole: its policy names an exit,
// each session opens a window over the exit, the window's DNS over HTTPS and TLS run in the sidecar, and only the exit
// itself is this fixture's, an in-process connect.LocalUserNat whose dials end at one loopback listener.
//
// The listener speaks TLS under a certificate authority of this process, P-384 as every chain a sidecar meets, and
// answers by the name asked for: the resolvers' addresses answer DNS over HTTPS from the sites added, and each site's
// name answers from its handler. An address nothing was added for is refused and kept (refusedDials).
//
// The authority is made once a process and named by SSL_CERT_FILE and connect's extra root file for the test that uses
// it: Go reads the system's roots once a process, so a second run in one process trusts the same authority.
package sidecare2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
)

// The policy's exit every feature that leaves through this fixture names.
const worldOutsideExit = "tag:outside"

// Tunables of the outside internet.
type WorldOutsideSettings struct {
	// The block the sites' addresses come from, one each in the order added: RFC 5737's TEST-NET-3.
	SiteBlock netip.Prefix
	// The TTL of each DNS answer, in seconds.
	DnsTtlSeconds uint32
	// How long a client may take over its request's headers.
	ReadHeaderTimeout time.Duration
}

func DefaultWorldOutsideSettings() *WorldOutsideSettings {
	return &WorldOutsideSettings{
		SiteBlock:         netip.MustParsePrefix("203.0.113.0/24"),
		DnsTtlSeconds:     60,
		ReadHeaderTimeout: 30 * time.Second,
	}
}

// The process's certificate authority for the outside internet.
type worldOutsideAuthority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	rootPem     []byte
}

var worldOutsideAuthorityOnce = sync.OnceValues(func() (*worldOutsideAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), cryptorand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sidecar e2e outside internet"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &worldOutsideAuthority{certificate: certificate, key: key,
		rootPem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
})

// A leaf for names and addresses.
func (self *worldOutsideAuthority) leaf(serial int64, names []string, addrs []netip.Addr) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), cryptorand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "outside"}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, addr := range addrs {
		template.IPAddresses = append(template.IPAddresses, net.IP(addr.AsSlice()))
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, self.certificate, &key.PublicKey, self.key)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der, self.certificate.Raw}, PrivateKey: key}, nil
}

// One site: its address and what answers it.
type worldOutsideSite struct {
	addr    netip.Addr
	handler http.Handler
	leaf    *tls.Certificate
}

// The outside internet (see the file comment).
type worldOutside struct {
	settings  *WorldOutsideSettings
	authority *worldOutsideAuthority
	listener  net.Listener
	server    *http.Server
	// the resolvers the sidecar's windows ask, and the leaf they answer under
	resolverAddrs []netip.Addr
	resolverLeaf  *tls.Certificate
	exitId        sidecar.Id

	stateLock sync.Mutex
	sites     map[string]*worldOutsideSite
	// every address an exit dialed that nothing here answers
	refused []string
	// the hosts asked over HTTPS, with method and path, in order
	requests []string
}

// Starts the outside internet and makes this process trust its authority for the rest of the test.
func newWorldOutside(t testing.TB, settings *WorldOutsideSettings) *worldOutside {
	t.Helper()
	if settings == nil {
		settings = DefaultWorldOutsideSettings()
	}
	authority, err := worldOutsideAuthorityOnce()
	if err != nil {
		t.Fatal(err)
	}
	outside := &worldOutside{settings: settings, authority: authority, exitId: sidecar.NewId(), sites: map[string]*worldOutsideSite{}}
	resolver := connect.DefaultDnsResolverSettings()
	for _, address := range slices.Concat(resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6) {
		parsed, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		addr, err := netip.ParseAddr(parsed.Hostname())
		if err != nil {
			t.Fatalf("the sidecar's resolver %s is no address: %v", address, err)
		}
		outside.resolverAddrs = append(outside.resolverAddrs, addr)
	}
	if outside.resolverLeaf, err = authority.leaf(2, nil, outside.resolverAddrs); err != nil {
		t.Fatal(err)
	}
	outside.trust(t)
	if outside.listener, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	outside.server = &http.Server{
		Handler: http.HandlerFunc(outside.serve), ErrorLog: log.New(io.Discard, "", 0), ReadHeaderTimeout: settings.ReadHeaderTimeout,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}, GetCertificate: outside.certificateOf},
	}
	done := make(chan error, 1)
	go func() { done <- outside.server.ServeTLS(outside.listener, "", "") }()
	t.Cleanup(func() {
		outside.server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the outside internet's server: %v", err)
		}
	})
	return outside
}

// Adds the authority to connect's extra roots, which the windows' resolvers verify by, and makes it the system's, which
// a page's, a calendar's and a service's TLS verify by.
func (self *worldOutside) trust(t testing.TB) {
	t.Helper()
	system, err := os.ReadFile(useUserProcessRoots(t))
	if err != nil {
		t.Fatal(err)
	}
	bundle := slices.Clone(self.authority.rootPem)
	if path := os.Getenv(connect.ExtraRootCAFileEnv); path != "" {
		existing, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		bundle = append(append(slices.Clone(existing), '\n'), bundle...)
	}
	path := filepath.Join(t.TempDir(), "outside-roots.pem")
	if err := os.WriteFile(path, bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(connect.ExtraRootCAFileEnv, path)
	// for a program that the case starts, which reads its own
	systemPath := filepath.Join(t.TempDir(), "system-roots.pem")
	if err := os.WriteFile(systemPath, append(append(slices.Clone(bundle), '\n'), system...), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", systemPath)
	roots, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.authority.certificate.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatal("this process read the system's roots before the outside internet's authority was among them: run the test in a process of its own")
	}
}

// Serves name from handler at an address of its own.
func (self *worldOutside) addSite(t testing.TB, name string, handler http.Handler) netip.Addr {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	addr := self.settings.SiteBlock.Addr().Next()
	for range len(self.sites) {
		addr = addr.Next()
	}
	if !self.settings.SiteBlock.Contains(addr) {
		t.Fatal("the outside internet's block is full")
	}
	leaf, err := self.authority.leaf(int64(3+len(self.sites)), []string{name}, nil)
	if err != nil {
		t.Fatal(err)
	}
	self.sites[name] = &worldOutsideSite{addr: addr, handler: handler, leaf: leaf}
	return addr
}

// Serves name from a stand-in with TLS of its own (computetest's web, calendars and issuers): dial reaches it, and
// roots verify it.
func (self *worldOutside) addProxiedSite(t testing.TB, name string, roots *x509.CertPool, dial func(ctx context.Context, network string, address string) (net.Conn, error)) netip.Addr {
	t.Helper()
	transport := &http.Transport{DialContext: dial, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: name}, ForceAttemptHTTP2: false}
	t.Cleanup(transport.CloseIdleConnections)
	return self.addSite(t, name, &httputil.ReverseProxy{
		Transport: transport, ErrorLog: log.New(io.Discard, "", 0),
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host, request.Out.Host = "https", name, name
		},
	})
}

// The leaf for the name a client asks: a resolver's where it asks by address.
func (self *worldOutside) certificateOf(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello.ServerName == "" {
		return self.resolverLeaf, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if site := self.sites[hello.ServerName]; site != nil {
		return site.leaf, nil
	}
	return nil, fmt.Errorf("no site %q", hello.ServerName)
}

// Answers a request: DNS over HTTPS on a resolver's address, else the site its host names.
func (self *worldOutside) serve(writer http.ResponseWriter, request *http.Request) {
	host := request.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil && slices.Contains(self.resolverAddrs, addr) {
		self.serveDns(writer, request)
		return
	}
	site := func() *worldOutsideSite {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.requests = append(self.requests, request.Method+" "+host+request.URL.RequestURI())
		return self.sites[host]
	}()
	if site == nil {
		http.Error(writer, "no such site", http.StatusMisdirectedRequest)
		return
	}
	site.handler.ServeHTTP(writer, request)
}

// Answers one DNS query (RFC 8484, GET or POST) from the sites: an A for a site's name, no such name for any other.
func (self *worldOutside) serveDns(writer http.ResponseWriter, request *http.Request) {
	var wire []byte
	var err error
	if request.Method == http.MethodPost {
		wire, err = io.ReadAll(http.MaxBytesReader(writer, request.Body, 4096))
	} else {
		wire, err = base64.RawURLEncoding.DecodeString(request.URL.Query().Get("dns"))
	}
	var parser dnsmessage.Parser
	var header dnsmessage.Header
	var question dnsmessage.Question
	if err == nil {
		header, err = parser.Start(wire)
	}
	if err == nil {
		question, err = parser.Question()
	}
	if err != nil {
		http.Error(writer, "no query", http.StatusBadRequest)
		return
	}
	name := strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))
	site := func() *worldOutsideSite {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.sites[name]
	}()
	response := dnsmessage.Header{ID: header.ID, Response: true, RecursionDesired: header.RecursionDesired, RecursionAvailable: true}
	if site == nil {
		response.RCode = dnsmessage.RCodeNameError
	}
	builder := dnsmessage.NewBuilder(nil, response)
	err = errors.Join(builder.StartQuestions(), builder.Question(question), builder.StartAnswers())
	if site != nil && question.Type == dnsmessage.TypeA {
		err = errors.Join(err, builder.AResource(dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET,
			TTL: self.settings.DnsTtlSeconds}, dnsmessage.AResource{A: site.addr.As4()}))
	}
	message, finishErr := builder.Finish()
	if err = errors.Join(err, finishErr); err != nil {
		http.Error(writer, "no answer", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "application/dns-message")
	writer.Write(message)
}

// The addresses exits dialed that nothing here answers: none, unless a sidecar reached for one it was not given.
func (self *worldOutside) refusedDials() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.refused)
}

// The requests the sites took so far, each "METHOD host/path?query", in order.
func (self *worldOutside) siteRequests() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.requests)
}

// An exit's dial: a resolver or a site on 443 is the listener, and anything else is refused.
func (self *worldOutside) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	addrPort, err := netip.ParseAddrPort(address)
	known := err == nil && addrPort.Port() == 443 && func() bool {
		if slices.Contains(self.resolverAddrs, addrPort.Addr().Unmap()) {
			return true
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, site := range self.sites {
			if site.addr == addrPort.Addr().Unmap() {
				return true
			}
		}
		return false
	}()
	if !known || !strings.HasPrefix(network, "tcp") {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refused = append(self.refused, network+" "+address)
		return nil, fmt.Errorf("nothing in the outside internet answers %s", address)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", self.listener.Addr().String())
}

// Makes this internet what core reaches through the policy's exit.
func (self *worldOutside) install(t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	remove, err := core.InstallSidecarEgressExitDialer(self)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
}

var _ sidecar.SidecarEgressExitDialer = (*worldOutside)(nil)

// See sidecar.SidecarEgressExitDialer: one in-process exit for each link.
func (self *worldOutside) OpenExit(ctx context.Context, selector string, receive connect.ReceivePacketFunction) (sidecar.SidecarEgressLink, error) {
	if selector != worldOutsideExit {
		return nil, fmt.Errorf("the outside internet is behind %s, not %s", worldOutsideExit, selector)
	}
	settings := connect.DefaultLocalUserNatSettings()
	tcpSettings := *settings.TcpBufferSettings
	tcpSettings.DialContextSettings = &connect.DialContextSettings{DialContext: self.dial}
	settings.TcpBufferSettings = &tcpSettings
	udpSettings := *settings.UdpBufferSettings
	udpSettings.DialContextSettings = &connect.DialContextSettings{DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
		return nil, errors.New("the outside internet takes no udp")
	}}
	settings.UdpBufferSettings = &udpSettings
	settings.Log = connect.NewNoopLogger()
	nat := connect.NewLocalUserNat(ctx, "outside", settings)
	return &worldOutsideLink{exitId: self.exitId, nat: nat, remove: nat.AddReceivePacketCallback(receive), changed: make(chan struct{})}, nil
}

// See sidecar.SidecarEgressExitDialer: the exit has no address of its own on the outside internet.
func (self *worldOutside) ExitAddresses(ctx context.Context, link sidecar.SidecarEgressLink) ([]netip.Addr, bool) {
	return []netip.Addr{}, true
}

// One link to the exit.
type worldOutsideLink struct {
	exitId sidecar.Id
	nat    *connect.LocalUserNat
	remove func()
	// never closes: the link names its exit from the start
	changed   chan struct{}
	closeOnce sync.Once
}

var _ sidecar.SidecarEgressLink = (*worldOutsideLink)(nil)

func (self *worldOutsideLink) Source() connect.TransferPath {
	return connect.SourceId(connect.Id(self.exitId))
}

func (self *worldOutsideLink) ProvideMode() connectprotocol.ProvideMode {
	return connectprotocol.ProvideMode_Network
}

func (self *worldOutsideLink) SendPacket(source connect.TransferPath, provideMode connectprotocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	return self.nat.SendPacket(source, provideMode, packet, timeout)
}

func (self *worldOutsideLink) Exit() (sidecar.Id, string, bool, <-chan struct{}) {
	return self.exitId, "", true, self.changed
}

func (self *worldOutsideLink) Close() {
	self.closeOnce.Do(func() {
		self.remove()
		self.nat.Close()
	})
}
