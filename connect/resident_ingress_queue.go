// A bounded FIFO queue that allocates as it fills, for a resident's callback
// ingress (CPU21-LAZYCHAN): the control queue and the destination-stable
// forward shards. They were channels made at their bound, ResidentControlQueueSize
// slots of a frame slice (6 KiB) and a shard's share of ResidentForwardQueueSize
// (256 slots of a path and a payload, 18 KiB), pointer-holding, so every GC
// cycle scanned every slot of every resident, for queues that mostly hold a
// few frames at a time.
//
// The queue keeps the channel's semantics where the resident relies on them:
//   - its bound: a send never waits, and is refused exactly when the queue
//     holds bound items, as a non-blocking channel send is;
//   - order: items leave in the order they entered;
//   - select: one consumer selects on head(), a channel that holds the oldest
//     item, and calls received() after each receive from it; tryReceive takes
//     the oldest item without waiting, for the drains.
//
// The queue is never closed, as the channels were not: an admitted callback can
// never send on a closed queue during teardown. A nil queue is a nil channel,
// as a resident's was before its callback workers start: it holds nothing,
// refuses every send, and its head never fires, so a resident whose
// construction ends early drains it as it drained the nil channel.
//
// A queue of bound 0 or 1 is exactly a channel of that capacity, its head.
// Above 1, an item in head is older than every item in the ring, which holds
// the rest in order and doubles from one slot as it fills, up to bound slots.
// Only the consumer, through head() and received(), moves the ring's first
// item into head. A slot an item leaves is cleared, so the queue keeps no
// payload reachable after it is taken.
//
// Safe for concurrent use.
package connect

import (
	"sync"
)

type residentIngressQueue[T any] struct {
	bound int
	// the channel the consumer selects on, with capacity min(bound, 1)
	headItems chan T

	stateLock sync.Mutex
	// the items after head's, oldest at ringStart
	ring      []T
	ringStart int
	ringCount int
}

// A negative bound is 0.
func newResidentIngressQueue[T any](bound int) *residentIngressQueue[T] {
	bound = max(0, bound)
	return &residentIngressQueue[T]{
		bound:     bound,
		headItems: make(chan T, min(bound, 1)),
	}
}

// Bound 0 or 1, or a nil queue: the queue is its head channel, nil for a nil
// queue.
func (self *residentIngressQueue[T]) isChannel() bool {
	return self == nil || self.bound <= 1
}

func (self *residentIngressQueue[T]) channel() chan T {
	if self == nil {
		return nil
	}
	return self.headItems
}

// Sends without waiting. False leaves the item with the caller: the queue
// holds bound items.
func (self *residentIngressQueue[T]) trySend(item T) bool {
	if self.isChannel() {
		select {
		case self.channel() <- item:
			return true
		default:
			return false
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.bound <= self.lenWithLock() {
		return false
	}
	if self.ringCount == 0 {
		// nothing queued ahead of it: a consumer waiting on head takes it at once
		select {
		case self.headItems <- item:
			return true
		default:
		}
	}
	if self.ringCount == len(self.ring) {
		// double, as append grows a slice, up to the bound
		ring := make([]T, min(max(1, 2*len(self.ring)), self.bound))
		for i := range self.ringCount {
			ring[i] = self.ring[(self.ringStart+i)%len(self.ring)]
		}
		self.ring = ring
		self.ringStart = 0
	}
	self.ring[(self.ringStart+self.ringCount)%len(self.ring)] = item
	self.ringCount += 1
	return true
}

// The channel the consumer selects on. Evaluate it at each select: it first
// moves the oldest queued item into the channel. Call received() after each
// receive from it.
func (self *residentIngressQueue[T]) head() <-chan T {
	if !self.isChannel() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.settleWithLock()
	}
	return self.channel()
}

// Follows a receive from head(): moves the next item into head.
func (self *residentIngressQueue[T]) received() {
	if self.isChannel() {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.settleWithLock()
}

// Takes the oldest item without waiting.
func (self *residentIngressQueue[T]) tryReceive() (T, bool) {
	var zero T
	if self.isChannel() {
		select {
		case item := <-self.channel():
			return item, true
		default:
			return zero, false
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	select {
	case item := <-self.headItems:
		return item, true
	default:
	}
	if self.ringCount == 0 {
		return zero, false
	}
	item := self.ring[self.ringStart]
	self.ring[self.ringStart] = zero
	self.ringStart = (self.ringStart + 1) % len(self.ring)
	self.ringCount -= 1
	return item, true
}

// The items the queue holds.
func (self *residentIngressQueue[T]) len() int {
	if self.isChannel() {
		return len(self.channel())
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.lenWithLock()
}

func (self *residentIngressQueue[T]) capacity() int {
	if self == nil {
		return 0
	}
	return self.bound
}

// Head's count only falls outside the lock, as the consumer takes from it, so
// the count is never more than the queue holds.
func (self *residentIngressQueue[T]) lenWithLock() int {
	return len(self.headItems) + self.ringCount
}

// Moves the ring's oldest item into head while head has room.
func (self *residentIngressQueue[T]) settleWithLock() {
	var zero T
	for 0 < self.ringCount {
		select {
		case self.headItems <- self.ring[self.ringStart]:
			self.ring[self.ringStart] = zero
			self.ringStart = (self.ringStart + 1) % len(self.ring)
			self.ringCount -= 1
		default:
			return
		}
	}
}
