package nginx

// TLS 1.3 only (tls_settings.go): with the default settings, a client that
// offers nothing newer than TLS 1.2 is refused with a protocol_version alert
// on every name and on the default server, and a name in Tls12Names is the
// one place TLS 1.2 still works.

import (
	"crypto/tls"
	"slices"
	"strings"
	"testing"
)

// The client error of a server's protocol_version alert.
const testTlsProtocolVersionAlert = "protocol version not supported"

// The default settings refuse a TLS 1.2 client on every class of name, on the
// default server and on a name the front doesn't serve, and take a TLS 1.3
// client on each. Before the change, the TLS 1.2 client got through
// everywhere.
func TestTlsConfigRefusesTls12ByDefault(t *testing.T) {
	vault := newTestTlsVault(t)
	tlsConfig, _ := vault.newTlsConfigs(t, DefaultTlsSettings())
	listener := listenTestTls(t, tlsConfig)
	serverNames := []string{
		"test-api.service.example",
		"api.service.example",
		"connect.service.example",
		"mcp.service.example",
		"test-lb.service.example",
		// the default server
		"",
		"nope.example",
	}
	for _, serverName := range serverNames {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			clientConfig := &tls.Config{
				ServerName: serverName,
				RootCAs:    vault.authority.pool(),
				// the default server's certificate names neither
				InsecureSkipVerify: serverName == "" || serverName == "nope.example",
				MaxVersion:         version,
			}
			state, err := listener.exchange(t, clientConfig)
			if version == tls.VersionTLS13 {
				if err != nil {
					t.Errorf("%q: a TLS 1.3 client was refused: %v", serverName, err)
				} else if state.Version != tls.VersionTLS13 {
					t.Errorf("%q: a TLS 1.3 client negotiated %#x", serverName, state.Version)
				}
				continue
			}
			if err == nil {
				t.Errorf("%q: a TLS 1.2 client negotiated %#x", serverName, state.Version)
			} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
				t.Errorf("%q: a TLS 1.2 client was refused with %v, want a protocol_version alert", serverName, err)
			}
		}
	}
}

// A name in Tls12Names takes a TLS 1.2 client, with an ECDHE AES-GCM suite of
// the settings, and a TLS 1.3 one; every other name, of the same service or
// another, and the default server still refuse TLS 1.2.
func TestTlsConfigTakesTls12OnlyOnTls12Names(t *testing.T) {
	vault := newTestTlsVault(t)
	settings := DefaultTlsSettings()
	settings.Tls12Names = []string{"test-api.service.example"}
	tlsConfig, _ := vault.newTlsConfigs(t, settings)
	listener := listenTestTls(t, tlsConfig)
	newClientConfig := func(serverName string, maxVersion uint16) *tls.Config {
		return &tls.Config{
			ServerName:         serverName,
			RootCAs:            vault.authority.pool(),
			InsecureSkipVerify: serverName == "",
			MaxVersion:         maxVersion,
		}
	}

	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		state, err := listener.exchange(t, newClientConfig("test-api.service.example", version))
		if err != nil {
			t.Fatalf("version %#x on the listed name: %v", version, err)
		}
		if state.Version != version {
			t.Errorf("version %#x on the listed name negotiated %#x", version, state.Version)
		}
		if version == tls.VersionTLS12 && !slices.Contains(settings.CipherSuites, state.CipherSuite) {
			t.Errorf("TLS 1.2 on the listed name negotiated %s, not a suite of the settings", tls.CipherSuiteName(state.CipherSuite))
		}
	}
	for _, serverName := range []string{"api.service.example", "test-api.other.example", "connect.service.example", ""} {
		state, err := listener.exchange(t, newClientConfig(serverName, tls.VersionTLS12))
		if err == nil {
			t.Errorf("%q: a TLS 1.2 client negotiated %#x on a name not listed", serverName, state.Version)
		} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
			t.Errorf("%q: refused with %v, want a protocol_version alert", serverName, err)
		}
	}
}

// Tls12Names must be served names, exactly as the route table lists them, so a
// misspelled name stops the front from being built instead of leaving its
// sender refused.
func TestCheckTls12NamesRefusesAnUnservedName(t *testing.T) {
	routeTable, err := ParseRouteTable(routeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	matcher := newNameMatcher(routeTable)
	cases := []struct {
		tls12Names []string
		refused    bool
	}{
		{tls12Names: nil, refused: false},
		{tls12Names: []string{"test-api.service.example"}, refused: false},
		{tls12Names: []string{"*.connect.service.example", "test-lb.service.example"}, refused: false},
		{tls12Names: []string{"nope.example"}, refused: true},
		{tls12Names: []string{"other.connect.service.example"}, refused: true},
		{tls12Names: []string{"test-api.service.example", "Test-Api.service.example"}, refused: true},
	}
	for _, c := range cases {
		err := checkTls12Names(c.tls12Names, matcher)
		if (err != nil) != c.refused {
			t.Errorf("%q: %v, want refused %v", c.tls12Names, err, c.refused)
		}
	}
}
