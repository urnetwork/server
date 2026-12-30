package connect

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/nginx"
	"github.com/urnetwork/server/v2026/platformauth"
)

// The issue time of these tests' keys.
var platformAuthTestIssueTime = time.Date(2026, 12, 9, 0, 25, 0, 0, time.UTC)

// A synthetic wrapping secret. Test only.
var platformAuthTestWrapSecret = bytes.Repeat([]byte{0x6e}, 32)

// A root from a fixed seed and a signer for one test host whose key it
// issued, at an hour after the issue.
func newPlatformAuthTestSigner(t *testing.T) (*platformauth.Signer, *protocol.PlatformRoots) {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = byte(0x01 + i)
	}
	root, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := protocol.NewPlatformRoots(protocol.PlatformRootKey{Kind: protocol.PlatformKeyKindMlDsa87, PublicKey: root.PublicKey().Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	var recorded *model.PlatformAuthServerKey
	_, err = platformauth.IssueServerKeys(context.Background(), root, platformAuthTestWrapSecret, []string{"test-edge-1"}, "test-issuer", model.PlatformAuthScheduleDaily, platformAuthTestIssueTime, platformauth.DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		recorded = key
	})
	if err != nil {
		t.Fatal(err)
	}
	signer := platformauth.NewSignerWithSources(
		t.Context(),
		"test-edge-1",
		platformauth.DefaultSignerSettings(),
		func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
			return recorded, nil
		},
		func() ([]byte, error) { return platformAuthTestWrapSecret, nil },
		func() time.Time { return platformAuthTestIssueTime.Add(time.Hour) },
	)
	<-signer.Loaded()
	return signer, roots
}

// A self-signed tls certificate. Test only.
func platformAuthTestTlsCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "connect.platform.example"},
		DNSNames:              []string{"connect.platform.example"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey, Leaf: leaf}, pool
}

// Checks an encoded proof under roots for service against the exporter.
func requirePlatformAuthTestProof(t *testing.T, roots *protocol.PlatformRoots, encodedProof []byte, service string, exporter []byte) {
	t.Helper()
	proof, err := protocol.ParsePlatformAuthProof(encodedProof)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := roots.VerifyCertificate(proof.Certificate, protocol.PlatformKeyPurposeServer, platformAuthTestIssueTime.Add(time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := verified.VerifyProof(service, exporter, proof.Signature); err != nil {
		t.Fatal(err)
	}
}

// An upgrade that asks gets its connection's proof in the 101's headers,
// signed for connect over the very connection; an upgrade that does not ask,
// or a handler without a signer, adds nothing; the delay header it is given
// is kept and never written.
func TestPlatformAuthUpgradeHeaderCarriesTheConnectionsProof(t *testing.T) {
	signer, roots := newPlatformAuthTestSigner(t)
	handler := &ConnectHandler{}
	handler.setPlatformAuthSigner(signer)
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	given := http.Header{"Sec-Websocket-Protocol": []string{"urnetwork-delay.1"}}
	headers := make(chan http.Header, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- handler.platformAuthUpgradeHeader(r, given)
		w.WriteHeader(http.StatusOK)
	}))
	server.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return nginx.WithObservedConnection(ctx, "h1")
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
	server.StartTLS()
	defer server.Close()

	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "connect.platform.example", MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	for _, ask := range []bool{true, false} {
		request, _ := http.NewRequest(http.MethodGet, "https://connect.platform.example/", nil)
		if ask {
			request.Header.Set(connect.PlatformAuthRequestHeader, connect.PlatformAuthRequestVersion)
		}
		if err := request.Write(conn); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(reader, request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		header := <-headers
		if header.Get("Sec-Websocket-Protocol") != "urnetwork-delay.1" {
			t.Fatal("the delay header was lost")
		}
		if !ask {
			if header.Get(connect.PlatformAuthProofHeader) != "" {
				t.Fatal("an upgrade that did not ask got a proof")
			}
			continue
		}
		encodedProof, err := base64.RawStdEncoding.DecodeString(header.Get(connect.PlatformAuthProofHeader))
		if err != nil {
			t.Fatal(err)
		}
		state := conn.ConnectionState()
		exporter, err := state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
		if err != nil {
			t.Fatal(err)
		}
		requirePlatformAuthTestProof(t, roots, encodedProof, protocol.PlatformServiceConnect, exporter)
	}
	if given.Get(connect.PlatformAuthProofHeader) != "" {
		t.Fatal("the given header was written")
	}

	unsigned := &ConnectHandler{}
	request := httptest.NewRequest(http.MethodGet, "https://connect.platform.example/", nil)
	request.Header.Set(connect.PlatformAuthRequestHeader, connect.PlatformAuthRequestVersion)
	if header := unsigned.platformAuthUpgradeHeader(request, nil); header != nil {
		t.Fatal("a handler without a signer added a header")
	}
}

// Over QUIC: the client's request stream gets the connection's proof on a
// stream of the server's, verifiable against the client's own exporter; a
// handler without a signer opens no stream.
func TestPlatformAuthQuicAnswersTheRequestStream(t *testing.T) {
	signer, roots := newPlatformAuthTestSigner(t)
	handler := &ConnectHandler{}
	handler.setPlatformAuthSigner(signer)
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCertificate}, NextProtos: []string{"platform-auth-test"}, MinVersion: tls.VersionTLS13}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept(context.Background())
			if err != nil {
				return
			}
			<-conn.HandshakeComplete()
			handler.servePlatformAuthQuic(conn, ResidentCarrierH3)
		}
	}()
	conn, err := dialLoopbackQuic(t.Context(), listener.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "connect.platform.example", NextProtos: []string{"platform-auth-test"}, MinVersion: tls.VersionTLS13}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseWithError(0, "")
	encodedRequest, err := (&protocol.PlatformAuthRequest{
		Report:     map[string]uint32{connect.PlatformAuthOutcomeVerified: 1},
		ClientInfo: []byte(`{"v":1,"device_type":"android","app_version":"2026.12.9"}`),
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	requestStream, err := conn.OpenUniStream()
	if err != nil {
		t.Fatal(err)
	}
	requestStream.Write(encodedRequest)
	requestStream.Close()
	answerStream, err := conn.AcceptUniStream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(answerStream)
	if err != nil {
		t.Fatal(err)
	}
	status, proof, err := protocol.ParsePlatformAuthResponse(answer)
	if err != nil || status != protocol.PlatformAuthResponseStatusProof {
		t.Fatalf("answer %d %v", status, err)
	}
	encodedProof, err := proof.Encode()
	if err != nil {
		t.Fatal(err)
	}
	state := conn.ConnectionState().TLS
	exporter, err := state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
	if err != nil {
		t.Fatal(err)
	}
	requirePlatformAuthTestProof(t, roots, encodedProof, protocol.PlatformServiceConnect, exporter)
}
