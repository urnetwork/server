package sidecart3

// Server's exchange as a T3 Net's platform (§22.4's in-process exchange, Q-TEST-1): sidecartest.NetPlatform over
// server/connect's exchange, so a T3 row's connect clients run on what production gives them, and a row that passed on
// T2's fake contract issuer and ControlId sink either passes here too or diverges.
//
// What is real: the exchange (NewExchangeWithListeners, server/connect/resident.go:902's in-process form) and its
// ConnectHandler, on loopback listeners of their own whose ports the OS assigns; the h1 platform transport each client
// dials, carrying a by-client jwt that model.AuthNetworkClient mints in a network made for the Net and funded so its
// contracts escrow; and server's controller, which takes each client's provide modes, keys and closes and signs every
// contract between them (controller.ConnectControlFrames), on server's Postgres and Redis.
//
// What differs from production, and why:
//
//   - Out-of-band control reaches the controller in process, as server's own connect tests reach it, rather than over
//     api's control route, which T3 does not host: the route's own auth and http faults are not on this path. A
//     client reads a peer's key from the model in process likewise, not from api's key route.
//   - The handler listens on h1 alone. h3 and the dns carrier need fixed UDP ports and a TLS identity, and the
//     environment's tls.yml is read only to construct the handler, through an empty override when there is none.
//   - Clients gather loopback ICE candidates alone, with no STUN server, and dial no extender, so no T3 client
//     reaches past this host; and the handler takes the burst of every client of every Net from one loopback address.
//   - Time is real: contracts and residents keep server.NowUtc's time, not the Net's fake clock (TEST-M2-07's).
//
// A platform is built at a Net's first client (sidecartest's NetSettings.Platform), so a T3 Net with no clients needs
// no schema; one with clients needs server's migrations applied, which a TestEnv with ApplyDbMigrations gives. Its
// frames pass no exchange of the Net's, so CC2 captures them only where ExchangeSettings.WrapConnect does (§22.7).
// Safe for concurrent use.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	connectserver "github.com/urnetwork/server/connect"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// What server's exchange runs a T3 Net's clients with.
type ExchangeSettings struct {
	// The exchange's own: server's defaults, as production runs it.
	Exchange *connectserver.ExchangeSettings
	// The handler's: server's defaults, with no h3 or dns listener and a burst for one loopback address.
	Handler *connectserver.ConnectHandlerSettings
	// Wraps the connect route, for a capture of what passes on it (sidecartest.PrivacyCapture.WrapExchange). nil: nothing.
	WrapConnect func(handler http.Handler) http.Handler
	// Each client's platform transport: connect's defaults with no dns carrier. Clients run h1 alone.
	Transport *connect.PlatformTransportSettings
	// The strategy every client of one platform dials with: connect's defaults with no extender, which is a host past
	// this one.
	ClientStrategy *connect.ClientStrategySettings
	// The app version a client's auth names.
	AppVersion string
	// How long, in real time, opening a client waits for the controller's ack of its provide modes, after which the
	// client is refused. connect's timers are real (X9), so this bounds a broken platform, not a schedule.
	ProvideAckTimeout time.Duration
	// How long, in real time, opening a client waits for server to hold the client key the client publishes in band,
	// after which the client is refused, and how often it looks meanwhile: nothing acks the publication.
	KeyRegistrationTimeout      time.Duration
	KeyRegistrationPollInterval time.Duration
	// How long, in real time, closing waits for the http server, the handler and the exchange to go idle. One that
	// does not fails the test.
	CloseTimeout time.Duration
	// How long, in real time, a handler's restart may wait for the kernel to let its port bind again, and how often it
	// tries meanwhile (T3SidecarExchange.RestartHandler).
	HandlerRebindTimeout      time.Duration
	HandlerRebindPollInterval time.Duration
	// What the Net's network holds, so its clients' contracts escrow, and for how long from the platform's start.
	NetworkBalanceByteCount model.ByteCount
	NetworkBalanceDuration  time.Duration
	// How many clients the Net's network may have, whatever pro.yml the run's settings hold: a check's clients all stand
	// in one network, and its plan's limit is not what it looks at.
	NetworkClientLimit int
}

func DefaultExchangeSettings() *ExchangeSettings {
	handler := connectserver.DefaultConnectHandlerSettings()
	handler.ListenH3Port = 0
	handler.ListenDnsPort = 0
	// every client of every T3 Net comes from 127.0.0.1, where production's come from many addresses
	handler.ConnectionRateLimitSettings.BurstConnectionCount = 1000
	transport := connect.DefaultPlatformTransportSettings()
	transport.DnsPort = 0
	clientStrategy := connect.DefaultClientStrategySettings()
	clientStrategy.EnableResilient = false
	return &ExchangeSettings{
		Exchange:                    connectserver.DefaultExchangeSettings(),
		Handler:                     handler,
		Transport:                   transport,
		ClientStrategy:              clientStrategy,
		AppVersion:                  "0.0.0",
		ProvideAckTimeout:           60 * time.Second,
		KeyRegistrationTimeout:      60 * time.Second,
		KeyRegistrationPollInterval: 20 * time.Millisecond,
		CloseTimeout:                30 * time.Second,
		HandlerRebindTimeout:        10 * time.Second,
		HandlerRebindPollInterval:   20 * time.Millisecond,
		NetworkBalanceByteCount:     model.ByteCount(1024 * 1024 * 1024 * 1024),
		NetworkBalanceDuration:      24 * time.Hour,
		NetworkClientLimit:          1024,
	}
}

// The exchange's host name in its routes, which map it to loopback.
const exchangeHost = "sidecart3"

// A tls.yml naming no host, for an environment with none: the h1 handler serves no TLS, but its constructor reads
// the file.
var emptyTransportTlsConfig = []byte("allowed_hosts: []\n")

// Server's exchange, its handler and http server, and the network a Net's clients join.
type exchangePlatform struct {
	t        testing.TB
	ctx      context.Context
	cancel   context.CancelFunc
	settings *ExchangeSettings

	exchange       *connectserver.Exchange
	httpPort       int
	platformUrl    string
	clientStrategy *connect.ClientStrategy
	userSession    *session.ClientSession
	// the control and the key reads of its clients that server's code serves in process, which Close waits for
	calls t3Calls

	// the handler and the http server serving it, which RestartHandler replaces
	stateLock  sync.Mutex
	handler    *connectserver.ConnectHandler
	httpServer *server.TestHttpServer
}

// A loopback listener on a port the OS assigns from its ephemeral range, which holds none of the ports a production
// data tunnel could hold; one on such a port is refused all the same.
func listenLoopback(network string) (net.Listener, int, error) {
	listener, err := net.Listen(network, "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if server.Testing_LoopbackTunnelPort(uint16(port)) {
		listener.Close()
		return nil, 0, fmt.Errorf("loopback port %d could be a production data tunnel's", port)
	}
	return listener, port, nil
}

// Starts server's exchange, its handler on an http server, and a funded network, until ctx ends or Close. A failure
// leaves nothing running.
func newExchangePlatform(ctx context.Context, t testing.TB, settings *ExchangeSettings) (platform *exchangePlatform, returnErr error) {
	cancelCtx, cancel := context.WithCancel(ctx)
	closes := []func(){cancel}
	defer func() {
		if recovered := recover(); recovered != nil {
			returnErr = fmt.Errorf("server's exchange did not start: %v", recovered)
		}
		if returnErr != nil {
			for index := len(closes) - 1; 0 <= index; index -= 1 {
				closes[index]()
			}
		}
	}()

	exchangeListener, exchangePort, err := listenLoopback("tcp4")
	if err != nil {
		return nil, err
	}
	exchangeSettings := *settings.Exchange
	exchange := connectserver.NewExchangeWithListeners(
		cancelCtx,
		exchangeHost,
		"connect",
		"sidecart3",
		map[int]int{exchangePort: exchangePort},
		map[string]string{exchangeHost: "127.0.0.1"},
		&exchangeSettings,
		map[int]net.Listener{exchangePort: exchangeListener},
	)
	closes = append(closes, exchange.Close)

	handler := newExchangeHandler(cancelCtx, settings, exchange)
	closes = append(closes, handler.Close)

	httpListener, httpPort, err := listenLoopback("tcp4")
	if err != nil {
		return nil, err
	}
	httpServer := newExchangeHttpServer(cancelCtx, httpListener, settings, handler)
	closes = append(closes, func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), settings.CloseTimeout)
		defer closeCancel()
		httpServer.CloseAndWait(closeCtx)
	})

	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("sidecart3-%s", networkId)
	model.Testing_CreateNetwork(cancelCtx, networkId, networkName, userId)
	now := server.NowUtc()
	if err := model.AddBasicTransferBalance(cancelCtx, networkId, settings.NetworkBalanceByteCount, now, now.Add(settings.NetworkBalanceDuration)); err != nil {
		return nil, err
	}
	if err := model.SetNetworkTopLevelClientLimit(cancelCtx, networkId, settings.NetworkClientLimit); err != nil {
		return nil, err
	}
	// minted through NewByJwt, so each by-client jwt derived from it carries every claim the transport's auth checks
	userSession := session.Testing_CreateClientSession(cancelCtx, session.NewByJwt(networkId, userId, networkName, false, false))
	closes = append(closes, userSession.Cancel)

	clientStrategy := connect.NewClientStrategy(cancelCtx, settings.ClientStrategy)

	return &exchangePlatform{
		t:              t,
		ctx:            cancelCtx,
		cancel:         cancel,
		settings:       settings,
		exchange:       exchange,
		httpPort:       httpPort,
		handler:        handler,
		httpServer:     httpServer,
		platformUrl:    fmt.Sprintf("ws://127.0.0.1:%d", httpPort),
		clientStrategy: clientStrategy,
		userSession:    userSession,
	}, nil
}

// Server's connect handler over exchange, on a copy of settings' handler settings, which the handler writes what it
// derives into. The environment's tls.yml is read only to construct it, through an empty override when there is none.
func newExchangeHandler(ctx context.Context, settings *ExchangeSettings, exchange *connectserver.Exchange) *connectserver.ConnectHandler {
	handlerSettings := *settings.Handler
	if _, err := server.Config.SimpleResource("tls.yml"); err != nil {
		defer server.Config.PushSimpleResource("tls.yml", emptyTransportTlsConfig)()
	}
	return connectserver.NewConnectHandler(ctx, aliveHandlerId(ctx), exchange, &handlerSettings)
}

// A handler that is written down and lives until ctx ends, as the connect service's own is (connect/connect_router.go): a
// search counts a connection only while its handler lives, and the jobs close those of a handler that nobody wrote down.
func aliveHandlerId(ctx context.Context) server.Id {
	handlerId := model.CreateNetworkClientHandler(ctx)
	go server.HandleError(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(model.NetworkClientHandlerHeartbeatTimeout / 2):
			}
			if model.HeartbeatNetworkClientHandler(ctx, handlerId) != nil {
				return
			}
		}
	})
	return handlerId
}

// An http server serving handler's connect route on listener, which it takes.
func newExchangeHttpServer(ctx context.Context, listener net.Listener, settings *ExchangeSettings, handler *connectserver.ConnectHandler) *server.TestHttpServer {
	var routes http.Handler = router.NewRouter(ctx, []*router.Route{
		router.NewRoute("GET", "/", handler.Connect),
	})
	if settings.WrapConnect != nil {
		routes = settings.WrapConnect(routes)
	}
	return server.NewTestHttpServer(ctx, listener, &http.Server{Handler: routes})
}

// Restarts server's connect handler, as a deploy restarts connect's handler: the http server closes, dropping every
// client's transport, and the handler goes idle; a new handler on the same exchange then serves the same port, which
// each client's transport dials again on its own reconnect. The exchange and its residents run on. Answers once the
// new handler serves, within CloseTimeout for the close and HandlerRebindTimeout for the port to bind again, since
// the kernel may still hold it a moment.
func (self *T3SidecarExchange) RestartHandler(ctx context.Context) error {
	return self.platform.restartHandler(ctx)
}

func (self *exchangePlatform) restartHandler(ctx context.Context) error {
	handler, httpServer := func() (*connectserver.ConnectHandler, *server.TestHttpServer) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.handler, self.httpServer
	}()
	closeCtx, closeCancel := context.WithTimeout(ctx, self.settings.CloseTimeout)
	defer closeCancel()
	if err := httpServer.CloseAndWait(closeCtx); err != nil {
		return fmt.Errorf("the exchange's http server did not close: %w", err)
	}
	handler.Close()
	if !handler.WaitForIdle(closeCtx) {
		return errors.New("server's connect handler did not go idle")
	}
	bindCtx, bindCancel := context.WithTimeout(ctx, self.settings.HandlerRebindTimeout)
	defer bindCancel()
	var listener net.Listener
	for {
		var err error
		listener, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", self.httpPort))
		if err == nil {
			break
		}
		select {
		case <-bindCtx.Done():
			return fmt.Errorf("the exchange's port did not bind again: %w (%w)", err, bindCtx.Err())
		case <-time.After(self.settings.HandlerRebindPollInterval):
		}
	}
	nextHandler := newExchangeHandler(self.ctx, self.settings, self.exchange)
	nextHttpServer := newExchangeHttpServer(self.ctx, listener, self.settings, nextHandler)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.handler, self.httpServer = nextHandler, nextHttpServer
	return nil
}

// Out-of-band control as api's control route answers it, in process: each pack goes to server's controller for the
// client, on the platform's context and off the caller's goroutine. Once SendControl returns, the frames and the
// callback are this control's (connect/CODESTYLE.md's out-of-band boundary): a client that closes ends its contracts with
// controls it does not wait for, so the platform's calls count each one until its callback has run.
type controllerOutOfBandControl struct {
	ctx                     context.Context
	clientId                server.Id
	contractManagerSettings *connect.ContractManagerSettings
	// the platform's, which refuses a control once it has closed
	calls *t3Calls
}

func (self *controllerOutOfBandControl) SendControl(frames []*protocol.Frame, callback connect.OobResultFunction) {
	end, refused := self.calls.begin(t3ControlCallName(self.clientId, frames))
	go func() {
		if refused == nil {
			defer end()
		}
		defer func() {
			for _, frame := range frames {
				connect.MessagePoolReturn(frame.MessageBytes)
			}
		}()
		var resultFrames []*protocol.Frame
		err := refused
		// a canceled platform raises out of the db layer at teardown, which HandleError takes: the callback then hears the
		// raise as its error, as api's control route would answer one, since a client counts a control in flight until its
		// callback runs and its close waits for every one (a raise that skipped it left a client that never closed)
		if refused == nil {
			server.HandleError(func() {
				resultFrames, err = controller.ConnectControlFrames(self.ctx, self.clientId, frames, self.contractManagerSettings)
			}, func(raised error) {
				resultFrames = nil
				err = raised
			})
		}
		defer func() {
			for _, frame := range resultFrames {
				connect.MessagePoolReturn(frame.MessageBytes)
			}
		}()
		if callback != nil {
			server.HandleError(func() {
				callback(resultFrames, err)
			})
		}
	}()
}

// What the platform's calls name a client's control: the client and what each frame asks.
func t3ControlCallName(clientId server.Id, frames []*protocol.Frame) string {
	asks := []string{}
	for _, frame := range frames {
		asks = append(asks, frame.MessageType.String())
	}
	return fmt.Sprintf("control of client %s [%s]", clientId, strings.Join(asks, " "))
}

// Opens a Required client in the platform's network: a client id and by-client jwt from model.AuthNetworkClient, the
// controller as its out-of-band control, and an h1 platform transport to the handler. Answers once the controller has
// taken its provide modes and server holds its key, so a peer's contract to it can be signed and carries that key.
func (self *exchangePlatform) OpenClient(ctx context.Context, name string, settings *connect.ClientSettings) (platformClient *sidecartest.NetPlatformClient, returnErr error) {
	defer func() {
		// the model raises a database failure
		if recovered := recover(); recovered != nil {
			returnErr = fmt.Errorf("server refused client %q: %v", name, recovered)
		}
	}()
	result, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{
		Description: name,
		DeviceSpec:  "sidecart3",
	}, self.userSession)
	if err != nil {
		return nil, err
	}
	if result.Error != nil {
		return nil, fmt.Errorf("server refused client %q: %+v", name, *result.Error)
	}
	opened, err := self.openClientAs(ctx, ctx, name, settings, *result.ClientId, *result.ByClientJwt)
	if err != nil {
		return nil, err
	}
	return &sidecartest.NetPlatformClient{
		ClientId: connect.Id(opened.clientId),
		Client:   opened.client,
		Close:    opened.close,
	}, nil
}

// One client open on server's exchange: its client, the auth its transports present, and the transport that carries
// it now, nil while a partition holds it off the exchange (Partition). Safe for concurrent use.
type exchangeClient struct {
	platform *exchangePlatform
	ctx      context.Context
	name     string
	clientId server.Id
	client   *connect.Client
	auth     *connect.ClientAuth

	stateLock sync.Mutex
	transport *connect.PlatformTransport
	closed    bool
}

// A new h1 platform transport carrying the client to the handler, with its auth.
func (self *exchangeClient) newTransport() *connect.PlatformTransport {
	return connect.NewPlatformTransportWithTargetMode(
		self.ctx,
		self.platform.clientStrategy,
		self.client.RouteManager(),
		self.platform.platformUrl,
		self.auth,
		connect.TransportModeH1,
		self.platform.settings.Transport,
	)
}

// Ends the client's transport, if it has one, and the client. Safe to call again.
func (self *exchangeClient) close() {
	var transport *connect.PlatformTransport
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return
		}
		self.closed = true
		transport = self.transport
		self.transport = nil
	}()
	self.client.Cancel()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), self.platform.settings.CloseTimeout)
	defer closeCancel()
	if transport != nil {
		if err := transport.CloseAndWait(closeCtx); err != nil {
			self.platform.t.Errorf("client %q's transport did not close within %s: %v", self.name, self.platform.settings.CloseTimeout, err)
		}
	}
	if err := self.client.CloseAndWait(closeCtx); err != nil {
		self.platform.t.Errorf("client %q did not close within %s: %v", self.name, self.platform.settings.CloseTimeout, err)
	}
}

// Takes the client off the exchange, as a server that stops relaying its frames does: its transport ends, so nothing
// it sends reaches a peer and nothing a peer sends reaches it, while its out-of-band control, which the controller
// answers in process, goes on. Partitioned false brings it back on a new transport and answers once that connects,
// within settings.ProvideAckTimeout in real time.
func (self *exchangeClient) partition(ctx context.Context, partitioned bool) error {
	if partitioned {
		var transport *connect.PlatformTransport
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			transport = self.transport
			self.transport = nil
		}()
		if transport == nil {
			return nil
		}
		closeCtx, closeCancel := context.WithTimeout(ctx, self.platform.settings.CloseTimeout)
		defer closeCancel()
		return transport.CloseAndWait(closeCtx)
	}
	var transport *connect.PlatformTransport
	err := func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return fmt.Errorf("client %q is closed", self.name)
		}
		if self.transport == nil {
			self.transport = self.newTransport()
		}
		transport = self.transport
		return nil
	}()
	if err != nil {
		return err
	}
	timeout := time.After(self.platform.settings.ProvideAckTimeout)
	for {
		// armed before the read, as ConnectedNotify asks
		connected := transport.ConnectedNotify()
		if transport.IsConnected() {
			return nil
		}
		select {
		case <-connected:
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("client %q did not connect again within %s", self.name, self.platform.settings.ProvideAckTimeout)
		}
	}
}

// The key server holds for a peer, which a device's client reads from api's /key route
// (connect.NewOperatorClientSettings) and a T3 client in process. A session asks for it while no contract has carried
// the peer's key, so a client that calls a peer before the peer has published its key verifies it once it has.
func (self *exchangePlatform) peerClientPublicKeyFetcher(peerId connect.Id) func(ctx context.Context) ([]byte, error) {
	return func(ctx context.Context) (publicKey []byte, err error) {
		end, err := self.calls.begin(fmt.Sprintf("the key of client %s", peerId))
		if err != nil {
			return nil, err
		}
		defer end()
		// the model raises a database failure
		server.HandleError(func() {
			publicKey, err = model.GetClientPublicKey(ctx, server.Id(peerId))
		}, func(raised error) {
			publicKey, err = nil, raised
		})
		return publicKey, err
	}
}

// settings with the reader of a peer's key every client of the platform has, a sidecar's included, unless they name
// their own.
func (self *exchangePlatform) readingPeerKeys(settings *connect.EncryptionSettings) *connect.EncryptionSettings {
	if settings == nil || settings.NewPeerClientPublicKeyFetcher != nil {
		return settings
	}
	reading := *settings
	reading.NewPeerClientPublicKeyFetcher = self.peerClientPublicKeyFetcher
	return &reading
}

// Opens a Required client as clientId, whose by-client jwt is byClientJwt, until clientCtx ends: the controller as its
// out-of-band control and an h1 platform transport to the handler, answering once the controller has taken its provide
// modes and server holds its key, so a peer's contract to it can be signed and carries that key. ctx bounds only the
// waits. A failure leaves nothing running.
func (self *exchangePlatform) openClientAs(clientCtx context.Context, ctx context.Context, name string, settings *connect.ClientSettings, clientId server.Id, byClientJwt string) (opened *exchangeClient, returnErr error) {
	defer func() {
		// the model raises a database failure
		if recovered := recover(); recovered != nil {
			if opened != nil {
				opened.close()
				opened = nil
			}
			returnErr = fmt.Errorf("server refused client %q: %v", name, recovered)
		}
	}()

	// loopback candidates alone and no STUN server: a T3 client reaches nothing past this host
	clientSettings := *settings
	webRtcSettings := *settings.WebRtcSettings
	webRtcSettings.IceServerUrls = nil
	webRtcSettings.IceServerPoolUrls = nil
	webRtcSettings.UseLoopbackOnlyIceInterfaces = true
	clientSettings.WebRtcSettings = &webRtcSettings
	clientSettings.EncryptionSettings = self.readingPeerKeys(settings.EncryptionSettings)

	client := connect.NewClient(
		clientCtx,
		connect.Id(clientId),
		&controllerOutOfBandControl{
			ctx:                     self.ctx,
			clientId:                clientId,
			contractManagerSettings: clientSettings.ContractManagerSettings,
			calls:                   &self.calls,
		},
		&clientSettings,
	)
	opened = &exchangeClient{
		platform: self,
		ctx:      clientCtx,
		name:     name,
		clientId: clientId,
		client:   client,
		auth: &connect.ClientAuth{
			ByJwt:      byClientJwt,
			InstanceId: connect.NewId(),
			AppVersion: self.settings.AppVersion,
		},
	}
	opened.transport = opened.newTransport()
	fail := func(err error) (*exchangeClient, error) {
		opened.close()
		opened = nil
		return nil, err
	}

	provideAck := make(chan error, 1)
	client.ContractManager().SetProvideModesWithReturnTrafficWithOobAckCallback(
		map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true},
		func(err error) {
			select {
			case provideAck <- err:
			default:
			}
		},
	)
	select {
	case err := <-provideAck:
		if err != nil {
			return fail(fmt.Errorf("the controller refused client %q's provide modes: %w", name, err))
		}
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-time.After(self.settings.ProvideAckTimeout):
		return fail(fmt.Errorf("no ack of client %q's provide modes within %s", name, self.settings.ProvideAckTimeout))
	}

	// The controller seals into a contract the key server holds for its destination, and a client learns its peer's
	// key from its own contract to that peer. A contract signed before the key arrives carries none, and the client's
	// session to the peer then waits until its own read of the key finds it (peerClientPublicKeyFetcher). So the client
	// is open once server holds the key it publishes in band, which nothing acks.
	publicKey := client.ClientKeyManager().PublicKey()
	keyRegistered := func() bool {
		heldKey, err := model.GetClientPublicKey(self.ctx, clientId)
		return err == nil && bytes.Equal(heldKey, publicKey)
	}
	keyRegistrationTimeout := time.After(self.settings.KeyRegistrationTimeout)
	for !keyRegistered() {
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-keyRegistrationTimeout:
			return fail(fmt.Errorf("server held no key for client %q within %s", name, self.settings.KeyRegistrationTimeout))
		case <-time.After(self.settings.KeyRegistrationPollInterval):
		}
	}
	return opened, nil
}

// Waits for what the clients still asked of server as they closed, closes the http server, the handler and the exchange,
// and fails the test with any that does not go idle within CloseTimeout. The Net has closed every client first.
func (self *exchangePlatform) Close() {
	closeCtx, closeCancel := context.WithTimeout(context.Background(), self.settings.CloseTimeout)
	defer closeCancel()
	if err := self.calls.close(closeCtx); err != nil {
		self.t.Errorf("the exchange's clients left server at work past %s: %v", self.settings.CloseTimeout, err)
	}
	handler, httpServer := func() (*connectserver.ConnectHandler, *server.TestHttpServer) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.handler, self.httpServer
	}()
	if err := httpServer.CloseAndWait(closeCtx); err != nil {
		self.t.Errorf("the exchange's http server did not close within %s: %v", self.settings.CloseTimeout, err)
	}
	self.exchange.Close()
	handler.Close()
	if !handler.WaitForIdle(closeCtx) {
		self.t.Errorf("server's connect handler did not go idle within %s", self.settings.CloseTimeout)
	}
	if !self.exchange.WaitForIdle(closeCtx) {
		self.t.Errorf("server's exchange did not go idle within %s", self.settings.CloseTimeout)
	}
	self.clientStrategy.Close()
	self.userSession.Cancel()
	self.cancel()
}
