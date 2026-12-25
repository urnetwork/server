package server

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const testServerRunnerChildMode = "URNETWORK_TEST_SERVER_RUNNER_CHILD_MODE"

// Pins the mandatory, caller-independent admission selection in the real script.
const testServerRunnerAdmissionPattern = "^(TestRedisAdmission.*|TestAsyncDebit.*|TestTransferDebitTaskPartitionsAndBoundedContinuation|TestSettlementParticipantReadsDoNotHoldSharedGrant|TestRedisSettlementCompletesWithSharedFinancialRowsHeld|TestContractCreationSameNetworkLargeNContentionFree|TestContractSettlementSameNetworkLargeNContentionFree|TestPrivateProviderCreationDoesNotQueueOnSharedFinancialRows)$"

// These lists pin the checked-in manifest to the resources used by the local
// full-suite environment rather than deriving the fixture from its subject.
var (
	suiteProxyTestVaultResourceNames = []string{
		"auth.yml",
		"brevo.yml",
		"circle.yml",
		"client.yml",
		"coinbase.yml",
		"helius.yml",
		"idempotency.yml",
		"jwt.yml",
		"jwt-local-evaluator.pem",
		"jwt-local-evaluator-pair.pem",
		"password.yml",
		"pg.yml",
		"proxy.yml",
		"redis.yml",
		"services.yml",
		"st.yml",
		"stripe.yml",
		"wireguard.yml",
		"x402.yml",
	}
	suiteProxyTestVaultTreeNames = []string{
		"tls",
	}
	suiteProxyTestLocalConfigResourceNames = []string{
		"brevo.yml",
		"db.yml",
		"email.yml",
		"redis.yml",
		"settings.yml",
		"subsidy.yml",
		"tls.yml",
	}
	suiteProxyTestAllConfigResourceNames = []string{
		"apple_roots.pem",
		// the place list the location seeder reads, which ships in the dated
		// directory of the GeoLite2 database it is exported from
		"mmdb/places.yml",
		"pro.yml",
	}
)

// Builds a child environment without leaking stale test-environment selectors
// into script regressions that need to control each input explicitly.
func testCommandEnvironment(overrideNameValues map[string]string, unsetNames ...string) []string {
	blockedNames := map[string]bool{}
	for _, name := range []string{
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_ATTESTED_ADDRS",
		"WARP_TEST_ENV_HOST_RESOLVER",
		"WARP_TEST_ENV_LAUNCHER_VAULT_HOME",
		"WARP_TEST_ENV_PORTABLE_ROOT",
		"WARP_TEST_ENV_PORTABLE_POSTGRES_AUTHORITY",
		"WARP_TEST_ENV_PORTABLE_REDIS_AUTHORITY",
		"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR",
		"WARP_TEST_ENV_TEST_HOSTS_FILE",
		"WARP_TEST_ENV_TEST_PROCESS_TABLE",
		"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR",
		"WARP_TEST_ENV_THROWAWAY_SERVICES",
		// the runners' guard opt-ins: a caller's own never reaches a fixture
		"URNETWORK_TEST_LOOPBACK_REDIS_OK",
		"URNETWORK_TEST_THIRD_PARTY",
	} {
		blockedNames[name] = true
	}
	for name := range overrideNameValues {
		blockedNames[name] = true
	}
	for _, name := range unsetNames {
		blockedNames[name] = true
	}
	environment := []string{}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !blockedNames[name] {
			environment = append(environment, entry)
		}
	}
	for name, value := range overrideNameValues {
		environment = append(environment, name+"="+value)
	}
	return environment
}

// Writes the fixed owner/readiness layout consumed by suite-mode preflight.
func writeTestEnvironmentSuiteProxyState(
	t *testing.T,
	host string,
	postgresPort string,
	redisPort string,
) string {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "suite-proxy.state")
	readyDir := filepath.Join(stateDir, "ready")
	if err := os.MkdirAll(filepath.Join(readyDir, "published"), 0o700); err != nil {
		t.Fatal(err)
	}
	ownerPid := os.Getpid()
	owner := "format=urnetwork-server-suite-proxy-owner-v1\n" +
		"owner_pid=" + strconv.Itoa(ownerPid) + "\n" +
		"owner_start_identity=" + suiteProxyTestStart + "\n" +
		"owner_token=" + suiteProxyTestToken + "\n" +
		"generation=" + suiteProxyTestGeneration + "\n"
	if err := os.WriteFile(filepath.Join(stateDir, "owner"), []byte(owner), 0o600); err != nil {
		t.Fatal(err)
	}
	attestation := "format=urnetwork-server-suite-proxy-ready-v1\n" +
		"owner_pid=" + strconv.Itoa(ownerPid) + "\n" +
		"owner_start_identity=" + suiteProxyTestStart + "\n" +
		"owner_token=" + suiteProxyTestToken + "\n" +
		"generation=" + suiteProxyTestGeneration + "\n" +
		"host_ip=" + host + "\n" +
		"postgres_host=" + host + "\n" +
		"postgres_port=" + postgresPort + "\n" +
		"redis_host=" + host + "\n" +
		"redis_port=" + redisPort + "\n" +
		"postgres_upstream_id=" + strings.Repeat("a", 64) + "\n" +
		"redis_upstream_id=" + strings.Repeat("b", 64) + "\n" +
		"proxy_image_id=sha256:" + strings.Repeat("c", 64) + "\n" +
		"postgres_proxy_name=urnetwork-suite-proxy-pg\n" +
		"postgres_proxy_id=" + strings.Repeat("d", 64) + "\n" +
		"redis_proxy_name=urnetwork-suite-proxy-redis\n" +
		"redis_proxy_id=" + strings.Repeat("e", 64) + "\n"
	if err := os.WriteFile(filepath.Join(readyDir, "record"), []byte(attestation), 0o600); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

// Writes the explicit root/local/all resource boundary required before
// destructive full-suite database tests begin.
func writeTestEnvironmentSuiteProxyResources(
	t *testing.T,
	postgresAuthority string,
	redisAuthority string,
) (string, string) {
	t.Helper()
	vaultDir := t.TempDir()
	configDir := t.TempDir()
	vaultLocalDir := filepath.Join(vaultDir, "local")
	vaultAllDir := filepath.Join(vaultDir, "all")
	configLocalDir := filepath.Join(configDir, "local")
	configAllDir := filepath.Join(configDir, "all")
	for _, path := range []string{vaultLocalDir, vaultAllDir, configLocalDir, configAllDir} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, resourceName := range suiteProxyTestVaultTreeNames {
		resourceTreeDir := filepath.Join(vaultAllDir, resourceName, "2026.9.2")
		for _, hostName := range []string{
			"ur.network",
			"bringyour.com",
			"main-connect.ur.network",
			"main-connect.bringyour.com",
		} {
			hostDir := filepath.Join(resourceTreeDir, hostName)
			if err := os.MkdirAll(hostDir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, extension := range []string{"crt", "key"} {
				resourcePath := filepath.Join(hostDir, hostName+"."+extension)
				if err := os.WriteFile(resourcePath, []byte("synthetic\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, resourceName := range suiteProxyTestVaultResourceNames {
		content := "{}\n"
		resourceDir := vaultLocalDir
		switch resourceName {
		case "auth.yml":
			resourceDir = vaultDir
		case "password.yml":
			content = "password:\n  pepper: test-suite-pepper\n"
		case "pg.yml":
			content = "authority: " + postgresAuthority + "\n"
		case "redis.yml":
			content = "authority: " + redisAuthority + "\n"
		}
		if err := os.WriteFile(filepath.Join(resourceDir, resourceName), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, resourceName := range suiteProxyTestLocalConfigResourceNames {
		if err := os.WriteFile(filepath.Join(configLocalDir, resourceName), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, resourceName := range suiteProxyTestAllConfigResourceNames {
		resourcePath := filepath.Join(configAllDir, filepath.FromSlash(resourceName))
		if directory, name := path.Split(resourceName); directory != "" {
			// a nested resource lives in a version directory, as the place list
			// does beside its database (all/mmdb/<date>/places.yml)
			resourcePath = filepath.Join(configAllDir, filepath.FromSlash(directory), "2026.9.23", name)
		}
		if err := os.MkdirAll(filepath.Dir(resourcePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(resourcePath, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return vaultDir, configDir
}

// Provides deterministic, read-only process and assigned-address observations.
func writeTestEnvironmentSuiteProxyTools(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	tools := map[string]string{
		"ip":       "#!/bin/sh\nexit 1\n",
		"ifconfig": "#!/bin/sh\nprintf 'en0: flags=8863<UP>\\n\\tinet %s netmask 0xffffff00\\n' \"$SUITE_TEST_HOST_IP\"\n",
		"ps": `#!/bin/sh
case " $* " in
  *" lstart= "*) printf 'Fri Sep 4 12:34:56 2026\n' ;;
  *" command= "*) printf 'bash suite-owner --urnetwork-suite-proxy-owner-token=%s\n' "$SUITE_TEST_OWNER_TOKEN" ;;
  *) exit 1 ;;
esac
`,
	}
	for name, content := range tools {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return binDir
}

// Answers fixed addresses for each synthetic name, fails any other name, and
// records every query, so a preflight never consults the machine's resolver.
// An empty answer list resolves the name to no address.
func writeTestEnvironmentHostResolver(t *testing.T, answers map[string][]string) (string, string) {
	t.Helper()
	directory := t.TempDir()
	recordPath := filepath.Join(directory, "resolver-record")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + recordPath + "'\ncase \"$1\" in\n"
	for name, addresses := range answers {
		if strings.ContainsAny(name, "'\n") {
			t.Fatalf("synthetic resolver name %q is not shell-safe", name)
		}
		script += "  '" + name + "')"
		for _, address := range addresses {
			if strings.ContainsAny(address, "'\n") {
				t.Fatalf("synthetic resolver address %q is not shell-safe", address)
			}
			script += " printf '%s\\n' '" + address + "';"
		}
		script += " ;;\n"
	}
	script += "  *) exit 2 ;;\nesac\n"
	resolverPath := filepath.Join(directory, "resolver")
	if err := os.WriteFile(resolverPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return resolverPath, recordPath
}

// Reads the names a synthetic resolver was asked for, in order.
func readTestEnvironmentResolverRecord(t *testing.T, recordPath string) []string {
	t.Helper()
	record, err := os.ReadFile(recordPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(record))
}

// Writes a complete launcher state under temporary paths so shell-preflight
// tests exercise ownership without reading or changing the host's live state.
func writeTestEnvironmentLauncherState(
	t *testing.T,
	postgresHost string,
	postgresPort string,
	redisHost string,
	redisPort string,
) (string, string) {
	t.Helper()
	stateDir := t.TempDir()
	lockDir := filepath.Join(stateDir, "run-local.lock")
	hostsPath := filepath.Join(stateDir, "hosts")
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ownerToken, _ := startLocalAttestationOwnerProcess(t)
	if err := os.WriteFile(filepath.Join(lockDir, "owner"), []byte(ownerToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	attestation := "format=urnetwork-server-run-local-ready-v1\n" +
		"owner_token=" + ownerToken + "\n" +
		"host_ip=" + localDedicatedAddress + "\n" +
		"postgres_host=" + postgresHost + "\n" +
		"postgres_port=" + postgresPort + "\n" +
		"redis_host=" + redisHost + "\n" +
		"redis_port=" + redisPort + "\n"
	if err := os.WriteFile(filepath.Join(lockDir, "ready"), []byte(attestation), 0o600); err != nil {
		t.Fatal(err)
	}
	hosts := "127.0.0.1 localhost\n" + localHostsMarkerBegin + "\n" +
		localDedicatedAddress + " " + postgresHost + "\n" +
		localDedicatedAddress + " " + redisHost + "\n" + localHostsMarkerEnd + "\n"
	if err := os.WriteFile(hostsPath, []byte(hosts), 0o600); err != nil {
		t.Fatal(err)
	}
	return lockDir, hostsPath
}

// Test directory discovery must retain local unit and integration packages
// while leaving every acceptance-owned subtree and inert external fixture out.
func TestLocalTestDirectoryDiscoveryPreservesPackageBoundaries(t *testing.T) {
	cmd := exec.Command("./test-dirs.sh")
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("discover local test directories: %v\n%s", err, diagnostics.String())
	}
	directories := strings.Fields(string(output))
	for _, directory := range directories {
		if strings.Contains(strings.ToLower(directory), "acceptance") {
			t.Errorf("local test discovery included acceptance-owned directory %q", directory)
		}
	}
	if slices.Contains(directories, "./monitor/testdata") {
		t.Error("local test discovery included the inert external PromQL engine fixture")
	}
	if slices.Contains(directories, "./temp") {
		t.Error("local test discovery included ignored scratch source")
	}
	for _, requiredDirectory := range []string{
		".",
		"./connect/perfvar",
		"./connect/sim-latency/evaluator/container/testdata/resource-bomb",
		"./grafana",
		"./proxy",
	} {
		if !slices.Contains(directories, requiredDirectory) {
			t.Errorf("local test discovery omitted %q", requiredDirectory)
		}
	}
}

func writeTestDirectorySelectorFixture(t *testing.T) string {
	t.Helper()
	fixtureDir := t.TempDir()
	script, err := os.ReadFile("test-dirs.sh")
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(fixtureDir, "test-dirs.sh")
	if err := os.WriteFile(scriptPath, script, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte("module discovery.example/fixture\ngo 1.23\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fixtureDir
}

// Ignored artifact trees may contain incomplete copies of tests. Discover only
// source packages, while retaining legitimate names that resemble exclusions.
func TestLocalTestDirectoryDiscoveryExcludesScratchArtifacts(t *testing.T) {
	fixtureDir := writeTestDirectorySelectorFixture(t)
	keptDirectories := []string{".", "./app", "./nested/temp", "./profiled", "./rebuild", "./tempest"}
	ignoredDirectories := []string{
		"./temp", "./temp/nested", "./bin", "./build", "./profile",
		"./app/bin", "./app/build", "./app/profile", "./.git", "./.vscode", "./.direnv",
	}
	for _, directory := range append(slices.Clone(keptDirectories), ignoredDirectories...) {
		path := filepath.Join(fixtureDir, directory)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		// This file intentionally cannot compile without its absent companion;
		// directory discovery must not try to repair or execute copied fixtures.
		if err := os.WriteFile(filepath.Join(path, "fixture_test.go"), []byte("package fixture\nvar _ = missingFixtureHelper\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(filepath.Join(fixtureDir, "test-dirs.sh"))
	cmd.Env = testCommandEnvironment(map[string]string{
		"GOFLAGS": "", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off",
	})
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("discover fixture packages: %v\n%s", err, output)
	}
	directories := strings.Fields(string(output))
	if !slices.Equal(directories, keptDirectories) {
		t.Fatalf("artifact discovery crossed package boundaries: got=%v want=%v", directories, keptDirectories)
	}
}

// The real Go file census follows the requested target and preserves active
// source, nested modules, vendor packages and an explicit testdata package.
func TestLocalTestDirectoryDiscoveryPreservesTargetAndOwners(t *testing.T) {
	fixtureDir := writeTestDirectorySelectorFixture(t)
	const testSource = "package fixture\n"
	files := map[string]string{
		"go.mod":                                          "module discovery.example/fixture\ngo 1.23\nrequire discovery.example/vendor v1.0.0\n",
		"fixture_test.go":                                 testSource,
		"explicit-linux/fixture_test.go":                  "//go:build linux\n\n" + testSource,
		"suffix-linux/fixture_linux_test.go":              testSource,
		"suffix-darwin/fixture_darwin_test.go":            testSource,
		"env-tagged/fixture_test.go":                      "//go:build discovery_env\n\n" + testSource,
		"cli-tagged/fixture_test.go":                      "//go:build discovery_cli\n\n" + testSource,
		"argument-tail/fixture_test.go":                   "//go:build discovery_tail\n\n" + testSource,
		"active-code/fixture.go":                          "package fixture\nvar _ = deliberateBuildFailure\n",
		"active-code/fixture_linux_test.go":               testSource,
		"broken-package/broken.go":                        "package\n",
		"broken-package/fixture_linux_test.go":            testSource,
		"nested/module/go.mod":                            "module discovery.example/nested\ngo 1.23\n",
		"nested/module/fixture_test.go":                   testSource,
		"testdata/resource-bomb/fixture_test.go":          "package fixture_test\n",
		"vendor/modules.txt":                              "# discovery.example/vendor v1.0.0\n## explicit; go 1.23\ndiscovery.example/vendor\n",
		"vendor/discovery.example/vendor/fixture.go":      testSource,
		"vendor/discovery.example/vendor/fixture_test.go": testSource,
	}
	for name, content := range files {
		path := filepath.Join(fixtureDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	always := []string{".", "./active-code", "./broken-package", "./nested/module", "./testdata/resource-bomb", "./vendor/discovery.example/vendor"}
	for _, fixture := range []struct {
		target     string
		args       []string
		additional []string
	}{
		{target: "darwin", additional: []string{"./env-tagged", "./suffix-darwin"}},
		{
			target:     "darwin",
			args:       []string{"-test.run", "-tags", "--tags=discovery_cli", "-args", "--tags=discovery_tail"},
			additional: []string{"./cli-tagged", "./suffix-darwin"},
		},
		{
			target:     "linux",
			args:       []string{"--", "--tags=discovery_tail"},
			additional: []string{"./env-tagged", "./explicit-linux", "./suffix-linux"},
		},
	} {
		cmd := exec.Command(filepath.Join(fixtureDir, "test-dirs.sh"), fixture.args...)
		cmd.Env = testCommandEnvironment(map[string]string{
			"GOOS": fixture.target, "GOARCH": "amd64", "CGO_ENABLED": "0",
			"GOFLAGS": "-mod=vendor -tags=discovery_env -json -compiled -deps -test -export -m -u -versions -retracted -reuse=absent.json", "GOWORK": "off",
			"GOTOOLCHAIN": "local", "GOPROXY": "off", "LC_ALL": "C",
		})
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s metadata with %q failed: %v\n%s", fixture.target, fixture.args, err, output)
		}
		want := append(slices.Clone(always), fixture.additional...)
		slices.Sort(want)
		if found := strings.Fields(string(output)); !slices.Equal(found, want) {
			t.Fatalf("TARGET_PACKAGE_DISCOVERY %s %q got %q want %q", fixture.target, fixture.args, found, want)
		}
	}
}

// The vendored modules' suites in ./third_party dial localhost's default Redis
// and Postgres ports, so discovery leaves them out and says so, unless
// URNETWORK_TEST_THIRD_PARTY=1 asks for them. A nested third_party directory
// isn't the vendored tree and stays in.
func TestLocalTestDirectoryDiscoveryLeavesThirdPartyOutUnlessAsked(t *testing.T) {
	fixtureDir := writeTestDirectorySelectorFixture(t)
	for _, directory := range []string{".", "./app", "./third_party/vendored", "./third_party/vendored/nested", "./app/third_party"} {
		path := filepath.Join(fixtureDir, directory)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "fixture_test.go"), []byte("package fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		optIn  string
		want   []string
		notice bool
	}{
		{optIn: "", want: []string{".", "./app", "./app/third_party"}, notice: true},
		{optIn: "0", want: []string{".", "./app", "./app/third_party"}, notice: true},
		{optIn: "1", want: []string{".", "./app", "./app/third_party", "./third_party/vendored", "./third_party/vendored/nested"}, notice: false},
	} {
		cmd := exec.Command(filepath.Join(fixtureDir, "test-dirs.sh"))
		cmd.Env = testCommandEnvironment(map[string]string{
			"GOFLAGS": "", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "LC_ALL": "C",
			"URNETWORK_TEST_THIRD_PARTY": c.optIn,
		})
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("URNETWORK_TEST_THIRD_PARTY=%q: discover fixture packages: %v\n%s", c.optIn, err, stderr.String())
		}
		if directories := strings.Fields(string(output)); !slices.Equal(directories, c.want) {
			t.Errorf("URNETWORK_TEST_THIRD_PARTY=%q: got %v, want %v", c.optIn, directories, c.want)
		}
		if notice := strings.Contains(stderr.String(), "./third_party is left out"); notice != c.notice {
			t.Errorf("URNETWORK_TEST_THIRD_PARTY=%q: notice %t, want %t: %q", c.optIn, notice, c.notice, stderr.String())
		}
	}
}

// A command-level Go failure cannot leave a successful prefix as inventory.
func TestLocalTestDirectoryDiscoveryPropagatesGoFailure(t *testing.T) {
	fixtureDir := writeTestDirectorySelectorFixture(t)
	bin := filepath.Join(fixtureDir, "tools")
	stop := filepath.Join(fixtureDir, "z-stop")
	for _, directory := range []string{bin, stop} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, directory := range []string{fixtureDir, stop} {
		if err := os.WriteFile(filepath.Join(directory, "fixture_test.go"), []byte("package fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goScript := "#!/bin/sh\ncase \"$PWD\" in */z-stop) echo fixture-metadata-error >&2; exit 43;; esac\nprintf 'applicable\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(goScript), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(fixtureDir, "test-dirs.sh"))
	cmd.Env = testCommandEnvironment(map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 43 || len(output) != 0 || !strings.Contains(stderr.String(), "fixture-metadata-error") {
		t.Fatalf("metadata failure exposed a partial census: exit=%v stdout=%q stderr=%q", err, output, stderr.String())
	}
}

// The discovery entrypoint uses bash available on ordinary release hosts and
// diagnoses its actual utilities before attempting discovery.
func TestLocalTestDirectoryDiscoveryReportsMissingTool(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	if err := os.Symlink(bashPath, filepath.Join(binDir, "bash")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("./test-dirs.sh")
	cmd.Env = []string{"PATH=" + binDir}
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("discovery without find unexpectedly passed:\n%s", output)
	}
	if !strings.Contains(string(output), "missing prerequisite: find") {
		t.Fatalf("discovery failure did not identify find:\n%s", output)
	}
}

// Every local runner uses the shell its pipeline-status and array syntax were
// written for, so a zsh installation is not an undeclared release dependency.
func TestLocalTestRunnersUseBash(t *testing.T) {
	scriptPaths := []string{
		"test-env.sh",
		"test-dirs.sh",
		"test.sh",
		"local/run-local-state.sh",
		"local/run-suite-proxy.sh",
		"connect/test.sh",
		"proxy/test.sh",
		"task/test.sh",
		"connect/sim-latency/tests.sh",
	}
	for _, scriptPath := range scriptPaths {
		content, err := os.ReadFile(scriptPath)
		if err != nil {
			t.Errorf("read %s: %v", scriptPath, err)
			continue
		}
		firstLine, _, _ := strings.Cut(string(content), "\n")
		if firstLine != "#!/usr/bin/env bash" {
			t.Errorf("%s interpreter = %q; want bash", scriptPath, firstLine)
		}
	}
}

// Copies the real connect runner and package selector into an isolated source
// tree; the synthetic go command records each package and argument verbatim.
func writeTestConnectRunnerFixture(t *testing.T, directories []string) (*exec.Cmd, string, string) {
	t.Helper()
	serverDir := filepath.Join(t.TempDir(), "server fixture")
	binDir := filepath.Join(serverDir, "fixture-tools")
	for _, directory := range append([]string{"connect", "fixture-tools"}, directories...) {
		if err := os.MkdirAll(filepath.Join(serverDir, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, scriptPath := range []string{"connect/test.sh", "test-dirs.sh"} {
		content, err := os.ReadFile(scriptPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(serverDir, scriptPath), content, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, directory := range directories {
		if err := os.WriteFile(filepath.Join(serverDir, directory, "fixture_test.go"), []byte("package fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(serverDir, "test-env.sh"), []byte("export TEST_CONNECT_ENV_READY=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goScript := `#!/usr/bin/env bash
[[ "$TEST_CONNECT_ENV_READY" == 1 ]] || exit 85
if [[ "$1" == list ]]; then
    printf '%s\0' "${PWD#"$TEST_CONNECT_SERVER_DIR"/}" "$@" >> "$TEST_CONNECT_RUN_RECORD.list"
    printf '\n' >> "$TEST_CONNECT_RUN_RECORD.list"
    printf 'applicable\n'
    exit 0
fi
printf '%s\0' "${PWD#"$TEST_CONNECT_SERVER_DIR"/}" "$@" >> "$TEST_CONNECT_RUN_RECORD"
printf '\n' >> "$TEST_CONNECT_RUN_RECORD"
printf 'synthetic package completed\n'
`
	if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(goScript), 0o700); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(serverDir, "invocations")
	cmd := exec.Command("bash", filepath.Join(serverDir, "connect/test.sh"), "-run", "^Test fixture$", "-count=1")
	cmd.Dir = t.TempDir()
	cmd.Env = testCommandEnvironment(map[string]string{
		"PATH":                    binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TEST_CONNECT_SERVER_DIR": serverDir,
		"TEST_CONNECT_RUN_RECORD": recordPath,
	}, "TEST_CONNECT_ENV_READY")
	return cmd, serverDir, recordPath
}

// Connect runs each canonical source package once, including testdata packages,
// while excluding immutable evidence and similarly named sibling subtrees.
func TestConnectTestScriptUsesCanonicalPackageBoundaries(t *testing.T) {
	keptDirectories := []string{
		"connect",
		"connect/perfvar",
		"connect/sim-latency",
		"connect/sim-latency/evaluator/container/testdata/resource-bomb",
	}
	ignoredDirectories := []string{
		"connect/sim-latency/baseline/v1/independent-references/validation",
		"connect/sim-latency/eval-fixture/snapshot",
		"connect/build/copied-tests",
		"connect/profile/copied-tests",
		"connect/acceptance",
		"connectivity",
		"proxy",
	}
	cmd, _, recordPath := writeTestConnectRunnerFixture(t, append(slices.Clone(keptDirectories), ignoredDirectories...))
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("connect runner: %v\n%s", err, output)
	}
	record, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	directories := []string{}
	for _, invocation := range bytes.Split(bytes.TrimSuffix(record, []byte("\n")), []byte("\n")) {
		directory, _, _ := bytes.Cut(invocation, []byte{0})
		directories = append(directories, string(directory))
	}
	if !slices.Equal(directories, keptDirectories) {
		t.Fatalf("connect packages = %q; want %q", directories, keptDirectories)
	}
}

// Packages without glog receive only Go test and caller arguments; an argument
// containing spaces remains a single argument across the wrapper boundary.
func TestConnectTestScriptPreservesPortableGoArguments(t *testing.T) {
	directory := "connect/sim-latency/evaluator/container/testdata/resource-bomb"
	cmd, _, recordPath := writeTestConnectRunnerFixture(t, []string{directory})
	buildArgs := []string{"--tags", "synthetic probe", "-modfile", "relative module.mod", "-overlay=relative overlay.json", "-race=false"}
	testArgs := append(slices.Clone(buildArgs), "--args", "-tags", "test-only")
	cmd.Args = append(cmd.Args, testArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("connect runner: %v\n%s", err, output)
	}
	record, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	expected := append([]string{directory, "test", "-timeout", "900m", "-run", "^Test fixture$", "-count=1"}, testArgs...)
	wantRecord := strings.Join(append(expected, ""), "\x00") + "\n"
	if string(record) != wantRecord {
		t.Fatalf("connect invocation = %q; want %q", record, wantRecord)
	}
	listRecord, err := os.ReadFile(recordPath + ".list")
	if err != nil {
		t.Fatal(err)
	}
	list := strings.Split(strings.TrimSuffix(string(listRecord), "\x00\n"), "\x00")
	prefix := []string{
		directory, "list", "-find", "-e", "-compiled=false", "-deps=false", "-test=false", "-export=false",
		"-m=false", "-u=false", "-versions=false", "-retracted=false", "-reuse=", "-json=false", "-f",
	}
	if len(list) < len(prefix)+1 || !slices.Equal(list[:len(prefix)], prefix) ||
		!slices.Equal(list[len(prefix)+1:], append(buildArgs, ".")) {
		t.Fatalf("connect discovery changed build flags: %q", list)
	}
}

// A failed selector must stop before any partial package list is executed.
func TestConnectTestScriptPropagatesDiscoveryFailure(t *testing.T) {
	cmd, serverDir, recordPath := writeTestConnectRunnerFixture(t, []string{"connect"})
	selector := "#!/usr/bin/env bash\nprintf './connect\\n'\nexit 43\n"
	if err := os.WriteFile(filepath.Join(serverDir, "test-dirs.sh"), []byte(selector), 0o700); err != nil {
		t.Fatal(err)
	}
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 43 {
		t.Fatalf("selector failure = %v, %q; want exit 43", err, output)
	}
	if record, err := os.ReadFile(recordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("selector failure ran packages: record=%q err=%v", record, err)
	}
}

// Models the mandatory admission commands separately from the five output-filter
// tiers; every synthetic go invocation records its exact directory and arguments.
// No repository test or service preflight runs.
func writeTestServerRunnerFixture(t *testing.T, grepScript string) (string, string, string) {
	t.Helper()
	workspaceRoot := t.TempDir()
	serverDir := filepath.Join(workspaceRoot, "server")
	binDir := filepath.Join(workspaceRoot, "bin")
	for _, directory := range []string{
		serverDir,
		binDir,
		filepath.Join(workspaceRoot, "tests"),
		filepath.Join(serverDir, "proxy"),
		filepath.Join(serverDir, "connect", "perfvar"),
		filepath.Join(serverDir, "geo", "solve"),
		filepath.Join(serverDir, "fixture"),
		filepath.Join(serverDir, "grafana"),
		filepath.Join(serverDir, "local"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runnerBytes, err := os.ReadFile("test.sh")
	if err != nil {
		t.Fatal(err)
	}
	runnerPath := filepath.Join(serverDir, "test.sh")
	if err := os.WriteFile(runnerPath, runnerBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	partsBytes, err := os.ReadFile(filepath.Join("local", "test-parts.sh"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(serverDir, "test-env.sh"):  "#!/usr/bin/env bash\nreturn 0\n",
		filepath.Join(serverDir, "test-dirs.sh"): "#!/usr/bin/env bash\nprintf '%s\\0' \"$@\" > \"$URNETWORK_ROOT/selector-invocation\"\nprintf './proxy\\n./connect/perfvar\\n./fixture\\n'\n",
		// test.sh names the dashboard tests' promtool before its first command;
		// the synthetic go never runs it
		filepath.Join(serverDir, "grafana", "promtool.sh"): "#!/usr/bin/env bash\nprintf '/synthetic/promtool\\n'\n",
		// the host's own programs decide nothing here
		filepath.Join(serverDir, "local", "suite-tools.sh"):                      "#!/usr/bin/env bash\nexit 0\n",
		filepath.Join(serverDir, "local", "test-parts.sh"):                       string(partsBytes),
		filepath.Join(workspaceRoot, "tests", "network-intensive-suite-lock.sh"): "#!/bin/sh\n[ \"$1\" = --verify-held ] && [ \"$2\" = run-all ]\n",
		filepath.Join(binDir, "go"): `#!/bin/sh
printf '%s\0' "${PWD#"$URNETWORK_ROOT"/}" "${WARP_TEST_ENV_FAIL_FAST:-}" "$@" >> "$URNETWORK_ROOT/go-invocations"
printf '\n' >> "$URNETWORK_ROOT/go-invocations"
if [ "$PWD" = "$URNETWORK_ROOT/server" ]; then
  if [ "$#" -lt 8 ] || [ "$1" != test ] || [ "$2" != -p=1 ] ||
     [ "$3" != -race ] || [ "$4" != -count=1 ] || [ "$5" != -timeout=5m ] ||
     [ "${WARP_TEST_ENV_FAIL_FAST:-}" != 1 ]; then
    printf 'unexpected admission invocation\n' >&2
    exit 86
  fi
  case "$6" in
    ./model) name=TestRedisAdmissionFixture ;;
    ./taskworker/work) name=TestTransferDebitTaskPartitionsAndBoundedContinuation ;;
    *) exit 86 ;;
  esac
  if [ "$7" = -list ]; then
    [ "$#" -eq 8 ] && [ "$8" = '^(TestRedisAdmission.*|TestAsyncDebit.*|TestTransferDebitTaskPartitionsAndBoundedContinuation|TestSettlementParticipantReadsDoNotHoldSharedGrant|TestRedisSettlementCompletesWithSharedFinancialRowsHeld|TestContractCreationSameNetworkLargeNContentionFree|TestContractSettlementSameNetworkLargeNContentionFree|TestPrivateProviderCreationDoesNotQueueOnSharedFinancialRows)$' ] || exit 86
    printf '%s\nok synthetic-package 0.001s\n' "$name"
    exit 0
  fi
  # -v prints the admission test's skip, if any, for RUN-ALL to count
  [ "$#" -eq 9 ] && [ "$7" = -run ] && [ "$8" = "^${name}$" ] && [ "$9" = -v ] || exit 86
  printf 'test-runner-admission\n'
  exit "${TEST_SERVER_RUNNER_ADMISSION_STATUS:-0}"
fi
"$TEST_SERVER_RUNNER_BINARY" -test.run="^${TEST_SERVER_RUNNER_TEST_NAME}$" -test.count=1
test_status=$?
if [ -n "${TEST_SERVER_RUNNER_UPSTREAM_STATUS:-}" ]; then
  printf '%s\n' "$test_status" > "$TEST_SERVER_RUNNER_UPSTREAM_STATUS"
fi
exit "$test_status"
`,
		filepath.Join(binDir, "grep"): grepScript,
		// the loopback Redis guard's listener census: lsof's columns, its
		// header only with a listener, and its exit 1 when it lists nothing
		filepath.Join(binDir, "lsof"): testServerRunnerLsofScript,
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return runnerPath, binDir, workspaceRoot
}

// A synthetic lsof listing TEST_SERVER_RUNNER_LISTENERS, one listener a line.
const testServerRunnerLsofScript = `#!/bin/sh
[ -n "${TEST_SERVER_RUNNER_LISTENERS:-}" ] || exit 1
printf 'COMMAND     PID   USER   FD   TYPE             DEVICE SIZE/OFF NODE NAME\n'
printf '%s\n' "$TEST_SERVER_RUNNER_LISTENERS"
`

// One lsof line for a TCP listener of command on address.
func testServerRunnerLsofListener(command string, address string) string {
	return command + " 27230 brien    5u  IPv4 0x1a2b3c4d5e6f7081      0t0  TCP " + address + " (LISTEN)"
}

// The runner refuses to start while a loopback Redis port, 6379 to 6427 on a
// loopback or wildcard address, is open outside Docker, before any test or
// test-env.sh; Docker's listeners, other ports, other addresses and the
// explicit opt-in pass, and the admission tests start.
func TestServerTestScriptRefusesALoopbackRedisPortOutsideDocker(t *testing.T) {
	for _, c := range []struct {
		listeners []string
		optIn     bool
		refused   bool
	}{
		{refused: false},
		{listeners: []string{testServerRunnerLsofListener("ssh", "127.0.0.1:6379")}, refused: true},
		{listeners: []string{testServerRunnerLsofListener("ssh", "127.0.0.1:6427")}, refused: true},
		{listeners: []string{testServerRunnerLsofListener("redis-ser", "*:6380")}, refused: true},
		{listeners: []string{testServerRunnerLsofListener("socat", "[::1]:6390")}, refused: true},
		{listeners: []string{testServerRunnerLsofListener("kubectl", "0.0.0.0:6400")}, refused: true},
		{listeners: []string{testServerRunnerLsofListener("ssh", "127.0.0.1:6379")}, optIn: true, refused: false},
		{listeners: []string{
			testServerRunnerLsofListener("com.docke", "10.213.0.1:6379"),
			testServerRunnerLsofListener("com.docke", "*:6379"),
			testServerRunnerLsofListener("ssh", "127.0.0.1:5432"),
			testServerRunnerLsofListener("ssh", "127.0.0.1:6432"),
			testServerRunnerLsofListener("ssh", "127.0.0.1:6378"),
			testServerRunnerLsofListener("ssh", "127.0.0.1:6428"),
			testServerRunnerLsofListener("ssh", "192.0.2.10:6379"),
		}, refused: false},
		{listeners: []string{
			testServerRunnerLsofListener("com.docke", "10.213.0.1:6379"),
			testServerRunnerLsofListener("ssh", "127.0.0.1:6381"),
		}, refused: true},
	} {
		runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nexit 87\n")
		environment := map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TEST_SERVER_RUNNER_ADMISSION_STATUS": "77",
			"TEST_SERVER_RUNNER_LISTENERS":        strings.Join(c.listeners, "\n"),
			"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
			"URNETWORK_ROOT":                      workspaceRoot,
		}
		if c.optIn {
			environment["URNETWORK_TEST_LOOPBACK_REDIS_OK"] = "1"
		}
		cmd := exec.Command("bash", runnerPath)
		cmd.Env = testCommandEnvironment(environment)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		_, err := cmd.Output()
		var exitErr *exec.ExitError
		_, invocationsErr := os.Stat(filepath.Join(workspaceRoot, "go-invocations"))
		if c.refused {
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 75 || !strings.Contains(stderr.String(), "refusing to start") {
				t.Errorf("listeners %q: runner = %v, %q; want a refusal with exit 75", c.listeners, err, stderr.String())
			}
			if !errors.Is(invocationsErr, os.ErrNotExist) {
				t.Errorf("listeners %q: a refused run invoked go", c.listeners)
			}
			continue
		}
		// the guard passed, so the first admission test ran and its status ended the run
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 77 || strings.Contains(stderr.String(), "refusing to start") {
			t.Errorf("listeners %q, opt-in %t: runner = %v, %q; want the admission tests' exit 77", c.listeners, c.optIn, err, stderr.String())
		}
		if invocationsErr != nil {
			t.Errorf("listeners %q, opt-in %t: the admission tests never ran: %v", c.listeners, c.optIn, invocationsErr)
		}
	}
}

// Without lsof the guard reads ss's listeners, and with neither it refuses to
// start rather than run unchecked.
func TestServerTestScriptChecksLoopbackRedisPortsWithSsOrRefuses(t *testing.T) {
	restrictedPath := []string{"/usr/bin", "/bin"}
	for _, directory := range restrictedPath {
		for _, tool := range []string{"lsof", "ss"} {
			if _, err := os.Stat(filepath.Join(directory, tool)); err == nil {
				t.Skipf("%s/%s is on the restricted PATH, so the fallbacks can't be isolated here", directory, tool)
			}
		}
	}
	for _, c := range []struct {
		ssOutput string
		status   int
	}{
		{ssOutput: "LISTEN 0 128 127.0.0.1:6379 0.0.0.0:* users:((\"ssh\",pid=27230,fd=5))", status: 75},
		{ssOutput: "LISTEN 0 128 [::]:6385 [::]:*", status: 75},
		{ssOutput: "LISTEN 0 4096 10.213.0.1:6379 0.0.0.0:* users:((\"docker-proxy\",pid=2,fd=4))\nLISTEN 0 4096 0.0.0.0:6379 0.0.0.0:* users:((\"docker-proxy\",pid=3,fd=4))", status: 77},
		{ssOutput: "", status: 77},
	} {
		runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nexit 87\n")
		if err := os.Remove(filepath.Join(binDir, "lsof")); err != nil {
			t.Fatal(err)
		}
		ssScript := "#!/bin/sh\nprintf '%s\\n' \"$TEST_SERVER_RUNNER_SS_OUTPUT\"\n"
		if err := os.WriteFile(filepath.Join(binDir, "ss"), []byte(ssScript), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", runnerPath)
		cmd.Env = testCommandEnvironment(map[string]string{
			"PATH":                                strings.Join(append([]string{binDir}, restrictedPath...), string(os.PathListSeparator)),
			"TEST_SERVER_RUNNER_ADMISSION_STATUS": "77",
			"TEST_SERVER_RUNNER_SS_OUTPUT":        c.ssOutput,
			"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
			"URNETWORK_ROOT":                      workspaceRoot,
		})
		output, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != c.status {
			t.Errorf("ss listing %q: runner = %v, %q; want exit %d", c.ssOutput, err, output, c.status)
		}
	}

	runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nexit 87\n")
	if err := os.Remove(filepath.Join(binDir, "lsof")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", runnerPath)
	cmd.Env = testCommandEnvironment(map[string]string{
		"PATH":                             strings.Join(append([]string{binDir}, restrictedPath...), string(os.PathListSeparator)),
		"URNETWORK_NETWORK_TEST_LOCK_HELD": "1",
		"URNETWORK_ROOT":                   workspaceRoot,
	})
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 69 || !strings.Contains(string(output), "neither lsof nor ss") {
		t.Errorf("without lsof or ss: runner = %v, %q; want a refusal with exit 69", err, output)
	}
	if _, err := os.Stat(filepath.Join(workspaceRoot, "go-invocations")); !errors.Is(err, os.ErrNotExist) {
		t.Error("an unchecked run invoked go")
	}
}

// Pins discovery and exact-case execution independently of caller test flags.
func testServerRunnerAdmissionInvocations() [][]string {
	var invocations [][]string
	for _, test := range []struct {
		packagePath string
		name        string
	}{
		{packagePath: "./model", name: "TestRedisAdmissionFixture"},
		{packagePath: "./taskworker/work", name: "TestTransferDebitTaskPartitionsAndBoundedContinuation"},
	} {
		prefix := []string{"server", "1", "test", "-p=1", "-race", "-count=1", "-timeout=5m", test.packagePath}
		invocations = append(invocations,
			append(append([]string{}, prefix...), "-list", testServerRunnerAdmissionPattern),
			append(append([]string{}, prefix...), "-run", "^"+test.name+"$", "-v"),
		)
	}
	return invocations
}

// Checks every command in order, including argument boundaries and fail-fast scope.
func requireTestServerRunnerInvocations(t *testing.T, workspaceRoot string, invocations [][]string) {
	t.Helper()
	record, err := os.ReadFile(filepath.Join(workspaceRoot, "go-invocations"))
	if err != nil {
		t.Fatal(err)
	}
	wantRecord := ""
	for _, invocation := range invocations {
		wantRecord += strings.Join(invocation, "\x00") + "\x00\n"
	}
	if string(record) != wantRecord {
		t.Fatalf("runner invocations = %q; want %q", record, wantRecord)
	}
}

// Binary-looking test output remains text throughout all five runner tiers, so
// grep cannot close successfully before the test process finishes writing.
func TestServerTestScriptTreatsBinaryOutputAsText(t *testing.T) {
	if os.Getenv(testServerRunnerChildMode) == "binary" {
		payload := []byte("test-runner-binary-prefix\nbinary:\x00record\n")
		payload = append(payload, bytes.Repeat([]byte("test-runner-binary-padding\n"), 32*1024)...)
		payload = append(payload, []byte("test-runner-binary-suffix\n")...)
		writtenByteCount, err := os.Stdout.Write(payload)
		if err != nil || writtenByteCount != len(payload) {
			os.Exit(141)
		}
		os.Exit(0)
	}

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	grepScript := `#!/bin/sh
text_mode=0
for argument do
  if [ "$argument" = --binary-files=text ] || [ "$argument" = -a ]; then text_mode=1; fi
done
if [ "$text_mode" != 1 ]; then exit 0; fi
exec "$TEST_SERVER_RUNNER_CAT"`
	runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, grepScript)
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	callerArgs := []string{"-run", "^Test selected fixture$", "-count=2", "-short", "-race=false"}
	cmd := exec.Command("bash", append([]string{runnerPath}, callerArgs...)...)
	cmd.Env = testCommandEnvironment(map[string]string{
		"WARP_TEST_ENV_FAIL_FAST":             "0",
		"TEST_SERVER_RUNNER_ADMISSION_STATUS": "0",
		"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TEST_SERVER_RUNNER_BINARY":           testBinary,
		"TEST_SERVER_RUNNER_CAT":              catPath,
		"TEST_SERVER_RUNNER_TEST_NAME":        "TestServerTestScriptTreatsBinaryOutputAsText",
		"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
		"URNETWORK_ROOT":                      workspaceRoot,
		testServerRunnerChildMode:             "binary",
	}, "TEST_SERVER_RUNNER_UPSTREAM_STATUS")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("runner rejected binary test output: %v\n%s", err, output)
	}
	for _, signature := range [][]byte{
		[]byte("test-runner-binary-prefix\n"),
		[]byte{0},
		[]byte("test-runner-binary-suffix\n"),
	} {
		if count := bytes.Count(output, signature); count != 5 {
			t.Fatalf("binary runner signature %q count = %d; want 5", signature, count)
		}
	}
	requireTestServerRunnerInvocations(t, workspaceRoot, append(testServerRunnerAdmissionInvocations(), [][]string{
		append([]string{"server/proxy", "0", "test", "-timeout", "30m", "-v"}, callerArgs...),
		append([]string{"server/connect/perfvar", "0", "test", "-timeout", "0", "-p=1", "-parallel=1", "-v"}, callerArgs...),
		append([]string{"server/connect/perfvar", "0", "test", "-timeout", "30m", "-p=1", "-parallel=1", "-short", "-v", "-race", "-cpuprofile", "profile/cpu", "-memprofile", "profile/memory"}, callerArgs...),
		append([]string{"server/geo/solve", "0", "test", "-timeout", "30m", "-v", "-run", "^TestSolveScaleExtrapolatesWithinBudget$"}, callerArgs...),
		append([]string{"server/fixture", "0", "test", "-timeout", "0", "-v", "-race", "-cpuprofile", "profile/cpu", "-memprofile", "profile/memory"}, callerArgs...),
	}...))
	selection, err := os.ReadFile(filepath.Join(workspaceRoot, "selector-invocation"))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(append(append([]string{"-race"}, callerArgs...), ""), "\x00"); string(selection) != want {
		t.Fatalf("canonical discovery arguments = %q; want %q", selection, want)
	}
	if count := bytes.Count(output, []byte("test-runner-admission\n")); count != 2 {
		t.Fatalf("admission completion count = %d; want 2", count)
	}
	if bytes.Contains(output, []byte("--- FAIL")) || bytes.Contains(output, []byte("[flaky]")) {
		t.Fatal("captured binary fixture leaked a synthetic failure signature")
	}
}

// A signaled filter closes the pipe and gives the upstream test process exit
// 141. The runner must preserve the filter's causal status instead.
func TestServerTestScriptReportsSignaledOutputFilter(t *testing.T) {
	if os.Getenv(testServerRunnerChildMode) == "filter-signal" {
		chunk := bytes.Repeat([]byte("test-runner-filter-padding\n"), 1024)
		for i := 0; i < 1024; i++ {
			writtenByteCount, err := os.Stdout.Write(chunk)
			if err != nil || writtenByteCount != len(chunk) {
				os.Exit(141)
			}
		}
		os.Exit(70)
	}

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	upstreamStatusPath := filepath.Join(t.TempDir(), "upstream-status")
	runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nkill -TERM \"$$\"\n")
	cmd := exec.Command("bash", runnerPath)
	cmd.Env = testCommandEnvironment(map[string]string{
		"WARP_TEST_ENV_FAIL_FAST":             "0",
		"TEST_SERVER_RUNNER_ADMISSION_STATUS": "0",
		"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TEST_SERVER_RUNNER_BINARY":           testBinary,
		"TEST_SERVER_RUNNER_TEST_NAME":        "TestServerTestScriptReportsSignaledOutputFilter",
		"TEST_SERVER_RUNNER_UPSTREAM_STATUS":  upstreamStatusPath,
		"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
		"URNETWORK_ROOT":                      workspaceRoot,
		testServerRunnerChildMode:             "filter-signal",
	})
	output, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 143 {
		t.Fatalf("runner filter failure = %v, %q; want exit 143", err, output)
	}
	requireTestServerRunnerInvocations(t, workspaceRoot, append(testServerRunnerAdmissionInvocations(), [][]string{
		{"server/proxy", "0", "test", "-timeout", "30m", "-v"},
	}...))
	upstreamStatusBytes, readErr := os.ReadFile(upstreamStatusPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(upstreamStatusBytes) != "141\n" {
		t.Fatalf("upstream status = %q; want 141", upstreamStatusBytes)
	}
	if count := strings.Count(string(output), "test output filter failed with status 143 (upstream test status 141)"); count != 1 {
		t.Fatalf("filter diagnostic count = %d; want 1", count)
	}
	if bytes.Contains(output, []byte("--- FAIL")) || bytes.Contains(output, []byte("[flaky]")) {
		t.Fatal("captured filter fixture leaked a synthetic failure signature")
	}
}

// A failed mandatory admission command forwards its exact status and prevents
// every filtered package, even when the caller requested a narrow test subset.
func TestServerTestScriptPropagatesAdmissionFailure(t *testing.T) {
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{53, 143} {
		runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nprintf 'unexpected-filter\\n' >> \"$URNETWORK_ROOT/filter-invocations\"\nexit 87\n")
		upstreamStatusPath := filepath.Join(workspaceRoot, "upstream-status")
		cmd := exec.Command("bash", runnerPath, "-run", "^Test selected fixture$", "-short")
		cmd.Env = testCommandEnvironment(map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TEST_SERVER_RUNNER_BINARY":           testBinary,
			"TEST_SERVER_RUNNER_TEST_NAME":        "TestServerTestScriptTreatsBinaryOutputAsText",
			"TEST_SERVER_RUNNER_ADMISSION_STATUS": strconv.Itoa(status),
			"TEST_SERVER_RUNNER_UPSTREAM_STATUS":  upstreamStatusPath,
			"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
			"URNETWORK_ROOT":                      workspaceRoot,
			"WARP_TEST_ENV_FAIL_FAST":             "0",
			testServerRunnerChildMode:             "binary",
		})
		output, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != status {
			t.Fatalf("admission status %d: runner = %v, %q", status, err, output)
		}
		requireTestServerRunnerInvocations(t, workspaceRoot, testServerRunnerAdmissionInvocations()[:2])
		for _, path := range []string{upstreamStatusPath, filepath.Join(workspaceRoot, "filter-invocations")} {
			if record, err := os.ReadFile(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("admission status %d ran a later child: record=%q err=%v", status, record, err)
			}
		}
		if bytes.Count(output, []byte("test-runner-admission\n")) != 1 ||
			bytes.Contains(output, []byte("test-runner-binary-prefix")) ||
			bytes.Contains(output, []byte("test output filter failed")) {
			t.Fatalf("admission status %d crossed the filtered-output boundary: %q", status, output)
		}
	}
}

// A successful filter must not mask a test failure or permit the next package.
func TestServerTestScriptPreservesUpstreamFailure(t *testing.T) {
	if os.Getenv(testServerRunnerChildMode) == "upstream-failure" {
		payload := []byte("test-runner-upstream-failure\n")
		writtenByteCount, err := os.Stdout.Write(payload)
		if err != nil || writtenByteCount != len(payload) {
			os.Exit(141)
		}
		os.Exit(70)
	}

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nexec \"$TEST_SERVER_RUNNER_CAT\"\n")
	upstreamStatusPath := filepath.Join(workspaceRoot, "upstream-status")
	cmd := exec.Command("bash", runnerPath)
	cmd.Env = testCommandEnvironment(map[string]string{
		"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TEST_SERVER_RUNNER_BINARY":           testBinary,
		"TEST_SERVER_RUNNER_CAT":              catPath,
		"TEST_SERVER_RUNNER_TEST_NAME":        "TestServerTestScriptPreservesUpstreamFailure",
		"TEST_SERVER_RUNNER_ADMISSION_STATUS": "0",
		"TEST_SERVER_RUNNER_UPSTREAM_STATUS":  upstreamStatusPath,
		"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
		"URNETWORK_ROOT":                      workspaceRoot,
		"WARP_TEST_ENV_FAIL_FAST":             "0",
		testServerRunnerChildMode:             "upstream-failure",
	})
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 70 {
		t.Fatalf("runner upstream failure = %v, %q; want exit 70", err, output)
	}
	requireTestServerRunnerInvocations(t, workspaceRoot, append(testServerRunnerAdmissionInvocations(), [][]string{
		{"server/proxy", "0", "test", "-timeout", "30m", "-v"},
	}...))
	upstreamStatusBytes, err := os.ReadFile(upstreamStatusPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(upstreamStatusBytes) != "70\n" {
		t.Fatalf("upstream status = %q; want 70", upstreamStatusBytes)
	}
	if bytes.Count(output, []byte("test-runner-admission\n")) != 2 ||
		bytes.Count(output, []byte("test-runner-upstream-failure\n")) != 1 ||
		bytes.Contains(output, []byte("test output filter failed")) {
		t.Fatalf("successful filter masked the upstream boundary: %q", output)
	}
}

// The six public native-fee roots build the sn release gate's exports
// themselves when none of the gate's variables is set, but their verifier runs
// only on Linux. So the runner always runs them on Linux, and on any other host
// leaves out exactly those six, from ./model and ./controller alone, only when
// none of the variables is set, and says so; any one of them set, even empty,
// runs them exactly as the caller asked.
func TestServerTestScriptLeavesNativeFeePublicRootsOutOnlyOffLinuxWithoutGateExports(t *testing.T) {
	if os.Getenv(testServerRunnerChildMode) == "native-fee-skip" {
		os.Exit(0)
	}

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	gateVariables := []string{
		"URNETWORK_NATIVE_FEE_SETTLEMENT_FIXTURE_DIRECTORY",
		"URNETWORK_NATIVE_FEE_SETTLEMENT_VERIFIER",
		"URNETWORK_NATIVE_FEE_SETTLEMENT_VERIFIER_SHA256",
	}
	// The six roots by exact name: the controller's other public-named test is a
	// pure unit test and always runs.
	skips := map[string][]string{
		"server/model":      {"-skip", "^TestStNativeFeeSettlementPublic(OwnedProofRetainsAllOriginals|MissingRefundKeepsFullCeiling|ProofRecoversLostSignerResult|FractionalConflictRevokesCredit)$"},
		"server/controller": {"-skip", "^TestNativeFeeControllerPublic(ProofSettlesWithoutSignerConfiguration|UnknownRefundKeepsOriginalCeiling)$"},
	}
	callerArgs := []string{"-run", "^Test selected fixture$", "-short"}
	packageInvocation := func(directory string, skip bool) []string {
		invocation := []string{directory, "0", "test", "-timeout", "0", "-v", "-race", "-cpuprofile", "profile/cpu", "-memprofile", "profile/memory"}
		if skip {
			invocation = append(invocation, skips[directory]...)
		}
		return append(invocation, callerArgs...)
	}
	allGateVariables := map[string]string{gateVariables[0]: "/synthetic/native-fee", gateVariables[1]: "/synthetic/native-fee-verifier/mainnet.test", gateVariables[2]: "sha256:synthetic"}
	for _, test := range []struct {
		name  string
		host  string
		set   map[string]string
		leave bool
	}{
		{"linux_no_gate_variable", "Linux", nil, false},
		{"linux_all_gate_variables", "Linux", allGateVariables, false},
		{"darwin_no_gate_variable", "Darwin", nil, true},
		{"darwin_fixture_directory", "Darwin", map[string]string{gateVariables[0]: "/synthetic/native-fee"}, false},
		{"darwin_verifier", "Darwin", map[string]string{gateVariables[1]: "/synthetic/native-fee-verifier/mainnet.test"}, false},
		{"darwin_empty_verifier_sha256", "Darwin", map[string]string{gateVariables[2]: ""}, false},
		{"darwin_all_gate_variables", "Darwin", allGateVariables, false},
		{"freebsd_no_gate_variable", "FreeBSD", nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			runnerPath, binDir, workspaceRoot := writeTestServerRunnerFixture(t, "#!/bin/sh\nexec \"$TEST_SERVER_RUNNER_CAT\"\n")
			serverDir := filepath.Join(workspaceRoot, "server")
			for _, directory := range []string{"model", "controller"} {
				if err := os.MkdirAll(filepath.Join(serverDir, directory), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			selector := "#!/usr/bin/env bash\nprintf './proxy\\n./connect/perfvar\\n./fixture\\n./model\\n./controller\\n'\n"
			if err := os.WriteFile(filepath.Join(serverDir, "test-dirs.sh"), []byte(selector), 0o700); err != nil {
				t.Fatal(err)
			}
			uname := "#!/bin/sh\n[ \"$#\" -eq 1 ] && [ \"$1\" = -s ] || exit 88\nprintf '%s\\n' \"$TEST_SERVER_RUNNER_UNAME\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "uname"), []byte(uname), 0o700); err != nil {
				t.Fatal(err)
			}
			overrides := map[string]string{
				"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"TEST_SERVER_RUNNER_BINARY":           testBinary,
				"TEST_SERVER_RUNNER_CAT":              catPath,
				"TEST_SERVER_RUNNER_TEST_NAME":        "TestServerTestScriptLeavesNativeFeePublicRootsOutOnlyOffLinuxWithoutGateExports",
				"TEST_SERVER_RUNNER_ADMISSION_STATUS": "0",
				"TEST_SERVER_RUNNER_UNAME":            test.host,
				"URNETWORK_NETWORK_TEST_LOCK_HELD":    "1",
				"URNETWORK_ROOT":                      workspaceRoot,
				"WARP_TEST_ENV_FAIL_FAST":             "0",
				testServerRunnerChildMode:             "native-fee-skip",
			}
			unset := []string{"TEST_SERVER_RUNNER_UPSTREAM_STATUS"}
			for _, name := range gateVariables {
				if value, ok := test.set[name]; ok {
					overrides[name] = value
				} else {
					unset = append(unset, name)
				}
			}
			cmd := exec.Command("bash", append([]string{runnerPath}, callerArgs...)...)
			cmd.Env = testCommandEnvironment(overrides, unset...)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("runner failed: %v\n%s", err, output)
			}
			requireTestServerRunnerInvocations(t, workspaceRoot, append(testServerRunnerAdmissionInvocations(), [][]string{
				append([]string{"server/proxy", "0", "test", "-timeout", "30m", "-v"}, callerArgs...),
				append([]string{"server/connect/perfvar", "0", "test", "-timeout", "0", "-p=1", "-parallel=1", "-v"}, callerArgs...),
				append([]string{"server/connect/perfvar", "0", "test", "-timeout", "30m", "-p=1", "-parallel=1", "-short", "-v", "-race", "-cpuprofile", "profile/cpu", "-memprofile", "profile/memory"}, callerArgs...),
				append([]string{"server/geo/solve", "0", "test", "-timeout", "30m", "-v", "-run", "^TestSolveScaleExtrapolatesWithinBudget$"}, callerArgs...),
				packageInvocation("server/fixture", false),
				packageInvocation("server/model", test.leave),
				packageInvocation("server/controller", test.leave),
			}...))
			notice := "test.sh: the six public native-fee roots are left out of ./model and ./controller: their sn verifier runs only on Linux, and this host is " + test.host + "\n"
			if count, want := strings.Count(string(output), notice), map[bool]int{false: 0, true: 1}[test.leave]; count != want {
				t.Fatalf("notice count = %d; want %d\n%s", count, want, output)
			}
		})
	}
}

// The manifest is an independently pinned description of the exact local
// vault/config boundary, including resources resolved from config/all.
func TestSuiteProxyResourceManifestMatchesFullLocalSuiteBoundary(t *testing.T) {
	manifestBytes, err := os.ReadFile(filepath.Join("local", "suite-resource-manifest.txt"))
	if err != nil {
		t.Fatal(err)
	}
	expectedLines := []string{"format=urnetwork-server-suite-resources-v1"}
	for _, resourceName := range suiteProxyTestVaultResourceNames {
		expectedLines = append(expectedLines, "vault="+resourceName)
	}
	for _, resourceName := range suiteProxyTestVaultTreeNames {
		expectedLines = append(expectedLines, "vault_tree="+resourceName)
	}
	configResourceNames := append([]string{}, suiteProxyTestLocalConfigResourceNames...)
	configResourceNames = append(configResourceNames, suiteProxyTestAllConfigResourceNames...)
	slices.Sort(configResourceNames)
	for _, resourceName := range configResourceNames {
		expectedLines = append(expectedLines, "config="+resourceName)
	}
	expectedManifest := strings.Join(expectedLines, "\n") + "\n"
	if string(manifestBytes) != expectedManifest {
		t.Fatalf("suite resource manifest = %q; want %q", manifestBytes, expectedManifest)
	}
}

// The release preflight falls back to checked-in, non-secret local resources
// when an isolated server checkout has no sibling vault or config repositories.
// Each unmanaged service name is resolved once; the probes and the exported
// attestation pin that one address for the rest of the run.
func TestTestEnvironmentScriptUsesPortableResources(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(
		probePath,
		[]byte("#!/bin/sh\nprintf '%s %s %s\\n' \"$1\" \"$2\" \"$3\" >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	resolverPath, resolverRecordPath := writeTestEnvironmentHostResolver(t, map[string][]string{
		localPostgresHost: {"192.0.2.61"},
		localRedisHost:    {"192.0.2.62"},
	})
	cmd := exec.Command(
		"bash",
		"-c",
		`source ./test-env.sh && printf '%s\n%s\n%s\n%s\n' "$WARP_ENV" "$WARP_VAULT_HOME" "$WARP_CONFIG_HOME" "$WARP_TEST_ENV_ATTESTED_ADDRS"`,
	)
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"WARP_HOME": t.TempDir(),
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
			"WARP_TEST_ENV_HOST_RESOLVER":                     resolverPath,
			"WARP_TEST_ENV_PROBE_RECORD":                      probeRecordPath,
			"WARP_TEST_ENV_TCP_PROBE":                         probePath,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":            "1",
			"BRINGYOUR_POSTGRES_HOSTNAME":                     localPostgresHost,
			"BRINGYOUR_REDIS_HOSTNAME":                        localRedisHost,
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("portable test environment preflight: %v\n%s", err, output)
	}
	lines := strings.Fields(string(output))
	expectedLines := []string{
		"local",
		filepath.Join(workingDirectory, "local", "testdata", "vault"),
		filepath.Join(workingDirectory, "local", "testdata", "config"),
		"192.0.2.61:5432,192.0.2.62:6379",
	}
	if !slices.Equal(lines, expectedLines) {
		t.Fatalf("configured environment = %q; want %q", lines, expectedLines)
	}
	probeRecord, err := os.ReadFile(probeRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	expectedProbeRecord := "postgres 192.0.2.61 5432\nredis 192.0.2.62 6379\n"
	if string(probeRecord) != expectedProbeRecord {
		t.Fatalf("service probes = %q; want %q", probeRecord, expectedProbeRecord)
	}
	if queried := readTestEnvironmentResolverRecord(t, resolverRecordPath); !slices.Equal(queried, []string{localPostgresHost, localRedisHost}) {
		t.Fatalf("resolved names = %q; want each service name once", queried)
	}
}

// Public DNS answers the local service names with 127.0.0.1, so an unmanaged
// name that resolves to loopback, or to more than one address, cannot be
// pinned and stops the run before any probe. Explicit loopback authorities
// remain available through the private portable root.
func TestTestEnvironmentScriptRefusesUnmanagedNameWithoutOnePinnableAddress(t *testing.T) {
	tests := []struct {
		name      string
		answers   []string
		errorText string
	}{
		{
			name:      "loopback answer",
			answers:   []string{"127.0.0.1"},
			errorText: "postgres host " + localPostgresHost + " resolves to loopback 127.0.0.1",
		},
		{
			name:      "several answers",
			answers:   []string{"192.0.2.61", "192.0.2.63"},
			errorText: "postgres host " + localPostgresHost + " resolves to 2 addresses",
		},
		{
			name:      "no answer",
			answers:   []string{},
			errorText: "postgres host " + localPostgresHost + " resolves to 0 addresses",
		},
	}
	for _, test := range tests {
		probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
		resolverPath, _ := writeTestEnvironmentHostResolver(t, map[string][]string{
			localPostgresHost: test.answers,
			localRedisHost:    {"192.0.2.62"},
		})
		cmd := exec.Command(
			"bash",
			"-c",
			`export WARP_TEST_ENV_ATTESTED_ADDRS=192.0.2.99:1
source ./test-env.sh
status=$?
printf 'attestation=%s\n' "${WARP_TEST_ENV_ATTESTED_ADDRS-unset}"
exit "$status"`,
		)
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"WARP_HOME": t.TempDir(),
				"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
				"WARP_TEST_ENV_HOST_RESOLVER":                     resolverPath,
				"WARP_TEST_ENV_PROBE_RECORD":                      probeRecordPath,
				"WARP_TEST_ENV_TCP_PROBE":                         filepath.Join(t.TempDir(), "unused-probe"),
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":            "1",
				"BRINGYOUR_POSTGRES_HOSTNAME":                     localPostgresHost,
				"BRINGYOUR_REDIS_HOSTNAME":                        localRedisHost,
			},
			"WARP_ENV",
			"WARP_VAULT_HOME",
			"WARP_CONFIG_HOME",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.errorText) {
			t.Errorf("%s: preflight = %v, %q; want %q", test.name, err, output, test.errorText)
		}
		if !strings.Contains(string(output), "attestation=unset") {
			t.Errorf("%s: a refused preflight left an attestation exported: %q", test.name, output)
		}
		if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: unpinnable service name reached a probe: %v", test.name, err)
		}
	}
}

// Unmanaged services named 127.0.0.1 without the private portable root would
// attest 127.0.0.1:5432 and 127.0.0.1:6379, which on a host running the
// production data tunnel are production. The preflight refuses before any
// probe and leaves no attestation.
func TestTestEnvironmentScriptRefusesUnmanagedLoopbackWithoutPrivateRoot(t *testing.T) {
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf 'called\\n' >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(
		"bash",
		"-c",
		`source ./test-env.sh
status=$?
printf 'attestation=%s\n' "${WARP_TEST_ENV_ATTESTED_ADDRS-unset}"
exit "$status"`,
	)
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"WARP_HOME": t.TempDir(),
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
			"WARP_TEST_ENV_PROBE_RECORD":                      probeRecordPath,
			"WARP_TEST_ENV_TCP_PROBE":                         probePath,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":            "1",
			"BRINGYOUR_POSTGRES_HOSTNAME":                     "127.0.0.1",
			"BRINGYOUR_REDIS_HOSTNAME":                        "127.0.0.1",
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "loopback services need the private portable root") {
		t.Fatalf("unmanaged loopback preflight = %v, %q; want a private-root refusal", err, output)
	}
	if !strings.Contains(string(output), "attestation=unset") {
		t.Fatalf("a refused preflight left an attestation exported: %q", output)
	}
	if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unmanaged loopback service reached a probe: %v", err)
	}
}

// Suite-proxy mode consumes only the repository owner's stable direct-endpoint
// attestation and explicit resource roots, then retains the bounded probes.
func TestTestEnvironmentScriptAcceptsSuiteProxyState(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	binDir := writeTestEnvironmentSuiteProxyTools(t)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(
		probePath,
		[]byte("#!/bin/sh\nprintf '%s %s %s\\n' \"$1\" \"$2\" \"$3\" >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(
		"bash",
		"-c",
		`source ./test-env.sh && printf '%s\n%s\n%s\n%s\n' "$BRINGYOUR_POSTGRES_HOSTNAME" "$BRINGYOUR_REDIS_HOSTNAME" "$TEST_ENV_SUITE_PROXY_MODE" "$WARP_TEST_ENV_ATTESTED_ADDRS"`,
	)
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
			"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
			"WARP_CONFIG_HOME":                    configDir,
			"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
			"WARP_TEST_ENV_TCP_PROBE":             probePath,
			"WARP_VAULT_HOME":                     vaultDir,
		},
		"BRINGYOUR_POSTGRES_HOSTNAME",
		"BRINGYOUR_REDIS_HOSTNAME",
		"WARP_ENV",
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("suite proxy test environment: %v\n%s", err, output)
	}
	// The suite proxy's direct host-IP endpoints are the run's only attestation.
	expectedOutput := suiteProxyTestAddress + "\n" + suiteProxyTestAddress + "\n1\n" +
		suiteProxyTestAddress + ":15432," + suiteProxyTestAddress + ":16379\n"
	if string(output) != expectedOutput {
		t.Fatalf("suite proxy exports = %q; want %q", output, expectedOutput)
	}
	probeRecord, err := os.ReadFile(probeRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	expectedProbes := "postgres " + suiteProxyTestAddress + " 15432\n" +
		"redis " + suiteProxyTestAddress + " 16379\n"
	if string(probeRecord) != expectedProbes {
		t.Fatalf("suite proxy probes = %q; want %q", probeRecord, expectedProbes)
	}
}

// Managed-local test state and both portable escape selectors cannot be mixed
// with the separately owned suite proxy topology.
func TestTestEnvironmentScriptKeepsSuiteProxyModeExclusive(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		errorText string
	}{
		{
			name: "portable resources",
			overrides: map[string]string{
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES": "1",
			},
			errorText: "mutually exclusive with portable or unmanaged services",
		},
		{
			name: "unmanaged services",
			overrides: map[string]string{
				"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":            "1",
			},
			errorText: "mutually exclusive with portable or unmanaged services",
		},
		{
			name: "managed local state",
			overrides: map[string]string{
				"WARP_TEST_ENV_TCP_PROBE":               filepath.Join(t.TempDir(), "probe"),
				"WARP_TEST_ENV_TEST_HOSTS_FILE":         filepath.Join(t.TempDir(), "hosts"),
				"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": filepath.Join(t.TempDir(), "lock"),
			},
			errorText: "mutually exclusive with managed-local state paths",
		},
	}

	for _, test := range tests {
		overrides := map[string]string{
			"WARP_CONFIG_HOME":                    t.TempDir(),
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": filepath.Join(t.TempDir(), "state"),
			"WARP_VAULT_HOME":                     t.TempDir(),
		}
		for name, value := range test.overrides {
			overrides[name] = value
		}
		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(overrides, "WARP_ENV")
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.errorText) {
			t.Fatalf("%s mixed suite proxy mode = %v, %q; want %q", test.name, err, output, test.errorText)
		}
	}
}

// Suite mode never guesses resource repositories: both absolute roots must be
// explicit and contain the complete vault/config resource set.
func TestTestEnvironmentScriptRequiresExplicitSuiteProxyResources(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	tests := []struct {
		name      string
		overrides map[string]string
		errorText string
	}{
		{
			name: "missing config root",
			overrides: map[string]string{
				"WARP_VAULT_HOME": t.TempDir(),
			},
			errorText: "requires explicit WARP_VAULT_HOME and WARP_CONFIG_HOME",
		},
		{
			name: "relative root",
			overrides: map[string]string{
				"WARP_CONFIG_HOME": "relative/config",
				"WARP_VAULT_HOME":  t.TempDir(),
			},
			errorText: "resource roots must be absolute paths",
		},
	}
	for _, test := range tests {
		test.overrides["WARP_TEST_ENV_SUITE_PROXY_STATE_DIR"] = stateDir
		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(
			test.overrides,
			"WARP_CONFIG_HOME",
			"WARP_ENV",
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
			"WARP_VAULT_HOME",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.errorText) {
			t.Fatalf("%s suite resource roots = %v, %q; want %q", test.name, err, output, test.errorText)
		}
	}
}

// Password hashing is part of the ordinary full suite, so an otherwise valid
// explicit suite vault missing password.yml fails before its first DB probe.
func TestTestEnvironmentScriptRejectsSuiteProxyVaultWithoutPassword(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	if err := os.Remove(filepath.Join(vaultDir, "local", "password.yml")); err != nil {
		t.Fatal(err)
	}
	binDir := writeTestEnvironmentSuiteProxyTools(t)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf called >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
			"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
			"WARP_CONFIG_HOME":                    configDir,
			"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
			"WARP_TEST_ENV_TCP_PROBE":             probePath,
			"WARP_VAULT_HOME":                     vaultDir,
		},
		"BRINGYOUR_POSTGRES_HOSTNAME",
		"BRINGYOUR_REDIS_HOSTNAME",
		"WARP_ENV",
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "password.yml") ||
		!strings.Contains(string(output), "required resource is missing") {
		t.Fatalf("missing suite password resource = %v, %q", err, output)
	}
	if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing password resource reached probe: %v", err)
	}
}

// Config/all data is part of the same checked-in boundary as credentials; a
// missing non-secret manifest entry also stops before the first service probe.
func TestTestEnvironmentScriptRejectsSuiteProxyConfigManifestGap(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	if err := os.Remove(filepath.Join(configDir, "all", "apple_roots.pem")); err != nil {
		t.Fatal(err)
	}
	binDir := writeTestEnvironmentSuiteProxyTools(t)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf called >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
			"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
			"WARP_CONFIG_HOME":                    configDir,
			"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
			"WARP_TEST_ENV_TCP_PROBE":             probePath,
			"WARP_VAULT_HOME":                     vaultDir,
		},
		"BRINGYOUR_POSTGRES_HOSTNAME",
		"BRINGYOUR_REDIS_HOSTNAME",
		"WARP_ENV",
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "apple_roots.pem") ||
		!strings.Contains(string(output), "required resource is missing") {
		t.Fatalf("missing suite config resource = %v, %q", err, output)
	}
	if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing config resource reached probe: %v", err)
	}
}

// A nested config resource (mmdb/places.yml) resolves as the Go resolver
// resolves it: directly under a root, or through a version directory at any
// level (the default layout above, all/mmdb/<date>/places.yml), but never
// through a version-directory symlink; a missing one stops preflight before
// the first service probe.
func TestTestEnvironmentScriptResolvesSuiteProxyNestedConfigResource(t *testing.T) {
	for _, layout := range []string{"flat", "missing", "symlinked version"} {
		stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
		vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
			t,
			"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
			"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
		)
		versionDir := filepath.Join(configDir, "all", "mmdb", "2026.9.23")
		switch layout {
		case "flat":
			// the portable fixture writes config/mmdb/places.yml
			if err := os.MkdirAll(filepath.Join(configDir, "mmdb"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(versionDir, "places.yml"), filepath.Join(configDir, "mmdb", "places.yml")); err != nil {
				t.Fatal(err)
			}
		case "missing":
			if err := os.Remove(filepath.Join(versionDir, "places.yml")); err != nil {
				t.Fatal(err)
			}
		case "symlinked version":
			retainedDir := filepath.Join(t.TempDir(), "retained")
			if err := os.Rename(versionDir, retainedDir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(retainedDir, versionDir); err != nil {
				t.Fatal(err)
			}
		}
		binDir := writeTestEnvironmentSuiteProxyTools(t)
		probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
		probePath := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(
			probePath,
			[]byte("#!/bin/sh\nprintf '%s %s %s\\n' \"$1\" \"$2\" \"$3\" >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
			0o700,
		); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
				"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
				"WARP_CONFIG_HOME":                    configDir,
				"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
				"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
				"WARP_TEST_ENV_TCP_PROBE":             probePath,
				"WARP_VAULT_HOME":                     vaultDir,
			},
			"BRINGYOUR_POSTGRES_HOSTNAME",
			"BRINGYOUR_REDIS_HOSTNAME",
			"WARP_ENV",
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
		)
		output, err := cmd.CombinedOutput()
		_, probeErr := os.Stat(probeRecordPath)
		if layout == "flat" {
			if err != nil || probeErr != nil {
				t.Fatalf("%s place list = %v, probes %v, %q", layout, err, probeErr, output)
			}
			continue
		}
		if err == nil || !strings.Contains(string(output), "mmdb/places.yml") ||
			!strings.Contains(string(output), "required resource is missing") {
			t.Fatalf("%s place list = %v, %q", layout, err, output)
		}
		if !errors.Is(probeErr, os.ErrNotExist) {
			t.Fatalf("%s place list reached probe: %v", layout, probeErr)
		}
	}
}

// Runs suite preflight with an inert probe and requires TLS validation to stop
// before that probe can observe either service endpoint.
func requireTestEnvironmentSuiteProxyTlsRejection(
	t *testing.T,
	stateDir string,
	vaultDir string,
	configDir string,
	description string,
) {
	t.Helper()
	binDir := writeTestEnvironmentSuiteProxyTools(t)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf called >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
			"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
			"WARP_CONFIG_HOME":                    configDir,
			"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
			"WARP_TEST_ENV_TCP_PROBE":             probePath,
			"WARP_VAULT_HOME":                     vaultDir,
		},
		"BRINGYOUR_POSTGRES_HOSTNAME",
		"BRINGYOUR_REDIS_HOSTNAME",
		"WARP_ENV",
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "TLS certificate/key pair is incomplete") ||
		!strings.Contains(string(output), "required complete resource tree is missing") {
		t.Fatalf("%s = %v, %q", description, err, output)
	}
	if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s reached service probes: %v", description, err)
	}
}

// Nested versioned TLS assets are resolved through vault/all rather than a flat
// local resource, so an overlay that preserves only vault/local must fail before
// any service probe or database test starts.
func TestTestEnvironmentScriptRejectsSuiteProxyVaultTreeGap(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	if err := os.Remove(filepath.Join(
		vaultDir,
		"all",
		"tls",
		"2026.9.2",
		"ur.network",
		"ur.network.key",
	)); err != nil {
		t.Fatal(err)
	}
	requireTestEnvironmentSuiteProxyTlsRejection(
		t,
		stateDir,
		vaultDir,
		configDir,
		"missing suite TLS key",
	)
}

// A certificate and key in different version directories are not a usable
// resolver result, even when both leaf paths exist somewhere in the TLS tree.
func TestTestEnvironmentScriptRejectsSuiteProxySplitVersionTlsPair(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	sourcePath := filepath.Join(
		vaultDir,
		"all",
		"tls",
		"2026.9.2",
		"ur.network",
		"ur.network.key",
	)
	targetDir := filepath.Join(vaultDir, "all", "tls", "2026.9.3", "ur.network")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(sourcePath, filepath.Join(targetDir, "ur.network.key")); err != nil {
		t.Fatal(err)
	}
	requireTestEnvironmentSuiteProxyTlsRejection(
		t,
		stateDir,
		vaultDir,
		configDir,
		"split-version suite TLS pair",
	)
}

// A direct root leaf precedes every versioned root/local/all candidate, so it
// cannot be allowed to combine with the key from a later complete pair.
func TestTestEnvironmentScriptRejectsSuiteProxyPartialDirectTlsPair(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	hostDir := filepath.Join(vaultDir, "tls", "ur.network")
	if err := os.MkdirAll(hostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostDir, "ur.network.crt"), []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireTestEnvironmentSuiteProxyTlsRejection(
		t,
		stateDir,
		vaultDir,
		configDir,
		"partial direct suite TLS pair",
	)
}

// A lower complete rotation does not make higher independently selected
// certificate and key versions safe to combine.
func TestTestEnvironmentScriptRejectsSuiteProxyHigherSplitTlsPair(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	certDir := filepath.Join(vaultDir, "all", "tls", "2026.9.3", "ur.network")
	keyDir := filepath.Join(vaultDir, "all", "tls", "2026.9.4", "ur.network")
	for _, path := range []string{certDir, keyDir} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(certDir, "ur.network.crt"), []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "ur.network.key"), []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireTestEnvironmentSuiteProxyTlsRejection(
		t,
		stateDir,
		vaultDir,
		configDir,
		"higher split-version suite TLS pair",
	)
}

// Coreos semver accepts empty prerelease and metadata suffixes, so shell
// preflight must not ignore partial rotations under either directory alias.
func TestTestEnvironmentScriptRejectsSuiteProxyEmptySemverSuffixTlsPartialPair(t *testing.T) {
	for _, suffix := range []string{"-", "+"} {
		stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
		vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
			t,
			"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
			"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
		)
		hostDir := filepath.Join(vaultDir, "all", "tls", "2026.9.3"+suffix, "ur.network")
		if err := os.MkdirAll(hostDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hostDir, "ur.network.crt"), []byte("synthetic\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		requireTestEnvironmentSuiteProxyTlsRejection(
			t,
			stateDir,
			vaultDir,
			configDir,
			"empty semver suffix "+suffix+" partial suite TLS pair",
		)
	}
}

// Resource authorities are expanded first and then compared to both direct
// attested endpoints; reachability cannot mask a root or port mismatch.
func TestTestEnvironmentScriptRejectsSuiteProxyAuthorityMismatch(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15433",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	binDir := writeTestEnvironmentSuiteProxyTools(t)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf called >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
			"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
			"WARP_CONFIG_HOME":                    configDir,
			"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
			"WARP_TEST_ENV_TCP_PROBE":             probePath,
			"WARP_VAULT_HOME":                     vaultDir,
		},
		"BRINGYOUR_POSTGRES_HOSTNAME",
		"BRINGYOUR_REDIS_HOSTNAME",
		"WARP_ENV",
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "PostgreSQL resource authority does not match") {
		t.Fatalf("suite authority mismatch = %v, %q", err, output)
	}
	if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("authority mismatch reached service probes: %v", err)
	}
}

// Malformed ids, owner/readiness disagreement, an unpublished sentinel, a
// stale argv challenge, and loopback endpoints all stop before reachability.
func TestTestEnvironmentScriptRejectsInvalidSuiteProxyState(t *testing.T) {
	tests := []struct {
		name          string
		host          string
		challenge     string
		mutate        func(t *testing.T, stateDir string)
		expectedError string
	}{
		{
			name:          "owner token mismatch",
			host:          suiteProxyTestAddress,
			challenge:     suiteProxyTestToken,
			expectedError: "immutable snapshot",
			mutate: func(t *testing.T, stateDir string) {
				t.Helper()
				ownerPath := filepath.Join(stateDir, "owner")
				contents, err := os.ReadFile(ownerPath)
				if err != nil {
					t.Fatal(err)
				}
				changed := strings.Replace(string(contents), suiteProxyTestToken, "other-owner-token", 1)
				if err := os.WriteFile(ownerPath, []byte(changed), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "malformed proxy id",
			host:          suiteProxyTestAddress,
			challenge:     suiteProxyTestToken,
			expectedError: "PostgreSQL proxy id is malformed",
			mutate: func(t *testing.T, stateDir string) {
				t.Helper()
				recordPath := filepath.Join(stateDir, "ready", "record")
				contents, err := os.ReadFile(recordPath)
				if err != nil {
					t.Fatal(err)
				}
				changed := strings.Replace(string(contents), strings.Repeat("d", 64), "short", 1)
				if err := os.WriteFile(recordPath, []byte(changed), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "not published",
			host:          suiteProxyTestAddress,
			challenge:     suiteProxyTestToken,
			expectedError: "readiness sentinel is missing",
			mutate: func(t *testing.T, stateDir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(stateDir, "ready", "published")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "stale owner challenge",
			host:          suiteProxyTestAddress,
			challenge:     "other-owner-token",
			expectedError: "owner process challenge is not live",
		},
		{
			name:          "loopback endpoint",
			host:          "127.0.0.1",
			challenge:     suiteProxyTestToken,
			expectedError: "must be a non-loopback unicast address",
		},
	}

	for _, test := range tests {
		stateDir := writeTestEnvironmentSuiteProxyState(t, test.host, "15432", "16379")
		if test.mutate != nil {
			test.mutate(t, stateDir)
		}
		vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
			t,
			"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
			"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
		)
		binDir := writeTestEnvironmentSuiteProxyTools(t)
		probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
		probePath := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf called >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"SUITE_TEST_HOST_IP":                  test.host,
				"SUITE_TEST_OWNER_TOKEN":              test.challenge,
				"WARP_CONFIG_HOME":                    configDir,
				"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
				"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
				"WARP_TEST_ENV_TCP_PROBE":             probePath,
				"WARP_VAULT_HOME":                     vaultDir,
			},
			"BRINGYOUR_POSTGRES_HOSTNAME",
			"BRINGYOUR_REDIS_HOSTNAME",
			"WARP_ENV",
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.expectedError) {
			t.Fatalf("%s invalid suite proxy state = %v, %q; want %q", test.name, err, output, test.expectedError)
		}
		if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s invalid state reached probe: %v", test.name, err)
		}
	}
}

// The saved token/generation snapshot is checked after both probes, catching a
// readiness replacement that occurs while services are being contacted.
func TestTestEnvironmentScriptRejectsSuiteProxyStateChangedDuringProbes(t *testing.T) {
	stateDir := writeTestEnvironmentSuiteProxyState(t, suiteProxyTestAddress, "15432", "16379")
	vaultDir, configDir := writeTestEnvironmentSuiteProxyResources(
		t,
		"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432",
		"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379",
	)
	binDir := writeTestEnvironmentSuiteProxyTools(t)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	probe := `#!/bin/sh
printf '%s %s %s\n' "$1" "$2" "$3" >> "$WARP_TEST_ENV_PROBE_RECORD"
if [ "$1" = redis ]; then
  sed 's/generation=test-generation/generation=replaced-generation/' \
    "$WARP_TEST_ENV_SUITE_PROXY_STATE_DIR/ready/record" > \
    "$WARP_TEST_ENV_SUITE_PROXY_STATE_DIR/ready/record.changed"
  /bin/mv "$WARP_TEST_ENV_SUITE_PROXY_STATE_DIR/ready/record.changed" \
    "$WARP_TEST_ENV_SUITE_PROXY_STATE_DIR/ready/record"
fi
`
	if err := os.WriteFile(probePath, []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"SUITE_TEST_HOST_IP":                  suiteProxyTestAddress,
			"SUITE_TEST_OWNER_TOKEN":              suiteProxyTestToken,
			"WARP_CONFIG_HOME":                    configDir,
			"WARP_TEST_ENV_PROBE_RECORD":          probeRecordPath,
			"WARP_TEST_ENV_SUITE_PROXY_STATE_DIR": stateDir,
			"WARP_TEST_ENV_TCP_PROBE":             probePath,
			"WARP_VAULT_HOME":                     vaultDir,
		},
		"BRINGYOUR_POSTGRES_HOSTNAME",
		"BRINGYOUR_REDIS_HOSTNAME",
		"WARP_ENV",
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "suite proxy state changed during service probes") {
		t.Fatalf("suite proxy TOCTOU = %v, %q", err, output)
	}
	probeRecord, readErr := os.ReadFile(probeRecordPath)
	if readErr != nil || strings.Count(string(probeRecord), "\n") != 2 {
		t.Fatalf("bounded probes before stable-snapshot rejection = %q, %v", probeRecord, readErr)
	}
}

// Legacy aliases and a launcher still starting have no complete readiness
// proof, so both stop before even a synthetic service probe can run.
func TestTestEnvironmentScriptRejectsUnattestedLocalTopology(t *testing.T) {
	tests := []struct {
		name        string
		halfStarted bool
		errorText   string
	}{
		{
			name:        "legacy unmanaged aliases",
			halfStarted: false,
			errorText:   "lock has no readable owner",
		},
		{
			name:        "launcher has not published readiness",
			halfStarted: true,
			errorText:   "readiness attestation is missing",
		},
	}

	for _, test := range tests {
		stateDir := t.TempDir()
		lockDir := filepath.Join(stateDir, "run-local.lock")
		hostsPath := filepath.Join(stateDir, "hosts")
		probeRecordPath := filepath.Join(stateDir, "probe-record")
		probePath := filepath.Join(stateDir, "probe")
		hosts := "10.211.55.3 local-pg.bringyour.com\n" +
			"10.211.55.3 local-redis.bringyour.com\n"
		if test.halfStarted {
			hosts = "127.0.0.1 localhost\n" + localHostsMarkerBegin + "\n" +
				localDedicatedAddress + " " + localPostgresHost + "\n" +
				localDedicatedAddress + " " + localRedisHost + "\n" + localHostsMarkerEnd + "\n"
			if err := os.Mkdir(lockDir, 0o700); err != nil {
				t.Fatalf("%s: create lock: %v", test.name, err)
			}
			if err := os.WriteFile(filepath.Join(lockDir, "owner"), []byte("test-owner\n"), 0o600); err != nil {
				t.Fatalf("%s: write owner: %v", test.name, err)
			}
			if err := os.WriteFile(filepath.Join(lockDir, "ready.pending"), []byte("partial\n"), 0o600); err != nil {
				t.Fatalf("%s: write pending readiness: %v", test.name, err)
			}
		}
		if err := os.WriteFile(hostsPath, []byte(hosts), 0o600); err != nil {
			t.Fatalf("%s: write hosts: %v", test.name, err)
		}
		if err := os.WriteFile(
			probePath,
			[]byte("#!/bin/sh\nprintf 'called\\n' >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
			0o700,
		); err != nil {
			t.Fatalf("%s: write probe: %v", test.name, err)
		}

		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
				"WARP_TEST_ENV_PROBE_RECORD":            probeRecordPath,
				"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
				"WARP_TEST_ENV_TCP_PROBE":               probePath,
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
				"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
				"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
			},
			"WARP_ENV",
			"WARP_VAULT_HOME",
			"WARP_CONFIG_HOME",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.errorText) ||
			!strings.Contains(string(output), "launcher-managed local services are not ready") {
			t.Errorf("%s: preflight = %v, %q; want early ownership failure", test.name, err, output)
		}
		if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: ownership failure reached service probe: %v", test.name, err)
		}
	}
}

// A complete attestation tied to the live lock, selected endpoints, and sole
// managed aliases admits the first-attempt service probes once both names
// resolve to the launcher's address. The probes and the exported attestation
// use that address literal, never a name that could re-resolve later.
func TestTestEnvironmentScriptAcceptsLauncherManagedServices(t *testing.T) {
	lockDir, hostsPath := writeTestEnvironmentLauncherState(
		t,
		localPostgresHost,
		"5432",
		localRedisHost,
		"6379",
	)
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(
		probePath,
		[]byte("#!/bin/sh\nprintf '%s %s %s\\n' \"$1\" \"$2\" \"$3\" >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	resolverPath, resolverRecordPath := writeTestEnvironmentHostResolver(t, map[string][]string{
		localPostgresHost: {localDedicatedAddress},
		localRedisHost:    {localDedicatedAddress},
	})
	cmd := exec.Command("bash", "-c", `source ./test-env.sh && printf '%s\n' "$WARP_TEST_ENV_ATTESTED_ADDRS"`)
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
			"WARP_TEST_ENV_HOST_RESOLVER":           resolverPath,
			"WARP_TEST_ENV_PROBE_RECORD":            probeRecordPath,
			"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
			"WARP_TEST_ENV_TCP_PROBE":               probePath,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
			"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
			"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("managed service preflight: %v\n%s", err, output)
	}
	expectedAttestation := localDedicatedAddress + ":5432," + localDedicatedAddress + ":6379\n"
	if string(output) != expectedAttestation {
		t.Fatalf("managed attestation = %q; want %q", output, expectedAttestation)
	}
	probeRecord, err := os.ReadFile(probeRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	expected := "postgres " + localDedicatedAddress + " 5432\n" +
		"redis " + localDedicatedAddress + " 6379\n"
	if string(probeRecord) != expected {
		t.Fatalf("managed service probes = %q; want %q", probeRecord, expected)
	}
	if queried := readTestEnvironmentResolverRecord(t, resolverRecordPath); !slices.Equal(queried, []string{localPostgresHost, localRedisHost}) {
		t.Fatalf("resolved names = %q; want both managed names checked once", queried)
	}
}

// Public DNS answers both local service names with 127.0.0.1, where a
// production data tunnel can listen. However valid the launcher's lock, record
// and hosts block look, a managed name the resolver does not map only to the
// launcher's address stops the run before any probe and leaves no attestation.
func TestTestEnvironmentScriptRefusesManagedNameResolvingElsewhere(t *testing.T) {
	tests := []struct {
		name           string
		postgresAnswer []string
		redisAnswer    []string
		errorText      string
	}{
		{
			name:           "postgres name falls through to public loopback",
			postgresAnswer: []string{"127.0.0.1"},
			redisAnswer:    []string{localDedicatedAddress},
			errorText:      "postgres host " + localPostgresHost + " (port 5432) resolves to loopback 127.0.0.1",
		},
		{
			name:           "redis name falls through to public loopback",
			postgresAnswer: []string{localDedicatedAddress},
			redisAnswer:    []string{"127.0.0.1"},
			errorText:      "redis host " + localRedisHost + " (port 6379) resolves to loopback 127.0.0.1",
		},
		{
			name:           "IPv6 loopback",
			postgresAnswer: []string{localDedicatedAddress},
			redisAnswer:    []string{"::1"},
			errorText:      "redis host " + localRedisHost + " (port 6379) resolves to loopback ::1",
		},
		{
			name:           "other loopback address",
			postgresAnswer: []string{"127.0.0.2"},
			redisAnswer:    []string{localDedicatedAddress},
			errorText:      "resolves to loopback 127.0.0.2",
		},
		{
			name:           "loopback merged with the managed mapping",
			postgresAnswer: []string{localDedicatedAddress, "127.0.0.1"},
			redisAnswer:    []string{localDedicatedAddress},
			errorText:      "resolves to loopback 127.0.0.1",
		},
		{
			name:           "another address",
			postgresAnswer: []string{localDedicatedAddress},
			redisAnswer:    []string{"198.51.100.9"},
			errorText:      "redis host " + localRedisHost + " (port 6379) resolves to 198.51.100.9, not the launcher-attested " + localDedicatedAddress,
		},
		{
			name:           "no address",
			postgresAnswer: []string{},
			redisAnswer:    []string{localDedicatedAddress},
			errorText:      "postgres host " + localPostgresHost + " resolved to no address",
		},
		{
			name:           "resolver failure",
			postgresAnswer: nil,
			redisAnswer:    []string{localDedicatedAddress},
			errorText:      "postgres host " + localPostgresHost + " did not resolve",
		},
	}
	for _, test := range tests {
		lockDir, hostsPath := writeTestEnvironmentLauncherState(t, localPostgresHost, "5432", localRedisHost, "6379")
		answers := map[string][]string{localRedisHost: test.redisAnswer}
		if test.postgresAnswer != nil {
			answers[localPostgresHost] = test.postgresAnswer
		}
		resolverPath, _ := writeTestEnvironmentHostResolver(t, answers)
		probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
		probePath := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf 'called\\n' >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"), 0o700); err != nil {
			t.Fatalf("%s: write probe: %v", test.name, err)
		}
		cmd := exec.Command(
			"bash",
			"-c",
			`export WARP_TEST_ENV_ATTESTED_ADDRS=192.0.2.99:1
source ./test-env.sh
status=$?
printf 'attestation=%s\n' "${WARP_TEST_ENV_ATTESTED_ADDRS-unset}"
exit "$status"`,
		)
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
				"WARP_TEST_ENV_HOST_RESOLVER":           resolverPath,
				"WARP_TEST_ENV_PROBE_RECORD":            probeRecordPath,
				"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
				"WARP_TEST_ENV_TCP_PROBE":               probePath,
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
				"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
				"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
			},
			"WARP_ENV",
			"WARP_VAULT_HOME",
			"WARP_CONFIG_HOME",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.errorText) {
			t.Errorf("%s: preflight = %v, %q; want %q", test.name, err, output, test.errorText)
		}
		if !strings.Contains(string(output), "attestation=unset") {
			t.Errorf("%s: a refused preflight left an attestation exported: %q", test.name, output)
		}
		if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a managed name resolving elsewhere reached a probe: %v", test.name, err)
		}
	}
}

// Without a test override the preflight asks the host's own resolver: glibc
// getent where it exists, otherwise macOS dscacheutil. Both outputs reduce to
// the distinct addresses for each name.
func TestTestEnvironmentScriptUsesHostResolverTools(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]string{
		"getent": `#!/bin/sh
printf '%s\n' "$*" >> "$WARP_TEST_ENV_RESOLVER_RECORD"
[ "$1" = ahosts ] || exit 1
printf '%s      STREAM %s\n%s      DGRAM\n%s      RAW\n' "$WARP_TEST_RESOLVED_ADDRESS" "$2" "$WARP_TEST_RESOLVED_ADDRESS" "$WARP_TEST_RESOLVED_ADDRESS"
`,
		"dscacheutil": `#!/bin/sh
printf '%s\n' "$*" >> "$WARP_TEST_ENV_RESOLVER_RECORD"
[ "$1 $2 $3 $4" = "-q host -a name" ] || exit 1
printf 'name: %s\nip_address: %s\n\n' "$5" "$WARP_TEST_RESOLVED_ADDRESS"
`,
	}
	for _, tool := range []string{"getent", "dscacheutil"} {
		// Only the tool under test and the commands the managed preflight runs
		// are on PATH, so the host's own resolver tools cannot be chosen.
		binDir := t.TempDir()
		for _, commandName := range []string{"awk", "dirname", "find", "go", "grep", "ps", "sort"} {
			commandPath, err := exec.LookPath(commandName)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(commandPath, filepath.Join(binDir, commandName)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(binDir, tool), []byte(tools[tool]), 0o700); err != nil {
			t.Fatal(err)
		}
		lockDir, hostsPath := writeTestEnvironmentLauncherState(t, localPostgresHost, "5432", localRedisHost, "6379")
		probePath := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		recordPath := filepath.Join(t.TempDir(), "resolver-record")
		cmd := exec.Command(bashPath, "-c", `source ./test-env.sh && printf '%s\n' "$WARP_TEST_ENV_ATTESTED_ADDRS"`)
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"PATH":                                  binDir,
				"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
				"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
				"WARP_TEST_ENV_TCP_PROBE":               probePath,
				"WARP_TEST_ENV_RESOLVER_RECORD":         recordPath,
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
				"WARP_TEST_RESOLVED_ADDRESS":            localDedicatedAddress,
				"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
				"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
			},
			"WARP_ENV",
			"WARP_VAULT_HOME",
			"WARP_CONFIG_HOME",
		)
		output, err := cmd.CombinedOutput()
		expectedAttestation := localDedicatedAddress + ":5432," + localDedicatedAddress + ":6379\n"
		if err != nil || string(output) != expectedAttestation {
			t.Errorf("%s resolver preflight = %v, %q; want attestation %q", tool, err, output, expectedAttestation)
			continue
		}
		record, err := os.ReadFile(recordPath)
		if err != nil {
			t.Fatal(err)
		}
		if lines := strings.Split(strings.TrimSpace(string(record)), "\n"); len(lines) != 2 ||
			!strings.HasSuffix(lines[0], localPostgresHost) || !strings.HasSuffix(lines[1], localRedisHost) {
			t.Errorf("%s queries = %q; want one per managed name", tool, record)
		}
	}
}

// A host with neither resolver tool cannot prove where the managed names lead,
// so the preflight stops with an actionable prerequisite error.
func TestTestEnvironmentScriptReportsMissingHostResolver(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	for _, commandName := range []string{"awk", "dirname", "find", "go", "grep", "ps", "sort"} {
		commandPath, err := exec.LookPath(commandName)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(commandPath, filepath.Join(binDir, commandName)); err != nil {
			t.Fatal(err)
		}
	}
	lockDir, hostsPath := writeTestEnvironmentLauncherState(t, localPostgresHost, "5432", localRedisHost, "6379")
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	cmd := exec.Command(bashPath, "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                  binDir,
			"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
			"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
			"WARP_TEST_ENV_TCP_PROBE":               filepath.Join(t.TempDir(), "unused-probe"),
			"WARP_TEST_ENV_PROBE_RECORD":            probeRecordPath,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
			"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
			"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "missing prerequisite: getent or dscacheutil") {
		t.Fatalf("preflight without resolver tools = %v, %q; want a prerequisite error", err, output)
	}
	if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unchecked managed name reached a probe: %v", err)
	}
}

// Every ownership dimension is part of readiness; a stale token, endpoint, or
// duplicate alias is rejected before reachability can disguise the mismatch.
func TestTestEnvironmentScriptRejectsMismatchedLauncherReadiness(t *testing.T) {
	tests := []struct {
		name      string
		mutation  string
		errorText string
	}{
		{
			name:      "lock token",
			mutation:  "lock",
			errorText: "readiness owner does not match its lock",
		},
		{
			name:      "resource endpoint",
			mutation:  "endpoint",
			errorText: "readiness endpoints do not match",
		},
		{
			name:      "duplicate alias",
			mutation:  "hosts",
			errorText: "aliases are not unique launcher-managed mappings",
		},
	}

	for _, test := range tests {
		lockDir, hostsPath := writeTestEnvironmentLauncherState(
			t,
			localPostgresHost,
			"5432",
			localRedisHost,
			"6379",
		)
		switch test.mutation {
		case "lock":
			if err := os.WriteFile(filepath.Join(lockDir, "owner"), []byte("other-owner\n"), 0o600); err != nil {
				t.Fatalf("%s: change lock owner: %v", test.name, err)
			}
		case "endpoint":
			attestationPath := filepath.Join(lockDir, "ready")
			contents, err := os.ReadFile(attestationPath)
			if err != nil {
				t.Fatalf("%s: read readiness: %v", test.name, err)
			}
			changed := strings.Replace(string(contents), "postgres_port=5432", "postgres_port=15432", 1)
			if err := os.WriteFile(attestationPath, []byte(changed), 0o600); err != nil {
				t.Fatalf("%s: change endpoint: %v", test.name, err)
			}
		case "hosts":
			file, err := os.OpenFile(hostsPath, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("%s: open hosts: %v", test.name, err)
			}
			if _, err := file.WriteString("198.51.100.90 " + localPostgresHost + "\n"); err != nil {
				_ = file.Close()
				t.Fatalf("%s: duplicate alias: %v", test.name, err)
			}
			if err := file.Close(); err != nil {
				t.Fatalf("%s: close hosts: %v", test.name, err)
			}
		default:
			t.Fatalf("%s: unknown mutation %q", test.name, test.mutation)
		}

		probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
		probePath := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(
			probePath,
			[]byte("#!/bin/sh\nprintf 'called\\n' >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
			0o700,
		); err != nil {
			t.Fatalf("%s: write probe: %v", test.name, err)
		}
		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
				"WARP_TEST_ENV_PROBE_RECORD":            probeRecordPath,
				"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
				"WARP_TEST_ENV_TCP_PROBE":               probePath,
				"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
				"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
				"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
			},
			"WARP_ENV",
			"WARP_VAULT_HOME",
			"WARP_CONFIG_HOME",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), test.errorText) {
			t.Errorf("%s: preflight = %v, %q; want readiness mismatch", test.name, err, output)
		}
		if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: readiness mismatch reached service probe: %v", test.name, err)
		}
	}
}

// The unmanaged-service escape is coupled to checked-in portable resources;
// it cannot silently bypass launcher ownership for an ordinary local run.
func TestTestEnvironmentScriptRestrictsUnmanagedServiceEscape(t *testing.T) {
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("unmanaged service escape without portable resources passed:\n%s", output)
	}
	if !strings.Contains(
		string(output),
		"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES=1 requires WARP_TEST_ENV_USE_PORTABLE_RESOURCES=1",
	) {
		t.Fatalf("unmanaged service escape failure was not explicit:\n%s", output)
	}
}

// The shell preflight reads the same authority shapes as the YAML resource
// loader without acquiring a Python/yq dependency. Exercise that observable
// boundary through both services and keep config resources from being mistaken
// for their same-named vault peers. A bracketed IPv6 literal is parsed exactly,
// then refused: the launcher maps names, so clients dialing that literal would
// never reach the launcher's address.
func TestTestEnvironmentScriptParsesYamlAuthorityScalars(t *testing.T) {
	tests := []struct {
		name             string
		postgresScalar   string
		redisScalar      string
		postgresHostname string
		redisHostname    string
		postgresPort     string
		redisPort        string
		errorText        string
	}{
		{
			name:             "plain values with comments",
			postgresScalar:   "{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:15432 # postgres comment",
			redisScalar:      "{{ env:BRINGYOUR_REDIS_HOSTNAME }}:16379 # redis comment",
			postgresHostname: "pg-shell-test.example",
			redisHostname:    "redis-shell-test.example",
			postgresPort:     "15432",
			redisPort:        "16379",
		},
		{
			name:             "single and double quoted values with comments",
			postgresScalar:   "'{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:25432' # postgres comment",
			redisScalar:      "\"{{ env:BRINGYOUR_REDIS_HOSTNAME }}:26379\" # redis comment",
			postgresHostname: "pg-quoted-test.example",
			redisHostname:    "redis-quoted-test.example",
			postgresPort:     "25432",
			redisPort:        "26379",
		},
		{
			name:             "bracketed IPv6 postgres value",
			postgresScalar:   "\"[{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}]:35432\" # postgres comment",
			redisScalar:      "'{{ env:BRINGYOUR_REDIS_HOSTNAME }}:36379' # redis comment",
			postgresHostname: "2001:db8:1::10",
			redisHostname:    "redis-ipv6-test.example",
			postgresPort:     "35432",
			redisPort:        "36379",
			errorText: "postgres host 2001:db8:1::10 (port 35432) resolves to 2001:db8:1::10, " +
				"not the launcher-attested " + localDedicatedAddress,
		},
		{
			name:             "bracketed IPv6 redis value",
			postgresScalar:   "\"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:35432\" # postgres comment",
			redisScalar:      "'[{{ env:BRINGYOUR_REDIS_HOSTNAME }}]:36379' # redis comment",
			postgresHostname: "pg-ipv6-test.example",
			redisHostname:    "2001:db8:2::20",
			postgresPort:     "35432",
			redisPort:        "36379",
			errorText: "redis host 2001:db8:2::20 (port 36379) resolves to 2001:db8:2::20, " +
				"not the launcher-attested " + localDedicatedAddress,
		},
	}

	for _, test := range tests {
		// Only the managed names resolve; an address literal is never sent to
		// the resolver, so a literal host here fails the test if it is.
		resolverPath, _ := writeTestEnvironmentHostResolver(t, map[string][]string{
			"pg-shell-test.example":     {localDedicatedAddress},
			"redis-shell-test.example":  {localDedicatedAddress},
			"pg-quoted-test.example":    {localDedicatedAddress},
			"redis-quoted-test.example": {localDedicatedAddress},
			"pg-ipv6-test.example":      {localDedicatedAddress},
			"redis-ipv6-test.example":   {localDedicatedAddress},
		})
		vaultDir := t.TempDir()
		configDir := t.TempDir()
		lockDir, hostsPath := writeTestEnvironmentLauncherState(
			t,
			test.postgresHostname,
			test.postgresPort,
			test.redisHostname,
			test.redisPort,
		)
		for path, content := range map[string]string{
			filepath.Join(vaultDir, "pg.yml"):     "authority: " + test.postgresScalar + "\n",
			filepath.Join(vaultDir, "redis.yml"):  "authority: " + test.redisScalar + "\n",
			filepath.Join(configDir, "db.yml"):    "authority: decoy-pg.example:1\n",
			filepath.Join(configDir, "redis.yml"): "authority: decoy-redis.example:2\n",
		} {
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatalf("%s: write %s: %v", test.name, filepath.Base(path), err)
			}
		}

		probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
		probePath := filepath.Join(t.TempDir(), "probe")
		if err := os.WriteFile(
			probePath,
			[]byte("#!/bin/sh\nprintf '%s %s %s\\n' \"$1\" \"$2\" \"$3\" >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
			0o700,
		); err != nil {
			t.Fatalf("%s: write probe: %v", test.name, err)
		}

		cmd := exec.Command("bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(
			map[string]string{
				"WARP_ENV":                              "local",
				"WARP_VAULT_HOME":                       vaultDir,
				"WARP_CONFIG_HOME":                      configDir,
				"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
				"WARP_TEST_ENV_HOST_RESOLVER":           resolverPath,
				"WARP_TEST_ENV_PROBE_RECORD":            probeRecordPath,
				"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
				"WARP_TEST_ENV_TCP_PROBE":               probePath,
				"BRINGYOUR_POSTGRES_HOSTNAME":           test.postgresHostname,
				"BRINGYOUR_REDIS_HOSTNAME":              test.redisHostname,
			},
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
		)
		output, err := cmd.CombinedOutput()
		if test.errorText != "" {
			if err == nil || !strings.Contains(string(output), test.errorText) {
				t.Errorf("%s: preflight = %v, %q; want %q", test.name, err, output, test.errorText)
			}
			if _, err := os.Stat(probeRecordPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: an unmanaged address literal reached a probe: %v", test.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: test environment preflight: %v\n%s", test.name, err, output)
			continue
		}

		probeRecord, err := os.ReadFile(probeRecordPath)
		if err != nil {
			t.Errorf("%s: read probe record: %v", test.name, err)
			continue
		}
		// The probes reach the launcher's address on each parsed port.
		expectedProbeRecord := "postgres " + localDedicatedAddress + " " + test.postgresPort + "\n" +
			"redis " + localDedicatedAddress + " " + test.redisPort + "\n"
		if string(probeRecord) != expectedProbeRecord {
			t.Errorf("%s: service probes = %q; want %q", test.name, probeRecord, expectedProbeRecord)
		}
	}
}

// Explicit resource roots remain fail-closed: a typo is reported rather than
// being replaced with a fixture from some other checkout.
func TestTestEnvironmentScriptReportsMissingFixture(t *testing.T) {
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"WARP_ENV":                   "local",
			"WARP_VAULT_HOME":            filepath.Join(t.TempDir(), "vault"),
			"WARP_CONFIG_HOME":           filepath.Join(t.TempDir(), "config"),
			"WARP_TEST_ENV_PROBE_RECORD": probeRecordPath,
			"WARP_TEST_ENV_TCP_PROBE":    filepath.Join(t.TempDir(), "unused-probe"),
		},
		"WARP_TEST_ENV_USE_PORTABLE_RESOURCES",
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight without fixtures unexpectedly passed:\n%s", output)
	}
	if !strings.Contains(string(output), "required resource is missing") ||
		!strings.Contains(string(output), "pg.yml") {
		t.Fatalf("fixture failure did not identify pg.yml:\n%s", output)
	}
	if _, err := os.Stat(probeRecordPath); !os.IsNotExist(err) {
		t.Fatalf("missing fixture reached service probe: %v", err)
	}
}

// A release shell carrying a production selector must be rejected before any
// fixture resolution or service connection can occur.
func TestTestEnvironmentScriptRejectsNonLocalEnvironment(t *testing.T) {
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(map[string]string{"WARP_ENV": "main"})
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight accepted WARP_ENV=main:\n%s", output)
	}
	if !strings.Contains(string(output), "refusing WARP_ENV=main") {
		t.Fatalf("non-local failure was not explicit:\n%s", output)
	}
}

// A missing runner binary is diagnosed before fixtures are probed or an
// expensive test command is launched.
func TestTestEnvironmentScriptReportsMissingGo(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bashPath, "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":      t.TempDir(),
			"WARP_HOME": t.TempDir(),
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight without go unexpectedly passed:\n%s", output)
	}
	if !strings.Contains(string(output), "missing prerequisite: go") {
		t.Fatalf("tool failure did not identify go:\n%s", output)
	}
}

// The default service probe must make bounded zero-I/O connections to both
// configured stores without relying on Bash's non-portable /dev/tcp handling.
func TestTestEnvironmentScriptUsesBoundedDefaultTcpProbe(t *testing.T) {
	probeRecordPath := filepath.Join(t.TempDir(), "probe-record")
	binDir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(binDir, "nc"),
		[]byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$WARP_TEST_ENV_PROBE_RECORD\"\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	resolverPath, _ := writeTestEnvironmentHostResolver(t, map[string][]string{
		localPostgresHost: {"192.0.2.61"},
		localRedisHost:    {"192.0.2.62"},
	})
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH": binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
			"WARP_TEST_ENV_HOST_RESOLVER":                     resolverPath,
			"WARP_TEST_ENV_PROBE_RECORD":                      probeRecordPath,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":            "1",
			"BRINGYOUR_POSTGRES_HOSTNAME":                     localPostgresHost,
			"BRINGYOUR_REDIS_HOSTNAME":                        localRedisHost,
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
		"WARP_TEST_ENV_TCP_PROBE",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("default TCP service preflight: %v\n%s", err, output)
	}
	probeRecord, err := os.ReadFile(probeRecordPath)
	if err != nil {
		t.Fatal(err)
	}
	// nc connects to the pinned literal; it never resolves a service name.
	expectedProbeRecord := "-z -w 3 -- 192.0.2.61 5432\n" +
		"-z -w 3 -- 192.0.2.62 6379\n"
	if string(probeRecord) != expectedProbeRecord {
		t.Fatalf("default service probes = %q; want %q", probeRecord, expectedProbeRecord)
	}
}

// A host without the default TCP probe gets an actionable prerequisite error
// before the harness can misreport a configured service as unreachable.
func TestTestEnvironmentScriptReportsMissingDefaultTcpProbe(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	for _, commandName := range []string{"awk", "dirname", "find", "go", "grep", "sort"} {
		commandPath, err := exec.LookPath(commandName)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(commandPath, filepath.Join(binDir, commandName)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bashPath, "./test-env.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                 binDir,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES": "1",
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
		"WARP_CONFIG_HOME",
		"WARP_TEST_ENV_TCP_PROBE",
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight without nc unexpectedly passed:\n%s", output)
	}
	if !strings.Contains(string(output), "missing prerequisite: nc") {
		t.Fatalf("TCP probe failure did not identify nc:\n%s", output)
	}
}

// The local service launcher diagnoses its bounded-probe dependency before it
// asks for privileges or makes any host, kernel, or Docker mutation.
func TestRunLocalReportsMissingTcpProbe(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	for _, commandName := range []string{"dirname", "head", "od", "sed", "tr", "uname"} {
		commandPath, err := exec.LookPath(commandName)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(commandPath, filepath.Join(binDir, commandName)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bashPath, "./local/run-local.sh")
	cmd.Env = testCommandEnvironment(
		map[string]string{
			"PATH":                                 binDir,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES": "1",
		},
		"WARP_ENV",
		"WARP_VAULT_HOME",
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("local launcher without nc unexpectedly passed:\n%s", output)
	}
	if !strings.Contains(string(output), "nc not found on PATH") {
		t.Fatalf("local launcher failure did not identify nc:\n%s", output)
	}
}
