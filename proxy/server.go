package proxy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/proxy"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"gvisor.dev/gvisor/pkg/tcpip"
)

// wgPeersGauge is the wg device's registered peer table size. Updated on
// every peer-set change (add / sync / reconcile), so a post-deploy collapse
// is visible without grepping the `[wg]... clients` log counts.
var wgPeersGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_peers",
		Help:      "Configured wg clients on this instance; with on-demand peers, wg_device_peers counts the device's peers",
	},
)

// Who still connects without a shared secret: the configured clients by whether
// they have one (model/network_client_proxy_wg_peer_model.go).
var wgClientsBySecretGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_clients_by_secret",
		Help:      "Configured WireGuard clients on this instance by whether their config has a shared secret (yes, no)",
	},
	[]string{"secret"},
)

// What a delivery or a full sync leaves out, by reason, as in the
// `[wg]... clients` log line. A client that is left out gets no answer to its
// handshake, so nothing else says why. not_in_plan is the reason that a plan
// refusal has at the other protocols (proxyDialReasonNotInPlan). Any increase of
// secret_unreadable wants a look at proxy.yml's secrets: a peer is never added
// without its secret.
var wgClientsLeftOutCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_clients_left_out_total",
		Help:      "WireGuard clients left out of a delivery or full sync, by reason (no_config, wrong_server_key, credential, not_in_plan, secret_unreadable, address_taken); a full sync counts every client it leaves out again",
	},
	[]string{"reason"},
)

const (
	wgLeftOutNoConfig         = "no_config"
	wgLeftOutWrongServerKey   = "wrong_server_key"
	wgLeftOutCredential       = "credential"
	wgLeftOutNotInPlan        = proxyDialReasonNotInPlan
	wgLeftOutSecretUnreadable = "secret_unreadable"
	wgLeftOutAddressTaken     = "address_taken"
)

const (
	wgSecretLabelYes = "yes"
	wgSecretLabelNo  = "no"
)

func wgSecretLabel(preshared bool) string {
	if preshared {
		return wgSecretLabelYes
	}
	return wgSecretLabelNo
}

var defaultDeviceRpcH1PlusStats = &connect.H1PlusStats{}

// With on-demand peers (proxyWgPeersOnDemandFromConfig) the device holds a
// peer only for clients that handshook recently; wg_peers counts the
// configured clients.
var wgDevicePeersGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_device_peers",
		Help:      "WireGuard peers on this instance's device, each with its goroutines and queues",
	},
)

var wgPeerEvictionsGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_peer_evictions",
		Help:      "WireGuard on-demand peers removed for idleness by this instance's device",
	},
)

var wgPeerMissGauge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_peer_misses",
		Help:      "WireGuard handshake initiations from keys without a device peer, by bounded outcome",
	},
	[]string{"outcome"},
)

const defaultWgPeersOnDemand = true

// The wg peer registration mode from the proxy config:
//
//	wg_peers_on_demand: true
//
// On by default: a configured client gets a device peer only when it
// handshakes, and loses it after the idle bound (proxy repo
// WgProxySettings.PeersOnDemand). false restores eager registration, where
// every configured client of the block holds a peer with two goroutines and
// its queues whether or not it ever connects. Read once, when the process
// builds its wg server, so a change applies at each block's next start. A
// missing resource or key keeps the default; so does a value that is not a
// boolean, with one error line, because a typo must not change the memory
// profile of every block at the next restart.
func proxyWgPeersOnDemandFromConfig() bool {
	const key = "wg_peers_on_demand"
	resource, err := server.Config.SimpleResource("proxy.yml")
	if err != nil {
		// an absent resource is the default; an unreadable one is reported
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[wg]proxy.yml is unreadable; %s keeps %t\n", key, defaultWgPeersOnDemand)
		}
		return defaultWgPeersOnDemand
	}
	values, err := resource.ParseE()
	if err != nil {
		glog.Errorf("[wg]proxy.yml does not parse; %s keeps %t\n", key, defaultWgPeersOnDemand)
		return defaultWgPeersOnDemand
	}
	value, ok := values[key]
	if !ok {
		return defaultWgPeersOnDemand
	}
	onDemand, ok := value.(bool)
	if !ok {
		glog.Errorf("[wg]proxy.yml: %s must be true or false, not %v (%T); keeping %t\n", key, value, value, defaultWgPeersOnDemand)
		return defaultWgPeersOnDemand
	}
	glog.Infof("[wg]proxy.yml: %s = %t\n", key, onDemand)
	return onDemand
}

// updateWgPeerMetrics publishes the device's peer population and its
// cumulative on-demand outcomes for one device generation.
func updateWgPeerMetrics(stats proxy.WgPeerStats) {
	wgDevicePeersGauge.Set(float64(stats.PeerCount))
	wgPeerEvictionsGauge.Set(float64(stats.EvictedPeerCount))
	wgPeerMissGauge.WithLabelValues("accepted").Set(float64(stats.PeerMiss.Accepted))
	wgPeerMissGauge.WithLabelValues("refused").Set(float64(stats.PeerMiss.Refused))
	wgPeerMissGauge.WithLabelValues("negative_cache_hit").Set(float64(stats.PeerMiss.NegativeCacheHits))
	wgPeerMissGauge.WithLabelValues("coalesced").Set(float64(stats.PeerMiss.Coalesced))
	wgPeerMissGauge.WithLabelValues("rate_limited").Set(float64(stats.PeerMiss.RateLimited))
	wgPeerMissGauge.WithLabelValues("handler_failure").Set(float64(stats.PeerMiss.HandlerFailures))
	wgPeerMissGauge.WithLabelValues("handler_timeout").Set(float64(stats.PeerMiss.HandlerTimeouts))
	wgPeerMissGauge.WithLabelValues("create_failure").Set(float64(stats.PeerMiss.CreateFailures))
}

var wgInboundPeerQueueDropPacketsGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_inbound_peer_queue_drop_packets",
		Help:      "WireGuard ingress packets refused because one peer's queue was full or its lifecycle was transitioning",
	},
)

var wgReceiveRoutineFailuresGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_receive_routine_failures",
		Help:      "Unexpected WireGuard socket receive-routine failures in this process",
	},
)

var wgInboundDecryptionQueueDropPacketsGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_inbound_decryption_queue_drop_packets",
		Help:      "WireGuard ingress packets refused because the device-global decryption queue was full",
	},
)

// This artifact capability is intentionally identity-free. The monitor joins
// it to the exact process identity and treats absence as unknown: a canceled
// manager is not fully retired until its admitted constructors, device
// workers, shared NetworkSpace, and SDK-owned child lifetimes have joined.
var lifecycleJoinEnabledGauge = prometheus.NewGaugeFunc(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "lifecycle_join_enabled",
		Help:      "Whether Proxy manager and SDK-owned device lifetimes are synchronously joined during external shutdown",
	},
	func() float64 { return 1 },
)

func init() {
	prometheus.MustRegister(server.NewH1PlusCollector("proxy", connect.H1FramerXlProtocol, defaultDeviceRpcH1PlusStats))
	prometheus.MustRegister(wgPeersGauge)
	prometheus.MustRegister(wgClientsBySecretGauge)
	prometheus.MustRegister(wgClientsLeftOutCounter)
	prometheus.MustRegister(wgDevicePeersGauge)
	prometheus.MustRegister(wgPeerEvictionsGauge)
	prometheus.MustRegister(wgPeerMissGauge)
	prometheus.MustRegister(wgInboundPeerQueueDropPacketsGauge)
	prometheus.MustRegister(wgInboundDecryptionQueueDropPacketsGauge)
	prometheus.MustRegister(wgReceiveRoutineFailuresGauge)
	prometheus.MustRegister(lifecycleJoinEnabledGauge)
}

const InternalSocksPort = 8080
const InternalHttpPort = 8081
const InternalHttpsPort = 8082
const InternalApiPort = 8083
const InternalWgPort = 8084

// InternalOpenVpnPort is 8085 (openvpn_server.go).

// How long a hosted proxy works on one CONNECT or SOCKS request before it is
// answered that the proxy found no way to the destination. Many clients give up
// after 30 seconds. An answer that comes only then is never seen, and a proxy
// that has no exit looks like one that does not answer, so the answer comes
// with time to reach a client far away.
const hostedProxyConnectBudget = 25 * time.Second

func DefaultProxySettings() *ProxySettings {
	// HttpProxy interprets ProxyConnectTimeout as the first retry backoff and
	// ProxyConnectBudget as the bound on all of a CONNECT's retries. Follow its
	// production default for the backoff, so a transient hosted-device dial
	// failure can recover inside an ordinary client request deadline.
	httpProxySettings := proxy.DefaultHttpProxySettings()
	return &ProxySettings{
		EnableDeviceRpcH1Plus:    true,
		DeviceRpcH1PlusStats:     defaultDeviceRpcH1PlusStats,
		SocksPort:                InternalSocksPort,
		HttpPort:                 InternalHttpPort,
		HttpsPort:                InternalHttpsPort,
		WgPort:                   InternalWgPort,
		OpenVpnPort:              InternalOpenVpnPort,
		ProxyReadTimeout:         30 * time.Second,
		ProxyWriteTimeout:        15 * time.Second,
		ProxyIdleTimeout:         5 * time.Minute,
		ProxyTlsHandshakeTimeout: 30 * time.Second,
		ProxyConnectTimeout:      httpProxySettings.ProxyConnectTimeout,
		ProxyConnectBudget:       hostedProxyConnectBudget,
		NotificationTimeout:      5 * time.Second,
		MaxRequestBytes:          32 * model.Kib,
		EventRateLimitTimeout:    1 * time.Second,
		ReconcileTimeout:         30 * time.Minute,
		EnableDrain:              true,
		DrainGraceTimeout:        2 * time.Minute,
		DrainBeforeExitTimeout:   10 * time.Second,
		ActivityFlushTimeout:     1 * time.Minute,
		EnablePrewarm:            true,
		PrewarmActivityWindow:    10 * time.Minute,
		PrewarmConcurrency:       8,
		PrewarmReadyTimeout:      30 * time.Second,
		PrewarmTimeout:           2 * time.Minute,
		EnableWgHandoff:          true,
		WgHandoffActivityWindow:  10 * time.Minute,
		// generous: warpctl's host drain flock serializes blocks, so the old
		// instance's drain-end export can land up to ~blocks x (grace + exit +
		// replacement startup) after this instance becomes ready
		WgHandoffPollTimeout:  15 * time.Minute,
		WgHandoffPollInterval: 1 * time.Second,
		// from export-seen (not from boot): covers the old instance's exit +
		// conntrack flush + the clients' first post-flush packets
		WgHandoffInitiateTimeout: 5 * time.Minute,
		WgHandoffInitiatePace:    5 * time.Second,
		// must outlive WgHandoffPollTimeout with margin (see the field comment)
		WgHandoffRequestTtl: 20 * time.Minute,

		// the device's own key lifetime: a client with traffic re-handshakes
		// every two minutes and a silent one lets its keys expire at three
		WgSessionWindow:        3 * time.Minute,
		WgSessionSampleTimeout: 15 * time.Second,

		// a window that lost its exits gets as long to refill as a new window
		// gets to form (connect's 45 s outcome deadline and its 45 s rebuild),
		// with margin, before its dials are refused at once
		ProxyDeviceUnroutableHold: 2 * time.Minute,
	}
}

type ProxySettings struct {
	// EnableDeviceRpcH1Plus accepts authenticated urnetwork-framerxl/1 in
	// addition to WebSocket. On by default; false opts out.
	EnableDeviceRpcH1Plus bool
	DeviceRpcH1PlusStats  *connect.H1PlusStats
	// Ingress ports are settings instead of constructor-local constants so
	// independent instances (including tests and overlapping local
	// environments) can bind disjoint sockets. Production defaults retain the
	// established service ports above.
	SocksPort int
	HttpPort  int
	HttpsPort int
	WgPort    int
	// udp and tcp, one number (openvpn_server.go)
	OpenVpnPort int

	ProxyReadTimeout         time.Duration
	ProxyWriteTimeout        time.Duration
	ProxyIdleTimeout         time.Duration
	ProxyTlsHandshakeTimeout time.Duration
	ProxyConnectTimeout      time.Duration
	ProxyConnectBudget       time.Duration
	NotificationTimeout      time.Duration
	MaxRequestBytes          model.ByteCount
	EventRateLimitTimeout    time.Duration
	// how often the wg peers are reconciled against the full set of proxy
	// clients for this host/block. The reconcile re-applies the full set
	// (healing clients dropped by a partial restore) and removes peers whose
	// proxy client no longer exists. <= 0 disables the reconcile.
	ReconcileTimeout time.Duration

	// graceful drain on SIGTERM (PROXYDRAIN1.md §3.2). When disabled, SIGTERM
	// tears everything down immediately (the pre-drain behavior).
	EnableDrain bool
	// DrainGraceTimeout bounds how long established socks/http tunnels (and
	// the pinned wg flows, which cannot migrate until this process exits)
	// keep being served after SIGTERM. It trades customer continuity against
	// rollout time: the host drain flock serializes blocks, so a host-wide
	// rollout takes up to blocks x this value in the worst case.
	DrainGraceTimeout time.Duration
	// DrainBeforeExitTimeout bounds the before-exit hooks (e.g. the wg
	// endpoint handoff export) so a stuck hook cannot hang the shutdown.
	DrainBeforeExitTimeout time.Duration

	// activity tracking + pre-warm (PROXYDRAIN1.md §3.3). The instance
	// flushes its recently active proxy ids to a per-(host, block) redis set
	// every ActivityFlushTimeout (<= 0 disables); a replacement instance
	// pre-warms devices for clients active within PrewarmActivityWindow so
	// the post-deploy first packet hits a warm device.
	ActivityFlushTimeout  time.Duration
	EnablePrewarm         bool
	PrewarmActivityWindow time.Duration
	// PrewarmConcurrency bounds concurrent device creations (each is a db
	// load + platform dial), so the startup pre-warm cannot herd.
	PrewarmConcurrency  int
	PrewarmReadyTimeout time.Duration
	// PrewarmTimeout bounds the whole pre-warm pass.
	PrewarmTimeout time.Duration

	// wg endpoint handoff (PROXYDRAIN1.md §3.4): at drain end the instance
	// exports its active peers' learned endpoints; the replacement seeds
	// them and initiates handshakes from the server side, so wg clients
	// re-establish in ~1 RTT after the deploy's conntrack flush instead of
	// waiting out their own dead-session timers. The export doubles as the
	// old instance's drain-complete beacon: the replacement holds identity
	// restoration across every early open path, then releases it and runs
	// device pre-warm after the export (or the poll budget). Reused identities
	// therefore never run live in both containers during the drain grace
	// (REVIEW2-UPDATE1 §4.4).
	EnableWgHandoff bool
	// WgHandoffActivityWindow filters the export to peers with a recent
	// handshake — the ones plausibly still there to answer an initiation.
	WgHandoffActivityWindow time.Duration
	// WgHandoffPollTimeout bounds how long a ready replacement waits for the
	// old instance's generation-tagged drain-end export before proceeding
	// without it (the old-instance-crashed fallback). Because the pre-warm
	// is sequenced after this wait, the same budget is the pre-warm gate
	// budget. warpctl's host drain flock serializes blocks, so on a
	// multi-block host the export can land up to ~blocks x (drain grace +
	// exit + replacement startup) after this instance becomes ready — keep
	// this generous (default 15min), and keep WgHandoffRequestTtl above it.
	WgHandoffPollTimeout time.Duration
	// WgHandoffPollInterval is how often a ready replacement checks for the
	// generation-tagged export that the old instance produces at drain end.
	WgHandoffPollInterval time.Duration
	// WgHandoffInitiateTimeout bounds the replacement's handshake initiation
	// loop. The budget starts when the export appears — not at instance
	// boot — so it only needs to cover the old instance's exit + conntrack
	// flush + the clients' first post-flush packets; a long serialized host
	// drain ahead of this block cannot eat it (REVIEW2-UPDATE1 §5.6).
	// Initiations before the flush are harmlessly blackholed.
	WgHandoffInitiateTimeout time.Duration
	WgHandoffInitiatePace    time.Duration
	// WgHandoffRequestTtl is the redis ttl on the handoff keys: the
	// generation request this instance publishes at boot (the old instance
	// reads it at its drain end, so it must survive the whole serialized
	// host drain — keep it > WgHandoffPollTimeout with margin; default
	// 20min) and the drain-end export itself.
	WgHandoffRequestTtl time.Duration

	// WireGuard session metrics (wg_sessions.go, the proxy dashboard). A peer
	// is in session while its newest completed handshake is inside
	// WgSessionWindow; the peer table is sampled every WgSessionSampleTimeout.
	// <= 0 on either disables the sampling.
	WgSessionWindow        time.Duration
	WgSessionSampleTimeout time.Duration

	// How long a device's window may hold no exit, since it last held one or
	// since the device opened, before the device's dials are refused at once
	// (proxy_device_unroutable.go): an HTTP CONNECT is answered 503 and a SOCKS
	// request network unreachable, where each used to wait its whole connect
	// budget and fail. A window that latched failed is refused at once
	// whatever its age. Nonpositive refuses no dial for its window: every dial
	// waits for an exit within its budget.
	ProxyDeviceUnroutableHold time.Duration
}

// Owns the supervisor and every listener it starts. Only the supervisor may
// add workers; completion is published after cancellation, recovery and joins.
// CloseAndWait is concurrent and retryable, and retains real startup failures.
type proxyListenerLifecycle struct {
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	workers   sync.WaitGroup
	stateLock sync.Mutex
	err       error
}

// Acquires completion ownership before a constructor starts any goroutine.
func newProxyListenerLifecycle(ctx context.Context, cancel context.CancelFunc) *proxyListenerLifecycle {
	return &proxyListenerLifecycle{ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

// Starts the sole supervisor. Cancellation precedes worker joins even if setup
// panics or calls Goexit before every listener has been launched.
func (self *proxyListenerLifecycle) start(run func()) {
	go func() {
		defer close(self.done)
		defer func() { self.cancel(); self.workers.Wait() }()
		server.HandleError(run, self.recordError)
	}()
}

// Accounts a listener before launching it, then retains its recovery result.
func (self *proxyListenerLifecycle) startListener(run func()) {
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		server.HandleError(run, self.recordError)
	}()
}

// Expected parent cancellation is not a startup failure; every other recovered
// listener/supervisor error remains visible after subsequent cleanup attempts.
func (self *proxyListenerLifecycle) recordError(err error) {
	if server.IsDoneError(err) {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.err = errors.Join(self.err, err)
}

// Cancels the supplied server context and joins its supervisor/listener tree.
// Callers that retain platform controls supply a child context. A missed bound
// is an explicit failure, not idle.
func (self *proxyListenerLifecycle) CloseAndWait(ctx context.Context) error {
	self.cancel()
	var waitErr error
	select {
	case <-self.done:
	default:
		select {
		case <-self.done:
		case <-ctx.Done():
			waitErr = fmt.Errorf("proxy listener workers did not join: %w", ctx.Err())
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return errors.Join(self.err, waitErr)
}

type socks5Server struct {
	ctx                context.Context
	cancel             context.CancelFunc
	proxyDeviceManager *ProxyDeviceManager
	transportTls       *server.TransportTls
	settings           *ProxySettings
	socksProxy         *proxy.SocksProxy
	lifecycle          *proxyListenerLifecycle
}

func NewSocks5Server(
	ctx context.Context,
	cancel context.CancelFunc,
	proxyDeviceManager *ProxyDeviceManager,
	transportTls *server.TransportTls,
	settings *ProxySettings,
) *socks5Server {
	s := &socks5Server{
		ctx:                ctx,
		lifecycle:          newProxyListenerLifecycle(ctx, cancel),
		cancel:             cancel,
		proxyDeviceManager: proxyDeviceManager,
		transportTls:       transportTls,
		settings:           settings,
	}
	// built here, not in run, so the drain surface (Drain/ActiveCount/
	// WaitIdle) is valid as soon as the constructor returns
	s.socksProxy = s.newSocksProxy()

	s.lifecycle.start(s.run)

	return s
}

// Drain begins the graceful drain of the socks ingress (PROXYDRAIN1.md §3.2):
// listeners close while established relays keep running until the root ctx
// cancels.
func (self *socks5Server) Drain() {
	self.socksProxy.Drain()
}

func (self *socks5Server) ActiveCount() int {
	return self.socksProxy.ActiveCount()
}

// Stats exposes the sibling library's bounded process snapshot.
func (self *socks5Server) Stats() proxy.SocksStatsSnapshot {
	return self.socksProxy.Stats()
}

func (self *socks5Server) WaitIdle(ctx context.Context) bool {
	return self.socksProxy.WaitIdle(ctx)
}

// Joins listener supervisors after hard cancellation. The caller must first
// use Drain and WaitIdle if admitted sessions should finish gracefully.
func (self *socks5Server) CloseAndWait(ctx context.Context) error {
	listenerErr := self.lifecycle.CloseAndWait(ctx)
	select {
	case <-self.lifecycle.done:
		return errors.Join(listenerErr, self.socksProxy.WaitStats(ctx))
	default:
		// A supervisor still running may start the singleton stats worker later.
		return listenerErr
	}
}

func (self *socks5Server) newSocksProxy() *proxy.SocksProxy {
	connectBudget := self.settings.ProxyConnectBudget
	if connectBudget <= 0 {
		connectBudget = proxy.DefaultHttpProxySettings().ProxyConnectBudget
	}
	validUser := func(username string, password string, userAddr string) (valid bool) {
		// The credential callback has no request context. Bound its cold reads
		// with the configured setup budget and the listener's lifetime.
		ctx, cancel := context.WithTimeout(self.ctx, connectBudget)
		defer cancel()
		// a refused sign-in is the request's one outcome: it never dials
		refusedReason := proxyDialReasonOther
		defer func() {
			if !valid {
				recordProxyAdmission("socks", "unauthorized", refusedReason)
			}
		}()
		proxyId, err := model.ParseSignedProxyId(username)
		if err != nil {
			refusedReason = proxyDialReasonCredential
			return false
		}

		addrPort, err := netip.ParseAddrPort(userAddr)
		if err != nil {
			refusedReason = proxyDialReasonCallerAddress
			// err echoes the address it could not parse, so neither is logged
			// (owner 2026-12-01: no logs, full stop)
			if glog.V(1) {
				glog.Infof("[socks]user address does not parse\n")
			}
			return false
		}

		// A sign-in with the proxy's own signed credentials is SOCKS use, for
		// the Pro features notice (model ProxyFeatureUses), whatever the plan
		// answers below: a network still signing in once enforcement refuses
		// it keeps being told why. In process only; no I/O on this path.
		self.proxyDeviceManager.noteFeatureUse(proxyId, model.FeatureSocksProxy, time.Now())

		// SOCKS is a Pro-only feature (pro.yml). Enforced at the CONNECTION, not just
		// at credential issuance -- otherwise a client that already holds SOCKS
		// credentials keeps using them after its plan stops including the feature.
		//
		// Free while enforce_features is dark, and served from in-process caches once
		// it is on, so this costs nothing on the accept path. See
		// model.ProxyFeatureAllowed.
		if err := self.proxyDeviceManager.checkFeature(ctx, proxyId, model.FeatureSocksProxy); err != nil {
			refusedReason = proxyDialReasonPlanCheck
			if errors.Is(err, errCallerNotAuthorized) {
				refusedReason = proxyDialReasonNotInPlan
				// a refused client signs in again and again, so as on the
				// https proxy only the admission outcome counts each refusal
				if glog.V(1) {
					glog.Infof("[socks]refused %s: socks is not included in the plan\n", proxyId)
				}
			}
			return false
		}

		if glog.V(1) {
			glog.Infof("[socks]user valid %s\n", proxyId)
		}

		if err := self.proxyDeviceManager.checkCallerWithContext(ctx, proxyId, addrPort.Addr()); err != nil {
			refusedReason = proxyCallerCheckReason(err)
			return false
		}
		// the sign-in is the session's first use: start the device now, so
		// its construction and its window's first exit overlap the client's
		// request round trip, and the request's dial joins it
		self.proxyDeviceManager.startOpenProxyDevice(
			proxyDeviceCaller{path: proxyDevicePathSocksSignIn, addr: addrPort.Addr()},
			proxyId,
		)
		return true
	}

	connectDial := func(ctx context.Context, r proxy.SocksRequest, network string, addr string) (net.Conn, error) {
		// the library dials a SOCKS CONNECT once, as the request comes
		connectStart := time.Now()
		connectStages := newProxyConnectStages(connectStart)
		ctx, cancel := context.WithTimeout(ctx, connectBudget)
		defer cancel()
		username := r.AuthContext.Payload["username"]
		// the proxy id was already verified by the credential store
		proxyId := model.RequireEncodedProxyId(username)

		if r.DestAddr.FQDN != "" {
			// Dial by FQDN so the tun does DNS resolution (DoH). SocksProxy.Resolve
			// preserves the FQDN (returns nil), so `addr` is host:port, not ip:port
			// — use SplitHostPort to read the port (ParseAddrPort fails on a
			// hostname and would zero the port -> "host unreachable").
			if _, port, err := net.SplitHostPort(addr); err == nil {
				addr = net.JoinHostPort(r.DestAddr.FQDN, port)
			}
		}

		// the client's own connection, which the credential store admitted
		var callerAddr netip.Addr
		if r.RemoteAddr != nil {
			callerAddr = proxyCallerAddr(r.RemoteAddr.String())
		}
		pd, err := self.proxyDeviceManager.OpenProxyDeviceWithContext(
			withProxyDeviceCaller(ctx, proxyDeviceCaller{path: proxyDevicePathSocks, addr: callerAddr}),
			proxyId,
		)
		if err != nil {
			// a proxy whose last devices relayed nothing is refused as
			// unused_reopen (proxy_device_unused_reopen.go), answered host
			// unreachable; one whose one provider is offline as
			// pinned_exit_offline (proxy_device_pinned_exit.go), answered
			// network unreachable
			return nil, newProxyDialError(proxyDeviceOpenReason(err), err)
		}

		// a window known to hold no exit fails the dial at once: the wait
		// below would hold it to the end of its budget
		if reason := pd.unroutableReason(self.settings.ProxyDeviceUnroutableHold); reason != "" {
			countProxyConnectUnroutable("socks", reason)
			return nil, newProxyDialError(proxyDialReasonDeviceUnroutable, errProxyDeviceUnroutable)
		}

		// As for a CONNECT: a window still forming, or refilling after it lost
		// every provider, drops the dial's SYNs and its DoH queries, and the
		// dial would wait out the stack's backoff, missing a provider that
		// joins late in the budget. Wait for the first one, within ctx.
		connectStages.end(proxyConnectStageOpen)
		routeWaitStart := time.Now()
		routed := pd.WaitForRoute(ctx, connectBudget)
		pd.setup.observeRouteWait(connectStart, routed, time.Since(routeWaitStart))
		if !routed {
			if err := ctx.Err(); err != nil {
				return nil, newProxyDialError(proxyDialReasonNoRoute, err)
			}
			return nil, newProxyDialError(proxyDialReasonNoRoute, errProxyDeviceNoRoute)
		}
		connectStages.end(proxyConnectStageExitWait)

		dialStart := time.Now()
		conn, err := pd.DialContext(connectStages.dialContext(ctx), network, addr)
		pd.setup.observeDial(time.Since(dialStart), err)
		if err != nil {
			return nil, newProxyDialError(proxyTunDialReason(err, connectStages.connecting()), err)
		}
		connectStages.end(proxyConnectStageConnect)
		pd.recordFlowTraceDial("socks", conn)
		return observeConnectFirstByte(instrumentProxyConnection("socks", conn, pd.UpdateActivity), pd.setup.connectSetup("socks", connectStages)), nil
	}

	socksSettings := proxy.DefaultSocksProxySettings()
	socksSettings.ProxyReadTimeout = self.settings.ProxyReadTimeout
	socksSettings.ProxyWriteTimeout = self.settings.ProxyWriteTimeout

	socksProxy := proxy.NewSocksProxy(socksSettings)
	socksProxy.ConnectDialWithRequest = connectDial
	socksProxy.ValidUser = validUser
	// each CONNECT's and each UDP flow's one outcome (admission_outcome.go),
	// and its payer's part of the failed dials (dial_payer_metrics.go)
	socksProxy.ReportDialOutcome = func(r proxy.SocksRequest, network string, outcome proxy.DialOutcome) {
		admissionOutcome := recordProxyDialOutcome("socks", outcome)
		proxyId := model.RequireEncodedProxyId(r.AuthContext.Payload["username"])
		self.proxyDeviceManager.recordDialPayer("socks", proxyId, admissionOutcome)
	}
	return socksProxy
}

func (self *socks5Server) run() {
	defer self.cancel()

	listenIpv4, listenIpv6, listenPort := server.RequireListenIpPort(self.settings.SocksPort)

	self.lifecycle.startListener(func() {
		defer self.cancel()
		err := self.socksProxy.ListenAndServe(
			self.ctx,
			"tcp4",
			net.JoinHostPort(listenIpv4, strconv.Itoa(listenPort)),
		)
		if err != nil {
			panic(err)
		}
	})

	if listenIpv6 != "" {
		self.lifecycle.startListener(func() {
			defer self.cancel()
			err := self.socksProxy.ListenAndServe(
				self.ctx,
				"tcp6",
				net.JoinHostPort(listenIpv6, strconv.Itoa(listenPort)),
			)
			if err != nil {
				panic(err)
			}
		})
	}

	select {
	case <-self.ctx.Done():
	}
}

type httpServer struct {
	ctx                context.Context
	cancel             context.CancelFunc
	proxyDeviceManager *ProxyDeviceManager
	transportTls       *server.TransportTls
	settings           *ProxySettings
	httpProxy          *proxy.HttpProxy
	lifecycle          *proxyListenerLifecycle
}

func NewHttpServer(
	ctx context.Context,
	cancel context.CancelFunc,
	proxyDeviceManager *ProxyDeviceManager,
	transportTls *server.TransportTls,
	settings *ProxySettings,
) *httpServer {
	s := &httpServer{
		ctx:                ctx,
		lifecycle:          newProxyListenerLifecycle(ctx, cancel),
		cancel:             cancel,
		proxyDeviceManager: proxyDeviceManager,
		transportTls:       transportTls,
		settings:           settings,
	}
	// built here, not in run, so the drain surface (Drain/ActiveCount/
	// WaitIdle) is valid as soon as the constructor returns
	s.httpProxy = s.newHttpProxy()

	s.lifecycle.start(s.run)

	return s
}

// Drain begins the graceful drain of the http/https ingress
// (PROXYDRAIN1.md §3.2): listeners close and new requests are refused while
// established tunnels keep relaying until the root ctx cancels.
func (self *httpServer) Drain() {
	self.httpProxy.Drain()
}

func (self *httpServer) ActiveCount() int {
	return self.httpProxy.ActiveCount()
}

// Stats exposes the sibling library's bounded process snapshot.
func (self *httpServer) Stats() proxy.HttpStatsSnapshot {
	return self.httpProxy.Stats()
}

func (self *httpServer) WaitIdle(ctx context.Context) bool {
	return self.httpProxy.WaitIdle(ctx)
}

// Joins listener supervisors after hard cancellation, preserving the separate
// graceful Drain/WaitIdle phase used before tearing down shared platform state.
func (self *httpServer) CloseAndWait(ctx context.Context) error {
	return self.lifecycle.CloseAndWait(ctx)
}

func (self *httpServer) newHttpProxy() *proxy.HttpProxy {
	connectBudget := self.settings.ProxyConnectBudget
	if connectBudget <= 0 {
		connectBudget = proxy.DefaultHttpProxySettings().ProxyConnectBudget
	}
	authProxyId := func(r *http.Request) (server.Id, error) {
		if r.TLS != nil {
			hostProxyId, _, _ := strings.Cut(r.TLS.ServerName, ".")
			proxyId, err := model.ParseSignedProxyId(hostProxyId)
			if err == nil {
				return proxyId, nil
			}
		}

		authHeader := r.Header.Get("Proxy-Authorization")
		return authHeaderProxyId(authHeader)
	}

	// A failure no retry can change is returned as a refusal, which the proxy
	// answers at once (see proxy.ConnectRefusal); any other error is retried
	// within the proxy's connect budget, which ctx carries.
	connectDial := func(ctx context.Context, r *http.Request, network string, addr string) (net.Conn, error) {
		// on the https listener, by the version its connection negotiated
		countProxyTlsRequest(proxyTlsListenerHttpsProxy, r)
		// the library's budget is the same, from the same settings, so this
		// attempt's CONNECT began one budget before its dial deadline
		connectStart := proxyConnectStart(ctx, connectBudget, time.Now())
		connectStages := newProxyConnectStages(connectStart)
		// CONNECT already supplies its total budget. Ordinary forwarding also
		// needs a finite setup deadline for admission's Redis socket reads.
		ctx, cancel := context.WithTimeout(ctx, connectBudget)
		defer cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		proxyId, err := authProxyId(r)
		if err != nil {
			return nil, newProxyDialError(proxyDialReasonCredential, proxy.NewConnectRefusal(proxy.ConnectRefusalUnauthenticated, err))
		}

		addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return nil, newProxyDialError(proxyDialReasonCallerAddress, proxy.NewConnectRefusal(proxy.ConnectRefusalForbidden, err))
		}

		if err := self.proxyDeviceManager.checkCallerWithContext(ctx, proxyId, addrPort.Addr()); err != nil {
			reason := proxyCallerCheckReason(err)
			if errors.Is(err, errProxyDeviceNotFound) {
				return nil, newProxyDialError(reason, proxy.NewConnectRefusal(proxy.ConnectRefusalUnknownProxy, err))
			}
			if errors.Is(err, errCallerNotAuthorized) {
				return nil, newProxyDialError(reason, proxy.NewConnectRefusal(proxy.ConnectRefusalForbidden, err))
			}
			return nil, newProxyDialError(reason, err)
		}

		// the same per-connection plan check as SOCKS. Both tiers include the https
		// proxy, so this refuses only a network whose plan has no hosted proxies
		// (hosted_proxy_plan.go). Its browser asks again for every page, so a
		// refusal is logged only at V(1); the admission outcome counts each one.
		if err := self.proxyDeviceManager.checkFeature(ctx, proxyId, model.FeatureHttpsProxy); err != nil {
			if errors.Is(err, errCallerNotAuthorized) {
				if glog.V(1) {
					glog.Infof("[http]refused %s: %s\n", proxyId, err)
				}
				return nil, newProxyDialError(proxyDialReasonNotInPlan, proxy.NewConnectRefusal(proxy.ConnectRefusalForbidden, err))
			}
			return nil, newProxyDialError(proxyDialReasonPlanCheck, err)
		}

		pd, err := self.proxyDeviceManager.OpenProxyDeviceWithContext(
			withProxyDeviceCaller(ctx, proxyDeviceCaller{path: proxyDevicePathHttp, addr: addrPort.Addr()}),
			proxyId,
		)
		if err != nil {
			// a proxy whose configuration or client was removed is answered
			// as one that does not exist: no retry brings it back
			// (proxy_gone.go)
			if proxyDeviceGone(err) {
				return nil, newProxyDialError(proxyDialReasonUnknownProxy, proxy.NewConnectRefusal(proxy.ConnectRefusalUnknownProxy, errProxyDeviceNotFound))
			}
			// answered 502 at once, with the retry time in the body: a retry
			// within the connect budget would come too soon to be admitted
			// (proxy_device_unused_reopen.go)
			var unusedReopen *proxyDeviceUnusedReopenRefusal
			if errors.As(err, &unusedReopen) {
				return nil, newProxyDialError(proxyDialReasonUnusedReopen, proxy.NewConnectRefusal(proxy.ConnectRefusalReset, err))
			}
			// answered 503 at once, with the reason in the body: the proxy's
			// one provider is offline, and a retry within the budget would
			// wait for it to its 504 (proxy_device_pinned_exit.go)
			if proxyPinnedExitOffline(err) {
				return nil, newProxyDialError(proxyDialReasonPinnedExitOffline, proxy.NewConnectRefusal(proxy.ConnectRefusalUnavailable, err))
			}
			return nil, newProxyDialError(proxyDeviceOpenReason(err), err)
		}

		// a window known to hold no exit is refused at once: the wait below
		// would hold the CONNECT to its budget's 504
		if reason := pd.unroutableReason(self.settings.ProxyDeviceUnroutableHold); reason != "" {
			countProxyConnectUnroutable("http", reason)
			return nil, newProxyDialError(proxyDialReasonDeviceUnroutable, proxy.NewConnectRefusal(proxy.ConnectRefusalUnavailable, errProxyDeviceUnroutable))
		}

		// A window still forming has no provider to carry the dial. Wait for its
		// first one, within ctx, rather than dial into it and be retried on a
		// timer.
		connectStages.end(proxyConnectStageOpen)
		routeWaitStart := time.Now()
		routed := pd.WaitForRoute(ctx, self.settings.ProxyConnectBudget)
		pd.setup.observeRouteWait(connectStart, routed, time.Since(routeWaitStart))
		if !routed {
			if err := ctx.Err(); err != nil {
				return nil, newProxyDialError(proxyDialReasonNoRoute, err)
			}
			return nil, newProxyDialError(proxyDialReasonNoRoute, errProxyDeviceNoRoute)
		}
		connectStages.end(proxyConnectStageExitWait)

		dialStart := time.Now()
		conn, err := pd.DialContext(connectStages.dialContext(ctx), network, addr)
		pd.setup.observeDial(time.Since(dialStart), err)
		if err != nil {
			return nil, newProxyDialError(proxyTunDialReason(err, connectStages.connecting()), connectDialRefusal(err))
		}
		connectStages.end(proxyConnectStageConnect)
		pd.recordFlowTraceDial("http", conn)
		return observeConnectFirstByte(instrumentProxyConnection("http", conn, pd.UpdateActivity), pd.setup.connectSetup("http", connectStages)), nil
	}

	httpSettings := proxy.DefaultHttpProxySettings()
	httpSettings.ProxyReadTimeout = self.settings.ProxyReadTimeout
	httpSettings.ProxyWriteTimeout = self.settings.ProxyWriteTimeout
	httpSettings.ProxyIdleTimeout = self.settings.ProxyIdleTimeout
	httpSettings.ProxyConnectTimeout = self.settings.ProxyConnectTimeout
	httpSettings.ProxyConnectBudget = self.settings.ProxyConnectBudget
	httpSettings.ProxyTlsHandshakeTimeout = self.settings.ProxyTlsHandshakeTimeout

	httpProxy := proxy.NewHttpProxy(httpSettings)
	// httpProxy.Logger = self
	httpProxy.GetTlsConfigForClient = self.transportTls.GetTlsConfigForClient
	httpProxy.ConnectDialContextWithRequest = connectDial
	// each CONNECT's and each forwarded request's one outcome
	// (admission_outcome.go), and its payer's part of the failed dials
	// (dial_payer_metrics.go)
	httpProxy.ReportDialOutcome = func(r *http.Request, outcome proxy.DialOutcome) {
		admissionOutcome := recordProxyDialOutcome("http", outcome)
		if proxyId, err := authProxyId(r); err == nil {
			self.proxyDeviceManager.recordDialPayer("http", proxyId, admissionOutcome)
		}
	}
	return httpProxy
}

func (self *httpServer) run() {
	defer self.cancel()

	// listen http
	func() {
		listenIpv4, listenIpv6, listenPort := server.RequireListenIpPort(self.settings.HttpPort)

		self.lifecycle.startListener(func() {
			defer self.cancel()
			err := self.httpProxy.ListenAndServe(
				self.ctx,
				"tcp4",
				net.JoinHostPort(listenIpv4, strconv.Itoa(listenPort)),
			)
			if err != nil {
				panic(err)
			}
		})
		if listenIpv6 != "" {
			self.lifecycle.startListener(func() {
				defer self.cancel()
				err := self.httpProxy.ListenAndServe(
					self.ctx,
					"tcp6",
					net.JoinHostPort(listenIpv6, strconv.Itoa(listenPort)),
				)
				if err != nil {
					panic(err)
				}
			})
		}
	}()

	// listen https
	func() {
		listenIpv4, listenIpv6, listenPort := server.RequireListenIpPort(self.settings.HttpsPort)

		self.lifecycle.startListener(func() {
			defer self.cancel()
			err := self.httpProxy.ListenAndServeTls(
				self.ctx,
				"tcp4",
				net.JoinHostPort(listenIpv4, strconv.Itoa(listenPort)),
			)
			if err != nil {
				panic(err)
			}
		})
		if listenIpv6 != "" {
			self.lifecycle.startListener(func() {
				defer self.cancel()
				err := self.httpProxy.ListenAndServeTls(
					self.ctx,
					"tcp6",
					net.JoinHostPort(listenIpv6, strconv.Itoa(listenPort)),
				)
				if err != nil {
					panic(err)
				}
			})
		}
	}()

	select {
	case <-self.ctx.Done():
	}
}

type wgServer struct {
	ctx                context.Context
	cancel             context.CancelFunc
	proxyDeviceManager *ProxyDeviceManager
	settings           *ProxySettings
	wgProxy            *proxy.WgProxy

	handoffPrepareOnce sync.Once
	handoffGeneration  string

	// The proxy of each registered client's tunnel address, so the session
	// sampler, which reads the device's peers by address, can note each
	// proxy's WireGuard use (noteWgFeatureUses). An entry is replaced when its
	// address goes to another proxy and is never removed: the addresses come
	// from the host and block's bounded pool (proxy_client_ipv4).
	wgProxyIdsLock sync.Mutex
	wgProxyIds     map[netip.Addr]server.Id
	// The peers of each proxy in the newest read of it, by tunnel address: its
	// current config's and, for a time, that of the one before it
	// (model.ProxyClient.HostWgPeers). Guarded by wgProxyIdsLock.
	wgProxyViews map[server.Id]wgProxyView

	// The hosts whose WireGuard clients this host also serves, its aliases
	// (proxy_alias_hosts.go). nil serves only the host's own clients.
	aliasHosts map[string]bool
	// The tunnel addresses whose registered client is an alias host's proxy,
	// with that proxy. Guarded by wgProxyIdsLock.
	wgAliasAddrs map[netip.Addr]server.Id
	// With aliases, each delivery and full sync places and applies its clients
	// alone, since placeAliasWgClients decides from the registered clients.
	peerSetLock sync.Mutex
}

// What one read of a proxy said about its WireGuard peers.
type wgProxyView struct {
	readTime time.Time
	addrs    []netip.Addr
}

// Sets the hosts whose WireGuard clients this server also serves, before it
// takes any client.
func (self *wgServer) setAliasHosts(aliasHosts []string) {
	if len(aliasHosts) == 0 {
		self.aliasHosts = nil
		return
	}
	self.aliasHosts = map[string]bool{}
	for _, aliasHost := range aliasHosts {
		self.aliasHosts[aliasHost] = true
	}
}

func NewWgServer(
	ctx context.Context,
	cancel context.CancelFunc,
	proxyDeviceManager *ProxyDeviceManager,
	settings *ProxySettings,
) *wgServer {
	serverConfig := model.LoadServerProxyConfig()

	// Fail fast on an inconsistent wg keypair. Clients are issued wg configs with
	// `serverConfig.Wg.PublicKey` as the `[Peer] PublicKey`, and the wg device
	// authenticates the handshake with `serverConfig.Wg.PrivateKey`. If the
	// public key does not actually belong to the private key (e.g. one was
	// rotated without the other), every wg client is silently dropped: either
	// `validWgClients` rejects it on a public-key mismatch, or the Noise
	// handshake fails because the client encrypts to a key the device does not
	// hold. SOCKS/HTTP are unaffected (they do not use these keys), so the
	// failure is otherwise invisible. Verify the pair before serving.
	if serverConfig.Wg.PrivateKey == "" || serverConfig.Wg.PublicKey == "" {
		panic(fmt.Errorf(
			"[wg]wg keypair is not configured (private_key set=%t, public_key set=%t); set wg.private_key and wg.public_key in proxy.yml",
			serverConfig.Wg.PrivateKey != "",
			serverConfig.Wg.PublicKey != "",
		))
	}
	derivedPublicKey, err := proxy.WgPublicKeyForPrivateKey(serverConfig.Wg.PrivateKey)
	if err != nil {
		panic(fmt.Errorf("[wg]invalid wg.private_key in proxy.yml: %w", err))
	}
	if derivedPublicKey != serverConfig.Wg.PublicKey {
		panic(fmt.Errorf(
			"[wg]wg keypair mismatch: public key derived from wg.private_key (%s) does not match configured wg.public_key (%s); every wg client would be silently dropped — fix the wg keypair in proxy.yml",
			derivedPublicKey,
			serverConfig.Wg.PublicKey,
		))
	}
	glog.Infof("[wg]keypair verified, public key %s\n", serverConfig.Wg.PublicKey)

	wgProxySettings := proxy.DefaultWgProxySettings()
	wgProxySettings.PrivateKey = serverConfig.Wg.PrivateKey
	wgProxySettings.FirewallMark = server.RequireFwMark()
	// embedded devices must be silent: this host runs thousands of clients.
	// silence wg device/proxy logging the same as the network space and
	// deviceLocal in proxy_device.go, otherwise it falls through to glog.
	wgProxySettings.Log = connect.NewNoopLogger()
	// configured clients get device peers when they handshake, not up front
	wgProxySettings.PeersOnDemand = proxyWgPeersOnDemandFromConfig()
	wgProxy := proxy.NewWgProxy(ctx, wgProxySettings)

	s := &wgServer{
		ctx:                ctx,
		cancel:             cancel,
		proxyDeviceManager: proxyDeviceManager,
		settings:           settings,
		wgProxy:            wgProxy,
	}
	if aliasHosts := hostProxyAliasHosts(); 0 < len(aliasHosts) {
		s.setAliasHosts(servedAliasHosts(aliasHosts, proxyOwnHosts()))
	}

	go s.runRuntimeMetrics()
	// a raise ends the dashboard samples only; cancel is the whole proxy's
	go server.HandleError(s.runSessionMetrics)
	go server.HandleError(s.run, cancel)

	return s
}

// AnnounceSecretCapability tells the api, until ctx ends, that this host's block
// sets the shared secrets of new WireGuard configs
// (model.AnnounceProxyWgSecretCapability). The process starts it once its peers
// are restored and it takes new sessions, and ends it when it begins to drain,
// so the word is always the one of the release that serves new sessions. The api
// makes no secret for a block that has not said so in the last few minutes. The
// word is given for the alias hosts too, since their clients connect here.
func (self *wgServer) AnnounceSecretCapability(ctx context.Context) {
	settings := model.DefaultProxyWgSettings()
	block := server.RequireBlock()
	hosts := append(proxyOwnHosts(), slices.Sorted(maps.Keys(self.aliasHosts))...)
	for {
		for _, host := range hosts {
			server.HandleError(func() {
				model.AnnounceProxyWgSecretCapability(ctx, host, block, settings.HostCapabilityTtl)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(time.Second, settings.HostCapabilityInterval)):
		}
	}
}

func (self *wgServer) run() {
	defer self.cancel()

	listenIpv4, listenIpv6, listenPort := server.RequireListenIpPort(self.settings.WgPort)

	err := self.wgProxy.ListenAndServe(listenIpv4, listenIpv6, listenPort)
	runtimeStats := self.wgProxy.RuntimeStats()
	updateWgRuntimeMetrics(runtimeStats)
	if 0 < runtimeStats.ReceiveRoutineFailureCount {
		glog.Errorf(
			"[wg]device stopped after %d socket receive-routine failure(s); peer_queue_drop_packets=%d decryption_queue_drop_packets=%d\n",
			runtimeStats.ReceiveRoutineFailureCount,
			runtimeStats.InboundPeerQueueDropPacketCount,
			runtimeStats.InboundDecryptionQueueDropPacketCount,
		)
	}
	if err != nil {
		panic(err)
	}
}

// updateWgRuntimeMetrics publishes one identity-free device generation.
func updateWgRuntimeMetrics(stats proxy.WgRuntimeStats) {
	wgInboundPeerQueueDropPacketsGauge.Set(float64(stats.InboundPeerQueueDropPacketCount))
	wgInboundDecryptionQueueDropPacketsGauge.Set(float64(stats.InboundDecryptionQueueDropPacketCount))
	wgReceiveRoutineFailuresGauge.Set(float64(stats.ReceiveRoutineFailureCount))
}

// runRuntimeMetrics keeps datagram refusals visible while the device remains
// live; a fatal receiver exit also takes one final sample in run.
func (self *wgServer) runRuntimeMetrics() {
	for {
		updateWgRuntimeMetrics(self.wgProxy.RuntimeStats())
		updateWgPeerMetrics(self.wgProxy.PeerStats())
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

type wgClientCounts struct {
	total             int
	noWgConfig        int
	publicKeyMismatch int
	invalidAuthToken  int
	// dropped because the network's plan does not include WireGuard
	notEntitled int
	// left out because the peer's shared secret could not be read: a peer is
	// never added without its secret
	secretUnreadable int
	// the alias hosts' valid clients, and those not registered because
	// their tunnel address is taken (placeAliasWgClients)
	aliasClients    int
	aliasCollisions int
}

// An alias host's valid client, waiting for its tunnel address.
type wgAliasClient struct {
	proxyId server.Id
	client  *proxy.WgClient
}

// The manager's open as the WireGuard tun factory makes it, naming its path for
// the build line.
type wgProxyDeviceOpener interface {
	openProxyDeviceFor(proxyDeviceCaller, server.Id) (*ProxyDevice, error)
}

// A signed peer owns one cold-open attempt at a time and a bounded failure
// cooldown. Refused packets are never queued or used to extend the cooldown.
const wgTunRetryTimeout = time.Second

var errWgTunOpening = errors.New("proxy device construction in progress")

// Retains only the immutable proxy id, opener, and one peer's admission state.
// The peer is registered only after signature validation; the WireGuard receive
// owner verifies Noise authentication and allowed source before invoking it.
// A live tun bypasses this factory. No state lock spans configuration/identity
// I/O, and concurrent cold packets refuse rather than waiting behind setup.
func wgTunFactory(opener wgProxyDeviceOpener, proxyId server.Id) func() (tun proxy.WgTun, err error) {
	var stateLock sync.Mutex
	var opening bool
	var retryAfter time.Time
	var lastErr error
	return func() (tun proxy.WgTun, err error) {
		stateLock.Lock()
		if opening {
			stateLock.Unlock()
			return nil, errWgTunOpening
		}
		if time.Now().Before(retryAfter) {
			err = lastErr
			stateLock.Unlock()
			return nil, err
		}
		opening = true
		stateLock.Unlock()

		defer func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			opening = false
			lastErr = err
			if err != nil {
				retryAfter = time.Now().Add(wgTunRetryTimeout)
			} else {
				retryAfter = time.Time{}
			}
		}()
		if r := server.HandleError(func() {
			// the device learned the peer's endpoint, and the factory is not
			// told it: reading it from the device here would wait on the peer
			// map, which a removal of this peer holds while it joins the
			// receive routine this runs on
			tun, err = opener.openProxyDeviceFor(proxyDeviceCaller{path: proxyDevicePathWg}, proxyId)
		}); r != nil {
			if rErr, ok := r.(error); ok {
				err = rErr
			} else {
				err = fmt.Errorf("open proxy device: %v", r)
			}
		}
		return
	}
}

// validWgClients converts proxy clients to wg clients, dropping clients that
// fail validation. The drops are logged individually and tallied in the
// returned counts.
func (self *wgServer) validWgClients(proxyClients []*model.ProxyClient) (map[netip.Addr]*proxy.WgClient, *wgClientCounts) {
	return self.validWgClientsForSync(proxyClients, time.Time{})
}

// validWgClients for a full sync that started at syncStartTime, or for a
// delivery of new and changed clients when it is zero. The host's own clients
// take their tunnel addresses first; the alias hosts' clients then take the
// addresses they may (placeAliasWgClients).
func (self *wgServer) validWgClientsForSync(proxyClients []*model.ProxyClient, syncStartTime time.Time) (map[netip.Addr]*proxy.WgClient, *wgClientCounts) {
	serverConfig := model.LoadServerProxyConfig()

	counts := &wgClientCounts{
		total: len(proxyClients),
	}
	clients := map[netip.Addr]*proxy.WgClient{}
	var aliasClients []*wgAliasClient
	now := server.NowUtc()
	for _, proxyClient := range proxyClients {
		peers := proxyClient.HostWgPeers(now)
		if len(peers) == 0 {
			counts.noWgConfig += 1
			continue
		}
		// Reject unsigned or mismatched identities before any policy/configuration I/O.
		if proxyId, err := model.ParseSignedProxyId(proxyClient.AuthToken); err != nil {
			glog.Infof("[wg][%s]signed proxy id err=%s\n", proxyClient.ProxyId, err)
			counts.invalidAuthToken += 1
			continue
		} else if proxyId != proxyClient.ProxyId {
			glog.Infof("[wg][%s]signed proxy id mismatch %s\n", proxyClient.ProxyId, proxyId)
			counts.invalidAuthToken += 1
			continue
		}
		// WireGuard is a Pro-only feature (pro.yml). This is the connection-side
		// enforcement: a client that already holds a wg config is dropped from the
		// server's peer set once its plan stops including WireGuard, rather than
		// continuing to route because it was issued a config in the past.
		//
		// No-op while enforce_features is dark. This runs on the client-sync path, not
		// per packet, and the lookups are cached in-process anyway.
		if !model.ProxyFeatureAllowed(self.ctx, proxyClient.ProxyId, model.FeatureWireguardProxy) {
			glog.Infof("[wg][%s]dropped: wireguard is not included in the plan\n", proxyClient.ProxyId)
			counts.notEntitled += 1
			continue
		}
		for _, peer := range peers {
			if peer.ProxyPublicKey != serverConfig.Wg.PublicKey {
				glog.Infof("[wg][%s]public key mismatch %s<>%s\n", proxyClient.ProxyId, peer.ProxyPublicKey, serverConfig.Wg.PublicKey)
				counts.publicKeyMismatch += 1
				continue
			}
			if peer.SecretUnreadable() {
				// refused, never added without its secret
				glog.Errorf("[wg][%s]a peer left out: its shared secret could not be read\n", proxyClient.ProxyId)
				counts.secretUnreadable += 1
				continue
			}
			if glog.V(1) {
				glog.Infof("[wg][%s]add client\n", proxyClient.ProxyId)
			}
			// the factory is called from wg device goroutines, which do not recover
			// panics. Model calls raise on a canceled ctx (e.g. instance shutdown
			// with in-flight client packets), so convert panics to an error - the
			// device drops the packet instead of crashing the process.
			tun := wgTunFactory(self.proxyDeviceManager, proxyClient.ProxyId)
			client := &proxy.WgClient{
				PublicKey:    peer.ClientPublicKey,
				PresharedKey: peer.PresharedKey.Reveal(),
				ClientIpv4:   peer.ClientIpv4,
				Tun:          tun,
			}
			if self.isAliasProxyClient(proxyClient) {
				aliasClients = append(aliasClients, &wgAliasClient{proxyId: proxyClient.ProxyId, client: client})
				continue
			}
			clients[peer.ClientIpv4] = client
		}
	}
	if 0 < len(aliasClients) {
		counts.aliasClients = len(aliasClients)
		counts.aliasCollisions = self.placeAliasWgClients(clients, aliasClients, syncStartTime)
	}
	return clients, counts
}

// Whether the proxy client's row names one of the alias hosts this host
// serves, not the host itself.
func (self *wgServer) isAliasProxyClient(proxyClient *model.ProxyClient) bool {
	return 0 < len(self.aliasHosts) && self.aliasHosts[proxyClient.ProxyHost]
}

// Adds the alias hosts' clients to clients, which holds the delivery's own
// clients, and returns how many it left out. The peer table is keyed by tunnel
// address, and an alias host assigned its addresses apart from this host, so
// the host's own client keeps an address an alias client also has. An alias
// client takes its address only when no client of the delivery holds it and
// the registered client there, if any, is itself, or is one the delivery
// replaces: in a full sync (syncStartTime set), a client registered before the
// sync started and missing from its set is removed by it, while one registered
// after the start is kept, as SyncProxyClients keeps it. Outside a full sync a
// registered client of another proxy always stays. Of alias clients sharing an
// address, the registered one goes first, then the lower proxy id, so
// successive syncs keep the same one.
func (self *wgServer) placeAliasWgClients(
	clients map[netip.Addr]*proxy.WgClient,
	aliasClients []*wgAliasClient,
	syncStartTime time.Time,
) (collisions int) {
	var registered map[netip.Addr]time.Time
	if self.wgProxy != nil {
		registered = self.wgProxy.Clients()
	}
	aliasHolders := map[netip.Addr]server.Id{}
	func() {
		self.wgProxyIdsLock.Lock()
		defer self.wgProxyIdsLock.Unlock()
		maps.Copy(aliasHolders, self.wgAliasAddrs)
	}()

	slices.SortFunc(aliasClients, func(a *wgAliasClient, b *wgAliasClient) int {
		if c := a.client.ClientIpv4.Compare(b.client.ClientIpv4); c != 0 {
			return c
		}
		holder, held := aliasHolders[a.client.ClientIpv4]
		if held {
			if a.proxyId == holder && b.proxyId != holder {
				return -1
			}
			if b.proxyId == holder && a.proxyId != holder {
				return 1
			}
		}
		return a.proxyId.Cmp(b.proxyId)
	})

	for _, aliasClient := range aliasClients {
		addr := aliasClient.client.ClientIpv4
		if _, ok := clients[addr]; ok {
			// an own client of the delivery, or an alias client placed first
			collisions += 1
			// the tunnel address names the peer, so it is not logged (owner
			// 2026-12-01: no logs, full stop)
			glog.Infof("[wg][%s]alias client not registered: its tunnel address is taken\n", aliasClient.proxyId)
			continue
		}
		if addTime, ok := registered[addr]; ok {
			holder, aliasHeld := aliasHolders[addr]
			replaced := !syncStartTime.IsZero() && addTime.Before(syncStartTime)
			if !(aliasHeld && holder == aliasClient.proxyId) && !replaced {
				collisions += 1
				glog.Infof("[wg][%s]alias client not registered: another client holds its tunnel address\n", aliasClient.proxyId)
				continue
			}
		}
		clients[addr] = aliasClient.client
	}
	return
}

// Records which registered tunnel addresses hold an alias host's client
// (wgAliasAddrs) after a delivery or a sync applied its clients, forgets the
// addresses the device no longer registers, and publishes the alias gauges.
func (self *wgServer) noteAliasWgClients(
	proxyClients []*model.ProxyClient,
	applied map[netip.Addr]*proxy.WgClient,
	counts *wgClientCounts,
) {
	if len(self.aliasHosts) == 0 {
		return
	}
	var registered map[netip.Addr]time.Time
	if self.wgProxy != nil {
		registered = self.wgProxy.Clients()
	}
	self.wgProxyIdsLock.Lock()
	defer self.wgProxyIdsLock.Unlock()
	if self.wgAliasAddrs == nil {
		self.wgAliasAddrs = map[netip.Addr]server.Id{}
	}
	now := server.NowUtc()
	for _, proxyClient := range proxyClients {
		if proxyClient == nil {
			continue
		}
		for _, peer := range proxyClient.HostWgPeers(now) {
			client, ok := applied[peer.ClientIpv4]
			if !ok || client.PublicKey != peer.ClientPublicKey {
				continue
			}
			if self.isAliasProxyClient(proxyClient) {
				self.wgAliasAddrs[peer.ClientIpv4] = proxyClient.ProxyId
			} else {
				delete(self.wgAliasAddrs, peer.ClientIpv4)
			}
		}
	}
	for addr := range self.wgAliasAddrs {
		if _, ok := registered[addr]; !ok {
			delete(self.wgAliasAddrs, addr)
		}
	}
	wgAliasPeersGauge.Set(float64(len(self.wgAliasAddrs)))
	if 0 < counts.aliasClients {
		wgAliasCollisionsGauge.Set(float64(counts.aliasCollisions))
	}
}

func (self *wgServer) logClientCounts(op string, applied int, removed int, counts *wgClientCounts) {
	peerCount := self.wgProxy.ClientCount()
	// every peer-set mutation path (add / sync / reconcile) ends here, so
	// the gauge is exact between changes
	wgPeersGauge.Set(float64(peerCount))
	presharedCount := self.wgProxy.PresharedClientCount()
	wgClientsBySecretGauge.WithLabelValues(wgSecretLabelYes).Set(float64(presharedCount))
	wgClientsBySecretGauge.WithLabelValues(wgSecretLabelNo).Set(float64(max(0, peerCount-presharedCount)))
	for reason, count := range map[string]int{
		wgLeftOutNoConfig:         counts.noWgConfig,
		wgLeftOutWrongServerKey:   counts.publicKeyMismatch,
		wgLeftOutCredential:       counts.invalidAuthToken,
		wgLeftOutNotInPlan:        counts.notEntitled,
		wgLeftOutSecretUnreadable: counts.secretUnreadable,
		wgLeftOutAddressTaken:     counts.aliasCollisions,
	} {
		// at zero too, so that every reason has a series from the first load on
		wgClientsLeftOutCounter.WithLabelValues(reason).Add(float64(count))
	}
	devicePeerCount := self.wgProxy.PeerCount()
	wgDevicePeersGauge.Set(float64(devicePeerCount))
	glog.Infof(
		"[wg]%s clients: %d/%d applied, %d removed (%d no wg config, %d key mismatch, %d bad auth token, %d not entitled, %d secret unreadable, %d alias with %d address taken), clients %d, device peers %d/%d\n",
		op,
		applied,
		counts.total,
		removed,
		counts.noWgConfig,
		counts.publicKeyMismatch,
		counts.invalidAuthToken,
		// dropped because the plan does not include WireGuard. Logged alongside the
		// other drop reasons on purpose: a client silently vanishing from the peer set
		// is exactly the kind of thing that turns into an unexplainable support ticket.
		counts.notEntitled,
		counts.secretUnreadable,
		counts.aliasClients,
		counts.aliasCollisions,
		peerCount,
		devicePeerCount,
		proxy.MaxClients,
	)
}

// logAppliedClientDetails retains the per-client line at V(1) without making a
// full peer-table synchronization emit tens of thousands of default info
// lines. The line names no peer, neither its tunnel address nor its public
// key: service output holds no client details (owner 2026-12-01: no logs,
// full stop). The terminal logClientCounts summary and wgPeersGauge remain the
// default authoritative fleet signals.
func logAppliedClientDetails(
	op string,
	applied map[netip.Addr]*proxy.WgClient,
	enabled bool,
	logf func(format string, args ...any),
) {
	if !enabled {
		return
	}
	for range applied {
		logf("[wg]%s peer installed\n", op)
	}
}

func (self *wgServer) logAppliedClients(op string, applied map[netip.Addr]*proxy.WgClient) {
	logAppliedClientDetails(op, applied, bool(glog.V(1)), glog.Infof)
}

// indexWgProxyIds records the proxy of each valid client's tunnel address
// (wgProxyIds), from the proxy clients validWgClients turned into clients.
func (self *wgServer) indexWgProxyIds(proxyClients []*model.ProxyClient, clients map[netip.Addr]*proxy.WgClient) {
	if len(clients) == 0 {
		return
	}
	self.wgProxyIdsLock.Lock()
	defer self.wgProxyIdsLock.Unlock()
	if self.wgProxyIds == nil {
		self.wgProxyIds = map[netip.Addr]server.Id{}
	}
	now := server.NowUtc()
	for _, proxyClient := range proxyClients {
		if proxyClient == nil {
			continue
		}
		for _, peer := range proxyClient.HostWgPeers(now) {
			if client, ok := clients[peer.ClientIpv4]; ok && client.PublicKey == peer.ClientPublicKey {
				self.wgProxyIds[peer.ClientIpv4] = proxyClient.ProxyId
			}
		}
	}
}

// noteWgProxyViews records the newest read of each delivered proxy, before the
// delivery is applied, and returns the addresses it no longer names: those of a
// config that was replaced, revoked, or ran out. A delivery can carry an older
// read than one already recorded, as when a warmup raced a new config; that one
// changes nothing here.
func (self *wgServer) noteWgProxyViews(proxyClients []*model.ProxyClient) (endedAddrs []netip.Addr) {
	now := server.NowUtc()
	self.wgProxyIdsLock.Lock()
	defer self.wgProxyIdsLock.Unlock()
	if self.wgProxyViews == nil {
		self.wgProxyViews = map[server.Id]wgProxyView{}
	}
	for _, proxyClient := range proxyClients {
		if proxyClient == nil {
			continue
		}
		readTime := proxyClient.WgPeersReadTime()
		view := self.wgProxyViews[proxyClient.ProxyId]
		if readTime.IsZero() || readTime.Before(view.readTime) {
			continue
		}
		addrs := []netip.Addr{}
		for _, peer := range proxyClient.HostWgPeers(now) {
			addrs = append(addrs, peer.ClientIpv4)
		}
		for _, addr := range view.addrs {
			// the address may be another proxy's by now
			if !slices.Contains(addrs, addr) && self.wgProxyIds[addr] == proxyClient.ProxyId {
				endedAddrs = append(endedAddrs, addr)
			}
		}
		self.wgProxyViews[proxyClient.ProxyId] = wgProxyView{readTime: readTime, addrs: addrs}
	}
	return
}

// detachEndedWgPeers removes the peers of ended configs once their delivery is
// applied, so a proxy never loses its old peer before it has the new one: the
// addresses noteWgProxyViews found, and any the delivery added from an older
// read than the newest one. A proxy's device stays open, since it serves the
// proxy's other peer and protocols.
func (self *wgServer) detachEndedWgPeers(proxyClients []*model.ProxyClient, endedAddrs []netip.Addr) (detached int) {
	now := server.NowUtc()
	func() {
		self.wgProxyIdsLock.Lock()
		defer self.wgProxyIdsLock.Unlock()
		for _, proxyClient := range proxyClients {
			if proxyClient == nil {
				continue
			}
			view, ok := self.wgProxyViews[proxyClient.ProxyId]
			if !ok || !proxyClient.WgPeersReadTime().Before(view.readTime) {
				continue
			}
			for _, peer := range proxyClient.HostWgPeers(now) {
				addr := peer.ClientIpv4
				if !slices.Contains(view.addrs, addr) && self.wgProxyIds[addr] == proxyClient.ProxyId {
					endedAddrs = append(endedAddrs, addr)
				}
			}
		}
	}()
	if len(endedAddrs) == 0 || self.wgProxy == nil {
		return 0
	}
	clientCount := self.wgProxy.ClientCount()
	if err := self.wgProxy.DetachClients(time.Now(), endedAddrs...); err != nil {
		glog.Infof("[wg]detach ended peers err=%s\n", err)
	}
	return clientCount - self.wgProxy.ClientCount()
}

// forgetRemovedWgProxies drops the views of the proxies a full sync no longer
// holds, so they stay as many as the set. Their peers go with the sync's stale
// removal. A view newer than the sync is of a proxy made since.
func (self *wgServer) forgetRemovedWgProxies(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
	proxyIds := make(map[server.Id]bool, len(proxyClients))
	for _, proxyClient := range proxyClients {
		if proxyClient != nil {
			proxyIds[proxyClient.ProxyId] = true
		}
	}
	self.wgProxyIdsLock.Lock()
	defer self.wgProxyIdsLock.Unlock()
	maps.DeleteFunc(self.wgProxyViews, func(proxyId server.Id, view wgProxyView) bool {
		return !proxyIds[proxyId] && view.readTime.Before(syncStartTime)
	})
}

// noteWgFeatureUses notes a WireGuard use, for the Pro features notice (model
// ProxyFeatureUses), of each proxy whose peer is in session at now: its newest
// completed handshake is inside the session window, and that handshake is the
// use. A peer that never completed one, or whose address no registered client
// holds, notes nothing. Runs on the session sampler's cadence, never on the
// packet path.
func (self *wgServer) noteWgFeatureUses(statuses map[netip.Addr]*proxy.WgPeerStatus, now time.Time) {
	if self.proxyDeviceManager == nil || self.settings == nil || len(statuses) == 0 {
		return
	}
	windowStart := now.Add(-self.settings.WgSessionWindow)
	type wgUse struct {
		proxyId       server.Id
		lastHandshake time.Time
	}
	uses := []wgUse{}
	func() {
		self.wgProxyIdsLock.Lock()
		defer self.wgProxyIdsLock.Unlock()
		for addr, status := range statuses {
			if status == nil || status.LastHandshake.IsZero() || status.LastHandshake.Before(windowStart) {
				continue
			}
			if proxyId, ok := self.wgProxyIds[addr]; ok {
				uses = append(uses, wgUse{proxyId: proxyId, lastHandshake: status.LastHandshake})
			}
		}
	}()
	for _, use := range uses {
		self.proxyDeviceManager.noteFeatureUse(use.proxyId, model.FeatureWireguardProxy, use.lastHandshake)
	}
}

func (self *wgServer) AddProxyClients(proxyClients ...*model.ProxyClient) error {
	if 0 < len(self.aliasHosts) {
		self.peerSetLock.Lock()
		defer self.peerSetLock.Unlock()
	}

	clients, counts := self.validWgClients(proxyClients)
	self.indexWgProxyIds(proxyClients, clients)
	endedAddrs := self.noteWgProxyViews(proxyClients)

	if len(clients) == 0 {
		detached := self.detachEndedWgPeers(proxyClients, endedAddrs)
		self.noteAliasWgClients(proxyClients, nil, counts)
		if 0 < counts.total {
			self.logClientCounts("add", 0, detached, counts)
		}
		return nil
	}

	applied, err := self.wgProxy.AddClients(clients)
	if err != nil {
		glog.Infof("[wg]add clients err=%s\n", err)
	}
	self.logAppliedClients("add", applied)
	detached := self.detachEndedWgPeers(proxyClients, endedAddrs)
	self.noteAliasWgClients(proxyClients, applied, counts)
	self.logClientCounts("add", len(applied), detached, counts)

	if len(applied) == 0 {
		// a total failure is treated as transient and retried by the caller
		// (the notification does not advance past it). Partial failures are
		// logged above and healed by the periodic reconcile.
		return errors.Join(fmt.Errorf("no wg clients applied (%d valid)", len(clients)), err)
	}
	return nil
}

// SyncProxyClients reconciles the wg device against the full set of proxy
// clients for this host/block: it (re)applies the current clients, healing any
// previous partial restore, and removes peers whose proxy client no longer
// exists (e.g. reaped rows), keeping the device peer table bounded. Only peers
// applied before syncStartTime are eligible for removal, so a client warmed up
// concurrently with the db snapshot is never removed. The set carries the
// alias hosts' clients too, so their peers stay (placeAliasWgClients).
func (self *wgServer) SyncProxyClients(proxyClients []*model.ProxyClient, syncStartTime time.Time) error {
	if 0 < len(self.aliasHosts) {
		self.peerSetLock.Lock()
		defer self.peerSetLock.Unlock()
	}

	clients, counts := self.validWgClientsForSync(proxyClients, syncStartTime)
	self.indexWgProxyIds(proxyClients, clients)
	endedAddrs := self.noteWgProxyViews(proxyClients)

	applied, addErr := self.wgProxy.AddClients(clients)
	if addErr != nil {
		glog.Infof("[wg]sync add clients err=%s\n", addErr)
	}
	self.logAppliedClients("sync", applied)
	// before the stale removal, which closes the devices of removed proxies
	removed := self.detachEndedWgPeers(proxyClients, endedAddrs)
	self.forgetRemovedWgProxies(proxyClients, syncStartTime)

	staleAddrs := []netip.Addr{}
	if 0 < len(clients) {
		for addr := range self.wgProxy.Clients() {
			if _, ok := clients[addr]; !ok {
				staleAddrs = append(staleAddrs, addr)
			}
		}
	} else if 0 < self.wgProxy.ClientCount() {
		// an empty full set with live peers is more likely a sync issue (e.g.
		// host/block misconfiguration) than a true mass removal - never remove
		// every peer at once
		glog.Infof("[wg]sync returned no clients with %d peers registered; skipping removals\n", self.wgProxy.ClientCount())
	}
	var removeErr error
	if 0 < len(staleAddrs) {
		peerCount := self.wgProxy.ClientCount()
		// `RemoveClients` re-checks the add time cutoff under its state lock
		removeErr = self.wgProxy.RemoveClients(syncStartTime, staleAddrs...)
		if removeErr != nil {
			glog.Infof("[wg]sync remove clients err=%s\n", removeErr)
		}
		removed += peerCount - self.wgProxy.ClientCount()
	}
	self.noteAliasWgClients(proxyClients, applied, counts)
	self.logClientCounts("sync", len(applied), removed, counts)

	return errors.Join(addErr, removeErr)
}

// WatchProxyClients registers this instance with the proxy client
// notification of its (host, block): each delivery of new and changed clients
// adds their WireGuard clients, and each periodic full set reconciles them. A
// delivery opens no device. A proxy's device opens on its first use: a SOCKS
// sign-in or dial, an HTTP request, the first packet of a WireGuard session,
// or a control api request signed with its id. So a proxy that is created and
// never used costs no device, window or exits (owner 2026-11-13). A delivery
// fails only when no client was applied, and the notification then delivers
// the same clients again on its next poll. Returns the unsubscribe.
func (self *wgServer) WatchProxyClients(notification *proxyClientNotification) func() {
	unsubscribe := notification.AddProxyClientsCallback(func(proxyClients []*model.ProxyClient) error {
		// a returned error means the notification re-delivers these clients on
		// the next poll instead of advancing past them
		err := self.AddProxyClients(proxyClients...)
		if err != nil {
			glog.Infof("[proxy]wg add proxy clients err=%s\n", err)
		}
		return err
	})
	unsubscribeFullSync := notification.AddProxyClientsFullSyncCallback(func(proxyClients []*model.ProxyClient, syncStartTime time.Time) {
		err := self.SyncProxyClients(proxyClients, syncStartTime)
		if err != nil {
			glog.Infof("[proxy]wg sync proxy clients err=%s\n", err)
		}
	})
	return func() {
		unsubscribe()
		unsubscribeFullSync()
	}
}

// errProxyDeviceNoRoute: the device's window formed no provider in time.
var errProxyDeviceNoRoute = errors.New("Proxy device has no route.")

// The text of the tun's error for a SYN answered with a reset.
var tunConnectionRefused = (&tcpip.ErrConnectionRefused{}).String()

// connectDialRefusal makes a device dial failure that no retry can change a
// refusal: a name that does not exist, or a dial whose every attempt was
// reset, by the destination or by the client security policy, which resets a
// flow it rejects. Any other error is returned as is, to be retried. A reset
// from a provider leaving the window is retried by the dial race itself, which
// relaunches a failed attempt at once.
func connectDialRefusal(err error) error {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return proxy.NewConnectRefusal(proxy.ConnectRefusalNoSuchHost, err)
	}
	if dialReset(err) {
		return proxy.NewConnectRefusal(proxy.ConnectRefusalReset, err)
	}
	return err
}

// dialReset reports whether every attempt of a tun dial was reset.
func dialReset(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		attempts := joined.Unwrap()
		for _, attempt := range attempts {
			if !dialReset(attempt) {
				return false
			}
		}
		return 0 < len(attempts)
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Err != nil && opErr.Err.Error() == tunConnectionRefused
}

func authHeaderProxyId(authHeader string) (server.Id, error) {
	bearerPrefix := "bearer "
	basicPrefix := "basic "

	if len(bearerPrefix) < len(authHeader) && strings.ToLower(authHeader[:len(bearerPrefix)]) == bearerPrefix {
		signedProxyId := authHeader[len(bearerPrefix):]
		proxyId, err := model.ParseSignedProxyId(signedProxyId)
		if err == nil {
			return proxyId, nil
		}
	} else if len(basicPrefix) < len(authHeader) && strings.ToLower(authHeader[:len(basicPrefix)]) == basicPrefix {
		// user:pass
		combinedSignedProxyId, err := base64.StdEncoding.DecodeString(authHeader[len(basicPrefix):])
		if err != nil {
			return server.Id{}, err
		}
		signedProxyId := strings.SplitN(string(combinedSignedProxyId), ":", 2)[0]
		proxyId, err := model.ParseSignedProxyId(signedProxyId)
		if err == nil {
			return proxyId, nil
		}
	}

	return server.Id{}, fmt.Errorf("Not authorized")
}
