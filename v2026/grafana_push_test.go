package server

// What a process says of its own pushes: the size of its registry, and, while
// its pushes fail, why (2026-12-03: nine of ten taskworkers had no metrics for
// hours, and said so once each, some of them with a reason that had passed).

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// A failure is logged when it starts and every interval while it lasts, each
// time with the reason it has then, and its end is logged once. A failure after
// a success starts over.
func TestStatsPushFailureLogRepeatsTheReason(t *testing.T) {
	failureLog := &statsPushFailureLog{interval: DefaultStatsPushSettings().FailureLogInterval}
	start := time.Unix(1796263200, 0)
	rateLimit := errors.New("unexpected status code 502 while pushing to http://127.0.0.1:3100/metrics/job/taskworker: Bad gateway.\n")
	tooLarge := errors.New("unexpected status code 413 while pushing to http://127.0.0.1:3100/metrics/job/taskworker: Push body is larger than the limit of 16777216 bytes.\n")

	type logged struct {
		elapsed time.Duration
		line    string
	}
	lines := []logged{}
	const pushInterval = 15 * time.Second
	for elapsed := time.Duration(0); elapsed < 40*time.Minute; elapsed += pushInterval {
		var err error
		switch {
		case elapsed < time.Minute:
		case elapsed < 5*time.Minute:
			err = rateLimit
		case elapsed < 32*time.Minute:
			// the reason changes while the failure lasts
			err = tooLarge
		case elapsed < 33*time.Minute:
		default:
			err = rateLimit
		}
		if line, ok := failureLog.observe(start.Add(elapsed), err, 49447, 4133049); ok {
			lines = append(lines, logged{elapsed: elapsed, line: line})
		}
	}
	for i, line := range lines {
		if strings.ContainsAny(line.line, "\r\n") {
			t.Errorf("line %d is split: %q", i, line.line)
		}
	}
	want := []struct {
		elapsed time.Duration
		parts   []string
	}{
		{1 * time.Minute, []string{"push error (", "502", "49447 series", "4133049 bytes"}},
		{11 * time.Minute, []string{"push error (", "413", "larger than the limit of 16777216 bytes", "49447 series", "4133049 bytes", "41 pushes failed in 10m0s"}},
		{21 * time.Minute, []string{"413", "81 pushes failed in 20m0s"}},
		{31 * time.Minute, []string{"413", "121 pushes failed in 30m0s"}},
		{32 * time.Minute, []string{"push ok"}},
		{33 * time.Minute, []string{"push error (", "502"}},
	}
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d: %v", len(lines), len(want), lines)
	}
	for i, w := range want {
		if lines[i].elapsed != w.elapsed {
			t.Errorf("line %d at %s, want %s: %q", i, lines[i].elapsed, w.elapsed, lines[i].line)
		}
		for _, part := range w.parts {
			if !strings.Contains(lines[i].line, part) {
				t.Errorf("line %d lacks %q: %q", i, part, lines[i].line)
			}
		}
	}
}

// Successes say nothing, however many.
func TestStatsPushFailureLogIsQuietWhilePushesPass(t *testing.T) {
	failureLog := &statsPushFailureLog{interval: time.Minute}
	for i := range 100 {
		if line, ok := failureLog.observe(time.Unix(1796263200, 0).Add(time.Duration(i)*time.Minute), nil, 1, 1); ok {
			t.Fatalf("push %d logged %q", i, line)
		}
	}
}

// The real pusher through the meter, against a front that takes the first push
// and answers the second 413: the meter has the registry's series as the store
// counts them and the bytes of the body sent, the process's gauges say the
// same, and the failure's line names the front's reason.
func TestStatsPushMeterMeasuresWhatIsPushed(t *testing.T) {
	bodyByteCounts := make(chan int, 2)
	status := http.StatusAccepted
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read the push: %s", err)
		}
		bodyByteCounts <- len(body)
		if status != http.StatusAccepted {
			http.Error(w, "Push body is larger than the limit of 16777216 bytes.", status)
			return
		}
		w.WriteHeader(status)
	}))
	defer front.Close()

	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "meter_test_total", Help: "A counter"}, []string{"kind"})
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "meter_test", Help: "A gauge"})
	histogram := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "meter_test_seconds", Help: "A histogram", Buckets: []float64{0.1, 1, 10}})
	summary := prometheus.NewSummary(prometheus.SummaryOpts{Name: "meter_test_quantiles", Help: "A summary", Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01}})
	registry.MustRegister(counter, gauge, histogram, summary)
	for i := range 7 {
		counter.WithLabelValues(fmt.Sprintf("kind-%d", i)).Inc()
	}
	histogram.Observe(1)
	summary.Observe(1)
	// 7 counters, a gauge, a histogram of 3 buckets, the infinite one, a sum
	// and a count, and a summary of 2 quantiles, a sum and a count
	const seriesCount = 7 + 1 + 6 + 4

	meter := &statsPushMeter{gatherer: registry, client: front.Client()}
	pusher := newGroupedStatsPusher(front.URL, "env-test", "service-test", "block-test", "host-test", "instance-test", "writer", "secret", meter).Client(meter)
	if err := pusher.Push(); err != nil {
		t.Fatal(err)
	}
	bodyByteCount := int64(<-bodyByteCounts)
	if got := meter.seriesCount.Load(); got != seriesCount {
		t.Errorf("the meter counts %d series, want %d", got, seriesCount)
	}
	if got := meter.bodyBytes.Load(); got != bodyByteCount || got == 0 {
		t.Errorf("the meter measures %d bytes, the body was %d", got, bodyByteCount)
	}
	gaugeValue := func(gauge prometheus.Gauge) int64 {
		metric := &dto.Metric{}
		if err := gauge.Write(metric); err != nil {
			t.Fatal(err)
		}
		return int64(metric.GetGauge().GetValue())
	}
	if got := gaugeValue(metricsRegistrySeriesGauge); got != seriesCount {
		t.Errorf("urnetwork_metrics_registry_series = %d, want %d", got, seriesCount)
	}
	if got := gaugeValue(metricsRegistryPushBytesGauge); got != bodyByteCount {
		t.Errorf("urnetwork_metrics_registry_push_bytes = %d, want %d", got, bodyByteCount)
	}

	status = http.StatusRequestEntityTooLarge
	err := pusher.Push()
	if err == nil {
		t.Fatal("a push answered 413 is no error")
	}
	<-bodyByteCounts
	failureLog := &statsPushFailureLog{interval: time.Minute}
	line, ok := failureLog.observe(time.Unix(1796263200, 0), err, meter.seriesCount.Load(), meter.bodyBytes.Load())
	if !ok || !strings.Contains(line, "413") || !strings.Contains(line, "larger than the limit of 16777216 bytes") ||
		!strings.Contains(line, fmt.Sprintf("%d series, %d bytes", seriesCount, bodyByteCount)) {
		t.Errorf("the failure's line does not name the reason and the size: %q", line)
	}
}

// The default registry, which a process pushes, carries both gauges.
func TestStatsPushSizeIsInTheProcessRegistry(t *testing.T) {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, metricFamily := range metricFamilies {
		names[metricFamily.GetName()] = true
	}
	for _, name := range []string{"urnetwork_metrics_registry_series", "urnetwork_metrics_registry_push_bytes"} {
		if !names[name] {
			t.Errorf("the process registry has no %s", name)
		}
	}
}
