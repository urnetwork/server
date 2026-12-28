package router

import (
	"net/http"
	"strings"

	"github.com/urnetwork/server/session"
)

// A limited sign-in (session/limited_sign_in.go) is refused the acts that ask
// for a recent one. The api decides which routes those are
// (api/route_limited.go). The gate runs before the handler and before the record
// of idempotency keys, so the same request may be sent again, with the same key,
// once the person has signed in.
//
// The answer is 403 with the JSON body {"error": ..., "code": "sign_in_again"}
// (session.SignInAgainRequired), never 401, which the apps take for a revoked
// sign-in.

// RefuseLimitedSignIns returns the route with a gate in front of its handler
// that refuses a limited sign-in the refusal applies to. Every other request
// reaches the handler unchanged.
func RefuseLimitedSignIns(route *Route, refusal ClientCredentialRefusal) *Route {
	refused := *route
	refused.limitedSignInRefusal = refusal
	refused.handler = limitedSignInGate(refusal, route.handler)
	return &refused
}

// RefusesLimitedSignIns reports whether the route has the gate.
func (self *Route) RefusesLimitedSignIns() bool {
	return self.limitedSignInRefusal != nil
}

func limitedSignInGate(refusal ClientCredentialRefusal, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if byJwt := requestLimitedSignIn(r); byJwt != nil && refusal(r.Context(), byJwt) {
			RaiseHttpError(session.SignInAgainRequired(), w)
			return
		}
		handler(w, r)
	}
}

// The request's limited sign-in, verified. Any other credential, an API key
// among them, and a missing or invalid one return nil. The claims are read
// unverified first, and a token that fails verification is left to the handler,
// whose authentication refuses it exactly as it would without the gate.
func requestLimitedSignIn(r *http.Request) *session.ByJwt {
	const bearerPrefix = "Bearer "
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, bearerPrefix) {
		return nil
	}
	token := authorization[len(bearerPrefix):]
	if strings.HasPrefix(token, "urn_") {
		// an API key authenticates as its network
		return nil
	}
	if !session.ByJwtLimitedSignInUnverified(token) {
		return nil
	}
	byJwt, err := session.ParseByJwtForAudience(r.Context(), token, session.ByJwtAudienceApi)
	if err != nil || !byJwt.LimitedSignIn() {
		return nil
	}
	return byJwt
}
