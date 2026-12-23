package taskworker

// The taskworker service's Go collector settings: GOGC 400 under an 8 GiB soft
// memory limit (server CPUOPT21.md, do now 3), as the api and gossip services
// have (api/runtime_settings.go, gossip/runtime_settings.go).
//
// At GOGC 100 the collector cost the 12 taskworker processes 0.76-0.78 cores
// on 2026-12-21, 6.6% of their CPU, with a cycle every 11-28 s. At 400 a
// process collects about a quarter as often: about 0.57 cores saved.
//
// The taskworker service command (cli/taskworker) applies these at start,
// before the process builds its working set. Its one-run subcommands and the
// operator's one-process command (cli/all) keep the runtime's defaults.
//
// The standard Go environment variables win: a service that sets GOGC or
// GOMEMLIMIT in its env_vars keeps that value, and warp sets GOMEMLIMIT to 0.9
// of the container's memory cap whenever the service names a memory_limit, so
// a capped container keeps a limit it can hold.
//
// The effective values are in every taskworker process's go_gc_gogc_percent
// and go_gc_gomemlimit_bytes (runtime_metrics.go) and in one log line at start.

import (
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strings"

	"github.com/urnetwork/glog/v2026"
)

type RuntimeSettings struct {
	// The collector's GOGC: the heap grows to (1 + GCPercent/100) times the
	// live heap and its roots before the next cycle.
	GCPercent int
	// The runtime's soft memory limit (GOMEMLIMIT) in bytes. Near it the
	// collector runs more often than GCPercent asks, with its CPU capped at
	// half of GOMAXPROCS.
	//
	// Sizing on 2026-12-22, from the heap goals at GOGC 100
	// (go_memstats_next_gc_bytes; the goal is twice the live heap and roots):
	// a typical process's goal was 1.5-2.0 GiB, so at 400 it is 4-5 GiB, below
	// the limit. The largest goals, in the score export and at an epoch's
	// close, were 7-8.6 GiB, a live heap of up to 4.3 GiB: the limit holds it
	// with about 3 GiB to spare, and collects there about as often as GOGC 100
	// did. Goals over 5.3 GiB took 0.1-0.7% of the process-minutes. The limit
	// also keeps the allocated heap under the 8 GiB at which the monitor's
	// worker-memory signal (monitor/SIGNALS.md 2.12) starts to compare processes.
	// The taskworker containers have no memory cap, and their hosts kept more
	// than 500 GiB available.
	MemoryLimit int64
}

// A new instance on every call.
func DefaultRuntimeSettings() *RuntimeSettings {
	return &RuntimeSettings{
		GCPercent:   400,
		MemoryLimit: 8 * 1024 * 1024 * 1024,
	}
}

// What ApplyRuntimeSettings left in effect.
type AppliedRuntimeSettings struct {
	// The GOGC in effect, and whether the service's GOGC kept it.
	GCPercent        int
	GCPercentFromEnv bool
	// The soft memory limit in effect in bytes, and whether the service's
	// GOMEMLIMIT kept it.
	MemoryLimit        int64
	MemoryLimitFromEnv bool
}

// Sets the process's GOGC and soft memory limit to the taskworker service's,
// except where the service's environment names its own, and logs what is in
// effect. The taskworker service command calls this once at start.
func ApplyRuntimeSettings() AppliedRuntimeSettings {
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		os.LookupEnv,
		debug.SetGCPercent,
		debug.SetMemoryLimit,
		readGCPercent,
	)
	glog.Infof(
		"[taskworker]runtime gogc=%d (from env %t) gomemlimit=%d bytes (from env %t)\n",
		applied.GCPercent,
		applied.GCPercentFromEnv,
		applied.MemoryLimit,
		applied.MemoryLimitFromEnv,
	)
	return applied
}

// ApplyRuntimeSettings with the environment, the runtime setters and the GOGC
// reader passed in.
func applyRuntimeSettings(
	settings *RuntimeSettings,
	lookupEnv func(string) (string, bool),
	setGCPercent func(int) int,
	setMemoryLimit func(int64) int64,
	gcPercent func() int,
) AppliedRuntimeSettings {
	var applied AppliedRuntimeSettings

	if runtimeEnvSet(lookupEnv, "GOGC") {
		applied.GCPercent = gcPercent()
		applied.GCPercentFromEnv = true
	} else {
		setGCPercent(settings.GCPercent)
		applied.GCPercent = settings.GCPercent
	}

	if runtimeEnvSet(lookupEnv, "GOMEMLIMIT") {
		// a negative limit reads the limit without changing it
		applied.MemoryLimit = setMemoryLimit(-1)
		applied.MemoryLimitFromEnv = true
	} else {
		setMemoryLimit(settings.MemoryLimit)
		applied.MemoryLimit = settings.MemoryLimit
	}

	return applied
}

// An empty value is unset, as the runtime reads it.
func runtimeEnvSet(lookupEnv func(string) (string, bool), name string) bool {
	value, ok := lookupEnv(name)
	return ok && strings.TrimSpace(value) != ""
}

// The runtime's GOGC, read without changing it (debug.SetGCPercent with a
// negative value turns the collector off).
func readGCPercent() int {
	samples := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int(samples[0].Value.Uint64())
}
