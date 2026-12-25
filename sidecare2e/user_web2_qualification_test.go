//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/tlsedgeservice"
)

type userWeb2Qualification struct {
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

func readUserWeb2Qualification(t testing.TB) *userWeb2Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv("SIDECAR_E2E_SEED")
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("WEB-2 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userWeb2Qualification{seed: seed, chaos: chaos == "1"}
}

func (qualification *userWeb2Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	if !qualification.completed || qualification.faults != wantFaults {
		t.Fatalf("WEB-2 completed=%t and verified %d extra faults (want %d)",
			qualification.completed, qualification.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"WEB-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(qualification.seed, 10), qualification.chaos, qualification.faults)
}

func startUserWeb2RoomOrigin(t testing.TB, address string, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatalf("bind Dana's private room target: %v", err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	return server
}

func userWeb2RoomSession(t testing.TB, browser *http.Client, room string) string {
	t.Helper()
	endpoint, err := url.Parse(room)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range browser.Jar.Cookies(endpoint) {
		if cookie.Name == "__Host-ur-session" && cookie.Value != "" {
			return cookie.Value
		}
	}
	t.Fatal("Cleo's existing browser must have its ordinary Team room session")
	return ""
}

// Establish the edge connection while the room is still serving. The probe uses
// the authorized browser's existing cookie jar after closing the room target.
func witnessUserWeb2RoomOutage(t testing.TB, ctx context.Context, timeout time.Duration,
	transport *http.Transport, browser *http.Client, room string, target *httptest.Server) {
	t.Helper()
	visitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint, err := url.Parse(room)
	if err != nil {
		t.Fatal(err)
	}
	roomAddress := net.JoinHostPort(endpoint.Hostname(), "443")
	conn, err := transport.DialTLSContext(visitCtx, "tcp", roomAddress)
	if err != nil {
		t.Fatalf("open a separate verified room connection before stopping its target: %v", err)
	}
	defer conn.Close()
	var opened atomic.Bool
	probeTransport := &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext: func(_ context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" || address != roomAddress || !opened.CompareAndSwap(false, true) {
				return nil, errors.New("the outage probe can only use its established room connection once")
			}
			return conn, nil
		},
	}
	defer probeTransport.CloseIdleConnections()
	probeBrowser := &http.Client{Jar: browser.Jar, Transport: probeTransport, CheckRedirect: browser.CheckRedirect}
	address := target.Listener.Addr().String()
	target.Close()
	var dialer net.Dialer
	local, err := dialer.DialContext(visitCtx, "tcp4", address)
	if local != nil {
		local.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("the stopped private room target did not refuse a fresh TCP connection: %v", err)
	}
	response, err := userWebNavigate(visitCtx, probeBrowser, room+"/admin", "none")
	if err != nil {
		t.Fatalf("read the room over its verified edge connection during the outage: %v", err)
	}
	defer response.Body.Close()
	want := http.StatusText(http.StatusBadGateway) + "\n"
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(len(want)+1)))
	if err != nil || response.StatusCode != http.StatusBadGateway || response.Header.Get("Cache-Control") != "no-store" || string(body) != want {
		t.Fatalf("the room target outage did not return the edge's generic 502 without private bytes: HTTP %d (%v)", response.StatusCode, err)
	}
}

func waitUserWeb2RoomServing(t testing.TB, ctx context.Context, transport *http.Transport, roomName string) {
	t.Helper()
	// The failed target dial can make the existing publisher's lease unavailable until its next actual target probe, and
	// the edge refuses the name to a hello of the same ALPN set for the negative cache's time after one that found no
	// serving listener (DESIGN.md §13.5). Wait with fresh TLS handshakes as long as the two and one registration take.
	front := sidecar.DefaultTlsFrontSettings()
	bound := front.TargetProbeMinInterval + front.TargetProbeInterval + tlsedgeservice.DefaultTlsEdgeSettings().NegativeCacheTtl +
		sidecar.DefaultSidecarSocketSettings().RequestTimeout
	readyCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	startTime := time.Now()
	if err := s5Wait(readyCtx, func() error {
		conn, err := transport.DialTLSContext(readyCtx, "tcp", net.JoinHostPort(roomName, "443"))
		if err == nil {
			conn.Close()
		}
		return err
	}); err != nil {
		t.Fatalf("the room's native publisher did not serve fresh TLS after its target reopened: %v", err)
	}
	t.Logf("The room served a new visitor %s after its app came back, of the %s that the settings allow.", time.Since(startTime).Round(time.Millisecond), bound)
}
