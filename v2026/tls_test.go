package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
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

	// allowed, with no key: the first miss, and one answered from memory
	transportTls := NewTransportTls(map[string]bool{hostName: true}, DefaultTransportTlsSettings())
	for range 2 {
		_, err = transportTls.GetTlsConfig(hostName)
		requireNoServerName(err, "Missing lookup key")
	}
}

// A failure in the choice of a handshake's config is that handshake's error, and the
// next handshake gets its config: a quic handshake has nothing else to contain it.
func TestTlsConfigForClientFailureIsTheHandshakes(t *testing.T) {
	want := &tls.Config{}
	failed := false
	getConfigForClient := ContainTlsConfigForClient(func(*tls.ClientHelloInfo) (*tls.Config, error) {
		if !failed {
			failed = true
			panic("the test's failure")
		}
		return want, nil
	})
	if tlsConfig, err := getConfigForClient(&tls.ClientHelloInfo{}); tlsConfig != nil || err != errTlsConfigForClientFailed {
		t.Fatalf("config = %v, err = %v, want the failure's error alone", tlsConfig, err)
	}
	if tlsConfig, err := getConfigForClient(&tls.ClientHelloInfo{}); tlsConfig != want || err != nil {
		t.Fatalf("the next handshake got %v, %v", tlsConfig, err)
	}
	// certificates without their settings fail on a hello without a name
	if tlsConfig, err := (&TransportTls{}).GetTlsConfigForClient(&tls.ClientHelloInfo{}); tlsConfig != nil || err != errTlsConfigForClientFailed {
		t.Fatalf("config = %v, err = %v, want the failure's error alone", tlsConfig, err)
	}
}

// How many entries transportTls and the vault's resolver hold for lookups.
func testTransportTlsEntryCount(transportTls *TransportTls) int {
	entryCount := func() int {
		Vault.stateLock.Lock()
		defer Vault.stateLock.Unlock()
		return len(Vault.keyResolutions)
	}()
	transportTls.stateLock.Lock()
	defer transportTls.stateLock.Unlock()
	fields := reflect.ValueOf(transportTls).Elem()
	for i := range fields.NumField() {
		if field := fields.Field(i); field.Kind() == reflect.Map {
			entryCount += field.Len()
		}
	}
	return entryCount
}

// What is kept for lookups depends on the certificates, not on how many server
// names were asked for: names of one wildcard share its certificate, and a
// name without a certificate leaves nothing.
func TestTransportTlsEntriesAreByCertificate(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "all", "tls", "1.0.0", "star.wildcard.example"),
		"star.wildcard.example",
		newTestTlsPair(t, "*.wildcard.example"),
		true,
		true,
	)
	transportTls := NewTransportTls(
		map[string]bool{"**.example": true},
		DefaultTransportTlsSettings(),
	)

	// the first byte of the certificate a name is served, nil for none
	servedCertificate := func(hostName string) *byte {
		tlsConfig, err := transportTls.GetTlsConfig(hostName)
		if err != nil {
			return nil
		}
		return &tlsConfig.Certificates[0].Certificate[0][0]
	}
	wildcardCertificate := servedCertificate("first.wildcard.example")
	if wildcardCertificate == nil {
		t.Fatal("a name of the wildcard has no certificate")
	}
	if servedCertificate("name.first.example") != nil {
		t.Fatal("a name without a pair has a certificate")
	}
	entryCount := testTransportTlsEntryCount(transportTls)

	for i := range 64 {
		if servedCertificate(fmt.Sprintf("name%d.wildcard.example", i)) != wildcardCertificate {
			t.Fatalf("name %d of the wildcard doesn't share its certificate", i)
		}
		if servedCertificate(fmt.Sprintf("name.other%d.example", i)) != nil {
			t.Fatalf("name %d without a pair has a certificate", i)
		}
	}
	if count := testTransportTlsEntryCount(transportTls); count != entryCount {
		t.Fatalf("%d entries after 128 more names, %d before", count, entryCount)
	}
}

// Every form of a server name is served its own pair or else its wildcard's,
// whichever name was asked for before it. Host names of the config and the
// vault are compared as they are written, so another case is another name.
func TestTransportTlsServesEachNameFormItsCertificate(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	resourceNamePairs := map[string]testTlsPair{}
	for resourceName, directory := range map[string]string{
		// in each of the places a lookup finds
		"exact.example":       "tls",
		"192.0.2.1":           filepath.Join("tls", "1.0.0"),
		"own.one.example":     filepath.Join("1.0.0", "tls"),
		"star.one.example":    filepath.Join("local", "tls"),
		"star.any.example":    filepath.Join("local", "2.0.0", "tls", "1.0.0"),
		"star.a.any.example":  filepath.Join("all", "tls", "1.0.0"),
		"own.b.any.example":   filepath.Join("all", "tls"),
		"unlisted.example":    "tls",
		"star.listed.example": "tls",
	} {
		pair := newTestTlsPair(t, strings.Replace(resourceName, "star.", "*.", 1))
		resourceNamePairs[resourceName] = pair
		writeTestTlsPairLocation(t, filepath.Join(vaultRoot, directory, resourceName), resourceName, pair, true, true)
	}
	allowedHosts := map[string]bool{
		"exact.example":       true,
		"192.0.2.1":           true,
		"name.listed.example": true,
		"*.one.example":       true,
		"**.any.example":      true,
	}
	longestHostName := strings.Repeat("a", 253-len(".one.example")) + ".one.example"
	connect.AssertEqual(t, len(longestHostName), 253)
	nameForms := []struct {
		hostName string
		// empty for an error
		resourceName string
	}{
		{hostName: "exact.example", resourceName: "exact.example"},
		{hostName: "EXACT.example"},
		{hostName: "exact.example."},
		{hostName: "name.exact.example"},
		{hostName: "unlisted.example"},
		{hostName: "name.listed.example", resourceName: "star.listed.example"},
		{hostName: "other.listed.example"},
		{hostName: "name.one.example", resourceName: "star.one.example"},
		{hostName: "NAME.one.example", resourceName: "star.one.example"},
		{hostName: "own.one.example", resourceName: "own.one.example"},
		{hostName: "OWN.one.example", resourceName: "star.one.example"},
		{hostName: longestHostName, resourceName: "star.one.example"},
		{hostName: "name.ONE.example"},
		{hostName: "name.one.example."},
		{hostName: "one.example"},
		{hostName: ".one.example", resourceName: "star.one.example"},
		{hostName: "*.one.example", resourceName: "star.one.example"},
		{hostName: "deep.name.one.example"},
		{hostName: "name.any.example", resourceName: "star.any.example"},
		{hostName: "name.a.any.example", resourceName: "star.a.any.example"},
		{hostName: "name.A.any.example"},
		{hostName: "own.b.any.example", resourceName: "own.b.any.example"},
		{hostName: "name.b.any.example"},
		{hostName: "any.example"},
		{hostName: "192.0.2.1", resourceName: "192.0.2.1"},
		{hostName: "192.0.2.2"},
		{hostName: "2001:db8::1"},
		{hostName: "example"},
		{hostName: "."},
		{hostName: ""},
	}
	requireCertificate := func(transportTls *TransportTls, hostName string, resourceName string) {
		t.Helper()
		if resourceName != "" {
			requireTestTlsLeaf(t, transportTls, hostName, resourceNamePairs[resourceName].certificateDerBytes)
		} else if tlsConfig, err := transportTls.GetTlsConfig(hostName); err == nil || tlsConfig != nil {
			t.Fatalf("%q has a certificate", hostName)
		}
	}
	// each as the first name asked for, and then twice in each order
	for _, nameForm := range nameForms {
		requireCertificate(NewTransportTls(allowedHosts, DefaultTransportTlsSettings()), nameForm.hostName, nameForm.resourceName)
	}
	transportTls := NewTransportTls(allowedHosts, DefaultTransportTlsSettings())
	for range 2 {
		for _, nameForm := range nameForms {
			requireCertificate(transportTls, nameForm.hostName, nameForm.resourceName)
		}
		slices.Reverse(nameForms)
	}

	// a hello without a name gets the default host's
	settings := DefaultTransportTlsSettings()
	settings.DefaultHostName = "192.0.2.1"
	tlsConfig, err := NewTransportTls(allowedHosts, settings).GetTlsConfigForClient(&tls.ClientHelloInfo{})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, tlsConfig.Certificates[0].Certificate[0], resourceNamePairs["192.0.2.1"].certificateDerBytes)
}

// Handshakes that run at once, from the first one on, are served the same
// certificate for every name of a wildcard, and each may change its config.
func TestTransportTlsServesHandshakesAtOnce(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	wildcardPair := newTestTlsPair(t, "*.wildcard.example")
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "tls", "star.wildcard.example"),
		"star.wildcard.example",
		wildcardPair,
		true,
		true,
	)
	transportTls := NewTransportTls(
		map[string]bool{"**.example": true},
		DefaultTransportTlsSettings(),
	)

	start := make(chan struct{})
	var handshakes sync.WaitGroup
	for i := range 8 {
		handshakes.Go(func() {
			<-start
			for j := range 32 {
				tlsConfig, err := transportTls.GetTlsConfig(fmt.Sprintf("name%d-%d.wildcard.example", i, j))
				if err != nil || !bytes.Equal(tlsConfig.Certificates[0].Certificate[0], wildcardPair.certificateDerBytes) {
					t.Errorf("name %d-%d of the wildcard: err = %v, or another certificate", i, j, err)
					return
				}
				tlsConfig.NextProtos = []string{fmt.Sprint(i)}
				if _, err := transportTls.GetTlsConfig(fmt.Sprintf("name%d.other%d.example", i, j)); err == nil {
					t.Errorf("name %d-%d without a pair has a certificate", i, j)
				}
			}
		})
	}
	close(start)
	handshakes.Wait()
}

// A server name of the longest dns name's length is served, and a longer one
// is not allowed, whatever the config's wildcards.
func TestTransportTlsServerNameIsNoLongerThanADnsName(t *testing.T) {
	vaultRoot := t.TempDir()
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", vaultRoot)
	baseName := strings.Repeat(strings.Repeat("b", 60)+".", 3) + "example"
	resourceName := "star." + baseName
	wildcardPair := newTestTlsPair(t, "*."+baseName)
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "tls", resourceName),
		resourceName,
		wildcardPair,
		true,
		true,
	)
	transportTls := NewTransportTls(
		map[string]bool{"**.example": true},
		DefaultTransportTlsSettings(),
	)

	longestHostName := strings.Repeat("a", 253-1-len(baseName)) + "." + baseName
	connect.AssertEqual(t, len(longestHostName), 253)
	requireTestTlsLeaf(t, transportTls, longestHostName, wildcardPair.certificateDerBytes)

	tlsConfig, err := transportTls.GetTlsConfig("a" + longestHostName)
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("err = %v; want not allowed", err)
	}
	connect.AssertEqual(t, tlsConfig, nil)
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
