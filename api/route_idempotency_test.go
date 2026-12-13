package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server/router"
)

// Every entry of the idempotency table names a POST route that Routes()
// serves, and that route carries the record; no other route does. An entry
// whose route was renamed would otherwise leave its route unguarded. Every
// route's policy fits the route's credential (routeAccessFor) and body
// (routeIdempotencyPolicyErrors), and every route the guard's lists name is a
// served public route.
func TestEveryIdempotentRouteIsServed(t *testing.T) {
	served := map[string]*router.Route{}
	for _, route := range Routes() {
		key := routeIdempotencyKey(route)
		_, listed := routeIdempotencyByRoute[key]
		if listed != (route.IdempotencyPolicy() != nil) {
			t.Errorf("%s: listed %t, carries the record %t", key, listed, route.IdempotencyPolicy() != nil)
		}
		if listed && route.Method() != http.MethodPost {
			t.Errorf("%s: an idempotent route that is not a POST", key)
		}
		if listed {
			for _, problem := range routeIdempotencyPolicyErrors(key, routeAccessFor(route), route.IdempotencyPolicy()) {
				t.Errorf("%s: %s", key, problem)
			}
		}
		served[key] = route
	}
	for key := range routeIdempotencyByRoute {
		if served[key] == nil {
			t.Errorf("%s: an idempotent route that is not served", key)
		}
	}
	for name, keys := range map[string]map[string]bool{
		"optional credential":                routeIdempotencyOptionalBearer,
		"secret body with credential answer": routeIdempotencySecretBodies,
	} {
		for key := range keys {
			route := served[key]
			if route == nil {
				t.Errorf("%s: a route of the %s list that is not served", key, name)
			} else if routeAccessFor(route) != routeAccessPublic {
				t.Errorf("%s: a route of the %s list that is not public", key, name)
			}
		}
	}
}

// The guard names each policy that does not fit its route, and none that
// does.
func TestIdempotentRoutePolicyGuardNamesEachMisfit(t *testing.T) {
	policy := func(scope router.IdempotencyScope, fold bool, settings *router.IdempotencySettings) *router.IdempotencyPolicy {
		return &router.IdempotencyPolicy{Store: router.RedisIdempotencyStore(), Scope: scope, FingerprintInRecordKey: fold, Settings: settings}
	}
	for _, c := range []struct {
		key     string
		access  routeAccess
		policy  *router.IdempotencyPolicy
		problem string
	}{
		{key: "POST /auth/verify-send", access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultIdempotencySettings())},
		{key: "POST /network/auth-client", access: routeAccessClient, policy: policy(router.IdempotencyScopeCaller, false, router.DefaultIdempotencySettings())},
		{key: "POST /pay/gift/checkout", access: routeAccessPublic, policy: policy(router.IdempotencyScopeCallerOrRoute, false, router.DefaultIdempotencySettings())},
		{key: "POST /auth/login-with-password", access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, true, router.DefaultCredentialIdempotencySettings())},
		{key: "POST /auth/verify", access: routeAccessPublic, policy: policy(router.IdempotencyScopeCallerOrRoute, true, router.DefaultCredentialIdempotencySettings())},
		{key: "POST /network/auth-client", access: routeAccessClient, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultIdempotencySettings()), problem: "the route scope on a route that reads a credential"},
		{key: "POST /network/auth-client", access: routeAccessClient, policy: policy(router.IdempotencyScopeCallerOrRoute, false, router.DefaultIdempotencySettings()), problem: "the caller-or-route scope on a route whose credential is not optional"},
		{key: "POST /auth/verify-send", access: routeAccessPublic, policy: policy(router.IdempotencyScopeCaller, false, router.DefaultIdempotencySettings()), problem: "the caller scope on a public route"},
		{key: "POST /pay/gift/checkout", access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultIdempotencySettings()), problem: "the route scope on a route whose credential is optional"},
		{key: "POST /auth/login-with-password", access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, false, router.DefaultCredentialIdempotencySettings()), problem: "without FingerprintInRecordKey"},
		{key: "POST /auth/network-create", access: routeAccessPublic, policy: policy(router.IdempotencyScopeRoute, true, router.DefaultIdempotencySettings()), problem: "a credential answer kept longer"},
		{key: "POST /auth/verify-send", access: routeAccessPublic, policy: &router.IdempotencyPolicy{Store: router.RedisIdempotencyStore()}, problem: "an incomplete policy"},
	} {
		problems := routeIdempotencyPolicyErrors(c.key, c.access, c.policy)
		if c.problem == "" {
			if len(problems) != 0 {
				t.Errorf("%s: a fitting policy was named %q", c.key, problems)
			}
			continue
		}
		named := false
		for _, problem := range problems {
			named = named || strings.Contains(problem, c.problem)
		}
		if !named {
			t.Errorf("%s: want %q named, got %q", c.key, c.problem, problems)
		}
	}
}

// The routes whose answer may carry a payment's refund code record their
// answers without it, so a day's record of a caller's answers never holds
// the code beside the caller: each code, the invoice's and its embedded
// status's, becomes "" in place, and every other byte is kept. An answer
// without a code, whatever its key order and empty fields, is recorded byte
// for byte, so its repeat is the first answer.
func TestRefundCodeRoutesRecordNoRefundCode(t *testing.T) {
	const code = "REFUND-K7Q4-M2XD-3PLF-Z6WN-5RTB-2HJV-YC4A-QE5G"
	for _, key := range []string{
		"POST /pay/crypto/intent",
		"POST /pay/data/crypto-intent",
		"POST /pay/gift/crypto-intent",
		"POST /pay/crypto/requote",
		"POST /solana/payment-intent",
		"POST /pay/data/solana-intent",
	} {
		policy := routeIdempotencyByRoute[key]()
		if policy.RecordedBody == nil {
			t.Fatalf("%s records its answers with their refund codes", key)
		}
		answer := `{"intent_id":"synthetic-intent","status_token":"synthetic-token","refund_code":"` + code +
			`","status":{"status":"pending","refund_code":"` + code + `"},"order_id":""}` + "\n"
		want := `{"intent_id":"synthetic-intent","status_token":"synthetic-token","refund_code":"",` +
			`"status":{"status":"pending","refund_code":""},"order_id":""}` + "\n"
		if recorded := policy.RecordedBody([]byte(answer)); string(recorded) != want {
			t.Fatalf("%s records %s, want %s", key, recorded, want)
		}
	}
	for _, body := range []string{
		// an invoice made without shows_refund_code, in its own key order
		`{"intent_id":"synthetic-intent","status_token":"synthetic-token","refund_code":"","status":{"status":"pending"},"plan":""}` + "\n",
		`{"refund_code": "" , "a":1}`,
		`{"intent_id":"synthetic-intent"}`,
		`{"note":"refund_code","list":["REFUND-K7Q4"]}`,
		`not json`,
		``,
	} {
		if recorded := withoutRefundCode([]byte(body)); string(recorded) != body {
			t.Fatalf("an answer without a refund code is recorded as %q, not %q", recorded, body)
		}
	}
	// a code after a space keeps the space
	if recorded := withoutRefundCode([]byte(`{"refund_code" : "` + code + `"}`)); string(recorded) != `{"refund_code" : ""}` {
		t.Fatalf("a spaced code is recorded as %q", recorded)
	}
	// a route whose answer holds no refund code keeps its answers whole
	if routeIdempotencyByRoute["POST /pay/data/checkout"]().RecordedBody != nil {
		t.Fatal("the data checkout's answers are rewritten")
	}
}
