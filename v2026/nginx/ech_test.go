package nginx

// Tests of the front's ECH keys (ech.go) and their place in its TLS configs
// (tls.go): the key file's checks, the key set's advertised list, the vault
// layout, ECH handshakes over TCP and QUIC through the base configs,
// rejections under the public name with the retry configs, a rotation's
// overlap, a file with no keys, a front without the file, the config list
// header of the api names' responses, and the handshake counter.

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
)

// The synthetic public name the fixture's ECH keys publish.
const testEchPublicName = "public.ech-test.example"

// One generated ECH key in the file's form and its config.
type testEchFileKey struct {
	fileKey EchKeyFileKey
	config  []byte
}

// A new key for publicName with configId, advertised when retry is set.
func newTestEchFileKey(t *testing.T, configId uint8, publicName string, retry bool) *testEchFileKey {
	t.Helper()
	config, privateKey, err := connect.GenerateEchKey(configId, publicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	return &testEchFileKey{
		fileKey: EchKeyFileKey{
			Config:     base64.StdEncoding.EncodeToString(config),
			PrivateKey: base64.StdEncoding.EncodeToString(privateKey),
			Created:    time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(configId) * time.Hour),
			Retry:      retry,
		},
		config: config,
	}
}

// The config list of keys, in order.
func testEchConfigList(t *testing.T, keys ...*testEchFileKey) []byte {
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

// ech.yml's content for the public names and keys.
func testEchKeyFileBytes(t *testing.T, publicNames []string, keys ...*testEchFileKey) []byte {
	t.Helper()
	file := EchKeyFile{
		PublicNames: publicNames,
		Keys:        []EchKeyFileKey{},
	}
	for _, key := range keys {
		file.Keys = append(file.Keys, key.fileKey)
	}
	var b strings.Builder
	b.WriteString("public_names:\n")
	for _, publicName := range file.PublicNames {
		b.WriteString("  - " + publicName + "\n")
	}
	b.WriteString("keys:\n")
	for _, key := range file.Keys {
		b.WriteString("  - config: " + key.Config + "\n")
		b.WriteString("    private_key: " + key.PrivateKey + "\n")
		b.WriteString("    created: " + key.Created.Format(time.RFC3339) + "\n")
		b.WriteString("    retry: " + map[bool]string{true: "true", false: "false"}[key.Retry] + "\n")
	}
	return []byte(b.String())
}

// The key set of keys for the public name, its certificate issued by the
// fixture vault's authority.
func newTestEchKeySet(t *testing.T, vault *testTlsVault, keys ...*testEchFileKey) *EchKeySet {
	t.Helper()
	contents, err := ParseEchKeyFile(testEchKeyFileBytes(t, []string{testEchPublicName}, keys...))
	if err != nil {
		t.Fatal(err)
	}
	pair := vault.authority.issueValid(t, 50*24*time.Hour, testEchPublicName)
	keySet, err := NewEchKeySet(contents, map[string][]byte{testEchPublicName: pair.pemBytes}, map[string][]byte{testEchPublicName: pair.keyBytes})
	if err != nil {
		t.Fatal(err)
	}
	return keySet
}

// TLS settings serving keySet.
func testEchTlsSettings(keySet *EchKeySet) *TlsSettings {
	settings := DefaultTlsSettings()
	settings.Ech = keySet
	return settings
}

// A client config for an api name offering configList, trusting the
// fixture's authority as clients trust the pinned roots.
func testEchClientConfig(vault *testTlsVault, configList []byte, nextProtos ...string) *tls.Config {
	return &tls.Config{
		ServerName:                     "test-api.service.example",
		RootCAs:                        vault.authority.pool(),
		NextProtos:                     nextProtos,
		EncryptedClientHelloConfigList: configList,
	}
}

// A file with its keys parses; every malformed field is refused, naming the
// field and never quoting a key.
func TestParseEchKeyFileChecksEveryField(t *testing.T) {
	advertised := newTestEchFileKey(t, 1, testEchPublicName, true)
	accepted := newTestEchFileKey(t, 2, testEchPublicName, false)
	contents, err := ParseEchKeyFile(testEchKeyFileBytes(t, []string{testEchPublicName}, advertised, accepted))
	if err != nil {
		t.Fatal(err)
	}
	if len(contents.Keys) != 2 || !contents.Keys[0].Retry || contents.Keys[1].Retry || contents.Keys[0].Config.ConfigId != 1 {
		t.Fatalf("parsed %+v", contents.Keys)
	}
	if empty, err := ParseEchKeyFile(testEchKeyFileBytes(t, []string{testEchPublicName})); err != nil || len(empty.Keys) != 0 {
		t.Fatalf("a file with no keys: %+v, %v", empty, err)
	}

	otherNameKey := newTestEchFileKey(t, 3, "other.ech-test.example", true)
	sameIdKey := newTestEchFileKey(t, 1, testEchPublicName, false)
	mismatchedKey := newTestEchFileKey(t, 4, testEchPublicName, true)
	mismatchedKey.fileKey.PrivateKey = accepted.fileKey.PrivateKey
	undatedKey := newTestEchFileKey(t, 5, testEchPublicName, true)
	undatedKey.fileKey.Created = time.Time{}
	badBase64Key := newTestEchFileKey(t, 6, testEchPublicName, true)
	badBase64Key.fileKey.Config = "!" + badBase64Key.fileKey.Config
	tooMany := []*testEchFileKey{}
	for i := range echKeyMaxCount + 1 {
		tooMany = append(tooMany, newTestEchFileKey(t, uint8(10+i), testEchPublicName, false))
	}
	cases := []struct {
		description string
		raw         []byte
	}{
		{description: "unknown field", raw: append(testEchKeyFileBytes(t, []string{testEchPublicName}, advertised), []byte("extra: 1\n")...)},
		{description: "no public names", raw: testEchKeyFileBytes(t, nil, advertised)},
		{description: "uppercase public name", raw: testEchKeyFileBytes(t, []string{"Public.Ech-Test.example"})},
		{description: "undotted public name", raw: testEchKeyFileBytes(t, []string{"localhost"})},
		{description: "repeated public name", raw: testEchKeyFileBytes(t, []string{testEchPublicName, testEchPublicName})},
		{description: "unlisted public name", raw: testEchKeyFileBytes(t, []string{testEchPublicName}, otherNameKey)},
		{description: "repeated config id", raw: testEchKeyFileBytes(t, []string{testEchPublicName}, advertised, sameIdKey)},
		{description: "another key's private key", raw: testEchKeyFileBytes(t, []string{testEchPublicName}, mismatchedKey)},
		{description: "no created time", raw: testEchKeyFileBytes(t, []string{testEchPublicName}, undatedKey)},
		{description: "config not base64", raw: testEchKeyFileBytes(t, []string{testEchPublicName}, badBase64Key)},
		{description: "too many keys", raw: testEchKeyFileBytes(t, []string{testEchPublicName}, tooMany...)},
		{description: "two documents", raw: append(testEchKeyFileBytes(t, []string{testEchPublicName}), []byte("---\npublic_names: []\n")...)},
	}
	for _, c := range cases {
		_, err := ParseEchKeyFile(c.raw)
		if err == nil {
			t.Errorf("%s: parsed", c.description)
			continue
		}
		for _, key := range []*testEchFileKey{advertised, accepted, mismatchedKey} {
			if strings.Contains(err.Error(), key.fileKey.PrivateKey) || strings.Contains(err.Error(), key.fileKey.Config) {
				t.Errorf("%s: the error quotes a key: %s", c.description, err)
			}
		}
	}
}

// The key set decrypts with every key and advertises only the retry keys: in
// its config list, which is what the header and the retry configs carry.
// A certificate that doesn't cover its public name is refused.
func TestEchKeySetAdvertisesOnlyRetryKeys(t *testing.T) {
	vault := newTestTlsVault(t)
	advertised := newTestEchFileKey(t, 1, testEchPublicName, true)
	accepted := newTestEchFileKey(t, 2, testEchPublicName, false)
	keySet := newTestEchKeySet(t, vault, advertised, accepted)
	keyCount, retryKeyCount := keySet.KeyCounts()
	if keyCount != 2 || retryKeyCount != 1 {
		t.Fatalf("counts %d, %d, want 2, 1", keyCount, retryKeyCount)
	}
	keys := keySet.encryptedClientHelloKeys()
	if len(keys) != 2 || !keys[0].SendAsRetry || keys[1].SendAsRetry || !slices.Equal(keys[1].Config, accepted.config) {
		t.Fatalf("keys %+v", keys)
	}
	if encoded := keySet.EncodedConfigList(); encoded != connect.EncodeEchConfigList(testEchConfigList(t, advertised)) {
		t.Fatalf("advertised list %q, want only the retry key", encoded)
	}
	if !keySet.NewestKeyTime().Equal(accepted.fileKey.Created) {
		t.Fatalf("newest key time %s, want %s", keySet.NewestKeyTime(), accepted.fileKey.Created)
	}

	none := newTestEchKeySet(t, vault)
	if encoded := none.EncodedConfigList(); encoded != "" {
		t.Fatalf("a set with no keys advertises %q", encoded)
	}

	contents, err := ParseEchKeyFile(testEchKeyFileBytes(t, []string{testEchPublicName}, advertised))
	if err != nil {
		t.Fatal(err)
	}
	wrongPair := vault.authority.issueValid(t, 24*time.Hour, "other.ech-test.example")
	if _, err := NewEchKeySet(contents, map[string][]byte{testEchPublicName: wrongPair.pemBytes}, map[string][]byte{testEchPublicName: wrongPair.keyBytes}); err == nil {
		t.Fatal("a certificate for another name was taken for the public name")
	}
}

// The vault layout: ech/ech.yml and each public name's certificate and key
// beside it, all resolved as vault resources.
func TestLoadEchKeySetReadsTheVaultLayout(t *testing.T) {
	vault := newTestTlsVault(t)
	home := t.TempDir()
	key := newTestEchFileKey(t, 7, testEchPublicName, true)
	pair := vault.authority.issueValid(t, 24*time.Hour, testEchPublicName)
	for name, fileBytes := range map[string][]byte{
		"ech.yml":                  testEchKeyFileBytes(t, []string{testEchPublicName}, key),
		testEchPublicName + ".pem": pair.pemBytes,
		testEchPublicName + ".key": pair.keyBytes,
	} {
		if err := os.MkdirAll(filepath.Join(home, EchCertificateFolder), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, EchCertificateFolder, name), fileBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resolve := func(resource string) (string, error) {
		path := filepath.Join(home, filepath.FromSlash(resource))
		if _, err := os.Stat(path); err != nil {
			return "", err
		}
		return path, nil
	}
	if keySet, err := LoadEchKeySet("", resolve, vault.vaultDir, vault.env); err != nil || keySet != nil {
		t.Fatalf("no file loaded %v, %v, want none", keySet, err)
	}
	keySet, err := LoadEchKeySet(filepath.Join(home, filepath.FromSlash(EchKeyFileResource)), resolve, vault.vaultDir, vault.env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keySet.PublicNames(), []string{testEchPublicName}) || !keySet.EarliestCertificateExpiry().Equal(pair.leaf.NotAfter) {
		t.Fatalf("loaded %v expiring %s", keySet.PublicNames(), keySet.EarliestCertificateExpiry())
	}
	if err := os.Remove(filepath.Join(home, EchCertificateFolder, testEchPublicName+".key")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEchKeySet(filepath.Join(home, filepath.FromSlash(EchKeyFileResource)), resolve, vault.vaultDir, vault.env); err == nil {
		t.Fatal("a public name without its key, and no tls/ pair covering it, loaded")
	}

	// without its own pair, a tls/ pair covering the public name serves it:
	// a wildcard over its domain, read as the certificate store reads it
	wildcard := vault.authority.issueValid(t, 24*time.Hour, "*.ech-test.example")
	writeTestTlsPair(t, vault.envHome(), testTlsVersion, "star.ech-test.example", wildcard)
	keySet, err = LoadEchKeySet(filepath.Join(home, filepath.FromSlash(EchKeyFileResource)), resolve, vault.vaultDir, vault.env)
	if err != nil {
		t.Fatal(err)
	}
	if !keySet.EarliestCertificateExpiry().Equal(wildcard.leaf.NotAfter) {
		t.Fatalf("the public name is served by a certificate expiring %s, want the tls/ wildcard's", keySet.EarliestCertificateExpiry())
	}
}

// A public name the route table serves exactly would take that name's place,
// and the front refuses it; one under a served wildcard is fine.
func TestFrontRefusesAPublicNameTheRouteTableServes(t *testing.T) {
	vault := newTestTlsVault(t)
	matcher := newNameMatcher(vault.routeTable)
	contents, err := ParseEchKeyFile(testEchKeyFileBytes(t, []string{"test-api.service.example"}))
	if err != nil {
		t.Fatal(err)
	}
	pair := vault.authority.issueValid(t, 24*time.Hour, "test-api.service.example")
	served, err := NewEchKeySet(contents, map[string][]byte{"test-api.service.example": pair.pemBytes}, map[string][]byte{"test-api.service.example": pair.keyBytes})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkEchPublicNames(served, matcher); err == nil {
		t.Fatal("a served name was taken as a public name")
	}
	if err := checkEchPublicNames(newTestEchKeySet(t, vault), matcher); err != nil {
		t.Fatalf("an unserved public name was refused: %s", err)
	}
	wildcardContents, err := ParseEchKeyFile(testEchKeyFileBytes(t, []string{"ech-outer.service.example"}))
	if err != nil {
		t.Fatal(err)
	}
	wildcardPair := vault.authority.issueValid(t, 24*time.Hour, "ech-outer.service.example")
	underWildcard, err := NewEchKeySet(wildcardContents, map[string][]byte{"ech-outer.service.example": wildcardPair.pemBytes}, map[string][]byte{"ech-outer.service.example": wildcardPair.keyBytes})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkEchPublicNames(underWildcard, matcher); err != nil {
		t.Fatalf("a public name under a served wildcard was refused: %s", err)
	}
}

// A client with the advertised config handshakes with ECH accepted over TCP
// and gets the inner name's certificate and protocol: the front opened the
// outer hello and served the name inside.
func TestTlsConfigAcceptsEchAndServesTheInnerName(t *testing.T) {
	vault := newTestTlsVault(t)
	key := newTestEchFileKey(t, 1, testEchPublicName, true)
	tlsConfig, _ := vault.newTlsConfigs(t, testEchTlsSettings(newTestEchKeySet(t, vault, key)))
	listener := listenTestTls(t, tlsConfig)
	state, err := listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, key), "h2", "http/1.1"))
	if err != nil {
		t.Fatal(err)
	}
	if !state.ECHAccepted || state.ServerName != "test-api.service.example" || state.NegotiatedProtocol != "h2" {
		t.Fatalf("ech %t for %q over %q", state.ECHAccepted, state.ServerName, state.NegotiatedProtocol)
	}
	if !state.PeerCertificates[0].Equal(vault.dirPairs["star.service.example"].leaf) {
		t.Fatalf("got the leaf for %v, want the inner name's", state.PeerCertificates[0].DNSNames)
	}
}

// A client whose config the front can't open is rejected under the public
// name, with the advertised configs as retry configs: the client checked the
// public name's certificate, or it would have failed verification instead.
func TestTlsConfigRejectsAStaleConfigUnderThePublicName(t *testing.T) {
	vault := newTestTlsVault(t)
	current := newTestEchFileKey(t, 1, testEchPublicName, true)
	stale := newTestEchFileKey(t, 2, testEchPublicName, true)
	tlsConfig, _ := vault.newTlsConfigs(t, testEchTlsSettings(newTestEchKeySet(t, vault, current)))
	listener := listenTestTls(t, tlsConfig)
	_, err := listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, stale)))
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("err = %v, want an ech rejection", err)
	}
	if !slices.Equal(rejection.RetryConfigList, testEchConfigList(t, current)) {
		t.Fatalf("retry configs %x, want the advertised list", rejection.RetryConfigList)
	}
}

// During a rotation's overlap the outgoing key, which is no longer
// advertised, and the new one are both accepted, and a retired key is
// rejected with only the new one as retry configs.
func TestTlsConfigAcceptsTheOutgoingAndTheNewKeyInOverlap(t *testing.T) {
	vault := newTestTlsVault(t)
	newKey := newTestEchFileKey(t, 1, testEchPublicName, true)
	outgoing := newTestEchFileKey(t, 2, testEchPublicName, false)
	retired := newTestEchFileKey(t, 3, testEchPublicName, false)
	tlsConfig, _ := vault.newTlsConfigs(t, testEchTlsSettings(newTestEchKeySet(t, vault, newKey, outgoing)))
	listener := listenTestTls(t, tlsConfig)
	for _, key := range []*testEchFileKey{newKey, outgoing} {
		state, err := listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, key)))
		if err != nil || !state.ECHAccepted {
			t.Fatalf("key %d: ech %t, %v", key.fileKey.Created.Hour(), state.ECHAccepted, err)
		}
	}
	_, err := listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, retired)))
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) || !slices.Equal(rejection.RetryConfigList, testEchConfigList(t, newKey)) {
		t.Fatalf("retired key: %v, want a rejection advertising only the new key", err)
	}
}

// A file with no keys, the rollback, still serves the public name's
// certificate: a client holding a config is rejected, authenticated, with
// no retry configs, which is how it learns to dial without ECH.
func TestTlsConfigWithoutKeysRejectsWithoutRetryConfigs(t *testing.T) {
	vault := newTestTlsVault(t)
	tlsConfig, _ := vault.newTlsConfigs(t, testEchTlsSettings(newTestEchKeySet(t, vault)))
	listener := listenTestTls(t, tlsConfig)
	_, err := listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, newTestEchFileKey(t, 1, testEchPublicName, true))))
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) || len(rejection.RetryConfigList) != 0 {
		t.Fatalf("err = %v, want a rejection with no retry configs", err)
	}
}

// Without ECH settings the configs are what they were: no keys on the
// bases, and a public name is an unknown name, which gets the default
// server, so a client offering ECH fails to verify instead of being told
// anything.
func TestTlsConfigWithoutEchServesAsBefore(t *testing.T) {
	vault := newTestTlsVault(t)
	tlsConfig, quicTlsConfig := vault.newTlsConfigs(t, DefaultTlsSettings())
	if tlsConfig.EncryptedClientHelloKeys != nil || quicTlsConfig.EncryptedClientHelloKeys != nil {
		t.Fatal("a front without ech holds ech keys")
	}
	listener := listenTestTls(t, tlsConfig)
	state, err := listener.exchange(t, &tls.Config{ServerName: testEchPublicName, InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if !state.PeerCertificates[0].Equal(vault.dirPairs["test-lb.service.example"].leaf) {
		t.Fatalf("a public name got %v, want the default server", state.PeerCertificates[0].DNSNames)
	}
	_, err = listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, newTestEchFileKey(t, 1, testEchPublicName, true))))
	var verificationErr *tls.CertificateVerificationError
	if !errors.As(err, &verificationErr) {
		t.Fatalf("err = %v, want a failed verification of the public name", err)
	}
}

// Over QUIC the same: the advertised config is accepted for the api name,
// and a stale one is rejected with the retry configs.
func TestQuicTlsConfigAcceptsEchAndRejectsAStaleConfig(t *testing.T) {
	vault := newTestTlsVault(t)
	key := newTestEchFileKey(t, 1, testEchPublicName, true)
	_, quicTlsConfig := vault.newTlsConfigs(t, testEchTlsSettings(newTestEchKeySet(t, vault, key)))
	listener := listenTestQuic(t, quicTlsConfig)
	state, err := listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, key), "h3"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !state.TLS.ECHAccepted || state.TLS.ServerName != "test-api.service.example" || state.TLS.NegotiatedProtocol != "h3" {
		t.Fatalf("ech %t for %q over %q", state.TLS.ECHAccepted, state.TLS.ServerName, state.TLS.NegotiatedProtocol)
	}
	_, err = listener.exchange(t, testEchClientConfig(vault, testEchConfigList(t, newTestEchFileKey(t, 2, testEchPublicName, true)), "h3"), nil)
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) || !slices.Equal(rejection.RetryConfigList, testEchConfigList(t, key)) {
		t.Fatalf("stale quic config: %v, want a rejection with the retry configs", err)
	}
}

// Every response of an api name carries the advertised list while the front
// advertises one; another service's responses don't, and neither does a
// front with no advertised key.
func TestFrontApiResponsesCarryTheEchConfigList(t *testing.T) {
	vault := newTestTlsVault(t)
	key := newTestEchFileKey(t, 1, testEchPublicName, true)
	settings := testFrontSettings()
	settings.Tls = testEchTlsSettings(newTestEchKeySet(t, vault, key))
	testFront := newTestFront(t, loadTestRouteTable(t), settings)
	handler := testFront.front.HttpsHandler("eth1")
	want := connect.EncodeEchConfigList(testEchConfigList(t, key))

	api := serveTestRequest(handler, newTestRequest("GET", "test-api.service.example", "/hello", true))
	if values := api.Header().Values(EchConfigListHeader); !slices.Equal(values, []string{want}) {
		t.Fatalf("api response %d carries %q, want the advertised list", api.Code, values)
	}
	other := serveTestRequest(handler, newTestRequest("GET", "test-mcp.service.example", "/hello", true))
	if values := other.Header().Values(EchConfigListHeader); len(values) != 0 {
		t.Fatalf("another service's response carries %q", values)
	}

	unadvertised := testFrontSettings()
	unadvertised.Tls = testEchTlsSettings(newTestEchKeySet(t, vault, newTestEchFileKey(t, 2, testEchPublicName, false)))
	quietFront := newTestFront(t, loadTestRouteTable(t), unadvertised)
	quiet := serveTestRequest(quietFront.front.HttpsHandler("eth1"), newTestRequest("GET", "test-api.service.example", "/hello", true))
	if values := quiet.Header().Values(EchConfigListHeader); len(values) != 0 {
		t.Fatalf("a front advertising no key sent %q", values)
	}
	without := newTestFront(t, loadTestRouteTable(t), testFrontSettings())
	plain := serveTestRequest(without.front.HttpsHandler("eth1"), newTestRequest("GET", "test-api.service.example", "/hello", true))
	if values := plain.Header().Values(EchConfigListHeader); len(values) != 0 || plain.Code != api.Code {
		t.Fatalf("a front without ech sent %q with %d, want none with %d", values, plain.Code, api.Code)
	}
	checkSecurityHeaders(t, "api", api.Header())
}

// The handshake counter counts an accepted handshake and a rejection under a
// public name, by transport, and nothing for a handshake without ECH.
func TestFrontObserveEchHandshakeCountsAcceptedAndRejected(t *testing.T) {
	vault := newTestTlsVault(t)
	metrics := newFrontMetrics(prometheus.NewRegistry())
	front := &Front{
		ech:     newTestEchKeySet(t, vault, newTestEchFileKey(t, 1, testEchPublicName, true)),
		metrics: metrics,
	}
	front.ObserveEchHandshake("tcp", tls.ConnectionState{ECHAccepted: true, ServerName: "test-api.service.example"})
	front.ObserveEchHandshake("quic", tls.ConnectionState{ECHAccepted: true, ServerName: "test-connect.service.example"})
	front.ObserveEchHandshake("tcp", tls.ConnectionState{ServerName: "PUBLIC.ech-test.example"})
	front.ObserveEchHandshake("tcp", tls.ConnectionState{ServerName: "test-api.service.example"})
	for _, c := range []struct {
		transport string
		result    string
		want      float64
	}{
		{transport: "tcp", result: EchHandshakeResultAccepted, want: 1},
		{transport: "quic", result: EchHandshakeResultAccepted, want: 1},
		{transport: "tcp", result: EchHandshakeResultRejected, want: 1},
		{transport: "quic", result: EchHandshakeResultRejected, want: 0},
	} {
		if got := testutil.ToFloat64(metrics.echHandshakes.WithLabelValues(c.transport, c.result)); got != c.want {
			t.Errorf("%s %s = %v, want %v", c.transport, c.result, got, c.want)
		}
	}
	if count := testutil.CollectAndCount(metrics.echHandshakes); count != 4 {
		t.Fatalf("%d series, want the 4 asked for and no other", count)
	}

	metrics.setEch(front.ech)
	if got := testutil.ToFloat64(metrics.echKeys.WithLabelValues("true")); got != 1 {
		t.Fatalf("advertised keys %v, want 1", got)
	}
	empty := newFrontMetrics(prometheus.NewRegistry())
	empty.setEch(nil)
	if got := testutil.ToFloat64(empty.echKeys.WithLabelValues("true")) + testutil.ToFloat64(empty.echKeys.WithLabelValues("false")); got != 0 {
		t.Fatalf("a front without ech reports %v keys", got)
	}
	if count := testutil.CollectAndCount(empty.echNewestKeyTime); count != 0 {
		t.Fatal("a front without keys reports a key time")
	}
}
