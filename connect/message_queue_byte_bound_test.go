// The byte bound of a message queue: full from a number of bytes on, behind its
// oldest message, and otherwise the queue it was.
package connect

import (
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func byteBoundTestMessage(index int, byteCount int) []byte {
	message := make([]byte, byteCount)
	message[0], message[1] = byte(index>>8), byte(index)
	return message
}

func byteBoundTestIndex(message []byte) int {
	return int(message[0])<<8 | int(message[1])
}

// Small messages fill a queue by their number, large ones by their bytes: the
// one in head, and those behind it until they reach the bound.
func TestMessageQueueIsFullByNumberOrByBytes(t *testing.T) {
	for _, c := range []struct {
		name             string
		messageByteCount int
		want             int
	}{
		{"by number", 100, 32},
		{"by bytes", 1400, 1 + 12},
		{"by bytes of large messages", 11000, 1 + 2},
		{"past the bound with each", 20000, 1 + 1},
	} {
		queue := newMessageQueue(32).withByteBound(16 * 1024)
		count := 0
		for queue.trySend(byteBoundTestMessage(count, c.messageByteCount)) == messageQueueSent {
			count += 1
		}
		if count != c.want {
			t.Errorf("%s: a queue took %d messages of %d bytes, want %d", c.name, count, c.messageByteCount, c.want)
		}
		// a route has its tail beside the queue
		route := newRouteSendQueue(33).withByteBound(16 * 1024)
		count = 0
		for route.trySend(byteBoundTestMessage(count, c.messageByteCount)) == messageQueueSent {
			count += 1
		}
		if count != c.want+1 {
			t.Errorf("%s: a route took %d messages of %d bytes, want %d", c.name, count, c.messageByteCount, c.want+1)
		}
	}
}

// Each way to receive gives the bytes it took to the senders that wait, in the
// order they came.
func TestMessageQueueBytesMakeRoomForWaitingSenders(t *testing.T) {
	for name, receive := range map[string]func(queue *messageQueue) []byte{
		"head": func(queue *messageQueue) []byte {
			message := <-queue.head()
			queue.received()
			return message
		},
		"tryReceive": func(queue *messageQueue) []byte {
			message, _ := queue.tryReceive()
			return message
		},
		"tryReceiveBatch": func(queue *messageQueue) []byte {
			batch, _, _ := queue.tryReceiveBatch(nil, 0, 1, 1<<20, nil)
			return batch[0]
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const messageByteCount = 11000
				queue := newMessageQueue(32).withByteBound(16 * 1024)
				const held = 3
				const waiting = 3
				for index := range held {
					if result := queue.trySend(byteBoundTestMessage(index, messageByteCount)); result != messageQueueSent {
						t.Fatalf("message %d: %d", index, result)
					}
				}
				var senders sync.WaitGroup
				for index := held; index < held+waiting; index += 1 {
					senders.Add(1)
					go func() {
						defer senders.Done()
						if result := queue.sendWait(byteBoundTestMessage(index, messageByteCount), nil, nil, nil); result != messageQueueSent {
							t.Errorf("message %d: %d", index, result)
						}
					}()
					synctest.Wait()
				}
				if got := queue.len(); got != held {
					t.Fatalf("the full queue holds %d messages, want %d", got, held)
				}
				for want := range held + waiting {
					if got := byteBoundTestIndex(receive(queue)); got != want {
						t.Fatalf("message %d came in place of %d", got, want)
					}
					synctest.Wait()
					if got, wantLen := queue.len(), min(held, held+waiting-1-want); got != wantLen {
						t.Errorf("after message %d the queue holds %d messages, want %d", want, got, wantLen)
					}
				}
				senders.Wait()
			})
		})
	}
}

// Messages of any size, waiting and trying senders, and every way to receive:
// each message arrives once and each sender's in order, and nobody waits for
// ever on a queue that others empty.
func TestMessageQueueWithAByteBoundLosesNothing(t *testing.T) {
	const senderCount = 4
	const messageCount = 3000
	for _, route := range []bool{false, true} {
		queue := newMessageQueue(8).withByteBound(4096)
		if route {
			queue = newRouteSendQueue(8).withByteBound(4096)
		}
		var senders sync.WaitGroup
		for sender := range senderCount {
			senders.Add(1)
			go func() {
				defer senders.Done()
				random := rand.New(rand.NewPCG(1, uint64(sender)))
				for index := range messageCount {
					message := byteBoundTestMessage(index, 3+random.IntN(3000))
					message[2] = byte(sender)
					if queue.trySend(message) == messageQueueSent {
						continue
					}
					if route {
						// as a writer that found the route full
						queue.route() <- message
						queue.sent()
					} else if result := queue.sendWait(message, nil, nil, nil); result != messageQueueSent {
						t.Errorf("message %d: %d", index, result)
						return
					}
				}
			}()
		}
		next := [senderCount]int{}
		random := rand.New(rand.NewPCG(2, 0))
		timeout := time.After(time.Minute)
		take := func(message []byte) {
			sender := message[2]
			if got := byteBoundTestIndex(message); got != next[sender] {
				t.Fatalf("sender %d: message %d came in place of %d", sender, got, next[sender])
			}
			next[sender] += 1
		}
		for received := 0; received < senderCount*messageCount; {
			switch random.IntN(3) {
			case 0:
				if message, result := queue.tryReceive(); result == messageQueueReceived {
					take(message)
					received += 1
				}
			case 1:
				batch, _, _ := queue.tryReceiveBatch(nil, 0, 1+random.IntN(6), 8192, nil)
				for _, message := range batch {
					take(message)
				}
				received += len(batch)
			default:
				select {
				case message := <-queue.head():
					queue.received()
					take(message)
					received += 1
				case <-timeout:
					t.Fatalf("%d of %d messages came", received, senderCount*messageCount)
				}
			}
		}
		senders.Wait()
		if queue.ringByteCount != 0 || queue.len() != 0 {
			t.Errorf("the empty queue counts %d bytes and %d messages", queue.ringByteCount, queue.len())
		}
	}
}
