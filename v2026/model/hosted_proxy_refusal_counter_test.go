package model

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// How often each request was refused so far in this process.
func hostedProxyTestRefusals() map[string]float64 {
	counts := map[string]float64{}
	for _, request := range []string{HostedProxyRefusedCreate, HostedProxyRefusedReissue, HostedProxyRefusedFetch} {
		counts[request] = testutil.ToFloat64(hostedProxyPlanRefusals.WithLabelValues(request))
	}
	return counts
}

// Fails unless exactly `want` was counted since `before`; a request that want
// does not name must not have been counted.
func hostedProxyTestRequireRefusals(t testing.TB, name string, before map[string]float64, want map[string]float64) {
	t.Helper()
	for request, count := range hostedProxyTestRefusals() {
		if counted := count - before[request]; counted != want[request] {
			t.Fatalf("%s: counted %v refusals of %s, want %v", name, counted, request, want[request])
		}
	}
}

// Every request has its series before the first refusal, and nothing but the
// plan's refusal is counted: not a create that went ahead, not the cap, not the
// create rate, and not another feature of Pro.
func TestHostedProxyRefusalCounterCountsOnlyThePlansRefusal(t *testing.T) {
	families, err := prometheus.DefaultGatherer.Gather()
	connect.AssertEqual(t, err, nil)
	requests := map[string]bool{}
	for _, family := range families {
		if family.GetName() != "urnetwork_hosted_proxy_plan_refusals_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				connect.AssertEqual(t, label.GetName(), "request")
				requests[label.GetValue()] = true
			}
		}
	}
	connect.AssertEqual(t, requests, map[string]bool{"create": true, "reissue": true, "fetch": true})

	clientId := server.NewId()
	create := &AuthNetworkClientArgs{ProxyConfig: &ProxyConfig{}}
	reissue := &AuthNetworkClientArgs{ClientId: &clientId}
	refused := &AuthNetworkClientResult{Error: hostedProxyProRequiredRefusal()}

	before := hostedProxyTestRefusals()
	for _, authClient := range []*AuthNetworkClientArgs{create, reissue} {
		countAuthClientHostedProxyRefusal(authClient, nil)
		countAuthClientHostedProxyRefusal(authClient, &AuthNetworkClientResult{ClientId: &clientId})
		countAuthClientHostedProxyRefusal(authClient, &AuthNetworkClientResult{Error: proxyClientLimitRefusal(1, false)})
		countAuthClientHostedProxyRefusal(authClient, &AuthNetworkClientResult{Error: &AuthNetworkClientError{
			UpgradeRequired: true,
			Message:         "another feature of Pro",
		}})
	}
	CountHostedProxyRefusal(HostedProxyRefusedFetch, nil)
	hostedProxyTestRequireRefusals(t, "nothing refused for the plan", before, nil)

	countAuthClientHostedProxyRefusal(create, refused)
	countAuthClientHostedProxyRefusal(create, refused)
	countAuthClientHostedProxyRefusal(reissue, refused)
	CountHostedProxyRefusal(HostedProxyRefusedFetch, refused.Error)
	hostedProxyTestRequireRefusals(t, "refused for the plan", before, map[string]float64{
		HostedProxyRefusedCreate:  2,
		HostedProxyRefusedReissue: 1,
		HostedProxyRefusedFetch:   1,
	})
}
