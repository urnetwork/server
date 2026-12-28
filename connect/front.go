package connect

// connect's lb_alt front: connect serving the edge interfaces' public ports
// itself, in place of the lb's nginx and of alt (LBALT.md §4, LBALT-IMPL.md
// §2.8). server/nginx holds the nginx compatibility code: the route table,
// certificates, routing, forwarding and limits. This file and its siblings
// (front_*.go) hold what connect keeps (LBALT.md §4.5):
//
//   - the sockets. For every route table interface and present family, the
//     front binds listen.http_port and listen.https_port over tcp and
//     listen.quic_port and listen.whodis_port over udp, and listen.dns_port
//     over tcp when the route table names one (sidecar DESIGN §19.5's W9),
//     each SocketsPerPort times with SO_REUSEPORT, on the interface's exact
//     bridge address, never a wildcard (D10, D11). No PROXY reader ever wraps
//     a public socket (§4.4).
//   - the dispatch. TCP 443 terminates TLS with the nginx front's one
//     long-lived config and serves HTTP/1.1 and h2 through its HttpsHandler;
//     TCP 80 serves its HttpHandler. QUIC dispatches each connection by its
//     server name: connect names to connect's own handler, api names to an
//     h3 server of the front's H3ApiHandler, and any other served name is
//     closed with 0x1000, while a name the front doesn't serve, or none,
//     fails the TLS handshake; the per-address connection cap closes with
//     0x1001, and one handshake admission limit stands behind every socket
//     (§4.4.4). Whodis is the same dispatch under decode53, with the route
//     table's tlds, whose decoder hands every other well-formed query to the
//     zone's edge role while it runs; TCP 53 is the role's alone
//     (front_dns.go). Each udp group of SocketsPerPort sockets feeds one QUIC
//     transport, so a flow the kernel moves between a group's sockets keeps
//     its connection (D22 (b), LBALT-IMPL.md §8).
//   - supervision (D13, D22). Each socket is supervised on its own: a lost one
//     is re-created at once, the backoff resetting after a healthy run, it
//     reads as missing until it is back, and its siblings never notice; a
//     lost udp socket's flows move to its siblings, on the same transport.
//     Each udp group's transport is supervised too, and replaced if it ends
//     while the front serves. Losing a socket or a transport never ends the
//     process.
//   - readiness (front_status.go) and the drain (front_drain.go, D12).
//
// The trusted listeners on the services bridge, the private H1 with /status,
// the PROXY-reading UDP 443 and 4053 and the exchange's sockets, are connect's
// own and stay for the block's lifetime (§4.6); the front never touches them.
//
// Lifecycle: newFrontServer builds the socket inventory from the route table,
// so readiness can report the expected set before anything binds. start binds
// and listens on every socket, failing on the first error, then supervises
// them. beginDrain, waitDrained and close end it, in drainConnect's order.
//
// Diagnostics carry no client address and no lb route prefix: refusals and
// server errors are counted, and verbose logs name only interfaces, ports and
// results.
//
// Goroutine safety: a frontServer's methods are safe for concurrent use,
// except that start runs at most once, and beginDrain and close act only once
// start has published the front as started: one called before that returns
// doing nothing, and the sockets start then serves wait for a later close or
// the end of start's context.

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	quic "github.com/urnetwork/quic-go"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/nginx"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The nginx.Front methods connect calls (LBALT-IMPL.md §2.7). *nginx.Front
// satisfies it, and tests use a fake.
type nginxFront interface {
	ClassifyName(name string) nginx.NameClass
	TlsConfig() *tls.Config
	QuicTlsConfig() *tls.Config
	HttpsHandler(interfaceName string) http.Handler
	HttpHandler(interfaceName string) http.Handler
	H3ApiHandler(interfaceName string) http.Handler
	AcquireQuicConnection(interfaceName string, addr netip.Addr, nameClass nginx.NameClass) (release func(), ok bool)
	ConfigureServer(httpServer *http.Server)
	// counts a completed handshake by what it did with ECH
	ObserveEchHandshake(transport string, state tls.ConnectionState)
	BeginDrain()
	Close() error
}

var _ nginxFront = (*nginx.Front)(nil)

// What the front needs of connect's handler for QUIC. *ConnectHandler
// satisfies it, so the front shares its admission, its handshake limit and its
// receive window budget, and tests use a fake.
type frontConnectQuic interface {
	// serves one connection whose name is connect's, on the caller's goroutine
	HandleQuicConn(conn *quic.Conn, carrier ResidentCarrier) bool
	// a transport counted against the handler's one unvalidated-handshake
	// limit
	NewQuicTransport(conn net.PacketConn) *quic.Transport
	// a new copy of the handler's server QUIC config, with its shared receive
	// window budget
	NewQuicConfig() *quic.Config
	// returns a closed connection's grants from that budget, for a
	// connection the handler did not serve
	releaseQuicWindow(conn *quic.Conn)
}

var _ frontConnectQuic = (*ConnectHandler)(nil)

// Identifies requests for the nginx front's identity limit
// (nginx.LimitSettings.IdentifyRequest, LBALTOPT2 R15), which an interface's
// rate_limit turns on: a request to the api or connect is its bearer token's
// client, or its network for a network token, once the token verifies for
// that upstream's audience. DefaultFrontServerSettings wires identify into
// the front's settings. Safe for concurrent use.
type frontRequestIdentifier struct {
	// verifies a token for an audience: session.ParseByJwtForAudience, whose
	// verified-claims cache keyed by the token makes a client's repeated
	// requests cheap to verify, or a test's
	parseByJwt func(ctx context.Context, token string, audience string) (*session.ByJwt, error)
	// verifies an SN25 validator rate class token for the bearer's client
	validatorClass *session.ValidatorClassVerifier
	now            func() time.Time
}

// The process's validator rate class verifier: at most 4096 verified and 1024
// refused tokens remembered.
var frontValidatorClassVerifier = session.NewValidatorClassVerifier(4096, 1024)

func init() {
	prometheus.MustRegister(&frontValidatorClassCollector{verifier: frontValidatorClassVerifier})
}

// The identifier of connect's front, over session.ParseByJwtForAudience.
func newFrontRequestIdentifier() *frontRequestIdentifier {
	return &frontRequestIdentifier{
		parseByJwt:     session.ParseByJwtForAudience,
		validatorClass: frontValidatorClassVerifier,
		now:            time.Now,
	}
}

// The verifier's decisions on class tokens, as a counter by result: refused
// by the cheap checks, answered from a cache, and verified or not by HMAC.
type frontValidatorClassCollector struct {
	verifier *session.ValidatorClassVerifier
}

var frontValidatorClassTokensDesc = prometheus.NewDesc(
	"urnetwork_front_validator_class_tokens_total",
	"SN25 validator rate class tokens the lb_alt front checked beside a verified client bearer, by result: refused (the cheap checks of shape, audience, expiry and client failed, no HMAC), cached (answered from the verified or refused cache), verified and unverified (an HMAC verification that passed or failed)",
	[]string{"result"}, nil,
)

// See prometheus.Collector.
func (self *frontValidatorClassCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- frontValidatorClassTokensDesc
}

// See prometheus.Collector.
func (self *frontValidatorClassCollector) Collect(ch chan<- prometheus.Metric) {
	stats := self.verifier.Stats()
	for result, count := range map[string]uint64{
		"refused":    stats.Refused,
		"cached":     stats.Cached,
		"verified":   stats.Verified,
		"unverified": stats.Verifications - stats.Verified,
	} {
		ch <- prometheus.MustNewConstMetric(frontValidatorClassTokensDesc, prometheus.CounterValue, float64(count), result)
	}
}

// See nginx.LimitSettings.IdentifyRequest: the client id of a verified client
// token, or the network id of a verified network token, with the api's
// audience for an api request and connect's for a connect request. Not
// identified, and so charged by its address alone, as before the identity
// limit: a request with no Authorization, another scheme or a bearer value
// that isn't a jwt, such as an api key; a token that doesn't verify, which
// session counts as any refused verification and logs only at V(1); a token
// that names neither a client nor a network; and any other upstream.
func (self *frontRequestIdentifier) identify(r *http.Request, upstream nginx.NameClass) (nginx.LimitIdentity, bool) {
	var audience string
	switch upstream {
	case nginx.NameClassApi:
		audience = session.ByJwtAudienceApi
	case nginx.NameClassConnect:
		audience = session.ByJwtAudienceConnect
	default:
		return nginx.LimitIdentity{}, false
	}
	token, ok := frontBearerJwt(r.Header.Get("Authorization"))
	if !ok {
		return nginx.LimitIdentity{}, false
	}
	// the token is counted by the app its request declares
	// (urnetwork_auth_jwt_app_verifications_total)
	verificationCtx := session.WithVerificationClientInfo(r.Context(), func() session.ClientInfo {
		return session.ClientInfoFromHeader(r.Header)
	})
	byJwt, err := self.parseByJwt(verificationCtx, token, audience)
	if err != nil {
		return nginx.LimitIdentity{}, false
	}
	if byJwt.ClientId != nil {
		identity := nginx.LimitIdentity{
			Id: *byJwt.ClientId,
		}
		// an admitted SN25 validator's api requests carry a class token for
		// this same client, which the api mints (POST /sn/validator-class)
		if upstream == nginx.NameClassApi && self.validatorClass != nil {
			if token := r.Header.Get(session.ValidatorClassHeader); token != "" {
				_, identity.Validator = self.validatorClass.Verify(token, *byJwt.ClientId, self.now())
			}
		}
		return identity, true
	}
	if byJwt.NetworkId != (server.Id{}) {
		return nginx.LimitIdentity{
			Id:      byJwt.NetworkId,
			Network: true,
		}, true
	}
	return nginx.LimitIdentity{}, false
}

// The jwt of an Authorization header's bearer credential, with the scheme
// matched in any case, as connect's transport reads it, or false: another
// scheme, an empty value, or a value that isn't three dot-separated parts,
// such as an api key, which the identity limit doesn't resolve.
func frontBearerJwt(authorization string) (string, bool) {
	const bearerPrefix = "bearer "
	if len(authorization) <= len(bearerPrefix) || !strings.EqualFold(authorization[:len(bearerPrefix)], bearerPrefix) {
		return "", false
	}
	token := authorization[len(bearerPrefix):]
	if strings.Count(token, ".") != 2 {
		return "", false
	}
	return token, true
}

// The kinds of public port (LBALT-IMPL.md §2.3), as metric labels name them.
const (
	// tcp listen.http_port, behind public tcp 80
	frontPortHttp = "http"
	// tcp listen.https_port, behind public tcp 443
	frontPortHttps = "https"
	// udp listen.quic_port, behind public udp 443
	frontPortQuic = "quic"
	// udp listen.whodis_port, behind public udp 4053 and 53
	frontPortWhodis = "whodis"
	// tcp listen.dns_port, behind public tcp 53: the zone's edge role's alone
	// (sidecar DESIGN §19.5's W9; front_dns.go)
	frontPortDns = "dns"
)

// Protocols and families of public sockets, as metric labels and the
// readiness header name them.
const (
	frontProtocolTcp = "tcp"
	frontProtocolUdp = "udp"
	frontFamilyIpv4  = "ipv4"
	frontFamilyIpv6  = "ipv6"
)

// One public socket's place in the inventory, fixed for the front's life.
type frontSocketKey struct {
	interfaceName string
	family        string
	protocol      string
	portKind      string
	address       netip.Addr
	port          int
	// the socket's place among its group's SocketsPerPort
	index int
}

// The network a bind of the socket names, so each family binds its own
// socket and never a dual-stack one.
func (self frontSocketKey) network() string {
	if self.family == frontFamilyIpv6 {
		return self.protocol + "6"
	}
	return self.protocol + "4"
}

// The exact address and port the socket binds.
func (self frontSocketKey) bindAddress() string {
	return netip.AddrPortFrom(self.address, uint16(self.port)).String()
}

// The socket's group as X-UR-Front-Sockets names it: protocol/address/port.
func (self frontSocketKey) groupName() string {
	return fmt.Sprintf("%s/%s/%d", self.protocol, self.address, self.port)
}

// The bounded metric labels: interface, family, protocol and port kind.
func (self frontSocketKey) labels() []string {
	return []string{self.interfaceName, self.family, self.protocol, self.portKind}
}

// The socket in logs: interface, family, protocol, port kind and index, with
// no address.
func (self frontSocketKey) String() string {
	return fmt.Sprintf("%s/%s/%s/%s#%d", self.interfaceName, self.family, self.protocol, self.portKind, self.index)
}

// One public socket. The handlers are set once by start; up and run are the
// socket's state, guarded by the front server's stateLock.
type frontSocket struct {
	key frontSocketKey
	// the interface's server for the socket's tcp port, or nil
	httpServer *http.Server
	// the group whose transport a udp socket feeds, set at construction, or
	// nil for a tcp socket
	quicGroup *frontQuicGroup

	up  bool
	run frontSocketRun
}

// connect's lb_alt front server: the public sockets and their dispatch,
// supervision, readiness and drain.
type frontServer struct {
	generation        string
	revision          string
	certificateExpiry time.Time
	routeTable        *nginx.RouteTable
	certificateStore  *nginx.CertificateStore
	settings          *FrontServerSettings
	// the ECH split step ahead of TCP 443's TLS (nginx/ech_split.go), nil
	// while its gate is closed
	echSplitter *nginx.EchSplitter
	// the route table's whodis tlds, as decode53 reads them
	whodisTlds [][]byte
	// every expected socket, in route table order, fixed at construction
	sockets []*frontSocket
	// every udp group, in route table order, fixed at construction
	quicGroups []*frontQuicGroup
	// the zone's edge role the whodis and dns sockets hand their dns queries
	// to (front_dns.go), or nil while dnsedge is off: set by setDnsEdge before
	// start, and read-only from then on
	dnsEdge frontDnsEdge

	// set once by start, before started is published under stateLock
	ctx           context.Context
	cancel        context.CancelFunc
	front         nginxFront
	connectQuic   frontConnectQuic
	tlsConfig     *tls.Config
	quicTlsConfig *tls.Config
	quicConfig    *quic.Config
	// quicConfig with the whodis handshake idle timeout and, when the whodis
	// transports trace, the handshake trace
	whodisQuicConfig *quic.Config
	httpServers      []*http.Server

	// closed when the drain begins; supervisors stop re-creating sockets
	drainStarted chan struct{}
	// open tcp connections and h3 api connections: what the drain waits for
	openCount *connect.MonitorValue[int]
	// sockets up, for the readiness header and the tests that wait on it
	upCount *connect.MonitorValue[int]

	supervisors sync.WaitGroup
	closeOnce   sync.Once

	stateLock   sync.Mutex
	started     bool
	draining    bool
	closing     bool
	drainCtx    context.Context
	drainCancel context.CancelFunc
	tcpConns    map[*frontTrackedConn]bool
}

// Builds the front server for a loaded route table, with every expected
// socket registered and none bound.
func newFrontServer(load *frontLoad, settings *FrontServerSettings) (*frontServer, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	sockets, err := newFrontSockets(load.routeTable, settings.SocketsPerPort)
	if err != nil {
		return nil, err
	}
	whodisTlds := [][]byte{}
	for _, whodisTld := range load.routeTable.Front.WhodisTlds {
		whodisTlds = append(whodisTlds, []byte(whodisTld))
	}
	frontServer := &frontServer{
		generation:        load.generation,
		revision:          load.revision,
		certificateExpiry: load.certificateExpiry,
		routeTable:        load.routeTable,
		certificateStore:  load.certificateStore,
		settings:          settings,
		echSplitter:       nginx.NewEchSplitter(settings.EchSplit),
		whodisTlds:        whodisTlds,
		sockets:           sockets,
		drainStarted:      make(chan struct{}),
		openCount:         connect.NewMonitorValue(0),
		upCount:           connect.NewMonitorValue(0),
		tcpConns:          map[*frontTrackedConn]bool{},
	}
	// a group's sockets are listed together, from index 0
	for _, socket := range sockets {
		if socket.key.protocol != frontProtocolUdp {
			continue
		}
		if socket.key.index == 0 {
			frontServer.quicGroups = append(frontServer.quicGroups, &frontQuicGroup{
				frontServer: frontServer,
				key:         socket.key,
			})
		}
		socket.quicGroup = frontServer.quicGroups[len(frontServer.quicGroups)-1]
	}
	return frontServer, nil
}

// Every expected socket of the route table: for each interface and present
// family, each public port, socketsPerPort times. The dns port is the route
// table's to name (listen.dns_port): without it no dns socket is expected, as
// before W9.
func newFrontSockets(routeTable *nginx.RouteTable, socketsPerPort int) ([]*frontSocket, error) {
	type frontPort struct {
		portKind string
		protocol string
		port     int
	}
	ports := []frontPort{
		{portKind: frontPortHttp, protocol: frontProtocolTcp, port: routeTable.Listen.HttpPort},
		{portKind: frontPortHttps, protocol: frontProtocolTcp, port: routeTable.Listen.HttpsPort},
		{portKind: frontPortQuic, protocol: frontProtocolUdp, port: routeTable.Listen.QuicPort},
		{portKind: frontPortWhodis, protocol: frontProtocolUdp, port: routeTable.Listen.WhodisPort},
	}
	if routeTable.Listen.DnsPort != 0 {
		ports = append(ports, frontPort{portKind: frontPortDns, protocol: frontProtocolTcp, port: routeTable.Listen.DnsPort})
	}
	sockets := []*frontSocket{}
	for _, routeInterface := range routeTable.Interfaces {
		families := []struct {
			family  string
			address string
		}{
			{family: frontFamilyIpv4, address: routeInterface.Ipv4},
			{family: frontFamilyIpv6, address: routeInterface.Ipv6},
		}
		for _, family := range families {
			if family.address == "" {
				continue
			}
			address, err := netip.ParseAddr(family.address)
			if err != nil {
				return nil, fmt.Errorf("interface %s %s: %w", routeInterface.Name, family.family, err)
			}
			for _, port := range ports {
				for index := range socketsPerPort {
					sockets = append(sockets, &frontSocket{
						key: frontSocketKey{
							interfaceName: routeInterface.Name,
							family:        family.family,
							protocol:      port.protocol,
							portKind:      port.portKind,
							address:       address,
							port:          port.port,
							index:         index,
						},
					})
				}
			}
		}
	}
	return sockets, nil
}

// Builds the nginx front around connect's router and starts the server: the
// router's H1 Connect handler serves connect names in-process through
// connect's own routes, and its ConnectHandler their QUIC.
func (self *frontServer) startWithRouter(ctx context.Context, connectRouter *ConnectRouter) error {
	return self.startWithConnectRoutes(ctx, connectRouter.Connect, connectRouter.ConnectHandler())
}

// Starts the server with connect names served in-process through connect's
// own routes (newConnectRoutes), as a connect block's private listener
// routes the requests nginx forwards it: connect sees only GET /, and the
// router answers the rest before connect counts or admits anything. GET
// /status needs no route, since the nginx front's exact /status deny answers
// it first, connect's status being standard. connectQuic serves connect
// names' QUIC.
func (self *frontServer) startWithConnectRoutes(ctx context.Context, connect http.HandlerFunc, connectQuic frontConnectQuic) error {
	return self.startWithConnect(ctx, router.NewRouter(ctx, newConnectRoutes(connect)), connectQuic)
}

// Builds the nginx front from the loaded route table and certificates, with
// WARP_VERSION for its lb status route, and starts the server.
// connectHandler serves connect names in-process, with the nginx front's
// ingress rewrite and D8 limits around it, and connectQuic serves their
// QUIC. A failure releases what was built.
func (self *frontServer) startWithConnect(ctx context.Context, connectHandler http.Handler, connectQuic frontConnectQuic) error {
	version, err := server.Version()
	if err != nil {
		return err
	}
	// the platform's post-quantum proof of each connection that asks
	// (platform_auth.go), when connect's handler signs
	if platformAuth, ok := connectQuic.(frontPlatformAuth); ok {
		self.settings.Front.Tls.PlatformAuthProof = platformAuth.platformAuthProof
		self.settings.Front.Tls.PlatformAuthReport = platformAuth.platformAuthReport
	}
	front, err := nginx.NewFront(
		ctx,
		self.routeTable,
		self.revision,
		self.certificateStore,
		connectHandler,
		version,
		self.settings.Front,
	)
	if err != nil {
		return fmt.Errorf("build the nginx front: %w", err)
	}
	if err := self.start(ctx, front, connectQuic); err != nil {
		front.Close()
		return err
	}
	return nil
}

// Opens every udp group's transport, binds and listens on every public
// socket, the udp ones joining their group's transport, then serves each
// socket and transport under its own supervisor until ctx ends or close.
// Every socket is up when it returns, so the first answer of the private
// /status already shows the complete set; a transport that can't be opened or
// a socket that can't be bound fails the start, with everything opened so far
// released. With dnsedge, a served root under or over one of the route
// table's whodis tlds fails the start before anything opens (front_dns.go).
// Runs at most once.
func (self *frontServer) start(ctx context.Context, front nginxFront, connectQuic frontConnectQuic) error {
	if err := self.checkDnsEdgeRoots(); err != nil {
		return err
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	self.ctx = cancelCtx
	self.cancel = cancel
	self.front = front
	self.connectQuic = connectQuic
	// one long-lived config of each kind for every socket, never cloned, so
	// session tickets resume across the block's sockets (D6c)
	self.tlsConfig = front.TlsConfig()
	self.quicTlsConfig = front.QuicTlsConfig()
	// connect's own QUIC config, with its shared receive window budget, but
	// refusing early data: Allow0RTT is a separate control from waiting for
	// the handshake, and connect's config allows it (D9, §4.4)
	quicConfig := connectQuic.NewQuicConfig()
	quicConfig.Allow0RTT = false
	self.quicConfig = quicConfig
	self.whodisQuicConfig = self.newWhodisQuicConfig(quicConfig)

	interfaceNameHttpsServers := map[string]*http.Server{}
	interfaceNameHttpServers := map[string]*http.Server{}
	interfaceNameApiHandlers := map[string]http.Handler{}
	for _, routeInterface := range self.routeTable.Interfaces {
		httpsServer := self.newHttpServer(front.HttpsHandler(routeInterface.Name), frontPortHttps)
		httpServer := self.newHttpServer(front.HttpHandler(routeInterface.Name), frontPortHttp)
		interfaceNameHttpsServers[routeInterface.Name] = httpsServer
		interfaceNameHttpServers[routeInterface.Name] = httpServer
		interfaceNameApiHandlers[routeInterface.Name] = front.H3ApiHandler(routeInterface.Name)
		self.httpServers = append(self.httpServers, httpsServer, httpServer)
	}
	for _, socket := range self.sockets {
		switch socket.key.portKind {
		case frontPortHttps:
			socket.httpServer = interfaceNameHttpsServers[socket.key.interfaceName]
		case frontPortHttp:
			socket.httpServer = interfaceNameHttpServers[socket.key.interfaceName]
		}
	}
	for _, quicGroup := range self.quicGroups {
		quicGroup.apiHandler = interfaceNameApiHandlers[quicGroup.key.interfaceName]
	}

	quicRuns := make([]*frontQuicRun, 0, len(self.quicGroups))
	runs := make([]frontSocketRun, 0, len(self.sockets))
	// releases what a failed start opened: the sockets, then the transports,
	// whose fan-ins close what the sockets left
	release := func() {
		for _, run := range runs {
			run.close()
		}
		for _, quicRun := range quicRuns {
			quicRun.close()
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			for _, quicGroup := range self.quicGroups {
				quicGroup.run = nil
			}
		}()
		cancel()
	}
	for _, quicGroup := range self.quicGroups {
		quicRun, err := self.openQuicTransport(quicGroup)
		if err != nil {
			release()
			return fmt.Errorf("open the quic transport of %s: %w", quicGroup, err)
		}
		quicRuns = append(quicRuns, quicRun)
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			quicGroup.run = quicRun
		}()
	}
	for _, socket := range self.sockets {
		run, err := self.openSocket(socket)
		if err != nil {
			release()
			return fmt.Errorf("bind %s %s: %w", socket.key, socket.key.bindAddress(), err)
		}
		runs = append(runs, run)
	}
	// every supervisor is counted before the front reads as started, so a
	// close that finds it started waits for every run, even one whose
	// supervisor has yet to start
	self.supervisors.Add(len(self.sockets) + len(self.quicGroups))
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for i, socket := range self.sockets {
			self.setSocketRunWithLock(socket, runs[i])
		}
		self.started = true
	}()
	if self.settings.startedObserverForTest != nil {
		self.settings.startedObserverForTest()
	}
	for i, quicGroup := range self.quicGroups {
		go self.superviseQuicTransport(quicGroup, quicRuns[i])
	}
	for i, socket := range self.sockets {
		go self.superviseSocket(socket, runs[i])
	}
	// the process's cancel without a drain, such as a confirmed handler
	// retirement, still closes the front in its order
	context.AfterFunc(cancelCtx, self.close)
	if glog.V(1) {
		glog.Infof("[front]serving %d public sockets and %d quic transports on %d interfaces\n", len(self.sockets), len(self.quicGroups), len(self.routeTable.Interfaces))
	}
	return nil
}

// Binds one socket and readies it to serve.
func (self *frontServer) openSocket(socket *frontSocket) (run frontSocketRun, err error) {
	if r := server.HandleError(func() {
		switch {
		case socket.key.portKind == frontPortDns:
			run, err = self.openDnsSocket(socket)
		case socket.key.protocol == frontProtocolTcp:
			run, err = self.openTcpSocket(socket)
		default:
			run, err = self.openQuicSocket(socket)
		}
	}); r != nil {
		return nil, fmt.Errorf("panic: %v", r)
	}
	return run, err
}

// Opens a udp group's transport, reading a panic as its failure.
func (self *frontServer) openQuicTransport(quicGroup *frontQuicGroup) (run *frontQuicRun, err error) {
	if r := server.HandleError(func() {
		run, err = self.openQuicRun(quicGroup)
	}); r != nil {
		return nil, fmt.Errorf("panic: %v", r)
	}
	return run, err
}

// Installs or clears a socket's run; a socket with a run is up.
func (self *frontServer) setSocketRunWithLock(socket *frontSocket, run frontSocketRun) {
	socket.run = run
	up := run != nil
	if socket.up == up {
		return
	}
	socket.up = up
	delta := 1
	if !up {
		delta = -1
	}
	frontSocketsUpGauge.WithLabelValues(socket.key.labels()...).Add(float64(delta))
	self.upCount.Update(func(upCount int) int {
		return upCount + delta
	})
}

// Whether the front has stopped re-creating sockets: closing, draining, or
// its context done.
func (self *frontServer) socketsStopped() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.socketsStoppedWithLock()
}

// As socketsStopped, under stateLock.
func (self *frontServer) socketsStoppedWithLock() bool {
	return self.closing || self.draining || self.ctx.Err() != nil
}

// Whether start completed.
func (self *frontServer) isStarted() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.started
}
