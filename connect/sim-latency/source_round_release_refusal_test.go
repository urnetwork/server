// Round releases run as their real commands in a child of the test binary,
// because a refusal ends the process. The fixtures are synthetic repositories
// with file remotes only: nothing reads the operator's checkout, config or
// vault, and the child gets empty config and vault homes.
package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
)

// One server checkout head for a round release to be prepared from.
type roundReleaseServerFixture struct {
	name       string
	module     string
	dockerfile string
	// Names the refusal's cause; empty for a head that can be frozen.
	want string
}

// A digest-pinned evaluator base image definition at the given golang version.
func roundReleaseDockerfile(goVersion string) string {
	return "ARG GO_IMAGE=golang:" + goVersion + "-bookworm@sha256:" + strings.Repeat("c", 64) + "\n"
}

// The two ways server main moved past the frozen evaluator protocol: a newly
// required local repository outside the frozen set (quic-go since 5b01105d9)
// and a go.mod newer than the base image's golang (1.27.5 since 69b334a16).
func roundReleaseUnfreezableFixtures() []roundReleaseServerFixture {
	return []roundReleaseServerFixture{
		{
			name:       "unpinned-local-repository",
			module:     "module module.example/server\n\ngo 1.23.0\n\nrequire module.example/unpinned v0.0.0\n\nreplace module.example/unpinned => ../unpinned\n",
			dockerfile: roundReleaseDockerfile("1.23.0"),
			want:       "required local repository unpinned is absent",
		},
		{
			name:       "older-evaluator-toolchain",
			module:     "module module.example/server\n\ngo 1.23.0\n",
			dockerfile: roundReleaseDockerfile("1.22.9"),
			want:       "golang toolchain is older than go.mod requires",
		},
	}
}

// Creates every frozen repository with a file remote holding its epoch commit,
// and a ledger naming those commits. The server checkout then gets one
// unpublished head with the fixture's go.mod and base image, so the epoch
// itself stays valid and freezable and only the release checkout differs.
func roundReleaseRepositories(t *testing.T, fixture roundReleaseServerFixture) (string, string) {
	t.Helper()
	sourceTestPrivateGlobalIdentity(t, "Synthetic Round Release", "round-release@fixture.example")
	root := t.TempDir()
	commits := map[string]string{}
	for _, name := range sourceRepositoryNames() {
		commits[name] = sourceTestRepository(t, root, name)
		local := filepath.Join(root, name)
		remote := filepath.Join(t.TempDir(), name+".git")
		sourceTestGit(t, root, "clone", "--quiet", "--bare", local, remote)
		sourceTestGit(t, local, "remote", "add", "origin", "file://"+remote)
	}
	serverRoot := filepath.Join(root, "server")
	dockerfilePath := filepath.Join(serverRoot, "connect", "sim-latency", "evaluator", "container", "Dockerfile.base")
	if err := os.MkdirAll(filepath.Dir(dockerfilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dockerfilePath, []byte(fixture.dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverRoot, "go.mod"), []byte(fixture.module), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, serverRoot, "add", "--all")
	sourceTestGit(t, serverRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "synthetic release checkout head")
	manifestPath := filepath.Join(t.TempDir(), "sim-latency.yml")
	writeSourceTestManifest(t, manifestPath, sourceTestManifest(commits))
	return root, manifestPath
}

// Runs one release command in a child of this test binary.
func runRoundReleaseChild(t *testing.T, command, root, manifestPath string) (int, string, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), executable, "-test.run=^TestRoundReleaseChild$", "-test.count=1")
	child.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"WARP_ENV=local",
		"WARP_HOME=" + t.TempDir(),
		"WARP_VAULT_HOME=" + t.TempDir(),
		"WARP_CONFIG_HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.Getenv("GIT_CONFIG_GLOBAL"),
		"URNETWORK_SIM_LATENCY_ROUND_RELEASE_CHILD=" + command,
		"URNETWORK_SIM_LATENCY_ROUND_RELEASE_ROOT=" + root,
		"URNETWORK_SIM_LATENCY_ROUND_RELEASE_CONFIG=" + manifestPath,
	}
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	err = child.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return child.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// The end of a child's diagnostics, without the environment's startup lines.
func roundReleaseTail(stderr string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	return strings.Join(lines, "\n")
}

// Runs one round release command for the refusal tests, as its own process.
func TestRoundReleaseChild(t *testing.T) {
	command := os.Getenv("URNETWORK_SIM_LATENCY_ROUND_RELEASE_CHILD")
	if command == "" {
		t.Skip("run by the round release refusal tests")
	}
	root := os.Getenv("URNETWORK_SIM_LATENCY_ROUND_RELEASE_ROOT")
	sourceConfig := os.Getenv("URNETWORK_SIM_LATENCY_ROUND_RELEASE_CONFIG")
	switch command {
	case "source-record":
		runSourceRecord(docopt.Opts{"--epoch": "0", "--staging": false, "--source-config": sourceConfig, "--repos-root": root})
	case "bootstrap-source":
		runBootstrapSource(docopt.Opts{
			"--enable-automation": true, "--owner-id": "synthetic-owner", "--state-dir": filepath.Join(t.TempDir(), "state"),
			"--manifest-commit": strings.Repeat("a", 40), "--source-config": sourceConfig, "--repos-root": root,
		})
	default:
		t.Fatalf("unknown round release command %q", command)
	}
}

// Root cause: source-record, the only source of an evaluator base image's
// release lock (build-base.sh), recorded a valid epoch from a server checkout
// whose own head cannot be frozen. A round release went ahead while server
// main had moved past the frozen evaluator protocol, and the unit tests that
// would have said so are skipped while the competition is closed.
func TestSourceRecordRefusesUnfreezableServerCheckout(t *testing.T) {
	for _, fixture := range roundReleaseUnfreezableFixtures() {
		root, manifestPath := roundReleaseRepositories(t, fixture)
		code, stdout, stderr := runRoundReleaseChild(t, "source-record", root, manifestPath)
		if code != 1 || strings.Contains(stdout, `"repositories"`) ||
			!strings.Contains(stderr, "cannot be frozen") || !strings.Contains(stderr, fixture.want) {
			t.Fatalf("%s: source-record prepared a round release from an unfreezable server (exit %d): stdout=%q stderr=%q",
				fixture.name, code, stdout, roundReleaseTail(stderr))
		}
	}
}

// Opening a season is a round release too: bootstrap-source refuses an
// unfreezable server checkout before it reads any competition setting.
func TestBootstrapSourceRefusesUnfreezableServerCheckout(t *testing.T) {
	for _, fixture := range roundReleaseUnfreezableFixtures() {
		root, manifestPath := roundReleaseRepositories(t, fixture)
		code, stdout, stderr := runRoundReleaseChild(t, "bootstrap-source", root, manifestPath)
		if code != 1 || stdout != "" || !strings.Contains(stderr, "cannot be frozen") || !strings.Contains(stderr, fixture.want) {
			t.Fatalf("%s: bootstrap-source did not refuse an unfreezable server (exit %d): stdout=%q stderr=%q",
				fixture.name, code, stdout, roundReleaseTail(stderr))
		}
	}
}
