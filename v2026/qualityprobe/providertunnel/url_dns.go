// The resolver evidence of a URL request's DNS phase
// (qualityprobe.UrlDnsPhase): which of the tunnel's resolver servers it
// tried, how each attempt ended and how far it got, and which server's answer
// the phase used.
//
// The tunnel's resolver races its servers inside one lookup (connect
// DohCache) and says which server delivered an answer
// (DohSettings.DohResultCallback), never what became of the others. So the
// attempts are read from the tunnel's own packets, at its pump and its return
// receiver (providerDnsWire): what the tunnel's stack sent each server, and
// what came back through the provider.
//
// Only a request whose context carries a recorder
// (qualityprobe.WithUrlDnsRecorder) is recorded, and recording changes
// nothing the resolver or the packet path does.
package providertunnel

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe"
)

const (
	// the ports of the protocols the resolvers speak
	dohServerPort      = 443
	plainDnsServerPort = 53
)

// A resolver cache's DohResultCallback (connect DohSettings).
type providerDohResultCallback = func(domain string, addrs []netip.Addr, route *connect.DohRoute)

// A resolver whose lookups race a tunnel's own: the provider country's plain
// DNS resolvers (providerDnsResolvers).
type providerUrlDnsRace struct {
	query providerUrlQuery
	// it asks its servers over plain DNS, not DNS over HTTPS
	plain bool
	// the servers that delivered its DNS over HTTPS answers, nil when not
	// observed
	answers *providerUrlDnsAnswers
}

// Whether the resolver of settings asks its servers over plain DNS alone.
func providerDnsPlain(settings *connect.DnsResolverSettings) bool {
	return settings != nil && !settings.EnableRemoteDoh && settings.EnableRemoteDns
}

// The servers the resolvers ask, by the address and port of the packets to
// them, and whether each is asked over plain DNS: a resolver's DNS over HTTPS
// servers are the hosts of its urls and the addresses those are pinned at. A
// server only a host name names is none: its address is another lookup's.
func providerDnsServerPlains(resolvers ...*connect.DnsResolverSettings) map[netip.AddrPort]bool {
	serverPlains := map[netip.AddrPort]bool{}
	add := func(host string, port uint16, plain bool) {
		if addr, err := netip.ParseAddr(host); err == nil {
			serverPlains[netip.AddrPortFrom(addr.Unmap(), port)] = plain
		}
	}
	for _, resolver := range resolvers {
		if resolver == nil {
			continue
		}
		if resolver.EnableRemoteDoh {
			for _, dohUrl := range slices.Concat(resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6) {
				parsed, err := url.Parse(strings.TrimSpace(dohUrl))
				if err != nil {
					continue
				}
				port := uint16(dohServerPort)
				if value, err := strconv.ParseUint(parsed.Port(), 10, 16); err == nil {
					port = uint16(value)
				}
				host := parsed.Hostname()
				add(host, port, false)
				for _, pinned := range resolver.DohServerHostAddrs[strings.ToLower(host)] {
					add(pinned, port, false)
				}
			}
		}
		if resolver.EnableRemoteDns {
			for _, server := range slices.Concat(resolver.RemoteDnsIpv4, resolver.RemoteDnsIpv6) {
				add(server, plainDnsServerPort, true)
			}
		}
	}
	return serverPlains
}

// The servers that delivered one resolver cache's answers over DNS over
// HTTPS, as the cache reports them (observe, its DohResultCallback), handed
// to the lookups waiting for them. It keeps only the lookups in flight. Safe
// for concurrent use.
type providerUrlDnsAnswers struct {
	// the resolver's servers (providerDnsServerPlains)
	serverPlains map[netip.AddrPort]bool

	stateLock   sync.Mutex
	hostWaiters map[string]map[*providerUrlDnsAnswerWaiter]bool
}

// One lookup waiting for the server that delivers its answer.
type providerUrlDnsAnswerWaiter struct {
	ipVersion int
	// the first server that delivered an answer of the family; guarded by
	// the answers' stateLock
	server providerUrlDnsAnswerServer
}

// The server that delivered an answer, and its name in the evidence: its
// address, or qualityprobe.UrlDnsResolverOther for one that is none of the
// resolver's. The zero value is none.
type providerUrlDnsAnswerServer struct {
	addrPort netip.AddrPort
	name     string
	// how the tls connection that delivered the answer was made,
	// qualityprobe.UrlDnsTls*; empty when the cache reported no tls
	tls string
}

// The answers of a cache of resolver.
func newProviderUrlDnsAnswers(resolver *connect.DnsResolverSettings) *providerUrlDnsAnswers {
	return &providerUrlDnsAnswers{
		serverPlains: providerDnsServerPlains(resolver),
		hostWaiters:  map[string]map[*providerUrlDnsAnswerWaiter]bool{},
	}
}

// The cache's DohResultCallback: hands the server that delivered an answer
// for domain to the lookups of the name that wait for an answer of its
// family. The cache shares one resolution among concurrent lookups of a name,
// and every one of them used this answer.
func (self *providerUrlDnsAnswers) observe(domain string, addrs []netip.Addr, route *connect.DohRoute) {
	if route == nil || len(addrs) == 0 {
		return
	}
	ipVersion := addressFamily(addrs[0])
	server := providerUrlDnsAnswerServer{
		addrPort: netip.AddrPortFrom(route.Remote.Addr().Unmap(), route.Remote.Port()),
		name:     qualityprobe.UrlDnsResolverOther,
	}
	// connect dials a server addressed by ip under its operator's name, and
	// once more without one when that handshake ends before the server's hello
	if route.Tls {
		server.tls = qualityprobe.UrlDnsTlsAddress
		if route.TlsServerName != "" {
			server.tls = qualityprobe.UrlDnsTlsName
		}
	}
	if plain, ok := self.serverPlains[server.addrPort]; ok && !plain {
		server.name = server.addrPort.Addr().String()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for waiter := range self.hostWaiters[strings.ToLower(domain)] {
		if waiter.ipVersion == ipVersion && waiter.server.name == "" {
			waiter.server = server
		}
	}
}

// Waits for the server of an answer to a lookup of host in family ipVersion,
// until unwatch.
func (self *providerUrlDnsAnswers) watch(host string, ipVersion int) *providerUrlDnsAnswerWaiter {
	waiter := &providerUrlDnsAnswerWaiter{ipVersion: ipVersion}
	key := strings.ToLower(host)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	waiters := self.hostWaiters[key]
	if waiters == nil {
		waiters = map[*providerUrlDnsAnswerWaiter]bool{}
		self.hostWaiters[key] = waiters
	}
	waiters[waiter] = true
	return waiter
}

// Stops waiting, and returns the server that delivered the lookup's answer,
// the zero value when none was seen to.
func (self *providerUrlDnsAnswers) unwatch(host string, waiter *providerUrlDnsAnswerWaiter) providerUrlDnsAnswerServer {
	key := strings.ToLower(host)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if waiters := self.hostWaiters[key]; waiters != nil {
		delete(waiters, waiter)
		if len(waiters) == 0 {
			delete(self.hostWaiters, key)
		}
	}
	return waiter.server
}

// What a tunnel's own packets show of its resolvers' servers, for the DNS
// phases being recorded: what the tunnel's stack sent each server (outbound,
// and outboundDone once the tunnel took or refused it), and what came back
// through the provider (inbound). With no phase recorded, a packet costs one
// atomic load. A nil wire observes nothing. Safe for concurrent use: the
// packet pump and the return receiver report from goroutines of their own,
// and neither may be held up, so nothing here blocks or does I/O.
type providerDnsWire struct {
	// immutable
	serverPlains map[netip.AddrPort]bool

	phaseCount atomic.Int32
	stateLock  sync.Mutex
	phases     []*providerUrlDnsPhase
}

func newProviderDnsWire(serverPlains map[netip.AddrPort]bool) *providerDnsWire {
	return &providerDnsWire{serverPlains: serverPlains}
}

// Shows phase the packets of the tunnel until end.
func (self *providerDnsWire) begin(phase *providerUrlDnsPhase) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.phases = append(self.phases, phase)
	self.phaseCount.Store(int32(len(self.phases)))
}

// Shows phase no more packets.
func (self *providerDnsWire) end(phase *providerUrlDnsPhase) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.phases = slices.DeleteFunc(self.phases, func(other *providerUrlDnsPhase) bool { return other == phase })
	self.phaseCount.Store(int32(len(self.phases)))
}

func (self *providerDnsWire) each(show func(phase *providerUrlDnsPhase)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, phase := range self.phases {
		show(phase)
	}
}

// A packet to a resolver server, or from one, as the wire shows it: the
// server, and what the packet did to their connection. The zero value is any
// other packet.
type providerDnsPacket struct {
	server netip.AddrPort
	plain  bool
	// TCP control: a handshake's first packet, its answer, and a reset
	syn    bool
	synAck bool
	reset  bool
	// it carried bytes, of a TCP stream or a datagram
	payload bool
}

// Whether the packet is to or from a resolver server.
func (self providerDnsPacket) observed() bool {
	return self.server.IsValid()
}

// What packet does to its connection with a resolver server, which is its
// source when from is true and its destination otherwise. The zero value for a
// packet that does not parse, or is not between the tunnel and one of its
// resolver servers on a transport the server speaks.
func (self *providerDnsWire) packet(packet []byte, from bool) providerDnsPacket {
	ipPath, err := connect.ParseIpPath(packet)
	if err != nil {
		return providerDnsPacket{}
	}
	ip, port := ipPath.DestinationIp, ipPath.DestinationPort
	if from {
		ip, port = ipPath.SourceIp, ipPath.SourcePort
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok || port < 0 || 65535 < port {
		return providerDnsPacket{}
	}
	server := netip.AddrPortFrom(addr.Unmap(), uint16(port))
	plain, ok := self.serverPlains[server]
	if !ok {
		return providerDnsPacket{}
	}
	switch {
	case ipPath.Protocol == connect.IpProtocolTcp:
		return providerDnsPacket{
			server:  server,
			plain:   plain,
			syn:     ipPath.Syn && !ipPath.Ack,
			synAck:  ipPath.Syn && ipPath.Ack,
			reset:   ipPath.Rst,
			payload: 0 < ipPath.TcpPayloadByteCount,
		}
	case ipPath.Protocol == connect.IpProtocolUdp && plain:
		// DNS over HTTPS never takes UDP here: a datagram to its port is not
		// the resolver's
		return providerDnsPacket{server: server, plain: plain, payload: true}
	}
	return providerDnsPacket{}
}

// One packet the tunnel's stack made, before the tunnel takes it; the zero
// value for any but a packet to a resolver server while a phase is recorded.
// It does not keep packet.
func (self *providerDnsWire) outbound(packet []byte) providerDnsPacket {
	if self == nil || self.phaseCount.Load() == 0 {
		return providerDnsPacket{}
	}
	made := self.packet(packet, false)
	if !made.observed() {
		return providerDnsPacket{}
	}
	at := time.Now()
	self.each(func(phase *providerUrlDnsPhase) { phase.made(made, at) })
	return made
}

// The tunnel took the packet outbound showed, or refused it.
func (self *providerDnsWire) outboundDone(packet providerDnsPacket, taken bool) {
	if self == nil || !packet.observed() || !taken {
		return
	}
	at := time.Now()
	self.each(func(phase *providerUrlDnsPhase) { phase.taken(packet, at) })
}

// One packet the provider returned, before the tunnel's stack reads it. The
// packet's flow identity in the receiver is the outbound flow's, so it is
// read from the packet itself. It does not keep packet.
func (self *providerDnsWire) inbound(packet []byte) {
	if self == nil || self.phaseCount.Load() == 0 {
		return
	}
	received := self.packet(packet, true)
	if !received.observed() {
		return
	}
	at := time.Now()
	self.each(func(phase *providerUrlDnsPhase) { phase.received(received, at) })
}

// One resolver server a phase tried. Guarded by the phase's stateLock.
type providerUrlDnsServer struct {
	server netip.AddrPort
	plain  bool
	wave   int
	// when the tunnel's stack first made a packet to it, when the tunnel first
	// took one, when its connection was answered (or was already up), when its
	// first byte came and when its connection was reset, each zero for never
	madeAt      time.Time
	takenAt     time.Time
	connectedAt time.Time
	payloadAt   time.Time
	resetAt     time.Time
}

// What the server had still to do (qualityprobe.UrlDnsStage*).
func (self *providerUrlDnsServer) stage() string {
	switch {
	case !self.payloadAt.IsZero():
		return qualityprobe.UrlDnsStageAnswer
	case !self.connectedAt.IsZero():
		return qualityprobe.UrlDnsStageResponse
	default:
		return qualityprobe.UrlDnsStageConnect
	}
}

// One resolver wave of a phase: how its lookups ended and when
// (qualityprobe.UrlDnsOutcome*), empty while it runs.
type providerUrlDnsWave struct {
	outcome string
	endAt   time.Time
}

// The answer a phase used: the server its cache saw deliver it, the zero value
// for none, and when it came.
type providerUrlDnsAnswer struct {
	plain  bool
	server providerUrlDnsAnswerServer
	at     time.Time
}

// The evidence of one DNS phase while it runs, of a request that records it;
// nil for one that does not, which every method takes. The resolution that
// owns it makes its waves one after another; the wire and its raced lookups
// report to it from goroutines of their own.
type providerUrlDnsPhase struct {
	recorder *qualityprobe.UrlDnsRecorder
	wire     *providerDnsWire
	start    time.Time
	// the phase's first end was called
	finishing atomic.Bool

	stateLock sync.Mutex
	ended     bool
	waves     []providerUrlDnsWave
	// the servers tried, in order, and by address
	servers         []*providerUrlDnsServer
	addrPortServers map[netip.AddrPort]*providerUrlDnsServer
	answer          *providerUrlDnsAnswer
}

// The phase of a resolution whose request ctx carries a recorder, shown the
// tunnel's packets by wire, nil for none; nil when it carries no recorder.
func beginProviderUrlDnsPhase(ctx context.Context, wire *providerDnsWire) *providerUrlDnsPhase {
	recorder := qualityprobe.UrlDnsRecorderOf(ctx)
	if recorder == nil {
		return nil
	}
	phase := &providerUrlDnsPhase{
		recorder:        recorder,
		wire:            wire,
		start:           time.Now(),
		addrPortServers: map[netip.AddrPort]*providerUrlDnsServer{},
	}
	wire.begin(phase)
	return phase
}

// A wave of resolver lookups begins.
func (self *providerUrlDnsPhase) beginWave() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.waves = append(self.waves, providerUrlDnsWave{})
}

// The last wave ended at at, its lookups having ended with outcome
// (qualityprobe.UrlDnsOutcome*).
func (self *providerUrlDnsPhase) endWave(outcome string, at time.Time) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < len(self.waves) {
		self.waves[len(self.waves)-1] = providerUrlDnsWave{outcome: outcome, endAt: at}
	}
}

// query, its lookups' answers reported to the phase: plain when it asks its
// servers over plain DNS, with the servers that delivered its DNS over HTTPS
// answers in answers (nil when not observed). query itself for a nil phase.
func (self *providerUrlDnsPhase) observe(plain bool, answers *providerUrlDnsAnswers, query providerUrlQuery) providerUrlQuery {
	if self == nil {
		return query
	}
	return func(ctx context.Context, recordType string, host string) ([]netip.Addr, bool) {
		ipVersion := 4
		if recordType == "AAAA" {
			ipVersion = 6
		}
		var waiter *providerUrlDnsAnswerWaiter
		if answers != nil {
			waiter = answers.watch(host, ipVersion)
		}
		addrs, authoritative := query(ctx, recordType, host)
		var server providerUrlDnsAnswerServer
		if answers != nil {
			server = answers.unwatch(host, waiter)
		}
		if 0 < len(addressesOfFamily(addrs, ipVersion)) {
			self.answered(plain, server, time.Now())
		}
		return addrs, authoritative
	}
}

// A lookup answered; the phase's first answer is the one it used.
func (self *providerUrlDnsPhase) answered(plain bool, server providerUrlDnsAnswerServer, at time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended || self.answer != nil {
		return
	}
	self.answer = &providerUrlDnsAnswer{plain: plain, server: server, at: at}
}

// The tunnel's stack made a packet to a resolver server. One that opens no
// connection and carries nothing, such as the acknowledgement or the close of
// a connection from before the phase, tries nothing.
func (self *providerUrlDnsPhase) made(packet providerDnsPacket, at time.Time) {
	if !packet.syn && !packet.payload {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended || self.addrPortServers[packet.server] != nil {
		return
	}
	server := &providerUrlDnsServer{
		server: packet.server,
		plain:  packet.plain,
		wave:   max(0, len(self.waves)-1),
		madeAt: at,
	}
	if !packet.syn {
		// a connection from before the phase, or plain DNS over UDP, which
		// has none
		server.connectedAt = at
	}
	self.servers = append(self.servers, server)
	self.addrPortServers[packet.server] = server
}

// The tunnel took a packet to a resolver server.
func (self *providerUrlDnsPhase) taken(packet providerDnsPacket, at time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if server := self.addrPortServers[packet.server]; server != nil && !self.ended && server.takenAt.IsZero() {
		server.takenAt = at
	}
}

// A packet came back from a resolver server.
func (self *providerUrlDnsPhase) received(packet providerDnsPacket, at time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	server := self.addrPortServers[packet.server]
	if server == nil || self.ended {
		return
	}
	if (packet.synAck || packet.payload) && server.connectedAt.IsZero() {
		server.connectedAt = at
	}
	if packet.payload && server.payloadAt.IsZero() {
		server.payloadAt = at
	}
	if packet.reset && server.resetAt.IsZero() {
		server.resetAt = at
	}
}

// Ends the phase, its outcome outcome (qualityprobe.UrlDnsOutcome*) or, when
// that is empty, its last wave's, and records it in its request's recorder.
// Only the first end counts: a phase whose lookups are observed past its limit
// (UrlDnsLongLimit) ended at the limit.
func (self *providerUrlDnsPhase) finish(outcome string) {
	if self == nil || !self.finishing.CompareAndSwap(false, true) {
		return
	}
	self.wire.end(self)
	endAt := time.Now()
	phase := func() qualityprobe.UrlDnsPhase {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.ended = true
		if outcome == "" && 0 < len(self.waves) {
			outcome = self.waves[len(self.waves)-1].outcome
		}
		if outcome == "" {
			outcome = qualityprobe.UrlDnsOutcomeUnanswered
		}
		phase := qualityprobe.UrlDnsPhase{
			Outcome:  outcome,
			Waves:    len(self.waves),
			Attempts: make([]qualityprobe.UrlDnsAttempt, 0, len(self.servers)),
		}
		// an answer too late for the phase to use is none of its answers
		var answered *providerUrlDnsServer
		if outcome == qualityprobe.UrlDnsOutcomeAnswer {
			answered = self.answeredServerWithLock()
			phase.Resolver = qualityprobe.UrlDnsResolverUnattributed
			switch {
			case answered != nil:
				phase.Resolver = answered.server.Addr().String()
			case self.answer != nil && self.answer.server.name != "":
				// the cache named a server no packet was seen of
				phase.Resolver = self.answer.server.name
			}
		}
		for _, server := range self.servers {
			phase.Attempts = append(phase.Attempts, self.attemptWithLock(server, server == answered, outcome, endAt))
		}
		return phase
	}()
	self.recorder.Record(phase)
}

// The server whose answer the phase used, nil when none of those tried is
// known to be: the one its cache named, or for plain DNS the first that
// replied.
func (self *providerUrlDnsPhase) answeredServerWithLock() *providerUrlDnsServer {
	if self.answer == nil {
		return nil
	}
	if !self.answer.plain {
		return self.addrPortServers[self.answer.server.addrPort]
	}
	var answered *providerUrlDnsServer
	for _, server := range self.servers {
		if server.plain && !server.payloadAt.IsZero() && (answered == nil || server.payloadAt.Before(answered.payloadAt)) {
			answered = server
		}
	}
	return answered
}

// How the attempt of server ended, given whether its answer is the one the
// phase used, and the phase's own outcome and end, which a wave that did not
// end has.
func (self *providerUrlDnsPhase) attemptWithLock(server *providerUrlDnsServer, answered bool, outcome string, endAt time.Time) qualityprobe.UrlDnsAttempt {
	waveOutcome, waveEndAt := outcome, endAt
	if server.wave < len(self.waves) && self.waves[server.wave].outcome != "" {
		waveOutcome, waveEndAt = self.waves[server.wave].outcome, self.waves[server.wave].endAt
	}
	attempt := qualityprobe.UrlDnsAttempt{
		Server: server.server.Addr().String(),
		Plain:  server.plain,
		Wave:   server.wave,
		Stage:  server.stage(),
		Start:  max(0, server.madeAt.Sub(self.start)),
	}
	attemptEndAt := waveEndAt
	switch {
	case answered:
		attempt.Outcome, attempt.Stage = qualityprobe.UrlDnsAttemptAnswer, ""
		attemptEndAt = self.answer.at
		if !self.answer.plain {
			attempt.Tls = self.answer.server.tls
		}
	case server.takenAt.IsZero():
		attempt.Outcome, attempt.Stage = qualityprobe.UrlDnsAttemptUnsent, ""
	case !server.resetAt.IsZero() && server.payloadAt.IsZero():
		attempt.Outcome = qualityprobe.UrlDnsAttemptReset
		attemptEndAt = server.resetAt
	default:
		switch waveOutcome {
		case qualityprobe.UrlDnsOutcomeAnswer:
			attempt.Outcome = qualityprobe.UrlDnsAttemptBeaten
		case qualityprobe.UrlDnsOutcomeTimeout:
			attempt.Outcome = qualityprobe.UrlDnsAttemptTimeout
		case qualityprobe.UrlDnsOutcomeCanceled:
			attempt.Outcome = qualityprobe.UrlDnsAttemptCanceled
		case qualityprobe.UrlDnsOutcomeAuthoritativeEmpty:
			if server.payloadAt.IsZero() {
				// the others' reply ended the wave
				attempt.Outcome = qualityprobe.UrlDnsAttemptBeaten
			} else {
				attempt.Outcome, attempt.Stage = qualityprobe.UrlDnsAttemptEmpty, ""
			}
		default:
			attempt.Outcome = qualityprobe.UrlDnsAttemptError
		}
	}
	attempt.Elapsed = max(0, attemptEndAt.Sub(server.madeAt))
	return attempt
}

// The evidence's outcome for a wave's (dnsResult), whose request's context
// ended with requestErr, nil while it runs: a request that reached its own
// deadline timed out, and was not canceled.
func dnsResultOutcome(result dnsResult, requestErr error) string {
	switch result {
	case dnsAnswer:
		return qualityprobe.UrlDnsOutcomeAnswer
	case dnsAuthoritativeEmpty:
		return qualityprobe.UrlDnsOutcomeAuthoritativeEmpty
	case dnsTimeout:
		return qualityprobe.UrlDnsOutcomeTimeout
	case dnsCanceled:
		if errors.Is(requestErr, context.DeadlineExceeded) {
			return qualityprobe.UrlDnsOutcomeTimeout
		}
		return qualityprobe.UrlDnsOutcomeCanceled
	default:
		return qualityprobe.UrlDnsOutcomeUnanswered
	}
}
