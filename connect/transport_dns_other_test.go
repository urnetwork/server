package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A PROXY v2 header for a UDP datagram from source to destination, both IPv4, as the lb's nginx prepends one.
func dnsOtherTestProxyHeader(source netip.AddrPort, destination netip.AddrPort) []byte {
	header := append([]byte{}, V2Identifier...)
	// version 2, PROXY; IPv4 over datagrams; twelve bytes of addresses and ports
	header = append(header, 0x21, 0x12, 0, 12)
	sourceIp := source.Addr().As4()
	destinationIp := destination.Addr().As4()
	header = append(header, sourceIp[:]...)
	header = append(header, destinationIp[:]...)
	header = binary.BigEndian.AppendUint16(header, source.Port())
	header = binary.BigEndian.AppendUint16(header, destination.Port())
	return header
}

// The lb's side of one resolver's session: a socket of its own that sends each datagram behind a PROXY header naming
// the resolver, and reads what connect answers.
type dnsOtherTestLb struct {
	conn   net.PacketConn
	header []byte
	server net.Addr
}

// A session of the lb's to server for the resolver at source, closed when the test ends.
func newDnsOtherTestLb(t testing.TB, server net.Addr, source string) *dnsOtherTestLb {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	header := dnsOtherTestProxyHeader(netip.MustParseAddrPort(source), netip.MustParseAddrPort("198.51.100.53:53"))
	return &dnsOtherTestLb{conn: conn, header: header, server: server}
}

// Sends data as the resolver's.
func (self *dnsOtherTestLb) send(t testing.TB, data []byte) {
	t.Helper()
	if _, err := self.conn.WriteTo(append(append([]byte{}, self.header...), data...), self.server); err != nil {
		t.Fatal(err)
	}
}

// Sends a query for name of rrType, DO set, with id.
func (self *dnsOtherTestLb) ask(t testing.TB, name string, rrType uint16, id uint16) {
	t.Helper()
	query := &dns.Msg{}
	query.SetQuestion(name, rrType)
	query.SetEdns0(dns.DefaultMsgSize, true)
	query.Id = id
	data, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	self.send(t, data)
}

// Whether reply answers a question under WhoDis's tld: WhoDis's own reply, which the zone's tests skip.
func dnsOtherTestWhoDisReply(reply *dns.Msg) bool {
	return len(reply.Question) == 1 && strings.HasSuffix(dns.CanonicalName(reply.Question[0].Name), ".ur.xyz.")
}

// The next answer connect sends back with id, skipping WhoDis's replies and any other datagram.
func (self *dnsOtherTestLb) answer(t testing.TB, id uint16) *dns.Msg {
	t.Helper()
	for {
		reply := connectTestReadDns(t, self.conn)
		if reply.Id == id && !dnsOtherTestWhoDisReply(reply) {
			return reply
		}
	}
}

// Whether connect has sent this session no answer with id that is waiting to be read, at this moment.
func (self *dnsOtherTestLb) unanswered(t testing.TB, id uint16) bool {
	t.Helper()
	buffer := make([]byte, dns.MaxMsgSize)
	for {
		if err := self.conn.SetReadDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		count, _, err := self.conn.ReadFrom(buffer)
		if err != nil {
			return true
		}
		reply := &dns.Msg{}
		if reply.Unpack(buffer[:count]) == nil && reply.Id == id && !dnsOtherTestWhoDisReply(reply) {
			return false
		}
	}
}

// A socket that keeps what is written to it and reads nothing, so a WhoDis client's encoder hands a test its
// datagrams to send as it likes.
type dnsOtherTestCaptureConn struct {
	written   chan []byte
	closed    chan struct{}
	closeOnce sync.Once
}

// Reads nothing, until the socket closes.
func (self *dnsOtherTestCaptureConn) ReadFrom(buffer []byte) (int, net.Addr, error) {
	<-self.closed
	return 0, nil, net.ErrClosed
}

// Keeps a copy of buffer for the test.
func (self *dnsOtherTestCaptureConn) WriteTo(buffer []byte, addr net.Addr) (int, error) {
	select {
	case self.written <- append([]byte{}, buffer...):
	case <-self.closed:
		return 0, net.ErrClosed
	}
	return len(buffer), nil
}

// Ends the reads. Safe more than once.
func (self *dnsOtherTestCaptureConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}

// A loopback address, as a client socket's.
func (self *dnsOtherTestCaptureConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353}
}

// The socket keeps no deadline.
func (self *dnsOtherTestCaptureConn) SetDeadline(deadline time.Time) error { return nil }

// The socket keeps no deadline.
func (self *dnsOtherTestCaptureConn) SetReadDeadline(deadline time.Time) error { return nil }

// The socket keeps no deadline.
func (self *dnsOtherTestCaptureConn) SetWriteDeadline(deadline time.Time) error { return nil }

// The datagram a WhoDis client sends for payload: a TXT question under WhoDis's tld, as connect's own client
// encodes it.
func dnsOtherTestWhoDisDatagram(t testing.TB, payload []byte) []byte {
	t.Helper()
	capture := &dnsOtherTestCaptureConn{written: make(chan []byte, 16), closed: make(chan struct{})}
	settings := connect.DefaultPacketTranslationSettings()
	settings.DnsTlds = [][]byte{[]byte("ur.xyz.")}
	client, err := connect.NewPacketTranslation(t.Context(), connect.PacketTranslationModeDns, capture, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	defer capture.Close()
	if _, err := client.WriteTo(payload, &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}); err != nil {
		t.Fatal(err)
	}
	select {
	case datagram := <-capture.written:
		return datagram
	case <-t.Context().Done():
		t.Fatal("the WhoDis client wrote nothing")
	}
	return nil
}

// A dns listener's translation as listenH3Dns makes it, PROXY-unwrapped, over a socket of its own, on handlerSettings,
// closed when the test ends. Returns the socket's address and what QUIC would read.
func newDnsOtherTestListener(t testing.TB, handlerSettings *ConnectHandlerSettings) (net.Addr, net.PacketConn) {
	t.Helper()
	serverConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	handler := &ConnectHandler{ctx: ctx, settings: handlerSettings}
	translation, err := handler.newDnsPacketTranslation(serverConn)
	if err != nil {
		cancel()
		serverConn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		translation.Close()
		serverConn.Close()
	})
	return serverConn.LocalAddr(), translation
}

// What QUIC reads next from the translation, and from where, within a bound past any test's load.
func dnsOtherTestWhoDisRead(t testing.TB, translation net.PacketConn) ([]byte, net.Addr) {
	t.Helper()
	if err := translation.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 64*1024)
	count, addr, err := translation.ReadFrom(buffer)
	if err != nil {
		t.Fatalf("WhoDis read nothing: %v", err)
	}
	return buffer[:count], addr
}

// With no dnsedge, the switch off, the decoder's handler is nil, as before owner decision 808: a zone query through
// the PROXY socket gets no answer at all, and WhoDis's datagram still reaches its translation.
func TestDnsOtherQueriesGoUnansweredWithTheSwitchOff(t *testing.T) {
	handlerSettings := DefaultConnectHandlerSettings()
	if handlerSettings.DnsOtherHandler != nil || !handlerSettings.EnableProxyProtocol {
		t.Fatal("the default settings carry a dns handler or no PROXY")
	}
	serverAddr, translation := newDnsOtherTestListener(t, handlerSettings)
	lb := newDnsOtherTestLb(t, serverAddr, "192.0.2.1:5353")
	lb.ask(t, connectTestDnsRoot, dns.TypeSOA, 11)
	payload := bytes.Repeat([]byte{0x5a}, 24)
	lb.send(t, dnsOtherTestWhoDisDatagram(t, payload))
	data, addr := dnsOtherTestWhoDisRead(t, translation)
	if !bytes.Equal(data, payload) || addr.String() != "192.0.2.1:5353" {
		t.Fatalf("WhoDis read %x from %v", data, addr)
	}
	// the zone query came first on the one session, so it was dropped before WhoDis's was read
	if !lb.unanswered(t, 11) {
		t.Error("a zone query was answered with no dnsedge")
	}
}

// Through the PROXY socket, with dnsedge's handler on the listener: a zone query gets the edge's signed answer,
// to the resolver the header names; a TXT under WhoDis's tld still reaches WhoDis, from the same resolver; and a
// name outside the roots gets REFUSED.
func TestDnsOtherQueriesReachDnsedgeThroughAProxySocket(t *testing.T) {
	keys := newConnectTestDnsKeys(t, time.Now())
	settings := connectTestDnsSettings(t, keys)
	dnsEdge := startConnectTestDnsEdge(t, connectTestDnsEdgeOptions(t, settings, newConnectTestDnsFeed(t, nil, keys), newConnectTestZskLocal(t, keys, settings, sidecar.RealClock{}), nil))
	handlerSettings := DefaultConnectHandlerSettings()
	handlerSettings.DnsOtherHandler = dnsEdge.DnsOtherHandler
	serverAddr, translation := newDnsOtherTestListener(t, handlerSettings)
	lb := newDnsOtherTestLb(t, serverAddr, "192.0.2.2:5353")

	lb.ask(t, connectTestDnsRoot, dns.TypeSOA, 21)
	reply := lb.answer(t, 21)
	if reply.Rcode != dns.RcodeSuccess || !reply.Authoritative || len(reply.Answer) != 2 {
		t.Fatalf("the zone's SOA %v", reply)
	}
	connectTestWantSigned(t, reply, keys.zskRecord)

	payload := bytes.Repeat([]byte{0x3c}, 24)
	lb.send(t, dnsOtherTestWhoDisDatagram(t, payload))
	data, addr := dnsOtherTestWhoDisRead(t, translation)
	if !bytes.Equal(data, payload) || addr.String() != "192.0.2.2:5353" {
		t.Fatalf("WhoDis read %x from %v", data, addr)
	}

	lb.ask(t, "www.other.example.", dns.TypeA, 22)
	if reply := lb.answer(t, 22); reply.Rcode != dns.RcodeRefused || len(reply.Answer) != 0 {
		t.Errorf("a name outside the roots %v", reply)
	}
}

// Every RRSIG in reply verifies under zsk, and there is at least one.
func connectTestWantSigned(t testing.TB, reply *dns.Msg, zsk *dns.DNSKEY) {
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

// The host's signer as a test holds it: each answer's signing waits until the test lets it go, announced as it
// begins; self-checks sign at once.
type dnsOtherTestHeldSigner struct {
	*dnsservice.DnsZskLocal
	entered chan struct{}
	release chan struct{}
}

// Holds an answer's signing until the test lets it go, then signs in this process.
func (self *dnsOtherTestHeldSigner) SignRrsets(ctx context.Context, purpose dnsservice.DnsSignPurpose, root string, zsk *dns.DNSKEY, notAfter time.Time, rrsets [][]dns.RR) ([]*dns.RRSIG, error) {
	if purpose == dnsservice.DnsSignPurposeAnswer {
		select {
		case self.entered <- struct{}{}:
		default:
		}
		select {
		case <-self.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return self.DnsZskLocal.SignRrsets(ctx, purpose, root, zsk, notAfter, rrsets)
}

var _ dnsservice.DnsZskSigner = (*dnsOtherTestHeldSigner)(nil)

// A flood of zone queries never stalls WhoDis's pump: with dnsedge's one worker held in a signature and its one
// queue place taken, the rest of the flood is dropped and counted at once, and WhoDis's datagram after it on the
// same session is read; once the signer goes on, what was admitted is answered.
func TestDnsOtherFloodKeepsTheWhoDisPumpFlowing(t *testing.T) {
	clock := sidecartest.NewFakeClock(time.Now())
	keys := newConnectTestDnsKeys(t, clock.Now())
	settings := connectTestDnsSettings(t, keys)
	settings.Edge.WorkerCount = 1
	settings.Edge.QueueCount = 1
	fakeHost := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
	serviceHost := fakeHost.ServiceHost()
	serviceHost.Redis = nil
	signer := &dnsOtherTestHeldSigner{
		DnsZskLocal: newConnectTestZskLocal(t, keys, settings, clock),
		entered:     make(chan struct{}, 16),
		release:     make(chan struct{}),
	}
	dnsEdge := startConnectTestDnsEdge(t, connectTestDnsEdgeOptions(t, settings, newConnectTestDnsFeed(t, clock, keys), signer, serviceHost))
	// cleanups run last first: the held signature goes on before dnsedge's Close waits for its worker
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(signer.release) }) }
	t.Cleanup(release)
	handlerSettings := DefaultConnectHandlerSettings()
	handlerSettings.DnsOtherHandler = dnsEdge.DnsOtherHandler
	serverAddr, translation := newDnsOtherTestListener(t, handlerSettings)
	lb := newDnsOtherTestLb(t, serverAddr, "192.0.2.3:5353")

	// each a name that does not exist, whose signed denial no cache holds
	ask := func(index int) {
		lb.ask(t, "flood-"+strconv.Itoa(index)+"."+connectTestDnsRoot, dns.TypeA, uint16(100+index))
	}
	ask(0)
	select {
	case <-signer.entered:
	case <-t.Context().Done():
		t.Fatal("the worker never signed the first answer")
	}
	for index := 1; index <= 4; index++ {
		ask(index)
	}
	payload := bytes.Repeat([]byte{0x71}, 24)
	lb.send(t, dnsOtherTestWhoDisDatagram(t, payload))
	data, _ := dnsOtherTestWhoDisRead(t, translation)
	if !bytes.Equal(data, payload) {
		t.Fatalf("WhoDis read %x", data)
	}
	// the flood came before WhoDis's datagram on the one session, so each was handed over before it was read
	if dropped := fakeHost.Metrics.Value("urnetwork_dnsedge_dropped_total", "queue_full"); dropped != 3 {
		t.Errorf("dropped %v past the queue, want 3", dropped)
	}
	release()
	for _, id := range []uint16{100, 101} {
		if reply := lb.answer(t, id); reply.Rcode != dns.RcodeNameError && reply.Rcode != dns.RcodeSuccess {
			t.Errorf("the admitted query %d got %v", id, reply)
		}
	}
}
