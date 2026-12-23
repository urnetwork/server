package taskworker

import (
	"runtime/debug"
	"testing"
)

// Restores the process's GOGC and soft memory limit after a test that changes
// them.
func keepRuntimeSettings(t *testing.T) {
	t.Helper()
	gcPercent := readGCPercent()
	memoryLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		debug.SetGCPercent(gcPercent)
		debug.SetMemoryLimit(memoryLimit)
	})
}

// The taskworker service's start (cli/taskworker main,
// TestTaskworkerMainAppliesRuntimeSettings) leaves the process at GOGC 400
// under an 8 GiB soft memory limit. Before 2026-12-22 every taskworker process
// ran at the runtime's GOGC 100 with no limit (server CPUOPT21.md, do now 3).
func TestApplyRuntimeSettingsSetsTaskworkerGcPercentAndMemoryLimit(t *testing.T) {
	keepRuntimeSettings(t)
	// the service sets neither
	t.Setenv("GOGC", "")
	t.Setenv("GOMEMLIMIT", "")
	debug.SetGCPercent(100)
	debug.SetMemoryLimit(1 << 62)

	applied := ApplyRuntimeSettings()

	if got := readGCPercent(); got != 400 {
		t.Errorf("runtime GOGC = %d, want 400", got)
	}
	if got := debug.SetMemoryLimit(-1); got != 8*1024*1024*1024 {
		t.Errorf("runtime memory limit = %d bytes, want 8 GiB", got)
	}
	want := AppliedRuntimeSettings{GCPercent: 400, MemoryLimit: 8 * 1024 * 1024 * 1024}
	if applied != want {
		t.Errorf("applied = %+v, want %+v", applied, want)
	}
}

// A service that sets GOGC or GOMEMLIMIT keeps its value: an operator's
// override in services.yml env_vars, or the 0.9 of a container memory cap that
// warp sets as GOMEMLIMIT whenever the service names a memory_limit.
func TestApplyRuntimeSettingsKeepsTheTaskworkerServiceEnv(t *testing.T) {
	env := map[string]string{
		"GOGC":       "150",
		"GOMEMLIMIT": "5368709120B",
	}
	var setGCPercents []int
	var setMemoryLimits []int64
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		func(name string) (string, bool) {
			value, ok := env[name]
			return value, ok
		},
		func(percent int) int {
			setGCPercents = append(setGCPercents, percent)
			return 150
		},
		func(limit int64) int64 {
			setMemoryLimits = append(setMemoryLimits, limit)
			return 5368709120
		},
		func() int { return 150 },
	)

	if len(setGCPercents) != 0 {
		t.Errorf("GOGC set to %v over the service's", setGCPercents)
	}
	// a negative limit only reads it
	if len(setMemoryLimits) != 1 || 0 <= setMemoryLimits[0] {
		t.Errorf("memory limit set to %v over the service's", setMemoryLimits)
	}
	want := AppliedRuntimeSettings{GCPercent: 150, GCPercentFromEnv: true, MemoryLimit: 5368709120, MemoryLimitFromEnv: true}
	if applied != want {
		t.Errorf("applied = %+v, want %+v", applied, want)
	}
}

// An empty GOGC or GOMEMLIMIT is unset, as the runtime reads it.
func TestApplyRuntimeSettingsTreatsAnEmptyTaskworkerEnvAsUnset(t *testing.T) {
	var setGCPercents []int
	var setMemoryLimits []int64
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		func(name string) (string, bool) {
			return " ", true
		},
		func(percent int) int {
			setGCPercents = append(setGCPercents, percent)
			return 100
		},
		func(limit int64) int64 {
			setMemoryLimits = append(setMemoryLimits, limit)
			return 1 << 62
		},
		func() int { return 100 },
	)

	if len(setGCPercents) != 1 || setGCPercents[0] != 400 {
		t.Errorf("GOGC sets = %v, want [400]", setGCPercents)
	}
	if len(setMemoryLimits) != 1 || setMemoryLimits[0] != 8*1024*1024*1024 {
		t.Errorf("memory limit sets = %v, want [8 GiB]", setMemoryLimits)
	}
	want := AppliedRuntimeSettings{GCPercent: 400, MemoryLimit: 8 * 1024 * 1024 * 1024}
	if applied != want {
		t.Errorf("applied = %+v, want %+v", applied, want)
	}
}
