// What the device's checks of its exits ask for, served on the loopback.
//
// The device checks an exit (connect ip_remote_multi_client_prober.go) by asking
// a public DNS server on UDP 53 for the names of a list, then connecting on TCP
// 443 to their addresses and to three fixed ones. An exit that reaches none of
// them fails every check. After its first seconds it then ranks below the exits
// that have traffic of their own, which no phone's exit does for that reason.
//
// The DNS server answers only the names of that list, so a page's lookup that
// takes this way is seen and not served. Whatever else is asked is counted, and
// is in the line a run ends with. An address that nothing here serves has no
// route, as before.
//
// Each exit has a DNS server of its own. All exits are checked at once, a check
// asks for all names of the list at once, and it waits up to four seconds for
// the last answer. The socket of one server for all exits overflowed, and the
// checks that lost a question there ended four seconds later.
package perfvar

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	_ "unsafe"

	_ "github.com/urnetwork/connect/v2026"
	"golang.org/x/net/dns/dnsmessage"
)

// The checks' own tables, which connect does not export. Read by name, so that
// the fixture follows them as they change; one that is renamed fails the build,
// or is empty here, which newSyntheticFastExitChecks refuses.
//
//go:linkname connectProbeHostNames github.com/urnetwork/connect.probeHostNames
var connectProbeHostNames []string

//go:linkname connectProbeResolverIps github.com/urnetwork/connect.probeResolverIps
var connectProbeResolverIps []string

//go:linkname connectProbeResolverIpv6s github.com/urnetwork/connect.probeResolverIpv6s
var connectProbeResolverIpv6s []string

// A fixed address of the list, in the wanted ip version.
//
//go:linkname connectProbeLiteralHostIp github.com/urnetwork/connect.probeLiteralHostIp
func connectProbeLiteralHostIp(host string, ipVersion int) (net.IP, bool)

const (
	syntheticFastExitChecksTtl = 300
	// how long a server waits for a request on a new connection
	syntheticFastExitChecksRequestTimeout = 10 * time.Second
	// how many different questions or addresses a run's line names
	syntheticFastExitChecksNamedCount = 8
)

// The nth name of the list has the address 198.51.100.n. Addresses for
// documentation in IPv6 are not public to an exit's own policy, so an AAAA
// question is answered with a fixed address of the list.
func syntheticFastExitChecksAddress(index int) netip.Addr {
	return netip.AddrFrom4([4]byte{198, 51, 100, byte(1 + index)})
}

type syntheticFastExitChecks struct {
	// by name, "www.example.", its place in the list
	names map[string]int
	// the DNS servers, asked on UDP 53, and the addresses connected to on TCP 443
	resolvers map[netip.Addr]bool
	addresses map[netip.Addr]bool
	// the answer to an AAAA question
	address6 netip.Addr

	listener net.Listener
	workers  sync.WaitGroup

	stateLock sync.Mutex
	closed    bool
	// the DNS servers' sockets by exit, each opened by the exit's first question
	dnsSockets  map[int]*net.UDPConn
	connections map[net.Conn]bool
	// answered questions, and connections by exit
	answerCount      int
	connectionCounts map[int]int
	// what else was asked, and dials to an address without a route
	others   syntheticFastExitChecksNotes
	unrouted syntheticFastExitChecksNotes
}

// A count, and the first few different things counted.
type syntheticFastExitChecksNotes struct {
	count int
	named []string
}

func (self *syntheticFastExitChecksNotes) add(name string) {
	self.count += 1
	if len(self.named) < syntheticFastExitChecksNamedCount && !slices.Contains(self.named, name) {
		self.named = append(self.named, name)
	}
}

func (self *syntheticFastExitChecksNotes) String() string {
	if self.count == 0 {
		return "none"
	}
	return fmt.Sprintf("%d %q", self.count, self.named)
}

func newSyntheticFastExitChecks() (*syntheticFastExitChecks, error) {
	checks := &syntheticFastExitChecks{
		names:            map[string]int{},
		resolvers:        map[netip.Addr]bool{},
		addresses:        map[netip.Addr]bool{},
		dnsSockets:       map[int]*net.UDPConn{},
		connections:      map[net.Conn]bool{},
		connectionCounts: map[int]int{},
	}
	for _, name := range connectProbeHostNames {
		if net.ParseIP(name) == nil {
			index := len(checks.names)
			checks.names[strings.ToLower(name)+"."] = index
			checks.addresses[syntheticFastExitChecksAddress(index)] = true
			continue
		}
		for _, ipVersion := range []int{4, 6} {
			if ip, ok := connectProbeLiteralHostIp(name, ipVersion); ok {
				address, _ := netip.AddrFromSlice(ip)
				checks.addresses[address.Unmap()] = true
				if ipVersion == 6 {
					checks.address6 = address
				}
			}
		}
	}
	for _, resolver := range slices.Concat(connectProbeResolverIps, connectProbeResolverIpv6s) {
		address, err := netip.ParseAddr(resolver)
		if err != nil {
			return nil, fmt.Errorf("a DNS server of the exits' checks: %w", err)
		}
		checks.resolvers[address] = true
	}
	if len(checks.names) == 0 || 254 < len(checks.names) || len(checks.resolvers) == 0 || !checks.address6.IsValid() {
		return nil, fmt.Errorf("the exits' checks have changed: %d names, %d DNS servers", len(checks.names), len(checks.resolvers))
	}
	var err error
	if checks.listener, err = net.Listen("tcp4", "127.0.0.1:0"); err != nil {
		return nil, err
	}
	checks.workers.Add(1)
	go checks.serveConnections()
	return checks, nil
}

// Whether an exit's dial, "ip:port" as its NAT passes it, is served here.
func (self *syntheticFastExitChecks) serves(network, address string) bool {
	addrPort, err := netip.ParseAddrPort(address)
	if self == nil || err != nil {
		return false
	}
	switch network {
	case "udp", "udp4", "udp6":
		return addrPort.Port() == 53 && self.resolvers[addrPort.Addr().Unmap()]
	case "tcp", "tcp4", "tcp6":
		return addrPort.Port() == 443 && self.addresses[addrPort.Addr().Unmap()]
	default:
		return false
	}
}

func (self *syntheticFastExitChecks) dial(ctx context.Context, exit int, network, address string) (net.Conn, error) {
	if !self.serves(network, address) {
		return nil, fmt.Errorf("the exits' checks do not ask %s %s", network, address)
	}
	if strings.HasPrefix(network, "udp") {
		dnsSocket, err := self.dnsSocket(exit)
		if err != nil {
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, "udp4", dnsSocket.LocalAddr().String())
	}
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp4", self.listener.Addr().String())
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectionCounts[exit] += 1
	return connection, nil
}

func (self *syntheticFastExitChecks) noteOther(name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.others.add(name)
}

// An exit's dial that nothing of the fixture serves.
func (self *syntheticFastExitChecks) noteUnrouted(network, address string) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.unrouted.add(network + " " + address)
}

// The socket of an exit's DNS server.
func (self *syntheticFastExitChecks) dnsSocket(exit int) (*net.UDPConn, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return nil, net.ErrClosed
	}
	if dnsSocket, ok := self.dnsSockets[exit]; ok {
		return dnsSocket, nil
	}
	dnsSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	self.dnsSockets[exit] = dnsSocket
	self.workers.Add(1)
	go self.serveQuestions(dnsSocket)
	return dnsSocket, nil
}

func (self *syntheticFastExitChecks) serveQuestions(dnsSocket *net.UDPConn) {
	defer self.workers.Done()
	packet := make([]byte, 2048)
	for {
		n, source, err := dnsSocket.ReadFromUDPAddrPort(packet)
		if err != nil {
			return
		}
		if response := self.answer(packet[:n]); response != nil {
			_, _ = dnsSocket.WriteToUDPAddrPort(response, source)
		}
	}
}

// The answer to a question of the checks, nil for any other, which is noted.
func (self *syntheticFastExitChecks) answer(query []byte) []byte {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil {
		self.noteOther("a DNS packet that is no question")
		return nil
	}
	question, err := parser.Question()
	if err != nil {
		self.noteOther("a DNS packet without a question")
		return nil
	}
	index, ok := self.names[strings.ToLower(question.Name.String())]
	if !ok || question.Type != dnsmessage.TypeA && question.Type != dnsmessage.TypeAAAA {
		self.noteOther(fmt.Sprintf("DNS %s %s", question.Name, question.Type))
		return nil
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: header.ID, Response: true, RecursionDesired: header.RecursionDesired, RecursionAvailable: true})
	builder.EnableCompression()
	resource := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: syntheticFastExitChecksTtl}
	err = errors.Join(builder.StartQuestions(), builder.Question(question), builder.StartAnswers())
	if question.Type == dnsmessage.TypeA {
		err = errors.Join(err, builder.AResource(resource, dnsmessage.AResource{A: syntheticFastExitChecksAddress(index).As4()}))
	} else {
		err = errors.Join(err, builder.AAAAResource(resource, dnsmessage.AAAAResource{AAAA: self.address6.As16()}))
	}
	response, finishErr := builder.Finish()
	if err = errors.Join(err, finishErr); err != nil {
		self.noteOther("a DNS answer that failed: " + err.Error())
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answerCount += 1
	return response
}

// Accepts as a web server does, and waits for a request. A check sends none: it
// resets the connection once it is accepted.
func (self *syntheticFastExitChecks) serveConnections() {
	defer self.workers.Done()
	for {
		connection, err := self.listener.Accept()
		if err != nil {
			return
		}
		if !self.own(connection) {
			return
		}
		go func() {
			defer self.workers.Done()
			defer self.disown(connection)
			_ = connection.SetReadDeadline(time.Now().Add(syntheticFastExitChecksRequestTimeout))
			if n, _ := connection.Read(make([]byte, 1)); 0 < n {
				self.noteOther("a request on a connection of the checks")
			}
		}()
	}
}

// Takes a connection and a worker for it; false once closed.
func (self *syntheticFastExitChecks) own(connection net.Conn) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		_ = connection.Close()
		return false
	}
	self.connections[connection] = true
	self.workers.Add(1)
	return true
}

func (self *syntheticFastExitChecks) disown(connection net.Conn) {
	_ = connection.Close()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.connections, connection)
}

func (self *syntheticFastExitChecks) close() error {
	if self == nil {
		return nil
	}
	alreadyClosed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return true
		}
		self.closed = true
		for _, dnsSocket := range self.dnsSockets {
			_ = dnsSocket.Close()
		}
		for connection := range self.connections {
			_ = connection.Close()
		}
		return false
	}()
	if alreadyClosed {
		return nil
	}
	err := self.listener.Close()
	self.workers.Wait()
	return err
}

// Shows, before the first device starts, what an exit's dial reaches: for what
// the checks ask the loopback, and for anything else no socket of this computer.
// Also that a page's name is not answered here. Counts nothing it does itself.
func (self *syntheticFastExitChecks) prove(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error)) error {
	proveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	onLoopback := func(connection net.Conn) error {
		address, err := netip.ParseAddrPort(connection.RemoteAddr().String())
		if err != nil || !address.Addr().Unmap().IsLoopback() {
			return fmt.Errorf("the exits' checks reach %s instead of the loopback", connection.RemoteAddr())
		}
		return nil
	}
	resolver := net.JoinHostPort(connectProbeResolverIps[0], "53")
	socket, err := dial(proveCtx, "udp", resolver)
	if err != nil {
		return err
	}
	defer socket.Close()
	if err := onLoopback(socket); err != nil {
		return err
	}
	if err := socket.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	listedName := ""
	for name, index := range self.names {
		if index == 0 {
			listedName = name
		}
	}
	// the server takes them in turn, so an answer to the first would come first
	for id, name := range []string{"document-00.page.example.", listedName} {
		query, err := (&dnsmessage.Message{
			Header:    dnsmessage.Header{ID: uint16(id), RecursionDesired: true},
			Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
		}).Pack()
		if err != nil {
			return err
		}
		if _, err := socket.Write(query); err != nil {
			return err
		}
	}
	packet := make([]byte, 2048)
	n, err := socket.Read(packet)
	if err != nil {
		return fmt.Errorf("the exits' checks get no DNS answer: %w", err)
	}
	var response dnsmessage.Message
	if err := response.Unpack(packet[:n]); err != nil {
		return err
	}
	if response.ID != 1 || len(response.Answers) != 1 {
		return fmt.Errorf("the DNS server of the exits' checks answered question %d with %d records", response.ID, len(response.Answers))
	}
	address, ok := response.Answers[0].Body.(*dnsmessage.AResource)
	if !ok || !self.addresses[netip.AddrFrom4(address.A)] {
		return fmt.Errorf("the DNS server of the exits' checks answered %v", response.Answers[0].Body)
	}
	for listed := range self.addresses {
		connection, err := dial(proveCtx, "tcp", netip.AddrPortFrom(listed, 443).String())
		if err != nil {
			return err
		}
		err = onLoopback(connection)
		_ = connection.Close()
		if err != nil {
			return err
		}
	}
	for _, unserved := range []struct{ network, address string }{
		{"tcp", "192.0.2.77:443"},
		{"udp", "192.0.2.77:53"},
		{"tcp", resolver},
		{"udp", net.JoinHostPort(connectProbeResolverIps[0], "443")},
		{"tcp", netip.AddrPortFrom(syntheticFastExitChecksAddress(0), 80).String()},
	} {
		unservedCtx, cancel := context.WithTimeout(proveCtx, 200*time.Millisecond)
		connection, err := dial(unservedCtx, unserved.network, unserved.address)
		cancel()
		if err != nil {
			continue
		}
		_, ofThisComputer := connection.(syscall.Conn)
		_ = connection.Close()
		if ofThisComputer || unserved.network == "tcp" {
			return fmt.Errorf("an exit reaches %s %s, which has no route", unserved.network, unserved.address)
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.others.count != 1 {
		return fmt.Errorf("the DNS server of the exits' checks noted %s, want the page's name", self.others.String())
	}
	self.answerCount = 0
	self.connectionCounts = map[int]int{}
	self.others, self.unrouted = syntheticFastExitChecksNotes{}, syntheticFastExitChecksNotes{}
	return nil
}

// The device's log on its way to the test's, with the results of its checks.
type syntheticFastExitCheckLog struct {
	output io.Writer

	stateLock sync.Mutex
	line      []byte
	// exits when the checks began, and those checked then, which had no traffic
	// of their own yet
	exitCount      int
	scheduledCount int
	finishedCount  int
	passedCount    int
	firstPassTime  time.Time
}

func (self *syntheticFastExitCheckLog) Write(p []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.line = append(self.line, p...)
	for {
		end := bytes.IndexByte(self.line, '\n')
		if end < 0 {
			break
		}
		self.note(string(self.line[:end]))
		self.line = append(self.line[:0], self.line[end+1:]...)
	}
	return self.output.Write(p)
}

// called with stateLock
func (self *syntheticFastExitCheckLog) note(line string) {
	if _, sweep, ok := strings.Cut(line, "event=probe_sweep "); ok && self.exitCount == 0 {
		_, _ = fmt.Sscanf(sweep, "scheduled=%d exits=%d", &self.scheduledCount, &self.exitCount)
		return
	}
	if _, check, ok := strings.Cut(line, "event=probe "); ok {
		self.finishedCount += 1
		if strings.Contains(check, " result=pass ") {
			self.passedCount += 1
			if self.firstPassTime.IsZero() {
				self.firstPassTime = time.Now()
			}
		}
	}
}

func (self *syntheticFastExitCheckLog) result(startTime time.Time) string {
	if self == nil {
		return "are in the log of this process, where the device runs"
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	proven := "no exit was proven by one"
	if !self.firstPassTime.IsZero() {
		proven = fmt.Sprintf("the first exit was proven %.1f s after the first page was opened", self.firstPassTime.Sub(startTime).Seconds())
	}
	return fmt.Sprintf("%d finished, %d passed, %s; when they began, %d of %d exits had been proven by their own traffic",
		self.finishedCount, self.passedCount, proven, self.exitCount-self.scheduledCount, self.exitCount)
}

// One line for a run: the checks' results, and what they asked for.
func (self *syntheticFastExitChecks) log(t testing.TB, checkLog *syntheticFastExitCheckLog, startTime time.Time) {
	t.Helper()
	result := checkLog.result(startTime)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	t.Logf("CHECKS of the exits: %s | names answered %d, connections by exit %v | asked besides: %s | without a route: %s",
		result, self.answerCount, self.connectionCounts, self.others.String(), self.unrouted.String())
}
