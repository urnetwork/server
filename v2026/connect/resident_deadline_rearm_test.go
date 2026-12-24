// Every exchange operation receives its full native socket deadline budget.
package connect

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// Records each deadline installed on the synthetic exchange connection.
type exchangeDeadlineRecordingConn struct {
	exchangeDeadlineConn
	readDeadlines  []time.Time
	writeDeadlines []time.Time
}

// Records a read deadline before the synthetic setter result.
func (self *exchangeDeadlineRecordingConn) SetReadDeadline(deadline time.Time) error {
	self.readDeadlines = append(self.readDeadlines, deadline)
	return self.exchangeDeadlineConn.SetReadDeadline(deadline)
}

// Records a write deadline before the synthetic setter result.
func (self *exchangeDeadlineRecordingConn) SetWriteDeadline(deadline time.Time) error {
	self.writeDeadlines = append(self.writeDeadlines, deadline)
	return self.exchangeDeadlineConn.SetWriteDeadline(deadline)
}

// Traffic cannot borrow an earlier operation's deadline or extend its own
// configured budget. Identical absolute deadlines need no extra setter call.
func TestExchangeDeadlinesPreserveEachOperationBudget(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultExchangeSettings()
		conn := &exchangeDeadlineRecordingConn{}
		sender := NewDefaultExchangeBuffer(settings)
		receiver := NewReceiveOnlyExchangeBuffer(settings)
		requireInForce := func(name string, deadlines []time.Time, timeout time.Duration) {
			t.Helper()
			if len(deadlines) == 0 {
				t.Fatalf("no %s deadline was installed", name)
			}
			if remaining := time.Until(deadlines[len(deadlines)-1]); remaining != timeout {
				t.Fatalf("%s ran under a deadline %s away, want %s", name, remaining, timeout)
			}
		}
		start := time.Now()
		frameCount := 0
		for time.Since(start) < settings.ExchangeReadTimeout {
			if err := sender.WriteMessage(conn, clientconnect.MessagePoolGet(37)); err != nil {
				t.Fatal(err)
			}
			requireInForce("write", conn.writeDeadlines, settings.WriteTimeout)
			message, err := receiver.ReadMessage(conn)
			clientconnect.MessagePoolReturn(message)
			if err != nil {
				t.Fatal(err)
			}
			requireInForce("read", conn.readDeadlines, settings.ExchangeReadTimeout)
			frameCount++
			time.Sleep(10 * time.Millisecond)
		}
		t.Logf("frames=%d write_deadlines=%d read_deadlines=%d", frameCount, len(conn.writeDeadlines), len(conn.readDeadlines))
		if len(conn.writeDeadlines) != frameCount || len(conn.readDeadlines) != frameCount {
			t.Fatalf("%d frames installed %d write and %d read deadlines", frameCount, len(conn.writeDeadlines), len(conn.readDeadlines))
		}
	})
}

// A peer that stops reading is cut off at the write's own timeout regardless
// of how much time passed after an earlier successful frame.
func TestExchangeDeadlineStalledWriteIsBoundedByTheWriteTimeout(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	settings := DefaultExchangeSettings()
	for _, c := range []struct {
		name string
		idle time.Duration
	}{
		{name: "earlier boundary", idle: settings.WriteTimeout / 3},
		{name: "past earlier boundary", idle: settings.WriteTimeout/3 + time.Millisecond},
	} {
		synctest.Test(t, func(t *testing.T) {
			local, remote := net.Pipe()
			defer local.Close()
			defer remote.Close()
			sender := NewDefaultExchangeBuffer(settings)
			// the peer reads the first frame, then stops reading
			read := make(chan error, 1)
			go func() {
				frame := make([]byte, exchangeIOFrameHeaderByteCount+37)
				_, err := io.ReadFull(remote, frame)
				read <- err
			}()
			if err := sender.WriteMessage(local, clientconnect.MessagePoolGet(37)); err != nil {
				t.Fatal(err)
			}
			if err := <-read; err != nil {
				t.Fatal(err)
			}
			time.Sleep(c.idle)
			start := time.Now()
			err := sender.WriteMessage(local, clientconnect.MessagePoolGet(37))
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("stalled write returned %v, want the deadline", err)
			}
			if stalled := time.Since(start); stalled != settings.WriteTimeout {
				t.Fatalf("%s: stalled write was cut off after %s, want %s", c.name, stalled, settings.WriteTimeout)
			}
		})
	}
}

// Records each read deadline installed on a pipe end.
type exchangeDeadlineRecordingPipe struct {
	net.Conn
	readDeadlines []time.Time
}

func (self *exchangeDeadlineRecordingPipe) SetReadDeadline(deadline time.Time) error {
	self.readDeadlines = append(self.readDeadlines, deadline)
	return self.Conn.SetReadDeadline(deadline)
}

// Main 12-14 (CPUOPT20 connect 7): every exchange frame set a read deadline,
// 703k a second over the fleet, though about 35% of the frames were already in
// the read buffer and could not wait. A batch that one socket read brings in
// sets one deadline for all its frames, not one for each.
func TestExchangeReadDeadlineOnlyWhenAReadCanWait(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultExchangeSettings()
		conn := &exchangeDeadlineRecordingConn{}
		sender := NewDefaultExchangeBuffer(settings)
		receiver := NewReceiveOnlyExchangeBuffer(settings)
		const frameCount = 5
		batch := [][]byte{}
		for range frameCount {
			batch = append(batch, clientconnect.MessagePoolGet(37))
		}
		if err := sender.WriteMessages(conn, batch); err != nil {
			t.Fatal(err)
		}
		for range frameCount {
			message, err := receiver.ReadMessage(conn)
			clientconnect.MessagePoolReturn(message)
			if err != nil {
				t.Fatal(err)
			}
			// the clock moves between frames, as it does on a live link, so
			// no read can reuse an earlier identical deadline
			time.Sleep(time.Millisecond)
		}
		if conn.readCount != 1 {
			t.Fatalf("the fixture read the batch in %d socket reads, want 1", conn.readCount)
		}
		if len(conn.readDeadlines) != 1 {
			t.Fatalf("%d frames read in one socket read set %d read deadlines, want 1", frameCount, len(conn.readDeadlines))
		}
	})
}

// A frame that comes in two pieces keeps one time budget, from its first
// socket read; a frame read from the buffer leaves the deadline as it was; and
// the next frame that waits gets the whole timeout from its own first socket
// read. A stalled frame is cut off the timeout after its first socket read.
func TestExchangeReadDeadlineBudgetStartsAtTheFirstSocketRead(t *testing.T) {
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultExchangeSettings()
		local, remote := net.Pipe()
		defer local.Close()
		defer remote.Close()
		conn := &exchangeDeadlineRecordingPipe{Conn: local}
		receiver := NewReceiveOnlyExchangeBuffer(settings)
		framed := func(byteCount int) []byte {
			frame := make([]byte, exchangeIOFrameHeaderByteCount+byteCount)
			// the framer's header: the length, then a split hint of zero
			binary.BigEndian.PutUint16(frame, uint16(byteCount))
			return frame
		}
		writes := make(chan []byte, 8)
		go func() {
			for write := range writes {
				if _, err := remote.Write(write); err != nil {
					return
				}
			}
		}()
		defer close(writes)
		read := func() ([]byte, error) {
			message, err := receiver.ReadMessage(conn)
			clientconnect.MessagePoolReturn(message)
			return message, err
		}
		requireDeadlines := func(what string, want ...time.Time) {
			t.Helper()
			if !slices.EqualFunc(conn.readDeadlines, want, time.Time.Equal) {
				t.Fatalf("%s: read deadlines %v, want %v", what, conn.readDeadlines, want)
			}
		}

		// a frame in two pieces, 10 s apart
		start := time.Now()
		first := framed(37)
		writes <- first[:20]
		go func() {
			time.Sleep(10 * time.Second)
			writes <- first[20:]
		}()
		if _, err := read(); err != nil {
			t.Fatal(err)
		}
		requireDeadlines("a frame in two pieces", start.Add(settings.ExchangeReadTimeout))

		// two frames in one write: the second is read from the buffer
		time.Sleep(time.Second)
		pairStart := time.Now()
		writes <- append(framed(41), framed(43)...)
		if _, err := read(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		if message, err := read(); err != nil || len(message) != 43 {
			t.Fatalf("the buffered frame was not read: %v", err)
		}
		requireDeadlines("a buffered frame", start.Add(settings.ExchangeReadTimeout), pairStart.Add(settings.ExchangeReadTimeout))

		// a frame that stalls after its first piece
		stallStart := time.Now()
		writes <- framed(47)[:9]
		if _, err := read(); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a stalled frame returned %v, want the deadline", err)
		}
		if stalled := time.Since(stallStart); stalled != settings.ExchangeReadTimeout {
			t.Fatalf("a stalled frame was cut off after %s, want %s", stalled, settings.ExchangeReadTimeout)
		}
		requireDeadlines("a stalled frame", start.Add(settings.ExchangeReadTimeout), pairStart.Add(settings.ExchangeReadTimeout), stallStart.Add(settings.ExchangeReadTimeout))
	})
}
