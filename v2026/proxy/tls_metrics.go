package proxy

// The TLS version of what the proxy service's TLS listeners serve:
// urnetwork_proxy_tls_requests_total, by listener and by the version the
// connection negotiated. https_proxy counts each request of the https proxy
// that asks for a dial, a CONNECT tunnel or a forwarded request; api counts
// each request of the proxy api. Before the listeners' oldest version is
// raised, it shows how many proxy clients still negotiate TLS 1.2. Plain
// http and SOCKS have no TLS and are not counted.

import (
	"crypto/tls"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
)

// The listener labels.
const (
	proxyTlsListenerHttpsProxy = "https_proxy"
	proxyTlsListenerApi        = "api"
)

var proxyTlsRequestsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "proxy",
	Name:      "tls_requests_total",
	Help:      "Requests the proxy service's TLS listeners served, by listener (https_proxy: each request of the https proxy that asks for a dial, a CONNECT tunnel or a forwarded request; api: each request of the proxy api) and the TLS version its connection negotiated (tls1.2, tls1.3, other)",
}, []string{"listener", "version"})

func init() {
	prometheus.MustRegister(proxyTlsRequestsCounter)
}

// The version label of a negotiated TLS version, the values of the front's
// tls_requests_total.
func proxyTlsVersionLabel(version uint16) string {
	switch version {
	case tls.VersionTLS12:
		return "tls1.2"
	case tls.VersionTLS13:
		return "tls1.3"
	default:
		return "other"
	}
}

// Counts r for listener when it came over TLS.
func countProxyTlsRequest(listener string, r *http.Request) {
	if r.TLS == nil {
		return
	}
	proxyTlsRequestsCounter.WithLabelValues(listener, proxyTlsVersionLabel(r.TLS.Version)).Inc()
}

// handler, with each request over TLS counted for listener first.
func newProxyTlsCountingHandler(listener string, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		countProxyTlsRequest(listener, r)
		handler.ServeHTTP(w, r)
	})
}
