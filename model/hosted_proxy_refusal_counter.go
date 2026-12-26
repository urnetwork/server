package model

import (
	"github.com/prometheus/client_golang/prometheus"
)

// What a network asked for when it was refused a hosted proxy for its plan
// (hosted_proxy_plan.go), as the counter names it.
const (
	// a new hosted proxy on auth-client, whichever route or tool asked
	HostedProxyRefusedCreate = "create"
	// a new token for a hosted proxy's own client
	HostedProxyRefusedReissue = "reissue"
	// a page load of the hosted MCP, refused before it takes a payment or asks
	// auth-client for a proxy
	HostedProxyRefusedFetch = "fetch"
)

// The refusals are answers of 200 with an error in them, so no request metric
// tells them from a create that went ahead. Refused use of a proxy a network
// has is the proxy's own count (proxy admission_outcome.go, not_in_plan). A
// refusal by a cap or a rate is not counted here.
var hostedProxyPlanRefusals = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "hosted_proxy",
	Name:      "plan_refusals_total",
	Help:      "Requests for a hosted proxy refused because the network's plan has none (proxy_pro_required), by request: create, reissue of a hosted proxy's client, fetch of the hosted MCP",
}, []string{"request"})

// Registers the counter with the default registry. Every request has a series
// from the start, so the first refusal reads as an increase.
func init() {
	for _, request := range []string{HostedProxyRefusedCreate, HostedProxyRefusedReissue, HostedProxyRefusedFetch} {
		hostedProxyPlanRefusals.WithLabelValues(request)
	}
	prometheus.MustRegister(hostedProxyPlanRefusals)
}

// CountHostedProxyRefusal counts one request that is answered with the refusal
// of a hosted proxy that needs Pro. Any other refusal, and none, is not counted.
func CountHostedProxyRefusal(request string, refusal *AuthNetworkClientError) {
	if refusal != nil && refusal.Reason == ReasonProxyProRequired {
		hostedProxyPlanRefusals.WithLabelValues(request).Inc()
	}
}

// Counts auth-client's answer. It is called once a call with the answer the
// caller gets, so a transaction that was tried again counts once.
func countAuthClientHostedProxyRefusal(authClient *AuthNetworkClientArgs, result *AuthNetworkClientResult) {
	if result == nil {
		return
	}
	request := HostedProxyRefusedCreate
	if authClient.ClientId != nil {
		request = HostedProxyRefusedReissue
	}
	CountHostedProxyRefusal(request, result.Error)
}
