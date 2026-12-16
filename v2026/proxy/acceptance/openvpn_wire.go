package acceptance

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The OpenVPN wire format from the client's side, for exactly the profile the
// proxy hands out (proxy repo openvpn.go): tls-crypt-v2 on every control
// packet, the reliability layer under TLS 1.3, key method 2 with the keys from
// the TLS keying material exporter, and P_DATA_V2 with AES-256-GCM. It follows
// the OpenVPN 2.6 wire protocol and is written apart from the proxy repo's
// server, which keeps its codec unexported: a codec mistake on either side
// shows here as a failed handshake rather than cancelling out.

// Opcodes, in the high five bits of a packet's first byte; the low three bits
// are the key id.
const (
	openVPNOpSoftResetV1       = 3
	openVPNOpControlV1         = 4
	openVPNOpAckV1             = 5
	openVPNOpDataV1            = 6
	openVPNOpHardResetClientV2 = 7
	openVPNOpHardResetServerV2 = 8
	openVPNOpDataV2            = 9
	openVPNOpHardResetClientV3 = 10
	openVPNOpControlWkcV1      = 11
	openVPNKeyIDMask           = 0x07
)

func openVPNOpcode(b byte) byte {
	return b >> 3
}

func openVPNKeyID(b byte) byte {
	return b & openVPNKeyIDMask
}

func openVPNHeader(opcode byte, keyID byte) byte {
	return opcode<<3 | keyID&openVPNKeyIDMask
}

// Key ids after 0 run 1 to 7 and wrap to 1.
func openVPNNextKeyID(keyID byte) byte {
	next := (keyID + 1) & openVPNKeyIDMask
	if next == 0 {
		next = 1
	}
	return next
}

// The eight random bytes each end picks for its side of a session.
type openVPNSessionID [8]byte

func newOpenVPNSessionID() openVPNSessionID {
	var id openVPNSessionID
	_, _ = rand.Read(id[:])
	return id
}

const (
	// opcode, session id, packet id and net time
	openVPNTLSCryptHeaderSize = 1 + 8 + 4 + 4
	openVPNTLSCryptTagSize    = 32
	openVPNTLSCryptOverhead   = openVPNTLSCryptHeaderSize + openVPNTLSCryptTagSize
	// one OpenVPN `struct key`: 64 bytes of cipher key and 64 of hmac key
	openVPNStaticKeySize = 128
	// tls-crypt-v2's client key, Kc: two static keys
	openVPNTLSCryptV2ClientKeySize = 2 * openVPNStaticKeySize

	// acks a packet may carry: at most 4 beside a message, 8 alone; OpenVPN
	// parses at most 8
	openVPNMaxAcks           = 8
	openVPNMaxAcksPiggyback  = 4
	openVPNMaxAcksStandalone = 8
	// TLS bytes in one control message; with the tls-crypt overhead and the
	// acks a control datagram stays under OpenVPN's 1250 byte tls-mtu
	openVPNControlMaxPayload = 1100
	// messages in flight on one key id, and those the receiver keeps ahead
	// of the next one it expects, as OpenVPN's reliability layer has them
	openVPNSendWindow    = 6
	openVPNReceiveWindow = 12
)

var (
	errOpenVPNShortPacket  = errors.New("openvpn packet too short")
	errOpenVPNTLSCryptAuth = errors.New("tls-crypt authentication failed")
	errOpenVPNDataAuth     = errors.New("data packet authentication failed")
	errOpenVPNReplay       = errors.New("openvpn packet replayed")
)

// One direction of tls-crypt: AES-256-CTR with the first 32 bytes of a static
// key's cipher half, HMAC-SHA256 with the first 32 of its hmac half.
type openVPNTLSCryptDirection struct {
	block   cipher.Block
	hmacKey []byte
}

func newOpenVPNTLSCryptDirection(key []byte) (openVPNTLSCryptDirection, error) {
	if len(key) != openVPNStaticKeySize {
		return openVPNTLSCryptDirection{}, fmt.Errorf("tls-crypt key is %d bytes, want %d", len(key), openVPNStaticKeySize)
	}
	block, err := aes.NewCipher(key[0:32])
	if err != nil {
		return openVPNTLSCryptDirection{}, err
	}
	return openVPNTLSCryptDirection{block: block, hmacKey: bytes.Clone(key[64:96])}, nil
}

// The client's tls-crypt keys from its tls-crypt-v2 key Kc. The client sends
// with the second static key and receives with the first; the server holds
// them the other way round.
type openVPNTLSCrypt struct {
	send    openVPNTLSCryptDirection
	receive openVPNTLSCryptDirection
}

func newOpenVPNClientTLSCrypt(kc []byte) (*openVPNTLSCrypt, error) {
	if len(kc) != openVPNTLSCryptV2ClientKeySize {
		return nil, fmt.Errorf("tls-crypt-v2 client key is %d bytes, want %d", len(kc), openVPNTLSCryptV2ClientKeySize)
	}
	receive, err := newOpenVPNTLSCryptDirection(kc[:openVPNStaticKeySize])
	if err != nil {
		return nil, err
	}
	send, err := newOpenVPNTLSCryptDirection(kc[openVPNStaticKeySize:])
	if err != nil {
		return nil, err
	}
	return &openVPNTLSCrypt{send: send, receive: receive}, nil
}

// The header fields tls-crypt authenticates in the clear.
type openVPNControlHeader struct {
	header    byte
	sessionID openVPNSessionID
	packetID  uint32
	netTime   uint32
}

// wrap returns one control packet: the clear header, the tag, and the
// cleartext encrypted under the tag's first 16 bytes as the counter block.
func (c *openVPNTLSCrypt) wrap(h openVPNControlHeader, cleartext []byte) []byte {
	packet := make([]byte, openVPNTLSCryptOverhead+len(cleartext))
	packet[0] = h.header
	copy(packet[1:9], h.sessionID[:])
	binary.BigEndian.PutUint32(packet[9:13], h.packetID)
	binary.BigEndian.PutUint32(packet[13:17], h.netTime)
	mac := hmac.New(sha256.New, c.send.hmacKey)
	mac.Write(packet[:openVPNTLSCryptHeaderSize])
	mac.Write(cleartext)
	tag := mac.Sum(packet[openVPNTLSCryptHeaderSize:openVPNTLSCryptHeaderSize])
	cipher.NewCTR(c.send.block, tag[:aes.BlockSize]).XORKeyStream(packet[openVPNTLSCryptOverhead:], cleartext)
	return packet
}

// unwrap authenticates one control packet and returns its header and a new
// buffer with its cleartext.
func (c *openVPNTLSCrypt) unwrap(packet []byte) (openVPNControlHeader, []byte, error) {
	var h openVPNControlHeader
	if len(packet) < openVPNTLSCryptOverhead {
		return h, nil, errOpenVPNShortPacket
	}
	h.header = packet[0]
	copy(h.sessionID[:], packet[1:9])
	h.packetID = binary.BigEndian.Uint32(packet[9:13])
	h.netTime = binary.BigEndian.Uint32(packet[13:17])
	tag := packet[openVPNTLSCryptHeaderSize:openVPNTLSCryptOverhead]
	cleartext := make([]byte, len(packet)-openVPNTLSCryptOverhead)
	cipher.NewCTR(c.receive.block, tag[:aes.BlockSize]).XORKeyStream(cleartext, packet[openVPNTLSCryptOverhead:])
	mac := hmac.New(sha256.New, c.receive.hmacKey)
	mac.Write(packet[:openVPNTLSCryptHeaderSize])
	mac.Write(cleartext)
	if !hmac.Equal(mac.Sum(nil), tag) {
		clear(cleartext)
		return h, nil, errOpenVPNTLSCryptAuth
	}
	return h, cleartext, nil
}

// The cleartext of a control packet: the acks of the peer's messages and the
// peer's session id they name, then, for every opcode but P_ACK_V1, the
// message id and the message.
type openVPNControlMessage struct {
	acks         []uint32
	ackSessionID openVPNSessionID
	hasMessageID bool
	messageID    uint32
	payload      []byte
}

func appendOpenVPNControlMessage(dst []byte, m *openVPNControlMessage) []byte {
	dst = append(dst, byte(len(m.acks)))
	for _, ack := range m.acks {
		dst = binary.BigEndian.AppendUint32(dst, ack)
	}
	if 0 < len(m.acks) {
		dst = append(dst, m.ackSessionID[:]...)
	}
	if m.hasMessageID {
		dst = binary.BigEndian.AppendUint32(dst, m.messageID)
		dst = append(dst, m.payload...)
	}
	return dst
}

// parseOpenVPNControlMessage reads a control packet's cleartext. The payload
// aliases b.
func parseOpenVPNControlMessage(b []byte, hasMessageID bool) (*openVPNControlMessage, error) {
	if len(b) < 1 {
		return nil, errOpenVPNShortPacket
	}
	count := int(b[0])
	b = b[1:]
	if openVPNMaxAcks < count {
		return nil, errors.New("openvpn packet has too many acks")
	}
	if len(b) < 4*count {
		return nil, errOpenVPNShortPacket
	}
	m := &openVPNControlMessage{}
	for i := 0; i < count; i++ {
		m.acks = append(m.acks, binary.BigEndian.Uint32(b[4*i:]))
	}
	b = b[4*count:]
	if 0 < count {
		if len(b) < 8 {
			return nil, errOpenVPNShortPacket
		}
		copy(m.ackSessionID[:], b[:8])
		b = b[8:]
	}
	if hasMessageID {
		if len(b) < 4 {
			return nil, errOpenVPNShortPacket
		}
		m.hasMessageID = true
		m.messageID = binary.BigEndian.Uint32(b)
		m.payload = b[4:]
	} else if 0 < len(b) {
		return nil, errors.New("openvpn ack packet has a payload")
	}
	return m, nil
}

// A sliding replay window over increasing packet ids, 256 wide: an id is
// taken once, and only if it is above the highest seen or within the window
// below it.
type openVPNReplayWindow struct {
	highest uint64
	// bit i set: highest-i was seen
	seen [4]uint64
	any  bool
}

const openVPNReplayWindowSize = 256

func (w *openVPNReplayWindow) accept(id uint64) bool {
	if !w.any {
		w.any = true
		w.highest = id
		w.seen = [4]uint64{1}
		return true
	}
	if w.highest < id {
		if shift := id - w.highest; openVPNReplayWindowSize <= shift {
			w.seen = [4]uint64{}
		} else {
			w.shift(uint(shift))
		}
		w.highest = id
		w.seen[0] |= 1
		return true
	}
	behind := w.highest - id
	if openVPNReplayWindowSize <= behind {
		return false
	}
	word, bit := behind/64, behind%64
	if w.seen[word]&(1<<bit) != 0 {
		return false
	}
	w.seen[word] |= 1 << bit
	return true
}

// shift moves every seen bit n ids older.
func (w *openVPNReplayWindow) shift(n uint) {
	for ; 64 <= n; n -= 64 {
		w.seen[3], w.seen[2], w.seen[1], w.seen[0] = w.seen[2], w.seen[1], w.seen[0], 0
	}
	if n == 0 {
		return
	}
	for i := 3; 0 < i; i-- {
		w.seen[i] = w.seen[i]<<n | w.seen[i-1]>>(64-n)
	}
	w.seen[0] <<= n
}

// The data channel.
const (
	openVPNEKMLabel        = "EXPORTER-OpenVPN-datakeys"
	openVPNKeyMaterialSize = 2 * openVPNStaticKeySize
	openVPNImplicitIVSize  = 8
	openVPNAEADTagSize     = 16
	// a P_DATA_V2 packet: the opcode, key id and 24 bit peer id, the packet
	// id, the tag, then the ciphertext
	openVPNDataOverhead = 4 + 4 + openVPNAEADTagSize
	// the data packet ids a key may use before the session must renegotiate
	// rather than reuse a nonce, as the server counts them
	openVPNMaxDataPacketID = 0xf0000000
	// the encrypted size of a keepalive ping, which no IP packet has
	openVPNPingPacketSize = openVPNDataOverhead + 16
)

// The data channel's messages that are not IP packets: the keepalive ping and
// OCC messages (OpenVPN occ.c).
var (
	openVPNPingMessage = []byte{
		0x2a, 0x18, 0x7b, 0xf3, 0x64, 0x1e, 0xb4, 0xcb,
		0x07, 0xed, 0x2d, 0x0a, 0x98, 0x1f, 0xc7, 0x48,
	}
	openVPNOCCMagic = []byte{
		0x28, 0x7f, 0x34, 0x6b, 0xd4, 0xef, 0x7a, 0x81,
		0x2d, 0x56, 0xb8, 0xd3, 0xaf, 0xc5, 0x45, 0x9c,
	}
)

// One direction of the data channel: AES-256-GCM with the first 32 bytes of a
// static key's cipher half, and the first 8 of its hmac half as the implicit
// iv that follows the packet id in the nonce.
type openVPNAEAD struct {
	aead       cipher.AEAD
	implicitIV [openVPNImplicitIVSize]byte
}

func newOpenVPNAEAD(key []byte) (*openVPNAEAD, error) {
	if len(key) != openVPNStaticKeySize {
		return nil, fmt.Errorf("data channel key is %d bytes, want %d", len(key), openVPNStaticKeySize)
	}
	block, err := aes.NewCipher(key[0:32])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	a := &openVPNAEAD{aead: aead}
	copy(a.implicitIV[:], key[64:64+openVPNImplicitIVSize])
	return a, nil
}

func (a *openVPNAEAD) nonce(packetID uint32) []byte {
	nonce := make([]byte, 4+openVPNImplicitIVSize)
	binary.BigEndian.PutUint32(nonce[0:4], packetID)
	copy(nonce[4:], a.implicitIV[:])
	return nonce
}

// The data channel keys of one key id, as the client holds them: it encrypts
// with the first static key of the exported key material and decrypts with
// the second, the server the other way round.
type openVPNDataKey struct {
	keyID   byte
	encrypt *openVPNAEAD
	decrypt *openVPNAEAD
	created time.Time
	// the last packet id sent; ids start at 1
	sendPacketID atomic.Uint32
	replayLock   sync.Mutex
	replay       openVPNReplayWindow
}

func newOpenVPNDataKey(keyID byte, material []byte, now time.Time) (*openVPNDataKey, error) {
	if len(material) != openVPNKeyMaterialSize {
		return nil, fmt.Errorf("key material is %d bytes, want %d", len(material), openVPNKeyMaterialSize)
	}
	encrypt, err := newOpenVPNAEAD(material[:openVPNStaticKeySize])
	if err != nil {
		return nil, err
	}
	decrypt, err := newOpenVPNAEAD(material[openVPNStaticKeySize:])
	if err != nil {
		return nil, err
	}
	return &openVPNDataKey{keyID: keyID, encrypt: encrypt, decrypt: decrypt, created: now}, nil
}

// seal returns one P_DATA_V2 packet of the plaintext: the header and packet
// id, which are the additional data, the tag, then the ciphertext.
func (k *openVPNDataKey) seal(peerID uint32, plaintext []byte) ([]byte, error) {
	packetID := k.sendPacketID.Add(1)
	if packetID == 0 || openVPNMaxDataPacketID < packetID {
		return nil, errors.New("the data channel's packet ids ran out before a renegotiation")
	}
	packet := make([]byte, openVPNDataOverhead, openVPNDataOverhead+len(plaintext)+openVPNAEADTagSize)
	binary.BigEndian.PutUint32(packet[0:4], uint32(openVPNHeader(openVPNOpDataV2, k.keyID))<<24|peerID&0xffffff)
	binary.BigEndian.PutUint32(packet[4:8], packetID)
	// Seal writes the ciphertext and then the tag after the header; the tag
	// moves to its place before the ciphertext
	sealed := k.encrypt.aead.Seal(packet[openVPNDataOverhead:openVPNDataOverhead], k.encrypt.nonce(packetID), plaintext, packet[0:8])
	copy(packet[8:openVPNDataOverhead], sealed[len(plaintext):])
	return packet[:openVPNDataOverhead+len(plaintext)], nil
}

// open authenticates one P_DATA_V2 packet, checks its packet id against the
// replay window, and returns its plaintext in a new buffer.
func (k *openVPNDataKey) open(packet []byte) ([]byte, error) {
	if len(packet) < openVPNDataOverhead {
		return nil, errOpenVPNShortPacket
	}
	packetID := binary.BigEndian.Uint32(packet[4:8])
	ciphertext := make([]byte, 0, len(packet)-openVPNDataOverhead+openVPNAEADTagSize)
	ciphertext = append(ciphertext, packet[openVPNDataOverhead:]...)
	ciphertext = append(ciphertext, packet[8:openVPNDataOverhead]...)
	plaintext, err := k.decrypt.aead.Open(ciphertext[:0], k.decrypt.nonce(packetID), ciphertext, packet[0:8])
	if err != nil {
		return nil, errOpenVPNDataAuth
	}
	k.replayLock.Lock()
	accepted := k.replay.accept(uint64(packetID))
	k.replayLock.Unlock()
	if !accepted {
		return nil, errOpenVPNReplay
	}
	return plaintext, nil
}

// Key method 2 (OpenVPN ssl.c key_method_2_write and _read).
const (
	openVPNKeyMethod2       = 2
	openVPNMaxKeyMethodSize = 8 * 1024
	openVPNMaxControlString = 4 * 1024
)

// openVPNClientKeyMethod is the client's key method 2 message: a zero word,
// the key method, the client's key source (unused with the keying material
// exporter, so random), the options string, an empty username and password,
// and the peer info.
func openVPNClientKeyMethod(options string, peerInfo string) []byte {
	b := make([]byte, 0, 4+1+48+32+32+len(options)+len(peerInfo)+16)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = append(b, openVPNKeyMethod2)
	keySource := make([]byte, 48+32+32)
	_, _ = rand.Read(keySource)
	b = append(b, keySource...)
	b = appendOpenVPNString(b, options)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, 0)
	return appendOpenVPNString(b, peerInfo)
}

// A key method string: a 16 bit length with the NUL, the string, the NUL.
func appendOpenVPNString(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(s)+1))
	b = append(b, s...)
	return append(b, 0)
}

// parseOpenVPNServerKeyMethod reads the server's key method 2 message: a zero
// word, the key method, the server's two randoms (a server sends no
// pre-master), and four strings, of which the options string is returned and
// the username, password and peer info must be empty. complete is false while
// more bytes are needed; rest is what follows the message.
func parseOpenVPNServerKeyMethod(b []byte) (options string, rest []byte, complete bool, err error) {
	const randomsSize = 32 + 32
	if len(b) < 4+1+randomsSize {
		return "", nil, false, nil
	}
	if binary.BigEndian.Uint32(b[0:4]) != 0 {
		return "", nil, false, errors.New("the server's key method message does not start with zero")
	}
	if method := b[4] & 0x0f; method != openVPNKeyMethod2 {
		return "", nil, false, fmt.Errorf("the server answered key method %d, not 2", method)
	}
	b = b[4+1+randomsSize:]
	var strs [4]string
	for i := range strs {
		if len(b) < 2 {
			return "", nil, false, nil
		}
		n := int(binary.BigEndian.Uint16(b[0:2]))
		if len(b) < 2+n {
			return "", nil, false, nil
		}
		s := b[2 : 2+n]
		if 0 < n && s[n-1] == 0 {
			s = s[:n-1]
		}
		strs[i] = string(s)
		b = b[2+n:]
	}
	if strs[1] != "" || strs[2] != "" {
		return "", nil, false, errors.New("the server's key method message carries a username or password")
	}
	return strs[0], b, true, nil
}

// checkOpenVPNServerOptions holds the server's options string to the locked
// profile: a tun device, the server's side, and no compression. OpenVPN
// itself only warns on a difference; this client is strict.
func checkOpenVPNServerOptions(options string) error {
	switch {
	case !strings.HasPrefix(options, "V4,"):
		return errors.New("the server's options string is not version 4")
	case !strings.Contains(options, ",dev-type tun,"):
		return errors.New("the server's options string has no tun device")
	case !strings.HasSuffix(options, ",tls-server") && !strings.Contains(options, ",tls-server,"):
		return errors.New("the server's options string does not name the TLS server")
	case strings.Contains(options, ",comp-lzo"), strings.Contains(options, ",compress"):
		return errors.New("the server's options string has compression")
	}
	return nil
}

// openVPNControlReader reads the plaintext of a key's TLS session: the
// server's key method message, then NUL terminated control strings.
type openVPNControlReader struct {
	r   io.Reader
	buf []byte
}

// fill reads more of the plaintext. An error comes only with no bytes, so
// bytes read with an error are parsed first.
func (c *openVPNControlReader) fill() error {
	chunk := make([]byte, 4096)
	n, err := c.r.Read(chunk)
	c.buf = append(c.buf, chunk[:n]...)
	if 0 < n {
		return nil
	}
	if err == nil {
		err = io.ErrNoProgress
	}
	return err
}

func (c *openVPNControlReader) serverKeyMethod() (string, error) {
	for {
		options, rest, complete, err := parseOpenVPNServerKeyMethod(c.buf)
		if err != nil {
			return "", err
		}
		if complete {
			c.buf = bytes.Clone(rest)
			return options, nil
		}
		if openVPNMaxKeyMethodSize < len(c.buf) {
			return "", errors.New("the server's key method message is too large")
		}
		if err := c.fill(); err != nil {
			return "", fmt.Errorf("read the server's key method: %w", err)
		}
	}
}

// next returns the next control string, without its NUL and line ends.
func (c *openVPNControlReader) next() (string, error) {
	for {
		if i := bytes.IndexByte(c.buf, 0); 0 <= i {
			message := strings.TrimRight(string(c.buf[:i]), "\r\n")
			c.buf = c.buf[i+1:]
			return message, nil
		}
		if openVPNMaxControlString < len(c.buf) {
			return "", errors.New("a control message from the server is too large")
		}
		if err := c.fill(); err != nil {
			return "", err
		}
	}
}

// A control string: the string and its NUL.
func openVPNControlString(s string) []byte {
	b := make([]byte, 0, len(s)+1)
	b = append(b, s...)
	return append(b, 0)
}
