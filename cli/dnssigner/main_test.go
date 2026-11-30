package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/sidecarhost"
)

// The socket dns.yml names for each edge host's signer: dnssigner.sock in warp's run mount, which warp binds at
// /srv/warp/run in the signer's and connect's blocks alone (§19.5's W12).
const testSignerSocket = "/srv/warp/run/dnssigner.sock"

// The block's main scrubs its logs before anything can log, as every sidecar block's does.
func TestMainScrubsLogsFirst(t *testing.T) {
	if err := sidecarhost.CheckMainScrubsLogsFirst("main.go"); err != nil {
		t.Fatal(err)
	}
}

// A deployed signer serves /status on port 80 and reads its ZSK where warp mounts its secret_files, the scoped vault
// home its block's WARP_VAULT_HOME names.
func TestSignerFlagsServePort80AndReadTheScopedSecretHome(t *testing.T) {
	if got := flag.CommandLine.Lookup("port").DefValue; got != "80" {
		t.Errorf("-port defaults to %s", got)
	}
	if got := flag.CommandLine.Lookup("secret_dir").DefValue; got != sidecarhost.ScopedVaultHome {
		t.Errorf("-secret_dir defaults to %s, want %s", got, sidecarhost.ScopedVaultHome)
	}
}

// The block's settings carry dns.yml and the secret directory, and leave out a dns.yml that did not load, so the
// block serves /status not ready (dnshost.RunSigner) rather than signing from settings nobody checked.
func TestSignerSettingsLeaveOutADnsYmlThatDidNotLoad(t *testing.T) {
	dnsSettings := dnsservice.DefaultDnsSettings()
	settings := signerHostSettings(dnsSettings, nil, "/srv/warp/secrets")
	if settings.Dns != dnsSettings || settings.SecretDirectory != "/srv/warp/secrets" {
		t.Errorf("settings %+v", settings)
	}
	if settings := signerHostSettings(dnsSettings, errors.New("refused"), "/srv/warp/secrets"); settings.Dns != nil || settings.SecretDirectory != "/srv/warp/secrets" {
		t.Errorf("a dns.yml that did not load reached the signer: %+v", settings)
	}
}

// config's dns.yml beside this checkout, as the signer and connect's blocks read it: main's, with §12.6's three
// open numbers set as a benchmark would set them, loads and names the run mount's socket for the signer and the
// hour's ns_host TTL on ns1's and ns2's addresses (owner decisions 809 and 810); local's loads with no socket, since
// run-local-dns.sh gives its edge the local signer's.
func TestConfigDnsYmlNamesTheSignersSocketAndTheNsHostTtl(t *testing.T) {
	config := filepath.Join("..", "..", "..", "config")
	mainData, err := os.ReadFile(filepath.Join(config, "main", "dns.yml"))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("not read: no config checkout beside this one")
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dnsservice.LoadDnsSettings(mainData); !errors.Is(err, dnsservice.ErrDnsSettingsRefused) {
		t.Fatalf("main's dns.yml loads with its open numbers unset: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(mainData, &document); err != nil {
		t.Fatal(err)
	}
	document["signatures_per_second"] = 1000
	for key, field := range map[string]string{"tcp": "connections_per_source", "rrl": "responses_per_second"} {
		section, ok := document[key].(map[string]any)
		if !ok {
			t.Fatalf("main's dns.yml has no %s mapping", key)
		}
		section[field] = 64
	}
	filled, err := yaml.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	mainSettings, err := dnsservice.LoadDnsSettings(filled)
	if err != nil {
		t.Fatalf("main's dns.yml with its open numbers set: %v", err)
	}
	if mainSettings.Signer.Socket != testSignerSocket {
		t.Errorf("main's signer.socket is %q, want %q", mainSettings.Signer.Socket, testSignerSocket)
	}
	if mainSettings.Ttl.NsHost != 3600 || mainSettings.Ttl.Ns != 86400 {
		t.Errorf("main's ttl.ns_host is %d and ttl.ns %d, want 3600 and 86400", mainSettings.Ttl.NsHost, mainSettings.Ttl.Ns)
	}

	localData, err := os.ReadFile(filepath.Join(config, "local", "dns.yml"))
	if err != nil {
		t.Fatal(err)
	}
	localSettings, err := dnsservice.LoadDnsSettings(localData)
	if err != nil {
		t.Fatalf("local's dns.yml: %v", err)
	}
	if localSettings.Signer.Socket != "" {
		t.Errorf("local's dns.yml names the signer socket %q", localSettings.Signer.Socket)
	}
}
