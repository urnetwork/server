package proxy

// SOCKS and WireGuard are Pro features, and pro.yml enforces them (config
// 66239cd, 2026-12-03). The harness tests that use them give their network Pro
// (proxyTestHarness.givePro). This test pins that a network without Pro is
// still refused both, through the real listeners and the real plan lookup.

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// One SOCKS5 sign-in with the proxy's signed credentials, by the username and
// password method (RFC 1928, RFC 1929). Returns the listener's status for the
// credentials, 0 when it accepts them.
func proxyTestSocksSignIn(t testing.TB, h *proxyTestHarness) byte {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", h.socksPort), 10*time.Second)
	if err != nil {
		t.Fatalf("socks dial: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	// version 5, offering one method: username and password
	if _, err := conn.Write([]byte{5, 1, 2}); err != nil {
		t.Fatalf("socks greeting: %v", err)
	}
	method := make([]byte, 2)
	if _, err := io.ReadFull(conn, method); err != nil || method[0] != 5 || method[1] != 2 {
		t.Fatalf("socks method %v, err %v", method, err)
	}
	username, password := []byte(h.signedProxyId), []byte("x")
	request := append([]byte{1, byte(len(username))}, username...)
	request = append(request, byte(len(password)))
	request = append(request, password...)
	if _, err := conn.Write(request); err != nil {
		t.Fatalf("socks sign-in: %v", err)
	}
	status := make([]byte, 2)
	if _, err := io.ReadFull(conn, status); err != nil || status[0] != 1 {
		t.Fatalf("socks sign-in status %v, err %v", status, err)
	}
	return status[1]
}

// A network without Pro is refused SOCKS and WireGuard while pro.yml enforces
// its features: the SOCKS listener refuses its proxy's signed credentials, and
// the WireGuard server does not register its proxy client. Given Pro, the way
// givePro gives it, the same proxy signs in and its client is registered.
func TestProxyRefusesSocksAndWireguardToANetworkWithoutPro(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		testProOnlyProxyPlans(t, true)
		opts := defaultProxyTestOptions()
		opts.controlPlaneOnly = true
		h := setupProxyTestWithOptions(t, opts)
		defer h.close(t)

		if model.IsProNetwork(h.ctx, h.pdNetworkId) {
			t.Fatal("the harness network has Pro before givePro")
		}
		if status := proxyTestSocksSignIn(t, h); status == 0 {
			t.Fatal("a network without Pro signed in to SOCKS")
		}
		if count := h.wg.wgProxy.ClientCount(); count != 0 {
			t.Fatalf("a network without Pro has %d WireGuard clients, want 0", count)
		}

		h.givePro(t)
		if status := proxyTestSocksSignIn(t, h); status != 0 {
			t.Fatalf("a network with Pro was refused SOCKS, status %d", status)
		}
		if count := h.wg.wgProxy.ClientCount(); count != 1 {
			t.Fatalf("a network with Pro has %d WireGuard clients, want its proxy client", count)
		}
	})
}
