// The h1 writer's wait for room on a real socket.
package connect

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026/nginx"
)

// Both ends of one connection over the loopback, the accepted one first.
func newClientWriterSocketPair(t testing.TB) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { accepted.Close() })
	return accepted.(*net.TCPConn), client.(*net.TCPConn)
}

// Reports when the socket has no room, then waits for it as the writer asked.
type reportedRoom struct {
	connectH1Room
	full chan struct{}
}

func (self *reportedRoom) Wait(ctx context.Context, maxWait time.Duration) bool {
	if self.connectH1Room.Wait(ctx, time.Nanosecond) {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	select {
	case self.full <- struct{}{}:
	default:
	}
	return self.connectH1Room.Wait(ctx, maxWait)
}

// The h1 writer of a client connection over a real socket, fed with messages
// until ctx ends.
type clientWriterSocketFixture struct {
	client *connect.FramedMessageConn
	full   chan struct{}
	ended  chan error
}

func newClientWriterSocketFixture(t *testing.T, stallTimeout time.Duration, messageCount int) *clientWriterSocketFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultConnectHandlerSettings()
	settings.ReadTimeout = stallTimeout
	// a write that blocked would end differently, and much later
	settings.WriteTimeout = time.Hour
	accepted, client := newClientWriterSocketPair(t)
	framed := func(conn net.Conn) *connect.FramedMessageConn {
		framedConn, err := connect.NewFramedMessageConn(conn, connect.H1FramerProtocol, settings.FramerSettings.MaxMessageLen, settings.H1PlusStats)
		if err != nil {
			t.Fatal(err)
		}
		return framedConn
	}
	ws := framed(accepted)
	f := &clientWriterSocketFixture{client: framed(client), full: make(chan struct{}, 1), ended: make(chan error, 1)}
	source := newMessageQueue(8)
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		for index := range messageCount {
			message := newLocalTransportTestMessage(index, 4096)
			if source.sendWait(message, ctx.Done(), nil, nil) != messageQueueSent {
				connect.MessagePoolReturn(message)
				return
			}
		}
	}()
	var writeError error
	writer := &connectH1Writer{
		settings:         settings,
		ws:               ws,
		room:             &reportedRoom{connectH1Room: connect.TcpSocketBufferSettings{UnsentByteCount: 16 * 1024}.Room(ws.UnderlyingConn()), full: f.full},
		roomCtx:          ctx,
		source:           source,
		sourceDone:       ctx.Done(),
		announce:         &ConnectionAnnounce{unsampledSpeedProven: true},
		pingTracker:      NewPingTracker(settings.PingTrackerCount),
		recordWriteError: func(err error) { writeError = err },
	}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		writer.run(ctx)
		f.ended <- writeError
	}()
	t.Cleanup(func() {
		cancel()
		<-writerDone
		<-fed
		returnQueuedPooledMessages(source)
	})
	return f
}

// A client that stops reading fills the socket, and the writer waits there.
// Once the client reads on, every message arrives once and in order.
func TestClientWriterWaitsForRoomOnASocket(t *testing.T) {
	const messageCount = 4096
	f := newClientWriterSocketFixture(t, time.Hour, messageCount)
	select {
	case <-f.full:
	case err := <-f.ended:
		t.Fatalf("the writer ended with %v before the socket was full", err)
	}
	for want := 0; want < messageCount; {
		_, message, err := f.client.ReadPooledMessage()
		if err != nil {
			t.Fatal(err)
		}
		if len(message) == 0 {
			// a ping
			connect.MessagePoolReturn(message)
			continue
		}
		index := localTransportTestMessageIndex(message)
		connect.MessagePoolReturn(message)
		if index != want {
			t.Fatalf("message %d arrived in place of %d", index, want)
		}
		want += 1
	}
}

// A client that never reads on ends the writer from its wait, not from a write.
func TestClientWriterEndsOnASocketThatStaysFull(t *testing.T) {
	f := newClientWriterSocketFixture(t, 100*time.Millisecond, 1<<20)
	if err := <-f.ended; err != errConnectH1StoodStill {
		t.Errorf("the writer ended with %v, want %v", err, errConnectH1StoodStill)
	}
}

// Hands over one connection.
type oneConnListener struct {
	net.Listener
	conn net.Conn
}

func (self *oneConnListener) Accept() (net.Conn, error) { return self.conn, nil }

// The room of a client's connection is its own socket's, under everything the
// front and the handler put on top of it.
func TestClientWriterFindsTheSocketUnderTheFront(t *testing.T) {
	accepted, _ := newClientWriterSocketPair(t)
	tlsConn, err := nginx.NewTlsListener(
		&oneConnListener{conn: &frontTrackedConn{Conn: accepted}},
		&tls.Config{},
		0,
		nil,
	).Accept()
	if err != nil {
		t.Fatal(err)
	}
	const unsentByteCount = 24 * 1024
	connect.TcpSocketBufferSettings{UnsentByteCount: unsentByteCount}.Room(connect.NewWebSocketWriteBatchConn(tlsConn))
	rawConn, err := accepted.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	if controlErr := rawConn.Control(func(fd uintptr) {
		got, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
	}); controlErr != nil || err != nil {
		t.Fatal(controlErr, err)
	}
	if got != unsentByteCount {
		t.Errorf("the client's socket holds %d bytes unsent, want %d", got, unsentByteCount)
	}
}
