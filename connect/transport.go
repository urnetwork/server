// Connect transports terminate client H1 WebSocket and H3 QUIC connections,
// then expose each connection as one route to its resident client.
package connect

import (
	"bufio"
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	// "os"
	"strings"
	"time"
	// "runtime/debug"
	"encoding/binary"
	"maps"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	// "github.com/urnetwork/server/controller"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/platformauth"
	"github.com/urnetwork/server/session"
)

// each client connection is a transport for the resident client
// there can be multiple simultaneous client connections from the same client instance
// all connections from the same client will eventually terminate at the same resident,
// where each connection will be a `connect.Transport` and traffic will be distributed across the transports

var connectedGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connected_clients",
		Help:      "Number of connected clients",
	},
)

var defaultConnectH1PlusStats = &connect.H1PlusStats{}

var h3ListenerUpGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "h3_listener_up",
		Help:      "1 while an enabled QUIC listener is accepting connections, 0 otherwise",
	},
	[]string{"transport", "port"},
)

var h3ListenerRestartsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "h3_listener_restarts_total",
		Help:      "Unexpected QUIC listener exits followed by a supervised restart",
	},
	[]string{"transport", "port"},
)

var h3ListenerFailuresCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "h3_listener_failures_total",
		Help:      "QUIC listener failures by transport and lifecycle stage",
	},
	[]string{"transport", "stage"},
)

// The handshakes the connect handlers' QUIC listeners hold from addresses not
// yet validated, the count their unvalidated-handshake limit bounds
// (connectQuicHandshakeLimit), across every handler of the process: one in
// production. Past the limit a new source must answer a Retry
// (urnetwork_connect_front_quic_retries_total).
var connectQuicUnvalidatedHandshakesGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "quic_unvalidated_handshakes",
		Help:      "QUIC handshakes the connect handler's listeners, its own and the lb_alt front's, hold from source addresses not yet validated: past H3MaxUnvalidatedHandshakeCount a new source must first answer a Retry",
	},
)

// The packets of the process's QUIC connections that the system had no room to
// send at that moment. Each is lost to its connection, which goes on
// (quic-go's SendNoRoomCount). Linux drops such a packet without an error, so
// this moves on macOS, the BSDs and Windows.
var connectQuicSendNoRoomCounter = prometheus.NewCounterFunc(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "quic_send_no_room_packets_total",
		Help:      "QUIC packets lost because the system had no room to send them at that moment",
	},
	func() float64 {
		return float64(quic.SendNoRoomCount())
	},
)

var defaultConnectH3DatagramStats = &connect.H3DatagramStats{}

// connectH3DatagramCollector exports the shared candidate-carrier counters
// without putting Prometheus label lookup or locking on either packet pump.
type connectH3DatagramCollector struct {
	stats                 *connect.H3DatagramStats
	eventDesc             *prometheus.Desc
	byteDesc              *prometheus.Desc
	queueMessageDesc      *prometheus.Desc
	queueByteDesc         *prometheus.Desc
	queueWaitDurationDesc *prometheus.Desc
}

// Creates the process-wide collector used by default ConnectHandler settings.
func newConnectH3DatagramCollector(stats *connect.H3DatagramStats) *connectH3DatagramCollector {
	return &connectH3DatagramCollector{
		stats: stats,
		eventDesc: prometheus.NewDesc(
			"urnetwork_connect_h3_datagram_events_total",
			"H3 DATAGRAM carrier events after authenticated capability negotiation",
			[]string{"event"},
			nil,
		),
		byteDesc: prometheus.NewDesc(
			"urnetwork_connect_h3_datagram_bytes_total",
			"H3 DATAGRAM envelope bytes passed to or received from quic-go",
			[]string{"direction"},
			nil,
		),
		queueMessageDesc: prometheus.NewDesc(
			"urnetwork_connect_h3_hybrid_stream_queue_messages",
			"Current and lifetime-maximum messages retained by bounded H3 hybrid stream handoffs",
			[]string{"state"},
			nil,
		),
		queueByteDesc: prometheus.NewDesc(
			"urnetwork_connect_h3_hybrid_stream_queue_bytes",
			"Current and lifetime-maximum backing bytes retained by bounded H3 hybrid stream handoffs",
			[]string{"state"},
			nil,
		),
		queueWaitDurationDesc: prometheus.NewDesc(
			"urnetwork_connect_h3_hybrid_stream_queue_wait_seconds_total",
			"Total time H3 lane dispatchers waited for bounded hybrid stream handoff capacity",
			nil,
			nil,
		),
	}
}

// Describe publishes the two bounded-label metric families.
func (self *connectH3DatagramCollector) Describe(descriptions chan<- *prometheus.Desc) {
	descriptions <- self.eventDesc
	descriptions <- self.byteDesc
	descriptions <- self.queueMessageDesc
	descriptions <- self.queueByteDesc
	descriptions <- self.queueWaitDurationDesc
}

// Collect snapshots atomics once and emits every closed-set event label.
func (self *connectH3DatagramCollector) Collect(metrics chan<- prometheus.Metric) {
	snapshot := self.stats.Snapshot()
	events := []struct {
		label string
		value uint64
	}{
		{label: "sent_message", value: snapshot.SentMessageCount},
		{label: "sent_fragment", value: snapshot.SentFragmentCount},
		{label: "send_error", value: snapshot.SendErrorCount},
		{label: "received_message", value: snapshot.ReceivedMessageCount},
		{label: "received_fragment", value: snapshot.ReceivedFragmentCount},
		{label: "duplicate_fragment", value: snapshot.DuplicateFragmentCount},
		{label: "malformed_fragment", value: snapshot.MalformedFragmentCount},
		{label: "checksum_failure", value: snapshot.ChecksumFailureCount},
		{label: "reassembly_timeout", value: snapshot.ReassemblyTimeoutCount},
		{label: "reassembly_limit", value: snapshot.ReassemblyLimitCount},
		{label: "stream_sent_message", value: snapshot.StreamSentMessageCount},
		{label: "stream_received_message", value: snapshot.StreamReceivedMessageCount},
		{label: "hybrid_stream_queue_wait", value: snapshot.HybridStreamQueueWaitCount},
		{label: "hybrid_stream_queue_oversize", value: snapshot.HybridStreamQueueOversizeCount},
	}
	for _, event := range events {
		metrics <- prometheus.MustNewConstMetric(
			self.eventDesc,
			prometheus.CounterValue,
			float64(event.value),
			event.label,
		)
	}
	metrics <- prometheus.MustNewConstMetric(
		self.byteDesc,
		prometheus.CounterValue,
		float64(snapshot.SentByteCount),
		"sent",
	)
	metrics <- prometheus.MustNewConstMetric(
		self.byteDesc,
		prometheus.CounterValue,
		float64(snapshot.ReceivedByteCount),
		"received",
	)
	metrics <- prometheus.MustNewConstMetric(
		self.byteDesc,
		prometheus.CounterValue,
		float64(snapshot.StreamSentMessageByteCount),
		"stream_sent",
	)
	metrics <- prometheus.MustNewConstMetric(
		self.byteDesc,
		prometheus.CounterValue,
		float64(snapshot.StreamReceivedMessageByteCount),
		"stream_received",
	)
	for _, queue := range []struct {
		description *prometheus.Desc
		current     uint64
		maximum     uint64
	}{
		{
			description: self.queueMessageDesc,
			current:     snapshot.HybridStreamQueueCurrentMessageCount,
			maximum:     snapshot.HybridStreamQueueMaximumMessageCount,
		},
		{
			description: self.queueByteDesc,
			current:     snapshot.HybridStreamQueueCurrentByteCount,
			maximum:     snapshot.HybridStreamQueueMaximumByteCount,
		},
	} {
		metrics <- prometheus.MustNewConstMetric(
			queue.description,
			prometheus.GaugeValue,
			float64(queue.current),
			"current",
		)
		metrics <- prometheus.MustNewConstMetric(
			queue.description,
			prometheus.GaugeValue,
			float64(queue.maximum),
			"maximum",
		)
	}
	metrics <- prometheus.MustNewConstMetric(
		self.queueWaitDurationDesc,
		prometheus.CounterValue,
		snapshot.HybridStreamQueueWaitDuration.Seconds(),
	)
}

// FIXME without egress verification, we rely on the ingress address to match the egress address
// FIXME turn this on to solve ipv6 aliasing abuse on the network
// currently the network only supports v4 egress
// egress verification and v6 support both need to be addressed in the future
const AllowOnlyIpv4 = false

const (
	// Drain more ACK-sized messages without retaining a larger socket buffer.
	// Payload traffic stops after 12 KiB, so one complete ordinary <=4-KiB H1
	// data message fits the existing 16-KiB coalescer. A larger handshake
	// carrier may make the bounded wrapper flush its prefix before the batch
	// ends. The drain is ready-only: sparse traffic still writes immediately.
	connectH1WriteBatchMaxMessageCount = 32
	connectH1WriteBatchDrainByteCount  = 12 * 1024
	connectH3WriteBatchMaxMessageCount = 16
	connectH3WriteBatchMaxByteCount    = 64 * 1024
)

// The payload index of one ready batch on a framed writer. It escaped to the
// heap on every write, passed through the writer's interface: 768 bytes a
// write, 6% of connect's allocation in a production profile (LBALTOPT2.md
// §3.5, R23). The framed writer copies each payload into its own scratch and
// keeps no reference to the index (FramedMessageConn.WriteMessages), so an
// index returns to the pool, cleared, when its write returns.
var connectH1FramedPayloadsPool = sync.Pool{
	New: func() any {
		return new([connectH1WriteBatchMaxMessageCount][]byte)
	},
}

func connectH1WriteBatchCanDrain(messageCount int, messageByteCount int) bool {
	return messageCount < connectH1WriteBatchMaxMessageCount &&
		messageByteCount < connectH1WriteBatchDrainByteCount
}

// Mirrors the client-side pre-publication query. quic-go v0.61.0 cannot queue
// a 2,048-byte DATAGRAM because its packet buffer is capped at 1,452 bytes, so
// the returned DatagramTooLargeError safely exposes the current path ceiling
// without emitting a probe message.
func initialConnectH3DatagramPathByteCount(
	configuredMaximum int,
	send func([]byte) error,
) int {
	initialMaximum := min(configuredMaximum, connect.H3InitialDatagramByteCount)
	var probe [2048]byte
	err := send(probe[:])
	var tooLargeErr *quic.DatagramTooLargeError
	if !errors.As(err, &tooLargeErr) ||
		int(tooLargeErr.MaxDatagramPayloadSize) <= connect.H3DatagramHeaderByteCount {
		return initialMaximum
	}
	return min(configuredMaximum, int(tooLargeErr.MaxDatagramPayloadSize))
}

// Narrows Gorilla's writer to the operations shared by production and the
// deterministic ready-batch ownership tests.
type connectH1WebSocketWriter interface {
	SetWriteDeadline(deadline time.Time) error
	WriteMessage(messageType int, data []byte) error
}

// Brackets one ready-only byte batch above the connection's TLS boundary.
type connectH1WriteBatch interface {
	BeginWriteBatch()
	AbortWriteBatch()
	FlushWriteBatch() error
}

// Returns the batching boundary only when Gorilla retained the connection
// installed at hijack. The explicit nil check prevents a failed assertion's
// typed nil pointer from becoming a non-nil interface.
func connectH1WriteBatchForConn(conn net.Conn) connectH1WriteBatch {
	writeBatchConn, ok := conn.(*connect.WebSocketWriteBatchConn)
	if !ok || writeBatchConn == nil {
		return nil
	}
	return writeBatchConn
}

// Preserves the original HTTP response behavior while replacing only the
// connection returned to Gorilla after the WebSocket hijack.
type connectH1BatchResponseWriter struct {
	http.ResponseWriter
}

// Delegates the hijack and inserts the shared pass-through batching wrapper.
func (self *connectH1BatchResponseWriter) Hijack() (
	net.Conn,
	*bufio.ReadWriter,
	error,
) {
	hijacker, ok := self.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("connect response writer does not support hijacking")
	}
	conn, readWriter, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	return connect.NewWebSocketWriteBatchConn(conn), readWriter, nil
}

// Writes one user frame immediately, plus a bounded set of frames already
// queued at the same instant. Every dequeued pooled buffer is returned after
// the terminal flush; successful accounting is published only after that
// flush reaches the delegated connection.
func writeConnectH1UserReadyBatch(
	ctx context.Context,
	writer connectH1WebSocketWriter,
	writeBatch connectH1WriteBatch,
	receive *messageQueue,
	firstMessage []byte,
	firstOpen bool,
	writeTimeout time.Duration,
	onSent func(ByteCount),
) (open bool, err error) {
	if !firstOpen {
		return false, nil
	}

	var messageStorage [connectH1WriteBatchMaxMessageCount][]byte
	messageStorage[0] = firstMessage
	messageCount := 1
	messageByteCount := len(firstMessage)
	open = true
	framedWriter, framed := writer.(interface{ WriteMessages([][]byte) error })
	if writeBatch != nil || framed {
		// the drain takes ready messages under one lock of the queue, and a
		// done context ends it. The queue is concrete so that the storage
		// stays on the stack.
		batch, batchByteCount, drained := receive.tryReceiveBatch(
			messageStorage[:messageCount],
			ByteCount(messageByteCount),
			connectH1WriteBatchMaxMessageCount,
			connectH1WriteBatchDrainByteCount,
			ctx.Done(),
		)
		messageCount = len(batch)
		messageByteCount = int(batchByteCount)
		if drained || ctx.Err() != nil {
			open = false
		}
	}
	defer func() {
		for _, message := range messageStorage[:messageCount] {
			connect.MessagePoolReturn(message)
		}
	}()

	select {
	case <-ctx.Done():
		return false, nil
	default:
	}

	if h1RelayLineageTraceEnabled {
		var spans [connectH1WriteBatchMaxMessageCount]h1RelayLineageSpan
		for index, message := range messageStorage[:messageCount] {
			if len(message) > 16 {
				spans[index] = beginH1RelayLineage("edge_h1_write_begin", server.Id{}, server.Id{}, message, receive.len(), receive.capacity())
			}
		}
		defer func() {
			for _, span := range spans[:messageCount] {
				span.end("edge_h1_write_end", err == nil, receive.len(), receive.capacity())
			}
		}()
	}

	if err = setConnectH1WriteDeadline(writer, writeTimeout); err != nil {
		return open, err
	}
	if framed {
		payloads := connectH1FramedPayloadsPool.Get().(*[connectH1WriteBatchMaxMessageCount][]byte)
		// runs before the deferred return of the messages it indexes
		defer func() {
			clear(payloads[:])
			connectH1FramedPayloadsPool.Put(payloads)
		}()
		n := 0
		for _, message := range messageStorage[:messageCount] {
			if len(message) > 16 {
				payloads[n] = message
				n++
			}
		}
		if err = framedWriter.WriteMessages(payloads[:n]); err != nil {
			return open, err
		}
		if onSent != nil {
			for _, message := range payloads[:n] {
				onSent(ByteCount(len(message)))
			}
		}
		return open, nil
	}
	if writeBatch != nil {
		writeBatch.BeginWriteBatch()
	}

	var sentByteCounts [connectH1WriteBatchMaxMessageCount]ByteCount
	sentCount := 0
	for _, message := range messageStorage[:messageCount] {
		if len(message) <= 16 {
			glog.Infof("[rts]send message must be >16 bytes (%d)\n", len(message))
			continue
		}
		if err = writer.WriteMessage(websocket.BinaryMessage, message); err != nil {
			if writeBatch != nil {
				writeBatch.AbortWriteBatch()
			}
			return open, err
		}
		sentByteCounts[sentCount] = ByteCount(len(message))
		sentCount += 1
	}
	if writeBatch != nil {
		if err = writeBatch.FlushWriteBatch(); err != nil {
			writeBatch.AbortWriteBatch()
			return open, err
		}
	}
	if onSent != nil {
		for _, sentByteCount := range sentByteCounts[:sentCount] {
			onSent(sentByteCount)
		}
	}
	return open, nil
}

// var serviceTransitionTime = time.Now().Add(30 * time.Second)

func init() {
	prometheus.MustRegister(server.NewH1PlusCollector("connect", connect.H1FramerProtocol, defaultConnectH1PlusStats))
	prometheus.MustRegister(connectedGauge)
	prometheus.MustRegister(h3ListenerUpGauge)
	prometheus.MustRegister(h3ListenerRestartsCounter)
	prometheus.MustRegister(h3ListenerFailuresCounter)
	prometheus.MustRegister(connectQuicUnvalidatedHandshakesGauge)
	prometheus.MustRegister(connectQuicSendNoRoomCounter)
	prometheus.MustRegister(newConnectH3DatagramCollector(defaultConnectH3DatagramStats))
}

func DefaultConnectHandlerSettings() *ConnectHandlerSettings {
	// platformTransportSettings := connect.DefaultPlatformTransportSettings()
	return &ConnectHandlerSettings{
		EnableH1Plus: true,
		H1PlusStats:  defaultConnectH1PlusStats,
		// a connection that offers the delay header gets it
		EnableTransportDelay: true,
		// the mover's tick: an operator's switch reaches new connections
		// within about ten seconds
		TransportDelayControlRefreshInterval: 10 * time.Second,
		TransportDelayControlReadTimeout:     5 * time.Second,
		KeyExchangeMinVersion:                DefaultKeyExchangeMinVersion,
		// an operator's change of it reaches new connections as fast
		KeyExchangeControlRefreshInterval: 10 * time.Second,
		KeyExchangeControlReadTimeout:     5 * time.Second,
		// use the min value from older version of the client
		// `platformTransportSettings.PingTimeout`
		MinPingTimeout:   1 * time.Second,
		MaxPingTimeout:   15 * time.Second,
		PingTrackerCount: 4,
		WriteTimeout:     15 * time.Second,
		ReadTimeout:      30 * time.Second,

		// a single exchange message size is encoded as an `int32`
		// because message must be serialized/deserialized from memory,
		// there is a global limit on the size per message
		// messages above this size will be ignored from clients and the exchange
		// MaximumExchangeMessageByteCount: ByteCount(4096),

		QuicConnectTimeout:   15 * time.Second,
		QuicHandshakeTimeout: 15 * time.Second,

		ListenH3Port: 443,
		// Clients continue to use public UDP/53. New LBs forward it to private
		// UDP/4053. Keep 8053 only when WARP_PORTS explicitly allocates it so a
		// rolling Connect-first / LB-second migration has no compatibility hole.
		ListenDnsPort:               4053,
		ListenDnsCompatibilityPorts: []int{8053},
		DnsTlds:                     connect.DefaultDnsListenerTlds(),
		ListenerRestartInitialDelay: 100 * time.Millisecond,
		ListenerRestartMaxDelay:     5 * time.Second,
		EnableProxyProtocol:         true,
		// Floor the framer at the connect runtime minimum message length: every
		// framer on the resident exchange flow must admit the measured 4,950-byte
		// handshake carrier. Also backs the websocket read limit.
		FramerSettings:       connect.DefaultFramerSettings(int(connect.DefaultClientSettings().MinimumMessageLenLimit())),
		TransportTlsSettings: server.DefaultTransportTlsSettings(),
		EnableH3Datagrams:    true,
		H3DatagramSettings:   connect.DefaultH3DatagramSettings(),
		H3DatagramStats:      defaultConnectH3DatagramStats,

		ConnectionAnnounceTimeout:   5 * time.Second,
		ConnectionAnnounceSettings:  *DefaultConnectionAnnounceSettings(),
		ConnectionReconcileSettings: *DefaultConnectionReconcileSettings(),
		ConnectionRateLimitSettings: *DefaultConnectionRateLimitSettings(),
		ProviderIntentCheckSettings: *DefaultProviderIntentCheckSettings(),

		// Both windows keep quic-go's behavior until a deployment sets them:
		// 512 KiB initial and 6 MiB maximum per stream, with no bound at all on
		// the sum across connections.
		H3MaxStreamReceiveWindow:          0,
		H3MaxTotalConnectionReceiveWindow: 0,
		// A handshake is in flight for about one round trip, so outside a
		// flood a client is rarely asked for a Retry.
		H3MaxUnvalidatedHandshakeCount: 1024,

		RefusalHoldTimeout:           defaultRefusalHoldTimeout,
		RefusalHoldKeepaliveInterval: defaultRefusalHoldKeepaliveInterval,
		RefusalHoldMaxCount:          defaultRefusalHoldMaxCount,

		SessionAdmissionOrigin: *DefaultSessionAdmissionOriginSettings(),
	}
}

type ConnectHandlerSettings struct {
	// Nil outside package tests. The before hook receives the context the
	// lease runs under, so a test can order a cancellation before the lease.
	testingBeforeAuthorizationLease func(context.Context, *session.ByJwt)
	testingAfterAuthorizationLease  func(*session.ByJwt, *session.AuthorizationLease)
	// Nil outside package tests. Runs last as a registered connection's handler
	// returns, after its authority is retired and the connection unregistered.
	testingConnectionEnded func(clientId server.Id)
	// Accepts the custom H1+ carrier (connect/H1PLUS.md) in addition to
	// WebSocket. On by default; false opts out, and clients fall back to
	// WebSocket.
	EnableH1Plus     bool
	H1PlusStats      *connect.H1PlusStats
	MinPingTimeout   time.Duration
	MaxPingTimeout   time.Duration
	PingTrackerCount int
	WriteTimeout     time.Duration
	// Accepts the per-message delay header (connect DELAY.md §6) on a
	// connection that offers it and declares no provide intent. On by
	// default; false keeps every connection on the legacy wire. The Redis
	// control's `transportDelay` can turn it off at runtime, never on past
	// this (transport_delay_control.go).
	EnableTransportDelay bool
	// How often the handler reads the Redis control's `transportDelay`.
	// Non-positive reads it once, at start.
	TransportDelayControlRefreshInterval time.Duration
	// Bounds one read of the control.
	TransportDelayControlReadTimeout time.Duration
	// The first app release whose connections are refused without a
	// post-quantum key exchange (transport_key_exchange.go). The Redis
	// control's `keyExchangeMinVersion` can move it to a later release or turn
	// it off at runtime, never before this. Empty refuses none.
	KeyExchangeMinVersion string
	// How often the handler reads the Redis control's `keyExchangeMinVersion`.
	// Non-positive reads it once, at start.
	KeyExchangeControlRefreshInterval time.Duration
	// Bounds one read of the control.
	KeyExchangeControlReadTimeout time.Duration
	// Bounds the complete authentication phase, then each serving read.
	ReadTimeout time.Duration
	// MaximumExchangeMessageByteCount ByteCount
	QuicConnectTimeout          time.Duration
	QuicHandshakeTimeout        time.Duration
	ListenH3Port                int
	ListenDnsPort               int
	ListenDnsCompatibilityPorts []int
	// The tlds the h3dns listener decodes (decode53), each ending in ".".
	// The first names a reply to a client the listener has no query from, so
	// it must be one every client decodes. The default is
	// connect.DefaultDnsListenerTlds: the legacy tld, which every client
	// build decodes and an old one alone encodes with, then
	// connect.WhodisDnsTld, which a new one encodes with. Drop the legacy
	// tld only once no client build before connect.WhodisDnsTld is left.
	DnsTlds [][]byte
	// Makes the dns listeners' handler of the queries that are not WhoDis's, given the socket the decoder reads,
	// PROXY-wrapped where EnableProxyProtocol is, whose WriteTo maps a source back: dnsedge's admission while
	// sidecar.yml's dnsedge switch is on (dnsedge.go; owner decision 808). nil, the default, leaves the
	// decoder's handler nil, so such a query is dropped, as before.
	DnsOtherHandler             func(conn net.PacketConn) func(query []byte, addr net.Addr)
	ListenerRestartInitialDelay time.Duration
	ListenerRestartMaxDelay     time.Duration
	EnableProxyProtocol         bool
	FramerSettings              *connect.FramerSettings
	TransportTlsSettings        *server.TransportTlsSettings
	EnableH3Datagrams           bool
	H3DatagramSettings          *connect.H3DatagramSettings
	H3DatagramStats             *connect.H3DatagramStats
	// H3QuicPacketStats enables opt-in packet/frame diagnostics without
	// retaining qlog events or payloads. Nil keeps tracing disabled.
	H3QuicPacketStats *connect.H3QuicPacketStats
	// H3MaxStreamReceiveWindow is the largest stream-level receive window one
	// connection may be auto-tuned up to. A stream cannot carry more than its
	// receive window over the round trip, so quic-go's 6 MiB default stops a
	// 200 ms client upload or provider hop near 31 MB/s whatever the path can
	// actually carry. Zero keeps quic-go's defaults.
	H3MaxStreamReceiveWindow uint64
	// H3MaxTotalConnectionReceiveWindow bounds the connection-level window
	// growth this listener may grant across all of its live connections. A
	// receive window is credit, so raising the per-connection maximum costs the
	// senders rather than this server; what this server holds is the credit a
	// relayed connection has not consumed yet, and this is the only bound on
	// the sum of it. Zero grants every increase, which is what quic-go does
	// with no callback at all.
	H3MaxTotalConnectionReceiveWindow uint64
	// H3MaxUnvalidatedHandshakeCount bounds the handshakes this handler's QUIC
	// listeners, its own and an external front's, hold at once for source
	// addresses not yet validated, the only ones a spoofed source can start.
	// Past it a new source must first answer a Retry, which costs it one round
	// trip. Zero leaves them unbounded.
	H3MaxUnvalidatedHandshakeCount int
	ConnectionAnnounceTimeout      time.Duration
	// per-connection latency/speed test schedule.
	// nil selects a default based on the transport version.
	ConnectionTestConfig *TestConfig
	ConnectionAnnounceSettings
	// the handler's reconcile of its connected rows with the connections its
	// process holds (transport_announce_reconcile.go)
	ConnectionReconcileSettings ConnectionReconcileSettings
	ConnectionRateLimitSettings
	// the check of connections that declare provide intent (provider_intent.go)
	ProviderIntentCheckSettings ProviderIntentCheckSettings
	// A WebSocket refused for its credential, whose client cannot read the
	// authorization close, is held open this long before the close
	// (transport_refusal_hold.go). Zero closes at once.
	RefusalHoldTimeout time.Duration
	// The keepalive of a held refusal, inside the 30 second read deadline of
	// the clients it holds.
	RefusalHoldKeepaliveInterval time.Duration
	// The bound of the refusals held at once; past it a refusal closes at once.
	RefusalHoldMaxCount int
	// The browser origins whose Workers may open a session over C4's carrier,
	// none by default (session_admission_origin.go)
	SessionAdmissionOrigin SessionAdmissionOriginSettings
	// Tests replace only the configuration loader so initialization failure can
	// be held before any listener goroutine exists.
	transportTlsLoader func(*server.TransportTlsSettings) (*server.TransportTls, error)
	// Nil outside package tests. The refusal hold's clock and tick, a call
	// with each hold's outcome, and a call after each tick is served.
	refusalHoldNowForTest    func() time.Time
	refusalHoldTickForTest   <-chan time.Time
	refusalHoldHeldForTest   func(outcome string)
	refusalHoldTickedForTest func()
}

// Keeps server-resident Transfer recovery symmetric with the client H3 path.
// A connection that negotiated the delay header carries it inside every
// DATAGRAM envelope, so its DATAGRAM frame limit is smaller by the header, as
// on the client (connect DELAY.md §5.1); 0 is the legacy wire.
func connectH3TransferCarrierProperties(
	useH3Datagrams bool,
	settings *connect.H3DatagramSettings,
	maxDatagramByteCount int,
	transportDelayHeaderByteCount int,
) connect.TransferCarrierProperties {
	properties := connect.TransferCarrierProperties{
		Unreliable:              useH3Datagrams,
		UnreliableFlowIsolation: useH3Datagrams,
		UnreliableFlowReserve:   useH3Datagrams,
	}
	if useH3Datagrams {
		properties.UnreliableMaxMessageByteCount =
			connect.H3DatagramTransferFrameByteLimitWithHeader(
				settings,
				maxDatagramByteCount,
				transportDelayHeaderByteCount,
			)
	}
	return properties
}

// Joins all per-connection workers before their handler releases shared state.
type connectHandlerWorkers struct {
	workers sync.WaitGroup
}

// Starts one owned per-connection worker.
func (self *connectHandlerWorkers) start(run func()) {
	self.workers.Add(1)
	go server.HandleError(func() {
		defer self.workers.Done()
		run()
	})
}

// Waits until every started worker has returned its local ownership.
func (self *connectHandlerWorkers) wait() {
	self.workers.Wait()
}

// Stops H1 connection resources before joining every worker that can retain a
// dequeued resident message.
func finishH1ConnectHandlerWorkers(workers *connectHandlerWorkers, stop func()) {
	stop()
	workers.wait()
}

// Give the sole writer ownership of the authorization close before tearing
// down its socket. A blocked peer can delay socket teardown by at most a second.
func closeH1AuthorizationSocket(writerDone <-chan struct{}, closeSocket func()) {
	if writerDone != nil {
		timer := time.NewTimer(time.Second)
		select {
		case <-writerDone:
			timer.Stop()
		case <-timer.C:
		}
	}
	closeSocket()
}

// Stops H3 stream resources before joining the writer's pending batch owner
// and every other per-stream worker.
func finishH3ConnectHandlerWorkers(workers *connectHandlerWorkers, stop func()) {
	stop()
	workers.wait()
}

// Connections of one QUIC transport, so that its close can first send each of
// them theirs, all with one code. Transport.Close sends none: a client whose
// connection it destroys learns of it only from its own idle timeout. Safe for
// concurrent use.
type quicConns struct {
	closeCode quic.ApplicationErrorCode

	stateLock sync.Mutex
	conns     map[*quic.Conn]bool
}

// A set of no connection, whose connections close with closeCode: 0 for
// connect's, as the handler closes one it stops serving.
func newQuicConns(closeCode quic.ApplicationErrorCode) *quicConns {
	return &quicConns{
		closeCode: closeCode,
		conns:     map[*quic.Conn]bool{},
	}
}

// Adds a connection, until the returned remove.
func (self *quicConns) add(conn *quic.Conn) (remove func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.conns[conn] = true
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.conns, conn)
	}
}

// Closes every connection together, with the set's code and no reason, and
// waits at most timeout for the closes to leave. One that closed already keeps
// its close. Non-positive doesn't wait.
func (self *quicConns) close(timeout time.Duration) {
	conns := func() []*quic.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Collect(maps.Keys(self.conns))
	}()
	if len(conns) == 0 {
		return
	}
	var closing sync.WaitGroup
	for _, conn := range conns {
		closing.Add(1)
		go server.HandleError(func() {
			defer closing.Done()
			conn.CloseWithError(self.closeCode, "")
		})
	}
	if timeout <= 0 {
		return
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		closing.Wait()
	}()
	select {
	case <-closed:
	case <-time.After(timeout):
		glog.Infof("[c]%d h3 connections did not close within %s\n", len(conns), timeout)
	}
}

// Joins final connection registration cleanup before handler idle can expose
// the model and database as safe to tear down.
func finishConnectionAnnounce(announce *ConnectionAnnounce) {
	announce.CloseAndWait()
}

// connectQuicWindowBudget bounds the connection-level receive window growth one
// listener grants across all of its live connections.
//
// quic-go hands each connection its initial window directly and routes every
// later increase through AllowConnectionWindowIncrease, so counting what the
// callback admits bounds all of the growth above that per-connection baseline.
// A nil budget is the inert default: no callback is installed and quic-go
// grants every increase, as it does today.
type connectQuicWindowBudget struct {
	maximum uint64

	lock    sync.Mutex
	granted map[*quic.Conn]uint64
	total   uint64
}

// Returns nil when no aggregate is configured.
func newConnectQuicWindowBudget(maximum uint64) *connectQuicWindowBudget {
	if maximum == 0 {
		return nil
	}
	return &connectQuicWindowBudget{
		maximum: maximum,
		granted: map[*quic.Conn]uint64{},
	}
}

// Admits one attempted window increase, charging it to the connection that
// asked. Refusing costs the connection nothing but the increase: quic-go keeps
// the window it already has.
func (self *connectQuicWindowBudget) grant(conn *quic.Conn, delta uint64) bool {
	if self == nil {
		return true
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if self.maximum-self.total < delta {
		return false
	}
	self.total += delta
	self.granted[conn] += delta
	return true
}

// Returns everything one connection was granted. The caller runs this after the
// connection is closed, so no further increase can be charged to it.
func (self *connectQuicWindowBudget) release(conn *quic.Conn) {
	if self == nil {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	self.total -= self.granted[conn]
	delete(self.granted, conn)
}

// The growth currently granted across all live connections.
func (self *connectQuicWindowBudget) grantedByteCount() uint64 {
	if self == nil {
		return 0
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.total
}

// connectQuicHandshakeLimit caps the handshakes a handler's QUIC listeners hold
// at once for source addresses that are not validated.
//
// quic-go creates a connection for every Initial and keeps it until the
// handshake completes or times out, and a spoofed source never completes one.
// A connection from an unvalidated address is counted from its creation until
// its handshake completes or it closes. At the maximum every new source must
// first answer a Retry, which keeps no state here. Only a source that receives
// packets at its address can return the Retry's token, and a connection with a
// valid token is validated, so it is not counted. Each listener checks and
// counts on its own goroutine, so the count can pass the maximum by one for
// each listener after the first. A nil limit is the inert default: no callback
// is installed.
type connectQuicHandshakeLimit struct {
	maximum int64
	count   atomic.Int64
}

// Returns nil when no maximum is configured.
func newConnectQuicHandshakeLimit(maximum int) *connectQuicHandshakeLimit {
	if maximum <= 0 {
		return nil
	}
	return &connectQuicHandshakeLimit{maximum: int64(maximum)}
}

// quic.Transport.VerifySourceAddress: true sends the source a Retry.
func (self *connectQuicHandshakeLimit) verifySourceAddress(net.Addr) bool {
	return self.maximum <= self.count.Load()
}

// quic.Transport.ConnContext. quic-go cancels ctx when the connection closes.
// The returned context carries the release AwaitQuicHandshake runs once the
// handshake completes; the close runs it otherwise, and only the first of the
// two counts. The process's gauge follows the count.
func (self *connectQuicHandshakeLimit) connContext(
	ctx context.Context,
	info *quic.ClientInfo,
) (context.Context, error) {
	if info.AddrVerified {
		return ctx, nil
	}
	self.count.Add(1)
	connectQuicUnvalidatedHandshakesGauge.Inc()
	stop := context.AfterFunc(ctx, func() {
		self.count.Add(-1)
		connectQuicUnvalidatedHandshakesGauge.Dec()
	})
	release := func() {
		if stop() {
			self.count.Add(-1)
			connectQuicUnvalidatedHandshakesGauge.Dec()
		}
	}
	return context.WithValue(ctx, connectQuicHandshakeReleaseKey{}, release), nil
}

type connectQuicHandshakeReleaseKey struct{}

// AwaitQuicHandshake returns once conn's handshake completes, or ctx's error or
// the connection's close cause when either comes first. A listener accepts a
// connection once its ClientHello is processed, when its address is only what
// the Initial claimed, and a spoofed source never receives the server's flight
// to complete the handshake. Every front calls this before it charges any limit
// to the source's address. It also ends the connection's count under the
// unvalidated-handshake limit; a connection the limit did not count carries no
// release.
func AwaitQuicHandshake(ctx context.Context, conn *quic.Conn) error {
	select {
	case <-conn.HandshakeComplete():
	case <-ctx.Done():
		return ctx.Err()
	case <-conn.Context().Done():
		return context.Cause(conn.Context())
	}
	if release, ok := conn.Context().Value(connectQuicHandshakeReleaseKey{}).(func()); ok {
		release()
	}
	return nil
}

// newConnectQuicConfig keeps the server half of H3 aligned with the client's
// conservative startup packet and enabled DPLPMTUD behavior.
func newConnectQuicConfig(
	settings *ConnectHandlerSettings,
	budget *connectQuicWindowBudget,
) *quic.Config {
	config := &quic.Config{
		HandshakeIdleTimeout: settings.QuicConnectTimeout + settings.QuicHandshakeTimeout,
		MaxIdleTimeout:       settings.MaxPingTimeout * 4,
		// Keep hybrid liveness independent from the application writer. That
		// writer can block behind quic-go's bounded DATAGRAM queue and must not
		// starve the only connection-level probe on a constrained uplink.
		KeepAlivePeriod:   settings.MaxPingTimeout,
		Allow0RTT:         true,
		InitialPacketSize: connect.H3InitialPacketByteCount,
		EnableDatagrams:   settings.EnableH3Datagrams,
	}
	// One stream carries the connection, so the stream window is what bounds
	// its rate, and the connection window has to stay above it or it becomes
	// the binding limit instead. quic-go's own ratio between the two is 3/2.
	//
	// The initial windows are deliberately left alone. A new connection is not
	// handed the maximum; it earns the way up through auto-tuning only while it
	// keeps consuming, which is what keeps the cost of a high ceiling off the
	// connections that never use it.
	if 0 < settings.H3MaxStreamReceiveWindow {
		config.MaxStreamReceiveWindow = settings.H3MaxStreamReceiveWindow
		config.MaxConnectionReceiveWindow = settings.H3MaxStreamReceiveWindow * 3 / 2
	}
	if budget != nil {
		config.AllowConnectionWindowIncrease = budget.grant
	}
	if settings.H3QuicPacketStats != nil {
		config.Tracer = settings.H3QuicPacketStats.Tracer
	}
	return config
}

type ConnectHandler struct {
	ctx       context.Context
	cancel    context.CancelFunc
	handlerId server.Id
	exchange  *Exchange
	settings  *ConnectHandlerSettings

	// the platform's post-quantum signer (platform_auth.go); nil, outside a
	// connect process that serves the public names, signs nothing
	platformAuthSigner atomic.Pointer[platformauth.Signer]

	transportTls               *server.TransportTls
	serviceTransitionTime      time.Time
	h3PacketConn               net.PacketConn
	dnsPacketConn              net.PacketConn
	packetEndpoints            []connectPacketEndpoint
	h3DatagramReassemblyBudget *connect.H3DatagramReassemblyBudget
	// One aggregate stands behind every front that terminates QUIC for this
	// handler, including an external listener using NewQuicConfig.
	quicWindowBudget *connectQuicWindowBudget
	// So does one count of unvalidated handshakes, for an external listener
	// using NewQuicTransport.
	quicHandshakeLimit *connectQuicHandshakeLimit

	listenerStateLock sync.RWMutex
	listenerStates    map[connectListenerKey]bool
	// Optional synchronization hook for deterministic listener lifecycle
	// tests. It runs after the guarded state transition and must not block.
	listenerStateObserver func(connectListenerKey, bool)

	activeLock  sync.Mutex
	activeCount int
	activeZero  chan struct{}
	closing     bool

	// holds the rows of this handler's live connections and retires the rest
	connectionReconcile *handlerConnectionReconcile

	// holds the WebSocket refusals of clients that cannot read the close
	refusalHold *connectRefusalHold

	// the Redis control's switch for the delay header
	// (transport_delay_control.go)
	transportDelayControl *connectTransportDelayControl

	// the Redis control's first app release refused without a post-quantum key
	// exchange (transport_key_exchange.go)
	keyExchangeControl *connectKeyExchangeControl
}

// ConnectHandlerPacketConns contains already-bound packet sockets for the QUIC
// transports. The handler owns and closes every non-nil socket. Tests and
// embedded servers use these to retain an OS-assigned port continuously
// through startup instead of releasing a probe socket before rebinding it.
type ConnectHandlerPacketConns struct {
	H3  net.PacketConn
	Dns net.PacketConn
}

const (
	connectListenerTransportH3    = "h3"
	connectListenerTransportH3Dns = "h3dns"
)

type connectListenerKey struct {
	transport string
	port      int
}

type connectPacketEndpoint struct {
	key        connectListenerKey
	packetConn net.PacketConn
}

func connectHandlerExplicitPortEnabled(port int) bool {
	if port <= 0 {
		return false
	}
	hostPorts, err := server.HostPorts()
	if err != nil {
		return false
	}
	_, ok := hostPorts[port]
	return ok
}

func connectHandlerPacketEndpoints(
	settings *ConnectHandlerSettings,
	packetConns ConnectHandlerPacketConns,
) []connectPacketEndpoint {
	endpoints := []connectPacketEndpoint{}
	if connectHandlerPacketEndpointEnabled(settings.ListenH3Port, packetConns.H3) {
		endpoints = append(endpoints, connectPacketEndpoint{
			key: connectListenerKey{
				transport: connectListenerTransportH3,
				port:      settings.ListenH3Port,
			},
			packetConn: packetConns.H3,
		})
	}

	if connectHandlerPacketEndpointEnabled(settings.ListenDnsPort, packetConns.Dns) {
		endpoints = append(endpoints, connectPacketEndpoint{
			key: connectListenerKey{
				transport: connectListenerTransportH3Dns,
				port:      settings.ListenDnsPort,
			},
			packetConn: packetConns.Dns,
		})
	}
	// Compatibility ports are deliberately enabled only by an explicit Warp
	// allocation. Local/test servers without WARP_PORTS get one DNS listener,
	// and removing the old allocation later removes the old listener without a
	// second server rollout.
	if 0 < settings.ListenDnsPort {
		seen := map[int]bool{settings.ListenDnsPort: true}
		for _, port := range settings.ListenDnsCompatibilityPorts {
			if seen[port] || !connectHandlerExplicitPortEnabled(port) {
				continue
			}
			seen[port] = true
			endpoints = append(endpoints, connectPacketEndpoint{
				key: connectListenerKey{
					transport: connectListenerTransportH3Dns,
					port:      port,
				},
			})
		}
	}
	return endpoints
}

func NewConnectHandlerWithDefaults(ctx context.Context, handlerId server.Id, exchange *Exchange) *ConnectHandler {
	return NewConnectHandler(ctx, handlerId, exchange, DefaultConnectHandlerSettings())
}

func NewConnectHandler(ctx context.Context, handlerId server.Id, exchange *Exchange, settings *ConnectHandlerSettings) *ConnectHandler {
	return NewConnectHandlerWithPacketConns(
		ctx,
		handlerId,
		exchange,
		settings,
		ConnectHandlerPacketConns{},
	)
}

func NewConnectHandlerWithPacketConns(
	ctx context.Context,
	handlerId server.Id,
	exchange *Exchange,
	settings *ConnectHandlerSettings,
	packetConns ConnectHandlerPacketConns,
) *ConnectHandler {
	handler, err := newConnectHandlerWithPacketConns(ctx, handlerId, exchange, settings, packetConns)
	if err != nil {
		panic(err)
	}
	return handler
}

// newConnectHandlerWithPacketConns is the checked construction path used by
// process startup. TLS identity must exist before listener supervision begins:
// an empty fallback loader can bind UDP and report ready while rejecting every
// ClientHello with TLS internal_error.
func newConnectHandlerWithPacketConns(
	ctx context.Context,
	handlerId server.Id,
	exchange *Exchange,
	settings *ConnectHandlerSettings,
	packetConns ConnectHandlerPacketConns,
) (*ConnectHandler, error) {
	cancelCtx, cancel := context.WithCancel(ctx)
	packetEndpoints := connectHandlerPacketEndpoints(settings, packetConns)
	activeZero := make(chan struct{})
	// The refusal worker owns hijacked sockets after their request returns.
	// Reserve its lifecycle before launch, including an already-canceled parent.
	activeCount := len(packetEndpoints) + 1
	listenerStates := make(map[connectListenerKey]bool, len(packetEndpoints))
	for _, endpoint := range packetEndpoints {
		listenerStates[endpoint.key] = false
		h3ListenerUpGauge.WithLabelValues(
			endpoint.key.transport,
			strconv.Itoa(endpoint.key.port),
		).Set(0)
	}

	transportTlsLoader := settings.transportTlsLoader
	if transportTlsLoader == nil {
		transportTlsLoader = server.NewTransportTlsFromConfig
	}
	transportTls, err := transportTlsLoader(settings.TransportTlsSettings)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("initialize Connect transport TLS: %w", err)
	}
	h3DatagramSettings := settings.H3DatagramSettings
	if h3DatagramSettings == nil {
		h3DatagramSettings = connect.DefaultH3DatagramSettings()
	}
	if settingsErr := h3DatagramSettings.Validate(); settingsErr != nil {
		panic(settingsErr)
	}
	settings.H3DatagramSettings = h3DatagramSettings
	if settings.H3DatagramStats == nil {
		settings.H3DatagramStats = &connect.H3DatagramStats{}
	}

	// the announce registers the peer with the SAME ttl the resident
	// heartbeat refreshes it (ExchangeResidentTtl); disconnect detection
	// relies on the entry expiring at that cadence once heartbeats stop, so a
	// larger registration ttl would delay disconnect by its full duration.
	// Derive it from the exchange so the two can never drift.
	settings.ConnectionAnnounceSettings.PeerRegisterTtl = exchange.settings.ExchangeResidentTtl
	// The exchange flag is the single network-peers switch: propagate it into the
	// announce settings so enabling peers in one place gates both the announce-time
	// registration and the exchange-side listener/heartbeat/teardown.
	settings.ConnectionAnnounceSettings.EnableNetworkPeers = exchange.settings.EnableNetworkPeers
	// The same switch gates the provider intent check's count of an admitted
	// connection on a network whose peers are off.
	settings.ProviderIntentCheckSettings.EnableNetworkPeers = exchange.settings.EnableNetworkPeers
	// The exchange flag is the single drain-excuse switch: the exchange side
	// writes the markers on drain, the announce side consumes them.
	settings.ConnectionAnnounceSettings.EnableDrainExcuse = exchange.settings.EnableDrainExcuse
	// One timer sweep per process: the announcements' and the authorization
	// leases' logical timers share the exchange's (LBALTOPT2.md §8.1).
	settings.ConnectionAnnounceSettings.timerSweep = exchange.timerSweep
	// One batcher per handler: its announcements' sync round reads and stats
	// writes, verify egress lease refreshes and measurement writes that come
	// due together share their round trips (LBALTOPT2.md R18).
	settings.ConnectionAnnounceSettings.batcher = newConnectionAnnounceBatcher(&settings.ConnectionAnnounceSettings.Batch)

	h := &ConnectHandler{
		ctx:                   cancelCtx,
		cancel:                cancel,
		handlerId:             handlerId,
		exchange:              exchange,
		settings:              settings,
		transportTls:          transportTls,
		serviceTransitionTime: time.Now().Add(2 * exchange.settings.DrainAllTimeout),
		h3PacketConn:          packetConns.H3,
		dnsPacketConn:         packetConns.Dns,
		packetEndpoints:       packetEndpoints,
		listenerStates:        listenerStates,
		h3DatagramReassemblyBudget: connect.NewH3DatagramReassemblyBudget(
			h3DatagramSettings.ProcessReassemblyByteCount,
		),
		quicWindowBudget: newConnectQuicWindowBudget(
			settings.H3MaxTotalConnectionReceiveWindow,
		),
		quicHandshakeLimit: newConnectQuicHandshakeLimit(
			settings.H3MaxUnvalidatedHandshakeCount,
		),
		activeCount: activeCount,
		activeZero:  activeZero,
		connectionReconcile: newHandlerConnectionReconcile(
			cancelCtx,
			handlerId,
			&settings.ConnectionReconcileSettings,
		),
		transportDelayControl: newConnectTransportDelayControl(cancelCtx, settings),
		keyExchangeControl:    newConnectKeyExchangeControl(cancelCtx, settings),
	}
	h.refusalHold = newConnectRefusalHold(cancelCtx, exchange.IsDraining, settings)

	go server.HandleError(h.run, cancel)
	// the hold releases every socket it holds when it stops, so a failure of
	// its own leaves serving untouched
	go func() {
		defer h.endHandle()
		server.HandleError(h.refusalHold.run)
	}()

	return h, nil
}

func (self *ConnectHandler) run() {
	defer self.cancel()
	defer self.markClosing()

	for _, endpoint := range self.packetEndpoints {
		endpoint := endpoint
		go func() {
			defer self.endHandle()
			self.superviseQuicListener(endpoint)
		}()
	}

	select {
	case <-self.ctx.Done():
	}
}

type connectListenerError struct {
	stage string
	err   error
}

func (self *connectListenerError) Error() string {
	return fmt.Sprintf("%s: %s", self.stage, self.err)
}

func (self *connectListenerError) Unwrap() error {
	return self.err
}

func runConnectListener(run func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = &connectListenerError{
				stage: "panic",
				err:   fmt.Errorf("%v", recovered),
			}
		}
	}()
	return run()
}

func (self *ConnectHandler) setListenerUp(key connectListenerKey, up bool) {
	self.listenerStateLock.Lock()
	if _, enabled := self.listenerStates[key]; enabled {
		self.listenerStates[key] = up
	}
	self.listenerStateLock.Unlock()

	value := float64(0)
	if up {
		value = 1
	}
	h3ListenerUpGauge.WithLabelValues(key.transport, strconv.Itoa(key.port)).Set(value)
	if self.listenerStateObserver != nil {
		self.listenerStateObserver(key, up)
	}
}

// ListenerReadyUdpPorts reports the dynamic state and logical UDP ports of
// every listener enabled by the current WARP_PORTS allocation. The explicit
// port list lets an LB prove that a newly forwarded service port (for example
// 4053) exists, instead of accepting readiness from a stale unit that only
// allocated an older compatibility port.
func (self *ConnectHandler) ListenerReadyUdpPorts() ([]int, error) {
	self.listenerStateLock.RLock()
	down := make([]string, 0, len(self.listenerStates))
	ports := make([]int, 0, len(self.listenerStates))
	for key, up := range self.listenerStates {
		if !up {
			down = append(down, fmt.Sprintf("%s/%d", key.transport, key.port))
		} else {
			ports = append(ports, key.port)
		}
	}
	self.listenerStateLock.RUnlock()
	if len(down) == 0 {
		sort.Ints(ports)
		return ports, nil
	}
	sort.Strings(down)
	return nil, fmt.Errorf("QUIC listener down: %s", strings.Join(down, ", "))
}

// ListenerReady is the allocation-wide readiness predicate used by local
// callers that don't need the port capability list.
func (self *ConnectHandler) ListenerReady() error {
	_, err := self.ListenerReadyUdpPorts()
	return err
}

func (self *ConnectHandler) superviseQuicListener(endpoint connectPacketEndpoint) {
	delay := self.settings.ListenerRestartInitialDelay
	if delay <= 0 {
		delay = 100 * time.Millisecond
	}
	maxDelay := self.settings.ListenerRestartMaxDelay
	if maxDelay < delay {
		maxDelay = delay
	}
	portLabel := strconv.Itoa(endpoint.key.port)

	for {
		err := runConnectListener(func() error {
			switch endpoint.key.transport {
			case connectListenerTransportH3:
				return self.listenH3(endpoint.key, endpoint.packetConn)
			case connectListenerTransportH3Dns:
				return self.listenH3Dns(endpoint.key, endpoint.packetConn)
			default:
				return &connectListenerError{
					stage: "configure",
					err:   fmt.Errorf("unknown transport %q", endpoint.key.transport),
				}
			}
		})
		self.setListenerUp(endpoint.key, false)
		if self.ctx.Err() != nil {
			return
		}

		stage := "exit"
		var listenerErr *connectListenerError
		if errors.As(err, &listenerErr) {
			stage = listenerErr.stage
		}
		if err == nil {
			err = errors.New("listener exited without an error")
		}
		h3ListenerFailuresCounter.WithLabelValues(endpoint.key.transport, stage).Inc()
		h3ListenerRestartsCounter.WithLabelValues(endpoint.key.transport, portLabel).Inc()
		glog.Errorf(
			"[c]h3 listener %s/%d failed stage=%s err=%s; restart in %s\n",
			endpoint.key.transport,
			endpoint.key.port,
			stage,
			err,
			delay,
		)

		timer := time.NewTimer(delay)
		select {
		case <-self.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if delay < maxDelay/2 {
			delay *= 2
		} else {
			delay = maxDelay
		}
	}
}

func connectHandlerPortEnabled(port int) bool {
	return 0 < port && server.HasPort(port)
}

func connectHandlerPacketEndpointEnabled(port int, packetConn net.PacketConn) bool {
	return packetConn != nil || connectHandlerPortEnabled(port)
}

func (self *ConnectHandler) beginHandle() bool {
	self.activeLock.Lock()
	defer self.activeLock.Unlock()

	if self.closing || self.ctx.Err() != nil {
		return false
	}
	if self.activeCount == 0 {
		self.activeZero = make(chan struct{})
	}
	self.activeCount += 1
	return true
}

func (self *ConnectHandler) endHandle() {
	self.activeLock.Lock()
	defer self.activeLock.Unlock()

	self.activeCount -= 1
	if self.activeCount < 0 {
		panic("connect handler active count became negative")
	}
	if self.activeCount == 0 {
		close(self.activeZero)
	}
}

func (self *ConnectHandler) startHandle(do func()) bool {
	if !self.beginHandle() {
		return false
	}
	go func() {
		defer self.endHandle()
		server.HandleError(do)
	}()
	return true
}

func (self *ConnectHandler) markClosing() {
	self.activeLock.Lock()
	defer self.activeLock.Unlock()
	self.closing = true
}

func (self *ConnectHandler) Close() {
	self.markClosing()
	self.cancel()
}

func (self *ConnectHandler) WaitForIdle(ctx context.Context) bool {
	self.activeLock.Lock()
	activeZero := self.activeZero
	self.activeLock.Unlock()

	select {
	case <-ctx.Done():
		return false
	case <-activeZero:
		return true
	}
}

// Sets the H1 connection's read deadline timeout from now, counted in the
// timer census: on a socket whose read timer is pending or a zombie, a move.
func setConnectH1ReadDeadline(ws connect.H1MessageConn, timeout time.Duration) error {
	server.CountTimerDeadlineAfter(server.TimerCensusSiteH1ReadDeadline, timeout)
	return ws.SetReadDeadline(time.Now().Add(timeout))
}

// Sets the H1 connection's write deadline timeout from now, counted in the
// timer census.
func setConnectH1WriteDeadline(writer interface{ SetWriteDeadline(time.Time) error }, timeout time.Duration) error {
	server.CountTimerDeadlineAfter(server.TimerCensusSiteH1WriteDeadline, timeout)
	return writer.SetWriteDeadline(time.Now().Add(timeout))
}

// Re-arms a transport writer's heartbeat timer for interval, counted at site in
// the timer census. A select the writer woke from on a message left the timer
// in its P's heap as a zombie, so the Reset may move it.
func resetConnectPingTimer(pingTimer *time.Timer, interval time.Duration, site server.TimerCensusSite) {
	server.CountTimerReset(site, interval)
	pingTimer.Reset(interval)
}

// A rejected H1 deadline must stop the operation before the socket is read.
func readConnectH1AuthWithDeadline(ws connect.H1MessageConn, timeout time.Duration) (int, []byte, error) {
	if err := setConnectH1ReadDeadline(ws, timeout); err != nil {
		return 0, nil, err
	}
	return ws.ReadMessage()
}

// The 101's acceptance of the delay header (connect DELAY.md §6), or nil to
// keep the legacy wire. It is accepted only when the request offers it, so a
// client from before the header, which never offers, never gets one. It is
// accepted for header auth only, where the first message after the 101 is the
// switch point, and never on a connection that declares provide intent, which
// header auth declares in the request.
func connectH1TransportDelayResponseHeader(enableTransportDelay bool, headerAuth bool, r *http.Request) http.Header {
	if enableTransportDelay && headerAuth && connect.TransportDelayH1Offered(r) && !provideIntentFromHeader(r.Header) {
		return connect.TransportDelayH1AcceptHeader()
	}
	return nil
}

func echoConnectH1AuthWithDeadline(ws connect.H1MessageConn, timeout time.Duration, authFrameBytes []byte) error {
	if err := setConnectH1WriteDeadline(ws, timeout); err != nil {
		return err
	}
	return ws.WriteMessage(websocket.BinaryMessage, authFrameBytes)
}

func readConnectH1PooledWithDeadline(ws connect.H1MessageConn, timeout time.Duration, maximum int64) (int, []byte, error) {
	if err := setConnectH1ReadDeadline(ws, timeout); err != nil {
		return 0, nil, err
	}
	return connect.ReadH1PooledMessage(ws, maximum)
}

func (self *ConnectHandler) Connect(w http.ResponseWriter, r *http.Request) {
	h1Observation := newConnectH1Observation(connect.IsFramedUpgrade(r, connect.H1FramerProtocol))
	defer h1Observation.finish()
	// a browser's Origin outside C4's allowlist is refused before anything
	// else, with no frame (session_admission_origin.go)
	if !self.settings.SessionAdmissionOrigin.admits(r) {
		h1Observation.result = connectH1ResultOriginRefused
		http.Error(w, "origin refused", http.StatusForbidden)
		return
	}
	if !self.beginHandle() {
		h1Observation.result = connectH1ResultHandlerClosed
		http.Error(w, "connect handler closed", http.StatusServiceUnavailable)
		return
	}
	defer self.endHandle()

	// a draining service refuses new connections, so a redialing client fails
	// fast and lands on a sibling service via the lb (CONNECTDRAIN2.md §3.3)
	if self.exchange.settings.EnableDrainCoordination && self.exchange.IsDraining() {
		h1Observation.result = connectH1ResultDraining
		drainRefusalsCounter.WithLabelValues(drainRefusalCarrierH1).Inc()
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}

	// A client that leaves ends handleCtx with errConnectRequestCanceled, so an
	// attempt it abandoned is not counted as an outage or a deadline.
	handleCtx, handleCancelCause := context.WithCancelCause(self.ctx)
	handleCancel := func() { handleCancelCause(nil) }
	// One deadline covers the initial frame, JWT/state/membership reads and
	// upgrade response. Serving work retains handleCtx after successful auth.
	authCtx, authCancel := context.WithTimeout(handleCtx, self.settings.ReadTimeout)
	defer authCancel()
	authDeadline, _ := authCtx.Deadline()
	// handleCancel := func() {
	// 	defer handleCancel_()
	// 	var first bool
	// 	select {
	// 	case <- handleCtx.Done():
	// 		first = false
	// 	default:
	// 		first = true
	// 	}
	// 	if first {
	// 		glog.Infof("[t]handle cancel: %s\n", server.ErrorJson(r, debug.Stack()))
	// 	}
	// }
	var requestWorkers connectHandlerWorkers
	defer func() {
		handleCancel()
		requestWorkers.wait()
	}()

	requestWorkers.start(func() {
		defer handleCancel()
		select {
		case <-r.Context().Done():
			h1Observation.close(connectH1CloseRequestCanceled)
			handleCancelCause(errConnectRequestCanceled)
		case <-handleCtx.Done():
		}
	})

	connectedGauge.Add(1)
	defer connectedGauge.Sub(1)

	// The fleet-standard resolver accepts only the header overwritten by Warp.
	// Backend service ports must remain unreachable outside the ingress network.
	clientAddress, resolveErr := session.ResolveClientAddressFromRequest(r)
	if resolveErr != nil {
		// unparseable remote address — keep the raw value; the parse below
		// decides what to do with it, exactly as before
		clientAddress = r.RemoteAddr
	}

	if addrPort, err := server.ParseClientAddress(clientAddress); err != nil {
		h1Observation.result = connectH1ResultAddressRefused
		return
	} else if AllowOnlyIpv4 && !addrPort.Addr().Is4() {
		h1Observation.result = connectH1ResultAddressRefused
		return
	}

	rateLimit, err := NewConnectionRateLimit(
		authCtx,
		clientAddress,
		self.handlerId,
		&self.settings.ConnectionRateLimitSettings,
	)
	if err != nil {
		h1Observation.result = connectH1ResultRateLimitInit
		glog.Infof("[t]rate limit init err = %s\n", err)
		return
	}
	// an address over a limit is answered at once, with the wait until its
	// budget frees (writeConnectH1RateLimitRefusal)
	err, disconnect := rateLimit.Admit()
	defer disconnect()
	noteConnectRateLimitOpen(connectTransportH1, rateLimit.OpenErr())
	noteConnectExtenderAdmission(connectTransportH1, rateLimit, err)
	if authCtx.Err() != nil {
		if connectRequestCanceled(authCtx) {
			// the client left while its counters were charged; no one reads
			// an answer
			h1Observation.result = connectH1ResultClientCanceled
			return
		}
		h1Observation.result = connectH1ResultAuthDeadline
		http.Error(w, "Service temporarily unavailable.", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		h1Observation.result = connectH1ResultRateLimit
		var limitErr *server.ConnectionRateLimitError
		if errors.As(err, &limitErr) {
			noteConnectRateLimitRefusal(connectTransportH1, limitErr)
			writeConnectH1RateLimitRefusal(w, limitErr)
		}
		return
	}

	// attemp to parse the auth message from the header
	// if that fails, expect the auth message as the first message
	auth, transportVersion := func() (*protocol.Auth, int) {
		if glog.V(2) {
			glog.Infof("[c]header metadata: %v\n", server.SafeHttpHeadersForLog(r.Header))
		}

		headerAuth := r.Header.Get("Authorization")
		headerAppVersion := r.Header.Get("X-UR-AppVersion")
		headerInstanceId := r.Header.Get("X-UR-InstanceId")
		headerTransportVersion := r.Header.Get("X-UR-TransportVersion")
		headerIpFamily := r.Header.Get(connect.HeaderIpFamily)

		transportVersion := 0
		if i, err := strconv.Atoi(headerTransportVersion); err == nil {
			transportVersion = i
		}

		bearerPrefix := "bearer "

		if len(bearerPrefix) < len(headerAuth) && strings.ToLower(headerAuth[:len(bearerPrefix)]) == bearerPrefix {
			jwt := headerAuth[len(bearerPrefix):]

			instanceId, err := server.ParseId(headerInstanceId)
			if err == nil {
				return &protocol.Auth{
					ByJwt:      jwt,
					InstanceId: instanceId.Bytes(),
					AppVersion: headerAppVersion,
					ClientInfo: session.ClientInfoFromHeader(r.Header).Json(),
					StreamLeaseVersion: func() uint32 {
						if r.Header.Get("X-UR-StreamLeaseVersion") == "1" {
							return 1
						}
						return 0
					}(),
					IpFamily:            ipFamilyIntentFromHeader(headerIpFamily),
					ResidentMoveVersion: residentMoveVersionFromHeader(r.Header.Get(HeaderResidentMoveVersion)),
				}, transportVersion
			} else {
				// Never the value: it is what a client sent, and an id written a
				// little wrong (a digit too many, no dashes and a stray byte) is
				// still the client's id but no scrubber recognizes it.
				glog.Infof("[c]bad header X-UR-InstanceId (%d bytes)\n", len(headerInstanceId))
			}
		}

		return nil, transportVersion
	}()

	// set once the auth, in the headers or the first frame, says who connects
	var keyExchange *server.KeyExchangeConnection
	refuseKeyExchange := func() bool {
		keyExchange = newKeyExchangeConnection(
			server.KeyExchangeTargetConnect,
			r.TLS,
			server.KeyExchangeTransportH1,
			residentTransportClientIp(clientAddress),
			session.ParseClientInfo(auth.ClientInfo, auth.AppVersion),
		)
		if !self.refuseKeyExchange(keyExchange) {
			return false
		}
		h1Observation.result = connectH1ResultKeyExchange
		return true
	}
	// refused before the 101, which every client takes as a failed dial
	if auth != nil && refuseKeyExchange() {
		writeConnectH1KeyExchangeRefusal(w)
		return
	}

	custom := connect.IsFramedUpgrade(r, connect.H1FramerProtocol)
	upgradeStart := time.Now()
	// Transfer Close ownership only after construction succeeds: a nil
	// concrete pointer assigned to this interface would pass its nil check.
	var ws connect.H1MessageConn
	var authEcho []byte
	defer func() {
		if ws != nil {
			ws.Close()
		}
	}()
	// decided once for either carrier, so a later switch of the Redis control
	// leaves this connection's wire as it is
	upgradeResponseHeader := connectH1TransportDelayResponseHeader(self.acceptTransportDelay(), auth != nil, r)
	// a client with post quantum on asks for the platform's proof, which the
	// 101 carries (platform_auth.go)
	upgradeResponseHeader = self.platformAuthUpgradeHeader(r, upgradeResponseHeader)
	// After a 101 that accepted the header, ws stamps and strips it on every
	// message, the out-of-band closes and keepalives included. The peer conn
	// only stamps and echoes and publishes nothing, so it needs no client id,
	// which the WebSocket upgrade precedes anyway.
	transportDelayed := false
	enableTransportDelay := func() {
		if delayed, ok := connect.NewTransportDelayH1PeerConn(ws, connect.Id{}); ok {
			ws = delayed
			transportDelayed = true
		}
	}
	if custom {
		if !self.settings.EnableH1Plus || !connect.H1PlusAvailable() {
			h1Observation.result = connectH1ResultUpgradeUnavailable
			http.Error(w, "upgrade unavailable", http.StatusUpgradeRequired)
			return
		}
		if err := connect.ValidateFramedUpgradeRequest(r, connect.H1FramerProtocol); err != nil {
			h1Observation.result = connectH1ResultUpgradeInvalid
			http.Error(w, "invalid upgrade", http.StatusBadRequest)
			return
		}
		if auth == nil {
			h1Observation.result = connectH1ResultAuthFrame
			connect.RecordH1PlusSelection(self.settings.H1PlusStats, time.Since(upgradeStart), &connect.HTTPUpgradeError{StatusCode: 401, Reason: "authorization", Terminal: true})
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	} else {
		upgrader := websocket.Upgrader{
			HandshakeTimeout: max(time.Nanosecond, time.Until(authDeadline)),
			ReadBufferSize:   4 * 1024,
			WriteBufferSize:  4 * 1024,
			// C4's allowlist in place of gorilla's same-host check
			// (session_admission_origin.go)
			CheckOrigin: self.settings.SessionAdmissionOrigin.admits,
		}

		batchResponseWriter := &connectH1BatchResponseWriter{ResponseWriter: w}
		websocketConn, upgradeErr := upgrader.Upgrade(batchResponseWriter, r, upgradeResponseHeader)
		if upgradeErr != nil {
			h1Observation.result = connectH1ResultUpgradeError
			return
		}
		ws = websocketConn
		h1Observation.upgraded = true
		enableTransportDelay()

		// enforce the message size limit on messages in
		// +4 for the framer's length header (the websocket carries the framed message).
		// a delayed conn adds its header to the WebSocket limit itself.
		ws.SetReadLimit(int64(self.settings.FramerSettings.MaxMessageLen + 4))

		if auth == nil {
			messageType, authFrameBytes, err := readConnectH1AuthWithDeadline(ws, time.Until(authDeadline))
			if err != nil {
				h1Observation.result = connectH1ResultAuthRead
				// server.Logger("TIMEOUT HA\n")
				return
			}
			if messageType != websocket.BinaryMessage {
				h1Observation.result = connectH1ResultAuthFrame
				return
			}

			message, err := connect.DecodeFrame(authFrameBytes)
			if err != nil {
				h1Observation.result = connectH1ResultAuthFrame
				return
			}
			var ok bool
			auth, ok = message.(*protocol.Auth)
			if !ok {
				h1Observation.result = connectH1ResultAuthFrame
				return
			}

			authEcho = append([]byte(nil), authFrameBytes...)
			if refuseKeyExchange() {
				_ = writeConnectH1KeyExchangeClose(ws, min(self.settings.WriteTimeout, time.Until(authDeadline)))
				return
			}
		}
	}
	// A WebSocket refusal follows its 101, so a refusal of the credential
	// itself closes it in band (transport_credential_refusal.go).
	rejectAuth := func(status int, err error) {
		if connectRequestCanceled(authCtx) {
			// The departure canceled the step in flight, which then reports an
			// unavailable dependency; from the lease even ErrAuthUnavailable,
			// so only the cause tells. No one reads a response or completes
			// the H1+ selection.
			h1Observation.result = connectH1ResultClientCanceled
			return
		}
		if authCtx.Err() != nil {
			status = http.StatusServiceUnavailable
		}
		refused := connectCredentialRefused(status)
		if refused {
			countConnectCredentialRefusal(h1Observation.carrier, auth.AppVersion)
		}
		if custom {
			connect.RecordH1PlusSelection(self.settings.H1PlusStats, time.Since(upgradeStart), &connect.HTTPUpgradeError{StatusCode: status, Reason: "authorization", Terminal: status != http.StatusServiceUnavailable})
			message := "unauthorized"
			if status == http.StatusServiceUnavailable {
				message = "Service temporarily unavailable."
			}
			http.Error(w, message, status)
			return
		}
		if refused && ws != nil {
			code := connectCredentialRefusalCloseCode(err)
			// a header-auth client without stream leases cannot read the close
			// and redials at once; the hold takes the socket and closes it later
			// (transport_refusal_hold.go)
			if len(authEcho) == 0 && auth.StreamLeaseVersion == 0 && self.refusalHold.hold(ws, code) {
				ws = nil
				return
			}
			writeConnectAuthorizationClose(ws, code)
		}
	}

	var byJwt *session.ByJwt
	var instanceId server.Id
	var authErr error
	authStatus := connectH1AuthenticationStatus(authCtx, func() (int, error) {
		// Auth failures are client-driven and unbounded in rate, so they are
		// counted in the jwt package rather than logged per occurrence.
		var err error
		// the token is counted by the app its auth declares
		// (urnetwork_auth_jwt_app_verifications_total)
		verificationCtx := session.WithVerificationClientInfo(authCtx, func() session.ClientInfo {
			return session.ParseClientInfo(auth.ClientInfo, auth.AppVersion)
		})
		byJwt, err = session.ParseByJwtForAudience(verificationCtx, auth.ByJwt, session.ByJwtAudienceConnect)
		if err != nil {
			h1Observation.result = connectH1ResultJwtRefused
			if glog.V(1) {
				glog.Infof("[t]auth jwt err = %s\n", err)
			}
			authErr = err
			return http.StatusUnauthorized, err
		}
		if byJwt.ClientId == nil {
			h1Observation.result = connectH1ResultClientMissing
			return http.StatusForbidden, nil
		}
		var status int
		instanceId, status, err = connectClientAuthentication(
			session.WithStateQuerySource(authCtx, session.StateQueryConnectH1), byJwt, auth.InstanceId)
		if status != 0 {
			h1Observation.result = connectH1ResultStateRefused
		}
		if status == http.StatusUnauthorized {
			if glog.V(1) {
				glog.Infof("[t]inactive auth jwt: %s\n", err)
			}
		}
		authErr = err
		return status, err
	})
	if authStatus != 0 {
		if authStatus == http.StatusServiceUnavailable {
			h1Observation.result = connectH1ResultAuthDependency
		}
		rejectAuth(authStatus, authErr)
		return
	}
	clientId := *byJwt.ClientId
	var authorizationCloseCode atomic.Int32
	// a compulsory move's deadline closes this transport with the moved close
	// (transport_moved_close.go); an authorization close takes precedence
	var movedCloseRequested atomic.Bool
	// the typed close the sole writer sends before the socket closes
	writeTypedClose := func() bool {
		if code := int(authorizationCloseCode.Load()); code != 0 {
			writeConnectAuthorizationClose(ws, code)
			return true
		}
		if movedCloseRequested.Load() {
			_ = writeConnectH1Moved(ws, self.settings.WriteTimeout)
			return true
		}
		return false
	}
	writerStarted := false
	// Retirement can arrive just after 101, before the serving writer exists.
	// In that interval the handler is still the sole write owner.
	defer func() {
		if !writerStarted && ws != nil {
			writeTypedClose()
		}
	}()
	connectionId := server.NewId()
	// the lease closes with the code of a definitive refusal, and so does an
	// api removal (CLIENTCLOSE.md)
	closeAuthorization := func(code int) {
		authorizationCloseCode.Store(int32(code))
		handleCancel()
	}
	self.exchange.registerConnectionWithMovedClose(clientId, connectionId, handleCancel, func() {
		movedCloseRequested.Store(true)
		h1Observation.close(connectH1CloseMoved)
		handleCancel()
	})
	self.exchange.registerConnectionAuthorizationClose(connectionId, closeAuthorization)
	if self.settings.testingConnectionEnded != nil {
		defer self.settings.testingConnectionEnded(clientId)
	}
	defer self.exchange.unregisterConnection(clientId, connectionId)
	if self.settings.testingBeforeAuthorizationLease != nil {
		self.settings.testingBeforeAuthorizationLease(handleCtx, byJwt)
	}
	// the lease's final check before admission is one of the handshake's queries
	lease, leaseErr := session.StartConnectionAuthorizationLease(
		session.WithStateQuerySource(handleCtx, session.StateQueryConnectH1), byJwt, connectionId, auth.StreamLeaseVersion, self.exchange.timerSweep, closeAuthorization)
	if leaseErr != nil {
		h1Observation.result = connectH1ResultStateRefused
		status := http.StatusUnauthorized
		if connectAuthDependencyUnavailable(leaseErr) {
			status = http.StatusServiceUnavailable
			h1Observation.result = connectH1ResultAuthDependency
		}
		rejectAuth(status, leaseErr)
		return
	}
	if self.settings.testingAfterAuthorizationLease != nil {
		self.settings.testingAfterAuthorizationLease(byJwt, lease)
	}
	// the lease publishes the connection's authority; its Close stops the
	// renewals and then retires it (session.StartConnectionAuthorizationLease)
	defer lease.Close()
	if self.exchange.keyEventSubscriber != nil {
		remove := self.exchange.keyEventSubscriber.AddSessionListener(byJwt.NetworkId, lease.Recheck, nil)
		defer remove()
	}
	observation := session.NewLocalClientSession(handleCtx, clientAddress, byJwt)
	observation.ClientInfo = session.ParseClientInfo(auth.ClientInfo, auth.AppVersion)
	observation.ObserveAuthenticatedUse()
	observation.Cancel()

	if custom {
		if connectRequestCanceled(authCtx) {
			// a departure after authorization: write no 101 and record no
			// selection for an upgrade the client left
			h1Observation.result = connectH1ResultClientCanceled
			return
		}
		conn, upgradeErr := connect.AcceptFramedUpgradeWithHeader(w, r, connect.H1FramerProtocol, max(time.Nanosecond, min(self.settings.WriteTimeout, time.Until(authDeadline))), upgradeResponseHeader)
		connect.RecordH1PlusSelection(self.settings.H1PlusStats, time.Since(upgradeStart), upgradeErr)
		if upgradeErr != nil {
			h1Observation.result = connectH1ResultUpgradeError
			return
		}
		framedConn, framedErr := connect.NewFramedMessageConn(conn, connect.H1FramerProtocol, self.settings.FramerSettings.MaxMessageLen, self.settings.H1PlusStats)
		if framedErr != nil {
			h1Observation.result = connectH1ResultUpgradeError
			conn.Close()
			return
		}
		ws = framedConn
		h1Observation.upgraded = true
		enableTransportDelay()
	}

	if len(authEcho) > 0 {
		if err := echoConnectH1AuthWithDeadline(ws, min(self.settings.WriteTimeout, time.Until(authDeadline)), authEcho); err != nil {
			h1Observation.result = connectH1ResultAuthEcho
			return
		}
	}
	if authCtx.Err() != nil {
		h1Observation.result = connectH1ResultAuthDeadline
		if connectRequestCanceled(authCtx) {
			h1Observation.result = connectH1ResultClientCanceled
		}
		return
	}
	// Retire the authentication timer before publishing serving ownership.
	// Its deadline must never become the resident or financial-control lifetime.
	authCancel()
	h1Observation.admit()
	self.countKeyExchange(keyExchange)

	// the declared family rides with the connection record; the observed
	// family is re-derived from the same address at the model
	ipVersion, ipFamilyIntent := connectionIpFamily(clientId, clientAddress, auth)

	// the header, or the frame field of a first-frame auth
	provideIntent := provideIntentFromHeader(r.Header) || auth.ProvideIntent
	edge := ResidentTransportEdge{
		ResidentMoveVersion: max(
			residentMoveVersionFromHeader(r.Header.Get(HeaderResidentMoveVersion)),
			auth.ResidentMoveVersion,
		),
		Carrier:       ResidentCarrierH1,
		IpFamily:      residentTransportIpFamily(ipVersion),
		ProvideIntent: provideIntent,
		ClientIp:      residentTransportClientIp(clientAddress),
	}
	defer trackProvideIntentConnection(connectTransportH1, provideIntent)()

	c := func() {
		announceTimeout := time.Duration(0)
		if self.serviceTransitionTime.Before(time.Now()) {
			// the service has transitioned all the connections from the old to new
			// now we delay the announcement to make sure the transport is stable
			announceTimeout = self.settings.ConnectionAnnounceTimeout
		}
		var testConfig *TestConfig
		if self.settings.ConnectionTestConfig != nil {
			testConfig = self.settings.ConnectionTestConfig
		} else if transportVersion < 2 {
			testConfig = V0TestConfig()
		} else {
			testConfig = DefaultTestConfig()
		}
		// the writer sends the client limit exceeded close for the first request
		kickRequest := make(chan string, 1)
		kickClientLimit := func(cause string) {
			select {
			case kickRequest <- cause:
			default:
			}
		}

		var providerIntentCheck *providerIntentCheck
		if provideIntent {
			providerIntentCheck = newProviderIntentCheck(
				handleCtx,
				byJwt.NetworkId,
				clientId,
				observation.ClientInfo.AppVersion,
				connectTransportH1,
				&self.settings.ProviderIntentCheckSettings,
				self.exchange.timerSweep,
			)
			if !providerIntentCheck.Start() {
				h1Observation.close(connectH1CloseClientLimit)
				// over the client limit: no worker writes yet
				countClientLimitKick(connectTransportH1, clientLimitKickCauseProviderIntent)
				writeConnectH1ClientLimitExceeded(ws, self.settings.WriteTimeout)
				return
			}
		}

		announce := newConnectionAnnounceWithReconcile(
			handleCtx,
			handleCancel,
			byJwt.NetworkId,
			clientId,
			clientAddress,
			ipFamilyIntent,
			auth.AppVersion,
			provideIntent,
			self.handlerId,
			self.connectionReconcile,
			announceTimeout,
			testConfig,
			&self.settings.ConnectionAnnounceSettings,
		)
		defer finishConnectionAnnounce(announce)

		admission := ResidentTransportAdmission{
			ProvideIntent: provideIntent,
		}
		if !provideIntent {
			// an intent connection's check owns its kick
			admission.ClientLimitExceeded = func() {
				kickClientLimit(clientLimitKickCauseConcurrentClientLimit)
			}
		}
		residentTransport := NewResidentTransportWithEdge(
			handleCtx,
			self.exchange,
			clientId,
			instanceId,
			connect.TransferCarrierProperties{},
			admission,
			edge,
		)
		var workers connectHandlerWorkers
		writerDone := make(chan struct{})
		defer finishH1ConnectHandlerWorkers(&workers, func() {
			if h1RelayLineageTraceEnabled {
				beginH1RelayLineage("edge_h1_close", clientId, connectionId, nil, 0, 0)
			}
			handleCancel()
			residentTransport.Close()
			// The sole writer sends the typed close before the socket owner tears
			// down reads. A blocked peer still cannot hold retirement indefinitely.
			var authorizationWriterDone <-chan struct{}
			if writerStarted && (authorizationCloseCode.Load() != 0 || movedCloseRequested.Load()) {
				authorizationWriterDone = writerDone
			}
			closeH1AuthorizationSocket(authorizationWriterDone, func() { _ = ws.Close() })
		})
		workers.start(func() {
			defer handleCancel()
			residentTransport.Run()
			h1Observation.close(connectH1CloseResident)
		})
		if providerIntentCheck != nil {
			workers.start(func() {
				if !providerIntentCheck.Run() {
					kickClientLimit(clientLimitKickCauseProviderIntent)
				}
			})
		}

		pingTracker := NewPingTracker(self.settings.PingTrackerCount)

		workers.start(func() {
			defer handleCancel()

			var speedTest *SpeedTest

			for {

				messageType, message, err := readConnectH1PooledWithDeadline(ws, self.settings.ReadTimeout, int64(self.settings.FramerSettings.MaxMessageLen+4))
				var trace h1RelayLineageSpan
				if h1RelayLineageTraceEnabled {
					trace = beginH1RelayLineage("edge_h1_read", clientId, connectionId, message, residentTransport.send.len(), residentTransport.send.capacity())
				}
				if err != nil {
					h1Observation.readError(err)
					if h1RelayLineageTraceEnabled {
						trace.end("edge_h1_read_error", false, 0, 0)
					}
					// glog.Errorf("[t]read err = %s\n", err)
					if connectionId := announce.ConnectionId(); connectionId != nil {
						model.ClientError(handleCtx, byJwt.NetworkId, clientId, *connectionId, "read", err)
					}
					return
				}

				switch messageType {
				case websocket.BinaryMessage:

					// reliability tracking
					announce.ReceiveMessage(ByteCount(len(message)))

					if len(message) <= 16 {
						if len(message) == 0 {
							// ping
							pingTracker.ReceivePing()
						} else if len(message) == 5 {
							switch message[0] {
							case connect.TransportControlSpeedStart:
								speedTest = &SpeedTest{
									TestId: binary.BigEndian.Uint32(message[1:5]),
								}
							case connect.TransportControlSpeedStop:
								announce.ReceiveSpeed(speedTest)
								speedTest = nil
							}
						} else if len(message) == 16 {
							// latency response
							if testId, err := server.IdFromBytes(message); err == nil {
								announce.ReceiveLatency(&LatencyTest{
									TestId: testId,
								})
							}
						}
						connect.MessagePoolReturn(message)
						continue
					}
					// during a speed test only the test's echoed probes count.
					// The client also echoes the user frames written between
					// the probes, and keeps sending its own; every frame still
					// continues to the resident, so the test runs in parallel.
					if speedTest != nil && isSpeedTestProbe(message, speedTest.TestId) {
						speedTest.TotalByteCount += model.ByteCount(len(message))
					}

					pingTracker.Receive()

					messageByteCount := len(message)
					// a handoff that waits censors the echo of the client's next
					// write, which waited in the socket for a reason on this
					// side (connect DELAY.md §4.2)
					var handoffStartTime time.Time
					if transportDelayed {
						handoffStartTime = time.Now()
					}
					sendResult := residentTransport.sendReceivedMessage(
						handleCtx.Done(),
						message,
						connect.CarrierReliabilityReliable,
					)
					if transportDelayed {
						connect.NoteTransportDelayHandoff(ws, time.Since(handoffStartTime))
					}
					if h1RelayLineageTraceEnabled {
						trace.end("edge_h1_admit", sendResult == pooledMessageSendDelivered, residentTransport.send.len(), residentTransport.send.capacity())
					}
					if sendResult == pooledMessageSendDone {
						return
					}
					if sendResult == pooledMessageSendDropped {
						recordReceiveQueueDrop(receiveQueueBoundaryConnectH1, messageByteCount)
					}
					if sendResult == pooledMessageSendDelivered {
						if glog.V(2) {
							glog.Infof("[rtr] <-%s\n", clientId)
						}
					}
				}
			}
		})

		writerStarted = true
		workers.start(func() {
			defer close(writerDone)
			defer handleCancel()
			defer writeTypedClose()

			recordWriteError := func(err error) {
				h1Observation.close(connectH1CloseWriteError)
				// A WebSocket deadline or partial write is terminal; the Transfer
				// sequence retries each logical message over a replacement route.
				if connectionId := announce.ConnectionId(); connectionId != nil {
					model.ClientError(handleCtx, byJwt.NetworkId, clientId, *connectionId, "write", err)
				}
			}
			write := func(message []byte, returnToPool bool) error {
				if returnToPool {
					defer connect.MessagePoolReturn(message)
				}
				err := setConnectH1WriteDeadline(ws, self.settings.WriteTimeout)
				if err == nil {
					err = ws.WriteMessage(websocket.BinaryMessage, message)
				}
				if err != nil {
					recordWriteError(err)
					return err
				}
				announce.SendMessage(ByteCount(len(message)))
				if glog.V(2) {
					glog.Infof("[ts] ->%s\n", clientId)
				}
				return nil
			}

			// the client limit exceeded close ends the writer and the connection
			writeKick := func(cause string) {
				h1Observation.close(connectH1CloseClientLimit)
				countClientLimitKick(connectTransportH1, cause)
				if err := writeConnectH1ClientLimitExceeded(ws, self.settings.WriteTimeout); err != nil {
					recordWriteError(err)
				}
			}

			writeBatchConn := connectH1WriteBatchForConn(ws.UnderlyingConn())
			writeUser := func(message []byte, ok bool) bool {
				open, err := writeConnectH1UserReadyBatch(
					handleCtx,
					ws,
					writeBatchConn,
					residentTransport.receive,
					message,
					ok,
					self.settings.WriteTimeout,
					func(sentByteCount ByteCount) {
						announce.SendMessage(sentByteCount)
						if glog.V(2) {
							glog.Infof("[ts] ->%s\n", clientId)
						}
					},
				)
				if err != nil {
					recordWriteError(err)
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
				if 0 < speedTestChunksRemaining {
					// drive the speed test in parallel with user traffic.
					// each iteration writes exactly one chunk (guaranteed
					// forward progress on the test even under heavy user
					// traffic), then opportunistically drains any pending
					// user messages before returning to the top.
					select {
					case <-handleCtx.Done():
						return
					case <-residentTransport.Done():
						return
					case cause := <-kickRequest:
						writeKick(cause)
						return
					default:
					}
					cryptorand.Read(chunk)
					setSpeedTestProbeHeader(chunk, speedTestId)
					chunkCopy := connect.MessagePoolCopy(chunk)
					if write(chunkCopy, true) != nil {
						return
					}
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
					case <-handleCtx.Done():
						return
					case <-residentTransport.Done():
						return
					default:
					}
					if message, result := residentTransport.receive.tryReceive(); result != messageQueueEmpty {
						if !writeUser(message, result == messageQueueReceived) {
							return
						}
					}
					continue
				}

				// fast path without arming the ping timer. A pending kick is
				// checked first, so continuous traffic cannot starve it.
				select {
				case cause := <-kickRequest:
					writeKick(cause)
					return
				default:
				}
				if message, result := residentTransport.receive.tryReceive(); result != messageQueueEmpty {
					if !writeUser(message, result == messageQueueReceived) {
						return
					}
					continue
				}

				resetConnectPingTimer(pingTimer, self.settings.heartbeatInterval(pingTracker), server.TimerCensusSiteH1PingTimer)
				select {
				case <-handleCtx.Done():
					return
				case <-residentTransport.Done():
					return
				case cause := <-kickRequest:
					writeKick(cause)
					return
				case message, ok := <-residentTransport.receive.head():
					residentTransport.receive.received()
					if !writeUser(message, ok) {
						return
					}

				case <-pingTimer.C:
					if write(make([]byte, 0), false) != nil {
						return
					}
				case latencyTest := <-announce.PendingLatencyTest:
					if announce.SendLatency(latencyTest) {
						message := latencyTest.TestId.Bytes()
						if write(message, false) != nil {
							return
						}
					}
				case speedTest := <-announce.PendingSpeedTest:
					// client should echo control values and packets in speed test mode.
					// after starting, the writer interleaves chunk writes with
					// user traffic above so user packets aren't blocked. on the
					// reader side, only the echoed probes of the test count
					// toward its total.

					if announce.SendSpeed(speedTest) {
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
		})

		select {
		case <-handleCtx.Done():
			if self.ctx.Err() != nil {
				h1Observation.close(connectH1CloseHandlerCanceled)
			}
			return
		}
	}
	if glog.V(2) {
		server.Trace(
			fmt.Sprintf("[t]connect %s", clientId),
			c,
		)
	} else {
		c()
	}
}

// note warp currently does not load balance h3 at nginx
// it passes the quic stream to exactly one service (connect)
// all tls is handled by this server

func (self *ConnectHandler) runH3() {
	_ = self.listenH3(
		connectListenerKey{
			transport: connectListenerTransportH3,
			port:      self.settings.ListenH3Port,
		},
		self.h3PacketConn,
	)
}

func (self *ConnectHandler) listenH3(
	key connectListenerKey,
	preboundPacketConn net.PacketConn,
) error {
	return self.listenQuic(
		key,
		preboundPacketConn,
		func(packetConn net.PacketConn) (net.PacketConn, error) {
			if self.settings.EnableProxyProtocol {
				packetConn = NewPpPacketConn(packetConn, DefaultWarpPpSettings())
			}
			return packetConn, nil
		},
	)
}

func (self *ConnectHandler) runH3Dns() {
	_ = self.listenH3Dns(
		connectListenerKey{
			transport: connectListenerTransportH3Dns,
			port:      self.settings.ListenDnsPort,
		},
		self.dnsPacketConn,
	)
}

func (self *ConnectHandler) listenH3Dns(
	key connectListenerKey,
	preboundPacketConn net.PacketConn,
) error {
	return self.listenQuic(
		key,
		preboundPacketConn,
		self.newDnsPacketTranslation,
	)
}

// A dns listener's socket as QUIC reads it: PROXY-unwrapped where EnableProxyProtocol is, then WhoDis's decode53
// translation over DnsTlds (h3DnsTranslationSettings), which hands every query that is not WhoDis's to
// DnsOtherHandler's handler for this socket, or drops it while there is none.
func (self *ConnectHandler) newDnsPacketTranslation(packetConn net.PacketConn) (net.PacketConn, error) {
	if self.settings.EnableProxyProtocol {
		packetConn = NewPpPacketConn(packetConn, DefaultWarpPpSettings())
	}
	ptSettings := h3DnsTranslationSettings(self.settings)
	if self.settings.DnsOtherHandler != nil {
		ptSettings.DnsOtherHandler = self.settings.DnsOtherHandler(packetConn)
	}
	return connect.NewPacketTranslation(
		self.ctx,
		connect.PacketTranslationModeDecode53,
		packetConn,
		ptSettings,
	)
}

// The decode53 translation settings of the h3dns listener: the settings'
// tlds, or connect.DefaultDnsListenerTlds when they name none.
func h3DnsTranslationSettings(settings *ConnectHandlerSettings) *connect.PacketTranslationSettings {
	ptSettings := connect.DefaultPacketTranslationSettings()
	ptSettings.DnsTlds = settings.DnsTlds
	if len(ptSettings.DnsTlds) == 0 {
		ptSettings.DnsTlds = connect.DefaultDnsListenerTlds()
	}
	return ptSettings
}

// The tlds the h3dns listener decodes, as h3DnsTranslationSettings reads them, each a fully qualified name: the
// names dnsedge's roots may not overlap (dnsedge.go).
func h3DnsListenerTlds(settings *ConnectHandlerSettings) []string {
	tlds := []string{}
	for _, tld := range h3DnsTranslationSettings(settings).DnsTlds {
		tlds = append(tlds, string(tld))
	}
	return tlds
}

func (self *ConnectHandler) listenQuic(
	key connectListenerKey,
	preboundPacketConn net.PacketConn,
	connTransform func(net.PacketConn) (net.PacketConn, error),
) error {
	handleCtx, handleCancel := context.WithCancel(self.ctx)

	defer handleCancel()

	quicConfig := newConnectQuicConfig(self.settings, self.quicWindowBudget)

	// type clientConfig struct {
	// 	tlsConfig *tls.Config
	// 	err error
	// }
	// clientConfigs := map[string]*clientConfig{}

	tlsConfig := &tls.Config{
		GetConfigForClient: self.transportTls.GetTlsConfigForClient,
	}

	serverConn := preboundPacketConn
	listenAddress := ""
	if serverConn == nil {
		listenIpv4, _, listenPort := server.RequireListenIpPort(key.port)
		listenAddress = net.JoinHostPort(listenIpv4, strconv.Itoa(listenPort))

		reusePort := false
		listenConfig := net.ListenConfig{}
		if reusePort {
			listenConfig.Control = server.SoReusePort
		}

		var err error
		serverConn, err = listenConfig.ListenPacket(
			handleCtx,
			"udp",
			listenAddress,
		)
		if err != nil {
			return &connectListenerError{stage: "bind", err: err}
		}
	} else {
		listenAddress = serverConn.LocalAddr().String()
	}
	defer serverConn.Close()
	packetConn, err := connTransform(serverConn)
	if err != nil {
		return &connectListenerError{stage: "transform", err: err}
	}
	defer packetConn.Close()
	quicTransport := self.NewQuicTransport(packetConn)
	defer quicTransport.Close()
	// each connection's close leaves before the transport's
	servedConns := newQuicConns(0)
	defer servedConns.close(self.settings.WriteTimeout)
	listener, err := quicTransport.ListenEarly(tlsConfig, quicConfig)
	if err != nil {
		return &connectListenerError{stage: "listen_early", err: err}
	}
	defer listener.Close()
	self.setListenerUp(key, true)
	defer self.setListenerUp(key, false)
	glog.Infof("[c]h3 listener up transport=%s port=%d address=%s\n", key.transport, key.port, listenAddress)

	for {
		if glog.V(2) {
			glog.Infof("[c]h3 wait to accept connection %s\n", listenAddress)
		}
		conn, err := listener.Accept(handleCtx)
		if err != nil {
			return &connectListenerError{stage: "accept", err: err}
		}

		glog.Infof("[c]h3 accept connection %s\n", listenAddress)
		removeServedConn := servedConns.add(conn)
		if !self.startHandle(func() {
			defer removeServedConn()
			self.serveQuicConn(conn, listenAddress, residentCarrierForQuicListener(key.transport))
		}) {
			conn.CloseWithError(0, "")
			return handleCtx.Err()
		}
	}
}

// Serves one accepted QUIC connection on the caller's goroutine and closes it
// on return. Admission is the caller's: the handler's own listener holds a
// started worker for it, and HandleQuicConn takes one for an external
// dispatch. carrier is the listener's, which the resident sees.
func (self *ConnectHandler) serveQuicConn(conn *quic.Conn, listenAddress string, carrier ResidentCarrier) {
	// Declared before the close so it runs after it: releasing the connection's
	// granted window while it could still attempt an increase would leave that
	// increase charged to the aggregate with nothing left to release it.
	defer self.quicWindowBudget.release(conn)
	defer conn.CloseWithError(0, "")

	err := self.connectQuicWithCarrier(conn, carrier)
	if err != nil {
		glog.Infof("[c]h3 connection exited %s err = %s\n", listenAddress, err)
	} else {
		glog.Infof("[c]h3 connection exited %s\n", listenAddress)
	}
}

// HandleQuicConn serves one connection accepted by an external listener and
// returns when it is finished, reporting false when the handler is closing.
// The alt front terminates QUIC on its own sockets and dispatches by sni, so
// this is the same admission and teardown the handler's own listener applies,
// without its accept loop. carrier is the front listener's, which the resident
// sees (MOVE.md §5.5): ResidentCarrierH3 for plain QUIC, ResidentCarrierH3Dns
// under the dns translation.
func (self *ConnectHandler) HandleQuicConn(conn *quic.Conn, carrier ResidentCarrier) bool {
	if !self.beginHandle() {
		conn.CloseWithError(0, "")
		return false
	}
	defer self.endHandle()
	self.serveQuicConn(conn, conn.LocalAddr().String(), carrier)
	return true
}

// The certificate source this handler loaded. An external listener that
// terminates TLS for the same connections shares it, so one certificate cache
// and one allowed-host policy stand behind every front.
func (self *ConnectHandler) TransportTls() *server.TransportTls {
	return self.transportTls
}

// NewQuicConfig returns the server half of the H3 configuration, including this
// handler's shared receive window aggregate. An external listener for the same
// handler must not build a second, drifting one.
func (self *ConnectHandler) NewQuicConfig() *quic.Config {
	return newConnectQuicConfig(self.settings, self.quicWindowBudget)
}

// NewQuicTransport returns a QUIC transport on conn whose handshakes count
// against this handler's unvalidated-handshake limit. An external listener for
// the same handler must not build an unbounded one.
func (self *ConnectHandler) NewQuicTransport(conn net.PacketConn) *quic.Transport {
	transport := &quic.Transport{Conn: conn}
	if limit := self.quicHandshakeLimit; limit != nil {
		transport.VerifySourceAddress = limit.verifySourceAddress
		transport.ConnContext = limit.connContext
	}
	return transport
}

// Reads one pooled H3 authentication frame and lends its exact wire bytes to
// the callback. The frame is returned on every decode and callback result.
type connectQuicDeadlineReader interface {
	io.Reader
	SetReadDeadline(time.Time) error
}

type connectQuicDeadlineWriter interface {
	io.Writer
	SetWriteDeadline(time.Time) error
}

// Frames the H3 stream after authentication: the connect Framer on the legacy
// wire, or the connection's connect.TransportDelayH3 when its auth response
// accepted the delay header (connect DELAY.md §11). Auth frames always use the
// Framer.
type connectQuicStreamFraming interface {
	Read(r io.Reader) ([]byte, error)
	WriteBatchWithStorage(w io.Writer, messages [][]byte, storage []byte) error
}

func withConnectQuicAuthFrameWithDeadline(
	framer *connect.Framer,
	stream connectQuicDeadlineReader,
	timeout time.Duration,
	use func(auth *protocol.Auth, authFrameBytes []byte) error,
) error {
	if err := stream.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	return withConnectQuicAuthFrame(framer, stream, use)
}

func readConnectQuicFrameWithDeadline(framing connectQuicStreamFraming, stream connectQuicDeadlineReader, timeout time.Duration) ([]byte, error) {
	if err := stream.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	return framing.Read(stream)
}

func writeConnectQuicAuthWithDeadline(framer *connect.Framer, stream connectQuicDeadlineWriter, timeout time.Duration, frame []byte) error {
	if err := stream.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	return framer.Write(stream, frame)
}

// Answers one H3 auth request and reports the lanes it negotiated. A response
// that accepts neither DATAGRAM nor the delay header echoes the request's raw
// frame byte for byte, which preserves old-client behavior: a new client
// talking to an old server sees both accepted versions 0 and falls back.
// Accepting either encodes the response, since the raw echo would leave its
// accepted fields 0. acceptTransportDelay is the server's policy; a request
// declaring provide intent is never accepted. write borrows the frame for the
// call.
func writeConnectQuicAuthResponse(
	auth *protocol.Auth,
	authFrameBytes []byte,
	enableH3Datagrams bool,
	localQuicSupport bool,
	remoteQuicSupport bool,
	acceptTransportDelay bool,
	write func(responseFrameBytes []byte) error,
) (useH3Datagrams bool, useTransportDelay bool, err error) {
	var authResponse *protocol.Auth
	authResponse, useH3Datagrams = connect.AcceptH3DatagramAuthOffer(
		auth,
		enableH3Datagrams,
		localQuicSupport,
		remoteQuicSupport,
	)
	useTransportDelay = connect.AcceptTransportDelayH3Offer(auth, authResponse, acceptTransportDelay)
	if !useH3Datagrams && !useTransportDelay {
		return false, false, write(authFrameBytes)
	}
	responseBytes, err := connect.EncodeFrame(authResponse, connect.DefaultProtocolVersion)
	if err != nil {
		return false, false, err
	}
	defer connect.MessagePoolReturn(responseBytes)
	return useH3Datagrams, useTransportDelay, write(responseBytes)
}

// The batch owner releases all gathered messages on every result, including a
// rejected deadline. Accounting only observes a completed write.
// Copies a message whose pool root would hold more of the hybrid stream
// queue's byte budget than maxByteCount allows into a compact root, when its
// bytes fit one. Takes message, and the caller owns the returned message. The
// source is only read, so a read-only share a resident's sender still retains
// comes through unchanged.
func compactConnectH3HybridStreamMessage(message []byte, maxByteCount int) []byte {
	if maxByteCount < connect.H3HybridStreamRetainedByteCount(message) &&
		len(message) <= maxByteCount-connect.MessagePoolMetaByteCount {
		compactMessage := connect.MessagePoolCopy(message)
		connect.MessagePoolReturn(message)
		return compactMessage
	}
	return message
}

func writeConnectQuicBatchWithDeadline(
	framing connectQuicStreamFraming,
	stream connectQuicDeadlineWriter,
	timeout time.Duration,
	messages [][]byte,
	storage []byte,
	release func([]byte),
	record func([]byte),
) error {
	defer func() {
		for _, message := range messages {
			release(message)
		}
	}()
	if err := stream.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if err := framing.WriteBatchWithStorage(stream, messages, storage); err != nil {
		return err
	}
	for _, message := range messages {
		record(message)
	}
	return nil
}

func writeConnectQuicHeartbeatWithDeadline(framing connectQuicStreamFraming, stream connectQuicDeadlineWriter, timeout time.Duration, storage []byte) error {
	if err := stream.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	return framing.WriteBatchWithStorage(stream, [][]byte{nil}, storage)
}

func withConnectQuicAuthFrame(
	framer *connect.Framer,
	reader io.Reader,
	use func(auth *protocol.Auth, authFrameBytes []byte) error,
) error {
	return withObservedConnectQuicAuthFrame(framer, reader, nil, use)
}

// Reads one pooled H3 authentication frame and exposes its borrowed bytes to
// an optional deterministic ownership observer before protocol decoding.
func withObservedConnectQuicAuthFrame(
	framer *connect.Framer,
	reader io.Reader,
	observe func(authFrameBytes []byte),
	use func(auth *protocol.Auth, authFrameBytes []byte) error,
) error {
	authFrameBytes, err := framer.Read(reader)
	if err != nil {
		return err
	}
	defer connect.MessagePoolReturn(authFrameBytes)
	if observe != nil {
		observe(authFrameBytes)
	}

	message, err := connect.DecodeFrame(authFrameBytes)
	if err != nil {
		return err
	}
	auth, ok := message.(*protocol.Auth)
	if !ok {
		return fmt.Errorf("expected auth frame, got %T", message)
	}
	return use(auth, authFrameBytes)
}

// The error connectQuic returns for a connection a draining exchange refused.
var errConnectQuicDraining = errors.New("connect is draining")

// A draining exchange admits no new client transport on any QUIC carrier (H3,
// DNS-carried H3 and the alt front), as the H1 handler answers 503, so the
// client redials to a sibling instead of holding the drain open (MOVE.md
// §2.3). The refusal precedes the handshake wait and every admission charge.
func (self *ConnectHandler) refuseQuicWhileDraining(conn *quic.Conn) bool {
	// admission tests drive connectQuic on a handler without an exchange
	if self.exchange == nil || !self.exchange.settings.EnableDrainCoordination || !self.exchange.IsDraining() {
		return false
	}
	drainRefusalsCounter.WithLabelValues(drainRefusalCarrierQuic).Inc()
	_ = conn.CloseWithError(0, "draining")
	return true
}

// Serves one QUIC connection of unknown carrier.
func (self *ConnectHandler) connectQuic(conn *quic.Conn) error {
	return self.connectQuicWithCarrier(conn, ResidentCarrierUnknown)
}

func (self *ConnectHandler) connectQuicWithCarrier(conn *quic.Conn, carrier ResidentCarrier) error {
	if self.refuseQuicWhileDraining(conn) {
		return errConnectQuicDraining
	}
	handleCtx, handleCancel := context.WithCancel(self.ctx)
	// H3, DNS-carried H3 and externally dispatched QUIC share this bounded
	// admission path. Accepting the first stream consumes the same auth budget.
	authCtx, authCancel := context.WithTimeout(handleCtx, self.settings.ReadTimeout)
	defer authCancel()
	authDeadline, _ := authCtx.Deadline()
	var connectionWorkers connectHandlerWorkers
	defer func() {
		handleCancel()
		conn.CloseWithError(0, "")
		connectionWorkers.wait()
	}()

	connectionWorkers.start(func() {
		defer handleCancel()
		select {
		case <-conn.Context().Done():
		case <-handleCtx.Done():
		}
	})

	// find the client ip:port from the addr
	clientAddress := conn.RemoteAddr().String()

	if addrPort, err := server.ParseClientAddress(clientAddress); err != nil {
		return err
	} else if AllowOnlyIpv4 && !addrPort.Addr().Is4() {
		return fmt.Errorf("Only IPv4 is supported.")
	}

	// Admission charges the source's counters only after the handshake proves
	// the source receives packets at its address. Data the client sent in
	// 0-RTT waits in the connection's receive window until then.
	if err := AwaitQuicHandshake(authCtx, conn); err != nil {
		return err
	}
	// a client with post quantum on asks for the platform's proof on a
	// stream of its own (platform_auth.go)
	self.servePlatformAuthQuic(conn, carrier)

	rateLimit, err := NewConnectionRateLimit(
		authCtx,
		clientAddress,
		self.handlerId,
		&self.settings.ConnectionRateLimitSettings,
	)
	if err != nil {
		glog.Infof("[t]rate limit init err = %s\n", err)
		return err
	}
	err, disconnect := rateLimit.Admit()
	defer disconnect()
	noteConnectRateLimitOpen(connectTransportH3, rateLimit.OpenErr())
	noteConnectExtenderAdmission(connectTransportH3, rateLimit, err)
	if err != nil {
		var limitErr *server.ConnectionRateLimitError
		if errors.As(err, &limitErr) {
			noteConnectRateLimitRefusal(connectTransportH3, limitErr)
			// at once, with the code the front's connection cap closes with: a
			// client waits on it before its next dial, where one kept waiting
			// for its auth answer only times out and holds this connection
			_ = conn.CloseWithError(frontQuicErrorCodeRateLimited, "too many connections")
		} else if glog.V(1) {
			// the connection ended while its counters were charged
			glog.Infof("[t]rate limit err = %s\n", err)
		}
		return err
	}

	stream, err := conn.AcceptStream(authCtx)
	if err != nil {
		return err
	}

	// an api name never reaches this handler: the alt front dispatches by sni
	// before the connection is offered here, and behind the lb this listener
	// only ever carries connect

	framer := connect.NewFramer(self.settings.FramerSettings)

	var byJwt *session.ByJwt
	var clientId server.Id
	var instanceId server.Id
	var connectionId server.Id
	ipVersion := 0
	ipFamilyIntent := 0
	residentMoveVersion := uint32(0)
	appVersion := ""
	clientInfo := session.UnknownClientInfo()
	var lease *session.AuthorizationLease
	provideIntent := false
	useH3Datagrams := false
	// both lanes carry the delay header after the auth exchange
	useTransportDelay := false
	connectionRegistered := false
	var keyExchange *server.KeyExchangeConnection
	// set only when the credential itself was refused, not a check failed
	var refusalErr error
	refusalAppVersion := ""
	defer func() {
		if connectionRegistered && self.settings.testingConnectionEnded != nil {
			self.settings.testingConnectionEnded(clientId)
		}
	}()
	defer func() {
		if lease != nil {
			lease.Close()
		}
		if connectionRegistered {
			self.exchange.unregisterConnection(clientId, connectionId)
		}
	}()
	err = withConnectQuicAuthFrameWithDeadline(
		framer,
		stream,
		time.Until(authDeadline),
		func(auth *protocol.Auth, authFrameBytes []byte) error {
			refused := func(err error) error {
				refusalErr = err
				refusalAppVersion = auth.AppVersion
				return err
			}
			clientInfo = session.ParseClientInfo(auth.ClientInfo, auth.AppVersion)
			tlsState := conn.ConnectionState().TLS
			keyExchange = newKeyExchangeConnection(
				server.KeyExchangeTargetConnect,
				&tlsState,
				keyExchangeTransportForCarrier(carrier),
				residentTransportClientIp(clientAddress),
				clientInfo,
			)
			if self.refuseKeyExchange(keyExchange) {
				_ = closeConnectQuicKeyExchange(conn)
				return errConnectKeyExchange
			}
			var authErr error
			// the token is counted by the app its auth declares
			// (urnetwork_auth_jwt_app_verifications_total)
			verifiedClientInfo := clientInfo
			byJwt, authErr = session.ParseByJwtForAudience(
				session.WithVerificationClientInfo(authCtx, func() session.ClientInfo {
					return verifiedClientInfo
				}),
				auth.ByJwt,
				session.ByJwtAudienceConnect,
			)
			if authErr != nil {
				return refused(authErr)
			}
			if byJwt.ClientId == nil {
				return refused(fmt.Errorf("Missing client id."))
			}
			var authStatus int
			instanceId, authStatus, authErr = connectClientAuthentication(
				session.WithStateQuerySource(authCtx, session.StateQueryConnectH3), byJwt, auth.InstanceId)
			if authErr != nil {
				if connectCredentialRefused(authStatus) {
					return refused(authErr)
				}
				return authErr
			}
			clientId = *byJwt.ClientId

			ipVersion, ipFamilyIntent = connectionIpFamily(clientId, clientAddress, auth)
			appVersion = clientInfo.AppVersion
			provideIntent = auth.ProvideIntent
			residentMoveVersion = auth.ResidentMoveVersion

			if authCtx.Err() != nil {
				return authCtx.Err()
			}

			connectionId = server.NewId()
			// the lease closes with the code of a definitive refusal, and so
			// does an api removal (CLIENTCLOSE.md)
			closeAuthorization := func(code int) {
				_ = conn.CloseWithError(quic.ApplicationErrorCode(code), "authorization ended")
				handleCancel()
			}
			self.exchange.registerConnectionWithMovedClose(clientId, connectionId, handleCancel, func() {
				_ = closeConnectQuicMoved(conn)
				handleCancel()
			})
			self.exchange.registerConnectionAuthorizationClose(connectionId, closeAuthorization)
			connectionRegistered = true
			var leaseErr error
			if self.settings.testingBeforeAuthorizationLease != nil {
				self.settings.testingBeforeAuthorizationLease(handleCtx, byJwt)
			}
			// the lease's final check before admission is one of the handshake's queries
			lease, leaseErr = session.StartConnectionAuthorizationLease(
				session.WithStateQuerySource(handleCtx, session.StateQueryConnectH3), byJwt, connectionId, auth.StreamLeaseVersion, self.exchange.timerSweep, closeAuthorization)
			if leaseErr != nil {
				if !connectAuthDependencyUnavailable(leaseErr) {
					return refused(leaseErr)
				}
				return leaseErr
			}
			connectionState := conn.ConnectionState()
			var responseErr error
			useH3Datagrams, useTransportDelay, responseErr = writeConnectQuicAuthResponse(
				auth,
				authFrameBytes,
				self.settings.EnableH3Datagrams,
				connectionState.SupportsDatagrams.Local,
				connectionState.SupportsDatagrams.Remote,
				// never on a connection that declares provide intent (connect
				// DELAY.md D3)
				self.acceptTransportDelay() && !provideIntent,
				func(responseFrameBytes []byte) error {
					return writeConnectQuicAuthWithDeadline(framer, stream, min(self.settings.WriteTimeout, time.Until(authDeadline)), responseFrameBytes)
				},
			)
			return responseErr
		},
	)
	if err != nil {
		// a refusal past the auth deadline is a deadline, as on h1
		if refusalErr != nil && authCtx.Err() == nil {
			countConnectCredentialRefusal(connectTransportH3, refusalAppVersion)
			_ = conn.CloseWithError(quic.ApplicationErrorCode(connectCredentialRefusalCloseCode(refusalErr)), "authorization refused")
		}
		return err
	}
	if authCtx.Err() != nil {
		return authCtx.Err()
	}
	authCancel()
	self.countKeyExchange(keyExchange)
	if self.settings.testingAfterAuthorizationLease != nil {
		self.settings.testingAfterAuthorizationLease(byJwt, lease)
	}
	// the lease publishes the connection's authority; its Close stops the
	// renewals and then retires it (session.StartConnectionAuthorizationLease)
	defer lease.Close()
	if self.exchange.keyEventSubscriber != nil {
		remove := self.exchange.keyEventSubscriber.AddSessionListener(byJwt.NetworkId, lease.Recheck, nil)
		defer remove()
	}

	observation := session.NewLocalClientSession(handleCtx, clientAddress, byJwt)
	observation.ClientInfo = clientInfo
	observation.ObserveAuthenticatedUse()
	observation.Cancel()

	defer trackProvideIntentConnection(connectTransportH3, provideIntent)()

	// closing the connection is the signal; count it once
	var kickOnce sync.Once
	kickClientLimit := func(cause string) {
		kickOnce.Do(func() {
			countClientLimitKick(connectTransportH3, cause)
			closeConnectQuicClientLimitExceeded(conn)
		})
	}

	c := func() {
		announceTimeout := time.Duration(0)
		if self.serviceTransitionTime.Before(time.Now()) {
			// the service has transitioned all the connections from the old to new
			// now we delay the announcement to make sure the transport is stable
			announceTimeout = self.settings.ConnectionAnnounceTimeout
		}
		var providerIntentCheck *providerIntentCheck
		if provideIntent {
			providerIntentCheck = newProviderIntentCheck(
				handleCtx,
				byJwt.NetworkId,
				clientId,
				observation.ClientInfo.AppVersion,
				connectTransportH3,
				&self.settings.ProviderIntentCheckSettings,
				self.exchange.timerSweep,
			)
			if !providerIntentCheck.Start() {
				kickClientLimit(clientLimitKickCauseProviderIntent)
				return
			}
		}

		announce := newConnectionAnnounceWithReconcile(
			handleCtx,
			handleCancel,
			byJwt.NetworkId,
			clientId,
			clientAddress,
			ipFamilyIntent,
			appVersion,
			provideIntent,
			self.handlerId,
			self.connectionReconcile,
			announceTimeout,
			V0TestConfig(),
			&self.settings.ConnectionAnnounceSettings,
		)
		defer finishConnectionAnnounce(announce)

		maxDatagramByteCount := 0
		if useH3Datagrams {
			maxDatagramByteCount = initialConnectH3DatagramPathByteCount(
				self.settings.H3DatagramSettings.TargetDatagramByteCount,
				conn.SendDatagram,
			)
		}
		// The accepted delay header rides every stream frame and DATAGRAM
		// message after the auth exchange (connect DELAY.md §11). The edge
		// stamps, strips and echoes; it measures nothing.
		var delayH3 *connect.TransportDelayH3
		var streamFraming connectQuicStreamFraming = framer
		if useTransportDelay {
			delayH3 = connect.NewTransportDelayH3Peer(connect.Id(clientId), self.settings.FramerSettings)
			streamFraming = delayH3
		}
		delayHeaderByteCount := delayH3.HeaderByteCount()
		admission := ResidentTransportAdmission{
			ProvideIntent: provideIntent,
		}
		if !provideIntent {
			// an intent connection's check owns its kick
			admission.ClientLimitExceeded = func() {
				kickClientLimit(clientLimitKickCauseConcurrentClientLimit)
			}
		}
		residentTransport := NewResidentTransportWithEdge(
			handleCtx,
			self.exchange,
			clientId,
			instanceId,
			connectH3TransferCarrierProperties(
				useH3Datagrams,
				self.settings.H3DatagramSettings,
				maxDatagramByteCount,
				delayHeaderByteCount,
			),
			admission,
			ResidentTransportEdge{
				ResidentMoveVersion: residentMoveVersion,
				Carrier:             carrier,
				IpFamily:            residentTransportIpFamily(ipVersion),
				ProvideIntent:       provideIntent,
				ClientIp:            residentTransportClientIp(clientAddress),
			},
		)
		var datagramFragmenter *connect.H3DatagramFragmenter
		var datagramReassembler *connect.H3DatagramReassembler
		if useH3Datagrams {
			var datagramErr error
			datagramFragmenter, datagramErr = connect.NewH3DatagramFragmenter(
				self.settings.H3DatagramSettings,
				self.settings.H3DatagramStats,
			)
			if datagramErr != nil {
				glog.Infof("[t]H3 DATAGRAM sender init error = %s\n", datagramErr)
				return
			}
			datagramReassembler, datagramErr = connect.NewH3DatagramReassembler(
				self.settings.H3DatagramSettings,
				self.h3DatagramReassemblyBudget,
				self.settings.H3DatagramStats,
			)
			if datagramErr != nil {
				glog.Infof("[t]H3 DATAGRAM receiver init error = %s\n", datagramErr)
				return
			}
			defer datagramReassembler.Close()
		}
		var workers connectHandlerWorkers
		defer finishH3ConnectHandlerWorkers(&workers, func() {
			handleCancel()
			stream.CancelRead(0)
			stream.CancelWrite(0)
			residentTransport.Close()
		})
		workers.start(func() {
			defer handleCancel()
			residentTransport.Run()
		})
		workers.start(func() {
			defer handleCancel()
			select {
			case <-handleCtx.Done():
			case <-residentTransport.Done():
			}
		})
		if providerIntentCheck != nil {
			workers.start(func() {
				if !providerIntentCheck.Run() {
					kickClientLimit(clientLimitKickCauseProviderIntent)
				}
			})
		}

		pingTracker := NewPingTracker(self.settings.PingTrackerCount)
		deliverRoutedMessage := func(
			message []byte,
			reliability connect.CarrierReliability,
		) bool {
			// Reliability tracking remains at the complete Transfer boundary,
			// independent of the selected hybrid lane or DATAGRAM fragments.
			announce.ReceiveMessage(ByteCount(len(message)))
			pingTracker.Receive()
			messageByteCount := len(message)
			// a reader held here leaves its next frame waiting for a local
			// reason, so that frame's echo is censored
			var handoffStartTime time.Time
			if delayH3 != nil {
				handoffStartTime = time.Now()
			}
			sendResult := residentTransport.sendReceivedMessage(
				handleCtx.Done(),
				message,
				reliability,
			)
			if delayH3 != nil {
				delayH3.NoteHandoff(reliability, time.Since(handoffStartTime))
			}
			if sendResult == pooledMessageSendDone {
				return false
			}
			if sendResult == pooledMessageSendDropped {
				recordReceiveQueueDrop(receiveQueueBoundaryConnectH3, messageByteCount)
			}
			if sendResult == pooledMessageSendDelivered && glog.V(2) {
				glog.Infof("[rtr] <-%s\n", clientId)
			}
			return true
		}

		if useH3Datagrams {
			// Authentication, liveness, and routed frames above the negotiated
			// hybrid threshold share this reliable stream. DATAGRAM has its own
			// receive pump below. The stream propagates fixed-queue backpressure;
			// DATAGRAM admission remains nonblocking.
			// Clear the authentication deadline because DATAGRAM activity does
			// not satisfy a stream read deadline. QUIC's connection-level idle
			// timeout owns peer liveness in hybrid mode, while handler cleanup
			// cancels the stream to unblock this reader deterministically.
			workers.start(func() {
				defer handleCancel()
				if err := stream.SetReadDeadline(time.Time{}); err != nil {
					return
				}
				for {
					message, err := streamFraming.Read(stream)
					if err != nil {
						return
					}
					if len(message) != 0 {
						self.settings.H3DatagramStats.RecordStreamReceived(len(message))
						if !deliverRoutedMessage(
							message,
							connect.CarrierReliabilityReliable,
						) {
							return
						}
						continue
					}
					announce.ReceiveMessage(0)
					connect.MessagePoolReturn(message)
					pingTracker.ReceivePing()
					datagramReassembler.Expire(time.Now())
				}
			})
		}

		workers.start(func() {
			defer handleCancel()

			for {
				var message []byte
				if useH3Datagrams {
					datagram, err := conn.ReceiveDatagram(handleCtx)
					if err != nil {
						return
					}
					if delayH3 != nil {
						message = delayH3.Accept(datagramReassembler, datagram, time.Now())
					} else {
						message = datagramReassembler.Accept(datagram, time.Now())
					}
					if message == nil {
						continue
					}
				} else {
					var err error
					message, err = readConnectQuicFrameWithDeadline(streamFraming, stream, self.settings.ReadTimeout)
					if err != nil {
						if glog.V(2) {
							glog.Infof("[tr]h3 err = %s\n", err)
						}
						return
					}
					if 0 == len(message) {
						// ping
						pingTracker.ReceivePing()
						connect.MessagePoolReturn(message)
						continue
					}
				}

				reliability := connect.CarrierReliabilityReliable
				if useH3Datagrams {
					reliability = connect.CarrierReliabilityUnreliable
				}
				if !deliverRoutedMessage(message, reliability) {
					return
				}
			}
		})

		// Hybrid lane dispatch occurs before either physical writer can block.
		// Its stream handoff is bounded by retained backing bytes as well as
		// message count. Stream-only H3 retains the resident queue and historical
		// batching path.
		var streamSend chan []byte
		var streamSendBudget *connect.H3HybridStreamSendBudget
		var streamInput pooledMessageSource = residentTransport.receive
		if useH3Datagrams {
			datagramSettings := self.settings.H3DatagramSettings
			streamSend = make(chan []byte, datagramSettings.HybridStreamQueueMessageCount)
			streamSendBudget = connect.NewH3HybridStreamSendBudget(
				datagramSettings.HybridStreamQueueMessageCount,
				datagramSettings.HybridStreamQueueByteCount(),
				self.settings.H3DatagramStats,
			)
			streamInput = pooledMessageChannel(streamSend)
		}
		releaseStreamMessage := func(message []byte) {
			if streamSendBudget != nil {
				streamSendBudget.Release(connect.H3HybridStreamRetainedByteCount(message))
			}
			connect.MessagePoolReturn(message)
		}
		sendDatagramMessage := func(message []byte) (useStream bool, sendErr error) {
			var nextMaxDatagramByteCount int
			if delayH3 != nil {
				useStream, nextMaxDatagramByteCount, sendErr = delayH3.SendHybrid(
					datagramFragmenter,
					message,
					maxDatagramByteCount,
					conn.SendDatagram,
				)
			} else {
				useStream, nextMaxDatagramByteCount, sendErr = datagramFragmenter.SendHybrid(
					message,
					maxDatagramByteCount,
					conn.SendDatagram,
				)
			}
			maxDatagramByteCount = nextMaxDatagramByteCount
			return useStream, sendErr
		}

		workers.start(func() {
			// The dispatcher closes streamSend only once the session ends, so a
			// failed write ends the session before its queue is drained.
			defer func() {
				handleCancel()
				if streamSend != nil {
					for message := range streamSend {
						releaseStreamMessage(message)
					}
				}
			}()
			// Allocate the stream batch only when a large hybrid message actually
			// selects it; a small-message-only connection retains DATAGRAM's
			// bounded scratch profile.
			var writeBatchStorage []byte
			writeUserBatch := func(
				firstMessage []byte,
			) (receiveOpen bool, pendingMessage []byte, succeeded bool) {
				var messageStorage [connectH3WriteBatchMaxMessageCount][]byte
				messages := messageStorage[:1]
				messages[0] = firstMessage
				// each frame takes its length prefix and any delay header
				batchByteCount := len(firstMessage) + 4 + delayHeaderByteCount
				receiveOpen = true
			drainReady:
				for len(messages) < cap(messages) {
					select {
					case <-handleCtx.Done():
						receiveOpen = false
						break drainReady
					default:
					}
					message, result := streamInput.tryReceive()
					switch result {
					case messageQueueEmpty:
						break drainReady
					case messageQueueDrained:
						receiveOpen = false
						break drainReady
					}
					framedByteCount := len(message) + 4 + delayHeaderByteCount
					if connectH3WriteBatchMaxByteCount < batchByteCount+framedByteCount {
						pendingMessage = message
						break drainReady
					}
					messages = append(messages, message)
					batchByteCount += framedByteCount
				}

				if writeBatchStorage == nil {
					writeBatchStorage = make([]byte, connectH3WriteBatchMaxByteCount)
				}
				err := writeConnectQuicBatchWithDeadline(
					streamFraming,
					stream,
					self.settings.WriteTimeout,
					messages,
					writeBatchStorage,
					releaseStreamMessage,
					func(message []byte) {
						announce.SendMessage(ByteCount(len(message)))
						if useH3Datagrams {
							self.settings.H3DatagramStats.RecordStreamSent(len(message))
						}
					},
				)
				if err != nil {
					if glog.V(2) {
						glog.Infof("[ts]h3 err = %s\n", err)
					}
					return receiveOpen, pendingMessage, false
				}
				if glog.V(2) {
					glog.Infof("[ts] ->%s batch=%d\n", clientId, len(messages))
				}
				return receiveOpen, pendingMessage, true
			}

			var pendingMessage []byte
			pingTimer := time.NewTimer(0)
			defer pingTimer.Stop()
			resetPingTimer := func() {
				resetConnectPingTimer(pingTimer, self.settings.heartbeatInterval(pingTracker), server.TimerCensusSiteH3PingTimer)
			}
			resetPingTimer()
			defer func() {
				if pendingMessage != nil {
					releaseStreamMessage(pendingMessage)
				}
			}()
			for {
				message := pendingMessage
				pendingMessage = nil
				if message == nil {
					select {
					case <-handleCtx.Done():
						return
					case nextMessage, ok := <-streamInput.head():
						streamInput.received()
						if !ok {
							return
						}
						message = nextMessage
					case <-pingTimer.C:
						// Heartbeats reuse existing stream scratch but never allocate
						// the large reliable batch on an otherwise DATAGRAM-only lane.
						// A negotiated heartbeat is stamped like any stream write.
						err := writeConnectQuicHeartbeatWithDeadline(streamFraming, stream, self.settings.WriteTimeout, writeBatchStorage)
						if err != nil {
							glog.Infof("[ts]err = %s\n", err)
							return
						}
						announce.SendMessage(0)
						resetPingTimer()
						continue
					}
				}
				receiveOpen, nextMessage, succeeded := writeUserBatch(message)
				pendingMessage = nextMessage
				if !succeeded || !receiveOpen {
					return
				}
				resetPingTimer()
			}
		})

		if useH3Datagrams {
			workers.start(func() {
				defer handleCancel()
				defer close(streamSend)
				offerStream := func(message []byte) bool {
					message = compactConnectH3HybridStreamMessage(message, streamSendBudget.MaxByteCount())
					retainedByteCount := connect.H3HybridStreamRetainedByteCount(message)
					if !streamSendBudget.Acquire(handleCtx, retainedByteCount) {
						connect.MessagePoolReturn(message)
						if handleCtx.Err() == nil && glog.V(2) {
							glog.Infof(
								"[ts]H3 hybrid stream message retained bytes %d exceed queue limit %d\n",
								retainedByteCount,
								streamSendBudget.MaxByteCount(),
							)
						}
						return false
					}
					select {
					case <-handleCtx.Done():
						streamSendBudget.Release(retainedByteCount)
						connect.MessagePoolReturn(message)
						return false
					case streamSend <- message:
						return true
					}
				}
				for {
					message, result := residentTransport.receive.receiveWait(handleCtx.Done())
					if result != messageQueueReceived {
						return
					}
					// the delay header rides inside the envelope
					useDatagram := self.settings.H3DatagramSettings.UseDatagramForPathWithHeader(
						len(message),
						maxDatagramByteCount,
						delayHeaderByteCount,
					)
					if useDatagram {
						useStream, sendErr := sendDatagramMessage(message)
						if sendErr != nil {
							connect.MessagePoolReturn(message)
							if glog.V(2) {
								glog.Infof("[ts]H3 DATAGRAM error = %s\n", sendErr)
							}
							return
						}
						if !useStream {
							announce.SendMessage(ByteCount(len(message)))
							connect.MessagePoolReturn(message)
							continue
						}
					}
					if !offerStream(message) {
						return
					}
				}
			})
		}

		select {
		case <-handleCtx.Done():
			return
		case <-residentTransport.Done():
			return
		}
	}
	if glog.V(2) {
		server.Trace(
			fmt.Sprintf("[rt]connect %s", clientId),
			c,
		)
	} else {
		c()
	}
	return nil
}
