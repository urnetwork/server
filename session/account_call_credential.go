package session

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
)

// Which kind of credential the account calls are made with. The http metrics
// have the route and no credential (router/metrics.go), and
// urnetwork_session_auth_attempts_total has the credential and no route. Only
// the routes the router marked count here, one label value for each, so the
// two labels stay finite. The totals name no account.

var accountCallsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "session",
	Name:      "account_calls_total",
	Help:      "Authenticated requests to the counted account routes, by configured route and kind of credential, whatever the handler answered.",
}, []string{"route", "credential"})

func init() {
	prometheus.MustRegister(accountCallsTotal)
}

type accountCallRouteKey struct{}

// PrepareAccountCallRoute starts a route's series at zero, so an increase
// sees its first call.
func PrepareAccountCallRoute(route string) {
	for _, credential := range []string{
		RequestCredentialSignIn,
		RequestCredentialDevice,
		RequestCredentialApiKey,
		RequestCredentialOAuth,
	} {
		accountCallsTotal.WithLabelValues(route, credential)
	}
}

// WithAccountCallRoute marks ctx as the context of a request to route, a
// counted account route. Only the router marks one (router.CountCredentials).
func WithAccountCallRoute(ctx context.Context, route string) context.Context {
	return context.WithValue(ctx, accountCallRouteKey{}, route)
}

// recordAccountCall counts an authenticated request to a counted route.
func recordAccountCall(ctx context.Context, clientSession *ClientSession) {
	route, ok := ctx.Value(accountCallRouteKey{}).(string)
	if !ok {
		return
	}
	if credential := requestCredential(clientSession); credential != "" {
		accountCallsTotal.WithLabelValues(route, credential).Inc()
	}
}

// Testing_AccountCalls is the count of one route and kind of credential.
func Testing_AccountCalls(route string, credential string) prometheus.Counter {
	return accountCallsTotal.WithLabelValues(route, credential)
}
