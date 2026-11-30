package main

import (
	"flag"
	"strings"
	"testing"

	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/sidecarhost"
)

// The block's main scrubs its logs before anything can log, as every sidecar block's does.
func TestMainScrubsLogsFirst(t *testing.T) {
	if err := sidecarhost.CheckMainScrubsLogsFirst("main.go"); err != nil {
		t.Fatal(err)
	}
}

// A deployed API block is given the core API's base URL in its environment, $UR_API_URL, from dns.yml's fragment's
// env_vars, which -api_url reads as its default (sidecarhost.ServiceUrlFlag).
func TestApiUrlFlagDefaultsToTheBlocksEnvironment(t *testing.T) {
	if err := sidecarhost.CheckServiceUrlFlag(flag.CommandLine, "api_url", sidecarhost.ApiUrlEnvName); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sidecarhost.ApiUrlEnvName, "https://api.example.com")
	if apiUrl.Url() != "https://api.example.com" {
		t.Fatalf("-api_url reads %q", apiUrl.Url())
	}
}

// The binary runs the API role alone (owner decision 808; QD-1458's fourth answer): api is its default and the one
// role it takes, and --role edge, the retired dnsedge image's, is refused naming where the role went, as is any other.
func TestTheBinaryRunsTheApiRoleAlone(t *testing.T) {
	if got := flag.CommandLine.Lookup("role").DefValue; got != dnshost.HostRoleApi {
		t.Errorf("--role defaults to %q", got)
	}
	if err := checkRole(dnshost.HostRoleApi); err != nil {
		t.Errorf("api: %v", err)
	}
	if err := checkRole(dnshost.HostRoleEdge); err == nil || !strings.Contains(err.Error(), "connect") {
		t.Errorf("edge: %v", err)
	}
	for _, role := range []string{"", "signer", "Api"} {
		if err := checkRole(role); err == nil {
			t.Errorf("%q ran", role)
		}
	}
	for _, retired := range []string{"snapshot_dir", "credential_file", "require_reload", "dns_port"} {
		if flag.CommandLine.Lookup(retired) != nil {
			t.Errorf("the edge role's -%s is still a flag", retired)
		}
	}
}
