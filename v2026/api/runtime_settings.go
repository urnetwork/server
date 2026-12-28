package api

// The api service's Go collector settings: GOGC 400 under a 10 GiB soft memory
// limit (server CPUOPT20.md, api 1; owner go 2026-12-07, built 2026-12-17).
//
// At GOGC 100 the collector cost the api processes about 1.3 cores in
// CPUOPT20's window, and a GOGC of 400 collects a fifth as often for about 2 GB
// more heap a process: 0.9-1.1 cores saved, 1.3-1.5 at the busy hour.
//
// The api service command (cli/api) applies these at start, before the
// process builds its working set. The operator's one-process command
// (cli/all), which also runs the connect exchange and the task worker in the
// same process, keeps the runtime's defaults.
//
// The standard Go environment variables win: a service that sets GOGC or
// GOMEMLIMIT in its env_vars keeps that value, and warp sets GOMEMLIMIT to 0.9
// of the container's memory cap whenever the service names a memory_limit, so
// a capped container keeps a limit it can hold.
//
// The effective values are in every api process's go_gc_gogc_percent and
// go_gc_gomemlimit_bytes (runtime_metrics.go) and in one log line at start.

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
	// half of GOMAXPROCS, so a burst cannot take the heap to five times its
	// live size.
	//
	// Sizing on 2026-12-17: in the 7 days before, the largest heap goal of the
	// 25 api processes at GOGC 100 was 2.5 GiB (go_memstats_next_gc_bytes), a
	// live heap and roots of about 1.25 GiB, so at GOGC 400 that peak goal is
	// about 6.3 GiB and a typical process's about 3.5 GiB. 10 GiB stays above
	// the peak, so the busy hour keeps the whole saving, and up to a live
	// heap of about 4.5 GiB the collector runs no more often than at GOGC 100.
	// The api containers have no memory cap (the api service names no
	// memory_limit), and the api edges kept more than 490 GiB available
	// through those 7 days: five processes a host at the limit is 50 GiB.
	MemoryLimit int64
}

// A new instance on every call.
func DefaultRuntimeSettings() *RuntimeSettings {
	return &RuntimeSettings{
		GCPercent:   400,
		MemoryLimit: 10 * 1024 * 1024 * 1024,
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

// Sets the process's GOGC and soft memory limit to the api service's, except
// where the service's environment names its own, and logs what is in effect.
// The api service command calls this once at start.
func ApplyRuntimeSettings() AppliedRuntimeSettings {
	applied := applyRuntimeSettings(
		DefaultRuntimeSettings(),
		os.LookupEnv,
		debug.SetGCPercent,
		debug.SetMemoryLimit,
		readGCPercent,
	)
	glog.Infof(
		"[api]runtime gogc=%d (from env %t) gomemlimit=%d bytes (from env %t)\n",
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
