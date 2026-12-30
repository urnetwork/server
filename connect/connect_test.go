package connect

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"encoding/hex"
	mathrand "math/rand/v2"
	"runtime"

	"maps"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// note large nack objects can be excessively dropped
// due to the arbitrary order of receipt
// the nack object must align with the contract it was sent under
// see the notes on how contracts work for acks in connect/transfer

// new instance testing
// this tests that the sender/receiver can reconnect with a different instance
// e.g. logout and login

// -----------------------------------------------------------------------
// Encrypted-sequence variants.
//
// The matrix above mirrored with `enableEncryption: true`, exercising the
// SendSequence <-> ReceiveSequence TLS session end-to-end through the server.
// -----------------------------------------------------------------------

// -----------------------------------------------------------------------
// Encrypted-sequence variants with EncryptAllowUnwrappedFallback=true.
//
// Same matrix as the Encrypted tests, but the sender falls back to plaintext
// if the TLS handshake fails. The handshake still completes under test, so
// these mirror the strict variants; they also exercise SendSequence's
// parallel-handshake path (app packs flow during the handshake rather than
// gating on session readiness).
// -----------------------------------------------------------------------

const (
	contractTestNone      int = 0
	contractTestSymmetric     = 1
	// the normal client-provider relationship
	contractTestAsymmetric = 2
)

type testConnectConfig struct {
	enableH1Plus bool
	// expectH1WebSocket verifies the negotiated client carrier while the
	// fixture transports are live. It is used to pin the opted-out H1 path to
	// ordinary RFC WebSocket rather than merely observing delivery.
	expectH1WebSocket     bool
	oldH1Provider         bool
	enableChaos           bool
	enableTransportReform bool
	enableNack            bool
	enableNewInstance     bool
	transportMode         connect.TransportMode
	forceStream           bool
	// enableEncryption turns on the per-peer encryption session for both
	// clients (set symmetrically: both sides need Encrypt=true to handshake).
	// During the handshake (cipher nil) traffic is plaintext, then outer-wrapped.
	enableEncryption bool
	// allowFallback selects the end-to-end encryption mode when
	// enableEncryption is set: true runs EncryptionModeOpportunistic (seal
	// when established, plaintext otherwise — the historical behavior), false
	// runs EncryptionModeRequired (fail-closed: application data never
	// plaintext; the entry gate holds sends until the cipher establishes).
	// The ...EncryptedAllowFallback test battery sets true; the base
	// ...Encrypted tests exercise Required.
	allowFallback bool
	// enableExtender routes every client connection through an in-process
	// extender instead of letting the client dial the operator directly.
	//
	// The direct strategies are turned OFF when this is set. That is the
	// whole point: with them on, the client reaches the operator directly and
	// the variant passes without an extender ever carrying a byte.
	//
	// The extender relays to the operator over TCP (see forwardNetwork in
	// connect/extender), so the operator hop is always the h1 websocket. What
	// transportMode selects here is the carrier of the CLIENT-to-extender hop:
	// tcptls for h1/auto, quic for h3, dns for the h3 dns modes. That is the
	// production shape -- a client that cannot reach the operator directly
	// reaches an extender over whichever carrier gets through, and the
	// extender speaks plain TCP onward.
	enableExtender bool
	// caseTimeout bounds the whole case. Zero means the battery default.
	//
	// Without a ceiling the only bounds are the internal progress timeouts,
	// so a case that wedges somewhere they do not cover runs until the
	// package deadline and takes every case after it with it.
	caseTimeout time.Duration
	// localDelivery is how every exchange delivers to a resident of its own
	// (resident_local_delivery_mode_test.go). The zero value is the exchange
	// socket path; connectgen's InProcess cases attach transports and
	// forwards whose resident shares their exchange in memory. Clients pick
	// among ten exchanges at random, so a case exercises in-process links
	// only when a pair lands on one exchange; the log line says whether it
	// did.
	localDelivery localDeliveryTestMode
}

// Cancel every carrier first, then join the whole group so H3 reservations and
// route publications are gone before a replacement group is constructed.
func closeTestConnectPlatformTransports(
	ctx context.Context,
	transports []*connect.PlatformTransport,
) error {
	for _, transport := range transports {
		transport.Close()
	}
	for i, transport := range transports {
		if err := transport.CloseAndWait(ctx); err != nil {
			return fmt.Errorf("join platform transport %d: %w", i, err)
		}
	}
	return nil
}

// Wait until one member of a replacement group has published live routes.
// H3's shared memory budget intentionally permits some peers to remain queued.
func waitForTestConnectPlatformTransport(
	ctx context.Context,
	transports []*connect.PlatformTransport,
	timeout time.Duration,
) error {
	return TestingWaitForConnectCondition(ctx, timeout, 10*time.Millisecond, func(context.Context) (bool, string) {
		for _, transport := range transports {
			if transport.IsConnected() {
				return true, "platform transport connected"
			}
		}
		return false, "no platform transport connected"
	})
}

// Waits until the platform has stored a provide key of the client for provideMode.
// The client's ack says that its resident received the keys, and they are stored
// after it. Every contract toward the client is refused until then, so a test that
// went on without them would stall later, with nothing that says why. Reads
// postgres, since a read through the mirror would also fill it. Prints how long the
// keys took from sendTime on, since a wait hides a platform that stores them slowly.
func waitForTestConnectProvide(
	ctx context.Context,
	clientId server.Id,
	provideMode model.ProvideMode,
	ack <-chan struct{},
	sendTime time.Time,
	timeout time.Duration,
) error {
	endTime := sendTime.Add(timeout)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ack:
	case <-time.After(time.Until(endTime)):
		return fmt.Errorf("the provide keys of client %s have no ack after %s", clientId, timeout)
	}
	ackDuration := time.Since(sendTime)
	err := TestingWaitForConnectCondition(ctx, time.Until(endTime), 10*time.Millisecond, func(context.Context) (bool, string) {
		stored := false
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (SELECT 1 FROM provide_key WHERE client_id = $1 AND provide_mode = $2)`,
				clientId,
				provideMode,
			).Scan(&stored))
		})
		return stored, fmt.Sprintf("the provide keys of client %s are received and not stored", clientId)
	})
	if err != nil {
		return err
	}
	fmt.Printf("[provide]the keys of client %s: ack after %dms, stored after %dms\n",
		clientId, ackDuration.Milliseconds(), time.Since(sendTime).Milliseconds())
	return nil
}

// Give each logical client the production carrier capacity of the separate
// device process it represents while preserving contention among its routes.
func newTestConnectPlatformBudget() *connect.PlatformTransportBudget {
	defaults := connect.DefaultPlatformTransportBudget().Stats()
	return connect.NewPlatformTransportBudget(
		defaults.TotalByteCount,
		defaults.MaxTransportCount,
	)
}

// Prove simulated devices cannot starve each other's carrier working set while
// each device still keeps the production-sized admission ceiling.
func TestConnectFixturePlatformBudgetsAreIndependent(t *testing.T) {
	budgetA := newTestConnectPlatformBudget()
	budgetB := newTestConnectPlatformBudget()
	if budgetA == budgetB {
		t.Fatal("logical clients shared one platform transport budget")
	}
	settings := connect.DefaultPlatformTransportSettings()
	for name, budget := range map[string]*connect.PlatformTransportBudget{
		"client A": budgetA,
		"client B": budgetB,
	} {
		stats := budget.Stats()
		if stats.TotalByteCount < settings.H3BudgetByteCount {
			t.Errorf("%s platform budget=%d, below one H3 working set=%d", name, stats.TotalByteCount, settings.H3BudgetByteCount)
		}
	}
}

// The DATAGRAMs a resident transport of testConnect holds while its worker is
// busy, as many as quic-go holds on a client.
const testConnectDatagramQueueCount = 32

// testConnectDatagramQueues gives the unreliable lane of each resident
// transport a small queue, in an exchange whose own queues are 0. A queue of 0
// makes a reliable lane wait for its reader, which is what testConnect tests.
// An unreliable lane does not wait, so there it dropped every DATAGRAM that
// arrived while the reader was busy, which no production queue does.
type testConnectDatagramQueues struct {
	stateLock sync.Mutex
	queues    map[*ResidentTransport]chan []byte
}

func newTestConnectDatagramQueues() *testConnectDatagramQueues {
	return &testConnectDatagramQueues{queues: map[*ResidentTransport]chan []byte{}}
}

// Offers one message without waiting. It implements receiveUnreliableForTest.
func (self *testConnectDatagramQueues) receive(transport *ResidentTransport, message []byte) pooledMessageSendResult {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	select {
	case <-transport.Done():
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	default:
	}
	queue, ok := self.queues[transport]
	if !ok {
		queue = make(chan []byte, testConnectDatagramQueueCount)
		self.queues[transport] = queue
		go server.HandleError(func() {
			self.forward(transport, queue)
		})
	}
	select {
	case queue <- message:
		return pooledMessageSendDelivered
	default:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDropped
	}
}

// Hands the messages on in order, each once the transport's reader takes it,
// and returns what is left when the transport ends.
func (self *testConnectDatagramQueues) forward(transport *ResidentTransport, queue chan []byte) {
	defer func() {
		// after Done, receive queues nothing more
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.queues, transport)
		returnReadyPooledMessages(queue)
	}()
	for {
		select {
		case <-transport.Done():
			return
		case message := <-queue:
			if sendPooledReceive(
				nil,
				transport.Done(),
				transport.send,
				message,
				connect.CarrierReliabilityReliable,
			) == pooledMessageSendDone {
				return
			}
		}
	}
}

// this test that two clients can communicate via the connect server
// spin up two connect servers on different ports, and connect one client to each server
// send message bursts between the clients
// contract logic is optional so that the effects of contracts can be isolated
// sets all sequence buffer sizes to 0 to test deadlock, except the platform's
// queue for DATAGRAMs (testConnectDatagramQueues)
func testConnect(
	t testing.TB,
	contractTest int,
	config *testConnectConfig,
) {
	if testing.Short() {
		return
	}

	if config.transportMode == "" {
		config.transportMode = connect.TransportModeH1
	}
	h1PlusStats := &connect.H1PlusStats{}
	h1ConnectionStats := &connect.H1ConnectionStats{}
	if config.enableH1Plus {
		defer func() {
			stats := h1PlusStats.Snapshot()
			if stats.Attempts == 0 {
				t.Error("H1+ integration did not attempt custom upgrade")
			}
			if config.oldH1Provider {
				if stats.Accepted != 0 || stats.Fallbacks == 0 {
					t.Errorf("old H1 provider did not use fallback: %+v", stats)
				}
			} else if stats.Accepted == 0 || stats.Messages == 0 {
				t.Errorf("H1+ integration did not carry messages: %+v", stats)
			}
		}()
	}
	fmt.Printf("[transport mode]%s\n", config.transportMode)

	type SimpleMessage struct {
		messageIndex uint32
		messageCount uint32
	}
	type Message struct {
		sourceId    connect.Id
		messages    []SimpleMessage
		provideMode protocol.ProvideMode
	}

	os.Setenv("WARP_SERVICE", "test")
	os.Setenv("WARP_BLOCK", "test")

	// Sequence state intentionally remains alive for the whole stress case, but
	// a missing receive/ack is a failed test and must not pause the package for
	// that entire lifetime. Keep those two bounds independent.
	sequenceStateTimeout := 900 * time.Second
	progressTimeout := 60 * time.Second

	// larger values test the send queue and receive queue sizes
	var messageContentSizes []ByteCount
	transportCount := 1
	burstM := 1
	newInstanceM := 0
	nackM := 0

	nackDroppedByteCount := ByteCount(0)
	pauseTimeout := 200 * time.Millisecond
	sequenceIdleTimeout := 5 * time.Second
	minResendInterval := 10 * time.Millisecond

	// switch config.transportMode {
	// case connect.TransportModeH1, connect.TransportModeH3:
	messageContentSizes = []ByteCount{
		1024,
		// 2048,
		// 4 * 1024,
		// 128 * 1024,
		// 1024 * 1024,
	}
	transportCount = 6
	burstM = 6
	if config.enableNewInstance {
		newInstanceM = 4
	}
	if config.enableNack {
		nackM = 6
	}
	// default:
	// 	messageContentSizes = []ByteCount{
	// 		1024,
	// 	}
	// 	// sequenceIdleTimeout = 1 * time.Second
	// 	// minResendInterval = 1 * time.Second
	// }

	// note the receiver idle timeout must be sufficiently large
	// or else retransmits might be delivered multiple times
	// send and forward idle timeouts can be arbirary values

	randPauseTimeout := func() time.Duration {
		return pauseTimeout/4 + time.Duration(mathrand.Int64N(int64(pauseTimeout)))
	}

	caseTimeout := config.caseTimeout
	if caseTimeout <= 0 {
		caseTimeout = defaultConnectCaseTimeout
		if config.enableChaos {
			// Chaos restarts residents under the run; it legitimately needs
			// longer than a quiet case, and failing it on the quiet budget
			// would report a defect that is not there.
			caseTimeout = chaosConnectCaseTimeout
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), caseTimeout)
	defer cancel()
	// A case that hits the ceiling has not "finished", it has wedged. Say so
	// with the budget in the message, so the reader knows to raise it or fix
	// the hang rather than hunting a downstream assertion.
	defer func() {
		if ctx.Err() == context.DeadlineExceeded {
			t.Errorf("connect case exceeded its %s budget", caseTimeout)
		}
	}()

	service := "connect"
	block := "test"

	type testServerEndpoint struct {
		h1Port  int
		h3Port  int
		dnsPort int
	}

	// The handshake's TLS server flight is one `EncryptedControl{Handshake}`
	// carrier, measured at up to 4,950 bytes with the current sender. A framer
	// with `MaxMessageLen` below that closes the transport mid-handshake, and
	// SendSequence's resend of the oversized carrier deadlocks. Floor every cap at
	// `ClientSettings.MinimumMessageLenLimit()` (measured safety bound there).
	framerMaxMessageLen := max(
		2*int(messageContentSizes[len(messageContentSizes)-1]),
		int(connect.DefaultClientSettings().MinimumMessageLenLimit()),
	)

	clientIdA := server.NewId()
	clientAInstanceId := server.NewId()
	clientIdB := server.NewId()
	clientBInstanceId := server.NewId()

	routes := map[string]string{}
	for i := 0; i < 10; i += 1 {
		host := fmt.Sprintf("host%d", i)
		routes[host] = "127.0.0.1"
	}

	// FIXME server quic tls to create a temp cert
	// FIXME client tls to trust self signed cert
	createServer := func(
		exchange *Exchange,
		h3PacketConn net.PacketConn,
		dnsPacketConn net.PacketConn,
	) (*http.Server, *ConnectHandler) {
		settings := DefaultConnectHandlerSettings()
		settings.EnableH1Plus = config.enableH1Plus && !config.oldH1Provider
		// settings.EnableTlsSelfSign = true
		settings.ListenH3Port = 0
		settings.ListenDnsPort = 0
		settings.EnableProxyProtocol = false
		settings.FramerSettings.MaxMessageLen = framerMaxMessageLen
		settings.TransportTlsSettings.EnableSelfSign = true
		settings.TransportTlsSettings.DefaultHostName = "127.0.0.1"
		settings.ConnectionAnnounceTimeout = 0
		// settings.ConnectionRateLimitSettings.MaxTotalConnectionCount = 1000
		settings.ConnectionRateLimitSettings.BurstConnectionCount = 1000
		// settings.MaximumExchangeMessageByteCount = 2 * int(messageContentSizes[len(messageContentSizes)-1])
		connectHandler := NewConnectHandlerWithPacketConns(
			ctx,
			server.NewId(),
			exchange,
			settings,
			ConnectHandlerPacketConns{
				H3:  h3PacketConn,
				Dns: dnsPacketConn,
			},
		)

		routes := []*router.Route{
			router.NewRoute("GET", "/status", router.WarpStatus),
			router.NewRoute("GET", "/", connectHandler.Connect),
		}

		routerHandler := router.NewRouter(ctx, routes)

		server := &http.Server{
			Handler: routerHandler,
		}
		return server, connectHandler
	}

	hostEndpoints := map[string]testServerEndpoint{}
	exchanges := map[string]*Exchange{}
	servers := map[string]*http.Server{}
	connectHandlers := []*ConnectHandler{}
	for i := 0; i < 10; i += 1 {
		host := fmt.Sprintf("host%d", i)
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("connect listener %d: %v", i, err)
		}
		h1Port := listener.Addr().(*net.TCPAddr).Port

		h3PacketConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("h3 listener %d: %v", i, err)
		}
		h3Port := h3PacketConn.LocalAddr().(*net.UDPAddr).Port

		dnsPacketConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			h3PacketConn.Close()
			t.Fatalf("dns listener %d: %v", i, err)
		}
		dnsPort := dnsPacketConn.LocalAddr().(*net.UDPAddr).Port
		hostEndpoints[host] = testServerEndpoint{
			h1Port:  h1Port,
			h3Port:  h3Port,
			dnsPort: dnsPort,
		}

		exchangeListener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("exchange listener %d: %v", i, err)
		}
		exchangePort := exchangeListener.Addr().(*net.TCPAddr).Port
		hostToServicePorts := map[int]int{
			exchangePort: exchangePort,
		}

		settings := DefaultExchangeSettings()
		settings.ExchangeBufferSize = 0
		settings.ToClientBufferSize = 0
		settings.FromClientBufferSize = 0
		settings.receiveUnreliableForTest = newTestConnectDatagramQueues().receive
		// Exercise the forward path with deterministic, reliable delivery: a
		// zero-size destination queue lets the owned sender worker wait up to
		// WriteTimeout. The Client callback remains a zero-wait handoff.
		settings.ForwardBufferSize = 0
		settings.ForwardTimeout = settings.WriteTimeout
		settings.ExchangeResidentTtl = sequenceIdleTimeout
		settings.ForwardIdleTimeout = sequenceIdleTimeout
		settings.FramerSettings.MaxMessageLen = framerMaxMessageLen
		if config.enableChaos {
			settings.ExchangeChaosSettings.ResidentShutdownPerSecond = 0.005
		}
		switch contractTest {
		case contractTestSymmetric, contractTestAsymmetric:
			settings.ForwardEnforceActiveContracts = true
		default:
			settings.ForwardEnforceActiveContracts = false
		}
		config.localDelivery.apply(settings)

		exchange := NewExchangeWithListeners(
			ctx,
			host,
			service,
			block,
			hostToServicePorts,
			routes,
			settings,
			map[int]net.Listener{exchangePort: exchangeListener},
		)
		exchanges[host] = exchange

		server, connectHandler := createServer(
			exchange,
			h3PacketConn,
			dnsPacketConn,
		)
		servers[host] = server
		connectHandlers = append(connectHandlers, connectHandler)
		defer server.Close()
		go server.Serve(listener)
	}
	// The delivery mode reached every exchange before any client connects, so
	// an InProcess case cannot run the socket path unnoticed, or the reverse.
	for _, exchange := range exchanges {
		config.localDelivery.requireExchange(t, exchange)
	}
	localLinksBefore := snapshotLocalLinkCounts()

	defer func() {
		for _, connectHandler := range connectHandlers {
			connectHandler.Close()
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer closeCancel()
		for _, connectHandler := range connectHandlers {
			if !connectHandler.WaitForIdle(closeCtx) {
				t.Errorf("connect handlers did not finish during teardown")
				return
			}
		}
	}()

	randServer := func() (string, testServerEndpoint) {
		endpoints := slices.Collect(maps.Values(hostEndpoints))
		endpoint := endpoints[mathrand.IntN(len(endpoints))]
		return fmt.Sprintf("ws://127.0.0.1:%d", endpoint.h1Port), endpoint
	}
	// Every carrier generation uses the same hermetic endpoint policy. The DNS
	// pump destination is distinct from TLS SNI in production, but this fixture's
	// pump listener is the loopback DNS socket selected below.
	newPlatformSettings := func(
		endpoint testServerEndpoint,
		platformBudget *connect.PlatformTransportBudget,
	) *connect.PlatformTransportSettings {
		settings := connect.DefaultPlatformTransportSettings()
		settings.EnableH1Plus = config.enableH1Plus
		settings.H1PlusStats = h1PlusStats
		settings.H1ConnectionStats = h1ConnectionStats
		settings.QuicTlsConfig.InsecureSkipVerify = true
		settings.H3Port = endpoint.h3Port
		settings.DnsPort = endpoint.dnsPort
		settings.DnsPumpHost = "127.0.0.1"
		settings.FramerSettings.MaxMessageLen = framerMaxMessageLen
		settings.PlatformTransportBudget = platformBudget
		return settings
	}

	maxMessageContentSize := ByteCount(0)
	for _, messageContentSize := range messageContentSizes {
		maxMessageContentSize = max(maxMessageContentSize, messageContentSize)
	}
	standardContractTransferByteCount := 4 * maxMessageContentSize
	if config.forceStream {
		// signal exchanges need at least 16k, and the contract is half filled
		standardContractTransferByteCount = max(standardContractTransferByteCount, 64*1024)
	}
	standardContractFillFraction := float32(0.5)

	// The *WithExtender half of the matrix reaches the operator through an
	// in-process extender instead of dialing it directly. The carrier the
	// client uses to reach the extender follows the case's transport mode
	// (connect_extender_fixture_test.go).
	var extender *testExtender
	newClientStrategy := func() *connect.ClientStrategy {
		if extender == nil {
			return connect.NewClientStrategyWithDefaults(ctx)
		}
		strategySettings := connect.DefaultClientStrategySettings()
		extender.applyTo(strategySettings)
		return connect.NewClientStrategy(ctx, strategySettings)
	}
	if config.enableExtender {
		extender = newTestExtender(
			ctx, t, extenderConnectModeForTransport(config.transportMode),
		)
		// Proven, not assumed: a variant that finishes without the extender
		// having relayed anything reached the operator some other way.
		defer extender.assertCarriedTraffic(t)
	}
	clientStrategyA := newClientStrategy()
	clientStrategyB := newClientStrategy()

	// Hermetic p2p: the default WebRtcSettings gather ICE candidates on every
	// host interface and query live STUN servers. On a multihomed host that
	// is a per-attempt lottery — failed attempts of the ForceStream variants
	// showed thousands of cross-interface "no route to host" pion failures
	// and closed-agent churn filling the stall window, while passing attempts
	// showed almost none. Loopback-only, no STUN makes any p2p attempt
	// deterministic (a couple of loopback pairs) without disabling the p2p
	// machinery the stream paths exercise. Empty IceServerUrls alone would
	// draw from the default STUN pool, so the pool is emptied too.
	hermeticWebRtc := func(s *connect.ClientSettings) {
		s.WebRtcSettings.Log = connect.NewNoopLogger()
		s.WebRtcSettings.IceServerUrls = nil
		s.WebRtcSettings.IceServerPoolUrls = nil
		s.WebRtcSettings.UseLoopbackOnlyIceInterfaces = true
	}

	// The out-of-band peer key fetcher is the contract-free identity source:
	// with contracts enabled the peer's key also arrives via the stored
	// contract, but contractTestNone has no contracts, and without ANY key
	// source the peer identity proof buffers forever — under
	// EncryptionModeRequired that is a correct fail-closed refusal (no
	// verified identity, no cipher, no data), which surfaced as 5/5
	// establishment timeouts in every contractTestNone+Encrypted variant
	// once the AllowFallback wiring ran Required here (Opportunistic ran
	// those directions plaintext and hid it). Production wires this fetcher
	// through the platform GetClientKey api; the closures late-bind because
	// the peer client is constructed after these settings are consumed.
	var clientA, clientB *connect.Client
	peerKeyFetcherFor := func(peer **connect.Client) func(connect.Id) func(context.Context) ([]byte, error) {
		return func(peerId connect.Id) func(context.Context) ([]byte, error) {
			return func(ctx context.Context) ([]byte, error) {
				return (*peer).ClientKeyManager().PublicKey(), nil
			}
		}
	}

	clientSettingsA := connect.DefaultClientSettings()
	hermeticWebRtc(clientSettingsA)
	// Under Required a client sends its identity proof again, at widening
	// gaps, until its establishment window (TlsTimeout) ends. A send sequence
	// that idles out inside a gap makes the next proof open a new sequence,
	// which starts a handshake and a proof window of its own, so the control
	// messages of a slow run never settle. Production's idle timeouts are
	// longer than the window, so Required idles past it here too.
	sendSequenceIdleTimeout := sequenceIdleTimeout
	if config.enableEncryption && !config.allowFallback {
		sendSequenceIdleTimeout = max(sequenceIdleTimeout, clientSettingsA.EncryptionSettings.TlsTimeout)
	}
	clientSettingsA.SendBufferSettings.SequenceBufferSize = 0
	clientSettingsA.SendBufferSettings.AckBufferSize = 0
	clientSettingsA.SendBufferSettings.AckTimeout = sequenceStateTimeout
	clientSettingsA.SendBufferSettings.MinResendInterval = minResendInterval
	clientSettingsA.ReceiveBufferSettings.GapTimeout = sequenceStateTimeout
	clientSettingsA.ReceiveBufferSettings.SequenceBufferSize = 0
	// ack per received message instead of coalescing. The production default
	// coalesces acks over a 10ms window; this test sets MinResendInterval=10ms
	// and 0-size buffers, so a coalesce window on the same order as the resend
	// interval makes ack timing nondeterministic. Per-message acks keep the
	// deadlock/ordering assertions deterministic.
	clientSettingsA.ReceiveBufferSettings.AckCompressTimeout = 0
	// clientSettingsA.ReceiveBufferSettings.AckBufferSize = 0
	clientSettingsA.ForwardBufferSettings.SequenceBufferSize = 0
	// disable scheduled network events
	clientSettingsA.ContractManagerSettings = connect.DefaultContractManagerSettingsNoNetworkEvents()
	// set this low enough to test new contracts in the transfer
	clientSettingsA.SendBufferSettings.ContractFillFraction = standardContractFillFraction
	clientSettingsA.ContractManagerSettings.StandardContractTransferByteCount = standardContractTransferByteCount
	clientSettingsA.SendBufferSettings.IdleTimeout = sendSequenceIdleTimeout
	clientSettingsA.ReceiveBufferSettings.IdleTimeout = sequenceStateTimeout
	clientSettingsA.ForwardBufferSettings.IdleTimeout = sequenceIdleTimeout
	clientSettingsA.ControlPingTimeout = 30 * time.Second
	clientSettingsA.DefaultTransferOpts.ForceStream = config.forceStream
	// IdleTimeout=0 reaps the encryption session at refs==0 (no keep-alive),
	// deliberately — like 0-size buffers exposing deadlocks, it forces a fresh
	// session + handshake per burst so bugs in the restart -> plaintext ->
	// upgrade path surface instead of being hidden by session reuse.
	// (Production uses max(send,receive) idle; correctness must hold at 0.)
	// IdleTimeout=0 reaps the encryption session at refs==0 — a stress that
	// forces a fresh session + handshake per burst to exercise the
	// restart -> plaintext -> upgrade path. That rationale is
	// OPPORTUNISTIC-only: under Required there is no plaintext bridge, so a
	// per-burst reap makes every burst pay a full handshake under the entry
	// gate, and the peer's independent reap between bursts leaves it unable
	// to decrypt the next wrap — it nacks, the sealer re-handshakes, and the
	// cycle repeats every burst (a reap-nack-rehandshake thrash that only
	// Required feels; observed stalling ~1/3 of Required asymmetric attempts
	// under -race). Required instead uses a realistic idle timeout matching
	// production (DefaultClientSettings sets max(send,receive) idle), which
	// keeps the established cipher across bursts while still exercising a
	// fresh handshake at setup.
	encryptionSessionIdleTimeout := 0 * time.Second
	if config.enableEncryption && !config.allowFallback {
		encryptionSessionIdleTimeout = sequenceStateTimeout
	}
	if config.enableEncryption {
		clientSettingsA.EncryptionSettings.Mode = connect.EncryptionModeRequired
		if config.allowFallback {
			clientSettingsA.EncryptionSettings.Mode = connect.EncryptionModeOpportunistic
		}
		clientSettingsA.EncryptionSettings.IdleTimeout = encryptionSessionIdleTimeout
		if contractTest != contractTestAsymmetric {
			clientSettingsA.EncryptionSettings.EncryptionControlUseCompanion = false
		}
	}
	clientSettingsA.EncryptionSettings.NewPeerClientPublicKeyFetcher = peerKeyFetcherFor(&clientB)
	requireTestConnectClientRests(t, clientSettingsA)
	clientA = connect.NewClient(ctx, connect.Id(clientIdA), Testing_NewControllerOutOfBandControl(ctx, clientIdA, clientSettingsA.ContractManagerSettings), clientSettingsA)
	// routeManagerA := connect.NewRouteManager(clientA)
	// contractManagerA := connect.NewContractManagerWithDefaults(clientA)
	// clientA.Setup(routeManagerA, contractManagerA)
	// go clientA.Run()

	clientSettingsB := connect.DefaultClientSettings()
	hermeticWebRtc(clientSettingsB)
	clientSettingsB.SendBufferSettings.SequenceBufferSize = 0
	clientSettingsB.SendBufferSettings.AckBufferSize = 0
	clientSettingsB.SendBufferSettings.AckTimeout = sequenceStateTimeout
	clientSettingsB.SendBufferSettings.MinResendInterval = minResendInterval
	clientSettingsB.ReceiveBufferSettings.GapTimeout = sequenceStateTimeout
	clientSettingsB.ReceiveBufferSettings.SequenceBufferSize = 0
	// ack per received message instead of coalescing (see clientSettingsA)
	clientSettingsB.ReceiveBufferSettings.AckCompressTimeout = 0
	// clientSettingsB.ReceiveBufferSettings.AckBufferSize = 0
	clientSettingsB.ForwardBufferSettings.SequenceBufferSize = 0
	// disable scheduled network events
	clientSettingsB.ContractManagerSettings = connect.DefaultContractManagerSettingsNoNetworkEvents()
	// set this low enough to test new contracts in the transfer
	clientSettingsB.SendBufferSettings.ContractFillFraction = standardContractFillFraction
	clientSettingsB.ContractManagerSettings.StandardContractTransferByteCount = standardContractTransferByteCount
	clientSettingsB.SendBufferSettings.IdleTimeout = sendSequenceIdleTimeout
	clientSettingsB.ReceiveBufferSettings.IdleTimeout = sequenceStateTimeout
	clientSettingsB.ForwardBufferSettings.IdleTimeout = sequenceIdleTimeout
	clientSettingsB.ControlPingTimeout = 30 * time.Second
	clientSettingsB.DefaultTransferOpts.ForceStream = config.forceStream
	if config.enableEncryption {
		clientSettingsB.EncryptionSettings.Mode = connect.EncryptionModeRequired
		if config.allowFallback {
			clientSettingsB.EncryptionSettings.Mode = connect.EncryptionModeOpportunistic
		}
		clientSettingsB.EncryptionSettings.IdleTimeout = encryptionSessionIdleTimeout
		if contractTest != contractTestAsymmetric {
			clientSettingsB.EncryptionSettings.EncryptionControlUseCompanion = false
		}
	}
	clientSettingsB.EncryptionSettings.NewPeerClientPublicKeyFetcher = peerKeyFetcherFor(&clientA)
	requireTestConnectClientRests(t, clientSettingsB)
	clientB = connect.NewClient(ctx, connect.Id(clientIdB), Testing_NewControllerOutOfBandControl(ctx, clientIdB, clientSettingsB.ContractManagerSettings), clientSettingsB)
	// routeManagerB := connect.NewRouteManager(clientB)
	// contractManagerB := connect.NewContractManagerWithDefaults(clientB)
	// clientB.Setup(routeManagerB, contractManagerB)
	// go clientB.Run()

	networkIdA := server.NewId()
	networkNameA := "testConnectNetworkA"
	userIdA := server.NewId()
	deviceIdA := server.NewId()

	model.Testing_CreateNetwork(
		ctx,
		networkIdA,
		networkNameA,
		userIdA,
	)
	model.Testing_CreateDevice(
		ctx,
		networkIdA,
		deviceIdA,
		clientIdA,
		"a",
		"a",
	)

	networkIdB := server.NewId()
	networkNameB := "testConnectNetworkB"
	userIdB := server.NewId()
	deviceIdB := server.NewId()

	model.Testing_CreateNetwork(
		ctx,
		networkIdB,
		networkNameB,
		userIdB,
	)
	model.Testing_CreateDevice(
		ctx,
		networkIdB,
		deviceIdB,
		clientIdB,
		"b",
		"b",
	)

	receiveA := make(chan *Message, 16384)
	receiveB := make(chan *Message, 16384)
	hasApplicationMessages := func(message *Message) bool {
		return 0 < len(message.messages)
	}

	decodeSimpleMessages := func(frames []*protocol.Frame) []SimpleMessage {
		messages := make([]SimpleMessage, 0, len(frames))
		for _, frame := range frames {
			message, err := connect.FromFrame(frame)
			if err != nil {
				panic(err)
			}
			if simpleMessage, ok := message.(*protocol.SimpleMessage); ok {
				messages = append(messages, SimpleMessage{
					messageIndex: simpleMessage.MessageIndex,
					messageCount: simpleMessage.MessageCount,
				})
			}
		}
		return messages
	}

	// printReceive := func(clientName string, frames []*protocol.Frame) {
	// 	for _, frame := range frames {
	// 		simpleMessage := connect.RequireFromFrame(frame).(*protocol.SimpleMessage)
	// 		if 0 < simpleMessage.MessageCount {
	// 			fmt.Printf("[%s] receive acked message %d\n", clientName, simpleMessage.MessageIndex)
	// 		} else {
	// 			fmt.Printf("[%s] receive nacked message %d\n", clientName, simpleMessage.MessageIndex)
	// 		}
	// 	}
	// }

	clientA.AddReceiveCallback(func(source connect.TransferPath, frames []*protocol.Frame, peer connect.Peer) {
		// printReceive("a", frames)
		select {
		case receiveA <- &Message{
			sourceId:    source.SourceId,
			messages:    decodeSimpleMessages(frames),
			provideMode: peer.ProvideMode,
		}:
		default:
			panic(errors.New("Receive overflow."))
		}
	})

	clientB.AddReceiveCallback(func(source connect.TransferPath, frames []*protocol.Frame, peer connect.Peer) {
		// printReceive("b", frames)
		select {
		case receiveB <- &Message{
			sourceId:    source.SourceId,
			messages:    decodeSimpleMessages(frames),
			provideMode: peer.ProvideMode,
		}:
		default:
			panic(errors.New("Receive overflow."))
		}
	})

	// attach transports
	guestMode := false
	isPro := false

	byJwtA := session.NewByJwt(
		networkIdA,
		userIdA,
		networkNameA,
		guestMode,
		isPro,
	).Client(deviceIdA, clientIdA)

	authA := &connect.ClientAuth{
		ByJwt: byJwtA.Testing_Sign(),
		// ClientId: clientIdA,
		InstanceId: connect.Id(clientAInstanceId),
		AppVersion: "0.0.0",
	}
	platformBudgetA := newTestConnectPlatformBudget()
	platformBudgetB := newTestConnectPlatformBudget()

	transportAs := []*connect.PlatformTransport{}
	for i := 0; i < transportCount; i += 1 {
		host, endpoint := randServer()
		settings := newPlatformSettings(endpoint, platformBudgetA)
		transportA := connect.NewPlatformTransportWithTargetMode(
			ctx,
			clientStrategyA,
			clientA.RouteManager(),
			host,
			authA,
			config.transportMode,
			settings,
		)
		transportAs = append(transportAs, transportA)
		// go transportA.Run(clientA.RouteManager())
	}

	byJwtB := session.NewByJwt(
		networkIdB,
		userIdB,
		networkNameB,
		guestMode,
		isPro,
	).Client(deviceIdB, clientIdB)

	authB := &connect.ClientAuth{
		ByJwt: byJwtB.Testing_Sign(),
		// ClientId: clientIdB,
		InstanceId: connect.Id(clientBInstanceId),
		AppVersion: "0.0.0",
	}

	transportBs := []*connect.PlatformTransport{}
	for i := 0; i < transportCount; i += 1 {
		host, endpoint := randServer()
		settings := newPlatformSettings(endpoint, platformBudgetB)
		transportB := connect.NewPlatformTransportWithTargetMode(
			ctx,
			clientStrategyB,
			clientB.RouteManager(),
			host,
			authB,
			config.transportMode,
			settings,
		)
		transportBs = append(transportBs, transportB)
		// go transportB.Run(clientB.RouteManager())
	}

	var senderWaitGroup sync.WaitGroup
	cleanupComplete := false
	cleanup := func() {
		if cleanupComplete {
			return
		}
		cleanupComplete = true
		closeCtx, closeCancel := context.WithTimeout(context.Background(), progressTimeout)
		defer closeCancel()
		clientA.Close()
		clientB.Close()
		// Closing clients releases blocked sends. Join their callers before
		// the test environment can unwind or release its pooled resources.
		sendersDone := make(chan struct{})
		go func() {
			senderWaitGroup.Wait()
			close(sendersDone)
		}()
		select {
		case <-sendersDone:
		case <-closeCtx.Done():
			t.Errorf("join burst senders: %v", closeCtx.Err())
		}
		if err := clientA.CloseAndWait(closeCtx); err != nil {
			t.Errorf("join client A: %v", err)
		}
		if err := clientB.CloseAndWait(closeCtx); err != nil {
			t.Errorf("join client B: %v", err)
		}
		if err := closeTestConnectPlatformTransports(closeCtx, transportAs); err != nil {
			t.Errorf("join client A transports: %v", err)
		}
		if err := closeTestConnectPlatformTransports(closeCtx, transportBs); err != nil {
			t.Errorf("join client B transports: %v", err)
		}
		for _, testServer := range servers {
			testServer.Close()
		}
		for _, exchange := range exchanges {
			exchange.Close()
		}
	}
	defer cleanup()
	// Before cleanup closes the exchanges: the mode held for the whole case,
	// the socket path attached nothing in process, and the log says whether
	// an in-process case carried any transport or forward in process.
	defer func() {
		for _, exchange := range exchanges {
			config.localDelivery.requireExchange(t, exchange)
		}
		localLinks := snapshotLocalLinkCounts()
		transportLinks := localLinks.attachesSince(localLinksBefore, exchangeIOOpTransport)
		forwardLinks := localLinks.attachesSince(localLinksBefore, exchangeIOOpForward)
		t.Logf("[local delivery]mode=%s in_process_transport_links=%v in_process_forward_links=%v", config.localDelivery.label(), transportLinks, forwardLinks)
		if !config.localDelivery.local && (transportLinks != 0 || forwardLinks != 0) {
			t.Errorf("the socket path attached %v transports and %v forwards in process", transportLinks, forwardLinks)
		}
	}()

	// Capture protocol state before cleanup cancels the client and turns an
	// establishment or delivery stall into an uninformative shutdown error.
	failProgress := func(phase string) {
		encryptionStates := func(client *connect.Client) []connect.PeerEncryptionState {
			var states []connect.PeerEncryptionState
			for _, state := range client.EncryptionSessionManager().PeerEncryptionStates() {
				states = append(states, *state)
			}
			return states
		}
		statsA := clientA.DestinationSendStats(connect.Id(clientIdB))
		statsB := clientB.DestinationSendStats(connect.Id(clientIdA))
		t.Logf("client A encryption=%+v; sequences=%d writes=%d resends=%d",
			encryptionStates(clientA), statsA.SequenceCount, statsA.WriteCount, statsA.ResendWriteCount)
		t.Logf("client B encryption=%+v; sequences=%d writes=%d resends=%d",
			encryptionStates(clientB), statsB.SequenceCount, statsB.WriteCount, statsB.ResendWriteCount)
		t.Fatalf("%s stalled after %s", phase, progressTimeout)
	}

	if err := waitForTestConnectPlatformTransport(ctx, transportAs, progressTimeout); err != nil {
		t.Fatalf("client A initial platform transport: %v", err)
	}
	if err := waitForTestConnectPlatformTransport(ctx, transportBs, progressTimeout); err != nil {
		t.Fatalf("client B initial platform transport: %v", err)
	}
	if config.expectH1WebSocket {
		stats := h1ConnectionStats.Snapshot()
		if stats.WebSocketConnectionCount == 0 || stats.H1PlusConnectionCount != 0 {
			t.Fatalf("H1+ disabled carrier stats=%+v, want live WebSocket and zero H1+ connections", stats)
		}
	}

	initialTransferBalance := ByteCount(1024) * ByteCount(1024) * ByteCount(1024) * ByteCount(1024)

	subscriptionYearDuration := 365 * 24 * time.Hour

	balanceCodeA, err := model.CreateBalanceCode(
		ctx,
		initialTransferBalance,
		subscriptionYearDuration,
		0,
		"test-1",
		"",
		"",
	)
	connect.AssertEqual(t, nil, err)

	result, err := model.RedeemBalanceCode(
		&model.RedeemBalanceCodeArgs{
			Secret:    balanceCodeA.Secret,
			NetworkId: networkIdA,
		},
		ctx,
	)
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, nil, result.Error)

	balanceCodeB, err := model.CreateBalanceCode(
		ctx,
		initialTransferBalance,
		subscriptionYearDuration,
		0,
		"test-2",
		"",
		"",
	)
	connect.AssertEqual(t, nil, err)

	result, err = model.RedeemBalanceCode(
		&model.RedeemBalanceCodeArgs{
			Secret:    balanceCodeB.Secret,
			NetworkId: networkIdB,
		},
		ctx,
	)
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, nil, result.Error)

	// set up provide
	switch contractTest {
	case contractTestNone:
		clientA.ContractManager().AddNoContractPeer(connect.Id(clientIdB))
		clientB.ContractManager().AddNoContractPeer(connect.Id(clientIdA))

	case contractTestSymmetric:
		// FIXME
		// clientA.ContractManager().AddNoContractPeer(connect.Id(clientIdB))
		// clientB.ContractManager().AddNoContractPeer(connect.Id(clientIdA))

		provideModes := map[protocol.ProvideMode]bool{
			protocol.ProvideMode_Network: true,
			protocol.ProvideMode_Public:  true,
		}
		if config.forceStream {
			// passive peers in the WebRTC handshake send signals via
			// companion contracts (verified as ProvideMode_Stream), so
			// both sides need Stream provide enabled.
			provideModes[protocol.ProvideMode_Stream] = true
		}

		func() {
			ack := make(chan struct{})
			sendTime := time.Now()
			clientA.ContractManager().SetProvideModesWithAckCallback(
				provideModes,
				func(err error) {
					close(ack)
				},
			)
			if err := waitForTestConnectProvide(ctx, clientIdA, model.ProvideModePublic, ack, sendTime, progressTimeout); err != nil {
				panic(fmt.Errorf("client A provide: %w", err))
			}
		}()

		func() {
			ack := make(chan struct{})
			sendTime := time.Now()
			clientB.ContractManager().SetProvideModesWithAckCallback(
				provideModes,
				func(err error) {
					close(ack)
				},
			)
			if err := waitForTestConnectProvide(ctx, clientIdB, model.ProvideModePublic, ack, sendTime, progressTimeout); err != nil {
				panic(fmt.Errorf("client B provide: %w", err))
			}
		}()

	case contractTestAsymmetric:
		// FIXME
		// clientA.ContractManager().AddNoContractPeer(connect.Id(clientIdB))
		// clientB.ContractManager().AddNoContractPeer(connect.Id(clientIdA))

		// a->b is provide
		// b->a is a companion

		func() {
			ack := make(chan struct{})
			sendTime := time.Now()
			clientA.ContractManager().SetProvideModesWithReturnTrafficWithAckCallback(
				map[protocol.ProvideMode]bool{},
				func(err error) {
					close(ack)
				},
			)
			if err := waitForTestConnectProvide(ctx, clientIdA, model.ProvideModeStream, ack, sendTime, progressTimeout); err != nil {
				panic(fmt.Errorf("client A provide: %w", err))
			}
		}()

		func() {
			ack := make(chan struct{})
			sendTime := time.Now()
			clientB.ContractManager().SetProvideModesWithReturnTrafficWithAckCallback(
				map[protocol.ProvideMode]bool{
					protocol.ProvideMode_Network: true,
					protocol.ProvideMode_Public:  true,
				},
				func(err error) {
					close(ack)
				},
			)
			if err := waitForTestConnectProvide(ctx, clientIdB, model.ProvideModePublic, ack, sendTime, progressTimeout); err != nil {
				panic(fmt.Errorf("client B provide: %w", err))
			}
		}()

	}

	for _, messageContentSize := range messageContentSizes {
		// the message bytes are hex encoded which doubles the size
		messageContentBytes := make([]byte, messageContentSize/2)
		cryptorand.Read(messageContentBytes)
		messageContent := hex.EncodeToString(messageContentBytes)
		connect.AssertEqual(t, int(messageContentSize), len(messageContent))

		ackA := make(chan error, 1024+burstM*2)
		ackB := make(chan error, 1024+burstM*2)

		for burstSize := 1; burstSize <= burstM; burstSize += 1 {
			for b := 0; b < 2; b += 1 {
				fmt.Printf(
					"[progress][%s] burstSize=%d b=%d\n",
					model.ByteCountHumanReadable(messageContentSize),
					burstSize,
					b,
				)

				if config.enableTransportReform {
					closeCtx, closeCancel := context.WithTimeout(ctx, progressTimeout)
					if err := closeTestConnectPlatformTransports(closeCtx, transportAs); err != nil {
						closeCancel()
						panic(fmt.Errorf("retire client A transports: %w", err))
					}
					closeCancel()
					transportAs = nil
					fmt.Printf("pause\n")
					select {
					case <-ctx.Done():
						return
					case <-time.After(randPauseTimeout()):
					}
					fmt.Printf("unpause\n")
					if 0 < newInstanceM && 0 == mathrand.IntN(newInstanceM) {
						fmt.Printf("new instance\n")
						clientAInstanceId = server.NewId()
					}
					authA = &connect.ClientAuth{
						ByJwt: byJwtA.Testing_Sign(),
						// ClientId: clientIdA,
						InstanceId: connect.Id(clientAInstanceId),
						AppVersion: "0.0.0",
					}
					for i := 0; i < transportCount; i += 1 {
						fmt.Printf("new transport a\n")
						host, endpoint := randServer()
						settings := newPlatformSettings(endpoint, platformBudgetA)
						transportA := connect.NewPlatformTransportWithTargetMode(
							ctx,
							clientStrategyA,
							clientA.RouteManager(),
							host,
							authA,
							config.transportMode,
							settings,
						)
						transportAs = append(transportAs, transportA)
						// go transportA.Run(clientA.RouteManager())
					}
					if err := waitForTestConnectPlatformTransport(ctx, transportAs, progressTimeout); err != nil {
						panic(fmt.Errorf("connect replacement client A transport: %w", err))
					}
				}

				senderWaitGroup.Add(1)
				go func() {
					defer senderWaitGroup.Done()
					for i := 0; i < burstSize; i += 1 {
						if 0 < i && i == burstSize/2 {
							fmt.Printf("pause\n")
							select {
							case <-ctx.Done():
								return
							case <-time.After(randPauseTimeout()):
							}
						}
						fmt.Printf("unpause\n")
						for j := 0; j < nackM; j += 1 {
							frame, err := connect.ToFrame(&protocol.SimpleMessage{
								MessageIndex: uint32(i*nackM + j),
								MessageCount: uint32(0),
								Content:      messageContent,
							}, connect.DefaultProtocolVersion)
							if err != nil {
								panic(err)
							}
							if !TestingSendConnectFrame(
								clientA,
								frame,
								connect.Id(clientIdB),
								func(err error) {
									if err != nil {
										panic(err)
									}
								},
								connect.NoAck(),
							) {
								return
							}
						}
						frame, err := connect.ToFrame(&protocol.SimpleMessage{
							MessageIndex: uint32(i),
							MessageCount: uint32(burstSize),
							Content:      messageContent,
						}, connect.DefaultProtocolVersion)
						if err != nil {
							panic(err)
						}
						if !TestingSendConnectFrame(
							clientA,
							frame,
							connect.Id(clientIdB),
							func(err error) {
								select {
								case ackA <- err:
								default:
									panic(errors.New("Ack overflow."))
								}
							},
						) {
							return
						}
					}
				}()

				// messagesToB := []*Message{}
				nackBCount := 0
				for i := 0; i < burstSize; {
					message, ok := receiveTestConnectApplication(receiveB, progressTimeout, hasApplicationMessages)
					if !ok {
						failProgress("A->B receive")
					}
					// messagesToB = append(messagesToB, message)

					// check in order
					for _, message := range message.messages {
						if 0 < message.messageCount {
							connect.AssertEqual(t, uint32(burstSize), message.messageCount)
							connect.AssertEqual(t, uint32(i), message.messageIndex)
							i += 1
						} else {
							nackBCount += 1
						}
					}
				}
				endTime := time.Now().Add(1 * time.Second)
				for nackBCount < nackM*burstSize {
					timeout := endTime.Sub(time.Now())
					if timeout <= 0 {
						break
					}
					select {
					case message := <-receiveB:
						// messagesToB = append(messagesToB, message)

						// check in order
						for _, message := range message.messages {
							if 0 < message.messageCount {
								t.Fatal("Unexpected ack message.")
							} else {
								nackBCount += 1
							}
						}
					case <-time.After(timeout):
					}
				}
				if nackBCount != nackM*burstSize {
					fmt.Printf("B dropped nacks: %d <> %d\n", nackBCount, nackM*burstSize)
					nackDroppedByteCount += messageContentSize * ByteCount(nackM*burstSize-nackBCount)
				}
				for i := 0; i < burstSize; i += 1 {
					select {
					case err := <-ackA:
						connect.AssertEqual(t, err, nil)
					case <-time.After(progressTimeout):
						failProgress("A->B acknowledgement")
					}
				}
				select {
				case <-ackA:
					panic(errors.New("Too many acks."))
				default:
				}
				// check in order
				// for i, message := range messagesToB {
				// 	for _, frame := range message.frames {
				// 		simpleMessage := connect.RequireFromFrame(frame).(*protocol.SimpleMessage)
				// 		connect.AssertEqual(t, uint32(i), simpleMessage.MessageIndex)
				// 	}
				// }

				if config.enableTransportReform {
					closeCtx, closeCancel := context.WithTimeout(ctx, progressTimeout)
					if err := closeTestConnectPlatformTransports(closeCtx, transportBs); err != nil {
						closeCancel()
						panic(fmt.Errorf("retire client B transports: %w", err))
					}
					closeCancel()
					transportBs = nil
					fmt.Printf("pause\n")
					select {
					case <-ctx.Done():
						return
					case <-time.After(randPauseTimeout()):
					}
					fmt.Printf("unpause\n")
					if 0 < newInstanceM && 0 == mathrand.IntN(newInstanceM) {
						fmt.Printf("new instance\n")
						clientBInstanceId = server.NewId()
					}
					authB = &connect.ClientAuth{
						ByJwt: byJwtB.Testing_Sign(),
						// ClientId: clientIdB,
						InstanceId: connect.Id(clientBInstanceId),
						AppVersion: "0.0.0",
					}
					for i := 0; i < transportCount; i += 1 {
						fmt.Printf("new transport b\n")
						host, endpoint := randServer()
						settings := newPlatformSettings(endpoint, platformBudgetB)
						transportB := connect.NewPlatformTransportWithTargetMode(
							ctx,
							clientStrategyB,
							clientB.RouteManager(),
							host,
							authB,
							config.transportMode,
							settings,
						)
						transportBs = append(transportBs, transportB)
						// go transportB.Run(clientB.RouteManager())
					}
					if err := waitForTestConnectPlatformTransport(ctx, transportBs, progressTimeout); err != nil {
						panic(fmt.Errorf("connect replacement client B transport: %w", err))
					}
				}

				senderWaitGroup.Add(1)
				go func() {
					defer senderWaitGroup.Done()
					for i := 0; i < burstSize; i += 1 {
						if 0 < i && i == burstSize/2 {
							fmt.Printf("pause\n")
							select {
							case <-ctx.Done():
								return
							case <-time.After(randPauseTimeout()):
							}
						}
						fmt.Printf("unpause\n")
						for j := 0; j < nackM; j += 1 {
							opts := []any{
								connect.NoAck(),
							}
							if contractTest == contractTestAsymmetric {
								opts = append(opts, connect.CompanionContract())
							}

							frame, err := connect.ToFrame(&protocol.SimpleMessage{
								MessageIndex: uint32(i*nackM + j),
								MessageCount: uint32(0),
								Content:      messageContent,
							}, connect.DefaultProtocolVersion)
							if err != nil {
								panic(err)
							}
							if !TestingSendConnectFrame(
								clientB,
								frame,
								connect.Id(clientIdA),
								func(err error) {
									if err != nil {
										panic(err)
									}
								},
								opts...,
							) {
								return
							}
						}
						opts := []any{}
						if contractTest == contractTestAsymmetric {
							opts = append(opts, connect.CompanionContract())
						}
						frame, err := connect.ToFrame(&protocol.SimpleMessage{
							MessageIndex: uint32(i),
							MessageCount: uint32(burstSize),
							Content:      messageContent,
						}, connect.DefaultProtocolVersion)
						if err != nil {
							panic(err)
						}
						if !TestingSendConnectFrame(
							clientB,
							frame,
							connect.Id(clientIdA),
							func(err error) {
								select {
								case ackB <- err:
								default:
									panic(errors.New("Ack overflow."))
								}
							},
							opts...,
						) {
							return
						}
					}
				}()

				// 	sendToA(burstSize - 1)
				// }()
				// messagesToA := []*Message{}
				nackACount := 0
				for i := 0; i < burstSize; {
					message, ok := receiveTestConnectApplication(receiveA, progressTimeout, hasApplicationMessages)
					if !ok {
						failProgress("B->A receive")
					}
					// messagesToB = append(messagesToB, message)

					// check in order
					for _, message := range message.messages {
						if 0 < message.messageCount {
							connect.AssertEqual(t, uint32(burstSize), message.messageCount)
							connect.AssertEqual(t, uint32(i), message.messageIndex)
							i += 1
						} else {
							nackACount += 1
						}
					}
				}
				endTime = time.Now().Add(1 * time.Second)
				for nackACount < nackM*burstSize {
					timeout := endTime.Sub(time.Now())
					if timeout <= 0 {
						break
					}
					select {
					case message := <-receiveA:
						// messagesToB = append(messagesToB, message)

						// check in order
						for _, message := range message.messages {
							if 0 < message.messageCount {
								t.Fatal("Unexpected ack message.")
							} else {
								nackACount += 1
							}
						}
					case <-time.After(timeout):
					}
				}
				if nackACount != nackM*burstSize {
					fmt.Printf("A dropped nacks: %d <> %d\n", nackACount, nackM*burstSize)
					nackDroppedByteCount += messageContentSize * ByteCount(nackM*burstSize-nackACount)
				}
				for i := 0; i < burstSize; i += 1 {
					select {
					case err := <-ackB:
						connect.AssertEqual(t, err, nil)
					case <-time.After(progressTimeout):
						failProgress("B->A acknowledgement")
					}
				}
				select {
				case <-ackB:
					panic(errors.New("Too many acks."))
				default:
				}
				// check in order
				// for i, message := range messagesToA {
				// 	for _, frame := range message.frames {
				// 		simpleMessage := connect.RequireFromFrame(frame).(*protocol.SimpleMessage)
				// 		connect.AssertEqual(t, uint32(i), simpleMessage.MessageIndex)
				// 	}
				// }

				// every live sequence, whatever its companion and stream class
				// and encryption session
				readQueues := func() testConnectQueuesSnapshot {
					return testConnectQueuesSnapshot{
						resendA:  newTestConnectQueueSnapshot(clientA.ResendQueues(connect.Id(clientIdB))),
						resendB:  newTestConnectQueueSnapshot(clientB.ResendQueues(connect.Id(clientIdA))),
						receiveA: newTestConnectQueueSnapshot(clientA.ReceiveQueues(connect.Id(clientIdB))),
						receiveB: newTestConnectQueueSnapshot(clientB.ReceiveQueues(connect.Id(clientIdA))),
					}
				}
				queues := readQueues()
				// B's last message was acknowledged just now, so its sequence is
				// live on both sides. A lookup that finds none would pass as empty.
				connect.AssertNotEqual(t, queues.resendB.sequenceCount, 0)
				connect.AssertNotEqual(t, queues.receiveA.sequenceCount, 0)
				if contractTest != contractTestNone || config.enableEncryption || config.forceStream {
					var err error
					queues, err = waitForTestConnectControlDrain(ctx, progressTimeout, config.enableEncryption, config.forceStream, readQueues)
					if err != nil {
						t.Fatalf("control messages did not settle: %v", err)
					}
				}

				connect.AssertEqual(t, queues.resendA.messageTypes, nil)
				connect.AssertEqual(t, queues.resendA.itemCount, 0)
				connect.AssertEqual(t, queues.resendA.byteCount, ByteCount(0))

				connect.AssertEqual(t, queues.resendB.messageTypes, nil)
				connect.AssertEqual(t, queues.resendB.itemCount, 0)
				connect.AssertEqual(t, queues.resendB.byteCount, ByteCount(0))

				connect.AssertEqual(t, queues.receiveA.messageTypes, nil)
				connect.AssertEqual(t, queues.receiveA.itemCount, 0)
				connect.AssertEqual(t, queues.receiveA.byteCount, ByteCount(0))

				connect.AssertEqual(t, queues.receiveB.messageTypes, nil)
				connect.AssertEqual(t, queues.receiveB.itemCount, 0)
				connect.AssertEqual(t, queues.receiveB.byteCount, ByteCount(0))
			}
		}
	}

	// clientA.Cancel()
	// clientB.Cancel()

	// close(receiveA)
	// close(receiveB)

	select {
	case <-time.After(5 * time.Second):
	}

	clientA.Flush()
	clientB.Flush()

	select {
	case <-time.After(5 * time.Second):
	}

	cleanup()

	connect.AssertEqual(
		t,
		ByteCount(0),
		clientA.ContractManager().LocalStats().ContractOpenByteCount(),
	)
	connect.AssertEqual(
		t,
		ByteCount(0),
		clientB.ContractManager().LocalStats().ContractOpenByteCount(),
	)

	// these contracts were queued in the contract manager
	// and should be partially closed by the source.
	// The source's close-contract control messages land asynchronously (with
	// retries under chaos transport churn), so a fixed settle can race a close
	// that is still in flight — poll until every remaining partial close is a
	// tolerated party (checkpoint/source, closed here) or the other side's
	// close completes the contract. A close that never lands still fails at
	// the deadline.
	var contractIdPartialClosePartiesAToB map[server.Id]model.ContractParty
	var contractIdPartialClosePartiesBToA map[server.Id]model.ContractParty
	partialCloseErr := TestingWaitForConnectCondition(ctx, 30*time.Second, 500*time.Millisecond, func(ctx context.Context) (bool, string) {
		contractIdPartialClosePartiesAToB = model.GetOpenContractIdsWithPartialClose(ctx, clientIdA, clientIdB)
		contractIdPartialClosePartiesBToA = model.GetOpenContractIdsWithPartialClose(ctx, clientIdB, clientIdA)

		// note ContractPartySource is for contracts that were queued up and never used
		for contractId, party := range contractIdPartialClosePartiesAToB {
			if party == model.ContractPartyCheckpoint || party == model.ContractPartySource {
				model.CloseContract(ctx, contractId, clientIdB, 0, false)
				delete(contractIdPartialClosePartiesAToB, contractId)
			} else {
				fmt.Printf("A->B PARTY: %s %s\n", contractId, party)
			}
		}
		for contractId, party := range contractIdPartialClosePartiesBToA {
			if party == model.ContractPartyCheckpoint || party == model.ContractPartySource {
				model.CloseContract(ctx, contractId, clientIdA, 0, false)
				delete(contractIdPartialClosePartiesBToA, contractId)
			} else {
				fmt.Printf("B->A PARTY: %s %s\n", contractId, party)
			}
		}

		return len(contractIdPartialClosePartiesAToB) == 0 && len(contractIdPartialClosePartiesBToA) == 0,
			fmt.Sprintf("partial closes A->B=%v B->A=%v", contractIdPartialClosePartiesAToB, contractIdPartialClosePartiesBToA)
	})
	if partialCloseErr != nil {
		t.Fatalf("contracts did not settle: %v", partialCloseErr)
	}

	connect.AssertEqual(t, len(contractIdPartialClosePartiesAToB), 0)
	connect.AssertEqual(t, len(contractIdPartialClosePartiesBToA), 0)

	// FIXME what are these other contracts?
	// for _, party := range contractIdPartialClosePartiesAToB {
	// 	connect.AssertEqual(t, model.ContractPartySource, party)
	// }
	// for _, party := range contractIdPartialClosePartiesBToA {
	// 	connect.AssertEqual(t, model.ContractPartySource, party)
	// }

	flushedContractIdsA := []server.Id{}
	for _, contractId := range clientA.ContractManager().Flush(false) {
		flushedContractIdsA = append(flushedContractIdsA, server.Id(contractId))
	}
	flushedContractIdsB := []server.Id{}
	for _, contractId := range clientB.ContractManager().Flush(false) {
		flushedContractIdsB = append(flushedContractIdsB, server.Id(contractId))
	}

	// SendSequence now flushes pending contracts when closed
	// it's normal to have one pending contract per sequence due the predictive queueing of contracts
	connect.AssertEqual(t, len(flushedContractIdsA), 0)
	connect.AssertEqual(t, len(flushedContractIdsB), 0)

	// if e := len(contractIdPartialClosePartiesAToB) - len(flushedContractIdsA); 1 < e {
	// 	connect.AssertEqual(t, len(flushedContractIdsA), len(contractIdPartialClosePartiesAToB))
	// }
	// for _, contractId := range flushedContractIdsA {
	// 	party, ok := contractIdPartialClosePartiesAToB[contractId]
	// 	connect.AssertEqual(t, true, ok)
	// 	connect.AssertEqual(t, model.ContractPartySource, party)
	// }
	// if e := len(contractIdPartialClosePartiesBToA) - len(flushedContractIdsB); 1 < e {
	// 	connect.AssertEqual(t, len(flushedContractIdsB), len(contractIdPartialClosePartiesBToA))
	// }
	// for _, contractId := range flushedContractIdsB {
	// 	party, ok := contractIdPartialClosePartiesBToA[contractId]
	// 	connect.AssertEqual(t, true, ok)
	// 	connect.AssertEqual(t, model.ContractPartySource, party)
	// }

	localStatsA := clientA.ContractManager().LocalStats()
	localStatsB := clientB.ContractManager().LocalStats()

	byteCountA := (localStatsA.ContractCloseByteCount + localStatsB.ReceiveContractCloseByteCount) / 2
	byteCountB := (localStatsB.ContractCloseByteCount + localStatsA.ReceiveContractCloseByteCount) / 2

	fmt.Printf("Net nack dropped bytes = %d\n", nackDroppedByteCount)
	byteCountEquivalent := func(a ByteCount, b ByteCount) {
		// because of resets and dropped nacks there may be some small discrepancy
		// (see note at top about messages closer to the contract size getting dropped more frequenctly)
		threshold := 64*model.Mib + nackDroppedByteCount
		e := a - b
		if e < -threshold || threshold < e {
			connect.AssertEqual(t, a, b)
		}
	}

	switch contractTest {
	case contractTestNone:
		// no balance deducted
		byteCountEquivalent(
			initialTransferBalance,
			model.GetActiveTransferBalanceByteCount(ctx, networkIdA),
		)
		byteCountEquivalent(
			initialTransferBalance,
			model.GetActiveTransferBalanceByteCount(ctx, networkIdB),
		)
	case contractTestSymmetric:
		// a and b each have 1x balance deducted

		byteCountEquivalent(
			initialTransferBalance-
				byteCountA-
				standardContractTransferByteCount*ByteCount(len(contractIdPartialClosePartiesAToB)),
			model.GetActiveTransferBalanceByteCount(ctx, networkIdA),
		)
		byteCountEquivalent(
			initialTransferBalance-
				byteCountB-
				standardContractTransferByteCount*ByteCount(len(contractIdPartialClosePartiesBToA)),
			model.GetActiveTransferBalanceByteCount(ctx, networkIdB),
		)

	case contractTestAsymmetric:
		// a has 2x balance deducted and b has no balance deducted

		byteCountEquivalent(
			initialTransferBalance-
				byteCountA-
				standardContractTransferByteCount*ByteCount(len(contractIdPartialClosePartiesAToB))-
				byteCountB-
				standardContractTransferByteCount*ByteCount(len(contractIdPartialClosePartiesBToA)),
			model.GetActiveTransferBalanceByteCount(ctx, networkIdA),
		)
		byteCountEquivalent(
			initialTransferBalance,
			model.GetActiveTransferBalanceByteCount(ctx, networkIdB),
		)
	}
}

func printAllStacks() {
	b := make([]byte, 128*1024*1024)
	n := runtime.Stack(b, true)
	fmt.Printf("ALL STACKS: %s\n", string(b[0:n]))
}

type controllerOutOfBandControl struct {
	ctx                     context.Context
	clientId                server.Id
	contractManagerSettings *connect.ContractManagerSettings
}

func Testing_NewControllerOutOfBandControl(
	ctx context.Context,
	clientId server.Id,
	contractManagerSettings *connect.ContractManagerSettings,
) connect.OutOfBandControl {
	return &controllerOutOfBandControl{
		ctx:                     ctx,
		clientId:                clientId,
		contractManagerSettings: contractManagerSettings,
	}
}

func (self *controllerOutOfBandControl) SendControl(frames []*protocol.Frame, callback func(resultFrames []*protocol.Frame, err error)) {
	// recover panics (e.g. a canceled ctx raised out of the db layer at test
	// teardown) instead of crashing the test binary
	go server.HandleError(func() {
		defer func() {
			for _, frame := range frames {
				connect.MessagePoolReturn(frame.MessageBytes)
			}
		}()
		resultFrames, err := controller.ConnectControlFrames(self.ctx, self.clientId, frames, self.contractManagerSettings)
		defer func() {
			for _, frame := range resultFrames {
				connect.MessagePoolReturn(frame.MessageBytes)
			}
		}()
		if callback != nil {
			callback(resultFrames, err)
		}
	})
}
