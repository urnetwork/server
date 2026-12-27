package proxy

import (
	"errors"
	"math"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

// The lb edges' processes, 24 GiB in 28 GiB containers, take a service's score
// page cache. The proxy hosts' processes, 9000 and 7000 MiB in 10 GiB
// containers, keep the model's, and so does a process without a Go limit or in
// a container capped below 16 GiB: their memory must not grow. Before
// 2026-12-22 every proxy process had the model's 64 MiB (server CPUOPT21.md,
// do now 4).
func TestApplyHostScorePageCacheOnlyAtALargeMemoryLimit(t *testing.T) {
	for _, c := range []struct {
		goMemoryLimit int64
		cgroupCap     int64
		cgroupCapErr  error
		wantResized   bool
	}{
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: hostGcPercentTestEdgeCap, wantResized: true},
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: 0, wantResized: true},
		{goMemoryLimit: hostGcPercentTestProxyLimit, cgroupCap: hostGcPercentTestProxyCap},
		{goMemoryLimit: 7000 * hostGcPercentTestMib, cgroupCap: hostGcPercentTestProxyCap},
		{goMemoryLimit: hostGcPercentTestEdgeLimit, cgroupCap: hostGcPercentTestProxyCap},
		{goMemoryLimit: math.MaxInt64, cgroupCap: hostGcPercentTestEdgeCap},
		{goMemoryLimit: math.MaxInt64, cgroupCapErr: errors.New("no cgroup")},
	} {
		var sizes []int64
		resized := applyHostScorePageCache(
			func() int64 { return c.goMemoryLimit },
			func() (int64, error) { return c.cgroupCap, c.cgroupCapErr },
			func(maxBytes int64) { sizes = append(sizes, maxBytes) },
		)
		if resized != c.wantResized {
			t.Errorf("%+v: resized %t", c, resized)
		}
		if c.wantResized && (len(sizes) != 1 || sizes[0] != model.ServiceClientScorePageCacheMaxBytes) {
			t.Errorf("%+v: sizes %v, want the service's once", c, sizes)
		}
		if !c.wantResized && len(sizes) != 0 {
			t.Errorf("%+v: sizes %v, want the model's kept", c, sizes)
		}
	}
}
