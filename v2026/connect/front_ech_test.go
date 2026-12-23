package connect

// Encrypted client hello (ECH) through connect's real front, started as a
// block starts it (newFrontServerFromEnv) from a vault that holds the edge's
// key file and its public name's certificate in the layout the owner's
// echctl writes: ech/ech.yml, and ech/<public name>.pem and .key beside it
// (nginx/ech.go, connect/ECH.md). Clients dial the front's public sockets:
//   - a client with the vault key's config has ECH accepted, over tcp and
//     quic, and the front serves the inner name: connect's in-process route
//     for a connect name, the api's upstream for an api name;
//   - a client with no ECH config is served as before, and an api response
//     carries the advertised config list, which is how the apps learn it;
//   - a client with a stale or unknown config is rejected under the public
//     name with the advertised configs as retry configs, and its retry with
//     them is accepted;
//   - a vault with no ech/ folder, or an empty one, starts the front as
//     before, with ECH off, as every edge is until the owner delivers keys;
//   - the keys are of the hybrid kem MLKEM768-X25519, as echctl generates
//     the edge's keys, and the switch from an X25519 key is a rotation: both
//     accepted, then the hybrid alone, advertised, with the X25519 config
//     retried onto it.
//
// The key file is written here in its documented format, so these tests
// pin the vault layout and format a front starts from, not only the parser.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/server/v2026/nginx"
)

// The synthetic public (outer) name of the fixture's keys. The route table
// does not serve it, as no real public name may be.
const testFrontEchPublicName = "ech-outer.public.example"

// The vault paths, below the vault home, of the key file and of the public
// name's pair beside it: the layout connect/ECH.md documents and echctl
// writes.
const (
	testFrontEchKeyFilePath = "ech/ech.yml"
	testFrontEchFolder      = "ech"
)

// One generated ECH key: its config, the public half, and its hpke private
// key.
type testFrontEchKey struct {
	config     []byte
	privateKey []byte
}

// A new key for the public name with config id configId, as echctl
// generates the edge's keys.
func newTestFrontEchKey(t testing.TB, configId uint8) *testFrontEchKey {
	t.Helper()
	config, privateKey, err := connect.GenerateEchKey(configId, testFrontEchPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	return &testFrontEchKey{
		config:     config,
		privateKey: privateKey,
	}
}

// A new key for the public name of kemId, with config id configId.
func newTestFrontEchKeyWithKem(t testing.TB, kemId uint16, configId uint8) *testFrontEchKey {
	t.Helper()
	config, privateKey, err := connect.GenerateEchKeyWithKem(kemId, configId, testFrontEchPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	return &testFrontEchKey{
		config:     config,
		privateKey: privateKey,
	}
}

// Fails unless key is of the hybrid kem MLKEM768-X25519 (0x647a), as the
// edge's keys are.
func assertTestFrontEchHybridKey(t testing.TB, key *testFrontEchKey) {
	t.Helper()
	config, err := connect.ParseEchConfig(key.config)
	if err != nil {
		t.Fatal(err)
	}
	if config.KemId != 0x647a || len(config.PublicKey) != 1216 {
		t.Fatalf("the key's kem is %#04x with a %d byte public key, want MLKEM768-X25519 (0x647a) with 1216 bytes", config.KemId, len(config.PublicKey))
	}
}

// The config list of keys, in order, as a client holds it.
func testFrontEchConfigList(t testing.TB, keys ...*testFrontEchKey) []byte {
	t.Helper()
	configs := [][]byte{}
	for _, key := range keys {
		configs = append(configs, key.config)
	}
	configList, err := connect.MarshalEchConfigList(configs)
	if err != nil {
		t.Fatal(err)
	}
	return configList
}

// ech.yml in its documented format: the public name, then each key with
// its created time and whether it is advertised (retry).
func testFrontEchKeyFile(keys []*testFrontEchKey, advertised []bool) []byte {
	var b strings.Builder
	b.WriteString("public_names:\n")
	b.WriteString("  - " + testFrontEchPublicName + "\n")
	b.WriteString("keys:\n")
	for i, key := range keys {
		b.WriteString("  - config: " + base64.StdEncoding.EncodeToString(key.config) + "\n")
		b.WriteString("    private_key: " + base64.StdEncoding.EncodeToString(key.privateKey) + "\n")
		b.WriteString(fmt.Sprintf("    created: 2026-12-0%dT00:00:00Z\n", 1+i))
		b.WriteString(fmt.Sprintf("    retry: %t\n", advertised[i]))
	}
	return []byte(b.String())
}

// What one api upstream block saw of a request.
type testFrontEchUpstreamRequest struct {
	host string
	path string
}

// A front started from the env over a vault with ECH keys, or without, with
// what its clients reach: connect's in-process route and the api's upstream
// blocks.
type testFrontEchEnv struct {
	t            testing.TB
	ctx          context.Context
	frontServer  *frontServer
	routeTable   *nginx.RouteTable
	roots        *x509.CertPool
	leaf         *x509.Certificate
	connectQuic  *testFrontConnectQuic
	httpsAddress string
	quicAddress  string
	// every GET / connect's route served
	connectRequests chan string
	// every request an api upstream block served
	apiRequests chan testFrontEchUpstreamRequest
}

// Writes the vault, with the key file of keys, each advertised as
// advertised says, and the public name's pair beside it, starts the front
// from the env as a block does, and points the api's blocks at local
// upstreams. The front closes with the test.
func newTestFrontEchEnv(t testing.TB, keys []*testFrontEchKey, advertised []bool) *testFrontEchEnv {
	t.Helper()
	return startTestFrontEchEnv(t, func(vaultHome string, identity *testFrontIdentity) {
		if err := os.MkdirAll(filepath.Join(vaultHome, testFrontEchFolder), 0o700); err != nil {
			t.Fatal(err)
		}
		pemBytes, keyBytes := identity.pem(t)
		for path, fileBytes := range map[string][]byte{
			testFrontEchKeyFilePath: testFrontEchKeyFile(keys, advertised),
			testFrontEchFolder + "/" + testFrontEchPublicName + ".pem": pemBytes,
			testFrontEchFolder + "/" + testFrontEchPublicName + ".key": keyBytes,
		} {
			if err := os.WriteFile(filepath.Join(vaultHome, filepath.FromSlash(path)), fileBytes, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Writes the vault's tls/ tree, then what writeEch adds to the vault, when
// set, starts the front from the env as a block does, and points the api's
// blocks at local upstreams. The front closes with the test.
func startTestFrontEchEnv(t testing.TB, writeEch func(vaultHome string, identity *testFrontIdentity)) *testFrontEchEnv {
	t.Helper()
	routeFile := newTestFrontRouteFile(t)
	routeTable, err := nginx.ParseRouteTable(routeFile)
	if err != nil {
		t.Fatal(err)
	}
	routeFilePath := filepath.Join(t.TempDir(), "route.json")
	if err := os.WriteFile(routeFilePath, routeFile, 0o444); err != nil {
		t.Fatal(err)
	}
	// one leaf for the served names and the public name, as a wildcard or a
	// public name's own certificate covers it
	identity := newTestFrontIdentity(t, append(routeTable.ServedNames(), testFrontEchPublicName))
	leaf, err := x509.ParseCertificate(identity.certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	warpHome := t.TempDir()
	vaultHome := filepath.Join(warpHome, "vault")
	writeTestFrontVault(t, vaultHome, routeTable, identity)
	if writeEch != nil {
		writeEch(vaultHome, identity)
	}
	t.Setenv(frontRouteFileEnvName, routeFilePath)
	t.Setenv(frontGenerationEnvName, routeTable.Generation)
	t.Setenv("WARP_ENV", routeTable.Env)
	t.Setenv("WARP_HOME", warpHome)
	t.Setenv("WARP_VAULT_HOME", "")
	t.Setenv("WARP_VERSION", "0.0.0-test")

	publicFront, err := newFrontServerFromEnv()
	if err != nil || publicFront == nil {
		t.Fatalf("the front from the env = %v, %v", publicFront, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	env := &testFrontEchEnv{
		t:               t,
		ctx:             ctx,
		frontServer:     publicFront,
		routeTable:      publicFront.routeTable,
		roots:           identity.roots,
		leaf:            leaf,
		connectQuic:     newTestFrontConnectQuic(),
		connectRequests: make(chan string, 16),
		apiRequests:     make(chan testFrontEchUpstreamRequest, 16),
	}
	// the api's blocks on loopback; a parsed route table refuses the services
	// bridge on an interface's address, as the test's 127.0.0.1 is, so it is
	// set after the load
	env.routeTable.Upstream.Ipv4 = "127.0.0.1"
	for _, block := range env.routeTable.ApiService().Blocks {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		upstreamServer := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case env.apiRequests <- testFrontEchUpstreamRequest{host: r.Host, path: r.URL.Path}:
				default:
				}
				io.WriteString(w, "api")
			}),
		}
		go upstreamServer.Serve(listener)
		t.Cleanup(func() { upstreamServer.Close() })
		block.Port = listener.Addr().(*net.TCPAddr).Port
	}
	connectRoute := func(w http.ResponseWriter, r *http.Request) {
		select {
		case env.connectRequests <- r.Host:
		default:
		}
		io.WriteString(w, "connect")
	}
	if err := publicFront.startWithConnectRoutes(ctx, connectRoute, env.connectQuic); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		publicFront.close()
		cancel()
	})
	address := netip.MustParseAddr(env.routeTable.Interfaces[0].Ipv4)
	env.httpsAddress = netip.AddrPortFrom(address, uint16(env.routeTable.Listen.HttpsPort)).String()
	env.quicAddress = netip.AddrPortFrom(address, uint16(env.routeTable.Listen.QuicPort)).String()
	return env
}

// A client config for serverName that verifies the fixture's authority, as
// the apps verify the edge with their pinned roots, offering configList
// when it is set.
func (self *testFrontEchEnv) clientTlsConfig(serverName string, configList []byte, nextProtos ...string) *tls.Config {
	tlsConfig := &tls.Config{
		ServerName: serverName,
		RootCAs:    self.roots,
		NextProtos: nextProtos,
		MinVersion: tls.VersionTLS12,
	}
	if configList != nil {
		// ECH requires TLS 1.3
		tlsConfig.MinVersion = tls.VersionTLS13
		tlsConfig.EncryptedClientHelloConfigList = configList
	}
	return tlsConfig
}

// Dials the https socket with tlsConfig and completes the handshake.
func (self *testFrontEchEnv) dialTls(tlsConfig *tls.Config) (*tls.Conn, error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: testFrontProgressTimeout},
		Config:    tlsConfig,
	}
	ctx, cancel := context.WithTimeout(self.ctx, testFrontProgressTimeout)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", self.httpsAddress)
	if err != nil {
		return nil, err
	}
	self.t.Cleanup(func() { conn.Close() })
	tlsConn := conn.(*tls.Conn)
	// bounds a broken test, never a passing one
	tlsConn.SetDeadline(time.Now().Add(testFrontProgressTimeout))
	return tlsConn, nil
}

// GETs path at authority over the connection, as HTTP/1.1, and reads the
// response whole.
func (self *testFrontEchEnv) get(conn *tls.Conn, authority string, path string) (*http.Response, string) {
	self.t.Helper()
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, authority)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		self.t.Fatalf("GET %s%s: %v", authority, path, err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		self.t.Fatalf("GET %s%s: %v", authority, path, err)
	}
	return response, string(body)
}

// The next request connect's route served.
func (self *testFrontEchEnv) nextConnectRequest() string {
	self.t.Helper()
	select {
	case host := <-self.connectRequests:
		return host
	case <-time.After(testFrontProgressTimeout):
		self.t.Fatal("connect's route served no request")
		return ""
	}
}

// The next request an api upstream block served.
func (self *testFrontEchEnv) nextApiRequest() testFrontEchUpstreamRequest {
	self.t.Helper()
	select {
	case request := <-self.apiRequests:
		return request
	case <-time.After(testFrontProgressTimeout):
		self.t.Fatal("no api block served a request")
		return testFrontEchUpstreamRequest{}
	}
}

// With the config of the vault's advertised key, ECH is accepted over tcp
// and quic, with the key of the hybrid kem as the edge's keys are: the
// handshake completes for the inner name, with its certificate, and the
// front serves that name, connect's route for a connect name and the api's
// upstream for an api name, whose response carries the advertised list.
// Before the front served ECH it answered the public name with the default
// server's certificate, which the client's check of the public name refused.
func TestFrontEchWithTheVaultKeyReachesTheInnerName(t *testing.T) {
	key := newTestFrontEchKey(t, 7)
	assertTestFrontEchHybridKey(t, key)
	env := newTestFrontEchEnv(t, []*testFrontEchKey{key}, []bool{true})
	configList := testFrontEchConfigList(t, key)

	conn, err := env.dialTls(env.clientTlsConfig(testFrontConnectName, configList, "http/1.1"))
	if err != nil {
		t.Fatalf("the ech handshake for the connect name: %v", err)
	}
	state := conn.ConnectionState()
	if !state.ECHAccepted || state.ServerName != testFrontConnectName || !state.PeerCertificates[0].Equal(env.leaf) {
		t.Fatalf("ech %t for %q, want accepted for %q with the served names' certificate", state.ECHAccepted, state.ServerName, testFrontConnectName)
	}
	response, body := env.get(conn, testFrontConnectName, "/")
	if response.StatusCode != http.StatusOK || body != "connect" {
		t.Fatalf("GET / of the connect name over ech = %d %q, want connect's route", response.StatusCode, body)
	}
	if host := env.nextConnectRequest(); host != testFrontConnectName {
		t.Fatalf("connect's route served %q, want the inner name %q", host, testFrontConnectName)
	}

	apiConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, configList, "http/1.1"))
	if err != nil {
		t.Fatalf("the ech handshake for the api name: %v", err)
	}
	if apiState := apiConn.ConnectionState(); !apiState.ECHAccepted || apiState.ServerName != testFrontApiName {
		t.Fatalf("ech %t for %q, want accepted for %q", apiState.ECHAccepted, apiState.ServerName, testFrontApiName)
	}
	apiResponse, apiBody := env.get(apiConn, testFrontApiName, "/hello")
	if apiResponse.StatusCode != http.StatusOK || apiBody != "api" {
		t.Fatalf("GET /hello of the api name over ech = %d %q, want the api's upstream", apiResponse.StatusCode, apiBody)
	}
	if request := env.nextApiRequest(); request.host != testFrontApiName || request.path != "/hello" {
		t.Fatalf("the api upstream served %+v, want %s/hello", request, testFrontApiName)
	}
	if values := apiResponse.Header.Values(connect.EchConfigListHeader); !slices.Equal(values, []string{connect.EncodeEchConfigList(configList)}) {
		t.Fatalf("the api response carries %q, want the advertised list", values)
	}

	// quic, a raw connect dial: the front opens the hello before it hands
	// the connection to connect
	quicCtx, cancel := context.WithTimeout(env.ctx, testFrontProgressTimeout)
	defer cancel()
	quicConn, err := quic.DialAddr(quicCtx, env.quicAddress, env.clientTlsConfig(testFrontConnectName, configList), testFrontClientQuicConfig())
	if err != nil {
		t.Fatalf("the ech quic handshake for the connect name: %v", err)
	}
	defer quicConn.CloseWithError(0, "")
	if quicState := quicConn.ConnectionState().TLS; !quicState.ECHAccepted || quicState.ServerName != testFrontConnectName {
		t.Fatalf("quic: ech %t for %q, want accepted for %q", quicState.ECHAccepted, quicState.ServerName, testFrontConnectName)
	}
	select {
	case handled := <-env.connectQuic.handled:
		if handledState := handled.conn.ConnectionState().TLS; !handledState.ECHAccepted || handledState.ServerName != testFrontConnectName {
			t.Fatalf("connect was handed a quic connection with ech %t for %q", handledState.ECHAccepted, handledState.ServerName)
		}
	case <-time.After(testFrontProgressTimeout):
		t.Fatal("connect was handed no quic connection")
	}
}

// A client that offers no ECH, as every app does before it holds a list, is
// served as before by a front that holds keys: the handshake and the routes
// of the connect and api names are what they were. Its first api response
// carries the advertised list, so it dials with ECH from then on; a front
// advertising no key, the first step of a rollout, sends none.
func TestFrontEchClientWithoutAConfigIsServedAndLearnsTheList(t *testing.T) {
	key := newTestFrontEchKey(t, 3)
	env := newTestFrontEchEnv(t, []*testFrontEchKey{key}, []bool{true})

	conn, err := env.dialTls(env.clientTlsConfig(testFrontConnectName, nil, "http/1.1"))
	if err != nil {
		t.Fatalf("a handshake without ech: %v", err)
	}
	if state := conn.ConnectionState(); state.ECHAccepted || state.ServerName != testFrontConnectName || !state.PeerCertificates[0].Equal(env.leaf) {
		t.Fatalf("ech %t for %q, want a plain handshake for %q", state.ECHAccepted, state.ServerName, testFrontConnectName)
	}
	if response, body := env.get(conn, testFrontConnectName, "/"); response.StatusCode != http.StatusOK || body != "connect" {
		t.Fatalf("GET / of the connect name = %d %q, want connect's route", response.StatusCode, body)
	}
	if host := env.nextConnectRequest(); host != testFrontConnectName {
		t.Fatalf("connect's route served %q", host)
	}

	apiConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, nil, "http/1.1"))
	if err != nil {
		t.Fatalf("a handshake without ech for the api name: %v", err)
	}
	response, body := env.get(apiConn, testFrontApiName, "/hello")
	if response.StatusCode != http.StatusOK || body != "api" {
		t.Fatalf("GET /hello of the api name = %d %q, want the api's upstream", response.StatusCode, body)
	}
	if request := env.nextApiRequest(); request.host != testFrontApiName {
		t.Fatalf("the api upstream served %+v", request)
	}
	encoded := response.Header.Get(connect.EchConfigListHeader)
	if encoded != connect.EncodeEchConfigList(testFrontEchConfigList(t, key)) {
		t.Fatalf("the api response carries %q, want the advertised list", encoded)
	}
	// the list the client learned is one it dials with
	learned, err := connect.DecodeEchConfigList(encoded)
	if err != nil {
		t.Fatal(err)
	}
	learnedConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, learned, "http/1.1"))
	if err != nil || !learnedConn.ConnectionState().ECHAccepted {
		t.Fatalf("a dial with the learned list: %v", err)
	}

	quiet := newTestFrontEchEnv(t, []*testFrontEchKey{newTestFrontEchKey(t, 4)}, []bool{false})
	quietConn, err := quiet.dialTls(quiet.clientTlsConfig(testFrontApiName, nil, "http/1.1"))
	if err != nil {
		t.Fatal(err)
	}
	quietResponse, _ := quiet.get(quietConn, testFrontApiName, "/hello")
	if values := quietResponse.Header.Values(connect.EchConfigListHeader); quietResponse.StatusCode != http.StatusOK || len(values) != 0 {
		t.Fatalf("a front advertising no key: %d with %q, want 200 with no list", quietResponse.StatusCode, values)
	}
}

// A client whose config no key of the vault opens, a stale one from before
// a rotation or an unknown one, even under a config id the front holds, is
// rejected under the public name: the rejection is authenticated by the
// public name's certificate and carries the advertised configs, and the
// client's retry with them is accepted and served. A front still accepts
// its keys that are not advertised, the overlap of a rotation.
func TestFrontEchStaleOrUnknownConfigGetsTheRetryConfigs(t *testing.T) {
	current := newTestFrontEchKey(t, 1)
	outgoing := newTestFrontEchKey(t, 2)
	env := newTestFrontEchEnv(t, []*testFrontEchKey{current, outgoing}, []bool{true, false})
	advertised := testFrontEchConfigList(t, current)

	cases := []struct {
		description string
		configList  []byte
	}{
		{description: "stale", configList: testFrontEchConfigList(t, newTestFrontEchKey(t, 9))},
		{description: "unknown under a held config id", configList: testFrontEchConfigList(t, newTestFrontEchKey(t, 1))},
	}
	for _, c := range cases {
		_, err := env.dialTls(env.clientTlsConfig(testFrontApiName, c.configList, "http/1.1"))
		var rejection *tls.ECHRejectionError
		if !errors.As(err, &rejection) {
			t.Fatalf("%s config: %v, want an ech rejection", c.description, err)
		}
		if !slices.Equal(rejection.RetryConfigList, advertised) {
			t.Fatalf("%s config: retry configs %x, want the advertised list", c.description, rejection.RetryConfigList)
		}
		retryConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, rejection.RetryConfigList, "http/1.1"))
		if err != nil {
			t.Fatalf("%s config: the retry with the retry configs: %v", c.description, err)
		}
		if state := retryConn.ConnectionState(); !state.ECHAccepted || state.ServerName != testFrontApiName {
			t.Fatalf("%s config: the retry has ech %t for %q", c.description, state.ECHAccepted, state.ServerName)
		}
		if response, body := env.get(retryConn, testFrontApiName, "/hello"); response.StatusCode != http.StatusOK || body != "api" {
			t.Fatalf("%s config: GET after the retry = %d %q", c.description, response.StatusCode, body)
		}
		if request := env.nextApiRequest(); request.host != testFrontApiName {
			t.Fatalf("%s config: the api upstream served %+v", c.description, request)
		}
	}

	outgoingConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, testFrontEchConfigList(t, outgoing), "http/1.1"))
	if err != nil || !outgoingConn.ConnectionState().ECHAccepted {
		t.Fatalf("the outgoing key, accepted but not advertised: %v", err)
	}
}

// The edge's keys move from an X25519 key, as the first keys of 2026-12-07
// were, to the hybrid kem through the real front, as the vault's file moves:
// with both keys accepted and neither advertised, a client with either
// config is accepted and served, and no api response carries a list; with
// the hybrid key alone, advertised, a client still holding the X25519 config
// is rejected under the public name with the hybrid's config as retry
// configs, its retry is accepted, and the api response carries the hybrid's
// list.
func TestFrontEchSwitchFromX25519ToTheHybridKem(t *testing.T) {
	x25519Key := newTestFrontEchKeyWithKem(t, connect.EchKemX25519HkdfSha256, 5)
	hybridKey := newTestFrontEchKey(t, 6)
	assertTestFrontEchHybridKey(t, hybridKey)
	hybridList := testFrontEchConfigList(t, hybridKey)

	both := newTestFrontEchEnv(t, []*testFrontEchKey{x25519Key, hybridKey}, []bool{false, false})
	for _, key := range []*testFrontEchKey{x25519Key, hybridKey} {
		conn, err := both.dialTls(both.clientTlsConfig(testFrontApiName, testFrontEchConfigList(t, key), "http/1.1"))
		if err != nil {
			t.Fatalf("with both keys accepted: %v", err)
		}
		if state := conn.ConnectionState(); !state.ECHAccepted || state.ServerName != testFrontApiName {
			t.Fatalf("with both keys accepted: ech %t for %q", state.ECHAccepted, state.ServerName)
		}
		response, body := both.get(conn, testFrontApiName, "/hello")
		if values := response.Header.Values(connect.EchConfigListHeader); response.StatusCode != http.StatusOK || body != "api" || len(values) != 0 {
			t.Fatalf("with both keys accepted: %d %q with %q, want the api's answer and no list", response.StatusCode, body, values)
		}
		if request := both.nextApiRequest(); request.host != testFrontApiName {
			t.Fatalf("with both keys accepted: the api upstream served %+v", request)
		}
	}

	hybridOnly := newTestFrontEchEnv(t, []*testFrontEchKey{hybridKey}, []bool{true})
	_, err := hybridOnly.dialTls(hybridOnly.clientTlsConfig(testFrontApiName, testFrontEchConfigList(t, x25519Key), "http/1.1"))
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) || !slices.Equal(rejection.RetryConfigList, hybridList) {
		t.Fatalf("the X25519 config after its retirement: %v, want a rejection with the hybrid's list", err)
	}
	retryConn, err := hybridOnly.dialTls(hybridOnly.clientTlsConfig(testFrontApiName, rejection.RetryConfigList, "http/1.1"))
	if err != nil {
		t.Fatalf("the retry with the hybrid's list: %v", err)
	}
	if state := retryConn.ConnectionState(); !state.ECHAccepted || state.ServerName != testFrontApiName {
		t.Fatalf("the retry: ech %t for %q", state.ECHAccepted, state.ServerName)
	}
	response, body := hybridOnly.get(retryConn, testFrontApiName, "/hello")
	if values := response.Header.Values(connect.EchConfigListHeader); response.StatusCode != http.StatusOK || body != "api" || !slices.Equal(values, []string{connect.EncodeEchConfigList(hybridList)}) {
		t.Fatalf("after the retry: %d %q with %q, want the api's answer with the hybrid's list", response.StatusCode, body, values)
	}
	if request := hybridOnly.nextApiRequest(); request.host != testFrontApiName {
		t.Fatalf("after the retry: the api upstream served %+v", request)
	}
}

// The next connect roll may come before any ECH file reaches the edges: a
// vault with no ech/ folder, or an empty one, starts the front as before, with
// ECH off. Its TLS configs hold no ECH keys, the connect and api names are
// served to clients without ECH, no api response carries a config list, and a
// client that offers a config is not accepted, so it dials as before.
func TestFrontWithoutTheVaultEchFolderStartsWithEchOff(t *testing.T) {
	cases := []struct {
		description string
		writeEch    func(vaultHome string, identity *testFrontIdentity)
	}{
		{description: "no ech folder"},
		{description: "an empty ech folder", writeEch: func(vaultHome string, identity *testFrontIdentity) {
			if err := os.MkdirAll(filepath.Join(vaultHome, testFrontEchFolder), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		env := startTestFrontEchEnv(t, c.writeEch)
		if keys := env.frontServer.tlsConfig.EncryptedClientHelloKeys; len(keys) != 0 {
			t.Fatalf("%s: the tcp config holds %d ech keys", c.description, len(keys))
		}
		if keys := env.frontServer.quicTlsConfig.EncryptedClientHelloKeys; len(keys) != 0 {
			t.Fatalf("%s: the quic config holds %d ech keys", c.description, len(keys))
		}

		conn, err := env.dialTls(env.clientTlsConfig(testFrontConnectName, nil, "http/1.1"))
		if err != nil {
			t.Fatalf("%s: a handshake for the connect name: %v", c.description, err)
		}
		if response, body := env.get(conn, testFrontConnectName, "/"); response.StatusCode != http.StatusOK || body != "connect" {
			t.Fatalf("%s: GET / of the connect name = %d %q", c.description, response.StatusCode, body)
		}
		if host := env.nextConnectRequest(); host != testFrontConnectName {
			t.Fatalf("%s: connect's route served %q", c.description, host)
		}
		apiConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, nil, "http/1.1"))
		if err != nil {
			t.Fatalf("%s: a handshake for the api name: %v", c.description, err)
		}
		response, body := env.get(apiConn, testFrontApiName, "/hello")
		if response.StatusCode != http.StatusOK || body != "api" {
			t.Fatalf("%s: GET /hello of the api name = %d %q", c.description, response.StatusCode, body)
		}
		if values := response.Header.Values(connect.EchConfigListHeader); len(values) != 0 {
			t.Fatalf("%s: the api response carries %q", c.description, values)
		}
		if request := env.nextApiRequest(); request.host != testFrontApiName {
			t.Fatalf("%s: the api upstream served %+v", c.description, request)
		}

		echConn, err := env.dialTls(env.clientTlsConfig(testFrontApiName, testFrontEchConfigList(t, newTestFrontEchKey(t, 5)), "http/1.1"))
		if err == nil && echConn.ConnectionState().ECHAccepted {
			t.Fatalf("%s: a front without ech accepted an ech hello", c.description)
		}
	}
}
