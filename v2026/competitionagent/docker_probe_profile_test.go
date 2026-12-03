//go:build linux

// Configuration-only host audit must use the same closed private profile as
// native admission, not the deliberately different legacy global daemon.
package competitionagent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Real native document construction and validation stay composed; no Docker
// daemon, root process, namespace, candidate or production identity is used.
func TestDockerProbeEngineProfileMatchesNativeDocuments(t *testing.T) {
	fixture := newRuntimeBoundaryTest(t)
	profile, err := readDockerEngineProfile(fixture.pin, fixture.scope, fixture.host, fixture.settings)
	if err != nil || profile == nil || profile.EngineSha256 != fixture.boundary.EngineConfig.Sha256 || profile.BoundarySha256 != fixture.pin.Sha256 || profile.Kind != "sim-latency-private-engine-profile/v1" {
		t.Fatal("native private documents were mistaken for legacy daemon configuration", profile, err)
	}
	for _, event := range fixture.host.events {
		if !strings.HasPrefix(event, "document:") {
			t.Fatal("configuration observation performed a native operation", event)
		}
	}
}

// Re-authenticating changed document bytes must not authorize an unsafe class.
func TestDockerProbeEngineProfileRejectsAuthenticatedPolicyDrift(t *testing.T) {
	for _, field := range []string{"iptables", "userland-proxy", "log-driver", "unexpected"} {
		fixture := newRuntimeBoundaryTest(t)
		var engine map[string]any
		if err := json.Unmarshal(fixture.host.documents[fixture.boundary.EngineConfig.Path], &engine); err != nil {
			t.Fatal(err)
		}
		if field == "log-driver" {
			engine[field] = "local"
		} else {
			engine[field] = true
		}
		content, err := json.Marshal(engine)
		if err != nil {
			t.Fatal(err)
		}
		fixture.boundary.EngineConfig = fixture.document("changed-engine.json", content)
		fixture.commit()
		if profile, err := readDockerEngineProfile(fixture.pin, fixture.scope, fixture.host, fixture.settings); err == nil || profile != nil {
			t.Fatal("authenticated drift passed the private native profile", field)
		}
	}
}

// Exercise the actual host script branch. The private helper must be invoked
// once for the complete tuple, including refusal without a serial fallback.
func TestPrivateHostAuditAcceptsPrivateEngineInsteadOfLegacyFlags(t *testing.T) {
	fixture := newRuntimeBoundaryTest(t)
	profile, err := readDockerEngineProfile(fixture.pin, fixture.scope, fixture.host, fixture.settings)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	enginePath := filepath.Join(root, "engine.json")
	boundaryPath := filepath.Join(root, "boundary.json")
	hostPath := filepath.Join(root, "host.json")
	callsPath := filepath.Join(root, "calls.txt")
	auditFixture := newDockerAuditFixture()
	auditFixture.profile = profile
	audit := auditFixture.collect(t.Context(), t)
	if err = os.WriteFile(enginePath, fixture.host.documents[fixture.boundary.EngineConfig.Path], 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(boundaryPath, fixture.host.documents[fixture.pin.Path], 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(hostPath, auditFixture.hostContent, 0600); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "host-self-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(content)
	begin := "docker_daemon_config_secure=false\n"
	end := "docker_id_map_json=\"\"\n"
	start := strings.Index(source, begin)
	finish := strings.Index(source, end)
	if start < 0 || finish <= start {
		t.Fatal("host daemon-profile source boundary missing")
	}
	program := `secure_host_path(){ [[ -f "$1" && ! -L "$1" ]]; }
stat(){ if [[ $1 == -c && $2 == %u ]]; then printf 0; elif [[ $1 == -c && $2 == %a ]]; then printf 600; else command stat "$@"; fi; }
host_docker(){ printf '%s\n' "$*" >>"$AUDIT_CALLS"; [[ $# == 1 && $1 == host-audit ]] || return 2; printf '%s' "$AUDIT"; return "$AUDIT_EXIT"; }
` + source[start:finish] + `
[[ $docker_daemon_config_secure == true ]]
if [[ $private_runtime == true ]]; then
    [[ $docker_server_version == "$EXPECTED_VERSION" && $docker_cgroup_version == "$EXPECTED_CGROUP" ]]
    [[ $docker_security_options == "$EXPECTED_OPTIONS" && $postgres_image_id == "$EXPECTED_POSTGRES_ID" && $redis_image_id == "$EXPECTED_REDIS_ID" ]]
fi
`
	// The preserved legacy branch is the actual pre-fix predicate. Root
	// ownership is supplied by the same seam, so its refusal is specifically
	// the incompatible engine policy rather than this test user's uid.
	legacyStart := strings.Index(source[start:finish], "if [ -f \"$DOCKER_DAEMON_CONFIG\" ]")
	if legacyStart < 0 {
		t.Fatal("legacy compatibility predicate absent")
	}
	legacyBlock, _, found := strings.Cut(source[start+legacyStart:finish], "\nfi\n")
	if !found {
		t.Fatal("legacy predicate boundary absent")
	}
	prefix, _, _ := strings.Cut(program, begin)
	oldProgram := prefix + begin + "docker_daemon_config_sha256=\"\"\n" + legacyBlock + "\nfi\n[[ $docker_daemon_config_secure == true ]]\n"
	oldCommand := exec.Command("bash", "-eu", "-c", oldProgram)
	oldCommand.Env = append(controlEnvironment(), "private_runtime=true", "DOCKER_DAEMON_CONFIG="+enginePath)
	if output, err := oldCommand.CombinedOutput(); err == nil {
		t.Fatal("pre-fix predicate did not reproduce private engine refusal", string(output))
	}
	env := append(controlEnvironment(), "DOCKER_DAEMON_CONFIG="+enginePath, "AUDIT_CALLS="+callsPath,
		"private_boundary="+boundaryPath, "HOST_CONFIG="+hostPath,
		"expected_postgres_image="+audit.PostgresImage, "expected_redis_image="+audit.RedisImage,
		"EXPECTED_VERSION="+audit.ServerVersion, "EXPECTED_CGROUP="+audit.CgroupVersion, "EXPECTED_OPTIONS="+string(audit.SecurityOptions),
		"EXPECTED_POSTGRES_ID="+audit.PostgresImageId, "EXPECTED_REDIS_ID="+audit.RedisImageId)
	wrongEngine := *profile
	wrongEngine.EngineSha256 = strings.Repeat("f", 64)
	for _, c := range []struct {
		name           string
		edit           func(*dockerHostAudit)
		helperExitCode string
		wantSuccess    bool
	}{
		{name: "complete", helperExitCode: "0", wantSuccess: true},
		{name: "helper exited nonzero", helperExitCode: "2"},
		{name: "different engine", helperExitCode: "0", edit: func(audit *dockerHostAudit) { audit.EngineProfile = &wrongEngine }},
		{name: "different host config", helperExitCode: "0", edit: func(audit *dockerHostAudit) { audit.HostCheckConfigurationSha256 = strings.Repeat("f", 64) }},
		{name: "different image", helperExitCode: "0", edit: func(audit *dockerHostAudit) { audit.RedisImage = audit.PostgresImage }},
	} {
		copy := *audit
		if c.edit != nil {
			c.edit(&copy)
		}
		encoded, err := json.Marshal(copy)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(callsPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("bash", "-eu", "-c", program)
		command.Env = append(append([]string(nil), env...), "private_runtime=true", "AUDIT="+string(encoded), "AUDIT_EXIT="+c.helperExitCode)
		if output, err := command.CombinedOutput(); (err == nil) != c.wantSuccess {
			t.Fatalf("incorrect private Docker audit result: %s: %v %s", c.name, err, output)
		}
		calls, err := os.ReadFile(callsPath)
		if err != nil || string(calls) != "host-audit\n" {
			t.Fatalf("private host check did not use one closed batch without fallback: %s: %q %v", c.name, calls, err)
		}
	}
	command := exec.Command("bash", "-eu", "-c", program)
	command.Env = append(append([]string(nil), env...), "private_runtime=false", "AUDIT=invalid-unused-private-data", "AUDIT_EXIT=0")
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatal("private engine bypassed unchanged global-daemon policy", string(output))
	}
	legacy := []byte(`{"userns-remap":"synthetic_remap","no-new-privileges":true,"userland-proxy":false,"log-driver":"local","log-opts":{"max-size":"16m","max-file":"2","compress":"true"},"shutdown-timeout":45,"ipv6":false}`)
	if err := os.WriteFile(enginePath, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command("bash", "-eu", "-c", program)
	command.Env = append(append([]string(nil), env...), "private_runtime=false", "AUDIT=invalid-unused-private-data", "AUDIT_EXIT=0")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal("historical global-daemon policy stopped working", err, string(output))
	}
}
