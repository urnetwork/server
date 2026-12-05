//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"
)

type userWeb1Qualification struct {
	leg       string
	variant   string
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

func newUserWeb1Qualification(t testing.TB) *userWeb1Qualification {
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
		t.Fatal("WEB-1 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userWeb1Qualification{leg: leg, variant: variant, seed: seed, chaos: chaos == "1"}
}

func (qualification *userWeb1Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	if !qualification.completed || qualification.faults != wantFaults {
		t.Fatalf("WEB-1 finished=%t and verified %d extra faults (want %d)",
			qualification.completed, qualification.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"WEB-1","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		qualification.leg, qualification.variant, strconv.FormatUint(qualification.seed, 10), qualification.chaos, qualification.faults)
}

func userWeb1ProxyHandler(t testing.TB, origin string) http.Handler {
	t.Helper()
	target, err := url.Parse(origin)
	if err != nil || target.Scheme != "http" || !net.ParseIP(target.Hostname()).IsLoopback() {
		t.Fatal("the WEB-1 target proxy requires the private loopback origin")
	}
	return &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Host = request.In.Host
		},
		Transport: &http.Transport{DisableKeepAlives: true},
	}
}

func startUserWeb1Proxy(t testing.TB, address string, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatalf("bind the WEB-1 target proxy: %v", err)
	}
	proxy := &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: handler},
	}
	proxy.Start()
	return proxy
}

// Use a separate connection with the expected publisher leaf. Establish TLS
// before stopping the target so the edge has already selected this listener
// when the front's target probe updates its availability.
func checkUserWeb1ProxyOutage(t testing.TB, ctx context.Context, visitTimeout time.Duration,
	transport *http.Transport, serverName, path string, proxy *httptest.Server) {
	t.Helper()
	visitCtx, cancel := context.WithTimeout(ctx, visitTimeout)
	defer cancel()
	conn, err := transport.DialTLSContext(visitCtx, "tcp", net.JoinHostPort(serverName, "443"))
	if err != nil {
		t.Fatalf("connect a separate visitor to the public publish before the proxy cut: %v", err)
	}
	defer conn.Close()
	request, err := http.NewRequestWithContext(visitCtx, http.MethodGet, "https://"+serverName+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Close = true
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Dest", "document")
	request.Header.Set("Sec-Fetch-Site", "none")
	proxy.Close()
	if err := request.Write(conn); err != nil {
		t.Fatalf("request the public guide during the proxy outage: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), request)
	if err != nil {
		t.Fatalf("read the publisher's response during the proxy outage: %v", err)
	}
	defer response.Body.Close()
	want := http.StatusText(http.StatusBadGateway) + "\n"
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(len(want)+1)))
	if err != nil || response.StatusCode != http.StatusBadGateway || response.Header.Get("Cache-Control") != "no-store" || string(body) != want {
		t.Fatalf("the stopped target proxy did not yield the publisher's generic 502: status %d (%v)", response.StatusCode, err)
	}
	t.Log("A separate HTTPS visitor observed a generic 502 with no guide bytes while the public target proxy was stopped.")
}
