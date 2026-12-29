package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"strings"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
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
// doesn't have. Three routes answer before they read a token, and are held to
// that answer: x402 is off here, and an approval must name a registered client
// (TestOauthConsentValidatesTheRequestBeforeSignIn sends one that does).
func TestEveryCredentialRouteRefusesARevokedKeysToken(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Testing_RevokeByJwtPublicKey(&key.PublicKey, 1<<20)()
	network := session.NewByJwt(server.NewId(), server.NewId(), "revoked-key", false, false)
	tokens := map[string]*session.ByJwt{
		"a network token": network,
		"a client token":  network.Client(server.NewId(), server.NewId()),
	}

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
		for what, claims := range tokens {
			token, err := gojwt.NewWithClaims(gojwt.SigningMethodES256, claims).SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			before := revokedKeyRefusals(t)
			ctx, cancel := context.WithCancel(context.Background())
			// an id where the route reads one, so it goes on to the token
			path := routeAccessTestPath(strings.ReplaceAll(route.Pattern(), "([^/]+)", server.NewId().String()))
			w := serveRouteAccess(router.NewRouter(ctx, []*router.Route{route}), route.Method(), path, "Bearer "+token)
			cancel()
			if want, ok := answersBeforeTheToken[routeAccessKey(route)]; ok {
				if w.Code != want {
					t.Errorf("%s: %s: status = %d body = %q, want %d", routeAccessKey(route), what, w.Code, w.Body.String(), want)
				}
				continue
			}
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s: %s: status = %d body = %q, want 401", routeAccessKey(route), what, w.Code, w.Body.String())
			}
			if revokedKeyRefusals(t) <= before {
				t.Errorf("%s: %s: the refusal wasn't counted under the revoked key", routeAccessKey(route), what)
			}
		}
	}
	if routeCount <= len(answersBeforeTheToken) {
		t.Fatalf("%d routes require a credential", routeCount)
	}
}
