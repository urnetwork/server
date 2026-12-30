package connect

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// A residentIngressQueue's operations, or a channel's as the resident used it.
type ingressQueueForTest interface {
	trySend(item int) bool
	tryReceive() (int, bool)
	head() <-chan int
	received()
	len() int
}

type ingressChannelForTest chan int

func (self ingressChannelForTest) trySend(item int) bool {
	select {
	case self <- item:
		return true
	default:
		return false
	}
}

func (self ingressChannelForTest) tryReceive() (int, bool) {
	select {
	case item := <-self:
		return item, true
	default:
		return 0, false
	}
}

func (self ingressChannelForTest) head() <-chan int {
	return self
}

func (self ingressChannelForTest) received() {
}

func (self ingressChannelForTest) len() int {
	return len(self)
}

// One script of sends without waiting, receives without waiting and receives
// through head, with the outcome of each.
func runIngressQueueScriptForTest(queue ingressQueueForTest, bound int) []string {
	events := []string{}
	next := 0
	send := func(count int) {
		for range count {
			events = append(events, fmt.Sprintf("send %d %t len=%d", next, queue.trySend(next), queue.len()))
			next += 1
		}
	}
	take := func(count int) {
		for range count {
			item, ok := queue.tryReceive()
			events = append(events, fmt.Sprintf("take %d %t len=%d", item, ok, queue.len()))
		}
	}
	takeHead := func(count int) {
		for range count {
			select {
			case item := <-queue.head():
				queue.received()
				events = append(events, fmt.Sprintf("head %d len=%d", item, queue.len()))
			default:
				events = append(events, fmt.Sprintf("head none len=%d", queue.len()))
			}
		}
	}
	send(bound + 2)
	take(1)
	send(2)
	takeHead(2)
	send(bound)
	for range 3 {
		takeHead(1)
		take(1)
		send(1)
	}
	takeHead(bound + 2)
	take(1)
	send(1)
	takeHead(1)
	return events
}

// The resident's callback ingress queues, which allocate as they fill, keep
// the semantics of the channels of their bound: a send without waiting is
// taken exactly while the queue holds fewer than bound items, items leave in
// the order they entered, and the consumer's head and the drains' receives
// see the same items at the same times.
func TestResidentIngressQueueKeepsChannelSemantics(t *testing.T) {
	for _, bound := range []int{0, 1, 2, 3, 5, 16} {
		channelEvents := runIngressQueueScriptForTest(make(ingressChannelForTest, bound), bound)
		queueEvents := runIngressQueueScriptForTest(newResidentIngressQueue[int](bound), bound)
		if !slices.Equal(channelEvents, queueEvents) {
			t.Fatalf("bound %d: the queue differs from the channel:\nchannel %q\nqueue   %q", bound, channelEvents, queueEvents)
		}
	}
}

// A nil queue is a nil channel, as a resident's ingress was before its
// callback workers started: it refuses every send, holds nothing, and its head
// never fires. A resident whose construction ends before the workers start
// drains its control queue in CloseAndWait, which panicked on a nil queue
// (TestResidentConstructionAbort*).
func TestResidentIngressQueueNilIsANilChannel(t *testing.T) {
	var queue *residentIngressQueue[int]
	channelEvents := runIngressQueueScriptForTest(ingressChannelForTest(nil), 0)
	queueEvents := runIngressQueueScriptForTest(queue, 0)
	if !slices.Equal(channelEvents, queueEvents) {
		t.Fatalf("the nil queue differs from the nil channel:\nchannel %q\nqueue   %q", channelEvents, queueEvents)
	}
	if queue.capacity() != 0 || queue.len() != 0 || queue.head() != nil {
		t.Fatal("a nil queue is not empty with a nil head")
	}
	resident := &Resident{}
	resident.drainControlPayloads()
}

// An item taken from the queue leaves no reference in its slot, so a resident
// keeps no payload reachable after its consumer took it, and the ring grows
// only as far as the queue fills.
func TestResidentIngressQueueClearsTakenSlotsAndGrowsAsItFills(t *testing.T) {
	queue := newResidentIngressQueue[residentForwardIngress](256)
	if queue.ring != nil {
		t.Fatal("an empty queue made its ring")
	}
	for i := range 10 {
		if !queue.trySend(residentForwardIngress{transferFrameBytes: make([]byte, 1+i)}) {
			t.Fatalf("send %d refused below the bound", i)
		}
	}
	// head holds one, the ring nine: doubled from one slot to 16
	if len(queue.ring) != 16 {
		t.Fatalf("ring of %d slots for nine items, want 16", len(queue.ring))
	}
	for i := range 10 {
		message, ok := queue.tryReceive()
		if !ok || len(message.transferFrameBytes) != 1+i {
			t.Fatalf("receive %d: %t %d", i, ok, len(message.transferFrameBytes))
		}
	}
	for i, slot := range queue.ring {
		if slot.transferFrameBytes != nil {
			t.Fatalf("ring slot %d kept a taken payload", i)
		}
	}
}

// Many producers that send without waiting, retrying a refusal, and the one
// consumer that waits on head: every item arrives exactly once, each
// producer's in order, and the queue never holds more than its bound. Run
// with -race.
func TestResidentIngressQueueConcurrentProducersAndConsumer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const bound = 16
	const producerCount = 8
	const itemCount = 2000
	queue := newResidentIngressQueue[[2]int](bound)
	var producers sync.WaitGroup
	for producer := range producerCount {
		producers.Add(1)
		go func() {
			defer producers.Done()
			for sequence := 0; sequence < itemCount; {
				if queue.trySend([2]int{producer, sequence}) {
					sequence += 1
					continue
				}
				select {
				case <-ctx.Done():
					t.Errorf("producer %d stopped at %d", producer, sequence)
					return
				default:
					runtime.Gosched()
				}
			}
		}()
	}
	next := make([]int, producerCount)
	for received := 0; received < producerCount*itemCount; received += 1 {
		if bound < queue.len() {
			t.Fatalf("queue holds %d of %d", queue.len(), bound)
		}
		var item [2]int
		if ready, ok := queue.tryReceive(); ok {
			item = ready
		} else {
			select {
			case <-ctx.Done():
				t.Fatalf("received %d of %d", received, producerCount*itemCount)
			case item = <-queue.head():
				queue.received()
			}
		}
		if item[1] != next[item[0]] {
			t.Fatalf("producer %d sent %d, want %d", item[0], item[1], next[item[0]])
		}
		next[item[0]] = item[1] + 1
	}
	producers.Wait()
	if queue.len() != 0 {
		t.Fatalf("queue kept %d items", queue.len())
	}
}

// A resident's 16 forward ingress shards, started and idle, hold about 500
// bytes each with their consumers (8 KB a resident) where the channels of their
// bounds held 18 KiB each (316 KB a resident measured), allocated up front and
// scanned by every collection. The control queue's channel was another 6 KiB.
func TestResidentIdleForwardIngressShardsHoldFewBytes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultExchangeSettings()
	shardCount := settings.ResidentForwardQueueShardCount
	if shardCount != 16 || settings.ResidentForwardQueueSize != 4096 {
		t.Fatalf("forward ingress %d in %d shards, want the production 4096 in 16", settings.ResidentForwardQueueSize, shardCount)
	}
	channelByteCount := int64(settings.ResidentForwardQueueSize) * int64(unsafe.Sizeof(residentForwardIngress{}))

	const count = 20
	residents := make([]*Resident, 0, count)
	for range count {
		residents = append(residents, newResidentCallbackLifecycleFixture(t, ctx, settings))
	}
	defer func() {
		for _, resident := range residents {
			resident.Cancel()
			if err := resident.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
		}
	}()
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for _, resident := range residents {
		for shardIndex := range shardCount {
			if !resident.forwardIngressAdmission.start() {
				t.Fatal("forward ingress was not admitted")
			}
			queue := resident.startClientForwardIngress(shardIndex)
			resident.forwardIngressAdmission.done()
			if queue == nil {
				t.Fatalf("forward shard %d did not start", shardIndex)
			}
		}
	}
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)
	perResident := (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / count
	t.Logf("live heap per resident's started idle forward shards: %d bytes (channels: %d)", perResident, channelByteCount)
	if channelByteCount/8 <= perResident {
		t.Fatalf("a resident's idle forward shards hold %d bytes, want under %d (an eighth of the channels' %d)", perResident, channelByteCount/8, channelByteCount)
	}
}
