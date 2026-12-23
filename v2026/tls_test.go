package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Holds one hermetic certificate generation and its decoded leaf identity.
type testTlsPair struct {
	certPemBytes        []byte
	keyPemBytes         []byte
	certificateDerBytes []byte
}

// Creates a valid pair whose leaf identity lets tests distinguish rotations
// without depending on repository or operator certificates.
func newTestTlsPair(t testing.TB, hostName string) testTlsPair {
	t.Helper()
	certPemBytes, keyPemBytes, err := selfSign(
		[]string{hostName},
		hostName,
		time.Minute,
		2*time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}
	certificateBlock, _ := pem.Decode(certPemBytes)
	if certificateBlock == nil || certificateBlock.Type != "CERTIFICATE" {
		t.Fatal("self-signed test pair did not contain a certificate")
	}
	return testTlsPair{
		certPemBytes:        certPemBytes,
		keyPemBytes:         keyPemBytes,
		certificateDerBytes: append([]byte(nil), certificateBlock.Bytes...),
	}
}

// Places either or both leaves at one resolver location so partial rotations
// can be assembled without timing or filesystem mutation races.
func writeTestTlsPairLocation(
	t testing.TB,
	directory string,
	resourceName string,
	pair testTlsPair,
	includeCert bool,
	includeKey bool,
) {
	t.Helper()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if includeCert {
		if err := os.WriteFile(filepath.Join(directory, resourceName+".crt"), pair.certPemBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if includeKey {
		if err := os.WriteFile(filepath.Join(directory, resourceName+".key"), pair.keyPemBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Requires the loaded leaf to come from the expected complete generation.
func requireTestTlsLeaf(
	t testing.TB,
	transportTls *TransportTls,
	hostName string,
	expectedDerBytes []byte,
) {
	t.Helper()
	tlsConfig, err := transportTls.GetTlsConfig(hostName)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlsConfig.Certificates) != 1 || len(tlsConfig.Certificates[0].Certificate) == 0 {
		t.Fatalf("TLS config certificate chain is incomplete: %+v", tlsConfig.Certificates)
	}
	if !bytes.Equal(tlsConfig.Certificates[0].Certificate[0], expectedDerBytes) {
		t.Fatal("TLS config selected the wrong certificate generation")
	}
}

// Partial direct and newer rotations must not outrank the first location that
// contains both leaves.
func TestTransportTlsFallsBackFromPartialExplicitRotations(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	hostName := "rotation.example"
	completePair := newTestTlsPair(t, hostName)
	newerPair := newTestTlsPair(t, hostName)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "1.0.0", hostName),
		hostName,
		completePair,
		true,
		true,
	)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "2.0.0", hostName),
		hostName,
		newerPair,
		true,
		false,
	)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "tls", hostName),
		hostName,
		completePair,
		false,
		true,
	)
	transportTls := NewTransportTls(
		map[string]bool{hostName: true},
		DefaultTransportTlsSettings(),
	)
	requireTestTlsLeaf(t, transportTls, hostName, completePair.certificateDerBytes)
}

// Leaves that only match cryptographically are not one atomic resolver
// generation and therefore must report a lookup miss.
func TestTransportTlsRejectsLeavesWithoutCommonResolverLocation(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	hostName := "localhost"
	pair := newTestTlsPair(t, hostName)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "tls", hostName),
		hostName,
		pair,
		true,
		false,
	)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "1.0.0", hostName),
		hostName,
		pair,
		false,
		true,
	)
	transportTls := NewTransportTls(
		map[string]bool{hostName: true},
		DefaultTransportTlsSettings(),
	)
	tlsConfig, err := transportTls.GetTlsConfig(hostName)
	if err == nil || !strings.Contains(err.Error(), "Missing lookup key") {
		t.Fatalf("TLS lookup without a common pair = %v; want lookup miss", err)
	}
	if tlsConfig != nil {
		t.Fatal("TLS lookup without a common pair returned a config")
	}
}

// The server name is the client's SNI, and net/http writes a failed
// handshake's error to its ErrorLog, so no error GetTlsConfig returns holds it
// (owner 2026-12-01: no logs, full stop).
func TestTransportTlsErrorsHoldNoServerName(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	hostName := "client-chosen-sni.example"

	requireNoServerName := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v; want %q", err, want)
		}
		if strings.Contains(err.Error(), "client-chosen-sni") {
			t.Fatalf("err %q holds the client's server name", err)
		}
	}

	_, err := NewTransportTls(map[string]bool{}, DefaultTransportTlsSettings()).GetTlsConfig(hostName)
	requireNoServerName(err, "not allowed")

	// allowed, with no key: the first miss, then the remembered one
	transportTls := NewTransportTls(map[string]bool{hostName: true}, DefaultTransportTlsSettings())
	_, err = transportTls.GetTlsConfig(hostName)
	requireNoServerName(err, "Missing lookup key")
	_, err = transportTls.GetTlsConfig(hostName)
	requireNoServerName(err, "Missing key")
}

// Wildcard lookup shares the same pair selection and falls back past partial
// direct and newer locations without combining them.
func TestTransportTlsWildcardFallsBackFromPartialRotations(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	hostName := "api.example.com"
	resourceName := "star.example.com"
	completePair := newTestTlsPair(t, "*.example.com")
	newerPair := newTestTlsPair(t, "*.example.com")
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "1.0.0", resourceName),
		resourceName,
		completePair,
		true,
		true,
	)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "2.0.0", resourceName),
		resourceName,
		newerPair,
		true,
		false,
	)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "local", "tls", resourceName),
		resourceName,
		completePair,
		false,
		true,
	)
	transportTls := NewTransportTls(
		map[string]bool{"*.example.com": true},
		DefaultTransportTlsSettings(),
	)
	requireTestTlsLeaf(t, transportTls, hostName, completePair.certificateDerBytes)
}

// The configured hosts are served from the vault and no other is, without self
// signing. The release gate's generated portable root brings the pair and the
// setting; on any other resources the test brings its own.
func TestTransportTls(t *testing.T) {
	if os.Getenv("WARP_TEST_ENV_USE_PORTABLE_RESOURCES") != "1" {
		vaultRoot := t.TempDir()
		t.Setenv("WARP_ENV", "local")
		t.Setenv("WARP_VAULT_HOME", vaultRoot)
		t.Cleanup(Config.PushSimpleResource("tls.yml", []byte("allowed_hosts:\n  - fixture.example\n")))
		writeTestTlsPairLocation(
			t,
			filepath.Join(vaultRoot, "all", "tls", "1.0.0", "fixture.example"),
			"fixture.example",
			newTestTlsPair(t, "fixture.example"),
			true,
			true,
		)
	}

	settings := &TransportTlsSettings{
		EnableSelfSign: false,
	}
	transportTls, err := NewTransportTlsFromConfig(settings)
	connect.AssertEqual(t, err, nil)

	tlsConfig, err := transportTls.GetTlsConfig("fixture.example")
	connect.AssertEqual(t, err, nil)
	connect.AssertNotEqual(t, tlsConfig, nil)

	tlsConfig, err = transportTls.GetTlsConfig("unlisted.fixture.example")
	connect.AssertNotEqual(t, err, nil)
	connect.AssertEqual(t, tlsConfig, nil)
}

func TestTransportTlsSelfSign(t *testing.T) {

	settings := &TransportTlsSettings{
		EnableSelfSign: true,
	}
	transportTls, err := NewTransportTlsFromConfig(settings)
	connect.AssertEqual(t, err, nil)

	for _, hostName := range []string{
		"fixture.example",
		"unlisted.fixture.example",
		"deep.unlisted.fixture.example",
	} {
		tlsConfig, err := transportTls.GetTlsConfig(hostName)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, tlsConfig, nil)
	}
}

// A self-signed identity must be valid when it is created. Measuring the
// validity window from the back-dated start let the back-dating consume the
// whole window, so every generated certificate had already expired and any
// client that verified it failed the handshake.
func TestTransportTlsSelfSignIsValidWhenItIsCreated(t *testing.T) {
	transportTls := NewTransportTls(map[string]bool{}, &TransportTlsSettings{
		EnableSelfSign: true,
	})
	tlsConfig, err := transportTls.GetTlsConfig("fixture.example")
	connect.AssertEqual(t, err, nil)

	certificate, err := x509.ParseCertificate(tlsConfig.Certificates[0].Certificate[0])
	connect.AssertEqual(t, err, nil)
	now := time.Now()
	if now.Before(certificate.NotBefore) {
		t.Fatalf("self-signed certificate is not yet valid: %s is before %s", now, certificate.NotBefore)
	}
	if certificate.NotAfter.Before(now) {
		t.Fatalf("self-signed certificate has expired: %s is after %s", now, certificate.NotAfter)
	}
	// the whole configured window remains, less the time it took to create
	if certificate.NotAfter.Before(now.Add(179 * 24 * time.Hour)) {
		t.Fatalf("self-signed certificate expires at %s, less than the configured window from %s", certificate.NotAfter, now)
	}
}

// Runs one handshake over a pipe between a server serving serverConfig and a
// client with clientConfig, as the proxy service serves its listeners: a base
// config whose GetConfigForClient gives the transport's config. The client's
// view, or its error.
func exchangeTestTransportTls(serverConfig *tls.Config, clientConfig *tls.Config) (tls.ConnectionState, error) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	deadline := time.Now().Add(10 * time.Second)
	serverConn.SetDeadline(deadline)
	clientConn.SetDeadline(deadline)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		tlsServerConn := tls.Server(serverConn, serverConfig)
		if err := tlsServerConn.Handshake(); err != nil {
			// let the client read the alert's end
			serverConn.Close()
		}
	}()
	defer func() {
		<-serverDone
	}()
	tlsClientConn := tls.Client(clientConn, clientConfig)
	if err := tlsClientConn.Handshake(); err != nil {
		clientConn.Close()
		return tls.ConnectionState{}, err
	}
	return tlsClientConn.ConnectionState(), nil
}

// With the default settings, every config the transport gives, a host's
// certificate from the vault or a self-signed one, refuses a client of TLS 1.2
// at most with a protocol_version alert and takes a TLS 1.3 client: what the
// proxy service's https proxy and proxy api serve. Before the change the TLS
// 1.2 client got through.
func TestTransportTlsTakesTls13OnlyByDefault(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	hostName := "proxy.example"
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "1.0.0", hostName),
		hostName,
		newTestTlsPair(t, hostName),
		true,
		true,
	)
	settings := DefaultTransportTlsSettings()
	settings.EnableSelfSign = true
	transportTls := NewTransportTls(map[string]bool{hostName: true}, settings)
	serverConfig := &tls.Config{GetConfigForClient: transportTls.GetTlsConfigForClient}

	// the vault's pair, and a self-signed one for a host not listed
	for _, serverName := range []string{hostName, "self-signed.example"} {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			state, err := exchangeTestTransportTls(serverConfig, &tls.Config{
				ServerName:         serverName,
				InsecureSkipVerify: true,
				MaxVersion:         version,
			})
			if version == tls.VersionTLS13 {
				if err != nil {
					t.Errorf("%s: a TLS 1.3 client was refused: %v", serverName, err)
				} else if state.Version != tls.VersionTLS13 {
					t.Errorf("%s: a TLS 1.3 client negotiated %#x", serverName, state.Version)
				}
				continue
			}
			if err == nil {
				t.Errorf("%s: a TLS 1.2 client negotiated %#x", serverName, state.Version)
			} else if !strings.Contains(err.Error(), "protocol version not supported") {
				t.Errorf("%s: a TLS 1.2 client was refused with %v, want a protocol_version alert", serverName, err)
			}
		}
	}
}

// With the proxy service's settings, every config the transport gives, a
// host's certificate from the vault or a self-signed one, takes a client of
// TLS 1.2 at most as well as a TLS 1.3 one: the hosted https proxy and proxy
// api keep TLS 1.2 for now, while every other TransportTls takes TLS 1.3 only
// (TestTransportTlsTakesTls13OnlyByDefault). Before the change the proxy took
// the TLS 1.3 only default.
func TestProxyTransportTlsTakesTls12ForNow(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	hostName := "proxy.example"
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "1.0.0", hostName),
		hostName,
		newTestTlsPair(t, hostName),
		true,
		true,
	)
	settings := DefaultProxyTransportTlsSettings()
	settings.EnableSelfSign = true
	transportTls := NewTransportTls(map[string]bool{hostName: true}, settings)
	serverConfig := &tls.Config{GetConfigForClient: transportTls.GetTlsConfigForClient}

	// the vault's pair, and a self-signed one for a host not listed
	for _, serverName := range []string{hostName, "self-signed.example"} {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			state, err := exchangeTestTransportTls(serverConfig, &tls.Config{
				ServerName:         serverName,
				InsecureSkipVerify: true,
				MaxVersion:         version,
			})
			if err != nil {
				t.Errorf("%s: a client of TLS %#x was refused: %v", serverName, version, err)
			} else if state.Version != version {
				t.Errorf("%s: a client of TLS %#x negotiated %#x", serverName, version, state.Version)
			}
		}
	}
}
