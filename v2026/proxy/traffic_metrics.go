package proxy

// Bounded, identity-free ingress and WireGuard traffic metrics.

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	proxylib "github.com/urnetwork/proxy/v2026"
)

const proxyMetricsMaxInterval = time.Minute

// socksIngressMetricsSource is the read-only bounded snapshot exposed by the
// sibling proxy library.
type socksIngressMetricsSource interface {
	Stats() proxylib.SocksStatsSnapshot
	ActiveCount() int
}

// httpIngressMetricsSource is the read-only bounded snapshot exposed by the
// sibling proxy library.
type httpIngressMetricsSource interface {
	Stats() proxylib.HttpStatsSnapshot
	ActiveCount() int
}

// proxySessionMaximum is one protocol maximum and observation timestamp.
type proxySessionMaximum struct {
	bucket     int64
	seconds    float64
	observedAt time.Time
}

// proxyTrafficMetrics owns direct counters plus coherent library snapshots
// and interval maximum/timestamp pairs.
type proxyTrafficMetrics struct {
	admissions     *prometheus.CounterVec
	sessions       *prometheus.CounterVec
	sessionSeconds *prometheus.SummaryVec
	sessionsActive *prometheus.GaugeVec
	bytes          *prometheus.CounterVec
	wgPackets      *prometheus.CounterVec
	wgBytes        *prometheus.CounterVec
	wgDropPackets  *prometheus.CounterVec

	ingressEventsDesc      *prometheus.Desc
	ingressActiveDesc      *prometheus.Desc
	sessionMaximumDesc     *prometheus.Desc
	sessionMaximumTimeDesc *prometheus.Desc
	stateLock              sync.Mutex
	socksSource            socksIngressMetricsSource
	httpSource             httpIngressMetricsSource
	sessionMaximums        map[string]proxySessionMaximum
	now                    func() time.Time
}

// newProxyTrafficMetrics constructs one independently registerable family.
func newProxyTrafficMetrics(registerer prometheus.Registerer) *proxyTrafficMetrics {
	metrics := &proxyTrafficMetrics{
		admissions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "ingress_admissions_total",
			Help: "Proxy requests by finite protocol, by their one final outcome (admitted, unauthorized, refused, client_gone, timeout, dial_failed) and the bounded stage of their last attempt (reason; none when admitted). A request retried within its budget counts once.",
		}, []string{"protocol", "outcome", "reason"}),
		sessions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "sessions_total",
			Help: "Completed HTTP/SOCKS upstream sessions by finite protocol and bounded terminal outcome.",
		}, []string{"protocol", "outcome"}),
		sessionSeconds: prometheus.NewSummaryVec(prometheus.SummaryOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "session_duration_seconds",
			Help:       "Completed HTTP/SOCKS upstream-session duration by finite protocol.",
			Objectives: nil,
		}, []string{"protocol"}),
		sessionsActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "sessions_active",
			Help: "Successfully dialed HTTP/SOCKS upstream sessions not yet closed.",
		}, []string{"protocol"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "session_bytes_total",
			Help: "HTTP/SOCKS bytes at the client-facing relay boundary, by direction.",
		}, []string{"protocol", "direction"}),
		wgPackets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "wireguard_packets_total",
			Help: "Inner WireGuard packets offered at the provider-device boundary by direction and bounded outcome.",
		}, []string{"direction", "outcome"}),
		wgBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "wireguard_bytes_total",
			Help: "Inner WireGuard packet bytes offered at the provider-device boundary by direction and bounded outcome.",
		}, []string{"direction", "outcome"}),
		wgDropPackets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "wireguard_dropped_packets_total",
			Help: "Inner WireGuard packets dropped at the provider-device boundary by direction and bounded reason; the reasons sum to wireguard_packets_total's dropped outcome.",
		}, []string{"direction", "reason"}),
		ingressEventsDesc: prometheus.NewDesc(
			"urnetwork_proxy_ingress_events_total",
			"Cumulative process-generation events from bounded HTTP/SOCKS library snapshots.",
			[]string{"protocol", "reason"}, nil,
		),
		ingressActiveDesc: prometheus.NewDesc(
			"urnetwork_proxy_ingress_active",
			"Current in-flight requests, tunnels, connections, and UDP associations reported by each ingress library.",
			[]string{"protocol"}, nil,
		),
		sessionMaximumDesc: prometheus.NewDesc(
			"urnetwork_proxy_session_interval_max_seconds",
			"Maximum completed upstream-session duration in the latest one-minute interval with a close.",
			[]string{"protocol"}, nil,
		),
		sessionMaximumTimeDesc: prometheus.NewDesc(
			"urnetwork_proxy_session_interval_max_timestamp_seconds",
			"Unix time of the close observation backing the latest proxy session interval maximum.",
			[]string{"protocol"}, nil,
		),
		sessionMaximums: map[string]proxySessionMaximum{},
		now:             time.Now,
	}
	registerer.MustRegister(
		metrics.admissions,
		metrics.sessions,
		metrics.sessionSeconds,
		metrics.sessionsActive,
		metrics.bytes,
		metrics.wgPackets,
		metrics.wgBytes,
		metrics.wgDropPackets,
		metrics,
	)
	return metrics
}

var defaultProxyTrafficMetrics = newProxyTrafficMetrics(prometheus.DefaultRegisterer)

// Cache the four hot-path WireGuard counter pairs so packet forwarding never
// performs a label lookup or allocates a temporary batch solely for metrics.
var proxyWireGuardClientDeliveredPackets = defaultProxyTrafficMetrics.wgPackets.WithLabelValues("client_to_destination", "delivered")
var proxyWireGuardClientDeliveredBytes = defaultProxyTrafficMetrics.wgBytes.WithLabelValues("client_to_destination", "delivered")
var proxyWireGuardClientDroppedPackets = defaultProxyTrafficMetrics.wgPackets.WithLabelValues("client_to_destination", "dropped")
var proxyWireGuardClientDroppedBytes = defaultProxyTrafficMetrics.wgBytes.WithLabelValues("client_to_destination", "dropped")
var proxyWireGuardDestinationDeliveredPackets = defaultProxyTrafficMetrics.wgPackets.WithLabelValues("destination_to_client", "delivered")
var proxyWireGuardDestinationDeliveredBytes = defaultProxyTrafficMetrics.wgBytes.WithLabelValues("destination_to_client", "delivered")
var proxyWireGuardDestinationDroppedPackets = defaultProxyTrafficMetrics.wgPackets.WithLabelValues("destination_to_client", "dropped")
var proxyWireGuardDestinationDroppedBytes = defaultProxyTrafficMetrics.wgBytes.WithLabelValues("destination_to_client", "dropped")

// Why the device dropped a WireGuard packet, a bounded set
// (urnetwork_proxy_wireguard_dropped_packets_total). Without it the dropped
// outcome is one number: on 2026-12-17 the client-to-destination drops rose
// from 6% to 12% in a few processes, and nothing told the device's own refusal
// from a unique-exit proxy's share or its strict gate.
type wireGuardDropReason int

const (
	// the device ended before the packet
	wireGuardDropDeviceDone wireGuardDropReason = iota
	// a strict unique-exit device's gate is closed: its exit is not confirmed
	// (HOSTED-PROXY-RESIDENTIAL-LOCK.md)
	wireGuardDropStrictGate
	// over a unique-exit proxy's throughput share
	wireGuardDropShare
	// the device did not take it: no exit to send it to, its egress policy, or
	// a full send queue
	wireGuardDropNotSent
	// the peer's return attachment changed or ended before the packet reached
	// it
	wireGuardDropReturnClosed
	wireGuardDropReasonCount
)

var wireGuardDropReasonNames = [wireGuardDropReasonCount]string{
	wireGuardDropDeviceDone:   "device_done",
	wireGuardDropStrictGate:   "strict_gate",
	wireGuardDropShare:        "share",
	wireGuardDropNotSent:      "not_sent",
	wireGuardDropReturnClosed: "return_closed",
}

// The drop reasons' counters, bound once per direction so a drop performs no
// label lookup.
var proxyWireGuardClientDropReasons = bindWireGuardDropReasons(defaultProxyTrafficMetrics, "client_to_destination")
var proxyWireGuardDestinationDropReasons = bindWireGuardDropReasons(defaultProxyTrafficMetrics, "destination_to_client")

func bindWireGuardDropReasons(metrics *proxyTrafficMetrics, direction string) (counters [wireGuardDropReasonCount]prometheus.Counter) {
	for reason, name := range wireGuardDropReasonNames {
		counters[reason] = metrics.wgDropPackets.WithLabelValues(direction, name)
	}
	return
}

// proxyWireGuardDropReasonCounter returns the bound counter of a direction's
// reason.
func proxyWireGuardDropReasonCounter(direction string, reason wireGuardDropReason) prometheus.Counter {
	if direction == "client_to_destination" {
		return proxyWireGuardClientDropReasons[reason]
	}
	return proxyWireGuardDestinationDropReasons[reason]
}

// StartIngressMetrics attaches the two already-constructed ingress snapshots.
// Before this call their series are absent rather than false zeroes.
func StartIngressMetrics(socks socksIngressMetricsSource, httpSource httpIngressMetricsSource) {
	defaultProxyTrafficMetrics.setIngressSources(socks, httpSource)
}

// setIngressSources atomically installs both ingress sources.
func (self *proxyTrafficMetrics) setIngressSources(socks socksIngressMetricsSource, httpSource httpIngressMetricsSource) {
	self.stateLock.Lock()
	self.socksSource = socks
	self.httpSource = httpSource
	self.stateLock.Unlock()
}

// Describe implements prometheus.Collector.
func (self *proxyTrafficMetrics) Describe(descriptions chan<- *prometheus.Desc) {
	descriptions <- self.ingressEventsDesc
	descriptions <- self.ingressActiveDesc
	descriptions <- self.sessionMaximumDesc
	descriptions <- self.sessionMaximumTimeDesc
}

// Collect implements prometheus.Collector using only finite snapshot fields.
func (self *proxyTrafficMetrics) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	socksSource := self.socksSource
	httpSource := self.httpSource
	maximums := make(map[string]proxySessionMaximum, len(self.sessionMaximums))
	for protocol, maximum := range self.sessionMaximums {
		maximums[protocol] = maximum
	}
	self.stateLock.Unlock()

	if socksSource != nil {
		stats := socksSource.Stats()
		emitProxyIngressEvents(metrics, self.ingressEventsDesc, "socks", []proxyIngressEvent{
			{reason: "connect_dial_error", value: stats.ConnectDialErrors},
			{reason: "connect_client_gone", value: stats.ConnectClientsGone},
			{reason: "associate_oversize_datagram", value: stats.AssociateOversizeDatagrams},
			{reason: "associate_malformed_datagram", value: stats.AssociateMalformedDatagrams},
			{reason: "associate_foreign_datagram", value: stats.AssociateForeignDatagrams},
			{reason: "associate_dial_error", value: stats.AssociateDialErrors},
			{reason: "associate_send_error", value: stats.AssociateSendErrors},
			// the listener's shared udp relay: an association's full queue,
			// and a failed read of the relay socket
			{reason: "associate_queue_drop", value: stats.AssociateQueueDrops},
			{reason: "associate_relay_read_error", value: stats.AssociateRelayReadErrors},
			{reason: "associate_oversize_reply", value: stats.AssociateOversizeReplies},
			{reason: "associate_reply_error", value: stats.AssociateReplyErrors},
			{reason: "associate_flow_opened", value: stats.AssociateFlowsOpened},
			{reason: "associate_flow_evicted", value: stats.AssociateFlowsEvicted},
		})
		metrics <- prometheus.MustNewConstMetric(self.ingressActiveDesc, prometheus.GaugeValue, float64(socksSource.ActiveCount()), "socks")
	}
	if httpSource != nil {
		stats := httpSource.Stats()
		emitProxyIngressEvents(metrics, self.ingressEventsDesc, "http", []proxyIngressEvent{
			{reason: "connect_dial_error", value: stats.ConnectDialErrors},
			{reason: "connect_client_gone", value: stats.ConnectClientsGone},
			{reason: "connect_hijack_error", value: stats.ConnectHijackErrors},
			{reason: "connect_timeout", value: stats.ConnectTimeouts},
			{reason: "request_dial_error", value: stats.RequestDialErrors},
			{reason: "request_not_replayed", value: stats.RequestsNotReplayed},
			{reason: "request_timeout", value: stats.RequestTimeouts},
			{reason: "request_unsendable", value: stats.RequestsUnsendable},
			{reason: "response_aborted", value: stats.ResponsesAborted},
			{reason: "body_too_large", value: stats.BodiesTooLarge},
			{reason: "upgrade_error", value: stats.UpgradeErrors},
			// definitive refusals answered at once, by class
			{reason: "dial_refused_unauthenticated", value: stats.DialRefusedUnauthenticated},
			{reason: "dial_refused_forbidden", value: stats.DialRefusedForbidden},
			{reason: "dial_refused_unknown_proxy", value: stats.DialRefusedUnknownProxy},
			{reason: "dial_refused_reset", value: stats.DialRefusedReset},
			{reason: "dial_refused_no_such_host", value: stats.DialRefusedNoSuchHost},
			{reason: "dial_refused_unavailable", value: stats.DialRefusedUnavailable},
		})
		metrics <- prometheus.MustNewConstMetric(self.ingressActiveDesc, prometheus.GaugeValue, float64(httpSource.ActiveCount()), "http")
	}
	for protocol, maximum := range maximums {
		metrics <- prometheus.MustNewConstMetric(self.sessionMaximumDesc, prometheus.GaugeValue, maximum.seconds, protocol)
		metrics <- prometheus.MustNewConstMetric(
			self.sessionMaximumTimeDesc,
			prometheus.GaugeValue,
			float64(maximum.observedAt.UnixNano())/float64(time.Second),
			protocol,
		)
	}
}

// proxyIngressEvent is one finite library snapshot field.
type proxyIngressEvent struct {
	reason string
	value  uint64
}

// emitProxyIngressEvents renders a fixed snapshot mapping.
func emitProxyIngressEvents(metrics chan<- prometheus.Metric, description *prometheus.Desc, protocol string, events []proxyIngressEvent) {
	for _, event := range events {
		metrics <- prometheus.MustNewConstMetric(description, prometheus.CounterValue, float64(event.value), protocol, event.reason)
	}
}

// recordAdmission increments one finite admission outcome and its reason.
func (self *proxyTrafficMetrics) recordAdmission(protocol string, outcome string, reason string) {
	self.admissions.WithLabelValues(protocol, outcome, reason).Inc()
}

// observeSessionClose records one terminal session sample.
func (self *proxyTrafficMetrics) observeSessionClose(protocol string, outcome string, duration time.Duration) {
	self.sessions.WithLabelValues(protocol, outcome).Inc()
	self.sessionSeconds.WithLabelValues(protocol).Observe(duration.Seconds())
	now := self.now()
	bucket := now.UnixNano() / proxyMetricsMaxInterval.Nanoseconds()
	self.stateLock.Lock()
	maximum, ok := self.sessionMaximums[protocol]
	if !ok || maximum.bucket != bucket || maximum.seconds < duration.Seconds() {
		self.sessionMaximums[protocol] = proxySessionMaximum{bucket: bucket, seconds: duration.Seconds(), observedAt: now}
	}
	self.stateLock.Unlock()
}

// proxyMetricsConn counts traffic at the upstream-connection side of the
// ingress relay. Write is client-to-destination; Read is destination-to-client.
// Bytes either way are the user's traffic, and are reported to activity.
type proxyMetricsConn struct {
	net.Conn
	// records user traffic on the device the connection was dialed through;
	// nil reports nothing
	activity     func() bool
	metrics      *proxyTrafficMetrics
	protocol     string
	start        time.Time
	readBytes    prometheus.Counter
	writeBytes   prometheus.Counter
	active       prometheus.Gauge
	closeOnce    sync.Once
	readFailure  atomic.Bool
	writeFailure atomic.Bool
	// observes the CONNECT's setup at the destination's first byte, and the
	// client's first bytes before it; nil observes nothing (setup_metrics.go)
	firstByte *proxyConnectFirstByte
}

// Read implements net.Conn.
func (self *proxyMetricsConn) Read(buffer []byte) (int, error) {
	count, err := self.Conn.Read(buffer)
	if 0 < count {
		self.readBytes.Add(float64(count))
		self.reportActivity()
		if self.firstByte != nil {
			self.firstByte.observe()
		}
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		self.readFailure.Store(true)
	}
	return count, err
}

// Write implements net.Conn.
func (self *proxyMetricsConn) Write(buffer []byte) (int, error) {
	if self.firstByte != nil && 0 < len(buffer) {
		self.firstByte.clientBytes()
	}
	count, err := self.Conn.Write(buffer)
	if 0 < count {
		self.writeBytes.Add(float64(count))
		self.reportActivity()
	}
	if err != nil && !errors.Is(err, net.ErrClosed) {
		self.writeFailure.Store(true)
	}
	return count, err
}

func (self *proxyMetricsConn) reportActivity() {
	if self.activity != nil {
		self.activity()
	}
}

// Close implements net.Conn and records exactly one terminal sample.
func (self *proxyMetricsConn) Close() error {
	err := self.Conn.Close()
	self.closeOnce.Do(func() {
		outcome := "completed"
		if self.readFailure.Load() && self.writeFailure.Load() {
			outcome = "read_write_error"
		} else if self.readFailure.Load() {
			outcome = "read_error"
		} else if self.writeFailure.Load() {
			outcome = "write_error"
		}
		self.active.Dec()
		self.metrics.observeSessionClose(self.protocol, outcome, time.Since(self.start))
	})
	return err
}

// instrumentProxyConnection wraps a successful finite-protocol dial. activity
// records the connection's bytes as user traffic on the device it was dialed
// through (`ProxyDevice.UpdateActivity`); nil records none.
func instrumentProxyConnection(protocol string, conn net.Conn, activity func() bool) net.Conn {
	return defaultProxyTrafficMetrics.instrumentConnection(protocol, conn, activity)
}

// observeConnectFirstByte has a relay connection that
// instrumentProxyConnection returned observe its CONNECT's setup time at the
// destination's first byte (setup_metrics.go), and returns it. Called before
// the connection is handed to the relay.
func observeConnectFirstByte(conn net.Conn, firstByte *proxyConnectFirstByte) net.Conn {
	if metricsConn, ok := conn.(*proxyMetricsConn); ok {
		metricsConn.firstByte = firstByte
	}
	return conn
}

// instrumentConnection wraps one successful dial with this metric family. The
// request's admission is recorded once, when the library reports its outcome
// (admission_outcome.go).
func (self *proxyTrafficMetrics) instrumentConnection(protocol string, conn net.Conn, activity func() bool) net.Conn {
	protocol = boundedProxyProtocol(protocol)
	active := self.sessionsActive.WithLabelValues(protocol)
	active.Inc()
	return &proxyMetricsConn{
		Conn:       conn,
		activity:   activity,
		metrics:    self,
		protocol:   protocol,
		start:      time.Now(),
		readBytes:  self.bytes.WithLabelValues(protocol, "destination_to_client"),
		writeBytes: self.bytes.WithLabelValues(protocol, "client_to_destination"),
		active:     active,
	}
}

// observeWireGuardPackets records an aggregate inner-packet batch without
// identity or destination labels. offset is the non-payload prefix stripped
// before the provider device consumes each packet.
func observeWireGuardPackets(direction string, outcome string, packets [][]byte, offset int) {
	if len(packets) == 0 {
		return
	}
	bytes := 0
	for _, packet := range packets {
		bytes += max(0, len(packet)-offset)
	}
	packetCounter, byteCounter := proxyWireGuardCounters(direction, outcome)
	packetCounter.Add(float64(len(packets)))
	byteCounter.Add(float64(bytes))
}

// observeWireGuardDrops records a dropped batch under its outcome and its
// reason.
func observeWireGuardDrops(direction string, reason wireGuardDropReason, packets [][]byte, offset int) {
	if len(packets) == 0 {
		return
	}
	observeWireGuardPackets(direction, "dropped", packets, offset)
	proxyWireGuardDropReasonCounter(direction, reason).Add(float64(len(packets)))
}

// observeWireGuardDrop records one dropped packet under its outcome and its
// reason.
func observeWireGuardDrop(direction string, reason wireGuardDropReason, packetBytes int) {
	observeWireGuardPacket(direction, "dropped", packetBytes)
	proxyWireGuardDropReasonCounter(direction, reason).Inc()
}

// observeWireGuardPacket avoids constructing a one-element slice on the hot
// packet path.
func observeWireGuardPacket(direction string, outcome string, packetBytes int) {
	packetCounter, byteCounter := proxyWireGuardCounters(direction, outcome)
	packetCounter.Inc()
	byteCounter.Add(float64(packetBytes))
}

// proxyWireGuardCounters returns one of four pre-bound finite metric pairs.
func proxyWireGuardCounters(direction string, outcome string) (prometheus.Counter, prometheus.Counter) {
	if direction == "client_to_destination" {
		if outcome == "delivered" {
			return proxyWireGuardClientDeliveredPackets, proxyWireGuardClientDeliveredBytes
		}
		return proxyWireGuardClientDroppedPackets, proxyWireGuardClientDroppedBytes
	}
	if outcome == "delivered" {
		return proxyWireGuardDestinationDeliveredPackets, proxyWireGuardDestinationDeliveredBytes
	}
	return proxyWireGuardDestinationDroppedPackets, proxyWireGuardDestinationDroppedBytes
}

// boundedProxyProtocol rejects any future caller-controlled protocol string.
func boundedProxyProtocol(protocol string) string {
	switch strings.ToLower(protocol) {
	case "http", "socks":
		return strings.ToLower(protocol)
	default:
		return "other"
	}
}
