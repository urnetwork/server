package connect

import (
	"context"
	"sync"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// The resident's writer on a send route, as the exchange socket writer reads
// it: a ready message, else a wait on head, then a gather of up to batchCount.
// Returns each message to the pool and ends after count messages.
func consumeResidentSendRouteForBenchmark(ctx context.Context, source pooledMessageSource, count int, batchCount int) {
	var batch [][]byte
	for received := 0; received < count; {
		var message []byte
		if ready, result := source.tryReceive(); result == messageQueueReceived {
			message = ready
		} else {
			select {
			case <-ctx.Done():
				return
			case message = <-source.head():
				source.received()
			}
		}
		batch, _, _ = source.tryReceiveBatch(append(batch[:0], message), ByteCount(len(message)), batchCount, 1024*1024, nil)
		for _, message := range batch {
			clientconnect.MessagePoolReturn(message)
		}
		received += len(batch)
		clear(batch)
	}
}

// A route manager with one resident send route of the production bound.
func newResidentSendRouteForBenchmark(b *testing.B, ctx context.Context, newRoute func(int) residentRouteForTest) (*clientconnect.RouteManager, clientconnect.TransferPath, residentRouteForTest) {
	routeManager := clientconnect.NewRouteManagerWithLogger(ctx, "resident-route-benchmark", clientconnect.NewNoopLogger())
	destination := clientconnect.DestinationId(clientconnect.NewId())
	sendRoute := newRoute(DefaultExchangeSettings().ExchangeBufferSize)
	routeManager.UpdateTransportWithProperties(
		clientconnect.NewSendClientTransport(destination),
		[]clientconnect.Route{sendRoute.route},
		clientconnect.TransferCarrierProperties{RouteQueue: sendRoute.routeQueue},
	)
	return routeManager, destination, sendRoute
}

// One client writer hands messages one at a time to the resident's writer
// waiting on the route: the cost of a message through the route.
func benchmarkResidentSendRouteHandoff(b *testing.B, newRoute func(int) residentRouteForTest) {
	warmLocalTransportPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeManager, destination, sendRoute := newResidentSendRouteForBenchmark(b, ctx, newRoute)
	writer := routeManager.OpenMultiRouteWriter(destination)
	defer routeManager.CloseMultiRouteWriter(writer)
	consumed := make(chan struct{})
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		defer close(consumed)
		consumeResidentSendRouteForBenchmark(ctx, sendRoute.queue, b.N, 1)
	}()
	for range b.N {
		message := clientconnect.MessagePoolGet(64)
		if delivered, err := writer.WriteDetailed(ctx, message, time.Hour); !delivered {
			b.Fatalf("write: %v", err)
		}
	}
	<-consumed
}

func BenchmarkResidentSendRouteHandoffQueue(b *testing.B) {
	benchmarkResidentSendRouteHandoff(b, newSendQueueRouteForTest)
}

func BenchmarkResidentSendRouteHandoffChannel(b *testing.B) {
	benchmarkResidentSendRouteHandoff(b, newChannelRouteForTest)
}

// Four client writers keep the route at its bound while the resident's
// writer gathers batches of up to 32: the throughput of a full route, where
// every message a writer sends waits for room.
func benchmarkResidentSendRouteFull(b *testing.B, newRoute func(int) residentRouteForTest) {
	warmLocalTransportPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeManager, destination, sendRoute := newResidentSendRouteForBenchmark(b, ctx, newRoute)
	fill := routeManager.OpenMultiRouteWriter(destination)
	defer routeManager.CloseMultiRouteWriter(fill)
	bound := sendRoute.queue.capacity()
	for range bound {
		if delivered, _ := fill.WriteDetailed(ctx, clientconnect.MessagePoolGet(64), 0); !delivered {
			b.Fatal("fill refused below the bound")
		}
	}
	const writerCount = 4
	b.ReportAllocs()
	b.ResetTimer()
	var writers sync.WaitGroup
	for i := range writerCount {
		writer := routeManager.OpenMultiRouteWriter(destination)
		writers.Add(1)
		go func() {
			defer writers.Done()
			defer routeManager.CloseMultiRouteWriter(writer)
			for j := i; j < b.N; j += writerCount {
				message := clientconnect.MessagePoolGet(64)
				if delivered, _ := writer.WriteDetailed(ctx, message, time.Hour); !delivered {
					clientconnect.MessagePoolReturn(message)
					return
				}
			}
		}()
	}
	consumeResidentSendRouteForBenchmark(ctx, sendRoute.queue, b.N+bound, 32)
	writers.Wait()
}

func BenchmarkResidentSendRouteFullQueue(b *testing.B) {
	benchmarkResidentSendRouteFull(b, newSendQueueRouteForTest)
}

func BenchmarkResidentSendRouteFullChannel(b *testing.B) {
	benchmarkResidentSendRouteFull(b, newChannelRouteForTest)
}

// The resident's socket reader hands messages to the client's reader through
// a receive route of the production bound.
func benchmarkResidentReceiveRoute(b *testing.B, newRoute func(int) residentRouteForTest) {
	warmLocalTransportPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeManager := clientconnect.NewRouteManagerWithLogger(ctx, "resident-route-benchmark", clientconnect.NewNoopLogger())
	receiveRoute := newRoute(DefaultExchangeSettings().ExchangeBufferSize)
	routeManager.UpdateTransportWithProperties(
		clientconnect.NewReceiveGatewayTransport(),
		[]clientconnect.Route{receiveRoute.route},
		clientconnect.TransferCarrierProperties{
			ReceiveReliability: clientconnect.CarrierReliabilityReliable,
			RouteQueue:         receiveRoute.routeQueue,
		},
	)
	reader := routeManager.OpenMultiRouteReader(clientconnect.DestinationId(clientconnect.NewId()))
	defer routeManager.CloseMultiRouteReader(reader)
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		for range b.N {
			if sendPooledReceive(ctx.Done(), nil, receiveRoute.queue, clientconnect.MessagePoolGet(64), clientconnect.CarrierReliabilityReliable) != pooledMessageSendDelivered {
				return
			}
		}
	}()
	for range b.N {
		message, err := reader.Read(ctx, time.Hour)
		if message == nil {
			b.Fatalf("read: %v", err)
		}
		clientconnect.MessagePoolReturn(message)
	}
}

func BenchmarkResidentReceiveRouteQueue(b *testing.B) {
	benchmarkResidentReceiveRoute(b, newReceiveQueueRouteForTest)
}

func BenchmarkResidentReceiveRouteChannel(b *testing.B) {
	benchmarkResidentReceiveRoute(b, newChannelRouteForTest)
}

// The queues of one resident transport and one forward at the production
// bound, as made (bytes per op), against the three channels they replace.
func BenchmarkResidentTransportAndForwardQueuesSetup(b *testing.B) {
	bound := DefaultExchangeSettings().ExchangeBufferSize
	b.ReportAllocs()
	for range b.N {
		send := newRouteSendQueue(bound)
		receive := newMessageQueue(bound)
		forward := newMessageQueue(bound)
		if send.capacity()+receive.capacity()+forward.capacity() != 3*bound {
			b.Fatal("capacity")
		}
	}
}

func BenchmarkResidentTransportAndForwardChannelsSetup(b *testing.B) {
	bound := DefaultExchangeSettings().ExchangeBufferSize
	b.ReportAllocs()
	for range b.N {
		send := make(chan []byte, bound)
		receive := make(chan []byte, bound)
		forward := make(chan []byte, bound)
		if cap(send)+cap(receive)+cap(forward) != 3*bound {
			b.Fatal("capacity")
		}
	}
}

// A callback producer offers items without waiting, retrying a refusal, to
// the consumer waiting on a resident ingress queue of the production shard
// bound: the cost of an item through the queue.
func benchmarkResidentIngressHandoff(b *testing.B, queue ingressQueueForTest) {
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		for i := 0; i < b.N; {
			if queue.trySend(i) {
				i += 1
			}
		}
	}()
	for range b.N {
		if _, ok := queue.tryReceive(); ok {
			continue
		}
		<-queue.head()
		queue.received()
	}
}

func BenchmarkResidentIngressHandoffQueue(b *testing.B) {
	benchmarkResidentIngressHandoff(b, newResidentIngressQueue[int](256))
}

func BenchmarkResidentIngressHandoffChannel(b *testing.B) {
	benchmarkResidentIngressHandoff(b, make(ingressChannelForTest, 256))
}
