// The connection side of provider intent (model/provider_intent_model.go). A
// connection declares intent with the H1 `X-UR-Provide-Intent: 1` header or the
// Auth frame's `provide_intent` field. Only such a connection runs the provider
// intent check: it starts or resumes the client's qualification when the
// connection opens, keeps the client's intent presence live, and observes the
// state the taskworker check writes. A declared provider is exempt from the
// network's client limit whatever its qualification, so the check never closes
// its connection (owner decision 2026-12-19); the limit closes only
// connections that declared no intent (CanConnectNetworkPeer).
//
// The client limit exceeded signal (the wire contract the client recognizes):
//   - H1 (WebSocket and H1+ framed): one 5 byte binary message, transport
//     control 3 followed by the big-endian uint32 close reason 1, then on
//     WebSocket a close frame with code 4001, then the socket closes.
//   - H3 (QUIC, also DNS-carried): the connection closes with application
//     error code 4001.
//
// The client backs off for at least 15 minutes on every transport.
package connect

import (
	"context"
	"encoding/binary"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/internal/timersweep"
	"github.com/urnetwork/server/v2026/model"
)

// the H1 connect handshake header that declares provide intent
const HeaderProvideIntent = "X-UR-Provide-Intent"

// The transport control of the H1 close message. 1 and 2 are the speed test
// controls.
const transportControlClose connect.TransportControl = 3

// the close reason in the H1 close message
const closeReasonClientLimitExceeded uint32 = 1

// the WebSocket close code and QUIC application error code of the client
// limit exceeded close
const clientLimitExceededCloseCode = 4001

const clientLimitExceededCloseText = "client limit exceeded"

// the `transport` label values
const (
	connectTransportH1 = "h1"
	connectTransportH3 = "h3"
)

// The `cause` label value of urnetwork_connect_client_limit_kicks_total. The
// cause `provider_intent`, a declared provider that failed qualification with
// no normal slot free, is gone with that kick.
const clientLimitKickCauseConcurrentClientLimit = "concurrent_client_limit"

var provideIntentConnectionsGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "provide_intent_connections",
		Help:      "Live connect transports by declared provide intent",
	},
	[]string{"transport", "intent"},
)

var clientLimitKicksCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "client_limit_kicks_total",
		Help:      "Client limit exceeded closes sent (mode enforced)",
	},
	[]string{"transport", "cause", "mode"},
)

var provideIntentCheckErrorsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "provide_intent_check_errors_total",
		Help:      "Provider intent check store errors; the check fails open and retries at its next observation",
	},
	[]string{"transport"},
)

// Every label value is exported from the start, so a rate is defined before
// the first event.
func init() {
	for _, transport := range []string{connectTransportH1, connectTransportH3} {
		for _, intent := range []string{"declared", "none"} {
			provideIntentConnectionsGauge.WithLabelValues(transport, intent)
		}
		clientLimitKicksCounter.WithLabelValues(transport, clientLimitKickCauseConcurrentClientLimit, "enforced")
		provideIntentCheckErrorsCounter.WithLabelValues(transport)
	}
	prometheus.MustRegister(
		provideIntentConnectionsGauge,
		clientLimitKicksCounter,
		provideIntentCheckErrorsCounter,
	)
}

// Exactly `1` declares intent; anything else, or no header, is no intent.
func provideIntentFromHeader(header http.Header) bool {
	return strings.TrimSpace(header.Get(HeaderProvideIntent)) == "1"
}

// Holds the provide intent gauge of one live transport until the returned
// release.
func trackProvideIntentConnection(transport string, provideIntent bool) func() {
	intent := "none"
	if provideIntent {
		intent = "declared"
	}
	gauge := provideIntentConnectionsGauge.WithLabelValues(transport, intent)
	gauge.Inc()
	return gauge.Dec
}

// The H1 close message: transport control 3 and the close reason.
func clientLimitExceededControlMessage() []byte {
	message := make([]byte, 5)
	message[0] = transportControlClose
	binary.BigEndian.PutUint32(message[1:5], closeReasonClientLimitExceeded)
	return message
}

// Sends the client limit exceeded signal on an H1 connection. The caller must
// be the connection's only writer and closes the connection afterwards.
func writeConnectH1ClientLimitExceeded(ws connect.H1MessageConn, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if err := ws.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, clientLimitExceededControlMessage()); err != nil {
		return err
	}
	if websocketConn, ok := connect.H1WebSocketConn(ws); ok {
		// best effort: the control message above is the signal
		return websocketConn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(clientLimitExceededCloseCode, clientLimitExceededCloseText),
			deadline,
		)
	}
	return nil
}

// Sends the client limit exceeded signal on an H3 connection, closing it.
func closeConnectQuicClientLimitExceeded(conn *quic.Conn) error {
	return conn.CloseWithError(quic.ApplicationErrorCode(clientLimitExceededCloseCode), clientLimitExceededCloseText)
}

// Counts a sent client limit exceeded close.
func countClientLimitKick(transport string, cause string) {
	clientLimitKicksCounter.WithLabelValues(transport, cause, "enforced").Inc()
}

// The timing of the provider intent check of one connection.
type ProviderIntentCheckSettings struct {
	// how often a connection observes its client's state and refreshes its
	// presence
	ObserveInterval time.Duration
	// how long the presence of a connection lasts without a refresh
	PresenceTimeout time.Duration
	// a check due longer ago than this means the client's check chain stopped
	// (it ran while the client was away), so the connection starts it again
	OverdueCheckTimeout time.Duration
	// a connection starts a stopped check chain at most once per interval
	MinScheduleInterval time.Duration
	// set from ExchangeSettings.EnableNetworkPeers in NewConnectHandler (the
	// single network-peers switch): a connection of a network whose peers are
	// off is recorded in its connected registries only with registration on,
	// like every other registration
	EnableNetworkPeers bool
}

// Two minutes between observations bound the time to act on a decision of the
// taskworker check at one redis call per intent connection per interval, and
// the presence outlives two missed observations.
func DefaultProviderIntentCheckSettings() *ProviderIntentCheckSettings {
	return &ProviderIntentCheckSettings{
		ObserveInterval:     2 * time.Minute,
		PresenceTimeout:     6 * time.Minute,
		OverdueCheckTimeout: 5 * time.Minute,
		MinScheduleInterval: 15 * time.Minute,
		// overridden in NewConnectHandler from ExchangeSettings.EnableNetworkPeers;
		// this default is only the pre-wiring value
		EnableNetworkPeers: false,
	}
}

// The model calls of the provider intent check, a seam for deterministic tests.
type providerIntentStore interface {
	// starts or resumes the client's qualification for a new intent connection
	// that reported `appVersion` (empty for none)
	connect(ctx context.Context, networkId server.Id, clientId server.Id, appVersion string, presenceTimeout time.Duration) model.ProviderIntentConnectResult
	// refreshes the client's presence and reads its live state
	observe(ctx context.Context, networkId server.Id, clientId server.Id, presenceTimeout time.Duration) *model.ProviderIntentState
	// records the connection in the connected registries of a network whose
	// peers are off, for a ttl
	count(ctx context.Context, networkId server.Id, clientId server.Id, ttl time.Duration)
	// starts the client's check chain, or pulls a pending check forward
	scheduleCheck(ctx context.Context, networkId server.Id, clientId server.Id, runAt time.Time)
	now() time.Time
}

// The production store: redis state, the taskworker check and pro.yml.
type modelProviderIntentStore struct{}

// See ConnectProviderIntent.
func (self modelProviderIntentStore) connect(ctx context.Context, networkId server.Id, clientId server.Id, appVersion string, presenceTimeout time.Duration) model.ProviderIntentConnectResult {
	return model.ConnectProviderIntent(ctx, networkId, clientId, appVersion, presenceTimeout)
}

// See ObserveProviderIntent.
func (self modelProviderIntentStore) observe(ctx context.Context, networkId server.Id, clientId server.Id, presenceTimeout time.Duration) *model.ProviderIntentState {
	return model.ObserveProviderIntent(ctx, networkId, clientId, presenceTimeout)
}

// See CountProviderIntentConnection.
func (self modelProviderIntentStore) count(ctx context.Context, networkId server.Id, clientId server.Id, ttl time.Duration) {
	model.CountProviderIntentConnection(ctx, networkId, clientId, ttl)
}

// See ScheduleProviderIntentCheck.
func (self modelProviderIntentStore) scheduleCheck(ctx context.Context, networkId server.Id, clientId server.Id, runAt time.Time) {
	controller.ScheduleProviderIntentCheck(ctx, networkId, clientId, runAt)
}

// The server clock.
func (self modelProviderIntentStore) now() time.Time {
	return server.NowUtc()
}

// The provider intent check of one connection that declared intent. Start runs
// on the handler goroutine before the connection serves; Run is the
// connection's observation loop, owned by the handler's workers. Not safe for
// concurrent use: Run continues on the state Start left.
type providerIntentCheck struct {
	ctx       context.Context
	networkId server.Id
	clientId  server.Id
	// the connection's app version as its client info reports it, empty when
	// unknown: another version than the client's last ends a DNS back-off
	// (model.ConnectProviderIntent)
	appVersion string
	transport  string
	settings   *ProviderIntentCheckSettings
	store      providerIntentStore
	// the observation timer waits here, off the runtime's timer heaps
	// (CPUOPT7 §11). Nil gives the timer a sweep of its own.
	timerSweep *timersweep.Sweep

	// the check chain must be started (or pulled forward) by Run
	scheduleCheck bool
	// the last time this connection started the check chain
	scheduleTime time.Time
}

// A check for one connection, on the production store. `ctx` is the
// connection's lifetime, `appVersion` the app version its client info reports,
// and timerSweep the process's sweep.
func newProviderIntentCheck(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	appVersion string,
	transport string,
	settings *ProviderIntentCheckSettings,
	timerSweep *timersweep.Sweep,
) *providerIntentCheck {
	check := newProviderIntentCheckWithStore(ctx, networkId, clientId, transport, settings, modelProviderIntentStore{}, timerSweep)
	check.appVersion = appVersion
	return check
}

// A check on a given store, for tests.
func newProviderIntentCheckWithStore(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	transport string,
	settings *ProviderIntentCheckSettings,
	store providerIntentStore,
	timerSweep *timersweep.Sweep,
) *providerIntentCheck {
	if settings == nil || settings.ObserveInterval <= 0 {
		// unset settings would spin the observation loop
		settings = DefaultProviderIntentCheckSettings()
	}
	return &providerIntentCheck{
		ctx:        ctx,
		networkId:  networkId,
		clientId:   clientId,
		transport:  transport,
		settings:   settings,
		store:      store,
		timerSweep: timerSweep,
	}
}

// Runs one store call. A store error fails open (the connection keeps
// serving) and is counted; the next observation retries.
func (self *providerIntentCheck) guard(do func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
			if server.IsDoneError(r) {
				return
			}
			provideIntentCheckErrorsCounter.WithLabelValues(self.transport).Inc()
			if glog.V(1) {
				glog.Infof("[pi]%s check error = %s\n", self.clientId, server.ErrorJsonNoStack(r))
			}
		}
	}()
	do()
	return true
}

// Starts or resumes the client's qualification for this connection. The
// connection serves whatever the client's state.
func (self *providerIntentCheck) Start() {
	var result model.ProviderIntentConnectResult
	if !self.guard(func() {
		result = self.store.connect(self.ctx, self.networkId, self.clientId, self.appVersion, self.settings.PresenceTimeout)
	}) {
		return
	}
	if result.ScheduleCheck {
		self.scheduleCheck = true
	}
	self.count()
}

// Records the connection in its network's connected registries for one
// presence timeout while the network's peers are off
// (model.CountProviderIntentConnection); each observation renews it, so a
// closed connection ages out. A store error fails open.
func (self *providerIntentCheck) count() {
	if !self.settings.EnableNetworkPeers {
		return
	}
	self.guard(func() {
		self.store.count(self.ctx, self.networkId, self.clientId, self.settings.PresenceTimeout)
	})
}

// One observation: refreshes the presence. A client whose record expired
// starts again; a check overdue past the stopped chain timeout starts the
// chain again.
func (self *providerIntentCheck) observe() {
	now := self.store.now()
	var state *model.ProviderIntentState
	if !self.guard(func() {
		state = self.store.observe(self.ctx, self.networkId, self.clientId, self.settings.PresenceTimeout)
	}) {
		return
	}
	if state == nil {
		self.Start()
		return
	}
	if !now.Before(state.CheckTime.Add(self.settings.OverdueCheckTimeout)) {
		self.scheduleCheck = true
	}
	self.count()
}

// Starts the check chain when asked, at most once per interval.
func (self *providerIntentCheck) scheduleCheckIfNeeded() {
	if !self.scheduleCheck {
		return
	}
	now := self.store.now()
	if !self.scheduleTime.IsZero() && now.Before(self.scheduleTime.Add(self.settings.MinScheduleInterval)) {
		return
	}
	if self.guard(func() {
		self.store.scheduleCheck(self.ctx, self.networkId, self.clientId, now)
	}) {
		self.scheduleCheck = false
		self.scheduleTime = now
	}
}

// The observation loop, until the connection ends. Each observation waits
// ObserveInterval from the end of the last pass on the sweep, so it comes at
// that deadline or at most one sweep tick after it, never before, and the
// timer leaves the sweep as the loop returns.
func (self *providerIntentCheck) Run() {
	var observeTimer *timersweep.Timer
	defer func() {
		if observeTimer != nil {
			observeTimer.Stop()
		}
	}()
	for {
		self.scheduleCheckIfNeeded()
		if observeTimer == nil {
			observeTimer = self.timerSweep.NewTimer(self.settings.ObserveInterval)
		} else {
			observeTimer.Reset(self.settings.ObserveInterval)
		}
		select {
		case <-self.ctx.Done():
			return
		case <-observeTimer.C:
		}
		self.observe()
	}
}
