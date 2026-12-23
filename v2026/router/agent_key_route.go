package router

import (
	"net/http"

	"github.com/urnetwork/server/v2026/session"
)

// An agent key (an API key with a policy, model/agent_key_model.go) is
// refused by default: session authentication fails it on every request the
// router did not mark as one to a route that takes an agent key
// (session/agent_key_route.go). AllowAgentKeys is that mark. The api applies
// it to the routes its agentKeyRoutes table names, and to no other.

// AllowAgentKeys returns the route with its requests marked as requests to a
// route that takes an agent key, so an agent key authenticates on it. Every
// other credential is unaffected.
func AllowAgentKeys(route *Route) *Route {
	allowed := *route
	allowed.agentKeysAllowed = true
	allowed.handler = agentKeyRouteMark(route.handler)
	return &allowed
}

// AllowsAgentKeys reports whether an agent key authenticates on the route.
func (self *Route) AllowsAgentKeys() bool {
	return self.agentKeysAllowed
}

func agentKeyRouteMark(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		handler(w, r.WithContext(session.WithAgentKeyRoute(r.Context())))
	}
}
