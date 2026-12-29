//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The public internet as a world's sidecars reach it, for the cases whose
// traffic leaves by URnetwork's own network (web search, web fetch, linked
// calendars, connected services).
//
// Everything of URnetwork's is real: the sidecar mints an egress window
// through the world's API, asks its provider discovery for the best exit,
// opens a contract with it through the world's exchange, looks names up over
// DoH through the window and checks every address before it dials. The exits
// are providers a volunteer runs: connect clients of networks of their own
// that provide publicly over a user-space NAT.
//
// What stands in is what lies beyond the exits. Each exit's NAT dials through
// this file: a public resolver's address reaches one DoH server here, a host
// a case serves reaches its fake, and any other address is recorded and
// refused, so nothing leaves the container.
//
// A sidecar trusts the system's roots for a public site and for a public
// resolver, and Go reads those once for the process. The fakes' authorities
// are drawn from one fixed seed and the resolvers' is made once, so every case
// of a process shares the one file named before the first read.

package sidecare2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"net/http/httptest"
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
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The seed every fake behind the exits is made with, which fixes its
// authority's keys.
const userPublicNetSeed = "user public net"

var errUserPublicNetUnserved = errors.New("the public net serves nothing at that address")

// What a case sets of its stand-in for the public internet.
type userPublicNetSettings struct {
	// How many volunteers provide an exit. A search leaves by another exit than
	// the one before it, and waits for one where a single exit is on offer.
	ExitCount int
	// How long the discovery pages naming the exits stand.
	DiscoveryTtl time.Duration
	// How long an exit may take to connect and register its provide mode.
	ExitTimeout time.Duration
	// What a DoH answer may be kept for, in seconds.
	AnswerTtl uint32
	// The receive window the platform's probe observed of each exit.
	ReceiveWindowByteCount model.ByteCount
}

// The values the public net runs with.
func defaultUserPublicNetSettings() *userPublicNetSettings {
	return &userPublicNetSettings{
		ExitCount:    3,
		DiscoveryTtl: time.Hour,
		ExitTimeout:  60 * time.Second,
		AnswerTtl:    1,

		ReceiveWindowByteCount: 4 * 1024 * 1024,
	}
}

// One dial an exit made for a device.
type userPublicNetDial struct {
	ExitClientId sidecar.Id
	Network      string
	Address      netip.AddrPort
	// Whether the dial went to a public resolver.
	Resolver bool
	Served   bool
}

// A stand-in for the public internet: its names, its hosts and the exits a search leaves by. Its methods may be called
// from any goroutine.
type userPublicNet struct {
	t        testing.TB
	settings *userPublicNetSettings
	web      *computetest.FakeWeb
	doh      *httptest.Server
	// the addresses of connect's own public resolvers, read from its settings
	resolvers map[netip.Addr]bool

	stateLock sync.Mutex
	answers   map[string][]netip.Addr
	hostDials map[netip.Addr]func(context.Context) (net.Conn, error)
	queries   []string
	dials     []userPublicNetDial
	exits     []*userPublicNetExit
}

// A provider a volunteer runs.
type userPublicNetExit struct {
	clientId  server.Id
	networkId server.Id
	cancel    context.CancelFunc
	client    *connect.Client
	transport *connect.PlatformTransport
	strategy  *connect.ClientStrategy
	nat       *connect.LocalUserNat
	provider  *connect.RemoteUserNatProvider
}

// Starts what lies beyond the exits. Call it before the world, whose devices
// must find the resolver's root in place.
func newUserPublicNet(t testing.TB, settings *userPublicNetSettings) *userPublicNet {
	t.Helper()
	if settings == nil {
		settings = defaultUserPublicNetSettings()
	}
	useUserPublicNetRoots(t)
	web, err := computetest.NewFakeWeb(nil, userPublicNetSeed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(web.Close)
	self := &userPublicNet{
		t: t, settings: settings, web: web, resolvers: map[netip.Addr]bool{},
		answers: map[string][]netip.Addr{}, hostDials: map[netip.Addr]func(context.Context) (net.Conn, error){},
	}
	defaults := connect.DefaultDnsResolverSettings()
	for _, text := range slices.Concat(defaults.RemoteDohUrlsIpv4, defaults.RemoteDohUrlsIpv6) {
		parsed, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		addr, err := netip.ParseAddr(parsed.Hostname())
		if err != nil {
			t.Fatalf("connect names a resolver that is no address: %v", err)
		}
		self.resolvers[addr] = true
	}
	self.startResolver()
	return self
}

// Has the world answer its networks' zones: a device lets nothing leave before
// it knows its network's private names. Pass it to newUserSdkWorld.
func (self *userPublicNet) configureWorld(settings *WorldSettings) {
	self.t.Helper()
	if !slices.Contains(settings.Blocks, WorldBlockDns) {
		settings.Blocks = append(slices.Clone(settings.Blocks), WorldBlockDns)
	}
}

// Starts the exits on the world's exchange and publishes them to its provider
// discovery.
func (self *userPublicNet) start(ctx context.Context, world *World) {
	self.t.Helper()
	for index := range self.settings.ExitCount {
		exit, err := self.startExit(ctx, world, fmt.Sprintf("volunteer-%d", index+1))
		if err != nil {
			self.t.Fatalf("start exit %d: %v", index+1, err)
		}
		self.stateLock.Lock()
		self.exits = append(self.exits, exit)
		self.stateLock.Unlock()
	}
	clientIds := []server.Id{}
	for _, exit := range self.exits {
		clientIds = append(clientIds, exit.clientId)
	}
	model.Testing_PublishBestAvailableExits(ctx, self.exits[0].networkId, clientIds, self.settings.DiscoveryTtl)
	// A device that comes back to an exit it kept asks for it by name, and the
	// platform names a provider modern only by what its quality probe observed.
	// No probe runs here, so its record is written as the probe writes it.
	for _, clientId := range clientIds {
		if err := model.RecordProviderModernEvidence(ctx, clientId, model.ProviderModernEvidence{
			E2eNegotiated: true, KeyExchange: tls.X25519MLKEM768.String(), PostQuantum: true,
			WindowAdvertised: true, MaxReceiveWindowByteCount: self.settings.ReceiveWindowByteCount, ObservedAt: server.NowUtc(),
		}); err != nil {
			self.t.Fatalf("record what the probe observed of an exit: %v", err)
		}
	}
}

// Accounts for how a device's windows end, in the close of the case that is running: a window opens a session with each
// exit it may use, keeps the first that answers and ends the others, and an exit learns so only from what it can no
// longer send or finish. windowCount bounds the windows the case opens. Call it once the exits stand.
func (self *userPublicNet) expectWindowEnds(closing *caseClose, windowCount int) {
	self.t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ids := []string{}
	for _, exit := range self.exits {
		ids = append(ids, exit.clientId.String())
	}
	exits, sessionCount := "("+strings.Join(ids, "|")+")", windowCount*len(self.exits)
	for _, end := range [][2]string{
		{"an exit waits its minute for a device that ended the session",
			`\] \[tls\]` + exits + ` server c=false ` + caseRedisId + ` completeHandshake failed: tls handshake timeout after 1m0s$`},
		{"an exit has no contract left to answer a device whose window ended",
			`\] \[s\]` + exits + `->\[\]\.\.\.` + caseRedisId + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
		{"a window ended a session with an exit while that session's handshake was still on its way",
			`\] \[tls\]` + caseRedisId + ` client c=false ` + exits + ` completeHandshake failed: context canceled$`},
	} {
		if err := closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, sessionCount); err != nil {
			self.t.Fatal(err)
		}
	}
}

// Waits until a device has read its network's policy, before which it fetches
// and searches nothing.
func (self *userPublicNet) awaitPolicy(ctx context.Context, core *sidecar.Sidecar) {
	self.t.Helper()
	awaitPassiveVaultT3(self.t, ctx, "a device to read its network's compute policy", func(context.Context) (bool, error) {
		_, err := core.ComputePolicy()
		if errors.Is(err, sidecar.ErrComputePolicyUnread) {
			return false, nil
		}
		return err == nil, err
	})
}

// Ends the exits. The world's exchange must still stand, so close this first.
func (self *userPublicNet) close() {
	self.stateLock.Lock()
	exits := self.exits
	self.exits = nil
	self.stateLock.Unlock()
	for _, exit := range exits {
		exit.close(self.t)
	}
}

// Opens one volunteer's exit, a provider with a network of its own.
func (self *userPublicNet) startExit(ctx context.Context, world *World, name string) (opened *userPublicNetExit, returnErr error) {
	networkId, userId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String(), userId)
	owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, name, false, false))
	defer owner.Cancel()
	minted, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: name, DeviceSpec: "provider"}, owner)
	if err != nil {
		return nil, err
	}
	if minted.Error != nil || minted.ClientId == nil || minted.ByClientJwt == nil {
		return nil, fmt.Errorf("the platform refused the provider's client: %+v", minted.Error)
	}
	apiUrl := world.T3().Api().Settings().ApiOrigin
	exitCtx, cancel := context.WithCancel(world.T3().Context())
	exit := &userPublicNetExit{clientId: *minted.ClientId, networkId: networkId, cancel: cancel}
	defer func() {
		if returnErr != nil {
			exit.close(self.t)
		}
	}()
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	exit.strategy = connect.NewClientStrategy(exitCtx, strategySettings)
	clientSettings := connect.NewOperatorClientSettings(nil, apiUrl, exit.strategy)
	// connect's client answers no encrypted session of its own accord; a provider turns them on, as the sdk's does
	clientSettings.EncryptionSettings.Mode = connect.EncryptionModeOpportunistic
	clientSettings.WebRtcSettings.IceServerUrls = nil
	clientSettings.WebRtcSettings.IceServerPoolUrls = nil
	clientSettings.WebRtcSettings.UseLoopbackOnlyIceInterfaces = true
	exit.client = connect.NewClient(exitCtx, connect.Id(exit.clientId),
		connect.NewApiOutOfBandControl(exitCtx, exit.strategy, *minted.ByClientJwt, apiUrl), clientSettings)
	transportSettings := connect.DefaultPlatformTransportSettings()
	transportSettings.DnsPort = 0
	exit.transport = connect.NewPlatformTransportWithTargetMode(exitCtx, exit.strategy, exit.client.RouteManager(),
		world.T3().Exchange().PlatformUrl(),
		&connect.ClientAuth{ByJwt: *minted.ByClientJwt, InstanceId: connect.NewId(), AppVersion: "0.0.0"},
		connect.TransportModeH1, transportSettings)

	natSettings := connect.DefaultLocalUserNatSettings()
	dialSettings := &connect.DialContextSettings{DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
		return self.dial(ctx, sidecar.Id(exit.clientId), network, address)
	}}
	natSettings.TcpBufferSettings.DialContextSettings = dialSettings
	natSettings.UdpBufferSettings.DialContextSettings = dialSettings
	exit.nat = connect.NewLocalUserNat(exitCtx, name, natSettings)
	// the provider's stock settings, so an exit's own policy stands between a device and the web
	exit.provider, err = connect.TryNewRemoteUserNatProvider(exit.client, exit.nat, connect.DefaultRemoteUserNatProviderSettings())
	if err != nil {
		return nil, err
	}
	registered := make(chan error, 1)
	exit.client.ContractManager().SetProvideModesWithReturnTrafficWithAckCallback(
		map[connectprotocol.ProvideMode]bool{connectprotocol.ProvideMode_Public: true},
		func(err error) {
			select {
			case registered <- err:
			default:
			}
		},
	)
	waitCtx, waitCancel := context.WithTimeout(ctx, self.settings.ExitTimeout)
	defer waitCancel()
	select {
	case err := <-registered:
		if err != nil {
			return nil, fmt.Errorf("the platform refused the provide mode: %w", err)
		}
	case <-waitCtx.Done():
		return nil, fmt.Errorf("the provide mode was not acknowledged: %w", waitCtx.Err())
	}
	for {
		connected := exit.transport.ConnectedNotify()
		if exit.transport.IsConnected() {
			return exit, nil
		}
		select {
		case <-connected:
		case <-waitCtx.Done():
			return nil, fmt.Errorf("the provider did not connect: %w", waitCtx.Err())
		}
	}
}

// Closes the exit and waits until its connections are gone.
func (self *userPublicNetExit) close(t testing.TB) {
	closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if self.provider != nil {
		self.provider.Close()
	}
	if self.nat != nil {
		self.nat.Close()
	}
	if self.client != nil {
		self.client.Cancel()
	}
	if self.transport != nil {
		if err := self.transport.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close an exit's transport: %v", err)
		}
	}
	if self.client != nil {
		if err := self.client.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close an exit's client: %v", err)
		}
	}
	self.cancel()
	if self.strategy != nil {
		self.strategy.Close()
	}
}

// Serves name at addr by dial, a fake's own listener.
func (self *userPublicNet) serve(name string, addr netip.Addr, dial func(context.Context) (net.Conn, error)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers[strings.ToLower(name)] = []netip.Addr{addr}
	self.hostDials[addr] = dial
}

// Sets what the public resolvers answer for name from now on. With no address
// the name does not exist.
func (self *userPublicNet) setAnswer(name string, addrs ...netip.Addr) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(addrs) == 0 {
		delete(self.answers, strings.ToLower(name))
		return
	}
	self.answers[strings.ToLower(name)] = slices.Clone(addrs)
}

// Adds site to the web and to the resolvers.
func (self *userPublicNet) addSite(name string, addr netip.Addr, pages map[string]*computetest.FakeWebPage) {
	self.web.AddSite(&computetest.FakeWebSite{Name: name, Answers: [][]netip.Addr{{addr}}, Pages: pages})
	self.setAnswer(name, addr)
}

// Whether clientId is one of the exits.
func (self *userPublicNet) isExit(clientId sidecar.Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.ContainsFunc(self.exits, func(exit *userPublicNetExit) bool { return sidecar.Id(exit.clientId) == clientId })
}

// Every dial the exits made, in order.
func (self *userPublicNet) exitDials() []userPublicNetDial {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.dials)
}

// The dials past the resolvers, which reached or tried to reach a site.
func (self *userPublicNet) siteDials() []userPublicNetDial {
	return slices.DeleteFunc(self.exitDials(), func(dial userPublicNetDial) bool { return dial.Resolver })
}

// The names the resolvers were asked, in order, one for each record type.
func (self *userPublicNet) asked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.queries)
}

// One dial of an exit's NAT.
func (self *userPublicNet) dial(ctx context.Context, exitClientId sidecar.Id, network string, address string) (net.Conn, error) {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, fmt.Errorf("an exit dials addresses alone: %w", err)
	}
	addr := target.Addr().Unmap()
	resolver := self.resolvers[addr]
	tcp := strings.HasPrefix(network, "tcp")
	self.stateLock.Lock()
	hostDial := self.hostDials[addr]
	self.dials = append(self.dials, userPublicNetDial{
		ExitClientId: exitClientId, Network: network, Address: target, Resolver: resolver,
	})
	index := len(self.dials) - 1
	self.stateLock.Unlock()

	var conn net.Conn
	switch {
	case !tcp:
		err = fmt.Errorf("%w: %s", errUserPublicNetUnserved, network)
	case resolver && target.Port() == 443:
		var dialer net.Dialer
		conn, err = dialer.DialContext(ctx, "tcp", self.doh.Listener.Addr().String())
	case hostDial != nil:
		conn, err = hostDial(ctx)
	default:
		conn, err = self.web.DialContext(ctx, network, address)
	}
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	self.dials[index].Served = true
	self.stateLock.Unlock()
	return conn, nil
}

// One DoH server (RFC 8484) at every address connect asks, under one
// certificate that names them all, by address and by the operator's name
// connect verifies it under.
func (self *userPublicNet) startResolver() {
	self.t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		self.t.Fatal(err)
	}
	authority := userPublicNetRoots.resolver
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "user public net resolver"},
		NotBefore: authority.root.NotBefore, NotAfter: authority.root.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for addr := range self.resolvers {
		leaf.IPAddresses = append(leaf.IPAddresses, net.IP(addr.AsSlice()))
		if name, named := connect.DohTlsServerName(addr.String()); named && !slices.Contains(leaf.DNSNames, name) {
			leaf.DNSNames = append(leaf.DNSNames, name)
		}
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, leaf, authority.root, &leafKey.PublicKey, authority.key)
	if err != nil {
		self.t.Fatal(err)
	}
	self.doh = httptest.NewUnstartedServer(http.HandlerFunc(self.serveResolver))
	self.doh.EnableHTTP2 = true
	self.doh.Config.ErrorLog = log.New(io.Discard, "", 0)
	self.doh.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafDer, authority.root.Raw}, PrivateKey: leafKey}},
		MinVersion:   tls.VersionTLS12,
	}
	self.doh.StartTLS()
	self.t.Cleanup(self.doh.Close)
}

// Answers a DoH question from the stand-in's own names.
func (self *userPublicNet) serveResolver(w http.ResponseWriter, r *http.Request) {
	wire, err := userPublicNetQuery(r)
	if err != nil {
		http.Error(w, "no query", http.StatusBadRequest)
		return
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(wire)
	if err != nil {
		http.Error(w, "no query", http.StatusBadRequest)
		return
	}
	question, err := parser.Question()
	if err != nil {
		http.Error(w, "no question", http.StatusBadRequest)
		return
	}
	name := strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))
	addrs, known := func() ([]netip.Addr, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.queries = append(self.queries, name)
		addrs, known := self.answers[name]
		return slices.Clone(addrs), known
	}()
	if !known {
		// the web's own sites, whose first answer stands until a case changes it
		addrs, err = self.web.Resolve(r.Context(), name)
		known = err == nil
	}
	reply := dnsmessage.Header{ID: header.ID, Response: true, RecursionDesired: header.RecursionDesired, RecursionAvailable: true}
	if !known {
		reply.RCode = dnsmessage.RCodeNameError
	}
	builder := dnsmessage.NewBuilder(nil, reply)
	builder.EnableCompression()
	err = errors.Join(builder.StartQuestions(), builder.Question(question), builder.StartAnswers())
	for _, addr := range addrs {
		resource := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: self.settings.AnswerTtl}
		switch {
		case question.Type == dnsmessage.TypeA && addr.Is4():
			err = errors.Join(err, builder.AResource(resource, dnsmessage.AResource{A: addr.As4()}))
		case question.Type == dnsmessage.TypeAAAA && addr.Is6():
			err = errors.Join(err, builder.AAAAResource(resource, dnsmessage.AAAAResource{AAAA: addr.As16()}))
		}
	}
	message, finishErr := builder.Finish()
	if err := errors.Join(err, finishErr); err != nil {
		http.Error(w, "no answer", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/dns-message")
	w.Write(message)
}

// The query of a GET's dns parameter or a POST's body.
func userPublicNetQuery(r *http.Request) ([]byte, error) {
	if r.Method == http.MethodPost {
		return io.ReadAll(io.LimitReader(r.Body, 64*1024))
	}
	return base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
}

var userPublicNetRoots struct {
	stateLock sync.Mutex
	path      string
	// what the file holds: a root drawn again has the same key and another
	// signature, so only the first drawing is the one a verifier read
	roots []byte
	// the resolvers' authority, whose root is among roots
	resolver *userPublicNetAuthority
}

// The certificate authority the stand-in's hosts are trusted by.
type userPublicNetAuthority struct {
	root *x509.Certificate
	key  *ecdsa.PrivateKey
}

// A new certificate authority, good for a day.
func newUserPublicNetAuthority(name string) (*userPublicNetAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	if root, err = x509.ParseCertificate(der); err != nil {
		return nil, err
	}
	return &userPublicNetAuthority{root: root, key: key}, nil
}

// Puts the fakes' roots where a device looks for the system's. It fails when
// something in this process read the system's roots before, since Go keeps
// what it read first.
func useUserPublicNetRoots(t testing.TB) {
	t.Helper()
	userPublicNetRoots.stateLock.Lock()
	defer userPublicNetRoots.stateLock.Unlock()
	if userPublicNetRoots.path == "" {
		services := []computetest.FakeTlsService{
			computetest.FakeTlsServiceWeb, computetest.FakeTlsServiceParallel, computetest.FakeTlsServiceCalendar,
			computetest.FakeTlsServiceGitHost, computetest.FakeTlsServiceFileSite,
		}
		for _, issuer := range userToolServiceIssuers() {
			services = append(services, computetest.FakeTlsServiceOauth(issuer))
		}
		roots := []byte{}
		for _, service := range services {
			root, err := computetest.FakeTlsRootPem(userPublicNetSeed, service)
			if err != nil {
				t.Fatal(err)
			}
			roots = append(roots, root...)
		}
		resolver, err := newUserPublicNetAuthority("user public net resolver root")
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: resolver.root.Raw})...)
		// the world's own ingress too, which a device's broker client dials
		ingress, _ := userSdkWorldAuthority(t)
		roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ingress.Raw})...)
		// kept past this test, for the process's one read
		dir, err := os.MkdirTemp("", "user-public-net-")
		if err != nil {
			t.Fatal(err)
		}
		if closing := caseCloseRunning.Load(); closing != nil {
			closing.sharePath(dir, "the public net's roots, which the process reads once and every later case of it trusts")
		}
		path := filepath.Join(dir, "roots.pem")
		if err := os.WriteFile(path, roots, 0o600); err != nil {
			t.Fatal(err)
		}
		userPublicNetRoots.path, userPublicNetRoots.roots, userPublicNetRoots.resolver = path, roots, resolver
	}
	t.Setenv("SSL_CERT_FILE", userPublicNetRoots.path)
	for remaining := userPublicNetRoots.roots; ; {
		block, rest := pem.Decode(remaining)
		if block == nil {
			break
		}
		remaining = rest
		root, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := root.Verify(x509.VerifyOptions{KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
			t.Fatalf("this process read the system's roots before the public net's were in place, so run the case alone: %v", err)
		}
	}
}
