// The connection side of provider intent (model/provider_intent_model.go). A
// connection declares intent with the H1 `X-UR-Provide-Intent: 1` header or the
// Auth frame's `provide_intent` field. Only such a connection runs the provider
// intent check: it starts or resumes the client's qualification when the
// connection opens, keeps the client's intent presence live, and observes the
// state the taskworker check writes. The connection's address group (its
// client address hash, model.ProviderIntentAddressGroup) and its connect group
// (WARP_BLOCK) go with each start: where the runtime control allows it
// (model/provider_failed_exempt_control.go), a client that failed qualification
// is judged against the other failed clients of its network in its address
// group before the network's normal slots. When the client is over the normal
// client limit and enforce_concurrent_clients is on, the connection closes with
// the client limit exceeded signal; while enforcement is dark the same decision
// is only counted (shadow mode).
//
// The client limit exceeded signal (the wire contract the client recognizes):
//   - H1 (WebSocket and H1+ framed): one 5 byte binary message, transport
//     control 3 followed by the big-endian uint32 close reason 1, then on
//     WebSocket a close frame with code 4001, then the socket closes.
//   - H3 (QUIC, also DNS-carried): the connection closes with application
//     error code 4001.
//
// The text of the close frame and of the QUIC close says why
// (clientLimitExceededCloseTextOf). The reason and the codes never change with
// it: a client holds its dials only for reason 1 and code 4001, and redials at
// once on any other.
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

// The close text of a provider that failed its checks and found no free slot.
// It begins with clientLimitExceededCloseText, and fits a WebSocket close frame
// (123 bytes).
const clientLimitExceededProviderCloseText = clientLimitExceededCloseText + ": this provider failed its checks and its account has no free client slot"

// the `transport` label values
const (
	connectTransportH1 = "h1"
	connectTransportH3 = "h3"
)

// the `cause` label values of urnetwork_connect_client_limit_kicks_total
const (
	clientLimitKickCauseProviderIntent        = "provider_intent"
	clientLimitKickCauseConcurrentClientLimit = "concurrent_client_limit"
)

var provideIntentConnectionsGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "provide_intent_connections",
		Help:      "Live connect transports by declared provide intent",
	},
	[]string{"transport", "intent"},
)

// the `slot` label values of
// urnetwork_connect_provider_intent_failed_connections
const (
	providerIntentFailedSlotGroupExempt = "group_exempt"
	providerIntentFailedSlotNormal      = "normal_slot"
)

var providerIntentFailedConnectionsGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "provider_intent_failed_connections",
		Help:      "Live connections of providers that failed qualification, by what lets them in: exempt in their address group, or a normal client slot",
	},
	[]string{"transport", "slot"},
)

var clientLimitKicksCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "client_limit_kicks_total",
		Help:      "Client limit exceeded closes sent (enforced) or computed but not sent while enforce_concurrent_clients is false (shadow)",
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
		for _, cause := range []string{clientLimitKickCauseProviderIntent, clientLimitKickCauseConcurrentClientLimit} {
			for _, mode := range []string{"enforced", "shadow"} {
				clientLimitKicksCounter.WithLabelValues(transport, cause, mode)
			}
		}
		for _, slot := range []string{providerIntentFailedSlotGroupExempt, providerIntentFailedSlotNormal} {
			providerIntentFailedConnectionsGauge.WithLabelValues(transport, slot)
		}
		provideIntentCheckErrorsCounter.WithLabelValues(transport)
	}
	prometheus.MustRegister(
		provideIntentConnectionsGauge,
		providerIntentFailedConnectionsGauge,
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

// The close text for the cause of a client limit exceeded close.
func clientLimitExceededCloseTextOf(cause string) string {
	if cause == clientLimitKickCauseProviderIntent {
		return clientLimitExceededProviderCloseText
	}
	return clientLimitExceededCloseText
}

// Sends the client limit exceeded signal on an H1 connection. The caller must
// be the connection's only writer and closes the connection afterwards.
func writeConnectH1ClientLimitExceeded(ws connect.H1MessageConn, cause string, timeout time.Duration) error {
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
			websocket.FormatCloseMessage(clientLimitExceededCloseCode, clientLimitExceededCloseTextOf(cause)),
			deadline,
		)
	}
	return nil
}

// Sends the client limit exceeded signal on an H3 connection, closing it.
func closeConnectQuicClientLimitExceeded(conn *quic.Conn, cause string) error {
	return conn.CloseWithError(quic.ApplicationErrorCode(clientLimitExceededCloseCode), clientLimitExceededCloseTextOf(cause))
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
	// single network-peers switch): an admitted connection of a network whose
	// peers are off is counted toward its client limit only with registration
	// on, like every other registration
	EnableNetworkPeers bool
	// the process's connect group, which the control allows failed providers'
	// exemptions by. Set from WARP_BLOCK in NewConnectHandler when empty; a
	// process without one never exempts them.
	ConnectGroup string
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
	// that reported `appVersion` (empty for none) from `addressGroup` (empty
	// when unknown) on `connectGroup`
	connect(ctx context.Context, networkId server.Id, clientId server.Id, appVersion string, addressGroup string, connectGroup string, presenceTimeout time.Duration) model.ProviderIntentConnectResult
	// refreshes the client's presence and reads its live state
	observe(ctx context.Context, networkId server.Id, clientId server.Id, presenceTimeout time.Duration) *model.ProviderIntentState
	// counts the admitted connection toward the client limit of a network whose
	// peers are off, for a ttl
	count(ctx context.Context, networkId server.Id, clientId server.Id, ttl time.Duration)
	// keeps the normal slot of a failed client whose connection from
	// `addressGroup` on `connectGroup` ended, where the control allows it
	keepSlot(ctx context.Context, networkId server.Id, clientId server.Id, addressGroup string, connectGroup string)
	// starts the client's check chain, or pulls a pending check forward
	scheduleCheck(ctx context.Context, networkId server.Id, clientId server.Id, runAt time.Time)
	// enforce_concurrent_clients
	enforced() bool
	now() time.Time
}

// The production store: redis state, the taskworker check and pro.yml.
type modelProviderIntentStore struct{}

// See ConnectProviderIntent.
func (self modelProviderIntentStore) connect(ctx context.Context, networkId server.Id, clientId server.Id, appVersion string, addressGroup string, connectGroup string, presenceTimeout time.Duration) model.ProviderIntentConnectResult {
	return model.ConnectProviderIntent(ctx, networkId, clientId, appVersion, addressGroup, connectGroup, presenceTimeout)
}

// See ObserveProviderIntent.
func (self modelProviderIntentStore) observe(ctx context.Context, networkId server.Id, clientId server.Id, presenceTimeout time.Duration) *model.ProviderIntentState {
	return model.ObserveProviderIntent(ctx, networkId, clientId, presenceTimeout)
}

// See CountProviderIntentConnection.
func (self modelProviderIntentStore) count(ctx context.Context, networkId server.Id, clientId server.Id, ttl time.Duration) {
	model.CountProviderIntentConnection(ctx, networkId, clientId, ttl)
}

// See KeepProviderIntentSlot.
func (self modelProviderIntentStore) keepSlot(ctx context.Context, networkId server.Id, clientId server.Id, addressGroup string, connectGroup string) {
	model.KeepProviderIntentSlot(ctx, networkId, clientId, addressGroup, connectGroup)
}

// See ScheduleProviderIntentCheck.
func (self modelProviderIntentStore) scheduleCheck(ctx context.Context, networkId server.Id, clientId server.Id, runAt time.Time) {
	controller.ScheduleProviderIntentCheck(ctx, networkId, clientId, runAt)
}

// pro.yml enforce_concurrent_clients, read live.
func (self modelProviderIntentStore) enforced() bool {
	return model.Pro().EnforceConcurrentClients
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
	// the address group of the connection's client address, empty when
	// unknown: a failed client is exempt at most among the first few failed
	// clients of its network in its group (model.ConnectProviderIntent)
	addressGroup string
	transport    string
	settings     *ProviderIntentCheckSettings
	store        providerIntentStore
	// the observation timer waits here, off the runtime's timer heaps
	// (CPUOPT7 §11). Nil gives the timer a sweep of its own.
	timerSweep *timersweep.Sweep

	// the check chain must be started (or pulled forward) by Run
	scheduleCheck bool
	// the last time this connection started the check chain
	scheduleTime time.Time
	// the current over limit decision was counted in shadow mode
	shadowCounted bool
	// the slot this connection counts under in the failed connections gauge,
	// empty for none
	failedSlot string
}

// A check for one connection, on the production store. `ctx` is the
// connection's lifetime, `appVersion` the app version its client info reports,
// `clientAddress` the connection's client address and timerSweep the
// process's sweep.
func newProviderIntentCheck(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	appVersion string,
	clientAddress string,
	transport string,
	settings *ProviderIntentCheckSettings,
	timerSweep *timersweep.Sweep,
) *providerIntentCheck {
	check := newProviderIntentCheckWithStore(ctx, networkId, clientId, transport, settings, modelProviderIntentStore{}, timerSweep)
	check.appVersion = appVersion
	check.addressGroup = model.ProviderIntentAddressGroup(clientAddress)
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

// Starts or resumes the client's qualification for this connection. False
// means the client is over the limit with enforcement on: the caller closes
// the connection with the client limit exceeded signal.
func (self *providerIntentCheck) Start() bool {
	var result model.ProviderIntentConnectResult
	if !self.guard(func() {
		result = self.store.connect(self.ctx, self.networkId, self.clientId, self.appVersion, self.addressGroup, self.settings.ConnectGroup, self.settings.PresenceTimeout)
	}) {
		return true
	}
	if result.ScheduleCheck {
		self.scheduleCheck = true
	}
	admitted := self.decide(result.State)
	if admitted {
		self.count()
	}
	return admitted
}

// Counts the admitted connection toward its network's client limit for one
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

// Counts the connection in the failed connections gauge under the slot of the
// observed state, and out of the slot it had before.
func (self *providerIntentCheck) trackFailedSlot(state *model.ProviderIntentState) {
	slot := ""
	if state != nil && state.Status == model.ProviderIntentStatusNormal {
		slot = providerIntentFailedSlotNormal
		if state.GroupExempt {
			slot = providerIntentFailedSlotGroupExempt
		}
	}
	if slot == self.failedSlot {
		return
	}
	if self.failedSlot != "" {
		providerIntentFailedConnectionsGauge.WithLabelValues(self.transport, self.failedSlot).Dec()
	}
	if slot != "" {
		providerIntentFailedConnectionsGauge.WithLabelValues(self.transport, slot).Inc()
	}
	self.failedSlot = slot
}

// How long the end of a connection may take to keep its client's slot.
const providerIntentKeepSlotTimeout = 5 * time.Second

// Leaves the failed connections gauge as the connection ends, and keeps the
// client's slot when the connection held a normal one, so a provider that
// restarts finds it (model.KeepProviderIntentSlot, which reads the client's
// live state: a connection closed over the limit keeps none). The connection's
// context has usually ended by now. The handler calls it after its workers
// ended, so never beside Run.
func (self *providerIntentCheck) Close() {
	heldNormalSlot := self.failedSlot == providerIntentFailedSlotNormal
	self.trackFailedSlot(nil)
	if !heldNormalSlot {
		return
	}
	self.guard(func() {
		keepCtx, cancel := context.WithTimeout(context.WithoutCancel(self.ctx), providerIntentKeepSlotTimeout)
		defer cancel()
		self.store.keepSlot(keepCtx, self.networkId, self.clientId, self.addressGroup, self.settings.ConnectGroup)
	})
}

// Acts on an observed state: false when the connection must close. An over
// limit state is counted once per decision in shadow mode.
func (self *providerIntentCheck) decide(state *model.ProviderIntentState) bool {
	self.trackFailedSlot(state)
	if state == nil || state.Status != model.ProviderIntentStatusOverLimit {
		self.shadowCounted = false
		return true
	}
	if self.store.enforced() {
		return false
	}
	if !self.shadowCounted {
		self.shadowCounted = true
		clientLimitKicksCounter.WithLabelValues(self.transport, clientLimitKickCauseProviderIntent, "shadow").Inc()
	}
	return true
}

// One observation: refreshes the presence and decides on the live state. A
// client whose record expired starts again; a check overdue past the stopped
// chain timeout starts the chain again.
func (self *providerIntentCheck) observe() bool {
	now := self.store.now()
	var state *model.ProviderIntentState
	if !self.guard(func() {
		state = self.store.observe(self.ctx, self.networkId, self.clientId, self.settings.PresenceTimeout)
	}) {
		return true
	}
	if state == nil {
		return self.Start()
	}
	if !now.Before(state.CheckTime.Add(self.settings.OverdueCheckTimeout)) {
		self.scheduleCheck = true
	}
	admitted := self.decide(state)
	if admitted {
		self.count()
	}
	return admitted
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

// The observation loop. Returns false when the client went over the limit with
// enforcement on (the caller closes with the client limit exceeded signal), and
// true when the connection ended. Each observation waits ObserveInterval from
// the end of the last pass on the sweep, so it comes at that deadline or at
// most one sweep tick after it, never before, and the timer leaves the sweep
// as the loop returns.
func (self *providerIntentCheck) Run() bool {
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
			return true
		case <-observeTimer.C:
		}
		if !self.observe() {
			return false
		}
	}
}
