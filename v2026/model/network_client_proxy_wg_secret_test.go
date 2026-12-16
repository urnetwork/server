package model

// The shared secret of a hosted proxy's WireGuard peer, without a database: how
// it is made, sealed, printed and put into a config.

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
)

// Replaces the signing secrets the sealing keys come from, for the rest of the
// test.
func setTestProxyWgSecretKeys(t testing.TB, signingSecrets ...string) {
	t.Helper()
	previousSecrets, previousKeys := proxySigningSecrets, proxyWgSecretKeys
	t.Cleanup(func() {
		proxySigningSecrets, proxyWgSecretKeys = previousSecrets, previousKeys
	})
	proxySigningSecrets = func() [][]byte {
		secrets := [][]byte{}
		for _, signingSecret := range signingSecrets {
			secrets = append(secrets, []byte(signingSecret))
		}
		return secrets
	}
	proxyWgSecretKeys = loadProxyWgSecretKeys
}

func newTestWgSecret(t testing.TB) WgSecret {
	t.Helper()
	secret, err := proxy.WgGenPresharedKeyString()
	if err != nil {
		t.Fatal(err)
	}
	return WgSecret(secret)
}

// A sealed secret opens for its own proxy and key and for nothing else, shows
// nothing of itself, and is sealed anew each time.
func TestProxyWgSecretSealOpensOnlyForItsPeer(t *testing.T) {
	setTestProxyWgSecretKeys(t, "synthetic-seal-secret")
	proxyId := server.NewId()
	secret := newTestWgSecret(t)
	sealed, err := sealProxyWgSecret(proxyId, "key-a", secret)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, secret.Reveal()) || !strings.HasPrefix(sealed, proxyWgSecretSealedPrefix) {
		t.Fatal("the sealed form shows the secret or lacks its prefix")
	}
	again, err := sealProxyWgSecret(proxyId, "key-a", secret)
	if err != nil || again == sealed {
		t.Fatalf("sealing twice gave the same value (%v)", err)
	}
	opened, err := openProxyWgSecret(proxyId, "key-a", sealed)
	if err != nil || opened != secret {
		t.Fatalf("the sealed secret did not open: %v", err)
	}

	tampered := []byte(sealed)
	tampered[len(tampered)-5] ^= 1
	for _, c := range []struct {
		name            string
		proxyId         server.Id
		clientPublicKey string
		sealed          string
	}{
		{name: "another proxy", proxyId: server.NewId(), clientPublicKey: "key-a", sealed: sealed},
		{name: "another key", proxyId: proxyId, clientPublicKey: "key-b", sealed: sealed},
		{name: "tampered", proxyId: proxyId, clientPublicKey: "key-a", sealed: string(tampered)},
		{name: "the secret itself", proxyId: proxyId, clientPublicKey: "key-a", sealed: secret.Reveal()},
		{name: "too short", proxyId: proxyId, clientPublicKey: "key-a", sealed: proxyWgSecretSealedPrefix + "AAAA"},
		{name: "empty", proxyId: proxyId, clientPublicKey: "key-a", sealed: ""},
	} {
		opened, err := openProxyWgSecret(c.proxyId, c.clientPublicKey, c.sealed)
		if err == nil || opened != "" {
			t.Errorf("%s opened", c.name)
			continue
		}
		if c.sealed != "" && strings.Contains(err.Error(), c.sealed) {
			t.Errorf("%s: the error quotes the value", c.name)
		}
	}
}

// The first signing secret seals and any one opens, so a new first secret keeps
// every stored one readable; without a secret nothing is sealed or opened.
func TestProxyWgSecretKeysFollowTheSigningSecrets(t *testing.T) {
	proxyId := server.NewId()
	secret := newTestWgSecret(t)
	setTestProxyWgSecretKeys(t, "synthetic-old")
	sealed, err := sealProxyWgSecret(proxyId, "key-a", secret)
	if err != nil {
		t.Fatal(err)
	}
	oldFingerprints, err := proxyWgSecretKeyFingerprints()
	if err != nil || len(oldFingerprints) != 1 {
		t.Fatalf("fingerprints = %v, %v", oldFingerprints, err)
	}

	setTestProxyWgSecretKeys(t, "synthetic-new", "synthetic-old")
	if opened, err := openProxyWgSecret(proxyId, "key-a", sealed); err != nil || opened != secret {
		t.Fatalf("a secret sealed under the second key did not open: %v", err)
	}
	fingerprints, err := proxyWgSecretKeyFingerprints()
	if err != nil || len(fingerprints) != 2 || fingerprints[0] == oldFingerprints[0] || fingerprints[1] != oldFingerprints[0] {
		t.Fatalf("fingerprints = %v, want the new key's then %v", fingerprints, oldFingerprints)
	}

	setTestProxyWgSecretKeys(t, "synthetic-new")
	if _, err := openProxyWgSecret(proxyId, "key-a", sealed); err == nil {
		t.Fatal("a secret sealed under a dropped key opened")
	}

	setTestProxyWgSecretKeys(t)
	if _, err := sealProxyWgSecret(proxyId, "key-a", secret); err == nil {
		t.Fatal("a secret was sealed without a key")
	}
	if _, err := proxyWgSecretKeyFingerprints(); err == nil {
		t.Fatal("a process without a key has fingerprints")
	}
}

// However a secret, a config or a result that holds one is printed, the secret,
// the private key and the config text stay out. Json, the answer itself, has
// them.
func TestProxyWgSecretNeverPrints(t *testing.T) {
	wgConfig, err := newProxyWgConfig("proxy.example", 8084, "server-key", Ipv4ToInt(netip.MustParseAddr("10.66.1.2")), true)
	if err != nil {
		t.Fatal(err)
	}
	result := ProxyWgConfigResult{WgConfig: wgConfig}
	peer := ProxyWgPeer{ClientPublicKey: wgConfig.ClientPublicKey, Preshared: true, PresharedKey: wgConfig.PresharedKey}
	proxyClient := ProxyClient{AuthToken: "synthetic-auth-token", WgConfig: wgConfig, wgPeers: []*ProxyWgPeer{&peer}}
	proxyResult := ProxyConfigResult{ProxyClient: proxyClient}
	authResult := AuthNetworkClientResult{ProxyConfigResult: &proxyResult}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		for _, value := range []any{
			wgConfig.PresharedKey, *wgConfig, wgConfig, result, &result, peer, &peer, proxyClient, &proxyClient,
			proxyResult, &proxyResult, authResult, &authResult, []*ProxyClient{&proxyClient}, map[string]ProxyClient{"a": proxyClient},
		} {
			printed := fmt.Sprintf(format, value)
			for name, hidden := range map[string]string{
				"secret":        wgConfig.PresharedKey.Reveal(),
				"secret in hex": fmt.Sprintf("%x", wgConfig.PresharedKey.Reveal()),
				"private key":   wgConfig.ClientPrivateKey,
				"auth token":    "synthetic-auth-token",
			} {
				if strings.Contains(printed, hidden) {
					t.Errorf("%s of %T prints the %s", format, value, name)
				}
			}
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		WgConfig struct {
			PresharedKey string `json:"preshared_key"`
		} `json:"wg_config"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.WgConfig.PresharedKey != wgConfig.PresharedKey.Reveal() {
		t.Fatalf("the answer's json lacks the secret (%v)", err)
	}
}

// The config has the PresharedKey line, with the secret, in its [Peer] section
// exactly when there is a secret; the rest of it is the same either way.
func TestProxyWgConfigTextHasTheSecretExactlyWhenThereIsOne(t *testing.T) {
	clientIpv4 := Ipv4ToInt(netip.MustParseAddr("10.66.1.2"))
	with, err := newProxyWgConfig("proxy.example", 8084, "server-key", clientIpv4, true)
	if err != nil {
		t.Fatal(err)
	}
	without, err := newProxyWgConfig("proxy.example", 8084, "server-key", clientIpv4, false)
	if err != nil {
		t.Fatal(err)
	}
	if without.PresharedKey != "" || without.HasPresharedKey || strings.Contains(without.Config, "PresharedKey") {
		t.Fatalf("a config without a secret names one:\n%s", without.Config)
	}
	wantWithout := "# URnetwork WireGuard config\n" +
		"# The tunnel ends on URnetwork's servers and has no sealed session.\n" +
		"# Where a device can run the URnetwork app, the app is the most private path.\n" +
		"\n" +
		"[Interface]\n" +
		"PrivateKey = " + without.ClientPrivateKey + "\n" +
		"Address = 10.66.1.2/32\n" +
		"DNS = 1.1.1.1\n" +
		"\n" +
		"[Peer]\n" +
		"PublicKey = server-key\n" +
		"Endpoint = proxy.example:8084\n" +
		"AllowedIPs = 0.0.0.0/0\n" +
		"PersistentKeepalive = 25"
	if without.Config != wantWithout {
		t.Fatalf("the config without a secret changed:\n%s", without.Config)
	}

	if !with.HasPresharedKey || with.PresharedKey == "" {
		t.Fatal("the config with a secret has none")
	}
	raw, err := base64.StdEncoding.DecodeString(with.PresharedKey.Reveal())
	if err != nil || len(raw) != 32 || bytes.Equal(raw, make([]byte, 32)) {
		t.Fatalf("the secret is not 32 random bytes (%d, %v)", len(raw), err)
	}
	line := "PresharedKey = " + with.PresharedKey.Reveal() + "\n"
	if strings.Count(with.Config, "PresharedKey") != 1 || !strings.Contains(with.Config, "PublicKey = server-key\n"+line+"Endpoint = ") {
		t.Fatalf("the secret is not one line of the [Peer] section:\n%s", with.Config)
	}
	if strings.Index(with.Config, line) < strings.Index(with.Config, "[Peer]") {
		t.Fatal("the secret is in the [Interface] section")
	}
	stripped := strings.Replace(with.Config, line, "", 1)
	stripped = strings.Replace(stripped, with.ClientPrivateKey, without.ClientPrivateKey, 1)
	if stripped != without.Config {
		t.Fatal("the secret changes more of the config than its line")
	}
	if with.PresharedKey == newTestWgSecret(t) {
		t.Fatal("two secrets are the same")
	}
}

// The keys and the secret of a config come from crypto/rand alone.
func TestProxyWgConfigReadsCryptoRand(t *testing.T) {
	previous := cryptorand.Reader
	cryptorand.Reader = bytes.NewReader(bytes.Repeat([]byte{0x5a}, 64))
	wgConfig, err := newProxyWgConfig("proxy.example", 8084, "server-key", 0, true)
	cryptorand.Reader = previous
	if err != nil {
		t.Fatal(err)
	}
	want := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x5a}, 32))
	if wgConfig.PresharedKey.Reveal() != want {
		t.Fatal("the secret is not what crypto/rand gave")
	}
}

// The stored json of a proxy whose config has a secret keeps no part of the
// config; that of one without keeps it whole, as before.
func TestProxyClientStoredJsonLeavesAConfigWithASecretOut(t *testing.T) {
	with, err := newProxyWgConfig("proxy.example", 8084, "server-key", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	without, err := newProxyWgConfig("proxy.example", 8084, "server-key", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	proxyClient := &ProxyClient{ProxyId: server.NewId(), WgConfig: with}
	stored, err := proxyClientStoredJson(proxyClient)
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{with.PresharedKey.Reveal(), with.ClientPrivateKey, "PresharedKey"} {
		if strings.Contains(string(stored), hidden) {
			t.Fatalf("the stored json holds %q", hidden)
		}
	}
	parsed, err := parseProxyClientJson(string(stored))
	if err != nil || parsed.WgConfig != nil || parsed.ProxyId != proxyClient.ProxyId {
		t.Fatalf("the stored json = %s (%v)", stored, err)
	}
	if proxyClient.WgConfig != with {
		t.Fatal("storing changed the proxy client")
	}

	stored, err = proxyClientStoredJson(&ProxyClient{WgConfig: without})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err = parseProxyClientJson(string(stored))
	if err != nil || parsed.WgConfig == nil || parsed.WgConfig.Config != without.Config || parsed.WgConfig.ClientPrivateKey != without.ClientPrivateKey {
		t.Fatalf("a config without a secret is not stored whole (%v)", err)
	}
}

// A host adds the live peers of a read, the json's peer when a read found none,
// and nothing for a proxy that was not read: never a peer whose state it does
// not know.
func TestProxyClientHostWgPeers(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	before, after := now.Add(-time.Second), now.Add(time.Hour)
	current := &ProxyWgPeer{ClientPublicKey: "current", Preshared: true, PresharedKey: "synthetic"}
	live := &ProxyWgPeer{ClientPublicKey: "previous", ExpireTime: &after}
	ended := &ProxyWgPeer{ClientPublicKey: "ended", ExpireTime: &before}
	atNow := &ProxyWgPeer{ClientPublicKey: "at-now", ExpireTime: &now}
	wgConfig := &WgConfig{ClientPublicKey: "json", ClientIpv4: netip.MustParseAddr("10.66.1.2"), ProxyPublicKey: "server-key"}

	publicKeys := func(proxyClient *ProxyClient) string {
		names := []string{}
		for _, peer := range proxyClient.HostWgPeers(now) {
			names = append(names, peer.ClientPublicKey)
		}
		return strings.Join(names, ",")
	}
	for _, c := range []struct {
		name        string
		proxyClient *ProxyClient
		want        string
	}{
		{name: "not read", proxyClient: &ProxyClient{WgConfig: wgConfig}, want: ""},
		{name: "no wireguard", proxyClient: Testing_NewProxyClientWithWgPeers(ProxyClient{}, now), want: ""},
		{name: "the json's", proxyClient: Testing_NewProxyClientWithWgPeers(ProxyClient{WgConfig: wgConfig}, now), want: "json"},
		{name: "current only", proxyClient: Testing_NewProxyClientWithWgPeers(ProxyClient{}, now, current), want: "current"},
		// the json's config was replaced: its own row says whether it works
		{name: "both, not the json's", proxyClient: Testing_NewProxyClientWithWgPeers(ProxyClient{WgConfig: wgConfig}, now, current, live), want: "current,previous"},
		{name: "ended", proxyClient: Testing_NewProxyClientWithWgPeers(ProxyClient{WgConfig: wgConfig}, now, current, ended, atNow), want: "current"},
	} {
		if got := publicKeys(c.proxyClient); got != c.want {
			t.Errorf("%s: peers %q, want %q", c.name, got, c.want)
		}
	}

	if current.SecretUnreadable() || live.SecretUnreadable() || !(&ProxyWgPeer{Preshared: true}).SecretUnreadable() {
		t.Fatal("only a peer that has a secret which did not open is unreadable")
	}
}

// The switch is always by default: a proxy.yml without it gives every new
// config a secret (owner, 2026-12-09). A value it does not know, a yaml bool
// included, is off.
func TestGetProxyWgSecretMode(t *testing.T) {
	for _, c := range []struct {
		resource string
		want     ProxyWgSecretMode
	}{
		{resource: "{}\n", want: ProxyWgSecretModeAlways},
		{resource: "wg_peers_on_demand: true\n", want: ProxyWgSecretModeAlways},
		{resource: "wg_preshared_key: asked\n", want: ProxyWgSecretModeAsked},
		{resource: "wg_preshared_key: always\n", want: ProxyWgSecretModeAlways},
		{resource: "wg_preshared_key: off\n", want: ProxyWgSecretModeOff},
		{resource: "wg_preshared_key: 'off'\n", want: ProxyWgSecretModeOff},
		{resource: "wg_preshared_key: false\n", want: ProxyWgSecretModeOff},
		{resource: "wg_preshared_key: true\n", want: ProxyWgSecretModeOff},
		{resource: "wg_preshared_key: alway\n", want: ProxyWgSecretModeOff},
		{resource: "wg_preshared_key:\n", want: ProxyWgSecretModeOff},
		{resource: "wg_preshared_key: [\n", want: ProxyWgSecretModeOff},
	} {
		pop := server.Config.PushSimpleResource("proxy.yml", []byte(c.resource))
		if mode := GetProxyWgSecretMode(); mode != c.want {
			t.Errorf("%q: mode %s, want %s", c.resource, mode, c.want)
		}
		pop()
	}
}

// Every settings call gives a new object with the approved values.
func TestDefaultProxyWgSettings(t *testing.T) {
	first, second := DefaultProxyWgSettings(), DefaultProxyWgSettings()
	if first == second {
		t.Fatal("two calls share an object")
	}
	if first.PreviousPeerTimeout != 30*24*time.Hour || first.NewConfigMinInterval != time.Minute || first.NewConfigsPerDay != 20 {
		t.Fatalf("settings = %+v", first)
	}
	if first.HostCapabilityTtl < 2*first.HostCapabilityInterval {
		t.Fatal("one lost renewal takes a live block out")
	}
}

// The counter pushes as a process pushes it: a label the push reserves would stop
// every metric of the process (server.StatsPushReservedLabelNames).
func TestProxyWgMetricsPushUnderStatsPushGrouping(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(proxyWgConfigRequestsCounter)
	proxyWgConfigRequestsCounter.WithLabelValues("push-labels-test", "yes", "ok").Inc()
	defer proxyWgConfigRequestsCounter.DeleteLabelValues("push-labels-test", "yes", "ok")
	pushServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer pushServer.Close()
	// the job is the push client's own label; every other reserved name groups
	pusher := push.New(pushServer.URL, "api").Gatherer(registry)
	for _, labelName := range server.StatsPushReservedLabelNames() {
		if labelName != "job" {
			pusher = pusher.Grouping(labelName, "test")
		}
	}
	if err := pusher.Push(); err != nil {
		t.Fatal(err)
	}
}
