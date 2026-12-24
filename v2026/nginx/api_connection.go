package nginx

// The first api request of each client connection, for what is counted once a
// connection (TlsSettings.ApiConnectionObserver). Each connection's context
// carries whether it was observed, which every request on it, each h2 and h3
// stream included, inherits: ConfigureServer marks the connections of the public
// tcp servers, and connect those of each h3 api connection.

import (
	"context"
	"net/http"
	"net/netip"
	"sync/atomic"
)

// The context key of a connection's observedConnection.
type observedConnectionContextKey struct{}

// One client connection. Safe for concurrent use: its streams race for the one
// observation.
type observedConnection struct {
	// how it arrived
	transport string
	observed  atomic.Bool
	// its post-quantum proof (platform_auth.go)
	platformAuth PlatformAuthConnection
}

// WithObservedConnection marks a connection's context, with how the connection
// arrived (server.KeyExchangeTransport...).
func WithObservedConnection(ctx context.Context, transport string) context.Context {
	return context.WithValue(ctx, observedConnectionContextKey{}, &observedConnection{
		transport: transport,
	})
}

// Gives the first request a connection makes of the api to
// TlsSettings.ApiConnectionObserver. A browser's preflight is not one: it says
// nothing about who asks.
func (self *Front) observeApiConnection(r *http.Request, clientAddr netip.Addr) {
	observer := self.settings.Tls.ApiConnectionObserver
	if observer == nil || r.Method == http.MethodOptions {
		return
	}
	connection, ok := r.Context().Value(observedConnectionContextKey{}).(*observedConnection)
	if ok && connection.observed.CompareAndSwap(false, true) {
		observer(r, connection.transport, clientAddr)
	}
}
