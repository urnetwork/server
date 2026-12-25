//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MERGE-2 (QD-1522): a peer makes several attempts at one session, and their records reach the receiver late and out of
// order. The peer here speaks the handshake itself, so the test holds each record until its moment: a proof whose
// attempt was never answered, and an attempt older than the one in flight, before and after that one ends. Once it has
// ended the older one opens, and becomes the live epoch by its own proof alone.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
)

// The exporter each side of a session signs with its ClientKey, on the wire since the first release.
const (
	merge2ProofLabel     = "urnetwork-connect-identity-proof"
	merge2ProofByteCount = 32
)

// See the file's comment.
func TestE2eUserMerge2(t *testing.T) {
	stock := newUserVariantRun(t, "MERGE-2", "default")
	finish := closeMerge1(t, "MERGE-2")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	peer := newMerge2Peer(ctx, t)
	defer peer.receiver.Close()
	// a chaos run loses one of the receiver's first three answers on its way, which the receiver has to send again
	if stock.Chaos {
		peer.loses = 1 + int(stock.Seed%3)
	}
	// ids are ordered by their time, so the attempts are in the order made
	older := peer.attempt(t)
	current := peer.attempt(t)
	unanswered := connect.NewId()

	// a proof alone, of an attempt newer than both
	peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlIdentityProof, make([]byte, ed25519.SignatureSize), unanswered))
	peer.settle(ctx, t, "after the proof")
	if answers := peer.answers(unanswered); len(answers) != 0 {
		t.Errorf("the receiver answered a proof with no attempt: %d controls", len(answers))
	}
	if state := peer.state(); state != nil && (state.Establishing || state.Sealed) {
		t.Errorf("a proof with no attempt opened an epoch: %+v", *state)
	}

	// the current attempt is in flight, and the older one arrives
	peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlHandshake, current.hello, current.epochId))
	flight := peer.awaitAnswer(ctx, t, current.epochId, connectprotocol.EncryptedControlType_EncryptedControlHandshake)
	for range 2 {
		peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlHandshake, older.hello, older.epochId))
	}
	peer.settle(ctx, t, "after the older attempt")
	if answers := peer.answers(older.epochId); len(answers) != 0 {
		t.Errorf("the receiver answered an older attempt with the current one in flight: %d controls", len(answers))
	}

	// the current attempt still completes, and its proof seals the session
	peer.complete(ctx, t, current, flight)
	peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlIdentityProof, peer.prove(t, current), current.epochId))
	peer.awaitAnswer(ctx, t, current.epochId, connectprotocol.EncryptedControlType_EncryptedControlIdentityProof)
	peer.awaitSealed(ctx, t)
	live := peer.exporter(t, current.epochId)
	if own, err := current.exporter(); err != nil || !bytes.Equal(own, live) {
		t.Fatalf("the two ends of the session disagree: %v", err)
	}

	// no delayed proof replaces the live epoch
	for _, epochId := range []connect.Id{unanswered, older.epochId} {
		forged := make([]byte, ed25519.SignatureSize)
		rand.Read(forged)
		peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlIdentityProof, forged, epochId))
	}
	peer.settle(ctx, t, "after the delayed proofs")
	if answers := peer.answers(unanswered, older.epochId); len(answers) != 0 {
		t.Errorf("the receiver answered a delayed proof: %d controls", len(answers))
	}
	if !bytes.Equal(peer.exporter(t, current.epochId), live) {
		t.Error("a delayed proof changed the live epoch")
	}

	// with the current attempt ended, the older one opens, and the live epoch serves until it is proved
	peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlHandshake, older.hello, older.epochId))
	flight = peer.awaitAnswer(ctx, t, older.epochId, connectprotocol.EncryptedControlType_EncryptedControlHandshake)
	if !bytes.Equal(peer.exporter(t, current.epochId), live) {
		t.Error("an attempt with no proof replaced the live epoch")
	}
	if state := peer.state(); state == nil || !state.Sealed {
		t.Errorf("the receiver no longer holds a sealed session: %+v", state)
	}
	peer.complete(ctx, t, older, flight)
	peer.settle(ctx, t, "after the older attempt's handshake")
	if !bytes.Equal(peer.exporter(t, current.epochId), live) {
		t.Error("a handshake with no proof replaced the live epoch")
	}
	peer.send(ctx, t, peer.control(connectprotocol.EncryptedControlType_EncryptedControlIdentityProof, peer.prove(t, older), older.epochId))
	peer.awaitAnswer(ctx, t, older.epochId, connectprotocol.EncryptedControlType_EncryptedControlIdentityProof)
	peer.awaitLive(ctx, t, older)
	stock.AddFaults(peer.lostCount)
	finish()
	stock.Complete()
}

// One attempt of the peer at the session.
type merge2Attempt struct {
	epochId connect.Id
	hello   []byte
	conn    *tls.Conn
	wire    *merge2Wire
	done    chan error
}

// The session secret the peer's end of the attempt exports for the test.
func (self *merge2Attempt) exporter() ([]byte, error) {
	state := self.conn.ConnectionState()
	return state.ExportKeyingMaterial("merge-2", nil, 32)
}

// The peer's TLS transport: what it writes waits for the test, and what the test feeds it reads.
type merge2Wire struct {
	net.Conn
	writes    chan []byte
	reads     chan []byte
	rest      []byte
	closed    chan struct{}
	closeOnce sync.Once
}

// A wire whose writes never wait: a flight is a few records.
func newMerge2Wire() *merge2Wire {
	return &merge2Wire{writes: make(chan []byte, 8), reads: make(chan []byte, 64), closed: make(chan struct{})}
}

// Waits for what the test feeds it, and ends with the wire.
func (self *merge2Wire) Read(b []byte) (int, error) {
	if len(self.rest) == 0 {
		select {
		case self.rest = <-self.reads:
		case <-self.closed:
			return 0, io.EOF
		}
	}
	n := copy(b, self.rest)
	self.rest = self.rest[n:]
	return n, nil
}

// Keeps b for the test to send as a control, when it chooses.
func (self *merge2Wire) Write(b []byte) (int, error) {
	self.writes <- bytes.Clone(b)
	return len(b), nil
}

// Ends a waiting read.
func (self *merge2Wire) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}

// The test bounds each wait itself.
func (self *merge2Wire) SetDeadline(time.Time) error { return nil }

// A receiver, a real client, and the peer that attempts sessions with it over its own carrier.
type merge2Peer struct {
	limits *merge1Settings

	receiver  *connect.Client
	peerId    connect.Id
	key       ed25519.PrivateKey
	tlsConfig *tls.Config
	toPeer    chan []byte
	toClient  chan []byte
	settled   chan string

	sequenceId     connect.Id
	sequenceNumber uint64
	settles        int
	seen           map[string]bool
	controls       []*connectprotocol.EncryptedControl

	// which of the receiver's answers is lost, counted from 1, 0 for none
	loses     int
	lostCount int
	// the one lost, until it comes again: the peer takes nothing that the receiver sent after it before then
	lost *connectprotocol.Pack
}

// A receiver that knows the peer's ClientKey, with the two routes between them in the test's hands.
func newMerge2Peer(ctx context.Context, t testing.TB) *merge2Peer {
	t.Helper()
	publicKey, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	self := &merge2Peer{
		limits: defaultMerge1Settings(), peerId: connect.NewId(), key: key, sequenceId: connect.NewId(), seen: map[string]bool{},
		toPeer: make(chan []byte), toClient: make(chan []byte), settled: make(chan string, 16),
	}
	settings := merge1ClientSettings()
	settings.EncryptionSettings.Mode = connect.EncryptionModeOpportunistic
	settings.EncryptionSettings.TlsTimeout = 2 * time.Minute
	settings.EncryptionSettings.EncryptionControlUseCompanion = false
	settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(connect.Id) func(context.Context) ([]byte, error) {
		return func(context.Context) ([]byte, error) { return publicKey, nil }
	}
	self.receiver = connect.NewClient(ctx, connect.NewId(), connect.NewNoContractClientOob(), settings)
	self.receiver.ContractManager().AddNoContractPeer(self.peerId)
	self.receiver.RouteManager().UpdateTransport(connect.NewSendGatewayTransport(), []connect.Route{self.toPeer})
	self.receiver.RouteManager().UpdateTransport(connect.NewReceiveGatewayTransportWithType(connect.TransportTypeH1), []connect.Route{self.toClient})
	self.receiver.AddReceiveCallback(func(source connect.TransferPath, frames []*connectprotocol.Frame, _ connect.Peer) {
		for _, content := range merge1Contents(frames) {
			if source.SourceId == self.peerId {
				self.settled <- content
			}
		}
	})
	self.tlsConfig = self.receiver.EncryptionSessionManager().ClientTlsConfig()
	if self.tlsConfig == nil {
		t.Fatal("the receiver has no TLS config")
	}
	return self
}

// Starts an attempt whose ClientHello the test holds.
func (self *merge2Peer) attempt(t testing.TB) *merge2Attempt {
	t.Helper()
	wire := newMerge2Wire()
	attempt := &merge2Attempt{epochId: connect.NewId(), wire: wire, conn: tls.Client(wire, self.tlsConfig), done: make(chan error, 1)}
	go func() { attempt.done <- attempt.conn.Handshake() }()
	t.Cleanup(func() { wire.Close() })
	select {
	case attempt.hello = <-wire.writes:
	case err := <-attempt.done:
		t.Fatalf("the peer's attempt ended before its ClientHello: %v", err)
	case <-time.After(self.limits.StepTimeout):
		t.Fatal("the peer made no ClientHello")
	}
	return attempt
}

// Finishes the attempt from the receiver's flight, and sends the peer's own.
func (self *merge2Peer) complete(ctx context.Context, t testing.TB, attempt *merge2Attempt, flight []byte) {
	t.Helper()
	fed := 0
	feed := func() {
		answers := self.answers(attempt.epochId)
		for _, control := range answers[fed:] {
			if control.ControlType == connectprotocol.EncryptedControlType_EncryptedControlHandshake {
				attempt.wire.reads <- control.Payload
			}
		}
		fed = len(answers)
	}
	if len(flight) == 0 {
		t.Fatal("the receiver answered with an empty flight")
	}
	feed()
	for {
		select {
		case records := <-attempt.wire.writes:
			self.send(ctx, t, self.control(connectprotocol.EncryptedControlType_EncryptedControlHandshake, records, attempt.epochId))
			continue
		default:
		}
		select {
		case err := <-attempt.done:
			if err != nil {
				t.Fatalf("the attempt's handshake: %v", err)
			}
			for 0 < len(attempt.wire.writes) {
				self.send(ctx, t, self.control(connectprotocol.EncryptedControlType_EncryptedControlHandshake, <-attempt.wire.writes, attempt.epochId))
			}
			return
		case wire := <-self.toPeer:
			self.take(t, wire)
			feed()
		case records := <-attempt.wire.writes:
			self.send(ctx, t, self.control(connectprotocol.EncryptedControlType_EncryptedControlHandshake, records, attempt.epochId))
		case <-ctx.Done():
			t.Fatal("the attempt's handshake did not end")
		}
	}
}

// The peer's identity proof of a completed attempt.
func (self *merge2Peer) prove(t testing.TB, attempt *merge2Attempt) []byte {
	t.Helper()
	state := attempt.conn.ConnectionState()
	exporter, err := state.ExportKeyingMaterial(merge2ProofLabel, nil, merge2ProofByteCount)
	if err != nil {
		t.Fatal(err)
	}
	return ed25519.Sign(self.key, exporter)
}

// A record of the attempt epochId, from the side that starts sessions.
func (self *merge2Peer) control(controlType connectprotocol.EncryptedControlType, payload []byte, epochId connect.Id) *connectprotocol.EncryptedControl {
	return &connectprotocol.EncryptedControl{
		ControlType: controlType, Payload: payload, SessionRole: connectprotocol.SequenceRole_SequenceRoleClient, EpochId: epochId.Bytes(),
	}
}

// Sends one message as the peer, in order.
func (self *merge2Peer) send(ctx context.Context, t testing.TB, message proto.Message) {
	t.Helper()
	wire := merge1Pack(t, self.peerId, self.receiver.ClientId(), self.sequenceId, self.sequenceNumber, false, message)
	self.sequenceNumber++
	for {
		select {
		case self.toClient <- wire:
			return
		case answer := <-self.toPeer:
			// the receiver's own sends never wait for the peer's
			self.take(t, answer)
		case <-ctx.Done():
			t.Fatal("the receiver took no more records")
		}
	}
}

// Waits until the receiver has worked through all the peer sent before, and has answered what it answers at once.
func (self *merge2Peer) settle(ctx context.Context, t testing.TB, content string) {
	t.Helper()
	self.settles++
	self.send(ctx, t, &connectprotocol.SimpleMessage{Content: content})
	timeout := time.After(self.limits.StepTimeout)
	for {
		select {
		case wire := <-self.toPeer:
			self.take(t, wire)
		case delivered := <-self.settled:
			if delivered == content {
				return
			}
		case <-timeout:
			t.Fatalf("the receiver delivered nothing %s", content)
		}
	}
}

// Reads one frame of the receiver's, and keeps its controls once.
func (self *merge2Peer) take(t testing.TB, wire []byte) {
	t.Helper()
	defer connect.MessagePoolReturn(wire)
	path, err := connect.FilteredTransferPath(wire)
	if err != nil || path.DestinationId != self.peerId {
		return
	}
	frame := &connectprotocol.TransferFrame{}
	if err := proto.Unmarshal(wire, frame); err != nil {
		t.Fatal(err)
	}
	pack := frame.GetPack()
	if pack == nil || self.seen[string(pack.MessageId)] || self.losePack(pack) {
		return
	}
	self.seen[string(pack.MessageId)] = true
	for _, inner := range pack.Frames {
		if inner.MessageType != connectprotocol.MessageType_TransferEncryptedControl {
			continue
		}
		control := &connectprotocol.EncryptedControl{}
		if err := proto.Unmarshal(inner.MessageBytes, control); err != nil {
			t.Fatal(err)
		}
		self.controls = append(self.controls, control)
	}
}

// Whether pack does not reach the peer: it is the one lost on its way, or came before that one was sent again.
func (self *merge2Peer) losePack(pack *connectprotocol.Pack) bool {
	if self.lost != nil {
		if !bytes.Equal(pack.MessageId, self.lost.MessageId) {
			return bytes.Equal(pack.SequenceId, self.lost.SequenceId) && self.lost.SequenceNumber < pack.SequenceNumber
		}
		self.lost = nil
		self.lostCount++
		return false
	}
	if self.loses == 0 || !slices.ContainsFunc(pack.Frames, func(frame *connectprotocol.Frame) bool {
		return frame.MessageType == connectprotocol.MessageType_TransferEncryptedControl
	}) {
		return false
	}
	self.loses--
	if 0 < self.loses {
		return false
	}
	self.lost = pack
	return true
}

// The receiver's controls of epochIds, in order.
func (self *merge2Peer) answers(epochIds ...connect.Id) (answers []*connectprotocol.EncryptedControl) {
	for _, control := range self.controls {
		if slices.ContainsFunc(epochIds, func(epochId connect.Id) bool { return bytes.Equal(control.EpochId, epochId.Bytes()) }) {
			answers = append(answers, control)
		}
	}
	return answers
}

// Waits for the receiver's first control of the attempt with this type, and answers its payload.
func (self *merge2Peer) awaitAnswer(ctx context.Context, t testing.TB, epochId connect.Id, controlType connectprotocol.EncryptedControlType) []byte {
	t.Helper()
	timeout := time.After(self.limits.StepTimeout)
	for {
		for _, control := range self.answers(epochId) {
			if control.ControlType == controlType {
				return control.Payload
			}
		}
		select {
		case wire := <-self.toPeer:
			self.take(t, wire)
		case <-timeout:
			t.Fatalf("the receiver sent no %s of the attempt; its state is %+v", controlType, self.state())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// Waits until the receiver seals to the peer.
func (self *merge2Peer) awaitSealed(ctx context.Context, t testing.TB) {
	t.Helper()
	timeout := time.After(self.limits.StepTimeout)
	look := time.NewTicker(10 * time.Millisecond)
	defer look.Stop()
	for {
		if state := self.state(); state != nil && state.Sealed {
			return
		}
		select {
		case wire := <-self.toPeer:
			self.take(t, wire)
		case <-look.C:
		case <-timeout:
			t.Fatalf("the current attempt never sealed the session: %+v", self.state())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// Waits until the attempt's epoch is the receiver's live one, with the secret the peer's own end has.
func (self *merge2Peer) awaitLive(ctx context.Context, t testing.TB, attempt *merge2Attempt) {
	t.Helper()
	own, err := attempt.exporter()
	if err != nil {
		t.Fatal(err)
	}
	timeout := time.After(self.limits.StepTimeout)
	look := time.NewTicker(10 * time.Millisecond)
	defer look.Stop()
	for {
		live, err := self.receiver.SessionExporterForEpoch(self.peerId, attempt.epochId, "merge-2", nil, 32)
		if err == nil && bytes.Equal(live, own) {
			return
		}
		select {
		case wire := <-self.toPeer:
			self.take(t, wire)
		case <-look.C:
		case <-timeout:
			t.Fatalf("the proved attempt is not the receiver's live epoch: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// The receiver's view of the peer, nil before any session.
func (self *merge2Peer) state() *connect.PeerEncryptionState {
	for _, state := range self.receiver.EncryptionSessionManager().PeerEncryptionStates() {
		if state.PeerId == self.peerId {
			return state
		}
	}
	return nil
}

// The live session's secret at the receiver, which names its epoch.
func (self *merge2Peer) exporter(t testing.TB, epochId connect.Id) []byte {
	t.Helper()
	exporter, err := self.receiver.SessionExporterForEpoch(self.peerId, epochId, "merge-2", nil, 32)
	if err != nil {
		t.Errorf("the receiver's live epoch is not the current attempt's: %v", err)
	}
	return exporter
}
