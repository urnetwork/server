package dnswatch

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// What the test server answers one question with.
type testReply struct {
	rcode         dnsmessage.RCode
	authoritative bool
	// set the TC bit on the UDP reply, with no records; TCP answers in full
	truncateUdp bool
	// answer nothing at all
	silent bool
	// answer with another id
	wrongId bool
	answers []dnsmessage.Resource
}

// A DNS server on 127.0.0.1 that answers UDP and TCP questions from a
// function of the question. It counts the questions each transport got.
type testDnsServer struct {
	address    string
	reply      func(question dnsmessage.Question) testReply
	udpCount   atomic.Int64
	tcpCount   atomic.Int64
	udpConn    net.PacketConn
	tcpListen  net.Listener
	closeWait  sync.WaitGroup
	closeOnce  sync.Once
	recursions atomic.Int64
}

// Starts a server on one free port, UDP and TCP, closed at the test's end.
func startTestDnsServer(t *testing.T, reply func(question dnsmessage.Question) testReply) *testDnsServer {
	t.Helper()
	var udpConn net.PacketConn
	var tcpListen net.Listener
	for range 20 {
		var err error
		udpConn, err = net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tcpListen, err = net.Listen("tcp", udpConn.LocalAddr().String())
		if err == nil {
			break
		}
		udpConn.Close()
		udpConn = nil
	}
	if udpConn == nil {
		t.Fatal("no port free for both udp and tcp")
	}
	server := &testDnsServer{
		address:   udpConn.LocalAddr().String(),
		reply:     reply,
		udpConn:   udpConn,
		tcpListen: tcpListen,
	}
	server.closeWait.Add(2)
	go server.serveUdp()
	go server.serveTcp()
	t.Cleanup(server.close)
	return server
}

func (self *testDnsServer) close() {
	self.closeOnce.Do(func() {
		self.udpConn.Close()
		self.tcpListen.Close()
		self.closeWait.Wait()
	})
}

func (self *testDnsServer) serveUdp() {
	defer self.closeWait.Done()
	buffer := make([]byte, 65535)
	for {
		n, source, err := self.udpConn.ReadFrom(buffer)
		if err != nil {
			return
		}
		self.udpCount.Add(1)
		reply, ok := self.answer(buffer[:n], true)
		if ok {
			self.udpConn.WriteTo(reply, source)
		}
	}
}

func (self *testDnsServer) serveTcp() {
	defer self.closeWait.Done()
	for {
		conn, err := self.tcpListen.Accept()
		if err != nil {
			return
		}
		self.tcpCount.Add(1)
		func() {
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			var lengthBytes [2]byte
			if _, err := io.ReadFull(conn, lengthBytes[:]); err != nil {
				return
			}
			query := make([]byte, binary.BigEndian.Uint16(lengthBytes[:]))
			if _, err := io.ReadFull(conn, query); err != nil {
				return
			}
			reply, ok := self.answer(query, false)
			if !ok {
				return
			}
			framed := make([]byte, 2+len(reply))
			binary.BigEndian.PutUint16(framed[:2], uint16(len(reply)))
			copy(framed[2:], reply)
			conn.Write(framed)
		}()
	}
}

// The reply message to one query, false to send nothing.
func (self *testDnsServer) answer(query []byte, udp bool) ([]byte, bool) {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil {
		return nil, false
	}
	if header.RecursionDesired {
		self.recursions.Add(1)
	}
	question, err := parser.Question()
	if err != nil {
		return nil, false
	}
	reply := self.reply(question)
	if reply.silent {
		return nil, false
	}
	replyId := header.ID
	if reply.wrongId {
		replyId += 1
	}
	truncated := udp && reply.truncateUdp
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 replyId,
		Response:           true,
		Authoritative:      reply.authoritative,
		RecursionDesired:   header.RecursionDesired,
		RecursionAvailable: true,
		Truncated:          truncated,
		RCode:              reply.rcode,
	})
	builder.EnableCompression()
	builder.StartQuestions()
	builder.Question(question)
	builder.StartAnswers()
	if !truncated {
		for _, resource := range reply.answers {
			var err error
			switch body := resource.Body.(type) {
			case *dnsmessage.AResource:
				err = builder.AResource(resource.Header, *body)
			case *dnsmessage.AAAAResource:
				err = builder.AAAAResource(resource.Header, *body)
			case *dnsmessage.CNAMEResource:
				err = builder.CNAMEResource(resource.Header, *body)
			case *dnsmessage.NSResource:
				err = builder.NSResource(resource.Header, *body)
			case *dnsmessage.MXResource:
				err = builder.MXResource(resource.Header, *body)
			case *dnsmessage.HTTPSResource:
				err = builder.HTTPSResource(resource.Header, *body)
			case *dnsmessage.UnknownResource:
				err = builder.UnknownResource(resource.Header, *body)
			}
			if err != nil {
				panic(err)
			}
		}
	}
	message, err := builder.Finish()
	if err != nil {
		panic(err)
	}
	return message, true
}

// The header of an answer resource of name and type.
func testHeader(name string, dnsType dnsmessage.Type) dnsmessage.ResourceHeader {
	return dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(absoluteName(name)), Type: dnsType, Class: dnsmessage.ClassINET, TTL: 300}
}

func testA(name string, address string) dnsmessage.Resource {
	return dnsmessage.Resource{Header: testHeader(name, dnsmessage.TypeA), Body: &dnsmessage.AResource{A: netip.MustParseAddr(address).As4()}}
}

func testAaaa(name string, address string) dnsmessage.Resource {
	return dnsmessage.Resource{Header: testHeader(name, dnsmessage.TypeAAAA), Body: &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr(address).As16()}}
}

func testCname(name string, target string) dnsmessage.Resource {
	return dnsmessage.Resource{Header: testHeader(name, dnsmessage.TypeCNAME), Body: &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(absoluteName(target))}}
}

// Every record type parses into its normalized form, from a server asked as
// an authority, and a question's other types and CNAMEs pass while unrelated
// types are left out.
func TestServerResolverParsesEveryRecordType(t *testing.T) {
	caaRdata := append([]byte{0, 5}, []byte("issueletsencrypt.org")...)
	dsRdata := append([]byte{0x09, 0x43, 13, 2}, 0x92, 0x4b, 0xd4, 0x55)
	server := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
		name := normalizeName(question.Name.String())
		reply := testReply{rcode: dnsmessage.RCodeSuccess, authoritative: true}
		switch question.Type {
		case dnsmessage.TypeNS:
			reply.answers = []dnsmessage.Resource{
				{Header: testHeader(name, dnsmessage.TypeNS), Body: &dnsmessage.NSResource{NS: dnsmessage.MustNewName("Mario.NS.Cloudflare.com.")}},
			}
		case dnsmessage.TypeMX:
			reply.answers = []dnsmessage.Resource{
				{Header: testHeader(name, dnsmessage.TypeMX), Body: &dnsmessage.MXResource{Pref: 5, MX: dnsmessage.MustNewName("alt1.aspmx.l.google.com.")}},
			}
		case dnsTypeCaa:
			reply.answers = []dnsmessage.Resource{
				{Header: testHeader(name, dnsTypeCaa), Body: &dnsmessage.UnknownResource{Type: dnsTypeCaa, Data: caaRdata}},
			}
		case dnsTypeDs:
			reply.answers = []dnsmessage.Resource{
				{Header: testHeader(name, dnsTypeDs), Body: &dnsmessage.UnknownResource{Type: dnsTypeDs, Data: dsRdata}},
			}
		case dnsmessage.TypeA:
			reply.answers = []dnsmessage.Resource{
				testCname(name, "target.example.net"),
				testA("target.example.net", "192.0.2.10"),
				// another type in the answer section is left out
				testAaaa("target.example.net", "2001:db8::10"),
			}
		case dnsmessage.TypeAAAA:
			reply.answers = []dnsmessage.Resource{testAaaa(name, "2001:DB8::1")}
		case dnsmessage.TypeCNAME:
			reply.answers = []dnsmessage.Resource{testCname(name, "Hosted-Checkout.StripeCDN.com")}
		case dnsmessage.TypeHTTPS:
			reply.answers = []dnsmessage.Resource{
				{Header: testHeader(name, dnsmessage.TypeHTTPS), Body: &dnsmessage.HTTPSResource{SVCBResource: dnsmessage.SVCBResource{
					Priority: 1,
					Target:   dnsmessage.MustNewName("."),
					Params:   []dnsmessage.SVCParam{{Key: dnsmessage.SVCParamALPN, Value: []byte{2, 'h', '2'}}},
				}}},
			}
		}
		return reply
	})
	resolver := NewAuthoritativeResolver(server.address, DefaultResolverSettings())
	ctx := context.Background()
	for _, c := range []struct {
		recordType RecordType
		want       []Record
	}{
		{recordType: TypeNs, want: []Record{{Name: "example.com", Type: TypeNs, Data: "mario.ns.cloudflare.com"}}},
		{recordType: TypeMx, want: []Record{{Name: "example.com", Type: TypeMx, Data: "5 alt1.aspmx.l.google.com"}}},
		{recordType: TypeCaa, want: []Record{{Name: "example.com", Type: TypeCaa, Data: "0 issue letsencrypt.org"}}},
		{recordType: TypeDs, want: []Record{{Name: "example.com", Type: TypeDs, Data: "2371 13 2 924BD455"}}},
		{recordType: TypeA, want: []Record{
			{Name: "example.com", Type: TypeCname, Data: "target.example.net"},
			{Name: "target.example.net", Type: TypeA, Data: "192.0.2.10"},
		}},
		{recordType: TypeAaaa, want: []Record{{Name: "example.com", Type: TypeAaaa, Data: "2001:db8::1"}}},
		{recordType: TypeCname, want: []Record{{Name: "example.com", Type: TypeCname, Data: "hosted-checkout.stripecdn.com"}}},
		{recordType: TypeHttps, want: []Record{{Name: "example.com", Type: TypeHttps, Data: "1 ."}}},
	} {
		records, err := resolver.Lookup(ctx, "Example.COM.", c.recordType)
		if err != nil {
			t.Fatalf("%s: %v", c.recordType, err)
		}
		if !slices.Equal(records, c.want) {
			t.Errorf("%s = %+v, want %+v", c.recordType, records, c.want)
		}
	}
	if recursions := server.recursions.Load(); recursions != 0 {
		t.Errorf("an authority was asked for recursion %d times", recursions)
	}
}

// A name that does not exist answers no records and no error; a server
// failure or refusal is an error the resolver does not ask again, as is a
// reply an authority does not give as authoritative.
func TestServerResolverRcodesAndAuthority(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		reply     testReply
		recursive bool
		wantClass string
	}{
		{name: "nxdomain", reply: testReply{rcode: dnsmessage.RCodeNameError, authoritative: true}, wantClass: ""},
		{name: "servfail", reply: testReply{rcode: dnsmessage.RCodeServerFailure}, recursive: true, wantClass: "serverfailure"},
		{name: "refused", reply: testReply{rcode: dnsmessage.RCodeRefused}, wantClass: "refused"},
		{name: "referral", reply: testReply{rcode: dnsmessage.RCodeSuccess, authoritative: false}, wantClass: "not_authoritative"},
		{name: "recursive answer", reply: testReply{rcode: dnsmessage.RCodeSuccess, answers: []dnsmessage.Resource{testA("x.example.com", "192.0.2.1")}}, recursive: true, wantClass: ""},
		{name: "another id", reply: testReply{rcode: dnsmessage.RCodeSuccess, authoritative: true, wrongId: true}, wantClass: "malformed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			server := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
				return c.reply
			})
			var resolver Resolver
			if c.recursive {
				resolver = NewRecursiveResolver(server.address, DefaultResolverSettings())
			} else {
				resolver = NewAuthoritativeResolver(server.address, DefaultResolverSettings())
			}
			records, err := resolver.Lookup(ctx, "x.example.com", TypeA)
			if class := ErrorClass(err); class != c.wantClass {
				t.Fatalf("error class = %q (%v), want %q", class, err, c.wantClass)
			}
			if err == nil && len(records) != len(c.reply.answers) {
				t.Fatalf("records = %+v", records)
			}
			if err != nil && server.udpCount.Load() != 1 {
				t.Fatalf("a server that answered was asked %d times", server.udpCount.Load())
			}
		})
	}
}

// A truncated UDP reply is asked again over TCP, which answers in full.
func TestServerResolverRetriesTruncatedOverTcp(t *testing.T) {
	server := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
		return testReply{
			rcode:       dnsmessage.RCodeSuccess,
			truncateUdp: true,
			answers:     []dnsmessage.Resource{testA("big.example.com", "192.0.2.1"), testA("big.example.com", "192.0.2.2")},
		}
	})
	records, err := NewRecursiveResolver(server.address, DefaultResolverSettings()).Lookup(context.Background(), "big.example.com", TypeA)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || server.udpCount.Load() != 1 || server.tcpCount.Load() != 1 {
		t.Fatalf("records %+v after %d udp and %d tcp questions", records, server.udpCount.Load(), server.tcpCount.Load())
	}
}

// A server that never answers times out each attempt, and every attempt is
// made.
func TestServerResolverTimesOutEachAttempt(t *testing.T) {
	server := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
		return testReply{silent: true}
	})
	settings := &ResolverSettings{Timeout: 200 * time.Millisecond, Attempts: 3}
	start := time.Now()
	_, err := NewRecursiveResolver(server.address, settings).Lookup(context.Background(), "x.example.com", TypeA)
	if ErrorClass(err) != "timeout" {
		t.Fatalf("error = %v (%s), want a timeout", err, ErrorClass(err))
	}
	if asked := server.udpCount.Load(); asked != 3 {
		t.Fatalf("asked %d times, want 3", asked)
	}
	if elapsed := time.Since(start); elapsed < 600*time.Millisecond || 5*time.Second < elapsed {
		t.Fatalf("three attempts took %s", elapsed)
	}
}

// A canceled lookup stops at once with the context's error.
func TestServerResolverHonorsCancellation(t *testing.T) {
	server := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
		return testReply{silent: true}
	})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := NewRecursiveResolver(server.address, &ResolverSettings{Timeout: 10 * time.Second, Attempts: 3}).Lookup(ctx, "x.example.com", TypeA)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want canceled", err)
	}
	if 3*time.Second < time.Since(start) {
		t.Fatalf("cancellation took %s", time.Since(start))
	}
}

// The authority of a domain is each nameserver's addresses as the recursive
// resolver answers them, asked in order: one that fails passes the question to
// the next.
func TestAuthorityResolverFailsOverInNameserverOrder(t *testing.T) {
	answering := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
		return testReply{rcode: dnsmessage.RCodeSuccess, authoritative: true, answers: []dnsmessage.Resource{testA("example.com", "192.0.2.80")}}
	})
	refusing := startTestDnsServer(t, func(question dnsmessage.Question) testReply {
		return testReply{rcode: dnsmessage.RCodeRefused}
	})
	// the nameservers' addresses are on loopback with the servers' ports; the
	// failover tries them in order
	resolver := NewFailoverResolver(
		NewAuthoritativeResolver(refusing.address, DefaultResolverSettings()),
		NewAuthoritativeResolver(answering.address, DefaultResolverSettings()),
	)
	records, err := resolver.Lookup(context.Background(), "example.com", TypeA)
	if err != nil || len(records) != 1 || records[0].Data != "192.0.2.80" {
		t.Fatalf("records %+v err %v", records, err)
	}
	if refusing.udpCount.Load() != 1 || answering.udpCount.Load() != 1 {
		t.Fatalf("asked the refusing server %d and the answering %d times", refusing.udpCount.Load(), answering.udpCount.Load())
	}

	recursive := &tableResolver{answers: map[question][]Record{
		{name: "ns1.example.net", recordType: TypeA}: {{Name: "ns1.example.net", Type: TypeA, Data: "192.0.2.53"}},
	}, failed: map[question]bool{{name: "ns0.example.net", recordType: TypeA}: true}}
	authority, err := AuthorityResolver(context.Background(), recursive, &Domain{Name: "example.com", Ns: []string{"ns0.example.net", "ns1.example.net"}}, DefaultResolverSettings())
	if err != nil {
		t.Fatal(err)
	}
	failover := authority.(*failoverResolver)
	if len(failover.resolvers) != 1 || failover.resolvers[0].(*serverResolver).address != "192.0.2.53:53" || failover.resolvers[0].(*serverResolver).recursive {
		t.Fatalf("authority = %+v", failover.resolvers)
	}
	if _, err := AuthorityResolver(context.Background(), recursive, &Domain{Name: "example.com", Ns: []string{"ns0.example.net"}}, DefaultResolverSettings()); err == nil {
		t.Fatal("a domain with no resolvable nameserver has an authority")
	}
}
