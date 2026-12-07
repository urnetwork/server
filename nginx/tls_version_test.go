package nginx

// TLS 1.3 only (tls_settings.go): with the default settings, a client that
// offers nothing newer than TLS 1.2 is refused with a protocol_version alert
// on every name and on the default server. ApiTakesTls12 keeps TLS 1.2 on
// every api name, and without it, while Tls12Paths lists a path, the api's
// env names are the one place TLS 1.2 still works.

import (
	"crypto/tls"
	"maps"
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

// With ApiTakesTls12, the settings connect's front runs with for now, every
// name of the api, test-api.service.example, test-api.other.example,
// api.service.example and its redirect alias old-api.service.example, takes
// a TLS 1.2 client and a TLS 1.3 one; every other name, connect's and mcp's
// included, the lb's, the default server and an unknown name still refuse
// TLS 1.2. Before the change the api's names refused it too.
func TestTlsConfigTakesTls12OnEveryApiNameForNow(t *testing.T) {
	vault := newTestTlsVault(t)
	settings := DefaultTlsSettings()
	settings.ApiTakesTls12 = true
	settings.Tls12Paths = []string{"/pay/example-notification"}
	tlsConfig, _ := vault.newTlsConfigs(t, settings)
	listener := listenTestTls(t, tlsConfig)
	newClientConfig := func(serverName string, maxVersion uint16) *tls.Config {
		return &tls.Config{
			ServerName: serverName,
			RootCAs:    vault.authority.pool(),
			// the default server's certificate names neither
			InsecureSkipVerify: serverName == "" || serverName == "nope.example",
			MaxVersion:         maxVersion,
		}
	}

	for _, serverName := range []string{"api.service.example", "test-api.service.example", "test-api.other.example", "old-api.service.example"} {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			state, err := listener.exchange(t, newClientConfig(serverName, version))
			if err != nil {
				t.Fatalf("%q: version %#x: %v", serverName, version, err)
			}
			if state.Version != version {
				t.Errorf("%q: version %#x negotiated %#x", serverName, version, state.Version)
			}
		}
	}
	for _, serverName := range []string{"connect.service.example", "g1.connect.service.example", "test-connect.service.example", "mcp.service.example", "test-mcp.service.example", "test-lb.service.example", "", "nope.example"} {
		state, err := listener.exchange(t, newClientConfig(serverName, tls.VersionTLS12))
		if err == nil {
			t.Errorf("%q: a TLS 1.2 client negotiated %#x on a name not the api's", serverName, state.Version)
		} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
			t.Errorf("%q: refused with %v, want a protocol_version alert", serverName, err)
		}
	}
}

// With Tls12Paths, the api's env names, test-api.service.example and
// test-api.other.example, take a TLS 1.2 client, with an ECDHE AES-GCM suite
// of the settings, and a TLS 1.3 one; every other name, the api's own name
// included, and the default server still refuse TLS 1.2. Before the change
// the api's env names refused it too.
func TestTlsConfigTakesTls12OnlyOnTheApiEnvNames(t *testing.T) {
	vault := newTestTlsVault(t)
	settings := DefaultTlsSettings()
	settings.Tls12Paths = []string{"/pay/example-notification"}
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

	for _, serverName := range []string{"test-api.service.example", "test-api.other.example"} {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			state, err := listener.exchange(t, newClientConfig(serverName, version))
			if err != nil {
				t.Fatalf("%q: version %#x: %v", serverName, version, err)
			}
			if state.Version != version {
				t.Errorf("%q: version %#x negotiated %#x", serverName, version, state.Version)
			}
			if version == tls.VersionTLS12 && !slices.Contains(settings.CipherSuites, state.CipherSuite) {
				t.Errorf("%q: TLS 1.2 negotiated %s, not a suite of the settings", serverName, tls.CipherSuiteName(state.CipherSuite))
			}
		}
	}
	for _, serverName := range []string{"api.service.example", "connect.service.example", "test-connect.service.example", "mcp.service.example", "test-mcp.service.example", "test-lb.service.example", ""} {
		state, err := listener.exchange(t, newClientConfig(serverName, tls.VersionTLS12))
		if err == nil {
			t.Errorf("%q: a TLS 1.2 client negotiated %#x on a name not the api's env name", serverName, state.Version)
		} else if !strings.Contains(err.Error(), testTlsProtocolVersionAlert) {
			t.Errorf("%q: refused with %v, want a protocol_version alert", serverName, err)
		}
	}
}

// The TLS 1.2 names: every name of the api while ApiTakesTls12 is set;
// otherwise the api service's env names, <env>-<api service>.<domain> for
// each domain where the api serves one as an exact name, and only while
// Tls12Paths lists a path.
func TestTls12NamesAreTheApisNames(t *testing.T) {
	routeTable, err := ParseRouteTable(routeFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	settings := DefaultTlsSettings()
	if tls12Names := tls12NamesOf(routeTable, newNameMatcher(routeTable), settings); len(tls12Names) != 0 {
		t.Errorf("without TLS 1.2 paths the TLS 1.2 names are %v, want none", tls12Names)
	}

	settings.Tls12Paths = []string{"/pay/example-notification"}
	tls12Names := tls12NamesOf(routeTable, newNameMatcher(routeTable), settings)
	if want := map[string]bool{"test-api.service.example": true, "test-api.other.example": true}; !maps.Equal(tls12Names, want) {
		t.Errorf("the TLS 1.2 names are %v, want %v", tls12Names, want)
	}

	// while every api name takes TLS 1.2, they all do, its redirect alias
	// included, and no name of another service
	settings.ApiTakesTls12 = true
	tls12Names = tls12NamesOf(routeTable, newNameMatcher(routeTable), settings)
	if want := map[string]bool{"api.service.example": true, "test-api.service.example": true, "test-api.other.example": true, "old-api.service.example": true}; !maps.Equal(tls12Names, want) {
		t.Errorf("with ApiTakesTls12 the TLS 1.2 names are %v, want %v", tls12Names, want)
	}
	settings.ApiTakesTls12 = false

	// a domain where the api serves no env name of its own adds none
	apiService := routeTable.ApiService()
	apiService.Names = slices.DeleteFunc(slices.Clone(apiService.Names), func(name string) bool {
		return name == "test-api.other.example"
	})
	tls12Names = tls12NamesOf(routeTable, newNameMatcher(routeTable), settings)
	if want := map[string]bool{"test-api.service.example": true}; !maps.Equal(tls12Names, want) {
		t.Errorf("with test-api.other.example not served the TLS 1.2 names are %v, want %v", tls12Names, want)
	}
}

// A TLS 1.2 path must start with /, as a request's path does.
func TestCheckTls12PathsRefusesAPathWithoutASlash(t *testing.T) {
	cases := []struct {
		tls12Paths []string
		refused    bool
	}{
		{tls12Paths: nil, refused: false},
		{tls12Paths: []string{"/pay/example-notification", "/apple/example"}, refused: false},
		{tls12Paths: []string{"pay/example-notification"}, refused: true},
		{tls12Paths: []string{"/pay/example-notification", ""}, refused: true},
	}
	for _, c := range cases {
		if err := checkTls12Paths(c.tls12Paths); (err != nil) != c.refused {
			t.Errorf("%q: %v, want refused %v", c.tls12Paths, err, c.refused)
		}
	}
}
