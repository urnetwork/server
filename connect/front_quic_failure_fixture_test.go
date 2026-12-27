package connect

// Fixtures of the H3 failure tests (front_quic_failure_*_test.go and
// transport_h3_failure_*_test.go): a datagram network in memory whose paths a
// test can break, the front and connect's real handler served over it, a Redis
// in memory behind the handler's rate limit, and clients that stop, go silent
// or misbehave at a chosen step.
//
// Every test runs in a synctest bubble (runTestFailure), so each wait is on
// the bubble's clock: a 30 s handshake timeout costs no real time, the moment
// a step happens is exact, and nothing waits on a network. The front, quic-go,
// http3, the nginx front and connect's handler are the production ones. A
// bubble can't end while a goroutine of it is left, so every test also proves
// that closing the front leaves none.
//
// The front binds its sockets through FrontServerSettings.ListenPacket and
// Listen, so they are the network's, at the route table's loopback addresses.
// No socket carries anything here: the shared route fixture only probes for
// free ports, and newTestFailureDfSocket sets an option on one that is never
// used. Clients dial from documentation addresses.
//
// Goroutine safety: the network, its sockets and paths, and the Redis are safe
// for concurrent use; an env's methods are the test goroutine's.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	quic "github.com/urnetwork/quic-go"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/internal/timersweep"
	"github.com/urnetwork/server/nginx"
	"github.com/urnetwork/server/session"
)

// How long a datagram takes one way between a client and the front.
const testFailureLatency = 10 * time.Millisecond

// The bound on a wait for what must happen, long past every production
// timeout. A broken test fails there, at no real cost.
const testFailureProgressTimeout = time.Hour

// The kinds of QUIC datagram a path tells apart, by the first packet's type. A
// coalesced datagram is of its first packet's kind.
type testFailurePacketKind int

const (
	testFailurePacketInitial testFailurePacketKind = iota
	testFailurePacketZeroRtt
	testFailurePacketHandshake
	testFailurePacketRetry
	testFailurePacketVersionNegotiation
	testFailurePacketShort
)

// The kind of a QUIC datagram's first packet.
func testFailureKindOf(payload []byte) testFailurePacketKind {
	if len(payload) < 5 || payload[0]&0x80 == 0 {
		return testFailurePacketShort
	}
	version := quic.Version(uint32(payload[1])<<24 | uint32(payload[2])<<16 | uint32(payload[3])<<8 | uint32(payload[4]))
	packetType := payload[0] >> 4 & 0x3
	switch version {
	case 0:
		return testFailurePacketVersionNegotiation
	case quic.Version2:
		// RFC 9369 §3.2 moves each type up by one
		packetType = (packetType + 3) % 4
	}
	return []testFailurePacketKind{
		testFailurePacketInitial,
		testFailurePacketZeroRtt,
		testFailurePacketHandshake,
		testFailurePacketRetry,
	}[packetType]
}

// One datagram on its way.
type testFailureDatagram struct {
	from        netip.AddrPort
	to          netip.AddrPort
	payload     []byte
	deliverTime time.Time
}

// A datagram network in memory. Several sockets at one address are a reuseport
// group, whose flows a hash of the source spreads; a datagram to an address
// with no socket is lost; and datagrams arrive in the order they were sent,
// each after testFailureLatency.
type testFailureNetwork struct {
	stateLock sync.Mutex
	// in the order they were bound
	addrSockets map[netip.AddrPort][]*testFailureSocket
}

// A network with no socket.
func newTestFailureNetwork() *testFailureNetwork {
	return &testFailureNetwork{
		addrSockets: map[netip.AddrPort][]*testFailureSocket{},
	}
}

// A new socket at address: the front's, or with a path a client's.
func (self *testFailureNetwork) bind(address netip.AddrPort, path *testFailurePath) *testFailureSocket {
	socket := &testFailureSocket{
		network:    self,
		localAddr:  net.UDPAddrFromAddrPort(address),
		path:       path,
		publicAddr: address,
		wake:       make(chan struct{}),
	}
	self.add(address, socket)
	return socket
}

// A client's socket at address, which no other client may have. It closes with
// the test.
func (self *testFailureNetwork) client(t testing.TB, address string) *testFailureSocket {
	t.Helper()
	addrPort := netip.MustParseAddrPort(address)
	if self.route(addrPort, addrPort) != nil {
		t.Fatalf("a client already has the address %s", address)
	}
	socket := self.bind(addrPort, &testFailurePath{})
	t.Cleanup(func() { socket.Close() })
	return socket
}

// Puts a socket at an address.
func (self *testFailureNetwork) add(address netip.AddrPort, socket *testFailureSocket) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addrSockets[address] = append(self.addrSockets[address], socket)
}

// Takes a socket off an address.
func (self *testFailureNetwork) remove(address netip.AddrPort, socket *testFailureSocket) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addrSockets[address] = slices.DeleteFunc(self.addrSockets[address], func(other *testFailureSocket) bool {
		return other == socket
	})
	if len(self.addrSockets[address]) == 0 {
		delete(self.addrSockets, address)
	}
}

// Fails the writes of every socket at an address, or none.
func (self *testFailureNetwork) failWrites(address netip.AddrPort, err error) {
	self.stateLock.Lock()
	sockets := slices.Clone(self.addrSockets[address])
	self.stateLock.Unlock()
	for _, socket := range sockets {
		func() {
			socket.stateLock.Lock()
			defer socket.stateLock.Unlock()
			socket.writeErr = err
		}()
	}
}

// The socket of an address that a source's flow reaches, or nil.
func (self *testFailureNetwork) route(from netip.AddrPort, to netip.AddrPort) *testFailureSocket {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sockets := self.addrSockets[to]
	if len(sockets) == 0 {
		return nil
	}
	hash := fnv.New32a()
	hash.Write([]byte(from.String()))
	return sockets[int(hash.Sum32()%uint32(len(sockets)))]
}

// Carries one datagram of a socket, through the client's path.
func (self *testFailureNetwork) send(sender *testFailureSocket, to netip.AddrPort, payload []byte) {
	if sender.path != nil {
		if payload = sender.path.carry(true, payload); payload == nil {
			return
		}
	}
	from := sender.currentPublicAddr()
	receiver := self.route(from, to)
	if receiver == nil {
		return
	}
	if receiver.path != nil {
		if payload = receiver.path.carry(false, payload); payload == nil {
			return
		}
	}
	receiver.enqueue(testFailureDatagram{
		from:        from,
		to:          to,
		payload:     slices.Clone(payload),
		deliverTime: time.Now().Add(testFailureLatency),
	})
}

// What a test does to a client's datagrams in each direction. The zero value
// carries every one unchanged.
type testFailurePath struct {
	stateLock sync.Mutex
	// replaces a datagram, given its number in its direction, from 1, when
	// set; nil loses it
	shapeSent     func(number int, payload []byte) []byte
	shapeReceived func(number int, payload []byte) []byte
	// the largest payload carried, zero for any
	maxSentByteCount     int
	maxReceivedByteCount int
	// lose everything while set
	sentSilent     bool
	receivedSilent bool
	// the kinds and the sizes of the datagrams offered so far, lost ones
	// included, in order
	sentKinds         []testFailurePacketKind
	receivedKinds     []testFailurePacketKind
	sentByteCounts    []int
	receivedByteCount int
}

// Changes the path.
func (self *testFailurePath) shape(change func(path *testFailurePath)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	change(self)
}

// Loses everything in both directions from now on, or carries it again.
func (self *testFailurePath) setSilent(silent bool) {
	self.shape(func(path *testFailurePath) {
		path.sentSilent = silent
		path.receivedSilent = silent
	})
}

// The datagram as the path carries it, or nil for a lost one.
func (self *testFailurePath) carry(toFront bool, payload []byte) []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	silent, maxByteCount, shape, number := self.receivedSilent, self.maxReceivedByteCount, self.shapeReceived, 0
	if toFront {
		silent, maxByteCount, shape = self.sentSilent, self.maxSentByteCount, self.shapeSent
		self.sentKinds = append(self.sentKinds, testFailureKindOf(payload))
		self.sentByteCounts = append(self.sentByteCounts, len(payload))
		number = len(self.sentKinds)
	} else {
		self.receivedKinds = append(self.receivedKinds, testFailureKindOf(payload))
		self.receivedByteCount += len(payload)
		number = len(self.receivedKinds)
	}
	if silent || 0 < maxByteCount && maxByteCount < len(payload) {
		return nil
	}
	if shape != nil {
		return shape(number, payload)
	}
	return payload
}

// How many datagrams of kind the client was sent, lost ones included.
func (self *testFailurePath) receivedOfKind(kind testFailurePacketKind) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, receivedKind := range self.receivedKinds {
		if receivedKind == kind {
			count += 1
		}
	}
	return count
}

// The datagrams offered in each direction so far.
func (self *testFailurePath) counts() (sentCount int, receivedCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.sentKinds), len(self.receivedKinds)
}

// Loses the datagrams of one direction whose number is listed.
func testFailureLose(numbers ...int) func(number int, payload []byte) []byte {
	return func(number int, payload []byte) []byte {
		if slices.Contains(numbers, number) {
			return nil
		}
		return payload
	}
}

// Loses every datagram of one direction past the first count.
func testFailureLoseAfter(count int) func(number int, payload []byte) []byte {
	return func(number int, payload []byte) []byte {
		if count < number {
			return nil
		}
		return payload
	}
}

// One end of the network as a net.PacketConn.
type testFailureSocket struct {
	network *testFailureNetwork
	// the address the socket reads as its own, which no rebinding changes
	localAddr *net.UDPAddr
	// the client's path to the front, nil for the front's own sockets
	path *testFailurePath

	stateLock sync.Mutex
	// the address the far end sees
	publicAddr netip.AddrPort
	inbox      []testFailureDatagram
	closed     bool
	// fails every write while set
	writeErr error
	// closed and replaced whenever what a read waits for may have changed
	wake         chan struct{}
	readDeadline time.Time
}

var _ net.PacketConn = (*testFailureSocket)(nil)

// The address the far end sees now.
func (self *testFailureSocket) currentPublicAddr() netip.AddrPort {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.publicAddr
}

// Moves the socket's public address, as a NAT rebinding or a change of network
// does: what it sends next comes from address, and what is on its way to the
// old address is lost.
func (self *testFailureSocket) rebind(address string) {
	publicAddr := netip.MustParseAddrPort(address)
	self.network.remove(self.currentPublicAddr(), self)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.publicAddr = publicAddr
	}()
	self.network.add(publicAddr, self)
}

// Adds a datagram on its way.
func (self *testFailureSocket) enqueue(datagram testFailureDatagram) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return
	}
	self.inbox = append(self.inbox, datagram)
	self.wakeWithLock()
}

// Has every waiting read look again.
func (self *testFailureSocket) wakeWithLock() {
	close(self.wake)
	self.wake = make(chan struct{})
}

// What one look of a read found: a datagram, an error, or how long to wait
// before the next look, non-positive for until woken.
type testFailureRead struct {
	datagram *testFailureDatagram
	err      error
	wait     time.Duration
	wake     chan struct{}
}

// One look for a datagram that has arrived.
func (self *testFailureSocket) look() testFailureRead {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := time.Now()
	if self.closed {
		return testFailureRead{err: net.ErrClosed}
	}
	if !self.readDeadline.IsZero() && !now.Before(self.readDeadline) {
		return testFailureRead{err: os.ErrDeadlineExceeded}
	}
	wait := time.Duration(0)
	if !self.readDeadline.IsZero() {
		wait = self.readDeadline.Sub(now)
	}
	for 0 < len(self.inbox) {
		datagram := self.inbox[0]
		if arrival := datagram.deliverTime.Sub(now); 0 < arrival {
			if wait <= 0 || arrival < wait {
				wait = arrival
			}
			break
		}
		self.inbox = self.inbox[1:]
		// else the mapping it was sent to is gone
		if datagram.to == self.publicAddr {
			return testFailureRead{datagram: &datagram}
		}
	}
	return testFailureRead{wait: wait, wake: self.wake}
}

// net.PacketConn: the next datagram, once it has arrived.
func (self *testFailureSocket) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		read := self.look()
		if read.err != nil {
			return 0, nil, read.err
		}
		if read.datagram != nil {
			return copy(p, read.datagram.payload), net.UDPAddrFromAddrPort(read.datagram.from), nil
		}
		if read.wait <= 0 {
			<-read.wake
			continue
		}
		timer := time.NewTimer(read.wait)
		select {
		case <-read.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// net.PacketConn: never blocks.
func (self *testFailureSocket) WriteTo(p []byte, addr net.Addr) (int, error) {
	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, fmt.Errorf("the network has no address %s", addr)
	}
	err := func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return net.ErrClosed
		}
		return self.writeErr
	}()
	if err != nil {
		return 0, err
	}
	addrPort := udpAddr.AddrPort()
	self.network.send(self, netip.AddrPortFrom(addrPort.Addr().Unmap(), addrPort.Port()), p)
	return len(p), nil
}

// net.PacketConn
func (self *testFailureSocket) Close() error {
	address, open := func() (netip.AddrPort, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return netip.AddrPort{}, false
		}
		self.closed = true
		self.inbox = nil
		self.wakeWithLock()
		return self.publicAddr, true
	}()
	if open {
		self.network.remove(address, self)
	}
	return nil
}

// net.PacketConn
func (self *testFailureSocket) LocalAddr() net.Addr {
	return self.localAddr
}

// net.PacketConn: a write never waits, so only reads have a deadline.
func (self *testFailureSocket) SetDeadline(deadline time.Time) error {
	return self.SetReadDeadline(deadline)
}

// net.PacketConn
func (self *testFailureSocket) SetReadDeadline(deadline time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.readDeadline = deadline
	self.wakeWithLock()
	return nil
}

// net.PacketConn
func (self *testFailureSocket) SetWriteDeadline(time.Time) error {
	return nil
}

// Keeps quic-go from warning that it can't size the socket's buffers.
func (self *testFailureSocket) SetReadBuffer(int) error {
	return nil
}

// As SetReadBuffer.
func (self *testFailureSocket) SetWriteBuffer(int) error {
	return nil
}

// A socket quic-go can set the DF bit on, which is what has it search for a
// larger path MTU: the option is set on a loopback socket never sent from or
// read.
type testFailureDfSocket struct {
	*testFailureSocket
	optionConn *net.UDPConn
}

// Wraps socket. The option's socket closes with it.
func newTestFailureDfSocket(socket *testFailureSocket) (*testFailureDfSocket, error) {
	optionConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	return &testFailureDfSocket{
		testFailureSocket: socket,
		optionConn:        optionConn,
	}, nil
}

// What quic-go sets the DF bit through.
func (self *testFailureDfSocket) SyscallConn() (syscall.RawConn, error) {
	return self.optionConn.SyscallConn()
}

// net.PacketConn
func (self *testFailureDfSocket) Close() error {
	self.optionConn.Close()
	return self.testFailureSocket.Close()
}

// A client's packet conn whose datagrams go through a path: the QUIC datagrams
// above a whodis translation, which the socket's own path sees only as dns.
type testFailureShapedConn struct {
	net.PacketConn
	path *testFailurePath
}

// net.PacketConn: the next datagram the path carries.
func (self *testFailureShapedConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := self.PacketConn.ReadFrom(p)
		if err != nil {
			return n, addr, err
		}
		if payload := self.path.carry(false, p[:n]); payload != nil {
			return copy(p, payload), addr, nil
		}
	}
}

// net.PacketConn: writes what the path carries.
func (self *testFailureShapedConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if payload := self.path.carry(true, p); payload != nil {
		if _, err := self.PacketConn.WriteTo(payload, addr); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// As testFailureSocket.SetReadBuffer.
func (self *testFailureShapedConn) SetReadBuffer(int) error {
	return nil
}

// As testFailureSocket.SetReadBuffer.
func (self *testFailureShapedConn) SetWriteBuffer(int) error {
	return nil
}

// A public tcp listener that accepts nothing.
type testFailureListener struct {
	address   net.Addr
	closed    chan struct{}
	closeOnce sync.Once
}

// net.Listener: waits for the close.
func (self *testFailureListener) Accept() (net.Conn, error) {
	<-self.closed
	return nil, net.ErrClosed
}

// net.Listener
func (self *testFailureListener) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return nil
}

// net.Listener
func (self *testFailureListener) Addr() net.Addr {
	return self.address
}

// What a test changes before its front starts.
type testFailureOptions struct {
	// the front's settings and fakes, as newTestFrontEnv's mutate
	mutate func(env *testFrontEnv)
	// connect's handler settings
	mutateHandler func(settings *ConnectHandlerSettings)
	// serves connect names in place of connect's handler, whose admission,
	// QUIC config and transports stay
	serveConnect func(conn *quic.Conn, carrier ResidentCarrier) bool
	// has the fixture's fake nginx front in place of the real one
	fakeNginx bool
	// binds sockets quic-go sets the DF bit on
	dontFragment bool
	// the transports' stateless reset key, which the front sets none of
	statelessResetKey *quic.StatelessResetKey
}

// A front served over the in-memory network.
type testFailureEnv struct {
	*testFrontEnv
	network *testFailureNetwork
	// the real nginx front, nil with the fake one
	nginxFront *nginx.Front
	handler    *ConnectHandler
	// the exchange the handler's sessions register with
	exchange *Exchange
	// Redis behind the handler
	redis *testFailureRedis
	// what the front counts
	results    chan testFrontConnectionResult
	handshakes chan testFrontQuicHandshake
	// the context of each connection a transport created, accepted or not,
	// which quic-go ends with its close cause
	connContexts chan context.Context
	// the unvalidated-handshake gauge before the front started
	gaugeBefore float64
}

// Runs test in a synctest bubble, with a Redis in memory behind the process's
// Redis pools. What a process starts once and never stops, or opens once from
// its configuration, starts here, outside the bubble.
func runTestFailure(t *testing.T, test func(t *testing.T, memoryRedis *testFailureRedis)) {
	t.Helper()
	// quic-go warns once when it can't size a real socket's buffers, as the
	// option socket's
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	warmLocalTransportPool()
	installTestFailureSigningKey(t)
	t.Cleanup(session.Testing_SetRevocationRecordEnabled(true))
	t.Cleanup(session.Testing_SetRejectExpired(false))
	// a sign-in's use of an account opens no database pool in the bubble
	t.Cleanup(session.Testing_SetGuestUseDaysInMemory())
	t.Cleanup(server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-h3-failure-test-only\n")))
	memoryRedis := installTestFailureRedis(t)
	synctest.Test(t, func(t *testing.T) {
		test(t, memoryRedis)
	})
}

// Starts a front over a new in-memory network, with connect's real handler.
// Everything closes with the test.
func newTestFailureEnv(t *testing.T, memoryRedis *testFailureRedis, options *testFailureOptions) *testFailureEnv {
	t.Helper()
	if options == nil {
		options = &testFailureOptions{}
	}
	env := &testFailureEnv{
		network:      newTestFailureNetwork(),
		redis:        memoryRedis,
		connContexts: make(chan context.Context, 256),
		gaugeBefore:  testutil.ToFloat64(connectQuicUnvalidatedHandshakesGauge),
	}
	env.testFrontEnv = newUnstartedTestFrontEnv(t, func(frontEnv *testFrontEnv) {
		frontEnv.settings.ListenPacket = func(_ string, address string) (net.PacketConn, error) {
			socket := env.network.bind(netip.MustParseAddrPort(address), nil)
			if options.dontFragment {
				return newTestFailureDfSocket(socket)
			}
			return socket, nil
		}
		frontEnv.settings.Listen = func(_ string, address string) (net.Listener, error) {
			return &testFailureListener{
				address: net.TCPAddrFromAddrPort(netip.MustParseAddrPort(address)),
				closed:  make(chan struct{}),
			}, nil
		}
		env.results = observeTestFrontConnectionResults(frontEnv)
		env.handshakes = observeTestFrontQuicHandshakes(frontEnv)
		if options.mutate != nil {
			options.mutate(frontEnv)
		}
	})

	settings := DefaultConnectHandlerSettings()
	settings.H3DatagramStats = &connect.H3DatagramStats{}
	// a budget to see returned; the default has none
	settings.H3MaxTotalConnectionReceiveWindow = 64 * 1024 * 1024
	if options.mutateHandler != nil {
		options.mutateHandler(settings)
	}
	env.exchange = newTestFailureExchange(env.ctx)
	handlerCtx, handlerCancel := context.WithCancel(env.ctx)
	t.Cleanup(handlerCancel)
	env.handler = &ConnectHandler{
		ctx:                handlerCtx,
		cancel:             handlerCancel,
		handlerId:          server.NewId(),
		exchange:           env.exchange,
		settings:           settings,
		quicWindowBudget:   newConnectQuicWindowBudget(settings.H3MaxTotalConnectionReceiveWindow),
		quicHandshakeLimit: newConnectQuicHandshakeLimit(settings.H3MaxUnvalidatedHandshakeCount),
		h3DatagramReassemblyBudget: connect.NewH3DatagramReassemblyBudget(
			settings.H3DatagramSettings.ProcessReassemblyByteCount,
		),
	}
	var front nginxFront = env.front
	if !options.fakeNginx {
		env.nginxFront = newTestNginxFront(t, env.testFrontEnv, env.frontServer.certificateStore, http.NotFoundHandler())
		front = env.nginxFront
	}
	err := env.frontServer.start(env.ctx, front, &testFailureConnectQuic{
		ConnectHandler:    env.handler,
		connContexts:      env.connContexts,
		serveConnect:      options.serveConnect,
		statelessResetKey: options.statelessResetKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// Connect's handler as the front has it, reporting the context of every
// connection its transports create. Each connection it serves takes some of
// the receive window budget first, as a growing one would, so a test sees
// whether the budget is returned.
type testFailureConnectQuic struct {
	*ConnectHandler
	connContexts      chan context.Context
	serveConnect      func(conn *quic.Conn, carrier ResidentCarrier) bool
	statelessResetKey *quic.StatelessResetKey
}

// frontConnectQuic
func (self *testFailureConnectQuic) HandleQuicConn(conn *quic.Conn, carrier ResidentCarrier) bool {
	if self.serveConnect != nil {
		defer self.quicWindowBudget.release(conn)
		return self.serveConnect(conn, carrier)
	}
	self.quicWindowBudget.grant(conn, 1024)
	return self.ConnectHandler.HandleQuicConn(conn, carrier)
}

// frontConnectQuic
func (self *testFailureConnectQuic) NewQuicTransport(conn net.PacketConn) *quic.Transport {
	transport := self.ConnectHandler.NewQuicTransport(conn)
	transport.StatelessResetKey = self.statelessResetKey
	connContext := transport.ConnContext
	transport.ConnContext = func(ctx context.Context, info *quic.ClientInfo) (context.Context, error) {
		select {
		case self.connContexts <- ctx:
		default:
		}
		if connContext == nil {
			return ctx, nil
		}
		return connContext(ctx, info)
	}
	return transport
}

// An exchange that holds connect's sessions and nominates no resident, so it
// touches no store.
func newTestFailureExchange(ctx context.Context) *Exchange {
	exchangeCtx, exchangeCancel := context.WithCancel(ctx)
	settings := DefaultExchangeSettings()
	settings.KeyEventDelivery.Enabled = false
	settings.EnableDrainCoordination = true
	return &Exchange{
		ctx:         exchangeCtx,
		cancel:      exchangeCancel,
		settings:    settings,
		timerSweep:  timersweep.New(timersweep.DefaultTick),
		residents:   map[server.Id]*Resident{},
		connections: map[server.Id]map[server.Id]context.CancelFunc{},
		// what a drain records
		drainedClients:  map[server.Id]struct{}{},
		residentChanges: map[server.Id]chan struct{}{},
		refuseNominationForTest: func(server.Id) bool {
			return true
		},
	}
}

// The socket address of a port kind on the first interface, where the
// fixture's clients dial.
func (self *testFailureEnv) target(portKind string) *net.UDPAddr {
	address, _ := self.address(testFrontInterfaceA, frontFamilyIpv4)
	return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(self.bindAddress(address, portKind)))
}

// The QUIC config of the fixture's clients: the production client's packet
// size and the server's idle timeout, with no keepalive, so a client speaks
// only when a test has it speak.
func testFailureClientConfig() *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout: 30 * time.Second,
		MaxIdleTimeout:       time.Minute,
		InitialPacketSize:    connect.H3InitialPacketByteCount,
	}
}

// A client's TLS config whose ClientHello fits one datagram, with no ML-KEM key
// share, so each step of its handshake is one datagram.
func (self *testFailureEnv) oneDatagramTlsConfig(serverName string, nextProtos []string) *tls.Config {
	tlsConfig := self.clientTlsConfig(serverName, nextProtos)
	tlsConfig.CurvePreferences = []tls.CurveID{tls.X25519}
	return tlsConfig
}

// One client's dial.
type testFailureDial struct {
	socket *testFailureSocket
	// the client's QUIC datagrams, on either port
	path      *testFailurePath
	transport *quic.Transport
	// closes the translation under a whodis client's transport
	closeTranslation func()
	// gives the dial up, as a client that stops trying
	cancel context.CancelFunc
	done   chan struct{}
	// set once done is closed
	conn *quic.Conn
	err  error
}

// Starts a dial of a port kind from socket. shape, when set, changes the path
// of the client's QUIC datagrams before the first leaves. The client's
// transport closes with the test.
func (self *testFailureEnv) startDial(
	socket *testFailureSocket,
	portKind string,
	tlsConfig *tls.Config,
	quicConfig *quic.Config,
	shape func(path *testFailurePath),
) *testFailureDial {
	self.t.Helper()
	ctx, cancel := context.WithCancel(self.ctx)
	dial := &testFailureDial{
		socket:           socket,
		path:             socket.path,
		closeTranslation: func() {},
		cancel:           cancel,
		done:             make(chan struct{}),
	}
	var packetConn net.PacketConn = socket
	if portKind == frontPortWhodis {
		ptSettings := connect.DefaultPacketTranslationSettings()
		ptSettings.DnsTlds = [][]byte{[]byte(testFrontWhodisTld)}
		translation, err := connect.NewPacketTranslation(self.ctx, connect.PacketTranslationModeDns, socket, ptSettings)
		if err != nil {
			self.t.Fatal(err)
		}
		dial.closeTranslation = func() { translation.Close() }
		dial.path = &testFailurePath{}
		packetConn = &testFailureShapedConn{
			PacketConn: translation,
			path:       dial.path,
		}
	}
	dial.transport = &quic.Transport{Conn: packetConn}
	self.t.Cleanup(dial.close)
	if shape != nil {
		dial.path.shape(shape)
	}
	target := self.target(portKind)
	go func() {
		defer close(dial.done)
		dial.conn, dial.err = dial.transport.Dial(ctx, target, tlsConfig, quicConfig)
	}()
	return dial
}

// Ends the client with nothing more sent, as a client whose host died: its
// transport and socket are gone, and the front's datagrams reach no one. Safe
// to call more than once.
func (self *testFailureDial) close() {
	self.socket.path.setSilent(true)
	self.cancel()
	self.transport.Close()
	self.closeTranslation()
	self.socket.Close()
}

// Dials a port kind from a new client at address and waits for its handshake.
func (self *testFailureEnv) dial(address string, portKind string, serverName string, nextProtos []string) *testFailureDial {
	self.t.Helper()
	dial := self.startDial(self.network.client(self.t, address), portKind, self.clientTlsConfig(serverName, nextProtos), testFailureClientConfig(), nil)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("dial %s %s: %v", portKind, serverName, dial.err)
	}
	return dial
}

// Dials the connect name on the quic port from a new client at address.
func (self *testFailureEnv) dialConnect(address string) *testFailureDial {
	self.t.Helper()
	return self.dialConnectOn(frontPortQuic, address)
}

// Dials the connect name on a port from a new client at address, with DATAGRAM
// support for the steps that negotiate it, and waits until the handler serves
// the connection.
func (self *testFailureEnv) dialConnectOn(portKind string, address string) *testFailureDial {
	self.t.Helper()
	quicConfig := testFailureClientConfig()
	quicConfig.EnableDatagrams = true
	dial := self.startDial(self.network.client(self.t, address), portKind, self.clientTlsConfig(testFrontConnectName, nil), quicConfig, nil)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("dial: %v", dial.err)
	}
	self.expectResult("the connect connection", testFailureServedResult(portKind, frontQuicResultConnect))
	return dial
}

// The next value of a channel, which must come.
func nextTestFailure[T any](t testing.TB, values <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(testFailureProgressTimeout):
		t.Fatalf("%s did not happen", what)
		var zero T
		return zero
	}
}

// Waits until ready, looking every testFailureLatency, at most timeout. The
// time it took.
func waitTestFailure(t testing.TB, timeout time.Duration, what string, ready func() bool) time.Duration {
	t.Helper()
	startTime := time.Now()
	for {
		synctest.Wait()
		if ready() {
			return time.Since(startTime)
		}
		if timeout <= time.Since(startTime) {
			t.Fatalf("%s did not happen within %s", what, timeout)
		}
		time.Sleep(testFailureLatency)
	}
}

// Fails unless the next result the front counts is want, and nothing else is
// counted then.
func (self *testFailureEnv) expectResult(what string, want testFrontConnectionResult) {
	self.t.Helper()
	if want.interfaceName == "" {
		want.interfaceName = testFrontInterfaceA
	}
	if result := nextTestFailure(self.t, self.results, what); result != want {
		self.t.Fatalf("%s was counted as %+v, want %+v", what, result, want)
	}
	self.expectNoResult(what)
}

// Fails if the front counted another connection.
func (self *testFailureEnv) expectNoResult(what string) {
	self.t.Helper()
	synctest.Wait()
	select {
	case result := <-self.results:
		self.t.Fatalf("%s: the front counted %+v", what, result)
	default:
	}
}

// The result of a connection whose handshake completed and which connect's
// handler, or the api front, was given.
func testFailureServedResult(portKind string, result string) testFrontConnectionResult {
	return testFrontConnectionResult{
		portKind: portKind,
		result:   result,
		reason:   frontQuicResultReasonNone,
		class:    frontQuicHandshakeClassNone,
	}
}

// The unvalidated handshakes the handler holds, and the gauge's change since
// the front started.
func (self *testFailureEnv) unvalidatedHandshakes() (int64, int64) {
	gauge := int64(testutil.ToFloat64(connectQuicUnvalidatedHandshakesGauge) - self.gaugeBefore)
	return self.handler.quicHandshakeLimit.count.Load(), gauge
}

// What of a connection the front and the handler still hold, empty for
// nothing: unvalidated handshakes by the limit and by its gauge, connections
// the handler serves, receive window, sessions registered with the exchange,
// rate limit charges not yet released, and api connections.
func (self *testFailureEnv) held() string {
	held := []string{}
	hold := func(what string, count int64) {
		if count != 0 {
			held = append(held, fmt.Sprintf("%s %d", what, count))
		}
	}
	count, gauge := self.unvalidatedHandshakes()
	hold("unvalidated handshakes", count)
	hold("unvalidated handshake gauge", gauge)
	hold("connections served", func() int64 {
		self.handler.activeLock.Lock()
		defer self.handler.activeLock.Unlock()
		return int64(self.handler.activeCount)
	}())
	hold("receive window bytes", int64(self.handler.quicWindowBudget.grantedByteCount()))
	hold("registered sessions", func() int64 {
		self.exchange.stateLock.Lock()
		defer self.exchange.stateLock.Unlock()
		return int64(len(self.exchange.connections))
	}())
	charged, released := self.redis.totals()
	if !maps.Equal(charged, released) {
		held = append(held, fmt.Sprintf("rate limit charges %v of which released %v", charged, released))
	}
	hold("api connections", int64(self.frontServer.openCount.Value()))
	return strings.Join(held, ", ")
}

// Waits, at most timeout, until nothing of any connection is held. The time
// it took.
func (self *testFailureEnv) waitReleased(what string, timeout time.Duration) time.Duration {
	self.t.Helper()
	startTime := time.Now()
	for {
		synctest.Wait()
		held := self.held()
		if held == "" {
			return time.Since(startTime)
		}
		if timeout <= time.Since(startTime) {
			self.t.Fatalf("%s: after %s the front still holds %s", what, timeout, held)
		}
		time.Sleep(testFailureLatency)
	}
}

// The connection cap of each address and class on the first interface.
func (self *testFailureEnv) connectionCap() int {
	return self.routeTable.Interfaces[0].RateLimit.NetConnections
}

// How many connections of either class an address holds under the cap: with
// the real nginx front, what is missing of the whole cap, which is taken and
// given back; with the fake one, what it counts.
func (self *testFailureEnv) slotsTaken(address string) int {
	self.t.Helper()
	if self.nginxFront == nil {
		self.front.stateLock.Lock()
		defer self.front.stateLock.Unlock()
		taken := 0
		for key, count := range self.front.connectionCounts {
			if strings.Contains(key, " "+address+" ") {
				taken += count
			}
		}
		return taken
	}
	free := 0
	for _, nameClass := range []nginx.NameClass{nginx.NameClassConnect, nginx.NameClassApi} {
		for {
			release, ok := self.nginxFront.AcquireQuicConnection(testFrontInterfaceA, netip.MustParseAddr(address), nameClass)
			if !ok {
				break
			}
			free += 1
			defer release()
		}
	}
	return 2*self.connectionCap() - free
}

// Fails unless an address holds no connection of either class under the cap.
func (self *testFailureEnv) expectNoSlotHeld(what string, address string) {
	self.t.Helper()
	if slots := self.slotsTaken(address); slots != 0 {
		self.t.Fatalf("%s: %s still holds %d connections", what, address, slots)
	}
}

// The goroutines of the calling goroutine's bubble, once every other one is
// blocked or gone.
func testFailureGoroutineCount(t testing.TB) int {
	t.Helper()
	synctest.Wait()
	stacks := make([]byte, 64*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	// the calling goroutine is listed first
	header, _, _ := bytes.Cut(stacks, []byte("\n"))
	_, bubble, ok := bytes.Cut(header, []byte("synctest bubble "))
	if !ok {
		t.Fatalf("not in a bubble: %s", header)
	}
	bubble, _, _ = bytes.Cut(bubble, []byte("]"))
	count := 0
	for line := range bytes.Lines(stacks) {
		if bytes.HasPrefix(line, []byte("goroutine ")) && bytes.Contains(line, []byte("synctest bubble "+string(bubble)+"]")) {
			count += 1
		}
	}
	return count
}

// How the server closed a client's connection: the application code and
// reason it sent, or false for any other end.
func testFailureApplicationClose(conn *quic.Conn) (quic.ApplicationErrorCode, string, bool) {
	<-conn.Context().Done()
	var applicationErr *quic.ApplicationError
	if errors.As(context.Cause(conn.Context()), &applicationErr) && applicationErr.Remote {
		return applicationErr.ErrorCode, applicationErr.ErrorMessage, true
	}
	return 0, "", false
}

// Fails unless the server closed a client's connection with an application
// code and reason.
func expectTestFailureClose(t testing.TB, what string, conn *quic.Conn, wantCode quic.ApplicationErrorCode, wantReason string) {
	t.Helper()
	code, reason, ok := testFailureApplicationClose(conn)
	if !ok || code != wantCode || reason != wantReason {
		t.Fatalf("%s: the client saw %v, want application error %#x %q", what, context.Cause(conn.Context()), wantCode, wantReason)
	}
}

// Lets the process sign the credentials of connect's sessions: with the fixture
// vault's key when the process has one, and otherwise with a new key in a
// vault of the test's own.
func installTestFailureSigningKey(t testing.TB) {
	t.Helper()
	if _, err := server.Vault.SimpleResource("jwt.yml"); err == nil {
		return
	}
	const keyPath = "tls/h3-failure.example/h3-failure.example.key"
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyDer, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	vaultDir := t.TempDir()
	// the vault lays a tls path out by version
	keyFile := filepath.Join(vaultDir, "all", "tls", testFrontVaultVersion, "h3-failure.example", "h3-failure.example.key")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARP_VAULT_HOME", vaultDir)
	t.Cleanup(server.Vault.PushSimpleResource("jwt.yml", []byte("tls_key_paths:\n  - "+keyPath+"\n")))
}

// Connect handler settings for authenticated sessions: the announcement waits
// out the test in its first window, before it touches the database.
func testFailureSessionSettings(settings *ConnectHandlerSettings) {
	settings.ConnectionAnnounceTimeout = 1000 * time.Hour
}

// A connect client's session, authenticated, with its stream open.
type testFailureSession struct {
	dial     *testFailureDial
	stream   *quic.Stream
	framer   *connect.Framer
	clientId server.Id
	// whether the session negotiated the hybrid lanes
	hybrid bool
}

// A connect client's auth message, with a signed client credential.
func newTestFailureAuth(hybrid bool) (*protocol.Auth, server.Id) {
	clientId := server.NewId()
	byJwt := session.NewByJwt(server.NewId(), server.NewId(), "h3-failure", false, false).Client(server.NewId(), clientId)
	auth := &protocol.Auth{
		ByJwt:      byJwt.Testing_Sign(),
		AppVersion: "0.0.0",
		InstanceId: server.NewId().Bytes(),
	}
	if hybrid {
		auth.H3DatagramVersion = connect.H3DatagramProtocolVersion
	}
	return auth, clientId
}

// The framed bytes of a connect auth message, as a client's stream carries
// them.
func testFailureAuthBytes(t testing.TB, auth *protocol.Auth) []byte {
	t.Helper()
	frame, err := connect.EncodeFrame(auth, connect.DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer connect.MessagePoolReturn(frame)
	framed := &bytes.Buffer{}
	if err := connect.NewFramer(DefaultConnectHandlerSettings().FramerSettings).Write(framed, frame); err != nil {
		t.Fatal(err)
	}
	return framed.Bytes()
}

// Opens a session on a dialed connect connection, and fails unless the server
// accepts it, with the hybrid lanes when asked.
func (self *testFailureEnv) openSession(dial *testFailureDial, hybrid bool) *testFailureSession {
	self.t.Helper()
	stream, err := dial.conn.OpenStreamSync(self.ctx)
	if err != nil {
		self.t.Fatal(err)
	}
	auth, clientId := newTestFailureAuth(hybrid)
	if _, err := stream.Write(testFailureAuthBytes(self.t, auth)); err != nil {
		self.t.Fatal(err)
	}
	clientSession := &testFailureSession{
		dial:     dial,
		stream:   stream,
		framer:   connect.NewFramer(DefaultConnectHandlerSettings().FramerSettings),
		clientId: clientId,
		hybrid:   hybrid,
	}
	responseBytes, err := clientSession.framer.Read(stream)
	if err != nil {
		self.t.Fatalf("the session was not accepted: %v", err)
	}
	defer connect.MessagePoolReturn(responseBytes)
	message, err := connect.DecodeFrame(responseBytes)
	if err != nil {
		self.t.Fatal(err)
	}
	response, ok := message.(*protocol.Auth)
	if !ok || (response.H3DatagramAcceptedVersion == connect.H3DatagramProtocolVersion) != hybrid {
		self.t.Fatalf("the session was accepted as %+v, hybrid %t", message, hybrid)
	}
	return clientSession
}

// Dials the connect name from a new client at address and opens a session.
func (self *testFailureEnv) dialSession(address string, hybrid bool) *testFailureSession {
	self.t.Helper()
	quicConfig := testFailureClientConfig()
	quicConfig.EnableDatagrams = hybrid
	dial := self.startDial(self.network.client(self.t, address), frontPortQuic, self.clientTlsConfig(testFrontConnectName, nil), quicConfig, nil)
	<-dial.done
	if dial.err != nil {
		self.t.Fatalf("dial: %v", dial.err)
	}
	return self.openSession(dial, hybrid)
}

// Whether the handler holds the session, registered with its exchange.
func (self *testFailureEnv) sessionRegistered(clientSession *testFailureSession) bool {
	self.exchange.stateLock.Lock()
	defer self.exchange.stateLock.Unlock()
	return 0 < len(self.exchange.connections[clientSession.clientId])
}

// Redis in memory, behind the process's own Redis pools: a go-redis hook that
// answers every command itself, so the production callers run unchanged and no
// connection is ever opened. It keeps the rate limit's counters, and a test has
// it fail or hold the commands that follow.
type testFailureRedis struct {
	stateLock sync.Mutex
	// as INCR and DECR leave them
	keyCounts map[string]int64
	// what the rate limit finds already in its burst and total counters
	preloadBurstCount int64
	preloadTotalCount int64
	// the charges and releases of each total counter
	keyCharges  map[string]int64
	keyReleases map[string]int64
	// fails every command while set
	err error
	// holds every command until it closes while set, or until the command's
	// context ends
	hold chan struct{}
	// with hold, holds past the command's context: a store that answers a
	// command its caller no longer waits for
	holdPastContext bool
	// commands so far
	commandCount int
}

// The authentication pool's Redis, which never answers: the revocation checks
// of a tagged credential then accept it without a database.
type testFailureAuthRedis struct{}

// Puts a Redis in memory behind the process's pools until the test ends. The
// pools' address is a documentation address, and their dial hooks refuse every
// dial.
func installTestFailureRedis(t testing.TB) *testFailureRedis {
	t.Helper()
	memoryRedis := &testFailureRedis{
		keyCounts:   map[string]int64{},
		keyCharges:  map[string]int64{},
		keyReleases: map[string]int64{},
	}
	popVault := server.Vault.PushSimpleResource("redis.yml", []byte("cluster: false\nauthority: 192.0.2.1:6379\npassword: synthetic\ndb: 0\n"))
	popConfig := server.Config.PushSimpleResource("redis.yml", []byte("min_connections: 0\nmax_connections: 8\n"))
	t.Cleanup(func() {
		server.RedisReset()
		popConfig()
		popVault()
	})
	openTestFailureRedis(t, memoryRedis)
	return memoryRedis
}

// Reopens the process's Redis pools with hook behind the one the rate limit and
// the sessions use, and no Redis behind the authentication pool. No pool is left
// without a hook of these, so nothing dials.
func openTestFailureRedis(t testing.TB, hook redis.Hook) {
	t.Helper()
	server.RedisReset()
	server.Redis(context.Background(), func(client server.RedisClient) {
		client.AddHook(hook)
	})
	err := server.RedisAuth(context.Background(), func(_ context.Context, client server.RedisClient) error {
		client.AddHook(&testFailureAuthRedis{})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Fails every command from now on, or none.
func (self *testFailureRedis) fail(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.err = err
}

// Holds every command from now on, until the returned release or the end of
// the command's context.
func (self *testFailureRedis) holdCommands() (release func()) {
	return self.holdCommandsWithContext(false)
}

// Holds every command from now on until the returned release, past the end of
// the command's context, as a store answers a command its caller stopped
// waiting for.
func (self *testFailureRedis) holdCommandsPastContext() (release func()) {
	return self.holdCommandsWithContext(true)
}

func (self *testFailureRedis) holdCommandsWithContext(pastContext bool) (release func()) {
	hold := make(chan struct{})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hold = hold
	self.holdPastContext = pastContext
	return sync.OnceFunc(func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		close(hold)
		self.hold = nil
		self.holdPastContext = false
	})
}

// Has the rate limit find connections already counted.
func (self *testFailureRedis) preload(burstCount int64, totalCount int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.preloadBurstCount = burstCount
	self.preloadTotalCount = totalCount
}

// The charges and the releases of each total counter.
func (self *testFailureRedis) totals() (charged map[string]int64, released map[string]int64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.keyCharges), maps.Clone(self.keyReleases)
}

// The charges of every total counter together.
func (self *testFailureRedis) chargeCount() int64 {
	charged, _ := self.totals()
	count := int64(0)
	for _, charges := range charged {
		count += charges
	}
	return count
}

// How many commands were sent.
func (self *testFailureRedis) commands() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.commandCount
}

// Answers one command: the counters, OK, and nothing for any other read.
func (self *testFailureRedis) applyWithLock(cmd redis.Cmder) {
	if self.applyReleaseWithLock(cmd) {
		return
	}
	key := ""
	if args := cmd.Args(); 1 < len(args) {
		key = fmt.Sprint(args[1])
	}
	isTotal := strings.Contains(key, "}total_")
	preloadCount := int64(0)
	if isTotal {
		preloadCount = self.preloadTotalCount
	} else if strings.Contains(key, "}burst_") {
		preloadCount = self.preloadBurstCount
	}
	switch cmd := cmd.(type) {
	case *redis.IntCmd:
		switch cmd.Name() {
		case "incr":
			self.keyCounts[key] += 1
			if isTotal {
				self.keyCharges[key] += 1
			}
		case "decr":
			self.keyCounts[key] -= 1
			if isTotal {
				self.keyReleases[key] += 1
			}
		}
		cmd.SetVal(preloadCount + self.keyCounts[key])
	case *redis.BoolCmd:
		cmd.SetVal(true)
	case *redis.StatusCmd:
		cmd.SetVal("OK")
	case *redis.StringCmd:
		cmd.SetErr(redis.Nil)
	}
}

// Answers the release of a connection from its total counter, the one script
// the rate limit runs (server connectionTotalReleaseScript, EVALSHA or EVAL with
// the counter as its one key): a DECR, and the counter deleted once it falls to
// zero or below. False for any other command.
func (self *testFailureRedis) applyReleaseWithLock(cmd redis.Cmder) bool {
	scriptCmd, ok := cmd.(*redis.Cmd)
	if !ok || (scriptCmd.Name() != "evalsha" && scriptCmd.Name() != "eval") {
		return false
	}
	args := scriptCmd.Args()
	if len(args) < 4 || fmt.Sprint(args[2]) != "1" {
		return false
	}
	key := fmt.Sprint(args[3])
	if !strings.Contains(key, "}total_") {
		return false
	}
	self.keyCounts[key] -= 1
	self.keyReleases[key] += 1
	count := self.preloadTotalCount + self.keyCounts[key]
	if count <= 0 {
		delete(self.keyCounts, key)
	}
	scriptCmd.SetVal(count)
	return true
}

// Answers commands together, after any hold.
func (self *testFailureRedis) serve(ctx context.Context, cmds []redis.Cmder) error {
	hold, holdPastContext, err := func() (chan struct{}, bool, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.commandCount += len(cmds)
		return self.hold, self.holdPastContext, self.err
	}()
	if hold != nil && holdPastContext {
		<-hold
	} else if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		for _, cmd := range cmds {
			cmd.SetErr(err)
		}
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, cmd := range cmds {
		self.applyWithLock(cmd)
	}
	for _, cmd := range cmds {
		if cmdErr := cmd.Err(); cmdErr != nil {
			return cmdErr
		}
	}
	return nil
}

var _ redis.Hook = (*testFailureRedis)(nil)

// The error of a dial of any Redis, which these tests never make.
var errTestFailureRedisDial = errors.New("the H3 failure tests open no Redis connection")

// redis.Hook: refuses every dial.
func (self *testFailureRedis) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, errTestFailureRedisDial
	}
}

// redis.Hook: answers the command.
func (self *testFailureRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return self.serve(ctx, []redis.Cmder{cmd})
	}
}

// redis.Hook: answers the commands.
func (self *testFailureRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		return self.serve(ctx, cmds)
	}
}

var _ redis.Hook = (*testFailureAuthRedis)(nil)

// redis.Hook: refuses every dial.
func (self *testFailureAuthRedis) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, errTestFailureRedisDial
	}
}

// redis.Hook: fails the command.
func (self *testFailureAuthRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		cmd.SetErr(errTestFailureRedisDial)
		return errTestFailureRedisDial
	}
}

// redis.Hook: fails the commands.
func (self *testFailureAuthRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			cmd.SetErr(errTestFailureRedisDial)
		}
		return errTestFailureRedisDial
	}
}
