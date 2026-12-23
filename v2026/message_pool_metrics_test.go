package server

import (
	"slices"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
)

func TestMessagePoolMetricsTrackOneLibrarySnapshot(t *testing.T) {
	wantNames := []string{
		"urnetwork_message_pool_taken_total",
		"urnetwork_message_pool_returned_total",
		"urnetwork_message_pool_created_total",
		"urnetwork_message_pool_dropped_total",
		"urnetwork_message_pool_unpooled_taken_total",
		"urnetwork_message_pool_unpooled_bytes_total",
		"urnetwork_message_pool_outstanding",
		"urnetwork_message_pool_retained",
		"urnetwork_message_pool_retained_bytes",
		"urnetwork_message_pool_capacity_bytes",
		"urnetwork_message_pool_packet_retained_bytes",
		"urnetwork_message_pool_large_object_retained_bytes",
		"urnetwork_message_pool_device_tun_egress_outstanding",
		"urnetwork_message_pool_device_tun_egress_outstanding_bytes",
	}

	buffer := connect.MessagePoolGet(1024)
	stats := connect.GetMessagePoolAggregateStats()
	unpooledTaken, unpooledBytes := connect.MessagePoolUnpooledCounts()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newMessagePoolCollector())
	metrics := gatherMessagePoolMetrics(t, registry)

	want := map[string]float64{
		"urnetwork_message_pool_taken_total":                         float64(stats.Taken),
		"urnetwork_message_pool_returned_total":                      float64(stats.Returned),
		"urnetwork_message_pool_created_total":                       float64(stats.Created),
		"urnetwork_message_pool_dropped_total":                       float64(stats.Dropped),
		"urnetwork_message_pool_unpooled_taken_total":                float64(unpooledTaken),
		"urnetwork_message_pool_unpooled_bytes_total":                float64(unpooledBytes),
		"urnetwork_message_pool_outstanding":                         float64(stats.Taken - stats.Returned),
		"urnetwork_message_pool_retained":                            float64(stats.RetainedCount),
		"urnetwork_message_pool_retained_bytes":                      float64(stats.RetainedByteCount),
		"urnetwork_message_pool_capacity_bytes":                      float64(stats.CapacityByteCount),
		"urnetwork_message_pool_packet_retained_bytes":               float64(stats.PacketRetainedByteCount),
		"urnetwork_message_pool_large_object_retained_bytes":         float64(stats.LargeObjectRetainedByteCount),
		"urnetwork_message_pool_device_tun_egress_outstanding":       float64(stats.DeviceTunEgressOutstandingCount),
		"urnetwork_message_pool_device_tun_egress_outstanding_bytes": float64(stats.DeviceTunEgressOutstandingByteCount),
	}
	for _, name := range wantNames {
		if got, ok := metrics[name]; !ok {
			t.Errorf("metric %s is not collected", name)
		} else if got != want[name] {
			t.Errorf("metric %s = %v, want %v", name, got, want[name])
		}
	}

	connect.MessagePoolReturn(buffer)
	registered := gatherMessagePoolMetrics(t, prometheus.DefaultGatherer)
	if _, ok := registered["urnetwork_message_pool_capacity_bytes"]; !ok {
		t.Fatal("root message-pool collector is not registered with the process registry")
	}
}

func gatherMessagePoolMetrics(t testing.TB, gatherer prometheus.Gatherer) map[string]float64 {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]float64{}
	for _, family := range families {
		if len(family.Metric) != 1 {
			continue
		}
		metric := family.Metric[0]
		if metric.Counter != nil {
			values[family.GetName()] = metric.Counter.GetValue()
		} else if metric.Gauge != nil {
			values[family.GetName()] = metric.Gauge.GetValue()
		}
	}
	return values
}

// Each class series carries its class's counts under the class's buffer size,
// one series per class and no other: the size label takes only the library's
// class sizes, 5 of them. The registered collector reads the library's
// classes.
func TestMessagePoolMetricsExportEachClassBySize(t *testing.T) {
	collector := newMessagePoolCollector()
	classStats := []*connect.MessagePoolClassStats{
		{Size: 256, Capacity: 100, Retained: 7, Taken: 1001, Returned: 1000, Created: 11, Dropped: 2},
		{Size: 2048, Capacity: 200, Retained: 256, Taken: 2001, Returned: 2000, Created: 21, Dropped: 1044},
		{Size: 4096, Capacity: 300, Retained: 9, Taken: 3001, Returned: 3000, Created: 31, Dropped: 0},
		{Size: 8192, Capacity: 400, Retained: 10, Taken: 4001, Returned: 4000, Created: 41, Dropped: 4},
		{Size: 12288, Capacity: 500, Retained: 11, Taken: 5001, Returned: 5000, Created: 51, Dropped: 5},
	}
	collector.classStats = func() []*connect.MessagePoolClassStats {
		return classStats
	}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	want := map[string]func(*connect.MessagePoolClassStats) float64{
		"urnetwork_message_pool_class_taken_total":   func(c *connect.MessagePoolClassStats) float64 { return float64(c.Taken) },
		"urnetwork_message_pool_class_created_total": func(c *connect.MessagePoolClassStats) float64 { return float64(c.Created) },
		"urnetwork_message_pool_class_dropped_total": func(c *connect.MessagePoolClassStats) float64 { return float64(c.Dropped) },
		"urnetwork_message_pool_class_retained":      func(c *connect.MessagePoolClassStats) float64 { return float64(c.Retained) },
	}
	got := gatherMessagePoolClassMetrics(t, registry)
	for name, value := range want {
		sizeValues, ok := got[name]
		if !ok {
			t.Fatalf("metric %s is not collected", name)
		}
		if len(sizeValues) != len(classStats) {
			t.Fatalf("metric %s has %d series, want one for each of the %d classes", name, len(sizeValues), len(classStats))
		}
		for _, class := range classStats {
			size := strconv.Itoa(class.Size)
			if got, ok := sizeValues[size]; !ok || got != value(class) {
				t.Errorf("metric %s{size=%q} = %v (%t), want %v", name, size, got, ok, value(class))
			}
		}
	}

	librarySizes := []string{}
	for _, class := range connect.GetMessagePoolClassStats() {
		librarySizes = append(librarySizes, strconv.Itoa(class.Size))
	}
	if len(librarySizes) != 5 {
		t.Fatalf("the library has %d message classes; the size label is bounded by them", len(librarySizes))
	}
	registered := gatherMessagePoolClassMetrics(t, prometheus.DefaultGatherer)
	for name := range want {
		sizes := []string{}
		for size := range registered[name] {
			sizes = append(sizes, size)
		}
		slices.Sort(sizes)
		slices.Sort(librarySizes)
		if !slices.Equal(sizes, librarySizes) {
			t.Errorf("registered metric %s has sizes %v, want the library's %v", name, sizes, librarySizes)
		}
	}
}

// The size-labeled families: metric name, size, value.
func gatherMessagePoolClassMetrics(t testing.TB, gatherer prometheus.Gatherer) map[string]map[string]float64 {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]map[string]float64{}
	for _, family := range families {
		for _, metric := range family.Metric {
			size := ""
			for _, label := range metric.Label {
				if label.GetName() == "size" {
					size = label.GetValue()
				}
			}
			if size == "" {
				continue
			}
			if values[family.GetName()] == nil {
				values[family.GetName()] = map[string]float64{}
			}
			if metric.Counter != nil {
				values[family.GetName()][size] = metric.Counter.GetValue()
			} else if metric.Gauge != nil {
				values[family.GetName()][size] = metric.Gauge.GetValue()
			}
		}
	}
	return values
}
