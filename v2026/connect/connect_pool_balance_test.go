package connect

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// TestExchangeRelayPoolBalance drives real client-to-client traffic through a real
// exchange (the server relay: transport -> resident -> forward -> resident ->
// transport) and asserts that after teardown every connect message-pool buffer is
// returned and the relay's goroutines return to baseline.
//
// This is the server-side counterpart to the connect library's
// TestMultiClientLifecyclePoolBalance / TestClientClosePoolBalance. The relay's
// forward path (resident callback ingress plus its owned worker) hands each frame off across goroutines
// and the exchange connection, so a lost MessagePoolReturn there degrades the
// process-wide pool reuse under sustained relaying -- invisible to heap checks
// because the GC collects the orphaned buffers. taken-returned returning to baseline
// after a load+teardown cycle is the signal.
//
// Requires the test DB env (WARP_ENV=local + postgres/redis/vault), like the rest of
// this package; skipped under -short.
func TestExchangeRelayPoolBalance(t *testing.T) {
	runExchangeRelayPoolBalance(t, localDeliveryTestTcp, false)
}

// The same relay with both transports and both forwards delivered in process:
// every resident shares the one exchange, so each attaches in memory.
func TestExchangeRelayPoolBalanceInProcess(t *testing.T) {
	runExchangeRelayPoolBalance(t, localDeliveryTestInProcess, false)
}

// The in-process relay with the destination's admission held after its
// resident record is written and before the exchange publishes the resident,
// the window a slow profile read opens. A forward that looks the record up in
// that window dials by design (resident_local_forward.go), which the in-process
// count fails as a fallback. The relay waits for both publishes before its
// first send, so both forwards attach in process. A forward's dial to the
// destination also ends the hold, so a relay that sends in the window fails on
// the count instead of hanging.
func TestExchangeRelayPoolBalanceInProcessDestinationPublishedLate(t *testing.T) {
	runExchangeRelayPoolBalance(t, localDeliveryTestInProcess, true)
}

func runExchangeRelayPoolBalance(t *testing.T, delivery localDeliveryTestMode, holdDestinationAdmission bool) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testExchangeRelayPoolBalance(t, delivery, holdDestinationAdmission)
	})
}

// Waits until each client's resident is published in exchange, on the change
// channel the accept path waits on. beforeWait, when set, runs before each wait
// for a resident that is not published yet.
func awaitPublishedResidents(t testing.TB, exchange *Exchange, beforeWait func(), clientIds ...server.Id) {
	t.Helper()
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	for _, clientId := range clientIds {
		for {
			resident, _, residentChanged := exchange.matchResidentGeneration(clientId, server.Id{})
			if resident != nil {
				break
			}
			if beforeWait != nil {
				beforeWait()
			}
			select {
			case <-residentChanged:
			case <-timeout.C:
				t.Fatalf("the resident of %s was not published", clientId)
			}
		}
	}
}

func testExchangeRelayPoolBalance(t testing.TB, delivery localDeliveryTestMode, holdDestinationAdmission bool) {
	os.Setenv("WARP_SERVICE", "test")
	os.Setenv("WARP_BLOCK", "test")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const (
		service = "connect"
		block   = "test"
		host    = "host0"

		messageContentSize = ByteCount(1024)
		warmupMessages     = 8
		loadMessages       = 200

		goroutineBaselineTolerance = 12
		poolTolerance              = 16
	)

	framerMaxMessageLen := max(
		2*int(messageContentSize),
		int(connect.DefaultClientSettings().MinimumMessageLenLimit()),
	)

	routes := map[string]string{host: "127.0.0.1"}

	// --- exchange + connect handler + http server ---
	exchangeSettings := DefaultExchangeSettings()
	exchangeSettings.ExchangeBufferSize = 0
	exchangeSettings.ToClientBufferSize = 0
	exchangeSettings.FromClientBufferSize = 0
	exchangeSettings.ForwardBufferSize = 0
	// Only the owned sender worker waits; Client callback admission stays zero-wait.
	exchangeSettings.ForwardTimeout = exchangeSettings.WriteTimeout
	exchangeSettings.ExchangeResidentTtl = 5 * time.Second
	exchangeSettings.ForwardIdleTimeout = 5 * time.Second
	exchangeSettings.FramerSettings.MaxMessageLen = framerMaxMessageLen
	exchangeSettings.ForwardEnforceActiveContracts = false
	delivery.apply(exchangeSettings)

	exchangeListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("exchange listener: %v", err)
	}
	exchangePort := exchangeListener.Addr().(*net.TCPAddr).Port
	hostToServicePorts := map[int]int{exchangePort: exchangePort}
	exchange := NewExchangeWithListeners(
		ctx,
		host,
		service,
		block,
		hostToServicePorts,
		routes,
		exchangeSettings,
		map[int]net.Listener{exchangePort: exchangeListener},
	)
	delivery.requireExchange(t, exchange)
	localLinksBefore := snapshotLocalLinkCounts()

	httpListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("connect listener: %v", err)
	}
	port := httpListener.Addr().(*net.TCPAddr).Port
	handlerSettings := DefaultConnectHandlerSettings()
	handlerSettings.ListenH3Port = 0
	handlerSettings.ListenDnsPort = 0
	handlerSettings.EnableProxyProtocol = false
	handlerSettings.FramerSettings.MaxMessageLen = framerMaxMessageLen
	handlerSettings.TransportTlsSettings.EnableSelfSign = true
	handlerSettings.TransportTlsSettings.DefaultHostName = "127.0.0.1"
	handlerSettings.ConnectionAnnounceTimeout = 0
	handlerSettings.ConnectionRateLimitSettings.BurstConnectionCount = 1000
	connectHandler := NewConnectHandler(ctx, server.NewId(), exchange, handlerSettings)

	httpRoutes := []*router.Route{
		router.NewRoute("GET", "/status", router.WarpStatus),
		router.NewRoute("GET", "/", connectHandler.Connect),
	}
	httpServer := &http.Server{
		Handler: router.NewRouter(ctx, httpRoutes),
	}
	go httpServer.Serve(httpListener)

	// --- two clients, no-contract peers (avoids balance-code / provide-mode setup;
	// the relay forward path is exercised the same way) ---
	newClientSettings := func() *connect.ClientSettings {
		s := connect.DefaultClientSettings()
		s.SendBufferSettings.SequenceBufferSize = 0
		s.SendBufferSettings.AckBufferSize = 0
		s.ReceiveBufferSettings.SequenceBufferSize = 0
		s.ReceiveBufferSettings.AckCompressTimeout = 0
		s.ForwardBufferSettings.SequenceBufferSize = 0
		s.ContractManagerSettings = connect.DefaultContractManagerSettingsNoNetworkEvents()
		s.ControlPingTimeout = 30 * time.Second
		return s
	}

	clientIdA := server.NewId()
	clientIdB := server.NewId()

	// B's admission waits between its record and its publish until the relay's
	// wait for the residents runs, or until a forward dials B
	var destinationHeld chan struct{}
	var releaseDestination func()
	if holdDestinationAdmission {
		destinationHeld = make(chan struct{})
		release := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		releaseDestination = func() {
			releaseOnce.Do(func() { close(release) })
		}
		defer releaseDestination()
		exchange.beforeResidentProfileForTest = func(resident *Resident) {
			if resident.clientId != clientIdB {
				return
			}
			heldOnce.Do(func() { close(destinationHeld) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		exchange.beforeForwardDialForTest = func(header ExchangeHeader) {
			if header.ClientId == clientIdB {
				releaseDestination()
			}
		}
	}
	clientAInstanceId := server.NewId()
	clientBInstanceId := server.NewId()

	clientSettingsA := newClientSettings()
	clientSettingsB := newClientSettings()

	clientA := connect.NewClient(ctx, connect.Id(clientIdA), Testing_NewControllerOutOfBandControl(ctx, clientIdA, clientSettingsA.ContractManagerSettings), clientSettingsA)
	clientB := connect.NewClient(ctx, connect.Id(clientIdB), Testing_NewControllerOutOfBandControl(ctx, clientIdB, clientSettingsB.ContractManagerSettings), clientSettingsB)

	// networks + devices so the transport auth validates
	networkIdA := server.NewId()
	userIdA := server.NewId()
	deviceIdA := server.NewId()
	model.Testing_CreateNetwork(ctx, networkIdA, "poolBalanceA", userIdA)
	model.Testing_CreateDevice(ctx, networkIdA, deviceIdA, clientIdA, "a", "a")

	networkIdB := server.NewId()
	userIdB := server.NewId()
	deviceIdB := server.NewId()
	model.Testing_CreateNetwork(ctx, networkIdB, "poolBalanceB", userIdB)
	model.Testing_CreateDevice(ctx, networkIdB, deviceIdB, clientIdB, "b", "b")

	receiveA := make(chan struct{}, 1<<16)
	receiveB := make(chan struct{}, 1<<16)
	clientA.AddReceiveCallback(func(source connect.TransferPath, frames []*protocol.Frame, peer connect.Peer) {
		for range frames {
			receiveA <- struct{}{}
		}
	})
	clientB.AddReceiveCallback(func(source connect.TransferPath, frames []*protocol.Frame, peer connect.Peer) {
		for range frames {
			receiveB <- struct{}{}
		}
	})

	clientA.ContractManager().AddNoContractPeer(connect.Id(clientIdB))
	clientB.ContractManager().AddNoContractPeer(connect.Id(clientIdA))

	newTransport := func(clientStrategy *connect.ClientStrategy, routeManager *connect.RouteManager, networkId server.Id, userId server.Id, deviceId server.Id, clientId server.Id, instanceId server.Id) *connect.PlatformTransport {
		byJwt := session.NewByJwt(networkId, userId, "poolBalance", false, false).Client(deviceId, clientId)
		auth := &connect.ClientAuth{
			ByJwt:      byJwt.Testing_Sign(),
			InstanceId: connect.Id(instanceId),
			AppVersion: "0.0.0",
		}
		settings := connect.DefaultPlatformTransportSettings()
		settings.QuicTlsConfig.InsecureSkipVerify = true
		settings.H3Port = 0
		settings.DnsPort = 0
		settings.FramerSettings.MaxMessageLen = framerMaxMessageLen
		return connect.NewPlatformTransportWithTargetMode(
			ctx,
			clientStrategy,
			routeManager,
			fmt.Sprintf("ws://127.0.0.1:%d", port),
			auth,
			connect.TransportModeH1,
			settings,
		)
	}

	clientStrategyA := connect.NewClientStrategyWithDefaults(ctx)
	clientStrategyB := connect.NewClientStrategyWithDefaults(ctx)
	transportA := newTransport(clientStrategyA, clientA.RouteManager(), networkIdA, userIdA, deviceIdA, clientIdA, clientAInstanceId)
	transportB := newTransport(clientStrategyB, clientB.RouteManager(), networkIdB, userIdB, deviceIdB, clientIdB, clientBInstanceId)

	if holdDestinationAdmission {
		select {
		case <-destinationHeld:
		case <-time.After(30 * time.Second):
			t.Fatal("the destination's admission did not reach its hold")
		}
		// the window: B's record is readable, B is not published, and an
		// in-process attach to the record's generation is refused, so a
		// forward that looks B up now dials
		record := model.GetResidentForClient(ctx, clientIdB, 0)
		if record == nil || exchange.localResident(clientIdB) != nil {
			t.Fatalf("the held admission is not between its record and its publish: record=%t published=%t", record != nil, exchange.localResident(clientIdB) != nil)
		}
		if link := exchange.attachLocalForward(ctx, ExchangeHeader{ClientId: clientIdB, ResidentId: record.ResidentId, Op: ExchangeOpForward}); link != nil {
			t.Fatal("a forward attached in process to a resident that is not published")
		}
	}
	// A nomination writes the resident record before the exchange publishes
	// the resident, and a forward attaches in process only to a published
	// one. The first send waits for both publishes, so no forward looks up a
	// record in between and dials, which the in-process count would fail.
	awaitPublishedResidents(t, exchange, releaseDestination, clientIdA, clientIdB)

	messageContentBytes := make([]byte, messageContentSize/2)
	cryptorand.Read(messageContentBytes)
	messageContent := hex.EncodeToString(messageContentBytes)

	// send one message and wait for its receipt (round-trips the relay)
	sendAndWait := func(from *connect.Client, toClientId server.Id, recv chan struct{}) bool {
		frame, err := connect.ToFrame(&protocol.SimpleMessage{Content: messageContent}, connect.DefaultProtocolVersion)
		if err != nil {
			t.Fatalf("to frame: %v", err)
		}
		if !from.SendWithTimeout(frame, connect.Id(toClientId), func(err error) {}, 30*time.Second) {
			return false
		}
		select {
		case <-recv:
			return true
		case <-time.After(30 * time.Second):
			return false
		}
	}

	// warmup: establish the residents + forward path + reach pool steady state
	for i := 0; i < warmupMessages; i += 1 {
		sendAndWait(clientA, clientIdB, receiveB)
		sendAndWait(clientB, clientIdA, receiveA)
	}

	baseGoroutines, basePool := relaySampleStable()
	t.Logf("baseline: goroutines=%d pool-outstanding=%d", baseGoroutines, basePool)

	// load: relay many messages both directions
	delivered := 0
	for i := 0; i < loadMessages; i += 1 {
		if sendAndWait(clientA, clientIdB, receiveB) {
			delivered += 1
		}
		if sendAndWait(clientB, clientIdA, receiveA) {
			delivered += 1
		}
	}
	t.Logf("relayed %d/%d messages", delivered, loadMessages*2)
	if delivered == 0 {
		t.Fatal("no messages were relayed; the exchange relay did not work")
	}
	// both transports' residents and both forwards' destinations are in the
	// one exchange
	delivery.requireLinksSince(t, localLinksBefore, 2, 2)

	// --- teardown, then assert return-to-baseline ---
	clientA.Flush()
	clientB.Flush()
	select {
	case <-time.After(2 * time.Second):
	}
	clientA.Close()
	clientB.Close()
	transportA.Close()
	transportB.Close()
	httpServer.Close()
	exchange.Close()
	connectHandler.Close()
	cancel()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if !connectHandler.WaitForIdle(closeCtx) {
		t.Errorf("connect handlers did not finish during teardown")
	}
	closeCancel()

	finalGoroutines, finalPool := relaySampleStable()
	t.Logf("post-teardown: goroutines=%d pool-outstanding=%d", finalGoroutines, finalPool)

	if finalPool > basePool+poolTolerance {
		t.Errorf("message pool buffers not returned after relay teardown: outstanding %d -> %d (+%d, tol +%d)",
			basePool, finalPool, finalPool-basePool, poolTolerance)
	}
	if finalGoroutines > baseGoroutines+goroutineBaselineTolerance {
		t.Errorf("goroutines did not return to baseline after relay teardown: %d -> %d (tol +%d)",
			baseGoroutines, finalGoroutines, goroutineBaselineTolerance)
	}
}

// relaySampleStable forces a collection, waits for the goroutine count to settle,
// and returns the settled goroutine count and the outstanding message-pool buffer
// count (taken - returned). Outstanding buffers are returned asynchronously as
// sequences/goroutines wind down after close, so it polls to settle rather than
// sleeping a fixed duration.
func relaySampleStable() (goroutines int, poolOutstanding int64) {
	outstanding := func() int64 {
		taken, returned, _ := connect.MessagePoolCounts()
		return int64(taken) - int64(returned)
	}

	const (
		settleInterval = 100 * time.Millisecond
		settleChecks   = 6
		settleTimeout  = 30 * time.Second
	)

	runtime.GC()
	debug.FreeOSMemory()

	deadline := time.Now().Add(settleTimeout)
	prevG := runtime.NumGoroutine()
	prevP := outstanding()
	stable := 0
	for {
		select {
		case <-time.After(settleInterval):
		}
		runtime.GC()
		g := runtime.NumGoroutine()
		p := outstanding()
		if g == prevG && p == prevP {
			stable += 1
			if stable >= settleChecks {
				break
			}
		} else {
			stable = 0
			prevG = g
			prevP = p
		}
		if time.Now().After(deadline) {
			break
		}
	}

	runtime.GC()
	debug.FreeOSMemory()
	return runtime.NumGoroutine(), outstanding()
}
