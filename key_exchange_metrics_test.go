package server

import (
	"crypto/tls"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func newTestKeyExchangeCounts(maxSeries int) (*keyExchangeCounts, *prometheus.CounterVec) {
	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "test_key_exchange_connections_total"},
		[]string{"target", "transport", "group", "version", "platform"},
	)
	return newKeyExchangeCounts(counter, maxSeries), counter
}

// Every group, app version and platform has its one label.
func TestKeyExchangeConnectionLabels(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		group      tls.CurveID
		known      bool
		appVersion string
		deviceType string
		wantGroup  string
		wantVer    string
		wantPlat   string
		plain      bool
		app        bool
	}{
		{group: tls.X25519MLKEM768, known: true, appVersion: "2026.12.1-1060587890", deviceType: "android", wantGroup: "X25519MLKEM768", wantVer: "2026.12", wantPlat: "android", app: true},
		{group: tls.X25519, known: true, appVersion: "2026.11.30", deviceType: "ios", wantGroup: "X25519", wantVer: "2026.11", wantPlat: "ios", plain: true, app: true},
		{group: tls.SecP256r1MLKEM768, known: true, appVersion: "2026.10.1", deviceType: "macos", wantGroup: "other_hybrid", wantVer: "2026.10", wantPlat: "macos", app: true},
		{group: tls.SecP384r1MLKEM1024, known: true, appVersion: "2026.9.30", deviceType: "windows", wantGroup: "other_hybrid", wantVer: "older", wantPlat: "windows", app: true},
		{group: tls.CurveP256, known: true, appVersion: "2025.4.1", deviceType: "linux", wantGroup: "other", wantVer: "older", wantPlat: "linux", plain: true, app: true},
		{group: tls.CurveP384, known: true, appVersion: "", deviceType: "web", wantGroup: "other", wantVer: "unknown", wantPlat: "web", plain: true},
		// tls 1.2 with no group at all
		{group: 0, known: true, appVersion: "connectctl 1.0", deviceType: "cli", wantGroup: "other", wantVer: "other", wantPlat: "cli", plain: true},
		// the tls ended elsewhere: neither plain nor hybrid is known
		{group: 0, known: false, appVersion: "2027.1.1", deviceType: "server", wantGroup: "unknown", wantVer: "other", wantPlat: "server"},
		{group: tls.X25519, known: false, appVersion: "2026.12.3", deviceType: "unknown", wantGroup: "unknown", wantVer: "2026.12", wantPlat: "unknown"},
		{group: 0x9999, known: true, appVersion: "v2026.12.3", deviceType: "toaster", wantGroup: "other", wantVer: "2026.12", wantPlat: "unknown", plain: true},
	} {
		connection := &KeyExchangeConnection{
			Group: c.group, GroupKnown: c.known, AppVersion: c.appVersion, DeviceType: c.deviceType,
		}
		group, version, platform := connection.Labels(now)
		if group != c.wantGroup || version != c.wantVer || platform != c.wantPlat {
			t.Errorf("%+v: labels %s %s %s, want %s %s %s", connection, group, version, platform, c.wantGroup, c.wantVer, c.wantPlat)
		}
		if connection.Plain() != c.plain || connection.App() != c.app {
			t.Errorf("%+v: plain %t app %t, want %t %t", connection, connection.Plain(), connection.App(), c.plain, c.app)
		}
	}

	// the window of three months crosses a new year
	january := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	for appVersion, want := range map[string]string{
		"2027.1.1":   "2027.1",
		"2026.12.31": "2026.12",
		"2026.11.1":  "2026.11",
		"2026.10.31": "older",
	} {
		if got := keyExchangeVersionLabel(appVersion, january); got != want {
			t.Errorf("%s in january: %s, want %s", appVersion, got, want)
		}
	}
}

// Whatever clients send, a process holds at most the cap and the few folded
// series, and counts every connection.
func TestKeyExchangeCountsAreBounded(t *testing.T) {
	const maxSeries = 8
	counts, counter := newTestKeyExchangeCounts(maxSeries)
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	total := 0
	for _, target := range []string{KeyExchangeTargetConnect, KeyExchangeTargetApi} {
		for _, transport := range []string{KeyExchangeTransportH1, KeyExchangeTransportH3, KeyExchangeTransportDns, KeyExchangeTransportExtender} {
			for _, group := range []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.SecP256r1MLKEM768} {
				for _, deviceType := range []string{"android", "ios", "macos", "windows", "linux", "web", "cli", "server", "", "x"} {
					for i := range 40 {
						counts.count(&KeyExchangeConnection{
							Target: target, Transport: transport, Group: group, GroupKnown: true,
							AppVersion: fmt.Sprintf("%d.%d.%d", 2024+i%4, 1+i%12, 1+i), DeviceType: deviceType,
						}, now)
						total += 1
					}
				}
			}
		}
	}
	// the folded sets: one for each service, transport and group
	if series, most := testutil.CollectAndCount(counter), maxSeries+2*4*4; most < series {
		t.Errorf("%d series, want at most %d", series, most)
	}
	sum := 0.0
	metrics := make(chan prometheus.Metric, 1024)
	counter.Collect(metrics)
	close(metrics)
	for metric := range metrics {
		sum += testutil.ToFloat64(testMetricCollector{metric})
	}
	if int(sum) != total {
		t.Errorf("counted %d of %d connections", int(sum), total)
	}
	// a set that has its series keeps it past the cap
	before := testutil.ToFloat64(counter.WithLabelValues("connect", "h1", "X25519MLKEM768", "older", "android"))
	counts.count(&KeyExchangeConnection{
		Target: "connect", Transport: "h1", Group: tls.X25519MLKEM768, GroupKnown: true,
		AppVersion: "2025.4.1", DeviceType: "android",
	}, now)
	if after := testutil.ToFloat64(counter.WithLabelValues("connect", "h1", "X25519MLKEM768", "older", "android")); after != before+1 {
		t.Errorf("a known set counted %v, want %v", after, before+1)
	}
}

// One collected metric as its own collector.
type testMetricCollector struct {
	metric prometheus.Metric
}

func (self testMetricCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- self.metric.Desc()
}

func (self testMetricCollector) Collect(metrics chan<- prometheus.Metric) {
	metrics <- self.metric
}

// The expected series of a process stay under its cap.
func TestKeyExchangeExpectedSeriesFitTheCap(t *testing.T) {
	// the common ones: hybrid from every app and version, on every transport
	const transports, versions, platforms = 4, 6, 6
	if expected := transports * versions * platforms; keyExchangeMaxSeries < expected {
		t.Errorf("the cap %d is under the %d expected series", keyExchangeMaxSeries, expected)
	}
}

// By calendar day, without the build code; an unknown version or minimum is
// never reached.
func TestAppVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		appVersion string
		minVersion string
		want       bool
	}{
		{"2026.12.1", "2026.12.1", true},
		{"2026.12.1-1060587890", "2026.12.1", true},
		{"v2026.12.2", "2026.12.1", true},
		{"2027.1.1", "2026.12.31", true},
		{"2026.12.10", "2026.12.9", true},
		{"2026.11.30", "2026.12.1", false},
		{"2025.12.31", "2026.1.1", false},
		{"", "2026.12.1", false},
		{"unknown", "2026.12.1", false},
		{"2026.12", "2026.12.1", false},
		{"2026.13.1", "2026.12.1", false},
		{"2026.12.32", "2026.12.1", false},
		{"1.0.0", "2026.12.1", false},
		{"99999.1.1", "2026.12.1", false},
		{"2026.12.1", "", false},
		{"2026.12.1", "soon", false},
	} {
		if got := AppVersionAtLeast(c.appVersion, c.minVersion); got != c.want {
			t.Errorf("AppVersionAtLeast(%q, %q) = %t, want %t", c.appVersion, c.minVersion, got, c.want)
		}
	}
	for value, want := range map[string]bool{
		"2026.12.15": true, "2026.12.15-7": true, "": false, "on": false, "2026.12": false, "2026.2.30": false, "0.0.0": false,
	} {
		if got := IsAppVersion(value); got != want {
			t.Errorf("IsAppVersion(%q) = %t, want %t", value, got, want)
		}
	}
}
