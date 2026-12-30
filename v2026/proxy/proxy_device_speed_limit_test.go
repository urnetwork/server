package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A process takes a bounded number of runs at a time over all of its devices,
// and a released run makes room exactly once, however often it is released.
func TestSpeedRunsBoundTheRunsOfAProcess(t *testing.T) {
	runs := newSpeedRuns(SpeedRunSettings{Concurrency: 2, ProxyRunCount: 1, ProxyInterval: time.Minute})
	now := time.Unix(1_800_000_000, 0)
	refused := testutil.ToFloat64(speedRunCounter.WithLabelValues(speedRunProcessBusy))
	running := testutil.ToFloat64(speedRunGauge)

	releaseFirst, ok := runs.start(server.NewId(), now)
	if !ok {
		t.Fatal("the first run is refused")
	}
	if _, ok := runs.start(server.NewId(), now); !ok {
		t.Fatal("the second run is refused")
	}
	waiting := server.NewId()
	if release, ok := runs.start(waiting, now); ok || release != nil {
		t.Fatal("a third run is taken at a limit of two")
	}
	if delta := testutil.ToFloat64(speedRunCounter.WithLabelValues(speedRunProcessBusy)) - refused; delta != 1 {
		t.Fatalf("%v refusals counted, want 1", delta)
	}
	if delta := testutil.ToFloat64(speedRunGauge) - running; delta != 2 {
		t.Fatalf("%v runs in progress, want 2", delta)
	}

	releaseFirst()
	releaseFirst()
	// a refusal does not count as a run: the refused proxy runs as soon as there is room
	if _, ok := runs.start(waiting, now); !ok {
		t.Fatal("a released run made no room")
	}
	if _, ok := runs.start(server.NewId(), now); ok {
		t.Fatal("a run released twice made room twice")
	}
}

// By default a process has one run at a time: another proxy's run is refused
// while it goes on, and taken as soon as it has ended.
func TestSpeedRunsAreOneAtATimeByDefault(t *testing.T) {
	runs := newSpeedRuns(DefaultSpeedRunSettings())
	now := time.Unix(1_800_000_000, 0)
	release, ok := runs.start(server.NewId(), now)
	if !ok {
		t.Fatal("the first run is refused")
	}
	waiting := server.NewId()
	if _, ok := runs.start(waiting, now); ok {
		t.Fatal("two runs at once")
	}
	release()
	if _, ok := runs.start(waiting, now); !ok {
		t.Fatal("a run is refused after the other one ended")
	}
}

// One proxy starts at most its count of runs within the interval, also after
// they ended; other proxies are not held, and no record outlives the interval.
func TestSpeedRunsBoundTheRunsOfAProxy(t *testing.T) {
	runs := newSpeedRuns(SpeedRunSettings{Concurrency: 8, ProxyRunCount: 2, ProxyInterval: time.Minute})
	now := time.Unix(1_800_000_000, 0)
	proxyId := server.NewId()
	start := func(proxyId server.Id, after time.Duration) bool {
		release, ok := runs.start(proxyId, now.Add(after))
		if ok {
			release()
		}
		return ok
	}

	if !start(proxyId, 0) || !start(proxyId, 20*time.Second) {
		t.Fatal("a run within the count is refused")
	}
	if start(proxyId, 59*time.Second) {
		t.Fatal("a third run is taken within the interval")
	}
	if !start(server.NewId(), 59*time.Second) {
		t.Fatal("another proxy's run is refused")
	}
	// the first start is out of the interval, the second is not
	if !start(proxyId, time.Minute) {
		t.Fatal("a run is refused after the interval")
	}
	if start(proxyId, 79*time.Second) {
		t.Fatal("the interval does not move with the starts")
	}
	if !start(server.NewId(), time.Hour) {
		t.Fatal("a later run is refused")
	}
	if len(runs.startTimes) != 1 {
		t.Fatalf("%d proxies remembered, want 1", len(runs.startTimes))
	}
}

// Every device a manager opens asks the manager's one bound before a run, a
// replaced device under its proxy's count.
func TestHostedDevicesAskTheManagerForASpeedRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultProxyDeviceManagerSettings()
	if speedRuns := settings.SpeedRuns; speedRuns.Concurrency <= 0 || speedRuns.ProxyRunCount <= 0 || speedRuns.ProxyInterval <= 0 {
		t.Fatalf("the default bounds nothing: %+v", speedRuns)
	}
	settings.SpeedRuns = SpeedRunSettings{Concurrency: 1, ProxyRunCount: 1, ProxyInterval: time.Minute}
	manager := NewProxyDeviceManager(ctx, settings)
	defer manager.Close()
	gate := func(proxyId server.Id) func() (func(), bool) {
		config := &model.ProxyDeviceConfig{}
		config.ProxyId = proxyId
		gate := newProxyDeviceLocalSettings(ctx, config, manager.proxyDeviceSettings(), false).SpeedCheckGate
		if gate == nil {
			t.Fatal("a hosted device asks nobody before a run")
		}
		return gate
	}

	first := server.NewId()
	release, ok := gate(first)()
	if !ok {
		t.Fatal("the first run is refused")
	}
	if _, ok := gate(server.NewId())(); ok {
		t.Fatal("two devices run at once at a limit of one")
	}
	release()
	if _, ok := gate(first)(); ok {
		t.Fatal("a replaced device runs again past its proxy's count")
	}
	if _, ok := gate(server.NewId())(); !ok {
		t.Fatal("a released run made no room")
	}
}
