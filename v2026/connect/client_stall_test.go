// A client's connection may stand still for as long as a client may stay
// silent (ConnectHandlerSettings.clientStallTimeout). Nothing on the way from
// the resident to the client ends before that, so a client that reads on in
// time has lost neither its connection nor a message.
package connect

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// The edge's end of a transport connection that the exchange accepted for one
// client. The edge pings as it does in production, and reads only on request.
type stalledEdgeFixture struct {
	settings *ExchangeSettings
	resident *Resident
	edge     net.Conn
	receive  *ExchangeBuffer
	// closed once the exchange has ended the connection
	ended chan struct{}
}

func newStalledEdgeFixture(t *testing.T) *stalledEdgeFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := clientConnectionQueueTestSettings()
	exchange, resident, header := newClientConnectionQueueFixture(t, ctx, cancel, settings)
	header.Version = 1
	edge, accepted := net.Pipe()
	f := &stalledEdgeFixture{
		settings: settings,
		resident: resident,
		edge:     edge,
		receive:  NewReceiveOnlyExchangeBuffer(settings),
		ended:    make(chan struct{}),
	}
	go func() {
		defer close(f.ended)
		exchange.handleExchangeConnection(accepted)
	}()
	send := NewDefaultExchangeBuffer(settings)
	if err := send.WriteHeader(ctx, edge, &header); err != nil {
		t.Fatal(err)
	}
	if _, err := f.receive.ReadHeader(ctx, edge); err != nil {
		t.Fatal(err)
	}
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(settings.ExchangePingTimeout):
			}
			if err := send.WriteMessage(edge, make([]byte, 0)); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		edge.Close()
		<-f.ended
		<-pingDone
		if err := resident.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	// the accepted transport has published its route
	synctest.Wait()
	return f
}

func (self *stalledEdgeFixture) hasEnded() bool {
	synctest.Wait()
	select {
	case <-self.ended:
		return true
	default:
		return false
	}
}

// The exchange connection of a client that stands still stays, and carries
// every message in order once the client reads on in time.
func TestExchangeConnectionOutlastsAClientThatStandsStill(t *testing.T) {
	warmLocalTransportPool()
	synctest.Test(t, func(t *testing.T) {
		f := newStalledEdgeFixture(t)
		const messageCount = 3
		written := make(chan int, messageCount)
		<-startClientConnectionQueueWriter(t, context.Background(), f.resident, messageCount, written)
		if len(written) != messageCount {
			t.Fatalf("%d of %d messages were sent", len(written), messageCount)
		}
		time.Sleep(f.settings.clientStallTimeout() - time.Nanosecond)
		if f.hasEnded() {
			t.Fatal("the exchange connection ended before the client's own would have")
		}
		seen := map[int]int{}
		indexes := []int{}
		for range messageCount {
			message, err := f.receive.ReadMessage(f.edge)
			if err != nil {
				t.Fatal(err)
			}
			index := localTransportTestMessageIndex(message)
			clientconnect.MessagePoolReturn(message)
			seen[index] += 1
			indexes = append(indexes, index)
		}
		requireClientConnectionMessages(t, seen, messageCount, indexes)
		if f.hasEnded() {
			t.Error("the exchange connection ended after its client read on")
		}
	})
}

// It does not stay for good: a client that never reads on ends it.
func TestExchangeConnectionOfAClientThatNeverReadsOnEnds(t *testing.T) {
	warmLocalTransportPool()
	synctest.Test(t, func(t *testing.T) {
		f := newStalledEdgeFixture(t)
		written := make(chan int, 1)
		<-startClientConnectionQueueWriter(t, context.Background(), f.resident, 1, written)
		time.Sleep(f.settings.clientStallTimeout() - time.Nanosecond)
		if f.hasEnded() {
			t.Fatal("the exchange connection ended early")
		}
		time.Sleep(time.Nanosecond)
		if !f.hasEnded() {
			t.Error("the exchange connection stayed although its client never read on")
		}
	})
}
