// A URL request's DNS phase names every resolver server it tried, read from
// the tunnel's own packets at the pump and the return receiver.
package providertunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/qualityprobe"
)

const (
	dnsTestHost = "sample.example"

	dnsTestFin = 0x01
	dnsTestSyn = 0x02
	dnsTestRst = 0x04
	dnsTestAck = 0x10
)

// The resolver servers of the synthetic tunnels, in documentation ranges.
var (
	dnsTestTunnel   = netip.MustParseAddrPort("192.0.2.1:40000")
	dnsTestTunnelV6 = netip.MustParseAddrPort("[2001:db8::1]:40000")
	dnsTestServerA  = netip.MustParseAddrPort("192.0.2.53:443")
	dnsTestServerB  = netip.MustParseAddrPort("198.51.100.53:443")
	dnsTestServerC  = netip.MustParseAddrPort("203.0.113.53:443")
	dnsTestServerD  = netip.MustParseAddrPort("192.0.2.54:443")
	dnsTestServerE  = netip.MustParseAddrPort("198.51.100.54:443")
	dnsTestServerF  = netip.MustParseAddrPort("203.0.113.54:443")
	dnsTestServerV6 = netip.MustParseAddrPort("[2001:db8::53]:443")
	dnsTestPlain    = netip.MustParseAddrPort("203.0.113.99:53")
	dnsTestAddress  = netip.MustParseAddr("192.0.2.80")
)

// The tunnel's own resolver, over DNS over HTTPS.
func dnsTestDohSettings() *connect.DnsResolverSettings {
	settings := &connect.DnsResolverSettings{EnableRemoteDoh: true}
	for _, server := range []netip.AddrPort{dnsTestServerA, dnsTestServerB, dnsTestServerC, dnsTestServerD, dnsTestServerE, dnsTestServerF} {
		settings.RemoteDohUrlsIpv4 = append(settings.RemoteDohUrlsIpv4, "https://"+server.Addr().String()+"/dns-query")
	}
	settings.RemoteDohUrlsIpv6 = []string{"https://[" + dnsTestServerV6.Addr().String() + "]/dns-query"}
	return settings
}

// A provider country's recommendation, over plain DNS alone.
func dnsTestPlainSettings() *connect.DnsResolverSettings {
	return &connect.DnsResolverSettings{EnableRemoteDns: true, RemoteDnsIpv4: []string{dnsTestPlain.Addr().String()}}
}

// One packet as the tun reads and writes it: a TCP segment with flags, or a
// UDP datagram, carrying payloadByteCount bytes.
func dnsTestPacket(protocolNumber byte, source netip.AddrPort, destination netip.AddrPort, flags byte, payloadByteCount int) []byte {
	var transport []byte
	switch protocolNumber {
	case 6:
		transport = make([]byte, 20+payloadByteCount)
		transport[12] = 5 << 4
		transport[13] = flags
	case 17:
		transport = make([]byte, 8+payloadByteCount)
		binary.BigEndian.PutUint16(transport[4:6], uint16(len(transport)))
	default:
		transport = make([]byte, 8+payloadByteCount)
	}
	binary.BigEndian.PutUint16(transport[0:2], source.Port())
	binary.BigEndian.PutUint16(transport[2:4], destination.Port())
	if source.Addr().Is4() {
		packet := make([]byte, 20, 20+len(transport))
		packet[0] = 0x45
		binary.BigEndian.PutUint16(packet[2:4], uint16(20+len(transport)))
		packet[8], packet[9] = 64, protocolNumber
		copy(packet[12:16], source.Addr().AsSlice())
		copy(packet[16:20], destination.Addr().AsSlice())
		return append(packet, transport...)
	}
	packet := make([]byte, 40, 40+len(transport))
	packet[0] = 0x60
	binary.BigEndian.PutUint16(packet[4:6], uint16(len(transport)))
	packet[6], packet[7] = protocolNumber, 64
	copy(packet[8:24], source.Addr().AsSlice())
	copy(packet[24:40], destination.Addr().AsSlice())
	return append(packet, transport...)
}

// The packet path and the resolver caches of a tunnel, as Open builds them
// for its resolvers, with no provider: a test is the resolver's cache, and
// plays both the tun's stack and the provider through the pump's hand off and
// the return receiver.
type dnsTestTunnelPath struct {
	t           *testing.T
	wire        *providerDnsWire
	answers     *providerUrlDnsAnswers
	raceAnswers *providerUrlDnsAnswers
	receive     connect.ReceivePacketFunction
	delivered   int
}

func newDnsTestTunnelPath(t *testing.T, resolver *connect.DnsResolverSettings, raceResolver *connect.DnsResolverSettings) *dnsTestTunnelPath {
	path := &dnsTestTunnelPath{
		t:       t,
		wire:    newProviderDnsWire(providerDnsServerPlains(resolver, raceResolver)),
		answers: newProviderUrlDnsAnswers(resolver),
	}
	if raceResolver != nil {
		path.raceAnswers = newProviderUrlDnsAnswers(raceResolver)
	}
	drain, _ := newTestProviderReturnDrain()
	path.receive = providerReturnReceiver(func(packet []byte) (int, error) {
		path.delivered++
		return len(packet), nil
	}, drain, path.wire)
	return path
}

func dnsTestTunnelAddrPort(server netip.AddrPort) netip.AddrPort {
	if server.Addr().Is4() {
		return dnsTestTunnel
	}
	return dnsTestTunnelV6
}

// The tun's stack made a TCP segment to server, which the tunnel takes unless
// refused.
func (self *dnsTestTunnelPath) sendSegment(server netip.AddrPort, flags byte, payloadByteCount int, refused bool) {
	self.t.Helper()
	packet := dnsTestPacket(6, dnsTestTunnelAddrPort(server), server, flags, payloadByteCount)
	sent := 0
	if taken := sendTunPacket(packet, func(sentPacket []byte) bool {
		sent++
		if !slices.Equal(packet, sentPacket) {
			self.t.Error("the pump changed a packet")
		}
		return !refused
	}, self.wire); taken == refused || sent != 1 {
		self.t.Errorf("a packet taken=%t after %d sends, refused=%t", taken, sent, refused)
	}
}

// The provider returned a packet. The receiver's flow identity names the
// outbound flow, as connect's does.
func (self *dnsTestTunnelPath) returnPacket(packet []byte) {
	self.t.Helper()
	outbound, err := connect.ParseIpPath(packet)
	if err != nil {
		outbound = nil
	} else {
		outbound.SourceIp, outbound.DestinationIp = outbound.DestinationIp, outbound.SourceIp
		outbound.SourcePort, outbound.DestinationPort = outbound.DestinationPort, outbound.SourcePort
	}
	delivered := self.delivered
	self.receive(connect.TransferPath{}, protocol.ProvideMode_Network, outbound, packet)
	if self.delivered != delivered+1 {
		self.t.Error("a provider return did not reach the tun")
	}
}

func (self *dnsTestTunnelPath) returnSegment(server netip.AddrPort, flags byte, payloadByteCount int) {
	self.t.Helper()
	self.returnPacket(dnsTestPacket(6, server, dnsTestTunnelAddrPort(server), flags, payloadByteCount))
}

// The whole exchange a server that can be reached makes, up to its first
// bytes: a handshake and the TLS flights, each after latency.
func (self *dnsTestTunnelPath) connectAndReply(server netip.AddrPort, latency time.Duration) {
	self.t.Helper()
	self.sendSegment(server, dnsTestSyn, 0, false)
	<-time.After(latency)
	self.returnSegment(server, dnsTestSyn|dnsTestAck, 0)
	self.sendSegment(server, dnsTestAck, 200, false)
	<-time.After(latency)
	self.returnSegment(server, dnsTestAck, 900)
}

// The cache's report of the server that delivered an answer.
func (self *dnsTestTunnelPath) answer(answers *providerUrlDnsAnswers, server netip.AddrPort, addrs ...netip.Addr) {
	answers.observe(dnsTestHost, addrs, &connect.DohRoute{Local: dnsTestTunnel, Remote: server})
}

// A resolver over the path whose lookups query makes, with no jitter between
// its waves.
func (self *dnsTestTunnelPath) resolver(query providerUrlQuery) *providerUrlResolver {
	phases := defaultProviderUrlPhaseSettings()
	phases.DnsRetryJitter = 0
	return &providerUrlResolver{
		query:         query,
		answers:       self.answers,
		dnsWire:       self.wire,
		phases:        phases,
		publicAddress: func(netip.Addr, int) bool { return true },
		dial: func(context.Context, string, string, []netip.Addr) (net.Conn, error) {
			return nil, errors.New("resolved socket boundary")
		},
	}
}

// The DNS phase a scoped URL request of resolver records, its own deadline
// timeout away, and the stage it fails at.
func (self *dnsTestTunnelPath) phase(ctx context.Context, resolver *providerUrlResolver, timeout time.Duration) (*qualityprobe.UrlDnsPhase, string) {
	self.t.Helper()
	recorder := &qualityprobe.UrlDnsRecorder{}
	ctx, cancel := context.WithTimeout(qualityprobe.WithUrlDnsRecorder(ctx, recorder), timeout)
	defer cancel()
	ctx = urlPhaseTestContext(self.t, ctx, dnsTestHost)
	ctx, trace := traceProviderHttpDial(ctx, "tcp", dnsTestHost+":443")
	_, err := resolver.dialContext(ctx, "tcp", dnsTestHost+":443", trace)
	stage := trace.finish(err)
	// the lookups a race's answer cut short end
	synctest.Wait()
	if phaseCount := self.wire.phaseCount.Load(); phaseCount != 0 || len(self.answers.hostWaiters) != 0 {
		self.t.Errorf("a finished phase left %d phases and %d waiting names", phaseCount, len(self.answers.hostWaiters))
	}
	return recorder.Phase(), stage
}

func assertDnsPhase(t *testing.T, phase *qualityprobe.UrlDnsPhase, want qualityprobe.UrlDnsPhase) {
	t.Helper()
	if phase == nil {
		t.Fatal("the request recorded no DNS phase")
	}
	got, wanted := *phase, want
	if len(got.Attempts) == 0 && len(wanted.Attempts) == 0 {
		got.Attempts, wanted.Attempts = nil, nil
	}
	if !reflect.DeepEqual(got, wanted) {
		t.Fatalf("DNS phase\n got %+v\nwant %+v", got, wanted)
	}
}

// Two resolver servers, one that times out and one that answers: the phase
// names the first with the wave that waited it out and how far it got, and
// the second as the one whose answer the request used.
func TestUrlDnsPhaseNamesTheServerThatTimedOutAndTheOneThatAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		waves := 0
		resolver := path.resolver(func(ctx context.Context, _, host string) ([]netip.Addr, bool) {
			waves++
			if waves == 1 {
				path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
				<-ctx.Done()
				return nil, false
			}
			path.connectAndReply(dnsTestServerB, 20*time.Millisecond)
			path.answer(path.answers, dnsTestServerB, dnsTestAddress)
			return []netip.Addr{dnsTestAddress}, true
		})
		phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome:  qualityprobe.UrlDnsOutcomeAnswer,
			Resolver: dnsTestServerB.Addr().String(),
			Waves:    2,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect,
					Elapsed: 2500 * time.Millisecond},
				{Server: dnsTestServerB.Addr().String(), Wave: 1, Outcome: qualityprobe.UrlDnsAttemptAnswer,
					Start: 2550 * time.Millisecond, Elapsed: 40 * time.Millisecond},
			},
		})
	})
}

// The tunnel's resolver races its servers in one lookup. Every one of them is
// named with its own end and the furthest it got, whichever answered.
func TestUrlDnsPhaseNamesEveryRacedServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		blackholed, silent, replied, reset, refused, answers := dnsTestServerA, dnsTestServerB, dnsTestServerC, dnsTestServerD, dnsTestServerE, dnsTestServerF
		resolver := path.resolver(func(ctx context.Context, _, host string) ([]netip.Addr, bool) {
			for _, server := range []netip.AddrPort{blackholed, silent, replied, reset, refused, answers} {
				path.sendSegment(server, dnsTestSyn, 0, server == refused)
			}
			<-time.After(10 * time.Millisecond)
			path.returnSegment(reset, dnsTestRst|dnsTestAck, 0)
			for _, server := range []netip.AddrPort{silent, replied, answers} {
				path.returnSegment(server, dnsTestSyn|dnsTestAck, 0)
				path.sendSegment(server, dnsTestAck, 200, false)
			}
			<-time.After(20 * time.Millisecond)
			path.returnSegment(replied, dnsTestAck, 900)
			path.returnSegment(answers, dnsTestAck, 900)
			<-time.After(10 * time.Millisecond)
			path.answer(path.answers, answers, dnsTestAddress)
			return []netip.Addr{dnsTestAddress}, true
		})
		phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome:  qualityprobe.UrlDnsOutcomeAnswer,
			Resolver: answers.Addr().String(),
			Waves:    1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: blackholed.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 40 * time.Millisecond},
				{Server: silent.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageResponse, Elapsed: 40 * time.Millisecond},
				{Server: replied.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageAnswer, Elapsed: 40 * time.Millisecond},
				{Server: reset.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptReset, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 10 * time.Millisecond},
				{Server: refused.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptUnsent, Elapsed: 40 * time.Millisecond},
				{Server: answers.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptAnswer, Elapsed: 40 * time.Millisecond},
			},
		})
	})
}

// A phase nothing answers, the case the URL probe could not explain: its five
// second budget names every server, and whether the exit could not reach it,
// reached it and heard nothing, or had its connection reset.
func TestUrlDnsPhaseTimeoutKeepsHowFarEachServerGot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		blackholed, silent, replied, resetLate := dnsTestServerA, dnsTestServerB, dnsTestServerC, dnsTestServerD
		resolver := path.resolver(func(ctx context.Context, _, host string) ([]netip.Addr, bool) {
			for _, server := range []netip.AddrPort{blackholed, silent, replied, resetLate} {
				path.sendSegment(server, dnsTestSyn, 0, false)
			}
			<-time.After(100 * time.Millisecond)
			for _, server := range []netip.AddrPort{silent, replied, resetLate} {
				path.returnSegment(server, dnsTestSyn|dnsTestAck, 0)
				path.sendSegment(server, dnsTestAck, 200, false)
			}
			<-time.After(100 * time.Millisecond)
			path.returnSegment(replied, dnsTestAck, 900)
			path.returnSegment(resetLate, dnsTestRst, 0)
			// the blackholed handshake is retransmitted, which starts nothing new
			path.sendSegment(blackholed, dnsTestSyn, 0, false)
			<-ctx.Done()
			return nil, false
		})
		resolver.waitRoute = func(ctx context.Context) error { return waitUrlPhase(ctx, 300*time.Millisecond) }
		phase, stage := path.phase(t.Context(), resolver, time.Minute)
		if stage != "dial_dns" {
			t.Fatalf("stage %s", stage)
		}
		start, elapsed := 300*time.Millisecond, 4700*time.Millisecond
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeTimeout,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: blackholed.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, Start: start, Elapsed: elapsed},
				{Server: silent.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageResponse, Start: start, Elapsed: elapsed},
				{Server: replied.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageAnswer, Start: start, Elapsed: elapsed},
				{Server: resetLate.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptReset, Stage: qualityprobe.UrlDnsStageResponse, Start: start, Elapsed: 200 * time.Millisecond},
			},
		})
	})
}

// A phase that ends waiting for a route to the provider tried no server, and
// says so: its timeout is not a resolver's.
func TestUrlDnsPhaseWithoutARouteTriesNoServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		resolver := path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
			t.Error("a lookup was made without a route")
			return nil, false
		})
		resolver.waitRoute = func(ctx context.Context) error { return waitUrlPhase(ctx, time.Hour) }
		phase, _ := path.phase(t.Context(), resolver, time.Minute)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{Outcome: qualityprobe.UrlDnsOutcomeTimeout, Waves: 1})
	})
}

// A country's plain DNS resolvers race the tunnel's own. The phase says which
// transport each server was asked over, and names the plain server that
// replied as the one that answered.
func TestUrlDnsPhaseNamesTheTransportOfRacedResolvers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), dnsTestPlainSettings())
		resolver := path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
			<-ctx.Done()
			return nil, false
		})
		resolver.race = &providerUrlDnsRace{
			plain:   providerDnsPlain(dnsTestPlainSettings()),
			answers: path.raceAnswers,
			query: func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
				<-time.After(5 * time.Millisecond)
				packet := dnsTestPacket(17, dnsTestTunnel, dnsTestPlain, 0, 30)
				sendTunPacket(packet, func([]byte) bool { return true }, path.wire)
				<-time.After(30 * time.Millisecond)
				path.returnPacket(dnsTestPacket(17, dnsTestPlain, dnsTestTunnel, 0, 60))
				return []netip.Addr{dnsTestAddress}, true
			},
		}
		phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome:  qualityprobe.UrlDnsOutcomeAnswer,
			Resolver: dnsTestPlain.Addr().String(),
			Waves:    1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 35 * time.Millisecond},
				{Server: dnsTestPlain.Addr().String(), Plain: true, Outcome: qualityprobe.UrlDnsAttemptAnswer, Start: 5 * time.Millisecond, Elapsed: 30 * time.Millisecond},
			},
		})
	})
}

// A plain DNS server that never replies times out waiting for its response:
// UDP has no connection to wait for.
func TestUrlDnsPhasePlainServerTimesOutAtItsResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestPlainSettings(), nil)
		resolver := path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			packet := dnsTestPacket(17, dnsTestTunnel, dnsTestPlain, 0, 30)
			sendTunPacket(packet, func([]byte) bool { return true }, path.wire)
			<-ctx.Done()
			return nil, false
		})
		resolver.queryPlain = providerDnsPlain(dnsTestPlainSettings())
		phase, _ := path.phase(t.Context(), resolver, time.Minute)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeTimeout,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestPlain.Addr().String(), Plain: true, Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageResponse, Elapsed: 5 * time.Second},
			},
		})
	})
}

// A server reached over IPv6 is named by its IPv6 address, and one on a
// connection from before the phase got past the handshake by having one.
func TestUrlDnsPhaseNamesIpv6ServersAndOpenConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		resolver := path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestAck, 200, false)
			path.connectAndReply(dnsTestServerV6, 10*time.Millisecond)
			path.answer(path.answers, dnsTestServerV6, dnsTestAddress)
			return []netip.Addr{dnsTestAddress}, true
		})
		phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome:  qualityprobe.UrlDnsOutcomeAnswer,
			Resolver: dnsTestServerV6.Addr().String(),
			Waves:    1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageResponse, Elapsed: 20 * time.Millisecond},
				{Server: dnsTestServerV6.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptAnswer, Elapsed: 20 * time.Millisecond},
			},
		})
	})
}

// An answer is attributed only to a server seen delivering it: one the
// tunnel's cache held has none, one from outside the resolver's servers is
// other, and one for another name or family is not this lookup's.
func TestUrlDnsPhaseAttributesOnlyADeliveredAnswer(t *testing.T) {
	outside := netip.MustParseAddrPort("203.0.113.200:443")
	for _, c := range []struct {
		name   string
		report func(path *dnsTestTunnelPath)
		want   string
	}{
		{name: "cached", report: func(*dnsTestTunnelPath) {}, want: qualityprobe.UrlDnsResolverUnattributed},
		{name: "outside", report: func(path *dnsTestTunnelPath) { path.answer(path.answers, outside, dnsTestAddress) }, want: qualityprobe.UrlDnsResolverOther},
		{name: "without a route", report: func(path *dnsTestTunnelPath) {
			path.answers.observe(dnsTestHost, []netip.Addr{dnsTestAddress}, nil)
		}, want: qualityprobe.UrlDnsResolverUnattributed},
		{name: "another name", report: func(path *dnsTestTunnelPath) {
			path.answers.observe("other.example", []netip.Addr{dnsTestAddress}, &connect.DohRoute{Remote: dnsTestServerA})
		}, want: qualityprobe.UrlDnsResolverUnattributed},
		{name: "another family", report: func(path *dnsTestTunnelPath) {
			path.answer(path.answers, dnsTestServerA, netip.MustParseAddr("2001:db8::80"))
		}, want: qualityprobe.UrlDnsResolverUnattributed},
		{name: "another case", report: func(path *dnsTestTunnelPath) {
			path.answers.observe("SAMPLE.example", []netip.Addr{dnsTestAddress}, &connect.DohRoute{Remote: dnsTestServerA})
		}, want: dnsTestServerA.Addr().String()},
		{name: "the first of two", report: func(path *dnsTestTunnelPath) {
			path.answer(path.answers, dnsTestServerB, dnsTestAddress)
			path.answer(path.answers, dnsTestServerA, dnsTestAddress)
		}, want: dnsTestServerB.Addr().String()},
	} {
		synctest.Test(t, func(t *testing.T) {
			path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
			resolver := path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
				c.report(path)
				return []netip.Addr{dnsTestAddress}, true
			})
			phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
			if phase == nil || phase.Outcome != qualityprobe.UrlDnsOutcomeAnswer || phase.Resolver != c.want || len(phase.Attempts) != 0 {
				t.Errorf("%s: phase %+v, want an answer from %q", c.name, phase, c.want)
			}
		})
	}
}

// The answer the phase used records how its tls connection was made, as the
// resolver reported it: under the server's name, or without one by connect's
// retry after the named handshake ended before the server's hello. A route
// that reported no tls records nothing.
func TestUrlDnsPhaseRecordsHowTheAnswersTlsWasMade(t *testing.T) {
	for _, c := range []struct {
		route connect.DohRoute
		want  string
	}{
		{route: connect.DohRoute{Local: dnsTestTunnel, Remote: dnsTestServerA, Tls: true, TlsServerName: "resolver.example"}, want: qualityprobe.UrlDnsTlsName},
		{route: connect.DohRoute{Local: dnsTestTunnel, Remote: dnsTestServerA, Tls: true}, want: qualityprobe.UrlDnsTlsAddress},
		{route: connect.DohRoute{Local: dnsTestTunnel, Remote: dnsTestServerA}, want: ""},
	} {
		synctest.Test(t, func(t *testing.T) {
			path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
			resolver := path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
				path.connectAndReply(dnsTestServerA, 20*time.Millisecond)
				route := c.route
				path.answers.observe(dnsTestHost, []netip.Addr{dnsTestAddress}, &route)
				return []netip.Addr{dnsTestAddress}, true
			})
			phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
			if phase == nil || phase.Resolver != dnsTestServerA.Addr().String() || len(phase.Attempts) != 1 {
				t.Fatalf("route %+v: phase %+v, want one answer from %s", c.route, phase, dnsTestServerA)
			}
			if attempt := phase.Attempts[0]; attempt.Outcome != qualityprobe.UrlDnsAttemptAnswer || attempt.Tls != c.want {
				t.Errorf("route %+v: answer attempt %+v, want tls %q", c.route, attempt, c.want)
			}
		})
	}
}

// An answer that comes when the phase's budget has ended is not used, and
// names no server as the one that answered.
func TestUrlDnsPhaseLateAnswerAnswersNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		resolver := path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.connectAndReply(dnsTestServerA, 10*time.Millisecond)
			<-ctx.Done()
			// past the instant the wave and the phase both end at
			<-time.After(time.Millisecond)
			path.answer(path.answers, dnsTestServerA, dnsTestAddress)
			return []netip.Addr{dnsTestAddress}, true
		})
		phase, stage := path.phase(t.Context(), resolver, time.Minute)
		if stage != "dial_dns" {
			t.Fatalf("stage %s", stage)
		}
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeTimeout,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageAnswer, Elapsed: 5*time.Second + time.Millisecond},
			},
		})
	})
}

// The phases that end without an answer and without a deadline: an
// authoritative empty answer, resolvers that give up on every wave, and a
// canceled request.
func TestUrlDnsPhaseOutcomesWithoutAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		phase, _ := path.phase(t.Context(), path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerB, dnsTestSyn, 0, false)
			path.connectAndReply(dnsTestServerA, 10*time.Millisecond)
			return nil, true
		}), time.Minute)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeAuthoritativeEmpty,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerB.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 20 * time.Millisecond},
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptEmpty, Elapsed: 20 * time.Millisecond},
			},
		})
	})
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		phase, _ := path.phase(t.Context(), path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.connectAndReply(dnsTestServerA, 10*time.Millisecond)
			return nil, false
		}), time.Minute)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeUnanswered,
			Waves:   3,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptError, Stage: qualityprobe.UrlDnsStageAnswer, Elapsed: 20 * time.Millisecond},
			},
		})
	})
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		phase, _ := path.phase(ctx, path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
			<-time.After(time.Second)
			cancel()
			<-ctx.Done()
			return nil, false
		}), time.Minute)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeCanceled,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptCanceled, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: time.Second},
			},
		})
	})
}

// A request whose own deadline is shorter than the phase's budget times out,
// whichever deadline ends it: each wave's own, as here, or the request's while
// a wave's lookups outlive it.
func TestUrlDnsPhaseTimesOutAtTheRequestsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		phase, stage := path.phase(t.Context(), path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
			<-ctx.Done()
			return nil, false
		}), 2*time.Second)
		if stage != "dial_dns" {
			t.Fatalf("stage %s", stage)
		}
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeTimeout,
			Waves:   3,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 500 * time.Millisecond},
			},
		})
	})
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		phase, _ := path.phase(t.Context(), path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
			<-time.After(3 * time.Second)
			return nil, false
		}), 2*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeTimeout,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 3 * time.Second},
			},
		})
	})
}

// A phase whose budget ends in the pause before another wave timed out, while
// the wave before the pause gave up on its servers.
func TestUrlDnsPhaseTimesOutBetweenWaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		phase, stage := path.phase(t.Context(), path.resolver(func(ctx context.Context, _, _ string) ([]netip.Addr, bool) {
			path.sendSegment(dnsTestServerA, dnsTestSyn, 0, false)
			<-time.After(4970 * time.Millisecond)
			return nil, false
		}), time.Minute)
		if stage != "dial_dns" {
			t.Fatalf("stage %s", stage)
		}
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeTimeout,
			Waves:   1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: dnsTestServerA.Addr().String(), Outcome: qualityprobe.UrlDnsAttemptError, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 4970 * time.Millisecond},
			},
		})
	})
}

// Only packets that try a resolver server count: not the target's, another
// protocol's or a malformed one, not the acknowledgement or the close of a
// connection from before the phase, and not a server's that was not asked.
func TestUrlDnsPhaseIgnoresOtherPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), dnsTestPlainSettings())
		send := func(packet []byte) {
			sendTunPacket(packet, func([]byte) bool { return true }, path.wire)
		}
		target := netip.MustParseAddrPort("203.0.113.200:443")
		resolver := path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
			// the target's own flow, and a resolver's address on another port
			send(dnsTestPacket(6, dnsTestTunnel, target, dnsTestSyn, 0))
			send(dnsTestPacket(6, dnsTestTunnel, netip.AddrPortFrom(dnsTestServerA.Addr(), 8443), dnsTestSyn, 0))
			// QUIC to a resolver's address, and ICMP
			send(dnsTestPacket(17, dnsTestTunnel, dnsTestServerA, 0, 1200))
			send(dnsTestPacket(1, dnsTestTunnel, dnsTestServerA, 0, 32))
			// malformed, truncated and empty packets
			send([]byte{0x45, 0x00, 0x01})
			send(dnsTestPacket(6, dnsTestTunnel, dnsTestServerA, dnsTestSyn, 0)[:30])
			send(nil)
			path.returnPacket([]byte{0x45, 0x00, 0x01})
			// a connection from before the phase is acknowledged and closed
			path.sendSegment(dnsTestServerB, dnsTestAck, 0, false)
			path.sendSegment(dnsTestServerB, dnsTestFin|dnsTestAck, 0, false)
			path.returnSegment(dnsTestServerB, dnsTestAck, 500)
			// a server that was not asked
			path.returnSegment(dnsTestServerC, dnsTestAck, 500)
			return []netip.Addr{dnsTestAddress}, true
		})
		phase, _ := path.phase(t.Context(), resolver, 10*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome:  qualityprobe.UrlDnsOutcomeAnswer,
			Resolver: qualityprobe.UrlDnsResolverUnattributed,
			Waves:    1,
		})
	})
}

// A request that records nothing costs the packet path nothing and changes
// nothing, as a resolver and a tunnel with no wire do.
func TestUrlDnsPhaseRecordsOnlyForARecorder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		packet := dnsTestPacket(6, dnsTestTunnel, dnsTestServerA, dnsTestSyn, 0)
		query := func(context.Context, string, string) ([]netip.Addr, bool) {
			if path.wire.phaseCount.Load() != 0 || path.wire.outbound(packet).observed() {
				t.Error("an unrecorded request observes packets")
			}
			return []netip.Addr{dnsTestAddress}, true
		}
		ctx := urlPhaseTestContext(t, t.Context(), dnsTestHost)
		resolver := path.resolver(query)
		addrs, err := resolver.resolve(ctx, dnsTestHost+":443", &providerHttpDialTrace{})
		if err != nil || len(addrs) != 1 || addrs[0] != dnsTestAddress {
			t.Fatalf("unrecorded resolution %v %v", addrs, err)
		}
		// a recorded one on a tunnel whose packets are not observed
		resolver = path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
			return []netip.Addr{dnsTestAddress}, true
		})
		resolver.dnsWire, resolver.answers = nil, nil
		recorder := &qualityprobe.UrlDnsRecorder{}
		if _, err := resolver.resolve(qualityprobe.WithUrlDnsRecorder(ctx, recorder), dnsTestHost+":443", &providerHttpDialTrace{}); err != nil {
			t.Fatal(err)
		}
		assertDnsPhase(t, recorder.Phase(), qualityprobe.UrlDnsPhase{
			Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: qualityprobe.UrlDnsResolverUnattributed, Waves: 1,
		})
		// a literal host needs no lookup
		recorder = &qualityprobe.UrlDnsRecorder{}
		if _, err := resolver.resolve(qualityprobe.WithUrlDnsRecorder(ctx, recorder), "192.0.2.80:443", &providerHttpDialTrace{}); err != nil {
			t.Fatal(err)
		}
		if phase := recorder.Phase(); phase != nil {
			t.Fatalf("a literal host recorded %+v", phase)
		}
	})
}

// Two servers at one address are told apart by their ports: the one that
// answered is the one the cache names.
func TestUrlDnsPhaseTellsServersOfOneAddressApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silent, answers := netip.MustParseAddrPort("192.0.2.53:8443"), netip.MustParseAddrPort("192.0.2.53:9443")
		path := newDnsTestTunnelPath(t, &connect.DnsResolverSettings{
			EnableRemoteDoh: true, RemoteDohUrlsIpv4: []string{"https://" + silent.String() + "/dns-query", "https://" + answers.String() + "/dns-query"},
		}, nil)
		phase, _ := path.phase(t.Context(), path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
			path.sendSegment(silent, dnsTestSyn, 0, false)
			path.connectAndReply(answers, 10*time.Millisecond)
			path.answer(path.answers, answers, dnsTestAddress)
			return []netip.Addr{dnsTestAddress}, true
		}), 10*time.Second)
		assertDnsPhase(t, phase, qualityprobe.UrlDnsPhase{
			Outcome:  qualityprobe.UrlDnsOutcomeAnswer,
			Resolver: "192.0.2.53",
			Waves:    1,
			Attempts: []qualityprobe.UrlDnsAttempt{
				{Server: "192.0.2.53", Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageConnect, Elapsed: 20 * time.Millisecond},
				{Server: "192.0.2.53", Outcome: qualityprobe.UrlDnsAttemptAnswer, Elapsed: 20 * time.Millisecond},
			},
		})
	})
}

// Two requests on one tunnel record their own phases, each the packets of its
// own time.
func TestUrlDnsPhasesOfOneTunnelOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newDnsTestTunnelPath(t, dnsTestDohSettings(), nil)
		recorders := []*qualityprobe.UrlDnsRecorder{{}, {}}
		done := make(chan struct{})
		for i, server := range []netip.AddrPort{dnsTestServerA, dnsTestServerB} {
			resolver := path.resolver(func(context.Context, string, string) ([]netip.Addr, bool) {
				<-time.After(time.Duration(i+1) * time.Second)
				path.sendSegment(server, dnsTestSyn, 0, false)
				<-time.After(500 * time.Millisecond)
				return []netip.Addr{dnsTestAddress}, true
			})
			ctx := urlPhaseTestContext(t, qualityprobe.WithUrlDnsRecorder(t.Context(), recorders[i]), dnsTestHost)
			go func() {
				defer func() { done <- struct{}{} }()
				if _, err := resolver.resolve(ctx, dnsTestHost+":443", &providerHttpDialTrace{}); err != nil {
					t.Error(err)
				}
			}()
		}
		<-done
		<-done
		servers := func(phase *qualityprobe.UrlDnsPhase) []string {
			names := []string{}
			for _, attempt := range phase.Attempts {
				names = append(names, attempt.Server)
			}
			return names
		}
		first, second := servers(recorders[0].Phase()), servers(recorders[1].Phase())
		if !slices.Equal(first, []string{dnsTestServerA.Addr().String()}) || !slices.Equal(second, []string{dnsTestServerA.Addr().String(), dnsTestServerB.Addr().String()}) {
			t.Fatalf("overlapping phases tried %v and %v", first, second)
		}
		if path.wire.phaseCount.Load() != 0 {
			t.Fatal("a finished phase is still shown packets")
		}
	})
}

// The servers a tunnel's packets are read for are those its resolvers may
// ask: the hosts of DNS over HTTPS urls and the addresses those are pinned
// at, on the url's port, and plain DNS servers on theirs, each only for a
// resolver that uses them.
func TestProviderDnsServerPlains(t *testing.T) {
	got := providerDnsServerPlains(&connect.DnsResolverSettings{
		EnableRemoteDoh: true,
		RemoteDohUrlsIpv4: []string{
			"https://192.0.2.53/dns-query", " https://198.51.100.53:8443/dns-query ", "https://pinned.example/dns-query", "https://unpinned.example/dns-query", "://",
		},
		RemoteDohUrlsIpv6:  []string{"https://[2001:db8::53]/dns-query"},
		DohServerHostAddrs: map[string][]string{"pinned.example": {"203.0.113.53", "not an address"}},
		RemoteDnsIpv4:      []string{"192.0.2.99"},
	}, nil, dnsTestPlainSettings())
	want := map[netip.AddrPort]bool{
		netip.MustParseAddrPort("192.0.2.53:443"):     false,
		netip.MustParseAddrPort("198.51.100.53:8443"): false,
		netip.MustParseAddrPort("203.0.113.53:443"):   false,
		netip.MustParseAddrPort("[2001:db8::53]:443"): false,
		netip.MustParseAddrPort("203.0.113.99:53"):    true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("servers %v, want %v", got, want)
	}
	if providerDnsPlain(nil) || providerDnsPlain(dnsTestDohSettings()) || providerDnsPlain(&connect.DnsResolverSettings{EnableRemoteDoh: true, EnableRemoteDns: true}) || !providerDnsPlain(dnsTestPlainSettings()) {
		t.Fatal("a resolver's transport is misread")
	}
}

// Open hands the evidence of the URL requests it carries its resolvers'
// servers, both caches' answers and the packets its pump takes from the tun.
func TestOpenWiresTheUrlDnsEvidence(t *testing.T) {
	originalTun, originalRace := createTun, newRaceDohCache
	t.Cleanup(func() { createTun, newRaceDohCache = originalTun, originalRace })
	var tunResult, raceResult providerDohResultCallback
	createTun = func(ctx context.Context, resolver *connect.DnsResolverSettings, dohResult providerDohResultCallback) (*connect.Tun, error) {
		tunResult = dohResult
		return originalTun(ctx, resolver, dohResult)
	}
	newRaceDohCache = func(tun *connect.Tun, resolver *connect.DnsResolverSettings, dohResult providerDohResultCallback) *connect.DohCache {
		raceResult = dohResult
		return originalRace(tun, resolver, dohResult)
	}
	// a resolver's answers hold the servers its cache's report names
	assertAnswers := func(name string, result providerDohResultCallback, answers *providerUrlDnsAnswers, server netip.AddrPort, want string) {
		t.Helper()
		if result == nil || answers == nil {
			t.Fatalf("%s: the cache reports no answers", name)
		}
		waiter := answers.watch(dnsTestHost, 4)
		result(dnsTestHost, []netip.Addr{dnsTestAddress}, &connect.DohRoute{Remote: server})
		if got := answers.unwatch(dnsTestHost, waiter); got.name != want || got.addrPort != server {
			t.Fatalf("%s: an answer is attributed to %+v, want %q", name, got, want)
		}
	}
	resolverOf := func(tunnel *Tunnel) *providerUrlResolver {
		return tunnel.HttpClientForHosts(time.Second, nil).Transport.(*providerHttpTransport).resolver
	}

	// a country with a plain DNS recommendation races it with the tunnel's own
	cfg := dummyOpenConfig()
	cfg.ProviderCountry = "ru"
	tunnel, err := Open(t.Context(), cfg, connect.NewId())
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	resolver := resolverOf(tunnel)
	if want := providerDnsServerPlains(inTunnelOnlyDnsResolverSettings(), connect.RegionalDnsResolverSettings("ru")); len(want) < 2 || !reflect.DeepEqual(tunnel.dnsWire.serverPlains, want) {
		t.Fatalf("the packets are read for %v, want %v", tunnel.dnsWire.serverPlains, want)
	}
	if resolver.dnsWire != tunnel.dnsWire || resolver.answers != tunnel.dnsAnswers || resolver.queryPlain ||
		resolver.race == nil || !resolver.race.plain || resolver.race.answers != tunnel.raceDnsAnswers || resolver.race.answers == nil {
		t.Fatalf("the resolver records no evidence of its race: %+v", resolver)
	}
	for server, plain := range tunnel.dnsWire.serverPlains {
		if !plain {
			assertAnswers("tunnel", tunResult, tunnel.dnsAnswers, server, server.Addr().String())
		}
	}
	assertAnswers("race", raceResult, tunnel.raceDnsAnswers, dnsTestServerA, qualityprobe.UrlDnsResolverOther)

	// an override is used alone, whatever it speaks
	for _, c := range []struct {
		settings *connect.DnsResolverSettings
		plain    bool
	}{
		{settings: dnsTestDohSettings()},
		{settings: dnsTestPlainSettings(), plain: true},
	} {
		cfg := dummyOpenConfig()
		cfg.DnsResolverSettings = c.settings
		tunnel, err := Open(t.Context(), cfg, connect.NewId())
		if err != nil {
			t.Fatal(err)
		}
		defer tunnel.Close()
		if resolver := resolverOf(tunnel); resolver.race != nil || resolver.queryPlain != c.plain || resolver.dnsWire != tunnel.dnsWire ||
			!reflect.DeepEqual(tunnel.dnsWire.serverPlains, providerDnsServerPlains(c.settings)) {
			t.Fatalf("override %+v: resolver %+v over %v", c.settings, resolver, tunnel.dnsWire.serverPlains)
		}
	}
}

// The tun's own pump shows the tunnel's packets to its recorded DNS phases: a
// resolver server the tun's stack dials is one the phase tried.
func TestOpenPumpShowsResolverPackets(t *testing.T) {
	cfg := dummyOpenConfig()
	cfg.DnsResolverSettings = dnsTestDohSettings()
	tunnel, err := Open(t.Context(), cfg, connect.NewId())
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	recorder := &qualityprobe.UrlDnsRecorder{}
	phase := beginProviderUrlDnsPhase(qualityprobe.WithUrlDnsRecorder(t.Context(), recorder), tunnel.dnsWire)
	dialCtx, cancelDial := context.WithCancel(t.Context())
	dialed := make(chan struct{})
	go func() {
		defer close(dialed)
		if conn, err := tunnel.tun.DialContext(dialCtx, "tcp", dnsTestServerA.String()); err == nil {
			conn.Close()
		}
	}()
	// the stack and the pump run on their own goroutines; the packet is the
	// event waited for, and its absence the failure
	tried := func() bool {
		phase.stateLock.Lock()
		defer phase.stateLock.Unlock()
		return phase.addrPortServers[dnsTestServerA] != nil
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for deadline := time.Now().Add(10 * time.Second); !tried() && time.Now().Before(deadline); {
		<-ticker.C
	}
	cancelDial()
	<-dialed
	phase.finish(qualityprobe.UrlDnsOutcomeTimeout)
	attempts := recorder.Phase().Attempts
	if len(attempts) != 1 || attempts[0].Server != dnsTestServerA.Addr().String() || attempts[0].Plain {
		t.Fatalf("the pump showed %+v", attempts)
	}
}

// Both tuns a tunnel may have, and the cache that races one's own, are built
// to tell the server that delivered each of their answers, and nothing else of
// them changes.
func TestProviderTunDohSettingsAddOnlyTheAnswerReport(t *testing.T) {
	if settings := providerTunDohSettings(connect.DefaultTunSettings(), nil); settings != nil {
		t.Fatalf("no report changes the cache's settings: %+v", settings)
	}
	for name, tunSettings := range map[string]func(providerDohResultCallback) *connect.TunSettings{"IPv4": ipv4TunSettings, "dual-stack": dualStackTunSettings} {
		reported := 0
		settings := tunSettings(func(string, []netip.Addr, *connect.DohRoute) { reported++ })
		if settings.DohSettings == nil || settings.DohSettings.DohResultCallback == nil {
			t.Fatalf("%s tun: its cache reports no answers", name)
		}
		settings.DohSettings.DohResultCallback("", nil, nil)
		settings.DohSettings = nil
		if unreported := tunSettings(nil); reported != 1 || unreported.DohSettings != nil || !reflect.DeepEqual(settings, unreported) {
			t.Fatalf("%s tun: %d answers reported, or its other settings change with the report", name, reported)
		}
	}
	settings := connect.DefaultTunSettings()
	reports := 0
	dohSettings := providerTunDohSettings(settings, func(string, []netip.Addr, *connect.DohRoute) { reports++ })
	if settings.DohSettings != nil || dohSettings == nil || dohSettings.DohResultCallback == nil {
		t.Fatal("the report is not the copy's alone")
	}
	dohSettings.DohResultCallback("", nil, nil)
	if reports != 1 {
		t.Fatal("the report is another's")
	}
	dohSettings.DohResultCallback = nil
	if !reflect.DeepEqual(dohSettings, connect.DefaultDohSettings()) {
		t.Fatal("the report changes the cache's other settings")
	}
	// a base of the caller's own is copied, not changed
	base := connect.DefaultDohSettings()
	base.MaxServersPerQuery = 2
	settings.DohSettings = base
	dohSettings = providerTunDohSettings(settings, func(string, []netip.Addr, *connect.DohRoute) {})
	if dohSettings == base || base.DohResultCallback != nil || dohSettings.MaxServersPerQuery != 2 {
		t.Fatal("a base of the caller's own is changed or lost")
	}
}
