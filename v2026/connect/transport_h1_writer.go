package connect

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Ends a client's connection that stood still for clientStallTimeout.
var errConnectH1StoodStill = errors.New("the client's connection stood still")

// Whether the client's socket takes more (connect.TcpSocketRoom).
type connectH1Room interface {
	// True at once while the socket has room, or as soon as it has. False when
	// ctx ends first, or when there was no room for maxWait.
	Wait(ctx context.Context, maxWait time.Duration) bool
}

// Writes everything a client receives on its h1 connection once the platform
// serves it: the messages of its resident, pings, latency tests and speed
// tests, and the close of a client over its limit. Runs on one goroutine, the
// connection's only writer of messages.
type connectH1Writer struct {
	settings *ConnectHandlerSettings
	ws       connect.H1MessageConn
	clientId server.Id
	// asked before every step, until roomCtx ends: with the connection, or once
	// a kick is requested
	room    connectH1Room
	roomCtx context.Context
	// the resident's messages to the client, and the end of their transport
	source     *messageQueue
	sourceDone <-chan struct{}

	announce    *ConnectionAnnounce
	pingTracker *PingTracker

	// the cause of a client limit close, which writeKick writes. It ends the
	// writer and the connection.
	kickRequest <-chan string
	writeKick   func(cause string)
	// notes the error that ends the writer
	recordWriteError func(err error)
}

// Returns when ctx or the resident's transport ends, a write fails, the
// connection stood still for too long, or the client limit close is written.
func (self *connectH1Writer) run(ctx context.Context) {
	write := func(message []byte, returnToPool bool) error {
		if returnToPool {
			defer connect.MessagePoolReturn(message)
		}
		err := setConnectH1WriteDeadline(self.ws, self.settings.WriteTimeout)
		if err == nil {
			err = self.ws.WriteMessage(websocket.BinaryMessage, message)
		}
		if err != nil {
			self.recordWriteError(err)
			return err
		}
		self.announce.SendMessage(ByteCount(len(message)))
		if glog.V(2) {
			glog.Infof("[ts] ->%s\n", self.clientId)
		}
		return nil
	}

	writeBatchConn := connectH1WriteBatchForConn(self.ws.UnderlyingConn())
	writeUser := func(message []byte, ok bool) bool {
		open, err := writeConnectH1UserReadyBatch(
			ctx,
			self.ws,
			writeBatchConn,
			self.source,
			message,
			ok,
			self.settings.WriteTimeout,
			func(sentByteCount ByteCount) {
				self.announce.SendMessage(sentByteCount)
				if glog.V(2) {
					glog.Infof("[ts] ->%s\n", self.clientId)
				}
			},
		)
		if err != nil {
			self.recordWriteError(err)
			return false
		}
		return open
	}

	// speed test state: when non-zero, the writer is driving a speed
	// test and should interleave chunk writes with user traffic so
	// user packets aren't blocked. mirrors the client-side behavior.
	var speedTestId uint32
	speedTestChunksRemaining := 0
	chunk := make([]byte, speedTestProbeByteCount)

	// reusable ping timer (hot-path timer reuse): the slow select arms a
	// timer each iteration user traffic is briefly idle between bursts.
	pingTimer := time.NewTimer(0)
	defer pingTimer.Stop()

	for {
		// While the socket has no room, everything stays where it is. The
		// messages behind a full queue can still take another of the client's
		// connections, and no write deadline runs.
		if !self.room.Wait(self.roomCtx, self.settings.clientStallTimeout()) {
			select {
			case cause := <-self.kickRequest:
				self.writeKick(cause)
			case <-ctx.Done():
			default:
				self.recordWriteError(errConnectH1StoodStill)
			}
			return
		}

		if 0 < speedTestChunksRemaining {
			// drive the speed test in parallel with user traffic.
			// each iteration writes exactly one chunk (guaranteed
			// forward progress on the test even under heavy user
			// traffic), then opportunistically drains any pending
			// user messages before returning to the top.
			select {
			case <-ctx.Done():
				return
			case <-self.sourceDone:
				return
			case cause := <-self.kickRequest:
				self.writeKick(cause)
				return
			default:
			}
			cryptorand.Read(chunk)
			setSpeedTestProbeHeader(chunk, speedTestId)
			chunkCopy := connect.MessagePoolCopy(chunk)
			if write(chunkCopy, true) != nil {
				return
			}
			connectionSpeedTestSentBytesCounter.Add(float64(len(chunk)))
			speedTestChunksRemaining -= 1
			if speedTestChunksRemaining == 0 {
				stopMessage := connect.MessagePoolGet(5)
				stopMessage[0] = connect.TransportControlSpeedStop
				binary.BigEndian.PutUint32(stopMessage[1:5], speedTestId)
				if write(stopMessage, true) != nil {
					return
				}
			}
			// One bounded ready batch lets user traffic progress without
			// postponing the next speed chunk under a continuous backlog.
			select {
			case <-ctx.Done():
				return
			case <-self.sourceDone:
				return
			default:
			}
			if message, result := self.source.tryReceive(); result != messageQueueEmpty {
				if !writeUser(message, result == messageQueueReceived) {
					return
				}
			}
			continue
		}

		// fast path without arming the ping timer. A pending kick is
		// checked first, so continuous traffic cannot starve it.
		select {
		case cause := <-self.kickRequest:
			self.writeKick(cause)
			return
		default:
		}
		if message, result := self.source.tryReceive(); result != messageQueueEmpty {
			if !writeUser(message, result == messageQueueReceived) {
				return
			}
			continue
		}

		resetConnectPingTimer(pingTimer, self.settings.heartbeatInterval(self.pingTracker), server.TimerCensusSiteH1PingTimer)
		select {
		case <-ctx.Done():
			return
		case <-self.sourceDone:
			return
		case cause := <-self.kickRequest:
			self.writeKick(cause)
			return
		case message, ok := <-self.source.head():
			self.source.received()
			if !writeUser(message, ok) {
				return
			}

		case <-pingTimer.C:
			if write(make([]byte, 0), false) != nil {
				return
			}
		case latencyTest := <-self.announce.PendingLatencyTest:
			if self.announce.SendLatency(latencyTest) {
				message := latencyTest.TestId.Bytes()
				if write(message, false) != nil {
					return
				}
			}
		case speedTest := <-self.announce.PendingSpeedTest:
			// client should echo control values and packets in speed test mode.
			// after starting, the writer interleaves chunk writes with
			// user traffic above so user packets aren't blocked. on the
			// reader side, only the echoed probes of the test count
			// toward its total.

			if self.announce.SendSpeed(speedTest) {
				startMessage := connect.MessagePoolGet(5)
				startMessage[0] = connect.TransportControlSpeedStart
				binary.BigEndian.PutUint32(startMessage[1:5], speedTest.TestId)
				if write(startMessage, true) != nil {
					return
				}
				speedTestId = speedTest.TestId
				speedTestChunksRemaining = int((speedTest.TotalByteCount + model.ByteCount(len(chunk)-1)) / model.ByteCount(len(chunk)))
			}
		}
	}
}
