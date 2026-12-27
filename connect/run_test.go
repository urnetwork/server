package connect

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	connectlib "github.com/urnetwork/connect"
	"github.com/urnetwork/quic-go"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
)

func TestConnectWarmupTargetsOnlyIPDatabase(t *testing.T) {
	want := []server.WarmupTarget{server.WarmupTargetIPDatabase}
	if got := connectWarmupTargets(); !slices.Equal(got, want) {
		t.Fatalf("connect warmup targets = %v, want %v", got, want)
	}
}

func TestRunRejectsInvalidInputsBeforeEnvironmentAccess(t *testing.T) {
	if err := Run(nil, RunOptions{Port: 1}); err == nil {
		t.Fatal("nil context was accepted")
	}
	if err := Run(context.Background(), RunOptions{Port: 0}); err == nil {
		t.Fatal("zero port was accepted")
	}
	if err := Run(context.Background(), RunOptions{Port: 65_536}); err == nil {
		t.Fatal("overflow port was accepted")
	}
	if err := Run(context.Background(), RunOptions{Port: 1, TLSDefaultHostName: " 127.0.1.1"}); err == nil {
		t.Fatal("whitespace-padded TLS fallback hostname was accepted")
	}
	if err := Run(context.Background(), RunOptions{Port: 1, TLSDefaultHostName: "127.0.1.1/path"}); err == nil {
		t.Fatal("path-shaped TLS fallback hostname was accepted")
	}
	if err := Run(context.Background(), RunOptions{Port: 1, DirectH3LoopbackMode: true}); err == nil {
		t.Fatal("direct H3 mode without a TLS fallback hostname was accepted")
	}
	if err := Run(context.Background(), RunOptions{Port: 1, TLSDefaultHostName: "192.0.2.1", DirectH3LoopbackMode: true}); err == nil {
		t.Fatal("direct H3 mode with a non-loopback TLS fallback hostname was accepted")
	}
}

func TestRunRejectedConnectPreservesStatusWithoutPublishingMetrics(t *testing.T) {
	for key, value := range map[string]string{
		"WARP_ENV": "test", "WARP_VERSION": "2026.9.4+1037600680",
		"WARP_HOST": "synthetic-host", "WARP_SERVICE": "connect", "WARP_BLOCK": "g1",
		"WARP_HOST_IPV4": "127.0.0.1", "WARP_HOST_IPV6": "", "WARP_PORTS": "8080:8080",
	} {
		t.Setenv(key, value)
	}
	t.Cleanup(router.SetWarpStatusReady)
	readinessErr := errors.New("database migration head 627 is below binary-required head 630")
	checks, starts, flushes, serves := 0, 0, 0, 0
	err := runWithDependencies(context.Background(), RunOptions{Port: 8080},
		func(context.Context) error {
			checks++
			router.SetWarpStatusNotReady(readinessErr)
			return readinessErr
		},
		func(context.Context) func() {
			starts++
			return func() { flushes++ }
		},
		func(_ context.Context, _ string, handler http.Handler, _ bool, _ server.HttpServerOptions) error {
			serves++
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
			var status router.WarpStatusResult
			if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
				t.Fatalf("decode rejected candidate status: %v", err)
			}
			if response.Code != http.StatusOK || status.Status != "error not ready: "+readinessErr.Error() {
				t.Fatalf("rejected candidate lost its readiness failure: code=%d status=%q", response.Code, status.Status)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if checks != 1 || serves != 1 || starts != 0 || flushes != 0 {
		t.Fatalf("checks/serves/metrics starts/flushes = %d/%d/%d/%d, want 1/1/0/0", checks, serves, starts, flushes)
	}
}

// Run starts no timer census with the default settings (CPUOPT20). The census
// sampled every connect process's timer changes from CPUOPT7 on, 3.9M a second
// over the fleet on 12-14, after its question was answered.
func TestRunLeavesTheTimerCensusOff(t *testing.T) {
	for key, value := range map[string]string{
		"WARP_ENV": "test", "WARP_VERSION": "2026.9.4+1037600680",
		"WARP_HOST": "synthetic-host", "WARP_SERVICE": "connect", "WARP_BLOCK": "g1",
		"WARP_HOST_IPV4": "127.0.0.1", "WARP_HOST_IPV6": "", "WARP_PORTS": "8080:8080",
	} {
		t.Setenv(key, value)
	}
	t.Cleanup(router.SetWarpStatusReady)
	readinessErr := errors.New("database migration head 627 is below binary-required head 630")
	served := false
	running := false
	err := runWithDependencies(context.Background(), RunOptions{Port: 8080},
		func(context.Context) error {
			router.SetWarpStatusNotReady(readinessErr)
			return readinessErr
		},
		func(context.Context) func() {
			return func() {}
		},
		func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
			served = true
			running = server.Testing_TimerCensusCounts() != nil
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !served {
		t.Fatal("Run did not serve")
	}
	if running {
		t.Fatal("connect served with a timer census running")
	}
}

// The listener also serves ordinary /status HTTP requests, whose idle lifetime
// exceeds the kernel keepalive backstop and has no transport heartbeat.
func TestRunKeepsTcpKeepAliveOnSharedListener(t *testing.T) {
	for key, value := range map[string]string{
		"WARP_ENV": "test", "WARP_VERSION": "2026.9.4+1037600680",
		"WARP_HOST": "synthetic-host", "WARP_SERVICE": "connect", "WARP_BLOCK": "g1",
		"WARP_HOST_IPV4": "127.0.0.1", "WARP_HOST_IPV6": "", "WARP_PORTS": "8080:8080",
	} {
		t.Setenv(key, value)
	}
	t.Cleanup(router.SetWarpStatusReady)
	readinessErr := errors.New("database migration head 627 is below binary-required head 630")
	var served []server.HttpServerOptions
	err := runWithDependencies(context.Background(), RunOptions{Port: 8080},
		func(context.Context) error {
			router.SetWarpStatusNotReady(readinessErr)
			return readinessErr
		},
		func(context.Context) func() {
			return func() {}
		},
		func(_ context.Context, _ string, _ http.Handler, _ bool, httpServerOptions server.HttpServerOptions) error {
			served = append(served, httpServerOptions)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(served) != 1 || served[0].DisableTcpKeepAlive {
		t.Fatalf("connect served with %+v, want TCP keepalive enabled", served)
	}
}

func TestRunSettingsUseExplicitTLSDefaultHostWithoutEnablingSelfSign(t *testing.T) {
	settings := exchangeSettingsForRun(RunOptions{Port: 443, TLSDefaultHostName: "127.0.1.1"})
	transportTLS := settings.ConnectHandlerSettings.TransportTlsSettings
	if transportTLS == nil || transportTLS.DefaultHostName != "127.0.1.1" || transportTLS.EnableSelfSign {
		t.Fatalf("transport TLS settings = %+v", transportTLS)
	}
	ordinary := exchangeSettingsForRun(RunOptions{Port: 443})
	if ordinary.ConnectHandlerSettings.TransportTlsSettings.DefaultHostName != "" {
		t.Fatalf("ordinary production TLS fallback = %q", ordinary.ConnectHandlerSettings.TransportTlsSettings.DefaultHostName)
	}
	if !ordinary.ConnectHandlerSettings.EnableProxyProtocol {
		t.Fatal("ordinary production ingress lost Proxy Protocol")
	}
}

// The real simulator reaches each operator's UDP sockets without an nginx
// hop. This is the exact setting boundary that previously discarded every
// direct QUIC Initial while the HTTP status endpoint remained healthy.
func TestRunSettingsDirectH3LoopbackBypassesProxyProtocol(t *testing.T) {
	settings := exchangeSettingsForRun(RunOptions{
		Port:                 443,
		TLSDefaultHostName:   "127.0.1.1",
		DirectH3LoopbackMode: true,
	})
	if settings.ConnectHandlerSettings.EnableProxyProtocol {
		t.Fatal("direct H3 loopback ingress still requires a Proxy Protocol header")
	}
	if settings.ConnectHandlerSettings.TransportTlsSettings.DefaultHostName != "127.0.1.1" {
		t.Fatalf("direct H3 TLS fallback = %q", settings.ConnectHandlerSettings.TransportTlsSettings.DefaultHostName)
	}
}

// Reproduces the production router boundary that used to replace the
// simulator's customized handler settings with a fresh default snapshot.
func TestRunRouterRetainsDirectH3LoopbackSettings(t *testing.T) {
	settings := exchangeSettingsForRun(RunOptions{
		Port:                 443,
		TLSDefaultHostName:   "127.0.1.1",
		DirectH3LoopbackMode: true,
	})
	exchange := &Exchange{settings: settings}
	handlerSettings := connectHandlerSettingsFromExchange(exchange)
	if handlerSettings != &settings.ConnectHandlerSettings {
		t.Fatal("router did not retain the exchange's exact handler settings snapshot")
	}
	if handlerSettings.EnableProxyProtocol {
		t.Fatal("router restored Proxy Protocol on direct loopback ingress")
	}
	if handlerSettings.TransportTlsSettings.DefaultHostName != "127.0.1.1" {
		t.Fatalf("router TLS fallback = %q", handlerSettings.TransportTlsSettings.DefaultHostName)
	}
}

// Exercises the exact exchange-to-router settings handoff through a real QUIC
// Initial. Before the fix this handoff installed the Proxy Protocol wrapper,
// so the listener consumed the datagram without ever reaching TLS.
func TestRunRouterDirectH3LoopbackCompletesHandshake(t *testing.T) {
	settings := exchangeSettingsForRun(RunOptions{
		Port:                 443,
		TLSDefaultHostName:   "127.0.0.1",
		DirectH3LoopbackMode: true,
	})
	settings.ConnectHandlerSettings.TransportTlsSettings.EnableSelfSign = true
	exchange := &Exchange{settings: settings}
	handlerSettings := connectHandlerSettingsFromExchange(exchange)
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	key := connectListenerKey{transport: connectListenerTransportH3, port: 0}
	ctx, cancel := context.WithCancel(context.Background())
	listenerUp := make(chan struct{})
	var listenerUpOnce sync.Once
	handler := &ConnectHandler{
		ctx:          ctx,
		settings:     handlerSettings,
		transportTls: server.NewTransportTls(map[string]bool{}, handlerSettings.TransportTlsSettings),
		listenerStates: map[connectListenerKey]bool{
			key: false,
		},
		listenerStateObserver: func(observedKey connectListenerKey, up bool) {
			if observedKey == key && up {
				listenerUpOnce.Do(func() { close(listenerUp) })
			}
		},
	}
	listenerExit := make(chan error, 1)
	go func() {
		listenerExit <- handler.listenH3(key, packetConn)
	}()
	select {
	case <-listenerUp:
	case err := <-listenerExit:
		cancel()
		t.Fatalf("H3 listener exited before readiness: %v", err)
	}

	const dialTimeout = 5 * time.Second
	dialCtx, dialCancel := context.WithTimeout(context.Background(), dialTimeout)
	// The listener accepts early, possibly before the server's handshake flight
	// is sent, and serving a connection begins with Connect admission. This
	// process has no vault or Redis, so admission refuses at once and its close
	// can overtake the flight (APPLICATION_ERROR). The admission lock keeps the
	// accepted connection unserved until the dial returns.
	handler.activeLock.Lock()
	connection, err := dialLoopbackQuic(
		dialCtx,
		packetConn.LocalAddr().String(),
		&tls.Config{
			InsecureSkipVerify: true, // deterministic self-signed test identity
			MinVersion:         tls.VersionTLS13,
			ServerName:         "127.0.0.1",
		},
		&quic.Config{
			// Keep the context above as the single dial deadline. A shorter
			// QUIC idle timer makes on-demand test certificate generation and
			// race-instrumented scheduling fail before that declared budget.
			HandshakeIdleTimeout: dialTimeout,
		},
	)
	handler.activeLock.Unlock()
	dialCancel()
	if err != nil {
		cancel()
		<-listenerExit
		t.Fatalf("direct H3 handshake: %v", err)
	}
	if err := connection.CloseWithError(0, "test complete"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-listenerExit; err == nil {
		t.Fatal("canceled H3 listener returned no error")
	}
}

// The explicit mode cannot be combined with an externally reachable listener;
// production's ordinary Proxy Protocol path remains valid on that address.
func TestRunDirectH3LoopbackModeRejectsNonLoopbackListener(t *testing.T) {
	options := RunOptions{Port: 443, TLSDefaultHostName: "127.0.1.1", DirectH3LoopbackMode: true}
	if err := validateRunListenIPv4(options, "192.0.2.1"); err == nil {
		t.Fatal("direct H3 loopback mode accepted an external listener")
	}
	if err := validateRunListenIPv4(options, "127.0.1.1"); err != nil {
		t.Fatalf("direct H3 loopback listener: %v", err)
	}
	options.DirectH3LoopbackMode = false
	if err := validateRunListenIPv4(options, "192.0.2.1"); err != nil {
		t.Fatalf("ordinary production listener: %v", err)
	}
}

// A ready block whose dnsedge cannot start does not start: /status reads not ready with why, no exchange is built
// and no metrics cohort published, so a deploy reverts (§12.6), and dnsedge was asked with the exchange's own
// handler settings.
func TestRunRefusesTheStartOfABlockWhoseDnsedgeCannotStart(t *testing.T) {
	for key, value := range map[string]string{
		"WARP_ENV": "test", "WARP_VERSION": "2026.9.4+1037600680",
		"WARP_HOST": "synthetic-host", "WARP_SERVICE": "connect", "WARP_BLOCK": "g1",
		"WARP_HOST_IPV4": "127.0.0.1", "WARP_HOST_IPV6": "", "WARP_PORTS": "8080:8080",
	} {
		t.Setenv(key, value)
	}
	t.Cleanup(router.SetWarpStatusReady)
	refused := errors.New("dnsedge: the served root ur.xyz. and WhoDis's tld ur.xyz. overlap")
	asked, starts, serves := 0, 0, 0
	err := runWithDnsEdge(context.Background(), RunOptions{Port: 8080},
		func(context.Context) error {
			router.SetWarpStatusReady()
			return nil
		},
		func(_ context.Context, handlerSettings *ConnectHandlerSettings) (*connectDnsEdge, error) {
			asked++
			if handlerSettings == nil || !slices.Equal(h3DnsListenerTlds(handlerSettings), h3DnsListenerTlds(DefaultConnectHandlerSettings())) || handlerSettings.DnsOtherHandler != nil {
				t.Errorf("dnsedge was asked with %+v", handlerSettings)
			}
			return nil, refused
		},
		func(context.Context) func() {
			starts++
			return func() {}
		},
		func(_ context.Context, _ string, handler http.Handler, _ bool, _ server.HttpServerOptions) error {
			serves++
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
			var status router.WarpStatusResult
			if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
				t.Fatalf("decode refused candidate status: %v", err)
			}
			if status.Status != "error not ready: "+refused.Error() {
				t.Errorf("a refused dnsedge left status %q", status.Status)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if asked != 1 || serves != 1 || starts != 0 {
		t.Fatalf("dnsedge asked/serves/metrics starts = %d/%d/%d, want 1/1/0", asked, serves, starts)
	}
}

// With sidecar.yml's dnsedge switch off, nothing of dnsedge is built and the dns listeners' handler stays nil,
// as before owner decision 808; the default settings carry none either.
func TestRunBuildsNoDnsedgeWithTheSwitchOff(t *testing.T) {
	defer server.Testing_PushSidecarConfig("sidecar:\n  push: {enabled: false}\n")()
	settings := exchangeSettingsForRun(RunOptions{Port: 443})
	dnsEdge, err := startConnectDnsEdge(t.Context(), &settings.ConnectHandlerSettings)
	if err != nil || dnsEdge != nil {
		t.Fatalf("with the switch off: %v %v", dnsEdge, err)
	}
	if settings.ConnectHandlerSettings.DnsOtherHandler != nil || DefaultConnectHandlerSettings().DnsOtherHandler != nil {
		t.Error("a dns handler with the switch off")
	}
	// main's listener tlds (connectlib.DefaultDnsListenerTlds): the legacy tld and whodis's
	if tlds := h3DnsListenerTlds(&settings.ConnectHandlerSettings); !slices.Equal(tlds, []string{connectlib.LegacyDnsTld, connectlib.WhodisDnsTld}) {
		t.Errorf("WhoDis's tlds %v", tlds)
	}
}

// With the switch on and no dns.yml, dnsedge refuses the start rather than run the block without the zone.
func TestRunRefusesDnsedgeWithTheSwitchOnAndNoDnsYml(t *testing.T) {
	defer server.Testing_PushSidecarConfig("sidecar:\n  dnsedge: {enabled: true}\n")()
	defer server.Config.PushSimpleResource("dns.yml", []byte("roots: [zone.example]\nno_such_key: 1\n"))()
	settings := exchangeSettingsForRun(RunOptions{Port: 443})
	dnsEdge, err := startConnectDnsEdge(t.Context(), &settings.ConnectHandlerSettings)
	if err == nil || dnsEdge != nil {
		t.Fatalf("with a refused dns.yml: %v %v", dnsEdge, err)
	}
}
