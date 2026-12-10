package server

// §6.9's service TLS from the edge blocks (owner decision 821's answer 4; D-PROTO-29; sig-kem-edges): a service on
// X25519MLKEM768 with an RSA or P-384 chain is reached; one that offers X25519 alone or TLS 1.2 alone, a P-256 leaf or a
// P-256 authority's chain, or a short RSA key is sent no request and answers sidecar.ErrServiceTlsUnavailable; and
// the edges' own clients of api and sockets each offer that group alone, over TLS 1.3 alone.

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A synthetic authority and a leaf it signs for 127.0.0.1, each on the key given, and a pool trusting the authority.
type serviceTlsTestChain struct {
	roots *x509.CertPool
	leaf  tls.Certificate
}

func newServiceTlsTestChain(t *testing.T, caKey crypto.Signer, leafKey crypto.Signer) *serviceTlsTestChain {
	t.Helper()
	notBefore := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	notAfter := time.Date(2090, 1, 1, 0, 0, 0, 0, time.UTC)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "synthetic-ca"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDer, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDer)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "synthetic-leaf"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, leafKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return &serviceTlsTestChain{
		roots: roots,
		leaf:  tls.Certificate{Certificate: [][]byte{leafDer, caDer}, PrivateKey: leafKey},
	}
}

func serviceTlsTestEcdsaKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func serviceTlsTestRsaKey(t *testing.T, bitCount int) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bitCount)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// What one client hello offered, as the service read it.
type serviceTlsTestHello struct {
	groups   []tls.CurveID
	versions []uint16
}

// §6.9's offer: X25519MLKEM768 alone, over TLS 1.3 alone.
func (self serviceTlsTestHello) isServiceOffer() bool {
	return slices.Equal(self.groups, []tls.CurveID{tls.X25519MLKEM768}) && slices.Equal(self.versions, []uint16{tls.VersionTLS13})
}

// A service over TLS on certificate (nil: httptest's own), offering groups (nil: Go's own, X25519MLKEM768 among them)
// up to maxVersion (0: Go's own). Each hello it reads reaches hellos before the handshake goes on, and each request
// that reaches it is counted.
type serviceTlsTestService struct {
	server       *httptest.Server
	hellos       chan serviceTlsTestHello
	requestCount atomic.Int64
}

func newServiceTlsTestService(t *testing.T, certificate *tls.Certificate, groups []tls.CurveID, maxVersion uint16) *serviceTlsTestService {
	t.Helper()
	self := &serviceTlsTestService{hellos: make(chan serviceTlsTestHello, 16)}
	self.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		self.requestCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	// a refused handshake is the case under test, not news
	self.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	config := &tls.Config{
		CurvePreferences: groups,
		MaxVersion:       maxVersion,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case self.hellos <- serviceTlsTestHello{groups: slices.Clone(hello.SupportedCurves), versions: slices.Clone(hello.SupportedVersions)}:
			default:
			}
			return nil, nil
		},
	}
	if certificate != nil {
		config.Certificates = []tls.Certificate{*certificate}
	}
	self.server.TLS = config
	self.server.StartTLS()
	t.Cleanup(self.server.Close)
	return self
}

// The next hello the service read: a barrier on the hello itself, failing once ctx ends.
func (self *serviceTlsTestService) nextHello(t *testing.T, ctx context.Context) serviceTlsTestHello {
	t.Helper()
	select {
	case hello := <-self.hellos:
		return hello
	case <-ctx.Done():
		t.Fatal("no hello reached the service")
		return serviceTlsTestHello{}
	}
}

// A GET of service's root on transport.
func serviceTlsTestGet(ctx context.Context, transport http.RoundTripper, service *serviceTlsTestService) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, service.server.URL+"/", nil)
	if err != nil {
		return nil, err
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body.Close()
	return response, nil
}

// A service on X25519MLKEM768 whose chain is RSA of 2,048 bits or more, or ECDSA P-384 or P-521, throughout is reached,
// on that group and TLS 1.3.
func TestServiceTlsReachesAPostQuantumServiceWithAnRsaOrP384Chain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rsaCa := serviceTlsTestRsaKey(t, 2048)
	p384Ca := serviceTlsTestEcdsaKey(t, elliptic.P384())
	cases := []struct {
		name  string
		chain *serviceTlsTestChain
	}{
		{name: "rsa chain", chain: newServiceTlsTestChain(t, rsaCa, serviceTlsTestRsaKey(t, 2048))},
		{name: "p384 chain", chain: newServiceTlsTestChain(t, p384Ca, serviceTlsTestEcdsaKey(t, elliptic.P384()))},
		{name: "p521 leaf under rsa", chain: newServiceTlsTestChain(t, rsaCa, serviceTlsTestEcdsaKey(t, elliptic.P521()))},
		{name: "rsa leaf under p384", chain: newServiceTlsTestChain(t, p384Ca, serviceTlsTestRsaKey(t, 2048))},
	}
	for _, c := range cases {
		service := newServiceTlsTestService(t, &c.chain.leaf, nil, 0)
		transport := NewServiceHttpTransport(&tls.Config{RootCAs: c.chain.roots})
		response, err := serviceTlsTestGet(ctx, transport, service)
		if err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
			continue
		}
		if response.TLS == nil || response.TLS.CurveID != tls.X25519MLKEM768 || response.TLS.Version != tls.VersionTLS13 {
			t.Errorf("%s: reached on %v", c.name, response.TLS)
		}
		if service.requestCount.Load() != 1 {
			t.Errorf("%s: %d requests reached the service", c.name, service.requestCount.Load())
		}
	}
}

// A service that offers X25519 alone or TLS 1.2 alone, or whose chain holds a P-256 key, the authority's or the leaf's,
// or an RSA key under 2,048 bits, gets no connection: no request reaches it, and the caller sees UNAVAILABLE with the
// reason.
func TestServiceTlsRefusesAWeakKeyExchangeVersionOrChain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rsaCa := serviceTlsTestRsaKey(t, 2048)
	strong := newServiceTlsTestChain(t, rsaCa, serviceTlsTestRsaKey(t, 2048))
	cases := []struct {
		name       string
		chain      *serviceTlsTestChain
		groups     []tls.CurveID
		maxVersion uint16
		// in the refusal's text: the service's alert, or the key §6.9 refuses
		reason string
	}{
		{name: "x25519 alone", chain: strong, groups: []tls.CurveID{tls.X25519, tls.CurveP256}, reason: "handshake failure"},
		{name: "tls 1.2 alone", chain: strong, maxVersion: tls.VersionTLS12, reason: "protocol version"},
		{name: "p256 leaf", chain: newServiceTlsTestChain(t, rsaCa, serviceTlsTestEcdsaKey(t, elliptic.P256())), reason: "ECDSA P-256 key"},
		{name: "p256 authority", chain: newServiceTlsTestChain(t, serviceTlsTestEcdsaKey(t, elliptic.P256()), serviceTlsTestEcdsaKey(t, elliptic.P384())), reason: "ECDSA P-256 key"},
		{name: "rsa 1024 leaf", chain: newServiceTlsTestChain(t, rsaCa, serviceTlsTestRsaKey(t, 1024)), reason: "RSA key of 1024 bits"},
	}
	for _, c := range cases {
		service := newServiceTlsTestService(t, &c.chain.leaf, c.groups, c.maxVersion)
		transport := NewServiceHttpTransport(&tls.Config{RootCAs: c.chain.roots})
		_, err := serviceTlsTestGet(ctx, transport, service)
		if !errors.Is(err, sidecar.ErrServiceTlsUnavailable) || !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: not UNAVAILABLE for %q: %v", c.name, c.reason, err)
		}
		if service.requestCount.Load() != 0 {
			t.Errorf("%s: %d requests reached the service", c.name, service.requestCount.Load())
		}
	}
}

// A service that answers in plain HTTP where TLS was asked, as a middlebox that ends no TLS may, gets no request, and
// the caller sees UNAVAILABLE with the reason.
func TestServiceTlsRefusesAServiceThatSpeaksNoTls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	requestCount := atomic.Int64{}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
	}))
	defer plain.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+plain.Listener.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewServiceHttpTransport(nil).RoundTrip(request)
	if !errors.Is(err, sidecar.ErrServiceTlsUnavailable) || !strings.Contains(err.Error(), "does not look like a TLS handshake") {
		t.Fatalf("not UNAVAILABLE for a service with no TLS: %v", err)
	}
	if requestCount.Load() != 0 {
		t.Fatalf("%d requests reached the service", requestCount.Load())
	}
}

// What a service reads of a client on the service transport: X25519MLKEM768 alone, over TLS 1.3 alone, whatever its
// base config asked.
func TestServiceTlsOffersX25519Mlkem768AloneOverTls13(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	service := newServiceTlsTestService(t, nil, nil, 0)
	transport := NewServiceHttpTransport(&tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}, MinVersion: tls.VersionTLS12})
	// httptest's own certificate is no root of the system's, so the call fails past the hello
	if _, err := serviceTlsTestGet(ctx, transport, service); !errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
		t.Fatalf("not UNAVAILABLE: %v", err)
	}
	if hello := service.nextHello(t, ctx); !hello.isServiceOffer() {
		t.Fatalf("offered groups %v over versions %x", hello.groups, hello.versions)
	}
}

// The check after the handshake, on its own: TLS 1.3, the service group agreed, and a chain of strong keys, so a state
// that falls short anywhere is refused even where the handshake let it through.
func TestServiceTlsCheckRefusesAStateThatFallsShort(t *testing.T) {
	chain := newServiceTlsTestChain(t, serviceTlsTestRsaKey(t, 2048), serviceTlsTestEcdsaKey(t, elliptic.P384()))
	certificates := []*x509.Certificate{}
	for _, der := range chain.leaf.Certificate {
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		certificates = append(certificates, certificate)
	}
	groups := []tls.CurveID{tls.X25519MLKEM768}
	cases := []struct {
		name    string
		state   tls.ConnectionState
		refused bool
	}{
		{name: "the rule's", state: tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519MLKEM768, PeerCertificates: certificates}},
		{name: "verified chain", state: tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519MLKEM768, VerifiedChains: [][]*x509.Certificate{certificates}}},
		{name: "tls 1.2", state: tls.ConnectionState{Version: tls.VersionTLS12, CurveID: tls.X25519MLKEM768, PeerCertificates: certificates}, refused: true},
		{name: "x25519", state: tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519, PeerCertificates: certificates}, refused: true},
		{name: "no certificate", state: tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519MLKEM768}, refused: true},
	}
	for _, c := range cases {
		err := checkServiceTlsState(c.state, groups)
		if c.refused != errors.Is(err, sidecar.ErrServiceTlsUnavailable) || (!c.refused && err != nil) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// The config is a clone of its base, its roots and server name kept and the base left as it was; the base's own
// VerifyConnection runs first, and its refusal stands as it is.
func TestServiceTlsConfigKeepsItsBase(t *testing.T) {
	baseRefusal := errors.New("the base's own refusal")
	roots := x509.NewCertPool()
	base := &tls.Config{
		RootCAs:          roots,
		ServerName:       "api.service-tls.example",
		CurvePreferences: []tls.CurveID{tls.X25519},
		MinVersion:       tls.VersionTLS12,
		VerifyConnection: func(tls.ConnectionState) error {
			return baseRefusal
		},
	}
	config := serviceTlsConfig(base)
	if config.RootCAs != roots || config.ServerName != base.ServerName {
		t.Fatal("the base's roots or server name were dropped")
	}
	if !slices.Equal(config.CurvePreferences, []tls.CurveID{tls.X25519MLKEM768}) || config.MinVersion != tls.VersionTLS13 || config.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("groups %v, versions %x to %x", config.CurvePreferences, config.MinVersion, config.MaxVersion)
	}
	if !slices.Equal(base.CurvePreferences, []tls.CurveID{tls.X25519}) || base.MinVersion != tls.VersionTLS12 || base.MaxVersion != 0 {
		t.Fatal("the base was changed")
	}
	state := tls.ConnectionState{Version: tls.VersionTLS13, CurveID: tls.X25519MLKEM768}
	if err := config.VerifyConnection(state); err != baseRefusal {
		t.Fatalf("the base's refusal is not the answer: %v", err)
	}
}

// Only TLS's own refusals read as UNAVAILABLE: an ended context stays what it is.
func TestServiceTlsErrorLeavesOtherFailuresAlone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1:1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewServiceHttpTransport(nil).RoundTrip(request)
	if !errors.Is(err, context.Canceled) || errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
		t.Fatalf("an ended context: %v", err)
	}
}

// The edge blocks' asks of api's edge client route hold §6.9 with no client of their own given: the source's first ask
// offers X25519MLKEM768 alone over TLS 1.3, so an api that offers X25519 alone is sent nothing, and no client is ready.
func TestPlatformClientSourceAsksApiOverServiceTls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	service := newServiceTlsTestService(t, nil, []tls.CurveID{tls.X25519}, 0)
	settings := DefaultPlatformClientSourceSettings()
	settings.ClientCount = 1
	source, err := NewPlatformClientSource(ctx, &PlatformClientSourceArgs{
		ApiUrl:   service.server.URL,
		Block:    "tlsedge",
		Host:     "lb-a.example",
		Bearer:   "edge-bearer-secret",
		Clock:    sidecartest.NewFakeClock(sidecartest.DefaultClockStart()),
		Settings: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if hello := service.nextHello(t, ctx); !hello.isServiceOffer() {
		t.Fatalf("offered groups %v over versions %x", hello.groups, hello.versions)
	}
	if service.requestCount.Load() != 0 || source.Ready() {
		t.Fatalf("%d requests reached api, ready %t", service.requestCount.Load(), source.Ready())
	}
}

// What the edge blocks hand their dialer and their platform listener holds §6.9: each Find and each registration
// offers X25519MLKEM768 alone over TLS 1.3, so a sockets service that offers X25519 alone is sent nothing, and the call
// answers UNAVAILABLE with the reason.
func TestPlatformClientSourceFindAndRegistrationsHoldServiceTls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	service := newServiceTlsTestService(t, nil, []tls.CurveID{tls.X25519}, 0)
	source := &PlatformClientSource{}
	cases := []struct {
		name      string
		transport http.RoundTripper
	}{
		{name: "find", transport: source.SocketFindHttpArgs(service.server.URL).Transport},
		{name: "registrations", transport: source.SocketPlatformRegistrationsArgs(service.server.URL).Transport},
	}
	for _, c := range cases {
		if _, err := serviceTlsTestGet(ctx, c.transport, service); !errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
			t.Errorf("%s: not UNAVAILABLE: %v", c.name, err)
		}
		if hello := service.nextHello(t, ctx); !hello.isServiceOffer() {
			t.Errorf("%s: offered groups %v over versions %x", c.name, hello.groups, hello.versions)
		}
	}
	if service.requestCount.Load() != 0 {
		t.Fatalf("%d requests reached sockets", service.requestCount.Load())
	}
}

// The platform listener's notice gate holds §6.9 with no client of its own given: its call offers X25519MLKEM768 alone
// over TLS 1.3, so an api that offers X25519 alone is sent nothing, and the notice is not judged.
func TestAbuseNoticeGateClientCallsApiOverServiceTls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	service := newServiceTlsTestService(t, nil, []tls.CurveID{tls.X25519}, 0)
	client, err := NewAbuseNoticeGateClient(&AbuseNoticeGateClientArgs{ApiUrl: service.server.URL, Bearer: "platform-bearer-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.FileNotice(ctx, &AbuseNoticeGateArgs{RecipientLocalPart: "abuse", Root: "root.example"}); !errors.Is(err, ErrAbuseNoticeGate) {
		t.Fatalf("a notice was judged: %v", err)
	}
	if hello := service.nextHello(t, ctx); !hello.isServiceOffer() {
		t.Fatalf("offered groups %v over versions %x", hello.groups, hello.versions)
	}
	if service.requestCount.Load() != 0 {
		t.Fatalf("%d requests reached api", service.requestCount.Load())
	}
}
