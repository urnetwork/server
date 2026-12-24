package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/proxy/v2026"
)

// The OpenVPN rows in the runner, against a stand-in api: the second proxy,
// its two profiles, the unavailable answer, cleanup by revoke and removal,
// the overlap's order, and redaction.

const (
	openVPNFakeClientID    = "openvpn-client-id-secret"
	openVPNFakeClientJWT   = "openvpn-client-jwt-secret"
	openVPNFakeToken       = "openvpn-proxy-token-secret"
	openVPNFakeUDPProfile  = "0193d6b4-0000-7000-8000-00000000aaaa"
	openVPNFakeTCPProfile  = "0193d6b4-0000-7000-8000-00000000bbbb"
	openVPNFakeUnavailable = "No proxy host can serve OpenVPN right now. Try again in a few minutes."
)

// openVPNFakeAPI answers the calls the runner makes, and records them.
type openVPNFakeAPI struct {
	t *testing.T
	// the OpenVPN create answers that no proxy host serves OpenVPN
	unavailable bool
	// the profile route answers that the proxy's host does not serve it
	tcpUnavailable bool
	// the revoke names only the first profile
	partialRevoke bool

	lock    sync.Mutex
	paths   []string
	bodies  map[string][]map[string]any
	removed []string
}

func newOpenVPNFakeAPI(t *testing.T) *openVPNFakeAPI {
	return &openVPNFakeAPI{t: t, bodies: map[string][]map[string]any{}}
}

func openVPNFakeProfile(profileID string, transport string) map[string]any {
	return map[string]any{
		"profile_id":       profileID,
		"server_name":      "proxy.example",
		"port":             7134,
		"transport":        transport,
		"create_time":      "2026-12-12T00:00:00Z",
		"ovpn":             "# URnetwork OpenVPN profile " + profileID + "\nclient\nremote proxy.example 7134\n<key>\nkey-" + transport + "-secret\n</key>\n",
		"ca_cert":          "ca-" + transport + "-secret",
		"client_cert":      "cert-" + transport + "-secret",
		"client_key":       "key-" + transport + "-secret",
		"tls_crypt_v2_key": "tls-crypt-v2-" + transport + "-secret",
		"verify_x509_name": proxy.OpenVpnServerName,
		"data_cipher":      proxy.OpenVpnDataCipher,
		"tls_version_min":  "1.3",
	}
}

func (a *openVPNFakeAPI) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	var body map[string]any
	if request.Body != nil {
		_ = json.NewDecoder(request.Body).Decode(&body)
	}
	a.lock.Lock()
	a.paths = append(a.paths, request.URL.Path)
	a.bodies[request.URL.Path] = append(a.bodies[request.URL.Path], body)
	a.lock.Unlock()
	w.Header().Set("Content-Type", "application/json")
	write := func(value any) {
		if err := json.NewEncoder(w).Encode(value); err != nil {
			a.t.Errorf("encode: %v", err)
		}
	}
	switch request.URL.Path {
	case "/auth/login-with-password":
		write(map[string]any{"network": map[string]any{"by_jwt": "network-jwt-secret"}})
	case "/network/auth-client":
		proxyConfig, _ := body["proxy_config"].(map[string]any)
		if enabled, _ := proxyConfig["enable_openvpn"].(bool); !enabled {
			write(map[string]any{
				"client_id": "client-id-secret",
				"proxy_config_result": map[string]any{
					"auth_token":      "proxy-token-secret",
					"proxy_host":      "proxy.example",
					"block":           "g7",
					"http_proxy_url":  "http://proxy.example:8081",
					"socks_proxy_url": "socks5h://proxy.example:8080",
				},
			})
			return
		}
		if a.unavailable {
			write(map[string]any{"error": map[string]any{"message": openVPNFakeUnavailable, "openvpn_unavailable": true}})
			return
		}
		write(map[string]any{
			"client_id":     openVPNFakeClientID,
			"by_client_jwt": openVPNFakeClientJWT,
			"proxy_config_result": map[string]any{
				"auth_token":      openVPNFakeToken,
				"proxy_host":      "proxy.example",
				"block":           "g8",
				"http_proxy_url":  "http://proxy.example:9081",
				"socks_proxy_url": "socks5h://proxy.example:9080",
				"openvpn_profile": openVPNFakeProfile(openVPNFakeUDPProfile, proxy.OpenVpnTransportUdp),
			},
		})
	case "/network/proxy/openvpn-profile":
		if a.tcpUnavailable {
			write(map[string]any{"error": map[string]any{"message": "This proxy's host cannot serve OpenVPN right now.", "unavailable": true}})
			return
		}
		write(map[string]any{"openvpn_profile": openVPNFakeProfile(openVPNFakeTCPProfile, proxy.OpenVpnTransportTcp)})
	case "/network/proxy/openvpn-profile/revoke":
		revoked := []string{openVPNFakeUDPProfile, openVPNFakeTCPProfile}
		if a.partialRevoke {
			revoked = revoked[:1]
		}
		write(map[string]any{"revoked_profile_ids": revoked})
	case "/network/remove-client":
		clientID, _ := body["client_id"].(string)
		a.lock.Lock()
		a.removed = append(a.removed, clientID)
		a.lock.Unlock()
		write(map[string]any{})
	default:
		http.NotFound(w, request)
	}
}

func (a *openVPNFakeAPI) calls() ([]string, map[string][]map[string]any, []string) {
	a.lock.Lock()
	defer a.lock.Unlock()
	return append([]string(nil), a.paths...), a.bodies, append([]string(nil), a.removed...)
}

// openVPNFakeProxy names the proxy a probe factory is given.
func openVPNFakeProxy(config *proxyConfigResult) string {
	if config.AuthToken == openVPNFakeToken {
		return "openvpn-proxy"
	}
	return "first-proxy"
}

func runOpenVPNFake(t *testing.T, api *openVPNFakeAPI, opts Options, probes protocolProbeFactory) ([]Result, string) {
	t.Helper()
	server := httptest.NewServer(api)
	defer server.Close()
	var progressLock sync.Mutex
	var progress []string
	opts.APIURL = server.URL
	opts.TargetURL = server.URL + "/target"
	opts.CredentialsPath = "injected"
	opts.Repeat = 1
	opts.OpenVPN = true
	opts.Progress = func(message string) {
		progressLock.Lock()
		defer progressLock.Unlock()
		progress = append(progress, message)
	}
	results := runWithDependencies(context.Background(), opts, runDependencies{
		credentials: &credentials{user: "user@example.invalid", password: "password-secret"},
		httpClient:  server.Client(),
		probes:      probes,
	})
	progressLock.Lock()
	defer progressLock.Unlock()
	return results, strings.Join(progress, "\n")
}

var openVPNFakeSecrets = []string{
	"network-jwt-secret", "client-id-secret", "proxy-token-secret",
	openVPNFakeClientID, openVPNFakeClientJWT, openVPNFakeToken,
	openVPNFakeUDPProfile, openVPNFakeTCPProfile,
	"key-udp-secret", "key-tcp-secret", "tls-crypt-v2-udp-secret", "tls-crypt-v2-tcp-secret",
	"cert-udp-secret", "ca-tcp-secret",
}

func assertOpenVPNFakeRedacted(t *testing.T, results []Result, progress string) {
	t.Helper()
	for _, secret := range openVPNFakeSecrets {
		for _, result := range results {
			if strings.Contains(result.Detail, secret) {
				t.Fatalf("%s detail leaked %q: %s", result.Case, secret, result.Detail)
			}
		}
		if strings.Contains(progress, secret) {
			t.Fatalf("progress leaked %q", secret)
		}
	}
}

// The OpenVPN rows run on their own proxy, created with enable_openvpn and a
// UDP profile, given a TCP profile through the profile route; cleanup revokes
// both profiles and removes both proxies.
func TestRunOpenVPNRowsRunOnASecondProxyAndCleanUp(t *testing.T) {
	api := newOpenVPNFakeAPI(t)
	var lock sync.Mutex
	ran := map[string]bool{}
	results, progress := runOpenVPNFake(t, api, Options{}, func(config *proxyConfigResult) map[string]protocolProbe {
		probes := map[string]protocolProbe{}
		for _, name := range append(append([]string(nil), protocolNames...), openVPNProtocolNames...) {
			key := openVPNFakeProxy(config) + "/" + name
			probes[name] = func(context.Context) error {
				lock.Lock()
				ran[key] = true
				lock.Unlock()
				if strings.HasPrefix(name, "openvpn-") {
					profile := config.openVPNProfiles[openVPNRowTransport(name)]
					if profile == nil || profile.Transport != openVPNRowTransport(name) {
						return errors.New("the OpenVPN probe got no profile of its transport")
					}
				}
				return nil
			}
		}
		return probes
	})
	var names []string
	for _, result := range results {
		names = append(names, result.Case)
		if result.Status != "PASS" {
			t.Fatalf("%s = %s: %s", result.Case, result.Status, result.Detail)
		}
	}
	if strings.Join(names, ",") != "socks,http,wireguard,openvpn-udp,openvpn-tcp" {
		t.Fatalf("rows = %v", names)
	}
	if !strings.Contains(assertResult(t, results, "openvpn-tcp", "PASS").Detail, "through userspace OpenVPN over TCP") {
		t.Fatal("the OpenVPN row's detail does not name its path")
	}
	for _, key := range []string{"first-proxy/http", "first-proxy/socks", "first-proxy/wireguard", "openvpn-proxy/openvpn-udp", "openvpn-proxy/openvpn-tcp"} {
		if !ran[key] {
			t.Fatalf("%s did not run: %v", key, ran)
		}
	}
	for _, key := range []string{"first-proxy/openvpn-udp", "openvpn-proxy/wireguard", "openvpn-proxy/http"} {
		if ran[key] {
			t.Fatalf("%s ran without the overlap", key)
		}
	}

	paths, bodies, removed := api.calls()
	want := []string{
		"/auth/login-with-password",
		"/network/auth-client",
		"/network/auth-client",
		"/network/proxy/openvpn-profile",
		"/network/remove-client",
		"/network/proxy/openvpn-profile/revoke",
		"/network/remove-client",
	}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("api calls = %v, want %v", paths, want)
	}
	create := bodies["/network/auth-client"][1]["proxy_config"].(map[string]any)
	if create["enable_openvpn"] != true || create["openvpn_transport"] != "udp" || create["enable_wg"] != nil {
		t.Fatalf("OpenVPN create = %v", create)
	}
	if first := bodies["/network/auth-client"][0]["proxy_config"].(map[string]any); first["enable_wg"] != true || first["enable_openvpn"] != nil {
		t.Fatalf("first proxy's create = %v", first)
	}
	if profile := bodies["/network/proxy/openvpn-profile"][0]; profile["client_id"] != openVPNFakeClientID || profile["transport"] != "tcp" || profile["revoke_previous"] != nil {
		t.Fatalf("profile route body = %v", profile)
	}
	if revoke := bodies["/network/proxy/openvpn-profile/revoke"][0]; revoke["client_id"] != openVPNFakeClientID || revoke["profile_id"] != nil {
		t.Fatalf("revoke body = %v", revoke)
	}
	if strings.Join(removed, ",") != "client-id-secret,"+openVPNFakeClientID {
		t.Fatalf("removed = %v", removed)
	}
	for _, milestone := range []string{
		"temporary OpenVPN client assigned to proxy host proxy.example block g8",
		"temporary OpenVPN client public ports http=9081 socks=9080 openvpn=7134",
		"openvpn-udp campaign passed",
		"openvpn-tcp campaign passed",
		"temporary client cleanup completed",
		"temporary OpenVPN client cleanup completed",
	} {
		if !strings.Contains(progress, milestone) {
			t.Fatalf("progress lacks %q:\n%s", milestone, progress)
		}
	}
	assertOpenVPNFakeRedacted(t, results, progress)
	if Failed(results) {
		t.Fatal("a passing campaign failed")
	}
}

// Before OpenVPN goes live the api answers that no proxy host serves it: the
// rows are SKIP with the answer, nothing is left to clean up, and the run
// does not fail. Required, the same answer fails the rows.
func TestRunOpenVPNUnavailableIsSkipUnlessRequired(t *testing.T) {
	for _, required := range []bool{false, true} {
		api := newOpenVPNFakeAPI(t)
		api.unavailable = true
		passing := func(*proxyConfigResult) map[string]protocolProbe {
			probes := map[string]protocolProbe{}
			for _, name := range protocolNames {
				probes[name] = func(context.Context) error { return nil }
			}
			for _, name := range openVPNProtocolNames {
				probes[name] = func(context.Context) error {
					t.Errorf("%s ran with OpenVPN unavailable", name)
					return nil
				}
			}
			return probes
		}
		results, progress := runOpenVPNFake(t, api, Options{RequireOpenVPN: required}, passing)
		for _, name := range protocolNames {
			assertResult(t, results, name, "PASS")
		}
		for _, name := range openVPNProtocolNames {
			if !required {
				result := assertResult(t, results, name, "SKIP")
				if !strings.HasPrefix(result.Detail, "unavailable: "+openVPNFakeUnavailable) {
					t.Fatalf("%s detail = %q", name, result.Detail)
				}
				continue
			}
			result := assertResult(t, results, name, "FAIL")
			if !strings.Contains(result.Detail, "OpenVPN is required, and the api answered unavailable: "+openVPNFakeUnavailable) {
				t.Fatalf("%s detail = %q", name, result.Detail)
			}
		}
		if Failed(results) != required {
			t.Fatalf("required=%t failed=%t", required, Failed(results))
		}
		paths, _, removed := api.calls()
		for _, path := range paths {
			if strings.HasPrefix(path, "/network/proxy/openvpn-profile") {
				t.Fatalf("an unavailable OpenVPN proxy got %s", path)
			}
		}
		if strings.Join(removed, ",") != "client-id-secret" {
			t.Fatalf("removed = %v", removed)
		}
		assertOpenVPNFakeRedacted(t, results, progress)
	}
}

// The TCP profile's host not serving OpenVPN skips that row alone; the UDP
// row runs, and its profile is still revoked.
func TestRunOpenVPNTCPProfileUnavailable(t *testing.T) {
	api := newOpenVPNFakeAPI(t)
	api.tcpUnavailable = true
	results, _ := runOpenVPNFake(t, api, Options{}, func(*proxyConfigResult) map[string]protocolProbe {
		probes := map[string]protocolProbe{}
		for _, name := range append(append([]string(nil), protocolNames...), openVPNProtocolNames...) {
			probes[name] = func(context.Context) error { return nil }
		}
		return probes
	})
	assertResult(t, results, "openvpn-udp", "PASS")
	if result := assertResult(t, results, "openvpn-tcp", "SKIP"); !strings.HasPrefix(result.Detail, "unavailable: This proxy's host cannot serve OpenVPN") {
		t.Fatalf("openvpn-tcp detail = %q", result.Detail)
	}
	paths, _, _ := api.calls()
	if !strings.Contains(strings.Join(paths, ","), "/network/proxy/openvpn-profile/revoke") {
		t.Fatalf("the UDP profile was not revoked: %v", paths)
	}
}

// A revoke that does not name every issued profile fails the OpenVPN rows,
// and the proxy is removed all the same.
func TestRunOpenVPNRevokeMustNameEveryProfile(t *testing.T) {
	api := newOpenVPNFakeAPI(t)
	api.partialRevoke = true
	results, _ := runOpenVPNFake(t, api, Options{}, func(*proxyConfigResult) map[string]protocolProbe {
		probes := map[string]protocolProbe{}
		for _, name := range append(append([]string(nil), protocolNames...), openVPNProtocolNames...) {
			probes[name] = func(context.Context) error { return nil }
		}
		return probes
	})
	for _, name := range protocolNames {
		assertResult(t, results, name, "PASS")
	}
	for _, name := range openVPNProtocolNames {
		if result := assertResult(t, results, name, "FAIL"); !strings.Contains(result.Detail, "revoke temporary OpenVPN profiles: the revoke named 1 of the 2 profiles issued") {
			t.Fatalf("%s detail = %q", name, result.Detail)
		}
	}
	if _, _, removed := api.calls(); strings.Join(removed, ",") != "client-id-secret,"+openVPNFakeClientID {
		t.Fatalf("removed = %v", removed)
	}
}

// What an OpenVPN campaign's failure says goes through the redactor: the
// profiles' ids, files and keys never reach a detail or progress.
func TestRunOpenVPNRedactsProfiles(t *testing.T) {
	api := newOpenVPNFakeAPI(t)
	results, progress := runOpenVPNFake(t, api, Options{}, func(config *proxyConfigResult) map[string]protocolProbe {
		probes := map[string]protocolProbe{}
		for _, name := range protocolNames {
			probes[name] = func(context.Context) error { return nil }
		}
		for _, name := range openVPNProtocolNames {
			probes[name] = func(context.Context) error {
				profile := config.openVPNProfiles[openVPNRowTransport(name)]
				return errors.New("leaked " + profile.ProfileID + " " + profile.Ovpn + " " + profile.ClientKey + " " + profile.TLSCryptV2Key + " " + profile.ClientCert + " " + profile.CACert + " " + config.AuthToken)
			}
		}
		return probes
	})
	for _, name := range openVPNProtocolNames {
		assertResult(t, results, name, "FAIL")
	}
	assertOpenVPNFakeRedacted(t, results, progress)
}

// In the overlap each OpenVPN transport in turn runs beside its own proxy's
// HTTP CONNECT and SOCKS5, while the first proxy's campaigns run; the two
// transports never run at once, since a proxy holds one OpenVPN tunnel.
func TestRunOverlapsOpenVPNTransportsInTurnWithTheirProxy(t *testing.T) {
	api := newOpenVPNFakeAPI(t)
	type interval struct {
		key        string
		start, end int
	}
	var lock sync.Mutex
	clock := 0
	var intervals []interval
	results, _ := runOpenVPNFake(t, api, Options{OverlapProtocols: true}, func(config *proxyConfigResult) map[string]protocolProbe {
		probes := map[string]protocolProbe{}
		for _, name := range append(append([]string(nil), protocolNames...), openVPNProtocolNames...) {
			key := openVPNFakeProxy(config) + "/" + name
			probes[name] = func(context.Context) error {
				lock.Lock()
				clock++
				index := len(intervals)
				intervals = append(intervals, interval{key: key, start: clock})
				lock.Unlock()
				// long enough that concurrent campaigns overlap on a busy host
				time.Sleep(200 * time.Millisecond)
				lock.Lock()
				clock++
				intervals[index].end = clock
				lock.Unlock()
				return nil
			}
		}
		return probes
	})
	for _, result := range results {
		if result.Status != "PASS" || !strings.Contains(result.Detail, "also passed while all proxy protocols overlapped") {
			t.Fatalf("%s = %s: %s", result.Case, result.Status, result.Detail)
		}
	}
	lock.Lock()
	defer lock.Unlock()
	overlaps := func(a, b interval) bool {
		return a.start < b.end && b.start < a.end
	}
	calls := map[string][]interval{}
	for _, call := range intervals {
		calls[call.key] = append(calls[call.key], call)
	}
	for _, key := range []string{"first-proxy/http", "first-proxy/socks", "first-proxy/wireguard", "openvpn-proxy/openvpn-udp", "openvpn-proxy/openvpn-tcp", "openvpn-proxy/http", "openvpn-proxy/socks"} {
		want := 2
		if len(calls[key]) != want {
			t.Fatalf("%s ran %d times, want %d: %v", key, len(calls[key]), want, intervals)
		}
	}
	for _, udp := range calls["openvpn-proxy/openvpn-udp"] {
		for _, tcp := range calls["openvpn-proxy/openvpn-tcp"] {
			if overlaps(udp, tcp) {
				t.Fatalf("the OpenVPN transports overlapped: %v", intervals)
			}
		}
	}
	for _, name := range openVPNProtocolNames {
		overlapping := calls["openvpn-proxy/"+name][1]
		for _, member := range []string{"openvpn-proxy/http", "openvpn-proxy/socks"} {
			beside := false
			for _, call := range calls[member] {
				beside = beside || overlaps(overlapping, call)
			}
			if !beside {
				t.Fatalf("%s's overlap ran without %s: %v", name, member, intervals)
			}
		}
	}
	if !overlaps(calls["openvpn-proxy/openvpn-udp"][1], calls["first-proxy/wireguard"][1]) {
		t.Fatalf("the OpenVPN overlap did not run beside the first proxy's: %v", intervals)
	}
}

// SKIP rows are written as they are, and are not failures.
func TestWriteResultsCarriesSkipRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.tsv")
	results := []Result{
		{Case: "wireguard", Status: "PASS", Detail: "complete"},
		{Case: "openvpn-udp", Status: "SKIP", Detail: "unavailable: " + openVPNFakeUnavailable + " (1/1 repetitions)"},
	}
	if err := WriteResults(path, results); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "server/proxy\topenvpn-udp\tSKIP\tunavailable: "+openVPNFakeUnavailable+" (1/1 repetitions)\n") {
		t.Fatalf("results = %q", data)
	}
	if Failed(results) {
		t.Fatal("a SKIP row failed the run")
	}
	if !Failed(append(results, Result{Case: "openvpn-tcp", Status: "FAIL", Detail: "x"})) {
		t.Fatal("a FAIL row did not fail the run")
	}
}
