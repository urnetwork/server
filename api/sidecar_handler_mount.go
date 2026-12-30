package api

// sidecar/handler's api/compute routes on api (DESIGN-COMPUTE §14.3; CSRV-M12-04): §14.3's thirteen api/compute rows and
// §48.17's two (below), each a router.Route under the session's auth, served by the handler frame (sidecar/handler's
// compute_api.go, BAL-M12-06), which checks the caller's rights (§9.10) and the request's shape before the route's
// handler runs, or answers 501 not_built for a route no task has registered:
//
//	GET  /compute/balance         GET  /compute/charges         POST /compute/refund
//	POST /compute/checkout        GET  /compute/statement       POST /compute/promo/redeem
//	GET  /compute/paygo      GET  /compute/spend           GET  /compute/terms
//	POST /compute/paygo                                    POST /compute/terms
//	GET  /compute/overruns       POST /compute/overruns
//
// and DESIGN-SECOND-PASS.md §48.17's enclave month reserve, GET and POST /compute/reserve (tier-month-reserve-shapes).
//
// The model routes, GET /compute/models/{sha256}/..., are public and read no credential (compute_models_mount.go,
// CSRV-M11-01), so they are not these.
//
// Each request, in order, every answer but a handler's own success JSON as the device's api client reads a refusal,
// {"code", "retry_after_ms"}, with Retry-After repeating the retry:
//
//  1. 503 unavailable while this binary does not link MG-C1, the compute ledger's tables, before any credential is
//     read.
//  2. The session's credential: 401 unauthenticated for none or one that does not authenticate, 503 unavailable when
//     the check could not run.
//  3. The caller (handler.ComputeApiCaller), from the credential and api's verified state, never from the request:
//     - a client JWT: the sidecar its client is bound to (§5.15), the binding its newest generation and the identity
//     active and of the token's network, so an older generation's token speaks for no sidecar; its row, member,
//     role, tags, enclave capability, ephemeral and Delegation marks and consent from api's gate cache
//     (controller.ApiAuthorizationCache); 503 unavailable while the network's verified state is not loaded, never an
//     allow; 403 credential_refused for a client bound to no sidecar, or one the state does not admit;
//     - the network's own credential: its signed login, which names no client, or an API key whose scopes reach
//     billing (a legacy key, or one scoped all), as the network's, its member the credential's membership and its
//     role that membership's, an Owner for a personal network's own;
//     - on Community (D-CACL-9; owner decision 816), and on Pro where the network keeps its own storage (§11.13.1;
//     model.ReadNetworkKeepsOwnStorage), as the compute block's broker judges it, api holds no projection: a bound client JWT is the network's
//     client with no member, role or consent. It reads the balance and its own overruns, and can send the provider
//     choice authorized by the device's signed policy (§44.7). The owner's sign-in carries the Community mark, by which the frame lets it
//     read the spend view when it is the personal owner's sign-in. The personal owner's id is also the member id
//     used for billing. For the charges, the statement, the spend view and the balance's period a sidecar that this owner's own sign-in
//     brought (model.ClientOfOwnSignIn) carries CommunityOwnerDevice, and reads there what the sign-in reads;
//     - an admin token of one command, which `ur compute` presents for the owner of such a network: the owner's sign-in, for
//     that read alone (compute_view_command.go) or that one act (compute_act_command.go);
//     - any other credential, an API key scoped short of billing or an unsigned identity, as an agent's, which no
//     right reaches (§9.10).
//  4. The body, read to the frame's bound and one byte more, so a longer one is refused whole.
//  5. The frame: the rights, the shape, then the route's handler or not_built.
//
// route_authz.go classifies each route Client, so a client JWT reaches it and the frame narrows, and lists each on
// the strict_exp allowlist and off the forwarding one, so a sidecar's token reaches it and a forwarding client's is
// refused before this runs. Nothing of a caller is kept across requests, and no request's body, query, credential or
// address is logged (I-13).
//
// The routes' handlers run on what this process installs for them: the ledger's payer and promotion hash keys
// (controller.InstallComputeLedgerSecrets), compute's Stripe Checkout (controller.InstallComputeStripe), auto-renew's
// Stripe and payer check (controller.InstallComputeAutoRenew) and the billing notices (controller.InstallComputeNotices),
// each once a process, when the routes are mounted.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The mount's own refusal codes, beside the frame's (handler.ComputeApiRefusal...).
const (
	// No credential, or one that does not authenticate.
	computeApiRefusalUnauthenticated = "unauthenticated"
	// The api cannot answer now: the ledger's tables are not linked, the credential could not be checked, or the
	// network's verified state is not loaded.
	computeApiRefusalUnavailable = handler.ComputeApiRefusalUnavailable
)

// The mount's settings (QD-702).
type ComputeApiMountSettings struct {
	// The one site whose signed-in page may open a metered subscription. A
	// browser names the page's site, and an app names none.
	PaygoOrigin string
	// Maximum age of the anonymous price list.
	PriceMaxAge time.Duration
	// The frame's settings, the body's bound among them.
	Frame *handler.ComputeApiSettings
	// The longest a device's request waits for its network's verified state where this process has not loaded it, as
	// after a deploy: 5 s, as the broker's admission waits (sidecar/DESIGN-COMPUTE.md §17.2). A purchase that a person
	// typed is refused for a moment otherwise. Non-positive waits for nothing.
	StateWait time.Duration
	// When a caller asks again after a 503 for a network whose verified state is not loaded, or a credential whose
	// check could not run: 1 s, by when the load the request started, or the store, may answer. Non-positive sends
	// no Retry-After.
	UnavailableRetryAfter time.Duration
	// When a caller asks again after a 503 from a binary that does not link the ledger's tables: 60 s, as a closed
	// gate's, since only a deploy changes it. Non-positive sends no Retry-After.
	UnlinkedRetryAfter time.Duration
}

func DefaultComputeApiMountSettings() *ComputeApiMountSettings {
	return &ComputeApiMountSettings{
		PaygoOrigin:           "https://ur.io",
		PriceMaxAge:           5 * time.Minute,
		Frame:                 handler.DefaultComputeApiSettings(),
		StateWait:             5 * time.Second,
		UnavailableRetryAfter: 1 * time.Second,
		UnlinkedRetryAfter:    60 * time.Second,
	}
}

// Whether this binary links MG-C1, the compute ledger's tables. Tests replace it.
var computeApiLedgerLinked = server.SidecarMgC1Linked

// The catalog-only branch never resolves a network.
var computeApiPublicTiers = handler.ServeComputePublicTiers

// The sidecar a client of networkId is the current client of (§5.15): its binding's, the binding its sidecar's newest
// generation, the identity active and of networkId, so an older generation's token, or a client a share binds to
// another network's sidecar, speaks for none. False for none. Tests replace it.
var computeApiClientSidecar = func(ctx context.Context, networkId server.Id, clientId server.Id) (server.Id, bool) {
	if _, err := model.GetClientBindingKey(ctx, clientId); err != nil {
		return server.Id{}, false
	}
	view := model.GetSidecarIdentityByClient(ctx, networkId, clientId)
	if view == nil || view.Status != model.SidecarIdentityStatusActive || view.NetworkId != networkId {
		return server.Id{}, false
	}
	return view.SidecarId, true
}

// The network's verified state as api's gate cache holds it, false while none is loaded, which asks the cache for a
// load. Tests replace it.
var computeApiVerifiedState = func(networkId server.Id) (handler.ComputeApiVerifiedState, bool) {
	cache := controller.ApiAuthorizationCache()
	if cache == nil {
		return nil, false
	}
	snapshot := sidecar.RequestAclGateSnapshot(cache, networkId)
	if snapshot == nil {
		return nil, false
	}
	state, err := handler.ComputeApiStateOf(snapshot)
	if err != nil {
		return nil, false
	}
	return state, true
}

// Whether api's gate cache holds networkId's state before ctx ends, which has the cache load it. Tests replace it.
var computeApiAwaitState = func(ctx context.Context, networkId server.Id) bool {
	cache := controller.ApiAuthorizationCache()
	return cache != nil && cache.AwaitVersion(ctx, networkId, 0) == nil
}

// A member's role and the rights the team's own roles give them in networkId, as network_member mirrors both, false for
// none. Tests replace it.
var computeApiMemberAccess = func(ctx context.Context, networkId server.Id, memberId server.Id) (bridge.MemberRole, sidecar.MemberRights, bool) {
	access, ok := model.MemberRole(ctx, networkId, memberId)
	if !ok {
		return bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED, 0, false
	}
	return access.Role.BridgeRole(), access.Rights, true
}

// A network credential without a membership gets its tier, Team status and payer together. Tests replace it.
var computeApiNetworkBilling = model.ReadComputeNetworkBilling

// Whether the session's person has no sign-in to come back with, which no purchase is made for. Tests replace it.
var computeApiBuyerIsGuest = controller.ComputeBuyerIsGuest

// Whether networkId's callers are Community's as the compute routes and the compute block's broker judge it
// (D-CACL-9; owner decision 816): a network that keeps its own storage: Community's, Pro's without a compute plan
// (§11.13.1), a downgrade's grace included, and a compute plan's whose own devices still hold its log. A Team keeps
// its rules. Tests replace it.
var computeApiNetworkCommunity = func(ctx context.Context, networkId server.Id) bool {
	return model.ReadNetworkKeepsOwnStorage(ctx, networkId, nil)
}

// A refusal the mount answers before the frame: its status, code and retry.
type computeApiMountRefusal struct {
	status     int
	code       string
	retryAfter time.Duration
	// The network's log is on its own devices, and the routes that need its owner take the owner's own sign-in (D-CACL-9):
	// told to a client of the network bound to no sidecar, such as an app's own, which cannot read the plan sheet's word
	// of it.
	ownerSignIn bool
}

// The mounted routes over one settings.
type computeApiMount struct {
	settings *ComputeApiMountSettings
}

// §14.3's api/compute routes, each a literal registration of one route of the frame's table (TestComputeApiRoutes
// AreMountedOnce holds the two together), and what their handlers run on installed for this process.
func computeApiRoutes() []*router.Route {
	controller.InstallComputeLedgerSecrets()
	controller.InstallComputeStripe()
	controller.InstallComputeAutoRenew()
	controller.InstallComputeNotices()
	installComputeTierPrices()
	controller.InstallComputeCreditTerms()
	controller.InstallComputeRefunds()
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	return []*router.Route{
		router.NewRoute("GET", "/compute/balance", mount.handler(http.MethodGet, "/compute/balance")),
		router.NewRoute("POST", "/compute/checkout", mount.handler(http.MethodPost, "/compute/checkout")),
		router.NewRoute("POST", "/compute/credits/crypto", mount.handler(http.MethodPost, "/compute/credits/crypto")),
		router.NewRoute("GET", "/compute/tiers", mount.handler(http.MethodGet, "/compute/tiers")),
		router.NewRoute("POST", "/compute/request", mount.handler(http.MethodPost, "/compute/request")),
		router.NewRoute("GET", "/compute/paygo", mount.handler(http.MethodGet, "/compute/paygo")),
		router.NewRoute("POST", "/compute/paygo", mount.handler(http.MethodPost, "/compute/paygo")),
		router.NewRoute("GET", "/compute/charges", mount.handler(http.MethodGet, "/compute/charges")),
		router.NewRoute("GET", "/compute/overruns", mount.handler(http.MethodGet, "/compute/overruns")),
		router.NewRoute("POST", "/compute/overruns", mount.handler(http.MethodPost, "/compute/overruns")),
		router.NewRoute("GET", "/compute/statement", mount.handler(http.MethodGet, "/compute/statement")),
		router.NewRoute("GET", "/compute/spend", mount.handler(http.MethodGet, "/compute/spend")),
		router.NewRoute("POST", "/compute/refund", mount.handler(http.MethodPost, "/compute/refund")),
		router.NewRoute("POST", "/compute/promo/redeem", mount.handler(http.MethodPost, "/compute/promo/redeem")),
		router.NewRoute("GET", "/compute/terms", mount.handler(http.MethodGet, "/compute/terms")),
		router.NewRoute("POST", "/compute/terms", mount.handler(http.MethodPost, "/compute/terms")),
		router.NewRoute("GET", "/compute/reserve", mount.handler(http.MethodGet, "/compute/reserve")),
		router.NewRoute("POST", "/compute/reserve", mount.handler(http.MethodPost, "/compute/reserve")),
	}
}

// The frame's route of method and path. A route the table does not hold is a build error, which panics.
func (self *computeApiMount) route(method string, path string) *handler.ComputeApiRoute {
	for _, route := range handler.ComputeApiRoutes(self.settings.Frame) {
		if route.Method == method && route.Path == path {
			return route
		}
	}
	panic("compute api: " + method + " " + path + " is no route of the frame's table")
}

// Payment header protocols need raw HTTP but still share the ledger gate
// with the frame, before authentication and before any payment is handled.
func computeApiWithLedger(next http.HandlerFunc) http.HandlerFunc {
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	return func(w http.ResponseWriter, r *http.Request) {
		if !computeApiLedgerLinked() {
			mount.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: mount.settings.UnlinkedRetryAfter})
			return
		}
		next(w, r)
	}
}

// One route's handler (the file header's steps).
func (self *computeApiMount) handler(method string, path string) http.HandlerFunc {
	route := self.route(method, path)
	return func(w http.ResponseWriter, r *http.Request) {
		if path == "/compute/tiers" && w.Header().Get("Cache-Control") == "" {
			w.Header().Add("Vary", "Authorization")
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if !computeApiLedgerLinked() {
			self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnlinkedRetryAfter})
			return
		}
		if path == "/compute/tiers" {
			credential := false
			for key, values := range r.Header {
				if strings.EqualFold(key, "Authorization") {
					if credential || len(values) != 1 || strings.TrimSpace(values[0]) == "" {
						self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusUnauthorized, code: computeApiRefusalUnauthenticated})
						return
					}
					credential = true
				}
			}
			if !credential {
				body, err := io.ReadAll(io.LimitReader(r.Body, 1))
				if r.URL.RawQuery != "" || err != nil || len(body) != 0 {
					self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusBadRequest, code: handler.ComputeApiRefusalBadRequest})
					return
				}
				answer := computeApiPublicTiers(r.Context())
				if answer.Status == http.StatusOK {
					w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(self.settings.PriceMaxAge/time.Second)))
				}
				self.writeAnswer(w, answer)
				return
			}
		}
		clientSession, err := session.NewClientSessionFromRequest(r)
		if err != nil {
			self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusBadRequest, code: handler.ComputeApiRefusalBadRequest})
			return
		}
		defer clientSession.Cancel()
		if err := clientSession.Auth(r); err != nil {
			if errors.Is(err, session.ErrAuthUnavailable) {
				self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter})
			} else if errors.Is(err, session.ErrAgentKeyRouteRefused) {
				// it signed in, and never calls these routes: every route's answer to it, never 401
				http.Error(w, session.AgentKeyRouteRefusedMessage, http.StatusForbidden)
			} else {
				self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusUnauthorized, code: computeApiRefusalUnauthenticated})
			}
			return
		}
		if clientSession.AdminCommand != nil && session.AdminCommandRouteRegistered(method, path) {
			if method == http.MethodPost {
				self.serveActCommand(w, r, clientSession, route)
			} else {
				self.serveViewCommand(w, r, clientSession, route)
			}
			return
		}
		caller, refusal := self.callerOf(clientSession)
		if refusal != nil {
			self.writeRefusal(w, refusal)
			return
		}
		if computeApiPersonReads(method, path) || computeApiPeriodRead(method, path, r.URL.Query()) {
			if refusal := self.ownerDevice(clientSession, caller); refusal != nil {
				self.writeRefusal(w, refusal)
				return
			}
		}
		if (path == "/compute/tiers" || path == "/compute/request") && caller.Credential != handler.ComputeApiCredentialAgent {
			// the plans sheet of ur.io reads and asks with the person's own login
			caller.WebSignedIn = caller.Credential == handler.ComputeApiCredentialNetwork && !clientSession.ApiKeyAuthenticated && clientSession.ByJwt.ApiKeyId == nil && caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED
		}
		if path == "/compute/tiers" {
			if refusal := self.planCaller(clientSession.Ctx, caller); refusal != nil {
				self.writeRefusal(w, refusal)
				return
			}
		}
		if (path == "/compute/checkout" || path == "/compute/paygo") && method == http.MethodPost && caller.MayBuy() {
			caller.Guest = computeApiBuyerIsGuest(clientSession)
		}
		if path == "/compute/credits/crypto" {
			computeApiBindInvoice(clientSession, caller)
		}
		if path == "/compute/paygo" && method == http.MethodPost {
			self.paygoWebCaller(clientSession, caller, r.Header)
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(self.settings.Frame.BodyMaxByteCount)+1))
		if err != nil {
			self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusBadRequest, code: handler.ComputeApiRefusalBadRequest})
			return
		}
		if path == "/compute/checkout" && method == http.MethodPost && computeApiBuysPlan(body) {
			if refusal := self.planSaleRefusal(clientSession.Ctx, caller.NetworkId); refusal != nil {
				self.writeRefusal(w, refusal)
				return
			}
		}
		began := time.Now()
		answer := route.Serve(clientSession.Ctx, caller, r.URL.Query(), body)
		computeApiNoteFailure(clientSession.Ctx, route, caller, answer, time.Since(began))
		if path == "/compute/tiers" && answer != nil && answer.Status == http.StatusOK {
			if refusal := self.planSaleRefusal(clientSession.Ctx, caller.NetworkId); refusal != nil {
				if refusal.status != http.StatusConflict {
					self.writeRefusal(w, refusal)
					return
				}
				answer = computeApiPlansNotForSale(answer, refusal.code)
			} else if stays, err := computeApiPlanStorageStays(clientSession.Ctx, caller.NetworkId); err != nil {
				glog.Errorf("[compute-api][%s]%s\n", caller.NetworkId, err)
				self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter})
				return
			} else if stays {
				answer = computeApiSheetWith(answer, map[string]any{"storage_stays": true})
			}
		}
		if answer != nil && answer.Status == http.StatusOK && computeApiPeriodRead(method, path, r.URL.Query()) {
			bundle, err := computeApiStorageBundle(clientSession.Ctx, caller.NetworkId)
			if err != nil {
				glog.Errorf("[compute-api][%s]%s\n", caller.NetworkId, err)
				self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter})
				return
			}
			if bundle != nil {
				answer = computeApiSheetWith(answer, map[string]any{"storage": &computeApiStorageBundleBody{
					IncludedByteCount: bundle.IncludedByteCount, HeldByteCount: bundle.HeldByteCount, MonthNanoUsd: bundle.MonthNanoUsd,
				}})
			}
		}
		self.writeAnswer(w, answer)
	}
}

// Whether a checkout's body asks for a compute plan, which brings hosted storage, and not for credits. A body that does
// not read is the frame's to refuse.
func computeApiBuysPlan(body []byte) bool {
	request := struct {
		Tier json.RawMessage `json:"tier"`
	}{}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	tier := strings.TrimSpace(string(request.Tier))
	return tier != "" && tier != "0" && tier != "null"
}

// Whether a compute plan may be sold to the network (model.NetworkPlanSaleCheck). Tests replace it.
var computeApiPlanSaleCheck = func(ctx context.Context, networkId server.Id) error {
	return model.NetworkPlanSaleCheck(ctx, networkId, model.NetworkPlanSaleCompute)
}

// The refusal of a compute plan's sale, nil where it may be sold: 409 own_storage where model.NetworkPlanSaleCheck
// refuses it, and 503 where that did not read, so nothing is sold unread.
func (self *computeApiMount) planSaleRefusal(ctx context.Context, networkId server.Id) *computeApiMountRefusal {
	err := computeApiPlanSaleCheck(ctx, networkId)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, model.ErrNetworkPlanSaleOwnStorage):
		return &computeApiMountRefusal{status: http.StatusConflict, code: model.NetworkPlanSaleRefusalOwnStorage}
	}
	glog.Errorf("[compute-api][%s]%s\n", networkId, err)
	return &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter}
}

// Whether the network's files stay on its own devices when it buys a compute plan (model.NetworkPlanStorageStaysHome).
// Tests replace it.
var computeApiPlanStorageStays = model.NetworkPlanStorageStaysHome

// The balance's storage: what the plan includes with us and what of it is used, before any of the balance is. Asked for
// with the period, and absent where the network has none to use.
type computeApiStorageBundleBody struct {
	IncludedByteCount int64 `json:"included_byte_count"`
	HeldByteCount     int64 `json:"held_byte_count"`
	MonthNanoUsd      int64 `json:"month_nano_usd"`
}

// The storage a network's plan includes (model.ReadNetworkStorageBundle). Tests replace it.
var computeApiStorageBundle = model.ReadNetworkStorageBundle

// The plans' sheet with its sales closed and why, as not_for_sale: an app starts no purchase from it, a store's
// neither, where the money would be taken before our server is asked. While no plan is sold to anybody the reason stays
// out, so that nobody moves their files for a plan they still couldn't buy. Credit keeps its own answer, credit_open.
func computeApiPlansNotForSale(answer *handler.ComputeApiAnswer, code string) *handler.ComputeApiAnswer {
	sheet := struct {
		SalesOpen *bool `json:"sales_open"`
	}{}
	if json.Unmarshal(answer.Body, &sheet) == nil && sheet.SalesOpen != nil && !*sheet.SalesOpen {
		return answer
	}
	return computeApiSheetWith(answer, map[string]any{"sales_open": false, "not_for_sale": code})
}

// An answer with fields the frame does not know, in place of its own of the same name.
func computeApiSheetWith(answer *handler.ComputeApiAnswer, fields map[string]any) *handler.ComputeApiAnswer {
	internal := &handler.ComputeApiAnswer{Status: http.StatusInternalServerError, Body: []byte(`{"code":"internal","retry_after_ms":0}`)}
	sheet := map[string]json.RawMessage{}
	if err := json.Unmarshal(answer.Body, &sheet); err != nil {
		return internal
	}
	for name, value := range fields {
		encoded, err := json.Marshal(value)
		if err != nil {
			return internal
		}
		sheet[name] = encoded
	}
	body, err := json.Marshal(sheet)
	if err != nil {
		return internal
	}
	return &handler.ComputeApiAnswer{Status: answer.Status, Body: body}
}

// Sets what the plans sheet names the caller's network by, its billing tier and whether it is a Team, read afresh.
// Where they cannot be read the sheet is refused, 503 with a retry, rather than show a person a plan they may not have.
func (self *computeApiMount) planCaller(ctx context.Context, caller *handler.ComputeApiCaller) *computeApiMountRefusal {
	read := false
	server.HandleError(func() {
		billing := computeApiNetworkBilling(ctx, caller.NetworkId)
		caller.Team, caller.NetworkTier = billing.Team, string(billing.Tier)
		read = true
	})
	if !read {
		return &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter}
	}
	return nil
}

// Whether the person's own sign-in reaches pay as you go's setup from here: from
// ur.io's page, or from an app or ur, which send no Origin at all. A browser
// sends one with each POST to another site, so any other site's page is refused,
// and so is one that hides its site (null) or names none. Without an Origin the
// sign-in must be a full one.
func (self *computeApiMount) paygoOrigin(client *session.ClientSession, header http.Header) bool {
	origins := header.Values("Origin")
	if len(origins) == 0 {
		return !client.LimitedSignIn()
	}
	return len(origins) == 1 && self.settings.PaygoOrigin != "" && origins[0] == self.settings.PaygoOrigin
}

// The setup POST also requires a network login. Where it came from alone never
// promotes an API key, client or guest to the signed-in payer.
func (self *computeApiMount) paygoWebCaller(client *session.ClientSession, caller *handler.ComputeApiCaller, header http.Header) {
	byJwt := client.ByJwt
	if byJwt == nil || !self.paygoOrigin(client, header) ||
		client.ApiKeyAuthenticated || client.UnsignedIdentity || byJwt.ApiKeyId != nil || byJwt.ClientId != nil || byJwt.StrictExp ||
		byJwt.LagGuest || byJwt.GuestMode || byJwt.UserId == (server.Id{}) || caller.Credential != handler.ComputeApiCredentialNetwork {
		return
	}
	if byJwt.MemberId == nil {
		if caller.Role != bridge.MemberRole_MEMBER_ROLE_OWNER || caller.Community && !caller.CommunityOwnerSignedIn {
			return
		}
		caller.MemberId = &byJwt.UserId
	}
	caller.WebSignedIn = true
}

// The caller of an authenticated session (the file header's step 3), or the refusal the mount answers in its place.
func (self *computeApiMount) callerOf(clientSession *session.ClientSession) (*handler.ComputeApiCaller, *computeApiMountRefusal) {
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt == nil {
		return nil, &computeApiMountRefusal{status: http.StatusUnauthorized, code: computeApiRefusalUnauthenticated}
	}
	networkId := byJwt.NetworkId
	switch {
	case clientSession.UnsignedIdentity || byJwt.LagGuest || byJwt.GuestMode:
		// an admin token's, an OAuth client's or a guest's: never a person's surface
		return &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialAgent, NetworkId: networkId}, nil
	case clientSession.ApiKeyAuthenticated:
		if !model.ScopesPermit(clientSession.ApiKeyScopes, model.RolePermissionBilling) {
			return &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialAgent, NetworkId: networkId}, nil
		}
		return self.networkCaller(ctx, byJwt, false), nil
	case byJwt.ClientId == nil:
		return self.networkCaller(ctx, byJwt, true), nil
	}
	sidecarId, bound := computeApiClientSidecar(ctx, networkId, *byJwt.ClientId)
	if !bound {
		return nil, &computeApiMountRefusal{status: http.StatusForbidden, code: handler.ComputeApiRefusalCredentialRefused, ownerSignIn: computeApiNetworkCommunity(ctx, networkId)}
	}
	if computeApiNetworkCommunity(ctx, networkId) {
		// Only the active binding is known here. Policy checks run locally on Community.
		return &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, NetworkId: networkId, SidecarId: &sidecarId, Community: true}, nil
	}
	state, loaded := computeApiVerifiedState(networkId)
	if !loaded && 0 < self.settings.StateWait {
		waitCtx, cancel := context.WithTimeout(ctx, self.settings.StateWait)
		if computeApiAwaitState(waitCtx, networkId) {
			state, loaded = computeApiVerifiedState(networkId)
		}
		cancel()
	}
	if !loaded {
		return nil, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter}
	}
	caller, err := handler.NewComputeApiSidecarCaller(state, networkId, sidecarId)
	if err != nil {
		if glog.V(1) {
			glog.Infof("[compute-api][%s]a client's sidecar is not admitted: %s\n", networkId, err)
		}
		return nil, &computeApiMountRefusal{status: http.StatusForbidden, code: handler.ComputeApiRefusalCredentialRefused}
	}
	return caller, nil
}

// Whether the personal owner's own sign-in brought the sidecar a client token speaks for. Tests replace it.
var computeApiOwnerClient = model.ClientOfOwnSignIn

// What a person alone reads of the network's money: its charges, a month's statement with the credits, the spend view.
func computeApiPersonReads(method string, path string) bool {
	return method == http.MethodGet && (path == "/compute/charges" || path == "/compute/statement" || path == "/compute/spend")
}

// The balance as the apps' bar reads it, with what the network used in the period, which the spend view shows too. Every
// admitted sidecar reads the balance alone.
func computeApiPeriodRead(method string, path string, query url.Values) bool {
	return method == http.MethodGet && path == "/compute/balance" && query.Get("with") == handler.ComputeBalanceWithPeriod
}

// Marks the sidecar of a network that keeps its own storage as the owner's own device, where their sign-in brought it.
// Such a network has one person. A Team that lapsed to its own storage has several, and api can't tell whose device it
// is, so none is marked there. Where it can't be read the request is refused with a retry, never answered.
func (self *computeApiMount) ownerDevice(clientSession *session.ClientSession, caller *handler.ComputeApiCaller) *computeApiMountRefusal {
	if !caller.Community || caller.Credential != handler.ComputeApiCredentialSidecar {
		return nil
	}
	unavailable := &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnavailableRetryAfter}
	read := false
	billing := model.ComputeNetworkBilling{}
	server.HandleError(func() {
		billing = computeApiNetworkBilling(clientSession.Ctx, caller.NetworkId)
		read = true
	})
	if !read {
		return unavailable
	}
	if !billing.Community || billing.Team || billing.OwnerId == nil {
		return nil
	}
	own, err := computeApiOwnerClient(clientSession.Ctx, clientSession.ByJwt, *billing.OwnerId)
	if err != nil {
		glog.Errorf("[compute-api][%s]%s\n", caller.NetworkId, err)
		return unavailable
	}
	caller.CommunityOwnerDevice = own
	return nil
}

// The network's own credential as a caller: its membership and that membership's role and rights, an Owner for a personal
// network's own credential, which names none; a role that cannot be read leaves none, which every right refuses. On
// Community, and on any other network that keeps its own storage (the owner, 2026-12-22: "Same rules as Community"), it
// carries Community's mark, and a personal network's own names the network's owner as its member (D-CACL-9), none
// where the owner does not read, which the routes that need a payer refuse.
func (self *computeApiMount) networkCaller(ctx context.Context, byJwt *session.ByJwt, signedIn bool) *handler.ComputeApiCaller {
	caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialNetwork, NetworkId: byJwt.NetworkId, ApiKey: !signedIn || byJwt.ApiKeyId != nil}
	if byJwt.MemberId == nil {
		billing := computeApiNetworkBilling(ctx, byJwt.NetworkId)
		caller.Community = billing.Community
		if !billing.Team {
			caller.Role = bridge.MemberRole_MEMBER_ROLE_OWNER
			if billing.Community && billing.OwnerId != nil {
				caller.MemberId = billing.OwnerId
				caller.CommunityOwnerSignedIn = signedIn && byJwt.ApiKeyId == nil && byJwt.UserId == *billing.OwnerId
			}
		}
		return caller
	}
	caller.Community = computeApiNetworkCommunity(ctx, byJwt.NetworkId)
	memberId := *byJwt.MemberId
	caller.MemberId = &memberId
	if role, rights, ok := computeApiMemberAccess(ctx, byJwt.NetworkId, memberId); ok {
		caller.Role, caller.Rights = role, rights
	}
	return caller
}

// Where computeApiNoteFailure's lines go. Tests replace it.
var computeApiFailureLog = glog.Warningf

// Logs why route answered caller internal after took, where it did: the caller hears that code alone, so this line is
// where anyone learns why. A call that ran out of the time this server gives it is told as any other. A read that ends
// with its caller is no failure. A purchase that does is told, with how long the caller waited: most who go away from one
// do so because no answer came.
func computeApiNoteFailure(ctx context.Context, route *handler.ComputeApiRoute, caller *handler.ComputeApiCaller, answer *handler.ComputeApiAnswer, took time.Duration) {
	if answer.Err == nil {
		return
	}
	switch text := computeApiFailureText(answer.Err); {
	case !errors.Is(ctx.Err(), context.Canceled):
		computeApiFailureLog("[compute-api][%s]%s %s failed: %s\n", caller.NetworkId, route.Method, route.Path, text)
	case route.Method != http.MethodGet:
		computeApiFailureLog("[compute-api][%s]%s %s ended with its caller after %s: %s\n",
			caller.NetworkId, route.Method, route.Path, took.Round(time.Millisecond), text)
	}
}

// err as the log may hold it. Stripe's own errors print whole, and one of a payment holds the payer's name, address and
// card: of each only its kind and the id of the request are kept, by which Stripe's dashboard shows the rest.
func computeApiFailureText(err error) string {
	text := err.Error()
	pending := []error{err}
	for 0 < len(pending) {
		next := pending[0]
		pending = pending[1:]
		if next == nil {
			continue
		}
		if refusal, ok := next.(*stripe.Error); ok {
			text = strings.ReplaceAll(text, refusal.Error(), controller.PaymentStripeRefusalText(refusal))
			continue
		}
		switch wrapped := next.(type) {
		case interface{ Unwrap() error }:
			pending = append(pending, wrapped.Unwrap())
		case interface{ Unwrap() []error }:
			pending = append(pending, wrapped.Unwrap()...)
		}
	}
	return text
}

// Writes the frame's answer: its JSON, private to the caller, with Retry-After repeating a refusal's retry.
func (self *computeApiMount) writeAnswer(w http.ResponseWriter, answer *handler.ComputeApiAnswer) {
	if http.StatusBadRequest <= answer.Status {
		refusal := struct {
			RetryAfterMs int64 `json:"retry_after_ms"`
		}{}
		if json.Unmarshal(answer.Body, &refusal) == nil && 0 < refusal.RetryAfterMs {
			self.setRetryAfter(w, time.Duration(refusal.RetryAfterMs)*time.Millisecond)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(answer.Status)
	w.Write(answer.Body)
}

// Writes the mount's own refusal as the frame writes one.
func (self *computeApiMount) writeRefusal(w http.ResponseWriter, refusal *computeApiMountRefusal) {
	retryAfterMs := int64(0)
	if 0 < refusal.retryAfter {
		retryAfterMs = refusal.retryAfter.Milliseconds()
	}
	fields := map[string]any{"code": refusal.code, "retry_after_ms": retryAfterMs}
	if refusal.ownerSignIn {
		fields["owner_sign_in"] = true
	}
	body, _ := json.Marshal(fields)
	self.writeAnswer(w, &handler.ComputeApiAnswer{Status: refusal.status, Body: body})
}

// Sets Retry-After to retryAfter in whole seconds, rounded up, at least 1.
func (self *computeApiMount) setRetryAfter(w http.ResponseWriter, retryAfter time.Duration) {
	seconds := max(int(math.Ceil(retryAfter.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
}
