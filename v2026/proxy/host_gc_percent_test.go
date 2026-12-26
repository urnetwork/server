package proxy

import (
	"errors"
	"math"
	"runtime/debug"
	"testing"

	"github.com/urnetwork/server/v2026"
)

const (
	hostGcPercentTestGib        = int64(1024 * 1024 * 1024)
	hostGcPercentTestMib        = int64(1024 * 1024)
	hostGcPercentTestRuntimeGc  = 100
	hostGcPercentTestEdgeLimit  = 24 * hostGcPercentTestGib
	hostGcPercentTestEdgeCap    = 28 * hostGcPercentTestGib
	hostGcPercentTestProxyCap   = 10 * hostGcPercentTestGib
	hostGcPercentTestProxyLimit = 9000 * hostGcPercentTestMib
)

// A case of the decision: the Go memory limit and the container's cap.
type hostGcPercentTestCase struct {
	goMemoryLimit int64
	cgroupCap     int64
	cgroupCapErr  error
}

// Runs ApplyHostGcPercent's composed path with the service's environment, a
// Go memory limit and a cap, and returns what it applied and the GOGC values
// it set.
func hostGcPercentTestApply(env map[string]string, goMemoryLimit int64, cgroupCap int64) (applied AppliedHostGcPercent, setGcPercents []int) {
	applied = applyHostGcPercent(
		DefaultHostGcPercentSettings(),
		func(name string) (string, bool) {
			value, ok := env[name]
			return value, ok
		},
		func() int64 { return goMemoryLimit },
		func() (int64, error) { return cgroupCap, nil },
		func(gcPercent int) int {
			setGcPercents = append(setGcPercents, gcPercent)
			return hostGcPercentTestRuntimeGc
		},
		func() int {
			if env["GOGC"] == "150" {
				return 150
			}
			return hostGcPercentTestRuntimeGc
		},
	)
	return
}

// A Go memory limit of at least 16 GiB, in a container that holds it, takes
// GOGC 300: the edges' 24 GiB in their 28 GiB containers, exactly 16 GiB, and
// a cap that is unlimited or unreadable, where the Go limit decides.
func TestHostGcPercentAtSixteenGibOrMore(t *testing.T) {
	for _, c := range []hostGcPercentTestCase{
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: 16 * hostGcPercentTestGib, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: 16 * hostGcPercentTestGib, cgroupCap: 16 * hostGcPercentTestGib},
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: 0},
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCapErr: errors.New("no cgroup")},
		{goMemoryLimit: 200 * hostGcPercentTestGib, cgroupCap: 0},
	} {
		gcPercent, ok := hostGcPercent(c.goMemoryLimit, c.cgroupCap, c.cgroupCapErr, DefaultHostGcPercentSettings())
		if !ok || gcPercent != 300 {
			t.Errorf("%+v: GOGC %d (set %t), want 300", c, gcPercent, ok)
		}
	}
}

// Below 16 GiB the runtime's GOGC stays: the proxy hosts' 9000 and 7000 MiB in
// their 10 GiB containers, the service's 6500 MiB, a byte under 16 GiB, and a
// Go limit of 16 GiB or more in a container capped below 16 GiB.
func TestHostGcPercentBelowSixteenGibKeepsTheRuntimes(t *testing.T) {
	for _, c := range []hostGcPercentTestCase{
		{goMemoryLimit: hostGcPercentTestProxyLimit, cgroupCap: hostGcPercentTestProxyCap},
		{goMemoryLimit: 7000 * hostGcPercentTestMib, cgroupCap: hostGcPercentTestProxyCap},
		{goMemoryLimit: 6500 * hostGcPercentTestMib, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: 16*hostGcPercentTestGib - 1, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: 16*hostGcPercentTestGib - 1, cgroupCap: 0},
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: hostGcPercentTestProxyCap},
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: 16*hostGcPercentTestGib - 1},
	} {
		if gcPercent, ok := hostGcPercent(c.goMemoryLimit, c.cgroupCap, c.cgroupCapErr, DefaultHostGcPercentSettings()); ok {
			t.Errorf("%+v: GOGC set to %d, want the runtime's kept", c, gcPercent)
		}
	}
}

// Without a Go memory limit the runtime's GOGC stays, whatever the container's
// cap: nothing would hold a raised GOGC under it.
func TestHostGcPercentWithoutAGoLimitKeepsTheRuntimes(t *testing.T) {
	for _, c := range []hostGcPercentTestCase{
		{goMemoryLimit: math.MaxInt64, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: math.MaxInt64, cgroupCap: 0},
		{goMemoryLimit: math.MaxInt64, cgroupCapErr: errors.New("no cgroup")},
		{goMemoryLimit: 0, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: -1, cgroupCap: hostGcPercentTestEdgeCap},
	} {
		if gcPercent, ok := hostGcPercent(c.goMemoryLimit, c.cgroupCap, c.cgroupCapErr, DefaultHostGcPercentSettings()); ok {
			t.Errorf("%+v: GOGC set to %d, want the runtime's kept", c, gcPercent)
		}
	}
}

// The start's two steps together, as cli/proxy main runs them: a host whose
// proxy_sizing.yml entry raises the Go limit to 24 GiB in a 28 GiB container
// runs GOGC 300; a host with 9000 MiB in a 10 GiB container, and a host
// without an entry (the service's 6500 MiB), keep GOGC 100.
func TestApplyHostGcPercentFollowsTheHostGoMemoryLimit(t *testing.T) {
	const resource = "go_memory_limit:\n  edge.example.com: 24576MiB\n  proxyhost.example.com: 9000MiB\n"
	pop := server.Vault.PushSimpleResource(hostGoMemoryLimitResourceName, []byte(resource))
	defer pop()

	for _, c := range []struct {
		host          string
		cgroupCap     int64
		wantGcPercent int
		wantSet       bool
	}{
		{host: "edge", cgroupCap: hostGcPercentTestEdgeCap, wantGcPercent: 300, wantSet: true},
		{host: "proxyhost", cgroupCap: hostGcPercentTestProxyCap, wantGcPercent: 100, wantSet: false},
		{host: "otherhost", cgroupCap: hostGcPercentTestEdgeCap, wantGcPercent: 100, wantSet: false},
	} {
		// the service's GOMEMLIMIT until the host's entry replaces it
		goMemoryLimit := 6500 * hostGcPercentTestMib
		applyHostGoMemoryLimit(
			c.host,
			"example.com",
			func() (int64, error) { return c.cgroupCap, nil },
			func(limit int64) int64 {
				previousLimit := goMemoryLimit
				goMemoryLimit = limit
				return previousLimit
			},
			DefaultHostGoMemoryLimitSettings(),
		)
		applied, setGcPercents := hostGcPercentTestApply(nil, goMemoryLimit, c.cgroupCap)

		if applied.GcPercent != c.wantGcPercent || applied.GcPercentFromMemoryLimit != c.wantSet || applied.GcPercentFromEnv {
			t.Errorf("%s: applied %+v, want GOGC %d (set %t)", c.host, applied, c.wantGcPercent, c.wantSet)
		}
		if c.wantSet && (len(setGcPercents) != 1 || setGcPercents[0] != c.wantGcPercent) {
			t.Errorf("%s: GOGC set %v, want %d once", c.host, setGcPercents, c.wantGcPercent)
		}
		if !c.wantSet && len(setGcPercents) != 0 {
			t.Errorf("%s: GOGC set %v, want the runtime's kept", c.host, setGcPercents)
		}
		if applied.MemoryLimit != goMemoryLimit {
			t.Errorf("%s: read a memory limit of %d bytes, want %d", c.host, applied.MemoryLimit, goMemoryLimit)
		}
	}
}

// A service that sets GOGC keeps its value at any limit, as the api and
// gossip do; an empty GOGC is unset, as the runtime reads it.
func TestApplyHostGcPercentKeepsTheServiceGogc(t *testing.T) {
	applied, setGcPercents := hostGcPercentTestApply(map[string]string{"GOGC": "150"}, hostGcPercentTestEdgeLimit, hostGcPercentTestEdgeCap)
	want := AppliedHostGcPercent{GcPercent: 150, GcPercentFromEnv: true, MemoryLimit: hostGcPercentTestEdgeLimit}
	if applied != want || len(setGcPercents) != 0 {
		t.Errorf("GOGC=150: applied %+v with sets %v, want %+v and no set", applied, setGcPercents, want)
	}

	applied, setGcPercents = hostGcPercentTestApply(map[string]string{"GOGC": " "}, hostGcPercentTestEdgeLimit, hostGcPercentTestEdgeCap)
	want = AppliedHostGcPercent{GcPercent: 300, GcPercentFromMemoryLimit: true, MemoryLimit: hostGcPercentTestEdgeLimit}
	if applied != want || len(setGcPercents) != 1 || setGcPercents[0] != 300 {
		t.Errorf("an empty GOGC: applied %+v with sets %v, want %+v", applied, setGcPercents, want)
	}
}

// Through the runtime itself: under a 24 GiB Go limit the process reads GOGC
// 300 and keeps its limit, the guard; under 9000 MiB and with no limit it
// keeps GOGC 100. Before 2026-12-21 every proxy process ran GOGC 100.
func TestApplyHostGcPercentSetsTheRuntime(t *testing.T) {
	gcPercent := readHostGcPercent()
	memoryLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		debug.SetGCPercent(gcPercent)
		debug.SetMemoryLimit(memoryLimit)
	})

	for _, c := range []struct {
		goMemoryLimit int64
		cgroupCap     int64
		wantGcPercent int
	}{
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: hostGcPercentTestEdgeCap, wantGcPercent: 300},
		{goMemoryLimit: hostGcPercentTestProxyLimit, cgroupCap: hostGcPercentTestProxyCap, wantGcPercent: 100},
		{goMemoryLimit: math.MaxInt64, cgroupCap: hostGcPercentTestEdgeCap, wantGcPercent: 100},
	} {
		debug.SetGCPercent(100)
		debug.SetMemoryLimit(c.goMemoryLimit)

		applied := applyHostGcPercent(
			DefaultHostGcPercentSettings(),
			func(string) (string, bool) { return "", false },
			func() int64 { return debug.SetMemoryLimit(-1) },
			func() (int64, error) { return c.cgroupCap, nil },
			debug.SetGCPercent,
			readHostGcPercent,
		)

		if got := readHostGcPercent(); got != c.wantGcPercent || applied.GcPercent != c.wantGcPercent {
			t.Errorf("limit %d: runtime GOGC %d, applied %d, want %d", c.goMemoryLimit, got, applied.GcPercent, c.wantGcPercent)
		}
		if got := debug.SetMemoryLimit(-1); got != c.goMemoryLimit {
			t.Errorf("limit %d: the memory limit changed to %d", c.goMemoryLimit, got)
		}
	}
}

// The threshold and the value, set by the defaults.
func TestHostGcPercentDefaults(t *testing.T) {
	settings := DefaultHostGcPercentSettings()
	if settings.GcPercent != 300 || settings.MinMemoryLimit != 16*hostGcPercentTestGib {
		t.Fatalf("GOGC %d from %d bytes, want 300 from 16 GiB", settings.GcPercent, settings.MinMemoryLimit)
	}
	if DefaultHostGcPercentSettings() == DefaultHostGcPercentSettings() {
		t.Fatal("the defaults share one instance")
	}
}
