// The proxy processes' score page cache: a service's 256 MiB where the process's
// memory limit is at least 16 GiB, the model's 64 MiB everywhere else (server
// CPUOPT21.md, do now 4).
//
// The limit decides, as it does for GOGC (host_gc_percent.go): the lb edges'
// processes, with 24 GiB, take the larger cache, and the proxy hosts', with
// 7000 and 9000 MiB in 10 GiB containers, must not grow. At GOGC 300 the 192
// MiB more of live heap raise an edge process's heap goal by up to 0.8 GB.
package proxy

import (
	"runtime/debug"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// Sizes the process's score page cache from its memory limit, and returns
// whether it took the service's size. The proxy service command calls this
// once at start, after ApplyHostGoMemoryLimit and before it serves.
func ApplyHostScorePageCache() bool {
	return applyHostScorePageCache(
		func() int64 {
			// a negative limit reads the limit without changing it
			return debug.SetMemoryLimit(-1)
		},
		readHostGoMemoryLimitCgroupCap,
		model.ResizeClientScorePageCache,
	)
}

// ApplyHostScorePageCache with the limit and cap readers and the cache's
// setter passed in.
func applyHostScorePageCache(
	readGoMemoryLimit func() int64,
	readCgroupCap func() (int64, error),
	resize func(maxBytes int64),
) bool {
	goMemoryLimit := readGoMemoryLimit()
	cgroupCap, cgroupCapErr := readCgroupCap()
	if !hostMemoryLimitAtLeast(hostLargeMemoryLimit, goMemoryLimit, cgroupCap, cgroupCapErr) {
		return false
	}
	resize(model.ServiceClientScorePageCacheMaxBytes)
	glog.Infof("[proxy]score page cache=%d bytes\n", int64(model.ServiceClientScorePageCacheMaxBytes))
	return true
}
