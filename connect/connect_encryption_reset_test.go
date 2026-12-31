package connect

// Two clients whose encryption session ends on one side alone, over the connect server and with the platform's contracts.
// connect holds the same recovery between two clients on a wire of the test's own (transfer_encrypt_test.go,
// transfer_encrypt_recovery_test.go). Here the control messages of a new handshake need a contract and a resident like any
// other message.
//
// Both clients run EncryptionModeRequired, so a message that arrives was opened under a session.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// What bounds the fixture. None of these passes in a green run: each wait is for what it names.
type encryptionResetSettings struct {
	// how long a wait may last
	ProgressTimeout time.Duration
	// how long the session and the sequences last of a side that keeps them
	KeepTimeout time.Duration
	// how many messages each burst has
	BurstCount int
}

func defaultEncryptionResetSettings() *encryptionResetSettings {
	return &encryptionResetSettings{
		ProgressTimeout: 60 * time.Second,
		KeepTimeout:     900 * time.Second,
		BurstCount:      8,
	}
}

// One side of the pair.
type encryptionResetSide struct {
	clientId  server.Id
	client    *connect.Client
	transport *connect.PlatformTransport
	// the messages that arrived, each with whether the client had a sealed session with its peer
	received chan *encryptionResetMessage
}

type encryptionResetMessage struct {
	content string
	sealed  bool
}

// The client's encryption state with the peer, nil where it has no session with it.
func (self *encryptionResetSide) state(peer *encryptionResetSide) *connect.PeerEncryptionState {
	for _, state := range self.client.EncryptionSessionManager().PeerEncryptionStates() {
		if state.PeerId == connect.Id(peer.clientId) {
			return state
		}
	}
	return nil
}

// Two clients of two networks, each on a host of its own: a, whose sequences and session end while idle when forgets is a,
// and b, whose end when it is b. The other side keeps its own.
type encryptionResetPair struct {
	settings *encryptionResetSettings
	a        *encryptionResetSide
	b        *encryptionResetSide
}

func newEncryptionResetPair(t testing.TB, ctx context.Context, settings *encryptionResetSettings, forgets string) *encryptionResetPair {
	t.Helper()
	pair := &encryptionResetPair{
		settings: settings,
		a:        &encryptionResetSide{clientId: server.NewId(), received: make(chan *encryptionResetMessage, 1024)},
		b:        &encryptionResetSide{clientId: server.NewId(), received: make(chan *encryptionResetMessage, 1024)},
	}
	for _, each := range []struct {
		name string
		self *encryptionResetSide
		peer *encryptionResetSide
	}{{name: "a", self: pair.a, peer: pair.b}, {name: "b", self: pair.b, peer: pair.a}} {
		url := newEncryptionResetHost(t, ctx, each.name)
		peer := each.peer
		clientSettings := connect.DefaultClientSettings()
		clientSettings.WebRtcSettings.IceServerUrls = nil
		clientSettings.WebRtcSettings.IceServerPoolUrls = nil
		clientSettings.WebRtcSettings.UseLoopbackOnlyIceInterfaces = true
		clientSettings.ContractManagerSettings = connect.DefaultContractManagerSettingsNoNetworkEvents()
		clientSettings.EncryptionSettings.Mode = connect.EncryptionModeRequired
		// as a sidecar has it: what waits for a peer that lost its session goes out under the next one. By connect's
		// default it ends with an error, and the next send starts anew
		clientSettings.EncryptionSettings.KeepBacklogOnPeerSessionLoss = true
		clientSettings.EncryptionSettings.EncryptionControlUseCompanion = false
		// what waits is sealed again for a peer that lost its session, as the sidecar's channel has it, and doesn't end with an error
		clientSettings.EncryptionSettings.KeepBacklogOnPeerSessionLoss = true
		// a send sequence that idles out between two identity proofs starts a new handshake, so the proofs end early
		// (requireTestConnectClientRests)
		clientSettings.EncryptionSettings.TlsTimeout = settings.ProgressTimeout
		clientSettings.EncryptionSettings.IdentityProofResendInterval = 0
		clientSettings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(connect.Id) func(context.Context) ([]byte, error) {
			return func(context.Context) ([]byte, error) {
				return peer.client.ClientKeyManager().PublicKey(), nil
			}
		}
		idleTimeout, sessionIdleTimeout := settings.KeepTimeout, settings.KeepTimeout
		if each.name == forgets {
			idleTimeout, sessionIdleTimeout = 1*time.Second, 0
		}
		clientSettings.SendBufferSettings.IdleTimeout = idleTimeout
		clientSettings.ReceiveBufferSettings.IdleTimeout = idleTimeout
		clientSettings.EncryptionSettings.IdleTimeout = sessionIdleTimeout
		requireTestConnectClientRests(t, clientSettings)
		each.self.client = connect.NewClient(
			ctx,
			connect.Id(each.self.clientId),
			Testing_NewControllerOutOfBandControl(ctx, each.self.clientId, clientSettings.ContractManagerSettings),
			clientSettings,
		)
		side := each.self
		side.client.AddReceiveCallback(func(source connect.TransferPath, frames []*protocol.Frame, _ connect.Peer) {
			if source.SourceId != connect.Id(peer.clientId) {
				return
			}
			for _, frame := range frames {
				message, err := connect.FromFrame(frame)
				if err != nil {
					t.Errorf("client %s reads a frame: %v", each.name, err)
					continue
				}
				if simpleMessage, ok := message.(*protocol.SimpleMessage); ok {
					state := side.state(peer)
					side.received <- &encryptionResetMessage{content: simpleMessage.Content, sealed: state != nil && state.Sealed}
				}
			}
		})
		pair.connect(t, ctx, each.name, side, url)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), settings.ProgressTimeout)
		defer cancel()
		for _, side := range []*encryptionResetSide{pair.a, pair.b} {
			if err := side.client.CloseAndWait(closeCtx); err != nil {
				t.Errorf("join a client: %v", err)
			}
			if err := closeTestConnectPlatformTransports(closeCtx, []*connect.PlatformTransport{side.transport}); err != nil {
				t.Errorf("join a client's transport: %v", err)
			}
		}
	})
	return pair
}

// A host of the connect service with an exchange of its own, and its url.
func newEncryptionResetHost(t testing.TB, ctx context.Context, name string) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	exchangeListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	exchangePort := exchangeListener.Addr().(*net.TCPAddr).Port
	exchangeSettings := DefaultExchangeSettings()
	exchangeSettings.ForwardEnforceActiveContracts = true
	exchange := NewExchangeWithListeners(
		ctx,
		name,
		"connect",
		"test",
		map[int]int{exchangePort: exchangePort},
		map[string]string{"a": "127.0.0.1", "b": "127.0.0.1"},
		exchangeSettings,
		map[int]net.Listener{exchangePort: exchangeListener},
	)
	handlerSettings := DefaultConnectHandlerSettings()
	handlerSettings.ListenH3Port = 0
	handlerSettings.ListenDnsPort = 0
	handlerSettings.EnableProxyProtocol = false
	handlerSettings.TransportTlsSettings.EnableSelfSign = true
	handlerSettings.TransportTlsSettings.DefaultHostName = "127.0.0.1"
	// the self-signed test identity, not the environment's tls.yml, which a test host need not have
	handlerSettings.transportTlsLoader = func(tlsSettings *server.TransportTlsSettings) (*server.TransportTls, error) {
		return server.NewTransportTls(map[string]bool{}, tlsSettings), nil
	}
	handlerSettings.ConnectionAnnounceTimeout = 0
	connectHandler := NewConnectHandler(ctx, server.NewId(), exchange, handlerSettings)
	httpServer := &http.Server{Handler: router.NewRouter(ctx, []*router.Route{router.NewRoute("GET", "/", connectHandler.Connect)})}
	go httpServer.Serve(listener)
	t.Cleanup(func() {
		httpServer.Close()
		connectHandler.Close()
		exchange.Close()
	})
	return fmt.Sprintf("ws://%s", listener.Addr())
}

// Puts a side on its host as a device of a network with a balance, which provides to all.
func (self *encryptionResetPair) connect(t testing.TB, ctx context.Context, name string, side *encryptionResetSide, url string) {
	t.Helper()
	networkId, userId, deviceId := server.NewId(), server.NewId(), server.NewId()
	networkName := "encryptionreset" + name
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	model.Testing_CreateDevice(ctx, networkId, deviceId, side.clientId, name, name)
	balanceCode, err := model.CreateBalanceCode(ctx, 1024*1024*1024*1024, 365*24*time.Hour, 0, "encryption-reset-"+name, "", "")
	if err != nil {
		t.Fatal(err)
	}
	redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{Secret: balanceCode.Secret, NetworkId: networkId}, ctx)
	if err != nil || redeemed.Error != nil {
		t.Fatalf("client %s's balance: %+v, %v", name, redeemed, err)
	}
	transportSettings := connect.DefaultPlatformTransportSettings()
	transportSettings.PlatformTransportBudget = newTestConnectPlatformBudget()
	side.transport = connect.NewPlatformTransportWithTargetMode(
		ctx,
		connect.NewClientStrategyWithDefaults(ctx),
		side.client.RouteManager(),
		url,
		&connect.ClientAuth{
			ByJwt:      session.NewByJwt(networkId, userId, networkName, false, false).Client(deviceId, side.clientId).Testing_Sign(),
			InstanceId: connect.Id(server.NewId()),
			AppVersion: "0.0.0",
		},
		connect.TransportModeH1,
		transportSettings,
	)
	if err := waitForTestConnectPlatformTransport(ctx, []*connect.PlatformTransport{side.transport}, self.settings.ProgressTimeout); err != nil {
		t.Fatalf("client %s's transport: %v", name, err)
	}
	if err := waitForTestConnectProvideModes(ctx, self.settings.ProgressTimeout, func(ackCallback func(error)) {
		side.client.ContractManager().SetProvideModesWithAckCallback(map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
			protocol.ProvideMode_Public:  true,
		}, ackCallback)
	}); err != nil {
		t.Fatalf("client %s's provide modes: %v", name, err)
	}
}

// Sends a burst from a to b, and wants each message there once and in order, opened under a session that b holds, and
// acknowledged.
func (self *encryptionResetPair) burst(t testing.TB, name string) {
	t.Helper()
	acks := make(chan error, self.settings.BurstCount)
	for i := range self.settings.BurstCount {
		frame, err := connect.ToFrame(&protocol.SimpleMessage{Content: fmt.Sprintf("%s-%d", name, i)}, connect.DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		if !TestingSendConnectFrame(self.a.client, frame, connect.Id(self.b.clientId), func(err error) { acks <- err }) {
			t.Fatalf("%s-%d was not sent", name, i)
		}
	}
	for i := range self.settings.BurstCount {
		select {
		case message := <-self.b.received:
			if want := fmt.Sprintf("%s-%d", name, i); message.content != want || !message.sealed {
				t.Fatalf("b has %q, under a sealed session: %t, want %q", message.content, message.sealed, want)
			}
		case <-time.After(self.settings.ProgressTimeout):
			t.Fatalf("%s-%d did not arrive; a's state %+v, b's %+v", name, i, self.a.state(self.b), self.b.state(self.a))
		}
	}
	for i := range self.settings.BurstCount {
		select {
		case err := <-acks:
			if err != nil {
				t.Fatalf("an acknowledgement of %s: %v", name, err)
			}
		case <-time.After(self.settings.ProgressTimeout):
			t.Fatalf("%s: %d acknowledgements of %d", name, i, self.settings.BurstCount)
		}
	}
	select {
	case message := <-self.b.received:
		t.Fatalf("b has %q after the whole of %s", message.content, name)
	default:
	}
}

// Waits until one side has no sequence to the other and no session with it, while the other side still holds a sealed one.
func (self *encryptionResetPair) forget(t testing.TB, ctx context.Context, forgets *encryptionResetSide, keeps *encryptionResetSide) {
	t.Helper()
	if err := TestingWaitForConnectCondition(ctx, self.settings.ProgressTimeout, 10*time.Millisecond, func(context.Context) (bool, string) {
		sequenceCount := forgets.client.DestinationSendStats(connect.Id(keeps.clientId)).SequenceCount
		state := forgets.state(keeps)
		return sequenceCount == 0 && state == nil, fmt.Sprintf("%d sequences, state %+v", sequenceCount, state)
	}); err != nil {
		t.Fatalf("one side's session does not end: %v", err)
	}
	if state := keeps.state(forgets); state == nil || !state.Sealed {
		t.Fatalf("the other side's session ended too: %+v", state)
	}
}

// A sender whose sequence and session ended while idle starts a new handshake with its next message. The receiver still
// holds the session of the first one, takes the new ClientHello in its place, and every message arrives.
func TestEncryptionHandshakeResetOnResume(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pair := newEncryptionResetPair(t, ctx, defaultEncryptionResetSettings(), "a")
		pair.burst(t, "before")
		pair.forget(t, ctx, pair.a, pair.b)
		pair.burst(t, "after")
	})
}

// A receiver whose session ended while idle can't open what the sender still seals under it. It delivers none of it and
// says so, and the sender, which keeps what waits (KeepBacklogOnPeerSessionLoss), starts a new handshake and seals the same
// messages again (connect's audit/EVIDENCE.md, section 3.9), so each arrives once, under a session that the receiver holds.
func TestEncryptionReceiverThatForgotIsSealedToAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pair := newEncryptionResetPair(t, ctx, defaultEncryptionResetSettings(), "b")
		pair.burst(t, "before")
		pair.forget(t, ctx, pair.b, pair.a)
		pair.burst(t, "after")
	})
}
