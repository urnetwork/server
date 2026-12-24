package proxy

import (
	"context"
	"net/http"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A proxy whose network may not use hosted proxies (model hosted_proxy_plan.go).
// Every path that opens the proxy's device refuses it: HTTPS and SOCKS by
// checkFeature, WireGuard and OpenVPN by the plan check on their clients, and
// the rest by openProxyDeviceInPlan. The proxy is refused, never removed: it
// works again once its network has Pro.
//
// So the refusal is never proxy_gone (proxy_gone.go), which tells a client that
// its proxy is over. The api listener's routes answer 403 with the body
// {"code":"proxy_pro_required","error":...}, and a CONNECT 403 with a text that
// offers nobody Pro: the program that reads it may be an agent's.

// The refusal of a proxy that needs Pro. It is a caller that is not authorized
// too, so each path answers and counts it as it does any plan refusal.
type hostedProxyProRequiredError struct {
	message string
}

var errHostedProxyProRequired error = &hostedProxyProRequiredError{
	message: model.HostedProxyAgentMessage,
}

func (self *hostedProxyProRequiredError) Error() string {
	return self.message
}

func (self *hostedProxyProRequiredError) Is(target error) bool {
	return target == errCallerNotAuthorized
}

// Whether the proxy's network may use it. A manager without a reader allows
// every proxy.
func (self *ProxyDeviceManager) hostedProxyAllowed(ctx context.Context, proxyId server.Id) bool {
	return self.proxyHostedReader == nil || self.proxyHostedReader(ctx, proxyId)
}

// openProxyDeviceFor for a caller that no feature check admitted. Before hosted
// proxies are a part of Pro this is openProxyDeviceFor alone. A plan that cannot
// be read opens the device.
func (self *ProxyDeviceManager) openProxyDeviceInPlan(caller proxyDeviceCaller, proxyId server.Id) (*ProxyDevice, error) {
	allowed := true
	server.HandleError(func() {
		allowed = self.hostedProxyAllowed(self.ctx, proxyId)
	})
	if !allowed {
		return nil, errHostedProxyProRequired
	}
	return self.openProxyDeviceFor(caller, proxyId)
}

// Writes the refusal on the api listener, for our extension and apps. Call it
// before any upgrade or body write.
func writeHostedProxyProRequired(w http.ResponseWriter) {
	writeProxyApiRefusal(w, http.StatusForbidden, model.ReasonProxyProRequired, model.HostedProxyProRequiredMessage)
}
