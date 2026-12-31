package router

import (
	"net/http"

	"github.com/urnetwork/server/v2026/session"
)

// CountCredentials returns the route with its authenticated requests counted
// by kind of credential (session/account_call_credential.go). It refuses
// nothing. The api applies it to the routes its countedAccountRoutes table
// names.
func CountCredentials(route *Route) *Route {
	session.PrepareAccountCallRoute(route.id)
	counted := *route
	counted.credentialsCounted = true
	counted.handler = accountCallRouteMark(route.id, route.handler)
	return &counted
}

func accountCallRouteMark(id string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		handler(w, r.WithContext(session.WithAccountCallRoute(r.Context(), id)))
	}
}

// CountsCredentials reports whether the route's requests are counted by kind
// of credential.
func (self *Route) CountsCredentials() bool {
	return self.credentialsCounted
}
