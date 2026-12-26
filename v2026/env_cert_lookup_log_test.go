package server

// A certificate lookup is silent at the default log level. The proxy and
// every tls listener look up a certificate for each new server name a client
// sends, and the resolver's per-directory trace lines were most of the proxy's
// log volume. The log is observed in a child process with the default glog
// setup (stderr, as every service logs), as env_log_test.go does; every name
// and certificate is synthetic.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/glog/v2026"
)

const certLookupLogTestChildMode = "URNETWORK_TEST_CERT_LOOKUP_LOG_CHILD"

// The wildcard the synthetic vault holds a versioned certificate for, and a
// server name under it that only a "**." allowed host admits, so the lookup
// walks the wildcard suffixes and then resolves the "star." resource.
const certLookupLogTestBaseName = "proxy.example"
const certLookupLogTestServerName = "p0." + certLookupLogTestBaseName

func certLookupLogTestOutput(t *testing.T, vaultRoot string) []byte {
	t.Helper()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCertificateLookupLogChild$", "-test.count=1", "-test.v")
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case certLookupLogTestChildMode, "WARP_HOME", "WARP_VAULT_HOME", "WARP_CONFIG_HOME", "WARP_ENV",
			"BY_LOG_LOGTOSTDERR", "BY_LOG_STDERRTHRESHOLD", "BY_LOG_V":
			continue
		}
		command.Env = append(command.Env, entry)
	}
	home := t.TempDir()
	command.Env = append(command.Env,
		certLookupLogTestChildMode+"=1",
		"WARP_HOME="+home,
		"WARP_VAULT_HOME="+vaultRoot,
		"WARP_CONFIG_HOME="+home,
		"WARP_ENV=",
	)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("certificate lookup log child failed: %v\n%s", err, output)
	}
	start, end := []byte("synthetic-cert-lookup-capture-start\n"), []byte("synthetic-cert-lookup-capture-end\n")
	begin, finish := bytes.Index(output, start), bytes.Index(output, end)
	if begin < 0 || finish < begin+len(start) || bytes.Count(output, start) != 1 || bytes.Count(output, end) != 1 {
		t.Fatal("certificate lookup log child did not finish its exact synthetic capture window")
	}
	return output[begin+len(start) : finish]
}

// A lookup that walks the wildcard suffixes and resolves a versioned
// certificate writes no log line at the default level: not the resolver's
// [env]try and [env]test lines, which name the resource path and so the
// client's server name, nor the [tls] wildcard suffix line.
func TestCertificateLookupLogsNothingByDefault(t *testing.T) {
	vaultRoot := t.TempDir()
	resourceName := "star." + certLookupLogTestBaseName
	writeTestTlsPairLocation(
		t,
		filepath.Join(vaultRoot, "tls", "1.0.0", resourceName),
		resourceName,
		newTestTlsPair(t, "*."+certLookupLogTestBaseName),
		true,
		true,
	)
	window := string(certLookupLogTestOutput(t, vaultRoot))
	for _, line := range strings.Split(window, "\n") {
		if strings.TrimSpace(line) != "" {
			t.Errorf("the certificate lookup logged at the default level: %q", line)
		}
	}
}

func TestCertificateLookupLogChild(t *testing.T) {
	if os.Getenv(certLookupLogTestChildMode) == "" {
		t.Skip("subprocess-only synthetic certificate lookup log observation")
	}
	transportTls := NewTransportTls(map[string]bool{"**.example": true}, DefaultTransportTlsSettings())
	glog.Flush()
	fmt.Fprintln(os.Stderr, "synthetic-cert-lookup-capture-start")
	tlsConfig, err := transportTls.GetTlsConfig(certLookupLogTestServerName)
	glog.Flush()
	fmt.Fprintln(os.Stderr, "synthetic-cert-lookup-capture-end")
	if err != nil {
		t.Fatalf("the synthetic certificate was not found: %v", err)
	}
	if len(tlsConfig.Certificates) != 1 {
		t.Fatalf("the synthetic certificate was not loaded: %d certificates", len(tlsConfig.Certificates))
	}
}
