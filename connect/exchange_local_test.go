package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"google.golang.org/protobuf/proto"
)

func newLocalPair(t testing.TB, settings *ExchangeSettings) (*exchangeLocalConn, *exchangeLocalConn) {
	conn, accepted := newExchangeLocalConnPair(settings)
	t.Cleanup(func() { conn.Close(); accepted.Close() })
	return conn, accepted
}

// Queues of batchCount messages; no test reaches the default timeouts.
func localSettings(batchCount int) *ExchangeSettings {
	settings := DefaultExchangeSettings()
	settings.ExchangeWriteBatchCount = batchCount
	return settings
}

func localMsg(byteCount int, fill byte) []byte {
	message := connect.MessagePoolGet(byteCount)
	for i := range message {
		message[i] = fill
	}
	return message
}

func localGo(f func() error) chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

// Fails unless err matches want (nil: none).
func requireErr(t testing.TB, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s = %v, want %v", what, err, want)
	}
}

// Fails unless done delivers an error matching want in time.
func requireDone(t testing.TB, done chan error, want error, what string) {
	t.Helper()
	select {
	case err := <-done:
		requireErr(t, err, want, what)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

// Checks the pool messages outstanding since the call.
func localPool(t testing.TB) func(want uint64, what string) {
	before := connect.MessagePoolOutstandingCount()
	return func(want uint64, what string) {
		t.Helper()
		if got := connect.MessagePoolOutstandingCount() - before; got != want {
			t.Fatalf("%d messages outstanding %s, want %d", got, what, want)
		}
	}
}

// Reads one message of size bytes of fill and returns it to the pool.
func requireRead(t testing.TB, buffer *ExchangeBuffer, conn *exchangeLocalConn, size int, fill byte) {
	t.Helper()
	message, err := buffer.ReadMessage(conn)
	if err != nil || len(message) != size || message[0] != fill || message[size-1] != fill {
		t.Fatalf("read %d bytes, %v; want %d of %d", len(message), err, size, fill)
	}
	connect.MessagePoolReturn(message)
}

// The protocol crosses unchanged: the handshake both ways, then frames in
// order, each the very message queued, counted as on a socket.
func TestExchangeLocalConnCarriesTheHandshakeAndWholeMessagesInOrder(t *testing.T) {
	settings := DefaultExchangeSettings()
	conn, accepted := newLocalPair(t, settings)
	buffer := NewDefaultExchangeBuffer(settings)
	kinds := [][2]string{{"sent", "handshake"}, {"received", "handshake"}, {"sent", "data"}, {"received", "data"}, {"sent", "ping"}, {"received", "ping"}}
	before := make([]exchangeIOMetricSnapshot, len(kinds))
	for i, kind := range kinds {
		before[i] = snapshotExchangeIO(kind[0], kind[1])
	}

	header := &ExchangeHeader{Version: 1, ClientId: server.NewId(), ResidentId: server.NewId(), Op: ExchangeOpTransport}
	for _, ends := range [][2]*exchangeLocalConn{{conn, accepted}, {accepted, conn}} {
		requireErr(t, buffer.WriteHeader(t.Context(), ends[0], header), nil, "header write")
		if got, err := buffer.ReadHeader(t.Context(), ends[1]); err != nil || *got != *header {
			t.Fatalf("header %+v, %v", got, err)
		}
	}
	// a batch of five, a ping and a single frame
	sizes := []int{17, 1100, 6896, 3, 4096, 0, 200}
	sent := make([][]byte, len(sizes))
	for i, size := range sizes {
		sent[i] = localMsg(size, byte(i+1))
	}
	requireErr(t, buffer.WriteMessages(conn, sent[:5]), nil, "batch write")
	for _, message := range sent[5:] {
		requireErr(t, buffer.WriteMessage(conn, message), nil, "write")
	}
	// each frame with its frame header
	dataBytes := 6 * exchangeIOFrameHeaderByteCount
	for i, size := range sizes {
		message, err := buffer.ReadMessage(accepted)
		if err != nil || len(message) != size || 0 < size && (&message[0] != &sent[i][0] || message[size-1] != byte(i+1)) {
			t.Fatal(i, len(message), err)
		}
		dataBytes += size
		connect.MessagePoolReturn(message)
	}
	wants := [][2]float64{{2, snapshotExchangeIO("sent", "handshake").bytes - before[0].bytes}, {6, float64(dataBytes)}, {1, exchangeIOFrameHeaderByteCount}}
	for i, kind := range kinds {
		requireExchangeIODelta(t, kind[0], kind[1], before[i], wants[i/2][0], wants[i/2][1])
	}
}

// Writes are bounded and owned as on a socket (the message limit, the byte
// bound past an empty queue, a full queue until the write timeout or a read;
// what is not handed over returns uncounted); a closing reader returns what it
// never read and releases the peer's blocked calls. No byte stream.
func TestExchangeLocalConnBoundsWritesAndReturnsWhatItDoesNotDeliver(t *testing.T) {
	settings := localSettings(2)
	settings.ExchangeWriteBatchByteCount = 1024
	settings.WriteTimeout = 150 * time.Millisecond
	conn, accepted := newLocalPair(t, settings)
	sender := NewDefaultExchangeBuffer(settings)
	receiver := NewReceiveOnlyExchangeBuffer(settings)
	pool := localPool(t)
	write := func(fill byte) chan error {
		return localGo(func() error { return sender.WriteMessage(conn, localMsg(100, fill)) })
	}

	_, writeErr := conn.Write([]byte{1})
	_, readErr := accepted.Read(make([]byte, 1))
	if writeErr == nil || readErr == nil {
		t.Fatal("byte stream")
	}
	if sender.WriteMessages(conn, [][]byte{localMsg(100, 1), localMsg(settings.FramerSettings.MaxMessageLen+1, 2)}) == nil {
		t.Fatal("MaxMessageLen")
	}
	// a queued one would be outstanding
	pool(0, "refused")

	requireErr(t, sender.WriteMessage(conn, localMsg(4000, 1)), nil, "above the bound")
	requireDone(t, write(2), os.ErrDeadlineExceeded, "past it")
	requireRead(t, receiver, accepted, 4000, 1)

	sentBefore := snapshotExchangeIO("sent", "data")
	start := time.Now()
	requireDone(t, localGo(func() error {
		return sender.WriteMessages(conn, [][]byte{localMsg(100, 1), localMsg(100, 2), localMsg(100, 3)})
	}), os.ErrDeadlineExceeded, "three into a queue of two")
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatal(waited)
	}
	pool(2, "timed out")
	requireExchangeIODelta(t, "sent", "data", sentBefore, 2, float64(2*(100+exchangeIOFrameHeaderByteCount)))

	settings.WriteTimeout = 30 * time.Second
	held := write(4)
	time.Sleep(50 * time.Millisecond)
	requireRead(t, receiver, accepted, 100, 1)
	requireDone(t, held, nil, "held write")

	// 2 and 4 queued: the peer's writer and reader block until the close
	blockedWrite := write(5)
	blockedRead := localGo(func() error {
		_, err := receiver.ReadMessage(conn)
		return err
	})
	time.Sleep(50 * time.Millisecond)
	accepted.Close()
	requireDone(t, blockedWrite, syscall.EPIPE, "blocked write")
	requireDone(t, blockedRead, io.EOF, "blocked read")
	pool(0, "closed")

	handshakeBefore := snapshotExchangeIO("sent", "handshake")
	requireErr(t, sender.WriteHeader(t.Context(), conn, &ExchangeHeader{}), syscall.EPIPE, "header")
	pool(0, "header")
	requireExchangeIODelta(t, "sent", "handshake", handshakeBefore, 0, 0)
}

// A passing read deadline fails that read only; a blocked read follows a
// deadline moved earlier or later than its armed timer, which is armed again;
// deadlines are monotonic.
func TestExchangeLocalConnReadDeadlinesFailTheReadAndFollowTheirMoves(t *testing.T) {
	settings := DefaultExchangeSettings()
	settings.ExchangeReadTimeout = 100 * time.Millisecond
	conn, accepted := newLocalPair(t, settings)
	receiver := NewReceiveOnlyExchangeBuffer(settings)
	read := func() error {
		_, err := accepted.readMessage()
		return err
	}

	start := time.Now()
	requireDone(t, localGo(func() error {
		_, err := receiver.ReadMessage(accepted)
		return err
	}), os.ErrDeadlineExceeded, "an idle read")
	if waited := time.Since(start); waited < 80*time.Millisecond {
		t.Fatal(waited)
	}
	requireErr(t, NewDefaultExchangeBuffer(settings).WriteMessage(conn, localMsg(64, 7)), nil, "write")
	requireRead(t, receiver, accepted, 64, 7)

	accepted.SetReadDeadline(time.Time{})
	blocked := localGo(read)
	time.Sleep(50 * time.Millisecond)
	accepted.SetReadDeadline(time.Now().Add(-time.Second))
	requireDone(t, blocked, os.ErrDeadlineExceeded, "earlier")

	start = time.Now()
	accepted.SetReadDeadline(start.Add(60 * time.Millisecond))
	blocked = localGo(read)
	time.Sleep(20 * time.Millisecond)
	accepted.SetReadDeadline(start.Add(300 * time.Millisecond))
	requireDone(t, blocked, os.ErrDeadlineExceeded, "later")
	if waited := time.Since(start); waited < 280*time.Millisecond {
		t.Fatal(waited)
	}
	accepted.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
	requireDone(t, localGo(read), os.ErrDeadlineExceeded, "next read")

	// an instant without its monotonic reading gives the same deadline (as
	// time.Until); no deadline is none
	deadline := time.Now().Add(time.Hour)
	monotonic := exchangeLocalDeadlineNanos(deadline)
	remaining := time.Duration(monotonic - exchangeLocalClockNanos())
	difference := time.Duration(exchangeLocalDeadlineNanos(deadline.Round(0)) - monotonic)
	if remaining < 59*time.Minute || time.Hour < remaining || time.Second < difference.Abs() ||
		exchangeLocalDeadlineNanos(time.Time{}) != exchangeLocalNoDeadline ||
		exchangeLocalClockNanos() <= exchangeLocalDeadlineNanos(time.Now().Add(-time.Hour)) {
		t.Fatal(remaining, difference)
	}
}

// Closing either end is an orderly close: its held writer and later calls fail
// with net.ErrClosed; the peer reads what it had written, then io.EOF, and its
// writes fail with EPIPE; what it never read returns to the pool.
func TestExchangeLocalConnCloseIsAnOrderlyCloseToThePeer(t *testing.T) {
	for _, closer := range []string{"dialer", "accepted"} {
		settings := localSettings(2)
		closing, peer := newLocalPair(t, settings)
		if closer == "accepted" {
			closing, peer = peer, closing
		}
		buffer := NewDefaultExchangeBuffer(settings)
		pool := localPool(t)
		// two for the peer, a writer held behind them; one never read
		requireErr(t, buffer.WriteMessages(closing, [][]byte{localMsg(100, 1), localMsg(100, 2)}), nil, closer)
		held := localGo(func() error {
			return NewDefaultExchangeBuffer(settings).WriteMessage(closing, localMsg(100, 3))
		})
		requireErr(t, buffer.WriteMessage(peer, localMsg(100, 9)), nil, closer)
		time.Sleep(100 * time.Millisecond)

		closing.Close()

		requireDone(t, held, net.ErrClosed, closer+" held write")
		_, err := buffer.ReadMessage(closing)
		requireErr(t, err, net.ErrClosed, closer+" read")
		requireErr(t, buffer.WriteMessage(closing, localMsg(10, 4)), net.ErrClosed, closer+" write")
		requireRead(t, buffer, peer, 100, 1)
		requireRead(t, buffer, peer, 100, 2)
		_, err = buffer.ReadMessage(peer)
		requireErr(t, err, io.EOF, closer+" peer read")
		requireErr(t, buffer.WriteMessage(peer, localMsg(10, 5)), syscall.EPIPE, closer+" peer write")
		pool(0, closer+" closed")
		peer.Close()
		closing.Close()
		pool(0, closer+" both")
	}
}

// A drained direction keeps at most ExchangeLocalRetainedQueueCount slots: a
// burst's larger array is released; a non-positive count keeps none.
func TestExchangeLocalQueueKeepsOnlyTheRetainedSlotsWhenDrained(t *testing.T) {
	for _, c := range []struct {
		retained, burst int
		kept            bool
	}{{8, 3, true}, {8, 20, false}, {0, 1, false}, {-1, 1, false}} {
		queue := newExchangeLocalQueue(256, 256*1024, c.retained)
		messages := make([][]byte, c.burst)
		for i := range messages {
			messages[i] = localMsg(10, byte(i))
		}
		if count, err := queue.put(messages); err != nil || count != c.burst {
			t.Fatalf("%v: put %d, %v", c, count, err)
		}
		for range c.burst {
			message, ok, err := queue.take()
			if err != nil || !ok {
				t.Fatalf("%v: take %t, %v", c, ok, err)
			}
			connect.MessagePoolReturn(message)
		}
		if kept := queue.messages != nil; kept != c.kept || max(0, c.retained) < cap(queue.messages) {
			t.Errorf("%v: kept %d slots", c, cap(queue.messages))
		}
	}
}

// Only a resident generation this exchange hosts is dialed in process; on a
// closing exchange (its listener would refuse a socket too) that dial and the
// outbound handshake fail with errExchangeClosed, taking nothing from the pool.
func TestExchangeDialsInProcessOnlyAHostedResidentOfAnOpenExchange(t *testing.T) {
	settings := DefaultExchangeSettings()
	clientId, residentId := server.NewId(), server.NewId()
	exchange := &Exchange{settings: settings, residents: map[server.Id]*Resident{clientId: {clientId: clientId, residentId: residentId}}}
	dial := func() (net.Conn, error) {
		return exchange.dialLocalResident(clientId, residentId)
	}
	requireSocket := func(clientId, residentId server.Id, what string) {
		t.Helper()
		if conn, err := exchange.dialLocalResident(clientId, residentId); conn != nil || err != nil {
			t.Fatal(what, conn, err)
		}
	}
	requireSocket(server.NewId(), residentId, "a client with no resident here")
	requireSocket(clientId, server.NewId(), "another generation of the resident")
	// injected dialers or listeners keep every hop on their network
	withDialer := *settings
	withDialer.DialContext = (&net.Dialer{}).DialContext
	exchange.settings = &withDialer
	requireSocket(clientId, residentId, "an injected dialer")
	exchange.settings = settings
	exchange.servicePortListeners = map[int]net.Listener{}
	requireSocket(clientId, residentId, "injected listeners")
	exchange.servicePortListeners = nil

	exchange.handleExchangeConnectionForTest = func(net.Conn) {
		t.Error("accept worker")
	}
	exchange.connectionWorkerLock.Lock()
	exchange.connectionWorkersClosed = true
	exchange.connectionWorkerLock.Unlock()
	pool := localPool(t)
	if conn, err := dial(); conn != nil || !errors.Is(err, errExchangeClosed) {
		t.Fatal(conn, err)
	}
	// a socket dial would fail otherwise, at a closed port
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	connection, err := newExchangeConnection(t.Context(), ExchangeHeader{}, "127.0.0.1", listener.Addr().(*net.TCPAddr).Port, nil, settings, dial)
	if connection != nil || !errors.Is(err, errExchangeClosed) {
		t.Fatal(connection, err)
	}
	pool(0, "refused")
	requireSocket(server.NewId(), residentId, "a resident the closing exchange does not host")
}

// The production pumps end to end, only Redis discovery injected: a forward
// dials its exchange's resident in process (no socket could serve), the accept
// side is an admitted worker, and frames cross in order as the very pooled
// messages sent, also after an idle period bridged by pings alone.
func TestExchangeLocalConnCarriesAResidentForwardEndToEnd(t *testing.T) {
	settings := DefaultExchangeSettingsWithBufferSize(4)
	settings.ForwardBufferSize = 4
	settings.ExchangePingTimeout = 40 * time.Millisecond
	settings.ExchangeReadTimeout = 400 * time.Millisecond
	settings.ForwardIdleTimeout = 15 * time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	poolBefore := connect.MessagePoolOutstandingCount()
	destination := newResidentCallbackLifecycleFixture(t, ctx, settings)
	destination.residentId = server.NewId()
	destination.lastActivityNanos.Store(time.Now().UnixNano())
	exchange := destination.exchange
	exchange.ctx, exchange.cancel = ctx, cancel
	exchange.residents = map[server.Id]*Resident{destination.clientId: destination}
	exchange.connections = map[server.Id]map[server.Id]context.CancelFunc{}
	var acceptedCount atomic.Int32
	exchange.handleExchangeConnectionForTest = func(conn net.Conn) {
		if _, ok := conn.(*exchangeLocalConn); ok {
			acceptedCount.Add(1)
		}
		exchange.handleExchangeConnection(conn)
	}
	send, _, remove, err := destination.AddTransport()
	if err != nil {
		t.Fatal(err)
	}

	forward := NewResidentForward(ctx, exchange, destination.clientId)
	runDone := localGo(func() error {
		forward.runWithResidentLookup(func(context.Context, server.Id, time.Duration) *model.NetworkClientResident {
			return &model.NetworkClientResident{ResidentId: destination.residentId, ResidentHost: "x.invalid", ResidentInternalPorts: []int{1}}
		})
		return nil
	})

	for index := range 320 {
		if index == 300 {
			// three read timeouts idle: pings alone keep the connection
			time.Sleep(3 * settings.ExchangeReadTimeout)
		}
		body, _ := proto.Marshal(&protocol.TransferFrame{
			TransferPath: connect.NewTransferPath(connect.NewId(), connect.Id(destination.clientId), connect.Id{}).ToProtobuf(),
			Pack:         &protocol.Pack{MessageId: []byte{byte(index >> 8), byte(index)}},
		})
		message := connect.MessagePoolCopy(body)
		first := &message[0]
		if !forward.UpdateActivity() {
			t.Fatal("activity")
		}
		select {
		case forward.send <- message:
		case <-time.After(5 * time.Second):
			t.Fatal(index)
		}
		select {
		case got := <-send:
			if !bytes.Equal(got, body) || &got[0] != first {
				t.Fatal(index)
			}
			connect.MessagePoolReturn(got)
		case <-time.After(5 * time.Second):
			t.Fatal(index)
		}
	}
	if n := acceptedCount.Load(); n != 1 {
		t.Fatal(n)
	}

	// the admitted accept worker ends with the forward's connection
	joined := localGo(func() error {
		exchange.connectionWorkers.Wait()
		return nil
	})
	select {
	case <-joined:
		t.Fatal("no worker")
	case <-time.After(100 * time.Millisecond):
	}
	forward.Cancel()
	requireDone(t, runDone, nil, "the forward")
	requireDone(t, joined, nil, "the accept worker")
	remove()
	cancel()
	if err := destination.CloseAndWait(t.Context()); err != nil {
		t.Fatal(err)
	}
	// every frame, ping and header that crossed was released once
	payloadEventually(t, func() bool { return connect.MessagePoolOutstandingCount() == poolBefore })
}

// The edge writer writes its one probe buffer, not a pooled copy, and refills
// it: every H1 carrier must copy the probe before WriteMessage returns.
func TestSpeedTestProbeWriteCopiesBeforeReturn(t *testing.T) {
	for _, webSocket := range []bool{false, true} {
		underlying := &connectH1BatchTestConn{}
		var carrier connectH1WebSocketWriter
		var err error
		if webSocket {
			request := &http.Request{Method: http.MethodGet, Header: http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="}}}
			carrier, err = (&websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096}).Upgrade(&connectH1BatchResponseWriter{
				ResponseWriter: &connectH1BatchTestResponseWriter{header: make(http.Header), conn: underlying},
			}, request, nil)
			// only the probe's frame counts
			underlying.writes = nil
		} else {
			carrier, err = connect.NewFramedMessageConn(underlying, connect.H1FramerProtocol, 16*1024, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		filler := newSpeedTestFiller()
		probe := make([]byte, speedTestProbeByteCount)
		filler.Read(probe)
		setSpeedTestProbeHeader(probe, 7)
		sent := bytes.Clone(probe)
		if err := carrier.WriteMessage(websocket.BinaryMessage, probe); err != nil {
			t.Fatal(err)
		}
		filler.Read(probe)
		if !bytes.HasSuffix(bytes.Join(underlying.writes, nil), sent) {
			t.Fatal(webSocket)
		}
	}
}

// A completed lifecycle has priority over a destination with room on both
// lanes: the frame returns to the pool, never queued for a dead consumer.
func TestSendPooledReceiveCompletedLifecycleOwnsPriority(t *testing.T) {
	for _, reliability := range []connect.CarrierReliability{connect.CarrierReliabilityReliable, connect.CarrierReliabilityUnreliable} {
		for _, peerEnded := range []bool{false, true} {
			ctxDone, peerDone := make(chan struct{}), make(chan struct{})
			if peerEnded {
				close(peerDone)
			} else {
				close(ctxDone)
			}
			destination := make(chan []byte, 1)
			message := connect.MessagePoolGet(128)
			witness := retainResidentPoolWitness(message)
			what := fmt.Sprintf("reliability %v, peer ended %t", reliability, peerEnded)
			if result := sendPooledReceive(ctxDone, peerDone, destination, message, reliability); result != pooledMessageSendDone || len(destination) != 0 {
				t.Fatal(what, result, len(destination))
			}
			requireResidentPoolOwnerReturned(t, witness, what)
		}
	}
}

// A completed lifecycle takes nothing (a queued frame stays for the queue's
// next owner); an open one takes a ready frame, waits on an empty queue for a
// frame or its end, and reports a closed queue.
func TestTakeBridgeItemLeavesQueuedItemsToACompletedLifecycle(t *testing.T) {
	queue, ended, open := make(chan []byte, 2), make(chan struct{}), make(chan struct{})
	queue <- []byte("first")
	close(ended)
	take := func(lifecycle chan struct{}, want string, wantOk, wantDone bool) {
		t.Helper()
		if item, ok, done := takeBridgeItem(lifecycle, queue); string(item) != want || ok != wantOk || done != wantDone {
			t.Fatalf("took %q ok=%v done=%v, want %q", item, ok, done, want)
		}
	}
	take(ended, "", false, true)
	if len(queue) != 1 {
		t.Fatal("taken")
	}
	take(open, "first", true, false)
	go func() { queue <- []byte("second") }()
	take(open, "second", true, false)
	close(queue)
	take(open, "", false, false)

	// synctest holds the close until the waiter is durably blocked on an empty
	// queue, so the initial lifecycle check cannot stand in for the wait
	synctest.Test(t, func(t *testing.T) {
		queue, ending := make(chan []byte, 1), make(chan struct{})
		waited := make(chan bool, 1)
		go func() {
			_, _, done := takeBridgeItem(ending, queue)
			waited <- done
		}()
		synctest.Wait()
		close(ending)
		synctest.Wait()
		if len(waited) == 0 || !<-waited {
			t.Error("wait")
		}
		// releases a waiter ignoring its lifecycle, so the bubble ends
		queue <- nil
	})
}
