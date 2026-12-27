// The queues that belong to one connection of a client have depths of their
// own (ExchangeSettings.ToClientBufferSize and FromClientBufferSize), apart
// from the exchange's other queues. A full one on the way to the client holds
// its writer back and drops nothing, so the resident's messages wait ahead of
// the choice of a connection and take the one that has room.
package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

// A different depth for every setting, so a queue made from the wrong one
// shows.
func clientConnectionQueueTestSettings() *ExchangeSettings {
	settings := localTransportTestSettings()
	settings.ExchangeBufferSize = 32
	settings.ForwardBufferSize = 48
	settings.ToClientBufferSize = 3
	settings.FromClientBufferSize = 16
	return settings
}

func requireQueueCapacity(t testing.TB, name string, queue interface{ capacity() int }, want int) {
	t.Helper()
	if got := queue.capacity(); got != want {
		t.Errorf("%s holds %d messages, want %d", name, got, want)
	}
}

// One resident with its exchange, as nomination publishes it, for transports
// that attach in process.
func newClientConnectionQueueFixture(
	t testing.TB,
	ctx context.Context,
	cancel context.CancelFunc,
	settings *ExchangeSettings,
) (*Exchange, *Resident, ExchangeHeader) {
	t.Helper()
	exchange := &Exchange{
		ctx:             ctx,
		cancel:          cancel,
		settings:        settings,
		block:           "test-block",
		residents:       map[server.Id]*Resident{},
		residentChanges: map[server.Id]chan struct{}{},
		connections:     map[server.Id]map[server.Id]context.CancelFunc{},
	}
	exchange.localTransport = newExchangeLocalTransportWithStore(ctx, settings, exchange.block, (&localTransportTestControl{}).read)
	resident := newResidentCallbackLifecycleFixture(t, ctx, settings)
	resident.exchange = exchange
	resident.residentId = server.NewId()
	resident.instanceId = server.NewId()
	resident.lastActivityNanos.Store(time.Now().UnixNano())
	exchange.residents[resident.clientId] = resident
	return exchange, resident, ExchangeHeader{
		Op:         ExchangeOpTransport,
		ClientId:   resident.clientId,
		ResidentId: resident.residentId,
	}
}

// The edge's queues and the resident's routes of a client connection, also
// when the two are linked in process, take the depth of their direction.
func TestClientConnectionQueuesHaveTheirOwnDepths(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := clientConnectionQueueTestSettings()
	exchange, resident, header := newClientConnectionQueueFixture(t, ctx, cancel, settings)
	defer resident.CloseAndWait(context.Background())

	routeSend, routeReceive, closeTransport, err := resident.AddTransport()
	if err != nil {
		t.Fatal(err)
	}
	defer closeTransport()
	requireQueueCapacity(t, "the resident's route to the client", routeSend, settings.ToClientBufferSize)
	requireQueueCapacity(t, "the resident's route from the client", routeReceive, settings.FromClientBufferSize)

	transport := newResidentTransport(ctx, exchange, header, resident.clientId, resident.instanceId)
	defer transport.Close()
	requireQueueCapacity(t, "the edge's queue to the client", transport.receive, settings.ToClientBufferSize)
	requireQueueCapacity(t, "the edge's queue from the client", transport.send, settings.FromClientBufferSize)

	link := exchange.attachLocalTransport(transport.ctx, header)
	if link == nil {
		t.Fatal("attach refused")
	}
	requireQueueCapacity(t, "the in-process route to the client", link.routeSend, settings.ToClientBufferSize)
	requireQueueCapacity(t, "the in-process route from the client", link.routeReceive, settings.FromClientBufferSize)
	transport.Cancel()
	transport.runLocal(link)
}

// The exchange connection of a transport belongs to one connection of the
// client; the one of a forward does not.
func TestExchangeConnectionQueueDepthsFollowTheOperation(t *testing.T) {
	settings := clientConnectionQueueTestSettings()
	transport, err := privateOpenForwardStorageWithSettings(ExchangeOpTransport, settings, "live", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := transport.close(); err != nil {
			t.Error(err)
		}
	}()
	requireQueueCapacity(t, "a transport connection's queue to the client", transport.connection.receive, settings.ToClientBufferSize)
	requireQueueCapacity(t, "a transport connection's queue from the client", transport.connection.send, settings.FromClientBufferSize)

	forwardSettings := clientConnectionQueueTestSettings()
	forward, err := privateOpenForwardStorageWithSettings(ExchangeOpForward, forwardSettings, "live", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := forward.close(); err != nil {
			t.Error(err)
		}
	}()
	requireQueueCapacity(t, "a forward connection's send queue", forward.connection.send, forwardSettings.ExchangeBufferSize)
}

// The forward queues and the resident client's sequence buffers keep their
// depths whatever a client connection's queues hold.
func TestForwardQueuesKeepTheirDepthsApartFromClientConnections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := clientConnectionQueueTestSettings()
	exchange, resident, _ := newClientConnectionQueueFixture(t, ctx, cancel, settings)
	defer resident.CloseAndWait(context.Background())

	accepted, closeForward, err := resident.addForwardWithReceive(func(context.Context, []byte) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer closeForward()
	requireQueueCapacity(t, "the accepted forward queue", accepted, settings.ExchangeBufferSize)

	forward := NewResidentForward(ctx, exchange, server.NewId())
	defer forward.Cancel()
	requireQueueCapacity(t, "the forward's send queue", forward.send, settings.ForwardBufferSize)

	clientSettings := exchange.residentClientSettings()
	if clientSettings.SendBufferSize != settings.ExchangeBufferSize ||
		clientSettings.ForwardBufferSize != settings.ExchangeBufferSize {
		t.Errorf(
			"the resident client's buffers hold %d and %d messages, want %d",
			clientSettings.SendBufferSize,
			clientSettings.ForwardBufferSize,
			settings.ExchangeBufferSize,
		)
	}
}

// The deadlock tests ask for a depth of 0 in one place, and it reaches the
// queues of a client connection too.
func TestExchangeSettingsWithBufferSizeReachClientConnectionQueues(t *testing.T) {
	for _, bufferSize := range []int{0, 1, 7} {
		settings := DefaultExchangeSettingsWithBufferSize(bufferSize)
		if settings.ExchangeBufferSize != bufferSize ||
			settings.ToClientBufferSize != bufferSize ||
			settings.FromClientBufferSize != bufferSize {
			t.Errorf(
				"buffer size %d gives %d, to the client %d and from the client %d",
				bufferSize,
				settings.ExchangeBufferSize,
				settings.ToClientBufferSize,
				settings.FromClientBufferSize,
			)
		}
	}
}

// By default only the queues on the way to the client are shallow. The way back
// and the forward queues, whose writers can't all wait, stay as deep as the
// exchange's other queues.
func TestDefaultExchangeSettingsAreShallowOnlyTowardTheClient(t *testing.T) {
	settings := DefaultExchangeSettings()
	if settings.ToClientBufferSize <= 0 || settings.ExchangeBufferSize <= settings.ToClientBufferSize {
		t.Errorf("the queues to the client hold %d messages, want fewer than the %d of the exchange's others", settings.ToClientBufferSize, settings.ExchangeBufferSize)
	}
	if settings.FromClientBufferSize != settings.ExchangeBufferSize || settings.ForwardBufferSize != settings.ExchangeBufferSize {
		t.Errorf(
			"the queues from the client hold %d messages and the forward queues %d, want %d",
			settings.FromClientBufferSize,
			settings.ForwardBufferSize,
			settings.ExchangeBufferSize,
		)
	}
}

// The resident's writer finds both connections of the client full and waits
// without having chosen one. The connection that makes room first takes the
// waiting message and those after it, while the other stays full. Every message
// arrives once, and each connection carries its messages in order.
func TestResidentMessagesWaitAheadOfTheConnectionChoice(t *testing.T) {
	warmLocalTransportPool()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := clientConnectionQueueTestSettings()
		_, resident, _ := newClientConnectionQueueFixture(t, ctx, cancel, settings)
		stalled, stalledReceive, closeStalled, err := resident.AddTransport()
		if err != nil {
			t.Fatal(err)
		}
		open, openReceive, closeOpen, err := resident.AddTransport()
		if err != nil {
			t.Fatal(err)
		}

		const messageCount = 40
		written := make(chan int, messageCount)
		writer := startClientConnectionQueueWriter(t, ctx, resident, messageCount, written)
		synctest.Wait()
		if len(written) != 2*settings.ToClientBufferSize ||
			stalled.len() != settings.ToClientBufferSize || open.len() != settings.ToClientBufferSize {
			t.Fatalf("written %d over routes that hold %d and %d, want both full and the next message waiting", len(written), stalled.len(), open.len())
		}

		seen := map[int]int{}
		openIndexes := []int{}
		for len(written) < messageCount || 0 < open.len() {
			message, result := open.tryReceive()
			if result != messageQueueReceived {
				t.Fatalf("the connection with room got no message with %d of %d written", len(written), messageCount)
			}
			index := localTransportTestMessageIndex(message)
			openIndexes = append(openIndexes, index)
			seen[index] += 1
			clientconnect.MessagePoolReturn(message)
			synctest.Wait()
		}
		<-writer
		if stalled.len() != settings.ToClientBufferSize {
			t.Errorf("the full connection holds %d messages, want the %d it was given at first", stalled.len(), settings.ToClientBufferSize)
		}
		stalledIndexes := []int{}
		for {
			message, result := stalled.tryReceive()
			if result != messageQueueReceived {
				break
			}
			index := localTransportTestMessageIndex(message)
			stalledIndexes = append(stalledIndexes, index)
			seen[index] += 1
			clientconnect.MessagePoolReturn(message)
		}
		requireClientConnectionMessages(t, seen, messageCount, stalledIndexes, openIndexes)

		closeStalled()
		closeOpen()
		returnQueuedPooledMessages(stalledReceive)
		returnQueuedPooledMessages(openReceive)
		if err := resident.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// Writes messageCount messages to the resident's client through its route
// manager, as every sequence of the resident does, and reports each accepted
// one. The result closes when the writer is done.
func startClientConnectionQueueWriter(
	t testing.TB,
	ctx context.Context,
	resident *Resident,
	messageCount int,
	written chan<- int,
) <-chan struct{} {
	t.Helper()
	routeManager := resident.client.RouteManager()
	writer := routeManager.OpenMultiRouteWriter(clientconnect.DestinationId(clientconnect.Id(resident.clientId)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer routeManager.CloseMultiRouteWriter(writer)
		for index := range messageCount {
			message := newLocalTransportTestMessage(index, 64)
			if delivered, err := writer.WriteDetailed(ctx, message, time.Hour); err != nil || !delivered {
				clientconnect.MessagePoolReturn(message)
				t.Errorf("message %d was refused: delivered %t, %v", index, delivered, err)
				return
			}
			written <- index
		}
	}()
	return done
}

// Every message arrived once, and each connection carried its own in order.
func requireClientConnectionMessages(t testing.TB, seen map[int]int, messageCount int, connections ...[]int) {
	t.Helper()
	for index := range messageCount {
		if seen[index] != 1 {
			t.Errorf("message %d arrived %d times", index, seen[index])
		}
	}
	for connectionIndex, indexes := range connections {
		for i := 1; i < len(indexes); i += 1 {
			if indexes[i] <= indexes[i-1] {
				t.Errorf("connection %d carried message %d after %d", connectionIndex, indexes[i], indexes[i-1])
			}
		}
	}
}

// Two connections of a client whose edges are in the resident's process, one
// of which stops writing to the client. It keeps only what its own queues and
// the batch in between hold; the rest of the messages reach the client over
// the other one. Nothing is dropped, and when the first resumes inside the
// write timeout, its messages follow in order.
func TestStalledClientConnectionKeepsOnlyItsQueues(t *testing.T) {
	warmLocalTransportPool()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := clientConnectionQueueTestSettings()
		// the pump between the two queues holds one message
		settings.ExchangeWriteBatchCount = 1
		exchange, resident, header := newClientConnectionQueueFixture(t, ctx, cancel, settings)
		dropsBefore, _ := snapshotLocalTransportDrops(receiveQueueBoundaryLocalTransportReceive)

		transports := [2]*ResidentTransport{}
		links := [2]*localTransportLink{}
		runs := [2]chan localTransportDetachReason{}
		for i := range transports {
			transport := newResidentTransport(ctx, exchange, header, resident.clientId, resident.instanceId)
			link := exchange.attachLocalTransport(transport.ctx, header)
			if link == nil {
				t.Fatal("attach refused")
			}
			run := make(chan localTransportDetachReason, 1)
			go func() { run <- transport.runLocal(link) }()
			transports[i], links[i], runs[i] = transport, link, run
		}
		stalled, open := transports[0], transports[1]

		const messageCount = 200
		written := make(chan int, messageCount)
		writer := startClientConnectionQueueWriter(t, ctx, resident, messageCount, written)
		synctest.Wait()

		seen := map[int]int{}
		drain := func(transport *ResidentTransport) []int {
			indexes := []int{}
			for {
				synctest.Wait()
				message, result := transport.receive.tryReceive()
				if result != messageQueueReceived {
					return indexes
				}
				index := localTransportTestMessageIndex(message)
				indexes = append(indexes, index)
				seen[index] += 1
				clientconnect.MessagePoolReturn(message)
			}
		}
		openIndexes := drain(open)
		if len(written) != messageCount {
			t.Fatalf("%d of %d messages were sent beside the stalled connection", len(written), messageCount)
		}
		<-writer
		stalledLimit := 2*settings.ToClientBufferSize + settings.ExchangeWriteBatchCount
		if want := messageCount - stalledLimit; len(openIndexes) < want {
			t.Errorf("the open connection carried %d of %d messages, want at least %d", len(openIndexes), messageCount, want)
		}

		// the stalled connection resumes just inside the write timeout
		time.Sleep(settings.WriteTimeout - time.Nanosecond)
		stalledIndexes := drain(stalled)
		requireClientConnectionMessages(t, seen, messageCount, stalledIndexes, openIndexes)
		if drops, _ := snapshotLocalTransportDrops(receiveQueueBoundaryLocalTransportReceive); drops != dropsBefore {
			t.Errorf("%v messages were dropped", drops-dropsBefore)
		}

		for i, transport := range transports {
			if links[i].ctx.Err() != nil {
				t.Errorf("link %d ended", i)
			}
			transport.Cancel()
			<-runs[i]
			returnQueuedPooledMessages(transport.receive)
			returnQueuedPooledMessages(transport.send)
		}
		if err := resident.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// The edge end of an exchange connection reads on only as its queue to the
// client drains: the messages past a full queue stay on the wire, and all of
// them arrive in order.
func TestExchangeConnectionHoldsTheWireWhenTheClientQueueIsFull(t *testing.T) {
	warmLocalTransportPool()
	synctest.Test(t, func(t *testing.T) {
		settings := clientConnectionQueueTestSettings()
		const messageCount = 20
		payloads := make([][]byte, messageCount)
		for i := range payloads {
			payloads[i] = []byte{0, 0, 0, byte(i), 0xff}
		}
		pair, err := privateOpenForwardStorageWithSettings(ExchangeOpTransport, settings, "scripted", payloads)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := pair.close(); err != nil {
				t.Error(err)
			}
		}()
		connection := pair.connection
		for want := range messageCount {
			synctest.Wait()
			if got := connection.receive.len(); got != min(settings.ToClientBufferSize, messageCount-want) {
				t.Fatalf("before message %d the queue holds %d messages", want, got)
			}
			message, result := connection.receive.tryReceive()
			if result != messageQueueReceived {
				t.Fatalf("message %d did not arrive: result %d", want, result)
			}
			if index := localTransportTestMessageIndex(message); index != want {
				t.Fatalf("message %d arrived in place of %d", index, want)
			}
			clientconnect.MessagePoolReturn(message)
		}
	})
}
