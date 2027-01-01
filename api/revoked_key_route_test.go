package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"net/http"
	"strings"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The refusals this process counted under the revoked key cause.
func revokedKeyRefusals(t testing.TB) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "urnetwork_auth_jwt_rejections_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "cause" && label.GetValue() == string(session.AuthRejectionRevokedKey) {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	t.Fatal("the revoked key cause isn't exported")
	return 0
}

// Every route the API serves to a signed-in caller answers a token that a
// revoked key signed with 401, whichever kind of token it claims to be, and
// counts it under the revoked key's cause. The routes run their own handlers:
// the refusal comes before any of them reads the database, which this test
// doesn't have. A route that reads its request or a switch before the token
// gets a request it takes and an open switch, so that the token alone is what
// it refuses. Three routes answer before they read a token, and are held to
// that answer: x402 is off for them, and an approval must name a registered
// client (TestOauthConsentValidatesTheRequestBeforeSignIn sends one that does).
// So is every route whose tables this binary does not link (unlinkedRoutes).
func TestEveryCredentialRouteRefusesARevokedKeysToken(t *testing.T) {
	signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Testing_RevokeByJwtPublicKey(&signingKey.PublicKey, 1<<20)()
	network := session.NewByJwt(server.NewId(), server.NewId(), "revoked-key", false, false)
	tokens := map[string]*session.ByJwt{
		"a network token": network,
		"a client token":  network.Client(server.NewId(), server.NewId()),
	}

	defer openSwitchedRoutes(network.NetworkId)()
	// what these routes read before the token, as they take it
	validRequests := map[string]struct {
		path string
		body string
	}{
		"POST /team-launch/notice":   {body: `{"notify":true}`},
		"POST /sidecar/cloud-invite": {body: `{"duration_seconds":60}`},
		"POST /sidecar/enclave-invite": {
			body: fmt.Sprintf(`{"duration_seconds":60,"enclave_id":%q,"incarnation":1}`, server.NewId()),
		},
		"GET /sidecar/identity":            {path: "/sidecar/identity?client_id=" + server.NewId().String()},
		"GET /sidecar/signing-key/([^/]+)": {path: "/sidecar/signing-key/" + strings.Repeat("0a", bridge.SigningKeyHashSize)},
	}
	// compute credits ask who calls once x402 is on
	const computeCredits = "POST /compute/credits/x402"
	validSeen := map[string]bool{}
	unlinkedSeen := map[string]bool{}

	answersBeforeTheToken := map[string]int{
		"POST /x402/purchase":      http.StatusNotFound,
		"POST /x402/agent/([^/]+)": http.StatusNotFound,
		"POST /oauth/consent":      http.StatusBadRequest,
	}
	routeCount := 0
	for _, route := range Routes() {
		if routeAccessFor(route) == routeAccessPublic {
			continue
		}
		routeCount += 1
		key := routeAccessKey(route)
		validRequest, readsItsRequest := validRequests[key]
		if readsItsRequest || key == computeCredits {
			validSeen[key] = true
		}
		for what, claims := range tokens {
			token, err := gojwt.NewWithClaims(gojwt.SigningMethodES256, claims).SignedString(signingKey)
			if err != nil {
				t.Fatal(err)
			}
			before := revokedKeyRefusals(t)
			ctx, cancel := context.WithCancel(context.Background())
			// an id where the route reads one, so it goes on to the token
			path := routeAccessTestPath(strings.ReplaceAll(route.Pattern(), "([^/]+)", server.NewId().String()))
			body := `{}`
			if validRequest.path != "" {
				path = validRequest.path
			}
			if validRequest.body != "" {
				body = validRequest.body
			}
			if key == computeCredits {
				controller.SetX402Config(&controller.X402Config{Enabled: true})
			}
			w := serveRouteAccessBody(router.NewRouter(ctx, []*router.Route{route}), route.Method(), path, "Bearer "+token, body)
			if key == computeCredits {
				controller.SetX402Config(nil)
			}
			cancel()
			if unlinkedRoutes[key] {
				unlinkedSeen[key] = true
				requireUnlinkedAnswer(t, key, w)
				continue
			}
			if want, ok := answersBeforeTheToken[key]; ok {
				if w.Code != want {
					t.Errorf("%s: %s: status = %d body = %q, want %d", key, what, w.Code, w.Body.String(), want)
				}
				continue
			}
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s: %s: status = %d body = %q, want 401", key, what, w.Code, w.Body.String())
			}
			if revokedKeyRefusals(t) <= before {
				t.Errorf("%s: %s: the refusal wasn't counted under the revoked key", key, what)
			}
		}
	}
	if len(validSeen) != len(validRequests)+1 {
		t.Fatalf("the routes that read their request first are %v, want %v and %s", validSeen, validRequests, computeCredits)
	}
	if len(unlinkedSeen) != len(unlinkedRoutes) {
		t.Fatalf("unlinkedRoutes names %v, and the routes for a signed-in caller are %v of them", unlinkedRoutes, unlinkedSeen)
	}
	if routeCount <= len(answersBeforeTheToken)+len(unlinkedRoutes) {
		t.Fatalf("%d routes require a credential", routeCount)
	}
}
