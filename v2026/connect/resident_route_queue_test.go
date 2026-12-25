package connect

import (
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// A resident route as the client's route manager sees it: the channel of its
// bound it was, or the queue it is (CPU21-LAZYCHAN), with the resident's side
// of it.
type residentRouteForTest struct {
	route      clientconnect.Route
	routeQueue clientconnect.RouteQueue
	queue      pooledMessageQueue
	// closes a receive route, as its socket reader's end does
	close func()
}

func newChannelRouteForTest(bound int) residentRouteForTest {
	route := make(chan []byte, bound)
	return residentRouteForTest{
		route: route,
		queue: pooledMessageChannel(route),
		close: func() { close(route) },
	}
}

func newSendQueueRouteForTest(bound int) residentRouteForTest {
	queue := newRouteSendQueue(bound)
	return residentRouteForTest{
		route:      queue.route(),
		routeQueue: queue.routeQueue(),
		queue:      queue,
		close:      queue.close,
	}
}

func newReceiveQueueRouteForTest(bound int) residentRouteForTest {
	queue := newMessageQueue(bound)
	return residentRouteForTest{
		route:      queue.route(),
		routeQueue: queue.routeQueue(),
		queue:      queue,
		close:      queue.close,
	}
}

// Takes the route's oldest message without waiting and records its index.
func takeRouteMessageForTest(route residentRouteForTest, events *[]string) {
	message, result := route.queue.tryReceive()
	if result != messageQueueReceived {
		*events = append(*events, fmt.Sprintf("take none %d", result))
		return
	}
	*events = append(*events, fmt.Sprintf("take %d len=%d", localTransportTestMessageIndex(message), route.queue.len()))
	clientconnect.MessagePoolReturn(message)
}

// The client's writers on a resident's send route, against the channel of
// the same bound that the route was: what a write without waiting finds, the
// order waiting writers enter in, and the order the resident's writer reads.
func runResidentSendRouteScriptForTest(t *testing.T, newRoute func(int) residentRouteForTest) []string {
	const bound = 8
	var events []string
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		routeManager := clientconnect.NewRouteManagerWithLogger(ctx, "resident-send-route", clientconnect.NewNoopLogger())
		destination := clientconnect.DestinationId(clientconnect.NewId())
		sendRoute := newRoute(bound)
		transport := clientconnect.NewSendClientTransport(destination)
		routeManager.UpdateTransportWithProperties(
			transport,
			[]clientconnect.Route{sendRoute.route},
			clientconnect.TransferCarrierProperties{RouteQueue: sendRoute.routeQueue},
		)

		// writes without waiting fill the route to its bound, then are refused
		writer := routeManager.OpenMultiRouteWriter(destination)
		for i := range bound + 1 {
			message := newLocalTransportTestMessage(i, 64)
			delivered, err := writer.WriteDetailed(ctx, message, 0)
			events = append(events, fmt.Sprintf("write %d delivered=%t err=%v len=%d", i, delivered, err, sendRoute.queue.len()))
			if !delivered {
				clientconnect.MessagePoolReturn(message)
			}
		}

		// three writers wait on the full route, in this order
		const waitingCount = 3
		waitingDone := make([]chan bool, waitingCount)
		waitingWriters := []clientconnect.MultiRouteWriter{}
		for i := range waitingCount {
			waitingWriter := routeManager.OpenMultiRouteWriter(destination)
			waitingWriters = append(waitingWriters, waitingWriter)
			waitingDone[i] = make(chan bool, 1)
			go func() {
				message := newLocalTransportTestMessage(100+i, 64)
				delivered, _ := waitingWriter.WriteDetailed(ctx, message, time.Hour)
				if !delivered {
					clientconnect.MessagePoolReturn(message)
				}
				waitingDone[i] <- delivered
			}()
			synctest.Wait()
		}
		doneState := func() string {
			state := ""
			for i := range waitingCount {
				select {
				case delivered := <-waitingDone[i]:
					state += fmt.Sprintf(" %d:%t", 100+i, delivered)
					waitingDone[i] <- delivered
				default:
					state += fmt.Sprintf(" %d:waiting", 100+i)
				}
			}
			return state
		}
		events = append(events, "waiting"+doneState())

		// each message the resident's writer takes lets one waiting writer in
		for range 2 {
			takeRouteMessageForTest(sendRoute, &events)
			synctest.Wait()
			events = append(events, "after take"+doneState())
		}
		for range bound + 1 {
			takeRouteMessageForTest(sendRoute, &events)
			synctest.Wait()
		}
		events = append(events, "drained"+doneState())

		for _, waitingWriter := range waitingWriters {
			routeManager.CloseMultiRouteWriter(waitingWriter)
		}
		routeManager.CloseMultiRouteWriter(writer)
		routeManager.RemoveTransport(transport)
		returnQueuedPooledMessages(sendRoute.queue)
	})
	return events
}

// A resident's send route, a queue that allocates as it fills, keeps the
// semantics of the channel of its bound: writes without waiting are taken up
// to the bound and then refused, writers that wait enter in the order they
// began to wait, one for each message taken, and messages leave in order.
func TestResidentSendRouteQueueKeepsChannelSemantics(t *testing.T) {
	warmLocalTransportPool()
	channelEvents := runResidentSendRouteScriptForTest(t, newChannelRouteForTest)
	queueEvents := runResidentSendRouteScriptForTest(t, newSendQueueRouteForTest)
	if !slices.Equal(channelEvents, queueEvents) {
		t.Fatalf("the queue route differs from the channel route:\nchannel %q\nqueue   %q", channelEvents, queueEvents)
	}
	// the channel's semantics, spelled out
	want := []string{
		"write 0 delivered=true err=<nil> len=1",
		"write 1 delivered=true err=<nil> len=2",
		"write 2 delivered=true err=<nil> len=3",
		"write 3 delivered=true err=<nil> len=4",
		"write 4 delivered=true err=<nil> len=5",
		"write 5 delivered=true err=<nil> len=6",
		"write 6 delivered=true err=<nil> len=7",
		"write 7 delivered=true err=<nil> len=8",
		"write 8 delivered=false err=<nil> len=8",
		"waiting 100:waiting 101:waiting 102:waiting",
		"take 0 len=8",
		"after take 100:true 101:waiting 102:waiting",
		"take 1 len=8",
		"after take 100:true 101:true 102:waiting",
		"take 2 len=8",
		"take 3 len=7",
		"take 4 len=6",
		"take 5 len=5",
		"take 6 len=4",
		"take 7 len=3",
		"take 100 len=2",
		"take 101 len=1",
		"take 102 len=0",
		"drained 100:true 101:true 102:true",
	}
	if !slices.Equal(queueEvents, want) {
		t.Fatalf("queue route events:\n%q\nwant\n%q", queueEvents, want)
	}
}

// The resident's socket reader and the client's reader on a resident's
// receive route, against the channel of the same bound that the route was.
func runResidentReceiveRouteScriptForTest(t *testing.T, newRoute func(int) residentRouteForTest) []string {
	const bound = 8
	var events []string
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		routeManager := clientconnect.NewRouteManagerWithLogger(ctx, "resident-receive-route", clientconnect.NewNoopLogger())
		receiveRoute := newRoute(bound)
		transport := clientconnect.NewReceiveGatewayTransport()
		routeManager.UpdateTransportWithProperties(
			transport,
			[]clientconnect.Route{receiveRoute.route},
			clientconnect.TransferCarrierProperties{
				ReceiveReliability: clientconnect.CarrierReliabilityReliable,
				RouteQueue:         receiveRoute.routeQueue,
			},
		)
		reader := routeManager.OpenMultiRouteReader(clientconnect.DestinationId(clientconnect.NewId()))
		read := func(timeout time.Duration) {
			message, err := reader.Read(ctx, timeout)
			if message == nil {
				events = append(events, fmt.Sprintf("read none err=%v", err))
				return
			}
			events = append(events, fmt.Sprintf("read %d len=%d", localTransportTestMessageIndex(message), receiveRoute.queue.len()))
			clientconnect.MessagePoolReturn(message)
		}

		// sends without waiting are taken up to the bound, then refused
		for i := range bound + 1 {
			message := newLocalTransportTestMessage(i, 64)
			result := receiveRoute.queue.trySend(message)
			events = append(events, fmt.Sprintf("send %d result=%d len=%d", i, result, receiveRoute.queue.len()))
			if result != messageQueueSent {
				clientconnect.MessagePoolReturn(message)
			}
		}
		// two senders wait, in this order, as reliable socket readers do
		const waitingCount = 2
		waitingDone := make([]chan pooledMessageSendResult, waitingCount)
		for i := range waitingCount {
			waitingDone[i] = make(chan pooledMessageSendResult, 1)
			go func() {
				waitingDone[i] <- sendPooledReceive(ctx.Done(), nil, receiveRoute.queue, newLocalTransportTestMessage(100+i, 64), clientconnect.CarrierReliabilityReliable)
			}()
			synctest.Wait()
		}
		read(time.Hour)
		synctest.Wait()
		for i := range waitingCount {
			select {
			case result := <-waitingDone[i]:
				events = append(events, fmt.Sprintf("sender %d in=%t", 100+i, result == pooledMessageSendDelivered))
				waitingDone[i] <- result
			default:
				events = append(events, fmt.Sprintf("sender %d waiting", 100+i))
			}
		}
		read(time.Hour)
		<-waitingDone[0]
		<-waitingDone[1]

		// the socket reader ends: the reader takes the rest, then the route
		// is closed and no longer read
		receiveRoute.close()
		for range bound {
			read(time.Hour)
		}
		read(time.Second)

		routeManager.CloseMultiRouteReader(reader)
		routeManager.RemoveTransport(transport)
		returnQueuedPooledMessages(receiveRoute.queue)
	})
	return events
}

// A resident's receive route, a queue that allocates as it fills, keeps the
// semantics of the channel of its bound for its socket reader and the
// client's reader: the bound, waiting senders entering in order, messages
// leaving in order, and close after the last message.
func TestResidentReceiveRouteQueueKeepsChannelSemantics(t *testing.T) {
	warmLocalTransportPool()
	channelEvents := runResidentReceiveRouteScriptForTest(t, newChannelRouteForTest)
	queueEvents := runResidentReceiveRouteScriptForTest(t, newReceiveQueueRouteForTest)
	if !slices.Equal(channelEvents, queueEvents) {
		t.Fatalf("the queue route differs from the channel route:\nchannel %q\nqueue   %q", channelEvents, queueEvents)
	}
	want := []string{}
	for i := range 8 {
		want = append(want, fmt.Sprintf("send %d result=%d len=%d", i, messageQueueSent, i+1))
	}
	want = append(want,
		fmt.Sprintf("send 8 result=%d len=8", messageQueueFull),
		"read 0 len=8",
		"sender 100 in=true",
		"sender 101 waiting",
		"read 1 len=8",
	)
	for i := 2; i < 8; i++ {
		want = append(want, fmt.Sprintf("read %d len=%d", i, 9-i))
	}
	want = append(want,
		"read 100 len=1",
		"read 101 len=0",
		"read none err=<nil>",
	)
	if !slices.Equal(queueEvents, want) {
		t.Fatalf("queue route events:\n%q\nwant\n%q", queueEvents, want)
	}
}

// A message of the concurrency test: its producer and sequence.
func newRouteQueueOrderMessage(producer int, sequence int) []byte {
	message := clientconnect.MessagePoolGet(16)
	binary.BigEndian.PutUint32(message[0:4], uint32(producer))
	binary.BigEndian.PutUint32(message[4:8], uint32(sequence))
	return message
}

// Many client writers on one send route, and many socket readers on one
// receive route, against the resident's writer and the client's reader: every
// message arrives exactly once, each producer's in order, and the routes never
// hold more than their bound. Run with -race.
func TestResidentRouteQueuesConcurrentProducersAndConsumers(t *testing.T) {
	warmLocalTransportPool()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const bound = 16
	const producerCount = 8
	const messageCount = 400
	routeManager := clientconnect.NewRouteManagerWithLogger(ctx, "route-queue-race", clientconnect.NewNoopLogger())
	destination := clientconnect.DestinationId(clientconnect.NewId())

	send := newRouteSendQueue(bound)
	sendTransport := clientconnect.NewSendClientTransport(destination)
	routeManager.UpdateTransportWithProperties(sendTransport, []clientconnect.Route{send.route()}, clientconnect.TransferCarrierProperties{RouteQueue: send.routeQueue()})
	receive := newMessageQueue(bound)
	receiveTransport := clientconnect.NewReceiveGatewayTransport()
	routeManager.UpdateTransportWithProperties(receiveTransport, []clientconnect.Route{receive.route()}, clientconnect.TransferCarrierProperties{
		ReceiveReliability: clientconnect.CarrierReliabilityReliable,
		RouteQueue:         receive.routeQueue(),
	})

	checkOrder := func(direction string, next []int, message []byte) {
		producer := int(binary.BigEndian.Uint32(message[0:4]))
		sequence := int(binary.BigEndian.Uint32(message[4:8]))
		if sequence != next[producer] {
			t.Errorf("%s: producer %d sent %d, want %d", direction, producer, sequence, next[producer])
		}
		next[producer] = sequence + 1
	}

	var producers sync.WaitGroup
	// client writers on the send route, some writing without waiting first
	for producer := range producerCount {
		writer := routeManager.OpenMultiRouteWriter(destination)
		producers.Add(1)
		go func() {
			defer producers.Done()
			defer routeManager.CloseMultiRouteWriter(writer)
			for sequence := range messageCount {
				message := newRouteQueueOrderMessage(producer, sequence)
				if producer%2 == 0 {
					if delivered, _ := writer.WriteDetailed(ctx, message, 0); delivered {
						continue
					}
				}
				if delivered, err := writer.WriteDetailed(ctx, message, time.Hour); !delivered {
					clientconnect.MessagePoolReturn(message)
					t.Errorf("send route write %d/%d: %v", producer, sequence, err)
					return
				}
			}
		}()
	}
	// socket readers on the receive route
	for producer := range producerCount {
		producers.Add(1)
		go func() {
			defer producers.Done()
			for sequence := range messageCount {
				message := newRouteQueueOrderMessage(producer, sequence)
				if result := sendPooledReceive(ctx.Done(), nil, receive, message, clientconnect.CarrierReliabilityReliable); result != pooledMessageSendDelivered {
					t.Errorf("receive route send %d/%d: %d", producer, sequence, result)
					return
				}
			}
		}()
	}

	var consumers sync.WaitGroup
	consumers.Add(2)
	// the resident's writer: waits on head, gathers batches, as the exchange
	// socket writer does
	go func() {
		defer consumers.Done()
		next := make([]int, producerCount)
		var batch [][]byte
		for received := 0; received < producerCount*messageCount; {
			if capacity := send.capacity(); capacity < send.len() || capacity != bound {
				t.Errorf("send route holds %d of %d", send.len(), capacity)
			}
			var message []byte
			if ready, result := send.tryReceive(); result == messageQueueReceived {
				message = ready
			} else {
				select {
				case <-ctx.Done():
					t.Errorf("send route received %d of %d", received, producerCount*messageCount)
					return
				case message = <-send.head():
					send.received()
				}
			}
			batch, _, _ = send.tryReceiveBatch(append(batch[:0], message), ByteCount(len(message)), 8, 1024*1024, nil)
			for _, message := range batch {
				checkOrder("send route", next, message)
				clientconnect.MessagePoolReturn(message)
			}
			received += len(batch)
			clear(batch)
		}
	}()
	// the client's reader
	go func() {
		defer consumers.Done()
		reader := routeManager.OpenMultiRouteReader(clientconnect.DestinationId(clientconnect.NewId()))
		defer routeManager.CloseMultiRouteReader(reader)
		next := make([]int, producerCount)
		for received := 0; received < producerCount*messageCount; received += 1 {
			if receive.capacity() < receive.len() {
				t.Errorf("receive route holds %d of %d", receive.len(), receive.capacity())
			}
			message, err := reader.Read(ctx, time.Hour)
			if message == nil {
				t.Errorf("receive route received %d of %d: %v", received, producerCount*messageCount, err)
				return
			}
			checkOrder("receive route", next, message)
			clientconnect.MessagePoolReturn(message)
		}
	}()
	producers.Wait()
	consumers.Wait()
	if send.len() != 0 || receive.len() != 0 {
		t.Fatalf("routes kept %d and %d messages", send.len(), receive.len())
	}
	routeManager.RemoveTransport(sendTransport)
	routeManager.RemoveTransport(receiveTransport)
}

// The bytes of the three channels a resident made for a transport and a
// forward before CPU21-LAZYCHAN: 4096 slots of a slice header each.
const residentChannelRouteByteCountForTest = 3 * 4096 * 24

// An idle resident transport and forward hold a few hundred bytes of queue
// where the channels they replace held 288 KiB, allocated and zeroed up front
// and scanned by every collection: the live heap of a resident with many idle
// transports and forwards is under a twentieth of what the channels held.
func TestResidentIdleTransportAndForwardHoldFewBytes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultExchangeSettings()
	if settings.ExchangeBufferSize != 4096 {
		t.Fatalf("exchange buffer size %d, want the production 4096", settings.ExchangeBufferSize)
	}
	resident := newResidentCallbackLifecycleFixture(t, ctx, settings)
	defer func() {
		resident.Cancel()
		if err := resident.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	idle := func(context.Context, []byte) bool { return true }

	const count = 200
	closes := make([]func(), 0, 2*count)
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range count {
		_, _, closeTransport, err := resident.AddTransport()
		if err != nil {
			t.Fatal(err)
		}
		_, closeForward, err := resident.addForwardWithReceive(idle)
		if err != nil {
			t.Fatal(err)
		}
		closes = append(closes, closeTransport, closeForward)
	}
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)
	perPair := (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / count
	t.Logf("live heap per idle transport and forward: %d bytes (channels: %d)", perPair, residentChannelRouteByteCountForTest)
	if residentChannelRouteByteCountForTest/20 <= perPair {
		t.Fatalf("an idle transport and forward hold %d bytes of live heap, want under %d (a twentieth of the channels' %d)", perPair, residentChannelRouteByteCountForTest/20, residentChannelRouteByteCountForTest)
	}
	for _, close := range closes {
		close()
	}
}

// A send route holds bound messages: bound - 1 in the queue and the last in
// its tail, which a write without waiting takes as a channel takes its last
// slot. A writer's message left in the tail of an empty queue, before its
// sent(), is the next message taken, and a drain returns it.
func TestRouteSendQueueTailIsItsLastSlot(t *testing.T) {
	warmLocalTransportPool()
	queue := newRouteSendQueue(4)
	if queue.capacity() != 4 || queue.bound != 3 || cap(queue.tailMessages) != 1 {
		t.Fatalf("capacity %d, queue bound %d, tail %d", queue.capacity(), queue.bound, cap(queue.tailMessages))
	}
	routeQueue := queue.routeQueue()
	for i := range 4 {
		if !routeQueue.TrySend(newLocalTransportTestMessage(i, 64)) {
			t.Fatalf("send %d refused below the bound", i)
		}
	}
	if len(queue.tailMessages) != 1 || queue.len() != 4 {
		t.Fatalf("tail %d, len %d, want the fourth message in the tail", len(queue.tailMessages), queue.len())
	}
	refused := newLocalTransportTestMessage(4, 64)
	if routeQueue.TrySend(refused) {
		t.Fatal("a full route took a fifth message")
	}
	clientconnect.MessagePoolReturn(refused)
	for i := range 4 {
		message, result := queue.tryReceive()
		if result != messageQueueReceived || localTransportTestMessageIndex(message) != i {
			t.Fatalf("receive %d: result %d", i, result)
		}
		clientconnect.MessagePoolReturn(message)
	}

	// a writer sent on the tail of the empty queue and has not yet called sent()
	queue.tailMessages <- newLocalTransportTestMessage(10, 64)
	message, result := queue.tryReceive()
	if result != messageQueueReceived || localTransportTestMessageIndex(message) != 10 {
		t.Fatalf("the tail's message of an empty queue was not taken: result %d", result)
	}
	clientconnect.MessagePoolReturn(message)
	queue.tailMessages <- newLocalTransportTestMessage(11, 64)
	returnQueuedPooledMessages(queue)
	if len(queue.tailMessages) != 0 || queue.len() != 0 {
		t.Fatal("a drain left the tail's message")
	}

	// below bound 3 the route is a channel of the bound, as it was
	for _, bound := range []int{0, 1, 2} {
		small := newRouteSendQueue(bound)
		if small.tailMessages != nil || small.routeQueue() != nil || cap(small.route()) != bound || small.capacity() != bound {
			t.Fatalf("bound %d: a send route below bound 3 is not its channel queue", bound)
		}
	}
}

// A write without waiting stays behind the message in a full send route's
// tail, also when the receiver takes from head, which needs no lock, between
// the write's admit and its look at the room. The write is not refused either:
// the take left a place, as in a channel.
func TestRouteSendQueueTrySendKeepsOrderWhenHeadIsTakenMidway(t *testing.T) {
	warmLocalTransportPool()
	const bound = 4
	queue := newRouteSendQueue(bound)
	routeQueue := queue.routeQueue()
	for i := range bound {
		if !routeQueue.TrySend(newLocalTransportTestMessage(i, 64)) {
			t.Fatalf("send %d refused below the bound", i)
		}
	}
	if len(queue.tailMessages) != 1 {
		t.Fatalf("tail %d, want the last message in it", len(queue.tailMessages))
	}

	order := []int{}
	head := queue.head()
	queue.afterTrySendAdmitForTest = func() {
		queue.afterTrySendAdmitForTest = nil
		select {
		case message := <-head:
			order = append(order, localTransportTestMessageIndex(message))
			clientconnect.MessagePoolReturn(message)
		default:
			t.Error("the full route's head is empty")
		}
	}
	message := newLocalTransportTestMessage(bound, 64)
	if !routeQueue.TrySend(message) {
		clientconnect.MessagePoolReturn(message)
		t.Error("a write was refused while the route had room")
	}
	if queue.afterTrySendAdmitForTest != nil {
		t.Fatal("the write did not reach the step under test")
	}
	queue.received()

	for {
		message, result := queue.tryReceive()
		if result != messageQueueReceived {
			break
		}
		order = append(order, localTransportTestMessageIndex(message))
		clientconnect.MessagePoolReturn(message)
	}
	if want := []int{0, 1, 2, 3, 4}; !slices.Equal(order, want) {
		t.Fatalf("the route's messages left in the order %v, want %v", order, want)
	}
}
