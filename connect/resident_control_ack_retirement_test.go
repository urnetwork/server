package connect

import (
	"context"
	clientconnect "github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A real sender ACK is not proof of controller application if teardown drops
// a queued pack. The parked first operation is an exact dependency barrier;
// no sleeps, database, customer traffic or remote contact are used.
func TestResidentAcknowledgedControlQueueSurvivesTransportClose(t *testing.T) {
	testResidentAcknowledgedControlQueueSurvivesRetirement(t, false)
}

func TestResidentAcknowledgedControlQueueSurvivesIdleExpiry(t *testing.T) {
	testResidentAcknowledgedControlQueueSurvivesRetirement(t, true)
}

func testResidentAcknowledgedControlQueueSurvivesRetirement(t *testing.T, idleExpiry bool) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer testCancel()
	exchangeCtx, exchangeCancel := context.WithCancel(context.Background())
	settings := DefaultExchangeSettings()
	exchange := &Exchange{
		ctx:            exchangeCtx,
		cancel:         exchangeCancel,
		settings:       settings,
		residents:      map[server.Id]*Resident{},
		connections:    map[server.Id]map[server.Id]context.CancelFunc{},
		drainedClients: map[server.Id]struct{}{},
	}
	residentCtx, residentCancel := context.WithCancel(exchangeCtx)
	clientSettings := clientconnect.DefaultClientSettingsWithBufferSize(settings.ExchangeBufferSize)
	clientSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	clientSettings.ControlPingTimeout = 0
	clientSettings.Log = clientconnect.NewNoopLogger()
	residentClient := clientconnect.NewClient(
		residentCtx,
		clientconnect.ControlId,
		clientconnect.NewNoContractClientOob(),
		clientSettings,
	)
	clientId := server.NewId()
	residentClient.ContractManager().AddNoContractPeer(clientconnect.Id(clientId))
	residentController := newResidentController(
		residentCtx,
		clientId,
		nil,
		settings,
	)
	resident := &Resident{
		ctx:                residentCtx,
		cancel:             residentCancel,
		exchange:           exchange,
		clientId:           clientId,
		instanceId:         server.NewId(),
		residentId:         server.NewId(),
		client:             residentClient,
		residentController: residentController,
		transports:         map[*clientTransport]bool{},
		forwards:           map[server.Id]*ResidentForward{},
		controlLimiter:     newLimiter(residentCtx, 0),
		clientForwardUnsub: func() {},
	}
	resident.startClientCallbackWorkers()
	resident.clientReceiveUnsub = residentClient.AddReceiveCallback(func(source clientconnect.TransferPath, frames []*protocol.Frame, peer clientconnect.Peer) {
		// Count only this control's two explicit frames. The SDK constructor
		// can independently publish ClientKey before or after route attachment;
		// counting that announcement made an otherwise correct join flaky.
		for _, frame := range frames {
			if frame.MessageType == protocol.MessageType_TestSimpleMessage || frame.MessageType == protocol.MessageType_TransferControlPing {
				resident.handleClientReceive(source, []*protocol.Frame{frame}, peer)
			}
		}
	})
	exchange.residents[clientId] = resident

	residentSend, residentReceive, closeTransport, err := resident.AddTransport()
	if err != nil {
		t.Fatal(err)
	}
	sourceCtx, sourceCancel := context.WithCancel(context.Background())
	sourceClient := clientconnect.NewClient(
		sourceCtx,
		clientconnect.Id(clientId),
		clientconnect.NewNoContractClientOob(),
		clientSettings,
	)
	sourceClient.ContractManager().AddNoContractPeer(clientconnect.ControlId)
	sourceSendTransport := clientconnect.NewSendGatewayTransport()
	sourceReceiveTransport := clientconnect.NewReceiveGatewayTransport()
	// stopped after the deferred cleanup below has closed the source client
	sourceSendRoute, stopSourceSend := residentReceive.peerSendRouteForTest()
	defer stopSourceSend()
	sourceReceiveRoute, sourceReceiveQueue := residentSend.peerReceiveRouteForTest()
	sourceClient.RouteManager().UpdateTransport(
		sourceSendTransport,
		[]clientconnect.Route{sourceSendRoute},
	)
	sourceClient.RouteManager().UpdateTransportWithProperties(
		sourceReceiveTransport,
		[]clientconnect.Route{sourceReceiveRoute},
		clientconnect.TransferCarrierProperties{RouteQueue: sourceReceiveQueue},
	)

	callbackEntered := make(chan struct{})
	releaseCallback := make(chan struct{})
	callbackReturned := make(chan struct{})
	clientJoinEntered := make(chan struct{})
	var handled atomic.Int32
	var callbackOnce sync.Once
	var releaseOnce sync.Once
	var clientJoinOnce sync.Once
	residentController.beforeHandleControlFramesForTest = func() {
		handled.Add(1)
		callbackOnce.Do(func() {
			close(callbackEntered)
			<-releaseCallback
			close(callbackReturned)
		})
	}
	resident.beforeClientCloseJoinForTest = func() {
		clientJoinOnce.Do(func() { close(clientJoinEntered) })
	}

	exchange.residentWorkers.Add(1)
	go func() {
		defer exchange.residentWorkers.Done()
		<-resident.Done()
		exchange.closeResidentAndWait(resident)
	}()
	defer func() {
		releaseOnce.Do(func() { close(releaseCallback) })
		sourceClient.RouteManager().RemoveTransport(sourceSendTransport)
		sourceClient.RouteManager().RemoveTransport(sourceReceiveTransport)
		sourceCancel()
		sourceClient.CloseAndWait(testCtx)
		closeTransport()
		exchange.Close()
		residentController.Close()
		exchange.WaitForIdle(testCtx)
	}()

	frame := clientconnect.RequireToFrameWithDefaultProtocolVersion(
		&protocol.SimpleMessage{Content: "resident controller close ordering"},
	)
	if !sourceClient.SendWithTimeout(
		frame,
		clientconnect.ControlId,
		nil,
		time.Second,
	) {
		clientconnect.MessagePoolReturn(frame.MessageBytes)
		t.Fatal("source client did not admit resident control frame")
	}
	select {
	case <-callbackEntered:
	case <-testCtx.Done():
		t.Fatalf("resident control callback did not enter: %v", testCtx.Err())
	}

	// The second native transfer is ACKed while the first controller operation
	// is held. Its callback has completed admission into the resident queue.
	secondAck := make(chan error, 1)
	second := clientconnect.RequireToFrameWithDefaultProtocolVersion(&protocol.ControlPing{})
	if !sourceClient.SendWithTimeout(second, clientconnect.ControlId,
		func(err error) { secondAck <- err }, time.Second) {
		clientconnect.MessagePoolReturn(second.MessageBytes)
		t.Fatal("second control was not admitted")
	}
	select {
	case err := <-secondAck:
		if err != nil {
			t.Fatal("second control did not receive successful ACK", err)
		}
	case <-testCtx.Done():
		t.Fatal("second control did not ACK before teardown")
	}
	if handled.Load() != 1 {
		t.Fatal("blocked first operation did not preserve ordered queue")
	}

	if idleExpiry {
		// The control queue is ACKed and held before the watcher sees an
		// expired resident. Use its actual cancellation/retirement path while
		// keeping the exchange lifetime live through that observation.
		resident.lastActivityNanos.Store(time.Now().Add(-settings.ExchangeResidentTtl).UnixNano())
		idleDone := make(chan struct{})
		go func() { defer close(idleDone); resident.runIdleWatcher() }()
		select {
		case <-idleDone:
		case <-testCtx.Done():
			t.Fatal("idle watcher did not retire the expired resident")
		}
		if exchange.ctx.Err() != nil {
			t.Fatal("idle resident canceled its exchange")
		}
	}
	exchange.Close()
	idleResult := make(chan bool, 1)
	go func() {
		idleResult <- exchange.WaitForIdle(testCtx)
	}()
	select {
	case <-clientJoinEntered:
	case <-testCtx.Done():
		t.Fatalf("resident close did not reach client join: %v", testCtx.Err())
	}
	if err := residentController.ctx.Err(); err != nil {
		t.Fatalf("controller context canceled before admitted callback joined: %v", err)
	}
	select {
	case result := <-idleResult:
		t.Fatalf("exchange idle returned before controller callback release: %t", result)
	default:
	}

	releaseOnce.Do(func() { close(releaseCallback) })
	select {
	case <-callbackReturned:
	case <-testCtx.Done():
		t.Fatalf("resident control callback did not return: %v", testCtx.Err())
	}
	select {
	case result := <-idleResult:
		if !result {
			t.Fatal("exchange idle deadline expired after controller callback release")
		}
	case <-testCtx.Done():
		t.Fatalf("exchange did not join resident controller callback: %v", testCtx.Err())
	}
	if got := handled.Load(); got != 2 {
		t.Fatalf("successful transfer ACK lost queued control during retirement: applied_batches=%d want=2", got)
	}

	if err := residentController.ctx.Err(); err == nil {
		t.Fatal("controller context remained live after resident client join")
	}
}

// A receive sequence of the resident's client can be between taking a control
// and handing it over when the resident retires. What it hands over then is
// acknowledged like any other, so the retiring resident must apply it: a lost
// provide registration leaves the client without permission for good. The held
// callback is the exact barrier; no sleeps or database are used.
func TestResidentAppliesControlDeliveredWhileRetiring(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer testCancel()
	settings := DefaultExchangeSettings()
	resident := newResidentCallbackLifecycleFixture(t, testCtx, settings)
	resident.client.ContractManager().AddNoContractPeer(clientconnect.Id(resident.clientId))
	var handled atomic.Int32
	resident.residentController.beforeHandleControlFramesForTest = func() { handled.Add(1) }

	delivering := make(chan struct{})
	release := make(chan struct{})
	var deliveringOnce sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	resident.clientReceiveUnsub = resident.client.AddReceiveCallback(func(source clientconnect.TransferPath, frames []*protocol.Frame, peer clientconnect.Peer) {
		for _, frame := range frames {
			// the client also announces its own key; only this test's control counts
			if frame.MessageType == protocol.MessageType_TestSimpleMessage {
				deliveringOnce.Do(func() { close(delivering) })
				<-release
				resident.handleClientReceive(source, []*protocol.Frame{frame}, peer)
			}
		}
	})
	residentSend, residentReceive, closeTransport, err := resident.AddTransport()
	if err != nil {
		t.Fatal(err)
	}

	sourceSettings := clientconnect.DefaultClientSettings()
	sourceSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	sourceSettings.ControlPingTimeout = 0
	sourceSettings.Log = clientconnect.NewNoopLogger()
	sourceClient := clientconnect.NewClient(
		testCtx,
		clientconnect.Id(resident.clientId),
		clientconnect.NewNoContractClientOob(),
		sourceSettings,
	)
	sourceClient.ContractManager().AddNoContractPeer(clientconnect.ControlId)
	sourceSendTransport := clientconnect.NewSendGatewayTransport()
	sourceReceiveTransport := clientconnect.NewReceiveGatewayTransport()
	// stopped after the deferred cleanup below has closed the source client
	sourceSendRoute, stopSourceSend := residentReceive.peerSendRouteForTest()
	defer stopSourceSend()
	sourceReceiveRoute, sourceReceiveQueue := residentSend.peerReceiveRouteForTest()
	sourceClient.RouteManager().UpdateTransport(sourceSendTransport, []clientconnect.Route{sourceSendRoute})
	sourceClient.RouteManager().UpdateTransportWithProperties(
		sourceReceiveTransport,
		[]clientconnect.Route{sourceReceiveRoute},
		clientconnect.TransferCarrierProperties{RouteQueue: sourceReceiveQueue},
	)
	defer func() {
		unblock()
		sourceClient.RouteManager().RemoveTransport(sourceSendTransport)
		sourceClient.RouteManager().RemoveTransport(sourceReceiveTransport)
		sourceClient.CloseAndWait(testCtx)
		resident.CloseAndWait(testCtx)
		closeTransport()
	}()

	acked := make(chan error, 1)
	frame := clientconnect.RequireToFrameWithDefaultProtocolVersion(
		&protocol.SimpleMessage{Content: "control delivered while retiring"},
	)
	if !sourceClient.SendWithTimeout(frame, clientconnect.ControlId, func(err error) { acked <- err }, time.Second) {
		clientconnect.MessagePoolReturn(frame.MessageBytes)
		t.Fatal("the control was not admitted")
	}
	select {
	case <-delivering:
	case <-testCtx.Done():
		t.Fatal("the control did not reach the resident's client")
	}

	resident.Close()
	unblock()
	if err := resident.CloseAndWait(testCtx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-acked:
		if err != nil {
			t.Fatal("the control was not acknowledged", err)
		}
	case <-testCtx.Done():
		t.Fatal("the control was not acknowledged")
	}
	if got := handled.Load(); got != 1 {
		t.Fatalf("the retiring resident acknowledged a control and applied it %d times, want 1", got)
	}
}
