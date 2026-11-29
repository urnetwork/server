package connect

import (
	"errors"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/urnetwork/connect"
)

// In-process exchange connections.
//
// An edge transport or a resident forward reaches a resident through an
// internal exchange connection. For a resident in this same Exchange that was
// a loopback TCP socket to the process's own listener: each Transfer frame was
// framed and copied into the kernel and out again, a write and a read system
// call per frame or ready batch. For an edge transport a hosted resident is
// the usual case: an edge with no resident for its client nominates one in its
// own exchange (ResidentTransport.Run, nominateLocalResident), and a move
// hands the resident to the edge the client moves to (MOVE.md §5.3). A
// transport reaching another edge without a move forwards over the network
// (MOVE.md §2.1) and keeps its socket; a resident forward is in process only
// when the destination's resident lives here too.
//
// exchangeLocalConn replaces only the socket: both ends run the exchange
// protocol unchanged (header handshake, resident generation match, pings at
// the socket cadence, read and write deadlines, the accepted connection's
// worker and lifecycle, bounded queues on either side). There is no TCP
// keepalive, no-delay or linger; the pings and read deadline still end a
// connection whose peer stops.
//
// Frames cross as whole pooled messages: no framing, copy or system call.
// Each direction is one bounded queue in place of the socket's two kernel
// buffers and the reader's buffered reader, with no stage of its own (connect
// P2PGIG.md, "TCP socket scheduling and ready-only batching"): each end's
// ExchangeBuffer is its only writer and reader. It holds at most
// ExchangeWriteBatchCount messages and ExchangeWriteBatchByteCount bytes (256
// and 256 KiB by default, one write batch), or one larger message when empty,
// up to the frame limit. A full queue blocks the writer until a read, the
// write deadline or a close, as a full socket buffer does. A successful write
// means the message is queued for the peer, as a socket write means its bytes
// reached the kernel; Transfer acknowledgements confirm delivery end to end.
//
// A message's ownership moves with it to the reader. Closing an end is an
// orderly close, unlike the dialing socket's abortive one (SetLinger(0)): the
// peer reads what the closing end had written, in order, then io.EOF, and its
// writes fail with EPIPE; the closing end's reads and writes fail with
// net.ErrClosed and what it had not read returns to the pool. Every owner
// closes its end, so a message the peer never reads returns to the pool then.
// Each end has one reader and one writer at a time, like its ExchangeBuffer;
// Close is safe from any goroutine, any number of times.

var errExchangeLocalStream = errors.New("exchange local connection carries whole messages")

// dialLocalResident's error for a hosted resident of a closing exchange.
var errExchangeClosed = errors.New("exchange closed")

type exchangeLocalAddr struct{}

func (exchangeLocalAddr) Network() string { return "exchange-local" }
func (exchangeLocalAddr) String() string  { return "exchange-local" }

// One direction of an in-process exchange connection.
type exchangeLocalQueue struct {
	maxMessageCount int
	maxByteCount    ByteCount
	// slots a drained queue keeps
	retainedCount int

	mutex     sync.Mutex
	messages  [][]byte
	head      int
	byteCount ByteCount
	// the writer closed: the reader drains the queue, then reads io.EOF
	writerClosed bool
	// the reader closed: nothing is delivered any more
	readerClosed bool

	// One-slot wakes: a signal never blocks and is never lost; a waiter
	// re-checks the queue after every wake, so a stale one is harmless.
	readable chan struct{}
	writable chan struct{}
}

func newExchangeLocalQueue(maxMessageCount int, maxByteCount ByteCount, retainedCount int) *exchangeLocalQueue {
	return &exchangeLocalQueue{
		maxMessageCount: max(1, maxMessageCount),
		maxByteCount:    max(1, maxByteCount),
		retainedCount:   max(0, retainedCount),
		readable:        make(chan struct{}, 1),
		writable:        make(chan struct{}, 1),
	}
}

func exchangeLocalWake(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Appends the leading messages that fit and reports how many it took. An empty
// queue admits a message of any size, so a frame above the byte bound cannot
// stall the connection.
func (self *exchangeLocalQueue) put(messages [][]byte) (count int, err error) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.writerClosed {
		return 0, net.ErrClosed
	}
	if self.readerClosed {
		// the peer is gone, as a write to a reset socket reports
		return 0, syscall.EPIPE
	}
	for _, message := range messages {
		queued := len(self.messages) - self.head
		if self.maxMessageCount <= queued {
			break
		}
		if 0 < queued && self.maxByteCount < self.byteCount+ByteCount(len(message)) {
			break
		}
		if self.head != 0 && len(self.messages) == cap(self.messages) {
			// reuse the consumed prefix before growing
			n := copy(self.messages, self.messages[self.head:])
			clear(self.messages[n:])
			self.messages = self.messages[:n]
			self.head = 0
		}
		self.messages = append(self.messages, message)
		self.byteCount += ByteCount(len(message))
		count += 1
	}
	return count, nil
}

// Removes the oldest message; with none, ok is false, and err is io.EOF once
// the writer has closed.
func (self *exchangeLocalQueue) take() (message []byte, ok bool, err error) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.readerClosed {
		return nil, false, net.ErrClosed
	}
	if self.head == len(self.messages) {
		if self.writerClosed {
			return nil, false, io.EOF
		}
		return nil, false, nil
	}
	message = self.messages[self.head]
	self.messages[self.head] = nil
	self.head += 1
	self.byteCount -= ByteCount(len(message))
	if self.head == len(self.messages) {
		self.head = 0
		if self.retainedCount < cap(self.messages) {
			self.messages = nil
		} else {
			self.messages = self.messages[:0]
		}
	}
	return message, true, nil
}

// The writing end closed; what is queued stays for the reader.
func (self *exchangeLocalQueue) closeWriter() {
	self.mutex.Lock()
	self.writerClosed = true
	self.mutex.Unlock()
	exchangeLocalWake(self.readable)
	exchangeLocalWake(self.writable)
}

// The reading end closed; every undelivered message returns to the pool.
func (self *exchangeLocalQueue) closeReader() {
	var undelivered [][]byte
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.readerClosed {
			return
		}
		self.readerClosed = true
		undelivered = self.messages[self.head:]
		self.messages = nil
		self.head = 0
		self.byteCount = 0
	}()
	for _, message := range undelivered {
		connect.MessagePoolReturn(message)
	}
	exchangeLocalWake(self.readable)
	exchangeLocalWake(self.writable)
}

// One end of an in-process exchange connection: a net.Conn, so that the
// exchange owns, deadlines and closes it as a socket, without a byte stream
// (ExchangeBuffer moves whole messages through it).
type exchangeLocalConn struct {
	in  *exchangeLocalQueue
	out *exchangeLocalQueue

	// exchangeLocalClock nanoseconds, exchangeLocalNoDeadline for none
	readDeadline  atomic.Int64
	writeDeadline atomic.Int64

	// owned by the end's one reader and one writer
	readTimer  exchangeLocalTimer
	writeTimer exchangeLocalTimer
}

// The deadline timer of one blocking direction. The exchange moves a deadline
// forward before every read and write, so a timer armed for an earlier one is
// left running: when it fires it costs one look at the queue, and the wait
// arms it again for the deadline of that moment. A stream of messages touches
// the runtime's timers about once per timeout, not once per message.
type exchangeLocalTimer struct {
	timer *time.Timer
	// whether a timer is running, and the exchangeLocalClock nanoseconds it
	// fires at
	armed      bool
	armedNanos int64
}

// Deadlines are nanoseconds since this instant on the monotonic clock, as the
// net package keeps its own, so a wall clock step neither fires nor postpones
// them.
var exchangeLocalClockStart = time.Now()

const exchangeLocalNoDeadline = math.MinInt64

func exchangeLocalClockNanos() int64 {
	return int64(time.Since(exchangeLocalClockStart))
}

// The two ends of one connection.
func newExchangeLocalConnPair(settings *ExchangeSettings) (*exchangeLocalConn, *exchangeLocalConn) {
	newQueue := func() *exchangeLocalQueue {
		return newExchangeLocalQueue(
			settings.ExchangeWriteBatchCount,
			settings.ExchangeWriteBatchByteCount,
			settings.ExchangeLocalRetainedQueueCount,
		)
	}
	forward := newQueue()
	backward := newQueue()
	newEnd := func(in *exchangeLocalQueue, out *exchangeLocalQueue) *exchangeLocalConn {
		end := &exchangeLocalConn{in: in, out: out}
		end.readDeadline.Store(exchangeLocalNoDeadline)
		end.writeDeadline.Store(exchangeLocalNoDeadline)
		return end
	}
	return newEnd(backward, forward), newEnd(forward, backward)
}

func exchangeLocalDeadlineNanos(deadline time.Time) int64 {
	if deadline.IsZero() {
		return exchangeLocalNoDeadline
	}
	return max(exchangeLocalNoDeadline+1, int64(deadline.Sub(exchangeLocalClockStart)))
}

// Blocks until wake is signalled or a deadline timer fires; false only when
// the deadline had passed at entry. The caller re-checks its queue and waits
// again, which resolves a moved deadline or a timer fired for an earlier one.
func exchangeLocalWait(wake chan struct{}, deadline *atomic.Int64, state *exchangeLocalTimer) bool {
	deadlineNanos := deadline.Load()
	if deadlineNanos == exchangeLocalNoDeadline {
		<-wake
		return true
	}
	timeout := time.Duration(deadlineNanos - exchangeLocalClockNanos())
	if timeout <= 0 {
		return false
	}
	if !state.armed || deadlineNanos < state.armedNanos {
		if state.timer == nil {
			state.timer = time.NewTimer(timeout)
		} else {
			state.timer.Reset(timeout)
		}
		state.armed, state.armedNanos = true, deadlineNanos
	}
	select {
	case <-wake:
	case <-state.timer.C:
		// the next wait re-arms it
		state.armed = false
	}
	return true
}

// The next message; the caller owns it.
func (self *exchangeLocalConn) readMessage() ([]byte, error) {
	for {
		message, ok, err := self.in.take()
		if err != nil {
			return nil, err
		}
		if ok {
			exchangeLocalWake(self.in.writable)
			return message, nil
		}
		if !exchangeLocalWait(self.in.readable, &self.readDeadline, &self.readTimer) {
			return nil, os.ErrDeadlineExceeded
		}
	}
}

// Queues the messages in order and reports how many the connection took.
// Those belong to the reader; the caller keeps the rest.
func (self *exchangeLocalConn) writeMessages(messages [][]byte) (int, error) {
	written := 0
	for written < len(messages) {
		count, err := self.out.put(messages[written:])
		if err != nil {
			return written, err
		}
		if 0 < count {
			written += count
			exchangeLocalWake(self.out.readable)
			continue
		}
		if !exchangeLocalWait(self.out.writable, &self.writeDeadline, &self.writeTimer) {
			return written, os.ErrDeadlineExceeded
		}
	}
	return written, nil
}

func (self *exchangeLocalConn) Read(p []byte) (int, error) {
	return 0, errExchangeLocalStream
}

func (self *exchangeLocalConn) Write(p []byte) (int, error) {
	return 0, errExchangeLocalStream
}

// An orderly close (see the package comment).
func (self *exchangeLocalConn) Close() error {
	self.out.closeWriter()
	self.in.closeReader()
	return nil
}

func (self *exchangeLocalConn) LocalAddr() net.Addr  { return exchangeLocalAddr{} }
func (self *exchangeLocalConn) RemoteAddr() net.Addr { return exchangeLocalAddr{} }

func (self *exchangeLocalConn) SetDeadline(deadline time.Time) error {
	self.SetReadDeadline(deadline)
	self.SetWriteDeadline(deadline)
	return nil
}

// A blocked operation observes a changed deadline: the wake makes it read the
// deadline again.
func (self *exchangeLocalConn) SetReadDeadline(deadline time.Time) error {
	self.readDeadline.Store(exchangeLocalDeadlineNanos(deadline))
	exchangeLocalWake(self.in.readable)
	return nil
}

func (self *exchangeLocalConn) SetWriteDeadline(deadline time.Time) error {
	self.writeDeadline.Store(exchangeLocalDeadlineNanos(deadline))
	exchangeLocalWake(self.out.writable)
	return nil
}
