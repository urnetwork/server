package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type proxyDeviceTargetFixture struct {
	devices, target, used float64
	legacyBudget          float64
	// the shared part of used; zero reports none
	shared float64
	omit   string
	stale  bool
}

func TestProxyDeviceTargetSignalSyntheticHealthy(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{devices: 2, target: 2 * proxyDeviceTargetBytes, used: proxyDeviceTargetBytes})
	if len(alerts) != 0 {
		t.Fatalf("two independent device targets alerted: %+v", alerts)
	}
}

func TestProxyDeviceTargetSignalSyntheticEmptyProcessIsHealthy(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{})
	if len(alerts) != 0 {
		t.Fatalf("empty current process has no shared admission ceiling: %+v", alerts)
	}
}

func TestProxyDeviceTargetSignalSyntheticMissingPrivateTarget(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{devices: 2, target: proxyDeviceTargetBytes, used: 1})
	alert := requireAlertClass(t, alerts, "proxy-device-target-mismatch")
	if alert.SignalNumber != "14.7d" || !strings.Contains(alert.Markdown(), "32 MiB") {
		t.Fatalf("wrong private-target alert: %+v", alert)
	}
}

func TestProxyDeviceTargetSignalSyntheticMissingMetric(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{devices: 1, target: proxyDeviceTargetBytes, used: 1, omit: "urnetwork_proxy_device_memory_target_bytes"})
	requireAlertClass(t, alerts, "proxy-device-target-unobservable")
}

func TestProxyDeviceTargetSignalSyntheticStaleMetric(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{devices: 1, target: proxyDeviceTargetBytes, used: 1, stale: true})
	requireAlertClass(t, alerts, "proxy-device-target-unobservable")
}

func TestProxyDeviceTargetSignalSyntheticOverTarget(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{devices: 1, target: proxyDeviceTargetBytes, used: proxyDeviceTargetBytes + 1})
	alert := requireAlertClass(t, alerts, "proxy-device-target-pressure")
	if !strings.Contains(alert.Markdown(), "not total RSS") {
		t.Fatal("pressure alert confuses device target with physical memory")
	}
}

// What the devices of a process share, its buffer pools among it, is no
// device's: however much a process of few devices holds of it, its devices are
// within their targets. Root cause: the signal compared the whole tracked use,
// so a process whose pools held more than its devices' targets warned of
// private use its devices did not have.
func TestProxyDeviceTargetSignalSyntheticSharedMemoryIsNoDevicesUse(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	const pools = 1024 * 1024 * 1024
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{
		devices: 2, target: 2 * proxyDeviceTargetBytes, used: pools + proxyDeviceTargetBytes, shared: pools,
	})
	if len(alerts) != 0 {
		t.Fatalf("PROXY_TARGET_CHARGES_SHARED_MEMORY: devices within their targets alerted: %+v", alerts)
	}
	alerts = runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{
		devices: 2, target: 2 * proxyDeviceTargetBytes, used: pools + 2*proxyDeviceTargetBytes + 1, shared: pools,
	})
	alert := requireAlertClass(t, alerts, "proxy-device-target-pressure")
	if !strings.Contains(alert.Observed, "tracked_shared=1073741824") {
		t.Fatalf("the pressure alert omits the shared part: %s", alert.Observed)
	}
}

func TestProxyDeviceTargetSignalSyntheticLegacySharedAdmission(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{
		devices: 2, target: 2 * proxyDeviceTargetBytes, used: proxyDeviceTargetBytes,
		legacyBudget: 24 * 1024 * 1024,
	})
	alert := requireAlertClass(t, alerts, "proxy-device-shared-admission")
	if !strings.Contains(alert.Markdown(), "shared device admission budget") {
		t.Fatalf("legacy aggregate gate was not explained: %+v", alert)
	}
}

func TestProxyDeviceTargetSignalUsesNewestGeneration(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	newProcess := func(instance string, started time.Time, target float64) *proxyDeviceTargetProcess {
		values := map[string]float64{
			"process_start_time_seconds":                       float64(started.Unix()),
			"urnetwork_proxy_devices_live":                     1,
			"urnetwork_proxy_device_memory_target_bytes":       target,
			"urnetwork_proxy_device_memory_tracked_used_bytes": 1,
		}
		sources := map[string]time.Time{}
		for _, name := range proxyDeviceTargetMetrics {
			sources[name] = now
		}
		return &proxyDeviceTargetProcess{host: "proxy.example.test", block: "lane-a", instance: instance, values: values, sources: sources}
	}
	expected := map[string]string{"proxy.example.test\x00lane-a": "proxy.example.test/lane-a"}
	old := newProcess("old", now.Add(-2*time.Hour), 0)
	old.values[proxyDeviceLegacyBudget] = proxyDeviceTargetBytes
	old.sources[proxyDeviceLegacyBudget] = now
	current := newProcess("current", now.Add(-time.Hour), proxyDeviceTargetBytes)
	findings := assessProxyDeviceTargets(map[string]*proxyDeviceTargetProcess{"old": old, "current": current}, expected, now)
	if len(findings) != 1 || findings[0].class != "proxy-device-target-mismatch" || !findings[0].healthy {
		// healthyFinding is a non-alert sentinel with the monitored class.
		t.Fatalf("healthy newest generation was not selected: %+v", findings)
	}
	delete(current.sources, "urnetwork_proxy_device_memory_target_bytes")
	findings = assessProxyDeviceTargets(map[string]*proxyDeviceTargetProcess{"old": old, "current": current}, expected, now)
	if len(findings) != 1 || findings[0].class != "proxy-device-target-unobservable" {
		t.Fatalf("old complete generation hid current missing metric: %+v", findings)
	}
}

func runProxyDeviceTargetFixture(t *testing.T, now time.Time, fixture proxyDeviceTargetFixture) Alerts {
	t.Helper()
	values := map[string]float64{
		"process_start_time_seconds":                       float64(now.Add(-time.Hour).Unix()),
		"urnetwork_proxy_devices_live":                     fixture.devices,
		"urnetwork_proxy_device_memory_target_bytes":       fixture.target,
		"urnetwork_proxy_device_memory_tracked_used_bytes": fixture.used,
	}
	result := []map[string]any{}
	for _, metric := range proxyDeviceTargetMetrics {
		if metric == fixture.omit {
			continue
		}
		sourceTime := now
		if fixture.stale && metric == "urnetwork_proxy_device_memory_target_bytes" {
			sourceTime = now.Add(-2 * time.Minute)
		}
		for _, sample := range []struct {
			name  string
			value float64
		}{{metric, values[metric]}, {metric + proxyDeviceTargetSource, float64(sourceTime.Unix())}} {
			result = append(result, map[string]any{
				"metric": map[string]string{
					"host": "proxy.example.test", "block": "lane-a", "instance": "generation-a",
					"monitor_metric": sample.name,
				},
				"value": []any{float64(now.Unix()), fmt.Sprint(sample.value)},
			})
		}
	}
	for _, optional := range []struct {
		metric string
		value  float64
	}{{proxyDeviceLegacyBudget, fixture.legacyBudget}, {"urnetwork_proxy_device_memory_tracked_shared_bytes", fixture.shared}} {
		if optional.value <= 0 {
			continue
		}
		for _, sample := range []struct {
			name  string
			value float64
		}{{optional.metric, optional.value}, {optional.metric + proxyDeviceTargetSource, float64(now.Unix())}} {
			result = append(result, map[string]any{
				"metric": map[string]string{
					"host": "proxy.example.test", "block": "lane-a", "instance": "generation-a",
					"monitor_metric": sample.name,
				},
				"value": []any{float64(now.Unix()), fmt.Sprint(sample.value)},
			})
		}
	}
	payload, err := json.Marshal(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": "vector", "result": result},
	})
	if err != nil {
		t.Fatal(err)
	}
	source := &syntheticSource{hostFn: func(host HostSettings, command string) (string, error) {
		if host.Name != "metrics.example.test" || !strings.Contains(command, proxyDeviceTargetMarker) ||
			!strings.Contains(command, "urnetwork_proxy_device_memory_target_bytes") {
			return "", fmt.Errorf("unexpected Mimir command on %s", host.Name)
		}
		return string(payload), nil
	}}
	settings := syntheticSettings(source)
	settings.Now = func() time.Time { return now }
	settings.LogServices = []string{"proxy"}
	settings.LogServiceBlocks = map[string][]string{"proxy": {"lane-a"}}
	settings.ProxyPathExpectedHosts = 1
	settings.Hosts = append(settings.Hosts,
		HostSettings{Name: "proxy.example.test", Proxy: &ProxyHostSettings{}},
		HostSettings{Name: "metrics.example.test", Roles: []string{"services"}},
	)
	alerts, err := NewProxyDeviceTargetSignal().Run(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

// Pins the canonical default independently of the implementation constant.
func TestProxyDeviceTargetSignalAcceptsExplicit32MiBTargets(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{
		devices: 2, target: 2 * 32 * 1024 * 1024, used: 12 * 1024 * 1024,
	})
	if len(alerts) != 0 {
		t.Fatalf("two 32 MiB private targets alerted: %+v", alerts)
	}
}

// A still-running old target must not silently pass the new canonical policy.
func TestProxyDeviceTargetSignalRejectsLegacy24MiBTargets(t *testing.T) {
	now := time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC)
	alerts := runProxyDeviceTargetFixture(t, now, proxyDeviceTargetFixture{
		devices: 2, target: 2 * 24 * 1024 * 1024, used: 12 * 1024 * 1024,
	})
	requireAlertClass(t, alerts, "proxy-device-target-mismatch")
}
