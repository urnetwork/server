package api

// The purchase routes that pay with the network's own money, through the
// route table the API serves with its gates, against the database's Embed
// state: an Embed network's client token, which its operator hands to each
// installation of a third party's app, is refused with 403 before the
// handler, while the network credential and an ordinary network's client
// token, which the URnetwork apps send, reach it (route_authz.go, AUTHZ1.md).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/router"
)

// payRouteReached serves the named routes of the table the API serves, each
// behind its own gates, with a handler that only records that it ran, so no
// request reaches a payment provider.
type payRouteReached struct {
	router  *router.Router
	reached map[string]bool
}

func newPayRouteReached(t testing.TB, ctx context.Context, keys []string) *payRouteReached {
	t.Helper()
	self := &payRouteReached{reached: map[string]bool{}}
	stubbed := []*router.Route{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		for _, want := range keys {
			if key != want {
				continue
			}
			stubbed = append(stubbed, router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
				self.reached[key] = true
				w.WriteHeader(http.StatusOK)
			}))
		}
	}
	if len(stubbed) != len(keys) {
		t.Fatalf("found %d of the routes %v", len(stubbed), keys)
	}
	self.router = router.NewRouter(ctx, stubbed)
	return self
}

// serve sends the route's request with the credential, and returns the status
// and whether the route's handler ran.
func (self *payRouteReached) serve(key string, request routeAccessDbRequest, authorization string) (*httptest.ResponseRecorder, bool) {
	self.reached[key] = false
	// the fixture's request, sent to these routes
	routes := &routeAccessDbFixture{router: self.router}
	w := routes.serve(routeAccessMethod(key), request.path, authorization, request.body)
	return w, self.reached[key]
}

// routeAccessMethod is the method of a route's "METHOD pattern" key.
func routeAccessMethod(key string) string {
	method, _, _ := strings.Cut(key, " ")
	return method
}

// requirePayRoutesRefuseTheEmbedClientToken requires every named route to
// refuse an Embed network's client token with 403 before its handler, and to
// serve the network's root token and API key, through the routes' own gates
// and the database's Embed state; then requires the routes the API serves,
// handlers and all, to refuse the token and change nothing of the network.
func requirePayRoutesRefuseTheEmbedClientToken(t testing.TB, ctx context.Context, keys []string) {
	t.Helper()
	self := newRouteAccessDbFixture(t, ctx)
	self.enableEmbed(t)
	// the operator's backend mints a client for each installation of its app
	_, clientToken := self.mintClient(t, self.key(), nil)
	victimClientId, _ := self.mintClient(t, self.key(), nil)
	requests := routeAccessAdminRequests(self, victimClientId)

	reached := newPayRouteReached(t, ctx, keys)
	for _, key := range keys {
		request, ok := requests[key]
		if !ok {
			t.Fatalf("%s has no request in routeAccessAdminRequests", key)
		}
		w, ran := reached.serve(key, request, "Bearer "+clientToken)
		if ran || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Fatalf("%s: the Embed network's client token status = %d body = %q, handler ran = %t; want 403 refused", key, w.Code, w.Body.String(), ran)
		}
		for name, authorization := range map[string]string{
			"root token": self.root(),
			"api key":    self.key(),
		} {
			if w, ran := reached.serve(key, request, authorization); !ran || w.Code != http.StatusOK {
				t.Fatalf("%s: the Embed network's %s status = %d, handler ran = %t; want the handler", key, name, w.Code, ran)
			}
		}
	}

	before := self.snapshot(t)
	for _, key := range keys {
		request := requests[key]
		w := self.serve(routeAccessMethod(key), request.path, "Bearer "+clientToken, request.body)
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Fatalf("%s: the Embed network's client token status = %d body = %q, want 403 refused", key, w.Code, w.Body.String())
		}
	}
	requireRouteAccessSnapshot(t, before, self.snapshot(t), "the Embed network's client token")
}

// requirePayRoutesServeAnOrdinaryClientToken requires every named route to
// serve the client token of a network that is not Embed, as the URnetwork
// apps send it, through the routes' own gates and the database's state.
func requirePayRoutesServeAnOrdinaryClientToken(t testing.TB, ctx context.Context, keys []string) {
	t.Helper()
	self := newRouteAccessDbFixture(t, ctx)
	// the app mints its client with the root token at sign-in
	_, clientToken := self.mintClient(t, self.root(), nil)
	victimClientId, _ := self.mintClient(t, self.root(), nil)
	requests := routeAccessAdminRequests(self, victimClientId)

	reached := newPayRouteReached(t, ctx, keys)
	for _, key := range keys {
		if w, ran := reached.serve(key, requests[key], "Bearer "+clientToken); !ran || w.Code != http.StatusOK {
			t.Fatalf("%s: an ordinary network's client token status = %d, handler ran = %t; want the handler", key, w.Code, ran)
		}
	}
}

// The Gamma purchases pay from the network's deposit hotkeys, which the
// network's operator funds: they are the network's to start, as App admin
// routes. An Embed network's client token, held by every user of its
// operator's app, is refused them before the handler, and changes nothing;
// the network's root token and API key are served.
func TestEmbedClientTokenCannotStartAGammaPurchaseOfItsNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		requirePayRoutesRefuseTheEmbedClientToken(t, ctx, []string{
			"POST /pay/gamma/intent",
			"POST /pay/gift/gamma-intent",
		})
	})
}

// An ordinary network's client token, which the URnetwork apps send for every
// call once their device starts, still starts a Gamma purchase of its own
// network (AUTHZ1.md, decision 1).
func TestOrdinaryNetworkClientTokenStillStartsAGammaPurchase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		requirePayRoutesServeAnOrdinaryClientToken(t, ctx, []string{
			"POST /pay/gamma/intent",
			"POST /pay/gift/gamma-intent",
		})
	})
}

// The Stripe purchase starts hand out an ephemeral key of the network's Stripe
// customer, which reads and uses the payment methods its operator saved, and
// change that customer's subscriptions: they are the network's to start, as
// App admin routes. An Embed network's client token is refused them before
// the handler, and changes nothing; the network's root token and API key are
// served.
func TestEmbedClientTokenGetsNoStripeKeyOfItsNetworksCustomer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		requirePayRoutesRefuseTheEmbedClientToken(t, ctx, []string{
			"POST /stripe/payment-intent",
			"POST /subscription/stripe/payment-sheet",
			"POST /subscription/stripe/trial-answer",
		})
	})
}

// An ordinary network's client token, which the Stripe-billed apps (the
// non-Play Android flavors, Windows, Linux and the direct-download macOS
// build) send for the payment sheet, still starts a Stripe purchase of its own
// network (AUTHZ1.md, decision 1).
func TestOrdinaryNetworkClientTokenStillStartsAStripePurchase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		requirePayRoutesServeAnOrdinaryClientToken(t, ctx, []string{
			"POST /stripe/payment-intent",
			"POST /subscription/stripe/payment-sheet",
			"POST /subscription/stripe/trial-answer",
		})
	})
}
