// The proxy processes' collector setting: GOGC 300 where the process's memory
// limit is at least 16 GiB, the runtime's GOGC everywhere else (server
// CPUOPT21.md, do now 1; owner go 2026-12-21).
//
// The limit decides, not a setting: the smaller of the process's Go memory
// limit, after ApplyHostGoMemoryLimit, and its container's cgroup memory cap.
// On 2026-12-21 the lb edges' proxy processes ran a 24 GiB Go limit in a
// 28 GiB container (proxy_sizing.yml, services.yml host_overrides), and the
// two proxy hosts 7000 and 9000 MiB in 10 GiB containers. So the edges take
// GOGC 300, and the proxy hosts, which keep 32-61 GiB available and had OOM
// kills in October, keep GOGC 100. A process with no Go limit keeps the
// runtime's GOGC whatever its cap: the Go limit is the guard that holds a
// raised GOGC under the cap. A service whose environment sets GOGC keeps that
// value, as the api and gossip do.
//
// Expected effect (CPUOPT21.md "Memory for CPU", 06:20-07:20Z 12-21): the
// 50 edge processes spent 6.72 cores on GC (7.8% of their CPU, 7.3 in the busy
// hour), collecting every 45-47 s against a heap goal of 6.1-6.7 GB, that is a
// live heap and stacks of about 3.2 GB. A cycle's mark work follows the live
// heap, not the goal, so GC CPU follows the cycle count. At GOGC 300 the
// headroom triples, and a cycle would come every 135 s, past the runtime's
// forced cycle at 120 s: cycles come every 120-125 s, 0.37-0.38 of today's,
// and GC falls to about 2.5 cores, a saving of about 4.2-4.3 (4.7 in the busy
// hour). GOGC 400 would save nothing more, since the forced cycle already
// paces it. The goal grows to about 12-13 GB a process (+4.5 GB, +45 GB an
// edge), half the 24 GiB limit; a live heap past about 6 GB reaches the limit,
// and the limit paces the collector from there, as it does today.
package proxy

import (
	"math"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strings"

	"github.com/urnetwork/glog/v2026"
)

// The smallest memory limit in bytes that takes the settings which spend memory
// for CPU: GOGC 300 and the larger score page cache (host_score_page_cache.go).
// 16 GiB is below the edges' 24 GiB Go limit and far above the proxy hosts'
// 9000 MiB.
const hostLargeMemoryLimit = 16 * 1024 * 1024 * 1024

type HostGcPercentSettings struct {
	// The GOGC of a process whose memory limit is at least MinMemoryLimit.
	// 300 is where the heap-paced cycle of the edge processes meets the
	// runtime's forced two-minute cycle on 2026-12-21.
	GcPercent int
	// The smallest memory limit in bytes that takes GcPercent. Nonpositive
	// takes GcPercent at any limit; a process still needs a Go limit.
	MinMemoryLimit int64
}

// A new instance on every call.
func DefaultHostGcPercentSettings() *HostGcPercentSettings {
	return &HostGcPercentSettings{
		GcPercent:      300,
		MinMemoryLimit: hostLargeMemoryLimit,
	}
}

// What ApplyHostGcPercent left in effect.
type AppliedHostGcPercent struct {
	// The GOGC in effect.
	GcPercent int
	// Whether the service's GOGC kept it.
	GcPercentFromEnv bool
	// Whether this process set GcPercent from its memory limit.
	GcPercentFromMemoryLimit bool
	// The memory limit the decision read, in bytes: the smaller of the Go
	// limit and the container's cap, math.MaxInt64 when the process has no
	// Go limit.
	MemoryLimit int64
}

// Sets the process's GOGC from its memory limit and logs what is in effect.
// The proxy service command calls this once at start, after
// ApplyHostGoMemoryLimit and before it builds its working set. The memory
// limit is left as it is.
func ApplyHostGcPercent() AppliedHostGcPercent {
	applied := applyHostGcPercent(
		DefaultHostGcPercentSettings(),
		os.LookupEnv,
		func() int64 {
			// a negative limit reads the limit without changing it
			return debug.SetMemoryLimit(-1)
		},
		readHostGoMemoryLimitCgroupCap,
		debug.SetGCPercent,
		readHostGcPercent,
	)
	glog.Infof(
		"[proxy]runtime gogc=%d (from env %t, from memory limit %t) memory limit=%d bytes\n",
		applied.GcPercent,
		applied.GcPercentFromEnv,
		applied.GcPercentFromMemoryLimit,
		applied.MemoryLimit,
	)
	return applied
}

// ApplyHostGcPercent with the environment, the limit and cap readers, the
// runtime setter and the GOGC reader passed in.
func applyHostGcPercent(
	settings *HostGcPercentSettings,
	lookupEnv func(string) (string, bool),
	readGoMemoryLimit func() int64,
	readCgroupCap func() (int64, error),
	setGcPercent func(int) int,
	readGcPercent func() int,
) AppliedHostGcPercent {
	goMemoryLimit := readGoMemoryLimit()
	cgroupCap, cgroupCapErr := readCgroupCap()
	applied := AppliedHostGcPercent{
		MemoryLimit: hostGcMemoryLimit(goMemoryLimit, cgroupCap, cgroupCapErr),
	}

	// an empty value is unset, as the runtime reads it
	if value, ok := lookupEnv("GOGC"); ok && strings.TrimSpace(value) != "" {
		applied.GcPercent = readGcPercent()
		applied.GcPercentFromEnv = true
		return applied
	}

	if gcPercent, ok := hostGcPercent(goMemoryLimit, cgroupCap, cgroupCapErr, settings); ok {
		setGcPercent(gcPercent)
		applied.GcPercent = gcPercent
		applied.GcPercentFromMemoryLimit = true
		return applied
	}

	applied.GcPercent = readGcPercent()
	return applied
}

// The GOGC a process with this Go memory limit and container cap runs, and
// true; or false when it keeps the runtime's. A cap that is unreadable or
// unlimited (0) leaves the Go limit to decide.
func hostGcPercent(goMemoryLimit int64, cgroupCap int64, cgroupCapErr error, settings *HostGcPercentSettings) (int, bool) {
	if !hostMemoryLimitAtLeast(settings.MinMemoryLimit, goMemoryLimit, cgroupCap, cgroupCapErr) {
		return 0, false
	}
	return settings.GcPercent, true
}

// Whether the process has a Go memory limit, and it and a known container cap
// are both at least minMemoryLimit. Without a Go limit nothing holds a larger
// heap under the cap.
func hostMemoryLimitAtLeast(minMemoryLimit int64, goMemoryLimit int64, cgroupCap int64, cgroupCapErr error) bool {
	if goMemoryLimit <= 0 || goMemoryLimit == math.MaxInt64 {
		return false
	}
	return minMemoryLimit <= hostGcMemoryLimit(goMemoryLimit, cgroupCap, cgroupCapErr)
}

// The smaller of the Go memory limit and a known container cap.
func hostGcMemoryLimit(goMemoryLimit int64, cgroupCap int64, cgroupCapErr error) int64 {
	if cgroupCapErr == nil && 0 < cgroupCap && cgroupCap < goMemoryLimit {
		return cgroupCap
	}
	return goMemoryLimit
}

// The runtime's GOGC, read without changing it (debug.SetGCPercent with a
// negative value turns the collector off).
func readHostGcPercent() int {
	samples := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int(samples[0].Value.Uint64())
}
