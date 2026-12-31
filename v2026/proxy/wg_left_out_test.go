package proxy

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/proxy/v2026"
)

// Each reason for leaving a WireGuard client out has its own series, and a plan
// refusal has the reason it has at the other protocols.
func TestWgClientsLeftOutByReason(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverPrivateKey, _, err := proxy.WgGenKeyPairStrings()
	if err != nil {
		t.Fatal(err)
	}
	settings := proxy.DefaultWgProxySettings()
	settings.PrivateKey = serverPrivateKey
	settings.Log = connect.NewNoopLogger()
	settings.PeersOnDemand = false
	wgProxy := proxy.NewWgProxy(ctx, settings)
	t.Cleanup(func() {
		_ = wgProxy.Close()
	})
	wg := &wgServer{ctx: ctx, wgProxy: wgProxy}

	reasons := []string{"no_config", "wrong_server_key", "credential", "not_in_plan", "secret_unreadable", "address_taken"}
	read := func() (counts [6]float64) {
		for i, reason := range reasons {
			counts[i] = testutil.ToFloat64(wgClientsLeftOutCounter.WithLabelValues(reason))
		}
		return
	}
	before := read()
	wg.logClientCounts("sync", 0, 0, &wgClientCounts{
		noWgConfig:        1,
		publicKeyMismatch: 2,
		invalidAuthToken:  4,
		notEntitled:       8,
		secretUnreadable:  16,
		aliasCollisions:   32,
	})
	after := read()
	for i, want := range []float64{1, 2, 4, 8, 16, 32} {
		if got := after[i] - before[i]; got != want {
			t.Errorf("%s: %v, want %v", reasons[i], got, want)
		}
	}
	connect.AssertEqual(t, wgLeftOutNotInPlan, proxyDialReasonNotInPlan)

	// nothing left out: every reason keeps its series, and none rises
	wg.logClientCounts("add", 0, 0, &wgClientCounts{})
	connect.AssertEqual(t, read(), after)
	connect.AssertEqual(t, testutil.CollectAndCount(wgClientsLeftOutCounter), len(reasons))
}
