package api

import (
	"github.com/urnetwork/server/v2026/routeidempotency"
	"github.com/urnetwork/server/v2026/router"
)

// The api's side of its table of idempotent routes (routeidempotency): the
// table's records in front of the routes it keys, and the guard that holds
// each policy to its route's credential (routeAccessFor) and to the facts the
// table states of the route.

// What is wrong with a route's idempotency policy, against the route's
// credential (routeAccessFor) and the facts of its entry in the table;
// nothing for a policy that fits.
//   - Scope: the route scope only on a public route that reads no credential,
//     the caller scope never on a public route, and the caller-or-route scope
//     on a public route whose credential is optional (OptionalCredential).
//   - A secret body whose answer is a credential (SecretBody) folds the body
//     into the record key, and its answers are kept no longer than the
//     credential settings keep them.
func routeIdempotencyPolicyErrors(entry routeidempotency.Entry, access routeAccess, policy *router.IdempotencyPolicy) []string {
	if policy.Store == nil || policy.Scope == 0 || policy.Settings == nil {
		return []string{"an incomplete policy"}
	}
	errors := []string{}
	public := access == routeAccessPublic
	switch policy.Scope {
	case router.IdempotencyScopeRoute:
		if !public {
			errors = append(errors, "the route scope on a route that reads a credential")
		} else if entry.OptionalCredential {
			errors = append(errors, "the route scope on a route whose credential is optional; it takes the caller-or-route scope")
		}
	case router.IdempotencyScopeCaller:
		if public {
			errors = append(errors, "the caller scope on a public route")
		}
	case router.IdempotencyScopeCallerOrRoute:
		if !public || !entry.OptionalCredential {
			errors = append(errors, "the caller-or-route scope on a route whose credential is not optional")
		}
	default:
		errors = append(errors, "an unknown scope")
	}
	if entry.SecretBody {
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
// the table keys (routeidempotency.Policy). Apply it before the credential
// gates (applyRouteAccess), so they run first.
func applyRouteIdempotency(routes []*router.Route) []*router.Route {
	applied := make([]*router.Route, 0, len(routes))
	for _, route := range routes {
		if policy := routeidempotency.Policy(route); policy != nil {
			route = router.Idempotent(route, policy)
		}
		applied = append(applied, route)
	}
	return applied
}
