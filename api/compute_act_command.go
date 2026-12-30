package api

// The compute acts an owner makes from a terminal (DESIGN-COMPUTE §14.3; D-CACL-9, D-TEAM-7). On Community, and on a
// Pro network whose log is on its own devices, api holds no projection that names the owner's devices, so a purchase, a
// redemption, a refund and an acceptance of the web search clause take the owner's own sign-in. `ur` keeps none: it asks the person to allow the one act, and
// presents an admin token bound to it (sidecar's compute_act_command.go).
//
// The token reads as its person's sign-in for that act alone, and only as the personal owner of the network the command
// names. Its use is claimed in a transaction the act runs inside: a repeat waits for the first and gets its answer, and
// runs nothing. A refused act gives the use back. Where the process dies between the act and the claim's commit, a
// repeat runs the act again, which charges nothing twice: a refund is once a lot, a redemption once a code and network, a
// tier's change goes to Stripe under one key a change, an acceptance stands once at its version, an open invoice is handed out again, and a Checkout takes no money
// until the person pays it.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The tier's price, or the plan it replaces, is no longer what the person confirmed.
const computeApiRefusalPlanChanged = "plan_changed"

// Runs route for caller inside a command. Tests replace it.
var computeApiServeRoute = func(ctx context.Context, route *handler.ComputeApiRoute, caller *handler.ComputeApiCaller, body []byte) *handler.ComputeApiAnswer {
	return route.Serve(ctx, caller, nil, body)
}

func init() {
	for _, path := range sidecar.ComputeActCommandPaths() {
		session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, path, func(body []byte) error {
			_, err := sidecar.ParseComputeActCommand(path, body)
			return err
		})
	}
}

// Serves route to an admin token's command: see the file header.
func (self *computeApiMount) serveActCommand(w http.ResponseWriter, r *http.Request, clientSession *session.ClientSession, route *handler.ComputeApiRoute) {
	refuse := func(status int, code string) {
		self.writeRefusal(w, &computeApiMountRefusal{status: status, code: code})
	}
	command, err := io.ReadAll(io.LimitReader(r.Body, sidecar.AdminCommandMaxBodyByteCount+1))
	if err != nil {
		refuse(http.StatusBadRequest, handler.ComputeApiRefusalBadRequest)
		return
	}
	act, err := sidecar.ParseComputeActCommand(route.Path, command)
	if err != nil {
		refuse(http.StatusBadRequest, handler.ComputeApiRefusalBadRequest)
		return
	}
	body := act.Body
	if body == nil {
		if body, err = act.OpenRedemption(r.Header.Get(sidecar.ComputePromoOpeningHeader)); err != nil {
			refuse(http.StatusBadRequest, handler.ComputeApiRefusalBadRequest)
			return
		}
	}
	ctx := clientSession.Ctx
	use := clientSession.AdminCommand
	caller := self.networkCaller(ctx, clientSession.ByJwt, true)
	if !computeApiCommandOwner(use, caller, act.NetworkId) {
		refuse(http.StatusForbidden, handler.ComputeApiRefusalCredentialRefused)
		return
	}
	if !server.SidecarMg1Linked() {
		// the token's use has no table to be spent in
		self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnlinkedRetryAfter})
		return
	}
	if route.Path == "/compute/checkout" {
		// as the same purchase by the person's own sign-in
		if computeApiBuysPlan(body) {
			if refusal := self.planSaleRefusal(ctx, caller.NetworkId); refusal != nil {
				self.writeRefusal(w, refusal)
				return
			}
		}
		caller.Guest = computeApiBuyerIsGuest(clientSession)
	}
	caller.CryptoInvoice = computeApiCryptoInvoice(clientSession)
	var answer *handler.ComputeApiAnswer
	server.Tx(ctx, func(tx server.PgTx) {
		stored, first, err := model.ClaimAdminTokenUseInTx(ctx, tx, use, server.NowUtc().Truncate(time.Microsecond))
		server.Raise(err)
		if !first {
			answer = &handler.ComputeApiAnswer{Status: http.StatusOK, Body: stored}
			return
		}
		if act.Tier != 0 && !self.tierReviewed(ctx, caller, act, command) {
			answer = nil
		} else {
			began := time.Now()
			answer = computeApiServeRoute(ctx, route, caller, body)
			computeApiNoteFailure(ctx, route, caller, answer, time.Since(began))
		}
		if answer == nil || answer.Status != http.StatusOK {
			server.Raise(model.UnclaimAdminTokenUseInTx(ctx, tx, use.Jti))
			return
		}
		server.Raise(model.StoreAdminTokenUseResultInTx(ctx, tx, use.Jti, answer.Body))
	})
	if answer == nil {
		refuse(http.StatusConflict, computeApiRefusalPlanChanged)
		return
	}
	self.writeAnswer(w, answer)
}

// Whether use is all its person may do, and its person the owner of the network it names, one whose devices api cannot
// tell for its owner's.
func computeApiCommandOwner(use *session.AdminCommandUse, caller *handler.ComputeApiCaller, networkId sidecar.Id) bool {
	return slices.Contains(use.Scopes, model.ApiKeyScopeAll) && caller.CommunityOwnerSignedIn && networkId == sidecar.Id(caller.NetworkId)
}

// Whether the tier command names is still sold to the network at the price, and in place of the plan, its person
// confirmed.
func (self *computeApiMount) tierReviewed(ctx context.Context, caller *handler.ComputeApiCaller, act *sidecar.ComputeActCommand, command []byte) bool {
	if self.planCaller(ctx, caller) != nil {
		return false
	}
	sheet := computeApiServeRoute(ctx, self.route(http.MethodGet, "/compute/tiers"), caller, nil)
	tiers := &sidecar.ComputeTiers{}
	if sheet.Status != http.StatusOK || json.Unmarshal(sheet.Body, tiers) != nil {
		return false
	}
	tiers.NetworkId = &act.NetworkId
	return sidecar.ComputeTierCommandReviewed(command, tiers.Review(act.Tier))
}
