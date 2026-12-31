package nginx

// ECH split mode for enclave endpoints (sidecar DESIGN-MCP.md §51.10, R-TLS-11;
// CO-151, D-AG-13, D-AG-14, Q-AG-21 as CO-162 answered it).
//
// An MCP client reaches its network's MCP enclave at mcp.<net>.<root> inside
// an encrypted ClientHello whose outer name is mcp.bringyour.com. The split
// step runs at the front's TCP 443 ingress, ahead of TLS and the SNI
// routing: a hello whose outer server name is one of the enclave set's
// public names and whose ECH extension is of the outer type is opened with
// the enclave set's matching key (crypto/hpke). The step rebuilds the inner
// ClientHello, expanding ech_outer_extensions, reads its server name, and
// forwards the inner hello as the connection's first TLS records, then every
// later byte unread, to tlsedge's route for that name, which carries it to
// the enclave's tls/ listener as any passthrough. TLS ends in the enclave,
// whose Go server accepts an inner hello with no ECH keys and writes the
// acceptance confirmation. A HelloRetryRequest's second hello is opened with
// the same HPKE context.
//
// The front never holds an enclave's TLS key and never terminates a split
// connection. It reads the inner server name to route, and nothing after it:
// once the client's first encrypted record passes, the rest is copied
// unread. Nothing here logs a name, an address or a byte of the session.
//
// A hello the step can't open (another config id, a key that fails, GREASE,
// no ECH) is a hello for the public name itself: it goes on, replayed, to
// the front's TLS, which serves the hosted MCP under the public name and
// sends the enclave set's advertised configs as retry configs where ECH was
// offered (newTlsConfigs). An inner name that is no enclave endpoint gets an
// unrecognized_name alert and a close, never a session: a device's name
// hidden inside an ECH hello is refused, never forwarded.
//
// The enclave set is the vault's ech/enclave.yml, in ech.yml's format and
// apart from the edge's set (cdn.ww.dev): made, checked, published and
// retired by echctl with --public-name=mcp.bringyour.com. Its advertised
// config list offers the hybrid kem MLKEM768-X25519 first and X25519 second
// (Q-AG-21), at most one advertised key of each; the split counts sessions
// by kem, so the X25519 share is visible. Its public names must be names
// the route table serves exactly, since the hosted MCP answers there, and its
// config ids none of the edge set's, so a hello's config id names one set.
//
// Gate G-ECH-enclave: without ech/enclave.yml, or without a route to
// tlsedge, nothing here runs and the front is what it was. The keys and the
// HTTPS records are the owner's (connect/ECH.md §8's steps for this set).
//
// TCP only. QUIC enclave endpoints are not split.

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/crypto/cryptobyte"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The vault resource of the enclave set.
const EchSplitKeyFileResource = "ech/enclave.yml"

// The PROXY v2 TLV a split connection carries to tlsedge, so tlsedge can
// refuse a split connection for a name that is not an enclave's: value 1.
// In the custom range (PP2_TYPE_MIN_CUSTOM 0xE0 to 0xEF).
const EchSplitProxyTlvType byte = 0xe5

// The results the split counts a hello under (urnetwork_front_ech_split_hellos_total).
const (
	// opened and forwarded to tlsedge
	EchSplitResultForwarded = "forwarded"
	// ECH under a split public name that no key of the set opened: served
	// as the public name, with retry configs
	EchSplitResultNotOpened = "not_opened"
	// opened, but the inner name is no enclave endpoint: alert and close
	EchSplitResultRefusedName = "refused_name"
	// opened, but the inner hello is not a valid one: alert and close
	EchSplitResultMalformed = "malformed"
	// opened and routed, but tlsedge could not be reached: alert and close
	EchSplitResultUpstreamFailed = "upstream_failed"
	// a failure of this program ended the connection, and nothing else
	EchSplitResultFailed = "failed"
)

// The kem labels of the split's counts.
const (
	EchSplitKemHybrid  = "mlkem768x25519"
	EchSplitKemX25519  = "x25519"
	EchSplitKemOther   = "other"
	EchSplitKemUnknown = "unknown"
)

// TLS constants the split reads and writes.
const (
	tlsRecordTypeChangeCipherSpec = 20
	tlsRecordTypeAlert            = 21
	tlsRecordTypeHandshake        = 22
	tlsRecordTypeApplicationData  = 23

	tlsHandshakeTypeClientHello = 1

	tlsExtensionServerName           = 0
	tlsExtensionEncryptedClientHello = 0xfe0d
	tlsExtensionEchOuterExtensions   = 0xfd00

	tlsEchTypeOuter = 0
	tlsEchTypeInner = 1

	tlsAlertIllegalParameter = 47
	tlsAlertInternalError    = 80
	tlsAlertUnrecognizedName = 112

	tlsRecordMaxPayload = 1 << 14
)

func echSplitKemLabel(kemId uint16) string {
	switch kemId {
	case connect.EchKemMlkem768X25519:
		return EchSplitKemHybrid
	case connect.EchKemX25519HkdfSha256:
		return EchSplitKemX25519
	default:
		return EchSplitKemOther
	}
}

// One key of the enclave set, its private key parsed once at load.
type echSplitKey struct {
	config     *connect.EchConfig
	privateKey hpke.PrivateKey
	rawPrivate []byte
	retry      bool
	created    time.Time
}

// The enclave set: the split's keys and the config list it advertises.
// Read-only once built, so safe for concurrent use.
type EchSplitKeySet struct {
	publicNames []string
	keys        []*echSplitKey
	// the advertised configs in list order, the hybrid first
	advertised        [][]byte
	configList        []byte
	encodedConfigList string
	newestKeyTime     time.Time
}

// Parses and checks ech/enclave.yml's content, as ParseEchKeyFile checks
// ech.yml's.
func ParseEchSplitKeyFile(raw []byte) (*EchKeyFileContents, error) {
	return parseEchKeyFile(raw, EchSplitKeyFileResource)
}

// Builds the enclave set of a checked file. At most one advertised key of
// each kem, and once any key is advertised the hybrid must be among them:
// the list offers the hybrid first and X25519 second (Q-AG-21). Only the
// hybrid and X25519 kems are taken.
func NewEchSplitKeySet(contents *EchKeyFileContents) (*EchSplitKeySet, error) {
	keySet := &EchSplitKeySet{
		publicNames: slices.Clone(contents.PublicNames),
	}
	var advertisedHybrid, advertisedX25519 []byte
	for i, key := range contents.Keys {
		switch key.Config.KemId {
		case connect.EchKemMlkem768X25519, connect.EchKemX25519HkdfSha256:
		default:
			return nil, fmt.Errorf("%s: key %d is of kem %#04x; the enclave set takes the hybrid and x25519 only", EchSplitKeyFileResource, i, key.Config.KemId)
		}
		kem, err := hpke.NewKEM(key.Config.KemId)
		if err != nil {
			return nil, fmt.Errorf("%s: key %d kem: %w", EchSplitKeyFileResource, i, err)
		}
		privateKey, err := kem.NewPrivateKey(key.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("%s: key %d private key is not its kem's", EchSplitKeyFileResource, i)
		}
		keySet.keys = append(keySet.keys, &echSplitKey{
			config:     key.Config,
			privateKey: privateKey,
			rawPrivate: slices.Clone(key.PrivateKey),
			retry:      key.Retry,
			created:    key.Created,
		})
		if key.Created.After(keySet.newestKeyTime) {
			keySet.newestKeyTime = key.Created
		}
		if !key.Retry {
			continue
		}
		switch key.Config.KemId {
		case connect.EchKemMlkem768X25519:
			if advertisedHybrid != nil {
				return nil, fmt.Errorf("%s: more than one hybrid key is advertised", EchSplitKeyFileResource)
			}
			advertisedHybrid = key.Config.Raw
		case connect.EchKemX25519HkdfSha256:
			if advertisedX25519 != nil {
				return nil, fmt.Errorf("%s: more than one x25519 key is advertised", EchSplitKeyFileResource)
			}
			advertisedX25519 = key.Config.Raw
		}
	}
	if advertisedX25519 != nil && advertisedHybrid == nil {
		return nil, fmt.Errorf("%s: an x25519 key is advertised without a hybrid key; the list offers the hybrid first", EchSplitKeyFileResource)
	}
	if advertisedHybrid != nil {
		keySet.advertised = append(keySet.advertised, advertisedHybrid)
	}
	if advertisedX25519 != nil {
		keySet.advertised = append(keySet.advertised, advertisedX25519)
	}
	if 0 < len(keySet.advertised) {
		configList, err := connect.MarshalEchConfigList(keySet.advertised)
		if err != nil {
			return nil, err
		}
		keySet.configList = configList
		keySet.encodedConfigList = connect.EncodeEchConfigList(configList)
	}
	return keySet, nil
}

// Loads the enclave set from keyFilePath, or nil when keyFilePath is empty,
// the vault holding no ech/enclave.yml.
func LoadEchSplitKeySet(keyFilePath string) (*EchSplitKeySet, error) {
	if keyFilePath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(keyFilePath)
	if err != nil {
		return nil, fmt.Errorf("%s: unreadable", EchSplitKeyFileResource)
	}
	contents, err := ParseEchSplitKeyFile(raw)
	if err != nil {
		return nil, err
	}
	return NewEchSplitKeySet(contents)
}

// The public names, in the file's order.
func (self *EchSplitKeySet) PublicNames() []string {
	return slices.Clone(self.publicNames)
}

// Every key, and the advertised ones.
func (self *EchSplitKeySet) KeyCounts() (keyCount int, retryKeyCount int) {
	return len(self.keys), len(self.advertised)
}

// The newest key's created time, zero without keys.
func (self *EchSplitKeySet) NewestKeyTime() time.Time {
	return self.newestKeyTime
}

// The advertised config list in standard base64, the hybrid's config first,
// "" when no key is advertised: what each enclave endpoint's HTTPS record
// carries as ech=.
func (self *EchSplitKeySet) EncodedConfigList() string {
	return self.encodedConfigList
}

// The advertised config list, nil when no key is advertised.
func (self *EchSplitKeySet) ConfigList() []byte {
	return slices.Clone(self.configList)
}

// The keys as a tls config takes them for its retry configs: every key,
// the advertised ones SendAsRetry, the hybrid's first. Only the public
// names' TCP configs hold them, and only for the retry configs: crypto/tls
// opens a hello with the base config's keys, the edge set's.
func (self *EchSplitKeySet) retryClientHelloKeys() []tls.EncryptedClientHelloKey {
	keys := []tls.EncryptedClientHelloKey{}
	for _, advertised := range self.advertised {
		for _, key := range self.keys {
			if bytes.Equal(key.config.Raw, advertised) {
				keys = append(keys, tls.EncryptedClientHelloKey{
					Config:      slices.Clone(key.config.Raw),
					PrivateKey:  slices.Clone(key.rawPrivate),
					SendAsRetry: true,
				})
			}
		}
	}
	for _, key := range self.keys {
		if !key.retry {
			keys = append(keys, tls.EncryptedClientHelloKey{
				Config:     slices.Clone(key.config.Raw),
				PrivateKey: slices.Clone(key.rawPrivate),
			})
		}
	}
	return keys
}

// Whether name, normalized, is one of the set's public names.
func (self *EchSplitKeySet) isPublicName(name string) bool {
	if self == nil {
		return false
	}
	normalized, ok := normalizeHost(name)
	return ok && slices.Contains(self.publicNames, normalized)
}

// Refuses an enclave set the front can't serve beside its table and the
// edge set: each public name must be a name the route table serves exactly
// (the hosted MCP answers there), none may be one of the edge set's public
// names, and no config id may be one of the edge set's.
func checkEchSplitKeySet(keySet *EchSplitKeySet, edge *EchKeySet, matcher *nameMatcher) error {
	if keySet == nil {
		return nil
	}
	for _, publicName := range keySet.publicNames {
		match, ok := matcher.match(publicName)
		if !ok || match.name != publicName {
			return fmt.Errorf("lbalt front: the ech split public name %s is not a name the route table serves", publicName)
		}
		if edge != nil && slices.Contains(edge.publicNames, publicName) {
			return fmt.Errorf("lbalt front: the ech split public name %s is the edge set's too", publicName)
		}
	}
	if edge != nil {
		edgeConfigIds := []uint8{}
		for _, key := range edge.keys {
			if config, err := connect.ParseEchConfig(key.Config); err == nil {
				edgeConfigIds = append(edgeConfigIds, config.ConfigId)
			}
		}
		for _, key := range keySet.keys {
			if slices.Contains(edgeConfigIds, key.config.ConfigId) {
				return fmt.Errorf("lbalt front: the ech split config id %d is the edge set's too", key.config.ConfigId)
			}
		}
	}
	return nil
}

// Where split connections go, and which inner names they may go to.
type EchSplitRoute interface {
	// Reports whether name, a normalized inner server name, is an enclave
	// endpoint the split forwards. Every other name is refused.
	EnclaveEndpoint(name string) bool
	// Opens the upstream for an inner name: tlsedge's route for it. The
	// split writes the PROXY header and the inner hello first.
	Dial(ctx context.Context, name string) (net.Conn, error)
}

// The split's settings.
type EchSplitSettings struct {
	// the enclave set; nil disables the split
	Keys *EchSplitKeySet
	// nil disables the split
	Route EchSplitRoute
	// how long a client has to send its whole ClientHello: tlsedge's
	// client_hello timeout (DESIGN §13.5)
	HelloTimeout time.Duration
	// the largest ClientHello read, across its records
	HelloMaxBytes int
	// how long the dial to tlsedge may take
	DialTimeout time.Duration
}

// The split's defaults: tlsedge's client_hello bounds (DESIGN §13.5).
func DefaultEchSplitSettings() *EchSplitSettings {
	return &EchSplitSettings{
		HelloTimeout:  10 * time.Second,
		HelloMaxBytes: 16 * 1024,
		DialTimeout:   5 * time.Second,
	}
}

// The split's counts, registered once with the default registerer.
type echSplitMetrics struct {
	hellos *prometheus.CounterVec
	keys   *prometheus.GaugeVec
}

func newEchSplitMetrics(registerer prometheus.Registerer) *echSplitMetrics {
	metrics := &echSplitMetrics{
		hellos: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork",
			Subsystem: "front",
			Name:      "ech_split_hellos_total",
			Help:      "ClientHellos under an ECH split public name (mcp.bringyour.com) that offered ECH, by result: forwarded, opened with the enclave set and sent unread to tlsedge for its inner name; not_opened, no key of the set opened it, so the front served the public name with retry configs; refused_name, the inner name is no enclave endpoint, refused with an alert; malformed, the inner hello was invalid; upstream_failed, tlsedge could not be reached. And by kem: mlkem768x25519, x25519 or other for the key that opened it, unknown when none did. The x25519 share is the one Q-AG-21 counts. No name or address is a label (sidecar DESIGN-MCP.md §51.10)",
		}, []string{"result", "kem"}),
		keys: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "urnetwork",
			Subsystem: "front",
			Name:      "ech_split_keys",
			Help:      "The keys of the ECH enclave set (the vault's ech/enclave.yml) the lb_alt front loaded, by kem (mlkem768x25519, x25519) and retry: true for the advertised keys, false for keys accepted only. 0 without the file, which leaves the split off (gate G-ECH-enclave)",
		}, []string{"kem", "retry"}),
	}
	registerer.MustRegister(metrics.hellos, metrics.keys)
	return metrics
}

var defaultEchSplitMetrics = newEchSplitMetrics(prometheus.DefaultRegisterer)

func (self *echSplitMetrics) setKeys(keySet *EchSplitKeySet) {
	for _, kem := range []string{EchSplitKemHybrid, EchSplitKemX25519} {
		for _, retry := range []string{"true", "false"} {
			self.keys.WithLabelValues(kem, retry).Set(0)
		}
	}
	if keySet == nil {
		return
	}
	counts := map[[2]string]int{}
	for _, key := range keySet.keys {
		retry := "false"
		if key.retry {
			retry = "true"
		}
		counts[[2]string{echSplitKemLabel(key.config.KemId), retry}] += 1
	}
	for labels, count := range counts {
		self.keys.WithLabelValues(labels[0], labels[1]).Set(float64(count))
	}
}

// The split step. Safe for concurrent use.
type EchSplitter struct {
	settings EchSplitSettings
	metrics  *echSplitMetrics
	// observes each hello's result and kem; tests only
	observer func(result string, kem string)
}

// A splitter, or nil when settings leave the split off (no keys or no
// route): the gate. Nil is a valid splitter that splits nothing.
func NewEchSplitter(settings *EchSplitSettings) *EchSplitter {
	if settings == nil || settings.Keys == nil || settings.Route == nil {
		defaultEchSplitMetrics.setKeys(nil)
		return nil
	}
	resolved := *settings
	defaults := DefaultEchSplitSettings()
	if resolved.HelloTimeout <= 0 {
		resolved.HelloTimeout = defaults.HelloTimeout
	}
	if resolved.HelloMaxBytes <= 0 {
		resolved.HelloMaxBytes = defaults.HelloMaxBytes
	}
	if resolved.DialTimeout <= 0 {
		resolved.DialTimeout = defaults.DialTimeout
	}
	defaultEchSplitMetrics.setKeys(resolved.Keys)
	return &EchSplitter{
		settings: resolved,
		metrics:  defaultEchSplitMetrics,
	}
}

func (self *EchSplitter) count(result string, kem string) {
	self.metrics.hellos.WithLabelValues(result, kem).Inc()
	if self.observer != nil {
		self.observer(result, kem)
	}
}

// Wraps a TCP 443 listener with the split step: a connection whose hello
// the split forwards never reaches the listener's Accept; every other one
// does, its first bytes replayed. A nil splitter returns listener as is.
//
// Accepts run in the background, and each connection's hello is read on its
// own goroutine, so a slow client never holds another's accept. Closing the
// returned listener closes listener and ends the split's dials.
func NewEchSplitListener(listener net.Listener, splitter *EchSplitter) net.Listener {
	if splitter == nil {
		return listener
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &echSplitListener{
		Listener: listener,
		splitter: splitter,
		ctx:      ctx,
		cancel:   cancel,
		accepted: make(chan echSplitAccept),
	}
}

type echSplitAccept struct {
	conn net.Conn
	err  error
}

type echSplitListener struct {
	net.Listener
	splitter  *EchSplitter
	ctx       context.Context
	cancel    context.CancelFunc
	accepted  chan echSplitAccept
	startOnce sync.Once
	closeOnce sync.Once
}

func (self *echSplitListener) Accept() (net.Conn, error) {
	self.startOnce.Do(func() {
		// a failure closes the listener, whose owner makes it again
		go server.HandleError(self.acceptLoop, func() { self.Close() })
	})
	select {
	case accept := <-self.accepted:
		return accept.conn, accept.err
	case <-self.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (self *echSplitListener) Close() error {
	var err error
	self.closeOnce.Do(func() {
		self.cancel()
		err = self.Listener.Close()
	})
	return err
}

// Accepts until the listener closes or fails for good. A temporary error is
// handed to Accept, whose caller backs off as it would on the listener.
func (self *echSplitListener) acceptLoop() {
	for {
		conn, err := self.Listener.Accept()
		if err != nil {
			select {
			case self.accepted <- echSplitAccept{err: err}:
			case <-self.ctx.Done():
				return
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// net/http stops serving on a lasting error; so does the loop
			return
		}
		go server.HandleError(func() {
			self.handle(conn)
		}, func() {
			self.splitter.count(EchSplitResultFailed, EchSplitKemUnknown)
			conn.Close()
		})
	}
}

// Reads one connection's hello, then splits it or hands it to Accept.
func (self *echSplitListener) handle(conn net.Conn) {
	replay, ok := self.splitter.split(self.ctx, conn)
	if !ok {
		// the split took the connection, or closed it
		return
	}
	select {
	case self.accepted <- echSplitAccept{conn: replay}:
	case <-self.ctx.Done():
		replay.Close()
	}
}

// A connection whose first bytes were read and are replayed to its reader.
type echSplitReplayConn struct {
	net.Conn
	prefix []byte
}

func (self *echSplitReplayConn) Read(p []byte) (int, error) {
	if 0 < len(self.prefix) {
		n := copy(p, self.prefix)
		self.prefix = self.prefix[n:]
		return n, nil
	}
	return self.Conn.Read(p)
}

// The connection it wraps, whose socket the TLS config looks at
// (tlsClientClosed).
func (self *echSplitReplayConn) NetConn() net.Conn {
	return self.Conn
}

// Reads conn's ClientHello and decides. It returns the connection to serve,
// its read bytes replayed, and true when the split leaves it to TLS; false
// when the split forwarded it or refused it, in which case the split owns
// and closes it.
func (self *EchSplitter) split(ctx context.Context, conn net.Conn) (net.Conn, bool) {
	conn.SetReadDeadline(time.Now().Add(self.settings.HelloTimeout))
	first, err := readTlsClientHelloRecords(conn, self.settings.HelloMaxBytes)
	conn.SetReadDeadline(time.Time{})
	replay := func() (net.Conn, bool) {
		return &echSplitReplayConn{Conn: conn, prefix: first.raw}, true
	}
	if err != nil || first.message == nil {
		return replay()
	}
	outer, err := parseTlsClientHello(first.message)
	if err != nil || outer.ech == nil || !self.settings.Keys.isPublicName(outer.serverName) {
		return replay()
	}
	echType, suite, configId, enc, payload, payloadOffset, err := parseEchClientHelloExtension(outer)
	if err != nil || echType != tlsEchTypeOuter {
		return replay()
	}
	opened, ok := self.open(outer, suite, configId, enc, payload, payloadOffset)
	if !ok {
		self.count(EchSplitResultNotOpened, EchSplitKemUnknown)
		return replay()
	}
	kemLabel := echSplitKemLabel(opened.key.config.KemId)
	inner, err := decodeEchInnerClientHello(outer, opened.encodedInner)
	if err != nil {
		self.count(EchSplitResultMalformed, kemLabel)
		writeTlsAlert(conn, tlsAlertIllegalParameter)
		conn.Close()
		return nil, false
	}
	innerName, ok := normalizeHost(inner.serverName)
	if !ok || !self.settings.Route.EnclaveEndpoint(innerName) {
		self.count(EchSplitResultRefusedName, kemLabel)
		writeTlsAlert(conn, tlsAlertUnrecognizedName)
		conn.Close()
		return nil, false
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, self.settings.DialTimeout)
	upstream, err := self.settings.Route.Dial(dialCtx, innerName)
	dialCancel()
	if err != nil {
		self.count(EchSplitResultUpstreamFailed, kemLabel)
		writeTlsAlert(conn, tlsAlertInternalError)
		conn.Close()
		return nil, false
	}
	header := proxyV2Header(conn.RemoteAddr(), conn.LocalAddr(), []proxyV2Tlv{{tlvType: EchSplitProxyTlvType, value: []byte{1}}})
	out := append(header, tlsHandshakeRecords(first.recordVersion, inner.raw)...)
	if _, err := upstream.Write(out); err != nil {
		self.count(EchSplitResultUpstreamFailed, kemLabel)
		upstream.Close()
		writeTlsAlert(conn, tlsAlertInternalError)
		conn.Close()
		return nil, false
	}
	self.count(EchSplitResultForwarded, kemLabel)
	go server.HandleError(func() {
		self.splice(conn, upstream, opened, first.rest)
	}, func() {
		self.count(EchSplitResultFailed, kemLabel)
	})
	return nil, false
}

// The result of opening an outer hello: the key, its HPKE context for a
// HelloRetryRequest's second hello, and the encoded inner hello.
type echSplitOpened struct {
	key          *echSplitKey
	recipient    *hpke.Recipient
	suite        echCipherSuite
	configId     uint8
	encodedInner []byte
}

type echCipherSuite struct {
	kdfId  uint16
	aeadId uint16
}

// Opens an outer hello's payload with the set's key for its config id and
// cipher suite. False when no key opens it.
func (self *EchSplitter) open(outer *tlsClientHello, suite echCipherSuite, configId uint8, enc []byte, payload []byte, payloadOffset int) (*echSplitOpened, bool) {
	for _, key := range self.settings.Keys.keys {
		if key.config.ConfigId != configId {
			continue
		}
		if !slices.ContainsFunc(key.config.CipherSuites, func(cipherSuite connect.EchCipherSuite) bool {
			return cipherSuite.KdfId == suite.kdfId && cipherSuite.AeadId == suite.aeadId
		}) {
			continue
		}
		kdf, err := hpke.NewKDF(suite.kdfId)
		if err != nil {
			continue
		}
		aead, err := hpke.NewAEAD(suite.aeadId)
		if err != nil {
			continue
		}
		info := append([]byte("tls ech\x00"), key.config.Raw...)
		recipient, err := hpke.NewRecipient(enc, key.privateKey, kdf, aead, info)
		if err != nil {
			continue
		}
		encodedInner, err := recipient.Open(echOuterAad(outer.raw, payloadOffset, len(payload)), payload)
		if err != nil {
			continue
		}
		return &echSplitOpened{
			key:          key,
			recipient:    recipient,
			suite:        suite,
			configId:     configId,
			encodedInner: encodedInner,
		}, true
	}
	return nil, false
}

// The ClientHelloOuterAAD: the hello without its handshake header, the
// payload's bytes zero (RFC 9849 §5.2).
func echOuterAad(message []byte, payloadOffset int, payloadLength int) []byte {
	aad := slices.Clone(message[4:])
	clear(aad[payloadOffset-4 : payloadOffset-4+payloadLength])
	return aad
}

// Carries a forwarded connection until either side ends. Client to tlsedge,
// records are read only until the client's first encrypted record: a
// plaintext ClientHello before it is a HelloRetryRequest's second hello,
// opened with the same HPKE context and forwarded as its inner hello;
// ChangeCipherSpec and alert records pass as they are. From the first
// encrypted record on, bytes are copied unread. tlsedge to client is copied
// unread throughout.
func (self *EchSplitter) splice(conn net.Conn, upstream net.Conn, opened *echSplitOpened, pending []byte) {
	defer conn.Close()
	defer upstream.Close()
	done := make(chan struct{})
	go server.HandleError(func() {
		defer close(done)
		io.Copy(conn, upstream)
		closeWrite(conn)
	}, func() {
		// ends the copy below too, so neither side keeps half a connection
		conn.Close()
		upstream.Close()
	})
	reader := io.MultiReader(bytes.NewReader(pending), conn)
	if self.forwardHandshake(reader, upstream, opened) {
		io.Copy(upstream, reader)
	}
	closeWrite(upstream)
	<-done
}

// Forwards the client's records up to its first encrypted one. False when
// the connection ended or a record was refused.
func (self *EchSplitter) forwardHandshake(reader io.Reader, upstream io.Writer, opened *echSplitOpened) bool {
	handshake := []byte{}
	// the record version of the message being read: after a
	// HelloRetryRequest the client's records carry 0x0303, which the
	// enclave checks
	var recordVersion [2]byte
	for {
		var header [5]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return false
		}
		length := int(binary.BigEndian.Uint16(header[3:5]))
		if tlsRecordMaxPayload+256 < length {
			return false
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(reader, body); err != nil {
			return false
		}
		switch header[0] {
		case tlsRecordTypeApplicationData:
			_, err := upstream.Write(append(header[:], body...))
			return err == nil
		case tlsRecordTypeChangeCipherSpec, tlsRecordTypeAlert:
			if _, err := upstream.Write(append(header[:], body...)); err != nil {
				return false
			}
		case tlsRecordTypeHandshake:
			if len(handshake) == 0 {
				recordVersion = [2]byte{header[1], header[2]}
			}
			handshake = append(handshake, body...)
			if self.settings.HelloMaxBytes < len(handshake) {
				return false
			}
			if len(handshake) < 4 {
				continue
			}
			messageLength := 4 + (int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3]))
			if len(handshake) < messageLength {
				continue
			}
			inner, ok := self.openSecond(handshake[:messageLength], opened)
			if !ok {
				return false
			}
			if _, err := upstream.Write(tlsHandshakeRecords(recordVersion, inner)); err != nil {
				return false
			}
			handshake = handshake[messageLength:]
		default:
			return false
		}
	}
}

// Opens a HelloRetryRequest's second outer hello with the first's HPKE
// context: the same config id and cipher suite, an empty enc (RFC 9849
// §6.1.5, §7.1.1). Returns the inner hello's handshake message.
func (self *EchSplitter) openSecond(message []byte, opened *echSplitOpened) ([]byte, bool) {
	if message[0] != tlsHandshakeTypeClientHello {
		return nil, false
	}
	outer, err := parseTlsClientHello(message)
	if err != nil || outer.ech == nil {
		return nil, false
	}
	echType, suite, configId, enc, payload, payloadOffset, err := parseEchClientHelloExtension(outer)
	if err != nil || echType != tlsEchTypeOuter || suite != opened.suite || configId != opened.configId || len(enc) != 0 {
		return nil, false
	}
	encodedInner, err := opened.recipient.Open(echOuterAad(outer.raw, payloadOffset, len(payload)), payload)
	if err != nil {
		return nil, false
	}
	inner, err := decodeEchInnerClientHello(outer, encodedInner)
	if err != nil {
		return nil, false
	}
	return inner.raw, true
}

// Half-closes conn, or closes it when it can't half-close (the bootstrap's
// pipe), so the far side sees the end.
func closeWrite(conn net.Conn) {
	if closer, ok := conn.(interface{ CloseWrite() error }); ok {
		closer.CloseWrite()
		return
	}
	conn.Close()
}

// What readTlsClientHelloRecords read: every byte (for a replay), the
// ClientHello's handshake message when the records held a whole one, the
// first record's version, and any bytes read past the message.
type tlsFirstRecords struct {
	raw           []byte
	message       []byte
	recordVersion [2]byte
	rest          []byte
}

// Reads handshake records until a whole ClientHello message is in, at most
// maxBytes of it. Anything else, a short read or a first record that is not
// a handshake, leaves message nil, with raw holding every byte read.
func readTlsClientHelloRecords(reader io.Reader, maxBytes int) (*tlsFirstRecords, error) {
	first := &tlsFirstRecords{}
	handshake := []byte{}
	for {
		var header [5]byte
		n, err := io.ReadFull(reader, header[:])
		first.raw = append(first.raw, header[:n]...)
		if err != nil {
			return first, err
		}
		if header[0] != tlsRecordTypeHandshake {
			return first, nil
		}
		if len(first.raw) == 5 {
			first.recordVersion = [2]byte{header[1], header[2]}
		}
		length := int(binary.BigEndian.Uint16(header[3:5]))
		if length == 0 || tlsRecordMaxPayload < length || maxBytes < len(handshake)+length {
			return first, nil
		}
		body := make([]byte, length)
		n, err = io.ReadFull(reader, body)
		first.raw = append(first.raw, body[:n]...)
		if err != nil {
			return first, err
		}
		handshake = append(handshake, body...)
		if len(handshake) < 4 {
			continue
		}
		if handshake[0] != tlsHandshakeTypeClientHello {
			return first, nil
		}
		messageLength := 4 + (int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3]))
		if maxBytes < messageLength {
			return first, nil
		}
		if messageLength <= len(handshake) {
			first.message = handshake[:messageLength]
			first.rest = handshake[messageLength:]
			if 0 < len(first.rest) {
				// a following handshake message in the same record: not a
				// first flight the split knows; leave it to TLS
				first.message = nil
			}
			return first, nil
		}
	}
}

// One extension of a ClientHello, as it appears, with where its data starts
// in the message.
type tlsExtension struct {
	extType    uint16
	data       []byte
	dataOffset int
}

// The parts of a ClientHello the split reads.
type tlsClientHello struct {
	// the handshake message, its header included
	raw               []byte
	versionAndRandom  []byte
	sessionId         []byte
	cipherSuites      []byte
	compression       []byte
	extensions        []tlsExtension
	serverName        string
	ech               *tlsExtension
	supportedVersions []uint16
}

var errTlsClientHello = errors.New("not a valid ClientHello")

// Parses a ClientHello handshake message, bounds checked throughout.
func parseTlsClientHello(message []byte) (*tlsClientHello, error) {
	if len(message) < 4 || message[0] != tlsHandshakeTypeClientHello {
		return nil, errTlsClientHello
	}
	if int(message[1])<<16|int(message[2])<<8|int(message[3]) != len(message)-4 {
		return nil, errTlsClientHello
	}
	hello := &tlsClientHello{raw: message}
	offset := 4
	read := func(n int) ([]byte, bool) {
		if n < 0 || len(message) < offset+n {
			return nil, false
		}
		b := message[offset : offset+n]
		offset += n
		return b, true
	}
	readLength := func(size int) (int, bool) {
		b, ok := read(size)
		if !ok {
			return 0, false
		}
		length := 0
		for _, x := range b {
			length = length<<8 | int(x)
		}
		return length, true
	}
	var ok bool
	if hello.versionAndRandom, ok = read(2 + 32); !ok {
		return nil, errTlsClientHello
	}
	n, ok := readLength(1)
	if !ok {
		return nil, errTlsClientHello
	}
	if hello.sessionId, ok = read(n); !ok {
		return nil, errTlsClientHello
	}
	if n, ok = readLength(2); !ok {
		return nil, errTlsClientHello
	}
	if hello.cipherSuites, ok = read(n); !ok {
		return nil, errTlsClientHello
	}
	if n, ok = readLength(1); !ok {
		return nil, errTlsClientHello
	}
	if hello.compression, ok = read(n); !ok {
		return nil, errTlsClientHello
	}
	if offset == len(message) {
		return hello, nil
	}
	extensionsLength, ok := readLength(2)
	if !ok || offset+extensionsLength != len(message) {
		return nil, errTlsClientHello
	}
	seen := map[uint16]bool{}
	for offset < len(message) {
		extType, ok := readLength(2)
		if !ok {
			return nil, errTlsClientHello
		}
		n, ok := readLength(2)
		if !ok {
			return nil, errTlsClientHello
		}
		dataOffset := offset
		data, ok := read(n)
		if !ok {
			return nil, errTlsClientHello
		}
		if seen[uint16(extType)] {
			return nil, errTlsClientHello
		}
		seen[uint16(extType)] = true
		hello.extensions = append(hello.extensions, tlsExtension{extType: uint16(extType), data: data, dataOffset: dataOffset})
		switch uint16(extType) {
		case tlsExtensionServerName:
			serverName, ok := parseServerNameExtension(data)
			if !ok {
				return nil, errTlsClientHello
			}
			hello.serverName = serverName
		case tlsExtensionSupportedVersions:
			s := cryptobyte.String(data)
			var versions cryptobyte.String
			if !s.ReadUint8LengthPrefixed(&versions) || !s.Empty() || versions.Empty() {
				return nil, errTlsClientHello
			}
			for !versions.Empty() {
				var version uint16
				if !versions.ReadUint16(&version) {
					return nil, errTlsClientHello
				}
				hello.supportedVersions = append(hello.supportedVersions, version)
			}
		}
	}
	// taken once the slice stops growing
	for i := range hello.extensions {
		if hello.extensions[i].extType == tlsExtensionEncryptedClientHello {
			hello.ech = &hello.extensions[i]
		}
	}
	return hello, nil
}

// The host_name of a server_name extension, "" for none.
func parseServerNameExtension(data []byte) (string, bool) {
	s := cryptobyte.String(data)
	var list cryptobyte.String
	if !s.ReadUint16LengthPrefixed(&list) || !s.Empty() || list.Empty() {
		return "", false
	}
	serverName := ""
	for !list.Empty() {
		var nameType uint8
		var name cryptobyte.String
		if !list.ReadUint8(&nameType) || !list.ReadUint16LengthPrefixed(&name) {
			return "", false
		}
		if nameType != 0 {
			continue
		}
		if serverName != "" || len(name) == 0 {
			return "", false
		}
		serverName = string(name)
	}
	return serverName, true
}

// Parses an ECH extension (RFC 9849 §5): its type, and for the outer type
// the cipher suite, config id, enc and payload, with the payload's offset in
// the hello's message.
func parseEchClientHelloExtension(hello *tlsClientHello) (echType uint8, suite echCipherSuite, configId uint8, enc []byte, payload []byte, payloadOffset int, err error) {
	errMalformed := errors.New("malformed encrypted_client_hello extension")
	data := hello.ech.data
	if len(data) < 1 {
		err = errMalformed
		return
	}
	echType = data[0]
	if echType == tlsEchTypeInner {
		if len(data) != 1 {
			err = errMalformed
		}
		return
	}
	if echType != tlsEchTypeOuter {
		err = errMalformed
		return
	}
	s := cryptobyte.String(data[1:])
	var encBytes, payloadBytes cryptobyte.String
	if !s.ReadUint16(&suite.kdfId) || !s.ReadUint16(&suite.aeadId) || !s.ReadUint8(&configId) ||
		!s.ReadUint16LengthPrefixed(&encBytes) || !s.ReadUint16LengthPrefixed(&payloadBytes) || !s.Empty() || len(payloadBytes) == 0 {
		err = errMalformed
		return
	}
	enc = encBytes
	payload = payloadBytes
	payloadOffset = hello.ech.dataOffset + len(data) - len(payload)
	return
}

// Rebuilds the ClientHelloInner from its encoded form and the outer hello
// (RFC 9849 §5.1): the outer's session id, the ech_outer_extensions
// expanded from the outer's extensions in order, the padding checked zero.
// The result must carry the inner ECH extension and offer TLS 1.3 alone.
func decodeEchInnerClientHello(outer *tlsClientHello, encoded []byte) (*tlsClientHello, error) {
	errInvalid := errors.New("invalid inner client hello")
	s := cryptobyte.String(encoded)
	var versionAndRandom []byte
	var sessionId, cipherSuites, compression, extensions cryptobyte.String
	if !s.ReadBytes(&versionAndRandom, 2+32) ||
		!s.ReadUint8LengthPrefixed(&sessionId) || len(sessionId) != 0 ||
		!s.ReadUint16LengthPrefixed(&cipherSuites) ||
		!s.ReadUint8LengthPrefixed(&compression) ||
		!s.ReadUint16LengthPrefixed(&extensions) {
		return nil, errInvalid
	}
	for _, b := range s {
		if b != 0 {
			return nil, errInvalid
		}
	}
	builder := cryptobyte.NewBuilder(nil)
	builder.AddUint8(tlsHandshakeTypeClientHello)
	builder.AddUint24LengthPrefixed(func(b *cryptobyte.Builder) {
		b.AddBytes(versionAndRandom)
		b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(outer.sessionId) })
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(cipherSuites) })
		b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(compression) })
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
			outerExtensionsSeen := false
			for !extensions.Empty() {
				var extType uint16
				var extData cryptobyte.String
				if !extensions.ReadUint16(&extType) || !extensions.ReadUint16LengthPrefixed(&extData) {
					b.SetError(errInvalid)
					return
				}
				if extType != tlsExtensionEchOuterExtensions {
					b.AddUint16(extType)
					b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(extData) })
					continue
				}
				if outerExtensionsSeen {
					b.SetError(errInvalid)
					return
				}
				outerExtensionsSeen = true
				var types cryptobyte.String
				if !extData.ReadUint8LengthPrefixed(&types) || !extData.Empty() || types.Empty() {
					b.SetError(errInvalid)
					return
				}
				// the outer extensions are scanned in order, never rewound,
				// so a type out of order or twice is not found again
				i := 0
				for !types.Empty() {
					var referenced uint16
					if !types.ReadUint16(&referenced) || referenced == tlsExtensionEncryptedClientHello || referenced == tlsExtensionEchOuterExtensions {
						b.SetError(errInvalid)
						return
					}
					for i < len(outer.extensions) && outer.extensions[i].extType != referenced {
						i += 1
					}
					if i == len(outer.extensions) {
						b.SetError(errInvalid)
						return
					}
					b.AddUint16(outer.extensions[i].extType)
					b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(outer.extensions[i].data) })
					i += 1
				}
			}
		})
	})
	message, err := builder.Bytes()
	if err != nil {
		return nil, errInvalid
	}
	inner, err := parseTlsClientHello(message)
	if err != nil {
		return nil, errInvalid
	}
	if inner.ech == nil || !bytes.Equal(inner.ech.data, []byte{tlsEchTypeInner}) {
		return nil, errInvalid
	}
	hasTls13 := false
	for _, version := range inner.supportedVersions {
		if tlsGrease(version) {
			continue
		}
		if version != tls.VersionTLS13 {
			return nil, errInvalid
		}
		hasTls13 = true
	}
	if !hasTls13 {
		return nil, errInvalid
	}
	return inner, nil
}

// A handshake message as handshake records of at most 2^14 bytes each.
func tlsHandshakeRecords(recordVersion [2]byte, message []byte) []byte {
	if recordVersion == ([2]byte{}) {
		recordVersion = [2]byte{0x03, 0x01}
	}
	out := []byte{}
	for 0 < len(message) {
		n := min(len(message), tlsRecordMaxPayload)
		out = append(out, tlsRecordTypeHandshake, recordVersion[0], recordVersion[1], byte(n>>8), byte(n))
		out = append(out, message[:n]...)
		message = message[n:]
	}
	return out
}

// Sends a fatal plaintext alert before any ServerHello, best effort.
func writeTlsAlert(conn net.Conn, description byte) {
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	conn.Write([]byte{tlsRecordTypeAlert, 0x03, 0x03, 0x00, 0x02, 0x02, description})
}

// One PROXY v2 TLV.
type proxyV2Tlv struct {
	tlvType byte
	value   []byte
}

var proxyV2Signature = []byte{0x0d, 0x0a, 0x0d, 0x0a, 0x00, 0x0d, 0x0a, 0x51, 0x55, 0x49, 0x54, 0x0a}

// A PROXY v2 header for a TCP connection from source to destination, with
// tlvs, as tlsedge's listener takes it (DESIGN §13.4). The addresses are
// written only into the header, never kept or logged. Addresses that are not
// TCP ones are sent as UNSPEC, which a receiver serves with the
// connection's own.
func proxyV2Header(source net.Addr, destination net.Addr, tlvs []proxyV2Tlv) []byte {
	header := slices.Clone(proxyV2Signature)
	header = append(header, 0x21)
	addresses := []byte{}
	family := byte(0x00)
	sourceTcp, sourceOk := source.(*net.TCPAddr)
	destinationTcp, destinationOk := destination.(*net.TCPAddr)
	if sourceOk && destinationOk {
		source4, destination4 := sourceTcp.IP.To4(), destinationTcp.IP.To4()
		if source4 != nil && destination4 != nil {
			family = 0x11
			addresses = append(addresses, source4...)
			addresses = append(addresses, destination4...)
		} else {
			family = 0x21
			addresses = append(addresses, sourceTcp.IP.To16()...)
			addresses = append(addresses, destinationTcp.IP.To16()...)
		}
		addresses = binary.BigEndian.AppendUint16(addresses, uint16(sourceTcp.Port))
		addresses = binary.BigEndian.AppendUint16(addresses, uint16(destinationTcp.Port))
	}
	for _, tlv := range tlvs {
		addresses = append(addresses, tlv.tlvType)
		addresses = binary.BigEndian.AppendUint16(addresses, uint16(len(tlv.value)))
		addresses = append(addresses, tlv.value...)
	}
	header = append(header, family)
	header = binary.BigEndian.AppendUint16(header, uint16(len(addresses)))
	return append(header, addresses...)
}

// The route to tlsedge the front uses: every enclave endpoint goes to one
// tlsedge address (the lb host's tlsedge block), and an enclave endpoint is
// mcp.<label>.<root> under one of roots, the MCP enclave's reserved name
// (D-AG-15), or a name extra admits. extra, nil for none, is where the other
// tls/ names enclaves publish come in once tlsedge's label map says which
// they are.
type EchSplitTlsEdgeRoute struct {
	address string
	roots   []string
	extra   func(name string) bool
	dialer  net.Dialer
	// the on-demand start (ech_split_bootstrap.go), nil while off
	bootstrap *mcpBootstrapFront
}

func NewEchSplitTlsEdgeRoute(address string, roots []string, extra func(name string) bool) *EchSplitTlsEdgeRoute {
	normalizedRoots := []string{}
	for _, root := range roots {
		if normalized, ok := normalizeHost(root); ok {
			normalizedRoots = append(normalizedRoots, normalized)
		}
	}
	return &EchSplitTlsEdgeRoute{
		address: address,
		roots:   normalizedRoots,
		extra:   extra,
	}
}

func (self *EchSplitTlsEdgeRoute) EnclaveEndpoint(name string) bool {
	if McpEnclaveNetworkLabel(name, self.roots) != "" {
		return true
	}
	return self.extra != nil && self.extra(name)
}

// Dials tlsedge for name, or, for an MCP enclave name whose enclave is not
// running while the on-demand start is on, the front's own bootstrap, which
// answers payment only (ech_split_bootstrap.go).
func (self *EchSplitTlsEdgeRoute) Dial(ctx context.Context, name string) (net.Conn, error) {
	if self.bootstrap != nil {
		if label := McpEnclaveNetworkLabel(name, self.roots); label != "" {
			if running, err := self.bootstrap.bootstrap.Running(ctx, label); err == nil && !running {
				return self.bootstrap.dial(ctx, label), nil
			}
		}
	}
	return self.dialer.DialContext(ctx, "tcp", self.address)
}

// The network label of an MCP enclave's name, mcp.<label>.<root> with root
// among roots, or "" when name is not one. The label is one LDH label.
func McpEnclaveNetworkLabel(name string, roots []string) string {
	for _, root := range roots {
		suffix := "." + root
		if !strings.HasPrefix(name, "mcp.") || !strings.HasSuffix(name, suffix) {
			continue
		}
		label := strings.TrimSuffix(strings.TrimPrefix(name, "mcp."), suffix)
		if label == "" || strings.Contains(label, ".") || 63 < len(label) {
			continue
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			continue
		}
		valid := true
		for _, r := range label {
			if !('a' <= r && r <= 'z' || '0' <= r && r <= '9' || r == '-') {
				valid = false
				break
			}
		}
		if valid {
			return label
		}
	}
	return ""
}
