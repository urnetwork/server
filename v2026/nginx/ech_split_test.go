package nginx

// The ECH split step (ech_split.go) on test keys: a test ECH front, a
// stand-in tlsedge and enclave, and a packet recorder on the path (sidecar
// DESIGN-MCP.md AGENT-11 and AGENT-12, on fakes). No production key, record
// or provider is touched.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mailgun/proxyproto"

	"github.com/urnetwork/connect/v2026"
)

const echSplitTestPublicName = "mcp.bringyour.com"
const echSplitTestInnerName = "mcp.netx.ur.network"

type echSplitTestCa struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	pool        *x509.CertPool
}

func newEchSplitTestCa(t *testing.T) *echSplitTestCa {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ech split test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return &echSplitTestCa{certificate: certificate, key: key, pool: pool}
}

func (self *echSplitTestCa) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.certificate, &key.PublicKey, self.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// One test key of kemId and configId under the test public name.
func echSplitTestKey(t *testing.T, kemId uint16, configId uint8, retry bool) *EchKey {
	t.Helper()
	configBytes, privateKey, err := connect.GenerateEchKeyWithKem(kemId, configId, echSplitTestPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	config, err := connect.ParseEchConfig(configBytes)
	if err != nil {
		t.Fatal(err)
	}
	return &EchKey{Config: config, PrivateKey: privateKey, Created: time.Now(), Retry: retry}
}

func echSplitTestKeySet(t *testing.T, keys ...*EchKey) *EchSplitKeySet {
	t.Helper()
	keySet, err := NewEchSplitKeySet(&EchKeyFileContents{
		PublicNames: []string{echSplitTestPublicName},
		Keys:        keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	return keySet
}

// What the stand-in tlsedge and enclave saw.
type echSplitTestBackendRecord struct {
	lock            sync.Mutex
	connections     int
	proxyTlvs       []map[byte][]byte
	serverNames     []string
	echAccepted     []bool
	requestPaths    []string
	proxySources    []string
	proxyFamilies   []string
	handshakeErrors []string
}

// A stand-in tlsedge that reads the PROXY v2 header, then a stand-in
// enclave: a Go TLS server for the inner name with no ECH keys, which ends
// TLS on an inner hello and serves one HTTP answer.
func startEchSplitTestEnclave(t *testing.T, ca *echSplitTestCa, curvePreferences []tls.CurveID) (string, *echSplitTestBackendRecord) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	record := &echSplitTestBackendRecord{}
	config := &tls.Config{
		Certificates:     []tls.Certificate{ca.leaf(t, echSplitTestInnerName)},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: curvePreferences,
		NextProtos:       []string{"http/1.1"},
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				header, err := proxyproto.ReadHeader(reader)
				if err != nil {
					return
				}
				tlvs, _ := header.ParseTLVs()
				record.lock.Lock()
				record.connections += 1
				record.proxyTlvs = append(record.proxyTlvs, tlvs)
				if header.Source != nil {
					record.proxySources = append(record.proxySources, header.Source.String())
				}
				record.lock.Unlock()
				tlsConn := tls.Server(&echSplitTestBufferedConn{Conn: conn, reader: reader}, config)
				if err := tlsConn.Handshake(); err != nil {
					record.lock.Lock()
					record.handshakeErrors = append(record.handshakeErrors, err.Error())
					record.lock.Unlock()
					return
				}
				state := tlsConn.ConnectionState()
				record.lock.Lock()
				record.serverNames = append(record.serverNames, state.ServerName)
				record.echAccepted = append(record.echAccepted, state.ECHAccepted)
				record.lock.Unlock()
				request, err := http.ReadRequest(bufio.NewReader(tlsConn))
				if err != nil {
					return
				}
				record.lock.Lock()
				record.requestPaths = append(record.requestPaths, request.URL.Path)
				record.lock.Unlock()
				io.WriteString(tlsConn, "HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nenclave")
			}()
		}
	}()
	return listener.Addr().String(), record
}

type echSplitTestBufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (self *echSplitTestBufferedConn) Read(p []byte) (int, error) {
	return self.reader.Read(p)
}

// The test route: mcp.<label>.ur.network names are enclave endpoints, and
// every one goes to the stand-in tlsedge.
type echSplitTestRoute struct {
	address string
	dials   int
	lock    sync.Mutex
	// makes the next EnclaveEndpoint fail by unwinding
	failNext atomic.Bool
}

func (self *echSplitTestRoute) EnclaveEndpoint(name string) bool {
	if self.failNext.CompareAndSwap(true, false) {
		panic("the test's failure")
	}
	return McpEnclaveNetworkLabel(name, []string{"ur.network"}) != ""
}

func (self *echSplitTestRoute) Dial(ctx context.Context, name string) (net.Conn, error) {
	self.lock.Lock()
	self.dials += 1
	self.lock.Unlock()
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", self.address)
}

// A packet recorder on the path: a TCP relay that keeps what the client
// sent.
type echSplitTestRecorder struct {
	lock    sync.Mutex
	upbound []byte
}

func (self *echSplitTestRecorder) bytes() []byte {
	self.lock.Lock()
	defer self.lock.Unlock()
	return slices.Clone(self.upbound)
}

func startEchSplitTestRecorder(t *testing.T, target string) (string, *echSplitTestRecorder) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	recorder := &echSplitTestRecorder{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				upstream, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				go io.Copy(conn, upstream)
				buffer := make([]byte, 4096)
				for {
					n, err := conn.Read(buffer)
					if 0 < n {
						recorder.lock.Lock()
						recorder.upbound = append(recorder.upbound, buffer[:n]...)
						recorder.lock.Unlock()
						upstream.Write(buffer[:n])
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String(), recorder
}

type echSplitTestFront struct {
	address  string
	results  []string
	kems     []string
	lock     sync.Mutex
	route    *echSplitTestRoute
	keySet   *EchSplitKeySet
	hostedOk int
}

func (self *echSplitTestFront) observed() ([]string, []string) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return slices.Clone(self.results), slices.Clone(self.kems)
}

// The test ECH front: the split listener ahead of a TLS server that serves
// the public name, the hosted MCP's stand-in, with the set's retry configs.
func startEchSplitTestFront(t *testing.T, ca *echSplitTestCa, keySet *EchSplitKeySet, enclaveAddress string) *echSplitTestFront {
	t.Helper()
	front := &echSplitTestFront{
		route:  &echSplitTestRoute{address: enclaveAddress},
		keySet: keySet,
	}
	splitter := NewEchSplitter(&EchSplitSettings{
		Keys:  keySet,
		Route: front.route,
	})
	if splitter == nil {
		t.Fatal("no splitter")
	}
	splitter.observer = func(result string, kem string) {
		front.lock.Lock()
		defer front.lock.Unlock()
		front.results = append(front.results, result)
		front.kems = append(front.kems, kem)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	splitListener := NewEchSplitListener(listener, splitter)
	t.Cleanup(func() { splitListener.Close() })
	tlsConfig := &tls.Config{
		Certificates:             []tls.Certificate{ca.leaf(t, echSplitTestPublicName)},
		MinVersion:               tls.VersionTLS12,
		EncryptedClientHelloKeys: keySet.retryClientHelloKeys(),
		NextProtos:               []string{"http/1.1"},
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			front.lock.Lock()
			front.hostedOk += 1
			front.lock.Unlock()
			io.WriteString(w, "hosted")
		}),
	}
	go server.Serve(tls.NewListener(splitListener, tlsConfig))
	t.Cleanup(func() { server.Close() })
	front.address = listener.Addr().String()
	return front
}

// One HTTPS GET over a client TLS connection, returning the body.
func echSplitTestGet(t *testing.T, conn *tls.Conn, host string) string {
	t.Helper()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, "GET /mcp HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n")
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func echSplitTestDial(address string, config *tls.Config) (*tls.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return tls.DialWithDialer(dialer, "tcp", address, config)
}

// AGENT-11 steps 1 and 2: the path sees only the public name, the split
// reads the inner name and forwards the rest unread, and TLS ends in the
// enclave, ECH accepted, under a certificate for the inner name.
func TestEchSplitForwardsTheInnerHelloUnread(t *testing.T) {
	ca := newEchSplitTestCa(t)
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	x25519 := echSplitTestKey(t, connect.EchKemX25519HkdfSha256, 9, true)
	keySet := echSplitTestKeySet(t, x25519, hybrid)
	enclaveAddress, enclave := startEchSplitTestEnclave(t, ca, nil)
	front := startEchSplitTestFront(t, ca, keySet, enclaveAddress)
	recorderAddress, recorder := startEchSplitTestRecorder(t, front.address)

	conn, err := echSplitTestDial(recorderAddress, &tls.Config{
		ServerName:                     echSplitTestInnerName,
		RootCAs:                        ca.pool,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: keySet.ConfigList(),
		NextProtos:                     []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if !state.ECHAccepted {
		t.Fatal("ECH was not accepted")
	}
	if err := state.PeerCertificates[0].VerifyHostname(echSplitTestInnerName); err != nil {
		t.Fatalf("the certificate is not the inner name's: %s", err)
	}
	if body := echSplitTestGet(t, conn, echSplitTestInnerName); body != "enclave" {
		t.Fatalf("body %q, want the enclave's", body)
	}

	upbound := recorder.bytes()
	if bytes.Contains(upbound, []byte("netx")) {
		t.Fatal("the inner name is visible on the path")
	}
	if !bytes.Contains(upbound, []byte(echSplitTestPublicName)) {
		t.Fatal("the public name is not on the path")
	}
	if bytes.Contains(upbound, []byte("GET /mcp")) {
		t.Fatal("the request is visible on the path")
	}
	results, kems := front.observed()
	if !slices.Equal(results, []string{EchSplitResultForwarded}) || !slices.Equal(kems, []string{EchSplitKemHybrid}) {
		t.Fatalf("results %v kems %v, want one hybrid forward", results, kems)
	}
	enclave.lock.Lock()
	defer enclave.lock.Unlock()
	// Go's server reports ECHAccepted only for a hello it opened itself; an
	// inner hello from the split is accepted with no keys, and the client's
	// ECHAccepted above is the acceptance confirmation it wrote
	if enclave.connections != 1 || !slices.Equal(enclave.serverNames, []string{echSplitTestInnerName}) {
		t.Fatalf("enclave saw %d connections, names %v", enclave.connections, enclave.serverNames)
	}
	if !slices.Equal(enclave.requestPaths, []string{"/mcp"}) {
		t.Fatalf("enclave requests %v", enclave.requestPaths)
	}
	if value := enclave.proxyTlvs[0][EchSplitProxyTlvType]; !bytes.Equal(value, []byte{1}) {
		t.Fatalf("the split TLV is %v", value)
	}
	if front.hostedOk != 0 {
		t.Fatal("the front served the split connection itself")
	}
}

// The advertised list offers the hybrid first and X25519 second, whatever
// the file's order (Q-AG-21), and an X25519-only client is split and
// counted under its kem.
func TestEchSplitOffersTheHybridFirstAndCountsX25519(t *testing.T) {
	ca := newEchSplitTestCa(t)
	x25519 := echSplitTestKey(t, connect.EchKemX25519HkdfSha256, 9, true)
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	keySet := echSplitTestKeySet(t, x25519, hybrid)
	configs, err := connect.ParseEchConfigList(keySet.ConfigList())
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 || configs[0].KemId != connect.EchKemMlkem768X25519 || configs[1].KemId != connect.EchKemX25519HkdfSha256 {
		t.Fatalf("the list is not hybrid then x25519")
	}

	enclaveAddress, _ := startEchSplitTestEnclave(t, ca, nil)
	front := startEchSplitTestFront(t, ca, keySet, enclaveAddress)
	x25519Only, err := connect.MarshalEchConfigList([][]byte{x25519.Config.Raw})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := echSplitTestDial(front.address, &tls.Config{
		ServerName:                     echSplitTestInnerName,
		RootCAs:                        ca.pool,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: x25519Only,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if !conn.ConnectionState().ECHAccepted {
		t.Fatal("ECH was not accepted")
	}
	if body := echSplitTestGet(t, conn, echSplitTestInnerName); body != "enclave" {
		t.Fatalf("body %q", body)
	}
	_, kems := front.observed()
	if !slices.Equal(kems, []string{EchSplitKemX25519}) {
		t.Fatalf("kems %v, want x25519", kems)
	}
}

// AGENT-11 step 3: a HelloRetryRequest completes through the front, the
// second hello opened with the first's HPKE context.
func TestEchSplitHelloRetryRequestCompletes(t *testing.T) {
	ca := newEchSplitTestCa(t)
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	keySet := echSplitTestKeySet(t, hybrid)
	// Go's client sends no P-256 share (since go1.27.5 its shares are the
	// hybrid and P-384), so an enclave that takes only P-256 forces a retry
	enclaveAddress, enclave := startEchSplitTestEnclave(t, ca, []tls.CurveID{tls.CurveP256})
	front := startEchSplitTestFront(t, ca, keySet, enclaveAddress)
	conn, err := echSplitTestDial(front.address, &tls.Config{
		ServerName:                     echSplitTestInnerName,
		RootCAs:                        ca.pool,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: keySet.ConfigList(),
	})
	if err != nil {
		enclave.lock.Lock()
		t.Fatalf("%s; the enclave saw %v", err, enclave.handshakeErrors)
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if !state.ECHAccepted || !state.HelloRetryRequest {
		t.Fatalf("ech accepted %v, hello retry %v; want both", state.ECHAccepted, state.HelloRetryRequest)
	}
	if body := echSplitTestGet(t, conn, echSplitTestInnerName); body != "enclave" {
		t.Fatalf("body %q", body)
	}
}

// AGENT-12 step 2: a hello the front can't open, an unknown config or none,
// is served as the public name itself, with the set's retry configs where
// ECH was offered.
func TestEchSplitUnopenedHelloIsThePublicNames(t *testing.T) {
	ca := newEchSplitTestCa(t)
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	keySet := echSplitTestKeySet(t, hybrid)
	enclaveAddress, enclave := startEchSplitTestEnclave(t, ca, nil)
	front := startEchSplitTestFront(t, ca, keySet, enclaveAddress)

	// no ECH: the hosted MCP
	conn, err := echSplitTestDial(front.address, &tls.Config{
		ServerName: echSplitTestPublicName,
		RootCAs:    ca.pool,
	})
	if err != nil {
		t.Fatal(err)
	}
	if body := echSplitTestGet(t, conn, echSplitTestPublicName); body != "hosted" {
		t.Fatalf("body %q, want the hosted MCP", body)
	}
	conn.Close()

	// a config the set doesn't hold: rejected with the set's retry configs
	stranger := echSplitTestKey(t, connect.EchKemMlkem768X25519, 200, true)
	strangerList, err := connect.MarshalEchConfigList([][]byte{stranger.Config.Raw})
	if err != nil {
		t.Fatal(err)
	}
	_, err = echSplitTestDial(front.address, &tls.Config{
		ServerName:                     echSplitTestInnerName,
		RootCAs:                        ca.pool,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: strangerList,
	})
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("err %v, want an ECH rejection", err)
	}
	if !bytes.Equal(rejection.RetryConfigList, keySet.ConfigList()) {
		t.Fatal("the retry configs are not the set's advertised list")
	}
	results, kems := front.observed()
	if !slices.Equal(results, []string{EchSplitResultNotOpened}) || !slices.Equal(kems, []string{EchSplitKemUnknown}) {
		t.Fatalf("results %v kems %v", results, kems)
	}
	enclave.lock.Lock()
	defer enclave.lock.Unlock()
	if enclave.connections != 0 {
		t.Fatal("an unopened hello reached the enclave")
	}
}

// AGENT-12 step 3: an inner name that is no enclave endpoint, a device's
// name hidden in an ECH hello, gets an alert and a close, never a session.
func TestEchSplitRefusesAnInnerNameThatIsNoEnclaveEndpoint(t *testing.T) {
	ca := newEchSplitTestCa(t)
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	keySet := echSplitTestKeySet(t, hybrid)
	enclaveAddress, enclave := startEchSplitTestEnclave(t, ca, nil)
	front := startEchSplitTestFront(t, ca, keySet, enclaveAddress)
	for _, name := range []string{"laptop.netx.ur.network", "mcp.a.b.ur.network", "mcp.netx.example.com"} {
		_, err := echSplitTestDial(front.address, &tls.Config{
			ServerName:                     name,
			RootCAs:                        ca.pool,
			MinVersion:                     tls.VersionTLS13,
			EncryptedClientHelloConfigList: keySet.ConfigList(),
		})
		if err == nil {
			t.Fatalf("%s: a session was made", name)
		}
	}
	results, _ := front.observed()
	if !slices.Equal(results, []string{EchSplitResultRefusedName, EchSplitResultRefusedName, EchSplitResultRefusedName}) {
		t.Fatalf("results %v", results)
	}
	front.route.lock.Lock()
	defer front.route.lock.Unlock()
	enclave.lock.Lock()
	defer enclave.lock.Unlock()
	if front.route.dials != 0 || enclave.connections != 0 {
		t.Fatal("a refused name was forwarded")
	}
}

// A failure while one connection's hello is read ends that connection, and the
// next one is served.
func TestEchSplitOneConnectionsFailureStaysItsOwn(t *testing.T) {
	ca := newEchSplitTestCa(t)
	keySet := echSplitTestKeySet(t, echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true))
	enclaveAddress, _ := startEchSplitTestEnclave(t, ca, nil)
	front := startEchSplitTestFront(t, ca, keySet, enclaveAddress)
	front.route.failNext.Store(true)
	config := &tls.Config{
		ServerName:                     echSplitTestInnerName,
		RootCAs:                        ca.pool,
		MinVersion:                     tls.VersionTLS13,
		EncryptedClientHelloConfigList: keySet.ConfigList(),
		NextProtos:                     []string{"http/1.1"},
	}
	if conn, err := echSplitTestDial(front.address, config); err == nil {
		conn.Close()
		t.Fatal("the failed connection made a session")
	}
	conn, err := echSplitTestDial(front.address, config)
	if err != nil {
		t.Fatalf("the next connection: %v", err)
	}
	defer conn.Close()
	if body := echSplitTestGet(t, conn, echSplitTestInnerName); body != "enclave" {
		t.Fatalf("body %q, want the enclave's", body)
	}
	results, _ := front.observed()
	if !slices.Equal(results, []string{EchSplitResultFailed, EchSplitResultForwarded}) {
		t.Fatalf("results %v, want one failed and one forwarded", results)
	}
}

// The upstream of one spliced connection, whose first read fails by unwinding.
type echSplitTestFailingUpstream struct {
	net.Conn
}

func (self *echSplitTestFailingUpstream) Read([]byte) (int, error) {
	panic("the test's failure")
}

// A failure in the copy back to the client ends both sides of the splice, while the
// client still waits for its answer.
func TestEchSplitCopyFailureClosesBothSides(t *testing.T) {
	client, conn := net.Pipe()
	defer client.Close()
	enclave, upstream := net.Pipe()
	defer enclave.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&EchSplitter{}).splice(conn, &echSplitTestFailingUpstream{Conn: upstream}, nil, nil)
	}()
	for name, side := range map[string]net.Conn{"client": client, "enclave": enclave} {
		side.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := side.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("the %s's side read %v, want its end", name, err)
		}
	}
	client.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the splice did not end")
	}
}

// Bytes that are no ClientHello pass to the listener's Accept as they came.
func TestEchSplitReplaysWhatIsNoHello(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	splitter := NewEchSplitter(&EchSplitSettings{
		Keys:  echSplitTestKeySet(t, hybrid),
		Route: &echSplitTestRoute{address: "127.0.0.1:1"},
	})
	splitListener := NewEchSplitListener(listener, splitter)
	defer splitListener.Close()
	go func() {
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			return
		}
		defer conn.Close()
		io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		time.Sleep(time.Second)
	}()
	conn, err := splitListener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "GET / HTTP/1.1\r\n" {
		t.Fatalf("read %q, %v", line, err)
	}
}

// The set's rules: at most one advertised key of each kem, the hybrid
// advertised whenever X25519 is, the hybrid and X25519 only.
func TestEchSplitKeySetRules(t *testing.T) {
	hybrid := echSplitTestKey(t, connect.EchKemMlkem768X25519, 7, true)
	hybrid2 := echSplitTestKey(t, connect.EchKemMlkem768X25519, 8, true)
	x25519 := echSplitTestKey(t, connect.EchKemX25519HkdfSha256, 9, true)
	accepted := echSplitTestKey(t, connect.EchKemMlkem768X25519, 10, false)
	cases := []struct {
		name string
		keys []*EchKey
		ok   bool
	}{
		{"hybrid and x25519", []*EchKey{hybrid, x25519}, true},
		{"hybrid alone", []*EchKey{hybrid}, true},
		{"x25519 without the hybrid", []*EchKey{x25519}, false},
		{"two hybrids advertised", []*EchKey{hybrid, hybrid2}, false},
		{"an accepted-only key in the overlap", []*EchKey{hybrid, x25519, accepted}, true},
		{"no keys", []*EchKey{}, true},
	}
	for _, c := range cases {
		_, err := NewEchSplitKeySet(&EchKeyFileContents{PublicNames: []string{echSplitTestPublicName}, Keys: c.keys})
		if (err == nil) != c.ok {
			t.Fatalf("%s: err %v", c.name, err)
		}
	}
	if NewEchSplitter(&EchSplitSettings{Route: &echSplitTestRoute{}}) != nil {
		t.Fatal("a splitter without keys: the gate is closed")
	}
	if NewEchSplitter(&EchSplitSettings{Keys: echSplitTestKeySet(t, hybrid)}) != nil {
		t.Fatal("a splitter without a route: the gate is closed")
	}
}

// The MCP enclave's name is mcp.<one label>.<root>.
func TestMcpEnclaveNetworkLabel(t *testing.T) {
	roots := []string{"ur.network"}
	cases := map[string]string{
		"mcp.netx.ur.network":     "netx",
		"mcp.a-b.ur.network":      "a-b",
		"mcp.ur.network":          "",
		"mcp.a.b.ur.network":      "",
		"x.netx.ur.network":       "",
		"mcp.-a.ur.network":       "",
		"mcp.netx.ur.network.com": "",
		"mcp.NETX.ur.network":     "",
	}
	for name, want := range cases {
		if got := McpEnclaveNetworkLabel(name, roots); got != want {
			t.Fatalf("%s: %q, want %q", name, got, want)
		}
	}
}
