package connect

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	// "errors"
	// mathrand "math/rand/v2"
	cryptorand "crypto/rand"
	// "slices"

	// "runtime/debug"

	"maps"

	"github.com/pion/webrtc/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/internal/timersweep"
	"github.com/urnetwork/server/model"
)

// note -
// we use one socket per client transport because the socket will block based on the slowest destination

/*
resident packet flow A->D

client (A)
	-> routes
		-> client transport (ws)
			-> exchange transport (ws)
			    -> resident transport (exchange connection)
			        -> routes
			            -> control resident A (clientId=ControlId)
			      	        -> client receive (resident_controller)
			      	        -> client forward
			      	        	-> resident forward D (exchange connection)
			      	        		-> resident.forward
			      	        			-> control resident D (clientId=ControlId)
			      	        				resident.forward sends the data on the most appropriate route
			      	        				which for D will put the transfer frame on client (D)
			      	        				(see the reflection of client to resident flow)
			      	        				-> routes
			      	        					-> resident transport (exchange connection)
			      	        						-> exchange transport (ws)
			      	        							-> client transport (ws)
			      	        								-> routes
			      	        									-> client(D)
*/

type ByteCount = model.ByteCount

var ControlId = server.Id(connect.ControlId)

var forwardDroppedCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "forward_dropped_messages",
		Help:      "Messages dropped because the forward buffer to the destination resident was full",
	},
)

var forwardReceiveDroppedCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "forward_receive_dropped_messages",
		Help:      "Messages dropped because the resident client's forward buffer was full on the receive side of an exchange forward",
	},
)

var abuseDroppedCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "abuse_dropped_messages",
		Help:      "Messages dropped because they failed a resident abuse check (bad source, forward limit, or no active contract)",
	},
)

// Carrier/bridge queue refusals are loss signals for the end-to-end Transfer
// recovery layer. The bounded label set identifies the exact carrier/bridge
// boundary without creating per-client series.
const (
	receiveQueueBoundaryConnectH1               = "connect_h1"
	receiveQueueBoundaryConnectH3               = "connect_h3"
	receiveQueueBoundaryExchangeAcceptTransport = "exchange_accept_transport"
	receiveQueueBoundaryExchangeAcceptForward   = "exchange_accept_forward"
	receiveQueueBoundaryExchangeOutboundSocket  = "exchange_outbound_socket"
	receiveQueueBoundaryExchangeToResident      = "exchange_to_resident"
	receiveQueueBoundaryExchangeTransportSend   = "exchange_transport_send"
	receiveQueueBoundaryExchangeForwardSend     = "exchange_forward_send"
	receiveQueueBoundaryResidentClientControl   = "resident_client_control"
	receiveQueueBoundaryResidentClientForward   = "resident_client_forward"
	// A local transport link's pumps (resident_local_transport.go): messages
	// a pump dequeued and did not deliver, into the resident's receive route
	// (send) or into the transport's receive queue (receive).
	receiveQueueBoundaryLocalTransportSend    = "local_transport_send"
	receiveQueueBoundaryLocalTransportReceive = "local_transport_receive"
	// A local forward link's pump (resident_local_forward.go): messages it
	// dequeued from the forward and did not deliver into the destination
	// resident's forward queue.
	receiveQueueBoundaryLocalForwardSend = "local_forward_send"
)

var receiveQueueDroppedMessagesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "receive_queue_dropped_messages",
		Help:      "Complete Transfer messages dropped before carrier or bridge queue admission",
	},
	[]string{"boundary"},
)

var receiveQueueDroppedBytesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "receive_queue_dropped_bytes",
		Help:      "Complete Transfer message bytes dropped before carrier or bridge queue admission",
	},
	[]string{"boundary"},
)

func recordReceiveQueueDrop(boundary string, byteCount int) {
	receiveQueueDroppedMessagesCounter.WithLabelValues(boundary).Inc()
	receiveQueueDroppedBytesCounter.WithLabelValues(boundary).Add(float64(max(0, byteCount)))
}

// Exchange I/O is measured at the application framing boundary. A frame is
// recorded only after its complete 4-byte header and payload have been read or
// written, so retries and failed partial writes cannot inflate the totals.
// These labels are deliberately closed sets: this is one of the hottest paths
// in connect and must not create per-peer or per-client series. The op label
// is the connection's exchange operation, which measures the transport share
// that in-process delivery takes off the sockets (resident_local_transport.go).
// The peer label is where the other end of the socket runs, as the dialing end
// knows it from the resident record it dialed (exchangeIOPeer): same_host
// stays off the LAN, other_host crosses it. In-process delivery, the same
// block, is exchange_local_bytes_total.
var exchangeIOFramesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "exchange_io_frames_total",
		Help:      "Completed exchange protocol frames, partitioned by exchange operation, I/O direction, frame kind and peer: same_host or other_host as the dialing end of the socket counts them, accepted as the accepting end counts the same frames",
	},
	[]string{"op", "direction", "kind", "peer"},
)

var exchangeIOBytesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "exchange_io_bytes_total",
		Help:      "Bytes in completed exchange protocol frames, including each 4-byte frame header, partitioned by exchange operation, I/O direction, frame kind and peer: same_host or other_host as the dialing end of the socket counts them, accepted as the accepting end counts the same bytes",
	},
	[]string{"op", "direction", "kind", "peer"},
)

// The exchange's socket calls, by operation and direction (LBALTOPT2.md R21).
// A sent call is one write or one writev, of one frame or of a batch; a
// received call is one read by a link's buffered reader, which takes what the
// socket holds, up to its buffer. Over exchange_io_frames_total, the frames a
// call carries. A call that finds the socket full or empty waits in the
// runtime's poller and is still one call.
var exchangeIOCallsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "exchange_io_calls_total",
		Help:      "Socket calls of exchange links, by exchange operation and I/O direction: sent, each write or writev of one or more frames; received, each read by a link's buffered reader; frames over calls is the frames a call carries",
	},
	[]string{"op", "direction"},
)

var exchangeActiveConnectionsGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "exchange_active_connections",
		Help:      "Active post-handshake exchange connection endpoints, partitioned by inbound or outbound direction and operation",
	},
	[]string{"direction", "op"},
)

type exchangeIODirection uint8

const (
	exchangeIODirectionSent exchangeIODirection = iota
	exchangeIODirectionReceived
	exchangeIODirectionCount
)

type exchangeIOFrameKind uint8

const (
	exchangeIOFrameKindData exchangeIOFrameKind = iota
	exchangeIOFrameKindPing
	exchangeIOFrameKindHandshake
	exchangeIOFrameKindCount
)

// The exchange operation of a connection's frames, as the op label names it.
// Unknown until an accepted connection has read its header.
type exchangeIOOp uint8

const (
	exchangeIOOpUnknown exchangeIOOp = iota
	exchangeIOOpTransport
	exchangeIOOpForward
	exchangeIOOpCount
)

const exchangeIOFrameHeaderByteCount = 4

var exchangeIOOpLabels = [exchangeIOOpCount]string{"unknown", "transport", "forward"}
var exchangeIODirectionLabels = [exchangeIODirectionCount]string{"sent", "received"}
var exchangeIOFrameKindLabels = [exchangeIOFrameKindCount]string{"data", "ping", "handshake"}

// The op label index of an exchange operation.
func exchangeIOOpOf(op ExchangeOp) exchangeIOOp {
	switch op {
	case ExchangeOpTransport:
		return exchangeIOOpTransport
	case ExchangeOpForward:
		return exchangeIOOpForward
	default:
		return exchangeIOOpUnknown
	}
}

// Where the other end of an exchange socket runs. Only the dialing end knows:
// it dialed the host its resident record names, and a record names the host of
// the exchange that nominated it (nominateLocalResident). The accepting end
// reads no host from the header, so it counts its frames as accepted; each of
// them is also counted, under same_host or other_host, by the dialing end,
// which counts its connection both ways.
type exchangeIOPeer uint8

const (
	// the accepting end, the zero value: an accepted buffer is never told
	exchangeIOPeerAccepted exchangeIOPeer = iota
	// the dialing end of a socket to an exchange on its own host, which stays
	// off the LAN
	exchangeIOPeerSameHost
	// the dialing end of a socket to an exchange on another host, which
	// crosses the LAN
	exchangeIOPeerOtherHost
	exchangeIOPeerCount
)

var exchangeIOPeerLabels = [exchangeIOPeerCount]string{"accepted", "same_host", "other_host"}

// The peer of a socket that an exchange on localHost dials to remoteHost.
func exchangeIOPeerOf(localHost string, remoteHost string) exchangeIOPeer {
	if localHost == remoteHost {
		return exchangeIOPeerSameHost
	}
	return exchangeIOPeerOtherHost
}

type exchangeIOCollectors struct {
	frames prometheus.Counter
	bytes  prometheus.Counter
}

// Pre-bind every label combination once rather than performing a CounterVec
// lookup for every frame on this multi-billion-call path.
var exchangeIOCollectorsByLabel [exchangeIOPeerCount][exchangeIOOpCount][exchangeIODirectionCount][exchangeIOFrameKindCount]exchangeIOCollectors

// The calls counter of each label combination, bound once as the frames'.
var exchangeIOCallsByLabel [exchangeIOOpCount][exchangeIODirectionCount]prometheus.Counter

func recordExchangeIO(peer exchangeIOPeer, op exchangeIOOp, direction exchangeIODirection, kind exchangeIOFrameKind, payloadByteCount int) {
	collectors := &exchangeIOCollectorsByLabel[peer][op][direction][kind]
	collectors.frames.Inc()
	collectors.bytes.Add(float64(exchangeIOFrameHeaderByteCount + payloadByteCount))
}

// residentClientsGauge is the number of distinct connected client devices with
// a resident on this node (one resident per client id). summed across nodes in
// grafana it is the total active clients. kept in sync with the residents map
// under stateLock. this differs from connected_clients (transport.go), which
// counts transport connections and can be several per client
var residentClientsGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "resident_clients",
		Help:      "Number of distinct connected client devices (residents) on this node",
	},
)

// This artifact capability is intentionally identity-free. The monitor joins
// it to the exact process identity supplied by the metrics transport. A value
// of one proves that resident forward-ingress queues and workers are created
// on first destination use instead of eagerly multiplying every resident by
// the configured shard count.
var residentLazyForwardIngressEnabledGauge = prometheus.NewGaugeFunc(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "resident_lazy_forward_ingress_enabled",
		Help:      "Whether resident forward-ingress queues and workers start lazily on first destination use",
	},
	func() float64 { return 1 },
)

// These aggregate ownership gauges make a large Connect runtime attributable
// without exposing a client, destination, network, or transport identity.
// They count the goroutines directly owned by Resident callback lanes and
// exchange-forward loops.  A high total Go goroutine count with low values
// here points investigation at another owner; high values here quantify the
// resident/forward contribution before changing capacity or limits.
var residentCallbackWorkersGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "resident_callback_workers",
		Help:      "Live Resident control and lazy forward-ingress callback workers",
	},
)

var residentForwardWorkersGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "resident_forward_workers",
		Help:      "Live Resident destination-forward workers",
	},
)

var residentForwardIdleWatchersGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "resident_forward_idle_watchers",
		Help:      "Live Resident destination-forward idle-timeout watchers",
	},
)

// drainResidentsRemainingGauge is the drain progress without ssh-ing to find
// the `docker stop` child: the remaining resident/connection count while the
// service drains, 0 once the drain completes (CONNECTDRAIN2.md §3.5)
var drainResidentsRemainingGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "drain_residents_remaining",
		Help:      "Residents/connections remaining to evict while the service drains; 0 when the drain completes",
	},
)

// drainMigrationsPerSecondGauge is the pace this process's drain keeps, so a
// rollout can tell how fast a block's clients will reconnect elsewhere from
// the build the block runs, before it restarts the block: the drain runs the
// old process's code, not the release's. A process whose build does not
// publish it moves all its clients within 4 min 30 s, however many it holds
var drainMigrationsPerSecondGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "drain_migrations_per_second",
		Help:      "The most clients a second this process moves to other processes while it drains; 0 when its drain keeps no pace",
	},
)

// the `carrier` label values of drainRefusalsCounter
const (
	drainRefusalCarrierH1       = "h1"
	drainRefusalCarrierQuic     = "quic"
	drainRefusalCarrierExchange = "exchange"
)

// Admissions a draining exchange refused: new client transports on each
// carrier, and inbound exchange handshakes for a resident that is not here
// (MOVE.md §2.3). These keep a drain from being held by arrivals.
var drainRefusalsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "drain_refusals_total",
		Help:      "Admissions refused while the service drains: new client transports by carrier, and inbound exchange handshakes for a resident that is not here",
	},
	[]string{"carrier"},
)

// drainExcusesWrittenCounter minus drain_excuses_consumed is the clients that
// did not return after a drain (real capacity loss, not a deploy artifact)
var drainExcusesWrittenCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "drain_excuses_written",
		Help:      "Drain excuse markers written for drained or migrated residents",
	},
)

// nominationRefusedCounter partitions refused resident nominations by a
// bounded cause. A refusal is driven by client redials — a fleet reconnecting
// through a deploy drives this at an unbounded rate — so it is counted rather
// than logged per occurrence; the detail is at V(1).
var nominationRefusedCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "nominations_refused_total",
		Help:      "Resident nominations refused, partitioned by a bounded cause",
	},
	[]string{"cause"},
)

func init() {
	prometheus.MustRegister(forwardDroppedCounter)
	prometheus.MustRegister(forwardReceiveDroppedCounter)
	prometheus.MustRegister(abuseDroppedCounter)
	prometheus.MustRegister(receiveQueueDroppedMessagesCounter)
	prometheus.MustRegister(receiveQueueDroppedBytesCounter)
	prometheus.MustRegister(exchangeIOFramesCounter)
	prometheus.MustRegister(exchangeIOBytesCounter)
	prometheus.MustRegister(exchangeIOCallsCounter)
	prometheus.MustRegister(exchangeActiveConnectionsGauge)
	prometheus.MustRegister(residentClientsGauge)
	prometheus.MustRegister(residentLazyForwardIngressEnabledGauge)
	prometheus.MustRegister(residentCallbackWorkersGauge)
	prometheus.MustRegister(residentForwardWorkersGauge)
	prometheus.MustRegister(residentForwardIdleWatchersGauge)
	prometheus.MustRegister(drainResidentsRemainingGauge)
	prometheus.MustRegister(drainMigrationsPerSecondGauge)
	prometheus.MustRegister(drainExcusesWrittenCounter)
	prometheus.MustRegister(nominationRefusedCounter)
	prometheus.MustRegister(drainRefusalsCounter)
	for _, carrier := range []string{drainRefusalCarrierH1, drainRefusalCarrierQuic, drainRefusalCarrierExchange} {
		drainRefusalsCounter.WithLabelValues(carrier).Add(0)
	}

	for op := exchangeIOOp(0); op < exchangeIOOpCount; op++ {
		for direction := exchangeIODirection(0); direction < exchangeIODirectionCount; direction++ {
			exchangeIOCallsByLabel[op][direction] = exchangeIOCallsCounter.WithLabelValues(
				exchangeIOOpLabels[op],
				exchangeIODirectionLabels[direction],
			)
			for kind := exchangeIOFrameKind(0); kind < exchangeIOFrameKindCount; kind++ {
				for peer := exchangeIOPeer(0); peer < exchangeIOPeerCount; peer++ {
					exchangeIOCollectorsByLabel[peer][op][direction][kind] = exchangeIOCollectors{
						frames: exchangeIOFramesCounter.WithLabelValues(
							exchangeIOOpLabels[op],
							exchangeIODirectionLabels[direction],
							exchangeIOFrameKindLabels[kind],
							exchangeIOPeerLabels[peer],
						),
						bytes: exchangeIOBytesCounter.WithLabelValues(
							exchangeIOOpLabels[op],
							exchangeIODirectionLabels[direction],
							exchangeIOFrameKindLabels[kind],
							exchangeIOPeerLabels[peer],
						),
					}
				}
			}
		}
	}
	for _, direction := range []string{"inbound", "outbound"} {
		for _, op := range []string{"transport", "forward", "unknown"} {
			exchangeActiveConnectionsGauge.WithLabelValues(direction, op).Set(0)
		}
	}
	for _, boundary := range []string{
		receiveQueueBoundaryConnectH1,
		receiveQueueBoundaryConnectH3,
		receiveQueueBoundaryExchangeAcceptTransport,
		receiveQueueBoundaryExchangeAcceptForward,
		receiveQueueBoundaryExchangeOutboundSocket,
		receiveQueueBoundaryExchangeToResident,
		receiveQueueBoundaryExchangeTransportSend,
		receiveQueueBoundaryExchangeForwardSend,
		receiveQueueBoundaryResidentClientControl,
		receiveQueueBoundaryResidentClientForward,
		receiveQueueBoundaryLocalTransportSend,
		receiveQueueBoundaryLocalTransportReceive,
		receiveQueueBoundaryLocalForwardSend,
	} {
		receiveQueueDroppedMessagesCounter.WithLabelValues(boundary).Add(0)
		receiveQueueDroppedBytesCounter.WithLabelValues(boundary).Add(0)
	}
}

// use 0 for deadlock testing
// the client can suffer from head of queue blocking when the forwards/clients are changing rates
// (flow control in the application protocol level should establish a steady rate)
// a larger exchange buffer size helps mitigate this
// note this also bounds the hidden queueing per hop. The end-to-end queue across all hops
// must drain well inside the client resend timeout floor (`MinResendInterval`, 2s), or
// delayed acks trigger mass spurious retransmission under load.
const defaultExchangeBufferSize = 4096

// the queues on the way to one connection of a client. What they hold is bound
// to that connection, so they are only deep enough to keep its writers supplied
// between two wakeups; the rest waits ahead of the choice of a connection (see
// `ToClientBufferSize`). A writer that gathers a batch from one of these queues
// finds at most this many messages ready, and small batches cost processor time
// at every hop.
const defaultToClientBufferSize = 32

// The bytes that make one of these queues full, behind its oldest message: two
// batches of the client's writer, however small their messages, and only a few
// of the largest.
const defaultToClientBufferByteCount = ByteCount(32 * 1024)

// What the sockets of an exchange connection toward the client's end hold. Like
// the queues above, that is bound to one connection of a client: at the
// resident what it hasn't sent yet, and at the edge what the edge hasn't read
// yet. The edge's size also bounds the connection to one buffer a round trip
// between the two hosts, and the round trip includes how long a busy process
// takes to read on. So it is no smaller than what a fast client needs at 1 ms:
// 128 KiB leave 1 Gbit/s. The resident's send buffer is the system's.
const (
	defaultToClientUnsentSocketByteCount  = ByteCount(32 * 1024)
	defaultToClientReceiveSocketByteCount = ByteCount(128 * 1024)
)

// the resident forward `send` queue to a peer resident. This must stay large
// enough in production for congestion control to work freely across the hop.
// use 0 for deadlock testing (see `ForwardBufferSize`).
const defaultForwardBufferSize = 4096

// Callback queues retain only bounded burst state after the shared Client
// receive sequence returns. Forward queues are sharded by destination so one
// slow contract lookup cannot delay unrelated destinations.
const (
	defaultResidentControlQueueSize       = 256
	defaultResidentForwardQueueSize       = 4096
	defaultResidentForwardQueueShardCount = 16
)

// message writes on all layers have a single `WriteTimeout`
// this is because all layers have the same back pressure
// the layers toward a client have `clientStallTimeout` instead, as the client's
// writer lets its connection stand still that long
// layers may have different read timeouts because of different keep alive/ping settings
type ExchangeSettings struct {
	ConnectHandlerSettings

	// Depth in messages of the exchange's forward queues that
	// `ForwardBufferSize` does not set, and of the resident client's own
	// sequence buffers. Not the queues of one client connection: those are
	// `ToClientBufferSize` and `FromClientBufferSize`. 0 makes each queue a
	// handoff to a waiting receiver, for deadlock testing.
	ExchangeBufferSize int

	// Depth in messages of each queue that belongs to one connection of a
	// client and leads to the client: the resident's route for the connection,
	// the receive queue of the exchange connection between the resident and the
	// edge, and the edge's queue in front of the client's writer. Every writer
	// of one waits for room, within its own write timeout, and none refuses a
	// message at once. The resident's writer then waits ahead of the choice of
	// a connection, and takes whichever connection of the client has room
	// first. A message in one of these queues is bound to its connection,
	// however slowly that connection drains.
	// 0 makes each queue a handoff to a waiting receiver, for deadlock testing.
	ToClientBufferSize int
	// How many bytes make such a queue full, behind its oldest message, 0 for any
	// number. A client's messages differ much in size, so a depth that keeps the
	// writers supplied with small ones would bind a long wait of large ones to
	// the connection.
	ToClientBufferByteCount ByteCount
	// Depth in messages of each queue that belongs to one connection of a
	// client and leads from the client to its resident: the edge's queue behind
	// the client's reader, the send queue of the exchange connection, and the
	// resident's receive route. Kept separate from `ToClientBufferSize` because
	// not every writer here can wait: the edge's queue refuses a message of an
	// unreliable lane at once when it is full, so it must hold a burst.
	// 0 makes each queue a handoff to a waiting receiver, for deadlock testing.
	FromClientBufferSize int
	// The socket buffers of the exchange connections toward the end that dials,
	// which is the edge of a client's connection: what the accepting end sends
	// from and the dialing end receives into. What they hold is bound to that
	// connection, like the messages of `ToClientBufferSize`. A size turns the
	// system's automatic size off and bounds the speed to one buffer a round trip
	// between the two hosts. 0 leaves it to the system, as the other direction
	// always is.
	AcceptSendSocketByteCount  ByteCount
	DialReceiveSocketByteCount ByteCount
	// How much the accepting end's socket of the same connections holds of what
	// it has not sent yet, from where a write waits. What is on its way to the
	// edge, or waits there to be read, doesn't count, so this bounds no speed. 0,
	// and a system without such an option, leave it to the system.
	AcceptUnsentSocketByteCount ByteCount
	// Optional fixed ledger shared by resident SDK clients. Captured once by
	// the Exchange; nil leaves SDK lifecycle accounting disabled.
	MemoryOwnerLedger  *connect.TransferMemoryOwnerLedger
	payloadOwnerLedger *residentPayloadLedger
	// Optional private diagnostic scope, independent of lifecycle metrics.
	// Captured once; nil leaves SDK packet-path accounting disabled.
	SDKPayloadOwnerLedger *connect.TransferPayloadOwnerLedger

	// `send` queue depth of a `ResidentForward` to a peer resident. Kept
	// separate from `ExchangeBufferSize` so production can hold a deep queue
	// for congestion control while deadlock tests set it to 0.
	ForwardBufferSize int
	// timeout for the owned forward worker to enqueue onto a `ResidentForward`.
	// The Client callback always uses zero-wait ingress regardless of this
	// value. Production uses 0; exact-delivery tests may let the sender worker
	// wait on a zero-size forward buffer. `AddForward` delivery to the local
	// client uses the normal `WriteTimeout`, not this.
	ForwardTimeout time.Duration

	// Total zero-wait callback ingress capacity. Forward capacity is divided
	// across destination-stable shards.
	ResidentControlQueueSize       int
	ResidentForwardQueueSize       int
	ResidentForwardQueueShardCount int

	// pending messages on an exchange connection are coalesced into a single
	// writev up to these limits, to amortize the per-message syscall cost
	ExchangeWriteBatchCount     int
	ExchangeWriteBatchByteCount ByteCount
	// read buffer for exchange connections, to amortize the framer's
	// header+body reads across messages
	ExchangeReadBufferByteCount int

	MinContractTransferByteCount ByteCount

	StartInternalPort                int
	MaxConcurrentForwardsPerResident int

	// ResidentIdleTimeout time.Duration
	ForwardIdleTimeout time.Duration
	// How often a forward of a sidecar's client hands on what it carried
	// (resident_forward_carried.go), and at most how long it waits between two
	// questions about a pair that no contract counts.
	ForwardCarriedInterval    time.Duration
	ForwardCarriedMaxInterval time.Duration
	// How often it looks whether the network has a balance that its relayed
	// bytes can still draw on, and how long a look may take: one without an
	// answer slows nobody. Without such a balance the forward takes the trickle's
	// bytes a second, after at most the burst at once, and drops the rest. The
	// burst is far more than the megabytes that a pair has queued in order, so
	// that the offer of a direct way behind them gets through in its time. A
	// trickle of 0 drops nothing.
	ForwardCarriedRoomInterval          time.Duration
	ForwardCarriedRoomTimeout           time.Duration
	ForwardCarriedTrickleByteCount      ByteCount
	ForwardCarriedTrickleBurstByteCount ByteCount
	ControlMinTimeout                   time.Duration

	ExchangeConnectTimeout             time.Duration
	ExchangePingTimeout                time.Duration
	ExchangeReadTimeout                time.Duration
	ExchangeReadHeaderTimeout          time.Duration
	ExchangeWriteHeaderTimeout         time.Duration
	ExchangeReconnectAfterErrorTimeout time.Duration
	// Idle is the ping interval plus this margin. Outstanding data can
	// suppress TCP probes; application reads retain their own timeout.
	ExchangeKeepAliveIdleMargin time.Duration
	ExchangeKeepAliveInterval   time.Duration
	ExchangeKeepAliveCount      int
	// DialContext, when set, creates outbound internal exchange connections.
	// Tests use it to place edge-to-edge TCP below a userspace network model.
	// Nil retains the host TCP dialer. The exchange owns and closes successful
	// returned connections.
	DialContext connect.DialContextFunction
	// Nil in production. Tests publish instance-owned barriers after the real
	// header succeeds and before any connection worker starts, outside locks.
	beforeExchangeConnectionRunForTest func(*ExchangeConnection)
	// Nil in production. Tests count the ping timer arms of exchange writers.
	afterPingTimerArmForTest func()
	// Nil in production. A test whose FromClientBufferSize is 0 takes the
	// messages of an unreliable lane here, ahead of the transport's queue, and
	// owns each from then on.
	receiveUnreliableForTest func(*ResidentTransport, []byte) pooledMessageSendResult
	// Nil and empty in production. Tests give the edge inventory a synthetic
	// services.yml and the process host it matches, instead of the vault's
	// and WARP_HOST.
	edgeInventoryLoadForTest        func() ([]byte, error)
	edgeInventoryProcessHostForTest string

	ExchangeResidentTtl time.Duration
	// When a resident finds its record gone from Redis, or a message is
	// refused for want of contract evidence, ResidentRecheckSampleCount
	// residents' records are looked at. When one is gone, every resident of
	// the process looks at its own record, spread over ResidentRecheckInterval
	// for each of them and at most ResidentRecheckSpread, instead of at its
	// own next refresh up to ExchangeResidentTtl/4 later
	// (resident_registration_recheck.go). The spread stays well under the 45 s
	// after which the clients' streams give a silent peer up. A nonpositive
	// spread leaves each resident to its own refresh. The process has the
	// sample read at most once every ResidentRecheckSampleInterval, and at
	// most ResidentRecheckMaxReadCount of its looks wait for Redis at once,
	// which leaves a slow Redis to the packets' own reads.
	ResidentRecheckSpread         time.Duration
	ResidentRecheckInterval       time.Duration
	ResidentRecheckSampleCount    int
	ResidentRecheckSampleInterval time.Duration
	ResidentRecheckMaxReadCount   int
	// How long a nomination abandoned after its writes may spend removing them:
	// its resident record, and the client's concurrent client hold and sidecar
	// entry its gates added. Past it, each lapses by its own ttl
	// (ExchangeResidentTtl). One second: each removal is one conditional Redis
	// write, off any packet path. Zero or negative skips the removals, leaving
	// each to its ttl.
	AbandonedNominationCleanupTimeout time.Duration
	// How long after its client closed its last connection a resident ends, and
	// with it the client's place among the devices that its network's plan
	// connects at once (resident_client_left.go). Fifteen seconds: three of a
	// client's waits before it connects again, so that one that only changes its
	// connection keeps its place. Zero or negative keeps the place for
	// ExchangeResidentTtl, as that of a client that fell silent.
	ClientLeftTimeout time.Duration

	// Master switch for network peers, on the PEERS2 dirty-counter + poll
	// architecture (PEERS2.md) — the v1 pubsub delivery that caused the
	// 2026-07-15 outage is gone. Gates registration (announce), heartbeat
	// refresh, teardown bump, and the per-resident poll listener.
	// NewConnectHandler propagates this into ConnectionAnnounceSettings, so
	// this is the single switch for both.
	EnableNetworkPeers bool

	// dirty-counter poll cadence for the per-resident listeners (PEERS2.md):
	// each tick is one GET on the entity's slot (jittered ±20%), with a full
	// read only on version mismatch or every ListenerFullReadEvery-th tick
	// (insurance against a missed bump)
	NetworkPeersPollInterval time.Duration
	StreamHopsPollInterval   time.Duration
	ListenerFullReadEvery    int
	// How often a resident whose peer listener runs reads its network's view
	// for §8.19's peer filter (ACL-M6-04), from memory alone, sending the whole
	// list again, filtered, when the network's head row or verified position
	// moved: 1 s, inside §8.9's 5 s for a revocation to reach a server gate.
	// Non-positive reads it only when the list changes.
	NetworkPeerAclRecheckInterval time.Duration
	// How long a resident waits before it reads again the permission of a
	// listed stream whose last read found nothing stored for it
	// (runStreamAuthorizations). Such a stream has lapsed: its records ended
	// before its hop left the client's hop set. 5 minutes: 97% of the reads,
	// 13k a second, found nothing stored when every listed stream was read
	// every 30 s (CPUOPT20 connect 1). Non-positive reads it every 30 s.
	StreamAuthorizationMissingRereadTimeout time.Duration

	// redis key-event delta delivery for the peers + stream-hops listeners
	// (PEERSSTREAMS2.md). Off -> pure PEERS2 poll behavior above.
	KeyEventDelivery KeyEventDeliverySettings
	// the subscriptions to the clients' removal notices, which run with
	// KeyEventDelivery.Enabled (CLIENTCLOSE.md section 3)
	ClientRemovedNotices model.ClientRemovedNoticeSettings
	// Requests per CloseSequences frame. Defaults to 512 (about 9 KiB);
	// non-positive uses the default. The listener reduces larger values to
	// fit the exchange and minimum supported client carrier limits.
	// Framers below the control sender's 4 KiB envelope leave requests pending.
	ClientCloseBatchSize int
	// The most transport addresses one ObservedAddresses frame carries
	// (resident_observed_addresses.go). 16, the most a client keeps: a client
	// has a few transports, each seen from one address per family.
	// Non-positive uses the default.
	ObservedAddressesMaxCount int
	// the residents' half of the webrtc extender carrier's signaling relay
	// (extender_webrtc_relay.go): its bounds per exchange process
	ExtenderWebRtcRelay ExtenderWebRtcRelaySettings

	ExchangeResidentWaitTimeout time.Duration
	ExchangeResidentPollTimeout time.Duration

	ForwardEnforceActiveContracts bool

	// How long a positive contract-hole lease stays fresh for packet
	// allowance, refreshed in the background at half of it, and never past
	// the lease's own deadline (resident_contract_manager.go). A close this
	// process applies drops the pair at once; a close elsewhere is seen at
	// the next refresh. 30 s (owner, 2026-12-18; CPUOPT20.md §1), was 5 s.
	ContractManagerCheckTimeout time.Duration
	// The most goroutines the process keeps waiting for a next background
	// refresh of a packet allowance (resident_contract_refreshers.go). It
	// bounds what waits, not the refreshes in flight: one that finds none
	// waiting starts its own. Non-positive keeps none.
	ContractRefreshMaxIdleCount int
	DrainOneTimeout             time.Duration
	DrainAllTimeout             time.Duration

	// drain coordination (CONNECTDRAIN2.md). `EnableDrainExcuse` gates the
	// excuse markers written at drain / migrate and their consumption in the
	// announce new-connection branch. `EnableDrainCoordination` gates the
	// admission gate (new connections are refused while draining) and the
	// migrate broadcast, so evicted clients land on a sibling instead of
	// bouncing on the draining service.
	EnableDrainExcuse       bool
	EnableDrainCoordination bool
	// ttl for the drain excuse markers; bounds a stale marker to one excuse
	// window. Must cover redial + announce delay + the first sync (~2-3 min).
	// A drain's own markers live longer when its pacing needs it
	// (drainPacingFor)
	DrainExcuseTtl time.Duration
	// how long a drained client's excuse outlives the drain's last scheduled
	// migration or eviction: its redial, the announce delay and the first
	// sync (~2-3 min)
	DrainExcuseRedialTimeout time.Duration
	// the shortest window over which migrate times are spread across the
	// drained clients; the straggler sweep starts after the window
	DrainMigrateWindow time.Duration
	// the most migrations a second a draining process schedules, in any
	// stretch of its window. A process with more residents than
	// DrainMigrateWindow holds at this rate spreads them over a longer
	// window, as long as they need, bounded only by the drain's own deadline
	// (drainPacingFor). Each migration is a reconnect elsewhere, whose
	// admission and contracts write to the database: on 2026-12-15 one
	// block's clients migrating within two minutes held the api's p95 at 5 s
	// for about three minutes, and on 2026-12-21, with the window capped at
	// 4 min 30 s, a block of 146k clients (22-34k a process) for about six
	DrainMigratePerSecond int
	// the longest a migrate time lies after its frame's send. A client waits
	// at most five minutes for a scheduled migration (connect
	// MigrateMaxScheduleDelay, in the multi-client and the provider paths),
	// counted from the frame's arrival, and migrates then. This stays under
	// that, with room for the send and clock skew, so no client cuts its wait
	// short: a frame whose migrate time is further out is sent later, as its
	// migrate time approaches. A client only waits out the lead, so it is
	// short: a frame already sent keeps its migrate time, and a drain's pause
	// on the fleet's pool acquire wait (DrainDbWaitPauseThreshold) holds back
	// reconnects only from this long after it starts. On 2026-12-21 a
	// database stall lasted about five minutes, and a lead of 4 min 30 s
	// would have let almost all of its reconnects land. It leaves room for a
	// frame's budget past its send time (DrainMigrateBroadcastTimeout)
	DrainMigrateMaxScheduleDelay time.Duration
	// bound on enqueueing one migrate frame during the broadcast, so a
	// wedged client cannot stall the drain
	DrainMigrateSendTimeout time.Duration
	// maximum number of migrate sends in flight. Together with
	// DrainMigrateBroadcastTimeout this prevents a large or wedged resident
	// population from serially consuming the whole migration window.
	DrainMigrateFanout int
	// how late after its send time a resident's migrate frame may still be
	// attempted. A resident whose frame cannot be attempted inside this
	// budget falls through to the straggler sweep instead of delaying every
	// later frame.
	DrainMigrateBroadcastTimeout time.Duration
	// target duration for the straggler sweep; the per-resident pace adapts
	// to the remaining count within this budget, capped by `DrainOneTimeout`
	DrainStragglerSweepTimeout time.Duration
	// Back-pressure on a drain's broadcast (broadcastResidentMigrates). Each
	// migration is a reconnect elsewhere whose admission and contracts write
	// to the database, on top of whatever the database already carries: on
	// 2026-12-21 two blocks drained onto a database at 0.85-0.90 CPU busy and
	// held the api's p95 at 2-5 s for about five minutes each. While the
	// fleet's Postgres pool acquire wait (the median of the waits the connect
	// processes that are not draining publish in the load table,
	// drainFleetPoolAcquireWait) is above this, the drain sends no migrate
	// frames, and every migrate time still to send moves later by the pause,
	// so the drain resumes at its pace rather than catching up. The draining
	// process's own pool cannot tell: it empties as its residents leave (it
	// read 0-22 ms on 2026-12-21 while the other processes read 100-460 ms).
	// A reading that cannot be made does not pause. Non-positive disables the
	// pause.
	DrainDbWaitPauseThreshold time.Duration
	// how often a drain reads the fleet's pool acquire wait while it sends
	// its frames or pauses
	DrainDbWaitReadInterval time.Duration
	// the most a drain's broadcast pauses in all. The pauses never take the
	// migrate window past the drain's own bound (drainPacingFor), and the
	// drain's excuses outlive the longest window they may make. Bounded so a
	// connect roll that waits for each block's drain is not held for long
	DrainDbWaitMaxPause time.Duration
	// Replaces the Redis write of a drain excuse marker (markClientDrained)
	// in tests. Nil in production.
	drainExcuseWriteForTest func(clientId server.Id, residentId server.Id, ttl time.Duration)

	IngressSecurityPolicyGenerator func(*connect.SecurityPolicyStatsCollector) connect.SecurityPolicy
	EgressSecurityPolicyGenerator  func(*connect.SecurityPolicyStatsCollector) connect.SecurityPolicy

	StreamPollTimeout time.Duration

	// passed to controller.ConnectControlFrames so SignStoredContract uses
	// the right HMAC-cutover network event time for this exchange.
	ContractManagerSettings *connect.ContractManagerSettings

	ExchangeChaosSettings

	ExchangeMoveSettings
	ExchangeMoverSettings

	ExchangeLocalTransportSettings

	ExchangeStuckProviderRecycleSettings

	ExchangeSidecarPushSettings

	// Whether this exchange hosts §8.9's gate cache, so its key-event
	// subscriber takes every network's {acl_<networkId>}v and routes each INCR
	// to the cache through SetAclGate. Off: the contract gate that hosts it
	// is ACL-M4-01's.
	EnableAclGate bool
	// the process's census of its runtime timer changes (timer_census.go),
	// which the connect service starts with its exchange
	TimerCensus server.TimerCensusSettings

	ExchangeRecordFormatSettings
}

// Reports one exchange writer ping timer arm to a test.
func (self *ExchangeSettings) pingTimerArmedForTest() {
	if armed := self.afterPingTimerArmForTest; armed != nil {
		armed()
	}
}

type ExchangeChaosSettings struct {
	ResidentShutdownPerSecond float64
}

func DefaultExchangeSettings() *ExchangeSettings {
	settings := DefaultExchangeSettingsWithBufferSize(defaultExchangeBufferSize)
	settings.ToClientBufferSize = defaultToClientBufferSize
	settings.ToClientBufferByteCount = defaultToClientBufferByteCount
	settings.AcceptUnsentSocketByteCount = defaultToClientUnsentSocketByteCount
	settings.DialReceiveSocketByteCount = defaultToClientReceiveSocketByteCount
	return settings
}

// Every exchange queue but the `ForwardBufferSize` one has the buffer size,
// those of a client connection included. 0 is for deadlock testing.
func DefaultExchangeSettingsWithBufferSize(bufferSize int) *ExchangeSettings {
	connectionHandlerSettings := DefaultConnectHandlerSettings()
	exchangeResidentWaitTimeout := 30 * time.Second
	return &ExchangeSettings{
		ConnectHandlerSettings: *connectionHandlerSettings,

		ExchangeBufferSize:   bufferSize,
		ToClientBufferSize:   bufferSize,
		FromClientBufferSize: bufferSize,

		ForwardBufferSize: defaultForwardBufferSize,
		// non-blocking receive-forward delivery in production
		ForwardTimeout:                 0,
		ResidentControlQueueSize:       defaultResidentControlQueueSize,
		ResidentForwardQueueSize:       defaultResidentForwardQueueSize,
		ResidentForwardQueueShardCount: defaultResidentForwardQueueShardCount,

		ExchangeWriteBatchCount:     256,
		ExchangeWriteBatchByteCount: ByteCount(256 * 1024),
		ExchangeReadBufferByteCount: 64 * 1024,

		// 64kib minimum contract
		// this is set high enough to limit the number of parallel contracts and avoid contract spam
		MinContractTransferByteCount: ByteCount(64 * 1024),

		// this must match the warp `settings.yml` for the environment
		StartInternalPort: 5080,

		MaxConcurrentForwardsPerResident: 8 * 1024,

		// ResidentIdleTimeout: 300 * time.Minute,
		// Most forwards end as an idle tail, holding a socket, goroutines and
		// buffers after their last payload. A forward that resumes later
		// redials, which costs one resident lookup and a handshake.
		ForwardIdleTimeout:        3 * time.Minute,
		ForwardCarriedInterval:    500 * time.Millisecond,
		ForwardCarriedMaxInterval: 30 * time.Second,

		ForwardCarriedRoomInterval:          30 * time.Second,
		ForwardCarriedRoomTimeout:           2 * time.Second,
		ForwardCarriedTrickleByteCount:      16 * 1024,
		ForwardCarriedTrickleBurstByteCount: 64 * 1024 * 1024,
		ControlMinTimeout:                   5 * time.Millisecond,

		ExchangeConnectTimeout: 15 * time.Second,
		// An exchange ping only keeps the peer's read deadline and the
		// resident's activity TTL from lapsing on an idle connection, so it
		// is as rare as they allow: a ping that takes its whole 15 s write
		// timeout still arrives a second before the 30 s read deadline. One
		// toward a client's edge may take longer, and the edge's read deadline
		// then ends the connection, unless the edge was not reading. A
		// peer host that dies on an idle connection is found by the
		// keepalive, 5 s after a ping is due. Every version reads with the
		// same deadline, so mixed versions interoperate.
		ExchangePingTimeout:                14 * time.Second,
		ExchangeReadTimeout:                connectionHandlerSettings.ReadTimeout,
		ExchangeReadHeaderTimeout:          exchangeResidentWaitTimeout,
		ExchangeWriteHeaderTimeout:         exchangeResidentWaitTimeout,
		ExchangeReconnectAfterErrorTimeout: 1 * time.Second,
		ExchangeKeepAliveIdleMargin:        time.Second,
		ExchangeKeepAliveInterval:          time.Second,
		ExchangeKeepAliveCount:             4,
		ExchangeResidentTtl:                300 * time.Second,
		ResidentRecheckSpread:              20 * time.Second,
		ResidentRecheckInterval:            5 * time.Millisecond,
		ResidentRecheckSampleCount:         2,
		ResidentRecheckSampleInterval:      time.Second,
		ResidentRecheckMaxReadCount:        32,
		AbandonedNominationCleanupTimeout:  time.Second,
		ClientLeftTimeout:                  15 * time.Second,
		// network peers re-enabled on the PEERS2 poll architecture (PEERS2.md) —
		// the pubsub delivery that caused the 2026-07-15 outage is gone (no
		// standing connections, no fanout; readers poll a per-network counter).
		// This is the single source of truth: NewConnectHandler propagates it
		// into ConnectionAnnounceSettings so one flag gates both. Canary by
		// deploying to one connect block first (PEERS2.md §6).
		EnableNetworkPeers:            true,
		NetworkPeersPollInterval:      5 * time.Second,
		StreamHopsPollInterval:        5 * time.Second,
		ListenerFullReadEvery:         10,
		NetworkPeerAclRecheckInterval: time.Second,

		StreamAuthorizationMissingRereadTimeout: 5 * time.Minute,

		KeyEventDelivery: KeyEventDeliverySettings{
			// ON (2026-07-18). PREREQUISITE: `notify-keyspace-events "Kg$sx"`
			// must be live on every data node BEFORE this build deploys (xops
			// redis.conf.j2 + redis-set-notify-keyspace-events.sh) — with
			// generation off, peer/hop delivery silently degrades to the
			// corrective poll cadence below (minutes, vs seconds on v2).
			Enabled:                 true,
			CorrectivePollInterval:  5 * time.Minute,
			ResubscribeTimeout:      5 * time.Second,
			TopologyRefreshInterval: 60 * time.Second,
			ResyncSpreadTimeout:     30 * time.Second,
			// half of session.SessionRevocationEventTtl
			SessionRevocationSweepWindow:    30 * time.Minute,
			SessionRevocationSweepBatchSize: 256,
			SessionRevocationSweepTimeout:   2 * time.Second,
		},
		ClientRemovedNotices:      *model.DefaultClientRemovedNoticeSettings(),
		ClientCloseBatchSize:      512,
		ObservedAddressesMaxCount: 16,
		ExtenderWebRtcRelay:       *DefaultExtenderWebRtcRelaySettings(),

		ExchangeResidentWaitTimeout: exchangeResidentWaitTimeout,
		ExchangeResidentPollTimeout: 15 * time.Second,

		ForwardEnforceActiveContracts: true,

		// default drain 300/minute
		DrainOneTimeout: 200 * time.Millisecond,
		// this is set by warp
		DrainAllTimeout: 60 * time.Minute,

		EnableDrainExcuse:            true,
		EnableDrainCoordination:      true,
		DrainExcuseTtl:               5 * time.Minute,
		DrainExcuseRedialTimeout:     3 * time.Minute,
		DrainMigrateWindow:           2 * time.Minute,
		DrainMigratePerSecond:        40,
		DrainMigrateMaxScheduleDelay: 30 * time.Second,
		DrainMigrateSendTimeout:      1 * time.Second,
		DrainMigrateFanout:           64,
		DrainMigrateBroadcastTimeout: 10 * time.Second,
		DrainStragglerSweepTimeout:   2 * time.Minute,
		DrainDbWaitPauseThreshold:    50 * time.Millisecond,
		DrainDbWaitReadInterval:      5 * time.Second,
		DrainDbWaitMaxPause:          15 * time.Minute,

		ContractManagerCheckTimeout: 30 * time.Second,
		// several times the refreshes a process has in flight at once: hundreds
		// a second, each a Redis read of a few milliseconds
		ContractRefreshMaxIdleCount: 32,

		StreamPollTimeout: 60 * time.Second,

		ContractManagerSettings: connect.DefaultContractManagerSettings(),

		ExchangeChaosSettings: *DefaultExchangeChaosSettings(),

		ExchangeMoveSettings:  *DefaultExchangeMoveSettings(),
		ExchangeMoverSettings: *DefaultExchangeMoverSettings(),

		ExchangeLocalTransportSettings: *DefaultExchangeLocalTransportSettings(),

		ExchangeStuckProviderRecycleSettings: *DefaultExchangeStuckProviderRecycleSettings(),

		ExchangeSidecarPushSettings: *DefaultExchangeSidecarPushSettings(),
		TimerCensus:                 *server.DefaultTimerCensusSettings(),

		ExchangeRecordFormatSettings: *DefaultExchangeRecordFormatSettings(),
	}
}

func DefaultExchangeChaosSettings() *ExchangeChaosSettings {
	return &ExchangeChaosSettings{
		ResidentShutdownPerSecond: 0.0,
	}
}

// residents live in the exchange
// a resident for a client id can be nominated to live in the exchange with `NominateLocalResident`
// any time a resident is not reachable by a transport, the transport should nominate a local resident
// KeyEventDeliverySettings configures the redis key-event delta transport
// (PEERSSTREAMS2.md). All tunables live here — no global constants.
type KeyEventDeliverySettings struct {
	// master switch. When enabled the exchange runs one shared key-event
	// subscriber, residents' listeners consume per-key deltas, and the poll
	// becomes the corrective backstop at `CorrectivePollInterval` with the
	// unconditional insurance read disabled. Off -> pure PEERS2 poll.
	Enabled bool
	// corrective poll cadence while events are enabled (±20% jitter). This
	// bounds the staleness of any dropped event.
	CorrectivePollInterval time.Duration
	// backoff between failed (re)subscribes
	ResubscribeTimeout time.Duration
	// how often the subscriber re-checks the cluster master set (a moved
	// slot emits events on the new owner)
	TopologyRefreshInterval time.Duration
	// a (re)subscribe resyncs every registration; the resyncs are trickled
	// over this window so they do not stampede the registry
	ResyncSpreadTimeout time.Duration
	// a resync rechecks the session leases of only the networks whose
	// revocation event key exists, when the last completed sweep started less
	// than this long before (key_event_resync.go). Past it, every lease is
	// rechecked. It is capped at half of session.SessionRevocationEventTtl, so
	// a revocation since that sweep still shows; non-positive rechecks every
	// lease
	SessionRevocationSweepWindow time.Duration
	// networks read in one pipelined round trip of a sweep; non-positive reads
	// one a round trip
	SessionRevocationSweepBatchSize int
	// the longest a sweep's round trip may take; the networks of one that does
	// not answer in time have their leases rechecked
	SessionRevocationSweepTimeout time.Duration
}

const defaultKeyEventCorrectivePollInterval = 5 * time.Minute

type Exchange struct {
	// cleanupCtx context.Context
	ctx    context.Context
	cancel context.CancelFunc

	// identifies this exchange instance in move intents (MOVE.md §5.3)
	exchangeId server.Id

	host    string
	service string
	block   string
	// any of the ports may be used
	// a range of ports are used to scale one socket per transport or forward,
	// since each port allows at most 65k connections from another connect instance
	hostToServicePorts map[int]int
	routes             map[string]string

	// the edge inventory moves target; nil while moves are disabled
	edgeInventory *EdgeInventory

	settings *ExchangeSettings
	// the process's logical timers: the residents' idle watches and
	// registration refreshes, the forwards' idle watches, and the timers of
	// the handler's announcements and authorization leases. Nil in an
	// exchange a test builds without newExchange, which gives each such timer
	// a sweep of its own (LBALTOPT2.md §8.1).
	timerSweep *timersweep.Sweep
	// what the residents and forwards mark their activity with
	// (resident_activity_clock.go). Nil, the wall clock, in an exchange a test
	// builds without newExchange.
	activityClock         *activityClock
	memoryOwnerLedger     *connect.TransferMemoryOwnerLedger
	payloadOwnerLedger    *residentPayloadLedger
	sdkPayloadOwnerLedger *connect.TransferPayloadOwnerLedger
	// Optional already-bound sockets keyed by service port. Tests use these to
	// eliminate release-to-rebind races and cross-process SO_REUSEPORT
	// interference. The Exchange owns and closes every supplied listener.
	servicePortListeners          map[int]net.Listener
	servicePortListenersCloseOnce sync.Once
	// Nil in production; ownership tests replace protocol handling after the
	// real accept-loop admission boundary.
	handleExchangeConnectionForTest func(net.Conn)
	// Nil in production; generation tests observe the exact point at which an
	// accepted header has found no local resident and is about to wait.
	afterResidentMissingForTest func()
	// Nil in production; constructor tests inject failure after child ownership
	// exists but before the fallible peer-profile lookup publishes callbacks.
	beforeResidentProfileForTest func(*Resident)
	// Nil in production; a nomination test fails the count of its sidecar's client.
	beforeSidecarCountForTest func(server.Id)
	// Nil in production; composed nomination tests replace only the profile
	// lookup while retaining resident construction and lifecycle ownership.
	residentProfileForTest func(context.Context, server.Id) (server.Id, bool, model.NetworkPeerCategory, *model.NetworkPeer, bool)
	// Nil in production; with residentProfileForTest, the client's push marks
	// the replaced read would have read (sidecar_publisher.go).
	residentPushMarksForTest func(server.Id) model.SidecarPushMarks
	// Nil in production; tests take each resident publisher as it starts.
	afterSidecarPublisherStartForTest func(*Resident, *pushservice.SidecarPublisher)
	// Nil in production; nomination tests wait for retirement after lifecycle
	// workers start to verify that cleanup cannot precede map publication.
	afterResidentWorkersStartedForTest func(*Resident)
	// Nil in production; tests wait for a retired resident's cleanup, its
	// registrations and its sidecar entry removed, to observe what it left.
	afterResidentCleanupForTest func(*Resident)
	// Nil in production; registration tests refuse a client's nominations, as
	// a draining exchange or a failed nomination would, while its connection
	// stays open, until it returns false.
	refuseNominationForTest func(clientId server.Id) bool
	// Nil in production; registration tests wait for a resident's teardown,
	// its peer registration cleanup included, to finish.
	afterResidentTeardownForTest func(*Resident)
	// Nil in production; teardown tests observe when a resident's teardown
	// starts to wait for its registration heartbeat to stop.
	beforeResidentRegistrationRefreshJoinForTest func(*Resident)
	// Nil in production; refresh tests replace a resident's registration
	// refresh and observe when each one comes.
	refreshResidentRegistrationForTest func(*Resident) bool
	// Nil in production; recheck tests say whose record is gone.
	residentRecordAbsentForTest func(clientId server.Id) bool
	// Nil in production; local transport tests hold an attach after its
	// generation check, a pump after it takes a batch's first message and
	// after it gathers the batch, and a pump before it waits on a delivery
	// that would block (resident_local_transport.go).
	beforeLocalTransportAttachForTest func(*Resident)
	beforeLocalTransportGatherForTest func(*localTransportLink, localTransportDirection)
	afterLocalTransportGatherForTest  func(*localTransportLink, localTransportDirection, int)
	beforeLocalTransportBlockForTest  func(*localTransportLink, localTransportDirection)
	// Nil in production; local forward tests hold an attach after its
	// generation check, and observe each forward that dials its destination
	// over the exchange (resident_local_forward.go).
	beforeLocalForwardAttachForTest func(*Resident)
	beforeForwardDialForTest        func(ExchangeHeader)

	// the residents' goroutines for packet allowance refreshes; nil in an
	// exchange a test builds without newExchange
	contractRefreshers *residentContractRefreshers
	// in-process delivery of transports to local residents; nil while
	// EnableLocalTransport is off (resident_local_transport.go)
	localTransport *exchangeLocalTransport
	// in-process delivery of forwards to local destination residents; nil
	// while EnableLocalForward is off (resident_local_forward.go)
	localForward *exchangeLocalTransport

	// recycles of stuck providers the api reports; nil while
	// EnableStuckProviderRecycle is off (client_recycle.go)
	stuckProviderRecycle *exchangeStuckProviderRecycle

	// the shared key-event subscriber (PEERSSTREAMS2.md); nil unless
	// KeyEventDelivery.Enabled
	keyEventSubscriber *keyEventSubscriber
	// the clients' removal notices; set exactly when keyEventSubscriber is
	clientRemovedNotices        *model.ClientRemovedNotices
	contractOriginNotifications *model.ContractOriginNotifications
	// the webrtc extender carrier offers this exchange's residents relay at
	// once, over all of them (ExtenderWebRtcRelaySettings.MaxConcurrentRelays)
	extenderWebRtcRelaySlots chan struct{}
	// the wakes of the residents' relays: this process's own offer channel,
	// set exactly when keyEventSubscriber is (extender_webrtc_offer_wakes.go)
	extenderWebRtcOfferWakes *extenderWebRtcOfferWakes

	// what resident publishers read and the ack they raise, over server.Redis;
	// nil while EnableSidecarPush is off (sidecar_publisher.go)
	sidecarPushRedis pushservice.PublisherRedis

	// set once `Drain` starts. While draining, new connections are refused
	// (`ConnectHandler.Connect` 503s and `NominateLocalResident` declines) so
	// evicted clients land on a sibling service instead of bouncing on this
	// one (CONNECTDRAIN2.md §3.3)
	draining atomic.Bool
	// the ttl of this drain's excuse markers, set before the drain writes
	// them (drainPacingFor); zero before a drain, which writes DrainExcuseTtl
	drainExcuseTtl atomic.Int64

	// the looks at every resident's record after the registry lost some
	residentRecheck residentRecheck

	stateLock sync.Mutex
	// client id -> resident
	residents map[server.Id]*Resident
	// client id -> closed and removed whenever that client's resident map entry
	// changes. Accepted exchange handshakes use it to avoid sleeping through a
	// resident installation while retaining the poll timeout as a backstop.
	residentChanges map[server.Id]chan struct{}
	// resident id -> client id of each nomination in flight here, from before
	// its reservation in Redis until its resident is published into
	// `residents` or it is abandoned. A reader of the reservation can reach
	// this exchange before the publication; only such a generation is worth
	// an accepted handshake's wait (handleExchangeConnection). Nil until the
	// first one.
	residentNominations map[server.Id]server.Id

	// The client's transports on this process (H1 and every QUIC carrier):
	// client id -> connection id -> cancel func. A drain waits for these.
	connections map[server.Id]map[server.Id]context.CancelFunc
	// connection id -> the moved close of one of those transports, for a
	// compulsory move's deadline. Nil until the first one.
	connectionMovedCloses map[server.Id]func()
	// connection id -> the typed authorization close of one of those
	// transports, for an api removal (CLIENTCLOSE.md). Nil until the first one.
	connectionAuthorizationCloses map[server.Id]func(int)
	// the connection ids of those transports that a removal closed and that
	// have not ended yet: a removal's later reports leave them alone. Nil until
	// the first one.
	removedConnections map[server.Id]struct{}
	// decides at drain time whether drains may send moves; nil allows
	// (SetDrainMovesAllowed)
	drainMovesAllowed func(context.Context) bool
	// reads the fleet's pool acquire wait for a drain's back-pressure; nil
	// never pauses (SetDrainFleetPoolAcquireWait)
	drainFleetPoolAcquireWait func(context.Context) (time.Duration, bool)
	// hears of each new local resident (SetResidentArrivalListener)
	residentArrivalListener func(clientId server.Id, byIntent bool)
	// client id -> accepted inbound exchange connections. An inbound exchange
	// connection routes into a local resident and ends with it, so a drain
	// does not wait for these (MOVE.md §2.3). Nil until the first one.
	exchangeConnectionCounts map[server.Id]int
	// client ids already given a drain excuse. Residents carry their own
	// drained bit for teardown behavior, but connection-only split state has
	// no Resident on which to store that bit.
	drainedClients map[server.Id]struct{}

	// residentWorkerLock closes admission before tests or an orderly owner wait
	// for all resident cleanup, including its final model/Redis removals.
	residentWorkerLock    sync.Mutex
	residentWorkersClosed bool
	residentWorkers       sync.WaitGroup

	// connectionWorkerLock closes listener and accepted-connection admission
	// before WaitForIdle joins every exchange socket owner.
	connectionWorkerLock    sync.Mutex
	connectionWorkersClosed bool
	connectionWorkers       sync.WaitGroup
}

func (self *Exchange) IsDraining() bool {
	return self.draining.Load()
}

func NewExchange(
	ctx context.Context,
	host string,
	service string,
	block string,
	hostToServicePorts map[int]int,
	routes map[string]string,
	settings *ExchangeSettings,
) *Exchange {
	return newExchange(ctx, host, service, block, hostToServicePorts, routes, settings, nil)
}

// NewExchangeWithListeners is equivalent to NewExchange, but uses the
// already-bound listener for each matching service port. It lets an in-process
// server retain an OS-assigned port continuously through startup.
func NewExchangeWithListeners(
	ctx context.Context,
	host string,
	service string,
	block string,
	hostToServicePorts map[int]int,
	routes map[string]string,
	settings *ExchangeSettings,
	servicePortListeners map[int]net.Listener,
) *Exchange {
	return newExchange(
		ctx,
		host,
		service,
		block,
		hostToServicePorts,
		routes,
		settings,
		maps.Clone(servicePortListeners),
	)
}

func newExchange(
	ctx context.Context,
	host string,
	service string,
	block string,
	hostToServicePorts map[int]int,
	routes map[string]string,
	settings *ExchangeSettings,
	servicePortListeners map[int]net.Listener,
) *Exchange {
	cancelCtx, cancel := context.WithCancel(ctx)

	exchange := &Exchange{
		ctx:                   cancelCtx,
		cancel:                cancel,
		exchangeId:            server.NewId(),
		host:                  host,
		service:               service,
		block:                 block,
		hostToServicePorts:    hostToServicePorts,
		routes:                routes,
		settings:              settings,
		timerSweep:            timersweep.New(timersweep.DefaultTick),
		contractRefreshers:    newResidentContractRefreshers(cancelCtx, settings.ContractRefreshMaxIdleCount),
		memoryOwnerLedger:     settings.MemoryOwnerLedger,
		payloadOwnerLedger:    settings.payloadOwnerLedger,
		sdkPayloadOwnerLedger: settings.SDKPayloadOwnerLedger,
		servicePortListeners:  servicePortListeners,
		residents:             map[server.Id]*Resident{},
		residentChanges:       map[server.Id]chan struct{}{},
		connections:           map[server.Id]map[server.Id]context.CancelFunc{},
		drainedClients:        map[server.Id]struct{}{},
		extenderWebRtcRelaySlots: make(
			chan struct{},
			max(0, settings.ExtenderWebRtcRelay.MaxConcurrentRelays),
		),
	}

	exchange.publishDrainPace()

	exchange.activityClock = newActivityClock(cancelCtx, exchange.timerSweep)

	if settings.KeyEventDelivery.Enabled {
		// one shared key-event subscriber per exchange (PEERSSTREAMS2.md §5.1):
		// residents register their listeners with it in `Resident.Run`
		exchange.keyEventSubscriber = newKeyEventSubscriber(cancelCtx, &settings.KeyEventDelivery, settings.EnableStuckProviderRecycle, settings.EnableSidecarPush, settings.EnableAclGate)
		// the removal notices of the clients connected to this process: the
		// process its transports' connection rows name, which in production
		// is the exchange's host, service and block
		exchange.clientRemovedNotices = model.NewClientRemovedNotices(
			cancelCtx,
			exchangeClientRemovedNoticeSettings(&settings.ClientRemovedNotices, model.ClientRemovedProcessChannelOfThisProcess()),
			exchange.clientRemovedNoticeHandler(),
		)
		// the residents' webrtc offers wake this process on its own channel,
		// the one its resident registrations name (connect/EXTENDER.md S8)
		exchange.extenderWebRtcOfferWakes = newExtenderWebRtcOfferWakes(
			cancelCtx,
			model.ExtenderWebRtcOfferChannel(host, service, block),
			server.DefaultRedisShardSubscriptionSettings(),
			nil,
			settings.KeyEventDelivery.ResyncSpreadTimeout,
		)
	}
	if settings.EnableSidecarPush {
		exchange.sidecarPushRedis = model.NewSidecarPushRedis(nil)
	}
	exchange.contractOriginNotifications = model.NewContractOriginNotifications(cancelCtx, model.DefaultContractOriginNotificationSettings())
	exchange.localTransport = newExchangeLocalTransport(cancelCtx, settings, block, ExchangeOpTransport)
	exchange.localForward = newExchangeLocalTransport(cancelCtx, settings, block, ExchangeOpForward)
	// flags arrive only as key events
	if exchange.keyEventSubscriber != nil {
		exchange.stuckProviderRecycle = newExchangeStuckProviderRecycle(cancelCtx, settings, exchange.recycleStuckProvider)
		if exchange.stuckProviderRecycle != nil {
			exchange.keyEventSubscriber.SetClientRecycle(exchange.handleClientRecycle)
		}
	}
	if settings.EnableMove {
		inventoryProcessHost := host
		if settings.edgeInventoryProcessHostForTest != "" {
			inventoryProcessHost = settings.edgeInventoryProcessHostForTest
		}
		inventoryLoad := loadVaultServicesYaml
		if settings.edgeInventoryLoadForTest != nil {
			inventoryLoad = settings.edgeInventoryLoadForTest
		}
		exchange.edgeInventory = newEdgeInventory(
			cancelCtx,
			inventoryProcessHost,
			settings.MoveInventoryRefreshInterval,
			inventoryLoad,
		)
	}

	// Run only starts the listeners and waits, and each listener cancels the
	// exchange when it stops. A raise in Run leaves the started listeners
	// serving. A canceled exchange does not stop the process (connect/run.go),
	// so canceling it here would leave a host taking clients it cannot serve.
	go server.HandleError(exchange.Run)

	return exchange
}

func NewExchangeWithDefaults(
	ctx context.Context,
	host string,
	service string,
	block string,
	hostToServicePorts map[int]int,
	routes map[string]string,
) *Exchange {
	return NewExchange(ctx, host, service, block, hostToServicePorts, routes, DefaultExchangeSettings())
}

// reads the host and port configuration from the env
func NewExchangeFromEnv(ctx context.Context, settings *ExchangeSettings) *Exchange {
	host := server.RequireHost()
	service := server.RequireService()
	block := server.RequireBlock()
	routes := server.Routes()

	// service port -> host port
	hostPorts := server.RequireHostPorts()
	// internal ports start at `StartInternalPort` and proceed consecutively
	// each port can handle 65k connections
	// the number of connections depends on the number of expected concurrent destinations
	// the expected port usage is `number_of_residents * expected(number_of_destinations_per_resident)`,
	// and at most `number_of_residents * MaxConcurrentForwardsPerResident`

	// host port -> service port
	hostToServicePorts := map[int]int{}
	servicePort := settings.StartInternalPort
	for {
		hostPort, ok := hostPorts[servicePort]
		if !ok {
			break
		}
		hostToServicePorts[hostPort] = servicePort
		servicePort += 1
	}
	if len(hostToServicePorts) == 0 {
		panic(fmt.Errorf("No exchange internal ports found (starting with service port %d).", settings.StartInternalPort))
	}

	return NewExchange(ctx, host, service, block, hostToServicePorts, routes, settings)
}

func NewExchangeFromEnvWithDefaults(ctx context.Context) *Exchange {
	return NewExchangeFromEnv(ctx, DefaultExchangeSettings())
}

// Admits one exchange listener or accepted connection before shutdown.
func (self *Exchange) beginConnectionWorker() bool {
	self.connectionWorkerLock.Lock()
	defer self.connectionWorkerLock.Unlock()
	if self.connectionWorkersClosed {
		return false
	}
	self.connectionWorkers.Add(1)
	return true
}

// Releases one exchange listener or accepted connection.
func (self *Exchange) endConnectionWorker() {
	self.connectionWorkers.Done()
}

// Starts one admitted exchange socket owner. A raise ends that owner only. The
// exchange serves every resident on the host, so one accepted connection's
// fault, or the cancellation raise of its narrower context, must not cancel
// it. A listener cancels the exchange itself when it stops.
func (self *Exchange) startConnectionWorker(run func()) bool {
	if !self.beginConnectionWorker() {
		return false
	}
	go server.HandleError(func() {
		defer self.endConnectionWorker()
		run()
	})
	return true
}

func (self *Exchange) NominateLocalResident(
	clientId server.Id,
	instanceId server.Id,
	residentIdToReplace *server.Id,
) bool {
	return self.NominateLocalResidentWithContext(self.ctx, clientId, instanceId, residentIdToReplace)
}

// The requesting transport owns admission through metadata lookup and resident
// construction. A successfully installed resident belongs to the exchange and
// can serve other transports after this caller disconnects.
func (self *Exchange) NominateLocalResidentWithContext(
	callerCtx context.Context,
	clientId server.Id,
	instanceId server.Id,
	residentIdToReplace *server.Id,
) bool {
	nominated, _, _ := self.nominateLocalResident(callerCtx, clientId, instanceId, residentIdToReplace, residentNominationArgs{})
	return nominated
}

// What a nomination carries beyond the resident to replace.
type residentNominationArgs struct {
	// the transport declared provide intent: its provider intent check decides
	// the client limit (model.AdmitNetworkPeer)
	provideIntent bool
	// the move whose intent this nomination takes over by (MOVE.md §5.3);
	// zero for an ordinary nomination
	arrivedMoveId server.Id
}

// Nominates for a transport that may have declared provide intent. Returns
// whether the resident was nominated, whether a refusal was for the
// concurrent client limit, and, for a move arrival, whether another
// nomination held the record (model.NominateResidentWithFormatReplacing).
func (self *Exchange) nominateLocalResident(
	callerCtx context.Context,
	clientId server.Id,
	instanceId server.Id,
	residentIdToReplace *server.Id,
	args residentNominationArgs,
) (bool, bool, bool) {
	admissionCtx, admissionCancel := context.WithCancel(callerCtx)
	stopExchangeCancel := context.AfterFunc(self.ctx, admissionCancel)
	defer func() {
		stopExchangeCancel()
		admissionCancel()
	}()
	if admissionCtx.Err() != nil || self.ctx.Err() != nil {
		return false, false, false
	}
	// Admit before any model work. Close takes the same lock, so WaitForIdle
	// cannot observe a zero worker count while a pre-close nomination is still
	// between its database work and goroutine handoff.
	self.residentWorkerLock.Lock()
	if self.residentWorkersClosed {
		self.residentWorkerLock.Unlock()
		return false, false, false
	}
	self.residentWorkers.Add(1)
	self.residentWorkerLock.Unlock()
	workerStarted := false
	var abandonedNomination *model.NetworkClientResident
	var peerAdmission *model.NetworkPeerAdmission
	var sidecarAdmission *model.SidecarClientAdmission
	// the record a move arrival's reservation replaced, the moved resident's
	// (MOVE.md §5.3): that resident still serves, so an abandoned arrival puts
	// its record back, with the record's own expiry, instead of leaving the
	// client with none, and the intent stays one a sibling can take over
	var replacedRecord *model.ReplacedNetworkClientResident
	// the generation in flight here, ended only after its cleanup below, so a
	// handshake it wakes reads the record the cleanup left
	var nominationInFlight *server.Id
	defer func() {
		if !workerStarted {
			defer self.residentWorkers.Done()
			if abandonedNomination != nil {
				// A reservation may have committed before the caller vanished.
				// Remove only our generation, with a finite best-effort budget;
				// the existing Redis TTL remains the unavailable-store backstop.
				cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(admissionCtx), self.settings.AbandonedNominationCleanupTimeout)
				defer cleanupCancel()
				if replacedRecord != nil {
					if err := model.RestoreResidentForClientWithDeadline(cleanupCtx, clientId, abandonedNomination.ResidentId, replacedRecord); err != nil {
						glog.V(1).Infof("[r]abandoned arrival restore = %s\n", err)
					}
				} else if err := model.RemoveResidentForClientWithDeadline(cleanupCtx, clientId, abandonedNomination.ResidentId); err != nil {
					glog.V(1).Infof("[r]abandoned nomination cleanup = %s\n", err)
				}
			}
			if peerAdmission != nil && peerAdmission.Added {
				// The concurrent client gate held a slot for a connection that
				// never came: release it while the hold still holds the gate's
				// expiry, with the same budget. A lost release holds the slot
				// until the hold lapses, ExchangeResidentTtl after the gate.
				cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(admissionCtx), self.settings.AbandonedNominationCleanupTimeout)
				defer cleanupCancel()
				server.HandleError(func() {
					model.ReleaseNetworkPeerAdmission(cleanupCtx, peerAdmission)
				})
			}
			if sidecarAdmission != nil && sidecarAdmission.Added {
				// The gate added the client's entry for a connection that never
				// came: release it while it still holds the gate's expiry, with
				// the same budget. A lost release holds the slot until the entry
				// lapses, ExchangeResidentTtl after the gate.
				cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(admissionCtx), self.settings.AbandonedNominationCleanupTimeout)
				defer cleanupCancel()
				server.HandleError(func() {
					model.ReleaseSidecarClientAdmission(cleanupCtx, sidecarAdmission)
				})
			}
		}
		if nominationInFlight != nil {
			self.endResidentNomination(clientId, *nominationInFlight)
		}
	}()

	// Connection-activation gate for the plan's concurrent connected-client limit.
	// a draining exchange refuses new residents, so a redialing client fails
	// fast here and lands on a sibling service via the lb
	if self.settings.EnableDrainCoordination && self.draining.Load() {
		nominationRefusedCounter.WithLabelValues("draining").Inc()
		if glog.V(1) {
			glog.Infof("[exchange]nominate refused: draining\n")
		}
		return false, false, false
	}

	if refuse := self.refuseNominationForTest; refuse != nil && refuse(clientId) {
		return false, false, false
	}

	// Refuse to nominate a resident for a client that would push the network past
	// its limit, which keeps the client from becoming active. The gate counts the
	// network's connected clients and adds this one, by a hold its registration
	// takes over, in one step, so nominations racing for the network's last slots
	// cannot each pass (QD-1480). An intent provider is judged by its provider
	// intent check and a re-nomination of an already-counted client is not a new
	// connection (see model.AdmitNetworkPeer). A nomination that fails from here
	// releases the hold the gate added (the defer above). Peers off, nothing
	// registers the client, so the gate holds nothing and only checks. This is a
	// no-op, with no I/O, while enforce_concurrent_clients is false in pro.yml.
	peerHoldTtl := time.Duration(0)
	if self.settings.EnableNetworkPeers {
		peerHoldTtl = self.settings.ExchangeResidentTtl
	}
	peerAdmission = model.AdmitNetworkPeer(admissionCtx, clientId, args.provideIntent, peerHoldTtl)
	if !peerAdmission.Admitted {
		nominationRefusedCounter.WithLabelValues("concurrent_client_limit").Inc()
		if glog.V(1) {
			glog.Infof(
				"[exchange]nominate refused: client %s is over the network concurrent client limit\n",
				clientId,
			)
		}
		return false, true, false
	}
	// A sidecar's own client is counted in its network's connected sidecar set
	// (DESIGN.md 20.8), for our own numbers alone: it refuses nobody (owner
	// decision 1515), nor does a count that fails. A nomination that fails from
	// here releases the entry this added (the defer above). A no-op, with no
	// I/O, while enforce_sidecar_limits is false.
	server.HandleError(func() {
		if beforeCount := self.beforeSidecarCountForTest; beforeCount != nil {
			beforeCount(clientId)
		}
		sidecarAdmission = model.AdmitSidecarClient(admissionCtx, clientId, self.settings.ExchangeResidentTtl)
	})

	if admissionCtx.Err() != nil {
		return false, false, false
	}
	residentId := server.NewId()

	nomination := &model.NetworkClientResident{
		ClientId:              clientId,
		InstanceId:            instanceId,
		ResidentId:            residentId,
		ResidentHost:          self.host,
		ResidentService:       self.service,
		ResidentBlock:         self.block,
		ResidentInternalPorts: slices.Collect(maps.Keys(self.hostToServicePorts)),
	}
	// In flight before the reservation exists, so no reader of the
	// reservation finds this generation neither installed nor in flight.
	self.beginResidentNomination(clientId, residentId)
	nominationInFlight = &residentId
	// Cleanup also covers an ambiguous canceled Redis command whose write may
	// already have succeeded. Generation comparison preserves replacements.
	abandonedNomination = nomination
	var nominated bool
	var held bool
	if args.arrivedMoveId != (server.Id{}) {
		nominated, replacedRecord, held = model.NominateResidentWithFormatReplacing(
			admissionCtx,
			residentIdToReplace,
			nomination,
			self.settings.ExchangeResidentTtl,
			self.settings.residentRecordFormat(),
		)
	} else {
		nominated = model.NominateResidentWithFormat(
			admissionCtx,
			residentIdToReplace,
			nomination,
			self.settings.ExchangeResidentTtl,
			self.settings.residentRecordFormat(),
		)
	}
	if !nominated {
		if admissionCtx.Err() == nil {
			abandonedNomination = nil
		}
		return false, false, held
	}
	if admissionCtx.Err() != nil {
		return false, false, false
	}

	resident := newResidentDuringAdmission(
		self.ctx,
		admissionCtx,
		self,
		clientId,
		instanceId,
		residentId,
	)
	if admissionCtx.Err() != nil || self.ctx.Err() != nil {
		if err := resident.CloseAndWait(context.Background()); err != nil {
			glog.Errorf("[r]abandoned resident close wait = %s\n", err)
		}
		return false, false, false
	}
	resident.arrivedMoveId = args.arrivedMoveId
	// The concurrent client hold the gate wrote or kept is the resident's from
	// here until the client's registration takes it over: its close removes it
	// while it still holds the gate's expiry.
	if peerAdmission.NetworkId != nil && peerAdmission.HoldExpiryMs != 0 {
		resident.peerHoldNetworkId = peerAdmission.NetworkId
		resident.peerHoldExpiryMs = peerAdmission.HoldExpiryMs
	}
	// The entry the gate wrote is the resident's from here: its poll keeps it and
	// its close removes it. A resident that does not count, sidecar clients having
	// gone dark since the gate, leaves the entry to lapse. A count that failed left
	// no admission, and the resident's poll counts it.
	if resident.sidecarCountNetworkId != nil && sidecarAdmission != nil && sidecarAdmission.NetworkId != nil && *sidecarAdmission.NetworkId == *resident.sidecarCountNetworkId {
		resident.sidecarCountExpiryMs.Store(sidecarAdmission.ExpiryMs)
	}
	// Publish before any lifecycle worker can remove this generation. A worker
	// that retires immediately must not leave a later insertion behind it.
	var replacedResident *Resident
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		replacedResident = self.residents[clientId]
		self.residents[clientId] = resident
		self.notifyResidentChangedLocked(clientId)
		residentClientsGauge.Set(float64(len(self.residents)))
	}()
	if replacedResident != nil {
		replacedResident.Cancel()
	}
	if glog.V(1) {
		glog.Infof("[r]open %s\n", clientId)
	}
	workerStarted = true
	// note: initial peer registration happens in ConnectionAnnounce.run once
	// the connection survives the announce window (2026-07-15: registration
	// on the nomination hot path melted pubsub under connection churn and
	// hung nominations against memory-full redis nodes). The heartbeat below
	// maintains and re-adds the registration for the resident's lifetime.
	// Closed when the heartbeat loop returns.
	registrationRefreshDone := make(chan struct{})
	go server.HandleError(func() {
		defer self.residentWorkers.Done()
		defer func() {
			cleanupCtx := context.Background()
			model.RemoveResidentForClient(
				cleanupCtx,
				clientId,
				resident.residentId,
			)
			if afterTeardown := self.afterResidentTeardownForTest; afterTeardown != nil {
				defer afterTeardown(resident)
			}
			// The heartbeat stops before the registration goes. It runs on its
			// own goroutine, and one on its way when the resident ended would
			// add the registration back after the removal below, holding the
			// client's slot of the network's limit until the registration's
			// ttl. The resident is closed, so the loop returns at once and a
			// heartbeat's call ends with the resident's context.
			if beforeJoin := self.beforeResidentRegistrationRefreshJoinForTest; beforeJoin != nil {
				beforeJoin(resident)
			}
			<-registrationRefreshDone
			// RemoveNetworkPeer no-ops (no publish) when this resident never
			// registered, so churny residents that died before announcing
			// emit nothing here.
			// a drained or moved teardown skips the disconnect marker
			// entirely: the member registration ttl converts a non-returning
			// client to a disconnect anyway, and a returning client refreshes
			// the entry with no visible blip (CONNECTDRAIN2.md §3.2, MOVE.md
			// §5.7). So does a replaced resident's (residentReplaced).
			if self.settings.EnableNetworkPeers && resident.peerNetworkId != nil && !resident.drained.Load() && !resident.moved.Load() && !residentReplaced(cleanupCtx, clientId, resident.residentId) {
				if resident.peerCategory == model.NetworkPeerCategoryProxy {
					model.RemoveNetworkProxyPeer(
						cleanupCtx,
						*resident.peerNetworkId,
						clientId,
					)
				} else if resident.peerCategory == model.NetworkPeerCategoryProvider {
					model.RemoveNetworkProviderPeer(
						cleanupCtx,
						*resident.peerNetworkId,
						clientId,
					)
				} else if resident.peerCategory == model.NetworkPeerCategoryIsolated {
					model.RemoveNetworkIsolatedPeer(
						cleanupCtx,
						*resident.peerNetworkId,
						clientId,
					)
				} else if resident.peerCategory == model.NetworkPeerCategorySidecar {
					model.RemoveNetworkSidecarPeer(
						cleanupCtx,
						*resident.peerNetworkId,
						clientId,
					)
				} else if resident.peerCategory == model.NetworkPeerCategoryUnlisted {
					model.RemoveNetworkUnlistedPeer(
						cleanupCtx,
						*resident.peerNetworkId,
						clientId,
					)
				} else {
					model.RemoveNetworkPeer(
						cleanupCtx,
						*resident.peerNetworkId,
						clientId,
						resident.residentId,
					)
				}
			}
			// the concurrent client hold goes with the resident when its client
			// never registered, as a connection gone in its announce window,
			// so the slot frees at once; but for a drain or a move, whose
			// returning client's gate keeps it, and only while it holds this
			// resident's gate's expiry: a newer resident's gate kept it later,
			// and a registration took it over or wrote over it
			if resident.peerHoldNetworkId != nil && !resident.drained.Load() && !resident.moved.Load() {
				server.HandleError(func() {
					model.RemoveNetworkPeerHold(cleanupCtx, *resident.peerHoldNetworkId, clientId, resident.peerHoldExpiryMs)
				})
			}
			// the sidecar set's entry goes with the resident, but for a drain
			// or a move, whose returning client refreshes it before its ttl,
			// and only while it holds this resident's last write: a newer
			// resident of the client, which replaced this one, keeps its own
			if resident.sidecarCountNetworkId != nil && !resident.drained.Load() && !resident.moved.Load() {
				server.HandleError(func() {
					model.RemoveNetworkSidecarClient(cleanupCtx, *resident.sidecarCountNetworkId, clientId, resident.sidecarCountExpiryMs.Load())
				})
			}
			if afterCleanup := self.afterResidentCleanupForTest; afterCleanup != nil {
				afterCleanup(resident)
			}
		}()

		defer self.closeResidentAndWait(resident)

		server.HandleError(resident.Run)
		if glog.V(1) {
			glog.Infof("[r]close %s\n", clientId)
		}
	})
	go server.HandleError(resident.runIdleWatcher)
	go server.HandleError(func() {
		defer close(registrationRefreshDone)
		self.runResidentRegistrationRefresh(resident)
	})
	if afterStarted := self.afterResidentWorkersStartedForTest; afterStarted != nil {
		afterStarted(resident)
	}
	self.notifyResidentArrival(resident)

	return true, false, false
}

// residentReplaced reports whether another resident now serves the client: a
// nomination replaced this one, in this process or on another host. The
// client's peer registration is the replacement's then, though it may still
// name this resident: registration happens once per connection, at announce,
// and the replacement re-registers it under its own id only at its first
// heartbeat (refreshResidentRegistration). Removing it here would leave the
// connected client uncounted until that heartbeat, up to ExchangeResidentTtl/4,
// and let one more client past the network's concurrent client limit. Kept,
// the registration counts the client; if the client leaves before the
// replacement's heartbeat, the member ttl converts it to a disconnect, as for
// a drained or moved resident.
func residentReplaced(ctx context.Context, clientId server.Id, residentId server.Id) bool {
	return server.HandleErrorWithReturn(func() bool {
		current := model.GetResidentForClient(ctx, clientId, 0)
		return current != nil && current.ResidentId != residentId
	})
}

// Polls the resident the same as exchange connections: refreshes its
// registration every ExchangeResidentTtl/4 after the last refresh ends, until
// the resident ends or a refresh finds it replaced. The wait is on the
// exchange's timer sweep, so a refresh may come one sweep tick late, against a
// registration ttl four refreshes long (LBALTOPT2.md §8.1). Between two of them
// the resident looks whether its record is there, when another found that the
// registry lost records (resident_registration_recheck.go).
func (self *Exchange) runResidentRegistrationRefresh(resident *Resident) {
	defer resident.Cancel()
	recheck := self.residentRecheck.next()
	refreshTimer := self.timerSweep.NewTimer(self.settings.ExchangeResidentTtl / 4)
	defer refreshTimer.Stop()
	refreshTime := time.Now().Add(self.settings.ExchangeResidentTtl / 4)
	// the timer is set for a look before refreshTime
	looking := false
	for {
		select {
		case <-resident.Done():
			return
		case <-recheck:
			recheck = self.residentRecheck.next()
			delay := self.residentRecheck.delay()
			if !looking && time.Now().Add(delay).Before(refreshTime) {
				looking = true
				refreshTimer.Reset(delay)
			}
			continue
		case <-refreshTimer.C:
		}
		if looking {
			looking = false
			refreshTimer.Reset(time.Until(refreshTime))
			gone, due := self.lookAtResidentRecord(resident, refreshTimer.C)
			if gone {
				return
			}
			if !due {
				continue
			}
		}

		refresh := self.refreshResidentRegistration
		if self.refreshResidentRegistrationForTest != nil {
			refresh = self.refreshResidentRegistrationForTest
		}
		if !refresh(resident) {
			self.recheckAfterResidentRefresh(resident)
			return
		}
		refreshTimer.Reset(self.settings.ExchangeResidentTtl / 4)
		refreshTime = time.Now().Add(self.settings.ExchangeResidentTtl / 4)
	}
}

// Refreshes metadata for one resident. Transport cancellation must not change
// the lifetime of another resident or of the serving exchange.
func (self *Exchange) refreshResidentRegistration(resident *Resident) bool {
	if resident.ctx.Err() != nil {
		return false
	}
	clientId, instanceId, residentId := resident.clientId, resident.instanceId, resident.residentId
	pollResident := func() bool {
		return server.HandleErrorWithReturn(func() bool {
			currentResident := model.GetResidentForClientWithInstance(resident.ctx, clientId, instanceId, self.settings.ExchangeResidentTtl)
			if currentResident == nil {
				return false
			}
			return residentId == currentResident.ResidentId
		})
	}

	if !pollResident() {
		if glog.V(1) {
			glog.Infof("[r]not current %s\n", clientId)
		}
		return false
	}

	// heartbeat the network peer registration on the same poll.
	// Refresh only while the client holds a transport to this
	// resident: a resident can outlive its client's connection
	// (e.g. kept active by inbound forward pings up to
	// `ForwardIdleTimeout`), and without a refresh the registration
	// expires after `ExchangeResidentTtl` and other residents prune
	// it to a disconnect marker, bounding disconnect detection.
	if self.settings.EnableNetworkPeers && resident.peerNetworkId != nil && 0 < resident.TransportCount() {
		// Give optional peer metadata one poll interval of caller time.
		// Keep this context separate from resident and control lifetimes.
		peerCtx, peerCancel := context.WithTimeout(resident.ctx, self.settings.ExchangeResidentTtl/4)
		defer peerCancel()
		server.HandleError(func() {
			if resident.peerCategory == model.NetworkPeerCategoryProxy {
				// AddNetworkProxyPeer doubles as the heartbeat, and is
				// also the initial proxy registration (proxy clients
				// do not pass through ConnectionAnnounce)
				model.AddNetworkProxyPeer(peerCtx, *resident.peerNetworkId, clientId, self.settings.ExchangeResidentTtl)
				return
			}
			if resident.peerCategory == model.NetworkPeerCategoryProvider {
				// a provider install is counted but never a peer; the add
				// doubles as the heartbeat
				model.AddNetworkProviderPeer(peerCtx, *resident.peerNetworkId, clientId, self.settings.ExchangeResidentTtl)
				return
			}
			if resident.peerCategory == model.NetworkPeerCategoryIsolated {
				// an isolated client (ACL group "isolated") is counted but
				// never a peer; the add doubles as the heartbeat
				model.AddNetworkIsolatedPeer(peerCtx, *resident.peerNetworkId, clientId, self.settings.ExchangeResidentTtl)
				return
			}
			if resident.peerCategory == model.NetworkPeerCategorySidecar {
				// a device whose client is a declared no-egress sidecar's is
				// counted but never a peer; the add doubles as the heartbeat
				model.AddNetworkSidecarPeer(peerCtx, *resident.peerNetworkId, clientId, self.settings.ExchangeResidentTtl)
				return
			}
			if resident.peerCategory == model.NetworkPeerCategoryUnlisted {
				// a client of a network whose peers are off is counted but
				// never a peer; the add doubles as the heartbeat
				model.AddNetworkUnlistedPeer(peerCtx, *resident.peerNetworkId, clientId, self.settings.ExchangeResidentTtl)
				return
			}
			if !model.RefreshNetworkPeer(peerCtx, *resident.peerNetworkId, clientId, residentId, self.settings.ExchangeResidentTtl) {
				// the registration was lost (e.g. expired while the
				// client was disconnected, or pruned at an expiry
				// race); re-add with a fresh profile
				// peersEnabled is not re-checked: a resident of this
				// category was created while its network's peers were on
				// only a client still in the default ACL group is re-listed:
				// one that was isolated since is dropped here, and its
				// retired resident record closes this resident on its poll
				if _, topLevel, category, peerProfile, _ := model.GetNetworkPeerProfile(peerCtx, clientId); topLevel && peerProfile != nil && category == model.NetworkPeerCategoryClient {
					model.AddNetworkPeer(peerCtx, *resident.peerNetworkId, peerProfile, residentId, self.settings.ExchangeResidentTtl)
				}
			}
		})
	}
	// heartbeat a sidecar client's entry in its network's connected sidecar
	// set (DESIGN.md 20.8), whatever its category and whether or not peers
	// are on, while it holds a transport, as the peer registration above. An
	// entry lost or lapsed is put back: the set only counts
	if resident.sidecarCountNetworkId != nil && 0 < resident.TransportCount() {
		sidecarCtx, sidecarCancel := context.WithTimeout(resident.ctx, self.settings.ExchangeResidentTtl/4)
		defer sidecarCancel()
		server.HandleError(func() {
			refresh := model.RefreshNetworkSidecarClient(sidecarCtx, *resident.sidecarCountNetworkId, clientId, self.settings.ExchangeResidentTtl, resident.sidecarCountExpiryMs.Load())
			if refresh.Held {
				resident.sidecarCountExpiryMs.Store(refresh.ExpiryMs)
			}
			if refresh.Restored || refresh.Lapsed {
				if glog.V(1) {
					glog.Infof("[r]sidecar client %s entry restored=%t lapsed=%t held=%t\n", clientId, refresh.Restored, refresh.Lapsed, refresh.Held)
				}
			}
		})
	}
	return true
}

// Removes one resident from routing and joins all of its owned transfer work.
func (self *Exchange) closeResidentAndWait(resident *Resident) {
	resident.Close()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if currentResident := self.residents[resident.clientId]; resident == currentResident {
			delete(self.residents, resident.clientId)
			self.notifyResidentChangedLocked(resident.clientId)
		}
		residentClientsGauge.Set(float64(len(self.residents)))
	}()
	if err := resident.CloseAndWait(context.Background()); err != nil {
		glog.Errorf("[r]close wait %s = %s\n", resident.clientId, err)
	}
}

// runs the exchange to expose local nominated residents
// there should be one local exchange per service
func (self *Exchange) Run() {
	// start exchange connection servers
	for _, servicePort := range self.hostToServicePorts {
		port := servicePort
		if !self.startConnectionWorker(func() {
			self.serveExchangeConnection(port)
		}) {
			return
		}
	}

	select {
	case <-self.ctx.Done():
	}
}

func (self *Exchange) serveExchangeConnection(port int) {
	defer self.cancel()

	serverSocket := self.servicePortListeners[port]
	if serverSocket == nil {
		listenIpv4, _, listenPort := server.RequireListenIpPort(port)

		listenConfig := exchangeListenConfig(exchangeKeepAliveConfig(self.settings))

		var err error
		// leave host part empty to listen on all available interfaces
		serverSocket, err = listenConfig.Listen(
			self.ctx,
			"tcp",
			fmt.Sprintf("%s:%d", listenIpv4, listenPort),
		)
		if err != nil {
			return
		}
	}
	defer serverSocket.Close()

	acceptDone := make(chan struct{})
	go server.HandleError(func() {
		defer close(acceptDone)
		defer self.cancel()

		for {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			conn, err := serverSocket.Accept()
			if err != nil {
				return
			}
			if !self.startConnectionWorker(func() {
				self.handleAcceptedExchangeConnection(conn)
			}) {
				conn.Close()
				return
			}
		}
	})

	select {
	case <-self.ctx.Done():
	}
	serverSocket.Close()
	<-acceptDone
}

// Runs one accepted connection after its exchange lifecycle admission.
func (self *Exchange) handleAcceptedExchangeConnection(conn net.Conn) {
	if handleForTest := self.handleExchangeConnectionForTest; handleForTest != nil {
		defer conn.Close()
		handleForTest(conn)
		return
	}
	self.handleExchangeConnection(conn)
}

type exchangeResidentGeneration int

const (
	exchangeResidentGenerationMissing exchangeResidentGeneration = iota
	exchangeResidentGenerationCurrent
	exchangeResidentGenerationChanged
)

// Resolves one requested generation against the only resident generation that
// can currently accept exchange traffic for the client.
func (self *Exchange) matchResidentGeneration(
	clientId server.Id,
	residentId server.Id,
) (*Resident, exchangeResidentGeneration, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.matchResidentGenerationLocked(clientId, residentId)
}

func (self *Exchange) matchResidentGenerationLocked(
	clientId server.Id,
	residentId server.Id,
) (*Resident, exchangeResidentGeneration, <-chan struct{}) {
	resident := self.residents[clientId]
	if resident == nil {
		if self.residentChanges == nil {
			self.residentChanges = map[server.Id]chan struct{}{}
		}
		residentChanged := self.residentChanges[clientId]
		if residentChanged == nil {
			residentChanged = make(chan struct{})
			self.residentChanges[clientId] = residentChanged
		}
		return nil, exchangeResidentGenerationMissing, residentChanged
	}
	if resident.residentId == residentId {
		return resident, exchangeResidentGenerationCurrent, nil
	}
	return resident, exchangeResidentGenerationChanged, nil
}

// The lookup of an accepted handshake: the generation, and whether that
// generation is a nomination in flight here, read under one lock.
func (self *Exchange) matchAcceptedResidentGeneration(
	clientId server.Id,
	residentId server.Id,
) (*Resident, exchangeResidentGeneration, <-chan struct{}, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	resident, generation, residentChanged := self.matchResidentGenerationLocked(clientId, residentId)
	_, nominating := self.residentNominations[residentId]
	return resident, generation, residentChanged, nominating
}

// Marks a generation in flight here, before its reservation is written.
func (self *Exchange) beginResidentNomination(clientId server.Id, residentId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.residentNominations == nil {
		self.residentNominations = map[server.Id]server.Id{}
	}
	self.residentNominations[residentId] = clientId
}

// Ends a generation's flight, published or abandoned, and wakes the client's
// accepted handshakes: one that waits for an abandoned generation is refused
// now instead of at ExchangeResidentWaitTimeout.
func (self *Exchange) endResidentNomination(clientId server.Id, residentId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.residentNominations, residentId)
	self.notifyResidentChangedLocked(clientId)
}

// Wakes every accepted handshake waiting for this client's resident map entry.
// The caller holds stateLock while publishing the corresponding map change.
func (self *Exchange) notifyResidentChangedLocked(clientId server.Id) {
	if residentChanged := self.residentChanges[clientId]; residentChanged != nil {
		close(residentChanged)
		delete(self.residentChanges, clientId)
	}
}

func (self *Exchange) handleExchangeConnection(conn net.Conn) {
	defer conn.Close()

	handleCtx, handleCancel := context.WithCancel(self.ctx)
	defer handleCancel()
	// Cancellation alone cannot interrupt a net.Conn blocked before its header
	// is decoded. Close the accepted socket at the context edge so Exchange
	// shutdown joins pre-header owners immediately instead of waiting for the
	// independent header deadline.
	stopContextClose := context.AfterFunc(handleCtx, func() {
		_ = conn.Close()
	})
	defer stopContextClose()

	// best effort, as the keepalive is, and only on a system TCP socket
	connect.TcpSocketBufferSettings{UnsentByteCount: self.settings.AcceptUnsentSocketByteCount}.Apply(conn)
	if tcpConn, ok := conn.(*net.TCPConn); ok && 0 < self.settings.AcceptSendSocketByteCount {
		tcpConn.SetWriteBuffer(int(min(self.settings.AcceptSendSocketByteCount, math.MaxInt32)))
	}
	receiveBuffer := NewReceiveOnlyExchangeBuffer(self.settings)

	header, err := receiveBuffer.ReadHeader(handleCtx, conn)
	if err != nil {
		return
	}

	self.registerExchangeConnection(header.ClientId)
	defer self.unregisterExchangeConnection(header.ClientId)

	c := func() *Resident {
		endTime := time.Now().Add(self.settings.ExchangeResidentWaitTimeout)
		for {
			resident, generation, residentChanged, nominating := self.matchAcceptedResidentGeneration(
				header.ClientId,
				header.ResidentId,
			)
			switch generation {
			case exchangeResidentGenerationCurrent:
				return resident
			case exchangeResidentGenerationChanged:
				// The model can briefly advertise a replacement before the local
				// resident map installs it. Rejecting either a stale or an early
				// generation makes the caller refresh after its bounded reconnect
				// delay. Waiting here is unsafe: a stale generation can never
				// become current again, so it otherwise occupies the socket until
				// the full header deadline and blocks forward recovery behind it.
				glog.V(1).Infof(
					"[ecr]resident generation changed client=%s requested=%s current=%s\n",
					header.ClientId,
					header.ResidentId,
					resident.residentId,
				)
				return nil
			case exchangeResidentGenerationMissing:
				// A draining exchange nominates no resident, so none can arrive.
				// Refusing at once lets the dialer re-read the resident record
				// instead of holding this socket through the drain. Drain wakes
				// the handshakes already waiting so they reach this check.
				if self.refusesMissingResidents() {
					drainRefusalsCounter.WithLabelValues(drainRefusalCarrierExchange).Inc()
					return nil
				}
				// Only a nomination in flight here installs a generation (the
				// model advertises it before the local map has it). Any other
				// missing generation never arrives: its nomination was
				// abandoned, its resident retired ahead of its record, or a
				// previous process wrote it. Waiting for it would hold the
				// dialer, often the client's only transport, for
				// ExchangeResidentWaitTimeout before it nominates afresh.
				if !nominating {
					if glog.V(1) {
						glog.Infof(
							"[ecr]resident generation not in flight client=%s requested=%s\n",
							header.ClientId,
							header.ResidentId,
						)
					}
					return nil
				}
				if afterMissing := self.afterResidentMissingForTest; afterMissing != nil {
					afterMissing()
				}
			}

			if glog.V(1) {
				glog.Infof("[ecr]wait for resident %s/%s\n", header.ClientId, header.ResidentId)
			}

			timeout := endTime.Sub(time.Now())
			if timeout <= 0 {
				return nil
			}
			timeout = min(timeout, self.settings.ExchangeResidentPollTimeout)
			pollTimer := time.NewTimer(timeout)
			select {
			case <-handleCtx.Done():
				pollTimer.Stop()
				return nil
			case <-residentChanged:
			case <-pollTimer.C:
			}
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
		}
	}
	var resident *Resident
	if glog.V(2) {
		// use shallow log to avoid unsafe memory reads on print
		resident = server.TraceWithReturnShallowLog(
			fmt.Sprintf("[ecr]wait for resident %s/%s", header.ClientId, header.ResidentId),
			c,
		)
	} else {
		resident = c()
	}

	if resident == nil {
		glog.V(1).Infof("[ecr]no resident\n")
		return
	}

	if resident.IsDone() {
		if glog.V(1) {
			glog.Infof("[ecr]resident done %s/%s\n", header.ClientId, header.ResidentId)
		}
		return
	}

	// echo back the header
	if err := receiveBuffer.WriteHeader(handleCtx, conn, header); err != nil {
		if glog.V(1) {
			glog.Infof("[ecr]write header %s/%s error = %s\n", header.ClientId, header.ResidentId, err)
		}
		return
	}
	activeConnectionGauge := exchangeActiveConnectionsGauge.WithLabelValues("inbound", exchangeOpMetricLabel(header.Op))
	activeConnectionGauge.Inc()
	defer activeConnectionGauge.Dec()

	go server.HandleError(func() {
		defer handleCancel()
		select {
		case <-handleCtx.Done():
		case <-resident.Done():
		}
	})

	runTransport := func(send *messageQueue, receive *messageQueue, removeTransport func()) {
		var workers sync.WaitGroup
		// startWorker joins socket ownership before queue drainage.
		startWorker := func(run func()) {
			workers.Add(1)
			go server.HandleError(func() {
				defer workers.Done()
				run()
			}, handleCancel)
		}

		startWorker(func() {
			defer handleCancel()

			sendBuffer := NewDefaultExchangeBuffer(self.settings)
			sendBuffer.setIOOp(header.Op)
			// a client that stands still holds the edge's reader back, and
			// must not cost it this connection before its own
			sendBuffer.writeTimeout = self.settings.clientStallTimeout()
			pinger := newExchangePinger(self.settings)
			defer pinger.stop()
			// grown by append to the largest batch the link writes: the
			// gather's condition bounds it, so a sparse link keeps a few
			// slots, not ExchangeWriteBatchCount (6 KiB) from its first write
			var batch [][]byte
			// gather pending messages into `batch` without blocking, bounded by
			// the write batch limits, and write them with a single writev.
			// returns false to end the send loop (closed queue or write error).
			writeBatch := func(message []byte, ok bool) bool {
				if !ok {
					return false
				}
				resident.UpdateActivity()
				// the gather takes ready messages under one lock of the queue
				var drained bool
				batch, _, drained = send.tryReceiveBatch(
					append(batch[:0], message),
					ByteCount(len(message)),
					self.settings.ExchangeWriteBatchCount,
					self.settings.ExchangeWriteBatchByteCount,
					nil,
				)
				open := !drained
				var trace []h1RelayLineageSpan
				if h1RelayLineageTraceEnabled {
					trace = beginH1RelayLineageBatch("exchange_client_write_begin", header.ClientId, header.ResidentId, batch)
				}
				err := sendBuffer.WriteMessages(conn, batch)
				if h1RelayLineageTraceEnabled {
					endH1RelayLineageBatch(trace, "exchange_client_write_end", err == nil)
				}
				// WriteMessages releases pool ownership. Drop the writer's stale
				// slice references too, so idle or smaller later batches cannot
				// keep completed payload backing arrays reachable.
				clear(batch)
				batch = batch[:0]
				if err != nil {
					return false
				}
				pinger.wrote()
				if glog.V(1) {
					glog.Infof("[ecrs] %s/%s\n", resident.clientId, resident.residentId)
				}
				return open
			}
			for {
				// fast path without waiting on the ping timer
				select {
				case <-handleCtx.Done():
					return
				default:
				}
				if message, result := send.tryReceive(); result != messageQueueEmpty {
					if !writeBatch(message, result == messageQueueReceived) {
						return
					}
					continue
				}

				select {
				case <-handleCtx.Done():
					return
				case message, ok := <-send.head():
					send.received()
					if !writeBatch(message, ok) {
						return
					}
				case <-pinger.timer.C:
					if !pinger.fired() {
						continue
					}
					// send a ping
					if err := sendBuffer.WriteMessage(conn, make([]byte, 0)); err != nil {
						return
					}
					pinger.pinged()
				}
			}
		})

		startWorker(func() {
			defer func() {
				handleCancel()
				receive.close()
			}()

			// Messages from the transport are received by the resident; messages
			// not destined for ControlId are handled by its forward callback.
			for {
				message, err := receiveBuffer.ReadMessage(conn)
				if err != nil {
					return
				}
				if len(message) == 0 {
					// just a ping
					resident.UpdateActivity()
					connect.MessagePoolReturn(message)
					continue
				}

				if glog.V(2) {
					glog.Infof("[ecrr] %s/%s waiting\n", resident.clientId, resident.residentId)
				}

				messageByteCount := len(message)
				var trace h1RelayLineageSpan
				if h1RelayLineageTraceEnabled {
					trace = beginH1RelayLineage("exchange_transport_read", header.ClientId, header.ResidentId, message, receive.len(), receive.capacity())
				}
				sendResult := sendPooledReceive(
					handleCtx.Done(),
					nil,
					receive,
					message,
					connect.CarrierReliabilityReliable,
				)
				if h1RelayLineageTraceEnabled {
					trace.end("exchange_transport_admit", sendResult == pooledMessageSendDelivered, receive.len(), receive.capacity())
				}
				switch sendResult {
				case pooledMessageSendDelivered:
					resident.UpdateActivity()
					if glog.V(2) {
						glog.Infof("[ecrr] %s/%s\n", resident.clientId, resident.residentId)
					}
				case pooledMessageSendDone:
					return
				case pooledMessageSendDropped:
					recordReceiveQueueDrop(
						receiveQueueBoundaryExchangeAcceptTransport,
						messageByteCount,
					)
					return
				}
			}
		})

		select {
		case <-handleCtx.Done():
			glog.V(1).Infof("[ecr]handle done\n")
		}

		// Stop route admission before stopping the socket workers. Closing the
		// connection then releases any worker blocked in a read or write. Once
		// both producers have exited, every queued pooled message has one owner
		// here and can be returned.
		closeExchangeTransportQueues(
			removeTransport,
			func() {
				handleCancel()
				conn.Close()
			},
			&workers,
			send,
			receive,
		)
	}

	runForward := func(forward *messageQueue, closeForward func()) {
		// messages from the forward are to be forwarded by the resident
		// the only route a resident has is to its client_id
		// a forward is a send where the source id does not match the client

		var workers sync.WaitGroup
		// startWorker joins the ping and socket-reader lifecycles.
		startWorker := func(run func()) {
			workers.Add(1)
			go server.HandleError(func() {
				defer workers.Done()
				run()
			}, handleCancel)
		}

		startWorker(func() {
			defer handleCancel()

			sendBuffer := NewDefaultExchangeBuffer(self.settings)
			sendBuffer.setIOOp(header.Op)
			// this side of a forward sends only pings, so it is always idle:
			// one reused timer paces them, an interval after each ping
			pingTimer := time.NewTimer(self.settings.ExchangePingTimeout)
			defer pingTimer.Stop()
			for {
				select {
				case <-handleCtx.Done():
					return
				case <-pingTimer.C:
					// send a ping
					if err := sendBuffer.WriteMessage(conn, make([]byte, 0)); err != nil {
						return
					}
					pingTimer.Reset(self.settings.ExchangePingTimeout)
				}
			}
		})

		startWorker(func() {
			defer func() {
				handleCancel()
				forward.close()
			}()

			for {
				message, err := receiveBuffer.ReadMessage(conn)
				if err != nil {
					return
				}
				if len(message) == 0 {
					// just a ping
					resident.UpdateActivity()
					connect.MessagePoolReturn(message)
					continue
				}

				messageByteCount := len(message)
				var trace h1RelayLineageSpan
				if h1RelayLineageTraceEnabled {
					trace = beginH1RelayLineage("exchange_forward_read", header.ClientId, header.ResidentId, message, forward.len(), forward.capacity())
				}
				sendResult := sendPooledReceive(
					handleCtx.Done(),
					nil,
					forward,
					message,
					connect.CarrierReliabilityReliable,
				)
				if h1RelayLineageTraceEnabled {
					trace.end("exchange_forward_admit", sendResult == pooledMessageSendDelivered, forward.len(), forward.capacity())
				}
				switch sendResult {
				case pooledMessageSendDelivered:
					resident.UpdateActivity()
					if glog.V(2) {
						glog.Infof("[ecrf]forward %s/%s", resident.clientId, resident.residentId)
					}
				case pooledMessageSendDone:
					return
				case pooledMessageSendDropped:
					recordReceiveQueueDrop(
						receiveQueueBoundaryExchangeAcceptForward,
						messageByteCount,
					)
					return
				}
			}
		})

		select {
		case <-handleCtx.Done():
			glog.V(1).Infof("[ecrf]handle done\n")
		}

		// The socket reader is the only producer. Stop it before canceling and
		// joining the resident consumer, so closeForward can deterministically
		// return every message the consumer did not accept.
		handleCancel()
		conn.Close()
		workers.Wait()
		closeForward()
		returnQueuedPooledMessages(forward)
	}

	switch header.Op {
	case ExchangeOpTransport:
		send, receive, closeTransport, err := resident.addTransportWithEdge(
			header.transferCarrierProperties(),
			header.transportEdge(),
		)
		if err == nil {
			runTransport(send, receive, closeTransport)
		} else {
			glog.Infof("[ecr]transport connect err = %s", err)
		}

	case ExchangeOpForward:
		forward, closeForward, err := resident.AddForward()
		if err == nil {
			runForward(forward, closeForward)
		} else {
			glog.Infof("[ecr]forward connect err = %s", err)
		}
	}
}

func (self *Exchange) registerConnection(clientId server.Id, connectionId server.Id, handleCancel context.CancelFunc) {
	self.registerConnectionWithMovedClose(clientId, connectionId, handleCancel, nil)
}

// Registers one client transport on this process. closeMoved closes it with
// the moved close at a compulsory move's deadline; nil cancels it instead.
// Neither may block.
func (self *Exchange) registerConnectionWithMovedClose(
	clientId server.Id,
	connectionId server.Id,
	handleCancel context.CancelFunc,
	closeMoved func(),
) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	handleCancels, ok := self.connections[clientId]
	if !ok {
		handleCancels = map[server.Id]context.CancelFunc{}
		self.connections[clientId] = handleCancels
	}
	handleCancels[connectionId] = handleCancel
	if closeMoved != nil {
		if self.connectionMovedCloses == nil {
			self.connectionMovedCloses = map[server.Id]func(){}
		}
		self.connectionMovedCloses[connectionId] = closeMoved
	}
}

func (self *Exchange) unregisterConnection(clientId server.Id, connectionId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	handleCancels, ok := self.connections[clientId]
	if ok {
		delete(handleCancels, connectionId)
		if len(handleCancels) == 0 {
			delete(self.connections, clientId)
		}
	}
	delete(self.connectionMovedCloses, connectionId)
	delete(self.connectionAuthorizationCloses, connectionId)
	delete(self.removedConnections, connectionId)
}

// Counts one accepted inbound exchange connection of the client.
func (self *Exchange) registerExchangeConnection(clientId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.exchangeConnectionCounts == nil {
		self.exchangeConnectionCounts = map[server.Id]int{}
	}
	self.exchangeConnectionCounts[clientId] += 1
}

func (self *Exchange) unregisterExchangeConnection(clientId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	count := self.exchangeConnectionCounts[clientId] - 1
	if 0 < count {
		self.exchangeConnectionCounts[clientId] = count
		return
	}
	delete(self.exchangeConnectionCounts, clientId)
	// matchResidentGeneration only creates a change channel for an accepted
	// exchange connection. Once the last one is gone, no waiter remains and an
	// unchanged missing client must not retain map state.
	delete(self.residentChanges, clientId)
}

// Whether an accepted exchange handshake for a missing resident is refused
// instead of waiting: a draining exchange with coordination nominates no
// resident (see nominateLocalResident).
func (self *Exchange) refusesMissingResidents() bool {
	return self.settings.EnableDrainCoordination && self.draining.Load()
}

// Wakes every accepted exchange handshake that waits for a missing resident,
// so each rechecks against the draining gate.
func (self *Exchange) wakeResidentWaiters() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	for clientId := range self.residentChanges {
		self.notifyResidentChangedLocked(clientId)
	}
}

// markClientDrained writes a drain excuse exactly once per client, including
// the split-state case where the client has a local transport connection but
// its Resident is hosted on another exchange. A zero resident id records that
// there was no local resident at the time of the drain.
func (self *Exchange) markClientDrained(clientId server.Id, residentId server.Id) {
	self.stateLock.Lock()
	if _, ok := self.drainedClients[clientId]; ok {
		self.stateLock.Unlock()
		return
	}
	self.drainedClients[clientId] = struct{}{}
	self.stateLock.Unlock()

	if self.settings.EnableDrainExcuse {
		ttl := self.settings.DrainExcuseTtl
		if drainTtl := time.Duration(self.drainExcuseTtl.Load()); 0 < drainTtl {
			ttl = drainTtl
		}
		if write := self.settings.drainExcuseWriteForTest; write != nil {
			write(clientId, residentId, ttl)
		} else {
			model.SetDrainExcuse(
				self.ctx,
				clientId,
				residentId,
				ttl,
			)
		}
		drainExcusesWrittenCounter.Inc()
	}
}

// Publishes the most migrations a second this process's drain schedules
// (drainMigrationsPerSecondGauge), or 0 when it keeps no pace: without
// DrainMigratePerSecond, or without the migrate broadcast
// (EnableDrainCoordination), whose drain closes its clients instead.
func (self *Exchange) publishDrainPace() {
	perSecond := 0
	if self.settings.EnableDrainCoordination {
		perSecond = max(self.settings.DrainMigratePerSecond, 0)
	}
	drainMigrationsPerSecondGauge.Set(float64(perSecond))
}

// The pace of a drain of residentCount residents: the window its migrate times
// are spread over, the longest that window may grow to while the drain pauses
// on the fleet's pool acquire wait, and the ttl of its excuse markers.
//
// The window is DrainMigrateWindow, or as long as DrainMigratePerSecond needs
// for the residents, so a large process's clients reconnect at a bounded rate
// rather than all within a fixed window. Each reconnect lands its admission
// and contracts on the database. On 2026-12-15 a block of about 65k clients
// migrating within two minutes held the api's p95 at 5 s for about three
// minutes. On 2026-12-21 the window was still capped at 4 min 30 s, under the
// clients' five-minute cap on a scheduled migration, so a block of 146k
// clients (22-34k a process, about 90 a second each) did the same for about
// six minutes. The clients' cap now bounds only how far ahead of its migrate
// time a frame is sent (DrainMigrateMaxScheduleDelay,
// broadcastResidentMigrates), not the window.
//
// The window ends before the drain's own deadline (DrainAllTimeout, which
// warp's graceful stop matches) leaves room for the last drain move's
// deadline and the straggler sweep: past that a process too large for the
// pace migrates faster rather than drain past its deadline.
//
// While the fleet's pool acquire wait is high the broadcast pauses, and the
// window grows by the pause (DrainDbWaitPauseThreshold), by at most
// DrainDbWaitMaxPause and never past that same bound.
//
// The excuses are written before the broadcast, so they must outlive the
// drain's last eviction by the redial, the announce and the first sync
// (DrainExcuseRedialTimeout); otherwise a client migrated late in a long
// window, or swept at the end, reconnects unexcused. The last eviction comes
// after the longest migrate window, the last drain move's deadline
// (MoveCompulsoryTimeout past its migrate time) and the straggler sweep.
func (self *Exchange) drainPacingFor(residentCount int) (migrateWindow time.Duration, latestWindow time.Duration, excuseTtl time.Duration) {
	migrateWindow = self.settings.DrainMigrateWindow
	maxWindow := self.settings.DrainAllTimeout - max(self.settings.MoveCompulsoryTimeout, 0) - self.settings.DrainStragglerSweepTimeout
	if perSecond := self.settings.DrainMigratePerSecond; 0 < perSecond && 0 < residentCount {
		paced := time.Duration(residentCount) * time.Second / time.Duration(perSecond)
		if migrateWindow < paced {
			migrateWindow = max(min(paced, maxWindow), self.settings.DrainMigrateWindow)
		}
	}
	latestWindow = migrateWindow
	if self.drainDbWaitEnabled() {
		latestWindow = max(migrateWindow, min(migrateWindow+max(self.settings.DrainDbWaitMaxPause, 0), maxWindow))
	}
	lastEviction := latestWindow + max(self.settings.MoveCompulsoryTimeout, 0) + self.settings.DrainStragglerSweepTimeout
	excuseTtl = max(
		self.settings.DrainExcuseTtl,
		lastEviction+self.settings.DrainExcuseRedialTimeout,
	)
	return
}

// Marks and excuses every client a drain starts with, before the broadcast,
// with excuses that outlive the drain's own pace (drainPacingFor): its
// longest migrate window, which broadcastResidentMigrates sets for the same
// residents, and its straggler sweep.
func (self *Exchange) markDrainStart(residents []*Resident, connectionOnlyClientIds []server.Id) {
	_, _, excuseTtl := self.drainPacingFor(len(residents))
	self.drainExcuseTtl.Store(int64(excuseTtl))
	for _, resident := range residents {
		self.markDrained(resident)
	}
	for _, clientId := range connectionOnlyClientIds {
		self.markClientDrained(clientId, server.Id{})
	}
}

// markDrained marks the resident's teardown as drain-caused and writes its
// excuse marker, exactly once per client (CONNECTDRAIN2.md §3.1, §3.2).
func (self *Exchange) markDrained(resident *Resident) {
	resident.drained.Store(true)
	self.markClientDrained(resident.clientId, resident.residentId)
}

// sendResidentMigrate asks the resident's client to establish a replacement
// transport (make-before-break) and redial at `migrateTime`
// (CONNECTDRAIN2.md §3.3). Returns false when the migrate frame was not sent.
// An older client ignores the unknown message type and falls back to the
// eviction plus excuse path.
func (self *Exchange) sendResidentMigrate(
	resident *Resident,
	migrateTime time.Time,
	timeout time.Duration,
) bool {
	frame, err := connect.ToFrame(&protocol.ResidentMigrate{
		MigrateTime: uint64(migrateTime.UnixMilli()),
	}, connect.DefaultProtocolVersion)
	if err != nil {
		return false
	}
	if resident.client.SendWithTimeout(
		frame,
		connect.Id(resident.clientId),
		nil,
		timeout,
	) {
		return true
	}
	// an unsent frame still belongs to the caller
	connect.MessagePoolReturn(frame.MessageBytes)
	return false
}

// broadcastResidentMigrates sends one migrate (or move) per resident, paced
// across the drain's migrate window (drainPacingFor: `DrainMigrateWindow`, or
// as long as `DrainMigratePerSecond` needs for the residents).
//
// The residents take the window's slots in a random order, one slot each of
// window/residents, with the migrate time jittered within its slot. So no
// stretch of the window holds more migrate times than the pace allows, plus
// one, however many residents the process holds. A client waits at most five
// minutes for a scheduled migration and then migrates (connect
// MigrateMaxScheduleDelay), so a frame is sent no earlier than
// `DrainMigrateMaxScheduleDelay` before its migrate time: the first frames go
// out at once, the rest as their migrate times approach, and a long window
// streams its frames at the drain's pace.
//
// Back-pressure: before each frame the drain reads the fleet's Postgres pool
// acquire wait (DrainDbWaitPauseThreshold, at most every
// DrainDbWaitReadInterval). While it is above the threshold the drain sends no
// frame, and when it falls every migrate time still to send moves later by
// the pause, so the frames resume at the drain's pace with no catch-up. The
// pauses add at most DrainDbWaitMaxPause to the window and never take it past
// the drain's own bound (drainPacingFor); once they would, the drain goes on
// at its pace whatever the wait. Frames already sent keep their migrate
// times, so a pause holds back the reconnects from
// DrainMigrateMaxScheduleDelay after it starts.
//
// Bounded fanout and a per-frame budget (`DrainMigrateBroadcastTimeout` past
// the frame's send time) prevent a large number of wedged send queues from
// delaying later frames; a resident whose frame cannot be attempted inside its
// budget falls through to the straggler sweep. send reports whether the client
// was sent a frame; it runs on the fanout's goroutines. Returns when every
// frame was attempted or given up, or the exchange ends: the attempted count,
// the clients sent a frame, and the end of the migrate window, the pauses
// included (bounded by the drain deadline).
func (self *Exchange) broadcastResidentMigrates(
	residents []*Resident,
	drainEndTime time.Time,
	send func(resident *Resident, migrateTime time.Time, sendTimeout time.Duration) bool,
) (int, map[server.Id]struct{}, time.Time) {
	startTime := time.Now()
	migrateWindow, latestWindow, _ := self.drainPacingFor(len(residents))
	migrateEndTime := startTime.Add(migrateWindow)
	if drainEndTime.Before(migrateEndTime) {
		migrateEndTime = drainEndTime
	}
	// the latest the window may end after its pauses
	latestEndTime := startTime.Add(latestWindow)
	if drainEndTime.Before(latestEndTime) {
		latestEndTime = drainEndTime
	}
	sentClientIds := map[server.Id]struct{}{}
	if len(residents) == 0 || !startTime.Before(migrateEndTime) {
		return 0, sentClientIds, migrateEndTime
	}

	// the fleet's pool acquire wait; nil when the drain does not pause
	dbWait := self.newDrainDbWaitReader()
	if dbWait != nil {
		glog.Infof(
			"[c]drain migrate pace: %d residents over %s, each frame at most %s ahead; pauses up to %s in all while the fleet's pool acquire wait is above %s\n",
			len(residents),
			migrateEndTime.Sub(startTime),
			self.settings.DrainMigrateMaxScheduleDelay,
			latestEndTime.Sub(migrateEndTime),
			self.settings.DrainDbWaitPauseThreshold,
		)
	} else {
		glog.Infof(
			"[c]drain migrate pace: %d residents over %s, each frame at most %s ahead\n",
			len(residents),
			migrateEndTime.Sub(startTime),
			self.settings.DrainMigrateMaxScheduleDelay,
		)
	}

	// the order the residents take the window's slots
	residents = slices.Clone(residents)
	rand.Shuffle(len(residents), func(i int, j int) {
		residents[i], residents[j] = residents[j], residents[i]
	})
	slotDuration := migrateEndTime.Sub(startTime) / time.Duration(len(residents))
	maxScheduleDelay := max(self.settings.DrainMigrateMaxScheduleDelay, 0)

	fanout := self.settings.DrainMigrateFanout
	if fanout < 1 {
		fanout = 1
	}
	if len(residents) < fanout {
		fanout = len(residents)
	}

	type migrateJob struct {
		resident    *Resident
		migrateTime time.Time
		// the frame is given up when it cannot be attempted by then
		sendEndTime time.Time
	}
	type migrateResult struct {
		clientId server.Id
		sent     bool
	}
	jobs := make(chan migrateJob)
	results := make(chan migrateResult, len(residents))
	var workers sync.WaitGroup
	for range fanout {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range jobs {
				remaining := time.Until(job.sendEndTime)
				if remaining <= 0 {
					results <- migrateResult{clientId: job.resident.clientId}
					continue
				}
				sendTimeout := min(self.settings.DrainMigrateSendTimeout, remaining)
				results <- migrateResult{
					clientId: job.resident.clientId,
					sent:     send(job.resident, job.migrateTime, sendTimeout),
				}
			}
		}()
	}

	// Pauses the broadcast while the fleet's pool acquire wait reads high, for
	// at most pauseLimit. Returns how long it paused, and false when the
	// exchange ended.
	pause := func(pauseLimit time.Duration, sentCount int) (time.Duration, bool) {
		pauseStartTime := time.Now()
		wait, _ := dbWait.high(false)
		glog.Infof(
			"[c]drain migrate paused after %d of %d frames: the fleet's pool acquire wait %s is above %s (at most %s more)\n",
			sentCount,
			len(residents),
			wait,
			self.settings.DrainDbWaitPauseThreshold,
			pauseLimit,
		)
		for {
			remaining := pauseLimit - time.Since(pauseStartTime)
			if remaining <= 0 {
				glog.Infof(
					"[c]drain migrate resumes at its pace after %s: the pauses reached the drain's bound, and the fleet's pool acquire wait is still %s\n",
					pauseLimit,
					wait,
				)
				return pauseLimit, true
			}
			select {
			case <-self.ctx.Done():
				return min(time.Since(pauseStartTime), pauseLimit), false
			case <-time.After(min(self.settings.DrainDbWaitReadInterval, remaining)):
			}
			var high bool
			wait, high = dbWait.high(true)
			if !high {
				paused := min(time.Since(pauseStartTime), pauseLimit)
				glog.Infof(
					"[c]drain migrate resumed after %s: the fleet's pool acquire wait is %s\n",
					paused,
					wait,
				)
				return paused, true
			}
		}
	}

	// how much later than first planned the migrate times still to send come,
	// from the pauses so far
	pausedDuration := time.Duration(0)
	// no frame is sent before this: the window's start, then the end of the
	// latest pause. A frame due earlier goes out at once, within its budget
	// from then: frames due during a pause move later by it, but those the
	// window's start sent at once would otherwise read as long overdue
	sendFloorTime := startTime
	attemptedCount := 0
sendLoop:
	for i, resident := range residents {
		// the resident's migrate time from the window's start, before pauses
		offset := time.Duration(i) * slotDuration
		if 0 < slotDuration {
			offset += time.Duration(rand.Int64N(int64(slotDuration)))
		}
		var migrateTime time.Time
		var sendTime time.Time
		for {
			migrateTime = startTime.Add(pausedDuration + offset)
			sendTime = migrateTime.Add(-maxScheduleDelay)
			if sendTime.Before(sendFloorTime) {
				sendTime = sendFloorTime
			}
			if wait := time.Until(sendTime); 0 < wait {
				select {
				case <-self.ctx.Done():
					break sendLoop
				case <-time.After(wait):
				}
			}
			// how much longer the window may still grow
			pauseLimit := latestEndTime.Sub(migrateEndTime)
			if dbWait == nil || pauseLimit <= 0 {
				break
			}
			if _, high := dbWait.high(false); !high {
				break
			}
			paused, ok := pause(pauseLimit, i)
			// this frame and the rest move later by the pause
			pausedDuration += paused
			migrateEndTime = migrateEndTime.Add(paused)
			sendFloorTime = time.Now()
			if !ok {
				break sendLoop
			}
		}
		sendEndTime := sendTime.Add(self.settings.DrainMigrateBroadcastTimeout)
		if migrateEndTime.Before(sendEndTime) {
			sendEndTime = migrateEndTime
		}
		if !time.Now().Before(sendEndTime) {
			// no budget left for this frame
			continue
		}
		select {
		case jobs <- migrateJob{
			resident:    resident,
			migrateTime: migrateTime,
			sendEndTime: sendEndTime,
		}:
			attemptedCount += 1
		case <-self.ctx.Done():
			break sendLoop
		case <-time.After(time.Until(sendEndTime)):
			// the fanout is wedged past this frame's budget
		}
	}
	close(jobs)
	workers.Wait()
	close(results)

	for result := range results {
		if result.sent {
			sentClientIds[result.clientId] = struct{}{}
		}
	}
	return attemptedCount, sentClientIds, migrateEndTime
}

// Counts the drain's residents still on this process: a local resident or a
// client transport. Takes the state lock.
func (self *Exchange) drainResidentsRemainingCount(residents []*Resident) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	n := 0
	for _, resident := range residents {
		if self.residents[resident.clientId] != nil || 0 < len(self.connections[resident.clientId]) {
			n += 1
		}
	}
	return n
}

// migrateResidents broadcasts migrate frames (broadcastResidentMigrates) and
// waits for the clients to move themselves: a migrated client closes its old
// transport once its replacement is up, so the wait watches the transports on
// this process of the clients that actually received a migrate frame. The
// broadcast streams its frames over a long window, so the wait runs beside it.
// Returns once the broadcast ended and those transports are gone or the
// migrate window (bounded by the drain deadline) elapsed; whatever remains
// falls to the straggler sweep.
func (self *Exchange) migrateResidents(residents []*Resident, drainEndTime time.Time) {
	var sentLock sync.Mutex
	// append only: the entries up to a snapshot's length stay as they are
	sentResidents := []*Resident{}
	var attemptedCount int
	var migrateEndTime time.Time
	broadcastDone := make(chan struct{})
	go server.HandleError(func() {
		defer close(broadcastDone)
		attemptedCount, _, migrateEndTime = self.broadcastResidentMigrates(
			residents,
			drainEndTime,
			func(resident *Resident, migrateTime time.Time, sendTimeout time.Duration) bool {
				sent := self.sendResidentMigrate(resident, migrateTime, sendTimeout)
				if sent {
					sentLock.Lock()
					defer sentLock.Unlock()
					sentResidents = append(sentResidents, resident)
				}
				return sent
			},
		)
	})
	sentSnapshot := func() []*Resident {
		sentLock.Lock()
		defer sentLock.Unlock()
		return sentResidents[:len(sentResidents):len(sentResidents)]
	}

	broadcasting := true
	for {
		if broadcasting {
			select {
			case <-broadcastDone:
				broadcasting = false
				sentCount := len(sentSnapshot())
				if sentCount == 0 {
					return
				}
				glog.Infof(
					"[c]drain migrate broadcast to %d residents (%d/%d attempted)\n",
					sentCount,
					attemptedCount,
					len(residents),
				)
			default:
			}
		}
		if !broadcasting && migrateEndTime.Before(time.Now()) {
			return
		}
		drainResidentsRemainingGauge.Set(float64(self.drainResidentsRemainingCount(residents)))
		if !broadcasting {
			sent := sentSnapshot()
			sentRemainingCount := func() int {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				n := 0
				for _, resident := range sent {
					if 0 < len(self.connections[resident.clientId]) {
						n += 1
					}
				}
				return n
			}()
			if sentRemainingCount == 0 {
				return
			}
		}
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}

func (self *Exchange) drainClientCountLocked() int {
	clientIds := make(map[server.Id]struct{}, len(self.connections)+len(self.residents))
	for clientId := range self.connections {
		clientIds[clientId] = struct{}{}
	}
	for clientId := range self.residents {
		clientIds[clientId] = struct{}{}
	}
	return len(clientIds)
}

// Drain sheds this exchange's residents for shutdown (CONNECTDRAIN2.md):
//  1. flip the admission gate, so evicted clients redial to a sibling service
//     instead of bouncing on this one. With coordination on, every carrier
//     refuses new client transports (H1 503s, QUIC closes) and an inbound
//     exchange handshake for a resident that is not here is refused at once
//  2. mark and excuse every current resident up front, so the reconnect is
//     excused no matter when the client redials
//  3. send migrate frames with migrate times paced over a window long enough
//     for the residents at `DrainMigratePerSecond`, at least
//     `DrainMigrateWindow` and inside the drain's deadline (drainPacingFor),
//     each frame no more than `DrainMigrateMaxScheduleDelay` ahead of its
//     migrate time, and wait for clients to move themselves
//     (make-before-break, when coordination is on).
//     With drain moves on (EnableMove, EnableDrainMoves and the move control)
//     the frames are compulsory moves to this host with intents, and the wait
//     enforces each move's deadline (MOVE.md §5.6)
//  4. evict the stragglers, paced to finish within
//     `DrainStragglerSweepTimeout`
//
// Convergence counts the client transports on this process and the local
// residents. Inbound exchange connections are not counted: each routes into a
// local resident and ends with it, so routing keeps working until each
// resident leaves or is swept (MOVE.md §2.3).
//
// The whole drain is bounded by `DrainAllTimeout`.
func (self *Exchange) Drain() {
	self.drainFor(self.settings.DrainAllTimeout)
}

// Uses the caller's shutdown budget for migrations and the straggler sweep.
func (self *Exchange) drainFor(timeout time.Duration) {
	self.draining.Store(true)
	if self.settings.EnableDrainCoordination {
		self.wakeResidentWaiters()
	}
	drainEndTime := time.Now().Add(timeout)

	residents, connectionOnlyClientIds := func() ([]*Resident, []server.Id) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		residents := slices.Collect(maps.Values(self.residents))
		connectionOnlyClientIds := make([]server.Id, 0)
		for clientId := range self.connections {
			if self.residents[clientId] == nil {
				connectionOnlyClientIds = append(connectionOnlyClientIds, clientId)
			}
		}
		return residents, connectionOnlyClientIds
	}()
	self.markDrainStart(residents, connectionOnlyClientIds)

	if self.settings.EnableDrainCoordination {
		if self.drainMovesEnabled() {
			// compulsory moves to this host with intents, so a migrated client
			// takes over at a sibling as soon as it arrives (MOVE.md §5.6, D13)
			self.moveResidentsForDrain(residents, drainEndTime)
		} else {
			self.migrateResidents(residents, drainEndTime)
		}
	}

	// straggler sweep: evict whatever remains, adapting the pace so the sweep
	// finishes within the sweep budget (never slower than `DrainOneTimeout`
	// per resident)
	sweepEndTime := time.Now().Add(self.settings.DrainStragglerSweepTimeout)
	if drainEndTime.Before(sweepEndTime) {
		sweepEndTime = drainEndTime
	}
	for i := 0; ; i += 1 {
		select {
		case <-self.ctx.Done():
			return
		default:
		}
		if drainEndTime.Before(time.Now()) {
			remainingCount := func() int {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				return self.drainClientCountLocked()
			}()
			drainResidentsRemainingGauge.Set(float64(remainingCount))
			glog.Infof("[c]drain deadline with at least %d remaining\n", remainingCount)
			break
		}
		clientId, resident, handleCancels, remainingCount, ok := func() (server.Id, *Resident, []context.CancelFunc, int, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()

			n := self.drainClientCountLocked()

			// active connections with potential residents
			for clientId, handleCancels := range self.connections {
				resident := self.residents[clientId]
				return clientId, resident, slices.Collect(maps.Values(handleCancels)), n - 1, true
			}
			// residents without active connections
			for clientId, resident := range self.residents {
				return clientId, resident, nil, n - 1, true
			}
			return server.Id{}, nil, nil, 0, false
		}()
		if !ok {
			drainResidentsRemainingGauge.Set(0)
			glog.Infof("[c]drain complete\n")
			break
		}
		drainResidentsRemainingGauge.Set(float64(remainingCount))
		if i%100 == 0 {
			glog.Infof("[c][%d]drain in progress (at least %d remaining)\n", i, remainingCount)
		}
		if resident != nil {
			self.markDrained(resident)
			resident.Close()
		} else {
			self.markClientDrained(clientId, server.Id{})
		}
		for _, handleCancel := range handleCancels {
			handleCancel()
		}
		pace := self.settings.DrainOneTimeout
		if 0 < remainingCount {
			if p := time.Until(sweepEndTime) / time.Duration(remainingCount); p < pace {
				pace = p
			}
		}
		if pace < time.Millisecond {
			// sweep budget exhausted: evict as fast as possible without spinning
			pace = time.Millisecond
		}
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(pace):
		}
	}
}

// the listener poll cadences, retimed when key-event delivery is on: the
// poll becomes the corrective backstop and the unconditional insurance read
// is disabled (PEERSSTREAMS2.md §5.4)
func (self *Exchange) networkPeersPollInterval() time.Duration {
	if self.settings.KeyEventDelivery.Enabled {
		// The process-wide key-event subscriber performs one shared
		// authoritative reconcile per network at the corrective cadence.
		// Per-listener polling remains a slower independent backstop.
		return 2 * self.keyEventCorrectivePollInterval()
	}
	return self.settings.NetworkPeersPollInterval
}

func (self *Exchange) streamHopsPollInterval() time.Duration {
	if self.settings.KeyEventDelivery.Enabled {
		return 2 * self.keyEventCorrectivePollInterval()
	}
	return self.settings.StreamHopsPollInterval
}

func (self *Exchange) keyEventCorrectivePollInterval() time.Duration {
	if interval := self.settings.KeyEventDelivery.CorrectivePollInterval; 0 < interval {
		return interval
	}
	return defaultKeyEventCorrectivePollInterval
}

func (self *Exchange) listenerFullReadEvery() int {
	if self.settings.KeyEventDelivery.Enabled {
		return 0
	}
	return self.settings.ListenerFullReadEvery
}

func (self *Exchange) Close() {
	self.residentWorkerLock.Lock()
	self.residentWorkersClosed = true
	self.residentWorkerLock.Unlock()
	self.connectionWorkerLock.Lock()
	self.connectionWorkersClosed = true
	self.connectionWorkerLock.Unlock()
	if self.contractRefreshers != nil {
		self.contractRefreshers.closeWorkers()
	}
	if self.localTransport != nil {
		self.localTransport.closeWorkers()
	}
	if self.localForward != nil {
		self.localForward.closeWorkers()
	}
	if self.stuckProviderRecycle != nil {
		self.stuckProviderRecycle.closeWorkers()
	}
	// Stop active resident work before any socket or notification-owner join;
	// a slow Redis close must not postpone the exchange's cancellation edge.
	self.cancel()
	// Close supplied sockets synchronously. Cancellation cannot own this edge:
	// Close can win before Run admits the listener worker, in which case no
	// worker exists to observe cancellation or execute its deferred Close.
	self.servicePortListenersCloseOnce.Do(func() {
		for _, listener := range self.servicePortListeners {
			if listener != nil {
				_ = listener.Close()
			}
		}
	})
	if self.keyEventSubscriber != nil {
		self.keyEventSubscriber.Close()
	}
	if self.contractOriginNotifications != nil {
		self.contractOriginNotifications.Close()
	}
}

// WaitForIdle waits until every admitted resident, listener, accepted
// connection, and in-process transport and forward link has completed
// teardown, with the local transport's and local forward's control loops and
// pacers, the stuck provider recycle's workers and the activity clock. Close
// must be called first so no wait group can receive another admission.
func (self *Exchange) WaitForIdle(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		self.residentWorkers.Wait()
		self.connectionWorkers.Wait()
		if self.contractRefreshers != nil {
			self.contractRefreshers.workers.Wait()
		}
		if self.localTransport != nil {
			self.localTransport.workers.Wait()
		}
		if self.localForward != nil {
			self.localForward.workers.Wait()
		}
		if self.stuckProviderRecycle != nil {
			self.stuckProviderRecycle.workers.Wait()
		}
		if self.activityClock != nil {
			<-self.activityClock.done
		}
		close(done)
	}()
	select {
	case <-ctx.Done():
		return false
	case <-done:
		return true
	}
}

// Packet-sized singleton scratch avoids two TCP writes without retaining a
// full 16 KiB batch for every sparse exchange sender.
const exchangeSingletonWriteStorageByteCount = 2 * 1024

// A socket deadline installed for one connection. Only an identical absolute
// deadline may be reused: an earlier one shortens a healthy operation's budget.
type exchangeDeadline struct {
	conn     net.Conn
	deadline time.Time
}

// Gives this operation its entire budget, retaining native I/O completion
// semantics even if its goroutine resumes after the deadline. The deadline is
// counted at site in the timer census.
func (self *exchangeDeadline) refresh(conn net.Conn, timeout time.Duration, set func(time.Time) error, site server.TimerCensusSite) error {
	deadline := time.Now().Add(timeout)
	if self.conn == conn && self.deadline.Equal(deadline) {
		return nil
	}
	server.CountTimerDeadlineAfter(site, timeout)
	if err := set(deadline); err != nil {
		return err
	}
	self.conn = conn
	self.deadline = deadline
	return nil
}

// Forgets the installed deadline after a handshake replaced it on the socket.
func (self *exchangeDeadline) reset() {
	self.conn = nil
	self.deadline = time.Time{}
}

// Paces the keepalive pings of one exchange socket writer from its last write.
// The timer is armed only when it fires, for the time the writer will have been
// idle a full ExchangePingTimeout: resetting it whenever the send queue drained
// made almost every frame a runtime timer modification. The peer still waits
// at most ExchangePingTimeout between frames.
type exchangePinger struct {
	settings      *ExchangeSettings
	timer         *time.Timer
	lastWriteTime time.Time
}

func newExchangePinger(settings *ExchangeSettings) *exchangePinger {
	pinger := &exchangePinger{
		settings:      settings,
		timer:         time.NewTimer(settings.ExchangePingTimeout),
		lastWriteTime: time.Now(),
	}
	settings.pingTimerArmedForTest()
	return pinger
}

// Records a completed write. The timer is left as it is.
func (self *exchangePinger) wrote() {
	self.lastWriteTime = time.Now()
}

// Takes a fire of the timer and reports whether the writer has been idle a
// full ExchangePingTimeout and must ping. Otherwise the timer is re-armed for
// the rest of the interval.
func (self *exchangePinger) fired() bool {
	if idle := time.Since(self.lastWriteTime); idle < self.settings.ExchangePingTimeout {
		self.arm(self.settings.ExchangePingTimeout - idle)
		return false
	}
	return true
}

// Records a written ping and arms the timer a full interval out.
func (self *exchangePinger) pinged() {
	self.wrote()
	self.arm(self.settings.ExchangePingTimeout)
}

func (self *exchangePinger) arm(timeout time.Duration) {
	self.timer.Reset(timeout)
	self.settings.pingTimerArmedForTest()
}

func (self *exchangePinger) stop() {
	self.timer.Stop()
}

// The socket of an exchange buffer, counting each write call in
// exchange_io_calls_total under the buffer's op. The framer writes through
// it; a writev of a batch counts itself. A buffer owns one, so passing it to
// the framer allocates nothing.
type exchangeIOCountingWriter struct {
	buffer *ExchangeBuffer
	conn   net.Conn
}

func (self *exchangeIOCountingWriter) Write(b []byte) (int, error) {
	exchangeIOCallsByLabel[self.buffer.ioOp][exchangeIODirectionSent].Inc()
	return self.conn.Write(b)
}

// The socket under an exchange buffer's buffered reader, counting each read
// call in exchange_io_calls_total under the buffer's op.
type exchangeIOCountingReader struct {
	buffer *ExchangeBuffer
	conn   net.Conn
}

// A message read installs its read deadline here, at its first socket read
// (ReadMessage): a frame already in the read buffer cannot wait, so it needs
// none. A failed installation fails the read before any socket I/O.
func (self *exchangeIOCountingReader) Read(b []byte) (int, error) {
	if self.buffer.readDeadlinePending {
		self.buffer.readDeadlinePending = false
		if err := self.buffer.readDeadline.refresh(self.conn, self.buffer.settings.ExchangeReadTimeout, self.conn.SetReadDeadline, server.TimerCensusSiteExchangeReadDeadline); err != nil {
			return 0, err
		}
	}
	exchangeIOCallsByLabel[self.buffer.ioOp][exchangeIODirectionReceived].Inc()
	return self.conn.Read(b)
}

// each call overwrites the internal buffer
type ExchangeBuffer struct {
	settings *ExchangeSettings

	framer *connect.Framer

	// reads are buffered to amortize the framer's header+body reads.
	// a buffer must be used with a single connection for all reads
	// (header and messages), or buffered bytes would be lost.
	reader     *bufio.Reader
	readerConn net.Conn
	// A ping-only outbound forward can cap scratch without changing framing.
	// Zero preserves the configured transport read buffer.
	readBufferLimit int

	// reusable writev iovec backing for WriteMessages. like the reader, a
	// buffer writes from a single goroutine, so the backing is reused across
	// batches instead of allocating one per flush.
	writeBuffers net.Buffers
	// the copy of writeBuffers a writev consumes, empty between writes
	writevBuffers net.Buffers
	// The single writer allocates this only for a non-empty message that fits.
	// Receive-only, idle, and oversized-only senders retain no payload scratch.
	writeStorage []byte

	// the limit of a message write, `WriteTimeout` unless its owner set another
	writeTimeout time.Duration

	// the message deadlines this buffer installed
	readDeadline  exchangeDeadline
	writeDeadline exchangeDeadline
	// a message read has not installed its read deadline yet; its first
	// socket read does (exchangeIOCountingReader)
	readDeadlinePending bool

	// the op label of the frames this buffer records. An accepted
	// connection's buffer learns it from the header it reads.
	ioOp exchangeIOOp
	// the peer label of the frames this buffer records: set by the dialing
	// end (setIOPeer), and accepted, the zero value, on the accepting end
	ioPeer exchangeIOPeer
	// the socket the framer writes to and the reader reads from, each
	// counting its calls (exchange_io_calls_total)
	countingWriter exchangeIOCountingWriter
	countingReader exchangeIOCountingReader

	// Test-only scalar observation after the real native writev returns.
	afterWritevForTest func(messageCount int, writtenByteCount int64, writeErr error)
}

func NewDefaultExchangeBuffer(settings *ExchangeSettings) *ExchangeBuffer {
	// framerSettings := connect.DefaultFramerSettings()
	// framerSettings.MaxMessageLen = int(settings.MaxMessageLen)
	return &ExchangeBuffer{
		settings:     settings,
		framer:       connect.NewFramer(settings.FramerSettings),
		writeTimeout: settings.WriteTimeout,
	}
}

func NewReceiveOnlyExchangeBuffer(settings *ExchangeSettings) *ExchangeBuffer {
	return NewDefaultExchangeBuffer(settings)
}

// Labels the frames this buffer records with the connection's operation.
func (self *ExchangeBuffer) setIOOp(op ExchangeOp) {
	self.ioOp = exchangeIOOpOf(op)
}

// Labels the frames this buffer records with where its peer runs. Only the
// dialing end calls it.
func (self *ExchangeBuffer) setIOPeer(peer exchangeIOPeer) {
	self.ioPeer = peer
}

func (self *ExchangeBuffer) connReader(conn net.Conn) *bufio.Reader {
	if self.readerConn != conn {
		readBufferByteCount := self.settings.ExchangeReadBufferByteCount
		if 0 < self.readBufferLimit {
			readBufferByteCount = min(readBufferByteCount, self.readBufferLimit)
		}
		self.countingReader = exchangeIOCountingReader{buffer: self, conn: conn}
		self.reader = bufio.NewReaderSize(&self.countingReader, readBufferByteCount)
		self.readerConn = conn
	}
	return self.reader
}

// The socket as the framer writes to it, counting each write call.
func (self *ExchangeBuffer) connWriter(conn net.Conn) io.Writer {
	if self.countingWriter.buffer != self || self.countingWriter.conn != conn {
		self.countingWriter = exchangeIOCountingWriter{buffer: self, conn: conn}
	}
	return &self.countingWriter
}

// Writes the header in the format of the buffer's settings
// (TypedExchangeHeaders, exchange_header_codec.go).
func (self *ExchangeBuffer) WriteHeader(ctx context.Context, conn net.Conn, header *ExchangeHeader) error {
	headerBytes := encodeExchangeHeader(self.settings.TypedExchangeHeaders, header)

	if err := conn.SetWriteDeadline(time.Now().Add(self.settings.ExchangeWriteHeaderTimeout)); err != nil {
		return err
	}
	self.writeDeadline.reset()
	// One write of the whole frame: the header's gob is about 380 bytes, past
	// the framer's split threshold, so a plain Write sent it in two (R21).
	storage := connect.MessagePoolGet(len(headerBytes) + exchangeIOFrameHeaderByteCount)
	defer connect.MessagePoolReturn(storage)
	if err := self.framer.WriteBatchWithStorage(self.connWriter(conn), [][]byte{headerBytes}, storage); err != nil {
		return err
	}
	recordExchangeIO(self.ioPeer, self.ioOp, exchangeIODirectionSent, exchangeIOFrameKindHandshake, len(headerBytes))
	return nil
}

// Reads a header in either format (exchange_header_codec.go).
func (self *ExchangeBuffer) ReadHeader(ctx context.Context, conn net.Conn) (*ExchangeHeader, error) {
	if err := conn.SetReadDeadline(time.Now().Add(self.settings.ExchangeReadHeaderTimeout)); err != nil {
		return nil, err
	}
	self.readDeadline.reset()
	headerBytes, err := self.framer.Read(self.connReader(conn))
	if err != nil {
		return nil, err
	}
	defer connect.MessagePoolReturn(headerBytes)

	header, err := decodeExchangeHeader(headerBytes)
	// an accepted connection's buffer learns its operation from the header
	if err == nil && self.ioOp == exchangeIOOpUnknown {
		self.setIOOp(header.Op)
	}
	recordExchangeIO(self.ioPeer, self.ioOp, exchangeIODirectionReceived, exchangeIOFrameKindHandshake, len(headerBytes))
	if err != nil {
		return nil, err
	}
	return header, nil
}

// FIXME resident transport can have write backpressure timeout

func (self *ExchangeBuffer) WriteMessage(conn net.Conn, transferFrameBytes []byte) error {
	if self.writeStorage == nil &&
		0 < len(transferFrameBytes) &&
		len(transferFrameBytes) <= exchangeSingletonWriteStorageByteCount-4 &&
		len(transferFrameBytes) <= self.settings.FramerSettings.MaxMessageLen {
		storageByteCount := exchangeSingletonWriteStorageByteCount
		if self.settings.FramerSettings.MaxMessageLen < storageByteCount-4 {
			storageByteCount = self.settings.FramerSettings.MaxMessageLen + 4
		}
		self.writeStorage = make([]byte, storageByteCount)
	}
	if err := self.writeDeadline.refresh(conn, self.writeTimeout, conn.SetWriteDeadline, server.TimerCensusSiteExchangeWriteDeadline); err != nil {
		connect.MessagePoolReturn(transferFrameBytes)
		return err
	}
	if len(self.writeStorage) < exchangeIOFrameHeaderByteCount+len(transferFrameBytes) &&
		0 < len(transferFrameBytes) &&
		len(transferFrameBytes) <= self.settings.FramerSettings.MaxMessageLen &&
		len(transferFrameBytes) <= math.MaxUint16 {
		// A frame larger than the singleton scratch: its length header and
		// body in one writev, without a copy, where the framer would split it
		// into two writes (R21).
		return self.writevFrames(conn, [][]byte{transferFrameBytes})
	}
	err := self.framer.WriteBatchWithStorage(
		self.connWriter(conn),
		[][]byte{transferFrameBytes},
		self.writeStorage,
	)
	if err == nil {
		recordExchangeIO(self.ioPeer, self.ioOp, exchangeIODirectionSent, exchangeIOMessageKind(transferFrameBytes), len(transferFrameBytes))
	}
	connect.MessagePoolReturn(transferFrameBytes)
	return err
}

// WriteMessages writes a batch of framed messages with a single writev
// (one length-header iovec plus one body iovec per message), amortizing the
// per-message syscall cost of `WriteMessage`. The whole batch shares one
// write timeout like every other layer. The input messages are always
// returned to the message pool (success or error paths).
func (self *ExchangeBuffer) WriteMessages(conn net.Conn, transferFrameBytesBatch [][]byte) error {
	if len(transferFrameBytesBatch) == 0 {
		return nil
	}
	if len(transferFrameBytesBatch) == 1 {
		return self.WriteMessage(conn, transferFrameBytesBatch[0])
	}

	for _, transferFrameBytes := range transferFrameBytesBatch {
		messageLen := len(transferFrameBytes)
		if self.settings.FramerSettings.MaxMessageLen < messageLen {
			for _, b := range transferFrameBytesBatch {
				connect.MessagePoolReturn(b)
			}
			return fmt.Errorf("Max message len exceeded (%d<%d)", self.settings.FramerSettings.MaxMessageLen, messageLen)
		}
		if math.MaxUint16 < messageLen {
			for _, b := range transferFrameBytesBatch {
				connect.MessagePoolReturn(b)
			}
			return fmt.Errorf("Max possible message len exceeded (%d<%d)", math.MaxUint16, messageLen)
		}
	}

	if err := self.writeDeadline.refresh(conn, self.writeTimeout, conn.SetWriteDeadline, server.TimerCensusSiteExchangeWriteDeadline); err != nil {
		for _, message := range transferFrameBytesBatch {
			connect.MessagePoolReturn(message)
		}
		return err
	}
	return self.writevFrames(conn, transferFrameBytesBatch)
}

// Writes frames whose lengths were checked, under a refreshed deadline, with
// one writev: a length header iovec and a body iovec for each. Returns every
// message to the pool, and records each frame the writev completed.
func (self *ExchangeBuffer) writevFrames(conn net.Conn, transferFrameBytesBatch [][]byte) error {
	headers := connect.MessagePoolGet(exchangeIOFrameHeaderByteCount * len(transferFrameBytesBatch))
	defer connect.MessagePoolReturn(headers)

	self.writeBuffers = self.writeBuffers[:0]
	for i, transferFrameBytes := range transferFrameBytesBatch {
		header := headers[exchangeIOFrameHeaderByteCount*i : exchangeIOFrameHeaderByteCount*i+exchangeIOFrameHeaderByteCount]
		binary.BigEndian.PutUint16(header[0:2], uint16(len(transferFrameBytes)))
		binary.BigEndian.PutUint16(header[2:exchangeIOFrameHeaderByteCount], uint16(0))
		self.writeBuffers = append(self.writeBuffers, header, transferFrameBytes)
	}

	// WriteTo drains its receiver, so write through a copy; self.writeBuffers
	// keeps its backing for the next batch. The copy is a field: a local one
	// escaped to the heap through the socket's writev, an allocation a batch.
	// The socket itself, so that the batch is one writev.
	self.writevBuffers = self.writeBuffers
	exchangeIOCallsByLabel[self.ioOp][exchangeIODirectionSent].Inc()
	n, err := self.writevBuffers.WriteTo(conn)
	self.writevBuffers = nil
	if callback := self.afterWritevForTest; callback != nil {
		callback(len(transferFrameBytesBatch), n, err)
	}
	// A failed WriteTo leaves its unconsumed tail in the shared backing array.
	// Drop those borrowed references before returning the payload ownership.
	clear(self.writeBuffers)
	self.writeBuffers = self.writeBuffers[:0]
	// A writev can finish a frame prefix before a later iovec fails. Account
	// for that completed prefix without treating the partial trailing frame as
	// a packet.
	for _, transferFrameBytes := range transferFrameBytesBatch {
		frameByteCount := int64(exchangeIOFrameHeaderByteCount + len(transferFrameBytes))
		if frameByteCount <= n {
			recordExchangeIO(self.ioPeer, self.ioOp, exchangeIODirectionSent, exchangeIOMessageKind(transferFrameBytes), len(transferFrameBytes))
			n -= frameByteCount
		} else {
			// No later frame belongs to the completed prefix, even if it is
			// smaller than the bytes written into this partial frame.
			n = 0
		}
		connect.MessagePoolReturn(transferFrameBytes)
	}
	return err
}

// A frame that waits on the socket gets the whole ExchangeReadTimeout from its
// first socket read, its other pieces included. A frame already in the read
// buffer is read with no deadline change: about 35% of frames were, and each
// set a deadline that no wait could use (CPUOPT10 8a, CPUOPT20 connect 7).
func (self *ExchangeBuffer) ReadMessage(conn net.Conn) ([]byte, error) {
	reader := self.connReader(conn)
	self.readDeadlinePending = true
	transferFrameBytes, err := self.framer.Read(reader)
	self.readDeadlinePending = false
	if err != nil {
		return nil, err
	}
	recordExchangeIO(self.ioPeer, self.ioOp, exchangeIODirectionReceived, exchangeIOMessageKind(transferFrameBytes), len(transferFrameBytes))
	return transferFrameBytes, nil
}

func exchangeIOMessageKind(transferFrameBytes []byte) exchangeIOFrameKind {
	if len(transferFrameBytes) == 0 {
		return exchangeIOFrameKindPing
	}
	return exchangeIOFrameKindData
}

type ExchangeOp byte

const (
	ExchangeOpTransport ExchangeOp = 0x01
	// forward does not add a transport to the client
	// forward calls `Forward` on the resident and does not use routes
	ExchangeOpForward ExchangeOp = 0x02
)

func exchangeOpMetricLabel(op ExchangeOp) string {
	switch op {
	case ExchangeOpTransport:
		return "transport"
	case ExchangeOpForward:
		return "forward"
	default:
		return "unknown"
	}
}

type ExchangeHeader struct {
	Version                               int
	ClientId                              server.Id
	ResidentId                            server.Id
	Op                                    ExchangeOp
	UnreliableTransfer                    bool
	UnreliableTransferMaxMessageByteCount int
	UnreliableFlowIsolation               bool
	UnreliableFlowReserve                 bool
	// What the client's edge connection declared and how it arrived
	// (ResidentTransportEdge). Gob decodes these as zero from a peer that
	// predates them, and that peer ignores them.
	ResidentMoveVersion uint32
	Carrier             ResidentCarrier
	IpFamily            uint8
	ProvideIntent       bool
	// the edge's ClientIp, invalid when it has none. Gob encodes it with its
	// MarshalBinary, and the header stays comparable.
	ClientIp netip.Addr
}

func (self ExchangeHeader) transferCarrierProperties() connect.TransferCarrierProperties {
	return connect.TransferCarrierProperties{
		Unreliable:                    self.UnreliableTransfer,
		UnreliableMaxMessageByteCount: self.UnreliableTransferMaxMessageByteCount,
		UnreliableFlowIsolation:       self.UnreliableFlowIsolation,
		UnreliableFlowReserve:         self.UnreliableFlowReserve,
	}
}

func (self ExchangeHeader) transportEdge() ResidentTransportEdge {
	edge := ResidentTransportEdge{
		ResidentMoveVersion: self.ResidentMoveVersion,
		Carrier:             self.Carrier,
		IpFamily:            self.IpFamily,
		ProvideIntent:       self.ProvideIntent,
	}
	if self.ClientIp.IsValid() {
		edge.ClientIp = self.ClientIp.Unmap()
	}
	return edge
}

type ExchangeConnection struct {
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
	sendAdmission pooledMessageSendAdmission
	conn          net.Conn
	sendBuffer    *ExchangeBuffer
	receiveBuffer *ExchangeBuffer
	send          *messageQueue
	receive       *messageQueue
	settings      *ExchangeSettings

	header ExchangeHeader
	host   string
	port   int

	// Set only by NewExchangeConnection after a successful handshake. Tests
	// that directly construct a socket worker do not own a gauge observation.
	trackActiveMetric bool

	// Test-only ownership barriers are nil in production. They run outside
	// locks after a socket worker has taken or transferred queue ownership.
	afterReceiveEnqueueForTest func([]byte)
	afterSendDequeueForTest    func()
	// Prepublished, nil by default; nonblocking scalar observation only. The
	// consumed message is never exposed after its ownership has transferred.
	afterSendMessageForTest func(pooledMessageSendResult, int)

	// Test-only scalar completion observer, assigned before the first send.
	afterSendWriteForTest func(messageCount int, writeErr error)
}

// Puts idle probing after the normal ping cadence. TCP suppresses keepalive
// probes while data is outstanding, so idle + interval * count is not a
// dead-peer guarantee; the independent exchange read timeout remains required.
func exchangeKeepAliveConfig(settings *ExchangeSettings) net.KeepAliveConfig {
	return net.KeepAliveConfig{
		Enable:   true,
		Idle:     settings.ExchangePingTimeout + settings.ExchangeKeepAliveIdleMargin,
		Interval: settings.ExchangeKeepAliveInterval,
		Count:    settings.ExchangeKeepAliveCount,
	}
}

// Applies exchange latency and idle-probe settings to the owned TCP socket.
func configureExchangeTcpConn(tcpConn *net.TCPConn, keepAlive net.KeepAliveConfig) {
	tcpConn.SetNoDelay(true)
	tcpConn.SetLinger(0)
	tcpConn.SetKeepAliveConfig(keepAlive)
}

// Its sockets have their receive buffer before they connect. Set on an open one,
// the other end would already send for the size before, and the connection would
// crawl. Best effort, as the keepalive is.
func exchangeDialer(settings *ExchangeSettings) *net.Dialer {
	dialer := server.NewDialer(settings.ExchangeConnectTimeout)
	if byteCount := settings.DialReceiveSocketByteCount; 0 < byteCount {
		dialer.Control = func(_ string, _ string, raw syscall.RawConn) error {
			_ = server.SetSocketReceiveBuffer(raw, int(min(byteCount, math.MaxInt32)))
			return nil
		}
	}
	return dialer
}

// Accepted exchange sockets carry the same keepalive as dialed ones.
func exchangeListenConfig(keepAlive net.KeepAliveConfig) net.ListenConfig {
	return net.ListenConfig{
		Control:         server.SoReusePort,
		KeepAliveConfig: keepAlive,
	}
}

// NewExchangeConnection dialed from this process's host (server.Host).
func NewExchangeConnection(
	ctx context.Context,
	header ExchangeHeader,
	host string,
	port int,
	routes map[string]string,
	settings *ExchangeSettings,
) (*ExchangeConnection, error) {
	localHost, _ := server.Host()
	return newExchangeConnectionFrom(ctx, localHost, header, host, port, routes, settings)
}

// Dials the exchange on host from an exchange on localHost, whose frames carry
// where host runs relative to localHost (exchangeIOPeerOf).
func newExchangeConnectionFrom(
	ctx context.Context,
	localHost string,
	header ExchangeHeader,
	host string,
	port int,
	routes map[string]string,
	settings *ExchangeSettings,
) (*ExchangeConnection, error) {
	// look up the host in the env routes
	hostRoute, ok := routes[host]
	if !ok {
		// use the hostname as the route
		// this requires the DNS to be configured correctly at the site
		hostRoute = host
	}

	authority := fmt.Sprintf("%s:%d", hostRoute, port)

	dialContext := exchangeDialer(settings).DialContext
	if settings.DialContext != nil {
		dialContext = settings.DialContext
	}
	conn, err := dialContext(ctx, "tcp", authority)
	if err != nil {
		return nil, err
	}
	// The caller context must also interrupt the header handshake. A deadline
	// alone can otherwise retain a half-open outbound socket after its resident
	// owner has begun teardown.
	stopContextClose := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopContextClose()
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		configureExchangeTcpConn(tcpConn, exchangeKeepAliveConfig(settings))
	}

	success := false
	defer func() {
		if !success {
			conn.Close()
		}
	}()

	peer := exchangeIOPeerOf(localHost, host)
	sendBuffer := NewDefaultExchangeBuffer(settings)
	sendBuffer.setIOOp(header.Op)
	sendBuffer.setIOPeer(peer)
	receiveBuffer := NewReceiveOnlyExchangeBuffer(settings)
	receiveBuffer.setIOOp(header.Op)
	receiveBuffer.setIOPeer(peer)
	// a transport connection belongs to one connection of the client
	sendQueueSize := settings.FromClientBufferSize
	receiveQueueSize := settings.ToClientBufferSize
	receiveQueueByteCount := settings.ToClientBufferByteCount
	if header.Op == ExchangeOpForward {
		sendQueueSize = settings.ExchangeBufferSize
		// Forward endpoints only read pings and discard unexpected payloads.
		// Run closes receive without ever queueing a message, so it needs no
		// payload ring. Keep one reader from header through close to preserve
		// any bytes read ahead by the handshake.
		receiveQueueSize = 0
		receiveBuffer.readBufferLimit = 4 * 1024
	}

	// write header
	err = sendBuffer.WriteHeader(ctx, conn, &header)
	if err != nil {
		return nil, err
	}

	// the connection echoes back the header if connected to the resident
	// else the connection is closed
	// the header must be read with the receive buffer, which owns all reads
	// on the connection (the buffered reader may read past the header)
	_, err = receiveBuffer.ReadHeader(ctx, conn)
	if err != nil {
		return nil, err
	}

	success = true

	cancelCtx, cancel := context.WithCancel(ctx)
	connection := &ExchangeConnection{
		ctx:               cancelCtx,
		cancel:            cancel,
		done:              make(chan struct{}),
		conn:              conn,
		sendBuffer:        sendBuffer,
		receiveBuffer:     receiveBuffer,
		send:              newMessageQueue(sendQueueSize),
		receive:           newMessageQueue(receiveQueueSize).withByteBound(receiveQueueByteCount),
		settings:          settings,
		header:            header,
		host:              host,
		port:              port,
		trackActiveMetric: true,
	}
	if beforeRun := settings.beforeExchangeConnectionRunForTest; beforeRun != nil {
		beforeRun(connection)
	}
	exchangeActiveConnectionsGauge.WithLabelValues("outbound", exchangeOpMetricLabel(header.Op)).Inc()
	go server.HandleError(connection.Run, cancel)

	return connection, nil
}

func (self *ExchangeConnection) Run() {
	var workers sync.WaitGroup
	// startWorker joins every socket worker before final queue drainage.
	startWorker := func(run func()) {
		workers.Add(1)
		go server.HandleError(func() {
			defer workers.Done()
			run()
		}, self.cancel)
	}
	defer func() {
		self.sendAdmission.close()
		self.cancel()
		self.conn.Close()
		self.sendAdmission.wait()
		workers.Wait()
		returnQueuedPooledMessages(self.send)
		returnQueuedPooledMessages(self.receive)
		if self.trackActiveMetric {
			exchangeActiveConnectionsGauge.WithLabelValues("outbound", exchangeOpMetricLabel(self.header.Op)).Dec()
		}
		close(self.done)
	}()

	// only a transport connection will receive messages
	switch self.header.Op {
	case ExchangeOpTransport:
		startWorker(func() {
			defer func() {
				self.cancel()
				self.receive.close()
			}()

			for {
				select {
				case <-self.ctx.Done():
					return
				default:
				}
				message, err := self.receiveBuffer.ReadMessage(self.conn)
				if err != nil {
					return
				}
				if len(message) == 0 {
					// just a ping
					connect.MessagePoolReturn(message)
					continue
				}

				messageByteCount := len(message)
				sendResult := sendPooledReceive(
					self.ctx.Done(),
					nil,
					self.receive,
					message,
					connect.CarrierReliabilityReliable,
				)
				switch sendResult {
				case pooledMessageSendDelivered:
					self.notifyReceiveEnqueuedForTest(message)
					if glog.V(2) {
						glog.Infof("[ecr] %s/%s@%s:%d\n", self.header.ClientId, self.header.ResidentId, self.host, self.port)
					}
				case pooledMessageSendDone:
					return
				case pooledMessageSendDropped:
					recordReceiveQueueDrop(
						receiveQueueBoundaryExchangeOutboundSocket,
						messageByteCount,
					)
					return
				}
			}
		})
	case ExchangeOpForward:
		// nothing to receive, but time out on missing pings
		self.receive.close()

		startWorker(func() {
			defer self.cancel()

			for {
				select {
				case <-self.ctx.Done():
					return
				default:
				}
				message, err := self.receiveBuffer.ReadMessage(self.conn)
				if err != nil {
					return
				}
				if len(message) == 0 {
					// just a ping
					connect.MessagePoolReturn(message)
					continue
				}
				// else drop
				connect.MessagePoolReturn(message)
			}
		})
	}

	startWorker(func() {
		defer self.cancel()

		pinger := newExchangePinger(self.settings)
		defer pinger.stop()
		// grown by append to the largest batch the link writes: the gather's
		// condition bounds it, so a sparse link keeps a few slots, not
		// ExchangeWriteBatchCount (6 KiB) from its first write
		var batch [][]byte
		// gather pending messages into `batch` without blocking, bounded by the
		// write batch limits, and write them with a single writev.
		// returns false to end the send loop (closed queue or write error).
		writeBatch := func(message []byte, ok bool) bool {
			if !ok {
				return false
			}
			// the gather takes ready messages under one lock of the queue
			var drained bool
			batch, _, drained = self.send.tryReceiveBatch(
				append(batch[:0], message),
				ByteCount(len(message)),
				self.settings.ExchangeWriteBatchCount,
				self.settings.ExchangeWriteBatchByteCount,
				nil,
			)
			open := !drained
			self.notifySendDequeuedForTest()
			var trace []h1RelayLineageSpan
			if h1RelayLineageTraceEnabled {
				trace = beginH1RelayLineageBatch("exchange_socket_write_begin", self.header.ClientId, self.header.ResidentId, batch)
			}
			err := self.sendBuffer.WriteMessages(self.conn, batch)
			if callback := self.afterSendWriteForTest; callback != nil {
				callback(len(batch), err)
			}
			if h1RelayLineageTraceEnabled {
				endH1RelayLineageBatch(trace, "exchange_socket_write_end", err == nil)
			}
			// A zero length preserves backing-array references. Release each
			// completed payload before retaining the batch index for reuse.
			clear(batch)
			batch = batch[:0]
			if err != nil {
				return false
			}
			pinger.wrote()
			if glog.V(2) {
				glog.Infof("[ecs] %s/%s@%s:%d\n", self.header.ClientId, self.header.ResidentId, self.host, self.port)
			}
			return open
		}

		for {
			// fast path without waiting on the ping timer
			select {
			case <-self.ctx.Done():
				return
			default:
			}
			if message, result := self.send.tryReceive(); result != messageQueueEmpty {
				if !writeBatch(message, result == messageQueueReceived) {
					return
				}
				continue
			}

			select {
			case <-self.ctx.Done():
				return
			case message, ok := <-self.send.head():
				self.send.received()
				if !writeBatch(message, ok) {
					return
				}
			case <-pinger.timer.C:
				if !pinger.fired() {
					continue
				}
				// send a ping
				if err := self.sendBuffer.WriteMessage(self.conn, make([]byte, 0)); err != nil {
					return
				}
				pinger.pinged()
			}
		}
	})

	select {
	case <-self.ctx.Done():
	}
}

// Signals a test after the receive worker transfers one pooled message.
func (self *ExchangeConnection) notifyReceiveEnqueuedForTest(message []byte) {
	if callback := self.afterReceiveEnqueueForTest; callback != nil {
		callback(message)
	}
}

// Signals a test after the send worker owns its batch and before socket I/O.
func (self *ExchangeConnection) notifySendDequeuedForTest() {
	if callback := self.afterSendDequeueForTest; callback != nil {
		callback()
	}
}

func (self *ExchangeConnection) IsDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

func (self *ExchangeConnection) Done() <-chan struct{} {
	return self.ctx.Done()
}

// sendMessage admits one pooled message to the connection send queue. It
// returns the message when the connection is already closing.
func (self *ExchangeConnection) sendMessage(
	ctxDone <-chan struct{},
	message []byte,
	timer *time.Timer,
	timeout time.Duration,
) pooledMessageSendResult {
	messageByteCount := len(message)
	result := pooledMessageSendDone
	if !self.sendAdmission.start() {
		connect.MessagePoolReturn(message)
	} else {
		defer self.sendAdmission.done()
		result = sendPooledMessage(
			ctxDone,
			self.Done(),
			self.send,
			message,
			timer,
			timeout,
		)
	}
	if afterSend := self.afterSendMessageForTest; afterSend != nil {
		afterSend(result, messageByteCount)
	}
	return result
}

func (self *ExchangeConnection) Close() {
	self.sendAdmission.close()
	self.cancel()
	self.conn.Close()
	self.sendAdmission.wait()
	<-self.done
	returnQueuedPooledMessages(self.send)
	returnQueuedPooledMessages(self.receive)
}

func (self *ExchangeConnection) Cancel() {
	self.cancel()
	self.conn.Close()
}

type ResidentTransport struct {
	ctx           context.Context
	cancel        context.CancelFunc
	sendAdmission pooledMessageSendAdmission

	exchange *Exchange
	header   ExchangeHeader

	clientId   server.Id
	instanceId server.Id

	admission ResidentTransportAdmission

	routes map[string]string

	send    *messageQueue
	receive *messageQueue

	// the client's side closed the connection (resident_client_left.go)
	clientClosed atomic.Bool

	beforeReliableReceiveWaitForTest func()
}

// How the connection behind a resident transport is admitted against the
// network's concurrent client limit.
type ResidentTransportAdmission struct {
	// the connection declared provide intent: its provider intent check decides
	// the client limit (model.AdmitNetworkPeer)
	ProvideIntent bool
	// called when a nomination is refused for the concurrent client limit, so
	// the connection closes with the client limit exceeded signal. It must not
	// block; it may be called again while the connection closes.
	ClientLimitExceeded func()
}

// pooledMessageSendResult describes the final ownership of one queue offer.
type pooledMessageSendResult int

const (
	// pooledMessageSendDelivered transfers ownership to the destination queue.
	pooledMessageSendDelivered pooledMessageSendResult = iota
	// pooledMessageSendDropped returns ownership after a backpressure timeout.
	pooledMessageSendDropped
	// pooledMessageSendDone returns ownership because a lifecycle ended.
	pooledMessageSendDone
)

// Complete messages refused before socket admission do not break framing.
// Their retry/loss contract remains end-to-end; only live outcomes may continue.
func pooledMessageSendKeepsGeneration(result pooledMessageSendResult) bool {
	return result == pooledMessageSendDelivered || result == pooledMessageSendDropped
}

// pooledMessageSendAdmission joins queue producers with owner teardown without
// holding a lock while a producer waits for destination capacity.
type pooledMessageSendAdmission struct {
	stateLock sync.Mutex
	closing   bool
	producers sync.WaitGroup
}

// start admits one producer without holding the state lock during its send.
func (self *pooledMessageSendAdmission) start() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closing {
		return false
	}
	self.producers.Add(1)
	return true
}

// done releases one producer admitted by start.
func (self *pooledMessageSendAdmission) done() {
	self.producers.Done()
}

// close prevents future admission. Existing producers are joined separately
// after their owning context has been canceled.
func (self *pooledMessageSendAdmission) close() {
	self.stateLock.Lock()
	self.closing = true
	self.stateLock.Unlock()
}

// wait joins every producer admitted before close.
func (self *pooledMessageSendAdmission) wait() {
	self.producers.Wait()
}

// Joins a closed worker group while allowing an orderly owner deadline.
func waitForWorkerGroup(ctx context.Context, workers *sync.WaitGroup, name string) error {
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for %s: %w", name, ctx.Err())
	}
}

// sendPooledMessage sends one pooled message or returns it when ownership
// cannot transfer. A nil peerDone disables the peer-lifecycle arm. A closed
// destination queue is a completed lifecycle.
func sendPooledMessage(
	ctxDone <-chan struct{},
	peerDone <-chan struct{},
	destination pooledMessageDestination,
	message []byte,
	timer *time.Timer,
	timeout time.Duration,
) pooledMessageSendResult {
	// Give an already-complete lifecycle priority over a writable buffered
	// destination. This makes cancellation ownership deterministic.
	select {
	case <-ctxDone:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	case <-peerDone:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	default:
	}

	switch destination.trySend(message) {
	case messageQueueSent:
		return pooledMessageSendDelivered
	case messageQueueClosed:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	}

	// in a P's heap only while a send waits, so a Reset moves it when the last
	// wait left it there as a zombie (timer census)
	server.CountTimerReset(server.TimerCensusSiteForwardWriteTimer, timeout)
	timer.Reset(timeout)
	switch destination.sendWait(message, ctxDone, peerDone, timer.C) {
	case messageQueueSent:
		return pooledMessageSendDelivered
	case messageQueueTimedOut:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDropped
	default:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	}
}

// sendPooledReceive transfers one complete carrier message while preserving
// the physical lane's delivery contract. Reliable framed lanes propagate
// bounded queue backpressure to their socket reader; a true datagram lane
// refuses immediately so its reader can continue draining the packet socket.
// A closed destination queue is a completed lifecycle.
func sendPooledReceive(
	ctxDone <-chan struct{},
	peerDone <-chan struct{},
	destination pooledMessageDestination,
	message []byte,
	reliability connect.CarrierReliability,
	beforeReliableWaitForTest ...func(),
) pooledMessageSendResult {
	select {
	case <-ctxDone:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	case <-peerDone:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	default:
	}

	switch destination.trySend(message) {
	case messageQueueSent:
		return pooledMessageSendDelivered
	case messageQueueClosed:
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	}

	if reliability == connect.CarrierReliabilityReliable {
		if 0 < len(beforeReliableWaitForTest) && beforeReliableWaitForTest[0] != nil {
			beforeReliableWaitForTest[0]()
		}
		if destination.sendWait(message, ctxDone, peerDone, nil) == messageQueueSent {
			return pooledMessageSendDelivered
		}
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	}

	connect.MessagePoolReturn(message)
	return pooledMessageSendDropped
}

// returnReadyPooledMessages returns every pooled message currently queued on
// a channel. The channel may be open or closed and may have another receiver
// during teardown. returnQueuedPooledMessages does the same for a queue.
func returnReadyPooledMessages(messages <-chan []byte) {
	for {
		select {
		case message, ok := <-messages:
			if !ok {
				return
			}
			connect.MessagePoolReturn(message)
		default:
			return
		}
	}
}

// closeExchangeTransportQueues stops and joins the socket workers after route
// removal has joined old snapshot writers, then returns both queue directions.
func closeExchangeTransportQueues(
	removeTransport func(),
	stopWorkers func(),
	workers *sync.WaitGroup,
	send *messageQueue,
	receive *messageQueue,
) {
	removeTransport()
	stopWorkers()
	workers.Wait()
	returnQueuedPooledMessages(send)
	returnQueuedPooledMessages(receive)
}

func NewResidentTransport(
	ctx context.Context,
	exchange *Exchange,
	clientId server.Id,
	instanceId server.Id,
) *ResidentTransport {
	return NewResidentTransportWithProperties(
		ctx,
		exchange,
		clientId,
		instanceId,
		connect.TransferCarrierProperties{},
	)
}

// Carries physical delivery semantics to the resident node. Gob ignores this
// added field on old peers and decodes it as false from them.
func NewResidentTransportWithProperties(
	ctx context.Context,
	exchange *Exchange,
	clientId server.Id,
	instanceId server.Id,
	properties connect.TransferCarrierProperties,
) *ResidentTransport {
	return NewResidentTransportWithAdmission(
		ctx,
		exchange,
		clientId,
		instanceId,
		properties,
		ResidentTransportAdmission{},
	)
}

// Adds the connection's client limit admission to the carrier properties.
func NewResidentTransportWithAdmission(
	ctx context.Context,
	exchange *Exchange,
	clientId server.Id,
	instanceId server.Id,
	properties connect.TransferCarrierProperties,
	admission ResidentTransportAdmission,
) *ResidentTransport {
	return NewResidentTransportWithEdge(
		ctx,
		exchange,
		clientId,
		instanceId,
		properties,
		admission,
		ResidentTransportEdge{},
	)
}

// Adds what the edge connection declared and how it arrived, which the
// exchange header carries to the resident wherever it lives.
func NewResidentTransportWithEdge(
	ctx context.Context,
	exchange *Exchange,
	clientId server.Id,
	instanceId server.Id,
	properties connect.TransferCarrierProperties,
	admission ResidentTransportAdmission,
	edge ResidentTransportEdge,
) *ResidentTransport {
	header := ExchangeHeader{
		Op:                                    ExchangeOpTransport,
		UnreliableTransfer:                    properties.Unreliable,
		UnreliableTransferMaxMessageByteCount: properties.UnreliableMaxMessageByteCount,
		UnreliableFlowIsolation:               properties.UnreliableFlowIsolation,
		UnreliableFlowReserve:                 properties.UnreliableFlowReserve,
		ResidentMoveVersion:                   edge.ResidentMoveVersion,
		Carrier:                               edge.Carrier,
		IpFamily:                              edge.IpFamily,
		ProvideIntent:                         edge.ProvideIntent,
		ClientIp:                              edge.ClientIp,
	}
	transport := newResidentTransport(ctx, exchange, header, clientId, instanceId)
	transport.admission = admission
	return transport
}

func newResidentTransport(
	ctx context.Context,
	exchange *Exchange,
	header ExchangeHeader,
	clientId server.Id,
	instanceId server.Id,
) *ResidentTransport {
	cancelCtx, cancel := context.WithCancel(ctx)
	transport := &ResidentTransport{
		ctx:        cancelCtx,
		cancel:     cancel,
		exchange:   exchange,
		header:     header,
		clientId:   clientId,
		instanceId: instanceId,
		send:       newMessageQueue(exchange.settings.FromClientBufferSize),
		receive:    newMessageQueue(exchange.settings.ToClientBufferSize).withByteBound(exchange.settings.ToClientBufferByteCount),
	}
	return transport
}

func (self *ResidentTransport) Run() {
	self.runWithResidentLookup(model.GetResidentForClientWithInstance)
}

// Keeps resident discovery at the transport owner; the argument permits
// isolated loop tests without a live Redis connection, as for forwards.
func (self *ResidentTransport) runWithResidentLookup(
	lookup func(context.Context, server.Id, server.Id, time.Duration) *model.NetworkClientResident,
) {
	defer func() {
		self.sendAdmission.close()
		self.cancel()
		self.sendAdmission.wait()
		self.receive.close()
		returnQueuedPooledMessages(self.send)
		returnQueuedPooledMessages(self.receive)
	}()

	handle := func(connection *ExchangeConnection) {
		handleCtx, handleCancel := context.WithCancel(self.ctx)
		var workers sync.WaitGroup
		startWorker := func(run func()) {
			workers.Add(1)
			go server.HandleError(func() {
				defer workers.Done()
				run()
			})
		}
		defer func() {
			handleCancel()
			connection.Close()
			workers.Wait()
		}()

		startWorker(func() {
			defer handleCancel()
			select {
			case <-handleCtx.Done():
			case <-connection.Done():
			}
		})

		switch self.header.Op {
		case ExchangeOpTransport:
			startWorker(func() {
				defer handleCancel()
				// write
				writeTimer := time.NewTimer(0)
				defer writeTimer.Stop()
				for {
					message, result := self.send.receiveWait(handleCtx.Done())
					switch result {
					case messageQueueReceiveCanceled:
						return
					case messageQueueDrained:
						// transport closed
						self.cancel()
						return
					}
					messageByteCount := len(message)
					var trace h1RelayLineageSpan
					if h1RelayLineageTraceEnabled {
						trace = beginH1RelayLineage("resident_transport_dequeue", self.clientId, self.instanceId, message, self.send.len(), self.send.capacity())
					}
					sendResult := connection.sendMessage(
						handleCtx.Done(),
						message,
						writeTimer,
						self.exchange.settings.WriteTimeout,
					)
					if h1RelayLineageTraceEnabled {
						trace.end("resident_transport_socket_admit", sendResult == pooledMessageSendDelivered, connection.send.len(), connection.send.capacity())
					}
					if sendResult == pooledMessageSendDropped {
						recordReceiveQueueDrop(receiveQueueBoundaryExchangeTransportSend, messageByteCount)
					}
					if !pooledMessageSendKeepsGeneration(sendResult) {
						return
					}
				}
			})

			// The internal exchange is a reliable framed TCP hop. Propagate its
			// fixed queue backpressure instead of creating an invisible sequence
			// gap between the edge carrier and the resident Transfer receiver.
			for {
				message, result := connection.receive.receiveWait(handleCtx.Done())
				switch result {
				case messageQueueReceiveCanceled:
					return
				case messageQueueDrained:
					// need a new connection
					return
				}
				messageByteCount := len(message)
				sendResult := sendPooledReceive(
					handleCtx.Done(),
					connection.Done(),
					self.receive,
					message,
					connect.CarrierReliabilityReliable,
				)
				if sendResult == pooledMessageSendDone {
					return
				}
				if sendResult == pooledMessageSendDropped {
					recordReceiveQueueDrop(
						receiveQueueBoundaryExchangeToResident,
						messageByteCount,
					)
					return
				}
			}
		}

	}

	skippedReconnectWait := false
	for {
		reconnect := connect.NewReconnect(self.exchange.settings.ExchangeReconnectAfterErrorTimeout)
		// Routing does not own the registration heartbeat. Failed dialing must
		// not keep a departed resident's registration alive.
		resident := lookup(self.ctx, self.clientId, self.instanceId, 0)
		// A client arriving by a move takes over its resident here instead of
		// forwarding to it (MOVE.md §5.3); then route to the local resident.
		// A takeover that matched the intent but did not nominate (a sibling
		// transport's reservation replaced the record first, or the admission
		// failed) also routes by the record as it is now: forwarding to the
		// moved resident the record no longer names would keep this transport
		// from the sibling's resident.
		if resident != nil {
			movedResidentId := resident.ResidentId
			takeover := self.exchange.takeOverMovedResidentOutcome(
				self.ctx,
				self.clientId,
				self.instanceId,
				resident,
				self.admission.ProvideIntent,
			)
			if takeover != residentMoveTakeoverNone {
				resident = lookup(self.ctx, self.clientId, self.instanceId, 0)
			}
			// The nomination that held the record was abandoned and put it back:
			// take over again rather than forward, which nothing would retry.
			if takeover == residentMoveTakeoverHeld && resident != nil && resident.ResidentId == movedResidentId {
				select {
				case <-self.ctx.Done():
					return
				case <-reconnect.After():
				}
				continue
			}
		}
		if resident != nil && 0 < len(resident.ResidentInternalPorts) {
			headerCopy := self.header
			headerCopy.ClientId = self.clientId
			headerCopy.ResidentId = resident.ResidentId
			// A resident in this process takes the transport in process, with
			// the accept path's checks, instead of a socket back into this
			// process (resident_local_transport.go).
			if link := self.exchange.attachLocalTransport(self.ctx, headerCopy); link != nil {
				if self.runLocal(link) == localTransportDetachDisabled {
					// The switch detached a link to a resident that still serves:
					// redial it over the exchange now, with no reconnect wait and no
					// replacement nomination.
					select {
					case <-self.ctx.Done():
						return
					default:
					}
					continue
				}
			} else {
				port := resident.ResidentInternalPorts[rand.IntN(len(resident.ResidentInternalPorts))]
				exchangeConnection, err := newExchangeConnectionFrom(
					self.ctx,
					self.exchange.host,
					headerCopy,
					resident.ResidentHost,
					port,
					self.exchange.routes,
					self.exchange.settings,
				)

				if err != nil {
					if glog.V(1) {
						glog.Infof("[rt]exchange connection error %s->%s@%s:%d = %s\n", self.clientId, resident.ResidentId, resident.ResidentHost, port, err)
					}
				}

				if err == nil {
					c := func() {
						handle(exchangeConnection)
					}
					if glog.V(2) {
						server.Trace(
							fmt.Sprintf("[rt]exchange connection %s->%s@%s:%d", self.clientId, resident.ResidentId, resident.ResidentHost, port),
							c,
						)
					} else {
						c()
					}
				}
			}
		}

		if resident == nil && !skippedReconnectWait {
			// there is no resident to reconnect to, so nominate immediately
			// rather than waiting the reconnect timeout. This is the common
			// cold-connect path. `skippedReconnectWait` bounds the skip to
			// every other iteration, so a repeatedly failing nomination still
			// backs off below.
			skippedReconnectWait = true
			select {
			case <-self.ctx.Done():
				return
			default:
			}
		} else {
			skippedReconnectWait = false
			select {
			case <-self.ctx.Done():
				return
			case <-reconnect.After():
			}
		}

		var residentIdToReplace *server.Id
		if resident != nil {
			residentIdToReplace = &resident.ResidentId
		}

		c := func() bool {
			nominated, clientLimitExceeded, _ := self.exchange.nominateLocalResident(
				self.ctx,
				self.clientId,
				self.instanceId,
				residentIdToReplace,
				residentNominationArgs{
					provideIntent: self.admission.ProvideIntent,
				},
			)
			if clientLimitExceeded && self.admission.ClientLimitExceeded != nil {
				// the connection closes with the signal; until then this keeps
				// retrying at the reconnect pace
				self.admission.ClientLimitExceeded()
			}
			return nominated
		}
		if glog.V(2) {
			server.TraceWithReturn(
				fmt.Sprintf("[rt]nominate %s", self.clientId),
				c,
			)
		} else {
			c()
		}
	}
}

func (self *ResidentTransport) IsDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

func (self *ResidentTransport) Done() <-chan struct{} {
	return self.ctx.Done()
}

// sendReceivedMessage admits one complete edge-carrier message using the
// delivery contract of the physical lane that produced it.
func (self *ResidentTransport) sendReceivedMessage(
	ctxDone <-chan struct{},
	message []byte,
	reliability connect.CarrierReliability,
) pooledMessageSendResult {
	if !self.sendAdmission.start() {
		connect.MessagePoolReturn(message)
		return pooledMessageSendDone
	}
	defer self.sendAdmission.done()
	if receiveForTest := self.exchange.settings.receiveUnreliableForTest; receiveForTest != nil &&
		reliability == connect.CarrierReliabilityUnreliable {
		return receiveForTest(self, message)
	}
	return sendPooledReceive(
		ctxDone,
		self.Done(),
		self.send,
		message,
		reliability,
		self.beforeReliableReceiveWaitForTest,
	)
}

func (self *ResidentTransport) Close() {
	self.sendAdmission.close()
	self.cancel()
	self.sendAdmission.wait()
	returnQueuedPooledMessages(self.send)
}

func (self *ResidentTransport) Cancel() {
	self.cancel()
}

type ResidentForward struct {
	ctx           context.Context
	cancel        context.CancelFunc
	sendAdmission pooledMessageSendAdmission

	exchange *Exchange

	clientId server.Id

	send *messageQueue

	// activity is tracked with an atomic, not a mutex, so UpdateActivity is
	// lock-free on the per-frame forward path. A mark can be behind its
	// activity (resident_activity_clock.go).
	lastActivityNanos activityTime

	// What the mover's affinity reads (move_affinity.go): the host of the
	// destination's exchange this forward last reached over a socket, nil
	// before its first socket and while it delivers in process; the payload
	// bytes it has delivered to sockets; and that count as the last affinity
	// read saw it. Atomics, so the per-frame path takes no lock.
	socketHost          atomic.Pointer[string]
	socketByteCount     atomic.Uint64
	socketByteCountSeen atomic.Uint64

	// What the forward took since its sum was last handed on, for a sidecar's
	// client as the source (resident_forward_carried.go). Set before the
	// forward is published, then read only.
	countsCarried    bool
	carriedByteCount atomic.Int64
	// What the forward still takes while the pair's network has nothing left to
	// pay its relayed bytes with, nil for everything.
	trickle atomic.Pointer[forwardTrickle]
}

func NewResidentForward(
	ctx context.Context,
	exchange *Exchange,
	clientId server.Id,
) *ResidentForward {
	cancelCtx, cancel := context.WithCancel(server.WithoutPostgres(ctx))
	transport := &ResidentForward{
		ctx:      cancelCtx,
		cancel:   cancel,
		exchange: exchange,
		clientId: clientId,
		send:     newMessageQueue(exchange.settings.ForwardBufferSize),
	}
	transport.lastActivityNanos.Store(time.Now().UnixNano())
	return transport
}

func (self *ResidentForward) Run() {
	self.runWithResidentLookup(model.GetResidentForClient)
}

// Keep resident discovery at the forward owner; the argument permits isolated
// lifecycle tests without a shared global hook or a live Redis connection.
func (self *ResidentForward) runWithResidentLookup(
	lookup func(context.Context, server.Id, time.Duration) *model.NetworkClientResident,
) {
	// A disconnected forward owns at most one dequeued packet while looking
	// for its destination. No packet means no reason to refresh or redial a
	// departed resident. The idle reaper remains the lifetime authority.
	var pending []byte
	var hasPending bool
	defer func() {
		if hasPending {
			self.releasePayload(pending)
		}
		self.sendAdmission.close()
		self.cancel()
		self.sendAdmission.wait()
		self.drainPayloads()
	}()

	handle := func(connection *ExchangeConnection) {
		handleCtx, handleCancel := context.WithCancel(self.ctx)
		var workers sync.WaitGroup
		defer func() {
			handleCancel()
			connection.Close()
			workers.Wait()
		}()
		workers.Add(1)
		go server.HandleError(func() {
			defer workers.Done()
			defer handleCancel()
			select {
			case <-handleCtx.Done():
			case <-connection.Done():
			}
		})

		// write
		writeTimer := time.NewTimer(0)
		defer writeTimer.Stop()
		for {
			var message []byte
			if hasPending {
				message, pending, hasPending = pending, nil, false
			} else {
				next, result := self.send.receiveWait(handleCtx.Done())
				if result != messageQueueReceived {
					return
				}
				message = next
			}
			// Capture the scalar charge while this stage still owns the frame.
			// sendMessage consumes this exact owner on every outcome.
			messageByteCount := len(message)
			ledger := self.exchange.residentPayloadLedger()
			var charge residentPayloadCharge
			if ledger != nil {
				charge = payloadCharge(message)
			}
			sendResult := connection.sendMessage(
				handleCtx.Done(), message, writeTimer, self.exchange.settings.WriteTimeout,
			)
			if ledger != nil {
				ledger.update(residentPayloadForwardOutput, self.clientId[15], charge, false)
			}
			if sendResult == pooledMessageSendDelivered {
				self.socketByteCount.Add(uint64(messageByteCount))
			}
			if sendResult == pooledMessageSendDropped {
				recordReceiveQueueDrop(receiveQueueBoundaryExchangeForwardSend, messageByteCount)
				if glog.V(1) {
					glog.Infof("[rf]drop saturated exchange %s->\n", self.clientId)
				}
			}
			if !pooledMessageSendKeepsGeneration(sendResult) {
				return
			}
		}
	}

	initialLookup := true
	for {
		if !hasPending {
			message, result := self.send.receiveWait(self.ctx.Done())
			if result != messageQueueReceived {
				return
			}
			pending, hasPending = message, true
		}
		// A ready queue must not win over a completed owner and start fresh I/O.
		if self.ctx.Err() != nil {
			return
		}
		reconnect := connect.NewReconnect(self.exchange.settings.ExchangeReconnectAfterErrorTimeout)
		resident := defaultResidentForwardLookupMetrics.observe(initialLookup, hasPending || self.send.len() > 0, func() *model.NetworkClientResident {
			// Pending traffic must not prolong a departed registration.
			return lookup(self.ctx, self.clientId, 0)
		})
		initialLookup = false
		if resident != nil && 0 < len(resident.ResidentInternalPorts) {
			header := ExchangeHeader{
				ClientId:   self.clientId,
				ResidentId: resident.ResidentId,
				Op:         ExchangeOpForward,
			}
			// A destination resident in this process takes the forward in
			// process, with the accept path's checks, instead of a socket back
			// into this process (resident_local_forward.go).
			if link := self.exchange.attachLocalForward(self.ctx, header); link != nil {
				// in process: nothing for the affinity to move toward
				self.socketHost.Store(nil)
				if self.runLocal(link, &pending, &hasPending) == localTransportDetachDisabled {
					// The switch detached a link to a resident that still serves:
					// the next message dials it over the exchange, with no
					// reconnect wait. The loop's head checks the forward's end.
					continue
				}
			} else {
				if beforeDial := self.exchange.beforeForwardDialForTest; beforeDial != nil {
					beforeDial(header)
				}
				port := resident.ResidentInternalPorts[rand.IntN(len(resident.ResidentInternalPorts))]
				exchangeConnection, err := newExchangeConnectionFrom(
					self.ctx,
					self.exchange.host,
					header,
					resident.ResidentHost,
					port,
					self.exchange.routes,
					self.exchange.settings,
				)
				if err != nil {
					if glog.V(1) {
						glog.Infof("[rf]exchange connection error %s->%s@%s:%d = %s\n", self.clientId, resident.ResidentId, resident.ResidentHost, port, err)
					}
				}
				if err == nil {
					socketHost := resident.ResidentHost
					self.socketHost.Store(&socketHost)
					c := func() {
						handle(exchangeConnection)
					}
					if glog.V(2) {
						server.Trace(
							fmt.Sprintf("[rf]exchange connection %s->%s@%s:%d", self.clientId, resident.ResidentId, resident.ResidentHost, port),
							c,
						)
					} else {
						c()
					}
				}
			}
		}
		select {
		case <-self.ctx.Done():
			return
		case <-reconnect.After():
		}
	}
}

// The payload bytes this forward delivered to exchange sockets since the last
// call, and the host it last reached over a socket, which is empty when it has
// reached none or now delivers in process. The mover's snapshot is the one
// caller (Resident.moveCandidate), once a tick.
func (self *ResidentForward) takeSocketAffinity() (host string, byteCount uint64) {
	count := self.socketByteCount.Load()
	seen := self.socketByteCountSeen.Swap(count)
	if count <= seen {
		return "", 0
	}
	if socketHost := self.socketHost.Load(); socketHost != nil {
		host = *socketHost
	}
	return host, count - seen
}

func (self *ResidentForward) UpdateActivity() bool {
	select {
	case <-self.ctx.Done():
		return false
	default:
		self.exchange.activityClock.mark(&self.lastActivityNanos)
		return true
	}
}

// How long the forward may still stay idle, not positive once it expires.
func (self *ResidentForward) idleRemaining() time.Duration {
	return self.exchange.activityClock.idleRemaining(&self.lastActivityNanos, self.exchange.settings.ForwardIdleTimeout)
}

func (self *ResidentForward) CancelIfIdle() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
	}

	if self.idleRemaining() <= 0 {
		self.cancel()
		return true
	}
	return false
}

// Owns idle expiry independently from socket liveness. Forward activity is
// payload admission; exchange keepalives do not extend this deadline. The
// wait is on the exchange's timer sweep and its activity clock, so expiry comes
// at the idle deadline or at most two sweep ticks after it, never before
// (LBALTOPT2.md §8.1).
func (self *ResidentForward) runIdleWatcher(sourceId server.Id) {
	timer := self.exchange.timerSweep.NewTimer(self.exchange.settings.ForwardIdleTimeout)
	defer timer.Stop()
	for {
		if self.CancelIfIdle() {
			if glog.V(1) {
				glog.Infof("[rf]idle %s->%s\n", sourceId, self.clientId)
			}
			return
		}
		// Activity can move the deadline after the prior timer was armed.
		// Recheck then wait only for the remaining existing idle allowance.
		timer.Reset(max(0, self.idleRemaining()))
		select {
		case <-self.Done():
			return
		case <-timer.C:
		}
	}
}

func (self *ResidentForward) IsDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

func (self *ResidentForward) Done() <-chan struct{} {
	return self.ctx.Done()
}

func (self *ResidentForward) Close() {
	self.sendAdmission.close()
	self.cancel()
	self.sendAdmission.wait()
	self.drainPayloads()
}

func (self *ResidentForward) Cancel() {
	self.cancel()
}

type Resident struct {
	ctx    context.Context
	cancel context.CancelFunc

	exchange *Exchange

	clientId   server.Id
	instanceId server.Id
	residentId server.Id

	// set when the client is a top-level client of its network.
	// Top-level clients are registered in the network peer registry and
	// receive network peer updates (see model/peer_model.go).
	peerNetworkId    *server.Id
	sessionNetworkId *server.Id
	// the initial peer registration, captured at create
	peerProfile *model.NetworkPeer
	// the peer category. Proxy clients are registered for counting but get no
	// peer subscription and never appear in the peer list.
	peerCategory model.NetworkPeerCategory
	// the client's §7.4 marks, read with the profile while push is on; a
	// strict_exp client's resident hosts a publisher (sidecar_publisher.go)
	sidecarPushMarks model.SidecarPushMarks
	// set when the client is a sidecar's own and sidecar clients are counted
	// (model.CountsAsSidecarClient) as the resident is built: its network,
	// whose connected sidecar set the poll heartbeats it in
	sidecarCountNetworkId *server.Id
	// the expiry, unix ms, of the client's entry in that set as the gate or
	// this resident's poll last left it; 0 for none. The poll puts back an
	// entry lost before it and admits again one that lapsed, and the close
	// removes the entry only while it still holds it
	sidecarCountExpiryMs atomic.Int64
	// the network whose hosted proxy registry holds the concurrent client hold
	// this resident's nomination's gate wrote or kept (model.AdmitNetworkPeer),
	// nil for none, and the hold's expiry, unix ms, as the gate left it. The
	// close removes the hold only while it still holds that expiry. Set before
	// the resident is published, then read only.
	peerHoldNetworkId *server.Id
	peerHoldExpiryMs  int64

	// the client id in the resident is always `connect.ControlId`
	client                  *connect.Client
	residentContractManager *residentContractManager
	residentController      *residentController

	// stateLock guards the transports and forwards maps. It is an RWMutex because
	// the worker's per-frame forward lookup is a read; only forward
	// create/replace and transport add/remove take the write lock.
	stateLock sync.RWMutex

	transports map[*clientTransport]bool
	// when the client's side closed the connection that ended last, zero once
	// another is attached or ended otherwise (resident_client_left.go)
	clientLeftTime time.Time
	// a coalesced signal that clientLeftTime was set, for the idle watcher
	clientLeftWake chan struct{}
	// a coalesced signal that the transports changed, for the observed
	// addresses listener (resident_observed_addresses.go)
	observedAddressesKick chan struct{}

	// destination id -> forward
	forwards map[server.Id]*ResidentForward

	// forwardWorkerLock closes admission before CloseAndWait joins every
	// exchange-forward Run loop that can own a pooled transfer frame.
	forwardWorkerLock    sync.Mutex
	forwardWorkersClosed bool
	forwardWorkers       sync.WaitGroup

	// Client callbacks only validate and offer borrowed input to these bounded
	// queues. The control owner may use durable storage; forward workers use
	// Redis allowance and may block as senders without parking shared receive.
	controlIngressAdmission pooledMessageSendAdmission
	forwardIngressAdmission pooledMessageSendAdmission
	controlIngress          *residentIngressQueue[[]*protocol.Frame]
	// closed once nothing can add to controlIngress: the internal client has
	// ended, and with it every receive sequence that delivers and acknowledges
	controlIngressEnded   chan struct{}
	controlIngressEndOnce sync.Once
	forwardIngress        []residentForwardIngressShard
	callbackWorkers       sync.WaitGroup
	closeOnce             sync.Once

	controlLimiter *limiter

	// activity is tracked with an atomic, not stateLock, so UpdateActivity is
	// lock-free on the per-frame inbound and forward paths. A mark can be
	// behind its activity (resident_activity_clock.go).
	lastActivityNanos activityTime
	// transports, and forwards to this resident, attached in process
	// (resident_local_transport.go, resident_local_forward.go). While any is
	// attached the resident is active, as an exchange socket's pings kept it:
	// a transport's in both directions, and a forward's dialer's pings.
	localAttachments atomic.Int64

	// set when the teardown is caused by a server drain / migrate rather than
	// a client disconnect. The cleanup then skips the peer disconnect marker:
	// the member registration ttl converts a non-returning client to a
	// disconnect anyway, and a returning client refreshes the entry with no
	// visible blip (CONNECTDRAIN2.md §3.2)
	drained atomic.Bool
	// set when a move retires the resident: another resident took over, or a
	// compulsory deadline closed the client. The teardown skips the peer
	// disconnect marker as for drained (MOVE.md §5.7)
	moved atomic.Bool

	// when this exchange created the resident
	createTime time.Time
	// the highest move version any of the client's transports declared over
	// the resident's life (MOVE.md D2)
	moveVersion atomic.Uint32
	// the client's open stream hops, from the latest stream snapshot
	streamHopCount atomic.Int64
	// the outstanding move of this resident, or nil (resident_move.go)
	move atomic.Pointer[residentMove]
	// the move whose intent this resident took over by; zero for an ordinary
	// nomination. Set before the resident is published, then read only.
	arrivedMoveId server.Id

	clientReceiveUnsub func()
	clientForwardUnsub func()

	// Nil in production; tests use this barrier after forward cancellation and
	// immediately before teardown joins the active consumer.
	beforeForwardCloseJoinForTest func()
	// Nil in production; tests receive what AddForward's queues deliver, from
	// an accepted forward socket or an in-process forward link, in place of
	// the internal client's forward. It takes a message on true, as
	// Client.ForwardWithTimeout does.
	forwardReceiveForTest func(context.Context, []byte) bool
	// Nil in production; forward tests force cleanup immediately after launch.
	afterForwardWorkersStartedForTest func(*ResidentForward)
	// Nil in production; tests observe the exact internal-client join boundary.
	beforeClientCloseJoinForTest func()
	// Nil in production; tests pause lazy shard construction before its worker
	// is registered, while the callback still owns forward admission.
	beforeForwardIngressWorkerStartForTest func()
	// Nil in production; tests capture the exact listener frame before its
	// ownership is offered to the internal client.
	beforeListenerFrameSendForTest func(*protocol.Frame)
	// Nil in production, where a lapsed stream's hop is removed from the
	// client's hop set in Redis (model.RemoveLapsedStreamHop); tests note it.
	removeLapsedStreamHopForTest func(model.StreamHop)
	// Nil in production; tests observe construction and joined shutdown of the
	// stream-hop listener owned by Run.
	afterStreamHopListenerStartForTest     func(*model.StreamHopListener)
	afterStreamHopListenerCloseWaitForTest func()
	// Observes the publishing worker's completion channel before the Run join.
	beforeStreamAuthorizationJoinForTest func(<-chan struct{})

	// streamHopListener *model.StreamHopListener
}

func NewResident(
	ctx context.Context,
	exchange *Exchange,
	clientId server.Id,
	instanceId server.Id,
	residentId server.Id,
) *Resident {
	return newResidentDuringAdmission(ctx, nil, exchange, clientId, instanceId, residentId)
}

// Construction follows the caller until its owner can publish the resident.
// After return, the exchange is the resident's sole lifetime parent.
func newResidentDuringAdmission(
	ctx context.Context,
	admissionCtx context.Context,
	exchange *Exchange,
	clientId server.Id,
	instanceId server.Id,
	residentId server.Id,
) *Resident {
	glog.V(1).Infof("[r]create")

	cancelCtx, cancel := context.WithCancel(ctx)
	if admissionCtx != nil {
		stopAdmissionCancel := context.AfterFunc(admissionCtx, cancel)
		defer stopAdmissionCancel()
		if admissionCtx.Err() != nil {
			cancel()
		}
	}

	// use a tag with the client so that the logging does not show up as the control id
	clientTag := fmt.Sprintf("c(%s)", clientId.String())
	clientSettings := exchange.residentClientSettings()
	client := connect.NewClientWithTag(cancelCtx, connect.ControlId, clientTag, connect.NewNoContractClientOob(), clientSettings)

	// no contract is required between the platform and client
	// because the platform creates the contracts for the client
	client.ContractManager().AddNoContractPeer(connect.Id(clientId))

	residentContractManager := newResidentContractManager(
		cancelCtx,
		cancel,
		clientId,
		exchange.settings,
	)
	residentContractManager.refreshers = exchange.contractRefreshers

	// a contract this resident's client closes drops the pair's cached packet
	// allowance in this process's residents of it (dropContractAllowance)
	residentController := newResidentController(
		model.WithContractHoleRevocationListener(
			model.WithContractOriginNotifications(cancelCtx, exchange.contractOriginNotifications),
			exchange.dropContractAllowance,
		),
		clientId,
		residentContractManager,
		exchange.settings,
	)

	resident := &Resident{
		ctx:                     cancelCtx,
		cancel:                  cancel,
		exchange:                exchange,
		clientId:                clientId,
		instanceId:              instanceId,
		residentId:              residentId,
		client:                  client,
		residentContractManager: residentContractManager,
		residentController:      residentController,
		transports:              map[*clientTransport]bool{},
		clientLeftWake:          make(chan struct{}, 1),
		observedAddressesKick:   make(chan struct{}, 1),
		forwards:                map[server.Id]*ResidentForward{},
		controlLimiter:          newLimiter(cancelCtx, exchange.settings.ControlMinTimeout),
		createTime:              time.Now(),
	}
	resident.lastActivityNanos.Store(time.Now().UnixNano())
	constructed := false
	defer func() {
		if !constructed {
			// No owner has received this resident yet. A profile lookup panic
			// must join its client and detached controller before unwinding.
			if err := resident.CloseAndWait(context.Background()); err != nil {
				glog.Errorf("[r]aborted construction close wait = %s\n", err)
			}
		}
	}()

	// only top-level clients are network peers and get peer subscriptions. A
	// network past the peer list's size (`peersEnabled` false) lists none:
	// its peer replay and event fan-out would scale with the connected
	// top-level client count. Its clients are registered all the same, but
	// unlisted, since every connected client counts toward its plan's limit;
	// on an Embed plan only its provider installs are
	// (model.NetworkPeerRegistryCategory).
	if beforeProfile := exchange.beforeResidentProfileForTest; beforeProfile != nil {
		beforeProfile(resident)
	}
	networkId, topLevel, category, peerProfile, peersEnabled, pushMarks := exchange.loadResidentProfile(cancelCtx, clientId)
	resident.sidecarPushMarks = pushMarks
	if networkId != (server.Id{}) {
		resident.sessionNetworkId = &networkId
		// a sidecar's own client is counted in the connected sidecar set,
		// child or top-level, whatever its category; its window and forwarding
		// clients, strict_exp by inheritance, never do, so the sidecar
		// counts once (DESIGN.md 20.8)
		if pushMarks.StrictExp && model.CountsAsSidecarClient(cancelCtx, clientId) {
			resident.sidecarCountNetworkId = &networkId
		}
	}
	if topLevel && peerProfile != nil {
		if peerCategory, registered := model.NetworkPeerRegistryCategory(cancelCtx, networkId, category, peersEnabled); registered {
			resident.peerNetworkId = &networkId
			resident.peerProfile = peerProfile
			resident.peerCategory = peerCategory
		}
	}
	resident.startClientCallbackWorkers()

	clientReceiveUnsub := client.AddReceiveCallback(resident.handleClientReceive)
	resident.clientReceiveUnsub = clientReceiveUnsub

	clientForwardUnsub := client.AddForwardCallback(resident.handleClientForward)
	resident.clientForwardUnsub = clientForwardUnsub

	/*
			// each hop on the stream receives this to configure its state,
		// including the first and last hops
		// this is sent each time a stream contract is created
		message StreamOpen {
		    // ulid
		    optional bytes source_id = 2;
		    // ulid
		    optional bytes destination_id = 1;
		    // ulid
		    bytes stream_id = 3;
		}

		// each hop on the stream receives this to configure its state
		// this is sent when all open contracts for the stream are closed
		message StreamClose {
		    // ulid
		    bytes stream_id = 3;
		}

		message StreamReset {
		    repeated StreamOpen streams = 1;
		}
	*/

	// go server.HandleError(resident.clientForward, cancel)
	if 0 < exchange.settings.ExchangeChaosSettings.ResidentShutdownPerSecond {
		go server.HandleError(resident.chaos, cancel)
	}

	constructed = true
	return resident
}

type residentForwardIngress struct {
	path               connect.TransferPath
	transferFrameBytes []byte
}

// One destination-stable callback lane. Its queue and sole consumer are
// created together on first use; startOnce publishes the queue to concurrent
// callbacks without multiplying the configured aggregate capacity.
type residentForwardIngressShard struct {
	startOnce sync.Once
	queue     *residentIngressQueue[residentForwardIngress]
}

func shareResidentControlFrames(frames []*protocol.Frame) []*protocol.Frame {
	shared := make([]*protocol.Frame, len(frames))
	for frameIndex, frame := range frames {
		shared[frameIndex] = &protocol.Frame{
			MessageType:  frame.MessageType,
			MessageBytes: connect.MessagePoolShareReadOnly(frame.MessageBytes),
			Raw:          frame.Raw,
		}
	}
	return shared
}

func returnResidentControlFrames(frames []*protocol.Frame) {
	for _, frame := range frames {
		connect.MessagePoolReturn(frame.MessageBytes)
	}
}

func residentControlFrameByteCount(frames []*protocol.Frame) int {
	byteCount := 0
	for _, frame := range frames {
		byteCount += len(frame.MessageBytes)
	}
	return byteCount
}

// Returns every control-frame owner left after producers and the consumer have
// joined. Queues remain open so an admitted callback can never send on a
// closed queue during teardown.
func returnReadyResidentControlIngress(queue *residentIngressQueue[[]*protocol.Frame]) {
	for {
		frames, ok := queue.tryReceive()
		if !ok {
			return
		}
		returnResidentControlFrames(frames)
	}
}

// Returns every forward-frame owner left after producers and the consumer have
// joined. The final owner can arrive after cancellation won the worker select.
func returnReadyResidentForwardIngress(queue *residentIngressQueue[residentForwardIngress]) {
	for {
		message, ok := queue.tryReceive()
		if !ok {
			return
		}
		connect.MessagePoolReturn(message.transferFrameBytes)
	}
}

// Starts the ordered control consumer and installs lightweight descriptors for
// destination-stable forward shards. Each forward queue and sole consumer are
// started lazily by an admitted callback; cancellation leaves queues open.
// The queues allocate as they fill (residentIngressQueue).
func (self *Resident) startClientCallbackWorkers() {
	settings := self.exchange.settings
	self.controlIngress = newResidentIngressQueue[[]*protocol.Frame](settings.ResidentControlQueueSize)
	self.controlIngressEnded = make(chan struct{})

	shardCount := max(1, settings.ResidentForwardQueueShardCount)
	self.forwardIngress = make([]residentForwardIngressShard, shardCount)

	self.callbackWorkers.Add(1)
	residentCallbackWorkersGauge.Inc()
	// A raise cancels the resident, so its client reconnects to a fresh one
	// instead of keeping a resident whose control frames nothing consumes.
	// The consumer's only cancellation is the resident's own, since the
	// detached controller closes after this consumer joins.
	go server.HandleError(func() {
		defer self.callbackWorkers.Done()
		defer residentCallbackWorkersGauge.Dec()
		self.runClientControlIngress()
	}, self.cancel)
}

func (self *Resident) runClientControlIngress() {
	defer self.drainControlPayloads()
	handle := func(frames []*protocol.Frame) {
		defer self.releaseControlPayload(frames)
		self.controlLimiter.delay()
		if err := self.residentController.HandleControlFrames(frames); err != nil {
			if glog.V(1) {
				glog.Infof("[rr]control error = %s\n", err)
			}
		}
	}
	// The receive callback returns after enqueue and the transfer layer can
	// then ACK. The client's receive sequences still deliver, and ACK, what
	// they hold after the resident is canceled, so the cancellation does not end
	// the consumer. Only the end of the client does: CloseAndWait joins it,
	// fences the producers, and keeps the detached controller alive until this
	// consumer has applied the finite tail.
	for {
		select {
		case frames := <-self.controlIngress.head():
			self.controlIngress.received()
			handle(frames)
		case <-self.controlIngressEnded:
			for {
				frames, ok := self.controlIngress.tryReceive()
				if !ok {
					return
				}
				handle(frames)
			}
		}
	}
}

// Starts one callback shard at most once. The caller must hold a successful
// forwardIngressAdmission until this returns: CloseAndWait relies on that
// producer fence to put every callbackWorkers.Add before callbackWorkers.Wait.
func (self *Resident) startClientForwardIngress(shardIndex int) *residentIngressQueue[residentForwardIngress] {
	shard := &self.forwardIngress[shardIndex]
	shard.startOnce.Do(func() {
		select {
		case <-self.ctx.Done():
			return
		default:
		}
		if self.beforeForwardIngressWorkerStartForTest != nil {
			self.beforeForwardIngressWorkerStartForTest()
		}
		shardCount := len(self.forwardIngress)
		totalCapacity := max(0, self.exchange.settings.ResidentForwardQueueSize)
		shardCapacity := totalCapacity / shardCount
		if shardIndex < totalCapacity%shardCount {
			shardCapacity++
		}
		queue := newResidentIngressQueue[residentForwardIngress](shardCapacity)
		shard.queue = queue
		self.callbackWorkers.Add(1)
		residentCallbackWorkersGauge.Inc()
		// A raise cancels the resident, so its client reconnects to a fresh
		// one instead of keeping a resident that refuses every forward to the
		// shard's destinations. The consumer runs on the resident's context,
		// and a forward's own cancellation stays inside its forward worker.
		go server.HandleError(func() {
			defer self.callbackWorkers.Done()
			defer residentCallbackWorkersGauge.Dec()
			self.runClientForwardIngress(queue)
		}, self.cancel)
	})
	return shard.queue
}

func (self *Resident) runClientForwardIngress(queue *residentIngressQueue[residentForwardIngress]) {
	defer self.drainForwardIngress(queue)
	for {
		select {
		case <-self.ctx.Done():
			return
		default:
		}
		select {
		case <-self.ctx.Done():
			return
		case message := <-queue.head():
			queue.received()
			if h1RelayLineageTraceEnabled {
				beginH1RelayLineage("resident_forward_dequeue", self.clientId, server.Id(message.path.DestinationId), message.transferFrameBytes, queue.len(), queue.capacity())
			}
			self.processClientForward(message.path, message.transferFrameBytes)
		}
	}
}

func (self *Resident) chaos() {
	defer self.Cancel()
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}

		bs := make([]byte, 1)
		cryptorand.Read(bs)
		b := int(bs[0])
		c := int(256.0 * self.exchange.settings.ExchangeChaosSettings.ResidentShutdownPerSecond)

		if b < c {
			glog.Infof("[chaos][%s]%d <> %d\n", self.residentId, b, c)
			return
		}
	}
}

// streamHopToProtocol converts a model stream hop to the client's
// `StreamOpen` form (nil source/destination stay unset)
func streamHopToProtocol(hop model.StreamHop) *protocol.StreamOpen {
	streamOpen := &protocol.StreamOpen{
		StreamId: hop.StreamId().Bytes(),
	}
	if sourceId := hop.SourceId(); sourceId != nil {
		streamOpen.SourceId = sourceId.Bytes()
	}
	if destinationId := hop.DestinationId(); destinationId != nil {
		streamOpen.DestinationId = destinationId.Bytes()
	}
	return streamOpen
}

// streamHopsToReset builds the authoritative stream snapshot for a client: a
// `StreamReset` listing the current hops. A reconcile-style client keeps the
// relisted streams alive; an older client cancels-and-reopens
func streamHopsToReset(hops []model.StreamHop) *protocol.StreamReset {
	streams := []*protocol.StreamOpen{}
	for _, hop := range hops {
		streams = append(streams, streamHopToProtocol(hop))
	}
	return &protocol.StreamReset{
		Streams: streams,
	}
}

func (self *Resident) Run() {
	defer self.cancel()
	// the addresses the client's transports connect from
	// (resident_observed_addresses.go); a transport attached before Run left
	// its kick in the signal's buffer
	observedAddressesListener := newResidentObservedAddressesListener(
		self.ctx,
		self.observedAddresses,
		self.sendListenerFrame,
		self.observedAddressesKick,
	)
	defer observedAddressesListener.CloseAndWait()
	if self.exchange.keyEventSubscriber != nil && self.sessionNetworkId != nil {
		networkId := *self.sessionNetworkId
		hints := make(chan *protocol.NetworkSessionsChanged, 1)
		remove := self.exchange.keyEventSubscriber.AddSessionListener(networkId, nil, func(hint *protocol.NetworkSessionsChanged) {
			select {
			case hints <- hint:
			default:
			}
		})
		defer remove()
		go func() {
			for {
				select {
				case <-self.ctx.Done():
					return
				case hint := <-hints:
					self.sendListenerFrame(connect.RequireToFrameWithDefaultProtocolVersion(hint))
				}
			}
		}()
	}

	// the initial stream state is sent as a `StreamReset` with the full hop
	// snapshot from the listener's first read (below), NOT an eager empty
	// reset: a client with a reconcile-style reset handler keeps its relisted
	// streams (and their p2p transports) alive across a resident migration
	// (CONNECTDRAIN2.md §3.3). An older client cancels-and-reopens on the
	// reset, which matches the previous empty-reset behavior.
	// Subsequent hop changes are sent incrementally (open/close), identical
	// for both client generations.
	// Lease publication is separate from the registry listener: its bounded
	// I/O cannot block Redis key-event dispatch or the stream lifecycle owner.
	hopSnapshots := make(chan []model.StreamHop, 1)
	streamAuthorizationsDone := make(chan struct{})
	go func() {
		defer close(streamAuthorizationsDone)
		self.runStreamAuthorizations(hopSnapshots)
	}()
	streamHopListener := model.NewStreamHopListener(self.ctx, self.clientId, func(event *model.StreamHopEvent) {
		self.streamHopCount.Store(int64(len(event.StreamHops)))
		snapshot := append([]model.StreamHop(nil), event.StreamHops...)
		select {
		case hopSnapshots <- snapshot:
		default:
			select {
			case <-hopSnapshots:
			default:
			}
			select {
			case hopSnapshots <- snapshot:
			default:
			}
		}
	}, self.exchange.streamHopsPollInterval(), self.exchange.listenerFullReadEvery(), self.timerSweep())

	if self.afterStreamHopListenerStartForTest != nil {
		self.afterStreamHopListenerStartForTest(streamHopListener)
	}
	defer func() {
		streamHopListener.CloseAndWait()
		// No listener can enqueue again. Cancellation releases bounded grant
		// reads and sends; the external Run owner joins the publishing worker.
		self.cancel()
		if self.beforeStreamAuthorizationJoinForTest != nil {
			self.beforeStreamAuthorizationJoinForTest(streamAuthorizationsDone)
		}
		<-streamAuthorizationsDone
		if self.afterStreamHopListenerCloseWaitForTest != nil {
			self.afterStreamHopListenerCloseWaitForTest()
		}
	}()
	if self.exchange.keyEventSubscriber != nil {
		// key events are the live delivery; the poll above is the corrective
		// backstop (PEERSSTREAMS2.md). The corrective cadence is minutes, so
		// registration forces the initial full read immediately.
		removeHopListener := self.exchange.keyEventSubscriber.AddHopListener(self.clientId, streamHopListener)
		defer removeHopListener()
		streamHopListener.Resync()

		// the client's close requests (CLIENTCLOSE.md). Requests added before
		// this registration had no listener, so it takes once now.
		closeListener := newClientCloseListener(self.ctx, self.clientId, self.sendListenerFrame, self.exchange.settings)
		defer closeListener.CloseAndWait()
		removeCloseListener := self.exchange.keyEventSubscriber.AddCloseListener(self.clientId, closeListener)
		defer removeCloseListener()
		closeListener.Kick()

		// a sidecar's client hears its hints (§6.8), until the resident ends
		stopSidecarPublisher := self.startSidecarPublisher()
		defer stopSidecarPublisher()
		// the webrtc extender carrier's offers the prober relays to the
		// client (connect/EXTENDER.md S8, extender_webrtc_relay.go), woken on
		// this process's offer channel. An offer added before this
		// registration had no listener, so it takes once now; the listener
		// holds no goroutine while it has nothing to relay
		relayListener := newExtenderWebRtcRelayListener(
			self.ctx,
			self.clientId,
			&self.exchange.settings.ExtenderWebRtcRelay,
			self.exchange.extenderWebRtcRelaySlots,
			extenderWebRtcRelayRedisStore{},
			self.exchangeExtenderWebRtcOffer,
			time.Now,
		)
		defer relayListener.CloseAndWait()
		removeRelayListener := self.exchange.extenderWebRtcOfferWakes.AddListener(self.clientId, relayListener)
		defer removeRelayListener()
		relayListener.Kick()
	}

	// only top-level client-category peers get network peer updates.
	// The listener polls the per-network version counter and sends the
	// complete list on any change (PEERS2.md). Proxy and isolated clients
	// are counted but get no listener — a hosted device does not consume the
	// peer list, and an isolated client (ACL group "isolated") receives none.
	if self.exchange.settings.EnableNetworkPeers && self.peerNetworkId != nil && self.peerCategory == model.NetworkPeerCategoryClient {
		// §8.19's filter reads the network's view as it stands before the
		// listener's first delivery, so a change after it is seen below
		aclView := self.networkPeerAclView()
		networkPeerListener := model.NewNetworkPeerListener(
			self.ctx,
			*self.peerNetworkId,
			self.handleNetworkPeerEvent,
			self.exchange.networkPeersPollInterval(),
			self.exchange.listenerFullReadEvery(),
			self.timerSweep(),
		)
		defer networkPeerListener.CloseAndWait()
		if self.exchange.keyEventSubscriber != nil {
			// key events deliver per-peer deltas; the poll above is the
			// corrective backstop (PEERSSTREAMS2.md). The corrective cadence is
			// minutes, so registration forces the initial full read immediately.
			removePeerListener := self.exchange.keyEventSubscriber.AddPeerListener(*self.peerNetworkId, networkPeerListener)
			defer removePeerListener()
			networkPeerListener.Resync()
		}
		self.recheckNetworkPeerAcl(networkPeerListener, aclView)
		return
	}

	select {
	case <-self.ctx.Done():
	case <-self.client.Done():
	}
}

// the number of peers per `NetworkPeersUpdate` frame
const networkPeersUpdateBatchSize = 50

// handleNetworkPeerEvent translates peer registry events into control frames
// for the client, excluding the client itself from the peer list
func (self *Resident) handleNetworkPeerEvent(event *model.NetworkPeerEvent) {
	frames := []*protocol.Frame{}
	if event.NetworkPeerEventType == model.NetworkPeerEventTypeReset {
		frames = append(frames, connect.RequireToFrameWithDefaultProtocolVersion(&protocol.NetworkPeersReset{}))
	}

	peers := []*protocol.NetworkPeer{}
	flush := func() {
		if 0 < len(peers) {
			frames = append(frames, connect.RequireToFrameWithDefaultProtocolVersion(&protocol.NetworkPeersUpdate{
				Peers: peers,
			}))
			peers = []*protocol.NetworkPeer{}
		}
	}
	for _, peer := range self.networkPeersToSend(event.Peers) {
		if peer.ClientId == self.clientId {
			continue
		}
		peers = append(peers, networkPeerToProtocol(peer))
		if networkPeersUpdateBatchSize <= len(peers) {
			flush()
		}
	}
	flush()

	for _, frame := range frames {
		self.sendListenerFrame(frame)
	}
}

// §8.19's filter of the peers an event carries (ACL-M6-04): peers as they are
// where no contract gate is on or the network has no head row, today's exact
// path; else only the peers this client may reach in the network's verified
// state, and none when that state, or a fact the filter needs, cannot be read
// (model.FilterNetworkPeers). Runs on the listener's goroutine, never a
// packet's; the facts it reads are kept per process (model.GetNetworkPeerAclEnds).
func (self *Resident) networkPeersToSend(peers []*model.NetworkPeer) []*model.NetworkPeer {
	view := self.networkPeerAclView()
	if view.Listing == sidecar.AclPeerListingUnfiltered {
		return peers
	}
	ends := map[server.Id]*model.ProvideRelationshipAclEnd{}
	if view.Listing == sidecar.AclPeerListingFiltered {
		clientIds := make([]server.Id, 0, len(peers)+1)
		clientIds = append(clientIds, self.clientId)
		for _, peer := range peers {
			if peer.ClientId != self.clientId {
				clientIds = append(clientIds, peer.ClientId)
			}
		}
		var err error
		ends, err = model.GetNetworkPeerAclEnds(self.ctx, *self.peerNetworkId, clientIds)
		if err != nil {
			if glog.V(2) {
				glog.Infof("[r]%s peer facts unread, sending no peers: %v\n", self.clientId, err)
			}
			return []*model.NetworkPeer{}
		}
	}
	return model.FilterNetworkPeers(view, self.clientId, ends, peers, server.NowUtc())
}

// This resident's network's view as §8.19's filter reads it now: unfiltered
// where no contract gate is on.
func (self *Resident) networkPeerAclView() sidecar.AclPeerView {
	if self.peerNetworkId == nil {
		return sidecar.AclPeerViewWithoutPolicy()
	}
	return controller.NetworkPeerAclView(self.ctx, *self.peerNetworkId)
}

// Reads the network's view every NetworkPeerAclRecheckInterval until ctx ends,
// from memory, and when it differs from view, its listing, verified position or
// state moved, forces the listener's full read, which delivers the whole list
// again, filtered at the new state: a grant's activation or revocation reaches
// the list within §8.9's targets, though the registry did not change.
func (self *Resident) recheckNetworkPeerAcl(listener *model.NetworkPeerListener, view sidecar.AclPeerView) {
	for {
		changed := controller.AclContractGateChanges()
		var tick <-chan time.Time
		if interval := self.exchange.settings.NetworkPeerAclRecheckInterval; interval > 0 && controller.ActiveAclContractGate() != nil {
			tick = time.After(interval)
		}
		if next := self.networkPeerAclView(); next != view {
			view = next
			listener.Resync()
		}
		select {
		case <-self.ctx.Done():
			return
		case <-self.client.Done():
			return
		case <-changed:
		case <-tick:
		}
	}
}

// Exchanges one relayed webrtc extender carrier offer with the resident
// client (connect/EXTENDER.md S8): the internal client, whose id is the
// control id, sends it as a flagged `ExchangeSignals`, the way a peers update
// reaches the client, and waits under the offer's stream id for the answer of
// this client alone. The control id is a no-contract peer of every client,
// so neither direction needs a contract.
func (self *Resident) exchangeExtenderWebRtcOffer(
	ctx context.Context,
	offer webrtc.SessionDescription,
) (webrtc.SessionDescription, error) {
	return self.client.WebRtcManager().ExtenderCarrierExchanger(connect.Id(self.clientId)).ExchangeOffer(ctx, offer)
}

// Sends one listener-produced control frame to the resident client. A failed
// send leaves ownership with the caller, including when listener delivery
// loses the client-close race, so this boundary must return the pooled bytes.
func (self *Resident) sendListenerFrame(frame *protocol.Frame) {
	if self.beforeListenerFrameSendForTest != nil {
		self.beforeListenerFrameSendForTest(frame)
	}
	if !self.client.Send(frame, connect.Id(self.clientId), nil) {
		connect.MessagePoolReturn(frame.MessageBytes)
	}
}

func networkPeerToProtocol(peer *model.NetworkPeer) *protocol.NetworkPeer {
	p := &protocol.NetworkPeer{
		ClientId:   peer.ClientId.Bytes(),
		Principal:  peer.Principal,
		Roles:      peer.Roles,
		DeviceName: peer.DeviceName,
		DeviceSpec: peer.DeviceSpec,
	}
	for _, provideMode := range peer.ProvideModes {
		p.ProvideModes = append(p.ProvideModes, protocol.ProvideMode(provideMode))
	}
	if peer.DisconnectTime != nil {
		disconnectTime := uint64(peer.DisconnectTime.UnixMilli())
		p.DisconnectTime = &disconnectTime
	}
	return p
}

/*
func (self *Resident) clientForward() {
	defer self.cancel()

	// resident transports via `AddTransport` will route to the clientId only
	// add a route for all other destinations to route via the exchange forward

	forward := make(chan []byte, self.exchange.settings.ExchangeBufferSize)
	forwardTransport := connect.NewSendClientTransportWithComplement(true, connect.Id(self.clientId))

	routeManager := self.client.RouteManager()
	routeManager.UpdateTransport(forwardTransport, []connect.Route{forward})

	defer func() {
		routeManager.RemoveTransport(forwardTransport)
	}()

	for {
		select {
		case <- self.ctx.Done():
			return
		case transferFrameBytes := <- forward:
			filteredTransferFrame := &protocol.FilteredTransferFrame{}
			if err := proto.Unmarshal(transferFrameBytes, filteredTransferFrame); err != nil {
				// bad protobuf (unexpected)
				continue
			}
			if filteredTransferFrame.TransferPath == nil {
				// bad protobuf (unexpected)
				continue
			}
			sourceId, err := connect.IdFromBytes(filteredTransferFrame.TransferPath.SourceId)
			if err != nil {
				// bad protobuf (unexpected)
				continue
			}
			destinationId, err := connect.IdFromBytes(filteredTransferFrame.TransferPath.DestinationId)
			if err != nil {
				// bad protobuf (unexpected)
				continue
			}

			self.handleClientForward(sourceId, destinationId, transferFrameBytes)
		}
	}
}
*/

// `connect.ForwardFunction`
func (self *Resident) handleClientForward(path connect.TransferPath, transferFrameBytes []byte) {
	sourceId := server.Id(path.SourceId)
	destinationId := server.Id(path.DestinationId)
	if h1RelayLineageTraceEnabled {
		beginH1RelayLineage("resident_forward_callback", self.clientId, destinationId, transferFrameBytes, 0, 0)
	}

	self.UpdateActivity()

	if destinationId == ControlId {
		// the resident client id is `ControlId`. It should never forward to itself.
		panic("Bad forward destination.")
	}

	if sourceId != self.clientId {
		if glog.V(1) {
			glog.Infof("[rf]abuse not from client (%s<>%s) ->%s len=%d\n", sourceId, self.clientId, destinationId, len(transferFrameBytes))
		}
		// the message is not from the client
		// clients are not allowed to forward from other clients
		// drop without delay. This is called from the client receive loop,
		// which must not block: a delay here freezes all forwarding for the
		// client (data and acks), which gridlocks bidirectional transfer.
		abuseDroppedCounter.Inc()
		return
	}

	if !self.forwardIngressAdmission.start() {
		return
	}
	defer self.forwardIngressAdmission.done()
	shardIndex := int(destinationId[len(destinationId)-1]) % len(self.forwardIngress)
	queue := self.startClientForwardIngress(shardIndex)
	if queue == nil {
		return
	}
	shared := connect.MessagePoolShareReadOnly(transferFrameBytes)
	if ledger := self.exchange.residentPayloadLedger(); ledger != nil {
		ledger.update(residentPayloadForwardIngress, self.clientId[15], payloadCharge(shared), true)
	}
	message := residentForwardIngress{
		path:               path,
		transferFrameBytes: shared,
	}
	select {
	case <-self.ctx.Done():
		self.releaseForwardIngress(shared)
		return
	default:
	}
	if !queue.trySend(message) {
		// Refuse this complete frame without waiting or retiring unrelated flows.
		// The resident has not acknowledged it: the endpoint owns ack-required
		// Transfer retries, while no-ack loss is counted. Rebinding the carrier
		// does not resynchronize Transfer and would discard other retained work.
		// Control ingress is final application delivery: refusal can acknowledge
		// unapplied control state, so its generation-failure path stays distinct.
		self.releaseForwardIngress(shared)
		recordReceiveQueueDrop(receiveQueueBoundaryResidentClientForward, len(transferFrameBytes))
		if glog.V(1) {
			glog.Infof("[rf]refuse ingress full %s->%s\n", sourceId, destinationId)
		}
	}
}

// Owns one shared transfer-frame buffer after zero-wait callback admission.
// Slow forward construction and sender backpressure run only on the
// destination-stable worker shard.
func (self *Resident) processClientForward(path connect.TransferPath, transferFrameBytes []byte) {
	sourceId := server.Id(path.SourceId)
	destinationId := server.Id(path.DestinationId)
	messageOwned := true
	if h1RelayLineageTraceEnabled {
		trace := beginH1RelayLineage("resident_forward_begin", self.clientId, destinationId, transferFrameBytes, 0, 0)
		defer func() { trace.end("resident_forward_end", !messageOwned, 0, 0) }()
	}
	defer func() {
		if ledger := self.exchange.residentPayloadLedger(); ledger != nil {
			ledger.update(residentPayloadForwardIngress, self.clientId[15], payloadCharge(transferFrameBytes), false)
		}
		if messageOwned {
			connect.MessagePoolReturn(transferFrameBytes)
		}
	}()

	// FIXME deep packet inspection to look at the contract frames and verify contracts before forwarding

	initForward := func() *ResidentForward {
		var existing *ResidentForward
		var limit bool
		func() {
			self.stateLock.RLock()
			defer self.stateLock.RUnlock()
			if forward := self.forwards[destinationId]; forward != nil && !forward.IsDone() {
				existing = forward
			}
			_, known := self.forwards[destinationId]
			limit = !known && self.exchange.settings.MaxConcurrentForwardsPerResident <= len(self.forwards)
		}()
		if limit {
			glog.Infof("[rf]abuse forward limit %s->%s", sourceId, destinationId)
			abuseDroppedCounter.Inc()
			return nil
		}

		// Every admitted packet offer uses the bounded Redis authorization
		// cache, including a live forward. Checkpoints remain resumable in
		// that projection; a meaningful final close withdraws admission.
		if self.exchange.settings.ForwardEnforceActiveContracts {
			if self.residentContractManager == nil || !self.residentContractManager.HasActiveContract(sourceId, destinationId) {
				if glog.V(1) {
					glog.Infof("[rf]abuse no active contract %s->%s\n", sourceId, destinationId)
				}
				abuseDroppedCounter.Inc()
				self.exchange.recheckAfterRefusedForward()
				return nil
			}
		}
		if existing != nil {
			return existing
		}

		// Build a new forward. No lock needed.
		forward := NewResidentForward(self.ctx, self.exchange, destinationId)
		forward.countsCarried = self.sidecarPushMarks.StrictExp
		// Install before its worker can retire. A concurrent live candidate
		// wins without starting any work for this unpublished candidate.
		var replacedForward *ResidentForward
		var raceWinner *ResidentForward
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if existing := self.forwards[destinationId]; existing != nil && !existing.IsDone() {
				raceWinner = existing
				return
			}
			replacedForward = self.forwards[destinationId]
			self.forwards[destinationId] = forward
		}()
		if raceWinner != nil {
			forward.Close()
			return raceWinner
		}
		if replacedForward != nil {
			replacedForward.Cancel()
		}
		if !self.startForwardWorker(forward, func() {
			defer func() {
				forward.Cancel()
				func() {
					self.stateLock.Lock()
					defer self.stateLock.Unlock()
					if currentForward := self.forwards[destinationId]; forward == currentForward {
						delete(self.forwards, destinationId)
					}
				}()
			}()
			forward.Run()

			if glog.V(1) {
				glog.Infof("[rf]close %s->%s\n", sourceId, destinationId)
			}
		}) {
			forward.Close()
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if self.forwards[destinationId] == forward {
					delete(self.forwards, destinationId)
				}
			}()
			return nil
		}
		residentForwardIdleWatchersGauge.Inc()
		go server.HandleError(func() {
			defer residentForwardIdleWatchersGauge.Dec()
			forward.runIdleWatcher(sourceId)
		})
		if forward.countsCarried {
			go server.HandleError(func() {
				forward.runCarriedCount(sourceId, model.AddRelayCarried, self.relayedBalanceHasRoom)
			})
		}
		if afterStarted := self.afterForwardWorkersStartedForTest; afterStarted != nil {
			afterStarted(forward)
		}
		if glog.V(1) {
			glog.Infof("[rf]open %s->%s\n", sourceId, destinationId)
		}
		return forward
	}

	c := func() bool {
		forward := initForward()

		if forward == nil {
			return false
		}

		if !forward.sendAdmission.start() {
			return false
		}
		defer forward.sendAdmission.done()
		outputAccepted := false
		if ledger := self.exchange.residentPayloadLedger(); ledger != nil {
			ledger.update(residentPayloadForwardOutput, forward.clientId[15], payloadCharge(transferFrameBytes), true)
			defer func() {
				if !outputAccepted {
					ledger.update(residentPayloadForwardOutput, forward.clientId[15], payloadCharge(transferFrameBytes), false)
				}
			}()
		}

		// fast path: enqueue without blocking
		select {
		case <-forward.Done():
			return false
		default:
		}
		frameByteCount := len(transferFrameBytes)
		if trickle := forward.trickle.Load(); trickle != nil && !trickle.take(frameByteCount, time.Now()) {
			// as a full queue refuses it, so that both ends slow down
			forwardDroppedCounter.Inc()
			return false
		}
		switch forward.send.trySend(transferFrameBytes) {
		case messageQueueSent:
			messageOwned = false
			outputAccepted = true
			forward.noteCarried(frameByteCount)
			// Refused offers must not renew a full destination queue's idle
			// allowance. Only an accepted payload is forward activity.
			forward.UpdateActivity()
			return true
		case messageQueueClosed:
			return false
		}

		// Forwards are nonblocking in production. A test may let this owned
		// sender worker wait for deterministic delivery over a zero-size buffer;
		// that wait never propagates into the Client receive callback.
		if 0 < self.exchange.settings.ForwardTimeout {
			switch forward.send.sendWait(transferFrameBytes, forward.Done(), nil, time.After(self.exchange.settings.ForwardTimeout)) {
			case messageQueueSent:
				messageOwned = false
				outputAccepted = true
				forward.noteCarried(frameByteCount)
				forward.UpdateActivity()
				return true
			case messageQueueCanceled, messageQueueClosed:
				return false
			}
		}

		forwardDroppedCounter.Inc()
		if glog.V(1) {
			glog.Infof("[rf]drop full %s->%s\n", sourceId, destinationId)
		}
		return false
	}

	if glog.V(2) {
		server.TraceWithReturn(
			fmt.Sprintf("[rf]handle client forward %s->%s", sourceId, destinationId),
			c,
		)
	} else {
		c()
	}
}

// `connect.ReceiveFunction`
func (self *Resident) handleClientReceive(source connect.TransferPath, frames []*protocol.Frame, peer connect.Peer) {
	sourceId := server.Id(source.SourceId)

	if sourceId != self.clientId {
		if glog.V(1) {
			glog.Infof("[rr]abuse not from client (%s<>%s)\n", sourceId, self.clientId)
		}
		// only messages from the resident client are processed by the resident
		// drop without delay (this is called from the client receive dispatch,
		// which must not block)
		abuseDroppedCounter.Inc()
		return
	}

	self.UpdateActivity()
	if len(frames) == 0 || !self.controlIngressAdmission.start() {
		return
	}
	defer self.controlIngressAdmission.done()
	byteCount := residentControlFrameByteCount(frames)
	shared := shareResidentControlFrames(frames)
	if ledger := self.exchange.residentPayloadLedger(); ledger != nil {
		ledger.update(residentPayloadControl, self.clientId[15], controlPayloadCharge(shared), true)
	}
	// A canceled resident still takes what its client delivers: the delivery is
	// acknowledged when this returns, and nobody sends it again.
	if !self.controlIngress.trySend(shared) {
		self.releaseControlPayload(shared)
		recordReceiveQueueDrop(receiveQueueBoundaryResidentClientControl, byteCount)
		// Control Transfer delivery has already reached its final application
		// callback, so silently skipping a frame can acknowledge durable state
		// that was never applied. Retire the resident generation and let normal
		// reconnect/control sync replay it.
		self.Cancel()
	}
}

// The caller removes the returned transport after its socket workers stop.
func (self *Resident) AddTransport() (
	send *messageQueue,
	receive *messageQueue,
	closeTransport func(),
	returnErr error,
) {
	return self.AddTransportWithProperties(connect.TransferCarrierProperties{})
}

// Publishes one resident route with the delivery semantics negotiated by its
// edge connection.
func (self *Resident) AddTransportWithProperties(
	properties connect.TransferCarrierProperties,
) (
	send *messageQueue,
	receive *messageQueue,
	closeTransport func(),
	returnErr error,
) {
	return self.addTransportWithEdge(properties, ResidentTransportEdge{})
}

// Publishes one resident route and records what its edge connection declared
// (the move version and carrier, MOVE.md D2). Closing the route wakes the
// watcher of an outstanding move to re-read the resident record (§5.3).
//
// The send route is a queue of ToClientBufferSize messages and
// ToClientBufferByteCount, and the receive route one of FromClientBufferSize
// messages. Both allocate as they fill
// (CPU21-LAZYCHAN) and are published to the client's route manager as
// connect.RouteQueue routes: the same bound, order and backpressure as a
// channel of that size.
func (self *Resident) addTransportWithEdge(
	properties connect.TransferCarrierProperties,
	edge ResidentTransportEdge,
) (
	send *messageQueue,
	receive *messageQueue,
	closeTransport func(),
	returnErr error,
) {
	send = newRouteSendQueue(self.exchange.settings.ToClientBufferSize).withByteBound(self.exchange.settings.ToClientBufferByteCount)
	receive = newMessageQueue(self.exchange.settings.FromClientBufferSize)
	self.observeTransportEdge(edge)

	// in `connect` the transport is bidirectional
	// in the resident, each transport is a single direction
	transport := &clientTransport{
		sendTransport:    connect.NewSendClientTransport(connect.DestinationId(connect.Id(self.clientId))),
		receiveTransport: connect.NewReceiveGatewayTransport(),
		edge:             edge,
	}

	routeManager := self.client.RouteManager()
	properties.RouteQueue = send.routeQueue()
	routeManager.UpdateTransportWithProperties(
		transport.sendTransport,
		[]connect.Route{send.route()},
		properties,
	)
	routeManager.UpdateTransportWithProperties(
		transport.receiveTransport,
		[]connect.Route{receive.route()},
		connect.TransferCarrierProperties{
			ReceiveReliability: connect.CarrierReliabilityReliable,
			RouteQueue:         receive.routeQueue(),
		},
	)

	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.transports[transport] = true
		self.clientLeftTime = time.Time{}
	}()
	self.kickObservedAddresses()

	closeTransport = func() {
		routeManager := self.client.RouteManager()
		routeManager.RemoveTransport(transport.sendTransport)
		routeManager.RemoveTransport(transport.receiveTransport)

		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			delete(self.transports, transport)
		}()
		self.kickObservedAddresses()
		if move := self.move.Load(); move != nil {
			move.notifyTransportClosed()
		}

		// note `send` is not closed. This queue is left open.
		// it used to be closed after a delay, but it is not needed to close it.
	}

	return
}

// AddForward attaches one exchange-forward queue to the resident client. The
// accept path's forward connections and in-process forward links
// (resident_local_forward.go) both deliver into it.
func (self *Resident) AddForward() (
	forward *messageQueue,
	closeForward func(),
	returnErr error,
) {
	if receiveForTest := self.forwardReceiveForTest; receiveForTest != nil {
		return self.addForwardWithReceive(receiveForTest)
	}
	return self.addForwardWithReceive(func(ctx context.Context, message []byte) bool {
		return self.client.ForwardWithTimeout(message, self.exchange.settings.WriteTimeout, connect.Ctx(ctx))
	})
}

// addForwardWithReceive creates the accept-side forward queue, of
// ExchangeBufferSize messages, which allocates as it fills (CPU21-LAZYCHAN).
// Tests provide a controlled receiver to verify teardown while a delivery is
// in progress.
func (self *Resident) addForwardWithReceive(
	receive func(context.Context, []byte) bool,
) (
	forward *messageQueue,
	closeForward func(),
	returnErr error,
) {
	forwardCtx, forwardCancel := context.WithCancel(self.ctx)

	forward = newMessageQueue(self.exchange.settings.ExchangeBufferSize)
	forwardDone := make(chan struct{})

	go server.HandleError(func() {
		defer func() {
			forwardCancel()
			close(forwardDone)
		}()
		for {
			select {
			case <-forwardCtx.Done():
				return
			case message, ok := <-forward.head():
				forward.received()
				if !ok {
					return
				}
				if !receive(forwardCtx, message) {
					forwardReceiveDroppedCounter.Inc()
					if glog.V(1) {
						glog.Infof("[rf]drop receive full %s\n", self.clientId)
					}
					connect.MessagePoolReturn(message)
				}

			}
		}
	})

	var closeOnce sync.Once
	closeForward = func() {
		closeOnce.Do(func() {
			forwardCancel()
			if self.beforeForwardCloseJoinForTest != nil {
				self.beforeForwardCloseJoinForTest()
			}
			<-forwardDone
			returnQueuedPooledMessages(forward)
		})
	}

	return
}

// func (self *Resident) Forward(transferFrameBytes []byte) bool {
// 	self.UpdateActivity()
// 	return self.client.ForwardWithTimeout(transferFrameBytes, self.exchange.settings.WriteTimeout)
// }

func (self *Resident) UpdateActivity() bool {
	select {
	case <-self.ctx.Done():
		return false
	default:
		self.activityClock().mark(&self.lastActivityNanos)
		return true
	}
}

// The exchange's activity clock. A resident a test builds without an exchange
// marks with the wall clock.
func (self *Resident) activityClock() *activityClock {
	if self.exchange == nil {
		return nil
	}
	return self.exchange.activityClock
}

// How long the resident may still stay idle, not positive once it retires.
func (self *Resident) idleRemaining() time.Duration {
	return self.activityClock().idleRemaining(&self.lastActivityNanos, self.exchange.settings.ExchangeResidentTtl)
}

// TransportCount is the number of client transports attached to this
// resident. Zero means the client currently has no connection to the
// platform via this resident.
func (self *Resident) TransportCount() int {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()
	return len(self.transports)
}

// idle if no activity in `ExchangeResidentTtl`
func (self *Resident) CancelIfIdle() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
	}

	// A client that closed its last connection left, whatever is still sent to
	// it.
	if self.clientLeftRemaining() <= 0 {
		self.cancel()
		return true
	}

	// An attached local transport or forward is activity, as the at most
	// ExchangePingTimeout pings of an exchange socket were. Refreshing here
	// rearms the watcher a full ttl out instead of every wake; a wedged link
	// detaches within WriteTimeout, which refreshes once more.
	if 0 < self.localAttachments.Load() {
		self.lastActivityNanos.Store(time.Now().UnixNano())
		return false
	}

	if self.idleRemaining() <= 0 {
		self.cancel()
		return true
	}
	return false
}

// Retire after the existing idle allowance. A late constructor or activity
// between timer wakes must not round that deadline up by another whole TTL.
// Activity can move the deadline after arming; rechecking on wake preserves
// that activity's full allowance without changing accepted control teardown.
//
// The wait is on the exchange's timer sweep and its activity clock: retirement
// comes at the idle deadline or at most two sweep ticks after it, never before.
func (self *Resident) runIdleWatcher() {
	defer self.Cancel()
	timer := self.exchange.timerSweep.NewTimer(self.exchange.settings.ExchangeResidentTtl)
	defer timer.Stop()
	for {
		if self.CancelIfIdle() {
			if glog.V(1) {
				glog.Infof("[r]idle %s\n", self.clientId)
			}
			return
		}
		timer.Reset(max(0, min(self.idleRemaining(), self.clientLeftRemaining())))
		select {
		case <-self.Done():
			return
		case <-self.clientLeftWake:
		case <-timer.C:
		}
	}
}

func (self *Resident) IsDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	case <-self.client.Done():
		return true
	default:
		return false
	}
}

func (self *Resident) Done() <-chan struct{} {
	return self.ctx.Done()
}

// The exchange's timer sweep. A resident a test builds without an exchange
// gives each of its timers a sweep of its own.
func (self *Resident) timerSweep() *timersweep.Sweep {
	if self.exchange == nil {
		return nil
	}
	return self.exchange.timerSweep
}

func (self *Resident) Cancel() {
	self.cancel()
	self.client.Cancel()
}

// Starts one owned exchange-forward loop unless resident shutdown has begun.
// A raise ends that forward only: run cancels and unpublishes it, and the next
// packet to the destination opens a new one. The resident outlives its
// forwards, so neither a forward's lookup failure nor the cancellation raise
// of a retired forward's narrower context may cancel it.
func (self *Resident) startForwardWorker(forward *ResidentForward, run func()) bool {
	self.forwardWorkerLock.Lock()
	defer self.forwardWorkerLock.Unlock()
	if self.forwardWorkersClosed {
		return false
	}
	self.forwardWorkers.Add(1)
	residentForwardWorkersGauge.Inc()
	go server.HandleError(func() {
		defer self.forwardWorkers.Done()
		defer residentForwardWorkersGauge.Dec()
		run()
	})
	return true
}

// Cancels and removes every forward currently visible to routing.
func (self *Resident) cancelForwards() {
	var forwards []*ResidentForward
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		forwards = slices.Collect(maps.Values(self.forwards))
		clear(self.forwards)
	}()
	for _, forward := range forwards {
		forward.Cancel()
	}
}

// Stops admission and requests shutdown without waiting for owned workers.
func (self *Resident) Close() {
	self.closeOnce.Do(func() {
		// Control admission and its receive callback stay until CloseAndWait has
		// joined the client: a frame it delivers meanwhile is acknowledged.
		self.forwardIngressAdmission.close()
		self.forwardWorkerLock.Lock()
		self.forwardWorkersClosed = true
		self.forwardWorkerLock.Unlock()

		self.cancel()
		if self.residentContractManager != nil {
			self.residentContractManager.Close()
		}
		self.client.Cancel()
		if self.clientForwardUnsub != nil {
			self.clientForwardUnsub()
		}
		// self.streamHopListener.Close()
		self.cancelForwards()
	})
}

// Fences and joins the control producers, then lets the consumer end after the
// tail they left. The client that delivers to them has been joined.
func (self *Resident) endControlIngress() {
	self.controlIngressAdmission.close()
	self.controlIngressAdmission.wait()
	self.controlIngressEndOnce.Do(func() {
		if self.controlIngressEnded != nil {
			close(self.controlIngressEnded)
		}
	})
}

// Stops and joins the internal client and every exchange-forward loop.
func (self *Resident) CloseAndWait(ctx context.Context) error {
	self.Close()
	if self.beforeClientCloseJoinForTest != nil {
		self.beforeClientCloseJoinForTest()
	}
	clientErr := self.client.CloseAndWait(ctx)
	if self.clientReceiveUnsub != nil {
		self.clientReceiveUnsub()
	}
	self.endControlIngress()
	self.forwardIngressAdmission.wait()
	callbackErr := waitForWorkerGroup(ctx, &self.callbackWorkers, "resident callback workers")
	if callbackErr == nil {
		// A callback admitted before Close can win its ready queue send after a
		// canceled worker's deferred drain. Producer and worker joins make this
		// final drain race-free without closing callback-facing channels.
		self.drainControlPayloads()
		for shardIndex := range self.forwardIngress {
			if queue := self.forwardIngress[shardIndex].queue; queue != nil {
				self.drainForwardIngress(queue)
			}
		}
	}
	if self.residentController != nil {
		self.residentController.Close()
	}
	// A callback already admitted before Close may have installed its forward
	// after the first snapshot. The client join makes this second sweep final.
	self.cancelForwards()
	forwardErr := waitForWorkerGroup(ctx, &self.forwardWorkers, "resident forward workers")
	var contractErr error
	if self.residentContractManager != nil {
		contractErr = self.residentContractManager.CloseAndWait(ctx)
	}
	return errors.Join(clientErr, callbackErr, forwardErr, contractErr)
}

type clientTransport struct {
	sendTransport    connect.Transport
	receiveTransport connect.Transport
	// what the transport's edge connection declared and how it arrived
	edge ResidentTransportEdge
}

type limiter struct {
	ctx           context.Context
	mutex         sync.Mutex
	minTimeout    time.Duration
	lastCheckTime time.Time
}

func newLimiter(ctx context.Context, minTimeout time.Duration) *limiter {
	return &limiter{
		ctx:           ctx,
		minTimeout:    minTimeout,
		lastCheckTime: time.Time{},
	}
}

// Admits without sleeping. Refused attempts do not move the next admission
// time, so a packet flood cannot postpone a legitimate future check forever.
func (self *limiter) allow(now time.Time) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.ctx.Err() != nil || (!self.lastCheckTime.IsZero() && now.Before(self.lastCheckTime.Add(self.minTimeout))) {
		return false
	}
	self.lastCheckTime = now
	return true
}

// Reports when idle admission state can be discarded without changing the
// next decision. The owner separately preserves any in-flight operation.
func (self *limiter) expired(now time.Time) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.lastCheckTime.IsZero() || !now.Before(self.lastCheckTime.Add(self.minTimeout))
}

// a simple delay since the last call
func (self *limiter) delay() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	now := time.Now()
	timeout := self.minTimeout - now.Sub(self.lastCheckTime)
	self.lastCheckTime = now
	if 0 < timeout {
		if glog.V(2) {
			glog.Infof("[limiter]delay for %.2fms\n", float64(timeout)/float64(time.Millisecond))
		}
		select {
		case <-self.ctx.Done():
		case <-time.After(timeout):
		}
	}
}
