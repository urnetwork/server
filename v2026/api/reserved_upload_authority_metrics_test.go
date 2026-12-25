package api

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urfoundation/sn/v2026/crv4"
	"github.com/urfoundation/sn/v2026/validator"
	"github.com/urnetwork/server/v2026/controller"
)

// A running lane's approval window and native status, as a test sets them.
type reservedUploadTestAuthority struct {
	window validator.ValidatorUploadApprovalWindow
	loaded bool
	status validator.ValidatorUploadNativeStatus
}

func (self reservedUploadTestAuthority) ApprovalWindow() (validator.ValidatorUploadApprovalWindow, bool) {
	return self.window, self.loaded
}

func (self reservedUploadTestAuthority) NativeStatus() validator.ValidatorUploadNativeStatus {
	return self.status
}

// Every series the collector serves, as name{label="value",...} to value,
// through a pedantic registry, which also checks the series against Describe.
func gatherReservedUploadAuthority(t testing.TB, collector prometheus.Collector) map[string]float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			var labels []string
			for _, label := range metric.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", label.GetName(), label.GetValue()))
			}
			series[family.GetName()+"{"+strings.Join(labels, ",")+"}"] = metric.GetGauge().GetValue()
		}
	}
	return series
}

// The live approval as of 12-17: the renewed window runs to native block
// 10,231,642, native epoch 28,356. From a head at block 9,739,882 read at
// 04:48Z that is 491,760 blocks of 12 s, about 68 days, so the gauge says
// 2027-02-23, and the alerts warn 60 days and page 14 days before it.
func TestReservedUploadAuthorityMetricsServeTheApprovalAndTheRuntime(t *testing.T) {
	head := time.Date(2026, 12, 17, 4, 48, 0, 0, time.UTC)
	admitted := validator.ValidatorUploadNativeStatus{HeadBlock: 9739882, HeadTime: head,
		Runtime:         crv4.RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 500, TransactionVersion: 3, StateVersion: 1},
		RuntimeAdmitted: true, RuntimeObserved: head.Add(time.Minute)}
	window := validator.ValidatorUploadApprovalWindow{ValidFromNativeBlock: 9248122, ValidThroughNativeBlock: 10231642, ValidThroughNativeEpoch: 28356}
	const (
		until    = "urnetwork_api_reserved_upload_approval_valid_through_timestamp_seconds{}"
		block    = "urnetwork_api_reserved_upload_approval_valid_through_native_block{}"
		epoch    = "urnetwork_api_reserved_upload_approval_valid_through_native_epoch{}"
		runtime  = `urnetwork_api_reserved_upload_native_runtime_admitted{spec_version="500",transaction_version="3"}`
		unproved = `urnetwork_api_reserved_upload_native_runtime_admitted{spec_version="501",transaction_version="3"}`
	)
	end := float64(head.Unix()) + 491760*12
	if got := time.Unix(int64(end), 0).UTC().Format("2006-01-02"); got != "2027-02-23" {
		t.Fatalf("the window's end is %s", got)
	}
	refused := admitted
	refused.Runtime.SpecVersion, refused.RuntimeAdmitted = 501, false
	lapsed := admitted
	lapsed.HeadBlock = window.ValidThroughNativeBlock
	unread := admitted
	unread.HeadBlock, unread.HeadTime = 0, time.Time{}
	unjudged := admitted
	unjudged.Runtime, unjudged.RuntimeAdmitted, unjudged.RuntimeObserved = crv4.RuntimeVersionIdentity{}, false, time.Time{}
	for _, c := range []struct {
		name      string
		authority reservedUploadAuthority
		want      map[string]float64
	}{
		{"the approved runtime admitted", reservedUploadTestAuthority{window, true, admitted}, map[string]float64{until: end, block: 10231642, epoch: 28356, runtime: 1}},
		{"a runtime the admission refused", reservedUploadTestAuthority{window, true, refused}, map[string]float64{until: end, block: 10231642, epoch: 28356, unproved: 0}},
		{"the last head read is the window's last block", reservedUploadTestAuthority{window, true, lapsed}, map[string]float64{until: float64(head.Unix()), block: 10231642, epoch: 28356, runtime: 1}},
		{"no head read yet", reservedUploadTestAuthority{window, true, unread}, map[string]float64{block: 10231642, epoch: 28356, runtime: 1}},
		{"no runtime judged yet", reservedUploadTestAuthority{window, true, unjudged}, map[string]float64{until: end, block: 10231642, epoch: 28356}},
		{"no approval loaded (a lane off mainnet)", reservedUploadTestAuthority{status: admitted}, map[string]float64{runtime: 1}},
		{"no lane running", nil, map[string]float64{}},
	} {
		collector := newReservedUploadAuthorityCollector()
		collector.authority = func() reservedUploadAuthority { return c.authority }
		if got := gatherReservedUploadAuthority(t, collector); !maps.Equal(got, c.want) {
			t.Errorf("%s: served %v, want %v", c.name, got, c.want)
		}
	}
}

// The process's collector reads the lane last started, through its running
// admission: none while the lane has no admission or no configuration, and
// nothing once the lane has closed.
func TestReservedUploadAuthorityMetricsFollowTheLane(t *testing.T) {
	never := func(context.Context, time.Duration) error { return context.Canceled }
	for _, c := range []struct {
		name    string
		running *controller.StReservedAttemptUpload
	}{
		{"a lane with no configuration", nil},
		{"a lane whose admission is not open", &controller.StReservedAttemptUpload{}},
	} {
		lane := startReservedUploadLane(t.Context(), func(context.Context) (*controller.StReservedAttemptUpload, error) { return c.running, nil }, never)
		if reservedUploadAuthorityMetrics.lane.Load() != lane {
			t.Fatalf("%s: the collector does not follow the lane started last", c.name)
		}
		authority := reservedUploadAuthorityMetrics.authority()
		if c.running == nil && authority != nil || c.running != nil && authority != reservedUploadAuthority(c.running) {
			t.Fatalf("%s: the collector reads %v", c.name, authority)
		}
		if got := gatherReservedUploadAuthority(t, reservedUploadAuthorityMetrics); len(got) != 0 {
			t.Fatalf("%s: served %v", c.name, slices.Sorted(maps.Keys(got)))
		}
		lane.Close()
		if reservedUploadAuthorityMetrics.lane.Load() != nil || reservedUploadAuthorityMetrics.authority() != nil {
			t.Fatalf("%s: the collector still reads a closed lane", c.name)
		}
	}
}
