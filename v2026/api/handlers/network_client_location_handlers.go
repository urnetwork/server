package handlers

import (
	"net/http"
	// "time"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

func NetworkGetProviderLocations(w http.ResponseWriter, r *http.Request) {
	serveProviderLocations(model.GetProviderLocations, w, r)
}

// Serves the initial location list, compressed for a client that takes gzip,
// as every app does. At about 24 KB of plain JSON it is by far the largest
// answer an app needs before it can connect, more than some networks carry on
// one connection. The list is public.
func serveProviderLocations(
	getProviderLocations func(*session.ClientSession) (*model.FindLocationsResult, error),
	w http.ResponseWriter,
	r *http.Request,
) {
	router.WrapNoAuth(getProviderLocations, w, r, router.CompressedJsonFormatter[*model.FindLocationsResult](w, r))
}

// func WarmNetworkGetProviderLocations(clientSession *session.ClientSession) {
// 	router.WarmCacheNoAuth(
// 		clientSession,
// 		model.GetProviderLocations,
// 		"api_network_get_provider_locations",
// 		15*time.Second,
// 		true,
// 	)
// }

func NetworkFindProviderLocations(w http.ResponseWriter, r *http.Request) {
	serveFindProviderLocations(model.FindProviderLocations, w, r)
}

// Serves a search of the location list as serveProviderLocations serves the
// list: public, and compressed for a client that takes gzip.
func serveFindProviderLocations(
	findProviderLocations func(*model.FindLocationsArgs, *session.ClientSession) (*model.FindLocationsResult, error),
	w http.ResponseWriter,
	r *http.Request,
) {
	router.WrapWithInputNoAuth(findProviderLocations, w, r, router.CompressedJsonFormatter[*model.FindLocationsResult](w, r))
}

// The mobile carriers of a location, by their modern providers alone and
// aggregate only, for the find-providers2 carrier filter
// (model/provider_carrier_model.go). Public, as the location lists are.
func NetworkFindProviderCarriers(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(model.FindProviderCarriers, w, r)
}

func NetworkFindLocations(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(model.FindLocations, w, r)
}

func NetworkFindProviders(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(model.FindProviders, w, r)
}

func NetworkFindProviders2(w http.ResponseWriter, r *http.Request) {
	serveFindProviders2(findProviders2WithExitClassGate(model.FindProviders2), w, r)
}

// Serves find-providers2 to any caller, as a public route, and authenticates
// only a request with `exit_class`: the residential lock is answered for the
// caller its Authorization header names (findProviders2WithExitClassGate), and
// a credential that does not verify is a 401. Every other request is found
// with no caller, as before, so a stale or bad token never refuses an
// ordinary find. The Quality pool, though, follows the plan of the network
// the request's credential names (owner, 2026-12-09: "non-pro users only get
// speed pool. find providers 2 can enforce this in the api and just
// substitute speed for quality for non pro"): a request whose network is on
// neither UR Pro nor an Embed plan, or that names none, is answered without it
// (model.FindProviders2WithQualityPool). Every request is answered from
// modern providers only, whatever it sent (owner, 2026-12-09; the modern rule
// of model.FindProviders2ForLookup).
//
// The payout diversity rule exempts the caller's own exits wherever its
// credential verifies: in process (localclient), here with `exit_class`, and
// here on an ordinary find, whose verified credential, read for the Quality
// pool, also hands the rule its network (model.WithFindProviders2PayoutCaller)
// while the find itself still names no caller: a network is no other party to
// itself. Without a credential, or with one that does not verify, the caller's
// own exits count as any party's. A caller can name its own exits, which the
// rule answers whatever their groups hold when the request sends no window
// destinations, as a sticky window's does.
func serveFindProviders2(
	find func(*model.FindProviders2Args, *session.ClientSession) (*model.FindProviders2Result, error),
	w http.ResponseWriter,
	r *http.Request,
) {
	router.WrapWithInputOptionalAuthWhen(
		func(args *model.FindProviders2Args) bool {
			return args != nil && args.ExitClass != ""
		},
		func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
			// The caller the Quality pool is answered for: the request's own
			// when the route authenticated it (exit_class), and otherwise a
			// view of the session authenticated for this one check, so the
			// find itself still reads no caller. A credential that does not
			// verify, or one the session store cannot check now, leaves the
			// view signed out: no caller, and never a refusal.
			caller := clientSession
			findSession := clientSession
			if clientSession.ByJwt == nil && r.Header.Get("Authorization") != "" {
				caller = clientSession.WithByJwt(nil)
				_ = caller.Auth(r)
				if caller.ByJwt != nil {
					// the payout diversity rule's own-exit exemption, and
					// nothing else of the find, follows the verified caller
					findSession = clientSession.WithByJwt(nil)
					findSession.Ctx = model.WithFindProviders2PayoutCaller(clientSession.Ctx, caller.ByJwt.NetworkId)
				}
			}
			return find(model.FindProviders2ForLookup(args, caller, model.FindProviders2LookupApp), findSession)
		},
		w,
		r,
	)
}

// find, with `exit_class` refused to a caller that is not on UR Pro
// (model.FindProviders2ExitClassRefusal) as auth-client refuses a Pro feature:
// HTTP 200, `error.upgrade_required` with a message, and no providers. The
// caller is the one serveFindProviders2 authenticated. Hosted devices discover
// in process (localclient), where the proxy's own lock sets the field, and
// never pass through here.
func findProviders2WithExitClassGate(
	find func(*model.FindProviders2Args, *session.ClientSession) (*model.FindProviders2Result, error),
) func(*model.FindProviders2Args, *session.ClientSession) (*model.FindProviders2Result, error) {
	return func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
		if args != nil {
			if refusal := model.FindProviders2ExitClassRefusal(clientSession, args.ExitClass); refusal != nil {
				return &model.FindProviders2Result{
					Providers: []*model.FindProvidersProvider{},
					Error:     refusal,
				}, nil
			}
		}
		return find(args, clientSession)
	}
}

// Bind the router-owned appearance counter without replacing the HTTP
// request's cancellation and deadline.
func NetworkFindProviders2WithAppearances(appearances *model.ProviderAppearances) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		NetworkFindProviders2(w, r.WithContext(model.WithProviderAppearances(r.Context(), appearances)))
	}
}

// find-providers2 with the owners the API lifecycle supplies: the provider
// appearances its answers count toward (nil for none), and the platform's
// override of the apps' strict window handover, which every answer carries
// (controller/window_strict_handover_control.go). Only the clients that ask
// over http see the override: hosted devices discover in process
// (localclient), without it.
func NetworkFindProviders2WithOwners(appearances *model.ProviderAppearances, windowStrictHandover *controller.WindowStrictHandoverControl) http.HandlerFunc {
	findProviders2 := findProviders2WithWindowStrictHandover(findProviders2WithExitClassGate(model.FindProviders2), windowStrictHandover)
	return func(w http.ResponseWriter, r *http.Request) {
		if appearances != nil {
			r = r.WithContext(model.WithProviderAppearances(r.Context(), appearances))
		}
		serveFindProviders2(findProviders2, w, r)
	}
}

// The platform's override of the apps' strict window handover, as an answer
// carries it (controller.WindowStrictHandoverControl).
type windowStrictHandoverOverride interface {
	Override() (enabled bool, set bool)
}

// find, with the override on a copy of each answer: an answer of find is never
// changed, and one without an override is returned as it is.
func findProviders2WithWindowStrictHandover(
	find func(*model.FindProviders2Args, *session.ClientSession) (*model.FindProviders2Result, error),
	override windowStrictHandoverOverride,
) func(*model.FindProviders2Args, *session.ClientSession) (*model.FindProviders2Result, error) {
	return func(args *model.FindProviders2Args, clientSession *session.ClientSession) (*model.FindProviders2Result, error) {
		result, err := find(args, clientSession)
		if err != nil || result == nil {
			return result, err
		}
		enabled, set := override.Override()
		if !set {
			return result, nil
		}
		stamped := *result
		stamped.WindowStrictHandover = &enabled
		return &stamped, nil
	}
}
