package acceptance

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/userwireguard/v2026/tun/tuntest"
)

// A userspace OpenVPN client for exactly the profile the proxy hands out. It
// speaks the locked settings and nothing else: tls-crypt-v2, TLS 1.3 with
// X25519MLKEM768, key method 2 with tls-ekm, P_DATA_V2 with AES-256-GCM, a
// strict push, keepalives, and renegotiation started by the client, as a stock
// OpenVPN 2.6 client does. Its IP packets go to and from a gVisor netstack
// (openvpn.go), so it needs no root, no tun device and no route changes.

// openVPNClientSettings are the client's timers. The defaults are OpenVPN
// 2.6's (connect-timeout aside); tests shorten them.
type openVPNClientSettings struct {
	// how long the server has to answer the client's reset. A server that
	// does not hold the profile, an unknown or a revoked one, sends nothing.
	firstAnswerTimeout time.Duration
	// the reset to the push, and each renegotiation (hand-window)
	handshakeTimeout time.Duration
	// the first resend of a control message, doubling up to the maximum
	retransmitTimeout    time.Duration
	retransmitMaxTimeout time.Duration
	// how often the client renegotiates its keys (reneg-sec)
	renegotiateAfter time.Duration
	// how long the key a renegotiation replaced still decrypts (tran-window)
	keyTransition time.Duration
	// how long the client goes on sending with the old key after a
	// renegotiation, unless a packet under the new key shows the server
	// has it first
	keyPromotion time.Duration
	// the timer of the control channel's resends and of the keepalives
	maintenanceInterval time.Duration
}

func defaultOpenVPNClientSettings() openVPNClientSettings {
	return openVPNClientSettings{
		firstAnswerTimeout:   5 * time.Second,
		handshakeTimeout:     60 * time.Second,
		retransmitTimeout:    1 * time.Second,
		retransmitMaxTimeout: 8 * time.Second,
		renegotiateAfter:     time.Hour,
		keyTransition:        time.Minute,
		keyPromotion:         time.Second,
		maintenanceInterval:  100 * time.Millisecond,
	}
}

// The IV_PROTO bits the client announces (OpenVPN ssl.h): P_DATA_V2, the push
// sent without asking, the data keys from the keying material exporter, the
// pushed dns option, and the exit sent on the control channel.
const (
	openVPNIVProtoDataV2       = 1 << 1
	openVPNIVProtoRequestPush  = 1 << 2
	openVPNIVProtoTLSKeyExport = 1 << 3
	openVPNIVProtoDNSOption    = 1 << 6
	openVPNIVProtoCCExitNotify = 1 << 7
	openVPNIVProto             = openVPNIVProtoDataV2 | openVPNIVProtoRequestPush | openVPNIVProtoTLSKeyExport | openVPNIVProtoDNSOption | openVPNIVProtoCCExitNotify
)

// openVPNClientPeerInfo is the client's peer info: the protocol level it
// speaks, its one data cipher, and that it takes a pushed MTU.
func openVPNClientPeerInfo() string {
	return fmt.Sprintf("IV_VER=2.6.0\nIV_PROTO=%d\nIV_NCP=2\nIV_CIPHERS=%s\nIV_MTU=1500\n", openVPNIVProto, proxy.OpenVpnDataCipher)
}

// openVPNClientOptions is a tun client's options string, as OpenVPN 2.6
// writes it for the transport.
func openVPNClientOptions(transport string) string {
	proto := "UDPv4"
	if transport == proxy.OpenVpnTransportTcp {
		proto = "TCPv4_CLIENT"
	}
	return "V4,dev-type tun,link-mtu 1521,tun-mtu 1500,proto " + proto + ",keysize 256,key-method 2,tls-client"
}

var (
	errOpenVPNClosed         = errors.New("the client closed the session")
	errOpenVPNNotEstablished = errors.New("the session is not established")
	errOpenVPNSessionEnded   = errors.New("the session ended")
)

// openVPNRetryableError is an attempt's failure another attempt can get past:
// no answer yet from a server that does not hold the profile yet, or a link
// the server closed before its reset.
type openVPNRetryableError struct {
	err error
}

func (e *openVPNRetryableError) Error() string {
	return e.err.Error()
}

func (e *openVPNRetryableError) Unwrap() error {
	return e.err
}

func openVPNRetryable(err error) error {
	if err == nil {
		return nil
	}
	return &openVPNRetryableError{err: err}
}

// openVPNNetError drops a socket error's local and remote address: errors
// name the proxy host, as the WireGuard path's do, but never an address and
// port.
func openVPNNetError(err error) error {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	return err
}

// The kinds of link packets the outer trace counts: what the opcode says, and
// a data packet of a keepalive's size.
const (
	openVPNLinkUnknown = iota
	openVPNLinkControl
	openVPNLinkAck
	openVPNLinkData
	openVPNLinkPing
	openVPNLinkKinds
)

func openVPNLinkKind(packet []byte) int {
	if len(packet) == 0 {
		return openVPNLinkUnknown
	}
	switch openVPNOpcode(packet[0]) {
	case openVPNOpHardResetClientV2, openVPNOpHardResetClientV3, openVPNOpHardResetServerV2,
		openVPNOpControlV1, openVPNOpSoftResetV1, openVPNOpControlWkcV1:
		return openVPNLinkControl
	case openVPNOpAckV1:
		return openVPNLinkAck
	case openVPNOpDataV2:
		if len(packet) == openVPNPingPacketSize {
			return openVPNLinkPing
		}
		return openVPNLinkData
	}
	return openVPNLinkUnknown
}

func openVPNLinkKindName(kind int) string {
	switch kind {
	case openVPNLinkControl:
		return "control"
	case openVPNLinkAck:
		return "ack"
	case openVPNLinkData:
		return "data"
	case openVPNLinkPing:
		return "ping"
	default:
		return "unknown"
	}
}

const openVPNLinkEventCount = 16

type openVPNLinkEvent struct {
	sequence uint64
	nanos    int64
	bytes    int
	kind     uint8
	inbound  bool
}

// openVPNLinkStats is the encrypted link below the client's netstack, as
// WireGuard's outer trace keeps its UDP bind: aggregate packet, byte and error
// counts by envelope kind and a bounded ring of recent envelopes. It keeps no
// endpoint, key or payload.
type openVPNLinkStats struct {
	sendAttemptPackets uint64
	sendAttemptBytes   uint64
	sendPackets        uint64
	sendBytes          uint64
	sendErrors         uint64
	resends            uint64
	receivePackets     uint64
	receiveBytes       uint64
	receiveErrors      uint64
	// inbound packets that did not authenticate, were replays, or named
	// another session, key or peer
	rejected         uint64
	lastSendNanos    int64
	lastReceiveNanos int64
	// the last receive error, without addresses
	lastReceiveError string
	sendKinds        [openVPNLinkKinds]uint64
	receiveKinds     [openVPNLinkKinds]uint64
	eventSequence    uint64
	recentEvents     [openVPNLinkEventCount]openVPNLinkEvent
}

// openVPNLink is the client's UDP socket or TCP connection to the proxy host,
// with OpenVPN's 16 bit length framing on TCP.
type openVPNLink struct {
	transport string
	conn      net.Conn
	writeLock sync.Mutex
	statsLock sync.Mutex
	stats     openVPNLinkStats
}

const (
	openVPNLinkDialTimeout  = 30 * time.Second
	openVPNLinkWriteTimeout = 30 * time.Second
	// consecutive UDP read errors before the link counts as closed
	openVPNLinkMaxReadErrors = 100
)

func dialOpenVPNLink(ctx context.Context, profile *openVPNProfile) (*openVPNLink, error) {
	network := "udp4"
	if profile.transport == proxy.OpenVpnTransportTcp {
		network = "tcp4"
	}
	dialCtx, cancel := context.WithTimeout(ctx, openVPNLinkDialTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(dialCtx, network, net.JoinHostPort(profile.serverName, strconv.Itoa(profile.port)))
	if err != nil {
		return nil, openVPNRetryable(fmt.Errorf("dial the %s endpoint: %w", profile.label(), openVPNNetError(err)))
	}
	return &openVPNLink{transport: profile.transport, conn: conn}, nil
}

func (l *openVPNLink) send(packet []byte) error {
	var err error
	if l.transport == proxy.OpenVpnTransportTcp {
		if 0xffff < len(packet) {
			err = errors.New("openvpn packet too large for a tcp frame")
		} else {
			frame := make([]byte, 2+len(packet))
			binary.BigEndian.PutUint16(frame[0:2], uint16(len(packet)))
			copy(frame[2:], packet)
			l.writeLock.Lock()
			_ = l.conn.SetWriteDeadline(time.Now().Add(openVPNLinkWriteTimeout))
			_, err = l.conn.Write(frame)
			l.writeLock.Unlock()
		}
	} else {
		_, err = l.conn.Write(packet)
	}
	l.recordSend(packet, err)
	if err != nil {
		return openVPNNetError(err)
	}
	return nil
}

// receive reads the next packet into buffer. On UDP a read error other than a
// closed socket, such as a refusal an ICMP message reports, is counted and the
// read goes on, as OpenVPN goes on: the keepalives decide whether the server
// is gone.
func (l *openVPNLink) receive(buffer []byte) ([]byte, error) {
	consecutiveErrors := 0
	for {
		var packet []byte
		var err error
		if l.transport == proxy.OpenVpnTransportTcp {
			packet, err = l.receiveFrame(buffer)
		} else {
			var n int
			n, err = l.conn.Read(buffer)
			packet = buffer[:n]
		}
		if err == nil {
			l.recordReceive(packet)
			return packet, nil
		}
		err = openVPNNetError(err)
		l.recordReceiveError(err)
		consecutiveErrors++
		if l.transport == proxy.OpenVpnTransportTcp || errors.Is(err, net.ErrClosed) || openVPNLinkMaxReadErrors <= consecutiveErrors {
			return nil, err
		}
	}
}

func (l *openVPNLink) receiveFrame(buffer []byte) ([]byte, error) {
	if _, err := io.ReadFull(l.conn, buffer[:2]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(buffer[:2]))
	if n == 0 || len(buffer) < n {
		return nil, errors.New("openvpn tcp frame size invalid")
	}
	if _, err := io.ReadFull(l.conn, buffer[:n]); err != nil {
		return nil, err
	}
	return buffer[:n], nil
}

func (l *openVPNLink) close() {
	if l.conn != nil {
		_ = l.conn.Close()
	}
}

func (l *openVPNLink) recordSend(packet []byte, err error) {
	now := time.Now().UnixNano()
	kind := openVPNLinkKind(packet)
	l.statsLock.Lock()
	defer l.statsLock.Unlock()
	l.stats.sendAttemptPackets++
	l.stats.sendAttemptBytes += uint64(len(packet))
	if err != nil {
		l.stats.sendErrors++
		return
	}
	l.stats.sendPackets++
	l.stats.sendBytes += uint64(len(packet))
	l.stats.sendKinds[kind]++
	l.stats.lastSendNanos = now
	l.recordEventLocked(openVPNLinkEvent{nanos: now, bytes: len(packet), kind: uint8(kind)})
}

func (l *openVPNLink) recordReceive(packet []byte) {
	now := time.Now().UnixNano()
	kind := openVPNLinkKind(packet)
	l.statsLock.Lock()
	defer l.statsLock.Unlock()
	l.stats.receivePackets++
	l.stats.receiveBytes += uint64(len(packet))
	l.stats.receiveKinds[kind]++
	l.stats.lastReceiveNanos = now
	l.recordEventLocked(openVPNLinkEvent{nanos: now, bytes: len(packet), kind: uint8(kind), inbound: true})
}

func (l *openVPNLink) recordReceiveError(err error) {
	l.statsLock.Lock()
	defer l.statsLock.Unlock()
	l.stats.receiveErrors++
	l.stats.lastReceiveError = cleanField(err.Error())
}

// recordEventLocked keeps the envelope's kind, size and time in a fixed ring,
// so a long soak cannot grow it.
func (l *openVPNLink) recordEventLocked(event openVPNLinkEvent) {
	l.stats.eventSequence++
	event.sequence = l.stats.eventSequence
	l.stats.recentEvents[(event.sequence-1)%uint64(len(l.stats.recentEvents))] = event
}

func (l *openVPNLink) reject() {
	l.statsLock.Lock()
	defer l.statsLock.Unlock()
	l.stats.rejected++
}

func (l *openVPNLink) countResend() {
	l.statsLock.Lock()
	defer l.statsLock.Unlock()
	l.stats.resends++
}

func (l *openVPNLink) snapshot() openVPNLinkStats {
	l.statsLock.Lock()
	defer l.statsLock.Unlock()
	return l.stats
}

// receiveErrorSuffix names the link's last receive error for an attempt the
// server did not answer: a refused UDP port shows there.
func (l *openVPNLink) receiveErrorSuffix() string {
	stats := l.snapshot()
	if stats.lastReceiveError == "" {
		return ""
	}
	return fmt.Sprintf(" (the link's last receive error: %s)", stats.lastReceiveError)
}

// openVPNLinkStatsDelta formats the link's activity between two snapshots.
func openVPNLinkStatsDelta(before, after openVPNLinkStats, now time.Time) string {
	lastAge := func(nanos int64) string {
		if nanos == 0 {
			return "none"
		}
		return now.Sub(time.Unix(0, nanos)).Round(time.Millisecond).String() + " ago"
	}
	kinds := func(before, after [openVPNLinkKinds]uint64) string {
		return fmt.Sprintf(
			"%d/%d/%d/%d/%d(control/ack/data/ping/unknown)",
			after[openVPNLinkControl]-before[openVPNLinkControl],
			after[openVPNLinkAck]-before[openVPNLinkAck],
			after[openVPNLinkData]-before[openVPNLinkData],
			after[openVPNLinkPing]-before[openVPNLinkPing],
			after[openVPNLinkUnknown]-before[openVPNLinkUnknown],
		)
	}
	return fmt.Sprintf(
		"out{attempt=%d/%dB sent=%d/%dB errors=%d resends=%d types=%s last=%s} in{packets=%d bytes=%d errors=%d rejected=%d types=%s last=%s} recent=[%s]",
		after.sendAttemptPackets-before.sendAttemptPackets,
		after.sendAttemptBytes-before.sendAttemptBytes,
		after.sendPackets-before.sendPackets,
		after.sendBytes-before.sendBytes,
		after.sendErrors-before.sendErrors,
		after.resends-before.resends,
		kinds(before.sendKinds, after.sendKinds),
		lastAge(after.lastSendNanos),
		after.receivePackets-before.receivePackets,
		after.receiveBytes-before.receiveBytes,
		after.receiveErrors-before.receiveErrors,
		after.rejected-before.rejected,
		kinds(before.receiveKinds, after.receiveKinds),
		lastAge(after.lastReceiveNanos),
		formatOpenVPNLinkEvents(before, after),
	)
}

func formatOpenVPNLinkEvents(before, after openVPNLinkStats) string {
	var events []openVPNLinkEvent
	for _, event := range after.recentEvents {
		if before.eventSequence < event.sequence && event.sequence <= after.eventSequence {
			events = append(events, event)
		}
	}
	if len(events) == 0 {
		return "none"
	}
	// the ring holds at most one lap; order it by sequence
	for i := 1; i < len(events); i++ {
		for j := i; 0 < j && events[j].sequence < events[j-1].sequence; j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
	start := time.Unix(0, events[0].nanos)
	parts := make([]string, 0, len(events))
	for _, event := range events {
		direction := "out"
		if event.inbound {
			direction = "in"
		}
		parts = append(parts, fmt.Sprintf(
			"+%s:%s:%s/%dB",
			time.Unix(0, event.nanos).Sub(start).Round(time.Millisecond),
			direction,
			openVPNLinkKindName(int(event.kind)),
			event.bytes,
		))
	}
	return strings.Join(parts, ",")
}

// openVPNControlConn carries one key's TLS session over the control channel:
// Read returns the server's control messages in order, and Write sends TLS
// bytes as control messages.
type openVPNControlConn struct {
	session *openVPNSession
	key     *openVPNKeyState
	lock    sync.Mutex
	cond    *sync.Cond
	inbound []byte
	closed  bool
}

func newOpenVPNControlConn(session *openVPNSession, key *openVPNKeyState) *openVPNControlConn {
	c := &openVPNControlConn{session: session, key: key}
	c.cond = sync.NewCond(&c.lock)
	return c
}

func (c *openVPNControlConn) deliver(payload []byte) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.closed {
		return
	}
	c.inbound = append(c.inbound, payload...)
	c.cond.Broadcast()
}

func (c *openVPNControlConn) Read(b []byte) (int, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	for len(c.inbound) == 0 && !c.closed {
		c.cond.Wait()
	}
	if len(c.inbound) == 0 {
		return 0, io.EOF
	}
	n := copy(b, c.inbound)
	c.inbound = c.inbound[n:]
	return n, nil
}

func (c *openVPNControlConn) Write(b []byte) (int, error) {
	if err := c.session.writeControl(c.key, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *openVPNControlConn) Close() error {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.closed = true
	c.cond.Broadcast()
	return nil
}

func (c *openVPNControlConn) LocalAddr() net.Addr              { return openVPNControlAddr{} }
func (c *openVPNControlConn) RemoteAddr() net.Addr             { return openVPNControlAddr{} }
func (c *openVPNControlConn) SetDeadline(time.Time) error      { return nil }
func (c *openVPNControlConn) SetReadDeadline(time.Time) error  { return nil }
func (c *openVPNControlConn) SetWriteDeadline(time.Time) error { return nil }

type openVPNControlAddr struct{}

func (openVPNControlAddr) Network() string { return "openvpn" }
func (openVPNControlAddr) String() string  { return "openvpn-control" }

// A control message waiting for its ack.
type openVPNOutMessage struct {
	opcode    byte
	messageID uint32
	payload   []byte
	sent      bool
	nextTry   time.Time
	timeout   time.Duration
	// acks of later messages since the last send; three resend it at once
	laterAcks int
}

// The reliability layer of one key id (OpenVPN reliable.c).
type openVPNReliable struct {
	nextSendID uint32
	// unacked messages in message id order, sent or not
	out           []*openVPNOutMessage
	nextReceiveID uint32
	received      map[uint32]*openVPNControlMessage
	// ids to ack, oldest first
	pendingAcks []uint32
}

func (r *openVPNReliable) queue(opcode byte, payload []byte) {
	r.out = append(r.out, &openVPNOutMessage{opcode: opcode, messageID: r.nextSendID, payload: payload})
	r.nextSendID++
}

func (r *openVPNReliable) ack(messageID uint32) {
	for i, m := range r.out {
		if m.messageID == messageID {
			r.out = append(r.out[:i], r.out[i+1:]...)
			for _, earlier := range r.out[:i] {
				if earlier.sent {
					earlier.laterAcks++
				}
			}
			return
		}
	}
}

func (r *openVPNReliable) addPendingAck(messageID uint32) {
	for _, id := range r.pendingAcks {
		if id == messageID {
			return
		}
	}
	r.pendingAcks = append(r.pendingAcks, messageID)
}

func (r *openVPNReliable) takeAcks(limit int) []uint32 {
	n := min(limit, len(r.pendingAcks))
	acks := append([]uint32(nil), r.pendingAcks[:n]...)
	r.pendingAcks = r.pendingAcks[n:]
	return acks
}

// receive takes a message and returns the messages now in order, oldest
// first. Every message within the window is acked, a duplicate too, so the
// server stops resending it; one beyond it is dropped unacked.
func (r *openVPNReliable) receive(m *openVPNControlMessage) []*openVPNControlMessage {
	if r.nextReceiveID+openVPNReceiveWindow <= m.messageID {
		return nil
	}
	r.addPendingAck(m.messageID)
	if m.messageID < r.nextReceiveID {
		return nil
	}
	if r.received == nil {
		r.received = map[uint32]*openVPNControlMessage{}
	}
	r.received[m.messageID] = m
	var ordered []*openVPNControlMessage
	for {
		next, ok := r.received[r.nextReceiveID]
		if !ok {
			return ordered
		}
		delete(r.received, r.nextReceiveID)
		ordered = append(ordered, next)
		r.nextReceiveID++
	}
}

// openVPNKeyState is the control state of one key id.
type openVPNKeyState struct {
	keyID    byte
	reliable openVPNReliable
	control  *openVPNControlConn
	created  time.Time
	// closed when the server's reset of the key, its message 0, arrives
	peerReset     chan struct{}
	peerResetSeen bool
	// the key's TLS session once its key method exchange is done
	tls *tls.Conn
}

// openVPNDataKeys are the data channel keys in use: the primary encrypts and
// decrypts; a renegotiated key decrypts as next until it is promoted; the key
// a renegotiation replaced decrypts as previous until its transition ends.
type openVPNDataKeys struct {
	peerID  uint32
	primary *openVPNDataKey
	next    *openVPNDataKey
	// when next may be promoted without a packet under it; zero until the
	// server's key method for it has arrived
	nextSince     time.Time
	previous      *openVPNDataKey
	previousUntil time.Time
}

func (k *openVPNDataKeys) forKeyID(keyID byte) *openVPNDataKey {
	for _, key := range []*openVPNDataKey{k.primary, k.next, k.previous} {
		if key != nil && key.keyID == keyID {
			return key
		}
	}
	return nil
}

// openVPNSession is one session with the proxy host's OpenVPN bridge.
type openVPNSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	settings  openVPNClientSettings
	profile   *openVPNProfile
	link      *openVPNLink
	tlsCrypt  *openVPNTLSCrypt
	sessionID openVPNSessionID
	netTime   uint32
	// the packets to and from the netstack (newWireGuardStack)
	tun *tuntest.ChannelTUN

	lock              sync.Mutex
	serverSessionID   openVPNSessionID
	serverKnown       bool
	controlPacketID   uint32
	controlReplay     openVPNReplayWindow
	keys              map[byte]*openVPNKeyState
	latestKeyID       byte
	push              *openVPNPush
	tlsState          tls.ConnectionState
	established       bool
	renegotiating     bool
	nextRenegotiation time.Time
	renegotiations    int
	endErr            error

	dataKeys          atomic.Pointer[openVPNDataKeys]
	lastDataSendNanos atomic.Int64
	lastReceiveNanos  atomic.Int64
	ipReady           atomic.Bool
	ended             chan struct{}
	endOnce           sync.Once
	closeOnce         sync.Once
}

func newOpenVPNSession(ctx context.Context, profile *openVPNProfile, settings openVPNClientSettings, link *openVPNLink) (*openVPNSession, error) {
	tlsCrypt, err := newOpenVPNClientTLSCrypt(profile.kc)
	if err != nil {
		return nil, err
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	return &openVPNSession{
		ctx:       sessionCtx,
		cancel:    cancel,
		settings:  settings,
		profile:   profile,
		link:      link,
		tlsCrypt:  tlsCrypt,
		sessionID: newOpenVPNSessionID(),
		netTime:   uint32(time.Now().Unix()),
		tun:       tuntest.NewChannelTUN(),
		keys:      map[byte]*openVPNKeyState{},
		ended:     make(chan struct{}),
	}, nil
}

// dialOpenVPN makes one session attempt: the reset, TLS 1.3, key method 2 and
// the push, all by the deadline. It returns the established session, or why
// the attempt failed; an openVPNRetryableError may pass on another attempt.
func dialOpenVPN(ctx context.Context, profile *openVPNProfile, settings openVPNClientSettings, deadline time.Time) (*openVPNSession, error) {
	link, err := dialOpenVPNLink(ctx, profile)
	if err != nil {
		return nil, err
	}
	s, err := newOpenVPNSession(ctx, profile, settings, link)
	if err != nil {
		link.close()
		return nil, err
	}
	go s.readLoop()
	go s.maintain()
	if err := s.handshake(deadline); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *openVPNSession) newKeyLocked(keyID byte, now time.Time) *openVPNKeyState {
	key := &openVPNKeyState{keyID: keyID, created: now, peerReset: make(chan struct{})}
	key.control = newOpenVPNControlConn(s, key)
	s.keys[keyID] = key
	return key
}

// handshake starts key 0 with the client's hard reset, which carries WKc, the
// tls-crypt-v2 key the server unwraps to learn the profile; then TLS, key
// method 2 and the push.
func (s *openVPNSession) handshake(deadline time.Time) error {
	label := s.profile.label()
	ctx, cancel := context.WithDeadline(s.ctx, deadline)
	defer cancel()
	now := time.Now()
	s.lock.Lock()
	key := s.newKeyLocked(0, now)
	key.reliable.queue(openVPNOpHardResetClientV3, nil)
	s.flushLocked(now)
	s.lock.Unlock()

	answer := time.NewTimer(s.settings.firstAnswerTimeout)
	defer answer.Stop()
	select {
	case <-key.peerReset:
	case <-answer.C:
		return openVPNRetryable(fmt.Errorf(
			"no answer from the %s server within %s: it does not hold this profile yet, holds it no more, or the port is blocked%s",
			label,
			s.settings.firstAnswerTimeout,
			s.link.receiveErrorSuffix(),
		))
	case <-s.ended:
		return openVPNRetryable(s.endError())
	case <-ctx.Done():
		return openVPNRetryable(fmt.Errorf("no answer from the %s server: %w", label, ctx.Err()))
	}

	// the deadline ends the TLS session's reads, so no step below outlives it
	stop := context.AfterFunc(ctx, func() { key.control.Close() })
	tlsConn, reader, dataKey, err := s.negotiateKey(ctx, key)
	if err != nil {
		stop()
		return err
	}
	// the push follows the server's key method unasked (IV_PROTO request push)
	var push *openVPNPush
	for push == nil {
		message, err := reader.next()
		if err != nil {
			stop()
			if ctx.Err() != nil {
				return fmt.Errorf("the %s server sent no push within the handshake: %w", label, ctx.Err())
			}
			return fmt.Errorf("read the %s push: %w", label, err)
		}
		if ended := openVPNServerEnded(message); ended != "" {
			stop()
			return fmt.Errorf("the %s server refused the session: %s", label, ended)
		}
		if !strings.HasPrefix(message, "PUSH_REPLY,") {
			stop()
			return fmt.Errorf("the %s server sent %s before its push", label, openVPNMessageName(message))
		}
		if push, err = parseOpenVPNPush(message); err != nil {
			stop()
			return fmt.Errorf("%s push: %w", label, err)
		}
	}
	if !stop() {
		return fmt.Errorf("the %s handshake: %w", label, context.DeadlineExceeded)
	}

	now = time.Now()
	s.lock.Lock()
	if s.endErr != nil {
		err := s.endErr
		s.lock.Unlock()
		return err
	}
	s.push = push
	s.tlsState = tlsConn.ConnectionState()
	key.tls = tlsConn
	s.established = true
	s.nextRenegotiation = now.Add(s.settings.renegotiateAfter)
	s.lastDataSendNanos.Store(now.UnixNano())
	s.lastReceiveNanos.Store(now.UnixNano())
	s.dataKeys.Store(&openVPNDataKeys{peerID: push.peerID, primary: dataKey})
	s.lock.Unlock()
	go s.readControlStrings(reader)
	return nil
}

// negotiateKey runs one key's TLS session once the server has reset the key:
// the handshake, the key's data channel keys from the keying material
// exporter, and the key method exchange.
func (s *openVPNSession) negotiateKey(ctx context.Context, key *openVPNKeyState) (*tls.Conn, *openVPNControlReader, *openVPNDataKey, error) {
	label := s.profile.label()
	tlsConn := tls.Client(key.control, s.tlsConfig())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return nil, nil, nil, fmt.Errorf("%s TLS handshake: %w", label, err)
	}
	state := tlsConn.ConnectionState()
	if err := checkOpenVPNTLSState(state); err != nil {
		return nil, nil, nil, fmt.Errorf("%s TLS handshake: %w", label, err)
	}
	material, err := state.ExportKeyingMaterial(openVPNEKMLabel, nil, openVPNKeyMaterialSize)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s keying material: %w", label, err)
	}
	dataKey, err := newOpenVPNDataKey(key.keyID, material, time.Now())
	clear(material)
	if err != nil {
		return nil, nil, nil, err
	}
	if key.keyID != 0 {
		// The server sends with a renegotiated key as soon as it has written
		// its key method, so the key decrypts from here on.
		s.stageDataKey(dataKey)
	}
	if _, err := tlsConn.Write(openVPNClientKeyMethod(openVPNClientOptions(s.profile.transport), openVPNClientPeerInfo())); err != nil {
		return nil, nil, nil, fmt.Errorf("%s key method: %w", label, err)
	}
	reader := &openVPNControlReader{r: tlsConn}
	options, err := reader.serverKeyMethod()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s key method: %w", label, err)
	}
	if err := checkOpenVPNServerOptions(options); err != nil {
		return nil, nil, nil, fmt.Errorf("%s key method: %w", label, err)
	}
	return tlsConn, reader, dataKey, nil
}

// tlsConfig is the profile's TLS: 1.3 only, the profile's CA and client
// certificate, the server named urnetwork-openvpn in its name and common name
// (verify-x509-name, remote-cert-tls), and X25519MLKEM768 offered first.
func (s *openVPNSession) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		RootCAs:                s.profile.caPool,
		Certificates:           []tls.Certificate{s.profile.certificate},
		ServerName:             proxy.OpenVpnServerName,
		CurvePreferences:       []tls.CurveID{tls.X25519MLKEM768, tls.X25519},
		SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || state.PeerCertificates[0].Subject.CommonName != proxy.OpenVpnServerName {
				return fmt.Errorf("the server certificate's common name is not %s", proxy.OpenVpnServerName)
			}
			return nil
		},
	}
}

// checkOpenVPNTLSState holds a finished handshake to the locked profile: TLS
// 1.3, and X25519MLKEM768, which the server takes first from a client that
// offers it, as this one does.
func checkOpenVPNTLSState(state tls.ConnectionState) error {
	if state.Version != tls.VersionTLS13 {
		return fmt.Errorf("negotiated %s, not TLS 1.3", tls.VersionName(state.Version))
	}
	if state.CurveID != tls.X25519MLKEM768 {
		return fmt.Errorf("the key exchange was %s although the client offered %s first", state.CurveID, tls.X25519MLKEM768)
	}
	return nil
}

// renegotiate starts the next key with a soft reset, as a stock client does
// every reneg-sec; the server never starts one. A renegotiation that fails
// ends the session.
func (s *openVPNSession) renegotiate() {
	ctx, cancel := context.WithTimeout(s.ctx, s.settings.handshakeTimeout)
	defer cancel()
	now := time.Now()
	s.lock.Lock()
	keyID := openVPNNextKeyID(s.latestKeyID)
	if old := s.keys[keyID]; old != nil {
		// the key of this id from seven renegotiations ago
		old.control.Close()
		delete(s.keys, keyID)
	}
	key := s.newKeyLocked(keyID, now)
	s.latestKeyID = keyID
	key.reliable.queue(openVPNOpSoftResetV1, nil)
	s.flushLocked(now)
	s.lock.Unlock()

	err := s.renegotiateKey(ctx, key)
	s.lock.Lock()
	s.renegotiating = false
	if err == nil {
		s.renegotiations++
		s.nextRenegotiation = time.Now().Add(s.settings.renegotiateAfter)
	}
	s.lock.Unlock()
	if err != nil && s.ctx.Err() == nil {
		s.end(fmt.Errorf("renegotiation of key %d: %w", keyID, err))
	}
}

func (s *openVPNSession) renegotiateKey(ctx context.Context, key *openVPNKeyState) error {
	select {
	case <-key.peerReset:
	case <-s.ended:
		return s.endError()
	case <-ctx.Done():
		return fmt.Errorf("no answer to the soft reset: %w", ctx.Err())
	}
	stop := context.AfterFunc(ctx, func() { key.control.Close() })
	tlsConn, reader, dataKey, err := s.negotiateKey(ctx, key)
	if !stop() && err == nil {
		err = context.DeadlineExceeded
	}
	if err != nil {
		return err
	}
	now := time.Now()
	s.lock.Lock()
	key.tls = tlsConn
	if keys := s.dataKeys.Load(); keys != nil && keys.next == dataKey {
		// the server's key method came: the key may be promoted
		staged := *keys
		staged.nextSince = now
		s.dataKeys.Store(&staged)
	}
	s.lock.Unlock()
	go s.readControlStrings(reader)
	return nil
}

// stageDataKey lets a renegotiated key decrypt before it encrypts.
func (s *openVPNSession) stageDataKey(dataKey *openVPNDataKey) {
	s.lock.Lock()
	defer s.lock.Unlock()
	keys := s.dataKeys.Load()
	if keys == nil {
		return
	}
	staged := *keys
	staged.next = dataKey
	staged.nextSince = time.Time{}
	s.dataKeys.Store(&staged)
}

// promoteLocked makes the renegotiated key the one that encrypts. The key it
// replaces decrypts for keyTransition more; every finished key before that goes,
// so a key id is free again by the time the ids wrap.
func (s *openVPNSession) promoteLocked(dataKey *openVPNDataKey, now time.Time) {
	keys := s.dataKeys.Load()
	if keys == nil || keys.next != dataKey {
		return
	}
	s.dataKeys.Store(&openVPNDataKeys{
		peerID:        keys.peerID,
		primary:       dataKey,
		previous:      keys.primary,
		previousUntil: now.Add(s.settings.keyTransition),
	})
	for keyID, key := range s.keys {
		if keyID == dataKey.keyID || keyID == keys.primary.keyID || keyID == s.latestKeyID || key.tls == nil {
			continue
		}
		key.control.Close()
		delete(s.keys, keyID)
	}
}

// readControlStrings reads a key's control strings once its exchange is done.
// The server ends a session with AUTH_FAILED, HALT or RESTART; the client
// never asks for anything else, and anything else changes nothing.
func (s *openVPNSession) readControlStrings(reader *openVPNControlReader) {
	for {
		message, err := reader.next()
		if err != nil {
			// a key retired, or the session ended
			return
		}
		if ended := openVPNServerEnded(message); ended != "" {
			s.end(fmt.Errorf("the server ended the session: %s", ended))
			return
		}
	}
}

// openVPNServerEnded returns a control string by which the server ends the
// session, bounded for diagnostics, or "" for any other string. Its reasons
// are the bridge's own fixed words, such as "AUTH_FAILED,this profile was
// revoked".
func openVPNServerEnded(message string) string {
	for _, prefix := range []string{"AUTH_FAILED", "HALT", "RESTART"} {
		if message == prefix || strings.HasPrefix(message, prefix+",") {
			return cleanFieldWithLimit(strings.Map(func(r rune) rune {
				if r < ' ' || r == 0x7f {
					return ' '
				}
				return r
			}, message), 200)
		}
	}
	return ""
}

// openVPNMessageName names a control string by its first word, bounded.
func openVPNMessageName(message string) string {
	name, _, _ := strings.Cut(message, ",")
	var b strings.Builder
	for _, r := range name {
		if b.Len() == 32 {
			break
		}
		if r == '_' || r == '-' || ('A' <= r && r <= 'Z') || ('a' <= r && r <= 'z') || ('0' <= r && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('?')
		}
	}
	if b.Len() == 0 {
		return "an empty control message"
	}
	return b.String()
}

// writeControl queues TLS bytes as control messages of the key and sends what
// its window allows.
func (s *openVPNSession) writeControl(key *openVPNKeyState, b []byte) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.endErr != nil || s.keys[key.keyID] != key {
		return errOpenVPNSessionEnded
	}
	for 0 < len(b) {
		n := min(len(b), openVPNControlMaxPayload)
		key.reliable.queue(openVPNOpControlV1, bytes.Clone(b[:n]))
		b = b[n:]
	}
	s.flushLocked(time.Now())
	return nil
}

// flushLocked sends the control messages the windows allow, resends those
// whose time has come or that three later acks passed, and sends the acks
// left over.
func (s *openVPNSession) flushLocked(now time.Time) {
	for keyID, key := range s.keys {
		r := &key.reliable
		for i, m := range r.out {
			if openVPNSendWindow <= i {
				break
			}
			if m.sent && now.Before(m.nextTry) && m.laterAcks < 3 {
				continue
			}
			if !m.sent {
				m.timeout = s.settings.retransmitTimeout
			} else {
				m.timeout = min(2*m.timeout, s.settings.retransmitMaxTimeout)
				s.link.countResend()
			}
			m.sent = true
			m.nextTry = now.Add(m.timeout)
			m.laterAcks = 0
			s.sendControlLocked(openVPNHeader(m.opcode, keyID), &openVPNControlMessage{
				acks:         r.takeAcks(openVPNMaxAcksPiggyback),
				ackSessionID: s.serverSessionID,
				hasMessageID: true,
				messageID:    m.messageID,
				payload:      m.payload,
			})
		}
		for 0 < len(r.pendingAcks) {
			s.sendControlLocked(openVPNHeader(openVPNOpAckV1, keyID), &openVPNControlMessage{
				acks:         r.takeAcks(openVPNMaxAcksStandalone),
				ackSessionID: s.serverSessionID,
			})
		}
	}
}

// sendControlLocked wraps one control packet with a new tls-crypt packet id.
// The client's hard reset carries WKc after it.
func (s *openVPNSession) sendControlLocked(header byte, m *openVPNControlMessage) {
	s.controlPacketID++
	packet := s.tlsCrypt.wrap(openVPNControlHeader{
		header:    header,
		sessionID: s.sessionID,
		packetID:  s.controlPacketID,
		netTime:   s.netTime,
	}, appendOpenVPNControlMessage(nil, m))
	if openVPNOpcode(header) == openVPNOpHardResetClientV3 {
		packet = append(packet, s.profile.wkc...)
	}
	// a failed send is counted by the link and resent by the reliability layer
	_ = s.link.send(packet)
}

func (s *openVPNSession) readLoop() {
	buffer := make([]byte, 64*1024)
	for {
		packet, err := s.link.receive(buffer)
		if err != nil {
			s.end(fmt.Errorf("the %s link closed: %w", s.profile.label(), err))
			return
		}
		s.receive(packet, time.Now())
	}
}

// receive handles one packet from the server. The packet is the read loop's
// buffer: nothing keeps it past the call.
func (s *openVPNSession) receive(packet []byte, now time.Time) {
	if len(packet) == 0 {
		s.link.reject()
		return
	}
	switch openVPNOpcode(packet[0]) {
	case openVPNOpDataV2:
		s.receiveData(packet, now)
	case openVPNOpHardResetServerV2, openVPNOpSoftResetV1, openVPNOpControlV1, openVPNOpAckV1:
		if err := s.receiveControl(packet, now); err != nil {
			s.link.reject()
		}
	default:
		s.link.reject()
	}
}

func (s *openVPNSession) receiveControl(packet []byte, now time.Time) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.endErr != nil {
		return errOpenVPNSessionEnded
	}
	h, cleartext, err := s.tlsCrypt.unwrap(packet)
	if err != nil {
		return err
	}
	op, keyID := openVPNOpcode(h.header), openVPNKeyID(h.header)
	if op == openVPNOpHardResetServerV2 && keyID == 0 && !s.serverKnown {
		// the server's authenticated reset names its side of the session
		s.serverSessionID = h.sessionID
		s.serverKnown = true
	}
	if !s.serverKnown || h.sessionID != s.serverSessionID {
		return errors.New("control packet of another session")
	}
	if !s.controlReplay.accept(uint64(h.netTime)<<32 | uint64(h.packetID)) {
		return errOpenVPNReplay
	}
	m, err := parseOpenVPNControlMessage(cleartext, op != openVPNOpAckV1)
	if err != nil {
		return err
	}
	key := s.keys[keyID]
	if key == nil {
		return errors.New("control packet for a key the client did not start")
	}
	switch op {
	case openVPNOpHardResetServerV2:
		if keyID != 0 || m.messageID != 0 {
			return errors.New("hard reset out of place")
		}
	case openVPNOpSoftResetV1:
		if keyID == 0 || m.messageID != 0 {
			return errors.New("soft reset out of place")
		}
	case openVPNOpControlV1:
		if m.messageID == 0 {
			return errors.New("control message in the place of a reset")
		}
	}
	s.lastReceiveNanos.Store(now.UnixNano())
	if 0 < len(m.acks) {
		if m.ackSessionID != s.sessionID {
			return errors.New("acks name another session")
		}
		for _, ack := range m.acks {
			key.reliable.ack(ack)
		}
	}
	if m.hasMessageID {
		for _, ordered := range key.reliable.receive(m) {
			if ordered.messageID == 0 {
				// the server's reset of the key carries no TLS bytes
				if !key.peerResetSeen {
					key.peerResetSeen = true
					close(key.peerReset)
				}
				continue
			}
			key.control.deliver(ordered.payload)
		}
	}
	s.flushLocked(now)
	return nil
}

// receiveData handles one data packet: an IP packet for the netstack, a
// keepalive, or an OCC message. The peer id must be the one the server
// pushed.
func (s *openVPNSession) receiveData(packet []byte, now time.Time) {
	keys := s.dataKeys.Load()
	if keys == nil || len(packet) < openVPNDataOverhead || binary.BigEndian.Uint32(packet[0:4])&0xffffff != keys.peerID {
		s.link.reject()
		return
	}
	key := keys.forKeyID(openVPNKeyID(packet[0]))
	if key == nil {
		s.link.reject()
		return
	}
	plaintext, err := key.open(packet)
	if err != nil {
		s.link.reject()
		return
	}
	s.lastReceiveNanos.Store(now.UnixNano())
	if key == keys.next {
		// a packet under the renegotiated key: the server has it
		s.lock.Lock()
		s.promoteLocked(key, now)
		s.lock.Unlock()
	}
	switch {
	case bytes.Equal(plaintext, openVPNPingMessage):
	case bytes.HasPrefix(plaintext, openVPNOCCMagic):
		// OCC messages ask nothing of a client that exits on the control
		// channel
	case 20 <= len(plaintext) && plaintext[0]>>4 == 4:
		if !s.ipReady.Load() {
			return
		}
		select {
		case s.tun.Inbound <- plaintext:
		case <-s.ctx.Done():
		}
	default:
		s.link.reject()
	}
}

// sendDataMessage encrypts one data channel message with the primary key.
func (s *openVPNSession) sendDataMessage(plaintext []byte) error {
	select {
	case <-s.ended:
		return errOpenVPNSessionEnded
	default:
	}
	keys := s.dataKeys.Load()
	if keys == nil || keys.primary == nil {
		return errOpenVPNNotEstablished
	}
	packet, err := keys.primary.seal(keys.peerID, plaintext)
	if err != nil {
		s.end(err)
		return err
	}
	if err := s.link.send(packet); err != nil {
		return err
	}
	s.lastDataSendNanos.Store(time.Now().UnixNano())
	return nil
}

// startIP connects the established session to its netstack: the stack's
// packets go out encrypted, and the tunnel's go in.
func (s *openVPNSession) startIP() {
	s.ipReady.Store(true)
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case packet := <-s.tun.Outbound:
				_ = s.sendDataMessage(packet)
			}
		}
	}()
}

func (s *openVPNSession) maintain() {
	ticker := time.NewTicker(s.settings.maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.tick(now)
		}
	}
}

// tick runs the session's timers: control resends, the keepalive ping and
// ping-restart the server pushed, renegotiation, and the promotion and
// retirement of renegotiated keys.
func (s *openVPNSession) tick(now time.Time) {
	var ping, renegotiate bool
	var endErr error
	s.lock.Lock()
	if s.endErr != nil {
		s.lock.Unlock()
		return
	}
	s.flushLocked(now)
	if s.established {
		if s.push.pingRestart < now.Sub(time.Unix(0, s.lastReceiveNanos.Load())) {
			endErr = fmt.Errorf("no packet from the server for %s (ping-restart)", s.push.pingRestart)
		}
		ping = s.push.pingInterval <= now.Sub(time.Unix(0, s.lastDataSendNanos.Load()))
		if !s.renegotiating && !now.Before(s.nextRenegotiation) {
			s.renegotiating = true
			renegotiate = true
		}
		if keys := s.dataKeys.Load(); keys != nil {
			if keys.next != nil && !keys.nextSince.IsZero() && s.settings.keyPromotion <= now.Sub(keys.nextSince) {
				s.promoteLocked(keys.next, now)
			} else if keys.previous != nil && now.After(keys.previousUntil) {
				retired := keys.previous.keyID
				s.dataKeys.Store(&openVPNDataKeys{peerID: keys.peerID, primary: keys.primary, next: keys.next, nextSince: keys.nextSince})
				if key := s.keys[retired]; key != nil && retired != s.latestKeyID && retired != keys.primary.keyID {
					key.control.Close()
					delete(s.keys, retired)
				}
			}
		}
	}
	s.lock.Unlock()
	if endErr != nil {
		s.end(endErr)
		return
	}
	if ping {
		_ = s.sendDataMessage(openVPNPingMessage)
	}
	if renegotiate {
		go s.renegotiate()
	}
}

// end stops the session for good with why: the server ended it, its link
// closed, the server went silent, or the client closed it. The netstack stays
// until the transport closes, so a request after the end fails with the
// reason.
func (s *openVPNSession) end(err error) {
	s.endOnce.Do(func() {
		s.lock.Lock()
		s.endErr = err
		for _, key := range s.keys {
			key.control.Close()
		}
		s.lock.Unlock()
		close(s.ended)
		s.link.close()
	})
}

// endError is why the session ended, or nil while it goes on.
func (s *openVPNSession) endError() error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.endErr
}

// Close ends the session. Over UDP an established session tells the server
// with EXIT on the control channel (explicit-exit-notify, with cc-exit), so
// the next session of the proxy does not wait on it; over TCP closing the
// connection tells it.
func (s *openVPNSession) Close() {
	s.closeOnce.Do(func() {
		if s.profile.transport == proxy.OpenVpnTransportUdp {
			s.sendExit(time.Second)
		}
		s.end(errOpenVPNClosed)
		s.cancel()
	})
}

// sendExit sends EXIT on the primary key and waits up to wait for its ack.
func (s *openVPNSession) sendExit(wait time.Duration) {
	var key *openVPNKeyState
	var tlsConn *tls.Conn
	s.lock.Lock()
	if keys := s.dataKeys.Load(); s.established && s.endErr == nil && keys != nil {
		if key = s.keys[keys.primary.keyID]; key != nil {
			tlsConn = key.tls
		}
	}
	s.lock.Unlock()
	if tlsConn == nil {
		return
	}
	if _, err := tlsConn.Write(openVPNControlString("EXIT")); err != nil {
		return
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		s.lock.Lock()
		done := len(key.reliable.out) == 0 || s.endErr != nil
		s.lock.Unlock()
		if done {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// markLink snapshots the link for one request's diagnostics; the mark formats
// the link's envelopes since and the session's state.
func (s *openVPNSession) markLink() tunnelLinkMark {
	before := s.link.snapshot()
	return func(now time.Time) string {
		return fmt.Sprintf(
			"%s outer link trace %s session=%s",
			s.profile.label(),
			openVPNLinkStatsDelta(before, s.link.snapshot(), now),
			s.state(),
		)
	}
}

// state is the session's state for diagnostics.
func (s *openVPNSession) state() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	switch {
	case s.endErr != nil:
		return "ended(" + cleanField(s.endErr.Error()) + ")"
	case s.established:
		keyID := byte(0)
		if keys := s.dataKeys.Load(); keys != nil {
			keyID = keys.primary.keyID
		}
		return fmt.Sprintf("established(key=%d renegotiations=%d)", keyID, s.renegotiations)
	default:
		return "establishing"
	}
}
