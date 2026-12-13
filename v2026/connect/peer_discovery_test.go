package connect

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// peerDiscoveryEnv is a real exchange + connect handler + http server with one
// network, shared by the peer discovery integration tests. Each test uses its
// own ports since the h3/dns listeners release asynchronously on ctx cancel.
type peerDiscoveryEnv struct {
	t   testing.TB
	ctx context.Context

	port        int
	h3Port      int
	exchange    *Exchange
	handler     *ConnectHandler
	httpServer  *http.Server
	networkId   server.Id
	userId      server.Id
	userSession *session.ClientSession
}

func testing_newPeerDiscoveryEnv(ctx context.Context, t testing.TB) *peerDiscoveryEnv {
	return testing_newPeerDiscoveryEnvWithSettings(ctx, t, nil)
}

func testing_newPeerDiscoveryEnvWithSettings(ctx context.Context, t testing.TB, mutateExchangeSettings func(*ExchangeSettings)) *peerDiscoveryEnv {
	return testing_newPeerDiscoveryEnvWithAllSettings(ctx, t, mutateExchangeSettings, nil)
}

func testing_newPeerDiscoveryEnvWithAllSettings(ctx context.Context, t testing.TB, mutateExchangeSettings func(*ExchangeSettings), mutateHandlerSettings func(*ConnectHandlerSettings)) *peerDiscoveryEnv {
	os.Setenv("WARP_SERVICE", "test")
	os.Setenv("WARP_BLOCK", "test")

	const (
		service = "connect"
		block   = "test"
		host    = "host0"
	)

	routes := map[string]string{host: "127.0.0.1"}

	exchangeSettings := DefaultExchangeSettings()
	exchangeSettings.ExchangeResidentTtl = 5 * time.Second
	// Poll-only delivery BASELINE: key-event delivery (default on,
	// PEERSSTREAMS2.md) is pinned off here so these tests keep covering the
	// v2 poll path; the key-event tests opt back in via the settings mutator.
	// Fast ticks so the test's wait windows catch changes.
	exchangeSettings.EnableNetworkPeers = true
	exchangeSettings.KeyEventDelivery.Enabled = false
	exchangeSettings.NetworkPeersPollInterval = 200 * time.Millisecond
	exchangeSettings.StreamHopsPollInterval = 200 * time.Millisecond
	if mutateExchangeSettings != nil {
		mutateExchangeSettings(exchangeSettings)
	}
	exchangeListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("peer discovery exchange listener: %v", err)
	}
	servicePort := exchangeListener.Addr().(*net.TCPAddr).Port
	hostToServicePorts := map[int]int{servicePort: servicePort}
	exchange := NewExchangeWithListeners(
		ctx,
		host,
		service,
		block,
		hostToServicePorts,
		routes,
		exchangeSettings,
		map[int]net.Listener{servicePort: exchangeListener},
	)

	httpListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("peer discovery listener: %v", err)
	}
	port := httpListener.Addr().(*net.TCPAddr).Port
	handlerSettings := DefaultConnectHandlerSettings()
	handlerSettings.ListenH3Port = 0
	handlerSettings.ListenDnsPort = 0
	handlerSettings.EnableProxyProtocol = false
	handlerSettings.TransportTlsSettings.EnableSelfSign = true
	handlerSettings.TransportTlsSettings.DefaultHostName = "127.0.0.1"
	handlerSettings.ConnectionAnnounceTimeout = 0
	handlerSettings.ConnectionAnnounceSettings.EnableNetworkPeers = true
	handlerSettings.ConnectionRateLimitSettings.BurstConnectionCount = 1000
	if mutateHandlerSettings != nil {
		mutateHandlerSettings(handlerSettings)
	}
	h3PacketConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		httpListener.Close()
		t.Fatalf("peer discovery h3 listener: %v", err)
	}
	h3Port := h3PacketConn.LocalAddr().(*net.UDPAddr).Port
	connectHandler := NewConnectHandlerWithPacketConns(
		ctx,
		server.NewId(),
		exchange,
		handlerSettings,
		ConnectHandlerPacketConns{H3: h3PacketConn},
	)

	// NewConnectHandler must derive the announce registration ttl from the
	// exchange resident ttl: disconnect detection relies on the registration
	// expiring at the heartbeat cadence, and an independent knob here caused
	// a 5-minute disconnect-detection delay (found 2026-07-15). Assert the
	// derivation so a reintroduced knob fails fast with an exact message.
	if handlerSettings.ConnectionAnnounceSettings.PeerRegisterTtl != exchangeSettings.ExchangeResidentTtl {
		t.Fatalf("announce PeerRegisterTtl (%s) != ExchangeResidentTtl (%s) — disconnect detection will be delayed by the difference",
			handlerSettings.ConnectionAnnounceSettings.PeerRegisterTtl, exchangeSettings.ExchangeResidentTtl)
	}

	httpRoutes := []*router.Route{
		router.NewRoute("GET", "/status", router.WarpStatus),
		router.NewRoute("GET", "/", connectHandler.Connect),
	}
	httpServer := &http.Server{
		Handler: router.NewRouter(ctx, httpRoutes),
	}
	go server.HandleError1(func() error {
		return httpServer.Serve(httpListener)
	})

	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("peerdiscovery-%s", networkId), userId)
	// fund the network so escrowed contracts (e.g. the companion Stream
	// fallback to a provide-off peer) can settle
	err = model.AddBasicTransferBalance(
		ctx,
		networkId,
		model.ByteCount(1024*1024*1024*1024),
		server.NowUtc(),
		server.NowUtc().Add(365*24*time.Hour),
	)
	connect.AssertEqual(t, err, nil)
	// Mint the session jwt through NewByJwt, never a bare struct literal:
	// AuthNetworkClient derives each by-client jwt from this session jwt
	// (Client() copies CreateTime), and the platform transport auth
	// validates every claim — a zero CreateTime is rejected as "Invalid
	// signed token claims", the transports redial forever, and every test
	// on this env times out waiting for its provide ack (c13-1).
	userSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(
		networkId,
		userId,
		fmt.Sprintf("peerdiscovery-%s", networkId),
		false,
		false,
	))

	return &peerDiscoveryEnv{
		t:           t,
		ctx:         ctx,
		port:        port,
		h3Port:      h3Port,
		exchange:    exchange,
		handler:     connectHandler,
		httpServer:  httpServer,
		networkId:   networkId,
		userId:      userId,
		userSession: userSession,
	}
}

func (self *peerDiscoveryEnv) Close() {
	self.httpServer.Close()
	self.exchange.Close()
	self.handler.Close()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer closeCancel()
	if !self.handler.WaitForIdle(closeCtx) {
		self.t.Errorf("peer discovery handlers did not finish during teardown")
	}
	if !self.exchange.WaitForIdle(closeCtx) {
		self.t.Errorf("peer discovery exchange did not finish during teardown")
	}
}

func (self *peerDiscoveryEnv) authClient(args *model.AuthNetworkClientArgs) (server.Id, string) {
	result, err := model.AuthNetworkClient(args, self.userSession)
	connect.AssertEqual(self.t, err, nil)
	connect.AssertEqual(self.t, result.Error, nil)
	return *result.ClientId, *result.ByClientJwt
}

// Gives the env's network an allowance of `limit` top-level clients, its Embed
// plan row (model.SetNetworkTopLevelClientLimit), for a test that creates or
// registers more clients than the free tier's concurrent client limit. The
// test then sets the plan it needs instead of taking the tier from the
// environment's pro.yml. The allowance is enforced like any plan's limit, at
// client creation and at connection.
func (self *peerDiscoveryEnv) setClientAllowance(limit int) {
	connect.AssertEqual(self.t, model.SetNetworkTopLevelClientLimit(self.ctx, self.networkId, limit), nil)
}

// Keeps same-process clients on the fixture's actual loopback topology. The
// production defaults intentionally gather every interface and query live STUN
// servers, which makes a local P2P test depend on host networking and the WAN.
func newPeerDiscoveryClientSettings() *connect.ClientSettings {
	clientSettings := connect.DefaultClientSettings()
	clientSettings.ControlPingTimeout = time.Second
	clientSettings.WebRtcSettings.IceServerUrls = nil
	// empty IceServerUrls alone would draw from the default STUN pool
	clientSettings.WebRtcSettings.IceServerPoolUrls = nil
	clientSettings.WebRtcSettings.UseLoopbackOnlyIceInterfaces = true
	return clientSettings
}

// newClient creates a connect client with the test controller out-of-band
// control, and control pings that keep its resident alive through the quiet
// phases of a test (an idle resident is canceled after `ExchangeResidentTtl`)
func (self *peerDiscoveryEnv) newClient(clientId server.Id) *connect.Client {
	clientSettings := newPeerDiscoveryClientSettings()
	return connect.NewClient(
		self.ctx,
		connect.Id(clientId),
		Testing_NewControllerOutOfBandControl(self.ctx, clientId, clientSettings.ContractManagerSettings),
		clientSettings,
	)
}

// Pins the fixture boundary that keeps local P2P establishment independent of
// live STUN service and the host's changing tunnel, bridge, and VM interfaces.
func TestPeerDiscoveryClientSettingsConstrainIceToLoopback(t *testing.T) {
	clientSettings := newPeerDiscoveryClientSettings()
	if iceServerUrls := clientSettings.WebRtcSettings.IceServerUrls; len(iceServerUrls) != 0 {
		t.Errorf("peer discovery client has external ICE servers: %v", iceServerUrls)
	}
	if iceServerPoolUrls := clientSettings.WebRtcSettings.IceServerPoolUrls; len(iceServerPoolUrls) != 0 {
		t.Errorf("peer discovery client draws from a STUN pool: %v", iceServerPoolUrls)
	}
	if !clientSettings.WebRtcSettings.UseLoopbackOnlyIceInterfaces {
		t.Error("peer discovery client can gather non-loopback ICE candidates")
	}
}

func (self *peerDiscoveryEnv) newTransport(byClientJwt string, instanceId server.Id, routeManager *connect.RouteManager) *connect.PlatformTransport {
	return self.newTransportWithMode(
		byClientJwt,
		instanceId,
		routeManager,
		connect.TransportModeH1,
	)
}

// A forced mode gives transport-specific integration tests a real H1 or H3
// path without the automatic mode election obscuring which carrier was used.
func (self *peerDiscoveryEnv) newTransportWithMode(
	byClientJwt string,
	instanceId server.Id,
	routeManager *connect.RouteManager,
	mode connect.TransportMode,
) *connect.PlatformTransport {
	auth := &connect.ClientAuth{
		ByJwt:      byClientJwt,
		InstanceId: connect.Id(instanceId),
		AppVersion: "0.0.0",
	}
	settings := connect.DefaultPlatformTransportSettings()
	settings.QuicTlsConfig.InsecureSkipVerify = true
	settings.H3Port = self.h3Port
	settings.DnsPort = 0
	return connect.NewPlatformTransportWithTargetMode(
		self.ctx,
		connect.NewClientStrategyWithDefaults(self.ctx),
		routeManager,
		fmt.Sprintf("ws://127.0.0.1:%d", self.port),
		auth,
		mode,
		settings,
	)
}

// setProvideModes announces the provide modes and waits for the platform's
// committed out-of-band ack, not the in-band delivery-only ack.
func (self *peerDiscoveryEnv) setProvideModes(client *connect.Client, provideModes map[protocol.ProvideMode]bool) {
	provideAck := make(chan error, 1)
	client.ContractManager().SetProvideModesWithReturnTrafficWithOobAckCallback(
		provideModes,
		func(err error) {
			select {
			case provideAck <- err:
			default:
			}
		},
	)
	select {
	case err := <-provideAck:
		connect.AssertEqual(self.t, err, nil)
	case <-time.After(60 * time.Second):
		self.t.Fatal("timeout waiting for provide ack")
	}
}

// waitForPeers waits on the peers monitor until the condition holds
func waitForPeers(ctx context.Context, client *connect.Client, cond func(connected []*connect.NetworkPeer, disconnectedCount int) bool) bool {
	endTime := time.Now().Add(60 * time.Second)
	for {
		notify := client.PeerManager().PeersMonitor().NotifyChannel()
		connected, disconnectedCount := client.NetworkPeers()
		if cond(connected, disconnectedCount) {
			return true
		}
		if endTime.Before(time.Now()) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		case <-time.After(1 * time.Second):
		}
	}
}

func findPeer(connected []*connect.NetworkPeer, clientId server.Id) *connect.NetworkPeer {
	for _, peer := range connected {
		if peer.ClientId == connect.Id(clientId) {
			return peer
		}
	}
	return nil
}

// recordPeerReceives records the `connect.Peer` identity of frames received
// from a source client
func recordPeerReceives(client *connect.Client, sourceClientId server.Id) chan connect.Peer {
	receives := make(chan connect.Peer, 1024)
	client.AddReceiveCallback(func(source connect.TransferPath, frames []*protocol.Frame, peer connect.Peer) {
		if source.SourceId == connect.Id(sourceClientId) {
			for _, frame := range frames {
				if frame.MessageType == protocol.MessageType_TestSimpleMessage {
					select {
					case receives <- peer:
					default:
					}
				}
			}
		}
	})
	return receives
}

func sendSimpleMessage(t testing.TB, from *connect.Client, toClientId server.Id, opts ...any) {
	frame, err := connect.ToFrame(&protocol.SimpleMessage{Content: "hello"}, connect.DefaultProtocolVersion)
	connect.AssertEqual(t, err, nil)
	sent := from.SendWithTimeout(frame, connect.Id(toClientId), func(err error) {}, 60*time.Second, opts...)
	connect.AssertEqual(t, sent, true)
}

// TestExchangePeerDiscovery drives two top-level clients of the same network
// through a real exchange and asserts the peer discovery flow end to end:
//
//   - each client's resident registers it in the network peer registry and
//     announces the peers over the control channel, so each client's
//     PeerManager sees the other peer with its identity metadata
//     (roles, principal, device name/spec)
//   - provide status changes propagate to the peers
//   - messages between network peers settle contracts at ProvideMode_Network
//     carrying the source's roles and principal to the receive callback
//   - the fast peer discovery api returns the peers for network and
//     top-level client sessions
//   - a disconnected client moves to a disconnect marker on the other peer
//
// Requires the test DB env (WARP_ENV=local + postgres/redis/vault), like the
// rest of this package; skipped under -short.
func TestExchangePeerDiscovery(t *testing.T) {
	testExchangePeerDiscovery(t, localDeliveryTestTcp)
}

// The same discovery with each transport delivered in process to its resident,
// and the network peers' messages forwarded in process, in the one exchange.
func TestExchangePeerDiscoveryInProcess(t *testing.T) {
	testExchangePeerDiscovery(t, localDeliveryTestInProcess)
}

func testExchangePeerDiscovery(t *testing.T, delivery localDeliveryTestMode) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnvWithSettings(ctx, t, delivery.apply)
		defer env.Close()
		delivery.requireExchange(t, env.exchange)
		defer delivery.requireLinksSince(t, snapshotLocalLinkCounts(), 2, 1)

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
			DeviceSpec:  "spec a",
			Roles:       []string{"role-a1", "role-a2"},
			Principal:   "principal-a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
			DeviceSpec:  "spec b",
		})

		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		clientB := env.newClient(clientIdB)
		defer clientB.Close()

		receiveB := recordPeerReceives(clientB, clientIdA)

		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		transportB := env.newTransport(byClientJwtB, server.NewId(), clientB.RouteManager())
		defer transportB.Close()

		// announce provide modes (network peers use the network mode)
		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})

		// a sees b connected with provide enabled and identity metadata
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && peerB.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)
		connectedA, disconnectedCountA := clientA.NetworkPeers()
		connect.AssertEqual(t, disconnectedCountA, 0)
		peerB := findPeer(connectedA, clientIdB)
		connect.AssertEqual(t, findPeer(connectedA, clientIdA), nil)
		connect.AssertEqual(t, peerB.DeviceName, "device b")
		connect.AssertEqual(t, peerB.DeviceSpec, "spec b")
		connect.AssertEqual(t, peerB.Principal, "")
		connect.AssertEqual(t, len(peerB.Roles), 0)
		connect.AssertEqual(t, slices.Contains(peerB.ProvideModes, protocol.ProvideMode_Network), true)

		// b sees a connected with its roles and principal
		ok = waitForPeers(ctx, clientB, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerA := findPeer(connected, clientIdA)
			return peerA != nil && peerA.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)
		connectedB, _ := clientB.NetworkPeers()
		peerA := findPeer(connectedB, clientIdA)
		connect.AssertEqual(t, findPeer(connectedB, clientIdB), nil)
		connect.AssertEqual(t, peerA.DeviceName, "device a")
		connect.AssertEqual(t, peerA.DeviceSpec, "spec a")
		connect.AssertEqual(t, peerA.Principal, "principal-a")
		connect.AssertEqual(t, peerA.Roles, []string{"role-a1", "role-a2"})

		// messages between network peers settle at ProvideMode_Network and
		// carry the source's roles and principal from the signed contract
		sendSimpleMessage(t, clientA, clientIdB)
		select {
		case peer := <-receiveB:
			connect.AssertEqual(t, peer.ProvideMode, protocol.ProvideMode_Network)
			connect.AssertEqual(t, peer.Roles, []string{"role-a1", "role-a2"})
			connect.AssertEqual(t, peer.Principal, "principal-a")
		case <-time.After(60 * time.Second):
			t.Fatal("timeout waiting for message from a to b")
		}

		// the fast peer discovery api: a network session sees both peers
		peersResult, err := model.GetNetworkPeersForSession(env.userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, peersResult.Error, nil)
		connect.AssertEqual(t, len(peersResult.Peers), 2)

		// a top-level client session sees the other peer, excluding itself
		byJwtA, err := session.ParseByJwt(ctx, byClientJwtA)
		connect.AssertEqual(t, err, nil)
		clientSessionA := session.Testing_CreateClientSession(ctx, byJwtA)
		peersResult, err = model.GetNetworkPeersForSession(clientSessionA)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, peersResult.Error, nil)
		connect.AssertEqual(t, len(peersResult.Peers), 1)
		connect.AssertEqual(t, peersResult.Peers[0].ClientId, clientIdB)
		connect.AssertEqual(t, peersResult.DisconnectedCount, 0)

		// disconnect b; a sees b move to a disconnect marker
		clientB.Cancel()
		transportB.Close()

		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) == nil && 1 <= disconnectedCount
		})
		if !ok {
			// diagnostic: compare the registry truth to the client view
			eventId, registryPeers := model.GetNetworkPeers(ctx, env.networkId)
			for _, p := range registryPeers {
				t.Logf("registry peer %s disconnect=%v (eventId=%d)", p.ClientId, p.DisconnectTime, eventId)
			}
			connectedA, disconnectedCountA := clientA.NetworkPeers()
			for _, p := range connectedA {
				t.Logf("client a sees connected peer %s", p.ClientId)
			}
			t.Logf("client a sees disconnectedCount=%d", disconnectedCountA)
		}
		connect.AssertEqual(t, ok, true)
	})
}

// TestExchangePeerDiscoveryProvideChanges covers the provide-status paths end
// to end: pause removes the public mode but keeps the network mode (network
// peers never fall back to stream on pause), provide-off drops the network
// mode from the peer list, a provide-off peer can still send under the network
// mode, and traffic to a provide-off peer rides the companion Stream fallback
// without carrying the source's identity.
func TestExchangePeerDiscoveryProvideChanges(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
			Roles:       []string{"role-a"},
			Principal:   "principal-a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
			Roles:       []string{"role-b"},
			Principal:   "principal-b",
		})

		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		clientB := env.newClient(clientIdB)
		defer clientB.Close()

		receiveA := recordPeerReceives(clientA, clientIdB)
		receiveB := recordPeerReceives(clientB, clientIdA)

		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		transportB := env.newTransport(byClientJwtB, server.NewId(), clientB.RouteManager())
		defer transportB.Close()

		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		// b provides public (the sdk superset: public implies network)
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
			protocol.ProvideMode_Public:  true,
		})

		hasMode := func(peer *connect.NetworkPeer, provideMode protocol.ProvideMode) bool {
			return slices.Contains(peer.ProvideModes, provideMode)
		}

		// a sees b providing public and network
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && peerB.ProvideEnabled && hasMode(peerB, protocol.ProvideMode_Public)
		})
		connect.AssertEqual(t, ok, true)

		// pause stops public but keeps network: a sees the public mode drop
		// while provide stays enabled
		clientB.ContractManager().SetProvidePaused(true)

		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && peerB.ProvideEnabled && !hasMode(peerB, protocol.ProvideMode_Public)
		})
		connect.AssertEqual(t, ok, true)

		// traffic to the paused peer stays on the network mode and carries
		// the source's identity
		sendSimpleMessage(t, clientA, clientIdB)
		select {
		case peer := <-receiveB:
			connect.AssertEqual(t, peer.ProvideMode, protocol.ProvideMode_Network)
			connect.AssertEqual(t, peer.Roles, []string{"role-a"})
			connect.AssertEqual(t, peer.Principal, "principal-a")
		case <-time.After(60 * time.Second):
			t.Fatal("timeout waiting for message to paused b")
		}

		// unpause restores public
		clientB.ContractManager().SetProvidePaused(false)
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && hasMode(peerB, protocol.ProvideMode_Public)
		})
		connect.AssertEqual(t, ok, true)

		// provide-off removes the provide keys (stream only remains for
		// return traffic): a sees b with provide disabled
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{})
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && !peerB.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)

		// the provide-off peer can still send: a receives b's traffic under
		// the network mode with b's identity
		sendSimpleMessage(t, clientB, clientIdA)
		select {
		case peer := <-receiveA:
			connect.AssertEqual(t, peer.ProvideMode, protocol.ProvideMode_Network)
			connect.AssertEqual(t, peer.Roles, []string{"role-b"})
			connect.AssertEqual(t, peer.Principal, "principal-b")
		case <-time.After(60 * time.Second):
			t.Fatal("timeout waiting for message from provide-off b")
		}

		// a reply to the provide-off peer rides a companion Stream contract
		// (the return-traffic shape, riding the b -> a origin above; a
		// provide-off peer accepts only reply traffic) and carries no
		// identity
		sendSimpleMessage(t, clientA, clientIdB, connect.CompanionContract())
		select {
		case peer := <-receiveB:
			connect.AssertEqual(t, peer.ProvideMode, protocol.ProvideMode_Stream)
			connect.AssertEqual(t, len(peer.Roles), 0)
			connect.AssertEqual(t, peer.Principal, "")
		case <-time.After(60 * time.Second):
			t.Fatal("timeout waiting for message to provide-off b")
		}
	})
}

// TestExchangePeerDiscoveryResidentReplacement replaces a client's resident
// while it is connected and asserts the peer registry survives: the replaced
// resident's guarded remove must not remove the replacement's registration, so
// the peer stays connected with no disconnect marker. The peer flow keeps
// working through the replacement resident.
func TestExchangePeerDiscoveryResidentReplacement(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
		})

		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		clientB := env.newClient(clientIdB)
		defer clientB.Close()

		instanceIdB := server.NewId()
		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		transportB := env.newTransport(byClientJwtB, instanceIdB, clientB.RouteManager())
		defer transportB.Close()

		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})

		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) != nil
		})
		connect.AssertEqual(t, ok, true)

		// replace b's resident in place
		residentB := model.GetResidentForClient(ctx, clientIdB, 0)
		connect.AssertNotEqual(t, residentB, nil)
		nominated := env.exchange.NominateLocalResident(clientIdB, instanceIdB, &residentB.ResidentId)
		connect.AssertEqual(t, nominated, true)

		// let the replacement settle: the old resident's cleanup runs its
		// guarded remove, which must not remove the replacement registration
		select {
		case <-time.After(3 * time.Second):
		}

		_, peers := model.GetNetworkPeers(ctx, env.networkId)
		foundConnectedB := false
		for _, peer := range peers {
			if peer.ClientId == clientIdB && peer.DisconnectTime == nil {
				foundConnectedB = true
			}
		}
		connect.AssertEqual(t, foundConnectedB, true)

		// a still sees b connected with no disconnect marker
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) != nil && disconnectedCount == 0
		})
		connect.AssertEqual(t, ok, true)

		// the peer flow keeps working through the replacement resident:
		// b (now on the new resident) sees a disconnect
		clientA.Cancel()
		transportA.Close()

		ok = waitForPeers(ctx, clientB, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdA) == nil && 1 <= disconnectedCount
		})
		connect.AssertEqual(t, ok, true)
	})
}

// TestExchangePeerDiscoveryDerivativeClient asserts that derivative clients
// (clients with a source client id) are not network peers: they never appear
// in the peer list, they receive no peer announcements, and the fast peer
// discovery api rejects their sessions.
func TestExchangePeerDiscoveryDerivativeClient(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdD, byClientJwtD := env.authClient(&model.AuthNetworkClientArgs{
			Description:    "derived device",
			SourceClientId: &clientIdA,
		})

		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		clientD := env.newClient(clientIdD)
		defer clientD.Close()

		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		transportD := env.newTransport(byClientJwtD, server.NewId(), clientD.RouteManager())
		defer transportD.Close()

		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		env.setProvideModes(clientD, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})

		// let the residents settle and announce
		select {
		case <-time.After(5 * time.Second):
		}

		// the derivative client is not in the registry and receives no peer
		// announcements
		_, peers := model.GetNetworkPeers(ctx, env.networkId)
		for _, peer := range peers {
			connect.AssertNotEqual(t, peer.ClientId, clientIdD)
		}
		connectedA, _ := clientA.NetworkPeers()
		connect.AssertEqual(t, findPeer(connectedA, clientIdD), nil)
		connectedD, disconnectedCountD := clientD.NetworkPeers()
		connect.AssertEqual(t, len(connectedD), 0)
		connect.AssertEqual(t, disconnectedCountD, 0)

		// the fast peer discovery api rejects a derivative client session
		byJwtD, err := session.ParseByJwt(ctx, byClientJwtD)
		connect.AssertEqual(t, err, nil)
		clientSessionD := session.Testing_CreateClientSession(ctx, byJwtD)
		peersResult, err := model.GetNetworkPeersForSession(clientSessionD)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, peersResult.Error, nil)
	})
}

// TestExchangePeerDiscoveryLargeNetwork registers more peers than one
// `NetworkPeersUpdate` frame carries (the update batch size) and asserts a
// connecting client converges to the complete list through the batched reset
// replay, and then to diffs added after.
func TestExchangePeerDiscoveryLargeNetwork(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		// more peers than one update frame carries
		initialPeerCount := networkPeersUpdateBatchSize + 10
		diffPeerCount := 20
		// every registered peer counts as a connected client of the network,
		// so its plan allows them all and device a
		env.setClientAllowance(initialPeerCount + diffPeerCount + 1)
		registerPeer := func(i int) server.Id {
			clientId := server.NewId()
			model.AddNetworkPeer(
				ctx,
				env.networkId,
				&model.NetworkPeer{
					ClientId:  clientId,
					Principal: fmt.Sprintf("svc-%d", i),
				},
				server.NewId(),
				10*time.Minute,
			)
			return clientId
		}
		peerClientIds := map[server.Id]bool{}
		for i := range initialPeerCount {
			peerClientIds[registerPeer(i)] = true
		}

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()

		// the reset replay batches the complete list
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return len(connected) == initialPeerCount
		})
		connect.AssertEqual(t, ok, true)
		connectedA, _ := clientA.NetworkPeers()
		for _, peer := range connectedA {
			connect.AssertEqual(t, peerClientIds[server.Id(peer.ClientId)], true)
		}

		// diffs after the reset converge too
		for i := range diffPeerCount {
			peerClientIds[registerPeer(initialPeerCount+i)] = true
		}
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return len(connected) == initialPeerCount+diffPeerCount
		})
		connect.AssertEqual(t, ok, true)
	})
}

// TestExchangePeerDiscoveryLateJoinReconnect drives the peers-online label's
// exact lifecycle from the vantage of one settled client: a peer that comes
// online later appears live (no reconnect of the watcher), a peer whose
// transport drops without a clean client teardown (the vpn-off shape) ages
// into a disconnect marker at the registration ttl, and a reconnect of the
// same client clears the marker and restores the peer.
func TestExchangePeerDiscoveryLateJoinReconnect(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
		})

		// a connects and settles alone
		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return len(connected) == 0 && disconnectedCount == 0
		})
		connect.AssertEqual(t, ok, true)
		// hold a settled beat past a's own connect replay, so the appearance
		// below is a live cross-peer diff and not part of a's initial sync
		select {
		case <-time.After(2 * time.Second):
		}

		// b comes online later; a sees it appear without reconnecting
		clientB := env.newClient(clientIdB)
		defer clientB.Close()
		instanceIdB := server.NewId()
		transportB := env.newTransport(byClientJwtB, instanceIdB, clientB.RouteManager())
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && peerB.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)

		// b's transport drops with no clean client teardown: the registration
		// stops refreshing, expires at the resident ttl, and a sees b move to
		// a disconnect marker
		transportB.Close()
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) == nil && 1 <= disconnectedCount
		})
		connect.AssertEqual(t, ok, true)

		// b reconnects on a new transport; a sees b connected again with the
		// marker cleared
		transportB2 := env.newTransport(byClientJwtB, instanceIdB, clientB.RouteManager())
		defer transportB2.Close()
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) != nil && disconnectedCount == 0
		})
		connect.AssertEqual(t, ok, true)
	})
}

// TestExchangePeerDiscoveryNetworkIsolation asserts the peer registry and the
// peer announcements are scoped to the network: clients of another network
// never appear in the peer list or the registry, and a disconnect in one
// network leaves the other network's view untouched.
func TestExchangePeerDiscoveryNetworkIsolation(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		// a second network on the same exchange
		networkId2 := server.NewId()
		userId2 := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId2, fmt.Sprintf("peerdiscovery2-%s", networkId2), userId2)
		// minted, not a literal: derived client jwts must survive the
		// transport's claims validation (see the env setup comment)
		userSession2 := session.Testing_CreateClientSession(ctx, session.NewByJwt(
			networkId2,
			userId2,
			fmt.Sprintf("peerdiscovery2-%s", networkId2),
			false,
			false,
		))
		authClient2 := func(args *model.AuthNetworkClientArgs) (server.Id, string) {
			result, err := model.AuthNetworkClient(args, userSession2)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Error, nil)
			return *result.ClientId, *result.ByClientJwt
		}

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "net1 device a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "net1 device b",
		})
		clientIdX, byClientJwtX := authClient2(&model.AuthNetworkClientArgs{
			Description: "net2 device x",
		})

		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		clientB := env.newClient(clientIdB)
		defer clientB.Close()
		clientX := env.newClient(clientIdX)
		defer clientX.Close()

		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		transportB := env.newTransport(byClientJwtB, server.NewId(), clientB.RouteManager())
		defer transportB.Close()
		transportX := env.newTransport(byClientJwtX, server.NewId(), clientX.RouteManager())
		defer transportX.Close()

		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		env.setProvideModes(clientX, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})

		// net1 converges to exactly its own peer
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) != nil
		})
		connect.AssertEqual(t, ok, true)
		connectedA, _ := clientA.NetworkPeers()
		connect.AssertEqual(t, len(connectedA), 1)
		connect.AssertEqual(t, findPeer(connectedA, clientIdX), nil)

		// net2's client sees no peers, even after the announcements settle
		select {
		case <-time.After(3 * time.Second):
		}
		connectedX, disconnectedCountX := clientX.NetworkPeers()
		connect.AssertEqual(t, len(connectedX), 0)
		connect.AssertEqual(t, disconnectedCountX, 0)

		// the registries are disjoint
		_, peers1 := model.GetNetworkPeers(ctx, env.networkId)
		for _, peer := range peers1 {
			connect.AssertNotEqual(t, peer.ClientId, clientIdX)
		}
		_, peers2 := model.GetNetworkPeers(ctx, networkId2)
		connect.AssertEqual(t, len(peers2), 1)
		connect.AssertEqual(t, peers2[0].ClientId, clientIdX)

		// a disconnect in net1 surfaces there and leaves net2 untouched
		clientB.Cancel()
		transportB.Close()
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) == nil && 1 <= disconnectedCount
		})
		connect.AssertEqual(t, ok, true)
		connectedX, disconnectedCountX = clientX.NetworkPeers()
		connect.AssertEqual(t, len(connectedX), 0)
		connect.AssertEqual(t, disconnectedCountX, 0)
	})
}

// TestExchangePeerDiscoveryKeyEvents runs the peers-online lifecycle with
// key-event delivery enabled (PEERSSTREAMS2.md) and the corrective poll far
// outside the test window — every assertion below can only pass if the
// redis keyspace-notification path delivers: late join appears, a clean
// disconnect markers, and a reconnect clears the marker.
func TestExchangePeerDiscoveryKeyEvents(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		server.Testing_EnableKeyspaceNotifications(ctx)

		env := testing_newPeerDiscoveryEnvWithSettings(ctx, t, func(settings *ExchangeSettings) {
			settings.KeyEventDelivery.Enabled = true
			// far outside the test window: delivery must come from key events
			settings.KeyEventDelivery.CorrectivePollInterval = 10 * time.Minute
			settings.KeyEventDelivery.ResyncSpreadTimeout = 1 * time.Second
		})
		defer env.Close()

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
		})

		// a connects and settles alone
		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return len(connected) == 0 && disconnectedCount == 0
		})
		connect.AssertEqual(t, ok, true)
		// hold a settled beat past a's own connect resync, so the appearance
		// below is a live key-event delta
		select {
		case <-time.After(3 * time.Second):
		}

		// b comes online later; a sees it via the `set` key event
		clientB := env.newClient(clientIdB)
		defer clientB.Close()
		instanceIdB := server.NewId()
		transportB := env.newTransport(byClientJwtB, instanceIdB, clientB.RouteManager())
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && peerB.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)

		// b drops without a clean client teardown; the resident teardown or
		// registration expiry emits the disconnect (`del`/`expired`) and a
		// sees the marker
		transportB.Close()
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) == nil && 1 <= disconnectedCount
		})
		connect.AssertEqual(t, ok, true)

		// b reconnects; the re-registration `set` event restores it and
		// clears the marker
		transportB2 := env.newTransport(byClientJwtB, instanceIdB, clientB.RouteManager())
		defer transportB2.Close()
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return findPeer(connected, clientIdB) != nil && disconnectedCount == 0
		})
		connect.AssertEqual(t, ok, true)
	})
}

// TestExchangePeerDiscoveryKeyEventDropRepair proves the corrective backstop:
// with event GENERATION silenced at redis (the worst drop — nothing is even
// published), a change must still deliver via the corrective poll, and
// re-enabling generation restores live event delivery.
func TestExchangePeerDiscoveryKeyEventDropRepair(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		server.Testing_EnableKeyspaceNotifications(ctx)

		env := testing_newPeerDiscoveryEnvWithSettings(ctx, t, func(settings *ExchangeSettings) {
			settings.KeyEventDelivery.Enabled = true
			// short corrective so the repair lands inside the test window;
			// still far above the event path's latency, so the live-delivery
			// assertions below are meaningful
			settings.KeyEventDelivery.CorrectivePollInterval = 5 * time.Second
			settings.KeyEventDelivery.ResyncSpreadTimeout = 1 * time.Second
		})
		defer env.Close()

		clientIdA, byClientJwtA := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device a",
		})
		clientIdB, byClientJwtB := env.authClient(&model.AuthNetworkClientArgs{
			Description: "device b",
		})

		clientA := env.newClient(clientIdA)
		defer clientA.Close()
		transportA := env.newTransport(byClientJwtA, server.NewId(), clientA.RouteManager())
		defer transportA.Close()
		env.setProvideModes(clientA, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		ok := waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			return len(connected) == 0 && disconnectedCount == 0
		})
		connect.AssertEqual(t, ok, true)

		// silence event generation entirely: the worst possible drop
		server.Testing_SetKeyspaceNotifications(ctx, "")

		// b joins while events are silent; a must still converge via the
		// corrective poll
		clientB := env.newClient(clientIdB)
		defer clientB.Close()
		instanceIdB := server.NewId()
		transportB := env.newTransport(byClientJwtB, instanceIdB, clientB.RouteManager())
		defer transportB.Close()
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
		})
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && peerB.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)

		// restore generation: live delivery works again (b's provide change
		// rewrites the member key -> `set` event -> a sees the mode drop)
		server.Testing_EnableKeyspaceNotifications(ctx)
		env.setProvideModes(clientB, map[protocol.ProvideMode]bool{})
		ok = waitForPeers(ctx, clientA, func(connected []*connect.NetworkPeer, disconnectedCount int) bool {
			peerB := findPeer(connected, clientIdB)
			return peerB != nil && !peerB.ProvideEnabled
		})
		connect.AssertEqual(t, ok, true)
	})
}
