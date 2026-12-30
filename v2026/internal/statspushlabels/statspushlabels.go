// Package statspushlabels checks the label names of a process's metrics
// against the ones the stats push adds itself. The commands that push have a
// test that calls it: the registry of a command's test holds every metric the
// process registers as it starts, those of the libraries it links included.
// The source rule of the server package (stats_push_label_rule_test.go) also
// reads the metrics that register later, but of this repository only.
package statspushlabels

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/urnetwork/server/v2026"
)

// Fails for each metric of the default registry with a label the push
// reserves: from its first series on, one such metric stops the push of every
// metric of its process (server.StatsPushReservedLabelNames). Without one, all
// of them push together, with a series each.
func RequireNoneReserved(t testing.TB) {
	t.Helper()
	descs := registeredDescs(prometheus.DefaultRegisterer.(*prometheus.Registry))
	// the go and process collectors alone are fewer
	if len(descs) < 50 {
		t.Fatalf("%d metrics are registered: the command's metrics are not linked into its test", len(descs))
	}
	for _, desc := range descs {
		if reserved := reservedLabelNames(desc); 0 < len(reserved) {
			t.Errorf("labels %v are the stats push's own: %s", reserved, desc)
		}
	}
	if err := pushOneSeriesEach(descs); err != nil {
		t.Errorf("the metrics do not push: %s", err)
	}
}

// Pushes a series of each metric, grouped as the stats push groups a process's.
func pushOneSeriesEach(descs []*prometheus.Desc) error {
	registry := prometheus.NewRegistry()
	if err := registry.Register(oneSeriesEach(descs)); err != nil {
		return err
	}
	pushServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer pushServer.Close()
	// the job is the push client's own label; every other reserved name groups
	pusher := push.New(pushServer.URL, "test").Gatherer(registry)
	for _, labelName := range server.StatsPushReservedLabelNames() {
		if labelName != "job" {
			pusher = pusher.Grouping(labelName, "test")
		}
	}
	return pusher.Push()
}

// A collector of one series of each description.
type oneSeriesEach []*prometheus.Desc

func (self oneSeriesEach) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range self {
		ch <- desc
	}
}

func (self oneSeriesEach) Collect(ch chan<- prometheus.Metric) {
	for _, desc := range self {
		_, variableLabelNames := labelNames(desc)
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, slices.Repeat([]string{"test"}, len(variableLabelNames))...)
	}
}

func registeredDescs(registry *prometheus.Registry) (descs []*prometheus.Desc) {
	ch := make(chan *prometheus.Desc)
	go func() {
		defer close(ch)
		registry.Describe(ch)
	}()
	for desc := range ch {
		descs = append(descs, desc)
	}
	return
}

// The constant labels of a description, as its String writes them.
var constLabelPattern = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="(?:[^"\\]|\\.)*"`)

// A description tells its labels only in its String, after the help text.
func labelNames(desc *prometheus.Desc) (constant []string, variable []string) {
	text := desc.String()
	constStart, variableStart := strings.LastIndex(text, "constLabels: {"), strings.LastIndex(text, "variableLabels: {")
	if constStart < 0 || variableStart < constStart {
		panic(fmt.Sprintf("a description without its labels: %s", text))
	}
	for _, match := range constLabelPattern.FindAllStringSubmatch(text[constStart:variableStart], -1) {
		constant = append(constant, match[1])
	}
	if list := strings.TrimSuffix(text[variableStart+len("variableLabels: {"):], "}}"); list != "" {
		for _, labelName := range strings.Split(list, ",") {
			// a constrained label reads c(name)
			variable = append(variable, strings.TrimSuffix(strings.TrimPrefix(labelName, "c("), ")"))
		}
	}
	return
}

func reservedLabelNames(desc *prometheus.Desc) (reserved []string) {
	constant, variable := labelNames(desc)
	for _, labelName := range slices.Concat(constant, variable) {
		if slices.Contains(server.StatsPushReservedLabelNames(), labelName) {
			reserved = append(reserved, labelName)
		}
	}
	return
}
