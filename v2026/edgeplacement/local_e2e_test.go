package edgeplacement

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/big"
	"math/bits"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
)

// The blocks of one edge and their share of the split's 100 buckets, as
// services.yml weights connect's.
var testEdgeBlockBuckets = []struct {
	block   string
	buckets int
}{
	{block: "beta", buckets: 1},
	{block: "g1", buckets: 24},
	{block: "g2", buckets: 25},
	{block: "g3", buckets: 25},
	{block: "g4", buckets: 25},
}

// The block the lb split of an edge sends a flow to: the kernel's HMARK over
// the source address and port, jhash_3words as xt_HMARK computes it, scaled to
// the 100 buckets.
func testEdgeBlock(source netip.AddrPort, seed uint32) string {
	source4 := source.Addr().As4()
	a := uint32(0)
	b := uint32(source4[0])<<24 | uint32(source4[1])<<16 | uint32(source4[2])<<8 | uint32(source4[3])
	c := uint32(source.Port())
	initial := seed + 0xdeadbeef + 3<<2
	a, b, c = a+initial, b+initial, c+initial
	c ^= b
	c -= bits.RotateLeft32(b, 14)
	a ^= c
	a -= bits.RotateLeft32(c, 11)
	b ^= a
	b -= bits.RotateLeft32(a, 25)
	c ^= b
	c -= bits.RotateLeft32(b, 16)
	a ^= c
	a -= bits.RotateLeft32(c, 4)
	b ^= a
	b -= bits.RotateLeft32(a, 14)
	c ^= b
	c -= bits.RotateLeft32(b, 24)
	bucket := int(uint64(c) * 100 >> 32)
	for _, block := range testEdgeBlockBuckets {
		if bucket < block.buckets {
			return block.block
		}
		bucket -= block.buckets
	}
	return ""
}

// One edge's front on loopback: tls for the platform name and an upgrade per
// window, split over the edge's blocks by the source port the kernel gave the
// flow.
type testEdge struct {
	certificate tls.Certificate

	stateLock sync.Mutex
	server    *httptest.Server
	// the address dials of the edge reach, kept while it is stopped so they
	// are refused
	address string
	// refuses each upgrade, as a draining block does
	draining      bool
	conns         []*websocket.Conn
	upgrades      int
	blockUpgrades map[string]int
}

func newTestEdge(t *testing.T, certificate tls.Certificate) *testEdge {
	edge := &testEdge{
		certificate:   certificate,
		blockUpgrades: map[string]int{},
	}
	edge.start()
	t.Cleanup(edge.stop)
	return edge
}

func (self *testEdge) start() {
	server := httptest.NewUnstartedServer(http.HandlerFunc(self.serve))
	server.Config.ErrorLog = log.New(testDiscard{}, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{self.certificate}}
	server.StartTLS()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.server = server
	self.address = server.Listener.Addr().String()
}

type testDiscard struct{}

func (testDiscard) Write(p []byte) (int, error) {
	return len(p), nil
}

// The listener closes first, so a window whose connection ends finds no one.
func (self *testEdge) stop() {
	server, conns := func() (*httptest.Server, []*websocket.Conn) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		server, conns := self.server, self.conns
		self.server, self.conns = nil, nil
		return server, conns
	}()
	if server == nil {
		return
	}
	server.Listener.Close()
	for _, conn := range conns {
		conn.Close()
	}
	server.Close()
}

func (self *testEdge) serve(w http.ResponseWriter, request *http.Request) {
	draining := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.draining
	}()
	if draining {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := upgrader.Upgrade(w, request, nil)
	if err != nil {
		return
	}
	block := testEdgeBlock(netip.MustParseAddrPort(request.RemoteAddr), 0xcafe)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.conns = append(self.conns, conn)
		self.upgrades += 1
		self.blockUpgrades[block] += 1
	}()
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			conn.Close()
			return
		}
	}
}

func (self *testEdge) setDraining(draining bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.draining = draining
}

func (self *testEdge) dialAddress() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.address
}

func (self *testEdge) counts() (upgrades int, blockUpgrades map[string]int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.upgrades, maps.Clone(self.blockUpgrades)
}

// The fleet as a proxy's dials see it: each edge's addresses reach its front,
// and the platform's name, which the test never resolves, reaches nothing.
type testEdgeFleet struct {
	roots *x509.CertPool
	// edge address to the edge
	edges map[netip.Addr]*testEdge

	stateLock sync.Mutex
	// dials by address, "" for a name
	dials map[netip.Addr]int
	names int
}

func (self *testEdgeFleet) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || addrPort.Port() != 443 {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.names += 1
		return nil, errors.New("test: no route to a name")
	}
	edge := self.edges[addrPort.Addr()]
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dials[addrPort.Addr()] += 1
	}()
	if edge == nil {
		return nil, errors.New("test: no route to this address")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp4", edge.dialAddress())
}

// Dials so far of the local host, of every other host and of names.
func (self *testEdgeFleet) dialCounts() (local int, remote int, names int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for address, count := range self.dials {
		if slices.Contains(testLocalIpv4s, address) {
			local += count
		} else {
			remote += count
		}
	}
	return local, remote, self.names
}

func newTestEdgeCertificate(t *testing.T, host string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{Organization: []string{"edge placement test"}},
		DNSNames:              []string{host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}, roots
}

// One hosted window's client: an h1 transport of its own strategy, placed by
// the process's placement, as a hosted device's are.
func openTestWindow(t *testing.T, ctx context.Context, fleet *testEdgeFleet, placement connect.PlatformPlacement, index int) *connect.PlatformTransport {
	t.Helper()
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	strategySettings.TlsConfig = &tls.Config{RootCAs: fleet.roots}
	strategySettings.DialContextSettings = &connect.DialContextSettings{DialContext: fleet.dial}
	strategy := connect.NewClientStrategy(ctx, strategySettings)
	t.Cleanup(strategy.Close)
	settings := connect.DefaultPlatformTransportSettings()
	settings.Log = connect.NewNoopLogger()
	settings.Placement = placement
	settings.EnableH1Plus = false
	settings.ReconnectJitter = 0
	settings.ReconnectTimeout = 50 * time.Millisecond
	transport := connect.NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		connect.NewRouteManager(ctx, fmt.Sprintf("window-%d", index)),
		"wss://"+testLocalPlatformHost,
		&connect.ClientAuth{
			ByJwt:      "test",
			InstanceId: connect.NewId(),
			AppVersion: "test",
		},
		connect.TransportModeH1,
		settings,
	)
	t.Cleanup(func() {
		transport.Close()
	})
	return transport
}

func waitTestCondition(t *testing.T, what string, condition func() bool) {
	t.Helper()
	endTime := time.Now().Add(60 * time.Second)
	for !condition() {
		if endTime.Before(time.Now()) {
			t.Fatalf("%s", what)
		}
		select {
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A process on an edge, end to end over loopback: its windows dial real fronts
// through the placement, the client strategies and the transports.
//
//   - Every window lands on the process's own edge, and its blocks share the
//     windows by the source ports the kernel chose: no block is hot.
//   - The local front goes down with every window on it. Each window reaches
//     another edge in the dial that found the local front down, one local dial
//     each, and no window opened after the first failure dials it at all.
//   - The local front comes back: once the hold ends new windows are local.
//   - The local front drains: a window it refuses reaches another edge in the
//     same dial, its established windows stay, and the next windows go
//     elsewhere until the hold, the second in a row, ends.
//   - The local host reaches the band's edge: new windows are drawn over the
//     others.
//
// No dial resolves the platform's name.
func TestLocalPlacementEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	certificate, roots := newTestEdgeCertificate(t, testLocalPlatformHost)
	localEdge := newTestEdge(t, certificate)
	fleet := &testEdgeFleet{
		roots: roots,
		edges: map[netip.Addr]*testEdge{
			testLocalIpv4s[0]:                localEdge,
			testLocalIpv4s[1]:                localEdge,
			netip.MustParseAddr("192.0.2.2"): newTestEdge(t, certificate),
			netip.MustParseAddr("192.0.2.3"): newTestEdge(t, certificate),
			netip.MustParseAddr("192.0.2.4"): newTestEdge(t, certificate),
		},
		dials: map[netip.Addr]int{},
	}
	clock := &testPlacementClock{now: time.Now()}
	store := newTestLocalStore(clock.Now())
	placementSettings := testLocalSettings()
	// math/rand's top-level functions: windows dial from many goroutines
	placement := newTestLocalPlacement(t, placementSettings, store, clock, globalPlacementRandom{})
	windows := []*connect.PlatformTransport{}
	// opens windows one after another, each connected before the next
	open := func(count int) []*connect.PlatformTransport {
		opened := []*connect.PlatformTransport{}
		for range count {
			window := openTestWindow(t, ctx, fleet, placement, len(windows))
			windows = append(windows, window)
			opened = append(opened, window)
			waitTestCondition(t, "a window did not connect", window.IsConnected)
		}
		return opened
	}
	// what `run` added: windows upgraded on the local front and elsewhere, and
	// dials of each
	type traffic struct {
		localUpgrades  int
		remoteUpgrades int
		localDials     int
		remoteDials    int
	}
	read := func() traffic {
		localUpgrades, _ := localEdge.counts()
		remoteUpgrades := 0
		for _, edge := range fleet.edges {
			if edge != localEdge {
				upgrades, _ := edge.counts()
				remoteUpgrades += upgrades
			}
		}
		localDials, remoteDials, _ := fleet.dialCounts()
		return traffic{
			localUpgrades:  localUpgrades,
			remoteUpgrades: remoteUpgrades,
			localDials:     localDials,
			remoteDials:    remoteDials,
		}
	}
	measure := func(run func()) traffic {
		before := read()
		run()
		after := read()
		return traffic{
			localUpgrades:  after.localUpgrades - before.localUpgrades,
			remoteUpgrades: after.remoteUpgrades - before.remoteUpgrades,
			localDials:     after.localDials - before.localDials,
			remoteDials:    after.remoteDials - before.remoteDials,
		}
	}

	// steady: all local, spread over the blocks
	windowCount := 120
	if got, want := measure(func() { open(windowCount) }), (traffic{localUpgrades: windowCount, localDials: windowCount}); got != want {
		t.Fatalf("steady: %+v, want %+v: every window local, one dial each", got, want)
	}
	_, blockUpgrades := localEdge.counts()
	for _, block := range testEdgeBlockBuckets {
		// each g block's share is 24% or 25%; 12% to 40% is more than three
		// standard deviations around it, and half of the windows on one block
		// is far outside
		share := float64(blockUpgrades[block.block]) / float64(windowCount)
		if 1 < block.buckets && (share < 0.12 || 0.40 < share) {
			t.Errorf("steady: block %s took %.2f of the windows (%v)", block.block, share, blockUpgrades)
		}
	}
	t.Logf("steady: %d windows local over the blocks %v", windowCount, blockUpgrades)

	// the local front goes down with every window on it
	fallbacksBefore := testutil.ToFloat64(placementLocalFallbacksCounter.WithLabelValues(placementCauseRefused))
	holdsBefore := testutil.ToFloat64(placementLocalHoldsCounter)
	startTime := time.Now()
	outage := measure(func() {
		localEdge.stop()
		waitTestCondition(t, "not every window reached another edge", func() bool {
			return read().remoteUpgrades == windowCount &&
				!slices.ContainsFunc(windows, func(window *connect.PlatformTransport) bool { return !window.IsConnected() })
		})
	})
	t.Logf("outage: %d windows on other edges in %s: %+v", windowCount, time.Since(startTime), outage)
	if want := (traffic{remoteUpgrades: windowCount, localDials: windowCount, remoteDials: windowCount}); outage != want {
		t.Errorf("outage: %+v, want %+v: one refused local dial and one dial elsewhere per window", outage, want)
	}
	waitTestCondition(t, "not every fallback was counted", func() bool {
		return testutil.ToFloat64(placementLocalFallbacksCounter.WithLabelValues(placementCauseRefused))-fallbacksBefore == float64(windowCount)
	})
	if got := testutil.ToFloat64(placementLocalHoldsCounter) - holdsBefore; got != 1 {
		t.Errorf("outage: %v holds, want one for the whole outage", got)
	}
	if got, want := measure(func() { open(20) }), (traffic{remoteUpgrades: 20, remoteDials: 20}); got != want {
		t.Errorf("outage: new windows %+v, want %+v: the held local front is not dialed", got, want)
	}

	// it comes back, and is preferred once the hold ends
	localEdge.start()
	if got, want := measure(func() { open(5) }), (traffic{remoteUpgrades: 5, remoteDials: 5}); got != want {
		t.Errorf("held: %+v, want %+v", got, want)
	}
	clock.advance(placementSettings.LocalFailHold)
	store.refreshTime(clock.Now())
	placement.tick()
	recovered := []*connect.PlatformTransport{}
	if got, want := measure(func() { recovered = open(20) }), (traffic{localUpgrades: 20, localDials: 20}); got != want {
		t.Errorf("recovered: %+v, want %+v: every new window local", got, want)
	}

	// it drains: established windows stay, a refused window goes elsewhere
	localEdge.setDraining(true)
	if got, want := measure(func() { open(1) }), (traffic{remoteUpgrades: 1, localDials: 1, remoteDials: 1}); got != want {
		t.Errorf("draining: the first window %+v, want %+v", got, want)
	}
	waitTestCondition(t, "the refusal did not hold the local front", func() bool {
		return testutil.ToFloat64(placementLocalHoldsCounter)-holdsBefore == 2
	})
	if got, want := measure(func() { open(10) }), (traffic{remoteUpgrades: 10, remoteDials: 10}); got != want {
		t.Errorf("draining: the next windows %+v, want %+v", got, want)
	}
	if slices.ContainsFunc(recovered, func(window *connect.PlatformTransport) bool { return !window.IsConnected() }) {
		t.Error("draining: an established local window lost its connection")
	}
	localEdge.setDraining(false)
	clock.advance(placementSettings.LocalFailHold)
	store.refreshTime(clock.Now())
	placement.tick()
	if got, want := measure(func() { open(5) }), (traffic{remoteUpgrades: 5, remoteDials: 5}); got != want {
		t.Errorf("after one hold: %+v, want %+v: the second hold in a row is twice as long", got, want)
	}
	clock.advance(placementSettings.LocalFailHold)
	store.refreshTime(clock.Now())
	placement.tick()
	if got, want := measure(func() { open(10) }), (traffic{localUpgrades: 10, localDials: 10}); got != want {
		t.Errorf("drained: %+v, want %+v: every new window local", got, want)
	}

	// the balance: at the band's edge the other hosts take the arrivals
	func() {
		store.stateLock.Lock()
		defer store.stateLock.Unlock()
		for _, load := range store.loadRecords {
			load.Residents = 95000
		}
		store.loadRecords[0] = testPlacementLoad(testLocalHost, 115000, 100, 0.5, clock.Now())
	}()
	placement.tick()
	if got, want := measure(func() { open(20) }), (traffic{remoteUpgrades: 20, remoteDials: 20}); got != want {
		t.Errorf("past the band: %+v, want %+v", got, want)
	}

	if _, _, names := fleet.dialCounts(); names != 0 {
		t.Errorf("%d dials resolved the platform's name, want none", names)
	}
}

// The split of one edge's flows to itself. By source address and port, the
// source ports of many flows spread over the blocks by weight; by address
// alone, the rule for an address outside lb_alt_port_hash_sources, every flow
// of the host lands on one block, which is why such an address is never
// preferred.
func TestEdgeBlockSplitNeedsThePort(t *testing.T) {
	source := netip.MustParseAddr("192.0.2.1")
	for _, seed := range []uint32{0, 0xcafe, 0xffffffff} {
		counts := map[string]int{}
		flowCount := 20000
		// the odd ports of the edges' range, as connect() takes them for one
		// destination
		for i := range flowCount {
			counts[testEdgeBlock(netip.AddrPortFrom(source, uint16(20001+2*i)), seed)] += 1
		}
		for _, block := range testEdgeBlockBuckets {
			share := float64(counts[block.block]) / float64(flowCount)
			want := float64(block.buckets) / 100
			if share < want-0.015 || want+0.015 < share {
				t.Errorf("seed %#x: block %s took %.3f of the flows, want %.2f", seed, block.block, share, want)
			}
		}
		alone := map[string]int{}
		for range 100 {
			alone[testEdgeBlock(netip.AddrPortFrom(source, 0), seed)] += 1
		}
		if len(alone) != 1 {
			t.Errorf("seed %#x: an address-only hash spread one source over %v", seed, alone)
		}
	}
	// random ports spread as well
	random := rand.New(rand.NewPCG(31, 32))
	counts := map[string]int{}
	for range 20000 {
		counts[testEdgeBlock(netip.AddrPortFrom(source, uint16(20000+random.IntN(41000))), 0xcafe)] += 1
	}
	for _, block := range testEdgeBlockBuckets {
		if share, want := float64(counts[block.block])/20000, float64(block.buckets)/100; share < want-0.015 || want+0.015 < share {
			t.Errorf("random ports: block %s took %.3f of the flows, want %.2f", block.block, share, want)
		}
	}
}
