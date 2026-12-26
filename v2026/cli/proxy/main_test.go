package main

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof/loopbackpproftest"
	"github.com/urnetwork/server/v2026/proxy"
)

func TestProxyMainDoesNotRunGlobalModelWarmups(t *testing.T) {
	if targets := proxyWarmupTargets(); len(targets) != 0 {
		t.Fatalf("proxy eagerly warms %v; Proxy uses no registered search, location, or IP target", targets)
	}
}

func TestProxyMainForcesIpv4ControlTraffic(t *testing.T) {
	defer connect.SetControlIpFamilyPolicy(connect.IpFamilyAuto)
	configureProxyControlFamily()
	if got := connect.ControlIpFamilyPolicy(); got != connect.IpFamilyForce4 {
		t.Fatalf("proxy control family policy = %d, want IPv4", got)
	}
}

func TestResizeProxyMessagePoolsCapsAllClassesAtEightGiB(t *testing.T) {
	resizeProxyMessagePools()

	stats := connect.GetMessagePoolAggregateStats()
	if stats.CapacityByteCount > proxyMessagePoolByteCount {
		t.Fatalf("aggregate capacity = %d, exceeds total budget %d", stats.CapacityByteCount, proxyMessagePoolByteCount)
	}
	// Integer division by four class sizes leaves only a small rounding gap.
	// The former one-argument call is roughly 24 GiB and fails this bound by a
	// wide margin, making this a deterministic regression for the defect.
	if deficit := proxyMessagePoolByteCount - stats.CapacityByteCount; deficit >= connect.ByteCount(16<<10) {
		t.Fatalf("aggregate capacity = %d, unexpected budget deficit %d", stats.CapacityByteCount, deficit)
	}

	packetBudget := proxyMessagePoolByteCount / 3
	largeBudget := proxyMessagePoolByteCount - packetBudget
	var packetCapacity, largeCapacity connect.ByteCount
	for _, class := range connect.GetMessagePoolClassStats() {
		classBytes := connect.ByteCount(class.Size * class.Capacity)
		if class.Size <= 2048 {
			packetCapacity += classBytes
		} else {
			largeCapacity += classBytes
		}
	}
	if packetCapacity > packetBudget || packetBudget-packetCapacity >= connect.ByteCount(4<<10) {
		t.Fatalf("packet capacity = %d, want budget %d within rounding", packetCapacity, packetBudget)
	}
	if largeCapacity > largeBudget || largeBudget-largeCapacity >= connect.ByteCount(12<<10) {
		t.Fatalf("large-object capacity = %d, want budget %d within rounding", largeCapacity, largeBudget)
	}
}

// The binary builds its device manager with the contract creation bound from
// proxy.yml, so a host changes it with its config and a restart, not a build.
func TestProxyMainReadsHostedContractConcurrencyFromConfig(t *testing.T) {
	popConfig := server.Config.PushSimpleResource("proxy.yml", []byte("hosted_contract_concurrency: 384\n"))
	defer popConfig()
	if bound := newProxyDeviceManagerSettings(proxy.DefaultProxySettings(), nil, nil).HostedContractConcurrency; bound != 384 {
		t.Fatalf("the proxy builds a contract creation bound of %d, want the configured 384", bound)
	}
}

func TestProxyMainHoldsIdentityRestoreForDeploymentHandoff(t *testing.T) {
	settings := proxy.DefaultProxySettings()
	settings.EnableWgHandoff = true
	if !newProxyDeviceManagerSettings(settings, nil, nil).HoldWindowIdentityRestore {
		t.Fatal("wg handoff did not hold replacement window identity restoration")
	}

	settings.EnableWgHandoff = false
	if newProxyDeviceManagerSettings(settings, nil, nil).HoldWindowIdentityRestore {
		t.Fatal("disabled wg handoff left window identity restoration held forever")
	}
}

// The process closes the devices of a client removed through the api instead
// of leaving them to their idle timeout (CLIENTCLOSE.md section 5), and reads
// the removal notices for it.
func TestProxyMainClosesRemovedClientDevices(t *testing.T) {
	clientRemoved := newProxyDeviceManagerSettings(proxy.DefaultProxySettings(), nil, nil).ClientRemoved
	if clientRemoved == nil {
		t.Fatal("the proxy leaves a removed client's devices to their idle timeout")
	}
	if clientRemoved.Notices == nil {
		t.Fatal("the proxy does not read the removal notices")
	}
}

// A placement that offers nothing; the test compares its identity only.
type testProxyMainPlacement struct{}

func (self *testProxyMainPlacement) PlatformPlacementTargets(host string) []netip.Addr {
	return nil
}

func (self *testProxyMainPlacement) PlatformPlacementFailed(host string, targetIps []netip.Addr) {
}

func (self *testProxyMainPlacement) PreferredDialAddrs(host string) []netip.Addr {
	return nil
}

func (self *testProxyMainPlacement) PreferredDialEnded(host string, addr netip.Addr, err error) {
}

// The process prefers the host it runs on, by its code defaults.
func TestProxyMainPrefersItsOwnHost(t *testing.T) {
	placementSettings := newProxyEdgePlacementSettings("test-edge-1")
	if placementSettings.LocalHost != "test-edge-1" || !placementSettings.EnablePlacement || !placementSettings.EnableLocalPlacement {
		t.Fatalf("placement settings = %+v, want the process's host preferred", placementSettings)
	}
	if placementSettings.LocalFailHold <= 0 || placementSettings.LocalFailHoldMax < placementSettings.LocalFailHold {
		t.Fatalf("placement settings = %+v, want a bounded hold after a failed local dial", placementSettings)
	}
}

// The production entry point places every hosted window from the platform's
// load model (connect/MOVE.md §13): main builds one placement for the process,
// preferring its own host, and the device manager hands it to every device and
// to the devices' dials of the api.
func TestProxyMainPlacesHostedWindows(t *testing.T) {
	placement := &testProxyMainPlacement{}
	managerSettings := newProxyDeviceManagerSettings(proxy.DefaultProxySettings(), placement, placement)
	if got := managerSettings.PlatformPlacement; got != connect.PlatformPlacement(placement) {
		t.Fatalf("manager placement = %v, want the process placement", got)
	}
	if got := managerSettings.DialPreference; got != connect.DialPreference(placement) {
		t.Fatalf("manager dial preference = %v, want the process placement", got)
	}
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	if !strings.Contains(mainSource, "edgeplacement.NewEdgePlacement(ctx, newProxyEdgePlacementSettings(server.RequireHost()))") ||
		!strings.Contains(mainSource, "newProxyDeviceManagerSettings(settings, edgePlacement, edgePlacement)") {
		t.Fatal("production main does not place the hosted windows on its own host first")
	}
}

// The production entry point must use the combined handoff boundary tested by
// proxy.TestProxyDeployOverlapPrewarmGate. Reintroducing a direct Prewarm call
// here would bypass identity release ordering even if the helper stayed sound.
func TestProxyMainUsesCombinedDeploymentHandoff(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	if !strings.Contains(mainSource, "wg.CompleteDeploymentHandoff(ctx)") {
		t.Fatal("production main does not use the tested deployment handoff boundary")
	}
	if strings.Contains(mainSource, "proxy.Prewarm(") {
		t.Fatal("production main bypasses the combined deployment handoff with direct prewarm")
	}
}

// The Pro features notice reaches only the networks whose proxies use SOCKS or
// WireGuard, which the proxy process records: main owns one feature use
// recorder, hands it to the device manager the SOCKS and WireGuard servers
// note into, writes what is left at the end of the drain, and closes it after
// the manager. Without it no network would ever see the notice.
func TestProxyMainRecordsProFeatureUse(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	for _, wiring := range []string{
		"proxyFeatureUses := model.NewProxyFeatureUses(ctx, model.DefaultProxyFeatureUseSettings())",
		"defer proxyFeatureUses.Close()",
		"proxyDeviceManagerSettings.FeatureUses = proxyFeatureUses",
		"proxy.NewProxyDeviceManager(model.WithProviderAppearances(ctx, providerAppearances), proxyDeviceManagerSettings)",
		"drainCoordinator.AddBeforeExit(proxyFeatureUses.Flush)",
	} {
		if !strings.Contains(mainSource, wiring) {
			t.Fatalf("production main does not record Pro feature use: missing %q", wiring)
		}
	}
	// closed after the manager: deferred before it, so it runs after
	if strings.Index(mainSource, "defer proxyFeatureUses.Close()") > strings.Index(mainSource, "proxyDeviceManager.CloseAndWait(") {
		t.Fatal("the feature use recorder closes before the device manager, so the final write misses the last notes")
	}
}

// A host whose vault entry names its own Go memory limit gets it from main,
// before the process builds its device manager and its working set
// (proxy.TestHostGoMemoryLimitAppliesOnlyToTheNamedHost tests the entry).
func TestProxyMainAppliesTheHostGoMemoryLimit(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	applyIndex := strings.Index(mainSource, "proxy.ApplyHostGoMemoryLimit()")
	if applyIndex < 0 {
		t.Fatal("production main does not apply the host's Go memory limit")
	}
	if managerIndex := strings.Index(mainSource, "proxy.NewProxyDeviceManager("); managerIndex < 0 || managerIndex < applyIndex {
		t.Fatal("production main builds its device manager before it applies the host's Go memory limit")
	}
}

// main sets the collector from the host's Go memory limit once that limit is
// in place, and before the process builds its device manager and its working
// set (proxy.TestApplyHostGcPercentFollowsTheHostGoMemoryLimit tests what it
// sets). Before 2026-12-21 main set none, and every proxy process ran GOGC
// 100 (server CPUOPT21.md, do now 1).
func TestProxyMainAppliesTheHostGcPercentAfterTheGoMemoryLimit(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	limitIndex := strings.Index(mainSource, "proxy.ApplyHostGoMemoryLimit()")
	gcPercentIndex := strings.Index(mainSource, "proxy.ApplyHostGcPercent()")
	if gcPercentIndex < 0 {
		t.Fatal("production main does not set the collector from the host's memory limit")
	}
	if limitIndex < 0 || gcPercentIndex < limitIndex {
		t.Fatal("production main sets the collector before it applies the host's Go memory limit")
	}
	if managerIndex := strings.Index(mainSource, "proxy.NewProxyDeviceManager("); managerIndex < 0 || managerIndex < gcPercentIndex {
		t.Fatal("production main builds its device manager before it sets the collector")
	}
}

// main sizes the score page cache from the host's Go memory limit once that
// limit is in place, and before the process builds its device manager, whose
// devices search for providers
// (proxy.TestApplyHostScorePageCacheOnlyAtALargeMemoryLimit tests the
// decision). Before 2026-12-22 main left it at the model's 64 MiB (server
// CPUOPT21.md, do now 4).
func TestProxyMainAppliesTheHostScorePageCacheAfterTheGoMemoryLimit(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	limitIndex := strings.Index(mainSource, "proxy.ApplyHostGoMemoryLimit()")
	cacheIndex := strings.Index(mainSource, "proxy.ApplyHostScorePageCache()")
	if cacheIndex < 0 {
		t.Fatal("production main does not size the score page cache")
	}
	if limitIndex < 0 || cacheIndex < limitIndex {
		t.Fatal("production main sizes the score page cache before it applies the host's Go memory limit")
	}
	if managerIndex := strings.Index(mainSource, "proxy.NewProxyDeviceManager("); managerIndex < 0 || managerIndex < cacheIndex {
		t.Fatal("production main builds its device manager before it sizes the score page cache")
	}
}

// The environment variable that makes this test binary run the proxy's main
// with the arguments it holds, as the proxy binary would.
const proxyMainTestArgsEnvironment = "URNETWORK_PROXY_MAIN_TEST_ARGS"

// The ways main ends before it serves keep what they write, though stdout and
// stderr run through the address scrubber, which forwards from a pipe on a
// goroutine: docopt's own exits, for a usage error and for --version, and a
// panic in main, which the runtime reports after the deferred flush. Each
// used to end the process with the output still in the pipe.
func TestProxyMainExitsKeepTheirOutput(t *testing.T) {
	if args, ok := os.LookupEnv(proxyMainTestArgsEnvironment); ok {
		os.Args = append([]string{"proxy"}, strings.Fields(args)...)
		main()
		return
	}
	run := func(version string, args string) (int, string, string) {
		t.Helper()
		command := exec.Command(os.Args[0], "-test.run=^TestProxyMainExitsKeepTheirOutput$")
		command.Env = append(os.Environ(), proxyMainTestArgsEnvironment+"="+args, "WARP_VERSION="+version)
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		code := 0
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("the proxy did not run: %v", err)
			}
			code = exitErr.ExitCode()
		}
		return code, stdout.String(), stderr.String()
	}
	for range 10 {
		code, _, stderr := run("1.2.3-test", "--bogus")
		if code != 1 || !strings.Contains(stderr, "proxy -h | --help") {
			t.Fatalf("a usage error ended with %d and printed %q", code, stderr)
		}
		code, stdout, _ := run("1.2.3-test", "--version")
		if code != 0 || !strings.Contains(stdout, "1.2.3-test") {
			t.Fatalf("--version ended with %d and printed %q", code, stdout)
		}
		// no version to report: main panics
		code, _, stderr = run("", "--version")
		if code != 2 || !strings.Contains(stderr, "panic: WARP_VERSION not set") {
			t.Fatalf("a panic in main ended with %d and printed %q", code, stderr)
		}
	}
}

// The proxy's listener serves pprof on the loopback and publishes its port
// in the default registry the stats push gathers, until it closes; with
// PROXY_PPROF=0 it binds and publishes nothing.
func TestProxyLoopbackPprofServesUntilClosed(t *testing.T) {
	t.Setenv(loopbackpprof.Proxy.EnvName(), "")
	pprofListener := startProxyLoopbackPprof()
	if pprofListener == nil {
		t.Fatal("the proxy started no loopback pprof listener")
	}
	port := pprofListener.Port()
	if published := loopbackpproftest.Port(t, loopbackpprof.Proxy, prometheus.DefaultGatherer); published == 0 || published != port {
		t.Fatalf("published port %d, bound %d", published, port)
	}
	if !loopbackpproftest.ServesHeapProfile(port) {
		t.Fatal("no heap profile was served")
	}
	pprofListener.Close()
	if published := loopbackpproftest.Port(t, loopbackpprof.Proxy, prometheus.DefaultGatherer); published != 0 || loopbackpproftest.Accepts(port) {
		t.Fatalf("the port %d is still published (%d) or accepts after the listener closed", port, published)
	}

	t.Setenv(loopbackpprof.Proxy.EnvName(), "0")
	if pprofListener := startProxyLoopbackPprof(); pprofListener != nil {
		pprofListener.Close()
		t.Fatal("PROXY_PPROF=0 started a listener")
	}
	if published := loopbackpproftest.Port(t, loopbackpprof.Proxy, prometheus.DefaultGatherer); published != 0 {
		t.Fatalf("PROXY_PPROF=0 published port %d", published)
	}
}

// main starts the listener once, before the readiness that gates /status, so
// a start that never gets ready can be profiled.
func TestProxyMainServesLoopbackPprofBeforeReadiness(t *testing.T) {
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	startCount := 0
	startLine, readinessLine := 0, 0
	ast.Inspect(file, func(node ast.Node) bool {
		function, ok := node.(*ast.FuncDecl)
		if !ok || function.Name.Name != "main" {
			return true
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				if fun.Name == "startProxyLoopbackPprof" {
					startCount++
					startLine = fileSet.Position(call.Pos()).Line
				}
			case *ast.SelectorExpr:
				if receiver, ok := fun.X.(*ast.Ident); ok && receiver.Name == "proxy" && fun.Sel.Name == "NewReadiness" {
					readinessLine = fileSet.Position(call.Pos()).Line
				}
			}
			return true
		})
		return false
	})
	if startCount != 1 || readinessLine == 0 || readinessLine < startLine {
		t.Fatalf("main starts the listener %d times (line %d), readiness at line %d; want once, before readiness", startCount, startLine, readinessLine)
	}
}
