// Builds the in-process proxy fixture and retains each acquired owner until
// teardown has joined all resource consumers inside the test environment.
package proxy

// Integration test for the proxy server, mirroring connect/connect_test in
// spirit. It stands up, in-process:
//
//   - a real connect server (exchange + connect handler) on a plain ws port
//   - a real api server (the full api.Routes()) on a plain http port
//   - a local provider (sdk.DeviceLocal in provide mode) that egresses
//     through a user-space NAT
//   - the real proxy Http, Https, Socks and Wireguard servers
//
// A proxy device (the resident sdk.DeviceLocal created by the proxy) connects
// through the local api+connect servers and is pinned to the local provider via
// the real find-providers2 discovery path. The test then drives the proxy with
// Go network libraries (http/https/socks) and an in-process userspace WireGuard
// client, loading a local TLS target through each path (see
// setupProxyTargetTest).
//
// The SDK is pointed at the local servers via sdk.Testing_NewNetworkSpaceWithUrls.
// Hosted proxy devices are pinned to H1 (plain websocket), so no TLS/quic is
// required between the SDK and the local servers.
//
// NOTE: like connect_test, this expects the standard local test environment
// (WARP_ENV=local plus the local postgres/redis and vault, e.g. via test.sh).
// URNETWORK_LIVE_THIRD_PARTY_TESTS=1 loads the live testTargetUrl instead of
// the local target, which needs real outbound internet access.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xproxy "golang.org/x/net/proxy"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"github.com/urnetwork/userwireguard/conn"
	uwgdevice "github.com/urnetwork/userwireguard/device"
	"github.com/urnetwork/userwireguard/logger"
	"github.com/urnetwork/userwireguard/tun/tuntest"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	connectserver "github.com/urnetwork/server/connect"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/sidecartest/realhosts"
)

const (
	// the live target, loaded only with URNETWORK_LIVE_THIRD_PARTY_TESTS=1
	testTargetUrl = "https://api.bringyour.com/hello"

	// number of times the full leg sequence is run within a single setup, to
	// flush out intermittent failures (provider return-path / contract races)
	// explicitly.
	testProxyIterations = 16

	testInitialBalance = model.ByteCount(1024) * model.ByteCount(1024) * model.ByteCount(1024) * model.ByteCount(1024)
)

// proxyTestOptions parameterizes setupProxyTestWithOptions. The defaults
// reproduce the original setupProxyTest behavior.
type proxyTestOptions struct {
	// The hosted device alone uses this origin; the fixture provider retains
	// its separately owned API. A rejecting server proves local control.
	hostedApiUrl string
	// initial transfer balance redeemed for the proxy device network
	pdInitialBalance model.ByteCount
	// initial transfer balance redeemed for the provider network
	providerInitialBalance model.ByteCount
	// when true, the proxy device and the provider allow all packet
	// destinations. The production policies filter loopback/private
	// destinations for public provide relationships, which would block the
	// local target servers the contract/load tests egress to.
	disableSecurityPolicies bool
	// when true, stand up the device rpc endpoint over a plain http listener so
	// the e2e can drive it over ws (the way server/connect exposes its handler
	// for tests). Used by the device rpc e2e.
	enableDeviceRpc bool
	// the endpoint accepts XL by default, like production; true opts out
	disableDeviceRpcH1Plus bool
	deviceRpcH1PlusStats   *connect.H1PlusStats
	// Set only on an unpublished device, before its lifecycle and idle worker start.
	proxyDeviceIdleTimeout time.Duration
	// when true, a device that carries no user traffic is held as long as one
	// that does (ProxyDeviceUnusedIdleTimeout 0), for a test that watches a
	// device carry nothing for longer than the two-minute unused hold. Set as
	// proxyDeviceIdleTimeout is.
	holdUnusedProxyDevice bool
	// when true, stand up only what the device rpc CONTROL plane needs: no live
	// provider client (transport, egress NAT, provide registration) and no wait
	// for the proxy device to reach a usable egress path. For tests of rpc
	// behavior that is decided before any data flows — e.g. the sync-time
	// version and instance guards, which reject before applying state — so they
	// do not depend on real outbound internet or a provider rendezvous the
	// behavior under test never touches.
	controlPlaneOnly bool
	// the manager's ProxyDeviceManagerSettings.FeatureUses; nil notes nothing
	featureUses *model.ProxyFeatureUses
	// makes the proxy device's personal network and client what a test needs,
	// before the proxy's configuration is written and its first device opens;
	// nil leaves them as they are
	preparePdNetwork func(ctx context.Context, pdNetworkId server.Id, pdUserId server.Id, pdClientId server.Id)
	// when true, a removed client's devices close at its removal, as on the
	// proxy hosts (ProxyDeviceManagerSettings.ClientRemoved)
	closeRemovedClients bool
}

func defaultProxyTestOptions() *proxyTestOptions {
	return &proxyTestOptions{
		pdInitialBalance:       testInitialBalance,
		providerInitialBalance: testInitialBalance,
	}
}

// proxyTestHarness holds the handles a test needs after setup.
type proxyTestHarness struct {
	ctx           context.Context
	cancel        context.CancelFunc
	signedProxyId string
	proxyClient   *model.ProxyClient

	// the wg server runs under its own child context so a test can stop it
	// (simulating an instance restart) without tearing down the harness
	proxySettings      *ProxySettings
	proxyDeviceManager *ProxyDeviceManager
	socks5             *socks5Server
	httpS              *httpServer
	wg                 *wgServer
	wgCancel           context.CancelFunc

	// network/client identities for contract and balance assertions
	pdNetworkId       server.Id
	pdClientId        server.Id
	providerNetworkId server.Id
	providerClientId  server.Id
	proxyId           server.Id

	// device rpc e2e handles (set when opts.enableDeviceRpc)
	pdUserId      server.Id
	pdDeviceId    server.Id
	pdInstanceId  server.Id
	pdByClientJwt string
	platformUrl   string
	networkSpace  *sdk.NetworkSpace
	// ws url of the device rpc endpoint the DeviceRemote connects to
	deviceRpcUrl  string
	connectServer *connectserver.ConnectHandler
	exchange      *connectserver.Exchange
	closeProvider func(testing.TB)

	// the target a test loads through the proxy (set by setupProxyTargetTest)
	targetUrl       string
	targetTlsConfig *tls.Config
	closeTarget     func()

	socksPort int
	httpPort  int
	httpsPort int
	apiPort   int
	wgPort    int

	lifecycle proxyTestLifecycle
}

// Joins all resource consumers before the enclosing test environment can pop.
func (self *proxyTestHarness) close(t testing.TB) {
	if self.closeTarget != nil {
		self.closeTarget()
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer closeCancel()
	if err := self.lifecycle.close(closeCtx); err != nil {
		t.Errorf("proxy harness teardown did not join all owners: %v", err)
	}
}

// Acquires cleanup ownership in the same stack frame as setup. A panic or Goexit
// joins every registered stage before the enclosing TestEnv teardown can run.
func newProxyTestHarness(t testing.TB, setup func(*proxyTestHarness)) *proxyTestHarness {
	ctx, cancel := context.WithCancel(context.Background())
	harness := &proxyTestHarness{ctx: ctx, cancel: cancel, lifecycle: proxyTestLifecycle{cancel: cancel}}
	complete := false
	defer func() {
		if !complete {
			harness.close(t)
		}
	}()
	setup(harness)
	complete = true
	return harness
}

// Transfers the bound loopback listener to the HTTP owner and closes it if setup cannot finish.
func (self *proxyTestHarness) startApiFrontend(t testing.TB, listener net.Listener, assembly *apiServer) {
	defer func() {
		if listener != nil {
			if err := listener.Close(); err != nil {
				t.Errorf("close proxy api test listener during setup: %v", err)
			}
		}
	}()
	apiHandler, apiOptions, apiTlsConfig := assembly.httpConfiguration()
	apiPort := proxyTestTcpPort(listener)
	self.lifecycle.tlsFrontend = server.NewTestHttpServer(self.ctx, listener, &http.Server{
		Handler: apiHandler, TLSConfig: apiTlsConfig,
		ReadTimeout: apiOptions.ReadTimeout, WriteTimeout: apiOptions.WriteTimeout, IdleTimeout: apiOptions.IdleTimeout,
	})
	listener = nil
	self.apiPort = apiPort
}

// Keeps the frontend startup/cancellation boundary in one acquired scope.
func (self *proxyTestHarness) newFrontendContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(self.ctx)
	self.lifecycle.frontendCancel = cancel
	return ctx, cancel
}

// A listener failure still fails construction even when its child context no
// longer tears down the platform controls needed by partial rollback.
func (self *proxyTestHarness) requireFrontendStarted(t testing.TB, frontendCtx context.Context) {
	if self.ctx.Err() != nil || frontendCtx.Err() != nil {
		t.Fatalf("proxy server bring-up canceled the harness or frontend ctx (a listener failed to bind; see Unexpected error above)")
	}
}

// Joins every admitted hosted device while its in-process Connect peer is
// still available for final contract cleanup. Returning from one acceptance
// test must not leave netstacks competing with the next test in the package.
func closeProxyDeviceManager(t testing.TB, manager *ProxyDeviceManager) {
	if manager == nil {
		return
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer closeCancel()
	if err := manager.CloseAndWait(closeCtx); err != nil {
		t.Errorf("proxy device manager did not finish during harness teardown: %v", err)
	}
}

// Describes the shutdown boundary shared by the in-process connect handler
// and exchange used in proxy acceptance tests.
type proxyConnectLifecycle interface {
	Close()
	WaitForIdle(ctx context.Context) bool
}

// Stops admission on both server halves before joining their Redis and model
// cleanup against one bounded teardown context.
func closeProxyConnectLifecycles(
	t testing.TB,
	connectHandler proxyConnectLifecycle,
	exchange proxyConnectLifecycle,
	stop func(),
) {
	connectHandler.Close()
	exchange.Close()
	stop()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer closeCancel()
	if !connectHandler.WaitForIdle(closeCtx) {
		t.Errorf("connect handlers did not finish during harness teardown")
	}
	if !exchange.WaitForIdle(closeCtx) {
		t.Errorf("connect exchange did not finish during harness teardown")
	}
}

type proxyTestPorts struct {
	socks int
	http  int
	https int
	wg    int
}

// Reserves ports for the SOCKS, HTTP, HTTPS and WireGuard constructors through
// server.ReserveTestListenPorts: probed on the wildcard address the servers
// actually bind, from below the OS ephemeral range so the release -> bind
// window cannot lose a port to the process's own outbound dials (see the
// allocator doc in server/test_util.go; certification failure c12-1).
func reserveProxyTestPorts(t testing.TB) (*proxyTestPorts, func()) {
	ports, release, err := server.ReserveTestListenPorts("tcp", "tcp", "tcp", "udp")
	if err != nil {
		t.Fatalf("reserve proxy test ports: %v", err)
	}
	return &proxyTestPorts{
		socks: ports[0],
		http:  ports[1],
		https: ports[2],
		wg:    ports[3],
	}, release
}

func listenProxyTestTcp(t testing.TB) net.Listener {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on dynamic test port: %v", err)
	}
	return listener
}

func proxyTestTcpPort(listener net.Listener) int {
	return listener.Addr().(*net.TCPAddr).Port
}

func setProxyTestEnv() {
	// WARP_ENV must already be "local" (asserted by DefaultTestEnv before setup).
	setIfEmpty := func(k, v string) {
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	setIfEmpty("WARP_SERVICE", "test")
	setIfEmpty("WARP_BLOCK", "test")
	setIfEmpty("WARP_VERSION", "0.0.0")
	setIfEmpty("WARP_DOMAIN", "bringyour.com")
	// the wg server reads RequireFwMark(); 0 disables the (linux-only) SO_MARK
	setIfEmpty("WARP_FWMARK", "0")
}

// setupProxyTest wires up the full local environment and returns a harness.
// It must be called inside DefaultTestEnv().Run (db + redis + migrations ready).
func setupProxyTest(t testing.TB) *proxyTestHarness {
	return setupProxyTestWithOptions(t, defaultProxyTestOptions())
}

// liveThirdPartyTests reports URNETWORK_LIVE_THIRD_PARTY_TESTS=1: the target
// tests then load the live testTargetUrl, and the provider may egress to it.
func liveThirdPartyTests() bool {
	return os.Getenv("URNETWORK_LIVE_THIRD_PARTY_TESTS") == "1"
}

// localOnlySecurityPolicyGenerator wraps the harness provider's policy so it
// forwards only flows with a loopback end. The hosted device also probes
// public sites and resolvers through its provider (connect's provider probe);
// those packets, and any other public destination, are dropped before the
// provider would dial them.
func localOnlySecurityPolicyGenerator(
	generator func(context.Context, *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy,
) func(context.Context, *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy {
	return func(ctx context.Context, stats *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy {
		return &localOnlySecurityPolicy{SecurityPolicy: generator(ctx, stats)}
	}
}

type localOnlySecurityPolicy struct {
	connect.SecurityPolicy
}

func (self *localOnlySecurityPolicy) InspectEgress(provideMode protocol.ProvideMode, ipPath *connect.IpPath, payload []byte) (connect.SecurityPolicyResult, error) {
	if !ipPath.SourceIp.IsLoopback() && !ipPath.DestinationIp.IsLoopback() {
		return connect.SecurityPolicyResultDrop, nil
	}
	return self.SecurityPolicy.InspectEgress(provideMode, ipPath, payload)
}

func (self *localOnlySecurityPolicy) InspectIngress(provideMode protocol.ProvideMode, ipPath *connect.IpPath, payload []byte) (connect.SecurityPolicyResult, error) {
	if !ipPath.SourceIp.IsLoopback() && !ipPath.DestinationIp.IsLoopback() {
		return connect.SecurityPolicyResultDrop, nil
	}
	return self.SecurityPolicy.InspectIngress(provideMode, ipPath, payload)
}

// The harness provider forwards a flow only when one end is loopback, in both
// directions, and otherwise leaves the decision to the wrapped policy.
func TestLocalOnlySecurityPolicyDropsFlowsWithoutALoopbackEnd(t *testing.T) {
	policy := localOnlySecurityPolicyGenerator(connect.DisableSecurityPolicyWithStats)(
		context.Background(),
		connect.DefaultSecurityPolicyStatsCollector(),
	)
	path := func(source string, destination string) *connect.IpPath {
		return &connect.IpPath{
			Version:         4,
			Protocol:        connect.IpProtocolTcp,
			SourceIp:        net.ParseIP(source),
			SourcePort:      40000,
			DestinationIp:   net.ParseIP(destination),
			DestinationPort: 443,
		}
	}
	for _, test := range []struct {
		source      string
		destination string
		result      connect.SecurityPolicyResult
	}{
		{"10.0.0.2", "127.0.0.1", connect.SecurityPolicyResultAllow},
		{"127.0.0.1", "10.0.0.2", connect.SecurityPolicyResultAllow},
		{"10.0.0.2", "1.1.1.1", connect.SecurityPolicyResultDrop},
		{"1.1.1.1", "10.0.0.2", connect.SecurityPolicyResultDrop},
	} {
		for direction, inspect := range map[string]func(protocol.ProvideMode, *connect.IpPath, []byte) (connect.SecurityPolicyResult, error){
			"egress":  policy.InspectEgress,
			"ingress": policy.InspectIngress,
		} {
			result, err := inspect(protocol.ProvideMode_Public, path(test.source, test.destination), nil)
			if err != nil || result != test.result {
				t.Fatalf("%s %s -> %s = %s, %v; want %s", direction, test.source, test.destination, result, err, test.result)
			}
		}
	}
}

// setupProxyTargetTest is setupProxyTest for a test that loads a target
// through the proxy. The target is a local TLS server. Its loopback address is
// not public, so the security policies are disabled as for the contract load
// tests; TestProxyNonPublicTargetTimesOut covers the policies.
// URNETWORK_LIVE_THIRD_PARTY_TESTS=1 loads the live testTargetUrl with the
// production policies instead.
func setupProxyTargetTest(t testing.TB) *proxyTestHarness {
	return setupProxyTargetTestWithOptions(t, defaultProxyTestOptions())
}

func setupProxyTargetTestWithOptions(t testing.TB, opts *proxyTestOptions) *proxyTestHarness {
	if liveThirdPartyTests() {
		realhosts.Live(t)
		h := setupProxyTestWithOptions(t, opts)
		h.targetUrl = testTargetUrl
		return h
	}
	opts.disableSecurityPolicies = true
	h := setupProxyTestWithOptions(t, opts)
	baseUrl, closeTarget := startLocalTarget(t)
	h.targetUrl = baseUrl + "/data?bytes=4096"
	h.targetTlsConfig = testTargetTlsConfig
	h.closeTarget = closeTarget
	return h
}

func setupProxyTestWithOptions(t testing.TB, opts *proxyTestOptions) *proxyTestHarness {
	setProxyTestEnv()

	return newProxyTestHarness(t, func(harness *proxyTestHarness) {
		ctx, cancel := harness.ctx, harness.cancel

		// ---- local connect server (plain ws, in-process) -------------------------
		connectHost := "proxytest"
		service := "connect"
		block := "test"
		routes := map[string]string{connectHost: "127.0.0.1"}
		// The exchange's service port is the harness's own: an OS-assigned
		// loopback listener the exchange owns. On a fixed port bound with
		// SO_REUSEPORT on every address, another process with that port (a
		// second proxy package, the providertunnel tests, a second gate) took a
		// share of this harness's resident connections, and each one waited out
		// the 30s resident wait there and failed, so flows stalled.
		exchangeListener := listenProxyTestTcp(t)
		exchangePort := proxyTestTcpPort(exchangeListener)
		hostToServicePorts := map[int]int{exchangePort: exchangePort}

		exchangeSettings := connectserver.DefaultExchangeSettings()
		exchange := connectserver.NewExchangeWithListeners(
			ctx,
			connectHost,
			service,
			block,
			hostToServicePorts,
			routes,
			exchangeSettings,
			map[int]net.Listener{exchangePort: exchangeListener},
		)
		harness.lifecycle.exchange = exchange

		connectHandlerSettings := connectserver.DefaultConnectHandlerSettings()
		connectHandlerSettings.ConnectionAnnounceTimeout = 0
		// This harness drives the H1 websocket endpoint. Do not also bind the
		// production H3 and DNS ports; a running local environment owns them.
		connectHandlerSettings.ListenH3Port = 0
		connectHandlerSettings.ListenDnsPort = 0
		connectHandler := connectserver.NewConnectHandler(ctx, server.NewId(), exchange, connectHandlerSettings)
		harness.lifecycle.handler = connectHandler

		connectRoutes := []*router.Route{
			router.NewRoute("GET", "/status", router.WarpStatus),
			router.NewRoute("GET", "/", connectHandler.Connect),
		}
		connectHttp := &http.Server{Handler: router.NewRouter(ctx, connectRoutes)}
		connectListener := listenProxyTestTcp(t)
		connectClientPort := proxyTestTcpPort(connectListener)
		harness.lifecycle.connectHttp = server.NewTestHttpServer(ctx, connectListener, connectHttp)

		// ---- local api server (plain http, full route set, in-process) -----------
		apiHttp := &http.Server{Handler: router.NewRouter(ctx, api.Routes())}
		apiListener := listenProxyTestTcp(t)
		testApiPort := proxyTestTcpPort(apiListener)
		harness.lifecycle.apiHttp = server.NewTestHttpServer(ctx, apiListener, apiHttp)

		// give the listeners a moment to bind
		select {
		case <-time.After(1 * time.Second):
		}

		// ---- the test network space pointing the SDK at the local servers --------
		connectSettings := connect.DefaultConnectSettings()
		hostedApiUrl := fmt.Sprintf("http://127.0.0.1:%d", testApiPort)
		if opts.hostedApiUrl != "" {
			hostedApiUrl = opts.hostedApiUrl
		}
		networkSpace := sdk.Testing_NewNetworkSpaceWithUrls(
			ctx,
			hostedApiUrl,
			fmt.Sprintf("ws://127.0.0.1:%d", connectClientPort),
			connectSettings,
		)
		harness.lifecycle.networkSpace = networkSpace

		apiUrl := fmt.Sprintf("http://127.0.0.1:%d", testApiPort)
		platformUrl := fmt.Sprintf("ws://127.0.0.1:%d", connectClientPort)

		// ---- a local provider (sdk.DeviceLocal in provide mode) ------------------
		// The provider's network/device rows always exist, so the proxy device's
		// InitialDeviceState.Location resolves. The live provider client (transport,
		// egress NAT, provide registration) is what a control-plane-only test skips.
		providerNetworkId := server.NewId()
		providerUserId := server.NewId()
		providerNetworkName := fmt.Sprintf("provider-%s", providerNetworkId)
		providerDeviceId := server.NewId()
		providerClientId := server.NewId()
		providerInstanceId := server.NewId()

		model.Testing_CreateNetwork(ctx, providerNetworkId, providerNetworkName, providerUserId)
		model.Testing_CreateDevice(ctx, providerNetworkId, providerDeviceId, providerClientId, "provider", "provider")
		redeemBalance(t, ctx, providerNetworkId, opts.providerInitialBalance)

		closeProvider := func(t testing.TB) {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer closeCancel()
			if err := harness.lifecycle.provider.CloseAndWait(closeCtx); err != nil {
				t.Errorf("provider did not finish during harness teardown: %v", err)
			}
		}
		if !opts.controlPlaneOnly {
			providerByJwt := session.NewByJwt(providerNetworkId, providerUserId, providerNetworkName, false, false).
				Client(providerDeviceId, providerClientId).Testing_Sign()

			// The sdk's NewPlatformDeviceLocal hardcodes allowProvider=false (it's for
			// embedded source devices that reach providers via the multi-client
			// generator). A real provider needs its own client + platform transport +
			// egress NAT, so build it directly from connect primitives.
			providerStrategySettings := connect.DefaultClientStrategySettings()
			providerStrategySettings.EnableResilient = false
			providerClientStrategy := connect.NewClientStrategy(ctx, providerStrategySettings)
			harness.lifecycle.provider.strategy = providerClientStrategy

			providerOob := connect.NewApiOutOfBandControl(ctx, providerClientStrategy, providerByJwt, apiUrl)
			harness.lifecycle.provider.oob = providerOob
			providerClient := connect.NewClient(ctx, connect.Id(providerClientId), providerOob, connect.DefaultClientSettings())
			harness.lifecycle.provider.client = providerClient

			providerAuth := &connect.ClientAuth{
				ByJwt:      providerByJwt,
				InstanceId: connect.Id(providerInstanceId),
				AppVersion: server.RequireVersion(),
			}
			providerTransport := connect.NewPlatformTransportWithDefaults(
				providerClient.Ctx(),
				providerClientStrategy,
				providerClient.RouteManager(),
				platformUrl,
				providerAuth,
			)
			harness.lifecycle.provider.transport = providerTransport

			// egress via a user-space NAT, only to this machine unless the live
			// target is loaded
			providerLocalUserNat := connect.NewLocalUserNatWithDefaults(providerClient.Ctx(), providerClientId.String())
			harness.lifecycle.provider.localNat = providerLocalUserNat
			providerNatSettings := connect.DefaultRemoteUserNatProviderSettings()
			if opts.disableSecurityPolicies {
				providerNatSettings.SecurityPolicyGenerator = connect.DisableSecurityPolicyWithStats
			}
			if !liveThirdPartyTests() {
				providerNatSettings.SecurityPolicyGenerator = localOnlySecurityPolicyGenerator(
					providerNatSettings.SecurityPolicyGenerator,
				)
			}
			providerRemoteNat := connect.NewRemoteUserNatProvider(providerClient, providerLocalUserNat, providerNatSettings)
			harness.lifecycle.provider.remoteNat = providerRemoteNat

			// provide public, with return-traffic stream so the source can open both the
			// forward and companion contracts
			providerClient.ContractManager().SetProvideModesWithReturnTraffic(map[protocol.ProvideMode]bool{
				protocol.ProvideMode_Public:  true,
				protocol.ProvideMode_Network: true,
			})

			// wait for the provider's provide to register on the platform before the
			// proxy device tries to open contracts to it
			waitFor(t, 30*time.Second, "provider provide registered", func() bool {
				modes, err := model.GetProvideModes(ctx, providerClientId)
				return err == nil && len(modes) > 0
			})
			fmt.Printf("[progress]provider provide registered\n")
		}

		// ---- the proxy device's network/device/client + balance ------------------
		pdNetworkId := server.NewId()
		pdUserId := server.NewId()
		pdNetworkName := fmt.Sprintf("proxydev-%s", pdNetworkId)
		pdDeviceId := server.NewId()
		pdClientId := server.NewId()

		model.Testing_CreateNetwork(ctx, pdNetworkId, pdNetworkName, pdUserId)
		model.Testing_CreateDevice(ctx, pdNetworkId, pdDeviceId, pdClientId, "proxydevice", "proxydevice")
		redeemBalance(t, ctx, pdNetworkId, opts.pdInitialBalance)
		if opts.preparePdNetwork != nil {
			opts.preparePdNetwork(ctx, pdNetworkId, pdUserId, pdClientId)
		}

		// the proxy device connects "by location" pinned directly to the provider
		// client id, which the real find-providers2 path resolves.
		location := &sdk.ConnectLocation{
			ConnectLocationId: &sdk.ConnectLocationId{
				ClientId: server.ToSdkId(providerClientId),
			},
		}

		proxyDeviceConfig := &model.ProxyDeviceConfig{
			ProxyDeviceConnection: model.ProxyDeviceConnection{
				ClientId: pdClientId,
			},
			ProxyDeviceMode: model.ProxyDeviceModeDevice,
			InitialDeviceState: &model.ProxyDeviceState{
				Location: location,
			},
		}
		if err := model.CreateProxyDeviceConfig(ctx, proxyDeviceConfig); err != nil {
			t.Fatalf("create proxy device config: %v", err)
		}
		proxyId := proxyDeviceConfig.ProxyId

		// seed a few high-sequence proxy_client_ipv4 rows so CreateProxyClient(wg)
		// can allocate a client ip (avoids the 10M-row ResetProxyClientIpv4).
		seedProxyClientIpv4(t, ctx)

		proxyClient, err := model.CreateProxyClient(
			ctx,
			proxyId,
			pdClientId,
			proxyDeviceConfig.InstanceId,
			model.CreateProxyClientOptions{EnableWg: true},
		)
		if err != nil {
			t.Fatalf("create proxy client: %v", err)
		}
		signedProxyId := proxyClient.AuthToken

		// ---- the real proxy servers (socks/http/https/wg/api) --------------------
		proxySettings := DefaultProxySettings()
		if opts.disableDeviceRpcH1Plus {
			proxySettings.EnableDeviceRpcH1Plus = false
		}
		proxySettings.DeviceRpcH1PlusStats = opts.deviceRpcH1PlusStats
		testPorts, releaseTestPorts := reserveProxyTestPorts(t)
		defer releaseTestPorts()
		proxySettings.SocksPort = testPorts.socks
		proxySettings.HttpPort = testPorts.http
		proxySettings.HttpsPort = testPorts.https
		proxySettings.WgPort = testPorts.wg

		transportTls := server.NewTransportTls(
			map[string]bool{},
			&server.TransportTlsSettings{EnableSelfSign: true, DefaultHostName: "127.0.0.1"},
		)

		pdmSettings := DefaultProxyDeviceManagerSettings()
		pdmSettings.NetworkSpace = networkSpace
		if opts.disableSecurityPolicies {
			pdmSettings.ClientSecurityPolicyGenerator = connect.DisableSecurityPolicyWithStats
		}
		pdmSettings.FeatureUses = opts.featureUses
		if opts.closeRemovedClients {
			pdmSettings.ClientRemoved = DefaultClientRemovedSettings()
		}
		proxyDeviceManager := NewProxyDeviceManager(ctx, pdmSettings)
		harness.lifecycle.manager = proxyDeviceManager
		if idleTimeout := opts.proxyDeviceIdleTimeout; 0 < idleTimeout || opts.holdUnusedProxyDevice {
			buildProxyDevice := proxyDeviceManager.proxyDeviceBuilder
			holdUnused := opts.holdUnusedProxyDevice
			proxyDeviceManager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
				pd, err := buildProxyDevice(proxyId)
				if err == nil {
					// The builder has not published pd or started CancelIfIdle.
					if 0 < idleTimeout {
						pd.settings.ProxyDeviceIdleTimeout = idleTimeout
					}
					if holdUnused {
						pd.settings.ProxyDeviceUnusedIdleTimeout = 0
					}
				}
				return pd, err
			}
		}

		deviceRpcUrl := ""
		if opts.enableDeviceRpc {
			// expose the device rpc endpoint the way server/connect exposes its
			// handler for tests: the same handler wired into a plain http listener,
			// dialed over ws. Production serves it over the proxy api TLS listener
			// (NewApiServer); here we avoid the self-signed TLS trust setup. The
			// DeviceRemote connects here directly with the signed proxy id — no
			// resident or proxy_host indirection.
			deviceRpc := NewDeviceRpcHandler(proxyDeviceManager, proxySettings)
			deviceRpcHttp := &http.Server{
				Handler: router.NewRouter(ctx, []*router.Route{
					router.NewRoute("GET", "/device-rpc", deviceRpc.ServeHTTP),
				}),
			}
			deviceRpcListener := listenProxyTestTcp(t)
			testDeviceRpcPort := proxyTestTcpPort(deviceRpcListener)
			harness.lifecycle.deviceRpc = server.NewTestHttpServer(ctx, deviceRpcListener, deviceRpcHttp)
			deviceRpcUrl = fmt.Sprintf("ws://127.0.0.1:%d", testDeviceRpcPort)
		}

		releaseTestPorts()
		frontendCtx, frontendCancel := harness.newFrontendContext()
		socks5 := NewSocks5Server(frontendCtx, frontendCancel, proxyDeviceManager, transportTls, proxySettings)
		harness.lifecycle.socksListener = socks5
		harness.lifecycle.socksIngress = socks5
		httpS := NewHttpServer(frontendCtx, frontendCancel, proxyDeviceManager, transportTls, proxySettings)
		harness.lifecycle.httpListener = httpS
		harness.lifecycle.httpIngress = httpS
		wgCtx, wgCancel := context.WithCancel(ctx)
		harness.lifecycle.wgCancel = wgCancel
		wg := NewWgServer(wgCtx, wgCancel, proxyDeviceManager, proxySettings)
		// Share production routes, authentication, tls selection and timeouts while
		// retaining independent ownership of handlers and hijacked rpc sessions.
		apiAssembly := &apiServer{
			ctx: ctx, cancel: cancel, proxyDeviceManager: proxyDeviceManager,
			transportTls: transportTls, settings: proxySettings,
		}
		harness.startApiFrontend(t, listenProxyTestTcp(t), apiAssembly)

		// give the proxy listeners a moment to bind
		select {
		case <-time.After(1 * time.Second):
		}

		// Listener workers cancel the frontend child on failure. Keep that a
		// construction error without canceling controls needed by rollback.
		harness.requireFrontendStarted(t, frontendCtx)

		// register the wg client with the wg server (in production this is driven by
		// the proxy client notification / warmup callback)
		if err := wg.AddProxyClients(proxyClient); err != nil {
			t.Fatalf("wg add proxy client: %v", err)
		}

		// warm up the proxy device: open it and wait until it has a usable path to
		// the provider before we start driving traffic through it. A
		// control-plane-only test has no live provider, so it opens the device (the
		// hosted DeviceLocal and its rpc listener exist as soon as it is created)
		// but never waits for a usable egress path.
		pd, err := proxyDeviceManager.OpenProxyDevice(proxyId)
		if err != nil {
			t.Fatalf("open proxy device: %v", err)
		}
		if !opts.controlPlaneOnly {
			if ready := pd.WaitForReady(ctx, 60*time.Second); !ready {
				t.Fatalf("proxy device did not become ready (provider not reachable)")
			}
			fmt.Printf("[progress]proxy device ready\n")
		}

		harness.ctx = ctx
		harness.cancel = cancel
		harness.signedProxyId = signedProxyId
		harness.proxyClient = proxyClient
		harness.proxySettings = proxySettings
		harness.proxyDeviceManager = proxyDeviceManager
		harness.socks5 = socks5
		harness.httpS = httpS
		harness.wg = wg
		harness.wgCancel = wgCancel
		harness.pdNetworkId = pdNetworkId
		harness.pdClientId = pdClientId
		harness.providerNetworkId = providerNetworkId
		harness.providerClientId = providerClientId
		harness.proxyId = proxyId
		harness.pdUserId = pdUserId
		harness.pdDeviceId = pdDeviceId
		harness.pdInstanceId = proxyDeviceConfig.InstanceId
		harness.pdByClientJwt = session.NewByJwt(pdNetworkId, pdUserId, pdNetworkName, false, false).Client(pdDeviceId, pdClientId).Testing_Sign()
		harness.platformUrl = platformUrl
		harness.networkSpace = networkSpace
		harness.deviceRpcUrl = deviceRpcUrl
		harness.connectServer = connectHandler
		harness.exchange = exchange
		harness.closeProvider = closeProvider
		harness.socksPort = testPorts.socks
		harness.httpPort = testPorts.http
		harness.httpsPort = testPorts.https
		harness.wgPort = testPorts.wg
	})
}

func redeemBalance(t testing.TB, ctx context.Context, networkId server.Id, initialTransferBalance model.ByteCount) {
	balanceCode, err := model.CreateBalanceCode(
		ctx,
		initialTransferBalance,
		365*24*time.Hour,
		0,
		// unique per call so a network can be topped up repeatedly
		fmt.Sprintf("test-%s-%s", networkId, server.NewId()),
		"",
		"",
	)
	if err != nil {
		t.Fatalf("create balance code: %v", err)
	}
	result, err := model.RedeemBalanceCode(
		&model.RedeemBalanceCodeArgs{
			Secret:    balanceCode.Secret,
			NetworkId: networkId,
		},
		ctx,
	)
	if err != nil {
		t.Fatalf("redeem balance code: %v", err)
	}
	if result.Error != nil {
		t.Fatalf("redeem balance code: %v", result.Error.Message)
	}
}

// Gives the proxy device network the Pro plan, for a test that uses SOCKS or
// WireGuard. Both are Pro features, and pro.yml enforces them (config
// 66239cd, 2026-12-03), so the harness network, on the free plan, is refused a
// SOCKS sign-in and its WireGuard registration. The plan is enforced as for
// any network; nothing turns enforcement off.
//
// Pro is a 0-byte Pro marker in its window, the shape a Pro period's marker
// has. It funds nothing, so the network's paid data stays what the test
// redeemed, and its balance and ledger checks are unchanged. The setup's
// device keeps the session it was minted with, without Pro, as a network's
// device does after an upgrade. The setup's WireGuard registration, which the
// plan refused, is made again.
func (self *proxyTestHarness) givePro(t testing.TB) {
	t.Helper()
	now := server.NowUtc()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.Raise(model.AddProTransferBalanceInTx(tx, self.ctx, self.pdNetworkId, 0, now.Add(-time.Hour), now.Add(24*time.Hour)))
	})
	// the setup's reads cached the free plan in this process
	if !model.UpdateProNetwork(self.ctx, self.pdNetworkId) {
		t.Fatal("the proxy device network has no Pro after its Pro marker")
	}
	if err := self.wg.AddProxyClients(self.proxyClient); err != nil {
		t.Fatalf("wg add proxy client: %v", err)
	}
}

// seedProxyClientIpv4 inserts a small block of high-sequence rows. CreateProxyClient
// selects a row with sequence_id >= rand(0, ~31/32*ProxyClientIpv4Count), so the
// rows must sit near the top of the sequence space.
func seedProxyClientIpv4(t testing.TB, ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		base := int64(model.ProxyClientIpv4Count - 64)
		for i := 0; i < 64; i += 1 {
			seq := base + int64(i)
			// arbitrary distinct ipv4 (10.b.c.d), avoiding 10.0.0.0
			ipv4 := int64(0x0A000000) + seq + 1
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO proxy_client_ipv4 (sequence_id, client_ipv4)
				VALUES ($1, $2)
				`,
				seq,
				ipv4,
			))
		}
	})
}

func TestProxy(t *testing.T) {
	if testing.Short() {
		return
	}
	// The full external-path sequence is intentionally expensive, so set up
	// exactly once and perform its repetitions within that setup.
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fmt.Printf("[progress]start TestProxy\n")
		h := setupProxyTargetTest(t)
		defer h.close(t)
		// SOCKS and WireGuard are Pro features
		h.givePro(t)

		// run the full leg sequence repeatedly within one setup to flush out
		// intermittent failures (e.g. return-path / contract races). The shared
		// proxy device re-claims its mode on each call — tun via DialContext,
		// wg via activateClient — so the modes can interleave within an iteration.
		for i := 0; i < testProxyIterations; i += 1 {
			fmt.Printf("[progress]iteration %d/%d\n", i+1, testProxyIterations)
			testProxyHttp(t, h)
			testProxySocks(t, h)
			testProxyHttps(t, h)
			testProxyWireguard(t, h)
		}
	})
}

func TestProxyNonPublicTargetTimesOut(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		h := setupProxyTest(t)
		defer h.close(t)

		var targetReached atomic.Bool
		targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetReached.Store(true)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer targetServer.Close()

		proxyUrl, err := url.Parse(fmt.Sprintf("http://%s:x@127.0.0.1:%d", h.signedProxyId, h.httpPort))
		if err != nil {
			t.Fatalf("parse proxy url: %v", err)
		}
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyUrl)},
			Timeout:   1 * time.Second,
		}
		defer client.CloseIdleConnections()

		startTime := time.Now()
		response, err := client.Get(targetServer.URL)
		if response != nil {
			response.Body.Close()
			t.Fatalf("non-public target returned status %d", response.StatusCode)
		}
		var netError net.Error
		if !errors.As(err, &netError) || !netError.Timeout() {
			t.Fatalf("expected connect timeout for non-public target, got %v", err)
		}
		if time.Since(startTime) < 750*time.Millisecond {
			t.Fatalf("non-public target failed before the connect timeout: %v", err)
		}
		if targetReached.Load() {
			t.Fatalf("non-public target was reached through the proxy")
		}
	})
}

// TestProxyWgRestartReconnect simulates a proxy instance restart for the wg
// path. The wg server is stopped (losing all in-memory wireguard state:
// sessions, peer table, learned endpoints) and a new one is started on the
// same port with the same server key, with the peers restored the way the
// startup full sync does. The SAME wireguard client — still holding the now
// dead session, never reconfigured or restarted — must detect the dead session
// through its own timers, re-handshake, and resume traffic.
func TestProxyWgRestartReconnect(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fmt.Printf("[progress]start TestProxyWgRestartReconnect\n")
		h := setupProxyTargetTest(t)
		defer h.close(t)
		// WireGuard is a Pro feature
		h.givePro(t)

		// a long-lived wg client + netstack that survive the server restart
		wgCtx, wgCancel := context.WithCancel(h.ctx)
		defer wgCancel()
		transport, closeWgClient := startWgClient(t, wgCtx, h.proxyClient.WgConfig, h.wgPort)
		defer closeWgClient()

		// establish the session and confirm traffic
		requireProxyGet(t, h, "wg-before-restart", transport)

		// stop the wg server, releasing its socket and all in-memory state
		fmt.Printf("[progress]restarting wg server\n")
		h.wgCancel()
		waitFor(t, 15*time.Second, "wg port release", func() bool {
			pc, err := net.ListenPacket("udp4", fmt.Sprintf("0.0.0.0:%d", h.wgPort))
			if err != nil {
				return false
			}
			pc.Close()
			return true
		})
		// drop pooled tcp connections through the dead tunnel so the first
		// post-restart attempt dials fresh (the dial's syns are the client
		// traffic that triggers the wg re-handshake)
		transport.CloseIdleConnections()

		// new wg server: same vault key, same port, empty peer table
		wg2Ctx, wg2Cancel := context.WithCancel(h.ctx)
		defer wg2Cancel()
		wg2 := NewWgServer(wg2Ctx, wg2Cancel, h.proxyDeviceManager, h.proxySettings)

		// restore the peers the way the notification startup full sync does
		if err := wg2.SyncProxyClients([]*model.ProxyClient{h.proxyClient}, server.NowUtc()); err != nil {
			t.Fatalf("wg: restore clients after restart: %v", err)
		}

		// the client's first sends go into the dead session; its new-handshake
		// timer (~15s of unanswered data) then re-initiates, the restored peer
		// answers, and traffic resumes
		restartTime := time.Now()
		requireProxyGet(t, h, "wg-after-restart", transport)
		fmt.Printf("[progress]wg reconnected %v after restart\n", time.Since(restartTime).Round(time.Second))
	})
}

// TestProxyIdleDeviceRecreate exercises the idle device lifecycle in the device
// manager: a proxy id whose device goes idle (canceled via CancelIfIdle) is
// cleaned up (Run() exits on the canceled tun ctx, the cleanup closes the
// DeviceLocal and removes the proxy id from the manager), and a subsequent
// request for the same proxy id must create a brand new, working device rather
// than hand back the dead one.
func TestProxyIdleDeviceRecreate(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fmt.Printf("[progress]start TestProxyIdleDeviceRecreate\n")
		h := setupProxyTargetTest(t)
		defer h.close(t)

		// the device opened during setup, reachable for the proxy id
		pd1, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		if err != nil {
			t.Fatalf("open proxy device: %v", err)
		}
		// confirm the device serves https before we idle it
		testProxyHttps(t, h)

		// ---- idle the device via CancelIfIdle ----
		// push last activity past the idle timeout (the atomic activity timestamp
		// the manager's idle checker reads) so CancelIfIdle cancels the device,
		// exactly as the background idle checker would.
		pd1.lastActivityNanos.Store(time.Now().Add(-2 * pd1.settings.ProxyDeviceIdleTimeout).UnixNano())
		if !pd1.CancelIfIdle() {
			t.Fatalf("CancelIfIdle did not cancel the idle device")
		}

		// ---- wait for the idle device to be cleaned up ----
		// Run() exits on the canceled tun ctx; the cleanup closes the DeviceLocal
		// and removes the proxy id from the manager.
		waitFor(t, 15*time.Second, "idle device removed from manager", func() bool {
			h.proxyDeviceManager.stateLock.Lock()
			defer h.proxyDeviceManager.stateLock.Unlock()
			_, ok := h.proxyDeviceManager.proxyDevices[h.proxyId]
			return !ok
		})
		// the cleanup closes the DeviceLocal before removing the map entry, so by
		// now the old device is fully torn down
		if !pd1.deviceLocal.GetDone() {
			t.Fatalf("idle device's DeviceLocal was not closed by cleanup")
		}

		// ---- a new request must create a new, working device ----
		pd2, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		if err != nil {
			t.Fatalf("re-open proxy device after idle cleanup: %v", err)
		}
		if pd2 == pd1 {
			t.Fatalf("expected a new proxy device after idle cleanup, got the dead instance back")
		}
		if pd2.deviceLocal.GetDone() {
			t.Fatalf("recreated proxy device is already closed")
		}
		if ready := pd2.WaitForReady(h.ctx, 60*time.Second); !ready {
			t.Fatalf("recreated proxy device did not become ready")
		}
		// and it must actually serve traffic again
		testProxyHttps(t, h)
		fmt.Printf("[progress]idle device recreated and serving\n")
	})
}

// TestProxyClosedDeviceRecreate covers the case the proxy context alone does
// not: its DeviceLocal lifecycle can be closed directly while the outer proxy
// context remains live. OpenProxyDevice must replace that truly closed device,
// while TestProxyDeviceActiveKeepsUnsatisfiedWindowForForeverRetry separately
// proves that a live but unsatisfied window is retained.
func TestProxyClosedDeviceRecreate(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		fmt.Printf("[progress]start TestProxyDeadDeviceRecreate\n")
		h := setupProxyTargetTest(t)
		defer h.close(t)

		pd1, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		if err != nil {
			t.Fatalf("open proxy device: %v", err)
		}
		if ready := pd1.WaitForReady(h.ctx, 60*time.Second); !ready {
			t.Fatalf("proxy device did not become ready")
		}
		// confirm it serves https before closing the inner lifecycle
		testProxyHttps(t, h)

		// ---- kill the egress without canceling the device context ----
		pd1.deviceLocal.Close()

		// The outer proxy context remains live, while DeviceLocal now reports its
		// distinct lifecycle completion and the egress window is gone.
		if !pd1.UpdateActivity() {
			t.Fatalf("precondition: expected pd1 context still live after deviceLocal.Close()")
		}
		if pd1.deviceLocal.GetWindowStatus().MinSatisfied {
			t.Fatalf("precondition: expected egress window collapsed after deviceLocal.Close()")
		}

		// ---- a new request must recreate the device, not hand back the dead one ----
		pd2, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		if err != nil {
			t.Fatalf("re-open proxy device after egress died: %v", err)
		}
		if pd2 == pd1 {
			t.Fatalf("expected a new proxy device after the egress died, got the dead instance back")
		}
		if ready := pd2.WaitForReady(h.ctx, 60*time.Second); !ready {
			t.Fatalf("recreated proxy device did not become ready")
		}
		// and it must actually serve traffic again
		testProxyHttps(t, h)
		fmt.Printf("[progress]dead device recreated and serving\n")
	})
}

func waitFor(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		select {
		case <-time.After(500 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// testProxyHttp drives the http proxy (CONNECT to an https target).
func testProxyHttp(t testing.TB, h *proxyTestHarness) {
	fmt.Printf("[progress]http leg\n")
	proxyUrl, err := url.Parse(fmt.Sprintf("http://%s:x@127.0.0.1:%d", h.signedProxyId, h.httpPort))
	if err != nil {
		t.Fatalf("http: parse proxy url: %v", err)
	}
	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyUrl),
	}
	requireProxyGet(t, h, "http", transport)
}

// testProxyHttps drives the https proxy (the proxy connection itself is TLS).
func testProxyHttps(t testing.TB, h *proxyTestHarness) {
	fmt.Printf("[progress]https leg\n")
	requireProxyGet(t, h, "https", proxyHttpsTransport(t, h))
}

// requireProxyHttpsFirstTry loads the harness target through the https proxy
// once, where testProxyHttps tries again for up to two minutes.
func requireProxyHttpsFirstTry(t testing.TB, h *proxyTestHarness) {
	t.Helper()
	client := &http.Client{
		Transport: proxyHttpsTransport(t, h),
		Timeout:   60 * time.Second,
	}
	defer client.CloseIdleConnections()
	resp, err := client.Get(h.targetUrl)
	if err != nil {
		t.Fatalf("the first page did not load at the first try: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the first page did not load at the first try: status %d, %v", resp.StatusCode, err)
	}
}

func proxyHttpsTransport(t testing.TB, h *proxyTestHarness) *http.Transport {
	t.Helper()
	proxyUrl, err := url.Parse(fmt.Sprintf("https://%s:x@127.0.0.1:%d", h.signedProxyId, h.httpsPort))
	if err != nil {
		t.Fatalf("https: parse proxy url: %v", err)
	}
	return &http.Transport{
		Proxy: http.ProxyURL(proxyUrl),
		// the proxy presents a self-signed cert; this also relaxes the target's
		// tls (acceptable for the https-proxy leg).
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
}

// testProxySocks drives the socks5 proxy.
func testProxySocks(t testing.TB, h *proxyTestHarness) {
	fmt.Printf("[progress]socks leg\n")
	dialer, err := xproxy.SOCKS5(
		"tcp",
		fmt.Sprintf("127.0.0.1:%d", h.socksPort),
		&xproxy.Auth{User: h.signedProxyId, Password: "x"},
		xproxy.Direct,
	)
	if err != nil {
		t.Fatalf("socks: dialer: %v", err)
	}
	contextDialer, ok := dialer.(xproxy.ContextDialer)
	if !ok {
		t.Fatalf("socks: dialer is not a ContextDialer")
	}
	transport := &http.Transport{
		DialContext: contextDialer.DialContext,
	}
	requireProxyGet(t, h, "socks", transport)
}

// testProxyWireguard drives the wg server with an in-process userspace
// WireGuard client and an HTTP GET routed over the tunnel.
func testProxyWireguard(t testing.TB, h *proxyTestHarness) {
	fmt.Printf("[progress]wireguard leg\n")

	// per-call ctx so the netstack bridge goroutines are torn down when this leg
	// returns (important when the leg sequence runs in a loop).
	wgCtx, wgCancel := context.WithCancel(h.ctx)
	defer wgCancel()

	transport, closeWgClient := startWgClient(t, wgCtx, h.proxyClient.WgConfig, h.wgPort)
	// close synchronously at leg end: each leg connects as the same peer (same
	// key/ip), and a lingering previous client device would flap the server
	// peer's endpoint into the next leg
	defer closeWgClient()
	requireProxyGet(t, h, "wireguard", transport)
}

// startWgClient brings up an in-process userspace WireGuard client and a
// netstack bound to the client's tunnel address, returning an http transport
// that dials through the tunnel and a close function for the client device
// (also invoked if ctx is canceled first).
func startWgClient(t testing.TB, ctx context.Context, wgConfig *model.WgConfig, wgPort int) (*http.Transport, func()) {
	if wgConfig == nil {
		t.Fatalf("wg: proxy client has no wg config")
	}

	clientPrivate, err := wgtypes.ParseKey(wgConfig.ClientPrivateKey)
	if err != nil {
		t.Fatalf("wg: parse client private key: %v", err)
	}
	serverPublic, err := wgtypes.ParseKey(wgConfig.ProxyPublicKey)
	if err != nil {
		t.Fatalf("wg: parse server public key: %v", err)
	}
	var presharedKey *wgtypes.Key
	if wgConfig.PresharedKey != "" {
		key, err := wgtypes.ParseKey(wgConfig.PresharedKey.Reveal())
		if err != nil {
			t.Fatalf("wg: parse shared secret: %v", err)
		}
		presharedKey = &key
	}

	mtu := 1420

	clientCtx, clientCancel := context.WithCancel(ctx)
	clientTun := tuntest.NewChannelTUN()
	clientDevice := uwgdevice.NewDevice(
		clientTun.TUN(),
		conn.NewDefaultBind(),
		logger.NewLogger(logger.LogLevelError, "wgclient: "),
	)
	zeroPort := 0
	wgClientConfig := wgtypes.Config{
		PrivateKey:   &clientPrivate,
		ListenPort:   &zeroPort,
		ReplacePeers: true,
		Peers: []wgtypes.PeerConfig{
			{
				PublicKey:    serverPublic,
				PresharedKey: presharedKey,
				Endpoint: &net.UDPAddr{
					IP:   net.IPv4(127, 0, 0, 1),
					Port: wgPort,
				},
				ReplaceAllowedIPs: true,
				AllowedIPs: []net.IPNet{
					{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)},
				},
			},
		},
	}
	if err := clientDevice.IpcSet(&wgClientConfig); err != nil {
		clientCancel()
		clientDevice.Close()
		t.Fatalf("wg: configure client device: %v", err)
	}
	if err := clientDevice.Up(); err != nil {
		clientCancel()
		clientDevice.Close()
		t.Fatalf("wg: bring client up: %v", err)
	}

	wgStack, err := newWgClientStack(clientCtx, wgConfig.ClientIpv4, mtu, clientTun)
	if err != nil {
		clientCancel()
		clientDevice.Close()
		t.Fatalf("wg: create client netstack: %v", err)
	}
	transport := &http.Transport{
		DialContext: wgStack.DialContext,
	}
	var closeOnce sync.Once
	closeDone := make(chan struct{})
	closeWgClient := func() {
		closeOnce.Do(func() {
			defer close(closeDone)
			transport.CloseIdleConnections()
			clientCancel()
			clientDevice.Close()
			wgStack.CloseAndWait()
		})
		<-closeDone
	}
	go func() {
		select {
		case <-ctx.Done():
			closeWgClient()
		case <-closeDone:
		}
	}()

	return transport, closeWgClient
}

// requireProxyGet issues a GET to the harness target through the given
// transport, retrying while the proxy device establishes its path to the
// provider.
func requireProxyGet(t testing.TB, h *proxyTestHarness, leg string, transport *http.Transport) {
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = h.targetTlsConfig
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   60 * time.Second,
	}
	defer client.CloseIdleConnections()

	deadline := time.Now().Add(120 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		req, err := http.NewRequest("GET", h.targetUrl, nil)
		if err != nil {
			t.Fatalf("%s: new request: %v", leg, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			fmt.Printf("[progress][%s]retry err=%v\n", leg, err)
			select {
			case <-time.After(2 * time.Second):
			}
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode < 200 || 400 <= resp.StatusCode {
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			fmt.Printf("[progress][%s]retry status=%d\n", leg, resp.StatusCode)
			select {
			case <-time.After(2 * time.Second):
			}
			continue
		}
		fmt.Printf("[progress][%s]OK status=%d bytes=%d\n", leg, resp.StatusCode, len(body))
		return
	}
	t.Fatalf("%s: could not load %s through proxy: %v", leg, h.targetUrl, lastErr)
}

// ---- in-process userspace WireGuard client netstack -------------------------

// wgClientStack is a gVisor netstack bound to the wg client's assigned ipv4,
// bridged to a userspace WireGuard device via a channel TUN. Outbound packets
// from the netstack are fed to the wg device (encrypted, sent to the wg server);
// inbound decrypted packets are injected back into the netstack.
type wgClientStack struct {
	stack     *stack.Stack
	nicId     tcpip.NICID
	endpoint  *channel.Endpoint
	cancel    context.CancelFunc
	workers   sync.WaitGroup
	closeOnce sync.Once
}

func newWgClientStack(ctx context.Context, clientIPv4 netip.Addr, mtu int, tunDev *tuntest.ChannelTUN) (*wgClientStack, error) {
	stackCtx, cancel := context.WithCancel(ctx)
	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocolWithOptions(ipv4.Options{AllowExternalLoopbackTraffic: true}),
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
			icmp.NewProtocol4,
		},
		HandleLocal: false,
	})

	nicId := tcpip.NICID(1)
	ep := channel.New(512, uint32(mtu), "")
	result := &wgClientStack{stack: s, nicId: nicId, endpoint: ep, cancel: cancel}
	cleanup := func() {
		result.CloseAndWait()
	}

	if tcpipErr := s.CreateNIC(nicId, ep); tcpipErr != nil {
		cleanup()
		return nil, fmt.Errorf("create nic: %v", tcpipErr)
	}
	protoAddr := tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddrFromSlice(clientIPv4.AsSlice()).WithPrefix(),
	}
	if tcpipErr := s.AddProtocolAddress(nicId, protoAddr, stack.AddressProperties{}); tcpipErr != nil {
		cleanup()
		return nil, fmt.Errorf("add address: %v", tcpipErr)
	}
	s.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: nicId})

	// netstack -> wg device (app sends): drain ep, write to the tun outbound.
	result.workers.Add(1)
	go func() {
		defer result.workers.Done()
		for {
			pkt := ep.ReadContext(stackCtx)
			if pkt == nil {
				return
			}
			b := append([]byte(nil), pkt.ToView().AsSlice()...)
			pkt.DecRef()
			select {
			case tunDev.Outbound <- b:
			case <-stackCtx.Done():
				return
			}
		}
	}()

	// wg device -> netstack (app receives): inject decrypted packets.
	result.workers.Add(1)
	go func() {
		defer result.workers.Done()
		for {
			select {
			case <-stackCtx.Done():
				return
			case p, ok := <-tunDev.Inbound:
				if !ok {
					return
				}
				pkb := stack.NewPacketBuffer(stack.PacketBufferOptions{
					Payload: buffer.MakeWithData(p),
				})
				ep.InjectInbound(header.IPv4ProtocolNumber, pkb)
				pkb.DecRef()
			}
		}
	}()

	return result, nil
}

// CloseAndWait retires the link bridges and every gVisor protocol worker. A
// canceled bridge context alone does not stop the TCP dispatcher created by a
// dial, so each acceptance-test leg must close and join the stack itself.
func (self *wgClientStack) CloseAndWait() {
	self.closeOnce.Do(func() {
		self.cancel()
		self.endpoint.Close()
		self.stack.Close()
		self.stack.Wait()
		self.workers.Wait()
	})
}

func (self *wgClientStack) DialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}

	ip := net.ParseIP(host)
	if ip == nil {
		// the netstack does not resolve dns; resolve the target ipv4 locally and
		// dial it over the tunnel (the provider egresses to it).
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no ipv4 for %s", host)
		}
		ip = ips[0]
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("not an ipv4 address: %s", ip)
	}

	fa := tcpip.FullAddress{
		NIC:  self.nicId,
		Addr: tcpip.AddrFromSlice(ip4),
		Port: uint16(port),
	}
	return gonet.DialContextTCP(ctx, self.stack, fa, ipv4.ProtocolNumber)
}
