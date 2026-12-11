package api

import (
	"github.com/urnetwork/server/router"
)

// The routes that take idempotency keys (router/idempotency.go), by "METHOD
// pattern". A keyed request to one of them runs at most once per caller and
// key, and its repeats get its first answer; a request without a key runs as
// before. TestEveryIdempotentRouteIsServed fails for an entry with no route,
// and for a policy that does not fit its route (routeIdempotencyPolicyErrors).
//
// The store follows the route's stakes: Redis, which a request runs without
// when it is unavailable, for a message, a code or a mint; Postgres, which
// refuses with 503 when it is unavailable, for money. The scope follows the
// route's credential (routeAccessFor): a route that reads no credential is
// scoped by the route alone, and a repeat must then present the same request
// content; a public route whose credential is optional
// (routeIdempotencyOptionalBearer) is scoped by the route without one and by
// the caller with one; every other route by its caller. A route whose body
// holds a secret and whose answer is a credential
// (routeIdempotencySecretBodies) folds the body into its record key and keeps
// its answers briefly.
var routeIdempotencyByRoute = map[string]func() *router.IdempotencyPolicy{
	// mails or texts a verification code, and voids the code sent before it
	"POST /auth/verify-send": func() *router.IdempotencyPolicy {
		return &router.IdempotencyPolicy{
			Store:    router.RedisIdempotencyStore(),
			Scope:    router.IdempotencyScopeRoute,
			Settings: router.DefaultIdempotencySettings(),
		}
	},
	// mints a client and its token; may settle an x402 payment first
	"POST /network/auth-client": func() *router.IdempotencyPolicy {
		return &router.IdempotencyPolicy{
			Store:              router.RedisIdempotencyStore(),
			Scope:              router.IdempotencyScopeCaller,
			FingerprintHeaders: router.X402FingerprintHeaders(),
			Settings:           router.DefaultIdempotencySettings(),
		}
	},
	// credits a balance code's data or Pro year to the caller's network
	"POST /subscription/redeem-balance-code": func() *router.IdempotencyPolicy {
		return &router.IdempotencyPolicy{
			Store:    router.PgIdempotencyStore(),
			Scope:    router.IdempotencyScopeCaller,
			Settings: router.DefaultDurableIdempotencySettings(),
		}
	},
}

// The public routes whose handler reads a credential when one is sent
// (router.WrapWithInputOptionalAuth and its kin, model.AuthVerify): their
// keys are scoped by router.IdempotencyScopeCallerOrRoute, so a signed-out
// request and a caller's never share a record, and a caller's answer never
// goes to a request without its credential.
var routeIdempotencyOptionalBearer = map[string]bool{
	"POST /auth/verify":              true,
	"POST /pay/crypto/quote":         true,
	"POST /pay/gift/checkout":        true,
	"POST /pay/gift/crypto-intent":   true,
	"POST /stats/points-leaderboard": true,
	"POST /network/find-providers2":  true,
}

// The public routes whose request body holds a secret (a password, a code, a
// seedphrase, a sign-in provider's token, an oauth client's secret or grant)
// and whose answer is a credential (a session token, a minted client's token,
// an oauth token). Their keys fold the body into the record key
// (FingerprintInRecordKey), so neither a 422 nor a replay tells whoever holds
// a key whether a guessed body is the one that ran, without the handler's own
// limits, and their answers are kept no longer than
// router.DefaultCredentialIdempotencySettings keeps them.
var routeIdempotencySecretBodies = map[string]bool{
	"POST /auth/login":               true,
	"POST /auth/login-with-password": true,
	"POST /auth/verify":              true,
	"POST /auth/password-set":        true,
	"POST /auth/network-create":      true,
	"POST /auth/code-login":          true,
	"POST /device/confirm-adopt":     true,
	"POST /oauth/token":              true,
}

// A route's entry name in the tables: "METHOD pattern".
func routeIdempotencyKey(route *router.Route) string {
	return route.Method() + " " + route.Pattern()
}

// What is wrong with a route's idempotency policy, against the route's
// credential (routeAccessFor) and its body; nothing for a policy that fits.
//   - Scope: the route scope only on a public route that reads no credential,
//     the caller scope never on a public route, and the caller-or-route scope
//     on a public route whose credential is optional.
//   - A secret body whose answer is a credential folds the body into the
//     record key, and its answers are kept no longer than the credential
//     settings keep them.
func routeIdempotencyPolicyErrors(key string, access routeAccess, policy *router.IdempotencyPolicy) []string {
	if policy.Store == nil || policy.Scope == 0 || policy.Settings == nil {
		return []string{"an incomplete policy"}
	}
	errors := []string{}
	public := access == routeAccessPublic
	switch policy.Scope {
	case router.IdempotencyScopeRoute:
		if !public {
			errors = append(errors, "the route scope on a route that reads a credential")
		} else if routeIdempotencyOptionalBearer[key] {
			errors = append(errors, "the route scope on a route whose credential is optional; it takes the caller-or-route scope")
		}
	case router.IdempotencyScopeCaller:
		if public {
			errors = append(errors, "the caller scope on a public route")
		}
	case router.IdempotencyScopeCallerOrRoute:
		if !public || !routeIdempotencyOptionalBearer[key] {
			errors = append(errors, "the caller-or-route scope on a route whose credential is not optional")
		}
	default:
		errors = append(errors, "an unknown scope")
	}
	if routeIdempotencySecretBodies[key] {
		if !policy.FingerprintInRecordKey {
			errors = append(errors, "a secret body whose answer is a credential, without FingerprintInRecordKey")
		}
		limit := router.DefaultCredentialIdempotencySettings()
		if limit.RecordTimeout < policy.Settings.RecordTimeout || limit.RecordTimeout < policy.Settings.RefusalRecordTimeout {
			errors = append(errors, "a credential answer kept longer than DefaultCredentialIdempotencySettings keeps one")
		}
	}
	return errors
}

// Puts the record of idempotency keys in front of the handler of every route
// routeIdempotencyByRoute names. Apply it before the credential gates
// (applyRouteAccess), so they run first.
func applyRouteIdempotency(routes []*router.Route) []*router.Route {
	applied := make([]*router.Route, 0, len(routes))
	for _, route := range routes {
		if policy, ok := routeIdempotencyByRoute[routeIdempotencyKey(route)]; ok {
			route = router.Idempotent(route, policy())
		}
		applied = append(applied, route)
	}
	return applied
}
