package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The OpenVPN bridge on a proxy host: the profiles it takes from proxy client
// deliveries and full syncs, and, with a real openvpn client in a linux
// container, the tunnel through a ProxyDevice's source NAT.

type openVpnTestPki struct {
	// sets the bridge's trust
	apply  func(*proxy.OpenVpnProxySettings)
	issuer *proxy.OpenVpnIssuer
}

func newOpenVpnTestPki(t testing.TB) *openVpnTestPki {
	t.Helper()
	now := time.Now()
	caCert, caKey, err := proxy.GenerateOpenVpnCa("URnetwork OpenVPN test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey, err := proxy.IssueOpenVpnServerCertificate(caCert, caKey, now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tlsCryptV2Key, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		t.Fatal(err)
	}
	certificate, clientCas, serverKeys, _, err := proxy.OpenVpnServerTrust(caCert, serverCert, serverKey, tlsCryptV2Key.Pem())
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := proxy.NewOpenVpnIssuer(caCert, caKey, tlsCryptV2Key.Pem(), proxy.OpenVpnProfileTls{})
	if err != nil {
		t.Fatal(err)
	}
	return &openVpnTestPki{
		apply: func(settings *proxy.OpenVpnProxySettings) {
			settings.Certificate = certificate
			settings.ClientCas = clientCas
			settings.TlsCryptV2ServerKeys = serverKeys
		},
		issuer: issuer,
	}
}

func newOpenVpnTestServer(t testing.TB, pki *openVpnTestPki) *openVpnServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	settings := proxy.DefaultOpenVpnProxySettings()
	pki.apply(settings)
	settings.Log = connect.NewNoopLogger()
	return &openVpnServer{
		ctx:          ctx,
		openVpnProxy: proxy.NewOpenVpnProxy(ctx, settings),
		tunFactory: func(proxyId server.Id) func() (proxy.WgTun, error) {
			return func() (proxy.WgTun, error) {
				return nil, errors.New("no device in this test")
			}
		},
		views: map[server.Id]openVpnProxyView{},
	}
}

func openVpnTestProfileKey(profileId server.Id, expireTime *time.Time) *model.ProxyOpenVpnProfileKey {
	return &model.ProxyOpenVpnProfileKey{
		ProfileId:  profileId,
		Transport:  proxy.OpenVpnTransportUdp,
		CreateTime: time.Now(),
		ExpireTime: expireTime,
	}
}

// A delivery adds a proxy's profiles; a newer read that no longer lists one
// revokes it; an older read changes nothing; a full sync removes the profiles
// of proxies it does not hold.
func TestOpenVpnServerFollowsDeliveries(t *testing.T) {
	pki := newOpenVpnTestPki(t)
	s := newOpenVpnTestServer(t, pki)
	proxyId := server.NewId()
	otherProxyId := server.NewId()
	first, second, other := server.NewId(), server.NewId(), server.NewId()
	readTime := time.Now()
	proxyClient := func(proxyId server.Id, readTime time.Time, profiles ...*model.ProxyOpenVpnProfileKey) *model.ProxyClient {
		return model.Testing_NewProxyClientWithOpenVpnProfiles(model.ProxyClient{ProxyId: proxyId}, readTime, profiles...)
	}

	connect.AssertEqual(t, s.AddProxyClients(
		proxyClient(proxyId, readTime, openVpnTestProfileKey(first, nil)),
		proxyClient(otherProxyId, readTime, openVpnTestProfileKey(other, nil)),
	), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 2)

	// a new profile; the first goes on until its expire time
	expire := time.Now().Add(time.Hour)
	readTime = readTime.Add(time.Second)
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(proxyId, readTime,
		openVpnTestProfileKey(second, nil),
		openVpnTestProfileKey(first, &expire),
	)), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 3)

	// an older read, as a warmup that raced the change, changes nothing
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(proxyId, readTime.Add(-time.Minute))), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 3)

	// the first revoked
	readTime = readTime.Add(time.Second)
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(proxyId, readTime, openVpnTestProfileKey(second, nil))), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 2)

	// an expired profile is not added
	past := time.Now().Add(-time.Minute)
	readTime = readTime.Add(time.Second)
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(proxyId, readTime,
		openVpnTestProfileKey(second, nil),
		openVpnTestProfileKey(first, &past),
	)), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 2)

	// a read that did not load the profiles, as a warmup's WireGuard read,
	// revokes nothing
	readTime = readTime.Add(time.Second)
	connect.AssertEqual(t, s.AddProxyClients(model.Testing_NewProxyClientWithWgPeers(model.ProxyClient{ProxyId: proxyId}, readTime)), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 2)

	// a full sync without the other proxy removes its profile; an empty full
	// set removes nothing. The sync starts after every read delivered so far,
	// as a real one does: the host stamps both reads, and a read already
	// applied that is newer than the sync's keeps its proxy out of it
	syncStart := readTime.Add(time.Second)
	s.SyncProxyClients([]*model.ProxyClient{proxyClient(proxyId, syncStart, openVpnTestProfileKey(second, nil))}, syncStart)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)
	s.SyncProxyClients(nil, syncStart.Add(time.Second))
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)

	// a proxy that first comes in a full sync: a delivery that drops its
	// profile revokes it
	syncProxyId, synced := server.NewId(), server.NewId()
	syncStart = syncStart.Add(2 * time.Second)
	s.SyncProxyClients([]*model.ProxyClient{
		proxyClient(proxyId, syncStart, openVpnTestProfileKey(second, nil)),
		proxyClient(syncProxyId, syncStart, openVpnTestProfileKey(synced, nil)),
	}, syncStart)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 2)
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(syncProxyId, syncStart.Add(time.Second))), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)

	// a full sync read before a delivery applied a revocation does not bring
	// the revoked profile back
	syncStart = syncStart.Add(2 * time.Second)
	connect.AssertEqual(t, s.AddProxyClients(proxyClient(proxyId, syncStart.Add(time.Second))), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 0)
	s.SyncProxyClients([]*model.ProxyClient{proxyClient(proxyId, syncStart, openVpnTestProfileKey(second, nil))}, syncStart)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 0)
}

// A removal of a proxy's client removes the profiles of its proxies, and only
// theirs, and the bridge holds the clients of the proxies with sessions.
func TestOpenVpnServerEndsRemovedClients(t *testing.T) {
	pki := newOpenVpnTestPki(t)
	s := newOpenVpnTestServer(t, pki)
	clientId, otherClientId := server.NewId(), server.NewId()
	proxyIds := []server.Id{server.NewId(), server.NewId()}
	otherProxyId := server.NewId()
	// well before the removal
	readTime := server.NowUtc().Add(-time.Second)
	proxyClient := func(proxyId server.Id, clientId server.Id, profiles ...*model.ProxyOpenVpnProfileKey) *model.ProxyClient {
		return model.Testing_NewProxyClientWithOpenVpnProfiles(model.ProxyClient{ProxyId: proxyId, ClientId: clientId}, readTime, profiles...)
	}
	removedProfileIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}
	otherProfileId := server.NewId()
	removedProxyClients := func() []*model.ProxyClient {
		return []*model.ProxyClient{
			proxyClient(proxyIds[0], clientId, openVpnTestProfileKey(removedProfileIds[0], nil)),
			proxyClient(proxyIds[1], clientId, openVpnTestProfileKey(removedProfileIds[1], nil), openVpnTestProfileKey(removedProfileIds[2], nil)),
		}
	}
	otherProxyClient := proxyClient(otherProxyId, otherClientId, openVpnTestProfileKey(otherProfileId, nil))
	connect.AssertEqual(t, s.AddProxyClients(append(removedProxyClients(), otherProxyClient)...), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 4)
	// no sessions: no client is held
	connect.AssertEqual(t, len(s.removedHeldClientIds()), 0)

	// no session ended, as none was open
	connect.AssertEqual(t, s.endRemovedClient(server.NewId()), 0)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 4)
	connect.AssertEqual(t, s.endRemovedClient(clientId), 0)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)
	viewProfileCounts := func() map[server.Id]int {
		s.viewLock.Lock()
		defer s.viewLock.Unlock()
		counts := map[server.Id]int{}
		for proxyId, view := range s.views {
			counts[proxyId] = len(view.profileIds)
		}
		return counts
	}
	connect.AssertEqual(t, viewProfileCounts(), map[server.Id]int{proxyIds[0]: 0, proxyIds[1]: 0, otherProxyId: 1})

	// a read from before the removal, delivered after it, does not bring the
	// removed proxies' profiles back
	connect.AssertEqual(t, s.AddProxyClients(removedProxyClients()...), nil)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)
	s.SyncProxyClients(append(removedProxyClients(), otherProxyClient), readTime)
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)

	// a full sync after the removal, which no longer lists them, drops their
	// views
	s.SyncProxyClients([]*model.ProxyClient{otherProxyClient}, server.NowUtc().Add(time.Second))
	connect.AssertEqual(t, s.openVpnProxy.ClientCount(), 1)
	connect.AssertEqual(t, viewProfileCounts(), map[server.Id]int{otherProxyId: 1})
}

// The device of an OpenVPN session is a ProxyDevice whose attachment of the
// session's tunnel address maps it through the privacy nat
// (proxy_device_tunnel_nat.go). What the device hands its multi client goes
// through the tunnel nat, as the multi client sends it, and is captured where
// a provider would get it; an ICMP echo request is answered as a provider's
// host would, and the answer comes back through the nat to the session.
type openVpnTestDevice struct {
	device    *ProxyDevice
	tunnelNat *connect.TunnelNat
	lock      sync.Mutex
	egress    [][]byte
	dropped   int
}

type openVpnTestDeviceState struct{}

func (openVpnTestDeviceState) GetWindowStatus() *sdk.WindowStatus { return &sdk.WindowStatus{} }
func (openVpnTestDeviceState) AddWindowStatusChangeListener(sdk.WindowStatusChangeListener) sdk.Sub {
	return openVpnTestSub{}
}
func (openVpnTestDeviceState) GetDone() bool { return false }

type openVpnTestSub struct{}

func (openVpnTestSub) Close() {}

func newOpenVpnTestDevice(t *testing.T) *openVpnTestDevice {
	t.Helper()
	tunnelNat := connect.NewTunnelNat()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	device := wgTestDevice(t)
	device.ctx = ctx
	device.cancel = cancel
	device.deviceState = openVpnTestDeviceState{}
	device.mapTunnelNatAddressesForTest = tunnelNat.Map
	d := &openVpnTestDevice{device: device, tunnelNat: tunnelNat}
	device.sendOwnedPacketForTest = func(packet []byte) bool {
		// the multi client sends the packet from the entry the session's
		// attachment mapped, or drops it; Send returns a dropped packet
		if !tunnelNat.Egress(packet) {
			d.lock.Lock()
			d.dropped += 1
			d.lock.Unlock()
			return false
		}
		d.lock.Lock()
		d.egress = append(d.egress, bytes.Clone(packet))
		d.lock.Unlock()
		if reply := openVpnTestEchoReply(packet); reply != nil && tunnelNat.Return(reply) {
			go device.deliverReturnPackets([][]byte{connect.MessagePoolCopy(reply)})
		}
		connect.MessagePoolReturn(packet)
		return true
	}
	return d
}

func (self *openVpnTestDevice) droppedCount() int {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.dropped
}

func (self *openVpnTestDevice) egressPackets() [][]byte {
	self.lock.Lock()
	defer self.lock.Unlock()
	return append([][]byte(nil), self.egress...)
}

func openVpnTestEchoReply(packet []byte) []byte {
	if len(packet) < 28 || packet[0] != 0x45 || packet[9] != 1 || packet[20] != 8 {
		return nil
	}
	reply := bytes.Clone(packet)
	copy(reply[12:16], packet[16:20])
	copy(reply[16:20], packet[12:16])
	reply[20] = 0
	binary.BigEndian.PutUint16(reply[22:24], 0)
	binary.BigEndian.PutUint16(reply[22:24], natTestChecksum(reply[20:]))
	binary.BigEndian.PutUint16(reply[10:12], 0)
	binary.BigEndian.PutUint16(reply[10:12], natTestChecksum(reply[:20]))
	return reply
}

// A real openvpn client in a linux container pings through the bridge into a
// ProxyDevice. What reaches a provider comes from an address of the privacy
// nat's reserved list (connect tunnel_nat.go) and never from the tunnel
// address the client was given; the replies come back through the nat to the
// client. The bridge reaches the nat only through the device's attachment
// (SetReceiveForAddress), as a WireGuard peer does. Needs docker:
// OPENVPN_DOCKER_TEST=1, and the image of the proxy repo's
// openvpn_docker_test.go (OPENVPN_DOCKER_IMAGE).
func TestOpenVpnTrafficGoesThroughTheDeviceNat(t *testing.T) {
	if os.Getenv("OPENVPN_DOCKER_TEST") == "" {
		t.Skip("set OPENVPN_DOCKER_TEST=1 to run openvpn in a linux container")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("no docker")
	}
	image := os.Getenv("OPENVPN_DOCKER_IMAGE")
	if image == "" {
		image = "urnetwork-openvpn-test:alpine-3.23"
	}
	for _, transport := range []string{proxy.OpenVpnTransportUdp, proxy.OpenVpnTransportTcp} {
		t.Run(transport, func(t *testing.T) {
			pki := newOpenVpnTestPki(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			settings := proxy.DefaultOpenVpnProxySettings()
			pki.apply(settings)
			settings.Log = connect.NewNoopLogger()
			bridge := proxy.NewOpenVpnProxy(ctx, settings)
			udp4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			tcp4, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = bridge.Serve([]*net.UDPConn{udp4}, []net.Listener{tcp4}) }()
			defer bridge.Close()
			port := udp4.LocalAddr().(*net.UDPAddr).Port
			if transport == proxy.OpenVpnTransportTcp {
				port = tcp4.Addr().(*net.TCPAddr).Port
			}

			device := newOpenVpnTestDevice(t)
			profileId := server.NewId()
			profile, err := pki.issuer.IssueProfile(proxy.OpenVpnProfileId(profileId.Bytes()), "ovpn-test-host", port, transport, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			bridge.AddClients(&proxy.OpenVpnClient{
				ProfileId:         proxy.OpenVpnProfileId(profileId.Bytes()),
				Transport:         transport,
				CertificateSha256: profile.CertificateSha256,
				ProxyKey:          "proxy",
				Tun: func() (proxy.WgTun, error) {
					return device.device, nil
				},
			})

			output := runOpenVpnTestContainer(t, docker, image, profile.Ovpn)
			if !strings.Contains(output, "PING_OK") {
				t.Fatalf("no echo through the tunnel and the device:\n%s", output)
			}
			tunAddr, err := netip.ParseAddr(strings.TrimSuffix(openVpnTestLine(output, "TUN_ADDR"), "/30"))
			if err != nil {
				t.Fatalf("no tunnel address:\n%s", output)
			}
			// the bridge attached the client's tunnel address, which the
			// device's attachment mapped through the nat
			if !device.tunnelNat.Holds(tunAddr) {
				t.Fatalf("the tunnel nat does not hold the tunnel address %s", tunAddr)
			}
			echoes := 0
			for _, packet := range device.egressPackets() {
				if len(packet) < 20 || packet[0]>>4 != 4 {
					t.Fatalf("a packet other than IPv4 reached a provider")
				}
				source := netip.AddrFrom4([4]byte(packet[12:16]))
				if !connect.IsTunnelNatAddress(source) || source == tunAddr {
					t.Fatalf("a packet from %s reached a provider; the tunnel address is %s (the nat dropped %d)",
						source, tunAddr, device.droppedCount())
				}
				if packet[9] == 1 && netip.AddrFrom4([4]byte(packet[16:20])) == netip.MustParseAddr("203.0.113.7") {
					echoes += 1
				}
			}
			if echoes < 3 {
				t.Fatalf("%d echo requests reached a provider:\n%s", echoes, output)
			}
		})
	}
}

const openVpnTestHost = "ovpn-test-host"

func runOpenVpnTestContainer(t *testing.T, docker string, image string, ovpn string) string {
	t.Helper()
	hostsOut, err := exec.Command(docker, "run", "--rm", "--add-host", openVpnTestHost+":host-gateway", image, "cat", "/etc/hosts").CombinedOutput()
	if err != nil {
		t.Fatalf("docker: %v %s", err, hostsOut)
	}
	hostIpv4 := ""
	for _, line := range strings.Split(string(hostsOut), "\n") {
		fields := strings.Fields(line)
		if 2 <= len(fields) && fields[1] == openVpnTestHost {
			if addr, err := netip.ParseAddr(fields[0]); err == nil && addr.Is4() {
				hostIpv4 = addr.String()
			}
		}
	}
	if hostIpv4 == "" {
		t.Fatalf("no ipv4 host-gateway:\n%s", hostsOut)
	}
	script := `
cat > /tmp/client.ovpn
openvpn --config /tmp/client.ovpn --verb 3 > /tmp/client.log 2>&1 &
pid=$!
for i in $(seq 1 80); do
  grep -q "Initialization Sequence Completed" /tmp/client.log && break
  sleep 0.25
done
ip -4 addr show tun0 2>/dev/null | sed -n 's/.*inet \([0-9.\/]*\).*/TUN_ADDR \1/p'
if ping -c 3 -W 2 203.0.113.7 > /tmp/ping.log 2>&1; then echo PING_OK; else echo PING_FAIL; fi
kill -TERM $pid
wait $pid
sed 's/^/LOG /' /tmp/client.log
`
	cmd := exec.Command(docker, "run", "--rm", "-i",
		"--cap-add", "NET_ADMIN",
		"--device", "/dev/net/tun",
		"--add-host", openVpnTestHost+":"+hostIpv4,
		image, "sh", "-c", script,
	)
	cmd.Stdin = strings.NewReader(ovpn)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the container did not finish:\n%s", out.String())
	}
	return out.String()
}

func openVpnTestLine(output string, prefix string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, prefix+" ") {
			return strings.TrimPrefix(line, prefix+" ")
		}
	}
	return fmt.Sprintf("(no %s)", prefix)
}
