// Resident exchange ownership tests isolate cancellation, timeout, delivery,
// and queued teardown without database-backed resident discovery.
package connect

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Retains one test-owned reference that becomes the final owner only after the
// production owner has returned its exact pooled message.
func retainResidentPoolWitness(message []byte) []byte {
	return clientconnect.MessagePoolShareReadOnly(message)
}

// Verifies that joined production teardown released the other exact reference.
func requireResidentPoolOwnerReturned(t testing.TB, witness []byte, description string) {
	t.Helper()
	if !clientconnect.MessagePoolReturn(witness) {
		t.Fatalf("%s did not leave the retained witness as final pool owner", description)
	}
}

// Exposes entry into the first socket read without changing its blocking edge.
type exchangeReadObservedConn struct {
	net.Conn
	readEntered chan struct{}
	readOnce    sync.Once
}

// Publishes once before delegating to the real accepted connection.
func (self *exchangeReadObservedConn) Read(buffer []byte) (int, error) {
	self.readOnce.Do(func() { close(self.readEntered) })
	return self.Conn.Read(buffer)
}

// Decorates every accepted socket with the deterministic read barrier.
type exchangeReadObservedListener struct {
	net.Listener
	readEntered chan struct{}
}

// Retains normal listener errors and wraps only successful accepts.
func (self *exchangeReadObservedListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &exchangeReadObservedConn{
		Conn:        conn,
		readEntered: self.readEntered,
	}, nil
}

// Verifies a collection of independently retained exact-message references.
func requireResidentPoolOwnersReturned(t testing.TB, witnesses [][]byte, description string) {
	t.Helper()
	for witnessIndex, witness := range witnesses {
		requireResidentPoolOwnerReturned(
			t,
			witness,
			fmt.Sprintf("%s message %d", description, witnessIndex),
		)
	}
}

// Creates only the callback-side Resident lifecycle used by queue ownership
// tests; it does not attach transports or invoke database-backed controllers.
func newResidentCallbackLifecycleFixture(
	t testing.TB,
	parentCtx context.Context,
	settings *ExchangeSettings,
) *Resident {
	t.Helper()
	residentCtx, residentCancel := context.WithCancel(parentCtx)
	clientSettings := clientconnect.DefaultClientSettings()
	clientSettings.ControlPingTimeout = 0
	clientSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	clientSettings.Log = clientconnect.NewNoopLogger()
	client := clientconnect.NewClient(
		residentCtx,
		clientconnect.ControlId,
		clientconnect.NewNoContractClientOob(),
		clientSettings,
	)
	resident := &Resident{
		ctx:        residentCtx,
		cancel:     residentCancel,
		exchange:   &Exchange{settings: settings},
		clientId:   server.NewId(),
		client:     client,
		transports: map[*clientTransport]bool{},
		forwards:   map[server.Id]*ResidentForward{},
	}
	// These fixtures isolate ownership from contract projection. Authorization
	// integration controls replace this seam with the real Redis reader.
	resident.residentContractManager = newResidentContractManager(residentCtx, residentCancel, resident.clientId, settings)
	resident.residentContractManager.readContract = residentContractReadForTest(func(context.Context, server.Id, server.Id) bool { return true })
	resident.controlLimiter = newLimiter(residentCtx, 0)
	resident.residentController = newResidentController(residentCtx, resident.clientId, nil, settings)
	resident.startClientCallbackWorkers()
	return resident
}

// A listener callback that loses the client-close race must return the frame
// that the closed client refuses instead of leaving one packet-class owner.
func TestResidentNetworkPeerSendFailureReturnsFrameOwnership(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer testCancel()
	clientSettings := clientconnect.DefaultClientSettings()
	clientSettings.ControlPingTimeout = 0
	clientSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	clientSettings.Log = clientconnect.NewNoopLogger()
	client := clientconnect.NewClient(
		testCtx,
		clientconnect.ControlId,
		clientconnect.NewNoContractClientOob(),
		clientSettings,
	)
	if err := client.CloseAndWait(testCtx); err != nil {
		t.Fatalf("close resident listener client: %v", err)
	}

	resident := &Resident{
		clientId: server.NewId(),
		client:   client,
	}
	var witness []byte
	resident.beforeListenerFrameSendForTest = func(frame *protocol.Frame) {
		if witness != nil {
			t.Fatal("resident emitted more than one reset frame")
		}
		witness = retainResidentPoolWitness(frame.MessageBytes)
	}
	resident.handleNetworkPeerEvent(&model.NetworkPeerEvent{
		NetworkPeerEventType: model.NetworkPeerEventTypeReset,
	})
	if witness == nil {
		t.Fatal("resident did not emit the reset frame")
	}
	requireResidentPoolOwnerReturned(t, witness, "refused listener frame")
}

// Resident.Run owns the stream-hop listener and does not publish completion
// until a callback admitted by that listener has returned.
func TestResidentRunJoinsStreamHopListenerCallback(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testCtx, testCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer testCancel()
		residentCtx, residentCancel := context.WithCancel(testCtx)
		settings := DefaultExchangeSettings()
		settings.StreamHopsPollInterval = time.Hour
		exchange := &Exchange{
			ctx:      residentCtx,
			cancel:   residentCancel,
			settings: settings,
		}
		clientSettings := clientconnect.DefaultClientSettings()
		clientSettings.ControlPingTimeout = 0
		clientSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
		clientSettings.Log = clientconnect.NewNoopLogger()
		client := clientconnect.NewClient(
			residentCtx,
			clientconnect.ControlId,
			clientconnect.NewNoContractClientOob(),
			clientSettings,
		)
		clientId := server.NewId()
		client.ContractManager().AddNoContractPeer(clientconnect.Id(clientId))
		resident := &Resident{
			ctx:        residentCtx,
			cancel:     residentCancel,
			exchange:   exchange,
			clientId:   clientId,
			client:     client,
			transports: map[*clientTransport]bool{},
			forwards:   map[server.Id]*ResidentForward{},
		}

		listenerStarted := make(chan struct{})
		frameCallbackEntered := make(chan struct{})
		releaseFrameCallback := make(chan struct{})
		frameCallbackReturned := make(chan struct{})
		listenerJoined := make(chan struct{})
		var listenerStartedOnce sync.Once
		var frameCallbackOnce sync.Once
		var releaseFrameCallbackOnce sync.Once
		var listenerJoinedOnce sync.Once
		defer releaseFrameCallbackOnce.Do(func() { close(releaseFrameCallback) })
		resident.afterStreamHopListenerStartForTest = func(listener *model.StreamHopListener) {
			listenerStartedOnce.Do(func() { close(listenerStarted) })
			listener.Resync()
		}
		resident.beforeListenerFrameSendForTest = func(*protocol.Frame) {
			frameCallbackOnce.Do(func() {
				close(frameCallbackEntered)
				<-releaseFrameCallback
				close(frameCallbackReturned)
			})
		}
		resident.afterStreamHopListenerCloseWaitForTest = func() {
			select {
			case <-frameCallbackReturned:
			default:
				t.Error("resident listener join completed before its callback returned")
			}
			listenerJoinedOnce.Do(func() { close(listenerJoined) })
		}

		runDone := make(chan struct{})
		go func() {
			resident.Run()
			close(runDone)
		}()
		select {
		case <-listenerStarted:
		case <-testCtx.Done():
			t.Fatalf("resident did not start stream-hop listener: %v", testCtx.Err())
		}
		select {
		case <-frameCallbackEntered:
		case <-testCtx.Done():
			t.Fatalf("resident stream-hop callback did not enter: %v", testCtx.Err())
		}

		resident.Cancel()
		releaseFrameCallbackOnce.Do(func() { close(releaseFrameCallback) })
		select {
		case <-frameCallbackReturned:
		case <-testCtx.Done():
			t.Fatalf("resident stream-hop callback did not return: %v", testCtx.Err())
		}
		select {
		case <-listenerJoined:
		case <-testCtx.Done():
			t.Fatalf("resident did not join stream-hop listener: %v", testCtx.Err())
		}
		select {
		case <-runDone:
		case <-testCtx.Done():
			t.Fatalf("resident Run did not return after listener join: %v", testCtx.Err())
		}
		if err := resident.CloseAndWait(testCtx); err != nil {
			t.Fatalf("close resident after listener join: %v", err)
		}
	})
}

// newTestingExchangeConnection creates one socket-backed connection without
// database-backed resident discovery.
func newTestingExchangeConnection(
	t *testing.T,
	op ExchangeOp,
) (*ExchangeConnection, net.Conn) {
	localConn, peerConn := net.Pipe()
	settings := DefaultExchangeSettings()
	ctx, cancel := context.WithCancel(context.Background())
	connection := &ExchangeConnection{
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		conn:          localConn,
		sendBuffer:    NewDefaultExchangeBuffer(settings),
		receiveBuffer: NewReceiveOnlyExchangeBuffer(settings),
		send:          newMessageQueue(8),
		receive:       newMessageQueue(8),
		settings:      settings,
		header:        ExchangeHeader{Op: op},
	}
	t.Cleanup(func() {
		connection.Close()
		peerConn.Close()
	})
	return connection, peerConn
}

// finishPausedAcceptSideWrite joins a failed test setup before returning the
// message from either its caller or the accept-side queue.
func finishPausedAcceptSideWrite(
	t *testing.T,
	resumeWriter func(),
	writeDone <-chan writerResult,
	message []byte,
	send *messageQueue,
) {
	t.Helper()
	resumeWriter()
	select {
	case result := <-writeDone:
		if result.err != nil || !result.success {
			clientconnect.MessagePoolReturn(message)
			return
		}
		returnQueuedPooledMessages(send)
	case <-time.After(time.Second):
		t.Error("accept-side writer did not stop during failure cleanup")
	}
}

// An already-canceled lifecycle owns priority over a writable destination, so
// the message is returned instead of being stranded in a dead peer queue.
func TestSendPooledMessageReturnsOnCanceledLifecycle(t *testing.T) {
	for caseIndex := range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		peerCtx, peerCancel := context.WithCancel(context.Background())
		if caseIndex == 0 {
			cancel()
		} else {
			peerCancel()
		}
		destination := newMessageQueue(1)
		timer := time.NewTimer(time.Hour)
		if !timer.Stop() {
			<-timer.C
		}
		message := clientconnect.MessagePoolGet(128)
		witness := retainResidentPoolWitness(message)
		result := sendPooledMessage(
			ctx.Done(),
			peerCtx.Done(),
			destination,
			message,
			timer,
			time.Second,
		)
		timer.Stop()
		cancel()
		peerCancel()
		if result != pooledMessageSendDone {
			t.Fatalf("case %d canceled send result=%d", caseIndex, result)
		}
		if destination.len() != 0 {
			t.Fatalf("case %d canceled send transferred a message", caseIndex)
		}
		requireResidentPoolOwnerReturned(
			t,
			witness,
			fmt.Sprintf("case %d canceled send", caseIndex),
		)
	}
}

// A backpressure timeout drops and returns the held message, while a
// successful offer transfers exactly one reference to the destination.
func TestSendPooledMessageTimeoutAndDeliveryOwnership(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peerCtx, peerCancel := context.WithCancel(context.Background())
	defer peerCancel()
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	// an unbuffered queue with no receiver, and a full queue that keeps its
	// messages after the first in its ring
	fullDestination := newMessageQueue(2)
	fullDestination.sendForTest(clientconnect.MessagePoolGet(1))
	fullDestination.sendForTest(clientconnect.MessagePoolGet(1))
	defer returnQueuedPooledMessages(fullDestination)
	for _, blockedDestination := range []*messageQueue{newMessageQueue(0), fullDestination} {
		timedOutMessage := clientconnect.MessagePoolGet(128)
		timedOutWitness := retainResidentPoolWitness(timedOutMessage)
		result := sendPooledMessage(
			ctx.Done(),
			peerCtx.Done(),
			blockedDestination,
			timedOutMessage,
			timer,
			time.Millisecond,
		)
		if result != pooledMessageSendDropped {
			t.Fatalf("bound %d timeout send result=%d", blockedDestination.capacity(), result)
		}
		requireResidentPoolOwnerReturned(t, timedOutWitness, "timed-out send")
	}

	destination := newMessageQueue(1)
	deliveredMessage := clientconnect.MessagePoolGet(128)
	deliveredWitness := retainResidentPoolWitness(deliveredMessage)
	result := sendPooledMessage(
		ctx.Done(),
		peerCtx.Done(),
		destination,
		deliveredMessage,
		timer,
		time.Second,
	)
	if result != pooledMessageSendDelivered {
		t.Fatalf("delivery send result=%d", result)
	}
	delivered, _ := destination.receiveForTest()
	if clientconnect.MessagePoolReturn(delivered) {
		t.Fatal("destination return bypassed the retained delivery witness")
	}
	requireResidentPoolOwnerReturned(t, deliveredWitness, "delivered send")
}

// Teardown returns every queued message for both an open channel and a closed
// channel, matching cancellation-driven and explicit-close paths.
func TestReturnReadyPooledMessagesDrainsQueuedOwnership(t *testing.T) {
	openMessages := make(chan []byte, 4)
	closedMessages := make(chan []byte, 4)
	openWitnesses := make([][]byte, 0, 3)
	closedWitnesses := make([][]byte, 0, 3)
	for range 3 {
		openMessage := clientconnect.MessagePoolGet(128)
		openWitnesses = append(openWitnesses, retainResidentPoolWitness(openMessage))
		openMessages <- openMessage
		closedMessage := clientconnect.MessagePoolGet(128)
		closedWitnesses = append(closedWitnesses, retainResidentPoolWitness(closedMessage))
		closedMessages <- closedMessage
	}
	close(closedMessages)
	returnReadyPooledMessages(openMessages)
	returnReadyPooledMessages(closedMessages)
	if len(openMessages) != 0 || len(closedMessages) != 0 {
		t.Fatalf("queued messages remain open=%d closed=%d", len(openMessages), len(closedMessages))
	}
	requireResidentPoolOwnersReturned(t, openWitnesses, "open queue drain")
	requireResidentPoolOwnersReturned(t, closedWitnesses, "closed queue drain")
}

// Explicit resident close drains messages accepted immediately before
// cancellation, without requiring the exchange run loop to receive them.
func TestResidentTransportCloseDrainsQueuedSendOwnership(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	transport := &ResidentTransport{
		ctx:     ctx,
		cancel:  cancel,
		send:    newMessageQueue(4),
		receive: newMessageQueue(4),
	}
	witnesses := make([][]byte, 0, 3)
	for range 3 {
		message := clientconnect.MessagePoolGet(128)
		witnesses = append(witnesses, retainResidentPoolWitness(message))
		transport.send.sendForTest(message)
	}
	transport.Close()
	requireResidentPoolOwnersReturned(t, witnesses, "resident transport close")
}

// Connection close joins its framed reader before draining the receive queue.
// This reproduces the exchange-to-resident teardown path that previously left
// each unread Framer.Read buffer checked out.
func TestExchangeConnectionCloseDrainsQueuedReceiveOwnership(t *testing.T) {
	connection, peerConn := newTestingExchangeConnection(t, ExchangeOpTransport)
	receiveWitnesses := make(chan []byte, 3)
	connection.afterReceiveEnqueueForTest = func(message []byte) {
		receiveWitnesses <- retainResidentPoolWitness(message)
	}
	go connection.Run()
	writeDone := make(chan error, 1)
	go func() {
		framer := clientconnect.NewFramer(connection.settings.FramerSettings)
		for range 3 {
			if err := framer.Write(peerConn, make([]byte, 128)); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()
	witnesses := make([][]byte, 0, 3)
	for messageIndex := range 3 {
		select {
		case witness := <-receiveWitnesses:
			witnesses = append(witnesses, witness)
		case <-time.After(time.Second):
			t.Fatalf("exchange receive worker transferred %d messages, want 3", messageIndex)
		}
	}
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	connection.Close()
	if connection.receive.len() != 0 {
		t.Fatalf("exchange close left %d receive messages", connection.receive.len())
	}
	requireResidentPoolOwnersReturned(t, witnesses, "exchange receive close")
}

// Connection close also joins a writer blocked in the socket and returns both
// its in-flight batch and every message still queued behind that batch.
func TestExchangeConnectionCloseDrainsQueuedSendOwnership(t *testing.T) {
	connection, _ := newTestingExchangeConnection(t, ExchangeOpTransport)
	sendDequeued := make(chan struct{}, 1)
	connection.afterSendDequeueForTest = func() {
		select {
		case sendDequeued <- struct{}{}:
		default:
		}
	}
	witnesses := make([][]byte, 0, 3)
	for range 3 {
		message := clientconnect.MessagePoolGet(128)
		witnesses = append(witnesses, retainResidentPoolWitness(message))
		connection.send.sendForTest(message)
	}
	go connection.Run()
	select {
	case <-sendDequeued:
	case <-time.After(time.Second):
		t.Fatal("exchange writer did not take its queued batch")
	}
	connection.Close()
	if connection.send.len() != 0 {
		t.Fatalf("exchange close left %d send messages", connection.send.len())
	}
	requireResidentPoolOwnersReturned(t, witnesses, "exchange send close")
}

// A producer admitted before connection cancellation may resume after Close
// starts. Close waits for that producer and drains its handoff without closing
// the channel underneath it.
func TestExchangeConnectionCloseJoinsDelayedProducer(t *testing.T) {
	connection, _ := newTestingExchangeConnection(t, ExchangeOpTransport)
	go connection.Run()
	if !connection.sendAdmission.start() {
		t.Fatal("exchange producer was not admitted")
	}
	message := clientconnect.MessagePoolGet(128)
	witness := retainResidentPoolWitness(message)
	closeDone := make(chan struct{})
	go func() {
		connection.Close()
		close(closeDone)
	}()
	select {
	case <-connection.Done():
	case <-time.After(time.Second):
		t.Fatal("exchange close did not cancel the connection")
	}
	connection.send.sendForTest(message)
	connection.sendAdmission.done()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("exchange close did not join the delayed producer")
	}
	if connection.send.len() != 0 {
		t.Fatalf("exchange close left %d delayed messages", connection.send.len())
	}
	requireResidentPoolOwnerReturned(t, witness, "exchange delayed producer")
}

// Resident transport and forward close use the same admission barrier. An
// already-admitted producer can finish after cancellation, and close returns
// only after its queued reference has been reclaimed.
func TestResidentCloseJoinsDelayedProducer(t *testing.T) {
	for caseIndex := range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		send := newMessageQueue(1)
		var admission *pooledMessageSendAdmission
		var closeOwner func()
		if caseIndex == 0 {
			transport := &ResidentTransport{
				ctx:     ctx,
				cancel:  cancel,
				send:    send,
				receive: newMessageQueue(1),
			}
			admission = &transport.sendAdmission
			closeOwner = transport.Close
		} else {
			forward := &ResidentForward{
				ctx:    ctx,
				cancel: cancel,
				send:   send,
			}
			admission = &forward.sendAdmission
			closeOwner = forward.Close
		}

		if !admission.start() {
			t.Fatalf("case %d producer was not admitted", caseIndex)
		}
		message := clientconnect.MessagePoolGet(128)
		witness := retainResidentPoolWitness(message)
		closeDone := make(chan struct{})
		go func() {
			closeOwner()
			close(closeDone)
		}()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatalf("case %d close did not cancel the resident owner", caseIndex)
		}
		send.sendForTest(message)
		admission.done()
		select {
		case <-closeDone:
		case <-time.After(time.Second):
			t.Fatalf("case %d close did not join the delayed producer", caseIndex)
		}
		if send.len() != 0 {
			t.Fatalf("case %d close left %d delayed messages", caseIndex, send.len())
		}
		requireResidentPoolOwnerReturned(
			t,
			witness,
			fmt.Sprintf("case %d delayed resident producer", caseIndex),
		)
	}
}

// Forward descriptors are cheap until their first destination reaches the
// callback. First use creates one stable queue per shard while preserving the
// exact configured aggregate capacity and its remainder distribution.
func TestResidentForwardIngressStartsLazilyWithStableCapacity(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer testCancel()
	settings := DefaultExchangeSettings()
	settings.ResidentControlQueueSize = 1
	settings.ResidentForwardQueueSize = 17
	settings.ResidentForwardQueueShardCount = 4
	resident := newResidentCallbackLifecycleFixture(t, testCtx, settings)

	for shardIndex := range resident.forwardIngress {
		if resident.forwardIngress[shardIndex].queue != nil {
			t.Fatalf("forward shard %d allocated before first use", shardIndex)
		}
	}

	wantCapacity := []int{5, 4, 4, 4}
	totalCapacity := 0
	for _, shardIndex := range []int{2, 0, 3, 1} {
		if !resident.forwardIngressAdmission.start() {
			t.Fatalf("forward shard %d was not admitted", shardIndex)
		}
		queue := resident.startClientForwardIngress(shardIndex)
		resident.forwardIngressAdmission.done()
		if queue == nil {
			t.Fatalf("forward shard %d did not start", shardIndex)
		}
		if got := queue.capacity(); got != wantCapacity[shardIndex] {
			t.Fatalf("forward shard %d capacity=%d, want %d", shardIndex, got, wantCapacity[shardIndex])
		}
		if !resident.forwardIngressAdmission.start() {
			t.Fatalf("forward shard %d repeat was not admitted", shardIndex)
		}
		repeatedQueue := resident.startClientForwardIngress(shardIndex)
		resident.forwardIngressAdmission.done()
		if repeatedQueue != queue {
			t.Fatalf("forward shard %d did not retain one destination-stable queue", shardIndex)
		}
		totalCapacity += queue.capacity()
	}
	if totalCapacity != settings.ResidentForwardQueueSize {
		t.Fatalf("aggregate forward capacity=%d, want %d", totalCapacity, settings.ResidentForwardQueueSize)
	}
	if err := resident.CloseAndWait(testCtx); err != nil {
		t.Fatalf("close lazy forward resident: %v", err)
	}
}

// Lazy worker registration occurs while the callback remains in the producer
// admission set. Close therefore cannot begin its worker Wait while the final
// callback can still perform a callbackWorkers.Add.
func TestResidentForwardIngressWorkerRegistrationIsJoinedByClose(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer testCancel()
	settings := DefaultExchangeSettings()
	settings.ResidentForwardQueueSize = 1
	settings.ResidentForwardQueueShardCount = 1
	resident := newResidentCallbackLifecycleFixture(t, testCtx, settings)

	workerStartEntered := make(chan struct{})
	releaseWorkerStart := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseWorkerStart) })
	resident.beforeForwardIngressWorkerStartForTest = func() {
		close(workerStartEntered)
		<-releaseWorkerStart
	}
	if !resident.forwardIngressAdmission.start() {
		t.Fatal("lazy forward producer was not admitted")
	}
	queueResult := make(chan *residentIngressQueue[residentForwardIngress], 1)
	go func() {
		queueResult <- resident.startClientForwardIngress(0)
		resident.forwardIngressAdmission.done()
	}()
	select {
	case <-workerStartEntered:
	case <-testCtx.Done():
		t.Fatalf("lazy forward worker did not reach registration barrier: %v", testCtx.Err())
	}

	closeResult := make(chan error, 1)
	go func() {
		closeResult <- resident.CloseAndWait(testCtx)
	}()
	select {
	case <-resident.Done():
	case <-testCtx.Done():
		t.Fatalf("resident close did not cancel callback workers: %v", testCtx.Err())
	}
	select {
	case err := <-closeResult:
		t.Fatalf("resident close passed an admitted lazy worker registration: %v", err)
	default:
	}

	releaseOnce.Do(func() { close(releaseWorkerStart) })
	select {
	case queue := <-queueResult:
		if queue == nil {
			t.Fatal("admitted lazy forward worker lost its queue during close")
		}
	case <-testCtx.Done():
		t.Fatalf("lazy forward worker registration did not resume: %v", testCtx.Err())
	}
	select {
	case err := <-closeResult:
		if err != nil {
			t.Fatalf("close lazy forward registration: %v", err)
		}
	case <-testCtx.Done():
		t.Fatalf("resident did not join lazy forward worker registration: %v", testCtx.Err())
	}
}

// A callback admitted before cancellation can finish its queue send afterward.
// Control joins that producer before applying the accepted tail; forward
// teardown returns the late owner without closing either producer channel.
func TestResidentCloseAndWaitDrainsLateCallbackOwners(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer testCancel()
	settings := DefaultExchangeSettings()
	settings.ResidentControlQueueSize = 1
	settings.ResidentForwardQueueSize = 1
	settings.ResidentForwardQueueShardCount = 1
	resident := newResidentCallbackLifecycleFixture(t, testCtx, settings)

	if !resident.forwardIngressAdmission.start() {
		t.Fatal("forward initializer was not admitted")
	}
	forwardQueue := resident.startClientForwardIngress(0)
	resident.forwardIngressAdmission.done()
	if forwardQueue == nil {
		t.Fatal("forward initializer did not create its queue")
	}
	if !resident.controlIngressAdmission.start() {
		t.Fatal("late control producer was not admitted")
	}
	if !resident.forwardIngressAdmission.start() {
		resident.controlIngressAdmission.done()
		t.Fatal("late forward producer was not admitted")
	}

	resident.cancel()
	workersJoined := make(chan struct{})
	go func() {
		resident.callbackWorkers.Wait()
		close(workersJoined)
	}()
	select {
	case <-workersJoined:
		resident.controlIngressAdmission.done()
		resident.forwardIngressAdmission.done()
		t.Fatal("control worker joined before its admitted producer")
	default:
	}

	controlBytes := clientconnect.MessagePoolGet(17)
	controlWitness := retainResidentPoolWitness(controlBytes)
	resident.controlIngress.sendForTest([]*protocol.Frame{{MessageBytes: controlBytes}})
	forwardBytes := clientconnect.MessagePoolGet(19)
	forwardWitness := retainResidentPoolWitness(forwardBytes)
	forwardQueue.sendForTest(residentForwardIngress{
		path: clientconnect.TransferPath{
			SourceId:      clientconnect.NewId(),
			DestinationId: clientconnect.NewId(),
		},
		transferFrameBytes: forwardBytes,
	})
	resident.controlIngressAdmission.done()
	resident.forwardIngressAdmission.done()

	if err := resident.CloseAndWait(testCtx); err != nil {
		t.Fatalf("close resident with late callback owners: %v", err)
	}
	if got := resident.controlIngress.len(); got != 0 {
		t.Fatalf("resident close left %d late control owners", got)
	}
	if got := forwardQueue.len(); got != 0 {
		t.Fatalf("resident close left %d late forward owners", got)
	}
	requireResidentPoolOwnerReturned(t, controlWitness, "late control callback")
	requireResidentPoolOwnerReturned(t, forwardWitness, "late forward callback")
}

// The accept-side forward queue can hold a framed message while its resident
// consumer is still processing an earlier message. Close waits for that
// consumer, then returns both the in-flight rejection and the queued message.
func TestResidentAddForwardCloseJoinsConsumerAndDrainsQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultExchangeSettings()
	settings.ExchangeBufferSize = 2
	resident := &Resident{
		ctx:      ctx,
		exchange: &Exchange{settings: settings},
	}
	closeJoinEntered := make(chan struct{})
	resident.beforeForwardCloseJoinForTest = func() {
		close(closeJoinEntered)
	}

	consumerEntered := make(chan struct{})
	releaseConsumer := make(chan struct{})
	var enterOnce sync.Once
	forward, closeForward, err := resident.addForwardWithReceive(func(context.Context, []byte) bool {
		enterOnce.Do(func() {
			close(consumerEntered)
		})
		<-releaseConsumer
		return false
	})
	if err != nil {
		t.Fatal(err)
	}

	firstMessage := clientconnect.MessagePoolGet(128)
	firstWitness := retainResidentPoolWitness(firstMessage)
	forward.sendForTest(firstMessage)
	select {
	case <-consumerEntered:
	case <-time.After(time.Second):
		t.Fatal("forward consumer did not receive the first message")
	}
	secondMessage := clientconnect.MessagePoolGet(128)
	secondWitness := retainResidentPoolWitness(secondMessage)
	forward.sendForTest(secondMessage)

	closeDone := make(chan struct{})
	go func() {
		closeForward()
		close(closeDone)
	}()
	select {
	case <-closeJoinEntered:
	case <-time.After(time.Second):
		t.Fatal("forward close did not enter its consumer join")
	}
	select {
	case <-closeDone:
		t.Fatal("forward close returned from its join before the consumer")
	default:
	}
	close(releaseConsumer)
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("forward close did not join its consumer")
	}

	if forward.len() != 0 {
		t.Fatalf("forward close left %d queued messages", forward.len())
	}
	requireResidentPoolOwnerReturned(t, firstWitness, "in-flight forward close")
	requireResidentPoolOwnerReturned(t, secondWitness, "queued forward close")
}

// writerResult captures one paused WriteDetailed outcome.
type writerResult struct {
	success bool
	err     error
}

// Accept-side transport teardown must not drain before RouteManager has joined
// a real WriteDetailed call admitted to the old route snapshot. The paused
// writer resumes after route withdrawal and performs its final old-route send;
// cleanup must reclaim that handoff before reporting completion.
func TestCloseExchangeTransportQueuesDrainsJoinedOldSnapshotWriter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeManager := clientconnect.NewRouteManager(ctx, "accept-side-test")
	writer := routeManager.OpenMultiRouteWriter(clientconnect.DestinationId(clientconnect.NewId()))
	defer routeManager.CloseMultiRouteWriter(writer)
	send := newRouteSendQueue(4)
	receive := newMessageQueue(4)
	transport := clientconnect.NewSendGatewayTransport()
	routeManager.UpdateTransportWithProperties(transport, []clientconnect.Route{send.route()}, clientconnect.TransferCarrierProperties{RouteQueue: send.routeQueue()})
	defer routeManager.RemoveTransport(transport)

	message := clientconnect.MessagePoolGet(128)
	witness := retainResidentPoolWitness(message)
	snapshotAcquired, removalWaiting, resumeWriter := clientconnect.TestingPauseMultiRouteWriterSnapshot(writer)
	defer resumeWriter()
	writeDone := make(chan writerResult, 1)
	go func() {
		success, err := writer.WriteDetailed(ctx, message, time.Second)
		writeDone <- writerResult{success: success, err: err}
	}()
	select {
	case <-snapshotAcquired:
	case <-time.After(time.Second):
		finishPausedAcceptSideWrite(t, resumeWriter, writeDone, message, send)
		t.Fatal("writer did not acquire the accept-side route snapshot")
	}

	workersStopped := make(chan struct{})
	var workers sync.WaitGroup
	cleanupDone := make(chan struct{})
	go func() {
		closeExchangeTransportQueues(
			func() {
				routeManager.RemoveTransport(transport)
			},
			func() {
				close(workersStopped)
			},
			&workers,
			send,
			receive,
		)
		close(cleanupDone)
	}()
	select {
	case <-removalWaiting:
	case <-time.After(time.Second):
		finishPausedAcceptSideWrite(t, resumeWriter, writeDone, message, send)
		t.Fatal("accept-side cleanup did not reach the old-writer join")
	}
	select {
	case <-workersStopped:
		finishPausedAcceptSideWrite(t, resumeWriter, writeDone, message, send)
		t.Fatal("socket workers stopped before old route writers were joined")
	case <-cleanupDone:
		finishPausedAcceptSideWrite(t, resumeWriter, writeDone, message, send)
		t.Fatal("accept-side cleanup returned before old route writers were joined")
	default:
	}
	resumeWriter()
	select {
	case result := <-writeDone:
		if result.err != nil || !result.success {
			clientconnect.MessagePoolReturn(message)
			t.Fatalf("paused accept-side write success=%t err=%v", result.success, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("accept-side old-snapshot writer did not resume")
	}
	select {
	case <-cleanupDone:
	case <-time.After(time.Second):
		t.Fatal("accept-side cleanup did not finish after old writer release")
	}
	if send.len() != 0 {
		t.Fatalf("accept-side cleanup left %d old-snapshot messages", send.len())
	}
	requireResidentPoolOwnerReturned(t, witness, "accept-side old-snapshot cleanup")
}

// The real exchange accept loop admits each socket into WaitForIdle before its
// handler can retain a pooled owner.
func TestExchangeWaitForIdleJoinsAcceptedConnectionOwnership(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer testCancel()
	exchangeCtx, exchangeCancel := context.WithCancel(context.Background())
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	exchange := &Exchange{
		ctx:                  exchangeCtx,
		cancel:               exchangeCancel,
		hostToServicePorts:   map[int]int{port: port},
		settings:             DefaultExchangeSettings(),
		servicePortListeners: map[int]net.Listener{port: listener},
		residents:            map[server.Id]*Resident{},
	}
	message := clientconnect.MessagePoolGet(2 * 1024)
	witnessBeforeRelease := clientconnect.MessagePoolShareReadOnly(message)
	witnessAfterJoin := clientconnect.MessagePoolShareReadOnly(message)
	workerEntered := make(chan struct{})
	releaseWorker := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseWorker) })
	exchange.handleExchangeConnectionForTest = func(net.Conn) {
		close(workerEntered)
		<-releaseWorker
		clientconnect.MessagePoolReturn(message)
	}
	go exchange.Run()
	peerConn, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		exchange.Close()
		clientconnect.MessagePoolReturn(witnessBeforeRelease)
		clientconnect.MessagePoolReturn(witnessAfterJoin)
		clientconnect.MessagePoolReturn(message)
		t.Fatal(err)
	}
	defer peerConn.Close()
	select {
	case <-workerEntered:
	case <-testCtx.Done():
		t.Fatalf("accepted connection did not reach ownership barrier: %v", testCtx.Err())
	}

	exchange.Close()
	waitResult := make(chan bool, 1)
	go func() {
		waitResult <- exchange.WaitForIdle(testCtx)
	}()
	select {
	case result := <-waitResult:
		t.Fatalf("exchange idle returned before accepted ownership release: %t", result)
	default:
	}
	if clientconnect.MessagePoolReturn(witnessBeforeRelease) {
		t.Fatal("accepted connection lost its pooled owner before worker release")
	}

	releaseOnce.Do(func() { close(releaseWorker) })
	select {
	case result := <-waitResult:
		if !result {
			t.Fatal("exchange idle deadline expired after accepted ownership release")
		}
	case <-testCtx.Done():
		t.Fatalf("exchange did not join accepted connection: %v", testCtx.Err())
	}
	if !clientconnect.MessagePoolReturn(witnessAfterJoin) {
		t.Fatal("accepted connection retained its pooled owner after exchange idle")
	}
}

// Closing an exchange must interrupt an accepted socket that has not sent its
// header; its independent header deadline cannot delay the lifecycle join.
func TestExchangeWaitForIdleInterruptsPreHeaderRead(t *testing.T) {
	testCtx, testCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer testCancel()
	exchangeCtx, exchangeCancel := context.WithCancel(context.Background())
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	readEntered := make(chan struct{})
	observedListener := &exchangeReadObservedListener{
		Listener:    listener,
		readEntered: readEntered,
	}
	port := listener.Addr().(*net.TCPAddr).Port
	settings := DefaultExchangeSettings()
	settings.ExchangeReadHeaderTimeout = time.Hour
	exchange := &Exchange{
		ctx:                  exchangeCtx,
		cancel:               exchangeCancel,
		hostToServicePorts:   map[int]int{port: port},
		settings:             settings,
		servicePortListeners: map[int]net.Listener{port: observedListener},
		residents:            map[server.Id]*Resident{},
		connections:          map[server.Id]map[server.Id]context.CancelFunc{},
		drainedClients:       map[server.Id]struct{}{},
	}
	go exchange.Run()
	peerConn, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		exchange.Close()
		t.Fatal(err)
	}
	defer peerConn.Close()
	select {
	case <-readEntered:
	case <-testCtx.Done():
		exchange.Close()
		t.Fatalf("accepted connection did not enter its header read: %v", testCtx.Err())
	}

	exchange.Close()
	idleCtx, idleCancel := context.WithTimeout(testCtx, time.Second)
	defer idleCancel()
	if !exchange.WaitForIdle(idleCtx) {
		t.Fatalf("pre-header connection outlived exchange close: %v", idleCtx.Err())
	}
}

// Resident teardown joins the internal connect client before the exchange
// publishes idle, including a reliable send held in its Ack callback.
func TestExchangeWaitForIdleJoinsResidentInternalClientOwnership(t *testing.T) {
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
	clientSettings := clientconnect.DefaultClientSettingsWithBufferSize(settings.ExchangeBufferSize)
	clientSettings.EncryptionSettings.Mode = clientconnect.EncryptionModeOff
	clientSettings.ControlPingTimeout = 0
	clientSettings.Log = clientconnect.NewNoopLogger()
	client := clientconnect.NewClient(
		exchangeCtx,
		clientconnect.ControlId,
		clientconnect.NewNoContractClientOob(),
		clientSettings,
	)
	clientId := server.NewId()
	client.ContractManager().AddNoContractPeer(clientconnect.Id(clientId))
	residentCtx, residentCancel := context.WithCancel(exchangeCtx)
	resident := &Resident{
		ctx:                residentCtx,
		cancel:             residentCancel,
		exchange:           exchange,
		clientId:           clientId,
		instanceId:         server.NewId(),
		residentId:         server.NewId(),
		client:             client,
		transports:         map[*clientTransport]bool{},
		forwards:           map[server.Id]*ResidentForward{},
		clientReceiveUnsub: func() {},
		clientForwardUnsub: func() {},
	}
	exchange.residents[clientId] = resident
	send, _, closeTransport, err := resident.AddTransport()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTransport()

	ackEntered := make(chan struct{})
	releaseAck := make(chan struct{})
	var ackEnteredOnce sync.Once
	var releaseAckOnce sync.Once
	defer releaseAckOnce.Do(func() { close(releaseAck) })
	frame := clientconnect.RequireToFrameWithDefaultProtocolVersion(
		&protocol.SimpleMessage{Content: "resident close ownership"},
	)
	if !client.SendWithTimeout(
		frame,
		clientconnect.Id(clientId),
		func(error) {
			ackEnteredOnce.Do(func() { close(ackEntered) })
			<-releaseAck
		},
		time.Second,
	) {
		clientconnect.MessagePoolReturn(frame.MessageBytes)
		t.Fatal("resident internal client did not admit the reliable send")
	}

	transferFrameBytes, result := send.receiveWait(testCtx.Done())
	if result != messageQueueReceived {
		t.Fatalf("resident internal client did not write its transfer frame: %v", testCtx.Err())
	}
	witnessBeforeRelease := clientconnect.MessagePoolShareReadOnly(transferFrameBytes)
	witnessAfterJoin := clientconnect.MessagePoolShareReadOnly(transferFrameBytes)
	clientconnect.MessagePoolReturn(transferFrameBytes)

	exchange.residentWorkers.Add(1)
	go func() {
		defer exchange.residentWorkers.Done()
		<-resident.Done()
		exchange.closeResidentAndWait(resident)
	}()
	exchange.Close()
	waitResult := make(chan bool, 1)
	go func() {
		waitResult <- exchange.WaitForIdle(testCtx)
	}()
	select {
	case <-ackEntered:
	case <-testCtx.Done():
		t.Fatalf("resident send cleanup did not reach Ack callback: %v", testCtx.Err())
	}
	select {
	case result := <-waitResult:
		t.Fatalf("exchange idle returned before resident client ownership release: %t", result)
	default:
	}
	if clientconnect.MessagePoolReturn(witnessBeforeRelease) {
		t.Fatal("resident client lost its pooled owner before Ack cleanup release")
	}

	releaseAckOnce.Do(func() { close(releaseAck) })
	select {
	case result := <-waitResult:
		if !result {
			t.Fatal("exchange idle deadline expired after resident client release")
		}
	case <-testCtx.Done():
		t.Fatalf("exchange did not join resident internal client: %v", testCtx.Err())
	}
	if !clientconnect.MessagePoolReturn(witnessAfterJoin) {
		t.Fatal("resident client retained its pooled transfer frame after exchange idle")
	}
}

// An admitted resident controller callback retains a live database context
// until the internal client joins it, then closes before exchange idle.
func TestExchangeResidentControllerContextOutlivesTransportCancellation(t *testing.T) {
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
	resident.clientReceiveUnsub = residentClient.AddReceiveCallback(resident.handleClientReceive)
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
	var callbackOnce sync.Once
	var releaseOnce sync.Once
	var clientJoinOnce sync.Once
	residentController.beforeHandleControlFramesForTest = func() {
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
	if err := residentController.ctx.Err(); err == nil {
		t.Fatal("controller context remained live after resident client join")
	}
}
