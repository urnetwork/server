package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// A self-signed certificate on key for 127.0.0.1, and a pool trusting it.
func serviceTlsTestCertificate(t *testing.T, key crypto.Signer) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "service-tls-test"},
		NotBefore:             time.Unix(0, 0),
		NotAfter:              time.Date(9000, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, roots
}

// A TLS server on certificate offering groups (nil: Go's defaults) up to maxVersion, and a client held to §6.9
// trusting its roots.
func serviceTlsTestServer(t *testing.T, key crypto.Signer, groups []tls.CurveID, maxVersion uint16) (*httptest.Server, *http.Client) {
	t.Helper()
	certificate, roots := serviceTlsTestCertificate(t, key)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{
		Certificates:     []tls.Certificate{certificate},
		CurvePreferences: groups,
		MaxVersion:       maxVersion,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	client := &http.Client{Transport: NewServiceHttpTransport(&tls.Config{RootCAs: roots})}
	t.Cleanup(client.CloseIdleConnections)
	return server, client
}

func serviceTlsTestGet(client *http.Client, url string) error {
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

func TestServiceTlsAcceptsPostQuantumWithStrongChain(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]crypto.Signer{"p384": p384, "rsa2048": rsaKey} {
		t.Run(name, func(t *testing.T) {
			server, client := serviceTlsTestServer(t, key, []tls.CurveID{tls.X25519, tls.X25519MLKEM768}, 0)
			if err := serviceTlsTestGet(client, server.URL); err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

func TestServiceTlsRefusesClassicalGroup(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server, client := serviceTlsTestServer(t, key, []tls.CurveID{tls.X25519, tls.CurveP256}, 0)
	err = serviceTlsTestGet(client, server.URL)
	if !errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
		t.Fatalf("want ErrServiceTlsUnavailable, got %v", err)
	}
}

func TestServiceTlsRefusesTls12(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server, client := serviceTlsTestServer(t, key, nil, tls.VersionTLS12)
	err = serviceTlsTestGet(client, server.URL)
	if !errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
		t.Fatalf("want ErrServiceTlsUnavailable, got %v", err)
	}
}

func TestServiceTlsRefusesWeakChain(t *testing.T) {
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsa1024, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]crypto.Signer{"p256": p256, "rsa1024": rsa1024} {
		t.Run(name, func(t *testing.T) {
			server, client := serviceTlsTestServer(t, key, nil, 0)
			err := serviceTlsTestGet(client, server.URL)
			if !errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
				t.Fatalf("want ErrServiceTlsUnavailable, got %v", err)
			}
		})
	}
}

func TestServiceTlsConfigOffersOnlyServiceGroups(t *testing.T) {
	config := ServiceTlsConfig(&tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}, MinVersion: tls.VersionTLS12})
	if len(config.CurvePreferences) != 1 || config.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("groups %v", config.CurvePreferences)
	}
	if config.MinVersion != tls.VersionTLS13 || config.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("versions %x-%x", config.MinVersion, config.MaxVersion)
	}
}

// The edges' transports to api and sockets are the service transport.
func TestPlatformClientSourceTransportsHoldServiceTls(t *testing.T) {
	source := &PlatformClientSource{}
	for name, transport := range map[string]http.RoundTripper{
		"find":          source.SocketFindHttpArgs("https://sockets.example").Transport,
		"registrations": source.SocketPlatformRegistrationsArgs("https://sockets.example").Transport,
		"default":       NewServiceHttpClient().Transport,
	} {
		serviceTransport, ok := transport.(*serviceTlsTransport)
		if !ok {
			t.Fatalf("%s: transport %T", name, transport)
		}
		groups := serviceTransport.transport.TLSClientConfig.CurvePreferences
		if len(groups) != 1 || groups[0] != tls.X25519MLKEM768 {
			t.Fatalf("%s: groups %v", name, groups)
		}
	}
}
