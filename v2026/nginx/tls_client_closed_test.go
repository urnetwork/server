package nginx

// Tests that the front ends a handshake whose client has closed before it
// does the handshake's work, and only such a one (tls_client_closed.go).

import (
	"context"
	"crypto"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/connect/v2026"
)

// Counts the signatures of a certificate's key: one for each full handshake
// the server does the work for.
type testCountingSigner struct {
	crypto.Signer
	signCount *atomic.Int64
}

func (self *testCountingSigner) Sign(random io.Reader, digest []byte, options crypto.SignerOpts) ([]byte, error) {
	self.signCount.Add(1)
	return self.Signer.Sign(random, digest, options)
}

// The front's TCP config over the vault, whose signatures are counted.
func newTestCountedTlsConfig(t *testing.T, vault *testTlsVault) (tlsConfig *tls.Config, signCount *atomic.Int64) {
	t.Helper()
	signCount = &atomic.Int64{}
	certificateStore := vault.load(t)
	counted := map[*tls.Certificate]bool{}
	for _, certificates := range []map[string]*tls.Certificate{certificateStore.nameCertificates, certificateStore.wildcardBaseCertificates} {
		for _, certificate := range certificates {
			if counted[certificate] {
				continue
			}
			counted[certificate] = true
			certificate.PrivateKey = &testCountingSigner{
				Signer:    certificate.PrivateKey.(crypto.Signer),
				signCount: signCount,
			}
		}
	}
	settings := DefaultTlsSettings()
	matcher := newNameMatcher(vault.routeTable)
	tlsConfig, _ = newTlsConfigs(certificateStore, matcher, vault.routeTable.Lb.Names[0], vault.routeTable.Listen, vault.routeTable.Interfaces, settings, tls12NamesOf(vault.routeTable, matcher, settings), newFrontMetrics(prometheus.NewRegistry()), time.Now)
	return tlsConfig, signCount
}

// The config of a client of the api's name.
func newTestApiClientConfig(vault *testTlsVault) *tls.Config {
	return &tls.Config{
		ServerName: "api.service.example",
		RootCAs:    vault.authority.pool(),
	}
}

// A client's connection that ends once its first message is out.
type testHelloOnlyConn struct {
	net.Conn
}

func (self *testHelloOnlyConn) Read(p []byte) (int, error) {
	return 0, io.EOF
}

// Sends the ClientHello of a client of config, and nothing more.
func sendTestClientHello(conn net.Conn, config *tls.Config) {
	tls.Client(&testHelloOnlyConn{Conn: conn}, config).Handshake()
}

// A connection whose first bytes were read already, over its socket.
type testReadConn struct {
	net.Conn
	first []byte
}

func (self *testReadConn) Read(p []byte) (int, error) {
	if 0 < len(self.first) {
		n := copy(p, self.first)
		self.first = self.first[n:]
		return n, nil
	}
	return self.Conn.Read(p)
}

func (self *testReadConn) NetConn() net.Conn {
	return self.Conn
}

// Reads all the client sent, until its close has arrived.
func readTestClosedConn(t *testing.T, conn net.Conn) *testReadConn {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(testTlsExchangeTimeout))
	first, err := io.ReadAll(conn)
	if err != nil || len(first) == 0 {
		t.Fatalf("the client's first message = %d bytes, %v", len(first), err)
	}
	conn.SetReadDeadline(time.Time{})
	return &testReadConn{Conn: conn, first: first}
}

// A loopback connection's two ends.
func newTestTcpPair(t *testing.T) (client net.Conn, server net.Conn) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err = net.DialTimeout("tcp", listener.Addr().String(), testTlsExchangeTimeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
	})
	listener.SetDeadline(time.Now().Add(testTlsExchangeTimeout))
	server, err = listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Close()
	})
	return client, server
}

// The devices of a restarted platform that gave their attempts up while the
// front came to them have closed, and the front handshakes with them in turn
// before the one that still waits. None of them costs it a signature, or that
// one its time.
func TestTheFrontHandshakesOnlyWithTheClientThatStillWaits(t *testing.T) {
	const closedCount = 20
	vault := newTestTlsVault(t)
	tlsConfig, signCount := newTestCountedTlsConfig(t, vault)
	clientConfig := newTestApiClientConfig(vault)

	conns := []net.Conn{}
	for range closedCount {
		client, server := newTestTcpPair(t)
		sendTestClientHello(client, clientConfig)
		client.Close()
		conns = append(conns, readTestClosedConn(t, server))
	}
	client, server := newTestTcpPair(t)
	client.SetDeadline(time.Now().Add(testTlsExchangeTimeout))
	clientErrs := make(chan error, 1)
	go func() {
		clientErrs <- tls.Client(client, clientConfig).Handshake()
	}()

	for _, conn := range conns {
		if err := tls.Server(conn, tlsConfig).Handshake(); !errors.Is(err, ErrTlsClientClosed) {
			t.Errorf("the handshake of a client that closed ended with %v, want %v", err, ErrTlsClientClosed)
		}
	}
	server.SetDeadline(time.Now().Add(testTlsExchangeTimeout))
	if err := tls.Server(server, tlsConfig).Handshake(); err != nil {
		t.Errorf("the handshake of the client that waits ended with %v", err)
	}
	if err := <-clientErrs; err != nil {
		t.Errorf("the client that waits got %v", err)
	}
	if signCount := signCount.Load(); signCount != 1 {
		t.Errorf("the front signed %d handshakes for one client that waits, want 1", signCount)
	}
}

// The look at a waiting client's socket leaves what the client sent since its
// ClientHello, which its handshake still needs.
func TestTheFrontKeepsWhatAClientSentAfterItsClientHello(t *testing.T) {
	vault := newTestTlsVault(t)
	tlsConfig, _ := newTestCountedTlsConfig(t, vault)
	client, server := newTestTcpPair(t)
	client.SetDeadline(time.Now().Add(testTlsExchangeTimeout))
	server.SetDeadline(time.Now().Add(testTlsExchangeTimeout))

	// the compatibility change_cipher_spec a TLS 1.3 client may send at any
	// time after its ClientHello (RFC 8446 §5), sent once the server has read
	// the ClientHello and there before the server goes on
	changeCipherSpec := []byte{20, 3, 3, 0, 1, 1}
	config := tlsConfig.Clone()
	config.GetConfigForClient = func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
		if _, err := client.Write(changeCipherSpec); err != nil {
			t.Errorf("the client's change_cipher_spec: %v", err)
		}
		rawConn, err := server.(syscall.Conn).SyscallConn()
		if err != nil {
			return nil, err
		}
		var peekBuffer [16]byte
		if err := rawConn.Read(func(fd uintptr) bool {
			n, _, _ := syscall.Recvfrom(int(fd), peekBuffer[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
			return n == len(changeCipherSpec)
		}); err != nil {
			return nil, err
		}
		return tlsConfig.GetConfigForClient(clientHello)
	}
	clientErrs := make(chan error, 1)
	go func() {
		clientErrs <- tls.Client(client, newTestApiClientConfig(vault)).Handshake()
	}()
	if err := tls.Server(server, config).Handshake(); err != nil {
		t.Errorf("the server's handshake ended with %v", err)
	}
	if err := <-clientErrs; err != nil {
		t.Errorf("the client's handshake ended with %v", err)
	}
}

// A client that reset its connection has closed too.
func TestAClientThatResetItsConnectionHasClosed(t *testing.T) {
	client, server := newTestTcpPair(t)
	if tlsClientClosed(server) {
		t.Fatal("a client that is there counts as closed")
	}
	rawConn, err := server.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	// waits for the socket's next event, the reset, without reading its error
	server.SetReadDeadline(time.Now().Add(testTlsExchangeTimeout))
	reset := false
	if err := rawConn.Read(func(uintptr) bool {
		if reset {
			return true
		}
		reset = true
		client.(*net.TCPConn).SetLinger(0)
		client.Close()
		return false
	}); err != nil {
		t.Fatal(err)
	}
	if !tlsClientClosed(server) {
		t.Error("a client that reset its connection counts as there")
	}
}

// Behind the listener that reads the ClientHello first, for the split, the
// front still sees that the client has closed.
func TestTheFrontSeesBehindTheSplitThatAClientHasClosed(t *testing.T) {
	vault := newTestTlsVault(t)
	tlsConfig, signCount := newTestCountedTlsConfig(t, vault)
	client, server := newTestTcpPair(t)
	sendTestClientHello(client, newTestApiClientConfig(vault))
	client.Close()

	splitter := NewEchSplitter(&EchSplitSettings{
		Keys:  echSplitTestKeySet(t, echSplitTestKey(t, connect.EchKemX25519HkdfSha256, 9, false)),
		Route: &echSplitTestRoute{},
	})
	replay, ok := splitter.split(context.Background(), readTestClosedConn(t, server))
	if !ok {
		t.Fatal("the split took a connection to the front's own name")
	}
	if err := tls.Server(replay, tlsConfig).Handshake(); !errors.Is(err, ErrTlsClientClosed) {
		t.Errorf("the handshake ended with %v, want %v", err, ErrTlsClientClosed)
	}
	if signCount := signCount.Load(); signCount != 0 {
		t.Errorf("the front signed %d handshakes for a client that closed", signCount)
	}
}

// A connection whose descriptor is one end of a pipe.
type tlsPipeDescriptorConn struct {
	net.Conn
	file *os.File
}

func (self *tlsPipeDescriptorConn) SyscallConn() (syscall.RawConn, error) {
	return self.file.SyscallConn()
}

// A look that fails for another reason than a reset says nothing about the client, and
// the handshake goes on. Any error used to count as a client that has closed.
func TestALookThatFailsLeavesTheClientToTheHandshake(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// a pipe is no socket, so the look at it fails
	if tlsClientClosed(&tlsPipeDescriptorConn{file: reader}) {
		t.Error("a look that failed counts as a client that has closed")
	}
}
