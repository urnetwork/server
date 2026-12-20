package nginx

// The on-demand start at mcp.<net>.<root> (ech_split_bootstrap.go), on test
// keys and a fake bootstrap: a first request with no enclave gets 402, a
// payment starts it, and the next connection goes to the enclave. No
// payment, provider or production key is touched.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

type fakeMcpEnclaveBootstrap struct {
	lock     sync.Mutex
	running  bool
	starting bool
	payments []string
	// what reached the bootstrap of a request: its payment header only
	calls []string
}

func (self *fakeMcpEnclaveBootstrap) Running(ctx context.Context, label string) (bool, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.running, nil
}

func (self *fakeMcpEnclaveBootstrap) Status(ctx context.Context, label string) (*McpBootstrapStatus, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if self.starting {
		return &McpBootstrapStatus{State: McpBootstrapStateStarting, RetryAfter: 5 * time.Second}, nil
	}
	return &McpBootstrapStatus{State: McpBootstrapStateNone}, nil
}

func (self *fakeMcpEnclaveBootstrap) PaymentRequired(ctx context.Context, label string) ([]byte, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.calls = append(self.calls, "terms "+label)
	return []byte(`{"x402Version":2,"accepts":[{"scheme":"exact","resource":"team_1month"}]}`), nil
}

func (self *fakeMcpEnclaveBootstrap) Pay(ctx context.Context, label string, payment string) (*McpBootstrapStatus, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.calls = append(self.calls, "pay "+label)
	if payment != "signed-test-payment" {
		return nil, io.ErrUnexpectedEOF
	}
	self.payments = append(self.payments, payment)
	self.starting = true
	return &McpBootstrapStatus{State: McpBootstrapStateStarting, RetryAfter: 5 * time.Second}, nil
}

func (self *fakeMcpEnclaveBootstrap) started() {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.starting = false
	self.running = true
}

// One request over an ECH connection to the inner name; the status, the
// body and the certificate the connection ended under.
func echBootstrapTestRequest(t *testing.T, address string, ca *echSplitTestCa, configList []byte, method string, headers map[string]string, body string) (int, string, http.Header, *tls.ConnectionState) {
	t.Helper()
	conn, err := echSplitTestDial(address, &tls.Config{
		ServerName:                     echSplitTestInnerName,
		RootCAs:                        ca.pool,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: configList,
		NextProtos:                     []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	state := conn.ConnectionState()
	request, _ := http.NewRequest(method, "https://"+echSplitTestInnerName+"/mcp", strings.NewReader(body))
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	request.Close = true
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) { return conn, nil },
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(responseBody), response.Header, &state
}

func TestMcpEnclaveStartsOnDemandByX402AtItsOwnName(t *testing.T) {
	ca := newEchSplitTestCa(t)
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	keySet := echSplitTestKeySet(t, hybrid)
	enclaveAddress, enclave := startEchSplitTestEnclave(t, ca, nil)

	bootstrap := &fakeMcpEnclaveBootstrap{}
	issued := 0
	bootstrapPair := ca.leaf(t, echSplitTestInnerName)
	certificates := NewMcpBootstrapCertificateCache(func(ctx context.Context, name string) (*tls.Certificate, error) {
		issued += 1
		return &bootstrapPair, nil
	}, time.Now, 1024)
	route := NewEchSplitTlsEdgeRoute(enclaveAddress, []string{"ur.network"}, nil).WithMcpBootstrap(bootstrap, certificates)
	splitter := NewEchSplitter(&EchSplitSettings{Keys: keySet, Route: route})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	splitListener := NewEchSplitListener(listener, splitter)
	defer splitListener.Close()
	go func() {
		for {
			conn, err := splitListener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	address := listener.Addr().String()
	mcpCall := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"evs_read","arguments":{"path":"secret.md"}}}`

	// 1. no enclave: the front answers 402 with the terms, under its own
	// certificate for the name, ECH accepted
	status, body, header, state := echBootstrapTestRequest(t, address, ca, keySet.ConfigList(), http.MethodPost, nil, mcpCall)
	if status != http.StatusPaymentRequired || !strings.Contains(body, "team_1month") {
		t.Fatalf("first request: %d %s", status, body)
	}
	if terms, err := base64.StdEncoding.DecodeString(header.Get("PAYMENT-REQUIRED")); err != nil || !bytes.Equal(terms, []byte(body)) {
		t.Fatal("the PAYMENT-REQUIRED header is not the terms")
	}
	if !state.ECHAccepted || state.PeerCertificates[0].VerifyHostname(echSplitTestInnerName) != nil {
		t.Fatalf("ech %v", state.ECHAccepted)
	}
	if !bytes.Equal(state.PeerCertificates[0].Raw, bootstrapPair.Certificate[0]) {
		t.Fatal("the first request did not end at the front's bootstrap certificate")
	}

	// a bad payment buys nothing and gets the terms again
	status, _, _, _ = echBootstrapTestRequest(t, address, ca, keySet.ConfigList(), http.MethodPost, map[string]string{"PAYMENT-SIGNATURE": "forged"}, mcpCall)
	if status != http.StatusPaymentRequired {
		t.Fatalf("a bad payment: %d", status)
	}

	// 2. the payment starts the enclave: 202 starting, then 503 starting
	status, body, header, _ = echBootstrapTestRequest(t, address, ca, keySet.ConfigList(), http.MethodPost, map[string]string{"PAYMENT-SIGNATURE": "signed-test-payment"}, mcpCall)
	if status != http.StatusAccepted || !strings.Contains(body, McpBootstrapStateStarting) || header.Get("Retry-After") != "5" {
		t.Fatalf("payment: %d %s %v", status, body, header)
	}
	status, body, header, _ = echBootstrapTestRequest(t, address, ca, keySet.ConfigList(), http.MethodPost, nil, mcpCall)
	if status != http.StatusServiceUnavailable || header.Get("Retry-After") != "5" {
		t.Fatalf("while starting: %d %s", status, body)
	}
	enclave.lock.Lock()
	if enclave.connections != 0 {
		t.Fatal("a connection reached the enclave before it ran")
	}
	enclave.lock.Unlock()

	// 3. once it runs, the next connection is forwarded, TLS ending in the
	// enclave under its own certificate
	bootstrap.started()
	status, body, _, state = echBootstrapTestRequest(t, address, ca, keySet.ConfigList(), http.MethodGet, nil, "")
	if status != http.StatusOK || body != "enclave" {
		t.Fatalf("after the start: %d %s", status, body)
	}
	if bytes.Equal(state.PeerCertificates[0].Raw, bootstrapPair.Certificate[0]) {
		t.Fatal("the enclave's connection ended under the bootstrap certificate")
	}
	enclave.lock.Lock()
	if enclave.connections != 1 {
		t.Fatalf("enclave connections %d", enclave.connections)
	}
	enclave.lock.Unlock()

	// the bootstrap saw payments and labels, never the MCP call
	bootstrap.lock.Lock()
	defer bootstrap.lock.Unlock()
	for _, call := range bootstrap.calls {
		if strings.Contains(call, "secret.md") || strings.Contains(call, "evs_read") {
			t.Fatal("the bootstrap read MCP work")
		}
	}
	if len(bootstrap.payments) != 1 || issued != 1 {
		t.Fatalf("payments %d, certificates issued %d", len(bootstrap.payments), issued)
	}
}

// The bootstrap certificates: issued once a name, renewed past two thirds
// of their lifetime, a failed renewal keeping the valid pair.
func TestMcpBootstrapCertificateCacheRenewsAtTwoThirds(t *testing.T) {
	ca := newEchSplitTestCa(t)
	pair := ca.leaf(t, echSplitTestInnerName)
	now := time.Now()
	issues := 0
	fail := false
	cache := NewMcpBootstrapCertificateCache(func(ctx context.Context, name string) (*tls.Certificate, error) {
		if fail {
			return nil, io.ErrUnexpectedEOF
		}
		issues += 1
		return &pair, nil
	}, func() time.Time { return now }, 2)
	if _, err := cache.Certificate(context.Background(), echSplitTestInnerName); err != nil || issues != 1 {
		t.Fatalf("first: %v, %d", err, issues)
	}
	cache.Certificate(context.Background(), echSplitTestInnerName)
	if issues != 1 {
		t.Fatal("a fresh pair was issued again")
	}
	// the test leaf lives two hours from an hour ago: two thirds is 20 minutes from now
	now = now.Add(30 * time.Minute)
	cache.Certificate(context.Background(), echSplitTestInnerName)
	if issues != 2 {
		t.Fatal("a pair past two thirds was not renewed")
	}
	fail = true
	now = now.Add(10 * time.Minute)
	if got, err := cache.Certificate(context.Background(), echSplitTestInnerName); err != nil || got == nil {
		t.Fatalf("a failed renewal dropped the valid pair: %v", err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := cache.Certificate(context.Background(), echSplitTestInnerName); err == nil {
		t.Fatal("a lapsed pair was served")
	}
}
