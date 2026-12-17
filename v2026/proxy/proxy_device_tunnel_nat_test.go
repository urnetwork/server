// A hosted device shows the providers of its window only entries of connect's
// tunnel nat list where its tun's and its WireGuard peer's addresses would be
// (proxy_device_tunnel_nat.go). The devices here are built by NewProxyDevice,
// each on a hosted session minted from the database, against an api that
// refuses every request: a hosted device's control is local (localclient), so
// the device needs none. Their windows hold no provider. Each window's client
// security policy reads every packet after the device's tunnel nat and before
// any provider would. The tunnel nat also scrubs header fields (connect
// ip_tunnel_scrub.go) and draws each flow's source port (connect
// tunnel_nat_ports.go), so nothing here compares IPv4 ids, TCP timestamps,
// IPv6 flow labels or source ports across it.
package proxy

import (
	"context"
	"encoding/binary"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A device NewProxyDevice builds sends its tun's HTTP and SOCKS flows, and the
// packets of a WireGuard peer that attaches to it, from entries of connect's
// list, and returns a reply to either entry to the tun or the peer at its own
// address. Eight devices built in turn spread over the list: each connection
// draws its entry at random, so the eight devices' tun and peer connections
// all draw the same two with probability 28·(1/28)^8, under 1e-10.
func TestNewProxyDeviceShowsProvidersOnlyTunnelNatEntries(t *testing.T) {
	runProxyDeviceTunnelNatTest(t, func(t testing.TB, ctx context.Context, networkSpace *sdk.NetworkSpace, networkId server.Id) {
		entries := map[netip.Addr]bool{}
		for deviceIndex := range 8 {
			peer := netip.AddrFrom4([4]byte{192, 0, 2, byte(10 + deviceIndex)})
			tunEntry, peerEntry := proxyDeviceTunnelNatEntries(t, ctx, networkSpace, networkId, deviceIndex, peer)
			t.Logf("device %d's tun left from %s and its peer %s from %s", deviceIndex, tunEntry, peer, peerEntry)
			entries[tunEntry] = true
			entries[peerEntry] = true
		}
		if len(entries) <= 2 {
			t.Errorf("eight devices' tuns and peers reached their providers from %v alone", slices.SortedFunc(maps.Keys(entries), netip.Addr.Compare))
		}
	})
}

// A WireGuard proxy that is shutting down attaches a device it has just built
// with no receive (proxy wg.go, syncTunReceive), which maps nothing, and may
// still send the peer's packets through it. The device's tunnel nat drops a
// source it does not hold, so nothing from the peer's own address reaches the
// window.
func TestNewProxyDeviceSendsNothingOfAPeerAttachedWithoutAReceive(t *testing.T) {
	runProxyDeviceTunnelNatTest(t, func(t testing.TB, ctx context.Context, networkSpace *sdk.NetworkSpace, networkId server.Id) {
		providerReads := newProxyDeviceProviderReads()
		device, workers, closeDevice := newProxyDeviceTunnelNatTestDevice(t, ctx, networkSpace, networkId, providerReads)
		defer closeDevice()

		// the window reads a tun flow, so the device's multi client takes
		// packets
		tunDestination := netip.MustParseAddrPort("203.0.113.80:4433")
		conn, err := device.DialContext(ctx, "udp4", tunDestination.String())
		if err != nil {
			t.Fatalf("tun udp4 dial: %v", err)
		}
		_, err = conn.Write([]byte("tun"))
		conn.Close()
		if err != nil {
			t.Fatalf("tun udp4 write: %v", err)
		}
		providerReads.source(t, tunDestination)

		peer := netip.MustParseAddr("192.0.2.30")
		device.SetReceiveForAddress(peer, nil)
		peerPacket := proxyDeviceTunnelNatTestTcpPacket(netip.AddrPortFrom(peer, 51425), netip.MustParseAddrPort("203.0.113.82:443"), 0x02, "")
		sent := make(chan bool, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			// a packet the window takes waits for a provider it never gets
			sent <- device.Send(peerPacket)
		}()
		// the device refuses the packet before the window's policy would read
		// it, or the policy reads it
		watchdog := time.After(5 * time.Second)
		for refused := false; !refused; {
			select {
			case ok := <-sent:
				if ok {
					t.Errorf("the device sent the packet of the peer %s, attached without a receive", peer)
				}
				refused = true
			case read := <-providerReads.reads:
				if read.source.Addr() == peer {
					t.Fatalf("the window read a packet from the peer's own address %s", read.source)
				}
			case <-watchdog:
				t.Fatalf("the device neither refused nor sent the peer's packet")
			}
		}
		for _, source := range providerReads.allSources() {
			if !connect.IsTunnelNatAddress(source) {
				t.Errorf("the window read the source %s, not an entry of %v", source, connect.TunnelNatAddresses())
			}
		}
	})
}

// Runs body in the database test env with a network for its devices and a
// network space whose api refuses every request.
func runProxyDeviceTunnelNatTest(
	t *testing.T,
	body func(t testing.TB, ctx context.Context, networkSpace *sdk.NetworkSpace, networkId server.Id),
) {
	setProxyTestEnv()
	env := server.DefaultTestEnv()
	// a failure must not be retried away
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		refusingApi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "control api disabled", http.StatusServiceUnavailable)
		}))
		defer refusingApi.Close()
		networkSpace := sdk.NewNetworkSpaceWithUrls(ctx, refusingApi.URL, "ws://127.0.0.1:1", connect.DefaultClientStrategySettings())
		defer networkSpace.Close()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "tunnel-nat", userId)
		body(t, ctx, networkSpace, networkId)
	})
}

// A device NewProxyDevice builds, running, whose window's client security
// policy records what its providers would read into providerReads. Its window
// holds no provider. closeDevice closes it and joins Run and every worker
// added to workers.
func newProxyDeviceTunnelNatTestDevice(
	t testing.TB,
	ctx context.Context,
	networkSpace *sdk.NetworkSpace,
	networkId server.Id,
	providerReads *proxyDeviceProviderReads,
) (device *ProxyDevice, workers *sync.WaitGroup, closeDevice func()) {
	t.Helper()
	deviceId, clientId := server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "hosted", "test")
	settings := DefaultProxyDeviceSettings()
	settings.ClientSecurityPolicyGenerator = func(context.Context, *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy {
		return &proxyDeviceProviderReadPolicy{SecurityPolicy: connect.DisableSecurityPolicy(), providerReads: providerReads}
	}
	proxyDeviceConfig := &model.ProxyDeviceConfig{
		ProxyDeviceConnection: model.ProxyDeviceConnection{
			ClientId:   clientId,
			InstanceId: server.NewId(),
		},
		// a location gives the device a window, whose multi client takes its
		// packets
		InitialDeviceState: &model.ProxyDeviceState{
			Location: &sdk.ConnectLocation{
				ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
				Name:              "tunnel nat test",
			},
		},
	}
	device, err := NewProxyDevice(ctx, proxyDeviceConfig, networkSpace, settings)
	if err != nil {
		t.Fatalf("build device: %v", err)
	}
	workers = &sync.WaitGroup{}
	workers.Add(1)
	go func() {
		defer workers.Done()
		device.Run()
	}()
	closeDevice = func() {
		// ends Run, the dials and the sends that wait for a provider
		if err := device.Close(); err != nil {
			t.Errorf("close device: %v", err)
		}
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			workers.Wait()
		}()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Errorf("the device's packet reader, dials or sends did not join")
		}
	}
	return device, workers, closeDevice
}

// Builds a device with NewProxyDevice and runs it, opens flows through its tun
// as the HTTP and SOCKS relays do (ProxyDevice.DialContext), sends from a
// WireGuard peer it attaches, and checks what the providers read and the
// returns. Returns the IPv4 entries the tun's TCP connection and the peer's
// left from, after the device has closed and its workers have joined. A
// hosted tun and a peer carry IPv4 alone (server.CapServerTunIPv4, a peer's
// /32 allowed address); the tun's flows run in each family it has an address
// in.
func proxyDeviceTunnelNatEntries(
	t testing.TB,
	ctx context.Context,
	networkSpace *sdk.NetworkSpace,
	networkId server.Id,
	deviceIndex int,
	peer netip.Addr,
) (tunEntry netip.Addr, peerEntry netip.Addr) {
	t.Helper()
	peerDestination := netip.MustParseAddrPort("203.0.113.81:443")
	smtpDestination := netip.MustParseAddrPort("198.51.100.25:25")
	peerSmtpSource := netip.AddrPortFrom(peer, 40025)

	providerReads := newProxyDeviceProviderReads()
	device, workers, closeDevice := newProxyDeviceTunnelNatTestDevice(t, ctx, networkSpace, networkId, providerReads)
	defer closeDevice()

	listed := connect.TunnelNatAddresses()
	for _, local := range device.tun.LocalAddresses() {
		family, destinationIp := "4", netip.MustParseAddr("203.0.113.80")
		if local.Is6() {
			family, destinationIp = "6", netip.MustParseAddr("2001:db8::80")
		}
		tcpDestination := netip.AddrPortFrom(destinationIp, 443)
		udpDestination := netip.AddrPortFrom(destinationIp, 4433)
		dialCtx, dialCancel := context.WithCancel(ctx)
		defer dialCancel()
		workers.Add(1)
		go func() {
			defer workers.Done()
			// waits for a provider the window never gets
			if conn, err := device.DialContext(dialCtx, "tcp"+family, tcpDestination.String()); err == nil {
				conn.Close()
			}
		}()
		tcpSource := providerReads.source(t, tcpDestination)
		dialCancel()
		conn, err := device.DialContext(ctx, "udp"+family, udpDestination.String())
		if err != nil {
			t.Fatalf("device %d's tun udp%s dial: %v", deviceIndex, family, err)
		}
		_, err = conn.Write([]byte("tun"))
		conn.Close()
		if err != nil {
			t.Fatalf("device %d's tun udp%s write: %v", deviceIndex, family, err)
		}
		udpSource := providerReads.source(t, udpDestination)
		// each connection draws its own entry
		for _, source := range []netip.Addr{tcpSource, udpSource} {
			if !connect.IsTunnelNatAddress(source) || source.Is6() != local.Is6() {
				t.Errorf("device %d's tun reached its providers from %s (tcp) and %s (udp), not entries of %v", deviceIndex, tcpSource, udpSource, listed)
			}
		}
		if local.Is4() {
			tunEntry = tcpSource
		}
	}
	if !tunEntry.IsValid() {
		t.Fatalf("device %d's tun has no IPv4 address: %v", deviceIndex, device.tun.LocalAddresses())
	}

	receive := make(chan []byte, 4)
	device.SetReceiveForAddress(peer, receive)
	// a syn: the tunnel nat opens a TCP flow only on one (connect
	// tunnel_nat_ports.go)
	peerPacket := proxyDeviceTunnelNatTestTcpPacket(netip.AddrPortFrom(peer, 51423), peerDestination, 0x02, "")
	workers.Add(1)
	go func() {
		defer workers.Done()
		// waits for a provider the window never gets
		device.Send(peerPacket)
	}()
	peerEntry = providerReads.source(t, peerDestination)
	if !connect.IsTunnelNatAddress(peerEntry) {
		t.Errorf("device %d's peer %s reached its providers from %s, not an entry of %v", deviceIndex, peer, peerEntry, listed)
	}

	// A hosted device sends no port 25 packet: its multi client answers a syn
	// with a reset to the address the syn left from. The device's tunnel nat
	// restores the reset to the peer's own address, where the device hands it
	// to the peer, and to the tun's, whose stack refuses the dial.
	workers.Add(1)
	go func() {
		defer workers.Done()
		device.Send(proxyDeviceTunnelNatTestTcpPacket(peerSmtpSource, smtpDestination, 0x02, ""))
	}()
	select {
	case packet := <-receive:
		source, destination, flags, ok := proxyDeviceTunnelNatTestTcpAddresses(packet)
		connect.MessagePoolReturn(packet)
		if !ok || source != smtpDestination || destination != peerSmtpSource || flags&0x04 == 0 {
			t.Errorf("device %d returned %s -> %s (flags %#x) to the peer, want a reset %s -> %s", deviceIndex, source, destination, flags, smtpDestination, peerSmtpSource)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("device %d returned no reset to the peer at %s", deviceIndex, peer)
	}
	smtpCtx, smtpCancel := context.WithTimeout(ctx, 5*time.Second)
	defer smtpCancel()
	smtpConn, err := device.DialContext(smtpCtx, "tcp4", smtpDestination.String())
	if err == nil {
		smtpConn.Close()
	}
	if err == nil || smtpCtx.Err() != nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("device %d's tun dial to %s ended with %v, want the reset to refuse it", deviceIndex, smtpDestination, err)
	}

	for _, source := range providerReads.allSources() {
		if !connect.IsTunnelNatAddress(source) {
			t.Errorf("device %d's providers read the source %s, not an entry of %v", deviceIndex, source, listed)
		}
	}
	return tunEntry, peerEntry
}

// The addresses of one packet as its provider would read them.
type proxyDeviceProviderRead struct {
	source      netip.AddrPort
	destination netip.AddrPort
}

// What the providers of one device's window would read.
type proxyDeviceProviderReads struct {
	stateLock sync.Mutex
	// every source address read
	sources map[netip.Addr]bool
	// each read, while the channel has room
	reads chan proxyDeviceProviderRead
}

func newProxyDeviceProviderReads() *proxyDeviceProviderReads {
	return &proxyDeviceProviderReads{
		sources: map[netip.Addr]bool{},
		reads:   make(chan proxyDeviceProviderRead, 256),
	}
}

// Waits for a read of a packet to destination and returns its source address.
func (self *proxyDeviceProviderReads) source(t testing.TB, destination netip.AddrPort) netip.Addr {
	t.Helper()
	watchdog := time.After(5 * time.Second)
	for {
		select {
		case read := <-self.reads:
			if read.destination == destination {
				return read.source.Addr()
			}
		case <-watchdog:
			t.Fatalf("no packet to %s reached the window", destination)
			return netip.Addr{}
		}
	}
}

func (self *proxyDeviceProviderReads) allSources() []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.SortedFunc(maps.Keys(self.sources), netip.Addr.Compare)
}

// Records each packet's addresses and leaves every decision to the policy it
// wraps.
type proxyDeviceProviderReadPolicy struct {
	connect.SecurityPolicy
	providerReads *proxyDeviceProviderReads
}

func (self *proxyDeviceProviderReadPolicy) InspectEgress(mode protocol.ProvideMode, path *connect.IpPath, payload []byte) (connect.SecurityPolicyResult, error) {
	source, _ := netip.AddrFromSlice(path.SourceIp)
	destination, _ := netip.AddrFromSlice(path.DestinationIp)
	read := proxyDeviceProviderRead{
		source:      netip.AddrPortFrom(source.Unmap(), uint16(path.SourcePort)),
		destination: netip.AddrPortFrom(destination.Unmap(), uint16(path.DestinationPort)),
	}
	func() {
		self.providerReads.stateLock.Lock()
		defer self.providerReads.stateLock.Unlock()
		self.providerReads.sources[read.source.Addr()] = true
	}()
	select {
	case self.providerReads.reads <- read:
	default:
	}
	return self.SecurityPolicy.InspectEgress(mode, path, payload)
}

// A valid IPv4 TCP segment with the given flags and both checksums computed.
func proxyDeviceTunnelNatTestTcpPacket(source netip.AddrPort, destination netip.AddrPort, flags byte, payload string) []byte {
	const ipv4HeaderSize = 20
	const tcpHeaderSize = 20
	packet := make([]byte, ipv4HeaderSize+tcpHeaderSize+len(payload))
	packet[0] = 0x45
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	packet[8] = 64
	packet[9] = 6 // tcp
	sourceIp, destinationIp := source.Addr().As4(), destination.Addr().As4()
	copy(packet[12:16], sourceIp[:])
	copy(packet[16:20], destinationIp[:])
	binary.BigEndian.PutUint16(packet[10:12], natTestChecksum(packet[:ipv4HeaderSize]))
	tcp := packet[ipv4HeaderSize:]
	binary.BigEndian.PutUint16(tcp[0:2], source.Port())
	binary.BigEndian.PutUint16(tcp[2:4], destination.Port())
	binary.BigEndian.PutUint32(tcp[4:8], 0x1000)
	tcp[12] = 5 << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 502)
	copy(tcp[tcpHeaderSize:], payload)
	binary.BigEndian.PutUint16(tcp[16:18], tcpPseudoChecksum(packet))
	return packet
}

// The addresses and flags of an IPv4 TCP segment; false for any other packet.
func proxyDeviceTunnelNatTestTcpAddresses(packet []byte) (source netip.AddrPort, destination netip.AddrPort, flags byte, ok bool) {
	if len(packet) < 20 || packet[0]>>4 != 4 || packet[9] != 6 {
		return netip.AddrPort{}, netip.AddrPort{}, 0, false
	}
	headerSize := int(packet[0]&0x0f) * 4
	if len(packet) < headerSize+20 {
		return netip.AddrPort{}, netip.AddrPort{}, 0, false
	}
	tcp := packet[headerSize:]
	sourceIp, _ := netip.AddrFromSlice(packet[12:16])
	destinationIp, _ := netip.AddrFromSlice(packet[16:20])
	source = netip.AddrPortFrom(sourceIp, binary.BigEndian.Uint16(tcp[0:2]))
	destination = netip.AddrPortFrom(destinationIp, binary.BigEndian.Uint16(tcp[2:4]))
	return source, destination, tcp[13], true
}
