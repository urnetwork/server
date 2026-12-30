//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Routes a private integration child's raw Stripe reads to its own fixture.

package controller

import (
	"errors"
	"net/netip"
	"net/url"
)

// Switches the existing Raw HTTP origin seam for a private test child whose
// fixture is the only caller of Team checkout and its webhook. The caller
// restores the origin after processing the last event.
func Testing_UseLoopbackStripeOrigin(origin string) (func(), error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, errors.New("the Stripe fixture must have a valid loopback origin")
	}
	addr, err := netip.ParseAddrPort(parsed.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || parsed.Scheme != "http" || parsed.User != nil ||
		parsed.Path != "" || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("the Stripe fixture requires an HTTP loopback address and port")
	}
	previous := stripeApiBaseUrl
	stripeApiBaseUrl = origin
	return func() { stripeApiBaseUrl = previous }, nil
}

// Sells Pro at the given Stripe prices, by price tier and plan. The configured ones are read once for the process, so a
// world's own stripe.yml can come too late for them. The answer restores them.
func Testing_SetStripeSubscriptionPrices(prices map[string]map[string]string) func() {
	previous := stripeSubscriptionPricesByTier
	stripeSubscriptionPricesByTier = func() map[string]map[string]string { return prices }
	return func() { stripeSubscriptionPricesByTier = previous }
}
