package api

// The public spec (connect/api/bringyour.yml) and the agent key's refusal: every
// route it documents as taking the network's bearer token says how it answers
// an agent key, and every route it says refuses one does.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// Routes the spec gives a bearer token, which answer an agent key in no shared
// response: they sign nobody in, or their own handler does, for a client or a
// validator, in answers of its own.
var agentKeySpecOwnAnswerRoutes = map[string]bool{
	"POST /auth/verify":                         true,
	"POST /pay/gift/gamma-cancel":               true,
	"GET /oauth/userinfo":                       true,
	"GET /\\.well-known/x402":                   true,
	"GET /verify/stats":                         true,
	"GET /verify/proofs":                        true,
	"POST /connect/control":                     true,
	"POST /sn/head-summary":                     true,
	"POST /sn/validator-class":                  true,
	"GET /sn/attempt-artifact":                  true,
	"HEAD /sn/attempt-artifact":                 true,
	"POST /sn/attempt-artifact":                 true,
	"POST /sn/wallet/consent/history":           true,
	"POST /sn/wallet/network-consent/history":   true,
	"POST /sn/wallet/hotkey-consent/history":    true,
	"POST /sn/wallet/hotkey-delegation/history": true,
	// reads a bearer only to link an identity, and answers a key own_sign_in
	"POST /auth/sso-sign-in": true,
	// a Team's SCIM bearer is a credential of its own kind, and any other is answered 401
	"GET /scim/v2/([^/]+)/ServiceProviderConfig": true,
	"GET /scim/v2/([^/]+)/ResourceTypes":         true,
	"GET /scim/v2/([^/]+)/Schemas":               true,
	"GET /scim/v2/([^/]+)/Users":                 true,
	"POST /scim/v2/([^/]+)/Users":                true,
	"GET /scim/v2/([^/]+)/Users/([^/]+)":         true,
	"PUT /scim/v2/([^/]+)/Users/([^/]+)":         true,
	"PATCH /scim/v2/([^/]+)/Users/([^/]+)":       true,
	"DELETE /scim/v2/([^/]+)/Users/([^/]+)":      true,
	"GET /scim/v2/([^/]+)/Groups":                true,
	"POST /scim/v2/([^/]+)/Groups":               true,
	"GET /scim/v2/([^/]+)/Groups/([^/]+)":        true,
	"PUT /scim/v2/([^/]+)/Groups/([^/]+)":        true,
	"PATCH /scim/v2/([^/]+)/Groups/([^/]+)":      true,
	"DELETE /scim/v2/([^/]+)/Groups/([^/]+)":     true,
}

// agentKeySpecRefusals returns the routes, by "METHOD pattern", the spec says
// refuse an agent key.
func agentKeySpecRefusals(t *testing.T) map[string]bool {
	t.Helper()
	const agentKeyRefused = "#/components/responses/AgentKeyRefused"
	spec := loadSpec(t)
	responses := asMap(asMap(spec.root["components"])["responses"])
	example, _ := asMap(asMap(asMap(responses["AgentKeyRefused"])["content"])["text/plain"])["example"].(string)
	if example != session.AgentKeyRouteRefusedMessage {
		t.Fatalf("AgentKeyRefused example = %q, want the refusal's message %q", example, session.AgentKeyRouteRefusedMessage)
	}
	// the client token refusals, one status, say they refuse an agent key too
	refs := map[string]bool{agentKeyRefused: true}
	for _, name := range []string{"ClientJwtRefused", "EmbedClientJwtRefused", "SidecarProofRefused"} {
		if description, _ := asMap(responses[name])["description"].(string); !strings.Contains(description, "`AgentKeyRefused`") {
			t.Fatalf("%s does not say that an agent key is refused too", name)
		}
		refs["#/components/responses/"+name] = true
	}

	specOperations := map[string]map[string]any{}
	for path, methods := range spec.paths {
		for method, operation := range asMap(methods) {
			specOperations[strings.ToUpper(method)+" "+normalizePath(path)] = asMap(operation)
		}
	}
	refusals := map[string]bool{}
	ownAnswers := map[string]bool{}
	for _, route := range Routes() {
		operation := specOperations[route.Method()+" "+normalizePath(route.Pattern())]
		if operation == nil || !agentKeySpecTakesBearer(spec.root, operation) {
			continue
		}
		key := routeAccessKey(route)
		refused := asMap(asMap(operation["responses"])["403"])
		ref, _ := refused["$ref"].(string)
		// a route with refusals of its own says in their text that an agent key is refused too
		description, _ := refused["description"].(string)
		switch {
		case agentKeyRoutes[key]:
			if ref == agentKeyRefused {
				t.Errorf("%s takes an agent key, and the spec says it refuses one", key)
			}
		case agentKeySpecOwnAnswerRoutes[key]:
			ownAnswers[key] = true
		case !refs[ref] && !strings.Contains(description, "`AgentKeyRefused`"):
			t.Errorf("%s refuses an agent key, and the spec's 403 (%q) does not say so", key, ref)
		default:
			refusals[key] = true
		}
	}
	for key := range agentKeySpecOwnAnswerRoutes {
		if !ownAnswers[key] {
			t.Errorf("agentKeySpecOwnAnswerRoutes names %s, which is no route the spec gives a bearer token", key)
		}
	}
	if len(refusals) == 0 {
		t.Fatal("no route documents the agent key's refusal")
	}
	return refusals
}

// Whether the operation takes the bearer token, by its own security or the
// spec's default.
func agentKeySpecTakesBearer(root map[string]any, operation map[string]any) bool {
	security, ok := operation["security"].([]any)
	if !ok {
		security, _ = root["security"].([]any)
	}
	for _, requirement := range security {
		if _, ok := asMap(requirement)["BearerAuth"]; ok {
			return true
		}
	}
	return false
}

func TestSpecDocumentsTheAgentKeyRefusal(t *testing.T) {
	agentKeySpecRefusals(t)
}

// What some routes answer the bare request below before they ask who calls: 503
// or 404 where this process does not hold their part, 400 where a request has to
// name something. Behind the same gates, whoever asks who calls refuses the key.
// Testing opens the parts it can (openRouteParts), so 503 is left to a binary
// that does not link them.
var agentKeySpecAnswersFirst = map[string]int{
	"DELETE /mail/direct-mx":           http.StatusServiceUnavailable,
	"POST /mail/direct-mx":             http.StatusServiceUnavailable,
	"GET /mail/records":                http.StatusServiceUnavailable,
	"POST /mail/records/check":         http.StatusServiceUnavailable,
	"POST /mail/records/repair":        http.StatusServiceUnavailable,
	"GET /mail/status":                 http.StatusServiceUnavailable,
	"POST /mail/burned":                http.StatusServiceUnavailable,
	"POST /mail/disable":               http.StatusServiceUnavailable,
	"POST /mail/enable":                http.StatusServiceUnavailable,
	"POST /mail/enable-again":          http.StatusServiceUnavailable,
	"POST /network/dns/connect":        http.StatusServiceUnavailable,
	"POST /network/dns/dmarc-manage":   http.StatusServiceUnavailable,
	"GET /sidecar/sync/poll":           http.StatusServiceUnavailable,
	"POST /sidecar/hint":               http.StatusServiceUnavailable,
	"POST /sidecar/push-token":         http.StatusServiceUnavailable,
	"POST /sidecar/wake":               http.StatusServiceUnavailable,
	"POST /smtp/dkim-keys":             http.StatusServiceUnavailable,
	"POST /compute/credits/x402":       http.StatusNotFound,
	"GET /sidecar/identity":            http.StatusBadRequest,
	"GET /sidecar/signing-key/([^/]+)": http.StatusBadRequest,
	"POST /sidecar/cloud-invite":       http.StatusBadRequest,
	"POST /sidecar/enclave-invite":     http.StatusBadRequest,
}

// Opens the parts that sidecar.yml and dns.yml keep closed in a test's process,
// mail, DNS writes, push and wake: their routes answer 503 before they ask who
// calls, and a sweep over the routes is about whom they serve. Answers what
// closes them again.
func openRouteParts(t testing.TB, ctx context.Context) (restore func()) {
	t.Helper()
	root := "p" + strings.ReplaceAll(server.NewId().String()[24:], "-", "") + ".example."
	if server.SidecarMg5Linked() {
		if err := model.EnsureDnsRoot(ctx, root); err != nil {
			t.Fatal(err)
		}
	}
	restoreRoot := model.Testing_SetDnsUserRoot(root)
	popConfig := server.Testing_PushSidecarConfig("sidecar:\n  dns: {enabled: true, writes: true}\n  push: {enabled: true}\n  wake: {enabled: true}\n")
	return func() {
		popConfig()
		restoreRoot()
	}
}

// Requires that the real agent key authorization is refused on the route, whose
// answer to it is w: with the refusal's own message, or, where the route answers
// what agentKeySpecAnswersFirst says before it asks who calls, by whoever asks
// behind the route's gates.
func requireRealAgentKeyRefusal(t testing.TB, route *router.Route, w *httptest.ResponseRecorder, authorization string) {
	t.Helper()
	key := routeAccessKey(route)
	if first, ok := agentKeySpecAnswersFirst[key]; ok && w.Code == first {
		var authErr error
		serveStubbedSignIn(route, authorization, &authErr)
		if !errors.Is(authErr, session.ErrAgentKeyRouteRefused) {
			t.Errorf("%s: an agent key signs in behind the route's gates: %v", key, authErr)
		}
		return
	}
	if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != session.AgentKeyRouteRefusedMessage {
		t.Errorf("%s: an agent key is answered %d %q, want 403 %q", key, w.Code, w.Body.String(), session.AgentKeyRouteRefusedMessage)
	}
}

// Every route the spec says refuses an agent key answers a real one 403 with
// the message the spec gives.
func TestAgentKeyIsRefusedWhereTheSpecSays(t *testing.T) {
	refusals := agentKeySpecRefusals(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		defer openRouteParts(t, ctx)()
		routes := map[string]*router.Route{}
		for _, route := range Routes() {
			routes[routeAccessKey(route)] = route
		}
		for key := range agentKeySpecAnswersFirst {
			if !refusals[key] {
				t.Errorf("agentKeySpecAnswersFirst names %s, which the spec does not say refuses an agent key", key)
			}
		}
		for key := range refusals {
			// the admin sweep covers the routes that answer in their own shape
			if agentKeyRefusalOwnShapeRoutes[key] {
				continue
			}
			method, pattern, _ := strings.Cut(key, " ")
			path := strings.ReplaceAll(pattern, "([^/]+)", server.NewId().String())
			var body any
			if method != http.MethodGet {
				body = map[string]any{}
			}
			w := self.serve(method, path, self.agent(), body)
			requireRealAgentKeyRefusal(t, routes[key], w, self.agent())
		}
	})
}
