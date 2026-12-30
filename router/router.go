package router

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// regex table approach inspired by https://benhoyt.com/writings/go-routing/
// Matching is done by a path-segment trie (see route_trie.go) to avoid scanning
// every route per request; the per-route regex remains the source of truth for
// dynamic routes.

// Route is one method+pattern handler. id and captures are precomputed in
// NewRoute so the request path neither formats the stats key nor re-inspects the
// regex per call. index is the route's position in the table, assigned when the
// trie is built; it breaks match ties by first-match-wins.
type Route struct {
	method   string
	pattern  string
	regex    *regexp.Regexp
	handler  http.HandlerFunc
	id       string
	captures bool
	index    int
	// the body policy of a route that streams its body on every front, lb or
	// not (NewStreamingRoute); nil streams only on the lb's mark
	streaming *StreamingBody
	// set by RefuseClientCredentials: decides which client tokens the route
	// refuses before its handler runs; nil refuses none
	clientCredentialRefusal ClientCredentialRefusal
	// set by RefuseStrictExpCredentials: decides which strict_exp tokens the
	// route refuses before its handler runs; nil is a route on the allowlist
	strictExpRefusal ClientCredentialRefusal
	// set by RequireStrictExpProof: decides which strict_exp tokens' requests
	// the route refuses for their proof before its handler runs; nil asks none
	strictExpProofRefusal StrictExpProofRefusal
	// set by RefuseForwardOnlyCredentials: decides which strict_exp tokens a
	// route on the strict_exp allowlist refuses as a forwarding client's
	// before its handler runs; nil is a route on the forwarding allowlist too
	forwardOnlyRefusal ClientCredentialRefusal
	// set by RefuseLagGuestCredentials: the route refuses a lag.dev guest's
	// token before its handler runs
	lagGuestRefused bool
	// refuses the sign-ins of a team's IdP (team_sign_in_credential.go)
	teamSignInRefused bool
	// refuses a terminal's sign-ins (terminal_sign_in_credential.go)
	terminalSignInRefused bool
	// set by RefuseIntendedNetworkMismatch: the route refuses a request whose
	// X-UR-Intended-Network-Id names another network than its credential's,
	// before its handler runs
	intendedNetworkRefused bool
	// set by RequireRolePermission: decides which requests the route refuses
	// for their credential's role before its handler runs; nil asks none
	rolePermissionRefusal RolePermissionRefusal
	// set by RefuseLimitedSignIns: decides which limited sign-ins the route
	// refuses before its handler runs; nil refuses none
	limitedSignInRefusal ClientCredentialRefusal
	// set by RefuseWhileRestoreHeld: whether §19.10's restore hold holds the
	// route now, and the Retry-After it answers with; nil never holds it
	restoreHeld           func() bool
	restoreHoldRetryAfter time.Duration
	// set by AllowAgentKeys: an agent key authenticates on the route. On a
	// route without it, an agent key's authentication fails
	// (session.ErrAgentKeyRouteRefused)
	agentKeysAllowed bool
	// set by CountCredentials: the route's authenticated requests are counted
	// by kind of credential
	credentialsCounted bool
	// set by Idempotent: the record of the route's idempotency keys runs in
	// front of its handler (idempotency.go)
	idempotency *IdempotencyPolicy
}

func NewRoute(method string, pattern string, handler http.HandlerFunc) *Route {
	regex := regexp.MustCompile("^" + pattern + "$")
	return &Route{
		method:   method,
		pattern:  pattern,
		regex:    regex,
		handler:  handler,
		id:       method + " " + regex.String(),
		captures: 0 < regex.NumSubexp(),
	}
}

// NewStreamingRoute is a route whose request body streams from the client
// on every front, with its own StreamingBody policy. The pattern syntax is
// the one a warp `streamable_paths` entry uses, so the lb entry for the
// route is this pattern.
func NewStreamingRoute(method string, pattern string, handler http.HandlerFunc, streaming StreamingBody) *Route {
	route := NewRoute(method, pattern, handler)
	route.streaming = &streaming
	return route
}

func (self *Route) String() string {
	return self.id
}

type pathValuesKey struct{}

type Router struct {
	ctx     context.Context
	routes  []*Route
	trie    *routeTrie
	stats   *RouterStats
	metrics *httpMetrics
	// the policy for a request the lb marks as streamed (StreamingBody)
	streaming StreamingBody
	// a route of the table keeps a record of idempotency keys (Idempotent), so
	// the answers say whether the process runs a key once (stateIdempotency)
	idempotent bool
}

func NewRouter(ctx context.Context, routes []*Route) *Router {
	return &Router{
		ctx:        ctx,
		routes:     routes,
		trie:       newRouteTrie(routes),
		stats:      NewRouterStats(ctx, currentRouterSettings().StatsWindow),
		metrics:    defaultHttpMetrics,
		idempotent: slices.ContainsFunc(routes, func(route *Route) bool { return route.idempotency != nil }),
	}
}

// SetStreamingBody sets the policy applied to a request whose body the lb
// streams (RequestBufferingHeader). The zero policy only drains a body the
// handler left unread after an early response; a service sets deadlines
// that match its HttpServerOptions.
func (self *Router) SetStreamingBody(streaming StreamingBody) {
	self.streaming = streaming
}

// ServeHTTP matches the request via the trie, then dispatches. Only routes with
// capture groups pay for the path-values context and request clone; static
// routes are handed the original request untouched. The panic recover is
// deferred once at function scope (not inside a loop) so it is open-coded and
// does not allocate.
//
// Besides an abort and a done stop, a raise the route does not handle is
// logged and answered 500, except a lock timeout (server.IsLockTimeout), which
// a statement of the route's transaction raises when its wait passes
// server.PgLockTimeout, and a session store that did not answer
// (session.ErrSessionStoreUnavailable): each is logged the same and answered
// as RaiseHttpError answers a returned one, 503 with Retry-After, so the
// caller retries (until 2026-12-12 a lock timeout was a 500).
//
// No route sees a cookie or sends one (session/cookies.go): the request's
// cookie headers are dropped here, before the match, and the response's by
// the metrics writer every response goes through.
//
// The router's own answers declare their length (WriteResponse), as the
// standard wrappers' do.
//
// `http.Handler`
func (self *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	session.DropCookies(r)
	if self.idempotent {
		stateIdempotency(w.Header(), idempotencyPepper, idempotencyNow(r.Context()))
	}

	route, allowedMethods := self.trie.match(r.Method, r.URL.Path)
	if route == nil {
		if 0 < len(allowedMethods) {
			observation, writer := beginHttpRequest(self.metrics, "method_not_allowed", w, r)
			writer.Header().Set("Allow", strings.Join(allowedMethods, ", "))
			writeHttpError(writer, "Method not allowed.", http.StatusMethodNotAllowed)
			observation.finish("method_not_allowed")
		} else {
			observation, writer := beginHttpRequest(self.metrics, "not_found", w, r)
			// http.NotFound's answer
			writeHttpError(writer, "404 page not found", http.StatusNotFound)
			observation.finish("not_found")
		}
		return
	}

	observation, writer := beginHttpRequest(self.metrics, route.id, w, r)

	// set once the route streams its body; the recover below drains it too
	var body *streamingBody

	defer func() {
		if err := recover(); err != nil {
			// Preserve net/http's exact transport-abort signal, including after
			// a flushed prefix. An error response would forge a clean EOF.
			if err == http.ErrAbortHandler {
				observation.finish("aborted")
				panic(err)
			}
			if server.IsDoneError(err) {
				// A child operation can expire while the HTTP caller is still
				// alive (for example the 25s due query inside its 30s request).
				// Returning without a response would forge an empty successful
				// 200. Hijacked sockets and canceled callers retain their owner;
				// an already committed response must abort instead of completing
				// a truncated body or appending an error under its old status.
				if !observation.writer.hijacked && r.Context().Err() == nil {
					if observation.writer.status != 0 {
						observation.finish("aborted")
						panic(http.ErrAbortHandler)
					}
					// a wait that the route gave up says itself when to try
					// again, such as a name check at a process that still loads
					// the names (model/network_name_load.go)
					var retry interface {
						error
						RetryAfterSeconds() int
					}
					if doneErr, ok := err.(error); ok && errors.As(doneErr, &retry) && DeclaresHttpStatus(retry) {
						RaiseHttpError(retry, writer)
					} else {
						writeHttpError(writer, "Service temporarily unavailable.", http.StatusServiceUnavailable)
					}
				}
				observation.finish("canceled")
				return
			}
			if IsDbConnectionLost(err) && !observation.writer.hijacked {
				// A Postgres or PgBouncer restart cut the connection under
				// the route (QD-759): the request is answered retryable, as
				// RaiseHttpError answers the same error returned, and not as
				// the failure a 500 says will repeat. The cause is logged
				// without its stack, which would read as a panic. A response
				// already committed aborts, as a done error's does, since
				// appending to it would forge its end.
				self.stats.Error(route.id)
				glog.Infof("[h]route %s lost its postgres connection: %s\n", route.id, err)
				if observation.writer.status != 0 {
					observation.finish("aborted")
					panic(http.ErrAbortHandler)
				}
				writeDbConnectionLost(writer)
				if body != nil {
					func() {
						defer recover()
						body.drain()
					}()
				}
				observation.finish("unavailable")
				return
			}
			self.stats.Error(route.id)
			glog.Infof(
				"[h]unhandled error from route %s: %s\n",
				route.id,
				server.ErrorJson(err, debug.Stack()),
			)
			func() {
				// note the connection might be hijacked in this case
				defer recover()
				// a lock wait its bound ended (55P03) is a busy resource,
				// and a session store that did not answer an outage: answered
				// as when the handler returns it
				if unavailable, ok := err.(error); ok && (server.IsLockTimeout(unavailable) || sessionStoreUnavailable(unavailable)) {
					RaiseHttpError(unavailable, writer)
					return
				}
				writeHttpError(writer, UnexpectedErrorMessage, http.StatusInternalServerError)
			}()
			if body != nil && !observation.writer.hijacked {
				func() {
					defer recover()
					body.drain()
				}()
			}
			observation.finish("panic")
			return
		}
		observation.finish(httpRequestOutcome(r.Context()))
	}()

	req := r
	if route.captures {
		// only capture-group routes need path values threaded through the context
		matches := route.regex.FindStringSubmatch(r.URL.Path)
		var pathValues []string
		if 1 < len(matches) {
			pathValues = matches[1:]
		}
		req = r.WithContext(context.WithValue(r.Context(), pathValuesKey{}, pathValues))
	}

	if policy, ok := self.streamingPolicy(route, req); ok {
		body = newStreamingBody(req.Body, writer, policy)
		req.Body = body
	}

	startTime := time.Now()
	route.handler(writer, req)
	endTime := time.Now()
	self.stats.Success(route.id, endTime.Sub(startTime))
	if body != nil && !observation.writer.hijacked {
		body.drain()
	}
}

// FlushStats logs the current stats buckets immediately. Called at drain end
// so the final window's requests are reported before the process exits.
func (self *Router) FlushStats() {
	self.stats.Flush()
}

// GetPathValues returns the regex capture groups for the matched route, or nil
// if the route has none. The nil case is safe: static routes do not populate the
// context, and only capture-group handlers call this.
func GetPathValues(r *http.Request) []string {
	pathValues, _ := r.Context().Value(pathValuesKey{}).([]string)
	return pathValues
}
