package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/routeidempotency"
	"github.com/urnetwork/server/v2026/router"
)

// Every entry of the table of idempotent routes (routeidempotency) names a
// POST route that Routes() serves, and a route carries the record exactly
// when its entry has a policy. An entry whose route was renamed would
// otherwise leave its route unguarded, or hold no route to its facts. Every
// route's policy fits the route's credential (routeAccessFor) and the facts
// of its entry (routeIdempotencyPolicyErrors), every entry states a policy or
// a fact, and a route the table says reads an optional credential or holds a
// secret body is public.
func TestEveryIdempotentRouteIsServed(t *testing.T) {
	entries := routeidempotency.Entries()
	served := map[string]*router.Route{}
	for _, route := range Routes() {
		key := routeidempotency.Key(route)
		entry := entries[key]
		keyed := entry.Policy != nil
		if keyed != (route.IdempotencyPolicy() != nil) {
			t.Errorf("%s: keyed in the table %t, carries the record %t", key, keyed, route.IdempotencyPolicy() != nil)
		}
		if keyed && route.IdempotencyPolicy() != nil {
			for _, problem := range routeIdempotencyPolicyErrors(entry, routeAccessFor(route), route.IdempotencyPolicy()) {
				t.Errorf("%s: %s", key, problem)
			}
		}
		served[key] = route
	}
	for key, entry := range entries {
		route := served[key]
		if route == nil {
			t.Errorf("%s: an entry of the table that is not served", key)
			continue
		}
		if route.Method() != http.MethodPost {
			t.Errorf("%s: an entry of the table that is not a POST", key)
		}
		if entry.Policy == nil && !entry.OptionalCredential && !entry.SecretBody {
			t.Errorf("%s: an entry that takes no keys and states no fact", key)
		}
		if (entry.OptionalCredential || entry.SecretBody) && routeAccessFor(route) != routeAccessPublic {
			t.Errorf("%s: an optional credential or a secret body on a route that is not public", key)
		}
	}
}

// The guard names each policy that does not fit its route's credential and
// facts, and none that does.
func TestIdempotentRoutePolicyGuardNamesEachMisfit(t *testing.T) {
	policy := func(scope router.IdempotencyScope, fold bool, settings *router.IdempotencySettings) *router.IdempotencyPolicy {
		return &router.IdempotencyPolicy{Store: router.RedisIdempotencyStore(), Scope: scope, FingerprintInRecordKey: fold, Settings: settings}
	}
	none := routeidempotency.Entry{}
	optional := routeidempotency.Entry{OptionalCredential: true}
	secret := routeidempotency.Entry{SecretBody: true}
	optionalSecret := routeidempotency.Entry{OptionalCredential: true, SecretBody: true}
	for _, c := range []struct {
		name    string
		entry   routeidempotency.Entry
		access  routeAccess
		policy  *router.IdempotencyPolicy
		problem string
	}{
		{name: "public, no credential read", entry: none, access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultIdempotencySettings())},
		{name: "credential", entry: none, access: routeAccessClient, policy: policy(router.IdempotencyScopeCaller, false, router.DefaultIdempotencySettings())},
		{name: "optional credential", entry: optional, access: routeAccessPublic, policy: policy(router.IdempotencyScopeCallerOrRoute, false, router.DefaultIdempotencySettings())},
		{name: "secret body", entry: secret, access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, true, router.DefaultCredentialIdempotencySettings())},
		{name: "optional credential, secret body", entry: optionalSecret, access: routeAccessPublic, policy: policy(router.IdempotencyScopeCallerOrRoute, true, router.DefaultCredentialIdempotencySettings())},
		{name: "credential, route scope", entry: none, access: routeAccessClient, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultIdempotencySettings()), problem: "the route scope on a route that reads a credential"},
		{name: "credential, caller-or-route scope", entry: none, access: routeAccessClient, policy: policy(router.IdempotencyScopeCallerOrRoute, false, router.DefaultIdempotencySettings()), problem: "the caller-or-route scope on a route whose credential is not optional"},
		{name: "public, caller-or-route scope", entry: none, access: routeAccessPublic, policy: policy(router.IdempotencyScopeCallerOrRoute, false, router.DefaultIdempotencySettings()), problem: "the caller-or-route scope on a route whose credential is not optional"},
		{name: "public, caller scope", entry: none, access: routeAccessPublic, policy: policy(router.IdempotencyScopeCaller, false, router.DefaultIdempotencySettings()), problem: "the caller scope on a public route"},
		{name: "optional credential, route scope", entry: optional, access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultIdempotencySettings()), problem: "the route scope on a route whose credential is optional"},
		{name: "secret body, unfolded", entry: secret, access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultCredentialIdempotencySettings()), problem: "without FingerprintInRecordKey"},
		{name: "secret body, kept long", entry: secret, access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, true, router.DefaultIdempotencySettings()), problem: "a credential answer kept longer"},
		{name: "incomplete", entry: none, access: routeAccessPublic, policy: &router.IdempotencyPolicy{Store: router.RedisIdempotencyStore()}, problem: "an incomplete policy"},
	} {
		problems := routeIdempotencyPolicyErrors(c.entry, c.access, c.policy)
		if c.problem == "" {
			if len(problems) != 0 {
				t.Errorf("%s: a fitting policy was named %q", c.name, problems)
			}
			continue
		}
		named := false
		for _, problem := range problems {
			named = named || strings.Contains(problem, c.problem)
		}
		if !named {
			t.Errorf("%s: want %q named, got %q", c.name, c.problem, problems)
		}
	}
}
