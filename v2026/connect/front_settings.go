package connect

// The tunables of connect's lb_alt front (LBALT.md §4.3, §4.4, D10, D12,
// D22; LBALT-IMPL.md §2.3, §2.8): the public sockets, their supervision and
// the drain. The nginx front's own tunables are nested rather than copied, so
// the public HTTP and h3 servers here and the handlers the nginx front builds
// read one set of client timeouts, header limits and drain bounds.

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
)

// How connect binds, supervises and drains its public sockets. Read-only once
// the front server is built.
type FrontServerSettings struct {
	// the nginx front's settings, passed to nginx.NewFront, which applies Http
	// to every public HTTP server (nginx.Front.ConfigureServer). Http also
	// bounds the rest here: KeepaliveTimeout and MaxRequestHeadersTotalBytes on
	// the h3 api servers, DrainTimeout less DrainStopReserve on the drain, and
	// ForcedCloseTimeout on the forced close that ends it.
	Front *nginx.FrontSettings
	// the ECH split step for enclave endpoints (nginx/ech_split.go; sidecar
	// DESIGN-MCP.md §51.10), ahead of TCP 443's TLS: the enclave set and the
	// route to tlsedge. Nil, the default, or either missing, leaves the step
	// off (gate G-ECH-enclave). Its keys are also Front.Tls.EchSplit, for the
	// public names' retry configs.
	EchSplit *nginx.EchSplitSettings
	// SO_REUSEPORT sockets bound for each (interface address, protocol,
	// port), for receive parallelism within the block: N = 4 (D10, confirmed
	// by the owner 2026-11-18). The udp sockets of each address and port feed
	// one QUIC transport (D22 (b)). warpctl promotes a generation only with
	// every one of them up. Non-positive is refused at start.
	SocketsPerPort int
	// the wait before re-creating a lost socket once the previous attempt
	// failed or the re-created socket was lost again before
	// SocketHealthyRunTimeout. The wait doubles from here up to
	// SocketRestartMaxDelay. The first re-creation after a healthy run is at
	// once (D22). 100 ms, as connect's trusted listeners start. Non-positive
	// is refused at start, since a socket that fails at once would otherwise
	// spin.
	SocketRestartInitialDelay time.Duration
	// the longest wait between re-creations of one socket: 5 s, as connect's
	// trusted listeners. A value under SocketRestartInitialDelay counts as
	// SocketRestartInitialDelay.
	SocketRestartMaxDelay time.Duration
	// how long a socket must serve for its loss to reset the backoff, so the
	// loss is re-created at once. One minute: a socket lost sooner is failing
	// repeatedly, and its re-creations back off. Non-positive never resets the
	// backoff, so only a socket's first loss is re-created at once.
	SocketHealthyRunTimeout time.Duration
	// the end of the stop grace kept for what follows the drain's wait: the
	// drain's deadline is Front.Http.DrainTimeout less this. warpctl stops a
	// drained block with `docker stop -t 3600`, the same 60 m as
	// DrainTimeout, so a forwarded websocket held to DrainTimeout would leave
	// the bounded forced close (Http.ForcedCloseTimeout, 30 s), the cancel,
	// the private listener's shutdown (30 s), the exchange's close and the
	// final stats flush to the SIGKILL. 2 m covers them with a margin.
	// Non-positive keeps the deadline at DrainTimeout. A positive
	// DrainTimeout no longer than this is refused at start.
	DrainStopReserve time.Duration
	// the datagrams that can wait between a whodis group's sockets and its
	// translation (front_whodis.go): past it, each socket's reader waits, and
	// what arrives meanwhile waits in the socket's own receive buffer, as when
	// the translation is slow to read a lone socket. 256, as quic-go's
	// ConnGroup queues for the quic port. Non-positive is refused at start.
	WhodisFanInQueueLength int
	// the pace of each whodis group's decode53 translation, in DNS responses
	// a second (connect's PacketTranslationSettings.WritePacketsPerSecond).
	// Non-positive writes them unpaced. 0.
	//
	// The translation's default, 200, is a client's: it paces one client's
	// queries (connect 6afc426c, raised to 800 in 187d98cb and set back in
	// 704d5e9f, none with a reason), and the front inherited it. On the front
	// it is the one encoder of the group, shared by every client the group
	// serves, and quic-go waits on each write, so a group sent about 200
	// responses, 50 full QUIC packets, a second in all, sleeping a random 0 to
	// 10 ms after each, and an abandoned handshake's 20 to 24 responses
	// delayed every other client's (2026-11-21). A global pace is neither a
	// limit per destination nor an amplification bound. What bounds the
	// front's replies is QUIC's, as on the quic port, which no pace slows: 3
	// times the bytes received before the address is validated (RFC 9000
	// §8.1), which the encoding lowers to about 2.4 times on the wire, since a
	// response carries 326 QUIC bytes in about 545 and a query 132 in about
	// 280; the unvalidated-handshake limit and its Retry; and each
	// connection's congestion control and pacer. The encoder then costs one
	// encode and one socket write a response, on its one goroutine; a high
	// nonzero pace would still wait on a timer after every response.
	WhodisWritePacketsPerSecond int
	// quic-go's HandshakeIdleTimeout on the whodis transports, in place of
	// connect's (QuicConnectTimeout + QuicHandshakeTimeout, 30 s); quic-go
	// also ends any handshake at twice this from its start. Non-positive keeps
	// connect's. 10 s (owner, 2026-11-21). An established connection keeps
	// connect's MaxIdleTimeout.
	//
	// A healthy whodis handshake takes 0.4 to 1 s. Every packet from the
	// client restarts the wait, so it bounds the client's silence:
	//   - a client that never heard the front retransmits its Initial on its
	//     PTO, 200 ms doubling (sent at 0.2, 0.6, 1.4, 3.0, 6.2, 12.6 s). It
	//     holds none of the front's state, so once the wait passed, its next
	//     Initial makes a new connection and it loses nothing
	//     (TestFrontWhodisLostReplyCostsTheClientNothing);
	//   - a client that has the front's flight sends its Finished, then
	//     retransmits it at its PTO, three RTTs from its first sample,
	//     doubling: the k-th try arrives (3 x 2^(k-1) - 2) RTTs after the
	//     flight. 10 s takes 6 tries at 100 ms, 4 at 300 ms, 3 at 500 ms; 30 s
	//     took 7, 6 and 5.
	WhodisHandshakeIdleTimeout time.Duration
	// whether the whodis transports trace each handshake for the class of
	// its failure (front_quic_trace.go): one small object a connection, and
	// quic-go's construction of the connection's events during its handshake
	// only, since the trace is a quic.HandshakeOnlyTrace; an established
	// connection costs nothing. true. The quic port never traces.
	WhodisHandshakeTrace bool
	// binds one public udp socket, when set, in place of
	// listenFrontPacket's SO_REUSEPORT bind to the exact address. Tests use
	// it to observe, hold and fail binds, as the extender's
	// ExtenderSettings.ListenPacket. The front owns and closes what it
	// returns.
	ListenPacket func(network string, address string) (net.PacketConn, error)
	// binds one public tcp listener, when set, in place of listenFront's
	// SO_REUSEPORT bind to the exact address, as ListenPacket. The front owns
	// and closes what it returns.
	Listen func(network string, address string) (net.Listener, error)

	// Nil outside package tests. Called with each wait before a re-creation
	// attempt, a zero wait included, on the supervising goroutine.
	restartWaitObserverForTest func(key frontSocketKey, wait time.Duration)
	// Nil outside package tests. Called on the supervising goroutine each time
	// a socket's serve returned, before its run is released, so a test can
	// hold a lost socket's release.
	socketServeEndObserverForTest func(key frontSocketKey)
	// Nil outside package tests. Called on the supervising goroutine each time
	// a udp group's transport stopped serving, with the group's first
	// socket's key, before the transport is closed or replaced, so a test can
	// hold a lost transport's release.
	quicTransportServeEndObserverForTest func(key frontSocketKey)
	// Nil outside package tests. Called with the name and class an accepted
	// QUIC connection was dispatched by, before its front is entered.
	dispatchObserverForTest func(serverName string, nameClass nginx.NameClass)
	// Nil outside package tests. Called with the interface, port kind,
	// result, reason and class each accepted QUIC connection is counted with,
	// as it is counted.
	connectionResultObserverForTest func(interfaceName string, portKind string, result string, reason string, class string)
	// Nil outside package tests. Called with the interface, port kind, QUIC
	// version and resumption each completed QUIC handshake is counted with, as
	// it is counted, before the connection's result.
	quicHandshakeObserverForTest func(interfaceName string, portKind string, version string, resumed string)
	// Nil outside package tests. Called with the version, resumption and
	// application protocol each completed TLS handshake on a public TCP
	// socket is counted with, as it is counted, before the connection is
	// served.
	tlsHandshakeObserverForTest func(version string, resumed string, alpn string)
	// Nil outside package tests. Called with the protocol, resumption and
	// offer labels each completed TLS handshake on a public TCP socket is
	// counted with in front_tls_handshake_offers_total, as it is counted.
	tlsHandshakeOfferObserverForTest func(alpn string, resumed string, nameClass string, resumption string, versions string)
	// Nil outside package tests. Called with the port kind, kind and reason of
	// each message a public HTTP server wrote to its error log, as it is
	// counted, and the text the front logged for it, empty when it logged
	// nothing.
	httpErrorObserverForTest func(portKind string, kind string, reason string, logged string)
	// Nil outside package tests. Called with the name of each forced close
	// step reported as not closed within ForcedCloseTimeout, as it is logged.
	forcedCloseReportObserverForTest func(step string)
	// Nil outside package tests. Called on start's goroutine once the front
	// reads as started, before any socket's supervisor runs.
	startedObserverForTest func()
}

// A new instance on every call, with its own nginx front defaults, the front's
// requests identified for the identity limit by their bearer tokens
// (frontRequestIdentifier), which only an interface whose rate_limit turns
// the identity limit on asks for, its api connections counted by key
// exchange, the api's partner notification and sign-in callback paths
// counted on their own by TLS version, and TLS 1.2 kept on the api's names,
// every other name being TLS 1.3 only.
func DefaultFrontServerSettings() *FrontServerSettings {
	frontSettings := nginx.DefaultFrontSettings()
	frontSettings.Limit.IdentifyRequest = newFrontRequestIdentifier().identify
	frontSettings.Tls.ApiConnectionObserver = countFrontApiKeyExchange
	// the api routes that outside senders call, each counted on its own in
	// urnetwork_front_tls_requests_total, so the TLS version each sender
	// negotiates shows before the front's oldest version is raised: the
	// payment and store notifications, the email events, the x402 purchase,
	// and the sign-in callbacks a browser posts or is sent back to. Every one
	// is a route of the api (TestFrontTlsVersionCountPathsAreApiRoutes)
	frontSettings.Tls.VersionCountPaths = []string{
		"/pay/stripe",
		"/pay/coinbase",
		"/pay/circle",
		"/account/circle-wallet",
		"/pay/play",
		"/pay/solana",
		"/pay/alchemy",
		"/apple/notification",
		"/updates/brevo",
		"/x402/purchase",
		"/auth/apple/callback",
		"/auth/google/callback",
		"/auth/microsoft/callback",
		"/auth/x/callback",
	}
	// the api's names keep TLS 1.2, for every path, while its TLS 1.2 clients
	// are found and told; every other name, connect's included, is TLS 1.3
	// only (owner, 2026-12-07: "1.3 where nothing breaks; keep 1.2 on api for
	// now"). TestFrontDefaultSettingsKeepTls12OnTheApiAlone pins it
	frontSettings.Tls.ApiTakesTls12 = true
	// the carve-out once the api goes TLS 1.3 only (ApiTakesTls12 false), and
	// not looked at until then: the partner notification paths, the only
	// requests a connection of TLS 1.2 is then answered for, on the api's env
	// name alone, <env>-api.<domain> (main-api.bringyour.com on main). The
	// App Store's notifications are to be sent there first, since Apple
	// states only TLS 1.2 or later; the others may be moved there by their
	// consoles alone. Every one is a counted path, so its sender's version
	// shows (TestFrontTls12PathsAreCountedApiRoutes)
	frontSettings.Tls.Tls12Paths = []string{
		"/pay/stripe",
		"/pay/coinbase",
		"/pay/circle",
		"/account/circle-wallet",
		"/pay/play",
		"/pay/solana",
		"/pay/alchemy",
		"/apple/notification",
		"/updates/brevo",
	}
	return &FrontServerSettings{
		Front:                     frontSettings,
		SocketsPerPort:            4,
		SocketRestartInitialDelay: 100 * time.Millisecond,
		SocketRestartMaxDelay:     5 * time.Second,
		SocketHealthyRunTimeout:   1 * time.Minute,
		DrainStopReserve:          2 * time.Minute,
		WhodisFanInQueueLength:    256,
		// unpaced: the front's replies are bounded by QUIC
		WhodisWritePacketsPerSecond: 0,
		WhodisHandshakeIdleTimeout:  10 * time.Second,
		WhodisHandshakeTrace:        true,
	}
}

// Refuses settings the front can't run with.
func (self *FrontServerSettings) validate() error {
	if self.Front == nil || self.Front.Http == nil {
		return errors.New("front settings have no nginx http settings")
	}
	if self.SocketsPerPort <= 0 {
		return errors.New("front settings need at least one socket per port")
	}
	if self.SocketRestartInitialDelay <= 0 {
		return errors.New("front settings need a positive socket restart delay")
	}
	if self.WhodisFanInQueueLength <= 0 {
		return errors.New("front settings need a positive whodis fan-in queue")
	}
	if drainTimeout := self.Front.Http.DrainTimeout; 0 < drainTimeout && drainTimeout <= self.DrainStopReserve {
		return errors.New("front settings leave the drain no time before the stop reserve")
	}
	return nil
}

// How long the drain lets accepted requests and forwarded websockets run:
// the drain timeout less the stop reserve. Non-positive means no deadline.
func (self *FrontServerSettings) drainDeadlineTimeout() time.Duration {
	drainTimeout := self.Front.Http.DrainTimeout
	if drainTimeout <= 0 {
		return 0
	}
	return drainTimeout - max(self.DrainStopReserve, 0)
}

// The wait after wait, under the settings' backoff: the initial delay after
// none, then doubling up to the maximum.
func (self *FrontServerSettings) nextRestartWait(wait time.Duration) time.Duration {
	if wait <= 0 {
		return self.SocketRestartInitialDelay
	}
	maxDelay := max(self.SocketRestartMaxDelay, self.SocketRestartInitialDelay)
	return min(2*wait, maxDelay)
}

// Binds one public udp socket to its exact interface address, in the block's
// SO_REUSEPORT group for that address and port (D10).
func listenFrontPacket(network string, address string) (net.PacketConn, error) {
	listenConfig := net.ListenConfig{
		Control: server.SoReusePort,
	}
	return listenConfig.ListenPacket(context.Background(), network, address)
}

// Binds one public tcp listener to its exact interface address, in the
// block's SO_REUSEPORT group for that address and port (D10).
func listenFront(network string, address string) (net.Listener, error) {
	listenConfig := net.ListenConfig{
		Control: server.SoReusePort,
	}
	return listenConfig.Listen(context.Background(), network, address)
}
