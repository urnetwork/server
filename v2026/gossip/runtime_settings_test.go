package gossip

import (
	"runtime"
	"runtime/debug"
	"testing"
)

// Restores the process's processors, GOGC and soft memory limit after a test
// that changes them.
func keepRuntimeSettings(t *testing.T) {
	t.Helper()
	maxProcs := runtime.GOMAXPROCS(0)
	gcPercent := readGCPercent()
	memoryLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		runtime.GOMAXPROCS(maxProcs)
		debug.SetGCPercent(gcPercent)
		debug.SetMemoryLimit(memoryLimit)
	})
}

// The gossip service's start (cli/gossip main,
// TestGossipMainAppliesRuntimeSettings) leaves the process on 8 processors at
// GOGC 400 under an 8 GiB soft memory limit. Before 2026-12-18 every gossip
// process ran on all 72-96 processors of its host at GOGC 100 with no limit:
// work stealing and the collector's contention were a fifth of gossip's CPU
// (server CPUOPT20.md, taskworker, mcp and gossip 1). The host here may have
// fewer than 8 processors, so the test starts from 16 itself.
func TestApplyRuntimeSettingsSetsGossipRuntime(t *testing.T) {
	keepRuntimeSettings(t)
	// the service sets none
	t.Setenv("GOMAXPROCS", "")
	t.Setenv("GOGC", "")
	t.Setenv("GOMEMLIMIT", "")
	runtime.GOMAXPROCS(16)
	debug.SetGCPercent(100)
	debug.SetMemoryLimit(1 << 62)

	applied := ApplyRuntimeSettings()

	if got := runtime.GOMAXPROCS(0); got != 8 {
		t.Errorf("runtime GOMAXPROCS = %d, want 8", got)
	}
	if got := readGCPercent(); got != 400 {
		t.Errorf("runtime GOGC = %d, want 400", got)
	}
	if got := debug.SetMemoryLimit(-1); got != 8*1024*1024*1024 {
		t.Errorf("runtime memory limit = %d bytes, want 8 GiB", got)
	}
	want := AppliedRuntimeSettings{MaxProcs: 8, GCPercent: 400, MemoryLimit: 8 * 1024 * 1024 * 1024}
	if applied != want {
		t.Errorf("applied = %+v, want %+v", applied, want)
	}
}

// A process whose default is already under 8 processors (a container CPU
// limit, a small host) keeps it: gossip never raises the processor count.
func TestApplyRuntimeSettingsKeepsAFewerProcessorDefault(t *testing.T) {
	maxProcs := 3
	setMaxProcs := func(n int) int {
		previous := maxProcs
		if 0 < n {
			maxProcs = n
		}
		return previous
	}
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		func(string) (string, bool) { return "", false },
		setMaxProcs,
		func(int) int { return 100 },
		func(int64) int64 { return 0 },
		func() int { return 100 },
	)
	if maxProcs != 3 || applied.MaxProcs != 3 || applied.MaxProcsFromEnv {
		t.Errorf("processors = %d, applied %+v, want the default 3 kept", maxProcs, applied)
	}
}

// A service that sets GOMAXPROCS, GOGC or GOMEMLIMIT keeps its value: an
// operator's override in services.yml env_vars, or the 0.9 of a container
// memory cap that warp sets as GOMEMLIMIT whenever the service names a
// memory_limit. An empty value is unset, as the runtime reads it.
func TestApplyRuntimeSettingsKeepsTheServiceEnv(t *testing.T) {
	env := map[string]string{
		"GOMAXPROCS": "24",
		"GOGC":       "150",
		"GOMEMLIMIT": "2GiB",
	}
	maxProcs := 24
	setCalls := []string{}
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		func(name string) (string, bool) {
			value, ok := env[name]
			return value, ok
		},
		func(n int) int {
			if n != 0 {
				setCalls = append(setCalls, "GOMAXPROCS")
			}
			return maxProcs
		},
		func(int) int {
			setCalls = append(setCalls, "GOGC")
			return 0
		},
		func(limit int64) int64 {
			if 0 <= limit {
				setCalls = append(setCalls, "GOMEMLIMIT")
			}
			return 2 * 1024 * 1024 * 1024
		},
		func() int { return 150 },
	)
	if len(setCalls) != 0 {
		t.Errorf("changed %v that the service set", setCalls)
	}
	want := AppliedRuntimeSettings{
		MaxProcs:           24,
		MaxProcsFromEnv:    true,
		GCPercent:          150,
		GCPercentFromEnv:   true,
		MemoryLimit:        2 * 1024 * 1024 * 1024,
		MemoryLimitFromEnv: true,
	}
	if applied != want {
		t.Errorf("applied = %+v, want %+v", applied, want)
	}

	env = map[string]string{"GOMAXPROCS": " ", "GOGC": "", "GOMEMLIMIT": ""}
	maxProcs = 96
	setCalls = nil
	applied = applyRuntimeSettings(
		DefaultRuntimeSettings(),
		func(name string) (string, bool) {
			value, ok := env[name]
			return value, ok
		},
		func(n int) int {
			if n != 0 {
				setCalls = append(setCalls, "GOMAXPROCS")
			}
			return maxProcs
		},
		func(int) int {
			setCalls = append(setCalls, "GOGC")
			return 100
		},
		func(limit int64) int64 {
			if 0 <= limit {
				setCalls = append(setCalls, "GOMEMLIMIT")
			}
			return 0
		},
		func() int { return 100 },
	)
	if len(setCalls) != 3 || applied.MaxProcsFromEnv || applied.GCPercentFromEnv || applied.MemoryLimitFromEnv {
		t.Errorf("empty values were not treated as unset: set %v, applied %+v", setCalls, applied)
	}
}
