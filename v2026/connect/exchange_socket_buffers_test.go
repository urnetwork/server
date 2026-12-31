//go:build unix && !openbsd

// The internal exchange connections have socket buffers of their own toward the
// client's end, so that a client's connection that stands still doesn't collect
// what another one of the client could carry. The tests use the sockets of a
// whole exchange connection over loopback.
package connect

import (
	"context"
	"net"
	"syscall"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// What a socket holds for each direction, as the system reports it.
type exchangeSocketBufferSizes struct {
	send    int
	receive int
}

func readExchangeSocketBufferSizes(t testing.TB, conn net.Conn) exchangeSocketBufferSizes {
	t.Helper()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var sizes exchangeSocketBufferSizes
	var sendErr, receiveErr error
	if err := raw.Control(func(fd uintptr) {
		sizes.send, sendErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
		sizes.receive, receiveErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	}); err != nil {
		t.Fatal(err)
	}
	if sendErr != nil || receiveErr != nil {
		t.Fatal(sendErr, receiveErr)
	}
	return sizes
}

// Linux reports twice the size it was asked for.
func requireExchangeSocketBuffer(t testing.TB, name string, got int, want ByteCount) {
	t.Helper()
	if got != int(want) && got != 2*int(want) {
		t.Errorf("%s holds %d bytes, want %d", name, got, want)
	}
}

// Opens an exchange connection the way an edge does, to the resident of the
// exchange, and shows both sockets once both ends have finished the handshake.
func withExchangeSocketPair(t *testing.T, op ExchangeOp, configure func(*ExchangeSettings), inspect func(resident *Resident, edgeConn, residentConn net.Conn)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := clientConnectionQueueTestSettings()
	configure(settings)
	exchange, fixtureResident, header := newClientConnectionQueueFixture(t, ctx, cancel, settings)
	header.Version = 1
	header.Op = op

	listenConfig := exchangeListenConfig(exchangeKeepAliveConfig(settings))
	listener, err := listenConfig.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		defer close(accepted)
		if conn, err := listener.Accept(); err == nil {
			accepted <- conn
			exchange.handleExchangeConnection(conn)
		}
	}()

	port := listener.Addr().(*net.TCPAddr).Port
	connection, err := newExchangeConnectionFrom(ctx, "edge-host", header, "127.0.0.1", port, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	residentConn, ok := <-accepted
	if !ok {
		t.Fatal("accept failed")
	}
	inspect(fixtureResident, connection.conn, residentConn)

	connection.Close()
	cancel()
	<-handled
	if err := fixtureResident.CloseAndWait(context.Background()); err != nil {
		t.Error(err)
	}
}

func openExchangeSocketBufferPair(t *testing.T, op ExchangeOp, configure func(*ExchangeSettings)) (edge, resident exchangeSocketBufferSizes) {
	t.Helper()
	withExchangeSocketPair(t, op, configure, func(_ *Resident, edgeConn, residentConn net.Conn) {
		edge = readExchangeSocketBufferSizes(t, edgeConn)
		resident = readExchangeSocketBufferSizes(t, residentConn)
	})
	return edge, resident
}

// Each setting reaches its end, and leaves the other sizes to the system, among
// them every size of the other direction.
func TestExchangeSocketBuffersFollowTheDirection(t *testing.T) {
	names := [4]string{"the accepting end's send size", "the dialing end's receive size", "the dialing end's send size", "the accepting end's receive size"}
	sizesWith := func(op ExchangeOp, want [4]ByteCount) [4]int {
		dialing, accepting := openExchangeSocketBufferPair(t, op, func(settings *ExchangeSettings) {
			settings.AcceptSendSocketByteCount = want[0]
			settings.DialReceiveSocketByteCount = want[1]
		})
		return [4]int{accepting.send, dialing.receive, dialing.send, accepting.receive}
	}
	for _, op := range []ExchangeOp{ExchangeOpTransport, ExchangeOpForward} {
		system := sizesWith(op, [4]ByteCount{})
		for _, want := range [][4]ByteCount{
			{40 * 1024, 48 * 1024},
			{40 * 1024, 0},
			{0, 48 * 1024},
		} {
			for index, got := range sizesWith(op, want) {
				if 0 < want[index] {
					requireExchangeSocketBuffer(t, names[index], got, want[index])
				} else if got != system[index] {
					t.Errorf("sizes %v: %s is %d, want the system's %d", want, names[index], got, system[index])
				}
			}
		}
	}
}

// The edge no longer reads, because its client's connection stands still. The
// resident gets rid of little more than the sockets' sizes there, and the
// messages after that wait where another connection can take them.
func TestExchangeConnectionToAStandingEdgeHoldsLittle(t *testing.T) {
	testExchangeConnectionToAStandingEdgeHoldsLittle(t, func(settings *ExchangeSettings) {
		settings.AcceptSendSocketByteCount = 32 * 1024
		settings.DialReceiveSocketByteCount = 32 * 1024
	})
}

func testExchangeConnectionToAStandingEdgeHoldsLittle(t *testing.T, configure func(settings *ExchangeSettings)) {
	const messageByteCount = 1400
	withExchangeSocketPair(t, ExchangeOpTransport, configure, func(resident *Resident, _, _ net.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		routeManager := resident.client.RouteManager()
		writer := routeManager.OpenMultiRouteWriter(clientconnect.DestinationId(clientconnect.Id(resident.clientId)))
		defer routeManager.CloseMultiRouteWriter(writer)
		heldByteCount := 0
		for {
			message := newLocalTransportTestMessage(heldByteCount/messageByteCount, messageByteCount)
			delivered, err := writer.WriteDetailed(ctx, message, time.Second)
			if err != nil {
				clientconnect.MessagePoolReturn(message)
				t.Fatal(err)
			}
			if !delivered {
				clientconnect.MessagePoolReturn(message)
				break
			}
			if heldByteCount += messageByteCount; 512*1024 < heldByteCount {
				t.Fatalf("a connection whose edge doesn't read took %d bytes, and still takes more", heldByteCount)
			}
		}
		if heldByteCount == 0 {
			t.Error("the connection took no message")
		}
		t.Logf("the connection took %d bytes", heldByteCount)
	})
}

// By default little waits unsent in a socket on the way to a client, neither
// the resident's toward the edge nor the edge's toward the client, and little in
// each queue ahead of them, whatever the size of the messages: another
// connection of the client could carry it.
func TestDefaultExchangeSettingsBoundWhatWaitsForAClient(t *testing.T) {
	settings := DefaultExchangeSettings()
	for name, byteCount := range map[string]ByteCount{
		"the resident's socket toward the edge": settings.AcceptUnsentSocketByteCount,
		"the edge's socket toward the client":   settings.H1UnsentByteCount,
		"a queue toward the client":             settings.ToClientBufferByteCount,
	} {
		if byteCount <= 0 || 32*1024 < byteCount {
			t.Errorf("%s holds up to %d bytes, want a limit of at most 32 KiB", name, byteCount)
		}
	}
}

// A size of its own at either end bounds a client's connection to one buffer a
// round trip. By default none does so below what a fast client needs between two
// hosts whose round trip is 1 ms, as on a busy network.
func TestDefaultExchangeSocketsLeaveAFastClientItsSpeed(t *testing.T) {
	const roundTrip = time.Millisecond
	const bitsPerSecond = 1000 * 1000 * 1000
	settings := DefaultExchangeSettings()
	for name, byteCount := range map[string]ByteCount{
		"the accepting end's send size":  settings.AcceptSendSocketByteCount,
		"the dialing end's receive size": settings.DialReceiveSocketByteCount,
	} {
		// without a size of its own the system widens it as far as needed
		if got := float64(8*byteCount) / roundTrip.Seconds(); 0 < byteCount && got < bitsPerSecond {
			t.Errorf("%s of %d bytes leaves %.0f bit/s at %s, want %d", name, byteCount, got, roundTrip, bitsPerSecond)
		}
	}
}
