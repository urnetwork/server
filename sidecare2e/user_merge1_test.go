//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-1 (QD-1522, QD-1524): a frame that comes straight from a peer speaks for that peer alone, on either lane of
// their association, whether or not the client opted in to the stricter rule. And what a session opened waits for its
// delivery without the key: the delivery asks the session again, so a session that lost its proof, its peer's key
// history or its place meanwhile vouches for nothing.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How MERGE-1 and MERGE-2 wait.
type merge1Settings struct {
	// How long each wait of the case may take.
	StepTimeout time.Duration
}

// The values the cases run with.
func defaultMerge1Settings() *merge1Settings {
	return &merge1Settings{StepTimeout: 30 * time.Second}
}

// The close of a case that runs no service and shows nobody a screen: how long it took, what it left in the process and
// what a failure replays from. The case makes it before anything else, and calls the function it answers last.
func closeMerge1(t *testing.T, caseId string) (finish func()) {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case runs no service, so nothing is stored, charged, signed or logged",
		sidecartest.CaseCheckMetadata, sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord, sidecartest.CaseCheckSurprises)
	closing.leaveOut("the case itself reads and counts whatever crosses, in the step that sends it", sidecartest.CaseCheckOnce, sidecartest.CaseCheckPrivacy)
	closing.leaveOut("the case opens no app and runs no command", sidecartest.CaseCheckScreen)
	return func() {
		t.Helper()
		closing.TurnOn(sidecartest.CaseCheckLeftovers, sidecartest.CaseCheckBounds, sidecartest.CaseCheckReplay)
		closing.CheckWorld(t.Context())
	}
}

// See the file's comment.
func TestE2eUserMerge1(t *testing.T) {
	stock := newUserVariantRun(t, "MERGE-1", "default")
	finish := closeMerge1(t, "MERGE-1")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	limits := defaultMerge1Settings()
	for _, mode := range []connect.P2pDataPlaneMode{connect.P2pDataPlaneModeLegacyOnly, connect.P2pDataPlaneModeFastOnly} {
		for _, peerSourceOnly := range []bool{false, true} {
			checkMerge1Lane(ctx, t, limits, mode, peerSourceOnly)
		}
	}
	// a chaos run loses, in one of the first two, the receiver's first answer to the peer's handshake
	for index, delivery := range []*merge1Delivery{
		{name: "an unchanged session", expose: true, delivered: true, keyed: true},
		{name: "a session that is no longer current", expose: true, delivered: true, change: func(manager *connect.EncryptionSessionManager, peerId connect.Id) int {
			sealed := merge1Sealed(manager, peerId)
			manager.Testing_DropSessions(peerId)
			if !sealed || merge1Sealed(manager, peerId) {
				return 0
			}
			return 1
		}},
		{name: "a client that exposes no key", delivered: true},
		{name: "a plaintext item", expose: true, delivered: true, plaintext: true},
	} {
		delivery.loses = stock.Picks(uint64(index), 2)
		stock.AddFaults(checkMerge1Delivery(ctx, t, limits, delivery))
	}
	if _, hooked := any((*connect.EncryptionSessionManager)(nil)).(merge1SessionHooks); !hooked {
		t.Skip("the connect of this build has no Testing_WithdrawPeerProof and Testing_RejectPeerKeyHistory, which sc/e2e-base's connect has: " +
			"a withdrawn proof and a refused key history were not checked, and everything before them held")
	}
	for _, delivery := range []*merge1Delivery{
		{name: "a session whose proof is withdrawn", expose: true, delivered: true, change: func(manager *connect.EncryptionSessionManager, peerId connect.Id) int {
			return any(manager).(merge1SessionHooks).Testing_WithdrawPeerProof(peerId)
		}},
		// a refused history delivers nothing at all
		{name: "a session whose key history is refused", expose: true, change: func(manager *connect.EncryptionSessionManager, peerId connect.Id) int {
			return any(manager).(merge1SessionHooks).Testing_RejectPeerKeyHistory(peerId)
		}},
	} {
		checkMerge1Delivery(ctx, t, limits, delivery)
	}
	finish()
	stock.Complete()
}

// Whether the manager holds a session with peerId that has sealed.
func merge1Sealed(manager *connect.EncryptionSessionManager, peerId connect.Id) bool {
	for _, state := range manager.PeerEncryptionStates() {
		if state.PeerId == peerId {
			return state.Sealed
		}
	}
	return false
}

// What connect gives a test to end a session's proof, or its peer's key history, at a moment of its choice. No peer can
// do either to an admitted session, so nothing else reaches the delivery's own check of them. Asked for by method, since
// the aggregate candidate compiles this package against the connect it started from.
type merge1SessionHooks interface {
	Testing_WithdrawPeerProof(peerId connect.Id) int
	Testing_RejectPeerKeyHistory(peerId connect.Id) int
}

// A client's settings with no server, no logs and no pings.
func merge1ClientSettings() *connect.ClientSettings {
	settings := connect.DefaultClientSettingsWithBufferSize(64)
	settings.ControlPingTimeout = 0
	settings.Log = connect.NewNoopLogger()
	settings.EncryptionSettings.Mode = connect.EncryptionModeOff
	settings.SendBufferSettings.AckTimeout = 2 * time.Minute
	settings.SendBufferSettings.IdleTimeout = 2 * time.Minute
	settings.ReceiveBufferSettings.GapTimeout = 2 * time.Minute
	settings.ReceiveBufferSettings.IdleTimeout = 2 * time.Minute
	settings.ContractManagerSettings.LegacyCreateContract = true
	return settings
}

// The texts of a callback's test messages.
func merge1Contents(frames []*connectprotocol.Frame) (contents []string) {
	for _, frame := range frames {
		if frame.MessageType != connectprotocol.MessageType_TestSimpleMessage {
			continue
		}
		message := &connectprotocol.SimpleMessage{}
		if proto.Unmarshal(frame.MessageBytes, message) == nil {
			contents = append(contents, message.Content)
		}
	}
	return contents
}

// One plaintext frame as a peer writes it, naming sourceId.
func merge1Pack(t testing.TB, sourceId connect.Id, destinationId connect.Id, sequenceId connect.Id, sequenceNumber uint64, forceStream bool, message proto.Message) []byte {
	t.Helper()
	frame := &connectprotocol.Frame{MessageType: connectprotocol.MessageType_TransferEncryptedControl}
	var err error
	// a session's own control has no codec in connect's frames: the send buffer writes it itself
	if control, ok := message.(*connectprotocol.EncryptedControl); ok {
		frame.MessageBytes, err = proto.Marshal(control)
	} else if frame, err = connect.ToFrame(message, connect.DefaultProtocolVersion); err == nil {
		defer connect.MessagePoolReturn(frame.MessageBytes)
	}
	if err != nil {
		t.Fatal(err)
	}
	wire, err := connect.ProtoMarshal(&connectprotocol.TransferFrame{
		TransferPath: connect.TransferPath{SourceId: sourceId, DestinationId: destinationId}.ToProtobuf(),
		Pack: &connectprotocol.Pack{
			MessageId: connect.NewId().Bytes(), SequenceId: sequenceId.Bytes(), SequenceNumber: sequenceNumber, Head: sequenceNumber == 0,
			Frames: []*connectprotocol.Frame{frame}, ForceStream: forceStream,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

// Carries the two peers' signals to each other, each under its sender's own id, as the platform does.
type merge1Signals struct {
	stateLock sync.Mutex
	receivers map[connect.Id]connect.SignalReceiver
}

// One side's way to send signals, under its own id.
type merge1SignalSender struct {
	sourceId connect.Id
	signals  *merge1Signals
}

// See connect.SignalSender. A signal to a side that has not started is lost, and that side asks for it once it has.
func (self *merge1SignalSender) SendSignal(destinationId connect.Id, signal *connectprotocol.Frame, opts ...any) {
	defer connect.MessagePoolReturn(signal.MessageBytes)
	receiver := func() connect.SignalReceiver {
		self.signals.stateLock.Lock()
		defer self.signals.stateLock.Unlock()
		return self.signals.receivers[destinationId]
	}()
	if receiver == nil {
		return
	}
	transferKey := connect.TransferKey{}
	for _, opt := range opts {
		if key, ok := opt.(connect.TransferKey); ok {
			transferKey = key
		}
	}
	receiver.ReceiveSignal(connect.SourceId(self.sourceId), transferKey, signal)
}

// One client of the association, and what reached it.
type merge1End struct {
	client  *connect.Client
	stats   *connect.P2pDataPlaneStats
	arrived chan string
}

// Holds the source rule on one lane of a real association between a client and a hostile peer.
func checkMerge1Lane(ctx context.Context, t testing.TB, limits *merge1Settings, mode connect.P2pDataPlaneMode, peerSourceOnly bool) {
	t.Helper()
	lane := "the data channel's lane"
	if mode == connect.P2pDataPlaneModeFastOnly {
		lane = "the media lane"
	}
	if peerSourceOnly {
		lane += ", opted in"
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	signals := &merge1Signals{receivers: map[connect.Id]connect.SignalReceiver{}}
	streamId := connect.NewId()
	ready := make(chan struct{}, 1)
	ends := []*merge1End{}
	managers := []*connect.StreamManager{}
	streamSettings := []*connect.StreamBufferSettings{}
	for i := range 2 {
		settings := merge1ClientSettings()
		settings.P2pPeerSourceOnly = peerSourceOnly
		end := &merge1End{
			client: connect.NewClient(ctx, connect.NewId(), connect.NewNoContractClientOob(), settings),
			stats:  &connect.P2pDataPlaneStats{}, arrived: make(chan string, 16),
		}
		defer end.client.Close()
		end.client.AddReceiveCallback(func(source connect.TransferPath, frames []*connectprotocol.Frame, _ connect.Peer) {
			for _, content := range merge1Contents(frames) {
				end.arrived <- fmt.Sprintf("%s from %s", content, source.SourceId)
			}
		})
		webRtcSettings := connect.DefaultWebRtcSettings()
		webRtcSettings.Log = connect.NewNoopLogger()
		webRtcSettings.IceServerUrls, webRtcSettings.IceServerPoolUrls = nil, nil
		webRtcSettings.UseLoopbackOnlyIceInterfaces = true
		webRtc := connect.NewWebRtcManager(ctx, &merge1SignalSender{sourceId: end.client.ClientId(), signals: signals}, webRtcSettings)
		defer webRtc.Close()
		signals.stateLock.Lock()
		signals.receivers[end.client.ClientId()] = webRtc
		signals.stateLock.Unlock()
		managerSettings := connect.DefaultStreamManagerSettings()
		transport := managerSettings.StreamBufferSettings.P2pTransportSettings
		transport.DataPlaneMode, transport.DataPlaneStats = mode, end.stats
		transport.EndToEndProbeInterval, transport.EndToEndProbeTimeout = 5*time.Millisecond, 100*time.Millisecond
		if i == 0 {
			transport.EndToEndProbeObserver = func(event connect.P2pStreamProbeEvent) {
				if event.Type == connect.P2pStreamProbeEventReadinessGranted {
					select {
					case ready <- struct{}{}:
					default:
					}
				}
			}
		}
		ends = append(ends, end)
		managers = append(managers, connect.NewStreamManager(ctx, end.client, webRtc, managerSettings))
		streamSettings = append(streamSettings, managerSettings.StreamBufferSettings)
	}
	peer, client := ends[0], ends[1]
	peerId, clientId := peer.client.ClientId(), client.client.ClientId()
	peer.client.ContractManager().AddNoContractPeer(clientId)
	client.client.ContractManager().AddNoContractPeer(peerId)
	thirdId := connect.NewId()
	client.client.ContractManager().AddNoContractPeer(thirdId)

	for _, sequence := range []*connect.StreamSequence{
		connect.NewStreamSequence(ctx, managers[1], &peerId, nil, streamId, streamSettings[1]),
		connect.NewStreamSequence(ctx, managers[0], nil, &clientId, streamId, streamSettings[0]),
	} {
		go sequence.Run()
		defer sequence.CloseAndWait()
	}
	select {
	case <-ready:
	case <-time.After(limits.StepTimeout):
		t.Fatalf("%s: the association never carried a probe", lane)
	}

	// the peer's client sends in its own name, and is acknowledged on the way back
	send := func(content string) {
		acked := make(chan error, 1)
		frame := connect.RequireToFrameWithDefaultProtocolVersion(&connectprotocol.SimpleMessage{Content: content})
		if !peer.client.SendWithTimeout(frame, clientId, func(err error) { acked <- err }, limits.StepTimeout) {
			connect.MessagePoolReturn(frame.MessageBytes)
			t.Fatalf("%s: the peer's own frame was not admitted", lane)
		}
		select {
		case err := <-acked:
			if err != nil {
				t.Fatalf("%s: the peer's own frame was not acknowledged: %v", lane, err)
			}
		case <-time.After(limits.StepTimeout):
			t.Fatalf("%s: the peer's own frame was not acknowledged", lane)
		}
		select {
		case arrived := <-client.arrived:
			if arrived != fmt.Sprintf("%s from %s", content, peerId) {
				t.Fatalf("%s: the client received %q", lane, arrived)
			}
		case <-time.After(limits.StepTimeout):
			t.Fatalf("%s: the peer's own frame never arrived", lane)
		}
	}
	send("before")
	writer := peer.client.RouteManager().OpenMultiRouteWriter(connect.StreamId(streamId))
	defer peer.client.RouteManager().CloseMultiRouteWriter(writer)
	for index, source := range []struct {
		name string
		id   connect.Id
	}{{name: "a third party", id: thirdId}, {name: "the platform", id: connect.ControlId}, {name: "the client itself", id: clientId}} {
		wire := merge1Pack(t, source.id, clientId, connect.NewId(), 0, false, &connectprotocol.SimpleMessage{Content: "forged"})
		if sent, err := writer.WriteDetailed(ctx, wire, limits.StepTimeout); err != nil || !sent {
			connect.MessagePoolReturn(wire)
			t.Fatalf("%s: write the frame that names %s: %v", lane, source.name, err)
		}
		// one rule refuses it, and the other never counts it
		want := connect.ClientReceiveStatsSnapshot{ForgedSourceDropCount: uint64(index + 1)}
		if peerSourceOnly {
			want = connect.ClientReceiveStatsSnapshot{P2pSourceDropCount: uint64(index + 1)}
		}
		if err := controlPlaneAwait(ctx, limits.StepTimeout, 5*time.Millisecond, func() (bool, error) {
			stats := client.client.ReceiveStats()
			return want.ForgedSourceDropCount+want.P2pSourceDropCount <= stats.ForgedSourceDropCount+stats.P2pSourceDropCount, nil
		}); err != nil {
			t.Errorf("%s: the frame that names %s was not refused: %v", lane, source.name, err)
		}
		if stats := client.client.ReceiveStats(); stats.ForgedSourceDropCount != want.ForgedSourceDropCount || stats.P2pSourceDropCount != want.P2pSourceDropCount {
			t.Errorf("%s: after the frame that names %s the client counts %d forged and %d by the opt-in, want %d and %d", lane, source.name,
				stats.ForgedSourceDropCount, stats.P2pSourceDropCount, want.ForgedSourceDropCount, want.P2pSourceDropCount)
		}
	}
	send("after")
	select {
	case arrived := <-client.arrived:
		t.Errorf("%s: the client also received %q", lane, arrived)
	default:
	}
	stats := client.stats.Snapshot()
	fast := stats.FastReceiveMessageCount
	legacy := stats.LegacyReceiveMessageCount
	if mode == connect.P2pDataPlaneModeFastOnly && fast == 0 || mode == connect.P2pDataPlaneModeLegacyOnly && (legacy == 0 || fast != 0) {
		t.Errorf("%s carried %d messages, and the other lane %d", lane, fast, legacy)
	}
}

// What becomes of a frame that waits, opened, for its delivery.
type merge1Delivery struct {
	name string
	// whether the receiver shows its listeners a verified peer's key
	expose bool
	// whether the waiting frame arrived unsealed
	plaintext bool
	// what happens to the peer's sessions while the frame waits, answering how many it reached
	change func(manager *connect.EncryptionSessionManager, peerId connect.Id) int
	// whether the frame is delivered, and with the peer's key
	delivered bool
	keyed     bool
	// whether the carrier loses the receiver's first pack, which the receiver has to send again
	loses bool
}

// One delivery as the receiver's listener saw it.
type merge1Arrival struct {
	sourceId connect.Id
	content  string
	key      []byte
	epoch    connect.Id
}

// The frame that waits is far longer than any other of the case, so the carrier tells it by its length.
const merge1WaitingByteCount = 4 * 1024

// Words enough of the frame that waits to know it by on the wire, where a sealed frame shows none of them.
var merge1WaitingWords = strings.Repeat("w", 32)

// Whether wire is a pack, which its sender sends again until it is acknowledged.
func merge1IsPack(wire []byte) bool {
	frame := &connectprotocol.TransferFrame{}
	return proto.Unmarshal(wire, frame) == nil && frame.GetPack() != nil
}

// Delivers one waiting frame of an admitted peer after the change delivery makes, and checks what its Peer carries.
// Answers how many packs the carrier lost on the way.
func checkMerge1Delivery(ctx context.Context, t testing.TB, limits *merge1Settings, delivery *merge1Delivery) (lost int) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	peerSettings, receiverSettings := merge1ClientSettings(), merge1ClientSettings()
	var peer, receiver *connect.Client
	for _, settings := range []*connect.ClientSettings{peerSettings, receiverSettings} {
		settings.EncryptionSettings.Mode = connect.EncryptionModeOpportunistic
		// the first send waits for the seal and is not itself plaintext
		settings.EncryptionSettings.OpportunisticEstablishHold = time.Minute
		settings.EncryptionSettings.EncryptionControlUseCompanion = false
		settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peerId connect.Id) func(context.Context) ([]byte, error) {
			return func(context.Context) ([]byte, error) {
				if peerId == peer.ClientId() {
					return peer.ClientKeyManager().PublicKey(), nil
				}
				return receiver.ClientKeyManager().PublicKey(), nil
			}
		}
	}
	receiverSettings.EncryptionSettings.ExposeVerifiedPeerClientKey = delivery.expose
	// a frame that waits for its delivery is not sent again
	peerSettings.SendBufferSettings.MinResendInterval, peerSettings.SendBufferSettings.MaxResendInterval = 2*time.Minute, 2*time.Minute
	peer = connect.NewClient(ctx, connect.NewId(), connect.NewNoContractClientOob(), peerSettings)
	defer peer.Close()
	receiver = connect.NewClient(ctx, connect.NewId(), connect.NewNoContractClientOob(), receiverSettings)
	defer receiver.Close()
	peerId, receiverId, thirdId := peer.ClientId(), receiver.ClientId(), connect.NewId()
	peer.ContractManager().AddNoContractPeer(receiverId)
	receiver.ContractManager().AddNoContractPeer(peerId)
	receiver.ContractManager().AddNoContractPeer(thirdId)

	// the listener stops at the first frame, and what follows waits
	first, resume := make(chan struct{}), make(chan struct{})
	arrivals := make(chan *merge1Arrival, 32)
	receiver.AddReceiveCallback(func(source connect.TransferPath, frames []*connectprotocol.Frame, from connect.Peer) {
		for _, content := range merge1Contents(frames) {
			arrival := &merge1Arrival{sourceId: source.SourceId, content: content}
			if key, ok := from.VerifiedClientPublicKey(); ok {
				arrival.key = key[:]
			}
			arrival.epoch, _ = from.SessionEpoch()
			arrivals <- arrival
			if content == "first" {
				close(first)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
		}
	})

	fromPeer, toReceiver := make(chan []byte), make(chan []byte)
	fromReceiver, toPeer := make(chan []byte), make(chan []byte)
	// each long frame the carrier passed on, and whether it could read it
	waiting := make(chan bool, 32)
	lostPacks := make(chan struct{}, 1)
	defer func() { lost = len(lostPacks) }()
	carry := func(from chan []byte, to chan []byte, destinationId connect.Id, passed chan bool, loses bool) {
		for {
			select {
			case wire := <-from:
				// what is meant for the platform goes nowhere here
				if path, err := connect.FilteredTransferPath(wire); err != nil || path.DestinationId != destinationId {
					connect.MessagePoolReturn(wire)
					continue
				}
				if loses && merge1IsPack(wire) {
					loses = false
					connect.MessagePoolReturn(wire)
					lostPacks <- struct{}{}
					continue
				}
				long, readable := merge1WaitingByteCount <= len(wire), bytes.Contains(wire, []byte(merge1WaitingWords))
				select {
				case to <- wire:
				case <-ctx.Done():
					connect.MessagePoolReturn(wire)
					return
				}
				if long && passed != nil {
					passed <- readable
				}
			case <-ctx.Done():
				return
			}
		}
	}
	go carry(fromPeer, toReceiver, receiverId, waiting, false)
	go carry(fromReceiver, toPeer, peerId, nil, delivery.loses)
	peer.RouteManager().UpdateTransport(connect.NewSendGatewayTransport(), []connect.Route{fromPeer})
	peer.RouteManager().UpdateTransport(connect.NewReceiveGatewayTransportWithType(connect.TransportTypeH1), []connect.Route{toPeer})
	receiver.RouteManager().UpdateTransport(connect.NewSendGatewayTransport(), []connect.Route{fromReceiver})
	receiver.RouteManager().UpdateTransport(connect.NewReceiveGatewayTransportWithType(connect.TransportTypeH1), []connect.Route{toReceiver})

	await := func(content string) *merge1Arrival {
		t.Helper()
		timeout := time.After(limits.StepTimeout)
		for {
			select {
			case arrival := <-arrivals:
				if arrival.content == content {
					return arrival
				}
			case <-timeout:
				t.Fatalf("%s: %q never arrived", delivery.name, content[:min(len(content), 16)])
			}
		}
	}
	send := func(content string) {
		t.Helper()
		frame := connect.RequireToFrameWithDefaultProtocolVersion(&connectprotocol.SimpleMessage{Content: content})
		if !peer.SendWithTimeout(frame, receiverId, func(error) {}, limits.StepTimeout) {
			connect.MessagePoolReturn(frame.MessageBytes)
			t.Fatalf("%s: the peer's frame was not admitted", delivery.name)
		}
	}
	write := func(wire []byte) {
		t.Helper()
		select {
		case toReceiver <- wire:
		case <-time.After(limits.StepTimeout):
			t.Fatalf("%s: the receiver read nothing", delivery.name)
		}
	}

	send("first")
	select {
	case <-first:
	case <-time.After(limits.StepTimeout):
		t.Fatalf("%s: the first sealed frame never arrived", delivery.name)
	}
	opened := await("first")
	peerKey := peer.ClientKeyManager().PublicKey()
	if delivery.expose && !bytes.Equal(opened.key, peerKey) || !delivery.expose && opened.key != nil {
		t.Errorf("%s: the first sealed frame carried the key %x", delivery.name, opened.key)
	}

	// the next frame passes the receive loop and waits behind the first. The third sender's frame follows it through
	// the same loop on a sequence of its own, so once that arrives the waiting one has been opened.
	content := strings.Repeat("w", 2*merge1WaitingByteCount)
	if delivery.plaintext {
		// on the paused sequence's own path but unsealed: a lane of its own, which waits on no session
		content = "unsealed " + content
		write(merge1Pack(t, peerId, receiverId, connect.NewId(), 0, true, &connectprotocol.SimpleMessage{Content: content}))
	} else {
		send(content)
		select {
		case readable := <-waiting:
			// so it is the session that opens it, whatever key its delivery then carries
			if readable {
				t.Errorf("%s: the waiting frame crossed unsealed", delivery.name)
			}
		case <-time.After(limits.StepTimeout):
			t.Fatalf("%s: the next frame was not sent", delivery.name)
		}
	}
	write(merge1Pack(t, thirdId, receiverId, connect.NewId(), 0, false, &connectprotocol.SimpleMessage{Content: "third"}))
	if !delivery.plaintext {
		third := await("third")
		if third.sourceId != thirdId || third.key != nil {
			t.Errorf("%s: the third sender's frame arrived as %+v", delivery.name, third)
		}
		select {
		case arrival := <-arrivals:
			t.Fatalf("%s: %d bytes from %s overtook the paused delivery", delivery.name, len(arrival.content), arrival.sourceId)
		default:
		}
	}
	dropped := receiver.ReceiveStats().ReceiveQueueDropCount
	if delivery.change != nil {
		if reached := delivery.change(receiver.EncryptionSessionManager(), peerId); reached == 0 {
			t.Fatalf("%s: the peer has no session to change", delivery.name)
		}
	}
	close(resume)

	if !delivery.delivered {
		if err := controlPlaneAwait(ctx, limits.StepTimeout, 5*time.Millisecond, func() (bool, error) {
			return dropped < receiver.ReceiveStats().ReceiveQueueDropCount, nil
		}); err != nil {
			t.Errorf("%s: the waiting frame was neither delivered nor dropped: %v", delivery.name, err)
		}
		select {
		case arrival := <-arrivals:
			t.Errorf("%s: the waiting frame was delivered with the key %x", delivery.name, arrival.key)
		default:
		}
		return
	}
	arrival := await(content)
	switch {
	case arrival.sourceId != peerId:
		t.Errorf("%s: the waiting frame arrived from %s", delivery.name, arrival.sourceId)
	case delivery.keyed && (!bytes.Equal(arrival.key, peerKey) || arrival.epoch != opened.epoch || arrival.epoch == (connect.Id{})):
		t.Errorf("%s: the waiting frame carried the key %x of epoch %s, want the first one's of epoch %s", delivery.name, arrival.key, arrival.epoch, opened.epoch)
	case !delivery.keyed && arrival.key != nil:
		t.Errorf("%s: the waiting frame still carried the key %x", delivery.name, arrival.key)
	}
	return lost
}
