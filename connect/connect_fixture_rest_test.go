// The Required clients of testConnect come to rest between bursts: what the
// drain wait waits for ends, however slow the carrier is.
package connect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

// The widest gap between two identity proofs that a client sends after one
// handshake: the interval doubles after each, until TlsTimeout has passed.
func testConnectWidestProofGap(settings *connect.EncryptionSettings) time.Duration {
	widest := time.Duration(0)
	sent := time.Duration(0)
	for gap := settings.IdentityProofResendInterval; 0 < gap && sent+gap <= settings.TlsTimeout; gap *= 2 {
		sent += gap
		widest = gap
	}
	return widest
}

// Fails a Required case whose send sequences idle out between two proofs. The
// proof after such a gap opens a new sequence, a new sequence of the client
// role starts a new handshake, and that one sends its own proofs: the controls
// of an idle pair then never end, and whether the drain wait finds a moment
// without one is chance.
func requireTestConnectClientRests(t testing.TB, settings *connect.ClientSettings) {
	t.Helper()
	if settings.EncryptionSettings.Mode != connect.EncryptionModeRequired {
		return
	}
	gap := testConnectWidestProofGap(settings.EncryptionSettings)
	if idleTimeout := settings.SendBufferSettings.IdleTimeout; idleTimeout <= gap {
		t.Fatalf("the send sequences idle out after %s, within the %s between two identity proofs: each such proof starts a new handshake, and the control messages never settle", idleTimeout, gap)
	}
}

func TestConnectFixtureWidestProofGap(t *testing.T) {
	for _, c := range []struct {
		interval time.Duration
		window   time.Duration
		want     time.Duration
	}{
		// proofs after 2, 6, 14 and 30 s, and none after 62 s
		{2 * time.Second, time.Minute, 16 * time.Second},
		{2 * time.Second, 62 * time.Second, 32 * time.Second},
		{2 * time.Second, time.Second, 0},
		{0, time.Minute, 0},
	} {
		settings := connect.DefaultClientSettings().EncryptionSettings
		settings.IdentityProofResendInterval = c.interval
		settings.TlsTimeout = c.window
		if gap := testConnectWidestProofGap(settings); gap != c.want {
			t.Errorf("proofs every %s doubling within %s: widest gap %s, want %s", c.interval, c.window, gap, c.want)
		}
	}
}

// Two clients with the timeouts of a Required case, on a carrier that takes
// carrierDelay each way, and the ClientHellos that each has written.
type testConnectRestPair struct {
	ids     [2]connect.Id
	clients [2]*connect.Client
	in      [2]connect.Route
	out     [2]connect.Route

	stateLock sync.Mutex
	hellos    map[string]bool
}

func newTestConnectRestPair(
	ctx context.Context,
	t *testing.T,
	sendIdleTimeout time.Duration,
	carrierDelay time.Duration,
) *testConnectRestPair {
	pair := &testConnectRestPair{
		ids:    [2]connect.Id{connect.NewId(), connect.NewId()},
		hellos: map[string]bool{},
	}
	for side := range 2 {
		pair.in[side], pair.out[side] = make(connect.Route), make(connect.Route)
	}
	for side := range 2 {
		peerId := pair.ids[1-side]
		settings := connect.DefaultClientSettings()
		settings.Log = connect.NewNoopLogger()
		settings.SendBufferSettings.SequenceBufferSize = 0
		settings.SendBufferSettings.AckBufferSize = 0
		settings.SendBufferSettings.AckTimeout = 900 * time.Second
		settings.SendBufferSettings.MinResendInterval = 10 * time.Millisecond
		settings.SendBufferSettings.IdleTimeout = sendIdleTimeout
		settings.ReceiveBufferSettings.GapTimeout = 900 * time.Second
		settings.ReceiveBufferSettings.IdleTimeout = 900 * time.Second
		settings.ReceiveBufferSettings.SequenceBufferSize = 0
		settings.ReceiveBufferSettings.AckCompressTimeout = 0
		settings.ForwardBufferSettings.SequenceBufferSize = 0
		settings.ContractManagerSettings = connect.DefaultContractManagerSettingsNoNetworkEvents()
		settings.EncryptionSettings.Mode = connect.EncryptionModeRequired
		settings.EncryptionSettings.EncryptionControlUseCompanion = false
		settings.EncryptionSettings.IdleTimeout = 900 * time.Second
		settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(connect.Id) func(context.Context) ([]byte, error) {
			return func(context.Context) ([]byte, error) {
				return pair.clients[1-side].ClientKeyManager().PublicKey(), nil
			}
		}
		client := connect.NewClient(ctx, pair.ids[side], connect.NewNoContractClientOob(), settings)
		client.ContractManager().AddNoContractPeer(peerId)
		pair.clients[side] = client
	}
	for side := range 2 {
		routeManager := pair.clients[side].RouteManager()
		routeManager.UpdateTransport(connect.NewSendGatewayTransport(), []connect.Route{pair.out[side]})
		routeManager.UpdateTransport(connect.NewReceiveGatewayTransport(), []connect.Route{pair.in[side]})
		go pair.carry(ctx, t, side, carrierDelay)
	}
	return pair
}

// Delivers what a side writes to its peer, in order and after the delay. What
// is for the platform goes nowhere, as the pair has none.
func (self *testConnectRestPair) carry(ctx context.Context, t *testing.T, side int, carrierDelay time.Duration) {
	type sent struct {
		wire []byte
		due  time.Time
	}
	underWay := make(chan sent, 4096)
	defer close(underWay)
	go func() {
		// to the last one, so that each goes back to the pool at the end
		for next := range underWay {
			select {
			case <-ctx.Done():
			case <-time.After(time.Until(next.due)):
			}
			select {
			case <-ctx.Done():
				connect.MessagePoolReturn(next.wire)
			case self.in[1-side] <- next.wire:
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case wire := <-self.out[side]:
			if !self.observe(t, side, wire) {
				connect.MessagePoolReturn(wire)
				continue
			}
			select {
			case <-ctx.Done():
				connect.MessagePoolReturn(wire)
				return
			case underWay <- sent{wire: wire, due: time.Now().Add(carrierDelay)}:
			}
		}
	}
}

// Notes a ClientHello, each of which has bytes of its own however often it is
// sent, and says whether the message is for the peer.
func (self *testConnectRestPair) observe(t *testing.T, side int, wire []byte) bool {
	transferFrame := &protocol.TransferFrame{}
	if err := proto.Unmarshal(wire, transferFrame); err != nil {
		t.Errorf("side %d wrote no transfer frame: %v", side, err)
		return false
	}
	if destinationId, err := connect.IdFromBytes(transferFrame.GetTransferPath().GetDestinationId()); err != nil || destinationId != self.ids[1-side] {
		return false
	}
	pack := transferFrame.GetPack()
	if frame := transferFrame.GetFrame(); frame != nil && frame.GetMessageType() == protocol.MessageType_TransferPack {
		pack = &protocol.Pack{}
		if err := proto.Unmarshal(frame.GetMessageBytes(), pack); err != nil {
			t.Errorf("side %d wrote no pack: %v", side, err)
			return false
		}
	}
	for _, frame := range pack.GetFrames() {
		if frame.GetMessageType() != protocol.MessageType_TransferEncryptedControl {
			continue
		}
		control := &protocol.EncryptedControl{}
		if err := proto.Unmarshal(frame.GetMessageBytes(), control); err != nil {
			t.Errorf("side %d wrote no encrypted control: %v", side, err)
			continue
		}
		// a TLS record of the handshake type with a ClientHello in it
		payload := control.GetPayload()
		if control.GetControlType() == protocol.EncryptedControlType_EncryptedControlHandshake &&
			5 < len(payload) && payload[0] == 22 && payload[5] == 1 {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.hellos[fmt.Sprintf("%d %x", side, payload)] = true
			}()
		}
	}
	return true
}

func (self *testConnectRestPair) helloCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.hellos)
}

// As testConnect reads them.
func (self *testConnectRestPair) readQueues() testConnectQueuesSnapshot {
	clientA, clientB := self.clients[0], self.clients[1]
	var snapshot testConnectQueuesSnapshot
	snapshot.resendA.itemCount, snapshot.resendA.byteCount, snapshot.sequenceIdA, snapshot.resendA.messageTypes = clientA.ResendQueueSizeAndMessageTypes(self.ids[1], connect.MultiHopId{}, false, false)
	snapshot.resendB.itemCount, snapshot.resendB.byteCount, snapshot.sequenceIdB, snapshot.resendB.messageTypes = clientB.ResendQueueSizeAndMessageTypes(self.ids[0], connect.MultiHopId{}, false, false)
	snapshot.receiveA.itemCount, snapshot.receiveA.byteCount, snapshot.receiveA.messageTypes = clientA.ReceiveQueueSizeAndMessageTypes(connect.DestinationId(self.ids[1]), snapshot.sequenceIdB)
	snapshot.receiveB.itemCount, snapshot.receiveB.byteCount, snapshot.receiveB.messageTypes = clientB.ReceiveQueueSizeAndMessageTypes(connect.DestinationId(self.ids[0]), snapshot.sequenceIdA)
	return snapshot
}

// Two Required clients exchange a message each way and are left alone. Their
// handshakes are done with that: the proofs that each sends again find its
// sequence open, the drain wait ends, and in ten minutes neither starts
// another. The send idle time is the shortest that
// requireTestConnectClientRests lets a case have, to the second.
func TestConnectFixtureRequiredClientsComeToRest(t *testing.T) {
	// the pools' worker starts outside the bubble
	connect.MessagePoolReturn(connect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		sendIdleTimeout := testConnectWidestProofGap(connect.DefaultClientSettings().EncryptionSettings) + time.Second
		pair := newTestConnectRestPair(ctx, t, sendIdleTimeout, 500*time.Millisecond)
		defer func() {
			cancel()
			for _, client := range pair.clients {
				if err := client.CloseAndWait(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("close client: %v", err)
				}
			}
			synctest.Wait()
		}()

		for side, client := range pair.clients {
			received := make(chan struct{}, 1)
			remove := pair.clients[1-side].AddReceiveCallback(func(_ connect.TransferPath, frames []*protocol.Frame, _ connect.Peer) {
				for _, frame := range frames {
					if frame.GetMessageType() == protocol.MessageType_TestSimpleMessage {
						select {
						case received <- struct{}{}:
						default:
						}
					}
				}
			})
			frame, err := connect.ToFrame(&protocol.SimpleMessage{MessageCount: 1, Content: strings.Repeat("a", 1024)}, connect.DefaultProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			acked := make(chan error, 1)
			if !TestingSendConnectFrame(client, frame, pair.ids[1-side], func(err error) { acked <- err }) {
				t.Fatalf("side %d could not send", side)
			}
			timeout := time.After(time.Minute)
			select {
			case <-received:
			case <-timeout:
				t.Fatalf("the message of side %d was not received in a minute", side)
			}
			select {
			case err := <-acked:
				if err != nil {
					t.Fatalf("side %d: %v", side, err)
				}
			case <-timeout:
				t.Fatalf("the message of side %d was not acknowledged in a minute", side)
			}
			remove()
		}
		helloCount := pair.helloCount()
		if helloCount < 2 {
			t.Fatalf("the wire carried %d ClientHellos, want one of each side: the test counts nothing", helloCount)
		}

		if _, err := waitForTestConnectControlDrain(ctx, time.Minute, pair.readQueues); err != nil {
			t.Errorf("control messages did not settle: %v", err)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if after := pair.helloCount(); after != helloCount {
			t.Errorf("two idle clients started %d more handshakes in ten minutes", after-helloCount)
		}
	})
}
