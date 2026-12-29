package gossip

// The gossip service's Go runtime: 8 processors and GOGC 400 (server
// CPUOPT20.md, taskworker, mcp and gossip 1; owner go 2026-12-18) under an
// 8 GiB soft memory limit, which also sizes the links a replica holds
// (link_capacity.go).
//
// At the runtime's defaults a gossip process ran on every processor of its
// host (72-96) at GOGC 100. In CPUOPT20's second window, work stealing between
// those processors was 9.1% of gossip and the collector's work-buffer
// contention 10.2%; both grow with the processor count. The collector was 0.55
// of gossip's 2.59 cores at 1.46 cycles a second. 8 processors and a fifth as
// many cycles save about 20-28% of gossip, 0.5-0.7 cores, for about 1 GB more
// heap over the six processes. No gossip process passed 1.3 cores in any
// 5-minute step, so 8 processors leave it six times its peak.
//
// The gossip service command (cli/gossip) applies these at start, before the
// hub builds its working set.
//
// The standard Go environment variables win: a service that sets GOMAXPROCS,
// GOGC or GOMEMLIMIT in its env_vars keeps that value, and warp sets
// GOMEMLIMIT to 0.9 of the container's memory cap whenever the service names a
// memory_limit. A process whose default processor count is already below 8
// (a container CPU limit, a small host) keeps the lower count.
//
// The effective values are in every gossip process's go_sched_gomaxprocs_threads,
// go_gc_gogc_percent and go_gc_gomemlimit_bytes, and in one log line at start.

import (
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"

	"github.com/urnetwork/glog"
)

type RuntimeSettings struct {
	// The most processors the runtime schedules goroutines on (GOMAXPROCS).
	// A lower default is kept.
	MaxProcs int
	// The collector's GOGC: the heap grows to (1 + GCPercent/100) times the
	// live heap and its roots before the next cycle.
	GCPercent int
	// The runtime's soft memory limit (GOMEMLIMIT) in bytes. Near it the
	// collector runs more often than GCPercent asks, with its CPU capped at
	// half of the processors, so a burst cannot take the heap to five times
	// its live size.
	//
	// Sizing on 2026-12-18: in the 7 days before, the largest heap goal of a
	// gossip process at GOGC 100 was 0.74 GB (go_memstats_next_gc_bytes), a
	// live heap and roots of about 0.37 GB, and the largest resident set 0.92
	// GB. At GOGC 400 that peak goal is about 1.85 GB, which a 4 GiB limit
	// covered.
	//
	// The limit is what a replica's links follow (link_capacity.go), and that
	// sets it since 2026-12-29: 8 GiB carries 4096 links and leaves half of the
	// process's memory to everything but their receive windows. It isn't
	// reserved: the heap grows with the links a replica holds, and up to a live
	// heap of about 1.6 GiB the collector runs no more often than GOGC 400 asks.
	// The gossip containers have no memory cap.
	MemoryLimit int64
}

// A new instance on every call.
func DefaultRuntimeSettings() *RuntimeSettings {
	return &RuntimeSettings{
		MaxProcs:    8,
		GCPercent:   400,
		MemoryLimit: 8 * 1024 * 1024 * 1024,
	}
}

// What ApplyRuntimeSettings left in effect.
type AppliedRuntimeSettings struct {
	// The processors in effect, and whether the service's GOMAXPROCS kept
	// them.
	MaxProcs        int
	MaxProcsFromEnv bool
	// The GOGC in effect, and whether the service's GOGC kept it.
	GCPercent        int
	GCPercentFromEnv bool
	// The soft memory limit in effect in bytes, and whether the service's
	// GOMEMLIMIT kept it.
	MemoryLimit        int64
	MemoryLimitFromEnv bool
}

// Sets the process's processors, GOGC and soft memory limit to the gossip
// service's, except where the service's environment names its own, and logs
// what is in effect. The gossip service command calls this once at start.
func ApplyRuntimeSettings() AppliedRuntimeSettings {
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		os.LookupEnv,
		runtime.GOMAXPROCS,
		debug.SetGCPercent,
		debug.SetMemoryLimit,
		readGCPercent,
	)
	glog.Infof(
		"[gossip]runtime gomaxprocs=%d (from env %t) gogc=%d (from env %t) gomemlimit=%d bytes (from env %t)\n",
		applied.MaxProcs,
		applied.MaxProcsFromEnv,
		applied.GCPercent,
		applied.GCPercentFromEnv,
		applied.MemoryLimit,
		applied.MemoryLimitFromEnv,
	)
	return applied
}

// ApplyRuntimeSettings with the environment, the runtime setters and the GOGC
// reader passed in. setMaxProcs is runtime.GOMAXPROCS: zero reads the value
// without changing it.
func applyRuntimeSettings(
	settings *RuntimeSettings,
	lookupEnv func(string) (string, bool),
	setMaxProcs func(int) int,
	setGCPercent func(int) int,
	setMemoryLimit func(int64) int64,
	gcPercent func() int,
) AppliedRuntimeSettings {
	var applied AppliedRuntimeSettings

	defaultMaxProcs := setMaxProcs(0)
	if runtimeEnvSet(lookupEnv, "GOMAXPROCS") {
		applied.MaxProcs = defaultMaxProcs
		applied.MaxProcsFromEnv = true
	} else if defaultMaxProcs <= settings.MaxProcs {
		applied.MaxProcs = defaultMaxProcs
	} else {
		setMaxProcs(settings.MaxProcs)
		applied.MaxProcs = settings.MaxProcs
	}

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
