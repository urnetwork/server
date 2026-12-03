package connect

// The zone's edge role on the lb_alt front's public sockets (front_dns.go;
// sidecar DESIGN §19.5's W9, §12.6; owner decisions 808 to 810): a zone query
// on a whodis socket and on a dns socket gets dnsedge's signed answer, a name
// outside the roots REFUSED, WhoDis's own queries still reach WhoDis, a served
// root over or under a whodis tld refuses the front's start, and without
// dnsedge, or without the route table's dns port, the front is as it was.

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/sidecar"
)

// A fake of the zone's edge role that serves nothing: its roots, for the
// front's start check.
type testFrontDnsEdge struct {
	roots []string
}

// The roots it was given.
func (self *testFrontDnsEdge) Roots() []string {
	return self.roots
}

// Drops every query.
func (self *testFrontDnsEdge) DnsOtherHandler(conn net.PacketConn) func(query []byte, addr net.Addr) {
	return func(query []byte, addr net.Addr) {}
}

// Closes each connection at once.
func (self *testFrontDnsEdge) ServeTcp(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		conn.Close()
	}
}

// A front on the synthetic route table with its dns port on, whodis_port's
// number as warpctl renders it, and dnsEdge, nil for none, started. mutate,
// when set, adjusts the fakes and settings before the start.
func newTestFrontDnsEnv(t testing.TB, dnsEdge frontDnsEdge, mutate func(env *testFrontEnv)) *testFrontEnv {
	t.Helper()
	env := newUnstartedTestFrontEnv(t, func(env *testFrontEnv) {
		env.routeTable.Listen.DnsPort = env.routeTable.Listen.WhodisPort
		if mutate != nil {
			mutate(env)
		}
	})
	if dnsEdge != nil {
		env.frontServer.setDnsEdge(dnsEdge)
	}
	if err := env.frontServer.start(env.ctx, env.front, env.connectQuic); err != nil {
		t.Fatal(err)
	}
	return env
}

// A query for name and type, with DNSSEC asked, under id.
func testFrontDnsQuery(t testing.TB, name string, rrType uint16, id uint16) []byte {
	t.Helper()
	query := &dns.Msg{}
	query.SetQuestion(name, rrType)
	query.SetEdns0(dns.DefaultMsgSize, true)
	query.Id = id
	data, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The next DNS message conn reads, and where from.
func testFrontDnsRead(t testing.TB, conn net.PacketConn) (*dns.Msg, net.Addr) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(testFrontProgressTimeout)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, dns.MaxMsgSize)
	count, addr, err := conn.ReadFrom(buffer)
	if err != nil {
		t.Fatal(err)
	}
	reply := &dns.Msg{}
	if err := reply.Unpack(buffer[:count]); err != nil {
		t.Fatal(err)
	}
	return reply, addr
}

// Asks one query over a new TCP connection to address and reads its answer,
// each length-prefixed as RFC 1035 §4.2.2 frames them.
func testFrontDnsAskTcp(t testing.TB, address string, query []byte) *dns.Msg {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, testFrontProgressTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(testFrontProgressTimeout)); err != nil {
		t.Fatal(err)
	}
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(query)))
	if _, err := conn.Write(append(framed, query...)); err != nil {
		t.Fatal(err)
	}
	lengthBytes := make([]byte, 2)
	if _, err := io.ReadFull(conn, lengthBytes); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, binary.BigEndian.Uint16(lengthBytes))
	if _, err := io.ReadFull(conn, data); err != nil {
		t.Fatal(err)
	}
	reply := &dns.Msg{}
	if err := reply.Unpack(data); err != nil {
		t.Fatal(err)
	}
	return reply
}

// With dnsedge, a zone query on a whodis socket gets the role's signed answer
// from that socket's address, uncounted among WhoDis's responses, and a name
// outside the roots REFUSED; the same query over TCP 53 gets the same answer;
// and a WhoDis connection, its TXT questions under the whodis tld, still
// reaches connect's handler on the same socket.
func TestFrontDnsHandsTheZonesQueriesToDnsedge(t *testing.T) {
	keys := newConnectTestDnsKeys(t, time.Now())
	settings := connectTestDnsSettings(t, keys)
	dnsEdge := startConnectTestDnsEdge(t, connectTestDnsEdgeOptions(t, settings, newConnectTestDnsFeed(t, nil, keys), newConnectTestZskLocal(t, keys, settings, sidecar.RealClock{}), nil))
	env := newTestFrontDnsEnv(t, dnsEdge, nil)
	address, ok := env.address(testFrontInterfaceA, frontFamilyIpv4)
	if !ok {
		t.Fatal("the fixture's first interface has no ipv4 address")
	}
	whodisAddress := env.bindAddress(address, frontPortWhodis)
	whodisAddr := net.UDPAddrFromAddrPort(netip.MustParseAddrPort(whodisAddress))
	responses := frontWhodisResponsesCounter.WithLabelValues(testFrontInterfaceA, frontFamilyIpv4)
	responsesBefore := testutil.ToFloat64(responses)

	resolver := env.clientPacketConn(address)
	if _, err := resolver.WriteTo(testFrontDnsQuery(t, connectTestDnsRoot, dns.TypeSOA, 31), whodisAddr); err != nil {
		t.Fatal(err)
	}
	reply, from := testFrontDnsRead(t, resolver)
	if reply.Id != 31 || reply.Rcode != dns.RcodeSuccess || !reply.Authoritative || len(reply.Answer) != 2 {
		t.Fatalf("the zone's SOA on the whodis socket: %v", reply)
	}
	connectTestWantSigned(t, reply, keys.zskRecord)
	if from.String() != whodisAddress {
		t.Errorf("the answer came from %s, not the whodis socket %s", from, whodisAddress)
	}

	if _, err := resolver.WriteTo(testFrontDnsQuery(t, "www.other.example.", dns.TypeA, 32), whodisAddr); err != nil {
		t.Fatal(err)
	}
	if reply, _ := testFrontDnsRead(t, resolver); reply.Id != 32 || reply.Rcode != dns.RcodeRefused || len(reply.Answer) != 0 {
		t.Errorf("a name outside the roots: %v", reply)
	}
	if delta := testutil.ToFloat64(responses) - responsesBefore; delta != 0 {
		t.Errorf("dnsedge's answers counted %v times among WhoDis's responses", delta)
	}

	reply = testFrontDnsAskTcp(t, env.bindAddress(address, frontPortDns), testFrontDnsQuery(t, connectTestDnsRoot, dns.TypeSOA, 33))
	if reply.Id != 33 || reply.Rcode != dns.RcodeSuccess || !reply.Authoritative || len(reply.Answer) != 2 {
		t.Fatalf("the zone's SOA over TCP 53: %v", reply)
	}
	connectTestWantSigned(t, reply, keys.zskRecord)

	conn, err := env.dialQuic(address, frontPortWhodis, testFrontConnectName, nil)
	if err != nil {
		t.Fatalf("WhoDis's connection beside dnsedge: %v", err)
	}
	env.nextHandled()
	conn.CloseWithError(0, "")
}

// A served root equal to, under or over one of the route table's whodis tlds
// fails the front's start before any socket binds; one apart from every tld
// starts.
func TestFrontDnsRefusesARootOverOrUnderAWhodisTldAtItsStart(t *testing.T) {
	for _, roots := range [][]string{
		{testFrontWhodisTld},
		{"WHODIS.example."},
		{"zone.whodis.example."},
		{"example."},
		{"zone.example.", "a.whodis.example."},
	} {
		env := newUnstartedTestFrontEnv(t, func(env *testFrontEnv) {
			env.routeTable.Listen.DnsPort = env.routeTable.Listen.WhodisPort
		})
		env.frontServer.setDnsEdge(&testFrontDnsEdge{roots: roots})
		err := env.frontServer.start(env.ctx, env.front, env.connectQuic)
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Errorf("roots %v: %v, want the overlap refused", roots, err)
		}
		if addresses := env.binds.bindAddresses(); len(addresses) != 0 {
			t.Errorf("roots %v: bound %v before refusing", roots, addresses)
		}
		if env.frontServer.isStarted() {
			t.Errorf("roots %v: the front reads as started", roots)
		}
	}
	env := newUnstartedTestFrontEnv(t, nil)
	env.frontServer.setDnsEdge(&testFrontDnsEdge{roots: []string{"zone.example.", "xwhodis.example."}})
	if err := env.frontServer.start(env.ctx, env.front, env.connectQuic); err != nil {
		t.Fatalf("roots apart from every tld: %v", err)
	}
}

// The dns sockets are the route table's to name: without its dns port the
// front expects none, as before W9; with it, SocketsPerPort on every
// interface address, over tcp at that port, which readiness reports and waits
// for like any other group.
func TestFrontDnsSocketsFollowTheRouteTablesDnsPort(t *testing.T) {
	dnsSocketCount := func(env *testFrontEnv) int {
		count := 0
		for _, socket := range env.frontServer.sockets {
			if socket.key.portKind == frontPortDns {
				count += 1
				if socket.key.protocol != frontProtocolTcp || socket.key.port != env.routeTable.Listen.DnsPort {
					t.Fatalf("dns socket %s binds %s", socket.key, socket.key.bindAddress())
				}
			}
		}
		return count
	}

	env := newTestFrontEnv(t, nil)
	if count := dnsSocketCount(env); count != 0 {
		t.Fatalf("%d dns sockets with no dns port", count)
	}
	withoutDnsCount := len(env.frontServer.sockets)

	env = newTestFrontDnsEnv(t, nil, nil)
	addressCount := 0
	for _, routeInterface := range env.routeTable.Interfaces {
		for _, address := range []string{routeInterface.Ipv4, routeInterface.Ipv6} {
			if address != "" {
				addressCount += 1
			}
		}
	}
	wantDnsCount := addressCount * env.settings.SocketsPerPort
	if count := dnsSocketCount(env); count != wantDnsCount || len(env.frontServer.sockets) != withoutDnsCount+wantDnsCount {
		t.Fatalf("%d dns sockets of %d, want %d of %d", count, len(env.frontServer.sockets), wantDnsCount, withoutDnsCount+wantDnsCount)
	}
	env.waitSocketsUp(len(env.frontServer.sockets))
	recorder := httptest.NewRecorder()
	env.frontServer.writeStatusHeaders(recorder.Header(), frontReadyLatchStatus, true)
	address, _ := env.address(testFrontInterfaceA, frontFamilyIpv4)
	group := (frontSocketKey{protocol: frontProtocolTcp, address: address, port: env.routeTable.Listen.DnsPort}).groupName()
	wantEntry := group + "=4/4"
	if sockets := recorder.Header().Get(frontSocketsHeader); !strings.Contains(sockets, wantEntry) {
		t.Errorf("X-UR-Front-Sockets %q has no %q", sockets, wantEntry)
	}
	if ready := recorder.Header().Get(frontReadyHeader); ready != "1" {
		t.Errorf("X-UR-Front-Ready %q with every socket up", ready)
	}
}

// With no dnsedge, sidecar.yml's switch off, a dns socket closes each
// connection at once, unanswered, and counts it.
func TestFrontDnsClosesEachConnectionWithNoDnsedge(t *testing.T) {
	env := newTestFrontDnsEnv(t, nil, nil)
	address, _ := env.address(testFrontInterfaceA, frontFamilyIpv4)
	refused := frontDnsRefusedCounter.WithLabelValues(testFrontInterfaceA, frontFamilyIpv4)
	refusedBefore := testutil.ToFloat64(refused)
	conn, err := net.DialTimeout("tcp", env.bindAddress(address, frontPortDns), testFrontProgressTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(testFrontProgressTimeout)); err != nil {
		t.Fatal(err)
	}
	query := testFrontDnsQuery(t, connectTestDnsRoot, dns.TypeSOA, 41)
	// the write may race the close; the read sees it either way
	conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(query))), query...))
	buffer := make([]byte, 2)
	if count, err := conn.Read(buffer); count != 0 || !(errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)) {
		t.Fatalf("read %d bytes, %v, want the connection closed", count, err)
	}
	if delta := testutil.ToFloat64(refused) - refusedBefore; delta != 1 {
		t.Errorf("counted %v refusals, want 1", delta)
	}
}

// The drain closes the dns listeners, as it closes the http servers', so a new
// connection is refused once they read as down.
func TestFrontDnsClosesItsListenersWhenTheDrainBegins(t *testing.T) {
	env := newTestFrontDnsEnv(t, &testFrontDnsEdge{roots: []string{"zone.example."}}, nil)
	env.waitSocketsUp(len(env.frontServer.sockets))
	udpCount := 0
	for _, socket := range env.frontServer.sockets {
		if socket.key.protocol == frontProtocolUdp {
			udpCount += 1
		}
	}
	env.frontServer.beginDrain()
	// every tcp socket, the dns ones with the http servers', is down
	env.waitSocketsUp(udpCount)
	address, _ := env.address(testFrontInterfaceA, frontFamilyIpv4)
	conn, err := net.DialTimeout("tcp", env.bindAddress(address, frontPortDns), testFrontProgressTimeout)
	if err == nil {
		conn.Close()
		t.Fatal("a dns socket accepted a connection once the drain began")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial: %v, want refused", err)
	}
}

// The front's close ends every dns socket, with or without dnsedge, as the
// http servers' Close ends theirs: with no forced close bound to wait it out,
// every socket's supervisor still returns, so nothing is left accepting.
func TestFrontDnsCloseEndsItsSockets(t *testing.T) {
	for _, dnsEdge := range []frontDnsEdge{nil, &testFrontDnsEdge{roots: []string{"zone.example."}}} {
		env := newTestFrontDnsEnv(t, dnsEdge, func(env *testFrontEnv) {
			// close waits for no step, so only each socket's own end returns
			// its supervisor
			env.settings.Front.Http.ForcedCloseTimeout = 0
		})
		env.waitSocketsUp(len(env.frontServer.sockets))
		env.frontServer.close()
		supervised := make(chan struct{})
		go func() {
			defer close(supervised)
			env.frontServer.supervisors.Wait()
		}()
		testFrontWait(t, supervised, "every socket's supervisor to return after the close")
		address, _ := env.address(testFrontInterfaceA, frontFamilyIpv4)
		conn, err := net.DialTimeout("tcp", env.bindAddress(address, frontPortDns), testFrontProgressTimeout)
		if err == nil {
			conn.Close()
			t.Fatal("a dns socket accepted a connection once the front closed")
		}
	}
}
