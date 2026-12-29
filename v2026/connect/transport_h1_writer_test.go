// A client's connection that stands still: the h1 writer takes nothing more
// for it until the client's socket has room, so the messages wait ahead of the
// socket, and neither the client's connection nor the one between its edge and
// its resident ends as long as the client reads on in time.
package connect

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A client's h1 connection whose socket has room for a number of messages.
// Without room a write blocks until its deadline, as on a real socket.
type countedRoomConn struct {
	stateLock     sync.Mutex
	room          int
	changed       chan struct{}
	writeDeadline time.Time
	// the index of each message the client received, in order
	indexes []int
}

func newCountedRoomConn(room int) *countedRoomConn {
	return &countedRoomConn{room: room, changed: make(chan struct{})}
}

func (self *countedRoomConn) setRoom(room int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.room = room
	close(self.changed)
	self.changed = make(chan struct{})
}

func (self *countedRoomConn) received() []int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]int{}, self.indexes...)
}

func (self *countedRoomConn) Wait(ctx context.Context, maxWait time.Duration) bool {
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	for {
		self.stateLock.Lock()
		room, changed := self.room, self.changed
		self.stateLock.Unlock()
		if ctx.Err() != nil {
			return false
		}
		if 0 < room {
			return true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		}
	}
}

func (self *countedRoomConn) WriteMessage(messageType int, message []byte) error {
	for {
		self.stateLock.Lock()
		if 0 < self.room {
			if 0 < len(message) {
				self.room -= 1
				self.indexes = append(self.indexes, localTransportTestMessageIndex(message))
			}
			self.stateLock.Unlock()
			return nil
		}
		changed, writeDeadline := self.changed, self.writeDeadline
		self.stateLock.Unlock()
		select {
		case <-changed:
		case <-time.After(time.Until(writeDeadline)):
			return os.ErrDeadlineExceeded
		}
	}
}

func (self *countedRoomConn) SetWriteDeadline(deadline time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.writeDeadline = deadline
	return nil
}

func (self *countedRoomConn) Close() error                        { return nil }
func (self *countedRoomConn) ReadMessage() (int, []byte, error)   { return 0, nil, io.EOF }
func (self *countedRoomConn) NextReader() (int, io.Reader, error) { return 0, nil, io.EOF }
func (self *countedRoomConn) SetReadLimit(int64)                  {}
func (self *countedRoomConn) SetReadDeadline(time.Time) error     { return nil }
func (self *countedRoomConn) UnderlyingConn() net.Conn            { return nil }

// One client connection from its resident to the client's socket: the
// resident's route, the exchange connection or the link in process, the edge's
// queue and the writer.
type clientWriterFixture struct {
	settings  *ExchangeSettings
	resident  *Resident
	transport *ResidentTransport
	conn      *countedRoomConn
	// how often the edge connected to the resident over the exchange
	dials atomic.Int64

	// ends the connection, as a typed close does
	endConnection context.CancelFunc
	// asks for the client limit close
	kick  func(cause string)
	kicks chan string

	// closed once the writer has returned
	ended      chan struct{}
	writeError error
}

func newClientWriterFixture(t *testing.T, local bool, room int) *clientWriterFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := clientConnectionQueueTestSettings()
	exchange, resident, header := newClientConnectionQueueFixture(t, ctx, cancel, settings)
	// nominations end at admission, before any model work
	exchange.residentWorkersClosed = true
	f := &clientWriterFixture{
		settings: settings,
		resident: resident,
		conn:     newCountedRoomConn(room),
		kicks:    make(chan string, 1),
		ended:    make(chan struct{}),
	}
	if !local {
		exchange.localTransport = nil
	}
	var sockets sync.WaitGroup
	settings.DialContext = func(ctx context.Context, _ string, _ string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f.dials.Add(1)
		edge, accepted := net.Pipe()
		sockets.Add(1)
		go func() {
			defer sockets.Done()
			exchange.handleExchangeConnection(accepted)
		}()
		return edge, nil
	}
	f.transport = newResidentTransport(ctx, exchange, header, resident.clientId, resident.instanceId)
	transportDone := make(chan struct{})
	go func() {
		defer close(transportDone)
		f.transport.runWithResidentLookup(func(context.Context, server.Id, server.Id, time.Duration) *model.NetworkClientResident {
			return &model.NetworkClientResident{
				ClientId:              resident.clientId,
				InstanceId:            resident.instanceId,
				ResidentId:            resident.residentId,
				ResidentHost:          "client-writer-fixture.invalid",
				ResidentInternalPorts: []int{1},
			}
		})
	}()

	writerCtx, endConnection := context.WithCancel(ctx)
	roomCtx, endRoomWait := context.WithCancel(writerCtx)
	kickRequest := make(chan string, 1)
	f.endConnection = endConnection
	f.kick = func(cause string) {
		kickRequest <- cause
		endRoomWait()
	}
	writer := &connectH1Writer{
		settings:         &settings.ConnectHandlerSettings,
		ws:               f.conn,
		clientId:         resident.clientId,
		room:             f.conn,
		roomCtx:          roomCtx,
		source:           f.transport.receive,
		sourceDone:       f.transport.Done(),
		announce:         &ConnectionAnnounce{unsampledSpeedProven: true},
		pingTracker:      NewPingTracker(settings.PingTrackerCount),
		kickRequest:      kickRequest,
		writeKick:        func(cause string) { f.kicks <- cause },
		recordWriteError: func(err error) { f.writeError = err },
	}
	go func() {
		defer close(f.ended)
		writer.run(writerCtx)
	}()
	t.Cleanup(func() {
		endRoomWait()
		endConnection()
		<-f.ended
		f.transport.Close()
		cancel()
		<-transportDone
		sockets.Wait()
		if err := resident.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	synctest.Wait()
	return f
}

func (self *clientWriterFixture) hasEnded() bool {
	synctest.Wait()
	select {
	case <-self.ended:
		return true
	default:
		return false
	}
}

// Runs test with the resident in the edge's process and behind a socket.
func testClientWriter(t *testing.T, room int, test func(t *testing.T, f *clientWriterFixture)) {
	warmLocalTransportPool()
	for _, c := range []struct {
		name  string
		local bool
	}{{"in process", true}, {"over the exchange", false}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				test(t, newClientWriterFixture(t, c.local, room))
			})
		})
	}
}

// Everything between the resident and the client outlasts a standstill that is
// longer than a write may take: afterward the client has every message once
// and in order, over the connections it had before.
func TestClientConnectionOutlastsAStandstill(t *testing.T) {
	testClientWriter(t, 10, func(t *testing.T, f *clientWriterFixture) {
		dropsBefore, _ := snapshotLocalTransportDrops(receiveQueueBoundaryLocalTransportReceive)
		const messageCount = 100
		written := make(chan int, messageCount)
		writer := startClientConnectionQueueWriter(t, context.Background(), f.resident, messageCount, written)
		synctest.Wait()
		if got := len(f.conn.received()); got != 10 {
			t.Fatalf("the client received %d messages before it stood still, want 10", got)
		}
		// the writer holds nothing: its queue is full and the rest is behind it
		if got := f.transport.receive.len(); got != f.settings.ToClientBufferSize {
			t.Errorf("%d messages wait in the edge's queue, want %d", got, f.settings.ToClientBufferSize)
		}
		if len(written) == messageCount {
			t.Fatal("no message waits at the resident, so the test shows nothing")
		}

		dialsBefore := f.dials.Load()
		time.Sleep(20 * time.Second)
		if f.hasEnded() {
			t.Fatalf("the client's connection ended: %v", f.writeError)
		}
		f.conn.setRoom(messageCount)
		<-writer
		time.Sleep(time.Second)
		synctest.Wait()

		indexes := f.conn.received()
		seen := map[int]int{}
		for _, index := range indexes {
			seen[index] += 1
		}
		requireClientConnectionMessages(t, seen, messageCount, indexes)
		if drops, _ := snapshotLocalTransportDrops(receiveQueueBoundaryLocalTransportReceive); drops != dropsBefore {
			t.Errorf("%v messages were dropped", drops-dropsBefore)
		}
		if got := f.dials.Load(); got != dialsBefore {
			t.Errorf("the edge connected to the resident %d more times", got-dialsBefore)
		}
		if f.hasEnded() {
			t.Errorf("the client's connection ended: %v", f.writeError)
		}
	})
}

// A client that takes nothing more loses its connection once it stood still
// for as long as it may stay silent, not before.
func TestClientConnectionThatStaysStillEnds(t *testing.T) {
	testClientWriter(t, 1, func(t *testing.T, f *clientWriterFixture) {
		written := make(chan int, 2)
		<-startClientConnectionQueueWriter(t, context.Background(), f.resident, 2, written)
		synctest.Wait()
		time.Sleep(f.settings.clientStallTimeout() - time.Nanosecond)
		if f.hasEnded() {
			t.Fatalf("the client's connection ended early: %v", f.writeError)
		}
		time.Sleep(time.Nanosecond)
		if !f.hasEnded() {
			t.Fatal("the client's connection stayed although it took nothing more")
		}
		if f.writeError != errConnectH1StoodStill {
			t.Errorf("the connection ended with %v, want %v", f.writeError, errConnectH1StoodStill)
		}
		if got := f.conn.received(); len(got) != 1 {
			t.Errorf("the client received messages %v, want only the first", got)
		}
	})
}

// A connection that is to close doesn't wait for room, so its close goes out
// at once, and no message is taken for it any more.
func TestClientConnectionClosesDuringAStandstill(t *testing.T) {
	for _, c := range []struct {
		name  string
		end   func(f *clientWriterFixture)
		kicks int
	}{
		{name: "typed close", end: func(f *clientWriterFixture) { f.endConnection() }},
		{name: "client limit", end: func(f *clientWriterFixture) { f.kick("test") }, kicks: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			testClientWriter(t, 1, func(t *testing.T, f *clientWriterFixture) {
				written := make(chan int, 2)
				<-startClientConnectionQueueWriter(t, context.Background(), f.resident, 2, written)
				synctest.Wait()
				if got := f.transport.receive.len(); got != 1 {
					t.Fatalf("%d messages wait in the edge's queue, want 1", got)
				}
				time.Sleep(5 * time.Second)
				if f.hasEnded() {
					t.Fatalf("the client's connection ended by itself: %v", f.writeError)
				}
				c.end(f)
				if !f.hasEnded() {
					t.Fatal("the writer still waits for room")
				}
				if got := len(f.kicks); got != c.kicks {
					t.Errorf("the client limit close was written %d times, want %d", got, c.kicks)
				}
				if f.writeError != nil {
					t.Errorf("the close counted as the error %v", f.writeError)
				}
				if got := f.conn.received(); len(got) != 1 {
					t.Errorf("the client received messages %v, want only the first", got)
				}
			})
		})
	}
}
