package router

import "net/http"

// Cache only explicit public successes. Keep credential refusals private
// even when a gate short-circuits before the route's handler runs.
func VaryAuthorization(route *Route) *Route {
	wrapped := *route
	wrapped.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Authorization")
		w.Header().Set("Cache-Control", "private, no-store")
		route.handler(w, r)
	}
	return &wrapped
}
